package driver

import (
	"slices"
	"strings"
	"time"
)

// KeySequenceTimeout is how long a pending multi-stroke keyboard shortcut
// prefix waits for the next stroke before expiring.
const KeySequenceTimeout = 1500 * time.Millisecond

// HotKeyState is the platform's answer to a global shortcut registration.
type HotKeyState uint8

const (
	// HotKeyPending says the platform has not answered the latest registration.
	HotKeyPending HotKeyState = iota
	// HotKeyRegistered says the shortcut is active.
	HotKeyRegistered
	// HotKeyTaken says another registration owns the combination.
	HotKeyTaken
	// HotKeyUnsupported says the key or the current session cannot provide a global shortcut.
	HotKeyUnsupported
)

func (s HotKeyState) String() string {
	switch s {
	case HotKeyPending:
		return "pending"
	case HotKeyRegistered:
		return "registered"
	case HotKeyTaken:
		return "taken"
	case HotKeyUnsupported:
		return "unsupported"
	default:
		return "unknown"
	}
}

// KeyBinding is one binding of the keymap the platform matches key
// presses against, on the main thread.
type KeyBinding struct {
	// Key is normalized, as NormalizeKey writes it.
	Key string
	// InText fires it while a text input or a web view has the keyboard
	// focus.
	InText bool
	// Repeat fires it again on the auto-repeats of a held key; else they
	// are consumed and fire nothing.
	Repeat bool
	// Yields are the focused controls it gives its key to, a subset of what KeyUsedBy says for the key: it takes no press while such a control has the keyboard focus, which an older binding of the key or the control then takes.
	Yields KeyUse
	// ID names the binding: an in-app binding's (ItemKeymap), which EventKey reports when the platform matches it, or a global shortcut's (ItemHotKeys), which EventHotKey reports. The engine never gives an in-app ID to another binding, so a press matched by a keymap that has since changed runs the binding it matched or none.
	ID uint32
	// Title and Group are localized names for keyboard shortcut discovery.
	Title, Group string
	// Priority asks UIKit to deliver an eligible command before text or
	// focus movement, as a binding with an explicit When takes the key.
	Priority bool
}

// KeyCommands returns the titled single-stroke bindings that currently win
// their key's physical press. names gives the platform's spellings for the
// same press. Multi-stroke shortcuts are omitted because UIKeyCommand only
// represents single-stroke combinations.
func KeyCommands(keymap []KeyBinding, focus KeyUse, names func(string) []string) []KeyBinding {
	var commands []KeyBinding
	for _, b := range keymap {
		if b.Title != "" && !IsMultiStrokeKey(b.Key) {
			if id, _ := FindKey(keymap, names(b.Key), focus, false); id == b.ID {
				commands = append(commands, b)
			}
		}
	}
	return commands
}

// KeyUse is a set of the keys a focused view uses itself, by the kind of view.
type KeyUse uint8

const (
	// KeyUsePress is Return and Space, which press a focused pressable view.
	KeyUsePress KeyUse = 1 << iota
	// KeyUseAdjust is the arrows, Page Up, Page Down, Home and End, which move a focused slider or spin button.
	KeyUseAdjust
	// KeyUseSelect is the arrows, Page Up, Page Down, Home and End, which move the selection or the focus in a focused tab bar, radio group, list, menu or tree.
	KeyUseSelect
	// KeyUseText is the keys a focused text input or web view edits with; InText says whether a binding fires over it.
	KeyUseText
)

// KeyUsedBy returns the focused views that use key, a normalized key, themselves: Return and Space a pressable view, the arrows and the paging keys a slider or a selection. Modified keys are none's.
func KeyUsedBy(key string) KeyUse {
	switch key {
	case "enter", "space":
		return KeyUsePress
	case "up", "down", "left", "right", "home", "end", "pageup", "pagedown":
		return KeyUseAdjust | KeyUseSelect
	}
	return 0
}

// FocusKeyUse returns the keys a focused view uses itself, by its kind, its role and whether it takes presses: a text input or web view its editing keys, a pressable view Return and Space, a slider or spin button its adjusting keys, and a tab bar, radio group, list, menu or tree and their items their moving keys. Each backend's focused view and nsgotest's are read the same way.
func FocusKeyUse(kind ViewKind, role Role, pressable bool) KeyUse {
	var use KeyUse
	if kind == KindInput || kind == KindWeb {
		use |= KeyUseText
	}
	if pressable {
		use |= KeyUsePress
	}
	switch role {
	case RoleAdjustable, RoleSpinButton:
		use |= KeyUseAdjust
	case RoleTab, RoleTabList, RoleRadio, RoleRadioGroup, RoleListbox, RoleOption, RoleMenu, RoleMenuItem,
		RoleMenuItemCheckbox, RoleMenuItemRadio, RoleTree, RoleTreeItem:
		use |= KeyUseSelect
	}
	return use
}

// NormalizeKey returns a single key stroke lowercased with its modifiers in
// the order mod, ctrl, alt, shift, meta; "cmd" and "command" are meta,
// "option" is alt, "control" is ctrl and the key "return" is "enter".
func NormalizeKey(key string) string {
	s := strings.ToLower(strings.ReplaceAll(key, " ", ""))
	if s == "+" {
		return "+"
	}
	var parts []string
	var name string
	if strings.HasSuffix(s, "++") {
		parts = strings.Split(s[:len(s)-2], "+")
		name = "+"
	} else {
		split := strings.Split(s, "+")
		parts = split[:len(split)-1]
		name = split[len(split)-1]
	}
	if name == "return" {
		name = "enter"
	}
	alias := map[string]string{"cmd": "meta", "command": "meta", "option": "alt", "control": "ctrl"}
	var given []string
	for _, m := range parts {
		if a, ok := alias[m]; ok {
			m = a
		}
		given = append(given, m)
	}
	var mods []string
	for _, m := range []string{"mod", "ctrl", "alt", "shift", "meta"} {
		if slices.Contains(given, m) {
			mods = append(mods, m)
		}
	}
	return strings.Join(append(mods, name), "+")
}

// isModifierToken reports whether tok is a modifier name or alias.
func isModifierToken(tok string) bool {
	switch tok {
	case "mod", "ctrl", "control", "alt", "option", "shift", "meta", "cmd", "command":
		return true
	}
	return false
}

// endsWithModifier reports whether token s (already lowercased) ends with a
// modifier name after any "+" prefix, as in "ctrl" or "ctrl+shift".
func endsWithModifier(s string) bool {
	if i := strings.LastIndexByte(s, '+'); i >= 0 {
		s = s[i+1:]
	}
	return isModifierToken(s)
}

// NormalizeKeySequence splits a shortcut string into one or more normalized
// strokes separated by whitespace (such as "ctrl+k ctrl+c" or "g g"). Spaces
// around "+" joining a modifier to its key (such as "ctrl + k") are still read
// as one stroke. An empty or malformed stroke (such as a dangling "ctrl+")
// returns nil.
func NormalizeKeySequence(key string) []string {
	fields := strings.Fields(strings.ToLower(key))
	if len(fields) == 0 {
		return nil
	}
	var raw []string
	for i := 0; i < len(fields); i++ {
		tok := fields[i]
		for i+1 < len(fields) {
			next := fields[i+1]
			if strings.HasSuffix(tok, "+") && tok != "+" && !strings.HasSuffix(tok, "++") {
				tok += next
				i++
				continue
			}
			if strings.HasPrefix(next, "+") && endsWithModifier(tok) {
				tok += next
				i++
				continue
			}
			break
		}
		raw = append(raw, tok)
	}
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		norm := NormalizeKey(tok)
		if !validStroke(norm) || (len(raw) > 1 && isModifierToken(norm)) {
			return nil
		}
		out = append(out, norm)
	}
	return out
}

// NormalizeKeyStrokes normalizes an ordered slice of stroke strings into one
// flat slice of normalized strokes. Each element must produce at least one
// valid stroke; an empty slice, any empty/malformed element, or a bare
// modifier stroke inside a multi-stroke sequence returns nil.
func NormalizeKeyStrokes(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	var out []string
	for _, k := range keys {
		strokes := NormalizeKeySequence(k)
		if len(strokes) == 0 {
			return nil
		}
		out = append(out, strokes...)
	}
	if len(out) > 1 {
		if slices.ContainsFunc(out, isModifierToken) {
			return nil
		}
	}
	return out
}

func validStroke(norm string) bool {
	if norm == "" {
		return false
	}
	if norm == "+" || strings.HasSuffix(norm, "++") {
		return true
	}
	return !strings.HasSuffix(norm, "+")
}

// IsMultiStrokeKey reports whether a normalized KeyBinding.Key holds more than
// one stroke.
func IsMultiStrokeKey(key string) bool {
	return strings.Contains(key, " ")
}

// KeyFirstStroke returns the first stroke of a normalized KeyBinding.Key.
func KeyFirstStroke(key string) string {
	if first, _, ok := strings.Cut(key, " "); ok {
		return first
	}
	return key
}

// FiresOver reports whether the binding takes a press while the view with the keyboard focus uses the keys focus says: not from a text input or web view unless InText, nor from a control whose keys it Yields.
func (b KeyBinding) FiresOver(focus KeyUse) bool {
	return (focus&KeyUseText == 0 || b.InText) && focus&b.Yields == 0
}

// FindKey says what a single key press does with keymap: names are the press's normalized names (with "mod" and with the literal modifier), focus the keys the view with the keyboard focus uses itself (FocusKeyUse, KeyUseText alone for a backend that knows only whether a text input or web view has it), and repeat whether it is a held key's auto-repeat. A binding takes no press from a focused text input or web view unless InText, nor from a focused control whose keys it Yields. It returns the ID of the binding that fires, or 0, and whether the press is consumed: a binding fires, a multi-stroke prefix shadows older bindings, or a held key's repeat is taken by a binding that fires once.
func FindKey(keymap []KeyBinding, names []string, focus KeyUse, repeat bool) (id uint32, consumed bool) {
	for _, b := range slices.Backward(keymap) {
		first := KeyFirstStroke(b.Key)
		if !slices.Contains(names, first) || !b.FiresOver(focus) {
			continue
		}
		if IsMultiStrokeKey(b.Key) {
			return 0, true
		}
		if repeat && !b.Repeat {
			return 0, true
		}
		return b.ID, true
	}
	return 0, false
}

// KeyMatcher matches key presses against a surface's current keymap, tracking
// pending prefixes of multi-stroke shortcuts (bindings whose Key holds
// space-separated normalized strokes such as "ctrl+k ctrl+c").
// The zero value is ready to use.
type KeyMatcher struct {
	keys    []KeyBinding
	strokes [][]string
	pending []uint32
	depth   int
	at      time.Time
}

// SetKeymap replaces the active keymap. Any pending multi-stroke candidates
// whose bindings are no longer present in keys are dropped; if none remain,
// the pending prefix state is cleared immediately.
func (m *KeyMatcher) SetKeymap(keys []KeyBinding) {
	m.keys = slices.Clone(keys)
	if cap(m.strokes) < len(keys) {
		m.strokes = make([][]string, len(keys))
	} else {
		m.strokes = m.strokes[:len(keys)]
	}
	for i, b := range keys {
		if IsMultiStrokeKey(b.Key) {
			m.strokes[i] = strings.Split(b.Key, " ")
		} else if b.Key != "" {
			m.strokes[i] = []string{b.Key}
		} else {
			m.strokes[i] = nil
		}
	}
	if m.depth == 0 {
		return
	}
	kept := m.pending[:0]
	for _, id := range m.pending {
		i := slices.IndexFunc(m.keys, func(b KeyBinding) bool { return b.ID == id })
		if i >= 0 && len(m.strokes[i]) > m.depth {
			kept = append(kept, id)
		}
	}
	m.pending = kept
	if len(m.pending) == 0 {
		m.Reset()
	}
}

// Reset clears any pending multi-stroke prefix state.
func (m *KeyMatcher) Reset() {
	m.pending = m.pending[:0]
	m.depth = 0
	m.at = time.Time{}
}

// Pending reports whether a multi-stroke prefix is currently active at now.
func (m *KeyMatcher) Pending(now time.Time) bool {
	if m.depth == 0 {
		return false
	}
	if !now.IsZero() && !m.at.IsZero() && now.Sub(m.at) >= KeySequenceTimeout {
		return false
	}
	return true
}

func isBareModifier(names []string) bool {
	for _, n := range names {
		switch n {
		case "shift", "ctrl", "alt", "meta", "mod":
		default:
			return false
		}
	}
	return len(names) > 0
}

// Match matches a key press against the current keymap, advancing, completing,
// expiring or cancelling any pending multi-stroke prefix.
//
// Resolution rules:
//   - Bare modifier presses do not advance, cancel or consume a pending prefix.
//   - If a pending prefix has reached KeySequenceTimeout since its last
//     matched stroke, it expires and the press is matched fresh.
//   - Auto-repeats while a prefix is pending are consumed without advancing or
//     cancelling the sequence.
//   - At every stroke (first or subsequent), the newest active eligible
//     binding matching the strokes entered so far decides: a complete binding
//     fires its ID and clears pending state; a longer binding consumes the
//     stroke and advances pending state with all matching longer candidates.
//   - While a prefix is pending and at least one candidate still fires over
//     focus, any non-matching stroke (including Escape when no candidate
//     expects Escape) cancels the pending sequence and is consumed without
//     dispatching any binding. If no candidate can fire over the current focus
//     anymore, the stale prefix is cleared and the press is matched fresh.
func (m *KeyMatcher) Match(names []string, focus KeyUse, repeat bool, now time.Time) (id uint32, consumed bool) {
	if len(m.keys) == 0 || len(names) == 0 || isBareModifier(names) {
		return 0, false
	}
	if m.depth > 0 && !now.IsZero() && !m.at.IsZero() && now.Sub(m.at) >= KeySequenceTimeout {
		m.Reset()
	}
	if m.depth > 0 {
		if repeat {
			return 0, true
		}
		anyEligible := false
		for i, b := range slices.Backward(m.keys) {
			if !slices.Contains(m.pending, b.ID) || !b.FiresOver(focus) {
				continue
			}
			anyEligible = true
			s := m.strokes[i]
			if len(s) <= m.depth || !slices.Contains(names, s[m.depth]) {
				continue
			}
			if len(s) == m.depth+1 {
				m.Reset()
				return b.ID, true
			}
			// Advance to the next prefix depth with all still-matching longer candidates.
			next := make([]uint32, 0, len(m.pending))
			for j, cand := range m.keys {
				if !slices.Contains(m.pending, cand.ID) || !cand.FiresOver(focus) {
					continue
				}
				cs := m.strokes[j]
				if len(cs) > m.depth+1 && slices.Contains(names, cs[m.depth]) {
					next = append(next, cand.ID)
				}
			}
			m.pending = next
			m.depth++
			m.at = now
			return 0, true
		}
		m.Reset()
		if anyEligible {
			return 0, true
		}
		// Focus moved somewhere none of the pending candidates can fire over;
		// clear the stale prefix and let this press match fresh.
	}
	for i, b := range slices.Backward(m.keys) {
		s := m.strokes[i]
		if len(s) == 0 || !slices.Contains(names, s[0]) || !b.FiresOver(focus) {
			continue
		}
		if len(s) == 1 {
			if repeat && !b.Repeat {
				return 0, true
			}
			return b.ID, true
		}
		if repeat {
			return 0, true
		}
		m.pending = m.pending[:0]
		for j, cand := range m.keys {
			cs := m.strokes[j]
			if len(cs) > 1 && slices.Contains(names, cs[0]) && cand.FiresOver(focus) {
				m.pending = append(m.pending, cand.ID)
			}
		}
		m.depth = 1
		m.at = now
		return 0, true
	}
	return 0, false
}

// MenuShortcut finds the enabled item of entries or of their enabled submenus that takes a shortcut of names where the focus is, a role's own where it has none, as the platforms read them: on a Mac every item's, elsewhere all but the editing roles', whose keys the focused field handles itself, and on Windows and Linux none whose role their menus leave out (MenuRoleUnsupported, with speak saying whether the platform can speak). On a Mac the first such item in menu order takes the key, as AppKit's menu does; Windows and Linux try the press's names in order and take the first item registered for that spelling. A disabled item takes nothing, and on a Mac it keeps the key from the items after it too, as AppKit stops at the first key equivalent that matches. While editing (a text input or web view has the focus), a NotInText item takes nothing and keeps its key from the items after it, since each desktop stops at it: macOS disables it during the key press, and Windows and Linux keep the first item of each shortcut. Linux offers no key pressed without Control, Alt or a logo key to the menu while editing.
func MenuShortcut(entries []MenuEntry, names []string, os OS, editing, speak bool) (MenuEntry, bool) {
	if os == OSLinux && editing && !slices.ContainsFunc(names, commandKey) {
		return MenuEntry{}, false
	}
	if os != OSMacOS {
		return menuShortcutByName(entries, names, os, editing, speak)
	}
	e, ok, _ := menuShortcut(entries, names, editing)
	return e, ok
}

// menuShortcutByName follows Windows and Linux, which register the first enabled item of each spelling and then try the press's spellings in order.
func menuShortcutByName(entries []MenuEntry, names []string, os OS, editing, speak bool) (MenuEntry, bool) {
	items := map[string]MenuEntry{}
	kept := map[string]bool{}
	var visit func([]MenuEntry)
	visit = func(entries []MenuEntry) {
		for _, e := range entries {
			switch {
			case e.Separator, e.Disabled, MenuRoleUnsupported(e.Role, os, speak):
			case len(e.Items) > 0:
				visit(e.Items)
			case e.Role.EditsText():
			default:
				shortcut := MenuShortcutKey(e, false)
				if shortcut == "" || kept[shortcut] {
					continue
				}
				if editing && e.NotInText {
					kept[shortcut] = true
					continue
				}
				if _, taken := items[shortcut]; !taken {
					items[shortcut] = e
				}
			}
		}
	}
	visit(entries)
	for _, name := range names {
		if e, ok := items[name]; ok {
			return e, true
		}
	}
	return MenuEntry{}, false
}

// MenuRoleUnsupported reports whether os's menus leave out an item of role, which then takes no key: Windows and Linux leave out macOS's own roles (About, Hide, Hide Others, Show All, Services and Bring All to Front), and the Speech items where nothing speaks (speak, Env.CanSpeak).
func MenuRoleUnsupported(role MenuRole, os OS, speak bool) bool {
	return os != OSMacOS && (role == MenuAbout || role == MenuHide || role == MenuHideOthers || role == MenuShowAll ||
		role == MenuServices || role == MenuBringAllToFront ||
		(role == MenuStartSpeaking || role == MenuStopSpeaking) && !speak)
}

// MenuShortcutKey returns an item's shortcut, or its role's when it has none, normalized as key bindings are.
func MenuShortcutKey(e MenuEntry, mac bool) string {
	if e.Shortcut != "" {
		return e.Shortcut
	}
	return NormalizeKey(e.Role.Shortcut(mac))
}

// commandKey reports whether the normalized key is pressed with Control, Alt or a logo key, Shift not counting.
func commandKey(key string) bool {
	parts := strings.Split(key, "+")
	return slices.ContainsFunc(parts[:len(parts)-1], func(m string) bool { return m == "mod" || m == "ctrl" || m == "alt" || m == "meta" })
}

// menuShortcut is MenuShortcut on a Mac, also reporting whether an item ended the search: AppKit stops at the first key equivalent that matches, a disabled item's or, while editing, a NotInText one's.
func menuShortcut(entries []MenuEntry, names []string, editing bool) (found MenuEntry, ok, stopped bool) {
	for _, e := range entries {
		shortcut := MenuShortcutKey(e, true)
		has := shortcut != "" && slices.Contains(names, shortcut)
		switch {
		case e.Separator:
		case len(e.Items) > 0:
			if e.Disabled {
				continue
			}
			if found, ok, stopped := menuShortcut(e.Items, names, editing); ok || stopped {
				return found, ok, stopped
			}
		case e.Disabled, e.NotInText && editing:
			if has {
				return MenuEntry{}, false, true
			}
		case has:
			return e, true, false
		}
	}
	return MenuEntry{}, false, false
}
