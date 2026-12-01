// Copyright 2018 The ZikiChombo Authors. All rights reserved.  Use of this source
// code is governed by a license that can be found in the License file.

package wav

import (
	"errors"
	"io"
	"sync"
	"time"

	"zikichombo.org/sound"
	"zikichombo.org/sound/freq"
	"zikichombo.org/sound/sample"
)

// Decoder encapsulates state for decoding and seeking
// a (pcm) wav file.
//
// A Decoder is safe for concurrent use: Seek, Receive, Pos, When
// and Close are serialised, and each call observes and advances
// the logical read position atomically.
type Decoder struct {
	fmt    *Format
	dChunk *chunk

	r ReadSeekerCloser

	mu        sync.Mutex
	closed    bool
	pos       int64 // next frame to be returned by Receive
	cur       int64 // frame index at which the underlying reader is positioned
	nFrm      int   // number of frames
	frameSize int   // bytes per frame
	buf       []byte
}

type ReadSeekerCloser interface {
	io.ReadSeeker
	io.Closer
}

// NewDecoder creates a decoder from a wav file (seekable, readable).
func NewDecoder(r ReadSeekerCloser) (*Decoder, error) {
	riff, fcc, e := readRiff(r)
	if e != nil {
		return nil, e
	}
	if fcc != _wave4Cc {
		return nil, errors.New("not a wave file")
	}
	fc, err := riff.findChunk(r, _fmt4Cc)
	if err != nil {
		return nil, err
	}

	f, e := ParseFormat(r, fc.length)
	if e != nil {
		return nil, e
	}
	dc, e := riff.findChunk(r, _dat4Cc)
	if e != nil {
		return nil, e
	}
	bpf := f.Bytes() * f.Channels()
	nFrm := dc.length / bpf

	// findChunk leaves r positioned at the first byte of the data chunk.
	res := &Decoder{
		fmt:       f,
		dChunk:    dc,
		r:         r,
		pos:       0,
		cur:       0,
		nFrm:      nFrm,
		frameSize: bpf,
		buf:       make([]byte, bpf*1024)}
	return res, nil
}

// sound.Source methods

var _ sound.Source = (*Decoder)(nil)

func (d *Decoder) Codec() sample.Codec {
	return d.fmt.Codec
}

func (d *Decoder) SampleRate() freq.T {
	return d.fmt.SampleRate()
}

func (d *Decoder) Channels() int {
	return d.fmt.Channels()
}

func (d *Decoder) Receive(dst []float64) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, ErrClosed
	}
	nC := d.Channels()
	if len(dst)%nC != 0 {
		return 0, sound.ErrChannelAlignment
	}
	nF := len(dst) / nC
	if nF == 0 {
		return 0, nil
	}
	if d.pos >= int64(d.nFrm) {
		return 0, io.EOF
	}
	frames := nF
	if rem := int64(d.nFrm) - d.pos; int64(frames) > rem {
		frames = int(rem)
	}
	if err := d.alignLocked(); err != nil {
		return 0, err
	}
	need := frames * d.frameSize
	if cap(d.buf) < need {
		d.buf = make([]byte, need)
	}
	n, rerr := io.ReadFull(d.r, d.buf[:need])
	got := n / d.frameSize
	if got == 0 {
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return 0, rerr
		}
		// The data chunk was shorter than advertised; there is
		// nothing more to decode at or after d.pos.
		d.pos = int64(d.nFrm)
		return 0, io.EOF
	}
	// Decode de-interleaved.  Per the sound.Source contract, a short
	// read compacts n frames into the prefix dst[:n*Channels()].
	stride := nF
	if got < nF {
		stride = got
	}
	bd := int(d.fmt.Codec.Bytes())
	var vs [1]float64
	for f := 0; f < got; f++ {
		for c := 0; c < nC; c++ {
			off := (f*nC + c) * bd
			d.Codec().Decode(vs[:], d.buf[off:off+bd])
			dst[c*stride+f] = vs[0]
		}
	}
	d.pos += int64(got)
	d.cur = d.pos
	return got, nil
}

// alignLocked positions the underlying reader at d.pos if it is not
// already there.  d.mu must be held.
func (d *Decoder) alignLocked() error {
	if d.cur == d.pos {
		return nil
	}
	if err := d.dChunk.Seek(d.r, d.pos*int64(d.frameSize)); err != nil {
		return err
	}
	d.cur = d.pos
	return nil
}

// sound.Seeker methods

// Pos returns the frame index of the next frame that Receive
// will return.
func (d *Decoder) Pos() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pos
}

// When returns the time offset of the next frame that Receive
// will return.
func (d *Decoder) When() time.Duration {
	p := d.Pos()
	return time.Duration(p) * d.fdur()
}

func (d *Decoder) Len() int64 {
	return int64(d.nFrm)
}

func (d *Decoder) Duration() time.Duration {
	return time.Duration(d.Len()) * d.fdur()
}

// Seek sets the position of the next frame to be returned by
// Receive to frame f.  Seeking to or beyond the end of the data
// is not an error; the next Receive will return io.EOF.
func (d *Decoder) Seek(f int64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrClosed
	}
	if f < 0 {
		return errors.New("wav: cannot seek to negative frame")
	}
	d.pos = f
	return nil
}

// Close closes the decoder and the underlying file.  After Close,
// no further reads, seeks or writes are performed on the underlying
// file; Receive and Seek return ErrClosed.
func (d *Decoder) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrClosed
	}
	d.closed = true
	return d.r.Close()
}

func (d *Decoder) SeekDur(dur time.Duration) error {
	return d.Seek(int64(dur / d.fdur()))
}

func (d *Decoder) bpf() int64 {
	return int64(d.fmt.Bytes()) * int64(d.fmt.Channels())
}

func (d *Decoder) fdur() time.Duration {
	return d.SampleRate().Period()
}
