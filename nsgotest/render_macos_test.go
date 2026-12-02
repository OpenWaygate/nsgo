//go:build (darwin && !ios) || windows || (linux && !android)

package nsgotest

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/canvastest"
	"golang.org/x/image/font/sfnt"
)

func requireWindowlessHost(t *testing.T) {
	t.Helper()
	if PlatformTextEngine() == nil {
		t.Skip("no windowless text/canvas engine available on this host")
	}
}

func TestWindowlessCanvasSamples(t *testing.T) {
	requireWindowlessHost(t)
	for _, sample := range canvastest.Samples(PlatformTextEngine(), canvastest.Logo("..")) {
		t.Run(sample.Name, func(t *testing.T) {
			d := &core.Drawing{}
			d.SetFillColor(core.RGB(0xffffff)).FillRect(0, 0, float32(sample.Width), float32(sample.Height))
			d.Ops = append(d.Ops, sample.Drawing.Ops...)
			d.Images = sample.Drawing.Images
			d.Sprites = sample.Drawing.Sprites
			img, err := Render(d, core.Size{Width: core.Points(sample.Width), Height: core.Points(sample.Height)}, canvastest.Scale)
			if err != nil {
				t.Fatal(err)
			}
			for _, failure := range sample.Check(img) {
				t.Error(failure)
			}
		})
	}
}

func TestWindowlessScaleAndTransparency(t *testing.T) {
	requireWindowlessHost(t)
	draw := func(s float32) *core.Drawing {
		d := &core.Drawing{}
		d.SetFillColor(core.RGBA(0xff0000, 0.5)).FillRect(2*s, 3*s, 4*s, 5*s)
		return d
	}
	a, err := Render(draw(1), core.Size{Width: 12, Height: 12}, 3)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Render(draw(3), core.Size{Width: 36, Height: 36}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Pix, b.Pix) {
		t.Fatal("scale differs from recording the same drawing three times as large")
	}
	if a.RGBAAt(0, 0) != (color.RGBA{}) || a.RGBAAt(9, 12) != (color.RGBA{128, 0, 0, 128}) {
		t.Fatalf("transparent/premultiplied pixels = %v / %v", a.RGBAAt(0, 0), a.RGBAAt(9, 12))
	}
}

func TestWindowlessImagesAndFailures(t *testing.T) {
	requireWindowlessHost(t)
	pixels := image.NewRGBA(image.Rect(4, 5, 6, 7))
	for y := 5; y < 7; y++ {
		for x := 4; x < 6; x++ {
			pixels.SetRGBA(x, y, color.RGBA{0, 255, 0, 255})
		}
	}
	d := &core.Drawing{}
	d.DrawImageIn(core.ImageSource{Pixels: pixels}, 0, 0, 4, 4)
	off := &driver.OffscreenCanvas{ID: 1, Version: 1, Size: core.Size{Width: 4, Height: 4}, Scale: 1, Drawing: d}
	outer := &core.Drawing{}
	outer.DrawImageIn(core.ImageSource{Offscreen: off}, 0, 0, 4, 4)
	img, err := Render(outer, core.Size{Width: 4, Height: 4}, 1)
	if err != nil || img.RGBAAt(2, 2) != (color.RGBA{0, 255, 0, 255}) {
		t.Fatalf("nested pixels = %v, error = %v", img, err)
	}
	cycle := &core.Drawing{}
	cycle.DrawImage(core.ImageSource{Offscreen: off}, 0, 0)
	off.Drawing = cycle
	if _, err := Render(cycle, core.Size{Width: 4, Height: 4}, 1); err == nil {
		t.Fatal("offscreen cycle did not fail")
	}
	bad := &core.Drawing{}
	bad.DrawImage(core.ImageSource{Data: []byte("not an image")}, 0, 0)
	if _, err := Render(bad, core.Size{Width: 4, Height: 4}, 1); err == nil {
		t.Fatal("invalid image did not fail")
	}
	for _, scale := range []float64{0, -1, math.NaN(), math.Inf(1), 1e10} {
		if _, err := Render(d, core.Size{Width: 4, Height: 4}, scale); err == nil {
			t.Errorf("invalid scale %v did not fail", scale)
		}
	}
}

func TestWindowlessConcurrentImageRenders(t *testing.T) {
	requireWindowlessHost(t)
	var jobs sync.WaitGroup
	errors := make(chan error, 4)
	for i := range 4 {
		jobs.Go(func() {
			want := color.RGBA{R: uint8(40 + i*30), G: 90, B: 120, A: 255}
			pixels := image.NewRGBA(image.Rect(0, 0, 1, 1))
			pixels.SetRGBA(0, 0, want)
			var encoded bytes.Buffer
			if err := png.Encode(&encoded, pixels); err != nil {
				errors <- err
				return
			}
			d := &core.Drawing{}
			d.DrawImageIn(core.ImageSource{Data: encoded.Bytes()}, 0, 0, 8, 8)
			for range 4 {
				img, err := Render(d, core.Size{Width: 8, Height: 8}, 1)
				if err != nil {
					errors <- err
					return
				}
				if got := img.RGBAAt(4, 4); got != want {
					errors <- fmt.Errorf("render %d: pixel = %v, want %v", i, got, want)
					return
				}
			}
		})
	}
	jobs.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
}

// One image drawn with alternating tints, with and without an explicit size, renders each tint (#2807).
func TestWindowlessAlternatingTints(t *testing.T) {
	requireWindowlessHost(t)
	tints := []core.Color{core.RGB(0xff0000), core.RGB(0x00ff00), core.RGB(0xff0000), core.RGB(0x00ff00)}
	want := []color.RGBA{{255, 0, 0, 255}, {0, 255, 0, 255}, {255, 0, 0, 255}, {0, 255, 0, 255}}
	for _, size := range []core.Size{{}, {Width: 4, Height: 4}} {
		px := image.NewRGBA(image.Rect(0, 0, 8, 8))
		for i := range px.Pix {
			px.Pix[i] = 0xff
		}
		src := core.ImageSource{Pixels: px, Size: size}
		d := &core.Drawing{}
		for i, c := range tints {
			d.DrawTintedImageIn(src, c, float32(i*8), 0, 8, 8)
		}
		img, err := Render(d, core.Size{Width: 32, Height: 8}, 1)
		if err != nil {
			t.Fatalf("size %v: %v", size, err)
		}
		for i, w := range want {
			if got := img.RGBAAt(i*8+4, 4); got != w {
				t.Errorf("size %v: draw %d pixel = %v, want %v", size, i, got, w)
			}
		}
	}
}

func TestWindowlessRegisteredFontAndMetrics(t *testing.T) {
	requireWindowlessHost(t)
	data, err := os.ReadFile("../base/formula/fonts/NewCMMath-Book.otf")
	if err != nil {
		t.Fatal(err)
	}
	font, err := sfnt.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	var buf sfnt.Buffer
	nameID := sfnt.NameIDFamily
	if runtime.GOOS == "darwin" {
		nameID = sfnt.NameIDPostScript
	}
	family, err := font.Name(&buf, nameID)
	if err != nil {
		t.Fatal(err)
	}
	var glyph rune
	for code := rune(0xe000); code <= 0xf8ff; code++ {
		index, err := font.GlyphIndex(&buf, code)
		if err == nil && index != 0 {
			glyph = code
			break
		}
	}
	if glyph == 0 {
		t.Fatal("the fixture has no Private Use Area glyph")
	}
	f := core.Font{Family: family, Size: 32}
	fallback := &core.Drawing{}
	fallback.SetFillColor(core.RGB(0)).FillText(string(glyph), 10, 40, core.Font{Family: "NSGo Missing PUA Font", Size: 32})
	before, err := Render(fallback, core.Size{Width: 100, Height: 60}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterFont(data); err != nil {
		t.Fatal(err)
	}
	native := PlatformTextEngine()
	var drawing *core.Drawing
	var metrics core.TextMetrics
	app := Start(t, func(cx *core.Scope) core.Node {
		canvas := core.Canvas{TestID: "page", Style: core.Style{Width: core.Pt(100), Height: core.Pt(60)}, Draw: func(d *core.Drawing, _ core.Size) {
			drawing = d
			metrics = d.TextMetrics(string(glyph), f)
			d.SetFillColor(core.RGB(0)).FillText(string(glyph), 10, 40, f)
		}}
		return core.View{Style: core.Style{AlignItems: core.AlignStart}, Children: []core.Node{
			core.Text{Content: string(glyph), TestID: "native-text", Style: core.Style{FontFamily: family, FontSize: 32}}, canvas,
		}}
	}, TextEngine(native))
	if app.Query("id:page") == nil || drawing == nil || metrics.Width <= 0 {
		t.Fatalf("native canvas metrics = %+v", metrics)
	}
	direct := driver.NewDrawing(native).TextMetrics(string(glyph), core.Font{Family: family, Size: 32})
	if metrics != direct {
		t.Fatalf("headless native metrics = %+v, direct native metrics = %+v", metrics, direct)
	}
	if width := app.Find("id:native-text").Frame.Size.Width; math.Abs(float64(width)-math.Ceil(float64(direct.Width))) > 0.01 {
		t.Fatalf("headless text width = %v, native width = %v", width, direct.Width)
	}
	img, err := Render(drawing, core.Size{Width: 100, Height: 60}, 1)
	if err != nil {
		t.Fatal(err)
	}
	ink := 0
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 0 {
			ink++
		}
	}
	if ink == 0 {
		t.Fatal("registered PUA glyph drew no pixels")
	}
	if bytes.Equal(before.Pix, img.Pix) {
		t.Fatalf("font %q glyph %U rendered the same pixels as a missing family", family, glyph)
	}
}

func TestWindowlessScopeRenderDrawingService(t *testing.T) {
	requireWindowlessHost(t)
	logo := canvastest.Logo("..")
	var got image.Image
	var gotErr error
	var canRender bool
	app := Start(t, func(cx *core.Scope) core.Node {
		canRender = cx.Env().CanRenderDrawings()
		return core.Canvas{
			TestID: "score",
			Style:  core.Style{Width: core.Pt(120), Height: core.Pt(80)},
			Draw: func(d *core.Drawing, size core.Size) {
				grad := core.CanvasLinear(0, 0, float32(size.Width), 0,
					core.GradientStop{Offset: 0, Color: core.RGB(0x2563eb)},
					core.GradientStop{Offset: 1, Color: core.RGB(0x10b981)},
				)
				d.SetFillGradient(grad).FillRect(0, 0, float32(size.Width), float32(size.Height))
				d.BeginPath().MoveTo(10, 60).LineTo(110, 60).SetStrokeColor(core.RGB(0xffffff)).SetLineWidth(2).Stroke()
				d.SetFillColor(core.RGB(0xffffff)).FillText("NSGo", 12, 34, core.Font{Size: 20})
				d.DrawImageIn(core.ImageSource{Data: logo}, 76, 8, 32, 32)
				cx.RenderDrawing(d, size, 2, func(img image.Image, err error) {
					got, gotErr = img, err
				})
			},
		}
	}, TextEngine(PlatformTextEngine()))
	app.Advance(0)
	if !canRender {
		t.Fatal("Env.CanRenderDrawings() = false on a host with a windowless player")
	}
	if gotErr != nil || got == nil {
		t.Fatalf("RenderDrawing failed: img=%v err=%v", got, gotErr)
	}
	if got.Bounds() != image.Rect(0, 0, 240, 160) {
		t.Fatalf("bounds = %v, want 240x160", got.Bounds())
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, got); err != nil {
		t.Fatalf("png.Encode failed: %v", err)
	}
	decoded, err := png.Decode(&encoded)
	if err != nil {
		t.Fatalf("png.Decode failed: %v", err)
	}
	left := color.RGBAModel.Convert(decoded.At(4, 150)).(color.RGBA)
	right := color.RGBAModel.Convert(decoded.At(235, 150)).(color.RGBA)
	if left.B <= left.G || right.G <= right.B {
		t.Fatalf("gradient pixels unexpected: left=%v right=%v", left, right)
	}
}

func TestWindowlessTextBoxWrapsAndCenters(t *testing.T) {
	requireWindowlessHost(t)
	const w, h = 200, 120
	font := core.Font{Size: 20}
	text := "The quick brown fox jumps over the lazy dog"
	d := core.NewDrawing(PlatformTextEngine())
	lines := d.WrapText(text, w-20, font)
	if len(lines) < 2 {
		t.Fatalf("lines = %+v, want the text wrapped", lines)
	}
	for _, l := range lines {
		if lw := d.MeasureText(strings.TrimSpace(l.Text), font); lw > w-20+0.5 {
			t.Fatalf("line %q is %v wide, past %v", l.Text, lw, w-20)
		}
	}
	d.SetFillColor(core.RGB(0)).SetTextAlign(core.TextAlignCenter).FillTextBox(text, 10, 10, w-20, font)
	img, err := Render(d, core.Size{Width: w, Height: h}, 1)
	if err != nil {
		t.Fatal(err)
	}
	minX, maxX, maxY := w, -1, -1
	for y := range h {
		for x := range w {
			if img.RGBAAt(x, y).A != 0 {
				minX, maxX, maxY = min(minX, x), max(maxX, x), max(maxY, y)
			}
		}
	}
	if maxX < 0 {
		t.Fatal("the text box drew no pixels")
	}
	if left, right := minX-10, w-10-1-maxX; left < 0 || right < 0 || math.Abs(float64(left-right)) > 3 {
		t.Fatalf("ink spans x %d–%d, want it centered in 10–%d", minX, maxX, w-10)
	}
	last := lines[len(lines)-1].Bounds
	if bottom := 10 + int(last.Origin.Y+last.Size.Height); maxY > bottom+1 {
		t.Fatalf("ink reaches y %d, below the last line's bottom %d", maxY, bottom)
	}
}

func TestWindowlessTextAlignsRightAndLeft(t *testing.T) {
	requireWindowlessHost(t)
	const w, h = 200, 40
	font := core.Font{Size: 20}
	// ink is the horizontal span of the pixels a text drew.
	ink := func(align core.TextAlign, text string, x float32) (int, int) {
		t.Helper()
		d := core.NewDrawing(PlatformTextEngine())
		d.SetFillColor(core.RGB(0)).SetTextAlign(align).FillText(text, x, 28, font)
		img, err := Render(d, core.Size{Width: w, Height: h}, 1)
		if err != nil {
			t.Fatal(err)
		}
		minX, maxX := w, -1
		for y := range h {
			for x := range w {
				if img.RGBAAt(x, y).A != 0 {
					minX, maxX = min(minX, x), max(maxX, x)
				}
			}
		}
		if maxX < 0 {
			t.Fatalf("%v text drew no pixels", align)
		}
		return minX, maxX
	}
	if minX, maxX := ink(core.TextAlignRight, "Hello", 190); maxX > 190 || maxX < 185 || minX < 100 {
		t.Fatalf("right-aligned ink spans x %d–%d, want it ending at 190", minX, maxX)
	}
	endMin, endMax := ink(core.TextAlignEnd, "Hello", 190)
	if rightMin, rightMax := ink(core.TextAlignRight, "Hello", 190); rightMin != endMin || rightMax != endMax {
		t.Fatalf("right-aligned ink spans x %d–%d, end-aligned %d–%d", rightMin, rightMax, endMin, endMax)
	}
	if minX, maxX := ink(core.TextAlignLeft, "שלום", 10); minX < 10 || minX > 15 || maxX > 100 {
		t.Fatalf("left-aligned right-to-left ink spans x %d–%d, want it starting at 10", minX, maxX)
	}
}

// TestWindowlessGeometricTextMovesSmoothly moves text a quarter pixel a
// frame both ways: its ink follows evenly, and its fill stays on its
// stroke, where glyphs snapped to the pixel grid would jump.
func TestWindowlessGeometricTextMovesSmoothly(t *testing.T) {
	requireWindowlessHost(t)
	const w, h, scale, step = 120, 60, 2, 0.25 // step in pixels
	font := core.Font{Size: 24}
	centroid := func(at float32, stroke bool) (float64, float64) {
		t.Helper()
		d := core.NewDrawing(PlatformTextEngine())
		d.SetTextRendering(core.TextRenderingGeometricPrecision)
		if stroke {
			d.SetStrokeColor(core.RGB(0)).SetLineWidth(1).StrokeText("Hg", 20+at, 40+at, font)
		} else {
			d.SetFillColor(core.RGB(0)).FillText("Hg", 20+at, 40+at, font)
		}
		img, err := Render(d, core.Size{Width: w, Height: h}, scale)
		if err != nil {
			t.Fatal(err)
		}
		var sum, sx, sy float64
		for y := range h * scale {
			for x := range w * scale {
				a := float64(img.RGBAAt(x, y).A)
				sum, sx, sy = sum+a, sx+a*float64(x), sy+a*float64(y)
			}
		}
		if sum == 0 {
			t.Fatalf("text at +%v drew no pixels", at)
		}
		return sx / sum, sy / sum
	}
	var lastX, lastY, firstDX, firstDY float64
	for i := range 9 {
		at := float32(i) * step / scale
		x, y := centroid(at, false)
		sx, sy := centroid(at, true)
		if i > 0 {
			if dx, dy := x-lastX, y-lastY; math.Abs(dx-step) > 0.1 || math.Abs(dy-step) > 0.1 {
				t.Errorf("frame %d moved the fill's ink by (%.3f, %.3f) pixels, want (%v, %v)", i, dx, dy, step, step)
			}
			if dx, dy := sx-x-firstDX, sy-y-firstDY; math.Abs(dx) > 0.1 || math.Abs(dy) > 0.1 {
				t.Errorf("frame %d moved the stroke (%.3f, %.3f) pixels off the fill", i, dx, dy)
			}
		} else {
			firstDX, firstDY = sx-x, sy-y
		}
		lastX, lastY = x, y
	}
}

// Translucent draws under shadows of different colors, and others beside them without one, rendered at once, match their renders one at a time (#3030).
func TestWindowlessConcurrentShadowedRenders(t *testing.T) {
	requireWindowlessHost(t)
	const n = 32
	drawings := make([]*core.Drawing, n)
	for i := range drawings {
		d := &core.Drawing{}
		d.SetAlpha(0.5 + float32(i%4)*0.1)
		if i%3 != 2 {
			d.SetShadow(core.RGBA(uint32(i*0x0b3a71)&0xffffff, 0.6), 2, 3, 6)
		}
		d.SetFillColor(core.RGBA(0x3080e0, 1-float32(i%2)*0.3))
		for k := range 4 {
			d.BeginPath().RoundRect(4+float32(k*14), 6+float32(i%5), 10, 20, 4).Fill()
		}
		drawings[i] = d
	}
	size := core.Size{Width: 64, Height: 40}
	want := make([][]byte, n)
	for i, d := range drawings {
		img, err := Render(d, size, 2)
		if err != nil {
			t.Fatal(err)
		}
		want[i] = img.Pix
	}
	for round := range 16 {
		got := make([][]byte, n)
		var jobs sync.WaitGroup
		for i, d := range drawings {
			jobs.Go(func() {
				if img, err := Render(d, size, 2); err == nil {
					got[i] = img.Pix
				}
			})
		}
		jobs.Wait()
		for i := range got {
			if !bytes.Equal(got[i], want[i]) {
				t.Errorf("round %d: drawing %d differs from its serial render", round, i)
			}
		}
	}
}
