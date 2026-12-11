package terminal

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo/base/terminal/internal/vt"
	"github.com/nsgo-dev/nsgo/internal/keystroke"
)

// KeyModes are the terminal modes that change how EncodeKey encodes a key.
type KeyModes struct {
	// ApplicationCursor enables DECCKM (mode 1), encoding cursor keys as
	// SS3 sequences (ESC O A) instead of CSI sequences (ESC [ A).
	ApplicationCursor bool
	// ApplicationKeypad enables DECNKM (mode 66).
	ApplicationKeypad bool
	// ModifyOtherKeys enables xterm modifyOtherKeys mode 2 (CSI > 4 ; 2 m).
	ModifyOtherKeys bool
	// KittyFlags are the Kitty keyboard protocol enhancement flags
	// (disambiguate = 1, report events = 2, alternate keys = 4,
	// report all keys = 8, associated text = 16).
	KittyFlags int
}

// EncodeKey returns the bytes a terminal program receives for a key named as
// core names keys (such as "ctrl+shift+left", "enter", "alt+b" or "a"),
// encoded with modes. It returns nil for an unknown key name or if
// libghostty-vt cannot be loaded.
func EncodeKey(name string, modes KeyModes) []byte {
	ev, ok := keyEvent(name)
	if !ok {
		return nil
	}
	if err := Load(); err != nil {
		return nil
	}
	enc, err := vt.NewKeyEncoder()
	if err != nil {
		return nil
	}
	defer enc.Free()
	enc.SetOptions(vt.KeyEncoderOptions{
		CursorKeyApplication: modes.ApplicationCursor,
		KeypadKeyApplication: modes.ApplicationKeypad,
		ModifyOtherKeys:      modes.ModifyOtherKeys,
		KittyFlags:           uint8(max(0, min(modes.KittyFlags, 0xFF))),
		OptionAsAlt:          true,
	})
	b := enc.Encode(ev)
	if len(b) == 0 {
		return nil
	}
	return bytes.Clone(b)
}

// keyInfo is Ghostty's key for a key core names, and the character it
// types without modifiers, 0 for keys that type none.
type keyInfo struct {
	key vt.Key
	r   rune
}

// keys maps the keys core.Scope.OnKey names to Ghostty's.
var keys = map[string]keyInfo{
	"enter": {vt.KeyEnter, '\r'}, "escape": {vt.KeyEscape, 0}, "backspace": {vt.KeyBackspace, 0},
	"tab": {vt.KeyTab, '\t'}, "space": {vt.KeySpace, ' '}, "delete": {vt.KeyDelete, 0},
	"home": {vt.KeyHome, 0}, "end": {vt.KeyEnd, 0}, "pageup": {vt.KeyPageUp, 0}, "pagedown": {vt.KeyPageDown, 0},
	"left": {vt.KeyArrowLeft, 0}, "right": {vt.KeyArrowRight, 0}, "up": {vt.KeyArrowUp, 0}, "down": {vt.KeyArrowDown, 0},
	"-": {vt.KeyMinus, '-'}, "=": {vt.KeyEqual, '='}, ",": {vt.KeyComma, ','}, ".": {vt.KeyPeriod, '.'},
	"/": {vt.KeySlash, '/'}, ";": {vt.KeySemicolon, ';'}, "'": {vt.KeyQuote, '\''}, "[": {vt.KeyBracketLeft, '['},
	"]": {vt.KeyBracketRight, ']'}, "\\": {vt.KeyBackslash, '\\'}, "`": {vt.KeyBackquote, '`'},
}

func init() {
	for i := range 12 {
		keys["f"+itoa(i+1)] = keyInfo{vt.KeyF1 + vt.Key(i), 0}
	}
	for i := range 10 {
		keys[string(rune('0'+i))] = keyInfo{vt.KeyDigit0 + vt.Key(i), '0' + rune(i)}
	}
	for i := range 26 {
		keys[string(rune('a'+i))] = keyInfo{vt.KeyA + vt.Key(i), 'a' + rune(i)}
	}
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return string(rune('0'+i/10)) + string(rune('0'+i%10))
}

// namedKeys are the keys that type no text, or text the sink must not
// take (Tab moves the focus, Enter submits), which the view binds.
var namedKeys = []string{
	"enter", "escape", "backspace", "tab", "delete", "home", "end", "pageup", "pagedown",
	"left", "right", "up", "down",
	"f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12",
}

// textKeys are the keys that type a character, which the view binds with
// Control, or Alt where Alt is no character's modifier.
var textKeys = func() []string {
	k := []string{"space", "-", "=", ",", ".", "/", ";", "'", "[", "]", "\\", "`"}
	for i := range 10 {
		k = append(k, string(rune('0'+i)))
	}
	for i := range 26 {
		k = append(k, string(rune('a'+i)))
	}
	return k
}()

// parseKey reads a key core names ("ctrl+shift+left") as Ghostty's key,
// the character it types without modifiers, and the modifiers.
func parseKey(name string) (vt.Key, rune, vt.Mods) {
	ev, ok := keyEvent(name)
	if !ok {
		return vt.KeyUnidentified, 0, 0
	}
	return ev.Key, ev.Unshifted, ev.Mods
}

// keyEvent parses a key name as core names keys (or a single ASCII character)
// into a Ghostty key press event. It returns false for an unknown name or
// modifier.
func keyEvent(name string) (vt.KeyEvent, bool) {
	if name == " " {
		return vt.KeyEvent{Action: vt.KeyPress, Key: vt.KeySpace, Text: " ", Unshifted: ' '}, true
	}
	modifiers, raw := keystroke.Split(name)
	if raw == "" {
		return vt.KeyEvent{}, false
	}
	var mods vt.Mods
	for _, m := range modifiers {
		switch strings.ToLower(m) {
		case "shift":
			mods |= vt.ModShift
		case "ctrl", "control":
			mods |= vt.ModCtrl
		case "alt", "option":
			mods |= vt.ModAlt
		case "meta", "cmd", "command":
			mods |= vt.ModSuper
		default:
			return vt.KeyEvent{}, false
		}
	}
	if len(modifiers) == 0 && len(raw) == 1 && 'A' <= raw[0] && raw[0] <= 'Z' {
		k := keys[string(raw[0]-'A'+'a')]
		return vt.KeyEvent{
			Action:    vt.KeyPress,
			Key:       k.key,
			Mods:      vt.ModShift,
			Consumed:  vt.ModShift,
			Text:      raw,
			Unshifted: k.r,
		}, true
	}
	lower := strings.ToLower(raw)
	switch lower {
	case "return":
		lower = "enter"
	case "esc":
		lower = "escape"
	}
	k, ok := keys[lower]
	if !ok {
		if r, size := utf8.DecodeRuneInString(raw); size == len(raw) {
			if vk, unshifted, shifted := keyOfRune(r); vk != vt.KeyUnidentified {
				if shifted {
					mods |= vt.ModShift
				}
				k, ok = keyInfo{vk, unshifted}, true
			}
		}
	}
	if !ok {
		return vt.KeyEvent{}, false
	}
	var text string
	var consumed vt.Mods
	if k.r >= ' ' {
		text = string(k.r)
		if mods&vt.ModShift != 0 {
			if sr, ok := shiftRune(k.r); ok {
				text = string(sr)
			} else {
				text = strings.ToUpper(text)
			}
			if mods == vt.ModShift {
				consumed = vt.ModShift
			}
		}
	}
	return vt.KeyEvent{
		Action:    vt.KeyPress,
		Key:       k.key,
		Mods:      mods,
		Consumed:  consumed,
		Text:      text,
		Unshifted: k.r,
	}, true
}

// keyOfRune returns the key that types r, and whether it takes Shift, on
// a US keyboard, for text that comes without its key, as from the sink.
func keyOfRune(r rune) (vt.Key, rune, bool) {
	if r == ' ' {
		return vt.KeySpace, ' ', false
	}
	if r < 0x80 {
		lower := unicode.ToLower(r)
		if k, ok := keys[string(lower)]; ok && k.r > ' ' {
			return k.key, k.r, lower != r
		}
		if name, ok := shifted[r]; ok {
			return keys[name].key, keys[name].r, true
		}
	}
	return vt.KeyUnidentified, 0, false
}

// shifted are the keys of the symbols Shift types on a US keyboard.
var shifted = map[rune]string{
	'!': "1", '@': "2", '#': "3", '$': "4", '%': "5", '^': "6", '&': "7", '*': "8",
	'(': "9", ')': "0", '_': "-", '+': "=", '<': ",", '>': ".",
	'?': "/", ':': ";", '"': "'", '{': "[", '}': "]", '|': "\\", '~': "`",
}

// shiftRune returns the character Shift types with unshifted on a US keyboard.
func shiftRune(r rune) (rune, bool) {
	if 'a' <= r && r <= 'z' {
		return r - 'a' + 'A', true
	}
	for s, name := range shifted {
		if k, ok := keys[name]; ok && k.r == r {
			return s, true
		}
	}
	return 0, false
}
