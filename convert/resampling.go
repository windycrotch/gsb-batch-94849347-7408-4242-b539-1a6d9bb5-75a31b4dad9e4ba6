package convert

import (
	"errors"
	"io"
	"math"

	"github.com/qiniu/audio"
)

// -------------------------------------------------------------------------------------

var cosTable = [65536]float64{}

func init() {
	for i := range cosTable {
		cosTable[i] = math.Cos(float64(i) * math.Pi / 2 / float64(len(cosTable)))
	}
}

func fastCos01(x float64) float64 {
	if x < 0 {
		x = -x
	}
	i := int(4 * float64(len(cosTable)) * x)
	if 4*len(cosTable) < i {
		i %= 4 * len(cosTable)
	}
	sign := 1
	switch {
	case i < len(cosTable):
	case i < len(cosTable)*2:
		i = len(cosTable)*2 - i
		sign = -1
	case i < len(cosTable)*3:
		i -= len(cosTable) * 2
		sign = -1
	default:
		i = len(cosTable)*4 - i
	}
	if i == len(cosTable) {
		return 0
	}
	return float64(sign) * cosTable[i]
}

func fastSin01(x float64) float64 {
	return fastCos01(x - 0.25)
}

func sinc01(x float64) float64 {
	if math.Abs(x) < 1e-8 {
		return 1
	}
	return fastSin01(x) / (x * 2 * math.Pi)
}

// -------------------------------------------------------------------------------------

// resamplingBufferSize is the number of source frames (each frame is 4 bytes:
// stereo 16-bit) cached in one block.
const resamplingBufferSize = 4096

// resamplingMaxBlocks is the maximum number of cached source blocks.
const resamplingMaxBlocks = 4

// srcBlock holds one decoded stereo block of source samples.
type srcBlock struct {
	l []float64
	r []float64
}

// Resampling class.
//
// Resampling reads the source lazily: a source block is loaded the first time a
// sample inside of it is requested, and the least recently used blocks are
// dropped once the cache is full. Every block is addressed by its absolute
// index in the source, so the cache state (and in particular which blocks have
// been evicted) never affects the returned samples.
type Resampling struct {
	source io.ReadSeeker
	size   int64
	from   int
	to     int
	pos    int64

	blocks map[int64]*srcBlock
	lru    []int64
}

// NewResampling func.
func NewResampling(source io.ReadSeeker, size int64, from, to int) *Resampling {
	r := &Resampling{
		source: source,
		size:   size,
		from:   from,
		to:     to,
		blocks: map[int64]*srcBlock{},
	}
	return r
}

// Length func.
func (r *Resampling) Length() int64 {
	s := int64(float64(r.size) * float64(r.to) / float64(r.from))
	return s / 4 * 4
}

// readBlock loads the block with index block from the source. The source is
// always seeked to the block start: the physical position of the source has no
// relationship with the last logical block accessed (a cache hit does not move
// the source), so relying on it would return the wrong samples after a seek or
// after an eviction.
func (r *Resampling) readBlock(block int64) (*srcBlock, error) {
	if _, err := r.source.Seek(block*resamplingBufferSize*4, io.SeekStart); err != nil {
		return nil, err
	}
	buf := make([]uint8, resamplingBufferSize*4)
	c := 0
	for c < len(buf) {
		n, err := r.source.Read(buf[c:])
		c += n
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if n == 0 {
			// A reader that returns (0, nil) forever would spin here.
			return nil, io.ErrNoProgress
		}
	}
	buf = buf[:c]
	b := &srcBlock{
		l: make([]float64, resamplingBufferSize),
		r: make([]float64, resamplingBufferSize),
	}
	for i := 0; i < len(buf)/4; i++ {
		b.l[i] = float64(int16(buf[4*i])|(int16(buf[4*i+1])<<8)) / (1<<15 - 1)
		b.r[i] = float64(int16(buf[4*i+2])|(int16(buf[4*i+3])<<8)) / (1<<15 - 1)
	}
	return b, nil
}

// block returns the block with index block, loading it from the source on miss.
func (r *Resampling) block(block int64) (*srcBlock, error) {
	if b, ok := r.blocks[block]; ok {
		r.touch(block)
		return b, nil
	}
	b, err := r.readBlock(block)
	if err != nil {
		return nil, err
	}
	// To keep the cache not too big, remove the least recently used block.
	// The block being loaded is never in the cache at this point, so it can
	// never be the one that gets dropped.
	if len(r.lru) >= resamplingMaxBlocks {
		oldest := r.lru[0]
		delete(r.blocks, oldest)
		r.lru = r.lru[1:]
	}
	r.blocks[block] = b
	r.lru = append(r.lru, block)
	return b, nil
}

// touch marks block as the most recently used one.
func (r *Resampling) touch(block int64) {
	for i, p := range r.lru {
		if p == block {
			r.lru = append(r.lru[:i], r.lru[i+1:]...)
			r.lru = append(r.lru, block)
			return
		}
	}
	// A cached block that is missing from the LRU list: repair the list
	// instead of panicking.
	r.lru = append(r.lru, block)
}

func (r *Resampling) src(i int64) (float64, float64, error) {
	if i < 0 {
		return 0, 0, nil
	}
	if r.size/4 <= int64(i) {
		return 0, 0, nil
	}
	block := int64(i) / resamplingBufferSize
	b, err := r.block(block)
	if err != nil {
		return 0, 0, err
	}
	ii := i % resamplingBufferSize
	return b.l[ii], b.r[ii], nil
}

func (r *Resampling) at(t int64) (float64, float64, error) {
	windowSize := 8.0
	tInSrc := float64(t) * float64(r.from) / float64(r.to)
	startN := int64(tInSrc - windowSize)
	if startN < 0 {
		startN = 0
	}
	if r.size/4 <= startN {
		startN = r.size/4 - 1
	}
	endN := int64(tInSrc + windowSize)
	if r.size/4 <= endN {
		endN = r.size/4 - 1
	}
	lv := 0.0
	rv := 0.0
	for n := startN; n <= endN; n++ {
		srcL, srcR, err := r.src(n)
		if err != nil {
			return 0, 0, err
		}
		d := tInSrc - float64(n)
		w := 0.5 + 0.5*fastCos01(d/(windowSize*2+1))
		s := sinc01(d/2) * w
		lv += srcL * s
		rv += srcR * s
	}
	if lv < -1 {
		lv = -1
	}
	if lv > 1 {
		lv = 1
	}
	if rv < -1 {
		rv = -1
	}
	if rv > 1 {
		rv = 1
	}
	return lv, rv, nil
}

func (r *Resampling) Read(b []uint8) (int, error) {
	length := r.Length()
	if r.pos >= length {
		return 0, io.EOF
	}
	n := len(b)
	if length-r.pos < int64(n) {
		n = int(length - r.pos)
	}
	// The output position is a byte offset and is not necessarily a multiple of
	// 4 after a Seek, so a sample may be partially consumed. Compute samples on
	// demand and emit the bytes intersecting [pos, pos+n).
	var (
		cur  int64 = -1
		samp [4]byte
	)
	for j := 0; j < n; j++ {
		abs := r.pos + int64(j)
		sample := abs / 4
		if sample != cur {
			l, rr, err := r.at(sample)
			if err != nil {
				return 0, err
			}
			l16 := int16(l * (1<<15 - 1))
			r16 := int16(rr * (1<<15 - 1))
			samp[0] = uint8(l16)
			samp[1] = uint8(l16 >> 8)
			samp[2] = uint8(r16)
			samp[3] = uint8(r16 >> 8)
			cur = sample
		}
		b[j] = samp[abs%4]
	}
	r.pos += int64(n)
	return n, nil
}

// Seek func.
//
// Seek only moves the logical position: the output samples are computed from
// the source blocks on demand, and each block is addressed absolutely, so no
// cached state has to be invalidated.
func (r *Resampling) Seek(offset int64, whence int) (int64, error) {
	length := r.Length()
	var pos int64
	switch whence {
	case io.SeekStart:
		pos = offset
	case io.SeekCurrent:
		pos = r.pos + offset
	case io.SeekEnd:
		pos = length + offset
	default:
		return 0, errors.New("convert: invalid whence")
	}
	if pos < 0 {
		pos = 0
	}
	if pos > length {
		pos = length
	}
	r.pos = pos
	return pos, nil
}

// -------------------------------------------------------------------------------------

type resampleDecoded struct {
	Resampling
	d audio.Decoded
}

// SampleRate returns the sample rate like 44100.
func (p *resampleDecoded) SampleRate() int {
	return p.to
}

// Channels returns the number of channels. One channel is mono playback.
// Two channels are stereo playback. No other values are supported.
func (p *resampleDecoded) Channels() int {
	return p.d.Channels()
}

// BytesPerSample returns the number of bytes per sample per channel.
// The usual value is 2. Only values 1 and 2 are supported.
func (p *resampleDecoded) BytesPerSample() int {
	return p.d.BytesPerSample()
}

// Resample resamples an audio.
func Resample(d audio.Decoded, sampleRate int) audio.Decoded {
	sampleRateFrom := d.SampleRate()
	if sampleRateFrom == sampleRate {
		return d
	}
	s := NewResampling(d, d.Length(), sampleRateFrom, sampleRate)
	return &resampleDecoded{*s, d}
}

// -------------------------------------------------------------------------------------
