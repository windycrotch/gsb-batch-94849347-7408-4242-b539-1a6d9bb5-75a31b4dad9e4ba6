// Package oss provides access to OSS (Open Sound System) audio interface.
package oss

import (
	"errors"
	"os"
	"sync"
	"syscall"
)

// ErrNotPlayback is returned by Write when the device was not opened for playback.
var ErrNotPlayback = errors.New("oss: device not opened for playback")

// ErrNotCapture is returned by Read when the device was not opened for recording.
var ErrNotCapture = errors.New("oss: device not opened for recording")

// ErrClosed is returned when an operation is attempted on a closed device.
// It is an alias of [os.ErrClosed] so errors.Is(err, os.ErrClosed) keeps working.
var ErrClosed = os.ErrClosed

// ErrInvalidArgument is returned when an argument is outside the range accepted
// by the device, instead of silently truncating it.
var ErrInvalidArgument = errors.New("oss: invalid argument")

// ErrNoControl is returned when a mixer control does not exist on the device.
var ErrNoControl = errors.New("oss: no such mixer control")

// Audio represents an audio device.
//
// All methods are safe for concurrent use. The Playing and Recording flags are
// kept in sync with the last confirmed hardware operation: they only change
// after the underlying trigger, read or write call succeeds (or is confirmed
// to have failed hard), so they are the observable single source of truth for
// the device state.
type Audio struct {
	mu        sync.Mutex
	file      *os.File
	mode      int
	playing   bool
	recording bool
	closed    bool

	// ioctlFn and ioctlIFn override the ioctl syscalls. They are nil in
	// production and exist to make the state machine testable without a
	// real OSS device.
	ioctlFn  func(fd uintptr, req uint, val int) (int, error)
	ioctlIFn func(fd uintptr, req uint) (audioBufInfo, error)

	// readFn and writeFn override the underlying stream calls. They are nil
	// in production and exist to make failure handling testable without a
	// real OSS device.
	readFn  func(b []byte) (int, error)
	writeFn func(b []byte) (int, error)
}

// fd returns the underlying file descriptor. Production Audio and Mixer
// instances always hold a file; the sentinel only supports synthetic instances
// created in tests, whose injected ioctl functions ignore the descriptor.
func (a *Audio) fd() uintptr {
	if a.file != nil {
		return a.file.Fd()
	}

	return ^uintptr(0)
}

func (a *Audio) doIoctl(req uint, val int) (int, error) {
	if a.ioctlFn != nil {
		return a.ioctlFn(a.fd(), req, val)
	}

	return ioctl(a.fd(), req, val)
}

func (a *Audio) doIoctlI(req uint) (audioBufInfo, error) {
	if a.ioctlIFn != nil {
		return a.ioctlIFn(a.fd(), req)
	}

	return ioctlI(a.fd(), req)
}

func (a *Audio) doWrite(b []byte) (int, error) {
	if a.writeFn != nil {
		return a.writeFn(b)
	}

	return a.file.Write(b)
}

func (a *Audio) doRead(b []byte) (int, error) {
	if a.readFn != nil {
		return a.readFn(b)
	}

	return a.file.Read(b)
}

func audioPath(path []string) string {
	var devPath string
	if env := os.Getenv("OSS_AUDIODEV"); env != "" {
		devPath = env
	}
	if env := os.Getenv("AUDIODEV"); env != "" {
		devPath = env
	}
	if len(path) > 0 {
		devPath = path[0]
	}
	if devPath == "" {
		devPath = "/dev/dsp"
	}

	return devPath
}

func openAudio(mode int, path []string) (*Audio, error) {
	file, err := os.OpenFile(audioPath(path), mode, 0664)
	if err != nil {
		return nil, err
	}

	audio := &Audio{file: file, mode: mode}

	if mode == os.O_RDWR {
		if _, err := audio.doIoctl(sndctlDspSetduplex, 0); err != nil {
			file.Close()

			return nil, err
		}
	}

	return audio, nil
}

// OpenAudio opens the audio device for playback.
func OpenAudio(path ...string) (*Audio, error) {
	return openAudio(os.O_WRONLY, path)
}

// OpenCapture opens the audio device for recording.
func OpenCapture(path ...string) (*Audio, error) {
	return openAudio(os.O_RDONLY, path)
}

// OpenDuplex opens the audio device for simultaneous playback and recording.
func OpenDuplex(path ...string) (*Audio, error) {
	return openAudio(os.O_RDWR, path)
}

// Close closes the audio device.
//
// Closing an already closed device returns ErrClosed. After Close every other
// operation fails with ErrClosed instead of touching the (possibly reused)
// file descriptor.
func (a *Audio) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return ErrClosed
	}

	// Mark the device closed before closing the descriptor so that a
	// concurrent call can never observe a closed fd through this object.
	a.closed = true
	a.playing = false
	a.recording = false

	if a.file == nil {
		return nil
	}

	return a.file.Close()
}

// checkOpenLocked reports whether the device can be used. Caller holds a.mu.
func (a *Audio) checkOpenLocked() error {
	if a.closed {
		return ErrClosed
	}

	return nil
}

// isTransientError reports whether err is a temporary condition that leaves
// the hardware running, so the state flags must not be touched.
func isTransientError(err error) bool {
	return errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.EWOULDBLOCK) ||
		errors.Is(err, syscall.EINTR)
}

// stopOutputLocked is the hard-failure path of Write: make a best effort to
// stop the playback direction so the hardware cannot keep running after the
// stream failed. The flag is only cleared if the trigger call succeeds, i.e.
// when the stopped hardware state is confirmed. Caller holds a.mu.
func (a *Audio) stopOutputLocked() {
	trigger := 0
	if a.recording {
		trigger |= pcmEnableInput
	}

	if _, err := a.doIoctl(sndctlDspSettrigger, trigger); err == nil {
		a.playing = false
	}
}

// stopInputLocked is the hard-failure path of Read, mirroring stopOutputLocked
// for the capture direction. Caller holds a.mu.
func (a *Audio) stopInputLocked() {
	trigger := 0
	if a.playing {
		trigger |= pcmEnableOutput
	}

	if _, err := a.doIoctl(sndctlDspSettrigger, trigger); err == nil {
		a.recording = false
	}
}

// Caps returns the capability mask of an audio device.
func (a *Audio) Caps() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	return a.doIoctl(sndctlDspGetcaps, 0)
}

// IsCap checks if capability is supported.
func (a *Audio) IsCap(c Cap) (bool, error) {
	caps, err := a.Caps()
	if err != nil {
		return false, err
	}

	if caps&int(c) != 0 {
		return true, nil
	}

	return false, nil
}

// Formats returns the supported formats mask.
func (a *Audio) Formats() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	return a.doIoctl(sndctlDspGetfmts, 0)
}

// IsFormat checks if format is supported.
func (a *Audio) IsFormat(format Format) (bool, error) {
	formats, err := a.Formats()
	if err != nil {
		return false, err
	}

	if formats&int(format) != 0 {
		return true, nil
	}

	return false, nil
}

// Playing checks if audio is playing. The returned value reflects the last
// confirmed hardware operation.
func (a *Audio) Playing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.playing
}

// Recording checks if audio is being recorded. The returned value reflects
// the last confirmed hardware operation.
func (a *Audio) Recording() bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.recording
}

// Nonblock forces non-blocking mode regardless of the O_NONBLOCK file mode flag.
func (a *Audio) Nonblock() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	return a.doIoctl(sndctlDspNonblock, 0)
}

// Format sets the audio format.
func (a *Audio) Format(format Format) (Format, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	value, err := a.doIoctl(sndctlDspSetfmt, int(format))

	return Format(value), err
}

// Samplerate sets the audio samplerate (speed).
//
// In some cases it's not possible to support the samplerate requested.
// In that case the nearest possible sampling rate will be used.
func (a *Audio) Samplerate(samplerate int) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	return a.doIoctl(sndctlDspSpeed, samplerate)
}

// Channels sets the number of audio channels.
//
// The returned value may be different from the one requested.
func (a *Audio) Channels(channels int) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	return a.doIoctl(sndctlDspChannels, channels)
}

// SetBufferSize sets the buffer size hint.
// This call just sets the size hint, there is no guarantee that the requested size gets used.
//
// fragments is the maximum number of fragments to be allocated. It must be
// between 2 and 0x7fff (0x7fff means unlimited). Values outside that range
// return ErrInvalidArgument instead of being silently truncated.
//
// fragsize is the fragment size selector, i.e. for selector N the size is 1<<N.
// It must be between 4 and 16 (fragment sizes from 16 bytes up to 64 KiB),
// other values return ErrInvalidArgument.
func (a *Audio) SetBufferSize(fragments, fragsize int) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return err
	}

	if fragments < minFragments || fragments > maxFragments {
		return ErrInvalidArgument
	}

	if fragsize < minFragSizeShift || fragsize > maxFragSizeShift {
		return ErrInvalidArgument
	}

	arg := (fragments << 16) | fragsize
	_, err := a.doIoctl(sndctlDspSetfragment, arg)

	return err
}

// BufferSize returns the total buffer capacity in bytes for the direction in
// which the device was opened: the capture (input) buffer for a read-only
// device, and the playback (output) buffer for a write-only or duplex device.
func (a *Audio) BufferSize() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	req := sndctlDspGetospace
	if a.mode == os.O_RDONLY {
		req = sndctlDspGetispace
	}

	info, err := a.doIoctlI(req)
	if err != nil {
		return 0, err
	}

	return int(info.fragstotal * info.fragsize), nil
}

// RecordedBufferSize returns the number of bytes that can be read from the device.
// It is only valid for a device opened for recording.
func (a *Audio) RecordedBufferSize() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	if a.mode == os.O_WRONLY {
		return 0, ErrNotCapture
	}

	info, err := a.doIoctlI(sndctlDspGetispace)
	if err != nil {
		return 0, err
	}

	return int(info.bytes), nil
}

// UnplayedBufferSize returns the size of buffer that is not yet played.
// It is only valid for a device opened for playback.
func (a *Audio) UnplayedBufferSize() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	if a.mode == os.O_RDONLY {
		return 0, ErrNotPlayback
	}

	info, err := a.doIoctlI(sndctlDspGetospace)
	if err != nil {
		return 0, err
	}

	return int(info.fragstotal*info.fragsize - info.bytes), nil
}

// Delay returns the playback buffering delay.
//
// This call tells how long it's going to take before the next sample to be written gets played by the hardware.
// The delay is returned in bytes, it can be converted to seconds by dividing it by:
//
//	samplerate*channels*sampleSizeInBytes.
func (a *Audio) Delay() (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	if a.mode == os.O_RDONLY {
		return 0, ErrNotPlayback
	}

	return a.doIoctl(sndctlDspGetodelay, 0)
}

// Start starts audio playback and/or recording, depending on how the device was opened.
//
// Note that the Write and Read calls will automatically start the actual operation.
//
// On failure the state flags are left untouched, because nothing is known to
// have changed in the hardware, so Start can simply be retried.
func (a *Audio) Start() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return err
	}

	var trigger int
	if a.mode != os.O_WRONLY {
		trigger |= pcmEnableInput
	}
	if a.mode != os.O_RDONLY {
		trigger |= pcmEnableOutput
	}

	if _, err := a.doIoctl(sndctlDspSettrigger, trigger); err != nil {
		return err
	}

	a.playing = a.mode != os.O_RDONLY
	a.recording = a.mode != os.O_WRONLY

	return nil
}

// Write queues one audio buffer to the hardware.
//
// A successful Write confirms playback is running and sets Playing. A
// transient error (EAGAIN/EWOULDBLOCK/EINTR) leaves the hardware and the flags
// untouched; a hard error best-effort stops the playback direction and clears
// Playing, leaving the device in a clean state from which Start can be called
// again.
func (a *Audio) Write(b []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	if a.mode == os.O_RDONLY {
		return 0, ErrNotPlayback
	}

	n, err := a.doWrite(b)
	if err != nil {
		if !isTransientError(err) {
			a.stopOutputLocked()
		}

		return n, err
	}

	if n > 0 {
		a.playing = true
	}

	return n, nil
}

// Read reads one audio buffer from the hardware.
//
// A successful Read confirms capture is running and sets Recording. A
// transient error (EAGAIN/EWOULDBLOCK/EINTR) leaves the hardware and the flags
// untouched; a hard error best-effort stops the capture direction and clears
// Recording, leaving the device in a clean state from which Start can be called
// again.
func (a *Audio) Read(b []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return 0, err
	}

	if a.mode == os.O_WRONLY {
		return 0, ErrNotCapture
	}

	n, err := a.doRead(b)
	if err != nil {
		if !isTransientError(err) {
			a.stopInputLocked()
		}

		return n, err
	}

	if n > 0 {
		a.recording = true
	}

	return n, nil
}

// Post tells the driver to start playing buffered samples immediately without
// waiting for the buffer to fill, for example after a pause or between segments.
func (a *Audio) Post() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return err
	}

	_, err := a.doIoctl(sndctlDspPost, 0)

	return err
}

// Reset aborts audio playback and recording.
//
// There is no need to use this call after opening the device.
// The Open operation automatically initializes the device.
//
// The state flags are cleared only after the hardware has been stopped
// successfully, so a failed Reset leaves both the flags and the observable
// hardware state consistent and Retry-able.
func (a *Audio) Reset() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return err
	}

	if _, err := a.doIoctl(sndctlDspReset, 0); err != nil {
		return err
	}

	// Explicitly clear any trigger state the device may still hold.
	if _, err := a.doIoctl(sndctlDspSettrigger, 0); err != nil {
		return err
	}

	a.playing = false
	a.recording = false

	return nil
}

// Sync can be used to wait until all samples written to the audio device have been played.
//
// The sync operation will always cause a more or less noticeable pause or click in the output.
// It is recommended to output few samples of silence before and after making this call.
//
// Closing the device will perform the sync operation automatically so using this ioctl call
// is unnecessary before calling Close.
func (a *Audio) Sync() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := a.checkOpenLocked(); err != nil {
		return err
	}

	_, err := a.doIoctl(sndctlDspSync, 0)

	return err
}

// Mixer represents mixer device.
//
// All methods are safe for concurrent use.
type Mixer struct {
	mu     sync.Mutex
	file   *os.File
	closed bool

	// ioctlFn overrides the ioctl syscall. It is nil in production and
	// exists to make the mixer testable without a real OSS mixer device.
	ioctlFn func(fd uintptr, req uint, val int) (int, error)
}

// OpenMixer opens the mixer device.
func OpenMixer(path ...string) (*Mixer, error) {
	dev := &Mixer{}

	var devPath string
	env := os.Getenv("OSS_MIXERDEV")
	if env != "" {
		devPath = env
	}
	env = os.Getenv("MIXERDEV")
	if env != "" {
		devPath = env
	}
	if len(path) > 0 {
		devPath = path[0]
	}
	if devPath == "" {
		devPath = "/dev/mixer"
	}

	file, err := os.OpenFile(devPath, os.O_RDWR, 0664)
	if err != nil {
		return nil, err
	}

	dev.file = file

	return dev, nil
}

func (m *Mixer) fd() uintptr {
	if m.file != nil {
		return m.file.Fd()
	}

	return ^uintptr(0)
}

// doIoctlLocked performs a mixer ioctl. Caller holds m.mu.
func (m *Mixer) doIoctlLocked(req uint, val int) (int, error) {
	if m.ioctlFn != nil {
		return m.ioctlFn(m.fd(), req, val)
	}

	return ioctl(m.fd(), req, val)
}

// Close closes the mixer device.
//
// Closing an already closed mixer returns ErrClosed, and every operation on a
// closed mixer fails with ErrClosed.
func (m *Mixer) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return ErrClosed
	}

	m.closed = true

	if m.file == nil {
		return nil
	}

	return m.file.Close()
}

// Controls returns a bitmask specifying all available mixer controls.
//
// To determine if, for example, mixer supports a PCM control:
//
//	if controls & (1 << int(oss.SoundMixerPcm)) != 0 { // true
func (m *Mixer) Controls() (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return 0, ErrClosed
	}

	return m.doIoctlLocked(soundMixerReadDevmask, 0)
}

// IsControl checks if control exists.
func (m *Mixer) IsControl(control Control) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return false, ErrClosed
	}

	controls, err := m.doIoctlLocked(soundMixerReadDevmask, 0)
	if err != nil {
		return false, err
	}

	if controls&(1<<int(control)) != 0 {
		return true, nil
	}

	return false, nil
}

// hasControlLocked reports whether the control exists. Caller holds m.mu.
func (m *Mixer) hasControlLocked(control Control) (bool, error) {
	controls, err := m.doIoctlLocked(soundMixerReadDevmask, 0)
	if err != nil {
		return false, err
	}

	return controls&(1<<int(control)) != 0, nil
}

// SetVolume sets the volume for a given mixer control.
//
// Volumes use the native OSS 0..255 scale for each channel. If the control
// does not exist ErrNoControl is returned, rather than reporting a zero volume
// as a success.
func (m *Mixer) SetVolume(control Control, leftVol, rightVol int) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return 0, 0, ErrClosed
	}

	ok, err := m.hasControlLocked(control)
	if err != nil {
		return 0, 0, err
	}

	if !ok {
		return 0, 0, ErrNoControl
	}

	volume := (rightVol << 8) | leftVol

	value, err := m.doIoctlLocked(soundMixerWrite(control), volume)
	if err != nil {
		return 0, 0, err
	}

	left := value & 0xff
	right := (value & 0xff00) >> 8

	return left, right, nil
}

// Volume returns the volume of a given mixer control.
//
// If the control does not exist ErrNoControl is returned, rather than returning
// a zero volume as if it were a legitimate reading.
func (m *Mixer) Volume(control Control) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return 0, 0, ErrClosed
	}

	ok, err := m.hasControlLocked(control)
	if err != nil {
		return 0, 0, err
	}

	if !ok {
		return 0, 0, ErrNoControl
	}

	value, err := m.doIoctlLocked(soundMixerRead(control), 0)
	if err != nil {
		return 0, 0, err
	}

	left := value & 0xff
	right := (value & 0xff00) >> 8

	return left, right, nil
}
