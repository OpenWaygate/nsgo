//go:build linux && !android

package linux

import (
	"math"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

type windowLimits struct {
	header, native   uintptr
	watched, maximum bool
	rewatchState     bool
}

var (
	gtkHeaderBarNew                          func() uintptr
	gtkHeaderBarSetDecorationLayout          func(uintptr, *byte)
	gtkWindowSetTitlebar                     func(uintptr, uintptr)
	gtkWidgetGetRealized                     func(uintptr) int32
	gtkWidgetUnrealize, gtkWidgetMap         func(uintptr)
	gtkWidgetActionSetEnabled                func(uintptr, *byte, int32)
	gdkSurfaceGetWidth, gdkSurfaceGetHeight  func(uintptr) int32
	gtkWindowGetModal, gtkWindowGetResizable func(uintptr) int32
	gtkWindowGetTransientFor                 func(uintptr) uintptr
	gdkToplevelGetCapabilities               func(uintptr) uint32 // GTK 4.20+, optional
	bindWindowLimits                         = sync.OnceFunc(func() {
		purego.RegisterLibFunc(&gtkHeaderBarNew, gtkLib, "gtk_header_bar_new")
		purego.RegisterLibFunc(&gtkHeaderBarSetDecorationLayout, gtkLib, "gtk_header_bar_set_decoration_layout")
		purego.RegisterLibFunc(&gtkWindowSetTitlebar, gtkLib, "gtk_window_set_titlebar")
		purego.RegisterLibFunc(&gtkWidgetGetRealized, gtkLib, "gtk_widget_get_realized")
		purego.RegisterLibFunc(&gtkWidgetUnrealize, gtkLib, "gtk_widget_unrealize")
		purego.RegisterLibFunc(&gtkWidgetMap, gtkLib, "gtk_widget_map")
		purego.RegisterLibFunc(&gtkWidgetActionSetEnabled, gtkLib, "gtk_widget_action_set_enabled")
		purego.RegisterLibFunc(&gtkWindowGetModal, gtkLib, "gtk_window_get_modal")
		purego.RegisterLibFunc(&gtkWindowGetResizable, gtkLib, "gtk_window_get_resizable")
		purego.RegisterLibFunc(&gtkWindowGetTransientFor, gtkLib, "gtk_window_get_transient_for")
		if symbol, err := purego.Dlsym(gtkLib, "gdk_toplevel_get_capabilities"); err == nil {
			purego.RegisterFunc(&gdkToplevelGetCapabilities, symbol)
		}
		purego.RegisterLibFunc(&gdkSurfaceGetWidth, gtkLib, "gdk_surface_get_width")
		purego.RegisterLibFunc(&gdkSurfaceGetHeight, gtkLib, "gdk_surface_get_height")
	})
	cbLimitsMapped            uintptr
	cbDecorationLayoutChanged uintptr
	cbLimitsXEvent            uintptr
	// limitsXEvents is whether the X11 display's events are watched for the size hints GDK writes (watchSizeHints).
	limitsXEvents bool
)

func init() {
	cbLimitsMapped = newCallback(limitsMapped)
	cbDecorationLayoutChanged = newCallback(decorationLayoutChanged)
	cbLimitsXEvent = newCallback(limitsXEvent)
}

// decorationLayout keeps the session's button placement while removing controls the window does not allow.
func decorationLayout(layout string, c driver.WindowConstraints) string {
	sides := strings.Split(layout, ":")
	for i, side := range sides {
		var keep []string
		for button := range strings.SplitSeq(side, ",") {
			switch strings.TrimSpace(button) {
			case "minimize":
				if c.NoMinimize {
					continue
				}
			case "maximize":
				if c.NoMaximize || c.NoResize {
					continue
				}
			}
			keep = append(keep, button)
		}
		sides[i] = strings.Join(keep, ",")
	}
	return strings.Join(sides, ":")
}

func (w *window) updateWindowLimits() {
	bindWindowLimits()
	if !w.limits.watched {
		w.limits.watched = true
		watchSizeHints()
		gSignalConnect(w.win, "map", cbLimitsMapped, w.handle)
		if settings := gtkSettingsGetDefault(); settings != 0 {
			w.settingsHandlers = append(w.settingsHandlers, gSignalConnect(settings, "notify::gtk-decoration-layout", cbDecorationLayoutChanged, w.handle))
		}
	}
	c := w.chrome.constraints
	if w.limits.header == 0 && (c.NoMinimize || c.NoMaximize || c.NoResize) {
		w.limits.header = gtkHeaderBarNew()
		// GTK requires changing the titlebar while unrealized. Keeping this header afterward avoids further remaps when flags change.
		mapped := gtkWidgetGetMapped(w.win) != 0
		if gtkWidgetGetRealized(w.win) != 0 {
			w.limits.rewatchState = w.watchedRoot != 0
			w.limits.native = 0
			gtkWidgetUnrealize(w.win)
		}
		gtkWindowSetTitlebar(w.win, w.limits.header)
		if mapped {
			gtkWidgetMap(w.win)
		}
	}
	w.updateDecorationLayout()
	w.applyMaximumHints()
}

func (w *window) updateDecorationLayout() {
	c := w.chrome.constraints
	sovereign := gtkWindowGetModal(w.win) == 0 && gtkWindowGetTransientFor(w.win) == 0
	canMinimize, canMaximize := true, true
	if native := gtkNativeGetSurface(w.win); native != 0 {
		if w.limits.rewatchState {
			// The GtkWindow survives the titlebar change, but its old GdkSurface and the state signal watched by mappedCallback do not.
			gSignalConnectObj(native, cstr("notify::state"), cbActivity, w.surface, 0)
			w.limits.rewatchState = false
		}
		if native != w.limits.native {
			w.limits.native = native
			gSignalConnect(native, "notify::state", cbDecorationLayoutChanged, w.handle)
			if gdkToplevelGetCapabilities != nil {
				gSignalConnect(native, "notify::capabilities", cbDecorationLayoutChanged, w.handle)
			}
		}
		if gdkToplevelGetCapabilities != nil {
			capabilities := gdkToplevelGetCapabilities(native)
			canMinimize, canMaximize = capabilities&(1<<6) != 0, capabilities&(1<<4) != 0
		}
	}
	gtkWidgetActionSetEnabled(w.win, cstr("window.minimize"), boolInt(sovereign && canMinimize && !c.NoMinimize))
	gtkWidgetActionSetEnabled(w.win, cstr("window.toggle-maximized"), boolInt(sovereign && canMaximize && gtkWindowGetResizable(w.win) != 0 && !c.NoMaximize && !c.NoResize))
	if w.limits.header == 0 {
		return
	}
	layout := ":minimize,maximize,close"
	if settings := gtkSettingsGetDefault(); settings != 0 {
		var text uintptr
		gObjectGet(settings, cstr("gtk-decoration-layout"), &text, uintptr(0))
		if text != 0 {
			layout = goString(text)
			gFree(text)
		}
	}
	gtkHeaderBarSetDecorationLayout(w.limits.header, cstr(decorationLayout(layout, w.chrome.constraints)))
}

func limitsMapped(_, data uintptr) {
	if w := windowOf(data); w != nil && !w.closing {
		w.updateDecorationLayout()
		w.applyMaximumHints()
	}
}

// watchSizeHints watches the X11 display's events for the size hints GDK writes again from GTK's geometry, which has no maximum, as it lays a window out or presents it, whenever and however often it does: limitsXEvent puts the maximum back.
func watchSizeHints() {
	if limitsXEvents {
		return
	}
	if bindX11Panels(); !x11PanelsReady {
		return
	}
	gdk := gdkDisplayGetDefault()
	if gdk == 0 || gTypeIsA(gdk, gdkX11DisplayGetType()) == 0 {
		return
	}
	limitsXEvents = true
	gSignalConnect(gdk, "xevent", cbLimitsXEvent, 0)
}

// x11WMNormalHints is XA_WM_NORMAL_HINTS.
const x11WMNormalHints = 40

// limitsXEvent is GdkX11Display's xevent: a change of a window's WM_NORMAL_HINTS has applyMaximumHints put its maximum back, which changes them only when GDK took it out. GDK goes on to handle the event.
func limitsXEvent(_, xevent, _ uintptr) int32 {
	if xevent == 0 {
		return 0
	}
	ev := cPointer(xevent)
	if *(*int32)(ev) != x11PropertyNotify || *(*uintptr)(unsafe.Add(ev, x11PropertyEventAtom)) != x11WMNormalHints {
		return 0
	}
	target := *(*uintptr)(unsafe.Add(ev, x11PropertyEventWindow))
	windowHandles.Range(func(_, value any) bool {
		w := value.(*window)
		c := w.chrome.constraints
		if w.closing || !w.limits.watched || c.MaxWidth <= 0 && c.MaxHeight <= 0 && !w.limits.maximum || gtkWidgetGetRealized(w.win) == 0 {
			return true
		}
		if _, xid, ok := w.x11Window(); ok && xid == target {
			w.applyMaximumHints()
			return false
		}
		return true
	})
	return 0
}

func decorationLayoutChanged(_, _, data uintptr) {
	if w := windowOf(data); w != nil && !w.closing {
		w.updateDecorationLayout()
	}
}

// x11SizeHints has Xlib's XSizeHints layout on Linux's 64-bit targets.
type x11SizeHints struct {
	flags                                          int
	x, y, width, height                            int32
	minWidth, minHeight, maxWidth, maxHeight       int32
	widthInc, heightInc                            int32
	minAspectX, minAspectY, maxAspectX, maxAspectY int32
	baseWidth, baseHeight, winGravity              int32
}

var (
	x11GetWMNormalHints func(uintptr, uintptr, *x11SizeHints, *int) int32
	x11SetWMNormalHints func(uintptr, uintptr, *x11SizeHints)
	bindX11SizeHints    = sync.OnceValue(func() bool {
		lib, err := purego.Dlopen("libX11.so.6", purego.RTLD_NOW|purego.RTLD_LOCAL)
		if err != nil {
			return false
		}
		purego.RegisterLibFunc(&x11GetWMNormalHints, lib, "XGetWMNormalHints")
		purego.RegisterLibFunc(&x11SetWMNormalHints, lib, "XSetWMNormalHints")
		return true
	})
)

// applyMaximumHints augments GTK's minimum and resize hints with the app's nonfixed maximum. X11 sizes include client decorations and use physical pixels; NSGo's constraints name the content in logical points.
func (w *window) applyMaximumHints() {
	if w.win == 0 || gtkWidgetGetMapped(w.win) == 0 || !bindX11SizeHints() {
		return
	}
	display, xid, ok := w.x11Window()
	if !ok {
		return
	}
	c := w.chrome.constraints
	if c.NoResize || c.MaxWidth > 0 && c.MaxWidth == c.MinWidth && c.MaxHeight > 0 && c.MaxHeight == c.MinHeight {
		return
	}
	var hints x11SizeHints
	var supplied int
	if x11GetWMNormalHints(display, xid, &hints, &supplied) == 0 {
		return
	}
	before := hints
	const maximum = 1 << 5 // PMaxSize
	if (c.MaxWidth > 0 || c.MaxHeight > 0) && gtkWindowIsFullscreen(w.win) == 0 {
		surface := gtkNativeGetSurface(w.win)
		scale := max(gtkWidgetGetScaleFactor(w.win), 1)
		width := max(gdkSurfaceGetWidth(surface)-gtkWidgetGetWidth(w.surface), 0)
		height := max(gdkSurfaceGetHeight(surface)-gtkWidgetGetHeight(w.surface), 0)
		pixels := func(limit driver.Points, decoration int32) int32 {
			if limit <= 0 {
				return math.MaxInt32
			}
			return int32(min(math.Floor((float64(limit)+float64(decoration))*float64(scale)), math.MaxInt32))
		}
		hints.flags |= maximum
		hints.maxWidth, hints.maxHeight = pixels(c.MaxWidth, width), pixels(c.MaxHeight, height)
		w.limits.maximum = true
	} else if w.limits.maximum {
		hints.flags &^= maximum
		w.limits.maximum = false
	}
	if hints != before {
		x11SetWMNormalHints(display, xid, &hints)
		x11Flush(display)
	}
}
