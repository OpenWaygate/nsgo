//go:build windows

package windows

import (
	"image"
	"image/color"
	"testing"
	"unsafe"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/canvastest"
)

// TestCanvasArgumentsQueueWhatTheyChange draws a tree with a canvas whose
// bound value moves a ring, and checks without a window that the change
// queues only an area of the canvas, that the frame's pixels change only
// inside it, that drawing the tree clipped to it gives a whole frame's
// pixels there, and that a view whose own paint misses it paints none.
func TestCanvasArgumentsQueueWhatTheyChange(t *testing.T) {
	g, err := devices()
	if err != nil {
		t.Skip(err)
	}
	ring := canvastest.Split(nil)[0]
	const width, height = 200, 140
	w := &window{scale: canvastest.Scale, animator: driver.NewAnimator(nil)}
	w.animator.Apply([]driver.AnimationOp{{Kind: driver.AnimCreateValue, Node: 1, Value: 60}})
	root := &view{id: 1, kind: driver.KindView, frame: driver.Bounds{Size: driver.Size{Width: width, Height: height}},
		style: driver.ViewStyle{Opacity: 1, Background: driver.RGB(0xffffff)}}
	// A box whose canvas lies outside it: its own paint is its corner.
	holder := &view{id: 2, kind: driver.KindView, parent: root,
		frame: driver.Bounds{Size: driver.Size{Width: 12, Height: 12}},
		style: driver.ViewStyle{Opacity: 1, Background: driver.RGB(0x2266cc), ShadowColor: driver.RGBA(0, 0.4),
			ShadowRadius: 3}}
	canvas := &view{id: 3, kind: driver.KindCanvas, parent: holder,
		frame: driver.Bounds{Origin: driver.Point{X: 20, Y: 20}, Size: driver.Size{Width: driver.Points(ring.Width),
			Height: driver.Points(ring.Height)}}, style: driver.ViewStyle{Opacity: 1}}
	root.children, holder.children = []*view{holder}, []*view{canvas}
	w.root, w.views = root.id, []*view{nil, root, holder, canvas}
	canvas.drawing = ring.Drawing
	w.animator.BindCanvas(canvas.id, ring.Drawing.Slots)
	measure := func() {
		m := measuring{w: w}
		m.visit(root, identity, 0, 0, rectF{0, 0, width, height}, true, false)
	}
	draw := func(areas []rect) *image.RGBA {
		return drawImage(t, g, width, height, func(p *painter) {
			if areas != nil {
				p.pushAreas(areas, colorF{1, 1, 1, 1})
				if p.paintsOwn(holder) {
					t.Error("the box whose own paint misses the frame's areas paints it")
				}
				if !p.paintsOwn(canvas) {
					t.Error("the canvas the areas cover does not paint")
				}
			}
			p.draw(root, identity, 0, 0)
			if areas != nil {
				p.popAreas()
			}
		}, w)
	}
	measure()
	before := draw(nil)
	w.changedCanvases()
	w.damage = damage{}
	canvas.queued = false
	w.animator.Apply([]driver.AnimationOp{{Kind: driver.AnimSet, Node: 1, Value: 120}})
	w.changedCanvases()
	d := &w.damage
	if d.whole || len(d.queued) > 0 || len(d.old) != 1 {
		t.Fatalf("the change queued whole %v, views %d, areas %d; want one area", d.whole, len(d.queued), len(d.old))
	}
	area := pixels(d.old[0], w.scale)
	if canvasArea := int64(ring.Width*ring.Height) * canvastest.Scale * canvastest.Scale; area.area()*4 > canvasArea {
		t.Errorf("the change queued %v, %d pixels of the canvas's %d", area, area.area(), canvasArea)
	}
	after := draw(nil)
	partial := draw([]rect{area})
	in := image.Rect(int(area.Left), int(area.Top), int(area.Right), int(area.Bottom))
	outside, inside := 0, 0
	for y := range after.Rect.Dy() {
		for x := range after.Rect.Dx() {
			a, b := after.RGBAAt(x, y), before.RGBAAt(x, y)
			if image.Pt(x, y).In(in) {
				if c := partial.RGBAAt(x, y); far(c, a) {
					inside++
					t.Logf("%d,%d: %v, whole %v", x, y, c, a)
				}
			} else if a != b {
				outside++
			}
		}
	}
	if outside > 0 {
		t.Errorf("the change moved %d pixels outside the area it queued", outside)
	}
	if inside > 0 {
		t.Errorf("drawing the area differs from a whole frame in %d of its pixels", inside)
	}
}

// far reports whether a and b differ by more than anti-aliasing may.
func far(a, b color.RGBA) bool {
	d := func(x, y uint8) bool { return int(x) > int(y)+3 || int(y) > int(x)+3 }
	return d(a.R, b.R) || d(a.G, b.G) || d(a.B, b.B) || d(a.A, b.A)
}

// TestPartialFrameWithNoAreasDrawsNothing checks that a partial frame
// whose areas are none, as when all it changes lies outside the window,
// skips the tree and leaves every pixel as it was.
func TestPartialFrameWithNoAreasDrawsNothing(t *testing.T) {
	g, err := devices()
	if err != nil {
		t.Skip(err)
	}
	const width, height = 40, 30
	w := &window{scale: canvastest.Scale, animator: driver.NewAnimator(nil)}
	root := &view{id: 1, kind: driver.KindView, frame: driver.Bounds{Size: driver.Size{Width: width, Height: height}},
		style: driver.ViewStyle{Opacity: 1, Background: driver.RGB(0xff0000)}}
	w.root, w.views = root.id, []*view{nil, root}
	m := measuring{w: w}
	m.visit(root, identity, 0, 0, rectF{0, 0, width, height}, true, false)
	img := drawImage(t, g, width, height, func(p *painter) {
		p.pushAreas([]rect{}, colorF{0, 0, 1, 1})
		if !p.skips(root) {
			t.Error("a frame with no areas draws the tree")
		}
		p.draw(root, identity, 0, 0)
		p.popAreas()
	}, w)
	white := color.RGBA{0xff, 0xff, 0xff, 0xff}
	for y := range img.Rect.Dy() {
		for x := range img.Rect.Dx() {
			if c := img.RGBAAt(x, y); far(c, white) {
				t.Fatalf("%d,%d: %v; want the white it had", x, y, c)
			}
		}
	}
}

// TestTransparentPartialFramesPixelsAndFilters draws a transparent tree into a
// persistent premultiplied-alpha Direct2D target (as a transparent window's
// swap chain buffer), then applies partial frames clearing to {0,0,0,0} and
// checks that:
//   - a distant view with FilterDropShadow is skipped by painter.skips,
//   - repeated partial frames over translucent views do not build up alpha,
//   - moving or hiding a view clears its old region back to alpha 0,
//   - multi-rect partial frames (aliased mask layer) touching a filtered view
//     (exercising flatten + SetTarget) match a fresh whole frame across BGRA.
func TestTransparentPartialFramesPixelsAndFilters(t *testing.T) {
	g, err := devices()
	if err != nil {
		t.Skip(err)
	}
	const width, height = 240, 80
	scale := float32(canvastest.Scale)
	pw, ph := uint32(width*canvastest.Scale), uint32(height*canvastest.Scale)
	props := bitmapProperties1{
		format: dxgiFormatBGRA, alphaMode: d2dAlphaPremultiplied,
		dpiX: 96 * scale, dpiY: 96 * scale, options: d2dBitmapTarget,
	}
	makeTarget := func() *comObject {
		var bmp *comObject
		if failed(g.dc.callSize(dcCreateBitmap, pw, ph, 0, 0, uintptr(unsafe.Pointer(&props)), uintptr(unsafe.Pointer(&bmp)))) {
			t.Fatal("no premultiplied target bitmap")
		}
		return bmp
	}
	persist := makeTarget()
	defer persist.release()
	reference := makeTarget()
	defer reference.release()

	w := &window{scale: float64(scale), animator: driver.NewAnimator(nil), transparent: true, baseComposed: true}
	root := &view{
		id: 1, kind: driver.KindView,
		frame: driver.Bounds{Size: driver.Size{Width: width, Height: height}},
		style: driver.ViewStyle{Opacity: 1},
	}
	// Translucent pill spanning the bar.
	pill := &view{
		id: 2, kind: driver.KindView, parent: root,
		frame: driver.Bounds{Origin: driver.Point{X: 8, Y: 8}, Size: driver.Size{Width: 224, Height: 64}},
		style: driver.ViewStyle{Opacity: 1, Background: driver.RGBA(0x1e3a5f, 0.5), CornerRadius: 12},
	}
	// Distant view with FilterDropShadow on the left.
	leftShadow := &view{
		id: 3, kind: driver.KindView, parent: pill,
		frame: driver.Bounds{Origin: driver.Point{X: 12, Y: 16}, Size: driver.Size{Width: 32, Height: 24}},
		style: driver.ViewStyle{
			Opacity: 1, Background: driver.RGB(0x22aa55), CornerRadius: 6,
			Effects: &driver.Effects{Filters: []driver.Filter{
				{Kind: driver.FilterDropShadow, Shadow: driver.BoxShadow{
					Offset: driver.Point{X: 2, Y: 3}, Blur: 4, Color: driver.RGBA(0, 0.6),
				}},
			}},
		},
	}
	// Second view with FilterDropShadow in the middle, touched in multi-rect step.
	midShadow := &view{
		id: 4, kind: driver.KindView, parent: pill,
		frame: driver.Bounds{Origin: driver.Point{X: 90, Y: 16}, Size: driver.Size{Width: 28, Height: 24}},
		style: driver.ViewStyle{
			Opacity: 1, Background: driver.RGBA(0xcc8822, 0.7), CornerRadius: 6,
			Effects: &driver.Effects{Filters: []driver.Filter{
				{Kind: driver.FilterDropShadow, Shadow: driver.BoxShadow{
					Offset: driver.Point{X: 2, Y: 2}, Blur: 4, Color: driver.RGBA(0, 0.5),
				}},
			}},
		},
	}
	// Moving/changing translucent badge on the right (partially outside the pill
	// so its departure must clear pixels back to alpha 0).
	mover := &view{
		id: 5, kind: driver.KindView, parent: root,
		frame: driver.Bounds{Origin: driver.Point{X: 184, Y: 2}, Size: driver.Size{Width: 20, Height: 20}},
		style: driver.ViewStyle{Opacity: 1, Background: driver.RGBA(0xee3333, 0.5), CornerRadius: 4},
	}
	pill.children = []*view{leftShadow, midShadow}
	root.children = []*view{pill, mover}
	w.root, w.views = root.id, []*view{nil, root, pill, leftShadow, midShadow, mover}

	measure := func() {
		m := measuring{w: w}
		m.visit(root, identity, 0, 0, rectF{0, 0, width, height}, true, false)
	}
	render := func(target *comObject, areas []rect, check func(*painter)) []byte {
		t.Helper()
		g.dc.call(dcSetTarget, target.ptr())
		g.dc.callF(rtSetDpi, 0b11, f32(96*scale), f32(96*scale))
		g.dc.call(rtBeginDraw)
		p := newPainter(w, g)
		p.targetWidth, p.targetHeight, p.targetAlpha = pw, ph, true
		clear := colorF{}
		if areas == nil {
			p.setTransform(identity)
			g.dc.call(rtClear, uintptr(unsafe.Pointer(&clear)))
		} else {
			p.pushAreas(areas, clear)
		}
		if check != nil {
			check(p)
		}
		p.draw(root, identity, 0, 0)
		p.release()
		if hr := g.dc.call(rtEndDraw, 0, 0); failed(hr) {
			t.Fatal(hresultError("EndDraw", hr))
		}
		g.dc.call(dcSetTarget, 0)
		pix := bitmapPixels(g.dc, target, pw, ph, scale)
		if len(pix) != int(pw*ph*4) {
			t.Fatalf("bitmapPixels returned %d bytes, want %d", len(pix), pw*ph*4)
		}
		return pix
	}
	compare := func(label string, got, want []byte) {
		t.Helper()
		diff := 0
		for i := range got {
			if d := int(got[i]) - int(want[i]); d > 2 || d < -2 {
				diff++
			}
		}
		if diff > 0 {
			t.Errorf("%s: %d BGRA bytes differ from a whole frame", label, diff)
		}
	}

	// Initial whole frame.
	measure()
	render(persist, nil, nil)

	// Step 1: repeated partial frames on the translucent mover at the same spot
	// must skip leftShadow and never build up alpha.
	area := pixels(mover.tree, float64(scale)).intersect(rect{0, 0, int32(pw), int32(ph)})
	for i := range 4 {
		mover.style.Background = driver.RGBA(0xee3333, 0.5)
		got := render(persist, []rect{area}, func(p *painter) {
			if !p.skips(leftShadow) {
				t.Errorf("repeat %d: distant FilterDropShadow view was not skipped", i)
			}
			if !p.skips(midShadow) {
				t.Errorf("repeat %d: distant mid FilterDropShadow view was not skipped", i)
			}
		})
		want := render(reference, nil, nil)
		compare("repeated translucent partial frame", got, want)
	}

	// Step 2: move mover away AND change midShadow's color in a multi-rect
	// partial frame (len(areas) > 1 -> aliased layer + flatten in drawFiltered).
	oldMover := mover.tree
	oldMid := midShadow.tree
	mover.frame.Origin = driver.Point{X: 210, Y: 54}
	midShadow.style.Background = driver.RGBA(0x33aaee, 0.65)
	measure()
	multi := merged([]rect{
		pixels(oldMover, float64(scale)).intersect(rect{0, 0, int32(pw), int32(ph)}),
		pixels(mover.tree, float64(scale)).intersect(rect{0, 0, int32(pw), int32(ph)}),
		pixels(oldMid, float64(scale)).intersect(rect{0, 0, int32(pw), int32(ph)}),
		pixels(midShadow.tree, float64(scale)).intersect(rect{0, 0, int32(pw), int32(ph)}),
	})
	if len(multi) < 2 {
		t.Fatalf("expected >= 2 disjoint damage rects, got %v", multi)
	}
	got := render(persist, multi, func(p *painter) {
		if !p.skips(leftShadow) {
			t.Error("multi-rect partial frame did not skip distant FilterDropShadow view")
		}
		if p.skips(midShadow) {
			t.Error("multi-rect partial frame skipped changed FilterDropShadow view")
		}
	})
	want := render(reference, nil, nil)
	compare("moved + filtered multi-rect partial frame", got, want)
	// Old mover top pixels (y=4 in points, outside the pill at y>=8) must be alpha 0.
	oldPx := (int(4*scale)*int(pw) + int(190*scale)) * 4
	if got[oldPx+3] != 0 {
		t.Errorf("old mover pixel alpha = %d, want 0 (left behind)", got[oldPx+3])
	}

	// Step 3: hide mover completely; its last position must clear back to alpha 0.
	lastMover := mover.tree
	mover.style.Hidden = true
	measure()
	hideArea := pixels(lastMover, float64(scale)).intersect(rect{0, 0, int32(pw), int32(ph)})
	got = render(persist, []rect{hideArea}, func(p *painter) {
		if !p.skips(leftShadow) {
			t.Error("hide partial frame did not skip distant FilterDropShadow view")
		}
	})
	want = render(reference, nil, nil)
	compare("hidden view partial frame", got, want)
	gonePx := (int(73*scale)*int(pw) + int(220*scale)) * 4
	if got[gonePx+3] != 0 {
		t.Errorf("hidden mover pixel alpha = %d, want 0 (left behind)", got[gonePx+3])
	}
}

// TestPartialRedrawOverGlassMatchesWholeFrame verifies issue #3919:
// updating children inside a Liquid Glass view (GlassRegular with a translucent
// background over a wallpaper in a transparent panel) via partial redraws must
// match a fresh whole frame pixel-for-pixel in both light and dark appearances,
// without visible rectangles or color drift across repeated updates, while
// leaving distant glass cards skipped.
func TestPartialRedrawOverGlassMatchesWholeFrame(t *testing.T) {
	g, err := devices()
	if err != nil {
		t.Skip(err)
	}
	const width, height = 520, 200
	const scale = float32(1)
	const pw, ph = uint32(width), uint32(height)
	client := rect{0, 0, width, height}

	props := bitmapProperties1{
		format: dxgiFormatBGRA, alphaMode: d2dAlphaPremultiplied,
		dpiX: 96 * scale, dpiY: 96 * scale, options: d2dBitmapTarget,
	}
	makeTarget := func() *comObject {
		var bmp *comObject
		if failed(g.dc.callSize(dcCreateBitmap, pw, ph, 0, 0, uintptr(unsafe.Pointer(&props)), uintptr(unsafe.Pointer(&bmp)))) {
			t.Fatal("no premultiplied target bitmap")
		}
		return bmp
	}

	makeRingDrawing := func(progress float32, stroke driver.Color) *driver.Drawing {
		d := driver.NewDrawing(nil)
		d.SetStrokeColor(stroke).SetLineWidth(4).BeginPath()
		d.MoveTo(4, 18)
		d.LineTo(4+progress*28, 18)
		d.Stroke()
		return d
	}

	for _, tc := range []struct {
		name string
		dark bool
		bg   driver.Color
	}{
		{name: "light", dark: false, bg: driver.RGBA(0xffffff, 0.25)},
		{name: "dark", dark: true, bg: driver.RGBA(0x000000, 0.25)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buffers := [2]*comObject{makeTarget(), makeTarget()}
			defer buffers[0].release()
			defer buffers[1].release()
			reference := makeTarget()
			defer reference.release()

			w := &window{
				scale:        float64(scale),
				animator:     driver.NewAnimator(nil),
				transparent:  true,
				baseComposed: true,
				env:          driver.Environment{Dark: tc.dark},
			}
			root := &view{
				id: 1, kind: driver.KindView,
				frame: driver.Bounds{Size: driver.Size{Width: width, Height: height}},
				style: driver.ViewStyle{Opacity: 1},
			}
			// Colorful gradient wallpaper spanning both bright and dark tones.
			wallpaper := &view{
				id: 2, kind: driver.KindView, parent: root,
				frame: driver.Bounds{Size: driver.Size{Width: width, Height: height}},
				style: driver.ViewStyle{
					Opacity: 1,
					Effects: &driver.Effects{
						Gradients: []driver.GradientPaint{{
							Kind: driver.GradientLinear,
							X0:   0, Y0: 0, X1: 1, Y1: 1,
							Stops: []driver.GradientStop{
								{Offset: 0, Color: driver.RGB(0x3090e8)},
								{Offset: 0.5, Color: driver.RGB(0xe6b85c)},
								{Offset: 1, Color: driver.RGB(0x1f3458)},
							},
						}},
					},
				},
			}
			card1 := &view{
				id: 3, kind: driver.KindView, parent: root,
				frame: driver.Bounds{Origin: driver.Point{X: 20, Y: 20}, Size: driver.Size{Width: 200, Height: 160}},
				style: driver.ViewStyle{
					Opacity:      1,
					Glass:        driver.GlassRegular,
					Background:   tc.bg,
					CornerRadius: 16,
				},
			}
			defer func() { card1.glass.release() }()
			metric := &view{
				id: 4, kind: driver.KindView, parent: card1,
				frame: driver.Bounds{Origin: driver.Point{X: 24, Y: 24}, Size: driver.Size{Width: 48, Height: 22}},
				style: driver.ViewStyle{Opacity: 1, Background: driver.RGBA(0x2266cc, 0.85), CornerRadius: 4},
			}
			ring := &view{
				id: 5, kind: driver.KindCanvas, parent: card1,
				frame:   driver.Bounds{Origin: driver.Point{X: 110, Y: 24}, Size: driver.Size{Width: 40, Height: 36}},
				style:   driver.ViewStyle{Opacity: 1},
				drawing: makeRingDrawing(0.4, driver.RGB(0x22aa66)),
			}
			defer func() { ring.drawing.Release() }()
			// Distant glass card that should be skipped when only card1 updates.
			card2 := &view{
				id: 6, kind: driver.KindView, parent: root,
				frame: driver.Bounds{Origin: driver.Point{X: 300, Y: 20}, Size: driver.Size{Width: 160, Height: 160}},
				style: driver.ViewStyle{
					Opacity:      1,
					Glass:        driver.GlassRegular,
					Background:   tc.bg,
					CornerRadius: 16,
				},
			}
			defer func() { card2.glass.release() }()
			// Distant non-glass badge for multi-rect partial frames (areaClip == 2).
			badge := &view{
				id: 7, kind: driver.KindView, parent: root,
				frame: driver.Bounds{Origin: driver.Point{X: 480, Y: 160}, Size: driver.Size{Width: 24, Height: 24}},
				style: driver.ViewStyle{Opacity: 1, Background: driver.RGBA(0xdd4444, 0.7), CornerRadius: 6},
			}
			card1.children = []*view{metric, ring}
			root.children = []*view{wallpaper, card1, card2, badge}
			w.root = root.id
			w.views = []*view{nil, root, wallpaper, card1, metric, ring, card2, badge}

			render := func(target *comObject, areas []rect, check func(*painter)) []byte {
				t.Helper()
				g.dc.call(dcSetTarget, target.ptr())
				g.dc.callF(rtSetDpi, 0b11, f32(96*scale), f32(96*scale))
				g.dc.call(rtBeginDraw)
				p := newPainter(w, g)
				p.targetWidth, p.targetHeight, p.targetAlpha = pw, ph, true
				clear := colorF{}
				if areas == nil {
					p.setTransform(identity)
					g.dc.call(rtClear, uintptr(unsafe.Pointer(&clear)))
				} else {
					p.pushAreas(areas, clear)
				}
				if check != nil {
					check(p)
				}
				p.draw(root, identity, 0, 0)
				p.release()
				if hr := g.dc.call(rtEndDraw, 0, 0); failed(hr) {
					t.Fatal(hresultError("EndDraw", hr))
				}
				g.dc.call(dcSetTarget, 0)
				pix := bitmapPixels(g.dc, target, pw, ph, scale)
				if len(pix) != int(pw*ph*4) {
					t.Fatalf("bitmapPixels returned %d bytes, want %d", len(pix), pw*ph*4)
				}
				return pix
			}
			compare := func(label string, got, want []byte) {
				t.Helper()
				diff := 0
				maxDelta := 0
				for i := range got {
					d := int(got[i]) - int(want[i])
					if d < 0 {
						d = -d
					}
					maxDelta = max(maxDelta, d)
					if d > 2 {
						diff++
					}
				}
				if diff > 0 {
					t.Errorf("%s: %d BGRA bytes differ from whole frame (max delta %d)", label, diff, maxDelta)
				}
			}

			// Frame 0: initial whole frame into buffer 0.
			_, _, _, drawAll := w.frameDamage(client, true)
			if !drawAll {
				t.Fatal("initial frame was not whole")
			}
			render(buffers[0], nil, nil)
			if card1.glass == nil {
				t.Skip("Direct3D Liquid Glass shaders unavailable on this adapter")
			}

			// Frame 1: first update draws whole into buffer 1 (lastWhole == true).
			metric.style.Background = driver.RGBA(0x3377dd, 0.85)
			w.redrawView(metric)
			_, _, changedAll, drawAll := w.frameDamage(client, false)
			if changedAll || !drawAll {
				t.Fatalf("frame 1: changedAll=%v drawAll=%v, want false/true", changedAll, drawAll)
			}
			render(buffers[1], nil, nil)

			// Frames 2..7: repeated partial updates inside card1 (varying child size,
			// alternating metric & canvas, plus a multi-rect frame touching badge).
			colors := []driver.Color{
				driver.RGBA(0xcc4422, 0.85),
				driver.RGBA(0x228844, 0.85),
				driver.RGBA(0x8833cc, 0.85),
				driver.RGBA(0xcc8811, 0.85),
				driver.RGBA(0x2266cc, 0.85),
				driver.RGBA(0xdd2266, 0.85),
			}
			widths := []driver.Points{56, 42, 64, 48, 52, 44}
			for step := range 6 {
				frame := step + 2
				multiRect := step == 4
				if step%2 == 0 {
					metric.frame.Size.Width = widths[step]
					metric.style.Background = colors[step]
					w.redrawView(metric)
				} else {
					ring.drawing.Release()
					ring.drawing = makeRingDrawing(0.2+0.12*float32(step), colors[step])
					w.redrawView(ring)
				}
				if multiRect {
					badge.style.Background = colors[step]
					w.redrawView(badge)
				}
				_, drawn, changedAll, drawAll := w.frameDamage(client, false)
				if changedAll || drawAll {
					t.Fatalf("step %d: expected partial frame, got changedAll=%v drawAll=%v", step, changedAll, drawAll)
				}
				if multiRect && len(drawn) < 2 {
					t.Fatalf("step %d: expected multi-rect drawn areas, got %v", step, drawn)
				}
				got := render(buffers[frame%2], drawn, func(p *painter) {
					if !p.skips(card2) {
						t.Errorf("step %d: distant glass card2 was not skipped (drawn=%v)", step, drawn)
					}
				})
				want := render(reference, nil, nil)
				compare("glass partial redraw step "+string(rune('0'+step)), got, want)
			}
		})
	}
}
