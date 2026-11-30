package test

import (
	"io"
	"os/exec"
	"path"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/xfrr/goffmpeg/transcoder"
)

const (
	fixturePath = "./fixtures"
	resultsPath = "./test_results"

	// channelTimeout bounds every channel wait so a regression that hangs a
	// channel fails the test instead of stalling the whole suite.
	channelTimeout = 20 * time.Second
)

var (
	// Input files
	input3gp = path.Join(fixturePath, "input.3gp")
)

func TestInputNotFound(t *testing.T) {
	createResultsDir(t)
	var outputPath = path.Join(resultsPath, "notfound.mp4")

	trans := new(transcoder.Transcoder)

	err := trans.Initialize("notfound.3gp", outputPath)
	assert.NotNil(t, err)
}

func TestTranscodingProgress(t *testing.T) {
	createResultsDir(t)

	outputPath := path.Join(resultsPath, "progress.mp4")
	trans := new(transcoder.Transcoder)

	err := trans.Initialize(input3gp, outputPath)
	assert.Nil(t, err)

	errCh := trans.Run(true)

	progress := []transcoder.Progress{}
	for val := range trans.Output() {
		progress = append(progress, val)
	}
	err = <-errCh
	assert.Nil(t, err)
	assert.GreaterOrEqual(t, len(progress), 1)
	checkFileExists(t, outputPath)
}

// TestStopWithoutRunning covers the no-task cases: Stop must be a safe,
// non-blocking, repeatable no-op and Output must return an already closed
// channel.
func TestStopWithoutRunning(t *testing.T) {
	trans := new(transcoder.Transcoder)

	assert.Nil(t, trans.Stop())
	assert.Nil(t, trans.Stop())

	_, ok := <-trans.Output()
	assert.False(t, ok, "Output channel should be closed when no run started")
}

// TestStopDuringTranscoding verifies the core lifecycle contract: stopping a
// running ffmpeg closes both the progress channel and the error channel within
// finite time and leaves no live process behind.
func TestStopDuringTranscoding(t *testing.T) {
	createResultsDir(t)

	outputPath := path.Join(resultsPath, "stopped.mp4")
	trans := new(transcoder.Transcoder)

	assert.Nil(t, trans.Initialize(input3gp, outputPath))
	// Real-time pacing keeps ffmpeg busy long enough to stop it mid-run.
	trans.MediaFile().SetNativeFramerateInput(true)

	errCh := trans.Run(true)
	out := trans.Output()

	waitForProgress(t, out)

	assert.Nil(t, trans.Stop())

	drainAndWaitForClose(t, out)
	waitForErrorChannel(t, errCh)

	state := trans.Process().ProcessState
	assert.NotNil(t, state, "ffmpeg process was not reaped after Stop")
	if state != nil {
		assert.True(t, state.Exited(), "ffmpeg process still running after Stop")
	}

	// Stopping again must stay a safe no-op.
	assert.Nil(t, trans.Stop())
}

// TestReuseTranscoderAfterStop proves that two consecutive Runs on the same
// instance are fully isolated: after stopping the first task and immediately
// starting a second one, the second run completes successfully, produces a
// file and its progress only reflects the second task.
func TestReuseTranscoderAfterStop(t *testing.T) {
	createResultsDir(t)

	firstOutput := path.Join(resultsPath, "reuse-first.mp4")
	trans := new(transcoder.Transcoder)

	assert.Nil(t, trans.Initialize(input3gp, firstOutput))
	trans.MediaFile().SetNativeFramerateInput(true)

	firstErr := trans.Run(true)
	firstOut := trans.Output()
	waitForProgress(t, firstOut)
	assert.Nil(t, trans.Stop())
	drainAndWaitForClose(t, firstOut)
	waitForErrorChannel(t, firstErr)

	// Reuse the instance immediately for a second, successful transcoding.
	secondOutput := path.Join(resultsPath, "reuse-second.mp4")
	assert.Nil(t, trans.Initialize(input3gp, secondOutput))

	secondErr := trans.Run(true)
	secondProgress := []transcoder.Progress{}
	for val := range trans.Output() {
		secondProgress = append(secondProgress, val)
	}

	assert.Nil(t, <-secondErr)
	assert.GreaterOrEqual(t, len(secondProgress), 1)
	checkFileExists(t, secondOutput)

	// Every progress event belongs to the second task: timestamps must be
	// present and monotonically non-decreasing.
	lastTime := ""
	for _, p := range secondProgress {
		assert.NotEmpty(t, p.CurrentTime)
		assert.GreaterOrEqual(t, p.CurrentTime, lastTime)
		lastTime = p.CurrentTime
	}
}

// TestOutputPipeEndsOnStop verifies that a consumer of an output pipe receives
// an end-of-stream when the run is stopped, instead of hanging forever.
func TestOutputPipeEndsOnStop(t *testing.T) {
	createResultsDir(t)

	trans := new(transcoder.Transcoder)
	assert.Nil(t, trans.InitializeEmptyTranscoder())
	assert.Nil(t, trans.SetInputPath(input3gp))

	pipeReader, err := trans.CreateOutputPipe("mpegts")
	assert.Nil(t, err)
	trans.MediaFile().SetNativeFramerateInput(true)

	errCh := trans.Run(true)

	// The muxer must deliver real media data through the pipe.
	buf := make([]byte, 4096)
	n, readErr := pipeReader.Read(buf)
	assert.Nil(t, readErr)
	assert.Greater(t, n, 0)

	go func() {
		for range trans.Output() {
		}
	}()

	assert.Nil(t, trans.Stop())

	readAllDone := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(pipeReader)
		close(readAllDone)
	}()
	select {
	case <-readAllDone:
	case <-time.After(channelTimeout):
		t.Fatal("output pipe reader hung after Stop")
	}

	waitForErrorChannel(t, errCh)

	// The closed pipe keeps returning an error on further reads.
	_, err = pipeReader.Read(make([]byte, 1))
	assert.NotNil(t, err)
}

// TestStopAfterNaturalCompletion makes sure Stop does not block once a run has
// already finished.
func TestStopAfterNaturalCompletion(t *testing.T) {
	createResultsDir(t)

	outputPath := path.Join(resultsPath, "stop-after-done.mp4")
	trans := new(transcoder.Transcoder)
	assert.Nil(t, trans.Initialize(input3gp, outputPath))

	errCh := trans.Run(false)
	waitForErrorChannel(t, errCh)

	stopDone := make(chan error, 1)
	go func() { stopDone <- trans.Stop() }()
	select {
	case err := <-stopDone:
		assert.Nil(t, err)
	case <-time.After(channelTimeout):
		t.Fatal("Stop blocked on an already finished task")
	}
}

func waitForProgress(t *testing.T, out <-chan transcoder.Progress) {
	t.Helper()
	select {
	case _, ok := <-out:
		if !ok {
			t.Fatal("progress channel closed before any progress event")
		}
	case <-time.After(channelTimeout):
		t.Fatal("timed out waiting for a progress event")
	}
}

func drainAndWaitForClose(t *testing.T, out <-chan transcoder.Progress) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		for range out {
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(channelTimeout):
		t.Fatal("progress channel was not closed after Stop")
	}
}

func waitForErrorChannel(t *testing.T, errCh <-chan error) {
	t.Helper()
	select {
	case <-errCh:
	case <-time.After(channelTimeout):
		t.Fatal("error channel was not closed in time")
	}
}

func createResultsDir(t *testing.T) {
	err := exec.Command("mkdir", "-p", resultsPath).Run()
	assert.Nil(t, err)
}

func checkFileExists(t *testing.T, filepath string) {
	res, err := exec.Command("cat", filepath).Output()
	assert.Nil(t, err)
	assert.Greater(t, len(res), 0)
}
