// SPDX-FileCopyrightText: 2026 The rivulet Engine Authors
//
// SPDX-License-Identifier: MIT

package media

// cmdStub is the in-process test stand-in for *exec.Cmd: running it re-execs
// the current test binary (TestFakeFFmpegProcess) with fakeFFmpegEnv pointing
// at the fake's state directory, so the transcode pipeline drives a real
// subprocess that nonetheless needs no ffmpeg installed and no shell script.
// It implements ffmpegRunner.

import (
	"context"
	"io"
	"os"
	"os/exec"
)

// cmdStub wraps an *exec.Cmd that launches the fake ffmpeg helper process.
type cmdStub struct {
	cmd    *exec.Cmd
	stderr io.Writer
}

// newCmdStub builds the re-exec command for one ffmpeg invocation. args are
// the argv the production code would pass ffmpeg; the fake ignores most of
// them and uses only the trailing output path. The context is wired exactly
// like exec.CommandContext so a cancelled/deadline request kills the fake
// process the same way it would kill real ffmpeg.
func newCmdStub(ctx context.Context, exe, stateDir string, args []string) *cmdStub {
	cmd := exec.CommandContext(ctx, exe, append([]string{"-test.run=^TestFakeFFmpegProcess$", "--"}, args...)...)
	env := os.Environ()
	env = append(env, fakeFFmpegEnv+"="+stateDir)
	cmd.Env = env
	// The fake writes its log/markers to its state directory, so leave stdout
	// detached; stderr is captured by the caller (the stderrWatch).
	cmd.Stdin = nil
	return &cmdStub{cmd: cmd}
}

// SetStderr routes the fake process's stderr to w (the production stderrWatch
// that recognises the input-truncation markers).
func (c *cmdStub) SetStderr(w io.Writer) {
	c.stderr = w
	c.cmd.Stderr = w
}

// Run starts the fake process and waits for it to finish, mirroring
// (*exec.Cmd).Run.
func (c *cmdStub) Run() error {
	return c.cmd.Run()
}
