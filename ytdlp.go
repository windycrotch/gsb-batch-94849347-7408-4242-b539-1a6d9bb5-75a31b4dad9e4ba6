package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

// reapTimeout bounds how long Close waits for processes to actually die
// after being killed, so a misbehaving process can never stall a request
// (or the server shutdown) indefinitely.
const reapTimeout = 5 * time.Second

// YtDlp wraps yt-dlp binary execution.
type YtDlp struct {
	Path   string
	FFmpeg string

	// OnStart, when set, is invoked with every StreamResult whose processes
	// have been started successfully. It is intended for tests/observability.
	OnStart func(*StreamResult)
}

// StreamResult holds the streaming output and process management.
//
// The lifetime of the two child processes (yt-dlp and ffmpeg) is strictly
// bound to the StreamResult: Close terminates and reaps both, is idempotent
// and safe to call concurrently.
type StreamResult struct {
	Stdout io.ReadCloser

	ytdlp  *exec.Cmd
	ffmpeg *exec.Cmd

	// stdoutFile is the read end of the pipe ffmpeg writes to. It is kept so
	// Close can close it and unblock any in-flight reader.
	stdoutFile *os.File
	// stdinFile is the write end of the pipe ffmpeg reads from. Closing it
	// when yt-dlp exits delivers EOF to ffmpeg.
	stdinFile *os.File

	// stderr captured from the two children, used for error messages.
	ytdlpStderr  *tailBuffer
	ffmpegStderr *tailBuffer

	// monitorDone is closed once both child processes have been Wait()ed.
	monitorDone chan struct{}

	// waitDone is closed once the monitor has reaped both processes; waitErr
	// is published just before it and is safe to read afterwards.
	waitDone chan struct{}
	waitErr  error

	closeOnce sync.Once

	// closed is set the first time Close runs: anything observed afterwards
	// is a consequence of our own cancellation, not an upstream failure.
	closed atomic.Bool
}

// tailBuffer keeps the last 4 KiB written to it. It is safe for concurrent
// use: exec only writes from one goroutine while readers may call String()
// after the process exited, but the lock makes the contract explicit.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 4096 {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-4096:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(bytes.TrimSpace(t.buf))
}

// Stream starts yt-dlp piped to ffmpeg and returns a reader for the MP3
// stream. Cancelling ctx (or calling Close) terminates and reaps both
// processes. The caller must call Close() when done; it is idempotent and
// safe to invoke concurrently.
func (y *YtDlp) Stream(ctx context.Context, url string) (*StreamResult, error) {
	// yt-dlp command to fetch audio
	ytdlpCmd := exec.CommandContext(ctx, y.Path,
		"-f", "bestaudio[ext=m4a]/bestaudio",
		"--no-part",
		"--no-playlist",
		"--quiet",
		"--no-warnings",
		"-o", "-",
		url,
	)

	// ffmpeg command to convert to MP3 stream
	ffmpegPath := y.FFmpeg
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	ffmpegCmd := exec.CommandContext(ctx, ffmpegPath,
		"-i", "pipe:0", // Read from stdin
		"-f", "mp3", // Output format
		"-acodec", "libmp3lame",
		"-ab", "128k", // Bitrate
		"-ar", "44100", // Sample rate
		"-ac", "2", // Stereo
		"-", // Output to stdout
	)

	ytdlpStderr := &tailBuffer{}
	ffmpegStderr := &tailBuffer{}
	ytdlpCmd.Stderr = ytdlpStderr
	ffmpegCmd.Stderr = ffmpegStderr

	// StdoutPipe/StdinPipe create OS pipes with inheritable handles where the
	// platform requires it (notably Windows), so a plain os.Pipe cannot be
	// wired into Stdout/Stdin directly.
	ytdlpOut, err := ytdlpCmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	ffmpegOut, err := ffmpegCmd.StdoutPipe()
	if err != nil {
		_ = ytdlpOut.Close()
		return nil, err
	}
	// ffmpeg reads directly from yt-dlp's stdout pipe. Assigned before Start
	// (like the original design); the parent keeps the write end so it can
	// close it to force EOF into ffmpeg once yt-dlp exits.
	ffmpegCmd.Stdin = ytdlpOut
	stdinFile := ytdlpOut.(*os.File)

	result := &StreamResult{
		Stdout:       ffmpegOut,
		stdoutFile:   ffmpegOut.(*os.File),
		stdinFile:    stdinFile,
		ytdlp:        ytdlpCmd,
		ffmpeg:       ffmpegCmd,
		ytdlpStderr:  ytdlpStderr,
		ffmpegStderr: ffmpegStderr,
		monitorDone:  make(chan struct{}),
		waitDone:     make(chan struct{}),
	}

	// Start both processes. Any failure from here on must tear down everything
	// that may already have been started.
	if err := ytdlpCmd.Start(); err != nil {
		result.cleanupPipes()
		return nil, err
	}
	if err := ffmpegCmd.Start(); err != nil {
		result.killAndReapStarted()
		result.cleanupPipes()
		return nil, err
	}

	// The parent only keeps the ffmpeg stdout read end. The write end feeding
	// ffmpeg's stdin belongs to the parent as well until yt-dlp exits: closing
	// it then is what delivers EOF to ffmpeg.

	go result.monitor()

	if y.OnStart != nil {
		y.OnStart(result)
	}

	return result, nil
}

// monitor waits for both child processes, propagates exits across the chain
// and closes the output pipe so readers observe EOF. It is the single place
// where Wait() is called. waitDone is always closed before monitorDone.
func (s *StreamResult) monitor() {
	defer close(s.monitorDone)

	ytdlpDone := make(chan struct{})
	ffmpegDone := make(chan struct{})

	var ytdlpErr, ffmpegErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(ytdlpDone)
		ytdlpErr = s.ytdlp.Wait()
	}()
	go func() {
		defer wg.Done()
		defer close(ffmpegDone)
		ffmpegErr = s.ffmpeg.Wait()
	}()

	ytdlpExited := false
	ffmpegExited := false
	for !ytdlpExited || !ffmpegExited {
		select {
		case <-ytdlpDone:
			if ytdlpExited {
				continue
			}
			ytdlpExited = true
			// yt-dlp stopped: signal EOF to ffmpeg. If ffmpeg is still running
			// and ignores EOF (stuck), terminate it so the request can finish.
			s.stdinFile.Close()
			if !ffmpegExited {
				select {
				case <-ffmpegDone:
					ffmpegExited = true
				case <-time.After(reapTimeout):
					s.killProcess(s.ffmpeg)
				}
			}
		case <-ffmpegDone:
			if ffmpegExited {
				continue
			}
			ffmpegExited = true
			// ffmpeg stopped first: yt-dlp may keep writing into a pipe nobody
			// reads. Kill it so it cannot linger and waste bandwidth/handles.
			if !ytdlpExited {
				s.killProcess(s.ytdlp)
			}
		}
	}

	// Both processes have been Wait()ed. Publish the joined upstream error
	// and close the reader end to unblock any in-flight Read on Stdout.
	wg.Wait()
	var joined error
	if err := s.processError("yt-dlp", ytdlpErr, s.ytdlpStderr); err != nil {
		joined = errors.Join(joined, err)
	}
	if err := s.processError("ffmpeg", ffmpegErr, s.ffmpegStderr); err != nil {
		joined = errors.Join(joined, err)
	}
	s.waitErr = joined
	_ = s.stdoutFile.Close()
	close(s.waitDone)
}

// processError converts a Wait error into a descriptive error, treating
// signal/kill deaths that result from our own cleanup as non-errors.
func (s *StreamResult) processError(name string, err error, stderr *tailBuffer) error {
	if err == nil {
		return nil
	}
	if s.closed.Load() || isKilledByContext(err) {
		return nil
	}
	msg := name + " exited with error: " + err.Error()
	if tail := stderr.String(); tail != "" {
		msg += " (" + tail + ")"
	}
	return errors.New(msg)
}

// isKilledByContext reports whether the process died because CommandContext
// killed it (SIGKILL on Unix, forced termination on Windows).
func isKilledByContext(err error) bool {
	if err == nil {
		return false
	}
	// Unix: exec wraps the SIGKILL delivered by CommandContext as
	// "signal: killed".
	if err.Error() == "signal: killed" {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// Windows: a forcibly terminated process reports exit code -1.
		if exitErr.ExitCode() == -1 {
			return true
		}
	}
	return false
}

// killProcess kills a single process if it still exists; errors are ignored
// because the only meaningful error here is "already gone".
func (s *StreamResult) killProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

// killAndReapStarted is used on the start-failure path where no monitor exists.
func (s *StreamResult) killAndReapStarted() {
	for _, cmd := range []*exec.Cmd{s.ytdlp, s.ffmpeg} {
		if cmd == nil || cmd.Process == nil {
			continue
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
}

func (s *StreamResult) cleanupPipes() {
	if s.stdinFile != nil {
		s.stdinFile.Close()
	}
	if s.stdoutFile != nil {
		s.stdoutFile.Close()
	}
}

// Close terminates and reaps both child processes and releases every pipe.
// It is idempotent and safe for concurrent use: only the first call performs
// the cleanup and it returns within the reap timeout. Upstream process
// failures are intentionally not returned here - callers query them via Err().
func (s *StreamResult) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)

		s.killProcess(s.ytdlp)
		s.killProcess(s.ffmpeg)
		// Closing the write end and the reader end unblocks stuck children
		// (broken pipe) and any in-flight Read on Stdout.
		if s.stdinFile != nil {
			_ = s.stdinFile.Close()
		}
		if s.stdoutFile != nil {
			_ = s.stdoutFile.Close()
		}

		// Bounded wait for the monitor to finish reaping. monitorDone is
		// deferred, so waitErr/waitDone are already published by the time it
		// fires. The timeout is a backstop against a wedged OS wait, ensuring
		// a request (and the server shutdown) can never block indefinitely.
		select {
		case <-s.monitorDone:
		case <-time.After(reapTimeout):
		}
	})
	return nil
}

// Err returns the upstream failure (if any): a non-zero exit of yt-dlp or
// ffmpeg that was not caused by Close/context cancellation. It blocks until
// both processes have been reaped.
func (s *StreamResult) Err() error {
	if s.waitDone == nil {
		return nil
	}
	<-s.waitDone
	return s.waitErr
}

// YtDlpPID and FFmpegPID expose the child process PIDs for tests and
// diagnostics. They return -1 when the process is not running.
func (s *StreamResult) YtDlpPID() int {
	if s.ytdlp != nil && s.ytdlp.Process != nil {
		return s.ytdlp.Process.Pid
	}
	return -1
}

func (s *StreamResult) FFmpegPID() int {
	if s.ffmpeg != nil && s.ffmpeg.Process != nil {
		return s.ffmpeg.Process.Pid
	}
	return -1
}
