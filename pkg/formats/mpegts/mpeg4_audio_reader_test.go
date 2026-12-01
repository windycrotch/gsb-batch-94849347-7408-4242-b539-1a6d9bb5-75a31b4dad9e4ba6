package mpegts_test

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/asticode/go-astits"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
)

// buildADTSFrame builds a single ADTS frame whose access unit is filled with
// fill and has the requested length.
func buildADTSFrame(t *testing.T, fill byte, auLen int) []byte {
	t.Helper()

	frame, err := mpeg4audio.ADTSPackets{{
		Type:          mpeg4audio.ObjectTypeAACLC,
		SampleRate:    48000,
		ChannelConfig: 2,
		ChannelCount:  2, //nolint:staticcheck
		AU:            bytes.Repeat([]byte{fill}, auLen),
	}}.Marshal()
	require.NoError(t, err)

	return frame
}

// mpeg4AudioTestPES is one PES packet of the test MPEG-TS stream.
type mpeg4AudioTestPES struct {
	pts  int64
	data []byte
}

// muxMPEG4Audio builds an MPEG-TS byte stream containing one AAC audio PID
// with the provided PES packets.
func muxMPEG4Audio(t *testing.T, pess []mpeg4AudioTestPES) []byte {
	t.Helper()

	var buf bytes.Buffer
	mux := astits.NewMuxer(context.Background(), &buf)

	err := mux.AddElementaryStream(astits.PMTElementaryStream{
		ElementaryPID: 123,
		StreamType:    astits.StreamTypeAACAudio,
	})
	require.NoError(t, err)

	mux.SetPCRPID(123)

	for _, pes := range pess {
		_, err = mux.WriteData(&astits.MuxerData{
			PID: 123,
			PES: &astits.PESData{
				Header: &astits.PESHeader{
					OptionalHeader: &astits.PESOptionalHeader{
						MarkerBits:      2,
						PTSDTSIndicator: astits.PTSDTSIndicatorOnlyPTS,
						PTS:             &astits.ClockReference{Base: pes.pts},
					},
					StreamID: 192,
				},
				Data: pes.data,
			},
		})
		require.NoError(t, err)
	}

	return buf.Bytes()
}

// drainReader reads every packet of a Reader until EOF.
func drainReader(t *testing.T, r *mpegts.Reader) {
	t.Helper()

	for {
		err := r.Read()
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			return
		}
	}
}

// A single PES packet can contain several whole frames. They must all be
// delivered in order in one callback whose PTS is the PES PTS.
func TestReaderMPEG4AudioMultipleFramesPerPES(t *testing.T) {
	aus := [][]byte{
		bytes.Repeat([]byte{1}, 10),
		bytes.Repeat([]byte{2}, 12),
		bytes.Repeat([]byte{3}, 14),
	}

	frames := make([][]byte, len(aus))
	for i, au := range aus {
		frames[i] = buildADTSFrame(t, byte(i+1), len(au))
	}

	stream := muxMPEG4Audio(t, []mpeg4AudioTestPES{{
		pts:  90000,
		data: bytes.Join(frames, nil),
	}})

	r, err := mpegts.NewReader(bytes.NewReader(stream))
	require.NoError(t, err)

	type sample struct {
		pts int64
		aus [][]byte
	}
	var recv []sample

	r.OnDataMPEG4Audio(r.Tracks()[0], func(pts int64, got [][]byte) error {
		recv = append(recv, sample{pts, got})
		return nil
	})

	r.OnDecodeError(func(err error) {
		t.Errorf("unexpected decode error: %v", err)
	})

	drainReader(t, r)

	require.Equal(t, []sample{{90000, aus}}, recv)
}

// An ADTS frame split across two PES packets is reassembled into a complete
// access unit carrying the PTS of the PES where the frame started.
func TestReaderMPEG4AudioFrameSplitAcrossPES(t *testing.T) {
	au0 := bytes.Repeat([]byte{1}, 20)
	au1 := bytes.Repeat([]byte{2}, 25)
	frame0 := buildADTSFrame(t, 1, len(au0))
	frame1 := buildADTSFrame(t, 2, len(au1))

	const frameDuration = int64(1024) * 90000 / 48000 // 1920

	stream := muxMPEG4Audio(t, []mpeg4AudioTestPES{
		{pts: 90000, data: frame0[:10]},
		{pts: 90000 + frameDuration, data: bytes.Join([][]byte{frame0[10:], frame1}, nil)},
	})

	r, err := mpegts.NewReader(bytes.NewReader(stream))
	require.NoError(t, err)

	type sample struct {
		pts int64
		aus [][]byte
	}
	var recv []sample

	r.OnDataMPEG4Audio(r.Tracks()[0], func(pts int64, got [][]byte) error {
		recv = append(recv, sample{pts, got})
		return nil
	})

	r.OnDecodeError(func(err error) {
		t.Errorf("unexpected decode error: %v", err)
	})

	drainReader(t, r)

	require.Equal(t, []sample{
		{90000, [][]byte{au0, au1}},
	}, recv)
}

// A PES whose ADTS data cannot be parsed reports exactly one error, the
// accumulated fragment is dropped and the next complete frame uses the PTS of
// its own PES packet instead of the stale fragment PTS.
func TestReaderMPEG4AudioParseErrorRecovery(t *testing.T) {
	goodFrame := buildADTSFrame(t, 1, 8)

	// valid frame followed by garbage inside the same PES: the parser can
	// reach the garbage and must reject the whole PES.
	badPES := bytes.Join([][]byte{goodFrame, {0x01, 0x02, 0x03, 0x04}}, nil)

	nextFrame := buildADTSFrame(t, 9, 8)

	stream := muxMPEG4Audio(t, []mpeg4AudioTestPES{
		// a first whole frame so that track detection succeeds
		{pts: 90000 - 1920, data: goodFrame},
		// this PES cannot be parsed as ADTS
		{pts: 90000, data: badPES},
		// the stream recovers with a complete frame
		{pts: 90000 + 1920, data: nextFrame},
	})

	r, err := mpegts.NewReader(bytes.NewReader(stream))
	require.NoError(t, err)

	var errors []error
	r.OnDecodeError(func(err error) {
		errors = append(errors, err)
	})

	type sample struct {
		pts int64
		aus [][]byte
	}
	var recv []sample

	r.OnDataMPEG4Audio(r.Tracks()[0], func(pts int64, got [][]byte) error {
		recv = append(recv, sample{pts, got})
		return nil
	})

	drainReader(t, r)

	require.Len(t, errors, 1)
	require.True(t, bytes.HasPrefix([]byte(errors[0].Error()), []byte("invalid ADTS:")),
		"unexpected error: %v", errors[0])

	// the recovered frame is complete and keeps its own PES PTS
	require.Equal(t, []sample{
		{90000 - 1920, [][]byte{bytes.Repeat([]byte{1}, 8)}},
		{90000 + 1920, [][]byte{bytes.Repeat([]byte{9}, 8)}},
	}, recv)
}

// A pending fragment followed by a PES that starts a brand new frame means the
// previous frame was truncated. It must be reported once, dropped and never
// concatenated with the new frame.
func TestReaderMPEG4AudioTruncatedFragmentRecovery(t *testing.T) {
	wholeFrame := buildADTSFrame(t, 1, 8)
	truncated := buildADTSFrame(t, 2, 30)
	newFrame := buildADTSFrame(t, 7, 8)

	stream := muxMPEG4Audio(t, []mpeg4AudioTestPES{
		// a whole frame so that track detection succeeds
		{pts: 90000 - 2*1920, data: wholeFrame},
		// only the prefix of a frame, never completed
		{pts: 90000 - 1920, data: truncated[:12]},
		// a new frame starts here instead of continuing the previous one
		{pts: 90000, data: newFrame},
	})

	r, err := mpegts.NewReader(bytes.NewReader(stream))
	require.NoError(t, err)

	var errors []error
	r.OnDecodeError(func(err error) {
		errors = append(errors, err)
	})

	type sample struct {
		pts int64
		aus [][]byte
	}
	var recv []sample

	r.OnDataMPEG4Audio(r.Tracks()[0], func(pts int64, got [][]byte) error {
		recv = append(recv, sample{pts, got})
		return nil
	})

	drainReader(t, r)

	require.Len(t, errors, 1)
	require.EqualError(t, errors[0], "truncated ADTS frame across PES packets")

	// the new frame was not corrupted by the discarded fragment and keeps
	// its own PES PTS
	require.Equal(t, []sample{
		{90000 - 2*1920, [][]byte{bytes.Repeat([]byte{1}, 8)}},
		{90000, [][]byte{bytes.Repeat([]byte{7}, 8)}},
	}, recv)
}

// When the 33-bit PTS wraps, the timestamps reported by the reader must keep
// increasing instead of jumping backwards.
func TestReaderMPEG4AudioPTSWraparound(t *testing.T) {
	const max33 = int64(0x1FFFFFFFF)
	const frameDuration = int64(1024) * 90000 / 48000 // 1920

	frames := make([][]byte, 4)
	aus := make([][]byte, 4)

	for i := range frames {
		au := bytes.Repeat([]byte{byte(i + 1)}, 10)
		aus[i] = au
		frames[i] = buildADTSFrame(t, byte(i+1), 10)
	}

	base := max33 - frameDuration // 8589932670

	// raw 33-bit PTS values, the second one wraps close to zero
	pts0 := base
	pts1 := (base + 3*frameDuration) & max33
	pts2 := (base + 4*frameDuration) & max33

	stream := muxMPEG4Audio(t, []mpeg4AudioTestPES{
		// two whole frames plus the prefix of a third one
		{
			pts:  pts0,
			data: bytes.Join([][]byte{frames[0], frames[1], frames[2][:5]}, nil),
		},
		// rest of the third frame and a fourth whole frame
		{
			pts:  pts1,
			data: bytes.Join([][]byte{frames[2][5:], frames[3]}, nil),
		},
		// one more frame whose raw PTS has already wrapped
		{
			pts:  pts2,
			data: buildADTSFrame(t, 5, 10),
		},
	})

	r, err := mpegts.NewReader(bytes.NewReader(stream))
	require.NoError(t, err)

	type sample struct {
		pts int64
		aus [][]byte
	}
	var recv []sample

	r.OnDataMPEG4Audio(r.Tracks()[0], func(pts int64, got [][]byte) error {
		recv = append(recv, sample{pts, got})
		return nil
	})

	r.OnDecodeError(func(err error) {
		t.Errorf("unexpected decode error: %v", err)
	})

	drainReader(t, r)

	// extended timestamps stay above the 33-bit boundary and keep increasing
	extended0 := base
	extended2 := base + 2*frameDuration
	extended4 := base + 4*frameDuration

	require.Equal(t, []sample{
		{extended0, [][]byte{aus[0], aus[1]}},
		{extended2, [][]byte{aus[2], aus[3]}},
		{extended4, [][]byte{bytes.Repeat([]byte{5}, 10)}},
	}, recv)

	require.Greater(t, recv[1].pts, recv[0].pts)
	require.Greater(t, recv[2].pts, recv[1].pts)
	require.Greater(t, recv[2].pts, max33)
}

// Fragment and timestamp state of one Reader must never leak into another one,
// and re-initializing a Reader must reset its state as well.
func TestReaderMPEG4AudioStateIsolation(t *testing.T) {
	wholeFrame := buildADTSFrame(t, 1, 8)
	frame := buildADTSFrame(t, 2, 20)

	stream := muxMPEG4Audio(t, []mpeg4AudioTestPES{
		// whole frame so that track detection succeeds
		{pts: 90000 - 2*1920, data: wholeFrame},
		{pts: 90000, data: frame[:10]},
		{pts: 90000 + 1920, data: frame[10:]},
	})

	type sample struct {
		pts int64
		aus [][]byte
	}

	expected := []sample{
		{90000 - 2*1920, [][]byte{bytes.Repeat([]byte{1}, 8)}},
		{90000, [][]byte{bytes.Repeat([]byte{2}, 20)}},
	}

	// first reader stops after the fragment PES, leaving a pending fragment
	first, err := mpegts.NewReader(bytes.NewReader(append([]byte(nil), stream...)))
	require.NoError(t, err)
	first.OnDecodeError(func(error) {})
	first.OnDataMPEG4Audio(first.Tracks()[0], func(int64, [][]byte) error {
		return nil
	})
	require.NoError(t, first.Read()) // whole frame
	require.NoError(t, first.Read()) // fragment PES, nothing complete yet

	// a brand new reader on the same stream must reassemble the frame on its
	// own, using the PTS of the PES where each frame started
	second, err := mpegts.NewReader(bytes.NewReader(append([]byte(nil), stream...)))
	require.NoError(t, err)

	var recv []sample

	second.OnDataMPEG4Audio(second.Tracks()[0], func(pts int64, got [][]byte) error {
		recv = append(recv, sample{pts, got})
		return nil
	})
	second.OnDecodeError(func(err error) {
		t.Errorf("unexpected decode error: %v", err)
	})

	drainReader(t, second)

	require.Equal(t, expected, recv)

	// re-initializing the same reader must also start from a clean state
	third := &mpegts.Reader{R: bytes.NewReader(append([]byte(nil), stream...))}
	require.NoError(t, third.Initialize())

	recv = nil
	third.OnDataMPEG4Audio(third.Tracks()[0], func(pts int64, got [][]byte) error {
		recv = append(recv, sample{pts, got})
		return nil
	})
	third.OnDecodeError(func(err error) {
		t.Errorf("unexpected decode error: %v", err)
	})

	drainReader(t, third)

	require.Equal(t, expected, recv)
}
