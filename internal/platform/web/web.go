//go:build js && wasm

// Package web is NSGo's browser backend: Go compiled to WebAssembly, one
// absolutely positioned element per view. Text is measured with the
// browser's own layout in a hidden element styled as the one that draws
// it, so measuring and drawing agree. The browser loads and draws images
// from their URIs, and alerts are dialogs drawn over the page.
//
// In WebAssembly the engine goroutine shares the page's only thread, so
// text is measured and batches are applied right where the engine asks.
package web

import (
	"encoding/base64"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/engine"
	"github.com/nsgo-dev/nsgo/internal/platform/wasmhost"
	"github.com/nsgo-dev/nsgo/internal/platform/webstorage"
	"github.com/nsgo-dev/nsgo/internal/platform/webstyle"
	"github.com/nsgo-dev/nsgo/internal/testhost"
)

// Options configure the page.
type Options struct {
	// Name is the displayed app name used by update replies.
	Name string
	// UpdateConfig is the published nsgo.json the loader started. Embedded hosts control their own lifetime; only standalone releases can reload.
	UpdateConfig string
	// Mount is the CSS selector of the element the app fills; the body
	// when empty.
	Mount string
	// ID names the app's browser storage.
	ID string
	// Storage selects the browser backend: localstorage (default) or indexeddb.
	Storage string
	// Components are the native components Native elements name.
	Components driver.NativeComponents
	// Fonts are font files under the app's resources, registered before
	// the first view.
	Fonts []string
	// Appearance is the appearance the app starts in.
	Appearance driver.Appearance
	// AuthoredFontSizes uses the app's own font sizes as the baseline instead of scaling text by a platform's TypeScale (nsgo.UseAuthoredFontSizes).
	AuthoredFontSizes bool
	// Host names the global the loader keeps the page's host bridge in (host.go); without one the app has no host.
	Host string
	// OS, when set and not OSWeb, is the platform the page runs as (--nsgo-os): the environment reports it, Simulated, with its idiom, phone for iOS and Android, desktop otherwise, rather than the one the desktop media query gives.
	OS driver.OS
	// Perf shows the performance monitor over the app (--nsgo-fps).
	Perf bool
}

const fontFamily = `system-ui, -apple-system, "Segoe UI", Roboto, sans-serif`

// cssFamily returns the CSS font-family of a family name.
func cssFamily(family string) string {
	switch family {
	case "":
		return fontFamily
	case driver.FontMonospace:
		return monospaceFamily
	}
	var list []string
	for _, f := range driver.FontFamilies(family) {
		switch f.Kind {
		case driver.FamilyMonospace:
			list = append(list, monospaceFamily)
		case driver.FamilySerif:
			list = append(list, "serif")
		case driver.FamilyRounded:
			list = append(list, "ui-rounded")
		case driver.FamilySystem:
			list = append(list, fontFamily)
		default:
			list = append(list, strconv.Quote(f.Name))
		}
	}
	return strings.Join(append(list, fontFamily), ", ")
}

// longPressDelay is how long a press is held to be a long press, in
// milliseconds.
const longPressDelay = 500

// clicks counts consecutive presses, which pointer events do not: one of the same view within 500 ms and 4 points of the last is its next click, as browsers count a mouse's. A press of another view, such as one a press just put where the last was, starts a new count (#1034).
type clicks struct {
	at     driver.Point
	target *view
	last   time.Time
	n      int
}

// down returns the count of a press of v at p, in surface points.
func (c *clicks) down(p driver.Point, v *view) int {
	now := time.Now()
	dx, dy := p.X-c.at.X, p.Y-c.at.Y
	if c.n > 0 && v == c.target && now.Sub(c.last) <= 500*time.Millisecond && dx*dx+dy*dy <= 16 {
		c.n++
	} else {
		c.n = 1
	}
	c.at, c.target, c.last = p, v, now
	return c.n
}

type surface struct {
	devGeometry   driver.GeometryObserver
	motion        motionService
	location      locationService
	notifications *webNotificationScheduler
	doc           js.Value
	host          js.Value

	indexedStorage *indexedStorage

	// envPin turns the page's environment into the app's, a test's pinned one under a test host; nil outside one.
	envPin func(driver.Environment) driver.Environment
	// simulate is the OS the page runs as (Options.OS).
	simulate driver.OS
	// rtl and language are the app's direction and language (driver.ItemDirection),
	// which alerts use for layout and fallback dismissal labels.
	rtl      bool
	language string
	root     *view
	// drawn is whether the root's first batch is in the page, which the loader hears to take its launch screen away (announceDrawn).
	drawn bool
	// scrollsDue are the scroll views whose moves wait for reportScrolls
	// (scrollSoon).
	scrollsDue    []*view
	scrollTimer   js.Value
	reportScrolls js.Func
	// ghosts are the deleted views whose elements fade away, by their
	// faded root's data-nsgo-ghost, which ghostID numbers (vanish).
	ghosts  map[string][]*view
	ghostID int
	// effects are the views with an effect, a transition or a navigation
	// shader (effect.go); effectStyled whether their style sheet is in.
	effects      map[*view]bool
	effectStyled bool
	// glass manages Liquid Glass via HTML-in-Canvas + WebGL 2 (glass.go).
	glass            *glassStage
	measure          js.Value   // a hidden element text is measured in
	measureCSS       *cssBox    // its style
	widths           textWidths // texts measured on a canvas
	paragraphs       map[paragraphKey]*paragraphStyle
	classes          classSheet
	cursorURLs       map[string]string
	css              cssText       // the buffer CSS for a class is built in
	dom              dom           // frames and texts applied in bulk (dom.go)
	parked           js.Value      // a hidden, inert element removed views wait in
	measuring        *preparedText // the text measure holds
	measureSpans     spanClasses   // the classes of its spans
	measureLang      string        // measure's lang attribute
	metrics          js.Value      // a canvas's 2D context, for fonts' metrics
	engine           *engine.Engine
	boundEngine      atomic.Pointer[engine.Engine]
	pendingPresent   uint64
	presentScheduled bool
	presentRAFID     js.Value
	presentRAFFn     js.Func
	updates          webUpdates
	audio            *webAudio
	audioGesture     bool
	audioAllowedSent bool
	views            []*view // index is NodeID
	pointerLock      webPointerLock
	press            press
	touch            fingers
	covers           []covered // what the modals made inert, oldest first
	history          history
	pageHead         pageHeadState
	screen           browserScreen
	// whole is set when the app fills the page; an app in an element of
	// it takes the page's keys only after a press in it, pressedIn, or
	// while the focus is in it, as another app on the page has them
	// otherwise.
	whole, pressedIn bool
	// forced is the appearance the app forces and hosted the one the
	// page's host sets, which the browser's own parts follow
	// (setAppearance).
	forced, hosted driver.Appearance
	clicks         clicks
	timer          js.Value // the pending long press
	longPress      js.Func
	outside        []*view // views that report presses outside them
	alerts         []*alert
	scanner        *codeScanner
	keys           []driver.KeyBinding // the keymap
	keyMatcher     driver.KeyMatcher
	live           js.Value // the region announcements are read from
	watch          watch
	env            driver.Environment // as last sent
	gestures       gestures
	// canvasImages are the images canvases draw, bounded by count and byte budget, by ImageSource.Key.
	canvasImages boundedImageCache[*canvasImage]
	// svgImages caches browser-rendered SVG documents drawn through core.SVG
	// separately from canvasImages.
	svgImages boundedImageCache[*canvasImage]
	// canvasGL is the WebGL context canvas ops that shade share.
	canvasGL   *canvasGL
	meshCanvas js.Value
	// slicedCanvases are the canvases past the bitmap budget whose visible part is drawn and updated as scrolling or panning moves them.
	slicedCanvases map[*view]bool
	// canvasFrames are the canvases of the pixels canvases drew last (canvasFrame).
	canvasFrames      []canvasFrame
	canvasFramePixels int // the pixels of canvasFrames together
	// offscreen caches offscreen <canvas> elements for OffscreenCanvas images by ID.
	offscreen          map[uint64]*offscreenEntry
	offscreenRendering map[uint64]bool
	// stickyBound are the sticky cells whose insets follow animated
	// values.
	stickyBound map[*view]bool
	// selectionCSS is whether the ::selection rule is in the page.
	selectionCSS bool
	// selectedArea is the area the selection is in, and selectedBox, selectedText and selectedRanges the extent, the text and per-text ranges it last reported.
	selectedArea   *view
	selectedBox    driver.Bounds
	selectedText   string
	selectedRanges []driver.SelectedRange
	selectedFocus  driver.SelectedCaret
	scrollCSS      bool
	barCSS         bool
	stickyCSS      bool
	// fieldCSS is whether fieldCSS is in the page.
	fieldCSS bool
	// pointerCSS is whether pointerCSS was added to the page.
	pointerCSS bool

	animator      *driver.Animator
	batch         uint64
	transitions   map[*view]bool
	layoutMotions map[*view]bool
	frame         js.Func // the animation frame callback
	frameID       js.Value
	ticking       bool
	// perfOnly is set while the pending animation frame is the performance monitor's alone (perfFrame).
	perfOnly       bool
	closed         bool
	unmounting     bool
	done           chan struct{}
	closeOnce      sync.Once
	listeners      listeners
	hostObserver   js.Value
	hostObserverFn js.Func
	closeHost      func()
	wasmObj        js.Value
	unmountFn      js.Func
	// frameWanted is set while the app waits for a display frame.
	frameWanted bool
	// canvasRecoveryPending is set when the browser may have discarded its 2D backing buffers.
	canvasRecoveryPending bool
	// perf measures the surface when --nsgo-fps or nsgo test -fps asks.
	perf       *engine.PerfMonitor
	hud        *hud
	components driver.NativeComponents
	unknown    map[string]bool // component names warned about
	drag       *view           // the view files are dragged over
	// shading are the shader views to draw once the batch or the frame
	// is applied.
	shading []*view
	// gpuInitDue are newly configured KindGPU views awaiting backend initialization once the mount batch's frames are applied.
	gpuInitDue []*view
	// mouse is where the mouse last moved over the host, in client
	// coordinates, while mouseIn.
	mouse   driver.Point
	mouseIn bool
	// heldKeys is whether the app asked for every key held (MountItem.HeldKeys), and keysHeld the keys whose down focusKeyDown reported, by physical key, until they come up.
	heldKeys     bool
	keysHeld     map[string]heldKey
	keyCodeNames map[string]string
	heldMouse    bool
	mouseHeld    map[driver.MouseButton]heldMouseBtn
}

// view is the element of one NodeID.
type view struct {
	accessPrefix string
	id           driver.NodeID
	kind         driver.ViewKind
	el           js.Value // framed and styled by the view's items
	content      js.Value // where children go: el, or a scroll view's content
	inner        js.Value // a text view's text, a text field's <input> or a <canvas>
	textCSS      *cssBox  // a text view's inner style
	elCSS        *cssBox  // el's style but its frame (css)
	// look is el's class of the view style, feel of what its events make
	// of the pointer and selection, and textClass inner's of its
	// paragraph (classes.go).
	look, feel, textClass classSlot
	// spans are the classes of inner's spans.
	spans spanClasses
	// unbordered is the border of its parent its element is placed in.
	unbordered driver.Edges
	// para is the paragraph style textCSS last set; filled the text its
	// inner element holds, while plain (no spans or attachments).
	para   *paragraphStyle
	filled string
	plain  bool
	// lang is the lang attribute inner holds.
	lang string
	// textBox is the text's box last set on inner, while textBoxOK, and
	// oneLine whether it was kept on one line.
	textBox   driver.Bounds
	textBoxOK bool
	oneLine   bool
	// placed is the frame place last set on el, while placedOK.
	placed        driver.Bounds
	placedOK      bool
	elStyle       js.Value // el's style, once place has set it
	events        driver.EventMask
	input         *webInput    // a text field's
	border        driver.Edges // the width of each side's border
	size          driver.Size  // the frame's
	scroll        driver.Size  // a scroll view's content size
	sc            *scrollState
	bar           *webBar // its scroll bar, once it has shown
	hoversBar     bool    // a multiline field's pointer moves show its bar
	layout        *textLayout
	image         *image
	drawing       *driver.Drawing // a canvas's
	canvasNodeEls []js.Value      // accessible DOM children for a canvas's nodes
	gl            *glShader       // a shader view's
	gpu           *gpuView        // a GPU view's
	fx            *effect         // its effect, transition or navigation shader (effect.go)
	glassActive   bool            // Liquid Glass drawn via the HTML-in-Canvas shader (glass.go)
	web           *webFrame       // a web view's
	video         *video          // a video's
	modal         driver.ModalAnimation
	presented     bool     // a modal was inserted once
	presentAnim   js.Value // running entrance Web Animation, if any
	cancelAnim    func()   // cancels presentAnim and releases its callbacks
	hover         bool     // pointerenter and pointerleave are listened to
	moves         bool     // pointermove is
	// canvasRatio is the pixels per point of the last replay, including scroll zoom and style transforms.
	canvasRatio float64
	// canvasTile is the drawing-point rectangle painted in inner, and canvasSliced whether inner is positioned as a visible sub-rectangle.
	canvasTile   canvasRect
	canvasSliced bool
	canvasWide   bool
	// canvasLast are the ops the <canvas> was last played with, bound
	// arguments in, for the damage of the next change.
	canvasLast []driver.DrawOp
	// canvasExact is whether the canvas's bitmap matches the screen pixels an axis-aligned zoom shows it at, which it then draws with image-rendering: pixelated.
	canvasExact bool
	// imageRendering is the image-rendering its <canvas> was last given (canvasRendering).
	imageRendering string
	// transformZoom and transformSkewed track the view's style/animated transform scale and whether it rotates/skews/tilts, for sharp canvas replay under style transforms.
	transformZoom   float64
	transformSkewed bool
	rasterTimer     js.Value
	rasterEnd       js.Func
	// focused is whether the view has the keyboard focus it reported.
	focused bool
	// panActivation decides when a drag on the view becomes its pan.
	panActivation driver.PanActivation
	listeners     listeners
	// A text's selection props, and whether a view is a selection area.
	selectable driver.Selectable
	selColor   driver.Color
	area       bool
	disabled   bool
	// props are the view's last props; grouped hides its children from
	// screen readers, and a11yFocus keeps it focusable for them.
	props     *driver.ViewProps
	grouped   bool
	a11yFocus bool

	// style is the view's own, which its animated values draw over;
	// layoutAnim the layout animation moving it, appearAnim the one
	// bringing it in.
	style *driver.ViewStyle
	// keyframes is the keyframe animation the Web Animations in running
	// play, scaled to keyframeOpacity.
	keyframes       driver.KeyframeAnimation
	keyframeOpacity float32
	running         []js.Value
	animated        driver.AnimatedValues
	styleTr         *driver.StyleTransition
	styled          bool
	born            uint64
	framed          bool
	layoutAnim      js.Value
	layoutMotion    *driver.LayoutMotion
	appearAnim      js.Value

	component      driver.NativeComponent // a native view's
	componentTried bool

	// frame is the view's frame; a sticky cell's track holds it in its
	// list, stickyIn, along sticky's range.
	frame     driver.Bounds
	track     js.Value
	trackPage bool // in a list in its scroll view's viewport
	stickyIn  *view
	sticky    driver.StickyCell
}

func (v *view) viewStyle() *driver.ViewStyle {
	if v.style == nil {
		return &driver.ZeroViewStyle
	}
	return v.style
}

func (v *view) viewProps() *driver.ViewProps {
	if v.props == nil {
		return &driver.ZeroViewProps
	}
	return v.props
}

// listeners are event listeners added until their owner goes.
type listeners []listener

type listener struct {
	target  js.Value
	name    string
	fn      js.Func
	capture bool
}

// on listens to name on target until the listeners are released.
func (ls *listeners) on(target js.Value, name string, fn func(e js.Value)) {
	ls.add(target, name, false, fn)
}

func (ls *listeners) add(target js.Value, name string, capture bool, fn func(e js.Value)) {
	f := js.FuncOf(func(_ js.Value, args []js.Value) any {
		fn(args[0])
		return nil
	})
	*ls = append(*ls, listener{target, name, f, capture})
	target.Call("addEventListener", name, f, capture)
}

func (ls *listeners) addOptions(target js.Value, name string, opts map[string]any, fn func(e js.Value)) {
	capture, _ := opts["capture"].(bool)
	f := js.FuncOf(func(_ js.Value, args []js.Value) any {
		fn(args[0])
		return nil
	})
	*ls = append(*ls, listener{target, name, f, capture})
	target.Call("addEventListener", name, f, opts)
}

// release removes the listeners first, so no event queued for them can
// call a released function.
func (ls *listeners) release() {
	for _, l := range *ls {
		if l.target.Truthy() && l.target.Get("removeEventListener").Type() == js.TypeFunction {
			l.target.Call("removeEventListener", l.name, l.fn, l.capture)
		}
		l.fn.Release()
	}
	*ls = nil
}

// press is what the pointer last pressed in the page.
type press struct {
	active  bool
	pointer int
	view    *view        // the pressable view it landed in, if any
	done    bool         // the pointer went up or the press was canceled
	cancel  bool         // the press was canceled or held as a long press
	at      driver.Event // where it went down, and how
}

// live is the surface Run opened, for nsgo dev -automation's live surface (automation.go).
var live *surface

// Run fills the page with app. Call it from main; it returns once the surface closes.
func Run(app engine.App, opts Options) {
	s := open(app, opts, nil)
	<-s.done
}

// open mounts app in the page and starts its engine; test, when set, is
// what a test host opens it with.
func open(app engine.App, opts Options, test *testOpen) *surface {
	if test == nil {
		if appObj := wasmhost.Object(); appObj.Type() == js.TypeObject && appObj.Get("unmounted").Truthy() {
			s := &surface{closed: true, done: make(chan struct{})}
			close(s.done)
			return s
		}
		if wasmhost.Configured() && wasmhost.Object().Type() != js.TypeObject {
			s := &surface{closed: true, done: make(chan struct{})}
			close(s.done)
			return s
		}
	}
	loadResourceNames()
	registerFonts(opts.Fonts)
	doc := js.Global().Get("document")
	relayAuthRedirect()
	host := doc.Get("body")
	if opts.Mount != "" {
		host = doc.Call("querySelector", opts.Mount)
		if !host.Truthy() {
			s := &surface{closed: true, done: make(chan struct{})}
			close(s.done)
			return s
		}
		setStyle(host, map[string]string{"position": "relative", "overflow": "hidden"})
	} else {
		setStyle(doc.Get("documentElement"), map[string]string{"width": "100%", "height": "100%"})
		setStyle(host, map[string]string{"position": "relative", "overflow": "hidden", "margin": "0", "width": "100%", "height": "100%"})
	}
	pageStyle(doc, "nsgo-base", baseCSS)
	s := &surface{doc: doc, host: host, components: opts.Components, unknown: map[string]bool{}, dom: newDOM(), effects: map[*view]bool{}, done: make(chan struct{})}
	s.animator = driver.NewAnimator(func(e driver.Event) { s.engine.Dispatch(e) })
	// Inside the host, measured text inherits what drawn text does.
	s.measure = doc.Call("createElement", "div")
	s.measureCSS = newCSSBox(s.measure)
	s.measureCSS.set(textBase)
	s.measureCSS.set(map[string]string{
		"position": "absolute", "visibility": "hidden", "left": "-10000px", "top": "0",
		"width": "max-content",
	})
	host.Call("appendChild", s.measure)
	s.parked = doc.Call("createElement", "div")
	setStyle(s.parked, map[string]string{
		"position": "absolute", "visibility": "hidden", "left": "-10000px", "top": "0",
		"width": "0", "height": "0", "overflow": "hidden",
	})
	s.parked.Set("inert", true)
	setAttr(s.parked, "aria-hidden", "true")
	host.Call("appendChild", s.parked)
	s.listen()
	s.whole = opts.Mount == ""
	s.simulate = opts.OS
	s.listenHistory(&s.listeners, opts.Mount == "" && test == nil)
	s.watchStart(opts.Mount == "")

	s.env = s.environment()
	s.setAppearance(opts.Appearance)
	eopts := engine.Options{
		Updater:           s.initUpdates(opts),
		ReadAsset:         readAsset,
		Size:              s.size(),
		Environment:       s.env,
		NetworkWatcher:    networkWatcher{},
		Appearance:        opts.Appearance,
		AuthoredFontSizes: opts.AuthoredFontSizes,
	}
	if opts.Storage == "indexeddb" {
		s.indexedStorage = newIndexedStorage(opts.ID)
		eopts.Storage = engine.NewStorageWithQuota(s.indexedStorage, indexedStorageQuota)
	} else {
		eopts.Storage = engine.NewStorage(webstorage.NewLocal(opts.ID))
	}
	if opts.Perf || (test != nil && test.options.FPS) {
		s.perf = engine.NewPerfMonitor()
		eopts.Perf = s.perf
	}
	if test == nil {
		eopts.Host, s.closeHost = connectHost(opts.Host, s.setHostEnvironment, s.unmount)
		if appObj := wasmhost.Object(); appObj.Type() == js.TypeObject {
			s.wasmObj = appObj
			s.unmountFn = js.FuncOf(func(js.Value, []js.Value) any {
				s.unmount()
				return nil
			})
			appObj.Set("unmount", s.unmountFn)
		}
	} else {
		eopts.UseTest(test.options, &test.pin)
		s.envPin = eopts.Pin
		// The page's size, which the test sets, is the surface's.
		eopts.Size = s.size()
	}
	s.engine = engine.Start(s, app, eopts)
	if s.perf != nil {
		s.startPerf()
	}
	if test == nil {
		live = s
	}
	// The host can change size without the window doing so.
	s.hostObserverFn = js.FuncOf(func(js.Value, []js.Value) any {
		if s.closed {
			return nil
		}
		size := s.size()
		if env := s.environment(); !env.Equal(s.env) {
			s.applyEnvChange(env)
			s.engine.ResizeWithEnvironment(size, driver.Geometry{}, env)
		} else {
			s.engine.Resize(size, driver.Geometry{})
		}
		s.requestGlassPaint()
		return nil
	})
	s.hostObserver = js.Global().Get("ResizeObserver").New(s.hostObserverFn)
	s.hostObserver.Call("observe", host)
	s.watchChanges()
	return s
}

// testOpen is what a test host opens the app with: the test's options and
// the environment it pins.
type testOpen struct {
	options testhost.Options
	pin     engine.TestPin
}

func (s *surface) size() driver.Size {
	return driver.Size{
		Width:  driver.Points(s.host.Get("clientWidth").Float()),
		Height: driver.Points(s.host.Get("clientHeight").Float()),
	}
}

func (s *surface) view(id driver.NodeID) *view {
	if int(id) < len(s.views) {
		return s.views[id]
	}
	return nil
}

// send reports ev for v if v is still mounted and asked for ev's kind.
func (s *surface) send(v *view, ev driver.Event) {
	if s.view(v.id) != v || !v.events.Has(ev.Kind) {
		return
	}
	ev.ID = v.id
	if s.animator.Gesture(&ev) {
		s.applyAnimated()
	}
	if ev.Kind == driver.EventScroll && s.frameWanted {
		// The page reports a scroll before the animation frame it
		// belongs to: while the app waits for that frame, the report
		// rides with it, where it cost a pass of its own every frame of
		// an app scrolling in its frames.
		s.engine.DispatchBeforeFrame(ev)
		return
	}
	s.engine.Dispatch(ev)
}

func setStyle(el js.Value, props map[string]string) {
	style := el.Get("style")
	for k, v := range props {
		style.Call("setProperty", cssName(k), v)
	}
}

// cssNames are the properties' names as JavaScript strings, made once:
// every string that crosses into JavaScript costs Go's WebAssembly a
// finalizer, the most of what a batch of texts costs to apply.
var cssNames = map[string]js.Value{}

func cssName(k string) js.Value {
	v, ok := cssNames[k]
	if !ok {
		v = js.ValueOf(k)
		cssNames[k] = v
	}
	return v
}

// cssBox writes an element's inline style, sending only the properties
// that changed since it last sent them, for elements only the text code
// styles: a text's, the measuring element. A table's cells share a font,
// so a new text costs its content and its frame alone.
type cssBox struct {
	style js.Value
	sent  map[string]string
}

func newCSSBox(el js.Value) *cssBox {
	return &cssBox{style: el.Get("style"), sent: map[string]string{}}
}

func (b *cssBox) set(props map[string]string) {
	for k, v := range props {
		b.set1(k, v)
	}
}

// forget has the next set of props send them whatever they are:
// something else set them.
func (b *cssBox) forget(props ...string) {
	for _, k := range props {
		b.sent[k] = "\x00" // no value is
	}
}

// css is the box v's element's styles go through, but its frame, which
// place and sticky cells set.
func (v *view) css() *cssBox {
	if v.elCSS == nil {
		v.elCSS = newCSSBox(v.el)
	}
	return v.elCSS
}

// set1 sets one property; "" removes it, which an unsent one is.
func (b *cssBox) set1(k, v string) {
	if b.sent[k] == v {
		return
	}
	b.sent[k] = v
	b.style.Call("setProperty", cssName(k), v)
}

// setAttr sets an attribute, or removes it when value is empty.
func setAttr(el js.Value, name, value string) {
	if value == "" {
		el.Call("removeAttribute", name)
	} else {
		el.Call("setAttribute", name, value)
	}
}

// place sets v's element at frame f, sending only the edges that
// changed since it last placed it: scrolling a table moves its rows'
// tops alone.
func (v *view) place(f driver.Bounds) {
	if v.elStyle.IsUndefined() {
		v.elStyle = v.el.Get("style")
	}
	old, ok := v.placed, v.placedOK
	v.placed, v.placedOK = f, true
	set := func(k string, was, now driver.Points) {
		if !ok || was != now {
			v.elStyle.Call("setProperty", cssName(k), webstyle.Px(now))
		}
	}
	set("left", old.Origin.X, f.Origin.X)
	set("top", old.Origin.Y, f.Origin.Y)
	set("width", old.Size.Width, f.Size.Width)
	set("height", old.Size.Height, f.Size.Height)
}

func frameStyle(f driver.Bounds) map[string]string {
	return map[string]string{
		"left": webstyle.Px(f.Origin.X), "top": webstyle.Px(f.Origin.Y),
		"width": webstyle.Px(f.Size.Width), "height": webstyle.Px(f.Size.Height),
	}
}

// Text.

// textBase is how both the measuring element and drawn text break lines.
var textBase = map[string]string{"white-space": "pre-wrap", "overflow-wrap": "break-word"}

// whiteSpace is how a text keeps its spaces: on one line, or wrapped.
func whiteSpace(oneLine bool) string {
	if oneLine {
		return "pre"
	}
	return "pre-wrap"
}

// fontStyle is the CSS of a resolved text style.
func fontStyle(t driver.TextStyle) map[string]string {
	family := cssFamily(t.Font.Family)
	italic := "normal"
	if t.Font.Italic {
		italic = "italic"
	}
	lineHeight := "normal"
	if t.LineHeight > 0 {
		lineHeight = webstyle.Px(t.LineHeight)
	}
	align := "start"
	switch t.Align {
	case driver.TextAlignCenter:
		align = "center"
	case driver.TextAlignEnd:
		align = "end"
	case driver.TextAlignJustify:
		align = "justify"
	}
	var lines []string
	if t.Decoration&driver.TextDecorationUnderline != 0 {
		lines = append(lines, "underline")
	}
	if t.Decoration&driver.TextDecorationLineThrough != 0 {
		lines = append(lines, "line-through")
	}
	decoration := "none"
	if len(lines) > 0 {
		decoration = strings.Join(lines, " ")
	}
	decorationColor := "currentcolor"
	if t.DecorationColor != 0 {
		decorationColor = webstyle.Color(t.DecorationColor)
	}
	thickness, offset := "auto", "auto"
	if t.DecorationThickness > 0 {
		thickness = webstyle.Px(t.DecorationThickness)
	}
	if o, ok := t.UnderlineOffset.Points(); ok {
		offset = webstyle.Px(o)
	}
	direction := "ltr"
	if t.RTL {
		direction = "rtl"
	}
	caps, numeric := "normal", "normal"
	if t.Font.Variant&driver.FontSmallCaps != 0 {
		caps = "small-caps"
	}
	var nums []string
	for _, n := range numericVariants {
		if t.Font.Variant&n.bit != 0 {
			nums = append(nums, n.css)
		}
	}
	if len(nums) > 0 {
		numeric = strings.Join(nums, " ")
	}
	wordBreak := "normal"
	if driver.KeepAllWords(t.Font.Language) {
		wordBreak = "keep-all"
	}
	variations := "normal"
	if v := driver.FontCSSVariationSettings(t.Font); v != "" {
		variations = v
	}
	features := "normal"
	if len(t.Font.Features) > 0 {
		if f := driver.FontCSSFeatureSettings(t.Font); f != "" {
			features = f
		}
	}
	return map[string]string{
		"font-family": family, "font-size": webstyle.Px(t.Font.Size), "font-weight": fmt.Sprint(t.Font.Weight),
		"font-style": italic, "line-height": lineHeight, "letter-spacing": webstyle.Px(t.LetterSpacing),
		"color": webstyle.Color(t.Color), "text-align": align, "text-decoration-line": decoration,
		"text-decoration-style": webstyle.DecorationStyles[t.DecorationStyle], "text-decoration-color": decorationColor,
		"text-decoration-thickness": thickness, "text-underline-offset": offset,
		"font-variant-caps": caps, "font-variant-numeric": numeric,
		"font-variation-settings": variations, "font-feature-settings": features,
		"direction": direction, "word-break": wordBreak,
	}
}

// numericVariants are the CSS of font-variant-numeric's values.
var numericVariants = [...]struct {
	bit driver.FontVariant
	css string
}{
	{driver.FontOldstyleNums, "oldstyle-nums"}, {driver.FontLiningNums, "lining-nums"},
	{driver.FontTabularNums, "tabular-nums"}, {driver.FontProportionalNums, "proportional-nums"},
}

// richText is text with the CSS that lays it out: one style for the
// whole and one per span, and its attachments' placeholders.
type richText struct {
	text        string
	language    string
	style       map[string]string
	spans       []span
	attachments []driver.TextAttachment
	// copies are what a copy takes in place of each attachment (driver.TextSpan.Copy).
	copies []string
	// copyItems are extra clipboard representations for single-attachment copies (driver.TextSpan.CopyItem).
	copyItems []*driver.ClipboardItem
	// drawn is CSS over style for the element that draws the text: a
	// clipped text is measured as clamped and drawn cut by its box.
	drawn    map[string]string
	maxLines int
	// para is the paragraph style shared by texts of its style, which
	// style and drawn are.
	para *paragraphStyle
}

// span is a styled run of the text, from byte start to byte end.
type span struct {
	start, end int
	style      map[string]string
	language   string
	link       bool
	cursor     driver.Cursor
	// hidden marks a hidden span's element with data-hidden, which copySelection leaves out as the browser's copy does.
	hidden bool
}

// preparedText is text styled for the browser to lay out.
type preparedText struct {
	s *surface
	richText
	// cut is the text, kept when it ellipsizes at its head or middle,
	// which CSS cannot: Layout cuts it, its last line's rest when it has
	// several (rest).
	cut  *driver.AttributedText
	rest bool
	// line is the canvas font of a text that may be measured on one line
	// on a canvas, empty for one that is not (measure.go).
	line lineFont
}

// textLayout is what the element that draws text needs; the browser lays
// it out at the size the engine measured.
type textLayout struct {
	richText
	// boxes are where the attachments' placeholders landed, in the
	// content box; shown is false for those the line limit cut off.
	boxes []attachmentBox
	s     *surface
	width driver.Points
	// oneLine is a text measured on a canvas that fits its width: the
	// element keeps it on one line, as a fraction of a point between the
	// canvas's width and the page's must not wrap it.
	oneLine bool
	// carets hit-tests the lines, measured when first asked.
	carets driver.LazyCarets
}

// HitTest implements driver.TextHitTester.
func (l *textLayout) HitTest(p driver.Point) driver.Caret { return l.carets.HitTest(p) }

// CaretRect implements driver.TextHitTester.
func (l *textLayout) CaretRect(c driver.Caret) (driver.Bounds, bool) { return l.carets.CaretRect(c) }

// RangeRects implements driver.TextHitTester.
func (l *textLayout) RangeRects(start, end int, out []driver.Bounds) []driver.Bounds {
	return l.carets.RangeRects(start, end, out)
}

// caretLines lays the text out again in the measuring element at its
// width and reads each character's box with a range: its rows are the
// lines, the boxes their clusters, right to left in the scripts written
// so (neutral characters take the direction of the text).
func (l *textLayout) caretLines() driver.CaretLayout {
	p := &preparedText{s: l.s, richText: l.richText}
	m := p.hold()
	defer p.Release()
	l.s.measureCSS.set1("width", webstyle.Px(l.width))
	l.s.measureCSS.set1("max-width", "none")
	l.s.measureCSS.set1("white-space", whiteSpace(l.oneLine))
	defer l.s.measureCSS.set1("white-space", whiteSpace(false))
	defer l.s.measureCSS.set1("width", "max-content")
	origin := m.Call("getBoundingClientRect")
	left, top := origin.Get("left").Float(), origin.Get("top").Float()
	rtl := js.Global().Call("getComputedStyle", m).Get("direction").String() == "rtl"
	r := l.s.doc.Call("createRange")
	var out driver.CaretLayout
	var bottom float64
	unit := 0 // the UTF-16 offset of the node walked
	add := func(start, end int, b js.Value, right bool) {
		x0, y0 := b.Get("left").Float()-left, b.Get("top").Float()-top
		x1, y1 := x0+b.Get("width").Float(), y0+b.Get("height").Float()
		if y1 <= y0 {
			return
		}
		if k := len(out); k == 0 || y0 >= bottom-0.5 {
			if k > 0 {
				out[k-1].End = start
			}
			out = append(out, driver.CaretLine{Start: start, RTL: rtl,
				Box: driver.Bounds{Origin: driver.Point{X: driver.Points(x0), Y: driver.Points(y0)},
					Size: driver.Size{Width: driver.Points(x1 - x0), Height: driver.Points(y1 - y0)}}})
			bottom = y1
		}
		cl := &out[len(out)-1]
		x := min(float64(cl.Box.Origin.X), x0)
		cl.Box.Size.Width = driver.Points(max(float64(cl.Box.Origin.X+cl.Box.Size.Width), x1) - x)
		cl.Box.Origin.X = driver.Points(x)
		cl.Clusters = append(cl.Clusters, driver.CaretCluster{Start: start, End: end, Left: driver.Points(x0),
			Right: driver.Points(x1), RTL: right})
		bottom = max(bottom, y1)
	}
	var walk func(n js.Value)
	walk = func(n js.Value) {
		switch n.Get("nodeType").Int() {
		case 3: // text
			u := 0
			for _, c := range n.Get("data").String() {
				units := len(utf16.Encode([]rune{c}))
				if c != '\n' && c != '\r' {
					r.Call("setStart", n, u)
					r.Call("setEnd", n, u+units)
					add(unit+u, unit+u+units, r.Call("getBoundingClientRect"), writtenRTL(c, rtl))
				}
				u += units
			}
			unit += u
		case 1: // element
			if n.Call("hasAttribute", "data-attachment").Bool() {
				add(unit, unit+1, n.Call("getBoundingClientRect"), rtl)
				unit++
				return
			}
			for c := n.Get("firstChild"); !c.IsNull(); c = c.Get("nextSibling") {
				walk(c)
			}
		}
	}
	if l.text != "" {
		walk(m)
	}
	if len(out) == 0 {
		out = append(out, driver.CaretLine{Box: driver.Bounds{Size: driver.Size{
			Height: driver.Points(origin.Get("height").Float())}}})
	}
	out[len(out)-1].End = unit
	if l.maxLines > 0 && len(out) > l.maxLines {
		out = out[:l.maxLines]
		out[len(out)-1].End = unit
	}
	return out
}

// writtenRTL says whether c runs right to left: a letter of a script
// written so, or a character of no direction in a text that is.
func writtenRTL(c rune, rtl bool) bool {
	switch {
	case unicode.In(c, unicode.Hebrew, unicode.Arabic, unicode.Syriac, unicode.Thaana, unicode.Nko):
		return true
	case unicode.IsLetter(c) || unicode.IsDigit(c):
		return false
	}
	return rtl
}

type attachmentBox struct {
	box   driver.Bounds
	shown bool
}

// Release implements core.TextLayout.
func (*textLayout) Release() {}

// Attachment implements core.AttachmentLayout.
func (l *textLayout) Attachment(i int) (driver.Bounds, bool) {
	if i < 0 || i >= len(l.boxes) {
		return driver.Bounds{}, false
	}
	return l.boxes[i].box, l.boxes[i].shown
}

// Prepare implements core.TextEngine.
func (s *surface) Prepare(t *driver.AttributedText) driver.PreparedText {
	ps := s.paragraphStyle(t)
	style, drawn := ps.style, ps.drawn
	var spans []span
	at := 0
	for _, sp := range t.Spans {
		start, end := max(sp.Start, at), min(sp.End, len(t.Text))
		if start >= end {
			continue
		}
		// Alignment is the paragraph's.
		css := fontStyle(sp.Style)
		delete(css, "text-align")
		if sp.Background.Color != 0 {
			spanBackground(css, sp.Background)
		}
		if sp.Hidden {
			// In place, as the browser hides an inline box: out of copies
			// and screen readers too.
			css["visibility"] = "hidden"
		}
		spans = append(spans, span{start: start, end: end, style: css, language: sp.Style.Font.Language, link: sp.Link, cursor: sp.Cursor, hidden: sp.Hidden})
		at = end
	}
	var copies []string
	var copyItems []*driver.ClipboardItem
	for i, a := range t.Attachments {
		for _, sp := range t.Spans {
			if sp.Start == a.Offset {
				if sp.Copy != "" {
					if copies == nil {
						copies = make([]string, len(t.Attachments))
					}
					copies[i] = sp.Copy
				}
				if sp.CopyItem != nil && len(sp.CopyItem.Representations) > 0 {
					if copyItems == nil {
						copyItems = make([]*driver.ClipboardItem, len(t.Attachments))
					}
					copyItems[i] = sp.CopyItem
				}
			}
		}
	}
	p := &preparedText{s: s, text: t.Text, language: t.Style.Font.Language, style: style, spans: spans,
		attachments: t.Attachments, copies: copies, copyItems: copyItems, drawn: drawn, maxLines: t.MaxLines, para: ps}
	if len(spans) == 0 && len(t.Attachments) == 0 && oneLine(t.Text) {
		p.line = ps.line
	}
	if t.Ellipsize == driver.EllipsizeHead || t.Ellipsize == driver.EllipsizeMiddle {
		switch {
		case t.MaxLines == 1 && !strings.ContainsAny(t.Text, "\n\r"):
			c := *t
			p.cut = &c
		case t.MaxLines > 1:
			c := *t
			p.cut, p.rest = &c, true
		}
	}
	return p
}

// spanBackground paints each inline fragment separately. A background image gives an inset band its own rounded corners without changing the size of the inline box or the text's selection.
func spanBackground(css map[string]string, bg driver.TextBackground) {
	inset := func(l driver.Length) (length string, percent float32) {
		if p, ok := l.Percent(); ok && p > 0 {
			return fmt.Sprintf("%g%%", min(100, p)), min(100, p)
		}
		if p, ok := l.Points(); ok && p > 0 {
			if math.IsInf(float64(p), 1) {
				return "100%", 100
			}
			return webstyle.Px(p), 0
		}
		return "0px", 0
	}
	top, topPct := inset(bg.Top)
	bottom, bottomPct := inset(bg.Bottom)
	css["box-decoration-break"], css["-webkit-box-decoration-break"] = "clone", "clone"
	if top == "0px" && bottom == "0px" {
		css["background-color"] = webstyle.Color(bg.Color)
		css["border-radius"] = webstyle.Px(bg.Radius)
		return
	}
	css["background-size"] = "100% max(0px, calc(100% - " + top + " - " + bottom + "))"
	css["background-repeat"] = "no-repeat"
	// A percentage position is measured over the free space (the top and bottom insets together), rather than the whole inline box.
	y := top
	if topPct > 0 {
		if bottomPct > 0 {
			y = fmt.Sprintf("%g%%", 100*topPct/(topPct+bottomPct))
		} else {
			y = "calc(100% - " + bottom + ")"
		}
	}
	css["background-position"] = "left " + y
	fill := webstyle.Color(bg.Color)
	if bg.Radius <= 0 {
		css["background-image"] = "linear-gradient(" + fill + "," + fill + ")"
		return
	}
	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="100%%" height="100%%" rx="%g" fill="%s"/></svg>`, bg.Radius, fill)
	css["background-image"] = "url(data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svg)) + ")"
}

// paragraphStyle is the CSS of t's paragraph, kept by what makes it: a
// table's cells share a few, and making the CSS anew for every text was
// a third of preparing it. Its maps are shared, never changed.
type paragraphStyle struct {
	style, drawn map[string]string
	line         lineFont // empty when a canvas cannot measure it
	css          string   // the drawn text's, once made (paragraphCSS)
}

type paragraphKey struct {
	style     driver.TextStyleKey
	shadow    driver.TextShadow
	maxLines  int
	ellipsize driver.EllipsizeMode
}

func (s *surface) paragraphStyle(t *driver.AttributedText) *paragraphStyle {
	key := paragraphKey{driver.TextStyleKeyOf(t.Style), t.Shadow, t.MaxLines, t.Ellipsize}
	if ps, ok := s.paragraphs[key]; ok {
		return ps
	}
	style := fontStyle(t.Style)
	// Every property is set, so the measuring element keeps none of the
	// last text's.
	style["display"], style["-webkit-box-orient"], style["-webkit-line-clamp"], style["overflow"] =
		"block", "", "", "visible"
	style["text-shadow"] = webstyle.TextShadow(t.Shadow)
	var drawn map[string]string
	if t.MaxLines > 0 {
		style["display"], style["-webkit-box-orient"], style["-webkit-line-clamp"], style["overflow"] =
			"-webkit-box", "vertical", strconv.Itoa(t.MaxLines), "hidden"
		if t.Ellipsize == driver.EllipsizeClip {
			drawn = map[string]string{"display": "block", "-webkit-box-orient": "", "-webkit-line-clamp": ""}
		}
	}
	ps := &paragraphStyle{style: style, drawn: drawn}
	ps.line, _ = canvasFont(t.Style)
	if s.paragraphs == nil || len(s.paragraphs) >= 1024 {
		s.paragraphs = map[paragraphKey]*paragraphStyle{}
	}
	s.paragraphs[key] = ps
	return ps
}

// spanClass is the class of a span of style css, nil for none, held
// by one more holder.
func (s *surface) spanClass(css map[string]string) *classRule {
	c := s.sortedCSS(css)
	s.css = c
	if len(c) == 0 {
		return nil
	}
	r, _ := s.classSheet().class(string(c))
	return r
}

// sortedCSS is css in the order of its names, in the surface's buffer.
func (s *surface) sortedCSS(css map[string]string) cssText {
	names := make([]string, 0, len(css))
	for k := range css {
		names = append(names, k)
	}
	slices.Sort(names)
	c := s.css[:0]
	for _, k := range names {
		c.add(k, css[k])
	}
	s.css = c
	return c
}

// paragraphCSS is the CSS of a text drawn in paragraph style ps, or of
// r's own style without one.
func (s *surface) paragraphCSS(ps *paragraphStyle, r *richText) cssText {
	if ps != nil && ps.css != "" {
		return cssText(ps.css)
	}
	style, drawn := r.style, r.drawn
	if ps != nil {
		style, drawn = ps.style, ps.drawn
	}
	names := make([]string, 0, len(style)+len(drawn))
	for k := range style {
		if _, ok := drawn[k]; !ok {
			names = append(names, k)
		}
	}
	for k := range drawn {
		names = append(names, k)
	}
	slices.Sort(names)
	var c cssText
	for _, k := range names {
		v, ok := drawn[k]
		if !ok {
			v = style[k]
		}
		c.add(k, v)
	}
	if ps != nil {
		ps.css = string(c)
	}
	return c
}

// verticalAligns are the CSS of the vertical aligns, which core defines
// as CSS's vertical-align of a replaced inline box against the font
// around it. CSS has no font-box center keyword, so VerticalAlignCenter
// falls back to "middle".
var verticalAligns = map[driver.VerticalAlign]string{
	driver.VerticalAlignTextTop:    "text-top",
	driver.VerticalAlignTextBottom: "text-bottom",
	driver.VerticalAlignMiddle:     "middle",
	driver.VerticalAlignCenter:     "middle",
}

// appendText appends the text from byte start to end to el, an empty inline block of its size in place of each attachment's character: the line holds it as core.TextAttachment.Extent says, its baseline its bottom less its Descent, and its view is drawn over it. A block carries what a copy takes in its place in data-copy.
func (r *richText) appendText(doc, el js.Value, start, end int) {
	for i, a := range r.attachments {
		if a.Offset < start || a.Offset >= end {
			continue
		}
		if a.Offset > start {
			el.Call("append", r.text[start:a.Offset])
		}
		align := verticalAligns[a.Align]
		if align == "" {
			align = "baseline"
			if a.Descent > 0 {
				// An empty inline block's baseline is its bottom: lowered, it reaches Descent below the line's.
				align = webstyle.Px(-a.Descent)
			}
		}
		ph := doc.Call("createElement", "span")
		ph.Call("setAttribute", "data-attachment", i)
		if i < len(r.copies) && r.copies[i] != "" {
			ph.Call("setAttribute", "data-copy", r.copies[i])
		}
		if i < len(r.copyItems) && r.copyItems[i] != nil {
			if encoded := encodeWebCopyItem(r.copyItems[i]); encoded != "" {
				ph.Call("setAttribute", "data-copy-item", encoded)
			}
		}
		setStyle(ph, map[string]string{
			"display": "inline-block", "vertical-align": align,
			"width": webstyle.Px(a.Size.Width), "height": webstyle.Px(a.Size.Height),
			"user-select": "none", "-webkit-user-select": "none",
		})
		el.Call("appendChild", ph)
		start = a.Offset + len(string(driver.AttachmentRune))
	}
	if start < end {
		el.Call("append", r.text[start:end])
	}
}

// fill puts the text in el: as it is, or as a <span> per span carrying its byte offset, so a press can tell the character it hit. Links take keyboard focus when interactive. The caller sets el's lang; a span in another language carries its own. held is the classes of el's spans, which fill lets go of for the new ones.
func (r *richText) fill(s *surface, el js.Value, interactive bool, held *spanClasses) {
	s.classes.releaseSpans(held)
	doc := s.doc
	if len(r.spans) == 0 && len(r.attachments) == 0 {
		el.Set("textContent", r.text)
		return
	}
	el.Set("textContent", "")
	at := 0
	for _, sp := range r.spans {
		if sp.start > at {
			r.appendText(doc, el, at, sp.start)
		}
		e := doc.Call("createElement", "span")
		link := sp.link && interactive
		if c := s.spanClass(sp.style); c != nil {
			e.Set("className", c.name)
			*held = append(*held, c)
		}
		if sp.cursor != driver.CursorAuto {
			setStyle(e, map[string]string{"cursor": sp.cursor.Name()})
		}
		if sp.language != r.language && sp.language != "" {
			e.Call("setAttribute", "lang", sp.language)
		}
		r.appendText(doc, e, sp.start, sp.end)
		e.Call("setAttribute", "data-start", sp.start)
		if sp.hidden {
			e.Call("setAttribute", "data-hidden", "")
		}
		if link {
			e.Call("setAttribute", "role", "link")
			e.Call("setAttribute", "tabindex", "0")
		}
		el.Call("appendChild", e)
		at = sp.end
	}
	if at < len(r.text) {
		r.appendText(doc, el, at, len(r.text))
	}
}

// Measure implements core.PreparedText with the browser's layout.
func (p *preparedText) Measure(maxWidth driver.Points) driver.Size {
	if size, ok := p.quick(); ok && (maxWidth.IsAuto() || size.Width <= maxWidth) {
		return size
	}
	m := p.hold()
	limit := "none"
	if !maxWidth.IsAuto() {
		limit = webstyle.Px(maxWidth)
	}
	p.s.measureCSS.set1("max-width", limit)
	r := m.Call("getBoundingClientRect")
	w := r.Get("width").Float()
	if p.text == "" {
		w = 0
	}
	return driver.Size{Width: driver.Points(w), Height: driver.Points(r.Get("height").Float())}
}

// unclamped returns the width of p on one line.
func (p *preparedText) unclamped() driver.Points {
	if size, ok := p.quick(); ok {
		return size.Width
	}
	m := p.hold()
	p.s.measureCSS.set1("max-width", "none")
	return driver.Points(m.Call("getBoundingClientRect").Get("width").Float())
}

// FirstBaseline measures the actual browser line baseline, including the metrics of any fallback fonts. The bottom of an empty inline block with baseline alignment sits on that baseline.
func (l *textLayout) FirstBaseline() (driver.Points, bool) {
	p := &preparedText{s: l.s, richText: l.richText}
	m := p.hold()
	defer p.Release()
	l.s.measureCSS.set1("width", webstyle.Px(l.width))
	l.s.measureCSS.set1("max-width", "none")
	l.s.measureCSS.set1("white-space", whiteSpace(l.oneLine))
	defer l.s.measureCSS.set1("white-space", whiteSpace(false))
	defer l.s.measureCSS.set1("width", "max-content")
	marker := l.s.doc.Call("createElement", "span")
	setStyle(marker, map[string]string{
		"display": "inline-block", "width": "0", "height": "0", "vertical-align": "baseline",
	})
	m.Call("prepend", marker)
	defer marker.Call("remove")
	y := marker.Call("getBoundingClientRect").Get("bottom").Float() - m.Call("getBoundingClientRect").Get("top").Float()
	return driver.Points(y), true
}

// TextLines implements core.LineLayout: the text laid out again in the
// measuring element at its width, its lines the rows its characters'
// boxes fall in, their metrics those of the font each starts in.
func (l *textLayout) TextLines() []driver.TextLine {
	if l.text == "" {
		return nil
	}
	p := &preparedText{s: l.s, richText: l.richText}
	m := p.hold()
	defer p.Release()
	l.s.measureCSS.set1("width", webstyle.Px(l.width))
	l.s.measureCSS.set1("max-width", "none")
	l.s.measureCSS.set1("white-space", whiteSpace(l.oneLine))
	defer l.s.measureCSS.set1("white-space", whiteSpace(false))
	defer l.s.measureCSS.set1("width", "max-content")
	origin := m.Call("getBoundingClientRect")
	left, top := origin.Get("left").Float(), origin.Get("top").Float()
	r := l.s.doc.Call("createRange")
	var lines []driver.TextLine
	var bottom float64
	at := 0 // the byte offset of the node walked
	var walk func(n js.Value)
	walk = func(n js.Value) {
		switch n.Get("nodeType").Int() {
		case 3: // text
			s := n.Get("data").String()
			u := 0
			for i, c := range s {
				units := len(utf16.Encode([]rune{c}))
				r.Call("setStart", n, u)
				r.Call("setEnd", n, u+units)
				u += units
				b := r.Call("getBoundingClientRect")
				x0, y0 := b.Get("left").Float()-left, b.Get("top").Float()-top
				x1, y1 := x0+b.Get("width").Float(), y0+b.Get("height").Float()
				if y1 <= y0 {
					continue
				}
				if k := len(lines); k == 0 || y0 >= bottom-0.5 {
					font := n.Get("parentElement").Call("closest", "span, div")
					lines = append(lines, l.s.lineAt(font, at+i, x0, y0, x1-x0, y1-y0))
					bottom = y1
				} else {
					last := &lines[k-1]
					x := min(float64(last.Bounds.Origin.X), x0)
					right := max(float64(last.Bounds.Origin.X+last.Bounds.Size.Width), x1)
					last.Bounds.Origin.X, last.Bounds.Size.Width = driver.Points(x), driver.Points(right-x)
					bottom = max(bottom, y1)
				}
				lines[len(lines)-1].End = at + i + len(string(c))
			}
			at += len(s)
		case 1: // element
			if n.Call("hasAttribute", "data-attachment").Bool() {
				at += len(string(driver.AttachmentRune))
				return
			}
			for c := n.Get("firstChild"); !c.IsNull(); c = c.Get("nextSibling") {
				walk(c)
			}
		}
	}
	walk(m)
	if l.maxLines > 0 && len(lines) > l.maxLines {
		lines = lines[:l.maxLines]
		lines[len(lines)-1].End = len(l.text)
	}
	return lines
}

// lineAt starts a line at byte offset i, its first character's box
// x, y, w, h, with the metrics of el's font, from a canvas.
func (s *surface) lineAt(el js.Value, i int, x, y, w, h float64) driver.TextLine {
	if s.metrics.IsUndefined() || s.metrics.IsNull() {
		s.metrics = s.doc.Call("createElement", "canvas").Call("getContext", "2d")
	}
	cs := js.Global().Call("getComputedStyle", el)
	s.metrics.Set("font", cs.Get("fontStyle").String()+" "+cs.Get("fontWeight").String()+" "+
		cs.Get("fontSize").String()+" "+cs.Get("fontFamily").String())
	capital := s.metrics.Call("measureText", "H")
	small := s.metrics.Call("measureText", "x")
	return driver.TextLine{Start: i, End: i,
		Bounds:    driver.Bounds{Origin: driver.Point{X: driver.Points(x), Y: driver.Points(y)}, Size: driver.Size{Width: driver.Points(w), Height: driver.Points(h)}},
		Ascender:  driver.Points(capital.Get("fontBoundingBoxAscent").Float()),
		Descender: driver.Points(capital.Get("fontBoundingBoxDescent").Float()),
		CapHeight: driver.Points(capital.Get("actualBoundingBoxAscent").Float()),
		XHeight:   driver.Points(small.Get("actualBoundingBoxAscent").Float()),
	}
}

// hold puts p in the measuring element and returns it.
func (p *preparedText) hold() js.Value {
	m := p.s.measure
	if p.s.measuring != p {
		p.s.measuring = p
		p.s.measureCSS.set(p.style)
		if p.s.measureLang != p.language {
			p.s.measureLang = p.language
			setAttr(m, "lang", p.language)
		}
		if p.text == "" {
			p.s.classes.releaseSpans(&p.s.measureSpans)
			m.Set("textContent", "​") // an empty text keeps a line's height
		} else {
			p.fill(p.s, m, false, &p.s.measureSpans)
		}
	}
	return m
}

// Layout implements core.PreparedText. Where the text has attachments,
// it lays the text out in the measuring element at size's width, as the
// element drawing it will, and reads where their placeholders landed.
func (p *preparedText) Layout(size driver.Size) driver.TextLayout {
	// The most characters that fit around the ellipsis, as a text of
	// their own.
	fits := func(c *driver.AttributedText) bool {
		q := p.s.Prepare(c).(*preparedText)
		defer q.Release()
		return q.unclamped() <= size.Width+0.01
	}
	var cut driver.AttributedText
	switch {
	case p.cut == nil:
	case p.rest:
		// The lines before the last as they wrap, the rest cut.
		whole := *p.cut
		whole.MaxLines = 0
		q := p.s.Prepare(&whole).(*preparedText)
		lines := q.Layout(size).(*textLayout).TextLines()
		q.Release()
		if len(lines) > p.cut.MaxLines {
			cut = p.cut.CutRest(lines[p.cut.MaxLines-1].Start, fits)
		}
	case p.unclamped() > size.Width+0.01:
		cut = p.cut.CutToFit(fits)
	}
	if cut.Text != "" {
		q := p.s.Prepare(&cut).(*preparedText)
		defer q.Release()
		l := q.Layout(size).(*textLayout)
		// Attachments by the app's indices: those cut out are hidden.
		if len(p.cut.Attachments) > 0 {
			boxes := make([]attachmentBox, len(p.cut.Attachments))
			for k, o := range cut.Origin {
				if k < len(l.boxes) && o < len(boxes) {
					boxes[o] = l.boxes[k]
				}
			}
			l.boxes = boxes
		}
		return l
	}
	l := &textLayout{richText: p.richText, s: p.s, width: size.Width}
	if q, ok := p.quick(); ok && q.Width <= size.Width {
		l.oneLine = true
	}
	l.carets.Set(l.caretLines)
	if len(p.attachments) == 0 {
		return l
	}
	m := p.hold()
	p.s.measureCSS.set1("width", webstyle.Px(size.Width))
	p.s.measureCSS.set1("max-width", "none")
	r := m.Call("getBoundingClientRect")
	left, top := r.Get("left").Float(), r.Get("top").Float()
	// A line limit hides the lines below the element's height.
	bottom := top + r.Get("height").Float()
	l.boxes = make([]attachmentBox, len(p.attachments))
	phs := m.Call("querySelectorAll", "[data-attachment]")
	for i := range phs.Length() {
		ph := phs.Index(i)
		k, err := strconv.Atoi(ph.Call("getAttribute", "data-attachment").String())
		if err != nil || k >= len(l.boxes) {
			continue
		}
		b := ph.Call("getBoundingClientRect")
		y := b.Get("top").Float()
		l.boxes[k] = attachmentBox{
			box: driver.Bounds{
				Origin: driver.Point{X: driver.Points(b.Get("left").Float() - left), Y: driver.Points(y - top)},
				Size:   p.attachments[k].Size,
			},
			shown: y+b.Get("height").Float() <= bottom+0.5,
		}
	}
	p.s.measureCSS.set1("width", "max-content")
	return l
}

// Release implements core.PreparedText.
func (p *preparedText) Release() {
	if p.s.measuring == p {
		p.s.measuring = nil
	}
}

// Mounting.

// scrollTo is a batch's scroll of a view, made once its other changes
// are in.
type scrollTo struct {
	v        *view
	to       driver.Point
	animated bool
	relative bool
}

func (s *surface) surfaceEngine() *engine.Engine {
	if eng := s.boundEngine.Load(); eng != nil {
		return eng
	}
	return s.engine
}

// BindEngine implements engine.EngineBinder.
func (s *surface) BindEngine(e *engine.Engine) {
	s.boundEngine.Store(e)
}

// BarrierCapabilities implements engine.BarrierReporter.
func (s *surface) BarrierCapabilities() engine.BarrierCapabilities {
	return engine.BarrierCapabilities{Applied: true, Presented: true}
}

// MountsAtOnce implements engine.SharedMounter: Mount applies a batch
// before it returns.
func (s *surface) MountsAtOnce() {}

// Mount implements engine.Platform; the page has one thread, so it
// applies the batch right away.
func (s *surface) Mount(b *driver.MountBatch) {
	s.MountCommit(0, b)
}

// MountCommit implements engine.SequencedMounter: applies synchronously on the
// page thread (WaitApplied completes on return via SharedMounter) and schedules
// MarkPresented on the next requestAnimationFrame callback.
func (s *surface) MountCommit(seq uint64, b *driver.MountBatch) {
	if s.closed {
		return
	}
	if s.perf != nil && !b.Sent.IsZero() {
		s.perf.RecordLatency(time.Since(b.Sent))
	}
	done := s.perfWork(true)
	driver.Apply(b, s.mount)
	done()
	s.announceDrawn()
	if seq > 0 && !s.closed {
		s.schedulePresent(seq)
	}
}

func (s *surface) schedulePresent(seq uint64) {
	s.pendingPresent = max(s.pendingPresent, seq)
	if s.presentScheduled {
		return
	}
	g := js.Global()
	if g.Get("requestAnimationFrame").Type() != js.TypeFunction {
		doneSeq := s.pendingPresent
		s.pendingPresent = 0
		if eng := s.surfaceEngine(); eng != nil && doneSeq > 0 {
			eng.MarkPresented(eng.SurfaceID(), doneSeq)
		}
		return
	}
	if s.presentRAFFn.IsUndefined() {
		s.presentRAFFn = js.FuncOf(func(_ js.Value, _ []js.Value) any {
			s.presentScheduled = false
			s.presentRAFID = js.Undefined()
			if s.closed {
				return nil
			}
			doneSeq := s.pendingPresent
			s.pendingPresent = 0
			if eng := s.surfaceEngine(); eng != nil && doneSeq > 0 {
				eng.MarkPresented(eng.SurfaceID(), doneSeq)
			}
			return nil
		})
	}
	s.presentScheduled = true
	s.presentRAFID = g.Call("requestAnimationFrame", s.presentRAFFn)
}

// announceDrawn tells nsgo.js, the loader, once the app's first frame is in the page, so the page's launch screen fades away over it rather than leaving before the app draws.
func (s *surface) announceDrawn() {
	if s.drawn || s.root == nil {
		return
	}
	s.drawn = true
	if shown := wasmhost.Field("shown"); shown.Type() == js.TypeFunction {
		shown.Invoke()
	}
}

// mount applies b to the page at once, which runs on its one thread.
func (s *surface) mount(b *driver.MountBatch) {
	s.devGeometry.Begin(b.GeometryVersion)
	defer func() { s.devGeometry.End(); s.reportGeometry() }()
	defer collectLater()
	s.batch++
	var lb *layoutBatch
	if b.LayoutAnimation != nil && !s.motionReduced() {
		lb = &layoutBatch{anim: b.LayoutAnimation, created: map[driver.NodeID]bool{}}
	}
	var scrolls []scrollTo
	for i := range b.Items {
		it := &b.Items[i]
		if it.Kind != driver.ItemFrame && it.Kind != driver.ItemText {
			s.dom.flush()
		}
		switch it.Kind {
		case driver.ItemAnimation:
			s.animator.Apply(it.Animation())
			continue
		case driver.ItemCreate:
			v := s.create(it.ID, it.View)
			if lb != nil {
				lb.created[it.ID] = true
			}
			if it.ID == b.Root {
				s.root = v
				s.host.Call("appendChild", v.el)
			}
			continue
		case driver.ItemAlert:
			if fn, ok := webAlerts.Get(); ok {
				fn(s, it.Alert())
			}
			continue
		case driver.ItemDismissKeyboard:
			if el := s.doc.Get("activeElement"); editing(el) {
				el.Call("blur")
			}
			continue
		case driver.ItemSetClipboard:
			s.setClipboard(it.Value)
			continue
		case driver.ItemClearTextSelection:
			s.clearSelection()
			continue
		case driver.ItemClearClipboard:
			s.clearClipboard(it.Value)
			continue
		case driver.ItemReadClipboard:
			s.readClipboard(it)
			continue
		case driver.ItemDiskSpace:
			if fn, ok := webDiskSpaces.Get(); ok {
				fn(s, it.Count)
			}
			continue
		case driver.ItemSetClipboardImage:
			if fn, ok := webClipboardImages.Get(); ok {
				if data, ok := it.Data().([]byte); ok {
					fn(s, data)
				}
			}
			continue
		case driver.ItemOpenURL:
			s.openURL(it.Value, it.Count)
			continue
		case driver.ItemKeepAwake:
			if it.Awake() != nil && it.Awake().Display {
				if fn, ok := webAwakeKeep.Get(); ok {
					fn(s, it.Count)
				}
			}
			continue
		case driver.ItemReleaseAwake:
			if fn, ok := webAwakeRelease.Get(); ok {
				fn(s, it.Count)
			}
			continue
		case driver.ItemSensor:
			if fn, ok := webSensors.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemBiometricAvailability, driver.ItemBiometricAuthenticate:
			s.engine.Dispatch(driver.NoBiometric(it))
			continue
		case driver.ItemAuthSession:
			if fn, ok := webAuthSessions.Get(); ok {
				fn(s, it.Count, *it.Auth())
			}
			continue
		case driver.ItemAudio:
			if fn, ok := webAudios.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemSpeech:
			if fn, ok := webSpeeches.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemSpeak:
			if fn, ok := webSpeaks.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemWebCookies:
			// A page reaches no frame's cookie store, and none of another origin's or an HttpOnly one at all.
			s.engine.Dispatch(driver.NoWebCookies(it))
			continue
		case driver.ItemNotificationPermission, driver.ItemShowNotification, driver.ItemCloseNotification, driver.ItemBadge, driver.ItemTaskProgress:
			if fn, ok := webNotifications.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemPermission:
			if fn, ok := webPermissions.Get(); ok {
				fn(s, it.Count, *it.Permission())
			}
			continue
		case driver.ItemPickImages, driver.ItemPickFiles, driver.ItemPickDirectories,
			driver.ItemPickScreenColor, driver.ItemShare, driver.ItemSaveFile:
			if fn, ok := webFilePickers.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemTakePhoto, driver.ItemScanCode:
			if fn, ok := webCameras.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemOpenDirectory, driver.ItemReleaseDirectory:
			s.engine.Dispatch(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoDirectoryPersistence})
			continue
		case driver.ItemOpenFile:
			s.engine.Dispatch(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoFileOpener})
			continue
		case driver.ItemRevealFile, driver.ItemTrashFile:
			s.engine.Dispatch(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoFileRevealer})
			continue
		case driver.ItemInstallPackage:
			s.engine.Dispatch(driver.NoPackageInstaller(it.Count))
			continue
		case driver.ItemCapture:
			if fn, ok := webCaptures.Get(); ok {
				fn(s, it.ID, it.Count)
			}
			continue
		case driver.ItemRenderDrawing:
			if fn, ok := webRenderDrawings.Get(); ok {
				fn(s, it.Count, it.RenderDrawing())
			} else {
				s.engine.Dispatch(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoDrawingRenderer})
			}
			continue
		case driver.ItemAppearance:
			s.setAppearance(it.Appearance)
			continue
		case driver.ItemDirection:
			s.rtl, s.language = it.RTL, it.Language
			continue
		case driver.ItemCheckForUpdates:
			s.checkForUpdates(it)
			continue
		case driver.ItemQuit:
			if it.On {
				s.restartUpdatedPage()
			}
			continue
		case driver.ItemPopupMenu:
			// No toasts; a page neither quits nor shows native menus, and
			// the core never asks it to.
			continue
		case driver.ItemPointerLock:
			if fn, ok := webPointerLocks.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemImageInfo:
			if fn, ok := webImageSizes.Get(); ok {
				fn(s, it)
			}
			continue
		case driver.ItemKeepImage:
			if fn, ok := webImageKeep.Get(); ok {
				fn(s, it.Value)
			}
			continue
		case driver.ItemReleaseImage:
			if fn, ok := webImageRelease.Get(); ok {
				fn(s, it.Value)
			}
			continue
		case driver.ItemImageCacheLimit:
			if fn, ok := webImageLimit.Get(); ok {
				fn(s, it.Bytes)
			}
			continue
		case driver.ItemTrimMemory:
			if fn, ok := webImageTrim.Get(); ok {
				fn(s)
			}
			continue
		case driver.ItemAnnounce:
			s.announce(it.Value)
			continue
		case driver.ItemHapticPattern:
			s.playHapticPattern(it.HapticPattern())
			continue
		case driver.ItemKeymap:
			s.setKeymap(it.Keys(), it.HeldKeys, it.HeldMouseButtons)
			continue
		case driver.ItemTitle:
			s.setPageTitle(it.Value)
			continue
		case driver.ItemPageHead:
			if it.Head() != nil {
				s.setPageHead(*it.Head())
			}
			continue
		case driver.ItemStatusBar, driver.ItemBackUnhandled, driver.ItemBackPreview, driver.ItemMenu, driver.ItemRequestReview:
			// A page has no status bar, menu bar or store review prompt, and
			// the browser's back is its own.
			continue
		case driver.ItemHistory:
			s.setHistory(int(it.Count), it.Address())
			continue
		case driver.ItemOrientation:
			s.setOrientation(driver.Orientation(it.Count))
			continue
		case driver.ItemWindow:
			s.windowCommand(it.Window())
			continue
		case driver.ItemBlockNative:
			s.touch.blocked = it.ID != 0
			continue
		case driver.ItemReleaseOffscreen:
			if fn, ok := webReleaseOffscreens.Get(); ok {
				fn(s, it.OffscreenID)
			}
			continue
		}
		v := s.view(it.ID)
		if v == nil {
			continue
		}
		switch it.Kind {
		case driver.ItemInsert:
			parent := s.view(it.Parent)
			if parent == nil {
				continue
			}
			ref := js.Null()
			if before := s.view(it.Before); before != nil && before.outer().Get("parentNode").Equal(parent.content) {
				ref = before.outer()
			}
			if el := v.outer(); canMove() && el.Get("isConnected").Bool() && parent.content.Get("isConnected").Bool() {
				// One step keeps what removing it loses: scroll offsets,
				// an iframe's page, the focus.
				parent.content.Call("moveBefore", el, ref)
			} else {
				parent.content.Call("insertBefore", el, ref)
			}
			b := driver.Edges{}
			if parent.content.Equal(parent.el) {
				b = parent.border
			}
			v.unborder(b)
			if parent.grouped || v.el.Call("hasAttribute", "aria-hidden").Bool() {
				hidden := parent.grouped || v.viewProps().ElementsHidden && v.kind != driver.KindInput
				setAttr(v.el, "aria-hidden", map[bool]string{true: "true"}[hidden])
			}
			// A text's children are its attachments, which copying leaves
			// out.
			v.el.Get("classList").Call("toggle", "nsgo-attachment", parent.kind == driver.KindText)
			if v.kind == driver.KindModal && !v.presented {
				v.presented = true
				s.present(v)
				s.cover(v)
			}
			s.appear(v, lb, it.Parent)
			if v.framed && v.el.Get("isConnected").Bool() {
				// Kept content can move between scroll views without a new drawing, and a new subtree's canvases drew before it reached the page. A subtree still being assembled waits for its root's insert, so each canvas is checked once.
				if ch := canvases.Load(); ch != nil {
					ch.refreshScale(s, v.el)
				}
			}
			s.markGlassDirty()
		case driver.ItemRemove:
			if el := v.outer(); canMove() && el.Get("isConnected").Bool() {
				// Parked, not taken out of the page, so its scroll offsets and
				// an iframe's page are there when it is inserted again.
				s.parked.Call("moveBefore", el, js.Null())
			} else {
				el.Call("remove")
			}
			s.markGlassDirty()
		case driver.ItemDelete:
			// Forgotten first, so events its removal fires are not sent.
			s.views[it.ID] = nil
			s.removeGlassView(v)
			if v.sc != nil {
				v.sc.stopRaster()
				v.sc.stopZoom()
			}
			if v.bar != nil {
				v.bar.stop()
			}
			v.stopTransformRaster()
			delete(s.slicedCanvases, v)
			delete(s.stickyBound, v)
			s.dom.forget(it.ID)
			if v.kind == driver.KindModal {
				if v.cancelAnim != nil {
					v.cancelAnim()
				}
				defer s.uncover(v) // once the batch is in
				id := v.id
				defer s.engine.Dispatch(driver.Event{Kind: driver.EventModalDismissed, ID: id})
			}
			if v.track.Truthy() {
				v.track.Call("remove")
			}
			vanishing := s.vanish(v, lb)
			if !vanishing {
				v.el.Call("remove")
			}
			s.animator.Forget(v.id)
			delete(s.transitions, v)
			s.endEffect(v)
			if s.drag == v {
				s.drag = nil
			}
			if v.sc != nil {
				s.dropGlide(v)
			}
			if !vanishing { // a fading element keeps its rules until it is gone (vanish)
				s.freeClasses(v)
			}
			if v.component != nil {
				v.component.Close()
			}
			if v.layout != nil {
				v.layout.Release()
			}
			if v.image != nil {
				v.image.release()
			}
			if v.gl != nil {
				v.gl.release()
			}
			if v.gpu != nil {
				if g := gpus.Load(); g != nil {
					g.release(v.gpu)
				}
				v.gpu = nil
			}
			if v.web != nil {
				v.web.close()
			}
			if v.video != nil {
				v.video.release()
			}
			s.setOutside(v, false)
			if v.layoutMotion != nil {
				delete(s.layoutMotions, v)
				v.layoutMotion = nil
			}
			v.listeners.release()
			v.stopKeyframes()
			if v.input != nil {
				v.input.listeners.release()
			}
		case driver.ItemMatch:
			s.dom.flush()
			s.match(v, s.view(it.Before), lb)
		case driver.ItemFrame:
			v.frame = it.Frame
			switch {
			case v.track.Truthy():
				s.dom.flush()
				s.placeTrack(v)
			case s.dom.ok && lb == nil && it.Transition() == nil && v.layoutMotion == nil:
				s.dom.frame(opFrame, v.id, it.Frame, v.placed, !v.placedOK)
				v.placed, v.placedOK = it.Frame, true
			default:
				s.dom.flush()
				if !s.moveFrame(v, it, lb) {
					v.place(it.Frame)
				}
			}
			v.framed = true
			if v.size != it.Frame.Size {
				s.dom.flush()
				v.size = it.Frame.Size
				if v.image != nil {
					v.image.draw(v.size)
				}
				if v.kind == driver.KindCanvas {
					if ch := canvases.Load(); ch != nil {
						ch.paint(s, v)
					}
				}
				if v.kind == driver.KindShader {
					if sh := shaders.Load(); sh != nil {
						sh.shadeLater(s, v)
					}
				}
				if v.kind == driver.KindGPU && v.gpu != nil {
					if g := gpus.Load(); g != nil {
						g.resize(s, v)
					}
				}
				if v.kind == driver.KindScroll {
					v.placeContent() // centering and snap points follow the size
					s.placeEdges(v)
				}
				s.redrawGradients(v)
				if len(s.slicedCanvases) > 0 {
					s.checkSlicedCanvases()
				}
			}
		case driver.ItemViewStyle:
			prev := *v.viewStyle()
			v.style = it.ViewStyle
			s.updateStyleTransition(v, prev)
			v.styled = true
			s.setViewStyle(v, it.ViewStyle)
			if v.animated.Set != 0 {
				s.animator.Touch(v.id)
			}
		case driver.ItemNative:
			if nh := natives.Load(); nh != nil {
				nh.configure(s, v, it.Native())
			}
		case driver.ItemNativeCommand:
			if nh := natives.Load(); nh != nil {
				nh.command(v, it.Value, it.Data())
			}
		case driver.ItemText:
			s.setText(v, it.Text)
		case driver.ItemInput:
			s.setInput(v, it.Input())
		case driver.ItemImage:
			if fn, ok := webImages.Get(); ok {
				fn(s, v, it.Image())
			}
		case driver.ItemWeb:
			if wh := webViews.Load(); wh != nil {
				wh.setWeb(s, v, it.Web())
			}
		case driver.ItemWebCommand:
			if it.WebCommand == driver.WebSnapshotPage {
				// A cross-origin iframe's pixels are not the page's to read.
				s.engine.Dispatch(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoWebSnapshot})
				continue
			}
			if wh := webViews.Load(); wh != nil {
				wh.command(s, v, it.WebCommand, it.Value, it.Data())
			}
		case driver.ItemVideo:
			if v.video != nil {
				if vh := videos.Load(); vh != nil {
					vh.setVideo(s, v, it.Video())
				}
			}
		case driver.ItemVideoSeek:
			if vh := videos.Load(); vh != nil {
				vh.seek(v, it.Time)
			}
		case driver.ItemPictureInPictureCommand:
			if v.video != nil {
				v.video.pip.command(it.Count)
			}
		case driver.ItemModal:
			v.modal = it.Modal().Animation
		case driver.ItemCanvas:
			if v.kind == driver.KindCanvas {
				if ch := canvases.Load(); ch != nil {
					ch.setDrawing(s, v, it.Drawing)
				}
			}
		case driver.ItemShader:
			if sh := shaders.Load(); sh != nil {
				if v.gl != nil && it.Shader() != nil && it.Shader().Role == driver.ShaderFill {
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
			if v.fx != nil {
				v.fx.stale = true
				s.startTicking()
			}
		case driver.ItemGPU:
			if v.gpu != nil && it.GPU() != nil {
				if g := gpus.Load(); g != nil {
					g.configure(s, v, *it.GPU())
				}
			}
		case driver.ItemScrollTo:
			if v.kind == driver.KindScroll {
				// The browser clamps the offset and reports the scroll.
				// It lays the page out to know where it can scroll, so it
				// waits for the batch's other changes: one layout for all.
				v.sc.applied++
				s.interruptMomentum(v)
				scrolls = append(scrolls, scrollTo{v: v, to: it.Point, animated: it.Animated})
			} else if v.kind == driver.KindInput && v.input != nil {
				v.input.applied++
				scrolls = append(scrolls, scrollTo{v: v, to: it.Point, animated: it.Animated})
			}
		case driver.ItemScrollBy:
			if v.kind == driver.KindScroll {
				v.sc.applied++
				scrolls = append(scrolls, scrollTo{v: v, to: it.Point, relative: true})
			}
		case driver.ItemStickyCells:
			if v.kind == driver.KindScroll {
				s.setSticky(v, it.Sticky())
			}
		case driver.ItemZoomTo:
			if v.kind == driver.KindScroll {
				s.zoomCommand(v, it.Zoom(), it.Animated)
			}
		case driver.ItemInputValue:
			if v.input != nil {
				s.inputValue(v, it.Value, it.Count)
			}
		case driver.ItemSelection:
			if v.input != nil {
				s.selectInput(v, it.Selection)
			}
		case driver.ItemEvents:
			s.setEvents(v, it.Events)
		case driver.ItemAccessibilityLabel:
			if v.viewProps().Label != it.Value {
				cp := *v.viewProps()
				cp.Label = it.Value
				v.props = &cp
			}
			el := v.el
			if v.kind == driver.KindInput {
				el = v.inner
			}
			setAttr(el, "aria-label", it.Value)
		case driver.ItemAccessibilityFocus:
			v.focusAccessibilityNode(it.Value)
		case driver.ItemViewProps:
			v.disabled = it.ViewProps.Disabled
			v.props = it.ViewProps
			s.setDocumentProps(v, it.ViewProps)
			setViewProps(v, it.ViewProps)
			s.setPointer(v, it.ViewProps)
			if v.input != nil {
				v.input.props = it.ViewProps
			}
			s.setSelection(v, it.ViewProps)
			if v.panActivation != it.ViewProps.PanActivation {
				v.panActivation = it.ViewProps.PanActivation
				s.setFeel(v)
			}
		case driver.ItemScrollConfig:
			if v.kind == driver.KindScroll {
				s.configureScroll(v, it.Scroll())
			}
		case driver.ItemScrollContent:
			v.scroll = it.Size
			v.placeContent()
			for _, c := range v.sc.tracks {
				s.placeTrack(c)
			}
		case driver.ItemFocus:
			s.dom.flush()
			if v.kind == driver.KindInput {
				v.inner.Call("focus")
			} else if v.viewProps().FocusStop(v.events) {
				v.el.Call("focus")
			}
		case driver.ItemBlur:
			if v.kind == driver.KindInput {
				v.inner.Call("blur")
			} else {
				v.el.Call("blur")
			}
		}
	}
	s.dom.flush()
	if s.selectedArea != nil {
		s.selectionChanged()
	}
	for _, sc := range scrolls {
		if sc.v.kind == driver.KindInput {
			s.scrollInputTo(sc.v, sc.to, sc.animated)
		} else if sc.relative {
			sc.v.scrollBy(sc.to)
		} else {
			s.scrollTo(sc.v, sc.to, sc.animated)
		}
	}
	s.applyAnimated()
	if sh := shaders.Load(); sh != nil {
		sh.changedShaders(s)
	}
	if s.glass != nil {
		if s.glass.dirty {
			s.syncGlass()
		} else if s.glass.active {
			s.requestGlassPaint()
		}
	}
	if g := gpus.Load(); g != nil {
		g.initPending(s)
	}
	if s.animator.Running() || len(s.shading) > 0 || len(s.transitions) > 0 {
		s.startTicking()
	}
}

// RequestFrame implements engine.Platform: the app waits for the next
// display frame. The page runs everything on one thread, so no hop is
// needed here.
func (s *surface) RequestFrame() {
	s.frameWanted = true
	s.startTicking()
}

// SubmitGPU executes an off-commit GPUFrame directly on the target KindGPU view without triggering a UI view-tree commit.
func (s *surface) SubmitGPU(frame driver.GPUFrame) {
	// The frame's data is copied into WebGPU's or WebGL's queue as it is submitted, so its sender may reuse that memory now (gpu.FrameFence), whether or not a view took it.
	if frame.OnComplete != nil {
		defer frame.OnComplete()
	}
	v := s.view(frame.ViewID)
	if v == nil || v.gpu == nil {
		return
	}
	v.gpu.submit(frame)
}

// baseCSS places the elements the surface makes (nsgo-el) where their
// frames say, starts views (nsgo-view) without a border or the browser's
// focus ring, so their styles only write what they draw, breaks texts'
// lines (nsgo-text) as the measuring element does (textBase), and takes
// the browser's own look off text fields (nsgo-field).
const baseCSS = `.nsgo-el { position: absolute; box-sizing: border-box; margin: 0; left: 0; top: 0; }
.nsgo-el:is(h1,h2,h3,h4,h5,h6,a) { font: inherit; color: inherit; text-decoration: none; cursor: inherit; }
.nsgo-view { border: 0 solid transparent; outline: none; }
.nsgo-text { white-space: pre-wrap; overflow-wrap: break-word; }
.nsgo-field { padding: 0; border: 0; outline: none; background: transparent; resize: none; }`

func (s *surface) element(tag string) js.Value {
	el := s.doc.Call("createElement", tag)
	el.Set("className", "nsgo-el")
	return el
}

func (s *surface) create(id driver.NodeID, kind driver.ViewKind) *view {
	for len(s.views) <= int(id) {
		s.views = append(s.views, nil)
	}
	// A new view has the default style and no props or events: the core
	// sends them only when they differ, and the element shows them as it is.
	v := &view{id: id, kind: kind, el: s.element("div"), style: &driver.DefaultViewStyle, born: s.batch,
		accessPrefix: fmt.Sprintf("nsgo-a11y-%p-", s)}
	v.el.Get("classList").Call("add", "nsgo-view")
	v.el.Set("nsgoID", int(id))
	v.content = v.el
	switch kind {
	case driver.KindText:
		v.inner = s.element("div")
		v.inner.Get("classList").Call("add", "nsgo-text")
		v.textCSS = newCSSBox(v.inner)
		v.el.Call("appendChild", v.inner)
	case driver.KindInput:
		s.createInput(v)
	case driver.KindImage:
		s.createImage(v)
	case driver.KindWeb:
		if wh := webViews.Load(); wh != nil {
			wh.create(s, v)
		}
	case driver.KindVideo:
		if vh := videos.Load(); vh != nil {
			vh.create(s, v)
		}
	case driver.KindModal:
		v.el.Call("setAttribute", "aria-modal", "true")
	case driver.KindCanvas:
		v.inner = s.element("canvas")
		setStyle(v.inner, map[string]string{"width": "100%", "height": "100%"})
		v.el.Call("appendChild", v.inner)
	case driver.KindShader:
		if sh := shaders.Load(); sh != nil {
			sh.create(s, v)
		}
	case driver.KindGPU:
		if g := gpus.Load(); g != nil {
			g.create(s, v)
		}
	case driver.KindScroll:
		v.css().set1("overflow", "auto")
		v.content = s.element("div")
		v.el.Call("appendChild", v.content)
		s.newScroll(v)
	}
	s.views[id] = v
	el := v.el
	if kind == driver.KindInput {
		el = v.inner
	}
	setAttr(el, "id", v.accessPrefix+strconv.FormatUint(uint64(v.id), 10))
	s.dom.register(v)
	return v
}

func (s *surface) setViewStyle(v *view, vs *driver.ViewStyle) {
	border := driver.All(vs.BorderWidth)
	if vs.Borders != (driver.Edges{}) {
		border = vs.Borders
	}
	if im := v.image; im != nil && im.tint != vs.TintColor {
		im.tint = vs.TintColor
		im.draw(v.size)
	}
	if border != v.border {
		v.border = border
		switch v.kind {
		case driver.KindScroll:
			v.placeContent()
		case driver.KindCanvas:
			if ch := canvases.Load(); ch != nil {
				ch.paint(s, v)
			}
		case driver.KindShader:
			if sh := shaders.Load(); sh != nil {
				sh.shadeLater(s, v)
			}
		case driver.KindGPU:
			if g := gpus.Load(); g != nil {
				g.resize(s, v)
			}
		}
		if v.kind != driver.KindScroll {
			kids := v.el.Get("children")
			for i := range kids.Length() {
				el := kids.Index(i)
				if kid := s.viewOf(el); kid != nil {
					kid.unborder(border)
				} else if el.Equal(v.inner) && (v.kind == driver.KindText || v.kind == driver.KindInput) {
					unborder(el, border)
				}
			}
		}
	}
	s.syncGlassView(v)
	s.setLook(v)
	s.setFeel(v)
	s.setKeyframes(v, vs.Animation)
	s.followTransform(v, false)
	if len(s.slicedCanvases) > 0 {
		s.checkSlicedCanvases()
	}
}

// setLook gives v the class of its view style, at its size.
func (s *surface) setLook(v *view) {
	c := s.css[:0]
	viewCSS(&c, v.viewStyle(), v.size, v.kind, v.glassActive, s.shownDark())
	s.setClass(v.el, &v.look, c)
	s.css = c
}

// viewCSS appends the CSS of view style vs at size. A scroll view's
// overflow is its configuration's.
func viewCSS(c *cssText, vs *driver.ViewStyle, size driver.Size, kind driver.ViewKind, glassActive, dark bool) {
	if vs.Hidden {
		c.add("display", "none")
	}
	switch {
	case vs.Glass != driver.GlassNone && glassActive:
		// The glass shader draws vs.Background as its tint.
	case vs.Glass != driver.GlassNone:
		c.add("background-color", webstyle.GlassFallbackTint(vs, dark))
	default:
		c.add("background-color", webstyle.Fill(vs.Background))
	}
	c.add("opacity", webstyle.Opacity(vs.Opacity))
	c.add("transform", webstyle.Transform(vs.Transform))
	c.add("transition", webstyle.Transition(vs.Transition))
	decorCSS(c, vs, size, glassActive, dark)
	border, colors := driver.All(vs.BorderWidth), driver.AllColors(vs.BorderColor)
	if vs.Borders != (driver.Edges{}) {
		border, colors = vs.Borders, vs.BorderColors
	}
	if ls := webstyle.LineStyle(vs.BorderStyle); ls != "solid" {
		c.add("border-style", ls)
	}
	if border != (driver.Edges{}) {
		if border == driver.All(border.Top) {
			c.add("border-width", webstyle.Px(border.Top))
		} else {
			c.add("border-width", webstyle.Px(border.Top)+" "+webstyle.Px(border.Right)+" "+webstyle.Px(border.Bottom)+" "+webstyle.Px(border.Left))
		}
	}
	if colors == driver.AllColors(colors.Top) {
		c.add("border-color", webstyle.Fill(colors.Top))
	} else {
		c.add("border-color", webstyle.Color(colors.Top)+" "+webstyle.Color(colors.Right)+" "+webstyle.Color(colors.Bottom)+" "+webstyle.Color(colors.Left))
	}
	if kind != driver.KindScroll && vs.Clip {
		c.add("overflow", clipOverflow())
	}
}

// setFeel gives v the class of what its events and props make of the
// pointer.
func (s *surface) setFeel(v *view) {
	c := v.feelCSSWith(s.css[:0], s)
	s.setClass(v.el, &v.feel, c)
	s.css = c
}

// feelCSS appends to c what v's events and props make of the pointer:
// its cursor only from Style.Cursor or Style.CursorImage, so pressable views
// keep the arrow as on the desktops; the browser's touch scrolling and zooming
// kept out of its gestures; pressable views and views with gestures keep the
// page's own text selection, callout and tap highlight out, and a selection
// area selects text.
func (v *view) feelCSS(c cssText) cssText {
	return v.feelCSSWith(c, nil)
}

func (v *view) feelCSSWith(c cssText, s *surface) cssText {
	vs := v.viewStyle()
	if vs.CursorImage != nil {
		var dpr float32 = 1
		if s != nil && s.env.PixelRatio > 0 {
			dpr = s.env.PixelRatio
		}
		url1x := s.cursorURL(vs.CursorImage.Image)
		url2x := s.cursorURL(vs.CursorImage.Image2x)
		for _, decl := range webstyle.CustomCursorDeclarations(vs.Cursor, vs.CursorImage, url1x, url2x, dpr) {
			c.add("cursor", decl)
		}
	} else if vs.Cursor != driver.CursorAuto {
		c.add("cursor", vs.Cursor.Name())
	}
	if v.kind != driver.KindInput {
		c.add("touch-action", v.touchAction())
		switch {
		case v.pressable() || v.hasGestures():
			c.add("user-select", "none")
			c.add("-webkit-user-select", "none")
			c.add("-webkit-touch-callout", "none")
		case v.area:
			c.add("user-select", "text")
			c.add("-webkit-user-select", "text")
		}
		if v.pressable() {
			c.add("-webkit-tap-highlight-color", "transparent")
		}
	}
	return c
}

// unborder places el, framed from its parent view's origin, where the
// frame says: CSS places it inside the parent's border b.
func unborder(el js.Value, b driver.Edges) {
	setStyle(el, map[string]string{"margin-left": webstyle.Px(-b.Left), "margin-top": webstyle.Px(-b.Top)})
}

// unborder places v's element inside its parent's border b, unless it is
// there: a new element is at no border.
func (v *view) unborder(b driver.Edges) {
	if b.Left != v.unbordered.Left || b.Top != v.unbordered.Top {
		v.unbordered = b
		unborder(v.el, b)
	}
}

// present animates a modal in as it is first inserted and reports EventModalShown once its entrance finishes (or at once without one); reduced motion fades what would slide.
func (s *surface) present(v *view) {
	id := v.id
	shown := func() {
		if s.view(id) == v {
			s.engine.Dispatch(driver.Event{Kind: driver.EventModalShown, ID: id})
		}
	}
	anim := v.modal
	if s.navigating(s.root) {
		shown()
		return // the dialog's shader draws its coming
	}
	if anim == driver.ModalSlide && s.motionReduced() {
		anim = driver.ModalFade
	}
	var wa js.Value
	switch anim {
	case driver.ModalSlide:
		wa = animate(v.el, map[string]any{"transform": "translateY(100%)"}, int(driver.ModalSlide.Duration().Milliseconds()), "cubic-bezier(0.2, 0.8, 0.2, 1)")
	case driver.ModalFade:
		wa = animate(v.el, map[string]any{"opacity": 0}, int(driver.ModalFade.Duration().Milliseconds()), "ease-out")
	default:
		shown()
		return
	}
	if !wa.Truthy() {
		shown()
		return
	}
	var finishFn, cancelFn js.Func
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		v.presentAnim = js.Undefined()
		v.cancelAnim = nil
		finishFn.Release()
		cancelFn.Release()
	}
	finishFn = js.FuncOf(func(js.Value, []js.Value) any {
		release()
		shown()
		return nil
	})
	cancelFn = js.FuncOf(func(js.Value, []js.Value) any {
		release()
		return nil
	})
	wa.Set("onfinish", finishFn)
	wa.Set("oncancel", cancelFn)
	v.presentAnim = wa
	v.cancelAnim = func() {
		a := v.presentAnim
		release()
		if a.Truthy() {
			a.Call("cancel")
		}
	}
}

// animate runs el from the keyframe from to its own style and returns its Animation. The animation leaves nothing behind, so the style items set stays in charge.
func animate(el js.Value, from map[string]any, ms int, easing string) js.Value {
	from["offset"] = 0
	return el.Call("animate", []any{from}, map[string]any{"duration": ms, "easing": easing})
}

func (s *surface) setText(v *view, t *driver.TextContent) {
	if v.kind != driver.KindText {
		return
	}
	l, _ := t.Layout.(*textLayout)
	if v.layout != nil && v.layout != l {
		v.layout.Release()
	}
	v.layout = l
	if l == nil {
		s.dom.flush()
		v.inner.Set("textContent", "")
		s.classes.releaseSpans(&v.spans)
		v.plain, v.filled = true, ""
		return
	}
	if v.lang != l.language {
		// Set apart from the batch, and only as it changes, which is rarely.
		v.lang = l.language
		setAttr(v.inner, "lang", l.language)
	}
	// A text of the style it had sends its content and box alone, queued
	// for the page to apply with the batch's other texts and frames.
	if l.para != v.para || l.para == nil {
		s.dom.flush()
		v.para = l.para
		s.setClass(v.inner, &v.textClass, s.paragraphCSS(l.para, &l.richText))
	}
	c := t.Content
	if s.dom.ok {
		s.dom.frame(opInnerFrame, v.id, c, v.textBox, !v.textBoxOK)
		if !v.textBoxOK || v.oneLine != l.oneLine {
			s.dom.whiteSpace(v.id, l.oneLine)
		}
	} else {
		v.textCSS.set1("left", webstyle.Px(c.Origin.X))
		v.textCSS.set1("top", webstyle.Px(c.Origin.Y))
		v.textCSS.set1("width", webstyle.Px(c.Size.Width))
		v.textCSS.set1("height", webstyle.Px(c.Size.Height))
		v.textCSS.set1("white-space", whiteSpace(l.oneLine))
	}
	v.textBox, v.textBoxOK, v.oneLine = c, true, l.oneLine
	plain := len(l.spans) == 0 && len(l.attachments) == 0
	switch {
	case plain && v.plain && v.filled == l.text:
	case plain && s.dom.ok:
		s.dom.setText(v.id, l.text)
		s.classes.releaseSpans(&v.spans)
	default:
		s.dom.flush()
		l.fill(s, v.inner, true, &v.spans)
	}
	v.plain, v.filled = plain, l.text
}

// Events and accessibility.

var roles = map[driver.Role]string{
	driver.RoleButton:       "button",
	driver.RoleLink:         "link",
	driver.RoleHeader:       "heading",
	driver.RoleImage:        "img",
	driver.RoleCheckbox:     "checkbox",
	driver.RoleSwitch:       "switch",
	driver.RoleRadio:        "radio",
	driver.RoleTab:          "tab",
	driver.RoleRadioGroup:   "radiogroup",
	driver.RoleTabList:      "tablist",
	driver.RoleMenu:         "menu",
	driver.RoleMenuItem:     "menuitem",
	driver.RoleDialog:       "dialog",
	driver.RoleAlertDialog:  "alertdialog",
	driver.RoleAlert:        "alert",
	driver.RoleAdjustable:   "slider",
	driver.RoleSpinButton:   "spinbutton",
	driver.RoleCombobox:     "combobox",
	driver.RoleProgressBar:  "progressbar",
	driver.RoleTable:        "table",
	driver.RoleGrid:         "grid",
	driver.RoleRowGroup:     "rowgroup",
	driver.RoleRow:          "row",
	driver.RoleTreeGrid:     "treegrid",
	driver.RoleColumnHeader: "columnheader",
	driver.RoleRowHeader:    "rowheader",
	driver.RoleCell:         "cell",

	driver.RoleListbox:          "listbox",
	driver.RoleOption:           "option",
	driver.RoleGroup:            "group",
	driver.RoleRegion:           "region",
	driver.RoleNavigation:       "navigation",
	driver.RoleTree:             "tree",
	driver.RoleTreeItem:         "treeitem",
	driver.RoleToolbar:          "toolbar",
	driver.RoleMenuItemCheckbox: "menuitemcheckbox",
	driver.RoleMenuItemRadio:    "menuitemradio",
	driver.RoleStatus:           "status",
	driver.RoleSearchField:      "searchbox",
}

// colorSchemes are CSS's color-scheme of each appearance, inherited for
// the system's.
var colorSchemes = [...]string{driver.AppearanceLight: "light", driver.AppearanceDark: "dark"}

var liveRegions = [...]string{driver.LiveRegionPolite: "polite", driver.LiveRegionAssertive: "assertive"}

// actionKeys are the keys that perform a focused view's standard actions,
// as ARIA's sliders and dialogs take them.
var actionKeys = map[string]string{
	"ArrowUp": driver.ActionIncrement, "ArrowRight": driver.ActionIncrement,
	"ArrowDown": driver.ActionDecrement, "ArrowLeft": driver.ActionDecrement,
	"Escape": driver.ActionEscape, "Enter": driver.ActionActivate, " ": driver.ActionActivate,
}

// setViewProps maps props to ARIA. A text field's go on its <input>,
// whose role is its own.
func setViewProps(v *view, p *driver.ViewProps) {
	el := v.el
	if v.kind == driver.KindInput {
		el = v.inner
	}
	if !el.Call("hasAttribute", "id").Bool() {
		setAttr(el, "id", v.accessPrefix+strconv.FormatUint(uint64(v.id), 10))
	}
	var labelled []string
	if p.LabelledBy != nil {
		for _, id := range *p.LabelledBy {
			labelled = append(labelled, v.accessPrefix+strconv.FormatUint(uint64(id), 10))
		}
	}
	setAttr(el, "aria-labelledby", strings.Join(labelled, " "))
	flag := func(on bool) string {
		if on {
			return "true"
		}
		return ""
	}
	checked := flag(p.Checked)
	switch p.Role {
	case driver.RoleCheckbox, driver.RoleSwitch, driver.RoleRadio:
		checked = strconv.FormatBool(p.Checked)
		if p.Indeterminate {
			checked = "mixed"
		}
	}
	role := roles[p.Role]
	grouped := p.Accessible == driver.AccessibleYes && v.kind != driver.KindText && v.kind != driver.KindInput
	if role == "" && grouped {
		role = "group"
	}
	if p.Accessible == driver.AccessibleNo && p.Role == driver.RoleNone {
		role = "presentation"
	}
	setAttr(el, "role", role)
	setAttr(el, "aria-label", p.Label)
	setAttr(el, "aria-description", p.HelpText())
	setAttr(el, "aria-disabled", flag(p.Disabled))
	// A selected view says so; an item of a selectable collection, a tab or an option also says when it is not.
	selected := flag(p.Selected)
	if p.SelectionItem || p.Role == driver.RoleTab || p.Role == driver.RoleOption {
		selected = strconv.FormatBool(p.Selected)
	}
	setAttr(el, "aria-selected", selected)
	multi := ""
	if p.MultiSelectable {
		multi = "true"
	}
	setAttr(el, "aria-multiselectable", multi)
	setAttr(el, "aria-checked", checked)
	setAttr(el, "aria-pressed", flag(p.Pressed))
	setAttr(el, "aria-busy", flag(p.Busy))
	setAttr(el, "aria-invalid", flag(p.Invalid))
	expanded := ""
	if p.Expandable {
		expanded = strconv.FormatBool(p.Expanded)
	}
	setAttr(el, "aria-expanded", expanded)
	level := ""
	if p.Level > 0 {
		level = strconv.Itoa(p.Level)
	}
	setAttr(el, "aria-level", level)
	count := func(n int) string {
		if n > 0 {
			return strconv.Itoa(n)
		}
		return ""
	}
	setAttr(el, "aria-rowindex", count(p.Position.RowIndex))
	setAttr(el, "aria-rowcount", count(p.Position.RowCount))
	setAttr(el, "aria-posinset", count(p.Position.PosInSet))
	setAttr(el, "aria-setsize", count(p.Position.SetSize))
	var lo, hi, now string
	if val := p.Value; val.IsRange() {
		f := func(x float32) string { return strconv.FormatFloat(float64(x), 'g', -1, 32) }
		lo, hi, now = f(val.Min), f(val.Max), f(val.Now)
		if val.NoNow {
			now = ""
		}
	}
	setAttr(el, "aria-valuemin", lo)
	setAttr(el, "aria-valuemax", hi)
	setAttr(el, "aria-valuenow", now)
	setAttr(el, "aria-valuetext", p.Value.Text)
	setAttr(el, "aria-live", liveRegions[p.LiveRegion])
	atomic := ""
	if p.Role == driver.RoleStatus {
		atomic = "true"
	}
	setAttr(el, "aria-atomic", atomic)
	setAttr(el, "aria-hidden", flag(p.ElementsHidden))
	setAttr(el, "data-testid", p.TestID)
	v.el.Get("style").Set("colorScheme", colorSchemes[p.Appearance])
	if grouped != v.grouped {
		// A group's children are read through its label alone.
		v.grouped = grouped
		for c := v.content.Get("firstElementChild"); c.Truthy(); c = c.Get("nextElementSibling") {
			setAttr(c, "aria-hidden", flag(grouped))
		}
	}
	v.setTabIndex()
}

// pointerCSS gives pointer events and hit slop their CSS: none takes the
// subtree out, box-none the view alone, box-only its children; a slop is
// a pseudo-element around the view, whose events are the view's.
const pointerCSS = `.nsgo-pe-none, .nsgo-pe-none * { pointer-events: none !important; }
.nsgo-pe-box-none { pointer-events: none; }
:where(.nsgo-pe-box-none > *) { pointer-events: auto; }
.nsgo-pe-box-only * { pointer-events: none !important; }
.nsgo-slop::before { content: ""; position: absolute; top: var(--nsgo-slop-top); right: var(--nsgo-slop-right);
  bottom: var(--nsgo-slop-bottom); left: var(--nsgo-slop-left); }`

var pointerClasses = map[driver.PointerEvents]string{
	driver.PointerEventsNone: "nsgo-pe-none", driver.PointerEventsBoxNone: "nsgo-pe-box-none",
	driver.PointerEventsBoxOnly: "nsgo-pe-box-only",
}

// setPointer applies v's pointer events and hit slop. The browser finds
// children outside their parent itself, so no area is needed.
func (s *surface) setPointer(v *view, p *driver.ViewProps) {
	slop := p.HitSlop != (driver.Edges{})
	if !s.pointerCSS {
		if p.PointerEvents == driver.PointerEventsAuto && !slop {
			return
		}
		s.pointerCSS = true
		pageStyle(s.doc, "nsgo-pointer", pointerCSS)
	}
	classes := v.el.Get("classList")
	for pe, name := range pointerClasses {
		classes.Call("toggle", name, pe == p.PointerEvents)
	}
	classes.Call("toggle", "nsgo-slop", slop)
	if slop {
		px := func(p driver.Points) string { return strconv.FormatFloat(float64(-p), 'f', -1, 32) + "px" }
		v.css().set(map[string]string{"--nsgo-slop-top": px(p.HitSlop.Top), "--nsgo-slop-right": px(p.HitSlop.Right),
			"--nsgo-slop-bottom": px(p.HitSlop.Bottom), "--nsgo-slop-left": px(p.HitSlop.Left)})
	}
}

// setTabIndex makes pressable views and views with keyboard actions
// Tab stops, and a view the screen reader was moved to focusable.
func (v *view) setTabIndex() {
	if v.kind == driver.KindInput {
		return
	}
	tabIndex := ""
	switch {
	case v.viewProps().ElementsHidden || v.viewProps().Disabled:
	case (v.pressable() || v.viewProps().Focusable) && !v.viewProps().NoFocus || v.events.Has(driver.EventAccessibilityAction) && v.hasKeyAction():
		tabIndex = "0"
	case v.a11yFocus:
		tabIndex = "-1"
	}
	setAttr(v.el, "tabindex", tabIndex)
	// A focused view that stops being a stop lets the focus go.
	if tabIndex == "" && v.el.Equal(v.el.Get("ownerDocument").Get("activeElement")) {
		v.el.Call("blur")
	}
}

func (v *view) hasKeyAction() bool {
	for _, a := range v.viewProps().ActionList() {
		for _, name := range actionKeys {
			if a.Name == name {
				return true
			}
		}
	}
	return false
}

// focusAccessibility moves the focus, which screen readers follow, to v.
func (v *view) focusAccessibility() {
	el := v.el
	if v.kind == driver.KindInput {
		el = v.inner
	} else if !el.Call("hasAttribute", "tabindex").Bool() {
		v.a11yFocus = true
		v.setTabIndex()
	}
	el.Call("focus")
}

// focusAccessibilityNode moves focus to the named CanvasNode, or to v when
// nodeID is empty.
func (v *view) focusAccessibilityNode(nodeID string) {
	if nodeID == "" {
		v.focusAccessibility()
		return
	}
	for _, el := range v.canvasNodeEls {
		if el.Call("getAttribute", "data-canvas-node-id").String() == nodeID {
			if !el.Call("hasAttribute", "tabindex").Bool() {
				setAttr(el, "tabindex", "-1")
			}
			el.Call("focus")
			return
		}
	}
}

// pressable reports whether v captures presses on its descendants.
func (v *view) pressable() bool {
	m := v.events
	return m.Has(driver.EventPress) || m.Has(driver.EventLongPress) ||
		m.Has(driver.EventPressDown) || m.Has(driver.EventPressUp)
}

func (s *surface) setEvents(v *view, m driver.EventMask) {
	v.events = m
	if v.input != nil {
		v.input.fs.Events = m
	}
	s.setOutside(v, m.Has(driver.EventPressOutside))
	s.setFeel(v)
	if v.kind == driver.KindInput {
		return
	}
	// Pressable views take keyboard focus.
	v.setTabIndex()
	if !v.hover && (m.Has(driver.EventMouseEnter) || m.Has(driver.EventMouseLeave)) {
		v.hover = true
		v.listeners.on(v.el, "pointerenter", func(e js.Value) { s.send(v, s.mouseEvent(v, driver.EventMouseEnter, e)) })
		v.listeners.on(v.el, "pointerleave", func(e js.Value) { s.send(v, s.mouseEvent(v, driver.EventMouseLeave, e)) })
	}
	// Moves bubble, so each view under the pointer hears them, innermost
	// first. Touches and pens never hover.
	if !v.moves && m.Has(driver.EventMouseMove) {
		v.moves = true
		v.listeners.on(v.el, "pointermove", func(e js.Value) {
			if e.Get("pointerType").String() == "mouse" && v.events.Has(driver.EventMouseMove) {
				s.send(v, s.mouseEvent(v, driver.EventMouseMove, e))
			}
		})
	}
}

// listenModifiers follows the mouse over the host and reports a modifier
// key pressed or released while it rests as a mouse move to where it is
// with the new modifiers, so a view hears Control come and go under a
// still mouse.
func (s *surface) listenModifiers(ls *listeners) {
	ls.on(s.host, "pointermove", func(e js.Value) {
		if e.Get("pointerType").String() == "mouse" {
			s.mouse = driver.Point{X: driver.Points(e.Get("clientX").Float()), Y: driver.Points(e.Get("clientY").Float())}
			s.mouseIn = true
		}
	})
	ls.on(s.host, "pointerleave", func(e js.Value) {
		if e.Get("pointerType").String() == "mouse" {
			s.mouseIn = false
		}
	})
	changed := func(e js.Value) {
		switch e.Get("key").String() {
		case "Control", "Alt", "Shift", "Meta":
		default:
			return
		}
		if !s.mouseIn || e.Get("repeat").Bool() {
			return
		}
		el := s.doc.Call("elementFromPoint", float64(s.mouse.X), float64(s.mouse.Y))
		for ; el.Truthy() && !el.Equal(s.host); el = el.Get("parentElement") {
			if v := s.viewOf(el); v != nil && v.el.Equal(el) && v.events.Has(driver.EventMouseMove) {
				s.send(v, s.pointerAt(v, driver.EventMouseMove, float64(s.mouse.X), float64(s.mouse.Y), e))
			}
		}
	}
	ls.on(s.doc, "keydown", changed)
	ls.on(s.doc, "keyup", changed)
	ls.on(s.doc, "selectionchange", func(js.Value) { s.selectionChanged() })
	ls.on(s.host, "mousedown", func(e js.Value) { s.mouseButtonDown(e) })
	ls.on(js.Global(), "mouseup", func(e js.Value) { s.mouseButtonUp(e) })
}

// heldMouseBtn is a mouse button whose down was reported: the view it went to (nil/0 for none).
type heldMouseBtn struct {
	id driver.NodeID
	v  *view
}

// domMouseButton maps a DOM MouseEvent.button value (0=Left, 1=Middle, 2=Right, 3=Back, 4=Forward) to a MouseButton.
func domMouseButton(b int) driver.MouseButton {
	switch b {
	case 0:
		return driver.MouseButtonLeft
	case 1:
		return driver.MouseButtonMiddle
	case 2:
		return driver.MouseButtonRight
	case 3:
		return driver.MouseButtonBack
	case 4:
		return driver.MouseButtonForward
	default:
		return driver.MouseButtonNone
	}
}

// mouseViewFor finds the innermost view from target up to s.host that listens for mouse button events.
func (s *surface) mouseViewFor(target js.Value) *view {
	for el := target; el.Truthy() && !el.Equal(s.host); el = el.Get("parentElement") {
		if v := s.viewOf(el); v != nil && v.el.Equal(el) && v.events.Has(driver.EventMouseDown) {
			return v
		}
	}
	return nil
}

// hostPagePoint converts client coordinates (x, y) into s.host's points.
func (s *surface) hostPagePoint(x, y float64) driver.Point {
	r := s.host.Call("getBoundingClientRect")
	return driver.Point{X: driver.Points(x - r.Get("left").Float()), Y: driver.Points(y - r.Get("top").Float())}
}

func (s *surface) mouseButtonDown(e js.Value) {
	defer s.perfWork(false)()
	s.keyMatcher.Reset()
	btn := domMouseButton(e.Get("button").Int())
	if btn == driver.MouseButtonNone || s.engine == nil {
		return
	}
	s.engine.InputModality(driver.ModalityPointer)
	v := s.mouseViewFor(e.Get("target"))
	if v == nil && !s.heldMouse {
		return
	}
	mods := driver.Modifiers{
		Control:  e.Get("ctrlKey").Bool(),
		Alt:      e.Get("altKey").Bool(),
		Shift:    e.Get("shiftKey").Bool(),
		Platform: e.Get("metaKey").Bool(),
	}
	clicks := uint32(max(e.Get("detail").Int(), 1))
	x, y := e.Get("clientX").Float(), e.Get("clientY").Float()
	if prev, ok := s.mouseHeld[btn]; ok {
		delete(s.mouseHeld, btn)
		s.engine.Dispatch(driver.Event{Kind: driver.EventMouseUp, ID: prev.id, Modifiers: mods, Button: btn})
	}
	if s.mouseHeld == nil {
		s.mouseHeld = map[driver.MouseButton]heldMouseBtn{}
	}
	if v != nil {
		if btn == driver.MouseButtonBack || btn == driver.MouseButtonForward {
			e.Call("preventDefault")
		}
		s.mouseHeld[btn] = heldMouseBtn{id: v.id, v: v}
		ev := s.pointerAt(v, driver.EventMouseDown, x, y, e)
		ev.Button, ev.Count = btn, clicks
		s.send(v, ev)
		return
	}
	s.mouseHeld[btn] = heldMouseBtn{}
	s.engine.Dispatch(driver.Event{
		Kind:      driver.EventMouseDown,
		Page:      s.hostPagePoint(x, y),
		Modifiers: mods,
		Button:    btn,
		Count:     clicks,
	})
}

func (s *surface) mouseButtonUp(e js.Value) {
	defer s.perfWork(false)()
	btn := domMouseButton(e.Get("button").Int())
	if btn == driver.MouseButtonNone || s.engine == nil {
		return
	}
	mods := driver.Modifiers{
		Control:  e.Get("ctrlKey").Bool(),
		Alt:      e.Get("altKey").Bool(),
		Shift:    e.Get("shiftKey").Bool(),
		Platform: e.Get("metaKey").Bool(),
	}
	clicks := uint32(max(e.Get("detail").Int(), 1))
	x, y := e.Get("clientX").Float(), e.Get("clientY").Float()
	if h, ok := s.mouseHeld[btn]; ok {
		delete(s.mouseHeld, btn)
		if h.v != nil && s.views[h.id] == h.v {
			ev := s.pointerAt(h.v, driver.EventMouseUp, x, y, e)
			ev.Button, ev.Count = btn, clicks
			s.send(h.v, ev)
			return
		}
		s.engine.Dispatch(driver.Event{
			Kind:      driver.EventMouseUp,
			ID:        h.id,
			Page:      s.hostPagePoint(x, y),
			Modifiers: mods,
			Button:    btn,
			Count:     clicks,
		})
		return
	}
	if v := s.mouseViewFor(e.Get("target")); v != nil {
		ev := s.pointerAt(v, driver.EventMouseUp, x, y, e)
		ev.Button, ev.Count = btn, clicks
		s.send(v, ev)
	}
}

// releaseMouseButtons reports every held mouse button coming up with zero modifiers and clicks when the page loses focus or hides.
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

// pointer returns where e's pointer is in v and in v's root view, the
// modal around it or the surface, and the modifier keys held.
func (s *surface) pointer(v *view, kind driver.EventKind, e js.Value) driver.Event {
	return s.pointerAt(v, kind, e.Get("clientX").Float(), e.Get("clientY").Float(), e)
}

// mouseEvent is pointer with the button a pointer event's buttons hold
// down: the first, each a bit in the order of the DOM's.
func (s *surface) mouseEvent(v *view, kind driver.EventKind, e js.Value) driver.Event {
	ev := s.pointer(v, kind, e)
	buttons := e.Get("buttons").Int()
	for i, b := range []driver.MouseButton{driver.MouseButtonLeft, driver.MouseButtonRight, driver.MouseButtonMiddle,
		driver.MouseButtonBack, driver.MouseButtonForward} {
		if buttons&(1<<i) != 0 {
			ev.Button = b
			break
		}
	}
	return ev
}

// pointerAt is pointer for the client point (x, y), with the modifier keys
// e holds.
func (s *surface) pointerAt(v *view, kind driver.EventKind, x, y float64, e js.Value) driver.Event {
	lx, ly := v.localPoint(x, y)
	return driver.Event{Kind: kind,
		Point: driver.Point{X: driver.Points(lx), Y: driver.Points(ly)},
		Page:  s.pagePoint(v, x, y),
		Modifiers: driver.Modifiers{Control: e.Get("ctrlKey").Bool(), Alt: e.Get("altKey").Bool(),
			Shift: e.Get("shiftKey").Bool(), Platform: e.Get("metaKey").Bool()},
	}
}

// pagePoint is the client point (x, y) in v's page: the modal v is in, else the surface.
func (s *surface) pagePoint(v *view, x, y float64) driver.Point {
	root := s.host
	for el := v.el; el.Truthy() && !el.Equal(s.host); el = el.Get("parentElement") {
		if m := s.viewOf(el); m != nil && m.kind == driver.KindModal {
			root = el
			break
		}
	}
	px, py := clientPoint(root, x, y)
	return driver.Point{X: driver.Points(px - root.Get("clientLeft").Float()), Y: driver.Points(py - root.Get("clientTop").Float())}
}

// pressed sends kind about the press in progress, with where it began.
func (s *surface) pressed(v *view, kind driver.EventKind) {
	ev := s.press.at
	ev.Kind = kind
	s.send(v, ev)
}

// windowCommand carries out what a page can of a window's commands: full
// screen and closing a window the page opened.
func (s *surface) windowCommand(c *driver.WindowCommand) {
	switch c.Action {
	case driver.WindowToggleFullScreen:
		s.toggleBrowserFullscreen()
	case driver.WindowSetFullScreen:
		s.setBrowserFullscreen(c.On)
	case driver.WindowClose:
		js.Global().Call("close")
	case driver.WindowDestroy:
		s.close()
	}
}

// close releases all surface resources, closes IndexedDB if open, releases host
// callbacks and unblocks Run. It is safe to call from the engine goroutine
// (driver.WindowDestroy) and idempotent across repeated calls.
func (s *surface) close() {
	s.closeResources()
	s.closeStorage()
	s.finishClose()
}

// unmount tears down the surface when triggered from the page (pagehide without
// bfcache or the loader's player.unmount). It detaches DOM listeners, observers,
// timers and views immediately, stops the engine so OnQuit handlers can finish,
// closes IndexedDB, and unblocks Run.
func (s *surface) unmount() {
	if s.unmounting {
		return
	}
	s.unmounting = true
	if !s.closed {
		s.releaseKeys(driver.Modifiers{}, true)
		s.releaseMouseButtons()
		s.stopHapticPattern()
	}
	s.closeResources()
	finish := func() {
		if s.engine != nil {
			s.engine.Close()
		}
		s.closeStorage()
		s.finishClose()
	}
	if s.engine != nil {
		s.quit(finish)
	} else {
		finish()
	}
}

func (s *surface) closeResources() {
	if s.closed {
		return
	}
	s.closed = true
	if live == s {
		live = nil
	}
	s.stopPerf()
	s.stopTicking()
	if s.presentScheduled && s.presentRAFID.Truthy() && js.Global().Get("cancelAnimationFrame").Type() == js.TypeFunction {
		js.Global().Call("cancelAnimationFrame", s.presentRAFID)
	}
	s.presentScheduled = false
	s.presentRAFID = js.Undefined()
	if !s.presentRAFFn.IsUndefined() {
		s.presentRAFFn.Release()
		s.presentRAFFn = js.Func{}
	}
	if !s.frame.IsUndefined() {
		s.frame.Release()
		s.frame = js.Func{}
	}
	s.stopLongPress()
	if !s.longPress.IsUndefined() {
		s.longPress.Release()
		s.longPress = js.Func{}
	}
	if s.scrollTimer.Truthy() && js.Global().Get("clearTimeout").Type() == js.TypeFunction {
		js.Global().Call("clearTimeout", s.scrollTimer)
		s.scrollTimer = js.Undefined()
	}
	s.scrollsDue = nil
	if !s.reportScrolls.IsUndefined() {
		s.reportScrolls.Release()
		s.reportScrolls = js.Func{}
	}
	s.stopHapticPattern()
	s.closeGestures()
	if s.hostObserver.Truthy() {
		s.hostObserver.Call("disconnect")
		s.hostObserver = js.Undefined()
	}
	if !s.hostObserverFn.IsUndefined() {
		s.hostObserverFn.Release()
		s.hostObserverFn = js.Func{}
	}
	s.watchClose()
	s.listeners.release()
	s.closeUpdates()
	if fn, ok := webAudioClose.Get(); ok {
		fn(s)
	}
	if fn, ok := webNotificationsClose.Get(); ok {
		fn(s)
	}
	if fn, ok := webAwakeClear.Get(); ok {
		fn(s)
	}
	if fn, ok := webPointerLockClose.Get(); ok {
		fn(s)
	}
	if fn, ok := webSensorsClose.Get(); ok {
		fn(s)
	}
	if fn, ok := webCameraClose.Get(); ok {
		fn(s)
	}
	if fn, ok := webAlertsClose.Get(); ok {
		fn(s)
	}
	s.teardownGlass()
	for i, v := range s.views {
		if v == nil {
			continue
		}
		s.views[i] = nil
		s.releaseView(v)
	}
	s.views = nil
	s.root = nil
	s.outside = nil
	s.drag = nil
	s.shading = nil
	s.gpuInitDue = nil
	s.selectedArea = nil
	s.transitions = nil
	s.layoutMotions = nil
	s.slicedCanvases = nil
	s.stickyBound = nil
	for _, group := range s.ghosts {
		for _, v := range group {
			if v == nil {
				continue
			}
			if v.el.Truthy() && v.el.Get("remove").Type() == js.TypeFunction {
				v.el.Call("remove")
			}
			s.freeClasses(v)
		}
	}
	s.ghosts = nil
	for _, c := range s.covers {
		for _, el := range c.inert {
			if el.Truthy() {
				el.Set("inert", false)
			}
		}
	}
	s.covers = nil
	if s.canvasGL != nil {
		s.canvasGL.release()
		s.canvasGL = nil
	}
	s.canvasImages.clear()
	s.svgImages.clear()
	s.offscreen = nil
	s.offscreenRendering = nil
	s.canvasFrames = nil
	s.canvasFramePixels = 0
	if s.measure.Truthy() && s.measure.Get("remove").Type() == js.TypeFunction {
		s.measure.Call("remove")
	}
	s.measure = js.Undefined()
	if s.parked.Truthy() && s.parked.Get("remove").Type() == js.TypeFunction {
		s.parked.Call("remove")
	}
	s.parked = js.Undefined()
	if s.live.Truthy() && s.live.Get("remove").Type() == js.TypeFunction {
		s.live.Call("remove")
	}
	s.live = js.Undefined()
	s.classes.close(s.doc)
}

func (s *surface) releaseView(v *view) {
	s.removeGlassView(v)
	if v.sc != nil {
		v.sc.stopRaster()
		v.sc.stopZoom()
		s.dropGlide(v)
	}
	if v.bar != nil {
		v.bar.stop()
		v.bar = nil
	}
	v.stopTransformRaster()
	delete(s.slicedCanvases, v)
	delete(s.stickyBound, v)
	s.dom.forget(v.id)
	if v.cancelAnim != nil {
		v.cancelAnim()
		v.cancelAnim = nil
	}
	if v.track.Truthy() && v.track.Get("remove").Type() == js.TypeFunction {
		v.track.Call("remove")
		v.track = js.Undefined()
	}
	if v.el.Truthy() && v.el.Get("remove").Type() == js.TypeFunction {
		v.el.Call("remove")
	}
	if s.animator != nil {
		s.animator.Forget(v.id)
	}
	delete(s.transitions, v)
	s.endEffect(v)
	s.freeClasses(v)
	if v.component != nil {
		v.component.Close()
		v.component = nil
	}
	if v.layout != nil {
		v.layout.Release()
		v.layout = nil
	}
	if v.image != nil {
		v.image.release()
		v.image = nil
	}
	if v.gl != nil {
		v.gl.release()
		v.gl = nil
	}
	if v.gpu != nil {
		if g := gpus.Load(); g != nil {
			g.release(v.gpu)
		}
		v.gpu = nil
	}
	if v.web != nil {
		v.web.close()
		v.web = nil
	}
	if v.video != nil {
		v.video.release()
		v.video = nil
	}
	if v.layoutMotion != nil {
		delete(s.layoutMotions, v)
		v.layoutMotion = nil
	}
	v.listeners.release()
	v.stopKeyframes()
	if v.input != nil {
		v.input.listeners.release()
	}
}

func (s *surface) closeStorage() {
	if s.indexedStorage != nil {
		s.indexedStorage.close()
	}
}

func (s *surface) finishClose() {
	s.closeOnce.Do(func() {
		if s.closeHost != nil {
			s.closeHost()
			s.closeHost = nil
		}
		if s.wasmObj.Truthy() && !s.unmountFn.IsUndefined() && s.wasmObj.Get("unmount").Equal(s.unmountFn.Value) {
			s.wasmObj.Set("unmount", js.Null())
		}
		s.wasmObj = js.Undefined()
		if !s.unmountFn.IsUndefined() {
			s.unmountFn.Release()
			s.unmountFn = js.Func{}
		}
		if s.done != nil {
			close(s.done)
		}
	})
}

// canMove reports whether the browser moves an element in one step
// (Element.moveBefore).
var (
	canMoveOnce sync.Once
	canMoveVal  bool
)

func canMove() bool {
	canMoveOnce.Do(func() {
		canMoveVal = func() bool {
			return js.Global().Get("Element").Get("prototype").Get("moveBefore").Type() == js.TypeFunction
		}()
	})
	return canMoveVal
}

// ignore is a promise rejection handler doing nothing.
var ignore = js.FuncOf(func(js.Value, []js.Value) any { return nil })

func (s *surface) handleAudioGesture(event js.Value) {
	if !event.Get("isTrusted").Bool() {
		return
	}
	if activation := js.Global().Get("navigator").Get("userActivation"); activation.Truthy() && !activation.Get("isActive").Bool() {
		return
	}
	s.audioGesture = true
	if fn, ok := webAudioActivate.Get(); ok {
		fn(s, event)
	}
}

// listen follows presses on the whole page: the nearest pressable view
// takes a press, unless a text field holds it first. The document's
// listeners see presses outside views and Escape anywhere.
func (s *surface) listen() {
	ls := &s.listeners
	s.listenCanvasRecovery(ls)
	for _, name := range []string{"pointerup", "touchend", "click"} {
		ls.on(s.host, name, func(e js.Value) {
			s.handleAudioGesture(e)
		})
	}
	ls.on(s.host, "pointerdown", s.pointerDown)
	ls.on(s.host, "pointerup", s.pointerUp)
	ls.on(s.host, "pointercancel", s.pointerUp)
	ls.on(s.doc, "pointermove", s.pointerMove)
	ls.on(s.host, "click", s.click)
	ls.on(s.host, "keydown", s.keyDown)
	ls.on(s.host, "contextmenu", s.contextMenu)
	ls.on(s.doc, "copy", s.copySelection)
	ls.on(s.doc, "keydown", s.escape)
	ls.on(s.doc, "fullscreenchange", s.screenChanged)
	ls.on(s.doc, "webkitfullscreenchange", s.screenChanged)
	ls.on(s.doc, "webkitfullscreenerror", s.screenFailed)
	s.listenModifiers(ls)
	s.listenGestures(ls)
	s.listenTouches(ls)
	s.listenFocus(ls)
	s.listenFiles(ls)
	// Captured, so shortcuts come before what has focus.
	ls.add(s.doc, "keydown", true, func(e js.Value) {
		if !s.watch.hardwareKeyboard && isHardwareKeyDown(e.Get("key").String(), e.Get("code").String(), e.Get("isComposing").Bool(), s.env.KeyboardHeight) {
			s.watch.hardwareKeyboard = true
			s.updateEnv()
		}
		if e.Get("key").String() == "Escape" {
			if lose, ok := webPointerLockLose.Get(); ok && lose(s) {
				e.Call("preventDefault")
				e.Call("stopPropagation")
				return
			}
		}
		if s.owns() {
			s.handleAudioGesture(e)
			if !modifierKey(e.Get("key").String()) {
				s.engine.InputModality(driver.ModalityKeyboard)
			}
			if s.focusKeyDown(e) {
				s.keyMatcher.Reset()
			} else {
				s.shortcut(e)
			}
		}
	})
	// Captured too, and heard wherever the focus has gone since a key went down, which owns may no longer see: only the keys this surface recorded going down report.
	ls.add(s.doc, "keyup", true, func(e js.Value) {
		s.focusKeyUp(e)
	})
	// Captured, so it sees presses that views stop from bubbling.
	ls.add(s.doc, "pointerdown", true, func(e js.Value) {
		s.pressedIn = s.host.Call("contains", e.Get("target")).Bool()
		if s.pressedIn {
			s.handleAudioGesture(e)
			s.engine.InputModality(driver.ModalityPointer)
		}
		s.pressOutside(e)
	})
	s.longPress = js.FuncOf(func(js.Value, []js.Value) any {
		s.timer = js.Undefined()
		if p := &s.press; p.view != nil && !p.done {
			p.cancel = true
			s.pressed(p.view, driver.EventLongPress)
		}
		return nil
	})
}

// target returns the view that takes a press on el: the nearest text
// field or pressable view holding it.
func (s *surface) target(el js.Value) *view {
	for ; el.Truthy() && !el.Equal(s.host); el = el.Get("parentElement") {
		if v := s.viewOf(el); v != nil && (v.kind == driver.KindInput || v.pressable()) {
			return v
		}
	}
	return nil
}

// viewOf returns the view whose element el is, if any.
func (s *surface) viewOf(el js.Value) *view {
	id := el.Get("nsgoID")
	if id.IsUndefined() {
		return nil
	}
	if v := s.view(driver.NodeID(id.Int())); v != nil && v.el.Equal(el) {
		return v
	}
	return nil
}

// textIndex returns the byte offset of the character of text view v at
// e's pointer, or -1 when e is not on a span.
func (s *surface) textIndex(v *view, e js.Value) int {
	sp := e.Get("target").Call("closest", "[data-start]")
	if v.kind != driver.KindText || !sp.Truthy() || !v.inner.Call("contains", sp).Bool() {
		return -1
	}
	start, _ := strconv.Atoi(sp.Call("getAttribute", "data-start").String())
	node := sp.Get("firstChild")
	text := sp.Get("textContent").String()
	x, y := e.Get("clientX").Float(), e.Get("clientY").Float()
	// The caret nearest the pointer is before or after the character.
	var off js.Value
	switch {
	case s.doc.Get("caretPositionFromPoint").Truthy():
		if p := s.doc.Call("caretPositionFromPoint", x, y); p.Truthy() && p.Get("offsetNode").Equal(node) {
			off = p.Get("offset")
		}
	case s.doc.Get("caretRangeFromPoint").Truthy():
		if r := s.doc.Call("caretRangeFromPoint", x, y); r.Truthy() && r.Get("startContainer").Equal(node) {
			off = r.Get("startOffset")
		}
	}
	if off.Type() != js.TypeNumber {
		return start
	}
	// Browsers count UTF-16 units.
	i, n := off.Int(), len(utf16.Encode([]rune(text)))
	if i >= n {
		i = n - 1
	} else if i > 0 {
		r := s.doc.Call("createRange")
		r.Call("setStart", node, i-1)
		r.Call("setEnd", node, i)
		if b := r.Call("getBoundingClientRect"); x >= b.Get("left").Float() && x <= b.Get("right").Float() {
			i--
		}
	}
	units := 0
	for b, r := range text {
		if units >= i {
			return start + b
		}
		units += utf16.RuneLen(r)
	}
	return start
}

func (s *surface) stopLongPress() {
	if s.timer.Truthy() {
		js.Global().Call("clearTimeout", s.timer)
		s.timer = js.Undefined()
	}
}

func (s *surface) pointerDown(e js.Value) {
	defer s.perfWork(false)()
	s.stopLongPress()
	if s.documentLink(e.Get("target")) != nil && browserLinkClick(e) {
		s.press = press{}
		return
	}
	if e.Get("button").Int() != 0 {
		s.press = press{}
		return
	}
	s.press = press{active: true, pointer: e.Get("pointerId").Int()}
	el := e.Get("target")
	v := s.target(el)
	if v == nil {
		return
	}
	if v.kind == driver.KindInput {
		// The field's padding focuses it, as an input's own would.
		if !el.Equal(v.inner) {
			e.Call("preventDefault")
			v.inner.Call("focus")
		}
		return
	}
	s.press.view = v
	s.press.at = s.pointer(v, driver.EventPressDown, e)
	s.press.at.Count = uint32(s.clicks.down(s.press.at.Page, v))
	// A long press on a text's span is the span's.
	s.press.at.Index = s.textIndex(v, e)
	s.pressed(v, driver.EventPressDown)
	if v.events.Has(driver.EventLongPress) {
		delay := longPressDelay
		if d := v.viewProps().DelayLongPress; d > 0 {
			delay = int(d.Milliseconds())
		}
		s.timer = js.Global().Call("setTimeout", s.longPress, delay)
	}
}

func (s *surface) pointerUp(e js.Value) {
	defer s.perfWork(false)()
	p := &s.press
	if p.view == nil || p.done || e.Get("pointerId").Int() != p.pointer {
		return
	}
	s.stopLongPress()
	p.done = true
	if e.Get("type").String() == "pointercancel" {
		p.cancel = true
	}
	s.pressed(p.view, driver.EventPressUp)
}

// pointerMove cancels a press, and its pending long press, once the pointer has moved beyond the same eight-point slop the headless and native gesture models use. Listening on the document keeps a drag that leaves the original element from pressing it when it comes back for pointerup/click.
func (s *surface) pointerMove(e js.Value) {
	defer s.perfWork(false)()
	if s.pointerLock.active != nil {
		return
	}
	p := &s.press
	if !p.active || p.done || p.cancel || p.view == nil || e.Get("pointerId").Int() != p.pointer {
		return
	}
	at := s.pointer(p.view, driver.EventPressDown, e).Page
	dx, dy := float64(at.X-p.at.Page.X), float64(at.Y-p.at.Page.Y)
	if math.Hypot(dx, dy) <= 8 {
		return
	}
	s.stopLongPress()
	p.cancel = true
	s.pressed(p.view, driver.EventPressUp)
	p.done = true
}

// click completes a press. Clicks also come from assistive technology,
// without a pointer.
func (s *surface) click(e js.Value) {
	defer s.perfWork(false)()
	p := s.press
	s.press = press{}
	if link := s.documentLink(e.Get("target")); link != nil {
		if link.disabled {
			e.Call("preventDefault")
			return
		}
		if browserLinkClick(e) {
			return
		}
		e.Call("preventDefault")
	}
	if s.canvasNodePress(e.Get("target")) {
		return
	}
	v := s.target(e.Get("target"))
	if v == nil || v.kind == driver.KindInput {
		return
	}
	// A pointer's click counts only on the view it went down in.
	if p.active && (p.view != v || p.cancel) {
		return
	}
	ev := driver.Event{Kind: driver.EventPress}
	if p.active {
		ev = p.at
		ev.Kind = driver.EventPress
	}
	ev.Index = s.textIndex(v, e)
	s.send(v, ev)
}

// setOutside adds v to the views that report presses outside them, or
// takes it out.
func (s *surface) setOutside(v *view, on bool) {
	i := slices.Index(s.outside, v)
	switch {
	case on && i < 0:
		s.outside = append(s.outside, v)
	case !on && i >= 0:
		s.outside = slices.Delete(s.outside, i, i+1)
	}
}

// pressOutside reports a press in the root view to each view it lands
// outside of, before anything handles the press.
func (s *surface) pressOutside(e js.Value) {
	target := e.Get("target")
	if len(s.outside) == 0 || s.root == nil || !s.root.el.Call("contains", target).Bool() {
		return
	}
	r := s.host.Call("getBoundingClientRect")
	at := driver.Point{
		X: driver.Points(e.Get("clientX").Float() - r.Get("left").Float() - s.host.Get("clientLeft").Float()),
		Y: driver.Points(e.Get("clientY").Float() - r.Get("top").Float() - s.host.Get("clientTop").Float()),
	}
	// The engine handles the events after this returns, so the views
	// reporting cannot change meanwhile.
	for _, v := range s.outside {
		if v.el.Get("isConnected").Bool() && !v.el.Call("contains", target).Bool() {
			s.send(v, driver.Event{Kind: driver.EventPressOutside, Point: at})
		}
	}
}

// escape cancels the topmost alert, or clears a text selection, or reports back unless an element that edits, other than an input's field, takes Escape: Escape goes back from a field, as on the other platforms. It also gives Select All to text selections.
func (s *surface) escape(e js.Value) {
	if !s.owns() {
		return
	}
	if len(s.alerts) == 0 && s.selectKey(e) {
		return
	}
	if e.Get("key").String() != "Escape" || e.Get("isComposing").Bool() || e.Get("defaultPrevented").Bool() {
		return
	}
	if s.scanner != nil {
		e.Call("preventDefault")
		s.closeScanner(s.scanner, nil, "")
		return
	}
	// A browser that delivers Escape to the page leaves full screen before
	// the app treats the key as a back action.
	if s.browserFullscreen() {
		e.Call("preventDefault")
		s.setBrowserFullscreen(false)
		return
	}
	if n := len(s.alerts); n > 0 {
		e.Call("preventDefault")
		if a := s.alerts[n-1]; a.cancel >= 0 || a.cancelable {
			s.answer(a, a.cancel)
		}
		return
	}
	if el := s.doc.Get("activeElement"); !editing(el) || s.fieldOf(el) != nil {
		s.engine.Dispatch(driver.Event{Kind: driver.EventBack})
	}
}

// modifierKey reports whether key, a KeyboardEvent's, is a modifier alone.
func modifierKey(key string) bool {
	switch key {
	case "Shift", "Control", "Alt", "Meta", "AltGraph", "CapsLock", "Fn", "OS":
		return true
	}
	return false
}

// owns reports whether the page's keys are the app's: it fills the page,
// or the last press or the focus is in its element.
func (s *surface) owns() bool {
	return s.whole || s.pressedIn || s.host.Call("contains", s.doc.Get("activeElement")).Bool()
}

// editing reports whether el takes typed text.
func editing(el js.Value) bool {
	if !el.Truthy() {
		return false
	}
	switch el.Get("tagName").String() {
	case "INPUT", "TEXTAREA", "SELECT":
		return true
	}
	return el.Get("isContentEditable").Bool()
}

// contextMenu reports a secondary click to the nearest view asking for
// it, instead of the browser's menu; a text field keeps its own.
func (s *surface) contextMenu(e js.Value) {
	for el := e.Get("target"); el.Truthy() && !el.Equal(s.host); el = el.Get("parentElement") {
		v := s.viewOf(el)
		switch {
		case v == nil:
			continue
		case v.kind == driver.KindInput:
			return
		case v.events.Has(driver.EventContextMenu):
			e.Call("preventDefault")
			s.send(v, s.pointer(v, driver.EventContextMenu, e))
			return
		}
	}
}

// keyDown presses a focused pressable view with Enter or Space.
func (s *surface) keyDown(e js.Value) {
	defer s.perfWork(false)()
	k := e.Get("key").String()
	el := e.Get("target")
	if s.canvasNodeKeyDown(e, el) {
		return
	}
	v := s.target(el)
	if v == nil || v.kind == driver.KindInput {
		return
	}
	if name := actionKeys[k]; name != "" && v.el.Equal(el) && v.viewProps().HasAction(name) &&
		v.events.Has(driver.EventAccessibilityAction) && !e.Get("isComposing").Bool() {
		e.Call("preventDefault")
		e.Call("stopPropagation")
		s.send(v, driver.Event{Kind: driver.EventAccessibilityAction, Text: name})
		return
	}
	if k != "Enter" && k != " " {
		return
	}
	index := -1
	switch {
	case el.Get("tagName").String() == "SPAN" && el.Call("hasAttribute", "data-start").Bool():
		// A focused link of a text.
		index, _ = strconv.Atoi(el.Call("getAttribute", "data-start").String())
	case !v.el.Equal(el):
		return
	}
	e.Call("preventDefault")
	if e.Get("repeat").Bool() {
		return // a held key presses once
	}
	mods := driver.Modifiers{Control: e.Get("ctrlKey").Bool(), Alt: e.Get("altKey").Bool(),
		Shift: e.Get("shiftKey").Bool(), Platform: e.Get("metaKey").Bool()}
	s.send(v, driver.Event{Kind: driver.EventPressDown, Modifiers: mods})
	s.send(v, driver.Event{Kind: driver.EventPressUp, Modifiers: mods})
	s.send(v, driver.Event{Kind: driver.EventPress, Index: index, Modifiers: mods})
}
