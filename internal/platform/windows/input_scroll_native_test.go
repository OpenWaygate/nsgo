//go:build windows

package windows

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

// Native and app-drawn scrollbars must move RichEdit itself, without changing
// its selection or treating a thumb drag as another app scroll command (#2803).
func TestRichEditScrollToAndScrollbar(t *testing.T) {
	if testing.Short() {
		t.Skip("opens a window")
	}
	ready := make(chan struct{}, 1)
	scrolls := make(chan core.Points, 64)
	hwnd := startApp(t, "nsgo-input-scrollbar", func(cx *core.Scope) core.Node {
		text := core.NewSignal(cx, "")
		return core.Input{Value: text.Get, OnChange: text.Set, Multiline: true, AutoFocus: true,
			OnFocus: func() {
				select {
				case ready <- struct{}{}:
				default:
				}
			},
			OnScroll: func(e core.ScrollEvent) {
				select {
				case scrolls <- e.Offset.Y:
				default:
				}
			},
			Style: core.Style{Width: core.Pt(480), Height: core.Pt(240), FontSize: 16, LineHeight: 24,
				BorderWidth: 2, Padding: core.Edges{Top: 8, Right: 14, Bottom: 10, Left: 14}},
		}
	}, 520, 420)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("field did not gain focus")
	}
	windows[hwnd].engine.Sync()
	drain := func() []core.Points {
		var out []core.Points
		for {
			select {
			case y := <-scrolls:
				out = append(out, y)
			default:
				return out
			}
		}
	}
	var start, end int
	var content float32
	var okInit bool
	onMain(t, hwnd, func(w *window) {
		w.applyBatches()
		in := w.focusedField()
		if in == nil || in.ensureRichEdit() == nil {
			t.Error("focused field did not initialize RichEdit")
			return
		}
		in.insert(strings.Repeat("Synthetic paragraph: scrolling must move the native text.\n\n", 60) + "Last line.")
		w.editKey(vkEnd, true, false, false)
		w.redrawAll()
		w.paint()
		start, end = in.re.getSel()
		var ok bool
		_, content, ok = in.re.vScrollMetrics()
		if !ok || content <= in.height {
			t.Error("expected overflowing RichEdit text")
			return
		}
		okInit = true
	})
	if !okInit {
		return
	}
	windows[hwnd].engine.Sync()
	onMain(t, hwnd, func(w *window) { w.applyBatches() })
	windows[hwnd].engine.Sync()
	drain()

	check := func(in *textInput, stage string, want float32) float32 {
		t.Helper()
		got, _, ok := in.re.vScrollMetrics()
		if !ok || math.Abs(float64(got-want)) > 1 {
			t.Errorf("%s: native offset %.1f, want %.1f (metrics %v)", stage, got, want, ok)
		}
		if math.Abs(float64(in.scroll-got)) > 1 || math.Abs(float64(in.lastScroll.Y)-float64(got)) > 1 {
			t.Errorf("%s: native %.1f, cached %.1f, reported %.1f", stage, got, in.scroll, in.lastScroll.Y)
		}
		if s, e := in.re.getSel(); s != start || e != end {
			t.Errorf("%s: selection changed from %d..%d to %d..%d", stage, start, end, s, e)
		}
		return got
	}

	var wantScrolls []float32
	onMain(t, hwnd, func(w *window) {
		in := w.focusedField()
		prevShown := in.v.barShown
		in.v.barAlpha = 0
		applied := in.scrollApplied
		targets := []driver.Points{100, 100, -100, 1e6}
		for _, y := range targets {
			w.apply(&driver.MountBatch{Root: w.root, Items: []driver.MountItem{
				{Kind: driver.ItemScrollTo, ID: in.v.id, Point: driver.Point{Y: y}},
			}})
			wantScrolls = append(wantScrolls, check(in, "ScrollTo", min(max(float32(y), 0), content-in.height)))
		}
		if in.scrollApplied != applied+uint32(len(targets)) || in.lastScrollApplied != in.scrollApplied {
			t.Errorf("scroll commands: applied %d, reported %d, want %d", in.scrollApplied, in.lastScrollApplied, applied+uint32(len(targets)))
		}
		if in.v.barAlpha != 0 || !in.v.barShown.Equal(prevShown) {
			t.Errorf("app ScrollTo flashed the overlay indicator: barAlpha=%v, barShown=%v -> %v", in.v.barAlpha, prevShown, in.v.barShown)
		}
	})
	windows[hwnd].engine.Sync()
	gotScrolls := drain()
	if len(gotScrolls) != len(wantScrolls) {
		t.Errorf("ScrollTo fired OnScroll %d times (%v), want %d (%v)", len(gotScrolls), gotScrolls, len(wantScrolls), wantScrolls)
	} else {
		for i, want := range wantScrolls {
			if math.Abs(float64(gotScrolls[i])-float64(want)) > 1 {
				t.Errorf("ScrollTo OnScroll[%d] = %.1f, want %.1f", i, gotScrolls[i], want)
			}
		}
	}

	var final float32
	onMain(t, hwnd, func(w *window) {
		in := w.focusedField()
		applied := in.scrollApplied
		before, _, _ := in.re.vScrollMetrics()
		thumb, _, visible := in.bar().Indicator()
		if !visible {
			t.Error("expected a visible input scrollbar")
			return
		}
		bounds, _ := w.surfaceBounds(in.v)
		box := in.paddingBox()
		at := driver.Point{
			X: bounds.Origin.X + driver.Points(box.left) + thumb.Origin.X + thumb.Size.Width/2,
			Y: bounds.Origin.Y + driver.Points(box.top) + thumb.Origin.Y + thumb.Size.Height/2,
		}
		w.showBar(in.v)
		if !w.pressBar(at) {
			t.Error("pressing the visible input thumb did not start a scrollbar drag")
		} else {
			check(in, "grab thumb", before)
			at.Y -= 60
			w.dragBar(at)
			after, _, _ := in.re.vScrollMetrics()
			if after >= before {
				t.Errorf("dragging upward did not move native text: %.1f -> %.1f", before, after)
			}
			check(in, "drag thumb", after)
			w.releaseBar()
			releaseCapture.Call()
		}
		if in.scrollApplied != applied {
			t.Errorf("drag acknowledged an app command: %d -> %d", applied, in.scrollApplied)
		}
		if in.v.offset != (driver.Point{}) {
			t.Errorf("input drag changed the generic view offset to %+v", in.v.offset)
		}
		in.config.HideIndicator = true
		prevShown := in.v.barShown
		in.v.barAlpha = 0
		w.showBar(in.v)
		if in.v.barAlpha != 0 || !in.v.barShown.Equal(prevShown) {
			t.Errorf("showBar flashed a hidden input indicator: barAlpha=%v", in.v.barAlpha)
		}
		if w.pressBar(at) {
			t.Error("a hidden input scrollbar took the press")
			w.releaseBar()
			releaseCapture.Call()
		}
		in.config.HideIndicator = false
		before, _, _ = in.re.vScrollMetrics()
		if !in.wheelScroll(1) {
			t.Error("upward wheel did not move the input")
		}
		final = check(in, "wheel", max(before-float32(wheelStep), 0))
		for range 3 {
			w.apply(&driver.MountBatch{Root: w.root})
			w.redrawAll()
			w.paint()
			check(in, "following frame", final)
		}
	})
	windows[hwnd].engine.Sync()
	after := drain()
	if len(after) == 0 || math.Abs(float64(after[len(after)-1])-float64(final)) > 1 {
		t.Errorf("OnScroll offsets %v, want final native offset %.1f", after, final)
	}
}
