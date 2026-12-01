// Copyright 2024 Jelly Terra
// This Source Code Form is subject to the terms of the Mozilla Public License, v. 2.0
// that can be found in the LICENSE file and https://mozilla.org/MPL/2.0/.

package main_test

import (
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yutopp/go-rtmp"
	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

// freePort asks the OS for a currently free TCP port.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// countHandler is a receiving-side RTMP handler counting media frames.
type countHandler struct {
	rtmp.DefaultHandler
	audio atomic.Int64
	video atomic.Int64
}

func (h *countHandler) OnAudio(_ uint32, payload io.Reader) error {
	if _, err := io.Copy(io.Discard, payload); err != nil {
		return err
	}
	h.audio.Add(1)
	return nil
}

func (h *countHandler) OnVideo(_ uint32, payload io.Reader) error {
	if _, err := io.Copy(io.Discard, payload); err != nil {
		return err
	}
	h.video.Add(1)
	return nil
}

// startReceiver runs a local RTMP server that accepts one publisher. It returns
// the dial address, the frame-counting handler, and a stop function that
// actively closes the accepted connection (go-rtmp's Server.Close only shuts
// the listener, so simulating a mid-stream disconnect requires closing the
// connection ourselves).
func startReceiver(t *testing.T) (addr string, h *countHandler, stop func()) {
	t.Helper()
	port := freePort(t)
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	h = &countHandler{}
	var (
		connMu sync.Mutex
		conns  []net.Conn
	)
	srv := rtmp.NewServer(&rtmp.ServerConfig{
		OnConnect: func(conn net.Conn) (io.ReadWriteCloser, *rtmp.ConnConfig) {
			connMu.Lock()
			conns = append(conns, conn)
			connMu.Unlock()
			return conn, &rtmp.ConnConfig{
				Handler: h,
				ControlState: rtmp.StreamControlStateConfig{
					DefaultBandwidthWindowSize: 6 * 1024 * 1024 / 8,
				},
			}
		},
	})
	go func() { _ = srv.Serve(l) }()
	return "127.0.0.1:" + strconv.Itoa(port), h, func() {
		_ = srv.Close()
		connMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connMu.Unlock()
	}
}

// startRejecter reserves a port with no listener behind it, so every RTMP dial
// fails immediately with "connection refused" - the canonical unreachable
// remote for the partial-failure scenario. The reserved listener is closed
// before the address is returned.
func startRejecter(t *testing.T) (addr string, stop func()) {
	t.Helper()
	port := freePort(t)
	return "127.0.0.1:" + strconv.Itoa(port), func() {}
}

// startPioneer builds (once) and launches the actual rtmp-pioneer binary with
// the given profile directory and recording directory, returning its combined
// stdout+stderr output and a stop function that waits for the process to exit.
func startPioneer(t *testing.T, profileDir, recDir string, args ...string) (addr string, logf func() string, stop func()) {
	t.Helper()

	bin := filepath.Join(t.TempDir(), "rtmp-pioneer")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build pioneer: %v\n%s", err, out)
	}

	port := freePort(t)
	cmdArgs := []string{
		"-a", "127.0.0.1:" + strconv.Itoa(port),
		"-p", profileDir,
		"-o", recDir,
	}
	cmdArgs = append(cmdArgs, args...)

	cmd := exec.Command(bin, cmdArgs...)
	var mu sync.Mutex
	var buf bytes.Buffer
	cmd.Stdout = &syncWriter{mu: &mu, buf: &buf}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Wait until the listener is up.
	deadline := time.Now().Add(5 * time.Second)
	addr = "127.0.0.1:" + strconv.Itoa(port)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	logf = func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
	stop = func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	return addr, logf, stop
}

type syncWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// publish connects to pioneer and publishes nFrames audio+video pairs, calling
// onFrame after each pair so tests can interleave failures. It returns the
// client connection for explicit teardown.
func publish(t *testing.T, pioneerAddr, app string, nFrames int, onFrame func(i int)) func() {
	t.Helper()

	client, err := rtmp.Dial("rtmp", pioneerAddr, &rtmp.ConnConfig{})
	if err != nil {
		t.Fatalf("dial pioneer: %v", err)
	}
	if err := client.Connect(&rtmpmsg.NetConnectionConnect{
		Command: rtmpmsg.NetConnectionConnectCommand{
			App:   app,
			TCURL: "rtmp://" + pioneerAddr + "/" + app,
		},
	}); err != nil {
		_ = client.Close()
		t.Fatalf("connect pioneer: %v", err)
	}
	stream, err := client.CreateStream(&rtmpmsg.NetConnectionCreateStream{}, 128)
	if err != nil {
		_ = client.Close()
		t.Fatalf("create stream: %v", err)
	}
	if err := stream.Publish(&rtmpmsg.NetStreamPublish{
		PublishingName: "test",
		PublishingType: "live",
	}); err != nil {
		_ = client.Close()
		t.Fatalf("publish: %v", err)
	}

	go func() {
		// 0x2F: MP3 sound format, so go-flv treats the remainder as opaque data
		// without requiring an AAC sequence header. 0x12: keyframe + non-AVC
		// (Sorensen) codec, likewise opaque. Keeping the payload decodable is
		// what lets the local FLV recording endpoint accept these frames.
		audioPayload := []byte{0x2F, 0x01, 0x02, 0x03}
		videoPayload := []byte{0x12, 0x01, 0x02, 0x03}
		for i := 0; i < nFrames; i++ {
			if err := stream.Write(5, uint32(i*40), &rtmpmsg.AudioMessage{
				Payload: bytes.NewReader(audioPayload),
			}); err != nil {
				return
			}
			if err := stream.Write(6, uint32(i*40), &rtmpmsg.VideoMessage{
				Payload: bytes.NewReader(videoPayload),
			}); err != nil {
				return
			}
			if onFrame != nil {
				onFrame(i)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	return func() {
		_ = stream.Close()
		_ = client.Close()
	}
}

func writeProfile(t *testing.T, dir, name string, remotes []map[string]string, recording bool) {
	t.Helper()
	var b strings.Builder
	b.WriteString("{\n  \"recording\": ")
	b.WriteString(strconv.FormatBool(recording))
	b.WriteString(",\n  \"remotes\": [\n")
	for i, r := range remotes {
		b.WriteString("    {\"host\": \"")
		b.WriteString(r["host"])
		b.WriteString("\", \"path\": \"live\", \"key\": \"test\"}")
		if i < len(remotes)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("  ]\n}\n")
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Scenario 1 (acceptance): one remote refuses connections, one remote accepts,
// recording is on. Pioneer must skip the refused remote, keep the session alive
// and deliver every frame to the healthy remote and the recording file.
func TestE2E_PartialConnectFailureIsSkipped(t *testing.T) {
	profileDir := t.TempDir()
	recDir := t.TempDir()

	rejectAddr, stopReject := startRejecter(t)
	defer stopReject()
	goodAddr, goodHandler, stopGood := startReceiver(t)
	defer stopGood()

	writeProfile(t, profileDir, "partial", []map[string]string{
		{"host": rejectAddr},
		{"host": goodAddr},
	}, true)

	pioneerPort, logs, stopPioneer := startPioneer(t, profileDir, recDir)
	defer stopPioneer()

	stopPub := publish(t, pioneerPort, "profile/partial", 25, nil)
	time.Sleep(800 * time.Millisecond)
	stopPub()
	time.Sleep(300 * time.Millisecond)

	out := logs()

	if !strings.Contains(out, "skipped") {
		t.Errorf("logs must show the refused endpoint being skipped\n%s", out)
	}
	if !strings.Contains(out, "established") {
		t.Errorf("logs must show the healthy endpoints established\n%s", out)
	}
	if strings.Contains(out, "All endpoints unavailable") {
		t.Errorf("session must continue, not terminate\n%s", out)
	}
	if !strings.Contains(out, "Closed.") {
		t.Errorf("logs must show clean teardown\n%s", out)
	}
	if got := goodHandler.audio.Load(); got == 0 {
		t.Errorf("healthy remote must receive audio frames, got %d", got)
	}
	if got := goodHandler.video.Load(); got == 0 {
		t.Errorf("healthy remote must receive video frames, got %d", got)
	}

	entries, err := os.ReadDir(recDir)
	if err != nil {
		t.Fatal(err)
	}
	var recFile string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".flv") {
			recFile = filepath.Join(recDir, e.Name())
			// Re-stat through the path: on Windows the DirEntry info can be
			// stale for a handle that is still open and being written.
			info, err := os.Stat(recFile)
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() == 0 {
				t.Errorf("recording file %s must contain data", e.Name())
			}
		}
	}
	if recFile == "" {
		t.Errorf("a recording .flv file must be created and closed in %s", recDir)
	}

	t.Logf("pioneer session log:\n%s", out)
}

// Scenario 2 (acceptance): the healthy remote disconnects mid-stream. Pioneer
// must deactivate only that endpoint and keep writing to the recording file;
// once every endpoint is gone the session ends with an observable error.
func TestE2E_RemoteDisconnectMidStreamIsIsolated(t *testing.T) {
	profileDir := t.TempDir()
	recDir := t.TempDir()

	flakyAddr, flakyHandler, stopFlaky := startReceiver(t)
	defer stopFlaky()

	writeProfile(t, profileDir, "flaky", []map[string]string{
		{"host": flakyAddr},
	}, true)

	pioneerPort, logs, stopPioneer := startPioneer(t, profileDir, recDir)
	defer stopPioneer()

	stopPub := publish(t, pioneerPort, "profile/flaky", 100, func(i int) {
		if i == 10 {
			stopFlaky() // remote drops away in the middle of the stream
		}
	})
	defer stopPub()

	// Wait for the deactivation log proving the dead remote was isolated.
	deadline := time.Now().Add(8 * time.Second)
	var out string
	for time.Now().Before(deadline) {
		out = logs()
		if strings.Contains(out, "deactivated after write failure") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if !strings.Contains(out, "deactivated after write failure") {
		t.Fatalf("logs must show the flaky endpoint being deactivated\n%s", out)
	}

	// Recording is still an active endpoint: the session continues and the
	// publisher keeps sending. Give it more time and confirm the recording file
	// grows after the remote died, proving isolation.
	entries, _ := os.ReadDir(recDir)
	if len(entries) == 0 {
		t.Fatalf("recording file expected in %s\npioneer log:\n%s", recDir, logs())
	}
	info1, _ := os.Stat(filepath.Join(recDir, entries[0].Name()))
	time.Sleep(500 * time.Millisecond)
	entries2, _ := os.ReadDir(recDir)
	info2, _ := os.Stat(filepath.Join(recDir, entries2[0].Name()))
	if info2.Size() <= info1.Size() {
		t.Errorf("recording must keep growing after remote failure: %d -> %d\npioneer log:\n%s",
			info1.Size(), info2.Size(), logs())
	}
	t.Logf("flaky remote received before disconnect: audio=%d video=%d",
		flakyHandler.audio.Load(), flakyHandler.video.Load())
	t.Logf("pioneer session log:\n%s", logs())
}

// Scenario 3: every remote refuses and recording is off: the session must end
// with an observable error rather than silently running with no sink.
func TestE2E_AllRemotesFailSessionEnds(t *testing.T) {
	profileDir := t.TempDir()
	recDir := t.TempDir()

	rejectA, stopA := startRejecter(t)
	defer stopA()
	rejectB, stopB := startRejecter(t)
	defer stopB()

	writeProfile(t, profileDir, "allfail", []map[string]string{
		{"host": rejectA},
		{"host": rejectB},
	}, false)

	pioneerPort, logs, stopPioneer := startPioneer(t, profileDir, recDir)
	defer stopPioneer()

	stopPub := publish(t, pioneerPort, "profile/allfail", 5, nil)
	defer stopPub()

	deadline := time.Now().Add(8 * time.Second)
	var out string
	for time.Now().Before(deadline) {
		out = logs()
		if strings.Contains(out, "no endpoint available") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(out, "no endpoint available") {
		t.Fatalf("session must fail observably when no endpoint establishes\n%s", out)
	}
	if c := strings.Count(out, "skipped"); c < 2 {
		t.Fatalf("both remotes must be logged as skipped, got %d\n%s", c, out)
	}
	t.Logf("pioneer session log:\n%s", out)
}
