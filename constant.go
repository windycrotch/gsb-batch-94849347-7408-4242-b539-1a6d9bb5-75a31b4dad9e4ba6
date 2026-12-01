// SPDX-FileCopyrightText: 2025 Tomi P. Hakala
// SPDX-License-Identifier: LGPL-2.1-or-later

package resampler

import (
	"fmt"
	"math"
	"sync"

	pipelinepkg "github.com/tphakala/go-audio-resampler/internal/pipeline"
)

// constantRateResampler implements fixed-ratio resampling.
// It uses a multi-stage pipeline approach similar to libsoxr,
// combining different algorithms for optimal performance.
type constantRateResampler struct {
	config   Config
	ratio    float64
	pipeline *Pipeline

	// Per-channel state
	channels []*channelResampler

	// streamEnded records that Flush (or FlushMulti) ended a multi-channel
	// stream that had received input. While it is set, every input entry
	// point returns ErrStreamFlushed so a caller starting an unrelated stream
	// without Reset gets an explicit error instead of the drained stream's
	// leftover state glued onto the new audio. Only multi-channel instances
	// consult it: mono instances keep their historical Process-after-Flush
	// lifecycle, and a Flush on a never-fed instance is a no-op that leaves
	// the instance usable (nothing was drained).
	streamEnded bool

	// started records that some input has been processed since construction
	// or the last Reset. It distinguishes a drain that really ended a stream
	// from a Flush called on a fresh instance.
	started bool

	// Grow-only float64 scratch buffers reused by ProcessFloat32Into to convert
	// float32 input/output without allocating on every call. The engine's
	// growStableLen/appendStable helpers live in internal/engine and are not
	// importable here, so the grow-only sizing is done inline.
	f32in  []float64
	f32out []float64
}

// channelResampler holds per-channel state.
type channelResampler struct {
	stages  []Stage
	buffers []*RingBuffer

	// drained records that this channel's tail was already returned by
	// FlushMulti (or Flush) in a multi-channel instance. A drained stream
	// accepts no more input until Reset, so a caller that forgets to Reset
	// gets an explicit ErrStreamFlushed instead of a second stream silently
	// glued onto the first one's leftover state. The marker is not used for
	// mono instances, which keep their historical Process-after-Flush
	// behaviour (the stages' own Flush resets them to a fresh stream).
	drained bool

	// Pre-allocated scratch buffer reused by ReadInto to avoid allocations.
	readScratch []float64
}

// newConstantRateResampler creates a new constant-rate resampler.
func newConstantRateResampler(config *Config, ratio float64) (*constantRateResampler, error) {
	r := &constantRateResampler{
		config:   *config,
		ratio:    ratio,
		channels: make([]*channelResampler, config.Channels),
	}

	// Build the processing pipeline based on quality and ratio
	pipeline, err := buildPipeline(config, ratio)
	if err != nil {
		return nil, fmt.Errorf("failed to build pipeline: %w", err)
	}
	r.pipeline = pipeline

	// Initialize per-channel state
	for i := range config.Channels {
		ch := &channelResampler{
			stages:  make([]Stage, len(pipeline.stages)),
			buffers: make([]*RingBuffer, len(pipeline.stages)+1),
		}

		// Create stage instances for this channel
		for j, stageSpec := range pipeline.stages {
			stage, err := createStage(stageSpec, config)
			if err != nil {
				return nil, fmt.Errorf("failed to create stage %d: %w", j, err)
			}
			ch.stages[j] = stage
		}

		// Create buffers between stages
		for j := 0; j <= len(pipeline.stages); j++ {
			bufferSize := defaultBufferSize
			if config.MaxInputSize > 0 && j == 0 {
				bufferSize = config.MaxInputSize * bufferSizeMultiplier
			}
			ch.buffers[j] = NewRingBuffer(bufferSize)
		}

		r.channels[i] = ch
	}

	return r, nil
}

// Process resamples a mono audio channel.
func (r *constantRateResampler) Process(input []float64) ([]float64, error) {
	if len(r.channels) == 0 {
		return nil, fmt.Errorf("no channels initialized")
	}
	if err := r.checkDrained(); err != nil {
		return nil, err
	}

	// Use first channel for mono processing
	if len(input) > 0 {
		r.started = true
	}
	return r.processChannel(0, input)
}

// ProcessInto resamples input into the caller-provided output buffer.
// It writes up to len(output) samples and returns the number of valid samples;
// callers should consume output[:n]. The buffer tail beyond n is undefined.
//
// If output is too small, ProcessInto returns ErrBufferTooSmall before any
// processing state is advanced, so callers can retry with a larger buffer.
func (r *constantRateResampler) ProcessInto(input, output []float64) (int, error) {
	if len(r.channels) == 0 {
		return 0, fmt.Errorf("no channels initialized")
	}
	if len(output) < r.EstimateOutput(len(input)) {
		return 0, ErrBufferTooSmall
	}
	if err := r.checkDrained(); err != nil {
		return 0, err
	}
	if len(input) > 0 {
		r.started = true
	}

	return r.processChannelInto(0, input, output)
}

// checkDrained rejects input once a multi-channel stream has ended via Flush
// or FlushMulti. It applies to multi-channel instances only: a single-channel
// instance keeps the historical behaviour where Flush is terminal at the stage
// level but Process afterwards starts a clean stream.
func (r *constantRateResampler) checkDrained() error {
	if r.multiChannel() && r.streamEnded {
		return ErrStreamFlushed
	}
	return nil
}

// endStream marks a drained multi-channel stream as ended, so further input
// is refused until Reset. A drain on an instance that never received input
// (both Flush and FlushMulti on a fresh resampler return empty results) ends
// nothing: there is no stream to protect.
func (r *constantRateResampler) endStream() {
	if r.multiChannel() && r.started {
		r.streamEnded = true
	}
}

// multiChannel reports whether this instance holds more than one channel.
// The drained-stream guard applies to multi-channel streams only, keeping
// the historical mono Flush/Process lifecycle intact.
func (r *constantRateResampler) multiChannel() bool {
	return len(r.channels) > 1
}

// EstimateOutput returns the maximum number of output samples that
// processing inputLen input samples may produce. Callers should allocate
// output buffers of at least this size for ProcessInto.
func (r *constantRateResampler) EstimateOutput(inputLen int) int {
	return int(float64(inputLen)*r.ratio) + estimateOutputMargin
}

// ProcessFloat32 resamples float32 audio data.
// Internally converts to float64 for processing, then converts back.
// This approach maintains numerical precision during resampling while
// supporting float32 I/O. The conversion overhead is minimal compared
// to the filter computation (~5% of total time for typical buffers).
// Native float32 processing would require duplicating the engine with
// generic types, which is a trade-off between code complexity and performance.
func (r *constantRateResampler) ProcessFloat32(input []float32) ([]float32, error) {
	if len(r.channels) > 0 {
		if err := r.checkDrained(); err != nil {
			return nil, err
		}
	}

	// Convert to float64 for high-precision internal processing
	input64 := make([]float64, len(input))
	for i, v := range input {
		input64[i] = float64(v)
	}

	output64, err := r.Process(input64)
	if err != nil {
		return nil, err
	}

	output32 := make([]float32, len(output64))
	for i, v := range output64 {
		output32[i] = float32(v)
	}

	return output32, nil
}

// ProcessFloat32Into resamples float32 input into the caller-provided float32
// output buffer. It is the caller-owned-output, float32 counterpart of
// ProcessInto: it writes up to len(output) samples, returns the count, and
// returns ErrBufferTooSmall before advancing state if output cannot hold
// EstimateOutput(len(input)) samples.
//
// Unlike ProcessFloat32, which allocates an input, intermediate, and output
// slice on every call, this method reuses grow-only internal scratch buffers
// for the float32<->float64 conversion, so it performs zero allocations once
// warm. Processing still runs through the float64 pipeline for precision.
//
// Single-channel only, matching ProcessFloat32 and the float64 ProcessInto.
// It is not safe for concurrent use with itself or the other Process methods.
func (r *constantRateResampler) ProcessFloat32Into(input, output []float32) (int, error) {
	if len(r.channels) == 0 {
		return 0, fmt.Errorf("no channels initialized")
	}
	required := r.EstimateOutput(len(input))
	if len(output) < required {
		return 0, ErrBufferTooSmall // checked before any state is advanced
	}
	if err := r.checkDrained(); err != nil {
		return 0, err
	}
	if len(input) > 0 {
		r.started = true
	}

	// Grow-only float32 -> float64 input scratch.
	if cap(r.f32in) < len(input) {
		r.f32in = make([]float64, len(input))
	} else {
		r.f32in = r.f32in[:len(input)]
	}
	for i, v := range input {
		r.f32in[i] = float64(v)
	}

	// Grow-only float64 output scratch sized to the estimated output bound, not
	// the caller's buffer. processChannelInto never produces more than
	// EstimateOutput samples, so sizing to required keeps the scratch bounded by
	// input length instead of letting an oversized caller buffer grow it without
	// limit for the lifetime of the resampler.
	if cap(r.f32out) < required {
		r.f32out = make([]float64, required)
	} else {
		r.f32out = r.f32out[:required]
	}

	n, err := r.processChannelInto(0, r.f32in, r.f32out)
	if err != nil {
		return 0, err
	}
	for i := range n {
		output[i] = float32(r.f32out[i])
	}
	return n, nil
}

// ProcessMulti processes multiple audio channels.
// When EnableParallel is true in config, channels are processed concurrently.
// Otherwise, channels are processed sequentially.
//
// The input shape is validated before any channel state is touched: the
// number of slices must equal the configured channel count and every channel
// must carry the same number of samples. A rejected call leaves the instance
// exactly as it was, so the caller can correct the input and retry, getting
// the same result as if the bad call had never happened.
func (r *constantRateResampler) ProcessMulti(input [][]float64) ([][]float64, error) {
	if len(input) != r.config.Channels {
		return nil, fmt.Errorf("%w: expected %d channels, got %d", ErrInvalidInput, r.config.Channels, len(input))
	}
	if err := validateChannelLengths(input); err != nil {
		return nil, err
	}
	if err := r.checkDrained(); err != nil {
		return nil, err
	}
	for _, c := range input {
		if len(c) > 0 {
			r.started = true
			break
		}
	}

	output := make([][]float64, len(input))

	// Sequential processing (default or when parallel disabled)
	if !r.config.EnableParallel || len(input) <= 1 {
		for ch := range input {
			result, err := r.processChannel(ch, input[ch])
			if err != nil {
				return nil, fmt.Errorf("channel %d: %w", ch, err)
			}
			output[ch] = result
		}
		return output, nil
	}

	// Parallel processing: process channels concurrently
	var wg sync.WaitGroup
	errChan := make(chan error, len(input))

	for ch := range input {
		wg.Add(1)
		go func(channel int) {
			defer wg.Done()

			result, err := r.processChannel(channel, input[channel])
			if err != nil {
				errChan <- fmt.Errorf("channel %d: %w", channel, err)
				return
			}
			output[channel] = result
		}(ch)
	}

	wg.Wait()
	close(errChan)

	// Check for errors
	for err := range errChan {
		if err != nil {
			return nil, err
		}
	}

	return output, nil
}

// processChannel processes a single channel through the pipeline.
func (r *constantRateResampler) processChannel(channel int, input []float64) ([]float64, error) {
	if channel >= len(r.channels) {
		return nil, fmt.Errorf("channel %d out of range", channel)
	}

	ch := r.channels[channel]

	// New input starts a fresh segment on this channel: the previous Flush
	// drained and terminal state no longer applies, so a Flush after this
	// call (and no further input in between) drains this segment's tail.
	// This per-channel flag is written under the caller's serialization (on
	// the parallel path each goroutine owns exactly one channel).
	ch.drained = false

	// Add input to first buffer
	ch.buffers[0].Write(input)

	// Process through each stage
	for i, stage := range ch.stages {
		inputBuffer := ch.buffers[i]
		outputBuffer := ch.buffers[i+1]

		// Read all available input in a single pass (matching processChannelInto)
		// rather than looping over GetMinInput()-sized chunks. The stages are
		// streaming-stateful, so chunk granularity does not affect the output
		// (verified bit-identical by TestNewPath_ProcessInto_MatchesProcess), and
		// one large read trims per-iteration overhead on this allocating path.
		// Reading the whole buffer drains it in one go, so this is a single
		// guarded read rather than a loop.
		if avail := inputBuffer.Available(); avail >= stage.GetMinInput() {
			chunk := inputBuffer.Read(avail)

			// Process through stage
			output, err := stage.Process(chunk)
			if err != nil {
				return nil, fmt.Errorf("stage %d processing error: %w", i, err)
			}

			// Write to next buffer
			outputBuffer.Write(output)
		}
	}

	// Read final output
	finalBuffer := ch.buffers[len(ch.buffers)-1]
	return finalBuffer.ReadAll(), nil
}

// processChannelInto processes a single channel through the pipeline using the
// zero-copy path when available, and writes the output into dst. Returns the
// number of samples written.
func (r *constantRateResampler) processChannelInto(channel int, input, dst []float64) (int, error) {
	if channel >= len(r.channels) {
		return 0, fmt.Errorf("channel %d out of range", channel)
	}

	ch := r.channels[channel]

	// New input starts a fresh segment on this channel (see processChannel):
	// the previous Flush's terminal marker no longer applies.
	ch.drained = false

	ch.buffers[0].Write(input)

	for i, stage := range ch.stages {
		inputBuffer := ch.buffers[i]
		outputBuffer := ch.buffers[i+1]

		zcStage, hasZC := stage.(pipelinepkg.ZeroCopyProcessor)

		for inputBuffer.Available() >= stage.GetMinInput() {
			avail := inputBuffer.Available()
			if cap(ch.readScratch) < avail {
				ch.readScratch = make([]float64, avail)
			} else {
				ch.readScratch = ch.readScratch[:avail]
			}
			n := inputBuffer.ReadInto(ch.readScratch)
			chunk := ch.readScratch[:n]

			var output []float64
			var err error
			if hasZC {
				output, err = zcStage.ProcessZeroCopy(chunk)
			} else {
				output, err = stage.Process(chunk)
			}
			if err != nil {
				return 0, fmt.Errorf("stage %d processing error: %w", i, err)
			}

			outputBuffer.Write(output)
		}
	}

	finalBuffer := ch.buffers[len(ch.buffers)-1]
	if finalBuffer.Available() > len(dst) {
		panic("go-audio-resampler: EstimateOutput underestimated actual output length")
	}
	n := finalBuffer.ReadInto(dst)
	return n, nil
}

// Flush drains channel 0's pipeline. For multi-channel streams processed
// via ProcessMulti, use FlushMulti to drain every channel.
//
// Flush is terminal for channel 0: a second Flush returns an empty slice.
// On a multi-channel instance it also ends the multi-channel stream, so a
// later ProcessMulti returns ErrStreamFlushed rather than continuing with
// channel 0 already drained by a different call. Channels 1..N-1 are left
// untouched, so a following FlushMulti still returns their tails. Reset
// re-arms the instance.
func (r *constantRateResampler) Flush() ([]float64, error) {
	if len(r.channels) == 0 {
		return []float64{}, nil
	}
	out, err := r.flushChannel(0, r.channels[0])
	if err != nil {
		return nil, err
	}
	r.endStream()
	return out, nil
}

// flushChannel drains one channel's multi-stage pipeline. Stages are flushed
// front-to-back: pending input (including the previous stage's flushed tail)
// is processed through the stage before flushing its delay line, so the tail
// propagates all the way to the final buffer (issue #37).
//
// flushChannel is idempotent per stream: once a channel has been drained, a
// second call returns nothing instead of re-emitting the tail. Each stage's
// Flush already returns to its fresh state, so without this guard a second
// drain would push fresh padding through the stages and hand the caller a
// phantom burst of zeros.
func (r *constantRateResampler) flushChannel(chIdx int, ch *channelResampler) ([]float64, error) {
	if ch.drained {
		return []float64{}, nil
	}

	for i, stage := range ch.stages {
		inputBuffer := ch.buffers[i]
		outputBuffer := ch.buffers[i+1]

		if avail := inputBuffer.Available(); avail > 0 {
			out, err := stage.Process(inputBuffer.Read(avail))
			if err != nil {
				return nil, fmt.Errorf("channel %d stage %d flush-process error: %w", chIdx, i, err)
			}
			if len(out) > 0 {
				outputBuffer.Write(out)
			}
		}

		out, err := stage.Flush()
		if err != nil {
			return nil, fmt.Errorf("channel %d stage %d flush error: %w", chIdx, i, err)
		}
		if len(out) > 0 {
			outputBuffer.Write(out)
		}
	}

	ch.drained = true

	finalBuffer := ch.buffers[len(ch.buffers)-1]
	return finalBuffer.ReadAll(), nil
}

// FlushMulti flushes every channel's pipeline independently, returning one
// slice per channel. It is the multi-channel counterpart of Flush and the
// way to drain a ProcessMulti stream without dropping channels 1..N-1.
//
// FlushMulti drains each channel exactly once. Calling it again on the same
// stream returns one empty slice per channel; it never repeats the tail.
// After FlushMulti the instance is terminal until Reset: Process,
// ProcessMulti, ProcessInto and ProcessFloat32* return ErrStreamFlushed, so a
// caller that starts an unrelated stream without resetting gets an explicit
// error instead of the old tail mixed into the new audio.
func (r *constantRateResampler) FlushMulti() ([][]float64, error) {
	if len(r.channels) == 0 {
		return [][]float64{}, nil
	}

	output := make([][]float64, len(r.channels))
	for chIdx, ch := range r.channels {
		flushed, err := r.flushChannel(chIdx, ch)
		if err != nil {
			return nil, err
		}
		output[chIdx] = flushed
	}
	r.endStream()
	return output, nil
}

// validateChannelLengths rejects a multi-channel input whose channels carry
// different sample counts. Equal lengths are required for the per-channel
// outputs to line up in time; accepting ragged input would silently desync the
// channels. Nothing has been written to any pipeline when this runs.
func validateChannelLengths(input [][]float64) error {
	if len(input) == 0 {
		return nil
	}
	n := len(input[0])
	for ch := 1; ch < len(input); ch++ {
		if len(input[ch]) != n {
			return fmt.Errorf("%w: channel 0 has %d samples, channel %d has %d",
				ErrInvalidInput, n, ch, len(input[ch]))
		}
	}
	return nil
}

// startupDeficitStage is the accounting contract stages provide for accurate
// latency reporting: the un-rounded startup deficit in the stage's own
// output-sample domain. Compile-time assertions in stages.go keep every
// production stage type on this path.
type startupDeficitStage interface {
	StartupDeficit() float64
}

// GetLatency returns the pipeline's startup deficit in output samples: how
// many samples early Process calls withhold while the stage filters prime.
// Each stage's deficit is converted into the final output rate domain
// through the downstream stages' ratios before summing.
func (r *constantRateResampler) GetLatency() int {
	if r.pipeline == nil || len(r.channels) == 0 {
		return 0
	}
	ch := r.channels[0]
	if ch == nil || len(ch.stages) == 0 {
		return 0
	}
	total := 0.0
	for i, stage := range ch.stages {
		var deficit float64
		if s, ok := stage.(startupDeficitStage); ok {
			deficit = s.StartupDeficit()
		} else {
			// Fallback for stages without deficit accounting: group-delay
			// heuristic converted to the stage's output domain.
			deficit = float64(stage.GetLatency()) * stage.GetRatio()
		}
		for _, downstream := range ch.stages[i+1:] {
			deficit *= downstream.GetRatio()
		}
		total += deficit
	}
	return int(math.Ceil(total))
}

// Reset clears all internal state.
//
// Every channel's stage state, delay lines and per-channel drained marker are
// cleared, and the instance-wide stream-ended marker is cleared, so the
// instance behaves exactly like a freshly constructed one: the same input
// produces the same output, and Flush/FlushMulti are available again.
func (r *constantRateResampler) Reset() {
	// No locking: doc.go documents that calls on a single instance must be
	// serialized by the caller (standard for stateful streaming DSP), so a mutex
	// here would protect nothing while falsely implying cross-method safety.
	for _, ch := range r.channels {
		// Reset all stages
		for _, stage := range ch.stages {
			stage.Reset()
		}

		// Clear all buffers
		for _, buffer := range ch.buffers {
			buffer.Clear()
		}

		// Re-arm the channel for a new stream so Flush/FlushMulti drain a real
		// tail again after a previous drain.
		ch.drained = false
	}
	r.streamEnded = false
	r.started = false
}

// GetRatio returns the resampling ratio.
func (r *constantRateResampler) GetRatio() float64 {
	return r.ratio
}

// GetInfo returns information about the resampler.
func (r *constantRateResampler) GetInfo() Info {
	info := Info{
		Algorithm: "multi-stage",
		Latency:   r.GetLatency(),
	}

	// Calculate total memory usage
	var memUsage int64
	for _, ch := range r.channels {
		for _, buffer := range ch.buffers {
			memUsage += int64(buffer.Capacity() * bytesPerFloat64)
		}
		for _, stage := range ch.stages {
			memUsage += stage.GetMemoryUsage()
		}
	}
	info.MemoryUsage = memUsage

	// Get stage information from first channel
	if len(r.channels) > 0 && len(r.channels[0].stages) > 0 {
		// Report info from primary stage
		primaryStage := r.channels[0].stages[0]
		info.FilterLength = primaryStage.GetFilterLength()
		info.Phases = primaryStage.GetPhases()

		// Check for SIMD
		if simd := primaryStage.GetSIMDInfo(); simd != "" {
			info.SIMDEnabled = true
			info.SIMDType = simd
		}
	}

	return info
}
