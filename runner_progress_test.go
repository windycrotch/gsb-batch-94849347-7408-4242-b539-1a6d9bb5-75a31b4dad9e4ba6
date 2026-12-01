package spireav_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spiretechnology/spireav"
	"github.com/stretchr/testify/require"
)

// TestFakeFFmpeg is not a real test. It is a helper process that pretends to be
// ffmpeg: the parent test points spireav.FfmpegPath at the test binary and runs
// it with "-test.run=TestFakeFFmpeg", so this function executes as the child
// process. Its behavior is selected with the SPIREAV_FAKE_FFMPEG_SCENARIO env var.
func TestFakeFFmpeg(t *testing.T) {
	if os.Getenv("SPIREAV_FAKE_FFMPEG") != "1" {
		return
	}
	switch os.Getenv("SPIREAV_FAKE_FFMPEG_SCENARIO") {
	case "success":
		fmt.Println("frame=10")
		fmt.Println("fps=25.0")
		fmt.Println("speed=1.5x")
		fmt.Println("progress=continue")
		fmt.Println("frame=20")
		fmt.Println("fps=25.0")
		fmt.Println("progress=end")
		os.Exit(0)
	case "failure":
		fmt.Println("frame=5")
		fmt.Println("progress=continue")
		fmt.Fprintln(os.Stderr, "fake ffmpeg: something went horribly wrong")
		os.Exit(3)
	case "failure-after-end":
		// FFmpeg emitted a completion report but still exited non-zero.
		fmt.Println("frame=5")
		fmt.Println("progress=end")
		fmt.Fprintln(os.Stderr, "fake ffmpeg: failed while finalizing")
		os.Exit(4)
	case "hang":
		fmt.Fprintln(os.Stderr, "fake ffmpeg: started up fine")
		fmt.Println("frame=1")
		fmt.Println("progress=continue")
		// Hang until the context cancellation kills us.
		time.Sleep(time.Minute)
		os.Exit(0)
	default:
		fmt.Fprintln(os.Stderr, "fake ffmpeg: unknown scenario")
		os.Exit(2)
	}
}

// progressRecorder records every callback and detects callbacks that fire after
// the owning Run call has returned.
type progressRecorder struct {
	mu     sync.Mutex
	events []spireav.Progress

	returned atomic.Bool
	late     atomic.Bool
}

func (r *progressRecorder) callback(p spireav.Progress) {
	if r.returned.Load() {
		r.late.Store(true)
	}
	r.mu.Lock()
	r.events = append(r.events, p)
	r.mu.Unlock()
}

func (r *progressRecorder) snapshot() []spireav.Progress {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]spireav.Progress(nil), r.events...)
}

func (r *progressRecorder) reset() {
	r.mu.Lock()
	r.events = nil
	r.mu.Unlock()
	r.returned.Store(false)
	r.late.Store(false)
}

// setupFakeFFmpeg points the runner at the fake ffmpeg helper process and
// returns runnable args that re-execute this test binary as the helper.
func setupFakeFFmpeg(t *testing.T, scenario string) spireav.RunnableArgs {
	t.Helper()
	t.Cleanup(overrideFfmpegPath(os.Args[0]))
	t.Setenv("SPIREAV_FAKE_FFMPEG", "1")
	t.Setenv("SPIREAV_FAKE_FFMPEG_SCENARIO", scenario)
	return spireav.RunnableArgs{"-test.run=TestFakeFFmpeg"}
}

// requireNoLateCallbacks marks the run as returned and asserts that no callback
// fires afterwards.
func requireNoLateCallbacks(t *testing.T, rec *progressRecorder) {
	t.Helper()
	rec.returned.Store(true)
	time.Sleep(200 * time.Millisecond)
	require.False(t, rec.late.Load(), "progress callback fired after Run returned")
}

func requireNoDoneEvents(t *testing.T, events []spireav.Progress) {
	t.Helper()
	for _, e := range events {
		require.False(t, e.Done, "no progress callback may be marked Done for an aborted run")
	}
}

func TestRunnerProgressLifecycle(t *testing.T) {
	t.Run("success: final callback is done and nothing fires after return", func(t *testing.T) {
		args := setupFakeFFmpeg(t, "success")
		rec := &progressRecorder{}
		runner := spireav.NewRunner(args, spireav.WithProgressCallback(rec.callback))

		err := runner.Run(context.Background())
		require.NoError(t, err)

		events := rec.snapshot()
		require.NotEmpty(t, events, "expected progress callbacks")
		last := events[len(events)-1]
		require.True(t, last.Done, "final callback of a successful run must be marked Done")
		require.EqualValues(t, 20, last.Frame)
		for _, e := range events[:len(events)-1] {
			require.False(t, e.Done, "only the final callback may be marked Done")
		}

		requireNoLateCallbacks(t, rec)
	})

	t.Run("non-zero exit: error keeps stderr and no done progress", func(t *testing.T) {
		args := setupFakeFFmpeg(t, "failure")
		rec := &progressRecorder{}
		runner := spireav.NewRunner(args, spireav.WithProgressCallback(rec.callback))

		err := runner.Run(context.Background())
		require.Error(t, err)
		require.ErrorContains(t, err, "something went horribly wrong",
			"error must retain ffmpeg's stderr diagnostics")

		var ffErr *spireav.FfmpegError
		require.ErrorAs(t, err, &ffErr)
		require.Equal(t, 3, ffErr.ExitCode)

		requireNoDoneEvents(t, rec.snapshot())
		requireNoLateCallbacks(t, rec)
	})

	t.Run("non-zero exit after progress=end: completion is not reported", func(t *testing.T) {
		args := setupFakeFFmpeg(t, "failure-after-end")
		rec := &progressRecorder{}
		runner := spireav.NewRunner(args, spireav.WithProgressCallback(rec.callback))

		err := runner.Run(context.Background())
		require.Error(t, err)
		require.ErrorContains(t, err, "failed while finalizing")

		requireNoDoneEvents(t, rec.snapshot())
		requireNoLateCallbacks(t, rec)
	})

	t.Run("cancel mid-run: prompt return, stderr kept, no done progress", func(t *testing.T) {
		args := setupFakeFFmpeg(t, "hang")
		rec := &progressRecorder{}
		runner := spireav.NewRunner(args, spireav.WithProgressCallback(rec.callback))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Cancel as soon as the first progress report arrives.
		first := make(chan struct{})
		var once sync.Once
		base := rec.callback
		recCallback := func(p spireav.Progress) {
			once.Do(func() { close(first) })
			base(p)
		}
		runner = spireav.NewRunner(args, spireav.WithProgressCallback(recCallback))

		done := make(chan error, 1)
		go func() { done <- runner.Run(ctx) }()

		select {
		case <-first:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for the first progress callback")
		}
		cancel()

		select {
		case err := <-done:
			require.Error(t, err)
			require.ErrorIs(t, err, context.Canceled,
				"cancellation error must unwrap to context.Canceled")
			require.ErrorContains(t, err, "started up fine",
				"cancellation error must retain ffmpeg's stderr diagnostics")
		case <-time.After(15 * time.Second):
			t.Fatal("Run did not return promptly after cancellation")
		}

		requireNoDoneEvents(t, rec.snapshot())
		requireNoLateCallbacks(t, rec)
	})

	t.Run("repeated runs on the same runner do not share state", func(t *testing.T) {
		args := setupFakeFFmpeg(t, "success")
		rec := &progressRecorder{}
		runner := spireav.NewRunner(args, spireav.WithProgressCallback(rec.callback))

		var firstRun []spireav.Progress
		for i := 0; i < 3; i++ {
			rec.reset()
			err := runner.Run(context.Background())
			require.NoError(t, err)
			events := rec.snapshot()
			require.NotEmpty(t, events, "run %d: expected progress callbacks", i)
			require.True(t, events[len(events)-1].Done,
				"run %d: final callback must be marked Done", i)
			require.Len(t, events, 2,
				"run %d: each run must report exactly its own progress events", i)
			if i == 0 {
				firstRun = events
			} else {
				require.Equal(t, firstRun[0].Frame, events[0].Frame)
				require.Equal(t, firstRun[1].Frame, events[1].Frame)
			}
			rec.returned.Store(true)
			require.False(t, rec.late.Load(), "run %d: callback fired after Run returned", i)
		}
	})

	t.Run("concurrent runs on the same runner are isolated", func(t *testing.T) {
		args := setupFakeFFmpeg(t, "success")

		var mu sync.Mutex
		doneCount := 0
		totalEvents := 0
		runner := spireav.NewRunner(args, spireav.WithProgressCallback(func(p spireav.Progress) {
			mu.Lock()
			totalEvents++
			if p.Done {
				doneCount++
			}
			mu.Unlock()
		}))

		const runs = 8
		var wg sync.WaitGroup
		errs := make([]error, runs)
		for i := 0; i < runs; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				errs[i] = runner.Run(context.Background())
			}(i)
		}
		wg.Wait()

		for i, err := range errs {
			require.NoError(t, err, "concurrent run %d failed", i)
		}
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, runs, doneCount,
			"each concurrent run must produce exactly one Done callback")
		require.Equal(t, 2*runs, totalEvents)
	})
}

func TestRunnerCancellationErrorUnwraps(t *testing.T) {
	args := setupFakeFFmpeg(t, "hang")
	runner := spireav.NewRunner(args)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(300 * time.Millisecond)
		cancel()
	}()
	err := runner.Run(ctx)
	require.Error(t, err)
	require.True(t, errors.Is(err, context.Canceled))
	require.ErrorContains(t, err, "started up fine")
}
