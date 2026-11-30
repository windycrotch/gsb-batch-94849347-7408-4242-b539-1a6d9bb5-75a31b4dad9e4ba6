// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package codecs

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fuaFragment builds one FU-A RTP payload carrying the given NAL unit body
// (without the NAL unit header octet). nri is the 2-bit nal_ref_idc field and
// naluType is the type of the fragmented NAL unit (5 bits). start/end set the
// S and E bits of the FU header, see RFC 6184 section 5.8.
func fuaFragment(nri, naluType byte, start, end bool, body []byte) []byte {
	fuIndicator := fuaNALUType | (nri & naluRefIdcBitmask)
	fuHeader := naluType & naluTypeBitmask

	if start {
		fuHeader |= fuStartBitmask
	}

	if end {
		fuHeader |= fuEndBitmask
	}

	payload := make([]byte, 0, fuaHeaderSize+len(body))
	payload = append(payload, fuIndicator, fuHeader)
	payload = append(payload, body...)

	return payload
}

// fuaFragments splits naluBody into FU-A payloads of at most fragmentSize
// bytes each, producing a legal start/middle/end sequence.
func fuaFragments(t *testing.T, nri, naluType byte, naluBody []byte, fragmentSize int) [][]byte {
	t.Helper()
	require.Greater(t, fragmentSize, 0)

	fragments := make([][]byte, 0, (len(naluBody)+fragmentSize-1)/fragmentSize)
	for offset := 0; offset < len(naluBody); offset += fragmentSize {
		end := offset + fragmentSize
		if end > len(naluBody) {
			end = len(naluBody)
		}

		fragments = append(fragments, fuaFragment(
			nri,
			naluType,
			offset == 0,
			end == len(naluBody),
			naluBody[offset:end],
		))
	}

	return fragments
}

// feedFUA drives the packets through the depacketizer, collecting every
// non-empty output (Annex-B framing) and returning the first error hit.
func feedFUA(t *testing.T, packet *H264Packet, packets [][]byte) ([][]byte, error) {
	t.Helper()

	outputs := make([][]byte, 0)
	for _, payload := range packets {
		out, err := packet.Unmarshal(payload)
		if err != nil {
			return outputs, err
		}

		if len(out) > 0 {
			outputs = append(outputs, out)
		}
	}

	return outputs, nil
}

func TestH264Packet_FUA_ReassemblesMultiFragmentFrame(t *testing.T) {
	// A non-IDR slice (type 1) larger than the fragment size.
	naluBody := []byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF, 0x11, 0x22}
	fragments := fuaFragments(t, 0x60, 1, naluBody, 3)
	require.Len(t, fragments, 3)

	packet := &H264Packet{}
	outputs, err := feedFUA(t, packet, fragments)
	require.NoError(t, err)

	expected := [][]byte{
		append(append([]byte{}, annexbNALUStartCode...), append([]byte{0x61}, naluBody...)...),
	}
	assert.Equal(t, expected, outputs)
	assert.Nil(t, packet.fuaBuffer, "reassembly state must be cleared after the end fragment")
	assert.False(t, packet.fuaStarted)
}

func TestH264Packet_FUA_ReassemblesMultipleFramesByteExact(t *testing.T) {
	frameBodies := [][]byte{
		{0x01, 0x02, 0x03, 0x04, 0x05},
		{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70},
		{0xDE, 0xAD, 0xBE, 0xEF},
	}

	packet := &H264Packet{}
	outputs := make([][]byte, 0, len(frameBodies))

	// Feed every fragment of several frames back to back through the same
	// instance. Each emitted frame must equal the corresponding input NAL
	// unit byte for byte, with no bytes carried over from the previous one.
	for frameIndex, body := range frameBodies {
		frameOutputs, err := feedFUA(t, packet, fuaFragments(t, 0, 1, body, 2))
		require.NoError(t, err)
		require.Lenf(t, frameOutputs, 1, "frame %d must produce exactly one NAL unit", frameIndex)

		expectedNAL := append([]byte{0x01}, body...)
		expected := append(append([]byte{}, annexbNALUStartCode...), expectedNAL...)
		assert.Equalf(t, expected, frameOutputs[0], "frame %d differs from input", frameIndex)

		outputs = append(outputs, frameOutputs[0])
		assert.Nil(t, packet.fuaBuffer, "no bytes of frame %d may remain buffered", frameIndex)
	}

	assert.Len(t, outputs, len(frameBodies))
}

func TestH264Packet_FUA_DropsEndWithoutStart(t *testing.T) {
	body := []byte{0x01, 0x02, 0x03}

	packet := &H264Packet{}

	// An end fragment whose start fragment was lost: nothing may be emitted.
	out, err := packet.Unmarshal(fuaFragment(0, 1, false, true, body))
	require.NoError(t, err)
	assert.Empty(t, out, "end fragment without a start fragment must produce no bytes")
	assert.Nil(t, packet.fuaBuffer)
	assert.False(t, packet.fuaStarted)

	// Orphan middle fragments must be discarded as well.
	out, err = packet.Unmarshal(fuaFragment(0, 1, false, false, body))
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.False(t, packet.fuaStarted)

	// A subsequent intact frame must still reassemble correctly.
	frame := []byte{0x04, 0x05, 0x06}
	outputs, err := feedFUA(t, packet, fuaFragments(t, 0, 1, frame, 2))
	require.NoError(t, err)
	expected := [][]byte{
		append(append([]byte{}, annexbNALUStartCode...), append([]byte{0x01}, frame...)...),
	}
	assert.Equal(t, expected, outputs)
}

func TestH264Packet_FUA_NewStartDiscardsIncompleteFrame(t *testing.T) {
	// Frame A: start + one middle fragment, its end fragment is then lost.
	frameA := fuaFragments(t, 0, 1, []byte{0x0A, 0x0B, 0x0C, 0x0D, 0x0E}, 2)
	require.Len(t, frameA, 3)

	// Frame B: an intact frame that starts while frame A is half-assembled.
	frameB := fuaFragments(t, 0, 1, []byte{0x1A, 0x1B, 0x1C, 0x1D}, 2)

	packet := &H264Packet{}

	out, err := packet.Unmarshal(frameA[0])
	require.NoError(t, err)
	assert.Empty(t, out)
	require.True(t, packet.fuaStarted)

	out, err = packet.Unmarshal(frameA[1])
	require.NoError(t, err)
	assert.Empty(t, out)

	// The start fragment of frame B must wipe frame A's partial bytes and
	// start from scratch instead of appending to the old sequence.
	out, err = packet.Unmarshal(frameB[0])
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.True(t, packet.fuaStarted)
	assert.Equal(t, frameB[0][fuaHeaderSize:], packet.fuaBuffer,
		"the new start fragment must replace, not append to, the old data")

	// Frame B completes normally and contains only its own bytes: none of
	// frame A's data survives into the output.
	outputs, err := feedFUA(t, packet, frameB[1:])
	require.NoError(t, err)
	expected := [][]byte{
		append(append([]byte{}, annexbNALUStartCode...),
			[]byte{0x01, 0x1A, 0x1B, 0x1C, 0x1D}...),
	}
	assert.Equal(t, expected, outputs)
	assert.Nil(t, packet.fuaBuffer)
}

func TestH264Packet_FUA_InterleavedStartResetsReassembly(t *testing.T) {
	// RFC 6184 requires fragments of a NAL unit to be delivered in order, so
	// the recoverable interleaving signature is a new start fragment
	// arriving while another sequence is still open. The old frame must be
	// dropped and only the frame owning the last start fragment emitted.
	frameA := fuaFragments(t, 0, 1, []byte{0x01, 0x02, 0x03, 0x04}, 2)
	frameB := fuaFragments(t, 0, 1, []byte{0x05, 0x06, 0x07, 0x08}, 2)
	require.Len(t, frameA, 2)
	require.Len(t, frameB, 2)

	packet := &H264Packet{}

	out, err := packet.Unmarshal(frameA[0])
	require.NoError(t, err)
	assert.Empty(t, out)

	// Start of B while A is open: A's buffered bytes are discarded.
	out, err = packet.Unmarshal(frameB[0])
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.Equal(t, frameB[0][fuaHeaderSize:], packet.fuaBuffer)

	// The rest of B completes a frame made exclusively of B's bytes.
	outputs, err := feedFUA(t, packet, frameB[1:])
	require.NoError(t, err)
	expected := [][]byte{
		append(append([]byte{}, annexbNALUStartCode...),
			[]byte{0x01, 0x05, 0x06, 0x07, 0x08}...),
	}
	assert.Equal(t, expected, outputs)
	assert.Nil(t, packet.fuaBuffer)
}

func TestH264Packet_FUA_LostMiddleFragmentDoesNotCorruptNextFrame(t *testing.T) {
	// Frame A loses its end fragment, leaving a permanently open sequence.
	frameA := fuaFragments(t, 0, 1, []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06}, 2)
	require.Len(t, frameA, 3)

	packet := &H264Packet{}

	out, err := packet.Unmarshal(frameA[0])
	require.NoError(t, err)
	assert.Empty(t, out)

	out, err = packet.Unmarshal(frameA[1])
	require.NoError(t, err)
	assert.Empty(t, out)
	require.True(t, packet.fuaStarted, "frame A remains open after the gap")

	// The next frame's start fragment is the recovery boundary: it must
	// discard frame A's partial bytes. (A middle-fragment gap cannot be
	// detected from S/E bits alone, since FU-A carries no sequence number;
	// the start fragment of the following frame is what bounds the damage.)
	frameB := []byte{0x07, 0x08, 0x09, 0x0A}
	frameBFragments := fuaFragments(t, 0, 1, frameB, 2)
	out, err = packet.Unmarshal(frameBFragments[0])
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.Equal(t, frameBFragments[0][fuaHeaderSize:], packet.fuaBuffer,
		"frame A's residual bytes must not be carried into frame B")

	outputs, err := feedFUA(t, packet, frameBFragments[1:])
	require.NoError(t, err)
	expected := [][]byte{
		append(append([]byte{}, annexbNALUStartCode...), append([]byte{0x01}, frameB...)...),
	}
	assert.Equal(t, expected, outputs)
	assert.Nil(t, packet.fuaBuffer)
}

func TestH264Packet_FUA_SourceSwitchReusesInstance(t *testing.T) {
	// The old source leaves a half-assembled frame behind...
	oldSource := fuaFragments(t, 0, 1, []byte{0x11, 0x22, 0x33, 0x44}, 2)

	packet := &H264Packet{}
	out, err := packet.Unmarshal(oldSource[0])
	require.NoError(t, err)
	assert.Empty(t, out)
	require.True(t, packet.fuaStarted)

	// ...and the caller keeps using the same H264Packet for the new source.
	// Its first frame is a complete single NAL unit, which must reset state.
	newSourceSingle := []byte{0x65, 0xAA, 0xBB}
	out, err = packet.Unmarshal(newSourceSingle)
	require.NoError(t, err)
	expectedSingle := append(append([]byte{}, annexbNALUStartCode...), newSourceSingle...)
	assert.Equal(t, expectedSingle, out)
	assert.False(t, packet.fuaStarted)
	assert.Nil(t, packet.fuaBuffer)

	// A fragmented first frame of the new source must contain no old bytes.
	newSourceBody := []byte{0x77, 0x88, 0x99, 0xAA, 0xBB}
	outputs, err := feedFUA(t, packet, fuaFragments(t, 0x60, 5, newSourceBody, 2))
	require.NoError(t, err)
	expectedFragmented := [][]byte{
		append(append([]byte{}, annexbNALUStartCode...),
			append([]byte{0x65}, newSourceBody...)...),
	}
	assert.Equal(t, expectedFragmented, outputs)
}

func TestH264Packet_FUA_SourceSwitchOnStartFragment(t *testing.T) {
	// Old source half-frame...
	oldSource := fuaFragments(t, 0, 1, []byte{0x11, 0x22, 0x33, 0x44}, 2)

	packet := &H264Packet{}
	_, err := packet.Unmarshal(oldSource[0])
	require.NoError(t, err)

	// ...the new source begins directly with a FU-A start fragment.
	newSourceBody := []byte{0x55, 0x66, 0x77}
	outputs, err := feedFUA(t, packet, fuaFragments(t, 0, 1, newSourceBody, 2))
	require.NoError(t, err)
	expected := [][]byte{
		append(append([]byte{}, annexbNALUStartCode...),
			append([]byte{0x01}, newSourceBody...)...),
	}
	assert.Equal(t, expected, outputs)
	assert.Nil(t, packet.fuaBuffer)
}

func TestH264Packet_FUA_SingleFragmentWithStartAndEnd(t *testing.T) {
	body := []byte{0x01, 0x02, 0x03}

	packet := &H264Packet{}
	out, err := packet.Unmarshal(fuaFragment(0, 1, true, true, body))
	require.NoError(t, err)

	expected := append(append([]byte{}, annexbNALUStartCode...), append([]byte{0x01}, body...)...)
	assert.Equal(t, expected, out)
	assert.False(t, packet.fuaStarted)
	assert.Nil(t, packet.fuaBuffer)
}

func TestH264Packet_FUA_EmptyPayloadStartFragment(t *testing.T) {
	// A start fragment may legitimately carry an empty FU payload. The
	// started state must be tracked explicitly rather than inferred from the
	// buffer length, so the following end fragment still completes the frame.
	packet := &H264Packet{}

	out, err := packet.Unmarshal(fuaFragment(0, 1, true, false, nil))
	require.NoError(t, err)
	assert.Empty(t, out)
	// The buffer itself may stay nil because appending zero bytes to a nil
	// slice allocates nothing; the explicit started flag is what records
	// that the sequence is open.
	assert.True(t, packet.fuaStarted)
	assert.Empty(t, packet.fuaBuffer)

	out, err = packet.Unmarshal(fuaFragment(0, 1, false, true, []byte{0x42}))
	require.NoError(t, err)
	expected := append(append([]byte{}, annexbNALUStartCode...), []byte{0x01, 0x42}...)
	assert.Equal(t, expected, out)
}

func TestH264Packet_FUA_DoesNotRegressSingleAndStapA(t *testing.T) {
	packet := &H264Packet{}

	// An in-progress FU-A frame must be discarded by a following single NALU
	// and a STAP-A packet, while their existing behavior stays unchanged.
	_, err := packet.Unmarshal(fuaFragment(0, 1, true, false, []byte{0x01}))
	require.NoError(t, err)

	singlePayload := []byte{0x90, 0x90, 0x90}
	out, err := packet.Unmarshal(singlePayload)
	require.NoError(t, err)
	assert.Equal(t, []byte{0x00, 0x00, 0x00, 0x01, 0x90, 0x90, 0x90}, out)
	assert.False(t, packet.fuaStarted)

	_, err = packet.Unmarshal(fuaFragment(0, 1, true, false, []byte{0x02}))
	require.NoError(t, err)

	stapA := []byte{
		0x78, 0x00, 0x0f, 0x67, 0x42, 0xc0, 0x1f, 0x1a, 0x32, 0x35, 0x01, 0x40, 0x7a, 0x40,
		0x3c, 0x22, 0x11, 0xa8, 0x00, 0x05, 0x68, 0x1a, 0x34, 0xe3, 0xc8,
	}
	out, err = packet.Unmarshal(stapA)
	require.NoError(t, err)
	assert.Equal(t, []byte{
		0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0xc0, 0x1f, 0x1a, 0x32, 0x35, 0x01, 0x40, 0x7a,
		0x40, 0x3c, 0x22, 0x11, 0xa8, 0x00, 0x00, 0x00, 0x01, 0x68, 0x1a, 0x34, 0xe3, 0xc8,
	}, out)
	assert.False(t, packet.fuaStarted)
	assert.Nil(t, packet.fuaBuffer)

	// AVC length-prefix framing must keep working for a reassembled FU-A.
	avcPacket := &H264Packet{IsAVC: true}
	body := []byte{0x01, 0x02, 0x03, 0x04}
	avcOutputs, err := feedFUA(t, avcPacket, fuaFragments(t, 0, 1, body, 2))
	require.NoError(t, err)
	assert.Equal(t, [][]byte{{0x00, 0x00, 0x00, 0x05, 0x01, 0x01, 0x02, 0x03, 0x04}}, avcOutputs)
}
