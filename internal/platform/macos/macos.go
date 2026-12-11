//go:build darwin && !ios

// Package macos is NSGo's AppKit backend: one flipped, layer-backed NSView per node, styled through its CALayer, with text the engine laid out with CoreText drawn on the main thread and images decoded off it, and an optional NSVisualEffectView material behind the window's content. Alerts are sheets of visible windows or standalone modal dialogs; Escape, Cmd-[, Option-Left and the mouse's back button go back. It calls AppKit through purego, so it builds without cgo.
package macos

import (
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/nsgo-dev/nsgo/desktop/locales"
	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/engine"
	"github.com/nsgo-dev/nsgo/internal/platform/apple"
	"github.com/nsgo-dev/nsgo/internal/platform/finger"
	"github.com/nsgo-dev/nsgo/internal/platform/imageload"
	"github.com/nsgo-dev/nsgo/internal/platform/loopback"
	"github.com/nsgo-dev/nsgo/internal/platform/objcblock"
	"github.com/nsgo-dev/nsgo/internal/platform/queue"
	"github.com/nsgo-dev/nsgo/internal/platform/scrollbar"
	"github.com/nsgo-dev/nsgo/internal/platform/unixinstance"
	"github.com/nsgo-dev/nsgo/internal/platform/updates"
	"github.com/nsgo-dev/nsgo/internal/testhost"
)

func init() {
	// AppKit runs on the process's main thread, which main starts on.
	runtime.LockOSThread()
}

// Options configure the window.
type Options struct {
	Title         string
	Width, Height driver.Points
	// Hidden opens the main window without showing it (nsgo.StartHidden).
	Hidden bool
	// Maximized opens the main window zoomed (nsgo.WindowMaximized).
	Maximized bool
	// TitleBar and TitleBarHeight open the main window with its title bar so (nsgo.WindowTitleBar).
	TitleBar       driver.TitleBarStyle
	TitleBarHeight driver.Points
	// NativeInactiveAppearance is the main window's (nsgo.WindowNativeInactiveAppearance).
	NativeInactiveAppearance bool
	// ID names the app's directories and storage (engine.AppDirs).
	ID string
	// Updates is the build's update channel and defaults.
	Updates updates.Config
	// Components are the native components Native elements name.
	Components driver.NativeComponents
	// Material is the material behind the app's views, where they draw
	// nothing opaque (nsgo.WindowMaterial).
	Material driver.WindowMaterial
	// Transparent, NoShadow and SkipTaskbar are the main window's (nsgo.WindowTransparent, nsgo.WindowNoShadow, nsgo.SkipTaskbar).
	Transparent, NoShadow, SkipTaskbar bool
	// ExcludeFromCapture keeps the main window out of captures from its first frame (nsgo.WindowExcludedFromCapture).
	ExcludeFromCapture bool
	// Frame is where the main window opens (nsgo.WindowFrame).
	Frame driver.WindowFrame
	// Constraints limit the main window (nsgo.WindowConstraints).
	Constraints driver.WindowConstraints
	// Perf shows the performance monitor over the app: frame rate, frame
	// and commit costs, CPU, GPU and memory.
	Perf bool
	// Fonts are font files under the app's resources, registered before
	// the first view.
	Fonts []string
	// Appearance is the appearance the app starts in.
	Appearance driver.Appearance
	// HideDock starts the app out of the Dock and the app switcher, as a
	// tray app (nsgo.HideDock); desktop.SetDockVisible changes it.
	HideDock bool
	// LaunchedAtLogin marks a launch by the macOS 11/12 LaunchAgent.
	LaunchedAtLogin bool
	// InstanceKey scopes the single-instance lock; empty keeps one per app ID (nsgo.InstanceKey).
	InstanceKey string
	// LaunchFiles replaces the command-line file scan; nil keeps the default (nsgo.LaunchFiles).
	LaunchFiles func(args []string) []string
	// SkipSingleInstance disables the single-instance lock, as nsgo dev builds do so they do not hand off to an installed copy.
	SkipSingleInstance bool
	// Host is what an embedding host gives the view (NewView).
	Host engine.HostOptions
}

// longPressDelay is how long a press is held before it is a long press.
const longPressDelay = 500 * time.Millisecond

// view is the Go side of one native view.
type view struct {
	surface      *surface
	id           driver.NodeID
	scrollTarget driver.NodeID
	native       objc.ID
	layer        objc.ID // cached backing layer of native
	content      objc.ID // where children go: native, or a holder or a scroll view's container
	events       driver.EventMask
	// backdrop is the view's backdrop: Liquid Glass when glass, a holder of backdropLayer, a CABackdropLayer drawing the backdrop filters, when gaussian, else an NSVisualEffectView of a material.
	backdrop, backdropLayer objc.ID
	// backdropMask is the radius of the rounded mask a material blending behind a transparent window is clipped to (material.go), 0 for none.
	backdropMask float64
	// tint is the view's background over its backdrop blur.
	tint objc.ID
	// glassContent is Liquid Glass's content view, which holds the per-side borders above the glass and receives hit-tested presses when glassInteractive is set; glassHolds says it holds the view's children too (holdInGlass).
	glassContent objc.ID
	tintState    apple.BackdropTint

	pressAt  *driver.Event // where the press began, and how (nil when idle)
	hover    objc.ID       // the tracking area of a view reporting hovers
	overflow driver.Bounds // where its children reach outside it (ItemOverflow)

	// focusBefore is what had the keyboard focus as a modal came.
	focusBefore objc.ID

	layout *apple.Layout // a text view's
	box    driver.Bounds

	sc    *scrollState // a scroll view's
	input *input       // an input's editor
	inset driver.Bounds

	// contentLayer is what a text or canvas draws into (content.go);
	// selectionLayer highlights selected text ranges behind contentLayer;
	// bgLayers draw inline span backgrounds behind selectionLayer;
	// stale says its content changed while it could not be seen.
	contentLayer   objc.ID
	selectionLayer objc.ID
	bgLayers       []objc.ID
	bgLayout       *apple.Layout
	bgBox          driver.Bounds
	// laidFrame is the frame contentLayer was last given, and needFrame
	// the frame its content last needed (contentFrame), which a text's
	// may be smaller than.
	laidFrame, needFrame apple.CGRect
	// rasterStep is how many times its pixels the content inside v draws
	// at, as v's scale has it (rasterscale.go); 0 is 1.
	rasterStep float64
	// axNodes are a canvas's named parts, its accessibility children;
	// axBar a scroll view's bar (axscroll.go).
	axNodes []objc.ID
	axBar   objc.ID
	// up is the view the batches inserted v in, nil while v is out of
	// the tree.
	up *view

	image   imageView
	drawMu  sync.Mutex      // guards drawing between main thread and async CALayer draws
	drawing *driver.Drawing // a canvas's
	played  []driver.DrawOp // the ops it last drew, its bound arguments' values in place
	canvas  any             // *apple.CanvasPaint, how it paints (content.go)
	shader  any             // *apple.ShaderLayer, a shader view's (shader.go)
	gpu     *apple.GPULayer // a GPU view's (gpu.go)
	web     *apple.Web      // a web view's
	video   videoView       // a video's

	// frame is where the view shows now; style its own style, which its
	// animated values and a layout animation draw over. nil style, drawn,
	// or props stand for &driver.DefaultViewStyle / &driver.ZeroViewProps.
	frame       driver.Bounds
	layerGeom   apple.TransformGeometry
	shift       driver.Point // a sticky cell's, from frame
	style       *driver.ViewStyle
	animated    driver.AnimatedValues
	transformTr *driver.StyleTransition
	// drawn is the style its layer was last drawn with, once styled, and
	// the default style before. born is the batch that created it, whose
	// style shows at once.
	drawn *driver.ViewStyle
	born  uint64

	component     driver.NativeComponent // a native view's
	componentView objc.ID

	// props are the view's last props; the rest what access.go last
	// gave AppKit.
	props                              *driver.ViewProps
	axRoleStr, axSubroleStr, axHelpStr string
	axValInt                           int
	axValText                          string

	windowDrag driver.WindowDrag
	activation driver.PanActivation

	// A text's content, links and selection, and whether a view is an
	// area.
	plain            string
	spans            []driver.TextSpan
	selColor         driver.Color
	selStart, selEnd int // UTF-16
	selActions       []driver.SelectionAction
	// screen is an ItemScreen's header state, nil for every other view.
	screen *screenState

	// Compact flags and small enums, packed together to avoid alignment padding.
	bound     uint16
	kind      driver.ViewKind
	animation driver.ModalAnimation // a modal's
	axValKind uint8
	// selectable is a text view's selection mode.
	selectable driver.Selectable
	pressing   atomic.Bool
	longFired  atomic.Bool
	// clipHeld says content clips the children in place of the view's own layer, which keeps its shadow and outline (clipsInHolder).
	clipHeld  bool
	holderFit bool
	// over says the view reported the mouse over it: the hit test finds
	// the mouse on it, no view above covering it there.
	over                                          bool
	glass, gaussian, glassInteractive, glassHolds bool
	moves                                         bool // whether it reports moves
	// transformedKids is ItemOverflow's Transformed: a child may be drawn transformed, outside overflow.
	transformedKids bool
	// oversizedText caches whether needFrame exceeds the unclipped pixel budget.
	oversizedText bool
	// transformed is set once the layer has drawn a transform or keyframes, and stays set as a transition back to none still plays: until then hit tests take the layer as untransformed without asking Core Animation.
	transformed                          bool
	presented                            bool // whether a modal was inserted yet
	framed                               bool
	styled                               bool
	disabled                             bool
	propsSet, textSet                    bool
	axElement, axGrouped                 bool
	axCustom, axSet, axHidden            bool
	axEnabled, axSelected, axExpandedSet bool
	axExpanded                           bool
	area                                 bool
}

type surface struct {
	// gpuLayers are the GPU views' layers by view, which the engine goroutine submits frames to.
	gpuLayers    sync.Map
	sensors      apple.Sensors
	saves        driver.SavePreflights
	checkingSave atomic.Bool
	discovery    apple.Discovery

	// openFrame is the frame the window opened at, until its first batch,
	// whose title bar would change it.
	openFrame driver.WindowFrame
	devFrame  devWindowFrame
	// showFirst is set while an opened window waits for its first batch
	// to show.
	showFirst bool
	// Window relationships, all on the AppKit thread (childwindow.go).
	windowOwner      *surface // the app's first surface, whose window IDs are local to it
	windowParent     *surface
	windowChildren   []*surface
	childShown       bool
	childAttached    bool
	windowFullScreen bool

	batch       uint64 // batches applied
	devGeometry driver.GeometryObserver
	// stickyBound are the scroll views with sticky cells whose insets
	// follow animated values.
	stickyBound scrollbar.StickyBindings[*view]
	native      objc.ID
	// sharing is the share picker shown last, kept while it shows.
	sharing objc.ID
	// window is the window native is in: its own, or for an embedded
	// surface the host's, 0 while it is in none.
	window               objc.ID
	fullScreenTransition fullScreenTransition
	// fullScreenEntering is set from WillEnterFullScreen until the window entered or failed to. AppKit sets the full screen style mask as the transition starts, and an inactive app's window can still fail to enter, so the app hears full screen only once it is.
	fullScreenEntering bool
	// embedded is set for a host's view (NewView): the host owns the
	// window, its chrome and the menu bar.
	embedded bool
	// nativeInactiveAppearance leaves the window's appearance to AppKit even when it shows Liquid Glass.
	nativeInactiveAppearance bool
	// glassActive is set once the window keeps its glass active.
	glassActive bool
	// rtl is the app's direction (driver.ItemDirection), which AppKit's
	// views and the menus the surface shows lay out in once directed.
	rtl, directed bool
	// loopback are the auth sessions without a callback scheme, which the default browser shows.
	loopback loopback.Sessions
	// id is the surface's tree for a surface the app opened, of kind;
	// tray is the tray icon a SurfaceTrayIcon draws, anchor the one a panel last showed under, blurTray the one whose click last showed it, and anchorBounds, placement and align where core.Window.ShowAt last placed it, placement WindowPlaceDefault for nowhere. hideOnBlur hides a panel as it loses the focus, and noActivate keeps it from ever taking it.
	id                uint32
	kind              driver.SurfaceKind
	tray              uint32
	anchor            uint32
	blurTray          uint32
	anchorBounds      driver.Bounds
	placement         driver.WindowPlacement
	align             driver.WindowAlign
	hideOnBlur        bool
	noActivate        bool
	panelFramed       bool    // panel placed by PanelOptions.Frame or SetWindowFrame(Move: true)
	outsideClicks     objc.ID // global monitor of a HideOnBlur panel (watchOutsideClicks)
	dock              driver.PanelDock
	panelMotion       driver.PanelFrameMotion
	settingPanelFrame bool          // inside a native style/geometry change
	panelRepick       bool          // pick after that change and the batch's layout
	panelRepickAfter  time.Duration // frame submission awaiting a native hover pick
	// The app and how an embedded surface starts it once it is in a
	// window; observed the window its observations follow.
	app      engine.App
	opts     Options
	observed objc.ID
	// stops end the surface's observations as it closes.
	stops         []func()
	closed        bool
	inTransaction bool
	applyFn       func()
	scaledCount   int
	beyondCount   int
	overlayDirty  bool
	// refreshes coalesces the refreshes notifications request; headroom rate-limits the environments that change only displays' HDR headroom (refresh.go).
	refreshes coalescer
	headroom  headroomGate
	// pointer is where the window takes the pointer (windowpointer.go).
	pointer windowPointer
	// appearance is the one the app forces, host the one an embedding
	// host sets, which an embedded surface shows in.
	appearance, host driver.Appearance
	engine           *engine.Engine
	boundEngine      atomic.Pointer[engine.Engine]
	windowLost       atomic.Bool
	pendingPresent   uint64
	presentScheduled bool
	awake            awakeState
	scanner          *scanner
	audio            audioHost // the engine's sounds and players, made with its first ItemAudio and closed with the surface
	batches          queue.Batches
	views            []*view            // index is NodeID
	movers           map[*view]struct{} // views following mouse moves
	inside           map[*view]struct{} // views the mouse is over, and those a tracking area just reported it in
	webOver          *view              // web view under the pointer, left when covered and nudged when uncovered
	webs             map[*view]struct{} // web views, whose tracking area owners pick keeps filtered (guardWebTracking)
	root             driver.NodeID      // the root view's, which the batches name
	// overlayArea is the area the root view's overlays past the window were last given, while overlayAreaSent (overlaypanel.go).
	overlayArea     driver.Bounds
	overlayAreaSent bool
	// mouse is finger 0 of the views' touches; touched is the last NSEvent reported, which AppKit passes up the views.
	mouse finger.Fingers
	// clicks is restartClicks': the view the window's last left mouse down hit, and how many of the window server's count of that click came before it.
	clicks struct {
		view    objc.ID
		skipped int
	}
	touched struct {
		event objc.ID
		kind  int
		time  float64
	}
	env    driver.Environment
	envPin func(driver.Environment) driver.Environment
	// material is the material behind the app's views, effect the view
	// that shows it.
	material driver.WindowMaterial
	effect   objc.ID
	// transparent leaves the window borderless and clear behind the app's views (look.go), or has a panel draw nothing of its own (newPanel); skipTaskbar keeps a window out of the Window menu and Cmd+` (look.go).
	transparent, skipTaskbar bool
	keys                     []driver.KeyBinding // the keymap's bindings
	keyMatcher               driver.KeyMatcher
	heldKeys                 bool // ItemKeymap's HeldKeys: report every key going down and up, not only a focused view's
	heldMouse                bool // ItemKeymap's HeldMouseButtons: report every mouse button going down and up
	keyLayoutID              string
	keyLayoutType            uint8
	webFocus                 *view  // the page holding the window's first responder
	stopWebFocus             func() // ends first-responder observation in the current window
	// excludedFromCapture keeps the window's contents from other processes, so screenshots and recordings leave it out, and Scope.Capture refuses it (look.go).
	excludedFromCapture bool
	toolbarSearch       *windowToolbarSearch
	searchDirty         bool
	// keysHeld are the keys whose down was reported, by AppKit key code: the view the down went to, 0 for none, and the name it reported, which the key's up reports wherever the focus has gone since.
	keysHeld map[uint16]heldKey
	// mouseHeld are the mouse buttons whose down was reported, by button: the view the down went to (nil/0 for none).
	mouseHeld map[driver.MouseButton]heldMouseButton

	// What a batch touched, finished once its frames are set.
	images, presenting []*view
	modals             []*view // the modals shown, oldest first, for the keyboard focus
	focusRequest       bool    // an explicit focus command may run during a click
	fieldEditor        objc.ID // NSGo's field editor of the window, made as a field first edits
	// content tracks live content layers, viewport-clipped text slices, and
	// views deferred until visible.
	content apple.ContentTracker[*view]
	// inputs are the text inputs, which AppKit draws only where its
	// geometry shows them (scroll.go's drawInputsInSight).
	inputs map[*view]struct{}
	// shading are the shader views to draw once the batch or the frame
	// is applied.
	shading []*view
	// effects are the views with an effect, a transition or a navigation
	// shader (effect.go).
	effects apple.Effects[*view]

	// The frame clock and what it animates.
	animator *driver.Animator
	epoch    time.Time
	link     objc.ID // the frame clock's CADisplayLink, made once
	timer    objc.ID // or its NSTimer while ticking, before macOS 14
	ticking  bool
	// pace is the rate the link is slowed to, 0 for the screen's highest.
	pace float64
	// watcher checks that the link ticks, stall ticks in its place while
	// it does not; ticked is when a frame last ticked.
	watcher, stall objc.ID
	ticked         time.Time
	// waiting are the batches a frame did not get to; live the scroll
	// views on the frame clock, armed those whose offsets wait to be
	// committed to their bounds.
	waiting []queue.Commit
	live    map[*view]bool
	armed   map[*view]struct{}
	// What the wheel and the trackpad scroll, the indicator the mouse
	// drags, and whether a press caught a snap.
	wheels wheels
	thumb  *thumbDrag
	caught bool
	// resized is the commit at a new size the main thread stopped waiting
	// for, until it lands.
	resized                    <-chan struct{}
	preferredRate, appliedRate apple.CAFrameRateRange
	// frameWanted is set while the app waits for a display frame, by the
	// engine goroutine; fullRate while the clock ticks at the display's
	// full rate, which serves it without a hop to the main thread.
	frameWanted      atomic.Bool
	fullRate         atomic.Bool
	stepping         bool // while tick steps a frame, up to the frame it reports
	motions          map[*view]*apple.LayoutMotion
	cachedLayoutHost apple.LayoutHost[*view]
	layoutHostReady  bool
	transitions      map[*view]bool
	ghosts           []*apple.LayoutGhost
	components       driver.NativeComponents
	unknown          map[string]bool // component names warned about
	dragTarget       *view           // the view files are dragged over
	dragFiles        bool            // whether the drag carries files
	applying         bool            // whether batches are applying
	// reapply says a nested run loop delivered Mount's wakeup while
	// batches applied: what it queued waits for the applying call.
	reapply bool
	// repick says a batch may have changed what is under the mouse;
	// repicking that a scroll put the pick off, until repickAt.
	repick    bool
	repicking bool
	repickAt  time.Duration
	// testPointer is the isolated test host's pointer in window coordinates. Posted NSEvents do not move the physical mouse queried by AppKit.
	testPointer *apple.CGPoint
	// test is what a test host opened the app with, set on its own surface and the windows and panels it opens; nil outside a test.
	test *testWindow

	// The gestures in progress.
	pan             *panTrack
	pinch, rotation *gestureTrack
	selecting       *selection
	selHelper       objc.ID // hidden non-editable NSTextView backing the selection's secondary-click menu

	// The performance monitor and the panel that shows it.
	perf *engine.PerfMonitor
	hud  *hud
	// alerts are pending and shown alerts, canceled on close and answerable by a test host or nsgo dev's automation.
	alerts map[uint32]shownAlert
	// filePanels are the surface's native open/save panels, canceled on close.
	filePanels map[objc.ID]struct{}

	chrome
}

// surfaces are the surfaces showing; runner is the one Run shows, which
// the Dock shows again and quitting closes. Only the main thread uses
// them.
var (
	surfaces = map[*surface]bool{}
	runner   *surface
	// quitPending is a quit request the engine has not answered with ItemQuitResponse yet.
	quitPending   bool
	quitRequestID uint32
)

// views maps native objects (views and fields) to their Go side.
// Only the main thread uses it.
var views = map[objc.ID]*view{}

var (
	sel = apple.Sel

	selAlloc, selInit, selNew       = sel("alloc"), sel("init"), sel("new")
	selRelease                      = sel("release")
	selSetWantsLayer, selLayer      = sel("setWantsLayer:"), sel("layer")
	selSetFrame, selBounds          = sel("setFrame:"), sel("bounds")
	selSetFrameSize                 = sel("setFrameSize:")
	selAddSubview, selSuperview     = sel("addSubview:"), sel("superview")
	selAddSubviewPositioned         = sel("addSubview:positioned:relativeTo:")
	selBegin                        = sel("begin")
	selSetDisableActions            = sel("setDisableActions:")
	selCommit                       = sel("commit")
	selRemoveFromSuperview          = sel("removeFromSuperview")
	selSetHidden                    = sel("setHidden:")
	selHitTest                      = sel("hitTest:")
	selVisibleRect                  = sel("visibleRect")
	selSetNeedsDisplay              = sel("setNeedsDisplay:")
	selSetNeedsLayout               = sel("setNeedsLayout:")
	selConvertPoint                 = sel("convertPoint:fromView:")
	selLocationInWindow             = sel("locationInWindow")
	selStringValue, selSetString    = sel("stringValue"), sel("setStringValue:")
	selSetFont, selSetTextColor     = sel("setFont:"), sel("setTextColor:")
	selSetAlignment                 = sel("setAlignment:")
	selSetPlaceholder               = sel("setPlaceholderString:")
	selSetEditable, selSetEnabled   = sel("setEditable:"), sel("setEnabled:")
	selSetDelegate                  = sel("setDelegate:")
	selSetTarget, selSetAction      = sel("setTarget:"), sel("setAction:")
	selApply                        = sel("nsgoApply:")
	selPerformOnMain                = sel("performSelectorOnMainThread:withObject:waitUntilDone:")
	selWindow, selMakeFirstResponer = sel("window"), sel("makeFirstResponder:")
	selSetAccessibilityElement      = sel("setAccessibilityElement:")
	selSetAccessibilityRole         = sel("setAccessibilityRole:")
	selSetAccessibilitySubrole      = sel("setAccessibilitySubrole:")
	selSetAccessibilityEnabled      = sel("setAccessibilityEnabled:")
	selSetAccessibilitySelected     = sel("setAccessibilitySelected:")
	selSetAccessibilityValue        = sel("setAccessibilityValue:")
	selSetAccessibilityIdentifier   = sel("setAccessibilityIdentifier:")
	selIntrinsicContentSize         = sel("intrinsicContentSize")
	selCurrentContext, selCGContext = sel("currentContext"), sel("CGContext")
	selIsEqualToString              = sel("isEqualToString:")
	selAddTrackingArea              = sel("addTrackingArea:")
	selRemoveTrackingArea           = sel("removeTrackingArea:")
	selCurrentCursor, selSetCursor  = sel("currentCursor"), sel("set")

	classView, classSurface, classInput objc.Class
	classScroll, classContainer         objc.Class
	classOverlay, classGlassContent     objc.Class
	classObserver, classMenuTarget      objc.Class
	classMaterial, classWindow          objc.Class
)

// loadAppKit loads AppKit and registers NSGo's classes, once.
func loadAppKit() {
	if classView != 0 {
		return
	}
	if _, err := purego.Dlopen("/System/Library/Frameworks/AppKit.framework/AppKit", purego.RTLD_LAZY|purego.RTLD_GLOBAL); err != nil {
		panic(err)
	}
	nsView := apple.Class("NSView")
	common := []objc.MethodDef{
		{Cmd: sel("makeBackingLayer"), Fn: makeBackingLayer},
		{Cmd: sel("isFlipped"), Fn: func(self objc.ID, _ objc.SEL) bool { return true }},
		{Cmd: sel("clipsToBounds"), Fn: func(self objc.ID, _ objc.SEL) bool { return clipsBounds(views[self], self) }},
		{Cmd: sel("hitTest:"), Fn: hitTest},
		{Cmd: sel("mouseDown:"), Fn: mouseDown},
		{Cmd: sel("mouseUp:"), Fn: mouseUp},
		{Cmd: sel("mouseDragged:"), Fn: mouseDragged},
		{Cmd: sel("magnifyWithEvent:"), Fn: magnify},
		{Cmd: sel("rotateWithEvent:"), Fn: rotate},
		{Cmd: sel("rightMouseDown:"), Fn: rightMouseDown},
		{Cmd: sel("menuForEvent:"), Fn: menuForEvent},
		{Cmd: sel("quickLookWithEvent:"), Fn: quickLookWithEvent},
		{Cmd: sel("mouseEntered:"), Fn: mouseEntered},
		{Cmd: sel("mouseMoved:"), Fn: mouseMoved},
		{Cmd: sel("mouseExited:"), Fn: mouseExited},
		{Cmd: sel("cursorUpdate:"), Fn: cursorUpdate},
		// A click on an inactive window is the app's, as NSH's views take
		// it: AppKit activates the window, then delivers the press.
		{Cmd: sel("acceptsFirstMouse:"), Fn: func(objc.ID, objc.SEL, objc.ID) bool { return true }},
		// The surface moves the window from its drag handles, not AppKit.
		{Cmd: sel("mouseDownCanMoveWindow"), Fn: func(objc.ID, objc.SEL) bool { return false }},
	}
	common = append(common, accessMethods()...)
	common = append(common, axScrollMethods()...)
	common = append(common, fileDragMethods()...)
	classView = register("NsgoView", nsView, nil, append(common, focusMethods()...))
	// NSGo's own windows place the traffic lights again after each layout
	// pass: macOS 27's AppKit puts them back whenever it lays the title
	// bar out, which no notification tells.
	yes := func(objc.ID, objc.SEL) bool { return true }
	classWindow = register("NsgoWindow", apple.Class("NSWindow"), nil, []objc.MethodDef{{
		// A transparent window is borderless, which AppKit otherwise keeps from the keyboard.
		Cmd: sel("canBecomeKeyWindow"), Fn: yes,
	}, {
		Cmd: sel("canBecomeMainWindow"), Fn: yes,
	}, {
		// AppKit's performClose: only beeps in a window without a close button, as a transparent one is: the app's close and Cmd+W ask the app instead.
		Cmd: sel("performClose:"),
		Fn: func(self objc.ID, cmd objc.SEL, sender objc.ID) {
			if s := windowSurface(self); s != nil && s.transparent && s.id != 0 {
				s.engine.Dispatch(driver.Event{Kind: driver.EventWindowClose})
				return
			}
			apple.Super(self, cmd, sender)
		},
	}, {
		// AppKit disables a nil-targeted Close item and its Cmd+W in a window without a close button: in a transparent one they reach performClose: above.
		Cmd: sel("validateMenuItem:"),
		Fn: func(self objc.ID, cmd objc.SEL, item objc.ID) bool {
			if s := windowSurface(self); s != nil && s.transparent && s.id != 0 && objc.Send[objc.SEL](item, sel("action")) == sel("performClose:") {
				return true
			}
			return apple.SendSuper[bool](self, cmd, item)
		},
	}, {
		Cmd: sel("sendEvent:"),
		Fn: func(self objc.ID, cmd objc.SEL, event objc.ID) {
			if inputAllowed(event) {
				s := windowSurface(self)
				if s != nil {
					event = s.restartClicks(event)
				}
				apple.Super(self, cmd, event)
				if s != nil && len(s.windowChildren) != 0 {
					switch objc.Send[uint](event, sel("type")) {
					case evLeftDown, evRightDown:
						s.syncChildWindows()
					}
				}
			}
		},
	}, {
		Cmd: sel("layoutIfNeeded"),
		Fn: func(self objc.ID, cmd objc.SEL) {
			apple.Super(self, cmd)
			if v := views[self.Send(sel("contentView"))]; v != nil {
				v.surface.layoutTrafficLights()
			}
		},
	}})
	// The material sits behind the app's views and takes no press.
	classMaterial = register("NsgoMaterialView", apple.Class("NSVisualEffectView"), nil, []objc.MethodDef{{
		Cmd: sel("hitTest:"),
		Fn:  func(objc.ID, objc.SEL, apple.CGPoint) objc.ID { return 0 },
	}})
	refresh := func(self objc.ID, cmd objc.SEL) {
		apple.Super(self, cmd)
		if v := views[self]; v != nil {
			v.surface.refresh()
		}
	}
	// A display's brightness ramp or scale change can call it on every frame.
	requestRefresh := func(self objc.ID, cmd objc.SEL) {
		apple.Super(self, cmd)
		if v := views[self]; v != nil {
			v.surface.requestRefresh()
		}
	}
	classSurface = register("NsgoSurface", nsView, nil, append(common,
		objc.MethodDef{Cmd: sel("setFrameSize:"), Fn: surfaceSetFrameSize},
		objc.MethodDef{Cmd: sel("viewDidMoveToWindow"), Fn: surfaceMoved},
		objc.MethodDef{Cmd: selApply, Fn: surfaceApply},
		objc.MethodDef{Cmd: sel("viewDidChangeEffectiveAppearance"), Fn: refresh},
		objc.MethodDef{Cmd: sel("viewDidChangeBackingProperties"), Fn: requestRefresh},
		objc.MethodDef{Cmd: sel("acceptsFirstResponder"), Fn: func(objc.ID, objc.SEL) bool { return true }},
		// It holds selections, but Tab passes it by.
		objc.MethodDef{Cmd: sel("canBecomeKeyView"), Fn: func(objc.ID, objc.SEL) bool { return false }},
		objc.MethodDef{Cmd: sel("resignFirstResponder"), Fn: surfaceResign},
		// Keys reach the surface only while it holds a selection; it
		// takes them, as a text view would, rather than beep.
		objc.MethodDef{Cmd: sel("keyDown:"), Fn: func(self objc.ID, _ objc.SEL, event objc.ID) {
			// The content view is outside AppKit's key view loop; enter through the app's root instead.
			const tab, shift = 48, 1 << 17
			if v := views[self]; v != nil && objc.Send[uint16](event, sel("keyCode")) == tab {
				v.surface.tabFromSurface(objc.Send[uint](event, sel("modifierFlags"))&shift != 0)
			}
		}},
		objc.MethodDef{Cmd: sel("copy:"), Fn: surfaceCopy},
		objc.MethodDef{Cmd: sel("selectAll:"), Fn: surfaceSelectAll},
		objc.MethodDef{Cmd: sel("nsgoSelectionAction:"), Fn: surfaceSelectionAction},
		objc.MethodDef{Cmd: sel("validateMenuItem:"), Fn: surfaceValidateMenuItem},
		objc.MethodDef{Cmd: sel("validRequestorForSendType:returnType:"), Fn: surfaceValidRequestor},
		objc.MethodDef{Cmd: sel("writeSelectionToPasteboard:types:"), Fn: surfaceWriteSelection},
		objc.MethodDef{Cmd: selTick, Fn: surfaceTick},
		objc.MethodDef{Cmd: selWatch, Fn: surfaceWatch},
		objc.MethodDef{Cmd: selStallTick, Fn: surfaceStallTick},
		objc.MethodDef{Cmd: sel("draggingEntered:"), Fn: draggingEntered},
		objc.MethodDef{Cmd: sel("draggingUpdated:"), Fn: draggingUpdated},
		objc.MethodDef{Cmd: sel("draggingExited:"), Fn: draggingExited},
		objc.MethodDef{Cmd: sel("draggingEnded:"), Fn: draggingExited},
		objc.MethodDef{Cmd: sel("prepareForDragOperation:"), Fn: prepareForDrag},
		objc.MethodDef{Cmd: sel("performDragOperation:"), Fn: performDrag},
		objc.MethodDef{Cmd: sel("scrollWheel:"), Fn: scrollWheel},
	))
	classObserver = register("NsgoObserver", apple.Class("NSObject"), nil, []objc.MethodDef{{
		Cmd: sel("observeValueForKeyPath:ofObject:change:context:"),
		Fn: func(self objc.ID, _ objc.SEL, path, object, change objc.ID, ctx uintptr) {
			if apple.GoString(path) == "currentSystemPresentationOptions" {
				// KVO may run inside the active app's setter. Read its final state on the next turn rather than refresh the engine reentrantly.
				apple.OnMain(updateFrontmost)
				return
			}
			if apple.GoString(path) == "firstResponder" {
				if v := views[objc.ID(ctx)]; v != nil {
					if wh := webViews.Load(); wh != nil {
						wh.reportFocus(v.surface)
					}
				}
				return
			}
			apple.OnMain(func() {
				for s := range surfaces {
					s.refresh()
				}
			})
		},
	}})
	// A scroll view is a view that takes the wheel events of the views in
	// it. Its container holds the children at its offset, and its overlay
	// the indicator and the refresh spinner, letting the mouse through.
	classScroll = register("NsgoScrollView", nsView, nil, append(append(common, focusMethods()...),
		objc.MethodDef{Cmd: sel("scrollWheel:"), Fn: scrollWheel}))
	flipped := objc.MethodDef{Cmd: sel("isFlipped"), Fn: func(objc.ID, objc.SEL) bool { return true }}
	classContainer = register("NsgoContainer", nsView, nil, []objc.MethodDef{flipped,
		{Cmd: sel("clipsToBounds"), Fn: func(objc.ID, objc.SEL) bool { return true }},
		{Cmd: sel("acceptsFirstMouse:"), Fn: func(objc.ID, objc.SEL, objc.ID) bool { return true }},
		{Cmd: sel("mouseDownCanMoveWindow"), Fn: func(objc.ID, objc.SEL) bool { return false }},
		{Cmd: sel("hitTest:"), Fn: containerHitTest},
	})
	classOverlay = register("NsgoScrollOverlay", nsView, nil, []objc.MethodDef{flipped,
		{Cmd: sel("hitTest:"), Fn: func(objc.ID, objc.SEL, apple.CGPoint) objc.ID { return 0 }},
	})
	// NsgoGlassContent is Liquid Glass's content view. Its hitTest: returns
	// nil so reach() never lands on it directly; hitTest returns it instead of
	// the owning view when the glass is interactive so AppKit's FlexInteraction
	// gesture recognizer answers the press while mouse events still bubble up
	// the responder chain to the owning view.
	classGlassContent = register("NsgoGlassContent", nsView, nil, []objc.MethodDef{flipped,
		{Cmd: sel("acceptsFirstMouse:"), Fn: func(objc.ID, objc.SEL, objc.ID) bool { return true }},
		{Cmd: sel("mouseDownCanMoveWindow"), Fn: func(objc.ID, objc.SEL) bool { return false }},
		{Cmd: sel("hitTest:"), Fn: func(objc.ID, objc.SEL, apple.CGPoint) objc.ID { return 0 }},
	})
	classInput = register("NsgoInput", nsView, nil, append(common,
		objc.MethodDef{Cmd: sel("layout"), Fn: inputLayout},
	))
	registerWindowDelegate()
	registerContent()
	classMenuTarget = register("NsgoMenuTarget", apple.Class("NSObject"), nil, []objc.MethodDef{
		{Cmd: selMenuChosen, Fn: menuChosen},
		{Cmd: selMenuRoleChosen, Fn: menuRoleChosen},
		{Cmd: selDockMenuChosen, Fn: dockMenuChosen},
		{Cmd: selMenuFullScreen, Fn: menuFullScreen},
		{Cmd: sel("validateMenuItem:"), Fn: validateMenu},
	})
}

var (
	objectSetClass func(obj objc.ID, class objc.Class) objc.Class
	layerBase      objc.Class // the class of AppKit's backing layers
	classLayer     objc.Class // layerBase, holding transforms
)

// makeBackingLayer gives a view AppKit's own backing layer, which takes
// a subclass that keeps the transform a style gives it once it has one
// (holdTransforms).
// clipsBounds answers AppKit for self, v's view or its holder, as AppKit clips views to their bounds as their frames change, and with them the shadows and outlines drawn outside: a view clips as its style says, unless its holder clips its children for it. AppKit asks before the view is registered too, when v is nil, masking the layer of a view no style ever reaches.
func clipsBounds(v *view, self objc.ID) bool {
	if v == nil || self == v.native && v.clipHeld {
		return false
	}
	return v.viewStyle().Clip || v.kind == driver.KindScroll
}

func makeBackingLayer(self objc.ID, cmd objc.SEL) objc.ID {
	layer := apple.SendSuper[objc.ID](self, cmd)
	if classLayer == 0 {
		loadSetClass()
		layerBase = layer.Class()
		classLayer = register("NsgoLayer", layerBase, nil, apple.HeldTransformMethods())
		apple.HoldTransforms = holdTransforms
	}
	return layer
}

// holdTransforms gives a backing layer the class that keeps its
// transform.
func holdTransforms(layer objc.ID) {
	if apple.ClassOf(layer) == layerBase {
		objectSetClass(layer, classLayer)
	}
}

// loadSetClass loads object_setClass, which gives AppKit's objects
// subclasses of NSGo's.
func loadSetClass() {
	if objectSetClass != nil {
		return
	}
	libobjc, err := purego.Dlopen("/usr/lib/libobjc.A.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		panic(err)
	}
	purego.RegisterLibFunc(&objectSetClass, libobjc, "object_setClass")
}

func register(name string, super objc.Class, protocols []*objc.Protocol, methods []objc.MethodDef) objc.Class {
	return apple.RegisterClass(name, super, protocols, methods)
}

// sparkle is the app's SPUStandardUpdaterController, which startSparkle
// makes when the bundle carries Sparkle.framework and its Info.plist names
// an appcast (SUFeedURL), as nsgo build makes them from nsgo.yaml's
// updates. Sparkle takes the public key (SUPublicEDKey) and its schedule
// (SUEnableAutomaticChecks) from Info.plist too, checks on its own and
// shows its windows. Installing, it quits the app as Quit does and starts
// the new version once this one has exited.
var sparkle objc.ID

// Run runs app and the event loop until the app ends, by its shutdown
// mode or by quitting. The app opens its windows, panels and tray icons
// itself (core.RootOptions.Windows); opts' size, title and material are
// its main window's. Call it from main. It returns once the app's graph
// is gone and its storage written, leaving the process to the caller,
// as NSH's run_app does.
func Run(app engine.App, opts Options) {
	args := engine.Launched(opts.LaunchFiles)
	// One copy runs per app ID and optional InstanceKey; an app without an ID, or a dev build, runs as many as it is started. Direct executable launches (from a terminal, script or symlink) hand their files and links to the running instance here before AppKit or a second engine starts (#3691).
	var inst *unixinstance.Instance
	if opts.ID != "" && !opts.SkipSingleInstance {
		var alreadyRunning bool
		if inst, alreadyRunning = unixinstance.Claim(opts.ID, opts.InstanceKey, args); alreadyRunning {
			return
		}
		defer inst.Close()
	}
	var s *surface
	nsApp := startApp(opts, func(login bool) {
		opts.LaunchedAtLogin = login
		s = startOwn(app, opts)
		if len(args.Files) > 0 {
			s.engine.Dispatch(driver.Event{Kind: driver.EventOpenFiles, Data: args.Files})
		}
		if len(args.Links) > 0 {
			s.engine.Dispatch(driver.Event{Kind: driver.EventOpenLinks, Data: args.Links})
		}
		if inst != nil {
			inst.SetDelivery(func(handed engine.Launch) {
				apple.OnMain(func() { deliverLaunch(handed) })
			})
		}
	})
	startSparkle(opts.Updates)
	if sparkleEnabled && sparkle != 0 {
		// The default menu was made before Sparkle ran, without Check for Updates….
		rebuildDefaultMenu(defaultLanguage)
	}
	// AppKit delivers the login Apple event as launching finishes. Start the engine from that callback so the app sees its launch reason on its first execution.
	nsApp.Send(sel("run"))
	for o := range surfaces {
		if o != s {
			o.close()
		}
	}
	if s != nil {
		s.close()
	}
	own = nil
	engine.SyncStorage()
	replyToForcedQuits()
	nsApp.Send(sel("setDelegate:"), objc.ID(0))
}

// deliverLaunch hands the running app what a direct second launch asked of it: a link-only launch brings a visible window forward without reopening, any other launch activates the app and dispatches EventReopen, and any files and links reach OnOpenFiles and OnOpenLinks. Must run on the main thread.
func deliverLaunch(args engine.Launch) {
	if finished || own == nil || own.engine == nil {
		return
	}
	switch {
	case len(args.Links) > 0 && len(args.Files) == 0:
		for s := range surfaces {
			if s.kind == driver.SurfaceWindow && !s.embedded && s.window != 0 && objc.Send[bool](s.window, sel("isVisible")) {
				s.orderFront()
				break
			}
		}
	default:
		activateApp()
		own.engine.Dispatch(driver.Event{Kind: driver.EventReopen})
	}
	if len(args.Files) > 0 {
		own.engine.Dispatch(driver.Event{Kind: driver.EventOpenFiles, Data: args.Files})
	}
	if len(args.Links) > 0 {
		own.engine.Dispatch(driver.Event{Kind: driver.EventOpenLinks, Data: args.Links})
	}
}

// View is an app in an NSView of an embedding host's window, which the
// host's own event loop runs (NewView).
type View struct {
	s      *surface
	closed bool
}

// NewView makes an NSView showing app, for a host that runs AppKit's
// loop itself. Its engine starts once the view is in a window, so
// settings made before that are in the app's first frame. Call it on the
// main thread; several views may show at once, in one window or several.
func NewView(app engine.App, opts Options) *View {
	loadAppKit()
	apple.RegisterFonts(opts.Fonts)
	if opts.Host.Settings == nil {
		opts.Host.Settings = &engine.HostSettings{}
	}
	s := newSurface(opts, true)
	s.app, s.opts = app, opts
	return &View{s: s}
}

// Handle returns the NSView, which the host adds to its views and sizes.
func (v *View) Handle() uintptr { return uintptr(v.s.native) }

// SetHostEnvironment sets what the host sets over the system's
// environment: its locale, text size and appearance, which AppKit's own
// chrome in the view takes too.
func (v *View) SetHostEnvironment(env engine.HostEnvironment) {
	v.s.opts.Host.Settings.SetEnvironment(env)
	v.s.host = env.Appearance
	v.s.applyAppearance()
}

// SetTokens sets the values the host themes the app with.
func (v *View) SetTokens(t engine.Tokens) { v.s.opts.Host.Settings.SetTokens(t) }

// Close stops the app and frees the view, which the host removes from its window. Calling it again does nothing.
func (v *View) Close() {
	if v.closed {
		return
	}
	// The view keeps a guard of its own: the surface is already closed when its app ends, while the native view is still the host's to close.
	v.closed = true
	v.s.close()
	native := v.s.native
	v.s.native = 0
	delete(views, native)
	native.Send(selRemoveFromSuperview)
	native.Send(selRelease)
}

// surfaceMoved starts an embedded surface's app once the view is in a
// window, and follows the window it moves to.
func surfaceMoved(self objc.ID, cmd objc.SEL) {
	apple.Super(self, cmd)
	v := views[self]
	if v == nil || v.surface == nil || !v.surface.embedded || v.surface.closed {
		return
	}
	s := v.surface
	window := self.Send(selWindow)
	if s.window != window {
		s.releasePointerIfLocked(true)
	}
	s.window = window
	if s.engine != nil {
		if wh := webViews.Load(); wh != nil {
			wh.observeFocus(s)
		}
	}
	if s.window == 0 {
		return
	}
	if s.engine == nil {
		s.start(s.app, s.opts)
	}
	s.refresh()
}

// startApp makes the process a regular app with NSGo's menu and
// delegate, in opts' appearance, and returns NSApp.
func startApp(opts Options, ready func(login bool)) objc.ID {
	loadAppKit()
	clearDockMenu()
	quitPending = false
	quitRequestID = 0
	finished = false
	launchedAtLogin := opts.LaunchedAtLogin
	var launchFiles, launchLinks []string
	apple.RegisterFonts(opts.Fonts)
	nsApp := objc.ID(apple.Class("NSApplication")).Send(sel("sharedApplication"))
	// An accessory app set so before the loop runs never shows in the
	// Dock, as LSUIElement would.
	policy := policyRegular
	if opts.HideDock {
		policy = policyAccessory
	}
	nsApp.Send(sel("setActivationPolicy:"), policy)
	registerServicesMenuSendTypes(nsApp)
	defaultLanguage, _ = apple.Locale()
	defaultMenu = mainMenu(defaultLanguage)
	showDefaultMenu()
	delegate := objc.ID(register("NsgoAppDelegate", apple.Class("NSObject"), nil, append([]objc.MethodDef{{
		Cmd: sel("applicationShouldTerminateAfterLastWindowClosed:"),
		Fn:  func(self objc.ID, _ objc.SEL, app objc.ID) bool { return false },
	}, {
		// Run stops the event loop and returns to the caller. A session-ending Apple event is acknowledged separately once shutdown finishes. A user quit is the app's to answer (core.Scope.OnQuitRequest).
		Cmd: sel("applicationShouldTerminate:"),
		Fn: func(self objc.ID, _ objc.SEL, app objc.ID) uint {
			switch {
			case suspendForcedQuit():
				finish()
			case finished:
			case own == nil || own.engine == nil:
				finish()
			case quitPending:
				// The app is still answering the last request, perhaps by asking the user: a second Cmd+Q waits for that answer.
			default:
				quitPending = true
				quitRequestID++
				own.engine.Dispatch(driver.Event{Kind: driver.EventQuitRequest, Count: quitRequestID})
			}
			const terminateCancel = 0
			return terminateCancel
		},
	}, {
		// Clicking the Dock icon, or launching the app again, is the
		// app's to answer (core.Scope.OnReopen).
		Cmd: sel("applicationShouldHandleReopen:hasVisibleWindows:"),
		Fn: func(self objc.ID, _ objc.SEL, app objc.ID, visible bool) bool {
			switch {
			case finished:
			case own != nil && own.engine != nil:
				own.engine.Dispatch(driver.Event{Kind: driver.EventReopen})
			case runner != nil:
				runner.orderFront()
			}
			return false
		},
	}, {
		// The app's items above the system's in its Dock menu, if it set any (core.Scope.SetDockMenu).
		Cmd: sel("applicationDockMenu:"),
		Fn: func(objc.ID, objc.SEL, objc.ID) objc.ID {
			return dockMenu.menu
		},
	}, {
		// Read the Apple event while AppKit still handles the launch, before the engine evaluates the app's first function.
		Cmd: sel("applicationDidFinishLaunching:"),
		Fn: func(self objc.ID, _ objc.SEL, note objc.ID) {
			launchedAtLogin = launchedAtLogin || loginLaunchEvent()
			if ready != nil {
				ready(launchedAtLogin)
			}
			if finished || own == nil || own.engine == nil {
				return
			}
			if len(launchFiles) > 0 {
				own.engine.Dispatch(driver.Event{Kind: driver.EventOpenFiles, Data: launchFiles})
			}
			if len(launchLinks) > 0 {
				own.engine.Dispatch(driver.Event{Kind: driver.EventOpenLinks, Data: launchLinks})
			}
			launchFiles, launchLinks = nil, nil
		},
	}, {
		// Files of the types the app declares, opened from the Finder, the Dock or Open With, and links of the URL schemes it declares, which Launch Services hands the running app; at launch, this comes before the app's first frame, and the core keeps them for its handlers (core.Scope.OnOpenFiles, core.Scope.OnOpenLinks). Those that arrive before the engine starts wait for it.
		Cmd: sel("application:openURLs:"),
		Fn: func(self objc.ID, _ objc.SEL, app, urls objc.ID) {
			var paths, links []string
			apple.ForEach(urls, func(u objc.ID) {
				if objc.Send[bool](u, sel("isFileURL")) {
					paths = append(paths, apple.GoString(u.Send(sel("path"))))
				} else {
					links = append(links, apple.GoString(u.Send(sel("absoluteString"))))
				}
			})
			if finished {
				return
			}
			if own == nil || own.engine == nil {
				launchFiles = append(launchFiles, paths...)
				launchLinks = append(launchLinks, links...)
				return
			}
			if len(paths) > 0 {
				own.engine.Dispatch(driver.Event{Kind: driver.EventOpenFiles, Data: paths})
			}
			if len(links) > 0 {
				own.engine.Dispatch(driver.Event{Kind: driver.EventOpenLinks, Data: links})
			}
		},
	}, {
		// Core Spotlight search results open the app through an NSUserActivity whose link reaches core.Scope.OnOpenLinks.
		Cmd: sel("application:continueUserActivity:restorationHandler:"),
		Fn: func(self objc.ID, _ objc.SEL, app, activity, restorationHandler objc.ID) bool {
			link := apple.SpotlightActivityLink(activity)
			if link == "" || finished {
				return false
			}
			if own == nil || own.engine == nil {
				launchLinks = append(launchLinks, link)
				return true
			}
			own.engine.Dispatch(driver.Event{Kind: driver.EventOpenLinks, Data: []string{link}})
			return true
		},
	}, {
		Cmd: sel("applicationWillTerminate:"),
		Fn:  func(self objc.ID, _ objc.SEL, note objc.ID) { engine.SyncStorage() },
	}}, quickLookControl()...))).Send(selNew)
	nsApp.Send(sel("setDelegate:"), delegate)
	// Before the app finishes launching, so a press that launched it is heard; only for an app that used notifications before, as touching the center makes the Dock badge wait for the user to allow badges.
	if apple.NotificationsUsed() {
		apple.WatchNotifications()
	}
	bgDataDir, _, _ := engine.AppDirs(opts.ID)
	if opts.Host.DataDir != "" {
		bgDataDir = opts.Host.DataDir
	}
	apple.StartBackgroundRefresh(opts.ID, apple.BackgroundRefreshStorage{
		DataDir: func() string {
			if bgDataDir != "" {
				_ = os.MkdirAll(bgDataDir, 0o755)
			}
			return bgDataDir
		},
		Store: func() any {
			if bgDataDir == "" {
				return nil
			}
			return engine.OpenFileStorage(bgDataDir)
		},
	})
	apple.StartSearchIndex()
	setAppearance(opts.Appearance)
	return nsApp
}

// testWindow is what a test host opens an app with: the test's options, the environment it pins, and the main window the app opened (core.Scope.SetMainView), which the test acts on, nil before it opened and once it closed.
type testWindow struct {
	options  testhost.Options
	activate bool // the run opted in to activation for native keyboard input
	pin      engine.TestPin
	main     atomic.Pointer[surface]
}

// shownAlert is an alert on screen and the action of each of its buttons.
type shownAlert struct {
	alert objc.ID
	order []int
}

// defaultMenu is the menu bar startApp makes, which a window shows until
// the app sets its own.
var defaultMenu objc.ID

// mainMenuSurface is the surface whose menu is currently on AppKit's menu bar. menuSequence lets close restore the most recently sent surviving one.
var mainMenuSurface *surface
var menuSequence uint64

// defaultLanguage is the language defaultMenu says.
var defaultLanguage string

// newSurface makes a surface's view at opts' size; embedded is set for a
// host's view.
func newSurface(opts Options, embedded bool) *surface {
	s := &surface{epoch: time.Now(), motions: map[*view]*apple.LayoutMotion{}, movers: map[*view]struct{}{},
		inside:     map[*view]struct{}{},
		components: opts.Components, embedded: embedded, appearance: opts.Appearance, opts: opts}
	s.appName = opts.Title
	s.applyFn = func() {
		if !s.closed {
			s.applyQueued()
		}
	}
	if automationBuild {
		// nsgo dev's automation answers alerts as a test does.
		s.alerts = map[uint32]shownAlert{}
	}
	s.native = objc.ID(classSurface).Send(selAlloc).Send(sel("initWithFrame:"),
		apple.Rect(0, 0, float64(opts.Width), float64(opts.Height)))
	s.native.Send(selSetWantsLayer, true)
	views[s.native] = &view{surface: s}
	// Moves over the whole surface pick the hovers (filterEvent), in a background window too and over views with no mouse handlers, and set the cursor while the app is active: macOS shows only the active app's cursors. AppKit sends no cursorUpdate: to an area that is active always, so the cursor updates it asks for as the mouse comes in, and as the app becomes active under a resting mouse, take a second area, active in the active app only.
	const mouseMoved, cursorUpdate, activeInActiveApp, activeAlways, inVisibleRect = 0x02, 0x04, 0x40, 0x80, 0x200
	for _, options := range []uint{mouseMoved | activeAlways | inVisibleRect, cursorUpdate | activeInActiveApp | inVisibleRect} {
		area := objc.ID(apple.Class("NSTrackingArea")).Send(selAlloc).Send(sel("initWithRect:options:owner:userInfo:"),
			apple.Rect(0, 0, 0, 0), options, s.native, objc.ID(0))
		s.native.Send(sel("addTrackingArea:"), area)
		area.Send(selRelease)
	}
	s.animator = driver.NewAnimator(func(e driver.Event) { s.engine.Dispatch(e) })
	s.acceptFiles()
	surfaces[s] = true
	if embedded {
		s.applyAppearance()
	}
	return s
}

// start starts an embedded surface's engine at its view's size.
func (s *surface) start(app engine.App, opts Options) {
	s.env = s.environmentLazy()
	var monitor *engine.PerfMonitor
	if opts.Perf {
		monitor = engine.NewPerfMonitor()
		s.perf = monitor
	}
	size := objc.Send[apple.CGRect](s.native, selBounds).Size
	eopts := engine.Options{Updater: sparkleStatus(), ReadAsset: imageload.ReadAsset, Size: driver.Size{Width: driver.Points(size.Width), Height: driver.Points(size.Height)},
		Environment: s.env, NetworkWatcher: apple.NetworkWatcher{}, EnvProbe: macEnvProbe{}, Perf: monitor, Thread: apple.RaiseThread, Appearance: opts.Appearance, Host: opts.Host,
		Secrets: apple.Keychain{}}
	eopts.SetDirs(engine.AppDirs(opts.ID))
	eopts.UserDir = engine.SystemUserDir(nil)
	macCacheDir = eopts.CacheDir
	s.engine = engine.Start(s, app, eopts)
	s.reportFrameWindow(s.env)
	s.observe()
	if monitor != nil {
		s.hud = newHud(s, monitor)
		s.startTicking()
	}
}

// close stops the surface's frame clock, its observations and its
// engine, then destroys the native components still showing.
func (s *surface) close() {
	if s.closed {
		return
	}
	s.closed = true
	s.panelMotion.Stop()
	s.closeOverlayPanels()
	s.stopOutsideClicks()
	s.closeDialogs()

	s.releaseChildWindows()
	if s.scanner != nil {
		s.scanner.finish(nil, "")
	}
	s.releasePointerIfLocked(false)
	s.stopPointerWatch()
	if clear, ok := nowPlayingClears.Get(); ok {
		clear(s)
	}
	if dockMenu.target == s {
		clearDockMenu()
	}
	if mainMenuSurface == s {
		s.restoreMainMenu()
	}
	s.sensors.Close()
	if closeDisc, ok := discoveryCloses.Get(); ok {
		closeDisc(s)
	}
	delete(surfaces, s)
	s.stopTicking()
	if s.hud != nil {
		s.hud.stop()
	}
	// The run loop holds the link, which holds the surface's view as its target, and so the whole tree.
	invalidate(&s.link)
	s.stopPassTimer()
	if s.wheels.gesture != nil {
		s.wheels.gesture.clearBegan()
		s.wheels.gesture = nil
	}
	s.wheels.momentum = nil
	s.wheels.momentumSwallowed = false
	for _, stop := range s.stops {
		stop()
	}
	s.stops = nil
	if s.engine != nil {
		if s == own && len(forcedQuitEvents) > 0 {
			s.engine.CloseForForcedQuit()
		} else {
			s.engine.Close()
		}
	}
	if releaseAwake, ok := awakeReleases.Get(); ok {
		releaseAwake(s)
	}
	if clearImgs, ok := canvasImageClear.Get(); ok {
		clearImgs(s)
	}
	s.loopback.Close()
	if s.audio != nil {
		s.audio.Close()
		s.audio = nil
	}
	// Its views let go of what they hold, shaders' layers and threads among it; their native views stay where they are and go with the surface's.
	for _, v := range s.views {
		if v != nil {
			s.delete(v, true)
		}
	}
	s.releaseGhosts()
	s.closePopup()
	if s.selHelper != 0 {
		s.selHelper.Send(selRemoveFromSuperview)
		s.selHelper.Send(selRelease)
		s.selHelper = 0
	}
	// Its native objects go with it, and their addresses come back.
	for id, v := range views {
		if v.surface == s && id != s.native {
			delete(views, id)
		}
	}
	delete(menuTargets, s.menuTarget)
	s.window = 0
	if s.test != nil {
		s.test.main.CompareAndSwap(s, nil)
	}
}

// finished is set once the app ends.
var finished bool

// finish ends the app: it closes its windows, stops AppKit's event loop
// and wakes it, so Run returns.
func finish() {
	if finished {
		return
	}
	finished = true
	for s := range surfaces {
		if s.window != 0 && !s.embedded {
			s.closePopup()
			// Close without asking the delegate again.
			s.window.Send(selSetDelegate, objc.ID(0))
			s.window.Send(sel("close"))
		}
	}
	if fn, ok := trayRemoves.Get(); ok {
		fn()
	}
	unregisterHotKeys()
	app := nsApp()
	app.Send(sel("stop:"), objc.ID(0))
	// stop: takes effect after the next event, and a close from the app
	// or a timer is none: post one.
	const applicationDefined = 15
	event := objc.ID(apple.Class("NSEvent")).Send(
		sel("otherEventWithType:location:modifierFlags:timestamp:windowNumber:context:subtype:data1:data2:"),
		uint(applicationDefined), apple.CGPoint{}, uint(0), float64(0), 0, objc.ID(0), int16(0), 0, 0)
	if event != 0 {
		app.Send(sel("postEvent:atStart:"), event, true)
	}
}

// activateApp makes the app active. activateIgnoringOtherApps: is
// deprecated but still the request the system honors soonest, and
// macOS 14's replacement, activate, is asynchronous.
func activateApp() {
	app := objc.ID(apple.Class("NSApplication")).Send(sel("sharedApplication"))
	if objc.Send[bool](app, sel("respondsToSelector:"), sel("activateIgnoringOtherApps:")) {
		app.Send(sel("activateIgnoringOtherApps:"), true)
	} else {
		app.Send(sel("activate"))
	}
}

// mainMenu is the menu bar of an app that sets none, in lang, after AppKit's template: the app menu with About, Check for Updates… where Sparkle runs (startSparkle comes first), Hide, Hide Others, Show All and Quit, then Edit and Window. It leaves out Services, whose one menu AppKit moves into each bar an app sets (registerMenus), so the default bar would keep an empty item; showDefaultMenu registers the Window menu.
//
// Hide and Hide Others carry no key equivalents, and the Window menu has no Minimize, which AppKit gives ⌘M whatever its key: the menu bar takes a key equivalent before the window's keyDown: matches the app's key bindings, so ⌘H, ⌥⌘H and ⌘M would stop reaching an app that binds them and sets no menu, as they reached it before. An app that wants those items and keys sets its menu with the roles, which carry them.
func mainMenu(lang string) objc.ID {
	msgs := locales.In(lang)
	name := apple.BundleName(lang)
	if name == "" {
		name = apple.GoString(objc.ID(apple.Class("NSRunningApplication")).Send(sel("currentApplication")).Send(sel("localizedName")))
	}
	menu := func(title string) objc.ID {
		return objc.ID(apple.Class("NSMenu")).Send(selAlloc).Send(sel("initWithTitle:"), apple.NSString(title))
	}
	item := func(m objc.ID, title, action, key string) objc.ID {
		return m.Send(sel("addItemWithTitle:action:keyEquivalent:"), apple.NSString(title), sel(action), apple.NSString(key))
	}
	separator := func(m objc.ID) {
		m.Send(sel("addItem:"), objc.ID(apple.Class("NSMenuItem")).Send(sel("separatorItem")))
	}
	submenu := func(bar, m objc.ID) {
		it := objc.ID(apple.Class("NSMenuItem")).Send(selNew)
		it.Send(sel("setSubmenu:"), m)
		bar.Send(sel("addItem:"), it)
		it.Send(selRelease)
		m.Send(selRelease)
	}
	bar := menu("")
	app := menu("")
	item(app, msgs.AboutApp(name), "orderFrontStandardAboutPanel:", "")
	if sparkleEnabled && sparkle != 0 {
		separator(app)
		// SPUStandardUpdaterController answers checkForUpdates: and enables the item while no check runs.
		item(app, msgs.CheckForUpdates(), "checkForUpdates:", "").Send(sel("setTarget:"), sparkle)
	}
	separator(app)
	item(app, msgs.HideApp(name), "hide:", "")
	item(app, msgs.HideOthers(), "hideOtherApplications:", "")
	item(app, msgs.ShowAll(), "unhideAllApplications:", "")
	separator(app)
	item(app, msgs.QuitApp(name), "terminate:", "q")
	submenu(bar, app)
	edit := menu(msgs.Edit())
	item(edit, msgs.Undo(), "undo:", "z")
	item(edit, msgs.Redo(), "redo:", "Z")
	separator(edit)
	item(edit, msgs.Cut(), "cut:", "x")
	item(edit, msgs.Copy(), "copy:", "c")
	item(edit, msgs.Paste(), "paste:", "v")
	item(edit, msgs.SelectAll(), "selectAll:", "a")
	submenu(bar, edit)
	window := menu(msgs.Window())
	item(window, msgs.Zoom(), "performZoom:", "")
	separator(window)
	item(window, msgs.BringAllToFront(), "arrangeInFront:", "")
	submenu(bar, window)
	return bar
}

// rebuildDefaultMenu makes the default menu again in lang, and shows it where the old one was shown.
func rebuildDefaultMenu(lang string) {
	nsApp := objc.ID(apple.Class("NSApplication")).Send(sel("sharedApplication"))
	old := defaultMenu
	defaultLanguage, defaultMenu = lang, mainMenu(lang)
	if nsApp.Send(sel("mainMenu")) == old {
		showDefaultMenu()
	}
	old.Send(selRelease)
}

// showDefaultMenu makes the default menu the menu bar, with its Window menu as AppKit's, which lists the windows there.
func showDefaultMenu() {
	nsApp := objc.ID(apple.Class("NSApplication")).Send(sel("sharedApplication"))
	nsApp.Send(sel("setMainMenu:"), defaultMenu)
	if n := objc.Send[int](defaultMenu, sel("numberOfItems")); n > 0 {
		nsApp.Send(sel("setWindowsMenu:"), defaultMenu.Send(selItemAtIndex, n-1).Send(sel("submenu")))
	}
}

// macProbed records which deferred capability groups have been probed at least
// once so subsequent environmentLazy snapshots include their live values.
var macProbed atomic.Uint32

var (
	batteryCacheMu  sync.Mutex
	batteryCacheVal driver.Battery
	batteryCached   bool
	batteryObsOnce  sync.Once
	inputSrcObsOnce sync.Once
)

func readCachedBattery() driver.Battery {
	batteryCacheMu.Lock()
	if batteryCached {
		v := batteryCacheVal
		batteryCacheMu.Unlock()
		return v
	}
	batteryCacheMu.Unlock()
	v := apple.ProcessBattery()
	batteryCacheMu.Lock()
	batteryCacheVal = v
	batteryCached = true
	batteryCacheMu.Unlock()
	return v
}

func updateCachedBattery() {
	v := apple.ProcessBattery()
	batteryCacheMu.Lock()
	batteryCacheVal = v
	batteryCached = true
	batteryCacheMu.Unlock()
}

func ensureBatteryObserver() {
	batteryObsOnce.Do(func() {
		apple.ObserveBattery(func() {
			updateCachedBattery()
			for s := range surfaces {
				s.refresh()
			}
		})
	})
}

func ensureInputSourceObserver() {
	inputSrcObsOnce.Do(func() {
		distributed := objc.ID(apple.Class("NSDistributedNotificationCenter")).Send(sel("defaultCenter"))
		apple.Observe(distributed, apple.Global(carbonPath, "kTISNotifySelectedKeyboardInputSourceChanged"), func(objc.ID) {
			apple.OnMain(func() {
				for s := range surfaces {
					s.refresh()
				}
			})
		})
	})
}

type macEnvProbe struct{}

func (macEnvProbe) ProbeEnv(_ uint32, group driver.EnvLazy, env *driver.Environment) {
	apple.WithPool(func() {
		if group&driver.EnvLazyCamera != 0 {
			has := camera.Available()
			env.Camera = has
			env.ScanCode = has
			env.CameraPreview = has
			if has {
				env.Cameras = camera.Devices()
			}
		}
		if group&driver.EnvLazyGPU != 0 {
			env.GPU = apple.GPUSupported()
			macProbed.Or(uint32(driver.EnvLazyGPU))
		}
		if group&driver.EnvLazyStore != 0 {
			env.Purchases = apple.PurchasesAvailable()
			env.CanRequestReview = apple.ReviewAvailable()
			env.CanUseGameServices = apple.GameServicesAvailable()
			macProbed.Or(uint32(driver.EnvLazyStore))
		}
		if group&driver.EnvLazyCloud != 0 {
			env.CloudStorage = apple.CloudStorageAvailable()
			macProbed.Or(uint32(driver.EnvLazyCloud))
		}
		if group&driver.EnvLazyNotifications != 0 {
			ok := apple.NotificationsAvailable()
			env.ScheduledNotifications = ok
			env.NotificationActions = ok
			env.NotificationReply = ok
			env.NotificationSound = ok
			macProbed.Or(uint32(driver.EnvLazyNotifications))
		}
		if group&driver.EnvLazyQuickLook != 0 {
			env.CanQuickLook = quickLookAvailable()
			macProbed.Or(uint32(driver.EnvLazyQuickLook))
		}
		if group&driver.EnvLazyBattery != 0 {
			env.Battery = readCachedBattery()
			macProbed.Or(uint32(driver.EnvLazyBattery))
			apple.OnMain(ensureBatteryObserver)
		}
		if group&driver.EnvLazyDevice != 0 {
			env.DeviceName, env.DeviceModel = deviceIdentity()
			env.HardwareConcurrency = runtime.NumCPU()
			env.DeviceMemoryGB = apple.PhysicalMemoryGB()
			macProbed.Or(uint32(driver.EnvLazyDevice))
		}
	})
}

// environment returns what AppKit tells about where the app runs, resolving all
// capabilities eagerly (used directly by unit tests).
func (s *surface) environment() driver.Environment {
	return s.buildEnvironment(false)
}

// environmentLazy returns what AppKit tells about where the app runs while
// deferring expensive hardware, framework and IPC probes until first read.
func (s *surface) environmentLazy() driver.Environment {
	return s.buildEnvironment(true)
}

func (s *surface) buildEnvironment(lazy bool) driver.Environment {
	ws := objc.ID(apple.Class("NSWorkspace")).Send(sel("sharedWorkspace"))
	locale, rtl := apple.Locale()
	thermal, lowPower := apple.ProcessPower()
	appearance := apple.GoString(s.native.Send(sel("effectiveAppearance")).Send(sel("name")))
	currentScreen := s.window.Send(sel("screen"))
	if currentScreen == 0 {
		currentScreen = objc.ID(apple.Class("NSScreen")).Send(sel("mainScreen"))
	}
	displays, displayID := displaySnapshot(currentScreen)
	probed := driver.EnvLazy(macProbed.Load())
	var lazyMask driver.EnvLazy

	var deviceName, deviceModel string
	var hardwareConcurrency int
	var deviceMemoryGB float32
	if lazy && probed&driver.EnvLazyDevice == 0 {
		lazyMask |= driver.EnvLazyDevice
	} else {
		deviceName, deviceModel = deviceIdentity()
		hardwareConcurrency = runtime.NumCPU()
		deviceMemoryGB = apple.PhysicalMemoryGB()
	}

	var hasCamera bool
	var cameras []driver.CameraDevice
	if lazy && !camera.Started() {
		lazyMask |= driver.EnvLazyCamera
	} else {
		hasCamera = camera.Available()
		if hasCamera {
			cameras = camera.Devices()
		}
	}

	var gpuOK bool
	if lazy && probed&driver.EnvLazyGPU == 0 {
		lazyMask |= driver.EnvLazyGPU
	} else {
		gpuOK = apple.GPUSupported()
	}

	var purchasesOK, reviewOK, gameOK bool
	if lazy && probed&driver.EnvLazyStore == 0 {
		lazyMask |= driver.EnvLazyStore
	} else {
		purchasesOK = apple.PurchasesAvailable()
		reviewOK = apple.ReviewAvailable()
		gameOK = apple.GameServicesAvailable()
	}

	var cloudOK bool
	if lazy && probed&driver.EnvLazyCloud == 0 {
		lazyMask |= driver.EnvLazyCloud
	} else {
		cloudOK = apple.CloudStorageAvailable()
	}

	var batt driver.Battery
	if lazy && probed&driver.EnvLazyBattery == 0 {
		lazyMask |= driver.EnvLazyBattery
	} else if lazy {
		batt = readCachedBattery()
	} else {
		batt = apple.ProcessBattery()
	}

	var notifOK bool
	if lazy && probed&driver.EnvLazyNotifications == 0 {
		lazyMask |= driver.EnvLazyNotifications
	} else {
		notifOK = apple.NotificationsAvailable()
	}

	var canQuickLook bool
	if !s.embedded && s.window != 0 {
		if lazy && !quickLookLoaded() && probed&driver.EnvLazyQuickLook == 0 {
			lazyMask |= driver.EnvLazyQuickLook
		} else {
			canQuickLook = quickLookAvailable()
		}
	}

	ver := osVersion()
	isolatedWebStore := ver.AtLeast(14, 0)
	return driver.Environment{
		DeviceName:                deviceName,
		DeviceModel:               deviceModel,
		HardwareConcurrency:       hardwareConcurrency,
		DeviceMemoryGB:            deviceMemoryGB,
		Dark:                      strings.Contains(appearance, "Dark"),
		FontScale:                 1,
		ReduceMotion:              objc.Send[bool](ws, sel("accessibilityDisplayShouldReduceMotion")),
		IncreaseContrast:          objc.Send[bool](ws, sel("accessibilityDisplayShouldIncreaseContrast")),
		ScreenReader:              objc.Send[bool](ws, sel("isVoiceOverEnabled")),
		Captions:                  apple.CaptionsEnabled(),
		DifferentiateWithoutColor: objc.Send[bool](ws, sel("accessibilityDisplayShouldDifferentiateWithoutColor")),
		DimFlashingLights:         apple.DimFlashingLightsEnabled(),
		SwitchControl:             objc.Send[bool](ws, sel("isSwitchControlEnabled")),
		ScreenColor:               true,

		DiscoverServices:        true,
		ScanCode:                hasCamera,
		Camera:                  hasCamera,
		CameraPreview:           hasCamera,
		Cameras:                 cameras,
		Speech:                  apple.SpeechAvailable(),
		Speak:                   apple.SpeakAvailable(),
		Audio:                   apple.AudioAvailable(),
		Gamepads:                true,
		GPU:                     gpuOK,
		AudioSchedule:           apple.AudioAvailable(),
		CanSendInput:            true,
		WebInputFeatures:        driver.WebInputFeaturesAll,
		CanLockPointer:          true,
		CanRenderDrawings:       true,
		WideColor:               screenWideColor(currentScreen),
		HasWebView:              true,
		HasIsolatedWebDataStore: isolatedWebStore,
		WebViewCapabilities: driver.WebViewCapabilities{
			IsolatedDataStore:    isolatedWebStore,
			FilterNavigation:     true,
			RestrictSubresources: true,
			HandleSchemes:        true,
			Proxy:                isolatedWebStore,
		},
		SignInWithApple:    apple.AppleSignInAvailable(),
		Purchases:          purchasesOK,
		CanRequestReview:   reviewOK,
		CanUseGameServices: gameOK,
		CloudStorage:       cloudOK,
		RTL:                rtl,
		PixelRatio:         s.backingScale(),
		Locale:             locale,
		LocaleSettings:     apple.LocaleSettings(),
		KeyCodeNames:       s.keyboardCodeNames(),
		Displays:           displays,
		DisplayID:          displayID,
		OS:                 driver.OSMacOS,
		Idiom:              driver.IdiomDesktop,
		OSVersion:          ver,
		TitleBar:           s.titleBarArea(),
		WindowMaterial:     s.material,
		Maximized:          !s.embedded && objc.Send[bool](s.window, sel("isZoomed")),
		FullScreen:         !s.embedded && s.window != 0 && !s.fullScreenEntering && objc.Send[uint](s.window, selStyleMask)&maskFullScreen != 0,
		CanFullScreen:      s.ownWindow(),
		Minimized:          s.window != 0 && objc.Send[bool](s.window, sel("isMiniaturized")),
		WindowFrame:        s.windowFrame(),
		NativeWindow:       s.nativeWindow(),
		Lifecycle:          s.lifecycle(),
		ThermalState:       thermal,
		LowPowerMode:       lowPower,
		Battery:            batt,
		LaunchedAtLogin:    s.opts.LaunchedAtLogin,
		FrontmostApp:       frontmostApp(),
		ClipboardItems:     true,
		ClipboardFiles:     true,
		NowPlaying:         true,

		// Any window of the surface's own turns transparent and leaves the Window menu (look.go); a panel's look is its own.
		CanMakeWindowsTransparent: s.ownWindow(),
		CanSkipTaskbar:            s.ownWindow(),
		// A window or a panel of the surface's own keeps its contents from other processes (look.go).
		CanExcludeFromCapture: !s.embedded && s.window != 0,

		// NSWorkspace says which app is in front to every app.
		CanReadFrontmostApp: true,
		CanReadIdleTime:     true,
		CanWatchPointer:     true,
		CustomCursor:        true,
		HardwareKeyboard:    true,

		// The center serves only an app in a bundle.
		ScheduledNotifications: notifOK,
		NotificationActions:    notifOK,
		NotificationReply:      notifOK,
		NotificationSound:      notifOK,

		// An embedding host owns its window.
		CanSetWindowLevel: !s.embedded && s.window != 0,
		CanPlaceWindows:   !s.embedded && s.window != 0,
		// An embedding host owns its window, and the app's own surface and a tray icon's show in none.
		CanSetWindowWorkspaces: !s.embedded && s.window != 0,
		// The dictionary panel shows over the window the view is in.
		CanLookUp: s.window != 0,
		// The preview panel shows over the window too, where QuickLookUI loads; it takes its files from NSGo's app delegate (quickLookControl), which an embedding host's app does not have.
		CanQuickLook:       canQuickLook,
		CanDockPanels:      !s.hostEmbedded(),
		WindowCapabilities: s.windowCapabilities(),

		// A transparent window or panel draws nothing of its own wherever it is (look.go, newPanel).
		WindowTransparent: s.transparent,

		AudioPlaybackControls: apple.AudioAvailable(),
		Lazy:                  lazyMask,
	}
}

// nativeWindow is the surface's own window's identity (core.Window.NativeHandle): its windowNumber, the CGWindowID ScreenCaptureKit and CGWindowListCopyWindowInfo name it by, and the NSWindow. Windows and panels are created with defer: false, so the number is assigned as they open; a view a host embeds is in the host's window, and the app's own surface and a tray icon's in none of their own.
func (s *surface) nativeWindow() driver.NativeHandle {
	if s.embedded || s.window == 0 || (s.kind != driver.SurfaceWindow && s.kind != driver.SurfacePanel) {
		return driver.NativeHandle{}
	}
	n := objc.Send[int](s.window, sel("windowNumber"))
	if n <= 0 {
		return driver.NativeHandle{}
	}
	return driver.NativeHandle{Kind: driver.NativeHandleAppKit, Handle: uintptr(n), Object: uintptr(s.window)}
}

// lifecycle is the lifecycle of the surface's window, an embedded surface's host window: in the background while the app is hidden or the window is not visible, minimized or covered, active while the app is the active one. The app's own surface, in no window, and a tray icon's take the app's, appLifecycle. A test host's window ignores occlusionState so headless CI runners and occluded desktop test runs stay visible while isVisible is true.
func (s *surface) lifecycle() driver.Lifecycle {
	if s.window == 0 || s.kind == driver.SurfaceTrayIcon {
		return appLifecycle()
	}
	const occlusionVisible = 1 << 1
	app := objc.ID(apple.Class("NSApplication")).Send(sel("sharedApplication"))
	if objc.Send[bool](app, sel("isHidden")) ||
		!objc.Send[bool](s.window, sel("isVisible")) ||
		objc.Send[bool](s.window, sel("isMiniaturized")) ||
		(s.test == nil && objc.Send[uint](s.window, sel("occlusionState"))&occlusionVisible == 0) {
		return driver.LifecycleBackground
	}
	if objc.Send[bool](app, sel("isActive")) {
		return driver.LifecycleActive
	}
	return driver.LifecycleInactive
}

// appLifecycle is whether the app is in use, the embedding app's for an
// embedded surface: in the background while hidden or none of its
// windows shows (minimized or covered), active while it is the active app.
func appLifecycle() driver.Lifecycle {
	const occlusionVisible = 1 << 1
	app := objc.ID(apple.Class("NSApplication")).Send(sel("sharedApplication"))
	switch {
	case objc.Send[bool](app, sel("isHidden")) || objc.Send[uint](app, sel("occlusionState"))&occlusionVisible == 0:
		return driver.LifecycleBackground
	case objc.Send[bool](app, sel("isActive")):
		return driver.LifecycleActive
	}
	return driver.LifecycleInactive
}

// backingScale is the window's pixels per point, or the main screen's
// while the surface is in none.
func (s *surface) backingScale() float32 {
	if s.window != 0 {
		return float32(objc.Send[float64](s.window, sel("backingScaleFactor")))
	}
	if screen := objc.ID(apple.Class("NSScreen")).Send(sel("mainScreen")); screen != 0 {
		return float32(objc.Send[float64](screen, sel("backingScaleFactor")))
	}
	return 2
}

// refresh lays the title bar out again and reports the environment to the
// engine if it changed.
func (s *surface) refresh() {
	if s == nil || s.engine == nil || s.settingPanelFrame {
		return
	}
	s.refreshes.done()
	if lockedPointer.owner == s && !s.canHoldPointer() {
		s.releasePointerIfLocked(true)
	}
	s.layoutTrafficLights()
	env := s.environmentLazy()
	s.reportFrameWindow(env)
	if !env.Equal(s.env) {
		if wait, schedule := s.headroom.hold(s.env, env, time.Now()); wait > 0 {
			if schedule {
				s.later(wait, func() {
					s.headroom.fired()
					s.refresh()
				})
			}
			return
		}
		rescale := env.PixelRatio != s.env.PixelRatio
		darkChanged := env.Dark != s.env.Dark
		redock := s.dock.Edge != driver.WindowPlaceDefault && !slices.Equal(env.Displays, s.env.Displays)
		s.env = env
		s.engine.SetEnvironment(env)
		if darkChanged && s.selecting != nil {
			s.selecting.recolor()
		}
		if rescale {
			s.rescale()
		}
		if redock && objc.Send[bool](s.window, sel("isVisible")) {
			s.placeDockedPanel()
		}
	}
}

// requestRefresh refreshes the surface on the main queue's next turn, once however many requests arrive before then. Notifications that can come in storms request it rather than refresh at once: a display's change of parameters, profile or backing scale, and a camera coming or going.
func (s *surface) requestRefresh() {
	s.refreshes.request(apple.OnMain, func() {
		if !s.closed {
			s.refresh()
		}
	})
}

func (s *surface) reportFrameWindow(env driver.Environment) {
	s.devFrame.record(env)
	visible := s.window != 0 && s.kind != driver.SurfaceTrayIcon && env.Lifecycle != driver.LifecycleBackground
	s.engine.SetFrameWindow(visible, visible && (objc.Send[bool](s.window, sel("isKeyWindow")) || overlayPanelKey(s)))
}

// observe watches what the environment and the back and press-outside
// events come from: accessibility settings, the locale, and the app's
// key and mouse events.
func (s *surface) observe() {
	observeApp()
	if wh := webViews.Load(); wh != nil {
		wh.observeFocus(s)
	}
	s.stops = append(s.stops, func() {
		if s.stopWebFocus != nil {
			s.stopWebFocus()
			s.stopWebFocus = nil
		}
	})
	center := objc.ID(apple.Class("NSNotificationCenter")).Send(sel("defaultCenter"))
	names := []string{"NSWindowDidResizeNotification", "NSWindowDidMoveNotification",
		"NSWindowWillEnterFullScreenNotification", "NSWindowWillExitFullScreenNotification",
		"NSWindowDidChangeScreenNotification", "NSWindowDidChangeScreenProfileNotification",
		"NSWindowDidEnterFullScreenNotification", "NSWindowDidExitFullScreenNotification",
		"NSWindowDidMiniaturizeNotification", "NSWindowDidDeminiaturizeNotification",
		"NSWindowDidBecomeKeyNotification", "NSWindowDidResignKeyNotification", "NSWindowDidChangeOcclusionStateNotification"}
	if s.id != 0 && !s.embedded && s.kind == driver.SurfaceWindow {
		names = append(names, "NSWindowDidBecomeMainNotification")
	}
	for _, name := range names {
		s.stops = append(s.stops, apple.Observe(center, apple.Global(appKitPath, name), func(note objc.ID) {
			if note.Send(sel("object")) != s.window {
				return
			}
			s.childWindowEvent(name)
			if len(overlayPanels) != 0 || s.overlayAreaSent {
				s.syncOverlayPanels()
			}
			if name == "NSWindowWillEnterFullScreenNotification" || name == "NSWindowWillExitFullScreenNotification" {
				// A transition, however it started, settles before an explicit request runs.
				s.fullScreenTransition.busy = true
			}
			switch name {
			case "NSWindowWillEnterFullScreenNotification":
				s.fullScreenEntering = true
			case "NSWindowDidEnterFullScreenNotification", "NSWindowDidExitFullScreenNotification":
				s.fullScreenEntering = false
			}
			if name == "NSWindowDidChangeScreenNotification" || name == "NSWindowDidChangeScreenProfileNotification" || name == "NSWindowDidChangeOcclusionStateNotification" {
				s.requestRefresh()
			} else {
				s.refresh()
			}
			if name == "NSWindowDidEnterFullScreenNotification" || name == "NSWindowDidExitFullScreenNotification" {
				// AppKit lays the bar out again as it leaves full screen, after the notification. A surface closed by then may have let its window go.
				apple.OnMain(func() {
					if !s.closed {
						s.finishFullScreenTransition(name == "NSWindowDidExitFullScreenNotification")
						s.layoutTrafficLights()
						s.refresh()
					}
				})
			}
		}))
	}
	if !s.embedded {
		// The window's appearance lays its title bar out again too.
		w := s.window
		// Kept until the observation ends: an autoreleased key is gone by
		// the time a window the app opened closes.
		key := apple.NSString("effectiveAppearance").Send(sel("retain"))
		w.Send(sel("addObserver:forKeyPath:options:context:"), appObserver, key, uint(0), uintptr(0))
		s.stops = append(s.stops, func() {
			w.Send(sel("removeObserver:forKeyPath:"), appObserver, key)
			key.Send(selRelease)
		})
	}

	// Keys and mouse buttons held as the window stops being key come up for the app: their ups go to the window that is key now, or to none.
	s.stops = append(s.stops, apple.Observe(center, apple.Global(appKitPath, "NSWindowDidResignKeyNotification"), func(note objc.ID) {
		if note.Send(sel("object")) == s.window && !s.settingPanelFrame && !s.keyToPanel() {
			s.commitMarked()
			s.releaseKeys()
			s.releaseMouseButtons()
			s.cancelPan()
		}
	}))

	const keyDown, keyUp, leftDown, leftUp, mouseMoved, leftDragged, rightDown, rightUp, otherDown, otherUp, rightDragged, otherDragged, wheel, flags = 1 << 10, 1 << 11, 1 << 1, 1 << 2, 1 << 5, 1 << 6, 1 << 3, 1 << 4, 1 << 25, 1 << 26, 1 << 7, 1 << 27, 1 << 22, 1 << 12
	handler := objcblock.New(func(_ objc.Block, event objc.ID) objc.ID { return s.filter(event) })
	nsEvent := objc.ID(apple.Class("NSEvent"))
	monitor := nsEvent.Send(sel("addLocalMonitorForEventsMatchingMask:handler:"),
		uint64(keyDown|keyUp|leftDown|leftUp|mouseMoved|leftDragged|rightDown|rightUp|otherDown|otherUp|rightDragged|otherDragged|wheel|flags), handler).Send(sel("retain"))
	handler.Release()
	s.stops = append(s.stops, func() {
		nsEvent.Send(sel("removeMonitor:"), monitor)
		monitor.Send(selRelease)
	})
}

// appObserver hears the key-value changes every surface follows.
var appObserver objc.ID

// observeApp watches, once for every surface, what the environment
// comes from: accessibility settings, the locale and the app's activation,
// hiding and occlusion.
func observeApp() {
	if appObserver != 0 {
		return
	}
	const foundation = "/System/Library/Frameworks/Foundation.framework/Foundation"
	refresh := func(objc.ID) {
		for s := range surfaces {
			s.refresh()
		}
	}
	ws := objc.ID(apple.Class("NSWorkspace")).Send(sel("sharedWorkspace"))
	apple.Observe(ws.Send(sel("notificationCenter")),
		apple.Global(appKitPath, "NSWorkspaceAccessibilityDisplayOptionsDidChangeNotification"), refresh)
	center := objc.ID(apple.Class("NSNotificationCenter")).Send(sel("defaultCenter"))
	apple.Observe(center, apple.Global(foundation, "NSCurrentLocaleDidChangeNotification"), refresh)
	apple.ObserveProcessPower(func() { refresh(0) })
	apple.ObserveMediaAccessibility(func() { refresh(0) })
	apple.ObserveMemoryPressure(func(level driver.MemoryPressure) {
		apple.OnMain(func() {
			for s := range surfaces {
				if s.id == 0 && s.engine != nil && !s.closed {
					s.engine.Dispatch(driver.Event{Kind: driver.EventMemoryPressure, Index: int(level)})
				}
			}
		})
	})
	requestRefresh := func() {
		for s := range surfaces {
			s.requestRefresh()
		}
	}
	for _, name := range []string{"NSApplicationDidBecomeActiveNotification", "NSApplicationDidResignActiveNotification",
		"NSApplicationDidHideNotification", "NSApplicationDidUnhideNotification"} {
		apple.Observe(center, apple.Global(appKitPath, name), refresh)
	}
	apple.Observe(center, apple.Global(appKitPath, "NSApplicationDidChangeOcclusionStateNotification"), func(objc.ID) { requestRefresh() })
	apple.Observe(center, apple.Global(appKitPath, "NSApplicationDidChangeScreenParametersNotification"), func(objc.ID) { requestRefresh() })
	camera.OnChange(requestRefresh)
	appObserver = objc.ID(classObserver).Send(selNew)
	ws.Send(sel("addObserver:forKeyPath:options:context:"), appObserver, apple.NSString("voiceOverEnabled"), uint(0), uintptr(0))
	ws.Send(sel("addObserver:forKeyPath:options:context:"), appObserver, apple.NSString("switchControlEnabled"), uint(0), uintptr(0))
}

// filter sees the app's key, mouse and wheel events before their views
// do, and measures them when a performance monitor does. It turns back
// keys and the back button into EventBack, which it takes, reports presses
// outside to the views that listen, and follows a selection's drag.
// Presses, scrolls and moves that look for their views commit the scroll
// offsets first, as AppKit's hit testing and tracking areas follow the
// bounds. Down presses are taken only by scroll views, to drag their
// indicators or catch a snap: AppKit activates the window and hands the
// others to the views that hit, which move the window or select text
// before their own handling.
func (s *surface) filter(event objc.ID) objc.ID {
	if s.perf == nil || !s.owns(objc.ID(apple.Msg(event, selWindow))) {
		return s.filterEvent(event)
	}
	start := time.Now()
	out := s.filterEvent(event)
	const typeLeftDragged = 6
	dirty := objc.Send[uint](event, sel("type")) == typeLeftDragged
	s.perf.RecordWork(time.Since(start), dirty)
	return out
}

func (s *surface) filterEvent(event objc.ID) objc.ID {
	if !inputAllowed(event) {
		return 0
	}
	if s.window == 0 || !s.owns(objc.ID(apple.Msg(event, selWindow))) || s.engine == nil {
		return event
	}
	const typeLeftDown, typeLeftUp, typeRightDown, typeRightUp, typeMouseMoved, typeLeftDragged, typeRightDragged, typeKeyDown, typeKeyUp, typeFlagsChanged, typeScrollWheel, typeOtherDown, typeOtherUp, typeOtherDragged = 1, 2, 3, 4, 5, 6, 7, 10, 11, 12, 22, 25, 26, 27
	kind := objc.Send[uint](event, sel("type"))
	if lockedPointer.owner == s {
		switch kind {
		case typeMouseMoved, typeLeftDragged, typeRightDragged, typeOtherDragged:
			if motion, ok := pointerLockMotions.Get(); ok {
				motion(s, objc.Send[float64](event, sel("deltaX")), objc.Send[float64](event, sel("deltaY")))
			}
			return 0
		case typeKeyDown:
			if keyName(event) == "escape" {
				s.releasePointerIfLocked(true)
				return 0
			}
		}
	}
	switch kind {
	case typeFlagsChanged:
		s.modifiersChanged(event)
		s.modifierKey(event)
	case typeKeyUp:
		// Not gated by hasKeys: a key whose down was reported comes up wherever the focus went since. The event goes on to AppKit.
		s.keyUp(objc.Send[uint16](event, sel("keyCode")), apple.Modifiers(objc.Send[uint](event, sel("modifierFlags"))))
		if s.keyToOverlayPanel(event) {
			return 0
		}
	case typeMouseMoved:
		// The hovers the move reports and the cursor follow where the
		// content shows.
		s.commitPending()
		s.pick(eventLocation(event), true, true)
	case typeScrollWheel:
		phase, momentum := objc.Send[uint](event, sel("phase")), objc.Send[uint](event, sel("momentumPhase"))
		if momentum == 0 && phase&(phaseBegan|phaseMayBegin) != 0 {
			s.endMomentum()
			s.wheels.taker = nil
		}
		if len(s.armed) > 0 && s.wheelStarts(event) {
			s.commitPending()
		}
		if s.wheelContinues(phase, momentum) {
			if s.wheelEvent(event) {
				return 0
			}
		}
	case typeKeyDown:
		if !s.hasKeys() {
			break
		}
		s.engine.InputModality(driver.ModalityKeyboard)
		if name := keyName(event); name != "" && s.keyDown(objc.Send[uint16](event, sel("keyCode")), name, event, objc.Send[bool](event, sel("isARepeat"))) {
			s.keyMatcher.Reset()
			return 0
		}
		if id, consumed := s.binding(event); consumed {
			if id != 0 {
				s.engine.Dispatch(driver.Event{Kind: driver.EventKey, Count: id})
			}
			return 0
		}
		if s.selectKey(event) {
			return 0
		}
		if s.isBack(event) {
			s.engine.Dispatch(driver.Event{Kind: driver.EventBack})
			return 0
		}
		if s.keyToOverlayPanel(event) {
			return 0
		}
	case typeLeftDown:
		s.engine.InputModality(driver.ModalityPointer)
		s.keyMatcher.Reset()
		s.commitPending()
		s.mouseButtonDown(driver.MouseButtonLeft, event)
		s.pressOutside(event)
		if s.pressScrolls(event) {
			return 0
		}
	case typeLeftDragged:
		if s.dragScrolls(event) || s.selectDrag(event) {
			return 0
		}
	case typeRightDragged, typeOtherDragged:
		s.dragMoved(event)
	case typeLeftUp:
		s.mouseButtonUp(driver.MouseButtonLeft, event)
		s.pick(eventLocation(event), true, false)
		if s.releaseScrolls() || s.selectUp() {
			return 0
		}
	case typeRightDown:
		s.engine.InputModality(driver.ModalityPointer)
		s.keyMatcher.Reset()
		s.commitPending()
		s.mouseButtonDown(driver.MouseButtonRight, event)
		s.pressOutside(event)
	case typeRightUp:
		s.mouseButtonUp(driver.MouseButtonRight, event)
	case typeOtherDown:
		s.engine.InputModality(driver.ModalityPointer)
		s.keyMatcher.Reset()
		s.commitPending()
		btn := macMouseButton(objc.Send[int](event, sel("buttonNumber")))
		heard := s.mouseButtonDown(btn, event)
		if btn == driver.MouseButtonBack && !heard && s.under(event) {
			s.engine.Dispatch(driver.Event{Kind: driver.EventBack})
			return 0
		}
	case typeOtherUp:
		btn := macMouseButton(objc.Send[int](event, sel("buttonNumber")))
		s.mouseButtonUp(btn, event)
	}
	return event
}

// keyFocus returns the view of the surface's that has the keyboard focus itself and hears its keys go down (View.OnKeyDown), or nil.
func (s *surface) keyFocus() *view {
	v := views[s.firstResponder()]
	if v == nil || v.surface != s || !v.events.Has(driver.EventKeyDown) {
		return nil
	}
	return v
}

// heldKey is a key whose down was reported: the view it went to, 0 for none, and the name it reported.
type heldKey struct {
	id   driver.NodeID
	name string
}

// keyDown offers a key going down, code its AppKit key code, to the focused view that hears keys, before the keymap and AppKit, and reports whether it consumed the key. Where no such view has the focus and the surface asked for held keys, it reports the down with ID 0 and consumes nothing, unless a text field or a web page has the keys or an input method composes. A key whose down it reports is recorded, a repeat's too when its first down came before the window was key, so its up reaches the same view.
func (s *surface) keyDown(code uint16, name string, event objc.ID, repeat bool) bool {
	v := s.keyFocus()
	if v == nil && (!s.heldKeys || s.editing() || s.composing()) {
		return false
	}
	var id driver.NodeID
	if v != nil {
		id = v.id
	}
	mods := apple.Modifiers(objc.Send[uint](event, sel("modifierFlags")))
	held, ok := s.keysHeld[code]
	switch {
	case !ok:
		if s.keysHeld == nil {
			s.keysHeld = map[uint16]heldKey{}
		}
		s.keysHeld[code] = heldKey{id, name}
	case !repeat:
		// Its up never came, as AppKit can drop one: report it before the key goes down again.
		s.engine.Dispatch(driver.Event{Kind: driver.EventKeyUp, ID: held.id, Text: held.name, KeyCode: driver.AppKitKeyCode(code), Modifiers: mods})
		s.keysHeld[code] = heldKey{id, name}
	case v == nil:
		// The repeat of a key no view hears changes no key held.
		return false
	}
	if v == nil {
		s.engine.Dispatch(driver.Event{Kind: driver.EventKeyDown, Text: name, KeyCode: driver.AppKitKeyCode(code), Modifiers: mods, Repeat: repeat})
		return false
	}
	return s.engine.DispatchKeyDown(driver.Event{Kind: driver.EventKeyDown, ID: v.id, Text: name, KeyCode: driver.AppKitKeyCode(code), Modifiers: mods, Repeat: repeat})
}

// keyUp reports the up of the key with AppKit key code code, with mods the keys still held, to the view its down went to, if its down was reported.
func (s *surface) keyUp(code uint16, mods driver.Modifiers) {
	held, ok := s.keysHeld[code]
	if !ok {
		return
	}
	delete(s.keysHeld, code)
	s.engine.Dispatch(driver.Event{Kind: driver.EventKeyUp, ID: held.id, Text: held.name, KeyCode: driver.AppKitKeyCode(code), Modifiers: mods})
}

// heldMouseButton is a mouse button whose down was reported: the view it went to (0/nil for none).
type heldMouseButton struct {
	id driver.NodeID
	v  *view
}

// macMouseButton maps an NSEvent buttonNumber (0=Left, 1=Right, 2=Middle, 3=Back, 4=Forward) to a MouseButton.
func macMouseButton(n int) driver.MouseButton {
	switch n {
	case 0:
		return driver.MouseButtonLeft
	case 1:
		return driver.MouseButtonRight
	case 2:
		return driver.MouseButtonMiddle
	case 3:
		return driver.MouseButtonBack
	case 4:
		return driver.MouseButtonForward
	default:
		return driver.MouseButtonNone
	}
}

// mouseViewAt returns the innermost view at window point loc that listens for mouse button down/up events.
func (s *surface) mouseViewAt(loc apple.CGPoint) *view {
	stop := objc.ID(apple.Msg(s.native, selSuperview))
	for n := s.hitAt(loc); n != 0 && n != stop; n = objc.ID(apple.Msg(n, selSuperview)) {
		if v := views[n]; v != nil && v.native == n && v.events.Has(driver.EventMouseDown) {
			return v
		}
	}
	return nil
}

// inSurfaceAt reports whether window point loc falls inside the surface's bounds.
func (s *surface) inSurfaceAt(loc apple.CGPoint) bool {
	if s.native == 0 {
		return false
	}
	p := objc.Send[apple.CGPoint](s.native, selConvertPoint, loc, objc.ID(0))
	b := objc.Send[apple.CGRect](s.native, selBounds)
	return p.X >= 0 && p.Y >= 0 && p.X < b.Size.Width && p.Y < b.Size.Height
}

// surfacePagePointAt converts window point loc to the surface's coordinates.
func (s *surface) surfacePagePointAt(loc apple.CGPoint) driver.Point {
	if s.native == 0 {
		return driver.Point{}
	}
	p := objc.Send[apple.CGPoint](s.native, selConvertPoint, loc, objc.ID(0))
	return driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)}
}

// mouseButtonDown reports btn going down from event to the innermost listening view under the pointer, or with ID 0 when heldMouse is enabled, and returns whether a view heard it.
func (s *surface) mouseButtonDown(btn driver.MouseButton, event objc.ID) bool {
	loc := eventLocation(event)
	mods := apple.Modifiers(objc.Send[uint](event, sel("modifierFlags")))
	clicks := uint32(max(objc.Send[int](event, sel("clickCount")), 1))
	return s.mouseButtonDownAt(btn, loc, mods, clicks)
}

func (s *surface) mouseButtonDownAt(btn driver.MouseButton, loc apple.CGPoint, mods driver.Modifiers, clicks uint32) bool {
	if btn == driver.MouseButtonNone || s.engine == nil {
		return false
	}
	v := s.mouseViewAt(loc)
	if v == nil && (!s.heldMouse || !s.inSurfaceAt(loc)) {
		return false
	}
	if prev, ok := s.mouseHeld[btn]; ok {
		delete(s.mouseHeld, btn)
		s.engine.Dispatch(driver.Event{Kind: driver.EventMouseUp, ID: prev.id, Modifiers: mods, Button: btn})
	}
	if s.mouseHeld == nil {
		s.mouseHeld = map[driver.MouseButton]heldMouseButton{}
	}
	if v != nil {
		s.mouseHeld[btn] = heldMouseButton{id: v.id, v: v}
		p := v.windowPoint(loc)
		v.report(driver.Event{
			Kind:      driver.EventMouseDown,
			Point:     driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)},
			Page:      v.page(loc),
			Modifiers: mods,
			Button:    btn,
			Count:     clicks,
		})
		return true
	}
	s.mouseHeld[btn] = heldMouseButton{}
	s.engine.Dispatch(driver.Event{
		Kind:      driver.EventMouseDown,
		Page:      s.surfacePagePointAt(loc),
		Modifiers: mods,
		Button:    btn,
		Count:     clicks,
	})
	return false
}

// mouseButtonUp reports btn coming up from event to the view its down went to (or the view currently under the pointer if no down was recorded).
func (s *surface) mouseButtonUp(btn driver.MouseButton, event objc.ID) {
	loc := eventLocation(event)
	mods := apple.Modifiers(objc.Send[uint](event, sel("modifierFlags")))
	clicks := uint32(max(objc.Send[int](event, sel("clickCount")), 1))
	s.mouseButtonUpAt(btn, loc, mods, clicks)
}

func (s *surface) mouseButtonUpAt(btn driver.MouseButton, loc apple.CGPoint, mods driver.Modifiers, clicks uint32) {
	if btn == driver.MouseButtonNone || s.engine == nil {
		return
	}
	if h, ok := s.mouseHeld[btn]; ok {
		delete(s.mouseHeld, btn)
		if h.v != nil && h.v.native != 0 && h.v.native.Send(selWindow) != 0 {
			p := h.v.windowPoint(loc)
			h.v.report(driver.Event{
				Kind:      driver.EventMouseUp,
				Point:     driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)},
				Page:      h.v.page(loc),
				Modifiers: mods,
				Button:    btn,
				Count:     clicks,
			})
			return
		}
		s.engine.Dispatch(driver.Event{
			Kind:      driver.EventMouseUp,
			ID:        h.id,
			Page:      s.surfacePagePointAt(loc),
			Modifiers: mods,
			Button:    btn,
			Count:     clicks,
		})
		return
	}
	if v := s.mouseViewAt(loc); v != nil {
		p := v.windowPoint(loc)
		v.report(driver.Event{
			Kind:      driver.EventMouseUp,
			Point:     driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)},
			Page:      v.page(loc),
			Modifiers: mods,
			Button:    btn,
			Count:     clicks,
		})
	}
}

// releaseMouseButtons reports every held mouse button coming up with zero modifiers and clicks as the window stops being key.
func (s *surface) releaseMouseButtons() {
	if s.engine == nil {
		return
	}
	for b := driver.MouseButtonLeft; b <= driver.MouseButtonForward; b++ {
		if h, ok := s.mouseHeld[b]; ok {
			delete(s.mouseHeld, b)
			s.engine.Dispatch(driver.Event{Kind: driver.EventMouseUp, ID: h.id, Button: b})
		}
	}
}

// releaseKeys reports the up of every key whose down was reported, with no modifiers held, as the window stops being key: AppKit sends their ups to another window, or to none.
func (s *surface) releaseKeys() {
	s.keyMatcher.Reset()
	if s.engine == nil {
		return
	}
	for code, held := range s.keysHeld {
		delete(s.keysHeld, code)
		s.engine.Dispatch(driver.Event{Kind: driver.EventKeyUp, ID: held.id, Text: held.name, KeyCode: driver.AppKitKeyCode(code)})
	}
}

// releaseNonModifierKeys reports the up of every non-modifier key whose down was reported, keeping any modifier keys still held. Used when Command comes up because AppKit drops NSEventTypeKeyUp for non-modifier keys released while Command is held (#3567).
func (s *surface) releaseNonModifierKeys(mods driver.Modifiers) {
	if s.engine == nil || len(s.keysHeld) == 0 {
		return
	}
	var codes []uint16
	for code := range s.keysHeld {
		if _, isMod := modifierKeys[code]; !isMod {
			codes = append(codes, code)
		}
	}
	slices.Sort(codes)
	for _, code := range codes {
		held := s.keysHeld[code]
		delete(s.keysHeld, code)
		s.engine.Dispatch(driver.Event{Kind: driver.EventKeyUp, ID: held.id, Text: held.name, KeyCode: driver.AppKitKeyCode(code), Modifiers: mods})
	}
}

// modifierKeys are the AppKit key codes of the modifier keys, with the device-dependent flag that is set while each is down, as flagsChanged reports a modifier going down or up.
var modifierKeys = map[uint16]struct {
	name string
	flag uint
}{
	56: {"shift", 0x02}, 60: {"shift", 0x04}, 59: {"ctrl", 0x01}, 62: {"ctrl", 0x2000},
	58: {"alt", 0x20}, 61: {"alt", 0x40}, 55: {"meta", 0x08}, 54: {"meta", 0x10},
}

// modifierKey reports a modifier key going down or coming up alone, which AppKit sends as flagsChanged, not keyDown or keyUp: its down as keyDown does, while the surface has the keys, and its up, whose flags no longer hold it, wherever the focus went since. When the last Command key comes up, any non-modifier keys still tracked in keysHeld are released too because AppKit suppresses their keyUp events while Command is held (#3567). The event goes on to AppKit whatever a view answers, as no binding takes a modifier alone.
func (s *surface) modifierKey(event objc.ID) {
	code := objc.Send[uint16](event, sel("keyCode"))
	m, ok := modifierKeys[code]
	if !ok {
		return
	}
	flags := objc.Send[uint](event, sel("modifierFlags"))
	if flags&m.flag == 0 {
		mods := apple.Modifiers(flags)
		s.keyUp(code, mods)
		if m.name == "meta" && !mods.Platform {
			s.releaseNonModifierKeys(mods)
		}
		return
	}
	if s.hasKeys() {
		// isARepeat is a key event's alone: a modifier does not repeat.
		s.keyDown(code, m.name, event, false)
	}
}

// hasKeys reports whether the window's keys are the surface's: the
// keyboard focus is in its view, or nothing has it in a window of its
// own.
func (s *surface) hasKeys() bool {
	w := s.focusWindow()
	first := w.Send(sel("firstResponder"))
	if first == 0 || first == w {
		return !s.embedded && w == s.window
	}
	return s.holds(first)
}

// under reports whether a mouse event is over the surface's view.
func (s *surface) under(event objc.ID) bool {
	if !s.embedded {
		return true
	}
	loc := eventLocation(event)
	p := objc.Send[apple.CGPoint](s.native, selConvertPoint, loc, objc.ID(0))
	b := objc.Send[apple.CGRect](s.native, selBounds)
	return p.X >= 0 && p.Y >= 0 && p.X < b.Size.Width && p.Y < b.Size.Height
}

// AppKit key codes of the keys core.NormalizeKey names.
var keyNames = map[uint16]string{
	36: "enter", 76: "enter", 53: "escape", 48: "tab", 49: "space", 51: "backspace", 117: "delete",
	126: "up", 125: "down", 123: "left", 124: "right", 115: "home", 119: "end", 116: "pageup", 121: "pagedown",
	122: "f1", 120: "f2", 99: "f3", 118: "f4", 96: "f5", 97: "f6", 98: "f7", 100: "f8", 101: "f9",
	109: "f10", 103: "f11", 111: "f12",
}

// keyName names a key event's key as driver.NormalizeKey does, without modifiers: a key of keyNames, else its character without Shift or Option in the current layout, or "" for none.
func keyName(event objc.ID) string {
	if name, ok := keyNames[objc.Send[uint16](event, sel("keyCode"))]; ok {
		return name
	}
	return strings.ToLower(apple.GoString(event.Send(sel("charactersByApplyingModifiers:"), uint(0))))
}

// binding returns the ID of the keymap's binding a key event presses, as driver.KeyMatcher decides for the focused view, and whether the event is consumed. It names the press both with "mod", Command here, and with "meta". Keys go to an input method composing text, as arrows choose its candidates.
func (s *surface) binding(event objc.ID) (uint32, bool) {
	if s.composing() {
		s.keyMatcher.Reset()
		return 0, false
	}
	if len(s.keys) == 0 {
		return 0, false
	}
	name := keyName(event)
	if name == "" {
		return 0, false
	}
	return s.keyMatcher.Match(apple.KeyNames(name, objc.Send[uint](event, sel("modifierFlags"))), s.focusKeyUse(),
		objc.Send[bool](event, sel("isARepeat")), time.Now())
}

// isBack reports whether a key event is Escape, Cmd-[ or Option-Left. Escape and Option-Left belong to a text field being edited, whose Escape goes back once the field has had it (input.command).
func (s *surface) isBack(event objc.ID) bool {
	const shift, control, option, command = 1 << 17, 1 << 18, 1 << 19, 1 << 20
	const escape, leftArrow = 53, 123
	mods := objc.Send[uint](event, sel("modifierFlags")) & (shift | control | option | command)
	editing := s.editing()
	switch code := objc.Send[uint16](event, sel("keyCode")); {
	case code == escape && mods == 0, code == leftArrow && mods == option:
		return !editing
	case mods == command:
		return apple.GoString(event.Send(sel("charactersIgnoringModifiers"))) == "["
	}
	return false
}

// composing reports whether an input method is composing text in the
// focused text field.
func (s *surface) composing() bool {
	first := s.firstResponder()
	return first != 0 && objc.Send[bool](first, sel("respondsToSelector:"), sel("hasMarkedText")) &&
		objc.Send[bool](first, sel("hasMarkedText"))
}

// editing reports whether keys go to a text field or a web page.
func (s *surface) editing() bool { return windowEditing(s.focusWindow()) }

// windowEditing reports whether the keys of window w, the app's or AppKit's, go to a text field or a web page.
func windowEditing(w objc.ID) bool {
	first := w.Send(sel("firstResponder"))
	if objc.Send[bool](first, sel("isKindOfClass:"), apple.Class("NSText")) {
		return true
	}
	for n := first; n != 0 && objc.Send[bool](n, sel("isKindOfClass:"), apple.Class("NSView")); n = n.Send(selSuperview) {
		if v := views[n]; v != nil && v.kind == driver.KindWeb {
			return true
		}
	}
	return false
}

// pressOutside reports a mouse down to each view listening for presses
// outside it that neither holds the view hit nor the point.
func (s *surface) pressOutside(event objc.ID) {
	loc := eventLocation(event)
	var hit objc.ID
	at := driver.Point{}
	for _, v := range s.views {
		if v == nil || !v.events.Has(driver.EventPressOutside) || v.native.Send(selWindow) == 0 {
			continue
		}
		if hit == 0 {
			p := objc.Send[apple.CGPoint](s.native, selConvertPoint, loc, objc.ID(0))
			at = driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)}
			if hit = s.hitTestAt(loc, false); hit == 0 {
				hit = s.native
			}
		}
		p := v.windowPoint(loc)
		b := objc.Send[apple.CGRect](v.native, selBounds)
		inside := p.X >= 0 && p.Y >= 0 && p.X < b.Size.Width && p.Y < b.Size.Height
		if inside || objc.Send[bool](hit, sel("isDescendantOf:"), v.native) {
			continue
		}
		s.engine.Dispatch(driver.Event{Kind: driver.EventPressOutside, ID: v.id, Point: at})
	}
}

// alert shows a as a sheet of a visible window, else on its own. The Cancel action answers Escape; its answer goes to the engine as EventAlert.
func (s *surface) alert(a *driver.AlertConfig) {
	alert := objc.ID(apple.Class("NSAlert")).Send(selNew)
	alert.Send(sel("setMessageText:"), apple.NSString(a.Title))
	alert.Send(sel("setInformativeText:"), apple.NSString(a.Message))
	// order[i] is the action of the alert's button i: an action sheet's
	// read in order with the cancel action last, as NSH stacks them.
	order := make([]int, 0, len(a.Actions))
	cancel := -1
	for i, act := range a.Actions {
		if a.Sheet && act.Role == driver.AlertCancel && cancel < 0 {
			cancel = i
			continue
		}
		order = append(order, i)
	}
	if cancel >= 0 {
		order = append(order, cancel)
	}
	escape := false
	for _, i := range order {
		act := a.Actions[i]
		button := alert.Send(sel("addButtonWithTitle:"), apple.NSString(act.Label))
		switch act.Role {
		case driver.AlertCancel:
			button.Send(sel("setKeyEquivalent:"), apple.NSString("\x1b"))
			escape = true
		case driver.AlertDestructive:
			button.Send(sel("setHasDestructiveAction:"), true)
		}
	}
	if a.Cancelable && !escape && len(order) > 0 {
		// Escape closes it without an action: a button that is never
		// seen takes the key.
		hidden := alert.Send(sel("addButtonWithTitle:"), apple.NSString(""))
		hidden.Send(sel("setKeyEquivalent:"), apple.NSString("\x1b"))
		hidden.Send(sel("setHidden:"), true)
	}
	if s.directed {
		alert.Send(sel("layout"))
		s.directTree(alert.Send(sel("window")).Send(sel("contentView")))
	}
	id := a.ID
	answer := func(response int) {
		const firstButton = 1000
		index := response - firstButton
		if index < 0 || index >= len(order) {
			index = -1
		} else {
			index = order[index]
		}
		if !s.closed {
			s.engine.Dispatch(driver.Event{Kind: driver.EventAlert, Count: id, Index: index})
		}
		if s.alerts != nil {
			delete(s.alerts, id)
		}
		alert.Send(selRelease)
	}
	if s.alerts == nil {
		s.alerts = map[uint32]shownAlert{}
	}
	s.alerts[id] = shownAlert{alert, order}
	window := s.panelWindow()
	if window == 0 {
		// Run outside the mount batch, with only one standalone modal loop.
		queueStandaloneAlert(func() {
			if s.closed {
				answer(0)
				return
			}
			activateApp()
			response := objc.Send[int](alert, sel("runModal"))
			alert.Send(selWindow).Send(sel("orderOut:"), objc.ID(0))
			answer(response)
		})
		return
	}
	done := objcblock.New(func(_ objc.Block, response int) { answer(response) })
	alert.Send(sel("beginSheetModalForWindow:completionHandler:"), window, done)
	done.Release()
}

// pasteboardText is NSPasteboardTypeString.
const pasteboardText = "public.utf8-plain-text"

// RegisterFont implements driver.FontRegistrar: CoreText registers it for
// the process.
func (s *surface) RegisterFont(data []byte) error { return apple.RegisterFont(data) }

// Prepare implements core.TextEngine with CoreText.
func (s *surface) Prepare(t *driver.AttributedText) driver.PreparedText {
	return apple.TextEngine{}.Prepare(t)
}

// WordRange implements driver.WordBreaker using Apple's CFStringTokenizer.
func (s *surface) WordRange(text string, offset int) (int, int) {
	return apple.WordRange(text, offset)
}

// NextWord implements driver.WordBreaker using Apple's CFStringTokenizer.
func (s *surface) NextWord(text string, offset int, dir int) int {
	return apple.NextWord(text, offset, dir)
}

var errNativeWindowLost = errors.New("macos: native window lost")

func isWindowDestroyBatch(b *driver.MountBatch) bool {
	return b != nil && len(b.Items) == 1 && b.Items[0].Kind == driver.ItemWindow &&
		b.Items[0].Window() != nil && b.Items[0].Window().Action == driver.WindowDestroy
}

func (s *surface) surfaceEngine() *engine.Engine {
	if eng := s.boundEngine.Load(); eng != nil {
		return eng
	}
	return s.engine
}

// BindEngine implements engine.EngineBinder so the surface retains its Engine
// handle before the first commit without racing against Start/Attach assignment.
func (s *surface) BindEngine(e *engine.Engine) {
	s.boundEngine.Store(e)
}

// BarrierCapabilities implements engine.BarrierReporter.
func (s *surface) BarrierCapabilities() engine.BarrierCapabilities {
	return engine.BarrierCapabilities{Applied: true, Presented: true}
}

// Mount implements engine.Platform.
func (s *surface) Mount(b *driver.MountBatch) {
	s.MountCommit(0, b)
}

// MountCommit implements engine.SequencedMounter.
func (s *surface) MountCommit(seq uint64, b *driver.MountBatch) {
	_ = s.MountCommitErr(seq, b)
}

// MountCommitErr implements engine.SequencedFallibleMounter.
func (s *surface) MountCommitErr(seq uint64, b *driver.MountBatch) error {
	if s.id != 0 && s.kind != driver.SurfaceTrayIcon && s.windowLost.Load() && !isWindowDestroyBatch(b) {
		return &engine.SurfaceFault{Surface: s.id, Op: "mount", Err: errNativeWindowLost}
	}
	// AppKit waits for its save delegate on the main thread. Deliver its
	// decision here so the delegate can return before that thread applies
	// the batch.
	if s.checkingSave.Load() {
		for i := range b.Items {
			if it := &b.Items[i]; it.Kind == driver.ItemSavePreflightAnswer {
				s.saves.Answer(*it)
			}
		}
	}
	driver.RetainBatchDrawings(b)
	if s.batches.PushCommit(seq, b) {
		apple.OnMain(s.applyFn)
	}
	return nil
}

// SetPreferredFrameRate updates the surface's display link on the main thread.
func (s *surface) SetPreferredFrameRate(rate driver.FrameRateRange) {
	apple.OnMain(func() {
		s.preferredRate = apple.CAFrameRateRange(rate)
		s.applyFrameRate()
	})
}

// RequestFrame implements engine.Platform: the app waits for the next
// display frame. Called from the engine goroutine, it hops to the main
// thread, where the display link lives, only to start the clock or bring
// it to the full rate: an app asking every frame keeps the clock running,
// and its next tick serves the frame.
func (s *surface) RequestFrame() {
	s.frameWanted.Store(true)
	if !s.fullRate.Load() {
		apple.OnMain(s.startTicking)
	}
}

func (s *surface) apply(b *driver.MountBatch) {
	s.devGeometry.Begin(b.GeometryVersion)
	defer func() { s.devGeometry.End(); s.reportGeometry() }()
	defer func() { s.openFrame = driver.WindowFrame{} }()
	var restored []func()
	defer func() {
		for _, done := range restored {
			done()
		}
	}()
	s.batch++
	var focus []driver.MountItem
	var lb *layoutBatch
	if b.LayoutAnimation != nil && !s.motionReduced() {
		lb = &layoutBatch{Animation: b.LayoutAnimation, Created: map[driver.NodeID]bool{}, Deleted: map[objc.ID]bool{}}
	}
	// Row frames and their anchoring scroll must reach the display in the same transaction.
	if apple.Msg(s.native, selWindow) != 0 {
		s.inTransaction = true
		apple.BeginWithoutAnimation()
		defer func() {
			s.inTransaction = false
			apple.EndTransaction()
		}()
	}
	for i := range b.Items {
		it := &b.Items[i]
		switch it.Kind {
		case driver.ItemPictureInPictureCommand:
			if it.Count == driver.PictureInPictureRestored {
				restored = append(restored, apple.PictureInPictureRestoreCompletion(uint32(it.Before)))
			} else if int(it.ID) < len(s.views) {
				if v := s.views[it.ID]; v != nil && v.video != nil {
					v.video.PictureInPictureCommand(it.Count)
				}
			}
			continue
		case driver.ItemCreate:
			for len(s.views) <= int(it.ID) {
				s.views = append(s.views, nil)
			}
			s.views[it.ID] = s.create(it.View, it.ID)
			if lb != nil {
				lb.Created[it.ID] = true
			}
			continue
		case driver.ItemAnimation:
			s.animator.Apply(it.Animation())
			continue
		case driver.ItemAlert:
			if fn, ok := alerts.Get(); ok {
				fn(s, it.Alert())
			}
			continue
		case driver.ItemDismissKeyboard:
			if s.hasKeys() {
				s.window.Send(selMakeFirstResponer, objc.ID(0))
			}
			continue
		case driver.ItemInputSource:
			setInputSource(it.Value)
			continue
		case driver.ItemSensor:
			if handle, ok := sensorRuns.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemDiscovery:
			if handle, ok := discoveries.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemSpeech:
			if handle, ok := speeches.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemAuthSession:
			if handle, ok := authSessions.Get(); ok {
				handle(s, it.Count, *it.Auth())
			}
			continue
		case driver.ItemSpeak:
			if handle, ok := speaks.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemWebCookies:
			if wh := webViews.Load(); wh != nil {
				wh.cookies(it.Count, *it.Cookies(), s.engine.Dispatch)
			}
			continue
		case driver.ItemNowPlaying:
			if handle, ok := nowPlayings.Get(); ok {
				handle(s, it.Count, it.NowPlaying())
			}
			continue
		case driver.ItemAudio:
			if handle, ok := audios.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemSetClipboard:
			generalWrite.setClipboard(generalPasteboard(), it.Value, it.On)
			continue
		case driver.ItemClearClipboard:
			generalWrite.clearClipboard(generalPasteboard(), it.Value)
			continue
		case driver.ItemClearTextSelection:
			s.clearSelection()
			continue
		case driver.ItemSetClipboardItems:
			items, _ := it.Data().([]driver.ClipboardItem)
			err := writeClipboardItems(generalPasteboard(), items)
			if it.Count != 0 {
				s.engine.Dispatch(driver.Event{Kind: driver.EventClipboard, Count: it.Count, Data: driver.ClipboardResult{Err: err}})
			}
			continue
		case driver.ItemSetClipboardFiles:
			paths, _ := it.Data().([]string)
			err := writeClipboardFiles(generalPasteboard(), paths)
			if it.Count != 0 {
				s.engine.Dispatch(driver.Event{Kind: driver.EventClipboard, Count: it.Count, Data: driver.ClipboardResult{Err: err}})
			}
			continue
		case driver.ItemReadClipboard:
			s.readClipboard(it)
			continue
		case driver.ItemDiskSpace:
			if handle, ok := diskSpaces.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemSetClipboardImage:
			if set, ok := clipboardImages.Get(); ok {
				if data, ok := it.Data().([]byte); ok {
					set(data)
				}
			}
			continue
		case driver.ItemOpenURL:
			s.openURL(it.Value, it.Count)
			continue
		case driver.ItemPointerLock:
			if handle, ok := pointerLocks.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemLookUp, driver.ItemQuickLook:
			if handle, ok := quickLooks.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemCheckForUpdates:
			if it.UpdatePreference() != nil {
				s.setUpdatePreference(it.UpdatePreference())
			} else {
				s.checkForUpdates(it.On, it.Count)
			}
			continue
		case driver.ItemNotificationPermission, driver.ItemShowNotification, driver.ItemCloseNotification, driver.ItemBadge, driver.ItemTaskProgress:
			if handle, ok := notifications.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemBiometricAvailability, driver.ItemBiometricAuthenticate:
			if handle, ok := biometrics.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemPermission:
			if handle, ok := permissions.Get(); ok {
				handle(s, it.Count, *it.Permission())
			}
			continue
		case driver.ItemSignInWithApple, driver.ItemAppleCredentialState:
			if handle, ok := appleSignIns.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemPurchase:
			if handle, ok := purchases.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemRequestReview:
			if handle, ok := reviews.Get(); ok {
				handle()
			}
			continue
		case driver.ItemKeepAwake, driver.ItemReleaseAwake:
			if handle, ok := awakes.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemReleaseOffscreen:
			if rel, ok := offscreenReleases.Get(); ok {
				rel(it.OffscreenID)
			}
			continue
		case driver.ItemScanCode, driver.ItemTakePhoto:
			if handle, ok := cameras.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemPickImages, driver.ItemPickFiles, driver.ItemPickDirectories,
			driver.ItemOpenDirectory, driver.ItemReleaseDirectory, driver.ItemPickScreenColor,
			driver.ItemOpenFile, driver.ItemRevealFile, driver.ItemTrashFile, driver.ItemShare, driver.ItemSaveFile:
			if handle, ok := filePickers.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemInstallPackage:
			s.engine.Dispatch(driver.NoPackageInstaller(it.Count))
			continue
		case driver.ItemCapture:
			if handle, ok := captures.Get(); ok {
				handle(s, it.ID, it.Count)
			}
			continue
		case driver.ItemRenderDrawing:
			if rd, ok := renderDrawings.Get(); ok {
				rd(s, it.Count, it.RenderDrawing())
			} else {
				s.engine.Dispatch(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoDrawingRenderer})
			}
			continue
		case driver.ItemSavePreflightAnswer:
			s.saves.Answer(*it)
			continue
		case driver.ItemPopupMenu:
			s.popupMenu(it.Menu(), it.Point, it.Count)
			continue
		case driver.ItemAppearance:
			s.appearance = it.Appearance
			s.applyAppearance()
			continue
		case driver.ItemDirection:
			changed := !s.directed || s.rtl != it.RTL
			s.rtl, s.directed = it.RTL, true
			s.directTree(s.native)
			if changed {
				for _, v := range s.views {
					if v != nil && v.sc != nil {
						v.updateOverlay()
					}
				}
			}
			// An embedding host owns its menu bar and its languages.
			if !s.embedded {
				pinned := ""
				if it.Forced {
					pinned = it.Language
				}
				apple.PinLanguage(pinned)
			}
			if it.Language != s.language {
				s.language = it.Language
				if !s.embedded {
					s.relabelMenus()
				}
			}
			s.directMenu(s.menu)
			if !s.embedded && defaultMenu != 0 {
				s.directMenu(defaultMenu)
			}
			if dockMenu.target == s && dockMenu.menu != 0 {
				s.directMenu(dockMenu.menu)
			}
			continue
		case driver.ItemQuit:
			// A test's app leaves its quit to the test's model (App.Quits): the test host's loop runs the test's other apps and the test itself.
			if !s.embedded && s.test == nil {
				apple.OnMain(finish)
			}
			continue
		case driver.ItemQuitResponse:
			if !s.embedded && s.test == nil && it.Count == quitRequestID && quitPending {
				quitPending = false
				if it.On {
					apple.OnMain(finish)
				}
			}
			continue
		case driver.ItemOpenSurface:
			s.openSurface(*it.Surface())
			continue
		case driver.ItemTray:
			if fn, ok := trayApplies.Get(); ok {
				fn(s, *it.Tray())
			}
			continue
		case driver.ItemTrayMenu:
			if fn, ok := trayMenus.Get(); ok {
				fn(s, it.Tray().ID, it.Menu(), it.Count)
			}
			continue
		case driver.ItemHotKeys:
			s.hotKeys(it.Keys())
			continue
		case driver.ItemDock:
			setDock(it.On)
			continue
		case driver.ItemSetLaunchAtLogin:
			setLaunchAtLogin(it.On)
			continue
		case driver.ItemCursorPoint:
			p, ok := cursorPoint()
			s.engine.Dispatch(driver.Event{Kind: driver.EventCursorPoint, Count: it.Count, Point: p, Finished: ok})
			continue
		case driver.ItemIdleTime:
			d, ok := idleTime()
			s.engine.Dispatch(driver.Event{Kind: driver.EventIdleTime, Count: it.Count, Duration: d, Finished: ok})
			continue
		case driver.ItemWatchPointer:
			s.setPointerWatch(it.On)
			continue
		case driver.ItemLaunchAtLogin:
			s.engine.Dispatch(driver.Event{Kind: driver.EventLaunchAtLogin, Count: it.Count, Finished: launchesAtLogin()})
			continue
		case driver.ItemImageInfo:
			if handle, ok := imageSizes.Get(); ok {
				handle(s, it)
			}
			continue
		case driver.ItemKeepImage:
			if !s.closed {
				if keep, ok := canvasImageKeeps.Get(); ok {
					keep(s, it.Value)
				}
			}
			continue
		case driver.ItemReleaseImage:
			if rel, ok := canvasImageReleases.Get(); ok {
				rel(s, it.Value)
			}
			continue
		case driver.ItemImageCacheLimit:
			if lim, ok := canvasImageLimit.Get(); ok {
				lim(it.Bytes)
			}
			continue
		case driver.ItemTrimMemory:
			apple.TrimImageCache()
			if trim, ok := canvasImageTrim.Get(); ok {
				trim()
			}
			continue
		case driver.ItemAnnounce:
			announce(it.Value)
			continue
		case driver.ItemKeymap:
			started := it.HeldKeys && !s.heldKeys
			s.keys, s.heldKeys, s.heldMouse = it.Keys(), it.HeldKeys, it.HeldMouseButtons
			s.keyMatcher.SetKeymap(it.Keys())
			if started {
				ensureInputSourceObserver()
				s.refresh()
			}
			continue
		case driver.ItemTitle, driver.ItemWindow, driver.ItemMenu, driver.ItemDockMenu, driver.ItemRecentFile:
			if it.Kind == driver.ItemWindow && it.Window().Action == driver.WindowDestroy {
				// Nothing follows the surface's last item.
				s.destroy()
				return
			}
			// An embedding host owns its window and menu bar.
			if !s.embedded {
				s.chromeItem(it)
			}
			continue
		case driver.ItemStatusBar, driver.ItemBackUnhandled, driver.ItemBackPreview, driver.ItemHistory:
			continue
		}
		if int(it.ID) >= len(s.views) || s.views[it.ID] == nil {
			if it.Kind == driver.ItemCanvas {
				it.Drawing.Release()
			}
			continue
		}
		v := s.views[it.ID]
		switch it.Kind {
		case driver.ItemDelete:
			if v.screen != nil {
				v.screen = nil
				s.searchDirty = true
			}
			v.up = nil
			if p := overlayPanelOf(v); p != nil {
				p.close()
			}
			s.repick = true
			kept := s.vanish(v, lb)
			s.delete(v, kept)
			if v.kind == driver.KindModal {
				s.modalGone(v)
				s.engine.Dispatch(driver.Event{Kind: driver.EventModalDismissed, ID: v.id})
			}
		case driver.ItemRemove:
			v.up = nil
			if p := overlayPanelOf(v); p != nil {
				p.close()
			}
			s.repick = true
			apple.Msg(v.native, selRemoveFromSuperview)
		case driver.ItemInsert:
			v.up = s.views[it.Parent]
			parent := s.views[it.Parent].childHost()
			// An overlay shown past the window is in its panel, over what
			// the window shows.
			if it.Before == 0 || adopted(s.views[it.Before]) {
				apple.Msg(parent, selAddSubview, uintptr(v.native))
			} else {
				const below = ^uintptr(0) // NSWindowBelow (-1)
				apple.Msg(parent, selAddSubviewPositioned, uintptr(v.native), below, uintptr(s.views[it.Before].native))
			}
			s.repick = true
			if v.kind == driver.KindModal && !v.presented {
				v.presented = true
				s.presenting = append(s.presenting, v)
				s.modalCame(v)
			}
			s.appear(v, lb, it.Parent)
		case driver.ItemFrame:
			s.setFrame(v, it, lb)
			s.repick = true
		case driver.ItemMatch:
			s.match(v, s.views[it.Before], lb)
		case driver.ItemOverflow:
			v.overflow, v.transformedKids = it.Frame, it.Transformed
		case driver.ItemViewStyle:
			prev := v.viewStyle()
			if prev.Cursor != it.ViewStyle.Cursor || !prev.CursorImage.Equal(it.ViewStyle.CursorImage) || prev.Hidden != it.ViewStyle.Hidden {
				s.repick = true
			}
			if prev.Hidden != it.ViewStyle.Hidden && (v.screen != nil || s.toolbarSearch != nil) {
				s.searchDirty = true
			}
			v.style = it.ViewStyle
			if v.layout != nil {
				// A rounded text's layer takes its exact frame (sizeContent).
				v.sizeContent()
			}
			if apple.UsesFilters(it.ViewStyle) {
				v.native.Send(sel("setLayerUsesCoreImageFilters:"), true)
			}
			v.setBackdrop(it.ViewStyle)
			v.updateTransformTransition(*prev)
			v.restyleWith(true)
			if it.ViewStyle.Hidden != prev.Hidden {
				var hidden uintptr
				if it.ViewStyle.Hidden {
					hidden = 1
				}
				apple.Msg(v.native, selSetHidden, hidden)
			}
			if v.image != nil {
				v.image.SetStyle(it.ViewStyle)
			}
		case driver.ItemImage:
			if v.image != nil {
				v.image.Configure(it.Image())
				s.images = append(s.images, v)
			}
		case driver.ItemScreen:
			sc := it.Screen()
			if v.screen == nil {
				v.screen = &screenState{}
			}
			v.screen.headerHidden = sc.HeaderHidden
			v.screen.search = cloneScreenSearch(sc.Search)
			s.searchDirty = true
		case driver.ItemModal:
			v.animation = it.Modal().Animation
		case driver.ItemWeb:
			if wh := webViews.Load(); wh != nil {
				wh.configure(v, it.Web())
			}
		case driver.ItemWebCommand:
			if wh := webViews.Load(); wh != nil {
				wh.command(v, it)
			}
		case driver.ItemVideo:
			if vh := videos.Load(); vh != nil {
				vh.configure(v, it.Video())
			}
		case driver.ItemVideoSeek:
			if vh := videos.Load(); vh != nil {
				vh.seek(v, it.Time)
			}
		case driver.ItemNative:
			if nh := natives.Load(); nh != nil {
				nh.configure(s, v, it.Native())
			}
		case driver.ItemNativeCommand:
			if nh := natives.Load(); nh != nil {
				nh.command(v, it.Value, it.Data())
			}
		case driver.ItemCanvas:
			if ch := canvases.Load(); ch != nil {
				ch.apply(s, v, it.Drawing)
			} else {
				it.Drawing.Release()
			}
		case driver.ItemGPU:
			if v.kind == driver.KindGPU && it.GPU() != nil {
				if g := gpus.Load(); g != nil {
					g.newView(v, *it.GPU())
				}
			}
		case driver.ItemShader:
			if sh := shaders.Load(); sh != nil {
				if v.kind == driver.KindShader && it.Shader() != nil && it.Shader().Role == driver.ShaderFill {
					sh.setShader(s, v, it.Shader())
				} else {
					sh.setEffect(s, v, it.Shader())
				}
			}
		case driver.ItemShaderTransition:
			if sh := shaders.Load(); sh != nil {
				sh.startTransition(s, v)
			}
		case driver.ItemShaderInput:
			if sh := shaders.Load(); sh != nil {
				sh.shaderInput(s, v)
			}
		case driver.ItemScrollTo:
			if v.sc != nil {
				v.scrollTo(it.Point, it.Animated)
			} else if v.input != nil {
				v.scrollInputTo(it.Point, it.Animated)
			}
		case driver.ItemScrollBy:
			if v.sc != nil {
				v.scrollBy(it.Point)
			}
		case driver.ItemZoomTo:
			if v.sc != nil {
				v.zoomTo(it.Zoom(), it.Animated)
			}
		case driver.ItemStickyCells:
			if v.sc != nil {
				v.setSticky(it.Sticky())
			}
		case driver.ItemViewProps:
			wasBeyond := v.viewProps().BeyondWindow
			v.setProps(it.ViewProps)
			p := it.ViewProps
			if p.BeyondWindow != wasBeyond {
				if p.BeyondWindow {
					s.beyondCount++
				} else {
					s.beyondCount--
				}
				s.overlayDirty = true
			}
			v.windowDrag, v.activation, v.area, v.selectable = p.WindowDrag, p.PanActivation, p.SelectionArea, p.Selectable
			v.scrollTarget = p.ScrollTarget
			v.selActions = p.SelectionActionList()
			v.disabled = p.Disabled
			if v.disabled && s.dragTarget == v {
				s.enter(nil)
			}
			s.repick = true
			if v.selColor != p.SelectionColor {
				v.selColor = p.SelectionColor
				v.updateSelectionLayer()
			}
		case driver.ItemEvents:
			v.setEvents(it.Events)
			if !v.events.Has(driver.EventFileDrop) && s.dragTarget == v {
				s.enter(nil)
			}
			v.updateAccessibility()
			s.repick = true
		case driver.ItemAccessibilityLabel:
			v.setLabel(it.Value)
		case driver.ItemAccessibilityFocus:
			v.focusAccessibilityNode(it.Value)
		case driver.ItemText:
			v.layout.Release()
			v.layout, _ = it.Text.Layout.(*apple.Layout)
			v.box = it.Text.Content
			v.sizeContent()
			if driver.HasSpanCursor(v.spans) || driver.HasSpanCursor(it.Text.Spans) || v.selects() {
				s.repick = true // the cursor over a still pointer may change with the spans or glyphs
			}
			v.spans = it.Text.Spans
			v.textChanged(it.Text.Text)
			v.updateTextBackgrounds()
			if v.selEnd > v.selStart || v.selectionLayer != 0 {
				v.updateSelectionLayer()
			}
			v.redraw()
		case driver.ItemInput:
			v.configure(it.Input())
		case driver.ItemInputValue:
			v.input.value(it.Value, it.Count)
		case driver.ItemSelection:
			if v.input != nil {
				v.input.setSelection(it.Selection)
			}
		case driver.ItemScrollConfig:
			v.configureScroll(it.Scroll())
		case driver.ItemScrollContent:
			v.setContent(it.Size)
		case driver.ItemFocus, driver.ItemBlur:
			focus = append(focus, *it)
		}
	}
	prevRoot := s.root
	s.root = b.Root
	if root := s.views[b.Root]; objc.ID(apple.Msg(root.native, selSuperview)) != s.native {
		apple.Msg(s.native, selAddSubview, uintptr(root.native))
		s.directTree(root.native)
		s.overlayDirty = true
	}
	s.finish()
	if s.overlayDirty || !s.overlayAreaSent || prevRoot != b.Root || s.beyondCount > 0 || len(overlayPanels) > 0 {
		s.syncOverlayPanels()
	}
	for _, it := range focus {
		if v := s.views[it.ID]; v != nil {
			if it.Kind == driver.ItemFocus {
				v.focus()
			} else {
				v.blur()
			}
		}
	}
	s.revisit()
	s.refreshSelection()
	if s.searchDirty {
		s.searchDirty = false
		s.syncWindowSearch()
	}
	if s.repick {
		s.repick = false
		if !s.panelRepick && s.panelRepickAfter == 0 {
			s.contentMoved(false)
		}
	}
	if lb != nil || s.animator.HasPending() || len(s.stickyBound) > 0 {
		if s.inTransaction {
			if lb != nil {
				s.stepMotions(s.clock())
			}
			s.applyAnimated()
		} else {
			apple.WithoutAnimation(func() {
				if lb != nil {
					s.stepMotions(s.clock())
				}
				s.applyAnimated()
			})
		}
	}
	if sh := shaders.Load(); sh != nil {
		sh.drawShaders(s)
	}
	if s.animator.Running() || len(s.transitions) > 0 {
		s.startTicking()
	}
	s.reshadow()
	if s.showFirst {
		s.showFirst = false
		if s.kind == driver.SurfacePanel {
			s.showPanel(0, driver.Bounds{}, driver.WindowPlaceDefault, driver.WindowAlignCenter)
		} else {
			s.orderFront()
			if s.fullScreenTransition.next != nil {
				s.finishFullScreenTransition(false)
			}
		}
	}
	if s.panelRepick {
		s.panelRepick = false
		s.pickHere()
	}
}

// finish starts what a batch asked for once its frames are set: image
// loads at the views' sizes and modals' entrances.
func (s *surface) finish() {
	s.startImages()
	for _, v := range s.presenting {
		if s.views[v.id] == v && v.native.Send(selSuperview) != 0 {
			id := v.id
			shown := func() {
				if int(id) < len(s.views) && s.views[id] == v {
					s.engine.Dispatch(driver.Event{Kind: driver.EventModalShown, ID: id})
				}
			}
			if s.navigating(v.up) {
				shown()
			} else {
				h := objc.Send[apple.CGRect](v.native.Send(selSuperview), selBounds).Size.Height
				apple.AnimateIn(v.native.Send(selLayer), v.animation, h, apple.ScreenRate(v.native), s.motionReduced(), shown)
			}
		}
	}
	clear(s.presenting)
	s.presenting = s.presenting[:0]
}

// startImages starts the image loads a batch or a frame's layout asked
// for, at the views' new sizes.
func (s *surface) startImages() {
	s.images = apple.StartImages(s.images, float64(s.env.PixelRatio), func(v *view) bool {
		return s.views[v.id] == v
	}, func(v *view, scale float64) { v.image.Start(scale) })
}

func (v *view) viewStyle() *driver.ViewStyle {
	if v.style == nil {
		return &driver.ZeroViewStyle
	}
	return v.style
}

func (v *view) drawnStyle() *driver.ViewStyle {
	if v.drawn == nil {
		return &driver.ZeroViewStyle
	}
	return v.drawn
}

func (v *view) viewProps() *driver.ViewProps {
	if v.props == nil {
		return &driver.ZeroViewProps
	}
	return v.props
}

func (s *surface) create(kind driver.ViewKind, id driver.NodeID) *view {
	// A new view has the default style and no props or events: the core
	// sends them only when they differ.
	v := &view{surface: s, id: id, kind: kind, style: &driver.DefaultViewStyle,
		drawn: &driver.DefaultViewStyle, props: &driver.ZeroViewProps, born: s.batch}
	switch kind {
	case driver.KindScroll:
		v.native = objc.ID(apple.Msg(objc.ID(classScroll), selNew))
		apple.Msg(v.native, selSetWantsLayer, 1)
		v.newScroll()
	case driver.KindInput:
		v.native = objc.ID(apple.Msg(objc.ID(classInput), selNew))
		v.newInput()
		if s.inputs == nil {
			s.inputs = map[*view]struct{}{}
		}
		s.inputs[v] = struct{}{}
	default:
		v.native = objc.ID(apple.Msg(objc.ID(classView), selNew))
	}
	apple.Msg(v.native, selSetWantsLayer, 1)
	if v.content == 0 {
		v.content = v.native
	}
	switch kind {
	case driver.KindImage:
		if newImage, ok := images.Get(); ok {
			v.image = newImage(v)
		}
	case driver.KindWeb:
		if wh := webViews.Load(); wh != nil {
			wh.create(v)
		}
	case driver.KindVideo:
		if vh := videos.Load(); vh != nil {
			vh.create(v)
		}
	case driver.KindShader:
		if sh := shaders.Load(); sh != nil {
			sh.newView(v)
		}
	case driver.KindText:
		v.updateAccessibility() // a text is an element without props
	}
	s.directTree(v.native)
	views[v.native] = v
	return v
}

// delete releases v; kept leaves its native where it is, going away.
func (s *surface) delete(v *view, kept bool) {
	if v.input != nil {
		v.input.commitMarked(v.input.editor())
	}
	if !kept && !s.inGhost(v.native) {
		apple.Msg(v.native, selRemoveFromSuperview)
	}
	s.animator.Forget(v.id)
	delete(s.motions, v)
	delete(s.transitions, v)
	delete(s.live, v)
	delete(s.armed, v)
	delete(s.inputs, v)
	if v.sc != nil {
		s.forgetScroll(v)
	}
	if s.dragTarget == v {
		s.dragTarget = nil
	}
	if v.component != nil {
		if nh := natives.Load(); nh != nil {
			nh.close(v)
		}
	}
	layer := objc.ID(apple.Msg(v.native, selLayer))
	apple.ForgetTransform(layer)
	apple.ForgetDecor(layer)
	if v.viewProps().BeyondWindow {
		s.beyondCount--
		s.overlayDirty = true
	}
	if v.rasterStep > 1 {
		s.scaledCount--
		v.rasterStep = 0
	}
	v.forgetContent()
	if ch := canvases.Load(); ch != nil {
		ch.releaseView(v)
	}
	v.releaseAXBar()
	if sh := shaders.Load(); sh != nil {
		sh.release(s, v)
	}
	if g := gpus.Load(); g != nil && v.gpu != nil {
		g.release(s, v)
	}
	if v.content != v.native {
		apple.ForgetHolder(objc.ID(apple.Msg(v.content, selLayer)))
		if v.sc == nil {
			delete(views, v.content)
		}
	}
	v.layout.Release()
	if v.image != nil {
		v.image.Close()
	}
	if v.web != nil {
		if wh := webViews.Load(); wh != nil {
			wh.close(v)
		}
	}
	if v.video != nil {
		if vh := videos.Load(); vh != nil {
			vh.close(v)
		}
	}
	if v.hover != 0 {
		apple.Msg(v.hover, selRelease)
	}
	delete(views, v.native)
	if in := v.input; in != nil {
		in.stopObservingScroll()
		delete(views, in.field)
		delete(views, in.host)
	}
	apple.Msg(v.native, selRelease)
	delete(s.movers, v)
	delete(s.inside, v)
	s.views[v.id] = nil
}

func (v *view) setEvents(m driver.EventMask) {
	// A view that stops hearing the pointer leave while the pointer is over
	// it leaves now, while it still hears it: the core keeps the hover it
	// last heard, which a button whose selected look drops its hover style
	// would show again once deselected, with the pointer long gone. The next
	// pick enters it again if it still hears hovers and the pointer stays.
	if v.over && !m.Has(driver.EventMouseLeave) {
		v.over = false
		delete(v.surface.inside, v)
		v.mouseAt(driver.EventMouseLeave, v.surface.windowMouseLocation())
	}
	if v.input != nil {
		v.input.fs.Events = m
	}
	v.events = m
	moves := m.Has(driver.EventMouseMove)
	wantHover := moves || m.Has(driver.EventMouseEnter) || m.Has(driver.EventMouseLeave)
	if moves {
		v.surface.movers[v] = struct{}{}
	} else {
		delete(v.surface.movers, v)
	}
	if v.kind == driver.KindScroll { // its tracking area reports hovers and moves
		return
	}
	if v.hover != 0 && (!wantHover || v.moves != moves) {
		apple.Msg(v.native, selRemoveTrackingArea, uintptr(v.hover))
		apple.Msg(v.hover, selRelease)
		v.hover = 0
	}
	if wantHover && v.hover == 0 {
		v.hover, v.moves = trackingArea(v.native, moves), moves
	}
}

// trackingArea adds a tracking area over view's visible rect, reporting the pointer entering and leaving it and, if moves, moving within it, whether or not the app or window is active, as Windows, Linux and the web follow the pointer in a background window.
func trackingArea(view objc.ID, moves bool) objc.ID {
	const enteredAndExited, mouseMoved, activeAlways, inVisibleRect = 0x01, 0x02, 0x80, 0x200
	options := uint(enteredAndExited | activeAlways | inVisibleRect)
	if moves {
		options |= mouseMoved
	}
	area := objc.ID(apple.Msg(objc.ID(apple.Class("NSTrackingArea")), selAlloc)).Send(
		sel("initWithRect:options:owner:userInfo:"), apple.Rect(0, 0, 0, 0), options, view, objc.ID(0))
	apple.Msg(view, selAddTrackingArea, uintptr(area))
	return area
}

func (v *view) dispatch(kind driver.EventKind) {
	v.report(driver.Event{Kind: kind})
}

// mouseAt reports kind, a mouse event, with the mouse at loc in the window
// and the keys and the button held now.
func (v *view) mouseAt(kind driver.EventKind, loc apple.CGPoint) {
	p := v.windowPoint(loc)
	flags := objc.Send[uint](objc.ID(apple.Class("NSEvent")), sel("modifierFlags"))
	v.report(driver.Event{Kind: kind, Point: driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)}, Page: v.page(loc),
		Modifiers: apple.Modifiers(flags), Button: pressedButton()})
}

// mouse is mouseAt where event happened; a test's event, nil, says
// nowhere.
func (v *view) mouse(kind driver.EventKind, event objc.ID) {
	if event == 0 {
		v.dispatch(kind)
		return
	}
	v.mouseAt(kind, eventLocation(event))
}

// pressedButton is the button held down: the first of those AppKit says
// are, each a bit by its number, as Windows' and the DOM's.
func pressedButton() driver.MouseButton {
	buttons := objc.Send[uint](objc.ID(apple.Class("NSEvent")), sel("pressedMouseButtons"))
	for i, b := range []driver.MouseButton{driver.MouseButtonLeft, driver.MouseButtonRight, driver.MouseButtonMiddle,
		driver.MouseButtonBack, driver.MouseButtonForward} {
		if buttons&(1<<i) != 0 {
			return b
		}
	}
	return driver.MouseButtonNone
}

// pointer returns event's position in v and in its root view, and the
// modifier keys held, for an event of kind.
func (v *view) pointer(kind driver.EventKind, event objc.ID) driver.Event {
	loc := eventLocation(event)
	p := v.windowPoint(loc)
	return driver.Event{Kind: kind, Point: driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)}, Page: v.page(loc),
		Modifiers: apple.Modifiers(objc.Send[uint](event, sel("modifierFlags")))}
}

// page converts a window point to the root view v is in: the modal
// around it, or the surface.
func (v *view) page(loc apple.CGPoint) driver.Point {
	root := v.surface.native
	for n := v.native; n != 0 && n != root; n = n.Send(selSuperview) {
		if m := views[n]; m != nil && m.native == n && m.kind == driver.KindModal {
			root = n
			break
		}
	}
	p := objc.Send[apple.CGPoint](root, selConvertPoint, loc, objc.ID(0))
	return driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)}
}

// pressed reports kind about the press v follows, with where it began.
func (v *view) pressed(kind driver.EventKind) {
	if v.pressAt == nil {
		return
	}
	e := *v.pressAt
	e.Kind = kind
	v.report(e)
}

// report sends e about v if v listens for its kind.
func (v *view) report(e driver.Event) {
	kind := e.Kind
	if (kind == driver.EventFocus || kind == driver.EventBlur) && v.surface != nil {
		v.surface.keyMatcher.Reset()
	}
	if kind == driver.EventMouseUp {
		kind = driver.EventMouseDown // one mask bit subscribes to both
	}
	if v.events.Has(kind) {
		e.ID = v.id
		// Values bound to the gesture move before it is reported, so they
		// are drawn in the frame that shows the move.
		if s := v.surface; s.animator.Gesture(&e) {
			apple.WithoutAnimation(s.applyAnimated)
		}
		v.surface.engine.Dispatch(e)
	}
}

func nsColor(c driver.Color) objc.ID {
	r, g, b, a := c.Components()
	return objc.ID(apple.Class("NSColor")).Send(sel("colorWithSRGBRed:green:blue:alpha:"), r, g, b, a)
}

// hitTest lets presses on text and plain containers through to the
// nearest pressable ancestor; text fields keep theirs.
func hitTest(self objc.ID, cmd objc.SEL, p apple.CGPoint) objc.ID {
	if v := views[self]; v != nil && v.surface != nil && v.surface.kind == driver.SurfaceTrayIcon {
		return 0 // the status item's button takes the clicks
	}
	hit := reach(self, cmd, p)
	if rawHit {
		return hit
	}
	stop := objc.ID(apple.Msg(self, selSuperview))
	for n := hit; n != 0 && n != stop; n = objc.ID(apple.Msg(n, selSuperview)) {
		if v := views[n]; v != nil {
			if v.isEditor(n) || v.kind == driver.KindScroll || v.kind == driver.KindWeb {
				return hit
			}
			if v.kind == driver.KindVideo && v.native != n {
				return hit // the player's controls
			}
			if (v.pressable() || v.events.Has(driver.EventPan) || v.dragsFiles()) && v.native == n {
				if v.glassInteractive && v.glassContent != 0 {
					return v.glassContent
				}
				return n
			}
		}
	}
	return hit
}

// reach is AppKit's hit test of self at p, in its superview's
// coordinates, by its pointer events and hit slop, and looking in its
// children where they reach outside it, as core.Reach says.
func reach(self objc.ID, cmd objc.SEL, p apple.CGPoint) objc.ID {
	v := views[self]
	if v == nil || v.native != self {
		return apple.SendSuperPoint(self, cmd, p)
	}
	if apple.MsgBool(self, selIsHidden) {
		return 0
	}
	frame := v.nativeFrame()
	local, mapped := driver.IntoView(frame, v.pointerMatrix(), driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)})
	if !mapped {
		return 0
	}
	own, children := driver.ReachView(frame.Size, v.viewProps(), v.overflow, v.transformedKids, local)
	if own && v.surface.pointer.mode == driver.WindowPointerPainted {
		switch {
		case v.image != nil:
			hit, animated := v.image.HitTest(local)
			own = hit || driver.Painted(driver.KindView, v.viewStyle(), 0, 0)
			v.surface.pointer.animatedImage = v.surface.pointer.animatedImage || animated
		case v.video != nil:
			own = v.video.HitTestAlpha(local) || driver.Painted(driver.KindView, v.viewStyle(), 0, 0)
		}
	}
	at := apple.CGPoint{X: float64(local.X), Y: float64(local.Y)}
	// Test native children ourselves: AppKit clips the search to layout frames and does not undo their layer transforms.
	var hit objc.ID
	if children {
		b := objc.Send[apple.CGRect](self, selBounds)
		at.X += b.Origin.X
		at.Y += b.Origin.Y
		subs := objc.ID(apple.Msg(self, selSubviews))
		for i := apple.Msg(subs, selCount); i > 0; i-- {
			sub := objc.ID(apple.Msg(subs, selObjectAtIndex, i-1))
			if sub == v.backdrop && v.glassHolds {
				hit = v.reachGlassChildren(cmd, at)
			} else {
				hit = apple.MsgPointID(sub, cmd, at)
			}
			if hit != 0 {
				break
			}
		}
	}
	if hit == 0 && own {
		hit = self
	}
	if hit != 0 && hit != self && hit == v.content {
		// The holder of v's children, hit where no child is, is v itself; an input's editor, also v's, takes its own clicks.
		hit = self
	}
	switch {
	case !own && !children:
		return 0
	case !children && hit != 0: // box-only
		return self
	case !own && hit == self: // box-none
		return 0
	}
	return hit
}

var (
	selFrame, selIsHidden      = sel("frame"), sel("isHidden")
	selCount, selObjectAtIndex = sel("count"), sel("objectAtIndex:")
)

// containerHitTest is AppKit's hit test of a scroll view's container at
// p, in the scroll view's coordinates, asking only the children p may
// reach. AppKit asks every child, and each cell of a long list answers
// from Go, a call in and one back for its frame, for every hit test of
// the surface.
func containerHitTest(self objc.ID, cmd objc.SEL, p apple.CGPoint) objc.ID {
	if apple.MsgBool(self, selIsHidden) {
		return 0
	}
	f := objc.Send[apple.CGRect](self, selFrame)
	if p.X < f.Origin.X || p.Y < f.Origin.Y || p.X >= f.Origin.X+f.Size.Width || p.Y >= f.Origin.Y+f.Size.Height {
		return 0
	}
	local := objc.Send[apple.CGPoint](self, selConvertPoint, p, objc.ID(apple.Msg(self, selSuperview)))
	at := driver.Point{X: driver.Points(local.X), Y: driver.Points(local.Y)}
	subs := objc.ID(apple.Msg(self, selSubviews))
	for i := apple.Msg(subs, selCount); i > 0; i-- {
		sub := objc.ID(apple.Msg(subs, selObjectAtIndex, i-1))
		if v := views[sub]; v != nil && v.native == sub && v.misses(at) {
			continue
		}
		if hit := apple.MsgPointID(sub, cmd, local); hit != 0 {
			return hit
		}
	}
	return self
}

// misses reports whether at, in the coordinates of v's parent, reaches
// neither v nor its children: where reach answers nothing. It goes by
// the frame place gave v, which is the native view's.
func (v *view) misses(at driver.Point) bool {
	if !v.framed {
		return false
	}
	frame := v.nativeFrame()
	local, ok := driver.IntoView(frame, v.pointerMatrix(), at)
	if !ok {
		return true
	}
	own, children := driver.ReachView(frame.Size, v.viewProps(), v.overflow, v.transformedKids, local)
	return !own && !children
}

// nativeFrame returns the frame of v's native view in its superview's
// coordinates: the one place gave it, which costs no call and is what
// AppKit holds, or AppKit's before any.
func (v *view) nativeFrame() driver.Bounds {
	if v.framed {
		f := v.frame
		f.Origin.X += v.shift.X
		f.Origin.Y += v.shift.Y
		return f
	}
	f := objc.Send[apple.CGRect](v.native, selFrame)
	return driver.Bounds{Origin: driver.Point{X: driver.Points(f.Origin.X), Y: driver.Points(f.Origin.Y)},
		Size: driver.Size{Width: driver.Points(f.Size.Width), Height: driver.Points(f.Size.Height)}}
}

// within reports whether p, in v's coordinates, is on v of bounds b or
// in its hit slop, where a press ends as a press.
func (v *view) within(p apple.CGPoint, b apple.CGRect) bool {
	s := v.viewProps().HitSlop
	return p.X >= -float64(s.Left) && p.Y >= -float64(s.Top) && p.X < b.Size.Width+float64(s.Right) &&
		p.Y < b.Size.Height+float64(s.Bottom)
}

// longPressDelay is how long a press on v is held to be a long press.
func (v *view) longPressDelay() time.Duration {
	if d := v.viewProps().DelayLongPress; d > 0 {
		return d
	}
	return longPressDelay
}

// touch reports event, a mouse event at a point of the window, as a
// finger with report, once however many views it reaches.
func (s *surface) touch(event objc.ID, report func(*surface, driver.Point) (driver.Event, bool)) {
	seen := s.touched
	seen.event, seen.kind, seen.time = event, objc.Send[int](event, sel("type")), objc.Send[float64](event, selTimestamp)
	if seen == s.touched {
		return
	}
	s.touched = seen
	loc := eventLocation(event)
	p := objc.Send[apple.CGPoint](s.native, selConvertPoint, loc, objc.ID(0))
	if ev, ok := report(s, driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)}); ok {
		s.captureTouches(&ev)
		s.engine.Dispatch(ev)
	}
}

// listensTouches reports whether a view listens to touches.
func (s *surface) listensTouches() bool {
	for _, v := range s.views {
		if v != nil && finger.Listens(v.events) {
			return true
		}
	}
	return false
}

func (v *view) pressable() bool {
	return v.events.Has(driver.EventPress) || v.events.Has(driver.EventLongPress) ||
		v.events.Has(driver.EventPressDown) || v.events.Has(driver.EventPressUp)
}

// pressableAt reports whether the view takes a press at p, in its
// coordinates: a text with links only on one.
func (v *view) pressableAt(p apple.CGPoint) bool {
	return v.pressable() && (v.kind != driver.KindText || driver.PressesAt(v.spans, v.indexAt(p)))
}

func mouseDown(self objc.ID, cmd objc.SEL, event objc.ID) {
	v := views[self]
	// Control-click is a secondary click.
	const control = 1 << 18
	if v != nil && objc.Send[uint](event, sel("modifierFlags"))&control != 0 {
		if v.surface.contextView(event) != nil {
			rightMouseDown(self, cmd, event)
			return
		}
		if v.surface.selectionMenuAt(event) {
			apple.Super(self, cmd, event)
			return
		}
	}
	if v != nil {
		v.surface.touch(event, func(s *surface, p driver.Point) (driver.Event, bool) {
			return s.mouse.Down(s.listensTouches(), p)
		})
	}
	// AppKit has activated the window and handed the press to the view it
	// hit: a drag handle moves the window, and a selection area starts or
	// extends its selection, before the view sees it.
	if v != nil && v.surface.takePress(event) {
		return
	}
	if v != nil {
		v.surface.startPan(self, event)
	}
	if v == nil || !v.pressable() {
		if v == nil || v.surface.pan == nil {
			// The press goes up to the view around, ours handed it on directly: AppKit's own mouseDown: on a view holding Liquid Glass tracks the mouse until it goes up, so the mouseUp would reach no view and the touch it started would never end.
			if up := self.Send(sel("nextResponder")); v != nil && views[up] != nil {
				up.Send(cmd, event)
			} else {
				apple.Super(self, cmd, event)
			}
		}
		return
	}
	v.pressing.Store(true)
	if v.viewStyle().Interaction != nil && !v.disabled {
		v.restyleWith(true)
	}
	v.longFired.Store(false)
	ev := v.pointer(driver.EventPressDown, event)
	ev.Count = uint32(max(objc.Send[int](event, sel("clickCount")), 1))
	// A long press on a text's span is the span's.
	ev.Index = v.indexAt(v.windowPoint(eventLocation(event)))
	v.pressAt = &ev
	v.pressed(driver.EventPressDown)
	if v.events.Has(driver.EventLongPress) {
		e, long := v.surface.engine, ev
		long.Kind, long.ID = driver.EventLongPress, v.id
		time.AfterFunc(v.longPressDelay(), func() {
			if v.pressing.Load() && v.longFired.CompareAndSwap(false, true) {
				e.Dispatch(long)
			}
		})
	}
}

// restartClicks makes a left mouse down on another view than the one the window's last left mouse down hit a first click, and counts that view's quick clicks after it from there (#900). The window server counts clicks by place and time alone, so a quick click where a pushed page has replaced the view that took the previous one comes with clickCount 2, and AppKit hands that down to no view at all; native apps never show a click on a new view as a double click either.
func (s *surface) restartClicks(event objc.ID) objc.ID {
	const leftMouseDown = 1
	if objc.Send[uint](event, sel("type")) != leftMouseDown {
		return event
	}
	frame := s.window.Send(sel("contentView")).Send(selSuperview)
	if frame == 0 {
		return event
	}
	at := eventLocation(event)
	hit := frame.Send(sel("hitTest:"), objc.Send[apple.CGPoint](frame, selConvertPoint, at, objc.ID(0)))
	n := objc.Send[int](event, sel("clickCount"))
	switch {
	case n < 2:
		s.clicks.skipped = 0
	case hit != s.clicks.view:
		s.clicks.skipped = n - 1
	}
	s.clicks.view = hit
	if s.clicks.skipped == 0 {
		return event
	}
	return objc.ID(apple.Class("NSEvent")).Send(
		sel("mouseEventWithType:location:modifierFlags:timestamp:windowNumber:context:eventNumber:clickCount:pressure:"),
		uint(leftMouseDown), at, objc.Send[uint](event, sel("modifierFlags")), objc.Send[float64](event, sel("timestamp")),
		objc.Send[int](event, sel("windowNumber")), objc.ID(0), objc.Send[int](event, sel("eventNumber")), n-s.clicks.skipped, objc.Send[float32](event, sel("pressure")))
}

func mouseUp(self objc.ID, cmd objc.SEL, event objc.ID) {
	v := views[self]
	if v != nil {
		v.surface.touch(event, func(s *surface, p driver.Point) (driver.Event, bool) { return s.mouse.Up(p) })
	}
	panned := v != nil && v.surface.endPan(event)
	if v == nil || !v.pressable() {
		if !panned {
			apple.Super(self, cmd, event)
		}
		return
	}
	p := v.windowPoint(eventLocation(event))
	b := objc.Send[apple.CGRect](self, selBounds)
	pressed := v.pressing.Swap(false)
	if !pressed {
		return // a pan took the press
	}
	if v.viewStyle().Interaction != nil && !v.disabled {
		v.restyleWith(true)
	}
	v.pressed(driver.EventPressUp)
	if pressed && !v.longFired.Load() && v.within(p, b) && v.pressAt != nil {
		e := *v.pressAt
		e.Kind, e.Index = driver.EventPress, v.indexAt(p)
		v.report(e)
	}
	v.pressAt = nil
}

// indexAt returns the byte offset of the character at p in a text view,
// for presses on its links.
func (v *view) indexAt(p apple.CGPoint) int {
	if v.layout == nil {
		return -1
	}
	box := v.box
	return v.layout.IndexAt(p, apple.Rect(float64(box.Origin.X), float64(box.Origin.Y),
		float64(box.Size.Width), float64(box.Size.Height)))
}

// rightMouseDown reports a secondary click to a view listening for
// context menus, and passes it on otherwise.
func rightMouseDown(self objc.ID, cmd objc.SEL, event objc.ID) {
	var target *view
	if v := views[self]; v != nil {
		target = v.surface.contextView(event)
	}
	if target == nil {
		apple.Super(self, cmd, event)
		return
	}
	target.report(target.pointer(driver.EventContextMenu, event))
}

// contextView is the nearest view around the point of event that listens
// for context menus. The hit test gives AppKit a pressable view, which may
// hold the one listening, as a list's row holds its content.
func (s *surface) contextView(event objc.ID) *view {
	stop := objc.ID(apple.Msg(s.native, selSuperview))
	for n := s.hitAt(eventLocation(event)); n != 0 && n != stop; n = objc.ID(apple.Msg(n, selSuperview)) {
		if v := views[n]; v != nil && v.native == n && v.events.Has(driver.EventContextMenu) {
			return v
		}
	}
	return nil
}

// cursorUpdate sets the cursor of the view under the mouse, which
// AppKit's default, the arrow, would replace as it asks for the cursor
// after views move or come. It goes to self or the nearest view around
// it NSGo knows: a field editor is no view of a surface. While a scroll's
// pick waits (contentMoved) the cursor stays as it is, and that pick sets
// it.
func cursorUpdate(self objc.ID, _ objc.SEL, _ objc.ID) {
	for n := self; n != 0; n = objc.ID(apple.Msg(n, selSuperview)) {
		if v := views[n]; v != nil {
			if !v.surface.repicking {
				v.surface.pickHere()
			}
			return
		}
	}
}

// pick follows what is under the mouse at loc, a point of the window: the views hovered and the cursor. AppKit's tracking areas and cursor rects would find a view through the overlays above it; the hit test does not. moving is true when AppKit is about to deliver the mouse move itself.
func (s *surface) pick(loc apple.CGPoint, always, moving bool) {
	up := objc.ID(apple.Msg(s.native, selSuperview))
	if s.window == 0 || up == 0 || s.settingPanelFrame {
		return
	}
	hit := s.hitAt(loc)
	s.pickHit(hit, up, loc, always, moving)
}

func (s *surface) pickHit(hit, up objc.ID, loc apple.CGPoint, always, moving bool) {
	for v := range s.inside {
		over := covers(v, hit)
		if !over {
			delete(s.inside, v)
		}
		switch {
		case over && !v.over:
			v.over = true
			if v.viewStyle().Interaction != nil && !v.disabled {
				v.restyleWith(true)
			}
			v.mouseAt(driver.EventMouseEnter, loc)
		case !over && v.over:
			v.over = false
			if v.viewStyle().Interaction != nil && !v.disabled {
				v.restyleWith(true)
			}
			v.mouseAt(driver.EventMouseLeave, loc)
		default:
			continue
		}
	}
	// AppKit sends no tracking-area entry to a view drawn outside a view
	// around it, such as a card floating out of a collapsed sidebar's
	// zero-width slot, where the hit test finds it, and a panel's frame
	// changes can put views under a resting pointer before it sends one.
	// Follow the native hit's ancestors, including scroll views' own
	// tracking areas.
	for n := hit; n != 0 && n != up; n = objc.ID(apple.Msg(n, selSuperview)) {
		if v := views[n]; v != nil && v.native == n && v.hover != 0 && !v.over {
			s.inside[v] = struct{}{}
			v.over = true
			if v.viewStyle().Interaction != nil && !v.disabled {
				v.restyleWith(true)
			}
			if v.sc != nil {
				v.hovered(loc)
			}
			v.mouseAt(driver.EventMouseEnter, loc)
		}
	}
	// AppKit sends a move only to tracking areas whose visible rect holds
	// the mouse, so the views hovered outside one report theirs here.
	if moving {
		for v := range s.inside {
			if v.over && v.events.Has(driver.EventMouseMove) && !tracks(v, loc) {
				v.mouseAt(driver.EventMouseMove, loc)
			}
		}
	}
	// WebKit may add tracking areas after the web view was configured, as it joins the window.
	for v := range s.webs {
		guardWebTracking(v.web.View())
	}
	s.pickWeb(hit, up, loc, always, moving)
	s.updateCursor(hit, up, loc, always)
}

// webViewAt returns the KindWeb view whose WKWebView holds hit, or nil.
func webViewAt(hit, up objc.ID) *view {
	for n := hit; n != 0 && n != up; n = n.Send(selSuperview) {
		if v := views[n]; v != nil && v.kind == driver.KindWeb && v.native != n && v.web != nil {
			return v
		}
	}
	return nil
}

// pickWeb keeps a WKWebView's hover and cursor aligned with overlays above it. Its tracking area owners drop entries, moves and cursor updates while an overlay covers it (guardWebTracking), but AppKit sends no mouseExited: while the pointer stays inside the web view's frame, leaving :hover set when an overlay covers it, and sends no mouseMoved: when an overlay closes under a resting pointer, leaving the overlay's cursor until the pointer moves.
func (s *surface) pickWeb(hit, up objc.ID, loc apple.CGPoint, always, moving bool) {
	web := webViewAt(hit, up)
	prev := s.webOver
	if web == prev {
		return
	}
	s.webOver = web
	if prev != nil {
		s.leaveWeb(prev)
	}
	if web != nil && (moving || always || objc.Send[uint](objc.ID(apple.Class("NSEvent")), sel("pressedMouseButtons")) == 0) {
		s.enterWeb(web, loc, !moving)
	}
}

// leaveWeb sends a synthetic exit outside v's WKWebView to its tracking area owners so the page clears :hover when an overlay covers it.
func (s *surface) leaveWeb(v *view) {
	if v.web == nil {
		return
	}
	w := v.web.View()
	if w == 0 || w.Send(selWindow) != s.window {
		return
	}
	outside := objc.Send[apple.CGPoint](w, sel("convertPoint:toView:"), apple.CGPoint{X: -1, Y: -1}, objc.ID(0))
	ev := objc.ID(apple.Class("NSEvent")).Send(
		sel("enterExitEventWithType:location:modifierFlags:timestamp:windowNumber:context:eventNumber:trackingNumber:userData:"),
		uint(9), outside, uint(0), uptime(), objc.Send[int](s.window, sel("windowNumber")), objc.ID(0), 0, 0, uintptr(0))
	const enteredAndExited = 0x01
	sendWebTracking(w, enteredAndExited, sel("mouseExited:"), ev)
}

// enterWeb tells v's WKWebView tracking area owners that the pointer entered at loc (for when the pointer crossed off a covering overlay without leaving the web view's frame) and, if sendMove, also sends a move so a still pointer uncovered by a closing overlay restores :hover and its cursor.
func (s *surface) enterWeb(v *view, loc apple.CGPoint, sendMove bool) {
	if v.web == nil {
		return
	}
	w := v.web.View()
	if w == 0 || w.Send(selWindow) != s.window {
		return
	}
	winNum := objc.Send[int](s.window, sel("windowNumber"))
	nsEvent := objc.ID(apple.Class("NSEvent"))
	enterEv := nsEvent.Send(
		sel("enterExitEventWithType:location:modifierFlags:timestamp:windowNumber:context:eventNumber:trackingNumber:userData:"),
		uint(8), loc, uint(0), uptime(), winNum, objc.ID(0), 0, 0, uintptr(0))
	const enteredAndExited, mouseMovedOpt = 0x01, 0x02
	sendWebTracking(w, enteredAndExited, sel("mouseEntered:"), enterEv)
	if sendMove {
		moveEv := nsEvent.Send(
			sel("mouseEventWithType:location:modifierFlags:timestamp:windowNumber:context:eventNumber:clickCount:pressure:"),
			uint(evMoved), loc, uint(0), uptime(), winNum, objc.ID(0), 0, 0, float32(0))
		sendWebTracking(w, mouseMovedOpt, sel("mouseMoved:"), moveEv)
	}
}

// sendWebTracking delivers ev to each distinct owner of w's tracking areas carrying opt that responds to cmd.
func sendWebTracking(w objc.ID, opt uint, cmd objc.SEL, ev objc.ID) {
	areas := w.Send(sel("trackingAreas"))
	n := objc.Send[uint](areas, selCount)
	var seen [4]objc.ID
	seenN := 0
	for i := range n {
		a := areas.Send(sel("objectAtIndex:"), i)
		if objc.Send[uint](a, sel("options"))&opt == 0 {
			continue
		}
		owner := a.Send(sel("owner"))
		if owner == 0 || !objc.Send[bool](owner, sel("respondsToSelector:"), cmd) {
			continue
		}
		dup := false
		for j := range seenN {
			if seen[j] == owner {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if seenN < len(seen) {
			seen[seenN] = owner
			seenN++
		}
		owner.Send(cmd, ev)
	}
}

// repickDelay is how long after a scroll's last step the views hovered
// and the cursor follow the content, as NSH's: a pick is a hit test of the
// surface, and a scroll moves content every frame.
const repickDelay = 120 * time.Millisecond

// contentMoved follows what came under a mouse that did not move: the
// views hovered and the cursor. A batch picks at once. A scroll step
// (scrolled) puts the pick off until repickDelay after the last one, and
// batches and AppKit's cursor updates wait with it: a scroll under way
// picks once, when it settles.
func (s *surface) contentMoved(scrolled bool) {
	switch {
	case scrolled:
		s.repickAt = mediaTime() + repickDelay
		if !s.repicking {
			s.repicking = true
			s.later(repickDelay, s.repickWhenDue)
		}
	case !s.repicking:
		s.pickHere()
	}
}

// repickWhenDue makes the pick a scroll put off, with the offsets
// committed first so that AppKit finds views where they show.
func (s *surface) repickWhenDue() {
	if wait := repickIn(mediaTime(), s.repickAt, s.applying); wait > 0 {
		s.later(wait, s.repickWhenDue)
		return
	}
	s.repicking = false
	s.commitPending()
	s.pickHere()
}

// repickIn returns how long the pick a scroll put off still waits at t,
// 0 when it lands: at at, and not while a batch applies.
func repickIn(t, at time.Duration, applying bool) time.Duration {
	switch wait := at - t; {
	case wait > time.Millisecond:
		return wait
	case applying:
		return 20 * time.Millisecond
	}
	return 0
}

// pickHere is pick where the mouse is now.
func (s *surface) pickHere() {
	if s.window != 0 && !s.settingPanelFrame {
		at := s.windowMouseLocation()
		if s.kind == driver.SurfacePanel {
			s.pickPanel(at, false)
			return
		}
		s.pick(at, false, false)
	}
}

func (s *surface) windowMouseLocation() apple.CGPoint {
	if s.testPointer != nil {
		return *s.testPointer
	}
	return objc.Send[apple.CGPoint](s.window, sel("mouseLocationOutsideOfEventStream"))
}

// later runs fn on the main thread after d, unless the surface closed.
func (s *surface) later(d time.Duration, fn func()) {
	time.AfterFunc(d, func() {
		apple.OnMain(func() {
			if !s.closed {
				fn()
			}
		})
	})
}

// hitAt returns the deepest view at loc, a point of the window, that
// takes the pointer.
func (s *surface) hitAt(loc apple.CGPoint) objc.ID {
	up := objc.ID(apple.Msg(s.native, selSuperview))
	if up == 0 {
		return 0
	}
	return s.hitTestAt(loc, true)
}

// hitTestAt returns the deepest view at loc, a point of the window, that
// takes the pointer, in an overlay's panel over the window first: AppKit's
// hit test's when raw, else the one hitTest: answers.
func (s *surface) hitTestAt(loc apple.CGPoint, raw bool) objc.ID {
	if hit, over := s.hitOverlayPanels(loc, raw); over {
		return hit
	}
	up := objc.ID(apple.Msg(s.native, selSuperview))
	if up == 0 {
		return 0
	}
	if raw {
		rawHit = true
		defer func() { rawHit = false }()
	}
	return apple.MsgPointID(s.native, selHitTest, objc.Send[apple.CGPoint](up, selConvertPoint, loc, objc.ID(0)))
}

// covers reports whether the mouse is over v, hit being the view under it.
func covers(v *view, hit objc.ID) bool {
	return hit != 0 && objc.Send[bool](hit, sel("isDescendantOf:"), v.native)
}

// tracks reports whether AppKit follows the mouse at loc, a point of the
// window, with v's tracking area: whether loc is in v and every view
// around it, as AppKit clips the area to their frames whether or not
// they clip what they draw.
func tracks(v *view, loc apple.CGPoint) bool {
	for n := v.native; n != 0; n = objc.ID(apple.Msg(n, selSuperview)) {
		p := fromWindow(n, loc)
		r := objc.Send[apple.CGRect](n, selBounds)
		if p.X < r.Origin.X || p.Y < r.Origin.Y || p.X >= r.Origin.X+r.Size.Width || p.Y >= r.Origin.Y+r.Size.Height {
			return false
		}
	}
	return true
}

// updateCursor shows the cursor over hit, as Windows answers WM_SETCURSOR, while the app is active: macOS shows a background app's window with the active app's cursor, and the cursor area sets it as the app becomes active. A move sets it always, as the pointer may come from another app or the window's edge; otherwise it is set only when the app shows another, as -[NSCursor set] costs milliseconds with a customized pointer, and not while a button is down: a drag keeps the cursor it began with.
func (s *surface) updateCursor(hit, up objc.ID, loc apple.CGPoint, always bool) {
	app := objc.ID(apple.Class("NSApplication")).Send(sel("sharedApplication"))
	if !objc.Send[bool](app, sel("isActive")) ||
		!always && objc.Send[uint](objc.ID(apple.Class("NSEvent")), sel("pressedMouseButtons")) != 0 {
		return
	}
	cursor, custom, own := cursorAt(hit, up, loc)
	if !own {
		return
	}
	var c objc.ID
	if custom != nil {
		if load, ok := customCursors.Get(); ok {
			c = load(s, custom)
		}
	}
	if c == 0 {
		if custom != nil {
			c = nsCursor(custom.EffectiveFallback(cursor))
		} else {
			c = nsCursor(cursor)
		}
	}
	if always || objc.ID(apple.Msg(objc.ID(apple.Class("NSCursor")), selCurrentCursor)) != c {
		apple.Msg(c, selSetCursor)
	}
}

// cursorAt returns the cursor over hit, a view in up, with the mouse at loc, a point of the window: the nearest view's from hit up that names one, a text's span under loc first, or the I-beam over a text's glyphs when a press selects or an input's text. own is false off the surface and over the views that show their own: web views, players and native components.
func cursorAt(hit, up objc.ID, loc apple.CGPoint) (cursor driver.Cursor, custom *driver.CustomCursor, own bool) {
	if hit == 0 {
		return driver.CursorAuto, nil, false
	}
	for n := hit; n != 0 && n != up; n = objc.ID(apple.Msg(n, selSuperview)) {
		v := views[n]
		idx := -1
		if v != nil && v.kind == driver.KindText && v.native == n {
			// A span's cursor goes ahead of its text's own and the I-beam.
			p := v.windowPoint(loc)
			idx = v.indexAt(p)
			if c, ok := driver.SpanCursor(v.spans, idx); ok {
				return c, nil, true
			}
		}
		switch {
		case v == nil:
		case v.kind == driver.KindInput && hit != v.native && v.input.showsIBeam(hit):
			return driver.CursorText, nil, true
		case v.native != n:
			if v.kind == driver.KindWeb || v.kind == driver.KindVideo {
				return driver.CursorAuto, nil, false
			}
		case v.kind == driver.KindNative && n != hit:
			return driver.CursorAuto, nil, false
		case v.viewStyle().CursorImage != nil:
			st := v.viewStyle()
			return st.Cursor, st.CursorImage, true
		case v.viewStyle().Cursor != driver.CursorAuto:
			return v.viewStyle().Cursor, nil, true
		case n == hit && idx >= 0 && v.selects() && !(v.pressable() && driver.PressesAt(v.spans, idx)):
			return driver.CursorText, nil, true
		}
	}
	return driver.CursorAuto, nil, true
}

// selects reports whether a press on text v selects, as areaAt finds:
// it is in an area, or selectable on its own, with no pressable or pan
// ancestor between.
func (v *view) selects() bool {
	if v.kind != driver.KindText || v.selectable == driver.SelectableOff || v.events.Has(driver.EventPan) {
		return false
	}
	for n := v.up; n != nil; n = n.up {
		if n.events.Has(driver.EventPan) || n.pressable() {
			return false
		}
		if n.area {
			return true
		}
	}
	return v.selectable == driver.SelectableOn
}

// NSCursorFrameResizePosition's corners and
// NSCursorFrameResizeDirectionsAll.
const (
	nsCursorFrameTopLeft       = 1<<0 | 1<<1
	nsCursorFrameTopRight      = 1<<0 | 1<<3
	nsCursorFrameDirectionsAll = 1<<0 | 1<<1
)

// nsCursor is the AppKit cursor of c. AppKit has no public wait, progress,
// help or zoom cursors: those show the arrow.
func nsCursor(c driver.Cursor) objc.ID {
	class := objc.ID(apple.Class("NSCursor"))
	pick := func(name string) objc.ID { return objc.ID(apple.Msg(class, sel(name))) }
	switch c {
	case driver.CursorPointer:
		return pick("pointingHandCursor")
	case driver.CursorText:
		return pick("IBeamCursor")
	case driver.CursorCrosshair:
		return pick("crosshairCursor")
	case driver.CursorMove, driver.CursorGrab:
		return pick("openHandCursor")
	case driver.CursorGrabbing:
		return pick("closedHandCursor")
	case driver.CursorNotAllowed:
		return pick("operationNotAllowedCursor")
	case driver.CursorColResize:
		return pick("resizeLeftRightCursor")
	case driver.CursorRowResize:
		return pick("resizeUpDownCursor")
	case driver.CursorNone:
		return invisibleCursor()
	case driver.CursorNwseResize, driver.CursorNeswResize:
		// AppKit's frame cursors are macOS 15's; before it, the open hand.
		frame := sel("frameResizeCursorFromPosition:inDirections:")
		if !objc.Send[bool](class, sel("respondsToSelector:"), frame) {
			return pick("openHandCursor")
		}
		position := uint64(nsCursorFrameTopLeft)
		if c == driver.CursorNeswResize {
			position = nsCursorFrameTopRight
		}
		return class.Send(frame, position, uint64(nsCursorFrameDirectionsAll))
	}
	return pick("arrowCursor")
}

var invisibleNS objc.ID

// invisibleCursor is a cursor that draws nothing.
func invisibleCursor() objc.ID {
	if invisibleNS == 0 {
		image := objc.ID(apple.Class("NSImage")).Send(sel("alloc"))
		image = image.Send(sel("initWithSize:"), apple.CGSize{Width: 1, Height: 1})
		invisibleNS = objc.ID(apple.Class("NSCursor")).Send(sel("alloc"))
		invisibleNS = invisibleNS.Send(sel("initWithImage:hotSpot:"), image, apple.CGPoint{})
		image.Send(selRelease)
	}
	return invisibleNS
}

// mouseEntered reports the mouse coming into v's tracking area as a
// hover, unless a view above covers v there; a test's event, nil, is
// under the views it enters.
func mouseEntered(self objc.ID, _ objc.SEL, event objc.ID) {
	v := views[self]
	if v == nil || !inputAllowed(event) {
		return
	}
	defer v.surface.measuring(false)()
	if v.native != self {
		v.mouse(driver.EventMouseEnter, event)
		return
	}
	if event != 0 && v.surface.kind == driver.SurfacePanel {
		v.surface.repickPanel()
		return
	}
	v.surface.inside[v] = struct{}{}
	if v.sc != nil && event != 0 {
		v.hovered(eventLocation(event))
	}
	if !v.over && (event == 0 || covers(v, v.surface.hitAt(eventLocation(event)))) {
		v.over = true
		if v.viewStyle().Interaction != nil && !v.disabled {
			v.restyleWith(true)
		}
		v.mouse(driver.EventMouseEnter, event)
	}
}

// modifiersChanged reports a modifier key pressed or released while the
// mouse rests as a move to where it is with the new modifiers, to the
// views under it that hear them: a link that shows while Command is down.
func (s *surface) modifiersChanged(event objc.ID) {
	mods := apple.Modifiers(objc.Send[uint](event, sel("modifierFlags")))
	loc := objc.Send[apple.CGPoint](s.window, sel("mouseLocationOutsideOfEventStream"))
	for v := range s.movers {
		if !v.over || !v.events.Has(driver.EventMouseMove) {
			continue
		}
		p := v.windowPoint(loc)
		v.report(driver.Event{Kind: driver.EventMouseMove, Point: driver.Point{X: driver.Points(p.X), Y: driver.Points(p.Y)},
			Page: v.page(loc), Modifiers: mods})
	}
}

// mouseMoved reports a move with no button down to the view whose
// tracking area it crossed, while it is over the view. It goes no further
// up the responder chain, since the views around follow their own areas.
func mouseMoved(self objc.ID, _ objc.SEL, event objc.ID) {
	v := views[self]
	if v == nil || v.native != self || !inputAllowed(event) {
		return
	}
	defer v.surface.measuring(false)()
	if v.sc != nil && event != 0 {
		v.hovered(eventLocation(event))
	}
	if !v.over {
		return
	}
	if v.events.Has(driver.EventMouseMove) {
		v.report(v.pointer(driver.EventMouseMove, event))
	}
}

// dragMoved reports a move with a button down, which AppKit sends only to
// the view the press began in, to every view under the pointer that
// follows mouse moves, innermost first.
func (s *surface) dragMoved(event objc.ID) {
	if len(s.movers) == 0 {
		return
	}
	loc := eventLocation(event)
	type under struct {
		v     *view
		depth int
	}
	var hit []under
	for v := range s.movers {
		if !v.events.Has(driver.EventMouseMove) || v.native.Send(selWindow) == 0 ||
			objc.Send[bool](v.native, sel("isHiddenOrHasHiddenAncestor")) {
			continue
		}
		p := v.windowPoint(loc)
		b := objc.Send[apple.CGRect](v.native, selBounds)
		if p.X < 0 || p.Y < 0 || p.X >= b.Size.Width || p.Y >= b.Size.Height {
			continue
		}
		depth := 0
		for n := v.native; n != 0; n = n.Send(selSuperview) {
			depth++
		}
		hit = append(hit, under{v, depth})
	}
	slices.SortFunc(hit, func(a, b under) int { return b.depth - a.depth })
	button := pressedButton()
	for _, u := range hit {
		ev := u.v.pointer(driver.EventMouseMove, event)
		ev.Button = button
		u.v.report(ev)
	}
}

func mouseExited(self objc.ID, _ objc.SEL, event objc.ID) {
	v := views[self]
	if v == nil || !inputAllowed(event) {
		return
	}
	defer v.surface.measuring(false)()
	if v.native != self {
		v.mouse(driver.EventMouseLeave, event)
		return
	}
	if event != 0 && v.surface.kind == driver.SurfacePanel {
		v.surface.repickPanel()
		return
	}
	if event != 0 {
		// The hit test decides what the pointer left: it may have moved on
		// to a child drawn outside v, and the views AppKit does not track
		// (pickHit) leave with the pointer as it goes out of the window.
		v.surface.pick(eventLocation(event), false, false)
		return
	}
	delete(v.surface.inside, v)
	if v.over {
		v.over = false
		if v.viewStyle().Interaction != nil && !v.disabled {
			v.restyleWith(true)
		}
		v.mouse(driver.EventMouseLeave, event)
	}
}

// resizeWait is the longest the main thread waits for the layout at a new
// size, the one place it waits for the engine, as NSH's macOS backend
// does: AppKit draws the window as soon as its frame changes, around the
// old content otherwise.
const resizeWait = 16 * time.Millisecond

func surfaceSetFrameSize(self objc.ID, cmd objc.SEL, size apple.CGSize) {
	v := views[self]
	var s *surface
	if v != nil {
		s = v.surface
	}
	if s != nil && !s.settingPanelFrame {
		// What waited goes first, as the resize's own commit follows it.
		// An animated resize, such as zooming from the title bar, steps the
		// frame in a loop that runs no run loop sources until it ends, so
		// nsgoApply: waits: each step applies what came in since.
		s.applyBatches(0, true)
	}
	if s != nil && s.perf != nil {
		defer s.measuring(false)()
	}
	apple.Super(self, cmd, size)
	if s != nil && s.engine != nil && !s.settingPanelFrame {
		s.resize(driver.Size{Width: driver.Points(size.Width), Height: driver.Points(size.Height)})
	}
	if s != nil && s.hud != nil {
		s.hud.layout()
	}
}

// resize tells the engine the surface's new size and waits, at most
// resizeWait, for the commit laid out at it, which it applies before
// AppKit draws. An engine that missed the deadline is not waited for
// again until that commit lands, so a busy app resizes as before.
func (s *surface) resize(size driver.Size) {
	if s.resized != nil {
		select {
		case <-s.resized:
			s.resized = nil
		default:
		}
	}
	done := s.engine.ResizeAndWait(size, driver.Geometry{})
	if s.resized != nil || s.applying {
		return
	}
	t := time.NewTimer(resizeWait)
	defer t.Stop()
	select {
	case <-done:
		s.applyBatches(0, true)
	case <-t.C:
		s.resized = done
	}
}

// surfaceApply applies what Mount queued. The message outlives a surface
// closed while it waited, as AppKit keeps the view until it is delivered.
func surfaceApply(self objc.ID, _ objc.SEL, _ objc.ID) {
	if v := views[self]; v != nil {
		v.surface.applyQueued()
	}
}

// applyQueued applies the batches the engine has sent as they land,
// unless something animates at the display's rate (a scrollbar thumb
// drag aside): then they wait for the start of the next frame, which
// applies them first. A slowed clock's frames are too far apart for
// input to wait for.
func (s *surface) applyQueued() {
	if s.holdsBatches() && s.pace == 0 {
		s.startTicking()
		return
	}
	s.applyBatches(0, true)
}

// applyBatches applies the batches waiting, in order, for at most budget
// (0: all of them) and at least one, unless a batch is being applied: one
// can resize the surface. alone records the work as the main thread's
// own, outside a frame's.
func (s *surface) applyBatches(budget time.Duration, alone bool) {
	if s.applying {
		// A batch spun a run loop, as performClose: does on a key window,
		// which delivered this wakeup. Mount wakes once per drain, so the
		// applying call takes what it queued.
		s.reapply = true
		return
	}
	s.waiting = append(s.waiting, s.batches.DrainCommits()...)
	if len(s.waiting) == 0 {
		return
	}
	s.applying = true
	defer func() { s.applying = false }()
	start := time.Now()
	n := 0
	var maxApplied uint64
	eng := s.surfaceEngine()
	for n < len(s.waiting) {
		c := s.waiting[n]
		b := c.Batch
		n++
		if s.id != 0 && s.kind != driver.SurfaceTrayIcon && !s.closed && (s.native == 0 || s.window == 0) && !isWindowDestroyBatch(b) {
			s.windowLost.Store(true)
			driver.ReleaseBatchDrawings(b)
			for ; n < len(s.waiting); n++ {
				driver.ReleaseBatchDrawings(s.waiting[n].Batch)
			}
			clear(s.waiting)
			s.waiting = s.waiting[:0]
			if eng != nil {
				eng.ReportSurfaceError(&engine.SurfaceFault{Surface: s.id, Op: "mount", Err: errNativeWindowLost})
			}
			return
		}
		if s.perf != nil && !b.Sent.IsZero() {
			s.perf.RecordLatency(time.Since(b.Sent))
		}
		driver.Apply(b, s.apply)
		if c.Seq > 0 {
			maxApplied = max(maxApplied, c.Seq)
			if eng != nil {
				eng.MarkApplied(s.id, c.Seq)
			}
		}
		if s.reapply {
			s.reapply = false
			s.waiting = append(s.waiting, s.batches.DrainCommits()...)
		}
		if budget > 0 && time.Since(start) >= budget {
			s.reapply = false
			if s.batches.Len() > 0 {
				s.waiting = append(s.waiting, s.batches.DrainCommits()...)
			}
			break
		}
	}
	rest := copy(s.waiting, s.waiting[n:])
	clear(s.waiting[rest:])
	s.waiting = s.waiting[:rest]
	if maxApplied > 0 && !s.closed {
		s.schedulePresent(maxApplied)
	}
	if s.perf != nil {
		if alone {
			s.perf.RecordWork(time.Since(start), true)
		}
		if s.hud != nil {
			s.hud.raise()
		}
	}
	// A frame requested before the view was in a window starts the clock
	// here, a display link needs the view mounted; the next frame applies
	// what is left.
	if s.frameWanted.Load() && !s.ticking || len(s.waiting) > 0 {
		s.startTicking()
	}
}

// schedulePresent reports MarkPresented on the main thread once Core Animation
// commits the current transaction (or immediately for a windowless surface).
func (s *surface) schedulePresent(seq uint64) {
	eng := s.surfaceEngine()
	if eng == nil || seq == 0 {
		return
	}
	s.pendingPresent = max(s.pendingPresent, seq)
	if s.presentScheduled {
		return
	}
	if s.native == 0 || apple.Msg(s.native, selWindow) == 0 {
		doneSeq := s.pendingPresent
		s.pendingPresent = 0
		eng.MarkPresented(s.id, doneSeq)
		return
	}
	s.presentScheduled = true
	tx := objc.ID(apple.Class("CATransaction"))
	tx.Send(sel("begin"))
	block := objcblock.New(func(objc.Block) {
		s.presentScheduled = false
		doneSeq := s.pendingPresent
		s.pendingPresent = 0
		if doneSeq > 0 && !s.closed {
			eng.MarkPresented(s.id, doneSeq)
		}
	})
	tx.Send(sel("setCompletionBlock:"), block)
	tx.Send(sel("commit"))
	block.Release()
}

// motionReduced uses a test's pinned preference for the renderer too; the system's environment is kept intact for future preference changes.
func (s *surface) motionReduced() bool { return driver.Pinned(s.env, s.envPin).ReduceMotion }
