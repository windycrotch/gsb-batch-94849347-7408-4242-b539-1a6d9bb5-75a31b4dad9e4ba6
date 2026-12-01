package main

import (
	"sheepbao.com/media/av"
	"sheepbao.com/media/container/flv"
	"sheepbao.com/media/protocol/rtmp/core"
)

// Synthesized but structurally valid FLV media packets. The server only needs
// correct tag headers (keyframe vs inter, sequence header vs NALU) to make its
// caching, pruning and reconnect decisions; no real codec is required.

var demux = flv.NewDemuxer()

func packet(isVideo bool, data []byte, ts uint32) av.Packet {
	p := av.Packet{IsVideo: isVideo, IsAudio: !isVideo, Data: data, TimeStamp: ts}
	if err := demux.DemuxH(&p); err != nil {
		panic(err)
	}
	return p
}

// Video sequence header: frameType=key(1), codec=AVC(7), AVC packet type=seqhdr(0)
func mkVideoSeq(ts uint32) av.Packet {
	return packet(true, []byte{0x17, 0x00, 0x00, 0x00, 0x00, 0x01, 0x64, 0x00, 0x1e, 0xff}, ts)
}

// Key frame NALU: frameType=key(1), AVC packet type=NALU(1)
func mkKey(ts uint32) av.Packet {
	return packet(true, []byte{0x17, 0x01, 0x00, 0x00, 0x00, 0x65, 0x88, 0x80, 0x40}, ts)
}

// Inter frame NALU: frameType=inter(2), AVC packet type=NALU(1)
func mkInter(ts uint32) av.Packet {
	return packet(true, []byte{0x27, 0x01, 0x00, 0x00, 0x00, 0x41, 0x9a, 0x02}, ts)
}

// AAC audio sequence header: soundFormat=AAC(10), AAC packet type=seqhdr(0)
func mkAudioSeq(ts uint32) av.Packet {
	return packet(false, []byte{0xaf, 0x00, 0x12, 0x10}, ts)
}

// AAC raw audio
func mkAudio(ts uint32) av.Packet {
	return packet(false, []byte{0xaf, 0x01, 0x21, 0x10, 0x05}, ts)
}

func isSeqHeader(p av.Packet) bool {
	if vh, ok := p.Header.(av.VideoPacketHeader); ok {
		return vh.IsSeq()
	}
	return false
}

func isKeyFrame(p av.Packet) bool {
	if vh, ok := p.Header.(av.VideoPacketHeader); ok {
		return vh.IsKeyFrame() && !vh.IsSeq()
	}
	return false
}

func kind(p av.Packet) string {
	switch {
	case p.IsMetadata:
		return "metadata"
	case p.IsVideo && isSeqHeader(p):
		return "video-seqhdr"
	case p.IsVideo && isKeyFrame(p):
		return "keyframe"
	case p.IsVideo:
		return "interframe"
	case p.IsAudio:
		if ah, ok := p.Header.(av.AudioPacketHeader); ok &&
			ah.SoundFormat() == av.SOUND_AAC && ah.AACPacketType() == av.AAC_SEQHDR {
			return "audio-seqhdr"
		}
		return "audio"
	default:
		return "unknown"
	}
}

// sendChunk writes one packet as an RTMP chunk stream message.
func sendChunk(c *core.ConnClient, p av.Packet) error {
	cs := core.ChunkStream{
		StreamID:  1,
		Timestamp: p.TimeStamp,
		Length:    uint32(len(p.Data)),
		Data:      p.Data,
	}
	if p.IsVideo {
		cs.TypeID = av.TAG_VIDEO
	} else {
		cs.TypeID = av.TAG_AUDIO
	}
	if err := c.Write(cs); err != nil {
		return err
	}
	return c.Flush()
}
