package main

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"

	"github.com/nsgo-dev/nsgo/internal/appstartup"
)

// SetsInfo reports whether apple.info has key, even with an empty value, which writePlist writes in place of the package's own.
func (p *project) SetsInfo(key string) bool {
	_, ok := p.Apple.Info[key]
	return ok
}

// InfoPlist is apple.info as the Info.plist holds it: with NSLocalNetworkUsageDescription, NSBonjourServices also lists the Bonjour type core.PermissionLocalNetwork asks with (appstartup.LocalNetworkProbeType), after the app's own, as iOS refuses to browse a type it does not list.
func (p *project) InfoPlist() (map[string]any, error) {
	return p.infoPlist(false)
}

// RefreshInfoPlist is InfoPlist for iOS and tvOS, the systems whose BGTaskScheduler runs core.OnBackgroundRefresh: with background.refresh, BGTaskSchedulerPermittedIdentifiers also lists the app refresh task the handler runs in (backgroundRefreshTask) and UIBackgroundModes has fetch, after the app's own. macOS and watchOS plists leave both out, as nothing there reads them.
func (p *project) RefreshInfoPlist() (map[string]any, error) {
	return p.infoPlist(p.Background.Refresh)
}

func (p *project) infoPlist(refresh bool) (map[string]any, error) {
	_, network := p.Apple.Info["NSLocalNetworkUsageDescription"]
	if !network && !refresh {
		return p.Apple.Info, nil
	}
	info := maps.Clone(p.Apple.Info)
	if info == nil {
		info = map[string]any{}
	}
	if network {
		if err := appendInfoList(info, "NSBonjourServices", appstartup.LocalNetworkProbeType, "service types, such as [_example._tcp]"); err != nil {
			return nil, err
		}
	}
	if refresh {
		if err := appendInfoList(info, "BGTaskSchedulerPermittedIdentifiers", p.backgroundRefreshTask(), "task identifiers"); err != nil {
			return nil, err
		}
		if err := appendInfoList(info, "UIBackgroundModes", "fetch", "background modes, such as [audio]"); err != nil {
			return nil, err
		}
	}
	return info, nil
}

// backgroundRefreshTask is the identifier of the BGTaskScheduler task core.OnBackgroundRefresh runs in on iOS and tvOS, which the backend registers as the bundle's identifier with this suffix.
func (p *project) backgroundRefreshTask() string { return p.ID + ".refresh" }

// appendInfoList appends value to info's list key, unless it lists it already, as apple.info may give the key itself; what describes the list's values in the error for a key that is not a list.
func appendInfoList(info map[string]any, key, value, what string) error {
	var list []any
	switch v := info[key].(type) {
	case nil:
	case []any:
		list = slices.Clone(v)
	default:
		return fmt.Errorf("apple.info: %s must be a list of %s", key, what)
	}
	if !slices.Contains(list, any(value)) {
		list = append(list, value)
	}
	info[key] = list
	return nil
}

// InfoValue writes the types apple.info can express in an Info.plist.
// Keep strings as strings: YAML booleans and numbers have their own
// native types. Reject unsupported values rather than stringify them.
func (*project) InfoValue(value any) (string, error) {
	var out bytes.Buffer
	var write func(any) error
	write = func(v any) error {
		switch v := v.(type) {
		case string:
			out.WriteString("<string>")
			if err := xml.EscapeText(&out, []byte(v)); err != nil {
				return err
			}
			out.WriteString("</string>")
		case bool:
			if v {
				out.WriteString("<true/>")
			} else {
				out.WriteString("<false/>")
			}
		case int:
			fmt.Fprintf(&out, "<integer>%d</integer>", v)
		case int64:
			fmt.Fprintf(&out, "<integer>%d</integer>", v)
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return fmt.Errorf("apple.info: real values must be finite")
			}
			out.WriteString("<real>" + strconv.FormatFloat(v, 'g', -1, 64) + "</real>")
		case map[string]any:
			out.WriteString("<dict>")
			keys := slices.Sorted(maps.Keys(v))
			for _, key := range keys {
				out.WriteString("<key>")
				if err := xml.EscapeText(&out, []byte(key)); err != nil {
					return err
				}
				out.WriteString("</key>")
				if err := write(v[key]); err != nil {
					return err
				}
			}
			out.WriteString("</dict>")
		case []string:
			out.WriteString("<array>")
			for _, s := range v {
				if err := write(s); err != nil {
					return err
				}
			}
			out.WriteString("</array>")
		case []any:
			out.WriteString("<array>")
			for _, s := range v {
				if err := write(s); err != nil {
					return err
				}
			}
			out.WriteString("</array>")
		default:
			return fmt.Errorf("apple.info: unsupported property list value %T", v)
		}
		return nil
	}
	err := write(value)
	return out.String(), err
}
