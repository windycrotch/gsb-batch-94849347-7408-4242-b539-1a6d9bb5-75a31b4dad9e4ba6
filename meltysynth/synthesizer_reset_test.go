package meltysynth

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

var errNonFiniteSample = errors.New("non-finite sample produced during concurrent render")

// newTestSoundFont builds a tiny, fully in-memory SoundFont so that the
// synthesizer tests do not depend on an external .sf2 file being present.
//
// It contains a single preset/instrument/region whose sample is a looping
// sine wave of one second. Root key 60 and SampleRate equal to the
// synthesizer's sample rate keep the playback ratio at 1 for key 60.
func newTestSoundFont() *SoundFont {
	const sampleRate = 44100
	const length = sampleRate

	wave := make([]int16, length)
	for i := 0; i < length; i++ {
		wave[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/sampleRate))
	}

	sample := &SampleHeader{
		Name:            "test sample",
		Start:           0,
		End:             int32(length - 1),
		StartLoop:       256,
		EndLoop:         int32(length - 256),
		SampleRate:      sampleRate,
		OriginalPitch:   60,
		PitchCorrection: 0,
	}

	instRegion := &InstrumentRegion{Sample: sample}

	// Mirror the defaults that createInstrumentRegion applies, then override
	// the filter cutoff high enough that the low-pass filter is inactive.
	instRegion.gs[gen_InitialFilterCutoffFrequency] = 14000
	instRegion.gs[gen_DelayModulationLfo] = -12000
	instRegion.gs[gen_DelayVibratoLfo] = -12000
	instRegion.gs[gen_DelayModulationEnvelope] = -12000
	instRegion.gs[gen_AttackModulationEnvelope] = -12000
	instRegion.gs[gen_HoldModulationEnvelope] = -12000
	instRegion.gs[gen_DecayModulationEnvelope] = -12000
	instRegion.gs[gen_ReleaseModulationEnvelope] = -12000
	instRegion.gs[gen_DelayVolumeEnvelope] = -12000
	instRegion.gs[gen_AttackVolumeEnvelope] = -12000
	instRegion.gs[gen_HoldVolumeEnvelope] = -12000
	instRegion.gs[gen_DecayVolumeEnvelope] = -12000
	instRegion.gs[gen_ReleaseVolumeEnvelope] = -12000
	instRegion.gs[gen_KeyRange] = 0x7F00
	instRegion.gs[gen_VelocityRange] = 0x7F00
	instRegion.gs[gen_KeyNumber] = -1
	instRegion.gs[gen_Velocity] = -1
	instRegion.gs[gen_ScaleTuning] = 100
	instRegion.gs[gen_OverridingRootKey] = -1
	instRegion.gs[gen_SampleID] = 0
	instRegion.gs[gen_SampleModes] = int16(loop_Continuous)

	instrument := &Instrument{
		Name:    "test instrument",
		Regions: []*InstrumentRegion{instRegion},
	}

	presetRegion := &PresetRegion{Instrument: instrument}
	presetRegion.gs[gen_KeyRange] = 0x7F00
	presetRegion.gs[gen_VelocityRange] = 0x7F00

	preset := &Preset{
		Name:        "test preset",
		PatchNumber: 0,
		BankNumber:  0,
		Regions:     []*PresetRegion{presetRegion},
	}

	return &SoundFont{
		Info:          &SoundFontInfo{},
		BitsPerSample: 16,
		WaveData:      wave,
		SampleHeaders: []*SampleHeader{sample},
		Presets:       []*Preset{preset},
		Instruments:   []*Instrument{instrument},
	}
}

func newTestSynthesizer(t *testing.T, enableReverbAndChorus bool) *Synthesizer {
	t.Helper()

	settings := NewSynthesizerSettings(44100)
	settings.BlockSize = 64
	settings.EnableReverbAndChorus = enableReverbAndChorus

	synthesizer, err := NewSynthesizer(newTestSoundFont(), settings)
	if err != nil {
		t.Fatalf("failed to create synthesizer: %v", err)
	}
	return synthesizer
}

func renderSamples(t *testing.T, s *Synthesizer, length int) ([]float32, []float32) {
	t.Helper()

	left := make([]float32, length)
	right := make([]float32, length)
	s.Render(left, right)
	return left, right
}

func peakOf(left []float32, right []float32) float64 {
	var peak float64
	for i := 0; i < len(left); i++ {
		peak = math.Max(peak, math.Abs(float64(left[i])))
		peak = math.Max(peak, math.Abs(float64(right[i])))
	}
	return peak
}

func requireSilent(t *testing.T, left []float32, right []float32, what string) {
	t.Helper()

	for i := 0; i < len(left); i++ {
		if left[i] != 0 || right[i] != 0 {
			t.Fatalf("%s: expected silence after Reset, but sample %d was (%g, %g)", what, i, left[i], right[i])
		}
	}
}

func requireEqualSamples(t *testing.T, wantLeft, wantRight, gotLeft, gotRight []float32) {
	t.Helper()

	if len(wantLeft) != len(gotLeft) {
		t.Fatalf("length mismatch: want %d, got %d", len(wantLeft), len(gotLeft))
	}

	const tolerance = 1.0e-6
	for i := 0; i < len(wantLeft); i++ {
		if math.Abs(float64(wantLeft[i]-gotLeft[i])) > tolerance || math.Abs(float64(wantRight[i]-gotRight[i])) > tolerance {
			t.Fatalf("sample %d differs: want (%g, %g), got (%g, %g)", i, wantLeft[i], wantRight[i], gotLeft[i], gotRight[i])
		}
	}
}

// TestResetDiscardsPendingBlockAndEffectTails covers the core boundary: a
// Reset issued in the middle of rendering must not leave any part of the
// already rendered block, nor any reverb/chorus delay line, audible in the
// next Render.
func TestResetDiscardsPendingBlockAndEffectTails(t *testing.T) {
	s := newTestSynthesizer(t, true)

	// Drive both effect send paths: the chorus send defaults to 0, and the
	// reverb send is already non-zero by default.
	s.ProcessMidiMessage(0, 0xB0, 0x5D, 127) // chorus send
	s.NoteOn(0, 60, 100)

	// Render long enough that the reverb comb/all-pass delay lines and the
	// chorus delay line are actually populated (they are ~1100+ samples long),
	// and stop on a non-multiple of BlockSize so that blockRead sits in the
	// middle of a partially consumed block.
	const preResetLength = 3000
	left, right := renderSamples(t, s, preResetLength)
	if peakOf(left, right) <= float64(nonAudible) {
		t.Fatal("expected audible output before Reset")
	}
	if s.voices.activeVoiceCount == 0 {
		t.Fatal("expected an active voice before Reset")
	}

	// Sanity check that there really is residual state to clear, otherwise the
	// rest of the test would pass vacuously.
	var residual bool
	for _, cf := range append(append([]*combFilter{}, s.reverb.cfsL...), s.reverb.cfsR...) {
		if cf.filterStore != 0 {
			residual = true
		}
	}
	for i := range s.chorus.bufferL {
		if s.chorus.bufferL[i] != 0 {
			residual = true
		}
	}
	if !residual {
		t.Fatal("test setup did not populate the effect delay lines")
	}

	s.Reset()

	if s.blockRead != s.BlockSize {
		t.Fatalf("blockRead after Reset = %d, want %d", s.blockRead, s.BlockSize)
	}
	if s.voices.activeVoiceCount != 0 {
		t.Fatalf("activeVoiceCount after Reset = %d, want 0", s.voices.activeVoiceCount)
	}
	for i := 0; i < len(s.blockLeft); i++ {
		if s.blockLeft[i] != 0 || s.blockRight[i] != 0 {
			t.Fatalf("pending block sample %d was not cleared by Reset", i)
		}
	}

	// The reverb and chorus delay lines must be completely clean.
	for _, cf := range append(append([]*combFilter{}, s.reverb.cfsL...), s.reverb.cfsR...) {
		if cf.filterStore != 0 {
			t.Fatalf("reverb comb filter store not cleared by Reset: %g", cf.filterStore)
		}
		for i, v := range cf.buffer {
			if v != 0 {
				t.Fatalf("reverb comb buffer sample %d not cleared by Reset: %g", i, v)
			}
		}
	}
	for _, apf := range append(append([]*allPassFilter{}, s.reverb.apfsL...), s.reverb.apfsR...) {
		for i, v := range apf.buffer {
			if v != 0 {
				t.Fatalf("reverb all-pass buffer sample %d not cleared by Reset: %g", i, v)
			}
		}
	}
	for i := range s.chorus.bufferL {
		if s.chorus.bufferL[i] != 0 || s.chorus.bufferR[i] != 0 {
			t.Fatalf("chorus delay buffer sample %d not cleared by Reset", i)
		}
	}

	for i := 0; i < 3; i++ {
		left, right = renderSamples(t, s, 1000)
		requireSilent(t, left, right, "immediately after Reset")
	}
}

// TestResetWithoutEffects verifies the same boundary when reverb and chorus
// are disabled (the effect objects are nil in that configuration).
func TestResetWithoutEffects(t *testing.T) {
	s := newTestSynthesizer(t, false)

	s.NoteOn(0, 60, 100)
	s.NoteOn(0, 64, 100)
	left, right := renderSamples(t, s, 137)
	if peakOf(left, right) <= float64(nonAudible) {
		t.Fatal("expected audible output before Reset")
	}

	s.Reset()

	left, right = renderSamples(t, s, 1000)
	requireSilent(t, left, right, "after Reset without effects")
}

// TestResetClearsControllerState checks that channel controllers and voice
// smoothing state are returned to their initial values.
func TestResetClearsControllerState(t *testing.T) {
	s := newTestSynthesizer(t, true)

	s.ProcessMidiMessage(0, 0xB0, 0x07, 12) // volume
	s.ProcessMidiMessage(0, 0xB0, 0x0A, 0)  // hard left pan
	s.ProcessMidiMessage(0, 0xE0, 0, 127)   // pitch bend up
	s.NoteOn(0, 60, 100)
	renderSamples(t, s, 500)

	s.Reset()

	if got := s.channels[0].volume; got != (100 << 7) {
		t.Fatalf("channel volume after Reset = %d, want %d", got, 100<<7)
	}
	if got := s.channels[0].pan; got != (64 << 7) {
		t.Fatalf("channel pan after Reset = %d, want %d", got, 64<<7)
	}
	if got := s.channels[0].pitchBend; got != 0 {
		t.Fatalf("channel pitch bend after Reset = %g, want 0", got)
	}
	for i := 0; i < len(s.voices.voices); i++ {
		v := s.voices.voices[i]
		if v.previousMixGainLeft != 0 || v.previousMixGainRight != 0 ||
			v.currentMixGainLeft != 0 || v.currentMixGainRight != 0 {
			t.Fatalf("voice %d mix gain smoothing state not cleared by Reset", i)
		}
		if v.noteGain != 0 {
			t.Fatalf("voice %d note gain not cleared by Reset: %g", i, v.noteGain)
		}
	}
}

// TestResetDoesNotReviveVoices ensures that voices which were active before a
// Reset cannot be mixed back in (for example via a stale activeVoiceCount or
// due to a voice object being reused without being re-initialized).
func TestResetDoesNotReviveVoices(t *testing.T) {
	s := newTestSynthesizer(t, true)

	s.NoteOn(0, 60, 100)
	renderSamples(t, s, 256)
	if s.voices.activeVoiceCount == 0 {
		t.Fatal("expected an active voice before Reset")
	}

	s.Reset()
	if s.voices.activeVoiceCount != 0 {
		t.Fatalf("activeVoiceCount after Reset = %d, want 0", s.voices.activeVoiceCount)
	}

	// New note after Reset: only the new key may be present.
	s.NoteOn(0, 64, 100)
	if s.voices.activeVoiceCount == 0 {
		t.Fatal("expected an active voice after NoteOn following Reset")
	}
	for i := int32(0); i < s.voices.activeVoiceCount; i++ {
		v := s.voices.voices[i]
		if v.key != 64 {
			t.Fatalf("voice %d after Reset has key %d, want 64 (pre-reset voice revived)", i, v.key)
		}
		if v.noteGain <= 0 {
			t.Fatalf("voice %d after Reset has non-positive note gain: %g", i, v.noteGain)
		}
	}

	left, right := renderSamples(t, s, 1000)
	if peakOf(left, right) <= float64(nonAudible) {
		t.Fatal("expected audible output after NoteOn following Reset")
	}
}

// TestResetMidRenderMatchesFreshSynthesizer verifies that rendering stopped in
// the middle of a block, followed by Reset and a new note, produces exactly the
// same audio as a freshly created synthesizer receiving the same note.
func TestResetMidRenderMatchesFreshSynthesizer(t *testing.T) {
	const renderLength = 4096

	fresh := newTestSynthesizer(t, true)
	fresh.NoteOn(0, 60, 90)
	wantLeft, wantRight := renderSamples(t, fresh, renderLength)

	dirty := newTestSynthesizer(t, true)
	dirty.NoteOn(0, 60, 90)
	dirty.NoteOn(0, 67, 90)
	renderSamples(t, dirty, 200) // stops mid-block (blockRead = 8)
	dirty.Reset()
	dirty.NoteOn(0, 60, 90)
	gotLeft, gotRight := renderSamples(t, dirty, renderLength)

	requireEqualSamples(t, wantLeft, wantRight, gotLeft, gotRight)

	if peakOf(gotLeft, gotRight) <= float64(nonAudible) {
		t.Fatal("expected audible output after Reset and NoteOn")
	}
}

// TestNoteOnAfterResetKeepsEnvelopeAndPan checks that a note triggered after a
// Reset still follows the normal volume envelope and stereo placement.
func TestNoteOnAfterResetKeepsEnvelopeAndPan(t *testing.T) {
	const renderLength = 2048

	build := func(t *testing.T, dirty bool) (*Synthesizer, []float32, []float32) {
		t.Helper()

		s := newTestSynthesizer(t, false)
		if dirty {
			s.NoteOn(0, 48, 64)
			s.NoteOff(0, 48)
			renderSamples(t, s, 333)
			s.Reset()
		}

		// Pan hard left, then trigger the note under test.
		s.ProcessMidiMessage(0, 0xB0, 0x0A, 0)
		s.NoteOn(0, 72, 110)
		left, right := renderSamples(t, s, renderLength)
		return s, left, right
	}

	_, wantLeft, wantRight := build(t, false)
	_, gotLeft, gotRight := build(t, true)

	requireEqualSamples(t, wantLeft, wantRight, gotLeft, gotRight)

	// Hard-left panning must survive the Reset: left carries signal, right is
	// silent for this monophonic note.
	leftPeak := 0.0
	rightPeak := 0.0
	for i := 0; i < renderLength; i++ {
		leftPeak = math.Max(leftPeak, math.Abs(float64(gotLeft[i])))
		rightPeak = math.Max(rightPeak, math.Abs(float64(gotRight[i])))
	}
	if leftPeak <= float64(nonAudible) {
		t.Fatal("expected audible left channel after Reset")
	}
	if rightPeak > leftPeak*1.0e-3 {
		t.Fatalf("expected hard-left panning, but right peak %g is not negligible vs left peak %g", rightPeak, leftPeak)
	}
}

// TestResetAllControllersDoesNotResetVoices makes sure the MIDI-level
// "reset all controllers" path is left untouched by the hard Reset changes.
func TestResetAllControllersDoesNotResetVoices(t *testing.T) {
	s := newTestSynthesizer(t, false)

	s.ProcessMidiMessage(0, 0xB0, 0x0A, 0)
	s.NoteOn(0, 60, 100)
	renderSamples(t, s, 64)

	s.ResetAllControllers()

	if s.voices.activeVoiceCount == 0 {
		t.Fatal("ResetAllControllers must not stop notes")
	}
	// ResetAllControllers follows the MIDI spec and leaves pan/volume/sends
	// alone, so the hard-left pan set above must still be in effect.
	if got := s.channels[0].pan; got != 0 {
		t.Fatalf("channel pan after ResetAllControllers = %d, want 0", got)
	}
	left, right := renderSamples(t, s, 256)
	if peakOf(left, right) <= float64(nonAudible) {
		t.Fatal("expected output to continue after ResetAllControllers")
	}
}

// TestChunkedRenderMatchesSingleRender is a regression check that the block
// bookkeeping still produces identical audio regardless of how the caller
// splits the output buffers.
func TestChunkedRenderMatchesSingleRender(t *testing.T) {
	const total = 3000

	single := newTestSynthesizer(t, true)
	single.NoteOn(0, 60, 100)
	single.NoteOn(0, 64, 100)
	wantLeft, wantRight := renderSamples(t, single, total)

	chunked := newTestSynthesizer(t, true)
	chunked.NoteOn(0, 60, 100)
	chunked.NoteOn(0, 64, 100)

	gotLeft := make([]float32, 0, total)
	gotRight := make([]float32, 0, total)
	for remaining := total; remaining > 0; {
		n := 37
		if n > remaining {
			n = remaining
		}
		l, r := renderSamples(t, chunked, n)
		gotLeft = append(gotLeft, l...)
		gotRight = append(gotRight, r...)
		remaining -= n
	}

	requireEqualSamples(t, wantLeft, wantRight, gotLeft, gotRight)
}

// TestConcurrentRenderResetAndNotes exercises the shared state boundary from
// multiple goroutines. Run with -race to detect unsynchronized access; in all
// cases it must not panic, deadlock, or produce non-finite samples.
func TestConcurrentRenderResetAndNotes(t *testing.T) {
	s := newTestSynthesizer(t, true)

	var rendererWG sync.WaitGroup
	var eventsWG sync.WaitGroup
	stop := make(chan struct{})

	var renderErr error
	var errOnce sync.Once

	// Renderer: continuously renders into fresh buffers until stop closes.
	rendererWG.Add(1)
	go func() {
		defer rendererWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}

			left := make([]float32, 97)
			right := make([]float32, 97)
			s.Render(left, right)

			for i := 0; i < len(left); i++ {
				if math.IsNaN(float64(left[i])) || math.IsInf(float64(left[i]), 0) ||
					math.IsNaN(float64(right[i])) || math.IsInf(float64(right[i]), 0) {
					errOnce.Do(func() { renderErr = errNonFiniteSample })
					return
				}
			}
		}
	}()

	// Direct event goroutine: hard Reset interleaved with notes/controllers.
	eventsWG.Add(1)
	go func() {
		defer eventsWG.Done()
		for i := 0; i < 400; i++ {
			switch i % 4 {
			case 0:
				s.Reset()
			case 1:
				s.NoteOn(0, int32(60+i%12), 100)
			case 2:
				s.NoteOff(0, int32(60+i%12))
			case 3:
				s.ProcessMidiMessage(0, 0xB0, 0x0A, int32(i%128))
			}
		}
	}()

	// MIDI-message goroutine on a different channel.
	eventsWG.Add(1)
	go func() {
		defer eventsWG.Done()
		for i := 0; i < 400; i++ {
			s.ProcessMidiMessage(1, 0x90, int32(48+i%24), 90)
			s.ProcessMidiMessage(1, 0x80, int32(48+i%24), 0)
		}
	}()

	// Keep the renderer alive while the bounded event goroutines run, then
	// stop it. This maximizes the interleaving of render and event calls.
	eventsWG.Wait()
	close(stop)
	rendererWG.Wait()

	if renderErr != nil {
		t.Fatal(renderErr)
	}

	// A final Reset must again yield an audible note and then silence.
	s.Reset()
	s.NoteOn(0, 60, 100)
	left, right := renderSamples(t, s, 1000)
	if peakOf(left, right) <= float64(nonAudible) {
		t.Fatal("expected audible output after final Reset and NoteOn")
	}
	s.Reset()
	left, right = renderSamples(t, s, 1000)
	requireSilent(t, left, right, "after final Reset")
}

// TestResetSerializesWithRenderAndNoteOn deterministically checks the "shared
// state boundary" requirement: a render that is in progress when Reset is
// requested completes entirely before the reset takes effect, and a NoteOn
// issued after Reset returns is the only thing audible afterwards.
//
// The renderer is blocked inside Render by holding the synthesizer's own lock,
// so the ordering of the Reset and NoteOn calls is exact rather than timing
// dependent.
func TestResetSerializesWithRenderAndNoteOn(t *testing.T) {
	s := newTestSynthesizer(t, true)

	s.NoteOn(0, 60, 100)
	renderSamples(t, s, 100)
	if s.voices.activeVoiceCount == 0 {
		t.Fatal("expected a pre-reset voice")
	}

	// Occupy the state lock as if a render block were in flight. Reset must
	// block until the boundary is released.
	s.mutex.Lock()
	resetStarted := make(chan struct{})
	resetDone := make(chan struct{})
	go func() {
		close(resetStarted)
		s.Reset()
		close(resetDone)
	}()

	<-resetStarted

	// Give the goroutine a chance to reach the lock. Reset must not have
	// completed while the boundary is still held.
	select {
	case <-resetDone:
		s.mutex.Unlock()
		t.Fatal("Reset completed while the render state boundary was still held")
	case <-timeAfter():
	}

	s.mutex.Unlock()
	<-resetDone

	if s.voices.activeVoiceCount != 0 {
		t.Fatalf("activeVoiceCount after serialized Reset = %d, want 0", s.voices.activeVoiceCount)
	}

	// A note issued after Reset returns must be the only source of sound.
	s.NoteOn(0, 64, 100)
	if s.voices.activeVoiceCount != 1 {
		t.Fatalf("activeVoiceCount after NoteOn = %d, want 1", s.voices.activeVoiceCount)
	}
	if s.voices.voices[0].key != 64 {
		t.Fatalf("post-reset voice key = %d, want 64", s.voices.voices[0].key)
	}
	left, right := renderSamples(t, s, 1000)
	if peakOf(left, right) <= float64(nonAudible) {
		t.Fatal("expected audible output after serialized Reset and NoteOn")
	}
}

// timeAfter returns a channel that fires shortly, so the serialization test
// never hangs if something goes wrong.
func timeAfter() <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(ch)
	}()
	return ch
}
