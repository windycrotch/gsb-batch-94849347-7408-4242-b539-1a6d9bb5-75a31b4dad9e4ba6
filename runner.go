package spireav

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Progress struct {
	Frame      int64
	FPS        float64
	Bitrate    int64
	TotalSize  int64
	OutTime    string
	DupFrames  int64
	DropFrames int64
	Speed      float64
	Done       bool
	Started    time.Time
	Elapsed    time.Duration
}

type Runner interface {
	Run(ctx context.Context) error
	CommandString() (string, error)
}

type Option func(*implRunner)

func WithProgressCallback(callback func(Progress)) Option {
	return func(r *implRunner) {
		r.progressCallback = callback
	}
}

func WithSysProcAttr(attr *syscall.SysProcAttr) Option {
	return func(r *implRunner) {
		r.sysProcAttr = attr
	}
}

func NewRunner(runnable Runnable, opts ...Option) Runner {
	runner := &implRunner{
		runnable: runnable,
	}
	for _, opt := range opts {
		opt(runner)
	}
	return runner
}

type implRunner struct {
	runnable         Runnable
	progressCallback func(Progress)
	sysProcAttr      *syscall.SysProcAttr
}

// CommandString is a utility function that gets the FFmpeg command string that is run by this process
func (p *implRunner) CommandString() (string, error) {
	args, err := p.runnable.RunnableArgs()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"%s %s\n",
		FfmpegPath,
		strings.Join(args, " "),
	), nil
}

// Run executes the transcoding process and blocks the calling goroutine until the process
// completes, fails, or the context is cancelled.
//
// Progress callback lifecycle guarantees:
//   - No progress callback is ever invoked after Run has returned.
//   - On a successful run, the final callback carries Done=true and is delivered before
//     Run returns nil.
//   - If the process exits non-zero or the context is cancelled, no callback is marked
//     Done, so callers can distinguish a completed run from an aborted one.
//
// When the run fails or is cancelled, the returned error retains everything FFmpeg wrote
// to stderr. A cancellation error unwraps to the context's error, so
// errors.Is(err, context.Canceled) (or context.DeadlineExceeded) reports true.
//
// Each call to Run carries its own isolated progress state; a Runner may be reused for
// sequential or concurrent runs without state leaking between them.
func (p *implRunner) Run(ctx context.Context) error {
	// Generate the FFmpeg arguments
	args, err := p.runnable.RunnableArgs()
	if err != nil {
		return fmt.Errorf("generating ffmpeg args: %w", err)
	}

	// Create the command
	cmd := exec.CommandContext(ctx, FfmpegPath, args...)
	cmd.SysProcAttr = p.sysProcAttr

	// Stderr will contain error messages ONLY
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("acquiring stderr pipe: %w", err)
	}
	defer stderr.Close()

	// Stdout will contain a streaming progress report
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("acquiring stdout pipe: %w", err)
	}
	defer stdout.Close()

	// Start running the command in the background
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting ffmpeg process: %w", err)
	}

	// Progress reporting state is local to this run, so repeated or concurrent
	// calls to Run on the same Runner never share progress or completion state.
	reporter := newProgressReporter(p.progressCallback)

	// Parse the stdout progress stream and collect stderr concurrently.
	var stderrBuf []byte
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		reporter.read(stdout)
	}()
	go func() {
		defer wg.Done()
		stderrBuf, _ = io.ReadAll(stderr)
	}()

	// When the context is cancelled, stop reading the progress stream as soon as
	// possible. stderr keeps being drained until EOF so the diagnostics FFmpeg
	// wrote while shutting down are not lost.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			stdout.Close()
		case <-stop:
		}
	}()

	// Wait for both pipes to reach EOF (the process exited or was killed) BEFORE
	// reaping the process. cmd.Wait closes the pipe file descriptors when the
	// process exits, so waiting for the readers first guarantees no buffered
	// stderr output is discarded by a premature close.
	wg.Wait()
	waitErr := cmd.Wait()

	logs := splitStderrLogs(stderrBuf)

	// If the context was cancelled, report the cancellation but keep FFmpeg's
	// stderr diagnostics attached to the error.
	if ctx.Err() != nil {
		return &FfmpegError{
			ExitCode: exitCodeOf(cmd),
			Logs:     logs,
			child:    ctx.Err(),
		}
	}

	// If the process errored, return the error along with the stderr logs
	if waitErr != nil {
		return &FfmpegError{
			ExitCode: exitCodeOf(cmd),
			Logs:     logs,
			child:    waitErr,
		}
	}

	// The run completed successfully: deliver the final progress report, marked
	// Done, before returning. After Run returns, no further callbacks fire.
	reporter.finish()
	return nil
}

func exitCodeOf(cmd *exec.Cmd) int {
	if cmd.ProcessState == nil {
		return -1
	}
	return cmd.ProcessState.ExitCode()
}

func splitStderrLogs(stderr []byte) []string {
	trimmed := strings.TrimSpace(string(stderr))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

// progressReporter parses FFmpeg's progress stream for a single Run. It holds the
// terminal "progress=end" report back until the run is known to have completed
// successfully, so a failed or cancelled run never emits a Done progress.
type progressReporter struct {
	callback func(Progress)
	progress Progress
	final    *Progress
}

func newProgressReporter(callback func(Progress)) *progressReporter {
	return &progressReporter{callback: callback}
}

func (r *progressReporter) read(processOutput io.Reader) {
	if r.callback == nil {
		io.Copy(io.Discard, processOutput)
		return
	}

	// Initialize the progress to empty
	r.progress.Started = time.Now()

	// Create a scanner for the standard output
	scanner := bufio.NewScanner(processOutput)
	scanner.Split(bufio.ScanLines)
	for scanner.Scan() {
		// Read a line from the input
		line := strings.TrimSpace(scanner.Text())
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		// Get the key and value
		key, value := parts[0], parts[1]
		switch key {
		case "frame":
			r.progress.Frame, _ = strconv.ParseInt(value, 10, 64)
		case "fps":
			r.progress.FPS, _ = strconv.ParseFloat(value, 64)
		case "bitrate":
			kbps, _ := strconv.ParseFloat(strings.TrimSuffix(value, "kbits/s"), 64)
			r.progress.Bitrate = int64(kbps * 1000)
		case "total_size":
			r.progress.TotalSize, _ = strconv.ParseInt(value, 10, 64)
		case "out_time":
			r.progress.OutTime = value
		case "dup_frames":
			r.progress.DupFrames, _ = strconv.ParseInt(value, 10, 64)
		case "drop_frames":
			r.progress.DropFrames, _ = strconv.ParseInt(value, 10, 64)
		case "speed":
			r.progress.Speed, _ = strconv.ParseFloat(strings.TrimSuffix(value, "x"), 64)
		case "progress":
			r.progress.Done = (value == "end")
		}

		// If the key is "progress", a full progress report has been received
		if key == "progress" {
			r.progress.Elapsed = time.Since(r.progress.Started)
			if r.progress.Done {
				// Hold the completion report until the process is known to have
				// exited successfully; a failed or cancelled run must never
				// report a Done progress.
				final := r.progress
				r.final = &final
				r.progress.Done = false
			} else {
				r.callback(r.progress)
			}
		}
	}
}

// finish delivers the held-back completion report. It must only be called once the
// run has completed successfully, and it runs synchronously before Run returns.
func (r *progressReporter) finish() {
	if r.callback != nil && r.final != nil {
		r.final.Elapsed = time.Since(r.final.Started)
		r.callback(*r.final)
	}
}
