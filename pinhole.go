package pinhole

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/ioutil"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/image/font/gofont/goregular"

	"github.com/fogleman/gg"
	"github.com/golang/freetype/truetype"
	"github.com/google/btree"
)

const circleSteps = 45

var gof = func() *truetype.Font {
	gof, err := truetype.Parse(goregular.TTF)
	if err != nil {
		panic(err)
	}
	return gof
}()

type line struct {
	x1, y1, z1 float64
	x2, y2, z2 float64
	nocaps     bool
	color      color.Color
	str        string
	scale      float64
	circle     bool
	cfirst     *line
	cprev      *line
	cnext      *line
}

func (l *line) Rect() (min, max [3]float64) {
	if l.x1 < l.x2 {
		min[0], max[0] = l.x1, l.x2
	} else {
		min[0], max[0] = l.x2, l.x1
	}
	if l.y1 < l.y2 {
		min[1], max[1] = l.y1, l.y2
	} else {
		min[1], max[1] = l.y2, l.y1
	}
	if l.z1 < l.z2 {
		min[2], max[2] = l.z1, l.z2
	} else {
		min[2], max[2] = l.z2, l.z1
	}
	return
}

func (l *line) Center() []float64 {
	min, max := l.Rect()
	return []float64{
		(max[0] + min[0]) / 2,
		(max[1] + min[1]) / 2,
		(max[2] + min[2]) / 2,
	}
}

// Pinhole is a reusable 3D wireframe scene.
//
// A scene follows a draw -> transform -> render -> transform -> render
// lifecycle. Rendering (Image/SavePNG) never mutates the accumulated geometry,
// so the same scene can be rendered any number of times, transformed further
// and rendered again with deterministic, repeatable results.
//
// All methods are safe for concurrent use. Geometry-modifying methods and
// rendering methods are mutually exclusive: a render always observes a single
// consistent snapshot, while multiple goroutines may render the same
// undisturbed scene concurrently.
type Pinhole struct {
	mu    sync.RWMutex
	lines []*line
	// stack holds insertion indices captured by Begin. The indices always
	// refer to the insertion order of p.lines, which rendering never changes.
	stack []int
}

func New() *Pinhole {
	return &Pinhole{}
}

// Begin marks the start of a transform block. Every shape appended after a
// Begin belongs to the block until the matching End. Nested blocks are
// supported; each End closes the most recently opened block. An End without a
// matching Begin is a no-op, so unmatched calls can never pull shapes from an
// already finished block into a later transform.
func (p *Pinhole) Begin() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stack = append(p.stack, len(p.lines))
}

// End closes the most recent transform block. It is a no-op when no block is
// open, which makes unmatched Begin/End pairing predictable: once a block is
// closed its shapes are never swept up by a later transform again.
func (p *Pinhole) End() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.stack) > 0 {
		p.stack = p.stack[:len(p.stack)-1]
	}
}

// blockRange returns the half-open index range [start, len(lines)) affected by
// a transform: the topmost open block, or every shape when no block is open.
// Caller must hold p.mu (write).
func (p *Pinhole) blockRange() int {
	if len(p.stack) > 0 {
		return p.stack[len(p.stack)-1]
	}
	return 0
}

func (p *Pinhole) Rotate(x, y, z float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := p.blockRange(); i < len(p.lines); i++ {
		l := p.lines[i]
		if x != 0 {
			l.x1, l.y1, l.z1 = rotate(l.x1, l.y1, l.z1, x, 0)
			l.x2, l.y2, l.z2 = rotate(l.x2, l.y2, l.z2, x, 0)
		}
		if y != 0 {
			l.x1, l.y1, l.z1 = rotate(l.x1, l.y1, l.z1, y, 1)
			l.x2, l.y2, l.z2 = rotate(l.x2, l.y2, l.z2, y, 1)
		}
		if z != 0 {
			l.x1, l.y1, l.z1 = rotate(l.x1, l.y1, l.z1, z, 2)
			l.x2, l.y2, l.z2 = rotate(l.x2, l.y2, l.z2, z, 2)
		}
	}
}

func (p *Pinhole) Translate(x, y, z float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := p.blockRange(); i < len(p.lines); i++ {
		p.lines[i].x1 += x
		p.lines[i].y1 += y
		p.lines[i].z1 += z
		p.lines[i].x2 += x
		p.lines[i].y2 += y
		p.lines[i].z2 += z
	}
}

func (p *Pinhole) Scale(x, y, z float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := p.blockRange(); i < len(p.lines); i++ {
		l := p.lines[i]
		l.x1 *= x
		l.y1 *= y
		l.z1 *= z
		l.x2 *= x
		l.y2 *= y
		l.z2 *= z
		if l.str != "" {
			// Text glyph size is a single uniform scale factor; combine the
			// anisotropic axes conservatively so the text keeps proportional
			// size relative to the scaled geometry around it.
			l.scale *= math.Min(x, y)
		}
	}
}

func (p *Pinhole) Colorize(c color.Color) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := p.blockRange(); i < len(p.lines); i++ {
		p.lines[i].color = c
	}
}

func (p *Pinhole) Center() {
	p.mu.Lock()
	defer p.mu.Unlock()
	start := p.blockRange()
	minx, miny, minz := math.Inf(+1), math.Inf(+1), math.Inf(+1)
	maxx, maxy, maxz := math.Inf(-1), math.Inf(-1), math.Inf(-1)
	for i := start; i < len(p.lines); i++ {
		l := p.lines[i]
		if l.x1 < minx {
			minx = l.x1
		}
		if l.x1 > maxx {
			maxx = l.x1
		}
		if l.y1 < miny {
			miny = l.y1
		}
		if l.y1 > maxy {
			maxy = l.y1
		}
		if l.z1 < minz {
			minz = l.z1
		}
		if l.z1 > maxz {
			maxz = l.z1
		}
		if l.x2 < minx {
			minx = l.x2
		}
		if l.x2 > maxx {
			maxx = l.x2
		}
		if l.y2 < miny {
			miny = l.y2
		}
		if l.y2 > maxy {
			maxy = l.y2
		}
		if l.z2 < minz {
			minz = l.z2
		}
		if l.z2 > maxz {
			maxz = l.z2
		}
	}
	x := (maxx + minx) / 2
	y := (maxy + miny) / 2
	z := (maxz + minz) / 2
	for i := start; i < len(p.lines); i++ {
		l := p.lines[i]
		l.x1 -= x
		l.y1 -= y
		l.z1 -= z
		l.x2 -= x
		l.y2 -= y
		l.z2 -= z
	}
}

func (p *Pinhole) DrawString(x, y, z float64, s string) {
	if s == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drawLine(x, y, z, x, y, z)
	p.lines[len(p.lines)-1].str = s
}

func (p *Pinhole) DrawRect(minx, miny, maxx, maxy, z float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drawLine(minx, maxy, z, maxx, maxy, z)
	p.drawLine(maxx, maxy, z, maxx, miny, z)
	p.drawLine(maxx, miny, z, minx, miny, z)
	p.drawLine(minx, miny, z, minx, maxy, z)
}

func (p *Pinhole) DrawCube(minx, miny, minz, maxx, maxy, maxz float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drawLine(minx, maxy, minz, maxx, maxy, minz)
	p.drawLine(maxx, maxy, minz, maxx, miny, minz)
	p.drawLine(maxx, miny, minz, minx, miny, minz)
	p.drawLine(minx, miny, minz, minx, maxy, minz)
	p.drawLine(minx, maxy, maxz, maxx, maxy, maxz)
	p.drawLine(maxx, maxy, maxz, maxx, miny, maxz)
	p.drawLine(maxx, miny, maxz, minx, miny, maxz)
	p.drawLine(minx, miny, maxz, minx, maxy, maxz)
	p.drawLine(minx, maxy, minz, minx, maxy, maxz)
	p.drawLine(maxx, maxy, minz, maxx, maxy, maxz)
	p.drawLine(maxx, miny, minz, maxx, miny, maxz)
	p.drawLine(minx, miny, minz, minx, miny, maxz)
}

func (p *Pinhole) DrawDot(x, y, z float64, radius float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drawLine(x, y, z, x, y, z)
	p.lines[len(p.lines)-1].scale = 10 / 0.1 * radius
}

// DrawLine appends a line segment to the scene.
func (p *Pinhole) DrawLine(x1, y1, z1, x2, y2, z2 float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drawLine(x1, y1, z1, x2, y2, z2)
}

// drawLine appends a segment. Callers must hold p.mu (write).
func (p *Pinhole) drawLine(x1, y1, z1, x2, y2, z2 float64) {
	l := &line{
		x1: x1, y1: y1, z1: z1,
		x2: x2, y2: y2, z2: z2,
		color: color.Black,
		scale: 1,
	}
	p.lines = append(p.lines, l)
}

// DrawCircle appends a closed circle made of circleSteps joined polyline
// segments. The final segment returns to the first point so the seam is
// geometrically closed at construction time and stays closed after rendering.
func (p *Pinhole) DrawCircle(x, y, z float64, radius float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var fx, fy, fz float64
	var lx, ly, lz float64
	var first, prev *line
	// we go one beyond the steps because we need to join at the end
	for i := float64(0); i <= circleSteps; i++ {
		dx, dy := destination(x, y, (math.Pi*2)/circleSteps*i, radius)
		dz := z
		if i > 0 {
			if i == circleSteps {
				p.drawLine(lx, ly, lz, fx, fy, fz)
			} else {
				p.drawLine(lx, ly, lz, dx, dy, dz)
			}
			seg := p.lines[len(p.lines)-1]
			seg.nocaps = true
			seg.circle = true
			if first == nil {
				first = seg
			}
			seg.cfirst = first
			seg.cprev = prev
			if prev != nil {
				prev.cnext = seg
			}
			prev = seg
		} else {
			fx, fy, fz = dx, dy, dz
		}
		lx, ly, lz = dx, dy, dz
	}
}

type ImageOptions struct {
	BGColor   color.Color
	LineWidth float64
	Scale     float64
}

var DefaultImageOptions = &ImageOptions{
	BGColor:   color.White,
	LineWidth: 1,
	Scale:     1,
}

type byDistance []*line

func (a byDistance) Len() int {
	return len(a)
}
func (a byDistance) Less(i, j int) bool {
	imin, imax := a[i].Rect()
	jmin, jmax := a[j].Rect()
	for k := 2; k >= 0; k-- {
		if imax[k] > jmax[k] {
			return k == 2
		}
		if imax[k] < jmax[k] {
			return k != 2
		}
		if imin[k] > jmin[k] {
			return k == 2
		}
		if imin[k] < jmin[k] {
			return k != 2
		}
	}
	return false
}
func (a byDistance) Swap(i, j int) {
	a[i], a[j] = a[j], a[i]
}

// Image renders the scene to a new RGBA image. The accumulated geometry is
// never modified: sorting, projection and all per-render caches operate on
// local copies, so calling Image repeatedly (or interleaved with further
// transforms) produces deterministic results and concurrent calls do not
// interfere with each other.
func (p *Pinhole) Image(width, height int, opts *ImageOptions) *image.RGBA {
	// Rendering only reads geometry. Taking RLock serializes against any
	// concurrent draw/transform and gives every render a consistent snapshot;
	// multiple renders of an undisturbed scene proceed concurrently.
	p.mu.RLock()
	defer p.mu.RUnlock()
	if opts == nil {
		o := *DefaultImageOptions
		opts = &o
	}
	img := p.render(width, height, opts)
	return img
}

// render draws the scene into a fresh image. Caller must hold p.mu (at least
// read) and must not mutate p.lines while it runs.
func (p *Pinhole) render(width, height int, opts *ImageOptions) *image.RGBA {
	// Work on a render-local copy of the shape slice. Depth sorting therefore
	// cannot disturb the insertion order that Begin/End indices rely on.
	ordered := make([]*line, len(p.lines))
	copy(ordered, p.lines)
	sort.Sort(byDistance(ordered))

	img := image.NewRGBA(image.Rect(0, 0, width, height))
	c := gg.NewContextForRGBA(img)
	if opts.BGColor != nil {
		c.SetColor(opts.BGColor)
		c.DrawRectangle(0, 0, float64(width), float64(height))
		c.Fill()
	}

	// Per-render projection cache for circle segments. Keeping it local means
	// no render ever leaves state behind on the shapes, which is what keeps
	// repeated renders identical and concurrent renders independent.
	circleCoords := make(map[*line]*fourcorners)

	capsMap := make(map[color.Color]*capTree)
	var ccolor color.Color
	var caps *capTree
	fwidth, fheight := float64(width), float64(height)
	focal := math.Min(fwidth, fheight) / 2
	maybeDraw := func(l *line) *fourcorners {
		x1, y1, z1 := l.x1, l.y1, l.z1
		x2, y2, z2 := l.x2, l.y2, l.z2
		px1, py1 := projectPoint(x1, y1, z1, fwidth, fheight, focal, opts.Scale)
		px2, py2 := projectPoint(x2, y2, z2, fwidth, fheight, focal, opts.Scale)
		if !onscreen(fwidth, fheight, px1, py1, px2, py2) && !l.circle && l.str == "" {
			return nil
		}
		t1 := lineWidthAtZ(z1, focal) * opts.LineWidth * l.scale
		t2 := lineWidthAtZ(z2, focal) * opts.LineWidth * l.scale
		if l.str != "" {
			sz := 10 * t1
			c.SetFontFace(truetype.NewFace(gof, &truetype.Options{Size: sz}))
			w, h := c.MeasureString(l.str)
			c.DrawString(l.str, px1-w/2, py1+h*.4)
			return nil
		}
		var cap1, cap2 bool
		if !l.nocaps {
			cap1 = caps.insert(x1, y1, z1)
			cap2 = caps.insert(x2, y2, z2)
		}
		return drawUnbalancedLineSegment(c,
			px1, py1, px2, py2,
			t1, t2,
			cap1, cap2,
			l.circle,
		)
	}
	for _, l := range ordered {
		if l.color != ccolor {
			ccolor = l.color
			caps = capsMap[ccolor]
			if caps == nil {
				caps = newCapTree()
				capsMap[ccolor] = caps
			}
			c.SetColor(ccolor)
		}
		if l.circle {
			coords, ok := circleCoords[l]
			if !ok {
				// First time we meet this circle: project every segment of the
				// circle onto render-local fourcorners, then join neighboring
				// segment midpoints so the polyline (including the final
				// segment back to the first point) forms a closed seam.
				var segCoords []*fourcorners
				seg := l.cfirst
				for seg != nil {
					fc := maybeDraw(seg)
					if fc == nil {
						// Degenerate projection (e.g. zero-radius circle or a
						// segment collapsing to one pixel). Emit a minimal
						// quad at the projected point instead of panicking, so
						// the circle still renders as a dot and never aborts.
						px, py := projectPoint(seg.x1, seg.y1, seg.z1, fwidth, fheight, focal, opts.Scale)
						fc = &fourcorners{px, py, px, py, px, py, px, py}
					}
					segCoords = append(segCoords, fc)
					seg = seg.cnext
				}
				for i := 0; i < len(segCoords); i++ {
					var line1, line2 *fourcorners
					if i == 0 {
						line1 = segCoords[len(segCoords)-1]
					} else {
						line1 = segCoords[i-1]
					}
					line2 = segCoords[i]
					midx1 := (line2.x1 + line1.x4) / 2
					midy1 := (line2.y1 + line1.y4) / 2
					midx2 := (line2.x2 + line1.x3) / 2
					midy2 := (line2.y2 + line1.y3) / 2
					line2.x1 = midx1
					line2.y1 = midy1
					line1.x4 = midx1
					line1.y4 = midy1
					line2.x2 = midx2
					line2.y2 = midy2
					line1.x3 = midx2
					line1.y3 = midy2
				}
				// Index every segment to its own joined quad so the remaining
				// segments reuse their coordinates when reached.
				seg = l.cfirst
				for _, fc := range segCoords {
					circleCoords[seg] = fc
					seg = seg.cnext
				}
				coords = circleCoords[l]
			}
			// Draw the cached quad for this segment. The last segment closes
			// back onto the first point's quad, so the seam stays connected.
			c.MoveTo(coords.x1-math.SmallestNonzeroFloat64, coords.y1-math.SmallestNonzeroFloat64)
			c.LineTo(coords.x2-math.SmallestNonzeroFloat64, coords.y2-math.SmallestNonzeroFloat64)
			c.LineTo(coords.x3+math.SmallestNonzeroFloat64, coords.y3+math.SmallestNonzeroFloat64)
			c.LineTo(coords.x4+math.SmallestNonzeroFloat64, coords.y4+math.SmallestNonzeroFloat64)
			c.LineTo(coords.x1-math.SmallestNonzeroFloat64, coords.y1-math.SmallestNonzeroFloat64)
			c.ClosePath()
		} else {
			maybeDraw(l)
		}
		c.Fill()
	}
	return img
}

type fourcorners struct {
	x1, y1, x2, y2, x3, y3, x4, y4 float64
}

func drawUnbalancedLineSegment(c *gg.Context,
	x1, y1, x2, y2 float64,
	t1, t2 float64,
	cap1, cap2 bool,
	circleSegment bool,
) *fourcorners {
	if x1 == x2 && y1 == y2 {
		if circleSegment {
			// A collapsed circle segment still needs a (degenerate) quad so
			// callers never receive nil; the seam-joining pass treats it as a
			// point and neighboring segments keep the ring closed.
			return &fourcorners{x1, y1, x1, y1, x1, y1, x1, y1}
		}
		c.DrawCircle(x1, y1, t1/2)
		return nil
	}

	a := lineAngle(x1, y1, x2, y2)
	dx1, dy1 := destination(x1, y1, a-math.Pi/2, t1/2)
	dx2, dy2 := destination(x1, y1, a+math.Pi/2, t1/2)
	dx3, dy3 := destination(x2, y2, a+math.Pi/2, t2/2)
	dx4, dy4 := destination(x2, y2, a-math.Pi/2, t2/2)
	if circleSegment {
		return &fourcorners{dx1, dy1, dx2, dy2, dx3, dy3, dx4, dy4}
	}
	const cubicCorner = 1.0 / 3 * 2 //0.552284749831
	if cap1 && t1 < 2 {
		cap1 = false
	}
	if cap2 && t2 < 2 {
		cap2 = false
	}
	c.MoveTo(dx1, dy1)
	if cap1 {
		ax1, ay1 := destination(dx1, dy1, a-math.Pi*2, t1*cubicCorner)
		ax2, ay2 := destination(dx2, dy2, a-math.Pi*2, t1*cubicCorner)
		c.CubicTo(ax1, ay1, ax2, ay2, dx2, dy2)
	} else {
		c.LineTo(dx2, dy2)
	}
	c.LineTo(dx3, dy3)
	if cap2 {
		ax1, ay1 := destination(dx3, dy3, a-math.Pi*2, -t2*cubicCorner)
		ax2, ay2 := destination(dx4, dy4, a-math.Pi*2, -t2*cubicCorner)
		c.CubicTo(ax1, ay1, ax2, ay2, dx4, dy4)
	} else {
		c.LineTo(dx4, dy4)
	}
	c.LineTo(dx1, dy1)
	c.ClosePath()
	return nil
}
func onscreen(w, h float64, x1, y1, x2, y2 float64) bool {
	amin := [2]float64{0, 0}
	amax := [2]float64{w, h}
	var bmin [2]float64
	var bmax [2]float64
	if x1 < x2 {
		bmin[0], bmax[0] = x1, x2
	} else {
		bmin[0], bmax[0] = x2, x1
	}
	if y1 < y2 {
		bmin[1], bmax[1] = y1, y2
	} else {
		bmin[1], bmax[1] = y2, y1
	}
	for i := 0; i < len(amin); i++ {
		if !(bmin[i] <= amax[i] && bmax[i] >= amin[i]) {
			return false
		}
	}
	return true
}

func (p *Pinhole) LoadObj(r io.Reader) error {
	data, err := ioutil.ReadAll(r)
	if err != nil {
		return err
	}
	var verts [][3]float64
	var faces [][][3]float64
	for ln, line := range strings.Split(string(data), "\n") {
		for {
			nline := strings.Replace(line, "  ", " ", -1)
			if len(nline) < len(line) {
				line = nline
				continue
			}
			break
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "v ") {
			parts := strings.Split(line[2:], " ")
			if len(parts) >= 3 {
				verts = append(verts, [3]float64{})
				for j := 0; j < 3; j++ {
					if verts[len(verts)-1][j], err = strconv.ParseFloat(parts[j], 64); err != nil {
						return fmt.Errorf("line %d: %s", ln+1, err.Error())
					}
				}
			}
		} else if strings.HasPrefix(line, "f ") {
			parts := strings.Split(line[2:], " ")
			if len(parts) >= 3 {
				faces = append(faces, [][3]float64{})
				for _, part := range parts {
					part = strings.Split(part, "/")[0]
					idx, err := strconv.ParseUint(part, 10, 64)
					if err != nil {
						return fmt.Errorf("line %d: %s", ln+1, err.Error())
					}
					if int(idx) > len(verts) {
						return fmt.Errorf("line %d: invalid vert index: %d", ln+1, idx)
					}
					faces[len(faces)-1] = append(faces[len(faces)-1], verts[idx-1])
				}
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, face := range faces {
		var fx, fy, fz float64
		var lx, ly, lz float64
		var i int
		for _, fvert := range face {
			if i == 0 {
				fx, fy, fz = fvert[0], fvert[1], fvert[2]
			} else {
				p.drawLine(lx, ly, lz, fvert[0], fvert[1], fvert[2])
			}
			lx, ly, lz = fvert[0], fvert[1], fvert[2]
			i++
		}
		if i > 1 {
			p.drawLine(lx, ly, lz, fx, fy, fz)
		}
	}
	return nil
}

// SavePNG renders the scene and writes it to path atomically: the image is
// encoded into a temporary file in the same directory and renamed into place
// only after a successful encode. A failure therefore never leaves a truncated
// target file and never leaves the scene in a state that cannot be rendered
// again.
func (p *Pinhole) SavePNG(path string, width, height int, opts *ImageOptions) error {
	img := p.Image(width, height, opts)

	dir := filepath.Dir(path)
	base := filepath.Base(path)
	tmp, err := os.CreateTemp(dir, base+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := png.Encode(tmp, img); err != nil {
		cleanup()
		return err
	}
	// Close before renaming; on Windows an open handle cannot be moved.
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// projectPoint projects a 3d point cartesian point to 2d screen coords.
//
//	Origin is the center
//	X is left/right
//	Y is down/up
//	Z is near/far, the 0 position is focal distance away from lens.
func projectPoint(
	x, y, z float64, // 3d point to project
	w, h, f float64, // width, height, focal
	scale float64, // scale
) (px, py float64) { // projected point
	x, y, z = x*scale*f, y*scale*f, z*scale*f
	zz := z + f
	if zz == 0 {
		zz = math.SmallestNonzeroFloat64
	}
	px = x*(f/zz) + w/2
	py = y*(f/zz) - h/2
	py *= -1
	return
}

func lineWidthAtZ(z float64, f float64) float64 {
	return ((z*-1 + 1) / 2) * f * 0.04
}

func lineAngle(x1, y1, x2, y2 float64) float64 {
	return math.Atan2(y1-y2, x1-x2)
}

func destination(x, y, angle, distance float64) (dx, dy float64) {
	dx = x + math.Cos(angle)*distance
	dy = y + math.Sin(angle)*distance
	return
}

// https://www.siggraph.org/education/materials/HyperGraph/modeling/mod_tran/3drota.htm
func rotate(x, y, z float64, q float64, which int) (dx, dy, dz float64) {
	switch which {
	case 0: // x
		dy = y*math.Cos(q) - z*math.Sin(q)
		dz = y*math.Sin(q) + z*math.Cos(q)
		dx = x
	case 1: // y
		dz = z*math.Cos(q) - x*math.Sin(q)
		dx = z*math.Sin(q) + x*math.Cos(q)
		dy = y
	case 2: // z
		dx = x*math.Cos(q) - y*math.Sin(q)
		dy = x*math.Sin(q) + y*math.Cos(q)
		dz = z
	}
	return
}

type capItem struct {
	point [3]float64
}

func (a *capItem) Less(v btree.Item) bool {
	b := v.(*capItem)
	for i := 2; i >= 0; i-- {
		if a.point[i] < b.point[i] {
			return true
		}
		if a.point[i] > b.point[i] {
			return false
		}
	}
	return false
}

// really lazy structure.
type capTree struct {
	tr *btree.BTree
}

func newCapTree() *capTree {
	return &capTree{
		tr: btree.New(9),
	}
}

func (tr *capTree) insert(x, y, z float64) bool {
	if tr.has(x, y, z) {
		return false
	}
	tr.tr.ReplaceOrInsert(&capItem{point: [3]float64{x, y, z}})
	return true
}

func (tr *capTree) has(x, y, z float64) bool {
	return tr.tr.Has(&capItem{point: [3]float64{x, y, z}})
}
