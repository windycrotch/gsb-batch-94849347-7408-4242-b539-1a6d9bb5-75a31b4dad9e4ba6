// Package dirty provides dirty region tracking for efficient partial repaints.
//
// The tracker collects rectangular areas of the widget tree that have changed
// and need repainting. It supports region merging to reduce the number of
// draw calls, and a full-repaint fallback when too many small regions accumulate.
//
// This is an internal package used by the rendering loop. Widgets mark themselves
// as needing redraw via [widget.WidgetBase.SetNeedsRedraw], and the [Collector]
// walks the tree to populate the tracker before each frame.
package dirty

import (
	"sort"

	"github.com/gogpu/ui/geometry"
)

// defaultMergeGap is the default pixel gap threshold for merging nearby regions.
// Two regions separated by less than this distance are merged into one to reduce
// draw calls at the cost of slightly more overdraw.
const defaultMergeGap float32 = 0

// maxRegionsBeforeFullRepaint is the maximum number of dirty regions before
// the tracker falls back to a single full-viewport repaint. When many small
// regions accumulate, iterating them individually becomes more expensive than
// repainting everything.
const maxRegionsBeforeFullRepaint = 16

// Region represents a rectangular area that needs repainting.
type Region struct {
	Bounds geometry.Rect
}

// Tracker collects and manages dirty regions for a frame.
//
// Usage:
//  1. Call Reset at frame start.
//  2. Walk the widget tree with a Collector, which calls MarkDirty for each
//     widget that needs redraw. Additional MarkDirty calls may interleave.
//  3. Call Finalize with the window viewport: it merges overlapping/nearby
//     regions and falls back to one covering full-window region when too
//     many regions remain.
//  4. Use DirtyRegions to get the list of areas to repaint, or IsEmpty to
//     skip the frame entirely.
type Tracker struct {
	regions  []Region
	mergeGap float32
	maxCount int

	// fullRepaint is true once the frame has fallen back to a full-window
	// repaint (either explicitly via FullRepaint or via Finalize when the
	// region count exceeded maxCount). It is frame-scoped state and is
	// cleared by Reset so a fallback never leaks into the next frame.
	fullRepaint bool
}

// NewTracker creates a new dirty region tracker with default settings.
func NewTracker() *Tracker {
	return &Tracker{
		mergeGap: defaultMergeGap,
		maxCount: maxRegionsBeforeFullRepaint,
	}
}

// TrackerOption configures a Tracker.
type TrackerOption func(*Tracker)

// WithMergeGap sets the pixel gap threshold for merging nearby regions.
// Two regions separated by less than gap pixels are merged into their union.
func WithMergeGap(gap float32) TrackerOption {
	return func(t *Tracker) {
		if gap >= 0 {
			t.mergeGap = gap
		}
	}
}

// WithMaxRegions sets the maximum number of dirty regions before falling
// back to a full-viewport repaint.
func WithMaxRegions(n int) TrackerOption {
	return func(t *Tracker) {
		if n > 0 {
			t.maxCount = n
		}
	}
}

// NewTrackerWithOptions creates a new dirty region tracker with custom settings.
func NewTrackerWithOptions(opts ...TrackerOption) *Tracker {
	t := NewTracker()
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// MarkDirty adds a rectangular area as dirty (needs repaint).
// Empty rectangles are ignored.
//
// If the frame has already fallen back to a full-window repaint
// (see [Tracker.FullRepaint]/[Tracker.Finalize]), the bounds are folded into
// the single full-repaint region instead of starting a new region. This keeps
// the containment invariant: every area marked dirty during a frame is
// contained in some region returned by [Tracker.DirtyRegions].
func (t *Tracker) MarkDirty(bounds geometry.Rect) {
	if bounds.IsEmpty() {
		return
	}
	if t.fullRepaint {
		t.growFullRepaint(bounds)
		return
	}
	t.regions = append(t.regions, Region{Bounds: bounds})
}

// Optimize merges overlapping and nearby dirty regions to reduce draw calls.
//
// The algorithm:
//  1. Sort regions by Y then X for spatial locality.
//  2. Repeatedly scan for pairs that overlap or have a gap smaller than the
//     merge threshold, replacing them with their union.
//  3. Repeat until no more merges are possible.
//
// This trades a small amount of overdraw for fewer clip/draw cycles.
func (t *Tracker) Optimize() {
	if len(t.regions) <= 1 {
		return
	}

	// Sort by Y then X for spatial locality.
	sort.Slice(t.regions, func(i, j int) bool {
		if t.regions[i].Bounds.Min.Y != t.regions[j].Bounds.Min.Y {
			return t.regions[i].Bounds.Min.Y < t.regions[j].Bounds.Min.Y
		}
		return t.regions[i].Bounds.Min.X < t.regions[j].Bounds.Min.X
	})

	// Iteratively merge until stable.
	merged := true
	for merged {
		merged = false
		for i := 0; i < len(t.regions); i++ {
			for j := i + 1; j < len(t.regions); j++ {
				if !shouldMerge(t.regions[i].Bounds, t.regions[j].Bounds, t.mergeGap) {
					continue
				}
				t.regions[i].Bounds = t.regions[i].Bounds.Union(t.regions[j].Bounds)
				// Remove j by swapping with last element.
				last := len(t.regions) - 1
				t.regions[j] = t.regions[last]
				t.regions[last] = Region{} // clear for GC
				t.regions = t.regions[:last]
				j-- // re-check this index
				merged = true
			}
		}
	}
}

// DirtyRegions returns the optimized list of regions to repaint.
// The returned slice must not be modified by the caller.
func (t *Tracker) DirtyRegions() []Region {
	return t.regions
}

// Reset clears all dirty regions and any frame-scoped fallback state.
// Call at the start of every frame. After Reset the tracker reports IsEmpty
// until new regions are marked, so a frame with no changes can be skipped.
// Reuses the backing array to reduce allocations across frames.
func (t *Tracker) Reset() {
	t.regions = t.regions[:0]
	t.fullRepaint = false
}

// IsEmpty returns true if no regions are dirty, meaning the frame can be skipped.
func (t *Tracker) IsEmpty() bool {
	return len(t.regions) == 0
}

// IsFullRepaint reports whether this frame has fallen back to a full-window
// repaint. The state is cleared by [Tracker.Reset].
func (t *Tracker) IsFullRepaint() bool {
	return t.fullRepaint
}

// FullRepaint forces a full-window repaint for this frame.
//
// The single resulting region covers viewport and, when called after dirty
// regions have already been collected, the union of those regions as well.
// This is what makes the fallback safe: the full-repaint area cannot be
// smaller than any area marked dirty before the fallback, and later
// MarkDirty calls extend it further.
//
// Subsequent MarkDirty calls do not add separate regions; they enlarge the
// full-repaint region. The fallback state is frame-scoped and cleared by
// [Tracker.Reset].
func (t *Tracker) FullRepaint(viewport geometry.Rect) {
	// Preserve every region collected so far inside the fallback area.
	cover := viewport
	for _, r := range t.regions {
		cover = cover.Union(r.Bounds)
	}
	t.regions = t.regions[:0]
	if cover.IsEmpty() {
		// Nothing to cover: stay out of fallback mode so IsEmpty-driven
		// frame skipping still works.
		t.fullRepaint = false
		return
	}
	t.fullRepaint = true
	t.regions = append(t.regions, Region{Bounds: cover})
}

// growFullRepaint extends the single full-repaint region so it still covers
// bounds. Called from MarkDirty once a frame has fallen back.
func (t *Tracker) growFullRepaint(bounds geometry.Rect) {
	if len(t.regions) == 0 {
		t.regions = append(t.regions, Region{Bounds: bounds})
		return
	}
	t.regions[0].Bounds = t.regions[0].Bounds.Union(bounds)
}

// Finalize performs end-of-collection processing for the frame: it merges
// overlapping/nearby regions and, when the merged count still exceeds the
// configured maximum, falls back to a single full-window repaint.
//
// viewport is the window-visible rectangle. On fallback the single region is
// the union of viewport and every collected region, so it necessarily covers
// all original dirty areas even if they extend past the viewport. Below the
// threshold no fallback happens: the optimized partial regions are returned
// unchanged.
//
// Finalize is idempotent. After a fallback, further MarkDirty calls extend
// the full-repaint region rather than reintroducing small regions.
func (t *Tracker) Finalize(viewport geometry.Rect) {
	if t.fullRepaint {
		// Already in fallback mode this frame: keep the single region but
		// make sure it still covers the requested viewport.
		if !viewport.IsEmpty() {
			t.growFullRepaint(viewport)
		}
		return
	}

	t.Optimize()
	if len(t.regions) > t.maxCount {
		t.FullRepaint(viewport)
	}
}

// Intersects checks if the given bounds intersect any dirty region.
// This is used by widgets during the draw pass to skip rendering
// when their bounds are entirely outside all dirty regions.
func (t *Tracker) Intersects(bounds geometry.Rect) bool {
	for i := range t.regions {
		if t.regions[i].Bounds.Intersects(bounds) {
			return true
		}
	}
	return false
}

// RegionCount returns the current number of dirty regions.
func (t *Tracker) RegionCount() int {
	return len(t.regions)
}

// NeedsFullRepaint returns true if the number of dirty regions exceeds the
// maximum threshold, indicating a full repaint would be more efficient.
func (t *Tracker) NeedsFullRepaint() bool {
	return len(t.regions) > t.maxCount
}

// shouldMerge returns true if two rectangles overlap or are within gap pixels
// of each other. The gap is applied uniformly: if expanding both rects by
// gap/2 causes them to overlap, they should merge.
func shouldMerge(a, b geometry.Rect, gap float32) bool {
	// Expand a by gap and check intersection with b.
	expanded := a.Expand(gap)
	return expanded.Intersects(b)
}
