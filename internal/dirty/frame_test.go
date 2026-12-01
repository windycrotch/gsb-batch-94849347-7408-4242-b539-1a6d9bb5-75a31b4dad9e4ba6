package dirty

import (
	"testing"

	"github.com/gogpu/ui/geometry"
)

// windowRect is the synthetic window/viewport used by the frame tests below.
// The tests never touch a real window or GPU — the tracker only sees rects.
var windowRect = geometry.NewRect(0, 0, 800, 600)

// assertCovered fails unless every original dirty rect is contained in at
// least one of the final regions. This is the central correctness invariant
// of the tracker: merging, clipping and full-repaint fallback must never lose
// visible changes.
func assertCovered(t *testing.T, original []geometry.Rect, final []Region) {
	t.Helper()
	for _, orig := range original {
		covered := false
		for _, r := range final {
			if r.Bounds.ContainsRect(orig) {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("original dirty rect %v is not contained in any final region %v; "+
				"merging/fallback must not lose visible changes", orig, final)
		}
	}
}

// TestFrame_BelowThresholdKeepsPartialRegions verifies the tracker does not
// fall back to a full-window repaint while the merged region count is at or
// below the configured maximum — overdraw must stay minimal.
func TestFrame_BelowThresholdKeepsPartialRegions(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(4))

	original := []geometry.Rect{
		geometry.NewRect(0, 0, 20, 20),
		geometry.NewRect(200, 0, 20, 20),
		geometry.NewRect(400, 0, 20, 20),
	}
	for _, r := range original {
		tr.MarkDirty(r)
	}

	tr.Finalize(windowRect)

	if tr.IsFullRepaint() {
		t.Fatal("3 regions with max=4 must not trigger full-window repaint")
	}
	if tr.RegionCount() != 3 {
		t.Errorf("region count = %d, want 3 partial regions", tr.RegionCount())
	}
	assertCovered(t, original, tr.DirtyRegions())
}

// TestFrame_OverThresholdFallsBackToFullWindow verifies that when merging
// leaves more regions than the threshold allows, the frame falls back to a
// single full-window region, and that region covers every original rect.
func TestFrame_OverThresholdFallsBackToFullWindow(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(3))

	original := []geometry.Rect{
		geometry.NewRect(0, 0, 20, 20),
		geometry.NewRect(100, 0, 20, 20),
		geometry.NewRect(200, 0, 20, 20),
		geometry.NewRect(300, 0, 20, 20),
	}
	for _, r := range original {
		tr.MarkDirty(r)
	}

	tr.Finalize(windowRect)

	if !tr.IsFullRepaint() {
		t.Fatal("4 regions with max=3 must trigger full-window repaint")
	}
	if tr.RegionCount() != 1 {
		t.Fatalf("region count = %d, want exactly 1 full-window region", tr.RegionCount())
	}
	full := tr.DirtyRegions()[0].Bounds
	if !full.ContainsRect(windowRect) {
		t.Errorf("full-repaint region %v must cover the window viewport %v", full, windowRect)
	}
	assertCovered(t, original, tr.DirtyRegions())
}

// TestFrame_FallbackRegionCoversDirtOutsideViewport verifies the fallback
// region is the union of the viewport AND the original dirty regions, so a
// dirty rect extending past the viewport cannot be clipped away by fallback.
func TestFrame_FallbackRegionCoversDirtOutsideViewport(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(1))

	original := []geometry.Rect{
		geometry.NewRect(0, 0, 20, 20),
		geometry.NewRect(700, 500, 400, 400), // extends well beyond the 800x600 window
	}
	for _, r := range original {
		tr.MarkDirty(r)
	}

	tr.Finalize(windowRect)

	if !tr.IsFullRepaint() {
		t.Fatal("expected full-window fallback")
	}
	assertCovered(t, original, tr.DirtyRegions())
}

// TestFrame_AppendedDirtAfterFallbackStillCovered verifies the interleaving
// requirement: dirty rects marked AFTER the frame already fell back must not
// reintroduce small regions or be dropped — they extend the fallback region.
func TestFrame_AppendedDirtAfterFallbackStillCovered(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(2))

	tr.MarkDirty(geometry.NewRect(0, 0, 20, 20))
	tr.MarkDirty(geometry.NewRect(100, 0, 20, 20))
	tr.MarkDirty(geometry.NewRect(200, 0, 20, 20))
	tr.Finalize(windowRect) // 3 > 2 → fallback
	if !tr.IsFullRepaint() {
		t.Fatal("expected fallback after Finalize")
	}

	// A widget marks itself dirty late in the same frame (e.g., during draw).
	late := geometry.NewRect(600, 400, 100, 100)
	tr.MarkDirty(late)

	if tr.RegionCount() != 1 {
		t.Errorf("region count after late MarkDirty = %d, want still 1 fallback region",
			tr.RegionCount())
	}
	if !tr.DirtyRegions()[0].Bounds.ContainsRect(late) {
		t.Errorf("late dirty rect %v not covered by fallback region %v",
			late, tr.DirtyRegions()[0].Bounds)
	}
	if !tr.IsFullRepaint() {
		t.Error("fallback state must persist for the remainder of the frame")
	}

	// A second Finalize (e.g., collection followed by optimization) must stay
	// idempotent and keep full coverage.
	tr.Finalize(windowRect)
	if tr.RegionCount() != 1 || !tr.IsFullRepaint() {
		t.Errorf("re-Finalize must be idempotent, got count=%d full=%v",
			tr.RegionCount(), tr.IsFullRepaint())
	}
}

// TestFrame_ExplicitFullRepaintThenAppendedDirt verifies an explicit
// FullRepaint call followed by more marked dirt keeps everything inside the
// single full-repaint region.
func TestFrame_ExplicitFullRepaintThenAppendedDirt(t *testing.T) {
	tr := NewTracker()
	earlier := geometry.NewRect(50, 50, 30, 30)
	tr.MarkDirty(earlier)

	tr.FullRepaint(windowRect)
	if !tr.IsFullRepaint() {
		t.Fatal("FullRepaint should enter fallback mode")
	}

	late := geometry.NewRect(750, 550, 100, 100) // partially outside viewport
	tr.MarkDirty(late)

	if tr.RegionCount() != 1 {
		t.Fatalf("region count = %d, want 1", tr.RegionCount())
	}
	cover := tr.DirtyRegions()[0].Bounds
	if !cover.ContainsRect(windowRect) {
		t.Errorf("fallback region %v must contain viewport %v", cover, windowRect)
	}
	if !cover.ContainsRect(earlier) || !cover.ContainsRect(late) {
		t.Errorf("fallback region %v must contain earlier %v and late %v dirt",
			cover, earlier, late)
	}
}

// TestFrame_FallbackDoesNotLeakAcrossFrames verifies fallback state is
// frame-scoped: Reset clears both the regions and the fallback flag, so the
// next frame can again use partial dirty regions.
func TestFrame_FallbackDoesNotLeakAcrossFrames(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(2))

	// Frame 1: heavy dirt → fallback.
	for i := 0; i < 5; i++ {
		tr.MarkDirty(geometry.NewRect(float32(i*100), 0, 20, 20))
	}
	tr.Finalize(windowRect)
	if !tr.IsFullRepaint() || tr.RegionCount() != 1 {
		t.Fatalf("frame 1: want single fallback region, got count=%d full=%v",
			tr.RegionCount(), tr.IsFullRepaint())
	}

	// Frame 2 starts with a mandatory Reset.
	tr.Reset()
	if tr.IsFullRepaint() {
		t.Error("fallback state must be cleared by Reset")
	}
	if !tr.IsEmpty() {
		t.Error("no regions may survive Reset")
	}

	// Frame 2: light dirt must produce partial regions again, not a fallback.
	tr.MarkDirty(geometry.NewRect(10, 10, 20, 20))
	tr.Finalize(windowRect)
	if tr.IsFullRepaint() {
		t.Error("frame 2 must not inherit frame 1's fallback")
	}
	if tr.RegionCount() != 1 {
		t.Errorf("frame 2 region count = %d, want 1 partial region", tr.RegionCount())
	}
}

// TestFrame_ResetWithNoNewDirtSkipsFrame verifies that after Reset a frame
// with no newly marked dirt reports IsEmpty and can skip drawing entirely.
func TestFrame_ResetWithNoNewDirtSkipsFrame(t *testing.T) {
	tr := NewTracker()
	tr.MarkDirty(geometry.NewRect(0, 0, 50, 50))
	tr.Finalize(windowRect)
	if tr.IsEmpty() {
		t.Fatal("sanity: frame 1 should have dirt")
	}

	tr.Reset()
	if !tr.IsEmpty() {
		t.Error("frame with no new dirt after Reset must be empty (skippable)")
	}
	// Finalizing an empty frame must stay empty and must not fabricate
	// a fallback region.
	tr.Finalize(windowRect)
	if !tr.IsEmpty() || tr.IsFullRepaint() {
		t.Errorf("empty frame must remain empty, got count=%d full=%v",
			tr.RegionCount(), tr.IsFullRepaint())
	}
}

// TestFrame_CollectThenAppendInterleaving models the real frame sequence
// (collect → append → finalize) and checks the containment invariant on the
// final set of regions below the fallback threshold.
func TestFrame_CollectThenAppendInterleaving(t *testing.T) {
	tr := NewTrackerWithOptions(WithMaxRegions(8))

	first := []geometry.Rect{
		geometry.NewRect(0, 0, 40, 40),
		geometry.NewRect(300, 300, 40, 40),
	}
	for _, r := range first {
		tr.MarkDirty(r)
	}
	// Interleaved extra dirt before finalization.
	appended := []geometry.Rect{
		geometry.NewRect(600, 500, 40, 40),
		geometry.NewRect(30, 30, 20, 20), // overlaps first[0] → merges
	}
	for _, r := range appended {
		tr.MarkDirty(r)
	}

	original := append(append([]geometry.Rect{}, first...), appended...)
	tr.Finalize(windowRect)

	if tr.IsFullRepaint() {
		t.Fatal("below threshold: no full-window fallback expected")
	}
	assertCovered(t, original, tr.DirtyRegions())
}
