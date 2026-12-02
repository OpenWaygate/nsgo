package core

import (
	"math"
	"slices"
	"sync"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// The windows, panels and tray icons an app opens itself, its global
// shortcuts and its lifetime: the core's part of package desktop and of
// nsgo.SetMainView. One graph runs every window: each is a tree of its
// own, a surface the platform attaches, so the windows share signals.
// Where the platform opens no windows (RootOptions.Windows is nil:
// phones, the web, a host's view, a test) the app has one surface, the
// first tree, and SetMainView shows its view there.

// ShutdownMode says when a desktop app ends by itself: the core's part of
// desktop.SetShutdownMode, which apps use. Scope.Quit ends it in any
// mode.
type ShutdownMode uint8

const (
	// ShutdownOnLastWindowClose ends the app as its last window closes;
	// panels and tray icons do not count.
	ShutdownOnLastWindowClose ShutdownMode = iota
	// ShutdownOnMainWindowClose ends it as its main window closes.
	ShutdownOnMainWindowClose
	// ShutdownOnExplicit keeps the app running when its windows close, as a tray app does.
	ShutdownOnExplicit
)

// WindowOptions are a window's: the core's part of desktop.WindowOptions,
// which apps use.
type WindowOptions struct {
	// Title is the window's; empty is the app's name.
	Title string
	// Width and Height are the content's size in points; zero is the
	// main window's (nsgo.WindowSize).
	Width, Height Points
	// Frame, when it moves, opens the window there at its size instead of
	// centered, as an app restoring a window does: Width and Height give
	// way to it, and a window no screen would show opens centered.
	Frame WindowFrame
	// Key, when set, finds a window opened with the same key and still
	// open: OpenWindow shows and focuses it instead of opening another.
	Key string
	// Parent is an open window of the same app. Closing it closes this
	// window too. On desktops it stays above its parent and follows its
	// visibility. On macOS it also centers over it when Frame is unset
	// and follows its full screen.
	Parent *Window
	// Hidden opens the window without showing it.
	Hidden bool
	// Material is the material behind the content (WindowMaterial).
	Material WindowMaterial
	// Constraints limit the window's size, which Width and Height keep
	// to, and what the user may do to it.
	Constraints WindowConstraints
	// Workspaces are the workspaces the window shows on (desktop.SetWindowWorkspaces).
	Workspaces WindowWorkspaces
	// PointerEvents is where the window takes the pointer (SetWindowPointerEvents), from its first frame.
	PointerEvents WindowPointerEvents
	// Transparent leaves the window without a background or frame: what is behind it shows wherever the app draws nothing, as for a desktop pet or a widget, and WindowDrag views move it. desktop.SetWindowTransparent changes it later, which on Windows needs a window opened transparent; desktop.CanMakeWindowsTransparent says in the window's scope whether what is behind it shows; where it does not, the window stays opaque. desktop.Transparent says whether the window is transparent now.
	Transparent bool
	// NoShadow drops the system's shadow around the window; on Windows only a transparent window has none.
	NoShadow bool
	// SkipTaskbar keeps the window off the Windows taskbar and Alt+Tab, off the task list on X11, and out of macOS's Window menu and Cmd+`; the Dock is the app's (desktop.SetDockVisible), and Wayland has no such hint (desktop.CanSkipTaskbar).
	SkipTaskbar bool
	// ExcludeFromCapture keeps the window out of screenshots, screen recordings and screen sharing from its first frame, as a recorder's controls or a password prompt needs, where desktop.CanExcludeWindowsFromCapture says the platform can: macOS and Windows 10 version 2004 and later. desktop.SetWindowExcludedFromCapture changes it later.
	ExcludeFromCapture bool
	// Maximized opens the window maximized, zoomed on macOS, rather than showing it at Width and Height first: desktop.Maximized reads true in it from its first frame, and restoring it gives back Width and Height, or Frame. Constraints with NoMaximize, or NoResize, leave it at its size. desktop.SetMaximized changes it later.
	Maximized bool
	// TitleBar and TitleBarHeight open the window with its title bar so, as desktop.SetTitleBar sets it later: with TitleBarHidden the content fills the window up to its top edge from its first frame, and the system's title bar never shows first. TitleBarHeight is the app's bar's height, 0 to 200 points, in which the platform centers its window controls; 0 is the platform's. desktop.TitleBar reads TitleBarHeight on top as the content mounts, and the area the platform's controls keep from the first frame the window shows.
	TitleBar       TitleBarStyle
	TitleBarHeight Points
}

// PanelDock is the core's part of desktop.PanelDock, which apps use to keep a panel centered along a display's usable edge. Its zero value is undocked.
type PanelDock struct {
	// Edge is PlaceTop, PlaceBottom, PlaceLeft or PlaceRight; PlaceDefault disables docking.
	Edge Placement
	// Display is an Env.Displays ID, empty for the primary display. A missing explicit display is reported to Window.OnPlacementError.
	Display string
	// Margin is the distance from the usable edge in points; negative or nonfinite values become zero.
	Margin Points
}

// PanelOptions are a panel's: the core's part of desktop.PanelOptions,
// which apps use.
type PanelOptions struct {
	// Width and Height are the content's size in points, 360 by 420 when either is zero; with FitContent, its largest.
	Width, Height Points
	// FitContent sizes the panel to its content, as an overlay sizes, up to Width and Height: before it first shows, and again as the content grows or shrinks, keeping the edge it is placed by, the side of what ShowAt placed it beside, the top under a tray icon or elsewhere.
	FitContent bool
	// Transparent has the panel draw nothing of its own: no background, no system frame and no shadow, so only what the content draws shows, its own corners and BoxShadow inside the panel's bounds. On macOS, a view's backdrop blur with an IOS.BackdropMaterial frosts the desktop behind the panel within the view's corners. Env.WindowTransparent, read in the panel, reports whether the platform could; where it could not, as Linux without a compositor, the panel keeps its background.
	Transparent bool
	// HideOnBlur hides the panel as it loses the focus, as a tray icon's
	// panel or a launcher does.
	HideOnBlur bool
	// NoActivate keeps the panel from ever taking the keyboard or activating the app, shown, focused or clicked, so the app the user types in keeps its focus and caret, as an input method's candidate window or an on-screen keyboard needs. Focus and Toggle then only bring it to the front, and HideOnBlur never hides it, as it never has the focus to lose. Linux supports this on X11 and on a Wayland panel with Dock and layer-shell; an ordinary Wayland toplevel may take focus as it shows.
	NoActivate bool
	// Dock keeps the panel at a screen edge through Show, Focus, Toggle and content resizing. A docked panel cannot use ShowAt or MoveTo. Wayland needs gtk4-layer-shell and a supporting compositor; an unavailable dock is reported to Window.OnPlacementError and stays hidden.
	Dock PanelDock
	// Material is the material behind the content (WindowMaterial).
	Material WindowMaterial
	// PointerEvents is where the panel takes the pointer (SetWindowPointerEvents), from its first frame.
	PointerEvents WindowPointerEvents
	// ExcludeFromCapture keeps the panel out of screenshots, screen recordings and screen sharing from its first frame, as WindowOptions.ExcludeFromCapture does a window.
	ExcludeFromCapture bool
}

// Window is a window or a panel the app opened: the core's part of
// desktop.Window, which apps use. Its methods do nothing on a nil
// Window, which OpenWindow returns where the platform opens no windows,
// or once it closed.
type Window struct {
	t          *Tree
	scope      *Scope
	kind       driver.SurfaceKind
	edgeDocked bool
	key        string
	visible    *Signal[bool]
	parent     *Window
	children   []*Window
	// anchorBounds and placement are where ShowAt or MoveTo last asked a panel to go, placement WindowPlaceDefault for none: every later show, focus and toggle keeps them.
	anchorBounds    Bounds
	placement       driver.WindowPlacement
	closed          bool
	closing         []*closingHandler
	placementErrors []*placementErrorHandler
	// onEnd hears that the platform ended an overlay (OverlayOptions.OnEnd), under endOwner.
	onEnd    func(OverlayEnd)
	endOwner *Scope
}

type closingHandler struct {
	owner *Scope
	fn    func(*WindowClosing)
}

type placementErrorHandler struct {
	owner *Scope
	fn    func(error)
}

// WindowClosing is a close the user asked for, as with the window's
// close button: the core's part of desktop.WindowClosing, which apps use.
type WindowClosing struct{ canceled bool }

// Cancel keeps the window open, as an app that hides it instead does.
func (c *WindowClosing) Cancel() { c.canceled = true }

// Canceled reports whether a handler canceled the close: what a test of a handler reads.
func (c *WindowClosing) Canceled() bool { return c != nil && c.canceled }

// OpenWindow is the core's part of desktop.OpenWindow, which apps use: it opens a window showing content, which belongs to cx and closes when cx goes. The scope a batch owns while it builds content is not cx: a window belongs to the scope the app opened it on, so rebuilding a panel or a page does not close a window opened from that code, and an app closing its window scope still closes its windows. It returns nil where the platform opens no windows or once cx is disposed.
func (cx *Scope) OpenWindow(opts WindowOptions, content func(cx *Scope) Node) *Window {
	return cx.openWindow(opts, content, false)
}

// openWindow is OpenWindow, opening the main window when main is set.
func (cx *Scope) openWindow(opts WindowOptions, content func(cx *Scope) Node, main bool) *Window {
	rt := cx.rt
	if rt.windows == nil || cx.Disposed() {
		return nil
	}
	if opts.Key != "" {
		if w := rt.keyed[opts.Key]; w != nil && !w.closed {
			w.Focus()
			return w
		}
	}
	if opts.Width <= 0 || opts.Height <= 0 {
		opts.Width, opts.Height = rt.windows.Width, rt.windows.Height
	}
	if opts.Frame.Move && opts.Frame.Width > 0 && opts.Frame.Height > 0 {
		opts.Width, opts.Height = opts.Frame.Width, opts.Frame.Height
	} else {
		opts.Frame = WindowFrame{}
	}
	limits := opts.Constraints.Normalized()
	size := limits.Clamp(Size{Width: opts.Width, Height: opts.Height})
	parent := opts.Parent
	if parent != nil && (parent.closed || parent.kind != driver.SurfaceWindow || parent.t == nil || parent.t.rt != rt) {
		parent = nil
	}
	w := rt.openSurface(cx, parent, driver.SurfaceConfig{Kind: driver.SurfaceWindow, Title: opts.Title,
		Width: size.Width, Height: size.Height, Frame: opts.Frame, Hidden: opts.Hidden, Material: opts.Material, Constraints: limits,
		Workspaces: opts.Workspaces, PointerEvents: cx.windowPointer(opts.PointerEvents),
		Transparent: opts.Transparent, NoShadow: opts.NoShadow, SkipTaskbar: opts.SkipTaskbar, ExcludeFromCapture: opts.ExcludeFromCapture, Maximized: opts.Maximized && !limits.NoMaximize,
		TitleBar: opts.TitleBar, TitleBarHeight: titleBarHeight(opts.TitleBarHeight), Main: main}, content)
	if opts.Key != "" {
		w.key = opts.Key
		if rt.keyed == nil {
			rt.keyed = map[string]*Window{}
		}
		rt.keyed[opts.Key] = w
	}
	return w
}

// OpenPanel is the core's part of desktop.OpenPanel, which apps use: it
// opens a hidden panel showing content, for Show, Toggle or a tray icon
// to show. It belongs to cx, as OpenWindow does. It returns nil where the platform opens no windows or once cx is disposed.
func (cx *Scope) OpenPanel(opts PanelOptions, content func(cx *Scope) Node) *Window {
	rt := cx.rt
	if rt.windows == nil || cx.Disposed() {
		return nil
	}
	if opts.Width <= 0 || opts.Height <= 0 {
		opts.Width, opts.Height = 360, 420
	}
	cfg := driver.SurfaceConfig{Kind: driver.SurfacePanel, Width: opts.Width, Height: opts.Height, Hidden: true,
		HideOnBlur: opts.HideOnBlur, NoActivate: opts.NoActivate, Material: opts.Material,
		PointerEvents: cx.windowPointer(opts.PointerEvents), Transparent: opts.Transparent, ExcludeFromCapture: opts.ExcludeFromCapture}
	if opts.Dock.Edge >= PlaceBottom && opts.Dock.Edge <= PlaceRight {
		margin := opts.Dock.Margin
		if math.IsNaN(float64(margin)) || math.IsInf(float64(margin), 0) {
			margin = 0
		}
		cfg.Dock = driver.PanelDock{Edge: windowPlacement(opts.Dock.Edge), Display: opts.Dock.Display, Margin: max(margin, 0)}
	}
	w := rt.openSurface(cx, nil, cfg, content)
	if opts.FitContent {
		// Its first commit, which lays it out, sizes it before anything shows it.
		w.t.fitContent(Size{Width: opts.Width, Height: opts.Height})
	}
	return w
}

// openSurface opens a surface of cfg's kind showing content under owner:
// a tree of its own, which the platform attaches as ItemOpenSurface asks.
func (rt *runtime) openSurface(owner *Scope, parent *Window, cfg driver.SurfaceConfig, content func(cx *Scope) Node) *Window {
	app := rt.tree
	s := &Scope{}
	owner.adopt(s)
	rt.surfaceID++
	t := newTree(s, app.text, rt.surfaceID)
	cfg.ID = t.id
	w := &Window{t: t, scope: s, kind: cfg.Kind, edgeDocked: cfg.Dock.Edge != driver.WindowPlaceDefault, visible: NewSignal(s, !cfg.Hidden), parent: parent}
	if parent != nil {
		cfg.Parent = parent.t.id
		parent.children = append(parent.children, w)
	}
	t.window = w
	rt.surfaces = append(rt.surfaces, t)
	// It starts in the app's environment until its platform reports its own, maximized as it opens (WindowOptions.Maximized), so its content never mounts reading otherwise.
	env := app.reported
	env.TitleBar, env.Maximized, env.FullScreen, env.WindowFrame, env.WindowMaterial = Edges{}, cfg.Maximized, false, WindowFrame{}, cfg.Material
	// A window opened with a hidden title bar starts with the bar's height on top, so its content never mounts under the controls; the platform's report adds the widths its controls keep and its own height for 0. A transparent window has no title bar to keep clear of, as the platforms report.
	if cfg.Kind == driver.SurfaceWindow && cfg.TitleBar == driver.TitleBarHidden && !cfg.Transparent {
		env.TitleBar = Edges{Top: cfg.TitleBarHeight}
	}
	// It has no native window until its platform reports the one it created.
	env.NativeWindow = NativeHandle{}
	// A window or a panel opened transparent starts so (WindowOptions.Transparent, PanelOptions.Transparent).
	env.WindowTransparent = cfg.Transparent
	t.SetEnvironment(env)
	t.Resize(Size{Width: cfg.Width, Height: cfg.Height}, Geometry{})
	app.commands = append(app.commands, driver.MountItem{Kind: driver.ItemOpenSurface, Surface: &cfg})
	app.changed = true
	s.annotateSurfaceCleanup(s.addCleanup(w.gone), cfg.Kind)
	if content != nil {
		t.Mount(content)
	}
	return w
}

// openScene opens the scene the platform numbers scene, which it connected beyond the app's first, as iPadOS connects one for each window the user opens (EventOpenScene): a tree of its own under the app's scope, so the scenes share the app's signals, showing the main view as the first scene does, the one SetMainView set or else the root view the app runs. It lives until the platform ends it (EventWindowEnded) as the system discards the scene. A platform that opens windows of the app's, where the app opens what it shows, opens none.
func (rt *runtime) openScene(scene uint32) {
	if rt.windows != nil {
		return
	}
	content := rt.rootView
	if rt.mainView != nil {
		content = rt.showMainView
	}
	rt.openSurface(rt.root, nil, driver.SurfaceConfig{Kind: driver.SurfaceScene, Scene: scene}, content)
}

// gone ends the window as its scope goes: the engine sends its platform
// WindowDestroy, and the app may end with it.
func (w *Window) gone() {
	if w.closed {
		return
	}
	w.closed = true
	if w.parent != nil {
		p := w.parent
		p.children = slices.DeleteFunc(p.children, func(child *Window) bool { return child == w })
		w.parent = nil
	}
	children := w.children
	w.children = nil
	for _, child := range children {
		child.Close()
	}
	t := w.t
	t.closed = true
	t.menuClosed()
	rt := t.rt
	if w.key != "" && rt.keyed[w.key] == w {
		delete(rt.keyed, w.key)
	}
	if w.kind != driver.SurfaceWindow || rt.root.Disposed() {
		return
	}
	main := rt.main == w
	if main {
		rt.main = nil
	}
	if w.endsApp(main) {
		rt.quit(false)
	}
}

// endsApp reports whether closing this window ends the app under its shutdown mode.
func (w *Window) endsApp(main bool) bool {
	if w.kind != driver.SurfaceWindow {
		return false
	}
	rt := w.t.rt
	switch rt.shutdown {
	case ShutdownOnLastWindowClose:
		for _, o := range rt.surfaces {
			if o.window != w && o.window.kind == driver.SurfaceWindow && !o.closed {
				return false
			}
		}
		return true
	case ShutdownOnMainWindowClose:
		return main
	}
	return false
}

// command sends c to the window's platform.
func (w *Window) command(c driver.WindowCommand) {
	t := w.t
	t.commands = append(t.commands, driver.MountItem{Kind: driver.ItemWindow, Window: &c})
	t.changed = true
}

// Show shows the window: a window without taking the focus from another app; a panel where ShowAt or MoveTo last placed it, else at its platform's default spot, taking the keyboard, without activating the app where the platform can, unless PanelOptions.NoActivate keeps it from the keyboard.
func (w *Window) Show() {
	if w == nil || w.closed {
		return
	}
	w.visible.Set(true)
	w.command(driver.WindowCommand{Action: driver.WindowShow, AnchorBounds: w.anchorBounds, Placement: w.placement})
}

// showAt shows a panel under tray icon id, forgetting where ShowAt placed it.
func (w *Window) showAt(tray uint32) {
	if w == nil || w.closed {
		return
	}
	if w.edgeDocked {
		w.Show()
		return
	}
	w.visible.Set(true)
	w.anchorBounds, w.placement = Bounds{}, driver.WindowPlaceDefault
	w.command(driver.WindowCommand{Action: driver.WindowShow, Anchor: tray})
}

// ShowAt shows a panel beside anchor, a rectangle in the desktop's screen coordinates (those of Env.Displays and SetWindowFrame) such as a text caret's, on placement's side of it, below for PlaceDefault: it flips to the opposite side when only that one fits on the display that holds anchor's center, and is clamped into that display's visible frame when neither does. A zero-sized anchor is a point, such as the pointer's. Show, Focus and Toggle keep the placement until a tray icon shows the panel under itself. It returns an unavailable error for a window that is not a panel; a platform that cannot place it, Linux on Wayland, reports so to OnPlacementError and leaves it hidden.
func (w *Window) ShowAt(anchor Bounds, placement Placement) error {
	if w == nil || w.closed {
		return nil
	}
	if w.kind != driver.SurfacePanel {
		return Unavailable("only a panel can be placed beside a screen rectangle")
	}
	if w.edgeDocked {
		return Unavailable("an edge-docked panel cannot be placed beside a screen rectangle")
	}
	w.anchorBounds, w.placement = anchor, windowPlacement(placement)
	w.visible.Set(true)
	w.command(driver.WindowCommand{Action: driver.WindowShow, AnchorBounds: w.anchorBounds, Placement: w.placement})
	return nil
}

// MoveTo places a panel beside anchor as ShowAt does, without showing, hiding or focusing it: a panel that shows moves there at once, as one following a caret does, and a hidden one goes there when it next shows. It returns an unavailable error for a window that is not a panel.
func (w *Window) MoveTo(anchor Bounds, placement Placement) error {
	if w == nil || w.closed {
		return nil
	}
	if w.kind != driver.SurfacePanel {
		return Unavailable("only a panel can be placed beside a screen rectangle")
	}
	if w.edgeDocked {
		return Unavailable("an edge-docked panel cannot be placed beside a screen rectangle")
	}
	w.anchorBounds, w.placement = anchor, windowPlacement(placement)
	w.command(driver.WindowCommand{Action: driver.WindowSetAnchor, AnchorBounds: w.anchorBounds, Placement: w.placement})
	return nil
}

// windowPlacement is placement for the platform, which takes WindowPlaceDefault for a panel ShowAt never placed: a default placement is below.
func windowPlacement(placement Placement) driver.WindowPlacement {
	switch placement {
	case PlaceTop:
		return driver.WindowPlaceTop
	case PlaceLeft:
		return driver.WindowPlaceLeft
	case PlaceRight:
		return driver.WindowPlaceRight
	default:
		return driver.WindowPlaceBottom
	}
}

// OnPlacementError runs fn, under cx, when the platform cannot place the panel where ShowAt, MoveTo or PanelOptions.Dock asked: the panel stays hidden and the app may show something else instead.
func (w *Window) OnPlacementError(cx *Scope, fn func(error)) {
	if w == nil || w.closed || cx == nil || fn == nil {
		return
	}
	h := &placementErrorHandler{owner: cx.current(), fn: fn}
	w.placementErrors = append(w.placementErrors, h)
	h.owner.addCleanup(func() {
		w.placementErrors = slices.DeleteFunc(w.placementErrors, func(o *placementErrorHandler) bool { return o == h })
	})
}

// Hide hides the window, keeping it and what it shows.
func (w *Window) Hide() {
	if w == nil || w.closed {
		return
	}
	w.visible.Set(false)
	w.command(driver.WindowCommand{Action: driver.WindowHide})
}

// Toggle hides the window if it shows, else shows and focuses it.
func (w *Window) Toggle() {
	if w == nil || w.closed {
		return
	}
	if w.visible.GetUntracked() {
		w.Hide()
	} else {
		w.Focus()
	}
}

// Focus shows the window in front of the others and activates the app; a panel with PanelOptions.NoActivate comes to the front without the keyboard or activating it.
func (w *Window) Focus() {
	if w == nil || w.closed {
		return
	}
	w.visible.Set(true)
	w.command(driver.WindowCommand{Action: driver.WindowOrderFront})
}

// Close closes the window for good, as its owner going does, without
// asking OnClosing.
func (w *Window) Close() {
	if w == nil || w.closed {
		return
	}
	w.scope.Dispose()
}

// Visible reports whether the window shows, tracked: what the app's own Show, Hide and Focus calls, and a panel that hides as it loses the focus, made it. A window the user minimizes, or an app the user hides, stays visible here; desktop.Minimized and Env.Lifecycle in the window's content say so.
func (w *Window) Visible() bool { return w != nil && !w.closed && w.visible.Get() }

// Closed reports whether the window is closed.
func (w *Window) Closed() bool { return w == nil || w.closed }

// NativeHandle returns the window's identity on its platform, tracked, for system APIs NSGo does not wrap, such as capture filters and portal dialogs' parent: the NSWindow's windowNumber (a CGWindowID) and the NSWindow on macOS, the top-level HWND on Windows, the XID on X11. Its platform reports it once it created the window, on Linux as the window first shows, and it holds while the window is open. It returns false on a nil or closed window, before the platform reported it, and where the platform has none: Wayland, phones, the web and nsgotest's headless model. Env.NativeWindow is the same for the window a scope is in, the main window the platform opens for a root view included.
func (w *Window) NativeHandle() (NativeHandle, bool) {
	if w == nil || w.closed {
		return NativeHandle{}, false
	}
	return w.t.root.Env().NativeWindow()
}

// OnClosing runs fn when the user asks to close the window, newest first,
// while the current owner of cx lives; fn may cancel the close.
func (w *Window) OnClosing(cx *Scope, fn func(*WindowClosing)) {
	if w == nil || w.closed {
		return
	}
	h := &closingHandler{owner: cx.current(), fn: fn}
	w.closing = append(w.closing, h)
	h.owner.addCleanup(func() { w.closing = slices.DeleteFunc(w.closing, func(o *closingHandler) bool { return o == h }) })
}

// requestClose asks the OnClosing handlers, then asks OnQuitRequest if
// this user close would end a desktop app. A refusal keeps the window open.
func (w *Window) requestClose() {
	c := &WindowClosing{}
	for _, h := range slices.Backward(w.closing) {
		w.t.within(h.owner, func() { h.fn(c) })
	}
	if c.canceled || w.closed {
		return
	}
	t := w.t
	rt := t.rt
	switch t.reported.OS {
	case OSMacOS, OSWindows, OSLinux:
		if w.endsApp(rt.main == w) {
			rt.requestQuit(false, func(approved bool) {
				if approved {
					t.within(t.root, w.Close)
				}
			})
			return
		}
	}
	t.within(t.root, w.Close)
}

// CurrentWindow is the core's part of desktop.CurrentWindow, which apps
// use: the window cx is in, nil in the app's own scope or where the
// platform opens no windows.
func (cx *Scope) CurrentWindow() *Window {
	if t := cx.surf; t != nil && t.window != nil && !t.window.closed {
		return t.window
	}
	return nil
}

// SetShutdownMode is the core's part of desktop.SetShutdownMode, which
// apps use.
func (cx *Scope) SetShutdownMode(m ShutdownMode) { cx.rt.shutdown = m }

// SetMainWindow is the core's part of desktop.SetMainWindow, which apps
// use: the window ShutdownOnMainWindowClose follows and the Dock shows
// again.
func (cx *Scope) SetMainWindow(w *Window) { cx.rt.main = w }

// MainWindow is the core's part of desktop.MainWindow, which apps use.
func (cx *Scope) MainWindow() *Window {
	if w := cx.rt.main; w != nil && !w.closed {
		return w
	}
	return nil
}

// SetMainView is the core's part of nsgo.SetMainView, which apps use: it
// shows view in the main window, which it opens where the platform opens
// windows, or in the app's one surface elsewhere. A later call replaces
// the view.
func (cx *Scope) SetMainView(view func(cx *Scope) Node) {
	rt := cx.rt
	rt.mainViewSignal().Set(view)
	if rt.windows == nil || rt.platformMain || view == nil || rt.ownMain != nil && !rt.ownMain.closed {
		return
	}
	rt.ownMain = rt.root.openWindow(*rt.windows, rt.showMainView, true)
	rt.main = rt.ownMain
}

func (rt *runtime) mainViewSignal() *Signal[func(cx *Scope) Node] {
	if rt.mainView == nil {
		rt.mainView = NewSignalFunc[func(cx *Scope) Node](rt.root, nil, func(a, b func(cx *Scope) Node) bool { return false })
	}
	return rt.mainView
}

// showMainView shows the view SetMainView set.
func (rt *runtime) showMainView(*Scope) Node {
	return Dynamic(func(cx *Scope) Node {
		if v := rt.mainViewSignal().Get(); v != nil {
			return Func(v)
		}
		return nil
	})
}

// AppRoot is the root view nsgo.Run mounts for app, which opens its views
// itself: app runs once, and the root shows what SetMainView sets, unless
// the platform opens windows, where it stays empty.
func AppRoot(app func(cx *Scope)) func(cx *Scope) Node {
	return func(cx *Scope) Node {
		app(cx)
		if cx.rt.windows != nil {
			return nil
		}
		return cx.rt.showMainView(cx)
	}
}

// quit asks the platform to end the app, saying whether it restarts.
func (rt *runtime) quit(restart bool) {
	if t := rt.tree; t != nil {
		t.commands = append(t.commands, driver.MountItem{Kind: driver.ItemQuit, On: restart})
		t.changed = true
	}
}

// app sends item to the app's own surface, the first.
func (rt *runtime) app(item driver.MountItem) {
	if t := rt.tree; t != nil {
		t.commands = append(t.commands, item)
		t.changed = true
	}
}

type reopenHandler struct {
	owner *Scope
	fn    func()
}

// OnReopen is the core's part of desktop.OnReopen, which apps use: fn
// runs, while the current owner lives, when the user opens the app again
// while it runs, from the Dock or by launching it a second time. With no
// handler the main window shows and takes the focus.
func (cx *Scope) OnReopen(fn func()) {
	rt := cx.rt
	h := &reopenHandler{owner: cx.current(), fn: fn}
	rt.reopens = append(rt.reopens, h)
	h.owner.addCleanup(func() { rt.reopens = slices.DeleteFunc(rt.reopens, func(o *reopenHandler) bool { return o == h }) })
}

func (rt *runtime) reopen() {
	if len(rt.reopens) == 0 {
		if rt.windows == nil {
			// Where the platform opens no windows of the app's (Windows and Linux hand a second launch here), the app's one surface is its main window: bring its window to the front, restored if minimized.
			rt.root.OrderFront()
			return
		}
		rt.main.Focus()
		return
	}
	for _, h := range slices.Clone(rt.reopens) {
		rt.tree.within(h.owner, h.fn)
	}
}

// TrayOptions are a tray icon's: the core's part of desktop.TrayOptions,
// which apps use.
type TrayOptions struct {
	// Icon is the icon as PNG; Template draws it in the menu bar's
	// colors on macOS, as its own icons are.
	Icon     []byte
	Template bool
	// View draws the icon instead, Width points wide (22 by default) and as tall as the menu bar, so it can change and move: on macOS. Windows rasterizes the view at the notification area's icon size, and Linux at the StatusNotifierItem icon sizes its hosts pick from.
	View  func(cx *Scope) Node
	Width Points
	// Title is text beside the icon, on macOS; Tooltip shows on hover.
	Title, Tooltip string
	// Panel shows under the icon on a primary click, and hides on the
	// next.
	Panel *Window
	// OnClick runs on a primary click without a Panel.
	OnClick func()
	// Menu returns the menu a secondary click shows, and a primary click
	// without a Panel or OnClick.
	Menu func() []MenuItem
}

// Tray is a tray icon: the core's part of desktop.Tray, which apps use.
// Its methods do nothing on a nil Tray, which NewTray returns where the
// platform has no tray support.
type Tray struct {
	rt      *runtime
	owner   *Scope
	opts    TrayOptions
	cfg     driver.TrayConfig
	view    *Window
	bounds  Bounds // the rectangle reported by the latest native click
	visible *Signal[bool]
	removed bool
}

// NewTray is the core's part of desktop.NewTray, which apps use: it adds a tray icon, the macOS menu bar's or the Windows notification area's, which cx keeps. It returns nil once cx is disposed.
func (cx *Scope) NewTray(opts TrayOptions) *Tray {
	rt := cx.rt
	if (rt.windows == nil && !rt.tray) || cx.Disposed() {
		return nil
	}
	owner := cx
	rt.trayID++
	tr := &Tray{rt: rt, owner: owner, opts: opts, visible: NewSignal(owner, true), cfg: driver.TrayConfig{ID: rt.trayID, Icon: opts.Icon,
		Template: opts.Template, Title: opts.Title, Tooltip: opts.Tooltip}}
	if opts.View != nil {
		// The view's surface is the next opened.
		tr.cfg.View = rt.surfaceID + 1
	}
	if rt.trays == nil {
		rt.trays = map[uint32]*Tray{}
	}
	rt.trays[tr.cfg.ID] = tr
	tr.send()
	if opts.View != nil {
		width := opts.Width
		if width <= 0 {
			width = 22
		}
		tr.view = rt.openSurface(owner, nil, driver.SurfaceConfig{Kind: driver.SurfaceTrayIcon, Width: width, Height: 22,
			Tray: tr.cfg.ID}, opts.View)
	}
	owner.annotateCleanup(owner.addCleanup(tr.Remove), "tray")
	return tr
}

func (tr *Tray) send() {
	cfg := tr.cfg
	tr.rt.app(driver.MountItem{Kind: driver.ItemTray, Tray: &cfg})
}

// SetIcon shows png as the icon, in the menu bar's colors when template.
func (tr *Tray) SetIcon(png []byte, template bool) {
	if tr == nil || tr.removed {
		return
	}
	tr.cfg.Icon, tr.cfg.Template = png, template
	tr.send()
}

// SetTitle sets the text beside the icon, on macOS.
func (tr *Tray) SetTitle(title string) {
	if tr == nil || tr.removed {
		return
	}
	tr.cfg.Title = title
	tr.send()
}

// SetTooltip sets what shows as the pointer rests on the icon.
func (tr *Tray) SetTooltip(tooltip string) {
	if tr == nil || tr.removed {
		return
	}
	tr.cfg.Tooltip = tooltip
	tr.send()
}

// ClickBounds is the core's part of desktop.Tray.ClickBounds, which apps use:
// the icon's screen rectangle reported by its latest native click, in the
// coordinates of Env.Displays and Window.ShowAt. Read it in OnClick or Menu
// to place a popup. It is unavailable before a click, after Remove, and where
// the system reports no icon rectangle, such as Linux's StatusNotifierItem.
func (tr *Tray) ClickBounds() (Bounds, bool) {
	if tr == nil || tr.removed || !(tr.bounds.Size.Width > 0 && tr.bounds.Size.Height > 0) {
		return Bounds{}, false
	}
	return tr.bounds, true
}

// Visible is the core's part of desktop.Tray.Visible, which apps use: whether the user can see the icon, tracked, so a view or an effect that reads it follows it. On macOS it is false while the menu bar has no room for the icon, such as when it is behind a MacBook's notch or pushed off by other icons, and while the menu bar itself is out of sight, as under another app's full screen or while a menu bar set to hide automatically is hidden. On Linux it is false while no StatusNotifierWatcher took the icon, as on GNOME without its AppIndicator extension, and on Windows while the shell has no notification area to add it to, before Explorer starts; otherwise it is true there, as those platforms say nothing of an icon a host or the overflow hides. It is false on a nil Tray and after Remove.
func (tr *Tray) Visible() bool {
	return tr != nil && !tr.removed && tr.visible.Get()
}

// Remove takes the icon away, as its owner going does.
func (tr *Tray) Remove() {
	if tr == nil || tr.removed {
		return
	}
	tr.removed = true
	tr.visible.Set(false)
	delete(tr.rt.trays, tr.cfg.ID)
	if !tr.rt.root.Disposed() {
		tr.cfg.Removed = true
		tr.send()
	}
	tr.view.Close()
}

// clicked handles a click on the icon: button 0 is the primary.
func (tr *Tray) clicked(ev driver.Event) {
	tr.bounds, _ = ev.Data.(Bounds)
	button := ev.Index
	o := tr.opts
	switch {
	case button == 0 && o.Panel != nil && !o.Panel.closed:
		if o.Panel.visible.GetUntracked() {
			o.Panel.Hide()
		} else {
			o.Panel.showAt(tr.cfg.ID)
		}
	case button == 0 && o.OnClick != nil:
		tr.rt.tree.within(tr.owner, o.OnClick)
	case o.Menu != nil:
		tr.showMenu()
	}
}

// showMenu shows the icon's menu, which reports as context menus do.
func (tr *Tray) showMenu() {
	t := tr.rt.tree
	var items []MenuItem
	t.within(tr.owner, func() { items = tr.opts.Menu() })
	t.popupClosed(t.popup.id, false)
	t.alertID++
	t.popup = popupMenu{id: t.alertID, actions: map[uint32]menuAction{}, owner: tr.owner}
	entries := t.menuEntries(items, tr.owner, t.popup.actions)
	t.commands = append(t.commands, driver.MountItem{Kind: driver.ItemTrayMenu, Menu: entries, Count: t.popup.id,
		Tray: &driver.TrayConfig{ID: tr.cfg.ID}})
	t.changed = true
}

type hotKey struct {
	driver.KeyBinding
	owner *Scope
	fn    func()
	state *Signal[HotKeyState]
}

// HotKeyState is the core's part of desktop.HotKeyState: the answer to a global shortcut registration.
type HotKeyState = driver.HotKeyState

const (
	// HotKeyPending is the core's part of desktop.HotKeyPending.
	HotKeyPending = driver.HotKeyPending
	// HotKeyRegistered is the core's part of desktop.HotKeyRegistered.
	HotKeyRegistered = driver.HotKeyRegistered
	// HotKeyTaken is the core's part of desktop.HotKeyTaken.
	HotKeyTaken = driver.HotKeyTaken
	// HotKeyUnsupported is the core's part of desktop.HotKeyUnsupported.
	HotKeyUnsupported = driver.HotKeyUnsupported
)

// HotKey is the core's part of desktop.HotKey: a global shortcut's registration, whose State follows the platform's answers.
type HotKey struct {
	state *Signal[HotKeyState]
}

// State returns the registration state and subscribes the running computation to it. It is Pending until the platform answers, and again each time the app's set of shortcuts changes and the platform registers them anew; where the platform has no global shortcuts it is Unsupported from the start.
func (h *HotKey) State() HotKeyState {
	if h == nil || h.state == nil {
		return HotKeyUnsupported
	}
	return h.state.Get()
}

// RegisterHotKey is the core's part of desktop.RegisterHotKey, which apps use: fn runs when key, in OnKey's form, is pressed whichever app has the focus, while the current owner lives. The handle it returns says whether the platform registered it.
func (cx *Scope) RegisterHotKey(key string, fn func()) *HotKey {
	rt := cx.rt
	if rt.windows == nil && !rt.takesHotKeys {
		return &HotKey{state: NewSignal(cx, HotKeyUnsupported)}
	}
	rt.hotKeyID++
	h := &hotKey{Key: driver.NormalizeKey(key), ID: rt.hotKeyID, owner: cx.current(), fn: fn,
		state: NewSignal(cx, HotKeyPending)}
	rt.hotKeys = append(rt.hotKeys, h)
	rt.sendHotKeys()
	h.owner.addCleanup(func() {
		rt.hotKeys = slices.DeleteFunc(rt.hotKeys, func(o *hotKey) bool { return o == h })
		if !rt.root.Disposed() {
			rt.sendHotKeys()
		}
	})
	return &HotKey{state: h.state}
}

func (rt *runtime) sendHotKeys() {
	keys := make([]driver.KeyBinding, len(rt.hotKeys))
	for i, h := range rt.hotKeys {
		h.state.Set(HotKeyPending)
		keys[i] = h.KeyBinding
	}
	rt.app(driver.MountItem{Kind: driver.ItemHotKeys, Keys: keys})
}

func (rt *runtime) hotKeyState(id uint32, state HotKeyState) {
	for _, h := range rt.hotKeys {
		if h.ID == id {
			h.state.Set(state)
			return
		}
	}
}

func (rt *runtime) hotKey(id uint32) {
	for _, h := range rt.hotKeys {
		if h.ID == id {
			rt.tree.within(h.owner, h.fn)
			return
		}
	}
}

// SetDockVisible is the core's part of desktop.SetDockVisible, which apps
// use: on macOS it shows the app in the Dock and the app switcher, or
// leaves it to its tray icon and windows.
func (cx *Scope) SetDockVisible(on bool) {
	if cx.rt.windows != nil {
		cx.rt.app(driver.MountItem{Kind: driver.ItemDock, On: on})
	}
}

// SetLaunchAtLogin is the core's part of desktop.SetLaunchAtLogin, which
// apps use: the system starts the app as the user logs in, or no more.
func (cx *Scope) SetLaunchAtLogin(on bool) {
	if cx.rt.windows != nil {
		cx.rt.app(driver.MountItem{Kind: driver.ItemSetLaunchAtLogin, On: on})
	}
}

// LaunchAtLogin is the core's part of desktop.LaunchAtLogin, which apps
// use: done hears whether the system starts the app at login.
func (cx *Scope) LaunchAtLogin(done func(on bool)) {
	t := cx.rt.tree
	if cx.rt.windows == nil || t == nil {
		if done != nil {
			done(false)
		}
		return
	}
	t.request(cx, driver.MountItem{Kind: driver.ItemLaunchAtLogin}, func(ev driver.Event) {
		if done != nil {
			done(ev.Finished)
		}
	})
}

// openHandler hears the files, links or shares that the system opens with the app.
type openHandler[T any] struct {
	owner *Scope
	fn    func(items []T)
}

// openQueue holds the handlers of one kind of opening, and what came before any of them, as what the app launched to open.
type openQueue[T any] struct {
	handlers []*openHandler[T]
	pending  []T
}

// add registers fn while the current owner lives, handing it what came before any handler.
func (q *openQueue[T]) add(cx *Scope, fn func(items []T)) {
	h := &openHandler[T]{owner: cx.current(), fn: fn}
	q.handlers = append(q.handlers, h)
	h.owner.addCleanup(func() { q.handlers = slices.DeleteFunc(q.handlers, func(o *openHandler[T]) bool { return o == h }) })
	if items := q.pending; len(items) > 0 {
		q.pending = nil
		// Not while the caller builds its view: the handler may well change what it shows.
		h.owner.Post(func() { h.fn(items) })
	}
}

// open hands items to every handler, or keeps them for the first one registered.
func (q *openQueue[T]) open(rt *runtime, items []T) {
	if len(items) == 0 {
		return
	}
	if len(q.handlers) == 0 {
		q.pending = append(q.pending, items...)
		return
	}
	for _, h := range slices.Clone(q.handlers) {
		rt.tree.within(h.owner, func() { h.fn(slices.Clone(items)) })
	}
}

// OnOpenFiles is the core's part of desktop.OnOpenFiles, which apps use: fn runs, while the current owner lives, with the paths of files the system asks the app to open. Files that came before any handler, as those the app launched to open, go to the first one registered.
func (cx *Scope) OnOpenFiles(fn func(paths []string)) { cx.rt.opens.add(cx, fn) }

// OnOpenLinks is the core's part of desktop.OnOpenLinks and mobile.OnOpenLinks, which apps use: fn runs, while the current owner lives, with the links of the app's own URL schemes the system asks it to open. Links that came before any handler, as one the app launched to open, go to the first one registered.
func (cx *Scope) OnOpenLinks(fn func(links []string)) { cx.rt.links.add(cx, fn) }

// SharedItem is the core's part of mobile.SharedItem.
type SharedItem = driver.SharedItem

// OnShared is the core's part of mobile.OnShared.
func (cx *Scope) OnShared(fn func([]SharedItem)) {
	cx.rt.shares.add(cx, func(shares []driver.SharedDelivery) {
		for _, share := range shares {
			fn(slices.Clone(share.Items))
			if share.Acknowledge != nil {
				share.Acknowledge()
			}
		}
	})
}

// surfaceEvent handles an event about the tree's surface or the app
// rather than a view, and reports whether ev was one.
func (t *Tree) surfaceEvent(ev driver.Event) bool {
	rt := t.rt
	switch ev.Kind {
	case driver.EventWindowClose:
		if w := t.window; w != nil && !w.closed {
			w.requestClose()
		}
	case driver.EventWindowHidden:
		if w := t.window; w != nil && !w.closed {
			t.within(w.scope, func() { w.visible.Set(false) })
		}
	case driver.EventWindowPlacementFailed:
		if w := t.window; w != nil && !w.closed {
			// The platform left the panel hidden.
			t.within(w.scope, func() { w.visible.Set(false) })
			err := Unavailable(ev.Text)
			for _, h := range slices.Clone(w.placementErrors) {
				t.within(h.owner, func() { h.fn(err) })
			}
		}
	case driver.EventWindowEnded:
		if w := t.window; w != nil && !w.closed {
			w.end(OverlayEnd(ev.Index))
		}
	case driver.EventReopen:
		t.within(t.root, rt.reopen)
	case driver.EventOpenScene:
		rt.openScene(ev.Count)
	case driver.EventOpenFiles:
		paths, _ := ev.Data.([]string)
		t.within(t.root, func() { rt.opens.open(rt, paths) })
	case driver.EventOpenLinks:
		if change, ok := ev.Data.(*driver.PageAddressChange); ok && change != nil {
			t.pageAddressChanged(*change)
			break
		}
		links, _ := ev.Data.([]string)
		// Callbacks that auth sessions claim are theirs alone: they neither open as links nor become the app's address.
		links = rt.openAuthLinks(links)
		if len(links) != 0 {
			t.rt.root.setAddressValue(links[len(links)-1])
		}
		t.within(t.root, func() { rt.links.open(rt, links) })
	case driver.EventShared:
		share, ok := ev.Data.(driver.SharedDelivery)
		if !ok {
			share.Items, _ = ev.Data.([]driver.SharedItem)
		}
		if len(share.Items) != 0 {
			if share.Acknowledge != nil {
				share.Acknowledge = sync.OnceFunc(share.Acknowledge)
			}
			t.within(t.root, func() { rt.shares.open(rt, []driver.SharedDelivery{share}) })
		}
	case driver.EventTray:
		if tr := rt.trays[ev.Count]; tr != nil {
			t.within(tr.owner, func() { tr.clicked(ev) })
		}
	case driver.EventTrayVisible:
		if tr := rt.trays[ev.Count]; tr != nil {
			t.within(tr.owner, func() { tr.visible.Set(ev.Finished) })
		}
	case driver.EventHotKey:
		rt.hotKey(ev.Count)
	case driver.EventHotKeyState:
		state := driver.HotKeyState(ev.Index)
		if state <= driver.HotKeyUnsupported {
			rt.hotKeyState(ev.Count, state)
		}
	case driver.EventMiniProgramSignIn, driver.EventCursorPoint, driver.EventLaunchAtLogin, driver.EventNotification, driver.EventBiometric, driver.EventPermission, driver.EventOverlayPermission, driver.EventSignInWithApple, driver.EventPurchase:
		t.answer(ev)
	case driver.EventPurchaseUpdate:
		if tr, ok := ev.Data.(*driver.Transaction); ok && tr != nil {
			t.within(t.root, func() { rt.purchaseUpdated(*tr) })
		}
	case driver.EventNotificationPress:
		t.within(t.root, func() { rt.notificationPressed(ev.Text) })
	case driver.EventQuitRequest:
		t.within(t.root, func() { rt.quitRequest(ev.Count, ev.Forced) })
	default:
		return false
	}
	return true
}

// ID numbers an opened surface's tree, which ItemOpenSurface names; the
// first tree's is 0.
func (t *Tree) ID() uint32 { return t.id }

// Surfaces returns the trees of the windows, panels and tray views the
// app opened, which the engine commits to the platforms that attach them,
// the closed ones until Forget.
func (t *Tree) Surfaces() []*Tree { return t.rt.surfaces }

// Closed reports whether an opened surface closed: the platform destroys
// its window, and the engine forgets it.
func (t *Tree) Closed() bool { return t.closed }

// Window returns the window, panel or tray view an opened surface's tree shows, nil for the first tree: what a host compares with Scope.MainWindow to find the main window's tree.
func (t *Tree) Window() *Window { return t.window }

// Forget drops a closed surface's tree.
func (t *Tree) Forget() {
	t.rt.surfaces = slices.DeleteFunc(t.rt.surfaces, func(o *Tree) bool { return o == t })
}
