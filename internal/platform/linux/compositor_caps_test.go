package linux

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

func assertCapInvariants(t *testing.T, caps CompositorCapabilities) {
	t.Helper()
	summary := caps.Summary()
	if len(summary) == 0 {
		t.Fatal("Summary() returned empty map")
	}
	for name, st := range summary {
		switch st.State {
		case CapabilityUnsupported:
			if st.Available() || st.Supported() {
				t.Errorf("%s: unsupported status reported Available=%v Supported=%v", name, st.Available(), st.Supported())
			}
			if st.Protocol != "" || st.Version != 0 {
				t.Errorf("%s: unsupported status leaked protocol=%q version=%d", name, st.Protocol, st.Version)
			}
			if strings.TrimSpace(st.Reason) == "" {
				t.Errorf("%s: unsupported status missing explicit reason", name)
			}
			err := caps.Require(name, st)
			if !errors.Is(err, errors.ErrUnsupported) {
				t.Errorf("%s: Require() = %v, want errors.ErrUnsupported", name, err)
			}
			if capErr, ok := errors.AsType[*CapabilityError](err); !ok || capErr.Capability != name || capErr.Reason != st.Reason {
				t.Errorf("%s: Require() error details = %+v", name, capErr)
			}
		case CapabilityPartial:
			if !st.Available() || st.Supported() {
				t.Errorf("%s: partial status reported Available=%v Supported=%v", name, st.Available(), st.Supported())
			}
			if st.Protocol == "" {
				t.Errorf("%s: partial status missing protocol", name)
			}
			if strings.TrimSpace(st.Reason) == "" {
				t.Errorf("%s: partial status missing limitation reason", name)
			}
			if err := caps.Require(name, st); err != nil {
				t.Errorf("%s: Require() on partial capability = %v, want nil", name, err)
			}
		case CapabilitySupported:
			if !st.Available() || !st.Supported() {
				t.Errorf("%s: supported status reported Available=%v Supported=%v", name, st.Available(), st.Supported())
			}
			if st.Protocol == "" {
				t.Errorf("%s: supported status missing protocol", name)
			}
			if err := caps.Require(name, st); err != nil {
				t.Errorf("%s: Require() on supported capability = %v, want nil", name, err)
			}
		default:
			t.Errorf("%s: unknown state %v", name, st.State)
		}
	}
}

func TestDeriveCompositorCapabilitiesMatrix(t *testing.T) {
	tests := []struct {
		name           string
		probe          CompositorProbe
		wantBackend    DisplayBackend
		wantCompositor CompositorFamily
		check          func(t *testing.T, caps CompositorCapabilities)
	}{
		{
			name: "GNOME Mutter Wayland stock (with IdleMonitor, no AppIndicator)",
			probe: CompositorProbe{
				GDKBackend:        "wayland",
				WaylandDisplay:    "wayland-0",
				XDGSessionType:    "wayland",
				XDGCurrentDesktop: "ubuntu:GNOME",
				GTKMinorVersion:   20,
				DisplayComposited: true,
				WaylandGlobals: map[string]uint32{
					ProtoExtIdleNotifier:        1,
					ProtoWPColorManager:         1,
					ProtoRelativePointerManager: 1,
					ProtoPointerConstraints:     1,
					ProtoXdgExporterV2:          1,
				},
				DBusMutterIdleMonitor: true,
				DBusGlobalShortcuts:   true,
				DBusStatusNotifier:    false,
				PortalScreenshotVer:   2,
			},
			wantBackend:    DisplayBackendWayland,
			wantCompositor: CompositorGNOME,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.FrontmostApp.State != CapabilityUnsupported {
					t.Errorf("FrontmostApp = %+v, want unsupported on GNOME", caps.FrontmostApp)
				}
				if caps.IdleTime.State != CapabilitySupported || caps.IdleTime.Protocol != "dbus:org.gnome.Mutter.IdleMonitor" {
					t.Errorf("IdleTime = %+v, want supported via Mutter IdleMonitor", caps.IdleTime)
				}
				if caps.IdleNotify.State != CapabilitySupported || caps.IdleNotify.Version != 1 {
					t.Errorf("IdleNotify = %+v, want supported v1", caps.IdleNotify)
				}
				if caps.PanelDock.State != CapabilityUnsupported {
					t.Errorf("PanelDock = %+v, want unsupported (Mutter omits layer-shell)", caps.PanelDock)
				}
				if caps.HDR.State != CapabilitySupported || caps.HDR.Protocol != ProtoWPColorManager {
					t.Errorf("HDR = %+v, want supported via wp_color_manager_v1", caps.HDR)
				}
				if caps.BackdropBlur.State != CapabilityUnsupported {
					t.Errorf("BackdropBlur = %+v, want unsupported without ext_background_effect_v1", caps.BackdropBlur)
				}
				if caps.Tray.State != CapabilityUnsupported || !strings.Contains(caps.Tray.Reason, "AppIndicator") {
					t.Errorf("Tray = %+v, want unsupported mentioning AppIndicator", caps.Tray)
				}
				if caps.GlobalShortcuts.State != CapabilitySupported || caps.GlobalShortcuts.Protocol != "portal:org.freedesktop.portal.GlobalShortcuts" {
					t.Errorf("GlobalShortcuts = %+v, want supported via portal", caps.GlobalShortcuts)
				}
				if caps.PointerLock.State != CapabilitySupported {
					t.Errorf("PointerLock = %+v, want supported", caps.PointerLock)
				}
				if caps.GlobalPointer.State != CapabilityUnsupported {
					t.Errorf("GlobalPointer = %+v, want unsupported on Wayland", caps.GlobalPointer)
				}
				if caps.PortalParent.State != CapabilitySupported || caps.PortalParent.Protocol != ProtoXdgExporterV2 {
					t.Errorf("PortalParent = %+v, want supported via zxdg_exporter_v2", caps.PortalParent)
				}
				if caps.ScreenColor.State != CapabilitySupported || caps.ScreenColor.Version != 2 {
					t.Errorf("ScreenColor = %+v, want supported v2", caps.ScreenColor)
				}
				if caps.WindowPosition.Available() || caps.WindowLevel.Available() || caps.WindowWorkspaces.Available() || caps.SkipTaskbar.Available() || caps.MaxWindowSize.Available() {
					t.Errorf("Wayland ordinary toplevel window controls should be unsupported: pos=%+v level=%+v ws=%+v skip=%+v max=%+v",
						caps.WindowPosition, caps.WindowLevel, caps.WindowWorkspaces, caps.SkipTaskbar, caps.MaxWindowSize)
				}
			},
		},
		{
			name: "GNOME Mutter Wayland with AppIndicator, without IdleMonitor",
			probe: CompositorProbe{
				GDKBackend:        "wayland",
				WaylandDisplay:    "wayland-0",
				XDGCurrentDesktop: "GNOME",
				GTKMinorVersion:   22,
				DisplayComposited: true,
				WaylandGlobals: map[string]uint32{
					ProtoExtIdleNotifier:     1,
					ProtoExtBackgroundEffect: 1,
				},
				DBusMutterIdleMonitor: false,
				DBusScreenSaverIdle:   false,
				DBusStatusNotifier:    true,
			},
			wantBackend:    DisplayBackendWayland,
			wantCompositor: CompositorGNOME,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.IdleTime.State != CapabilityUnsupported {
					t.Errorf("IdleTime = %+v, want unsupported when Mutter IdleMonitor absent", caps.IdleTime)
				}
				if !strings.Contains(caps.IdleTime.Reason, "not synthesized") {
					t.Errorf("IdleTime reason = %q, want explicit non-synthesis explanation", caps.IdleTime.Reason)
				}
				if caps.Tray.State != CapabilitySupported {
					t.Errorf("Tray = %+v, want supported with AppIndicator", caps.Tray)
				}
				if caps.BackdropBlur.State != CapabilitySupported || caps.BackdropBlur.Protocol != ProtoExtBackgroundEffect {
					t.Errorf("BackdropBlur = %+v, want supported with GTK 4.22 + ext_background_effect_v1", caps.BackdropBlur)
				}
			},
		},
		{
			name: "KDE Plasma KWin Wayland",
			probe: CompositorProbe{
				GDKBackend:        "wayland",
				WaylandDisplay:    "wayland-0",
				XDGSessionType:    "wayland",
				XDGCurrentDesktop: "KDE",
				GTKMinorVersion:   22,
				DisplayComposited: true,
				LayerShellLoaded:  true,
				WaylandGlobals: map[string]uint32{
					ProtoKDEPlasmaWindowManagement: 16,
					ProtoExtIdleNotifier:           1,
					ProtoWPColorManager:            1,
					ProtoExtBackgroundEffect:       1,
					ProtoWlrLayerShell:             4,
					ProtoRelativePointerManager:    1,
					ProtoPointerConstraints:        1,
					ProtoXdgExporterV2:             1,
				},
				DBusScreenSaverIdle: true,
				DBusGlobalShortcuts: true,
				DBusStatusNotifier:  true,
				PortalScreenshotVer: 2,
			},
			wantBackend:    DisplayBackendWayland,
			wantCompositor: CompositorKDE,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.FrontmostApp.State != CapabilityUnsupported {
					t.Errorf("FrontmostApp = %+v, want unsupported on KWin", caps.FrontmostApp)
				}
				if !strings.Contains(caps.FrontmostApp.Reason, ProtoKDEPlasmaWindowManagement) {
					t.Errorf("FrontmostApp reason = %q, want explicit mention of KWin protocol", caps.FrontmostApp.Reason)
				}
				if caps.IdleTime.State != CapabilitySupported || caps.IdleTime.Protocol != "dbus:org.freedesktop.ScreenSaver" {
					t.Errorf("IdleTime = %+v, want supported via org.freedesktop.ScreenSaver", caps.IdleTime)
				}
				if caps.IdleNotify.State != CapabilitySupported {
					t.Errorf("IdleNotify = %+v, want supported", caps.IdleNotify)
				}
				if caps.PanelDock.State != CapabilitySupported || caps.PanelDock.Protocol != ProtoWlrLayerShell || caps.PanelDock.Version != 4 {
					t.Errorf("PanelDock = %+v, want supported via zwlr_layer_shell_v1 v4", caps.PanelDock)
				}
				if caps.HDR.State != CapabilitySupported {
					t.Errorf("HDR = %+v, want supported", caps.HDR)
				}
				if caps.BackdropBlur.State != CapabilitySupported {
					t.Errorf("BackdropBlur = %+v, want supported", caps.BackdropBlur)
				}
				if caps.Tray.State != CapabilitySupported {
					t.Errorf("Tray = %+v, want supported", caps.Tray)
				}
			},
		},
		{
			name: "Sway / Hyprland wlroots Wayland",
			probe: CompositorProbe{
				GDKBackend:        "wayland",
				WaylandDisplay:    "wayland-1",
				XDGSessionType:    "wayland",
				XDGCurrentDesktop: "sway",
				SwaySock:          "/run/user/1000/sway-ipc.sock",
				GTKMinorVersion:   20,
				DisplayComposited: true,
				LayerShellLoaded:  true,
				WaylandGlobals: map[string]uint32{
					ProtoWlrForeignToplevelManager: 3,
					ProtoExtIdleNotifier:           1,
					ProtoWlrLayerShell:             4,
					ProtoRelativePointerManager:    1,
					ProtoPointerConstraints:        1,
					ProtoXdgExporterV2:             1,
				},
				DBusStatusNotifier:  true,
				DBusGlobalShortcuts: false,
				PortalScreenshotVer: 2,
			},
			wantBackend:    DisplayBackendWayland,
			wantCompositor: CompositorWlroots,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.FrontmostApp.State != CapabilityPartial || caps.FrontmostApp.Protocol != ProtoWlrForeignToplevelManager || caps.FrontmostApp.Version != 3 {
					t.Errorf("FrontmostApp = %+v, want partial via zwlr_foreign_toplevel_manager_v1 v3", caps.FrontmostApp)
				}
				if !strings.Contains(caps.FrontmostApp.Reason, "process IDs") {
					t.Errorf("FrontmostApp reason = %q, want PID unavailability note", caps.FrontmostApp.Reason)
				}
				if caps.IdleTime.State != CapabilityUnsupported {
					t.Errorf("IdleTime = %+v, want unsupported on wlroots with only ext_idle_notifier_v1", caps.IdleTime)
				}
				if caps.IdleNotify.State != CapabilitySupported || caps.IdleNotify.Protocol != ProtoExtIdleNotifier {
					t.Errorf("IdleNotify = %+v, want supported via ext_idle_notifier_v1", caps.IdleNotify)
				}
				if caps.PanelDock.State != CapabilitySupported {
					t.Errorf("PanelDock = %+v, want supported via layer-shell", caps.PanelDock)
				}
				if caps.GlobalShortcuts.State != CapabilityUnsupported {
					t.Errorf("GlobalShortcuts = %+v, want unsupported without portal", caps.GlobalShortcuts)
				}
				if caps.HDR.State != CapabilityUnsupported {
					t.Errorf("HDR = %+v, want unsupported when wp_color_manager_v1 absent", caps.HDR)
				}
			},
		},
		{
			name: "Hyprland with HDR and GlobalShortcuts portal (detected via signature)",
			probe: CompositorProbe{
				GDKBackend:        "wayland",
				WaylandDisplay:    "wayland-1",
				HyprlandSignature: "abc123",
				GTKMinorVersion:   22,
				DisplayComposited: true,
				LayerShellLoaded:  false, // gtk4-layer-shell missing
				WaylandGlobals: map[string]uint32{
					ProtoWlrForeignToplevelManager: 3,
					ProtoExtIdleNotifier:           1,
					ProtoWPColorManager:            1,
					ProtoWlrLayerShell:             4,
				},
				DBusGlobalShortcuts: true,
			},
			wantBackend:    DisplayBackendWayland,
			wantCompositor: CompositorWlroots,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.PanelDock.State != CapabilityUnsupported || !strings.Contains(caps.PanelDock.Reason, "libgtk4-layer-shell") {
					t.Errorf("PanelDock = %+v, want unsupported citing libgtk4-layer-shell", caps.PanelDock)
				}
				if caps.HDR.State != CapabilitySupported {
					t.Errorf("HDR = %+v, want supported", caps.HDR)
				}
				if caps.GlobalShortcuts.State != CapabilitySupported {
					t.Errorf("GlobalShortcuts = %+v, want supported via portal", caps.GlobalShortcuts)
				}
			},
		},
		{
			name: "Bare minimal Wayland compositor (zero optional globals, no D-Bus)",
			probe: CompositorProbe{
				GDKBackend:        "wayland",
				WaylandDisplay:    "wayland-0",
				GTKMinorVersion:   20,
				DisplayComposited: true,
				WaylandGlobals:    map[string]uint32{},
			},
			wantBackend:    DisplayBackendWayland,
			wantCompositor: CompositorOther,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.TransparentWindow.State != CapabilitySupported {
					t.Errorf("TransparentWindow = %+v, want supported on composited Wayland", caps.TransparentWindow)
				}
				for name, st := range caps.Summary() {
					if name == "transparent_window" {
						continue
					}
					if st.State != CapabilityUnsupported {
						t.Errorf("bare Wayland %s = %+v, want unsupported (never fabricate fallback)", name, st)
					}
				}
			},
		},
		{
			name: "Native X11 full EWMH session (Openbox / Xfwm4 / Xorg)",
			probe: CompositorProbe{
				GDKBackend:         "x11",
				XDGSessionType:     "x11",
				XDGCurrentDesktop:  "XFCE",
				GTKMinorVersion:    20,
				DisplayComposited:  true,
				X11NetActiveWindow: true,
				X11NetWMDesktop:    true,
				X11FrameControl:    true,
				X11SkipTaskbarHint: true,
				X11ScreenSaverExt:  true,
				X11Input2Ext:       true,
				X11GrabKeyReady:    true,
				DBusStatusNotifier: true,
			},
			wantBackend:    DisplayBackendX11,
			wantCompositor: CompositorX11,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.FrontmostApp.State != CapabilitySupported || caps.FrontmostApp.Protocol != "ewmh:_NET_ACTIVE_WINDOW" {
					t.Errorf("FrontmostApp = %+v, want supported via EWMH", caps.FrontmostApp)
				}
				if caps.IdleTime.State != CapabilitySupported || caps.IdleTime.Protocol != "x11:MIT-SCREEN-SAVER" {
					t.Errorf("IdleTime = %+v, want supported via MIT-SCREEN-SAVER", caps.IdleTime)
				}
				if caps.IdleNotify.State != CapabilityUnsupported {
					t.Errorf("IdleNotify = %+v, want unsupported on X11", caps.IdleNotify)
				}
				if !caps.WindowPosition.Supported() || !caps.WindowLevel.Supported() || !caps.WindowWorkspaces.Supported() ||
					!caps.SkipTaskbar.Supported() || !caps.PanelDock.Supported() || !caps.TransparentWindow.Supported() ||
					!caps.GlobalShortcuts.Supported() || !caps.PointerLock.Supported() || !caps.GlobalPointer.Supported() ||
					!caps.PortalParent.Supported() || !caps.MaxWindowSize.Supported() {
					t.Errorf("expected X11 capabilities supported, got %+v", caps)
				}
				if caps.HDR.Available() || caps.BackdropBlur.Available() {
					t.Errorf("HDR and BackdropBlur must be unsupported on X11: hdr=%+v blur=%+v", caps.HDR, caps.BackdropBlur)
				}
			},
		},
		{
			name: "Bare X11 (Xvfb without WM, compositing, MIT-SCREEN-SAVER, or XInput2)",
			probe: CompositorProbe{
				GDKBackend:         "x11",
				XDGSessionType:     "x11",
				DisplayComposited:  false,
				X11NetActiveWindow: false,
				X11NetWMDesktop:    false,
				X11FrameControl:    true,
				X11SkipTaskbarHint: true,
				X11ScreenSaverExt:  false,
				X11Input2Ext:       false,
				X11GrabKeyReady:    false,
			},
			wantBackend:    DisplayBackendX11,
			wantCompositor: CompositorX11,
			check: func(t *testing.T, caps CompositorCapabilities) {
				for _, tc := range []struct {
					name string
					st   CapabilityStatus
				}{
					{"FrontmostApp", caps.FrontmostApp},
					{"IdleTime", caps.IdleTime},
					{"WindowWorkspaces", caps.WindowWorkspaces},
					{"TransparentWindow", caps.TransparentWindow},
					{"GlobalShortcuts", caps.GlobalShortcuts},
					{"PointerLock", caps.PointerLock},
					{"GlobalPointer", caps.GlobalPointer},
					{"Tray", caps.Tray},
				} {
					if tc.st.State != CapabilityUnsupported {
						t.Errorf("bare X11 %s = %+v, want unsupported", tc.name, tc.st)
					}
				}
			},
		},
		{
			name: "XWayland session never fabricates native Wayland desktop-wide reads",
			probe: CompositorProbe{
				GDKBackend:          "x11",
				WaylandDisplay:      "wayland-0",
				XDGSessionType:      "wayland",
				XDGCurrentDesktop:   "sway",
				DisplayComposited:   true,
				X11NetActiveWindow:  true, // Xwayland only sees X clients -> must be ignored!
				X11NetWMDesktop:     true,
				X11FrameControl:     true,
				X11SkipTaskbarHint:  true,
				X11ScreenSaverExt:   true, // Xwayland only sees X input -> must be ignored!
				X11Input2Ext:        true, // Xwayland cannot watch native Wayland pointer -> must be ignored!
				X11GrabKeyReady:     true, // Xwayland cannot grab native Wayland keys -> must be ignored!
				DBusGlobalShortcuts: false,
			},
			wantBackend:    DisplayBackendXWayland,
			wantCompositor: CompositorWlroots,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.FrontmostApp.State != CapabilityUnsupported {
					t.Errorf("XWayland FrontmostApp = %+v, want unsupported", caps.FrontmostApp)
				}
				if caps.IdleTime.State != CapabilityUnsupported {
					t.Errorf("XWayland IdleTime = %+v, want unsupported without D-Bus idle service", caps.IdleTime)
				}
				if caps.GlobalPointer.State != CapabilityUnsupported {
					t.Errorf("XWayland GlobalPointer = %+v, want unsupported", caps.GlobalPointer)
				}
				if caps.GlobalShortcuts.State != CapabilityUnsupported {
					t.Errorf("XWayland GlobalShortcuts = %+v, want unsupported without portal", caps.GlobalShortcuts)
				}
				if caps.IdleNotify.State != CapabilityUnsupported {
					t.Errorf("XWayland IdleNotify = %+v, want unsupported", caps.IdleNotify)
				}
				if !caps.WindowPosition.Supported() || !caps.WindowLevel.Supported() || !caps.PortalParent.Supported() {
					t.Errorf("XWayland own-window X11 controls should remain supported: pos=%+v level=%+v parent=%+v",
						caps.WindowPosition, caps.WindowLevel, caps.PortalParent)
				}
			},
		},
		{
			name: "XWayland on GNOME still uses D-Bus Mutter IdleMonitor and GlobalShortcuts portal",
			probe: CompositorProbe{
				GDKBackend:            "x11",
				WaylandDisplay:        "wayland-0",
				XDGCurrentDesktop:     "GNOME",
				DBusMutterIdleMonitor: true,
				DBusGlobalShortcuts:   true,
			},
			wantBackend:    DisplayBackendXWayland,
			wantCompositor: CompositorGNOME,
			check: func(t *testing.T, caps CompositorCapabilities) {
				if caps.IdleTime.State != CapabilitySupported || caps.IdleTime.Protocol != "dbus:org.gnome.Mutter.IdleMonitor" {
					t.Errorf("IdleTime = %+v, want supported via Mutter IdleMonitor", caps.IdleTime)
				}
				if caps.GlobalShortcuts.State != CapabilitySupported || caps.GlobalShortcuts.Protocol != "portal:org.freedesktop.portal.GlobalShortcuts" {
					t.Errorf("GlobalShortcuts = %+v, want supported via portal", caps.GlobalShortcuts)
				}
			},
		},
		{
			name: "Headless / unknown display server",
			probe: CompositorProbe{
				GDKBackend: "",
			},
			wantBackend:    DisplayBackendUnknown,
			wantCompositor: CompositorOther,
			check: func(t *testing.T, caps CompositorCapabilities) {
				for name, st := range caps.Summary() {
					if st.State != CapabilityUnsupported {
						t.Errorf("unknown backend %s = %+v, want unsupported", name, st)
					}
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			caps := DeriveCompositorCapabilities(tc.probe)
			if caps.Backend != tc.wantBackend {
				t.Errorf("Backend = %v, want %v", caps.Backend, tc.wantBackend)
			}
			if caps.Compositor != tc.wantCompositor {
				t.Errorf("Compositor = %v, want %v", caps.Compositor, tc.wantCompositor)
			}
			assertCapInvariants(t, caps)
			tc.check(t, caps)
		})
	}
}

func TestProtocolVersionGatingAndFallbacks(t *testing.T) {
	t.Run("zwlr_foreign_toplevel_manager_v1 v1 rejected (requires v2 for fullscreen)", func(t *testing.T) {
		caps := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend: "wayland",
			WaylandGlobals: map[string]uint32{
				ProtoWlrForeignToplevelManager: 1,
			},
		})
		assertCapInvariants(t, caps)
		if caps.FrontmostApp.State != CapabilityUnsupported {
			t.Fatalf("FrontmostApp = %+v, want unsupported for v1", caps.FrontmostApp)
		}
		if !strings.Contains(caps.FrontmostApp.Reason, "v1") || !strings.Contains(caps.FrontmostApp.Reason, "v2") {
			t.Errorf("reason = %q, want v1/v2 version explanation", caps.FrontmostApp.Reason)
		}
		if caps.HasWaylandProtocol(ProtoWlrForeignToplevelManager, 2) {
			t.Error("HasWaylandProtocol(v2) should be false when compositor advertises v1")
		}
		if !caps.HasWaylandProtocol(ProtoWlrForeignToplevelManager, 1) {
			t.Error("HasWaylandProtocol(v1) should be true when compositor advertises v1")
		}
	})

	t.Run("ext_foreign_toplevel_list_v1 alone is insufficient for FrontmostApp", func(t *testing.T) {
		caps := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend: "wayland",
			WaylandGlobals: map[string]uint32{
				ProtoExtForeignToplevelList: 1,
			},
		})
		assertCapInvariants(t, caps)
		if caps.FrontmostApp.State != CapabilityUnsupported {
			t.Fatalf("FrontmostApp = %+v, want unsupported", caps.FrontmostApp)
		}
		if !strings.Contains(caps.FrontmostApp.Reason, ProtoExtForeignToplevelList) {
			t.Errorf("reason = %q, want mention of %s", caps.FrontmostApp.Reason, ProtoExtForeignToplevelList)
		}
	})

	t.Run("pointer lock requires both relative pointer and constraints globals", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			globals map[string]uint32
			wantOK  bool
		}{
			{"neither", map[string]uint32{}, false},
			{"relative only", map[string]uint32{ProtoRelativePointerManager: 1}, false},
			{"constraints only", map[string]uint32{ProtoPointerConstraints: 1}, false},
			{"both", map[string]uint32{ProtoRelativePointerManager: 1, ProtoPointerConstraints: 1}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caps := DeriveCompositorCapabilities(CompositorProbe{
					GDKBackend:     "wayland",
					WaylandGlobals: tc.globals,
				})
				assertCapInvariants(t, caps)
				if caps.PointerLock.Supported() != tc.wantOK {
					t.Errorf("PointerLock.Supported() = %v, want %v (%+v)", caps.PointerLock.Supported(), tc.wantOK, caps.PointerLock)
				}
			})
		}
	})

	t.Run("backdrop blur requires both ext_background_effect_v1 and GTK 4.22+", func(t *testing.T) {
		oldGTK := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:        "wayland",
			GTKMinorVersion:   20,
			DisplayComposited: true,
			WaylandGlobals:    map[string]uint32{ProtoExtBackgroundEffect: 1},
		})
		assertCapInvariants(t, oldGTK)
		if oldGTK.BackdropBlur.State != CapabilityUnsupported || !strings.Contains(oldGTK.BackdropBlur.Reason, "4.22") {
			t.Errorf("GTK 4.20 BackdropBlur = %+v, want unsupported citing GTK 4.22+", oldGTK.BackdropBlur)
		}

		newGTK := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:        "wayland",
			GTKMinorVersion:   22,
			DisplayComposited: true,
			WaylandGlobals:    map[string]uint32{ProtoExtBackgroundEffect: 1},
		})
		assertCapInvariants(t, newGTK)
		if newGTK.BackdropBlur.State != CapabilitySupported {
			t.Errorf("GTK 4.22 BackdropBlur = %+v, want supported", newGTK.BackdropBlur)
		}
	})

	t.Run("portal parent accepts zxdg_exporter_v1 fallback when v2 absent", func(t *testing.T) {
		caps := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:     "wayland",
			WaylandGlobals: map[string]uint32{ProtoXdgExporterV1: 1},
		})
		assertCapInvariants(t, caps)
		if caps.PortalParent.State != CapabilitySupported || caps.PortalParent.Protocol != ProtoXdgExporterV1 {
			t.Errorf("PortalParent = %+v, want supported via zxdg_exporter_v1", caps.PortalParent)
		}
	})

	t.Run("Screenshot portal v1 rejected for ScreenColor (requires v2)", func(t *testing.T) {
		caps := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:          "wayland",
			PortalScreenshotVer: 1,
		})
		assertCapInvariants(t, caps)
		if caps.ScreenColor.State != CapabilityUnsupported || !strings.Contains(caps.ScreenColor.Reason, "v1") {
			t.Errorf("ScreenColor = %+v, want unsupported for Screenshot v1", caps.ScreenColor)
		}
	})

	t.Run("IdleTime priority on GNOME on Xorg favors Mutter over MIT-SCREEN-SAVER over ScreenSaver", func(t *testing.T) {
		mutter := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:            "x11",
			X11ScreenSaverExt:     true,
			DBusMutterIdleMonitor: true,
			DBusScreenSaverIdle:   true,
		})
		if mutter.IdleTime.Protocol != "dbus:org.gnome.Mutter.IdleMonitor" {
			t.Errorf("priority 1 protocol = %q, want Mutter IdleMonitor", mutter.IdleTime.Protocol)
		}

		xss := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:          "x11",
			X11ScreenSaverExt:   true,
			DBusScreenSaverIdle: true,
		})
		if xss.IdleTime.Protocol != "x11:MIT-SCREEN-SAVER" {
			t.Errorf("priority 2 protocol = %q, want MIT-SCREEN-SAVER", xss.IdleTime.Protocol)
		}

		dbusSS := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:          "x11",
			DBusScreenSaverIdle: true,
		})
		if dbusSS.IdleTime.Protocol != "dbus:org.freedesktop.ScreenSaver" {
			t.Errorf("priority 3 protocol = %q, want org.freedesktop.ScreenSaver", dbusSS.IdleTime.Protocol)
		}
	})

	t.Run("compositor family inferred from Wayland globals when desktop env vars unset", func(t *testing.T) {
		kde := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:     "wayland",
			WaylandGlobals: map[string]uint32{ProtoKDEPlasmaWindowManagement: 15},
		})
		if kde.Compositor != CompositorKDE {
			t.Errorf("Compositor = %v, want kde", kde.Compositor)
		}
		wlr := DeriveCompositorCapabilities(CompositorProbe{
			GDKBackend:     "wayland",
			WaylandGlobals: map[string]uint32{ProtoWlrForeignToplevelManager: 2},
		})
		if wlr.Compositor != CompositorWlroots {
			t.Errorf("Compositor = %v, want wlroots", wlr.Compositor)
		}
	})
}

func TestCompositorCapabilitiesImmutabilityAndConcurrency(t *testing.T) {
	src := map[string]uint32{
		ProtoWlrForeignToplevelManager: 3,
		ProtoExtIdleNotifier:           1,
	}
	caps := DeriveCompositorCapabilities(CompositorProbe{
		GDKBackend:     "wayland",
		WaylandGlobals: src,
	})
	src[ProtoWlrForeignToplevelManager] = 99
	delete(src, ProtoExtIdleNotifier)

	if got := caps.WaylandProtocolVersion(ProtoWlrForeignToplevelManager); got != 3 {
		t.Errorf("WaylandProtocolVersion mutated to %d, want 3", got)
	}
	if got := caps.WaylandProtocolVersion(ProtoExtIdleNotifier); got != 1 {
		t.Errorf("WaylandProtocolVersion deleted, got %d, want 1", got)
	}

	// Non-Wayland backend never exposes Wayland globals even if supplied in probe.
	x11Caps := DeriveCompositorCapabilities(CompositorProbe{
		GDKBackend:     "x11",
		WaylandGlobals: map[string]uint32{ProtoWPColorManager: 1},
	})
	if x11Caps.WaylandProtocolVersion(ProtoWPColorManager) != 0 || x11Caps.HasWaylandProtocol(ProtoWPColorManager, 1) {
		t.Errorf("X11 caps leaked Wayland globals: %+v", x11Caps.WaylandGlobals)
	}

	// Concurrent derivation safety under -race.
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			p := CompositorProbe{
				GDKBackend:        "wayland",
				XDGCurrentDesktop: "KDE",
				DisplayComposited: true,
				GTKMinorVersion:   22,
				WaylandGlobals: map[string]uint32{
					ProtoKDEPlasmaWindowManagement: 16,
					ProtoExtIdleNotifier:           1,
					ProtoWPColorManager:            1,
				},
				DBusScreenSaverIdle: true,
			}
			got := DeriveCompositorCapabilities(p)
			if got.Compositor != CompositorKDE || !got.IdleTime.Supported() || got.FrontmostApp.Available() {
				t.Errorf("unexpected concurrent derivation: %+v", got)
			}
		})
	}
	wg.Wait()
}
