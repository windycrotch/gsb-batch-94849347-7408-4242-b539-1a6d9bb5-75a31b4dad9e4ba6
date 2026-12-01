package mpegts

import (
	"fmt"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
)

// mpeg4AudioPESReader reassembles MPEG-4 Audio (ADTS) access units that are
// split across adjacent PES packets.
//
// A PES packet only carries the PTS of the first frame that starts in it
// (ISO 13818-1, 2.4.3.7). A frame that started in an earlier PES packet must
// keep that packet's PTS, while the frames that start in the current one get
// PTS values advanced from it using the sample rate and the number of samples
// per access unit.
//
// All the state is kept inside the struct, so nothing leaks between Readers
// or between repeated calls to Reader.Initialize.
type mpeg4AudioPESReader struct {
	onDecodeError ReaderOnDecodeErrorFunc
	onData        ReaderOnDataMPEG4AudioFunc

	// timeDecoder extends 33-bit PTS values into a monotonic 64-bit
	// timeline, so a 33-bit wraparound never produces a backward jump.
	timeDecoder TimeDecoder

	// partial is the prefix, ending at a frame boundary, of a frame that
	// started in an earlier PES packet and is not complete yet.
	partial []byte

	// partialPTS is the PTS, on the extended timeline, of the frame in
	// partial. It is meaningful only when partial is not empty.
	partialPTS int64
}

// handle processes the payload of one PES packet.
func (r *mpeg4AudioPESReader) handle(pts int64, dts int64, data []byte) error {
	if pts != dts {
		r.onDecodeError(fmt.Errorf("PTS is not equal to DTS"))
		return nil
	}

	// work on an extended, monotonically increasing timeline
	pts = r.timeDecoder.Decode(pts)

	resumed := len(r.partial) != 0

	if resumed {
		// A new PES packet must continue the frame that started in the
		// previous one. If it starts with a valid ADTS header instead, the
		// previous frame was truncated: the accumulated fragment is
		// unrecoverable, report it once and drop it instead of producing a
		// corrupted, concatenated access unit.
		if adtsHeaderLooksValid(data) {
			r.onDecodeError(fmt.Errorf("truncated ADTS frame across PES packets"))
			r.reset()
			resumed = false
		} else {
			joined := make([]byte, len(r.partial)+len(data))
			n := copy(joined, r.partial)
			copy(joined[n:], data)
			data = joined
		}
	}

	n := adtsWholeFramesLen(data)
	if n == 0 {
		// the whole payload is the prefix of a frame that ends in one of
		// the next PES packets
		r.partial = append([]byte(nil), data...)
		if !resumed {
			r.partialPTS = pts
		}
		return nil
	}

	var pkts mpeg4audio.ADTSPackets

	err := pkts.Unmarshal(data[:n])
	if err != nil {
		// discard both the whole frames that could not be parsed and any
		// fragment accumulated from previous PES packets, so that the next
		// packet starts from a clean state
		r.reset()
		r.onDecodeError(fmt.Errorf("invalid ADTS: %w", err))
		return nil
	}

	aus := make([][]byte, len(pkts))
	for i, pkt := range pkts {
		aus[i] = pkt.AU
	}

	// the first frame either kept the PTS of the PES packet where it
	// started, or uses the PTS of the current one
	groupPTS := pts
	if resumed {
		groupPTS = r.partialPTS
	}

	// The leftover fragment, if any, is the frame right after the last
	// whole frame delivered here in the contiguous sequence that starts at
	// groupPTS, so its PTS is advanced by one duration per whole frame.
	frameDuration := mpeg4audio.SamplesPerAccessUnit * 90000 / int64(pkts[0].SampleRate)
	r.partialPTS = groupPTS + int64(len(pkts))*frameDuration
	r.partial = append([]byte(nil), data[n:]...)

	return r.onData(groupPTS, aus)
}

// reset drops every accumulated fragment and its PTS.
func (r *mpeg4AudioPESReader) reset() {
	r.partial = nil
	r.partialPTS = 0
}

// adtsHeaderLooksValid reports whether buf starts with a plausible ADTS
// header. It is only used to detect that a PES packet starts a new frame
// while the previous one is still pending.
func adtsHeaderLooksValid(buf []byte) bool {
	if len(buf) < 7 {
		return false
	}

	if buf[0] != 0xFF || buf[1]>>4 != 0x0F {
		return false
	}

	sampleRateIndex := (buf[2] >> 2) & 0x0F
	if sampleRateIndex > 12 {
		return false
	}

	channelConfig := ((buf[2] & 0x01) << 2) | ((buf[3] >> 6) & 0x03)
	if channelConfig >= 8 {
		return false
	}

	frameLen := int(((uint16(buf[3]) & 0x03) << 11) |
		(uint16(buf[4]) << 3) |
		((uint16(buf[5]) >> 5) & 0x07))

	return frameLen >= 7
}
