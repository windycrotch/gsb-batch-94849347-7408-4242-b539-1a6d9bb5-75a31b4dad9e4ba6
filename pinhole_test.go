package pinhole

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- helpers ---------------------------------------------------------------

func pngBytes(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func snapGeometry(p *Pinhole) []line {
	out := make([]line, len(p.lines))
	for i, l := range p.lines {
		out[i] = *l
	}
	return out
}

func geomEqual(a, b []line) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.x1 != y.x1 || x.y1 != y.y1 || x.z1 != y.z1 ||
			x.x2 != y.x2 || x.y2 != y.y2 || x.z2 != y.z2 ||
			x.scale != y.scale || x.str != y.str || x.circle != y.circle ||
			x.nocaps != y.nocaps {
			return false
		}
	}
	return true
}

func demoScene() *Pinhole {
	p := New()
	p.DrawCube(-0.3, -0.3, -0.3, 0.3, 0.3, 0.3)
	p.DrawCircle(0, 0.5, 0, 0.15)
	p.DrawDot(-0.5, -0.5, 0, 0.05)
	p.DrawString(0.5, 0.5, 0, "hello")
	p.DrawLine(-0.8, 0.2, 0.1, 0.8, -0.2, -0.1)
	return p
}

// ---- repeated rendering ----------------------------------------------------

func TestRepeatRenderIsDeterministic(t *testing.T) {
	p := demoScene()
	first := pngBytes(t, p.Image(400, 400, nil))
	for i := 0; i < 5; i++ {
		if got := pngBytes(t, p.Image(400, 400, nil)); !bytes.Equal(got, first) {
			t.Fatalf("render %d differs from the first render", i+1)
		}
	}
}

func TestRenderDoesNotMutateGeometry(t *testing.T) {
	p := demoScene()
	before := snapGeometry(p)
	p.Image(300, 300, nil)
	p.Image(300, 300, &ImageOptions{BGColor: color.RGBA{10, 20, 30, 255}, LineWidth: 2, Scale: 1.5})
	if after := snapGeometry(p); !geomEqual(before, after) {
		t.Fatalf("Image mutated geometry:\nbefore=%v\nafter =%v", before, after)
	}
}

// Full draw -> render -> transform -> render lifecycle must match the same
// sequence built without any intermediate renders.
func TestRenderTransformLifecycleMatchesControl(t *testing.T) {
	build := func(intermediateRenders bool) []byte {
		p := New()
		p.DrawLine(0, 0, -0.5, 0, 0, -0.6)
		p.DrawLine(0, 0, 0.5, 0, 0, 0.4)
		if intermediateRenders {
			p.Image(120, 120, nil)
		}
		p.Begin()
		p.DrawLine(0, 0, 0.9, 0, 0, 0.8)
		if intermediateRenders {
			p.Image(120, 120, nil) // this used to reorder lines below the Begin marker
		}
		p.Translate(7, 0, 0)
		p.Rotate(0, math.Pi/7, 0)
		p.Scale(1.2, 1.2, 1.2)
		p.End()
		if intermediateRenders {
			p.Image(120, 120, nil)
		}
		return pngBytes(t, p.Image(300, 300, nil))
	}
	if got, want := build(true), build(false); !bytes.Equal(got, want) {
		t.Fatal("intermediate renders changed the result of later block transforms")
	}
}

// Exact regression for the original sort-corrupts-block-scope bug: after a
// render, a shape appended inside a new Begin block that sorts before the
// block marker must still be the only shape transformed.
func TestBlockScopeAfterRender(t *testing.T) {
	p := New()
	p.DrawLine(0, 0, -0.5, 0, 0, -0.6) // near
	p.DrawLine(0, 0, 0.5, 0, 0, 0.4)   // far
	p.Image(100, 100, nil)
	p.Begin()
	p.DrawLine(0, 0, 0.9, 0, 0, 0.8) // new far line: sole member of the block
	p.Image(100, 100, nil)
	p.Translate(7, 0, 0)
	p.End()

	var moved, untouched int
	for _, l := range p.lines {
		switch l.z1 {
		case 0.9:
			moved++
			if l.x1 != 7 {
				t.Fatalf("block line translated to %v, want 7", l.x1)
			}
		case -0.5, 0.5:
			untouched++
			if l.x1 != 0 {
				t.Fatalf("line outside block was moved (x=%v, z=%v)", l.x1, l.z1)
			}
		}
	}
	if moved != 1 || untouched != 2 {
		t.Fatalf("scope wrong: moved=%d untouched=%d", moved, untouched)
	}
}

// ---- Begin/End pairing -----------------------------------------------------

func TestNestedBlocks(t *testing.T) {
	p := New()
	p.DrawLine(0, 0, 0, 1, 0, 0) // index 0, never in a block
	p.Begin()
	p.DrawLine(0, 0, 0, 0, 1, 0) // index 1, outer block
	p.Begin()
	p.DrawLine(0, 0, 0, 0, 0, 1) // index 2, inner block
	p.Translate(10, 0, 0)        // index 2 only
	p.End()
	p.Translate(0, 10, 0) // indices 1 and 2
	p.End()

	want := [][2][3]float64{
		{{0, 0, 0}, {1, 0, 0}},
		{{0, 10, 0}, {0, 11, 0}},
		{{10, 10, 0}, {10, 10, 1}},
	}
	for i, l := range p.lines {
		g := [2][3]float64{{l.x1, l.y1, l.z1}, {l.x2, l.y2, l.z2}}
		if g != want[i] {
			t.Fatalf("line %d = %v, want %v", i, g, want[i])
		}
	}
}

func TestUnmatchedEndIsNoOp(t *testing.T) {
	p := New()
	p.DrawLine(0, 0, 0, 1, 0, 0)
	p.End() // unmatched: must be ignored, not crash or corrupt the stack
	p.End() // still unmatched
	p.Begin()
	p.DrawLine(0, 0, 0, 0, 1, 0)
	p.Translate(5, 0, 0)
	p.End()
	p.End() // unmatched again

	for i, l := range p.lines {
		wantX := 0.0
		if i == 1 {
			wantX = 5
		}
		if l.x1 != wantX {
			t.Fatalf("line %d x1=%v, want %v", i, l.x1, wantX)
		}
	}
	if len(p.stack) != 0 {
		t.Fatalf("stack not drained: %v", p.stack)
	}

	// A transform with no open block must still apply to every shape.
	p.Translate(0, 0, 3)
	for _, l := range p.lines {
		if l.z1 != 3 {
			t.Fatalf("global transform skipped a line: z1=%v", l.z1)
		}
	}
}

func TestClosedBlockShapesNotReSwept(t *testing.T) {
	p := New()
	p.Begin()
	p.DrawLine(0, 0, 0, 1, 0, 0)
	p.End()
	p.DrawLine(0, 0, 0, 0, 1, 0)
	// No block open: transform applies globally, but a fresh Begin afterwards
	// must start from the current length and never reach finished blocks.
	p.Begin()
	p.DrawLine(0, 0, 0, 0, 0, 1)
	p.Translate(9, 0, 0)
	p.End()
	if p.lines[0].x1 != 0 || p.lines[1].x1 != 0 || p.lines[2].x1 != 9 {
		t.Fatalf("finished block shapes got swept: %v %v %v",
			p.lines[0].x1, p.lines[1].x1, p.lines[2].x1)
	}
}

// ---- circles ---------------------------------------------------------------

func TestCircleChainIsClosed(t *testing.T) {
	p := New()
	p.DrawCircle(0.2, -0.3, 0.1, 0.4)
	if len(p.lines) != circleSteps {
		t.Fatalf("circle has %d segments, want %d", len(p.lines), circleSteps)
	}
	first := p.lines[0]
	if first.cfirst != first {
		t.Fatal("first segment is not the circle head")
	}
	// Walk the chain; every segment belongs to the same circle and the last
	// one returns to the first point (geometrically closed seam).
	var last *line
	seg := first
	count := 0
	for seg != nil {
		if seg.cfirst != first {
			t.Fatal("segment points at a different circle head")
		}
		last = seg
		count++
		seg = seg.cnext
	}
	if count != circleSteps {
		t.Fatalf("chain length %d, want %d", count, circleSteps)
	}
	if last.x2 != first.x1 || last.y2 != first.y1 || last.z2 != first.z1 {
		t.Fatalf("seam open: last endpoint (%v,%v,%v) != first start (%v,%v,%v)",
			last.x2, last.y2, last.z2, first.x1, first.y1, first.z1)
	}
}

func TestCircleSurvivesRepeatedRenders(t *testing.T) {
	p := New()
	p.DrawCircle(0, 0, 0, 0.4)
	p.DrawCircle(0.3, 0.3, 0.2, 0.1)
	first := pngBytes(t, p.Image(300, 300, nil))
	for i := 0; i < 4; i++ {
		if got := pngBytes(t, p.Image(300, 300, nil)); !bytes.Equal(got, first) {
			t.Fatalf("circle render %d differs from the first", i+1)
		}
	}
	// Rendering must leave no per-segment projection state behind on geometry.
	for _, l := range p.lines {
		if l.cnext != nil && l.cfirst == nil {
			t.Fatal("circle linkage corrupted after render")
		}
	}
}

func TestDegenerateCircleDoesNotPanic(t *testing.T) {
	cases := []struct {
		name       string
		x, y, z, r float64
		w, h       int
	}{
		{"zero-radius", 0, 0, 0, 0, 200, 200},
		{"behind-camera", 0, 0, -200, 0.1, 200, 200},
		{"tiny-image", 0, 0, 0, 0.3, 2, 2},
		{"far-offscreen", 50, 50, 0, 0.1, 200, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("render panicked: %v", r)
				}
			}()
			p := New()
			p.DrawCircle(tc.x, tc.y, tc.z, tc.r)
			if img := p.Image(tc.w, tc.h, nil); img == nil {
				t.Fatal("nil image")
			}
			// The scene must remain usable after the degenerate render.
			p.DrawCircle(0, 0, 0, 0.2)
			if img := p.Image(tc.w, tc.h, nil); img == nil {
				t.Fatal("scene unusable after degenerate render")
			}
		})
	}
}

func TestTextScalesWithGeometry(t *testing.T) {
	small := New()
	small.Begin()
	small.DrawString(0, 0, 0, "X")
	small.Scale(1, 1, 1)
	small.End()

	big := New()
	big.Begin()
	big.DrawString(0, 0, 0, "X")
	big.Scale(3, 3, 3)
	big.End()

	if small.lines[0].scale == big.lines[0].scale {
		t.Fatal("text scale factor did not respond to Scale")
	}
	// Both must render deterministically across repeated calls.
	a := pngBytes(t, big.Image(200, 200, nil))
	b := pngBytes(t, big.Image(200, 200, nil))
	if !bytes.Equal(a, b) {
		t.Fatal("scaled text render is nondeterministic")
	}
}

// ---- concurrency -----------------------------------------------------------

func TestConcurrentRendersAreIndependent(t *testing.T) {
	p := demoScene()
	for i := 0; i < 12; i++ {
		p.DrawCircle(float64(i)*0.05-0.3, 0.3, 0, 0.03)
	}
	want := pngBytes(t, p.Image(350, 350, nil))

	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for g := 0; g < n; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 3; k++ {
				if got := pngBytes(t, p.Image(350, 350, nil)); !bytes.Equal(got, want) {
					errs <- errMismatch{}
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

type errMismatch struct{}

func (errMismatch) Error() string { return "concurrent render produced a different image" }

func TestConcurrentImageAndSavePNG(t *testing.T) {
	p := demoScene()
	dir := t.TempDir()
	const n = 12
	var wg sync.WaitGroup
	for g := 0; g < n; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			if g%2 == 0 {
				// Each writer uses its own path so writers never contend over
				// the same destination; the point of the test is concurrent
				// reads against renders, not filesystem replacement races.
				path := filepath.Join(dir, "out-"+strconv.Itoa(g)+".png")
				if err := p.SavePNG(path, 300, 300, nil); err != nil {
					t.Errorf("SavePNG: %v", err)
					return
				}
				f, err := os.Open(path)
				if err != nil {
					t.Errorf("open output: %v", err)
					return
				}
				defer f.Close()
				if _, err := png.Decode(f); err != nil {
					t.Errorf("output is not a valid PNG: %v", err)
				}
			} else {
				p.Image(300, 300, nil)
			}
		}(g)
	}
	wg.Wait()
}

func TestConcurrentRenderAndMutation(t *testing.T) {
	p := demoScene()
	const n = 8
	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Mutators hammer every geometry-changing entry point.
	for g := 0; g < n/2; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				p.Begin()
				p.DrawLine(0, 0, 0, float64(g)*0.01, 0.1, 0)
				p.Rotate(0.01, 0.02, 0.0)
				p.Translate(0.001, 0, 0)
				p.Scale(1.001, 1.001, 1.001)
				p.Colorize(color.RGBA{uint8(g * 30), 0, 0, 255})
				p.End()
			}
		}(g)
	}
	// Renderers must never race or panic; every image is a complete frame.
	for g := 0; g < n/2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				img := p.Image(180, 180, nil)
				if img == nil || img.Bounds().Empty() {
					t.Error("render returned an empty image during concurrent mutation")
					return
				}
			}
		}()
	}
	// Let the chaos run briefly, then stop and wait.
	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// Every render observed while a scene toggles between two known geometries
// must equal exactly one of the two state snapshots.
func TestRendersSeeConsistentSnapshots(t *testing.T) {
	base := func(offset float64) *Pinhole {
		p := New()
		p.DrawCube(-0.2, -0.2, -0.2, 0.2, 0.2, 0.2)
		p.Translate(offset, 0, 0)
		return p
	}
	stateA := pngBytes(t, base(0).Image(200, 200, nil))
	stateB := pngBytes(t, base(5).Image(200, 200, nil))

	p := base(0)
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		toggle := 0.0
		for {
			select {
			case <-stop:
				return
			default:
			}
			p.Translate(5-2*toggle, 0, 0)
			toggle = 5 - toggle
		}
	}()
	for g := 0; g < n; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 20; k++ {
				select {
				case <-stop:
					return
				default:
				}
				got := pngBytes(t, p.Image(200, 200, nil))
				if !bytes.Equal(got, stateA) && !bytes.Equal(got, stateB) {
					errs <- errMismatch{}
					return
				}
			}
		}()
	}
	select {
	case err := <-errs:
		close(stop)
		wg.Wait()
		t.Fatal(err)
	default:
	}
	time.Sleep(100 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// ---- SavePNG ---------------------------------------------------------------

func TestSavePNGSuccess(t *testing.T) {
	p := demoScene()
	path := filepath.Join(t.TempDir(), "scene.png")
	if err := p.SavePNG(path, 320, 240, nil); err != nil {
		t.Fatalf("SavePNG: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 320 || b.Dy() != 240 {
		t.Fatalf("size = %dx%d", b.Dx(), b.Dy())
	}
	// No temp files left behind.
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp file not cleaned up: %s", e.Name())
		}
	}
	// Scene remains renderable and unchanged.
	if got, want := pngBytes(t, p.Image(320, 240, nil)), pngBytes(t, img); !bytes.Equal(got, want) {
		t.Fatal("scene changed after SavePNG")
	}
}

func TestSavePNGFailureDoesNotTruncateOrBreakScene(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep.png")
	original := []byte("PREEXISTING-CONTENT-DO-NOT-TOUCH")
	if err := os.WriteFile(keep, original, 0o644); err != nil {
		t.Fatal(err)
	}

	p := demoScene()
	before := pngBytes(t, p.Image(200, 200, nil))

	// Parent directory does not exist: CreateTemp fails, nothing must be
	// created and the existing unrelated file must be untouched.
	badPath := filepath.Join(dir, "no-such-dir", "x.png")
	if err := p.SavePNG(badPath, 200, 200, nil); err == nil {
		t.Fatal("expected error for nonexistent directory, got nil")
	}
	if got, err := os.ReadFile(keep); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("existing file modified: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "no-such-dir")); !os.IsNotExist(err) {
		t.Fatalf("missing directory got created: %v", err)
	}

	// A regular file standing in for the target directory also fails cleanly.
	fileAsDir := filepath.Join(keep, "x.png")
	if err := p.SavePNG(fileAsDir, 200, 200, nil); err == nil {
		t.Fatal("expected error when target parent is a file, got nil")
	}

	// The object must still render identically and a subsequent valid save
	// must succeed.
	if got := pngBytes(t, p.Image(200, 200, nil)); !bytes.Equal(got, before) {
		t.Fatal("scene geometry changed after failed SavePNG")
	}
	retry := filepath.Join(dir, "retry.png")
	if err := p.SavePNG(retry, 200, 200, nil); err != nil {
		t.Fatalf("retry SavePNG: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp file leaked after failure: %s", e.Name())
		}
	}
}
