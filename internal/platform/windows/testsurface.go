//go:build windows && (nsgotest || nsgoautomation)

package windows

import (
	"errors"
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/scrollbar"
	"github.com/nsgo-dev/nsgo/internal/testhost"
)

// A surface acting as the user does, with Win32 messages posted to the window and PrintWindow captures, for the test host (testhost.go) and for nsgo dev's automation (automation.go), whose live surfaces wrap the running app's windows with no test options: test is nil.

type testSurface struct {
	w    *window
	test *testOpen
	// held are the keys KeyDown holds, by virtual key; the window's thread reads and writes it.
	held map[uintptr]bool
	// heldCodes are the physical positions KeyCodeDown holds, with the virtual keys of each; the window's thread reads and writes it.
	heldCodes map[string]heldCode
}

// heldCode is a position KeyCodeDown holds: the virtual key the window hears for it, the one GetKeyState reads for both sides of a modifier, and its sided virtual key, which GetKeyState reads for that side alone.
type heldCode struct{ vk, sided uintptr }

// holds reports whether KeyDown or KeyCodeDown holds the virtual key vk.
func (t *testSurface) holds(vk uintptr) bool {
	if t.held[vk] {
		return true
	}
	for _, held := range t.heldCodes {
		if held.vk == vk {
			return true
		}
	}
	return false
}

// holdsSide reports whether a held key holds one side of a modifier, the sided virtual key: a position at that side, or the modifier KeyDown holds by name, which holds its left-hand key (sidedKeys).
func (t *testSurface) holdsSide(sided uintptr) bool {
	for _, held := range t.heldCodes {
		if held.sided == sided {
			return true
		}
	}
	for vk, left := range sidedKeys {
		if left == sided && t.held[vk] {
			return true
		}
	}
	return false
}

// setHeld writes into a keyboard state whether the keys KeyDown and KeyCodeDown hold keep vk down, and for a modifier each of its sides, so one holder coming up leaves the sides the others hold.
func (t *testSurface) setHeld(state *[256]byte, vk uintptr) {
	setBit(state, vk, t.holds(vk))
	for sided, unsided := range unsidedKeys {
		if unsided == vk {
			setBit(state, sided, t.holdsSide(sided))
		}
	}
}

var (
	_ testhost.Surface        = (*testSurface)(nil)
	_ testhost.KeyHoldSurface = (*testSurface)(nil)
	_ testhost.PinchSurface   = (*testSurface)(nil)
	_ testhost.WindowSurfaces = (*testSurface)(nil)
	_ testhost.CloseWindow    = (*testSurface)(nil)
)

var (
	hostSendMessage      = user32.NewProc("SendMessageW")
	hostGetKeyboardState = user32.NewProc("GetKeyboardState")
	hostSetKeyboardState = user32.NewProc("SetKeyboardState")
)

const (
	hostMouseLeave = 0x02A3
	hostLButtonUp  = 0x0202
	hostRButtonUp  = 0x0205
	hostKeyUp      = 0x0101
)

// onMain runs fn on the window's thread and waits for it.
func (t *testSurface) onMain(fn func()) {
	if t.w.closed == nil {
		runOnThread(t.w.post, 10*time.Second, "panic on the window thread", fn)
		return
	}
	// A live window can close while the automation acts on it: stop waiting once it does.
	select {
	case <-t.w.closed:
		return
	default:
	}
	done := make(chan struct{})
	t.w.post(func() {
		defer close(done)
		fn()
	})
	select {
	case <-done:
	case <-t.w.closed:
	case <-time.After(10 * time.Second):
	}
}

func (t *testSurface) WindowSurface(id uint32) testhost.Surface {
	if t.test == nil {
		return testhost.Live(t.w.engine.Graph(), id)
	}
	var opened *window
	t.onMain(func() { opened = t.test.windows[id] })
	if opened == nil {
		return nil
	}
	return &testSurface{w: opened, test: t.test}
}

func (t *testSurface) RequestQuit(id uint32, forced bool) {
	t.w.engine.Dispatch(driver.Event{Kind: driver.EventQuitRequest, Count: id, Forced: forced})
}

func (t *testSurface) RequestClose() error {
	if t.w.hwnd == 0 || (t.w.primary && t.w.opts.Hidden) {
		return errors.New("this surface has no window to close")
	}
	t.onMain(func() { hostSendMessage.Call(t.w.hwnd, wmClose, 0, 0) })
	return nil
}

// scripted runs fn on the window's thread inside a scripted input scope so input isolation accepts the messages fn dispatches.
func (t *testSurface) scripted(fn func()) {
	t.onMain(func() {
		t.w.inputGate.enter()
		defer t.w.inputGate.leave()
		fn()
	})
}

// lParam is at, in client pixels, as mouse messages carry it.
func (t *testSurface) lParam(at driver.Point) uintptr {
	x, y := t.w.px(at.X), t.w.px(at.Y)
	return uintptr(uint32(uint16(y))<<16 | uint32(uint16(x)))
}

func (t *testSurface) send(message, wParam uintptr, at driver.Point) {
	t.scripted(func() {
		hostSendMessage.Call(t.w.hwnd, message, wParam, t.lParam(at))
	})
}

func (t *testSurface) Press(at driver.Point, hold time.Duration, mods driver.Modifiers) error {
	var buttons uintptr
	if mods.Shift {
		buttons |= 0x0004 // MK_SHIFT
	}
	if mods.Control {
		buttons |= 0x0008 // MK_CONTROL
	}
	// Send each message on the window's thread while its keyboard state holds the modifiers, so GetKeyState and native controls see them too.
	send := func(message, buttons uintptr) {
		t.scripted(func() {
			var saved [256]byte
			hostGetKeyboardState.Call(uintptr(unsafe.Pointer(&saved)))
			state := saved
			for _, key := range []uintptr{vkControl, vkShift, vkMenu, vkLWin, vkRWin, 0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5} {
				state[key] &^= 0x80
			}
			for _, key := range []struct {
				code uintptr
				held bool
			}{{vkControl, mods.Control}, {vkShift, mods.Shift}, {vkMenu, mods.Alt}, {vkLWin, mods.Platform}} {
				if key.held {
					state[key.code] |= 0x80
				}
			}
			hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&state)))
			defer hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&saved)))
			hostSendMessage.Call(t.w.hwnd, message, buttons, t.lParam(at))
		})
	}
	send(wmMouseMove, buttons)
	send(wmLButtonDown, buttons|mkLButton)
	time.Sleep(max(hold+50*time.Millisecond, 50*time.Millisecond))
	send(hostLButtonUp, buttons)
	return nil
}

func (t *testSurface) RightClick(at driver.Point) error {
	t.send(wmMouseMove, 0, at)
	t.send(wmRButtonDown, mkRButton, at)
	time.Sleep(30 * time.Millisecond)
	t.send(hostRButtonUp, 0, at)
	return nil
}

// MouseDown implements testhost.MouseButtonSurface for all five mouse buttons.
func (t *testSurface) MouseDown(at driver.Point, button driver.MouseButton, mods driver.Modifiers) error {
	return t.mouseButtonStep(at, button, mods, true)
}

// MouseUp implements testhost.MouseButtonSurface for all five mouse buttons.
func (t *testSurface) MouseUp(at driver.Point, button driver.MouseButton, mods driver.Modifiers) error {
	return t.mouseButtonStep(at, button, mods, false)
}

func (t *testSurface) mouseButtonStep(at driver.Point, button driver.MouseButton, mods driver.Modifiers, down bool) error {
	var msg uintptr
	var wParam uintptr
	if mods.Shift {
		wParam |= 0x0004 // MK_SHIFT
	}
	if mods.Control {
		wParam |= 0x0008 // MK_CONTROL
	}
	switch button {
	case driver.MouseButtonLeft:
		if down {
			msg, wParam = wmLButtonDown, wParam|mkLButton
		} else {
			msg = wmLButtonUp
		}
	case driver.MouseButtonRight:
		if down {
			msg, wParam = wmRButtonDown, wParam|mkRButton
		} else {
			msg = wmRButtonUp
		}
	case driver.MouseButtonMiddle:
		if down {
			msg, wParam = wmMButtonDown, wParam|mkMButton
		} else {
			msg = wmMButtonUp
		}
	case driver.MouseButtonBack:
		if down {
			msg, wParam = wmXButtonDown, wParam|mkXButton1|(1<<16)
		} else {
			msg = wmXButtonUp
			wParam = 1 << 16
		}
	case driver.MouseButtonForward:
		if down {
			msg, wParam = wmXButtonDown, wParam|mkXButton2|(xButtonForward<<16)
		} else {
			msg = wmXButtonUp
			wParam = xButtonForward << 16
		}
	default:
		return fmt.Errorf("unsupported mouse button %s", button)
	}
	t.scripted(func() {
		var saved [256]byte
		hostGetKeyboardState.Call(uintptr(unsafe.Pointer(&saved)))
		state := saved
		for _, key := range []struct {
			code uintptr
			held bool
		}{{vkControl, mods.Control}, {vkShift, mods.Shift}, {vkMenu, mods.Alt}, {vkLWin, mods.Platform}} {
			if key.held {
				setKey(&state, key.code, true)
			}
		}
		hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&state)))
		defer hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&saved)))
		hostSendMessage.Call(t.w.hwnd, msg, wParam, t.lParam(at))
	})
	return nil
}

// BlurWindow implements testhost.BlurWindowSurface, releasing held keys and mouse buttons as WM_KILLFOCUS does.
func (t *testSurface) BlurWindow() error {
	t.onMain(func() {
		t.w.releaseKeys()
		t.w.releaseMouseButtons()
	})
	return nil
}

func (t *testSurface) Drag(path []driver.Point) error {
	if len(path) == 0 {
		return errors.New("an empty drag")
	}
	t.send(wmMouseMove, 0, path[0])
	t.send(wmLButtonDown, mkLButton, path[0])
	time.Sleep(100 * time.Millisecond)
	at := path[0]
	for _, to := range path[1:] {
		dx, dy := to.X-at.X, to.Y-at.Y
		n := int(max(absPoints(dx), absPoints(dy))/10) + 1
		for i := 1; i <= n; i++ {
			f := driver.Points(i) / driver.Points(n)
			t.send(wmMouseMove, mkLButton, driver.Point{X: at.X + dx*f, Y: at.Y + dy*f})
			time.Sleep(16 * time.Millisecond)
		}
		at = to
	}
	t.send(hostLButtonUp, 0, at)
	return nil
}

// Pinch drives the window's pinch gesture or zooming scroll view under at through scales.
func (t *testSurface) Pinch(at driver.Point, scales []float32) error {
	if len(scales) == 0 {
		return nil
	}
	var err error
	t.scripted(func() {
		w := t.w
		root := w.view(w.root)
		if root == nil {
			err = fmt.Errorf("no native pinch view at %v", at)
			return
		}
		pinchView := w.gestureView(at, driver.EventPinch)
		var scrollView *view
		under := scrollsAt(root, at, nil)
		for _, u := range slices.Backward(under) {
			if u.scroll.Zooms() && !u.scroll.NoPinchZoom {
				scrollView = u
				break
			}
		}
		if scrollView != nil && (pinchView == nil || viewContains(pinchView, scrollView)) {
			w.interruptScroll(scrollView)
			focus := scrollView.surfacePoint(at)
			base := scrollView.zoomScale()
			for _, scale := range scales {
				z := scrollView.zoomScale()
				center := scrollbar.ContentAt(scrollView.offset, focus, z)
				next := scrollbar.LimitZoom(&scrollView.scroll, base*float64(scale), false)
				to := scrollbar.ClampZoomOffset(&scrollView.scroll, scrollView.frame.Size, scrollView.size, scrollbar.OffsetFor(center, focus, next), next)
				if next != z || to != scrollView.offset {
					scrollView.zoom = next
					w.moveOffset(scrollView, to)
				}
			}
			return
		}
		if pinchView == nil {
			err = fmt.Errorf("no native pinch view at %v", at)
			return
		}
		if w.wheelPinching != nil {
			killTimer.Call(w.hwnd, pinchTimer)
			w.wheelPinching = nil
		}
		g := &twoFinger{v: pinchView, kind: driver.EventPinch, at: at}
		w.pinch = g
		w.reportGesture(g, driver.GestureBegan, scales[0])
		for _, scale := range scales[1:] {
			if g.v.deleted {
				break
			}
			g.lastTime = g.lastTime.Add(-driver.FrameInterval)
			w.reportGesture(g, driver.GestureChanged, scale)
		}
		if !g.v.deleted {
			w.reportGesture(g, driver.GestureEnded, scales[len(scales)-1])
		}
		w.pinch = nil
	})
	return err
}

func viewContains(ancestor, v *view) bool {
	for cur := v; cur != nil; cur = cur.parent {
		if cur == ancestor {
			return true
		}
	}
	return false
}

// Scroll delivers a precise touchpad-style scroll gesture at at by delta (the scroll-offset change in points, opposite to content movement): it begins, moves at most 20 points every 16 ms, and ends without momentum, carrying exact point distances to both native scroll views and OnWheel.
func (t *testSurface) Scroll(at driver.Point, delta driver.Point) error {
	steps := preciseScrollSteps(delta)
	var g preciseScroll
	t.scripted(func() { g = t.w.beginPreciseScroll(at) })
	time.Sleep(16 * time.Millisecond)
	for _, step := range steps {
		t.scripted(func() { t.w.stepPreciseScroll(&g, at, step) })
		time.Sleep(16 * time.Millisecond)
	}
	t.scripted(func() { t.w.endPreciseScroll(&g, at) })
	return nil
}

func (t *testSurface) Hover(at driver.Point) error {
	if at.X < 0 || at.Y < 0 {
		t.scripted(func() {
			hostSendMessage.Call(t.w.hwnd, hostMouseLeave, 0, 0)
		})
		return nil
	}
	t.send(wmMouseMove, 0, at)
	return nil
}

func (t *testSurface) Type(text string) error {
	for _, r := range text {
		if r == '\n' {
			if err := t.Key("enter"); err != nil {
				return err
			}
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			t.scripted(func() {
				hostSendMessage.Call(t.w.hwnd, wmChar, uintptr(u), 1)
			})
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

var (
	immSetCompositionStringW = imm32.NewProc("ImmSetCompositionStringW")
	immSetOpenStatus         = imm32.NewProc("ImmSetOpenStatus")
	immGetOpenStatus         = imm32.NewProc("ImmGetOpenStatus")
)

const scsSetStr = 0x0009 // SCS_SETSTR: GCS_COMPREAD | GCS_COMPSTR

// Compose has the window's IME compose text, through IMM as the IME's own composition goes: the IME answers with WM_IME_COMPOSITION. A machine whose input language has no IME composes nothing.
func (t *testSurface) Compose(text string) error {
	var err error
	t.onMain(func() {
		if t.w.focusedField() == nil {
			err = errors.New("no field has the keyboard")
			return
		}
		t.w.withContext(func(himc uintptr) {
			if text == "" {
				immNotifyIME.Call(himc, niCompositionStr, cpsCancel, 0)
				return
			}
			if open, _, _ := immGetOpenStatus.Call(himc); open == 0 {
				immSetOpenStatus.Call(himc, 1)
			}
			u := utf16.Encode([]rune(text))
			if ok, _, _ := immSetCompositionStringW.Call(himc, scsSetStr, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)*2), 0, 0); ok == 0 {
				err = testhost.ErrNoInputMethod
			}
		})
	})
	time.Sleep(30 * time.Millisecond)
	return err
}

// Commit composes text and has the IME complete it, which commits it.
func (t *testSurface) Commit(text string) error {
	if err := t.Compose(text); err != nil {
		return err
	}
	t.onMain(func() {
		t.w.withContext(func(himc uintptr) { immNotifyIME.Call(himc, niCompositionStr, cpsComplete, 0) })
	})
	time.Sleep(30 * time.Millisecond)
	return nil
}

// virtualKeys are the virtual-key codes of the keys tests name.
var virtualKeys = map[string]uintptr{
	"enter": vkReturn, "return": vkReturn, "escape": 0x1B, "backspace": 0x08, "tab": 0x09, "space": 0x20,
	"left": 0x25, "up": 0x26, "right": 0x27, "down": 0x28, "home": 0x24, "end": 0x23, "pageup": 0x21,
	"pagedown": 0x22, "delete": 0x2E,
	"shift": vkShift, "ctrl": vkControl, "control": vkControl, "mod": vkControl, "alt": vkMenu, "option": vkMenu,
	"meta": vkLWin, "super": vkLWin, "win": vkLWin,
}

// keyStroke is a key a test names: its virtual key and the modifiers its chord holds for it.
type keyStroke struct {
	vk                     uintptr
	ctrl, shift, alt, meta bool
}

// parseKey reads a key a test names, a chord's modifiers before it ("mod+shift+k").
func parseKey(key string) (keyStroke, error) {
	var k keyStroke
	parts := strings.Split(strings.ToLower(key), "+")
	name := parts[len(parts)-1]
	for _, m := range parts[:len(parts)-1] {
		switch m {
		case "mod", "ctrl", "control":
			k.ctrl = true
		case "shift":
			k.shift = true
		case "alt", "option":
			k.alt = true
		case "meta", "super", "win":
			k.meta = true
		default:
			return k, fmt.Errorf("unknown modifier %q in %q", m, key)
		}
	}
	vk, ok := virtualKeys[name]
	if !ok && len(name) == 1 {
		c := strings.ToUpper(name)[0]
		if c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			vk, ok = uintptr(c), true
		}
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(name, "f")); !ok && err == nil && name[0] == 'f' && n >= 1 && n <= 24 {
		vk, ok = uintptr(0x6F+n), true
	}
	if !ok {
		return k, fmt.Errorf("unknown key %q", key)
	}
	k.vk = vk
	return k, nil
}

// sidedKeys are the left-hand virtual keys GetKeyState also reads for a modifier, which a held modifier holds too.
var sidedKeys = map[uintptr]uintptr{vkShift: vkLShift, vkControl: 0xA2, vkMenu: 0xA4}

// setKey holds vk in a keyboard state, with a modifier's left-hand key, or lets it up.
func setKey(state *[256]byte, vk uintptr, down bool) {
	for _, code := range []uintptr{vk, sidedKeys[vk]} {
		if code != 0 {
			setBit(state, code, down)
		}
	}
}

// setBit holds the one virtual key vk in a keyboard state, or lets it up.
func setBit(state *[256]byte, vk uintptr, down bool) {
	if down {
		state[vk] |= 0x80
	} else {
		state[vk] &^= 0x80
	}
}

// Key presses key with the modifiers held in the thread's keyboard state, in the order the message loop and the window procedure take a real key: the focused view's OnKeyDown, then a keymap binding or menu shortcut, then the focused field's editing, and else the window's own key handling. The key then comes up (WM_KEYUP) whoever took it, with the chord's modifiers still held, so a view that heard it go down hears it come up.
func (t *testSurface) Key(key string) error { return t.stroke(key, true, true) }

// KeyDown presses key and holds it, a modifier through the keys after it, until its KeyUp; a key KeyDown already holds goes down again as an auto-repeat.
func (t *testSurface) KeyDown(key string) error { return t.stroke(key, true, false) }

// KeyUp lets a key KeyDown holds come up.
func (t *testSurface) KeyUp(key string) error { return t.stroke(key, false, true) }

// stroke sends key going down, coming up, or both, keeping the keys KeyDown and KeyCodeDown hold in the thread's keyboard state between calls, as GetKeyState reads a real keyboard's. A chord's modifiers are held for its key alone.
func (t *testSurface) stroke(key string, down, up bool) error {
	k, err := parseKey(key)
	if err != nil {
		return err
	}
	t.scripted(func() {
		if !down && !t.held[k.vk] {
			err = fmt.Errorf("key %q is not held", key)
			return
		}
		if t.held == nil {
			t.held = map[uintptr]bool{}
		}
		var base [256]byte
		hostGetKeyboardState.Call(uintptr(unsafe.Pointer(&base)))
		state := base
		// The chord's own modifiers are down for its key; the others are as the held keys leave them.
		for _, m := range []struct {
			vk    uintptr
			chord bool
		}{{vkControl, k.ctrl}, {vkShift, k.shift}, {vkMenu, k.alt}, {vkLWin, k.meta}} {
			if m.chord {
				setKey(&state, m.vk, true)
			} else {
				t.setHeld(&state, m.vk)
			}
		}
		if down {
			// A modifier pressed alone is down as its own key goes down.
			setKey(&state, k.vk, true)
			hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&state)))
			lParam := uintptr(1)
			if t.held[k.vk] {
				lParam |= 1 << 30
			}
			t.held[k.vk] = true
			w := t.w
			if !w.keyDown(k.vk, lParam) && !w.shortcut(k.vk, lParam) && (w.focusedField() == nil || !w.editKey(k.vk, k.ctrl || t.holds(vkControl), k.shift || t.holds(vkShift), k.alt || t.holds(vkMenu))) {
				hostSendMessage.Call(w.hwnd, wmKeyDown, k.vk, lParam)
			}
		}
		if up {
			delete(t.held, k.vk)
			t.setHeld(&state, k.vk)
			hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&state)))
			hostSendMessage.Call(t.w.hwnd, hostKeyUp, k.vk, 1<<31|1<<30|1)
		}
		// The chord's modifiers come up with its key; the keys KeyDown and KeyCodeDown hold stay down.
		for _, vk := range []uintptr{vkControl, vkShift, vkMenu, vkLWin, k.vk} {
			t.setHeld(&base, vk)
		}
		hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&base)))
	})
	return err
}

// KeyCodeDown implements testhost.KeyCodeSurface: the physical position code goes down and stays held, as KeyDown holds a key, its message carrying the position's scan code and the virtual key the active keyboard layout gives it, as a real keyboard's does, so the window names it as the layout does; a position already held goes down again as an auto-repeat.
func (t *testSurface) KeyCodeDown(code, name string) error { return t.strokeCode(code, name, true) }

// KeyCodeUp implements testhost.KeyCodeSurface: the position code, which KeyCodeDown held, comes up.
func (t *testSurface) KeyCodeUp(code, name string) error { return t.strokeCode(code, name, false) }

// positionKeys are the virtual keys of positions whose key the layout's scan code mapping does not tell apart: the keypad's digits and point, which Num Lock types, and the right Windows key.
var positionKeys = map[string]uintptr{
	"Numpad0": 0x60, "Numpad1": 0x61, "Numpad2": 0x62, "Numpad3": 0x63, "Numpad4": 0x64,
	"Numpad5": 0x65, "Numpad6": 0x66, "Numpad7": 0x67, "Numpad8": 0x68, "Numpad9": 0x69,
	"NumpadDecimal": 0x6E, "MetaRight": vkRWin,
}

// strokeCode sends the physical position code going down or coming up, in the order Key's stroke does, with the modifiers KeyDown and KeyCodeDown hold in the thread's keyboard state: its virtual key is the position's own (positionKeys), else the one the active keyboard layout maps its scan code to, else the one name, the US layout's key there, has; lParam carries the scan code and extended bit.
func (t *testSurface) strokeCode(code, name string, down bool) error {
	pc, ok := driver.KeyPositionCodes(code)
	if !ok || pc.Windows == 0 {
		return fmt.Errorf("a Windows keyboard has no %s key", code)
	}
	var err error
	t.scripted(func() {
		sided, ok := positionKeys[code]
		if !ok {
			layout, _, _ := activeKeyboardLayout.Call(0)
			const scanToVirtualKeyEx = 3
			sided, _, _ = keyCodeVirtualKey.Call(uintptr(pc.Windows), scanToVirtualKeyEx, layout)
		}
		if sided == 0 {
			k, perr := parseKey(name)
			if perr != nil {
				err = perr
				return
			}
			sided = k.vk
		}
		vk := sided
		if u, ok := unsidedKeys[sided]; ok {
			vk = u
		}
		lParam := uintptr(1) | uintptr(pc.Windows&0xff)<<16
		if pc.Windows&0xff00 == 0xe000 {
			lParam |= 1 << 24
		}
		if !down {
			if _, held := t.heldCodes[code]; !held {
				err = fmt.Errorf("key %q is not held", code)
				return
			}
			delete(t.heldCodes, code)
		}
		var state [256]byte
		hostGetKeyboardState.Call(uintptr(unsafe.Pointer(&state)))
		if down {
			if _, held := t.heldCodes[code]; held {
				lParam |= 1 << 30
			}
			if t.heldCodes == nil {
				t.heldCodes = map[string]heldCode{}
			}
			t.heldCodes[code] = heldCode{vk, sided}
			state[sided] |= 0x80
			state[vk] |= 0x80
			hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&state)))
			w := t.w
			if !w.keyDown(vk, lParam) && !w.shortcut(vk, lParam) && (w.focusedField() == nil || !w.editKey(vk, t.holds(vkControl), t.holds(vkShift), t.holds(vkMenu))) {
				hostSendMessage.Call(w.hwnd, wmKeyDown, vk, lParam)
			}
			return
		}
		t.setHeld(&state, vk)
		setBit(&state, sided, t.holdsSide(sided) || t.holds(sided))
		hostSetKeyboardState.Call(uintptr(unsafe.Pointer(&state)))
		hostSendMessage.Call(t.w.hwnd, hostKeyUp, vk, lParam|1<<31|1<<30)
	})
	return err
}

// Back is Escape, twice in a field, whose first only leaves it.
func (t *testSurface) Back() error {
	var editing bool
	t.onMain(func() { editing = t.w.focusedField() != nil })
	if editing {
		t.Key("escape")
	}
	return t.Key("escape")
}

// Answer clicks the button at index of the alert the window draws, or presses Escape for -1, as a user would.
func (t *testSurface) Answer(id uint32, index int) error {
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for {
		drawn := false
		t.onMain(func() {
			w := t.w
			if !w.alerting || w.alertShown.ID != id {
				// The engine's batch may have queued the alert while wmAlert is still in the message queue.
				if slices.ContainsFunc(w.alerts, func(a driver.AlertConfig) bool { return a.ID == id }) {
					return
				}
				err = fmt.Errorf("no alert %d shows", id)
				return
			}
			s := w.alert
			if s == nil || len(s.buttons) == 0 {
				return // not drawn yet
			}
			drawn = true
			w.inputGate.enter()
			defer w.inputGate.leave()
			if index < 0 {
				if !s.cancelable {
					err = errors.New("the alert cannot be dismissed")
					return
				}
				hostSendMessage.Call(w.hwnd, wmKeyDown, vkEscape, 1)
				return
			}
			if index >= len(s.buttons) {
				err = fmt.Errorf("alert %d has no button %d", id, index)
				return
			}
			r := s.buttons[index]
			x := int32(float64((r.left+r.right)/2) * w.scale)
			y := int32(float64((r.top+r.bottom)/2) * w.scale)
			at := uintptr(uint32(y)<<16 | uint32(x)&0xffff)
			hostSendMessage.Call(w.hwnd, wmLButtonDown, mkLButton, at)
			hostSendMessage.Call(w.hwnd, wmLButtonUp, 0, at)
		})
		if err != nil || drawn {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the alert %d is not drawn", id)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Screenshot copies the window's client area as it composed it.
func (t *testSurface) Screenshot() ([]byte, error) {
	type capture struct {
		img *image.RGBA
		err error
	}
	// onMain stops waiting once the window closes, maybe while the capture still runs: it hands its result over rather than writing what this reads.
	ch := make(chan capture, 1)
	t.onMain(func() {
		img, err := captureClient(t.w.hwnd)
		ch <- capture{img, err}
	})
	var c capture
	select {
	case c = <-ch:
	default:
		return nil, testhost.ErrSurfaceClosed
	}
	if c.err != nil {
		return nil, c.err
	}
	return encodeCapture(c.img, nil)
}

func (t *testSurface) PointerDelta(dx, dy float64) {
	t.onMain(func() { t.w.pointerMotion(dx, dy) })
}

// Sync returns once the window's engine has handed its commits to the platform.
func (t *testSurface) Sync() {
	if t.w.engine != nil {
		t.w.engine.Sync()
	}
}

// Animating counts transitions, layout animations and animated values that end.
func (t *testSurface) Animating() bool {
	var busy bool
	t.onMain(func() {
		busy = t.w.batches.Len() > 0 || t.w.animator.Ending()
		for _, v := range t.w.views {
			busy = busy || v != nil && (v.transition != nil || v.moving != nil || v.fading != nil)
		}
	})
	return busy
}

func (t *testSurface) Resize(size driver.Size) error {
	t.onMain(func() {
		const noMove, noZOrder = 0x0002, 0x0004
		frame := rect{Right: t.w.px(size.Width), Bottom: t.w.px(size.Height)}
		adjustWindowRect.Call(uintptr(unsafe.Pointer(&frame)), wsOverlappedWindow|wsClipChildren, 0)
		setWindowPos.Call(t.w.hwnd, 0, 0, 0, uintptr(frame.Right-frame.Left), uintptr(frame.Bottom-frame.Top), noMove|noZOrder)
	})
	return nil
}

func (t *testSurface) SetEnvironment(env driver.Environment) error {
	if t.test == nil {
		return errors.New("a running app's window follows the system's settings")
	}
	t.test.pin.Set(&env)
	t.w.engine.Repin()
	return nil
}

// ChooseMenu implements testhost.Surface: the menu bar's command, as WM_COMMAND brings it.
func (t *testSurface) ChooseMenu(id uint32) error {
	var err error
	t.onMain(func() {
		for i, r := range t.w.chrome.entries {
			if r.id == id {
				postMessageW.Call(t.w.hwnd, wmCommand, uintptr(i+1), 0)
				return
			}
		}
		err = fmt.Errorf("the menu bar has no item %d", id)
	})
	return err
}

// ChooseDockMenu implements testhost.Surface: the running app hears the launch item id's Jump List task makes, as choosing the task does; an item that is no task, as one in a submenu, is not in the list.
func (t *testSurface) ChooseDockMenu(id uint32) error {
	var err error
	t.onMain(func() {
		for _, e := range jumpTasks {
			if e.ID == id && jumpTask(e) {
				t.w.launched(launch{Task: e.Label})
				return
			}
		}
		err = fmt.Errorf("the Jump List has no task %d", id)
	})
	return err
}

// ChoosePopup implements testhost.Surface: the context menu tracking ends, and its item id is carried out after, as a click on it would. For 0 the menu tracking and those queued to show are cancelled, and it returns once the tracking has ended, so the next input reaches a window; with none showing it does nothing.
func (t *testSurface) ChoosePopup(id uint32) error {
	if id == 0 {
		tracking := true
		t.onMain(func() {
			w := t.w
			// Queued menus would track once the one tracking returns; they close unshown, as one replaced before it showed does.
			for _, p := range w.popups {
				w.engine.Dispatch(driver.Event{Kind: driver.EventMenuClosed, Count: p.id})
			}
			w.popups = nil
			if w.popupTracking {
				w.popupChoice = &id
				endMenu.Call()
			}
			tracking = w.popupTracking
		})
		for deadline := time.Now().Add(3 * time.Second); tracking && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
			t.onMain(func() { tracking = t.w.popupTracking })
		}
		if tracking {
			return errors.New("the context menu kept tracking after it was cancelled")
		}
		return nil
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		tracking := false
		t.onMain(func() {
			if tracking = t.w.popupTracking; tracking {
				t.w.popupChoice = &id
				endMenu.Call()
			}
		})
		if tracking {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no context menu shows")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
