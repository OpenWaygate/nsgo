//go:build windows

package windows

import (
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

var immGetCompositionWindow = imm32.NewProc("ImmGetCompositionWindow")

// A pasted reply and caret navigation must leave the last page filled, and
// RichEdit's caret moves outside a composition must leave the IME's windows
// where they are: placing them scrolls the caret back into view (#2661).
func TestRichEditPasteKeepsLastPageVisible(t *testing.T) {
	if testing.Short() {
		t.Skip("opens a window")
	}
	ready := make(chan struct{}, 1)
	hwnd := startApp(t, "nsgo-paste-last-page", func(cx *core.Scope) core.Node {
		text := core.NewSignal(cx, "")
		return core.Input{Value: text.Get, OnChange: text.Set, Multiline: true, AutoFocus: true,
			OnFocus: func() {
				select {
				case ready <- struct{}{}:
				default:
				}
			},
			Style: core.Style{Width: driver.Pt(480), Height: driver.Pt(240), FontSize: 16, LineHeight: 24}}
	}, 520, 420)
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("field did not gain focus")
	}
	windows[hwnd].engine.Sync()
	onMain(t, hwnd, func(w *window) {
		w.applyBatches()
		in := w.focusedField()
		if in == nil || in.ensureRichEdit() == nil {
			t.Error("focused field did not initialize RichEdit")
			return
		}
		// A sentinel composition window, which placing the IME would move;
		// a window with no input context, as over SSH, checks nothing here.
		sentinel := point{-7, -9}
		w.withContext(func(himc uintptr) {
			comp := compositionForm{style: cfsPoint, pos: sentinel}
			immSetCompositionWindow.Call(himc, uintptr(unsafe.Pointer(&comp)))
		})
		check := func(stage string) {
			t.Helper()
			w.redrawAll()
			w.paint()
			pos, height, ok := in.re.vScrollMetrics()
			if !ok {
				t.Errorf("%s: no scroll metrics", stage)
				return
			}
			maximum := max(height-in.height, 0)
			// RichEdit reserves the caret's descent below the final text line.
			if pos > maximum+float32(in.config.Style.LineHeight) || pos < 0 {
				t.Errorf("%s: offset %.1f exceeds last page %.1f (content %.1f, viewport %.1f)", stage, pos, maximum, height, in.height)
			}
			w.withContext(func(himc uintptr) {
				var comp compositionForm
				if r, _, _ := immGetCompositionWindow.Call(himc, uintptr(unsafe.Pointer(&comp))); r != 0 && comp.pos != sentinel {
					t.Errorf("%s: the IME's composition window moved to %v outside a composition", stage, comp.pos)
				}
			})
		}
		// insert is the native clipboard path after Unicode text is read.
		in.insert(strings.Repeat("## Reply\n\n多行内容应保留换行，并填满可视区域。\n\n", 30) + "Last line.")
		check("paste")
		w.editKey(vkHome, true, false, false)
		check("home")
		if pos, _, _ := in.re.vScrollMetrics(); pos != 0 {
			t.Errorf("home: offset %.1f, want zero", pos)
		}
		in.selectRange(driver.TextRange{Start: 1, End: 3})
		check("programmatic selection")
		w.editKey(vkEnd, true, false, false)
		check("end")
		for i := range 4 {
			before, _, _ := in.re.vScrollMetrics()
			if !in.wheelScroll(1) {
				t.Errorf("wheel %d: did not move from %.1f", i, before)
			}
			after, _, _ := in.re.vScrollMetrics()
			if after >= before {
				t.Errorf("wheel %d: scrolling upward moved from %.1f to %.1f", i, before, after)
			}
			for frame := range 3 {
				w.apply(&driver.MountBatch{Root: w.root})
				w.redrawAll()
				w.paint()
				if pos, _, _ := in.re.vScrollMetrics(); pos != after {
					t.Errorf("wheel %d frame %d: offset rebounded from %.1f to %.1f", i, frame, after, pos)
				}
			}
		}
		in.setSize(in.width, 360)
		check("grow viewport")
		in.setSize(in.width, 120)
		in.re.scrollCaret()
		check("shrink viewport")
		// A layout commit must still place the IME while RichEdit composes.
		in.re.composing = true
		w.apply(&driver.MountBatch{Root: w.root})
		in.re.composing = false
		w.withContext(func(himc uintptr) {
			var comp compositionForm
			if r, _, _ := immGetCompositionWindow.Call(himc, uintptr(unsafe.Pointer(&comp))); r == 0 || comp.pos == sentinel {
				t.Error("composing input did not place the IME after a mount batch")
			}
		})
	})
}
