package layout

import "testing"

// Taffy's hand-written measure and caching tests (tests/hand_written).

// fixedContent is TestNodeContext::fixed.
func fixedContent(w, h float32) func(Size[Opt], Size[AvailableSpace]) Size[float32] {
	return func(Size[Opt], Size[AvailableSpace]) Size[float32] { return Size[float32]{w, h} }
}

// aspectContent is TestNodeContext::aspect_ratio.
func aspectContent(width, heightRatio float32) func(Size[Opt], Size[AvailableSpace]) Size[float32] {
	return func(known Size[Opt], _ Size[AvailableSpace]) Size[float32] {
		w := known.Width.Or(width)
		return Size[float32]{w, known.Height.Or(w * heightRatio)}
	}
}

// textContent is TestNodeContext::ahem_text, horizontal.
func textContent(text string) func(Size[Opt], Size[AvailableSpace]) Size[float32] {
	return (&ahemText{text: text}).measure
}

func leafWith(s Style, content func(Size[Opt], Size[AvailableSpace]) Size[float32]) *testNode {
	n := newLeaf(s)
	n.content = content
	return n
}

func wantSize(t *testing.T, what string, n *testNode, w, h float32) {
	t.Helper()
	if got := n.layout().Size; got != (Size[float32]{w, h}) {
		t.Errorf("%s size %v, want %vx%v", what, got, w, h)
	}
}

func TestMeasure(t *testing.T) {
	hundred := fixedContent(100, 100)

	t.Run("measure root", func(t *testing.T) {
		node := leafWith(Style{}, hundred)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "node", node, 100, 100)
	})
	t.Run("measure child", func(t *testing.T) {
		child := leafWith(Style{}, hundred)
		node := newNode(Style{}, child)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "node", node, 100, 100)
		wantSize(t, "child", child, 100, 100)
	})
	t.Run("measure child constraint", func(t *testing.T) {
		child := leafWith(Style{}, hundred)
		node := newNode(Style{Size: Size[Length]{Width: Px(50)}}, child)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "node", node, 50, 100)
		wantSize(t, "child", child, 100, 100)
	})
	t.Run("measure child constraint padding parent", func(t *testing.T) {
		child := leafWith(Style{}, hundred)
		node := newNode(Style{
			Size:    Size[Length]{Width: Px(50)},
			Padding: Rect[Length]{Px(10), Px(10), Px(10), Px(10)},
		}, child)
		computeLayout(node, maxContentSpaces)
		if l := node.layout(); l.Location != (Point[float32]{}) {
			t.Errorf("node location %v", l.Location)
		}
		wantSize(t, "node", node, 50, 120)
		if l := child.layout(); l.Location != (Point[float32]{10, 10}) {
			t.Errorf("child location %v", l.Location)
		}
		wantSize(t, "child", child, 100, 100)
	})
	t.Run("measure child with flex grow", func(t *testing.T) {
		child0 := newLeaf(Style{Size: pxSize(50, 50)})
		child1 := leafWith(Style{FlexGrow: 1}, fixedContent(50, 50))
		node := newNode(Style{Size: Size[Length]{Width: Px(100)}}, child0, child1)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child1", child1, 50, 50)
	})
	t.Run("measure child with flex shrink", func(t *testing.T) {
		child0 := newLeaf(Style{Size: pxSize(50, 50), FlexShrink: Some(0)})
		child1 := leafWith(Style{}, fixedContent(100, 50))
		node := newNode(Style{Size: Size[Length]{Width: Px(100)}}, child0, child1)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child1", child1, 100, 50)
	})
	t.Run("remeasure child after growing", func(t *testing.T) {
		child0 := newLeaf(Style{Size: pxSize(50, 50)})
		child1 := leafWith(Style{FlexGrow: 1}, aspectContent(10, 2))
		node := newNode(Style{Size: Size[Length]{Width: Px(100)}, AlignItems: alignOf(AlignStart)}, child0, child1)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child1", child1, 50, 100)
	})
	t.Run("remeasure child after shrinking", func(t *testing.T) {
		child0 := newLeaf(Style{Size: pxSize(50, 50), FlexShrink: Some(0)})
		child1 := leafWith(Style{}, aspectContent(100, 2))
		node := newNode(Style{Size: Size[Length]{Width: Px(100)}, AlignItems: alignOf(AlignStart)}, child0, child1)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child1", child1, 100, 200)
	})
	t.Run("remeasure child after stretching", func(t *testing.T) {
		child := leafWith(Style{}, func(known Size[Opt], _ Size[AvailableSpace]) Size[float32] {
			h := known.Height.Or(50)
			return Size[float32]{known.Width.Or(h), h}
		})
		// Taffy's custom measure function here skips test_measure_function's
		// count and early return; neither affects the result.
		node := newNode(Style{Size: pxSize(100, 100)}, child)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child", child, 100, 100)
	})
	t.Run("width overrides measure", func(t *testing.T) {
		child := leafWith(Style{Size: Size[Length]{Width: Px(50)}}, hundred)
		node := newNode(Style{}, child)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child", child, 50, 100)
	})
	t.Run("height overrides measure", func(t *testing.T) {
		child := leafWith(Style{Size: Size[Length]{Height: Px(50)}}, hundred)
		node := newNode(Style{}, child)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child", child, 100, 50)
	})
	t.Run("flex basis overrides measure", func(t *testing.T) {
		child0 := newLeaf(Style{FlexBasis: Px(50), FlexGrow: 1})
		child1 := leafWith(Style{FlexBasis: Px(50), FlexGrow: 1}, hundred)
		node := newNode(Style{Size: pxSize(200, 100)}, child0, child1)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child0", child0, 100, 100)
		wantSize(t, "child1", child1, 100, 100)
	})
	t.Run("stretch overrides measure", func(t *testing.T) {
		child := leafWith(Style{}, fixedContent(50, 50))
		node := newNode(Style{Size: pxSize(100, 100)}, child)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child", child, 50, 100)
	})
	t.Run("explicit min main size skips min-content measurement", func(t *testing.T) {
		// Taffy asserts on the leaf's LayoutInput; the leaf's Measure sees the
		// same available width, as the leaf has no size of its own.
		child := leafWith(Style{MinSize: Size[Length]{Width: Px(10)}}, fixedContent(10, 10))
		child.onMeasure = func(_ Size[Opt], available Size[AvailableSpace]) {
			if available.Width.isMinContent() {
				t.Error("measured under a min-content constraint")
			}
		}
		root := newNode(Style{}, child)
		computeLayout(root, maxContentSpaces)
	})
	t.Run("measure absolute child", func(t *testing.T) {
		child := leafWith(Style{Position: PositionAbsolute}, fixedContent(50, 50))
		node := newNode(Style{Size: pxSize(100, 100)}, child)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child", child, 50, 50)
	})
	t.Run("ignore invalid measure", func(t *testing.T) {
		child := newLeaf(Style{FlexGrow: 1})
		node := newNode(Style{Size: pxSize(100, 100)}, child)
		computeLayout(node, maxContentSpaces)
		wantSize(t, "child", child, 100, 100)
	})
}

func TestCaching(t *testing.T) {
	const text = "HH\u200bHH\u200bHH\u200bHH"
	grid := func(s Style) Style {
		s.Display = DisplayGrid
		return s
	}
	wantCount := func(t *testing.T, leaf *testNode, want int) {
		t.Helper()
		if leaf.count != want {
			t.Errorf("measured %d times, want %d", leaf.count, want)
		}
	}

	t.Run("measure count flexbox", func(t *testing.T) {
		leaf := leafWith(Style{}, fixedContent(50, 50))
		node := newNode(Style{}, leaf)
		for range 100 {
			node = newNode(Style{}, node)
		}
		computeLayout(node, maxContentSpaces)
		wantCount(t, leaf, 6)
	})
	t.Run("measure count grid", func(t *testing.T) {
		leaf := leafWith(grid(Style{}), fixedContent(50, 50))
		node := newNode(Style{}, leaf)
		for range 100 {
			node = newNode(Style{}, node)
		}
		computeLayout(node, maxContentSpaces)
		wantCount(t, leaf, 6)
	})
	t.Run("measure count nested grid", func(t *testing.T) {
		// The leaf's min-content (20), max-content (80) and final (50) widths
		// differ, so measuring its height at the first two can never hit the
		// cache.
		leaf := leafWith(Style{}, textContent(text))
		inner := newNode(grid(Style{}), leaf)
		middle := newNode(grid(Style{}), inner)
		outer := newNode(grid(Style{Size: Size[Length]{Width: Px(50)}}), middle)
		computeLayout(outer, maxContentSpaces)
		wantSize(t, "leaf", leaf, 50, 20)
		wantCount(t, leaf, 6)
	})
	t.Run("measure count grid item with known width", func(t *testing.T) {
		leaf := leafWith(Style{Size: Size[Length]{Width: Px(40)}}, textContent(text))
		g := newNode(grid(Style{}), leaf)
		computeLayout(g, maxContentSpaces)
		wantSize(t, "grid", g, 40, 20)
		wantSize(t, "leaf", leaf, 40, 20)
		wantCount(t, leaf, 3)
	})
	t.Run("measure count grid item in fixed track", func(t *testing.T) {
		leaf := leafWith(Style{
			JustifySelf: alignOf(AlignStart),
			GridColumn:  Line[GridPlacement]{Start: GridLine(1)},
		}, textContent(text))
		sibling := newLeaf(Style{Size: pxSize(50, 50), GridColumn: Line[GridPlacement]{Start: GridLine(2)}})
		g := newNode(grid(Style{GridTemplateColumns: []GridTemplateComponent{
			{Track: Track(Px(100))}, {Track: Track(Auto)},
		}}), leaf, sibling)
		computeLayout(g, maxContentSpaces)
		wantSize(t, "grid", g, 150, 50)
		wantSize(t, "leaf", leaf, 80, 50)
		wantCount(t, leaf, 3)
	})
	t.Run("measure count flex in grid", func(t *testing.T) {
		for _, tc := range []struct {
			dir  FlexDirection
			want int
		}{{Row, 9}, {Column, 10}} {
			leaf := leafWith(Style{}, textContent(text))
			flex := newNode(Style{FlexDirection: tc.dir}, leaf)
			g := newNode(grid(Style{Size: Size[Length]{Width: Px(50)}}), flex)
			computeLayout(g, maxContentSpaces)
			wantSize(t, "leaf", leaf, 50, 20)
			wantCount(t, leaf, tc.want)
		}
	})
	t.Run("grid block item height not polluted by width measure", func(t *testing.T) {
		var items []*testNode
		for row := int16(1); row <= 3; row++ {
			leaf := leafWith(Style{}, fixedContent(100, 19))
			items = append(items, newNode(Style{
				Display:    DisplayBlock,
				GridRow:    Line[GridPlacement]{GridLine(row), GridLine(row + 1)},
				GridColumn: Line[GridPlacement]{GridLine(1), GridLine(2)},
			}, leaf))
		}
		container := newNode(grid(Style{
			GridTemplateColumns: []GridTemplateComponent{{Track: Track(Percent(0.6))}, {Track: Track(Auto)}},
			Size:                Size[Length]{Width: Px(1000)},
		}), items...)
		computeLayout(container, definiteSpace(1000))
		for i, item := range items {
			if l := item.layout(); l.Size.Height != 19 || l.Location.Y != 19*float32(i) {
				t.Errorf("item %d: height %v at y %v", i, l.Size.Height, l.Location.Y)
			}
		}
	})
	t.Run("grid item spanning only unaffected tracks is not measured", func(t *testing.T) {
		leaf := leafWith(Style{GridColumn: Line[GridPlacement]{GridLine(2), GridLine(3)}},
			textContent("HH HH HH HH"))
		g := newNode(grid(Style{
			Size: pxSize(400, 50),
			GridTemplateColumns: []GridTemplateComponent{
				{Track: Track(Px(100))}, {Track: MinMax(Px(0), Fr(1))},
			},
			GridTemplateRows: []GridTemplateComponent{{Track: Track(Px(50))}},
		}), leaf)
		computeLayout(g, maxContentSpaces)
		if w := leaf.layout().Size.Width; w != 300 {
			t.Errorf("leaf width %v, want 300", w)
		}
		wantCount(t, leaf, 1)
	})
	t.Run("growing flex column reuses final cache of non-percentage children", func(t *testing.T) {
		fixedChild := leafWith(Style{Size: Size[Length]{Height: Px(20)}}, fixedContent(10, 20))
		pctChild := leafWith(Style{Size: Size[Length]{Height: Percent(0.5)}}, fixedContent(10, 10))
		col := newNode(Style{FlexDirection: Column, Size: Size[Length]{Width: Px(200), Height: Px(100)}},
			fixedChild, pctChild)
		computeLayout(col, definiteSpace(200))
		beforeFixed := fixedChild.count
		wantSize(t, "pctChild@100", pctChild, 200, 50)

		col.style.Size.Height = Px(200)
		col.state.Invalidate()
		computeLayout(col, definiteSpace(200))
		if fixedChild.count != beforeFixed {
			t.Errorf("fixedChild measured %d times after parent height grew, want %d", fixedChild.count, beforeFixed)
		}
		wantSize(t, "pctChild@200", pctChild, 200, 100)
	})
	t.Run("block fit-content aspect-ratio child updates width on vertical parent resize", func(t *testing.T) {
		// Case 1: height: 50%; aspect-ratio: 2 (direct computeSize check + full Compute).
		buildFixedHeight := func(parentH float32) (*testNode, *testNode) {
			child := leafWith(Style{
				Display:     DisplayBlock,
				Size:        Size[Length]{Width: FitContent, Height: Percent(0.5)},
				AspectRatio: Some(2),
			}, fixedContent(10, 10))
			root := newNode(Style{
				Display: DisplayFlowRoot,
				Size:    pxSize(400, parentH),
			}, child)
			return root, child
		}

		root, child := buildFixedHeight(100)
		Compute(root, maxContentSpaces)
		if len(child.state.cache.measure) == 0 {
			t.Fatal("expected computeSize cache entry for fit-content child")
		}
		for _, parentH := range []float32{200, 80} {
			root.style.Size.Height = Px(parentH)
			root.state.Invalidate()
			Compute(root, maxContentSpaces)

			freshRoot, freshChild := buildFixedHeight(parentH)
			Compute(freshRoot, maxContentSpaces)
			if child.state.Unrounded != freshChild.state.Unrounded {
				t.Errorf("height:50%% parentH=%v: relaid child %+v, fresh %+v", parentH, child.state.Unrounded, freshChild.state.Unrounded)
			}
			// Verify the measureChildSize call used by block.go:719 itself does not return a stale width.
			gotW := measureChildSize(child, noneSize, Size[Opt]{Some(400), Some(parentH)},
				Size[AvailableSpace]{Definite(400), MaxContentSpace}, inherentSize, Horizontal, Line[bool]{})
			wantW := freshChild.state.Unrounded.Size.Width
			if gotW != wantW {
				t.Errorf("height:50%% parentH=%v: measureChildSize width %v, want %v", parentH, gotW, wantW)
			}
		}

		// Case 2: height: auto; min-height: 50%; aspect-ratio: 2 (end-to-end
		// layout width comes directly from block.go:719 keywordWidth).
		buildMinHeight := func(parentH float32) (*testNode, *testNode) {
			child := leafWith(Style{
				Display:     DisplayBlock,
				Size:        Size[Length]{Width: FitContent, Height: Auto},
				MinSize:     Size[Length]{Height: Percent(0.5)},
				AspectRatio: Some(2),
			}, fixedContent(10, 10))
			root := newNode(Style{
				Display: DisplayBlock,
				Size:    pxSize(400, parentH),
			}, child)
			return root, child
		}

		root2, child2 := buildMinHeight(200)
		Compute(root2, maxContentSpaces)
		for _, parentH := range []float32{100, 160} {
			root2.style.Size.Height = Px(parentH)
			root2.state.Invalidate()
			Compute(root2, maxContentSpaces)

			freshRoot, freshChild := buildMinHeight(parentH)
			Compute(freshRoot, maxContentSpaces)
			if child2.state.Unrounded != freshChild.state.Unrounded {
				t.Errorf("min-height:50%% parentH=%v: relaid child %+v, fresh %+v", parentH, child2.state.Unrounded, freshChild.state.Unrounded)
			}
		}

		// Case 3: flex column-wrap child with width: fit-content; height: 50%
		// (column count and thus fit-content width depend on parentSize.Height).
		buildWrapCol := func(parentH float32) (*testNode, *testNode) {
			child := newNode(Style{
				Display:       DisplayFlex,
				FlexDirection: Column,
				FlexWrap:      Wrap,
				Size:          Size[Length]{Width: FitContent, Height: Percent(0.5)},
			},
				newLeaf(Style{Size: pxSize(50, 60)}),
				newLeaf(Style{Size: pxSize(50, 60)}),
			)
			root := newNode(Style{
				Display: DisplayBlock,
				Size:    pxSize(400, parentH),
			}, child)
			return root, child
		}

		root3, child3 := buildWrapCol(200)
		Compute(root3, maxContentSpaces)
		for _, parentH := range []float32{400, 200} {
			root3.style.Size.Height = Px(parentH)
			root3.state.Invalidate()
			Compute(root3, maxContentSpaces)

			freshRoot, freshChild := buildWrapCol(parentH)
			Compute(freshRoot, maxContentSpaces)
			if child3.state.Unrounded != freshChild.state.Unrounded {
				t.Errorf("flex-wrap height:50%% parentH=%v: relaid child %+v, fresh %+v", parentH, child3.state.Unrounded, freshChild.state.Unrounded)
			}
		}
	})
	t.Run("grid item percentage min-height and max-height update on vertical parent resize", func(t *testing.T) {
		cases := []struct {
			name    string
			item    Style
			content Size[float32]
			heights []float32
		}{
			{
				name: "auto height with min-height 50%",
				item: Style{
					Display:   DisplayBlock,
					AlignSelf: alignOf(AlignStart),
					Size:      Size[Length]{Width: Px(100), Height: Auto},
					MinSize:   Size[Length]{Height: Percent(0.5)},
				},
				content: Size[float32]{100, 20},
				heights: []float32{400, 200, 300},
			},
			{
				name: "auto height with max-height 50%",
				item: Style{
					Display:   DisplayBlock,
					AlignSelf: alignOf(AlignStart),
					Size:      Size[Length]{Width: Px(100), Height: Auto},
					MaxSize:   Size[Length]{Height: Percent(0.5)},
				},
				content: Size[float32]{100, 300},
				heights: []float32{200, 400, 100},
			},
			{
				name: "max-content height with min-height 50%",
				item: Style{
					Display:   DisplayBlock,
					AlignSelf: alignOf(AlignStart),
					Size:      Size[Length]{Width: Px(100), Height: MaxContent},
					MinSize:   Size[Length]{Height: Percent(0.5)},
				},
				content: Size[float32]{100, 20},
				heights: []float32{400, 200, 300},
			},
			{
				name: "max-content height with max-height 50%",
				item: Style{
					Display:   DisplayBlock,
					AlignSelf: alignOf(AlignStart),
					Size:      Size[Length]{Width: Px(100), Height: MaxContent},
					MaxSize:   Size[Length]{Height: Percent(0.5)},
				},
				content: Size[float32]{100, 300},
				heights: []float32{200, 400, 100},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				build := func(parentH float32) (*testNode, *testNode) {
					item := leafWith(tc.item, fixedContent(tc.content.Width, tc.content.Height))
					root := newNode(grid(Style{
						Size:             pxSize(200, parentH),
						GridTemplateRows: []GridTemplateComponent{{Track: Track(Percent(1))}},
					}), item)
					return root, item
				}

				root, item := build(tc.heights[0])
				Compute(root, maxContentSpaces)
				for _, parentH := range tc.heights[1:] {
					root.style.Size.Height = Px(parentH)
					root.state.Invalidate()
					Compute(root, maxContentSpaces)

					freshRoot, freshItem := build(parentH)
					Compute(freshRoot, maxContentSpaces)
					if item.state.Unrounded != freshItem.state.Unrounded {
						t.Errorf("parentH=%v: relaid item %+v, fresh %+v", parentH, item.state.Unrounded, freshItem.state.Unrounded)
					}
				}
			})
		}
	})
	t.Run("non-percentage fit-content block child reuses computeSize cache on vertical parent resize", func(t *testing.T) {
		child := leafWith(Style{
			Display: DisplayBlock,
			Size:    Size[Length]{Width: FitContent, Height: Auto},
		}, fixedContent(80, 30))
		root := newNode(Style{
			Display: DisplayBlock,
			Size:    pxSize(400, 100),
		}, child)

		Compute(root, maxContentSpaces)
		if len(child.state.cache.measure) == 0 {
			t.Fatal("expected computeSize cache entry for fit-content child")
		}
		before := child.count

		root.style.Size.Height = Px(250)
		root.state.Invalidate()
		Compute(root, maxContentSpaces)
		if child.count != before {
			t.Errorf("child measured %d times after parent height changed, want %d", child.count, before)
		}
		if got := child.state.Unrounded.Size; got != (Size[float32]{80, 30}) {
			t.Errorf("child size %v, want 80x30", got)
		}
	})
	t.Run("computeSize cache honors ignoresParentHeight and deduplicates consistently", func(t *testing.T) {
		makeInput := func(parentH Opt, axis requestedAxis) layoutInput {
			return layoutInput{
				knownDimensions:            noneSize,
				knownDimensionsAreDefinite: Size[bool]{true, true},
				parentSize:                 Size[Opt]{Some(400), parentH},
				availableSpace:             Size[AvailableSpace]{Definite(400), MaxContentSpace},
				sizingMode:                 inherentSize,
				axis:                       axis,
				runMode:                    computeSize,
			}
		}

		// When ignoresParentHeight is false, distinct parent heights miss and
		// store as separate measure entries without clobbering each other.
		var pctCache cache
		in200 := makeInput(Some(200), requestVertical)
		in400 := makeInput(Some(400), requestVertical)
		out200 := outputFromOuterSize(Size[float32]{100, 100})
		out400 := outputFromOuterSize(Size[float32]{100, 200})

		pctCache.store(&in200, &out200, false)
		if _, ok := pctCache.get(&in400); ok {
			t.Fatal("expected cache miss when parentSize.Height changed for percentage-height node")
		}
		pctCache.store(&in400, &out400, false)
		if len(pctCache.measure) != 2 {
			t.Fatalf("stored %d measure entries, want 2", len(pctCache.measure))
		}
		if got, ok := pctCache.get(&in200); !ok || got.size != out200.size {
			t.Errorf("get(200) = (%v, %v), want (%v, true)", got.size, ok, out200.size)
		}
		if got, ok := pctCache.get(&in400); !ok || got.size != out400.size {
			t.Errorf("get(400) = (%v, %v), want (%v, true)", got.size, ok, out400.size)
		}

		// A requestBoth entry still answers a single-axis lookup only when
		// parentSize.Height matches.
		var bothCache cache
		inBoth200 := makeInput(Some(200), requestBoth)
		inHoriz200 := makeInput(Some(200), requestHorizontal)
		inHoriz400 := makeInput(Some(400), requestHorizontal)
		outBoth := outputFromOuterSize(Size[float32]{200, 100})
		bothCache.store(&inBoth200, &outBoth, false)
		if got, ok := bothCache.get(&inHoriz200); !ok || got.size != outBoth.size {
			t.Errorf("get(horiz, 200) = (%v, %v), want (%v, true)", got.size, ok, outBoth.size)
		}
		if _, ok := bothCache.get(&inHoriz400); ok {
			t.Fatal("expected cache miss for requestHorizontal when parentSize.Height differs")
		}

		// When ignoresParentHeight is true, differing parent heights hit and
		// deduplicate into the same slot.
		var fixedCache cache
		inH200 := makeInput(Some(200), requestHorizontal)
		inH400 := makeInput(Some(400), requestHorizontal)
		outFirst := outputFromOuterSize(Size[float32]{80, 0})
		outUpdated := outputFromOuterSize(Size[float32]{90, 0})

		fixedCache.store(&inH200, &outFirst, true)
		if got, ok := fixedCache.get(&inH400); !ok || got.size != outFirst.size {
			t.Errorf("get(400) = (%v, %v), want (%v, true)", got.size, ok, outFirst.size)
		}
		fixedCache.store(&inH400, &outUpdated, true)
		if len(fixedCache.measure) != 1 {
			t.Fatalf("stored %d measure entries after equivalent store, want 1", len(fixedCache.measure))
		}
		if got, ok := fixedCache.get(&inH200); !ok || got.size != outUpdated.size {
			t.Errorf("get(200) after update = (%v, %v), want (%v, true)", got.size, ok, outUpdated.size)
		}
	})
}
