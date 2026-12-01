// SPDX-FileCopyrightText: 2026 Tomi P. Hakala
// SPDX-License-Identifier: LGPL-2.1-or-later

package resampler

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"testing"
)

// Multi-channel end-of-stream contract.
//
// A multi-channel stream must be chunk-size independent and must drain
// completely once: ProcessMulti output plus FlushMulti tails, concatenated per
// channel, equal one-shot processing of the same input sample for sample.
// FlushMulti is terminal and idempotent (a second call returns empty slices),
// input after it without Reset is an explicit error, and Reset returns the
// instance to its just-constructed behaviour. These properties must hold
// identically with EnableParallel on and off.
//
// Reproducing the original bugs locally: build any multi-channel Config
// (Channels >= 2), feed a few hundred samples per channel through
// ProcessMulti, then drain. Calling the public Resampler.Flush (rather than
// FlushMulti) drained only channel 0 and silently left the delay-line tails of
// channels 1..N-1 in the stage buffers, so those channels came up short by the
// filter group delay (for example 136 samples at 44.1k->48k and 241 at
// 48k->44.1k QualityHigh; TestFlushMulti_MatchesMonoProcessFlush compares each
// channel against a mono Process+Flush). The drain was also not a hard stop:
// calling ProcessMulti again on the same instance without Reset silently
// appended a new stream onto the drained one, mixing the old tail into the new
// audio. TestFlushMulti_EachChannelReturnsItsOwnTail,
// TestFlushMulti_SecondFlushEmpty and
// TestFlushMulti_ProcessAfterFlushRequiresReset pin the corrected lifecycle.

// multiChannelRates are rate pairs covering single-stage DFT, integer
// decimation, multi-stage half-band + polyphase chains and near-unity
// polyphase remainders.
var multiChannelRates = [][2]float64{
	{44100, 48000},
	{48000, 44100},
	{48000, 16000},
	{96000, 16000},
	{192000, 48000},
	{8000, 48000},
	{48000, 48040},
	{48000, 23990},
}

// multiChannelQualities exercises the cubic, FIR and interpolation paths.
var multiChannelQualities = []QualityPreset{
	QualityQuick, QualityLow, QualityMedium, QualityHigh, QualityVeryHigh,
}

// makeMultiChannelInput builds channels with distinct content so a tail or a
// chunk misplaced on one channel cannot be hidden by identical signals.
func makeMultiChannelInput(channels, n int, rate float64) [][]float64 {
	in := make([][]float64, channels)
	for ch := range channels {
		in[ch] = make([]float64, n)
		for i := range in[ch] {
			t := float64(i) / rate
			in[ch][i] = 0.5*math.Sin(2*math.Pi*(300+220*float64(ch))*t+float64(ch)) +
				0.1*math.Sin(2*math.Pi*1234*t)
		}
	}
	return in
}

// runMultiStreamOneShot creates a resampler, feeds every channel in one
// ProcessMulti, drains with FlushMulti, and returns Process+Flush per channel.
func runMultiStreamOneShot(t *testing.T, inRate, outRate float64, q QualityPreset, parallel bool, input [][]float64) [][]float64 {
	t.Helper()
	r, err := New(newConfig(inRate, outRate, q, len(input), parallel))
	if err != nil {
		t.Fatalf("%g->%g q=%v: New: %v", inRate, outRate, q, err)
	}
	proc, err := r.ProcessMulti(input)
	if err != nil {
		t.Fatalf("%g->%g q=%v: ProcessMulti: %v", inRate, outRate, q, err)
	}
	mf, ok := r.(MultiFlusher)
	if !ok {
		t.Fatalf("%g->%g q=%v: resampler does not implement MultiFlusher", inRate, outRate, q)
	}
	tails, err := mf.FlushMulti()
	if err != nil {
		t.Fatalf("%g->%g q=%v: FlushMulti: %v", inRate, outRate, q, err)
	}
	out := make([][]float64, len(input))
	for ch := range input {
		out[ch] = append(slices.Clone(proc[ch]), tails[ch]...)
	}
	return out
}

// TestFlushMulti_ChunkSizeEquivalence is the core contract: whatever the
// chunking, ProcessMulti calls plus one FlushMulti must reproduce the one-shot
// result bit for bit, channel by channel. A tail dropped from channels 1..N-1
// or a boundary mixed into the middle of the stream shows up as a length or
// sample mismatch here.
func TestFlushMulti_ChunkSizeEquivalence(t *testing.T) {
	chunkPlans := [][]int{
		{1},
		{7},
		{63, 64, 65},
		{997},
		{1, 13, 470, 4096},
	}
	const n = 3000

	for _, rr := range multiChannelRates {
		for _, q := range multiChannelQualities {
			input := makeMultiChannelInput(3, n, rr[0])
			for _, parallel := range []bool{false, true} {
				ref := runMultiStreamOneShot(t, rr[0], rr[1], q, parallel, input)
				for pi, plan := range chunkPlans {
					name := fmt.Sprintf("%g->%g/q%d/par=%v/plan%d", rr[0], rr[1], q, parallel, pi)
					r, err := New(newConfig(rr[0], rr[1], q, len(input), parallel))
					if err != nil {
						t.Fatalf("%s: New: %v", name, err)
					}
					mf, ok := r.(MultiFlusher)
					if !ok {
						t.Fatalf("%s: resampler does not implement MultiFlusher", name)
					}
					got := make([][]float64, len(input))
					rng := rand.New(rand.NewSource(int64(pi) + 1))
					for pos := 0; pos < n; {
						size := plan[rng.Intn(len(plan))]
						size = min(size, n-pos)
						chunk := make([][]float64, len(input))
						for ch := range input {
							chunk[ch] = input[ch][pos : pos+size]
						}
						out, err := r.ProcessMulti(chunk)
						if err != nil {
							t.Fatalf("%s: ProcessMulti: %v", name, err)
						}
						for ch := range got {
							got[ch] = append(got[ch], out[ch]...)
						}
						pos += size
					}
					tails, err := mf.FlushMulti()
					if err != nil {
						t.Fatalf("%s: FlushMulti: %v", name, err)
					}
					for ch := range got {
						got[ch] = append(got[ch], tails[ch]...)
					}
					for ch := range got {
						if !slices.Equal(got[ch], ref[ch]) {
							t.Errorf("%s: channel %d differs from one-shot (len %d vs %d)",
								name, ch, len(got[ch]), len(ref[ch]))
						}
					}
				}
			}
		}
	}
}

// TestFlushMulti_ParallelMatchesSequential pins the parallel path to the
// sequential one: same input, same output, including every channel's tail.
func TestFlushMulti_ParallelMatchesSequential(t *testing.T) {
	const n = 4000
	for _, rr := range multiChannelRates {
		for _, q := range multiChannelQualities {
			input := makeMultiChannelInput(4, n, rr[0])

			seq, err := New(newConfig(rr[0], rr[1], q, len(input), false))
			if err != nil {
				t.Fatal(err)
			}
			par, err := New(newConfig(rr[0], rr[1], q, len(input), true))
			if err != nil {
				t.Fatal(err)
			}

			seqOut, err := seq.ProcessMulti(input)
			if err != nil {
				t.Fatalf("%g->%g q=%v seq: %v", rr[0], rr[1], q, err)
			}
			parOut, err := par.ProcessMulti(input)
			if err != nil {
				t.Fatalf("%g->%g q=%v par: %v", rr[0], rr[1], q, err)
			}
			for ch := range input {
				if !slices.Equal(seqOut[ch], parOut[ch]) {
					t.Errorf("%g->%g q=%v: channel %d ProcessMulti differs between parallel and sequential", rr[0], rr[1], q, ch)
				}
			}

			seqTail, err := seq.(MultiFlusher).FlushMulti()
			if err != nil {
				t.Fatal(err)
			}
			parTail, err := par.(MultiFlusher).FlushMulti()
			if err != nil {
				t.Fatal(err)
			}
			for ch := range input {
				if !slices.Equal(seqTail[ch], parTail[ch]) {
					t.Errorf("%g->%g q=%v: channel %d FlushMulti differs between parallel and sequential", rr[0], rr[1], q, ch)
				}
			}
		}
	}
}

// flushCountingStage is a Stage whose Flush emits a sample on every call and
// does not reset itself. It isolates the per-channel drained guard in
// flushChannel: without that guard a second drain would call this stage again
// and repeat its output.
type flushCountingStage struct {
	*stubStage
	flushes int
}

func (s *flushCountingStage) Process(input []float64) ([]float64, error) { return input, nil }

func (s *flushCountingStage) Flush() ([]float64, error) {
	s.flushes++
	return []float64{float64(s.flushes)}, nil
}

// TestFlushChannel_DrainsOnce pins the per-channel drained marker directly:
// a channel is drained at most once per stream even when its stages would
// happily emit on every Flush call, and Reset clears the marker.
func TestFlushChannel_DrainsOnce(t *testing.T) {
	stage := &flushCountingStage{stubStage: &stubStage{ratio: 1}}
	ch := &channelResampler{
		stages:  []Stage{stage},
		buffers: []*RingBuffer{NewRingBuffer(8), NewRingBuffer(8)},
	}
	r := &constantRateResampler{config: Config{Channels: 1}, channels: []*channelResampler{ch}}

	first, err := r.flushChannel(0, ch)
	if err != nil {
		t.Fatalf("first drain: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("first drain returned %d samples, want 1", len(first))
	}
	second, err := r.flushChannel(0, ch)
	if err != nil {
		t.Fatalf("second drain: %v", err)
	}
	if len(second) != 0 {
		t.Errorf("second drain returned %d samples, want 0", len(second))
	}
	if stage.flushes != 1 {
		t.Errorf("stage Flush called %d times, want 1", stage.flushes)
	}

	// Reset must clear the drained marker so the channel drains again.
	r.Reset()
	if _, err := r.flushChannel(0, ch); err != nil {
		t.Fatalf("drain after Reset: %v", err)
	}
	if stage.flushes != 2 {
		t.Errorf("after Reset stage Flush called %d times, want 2", stage.flushes)
	}
}

// TestFlushMulti_NeverFedStaysUsable verifies a drain on a fresh multi-channel
// instance (which returns empty slices) does not count as ending a stream:
// there was no stream to end, so input is still accepted and processed from
// the pristine initial state.
func TestFlushMulti_NeverFedStaysUsable(t *testing.T) {
	const channels = 2
	const n = 600
	input := makeMultiChannelInput(channels, n, 44100)
	want := runMultiStreamOneShot(t, 44100, 48000, QualityHigh, false, input)

	for _, name := range []string{"FlushMulti", "Flush"} {
		r, err := New(newConfig(44100, 48000, QualityHigh, channels, false))
		if err != nil {
			t.Fatal(err)
		}
		if name == "FlushMulti" {
			tails, err := r.(MultiFlusher).FlushMulti()
			if err != nil || len(tails) != channels {
				t.Fatalf("empty FlushMulti: %v, channels %d", err, len(tails))
			}
			for ch := range tails {
				if len(tails[ch]) != 0 {
					t.Fatalf("empty FlushMulti channel %d returned %d samples", ch, len(tails[ch]))
				}
			}
		} else {
			if tail, err := r.Flush(); err != nil || len(tail) != 0 {
				t.Fatalf("empty Flush: %d samples, err %v", len(tail), err)
			}
		}

		proc, err := r.ProcessMulti(input)
		if err != nil {
			t.Fatalf("%s on a never-fed instance then ProcessMulti: %v", name, err)
		}
		tails, err := r.(MultiFlusher).FlushMulti()
		if err != nil {
			t.Fatalf("%s then FlushMulti: %v", name, err)
		}
		for ch := range channels {
			got := append(slices.Clone(proc[ch]), tails[ch]...)
			if !slices.Equal(got, want[ch]) {
				t.Errorf("%s on a never-fed instance: channel %d differs from a pristine run (len %d vs %d)",
					name, ch, len(got), len(want[ch]))
			}
		}
	}
}

// TestFlushMulti_EachChannelReturnsItsOwnTail verifies FlushMulti does not
// just repeat channel 0's tail: each channel's drained tail must be the one
// that channel would produce on its own, and must be non-empty after a short
// stream whose filter has not yet released every buffered sample.
func TestFlushMulti_EachChannelReturnsItsOwnTail(t *testing.T) {
	const channels = 3
	const n = 500 // short enough that every preset holds a tail
	inRate, outRate := 44100.0, 48000.0

	input := makeMultiChannelInput(channels, n, inRate)
	multi, err := New(newConfig(inRate, outRate, QualityHigh, channels, false))
	if err != nil {
		t.Fatal(err)
	}
	proc, err := multi.ProcessMulti(input)
	if err != nil {
		t.Fatal(err)
	}
	tails, err := multi.(MultiFlusher).FlushMulti()
	if err != nil {
		t.Fatal(err)
	}

	for ch := range channels {
		// Independent reference for this channel through a mono instance.
		ref := runMultiStreamOneShot(t, inRate, outRate, QualityHigh, false, input[ch:ch+1])
		got := append(slices.Clone(proc[ch]), tails[ch]...)
		if !slices.Equal(got, ref[0]) {
			t.Errorf("channel %d: ProcessMulti+FlushMulti differs from mono Process+Flush (len %d vs %d)", ch, len(got), len(ref[0]))
		}
		if len(tails[ch]) == 0 {
			t.Errorf("channel %d: FlushMulti returned an empty tail for a %d-sample stream", ch, n)
		}
	}

	// Tails of channels with distinct content must not be identical copies.
	if slices.Equal(tails[0], tails[1]) || slices.Equal(tails[1], tails[2]) {
		t.Error("FlushMulti tails of distinct channels are identical; channel 0's tail may have been reused")
	}
}

// TestFlushMulti_SecondFlushEmpty verifies FlushMulti is idempotent: draining
// the same stream twice must not repeat the tail (or, because each stage Flush
// resets to fresh state, emit a phantom padding window instead).
func TestFlushMulti_SecondFlushEmpty(t *testing.T) {
	const channels = 3
	const n = 800
	input := makeMultiChannelInput(channels, n, 44100)

	for _, parallel := range []bool{false, true} {
		r, err := New(newConfig(44100, 48000, QualityHigh, channels, parallel))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.ProcessMulti(input); err != nil {
			t.Fatal(err)
		}
		mf := r.(MultiFlusher)

		first, err := mf.FlushMulti()
		if err != nil {
			t.Fatalf("parallel=%v: first FlushMulti: %v", parallel, err)
		}
		for ch, tail := range first {
			if len(tail) == 0 {
				t.Errorf("parallel=%v: channel %d: first FlushMulti returned no tail", parallel, ch)
			}
		}

		second, err := mf.FlushMulti()
		if err != nil {
			t.Fatalf("parallel=%v: second FlushMulti: %v", parallel, err)
		}
		if len(second) != channels {
			t.Fatalf("parallel=%v: second FlushMulti returned %d channels, want %d", parallel, len(second), channels)
		}
		for ch, tail := range second {
			if len(tail) != 0 {
				t.Errorf("parallel=%v: channel %d: second FlushMulti returned %d samples, want 0", parallel, ch, len(tail))
			}
		}
	}
}

// TestFlushMulti_MatchesMonoProcessFlush is the strongest form of the
// contract: a multi-channel stream (ProcessMulti in chunks plus one
// FlushMulti) must equal, per channel, a mono New(config) Process+Flush of the
// same samples. A dropped channel tail or a chunk-boundary artifact on any
// channel breaks this.
func TestFlushMulti_MatchesMonoProcessFlush(t *testing.T) {
	const channels = 3
	const n = 2000
	rates := [][2]float64{{44100, 48000}, {48000, 16000}, {96000, 48000}, {48000, 44100}}
	qualities := []QualityPreset{QualityQuick, QualityMedium, QualityHigh}

	for _, rr := range rates {
		for _, q := range qualities {
			input := makeMultiChannelInput(channels, n, rr[0])

			// Mono reference per channel: one Process+Flush each.
			want := make([][]float64, channels)
			var err error
			for ch := range channels {
				want[ch], err = runNewMono(slices.Clone(input[ch]), rr[0], rr[1], q, 0)
				if err != nil {
					t.Fatalf("%g->%g q=%v: mono ch%d: %v", rr[0], rr[1], q, ch, err)
				}
			}

			for _, parallel := range []bool{false, true} {
				for _, chunk := range []int{1, 61, 1000} {
					name := fmt.Sprintf("%g->%g/q%d/par=%v/chunk%d", rr[0], rr[1], q, parallel, chunk)
					r, err := New(newConfig(rr[0], rr[1], q, channels, parallel))
					if err != nil {
						t.Fatalf("%s: New: %v", name, err)
					}
					got := make([][]float64, channels)
					for pos := 0; pos < n; pos += chunk {
						end := min(pos+chunk, n)
						out, err := r.ProcessMulti([][]float64{input[0][pos:end], input[1][pos:end], input[2][pos:end]})
						if err != nil {
							t.Fatalf("%s: ProcessMulti: %v", name, err)
						}
						for ch := range got {
							got[ch] = append(got[ch], out[ch]...)
						}
					}
					tails, err := r.(MultiFlusher).FlushMulti()
					if err != nil {
						t.Fatalf("%s: FlushMulti: %v", name, err)
					}
					for ch := range channels {
						got[ch] = append(got[ch], tails[ch]...)
						if !slices.Equal(got[ch], want[ch]) {
							t.Errorf("%s: channel %d differs from mono Process+Flush (len %d vs %d)",
								name, ch, len(got[ch]), len(want[ch]))
						}
					}
				}
			}
		}
	}
}

// TestFlushMulti_AfterMonoFlushKeepsOtherTails verifies the two drain methods
// compose on a multi-channel instance: a Flush (channel 0) ends the stream but
// must not consume channels 1..N-1, whose tails a following FlushMulti still
// returns.
func TestFlushMulti_AfterMonoFlushKeepsOtherTails(t *testing.T) {
	const channels = 3
	const n = 700
	input := makeMultiChannelInput(channels, n, 44100)

	r, err := New(newConfig(44100, 48000, QualityHigh, channels, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ProcessMulti(input); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	// The stream is ended after Flush, so further input is refused.
	if _, err := r.ProcessMulti(input); !errors.Is(err, ErrStreamFlushed) {
		t.Errorf("ProcessMulti after Flush = %v, want ErrStreamFlushed", err)
	}
	tails, err := r.(MultiFlusher).FlushMulti()
	if err != nil {
		t.Fatalf("FlushMulti after Flush: %v", err)
	}
	if len(tails[0]) != 0 {
		t.Errorf("channel 0: FlushMulti after Flush returned %d samples, want 0 (already drained)", len(tails[0]))
	}
	for ch := 1; ch < channels; ch++ {
		if len(tails[ch]) == 0 {
			t.Errorf("channel %d: FlushMulti after Flush returned no tail; the channel was drained early", ch)
		}
	}
}

// TestFlushMulti_ProcessAfterFlushRequiresReset verifies that continuing a
// stream after FlushMulti without Reset is refused with ErrStreamFlushed
// instead of silently gluing new audio onto the drained stream, and that Reset
// makes the instance behave like a fresh one.
func TestFlushMulti_ProcessAfterFlushRequiresReset(t *testing.T) {
	const channels = 2
	const n = 1000
	input := makeMultiChannelInput(channels, n, 48000)

	for _, parallel := range []bool{false, true} {
		r, err := New(newConfig(48000, 16000, QualityHigh, channels, parallel))
		if err != nil {
			t.Fatal(err)
		}
		fresh := runMultiStreamOneShot(t, 48000, 16000, QualityHigh, parallel, input)

		// Drive this instance through the same stream, then drain it.
		if _, err := r.ProcessMulti(input); err != nil {
			t.Fatal(err)
		}
		if _, err := r.(MultiFlusher).FlushMulti(); err != nil {
			t.Fatal(err)
		}

		// New input on a drained multi-channel instance is an error, on each
		// entry point, without advancing any channel.
		if _, err := r.ProcessMulti(input); !errors.Is(err, ErrStreamFlushed) {
			t.Errorf("parallel=%v: ProcessMulti after FlushMulti = %v, want ErrStreamFlushed", parallel, err)
		}
		if _, err := r.Process(input[0]); !errors.Is(err, ErrStreamFlushed) {
			t.Errorf("parallel=%v: Process after FlushMulti = %v, want ErrStreamFlushed", parallel, err)
		}
		buf := make([]float64, r.(interface{ EstimateOutput(int) int }).EstimateOutput(n))
		if _, err := r.(interface {
			ProcessInto([]float64, []float64) (int, error)
		}).ProcessInto(input[0], buf); !errors.Is(err, ErrStreamFlushed) {
			t.Errorf("parallel=%v: ProcessInto after FlushMulti = %v, want ErrStreamFlushed", parallel, err)
		}

		// Reset then replay the same stream: identical to a fresh instance.
		r.Reset()
		if _, err := r.ProcessMulti(input); err != nil {
			t.Fatalf("parallel=%v: ProcessMulti after Reset: %v", parallel, err)
		}
		tails, err := r.(MultiFlusher).FlushMulti()
		if err != nil {
			t.Fatalf("parallel=%v: FlushMulti after Reset: %v", parallel, err)
		}
		for ch := range input {
			if len(tails[ch]) == 0 {
				t.Errorf("parallel=%v: channel %d: FlushMulti after Reset returned no tail", parallel, ch)
			}
		}

		// A full Reset-then-stream cycle must equal the fresh run.
		got := make([][]float64, channels)
		// Re-run via the same instance to compare with fresh.
		r.Reset()
		proc, err := r.ProcessMulti(input)
		if err != nil {
			t.Fatal(err)
		}
		tails, err = r.(MultiFlusher).FlushMulti()
		if err != nil {
			t.Fatal(err)
		}
		for ch := range channels {
			got[ch] = append(slices.Clone(proc[ch]), tails[ch]...)
			if !slices.Equal(got[ch], fresh[ch]) {
				t.Errorf("parallel=%v: channel %d after Reset differs from fresh instance", parallel, ch)
			}
		}
	}
}

// TestReset_MatchesFreshInstance verifies Reset clears every channel's filter
// state, delay lines and drained marker: an instance reset mid-stream and then
// fed a different stream produces exactly what a brand-new instance does.
func TestReset_MatchesFreshInstance(t *testing.T) {
	const channels = 3
	const n = 1200
	streamA := makeMultiChannelInput(channels, n, 44100)
	streamB := makeMultiChannelInput(channels, n, 44100)
	for ch := range streamB {
		for i := range streamB[ch] {
			streamB[ch][i] = -0.5 * streamB[ch][i]
		}
	}

	for _, rr := range multiChannelRates {
		for _, q := range multiChannelQualities {
			for _, parallel := range []bool{false, true} {
				fresh := runMultiStreamOneShot(t, rr[0], rr[1], q, parallel, streamB)

				r, err := New(newConfig(rr[0], rr[1], q, channels, parallel))
				if err != nil {
					t.Fatal(err)
				}
				// Partial stream A, drain it, then Reset.
				partial := make([][]float64, channels)
				for ch := range partial {
					partial[ch] = streamA[ch][:n/2]
				}
				if _, err := r.ProcessMulti(partial); err != nil {
					t.Fatal(err)
				}
				if _, err := r.(MultiFlusher).FlushMulti(); err != nil {
					t.Fatal(err)
				}
				r.Reset()

				proc, err := r.ProcessMulti(streamB)
				if err != nil {
					t.Fatalf("%g->%g q=%v: ProcessMulti after Reset: %v", rr[0], rr[1], q, err)
				}
				tails, err := r.(MultiFlusher).FlushMulti()
				if err != nil {
					t.Fatalf("%g->%g q=%v: FlushMulti after Reset: %v", rr[0], rr[1], q, err)
				}
				for ch := range channels {
					got := append(slices.Clone(proc[ch]), tails[ch]...)
					if !slices.Equal(got, fresh[ch]) {
						t.Errorf("%g->%g q=%v par=%v: channel %d after Reset differs from fresh (len %d vs %d)",
							rr[0], rr[1], q, parallel, ch, len(got), len(fresh[ch]))
					}
				}
			}
		}
	}
}

// TestProcessMulti_RejectsMalformedInput verifies that a channel count or
// per-channel length mismatch is rejected before any channel state advances:
// the caller can correct the input and retry, getting the same result as if
// the bad call had never happened. Both sequential and parallel paths must
// enforce this identically.
func TestProcessMulti_RejectsMalformedInput(t *testing.T) {
	const channels = 3
	const n = 900
	inRate, outRate := 48000.0, 16000.0

	good := makeMultiChannelInput(channels, n, inRate)
	// Reference: a fresh instance fed only the corrected input.
	want := runMultiStreamOneShot(t, inRate, outRate, QualityHigh, false, good)

	malformed := []struct {
		name  string
		input [][]float64
	}{
		{"too few channels", good[:channels-1]},
		{"too many channels", append(slices.Clone(good), make([]float64, n))},
		{"ragged lengths", [][]float64{good[0], good[1][:n-1], good[2]}},
	}
	for _, parallel := range []bool{false, true} {
		for _, bad := range malformed {
			r, err := New(newConfig(inRate, outRate, QualityHigh, channels, parallel))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.ProcessMulti(bad.input); !errors.Is(err, ErrInvalidInput) {
				t.Errorf("parallel=%v %s: err = %v, want ErrInvalidInput", parallel, bad.name, err)
			}
			// Multiple bad calls in a row must not accumulate state either.
			if _, err := r.ProcessMulti(bad.input); !errors.Is(err, ErrInvalidInput) {
				t.Errorf("parallel=%v %s: second bad call err = %v, want ErrInvalidInput", parallel, bad.name, err)
			}

			// Corrected input on the same instance equals a never-failed run.
			proc, err := r.ProcessMulti(good)
			if err != nil {
				t.Fatalf("parallel=%v %s: corrected ProcessMulti: %v", parallel, bad.name, err)
			}
			tails, err := r.(MultiFlusher).FlushMulti()
			if err != nil {
				t.Fatalf("parallel=%v %s: FlushMulti: %v", parallel, bad.name, err)
			}
			for ch := range channels {
				got := append(slices.Clone(proc[ch]), tails[ch]...)
				if !slices.Equal(got, want[ch]) {
					t.Errorf("parallel=%v %s: channel %d differs from a never-failed run (len %d vs %d)",
						parallel, bad.name, ch, len(got), len(want[ch]))
				}
			}
		}
	}
}

// TestProcessMulti_UnequalLengthsDoNotAdvanceAlsoMixedChunkChunking verifies
// the retry guarantee holds when the corrected input is then fed in several
// chunks, not just one: the rejected call must not have shifted the stream.
func TestProcessMulti_RejectedCallLeavesNoPartialChunk(t *testing.T) {
	const channels = 2
	const n = 1500
	inRate, outRate := 44100.0, 48000.0
	good := makeMultiChannelInput(channels, n, inRate)
	want := runMultiStreamOneShot(t, inRate, outRate, QualityMedium, false, good)

	r, err := New(newConfig(inRate, outRate, QualityMedium, channels, false))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ProcessMulti([][]float64{good[0], good[1][:n/2]}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ragged input err = %v, want ErrInvalidInput", err)
	}

	got := make([][]float64, channels)
	const chunk = 377
	for pos := 0; pos < n; pos += chunk {
		end := min(pos+chunk, n)
		out, err := r.ProcessMulti([][]float64{good[0][pos:end], good[1][pos:end]})
		if err != nil {
			t.Fatal(err)
		}
		for ch := range got {
			got[ch] = append(got[ch], out[ch]...)
		}
	}
	tails, err := r.(MultiFlusher).FlushMulti()
	if err != nil {
		t.Fatal(err)
	}
	for ch := range channels {
		got[ch] = append(got[ch], tails[ch]...)
		if !slices.Equal(got[ch], want[ch]) {
			t.Errorf("channel %d: chunked run after a rejected call differs from one-shot (len %d vs %d)", ch, len(got[ch]), len(want[ch]))
		}
	}
}
