//go:build linux && !android

// Package linux is NSGo's GTK 4 backend, on NSH's Linux design: every
// view is a widget of its own (NsgoView, a GtkWidget subclass) that its
// parent places at the core's frame and that draws itself with GtkSnapshot
// and Cairo, text the engine measured and laid out with Pango included.
// Inputs, web views, videos and the app's native components are native
// GtkEntry, WebKitWebView, GtkPicture and app widgets hosted in their
// view's widget, so they stack, clip, fade and transform with the views
// around them. GTK delivers the pointer, wheel and keyboard events and
// file drops to the surface; the backend hit tests them and the engine
// keeps the interaction state. Transitions, animated values, layout
// animations and animated images run on one frame clock that ticks only
// while something animates.
//
// The backend is the one the roadmap asks for: GTK 4 through purego, no
// cgo and no hand-written C. It loads its libraries at run time, so an
// app built on macOS needs only Go and Xcode, and an app built for Linux
// needs GTK 4.14 or newer, Pango and Cairo where it runs. Web views also
// need WebKitGTK 6.0, which loads on the first one; without it a web view
// shows a placeholder, as NSH's does. Videos play through GTK's
// GStreamer media backend.
//
// The application menu is a GTK menu bar above the surface. The backend
// does not select text, expose accessibility, draw window controls of its
// own or animate modals.
package linux

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/engine"
	"github.com/nsgo-dev/nsgo/internal/platform/caption"
	"github.com/nsgo-dev/nsgo/internal/platform/finger"
	"github.com/nsgo-dev/nsgo/internal/platform/hover"
	"github.com/nsgo-dev/nsgo/internal/platform/imageload"
	"github.com/nsgo-dev/nsgo/internal/platform/loopback"
	"github.com/nsgo-dev/nsgo/internal/platform/queue"
	"github.com/nsgo-dev/nsgo/internal/platform/scrollbar"
	"github.com/nsgo-dev/nsgo/internal/platform/textselect"
	"github.com/nsgo-dev/nsgo/internal/platform/updates"
	"github.com/nsgo-dev/nsgo/internal/testhost"
)

// Options configure the window.
type Options struct {
	Title         string
	Width, Height driver.Points
	// Hidden keeps the backend's root window out of the screen while it hosts app-level services such as tray icons.
	Hidden bool
	// PlatformMain says the app's visible main window is the backend's own, so
	// the engine opens no main window and OpenWindow opens further windows.
	PlatformMain bool
	// MainHidden opens the main window the app's function opens without showing it (nsgo.StartHidden).
	MainHidden bool
	// ID names the app's directories and storage (engine.AppDirs).
	ID string
	// Name is the app's name, nsgo.yaml's (core.App().Name), "" where the tool set none; unlike Title, a surface's windows keep it.
	Name string
	// InstanceKey scopes the single-instance lock; empty keeps one lock per ID.
	InstanceKey string
	// LaunchFiles replaces the command-line file scan (nsgo.LaunchFiles).
	LaunchFiles func(args []string) []string
	// SkipSingleInstance disables the single-instance lock, as nsgo dev builds do so they do not hand off to an installed copy or an overlapping reload.
	SkipSingleInstance bool
	// Components are the native components Native elements name.
	Components driver.NativeComponents
	// Fonts are font files under the app's resources, registered before
	// the first view.
	Fonts []string
	// Appearance is the appearance the app starts in.
	Appearance driver.Appearance
	// Material is the translucent material behind the window's content where
	// the app draws nothing opaque (nsgo.WindowMaterial, material.go).
	Material driver.WindowMaterial
	// Constraints limit the window (nsgo.WindowConstraints).
	Constraints driver.WindowConstraints
	// Transparent opens the window undecorated and clear wherever the app draws nothing, NoShadow without the shadow GTK draws, and SkipTaskbar off the X11 task list (look.go).
	Transparent, NoShadow, SkipTaskbar bool
	// ExcludeFromCapture is the main window's nsgo.WindowExcludedFromCapture, which X11 and Wayland have no hint for, so it has no effect.
	ExcludeFromCapture bool
	// Maximized opens the window maximized (nsgo.WindowMaximized, SurfaceConfig.Maximized).
	Maximized bool
	// TitleBar and TitleBarHeight open the window with its title bar so (nsgo.WindowTitleBar, SurfaceConfig.TitleBar, look.go).
	TitleBar       driver.TitleBarStyle
	TitleBarHeight driver.Points
	// Perf shows the performance monitor over the app (perf.go).
	Perf bool
	// Updates is how the app updates (updates.go).
	Updates updates.Config
	// LaunchedAtLogin says the login item started this process.
	LaunchedAtLogin bool
	// Host is what an embedding host gives the view (NewView).
	Host engine.HostOptions
	// test is what a test host opens the app with.
	test *testOpen
}

// ignoreTestInput reports whether a physical GTK input callback should be ignored because this window belongs to nsgotest and is outside a scripted testSurface step.
func (w *window) ignoreTestInput() bool {
	return !w.inputGate.allow(w.opts.test != nil)
}

// ignoreTestGDKEvent reports whether a capture-phase physical GDK event should be consumed on an isolated test window.
func (w *window) ignoreTestGDKEvent(event uintptr) bool {
	return !w.inputGate.allowGDKEvent(w.opts.test != nil, gdkEventGetEventType(event)) && !isTestWebInputEvent(event)
}

// ignoreTestInputEvent reports whether the event controller's current physical event should be ignored on an isolated test window, unless it is a trusted web input event the test host injected. Scripted steps call the callbacks with no controller, and are let through before the controller is read.
func (w *window) ignoreTestInputEvent(controller uintptr) bool {
	if !w.ignoreTestInput() {
		return false
	}
	return controller == 0 || !isTestWebInputEvent(gtkEventControllerGetCurrentEvent(controller))
}

// testOpen is what a test host opens the app with: the test's options and
// the environment it pins.
type testOpen struct {
	options testhost.Options
	pin     engine.TestPin
	windows map[uint32]*window // opened surfaces, on the GTK thread
}

// window is one GTK window and the tree it shows. The engine's goroutine
// reaches its main-thread half only through Mount and post.
type window struct {
	surfaceID       uint32  // the engine surface, independent of the test host
	parentWindow    *window // WindowOptions.Parent, separate from the app service opener
	testID          uint32  // the opened test surface, 0 for a regular window
	inputGate       testInputGate
	batch           uint64  // batches applied
	win             uintptr // GtkWindow, 0 for an embedded surface
	surface         uintptr // the NsgoView holding the root view
	saves           driver.SavePreflights
	saveDialogs     map[uintptr]*saveDialogPreflight
	monitorSurface  uintptr // retained GdkSurface whose monitor signals are connected
	monitorHandlers [2]uint64
	devGeometry     driver.GeometryObserver
	devFrame        devWindowFrame
	// primary is the backend's own surface. Opened surfaces share the GTK main loop, but closing one must not end the app.
	primary bool
	// opener is the app's own window for a surface the app opened, which goes when that window stops (stop).
	opener          *window
	memPressureStop func()
	session         *sessionMonitor
	login           *portalLogin
	kind            driver.SurfaceKind
	hideOnBlur      bool
	visible         bool
	// trayID is the tray icon a SurfaceTrayIcon draws (traydraw.go); trayDrawPending coalesces its redraws, and trayWalk is set while it walks the views to draw them.
	trayID          uint32
	trayDrawPending bool
	trayWalk        bool
	// showFirst waits for the first mount batch before presenting a newly opened window or panel, so GTK does not map an empty window first.
	showFirst         firstShow
	focused           bool
	focusedPartCanvas *view
	focusedPartID     string
	// noActivate keeps a panel from the focus (SurfaceConfig.NoActivate), which X11 does by leaving it unmanaged: no window manager places, decorates or focuses it. anchorBounds, panelSide and panelAlign are where core.Window.ShowAt last placed it, panelSide WindowPlaceDefault for nowhere.
	noActivate bool
	dock       driver.PanelDock
	// fitWidth and fitHeight are a fitted panel's last WindowFitSize in GTK's logical pixels, 0 before one (fitPanel).
	fitWidth, fitHeight int32
	dockLayer           bool
	dockIssue           string
	unmanaged           bool
	anchorBounds        driver.Bounds
	panelSide           driver.WindowPlacement
	panelFramed         bool
	panelOrigin         driver.Point
	panelAlign          driver.WindowAlign
	// level is the level SetWindowLevel last asked for, which X11 asks the window manager for again as the window maps once levelWatched.
	level        driver.WindowLevel
	levelWatched bool
	frameState   x11FrameState
	// workspaces are the workspaces the app put the window on, and onAllDesktops whether it last asked the window manager for every desktop (workspaces.go).
	workspaces    driver.WindowWorkspaces
	onAllDesktops bool
	// input is where the window takes the pointer (windowpointer.go).
	input windowInput
	// currentEvent is the GDK event of the press being dispatched on the main thread, valid only during its callback, for actions that need it, such as showing the window manager's title bar menu.
	currentEvent uintptr
	// settingsHandlers are the handlers setupSettings connects to GTK's settings, which outlive the window.
	settingsHandlers []uint64
	// contrastHandler is the handler on GNOME's accessibility settings, which are not GTK's.
	contrastHandler uint64
	// wmLayoutHandler is the handler on GNOME's wm.preferences button-layout setting, which is not GTK's.
	wmLayoutHandler uint64
	// compositedHandler is the handler on the display's composited property, which outlives the window.
	compositedHandler uint64
	// materialRequested is the material the app last requested; material is the one active on a composited display, styled through materialProvider in materialDark (material.go).
	materialRequested driver.WindowMaterial
	material          driver.WindowMaterial
	materialDark      bool
	materialProvider  uintptr
	// embedded is set for a host's widget (NewView): the host owns the
	// window, its chrome and the main loop. app and opts start its engine
	// once GTK first allocates it.
	embedded bool
	// watchedRoot is the window whose focus the surface follows, once
	// mapped in one.
	watchedRoot uintptr
	// language is what the menus say (driver.ItemDirection).
	language string
	// loopback are the auth sessions the default browser shows.
	loopback loopback.Sessions
	audio    *linuxAudio // the first surface owns its engine's mixer and players
	// dir is the app's direction (driver.ItemDirection) as GTK's, or 0
	// before the app has one.
	dir     int32
	app     engine.App
	opts    Options
	box     uintptr // the window content: menu bar and surface
	menuBar uintptr

	// overlayPopups are the popovers its anchored overlays show in past it,
	// and overlayRoom the room its root view was last given while
	// overlayRoomSent (overlaypopup.go).
	overlayPopups   []*overlayPopup
	overlayRoom     driver.Size
	overlayRoomSent bool
	// popupGap is what GTK takes of a popover's gap to its box (overlaypopup.go).
	popupGap int32

	env    driver.Environment
	envPin func(driver.Environment) driver.Environment

	engine       *engine.Engine
	boundEngine  atomic.Pointer[engine.Engine]
	windowLost   atomic.Bool
	appliedSeq   uint64
	presentedSeq uint64
	presentClock uintptr
	batches      queue.Batches
	chrome       chrome
	caption      captionState
	limits       windowLimits

	// The engine goroutine hands these to the main thread.
	mu          sync.Mutex
	tasks       []func()
	tasksClosed bool
	// applying prevents a size allocation caused while a mount batch is being applied from recursively draining the batch queue.
	applying bool
	// reapply says a drain was asked for while applying: what it would have taken waits for the applying one, as the queue wakes once per drain.
	reapply bool
	// allocating counts the surface's size allocations in progress, which drain mount batches as they resize (resize).
	allocating int
	// deferAllocate counts synchronous resize drains inside allocateSurface: while positive, queueAllocate marks the Go view tree for immediate placement in the same size_allocate pass instead of calling gtk_widget_queue_allocate on widgets GTK is allocating.
	deferAllocate int
	// destroyPending is a WindowDestroy applied during an allocation, which the main loop carries out once GTK has returned from it (requestDestroy).
	destroyPending bool
	// releasing guards releaseSurface against re-entry when closeTasks drains a pending destroy.
	releasing  bool
	gpuMu      sync.Mutex
	gpuPending map[driver.NodeID][]driver.GPUFrame
	gpuPosted  bool
	gpuClosed  bool
	gpuSources map[driver.NodeID]*gpuSourceSlot
	gpuMaxTex  map[driver.NodeID]uint32

	// The main thread's. views is indexed by NodeID.
	views []*view
	root  driver.NodeID
	// effects are the views with an effect, a transition or a navigation
	// shader (effect.go).
	effects map[*view]bool
	// backdropStop is the effect host being pictured for sample_backdrop, backdropPath maps each ancestor from root down to the child leading to it, and backdropStopped marks that snapshotView reached it.
	backdropStop    *view
	backdropPath    map[*view]*view
	backdropStopped bool
	// backdrops are the views drawn with backdrop filters, each with what
	// it last drew behind it, and backdropClock the frame clock that
	// redraws them (backdrop.go).
	backdrops            map[*view]uintptr
	backdropClock        uintptr
	backdropClockHandler uint64
	entries              map[uintptr]*view
	natives              map[uintptr]*view // by the objects of hosted widgets
	appID                string
	keys                 []driver.KeyBinding
	keyMatcher           driver.KeyMatcher
	dockMenu             *launcherMenu
	hotKeys              *globalHotKeys
	colorPick            *portalColorPick
	fileChoices          []*portalFileChoice
	discovery            avahiDiscovery
	scanner              *codeScanner
	held                 map[uint32]heldKey                  // the keys down, by keycode (keyPressedCallback)
	heldKeys             bool                                // the app follows every key going down and up (driver.MountItem.HeldKeys)
	heldMouse            bool                                // the app follows every mouse button going down and up (driver.MountItem.HeldMouseButtons)
	mouseHeld            map[driver.MouseButton]heldMouseBtn // mouse buttons reported going down and not yet up
	mouseClicks          map[driver.MouseButton]buttonClicks
	keyLayoutGroup       int32
	animating            []*view
	ticking              bool
	// tickID is the surface's tick callback and watchID the timer watching it while the clock runs; ticked is when the frame clock last ticked.
	tickID, watchID uint32
	ticked          time.Time
	// frameWanted is set while the app waits for a display frame, by the
	// engine goroutine; clockOn mirrors ticking for it, as a running clock
	// serves the frame without a hop to the main loop.
	frameWanted, clockOn atomic.Bool
	animator             *driver.Animator
	// canvasImages are the images canvases draw, and canvasWaiting the
	// canvases to draw again when one loads.
	canvasImages        canvasImages
	canvasKept          map[string]int
	canvasWaiting       map[string][]*view
	canvasImageUse      uint64
	canvasImageLimit    int64
	canvasImageLimitSet bool
	// canvasPass is canvasImageUse when the last frame ended: images used since then are the current frame's, which eviction keeps; canvasPassPosted says an endCanvasPass is posted.
	canvasPass       uint64
	canvasPassPosted bool
	canvasClosed     bool
	// canvasFrames are the pictures of the pixels canvases drew last (canvasFrame).
	canvasFrames      []*imageSlot
	canvasFramePixels int // the pixels of canvasFrames together
	// offscreen caches Cairo ARGB32 image surfaces for OffscreenCanvas images by ID.
	offscreen          map[uint64]*offscreenEntry
	offscreenRendering map[uint64]bool
	// hiddenCanvases wait out of sight to be drawn (raster.go), and
	// revealDue says a layout since the last frame may have shown some.
	hiddenCanvases []*view
	revealDue      bool
	revealClock    uintptr
	// rasterCache shares static canvas rasters across views and remounts (raster.go).
	rasterCache *canvasRasterCache
	// hud is the performance panel, when the app shows one (perf.go).
	hud *hud
	// stickyBound are the scroll views with sticky cells whose insets
	// follow animated values.
	stickyBound scrollbar.StickyBindings[*view]
	epoch       time.Time // the animator's clock starts here
	layouts     []*view   // views a layout animation moves, shows or retires
	playing     []*view   // image views whose animated images play
	fading      []*view   // image views whose sources fade in

	components driver.NativeComponents
	drop       fileDrop
	dragOut    fileDragOut

	// surfaceCursor is the cursor last set on the surface, once surfaceCursorSet: the style's over the view the hit test finds.
	surfaceCursor    driver.Cursor
	surfaceCursorKey string
	surfaceCursorSet bool
	customCursors    *customCursorCache

	lastPointer  driver.Point
	cursorText   *view         // the text whose widget shows a span's or selection cursor
	cursorEdge   *view         // the view whose widget shows a resize-edge cursor
	down         driver.Event  // the last press: modifiers and click count
	lastClick    *view         // the view the last left press hit, for click counting
	clickSkip    int           // how many of GTK's count of the last left press came before lastClick's first
	paste        *pasting      // the paste whose clipboard is being read
	pointerIn    bool          // the pointer is over the surface, at lastPointer
	hovered      hover.Tracker // the views under it that follow hovers
	pointerState uint32        // its modifiers and buttons at its last move
	shielding    bool          // a press kept from a hosted control goes on
	shieldScroll shieldScroll  // a touchpad scroll kept from a hosted control goes on
	panning      *pan
	bars         []*view  // the scroll views under the pointer, which show their bars
	barDrag      *barDrag // the bar the pointer drags
	pinching     *twoFinger
	// wheelTaker is the view with OnWheel a touchpad scroll goes to.
	wheelTaker       *view
	rotating         *twoFinger
	closing          atomic.Bool
	watchingTimeZone bool
	lastWidth        driver.Points
	lastHeight       driver.Points
	// wlParent is the Wayland export of wlParentSurface, the portals' parent handle; wlParentExporting tracks an export in flight for a surface, and wlParentWaiters wait for it (parent_wayland.go).
	wlParent          string
	wlParentSurface   uintptr
	wlParentExporting uintptr
	wlParentWaiters   []func(string)
	// previewRequests counts QuickLook's requests and closes, so one waiting for its parent opens only while it is the latest.
	previewRequests uint64
	// resized is a commit the main thread stopped waiting for during a busy allocation. The next allocation observes its completion before waiting for the newer size.
	resized       <-chan struct{}
	started       bool
	handle        uintptr
	windowed      bool
	textGate      textWaitGate
	fontExtents   fontExtentCache
	measureMap    [2]uintptr                    // Pango contexts (LTR and RTL), on GTK's main thread (windowed) or under headlessPangoMu (windowless)
	extents       map[fontKey]driver.FontExtent // cached font metrics
	capHeights    map[fontKey]driver.Points     // and capital heights
	lineMetrics   map[fontKey]lineMetrics       // and decoration lines
	fontDescs     map[uintptr]string            // windowless PangoFont -> absolute description string
	pressConsumed bool
	pressedDown   bool
	// pressFrom is the press target (pressTarget) under the last press, which its release clicks only over that view.
	pressFrom *view
	// windowMove is a press on a window drag region that has not moved the window yet (input.go).
	windowMove *windowMove
	// selecting is the selection of an area, and selected the texts
	// that highlight a part of it (selection.go).
	selecting *textselect.Selection
	selected  []*view
	// forced is the appearance an embedded view's app forces, scoped the
	// one its controls show in, by schemeProvider under the surface's
	// name (scheme.go).
	forced, scoped driver.Appearance
	schemeProvider uintptr
	surfaceName    string
	// fingers are the views' touches: the mouse as finger 0, a touchscreen's from 1 (touch.go).
	fingers finger.Fingers
	// touching is the touch that may drag a scroll view (touchscroll.go).
	touching *touchScroll
	// blockNative is set while the touch responder keeps the scroll views from the touches (ItemBlockNative).
	blockNative bool
	// wheeled is the scroll view the last wheel turn moved, wheelMotion
	// its glide after the touchpad's fingers lifted.
	wheeled     *view
	wheelMotion *scrollbar.Motion
	// roles are the accessible roles of the views the batch being applied
	// creates (access.go).
	roles           map[driver.NodeID]int32
	longPress       uint64 // counts long presses waited for, to cancel the last
	focus           *view  // the entry with keyboard focus
	controlFocus    *view  // the ordinary widget with keyboard focus
	focusScopeCache *view
	focusScopeValid bool
	modalCount      int // live KindModal views in this window
	// covered are the fields and stops modals covered while they had the keyboard focus, oldest first (focus.go).
	covered      []*view
	pinchTimeout uint32
	alerts       []driver.AlertConfig
	alerting     bool
	alertingID   uint32
	alertShown   driver.AlertConfig // the alert showing, for a test host
	menuCounter  uint32
	menuModel    uintptr
	menuTree     []gtkMenuNode
	actionGroup  uintptr
	actionRefs   map[uintptr]menuRef
	// building names the action group, prefix and refs the menu being
	// built registers its actions in, when not the menu bar's.
	building menuBuild
	// popover is the context menu shown, popoverID its request and
	// popupRefs its items.
	popover   uintptr
	popoverID uint32
	popupRefs map[uintptr]menuRef
	// menuFocus retains the focus before a keyboard application-menu popup.
	menuFocus        uintptr
	menuFocusPending bool
	trays            map[uint32]*linuxTray
	// transparent is set while the window or panel is undecorated and clear wherever the app draws nothing (look.go).
	transparent bool
	// appearance is the one the app forces.
	appearance driver.Appearance
}

// menuBuild is where a menu's actions go.
type menuBuild struct {
	group  uintptr
	prefix string
	refs   map[uintptr]menuRef
}

// updateConfig is how the app Run runs updates. Linux has no updater of its own: a check reads the app's appcast, and package updater hands a verified package to the package manager that installed the app, or offers the release's page where none did (selfUpdatable).
var updateConfig updates.Config

// InstalledBy names the sandbox whose store installed the app and updates
// it, Flatpak or Snap, as they mark their apps' environments; "" for any
// other install, a package manager's included, which nsgo.yaml's
// updates.channel tells apart.
func InstalledBy() string {
	if _, err := os.Stat("/.flatpak-info"); err == nil {
		return "Flatpak"
	}
	if os.Getenv("SNAP") != "" {
		return "Snap"
	}
	return ""
}

// Run opens a window showing app and runs GTK's main loop. Call it from
// main; it returns when the window closes.
func Run(app engine.App, opts Options) {
	args := engine.Launched(opts.LaunchFiles)
	// One copy runs per app ID; an app without one, a test's window, or a dev build runs as many as it is started.
	instance, alreadyRunning := claimRunInstance(opts, args)
	if alreadyRunning {
		return
	}
	defer instance.Close()
	updateConfig = configureUpdates(opts.Updates)
	opts.Updates = updateConfig
	w, err := start(app, opts)
	if err != nil {
		panic("nsgo: " + err.Error())
	}
	w.watchSession()
	if instance != nil {
		instance.SetDelivery(func(args engine.Launch) { w.post(func() { w.launched(args) }) })
	}
	// The core keeps them until the app's first handlers register.
	if len(args.Files) > 0 {
		w.engine.Dispatch(driver.Event{Kind: driver.EventOpenFiles, Data: args.Files})
	}
	if len(args.Links) > 0 {
		w.engine.Dispatch(driver.Event{Kind: driver.EventOpenLinks, Data: args.Links})
	}
	registerLiveWindow(w)
	defer w.stop()
	w.run()
}

// claimRunInstance claims the single-instance lock for Run unless the app has no ID, opts.SkipSingleInstance is set (nsgo dev), or Run is hosting a test.
func claimRunInstance(opts Options, args engine.Launch) (*instance, bool) {
	if opts.ID == "" || opts.SkipSingleInstance || opts.test != nil {
		return nil, false
	}
	return claimInstance(opts.ID, opts.InstanceKey, args)
}

// launched hands the running app what a second launch asked of it: a launch to open links alone brings the app's window to the front, as opening a link does on macOS, any other launch reopens the app, and the files and links it names open.
func (w *window) launched(args engine.Launch) {
	if len(args.Links) > 0 && len(args.Files) == 0 {
		// A window the app hid stays hidden: the app's handler shows what the link asks for.
		if gtkWidgetGetVisible(w.win) != 0 {
			w.windowCommand(&driver.WindowCommand{Action: driver.WindowOrderFront})
		}
	} else {
		w.engine.Dispatch(driver.Event{Kind: driver.EventReopen})
	}
	if len(args.Files) > 0 {
		w.engine.Dispatch(driver.Event{Kind: driver.EventOpenFiles, Data: args.Files})
	}
	if len(args.Links) > 0 {
		w.engine.Dispatch(driver.Event{Kind: driver.EventOpenLinks, Data: args.Links})
	}
}

// start opens the window and starts the engine, without running the main
// loop yet. Run continues with it; tests drive the window from their own
// GTK thread.
func start(app engine.App, opts Options) (*window, error) {
	if opts.Width == 0 {
		opts.Width, opts.Height = 480, 640
	}
	if err := openLibs(); err != nil {
		return nil, fmt.Errorf("the Linux backend needs GTK 4, Pango and Cairo: %w", err)
	}
	setProgramIdentity(opts.ID)
	runtime.LockOSThread()
	markGtkThread()
	registerFonts(opts.Fonts)
	preferGLOnNvidia()
	if !gtkDisplayReady() {
		return nil, errors.New("no display; run the app in a desktop session or with xvfb-run")
	}
	if err := registerViewType(); err != nil {
		return nil, fmt.Errorf("the Linux backend needs GTK 4: %w", err)
	}
	startUIFont()
	w := newWindow(opts, false)
	if !opts.Hidden {
		w.devFrame.restore(&opts)
	}
	w.primary, w.app, w.opts = true, app, opts
	w.createWindow(opts)
	if !opts.Hidden {
		w.applyLook(opts)
		// A hidden root is no window the app shows: the main window the app opens takes it.
		if opts.Maximized {
			w.setMaximized(true)
		}
	}
	w.devFrame.start(w)
	w.env = w.environmentLazy()

	w.setAppearance(opts.Appearance)
	w.refreshMaterial()
	w.startEngine(app, opts, driver.Size{Width: opts.Width, Height: opts.Height})
	w.setupSettings()
	// Shown once its first batch is applied (presentFirst), as on macOS.
	w.showFirst.arm(opts.Hidden)
	return w, nil
}

// newWindow returns the state of a window, or of a host's widget when
// embedded.
func newWindow(opts Options, embedded bool) *window {
	w := &window{
		entries:  map[uintptr]*view{},
		natives:  map[uintptr]*view{},
		trays:    map[uint32]*linuxTray{},
		appID:    opts.ID,
		windowed: true,
		textGate: newTextWaitGate(),

		actionRefs: map[uintptr]menuRef{},
		env:        driver.Environment{OS: driver.OSLinux, Idiom: driver.IdiomDesktop, CustomCursor: true, HardwareKeyboard: true, Gamepads: true},
		components: opts.Components,
		epoch:      time.Now(),
		embedded:   embedded,
	}
	w.animator = driver.NewAnimator(w.animatorReport)
	w.handle = registerWindow(w)
	w.chrome.keys = map[string]menuRef{}
	return w
}

// startEngine starts app's engine at size.
func (w *window) startEngine(app engine.App, opts Options, size driver.Size) {
	eopts := engine.Options{
		ReadAsset:      imageload.ReadAsset,
		Updater:        opts.Updates.State(false),
		Size:           size,
		Environment:    w.env,
		NetworkWatcher: networkWatcher{},
		EnvProbe:       linuxEnvProbe{appID: w.appID},
		Appearance:     opts.Appearance,
		Host:           opts.Host,
		// The app's own window takes its global shortcuts; a host's widget leaves them to the host.
		HotKeys:      !w.embedded,
		Tray:         !w.embedded,
		Secrets:      secretService{},
		PlatformMain: opts.PlatformMain,
	}
	if opts.Hidden || opts.PlatformMain {
		eopts.Windows = &engine.WindowOptions{Title: opts.Title, Width: opts.Width, Height: opts.Height,
			Material: opts.Material, Constraints: opts.Constraints, Transparent: opts.Transparent, NoShadow: opts.NoShadow, SkipTaskbar: opts.SkipTaskbar, ExcludeFromCapture: opts.ExcludeFromCapture, Hidden: opts.MainHidden, Maximized: opts.Maximized,
			TitleBar: opts.TitleBar, TitleBarHeight: opts.TitleBarHeight}
	}
	eopts.SetDirs(engine.AppDirs(opts.ID))
	eopts.UserDir = engine.SystemUserDir(nil)
	if opts.test != nil {
		eopts.UseTest(opts.test.options, &opts.test.pin)
		w.envPin = eopts.Pin
	}
	linuxCacheDir = eopts.CacheDir
	if opts.Perf && opts.test == nil || opts.test != nil && opts.test.options.FPS {
		eopts.Perf = w.startPerf()
	}
	w.engine = engine.Start(w, app, eopts)
	w.reportFrameWindow(w.env)
	w.watchMemoryPressure()
}

// openSurface creates a window on GTK's existing main loop and attaches its tree to the root engine. Panels use a borderless GTK window and can hide on blur; one that never takes the focus is an unmanaged X11 window on X11 (panel.go), and tray anchoring remains separate work.
func (w *window) openSurface(cfg driver.SurfaceConfig) {
	opts := w.opts
	if cfg.Title != "" {
		opts.Title = cfg.Title
	}
	if cfg.Width > 0 {
		opts.Width = cfg.Width
	}
	if cfg.Height > 0 {
		opts.Height = cfg.Height
	}
	opts.Hidden = cfg.Hidden
	opts.Constraints = cfg.Constraints
	// Only a window is transparent, shadowless, materialized or off the task list of its own choice.
	normalWindow := cfg.Kind == driver.SurfaceWindow
	opts.Material = driver.WindowMaterialNone
	if normalWindow {
		opts.Material = cfg.Material
	}
	opts.Transparent, opts.NoShadow, opts.SkipTaskbar = cfg.Transparent && normalWindow, cfg.NoShadow && normalWindow, cfg.SkipTaskbar && normalWindow
	opts.Maximized = cfg.Maximized && normalWindow
	opts.TitleBar, opts.TitleBarHeight = driver.TitleBarDefault, 0
	if normalWindow {
		opts.TitleBar, opts.TitleBarHeight = cfg.TitleBar, cfg.TitleBarHeight
	}
	if cfg.Kind == driver.SurfaceTrayIcon {
		// The tree is drawn into the status item's pixmaps (traydraw.go), never a visible window.
		opts.Hidden = true
	}
	child := newWindow(opts, false)
	child.surfaceID = cfg.ID
	// The engine pins the environment of every surface it attaches, so a window reads its reduced motion as the app does: a test's pin, not the machine's setting.
	child.envPin = w.envPin
	if cfg.ParentMain {
		child.parentWindow = w
	} else {
		child.parentWindow = w.surfaceWindow(cfg.Parent)
	}
	child.opener = w
	if w.opener != nil {
		child.opener = w.opener
	}
	child.kind, child.hideOnBlur, child.noActivate, child.opts = cfg.Kind, cfg.HideOnBlur, cfg.NoActivate, opts
	child.dock = cfg.Dock
	if cfg.Kind == driver.SurfacePanel && cfg.Frame.Move && cfg.Dock.Edge == driver.WindowPlaceDefault {
		child.panelFramed = true
		child.panelOrigin = driver.Point{X: cfg.Frame.X, Y: cfg.Frame.Y}
	}
	child.trayID = cfg.Tray
	// Applied as the window maps (windowMappedCallback).
	child.workspaces = cfg.Workspaces
	child.createWindow(opts)
	if child.parentWindow != nil {
		gtkWindowSetTransientFor(child.win, child.parentWindow.win)
	}
	if cfg.Kind == driver.SurfacePanel {
		child.setupDock()
	}
	child.applyLook(opts)
	if opts.Maximized {
		child.setMaximized(true)
	}
	child.setupSettings()
	child.visible = !opts.Hidden
	if cfg.Kind == driver.SurfacePanel {
		// A borderless window that takes its own keyboard focus, GTK having no panel that does so without activating.
		gtkWindowSetDecorated(child.win, 0)
		if cfg.NoActivate {
			child.unmanaged = child.leaveUnmanaged()
		}
		// A transparent panel keeps its background where nothing would show through it (SurfaceConfig.Transparent).
		if cfg.Transparent && displayComposites() {
			child.setTransparent(true)
		}
	}
	if cfg.Frame.Move || cfg.Frame.Width > 0 || cfg.Frame.Height > 0 {
		child.setFrame(cfg.Frame)
	}
	child.setPointerEvents(cfg.PointerEvents)
	child.env = child.environmentLazy()
	child.refreshMaterial()
	child.engine = w.engine.Attach(cfg.ID, child)
	if opts.test != nil {
		if opts.test.windows == nil {
			opts.test.windows = map[uint32]*window{}
		}
		child.testID = cfg.ID
		opts.test.windows[cfg.ID] = child
	}
	registerLiveWindow(child)
	size := driver.Size{Width: opts.Width, Height: opts.Height}
	child.engine.Resize(size, driver.Geometry{})
	child.engine.SetEnvironment(child.env)
	child.reportFrameWindow(child.env)
	// Shown with its first batch (presentFirst), as on macOS, and only while its owner shows (syncOwnedVisibility).
	child.showFirst.arm(opts.Hidden || !child.parentVisible())
}

// View is an app in a GtkWidget of an embedding host's window, which the
// host's own main loop runs (NewView).
type View struct{ w *window }

// preferGLOnNvidia has GSK draw with its GL renderer instead of its
// Vulkan one (GTK's default since 4.16) under NVIDIA's driver, as NSH
// does, unless GSK_RENDERER chooses: there GSK's Vulkan frames cost the
// main thread several times as much (NSH measured ~9.5 ms of paint per
// frame at 75 fps against ~1 ms at 120 fps with GL). A host embedding a
// view chooses for itself.
func preferGLOnNvidia() {
	if _, set := os.LookupEnv("GSK_RENDERER"); set {
		return
	}
	if _, err := os.Stat("/proc/driver/nvidia/version"); err == nil {
		os.Setenv("GSK_RENDERER", "ngl")
	}
}

// NewView makes a GtkWidget showing app, for a host that has initialized GTK and runs its main loop itself. Its engine starts once GTK first allocates the widget, so settings made before that are in the app's first frame. Call it on GTK's thread; several views may show at once. It leaves the program name, which docks match the host's windows by, to the host.
func NewView(app engine.App, opts Options) (*View, error) {
	if err := openLibs(); err != nil {
		return nil, fmt.Errorf("the Linux backend needs GTK 4, Pango and Cairo: %w", err)
	}
	runtime.LockOSThread()
	markGtkThread()
	registerFonts(opts.Fonts)
	if !gtkDisplayReady() {
		return nil, errors.New("no display")
	}
	if err := registerViewType(); err != nil {
		return nil, fmt.Errorf("the Linux backend needs GTK 4: %w", err)
	}
	startUIFont()
	if opts.Host.Settings == nil {
		opts.Host.Settings = &engine.HostSettings{}
	}
	w := newWindow(opts, true)
	w.app, w.opts = app, opts
	w.surface = w.newViewWidget(nil)
	gtkWidgetSetHexpand(w.surface, 1)
	gtkWidgetSetVexpand(w.surface, 1)
	// Keys reach the surface while the focus is in it, which a press
	// gives it.
	gtkWidgetSetFocusable(w.surface, 1)
	w.setupInputs()
	w.setupSettings()
	w.forced = opts.Appearance
	w.scopeAppearance(w.shownAppearance())
	return &View{w}, nil
}

// Handle returns the GtkWidget, which the host adds to its widgets.
func (v *View) Handle() uintptr { return v.w.surface }

// SetHostEnvironment sets what the host sets over the session's
// environment: its locale, text size and appearance.
func (v *View) SetHostEnvironment(env engine.HostEnvironment) {
	v.w.opts.Host.Settings.SetEnvironment(env)
	v.w.scopeAppearance(v.w.shownAppearance())
}

// SetTokens sets the values the host themes the app with.
func (v *View) SetTokens(t engine.Tokens) { v.w.opts.Host.Settings.SetTokens(t) }

// Close stops the app, destroys its native components and lets the
// widget go, which the host removes from its parent.
func (v *View) Close() {
	w := v.w
	if w.surface == 0 {
		return
	}
	w.scopeAppearance(driver.AppearanceSystem)
	w.close()
	w.releaseSurface()
}

// closeNatives destroys the native components still showing, once the
// app has stopped.
func (w *window) closeNatives() {
	for _, x := range w.views {
		if x != nil && x.native != nil {
			w.closeNative(x)
		}
	}
}

// closeEditors releases the editors of a stopped app window and the CSS providers they added to the whole display. The app's own window keeps its views for the callbacks GTK may still make, so releaseSurface, which an opened window goes through, does not run for it.
func (w *window) closeEditors() {
	for _, v := range w.views {
		if v != nil {
			w.releaseEditor(v)
		}
	}
}

// toplevel is the window the surface is in: its own, or the host's.
func (w *window) toplevel() uintptr {
	if w.win != 0 {
		return w.win
	}
	return gtkWidgetGetRoot(w.surface)
}

// portalParentWindow identifies the surface's toplevel for an XDG portal request: its X11 window, or on Wayland its export once withPortalParent has made one.
func (w *window) portalParentWindow() string {
	if w.win == 0 && w.surface == 0 {
		return ""
	}
	toplevel := w.toplevel()
	if toplevel == 0 {
		return ""
	}
	if parent := w.waylandParent(); parent != "" {
		return parent
	}
	if bindX11Panels(); !x11PanelsReady {
		return ""
	}
	display := gdkDisplayGetDefault()
	if display == 0 || gTypeIsA(display, gdkX11DisplayGetType()) == 0 {
		return ""
	}
	surface := gtkNativeGetSurface(toplevel)
	if surface == 0 {
		return ""
	}
	return formatX11ParentWindow(uint64(gdkX11SurfaceGetXID(surface)))
}

// loopCalls holds synchronous test calls that run on GTK's thread outside GLib
// callbacks so a test exit (runtime.Goexit) never unwinds through C frames.
var loopCalls callQueue

// postLoopCall queues fn to run on GTK's thread outside GLib callbacks and
// wakes the default main context.
func postLoopCall(fn func()) {
	loopCalls.push(fn)
	if gMainContextWakeup != nil {
		gMainContextWakeup(0)
	}
}

// run runs GTK's default main context until the window closes.
func (w *window) run() {
	markGtkThread()
	serveLoop(func() bool {
		drainPangoWork(false)
		loopCalls.drain()
		if w.closing.Load() {
			return false
		}
		gMainContextIteration(0, 1)
		drainPangoWork(false)
		loopCalls.drain()
		return !w.closing.Load()
	})
}

// closeEngineWait optionally bounds closeEngine's shutdown drain in stress
// tests; zero relies on Engine.Close's QuitTimeout.
var closeEngineWait time.Duration

// closeEngine stops the engine while continuing to drain pure Pango requests on
// the GTK main thread so an in-flight commit or OnQuit handler waiting on Pango
// finishes cleanly without deadlocking until QuitTimeout.
func (w *window) closeEngine(forced bool) {
	if w.engine == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if forced {
			w.engine.CloseForForcedQuit()
		} else {
			w.engine.Close()
		}
	}()
	pangoDispatcher.waitForEngine(engineWaitShutdown, &w.textGate, done, closeEngineWait)
}

// destroyOwnedWindows destroys every window or panel opened by w that is still open.
func (w *window) destroyOwnedWindows() {
	// The windows the app opened that are still open go with it as WindowDestroy takes them, which a stopped engine no longer sends: left, their editors' CSS providers stay on the whole display.
	var owned []*window
	windowHandles.Range(func(_, value any) bool {
		if o := value.(*window); o != w && o.opener == w {
			owned = append(owned, o)
		}
		return true
	})
	for _, o := range owned {
		o.destroy()
	}
}

func (w *window) cancelPinchTimeout() {
	if w.pinchTimeout != 0 {
		gSourceRemove(w.pinchTimeout)
		w.pinchTimeout = 0
	}
}

// stop ends the engine, destroys the native components still showing
// and releases window resources after run returns.
func (w *window) stop() {
	w.stopMemoryPressure()
	w.restoreMenuFocus()
	w.devFrame.close()
	if !w.closing.Load() {
		w.closeEngine(false)
		w.closing.Store(true)
	}
	w.cancelPinchTimeout()
	w.closeText()
	drainPangoWork(false)
	w.clearMenuBar()
	if nh := natives.Load(); nh != nil {
		nh.closeAll(w)
	}
	w.closeEditors()
	w.clearBackdrops()
	w.destroyOwnedWindows()
	w.closeTasks()
	engine.SyncStorage()
	if fn, ok := linuxCustomCursorClose.Get(); ok {
		fn(w)
	}
	w.releaseRasterCache()
	w.releaseTextContextsLocked()
	// The handle stays registered: GTK may still call a callback of a
	// window whose loop has stopped as its widgets are finalized.
}

// createWindow makes the window, its menu bar box and the surface.
func (w *window) createWindow(opts Options) {
	w.win = gtkWindowNew()
	title := opts.Title
	gtkWindowSetTitle(w.win, cstr(title))
	gtkWindowSetDefaultSize(w.win, int32(opts.Width), int32(opts.Height))
	w.lastWidth, w.lastHeight = opts.Width, opts.Height
	if opts.test != nil && w.kind != driver.SurfacePanel && !opts.Maximized {
		// A fixed size has tiling compositors float a test's window at the test's size instead of resizing it as another opens; one opened maximized is to fill the screen, which a window manager refuses a window that does not resize.
		gtkWindowSetResizable(w.win, 0)
	}

	w.box = gtkBoxNew(1, 0) // vertical
	w.surface = w.newViewWidget(nil)
	gtkWidgetSetHexpand(w.surface, 1)
	gtkWidgetSetVexpand(w.surface, 1)
	gtkBoxAppend(w.box, w.surface)
	gtkWindowSetChild(w.win, w.box)
	if opts.Constraints != (driver.WindowConstraints{}) {
		w.setConstraints(opts.Constraints)
	}
	w.setupInputs()
	gSignalConnect(w.win, "close-request", cbCloseRequest, w.handle)
	gSignalConnect(w.win, "map", cbWindowMapped, w.handle)
	for _, name := range []string{"maximized", "fullscreened", "default-width", "default-height"} {
		gSignalConnect(w.win, "notify::"+name, cbWindowState, w.handle)
	}
}

// setupSettings rereads the environment whenever GTK's settings or the
// app's lifecycle change.
func (w *window) setupSettings() {
	followPowerProfiles()
	if !w.watchingTimeZone {
		w.watchingTimeZone = true
		acquireTimeZoneWatcher()
	}
	gSignalConnect(w.surface, "map", cbMapped, w.handle)
	gSignalConnect(w.surface, "unmap", cbMapped, w.handle)
	if settings := gtkSettingsGetDefault(); settings != 0 {
		names := settingsToWatch(colorScheme())
		for _, name := range names {
			w.settingsHandlers = append(w.settingsHandlers, gSignalConnect(settings, "notify::"+name, cbSettingsChanged, w.handle))
		}
	}
	if settings := gnomeA11ySettingsForWatch(); settings != 0 {
		w.contrastHandler = gSignalConnect(settings, "changed::high-contrast", cbSettingsChanged, w.handle)
	}
	if !w.embedded {
		if settings := gnomeWMLayoutSettingsForWatch(); settings != 0 {
			w.wmLayoutHandler = gSignalConnect(settings, "changed::button-layout", cbSettingsChanged, w.handle)
		}
	}
	// An X11 compositing manager starting or stopping changes whether a transparent or material window shows through (WindowCapabilities.Transparent, CanMakeWindowsTransparent, WindowTransparent, WindowMaterial).
	if display := gdkDisplayGetDefault(); display != 0 && !w.embedded {
		w.compositedHandler = gSignalConnect(display, "notify::composited", cbSettingsChanged, w.handle)
	}
}

func settingsToWatch(colorScheme bool) []string {
	names := []string{"gtk-theme-name", "gtk-font-name", "gtk-application-prefer-dark-theme", "gtk-xft-dpi", "gtk-enable-animations", "gtk-decoration-layout"}
	if colorScheme {
		names = append(names, "gtk-interface-color-scheme", "gtk-interface-contrast")
	}
	return names
}

var errNativeWindowLost = errors.New("linux: native window lost")

func isWindowDestroyBatch(b *driver.MountBatch) bool {
	return b != nil && len(b.Items) == 1 && b.Items[0].Kind == driver.ItemWindow &&
		b.Items[0].Window() != nil && b.Items[0].Window().Action == driver.WindowDestroy
}

func (w *window) surfaceEngine() *engine.Engine {
	if eng := w.boundEngine.Load(); eng != nil {
		return eng
	}
	return w.engine
}

func (w *window) markApplied(seq uint64) {
	w.appliedSeq = max(w.appliedSeq, seq)
	if seq == 0 {
		return
	}
	if eng := w.surfaceEngine(); eng != nil {
		eng.MarkApplied(eng.SurfaceID(), seq)
	}
}

func (w *window) markPresented(seq uint64) {
	if seq == 0 || seq <= w.presentedSeq {
		return
	}
	w.presentedSeq = seq
	if eng := w.surfaceEngine(); eng != nil {
		eng.MarkPresented(eng.SurfaceID(), seq)
	}
}

// BindEngine implements engine.EngineBinder.
func (w *window) BindEngine(e *engine.Engine) {
	w.boundEngine.Store(e)
}

// BarrierCapabilities implements engine.BarrierReporter.
func (w *window) BarrierCapabilities() engine.BarrierCapabilities {
	return engine.BarrierCapabilities{Applied: true, Presented: true}
}

// Mount implements engine.Platform: it queues the batch and wakes the
// main loop once.
func (w *window) Mount(b *driver.MountBatch) {
	w.MountCommit(0, b)
}

// MountCommit implements engine.SequencedMounter.
func (w *window) MountCommit(seq uint64, b *driver.MountBatch) {
	_ = w.MountCommitErr(seq, b)
}

func (w *window) tracksWindowLoss() bool {
	return !w.primary && !w.embedded && w.kind != driver.SurfaceTrayIcon
}

// MountCommitErr implements engine.SequencedFallibleMounter.
func (w *window) MountCommitErr(seq uint64, b *driver.MountBatch) error {
	if w.tracksWindowLoss() && w.windowLost.Load() && !isWindowDestroyBatch(b) {
		var id uint32
		if eng := w.surfaceEngine(); eng != nil {
			id = eng.SurfaceID()
		}
		return &engine.SurfaceFault{Surface: id, Op: "mount", Err: errNativeWindowLost}
	}
	driver.RetainBatchDrawings(b)
	if w.batches.PushCommit(seq, b) {
		gIdleApply(cbApply, w.handle)
	}
	return nil
}

// RequestFrame implements engine.Platform: the app waits for the next
// display frame. Called from the engine goroutine, it hops to the main
// loop, where the frame clock runs, only to start the clock: an app asking
// every frame keeps it running, and its next tick serves the frame.
func (w *window) RequestFrame() {
	w.frameWanted.Store(true)
	if !w.clockOn.Load() {
		w.post(w.startClock)
	}
}

// post runs fn on the main thread; any goroutine may call it. It reports
// whether fn was accepted; once the surface has closed its task queue, post
// returns false without running fn so callers can release native resources
// immediately.
func (w *window) post(fn func()) bool {
	w.mu.Lock()
	if w.tasksClosed {
		w.mu.Unlock()
		return false
	}
	wake := len(w.tasks) == 0
	w.tasks = append(w.tasks, fn)
	w.mu.Unlock()
	if wake {
		gIdleApply(cbRun, w.handle)
	}
	return true
}

// closeTasks closes the task queue so future post calls return false and runs
// any tasks already queued so off-thread resource cleanups are never dropped.
func (w *window) closeTasks() {
	w.mu.Lock()
	w.tasksClosed = true
	fns := w.tasks
	w.tasks = nil
	w.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// gIdleApply schedules cb(handle) on the main loop; the callback
// returns G_SOURCE_REMOVE.
func gIdleApply(cb uintptr, handle uintptr) {
	gIdleAdd(cb, handle)
}

func runCallback(data uintptr) int32 {
	if w := windowOf(data); w != nil {
		w.runTasks()
	}
	return 0
}

func applyCallback(data uintptr) int32 {
	w := windowOf(data)
	if w == nil {
		return 0
	}
	w.applyBatches()
	return 0
}

func presentPaintedCallback(clock, data uintptr) {
	w := windowOf(data)
	if w == nil || w.closing.Load() {
		return
	}
	if w.appliedSeq > w.presentedSeq {
		w.markPresented(w.appliedSeq)
	}
}

// schedulePresent connects the surface's GdkFrameClock after-paint signal so
// WaitPresented resolves once GTK finishes painting the applied commit. When
// the surface is unmapped or has no frame clock, presentation completes
// immediately so callers never block indefinitely.
func (w *window) schedulePresent() {
	if w.appliedSeq <= w.presentedSeq || w.closing.Load() || w.destroyPending {
		return
	}
	if w.surface == 0 || gtkWidgetGetMapped == nil || gtkWidgetGetFrameClock == nil || gtkWidgetGetMapped(w.surface) == 0 {
		w.markPresented(w.appliedSeq)
		return
	}
	clock := gtkWidgetGetFrameClock(w.surface)
	if clock == 0 {
		w.markPresented(w.appliedSeq)
		return
	}
	if w.presentClock != clock {
		w.presentClock = clock
		gSignalConnect(clock, "after-paint", cbPresentPainted, w.handle)
	}
	// Ensure a paint phase runs even if the commit only mutated non-visual state.
	if gtkWidgetQueueDraw != nil {
		gtkWidgetQueueDraw(w.surface)
	}
}

// applyBatches applies every mount batch currently queued for the window. A resize may call this from GTK's allocation callback while it waits for the engine's matching commit, so keep the drain re-entrancy safe.
func (w *window) applyBatches() {
	if w.applying {
		w.reapply = true
		return
	}
	w.applying = true
	w.reapply = false
	defer func() { w.applying = false }()
	done := w.measuring(true)
	for commits := w.batches.DrainCommits(); len(commits) > 0; commits = w.batches.DrainCommits() {
		for i, c := range commits {
			b := c.Batch
			if w.destroyPending {
				// Nothing follows the surface's last item.
				for ; i < len(commits); i++ {
					driver.ReleaseBatchDrawings(commits[i].Batch)
				}
				break
			}
			if w.tracksWindowLoss() && !w.closing.Load() && w.win == 0 && !isWindowDestroyBatch(b) {
				w.windowLost.Store(true)
				for ; i < len(commits); i++ {
					driver.ReleaseBatchDrawings(commits[i].Batch)
				}
				done()
				if eng := w.surfaceEngine(); eng != nil {
					eng.ReportSurfaceError(&engine.SurfaceFault{Surface: eng.SurfaceID(), Op: "mount", Err: errNativeWindowLost})
				}
				return
			}
			if w.hud != nil && !b.Sent.IsZero() {
				w.hud.monitor.RecordLatency(time.Since(b.Sent))
			}
			driver.Apply(b, w.apply)
			w.markApplied(c.Seq)
		}
		if !w.reapply || w.destroyPending {
			break
		}
		w.reapply = false
	}
	// Overlays shown, moved or gone past the window: their popups follow.
	w.syncPopups()
	done()
	w.queueTrayDraw()
	w.schedulePresent()
}

func closeRequestCallback(win uintptr, data uintptr) int32 {
	if w := windowOf(data); w != nil {
		w.requestClose()
	}
	return 1
}

// runTasks runs what other goroutines posted, in order.
func (w *window) runTasks() {
	w.mu.Lock()
	fns := w.tasks
	w.tasks = nil
	w.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// chromeItem applies an item of the window's own: its title, a window
// command or the menu bar.
func (w *window) chromeItem(it *driver.MountItem) {
	switch it.Kind {
	case driver.ItemTitle:
		gtkWindowSetTitle(w.win, cstr(it.Value))
	case driver.ItemWindow:
		if it.Window() != nil {
			w.windowCommand(it.Window())
		}
	case driver.ItemMenu:
		w.setMenu(it.Menu())
	}
}

// close ends the app: the engine stops, and the main loop returns.
func (w *window) close() { w.shutdown(false) }

func (w *window) shutdown(forced bool) {
	if w.closing.Load() {
		return
	}
	w.closePopups()
	w.closing.Store(true)
	w.cancelPinchTimeout()
	if g := gpus.Load(); g != nil {
		g.closeAll(w)
	}
	w.clearWaylandParent()
	w.restoreMenuFocus()
	w.shieldScroll.reset()
	if forced {
		w.closeEngine(true)
		engine.SyncStorage()
	}
	w.unwatchSession()
	w.login.close()
	if w.opener != nil && w.opener.login != nil {
		w.opener.login.ownerClosed(w)
	}
	if w.watchingTimeZone {
		w.watchingTimeZone = false
		releaseTimeZoneWatcher()
	}
	if fn, ok := linuxAudioClose.Get(); ok {
		fn(w)
	}
	if fn, ok := linuxSensorClose.Get(); ok {
		fn(w)
	}
	if fn, ok := linuxDiscoveryClose.Get(); ok {
		fn(w)
	}
	if fn, ok := linuxPointerRelease.Get(); ok {
		fn(w, false)
	}
	unregisterLiveWindow(w)
	w.watchMonitorSurface(0)
	if fn, ok := linuxCanvasClose.Get(); ok {
		fn(w)
	}
	w.closeHotKeys()
	w.stopPointerWatch()

	if fn, ok := linuxFilePickerClose.Get(); ok {
		fn(w)
	}
	if fn, ok := linuxQuickLookClose.Get(); ok {
		fn(w)
	}

	if fn, ok := linuxPermissionClose.Get(); ok {
		fn(w)
	}
	if fn, ok := linuxCameraClose.Get(); ok {
		fn(w)
	}
	if w.primary {
		// The app ends with this window: every hold goes, sent before the main loop returns.
		if fn, ok := linuxAwakeEnd.Get(); ok {
			fn(awakeEndTimeout)
		}
		if fn, ok := linuxNotificationsStop.Get(); ok {
			fn()
		}
	} else {
		if fn, ok := linuxAwakeReleaseAll.Get(); ok {
			fn(w)
		}
	}
	if fn, ok := linuxAuthClose.Get(); ok {
		fn(w)
	}
	w.visible = false
	if fn, ok := linuxTrayRemoveAll.Get(); ok {
		fn(w)
	}
	w.closeDockMenu()
	if w.ticking {
		gtkWidgetRemoveTickCallback(w.surface, w.tickID)
		gSourceRemove(w.watchID)
		w.tickID, w.watchID = 0, 0
		w.ticking = false
		stopYielding()
	}
	if !forced && w.engine != nil {
		w.closeEngine(false)
	}
	w.closeText()
	drainPangoWork(false)
	w.stopPerf()
	if w.primary && gMainContextWakeup != nil {
		gMainContextWakeup(0)
	}
}

// destroy ends an opened surface once its tree is gone (WindowDestroy): its views, its window and the handle its callbacks find it by go with it.
func (w *window) destroy() {
	w.showFirst.cancel()
	if w.testID != 0 {
		delete(w.opts.test.windows, w.testID)
	}
	if w.primary || w.embedded || w.win == 0 {
		return
	}
	w.close()
	w.releaseSurface()
}

// requestDestroy carries out WindowDestroy: at once, or, while GTK allocates the surface and a resize drains its batches, from the main loop after the allocation returns, as destroying the window would free the surface under GTK's own call. A destroy already pending is not posted again, and one whose window went first (stop) finds no handle to run on.
func (w *window) requestDestroy() {
	if w.allocating == 0 {
		w.destroy()
		return
	}
	if !w.destroyPending {
		w.destroyPending = true
		w.post(w.destroy)
	}
}

// releaseSurface releases a stopped surface's tree, process-wide registrations and native references. An embedded surface leaves its parent widget and the host's window to the host.
func (w *window) releaseSurface() {
	if w.releasing {
		return
	}
	w.releasing = true
	w.closing.Store(true)
	w.stopMemoryPressure()
	w.cancelPinchTimeout()
	// The views still leaving are in w.layouts alone, and the tick that would bury them stopped with the surface.
	for _, v := range w.layouts {
		if v.dying {
			w.bury(v)
		}
	}
	clear(w.layouts)
	w.layouts = nil
	w.clearMenuBar()
	for _, v := range w.views {
		if v != nil {
			w.delete(v)
		}
	}
	w.clearBackdrops()
	w.destroyOwnedWindows()
	if len(w.settingsHandlers) > 0 {
		if settings := gtkSettingsGetDefault(); settings != 0 {
			for _, id := range w.settingsHandlers {
				gSignalHandlerDisconnect(settings, id)
			}
		}
		w.settingsHandlers = nil
	}
	w.removeMaterial()
	w.removeTitleBarColor()
	w.caption.icons.release()
	w.releaseTitlebars()
	if w.contrastHandler != 0 {
		gSignalHandlerDisconnect(gnomeA11ySettingsForWatch(), w.contrastHandler)
		w.contrastHandler = 0
	}
	if w.wmLayoutHandler != 0 {
		gSignalHandlerDisconnect(gnomeWMLayoutSettingsForWatch(), w.wmLayoutHandler)
		w.wmLayoutHandler = 0
	}
	if w.compositedHandler != 0 {
		gSignalHandlerDisconnect(gdkDisplayGetDefault(), w.compositedHandler)
		w.compositedHandler = 0
	}
	if fn, ok := linuxCustomCursorClose.Get(); ok {
		fn(w)
	}
	w.releaseRasterCache()
	w.closeText()
	drainPangoWork(false)
	w.releaseTextContextsLocked()
	// Drain queued tasks under w.closing == true before removing the handle so
	// pending resource cleanups run and subsequent w.post calls return false.
	w.closeTasks()
	if w.win != 0 {
		gtkWindowDestroy(w.win)
	}
	if w.surface != 0 {
		forgetWidget(w.surface)
		gObjectUnref(w.surface)
	}
	w.win, w.surface = 0, 0
	windowHandles.Delete(w.handle)
	updateAppSurface()
}

func (w *window) view(id driver.NodeID) *view {
	if id > 0 && int(id) < len(w.views) {
		return w.views[id]
	}
	return nil
}

// apply applies one commit's items.
func (w *window) apply(b *driver.MountBatch) {
	w.devGeometry.Begin(b.GeometryVersion)
	defer func() { w.devGeometry.End(); w.reportGeometry() }()
	w.batch++
	var rescroll, loads, labels, removed []*view
	var focusSingles, focusSubtrees []*view
	var focusTreeDirty, pointerTargetsDirty, cursorDirty, inputRegionDirty bool
	type focusChange struct {
		v     *view
		focus bool
	}
	var focus []focusChange
	var selections map[*view]bool
	lb := w.newLayoutBatch(b)
	w.prepareRoles(b)
	for i := range b.Items {
		it := &b.Items[i]
		switch it.Kind {
		case driver.ItemCreate:
			w.create(it.ID, it.View)
			if lb != nil {
				lb.created[it.ID] = true
			}
			continue
		case driver.ItemPointerLock:
			if fn, ok := linuxPointerLocks.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemAnimation:
			w.animations(it.Animation())
			continue
		case driver.ItemAlert:
			if fn, ok := linuxAlerts.Get(); ok {
				fn(w, it.Alert())
			}
			continue
		case driver.ItemDismissKeyboard:
			focus = append(focus, focusChange{})
			continue
		case driver.ItemBlockNative:
			w.blockNative = it.ID != 0
			continue
		case driver.ItemSetClipboard:
			w.writeClipboardText(it.Value, it.On)
			continue
		case driver.ItemClearClipboard:
			w.clearClipboard(it.Value)
			continue
		case driver.ItemClearTextSelection:
			w.clearSelection()
			continue
		case driver.ItemReadClipboard:
			w.readClipboard(it)
			continue
		case driver.ItemDiskSpace:
			if fn, ok := linuxDiskSpaces.Get(); ok {
				fn(w, it.Value, it.Count)
			}
			continue
		case driver.ItemSetClipboardImage:
			if fn, ok := linuxClipboardImages.Get(); ok {
				if data, ok := it.Data().([]byte); ok {
					fn(data)
				}
			}
			continue
		case driver.ItemSetClipboardFiles:
			paths, _ := it.Data().([]string)
			err := setClipboardFiles(paths)
			if it.Count != 0 {
				w.engine.Dispatch(driver.Event{Kind: driver.EventClipboard, Count: it.Count, Data: driver.ClipboardResult{Err: err}})
			}
			continue
		case driver.ItemOpenURL:
			w.openURL(it.Value, it.Count)
			continue
		case driver.ItemSensor:
			if fn, ok := linuxSensors.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemBiometricAvailability, driver.ItemBiometricAuthenticate:
			w.engine.Dispatch(driver.NoBiometric(it))
			continue
		case driver.ItemAuthSession:
			if fn, ok := linuxAuthSessions.Get(); ok {
				fn(w, it.Count, *it.Auth())
			}
			continue
		case driver.ItemSpeak:
			if fn, ok := linuxSpeaks.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemAudio:
			if fn, ok := linuxAudios.Get(); ok {
				fn(w, it.Count, it.Audio())
			}
			continue
		case driver.ItemDiscovery:
			if fn, ok := linuxDiscoveries.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemWebCookies:
			if wh := webViews.Load(); wh != nil {
				wh.cookies(w, it.Count, *it.Cookies())
			}
			continue
		case driver.ItemNotificationPermission, driver.ItemShowNotification, driver.ItemCloseNotification, driver.ItemBadge, driver.ItemTaskProgress:
			if fn, ok := linuxNotifications.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemHotKeys:
			w.applyHotKeys(it.Keys())
			continue
		case driver.ItemPermission:
			if fn, ok := linuxPermissions.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemKeepAwake:
			if it.Awake() != nil {
				if fn, ok := linuxAwakeKeep.Get(); ok {
					fn(w, it.Count, *it.Awake())
				}
			}
			continue
		case driver.ItemReleaseAwake:
			if fn, ok := linuxAwakeRelease.Get(); ok {
				fn(w, it.Count)
			}
			continue
		case driver.ItemReleaseOffscreen:
			if fn, ok := linuxReleaseOffscreens.Get(); ok {
				fn(w, it.OffscreenID)
			}
			continue
		case driver.ItemCheckForUpdates:
			w.checkForUpdates(it.Count, updates.RequestOf(it))
			continue
		case driver.ItemInstallPackage:
			w.installPackage(it.Count, it.Open().Path)
			continue
		case driver.ItemPickImages, driver.ItemPickFiles, driver.ItemPickDirectories,
			driver.ItemOpenDirectory, driver.ItemPickScreenColor, driver.ItemOpenFile,
			driver.ItemRevealFile, driver.ItemTrashFile, driver.ItemShare, driver.ItemSaveFile:
			if fn, ok := linuxFilePickers.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemScanCode, driver.ItemTakePhoto:
			if fn, ok := linuxCameras.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemReleaseDirectory:
			w.engine.Dispatch(driver.Event{Kind: driver.EventFiles, Count: it.Count})
			continue
		case driver.ItemQuickLook:
			if fn, ok := linuxQuickLooks.Get(); ok {
				fn(w, it.QuickLook())
			}
			continue
		case driver.ItemCapture:
			if fn, ok := linuxCaptures.Get(); ok {
				fn(w, it.ID, it.Count)
			}
			continue
		case driver.ItemRenderDrawing:
			if fn, ok := linuxRenderDrawings.Get(); ok {
				fn(w, it.Count, it.RenderDrawing())
			} else {
				w.engine.Dispatch(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoDrawingRenderer})
			}
			continue
		case driver.ItemRequestReview:
			// Linux has no in-app store review prompt.
			continue
		case driver.ItemSavePreflightAnswer:
			w.saves.Answer(*it)
			continue
		case driver.ItemPopupMenu:
			w.popupMenu(it.Menu(), it.Point, it.Count)
			continue
		case driver.ItemDockMenu:
			w.setDockMenu(it.Menu())
			continue
		case driver.ItemRecentFile:
			w.recentFile(it.Value, it.On)
			continue
		case driver.ItemTray:
			if fn, ok := linuxTrayApply.Get(); ok {
				fn(w, *it.Tray())
			}
			continue
		case driver.ItemTrayMenu:
			tr := (*linuxTray)(nil)
			if it.Tray() != nil {
				tr = w.trays[it.Tray().ID]
			}
			if tr == nil || tr.menuID == 0 {
				// A host without a DBus menu closes this request here.
				w.engine.Dispatch(driver.Event{Kind: driver.EventMenuClosed, Count: it.Count})
				continue
			}
			if fn, ok := linuxTrayMenu.Get(); ok {
				fn(w, tr, it.Menu(), it.Count)
			}
			continue
		case driver.ItemCursorPoint:
			p, ok := cursorPoint()
			w.engine.Dispatch(driver.Event{Kind: driver.EventCursorPoint, Count: it.Count, Point: p, Finished: ok})
			continue
		case driver.ItemIdleTime:
			w.idleTimeItem(it.Count)
			continue
		case driver.ItemWatchPointer:
			w.setPointerWatch(it.On)
			continue
		case driver.ItemLaunchAtLogin, driver.ItemSetLaunchAtLogin:
			w.launchAtLoginItem(it)
			continue
		case driver.ItemOpenSurface:
			if it.Surface() != nil {
				w.openSurface(*it.Surface())
			}
			continue
		case driver.ItemAppearance:
			// The settings are the process's, which a host's widget
			// leaves to the host: its controls follow in its scope.
			if w.embedded {
				w.forced = it.Appearance
				w.scopeAppearance(w.shownAppearance())
			} else {
				w.setAppearance(it.Appearance)
			}
			continue
		case driver.ItemDirection:
			w.setDirection(it.RTL)
			// An embedding host owns its process locale.
			if !w.embedded {
				forced := ""
				if it.Forced {
					forced = it.Language
				}
				setForcedLanguage(forced)
			}
			if it.Language != w.language {
				w.language = it.Language
				if !w.embedded {
					w.showMenuBar()
				}
			}
			continue
		case driver.ItemQuit:
			w.finishQuit()
			continue
		case driver.ItemQuitResponse:
			if it.On {
				w.finishQuit()
			}
			continue
		case driver.ItemImageInfo:
			if fn, ok := linuxImageSizes.Get(); ok {
				fn(w, it)
			}
			continue
		case driver.ItemKeepImage:
			if fn, ok := linuxCanvasKeep.Get(); ok {
				fn(w, it.Value)
			}
			continue
		case driver.ItemReleaseImage:
			if fn, ok := linuxCanvasRelease.Get(); ok {
				fn(w, it.Value)
			}
			continue
		case driver.ItemImageCacheLimit:
			if fn, ok := linuxCanvasLimit.Get(); ok {
				fn(w, it.Bytes)
			}
			continue
		case driver.ItemTrimMemory:
			imageload.Trim()
			w.releaseRasterCache()
			if fn, ok := linuxCanvasTrim.Get(); ok {
				fn(w)
			}
			continue
		case driver.ItemKeymap:
			started := it.HeldKeys && !w.heldKeys
			w.setKeymap(it.Keys())
			w.heldKeys, w.heldMouse = it.HeldKeys, it.HeldMouseButtons
			if started {
				w.updateEnvironment()
			}
			continue
		case driver.ItemTitle, driver.ItemWindow, driver.ItemMenu:
			if it.Kind == driver.ItemWindow && it.Window() != nil && it.Window().Action == driver.WindowDestroy {
				// Nothing follows the surface's last item.
				w.requestDestroy()
				return
			}
			// An embedding host owns its window and menus.
			if !w.embedded {
				w.chromeItem(it)
			}
			continue
		case driver.ItemAnnounce:
			w.announce(it.Value, false)
			continue
		case driver.ItemInputSource:
			setInputSource(it.Value)
			continue
		case driver.ItemAccessibilityLabel:
			if v := w.view(it.ID); v != nil {
				v.props.Label = it.Value
				w.accessChanged(v)
			}
			continue
		case driver.ItemAccessibilityFocus:
			if v := w.view(it.ID); v != nil && v.widget != 0 {
				if it.Value != "" {
					w.focusCanvasPart(v, it.Value)
				} else {
					w.focusedPartCanvas, w.focusedPartID = nil, ""
					w.focusView(v)
				}
			}
			continue
		case driver.ItemStatusBar, driver.ItemBackUnhandled, driver.ItemBackPreview, driver.ItemHistory:
			// No status bar; Escape is back.
			continue
		}
		v := w.view(it.ID)
		if v == nil {
			if it.Kind == driver.ItemCanvas {
				it.Drawing.Release()
			}
			continue
		}
		switch it.Kind {
		case driver.ItemInsert:
			if p := w.view(it.Parent); p != nil {
				v.detach()
				at := len(p.children)
				before := w.view(it.Before)
				if before != nil {
					if j := slices.Index(p.children, before); j >= 0 {
						at = j
					} else {
						before = nil
					}
				}
				p.children = slices.Insert(p.children, at, v)
				v.parent = p
				w.insertWidget(p, v, before)
				w.inserted(v, p, lb)
				if v.kind == driver.KindModal || w.modalCount > 0 {
					focusTreeDirty = true
				} else {
					focusSubtrees = append(focusSubtrees, v)
				}
				pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
				if v.kind == driver.KindModal && !v.presented {
					v.presented = true
					w.present(v)
				}
			}
		case driver.ItemRemove:
			v.detach()
			w.unparentWidget(v.widget)
			v.allocated = false
			removed = append(removed, v)
			if v.kind == driver.KindModal || w.modalCount > 0 {
				focusTreeDirty = true
			}
			pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
		case driver.ItemDelete:
			w.animator.Forget(v.id)
			isModal := v.kind == driver.KindModal
			id := v.id
			switch {
			case v.parent != nil && v.parent.dying:
				w.retireInner(v)
			case w.retiring(v, lb):
				w.retire(v, lb)
			default:
				w.delete(v)
			}
			if isModal || w.modalCount > 0 {
				focusTreeDirty = true
			}
			pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
			if isModal && w.engine != nil {
				w.engine.Dispatch(driver.Event{Kind: driver.EventModalDismissed, ID: id})
			}
		case driver.ItemOverflow:
			v.overflow, v.transformedKids = it.Frame, it.Transformed
			pointerTargetsDirty = true
		case driver.ItemMatch:
			w.match(v, w.view(it.Before), lb)
			pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
		case driver.ItemFrame:
			oldFrame := v.shownFrame()
			w.framed(v, it, lb)
			newFrame := v.shownFrame()
			resized := newFrame.Size != oldFrame.Size
			inv := classifyFrameInvalidation(oldFrame, newFrame)
			w.invalidate(v, inv)
			if resized && v.widget != 0 {
				w.queueAllocate(v.widget)
			}
			if inv != invalidateNone {
				pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
			}
			if v.kind == driver.KindScroll && resized {
				rescroll = append(rescroll, v)
			}
		case driver.ItemViewStyle:
			oldStyle := v.style
			hadTransition := v.transition != nil
			w.setStyle(v, it.ViewStyle)
			if v.style.Hidden != oldStyle.Hidden {
				w.accessChanged(v)
				w.showWidget(v)
				if v.kind == driver.KindModal || w.modalCount > 0 {
					focusTreeDirty = true
				} else {
					focusSubtrees = append(focusSubtrees, v)
				}
				pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
			}
			inv, allocSelf := classifyStyleInvalidation(&oldStyle, &v.style, hadTransition, v.transition != nil)
			w.invalidate(v, inv)
			if allocSelf && v.widget != 0 {
				w.queueAllocate(v.widget)
			}
			if v.style.Transform.RasterScale() != oldStyle.Transform.RasterScale() {
				w.redrawCanvasesUnder(v)
			}
			if v.style.Cursor != oldStyle.Cursor || v.style.CursorImage != oldStyle.CursorImage {
				cursorDirty = true
			}
			if v.style.Opacity != oldStyle.Opacity || v.style.Transform != oldStyle.Transform ||
				v.style.Origin != oldStyle.Origin || v.style.OriginZ != oldStyle.OriginZ {
				pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
			}
			if v.style.Background != oldStyle.Background {
				inputRegionDirty = true
				if v.id == w.root && w.surface != 0 {
					gtkWidgetQueueDraw(w.surface)
				}
			}
			if v.entry != 0 && v.style != oldStyle {
				w.styleEntry(v)
			}
			if wh := webViews.Load(); wh != nil && v.style.Background != oldStyle.Background {
				wh.background(w, v)
			}
			if v.kind == driver.KindImage && v.style.TintColor != oldStyle.TintColor {
				w.playImage(v) // again once it is no longer tinted
			}
		case driver.ItemText:
			if v.text != nil {
				v.text.Release()
			}
			v.text = it.Text.Layout
			v.content = it.Text.Content
			v.plain, v.spans = it.Text.Text, it.Text.Spans
			w.accessChanged(v)
			w.changed(v)
			if driver.HasSpanCursor(v.spans) || v.selects() || w.cursorText == v {
				cursorDirty = true
			}
		case driver.ItemInput:
			w.configure(v, it.Input())
			focusSingles = append(focusSingles, v)
		case driver.ItemInputValue:
			w.setValue(v, it.Value, it.Count)
		case driver.ItemSelection:
			w.selectRange(v, it.Selection)
			if selections == nil {
				selections = make(map[*view]bool)
			}
			selections[v] = true
		case driver.ItemEvents:
			oldEvents := v.events
			oldStop := v.focusStopSelf()
			oldHover := hover.Follows(v.events)
			w.setEvents(v, it.Events)
			w.accessChanged(v)
			if v.focusStopSelf() != oldStop {
				focusSingles = append(focusSingles, v)
			}
			if hover.Follows(v.events) != oldHover {
				pointerTargetsDirty = true
			}
			if (oldEvents^v.events)&(1<<driver.EventPress|1<<driver.EventLongPress|1<<driver.EventPressDown|1<<driver.EventPan) != 0 {
				cursorDirty = true
			}
			inputRegionDirty = true
		case driver.ItemViewProps:
			if it.ViewProps != nil {
				oldStop := v.focusStopSelf()
				oldPE := v.props.PointerEvents
				oldDrag := v.props.WindowDrag
				oldSel := v.props.Selectable
				oldArea := v.props.SelectionArea
				if v.props.LabelledBy != it.ViewProps.LabelledBy {
					labels = append(labels, v)
				}
				v.props = *it.ViewProps
				if v.props.Disabled && w.drop.over == v {
					w.setDropOver(nil)
				}
				w.accessChanged(v)
				if v.focusStopSelf() != oldStop {
					focusSingles = append(focusSingles, v)
				}
				if v.props.PointerEvents != oldPE {
					pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
				}
				if v.props.Selectable != oldSel || v.props.SelectionArea != oldArea {
					cursorDirty = true
				}
				if v.props.WindowDrag != oldDrag {
					inputRegionDirty = true
				}
			}
		case driver.ItemScrollConfig:
			oldCfg := v.scroll
			old, inset := scrollbar.RestInset(&v.scroll, v.refreshing), scrollbar.RestInset(it.Scroll(), v.refreshing)
			to := v.offset
			if old != inset {
				to = scrollbar.KeepStart(old, inset, to)
			}
			v.scroll = *it.Scroll()
			if v.scroll.VirtualTotal != oldCfg.VirtualTotal || v.scroll.VirtualOrigin != oldCfg.VirtualOrigin {
				w.changed(v)
			}
			w.configureScrollZoom(v, &oldCfg)
			if to != v.offset {
				w.moveOffset(v, to)
			}
			w.refreshChanged(v)
			rescroll = append(rescroll, v) // insets change the offsets
		case driver.ItemScrollContent:
			v.size = it.Size
			w.changed(v)
			rescroll = append(rescroll, v)
		case driver.ItemFocus, driver.ItemBlur:
			focus = append(focus, focusChange{v, it.Kind == driver.ItemFocus})
		case driver.ItemImage:
			if fn, ok := linuxImages.Get(); ok && fn(w, v, it.Image()) {
				loads = append(loads, v)
			}
			w.changed(v)
		case driver.ItemModal:
			// A modal is a view: it shows without a separate window, and
			// comes in as it is first inserted (present).
			v.modal = it.Modal().Animation
		case driver.ItemCanvas:
			if ch := canvases.Load(); ch != nil {
				ch.setCanvas(w, v, it.Drawing)
			} else {
				it.Drawing.Release()
			}
		case driver.ItemShader:
			if sh := shaders.Load(); sh != nil {
				if v.kind == driver.KindShader && it.Shader() != nil && it.Shader().Role == driver.ShaderFill {
					sh.setShader(w, v, it.Shader())
				} else {
					sh.setEffect(w, v, it.Shader())
				}
			}
		case driver.ItemShaderTransition:
			if sh := shaders.Load(); sh != nil {
				sh.startTransition(w, v)
			}
		case driver.ItemShaderInput:
			if v.fx != nil {
				if sh := shaders.Load(); sh != nil {
					sh.redrawEffect(w, v)
				}
			}
		case driver.ItemGPU:
			if it.GPU() != nil {
				if g := gpus.Load(); g != nil {
					g.set(w, v, *it.GPU())
				}
			}
		case driver.ItemWeb:
			if wh := webViews.Load(); wh != nil {
				wh.configure(w, v, it.Web())
			}
		case driver.ItemWebCommand:
			data := it.Data()
			if it.WebCommand == driver.WebSnapshotPage {
				opts, _ := it.Data().(*driver.WebSnapshot)
				data = &webSnapshotRequest{count: it.Count, opts: opts}
			}
			if wh := webViews.Load(); wh != nil {
				wh.command(w, v, it.WebCommand, it.Value, data)
			}
		case driver.ItemVideo:
			if vh := videos.Load(); vh != nil {
				vh.configure(w, v, it.Video())
			}
		case driver.ItemVideoSeek:
			if vh := videos.Load(); vh != nil {
				vh.seek(v, it.Time)
			}
		case driver.ItemNative:
			if nh := natives.Load(); nh != nil {
				nh.configure(w, v, it.Native())
			}
		case driver.ItemNativeCommand:
			if nh := natives.Load(); nh != nil {
				nh.command(v, it.Value, it.Data())
			}
		case driver.ItemScrollBy:
			v.applied++
			w.scrollBy(v, it.Point)
			pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
		case driver.ItemStickyCells:
			w.setSticky(v, it.Sticky())
			pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
		case driver.ItemScrollTo:
			if v.kind == driver.KindInput {
				w.scrollInputTo(v, it.Point)
				break
			}
			v.applied++
			w.stopWheelGlide()
			w.interruptScroll(v)
			if it.Animated {
				w.scrollAnimated(v, it.Point)
			} else {
				w.scrollTo(v, it.Point)
			}
			pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
		case driver.ItemZoomTo:
			w.zoomTo(v, it.Zoom(), it.Animated)
			pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
		}
	}
	oldRoot := w.view(w.root)
	w.setRoot(b.Root)
	if oldRoot != w.view(w.root) {
		if oldRoot != nil {
			removed = append(removed, oldRoot)
		}
		if sh := shaders.Load(); sh != nil {
			sh.staleEffects(w)
		}
		focusTreeDirty = true
		pointerTargetsDirty, cursorDirty, inputRegionDirty = true, true, true
	}
	for _, v := range labels {
		w.updateLabelRelation(v)
	}
	// Bindings change with the batch, and its views exist now.
	w.showAnimated()
	w.updateDropTarget()
	for _, v := range rescroll {
		// Late commits retain the refresh room even after its animation ends.
		if !v.deleted {
			if to := v.clampOffset(v.offset, v.refreshing); to != v.offset {
				w.moveOffset(v, to)
			}
			// A glide stops or bounces at the content's new edges.
			if m := v.glide; m != nil {
				m.Fit(&v.scroll, v.frame.Size, v.size, v.refreshing, time.Now())
			}
		}
	}
	for _, v := range loads {
		if !v.deleted {
			w.load(v, &v.placeholder, false)
			w.load(v, &v.source, true)
		}
	}
	if focusTreeDirty || len(focusSingles) > 0 || len(focusSubtrees) > 0 || len(removed) > 0 || len(focus) > 0 {
		if focusTreeDirty {
			w.invalidateFocusScope()
			w.coverFocus()
			w.syncFocusable(removed)
		} else {
			w.coverFocus()
			w.syncFocusableIncremental(removed, focusSingles, focusSubtrees)
		}
		for _, f := range focus {
			switch {
			case f.v == nil:
				if w.focusedView() != nil {
					w.focusEntry(nil)
				}
			case f.v.deleted:
			case f.focus:
				w.focusCommand(f.v, selections[f.v])
			default:
				if w.focusedView() == f.v {
					w.focusEntry(nil)
				}
			}
		}
		w.checkFocus()
	}
	// Views that moved, appeared or went under a still pointer.
	if pointerTargetsDirty {
		w.hoverViews()
	}
	if cursorDirty {
		w.updatePointerCursor()
	}
	w.refreshSelection()
	if inputRegionDirty && w.input.mode != driver.WindowPointerAuto && w.surface != 0 {
		gtkWidgetQueueDraw(w.surface)
	}
	if w.showFirst.consume(w.closing.Load()) {
		w.presentFirst()
	}
}

// presentFirst shows an opened window or panel once its first mount batch has been applied, so GTK maps it with its title, menu bar and views in place.
func (w *window) presentFirst() {
	if w.win == 0 {
		return
	}
	if w.kind == driver.SurfacePanel {
		w.showPanel(w.anchorBounds, w.panelSide, w.panelAlign)
		return
	}
	w.visible = true
	gtkWidgetSetVisible(w.win, 1)
	gtkWindowPresent(w.win)
}

func (w *window) create(id driver.NodeID, kind driver.ViewKind) {
	for len(w.views) <= int(id) {
		w.views = append(w.views, nil)
	}
	// A new view has the default style and no props or events: the core
	// sends them only when they differ.
	v := &view{win: w, id: id, kind: kind, style: driver.DefaultViewStyle, born: w.batch}
	v.widget = w.newViewWidget(v)
	w.views[id] = v
	if kind == driver.KindModal {
		w.modalCount++
	}
}

// setRoot makes the view id the surface's child.
func (w *window) setRoot(id driver.NodeID) {
	changed := w.root != id
	if old := w.view(w.root); old != nil && changed && old.widget != 0 && gtkWidgetGetParent(old.widget) == w.surface {
		w.unparentWidget(old.widget)
		old.allocated = false
	}
	w.root = id
	if root := w.view(id); root != nil && root.widget != 0 && gtkWidgetGetParent(root.widget) != w.surface {
		if gtkWidgetGetParent(root.widget) != 0 {
			gtkWidgetUnparent(root.widget)
		}
		gtkWidgetSetParent(root.widget, w.surface)
		w.queueAllocate(w.surface)
		changed = true
	}
	if changed {
		gtkWidgetQueueDraw(w.surface)
	}
}

// delete drops v and its subtree. The engine deletes the children too,
// so they are detached but their own items release what they hold.
func (w *window) delete(v *view) {
	if !v.deleted && v.kind == driver.KindModal {
		w.modalCount--
	}
	if sh := shaders.Load(); sh != nil {
		sh.release(w, v)
	}
	w.releaseBackdrop(v)
	w.forgetDestination(v)
	w.hovered.Forget(v.id)
	if w.cursorText == v {
		w.cursorText = nil
	}
	if w.cursorEdge == v {
		w.cursorEdge = nil
	}
	if w.wheeled == v {
		if v.glide == w.wheelMotion {
			w.wheelMotion = nil
		}
		w.wheeled = nil
	}
	if w.wheelTaker == v {
		w.wheelTaker = nil
	}
	v.detach()
	for _, c := range v.children {
		c.parent = nil
	}
	v.children = nil
	if v.text != nil {
		v.text.Release()
		v.text = nil
	}
	v.drawing.Release()
	v.drawing = nil
	w.releaseEditor(v)
	if wh := webViews.Load(); wh != nil {
		wh.close(w, v)
	}
	if vh := videos.Load(); vh != nil {
		vh.close(w, v)
	}
	if nh := natives.Load(); nh != nil {
		nh.closeView(w, v)
	}
	if g := gpus.Load(); g != nil && v.gpu != nil {
		g.close(w, v)
	}
	v.source.reset(driver.ImageSource{})
	v.placeholder.reset(driver.ImageSource{})
	w.dropWidget(v)
	if w.focusedPartCanvas == v {
		w.focusedPartCanvas, w.focusedPartID = nil, ""
	}
	if ch := canvases.Load(); ch != nil {
		ch.releaseView(v)
	}
	v.deleted, v.dying, v.layout, v.animated = true, false, nil, nil
	if w.views[v.id] == v {
		w.views[v.id] = nil
	}
}

// windowCommand carries out a Window item.
func (w *window) windowCommand(c *driver.WindowCommand) {
	if w.primary && w.opts.PlatformMain {
		if w.opts.Hidden {
			return
		}
		if c.Action == driver.WindowClose {
			// Like the close button, this can be canceled, including before first show.
			w.requestClose()
			return
		}
	}
	w.showFirst.command(c.Action)
	switch c.Action {
	case driver.WindowRetireMain:
		w.showFirst.cancel()
		w.opts.Hidden, w.visible = true, false
		gtkWidgetSetVisible(w.win, 0)
		activityCallback(0, 0, 0)
		w.updateEnvironment()
	case driver.WindowSetTitleBar:
		w.chrome.titleBar = c.TitleBar
		w.chrome.height = c.Height
		w.caption.hover, w.caption.pressed = caption.None, caption.None
		w.applyDecorations()
		w.showMenuBar()
		w.applyTitleBarColor()
		w.updateEnvironment()
		w.updatePointerCursor()
	case driver.WindowSetBackground:
		if c.Color != w.chrome.background {
			w.chrome.background = c.Color
			w.applyTitleBarColor()
		}
	case driver.WindowMinimize:
		w.minimize()
	case driver.WindowToggleMaximize:
		w.toggleMaximize()
	case driver.WindowSetMaximized:
		w.setMaximized(c.On)
	case driver.WindowToggleFullScreen:
		w.toggleFullScreen()
	case driver.WindowSetFullScreen:
		w.setFullScreen(c.On, c.DisplayID)
	case driver.WindowClose:
		if w.primary || w.embedded {
			w.close()
		} else if !w.closing.Load() {
			// As the title bar's close button does; GTK's own close does nothing for a window never shown.
			w.engine.Dispatch(driver.Event{Kind: driver.EventWindowClose})
		}
	case driver.WindowShow:
		w.focused = false
		if w.kind == driver.SurfacePanel {
			w.showPanel(c.AnchorBounds, c.Placement, c.Align)
			break
		}
		w.visible = true
		if !w.parentVisible() {
			break
		}
		gtkWidgetSetVisible(w.win, 1)
		gtkWindowPresent(w.win)
	case driver.WindowHide:
		w.visible = false
		gtkWidgetSetVisible(w.win, 0)
		// GTK may leave the hidden window's is-active set, so its focus loss is not notified: read every window's focus again now.
		activityCallback(0, 0, 0)
	case driver.WindowSetFrame:
		w.setFrame(c.Frame)
	case driver.WindowOrderFront:
		w.focused = false
		if w.kind == driver.SurfacePanel {
			w.showPanel(w.anchorBounds, w.panelSide, w.panelAlign)
			break
		}
		w.visible = true
		if w.parentVisible() {
			gtkWindowPresent(w.win)
		}
	case driver.WindowFitSize:
		if w.kind == driver.SurfacePanel {
			w.fitPanel(c.Frame.Width, c.Frame.Height)
		}
	case driver.WindowSetAnchor:
		if w.kind == driver.SurfacePanel {
			w.anchorBounds, w.panelSide, w.panelAlign = c.AnchorBounds, c.Placement, c.Align
			if c.Placement != driver.WindowPlaceDefault {
				w.panelFramed = false
			}
			if w.visible && w.panelSide != driver.WindowPlaceDefault && !w.placePanel() {
				w.placementFailed()
			}
		}
	case driver.WindowSetMenuBar:
		w.chrome.menuBar, w.chrome.revealed = c.MenuBar, false
		w.showMenuBar()
	case driver.WindowSetControls:
		w.setControls(c.Controls)
	case driver.WindowSetMaterial:
		if w.kind == driver.SurfaceWindow {
			w.setMaterial(c.Material)
		}
	case driver.WindowSetConstraints:
		w.setConstraints(c.Constraints)
	case driver.WindowSetPointerEvents:
		w.setPointerEvents(c.PointerEvents)
	case driver.WindowSetTransparent:
		if w.kind == driver.SurfaceWindow {
			w.setTransparent(c.On)
		}
	case driver.WindowSetShadow:
		if w.kind == driver.SurfaceWindow {
			w.setShadow(c.On)
		}
	case driver.WindowSetSkipTaskbar:
		if w.kind == driver.SurfaceWindow {
			w.setSkipTaskbar(c.On)
		}
	case driver.WindowSetLevel:
		w.setLevel(c.Level)
	case driver.WindowSetWorkspaces:
		w.setWorkspaces(c.Workspaces)
	case driver.WindowSetExcludedFromCapture:
		// Neither X11 nor Wayland has a hint that keeps a window out of screenshots or screen casts, so the window stays captured and the environment leaves CanExcludeFromCapture false.
	}
}

func boolInt(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

// scrollTo moves v's content to offset, clamped to its content, and
// reports the move.
func (w *window) scrollTo(v *view, offset driver.Point) bool {
	offset = v.clampOffset(offset, false)
	if offset == v.offset {
		return false
	}
	w.moveOffset(v, offset)
	return true
}

// moveOffset puts v's content at offset, unclamped, and reports it.
func (w *window) moveOffset(v *view, offset driver.Point) {
	v.offset = offset
	if v.widget != 0 {
		w.queueAllocate(v.widget)
		gtkWidgetQueueDraw(v.widget)
	}
	if sh := shaders.Load(); sh != nil && len(w.effects) > 0 {
		sh.staleEffects(w)
	}
	if w.animator.Scroll(v.id, offset) {
		w.showAnimated()
	}
	if w.animator.Pulls(v.id) && w.animator.Pull(v.id, scrollbar.Pulled(&v.scroll, offset)) {
		w.showAnimated()
	}
	w.pinSticky(v)
	// The engine sees the offset within the content and its insets, as a
	// touch pulls it past.
	w.reportScroll(driver.Event{Kind: driver.EventScroll, ID: v.id, Point: v.clampOffset(offset, false), Value: v.zoomValue(), Count: v.applied})
}

// wheel scrolls the innermost scroll view under at that can move in the
// wheel's direction. dx and dy are GTK's scroll deltas in points. A
// mouse wheel's turns ease there (wheelEase) unless the user turned
// animation effects off; a touchpad's follow the fingers.
func (w *window) wheel(at driver.Point, dx, dy float64, eased bool) {
	root := w.view(w.root)
	if root == nil {
		return
	}
	w.stopWheelGlide()
	if dy != 0 {
		hitScrolls, _ := viewsAt(root, at, func(v *view) bool {
			return v.kind == driver.KindScroll || v.kind == driver.KindInput && v.textView != 0
		}, nil)
		if n := len(hitScrolls); n > 0 && hitScrolls[n-1].kind == driver.KindInput {
			if w.wheelInput(hitScrolls[n-1], dy) {
				return
			}
		}
	}
	under := scrollsAt(root, at, nil)
	if eased && !w.motionReduced() {
		w.wheelEase(under, dx, dy)
		return
	}
	for _, v := range slices.Backward(under) {
		if v.scroll.Behavior.NoScroll {
			continue
		}
		offset := v.offset
		if v.scroll.Zooms() {
			if dx == 0 && dy == 0 {
				continue
			}
			offset.X += driver.Points(dx)
			offset.Y += driver.Points(dy)
		} else if v.scroll.Horizontal {
			if dx == 0 {
				continue
			}
			offset.X += driver.Points(dx)
		} else {
			if dy == 0 {
				continue
			}
			offset.Y += driver.Points(dy)
		}
		from := v.offset
		w.stopWheelScrolls(under, v)
		w.interruptScrollAnimation(v) // the wheel takes over
		if w.scrollTo(v, offset) {
			w.wheeled = v
			w.wheelTurned(v, v.offset.X-from.X+v.offset.Y-from.Y)
			return
		}
	}
	w.stopWheelScrolls(under, nil)
}

// background is the color behind v: its own or its nearest ancestor's.
func background(v *view) driver.Color {
	for ; v != nil; v = v.parent {
		if v.style.Background&0xff != 0 {
			return v.style.Background
		}
	}
	return driver.RGB(0xffffff)
}

// frameAt returns v's origin in the window's points.
func (w *window) frameAt(v *view) driver.Point {
	var x, y driver.Points
	for p := v; p != nil; p = p.parent {
		x += p.frame.Origin.X - p.offset.X
		y += p.frame.Origin.Y - p.offset.Y
	}
	return driver.Point{X: x, Y: y}
}

// surfaceBounds returns v's frame in the surface and whether v is in the
// root's tree.
func (w *window) surfaceBounds(v *view) (driver.Bounds, bool) {
	b, top := v.frame, v
	for p := v.parent; p != nil; p = p.parent {
		b.Origin.X += p.frame.Origin.X - p.offset.X
		b.Origin.Y += p.frame.Origin.Y - p.offset.Y
		top = p
	}
	return b, top == w.view(w.root)
}

// back reports Escape as the back event when nothing focused took it.
func (w *window) back() {
	w.engine.Dispatch(driver.Event{Kind: driver.EventBack})
}

// setKeymap replaces the app's keyboard shortcuts.
func (w *window) setKeymap(keys []driver.KeyBinding) {
	w.keys = keys
	w.keyMatcher.SetKeymap(keys)
}
