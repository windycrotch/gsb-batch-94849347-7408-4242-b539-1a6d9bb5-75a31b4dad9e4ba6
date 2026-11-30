package transcoder

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xfrr/goffmpeg"
	"github.com/xfrr/goffmpeg/media"
	"github.com/xfrr/goffmpeg/pkg/duration"
)

// stopGracePeriod is how long Stop waits for ffmpeg to react to the graceful
// "q" keypress before forcefully killing the process.
const stopGracePeriod = 5 * time.Second

// progressBufferSize is the maximum size of a single ffmpeg stats line the
// progress scanner is able to handle.
const progressBufferSize = 4 * 1024 * 1024

// Transcoder Main struct
type Transcoder struct {
	mu sync.RWMutex

	// process handles and pipes of the current (or last) run.
	stdErrPipe   io.ReadCloser
	stdStdinPipe io.WriteCloser
	process      *exec.Cmd
	closeOnce    sync.Once

	// Per-run lifecycle state. Every Run replaces these values, so state from
	// a previous run can never leak into the next one.
	runID    uint64
	progress chan Progress
	waitCh   chan struct{}
	stopOnce *sync.Once
	ended    bool

	mediafile          *media.File
	configuration      goffmpeg.Configuration
	whiteListProtocols []string
}

// SetProcessStderrPipe Set the STDERR pipe
func (t *Transcoder) SetProcessStderrPipe(v io.ReadCloser) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stdErrPipe = v
}

// SetProcessStdinPipe Set the STDIN pipe
func (t *Transcoder) SetProcessStdinPipe(v io.WriteCloser) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stdStdinPipe = v
}

// SetProcess Set the transcoding process
func (t *Transcoder) SetProcess(cmd *exec.Cmd) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.process = cmd
}

// SetMediaFile Set the media file
func (t *Transcoder) SetMediaFile(v *media.File) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.mediafile = v
}

// SetConfiguration Set the transcoding configuration
func (t *Transcoder) SetConfiguration(v goffmpeg.Configuration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.configuration = v
}

func (t *Transcoder) SetWhiteListProtocols(availableProtocols []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.whiteListProtocols = availableProtocols
}

// Process Get transcoding process
func (t *Transcoder) Process() *exec.Cmd {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.process
}

// MediaFile Get the ttranscoding media file.
func (t *Transcoder) MediaFile() *media.File {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.mediafile
}

// FFmpegExec Get FFmpeg Bin path
func (t *Transcoder) FFmpegExec() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.configuration.FFmpegBinPath()
}

// FFprobeExec Get FFprobe Bin path
func (t *Transcoder) FFprobeExec() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.configuration.FFprobeBinPath()
}

// GetCommand Build and get command
func (t *Transcoder) GetCommand() []string {
	t.mu.RLock()
	media := t.mediafile
	whiteListProtocols := t.whiteListProtocols
	t.mu.RUnlock()

	rcommand := append([]string{"-y"}, media.ToStrCommand()...)

	if whiteListProtocols != nil {
		rcommand = append([]string{"-protocol_whitelist", strings.Join(whiteListProtocols, ",")}, rcommand...)
	}

	return rcommand
}

// InitializeEmptyTranscoder initializes the fields necessary for a blank transcoder
func (t *Transcoder) InitializeEmptyTranscoder() error {
	var Metadata media.Metadata

	var err error
	cfg := t.configuration
	if len(cfg.FFmpegBinPath()) == 0 || len(cfg.FFprobeBinPath()) == 0 {
		cfg, err = goffmpeg.Configure(context.Background())
		if err != nil {
			return err
		}
	}
	// Set new File
	MediaFile := new(media.File)
	MediaFile.SetMetadata(Metadata)

	// Set transcoder configuration
	t.SetMediaFile(MediaFile)
	t.SetConfiguration(cfg)
	return nil
}

// SetInputPath sets the input path for transcoding
func (t *Transcoder) SetInputPath(inputPath string) error {
	t.mu.RLock()
	mf := t.mediafile
	t.mu.RUnlock()
	if mf.InputPipe() {
		return errors.New("cannot set an input path when an input pipe command has been set")
	}
	mf.SetInputPath(inputPath)
	return nil
}

// SetOutputPath sets the output path for transcoding
func (t *Transcoder) SetOutputPath(inputPath string) error {
	t.mu.RLock()
	mf := t.mediafile
	t.mu.RUnlock()
	if mf.OutputPipe() {
		return errors.New("cannot set an input path when an input pipe command has been set")
	}
	mf.SetOutputPath(inputPath)
	return nil
}

// CreateInputPipe creates an input pipe for the transcoding process
func (t *Transcoder) CreateInputPipe() (*io.PipeWriter, error) {
	t.mu.RLock()
	mf := t.mediafile
	t.mu.RUnlock()
	if mf.InputPath() != "" {
		return nil, errors.New("cannot set an input pipe when an input path exists")
	}
	inputPipeReader, inputPipeWriter := io.Pipe()
	mf.SetInputPipe(true)
	mf.SetInputPipeReader(inputPipeReader)
	mf.SetInputPipeWriter(inputPipeWriter)
	return inputPipeWriter, nil
}

// CreateOutputPipe creates an output pipe for the transcoding process
func (t *Transcoder) CreateOutputPipe(containerFormat string) (*io.PipeReader, error) {
	t.mu.RLock()
	mf := t.mediafile
	t.mu.RUnlock()
	if mf.OutputPath() != "" {
		return nil, errors.New("cannot set an output pipe when an output path exists")
	}
	mf.SetOutputFormat(containerFormat)

	mf.SetMovFlags("frag_keyframe")
	outputPipeReader, outputPipeWriter := io.Pipe()
	mf.SetOutputPipe(true)
	mf.SetOutputPipeReader(outputPipeReader)
	mf.SetOutputPipeWriter(outputPipeWriter)
	return outputPipeReader, nil
}

// Initialize Init the transcoding process
func (t *Transcoder) Initialize(inputPath string, outputPath string) error {
	var err error
	var outb, errb bytes.Buffer
	var Metadata media.Metadata

	cfg := t.configuration

	if len(cfg.FFmpegBinPath()) == 0 || len(cfg.FFprobeBinPath()) == 0 {
		cfg, err = goffmpeg.Configure(context.Background())
		if err != nil {
			return err
		}
	}

	if inputPath == "" {
		return errors.New("error on transcoder.Initialize: inputPath missing")
	}

	command := []string{"-i", inputPath, "-print_format", "json", "-show_format", "-show_streams", "-show_error"}

	if t.whiteListProtocols != nil {
		command = append([]string{"-protocol_whitelist", strings.Join(t.whiteListProtocols, ",")}, command...)
	}

	cmd := exec.Command(cfg.FFprobeBinPath(), command...)
	cmd.Stdout = &outb
	cmd.Stderr = &errb

	err = cmd.Run()
	if err != nil {
		return fmt.Errorf("error executing (%s) | error: %s | message: %s %s", command, err, outb.String(), errb.String())
	}

	if err = json.Unmarshal(outb.Bytes(), &Metadata); err != nil {
		return err
	}

	// Set new File
	MediaFile := new(media.File)
	MediaFile.SetMetadata(Metadata)
	MediaFile.SetInputPath(inputPath)
	MediaFile.SetOutputPath(outputPath)

	// Set transcoder configuration
	t.SetMediaFile(MediaFile)
	t.SetConfiguration(cfg)

	return nil

}

// Run Starts the transcoding process.
//
// Each call creates a brand new set of channels and process state, so a
// Transcoder can be safely reused: progress and error channels from a previous
// run are never touched again. If a previous run is still active it is stopped
// and fully drained before the new one starts.
//
// The returned error channel is always closed exactly once, after the
// ffmpeg process has exited and all pipes have been released.
func (t *Transcoder) Run(progress bool) <-chan error {
	// A reused instance must not carry any running process from a previous run.
	if waitCh := t.currentWaitCh(); waitCh != nil {
		_ = t.Stop()
	}

	command := t.GetCommand()

	if !progress {
		command = append([]string{"-nostats", "-loglevel", "0"}, command...)
	}

	proc := exec.Command(t.configuration.FFmpegBinPath(), command...)

	var errStream io.ReadCloser
	if progress {
		errStream, _ = proc.StderrPipe()
	}

	// Set the stdinPipe in case we need to stop the transcoding. When the
	// media file provides its own input pipe, StdinPipe must not be used.
	var stdin io.WriteCloser
	if !t.mediafile.InputPipe() {
		stdin, _ = proc.StdinPipe()
	}

	// If the user has requested progress, we send it to them on a Buffer
	var outb, errb bytes.Buffer
	if progress {
		proc.Stdout = &outb
	}

	// If an input pipe has been set, we set it as stdin for the transcoding
	if t.mediafile.InputPipe() {
		proc.Stdin = t.mediafile.InputPipeReader()
	}

	// If an output pipe has been set, we set it as stdout for the transcoding
	if t.mediafile.OutputPipe() {
		proc.Stdout = t.mediafile.OutputPipeWriter()
	}

	startErr := proc.Start()

	runID, progressCh, doneCh, waitCh := t.attachRun(proc, errStream, stdin)

	go func() {
		// Every exit path closes waitCh exactly once, marking the run fully
		// finished; doneCh and progressCh are also always closed exactly once.
		defer close(waitCh)
		defer close(doneCh)
		defer close(progressCh)

		if startErr != nil {
			doneCh <- fmt.Errorf("failed start ffmpeg (%s) with %s, message %s %s", command, startErr, outb.String(), errb.String())
			t.markEnded(runID)
			t.closePipes()
			return
		}

		if progress {
			// Drain stderr concurrently with Wait, as required by exec.Cmd pipes.
			t.readProgress(errStream, progressCh)
		}

		waitErr := proc.Wait()
		if waitErr != nil {
			waitErr = fmt.Errorf("failed finish ffmpeg (%s) with %s message %s %s", command, waitErr, outb.String(), errb.String())
		}

		// Release any user-supplied input/output pipes so their readers and
		// writers observe an end instead of hanging forever.
		t.closePipes()
		t.markEnded(runID)

		doneCh <- waitErr
	}()

	return doneCh
}

// Stop ends the transcoding process.
//
// It is safe to call Stop when no task was ever started, when the task has
// already finished, or to call it several times: in those cases it returns
// immediately without closing anything twice and without blocking.
//
// For a running task ffmpeg is first asked to quit gracefully through its
// stdin ("q" keypress). If the process does not exit within stopGracePeriod
// (or stdin is an input pipe where the keypress would be treated as media
// data), the process is killed. Stop returns only once the process has exited,
// the progress and error channels have been closed and the media pipes have
// been released, so callers get a deterministic end signal.
func (t *Transcoder) Stop() error {
	t.mu.Lock()
	proc := t.process
	stdin := t.stdStdinPipe
	waitCh := t.waitCh
	ended := t.ended
	inputPipe := false
	if t.mediafile != nil {
		inputPipe = t.mediafile.InputPipe()
	}
	stopOnce := t.stopOnce
	t.mu.Unlock()

	// Nothing running: safe no-op, never blocks.
	if proc == nil || waitCh == nil || ended || stopOnce == nil {
		return nil
	}

	stopOnce.Do(func() {
		// The graceful keypress only works when ffmpeg's stdin is the control
		// pipe created by StdinPipe. With a user input pipe it would be fed to
		// the demuxer, so go straight to the kill fallback.
		if !inputPipe && stdin != nil {
			// Writing must not block Stop if the process is not consuming stdin.
			go func() { _, _ = stdin.Write([]byte("q\n")) }()
		}

		timer := time.NewTimer(stopGracePeriod)
		defer timer.Stop()

		select {
		case <-waitCh:
			// Graceful shutdown completed within the grace period.
		case <-timer.C:
			// The process did not quit on its own. Kill it, then release the
			// media pipes immediately: when stdout is an io.Pipe that nobody is
			// reading, exec's internal copy goroutine stays blocked forever and
			// proc.Wait can never return. Closing the writer unblocks it so the
			// run goroutine can finish, close every channel and reap the process.
			_ = proc.Process.Kill()
			t.closePipes()
			<-waitCh
		}
	})

	return nil
}

// Output Returns the transcoding progress channel.
//
// The channel is closed once the run has finished (and immediately if no run
// has been started), so ranging over it always terminates. When Run is called
// with progress=false no values are ever sent. Reusing the Transcoder creates
// a fresh channel, therefore the second run's progress only reflects the
// second task.
func (t *Transcoder) Output() <-chan Progress {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.progress == nil {
		return closedProgressCh
	}
	return t.progress
}

// attachRun installs the lifecycle state of a new run, fully replacing the
// state of any previous run.
func (t *Transcoder) attachRun(proc *exec.Cmd, errStream io.ReadCloser, stdin io.WriteCloser) (uint64, chan Progress, chan error, chan struct{}) {
	// Generous buffering means a caller that never ranges over Output cannot
	// stall the run for ordinary transcoding lengths; the channel is drained and
	// closed as soon as the process exits regardless.
	progressCh := make(chan Progress, 1024)
	doneCh := make(chan error, 1)
	waitCh := make(chan struct{})
	stopOnce := new(sync.Once)

	t.mu.Lock()
	t.runID++
	runID := t.runID
	t.process = proc
	t.stdErrPipe = errStream
	t.stdStdinPipe = stdin
	t.closeOnce = sync.Once{}
	t.progress = progressCh
	t.waitCh = waitCh
	t.stopOnce = stopOnce
	t.ended = false
	t.mu.Unlock()

	return runID, progressCh, doneCh, waitCh
}

func (t *Transcoder) currentWaitCh() chan struct{} {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.waitCh
}

func (t *Transcoder) markEnded(runID uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Only the latest run may flip the flag; a stale goroutine must not reset
	// the state of a newer run.
	if t.runID == runID {
		t.ended = true
	}
}

// closePipes releases the user-supplied media pipes exactly once per run so
// readers/writers observe EOF instead of hanging.
func (t *Transcoder) closePipes() {
	t.mu.RLock()
	mf := t.mediafile
	t.mu.RUnlock()
	if mf == nil {
		return
	}
	t.closeOnce.Do(func() {
		if mf.InputPipe() && mf.InputPipeReader() != nil {
			_ = mf.InputPipeReader().Close()
		}
		if mf.OutputPipe() && mf.OutputPipeWriter() != nil {
			_ = mf.OutputPipeWriter().Close()
		}
	})
}

func newProgressScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Split(scanCRLF)
	scanner.Buffer(make([]byte, 0, 64), progressBufferSize)
	return scanner
}

// maxProgressRecoveries bounds how many oversized lines the progress reader
// will skip before giving up on the remainder of the stream.
const maxProgressRecoveries = 16

// readProgress scans ffmpeg stderr until EOF (process exit) and forwards parsed
// progress lines into out. Malformed, incomplete or oversized lines are skipped
// but never terminate the reader, and the channel is closed by the caller when
// this returns.
func (t *Transcoder) readProgress(r io.Reader, out chan<- Progress) {
	t.scanProgress(r, out, 0)
}

func (t *Transcoder) scanProgress(r io.Reader, out chan<- Progress, recoveries int) {
	if r == nil || recoveries > maxProgressRecoveries {
		return
	}

	scanner := newProgressScanner(r)

	for scanner.Scan() {
		line := scanner.Text()
		if p, ok := parseProgress(line, t.MediaFile()); ok {
			out <- p
		}
	}

	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		// A single line exceeded progressBufferSize: drop it and keep scanning
		// the remaining output instead of leaking the goroutine or closing the
		// progress channel early.
		t.scanProgress(r, out, recoveries+1)
	}
}

// scanCRLF splits on either '\r' (ffmpeg stats use carriage returns) or '\n'.
func scanCRLF(data []byte, atEOF bool) (advance int, token []byte, spliterror error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	// windows \r\n
	// so  first \r and then \n can remove unexpected line break
	if i := bytes.IndexByte(data, '\r'); i >= 0 {
		// We have a cr terminated line
		return i + 1, data[0:i], nil
	}
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		// We have a full newline-terminated line.
		return i + 1, data[0:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}

	return 0, nil, nil
}

var progressFieldRegex = regexp.MustCompile(`=\s+`)

// parseProgress parses a single ffmpeg stats line. Non-progress, incomplete or
// malformed lines return ok == false and must not interrupt the reader.
func parseProgress(line string, mediaFile *media.File) (Progress, bool) {
	if !strings.Contains(line, "frame=") ||
		!strings.Contains(line, "time=") ||
		!strings.Contains(line, "bitrate=") {
		return Progress{}, false
	}

	st := progressFieldRegex.ReplaceAllString(line, `=`)
	fields := strings.Fields(st)

	var (
		framesProcessed string
		currentTime     string
		currentBitrate  string
		currentSpeed    string
	)

	for _, field := range fields {
		fieldSplit := strings.Split(field, "=")
		if len(fieldSplit) <= 1 {
			continue
		}
		fieldname := fieldSplit[0]
		fieldvalue := fieldSplit[1]

		switch fieldname {
		case "frame":
			framesProcessed = fieldvalue
		case "time":
			currentTime = fieldvalue
		case "bitrate":
			currentBitrate = fieldvalue
		case "speed":
			currentSpeed = fieldvalue
		}
	}

	p := Progress{
		FramesProcessed: framesProcessed,
		CurrentTime:     currentTime,
		CurrentBitrate:  currentBitrate,
		Speed:           currentSpeed,
	}

	timesec := duration.DurToSec(currentTime)
	if mediaFile != nil {
		dursec, _ := strconv.ParseFloat(mediaFile.Metadata().Format.Duration, 64)
		// live stream check
		if dursec != 0 {
			p.Progress = (timesec * 100) / dursec
		}
	}

	return p, true
}

// closedProgressCh is returned by Output when there is no run to read from.
var closedProgressCh = func() chan Progress {
	ch := make(chan Progress)
	close(ch)
	return ch
}()
