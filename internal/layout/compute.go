package layout

import (
	"math"
	"sync/atomic"
)

// Compute lays out the tree under root in the available space, which is
// usually the viewport, and stores every node's [State.Unrounded] layout.
// Nodes whose cache still holds a result for their inputs are not laid out
// again. Call [Round] afterwards to snap the layouts to whole pixels.
//
// The root's margin box is placed at the origin of the initial containing
// block, which has the available size; out-of-flow boxes with no positioned
// ancestor are positioned against it.
func Compute(root Node, available Size[AvailableSpace]) {
	passes.Add(1)
	style := root.Style()
	position := style.Position
	direction := style.Direction

	icb := spacesOpts(available)

	// When the root's layout is served from the cache its layout algorithm
	// does not run, so the hoisted children it recorded on a previous run
	// (including those the root positioning pass below added) are still in
	// place and must not be added again.
	rootIsCached := false

	var layout Layout
	var candidates []oofCandidate
	if position.isOutOfFlow() && icb.Width.Valid && icb.Height.Valid {
		area := Size[float32]{icb.Width.Value, icb.Height.Value}
		// The static position of the root places its margin box at the origin
		// of the initial containing block.
		start, edge := float32(0), edgeStart
		if direction.isRTL() {
			start, edge = area.Width, edgeEnd
		}
		candidate := oofCandidate{
			node:     root,
			position: position,
			staticPosition: Point[axisStaticPosition]{
				X: axisStaticPosition{area: Line[float32]{start, start}, align: staticAlignOf(edge)},
				Y: staticPositionFromEdge(0, edgeStart),
			},
		}
		box := layoutOofBox(candidate, area, Point[float32]{}, direction,
			// The initial containing block is not a scroll container.
			Point[Overflow]{}, nil, func(in *layoutInput) {
				rootIsCached = root.LayoutState().cache.hasFinalFor(in)
			})
		layout, candidates = box.layout, box.surfaced
	} else {
		layout, candidates = computeInFlowRootLayout(root, available, &rootIsCached)
	}

	// The initial containing block is the containing block for fixed boxes,
	// and for absolute boxes with no positioned ancestor.
	if len(candidates) == 0 {
		return
	}
	overflow := style.Overflow

	// The initial containing block has the size of the viewport (the
	// available space) and is anchored at the canvas origin. On an axis
	// where the available space is indefinite, fall back to the root's
	// padding box.
	areaInset := rectAdd(layout.Border, Rect[float32]{Right: layout.ScrollbarSize.Width, Bottom: layout.ScrollbarSize.Height})
	paddingBox := sizeSub(layout.Size, rectSumAxes(areaInset))
	var areaSize Size[float32]
	var areaOffset Point[float32]
	if icb.Width.Valid {
		areaSize.Width = fmax(icb.Width.Value-layout.ScrollbarSize.Width, 0)
		areaOffset.X = -layout.Location.X
	} else {
		areaSize.Width = paddingBox.Width
		areaOffset.X = areaInset.Left
	}
	if icb.Height.Valid {
		areaSize.Height = fmax(icb.Height.Value-layout.ScrollbarSize.Height, 0)
		areaOffset.Y = -layout.Location.Y
	} else {
		areaSize.Height = paddingBox.Height
		areaOffset.Y = areaInset.Top
	}

	var hoisted []Node
	var unclaimed []oofCandidate
	performOofLayout(root, candidates, areaSize, areaOffset, direction, claimAll, overflow, &hoisted, &unclaimed)
	if !rootIsCached && len(hoisted) > 0 {
		ex := root.LayoutState().ensureExtra()
		ex.hoisted = append(ex.hoisted, hoisted...)
	}
}

func computeInFlowRootLayout(root Node, available Size[AvailableSpace], rootIsCached *bool) (Layout, []oofCandidate) {
	style := root.Style()
	var known Size[Opt]

	// The available space passed to the root excludes the root's margins.
	availableWidth := available.Width.intoOption()
	margin := rectResolveOrZero(style.margin(), availableWidth)
	rootAvailable := spacesMaxF(spacesSubF(available, rectSumAxes(margin)), Size[float32]{})

	parentSize := spacesOpts(available)
	if style.isBlock() {
		aspectRatio := style.AspectRatio
		padding := rectResolveOrZero(style.padding(), parentSize.Width)
		border := rectResolveOrZero(style.border(), parentSize.Width)
		paddingBorder := rectSumAxes(rectAdd(padding, border))
		var boxSizingAdjustment Size[float32]
		if style.BoxSizing == ContentBox {
			boxSizingAdjustment = paddingBorder
		}

		minSize := optsAddF(optsAspectRatio(sizeMaybeResolve(style.MinSize, parentSize), aspectRatio), boxSizingAdjustment)
		maxSize := optsAddF(optsAspectRatio(sizeMaybeResolve(style.MaxSize, parentSize), aspectRatio), boxSizingAdjustment)
		clampedStyleSize := optsClamp(
			optsAddF(optsAspectRatio(sizeMaybeResolve(style.Size, parentSize), aspectRatio), boxSizingAdjustment),
			minSize, maxSize)

		// If both min and max on an axis are set and max <= min then they
		// determine the size on that axis.
		minMaxDefinite := minMaxDefiniteSize(minSize, maxSize)

		// Block nodes stretch to fill definite available width.
		availableBased := Size[Opt]{Width: rootAvailable.Width.intoOption()}

		known = optsMaxF(optsOr(optsOr(optsOr(known, minMaxDefinite), clampedStyleSize), availableBased), paddingBorder)
	}

	in := layoutInput{
		knownDimensions:            known,
		knownDimensionsAreDefinite: Size[bool]{true, true},
		parentSize:                 parentSize,
		availableSpace:             rootAvailable,
		sizingMode:                 inherentSize,
		axis:                       requestBoth,
		runMode:                    performLayout,
	}
	*rootIsCached = root.LayoutState().cache.hasFinalFor(&in)

	output := computeChildLayout(root, in)

	padding := rectResolveOrZero(style.padding(), availableWidth)
	border := rectResolveOrZero(style.border(), availableWidth)
	var scrollbar Size[float32]
	if style.Overflow.Y == OverflowScroll {
		scrollbar.Width = style.ScrollbarWidth
	}
	if style.Overflow.X == OverflowScroll {
		scrollbar.Height = style.ScrollbarWidth
	}
	rtl := style.Direction.isRTL()

	// The root's margin box is placed at the origin of the initial
	// containing block.
	location := Point[float32]{X: margin.Left, Y: margin.Top}
	if rtl && availableWidth.Valid {
		location.X = availableWidth.Value - output.size.Width - margin.Right
	}

	// A relatively positioned root is offset by its insets, resolved against
	// the initial containing block.
	if style.Position == PositionRelative {
		left := style.Inset.Left.maybeResolve(parentSize.Width)
		right := style.Inset.Right.maybeResolve(parentSize.Width)
		top := style.Inset.Top.maybeResolve(parentSize.Height)
		bottom := style.Inset.Bottom.maybeResolve(parentSize.Height)
		negRight := Opt{-right.Value, right.Valid}
		if rtl {
			location.X += negRight.OrOpt(left).Or(0)
		} else {
			location.X += left.OrOpt(negRight).Or(0)
		}
		location.Y += top.OrOpt(Opt{-bottom.Value, bottom.Valid}).Or(0)
	}

	layout := Layout{
		Location:           location,
		Size:               output.size,
		ScrollableOverflow: output.scrollableOverflow,
		ScrollbarSize:      scrollbar,
		Padding:            padding,
		Border:             border,
		Margin:             margin,
	}
	root.LayoutState().Unrounded = layout
	return layout, output.oofCandidates
}

// minMaxDefiniteSize returns, per axis, the min size when both min and max
// are set and max <= min.
func minMaxDefiniteSize(min, max Size[Opt]) Size[Opt] {
	var s Size[Opt]
	if min.Width.Valid && max.Width.Valid && max.Width.Value <= min.Width.Value {
		s.Width = min.Width
	}
	if min.Height.Valid && max.Height.Valid && max.Height.Value <= min.Height.Value {
		s.Height = min.Height
	}
	return s
}

// hasFinalFor reports whether the cache holds the final layout for in.
func (c *cache) hasFinalFor(in *layoutInput) bool {
	return in.runMode == performLayout && c.mode == cacheModeOf(in) && c.matchesFinal(newCacheKey(in))
}

// computeChildLayout lays out or measures a node: Taffy's
// compute_child_layout with the dispatch of its TaffyTree.
func computeChildLayout(n Node, in layoutInput) layoutOutput {
	return computeNodeLayout(n, in, nil)
}

// computeNodeLayout is computeChildLayout for a block child, which shares
// its parent's block formatting context when bctx is set.
func computeNodeLayout(n Node, in layoutInput, bctx *blockContext) layoutOutput {
	st := n.LayoutState()
	if begin := st.beginWork(); begin != nil {
		if end := begin(); end != nil {
			defer end()
		}
	}
	// An ancestor is display: none.
	if in.runMode == performHiddenLayout {
		st.hasLast = false
		st.cache.final.oofCandidates = nil
		return computeHiddenLayout(n)
	}

	out, ok := st.cache.get(&in)
	if !ok {
		out = computeUncachedLayout(n, st, in, bctx)
		if in.runMode == performLayout {
			st.performed = passes.Load()
		}
	}
	if in.runMode == performLayout {
		st.lastIn, st.hasLast = in, true
	}
	return out
}

// computeUncachedLayout is computeNodeLayout on a cache miss.
func computeUncachedLayout(n Node, st *State, in layoutInput, bctx *blockContext) layoutOutput {
	style := n.Style()
	var out layoutOutput
	switch {
	case style.Display == DisplayNone:
		out = computeHiddenLayout(n)
	case n.ChildCount() == 0:
		out = computeLeafLayout(in, style, n)
		st.ask(&in, &out)
	case style.Display == DisplayBlock:
		out = computeBlockLayout(n, in, bctx)
	case style.Display == DisplayFlowRoot:
		out = computeBlockLayout(n, in, nil)
	case style.Display == DisplayFlex:
		out = computeFlexboxLayout(n, in)
	case style.Display == DisplayGrid:
		out = computeGridLayout(n, in)
	}

	// Lay out the out-of-flow candidates this node is the containing block
	// for; the rest bubble up in out.oofCandidates. This runs before the
	// result is cached, so that cached outputs hold the processed list, and
	// only in full layout passes: measure passes must not write layouts of
	// hoisted boxes, which a cached final pass would not rewrite.
	if in.runMode == performLayout {
		computeOofLayout(n, &out)
	}

	ignoresParentHeight := !style.Size.Height.usesPercentage() &&
		!style.MinSize.Height.usesPercentage() &&
		!style.MaxSize.Height.usesPercentage()
	st.cache.store(&in, &out, ignoresParentHeight)
	return out
}

// computeHiddenLayout zeroes the layout of a display: none node and its
// subtree, and drops their caches.
func computeHiddenLayout(n Node) layoutOutput {
	st := n.LayoutState()
	st.Invalidate()
	st.Unrounded = Layout{}
	st.performed = passes.Load()
	for i, count := 0, n.ChildCount(); i < count; i++ {
		computeChildLayout(n.Child(i), hiddenInput)
	}
	return layoutOutput{}
}

// measureChildSize returns a child's size on one axis.
func measureChildSize(n Node, known, parentSize Size[Opt], available Size[AvailableSpace], mode sizingMode,
	axis AbsoluteAxis, collapsible Line[bool]) float32 {
	out := computeChildLayout(n, layoutInput{
		knownDimensions:               known,
		knownDimensionsAreDefinite:    Size[bool]{true, true},
		parentSize:                    parentSize,
		availableSpace:                available,
		sizingMode:                    mode,
		axis:                          requestAxis(axis),
		runMode:                       computeSize,
		verticalMarginsAreCollapsible: collapsible,
	})
	return out.size.get(axis)
}

// measureChildSizeBoth returns a child's size on both axes.
func measureChildSizeBoth(n Node, known, parentSize Size[Opt], available Size[AvailableSpace], mode sizingMode) Size[float32] {
	return computeChildLayout(n, layoutInput{
		knownDimensions:            known,
		knownDimensionsAreDefinite: Size[bool]{true, true},
		parentSize:                 parentSize,
		availableSpace:             available,
		sizingMode:                 mode,
		axis:                       requestBoth,
		runMode:                    computeSize,
	}).size
}

// performChildLayout lays out a child's subtree.
func performChildLayout(n Node, known, parentSize Size[Opt], available Size[AvailableSpace], mode sizingMode) layoutOutput {
	return computeChildLayout(n, layoutInput{
		knownDimensions:            known,
		knownDimensionsAreDefinite: Size[bool]{true, true},
		parentSize:                 parentSize,
		availableSpace:             available,
		sizingMode:                 mode,
		axis:                       requestBoth,
		runMode:                    performLayout,
	})
}

// Round snaps the Unrounded layouts of the tree under root to device
// pixels of ratio pixels per point (0 is 1), storing them as
// [State.Rounded]. It rounds edges' cumulative positions rather than each
// size, so that adjacent boxes stay adjacent.
func Round(root Node, ratio float32) { roundLayout(root, 0, 0, 0, 0, pixels(ratio)) }

// pixels is ratio, with 0 and less meaning one pixel per point.
func pixels(ratio float32) float64 {
	if ratio <= 0 {
		return 1
	}
	return float64(ratio)
}

// pixel is the device pixel Round puts v on, counted from the root's
// origin. v is a float32 sum of offsets, a hair off the position it
// stands for, and dividing by a fractional ratio is never exact: snapped
// to a 64th of a pixel first, an edge on a half pixel (a 28 point row at
// 2.625 is 73.5 pixels) rounds the same way wherever a scroll puts it.
func pixel(v float32, ratio float64) float64 {
	p := float64(v) * ratio
	return math.Floor(math.Round(p*64)/64 + 0.5)
}

// sameSnap reports whether children carried from a and from b snap to
// the same pixels relative to them: a and b are equal, or a whole number
// of device pixels apart, as a box scrolled by whole pixels is
// (pixel(x+k) is pixel(x)+k).
func sameSnap(a, b Point[float32], ratio float64) bool {
	return a == b || frac(a.X, ratio) == frac(b.X, ratio) && frac(a.Y, ratio) == frac(b.Y, ratio)
}

// exactSums reports whether the edges under a box at x, y with layout u are float32 sums whose rounding error stays far below the 64th of a pixel pixel snaps to, so that moving the box by whole pixels moves them by the same pixels, as sameSnap assumes. Below 2^14 pixels from the root a float32 step is at most a 512th of a pixel; past that the steps grow until a box 3,000,000 points tall, a DataTable's scroll extent, has its far edge on quarter points, which a move of whole pixels can round to another pixel (#809).
func exactSums(x, y float32, u *Layout, ratio float64) bool {
	right := max(u.Size.Width, u.ScrollableOverflow.Right)
	bottom := max(u.Size.Height, u.ScrollableOverflow.Bottom)
	far := max(abs32(x)+abs32(right), abs32(y)+abs32(bottom))
	return float64(far)*ratio < 1<<14
}

// frac is where in its device pixel v falls, in 64ths.
func frac(v float32, ratio float64) float64 {
	p := math.Round(float64(v) * ratio * 64)
	return p - 64*math.Floor(p/64)
}

// passes counts layout passes (Compute, Relayout) across the process'
// engines; a node keeps the pass that last laid its children out.
var passes atomic.Uint64

func roundLayout(n Node, cumulativeX, cumulativeY float32, parentPX, parentPY, ratio float64) {
	st := n.LayoutState()
	if begin := st.beginWork(); begin != nil {
		if end := begin(); end != nil {
			defer end()
		}
	}
	u := st.Unrounded
	l := u

	cumulativeX += u.Location.X
	cumulativeY += u.Location.Y

	x, y := cumulativeX, cumulativeY
	right, bottom := x+u.Size.Width, y+u.Size.Height
	px, py := pixel(x, ratio), pixel(y, ratio)
	pr, pb := pixel(right, ratio), pixel(bottom, ratio)
	l.Location.X = float32((px - parentPX) / ratio)
	l.Location.Y = float32((py - parentPY) / ratio)
	l.Size.Width = float32((pr - px) / ratio)
	l.Size.Height = float32((pb - py) / ratio)
	if u.ScrollbarSize.Width != 0 {
		l.ScrollbarSize.Width = float32(pixel(u.ScrollbarSize.Width, ratio) / ratio)
	}
	if u.ScrollbarSize.Height != 0 {
		l.ScrollbarSize.Height = float32(pixel(u.ScrollbarSize.Height, ratio) / ratio)
	}
	if u.Border != (Rect[float32]{}) {
		if u.Border.Left != 0 {
			l.Border.Left = float32((pixel(x+u.Border.Left, ratio) - px) / ratio)
		}
		if u.Border.Right != 0 {
			l.Border.Right = float32((pr - pixel(right-u.Border.Right, ratio)) / ratio)
		}
		if u.Border.Top != 0 {
			l.Border.Top = float32((pixel(y+u.Border.Top, ratio) - py) / ratio)
		}
		if u.Border.Bottom != 0 {
			l.Border.Bottom = float32((pb - pixel(bottom-u.Border.Bottom, ratio)) / ratio)
		}
	}
	if u.Padding != (Rect[float32]{}) {
		if u.Padding.Left != 0 {
			l.Padding.Left = float32((pixel(x+u.Padding.Left, ratio) - px) / ratio)
		}
		if u.Padding.Right != 0 {
			l.Padding.Right = float32((pr - pixel(right-u.Padding.Right, ratio)) / ratio)
		}
		if u.Padding.Top != 0 {
			l.Padding.Top = float32((pixel(y+u.Padding.Top, ratio) - py) / ratio)
		}
		if u.Padding.Bottom != 0 {
			l.Padding.Bottom = float32((pb - pixel(bottom-u.Padding.Bottom, ratio)) / ratio)
		}
	}

	o := u.ScrollableOverflow
	if o != (Rect[float32]{}) {
		if o.Left != 0 {
			l.ScrollableOverflow.Left = float32((pixel(x+o.Left, ratio) - px) / ratio)
		}
		if o.Right != 0 {
			l.ScrollableOverflow.Right = float32((pixel(x+o.Right, ratio) - px) / ratio)
		}
		if o.Top != 0 {
			l.ScrollableOverflow.Top = float32((pixel(y+o.Top, ratio) - py) / ratio)
		}
		if o.Bottom != 0 {
			l.ScrollableOverflow.Bottom = float32((pixel(y+o.Bottom, ratio) - py) / ratio)
		}
	}

	st.Rounded = l

	count := n.ChildCount()
	var hoisted []Node
	if st.extra != nil {
		hoisted = st.extra.hoisted
	}
	if count == 0 && len(hoisted) == 0 {
		return
	}

	// The children's layouts and where they are carried from are those
	// they were snapped with: their rounding stands.
	origin := Point[float32]{cumulativeX, cumulativeY}
	ratio32 := float32(ratio)
	if st.kidsRounded && st.kidsPerformed == st.performed && st.kidsRatio == ratio32 &&
		sameSnap(st.kidsOrigin, origin, ratio) && exactSums(x, y, &u, ratio) {
		return
	}
	st.kidsRounded, st.kidsPerformed, st.kidsOrigin, st.kidsRatio = true, st.performed, origin, ratio32
	st.rounds++

	// In-flow children are rounded relative to this node. Out-of-flow ones
	// are rounded through their containing block's hoisted list instead, so
	// that each node is visited once and relative to the box its location is
	// relative to.
	for i := range count {
		child := n.Child(i)
		cs := child.Style()
		if !(cs.Position.isOutOfFlow() && cs.Display != DisplayNone) {
			roundLayout(child, cumulativeX, cumulativeY, px, py, ratio)
		}
	}
	for _, child := range hoisted {
		roundLayout(child, cumulativeX, cumulativeY, px, py, ratio)
	}
}
