package nsgotest

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/testhost"
)

// The platform's reports: what a platform tells the app about its media,
// menus, modals and gestures, sent as the platform sends them.

// AccessibilityAction performs the accessibility action named name on what
// selector matches, as a screen reader would: an action the view or canvas
// node offers, or ActionActivate on a pressable view without it, which presses it.
func (a *App) AccessibilityAction(selector, name string) {
	a.t.Helper()
	a.step("accessibilityAction(%s, %q)", selector, name)
	v := a.Find(selector)
	if v.Node != nil {
		if v.Node.Disabled {
			a.t.Fatalf("nsgotest: %q is disabled", selector)
		}
		canvas := v.Parent
		switch {
		case canvas != nil && canvas.Events.Has(driver.EventAccessibilityAction) && v.Node.HasAction(name):
			a.dispatch(driver.Event{
				Kind:       driver.EventAccessibilityAction,
				ID:         canvas.ID,
				Text:       name,
				CanvasNode: v.Node.NodeID(),
			})
		case name == driver.ActionActivate && canvas != nil && canvas.Events.Has(driver.EventPress):
			at, page := v.center()
			canvasAt := driver.Point{X: v.Frame.Origin.X + at.X, Y: v.Frame.Origin.Y + at.Y}
			a.dispatch(driver.Event{Kind: driver.EventPress, ID: canvas.ID, Point: canvasAt, Page: page, Count: 1})
		default:
			a.t.Fatalf("nsgotest: %q offers no %q action", selector, name)
		}
		return
	}
	switch {
	case v.Props.HasAction(name) && v.Events.Has(driver.EventAccessibilityAction):
		a.dispatch(driver.Event{Kind: driver.EventAccessibilityAction, ID: v.ID, Text: name})
	case name == driver.ActionActivate && v.Events.Has(driver.EventPress):
		a.dispatch(driver.Event{Kind: driver.EventPress, ID: v.ID})
	default:
		a.t.Fatalf("nsgotest: %q offers no %q action", selector, name)
	}
}

// SelectionAction performs the custom selection menu action named name on the
// selectable view selector matches, as choosing it from the native selection menu would.
func (a *App) SelectionAction(selector, name string) {
	a.t.Helper()
	a.step("selectionAction(%s, %q)", selector, name)
	v := a.Find(selector)
	if !v.Props.SelectionArea {
		a.t.Fatalf("nsgotest: %q is not a selectable view", selector)
	}
	if a.selectedArea != v.ID || a.selectedText == "" {
		a.t.Fatalf("nsgotest: %q has no active text selection", selector)
	}
	if !v.Props.HasSelectionAction(name) {
		a.t.Fatalf("nsgotest: %q offers no selection action %q", selector, name)
	}
	a.dispatch(driver.Event{Kind: driver.EventSelectionAction, ID: v.ID, Text: name})
}

// Report sends ev as the platform reports it and settles: an event the
// steps here do not make. Platforms report most kinds only to views whose
// Events ask for them, which the test checks.
func (a *App) Report(ev Event) {
	a.t.Helper()
	a.step("report(%v)", ev.Kind)
	if ev.ID != 0 && a.views[ev.ID] == nil {
		a.t.Fatalf("nsgotest: no view %d to report %v to", ev.ID, ev.Kind)
	}
	a.dispatch(ev.driverEvent())
}

// Pan drags the view selector matches, or the one around it or under its middle with a pan, through each translation from the starting point.
func (a *App) Pan(selector string, translations ...driver.Point) {
	a.t.Helper()
	if a.target != nil {
		a.step("pan(%s, %v)", selector, translations)
		v := a.gestureView(selector, driver.EventPan)
		if len(translations) == 0 {
			return
		}
		a.drag(v, a.target.reveal(v), translations)
		return
	}
	v := a.gestureView(selector, driver.EventPan)
	at, page := v.center()
	pointer := a.defaultPanPointer()
	a.gesture(v, driver.EventPan, len(translations), func(ev *driver.Event, i int) {
		t := translations[i]
		p := driver.Point{X: page.X + t.X, Y: page.Y + t.Y}
		ev.Point = t
		ev.Position = driver.Point{X: at.X + t.X, Y: at.Y + t.Y}
		ev.PagePosition = p
		ev.ScreenPosition = a.screenPoint(p)
		ev.PointerKind = pointer
	})
}

// Pinch pinches the view selector matches, or the one around it with a pinch, through each scale in turn. Under -target it needs a test host with native pinch input, and skips the test's remaining steps without one.
func (a *App) Pinch(selector string, scales ...float32) {
	a.t.Helper()
	if a.target != nil {
		a.step("pinch(%s, %v)", selector, scales)
		v := a.gestureView(selector, driver.EventPinch)
		if len(scales) == 0 {
			return
		}
		p, ok := a.target.surface.(testhost.PinchSurface)
		if !ok {
			a.t.Skipf("nsgotest: skipping remaining steps at %s: native pinch input is unavailable on %s", a.stepName, Target())
			return
		}
		a.target.check(p.Pinch(a.target.reveal(v), scales))
		a.done()
		return
	}
	v := a.gestureView(selector, driver.EventPinch)
	at, _ := v.center()
	a.gesture(v, driver.EventPinch, len(scales), func(ev *driver.Event, i int) { ev.Value, ev.Point = scales[i], at })
}

// Wheel turns the mouse wheel over the middle of the view selector
// matches, or the one around it that takes the wheel, moving the content
// by delta, with mods held.
func (a *App) Wheel(selector string, delta driver.Point, mods driver.Modifiers) {
	a.t.Helper()
	a.step("wheel(%s, %v)", selector, delta)
	v := a.gestureView(selector, driver.EventWheel)
	at, _ := v.center()
	a.dispatch(driver.Event{Kind: driver.EventWheel, ID: v.ID, Phase: driver.GestureChanged, Point: at, Delta: delta, Modifiers: mods})
}

// TouchpadScroll scrolls two fingers on a touchpad over the middle of the
// view selector matches, or the one around it that takes the wheel,
// moving the content by each delta in turn, and lifts them at velocity,
// which the platform's momentum follows when zero. On a target it is the
// platform's trackpad gesture by the deltas' sum, without momentum.
func (a *App) TouchpadScroll(selector string, velocity driver.Point, deltas ...driver.Point) {
	a.t.Helper()
	v := a.gestureView(selector, driver.EventWheel)
	at, page := v.center()
	if a.target != nil {
		// The platform's trackpad gesture, by the deltas' sum, its offset
		// against the content's way.
		var sum driver.Point
		for _, d := range deltas {
			sum.X, sum.Y = sum.X-d.X, sum.Y-d.Y
		}
		a.step("touchpadScroll(%s, %v, %v)", selector, sum.X, sum.Y)
		a.target.check(a.target.surface.Scroll(page, sum))
		a.done()
		return
	}
	ev := driver.Event{Kind: driver.EventWheel, ID: v.ID, Point: at, Precise: true, Phase: driver.GestureBegan}
	a.dispatch(ev)
	for _, d := range deltas {
		ev.Phase, ev.Delta = driver.GestureChanged, d
		a.dispatch(ev)
	}
	ev.Phase, ev.Delta, ev.Velocity = driver.GestureEnded, driver.Point{}, velocity
	a.dispatch(ev)
}

// Rotate rotates the view selector matches, or the one around it with a
// rotation, through each angle in radians in turn.
func (a *App) Rotate(selector string, angles ...float32) {
	a.t.Helper()
	a.step("rotate(%s, %v)", selector, angles)
	v := a.gestureView(selector, driver.EventRotation)
	a.gesture(v, driver.EventRotation, len(angles), func(ev *driver.Event, i int) { ev.Value = angles[i] })
}

func (a *App) gestureView(selector string, kind driver.EventKind) *View {
	a.t.Helper()
	m := a.Find(selector)
	for p := m; p != nil; p = p.Parent {
		if p.Events.Has(kind) {
			return p
		}
	}
	// Else what a pointer at its middle finds, as over a layer that takes
	// the gestures of what lies under it.
	if m != nil {
		_, at := m.center()
		if v := a.viewAt(at, func(v *View) bool { return v.Events.Has(kind) }); v != nil {
			return v
		}
	}
	a.t.Fatalf("nsgotest: no gesture view at %q", selector)
	return nil
}

// gesture sends a gesture of n steps: began with the first, changed with
// the rest and ended with the last.
func (a *App) gesture(v *View, kind driver.EventKind, n int, step func(*driver.Event, int)) {
	if n == 0 {
		return
	}
	send := func(phase driver.GesturePhase, i int) {
		ev := driver.Event{Kind: kind, ID: v.ID, Phase: phase}
		step(&ev, i)
		// A platform moves bound values before it reports the move.
		a.anim.Gesture(&ev)
		a.dispatch(ev)
	}
	send(driver.GestureBegan, 0)
	for i := 1; i < n; i++ {
		send(driver.GestureChanged, i)
	}
	send(driver.GestureEnded, n-1)
}

// ChooseMenu chooses the application menu item at path, its labels from the menu bar down, such as "File", "New": of Menu, which on macOS is the one the main window or the app's function sent last, and on other desktops the main window's or else the one the app's function set. Headless, as the desktop platforms do, an editing role goes to the focused field first, its OnSelect running when no field takes it, and an item without OnSelect carries out its standard role: Close, Quit, Minimize, Zoom, Toggle Full Screen and the editing roles; a role the model does not carry out fails the step. Under nsgo test -target an item without OnSelect skips the test.
func (a *App) ChooseMenu(path ...string) {
	a.t.Helper()
	items := a.menu
	for i, label := range path {
		var found *driver.MenuEntry
		for k := range items {
			if items[k].Label == label {
				found = &items[k]
			}
		}
		if found == nil {
			a.t.Fatalf("nsgotest: no menu item %q", path[:i+1])
		}
		if found.Disabled {
			a.t.Fatalf("nsgotest: the menu item %q is disabled", path[:i+1])
		}
		if i == len(path)-1 {
			if found.ID == 0 && (found.Role == driver.MenuRoleNone || found.Role.HoldsMenu()) {
				a.t.Fatalf("nsgotest: menu item %q does nothing", path)
			}
			if a.target != nil {
				if found.ID == 0 {
					// The surfaces choose items by the IDs their OnSelect gets; a role alone the platform carries out.
					a.t.Skipf("nsgotest: chooseMenu(%q): the item has a role and no OnSelect, which a target cannot choose yet: it runs headless only", path)
				}
				a.step("chooseMenu(%q)", path)
				a.target.menu(a.target.surface, func(s testhost.Surface) error { return s.ChooseMenu(found.ID) })
				a.done()
				return
			}
			a.chooseMenuEntry(*found)
			return
		}
		items = found.Items
	}
}

// ChooseDockMenu chooses the item at path in the app icon's menu (desktop.SetDockMenu), its labels from the menu down, as the Dock menu on macOS and a Jump List task on Windows do.
func (a *App) ChooseDockMenu(path ...string) {
	a.t.Helper()
	items := a.dockMenu
	for i, label := range path {
		var found *driver.MenuEntry
		for k := range items {
			if items[k].Label == label {
				found = &items[k]
			}
		}
		if found == nil {
			a.t.Fatalf("nsgotest: no dock menu item %q", path[:i+1])
		}
		if found.Disabled {
			a.t.Fatalf("nsgotest: the dock menu item %q is disabled", path[:i+1])
		}
		if i == len(path)-1 {
			if found.ID == 0 {
				a.t.Fatalf("nsgotest: dock menu item %q does nothing", path)
			}
			if a.target != nil {
				a.step("chooseDockMenu(%q)", path)
				a.target.menu(a.target.surface, func(s testhost.Surface) error { return s.ChooseDockMenu(found.ID) })
				a.done()
				return
			}
			a.dispatchOn(a.dockTree, driver.Event{Kind: driver.EventDockMenu, Count: found.ID})
			return
		}
		items = found.Items
	}
}

// Tray records a live tray icon's state as the app last mounted it.
type Tray struct {
	// ID identifies the tray icon, matching SurfaceConfig.Tray and WindowRequest.Anchor.
	ID uint32
	// Title is text beside the icon on macOS; Tooltip shows on hover.
	Title, Tooltip string
	// Icon is a copy of the icon PNG bytes last mounted, or nil when none was set.
	Icon     []byte
	Template bool
	// HasView reports whether the tray icon was opened with TrayOptions.View.
	HasView bool
	// Visible reports whether the tray icon is currently visible.
	Visible bool
	// Surface is the tray icon's open view surface when HasView is true, nil otherwise.
	Surface *Surface
}

// Trays returns the live tray icons in the order they were opened. Removed icons are omitted.
func (a *App) Trays() []Tray {
	a.t.Helper()
	a.Settle()
	var out []Tray
	for _, id := range a.trayOrder {
		rec, exists := a.trays[id]
		if !exists || rec.removed {
			continue
		}
		out = append(out, a.traySnapshot(rec))
	}
	return out
}

// Tray returns the live tray icon selector names, index:N in the order live icons were opened or title:Title for a tray's title, and fails the test unless exactly one matches.
func (a *App) Tray(selector string) Tray {
	a.t.Helper()
	a.Settle()
	return a.traySnapshot(a.trays[a.trayID(selector)])
}

func (a *App) traySnapshot(rec trayRecord) Tray {
	var surface *Surface
	if rec.view != 0 {
		if s := a.surfaceModels[rec.view]; s != nil && !s.closed {
			surface = s
		}
	}
	return Tray{
		ID:       rec.id,
		Title:    rec.title,
		Tooltip:  rec.tooltip,
		Icon:     slices.Clone(rec.icon),
		Template: rec.template,
		HasView:  rec.view != 0,
		Visible:  rec.visible,
		Surface:  surface,
	}
}

func (a *App) setTrayVisibleRecord(id uint32, visible bool) {
	if rec, exists := a.trays[id]; exists && !rec.removed {
		rec.visible = visible
		a.trays[id] = rec
	}
}

// ClickTray reports a primary or secondary click on a tray icon, headless and on macOS, Windows and Linux targets. selector is index:N in the order icons were opened, or title:Title for a tray's title. Headless clicks have no icon bounds unless bounds supplies one rectangle; desktop targets invoke the native tray action and report the platform's icon bounds when available. The click's menu, when any, can be chosen with ChoosePopup.
func (a *App) ClickTray(selector string, button core.MouseButton, bounds ...core.Bounds) {
	a.t.Helper()
	if len(bounds) > 1 {
		a.t.Fatalf("nsgotest: ClickTray takes at most one bounds value")
	}
	if button != core.MouseButtonLeft && button != core.MouseButtonRight {
		a.t.Fatalf("nsgotest: ClickTray button must be left or right")
	}
	if a.target != nil {
		a.Settle()
		a.step("clickTray(%s, %s)", selector, button)
		s, ok := a.target.traySurface()
		if !ok {
			a.t.Skip("nsgotest: ClickTray runs headless and on desktop targets")
		}
		id := a.trayID(selector)
		if err := s.ClickTray(id, button); errors.Is(err, testhost.ErrNoTray) {
			a.t.Skipf("nsgotest: %s: %v", a.stepName, err)
		} else {
			a.target.check(err)
		}
		a.done()
		return
	}
	a.Settle()
	id := a.trayID(selector)
	var data any
	if len(bounds) == 1 {
		data = bounds[0]
	}
	index := 0
	if button == core.MouseButtonRight {
		index = 1
	}
	a.dispatch(driver.Event{Kind: driver.EventTray, Count: id, Index: index, Data: data})
}

// SetTrayVisible reports that a tray icon can or cannot be seen, as macOS reports an icon its menu bar has no room for, such as one behind a MacBook's notch, so a test can check what the app shows in its place: Tray.Visible follows. selector picks the icon as ClickTray's does. Icons are visible until a test says otherwise.
func (a *App) SetTrayVisible(selector string, visible bool) {
	a.t.Helper()
	if a.target != nil {
		a.t.Skip("nsgotest: SetTrayVisible runs headless only until a tray test-host surface is available")
	}
	a.Settle()
	id := a.trayID(selector)
	a.setTrayVisibleRecord(id, visible)
	a.dispatch(driver.Event{Kind: driver.EventTrayVisible, Count: id, Finished: visible})
}

// trayID finds the open tray icon selector names, index:N in the order icons were opened or title:Title, and fails the test unless exactly one matches.
func (a *App) trayID(selector string) uint32 {
	a.t.Helper()
	kind, value, ok := strings.Cut(selector, ":")
	if !ok || (kind != "index" && kind != "title") {
		a.t.Fatalf("nsgotest: invalid tray selector %q: use title: or index:", selector)
	}
	var found bool
	var id uint32
	switch kind {
	case "index":
		index, err := strconv.Atoi(value)
		if err != nil || index < 0 {
			a.t.Fatalf("nsgotest: invalid tray index %q", value)
		}
		for _, trayID := range a.trayOrder {
			tray, exists := a.trays[trayID]
			if !exists || tray.removed {
				continue
			}
			if index == 0 {
				id, found = trayID, true
				break
			}
			index--
		}
	case "title":
		for _, trayID := range a.trayOrder {
			tray, exists := a.trays[trayID]
			if !exists || tray.removed || tray.title != value {
				continue
			}
			if found {
				a.t.Fatalf("nsgotest: tray selector %q matched more than one icon", selector)
			}
			id, found = trayID, true
		}
	}
	if !found {
		a.t.Fatalf("nsgotest: tray selector %q matched no open icon", selector)
	}
	return id
}

// ClickTrayIndex clicks the live tray icon at index in opening order.
func (a *App) ClickTrayIndex(index int, button core.MouseButton, bounds ...core.Bounds) {
	a.ClickTray("index:"+strconv.Itoa(index), button, bounds...)
}

// ClickTrayTitle clicks the live tray icon with title.
func (a *App) ClickTrayTitle(title string, button core.MouseButton, bounds ...core.Bounds) {
	a.ClickTray("title:"+title, button, bounds...)
}

// HotKey presses the registered global shortcut key (desktop.RegisterHotKey), in core.Scope.OnKey's form such as "mod+shift+6", running its callback and settling the app. It fails the test if no live registration matches key, or if the registration is taken or unsupported. It runs headless only.
func (a *App) HotKey(key string) {
	a.t.Helper()
	if a.owner != nil {
		a = a.owner
	}
	if a.target != nil {
		a.t.Skip("nsgotest: HotKey runs headless only")
	}
	a.step("hotKey(%s)", key)
	a.Settle()
	rec, ok := a.lookupHotKey(key)
	if !ok {
		a.t.Fatalf("nsgotest: %s: no live global shortcut is registered for %q", a.stepName, key)
	}
	if rec.state != core.HotKeyRegistered {
		a.t.Fatalf("nsgotest: %s: global shortcut %q is %s, not registered", a.stepName, key, rec.state)
	}
	a.dispatchOn(a.appTree, driver.Event{Kind: driver.EventHotKey, Count: rec.id})
	a.done()
}

func (a *App) lookupHotKey(key string) (hotKeyRecord, bool) {
	k := driver.NormalizeKey(key)
	if rec, ok := a.hotKeys[k]; ok {
		return rec, true
	}
	for _, alt := range a.keyNames(k) {
		if alt != k {
			if rec, ok := a.hotKeys[alt]; ok {
				return rec, true
			}
		}
	}
	return hotKeyRecord{}, false
}

// OpenLinks asks the app to open links, as the system does with a link of one of its URL schemes (url_schemes), or one a second launch on Windows and Linux names. The first registered desktop.OnOpenLinks or mobile.OnOpenLinks handler takes any waiting links. Runs headless and on iOS and Android targets.
func (a *App) OpenLinks(links ...string) {
	a.t.Helper()
	if a.target != nil {
		a.step("openLinks(%q)", links)
		surface, ok := a.target.surface.(testhost.OpenLinksSurface)
		if !ok {
			a.t.Skip("nsgotest: OpenLinks runs headless and on iOS and Android targets")
		}
		surface.OpenLinks(slices.Clone(links))
		a.done()
		return
	}
	a.dispatch(driver.Event{Kind: driver.EventOpenLinks, Data: links})
}

// ReceiveShare delivers mobile.SharedItem values as another app sharing text or
// files would. It runs headless and on iOS and Android targets.
func (a *App) ReceiveShare(items ...core.SharedItem) {
	a.t.Helper()
	items = slices.Clone(items)
	if a.target != nil {
		surface, ok := a.target.surface.(testhost.SharedItemsSurface)
		if !ok {
			a.t.Skip("nsgotest: ReceiveShare runs headless and on iOS and Android targets")
		}
		surface.ReceiveShare(items)
		a.Settle()
		return
	}
	a.dispatch(driver.Event{Kind: driver.EventShared, Data: items})
}

// ChoosePopup chooses the item at path in the context menu the app shows
// with PopupMenu, its labels from the menu down, which closes the menu.
func (a *App) ChoosePopup(path ...string) {
	a.t.Helper()
	if a.popupMenu == nil {
		a.t.Fatalf("nsgotest: no context menu shows")
	}
	items := a.popupMenu
	for i, label := range path {
		var found *driver.MenuEntry
		for k := range items {
			if items[k].Label == label {
				found = &items[k]
			}
		}
		if found == nil {
			a.t.Fatalf("nsgotest: no context menu item %q", path[:i+1])
		}
		if found.Disabled {
			a.t.Fatalf("nsgotest: the context menu item %q is disabled", path[:i+1])
		}
		if i == len(path)-1 {
			if a.target != nil {
				a.step("choosePopup(%q)", path)
				a.target.menu(a.target.popupSurface(), func(s testhost.Surface) error { return s.ChoosePopup(found.ID) })
				a.clearPopupMenu()
				a.done()
				return
			}
			if found.ID != 0 {
				a.postTo(a.popupTree, driver.Event{Kind: driver.EventMenu, Count: found.ID})
			}
			a.ClosePopup()
			return
		}
		items = found.Items
	}
}

// ClosePopup closes the context menu the app shows without choosing an
// item, as Escape or a click elsewhere does.
func (a *App) ClosePopup() {
	a.t.Helper()
	if a.target != nil {
		a.step("closePopup()")
		a.target.menu(a.target.popupSurface(), func(s testhost.Surface) error { return s.ChoosePopup(0) })
		a.clearPopupMenu()
		a.done()
		return
	}
	if a.popupID != 0 {
		a.postTo(a.popupTree, driver.Event{Kind: driver.EventMenuClosed, Count: a.popupID})
		a.clearPopupMenu()
	}
	a.Settle()
}

// EditMenuItems returns the visible labels of the touch edit menu an input opened with Ref.OpenEditMenu, in platform order, omitting Paste while the clipboard is empty (matching iOS and Android), or nil when none shows.
func (a *App) EditMenuItems() []string {
	m := a.EditMenu
	if m == nil {
		return nil
	}
	hasClip := a.Clipboard != "" || len(a.ClipboardImage) > 0 || len(a.ClipboardFiles) > 0
	selectAll := "Select All"
	if a.env.OS == core.OSAndroid {
		selectAll = "Select all"
	}
	var out []string
	if m.Actions&core.EditCut != 0 {
		out = append(out, "Cut")
	}
	if m.Actions&core.EditCopy != 0 {
		out = append(out, "Copy")
	}
	if m.Actions&core.EditPaste != 0 && hasClip {
		out = append(out, "Paste")
	}
	if m.Actions&core.EditSelectAll != 0 {
		out = append(out, selectAll)
	}
	return out
}

// ChooseEditAction chooses action from the touch edit menu an input opened with Ref.OpenEditMenu and closes the menu: EditPaste pastes the model's clipboard into the input (EventPaste), while EditCut, EditCopy and EditSelectAll report EventEditAction to it.
func (a *App) ChooseEditAction(action core.EditAction) {
	a.t.Helper()
	a.step("chooseEditAction(%d)", action)
	m := a.EditMenu
	if m == nil {
		a.t.Fatalf("nsgotest: no edit menu shows")
	}
	if m.Actions&action == 0 {
		a.t.Fatalf("nsgotest: edit menu does not offer action %d (offers %d)", action, m.Actions)
	}
	v := m.Input
	a.EditMenu = nil
	if action == core.EditPaste {
		hasClip := a.Clipboard != "" || len(a.ClipboardImage) > 0 || len(a.ClipboardFiles) > 0
		if !hasClip {
			a.t.Fatalf("nsgotest: edit menu Paste is hidden while clipboard is empty")
		}
		p := driver.PasteEvent{Text: a.Clipboard, URIs: slices.Clone(a.ClipboardFiles)}
		if len(a.ClipboardImage) > 0 {
			p.Files = []driver.PastedFile{{MIME: "image/png", Data: bytes.Clone(a.ClipboardImage)}}
		}
		a.dispatch(driver.Event{Kind: driver.EventPaste, ID: v.ID, Data: &p})
		a.Settle()
		return
	}
	a.dispatch(driver.Event{Kind: driver.EventEditAction, ID: v.ID, Count: uint32(action)})
	a.Settle()
}

// CloseEditMenu dismisses any touch edit menu shown without choosing an action.
func (a *App) CloseEditMenu() {
	a.t.Helper()
	a.EditMenu = nil
	a.Settle()
}

// CloseWindow asks the main window to close, as its close button does, and reports whether it closed: its OnClosing handlers run newest first, then OnQuitRequest handlers if the close would end the desktop app. It needs a main window open, which a macOS environment, or StartApp with a Windows or Linux one, opens, and runs headless only.
func (a *App) CloseWindow() bool {
	a.t.Helper()
	a.step("closeWindow()")
	if a.target == nil && (a.appTree == nil || a.tree == a.appTree) {
		a.t.Fatal("nsgotest: no window to close: CloseWindow needs a main window open: a macOS environment, or StartApp with a Windows or Linux one")
	}
	w := a.tree
	a.dispatch(driver.Event{Kind: driver.EventWindowClose})
	return w.Closed()
}

// RequestQuit sends a user quit request, or a forced request as at logout, to the app's OnQuitRequest handlers. An approved request counts in Quits. The step runs headless and on macOS, Windows and Linux.
func (a *App) RequestQuit(forced bool) {
	a.t.Helper()
	a.step("requestQuit(%t)", forced)
	a.requestQuit(forced)
	a.done()
}

func (a *App) requestQuit(forced bool) {
	a.t.Helper()
	a.quitRequests++
	if a.target == nil {
		a.dispatchOn(a.appTree, driver.Event{Kind: driver.EventQuitRequest, Count: a.quitRequests, Forced: forced})
		return
	}
	if s, ok := a.target.surface.(testhost.QuitSurface); ok {
		s.RequestQuit(a.quitRequests, forced)
	} else {
		a.t.Skip("nsgotest: RequestQuit runs headless or on a desktop target")
	}
}

// HeaderBack presses the back button in the system header of the screen
// selector matches, as iOS and Android draw it.
func (a *App) HeaderBack(selector string) {
	a.t.Helper()
	a.step("headerBack(%s)", selector)
	a.dispatch(driver.Event{Kind: driver.EventBack, ID: a.Find(selector).ID})
}

// SwipeClose swipes away the modal around what selector matches, as an
// iOS sheet is: the platform closes it and asks the app to remove it
// ("swipe").
func (a *App) SwipeClose(selector string) {
	a.t.Helper()
	a.step("swipeClose(%s)", selector)
	m := a.modal(selector)
	a.cancelModalPresent(m.ID)
	m.modalDismissed = true
	a.dispatch(driver.Event{Kind: driver.EventRequestClose, ID: m.ID, Text: "swipe", Finished: true})
	a.dispatch(driver.Event{Kind: driver.EventModalDismissed, ID: m.ID})
}

// SwipeAction swipes the swipe-actions row selector matches (or is inside) to
// reveal the action named action (matching its Name or Label) and presses it.
// If the action is already revealed it presses it directly.
func (a *App) SwipeAction(selector, action string) {
	a.t.Helper()
	a.done()
	a.step("swipeAction(%s, %q)", selector, action)
	m := a.Find(selector)

	var row *View
	var wantLabel string
	for p := m; p != nil; p = p.Parent {
		if lbl, ok := matchAccessibilityAction(p.Props.ActionList(), action); ok {
			if findPanTarget(p) != nil {
				row, wantLabel = p, lbl
				break
			}
		}
		if findSwipeButton(p, action, action, false) != nil && findPanTarget(p) != nil {
			row, wantLabel = p, action
			break
		}
	}
	if row == nil {
		a.t.Fatalf("nsgotest: %q offers no swipe action %q", selector, action)
	}
	if wantLabel == "" {
		wantLabel = action
	}

	pressButton := func(btn *View) {
		a.t.Helper()
		_, page := btn.center()
		if a.target != nil {
			page = a.target.reveal(btn)
		}
		a.pressAt(btn, page, 0, driver.Modifiers{})
		a.done()
	}

	if btn := findSwipeButton(row, action, wantLabel, true); btn != nil {
		pressButton(btn)
		return
	}

	pan := findPanTarget(row)
	if pan == nil {
		a.t.Fatalf("nsgotest: %q has no swipe pan target", selector)
	}

	// Pick swipe direction from the hidden button's edge inside row: a button
	// at the physical left edge is revealed by swiping right (+1), and one at
	// the physical right edge by swiping left (-1).
	dirs := []int{-1, 1}
	var trayW driver.Points
	if hidden := findSwipeButton(row, action, wantLabel, false); hidden != nil {
		tray := directChildOf(row, hidden)
		if tray != nil {
			trayW = tray.Frame.Size.Width
			rw := row.Frame.Size.Width
			if rw > 0 {
				atLeft := tray.Frame.Origin.X <= 1 && tray.Frame.Origin.X+trayW < rw-1
				atRight := tray.Frame.Origin.X > 1 && tray.Frame.Origin.X+trayW >= rw-1
				if atLeft {
					dirs = []int{1, -1}
				} else if atRight {
					dirs = []int{-1, 1}
				}
			}
		}
	}

	rowID, panID := row.ID, pan.ID
	for i, dir := range dirs {
		curPan := a.views[panID]
		curRow := a.views[rowID]
		if curPan == nil || curRow == nil {
			break
		}
		if a.target != nil {
			a.target.reveal(curPan)
			if p := a.views[panID]; p != nil {
				curPan = p
			}
			if r := a.views[rowID]; r != nil {
				curRow = r
			}
		}
		rw := curRow.Frame.Size.Width
		dist := driver.Points(120)
		if rw > 0 {
			dist = min(max(trayW, rw*0.42), rw*0.50)
			if dist < 36 {
				dist = min(driver.Points(36), rw*0.50)
			}
		}
		if i > 0 {
			// Reversing after an opposite swipe: travel further to cross closed.
			dist = min(dist+max(trayW, rw*0.25), rw*0.75)
		}
		local := driver.Point{X: curPan.Frame.Size.Width * 0.75, Y: curPan.Frame.Size.Height / 2}
		if dir > 0 {
			local.X = curPan.Frame.Size.Width * 0.25
		}
		start := curPan.pagePoint(local)
		a.drag(curPan, start, []driver.Point{{X: driver.Points(dir) * dist, Y: 0}})

		if curRow = a.views[rowID]; curRow != nil {
			if btn := findSwipeButton(curRow, action, wantLabel, true); btn != nil {
				pressButton(btn)
				return
			}
		}
	}
	a.t.Fatalf("nsgotest: swipe action %q on %q did not reveal a pressable button\n%s", action, selector, a.Dump())
}

func matchAccessibilityAction(actions []core.AccessibilityAction, want string) (string, bool) {
	for _, act := range actions {
		if act.Name == want {
			return cmp.Or(act.Label, act.Name), true
		}
	}
	for _, act := range actions {
		if act.Label == want {
			return act.Label, true
		}
	}
	return "", false
}

func findPanTarget(root *View) *View {
	var found *View
	var walk func(*View)
	walk = func(v *View) {
		if found != nil || v == nil {
			return
		}
		for _, c := range v.Children {
			if c.Events.Has(driver.EventPan) {
				found = c
				return
			}
			walk(c)
		}
	}
	walk(root)
	if found != nil {
		return found
	}
	if root.Events.Has(driver.EventPan) {
		return root
	}
	return nil
}

func directChildOf(ancestor, desc *View) *View {
	for p := desc; p != nil; p = p.Parent {
		if p.Parent == ancestor {
			return p
		}
	}
	return nil
}

func findSwipeButton(root *View, wantName, wantLabel string, requireRevealed bool) *View {
	var found *View
	var walk func(v *View, blocked bool)
	walk = func(v *View, blocked bool) {
		if found != nil || v == nil {
			return
		}
		if v != root {
			if v.Props.ElementsHidden || v.Props.PointerEvents == driver.PointerEventsNone || v.Props.Disabled {
				blocked = true
			}
			if v.Props.Role == driver.RoleButton && v.Events.Has(driver.EventPress) {
				matched := v.Props.TestID == wantName || v.Props.Label == wantLabel || v.Props.Label == wantName
				if matched && (!requireRevealed || !blocked) {
					found = v
					return
				}
			}
		}
		for _, c := range v.Children {
			walk(c, blocked)
		}
	}
	walk(root, false)
	return found
}

// PresentModal reports that the platform presents the modal around what
// selector matches at size, with insets covered, as an iOS sheet does.
func (a *App) PresentModal(selector string, size driver.Size, insets driver.Edges) {
	a.t.Helper()
	a.step("presentModal(%s)", selector)
	m := a.modal(selector)
	cp := insets
	m.modalInsets = &cp
	a.dispatch(driver.Event{Kind: driver.EventModalSize, ID: m.ID, Size: size, Insets: insets})
}

// modal returns the modal selector matches or holds what it matches.
func (a *App) modal(selector string) *View {
	a.t.Helper()
	v := a.Find(selector)
	for m := v; m != nil; m = m.Parent {
		if m.Kind == KindModal {
			return m
		}
	}
	a.t.Fatalf("nsgotest: %q is in no modal", selector)
	return nil
}

// Load reports that the image selector matches loaded at pixels. An
// image that takes its size from what it loads matches before, at no
// size.
func (a *App) Load(selector string, pixels driver.Size) {
	a.t.Helper()
	a.step("load(%s)", selector)
	sel, err := parseSelector(selector)
	if err != nil {
		a.t.Fatalf("nsgotest: %v", err)
	}
	found := a.resolveWith(sel, true)
	if len(found) != 1 {
		a.t.Fatalf("nsgotest: %d views match %q\n%s", len(found), selector, a.Dump())
	}
	v := found[0]
	for _, k := range []driver.EventKind{driver.EventLoadStart, driver.EventLoad, driver.EventLoadEnd} {
		if v.Events.Has(k) {
			a.dispatch(driver.Event{Kind: k, ID: v.ID, Size: pixels})
		}
	}
}

// Play reports that the video selector matches opened and loaded info,
// including its rate capability, as a platform does: it starts loading, then
// loads. The video need only be mounted, including inside a detached
// mobile.PictureInPicture tree.
func (a *App) Play(selector string, info core.VideoInfo) {
	a.t.Helper()
	a.step("play(%s)", selector)
	v := a.FindMounted(selector)
	for _, k := range []driver.EventKind{driver.EventLoadStart, driver.EventLoad} {
		if v.Events.Has(k) {
			a.dispatch(driver.Event{Kind: k, ID: v.ID, Duration: info.Duration, Size: info.Size, RateChangeable: info.RateChangeable})
		}
	}
}

// Progress reports that the video selector matches played to position:
// its progress, then its end when position reaches duration. The video need
// only be mounted, as Play's.
func (a *App) Progress(selector string, position, duration time.Duration) {
	a.t.Helper()
	a.step("progress(%s, %v)", selector, position)
	v := a.FindMounted(selector)
	if v.Events.Has(driver.EventProgress) {
		a.dispatch(driver.Event{Kind: driver.EventProgress, ID: v.ID, Time: position, Duration: duration})
	}
	if position >= duration && v.Events.Has(driver.EventEnd) {
		a.dispatch(driver.Event{Kind: driver.EventEnd, ID: v.ID})
	}
}

// PauseVideo reports that the platform paused the video selector matches for reason, as its controls or the system do (Video.OnPause). The video need only be mounted, as Play's.
func (a *App) PauseVideo(selector string, reason core.VideoPauseReason) {
	a.t.Helper()
	a.step("pauseVideo(%s)", selector)
	v := a.FindMounted(selector)
	if v.Events.Has(driver.EventVideoPause) {
		a.dispatch(driver.Event{Kind: driver.EventVideoPause, ID: v.ID, Index: int(reason)})
	}
}

// PlayVideo reports that the platform played the video selector matches, as its controls or the system do (Video.OnPlay). The video need only be mounted, as Play's.
func (a *App) PlayVideo(selector string) {
	a.t.Helper()
	a.step("playVideo(%s)", selector)
	v := a.FindMounted(selector)
	if v.Events.Has(driver.EventVideoPlay) {
		a.dispatch(driver.Event{Kind: driver.EventVideoPlay, ID: v.ID})
	}
}

// Navigate reports that the web view selector matches loaded the page nav describes, as a platform does: it starts loading, then loads. The web view need only be mounted, as a hidden one goes on loading.
func (a *App) Navigate(selector string, nav driver.WebNavigation) {
	a.t.Helper()
	a.step("navigate(%s, %q)", selector, nav.URL)
	v := a.FindMounted(selector)
	for _, loading := range []bool{true, false} {
		nav.Loading = loading
		kind := driver.EventLoad
		if loading {
			kind = driver.EventLoadStart
		}
		for _, k := range []driver.EventKind{kind, driver.EventNavigationStateChange} {
			if v.Events.Has(k) {
				n := nav
				a.dispatch(driver.Event{Kind: k, ID: v.ID, Navigation: &n})
			}
		}
	}
}

// PostMessage reports that the page the web view selector matches loaded posted data, from its top frame: at its Src, its HTML's BaseURL, or about:blank for HTML without one. The web view need only be mounted, as Navigate's.
func (a *App) PostMessage(selector, data string) {
	a.t.Helper()
	src := a.FindMounted(selector).Web.Source
	page := cmp.Or(src.BaseURL, "about:blank")
	if src.HTML == "" {
		page = src.Src
	}
	a.PostMessageFrom(selector, page, true, data)
}

// PostMessageFrom reports that a frame at url, the page's top one when mainFrame is set, posted data in the web view selector matches, as a page the view navigated to or a frame within it would, from url's origin.
func (a *App) PostMessageFrom(selector, url string, mainFrame bool, data string) {
	a.t.Helper()
	a.step("postMessage(%s)", selector)
	v := a.FindMounted(selector)
	if v.Events.Has(driver.EventMessage) {
		a.dispatch(driver.Event{Kind: driver.EventMessage, ID: v.ID, Text: data, Origin: driver.WebOrigin(url), URL: url, MainFrame: mainFrame})
	}
}

// DragScroll drags the scroll view selector matches to offset at once and
// lets go at velocity (points per second along its axis, positive as the
// offset grows), as a platform does: the drag's events, then the glide or
// the snap its ScrollBehavior decides, clamped to its content and insets.
func (a *App) DragScroll(selector string, offset driver.Point, velocity float32) {
	a.t.Helper()
	a.step("dragScroll(%s, %v)", selector, offset)
	v := a.Find(selector)
	if v.Scroll.Behavior.NoScroll {
		return
	}
	a.scrollEvent(v, driver.EventScrollDragStart)
	a.scrollView(v, offset)
	a.scrollEvent(v, driver.EventScrollDragEnd)
	b := &v.Scroll.Behavior
	main := func(p driver.Point) driver.Points {
		if v.Scroll.Horizontal {
			return p.X
		}
		return p.Y
	}
	viewport, content := v.Frame.Size.Height, v.Content.Height
	lo, hi := -b.ContentInset.Top, b.ContentInset.Bottom
	if v.Scroll.Horizontal {
		viewport, content = v.Frame.Size.Width, v.Content.Width
		lo, hi = -b.ContentInset.Left, b.ContentInset.Right
	}
	at, ms := main(offset), velocity/1000
	to := driver.Projected(at, ms, b.Deceleration())
	if snap, ok := b.SnapTarget(at, to, ms, viewport, content); ok {
		to = snap
	} else if ms == 0 {
		a.settle(v)
		return
	}
	to = min(max(to, lo), max(content-viewport, 0)+hi)
	if to == at {
		a.settle(v)
		return
	}
	a.scrollEvent(v, driver.EventMomentumStart)
	end := offset
	if v.Scroll.Horizontal {
		end.X = to
	} else {
		end.Y = to
	}
	a.scrollView(v, end)
	a.scrollEvent(v, driver.EventMomentumEnd)
	a.settle(v)
}

// settle follows scroll view v coming to rest, as platforms do: it
// reports EventScrollEnd and the snapping diff clamps that follow v
// settle.
func (a *App) settle(v *View) {
	a.scrollEvent(v, driver.EventScrollEnd)
	a.anim.Settle(v.ID)
	a.animate()
}

// PullToRefresh pulls the refreshable scroll view selector matches down
// past its top, as a user does to refresh it.
func (a *App) PullToRefresh(selector string) {
	a.t.Helper()
	a.step("pullToRefresh(%s)", selector)
	v := a.Find(selector)
	if !v.Scroll.Refreshable || v.Scroll.Refreshing || v.Scroll.Horizontal || v.Scroll.Behavior.NoScroll {
		return
	}
	a.scrollEvent(v, driver.EventScrollDragStart)
	a.dispatch(driver.Event{Kind: driver.EventRefresh, ID: v.ID, Point: v.Offset, Count: v.Applied})
	a.scrollEvent(v, driver.EventScrollDragEnd)
}

// PinchZoom zooms the zoomable scroll view selector matches to scale, as a
// user's pinch does, within its limits.
func (a *App) PinchZoom(selector string, scale float32) {
	a.t.Helper()
	a.step("pinchZoom(%s, %g)", selector, scale)
	v := a.Find(selector)
	c := &v.Scroll
	if !c.Zooms() || c.NoPinchZoom {
		return
	}
	v.ZoomScale = min(max(scale, c.MinZoomScale), c.MaxZoomScale)
	a.dispatch(driver.Event{Kind: driver.EventScroll, ID: v.ID, Point: v.Offset, Value: v.ZoomScale, Count: v.Applied})
}

func (a *App) scrollEvent(v *View, kind driver.EventKind) {
	if v.Events.Has(kind) {
		a.dispatch(driver.Event{Kind: kind, ID: v.ID, Point: v.Offset, Value: v.ZoomScale, Count: v.Applied})
	}
}

// DropFiles drops files on the view selector matches, as a desktop or the web does: the drag enters, then the files drop, on the match or the nearest view around it with OnFileDrop, within the modal it is in. It fails when that view is disabled or there is none.
func (a *App) DropFiles(selector string, uris ...string) {
	a.t.Helper()
	a.step("dropFiles(%s)", selector)
	v := a.pick(selector, "view hearing file drops", func(m *View) (*View, bool) {
		for p := m; p != nil; p = p.Parent {
			if p.Events.Has(driver.EventFileDrop) {
				return p, !p.disabled(nil)
			}
			if p.Kind == KindModal {
				break
			}
		}
		return nil, false
	})
	if v.Events.Has(driver.EventFileDragEnter) {
		a.dispatch(driver.Event{Kind: driver.EventFileDragEnter, ID: v.ID})
	}
	a.dispatch(driver.Event{Kind: driver.EventFileDrop, ID: v.ID, URIs: uris})
}

// DragFilesOut drags files out of the app from the view selector matches, as a desktop does when the user drags them to Finder, Explorer or another app: from the match or the nearest view around it with Desktop.DragFiles, within the modal it is in. It returns the paths the drag carries, then ends the drag with op, which OnDragFilesEnd receives; DragCancelled is a drag dropped where nothing took the files. It fails when that view offers no files or is disabled, or there is none.
func (a *App) DragFilesOut(selector string, op core.DragOperation) []string {
	a.t.Helper()
	a.step("dragFilesOut(%s)", selector)
	v := a.pick(selector, "view dragging files out", func(m *View) (*View, bool) {
		for p := m; p != nil; p = p.Parent {
			if p.Events.Has(driver.EventDragFilesEnd) {
				return p, !p.disabled(nil) && len(p.Props.DragFileList()) > 0
			}
			if p.Kind == KindModal {
				break
			}
		}
		return nil, false
	})
	files := slices.Clone(v.Props.DragFileList())
	a.dispatch(driver.Event{Kind: driver.EventDragFilesEnd, ID: v.ID, Index: int(op)})
	return files
}

// Emit reports that the component of the native view selector matches
// emitted name with data. The view need only be mounted: headless, a
// component that sizes itself, such as the system's tab bar, has no size.
func (a *App) Emit(selector, name string, data any) {
	a.t.Helper()
	a.step("emit(%s, %q)", selector, name)
	vs := a.QueryMounted(selector)
	if len(vs) != 1 {
		a.t.Fatalf("nsgotest: %d views match %q\n%s", len(vs), selector, a.Dump())
	}
	a.dispatch(driver.Event{Kind: driver.EventNative, ID: vs[0].ID, Text: name, Data: data})
}

// AnswerScript answers the oldest Ref.Evaluate the web view selector
// matches still waits for, as its page would: with result, JSON, or
// when errText is set the error the script threw.
func (a *App) AnswerScript(selector, result, errText string) {
	a.t.Helper()
	v := a.Find(selector)
	for i := v.answered; i < len(v.WebCommands); i++ {
		c := v.WebCommands[i]
		at := strings.Index(c.Value, "nsgo-evaluate:")
		if c.Command != WebInjectJavaScript || at < 0 {
			continue
		}
		end := strings.IndexByte(c.Value[at+len("nsgo-evaluate:"):], ':')
		if end < 0 {
			continue
		}
		marker := c.Value[at : at+len("nsgo-evaluate:")+end+1]
		v.answered = i + 1
		answer := map[string]string{"json": result}
		if errText != "" {
			answer = map[string]string{"error": errText}
		}
		data, _ := json.Marshal(answer)
		a.PostMessage(selector, marker+string(data))
		return
	}
	a.t.Fatalf("nsgotest: %q waits for no script's answer", selector)
}

// ReportPictureInPicture reports a system session state. It also finds
// detached custom content, whose tree never joins the app's inline UI.
func (a *App) ReportPictureInPicture(selector string, state core.PictureInPictureState) {
	a.t.Helper()
	a.step("reportPictureInPicture(%s, %v)", selector, state)
	vs := a.QueryMounted(selector)
	if len(vs) != 1 {
		a.t.Fatalf("nsgotest: %d mounted PiP views match %q", len(vs), selector)
	}
	v := vs[0]
	v.PiPState = state
	a.dispatch(driver.Event{Kind: driver.EventNative, ID: v.ID, Text: driver.PictureInPictureEventName, Data: &driver.PictureInPictureEvent{State: state}})
}

// PictureInPictureControl sends what the PiP window asks of a mobile.PictureInPicture: play, pause, skip, or, for a video too, restore. interval is skip's signed duration. A video's PiP window plays and pauses its player, which PauseVideo and PlayVideo report.
func (a *App) PictureInPictureControl(selector, action string, interval time.Duration) {
	a.t.Helper()
	a.step("pictureInPictureControl(%s, %q)", selector, action)
	vs := a.QueryMounted(selector)
	if len(vs) != 1 {
		a.t.Fatalf("nsgotest: %d mounted PiP views match %q", len(vs), selector)
	}
	a.dispatch(driver.Event{Kind: driver.EventNative, ID: vs[0].ID, Text: driver.PictureInPictureEventName, Data: &driver.PictureInPictureEvent{Action: action, Time: interval, Token: 1}})
}
