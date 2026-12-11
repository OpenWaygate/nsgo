package core

import (
	"context"
	"os"
	"os/exec"
	goruntime "runtime"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

func TestIconInheritsColorAndSize(t *testing.T) {
	s := MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="8"/></svg>`))
	var tint *Signal[Color]
	h := newHost(t, Size{Width: 200, Height: 100}, func(cx *Scope) Node {
		tint = NewSignal(cx, RGB(0x112233))
		return View{Style: Style{AlignItems: AlignStart}, Children: []Node{
			View{
				StyleFunc: func() Style {
					return Style{Color: tint.Get(), FontSize: 20, AlignItems: AlignStart}
				},
				Children: []Node{
					Icon{SVG: s, TestID: "icon"},
					Icon{SVG: s, TestID: "wide", Style: Style{Width: Pt(48), Height: Pt(24)}},
				},
			},
		}}
	})
	drawing := func(b *driver.MountBatch, id NodeID) *Drawing {
		for _, it := range b.Items {
			if it.Kind == driver.ItemCanvas && it.ID == id {
				return it.Drawing
			}
		}
		return nil
	}
	b := h.commit()
	icon := h.find("icon")
	if got := icon.frame.Size; got != (Size{Width: 20, Height: 20}) {
		t.Fatalf("icon size = %v, want its font size", got)
	}
	d := drawing(b, icon.id)
	if d == nil {
		t.Fatal("the icon did not draw")
	}
	found := false
	for _, op := range d.Ops {
		if op.Kind == DrawStrokeColor {
			found = true
			if op.Color != RGB(0x112233) {
				t.Errorf("stroke color = %#x, want the inherited text color", op.Color)
			}
		}
	}
	if !found {
		t.Fatal("no stroke color")
	}
	wide := h.find("wide")
	d = drawing(b, wide.id)
	if d == nil {
		t.Fatal("the wide icon did not draw")
	}
	// 24 units in a 24-point-high box, centered in the 48-point width.
	if op := d.Ops[1]; op.Kind != DrawTranslate || op.X != 12 || op.Y != 0 {
		t.Errorf("wide translate = %+v", op)
	}
	if op := d.Ops[2]; op.Kind != DrawScale || op.X != 1 || op.Y != 1 {
		t.Errorf("wide scale = %+v", op)
	}

	tint.Set(RGB(0xff8800))
	b = h.commit()
	d = drawing(b, icon.id)
	if d == nil {
		t.Fatal("a color change did not redraw")
	}
	for _, op := range d.Ops {
		if op.Kind == DrawStrokeColor && op.Color != RGB(0xff8800) {
			t.Errorf("stroke color after change = %#x", op.Color)
		}
	}
}

func TestIconTakesClasses(t *testing.T) {
	s := MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor"><circle cx="12" cy="12" r="8"/></svg>`))
	h := newHost(t, Size{Width: 200, Height: 100}, func(cx *Scope) Node {
		return View{Style: Style{AlignItems: AlignStart}, Children: []Node{Icon{SVG: s, Class: "size-8 text-[#112233]", TestID: "icon"}}}
	})
	b := h.commit()
	icon := h.find("icon")
	if got := icon.frame.Size; got != (Size{Width: 32, Height: 32}) {
		t.Fatalf("icon size = %v, want size-8's", got)
	}
	for _, it := range b.Items {
		if it.Kind != driver.ItemCanvas || it.ID != icon.id {
			continue
		}
		for _, op := range it.Drawing.Ops {
			if op.Kind == DrawStrokeColor && op.Color != RGB(0x112233) {
				t.Errorf("stroke color = %#x, want the class's", op.Color)
			}
		}
		return
	}
	t.Fatal("the icon did not draw")
}

func TestIconChangesDocument(t *testing.T) {
	square := MustParseSVG([]byte(`<svg viewBox="0 0 24 24"><rect width="24" height="24"/></svg>`))
	wide := MustParseSVG([]byte(`<svg viewBox="0 0 48 24"><rect width="48" height="24"/></svg>`))
	var doc *Signal[*SVG]
	h := newHost(t, Size{Width: 200, Height: 100}, func(cx *Scope) Node {
		doc = NewSignal(cx, square)
		return View{Style: Style{AlignItems: AlignStart}, Children: []Node{
			Icon{SVGFunc: doc.Get, TestID: "icon"},
		}}
	})
	b := h.commit()
	icon := h.find("icon")
	if got, want := icon.frame.Size, (Size{Width: DefaultFontSize, Height: DefaultFontSize}); got != want {
		t.Fatalf("icon = %v, want its font size %v", got, want)
	}
	doc.Set(wide)
	b = h.commit()
	if got, want := icon.frame.Size, (Size{Width: DefaultFontSize * 2, Height: DefaultFontSize}); got != want {
		t.Fatalf("after the document changed, icon = %v, want %v", got, want)
	}
	found := false
	for _, it := range b.Items {
		if it.Kind == driver.ItemCanvas && it.ID == icon.id {
			found = true
		}
	}
	if !found {
		t.Fatal("a new document did not draw")
	}
}

func TestSVGViewTakesTheDocumentsSize(t *testing.T) {
	s := MustParseSVG([]byte(`<svg width="30" height="10" viewBox="0 0 3 1"><rect width="3" height="1" fill="red"/></svg>`))
	h := newHost(t, Size{Width: 200, Height: 100}, func(cx *Scope) Node {
		return View{Style: Style{AlignItems: AlignStart, FontSize: 20}, Children: []Node{SVGView{SVG: s, TestID: "doc"}}}
	})
	h.commit()
	if got := h.find("doc").frame.Size; got != (Size{Width: 30, Height: 10}) {
		t.Errorf("the view is %v, want the document's size", got)
	}
}

func TestCanvasDrawSVGUsesPlatformTextEngineAndRedrawsOnFontChange(t *testing.T) {
	diagram := MustParseSVG([]byte(`<svg viewBox="0 0 100 50">
		<rect x="0" y="0" width="100" height="50" fill="#eef"/>
		<text x="50" y="30" text-anchor="middle" font-size="16" fill="#112233">Hello</text>
	</svg>`))
	plain := MustParseSVG([]byte(`<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="8" fill="currentColor"/></svg>`))

	registered := false
	var scope *Scope
	h := newHost(t, Size{Width: 300, Height: 200}, nil)
	h.tree = NewTree(h.root, fontEngine{&registered})
	h.tree.Resize(Size{Width: 300, Height: 200}, Geometry{})
	h.tree.Mount(func(cx *Scope) Node {
		scope = cx
		return View{Style: Style{AlignItems: AlignStart}, Children: []Node{
			Canvas{
				TestID: "canvas",
				Style:  Style{Width: Pt(200), Height: Pt(100)},
				Draw: func(d *Drawing, size Size) {
					d.DrawSVGIn(diagram, 0, 0, float32(size.Width), float32(size.Height))
				},
			},
			SVGView{TestID: "svgview", SVG: diagram},
			Icon{TestID: "plain", SVG: plain},
		}}
	})
	h.commit()

	textOffset := func(id string) (DrawOp, bool) {
		for _, op := range h.find(id).canvas.drawing.Ops {
			if op.Kind == DrawFillText {
				return op, true
			}
		}
		return DrawOp{}, false
	}

	canvasBefore, ok := textOffset("canvas")
	if !ok || canvasBefore.Text != "Hello" || canvasBefore.X1 >= 0 {
		t.Fatalf("canvas DrawFillText = %+v (ok=%v)", canvasBefore, ok)
	}
	viewBefore, ok := textOffset("svgview")
	if !ok || viewBefore.Text != "Hello" || viewBefore.X1 != canvasBefore.X1 {
		t.Fatalf("svgview DrawFillText = %+v, want X1=%v", viewBefore, canvasBefore.X1)
	}

	if err := scope.RegisterFont([]byte("font")); err != nil {
		t.Fatal(err)
	}
	batch := h.commit()

	if h.drawings(batch, "canvas") != 1 {
		t.Fatalf("canvas updates after RegisterFont = %d, want 1", h.drawings(batch, "canvas"))
	}
	if h.drawings(batch, "svgview") != 1 {
		t.Fatalf("svgview with text updates after RegisterFont = %d, want 1", h.drawings(batch, "svgview"))
	}
	if h.drawings(batch, "plain") != 0 {
		t.Fatalf("plain icon without text redrew %d times after RegisterFont, want 0", h.drawings(batch, "plain"))
	}

	canvasAfter, _ := textOffset("canvas")
	viewAfter, _ := textOffset("svgview")
	if canvasAfter.X1 != canvasBefore.X1*2 {
		t.Errorf("canvas text offset after font change = %v, want %v", canvasAfter.X1, canvasBefore.X1*2)
	}
	if viewAfter.X1 != viewBefore.X1*2 {
		t.Errorf("svgview text offset after font change = %v, want %v", viewAfter.X1, viewBefore.X1*2)
	}
}

// TestIconLazyFirstFrame verifies that the very first lazy icon mounted in a
// fresh process — before ParseSVG has ever run and while iconMountHook is still
// nil — mounts as a KindCanvas and draws on the initial commit.
func TestIconLazyFirstFrame(t *testing.T) {
	if mode := os.Getenv("NSGO_TEST_LAZY_ICON"); mode != "" {
		runIconLazyFirstFrame(t, mode)
		return
	}
	if goruntime.GOOS == "js" || goruntime.GOOS == "ios" || goruntime.GOOS == "android" {
		t.Skip("subprocess test requires an exec-capable host")
	}
	for _, mode := range []string{"immediate", "svgview", "deferred", "untracked_probe"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIconLazyFirstFrame$", "-test.v")
			cmd.Env = append(os.Environ(), "NSGO_TEST_LAZY_ICON="+mode)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("lazy icon subprocess (%s) failed: %v\n%s", mode, err, out)
			}
		})
	}
}

func runIconLazyFirstFrame(t *testing.T, mode string) {
	if iconMountHook.Load() != nil {
		t.Fatal("expected iconMountHook to start nil in a fresh process")
	}
	newLazy := func(src string) func() *SVG {
		return sync.OnceValue(func() *SVG {
			return MustParseSVG([]byte(src))
		})
	}
	canvasDrawing := func(b *driver.MountBatch, id NodeID) *Drawing {
		for _, it := range b.Items {
			if it.Kind == driver.ItemCanvas && it.ID == id {
				return it.Drawing
			}
		}
		return nil
	}

	switch mode {
	case "immediate":
		lazy := newLazy(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="8"/></svg>`)
		h := newHost(t, Size{Width: 200, Height: 100}, func(cx *Scope) Node {
			return View{
				Style: Style{AlignItems: AlignStart, FontSize: 20, Color: RGB(0x112233)},
				Children: []Node{
					Icon{SVGFunc: lazy, TestID: "lazy"},
				},
			}
		})
		b := h.commit()
		icon := h.find("lazy")
		if icon == nil {
			t.Fatal("lazy icon node not found")
		}
		if icon.kind != driver.KindCanvas {
			t.Fatalf("first lazy icon kind = %v, want KindCanvas", icon.kind)
		}
		if got := icon.frame.Size; got != (Size{Width: 20, Height: 20}) {
			t.Fatalf("first lazy icon size = %v, want 20x20", got)
		}
		d := canvasDrawing(b, icon.id)
		if d == nil || len(d.Ops) == 0 {
			t.Fatalf("first lazy icon did not emit canvas draw ops on initial commit: %v", d)
		}

	case "svgview":
		lazy := newLazy(`<svg width="30" height="10" viewBox="0 0 3 1"><rect width="3" height="1" fill="red"/></svg>`)
		h := newHost(t, Size{Width: 200, Height: 100}, func(cx *Scope) Node {
			return View{
				Style: Style{AlignItems: AlignStart},
				Children: []Node{
					SVGView{SVGFunc: lazy, TestID: "lazy-svgview"},
				},
			}
		})
		b := h.commit()
		view := h.find("lazy-svgview")
		if view == nil {
			t.Fatal("lazy SVGView node not found")
		}
		if view.kind != driver.KindCanvas {
			t.Fatalf("first lazy SVGView kind = %v, want KindCanvas", view.kind)
		}
		if got := view.frame.Size; got != (Size{Width: 30, Height: 10}) {
			t.Fatalf("first lazy SVGView size = %v, want 30x10", got)
		}
		d := canvasDrawing(b, view.id)
		if d == nil || len(d.Ops) == 0 {
			t.Fatalf("first lazy SVGView did not emit canvas draw ops on initial commit: %v", d)
		}

	case "deferred":
		lazy := newLazy(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M4 12h16"/></svg>`)
		var show *Signal[bool]
		var ref Ref
		h := newHost(t, Size{Width: 200, Height: 100}, func(cx *Scope) Node {
			show = NewSignal(cx, false)
			return View{
				Style: Style{AlignItems: AlignStart, Color: RGB(0x223344)},
				Children: []Node{
					Icon{
						TestID: "deferred",
						Ref:    &ref,
						Style:  Style{Width: Pt(24), Height: Pt(24)},
						SVGFunc: func() *SVG {
							if show.Get() {
								return lazy()
							}
							return nil
						},
					},
				},
			}
		})
		b := h.commit()
		if iconMountHook.Load() != nil {
			t.Fatal("ParseSVG ran before deferred SVGFunc produced an icon")
		}
		placeholder := h.find("deferred")
		if placeholder == nil || placeholder.kind != driver.KindView {
			t.Fatalf("placeholder = %v, want KindView while SVG is nil", placeholder)
		}
		if placeholder.frame.Size != (Size{Width: 24, Height: 24}) {
			t.Fatalf("placeholder size = %v, want 24x24", placeholder.frame.Size)
		}
		if ref.n != placeholder {
			t.Fatal("Ref did not point to placeholder before SVG loaded")
		}

		show.Set(true)
		b = h.commit()
		icon := h.find("deferred")
		if icon == nil {
			t.Fatal("deferred icon node not found after enabling")
		}
		if icon.kind != driver.KindCanvas {
			t.Fatalf("deferred icon kind = %v, want KindCanvas after upgrade", icon.kind)
		}
		if ref.n != icon {
			t.Fatal("Ref did not update to upgraded KindCanvas node")
		}
		d := canvasDrawing(b, icon.id)
		if d == nil || len(d.Ops) == 0 {
			t.Fatalf("deferred icon did not emit canvas draw ops after upgrade: %v", d)
		}

		show.Set(false)
		b = h.commit()
		if icon2 := h.find("deferred"); icon2 != icon {
			t.Fatalf("subsequent update replaced canvas node %v with %v", icon, icon2)
		}
		if d := canvasDrawing(b, icon.id); d == nil || len(d.Ops) != 0 {
			t.Fatalf("clearing SVG should redraw empty ops, got %v", d)
		}

	case "untracked_probe":
		first := newLazy(`<svg viewBox="0 0 24 24"><rect width="24" height="24" fill="currentColor"/></svg>`)
		second := newLazy(`<svg viewBox="0 0 48 24"><rect width="48" height="24" fill="currentColor"/></svg>`)
		var active *Signal[bool]
		dynRuns := 0
		h := newHost(t, Size{Width: 200, Height: 100}, func(cx *Scope) Node {
			active = NewSignal(cx, true)
			return View{
				Style: Style{AlignItems: AlignStart, FontSize: 20},
				Children: []Node{
					Dynamic(func(*Scope) Node {
						dynRuns++
						return Icon{
							TestID: "probed",
							SVGFunc: func() *SVG {
								if active.Get() {
									return first()
								}
								return second()
							},
						}
					}),
				},
			}
		})
		b := h.commit()
		icon := h.find("probed")
		if icon == nil || icon.kind != driver.KindCanvas {
			t.Fatalf("probed icon = %v, want KindCanvas", icon)
		}
		if d := canvasDrawing(b, icon.id); d == nil || len(d.Ops) == 0 {
			t.Fatalf("probed icon did not draw on initial commit: %v", d)
		}
		if dynRuns != 1 {
			t.Fatalf("Dynamic runs = %d, want 1", dynRuns)
		}

		active.Set(false)
		b = h.commit()
		if dynRuns != 1 {
			t.Fatalf("Dynamic re-ran (%d times) when Icon SVGFunc signal changed; cold probe leaked tracking", dynRuns)
		}
		if got := icon.frame.Size; got != (Size{Width: 40, Height: 20}) {
			t.Fatalf("after signal toggle, icon size = %v, want 40x20", got)
		}
		if d := canvasDrawing(b, icon.id); d == nil || len(d.Ops) == 0 {
			t.Fatalf("probed icon did not redraw after signal toggle: %v", d)
		}

	default:
		t.Fatalf("unknown mode %q", mode)
	}
}
