package engine

// Synthetic, in-process MPEG-TS generation for failover tests. The samples
// are hand-built (no FFmpeg required) so the switching, circuit-breaker and
// cleanup behaviour can be exercised deterministically on any machine. The
// packet layout matches what internal/media.Analyzer and feed.replay parse:
// PID 0 PAT, PID 4096 PMT, PID 256 video (keyframe packets carry an
// adaptation field), PID 257 audio with real per-codec frame headers.

import (
	"antennarr/internal/activity"
	"antennarr/internal/budget"
	"antennarr/internal/catalog"
	"antennarr/internal/media"
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	synPidPat   = 0
	synPidPmt   = 4096
	synPidVideo = 256
	synPidAudio = 257
)

// synCRC32 implements the MPEG-2 section CRC (poly 0x04C11DB7).
func synCRC32(data []byte) uint32 {
	crc := uint32(0xffffffff)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// synSectionPacket wraps an MPEG-2 PSI section in one 188-byte TS packet.
func synSectionPacket(pid int, pointerField byte, section []byte, cc int) []byte {
	p := make([]byte, 188)
	p[0] = 0x47
	p[1] = 0x40 | byte(pid>>8) // payload-unit-start, no adaptation
	p[2] = byte(pid)
	p[3] = 0x10 | byte(cc&0x0f)
	p[4] = pointerField
	off := 5 + int(pointerField)
	copy(p[off:], section)
	for i := off + len(section); i < 188; i++ {
		p[i] = 0xff
	}
	return p
}

func synPAT(cc int) []byte {
	section := make([]byte, 0, 12)
	section = append(section, 0x00, 0xb0, 0x11, 0x00, 0x01, 0xc1, 0x00, 0x00)
	section = append(section, 0x00, 0x01, 0xf0, 0x01) // program 1 -> PMT PID 4096
	crc := synCRC32(section)
	section = append(section, byte(crc>>24), byte(crc>>16), byte(crc>>8))
	return synSectionPacket(synPidPat, 0, section, cc)
}

func synPMT(videoStreamType byte, cc int) []byte {
	// PMT section body up to and including both stream entries (no CRC yet).
	body := []byte{
		0x02,       // table id
		0xb0, 0x17, // section syntax indicator + section length (fixed below)
		0x00, 0x01, // program number
		0xc1, 0x00, 0x00, // version/current/section numbers
		0xe1, 0x00, // PCR PID 256
		0xf0, 0x00, // no program descriptors
		videoStreamType, 0xe1, 0x00, // video stream, PID 256, no descriptors
		0x0f, 0xe1, 0x01, // AAC/ADTS stream type, PID 257, no descriptors
	}
	// Section length = bytes from after the length field through CRC: body[2:] + 4.
	sectionLength := len(body) - 3 + 4
	body[1] = 0xb0 | byte(sectionLength>>8)
	body[2] = byte(sectionLength)
	crc := synCRC32(body)
	section := append(body, byte(crc>>24), byte(crc>>16), byte(crc>>8))
	return synSectionPacket(synPidPmt, 0, section, cc)
}

func synPTS(b []byte, marker byte, pts uint64) {
	b[0] = marker | byte((pts>>30)&0x07)<<1 | 0x01
	b[1] = byte(pts >> 22)
	b[2] = byte(pts>>14) | 0x01
	b[3] = byte(pts >> 7)
	b[4] = byte(pts<<1) | 0x01
}

// synVideoPacket builds a PID-256 PES packet. Keyframe packets include a
// one-byte adaptation field so feed.replay recognises the random-access
// point exactly as it does for the real FFmpeg layout.
func synVideoPacket(pts uint64, keyframe bool, cc int) []byte {
	p := make([]byte, 188)
	p[0] = 0x47
	p[1] = 0x41 // PUSI, PID high bits (256 -> 0x100)
	p[2] = 0x00
	p[3] = 0x10 | byte(cc&0x0f)
	off := 4
	if keyframe {
		p[1] |= 0x20 // adaptation + payload
		p[3] = 0x30 | byte(cc&0x0f)
		p[4] = 1    // adaptation field length
		p[5] = 0x50 // random-access indicator
		off = 6
	}
	payload := p[off:]
	payload[0], payload[1], payload[2] = 0, 0, 1
	payload[3] = 0xe0
	payload[4], payload[5] = 0, 0 // unbounded PES length
	payload[7] = 0x80             // PTS present flag (the layout Analyzer parses)
	payload[8] = 5                // PTS header length
	synPTS(payload[9:14], 0x21, pts)
	for i := 14; i < len(payload); i++ {
		payload[i] = 0xff
	}
	return p
}

// synAudioPacket builds a PID-257 PES packet whose first frame bytes are a
// real header for the declared codec, so Analyzer framing checks work.
func synAudioPacket(pts uint64, codec string, corrupt bool, cc int) []byte {
	p := make([]byte, 188)
	p[0] = 0x47
	p[1] = 0x41 // PUSI, PID high (257 -> 0x101)
	p[2] = 0x01
	p[3] = 0x10 | byte(cc&0x0f)
	payload := p[4:]
	payload[0], payload[1], payload[2] = 0, 0, 1
	payload[3] = 0xc0
	payload[4], payload[5] = 0, 0
	payload[7] = 0x80 // PTS present flag (layout Analyzer parses)
	payload[8] = 5    // PTS header length
	synPTS(payload[9:14], 0x21, pts)
	// The audio elementary frame begins immediately after the 5-byte PTS, at
	// payload[14]; Analyzer computes this same offset via start := 9+headerLen.
	frame := payload[14:]
	switch codec {
	case "aac":
		frame[0], frame[1] = 0xff, 0xf1 // ADTS sync
	case "aac_latm":
		frame[0] = 0x56
		frame[1] = 0xe0
	case "ac3", "eac3":
		frame[0], frame[1] = 0x0b, 0x77
	case "mp2":
		frame[0], frame[1], frame[2] = 0xff, 0xfd, 0x80
	default:
		frame[0], frame[1] = 0xff, 0xf1
	}
	if corrupt {
		// Wipe the frame header while leaving the PES/PTS intact: timestamps
		// keep advancing exactly like a damaged real audio elementary stream.
		for j := 0; j < 4; j++ {
			frame[j] = 0
		}
	}
	for i := 18; i < len(payload); i++ {
		if payload[i] == 0 {
			payload[i] = 0xaa
		}
	}
	return p
}

// syntheticStream describes one hand-built source.
type syntheticStream struct {
	ID         int64
	VideoCodec string // h264 or mpeg2video
	AudioCodec string // aac, ac3, eac3, aac_latm, mp2
	Height     int
	Corrupt    bool // damage audio frame payloads while PTS keeps advancing
}

// syntheticHarness wires an Engine to in-process sources and a counting
// output factory. Nothing here spawns a subprocess.
type syntheticHarness struct {
	streams    []syntheticStream
	channelID  string
	corruptIDs map[int64]bool
	corruptMu  sync.Mutex
	active     atomic.Int32
	closed     atomic.Int32
	// failingOutputs holds source ids whose primary output cannot package
	// media. An output created while such a source is primary is born stopped;
	// a different (healthy) source gets a normal output, so failover recovers.
	failingOutputs map[int64]bool
	failMu         sync.Mutex
	budget         *budget.Budget
	outputs        *outputTracker
	cat            *syntheticCatalogue

	sourceCancelMu sync.Mutex
	sourceCancels  map[int64]context.CancelFunc
}

func newSyntheticHarness(channelID string, streams []syntheticStream) *syntheticHarness {
	h := &syntheticHarness{
		streams:        streams,
		channelID:      channelID,
		corruptIDs:     map[int64]bool{},
		failingOutputs: map[int64]bool{},
		budget:         budget.New(16, 8),
		outputs:        &outputTracker{},
		sourceCancels:  map[int64]context.CancelFunc{},
	}
	candidates := make([]catalog.Candidate, 0, len(streams))
	for _, s := range streams {
		candidates = append(candidates, catalog.Candidate{
			StreamID: s.ID, AccountID: s.ID, Provider: strconv.FormatInt(s.ID, 10),
			Limit: 1, URL: strconv.FormatInt(s.ID, 10), Height: s.Height,
		})
	}
	h.cat = &syntheticCatalogue{candidates: candidates}
	return h
}

func (h *syntheticHarness) channel() string {
	if h.channelID == "" {
		return "synthetic"
	}
	return h.channelID
}

// engine builds a configured engine for this harness.
func (h *syntheticHarness) engine() *Engine {
	eng := &Engine{
		Catalogue: h.cat, Activity: activity.New(), RaceSize: len(h.streams),
		Budget: h.budget, Copy: h.copyFunc(), Inspect: h.inspectFunc(),
	}
	eng.NewOutput = h.outputs.newOutput(h, eng)
	return eng
}

func (h *syntheticHarness) setCorrupt(id int64, corrupt bool) {
	h.corruptMu.Lock()
	h.corruptIDs[id] = corrupt
	h.corruptMu.Unlock()
}

func (h *syntheticHarness) isCorrupt(id int64) bool {
	h.corruptMu.Lock()
	defer h.corruptMu.Unlock()
	return h.corruptIDs[id]
}

// poisonOutput marks a source's output as unpublishable. Any trackedOutput
// already bound to that source immediately reports stopped (mirroring a mux
// that dies on its input), and outputs bound to other sources stay healthy.
func (h *syntheticHarness) poisonOutput(id int64) {
	h.failMu.Lock()
	h.failingOutputs[id] = true
	h.failMu.Unlock()
}

func (h *syntheticHarness) outputFails(id int64) bool {
	h.failMu.Lock()
	defer h.failMu.Unlock()
	return h.failingOutputs[id]
}

// synSourceMarker is stamped into PAT packet stuffing so an in-process
// Inspect stub can identify a sample's source without any real probing. The
// Analyzer only parses PES on PIDs 256/257, so PAT stuffing never affects it.
var synSourceMarker = []byte{0x53, 0x59, 0x4e} // "SYN"

func synStampSource(p []byte, id int64) {
	// PAT packets end in 0xff stuffing; overwrite the last seven bytes with a
	// fixed marker, a separator, and the little-endian stream id.
	tail := p[len(p)-7:]
	copy(tail[:3], synSourceMarker)
	tail[3] = 0x00
	tail[4] = byte(id)
	tail[5] = byte(id >> 8)
	tail[6] = byte(id >> 16)
}

func synReadSource(b []byte) (int64, bool) {
	for i := 0; i+188 <= len(b); i += 188 {
		p := b[i : i+188]
		pid := int(p[1]&31)<<8 | int(p[2])
		if pid != synPidPat {
			continue
		}
		tail := p[len(p)-7:]
		if string(tail[:3]) == string(synSourceMarker) && tail[3] == 0 {
			return int64(tail[4]) | int64(tail[5])<<8 | int64(tail[6])<<16, true
		}
	}
	return 0, false
}

func (h *syntheticHarness) stream(id int64) (syntheticStream, bool) {
	for _, s := range h.streams {
		if s.ID == id {
			return s, true
		}
	}
	return syntheticStream{}, false
}

// copyFunc emits a continuous, paced TS for the requested source. Every
// emitted batch is independently decodable (PAT/PMT then keyframe).
func (h *syntheticHarness) copyFunc() CopyFunc {
	return func(ctx context.Context, raw string, emit func([]byte)) error {
		id, _ := strconv.ParseInt(raw, 10, 64)
		s, ok := h.stream(id)
		if !ok {
			return errors.New("unknown synthetic source")
		}
		h.active.Add(1)
		defer h.closed.Add(1)
		// Register a dedicated cancel so a test can stop exactly this source;
		// the parent engine cancellation still propagates through ctx.
		sourceCtx, stopSource := context.WithCancel(ctx)
		h.sourceCancelMu.Lock()
		h.sourceCancels[id] = stopSource
		h.sourceCancelMu.Unlock()
		defer func() {
			stopSource()
			h.sourceCancelMu.Lock()
			if h.sourceCancels[id] != nil {
				delete(h.sourceCancels, id)
			}
			h.sourceCancelMu.Unlock()
		}()
		videoType := byte(0x1b) // H.264
		if s.VideoCodec == "mpeg2video" {
			videoType = 0x02
		}
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		var ccPat, ccPmt, ccVideo, ccAudio byte
		var pts uint64
		for {
			select {
			case <-sourceCtx.Done():
				return sourceCtx.Err()
			case <-tick.C:
			}
			batch := make([]byte, 0, 188*4)
			pat := synPAT(int(ccPat))
			synStampSource(pat, id)
			ccPat++
			batch = append(batch, pat...)
			batch = append(batch, synPMT(videoType, int(ccPmt))...)
			ccPmt++
			batch = append(batch, synVideoPacket(pts, true, int(ccVideo))...)
			ccVideo++
			batch = append(batch, synAudioPacket(pts+3600, s.AudioCodec, h.isCorrupt(id) || s.Corrupt, int(ccAudio))...)
			ccAudio++
			pts += 3600 // 40 ms at the 90 kHz clock
			emit(batch)
		}
	}
}

// inspectFunc reads the source id stamped into the sample's PAT stuffing and
// returns that source's configured Info. The engine only needs codec/geometry
// here, never a real ffprobe, so the tests stay fully in-process.
func (h *syntheticHarness) inspectFunc() InspectFunc {
	return func(_ context.Context, sample []byte) (media.Info, error) {
		id, ok := synReadSource(sample)
		if !ok {
			return media.Info{}, errors.New("sample has no synthetic source marker")
		}
		if s, ok := h.stream(id); ok {
			return media.Info{Codec: s.VideoCodec, AudioCodec: s.AudioCodec, Height: s.Height}, nil
		}
		return media.Info{}, errors.New("unknown synthetic source marker")
	}
}

// syntheticCatalogue is an in-memory Catalogue for the engine tests.
type syntheticCatalogue struct {
	mu         sync.Mutex
	candidates []catalog.Candidate
	failures   int
	events     int
	claimed    map[int64]bool
}

func (c *syntheticCatalogue) Candidates(_ string, _ bool) ([]catalog.Candidate, error) {
	return c.candidates, nil
}

func (c *syntheticCatalogue) Record(_ int64, r catalog.Result) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !r.Success {
		c.failures++
	}
	return nil
}

func (c *syntheticCatalogue) Event(_, _ string, _ int64, _ string) {
	c.mu.Lock()
	c.events++
	c.mu.Unlock()
}

// ClaimPlayback mirrors roster.Service semantics so engine-level cleanup can
// prove a replaced source releases its playback claim.
func (c *syntheticCatalogue) ClaimPlayback(id int64) (func(), bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.claimed == nil {
		c.claimed = map[int64]bool{}
	}
	if c.claimed[id] {
		return nil, false
	}
	c.claimed[id] = true
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			delete(c.claimed, id)
			c.mu.Unlock()
		})
	}, true
}

func (c *syntheticCatalogue) activeClaims() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.claimed)
}

func (c *syntheticCatalogue) failureCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failures
}

// outputTracker builds engine Output instances and records their lifecycle.
type outputTracker struct {
	mu       sync.Mutex
	created  int
	closed   int
	versions []int
}

func (t *outputTracker) newOutput(h *syntheticHarness, eng *Engine) func(context.Context, func([]byte), int) (Output, error) {
	return func(_ context.Context, emit func([]byte), version int) (Output, error) {
		t.mu.Lock()
		t.created++
		t.versions = append(t.versions, version)
		t.mu.Unlock()
		// Bind to the engine's in-flight primary, which is set synchronously
		// inside promote() even before the first status tick. A new output is
		// only constructed for a fresh primary, so this binding stays correct
		// for its lifetime; poisoning a source kills only its own output.
		return &trackedOutput{tracker: t, emit: emit, h: h, sourceID: eng.ActivePrimary(h.channel())}, nil
	}
}

func (t *outputTracker) snapshot() (created, closed int, versions []int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.created, t.closed, append([]int(nil), t.versions...)
}

// trackedOutput is a healthy in-process stand-in for the remux process. It is
// bound to one source via the engine's in-flight primary. If that source is
// later marked unpublishable, the output behaves like a process that died on
// its input; outputs built for other sources are unaffected, so promoting a
// healthy standby restores playback.
type trackedOutput struct {
	tracker  *outputTracker
	emit     func([]byte)
	closed   atomic.Bool
	last     atomic.Int64
	h        *syntheticHarness
	sourceID int64
}

func (o *trackedOutput) poisoned() bool {
	return o.h != nil && o.h.outputFails(o.sourceID)
}

func (o *trackedOutput) Send(b []byte) bool {
	if o.closed.Load() || o.poisoned() {
		return false
	}
	o.last.Store(time.Now().UnixNano())
	if o.emit != nil {
		o.emit(b)
	}
	return true
}

func (o *trackedOutput) Close() {
	if o.closed.CompareAndSwap(false, true) {
		o.tracker.mu.Lock()
		o.tracker.closed++
		o.tracker.mu.Unlock()
	}
}

func (o *trackedOutput) Stopped() bool { return o.closed.Load() || o.poisoned() }

func (o *trackedOutput) LastOutput() time.Time {
	if o.poisoned() {
		// Freeze the last-output timestamp so the "stopped delivering" path
		// also sees an ageing output, mirroring a real dead mux.
		return time.Now().Add(-10 * time.Second)
	}
	v := o.last.Load()
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(0, v)
}
