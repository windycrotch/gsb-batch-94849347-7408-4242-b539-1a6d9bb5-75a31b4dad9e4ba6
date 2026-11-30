package oss

import (
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"testing"
)

// fakeAudio builds an Audio whose ioctl calls are served by fn/fnI, without a
// real device. When fnI is nil it returns a fixed, valid audioBufInfo.
func fakeAudio(t *testing.T, mode int, fn func(fd uintptr, req uint, val int) (int, error), fnI func(fd uintptr, req uint) (audioBufInfo, error)) *Audio {
	t.Helper()

	if fnI == nil {
		fnI = func(fd uintptr, req uint) (audioBufInfo, error) {
			return audioBufInfo{fragstotal: 4, fragsize: 1024, bytes: 2048}, nil
		}
	}

	return &Audio{mode: mode, ioctlFn: fn, ioctlIFn: fnI}
}

// recordingMixer records every ioctl request/value it receives.
type recordingMixer struct {
	requests []uint
	values   []int
	out      map[uint]int
	err      map[uint]error
}

func (r *recordingMixer) ioctl(fd uintptr, req uint, val int) (int, error) {
	r.requests = append(r.requests, req)
	r.values = append(r.values, val)

	if err, ok := r.err[req]; ok {
		return 0, err
	}

	if v, ok := r.out[req]; ok {
		return v, nil
	}

	return val, nil
}

func TestAudioClosedOperations(t *testing.T) {
	for _, mode := range []int{os.O_RDONLY, os.O_WRONLY, os.O_RDWR} {
		a := fakeAudio(t, mode, nil, nil)

		if err := a.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		if !errors.Is(a.Close(), ErrClosed) {
			t.Errorf("mode %v: second Close = %v, want ErrClosed", mode, a.Close())
		}

		if a.Playing() || a.Recording() {
			t.Errorf("mode %v: flags must be false after Close", mode)
		}

		checks := map[string]func() error{
			"Caps":               func() error { _, err := a.Caps(); return err },
			"Formats":            func() error { _, err := a.Formats(); return err },
			"Nonblock":           func() error { _, err := a.Nonblock(); return err },
			"Format":             func() error { _, err := a.Format(AfmtS16Le); return err },
			"Samplerate":         func() error { _, err := a.Samplerate(44100); return err },
			"Channels":           func() error { _, err := a.Channels(2); return err },
			"SetBufferSize":      func() error { return a.SetBufferSize(4, 10) },
			"BufferSize":         func() error { _, err := a.BufferSize(); return err },
			"RecordedBufferSize": func() error { _, err := a.RecordedBufferSize(); return err },
			"UnplayedBufferSize": func() error { _, err := a.UnplayedBufferSize(); return err },
			"Delay":              func() error { _, err := a.Delay(); return err },
			"Start":              func() error { return a.Start() },
			"Post":               func() error { return a.Post() },
			"Reset":              func() error { return a.Reset() },
			"Sync":               func() error { return a.Sync() },
			"Write":              func() error { _, err := a.Write([]byte{1, 2}); return err },
			"Read":               func() error { _, err := a.Read(make([]byte, 2)); return err },
		}

		for name, call := range checks {
			if err := call(); !errors.Is(err, ErrClosed) {
				t.Errorf("mode %v: %s on closed device = %v, want ErrClosed", mode, name, err)
			}
		}
	}
}

func TestAudioDirectionGuards(t *testing.T) {
	capture := fakeAudio(t, os.O_RDONLY, nil, nil)
	if _, err := capture.Write([]byte{0}); !errors.Is(err, ErrNotPlayback) {
		t.Errorf("Write on capture device: got %v, want ErrNotPlayback", err)
	}
	if _, err := capture.UnplayedBufferSize(); !errors.Is(err, ErrNotPlayback) {
		t.Errorf("UnplayedBufferSize on capture: got %v, want ErrNotPlayback", err)
	}
	if _, err := capture.Delay(); !errors.Is(err, ErrNotPlayback) {
		t.Errorf("Delay on capture: got %v, want ErrNotPlayback", err)
	}
	if capture.Playing() || capture.Recording() {
		t.Error("direction guard failures must not change state flags")
	}

	playback := fakeAudio(t, os.O_WRONLY, nil, nil)
	if _, err := playback.Read(make([]byte, 2)); !errors.Is(err, ErrNotCapture) {
		t.Errorf("Read on playback device: got %v, want ErrNotCapture", err)
	}
	if _, err := playback.RecordedBufferSize(); !errors.Is(err, ErrNotCapture) {
		t.Errorf("RecordedBufferSize on playback: got %v, want ErrNotCapture", err)
	}
	if playback.Playing() || playback.Recording() {
		t.Error("direction guard failures must not change state flags")
	}
}

func TestStartFailureKeepsStateAndRetries(t *testing.T) {
	var triggers []int
	fail := true
	a := fakeAudio(t, os.O_RDWR, func(fd uintptr, req uint, val int) (int, error) {
		if req == sndctlDspSettrigger {
			if fail {
				return 0, syscall.EPIPE
			}

			triggers = append(triggers, val)
		}

		return 0, nil
	}, nil)

	if err := a.Start(); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("Start: got %v, want EPIPE", err)
	}

	if a.Playing() || a.Recording() {
		t.Error("failed Start must not set state flags")
	}

	fail = false
	if err := a.Start(); err != nil {
		t.Fatalf("retry Start: %v", err)
	}

	if !a.Playing() || !a.Recording() {
		t.Error("successful Start on duplex must set both flags")
	}

	if len(triggers) != 1 || triggers[0] != pcmEnableInput|pcmEnableOutput {
		t.Errorf("trigger: got %v, want [%d]", triggers, pcmEnableInput|pcmEnableOutput)
	}
}

func TestStartTriggerMaskPerMode(t *testing.T) {
	cases := []struct {
		mode       int
		want       int
		wantPlay   bool
		wantRecord bool
	}{
		{os.O_WRONLY, pcmEnableOutput, true, false},
		{os.O_RDONLY, pcmEnableInput, false, true},
		{os.O_RDWR, pcmEnableInput | pcmEnableOutput, true, true},
	}

	for _, tc := range cases {
		var got int
		a := fakeAudio(t, tc.mode, func(fd uintptr, req uint, val int) (int, error) {
			if req == sndctlDspSettrigger {
				got = val
			}

			return 0, nil
		}, nil)

		if err := a.Start(); err != nil {
			t.Fatalf("mode %v: Start: %v", tc.mode, err)
		}

		if got != tc.want {
			t.Errorf("mode %v: trigger = %d, want %d", tc.mode, got, tc.want)
		}

		if a.Playing() != tc.wantPlay || a.Recording() != tc.wantRecord {
			t.Errorf("mode %v: flags = %v/%v, want %v/%v", tc.mode, a.Playing(), a.Recording(), tc.wantPlay, tc.wantRecord)
		}
	}
}

func TestWriteSuccessSetsPlaying(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	a := &Audio{file: w, mode: os.O_WRONLY, ioctlFn: func(fd uintptr, req uint, val int) (int, error) {
		return 0, nil
	}}

	if n, err := a.Write([]byte{1, 2, 3, 4}); err != nil || n != 4 {
		t.Fatalf("Write: n=%d err=%v", n, err)
	}

	if !a.Playing() {
		t.Error("successful Write must set Playing")
	}

	if a.Recording() {
		t.Error("Write must not set Recording")
	}
}

func TestWriteHardErrorStopsPlaybackOnly(t *testing.T) {
	var triggers []int
	a := &Audio{
		mode:      os.O_RDWR,
		playing:   true,
		recording: true,
		ioctlFn: func(fd uintptr, req uint, val int) (int, error) {
			if req == sndctlDspSettrigger {
				triggers = append(triggers, val)
			}

			return 0, nil
		},
		writeFn: func(b []byte) (int, error) {
			return 0, syscall.EPIPE
		},
	}

	if _, err := a.Write([]byte{1, 2}); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("Write: got %v, want EPIPE", err)
	}

	if a.Playing() {
		t.Error("hard Write failure must clear Playing once the trigger stopped")
	}

	if !a.Recording() {
		t.Error("hard Write failure must leave the capture direction untouched")
	}

	// The stop trigger must keep capture enabled and disable playback only.
	if len(triggers) != 1 || triggers[0] != pcmEnableInput {
		t.Errorf("stop trigger: got %v, want [%d]", triggers, pcmEnableInput)
	}

	// The device must be recoverable: Start works again from the clean state.
	if err := a.Start(); err != nil {
		t.Fatalf("Start after hard failure: %v", err)
	}

	if !a.Playing() || !a.Recording() {
		t.Error("Start must restore both directions after recovery")
	}
}

func TestReadHardErrorStopsCaptureOnly(t *testing.T) {
	var triggers []int
	a := &Audio{
		mode:      os.O_RDWR,
		playing:   true,
		recording: true,
		ioctlFn: func(fd uintptr, req uint, val int) (int, error) {
			if req == sndctlDspSettrigger {
				triggers = append(triggers, val)
			}

			return 0, nil
		},
		readFn: func(b []byte) (int, error) {
			return 0, io.EOF
		},
	}

	if _, err := a.Read(make([]byte, 4)); !errors.Is(err, io.EOF) {
		t.Fatalf("Read: got %v, want EOF", err)
	}

	if a.Recording() {
		t.Error("hard Read failure must clear Recording once the trigger stopped")
	}

	if !a.Playing() {
		t.Error("hard Read failure must leave the playback direction untouched")
	}

	if len(triggers) != 1 || triggers[0] != pcmEnableOutput {
		t.Errorf("stop trigger: got %v, want [%d]", triggers, pcmEnableOutput)
	}
}

func TestReadSuccessSetsRecording(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if _, err := w.Write([]byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	w.Close()

	a := &Audio{file: r, mode: os.O_RDONLY, ioctlFn: func(fd uintptr, req uint, val int) (int, error) {
		return 0, nil
	}}

	buf := make([]byte, 4)
	if n, err := a.Read(buf); err != nil || n != 4 {
		t.Fatalf("Read: n=%d err=%v", n, err)
	}

	if !a.Recording() {
		t.Error("successful Read must set Recording")
	}
}

func TestIsTransientError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{syscall.EAGAIN, true},
		{syscall.EWOULDBLOCK, true},
		{syscall.EINTR, true},
		{syscall.EPIPE, false},
		{io.EOF, false},
		{nil, false},
	}

	for _, tc := range cases {
		if got := isTransientError(tc.err); got != tc.want {
			t.Errorf("isTransientError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestTransientErrorsKeepState(t *testing.T) {
	t.Run("write EAGAIN", func(t *testing.T) {
		var triggerCalls int
		a := &Audio{
			mode:      os.O_WRONLY,
			playing:   true,
			recording: false,
			ioctlFn: func(fd uintptr, req uint, val int) (int, error) {
				triggerCalls++
				return 0, nil
			},
			writeFn: func(b []byte) (int, error) {
				return 0, syscall.EAGAIN
			},
		}

		if _, err := a.Write([]byte{1}); !errors.Is(err, syscall.EAGAIN) {
			t.Fatalf("Write: got %v, want EAGAIN", err)
		}

		if !a.Playing() {
			t.Error("transient Write failure must keep Playing")
		}

		if triggerCalls != 0 {
			t.Errorf("transient failure must not touch the trigger, got %d calls", triggerCalls)
		}
	})

	t.Run("read EINTR", func(t *testing.T) {
		var triggerCalls int
		a := &Audio{
			mode:      os.O_RDONLY,
			recording: true,
			ioctlFn: func(fd uintptr, req uint, val int) (int, error) {
				triggerCalls++
				return 0, nil
			},
			readFn: func(b []byte) (int, error) {
				return 0, syscall.EINTR
			},
		}

		if _, err := a.Read(make([]byte, 4)); !errors.Is(err, syscall.EINTR) {
			t.Fatalf("Read: got %v, want EINTR", err)
		}

		if !a.Recording() {
			t.Error("transient Read failure must keep Recording")
		}

		if triggerCalls != 0 {
			t.Errorf("transient failure must not touch the trigger, got %d calls", triggerCalls)
		}
	})

	t.Run("partial write still confirms playback", func(t *testing.T) {
		a := &Audio{
			mode: os.O_WRONLY,
			ioctlFn: func(fd uintptr, req uint, val int) (int, error) {
				t.Fatalf("successful write must not issue ioctls")
				return 0, nil
			},
			writeFn: func(b []byte) (int, error) {
				return 1, nil
			},
		}

		n, err := a.Write([]byte{1, 2, 3, 4})
		if err != nil || n != 1 {
			t.Fatalf("Write: n=%d err=%v", n, err)
		}

		if !a.Playing() {
			t.Error("a partial successful Write must still set Playing")
		}
	})
}

func TestResetStateMachine(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		var reqs []uint
		var triggers []int
		a := fakeAudio(t, os.O_RDWR, func(fd uintptr, req uint, val int) (int, error) {
			reqs = append(reqs, req)
			if req == sndctlDspSettrigger {
				triggers = append(triggers, val)
			}

			return 0, nil
		}, nil)
		a.playing = true
		a.recording = true

		if err := a.Reset(); err != nil {
			t.Fatalf("Reset: %v", err)
		}

		if a.Playing() || a.Recording() {
			t.Error("Reset must clear both flags")
		}

		if len(reqs) < 2 || reqs[0] != sndctlDspReset || reqs[1] != sndctlDspSettrigger {
			t.Errorf("Reset ioctl order: got %v", reqs)
		}

		if len(triggers) != 1 || triggers[0] != 0 {
			t.Errorf("Reset trigger: got %v, want [0]", triggers)
		}

		// A fresh Start must work after Reset.
		if err := a.Start(); err != nil {
			t.Fatalf("Start after Reset: %v", err)
		}
	})

	t.Run("reset ioctl fails", func(t *testing.T) {
		a := fakeAudio(t, os.O_RDWR, func(fd uintptr, req uint, val int) (int, error) {
			if req == sndctlDspReset {
				return 0, syscall.EIO
			}

			return 0, nil
		}, nil)
		a.playing = true
		a.recording = true

		if err := a.Reset(); !errors.Is(err, syscall.EIO) {
			t.Fatalf("Reset: got %v, want EIO", err)
		}

		if !a.Playing() || !a.Recording() {
			t.Error("failed Reset must leave the flags untouched")
		}
	})

	t.Run("trigger clear fails", func(t *testing.T) {
		a := fakeAudio(t, os.O_RDWR, func(fd uintptr, req uint, val int) (int, error) {
			if req == sndctlDspSettrigger {
				return 0, syscall.EINVAL
			}

			return 0, nil
		}, nil)
		a.playing = true
		a.recording = true

		if err := a.Reset(); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("Reset: got %v, want EINVAL", err)
		}

		if !a.Playing() || !a.Recording() {
			t.Error("Reset whose trigger clear failed must leave the flags untouched")
		}
	})
}

func TestSetBufferSizeValidation(t *testing.T) {
	var setArgs []int
	a := fakeAudio(t, os.O_WRONLY, func(fd uintptr, req uint, val int) (int, error) {
		if req == sndctlDspSetfragment {
			setArgs = append(setArgs, val)
		}

		return 0, nil
	}, nil)

	bad := []struct {
		fragments, fragsize int
	}{
		{0, 10},
		{1, 10},
		{-1, 10},
		{0x8000, 10},
		{4, 0},
		{4, 3},
		{4, 17},
		{4, -1},
	}

	for _, tc := range bad {
		if err := a.SetBufferSize(tc.fragments, tc.fragsize); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("SetBufferSize(%d, %d): got %v, want ErrInvalidArgument", tc.fragments, tc.fragsize, err)
		}
	}

	good := []struct {
		fragments, fragsize, want int
	}{
		{2, 4, (2 << 16) | 4},
		{0x7fff, 16, (0x7fff << 16) | 16},
		{16, 10, (16 << 16) | 10},
	}

	for _, tc := range good {
		if err := a.SetBufferSize(tc.fragments, tc.fragsize); err != nil {
			t.Errorf("SetBufferSize(%d, %d): %v", tc.fragments, tc.fragsize, err)
		}

		if len(setArgs) == 0 || setArgs[len(setArgs)-1] != tc.want {
			t.Errorf("SetBufferSize(%d, %d): ioctl arg = %v, last want %d", tc.fragments, tc.fragsize, setArgs, tc.want)
		}
	}

	if len(setArgs) != len(good) {
		t.Errorf("invalid combinations must never reach the ioctl, got %d calls", len(setArgs))
	}
}

func TestBufferSizeDirection(t *testing.T) {
	var reqs []uint
	fnI := func(fd uintptr, req uint) (audioBufInfo, error) {
		reqs = append(reqs, req)
		return audioBufInfo{fragstotal: 4, fragsize: 1024, bytes: 2048}, nil
	}

	ro := fakeAudio(t, os.O_RDONLY, nil, fnI)
	size, err := ro.BufferSize()
	if err != nil {
		t.Fatal(err)
	}

	if size != 4*1024 {
		t.Errorf("capture BufferSize = %d, want %d", size, 4*1024)
	}

	if reqs[len(reqs)-1] != sndctlDspGetispace {
		t.Error("read-only device must query the input (capture) space")
	}

	wo := fakeAudio(t, os.O_WRONLY, nil, fnI)
	size, err = wo.BufferSize()
	if err != nil {
		t.Fatal(err)
	}

	if size != 4*1024 {
		t.Errorf("playback BufferSize = %d, want %d", size, 4*1024)
	}

	if reqs[len(reqs)-1] != sndctlDspGetospace {
		t.Error("write-only device must query the output (playback) space")
	}

	rw := fakeAudio(t, os.O_RDWR, nil, fnI)
	if _, err := rw.BufferSize(); err != nil {
		t.Fatal(err)
	}

	if reqs[len(reqs)-1] != sndctlDspGetospace {
		t.Error("duplex BufferSize must report the playback capacity")
	}

	// RecordedBufferSize reports the ready bytes, UnplayedBufferSize the free output space.
	rec, err := rw.RecordedBufferSize()
	if err != nil {
		t.Fatal(err)
	}

	if rec != 2048 {
		t.Errorf("RecordedBufferSize = %d, want 2048", rec)
	}

	unplayed, err := rw.UnplayedBufferSize()
	if err != nil {
		t.Fatal(err)
	}

	if unplayed != 4*1024-2048 {
		t.Errorf("UnplayedBufferSize = %d, want %d", unplayed, 4*1024-2048)
	}
}

func TestMixerVolumeControlMissing(t *testing.T) {
	rec := &recordingMixer{
		out: map[uint]int{
			// Only the master volume (control 0) exists.
			soundMixerReadDevmask: 1 << int(SoundMixerVolume),
		},
	}
	m := &Mixer{ioctlFn: rec.ioctl}

	if _, _, err := m.Volume(SoundMixerPcm); !errors.Is(err, ErrNoControl) {
		t.Errorf("Volume on missing control: got %v, want ErrNoControl", err)
	}

	if _, _, err := m.SetVolume(SoundMixerPcm, 50, 50); !errors.Is(err, ErrNoControl) {
		t.Errorf("SetVolume on missing control: got %v, want ErrNoControl", err)
	}

	// A missing control must never reach the per-control volume ioctls.
	for _, req := range rec.requests {
		if req != soundMixerReadDevmask {
			t.Errorf("missing control issued ioctl %d, only DEVMASK is allowed", req)
		}
	}

	// Zero is a legitimate volume only when the control exists.
	rec.out[soundMixerRead(SoundMixerVolume)] = 0
	l, r, err := m.Volume(SoundMixerVolume)
	if err != nil {
		t.Fatalf("Volume on existing control: %v", err)
	}

	if l != 0 || r != 0 {
		t.Errorf("Volume = %d,%d, want 0,0", l, r)
	}
}

func TestMixerSetVolumeRoundTrip(t *testing.T) {
	rec := &recordingMixer{
		out: map[uint]int{
			// Echo the packed value back, as the kernel ioctl does.
			soundMixerReadDevmask:          1 << int(SoundMixerPcm),
			soundMixerWrite(SoundMixerPcm): 0,
		},
	}
	// Echo whatever was written.
	rec.out[soundMixerWrite(SoundMixerPcm)] = 0

	m := &Mixer{ioctlFn: func(fd uintptr, req uint, val int) (int, error) {
		rec.requests = append(rec.requests, req)
		rec.values = append(rec.values, val)

		if req == soundMixerReadDevmask {
			return 1 << int(SoundMixerPcm), nil
		}

		return val, nil
	}}

	cases := []struct {
		left, right int
	}{
		{0, 0},
		{40, 60},
		{255, 255},
		{1, 254},
	}

	for _, tc := range cases {
		l, r, err := m.SetVolume(SoundMixerPcm, tc.left, tc.right)
		if err != nil {
			t.Fatalf("SetVolume(%d, %d): %v", tc.left, tc.right, err)
		}

		if l != tc.left || r != tc.right {
			t.Errorf("SetVolume = %d,%d, want %d,%d", l, r, tc.left, tc.right)
		}

		// The low byte carries the left channel, the high byte the right.
		wantPacked := (tc.right << 8) | tc.left
		if got := rec.values[len(rec.values)-1]; got != wantPacked {
			t.Errorf("SetVolume(%d, %d) packed = 0x%x, want 0x%x", tc.left, tc.right, got, wantPacked)
		}
	}
}

func TestMixerClosed(t *testing.T) {
	m := &Mixer{ioctlFn: (&recordingMixer{}).ioctl}

	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	if !errors.Is(m.Close(), ErrClosed) {
		t.Error("second mixer Close must return ErrClosed")
	}

	if _, err := m.Controls(); !errors.Is(err, ErrClosed) {
		t.Errorf("Controls: got %v, want ErrClosed", err)
	}

	if _, err := m.IsControl(SoundMixerVolume); !errors.Is(err, ErrClosed) {
		t.Errorf("IsControl: got %v, want ErrClosed", err)
	}

	if _, _, err := m.Volume(SoundMixerVolume); !errors.Is(err, ErrClosed) {
		t.Errorf("Volume: got %v, want ErrClosed", err)
	}

	if _, _, err := m.SetVolume(SoundMixerVolume, 1, 1); !errors.Is(err, ErrClosed) {
		t.Errorf("SetVolume: got %v, want ErrClosed", err)
	}
}

func TestAudioConcurrentAccess(t *testing.T) {
	a := fakeAudio(t, os.O_RDWR, func(fd uintptr, req uint, val int) (int, error) {
		return 0, nil
	}, nil)

	var wg sync.WaitGroup

	for i := 0; i < 8; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for j := 0; j < 200; j++ {
				_ = a.Start()
				_ = a.Playing()
				_ = a.Recording()
				_ = a.Reset()
				_, _ = a.BufferSize()
			}
		}()
	}

	wg.Wait()

	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
