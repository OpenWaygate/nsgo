package miniprogram

import (
	"maps"
	"slices"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// Physical keyboard input for mini games on desktop hosts (such as PC and Mac
// WeChat and WeChat DevTools' simulator, which offer onKeyDown / onKeyUp with
// {key, code, timeStamp}). It maps key and code with the web backend's rules
// (driver.DOMKeyName / DOMKeyEventName), tracks held physical keys to report
// auto-repeats and active modifiers, delivers EventKeyDown / EventKeyUp to the
// focused view (or ID 0 while HeldKeys is requested), matches keymap shortcuts
// through driver.KeyMatcher, and releases all held keys when the game hides.

type heldKey struct {
	id       driver.NodeID
	name     string
	code     string
	modifier bool
}

type keyState struct {
	keymap   []driver.KeyBinding
	matcher  driver.KeyMatcher
	heldKeys bool
	// pressed maps each physical key slot currently down to its modifier name
	// ("shift", "ctrl", "alt", "meta") or "" for a non-modifier key.
	pressed map[string]string
	// held maps each physical key slot whose EventKeyDown was dispatched to
	// the target view, normalized name and physical code its EventKeyUp reports.
	held map[string]heldKey
}

// pendingKeyDown is a focused view's EventKeyDown whose answer from the engine
// must be awaited without holding surface.mu before running keymap fallback.
type pendingKeyDown struct {
	ev     driver.Event
	names  []string
	focus  driver.KeyUse
	repeat bool
	at     time.Time
}

func (m *mounter) setKeymap(keys []driver.KeyBinding, held bool) {
	m.keys.keymap = slices.Clone(keys)
	m.keys.heldKeys = held
	m.keys.matcher.SetKeymap(keys)
}

func (k *keyState) modifiers() driver.Modifiers {
	var mods driver.Modifiers
	for _, mod := range k.pressed {
		switch mod {
		case "ctrl":
			mods.Control = true
		case "alt":
			mods.Alt = true
		case "shift":
			mods.Shift = true
		case "meta":
			mods.Platform = true
		}
	}
	return mods
}

func keySlot(physical, key, name string) string {
	if physical != "" {
		return physical
	}
	if name != "" {
		return name
	}
	return key
}

func keyEventTime(timeStamp float64, wallNow func() time.Time) time.Time {
	if timeStamp > 0 {
		return time.Unix(0, int64(timeStamp*float64(time.Millisecond)))
	}
	if wallNow != nil {
		return wallNow()
	}
	return time.Now()
}

// beginKeyDown processes a physical key going down from the host. When a
// focused view listens for keys and shortcuts are active, it returns a
// pendingKeyDown so the caller can dispatch EventKeyDown asynchronously,
// await consumption without holding surface.mu, and call finishKeyDown.
func (m *mounter) beginKeyDown(key, code string, timeStamp float64) *pendingKeyDown {
	name, modifier := driver.DOMKeyEventName(key, code)
	if name == "" {
		return nil
	}
	physical := code
	if physical == "Unidentified" {
		physical = ""
	}
	slot := keySlot(physical, key, name)
	if m.keys.pressed == nil {
		m.keys.pressed = map[string]string{}
	}
	_, repeat := m.keys.pressed[slot]
	if modifier {
		m.keys.pressed[slot] = name
	} else {
		m.keys.pressed[slot] = ""
	}
	mods := m.keys.modifiers()

	v := m.focused
	if v != nil && m.view(v.id) != v {
		v = nil
	}
	editing := v != nil && v.kind == driver.KindInput
	hears := !editing && v != nil && v.events.Has(driver.EventKeyDown)
	var focusUse driver.KeyUse
	if v != nil {
		focusUse = driver.FocusKeyUse(v.kind, v.props.Role, v.events.Pressable())
	}
	at := keyEventTime(timeStamp, m.wallNow)
	var names []string
	if !modifier {
		names = driver.ShortcutNames(name, mods, m.apple)
	}

	if !editing && (hears || m.keys.heldKeys) {
		var id driver.NodeID
		if hears {
			id = v.id
		}
		if m.keys.held == nil {
			m.keys.held = map[string]heldKey{}
		}
		if _, ok := m.keys.held[slot]; !ok {
			m.keys.held[slot] = heldKey{id: id, name: name, code: physical, modifier: modifier}
		}
		ev := driver.Event{
			Kind:      driver.EventKeyDown,
			ID:        id,
			Text:      name,
			KeyCode:   physical,
			Modifiers: mods,
			Repeat:    repeat,
		}
		if hears && !modifier && len(m.keys.keymap) > 0 && len(m.alerts) == 0 {
			return &pendingKeyDown{
				ev:     ev,
				names:  names,
				focus:  focusUse,
				repeat: repeat,
				at:     at,
			}
		}
		m.h.dispatch(ev)
	}
	if !modifier {
		m.matchShortcut(names, focusUse, repeat, at)
	}
	return nil
}

// finishKeyDown completes a pendingKeyDown after the engine reports whether
// the focused view's OnKeyDown handler consumed the key.
func (m *mounter) finishKeyDown(p *pendingKeyDown, consumed bool) {
	if p == nil {
		return
	}
	if consumed {
		m.keys.matcher.Reset()
		return
	}
	m.matchShortcut(p.names, p.focus, p.repeat, p.at)
}

func (m *mounter) matchShortcut(names []string, focus driver.KeyUse, repeat bool, at time.Time) {
	if len(m.keys.keymap) == 0 || len(m.alerts) > 0 || len(names) == 0 {
		return
	}
	id, consumed := m.keys.matcher.Match(names, focus, repeat, at)
	if !consumed || id == 0 {
		return
	}
	m.h.dispatch(driver.Event{Kind: driver.EventKey, Count: id})
}

// keyUp reports a physical key coming up, pairing it with its down by physical
// code (or normalized key name when no code was given). On macOS, Meta coming
// up also releases every non-modifier key still held, matching the web backend.
func (m *mounter) keyUp(key, code string) {
	name, _ := driver.DOMKeyEventName(key, code)
	physical := code
	if physical == "Unidentified" {
		physical = ""
	}
	slot := keySlot(physical, key, name)
	if slot != "" {
		delete(m.keys.pressed, slot)
	}
	mods := m.keys.modifiers()
	if held, ok := m.keys.held[slot]; ok {
		delete(m.keys.held, slot)
		m.h.dispatch(driver.Event{Kind: driver.EventKeyUp, ID: held.id, Text: held.name, KeyCode: held.code, Modifiers: mods})
	}
	if m.apple && (key == "Meta" || key == "OS" || (key == "" && (code == "MetaLeft" || code == "MetaRight"))) {
		m.releaseKeys(mods, false)
	}
}

// releaseKeys reports every held key coming up, with mods held, and forgets
// them, as when the mini game hides and hears no more ups. With modifiers false
// it leaves modifier keys recorded, whose own ups macOS still sends.
func (m *mounter) releaseKeys(mods driver.Modifiers, modifiers bool) {
	if modifiers {
		m.keys.matcher.Reset()
		clear(m.keys.pressed)
	} else {
		maps.DeleteFunc(m.keys.pressed, func(_ string, mod string) bool {
			return mod == ""
		})
	}
	for _, slot := range slices.Sorted(maps.Keys(m.keys.held)) {
		held := m.keys.held[slot]
		if !modifiers && held.modifier {
			continue
		}
		delete(m.keys.held, slot)
		m.h.dispatch(driver.Event{Kind: driver.EventKeyUp, ID: held.id, Text: held.name, KeyCode: held.code, Modifiers: mods})
	}
}
