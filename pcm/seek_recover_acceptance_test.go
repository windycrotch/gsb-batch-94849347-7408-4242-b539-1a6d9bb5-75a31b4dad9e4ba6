package pcm

import (
	"bytes"
	"errors"
	"io"
	"testing"

	flac "github.com/tphakala/go-flac"
)

// These tests are the acceptance matrix for the decoder's seek-failure contract and
// for reusing a decoder across streams (through Reset, as a pool does):
//
//   - a normal seek lands sample-accurately and the tail is byte-identical to the
//     sequential decode,
//   - a failed seek is sticky: Read and WriteTo return that exact error and no audio,
//   - once the failure condition is gone, a re-seek recovers the decoder and the tail
//     is byte-identical to the sequential decode (MD5 and sample-count checks skipped
//     after a seek, as before),
//   - Reset onto another stream leaves nothing of the previous stream visible,
//   - a seek into a frame the source cuts short reports ErrTruncatedStream wrapping
//     io.ErrUnexpectedEOF, and that error is sticky too.
//
// Every audio comparison is against a plain sequential decode of the same stream, so a
// wrong landing offset, a stale pending window, or a stale conversion/md5 policy shows
// up as a byte mismatch rather than merely a mismatched position.

// sequentialDecode returns the full PCM of stream decoded sequentially, failing the
// test on any error (so the stream is known-good and carries a verifiable MD5).
func sequentialDecode(t *testing.T, stream []byte) []byte {
	t.Helper()
	_, pcmBytes := decodeAll(t, bytes.NewReader(stream))
	return pcmBytes
}

// tailFrom returns the suffix of full starting at inter-channel sample target for the
// given sample layout.
func tailFrom(full []byte, target int64, channels, bps int) []byte {
	off := target * int64(channels*((bps+7)/8))
	if off > int64(len(full)) {
		return full[len(full):]
	}
	return full[off:]
}

func TestSeekAcceptanceNormalSeekMatchesSequential(t *testing.T) {
	const ch, bps = 2, 16
	data, total := encodeRamp(t, ch, bps, 6*4096+777) // six full blocks + a short tail
	full := sequentialDecode(t, data)

	for _, target := range []int64{0, 1, 4095, 4096, 4097, 3*4096 + 17, int64(total) - 1} {
		dec, err := NewDecoder(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("NewDecoder: %v", err)
		}
		landed, err := dec.SeekToSample(target)
		if err != nil || landed != target {
			t.Fatalf("SeekToSample(%d) = (%d, %v), want (%d, nil)", target, landed, err, target)
		}
		got, err := io.ReadAll(dec)
		if err != nil {
			t.Fatalf("read after seek %d: %v", target, err)
		}
		if want := tailFrom(full, target, ch, bps); !bytes.Equal(got, want) {
			t.Fatalf("tail after seek %d: got %d bytes, want %d identical bytes", target, len(got), len(want))
		}
	}
}

// TestSeekAcceptanceFailureStickyAndRecovery drives the source into a transient I/O
// failure during the seek probe, then repairs it. The failed seek must stick to both
// Read and WriteTo (returning the very same error value, serving no audio), and a
// re-seek must fully restore byte-exact decoding from the new target.
func TestSeekAcceptanceFailureStickyAndRecovery(t *testing.T) {
	const ch, bps = 2, 16
	data, total := encodeRamp(t, ch, bps, 8*4096+321)
	full := sequentialDecode(t, data)

	src := newFailingSource(data)
	dec, err := NewDecoder(src)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	// Decode part of the stream first, so pending audio exists when the seek fails and
	// a decoder that merely resumed would serve bytes from the abandoned position.
	if _, err := io.ReadFull(dec, make([]byte, 256)); err != nil {
		t.Fatalf("initial read: %v", err)
	}
	infoBefore, depthBefore := dec.Info(), dec.OutputBitDepth()

	src.arm(0)
	const failedTarget = 6 * 4096
	landed, seekErr := dec.SeekToSample(failedTarget)
	if seekErr == nil {
		t.Fatalf("SeekToSample(%d) unexpectedly succeeded (landed %d) with the source armed", failedTarget, landed)
	}
	src.disarm() // the cause is gone; a live decoder would now decode from the wrong place

	if got := dec.Info(); got != infoBefore {
		t.Fatalf("Info() changed across a failed seek: %+v vs %+v", got, infoBefore)
	}
	if got := dec.OutputBitDepth(); got != depthBefore {
		t.Fatalf("OutputBitDepth() changed across a failed seek: %d vs %d", got, depthBefore)
	}

	// Read must surface the seek's error, not a reinterpretation of it.
	if n, err := dec.Read(make([]byte, 512)); n != 0 || !errors.Is(err, seekErr) {
		t.Fatalf("Read after failed seek = (%d, %v), want (0, %v) — the seek error itself, no audio", n, err, seekErr)
	}
	if n, err := dec.WriteTo(io.Discard); n != 0 || !errors.Is(err, seekErr) {
		t.Fatalf("WriteTo after failed seek = (%d, %v), want (0, %v) — the seek error itself, no audio", n, err, seekErr)
	}

	// Recovery: the same decoder, now that the source works again.
	const recovered = 2*4096 + 5
	landed, err = dec.SeekToSample(recovered)
	if err != nil || landed != recovered {
		t.Fatalf("recovery SeekToSample(%d) = (%d, %v)", recovered, landed, err)
	}
	got, err := io.ReadAll(dec)
	if err != nil {
		t.Fatalf("read after recovery seek: %v (a seek must skip the MD5 and sample-count checks)", err)
	}
	if want := tailFrom(full, recovered, ch, bps); !bytes.Equal(got, want) {
		t.Fatalf("recovered tail: got %d bytes, want %d identical bytes", len(got), len(want))
	}

	// A second failure and recovery on the same decoder must behave identically.
	src.arm(0)
	if _, err := dec.SeekToSample(3 * 4096); err == nil {
		t.Fatal("second armed seek unexpectedly succeeded")
	}
	src.disarm()
	const recovered2 = 1 * 4096
	if landed, err := dec.SeekToSample(recovered2); err != nil || landed != recovered2 {
		t.Fatalf("second recovery SeekToSample(%d) = (%d, %v)", recovered2, landed, err)
	}
	if got, err := io.ReadAll(dec); err != nil {
		t.Fatalf("read after second recovery: %v", err)
	} else if want := tailFrom(full, recovered2, ch, bps); !bytes.Equal(got, want) {
		t.Fatalf("second recovered tail: got %d bytes, want %d identical bytes", len(got), len(want))
	}

	if int64(total) != int64(len(full))/int64(ch*((bps+7)/8)) {
		t.Fatalf("reference length mismatch: %d samples vs %d bytes", total, len(full))
	}
}

// TestSeekAcceptanceFailedSeekThenResetTakesOver models the pool hand-off: one goroutine
// drives a decoder into the hard-failed seek state and abandons it; another takes the
// same decoder over with Reset onto a different stream and must get a decoder that
// behaves exactly like a fresh one. The old stream carries tags, a vendor string, a
// SEEKTABLE, a corrupted MD5 and a WithConvertTo target, so any field that leaks would
// be observable: Tags/Vendor, OutputBitDepth, the seek table narrowing, or the MD5-skip
// policy.
func TestSeekAcceptanceFailedSeekThenResetTakesOver(t *testing.T) {
	oldCfg := Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5,
		SeekTableInterval: 4096, SeekTableMaxPoints: 16,
		Tags:   []flac.Tag{{Name: "TITLE", Value: "old stream"}},
		Vendor: "old-vendor",
	}
	var sink seekBuffer
	enc, err := NewEncoder(&sink, oldCfg)
	if err != nil {
		t.Fatalf("NewEncoder(old): %v", err)
	}
	if _, err := enc.Write(genPCM(oldCfg, 8*4096)); err != nil {
		t.Fatalf("write old: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("close old: %v", err)
	}
	oldStream := corruptMD5(sink.Bytes())

	// New stream: a different shape, untagged, valid MD5, no seek table.
	newCfg := Config{SampleRate: 48000, Channels: 1, BitDepth: 24, CompressionLevel: 3}
	newStream := makeStream(t, newCfg, 9000)
	fresh, err := NewDecoder(bytes.NewReader(newStream))
	if err != nil {
		t.Fatalf("NewDecoder(new): %v", err)
	}
	wantInfo := fresh.Info()
	gotWant, err := io.ReadAll(fresh)
	if err != nil {
		t.Fatalf("reference decode(new): %v", err)
	}

	// Old decoder: conversion target and MD5 skip in force, tags and seek points live.
	src := newFailingSource(oldStream)
	d, err := NewDecoder(src, WithConvertTo(16), SkipMD5Verification())
	if err != nil {
		t.Fatalf("NewDecoder(old): %v", err)
	}
	if d.OutputBitDepth() != 16 || len(d.Tags()) != 1 || d.Vendor() != "old-vendor" {
		t.Fatalf("precondition: old decoder state not set up (depth %d, tags %v, vendor %q)",
			d.OutputBitDepth(), d.Tags(), d.Vendor())
	}
	if len(d.seekPoints) == 0 {
		t.Fatal("precondition: old stream carries no parsed SEEKTABLE points")
	}
	if _, err := io.ReadFull(d, make([]byte, 64)); err != nil {
		t.Fatalf("partial decode(old): %v", err)
	}
	src.arm(0)
	if _, err := d.SeekToSample(4 * 4096); err == nil {
		t.Fatal("armed seek on the old decoder unexpectedly succeeded")
	}
	src.disarm()

	// The first goroutine abandons d here (a pool would Put it now). The second takes
	// it over with Reset and no options at all.
	if err := d.Reset(bytes.NewReader(newStream)); err != nil {
		t.Fatalf("Reset(new) after the failed seek: %v", err)
	}
	if got := d.Info(); got != wantInfo {
		t.Fatalf("Info() after Reset = %+v, want the new stream's %+v", got, wantInfo)
	}
	if got := d.OutputBitDepth(); got != newCfg.BitDepth {
		t.Fatalf("OutputBitDepth() after Reset = %d, want the new stream's native %d (conversion target leaked)", got, newCfg.BitDepth)
	}
	if got := d.Tags(); got != nil {
		t.Fatalf("Tags() after Reset = %v, want nil (old tags leaked)", got)
	}
	if got := d.Vendor(); got != "" {
		t.Fatalf("Vendor() after Reset = %q, want empty (old vendor leaked)", got)
	}
	if d.seekPoints != nil {
		t.Fatalf("seekPoints after Reset = %d points, want nil (old seek table leaked)", len(d.seekPoints))
	}
	if d.seeked {
		t.Fatal("seeked after Reset, want false (a seek on the old stream leaked)")
	}

	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("decode(new) after Reset: %v", err)
	}
	if !bytes.Equal(got, gotWant) {
		t.Fatalf("decoded new stream differs from a fresh decode: %d vs %d bytes", len(got), len(gotWant))
	}

	// The old decoder ran with SkipMD5Verification; Reset without the option must verify
	// again. A corrupted-MD5 new stream proves it: the decode must fail at EOF.
	badNew := corruptMD5(newStream)
	if err := d.Reset(bytes.NewReader(badNew)); err != nil {
		t.Fatalf("Reset(bad-new): %v", err)
	}
	if _, err := io.Copy(io.Discard, d); !errors.Is(err, flac.ErrMD5Mismatch) {
		t.Fatalf("decode of corrupted-MD5 stream after Reset: err = %v, want ErrMD5Mismatch (skip policy leaked)", err)
	}

	// And a successful seek on the recovered decoder must not resurrect the policy
	// either: seeking skips MD5 by design, but the sample count check also must not
	// report truncation for a short seek-then-read.
	if err := d.Reset(bytes.NewReader(newStream)); err != nil {
		t.Fatalf("second Reset(new): %v", err)
	}
	if _, err := d.SeekToSample(4096); err != nil {
		t.Fatalf("seek after Reset: %v", err)
	}
	if _, err := io.Copy(io.Discard, d); err != nil {
		t.Fatalf("post-seek read after Reset: %v", err)
	}
}

// cutFrameShape describes one shape for TestSeekAcceptanceCutFrameIsSticky.
type cutFrameShape struct {
	name          string
	channels, bps int
	knownTotal    bool // seekable sink records the total; bytes.Buffer leaves it 0
}

// cutFrameTargetIsStickySeek asserts that seeking a target inside the cut final frame
// fails with the wrapped truncation, that the failure is sticky on Read and WriteTo, and
// that Reset onto the intact stream recovers a full, byte-correct decode.
func cutFrameTargetIsStickySeek(t *testing.T, cut, fullStream, intact []byte, target int64) {
	t.Helper()
	dec, err := NewDecoder(bytes.NewReader(cut), SkipMD5Verification())
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	landed, seekErr := dec.SeekToSample(target)
	if !errors.Is(seekErr, flac.ErrTruncatedStream) || !errors.Is(seekErr, io.ErrUnexpectedEOF) {
		t.Fatalf("SeekToSample(%d) = (%d, %v), want a wrapped ErrTruncatedStream + io.ErrUnexpectedEOF", target, landed, seekErr)
	}
	if n, err := dec.Read(make([]byte, 16)); n != 0 || !errors.Is(err, flac.ErrTruncatedStream) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Read after cut-frame seek = (%d, %v), want (0, wrapped ErrTruncatedStream + io.ErrUnexpectedEOF)", n, err)
	}
	if n, err := dec.WriteTo(io.Discard); n != 0 || !errors.Is(err, flac.ErrTruncatedStream) {
		t.Fatalf("WriteTo after cut-frame seek = (%d, %v), want (0, wrapped ErrTruncatedStream)", n, err)
	}
	if err := dec.Reset(bytes.NewReader(fullStream)); err != nil {
		t.Fatalf("Reset after cut-frame seek: %v", err)
	}
	got, err := io.ReadAll(dec)
	if err != nil {
		t.Fatalf("decode after Reset: %v", err)
	}
	if !bytes.Equal(got, intact) {
		t.Fatalf("decode after Reset differs from sequential decode: %d vs %d bytes", len(got), len(intact))
	}
}

// TestSeekAcceptanceCutFrameIsSticky covers a seek whose target lies in the final frame
// the source cuts short: the seek must report an error wrapping both
// flac.ErrTruncatedStream and io.ErrUnexpectedEOF, and Read/WriteTo must keep returning
// it. Targets in the intact frames before the cut still land and decode correctly, and
// Reset afterwards recovers the decoder completely.
func TestSeekAcceptanceCutFrameIsSticky(t *testing.T) {
	const block = 4096
	for _, c := range []cutFrameShape{
		{"stereo16/known", 2, 16, true},
		{"stereo16/unknown", 2, 16, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			const samples = 6 * block
			fullStream := encodeNoise(t, c.channels, c.bps, samples, c.knownTotal)
			intact := sequentialDecode(t, fullStream) // full stream decodes cleanly
			frameBytes := int64(c.channels * ((c.bps + 7) / 8))
			lastStart := len(truncateAtFrameBoundary(t, fullStream, samples/block-1))
			cut := fullStream[:lastStart+(len(fullStream)-lastStart)/2]

			wantIntact, err := io.ReadAll(mustDecoder(t, bytes.NewReader(cut)))
			if !errors.Is(err, flac.ErrTruncatedStream) {
				t.Fatalf("sequential decode of the cut stream: err = %v, want ErrTruncatedStream", err)
			}
			lastFirst := int64(samples - block) // first sample of the cut frame
			if want := intact[:lastFirst*frameBytes]; !bytes.Equal(wantIntact, want) {
				t.Fatalf("sequential prefix before the cut: %d bytes, want %d", len(wantIntact), len(want))
			}

			for _, target := range []int64{lastFirst, int64(samples - 1)} {
				cutFrameTargetIsStickySeek(t, cut, fullStream, intact, target)
			}

			// A target in the frame before the cut lands exactly and yields the intact
			// audio up to the cut, then reports the truncation from Read.
			dec, err := NewDecoder(bytes.NewReader(cut), SkipMD5Verification())
			if err != nil {
				t.Fatalf("NewDecoder: %v", err)
			}
			target := lastFirst - 1
			if landed, err := dec.SeekToSample(target); err != nil || landed != target {
				t.Fatalf("SeekToSample(%d) = (%d, %v)", target, landed, err)
			}
			got, err := io.ReadAll(dec)
			if !errors.Is(err, flac.ErrTruncatedStream) || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("read from the intact frame: err = %v, want wrapped ErrTruncatedStream", err)
			}
			if want := intact[target*frameBytes : lastFirst*frameBytes]; !bytes.Equal(got, want) {
				t.Fatalf("intact tail from sample %d: %d bytes, want %d", target, len(got), len(want))
			}
		})
	}
}

// TestSeekAcceptanceReadZeroLengthAfterFailure documents the io.Reader carve-out: a
// zero-length read returns (0, nil) per the io.Reader contract even on a hard-failed
// decoder; the sticky error is observed by the next non-empty read.
func TestSeekAcceptanceReadZeroLengthAfterFailure(t *testing.T) {
	data, _ := encodeRamp(t, 2, 16, 8*4096)
	src := newFailingSource(data)
	dec, err := NewDecoder(src)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	src.arm(0)
	if _, err := dec.SeekToSample(4 * 4096); err == nil {
		t.Fatal("armed seek unexpectedly succeeded")
	}
	src.disarm()
	if n, err := dec.Read(nil); n != 0 || err != nil {
		t.Fatalf("zero-length Read after failed seek = (%d, %v), want (0, nil) per io.Reader", n, err)
	}
	if n, err := dec.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatalf("non-empty Read after failed seek = (%d, %v), want (0, sticky error)", n, err)
	}
}

type sweepShape struct {
	name          string
	data          []byte
	channels, bps int
}

// sweepAllow runs one point of the failure sweep: it arms the source to fail its
// (allow+1)-th Read, seeks, and asserts the contract for whichever way the seek went. It
// reports whether the seek failed (so the caller can require the sweep to reach a failure).
func sweepAllow(t *testing.T, c sweepShape, allow int, target, recovered int64) (failed bool) {
	t.Helper()
	full := sequentialDecode(t, c.data)
	src := newFailingSource(c.data)
	dec, err := NewDecoder(src)
	if err != nil {
		t.Fatalf("allow=%d: NewDecoder: %v", allow, err)
	}
	if _, err := io.ReadFull(dec, make([]byte, 256)); err != nil {
		t.Fatalf("allow=%d: initial read: %v", allow, err)
	}
	src.arm(allow)
	landed, seekErr := dec.SeekToSample(target)
	src.disarm()
	if seekErr == nil {
		// The seek completed before the failure point: it must have landed correctly and
		// the tail must match.
		if landed != target {
			t.Fatalf("allow=%d: successful seek landed at %d, want %d", allow, landed, target)
		}
		got, rerr := io.ReadAll(dec)
		if rerr != nil {
			t.Fatalf("allow=%d: read after successful seek: %v", allow, rerr)
		}
		if want := tailFrom(full, target, c.channels, c.bps); !bytes.Equal(got, want) {
			t.Fatalf("allow=%d: successful seek tail mismatch: %d vs %d bytes", allow, len(got), len(want))
		}
		return false
	}
	if n, rerr := dec.Read(make([]byte, 256)); n != 0 || !errors.Is(rerr, seekErr) {
		t.Fatalf("allow=%d: Read after failed seek = (%d, %v), want (0, %v)", allow, n, rerr, seekErr)
	}
	landed, rerr := dec.SeekToSample(recovered)
	if rerr != nil || landed != recovered {
		t.Fatalf("allow=%d: recovery SeekToSample(%d) = (%d, %v)", allow, recovered, landed, rerr)
	}
	got, rerr := io.ReadAll(dec)
	if rerr != nil {
		t.Fatalf("allow=%d: read after recovery: %v", allow, rerr)
	}
	if want := tailFrom(full, recovered, c.channels, c.bps); !bytes.Equal(got, want) {
		t.Fatalf("allow=%d: recovered tail mismatch: %d vs %d bytes", allow, len(got), len(want))
	}
	return true
}

// TestSeekAcceptanceFailureSweepRecovers sweeps the point at which the source starts
// failing across every internal stage of a seek (the nominal-block discovery probe, the
// binary-search and linear-scan probes, and the landing decode). At every point the
// contract is the same: either the seek succeeds, or it fails with a sticky error and no
// audio, and after the source is repaired the SAME decoder must recover through a re-seek
// and then decode the exact sequential tail. A stage that leaves state behind (a stale
// pending window, a half-built reader, a position the next seek trusts) fails here.
func TestSeekAcceptanceFailureSweepRecovers(t *testing.T) {
	const ch, bps = 2, 16
	cases := []sweepShape{
		// Seekable sink: known total, known max block, MD5 present.
		{"known shape", func() []byte { d, _ := encodeRamp(t, ch, bps, 8*4096+321); return d }(), ch, bps},
		// Unknown max block size: exercises ensureNominalBlock before the probes.
		{"unknown max block", encodeRampUnknownMaxBlock(t, ch, bps, 6*4096+13), ch, bps},
		// Large shape so the binary-search phase runs (above the 64 KiB linear window).
		{"large binary search", func() []byte { d, _ := encodeRamp(t, 8, 24, 12*4096); return d }(), 8, 24},
	}
	const target = 5 * 4096
	const recovered = 2 * 4096
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sawFailure := false
			for allow := range 24 {
				if sweepAllow(t, c, allow, target, recovered) {
					sawFailure = true
				}
			}
			if !sawFailure {
				t.Fatalf("the sweep never armed a seek failure; widen the allow range")
			}
		})
	}
}

// TestSeekAcceptancePoolHandOffUnderRace models the documented pooling rule with two
// sequential owners (the same decoder is never read or seeked concurrently): goroutine A
// fails a seek and abandons the decoder; goroutine B then takes it over with Reset. Run
// under -race, this pins that the failed state carries nothing a plain Reset cannot clear.
func TestSeekAcceptancePoolHandOffUnderRace(t *testing.T) {
	const ch, bps = 2, 16
	streamA, _ := encodeRamp(t, ch, bps, 6*4096)
	streamB := makeStream(t, resetShapes["mono24"], 9000)
	wantB := sequentialDecode(t, streamB)

	for range 20 {
		src := newFailingSource(streamA)
		d, err := NewDecoder(src, WithConvertTo(bps))
		if err != nil {
			t.Fatalf("NewDecoder: %v", err)
		}
		if _, err := io.ReadFull(d, make([]byte, 128)); err != nil {
			t.Fatalf("A read: %v", err)
		}
		src.arm(0)
		if _, err := d.SeekToSample(3 * 4096); err == nil {
			t.Fatal("A armed seek unexpectedly succeeded")
		}
		src.disarm()
		if n, err := d.Read(make([]byte, 64)); n != 0 || err == nil {
			t.Fatalf("A Read after failed seek = (%d, %v), want a sticky error", n, err)
		}

		// B takes over.
		if err := d.Reset(bytes.NewReader(streamB)); err != nil {
			t.Fatalf("B Reset: %v", err)
		}
		if d.OutputBitDepth() != 24 {
			t.Fatalf("B OutputBitDepth = %d, want 24 (A's conversion target leaked)", d.OutputBitDepth())
		}
		if got := d.Tags(); got != nil {
			t.Fatalf("B Tags = %v, want nil", got)
		}
		if got, err := io.ReadAll(d); err != nil {
			t.Fatalf("B read: %v", err)
		} else if !bytes.Equal(got, wantB) {
			t.Fatalf("B decode mismatch: %d vs %d bytes", len(got), len(wantB))
		}
	}
}

// shrinkAfterReads is an io.ReadSeeker over a fixed buffer that starts serving the whole
// buffer, then, after `after` Read calls, serves only its first `limit` bytes. It models a
// file replaced or truncated behind the decoder between a seek's probe (which validated the
// frame) and the landing decode re-reading it, so the landing decode itself hits a mid-frame
// cut that the probe never saw.
type shrinkAfterReads struct {
	r     *bytes.Reader
	reads int
	after int
	limit int
}

func (s *shrinkAfterReads) Read(p []byte) (int, error) {
	s.reads++
	if s.reads > s.after {
		pos, _ := s.r.Seek(0, io.SeekCurrent)
		if pos >= int64(s.limit) {
			return 0, io.EOF
		}
		if avail := int64(s.limit) - pos; int64(len(p)) > avail {
			p = p[:avail]
		}
	}
	return s.r.Read(p)
}

func (s *shrinkAfterReads) Seek(off int64, whence int) (int64, error) { return s.r.Seek(off, whence) }

// TestSeekAcceptanceLandingDecodeCutIsWrapped covers the one cut-frame path the probe-based
// seek cannot otherwise reach: the source shrinks after the probe validated the target frame
// but before land re-reads it. The landing decode's own io.ErrUnexpectedEOF must be reported
// as a wrapped flac.ErrTruncatedStream (AGENTS.md rule 6), sticky like every other seek
// failure, and the decoder must recover through a later seek or Reset.
func TestSeekAcceptanceLandingDecodeCutIsWrapped(t *testing.T) {
	const ch, bps = 2, 16
	data, _ := encodeRamp(t, ch, bps, 8*4096)
	frame6Start := len(truncateAtFrameBoundary(t, data, 6))

	var sawCut bool
	for after := 1; after < 16; after++ {
		src := &shrinkAfterReads{bytes.NewReader(data), 0, after, frame6Start + 12}
		dec, err := NewDecoder(src)
		if err != nil {
			t.Fatalf("after=%d NewDecoder: %v", after, err)
		}
		landed, seekErr := dec.SeekToSample(6 * 4096) // target inside frame 6
		if seekErr == nil {
			continue
		}
		sawCut = true
		if landed != 0 {
			t.Fatalf("after=%d: failed seek landed at %d, want 0", after, landed)
		}
		if !errors.Is(seekErr, flac.ErrTruncatedStream) || !errors.Is(seekErr, io.ErrUnexpectedEOF) {
			t.Fatalf("after=%d: landing-cut seek err = %v, want a wrapped ErrTruncatedStream + io.ErrUnexpectedEOF", after, seekErr)
		}
		if n, err := dec.Read(make([]byte, 16)); n != 0 || !errors.Is(err, flac.ErrTruncatedStream) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("after=%d: Read after landing-cut seek = (%d, %v), want a sticky wrapped ErrTruncatedStream", after, n, err)
		}
		if n, err := dec.WriteTo(io.Discard); n != 0 || !errors.Is(err, flac.ErrTruncatedStream) {
			t.Fatalf("after=%d: WriteTo after landing-cut seek = (%d, %v), want a sticky wrapped ErrTruncatedStream", after, n, err)
		}
		// Reset onto the intact stream recovers completely.
		if err := dec.Reset(bytes.NewReader(data)); err != nil {
			t.Fatalf("after=%d Reset: %v", after, err)
		}
		if _, err := io.ReadAll(dec); err != nil {
			t.Fatalf("after=%d decode after Reset: %v", after, err)
		}
	}
	if !sawCut {
		t.Fatal("the shrink sweep never reached the landing decode; the test proves nothing")
	}
}

// TestSeekAcceptancePoolHandOffAcrossGoroutines models the pooling rule literally across
// goroutines: goroutine A owns the decoder, drives it into the hard-failed seek state, and
// hands it to goroutine B over a channel (which establishes the happens-before edge the
// rule requires — a decoder is never Read or Seeked by two goroutines at once). B's Reset
// must produce a decoder identical to a fresh one. Run under -race this pins that no
// per-stream or failed-seek state is shared unsafely across the hand-off.
func TestSeekAcceptancePoolHandOffAcrossGoroutines(t *testing.T) {
	const ch, bps = 2, 16
	streamA, _ := encodeRamp(t, ch, bps, 6*4096)
	streamB := makeStream(t, resetShapes["mono24"], 9000)
	wantB := sequentialDecode(t, streamB)

	handoff := make(chan *Decoder, 1)
	aErr := make(chan error, 1)

	// Goroutine A: build, partially read, fail a seek, then hand the decoder off.
	go func() {
		src := newFailingSource(streamA)
		d, err := NewDecoder(src, WithConvertTo(bps))
		if err != nil {
			aErr <- err
			return
		}
		if _, err := io.ReadFull(d, make([]byte, 128)); err != nil {
			aErr <- err
			return
		}
		src.arm(0)
		if _, err := d.SeekToSample(3 * 4096); err == nil {
			aErr <- errors.New("armed seek unexpectedly succeeded")
			return
		}
		src.disarm()
		if n, err := d.Read(make([]byte, 64)); n != 0 || err == nil {
			aErr <- errors.New("decoder served audio after a failed seek")
			return
		}
		handoff <- d // A is done with d; B owns it from here
		aErr <- nil
	}()

	d := <-handoff
	if err := <-aErr; err != nil {
		t.Fatalf("goroutine A: %v", err)
	}
	if err := d.Reset(bytes.NewReader(streamB)); err != nil {
		t.Fatalf("goroutine B Reset: %v", err)
	}
	if d.Info() != func() flac.StreamInfo { f := mustDecoder(t, bytes.NewReader(streamB)); return f.Info() }() {
		t.Fatalf("goroutine B: Info() after hand-off = %+v", d.Info())
	}
	if d.OutputBitDepth() != 24 {
		t.Fatalf("goroutine B: OutputBitDepth() = %d, want 24 (A's conversion leaked across the hand-off)", d.OutputBitDepth())
	}
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("goroutine B read: %v", err)
	}
	if !bytes.Equal(got, wantB) {
		t.Fatalf("goroutine B decode differs from fresh: %d vs %d bytes", len(got), len(wantB))
	}
}
