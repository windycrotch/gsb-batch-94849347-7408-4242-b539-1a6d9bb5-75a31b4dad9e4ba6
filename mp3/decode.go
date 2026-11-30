package mp3

import (
	"errors"
	"io"

	"github.com/qiniu/audio"
	"github.com/qiniu/x/bufiox"

	mp3 "github.com/hajimehoshi/go-mp3"
)

// -------------------------------------------------------------------------------------

// mp3Decoder is the subset of *mp3.Decoder that the wrapper relies on. It is an
// interface so that the Seek/position bookkeeping can be tested without a real
// MP3 file.
type mp3Decoder interface {
	Read([]byte) (int, error)
	Length() int64
	SampleRate() int
}

// newMP3Decoder builds a decoder from the very start of src.
func newMP3Decoder(src io.ReadSeeker) (mp3Decoder, error) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	dec, err := mp3.NewDecoder(src)
	if err != nil {
		return nil, err
	}
	return dec, nil
}

type decoded struct {
	dec        mp3Decoder
	newDecoder func(io.ReadSeeker) (mp3Decoder, error)
	src        io.ReadSeeker
	pos        int64
}

// Channels returns the number of channels. One channel is mono playback.
// Two channels are stereo playback. No other values are supported.
func (p *decoded) Channels() int {
	return 2
}

// BytesPerSample returns the number of bytes per sample per channel.
// The usual value is 2. Only values 1 and 2 are supported.
func (p *decoded) BytesPerSample() int {
	return 2
}

// SampleRate returns the sample rate like 44100.
func (p *decoded) SampleRate() int {
	return p.dec.SampleRate()
}

// Length returns the total size in bytes.
func (p *decoded) Length() int64 {
	return p.dec.Length()
}

// Read is io.Reader's Read. It keeps track of the decoded position so that
// SeekCurrent is always relative to the bytes the caller has actually seen.
func (p *decoded) Read(b []byte) (int, error) {
	n, err := p.dec.Read(b)
	p.pos += int64(n)
	return n, err
}

// Seek is io.Seeker's Seek.
//
// The underlying go-mp3 decoder seeks by jumping to a frame boundary and
// decoding from there, which drops the bit reservoir carried by the previous
// frames and therefore produces wrong samples at the target offset. Instead of
// trusting it, we expose a position that is consistent with sequential
// decoding: seeking forward skips decoded bytes, and seeking backward rebuilds
// the decoder from the start of the stream and skips forward.
func (p *decoded) Seek(offset int64, whence int) (int64, error) {
	if offset == 0 && whence == io.SeekCurrent {
		return p.pos, nil
	}
	length := p.dec.Length()
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = p.pos + offset
	case io.SeekEnd:
		target = length + offset
	default:
		return 0, errors.New("mp3: invalid whence")
	}
	if target < 0 {
		target = 0
	}
	if length >= 0 && target > length {
		target = length
	}
	if target < p.pos {
		if _, err := p.src.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		dec, err := p.newDecoder(p.src)
		if err != nil {
			return 0, err
		}
		p.dec = dec
		p.pos = 0
	}
	if err := discard(p.dec, target-p.pos); err != nil {
		return 0, err
	}
	p.pos = target
	return target, nil
}

// discard reads and throws away up to n decoded bytes. Reaching the end of the
// stream is not an error: the caller asked for a position past the last frame.
func discard(d mp3Decoder, n int64) error {
	if n <= 0 {
		return nil
	}
	buf := make([]byte, 32*1024)
	for n > 0 {
		chunk := int64(len(buf))
		if n < chunk {
			chunk = n
		}
		m, err := d.Read(buf[:chunk])
		n -= int64(m)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if m == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

// Decode decodes a mp3 audio.
func Decode(r io.ReadSeeker) (audio.Decoded, error) {
	// go-mp3 performs io.SeekCurrent on its source. A buffered reader reports
	// the underlying position, which is ahead of the logical one, so unread
	// prefetched bytes would make the decoder start at the wrong offset. Hand
	// the decoder the unbuffered source instead.
	src := r
	if b, ok := r.(*bufiox.Reader); ok {
		if u, ok := bufiox.UnderlyingReader(b).(io.ReadSeeker); ok {
			src = u
		}
	}
	dec, err := newMP3Decoder(src)
	if err != nil {
		return nil, err
	}
	return &decoded{dec: dec, newDecoder: newMP3Decoder, src: src}, nil
}

// DecodeConfig is not implemented.
func DecodeConfig(r io.ReadSeeker) (cfg audio.Config, err error) {
	err = audio.ErrFormat
	return
}

func init() {
	audio.RegisterFormat("mp3", "ID3", Decode, DecodeConfig)
	audio.RegisterFormat("mp3", "\xff\xfb", Decode, DecodeConfig)
}

// -------------------------------------------------------------------------------------
