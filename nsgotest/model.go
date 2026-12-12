package nsgotest

import (
	"cmp"
	"errors"
	"fmt"
	"image"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

// View is the model of one native view, as the last batch left it.
type View struct {
	ID       driver.NodeID
	Kind     ViewKind
	Parent   *View
	Children []*View
	Frame    driver.Bounds
	// ShownFrame is the frame the view shows now: mid layout transition or layout animation, or Frame when none is running.
	ShownFrame driver.Bounds
	Style      ViewStyle
	Props      ViewProps
	Events     driver.EventMask
	Text       string // a text view's text or a field's value
	// TextStyle and Spans are a text view's resolved style and its
	// spans', which SpanStyle reads.
	TextStyle driver.TextStyle
	Spans     []driver.TextSpan
	// TextShadow is drawn behind a text's glyphs; MaxLines and Ellipsize
	// cut its lines.
	TextShadow driver.TextShadow
	MaxLines   int
	Ellipsize  driver.EllipsizeMode
	// Hovered says the mouse is over the view, as Hover left it.
	Hovered bool
	Input   InputConfig
	Content driver.Size  // a scroll view's content
	Offset  driver.Point // and its offset
	// Applied counts the ItemScrollTo and ItemScrollBy items the scroll
	// view applied, which its reports carry, and Scrolls are those
	// items, oldest first; Sticky are its sticky cells.
	Applied uint32
	Scrolls []ScrollCommand
	Sticky  []StickyCell
	// Scroll is a scroll view's configuration, and ZoomScale its zoom
	// (0 until it zooms).
	Scroll    ScrollConfig
	ZoomScale float32
	Image     ImageConfig
	Web       WebConfig
	// WebCommands are what the app asked a web view to do, oldest first;
	// answered counts those AnswerScript went past.
	WebCommands                      []WebCommand
	answered                         int
	Video                            VideoConfig
	PictureInPicture                 PictureInPictureConfig
	PiPState                         core.PictureInPictureState
	PiPStarts, PiPStops, PiPRestores int
	// Seeks are the positions the app asked a video to jump to, oldest
	// first.
	Seeks []time.Duration
	// Component and NativeProps are a native view's component and props,
	// an animated one at the value the frame clock last handed over;
	// NativeCommands what Ref.Command sent it, oldest first.
	Component      string
	NativeProps    map[string]any
	NativeCommands []NativeCommand
	// Animated are the values of the animated properties bound to the
	// view, which the model's animator steps with the clock.
	Animated AnimatedValues
	Focused  bool
	// Selection is a field's selection, as the app last set it or Select
	// moved it, in UTF-16 units.
	Selection driver.TextRange
	// Composing is the text an input method composes in a field (Compose);
	// held is a value the app set meanwhile, applied when it ends.
	Composing string
	held      *driver.MountItem
	// Screen is a screen's system header, sent where the environment
	// has HeaderHeight; Modal a modal's config.
	Screen       ScreenConfig
	hasScreen    bool
	screenInsets *driver.Edges
	// Synthetic views exposing a native header search field (Screen.Search) to headless selectors and steps.
	searchField    *View
	searchCancel   *View
	searchScopes   []*View
	searchScreenID driver.NodeID
	searchAction   int
	searchScopeIdx int
	Modal          ModalConfig
	modalInsets    *driver.Edges
	presented      bool
	modalDismissed bool
	// Drawing is a read-only snapshot of a canvas's last recorded drawing.
	// Ops are its read-only operations as played, with bound animation values
	// applied. Saved drawings and operation slices remain valid across steps,
	// redraws and unmounting.
	Drawing *driver.Drawing
	Ops     []driver.DrawOp
	drawing *driver.Drawing // retained source for comparing buffers on the next mount
	// ResolutionScale is what a canvas's Canvas.ResolutionScale
	// multiplies the pixels per point it is drawn at by, within (0, 1],
	// and CanvasSampling how its pixels stretch to its box; CanvasScale
	// returns the pixels per point.
	ResolutionScale float32
	CanvasSampling  core.ImageSampling
	// Shader is what the view's shader draws, a shader view's fill or a
	// view's effect, transition or navigation shader, nil for none.
	// ShaderStarts counts the transitions it started
	// (ItemShaderTransition), ShaderInputs the batches that said its
	// pictures changed (ItemShaderInput).
	Shader       *Shader
	ShaderStarts int
	ShaderInputs int
	// Node is the part of a drawing a view of a canvas's names: a canvas
	// shows each of its drawing's nodes as a child, which selectors find
	// by its label (label: and text:), test ID and role, and which presses
	// at its center.
	Node   *driver.CanvasNode
	anim   *driver.Animator
	framed bool
	motion *driver.LayoutMotion
}

// clamp keeps a scroll view's offset within its content and insets, as
// platforms do.
func (v *View) clamp(p driver.Point) driver.Point {
	in := v.Scroll.Behavior.ContentInset
	p.X = min(max(p.X, -in.Left), max(v.Content.Width*v.contentScale()-v.Frame.Size.Width, 0)+in.Right)
	p.Y = min(max(p.Y, -in.Top), max(v.Content.Height*v.contentScale()-v.Frame.Size.Height, 0)+in.Bottom)
	return p
}

// StickyShift is how far the sticky cell id of scroll view v moves from
// its frame at v's offset, as a platform moves it.
func (v *View) StickyShift(id driver.NodeID) driver.Points {
	for _, c := range v.Sticky {
		if c.Cell == id {
			if v.Scroll.Horizontal {
				return v.anim.StickyShift(c.stickyCell(), v.Offset.X)
			}
			return v.anim.StickyShift(c.stickyCell(), v.Offset.Y)
		}
	}
	return 0
}

// Bindings are the animated values, by node, a view's gestures and
// scrolling set; 0 is none.
type Bindings struct {
	PanX, PanY, ScrollX, ScrollY, Pinch, Rotation, Pull uint32
}

// Bound returns the animated values the gestures or the scrolling of
// the view selector matches set (AnimBindPan, ...), which AnimatedValue
// reads.
func (a *App) Bound(selector string) Bindings {
	a.t.Helper()
	if b := a.bound[a.Find(selector).ID]; b != nil {
		return *b
	}
	return Bindings{}
}

// AnimatedValue returns animated value node's value as the platform's
// animator has it.
func (a *App) AnimatedValue(node uint32) float64 {
	v, _, _ := a.anim.Value(node)
	return v
}

// Animated returns the style the view selector matches shows: its own,
// with the animated values bound to it drawn over it as the platform's
// animator has them.
func (a *App) Animated(selector string) ViewStyle {
	a.t.Helper()
	v := a.Find(selector)
	vals, _ := a.anim.Values(v.ID)
	return animatedValues(vals).Apply(v.Style)
}

// CanvasScale returns the pixels per point the canvas selector matches is
// drawn at, as the platforms raster it: the screen's PixelRatio, times the
// raster steps (driver.RasterStep) of the style transforms and scroll
// zooms around it, which together reach 4 at most, times its
// ResolutionScale.
func (a *App) CanvasScale(selector string) float32 {
	a.t.Helper()
	v := a.Find(selector)
	ratio := 1.0
	if a.target != nil {
		ratio = float64(a.target.pixelRatio())
	} else if a.env != nil && a.env.PixelRatio > 0 {
		ratio = float64(a.env.PixelRatio)
	}
	zoom := 1.0
	for n := v; n != nil; n = n.Parent {
		vals, _ := a.anim.Values(n.ID)
		zoom *= driver.RasterStep(animatedValues(vals).Apply(n.Style).Transform.RasterScale())
		if n != v && n.Kind == KindScroll && n.ZoomScale > 0 {
			zoom *= driver.RasterStep(n.ZoomScale)
		}
	}
	scale := v.ResolutionScale
	if scale <= 0 {
		scale = 1
	}
	return float32(ratio * min(zoom, 4) * float64(scale))
}

// NativeCommand is a command a native view received.
type NativeCommand struct {
	Name string
	Args any
}

// ScrollCommand is a scroll an app asked a scroll view for: to Point, or
// by it when By, animated or not.
type ScrollCommand struct {
	Point    driver.Point
	By       bool
	Animated bool
}

// WebCommandKind identifies an action recorded in View.WebCommands.
type WebCommandKind uint8

const (
	WebReload WebCommandKind = iota + 1
	WebGoBack
	WebGoForward
	WebStopLoading
	WebPostMessage
	WebInjectJavaScript
	WebSendInput
	WebLoad
	WebSnapshot
)

// WebCommand records what the app asked a web view to do. Value is a
// message or script. WebLoad's Data is a *core.WebSource, WebSendInput's
// a *core.WebInput and WebSnapshot's a *core.WebSnapshot.
type WebCommand struct {
	Command WebCommandKind
	Value   string
	Data    any
}

var webCommandKinds = map[driver.WebCommand]WebCommandKind{
	driver.WebReload:           WebReload,
	driver.WebGoBack:           WebGoBack,
	driver.WebGoForward:        WebGoForward,
	driver.WebStopLoading:      WebStopLoading,
	driver.WebPostMessage:      WebPostMessage,
	driver.WebInjectJavaScript: WebInjectJavaScript,
	driver.WebSendInput:        WebSendInput,
	driver.WebLoad:             WebLoad,
	driver.WebSnapshotPage:     WebSnapshot,
}

// animate steps the animator and any running layout motions to the clock and records the values they moved.
func (a *App) animate() {
	a.stepAnim()
	a.syncAnim()
}

// stepAnim advances the animator and layout motions to the current clock time without copying animated snapshots onto views.
func (a *App) stepAnim() {
	now := a.Clock.Now().Sub(a.start)
	if a.anim.Running() {
		a.anim.Step(now)
	}
	a.stepLayoutMotions(now)
}

// stepLayoutMotions advances only layout motions to now, leaving a.anim alone
// on real targets where the platform drives ItemAnimation in wall time rather
// than on the test's manual clock.
func (a *App) stepLayoutMotions(now time.Duration) {
	for _, v := range a.views {
		if v.motion != nil {
			shown, done := v.motion.Step(now)
			v.ShownFrame = shown
			if done {
				v.motion = nil
			}
		}
	}
}

// syncAnim records the animator's changed values onto the modeled views.
func (a *App) syncAnim() {
	a.anim.Changed(func(id driver.NodeID, vals driver.AnimatedValues) {
		if v := a.views[id]; v != nil {
			v.Animated = animatedValues(vals)
		}
	})
	a.anim.ChangedCanvases(func(id driver.NodeID) {
		if v := a.views[id]; v != nil && v.Drawing != nil {
			v.Ops = slices.Clone(a.anim.CanvasOps(id, v.Drawing))
		}
	})
	a.anim.ChangedNatives(func(id driver.NodeID, b driver.NativeBinding, num float64, col driver.Color) {
		if v := a.views[id]; v != nil {
			if v.NativeProps == nil {
				v.NativeProps = map[string]any{}
			}
			if b.Color {
				v.NativeProps[b.Name] = col
			} else {
				v.NativeProps[b.Name] = num
			}
		}
	})
}

// drawCanvas keeps canvas v's drawing, binds its slots and shows its
// nodes as children.
func (a *App) drawCanvas(v *View, d *driver.Drawing) {
	if v == nil {
		return
	}
	if v.drawing != d {
		d.Retain()
		v.Drawing = driver.SnapshotDrawing(d, v.drawing, v.Drawing)
		v.drawing.Release()
		v.drawing = d
	}
	v.ResolutionScale, v.CanvasSampling = float32(d.ResolutionScale()), d.Upscale
	a.anim.BindCanvas(v.ID, v.Drawing.Slots)
	v.Ops = v.Drawing.Ops
	if len(v.Drawing.Slots) != 0 {
		v.Ops = slices.Clone(a.anim.CanvasOps(v.ID, v.Drawing))
	}
	pass := a.canvasImageUse
	for i := range d.Ops {
		if img := d.Image(&d.Ops[i]); img != nil {
			a.touchCanvasImage(*img, pass)
		}
	}
	for i := range d.Images {
		if d.Images[i].Offscreen != nil {
			a.recordOffscreen(d.Images[i].Offscreen, nil)
		}
	}
	var focusedNodeID string
	if a.AccessibilityFocus != nil && a.AccessibilityFocus.Parent == v && a.AccessibilityFocus.Node != nil {
		focusedNodeID = a.AccessibilityFocus.Node.NodeID()
		a.AccessibilityFocus = nil
	}
	kept := v.Children[:0]
	for _, c := range v.Children {
		if c.Node == nil {
			kept = append(kept, c)
		}
	}
	v.Children = kept
	for i := range v.Drawing.Nodes {
		n := &v.Drawing.Nodes[i]
		child := &View{Kind: KindView, Parent: v, Frame: n.Bounds, Node: n,
			Style: ViewStyle{Opacity: 1},
			Props: viewProps(driver.CanvasNodeViewProps(*n))}
		v.Children = append(v.Children, child)
		if focusedNodeID != "" && n.NodeID() == focusedNodeID {
			a.AccessibilityFocus = child
		}
	}
}

func (v *View) releaseDrawing() {
	v.drawing.Release()
	v.drawing, v.Drawing = nil, nil
}

func (a *App) releaseDrawings() {
	for _, v := range a.views {
		v.releaseDrawing()
	}
}

func (a *App) releaseSurfaceDrawings() {
	a.releaseDrawings()
	for _, s := range a.surfaceModels {
		if s.model != a {
			s.model.releaseDrawings()
		}
	}
}

func (a *App) recordOffscreen(off *driver.OffscreenCanvas, seen map[uint64]bool) {
	if off == nil {
		return
	}
	if seen != nil && seen[off.ID] {
		return
	}
	if a.offscreenSurfaces == nil {
		a.offscreenSurfaces = map[uint64]*OffscreenSurface{}
	}
	s := a.offscreenSurfaces[off.ID]
	if s == nil {
		s = &OffscreenSurface{ID: off.ID}
		a.offscreenSurfaces[off.ID] = s
	}
	if s.Version == off.Version && !s.Released {
		return
	}
	s.Version = off.Version
	s.RenderCount++
	s.Size = off.Size
	s.Scale = off.EffectiveScale()
	s.Released = false
	s.Ops = nil
	if off.Drawing != nil {
		s.Ops = slices.Clone(off.Drawing.Ops)
		if seen == nil {
			seen = map[uint64]bool{}
		}
		seen[off.ID] = true
		for i := range off.Drawing.Images {
			if off.Drawing.Images[i].Offscreen != nil {
				a.recordOffscreen(off.Drawing.Images[i].Offscreen, seen)
			}
		}
	}
}

// Offscreen returns the headless model's record of off, or nil if it has
// never been drawn or released on this app.
func (a *App) Offscreen(off *core.OffscreenImage) *OffscreenSurface {
	if a == nil || off == nil {
		return nil
	}
	return a.offscreenSurfaces[off.ID()]
}

func (a *App) dispatch(ev driver.Event) {
	a.dispatchOn(a.tree, ev)
}

// dispatchOn sends ev to tree, the surface steps act on when nil, and settles: an answer goes to the surface that asked.
func (a *App) dispatchOn(tree *core.Tree, ev driver.Event) {
	if a.target != nil {
		// What the test makes up, a real platform reports itself.
		a.t.Skipf("nsgotest: the test reports what a platform would (%s): it runs headless only", a.stepName)
	}
	if tree == nil {
		tree = a.tree
	}
	if ev.Kind == driver.EventTouch && ev.TouchGeometry == nil && tree == a.tree {
		a.touchGeometry.Capture(&ev, func(p driver.Point) driver.NodeID {
			if v := a.viewAt(p, func(*View) bool { return true }); v != nil {
				return v.ID
			}
			return 0
		}, func(id driver.NodeID) (driver.NodeID, driver.EventMask) {
			v := a.views[id]
			if v == nil {
				return 0, 0
			}
			var up driver.NodeID
			if v.Parent != nil {
				up = v.Parent.ID
			}
			return up, v.Events
		}, func(id driver.NodeID, p driver.Point) (driver.Point, bool) {
			if v := a.views[id]; v != nil {
				return v.localPoint(p), true
			}
			return driver.Point{}, false
		})
	}
	tree.Dispatch(ev)
	a.Settle()
}

// inputBy reports the input the next step gives, a key
// (driver.ModalityKeyboard) or a press (ModalityPointer), as it changes,
// before what it causes, as platforms do.
func (a *App) inputBy(m uint32) {
	if a.target != nil || a.modality == m {
		return
	}
	a.modality = m
	a.tree.Dispatch(driver.Event{Kind: driver.EventInputModality, Count: m})
}

// send dispatches ev to v when v reports its kind, as platforms do.
func (a *App) send(v *View, ev driver.Event) {
	if v.Events.Has(ev.Kind) {
		ev.ID = v.ID
		a.dispatch(ev)
	}
}

// applyAside applies a batch of a surface steps do not act on, the app's own or a window other than the main one: what it asks of the platform, such as alerts, permissions and context menus, which are answered to it, and the app's own application menu, but not its views, keyboard shortcuts, title or window commands, nor another window's menu bar, which the model keeps for the main window.
func (a *App) applyAside(b *driver.MountBatch) {
	aside := *b
	aside.LayoutAnimation = nil
	aside.Items = slices.DeleteFunc(slices.Clone(b.Items), func(it driver.MountItem) bool {
		return surfaceItem(it) && !(it.Kind == driver.ItemMenu && a.responseTree == a.appTree)
	})
	root := a.rootID
	a.apply(&aside)
	a.rootID = root
}

// surfaceItem identifies requests and view changes that belong to the
// window's own model rather than acting on the app's shared services.
func surfaceItem(it driver.MountItem) bool {
	switch it.Kind {
	case driver.ItemAnimation, driver.ItemDismissKeyboard, driver.ItemBlockNative, driver.ItemAccessibilityFocus, driver.ItemTitle, driver.ItemWindow, driver.ItemKeymap, driver.ItemMenu, driver.ItemSystemGestures:
		return true
	}
	return it.ID != 0
}

func (a *App) applySurface(b *driver.MountBatch) {
	window := *b
	window.Items = slices.DeleteFunc(slices.Clone(b.Items), func(it driver.MountItem) bool {
		return !surfaceItem(it)
	})
	a.apply(&window)
}

// setMenu records the application menu tree set, nil restoring the platform's.
func (a *App) setMenu(tree *core.Tree, menu []driver.MenuEntry) {
	if a.menus == nil {
		a.menus = map[*core.Tree][]driver.MenuEntry{}
	}
	a.menus[tree] = menu
	a.menuBar = tree
	a.showMenu()
}

// showMenu shows, on macOS, the menu of the surface that sent one last, as its one menu bar and the core (menuHasKey) do: none once that surface restored the platform's or closed. Other desktops show the main window's menu, else the app's own surface's.
func (a *App) showMenu() {
	if a.env != nil && a.env.OS == core.OSMacOS && a.menuBar != nil {
		a.menu, a.menuTree = a.menus[a.menuBar], a.menuBar
	} else {
		a.menu, a.menuTree = a.menus[a.tree], a.tree
		if a.menu == nil && a.appTree != nil {
			a.menu, a.menuTree = a.menus[a.appTree], a.appTree
		}
		if a.menu == nil && a.target != nil {
			a.menu = a.target.ownMenu
		}
	}
	a.Menu = menuItems(a.menu)
}

// closed forgets what a surface that closed left in the model: a context menu it showed, its menu, and for the main window its views and keyboard shortcuts, as nothing is left there for steps to reach.
func (a *App) closed(surface *core.Tree) {
	delete(a.menus, surface)
	if a.dockTree == surface && surface != nil {
		a.dockMenu, a.DockMenu, a.dockTree = nil, nil, nil
	}
	if a.popupTree == surface {
		a.clearPopupMenu()
	}
	if surface == a.tree {
		a.SystemGestures = core.SystemGestureOptions{}
		a.pointerLock = driver.PointerLock{}
		a.views, a.rootID, a.tree, a.main, a.Keymap, a.keyBindings, a.heldKeys, a.heldMouse = map[driver.NodeID]*View{}, 0, a.appTree, nil, nil, nil, false, false
		a.keyMatcher.SetKeymap(nil)
	}
	// A key or mouse button held stays held, but its up has no window to go to.
	for name, h := range a.held {
		if h.tree == surface {
			h.tree, h.id, h.reported = nil, 0, false
			a.held[name] = h
		}
	}
	for btn, h := range a.heldButtons {
		if h.tree == surface {
			a.heldButtons[btn] = heldMouseButton{}
		}
	}
	a.showMenu()
}

// viewItemNames identifies items that require a view even when ID is zero. Names also keep malformed batches useful as test failures.
var viewItemNames = map[driver.ItemKind]string{
	driver.ItemInsert:             "ItemInsert",
	driver.ItemRemove:             "ItemRemove",
	driver.ItemDelete:             "ItemDelete",
	driver.ItemFrame:              "ItemFrame",
	driver.ItemViewStyle:          "ItemViewStyle",
	driver.ItemText:               "ItemText",
	driver.ItemInput:              "ItemInput",
	driver.ItemInputValue:         "ItemInputValue",
	driver.ItemEvents:             "ItemEvents",
	driver.ItemViewProps:          "ItemViewProps",
	driver.ItemScrollConfig:       "ItemScrollConfig",
	driver.ItemScrollContent:      "ItemScrollContent",
	driver.ItemFocus:              "ItemFocus",
	driver.ItemBlur:               "ItemBlur",
	driver.ItemImage:              "ItemImage",
	driver.ItemModal:              "ItemModal",
	driver.ItemScrollTo:           "ItemScrollTo",
	driver.ItemCanvas:             "ItemCanvas",
	driver.ItemWeb:                "ItemWeb",
	driver.ItemWebCommand:         "ItemWebCommand",
	driver.ItemVideo:              "ItemVideo",
	driver.ItemVideoSeek:          "ItemVideoSeek",
	driver.ItemNative:             "ItemNative",
	driver.ItemNativeCommand:      "ItemNativeCommand",
	driver.ItemZoomTo:             "ItemZoomTo",
	driver.ItemSelection:          "ItemSelection",
	driver.ItemEditMenu:           "ItemEditMenu",
	driver.ItemScrollBy:           "ItemScrollBy",
	driver.ItemStickyCells:        "ItemStickyCells",
	driver.ItemAccessibilityLabel: "ItemAccessibilityLabel",
	driver.ItemAccessibilityFocus: "ItemAccessibilityFocus",
	driver.ItemScreen:             "ItemScreen",
	driver.ItemOverflow:           "ItemOverflow",
	driver.ItemShader:             "ItemShader",
	driver.ItemShaderTransition:   "ItemShaderTransition",
	driver.ItemShaderInput:        "ItemShaderInput",
	driver.ItemMatch:              "ItemMatch",
	driver.ItemGPU:                "ItemGPU",
}

func (a *App) apply(b *driver.MountBatch) {
	a.rootID = b.Root
	if b.LayoutAnimation != nil {
		a.LayoutAnimation = b.LayoutAnimation
	}
	reduceMotion := a.env != nil && a.env.ReduceMotion
	now := a.Clock.Now().Sub(a.start)
	var created map[driver.NodeID]bool
	var resized []*View
	var gpuConfigured []*View
	var modalInserted []*View
	var screensChanged bool
	for _, it := range b.Items {
		v := a.views[it.ID]
		if name := viewItemNames[it.Kind]; v == nil && (name != "" || it.ID != 0 && it.Kind != driver.ItemCreate) {
			if name == "" {
				name = fmt.Sprintf("item kind %d", it.Kind)
			}
			a.t.Fatalf("nsgotest: %s names unknown view %d", name, it.ID)
		}
		switch it.Kind {
		case driver.ItemCreate:
			a.views[it.ID] = &View{ID: it.ID, Kind: viewKind(it.View), Style: viewStyle(driver.DefaultViewStyle), anim: a.anim}
			if created == nil {
				created = map[driver.NodeID]bool{}
			}
			created[it.ID] = true
		case driver.ItemDelete:
			if v != nil {
				v.releaseDrawing()
				if v.Kind == KindModal {
					a.cancelModalPresent(it.ID)
					if !v.modalDismissed {
						v.modalDismissed = true
						a.post(driver.Event{Kind: driver.EventModalDismissed, ID: it.ID})
					}
				}
				v.detach()
				if a.EditMenu != nil && a.EditMenu.Input == v {
					a.EditMenu = nil
				}
				if a.AccessibilityFocus != nil && (a.AccessibilityFocus == v || a.AccessibilityFocus.Parent == v) {
					a.AccessibilityFocus = nil
				}
			}
			a.anim.Forget(it.ID)
			delete(a.gpuViews, it.ID)
			delete(a.views, it.ID)
			delete(a.edits, it.ID)
			delete(a.bound, it.ID)
		case driver.ItemRemove:
			v.detach()
		case driver.ItemInsert:
			v.detach()
			p := a.views[it.Parent]
			if p == nil {
				a.t.Fatalf("nsgotest: ItemInsert for view %d names unknown parent %d", it.ID, it.Parent)
			}
			at := len(p.Children)
			for i, c := range p.Children {
				if c.ID == it.Before {
					at = i
				}
			}
			p.Children = append(p.Children[:at], append([]*View{v}, p.Children[at:]...)...)
			v.Parent = p
			if v.Kind == KindModal && !v.presented {
				v.presented = true
				modalInserted = append(modalInserted, v)
			}
			if v.hasScreen {
				screensChanged = true
			}
		case driver.ItemFrame:
			target := v.Frame
			if v.motion != nil {
				target = v.motion.Target()
			}
			v.Frame = it.Frame
			tr := it.Transition()
			if b.LayoutAnimation != nil && b.LayoutAnimation.Update != nil && !created[it.ID] {
				tr = b.LayoutAnimation.Update
			}
			if reduceMotion {
				tr = nil
			}
			switch {
			case tr != nil && v.framed:
				if it.Frame != target {
					if v.motion != nil {
						v.motion.Retarget(it.Frame, *tr, now)
					} else {
						m := driver.StartLayoutMotion(v.ShownFrame, it.Frame, *tr, now)
						v.motion = &m
					}
					v.ShownFrame = v.motion.Shown()
					if v.motion.Done() {
						v.motion = nil
					}
				}
			default:
				v.motion = nil
				v.ShownFrame = it.Frame
			}
			v.framed = true
			resized = append(resized, v)
			screensChanged = true
		case driver.ItemMatch:
			if !reduceMotion && b.LayoutAnimation != nil && b.LayoutAnimation.Update != nil {
				if old := a.views[it.Before]; old != nil && v.Parent != nil && old.Parent != nil {
					shownAt := func(x *View) driver.Bounds {
						f := x.ShownFrame
						for p := x.Parent; p != nil; p = p.Parent {
							f.Origin.X += p.ShownFrame.Origin.X - p.Offset.X
							f.Origin.Y += p.ShownFrame.Origin.Y - p.Offset.Y
						}
						return f
					}
					was, in := shownAt(old), shownAt(v.Parent)
					in.Origin.X -= v.Parent.Offset.X
					in.Origin.Y -= v.Parent.Offset.Y
					from := driver.Bounds{
						Origin: driver.Point{X: was.Origin.X - in.Origin.X, Y: was.Origin.Y - in.Origin.Y},
						Size:   was.Size,
					}
					m := driver.StartLayoutMotion(from, v.Frame, *b.LayoutAnimation.Update, now)
					v.motion = &m
					v.ShownFrame = m.Shown()
					if v.motion.Done() {
						v.motion = nil
					}
				}
			}
		case driver.ItemViewStyle:
			v.Style = viewStyle(*it.ViewStyle)
		case driver.ItemViewProps:
			v.Props = viewProps(*it.ViewProps)
		case driver.ItemAccessibilityLabel:
			v.Props.Label = it.Value
		case driver.ItemAccessibilityFocus:
			if it.Value != "" {
				a.AccessibilityFocus = nil
				for _, c := range v.Children {
					if c.Node != nil && c.Node.NodeID() == it.Value {
						a.AccessibilityFocus = c
						break
					}
				}
			} else {
				a.AccessibilityFocus = v
			}
		case driver.ItemEvents:
			v.Events = it.Events
		case driver.ItemText:
			v.Text, v.TextStyle, v.Spans, v.TextShadow = it.Text.Text, it.Text.Style, it.Text.Spans, it.Text.Shadow
			v.MaxLines, v.Ellipsize = it.Text.MaxLines, it.Text.Ellipsize
		case driver.ItemInput:
			next := inputConfig(*it.Input())
			if a.target == nil && v.Focused && v.Composing != "" && !v.Input.Disabled && !v.Input.Readonly && (next.Disabled || next.Readonly) {
				a.commitComposingOnEnd(v)
			}
			v.Input = next
			if a.target == nil && v.Focused && next.Disabled {
				a.setFocus(v, false)
			}
			resized = append(resized, v)
		case driver.ItemInputValue:
			if v.Composing != "" {
				held := it
				v.held = &held
			} else if a.edits[it.ID] <= it.Count {
				v.setValue(it.Value)
				resized = append(resized, v)
			}
		case driver.ItemSelection:
			n := driver.UTF16Len(v.Text)
			r := it.Selection
			v.Selection = driver.TextRange{Start: min(max(r.Start, 0), n), End: min(max(r.End, 0), n)}
		case driver.ItemEditMenu:
			if it.Count == 0 {
				if a.EditMenu != nil && a.EditMenu.Input == v {
					a.EditMenu = nil
				}
			} else {
				a.EditMenu = &EditMenu{Input: v, Bounds: it.Frame, Actions: core.EditAction(it.Count)}
			}
		case driver.ItemScrollContent:
			v.Content = it.Size
			resized = append(resized, v)
		case driver.ItemScrollConfig:
			if !v.Scroll.Zooms() && it.Scroll().Zooms() || it.Scroll().ZoomScale != v.Scroll.ZoomScale {
				v.ZoomScale = it.Scroll().ZoomScale
			}
			v.Scroll = scrollConfig(*it.Scroll())
			a.pullValue(v)
		case driver.ItemZoomTo:
			v.ZoomScale = it.Zoom().Scale
			id, at, z := it.ID, v.Offset, v.ZoomScale
			a.post(driver.Event{Kind: driver.EventScroll, ID: id, Point: at, Value: z})
		case driver.ItemImage:
			v.Image = imageConfig(*it.Image())
			if it.Image() != nil {
				if it.Image().Source.Offscreen != nil {
					a.recordOffscreen(it.Image().Source.Offscreen, nil)
				} else {
					a.touchEncodedImage(it.Image().Source)
				}
				if !it.Image().Placeholder.Empty() {
					a.touchEncodedImage(it.Image().Placeholder)
				}
			}
		case driver.ItemWeb:
			v.Web = webConfig(*it.Web())
		case driver.ItemWebCommand:
			v.WebCommands = append(v.WebCommands, WebCommand{Command: webCommandKinds[it.WebCommand], Value: it.Value, Data: it.Data()})
			if it.WebCommand == driver.WebSnapshotPage && a.target == nil {
				opts, _ := it.Data().(*driver.WebSnapshot)
				if a.SnapshotWeb != nil && opts != nil {
					data, err := a.SnapshotWeb(v, *opts)
					a.post(driver.CaptureResult(it.Count, data, err))
				} else {
					a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoWebSnapshot})
				}
			}
		case driver.ItemVideo:
			enabled := v.Video.PictureInPicture
			v.Video = videoConfig(*it.Video())
			if it.Video().PictureInPicture && !enabled {
				a.configurePiP(v)
			}
		case driver.ItemPictureInPicture:
			first := v.PictureInPicture.Size == (driver.Size{})
			v.PictureInPicture = pictureInPictureConfig(*it.PictureInPicture())
			if first {
				a.configurePiP(v)
			}
		case driver.ItemPictureInPictureCommand:
			if v != nil {
				a.commandPiP(v, it.Count)
			}
		case driver.ItemVideoSeek:
			v.Seeks = append(v.Seeks, it.Time)
		case driver.ItemNative:
			v.Component = it.Native().Component
			if v.NativeProps == nil {
				v.NativeProps = map[string]any{}
			}
			for k, p := range it.Native().Props {
				if p == nil {
					delete(v.NativeProps, k)
				} else {
					v.NativeProps[k] = p
				}
			}
			if it.Native().Bind {
				a.anim.BindNative(it.ID, it.Native().Bindings)
			}
		case driver.ItemNativeCommand:
			v.NativeCommands = append(v.NativeCommands, NativeCommand{it.Value, it.Data()})
		case driver.ItemHotKeys:
			// As the desktop platforms do, a combination the app registered already is taken.
			held := map[string]bool{}
			a.hotKeys = map[string]hotKeyRecord{}
			for _, key := range it.Keys() {
				state := core.HotKeyRegistered
				if configured, ok := a.hotKeyStates[key.Key]; ok {
					state = configured
				} else if held[key.Key] {
					state = core.HotKeyTaken
				}
				if !held[key.Key] {
					a.hotKeys[key.Key] = hotKeyRecord{id: key.ID, state: state}
				}
				held[key.Key] = true
				a.post(driver.Event{Kind: driver.EventHotKeyState, Count: key.ID, Index: int(state)})
			}
		case driver.ItemCanvas:
			a.drawCanvas(v, it.Drawing)
		case driver.ItemShader:
			v.Shader = nil
			if sh := it.Shader(); sh != nil {
				v.Shader = &Shader{Role: sh.Role, WGSL: sh.Program != nil && sh.Program.WGSL, Lanes: sh.Lanes,
					Images: slices.Clone(sh.Images), Nodes: sh.Nodes,
					Pictures: sh.Pictures, Overflow: sh.Overflow, Running: sh.Running, Backwards: sh.Backwards}
				pass := a.canvasImageUse
				for _, src := range sh.Images {
					if !src.Empty() {
						a.touchCanvasImage(src, pass)
					}
				}
			}
		case driver.ItemShaderTransition:
			v.ShaderStarts++
		case driver.ItemShaderInput:
			v.ShaderInputs++
		case driver.ItemGPU:
			if it.GPU() != nil {
				a.configureGPUView(v, *it.GPU())
				gpuConfigured = append(gpuConfigured, v)
			}
		case driver.ItemAnimation:
			a.anim.Apply(it.Animation())
			for _, op := range it.Animation() {
				switch op.Kind {
				case driver.AnimBindPan, driver.AnimBindScroll, driver.AnimBindPinch, driver.AnimBindRotation, driver.AnimBindPull:
					if a.bound == nil {
						a.bound = map[driver.NodeID]*Bindings{}
					}
					b := a.bound[op.View]
					if b == nil {
						b = &Bindings{}
						a.bound[op.View] = b
					}
					switch op.Kind {
					case driver.AnimBindPan:
						b.PanX, b.PanY = op.X, op.Y
					case driver.AnimBindScroll:
						b.ScrollX, b.ScrollY = op.X, op.Y
					case driver.AnimBindPinch:
						b.Pinch = op.Node
					case driver.AnimBindRotation:
						b.Rotation = op.Node
					case driver.AnimBindPull:
						b.Pull = op.Node
					}
				}
			}
		case driver.ItemPointerLock:
			a.setPointerLock(it)
		case driver.ItemFocus, driver.ItemBlur:
			if a.target != nil {
				// Target hosts settle native focus events; a focus request can be refused, so only reported focus and blur events change the model's focus.
				continue
			}
			if it.Kind == driver.ItemBlur {
				a.setFocus(v, false)
				continue
			}
			if !a.canFocus(v) {
				continue
			}
			for _, o := range a.views {
				if o != v {
					a.setFocus(o, false)
				}
			}
			a.setFocus(v, true)
		case driver.ItemScrollTo, driver.ItemScrollBy:
			if v.Kind == KindInput {
				a.syncInputContent(v)
			}
			v.Applied++
			v.Scrolls = append(v.Scrolls, ScrollCommand{Point: it.Point, By: it.Kind == driver.ItemScrollBy, Animated: it.Animated})
			if it.Kind == driver.ItemScrollBy {
				v.Offset.X += it.Point.X
				v.Offset.Y += it.Point.Y
			} else {
				v.Offset = v.clamp(it.Point)
			}
			a.anim.Scroll(v.ID, v.Offset)
			// A platform reports where a scroll lands, and that an animated
			// one came to rest.
			id, at, n := it.ID, v.Offset, v.Applied
			ev := driver.Event{Kind: driver.EventScroll, ID: id, Point: at, Count: n}
			if v.Kind == KindInput && v.Input.Multiline {
				ev.Size = v.Content
			}
			a.post(ev)
			if it.Animated && v.Events.Has(driver.EventScrollEnd) {
				a.post(driver.Event{Kind: driver.EventScrollEnd, ID: id, Point: at, Count: n})
			}
		case driver.ItemStickyCells:
			v.Sticky = stickyCells(it.Sticky())
		case driver.ItemSetClipboard, driver.ItemClearClipboard, driver.ItemSetClipboardImage, driver.ItemSetClipboardItems, driver.ItemSetClipboardFiles, driver.ItemReadClipboard:
			a.applyClipboard(&it)
		case driver.ItemOpenURL:
			a.OpenedURLs = append(a.OpenedURLs, it.Value)
			opened := a.OpenURL == nil || a.OpenURL(it.Value)
			a.post(driver.Event{Kind: driver.EventOpenURL, Count: it.Count, Finished: opened})
		case driver.ItemCheckForUpdates:
			a.checkForUpdates(&it)
		case driver.ItemNotificationPermission:
			answer, _ := a.answerer(it.Count)
			perm := a.notificationPermission()
			if it.On && perm == core.NotificationsNotAsked {
				ans := a.NotificationAnswer
				if ans == core.NotificationsNotAsked {
					if pa, ok := a.PermissionAnswers[core.PermissionNotifications]; ok && pa != core.PermissionNotAsked {
						ans = permissionToNotification(pa)
					}
				}
				perm = cmp.Or(ans, core.NotificationsGranted)
			}
			a.NotificationPermission = perm
			a.Permissions[core.PermissionNotifications] = notificationToPermission(perm)
			answer(driver.Event{Kind: driver.EventNotification, Count: it.Count, Index: int(perm)})
		case driver.ItemShowNotification:
			answer, taken := a.answerer(it.Count)
			if taken {
				a.notificationPress = answer
			}
			shown := a.notificationPermission() == core.NotificationsGranted
			if shown {
				a.takeNotification(*it.Notification())
			}
			answer(driver.Event{Kind: driver.EventNotification, Count: it.Count, Finished: shown})
		case driver.ItemCloseNotification:
			if it.Value == "" {
				a.Notifications, a.PendingNotifications = nil, nil
			} else {
				a.Notifications = slices.DeleteFunc(a.Notifications, func(o core.Notification) bool { return o.ID == it.Value })
				a.PendingNotifications = slices.DeleteFunc(a.PendingNotifications, func(o core.Notification) bool { return o.ID == it.Value })
			}
		case driver.ItemOrientation:
			a.Orientation = core.Orientation(it.Count)
		case driver.ItemBadge:
			a.Badge = int(it.Count)
		case driver.ItemSystemGestures:
			a.SystemGestures = *it.SystemGestures()
			a.SystemGestures.AndroidRects = slices.Clone(it.SystemGestures().AndroidRects)
		case driver.ItemHapticPattern:
			var pattern core.HapticPattern
			if it.HapticPattern() != nil {
				pattern = slices.Clone(*it.HapticPattern())
			}
			a.HapticPatterns = append(a.HapticPatterns, pattern)
		case driver.ItemKeepAwake:
			if it.Awake() != nil {
				hold := AwakeHold{ID: it.Count, Reason: it.Awake().Reason, Display: it.Awake().Display}
				a.AwakeHolds = append(a.AwakeHolds, hold)
				a.Awake = append(a.Awake, hold)
			}
		case driver.ItemReleaseAwake:
			a.AwakeReleases = append(a.AwakeReleases, it.Count)
			a.Awake = slices.DeleteFunc(a.Awake, func(h AwakeHold) bool { return h.ID == it.Count })
		case driver.ItemReleaseOffscreen:
			if a.offscreenSurfaces == nil {
				a.offscreenSurfaces = map[uint64]*OffscreenSurface{}
			}
			s := a.offscreenSurfaces[it.OffscreenID]
			if s == nil {
				s = &OffscreenSurface{ID: it.OffscreenID}
				a.offscreenSurfaces[it.OffscreenID] = s
			}
			s.Released = true
			s.Ops = nil
		case driver.ItemTaskProgress:
			if it.Progress() == nil {
				a.TaskProgress = core.TaskProgress{}
			} else {
				a.TaskProgress = core.TaskProgress{State: core.TaskProgressState(it.Progress().State), Value: it.Progress().Value}
			}
		case driver.ItemBiometricAvailability:
			if it.On {
				avail := 0
				if a.DeviceCredentialAvailable {
					avail = 1
				}
				a.post(driver.Event{Kind: driver.EventBiometric, Count: it.Count, Index: avail})
			} else {
				a.post(driver.Event{Kind: driver.EventBiometric, Count: it.Count, Index: int(a.BiometricAvailability)})
			}
		case driver.ItemBiometricAuthenticate:
			req := AuthenticationRequest{Reason: it.Value, AllowDeviceCredential: it.On}
			a.AuthenticationReasons = append(a.AuthenticationReasons, it.Value)
			a.AuthenticationRequests = append(a.AuthenticationRequests, req)
			result := a.BiometricAnswer
			if a.AuthenticationAnswer != nil {
				result = a.AuthenticationAnswer(req)
			}
			if result == 0 {
				result = core.BiometricUnavailable
			}
			a.post(driver.Event{Kind: driver.EventBiometric, Count: it.Count, Index: int(result)})
		case driver.ItemMiniProgramSignIn:
			a.signInMiniProgram(it)
		case driver.ItemSignInWithApple:
			a.signInWithApple(&it)
		case driver.ItemAppleCredentialState:
			state := cmp.Or(a.AppleCredentialStates[it.Value], core.AppleCredentialNotFound)
			a.post(driver.Event{Kind: driver.EventSignInWithApple, Count: it.Count, Index: int(state)})
		case driver.ItemPurchase:
			a.purchase(it.Count, *it.Purchase())
		case driver.ItemAgeRange:
			a.ageRange(it.Count, *it.AgeRange())
		case driver.ItemPermission:
			a.permission(&it)
		case driver.ItemPickImages:
			pick := imagePick(*it.Pick())
			a.Picks = append(a.Picks, pick)
			var files []driver.PickedFile
			if a.target == nil && a.PickImages != nil {
				files = a.PickImages(pick)
			}
			if a.target == nil {
				a.post(driver.Event{Kind: driver.EventPick, Count: it.Count, Data: files})
			}
		case driver.ItemTakePhoto:
			if a.target != nil {
				// The target observer routes this request through testhost.Options.TakePhoto.
				continue
			}
			pick := imagePick(*it.Pick())
			a.Photos = append(a.Photos, pick)
			ev := driver.Event{Kind: driver.EventPick, Count: it.Count}
			if a.TakePhoto != nil {
				photo, err := a.TakePhoto(pick)
				switch {
				case err != nil:
					ev.Text = err.Error()
				case photo != nil:
					ev.Data = []driver.PickedFile{*photo}
				}
			}
			a.post(ev)
		case driver.ItemScanCode:
			scan := codeScan(*it.Scan())
			a.Scans = append(a.Scans, scan)
			if a.target != nil {
				// The target's engine asks targetOptions' ScanCode.
				break
			}
			ev := driver.Event{Kind: driver.EventPick, Count: it.Count}
			if a.ScanCode != nil {
				code, err := a.ScanCode(scan)
				switch {
				case err != nil:
					ev.Text = err.Error()
				case code != nil:
					ev.Data = code
				}
			}
			a.post(ev)
		case driver.ItemPickFiles:
			pick := filePick(*it.Files())
			a.FilePicks = append(a.FilePicks, pick)
			if a.target != nil {
				// The target's engine asks targetOptions' PickFiles.
				break
			}
			var files []driver.File
			if a.PickFiles != nil {
				files = a.PickFiles(pick)
			}
			a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Data: files})
		case driver.ItemPickDirectories:
			pick := directoryPick(*it.Directories())
			a.DirectoryPicks = append(a.DirectoryPicks, pick)
			if a.target != nil {
				// The target's engine asks targetOptions' PickDirectories.
				break
			}
			var dirs []driver.Directory
			if a.PickDirectories != nil {
				dirs = a.PickDirectories(pick)
			}
			a.recordPersistedDirectories(*it.Directories(), dirs)
			a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Data: dirs})
		case driver.ItemOpenDirectory:
			// The app's token, which a test saved and compares.
			token := driver.DirectoryToken(it.Value, it.On)
			ev := driver.Event{Kind: driver.EventFiles, Count: it.Count}
			if a.OpenDirectory != nil {
				dir, err := a.OpenDirectory(token)
				if err != nil {
					ev.Text = err.Error()
				} else {
					// The core marks the token again from On.
					dir.Token, _ = driver.ParseDirectoryToken(dir.Token)
					ev.Data = dir
				}
			} else if dir, ok := a.PersistedDirectories[token]; ok {
				dir.Token = it.Value
				ev.Data = dir
			} else {
				ev.Text = "directory grant is no longer held"
			}
			a.post(ev)
		case driver.ItemReleaseDirectory:
			token := driver.DirectoryToken(it.Value, it.On)
			a.ReleasedDirectories = append(a.ReleasedDirectories, token)
			delete(a.PersistedDirectories, token)
			ev := driver.Event{Kind: driver.EventFiles, Count: it.Count}
			if a.ReleaseDirectory != nil {
				if err := a.ReleaseDirectory(token); err != nil {
					ev.Text = err.Error()
				}
			}
			a.post(ev)
		case driver.ItemPickScreenColor:
			ev := driver.Event{Kind: driver.EventFiles, Count: it.Count}
			if a.PickScreenColor != nil {
				if c, ok := a.PickScreenColor(); ok {
					ev.Data, ev.Finished = c, true
				}
			}
			a.post(ev)
		case driver.ItemSaveFile:
			a.chooseSaveDestination(it)
		case driver.ItemSavePreflightAnswer:
			a.answerSavePreflight(it)
		case driver.ItemOpenFile:
			a.OpenedFiles = append(a.OpenedFiles, *it.Open())
			opened := a.OpenFile == nil || a.OpenFile(*it.Open())
			a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Finished: opened})
		case driver.ItemRevealFile:
			a.RevealedFiles = append(a.RevealedFiles, it.Open().Path)
			ok := a.RevealFile == nil || a.RevealFile(it.Open().Path)
			a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Finished: ok})
		case driver.ItemRecentFile:
			if it.On {
				a.RecentFiles = nil
				a.RecentFilesCleared++
			} else if it.Value != "" {
				a.RecentFiles = append(a.RecentFiles, it.Value)
			}
		case driver.ItemTrashFile:
			a.TrashedFiles = append(a.TrashedFiles, it.Open().Path)
			ev := driver.Event{Kind: driver.EventFiles, Count: it.Count}
			if a.TrashFile == nil {
				ev.Finished = true
			} else if path, err := a.TrashFile(it.Open().Path); errors.Is(err, core.ErrNoTrash) {
				ev.Text = driver.NoTrash
			} else if err != nil {
				ev.Text = err.Error()
			} else {
				ev.Finished, ev.Data = true, path
			}
			a.post(ev)
		case driver.ItemInstallPackage:
			if a.env == nil || a.env.Simulated || (a.env.OS != core.OSAndroid && a.env.OS != core.OSLinux) {
				a.post(driver.NoPackageInstaller(it.Count))
				break
			}
			a.Installs = append(a.Installs, *it.Open())
			ev := driver.Event{Kind: driver.EventFiles, Count: it.Count, Finished: true}
			if a.InstallPackage != nil {
				if err := a.InstallPackage(it.Open().Path); err != nil {
					ev.Finished, ev.Text = false, err.Error()
				}
			}
			a.post(ev)
		case driver.ItemCanInstallPackages:
			a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Finished: a.InstallAllowed})
		case driver.ItemInstallSettings:
			a.InstallSettings++
			a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Finished: true})
		case driver.ItemLookUp:
			a.LookUps = append(a.LookUps, LookUp{Text: it.Value, At: it.Frame})
		case driver.ItemRequestReview:
			a.ReviewRequests++
		case driver.ItemCapture:
			if a.target == nil {
				if a.CaptureSurface != nil {
					var target *View
					if it.ID != 0 {
						target = a.views[it.ID]
					}
					data, err := a.CaptureSurface(target)
					a.post(driver.CaptureResult(it.Count, data, err))
				} else {
					a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoCapture})
				}
			}
		case driver.ItemRenderDrawing:
			if a.target == nil {
				req := it.RenderDrawing()
				if req == nil {
					a.post(driver.RenderDrawingResult(it.Count, nil, errors.New("nsgotest: no drawing")))
					break
				}
				var img *image.RGBA
				var err error
				if a.RenderDrawing != nil {
					img, err = a.RenderDrawing(req.Drawing, req.Size, req.Scale)
				} else {
					img, err = Render(req.Drawing, req.Size, req.Scale)
				}
				if errors.Is(err, ErrNoPlayer) {
					a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoDrawingRenderer})
				} else {
					a.post(driver.RenderDrawingResult(it.Count, img, err))
				}
			}
		case driver.ItemShare:
			a.Shares = append(a.Shares, Share{Files: slices.Clone(it.Share().Files), Text: it.Share().Text, From: it.Share().From})
			a.post(driver.Event{Kind: driver.EventFiles, Count: it.Count, Finished: true})
		case driver.ItemCursorPoint:
			a.post(driver.Event{Kind: driver.EventCursorPoint, Count: it.Count})
		case driver.ItemIdleTime:
			d, ok := a.idleTime()
			a.post(driver.Event{Kind: driver.EventIdleTime, Count: it.Count, Duration: d, Finished: ok})
		case driver.ItemWatchPointer:
			if a.owner != nil {
				a.owner.watchingPointer = it.On
			} else {
				a.watchingPointer = it.On
			}
		case driver.ItemAppearance:
			a.Appearance = it.Appearance
		case driver.ItemQuit:
			a.Quits++
			if it.On {
				a.Restarts++
			}
		case driver.ItemQuitResponse:
			// OnQuitRequest has accepted the request, and the platform quits.
			if it.On {
				a.Quits++
			}
		case driver.ItemPopupMenu:
			// One context menu shows at a time, whichever surface asks.
			if a.popupID != 0 {
				a.postTo(a.popupTree, driver.Event{Kind: driver.EventMenuClosed, Count: a.popupID})
			}
			a.popupMenu, a.PopupMenu = it.Menu(), menuItems(it.Menu())
			a.PopupAt, a.popupID, a.popupTree = it.Point, it.Count, a.responseTree
			if a.target != nil {
				a.target.popup = a.target.applying
			}
		case driver.ItemTray:
			if a.trays == nil {
				a.trays = make(map[uint32]trayRecord)
			}
			tray := it.Tray()
			if tray == nil {
				break
			}
			rec, exists := a.trays[tray.ID]
			if !exists {
				a.trayOrder = append(a.trayOrder, tray.ID)
				rec.visible = true
			}
			rec.id = tray.ID
			rec.title = tray.Title
			rec.tooltip = tray.Tooltip
			rec.icon = slices.Clone(tray.Icon)
			rec.template = tray.Template
			rec.view = tray.View
			rec.removed = tray.Removed
			if tray.Removed {
				rec.visible = false
			}
			a.trays[tray.ID] = rec
		case driver.ItemTrayMenu:
			if a.popupID != 0 {
				a.postTo(a.popupTree, driver.Event{Kind: driver.EventMenuClosed, Count: a.popupID})
			}
			a.popupMenu, a.PopupMenu = it.Menu(), menuItems(it.Menu())
			a.PopupAt, a.popupID, a.popupTree = core.Point{}, it.Count, a.responseTree
			if a.target != nil {
				a.target.popup = a.target.applying
			}
		case driver.ItemDiskSpace:
			a.post(driver.DiskSpaceEvent(it.Count, a.diskSpace.Space, a.diskSpace.Err))
		case driver.ItemImageInfo:
			ev := driver.Event{Kind: driver.EventImageInfo, Count: it.Count}
			if size, ok := a.ImageSizes[it.Image().Source.URI]; ok {
				ev.Size = size
				a.touchEncodedImage(it.Image().Source)
			} else if len(it.Image().Source.Data) > 0 {
				a.touchEncodedImage(it.Image().Source)
				ev.Text = "nsgotest: no image at " + it.Image().Source.URI
			} else {
				ev.Text = "nsgotest: no image at " + it.Image().Source.URI
			}
			a.post(ev)
		case driver.ItemKeepImage:
			a.keepCanvasImage(it.Value)
		case driver.ItemReleaseImage:
			a.releaseCanvasImage(it.Value)
		case driver.ItemImageCacheLimit:
			a.setImageCacheLimit(it.Bytes)
		case driver.ItemTrimMemory:
			a.trimMemory()
		case driver.ItemKeymap:
			a.keyBindings = slices.Clone(it.Keys())
			a.keyMatcher.SetKeymap(a.keyBindings)
			a.heldKeys = it.HeldKeys
			a.heldMouse = it.HeldMouseButtons
			a.Keymap = a.Keymap[:0]
			for _, b := range it.Keys() {
				if !slices.Contains(a.Keymap, b.Key) {
					a.Keymap = append(a.Keymap, b.Key)
				}
			}
		case driver.ItemTitle:
			a.Title = it.Value
		case driver.ItemStatusBar:
			a.StatusBar = StatusBarConfig{Style: it.StatusBar().Style, Hidden: it.StatusBar().Hidden, Animated: it.StatusBar().Animated, Immersive: it.StatusBar().Immersive}
		case driver.ItemScreen:
			v.Screen = screenConfig(*it.Screen())
			v.hasScreen = true
			v.syncScreenSearch()
			screensChanged = true
		case driver.ItemModal:
			v.Modal = modalConfig(*it.Modal())
		case driver.ItemDirection:
			a.Language, a.LanguageForced = it.Language, it.Forced
		case driver.ItemMenu:
			a.setMenu(a.responseTree, it.Menu())
		case driver.ItemDockMenu:
			// The app has one, whichever surface set it last.
			a.dockMenu, a.DockMenu, a.dockTree = it.Menu(), menuItems(it.Menu()), a.responseTree
		case driver.ItemWindow:
			if it.Window().Action == driver.WindowSetBackground {
				// The core's, not the app's: what the default title bar shows.
				a.WindowBackground = it.Window().Color
				break
			}
			a.Window = append(a.Window, windowRequest(it.Window()))
		case driver.ItemOpenSurface:
			a.Opened = append(a.Opened, surfaceRecord(it.Surface()))
			if it.Surface().Kind == driver.SurfaceOverlay {
				a.openOverlay(it.Surface())
			}
			if it.Surface().Kind == driver.SurfacePanel {
				if a.panels == nil {
					a.panels = map[uint32]*panelModel{}
				}
				a.panels[it.Surface().ID] = &panelModel{size: driver.Size{Width: it.Surface().Width, Height: it.Surface().Height}}
			}
			if it.Surface().Transparent && (it.Surface().Kind == driver.SurfaceWindow || it.Surface().Kind == driver.SurfacePanel) {
				if a.clear == nil {
					a.clear = map[uint32]bool{}
				}
				a.clear[it.Surface().ID] = true
			}
		case driver.ItemOverlayPermission:
			if it.On && a.OverlayPermission != core.OverlayGranted && a.OverlayPermission != core.OverlayUnavailable {
				a.OverlaySettings++
				a.OverlayPermission = a.OverlayAnswer
			}
			a.post(driver.Event{Kind: driver.EventOverlayPermission, Count: it.Count, Index: int(a.OverlayPermission)})
		case driver.ItemWebCookies:
			a.webCookies(it.Count, it.Cookies())
		case driver.ItemAnnounce:
			a.Announced = append(a.Announced, it.Value)
		case driver.ItemInputSource:
			if it.Value != "" {
				a.inputSourceWas, a.InputSource = a.InputSource, it.Value
			} else {
				a.InputSource = a.inputSourceWas
			}
		case driver.ItemSensor:
			a.sensor(it.Count, *it.Sensor())
		case driver.ItemDiscovery:
			a.discover(it)
		case driver.ItemSpeech:
			a.speech(it.Count, *it.Speech())
		case driver.ItemAuthSession:
			a.authSession(it.Count, *it.Auth())
		case driver.ItemNowPlaying:
			a.nowPlaying, a.mediaTree, a.mediaRevision = it.NowPlaying(), a.responseTree, it.Count
		case driver.ItemAudio:
			a.audio(it.Count, *it.Audio())
		case driver.ItemSpeak:
			a.speak(it.Count, *it.Speak())
		case driver.ItemAlert:
			a.alerts = append(a.alerts, *it.Alert())
			var shown uint64
			if len(a.reported) > 0 {
				shown, a.reported = a.reported[0], a.reported[1:]
			} else {
				shown = alertCount.Add(1)
			}
			a.alertsShown = append(a.alertsShown, shown)
			if a.target == nil {
				a.alertTrees = append(a.alertTrees, a.responseTree)
			}
		case driver.ItemBlockNative:
			// The touch responder keeps native drags from starting.
			a.blocked = it.ID != 0
		case driver.ItemBackUnhandled:
			a.BackUnhandled++
		case driver.ItemDismissKeyboard:
			for _, o := range a.views {
				a.setFocus(o, false)
			}
		}
	}
	if a.target == nil && a.env != nil && (a.env.OS == driver.OSIOS || a.env.OS == driver.OSAndroid) {
		for _, v := range a.views {
			if v.Focused && v.Kind != KindInput && !a.canFocus(v) {
				a.setFocus(v, false)
			}
		}
	}
	a.syncGPUViews(gpuConfigured, resized)
	// When content shrinks or the viewport grows, pull an offset past the new end back after the batch's scroll commands keep the visible content in place.
	for _, v := range resized {
		if a.views[v.ID] != v {
			continue
		}
		if v.Kind == KindInput {
			a.syncInputContent(v)
			if !v.Input.Multiline {
				v.Offset = driver.Point{}
				continue
			}
		} else if v.Kind != KindScroll || v.Scroll.Zooms() {
			continue
		}
		end := v.clamp(v.Offset)
		if at := (driver.Point{X: min(v.Offset.X, end.X), Y: min(v.Offset.Y, end.Y)}); at != v.Offset {
			v.Offset = at
			a.anim.Scroll(v.ID, at)
			ev := driver.Event{Kind: driver.EventScroll, ID: v.ID, Point: at, Count: v.Applied}
			if v.Kind == KindInput {
				ev.Size = v.Content
			}
			a.post(ev)
		}
	}
	for _, v := range modalInserted {
		if a.views[v.ID] == v {
			a.presentModal(v)
		}
	}
	if screensChanged {
		a.reportScreenInsets()
	}
}

// presentModal reports EventModalShown once modal v's entrance animation ends, or at once when it has none.
func (a *App) presentModal(v *View) {
	if a.target != nil {
		return
	}
	anim := v.Modal.Animation
	if anim == driver.ModalSlide && a.env != nil && a.env.ReduceMotion {
		anim = driver.ModalFade
	}
	d := anim.Duration()
	if d <= 0 {
		a.post(driver.Event{Kind: driver.EventModalShown, ID: v.ID})
		return
	}
	if a.presenting == nil {
		a.presenting = map[driver.NodeID]*modalWait{}
	}
	id := v.ID
	tree := a.responseTree
	var w *modalWait
	w = &modalWait{}
	a.presenting[id] = w
	w.stop = a.Clock.AfterFunc(d, func() {
		if a.presenting[id] == w {
			delete(a.presenting, id)
		}
		if a.views[id] == v && !v.modalDismissed {
			a.postTo(tree, driver.Event{Kind: driver.EventModalShown, ID: id})
		}
	})
}

func (a *App) cancelModalPresent(id driver.NodeID) {
	if w, ok := a.presenting[id]; ok {
		delete(a.presenting, id)
		if w.stop != nil {
			w.stop()
		}
	}
}

// reportScreenInsets reports EventScreenInsets for each visible screen whose effective insets changed, measured from its bounds in its host and header.
func (a *App) reportScreenInsets() {
	if a.target != nil {
		return
	}
	root := a.views[a.rootID]
	if root == nil {
		return
	}
	var rootSafe driver.Edges
	if a.env != nil {
		rootSafe = a.env.SafeArea
	}
	for _, v := range a.views {
		if v == nil || !v.hasScreen || v.Style.Hidden || v.Frame.Size.Width <= 0 || v.Frame.Size.Height <= 0 {
			continue
		}
		in := screenInsetsOf(v, root, rootSafe)
		if v.screenInsets != nil && *v.screenInsets == in {
			continue
		}
		cp := in
		v.screenInsets = &cp
		a.post(driver.Event{Kind: driver.EventScreenInsets, ID: v.ID, Insets: in})
	}
}

func screenInsetsOf(v, root *View, rootSafe driver.Edges) driver.Edges {
	var ox, oy driver.Points
	host := root
	hostSafe := rootSafe
	for p := v; p != nil && p != root; p = p.Parent {
		if p != v && p.Kind == KindModal && p.modalInsets != nil {
			host = p
			hostSafe = *p.modalInsets
			break
		}
		ox += p.Frame.Origin.X
		oy += p.Frame.Origin.Y
	}
	hw, hh := host.Frame.Size.Width, host.Frame.Size.Height
	w, h := v.Frame.Size.Width, v.Frame.Size.Height
	in := driver.Edges{
		Top:    max(0, hostSafe.Top-oy),
		Left:   max(0, hostSafe.Left-ox),
		Right:  max(0, hostSafe.Right-max(0, hw-(ox+w))),
		Bottom: max(0, hostSafe.Bottom-max(0, hh-(oy+h))),
	}
	if !v.Screen.HeaderHidden {
		if v.Screen.HeaderTransparent {
			in.Top = v.Screen.HeaderHeight
		} else {
			in.Top = 0
		}
	}
	return in
}

// syncInputContent measures a multiline input's wrapped text height to match core's scrollable content size relative to v.Frame.Size.
func (a *App) syncInputContent(v *View) {
	if v == nil || v.Kind != KindInput {
		return
	}
	if !v.Input.Multiline || v.Text == "" {
		v.Content = v.Frame.Size
		return
	}
	var te driver.TextEngine = core.ApproxTextEngine{}
	if a.textEngine != nil {
		te = a.textEngine
	}
	text := v.Text
	if strings.HasSuffix(text, "\n") {
		text += "\u200b"
	}
	p := te.Prepare(&driver.AttributedText{Text: text, Style: v.Input.Style})
	h := p.Measure(max(v.Input.Content.Size.Width, 0)).Height
	p.Release()
	ratio := float32(1)
	if a.env != nil && a.env.PixelRatio > 0 {
		ratio = a.env.PixelRatio
	}
	up := max(float32(math.Ceil(float64(float32(h)*ratio-1e-3))), 0) / ratio
	if up < float32(h) {
		up += 1 / ratio
	}
	overflow := max(driver.Points(up)-v.Input.Content.Size.Height, 0)
	v.Content = driver.Size{Width: v.Frame.Size.Width, Height: v.Frame.Size.Height + overflow}
}

// canFocus follows the platform's imperative focus contract. A command to a plain view, a hidden stop or a view below a modal changes nothing.
func (a *App) canFocus(v *View) bool {
	if v == nil || v.disabled(nil) {
		return false
	}
	if v.Kind != KindInput && (a.env == nil || !a.env.FocusesViews() || !v.Props.FocusStop(v.Events)) {
		return false
	}
	for p := v; p != nil; p = p.Parent {
		if p.Style.Hidden {
			return false
		}
		if p.ID == a.rootID {
			shown := a.shown()
			for _, s := range slices.Backward(shown) {
				if s.Kind == KindModal {
					return v.within(s) || v.upTo(func(u *View) bool { return u.Props.Topmost }) != nil
				}
			}
			return true
		}
	}
	return false
}

// post has ev reach the app when it next settles, as a platform's answer
// does.
// speech answers an ItemSpeech as a recognizer would: it listens once
// started, and a stop finishes with what it heard.
func (a *App) speech(id uint32, r driver.SpeechRequest) {
	report := func(e driver.SpeechEvent) { a.post(driver.Event{Kind: driver.EventSpeech, Count: id, Data: &e}) }
	switch r.Command {
	case driver.SpeechStart:
		a.Speech, a.speechID, a.speechText = &SpeechSession{Lang: r.Lang, Interim: r.Interim}, id, ""
		report(driver.SpeechEvent{Phase: driver.SpeechStarted})
	case driver.SpeechStop:
		if a.speechID == id {
			a.Speech = nil
			report(driver.SpeechEvent{Phase: driver.SpeechResult, Text: a.speechText, Final: true})
			report(driver.SpeechEvent{Phase: driver.SpeechEnded, Text: a.speechText})
		}
	case driver.SpeechAbort:
		if a.speechID == id {
			a.Speech = nil
		}
	}
}

// authSession answers an ItemAuthSession as a platform with the system's session and a loopback server would: a start reports the redirect, an open asks AuthAnswer.
func (a *App) authSession(id uint32, r driver.AuthRequest) {
	report := func(e driver.AuthEvent) { a.post(driver.Event{Kind: driver.EventAuthSession, Count: id, Data: &e}) }
	var s *AuthSession
	for _, o := range a.AuthSessions {
		if o.id == id {
			s = o
		}
	}
	switch r.Command {
	case driver.AuthStart:
		s = &AuthSession{id: id, Ephemeral: r.Ephemeral, scheme: r.Scheme != "", Redirect: AuthLoopback + r.Path}
		if s.scheme {
			s.Redirect = driver.AuthRedirectURI(r)
		}
		a.AuthSessions = append(a.AuthSessions, s)
		report(driver.AuthEvent{Phase: driver.AuthRedirect, Redirect: s.Redirect})
	case driver.AuthOpen:
		if s == nil {
			return
		}
		s.URL = r.URL
		if a.AuthAnswer == nil {
			return
		}
		callback, err := a.AuthAnswer(*s)
		var code core.AuthError
		switch {
		case errors.As(err, &code) && err == error(code):
			report(driver.AuthEvent{Phase: driver.AuthEnded, Error: string(code)})
		case errors.As(err, &code):
			report(driver.AuthEvent{Phase: driver.AuthEnded, Error: string(code), Message: err.Error()})
		case err != nil:
			report(driver.AuthEvent{Phase: driver.AuthEnded, Error: driver.AuthFailed, Message: err.Error()})
		case callback != "":
			report(driver.AuthEvent{Phase: driver.AuthEnded, Callback: callback})
		}
	case driver.AuthCancel:
		if s != nil {
			s.Cancelled = true
		}
	}
}

// signInWithApple records an ItemSignInWithApple and answers it as AppleSignIn says, cancelled without it.
func (a *App) signInWithApple(it *driver.MountItem) {
	r := AppleSignInRequest{FullName: it.AppleSignIn().FullName, Email: it.AppleSignIn().Email, Nonce: it.AppleSignIn().Nonce}
	a.AppleSignIns = append(a.AppleSignIns, r)
	ev := driver.Event{Kind: driver.EventSignInWithApple, Count: it.Count, Text: driver.AppleSignInCancelled}
	if a.AppleSignIn != nil {
		c, err := a.AppleSignIn(r)
		var code core.AppleSignInError
		switch {
		case err == nil:
			cred := driver.AppleCredential(c)
			ev.Text, ev.Data = "", &cred
		case errors.As(err, &code):
			ev.Text = string(code)
		default:
			ev.Text = driver.AppleSignInFailed
		}
	}
	a.post(ev)
}

// webCookies answers an ItemWebCookies as a platform with a web view cookie store does: it sets cookies in WebCookies (or WebDataStores[r.DataStore]), lists those of them the filter picks and that have not expired at the clock's wall time, clears the store, or deletes a named store.
func (a *App) webCookies(id uint32, r *driver.WebCookiesRequest) {
	if (r.DataStore != "" || r.Op == driver.WebCookiesDelete) &&
		a.env != nil && (!a.env.HasWebView || (!a.env.HasIsolatedWebDataStore && !a.env.WebViewCapabilities.IsolatedDataStore)) {
		a.post(driver.Event{Kind: driver.EventWebCookies, Count: id, Text: driver.NoWebDataStore})
		return
	}
	switch r.Op {
	case driver.WebCookiesList:
		var stored []core.WebCookie
		if r.DataStore == "" {
			stored = a.WebCookies
		} else {
			stored = a.WebDataStores[r.DataStore]
		}
		a.post(driver.Event{Kind: driver.EventWebCookies, Count: id, Data: driver.FilterWebCookies(stored, r.Filter, a.Clock.WallTime())})
	case driver.WebCookiesClear:
		if r.DataStore == "" {
			a.WebCookies = nil
			a.WebsiteDataClears++
		} else if a.WebDataStores != nil {
			a.WebDataStores[r.DataStore] = nil
		}
		a.post(driver.Event{Kind: driver.EventWebCookies, Count: id})
	case driver.WebCookiesDelete:
		if r.DataStore == "" {
			a.post(driver.Event{Kind: driver.EventWebCookies, Count: id, Text: "nsgo: cannot delete the default web view data store"})
			return
		}
		delete(a.WebDataStores, r.DataStore)
		a.DeletedWebDataStores = append(a.DeletedWebDataStores, r.DataStore)
		a.post(driver.Event{Kind: driver.EventWebCookies, Count: id})
	default:
		a.setWebCookies(id, r.DataStore, r.Cookies)
	}
}

// setWebCookies answers an ItemWebCookies as a platform with a web view cookie store does, keeping the cookies in WebCookies (or WebDataStores[dataStore]) unless SetWebCookies refuses them.
func (a *App) setWebCookies(id uint32, dataStore string, cookies []core.WebCookie) {
	ev := driver.Event{Kind: driver.EventWebCookies, Count: id}
	if a.SetWebCookies != nil {
		if err := a.SetWebCookies(slices.Clone(cookies)); err != nil {
			ev.Text = err.Error()
			a.post(ev)
			return
		}
	}
	now := a.Clock.WallTime()
	var target *[]core.WebCookie
	if dataStore == "" {
		target = &a.WebCookies
	} else {
		if a.WebDataStores == nil {
			a.WebDataStores = map[string][]core.WebCookie{}
		}
		list := a.WebDataStores[dataStore]
		target = &list
	}
	for _, c := range cookies {
		// The store keeps a cookie without a path at "/", as the platforms list it.
		c.Path = c.CookiePath()
		*target = slices.DeleteFunc(*target, func(o core.WebCookie) bool {
			return o.Name == c.Name && strings.EqualFold(o.Domain, c.Domain) && o.CookiePath() == c.CookiePath()
		})
		if c.Expires.IsZero() || c.Expires.After(now) {
			*target = append(*target, c)
		}
	}
	if dataStore != "" {
		a.WebDataStores[dataStore] = *target
	}
	a.post(ev)
}

func permissionToNotification(s core.PermissionStatus) core.NotificationPermission {
	switch s {
	case core.PermissionNotAsked:
		return core.NotificationsNotAsked
	case core.PermissionGranted, core.PermissionLimited, core.PermissionNotGated:
		return core.NotificationsGranted
	case core.PermissionDenied:
		return core.NotificationsDenied
	}
	return core.NotificationsUnavailable
}

func notificationToPermission(p core.NotificationPermission) core.PermissionStatus {
	switch p {
	case core.NotificationsNotAsked:
		return core.PermissionNotAsked
	case core.NotificationsGranted:
		return core.PermissionGranted
	case core.NotificationsDenied:
		return core.PermissionDenied
	}
	return core.PermissionUnavailable
}

func (a *App) notificationPermission() core.NotificationPermission {
	if a.NotificationPermission != core.NotificationsNotAsked {
		return a.NotificationPermission
	}
	if s, ok := a.Permissions[core.PermissionNotifications]; ok && s != core.PermissionNotAsked {
		return permissionToNotification(s)
	}
	return core.NotificationsNotAsked
}

// permission answers an ItemPermission from Permissions, as a platform whose system keeps every permission does.
func (a *App) permission(it *driver.MountItem) {
	answer, _ := a.answerer(it.Count)
	r := it.Permission()
	p := core.Permission(r.Name)
	if p == core.PermissionNotifications && a.Permissions[p] == core.PermissionNotAsked && a.NotificationPermission != core.NotificationsNotAsked {
		a.Permissions[p] = notificationToPermission(a.NotificationPermission)
	}
	switch r.Command {
	case driver.PermissionCheck:
	case driver.PermissionAsk:
		if a.Permissions[p] == core.PermissionNotAsked {
			a.Permissions[p] = cmp.Or(a.PermissionAnswers[p], core.PermissionGranted)
		}
	case driver.PermissionOpenSettings:
		a.PermissionSettings = append(a.PermissionSettings, p)
		answer(driver.Event{Kind: driver.EventPermission, Count: it.Count, Finished: true})
		return
	case driver.PermissionGuide:
		// One guide shows at a time, and none for what the app has.
		a.endGuide()
		a.guideAnswer = answer
		if !a.Permissions[p].Allowed() {
			a.Guide, a.guideID = p, it.Count
			return
		}
	case driver.PermissionStopGuide:
		if it.Count == a.guideID {
			a.endGuide()
		}
		return
	}
	answer(driver.Event{Kind: driver.EventPermission, Count: it.Count, Index: int(a.Permissions[p])})
}

// answerer returns how the model answers the request numbered id of the batch it applies: headless to the surface that asked, and on a target through that surface's engine when the test took the request in the platform's place (target.take), which taken reports, else not at all, as the platform answers it.
func (a *App) answerer(id uint32) (answer func(driver.Event), taken bool) {
	if a.target == nil {
		tree := a.responseTree
		return func(ev driver.Event) { a.postTo(tree, ev) }, false
	}
	if dispatch := a.target.root().claim(id); dispatch != nil {
		return dispatch, true
	}
	return func(driver.Event) {}, false
}

// endGuide ends the guide showing, answering its request with its permission's status.
func (a *App) endGuide() {
	if a.Guide == "" {
		return
	}
	a.guideAnswer(driver.Event{Kind: driver.EventPermission, Count: a.guideID, Index: int(a.Permissions[a.Guide])})
	a.Guide, a.guideID = "", 0
	a.guideAnswer = nil
}

// GrantPermission has the user turn p on in the system's settings, which ends a guide of p, and settles.
func (a *App) GrantPermission(p core.Permission) {
	a.t.Helper()
	a.Permissions[p] = core.PermissionGranted
	if a.granted == nil {
		a.granted = map[core.Permission]bool{}
	}
	a.granted[p] = true
	if p == core.PermissionNotifications {
		a.NotificationPermission = core.NotificationsGranted
	}
	if a.Guide == p {
		a.endGuide()
	}
	a.Settle()
}

// CloseGuide has the user close the guide's panel or the system's settings, which ends the guide, and settles.
func (a *App) CloseGuide() {
	a.t.Helper()
	if a.Guide == "" {
		a.t.Fatal("nsgotest: no permission guide shows")
	}
	a.endGuide()
	a.Settle()
}

// takeNotification shows d, or keeps it pending for its At, replacing the one of its ID, shown or pending.
func (a *App) takeNotification(d driver.Notification) {
	n := core.Notification{ID: d.ID, Title: d.Title, Body: d.Body, Silent: d.Silent, Sound: core.NotificationSound(d.Sound), At: d.At, Repeat: core.NotificationRepeat(d.Repeat)}
	for _, action := range d.Actions {
		n.Actions = append(n.Actions, core.NotificationAction(action))
	}
	a.PendingNotifications = slices.DeleteFunc(a.PendingNotifications, func(o core.Notification) bool { return o.ID == n.ID })
	if n.At.IsZero() {
		a.showNotification(n)
	} else {
		a.PendingNotifications = append(a.PendingNotifications, n)
	}
}

// showNotification shows n, replacing the one of its ID.
func (a *App) showNotification(n core.Notification) {
	a.Notifications = append(slices.DeleteFunc(a.Notifications, func(o core.Notification) bool { return o.ID == n.ID }), n)
}

// showDueNotifications shows the pending notifications whose time the clock's wall time reached, in the order they come due, as the system does with the app running or not, while the permission is granted; a repeated one stays pending for its next time, its At moved on a day or a week.
func (a *App) showDueNotifications() {
	now := a.Clock.WallTime()
	for {
		i := -1
		for j, n := range a.PendingNotifications {
			if !n.At.After(now) && (i < 0 || n.At.Before(a.PendingNotifications[i].At)) {
				i = j
			}
		}
		if i < 0 {
			return
		}
		n := a.PendingNotifications[i]
		if a.NotificationPermission == core.NotificationsGranted {
			a.showNotification(n)
		}
		switch n.Repeat {
		case core.NotificationDaily:
			a.PendingNotifications[i].At = n.At.AddDate(0, 0, 1)
		case core.NotificationWeekly:
			a.PendingNotifications[i].At = n.At.AddDate(0, 0, 7)
		default:
			a.PendingNotifications = slices.Delete(a.PendingNotifications, i, i+1)
		}
	}
}

// PressNotification has the user press the notification called id,
// which goes as the system takes it away, and settles.
func (a *App) PressNotification(id string) {
	a.t.Helper()
	i := slices.IndexFunc(a.Notifications, func(n core.Notification) bool { return n.ID == id })
	if i < 0 {
		a.t.Fatalf("nsgotest: no notification %q shows", id)
	}
	a.Notifications = slices.Delete(a.Notifications, i, i+1)
	if a.target != nil {
		// The platform shows no notification the test showed in its place, nor one to press.
		if a.notificationPress != nil {
			a.notificationPress(driver.Event{Kind: driver.EventNotificationPress, Text: id})
		}
	} else {
		a.post(driver.Event{Kind: driver.EventNotificationPress, Text: id})
	}
	a.Settle()
}

// ChooseNotificationAction has the user choose the action called action of the notification called id, typing text into it when it is a reply action, which closes the notification, and settles.
func (a *App) ChooseNotificationAction(id, action, text string) {
	a.t.Helper()
	i := slices.IndexFunc(a.Notifications, func(n core.Notification) bool { return n.ID == id })
	if i < 0 {
		a.t.Fatalf("nsgotest: no notification %q shows", id)
	}
	j := slices.IndexFunc(a.Notifications[i].Actions, func(o core.NotificationAction) bool { return o.ID == action })
	if j < 0 {
		a.t.Fatalf("nsgotest: notification %q has no action %q", id, action)
	}
	if text != "" && !a.Notifications[i].Actions[j].Reply {
		a.t.Fatalf("nsgotest: action %q of notification %q takes no reply", action, id)
	}
	a.Notifications = slices.Delete(a.Notifications, i, i+1)
	ev := driver.Event{Kind: driver.EventNotificationPress, Text: id, Data: &driver.NotificationResponse{ActionID: action, Text: text}}
	if a.target != nil {
		// The platform shows no notification the test showed in its place, nor one to act on.
		if a.notificationPress != nil {
			a.notificationPress(ev)
		}
	} else {
		a.post(ev)
	}
	a.Settle()
}

// HearSpeech has the recognizer of the session running hear text, the
// whole transcript so far, final once it will not change it, and settles.
func (a *App) HearSpeech(text string, final bool) {
	a.t.Helper()
	if a.Speech == nil {
		a.t.Fatal("nsgotest: no speech session runs")
	}
	a.speechText = text
	if final || a.Speech.Interim {
		a.post(driver.Event{Kind: driver.EventSpeech, Count: a.speechID,
			Data: &driver.SpeechEvent{Phase: driver.SpeechResult, Text: text, Final: final}})
	}
	a.Settle()
}

// EndSpeech ends the session running with what it heard, and err, one of
// driver's Speech errors or "" for none, and settles.
func (a *App) EndSpeech(err string) {
	a.t.Helper()
	if a.Speech == nil {
		a.t.Fatal("nsgotest: no speech session runs")
	}
	a.Speech = nil
	a.post(driver.Event{Kind: driver.EventSpeech, Count: a.speechID,
		Data: &driver.SpeechEvent{Phase: driver.SpeechEnded, Text: a.speechText, Error: err}})
	a.Settle()
}

func (a *App) post(ev driver.Event) {
	a.postTo(a.responseTree, ev)
}

// postTo posts ev for tree, the surface steps act on when nil: with a desktop environment the app's own surface and each window ask the platform for their own.
func (a *App) postTo(tree *core.Tree, ev driver.Event) {
	if a.target != nil {
		// The platform answers itself.
		return
	}
	if tree == nil {
		tree = a.tree
	}
	if a.owner != nil {
		a.owner.postTo(tree, ev)
		return
	}
	a.PostTest(func() { tree.Dispatch(ev) })
}

// applyClipboard applies a request to the test's own clipboard.
func (a *App) applyClipboard(it *driver.MountItem) {
	c := driver.MemoryClipboard{
		Text: a.Clipboard, Image: a.ClipboardImage, Files: a.ClipboardFiles,
		Items: a.ClipboardItems, ChangeCount: a.ClipboardChangeCount, Sensitive: a.ClipboardSensitive,
		Written: a.clipboardWritten,
	}
	ev, answer, _ := c.Take(it)
	a.Clipboard, a.ClipboardImage, a.ClipboardFiles = c.Text, c.Image, c.Files
	a.ClipboardItems, a.ClipboardChangeCount, a.ClipboardSensitive = c.Items, c.ChangeCount, c.Sensitive
	a.clipboardWritten = c.Written
	if answer {
		a.post(ev)
	}
}

// copyAsUser applies a copy the user made, as a step's mod+c does, which a platform does not take for the app's own write: an expiry of the app's leaves it.
func (a *App) copyAsUser(it *driver.MountItem) {
	a.applyClipboard(it)
	a.clipboardWritten = 0
}

// commitComposingOnEnd ends an active headless IME composition on v,
// committing the composed text while v is editable and reporting OnChange
// before OnCompositionChange{Composing:false}, matching native platforms.
func (a *App) commitComposingOnEnd(v *View) {
	if a.target != nil || v == nil || v.Composing == "" {
		return
	}
	text := v.Composing
	v.Composing = ""
	if v.Kind == KindInput && !v.Input.Disabled && !v.Input.Readonly {
		left, right := v.selected()
		if add, ok := driver.LimitEdit(v.Text, driver.UTF16Len(v.Text[left:right]), text, v.Input.MaxLength); ok && add != "" {
			next := v.Text[:left] + add + v.Text[right:]
			caret := driver.UTF16Len(v.Text[:left] + add)
			v.Text = next
			v.Selection = driver.TextRange{Start: caret, End: caret}
			a.edits[v.ID]++
			count := a.edits[v.ID]
			a.post(driver.Event{Kind: driver.EventChangeText, ID: v.ID, Text: next, Count: count})
			if v.Events.Has(driver.EventSelectionChange) {
				a.post(driver.Event{Kind: driver.EventSelectionChange, ID: v.ID, Index: caret, Count: uint32(caret)})
			}
			a.syncInputContent(v)
		}
	}
	if v.Events.Has(driver.EventCompositionChange) {
		a.post(driver.Event{Kind: driver.EventCompositionChange, ID: v.ID, Finished: true})
	}
	if it := v.held; it != nil {
		v.held = nil
		if a.edits[v.ID] <= it.Count {
			v.setValue(it.Value)
			a.syncInputContent(v)
		}
	}
}

// setFocus moves focus to or from v and, as a platform does, reports the
// change to the app.
func (a *App) setFocus(v *View, on bool) {
	if v.Focused == on {
		return
	}
	if v.searchScreenID != 0 {
		v.Focused = on
		a.keyMatcher.Reset()
		return
	}
	if !on {
		a.commitComposingOnEnd(v)
	}
	v.Focused = on
	a.keyMatcher.Reset()
	if !on && a.EditMenu != nil && a.EditMenu.Input == v {
		a.EditMenu = nil
	}
	kind := driver.EventBlur
	if on {
		kind = driver.EventFocus
	}
	a.post(driver.Event{Kind: kind, ID: v.ID})
}

// syncScreenSearch keeps screen v's synthetic native header search views aligned with v.Screen.Search.
func (v *View) syncScreenSearch() {
	sc := v.Screen.Search
	if sc == nil || v.Screen.HeaderHidden {
		v.searchField = nil
		v.searchCancel = nil
		v.searchScopes = nil
		return
	}
	label := sc.Placeholder
	if label == "" {
		label = "Search"
	}
	if v.searchField == nil {
		v.searchField = &View{
			Kind:           KindInput,
			Frame:          driver.Bounds{Size: driver.Size{Width: 200, Height: 36}},
			searchScreenID: v.ID,
		}
	}
	v.searchField.Props = ViewProps{
		Role:      core.RoleSearchField,
		Label:     label,
		TestID:    sc.TestID,
		Focusable: true,
	}
	v.searchField.Input = InputConfig{
		Placeholder: sc.Placeholder,
	}
	if v.searchField.Text != sc.Text {
		v.searchField.Text = sc.Text
		n := driver.UTF16Len(sc.Text)
		v.searchField.Selection = driver.TextRange{Start: n, End: n}
	}
	if v.searchCancel == nil {
		v.searchCancel = &View{
			Kind:           KindView,
			Props:          ViewProps{Role: core.RoleButton, Label: "Cancel"},
			Events:         1 << driver.EventPress,
			Frame:          driver.Bounds{Origin: driver.Point{X: 204}, Size: driver.Size{Width: 60, Height: 36}},
			searchScreenID: v.ID,
			searchAction:   driver.ScreenSearchCancel,
		}
	}
	if len(sc.Scopes) == 0 {
		v.searchScopes = nil
	} else {
		scopes := make([]*View, len(sc.Scopes))
		for i, title := range sc.Scopes {
			scopes[i] = &View{
				Kind: KindView,
				Props: ViewProps{
					Role:     core.RoleTab,
					Label:    title,
					Selected: i == sc.SelectedScope,
				},
				Events:         1 << driver.EventPress,
				Frame:          driver.Bounds{Origin: driver.Point{X: driver.Points(i * 80), Y: 40}, Size: driver.Size{Width: 76, Height: 28}},
				searchScreenID: v.ID,
				searchAction:   driver.ScreenSearchScope,
				searchScopeIdx: i,
			}
		}
		v.searchScopes = scopes
	}
}

func (v *View) detach() {
	if p := v.Parent; p != nil {
		for i, c := range p.Children {
			if c == v {
				p.Children = append(p.Children[:i], p.Children[i+1:]...)
				break
			}
		}
		v.Parent = nil
	}
}

// Dump returns the visible views as an indented outline, for failure
// messages and golden files.
func (a *App) Dump() string {
	var b strings.Builder
	var walk func(*View, int)
	walk = func(v *View, depth int) {
		if v.Style.Hidden {
			return
		}
		f := v.Frame
		fmt.Fprintf(&b, "%s%s %g,%g %gx%g", strings.Repeat("  ", depth), v.Kind,
			f.Origin.X, f.Origin.Y, f.Size.Width, f.Size.Height)
		if r := roleName(v.Props.Role); r != "" && r != "text" && r != "textbox" {
			fmt.Fprintf(&b, " role=%s", r)
		}
		if v.Props.TestID != "" {
			fmt.Fprintf(&b, " id=%s", v.Props.TestID)
		}
		if v.Kind == KindText || v.Kind == KindInput {
			fmt.Fprintf(&b, " %q", v.Text)
		}
		b.WriteByte('\n')
		for _, c := range v.Children {
			walk(c, depth+1)
		}
	}
	if r := a.views[a.rootID]; r != nil {
		walk(r, 0)
	}
	return b.String()
}

// center returns the middle of v in its own and in surface points.
func (v *View) center() (local, page driver.Point) {
	local = driver.Point{X: v.Frame.Size.Width / 2, Y: v.Frame.Size.Height / 2}
	return local, v.pagePoint(local)
}

// pointerMatrix is the transform the model draws, including animated bindings and the parent's perspective, in the view's own coordinates.
func (v *View) pointerMatrix() driver.Matrix3D {
	s := v.Animated.Apply(v.Style)
	m := s.Matrix(v.Frame.Size)
	if p := v.Parent; p != nil {
		ps := p.Animated.Apply(p.Style)
		z := p.contentScale()
		at := driver.Point{X: v.Frame.Origin.X*z - p.Offset.X, Y: v.Frame.Origin.Y*z - p.Offset.Y}
		perspective := driver.ChildPerspective(ps.ChildPerspective, p.Frame.Size, at)
		if z != 1 && ps.ChildPerspective > 0 {
			// Parent perspective is in viewport points, after content zoom.
			scale, inverse := driver.Identity3D, driver.Identity3D
			scale[0], scale[5] = float64(z), float64(z)
			inverse[0], inverse[5] = 1/float64(z), 1/float64(z)
			perspective = inverse.Mul(perspective).Mul(scale)
		}
		m = perspective.Mul(m)
	}
	return m
}

func (v *View) pagePoint(p driver.Point) driver.Point {
	x, y := v.pageMatrix().Apply(float64(p.X), float64(p.Y))
	return driver.Point{X: driver.Points(x), Y: driver.Points(y)}
}

func (v *View) localPoint(p driver.Point) driver.Point {
	if parent := v.Parent; parent != nil {
		p = parent.localPoint(p)
		p = parent.intoContent(p)
	}
	local, ok := driver.IntoView(v.Frame, v.pointerMatrix(), p)
	if !ok {
		return driver.Point{X: driver.Points(math.Inf(1)), Y: driver.Points(math.Inf(1))}
	}
	return local
}

// TabBadge returns the badge of a tab in a native tab bar, by index. An absent tab or badge returns the zero value.
func (v *View) TabBadge(index int) core.TabBadge {
	badges, _ := v.NativeProps["badges"].(driver.TabBadges)
	if index < 0 || index >= len(badges.Items) {
		return core.TabBadge{}
	}
	return badges.Items[index]
}

// Bounds is v's layout frame in surface points, as its ancestors and their scroll offsets place it, before transforms: what Ref.Bounds reports.
func (v *View) Bounds() core.Bounds { return v.surfaceFrame() }

// WindowFrame returns v's bounding frame in window points, accounting for
// ancestor frames, scroll offsets, scroll content zoom, and style and
// animated transforms.
func (v *View) WindowFrame() core.Bounds {
	m := v.pageMatrix()
	w, h := float64(v.Frame.Size.Width), float64(v.Frame.Size.Height)
	x0, y0 := m.Apply(0, 0)
	minX, maxX := x0, x0
	minY, maxY := y0, y0
	for _, c := range [3][2]float64{{w, 0}, {0, h}, {w, h}} {
		x, y := m.Apply(c[0], c[1])
		minX, maxX = min(minX, x), max(maxX, x)
		minY, maxY = min(minY, y), max(maxY, y)
	}
	return core.Bounds{
		Origin: core.Point{X: core.Points(minX), Y: core.Points(minY)},
		Size:   core.Size{Width: core.Points(maxX - minX), Height: core.Points(maxY - minY)},
	}
}

// localBoundsIn returns v's bounding frame in ancestor's local viewport
// coordinates, accounting for intermediate frames, scroll offsets, scroll
// content zoom, and transforms.
func (v *View) localBoundsIn(ancestor *View) driver.Bounds {
	w, h := v.Frame.Size.Width, v.Frame.Size.Height
	p0 := ancestor.localPoint(v.pagePoint(driver.Point{}))
	minX, maxX := p0.X, p0.X
	minY, maxY := p0.Y, p0.Y
	for _, c := range [3]driver.Point{{X: w}, {Y: h}, {X: w, Y: h}} {
		p := ancestor.localPoint(v.pagePoint(c))
		minX, maxX = min(minX, p.X), max(maxX, p.X)
		minY, maxY = min(minY, p.Y), max(maxY, p.Y)
	}
	return driver.Bounds{
		Origin: driver.Point{X: minX, Y: minY},
		Size:   driver.Size{Width: maxX - minX, Height: maxY - minY},
	}
}

// surfaceFrame is v's frame in surface points, as its ancestors and their
// scroll offsets place it; a modal's views are placed over the window.
func (v *View) surfaceFrame() driver.Bounds {
	b := v.Frame
	for p := v.Parent; p != nil; p = p.Parent {
		b.Origin.X += p.Frame.Origin.X - p.Offset.X
		b.Origin.Y += p.Frame.Origin.Y - p.Offset.Y
	}
	return b
}

// within reports whether v is o or inside it.
func (v *View) within(o *View) bool {
	for p := v; p != nil; p = p.Parent {
		if p == o {
			return true
		}
	}
	return false
}

// contentScale maps scroll content points to viewport points. Unset scales and views other than scroll views keep their layout coordinates.
func (v *View) contentScale() driver.Points {
	if v.Kind == KindScroll && v.ZoomScale > 0 {
		return driver.Points(v.ZoomScale)
	}
	return 1
}

func (v *View) intoContent(p driver.Point) driver.Point {
	z := v.contentScale()
	return driver.Point{X: (p.X + v.Offset.X) / z, Y: (p.Y + v.Offset.Y) / z}
}

func (v *View) contentMatrix() driver.Matrix3D {
	m := driver.Identity3D
	m[0], m[5] = float64(v.contentScale()), float64(v.contentScale())
	m[12], m[13] = -float64(v.Offset.X), -float64(v.Offset.Y)
	return m
}

// zoomedFrame is the viewport geometry for revealing a view, including ancestor content zoom while leaving style transforms aside. Bounds keeps the layout geometry Ref.Bounds reports.
func (v *View) zoomedFrame() driver.Bounds {
	b := v.Frame
	for p := v.Parent; p != nil; p = p.Parent {
		z := p.contentScale()
		b.Origin.X = b.Origin.X*z + p.Frame.Origin.X - p.Offset.X
		b.Origin.Y = b.Origin.Y*z + p.Frame.Origin.Y - p.Offset.Y
		b.Size.Width *= z
		b.Size.Height *= z
	}
	return b
}

func (v *View) pageMatrix() driver.Matrix3D {
	m := driver.Translate3D(float64(v.Frame.Origin.X), float64(v.Frame.Origin.Y), 0).Mul(v.pointerMatrix())
	if parent := v.Parent; parent != nil {
		m = parent.pageMatrix().Mul(parent.contentMatrix()).Mul(m)
	}
	return m
}

func (a *App) configurePiP(v *View) {
	v.PiPState = core.PictureInPictureState{Supported: a.pipSupported, Possible: a.pipPossible}
	a.postPiP(v)
}
func (a *App) postPiP(v *View) {
	a.post(driver.Event{Kind: driver.EventNative, ID: v.ID, Text: driver.PictureInPictureEventName, Data: &driver.PictureInPictureEvent{State: v.PiPState}})
}
func (a *App) commandPiP(v *View, command uint32) {
	switch command {
	case driver.PictureInPictureStart:
		if v.PiPState.Active {
			return
		}
		if !v.PiPState.Supported {
			a.postPiP(v)
			return
		}
		if !v.PiPState.Possible {
			v.PiPState.Error = "Picture in Picture is not possible yet"
			a.postPiP(v)
			return
		}
		v.PiPStarts++
		v.PiPState.Active = true
		v.PiPState.Error = ""
		a.postPiP(v)
	case driver.PictureInPictureStop:
		if !v.PiPState.Active {
			return
		}
		v.PiPStops++
		v.PiPState.Active = false
		a.postPiP(v)
	case driver.PictureInPictureRestored:
		v.PiPRestores++
	}
}

const maxCanvasImages = 64

type imageCacheEntry struct {
	used  uint64
	bytes int64
}

// KeptImage reports whether src is currently pinned via core.Scope.KeepImage.
func (a *App) KeptImage(src core.ImageSource) bool {
	return a.KeptImages[src.Key()] > 0
}

// ImageCached reports whether src is currently held in the model's encoded image cache (kept or within the byte budget set by SetImageCacheLimit).
func (a *App) ImageCached(src core.ImageSource) bool {
	_, ok := a.imageCache[src.Key()]
	return ok
}

// ImageCacheBytes returns the total encoded bytes currently held in the model's encoded image cache, including kept entries.
func (a *App) ImageCacheBytes() int64 {
	var total int64
	for _, e := range a.imageCache {
		total += e.bytes
	}
	return total
}

// UnkeptImageCacheBytes returns the unkept encoded bytes currently held in the model's encoded image cache.
func (a *App) UnkeptImageCacheBytes() int64 {
	var total int64
	for k, e := range a.imageCache {
		if a.KeptImages[k] == 0 {
			total += e.bytes
		}
	}
	return total
}

// CanvasImageCached reports whether src is currently held in the model's canvas image cache (kept or within the 64-source and byte LRU bounds).
func (a *App) CanvasImageCached(src core.ImageSource) bool {
	_, ok := a.canvasImages[src.Key()]
	return ok
}

// CanvasImageCacheBytes returns the total encoded bytes currently held in the model's canvas image cache, including kept entries.
func (a *App) CanvasImageCacheBytes() int64 {
	var total int64
	for _, e := range a.canvasImages {
		total += e.bytes
	}
	return total
}

func (a *App) sourceBytes(src driver.ImageSource) int64 {
	if len(src.Data) > 0 {
		return int64(len(src.Data))
	}
	if n, ok := a.ImageBytes[src.Key()]; ok && n > 0 {
		return n
	}
	if n, ok := a.ImageBytes[src.URI]; ok && n > 0 {
		return n
	}
	return 0
}

func (a *App) setImageCacheLimit(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	a.ImageCacheLimit = maxBytes
	a.evictEncodedImages()
	a.evictCanvasImages(0, a.canvasImageUse)
}

func (a *App) trimMemory() {
	maps.DeleteFunc(a.imageCache, func(k string, _ imageCacheEntry) bool {
		return a.KeptImages[k] == 0
	})
	maps.DeleteFunc(a.canvasImages, func(k string, _ imageCacheEntry) bool {
		return a.KeptImages[k] == 0
	})
}

func (a *App) keepCanvasImage(key string) {
	if key == "" {
		return
	}
	if a.KeptImages == nil {
		a.KeptImages = map[string]int{}
	}
	a.KeptImages[key]++
}

func (a *App) releaseCanvasImage(key string) {
	if key == "" {
		return
	}
	n := a.KeptImages[key]
	if n <= 0 {
		return
	}
	if n == 1 {
		delete(a.KeptImages, key)
	} else {
		a.KeptImages[key] = n - 1
	}
	a.evictEncodedImages()
	a.evictCanvasImages(0, a.canvasImageUse)
}

func (a *App) touchEncodedImage(src driver.ImageSource) {
	if src.Pixels != nil || src.Offscreen != nil || src.Empty() {
		return
	}
	key := src.Key()
	if key == "" {
		return
	}
	bytes := a.sourceBytes(src)
	a.imageUse++
	if a.imageCache == nil {
		a.imageCache = map[string]imageCacheEntry{}
	}
	kept := a.KeptImages[key] > 0
	if !kept && (a.ImageCacheLimit == 0 || bytes > a.ImageCacheLimit) {
		delete(a.imageCache, key)
		a.evictEncodedImages()
		return
	}
	a.imageCache[key] = imageCacheEntry{used: a.imageUse, bytes: bytes}
	a.evictEncodedImages()
}

func (a *App) evictEncodedImages() {
	unkeptBytes := a.UnkeptImageCacheBytes()
	for unkeptBytes > a.ImageCacheLimit || a.ImageCacheLimit == 0 {
		var oldest string
		var at uint64 = math.MaxUint64
		for k, e := range a.imageCache {
			if a.KeptImages[k] == 0 && e.used < at {
				oldest, at = k, e.used
			}
		}
		if oldest == "" {
			break
		}
		unkeptBytes -= a.imageCache[oldest].bytes
		delete(a.imageCache, oldest)
	}
}

func (a *App) touchCanvasImage(src driver.ImageSource, pass uint64) {
	if src.Pixels != nil || src.Offscreen != nil || src.Empty() {
		return
	}
	a.touchEncodedImage(src)
	key := src.Key()
	if key == "" {
		return
	}
	bytes := a.sourceBytes(src)
	a.canvasImageUse++
	if a.canvasImages == nil {
		a.canvasImages = map[string]imageCacheEntry{}
	}
	if e, ok := a.canvasImages[key]; ok {
		e.used = a.canvasImageUse
		if bytes > 0 {
			e.bytes = bytes
		}
		a.canvasImages[key] = e
		return
	}
	kept := a.KeptImages[key] > 0
	if !kept && (a.ImageCacheLimit == 0 || bytes > a.ImageCacheLimit) {
		a.evictCanvasImages(0, pass)
		return
	}
	reserve := 0
	if !kept {
		reserve = 1
	}
	a.evictCanvasImages(reserve, pass)
	a.canvasImages[key] = imageCacheEntry{used: a.canvasImageUse, bytes: bytes}
	a.evictCanvasImages(0, pass)
}

func (a *App) evictCanvasImages(reserve int, pass uint64) {
	unkept := 0
	var unkeptBytes int64
	for k, e := range a.canvasImages {
		if a.KeptImages[k] == 0 {
			unkept++
			unkeptBytes += e.bytes
		}
	}
	for unkept+reserve > maxCanvasImages || unkeptBytes > a.ImageCacheLimit || (a.ImageCacheLimit == 0 && unkept > 0) {
		var oldest string
		var at uint64 = math.MaxUint64
		for k, e := range a.canvasImages {
			if a.KeptImages[k] == 0 && e.used < at {
				oldest, at = k, e.used
			}
		}
		if at > pass {
			break
		}
		unkeptBytes -= a.canvasImages[oldest].bytes
		delete(a.canvasImages, oldest)
		unkept--
	}
}

// setValue sets field v's text as the app's value, keeping the caret at
// the end if it was there, as the platforms' fields do.
func (v *View) setValue(text string) {
	n := driver.UTF16Len(text)
	if v.Selection.End >= driver.UTF16Len(v.Text) {
		v.Selection = driver.TextRange{Start: n, End: n}
	}
	v.Selection = driver.TextRange{Start: min(v.Selection.Start, n), End: min(v.Selection.End, n)}
	v.Text = text
}

// recordPersistedDirectories keeps the folders a pick with Persist answered, by the token the app gets for each, as the platform would its grants.
func (a *App) recordPersistedDirectories(r driver.DirectoriesRequest, dirs []driver.Directory) {
	if !r.Persist {
		return
	}
	for i := range dirs {
		if dirs[i].Token == "" && dirs[i].Path != "" {
			dirs[i].Token = dirs[i].Path
		}
		if dirs[i].Token != "" {
			if a.PersistedDirectories == nil {
				a.PersistedDirectories = map[string]driver.Directory{}
			}
			a.PersistedDirectories[driver.FinishDirectory(dirs[i], r.Write).Token] = dirs[i]
		}
	}
}
