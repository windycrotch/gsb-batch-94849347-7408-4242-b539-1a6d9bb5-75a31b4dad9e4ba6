// SPDX-License-Identifier: LGPL-2.1-or-later

// Pooled-reset and error-recovery regression tests for the streaming Decoder.
// They pin the contract that one Decoder stays clean across successive Reset
// calls and gives stable, recoverable error semantics on damaged input:
//
//   - a successful Reset leaves no latched error, pending PCM or done flag from
//     the previous stream;
//   - a failed Reset (nil reader, garbage-only input, bad raw ASC) latches, and
//     Read/WriteTo keep returning it until the next successful Reset;
//   - a clean frame-boundary EOF ends normally, a mid-header/mid-body cut is
//     ErrCorruptStream, and an underlying transport error is surfaced unchanged;
//   - a 0xFFF inside leading garbage is only locked when its header chains to a
//     real frame boundary, while a trusted boundary header is never re-checked;
//   - a WriteTo downstream failure reports the byte count and the error without
//     dropping decoded PCM, so the same decoder can continue writing.
package pcm

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/tphakala/go-aac/internal/dec"
)

// decodeWith fully drains d through WriteTo and returns the PCM written.
func decodeWith(t *testing.T, d *Decoder) []byte {
	t.Helper()
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	return out.Bytes()
}

// freshDecode decodes data through a brand-new Decoder: the per-stream baseline
// a pooled decoder must reproduce.
func freshDecode(t *testing.T, data []byte) []byte {
	t.Helper()
	d, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	return decodeWith(t, d)
}

// failWriter accepts up to failAt bytes, then returns errDownstream on every
// subsequent Write (including zero-room retries).
type failWriter struct {
	buf    bytes.Buffer
	failAt int
}

func (w *failWriter) Write(p []byte) (int, error) {
	room := w.failAt - w.buf.Len()
	if room <= 0 {
		return 0, errDownstream
	}
	if len(p) <= room {
		return w.buf.Write(p)
	}
	n, _ := w.buf.Write(p[:room])
	return n, errDownstream
}

var errDownstream = errors.New("downstream sink broken")

// buildFakeADTS assembles a syntactically valid 7-byte ADTS header (syncword,
// AAC-LC, the given sample-rate index and channel count) claiming frameLen
// bytes. It parses in isolation but has no real frame behind it, so it stands
// in for a 0xFFF pattern encountered while scanning garbage.
func buildFakeADTS(frameLen, srIdx, ch int) []byte {
	return []byte{
		0xff, 0xf1,
		byte(1<<6 | srIdx<<2 | ch>>2),
		byte(ch<<6 | frameLen>>11),
		byte(frameLen >> 3),
		byte(frameLen<<5 | 0x1f),
		0xfc,
	}
}

// TestResetNilReaderLatches is the regression for the pooled-decoder hole where
// Reset(nil) returned before latching: Read/WriteTo then kept serving the
// previous stream's configuration. The failure must now be sticky, and clear
// the previous stream's pending PCM, done flag and metadata at the same time.
func TestResetNilReaderLatches(t *testing.T) {
	mono := loadStream(t, streamMono)
	d, err := NewDecoder(bytes.NewReader(mono))
	if err != nil {
		t.Fatal(err)
	}
	// Prime pending PCM so the Reset can be proven to discard it.
	if n, perr := d.Read(make([]byte, 16)); perr != nil || n == 0 {
		t.Fatalf("prime Read: n=%d err=%v", n, perr)
	}
	if rerr := d.Reset(nil); rerr == nil {
		t.Fatal("Reset(nil) returned nil")
	}
	for i := range 2 {
		if n, rerr := d.Read(make([]byte, 16)); n != 0 || rerr == nil {
			t.Fatalf("Read %d after Reset(nil): n=%d err=%v", i, n, rerr)
		}
		if n, rerr := d.WriteTo(io.Discard); n != 0 || rerr == nil {
			t.Fatalf("WriteTo %d after Reset(nil): n=%d err=%v", i, n, rerr)
		}
	}
	if info := d.Info(); info != (Info{}) {
		t.Fatalf("Info after Reset(nil) = %+v, want the zero value", info)
	}
	// A later successful Reset clears the latch and matches a fresh decoder.
	want := freshDecode(t, mono)
	if err := d.Reset(bytes.NewReader(mono)); err != nil {
		t.Fatalf("recovery Reset: %v", err)
	}
	if got := decodeWith(t, d); !bytes.Equal(got, want) {
		t.Fatalf("recovered decode %d bytes != fresh %d bytes", len(got), len(want))
	}
}

// TestResetNilReaderOnZeroValue covers the same latch for a zero-value decoder
// whose first call is the failed Reset; the following good Reset arms it fully.
func TestResetNilReaderOnZeroValue(t *testing.T) {
	mono := loadStream(t, streamMono)
	var d Decoder
	if rerr := d.Reset(nil); rerr == nil {
		t.Fatal("Reset(nil) on the zero value returned nil")
	}
	if _, rerr := d.Read(make([]byte, 8)); rerr == nil {
		t.Fatal("Read after Reset(nil) on the zero value returned nil")
	}
	want := freshDecode(t, mono)
	if err := d.Reset(bytes.NewReader(mono)); err != nil {
		t.Fatalf("arming Reset: %v", err)
	}
	if got := decodeWith(t, &d); !bytes.Equal(got, want) {
		t.Fatalf("arming decode %d bytes != fresh %d bytes", len(got), len(want))
	}
}

// TestResetFailureThenCleanStream checks every failed-Reset flavor (garbage-only
// ADTS input and a rejected raw ASC) latches ErrCorruptStream, then a good Reset
// restores byte-identical decoding against a fresh decoder.
func TestResetFailureThenCleanStream(t *testing.T) {
	mono := loadStream(t, streamMono)
	want := freshDecode(t, mono)
	d, err := NewDecoder(bytes.NewReader(mono))
	if err != nil {
		t.Fatal(err)
	}
	for i, bad := range []func() error{
		func() error { return d.Reset(bytes.NewReader(make([]byte, 64))) },
		func() error { return d.Reset(bytes.NewReader(nil), WithRawStream(nil)) },
	} {
		if rerr := bad(); !errors.Is(rerr, ErrCorruptStream) {
			t.Fatalf("case %d: want ErrCorruptStream, got %v", i, rerr)
		}
		if _, rerr := d.Read(make([]byte, 8)); !errors.Is(rerr, ErrCorruptStream) {
			t.Fatalf("case %d Read latch: %v", i, rerr)
		}
		if _, rerr := d.WriteTo(io.Discard); !errors.Is(rerr, ErrCorruptStream) {
			t.Fatalf("case %d WriteTo latch: %v", i, rerr)
		}
		if err := d.Reset(bytes.NewReader(mono)); err != nil {
			t.Fatalf("case %d recovery Reset: %v", i, err)
		}
		if got := decodeWith(t, d); !bytes.Equal(got, want) {
			t.Fatalf("case %d: recovered decode differs from fresh decode", i)
		}
	}
}

// TestResetClearsPreviousStreamState drives a decoder through a good stream,
// leaves it with pending PCM, forces a corrupt latch, then Resets onto a stream
// of a different configuration: no error, PCM or done flag from either earlier
// stream may survive, and the output must equal a fresh decoder's.
func TestResetClearsPreviousStreamState(t *testing.T) {
	mono := loadStream(t, streamMono)
	stereo := loadStream(t, streamStereo)
	stereoWant := freshDecode(t, stereo)

	d, err := NewDecoder(bytes.NewReader(mono))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Read(make([]byte, 4096)); err != nil {
		t.Fatalf("priming Read: %v", err)
	}
	if rerr := d.Reset(bytes.NewReader(make([]byte, 64))); !errors.Is(rerr, ErrCorruptStream) {
		t.Fatalf("failing Reset: %v", rerr)
	}
	if err := d.Reset(bytes.NewReader(stereo)); err != nil {
		t.Fatalf("good Reset: %v", err)
	}
	if info := d.Info(); info.Channels != 2 || info.SampleRate != 48000 {
		t.Fatalf("Info not refreshed after Reset: %+v", info)
	}
	if got := decodeWith(t, d); !bytes.Equal(got, stereoWant) {
		t.Fatalf("pooled cross-config decode %d bytes != fresh %d bytes", len(got), len(stereoWant))
	}
}

// TestEOFAndTruncationClassification pins the three end-of-input outcomes:
// clean EOF exactly at a frame boundary (or with short non-sync trailing junk),
// ErrCorruptStream for a header cut mid-syncword, and ErrCorruptStream for a
// frame body cut before its declared length.
func TestEOFAndTruncationClassification(t *testing.T) {
	data := loadStream(t, streamMono)
	// Walk the frame lengths to the boundary after the last complete frame.
	pos, frameEnd, lastStart := 0, 0, 0
	for pos+dec.ADTSHeaderSize <= len(data) {
		h, err := dec.ParseADTSHeaderBytes(data[pos:])
		if err != nil || pos+h.FrameLength > len(data) {
			break
		}
		lastStart = pos
		frameEnd = pos + h.FrameLength
		pos = frameEnd
	}
	cleanFrames := data[:frameEnd]

	if got, err := decodeAll(t, cleanFrames); err != nil {
		t.Fatalf("frame-boundary EOF must be clean, got %v (%d bytes)", err, len(got))
	}
	withJunk := append(bytes.Clone(cleanFrames), 0x01, 0x02, 0x03)
	if _, err := decodeAll(t, withJunk); err != nil {
		t.Fatalf("short non-sync trailing junk must end cleanly, got %v", err)
	}

	midHeader := append(bytes.Clone(cleanFrames), 0xff, 0xf1, 0x50)
	if _, err := decodeAll(t, midHeader); !errors.Is(err, ErrCorruptStream) {
		t.Fatalf("mid-header truncation: want ErrCorruptStream, got %v", err)
	}
	midBody := data[:lastStart+dec.ADTSHeaderSize+3]
	if _, err := decodeAll(t, midBody); !errors.Is(err, ErrCorruptStream) {
		t.Fatalf("mid-body truncation: want ErrCorruptStream, got %v", err)
	}
}

// TestTransportErrorNeverRelabeled injects a non-EOF reader failure at several
// offsets (including during the initial garbage-free sync and mid-stream); the
// exact error must surface through NewDecoder, WriteTo and the latched Read,
// never rewritten as ErrCorruptStream or io.EOF.
func TestTransportErrorNeverRelabeled(t *testing.T) {
	data := loadStream(t, streamStereo)
	for _, failAt := range []int{0, 3, len(data) / 2, len(data) - 5} {
		t.Run(fmt.Sprintf("fail@%d", failAt), func(t *testing.T) {
			d, err := NewDecoder(&errReader{data: data, fail: failAt})
			if err != nil {
				if !errors.Is(err, errBoom) {
					t.Fatalf("NewDecoder relabeled the transport error: %v", err)
				}
				return
			}
			if _, err := d.WriteTo(io.Discard); !errors.Is(err, errBoom) {
				t.Fatalf("WriteTo: want the transport error, got %v", err)
			}
			if _, err := d.Read(make([]byte, 8)); !errors.Is(err, errBoom) {
				t.Fatalf("latched Read: want the transport error, got %v", err)
			}
		})
	}
}

// TestTransportErrorDuringGarbageScan: when the reader fails while the framer
// is byte-scanning leading garbage for a syncword, the real transport error is
// still surfaced unchanged rather than reported as a missing syncword.
func TestTransportErrorDuringGarbageScan(t *testing.T) {
	r := &garbageThenFailReader{garbage: make([]byte, 200)}
	_, err := NewDecoder(r)
	if !errors.Is(err, errBoom) {
		t.Fatalf("want errBoom from the garbage scan, got %v", err)
	}
}

// garbageThenFailReader serves a fixed garbage prefix, then errBoom forever.
type garbageThenFailReader struct {
	garbage []byte
	pos     int
}

func (r *garbageThenFailReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.garbage) {
		return 0, errBoom
	}
	n := copy(p, r.garbage[r.pos:])
	r.pos += n
	return n, nil
}

// TestFalseSyncwordRejectedByChain puts a header that parses in isolation but
// does not chain to a real frame boundary in front of a valid stream; the
// framer must skip it and resync, yielding byte-identical output to a clean
// decode. Without the chain check the false frame would desync everything
// after it.
func TestFalseSyncwordRejectedByChain(t *testing.T) {
	data := loadStream(t, streamMono)
	want := freshDecode(t, data)
	fake := buildFakeADTS(200, 4, 1)
	if _, err := dec.ParseADTSHeaderBytes(fake); err != nil {
		t.Fatalf("test fixture: fake header must parse in isolation: %v", err)
	}
	garbled := append([]byte{0x99, 0x88}, fake...)
	garbled = append(garbled, 0x77, 0x66, 0x55)
	garbled = append(garbled, data...)
	if got, err := decodeAll(t, garbled); err != nil {
		t.Fatalf("resync after a false syncword: %v", err)
	} else if !bytes.Equal(got, want) {
		t.Fatalf("false-sync resync output %d bytes != clean %d bytes", len(got), len(want))
	}
}

// TestChainedFalseFrameStaysRecoverable covers the bounded residual gap: a
// false header whose claimed length lands exactly on another parseable header
// passes the chain check, so its frame reaches the AAC layer, which rejects the
// garbage payload with a typed ErrCorruptStream instead of emitting wrong audio.
// The same pooled decoder then recovers fully through Reset.
func TestChainedFalseFrameStaysRecoverable(t *testing.T) {
	data := loadStream(t, streamMono)
	fake := buildFakeADTS(200, 4, 1)
	head := []byte{0x33, 0x22}
	head = append(head, fake...)
	head = append(head, make([]byte, 200-dec.ADTSHeaderSize)...)
	head = append(head, fake...) // begins exactly one FrameLength after the first
	head = append(head, 0x44, 0x55, 0x66)
	garbled := append(head, data...)

	d, err := NewDecoder(bytes.NewReader(garbled))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if _, err := d.WriteTo(io.Discard); !errors.Is(err, ErrCorruptStream) {
		t.Fatalf("want ErrCorruptStream for the garbage payload, got %v", err)
	}
	want := freshDecode(t, data)
	if err := d.Reset(bytes.NewReader(data)); err != nil {
		t.Fatalf("recovery Reset: %v", err)
	}
	if got := decodeWith(t, d); !bytes.Equal(got, want) {
		t.Fatalf("decode after Reset %d bytes != fresh %d bytes", len(got), len(want))
	}
}

// TestGarbageBeforeCRCStreamResyncs verifies the chain offset is the whole
// aac_frame_length for a CRC-protected stream (header plus two CRC bytes).
func TestGarbageBeforeCRCStreamResyncs(t *testing.T) {
	data := loadStream(t, streamCRC)
	want := freshDecode(t, data)
	garbled := append([]byte{0x01, 0x02, 0xff, 0x00, 0x03}, data...)
	if got, err := decodeAll(t, garbled); err != nil {
		t.Fatalf("CRC-stream resync: %v", err)
	} else if !bytes.Equal(got, want) {
		t.Fatalf("CRC resync output %d bytes != clean %d bytes", len(got), len(want))
	}
}

// TestWriteToDownstreamErrorKeepsPCM: when the sink fails mid-stream WriteTo
// returns the bytes already written together with the error and retains the
// unwritten PCM; continuing on the SAME decoder (via WriteTo or Read) delivers
// the rest, and the concatenation equals one clean decode with no loss.
func TestWriteToDownstreamErrorKeepsPCM(t *testing.T) {
	data := loadStream(t, streamStereo)
	want := freshDecode(t, data)

	d, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	fw := &failWriter{failAt: 100}
	n1, werr := d.WriteTo(fw)
	if !errors.Is(werr, errDownstream) {
		t.Fatalf("first WriteTo: want errDownstream, got %v", werr)
	}
	if n1 != int64(fw.buf.Len()) || n1 == 0 {
		t.Fatalf("first WriteTo reported %d bytes, sink holds %d", n1, fw.buf.Len())
	}

	// Continue through WriteTo into a healthy sink.
	var rest bytes.Buffer
	n2, werr := d.WriteTo(&rest)
	if werr != nil {
		t.Fatalf("continuation WriteTo: %v", werr)
	}
	combined := append(bytes.Clone(fw.buf.Bytes()), rest.Bytes()...)
	if int64(len(combined)) != n1+n2 || !bytes.Equal(combined, want) {
		t.Fatalf("WriteTo resume lost or duplicated PCM: %d bytes (n1+n2=%d), want %d",
			len(combined), n1+n2, len(want))
	}

	// Same guarantee when the continuation uses Read instead.
	d2, err := NewDecoder(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	fw2 := &failWriter{failAt: 16}
	m1, werr := d2.WriteTo(fw2)
	if !errors.Is(werr, errDownstream) {
		t.Fatalf("second setup WriteTo: %v", werr)
	}
	tail, rerr := io.ReadAll(d2)
	if rerr != nil {
		t.Fatalf("ReadAll after the sink failure: %v", rerr)
	}
	combined2 := make([]byte, 0, int(m1)+len(tail))
	combined2 = append(combined2, fw2.buf.Bytes()...)
	combined2 = append(combined2, tail...)
	if !bytes.Equal(combined2, want) {
		t.Fatalf("WriteTo->Read resume lost PCM: %d bytes, want %d", len(combined2), len(want))
	}
}

// TestPooledResetsAcrossSampleRatesAndChannels cycles one decoder through
// streams of different sample rates and channel counts (twice) and requires
// every output to equal the same stream decoded through a fresh decoder.
func TestPooledResetsAcrossSampleRatesAndChannels(t *testing.T) {
	names := []string{
		streamMono,    // 8 kHz mono
		streamStereo,  // 48 kHz stereo
		"tone_m16000", // 16 kHz mono
		"tone_s24000", // 24 kHz stereo
		"tone_m11025", // 11.025 kHz mono
		"tone_s32000", // 32 kHz stereo
	}
	blobs := make(map[string][]byte, len(names))
	wants := make(map[string][]byte, len(names))
	for _, name := range names {
		data := loadStream(t, name)
		blobs[name] = data
		wants[name] = freshDecode(t, data)
	}
	var d Decoder
	for round := range 2 {
		for _, name := range names {
			if err := d.Reset(bytes.NewReader(blobs[name])); err != nil {
				t.Fatalf("round %d Reset %s: %v", round, name, err)
			}
			if got := decodeWith(t, &d); !bytes.Equal(got, wants[name]) {
				t.Fatalf("round %d %s: pooled %d bytes != fresh %d bytes",
					round, name, len(got), len(wants[name]))
			}
		}
	}
}

// TestPooledRawResetMatchesFreshDecoder checks the raw (length-prefixed) path
// through the same pooling machinery: a valid raw Reset on a reused decoder
// decodes byte-identically to a freshly constructed raw decoder.
func TestPooledRawResetMatchesFreshDecoder(t *testing.T) {
	cfg := frameDecoderConfigs[0].cfg
	asc := func() []byte {
		fe, err := NewFrameEncoder(cfg)
		if err != nil {
			t.Fatalf("NewFrameEncoder: %v", err)
		}
		return fe.AudioSpecificConfig()
	}()
	aus, _ := collectAUs(t, cfg, testPCM(2048, cfg), 0)
	var raw bytes.Buffer
	for _, au := range aus {
		raw.WriteByte(byte(len(au) >> 8))
		raw.WriteByte(byte(len(au)))
		raw.Write(au)
	}

	// Start from an ADTS decoder so the Reset also exercises a mode switch.
	d, err := NewDecoder(bytes.NewReader(loadStream(t, streamMono)))
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Reset(bytes.NewReader(raw.Bytes()), WithRawStream(asc)); err != nil {
		t.Fatalf("raw Reset: %v", err)
	}
	fresh, err := NewDecoder(bytes.NewReader(raw.Bytes()), WithRawStream(asc))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := decodeWith(t, d), decodeWith(t, fresh); !bytes.Equal(got, want) {
		t.Fatalf("pooled raw decode %d bytes != fresh raw %d bytes", len(got), len(want))
	}
}
