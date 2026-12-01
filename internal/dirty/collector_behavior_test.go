package dirty

import (
	"testing"

	"github.com/gogpu/ui/event"
	"github.com/gogpu/ui/geometry"
	"github.com/gogpu/ui/widget"
)

// offsetViewportWidget is a ScrollView-like viewport whose screen origin can
// differ from (0,0), so clipping tests can prove regions are clipped in real
// screen coordinates rather than coincidentally passing at the origin.
type offsetViewportWidget struct {
	widget.WidgetBase
	origin geometry.Point
	kids   []widget.Widget
}

func newOffsetViewportWidget(origin geometry.Point, w, h float32, children ...widget.Widget) *offsetViewportWidget {
	vp := &offsetViewportWidget{origin: origin, kids: children}
	vp.SetVisible(true)
	vp.SetEnabled(true)
	vp.SetBounds(geometry.NewRect(0, 0, w, h))
	vp.SetScreenOrigin(origin)
	return vp
}

func (w *offsetViewportWidget) Layout(_ widget.Context, c geometry.Constraints) geometry.Size {
	return c.Constrain(w.Bounds().Size())
}

func (w *offsetViewportWidget) Draw(_ widget.Context, _ widget.Canvas) {}

func (w *offsetViewportWidget) Event(_ widget.Context, _ event.Event) bool { return false }

func (w *offsetViewportWidget) Children() []widget.Widget { return w.kids }

func (w *offsetViewportWidget) IsViewportClip() bool { return true }

func (w *offsetViewportWidget) ScreenBounds() geometry.Rect {
	return geometry.NewRect(w.origin.X, w.origin.Y, w.Bounds().Width(), w.Bounds().Height())
}

// collectAndFinalize runs a full frame over a synthetic widget tree:
// Reset → Collect → Finalize. No real window or GPU is involved.
func collectAndFinalize(t *testing.T, tr *Tracker, root widget.Widget, viewport geometry.Rect) []Region {
	t.Helper()
	tr.Reset()
	NewCollector(tr).Collect(root)
	tr.Finalize(viewport)
	return tr.DirtyRegions()
}

// TestCollector_LeafDirtyThroughCleanIntermediate is the leaf-priority
// regression: parent dirty, intermediate child clean, grandchild dirty.
// hasDirtyChild-only logic would report the parent's large card rect; the
// correct result is just the grandchild's small leaf rect.
func TestCollector_LeafDirtyThroughCleanIntermediate(t *testing.T) {
	parent := newTestWidget(0, 0, 800, 600)
	parent.SetNeedsRedraw(true) // propagation marks ancestors dirty

	mid := newTestWidget(20, 20, 760, 400)
	mid.ClearRedraw() // intermediate container itself is clean
	parent.AddChild(mid)
	mid.SetParent(parent)

	leaf := newTestWidget(40, 40, 60, 24)
	leaf.SetNeedsRedraw(true)
	mid.AddChild(leaf)
	leaf.SetParent(mid)

	tr := NewTracker()
	collectAndFinalize(t, tr, parent, windowRect)

	regions := tr.DirtyRegions()
	if len(regions) != 1 {
		t.Fatalf("region count = %d, want 1 leaf region", len(regions))
	}
	want := geometry.NewRect(40, 40, 60, 24)
	if regions[0].Bounds != want {
		t.Errorf("region = %v, want leaf rect %v (parent card must not be reported)",
			regions[0].Bounds, want)
	}
}

// TestCollector_LeafDirty_MultipleBranches verifies leaf priority when a dirty
// parent has several subtrees but only one contains a dirty descendant: the
// parent's own rect is suppressed and only the leaf is reported.
func TestCollector_LeafDirty_MultipleBranches(t *testing.T) {
	root := newTestWidget(0, 0, 800, 600)
	root.SetNeedsRedraw(true)

	cleanBranch := newTestWidget(0, 0, 100, 100)
	cleanBranch.ClearRedraw()
	root.AddChild(cleanBranch)
	cleanBranch.SetParent(root)

	dirtyBranch := newTestWidget(200, 0, 100, 100)
	dirtyBranch.ClearRedraw()
	root.AddChild(dirtyBranch)
	dirtyBranch.SetParent(root)

	leaf := newTestWidget(210, 10, 40, 20)
	leaf.SetNeedsRedraw(true)
	dirtyBranch.AddChild(leaf)
	leaf.SetParent(dirtyBranch)

	tr := NewTracker()
	collectAndFinalize(t, tr, root, windowRect)

	regions := tr.DirtyRegions()
	if len(regions) != 1 {
		t.Fatalf("region count = %d, want 1", len(regions))
	}
	want := geometry.NewRect(210, 10, 40, 20)
	if regions[0].Bounds != want {
		t.Errorf("region = %v, want only leaf %v", regions[0].Bounds, want)
	}
}

// TestCollector_ViewportClipsContentStrictly verifies that dirty scroll
// content larger than (and offset from) the viewport produces a region that
// is the exact intersection with the viewport — nothing outside it.
func TestCollector_ViewportClipsContentStrictly(t *testing.T) {
	origin := geometry.Pt(100, 100)
	viewport := geometry.NewRect(origin.X, origin.Y, 300, 300)

	// Content spans far beyond the viewport on every side. Its screen origin
	// is stamped at the viewport origin (like StampScreenOrigin during draw),
	// while its local bounds describe the full scrollable extent.
	content := &testWidget{}
	content.SetVisible(true)
	content.SetEnabled(true)
	content.SetBounds(geometry.NewRect(0, -500, 300, 4000))
	content.SetScreenOrigin(origin)
	content.SetNeedsRedraw(true)
	vp := newOffsetViewportWidget(origin, 300, 300, content)
	vp.ClearRedraw()
	content.SetParent(vp)

	tr := NewTracker()
	regions := collectAndFinalize(t, tr, vp, viewport)

	if len(regions) != 1 {
		t.Fatalf("region count = %d, want 1 clipped region", len(regions))
	}
	got := regions[0].Bounds
	if got != viewport {
		t.Errorf("clipped region = %v, want exact viewport %v", got, viewport)
	}
}

// TestCollector_ViewportClipsPartiallyVisibleChild verifies a leaf widget
// that straddles a viewport edge is clipped to the visible portion only.
func TestCollector_ViewportClipsPartiallyVisibleChild(t *testing.T) {
	origin := geometry.Pt(0, 0)
	viewport := geometry.NewRect(0, 0, 300, 300)

	// Leaf from y=250 to y=350: only y=250..300 is visible.
	leaf := newTestWidget(10, 250, 100, 100)
	leaf.SetNeedsRedraw(true)
	vp := newOffsetViewportWidget(origin, 300, 300, leaf)
	vp.ClearRedraw()
	leaf.SetParent(vp)

	tr := NewTracker()
	regions := collectAndFinalize(t, tr, vp, viewport)

	if len(regions) != 1 {
		t.Fatalf("region count = %d, want 1", len(regions))
	}
	want := geometry.NewRect(10, 250, 100, 50)
	if regions[0].Bounds != want {
		t.Errorf("clipped region = %v, want %v", regions[0].Bounds, want)
	}
}

// TestCollector_ViewportFullyOutsideChildProducesNothing verifies dirty
// content scrolled completely outside the viewport generates no region:
// off-viewport dirt must never enter the dirty set.
func TestCollector_ViewportFullyOutsideChildProducesNothing(t *testing.T) {
	viewport := geometry.NewRect(0, 0, 300, 300)

	leaf := newTestWidget(0, 1000, 100, 100) // entirely below the viewport
	leaf.SetNeedsRedraw(true)
	vp := newOffsetViewportWidget(geometry.Pt(0, 0), 300, 300, leaf)
	vp.ClearRedraw()
	leaf.SetParent(vp)

	tr := NewTracker()
	collectAndFinalize(t, tr, vp, viewport)
	if !tr.IsEmpty() {
		t.Errorf("fully off-viewport dirty widget must produce no region, got %v",
			tr.DirtyRegions())
	}
}

// TestCollector_ViewportClipWithInvisibleSubtree combines viewport clipping
// with the invisible-subtree rule: an invisible child inside the scroll
// content contributes nothing even though it is dirty.
func TestCollector_ViewportClipWithInvisibleSubtree(t *testing.T) {
	viewport := geometry.NewRect(0, 0, 300, 300)

	visibleLeaf := newTestWidget(0, 0, 50, 50)
	visibleLeaf.SetNeedsRedraw(true)

	invis := &invisibleWidget{}
	invis.SetVisible(false)
	invis.SetBounds(geometry.NewRect(0, 0, 200, 200))
	invis.SetScreenOrigin(geometry.Pt(0, 0))
	invis.SetNeedsRedraw(true)
	invisChild := newTestWidget(0, 0, 40, 40)
	invisChild.SetNeedsRedraw(true)
	invis.AddChild(invisChild)
	invisChild.SetParent(invis)

	vp := newOffsetViewportWidget(geometry.Pt(0, 0), 300, 300, visibleLeaf, invis)
	vp.ClearRedraw()
	visibleLeaf.SetParent(vp)
	invis.SetParent(vp)

	tr := NewTracker()
	regions := collectAndFinalize(t, tr, vp, viewport)

	if len(regions) != 1 {
		t.Fatalf("region count = %d, want 1 (visible leaf only)", len(regions))
	}
	if regions[0].Bounds != geometry.NewRect(0, 0, 50, 50) {
		t.Errorf("region = %v, want visible leaf only", regions[0].Bounds)
	}
}

// TestCollector_InvisibleSubtreeSkipped_Deep verifies the invisible rule
// reaches an entire subtree at any depth, while a dirty sibling still reports.
func TestCollector_InvisibleSubtreeSkipped_Deep(t *testing.T) {
	root := newTestWidget(0, 0, 800, 600)
	root.ClearRedraw()

	invis := &invisibleWidget{}
	invis.SetVisible(false)
	invis.SetBounds(geometry.NewRect(0, 0, 200, 200))
	invis.SetScreenOrigin(geometry.Pt(0, 0))
	invis.SetNeedsRedraw(true)

	nested := newTestWidget(10, 10, 50, 50)
	nested.SetNeedsRedraw(true)
	invis.AddChild(nested)
	nested.SetParent(invis)

	visible := newTestWidget(400, 400, 30, 30)
	visible.SetNeedsRedraw(true)

	root.AddChild(invis)
	root.AddChild(visible)
	invis.SetParent(root)
	visible.SetParent(root)

	tr := NewTracker()
	regions := collectAndFinalize(t, tr, root, windowRect)

	if len(regions) != 1 {
		t.Fatalf("region count = %d, want 1 (visible sibling only)", len(regions))
	}
	want := geometry.NewRect(400, 400, 30, 30)
	if regions[0].Bounds != want {
		t.Errorf("region = %v, want %v", regions[0].Bounds, want)
	}
}

// TestCollector_FullFrameFallbackCoversAllCollectedDirt builds a synthetic
// tree with more separate dirty leaves than the threshold allows and verifies
// the frame falls back to one region that contains every collected leaf.
func TestCollector_FullFrameFallbackCoversAllCollectedDirt(t *testing.T) {
	const maxRegions = 3
	tr := NewTrackerWithOptions(WithMaxRegions(maxRegions))

	root := newTestWidget(0, 0, 800, 600)
	root.ClearRedraw()

	// Five far-apart dirty leaves: none merge, count exceeds the threshold.
	var leafRects []geometry.Rect
	for i := 0; i < 5; i++ {
		r := geometry.NewRect(float32(i*150), 500, 20, 20)
		leafRects = append(leafRects, r)
		leaf := newTestWidget(r.Min.X, r.Min.Y, r.Width(), r.Height())
		leaf.SetNeedsRedraw(true)
		root.AddChild(leaf)
		leaf.SetParent(root)
	}

	regions := collectAndFinalize(t, tr, root, windowRect)

	if !tr.IsFullRepaint() {
		t.Fatal("expected full-window fallback when dirty leaves exceed threshold")
	}
	if len(regions) != 1 {
		t.Fatalf("region count = %d, want 1 fallback region", len(regions))
	}
	if !regions[0].Bounds.ContainsRect(windowRect) {
		t.Errorf("fallback %v must contain viewport %v", regions[0].Bounds, windowRect)
	}
	assertCovered(t, leafRects, regions)
}

// TestCollector_AppendedDirtAfterFallbackIsCovered models collection that
// triggers the threshold fallback, followed by another widget marking itself
// dirty in the same frame. The appended rect must remain covered.
func TestCollector_AppendedDirtAfterFallbackIsCovered(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(2))

	root := newTestWidget(0, 0, 800, 600)
	root.ClearRedraw()
	for i := 0; i < 3; i++ {
		leaf := newTestWidget(float32(i*200), 0, 20, 20)
		leaf.SetNeedsRedraw(true)
		root.AddChild(leaf)
		leaf.SetParent(root)
	}

	tr.Reset()
	NewCollector(tr).Collect(root)
	tr.Finalize(windowRect)
	if !tr.IsFullRepaint() {
		t.Fatal("expected fallback after collection")
	}

	late := geometry.NewRect(700, 550, 80, 80)
	tr.MarkDirty(late)

	regions := tr.DirtyRegions()
	if len(regions) != 1 {
		t.Fatalf("region count = %d, want 1", len(regions))
	}
	if !regions[0].Bounds.ContainsRect(late) {
		t.Errorf("appended dirt %v not covered by fallback %v", late, regions[0].Bounds)
	}
}

// TestCollector_CrossFrameResetNoResidue runs two frames through the same
// tracker: a dirty frame followed by Reset + an all-clean frame. The second
// frame must report zero regions and must not inherit fallback state.
func TestCollector_CrossFrameResetNoResidue(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(2))

	root := newTestWidget(0, 0, 800, 600)
	leaf := newTestWidget(10, 10, 20, 20)
	root.AddChild(leaf)
	leaf.SetParent(root)

	// Frame 1: enough dirt to trigger fallback.
	for i := 0; i < 3; i++ {
		other := newTestWidget(float32(i*200), 300, 20, 20)
		other.SetNeedsRedraw(true)
		root.AddChild(other)
		other.SetParent(root)
	}
	collectAndFinalize(t, tr, root, windowRect)
	if !tr.IsFullRepaint() {
		t.Fatal("frame 1 should have fallen back")
	}

	// Clear redraw flags like the framework does after painting.
	widget.ClearRedrawInTree(root)

	// Frame 2: reset then collect a clean tree.
	tr.Reset()
	NewCollector(tr).Collect(root)
	tr.Finalize(windowRect)

	if !tr.IsEmpty() {
		t.Errorf("clean frame must have no regions, got %v", tr.DirtyRegions())
	}
	if tr.IsFullRepaint() {
		t.Error("fallback state must not survive into frame 2")
	}
}

// TestCollector_ContainmentInvariantAcrossTree is a property-style check over
// a mixed tree (nested containers, viewport, invisible branches): every
// visible dirty leaf's clipped screen rect must be contained in a final
// region, while no final region may extend outside the viewport.
func TestCollector_ContainmentInvariantAcrossTree(t *testing.T) {
	viewport := geometry.NewRect(0, 0, 400, 400)

	root := newTestWidget(0, 0, 400, 400)
	root.ClearRedraw()

	// Dirty leaf fully inside the viewport.
	inside := newTestWidget(10, 10, 40, 40)
	inside.SetNeedsRedraw(true)
	root.AddChild(inside)
	inside.SetParent(root)

	// Invisible dirty subtree: must contribute nothing.
	invis := &invisibleWidget{}
	invis.SetVisible(false)
	invis.SetBounds(geometry.NewRect(0, 0, 100, 100))
	invis.SetScreenOrigin(geometry.Pt(0, 0))
	invis.SetNeedsRedraw(true)
	root.AddChild(invis)
	invis.SetParent(root)

	// Viewport with tall scroll content: only the clipped portion is valid.
	// Screen origin (200,0) with local origin (0,0) mirrors a scrolled child
	// whose stamp uses the viewport's screen-space origin.
	content := &testWidget{}
	content.SetVisible(true)
	content.SetEnabled(true)
	content.SetBounds(geometry.NewRect(0, 0, 100, 5000))
	content.SetScreenOrigin(geometry.Pt(200, 0))
	content.SetNeedsRedraw(true)
	scroll := newOffsetViewportWidget(geometry.Pt(200, 0), 100, 200, content)
	scroll.ClearRedraw()
	root.AddChild(scroll)
	scroll.SetParent(root)
	content.SetParent(scroll)

	tr := NewTracker()
	regions := collectAndFinalize(t, tr, root, viewport)

	// Every reported region must lie within the viewport.
	for _, r := range regions {
		if !viewport.ContainsRect(r.Bounds) {
			t.Errorf("region %v extends outside viewport %v", r.Bounds, viewport)
		}
	}

	// The fully-inside leaf must be covered.
	assertCovered(t, []geometry.Rect{geometry.NewRect(10, 10, 40, 40)}, regions)

	// The clipped scroll content (intersection with the viewport) must be covered.
	clippedContent := geometry.NewRect(200, 0, 100, 200)
	assertCovered(t, []geometry.Rect{clippedContent}, regions)
}
