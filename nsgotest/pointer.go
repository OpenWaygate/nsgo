package nsgotest

import (
	"math"
	"slices"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

const (
	// dragStep is how far a finger or a scroll moves in one display frame.
	dragStep = 10
	// landing is how long a finger rests where it lands before it moves:
	// the views under it hear it land first.
	landing = 100 * time.Millisecond
	// pressSlop is how far a finger may move and still press.
	pressSlop = 8
)

// dragMode is what a drag turned into.
type dragMode uint8

const (
	dragIdle   dragMode = iota // nothing started yet
	dragFree                   // nothing native will: the responder took it, or nothing could
	dragPan                    // a view's pan
	dragScroll                 // a scroll view
	dragHandle                 // a phone scroll view's touch-draggable handle
)

// finger is the finger of a Drag.
type finger struct {
	start, at, last driver.Point
	elapsed         time.Duration
	chain           []*View // the view it landed on and those around it
	reporting       bool    // the views listening to touches hear it
	press           *View   // the pressable view under it
	pressed         bool    // press heard PressDown
	cancelled       bool    // it moved away from press
	mode            dragMode
	view            *View                   // the pan's or scroll view's
	id              int                     // its Touch.ID: 0 for Drag's, as a mouse's
	t0              time.Duration           // when it went down, which reports count from
	downAt          time.Time               // when it went down, on the clock
	from            driver.Point            // the scroll view's offset when it took the drag
	grabbed         driver.Point            // where the finger was then
	handleDrag      driver.ScrollHandleDrag // active phone scroll handle drag
	moved           bool
	longPressed     bool
}

// Drag puts a finger on the middle of what selector names, rests it there
// for 100 ms, moves it through each point of path in turn (offsets from
// where it landed) 10 points a display frame, and lifts it, as the
// platforms decide what takes it: the views listening to touches hear
// them, past the slop a pan or the scroll view the drag runs along takes
// it unless the touch responder holds it, and the press under the finger
// is cancelled once it moves away. The clock moves with the frames.
func (a *App) Drag(selector string, path ...driver.Point) {
	a.t.Helper()
	a.step("drag(%s, %v)", selector, path)
	v := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	_, start := v.center()
	if a.target != nil {
		start = a.target.reveal(v)
	}
	a.drag(v, start, path)
}

// DragTo drags the middle of source onto the middle of target, using the same
// touch sequence as Drag. Both views must fit in the visible window; the step
// does not synthesize a drop callback or scroll while the drag is held.
func (a *App) DragTo(source, target string) {
	a.t.Helper()
	a.Settle()
	a.step("dragTo(%s, %s)", source, target)
	from := a.pick(source, "view", func(v *View) (*View, bool) { return v, true })
	_, start := from.center()
	if a.target != nil {
		start = a.target.reveal(from)
		a.Settle()
	}
	to := a.pick(target, "view", func(v *View) (*View, bool) { return v, true })
	_, end := to.center()
	a.drag(from, start, []driver.Point{{X: end.X - start.X, Y: end.Y - start.Y}})
}

// DragAt drags as Drag does from a point of the view selector matches,
// in its coordinates, rather than its middle: for what a finger takes by
// a part of its own, such as a selection's handle.
func (a *App) DragAt(selector string, at driver.Point, path ...driver.Point) {
	a.t.Helper()
	a.step("dragAt(%s, %v, %v)", selector, at, path)
	v := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	if a.target != nil {
		a.target.reveal(v)
	}
	a.drag(v, v.pagePoint(at), path)
}

// drag puts a finger on v at the surface point start and moves it
// through path, offsets from start.
func (a *App) drag(v *View, start driver.Point, path []driver.Point) {
	a.t.Helper()
	points := make([]driver.Point, len(path))
	for i, d := range path {
		points[i] = driver.Point{X: start.X + d.X, Y: start.Y + d.Y}
	}
	if a.target != nil {
		a.target.drag(start, points)
		a.done()
		return
	}
	a.inputBy(driver.ModalityPointer)
	f := &finger{start: start, at: start, last: start, reporting: a.listensToTouches(), downAt: a.Clock.Now()}
	for p := a.viewAt(start, func(*View) bool { return true }); p != nil; p = p.Parent {
		f.chain = append(f.chain, p)
	}
	// A finger going down ends what a responder held before.
	a.blocked = false
	if !a.tryGrabScrollHandle(f, start) {
		inScroll := false
		for _, p := range f.chain {
			if f.press == nil && (pressable(p) || p.Events.Has(driver.EventLongPress)) && !v.disabled(p) {
				f.press = p
			}
			inScroll = inScroll || p != v && p.Kind == KindScroll && !p.Scroll.Behavior.NoScroll
		}
		a.touchAt(driver.GestureBegan, start, 0)
		a.pressOutside(v, start)
		// Inside a scroll view a touch presses only once it rests.
		if !inScroll {
			a.pressIn(f)
		}
	}
	for f.elapsed+driver.FrameInterval <= landing {
		a.frame(f)
	}
	a.pressIn(f)
	prev := start
	for _, to := range points {
		n := int(math.Ceil(math.Max(math.Abs(float64(to.X-prev.X)), math.Abs(float64(to.Y-prev.Y))) / dragStep))
		for i := 1; i <= max(n, 1); i++ {
			a.frame(f)
			t := driver.Points(i) / driver.Points(max(n, 1))
			a.fingerMoved(f, driver.Point{X: prev.X + (to.X-prev.X)*t, Y: prev.Y + (to.Y-prev.Y)*t})
		}
		prev = to
	}
	a.fingerLifted(f)
	a.done()
}

// Finger is a finger a test puts down with Touch and moves a step at a
// time, as Drag does in one: the views listening to touches hear it,
// presses and the touch responder follow it, and past the slop a pan or
// a scroll view may take it.
type Finger struct {
	a    *App
	f    *finger
	view *View
	// matrix keeps the coordinates of the view where the touch began.
	matrix driver.Matrix3D
}

// ID returns the finger's Touch.ID.
func (g *Finger) ID() int { return g.f.id }

// Touch puts a finger down at at, in the coordinates of the view selector
// names, and reports it there. Each finger receives a fresh incrementing ID,
// reports pointer modality, and stays active alongside other held fingers
// until lifted or cancelled.
func (a *App) Touch(selector string, at driver.Point) *Finger {
	a.t.Helper()
	a.step("touch(%s, %v)", selector, at)
	v := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	start := v.pagePoint(at)
	a.inputBy(driver.ModalityPointer)
	a.nextFingerID++
	f := &finger{start: start, at: start, last: start, reporting: a.listensToTouches(), id: a.nextFingerID, downAt: a.Clock.Now(),
		t0: a.Clock.Now().Sub(a.start)}
	for p := a.viewAt(start, func(*View) bool { return true }); p != nil; p = p.Parent {
		f.chain = append(f.chain, p)
	}
	if len(a.fingers) == 0 {
		a.blocked = false
	}
	if a.tryGrabScrollHandle(f, start) {
		f.reporting = false
	} else {
		a.fingers = append(a.fingers, f)
		for _, p := range f.chain {
			if f.press == nil && (pressable(p) || p.Events.Has(driver.EventLongPress)) && !v.disabled(p) {
				f.press = p
			}
		}
		// It names the view it went down on, as a platform that knows.
		if f.reporting {
			a.touchFinger(f, driver.GestureBegan, v.ID)
		}
		a.pressOutside(v, start)
		a.pressIn(f)
	}
	a.done()
	return &Finger{a: a, f: f, view: v, matrix: v.pageMatrix()}
}

// Move moves the finger to at, in the coordinates of the view it went
// down on, a display frame later.
func (g *Finger) Move(at driver.Point) {
	g.a.t.Helper()
	g.a.step("move(%v)", at)
	g.a.frame(g.f)
	g.a.fingerMoved(g.f, g.pagePoint(at))
	g.a.done()
}

// Hold holds the finger still for d; if held past the view's DelayLongPress (500 ms by default) without moving, it fires LongPress while the finger remains down, so a subsequent Move can sweep after a long press.
func (g *Finger) Hold(d time.Duration) {
	g.a.t.Helper()
	g.a.step("hold(%v)", d)
	f := g.f
	g.a.elapse(d)
	f.elapsed += d
	if f.pressed && !f.cancelled && !f.moved && !f.longPressed {
		var long *View
		delay := f.press.Props.DelayLongPress
		for _, p := range f.chain {
			if p.Events.Has(driver.EventLongPress) && !p.disabled(nil) {
				long, delay = p, p.Props.DelayLongPress
				break
			}
		}
		if delay <= 0 {
			delay = defaultLongPress
		}
		if long != nil && g.a.Clock.Now().Sub(f.downAt) >= delay {
			f.longPressed = true
			ev := g.a.pressEvent(long, f.start)
			ev.Kind = driver.EventLongPress
			g.a.send(long, ev)
		}
	}
	g.a.done()
}

// Lift lifts the finger, where it is: a tap where it went down presses.
func (g *Finger) Lift() {
	g.a.t.Helper()
	g.a.step("lift")
	g.a.frame(g.f)
	g.a.fingerLifted(g.f)
	g.a.done()
}

// LiftAt lifts the finger at at, in the coordinates of the view it went
// down on, a display frame later, with no move reported on the way.
func (g *Finger) LiftAt(at driver.Point) {
	g.a.t.Helper()
	g.a.step("lift(%v)", at)
	g.a.frame(g.f)
	f := g.f
	f.last, f.at = f.at, g.pagePoint(at)
	g.a.fingerLifted(f)
	g.a.done()
}

// Cancel ends the finger as the system does when it takes the touches:
// no press.
func (g *Finger) Cancel() {
	g.a.t.Helper()
	g.a.step("cancel")
	f := g.f
	if f.mode == dragHandle {
		g.a.dropFinger(f)
		g.a.scrollEvent(f.view, driver.EventScrollDragEnd)
		g.a.scrollEvent(f.view, driver.EventScrollEnd)
		g.a.done()
		return
	}
	if f.reporting {
		g.a.touchFinger(f, driver.GestureCancelled, 0)
		f.reporting = false
	}
	g.a.dropFinger(f)
	if f.pressed && !f.cancelled {
		f.cancelled = true
		ev := g.a.pressEvent(f.press, f.start)
		ev.Kind = driver.EventPressUp
		g.a.send(f.press, ev)
	}
	g.a.done()
}

// touchFinger reports f's phase in EventTouch; while f is among the fingers
// Touch currently holds down, Touches lists all active fingers in order with
// Changed set only on f.
func (a *App) touchFinger(f *finger, phase driver.GesturePhase, target driver.NodeID) {
	if !a.listensToTouches() {
		return
	}
	var touches []driver.Touch
	if slices.Contains(a.fingers, f) {
		touches = make([]driver.Touch, len(a.fingers))
		for i, cur := range a.fingers {
			touches[i] = driver.Touch{
				ID:           cur.id,
				PagePosition: cur.at,
				Changed:      cur == f,
			}
		}
	} else {
		touches = []driver.Touch{{ID: f.id, PagePosition: f.at, Changed: true}}
	}
	elapsed := f.t0 + f.elapsed
	if f.id != 0 {
		elapsed = a.Clock.Now().Sub(a.start)
	}
	a.dispatch(driver.Event{
		Kind:    driver.EventTouch,
		ID:      target,
		Phase:   phase,
		Time:    elapsed,
		Touches: touches,
	})
}

func (a *App) dropFinger(f *finger) {
	if i := slices.Index(a.fingers, f); i >= 0 {
		a.fingers = slices.Delete(a.fingers, i, i+1)
	}
}

// frame takes one display frame of a gesture.
func (a *App) frame(f *finger) {
	a.elapse(driver.FrameInterval)
	f.elapsed += driver.FrameInterval
}

func (a *App) pressIn(f *finger) {
	if f.press != nil && !f.pressed && !f.cancelled {
		f.pressed = true
		ev := a.pressEvent(f.press, f.start)
		ev.Kind = driver.EventPressDown
		a.send(f.press, ev)
	}
}

func (a *App) fingerMoved(f *finger, at driver.Point) {
	f.last, f.at = f.at, at
	f.moved = true
	t := driver.Point{X: at.X - f.start.X, Y: at.Y - f.start.Y}
	if f.reporting {
		a.touchFinger(f, driver.GestureChanged, 0)
	}
	distance := driver.Points(math.Hypot(float64(t.X), float64(t.Y)))
	if f.pressed && !f.cancelled && distance > pressSlop {
		f.cancelled = true
		ev := a.pressEvent(f.press, f.start)
		ev.Kind = driver.EventPressUp
		a.send(f.press, ev)
	}
	// The touch responder heard the move above: a claim blocks native
	// drags before one starts.
	if f.mode == dragIdle {
		a.startDrag(f, t)
	}
	switch f.mode {
	case dragPan:
		a.pan(f, driver.GestureChanged, t)
	case dragScroll:
		a.dragScroll(f)
	case dragHandle:
		a.scrollView(f.view, f.handleDrag.Offset(f.view.localPoint(at)))
	}
}

// startDrag decides what takes a drag translated by t, as platforms do
// once it passes the slop: the innermost pan it activates, else the
// innermost scroll view it runs along that can move that way.
func (a *App) startDrag(f *finger, t driver.Point) {
	if a.blocked {
		f.mode = dragFree
		return
	}
	vertical := math.Abs(float64(t.Y)) >= math.Abs(float64(t.X))
	for _, v := range f.chain {
		if v.Events.Has(driver.EventPan) {
			switch v.Props.PanActivation.Decide(t) {
			case 1:
				f.mode, f.view = dragPan, v
				a.pan(f, driver.GestureBegan, t)
				return
			case 0:
				// An undecided pan holds the drag back.
				return
			}
		}
		scrollable := v.Kind == KindScroll && !v.Scroll.Behavior.NoScroll && v.Scroll.Horizontal != vertical ||
			v.Kind == KindInput && v.Input.Multiline && vertical
		if scrollable &&
			driver.Points(math.Hypot(float64(t.X), float64(t.Y))) >= driver.DefaultPanSlop && a.canScroll(v, t) {
			if f.reporting {
				// The scroll view takes the touches over.
				a.touchFinger(f, driver.GestureCancelled, 0)
				f.reporting = false
			}
			a.dropFinger(f)
			f.mode, f.view, f.from, f.grabbed = dragScroll, v, v.Offset, f.at
			a.scrollEvent(v, driver.EventScrollDragStart)
			return
		}
	}
	if driver.Points(math.Hypot(float64(t.X), float64(t.Y))) >= driver.DefaultPanSlop {
		f.mode = dragFree
	}
}

// canScroll reports whether scroll view v moves for a finger translated
// by t: its content goes that way, or a refreshable view is pulled down
// at its top.
func (a *App) canScroll(v *View, t driver.Point) bool {
	at, end, d := v.Offset.Y, v.scrollEnd(), -t.Y
	if v.Scroll.Horizontal {
		at, d = v.Offset.X, -t.X
	}
	if d < 0 {
		return at > 0 || !v.Scroll.Horizontal && v.Scroll.Refreshable && !v.Scroll.Refreshing
	}
	return at < end
}

// scrollEnd is the largest offset of scroll view v along its axis.
func (v *View) scrollEnd() driver.Points {
	in := v.Scroll.Behavior.ContentInset
	if v.Scroll.Horizontal {
		return max(v.Content.Width*v.contentScale()-v.Frame.Size.Width, 0) + in.Right
	}
	return max(v.Content.Height*v.contentScale()-v.Frame.Size.Height, 0) + in.Bottom
}

func (a *App) pan(f *finger, phase driver.GesturePhase, t driver.Point) {
	ev := driver.Event{Kind: driver.EventPan, ID: f.view.ID, Phase: phase, Point: t, Position: f.view.localPoint(f.at), PagePosition: f.at, Velocity: f.velocity()}
	// A platform moves bound values before it reports the move.
	a.anim.Gesture(&ev)
	a.dispatch(ev)
}

// velocity is the finger's, in points per second, over its last frame.
func (f *finger) velocity() driver.Point {
	s := driver.Points(driver.FrameInterval.Seconds())
	return driver.Point{X: (f.at.X - f.last.X) / s, Y: (f.at.Y - f.last.Y) / s}
}

// dragScroll moves the scroll view with the finger, within its content,
// or past its top when it refreshes.
func (a *App) dragScroll(f *finger) {
	v := f.view
	off := v.Offset
	if v.Scroll.Horizontal {
		off.X = min(max(f.from.X-(f.at.X-f.grabbed.X), -v.Scroll.Behavior.ContentInset.Left), v.scrollEnd())
	} else {
		lo := -v.Scroll.Behavior.ContentInset.Top
		if v.Scroll.Refreshable {
			lo = -math.MaxFloat32
		}
		off.Y = min(max(f.from.Y-(f.at.Y-f.grabbed.Y), lo), v.scrollEnd())
	}
	a.scrollView(v, off)
}

// scrollView moves v to off as a user's scroll and reports it.
func (a *App) scrollView(v *View, off driver.Point) {
	if v.Kind == KindInput {
		a.syncInputContent(v)
	}
	v.Offset = off
	a.anim.Scroll(v.ID, off)
	a.pullValue(v)
	ev := driver.Event{Kind: driver.EventScroll, ID: v.ID, Point: off, Value: v.ZoomScale, Count: v.Applied}
	if v.Kind == KindInput && v.Input.Multiline {
		ev.Size = v.Content
	}
	a.dispatch(ev)
}

// pulled is how far vertical scroll view v is pulled past its top.
func (v *View) pulled() driver.Points {
	if v.Scroll.Horizontal {
		return 0
	}
	return max(-v.Offset.Y-v.Scroll.Behavior.ContentInset.Top, 0)
}

// pullValue sets the value bound to v's pull, as a platform does: how far
// it is pulled, and at least the room it keeps while refreshing.
func (a *App) pullValue(v *View) {
	if v.Scroll.Horizontal || !a.anim.Pulls(v.ID) {
		return
	}
	pull := v.pulled()
	if v.Scroll.Refreshing {
		pull = max(pull, v.Scroll.Behavior.RefreshInset())
	}
	a.anim.Pull(v.ID, pull)
}

func (a *App) fingerLifted(f *finger) {
	if f.reporting {
		a.touchFinger(f, driver.GestureEnded, 0)
		f.reporting = false
	}
	a.dropFinger(f)
	switch f.mode {
	case dragPan:
		a.pan(f, driver.GestureEnded, driver.Point{X: f.at.X - f.start.X, Y: f.at.Y - f.start.Y})
	case dragScroll:
		v := f.view
		a.scrollEvent(v, driver.EventScrollDragEnd)
		if !v.Scroll.Horizontal && v.Offset.Y < -v.Scroll.Behavior.ContentInset.Top {
			if v.pulled() >= v.Scroll.Behavior.RefreshThreshold() && v.Scroll.Refreshable && !v.Scroll.Refreshing {
				a.dispatch(driver.Event{Kind: driver.EventRefresh, ID: v.ID, Point: v.Offset, Count: v.Applied})
			}
			// It springs back to its top.
			a.scrollEvent(v, driver.EventMomentumStart)
			a.scrollView(v, v.clamp(v.Offset))
			a.scrollEvent(v, driver.EventMomentumEnd)
		}
		a.settle(v)
	case dragHandle:
		v := f.view
		a.scrollEvent(v, driver.EventScrollDragEnd)
		a.settleHandle(v)
	}
	if f.pressed && !f.cancelled {
		// Held past a long press's delay, it long-presses the view that
		// hears it, if one does, and presses nothing.
		delay := f.press.Props.DelayLongPress
		var long *View
		for _, p := range f.chain {
			if p.Events.Has(driver.EventLongPress) && !p.disabled(nil) {
				long, delay = p, p.Props.DelayLongPress
				break
			}
		}
		if delay <= 0 {
			delay = defaultLongPress
		}
		if f.longPressed || a.Clock.Now().Sub(f.downAt) >= delay {
			if !f.longPressed && long != nil {
				ev := a.pressEvent(long, f.start)
				ev.Kind = driver.EventLongPress
				a.send(long, ev)
			}
			ev := a.pressEvent(f.press, f.start)
			ev.Kind = driver.EventPressUp
			a.send(f.press, ev)
			return
		}
		// A finger that lifts where it landed taps, and taps count up as
		// presses do.
		a.countClick(f.press)
		ev := a.pressEvent(f.press, f.start)
		ev.Kind, ev.Count = driver.EventPressUp, a.clicks
		a.send(f.press, ev)
		ev.Kind = driver.EventPress
		a.send(f.press, ev)
	}
}

// Hover moves the mouse over the middle of what selector names, as a
// desktop's pointer does: the views from it out that hover matters to
// (hover styles or hover events) replace those hovered before, which
// hear MouseLeave, the new ones MouseEnter, and each hovered view MouseMove.
func (a *App) Hover(selector string) {
	a.t.Helper()
	a.step("hover(%s)", selector)
	a.hoverAt(selector, nil)
}

// HoverAt moves the mouse over what selector names as Hover does, to at in
// its coordinates: a chart's row under the pointer.
func (a *App) HoverAt(selector string, at driver.Point) {
	a.t.Helper()
	a.step("hoverAt(%s, %v, %v)", selector, at.X, at.Y)
	a.hoverAt(selector, &at)
}

func (a *App) hoverAt(selector string, local *driver.Point) {
	a.t.Helper()
	v := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	at := a.reveal(v)
	if local != nil {
		at = v.pagePoint(*local)
	}
	if a.target != nil {
		a.target.hover(at)
		a.done()
		return
	}
	var next []*View
	for p := a.viewAt(at, func(*View) bool { return true }); p != nil; p = p.Parent {
		if p.Events.Has(driver.EventMouseEnter) || p.Events.Has(driver.EventMouseLeave) || p.Events.Has(driver.EventMouseMove) {
			next = append(next, p)
		}
	}
	a.mouseIn = true
	a.setHovered(next, at)
	btn := a.heldMouseButton()
	for _, h := range next {
		ev := a.pressEvent(h, at)
		ev.Kind, ev.Count, ev.Button = driver.EventMouseMove, 0, btn
		a.send(h, ev)
	}
	a.done()
}

// heldMouseButton is a mouse button MouseDown holds: tree and id are the surface and view its down went to (id 0 for none), clicks is its click count, and reported whether the platform would report its up.
type heldMouseButton struct {
	tree     *core.Tree
	id       driver.NodeID
	clicks   uint32
	reported bool
}

// mouseClickState tracks consecutive clicks of one button for click counting.
type mouseClickState struct {
	view  driver.NodeID
	at    time.Time
	count uint32
}

// heldMouseButton returns the first mouse button held by MouseDown, or MouseButtonNone.
func (a *App) heldMouseButton() driver.MouseButton {
	for b := driver.MouseButtonLeft; b <= driver.MouseButtonForward; b++ {
		if _, ok := a.heldButtons[b]; ok {
			return b
		}
	}
	return driver.MouseButtonNone
}

// mergeHeldModifiers merges explicit modifiers with any modifier keys currently held by KeyDown.
func (a *App) mergeHeldModifiers(mods driver.Modifiers) driver.Modifiers {
	held := a.heldModifiers()
	return driver.Modifiers{
		Control:  mods.Control || held.Control,
		Alt:      mods.Alt || held.Alt,
		Shift:    mods.Shift || held.Shift,
		Platform: mods.Platform || held.Platform,
	}
}

// checkMouseButton validates that button is one of the five mouse buttons.
func (a *App) checkMouseButton(button driver.MouseButton) {
	a.t.Helper()
	if button < driver.MouseButtonLeft || button > driver.MouseButtonForward {
		a.t.Fatalf("nsgotest: %s: mouse button must be one of left, right, middle, back or forward, got %s", a.stepName, button)
	}
}

// MouseDown presses button on the middle of what selector names and holds it until MouseUp or BlurWindow.
func (a *App) MouseDown(selector string, button driver.MouseButton) {
	a.t.Helper()
	a.MouseDownWith(selector, button, driver.Modifiers{})
}

// MouseDownWith presses button as MouseDown does, with mods held.
func (a *App) MouseDownWith(selector string, button driver.MouseButton, mods driver.Modifiers) {
	a.t.Helper()
	if mods == (driver.Modifiers{}) {
		a.step("mouseDown(%s, %s)", selector, button)
	} else {
		a.step("mouseDownWith(%s, %s, %s)", selector, button, modifierNames(mods))
	}
	a.mouseButton(selector, nil, button, mods, true)
}

// MouseDownAt presses button at local point at in what selector names and holds it until MouseUp or BlurWindow.
func (a *App) MouseDownAt(selector string, at driver.Point, button driver.MouseButton) {
	a.t.Helper()
	a.MouseDownAtWith(selector, at, button, driver.Modifiers{})
}

// MouseDownAtWith presses button as MouseDownAt does, with mods held.
func (a *App) MouseDownAtWith(selector string, at driver.Point, button driver.MouseButton, mods driver.Modifiers) {
	a.t.Helper()
	if mods == (driver.Modifiers{}) {
		a.step("mouseDownAt(%s, %v, %v, %s)", selector, at.X, at.Y, button)
	} else {
		a.step("mouseDownAtWith(%s, %v, %v, %s, %s)", selector, at.X, at.Y, button, modifierNames(mods))
	}
	a.mouseButton(selector, &at, button, mods, true)
}

// MouseUp releases button held by MouseDown at the middle of what selector names. Releasing a button not held fails the step.
func (a *App) MouseUp(selector string, button driver.MouseButton) {
	a.t.Helper()
	a.MouseUpWith(selector, button, driver.Modifiers{})
}

// MouseUpWith releases button as MouseUp does, with mods held.
func (a *App) MouseUpWith(selector string, button driver.MouseButton, mods driver.Modifiers) {
	a.t.Helper()
	if mods == (driver.Modifiers{}) {
		a.step("mouseUp(%s, %s)", selector, button)
	} else {
		a.step("mouseUpWith(%s, %s, %s)", selector, button, modifierNames(mods))
	}
	a.mouseButton(selector, nil, button, mods, false)
}

// MouseUpAt releases button held by MouseDown at local point at in what selector names.
func (a *App) MouseUpAt(selector string, at driver.Point, button driver.MouseButton) {
	a.t.Helper()
	a.MouseUpAtWith(selector, at, button, driver.Modifiers{})
}

// MouseUpAtWith releases button as MouseUpAt does, with mods held.
func (a *App) MouseUpAtWith(selector string, at driver.Point, button driver.MouseButton, mods driver.Modifiers) {
	a.t.Helper()
	if mods == (driver.Modifiers{}) {
		a.step("mouseUpAt(%s, %v, %v, %s)", selector, at.X, at.Y, button)
	} else {
		a.step("mouseUpAtWith(%s, %v, %v, %s, %s)", selector, at.X, at.Y, button, modifierNames(mods))
	}
	a.mouseButton(selector, &at, button, mods, false)
}

func (a *App) mouseButton(selector string, local *driver.Point, button driver.MouseButton, mods driver.Modifiers, down bool) {
	a.t.Helper()
	a.checkMouseButton(button)
	v := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	at := a.reveal(v)
	if local != nil {
		at = v.pagePoint(*local)
	}
	if a.target != nil {
		a.target.mouseButton(at, button, mods, down)
		a.done()
		return
	}
	mods = a.mergeHeldModifiers(mods)
	if down {
		a.inputBy(driver.ModalityPointer)
		if prev, ok := a.heldButtons[button]; ok {
			delete(a.heldButtons, button)
			if prev.reported && prev.tree != nil {
				prev.tree.Dispatch(driver.Event{Kind: driver.EventMouseUp, ID: prev.id, Page: at, Modifiers: mods, Button: button})
			}
		}
		a.keyMatcher.Reset()
		target := a.viewAt(at, func(v *View) bool { return v.Events.Has(driver.EventMouseDown) })
		var targetID driver.NodeID
		if target != nil {
			targetID = target.ID
		}
		clicks := a.countMouseClick(button, targetID)
		entry := heldMouseButton{clicks: clicks}
		switch {
		case target != nil:
			entry = heldMouseButton{tree: a.tree, id: target.ID, clicks: clicks, reported: true}
			a.tree.Dispatch(driver.Event{
				Kind: driver.EventMouseDown, ID: target.ID,
				Point: target.localPoint(at), Page: at,
				Modifiers: mods, Button: button, Count: clicks,
			})
		case a.heldMouse:
			entry = heldMouseButton{tree: a.tree, clicks: clicks, reported: true}
			a.tree.Dispatch(driver.Event{
				Kind: driver.EventMouseDown, Page: at,
				Modifiers: mods, Button: button, Count: clicks,
			})
		}
		if a.heldButtons == nil {
			a.heldButtons = map[driver.MouseButton]heldMouseButton{}
		}
		a.heldButtons[button] = entry
		a.done()
		return
	}
	h, ok := a.heldButtons[button]
	if !ok {
		a.t.Fatalf("nsgotest: %s: %s button is not held; MouseDown holds a button", a.stepName, button)
	}
	delete(a.heldButtons, button)
	if h.reported && h.tree != nil {
		ev := driver.Event{
			Kind: driver.EventMouseUp, ID: h.id,
			Page: at, Modifiers: mods, Button: button, Count: h.clicks,
		}
		if h.id != 0 {
			if target := a.views[h.id]; target != nil {
				ev.Point = target.localPoint(at)
			}
		}
		h.tree.Dispatch(ev)
	}
	a.done()
}

// countMouseClick counts consecutive clicks of button on targetID within 500 ms.
func (a *App) countMouseClick(button driver.MouseButton, targetID driver.NodeID) uint32 {
	now := a.Clock.Now()
	if a.mouseClicks == nil {
		a.mouseClicks = map[driver.MouseButton]mouseClickState{}
	}
	st := a.mouseClicks[button]
	if st.view == targetID && !st.at.IsZero() && now.Sub(st.at) <= 500*time.Millisecond {
		st.count++
	} else {
		st.view = targetID
		st.count = 1
	}
	st.at = now
	a.mouseClicks[button] = st
	return st.count
}

// BlurWindow simulates the window losing focus (resign key / blur), releasing every held key and held mouse button just as desktop and web platforms do on focus loss.
func (a *App) BlurWindow() {
	a.t.Helper()
	a.step("blurWindow()")
	if a.target != nil {
		a.target.blurWindow()
		a.done()
		return
	}
	a.keyMatcher.Reset()
	for identity, h := range a.held {
		delete(a.held, identity)
		if h.reported && h.tree != nil {
			h.tree.Dispatch(driver.Event{Kind: driver.EventKeyUp, ID: h.id, Text: h.name, KeyCode: h.code})
		}
	}
	for b := driver.MouseButtonLeft; b <= driver.MouseButtonForward; b++ {
		if h, ok := a.heldButtons[b]; ok {
			delete(a.heldButtons, b)
			if h.reported && h.tree != nil {
				h.tree.Dispatch(driver.Event{Kind: driver.EventMouseUp, ID: h.id, Button: b})
			}
		}
	}
	a.done()
}

// revealViewport excludes an unrelated native view covering a viewport edge, such as a tab bar. Scroll gestures start in the remaining visible area; an outer scroll can reveal an entirely covered inner viewport.
func (a *App) revealViewport(v, scroll *View, at driver.Point) (driver.Bounds, bool) {
	b := scroll.zoomedFrame()
	for p := scroll.Parent; p != nil; p = p.Parent {
		if p.Kind != KindScroll && !p.Style.Clip {
			continue
		}
		c := p.zoomedFrame()
		left, top := max(b.Origin.X, c.Origin.X), max(b.Origin.Y, c.Origin.Y)
		right, bottom := min(b.Origin.X+b.Size.Width, c.Origin.X+c.Size.Width), min(b.Origin.Y+b.Size.Height, c.Origin.Y+c.Size.Height)
		b = driver.Bounds{Origin: driver.Point{X: left, Y: top}, Size: driver.Size{Width: max(0, right-left), Height: max(0, bottom-top)}}
	}
	probe := at
	if probe.X < b.Origin.X || probe.X >= b.Origin.X+b.Size.Width {
		probe.X = b.Origin.X + b.Size.Width/2
	}
	if probe.Y < b.Origin.Y || probe.Y >= b.Origin.Y+b.Size.Height {
		probe.Y = b.Origin.Y + b.Size.Height/2
	}
	hit := a.viewAt(probe, func(*View) bool { return true })
	if hit == nil || hit.Kind != KindNative || v.within(hit) || hit.within(v) {
		return b, b != scroll.zoomedFrame()
	}
	c := hit.zoomedFrame()
	trim := func(start, size, coverStart, coverSize driver.Points) (driver.Points, driver.Points) {
		end, coverEnd := start+size, coverStart+coverSize
		if coverStart <= start && coverEnd > start {
			next := min(end, coverEnd)
			return next, end - next
		}
		if coverStart < end && coverEnd >= end {
			return start, max(0, coverStart-start)
		}
		return start, size
	}
	if c.Origin.X <= b.Origin.X && c.Origin.X+c.Size.Width >= b.Origin.X+b.Size.Width {
		b.Origin.Y, b.Size.Height = trim(b.Origin.Y, b.Size.Height, c.Origin.Y, c.Size.Height)
	}
	if c.Origin.Y <= b.Origin.Y && c.Origin.Y+c.Size.Height >= b.Origin.Y+b.Size.Height {
		b.Origin.X, b.Size.Width = trim(b.Origin.X, b.Size.Width, c.Origin.X, c.Size.Width)
	}
	return b, b != scroll.zoomedFrame()
}

// reveal brings the middle of a named view into its scroll viewports before picking at it, as a target's native steps do.
func (a *App) reveal(v *View) driver.Point {
	if a.target != nil {
		return a.target.reveal(v)
	}
	for range 30 {
		_, at := v.center()
		moved := false
		for p := v.Parent; p != nil; p = p.Parent {
			if p.Kind != KindScroll || p.Scroll.Behavior.NoScroll {
				continue
			}
			local := p.localPoint(at)
			viewport := driver.Bounds{Size: p.Frame.Size}
			if shown, clipped := a.revealViewport(v, p, at); clipped {
				if shown.Size.Width <= 0 || shown.Size.Height <= 0 {
					continue
				}
				near := p.localPoint(shown.Origin)
				far := p.localPoint(driver.Point{X: shown.Origin.X + shown.Size.Width, Y: shown.Origin.Y + shown.Size.Height})
				viewport = driver.Bounds{Origin: near, Size: driver.Size{Width: far.X - near.X, Height: far.Y - near.Y}}
			}
			if viewport.Contains(local) {
				continue
			}
			off := p.Offset
			if p.Scroll.Horizontal || p.Scroll.Zooms() {
				off.X += local.X - (viewport.Origin.X + viewport.Size.Width/2)
			}
			if !p.Scroll.Horizontal || p.Scroll.Zooms() {
				off.Y += local.Y - (viewport.Origin.Y + viewport.Size.Height/2)
			}
			if off = p.clamp(off); off != p.Offset {
				a.scrollView(p, off)
				moved = true
				break
			}
		}
		if !moved {
			return at
		}
	}
	_, at := v.center()
	return at
}

// SelectText has the selection of the Selectable view selector names touch box of its texts, in the view, no Size clearing it, as the platforms report it. The text OnTextSelection receives is that of the texts box overlaps, whole, as a copy gives it: texts on one row joined by a tab and the others by a line break, hidden spans left out. Ranges is each such text's whole content, with the text's Ref.
func (a *App) SelectText(selector string, box driver.Bounds) {
	a.t.Helper()
	a.step("selectText(%s, %v)", selector, box)
	v := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	text := ""
	var item *driver.ClipboardItem
	var ranges []driver.SelectedRange
	if box.Size.Width > 0 && box.Size.Height > 0 {
		var chosen areaTexts
		for _, t := range areaTextsOf(v) {
			if overlaps(t.frame, box) {
				chosen = append(chosen, t)
			}
		}
		var m driver.SelectionModel
		m.SelectAll(chosen)
		text = m.Text(chosen)
		if ci, ok := m.ClipboardItem(chosen); ok {
			item = &ci
		}
		for _, r := range m.Ranges(chosen) {
			ranges = append(ranges, driver.SelectedRange{ID: chosen[r.Text].v.ID, Start: r.Start, End: r.End})
		}
	}
	if text != "" {
		a.selectedArea, a.selectedText, a.selectedItem = v.ID, text, item
	} else if a.selectedArea == v.ID {
		a.selectedArea, a.selectedText, a.selectedItem = 0, "", nil
	}
	a.send(v, driver.Event{Kind: driver.EventSelectionChange, Point: box.Origin, Size: box.Size, Text: text, Ranges: ranges})
	a.done()
}

// SelectTextRange has the selection of the Selectable view selector names run from UTF-16 offset start of the text from names to offset end of the text to names, both inside it, as a drag on the platforms does, the ends swapped when to comes before from. OnTextSelection receives the text, the extent of the texts the selection touches and the per-text ranges, each with its text's Ref: where SelectText selects the whole texts a box overlaps, this selects a part, so an app can tell texts of the same content apart.
func (a *App) SelectTextRange(selector, from string, start int, to string, end int) {
	a.t.Helper()
	a.step("selectTextRange(%s, %s, %d, %s, %d)", selector, from, start, to, end)
	v := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	texts := areaTextsOf(v)
	index := func(sel string) *View {
		return a.pick(selector+" >> "+sel, "text", func(m *View) (*View, bool) {
			if m.Kind != KindText {
				return nil, false
			}
			return m, true
		})
	}
	at, endAt := texts.index(index(from)), texts.index(index(to))
	if at < 0 || endAt < 0 {
		missing := from
		if at >= 0 {
			missing = to
		}
		a.t.Fatalf("nsgotest: %q is not a selectable text of %s\n%s", missing, selector, a.Dump())
	}
	var m driver.SelectionModel
	text := ""
	var item *driver.ClipboardItem
	var ranges []driver.SelectedRange
	if m.Set(texts, driver.TextPosition{Text: at, Offset: start},
		driver.TextPosition{Text: endAt, Offset: end}) {
		text = m.Text(texts)
		if ci, ok := m.ClipboardItem(texts); ok {
			item = &ci
		}
		for _, r := range m.Ranges(texts) {
			ranges = append(ranges, driver.SelectedRange{ID: texts[r.Text].v.ID, Start: r.Start, End: r.End})
		}
	}
	b := m.Extent(texts)
	if text != "" {
		a.selectedArea, a.selectedText, a.selectedItem = v.ID, text, item
	} else if a.selectedArea == v.ID {
		a.selectedArea, a.selectedText, a.selectedItem = 0, "", nil
	}
	a.send(v, driver.Event{Kind: driver.EventSelectionChange, Point: b.Origin, Size: b.Size, Text: text, Ranges: ranges})
	a.done()
}

// areaTextsOf are a selection area's texts as driver.SelectionModel reads them, in document order with their frames in the area.
func areaTextsOf(area *View) areaTexts {
	origin := area.surfaceFrame().Origin
	var texts areaTexts
	var walk func(*View)
	walk = func(n *View) {
		if n.Kind == KindText {
			f := n.surfaceFrame()
			f.Origin.X -= origin.X
			f.Origin.Y -= origin.Y
			if n.Props.Selectable != driver.SelectableOff {
				texts = append(texts, areaText{n, f})
			}
			return
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(area)
	return texts
}

// index returns where v is among the area's texts, and -1 without it.
func (t areaTexts) index(v *View) int {
	for i := range t {
		if t[i].v == v {
			return i
		}
	}
	return -1
}

// overlaps reports whether a and b share some area.
func overlaps(a, b driver.Bounds) bool {
	return a.Origin.X < b.Origin.X+b.Size.Width && b.Origin.X < a.Origin.X+a.Size.Width &&
		a.Origin.Y < b.Origin.Y+b.Size.Height && b.Origin.Y < a.Origin.Y+a.Size.Height
}

// areaText is a text of a selection area and its frame in the area.
type areaText struct {
	v     *View
	frame driver.Bounds
}

// areaTexts are an area's texts as driver.SelectionModel reads them.
type areaTexts []areaText

func (t areaTexts) Len() int                           { return len(t) }
func (t areaTexts) Content(i int) string               { return t[i].v.Text }
func (t areaTexts) Frame(i int) driver.Bounds          { return t[i].frame }
func (t areaTexts) OffsetAt(i int, _ driver.Point) int { return 0 }
func (t areaTexts) Key(i int) uint64                   { return uint64(t[i].v.ID) }
func (t areaTexts) Spans(i int) []driver.TextSpan      { return t[i].v.Spans }

// HoverOut moves the mouse out of the surface: every view hovered hears
// MouseLeave.
func (a *App) HoverOut() {
	a.t.Helper()
	a.step("hoverOut")
	if a.target != nil {
		a.target.hover(driver.Point{X: -1, Y: -1})
		a.done()
		return
	}
	a.mouseIn = false
	a.setHovered(nil, driver.Point{})
	a.done()
}

// ActiveCursor describes the resolved pointer cursor over a view or at the
// current mouse position (ActiveCursor, CursorAt).
type ActiveCursor struct {
	// Cursor is the active named cursor (or the effective fallback when Custom
	// has empty images).
	Cursor driver.Cursor
	// Custom is the active CustomCursor specification, or nil when a named
	// cursor is shown.
	Custom *driver.CustomCursor
	// Source is the ImageSource selected for the surface's pixel ratio
	// (Image2x when PixelRatio >= 1.5 and Image2x is set, else Image).
	Source driver.ImageSource
	// Is2x reports whether Source is Custom.Image2x.
	Is2x bool
	// Hotspot is Custom.Hotspot clamped to the image's logical bounds (or
	// clamped to >= 0 when the image dimensions are unknown).
	Hotspot driver.Point
	// Fallback is the effective fallback named cursor.
	Fallback driver.Cursor
}

// ActiveCursor returns the resolved cursor at the current mouse position (after
// Hover or HoverAt), walking up from the view under the pointer to the nearest
// ancestor that names a cursor or custom cursor image. Returns CursorAuto when
// the pointer is outside the surface or no view under it names a cursor.
func (a *App) ActiveCursor() ActiveCursor {
	if !a.mouseIn {
		return ActiveCursor{}
	}
	v := a.viewAt(a.mouse, func(*View) bool { return true })
	return a.resolveCursor(v)
}

// CursorAt returns the resolved cursor over the view selector matches, walking
// up to its nearest ancestor that names a cursor or custom cursor image.
func (a *App) CursorAt(selector string) ActiveCursor {
	a.t.Helper()
	v := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	return a.resolveCursor(v)
}

func (a *App) resolveCursor(v *View) ActiveCursor {
	scale := float32(1)
	if a.env != nil && a.env.PixelRatio > 0 {
		scale = a.env.PixelRatio
	}
	for p := v; p != nil; p = p.Parent {
		if cc := p.Style.CursorImage; cc != nil {
			src, is2x := cc.SelectSource(scale)
			hot := driver.ClampHotspot(cc.Hotspot, cc.LogicalSize())
			fb := cc.EffectiveFallback(p.Style.Cursor)
			if src.Empty() {
				return ActiveCursor{Cursor: fb, Custom: cc, Hotspot: hot, Fallback: fb}
			}
			return ActiveCursor{
				Cursor:   p.Style.Cursor,
				Custom:   cc,
				Source:   src,
				Is2x:     is2x,
				Hotspot:  hot,
				Fallback: fb,
			}
		}
		if p.Style.Cursor != driver.CursorAuto {
			return ActiveCursor{Cursor: p.Style.Cursor, Fallback: p.Style.Cursor}
		}
	}
	return ActiveCursor{}
}

// setHovered makes next, innermost first, the views hovered: those that
// leave hear MouseLeave, innermost first, and those that come MouseEnter,
// outermost first.
func (a *App) setHovered(next []*View, at driver.Point) {
	for _, h := range a.hovered {
		if !containsView(next, h) && a.views[h.ID] == h {
			h.Hovered = false
			ev := a.pressEvent(h, a.mouse)
			ev.Kind, ev.Count = driver.EventMouseLeave, 0
			a.send(h, ev)
		}
	}
	for _, h := range slices.Backward(next) {
		if !containsView(a.hovered, h) {
			h.Hovered = true
			ev := a.pressEvent(h, at)
			ev.Kind, ev.Count = driver.EventMouseEnter, 0
			a.send(h, ev)
		}
	}
	a.hovered, a.mouse = next, at
}

// Scroll drags the scroll view selector names (the match, the nearest
// scroll view around it, else the first in it) by distance points along
// its axis, 10 points a display frame within its content, as a finger
// does: ScrollDragStart, the offsets as platforms report them, then
// ScrollDragEnd. It fails when the view cannot move that way at all or
// the user cannot scroll it.
func (a *App) Scroll(selector string, distance driver.Points) {
	a.t.Helper()
	a.step("scroll(%s, %v)", selector, distance)
	isScroll := func(v *View) bool {
		return v.Kind == KindScroll || v.Kind == KindInput && v.Input.Multiline
	}
	v := a.pick(selector, "scroll view", func(m *View) (*View, bool) {
		t := m.upTo(isScroll)
		if t == nil {
			t = m.downTo(isScroll)
		}
		return t, t != nil && !t.Scroll.Behavior.NoScroll
	})
	at := func() driver.Points {
		if v.Scroll.Horizontal {
			return v.Offset.X
		}
		return v.Offset.Y
	}
	start := at()
	to := min(max(start+distance, 0), v.scrollEnd())
	if math.Abs(float64(to-start)) < 0.5 {
		a.t.Fatalf("nsgotest: %q cannot scroll by %v: it is at %v of %v", selector, distance, start, v.scrollEnd())
	}
	if a.target != nil {
		a.target.scroll(v, to-start)
		a.done()
		return
	}
	a.scrollEvent(v, driver.EventScrollDragStart)
	f := &finger{}
	// Keep dragging from the current offset even if the app scrolls in between frames.
	left := to - start
	for frames := int(math.Abs(float64(left))/dragStep) + 1; frames > 0 && left != 0; frames-- {
		step := min(max(left, -dragStep), dragStep)
		left -= step
		next := min(max(at()+step, 0), v.scrollEnd())
		off := v.Offset
		if v.Scroll.Horizontal {
			off.X = next
		} else {
			off.Y = next
		}
		a.scrollView(v, off)
		a.frame(f)
	}
	a.scrollEvent(v, driver.EventScrollDragEnd)
	a.settle(v)
	a.done()
}

// ScrollTo reports that the scroll view selector matches is at offset, as
// a platform reports where it is; it moves no finger.
func (a *App) ScrollTo(selector string, offset driver.Point) {
	a.t.Helper()
	v := a.Find(selector)
	a.scrollView(v, offset)
}

// ScrollIntoView scrolls the nearest enclosing scroll view around the view
// selector matches until the match's frame is fully visible inside its visible
// viewport (accounting for content insets), or as much of it as fits aligned
// to the nearest edge. It does nothing when the match is already in view, and
// fails when no scrollable scroll view encloses the match.
func (a *App) ScrollIntoView(selector string) {
	a.t.Helper()
	a.step("scrollIntoView(%s)", selector)
	match := a.pick(selector, "view", func(m *View) (*View, bool) { return m, true })
	var scroll *View
	var disabledScroll bool
	for p := match.Parent; p != nil; p = p.Parent {
		if p.Kind == KindModal {
			break
		}
		if p.Kind == KindScroll {
			if p.Scroll.Behavior.NoScroll {
				disabledScroll = true
				continue
			}
			scroll = p
			break
		}
	}
	if scroll == nil {
		if disabledScroll {
			a.t.Fatalf("nsgotest: scrollIntoView(%s): enclosing scroll view has scrolling disabled\n%s", selector, a.Dump())
		}
		a.t.Fatalf("nsgotest: scrollIntoView(%s): no scroll view encloses %q\n%s", selector, selector, a.Dump())
	}
	delta := scrollIntoViewDelta(match, scroll)
	if math.Abs(float64(delta.X)) < 0.5 && math.Abs(float64(delta.Y)) < 0.5 {
		a.done()
		return
	}
	if a.target != nil {
		a.target.scrollIntoView(match, scroll)
		a.done()
		return
	}
	a.scrollEvent(scroll, driver.EventScrollDragStart)
	f := &finger{}
	left := delta
	for frames := int(math.Max(math.Abs(float64(left.X)), math.Abs(float64(left.Y)))/dragStep) + 1; frames > 0 && (left.X != 0 || left.Y != 0); frames-- {
		sx := min(max(left.X, -dragStep), dragStep)
		sy := min(max(left.Y, -dragStep), dragStep)
		left.X -= sx
		left.Y -= sy
		off := scroll.clamp(driver.Point{X: scroll.Offset.X + sx, Y: scroll.Offset.Y + sy})
		a.scrollView(scroll, off)
		a.frame(f)
	}
	a.scrollEvent(scroll, driver.EventScrollDragEnd)
	a.settle(scroll)
	a.done()
}

// scrollIntoViewDelta returns the clamped offset delta needed to bring match's
// frame into scroll's visible viewport (accounting for content insets) along
// the axes scroll can scroll.
func scrollIntoViewDelta(match, scroll *View) driver.Point {
	box := match.localBoundsIn(scroll)
	in := scroll.Scroll.Behavior.ContentInset
	vpLeft, vpRight := in.Left, scroll.Frame.Size.Width-in.Right
	if vpRight <= vpLeft {
		vpLeft, vpRight = 0, scroll.Frame.Size.Width
	}
	vpTop, vpBottom := in.Top, scroll.Frame.Size.Height-in.Bottom
	if vpBottom <= vpTop {
		vpTop, vpBottom = 0, scroll.Frame.Size.Height
	}
	to := scroll.Offset
	if scroll.Scroll.Horizontal || scroll.Scroll.Zooms() {
		to.X += scrollAxisDelta(box.Origin.X, box.Origin.X+box.Size.Width, vpLeft, vpRight)
	}
	if !scroll.Scroll.Horizontal || scroll.Scroll.Zooms() {
		to.Y += scrollAxisDelta(box.Origin.Y, box.Origin.Y+box.Size.Height, vpTop, vpBottom)
	}
	to = scroll.clamp(to)
	return driver.Point{X: to.X - scroll.Offset.X, Y: to.Y - scroll.Offset.Y}
}

// scrollAxisDelta returns the minimal offset change along one axis to bring
// [itemStart, itemEnd] into [vpStart, vpEnd], or align its nearest edge so as
// much as fits is visible when the item is larger than the viewport.
func scrollAxisDelta(itemStart, itemEnd, vpStart, vpEnd driver.Points) driver.Points {
	if itemEnd-itemStart <= vpEnd-vpStart {
		if itemStart < vpStart {
			return itemStart - vpStart
		}
		if itemEnd > vpEnd {
			return itemEnd - vpEnd
		}
		return 0
	}
	if itemStart <= vpStart && itemEnd >= vpEnd {
		return 0
	}
	if itemStart > vpStart {
		return itemStart - vpStart
	}
	return itemEnd - vpEnd
}

func (g *Finger) pagePoint(at driver.Point) driver.Point {
	x, y := g.matrix.Apply(float64(at.X), float64(at.Y))
	return driver.Point{X: driver.Points(x), Y: driver.Points(y)}
}
