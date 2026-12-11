package driver

import (
	"errors"
	"math"
	"sync/atomic"
	"unicode/utf16"
)

// ErrKeyboardUnsupported is returned by platform keyboard hosts on targets
// without system keyboard extension support.
var ErrKeyboardUnsupported = errors.New("keyboard: unsupported on this target")

// KeyboardMode identifies the host platform's system keyboard presentation model.
type KeyboardMode uint8

const (
	// KeyboardModePanel is a desktop system input method (macOS InputMethodKit,
	// Linux IBus) that intercepts hardware keys and optionally shows a floating
	// non-activating panel anchored near the active caret.
	KeyboardModePanel KeyboardMode = iota
	// KeyboardModeEmbedded is a mobile keyboard extension (iOS UIInputViewController)
	// hosted directly inside the system on-screen keyboard region.
	KeyboardModeEmbedded
)

// KeyboardInputKind classifies the focused host text field's expected content.
type KeyboardInputKind uint8

const (
	KeyboardInputDefault KeyboardInputKind = iota
	KeyboardInputASCII
	KeyboardInputNumbersAndPunctuation
	KeyboardInputURL
	KeyboardInputNumberPad
	KeyboardInputPhonePad
	KeyboardInputEmail
	KeyboardInputDecimalPad
	KeyboardInputWebSearch
)

// KeyboardReturnKey describes the action label requested by the focused host field.
type KeyboardReturnKey uint8

const (
	KeyboardReturnDefault KeyboardReturnKey = iota
	KeyboardReturnGo
	KeyboardReturnJoin
	KeyboardReturnNext
	KeyboardReturnRoute
	KeyboardReturnSearch
	KeyboardReturnSend
	KeyboardReturnDone
	KeyboardReturnContinue
)

// KeyboardAutocapitalization describes the focused host field's capitalization hint.
type KeyboardAutocapitalization uint8

const (
	KeyboardAutocapNone KeyboardAutocapitalization = iota
	KeyboardAutocapWords
	KeyboardAutocapSentences
	KeyboardAutocapAllCharacters
)

// KeyboardTraits describes the focused host text field and extension capabilities.
type KeyboardTraits struct {
	Kind                    KeyboardInputKind
	ReturnKey               KeyboardReturnKey
	Autocapitalization      KeyboardAutocapitalization
	Secure                  bool
	DarkAppearance          bool
	HasFullAccess           bool
	NeedsInputModeSwitchKey bool
}

// KeyboardDocumentContext is a snapshot of the text surrounding the host caret.
type KeyboardDocumentContext struct {
	Before   string
	After    string
	Selected string
	HasText  bool
}

// KeyboardKeyEvent is a hardware key event intercepted by a system input method.
type KeyboardKeyEvent struct {
	Key       string
	Text      string
	Code      string
	Modifiers Modifiers
	Repeat    bool
	Release   bool
}

// KeyboardProxy connects one input-method session to the platform's active text client.
// Every method must be safe to call from both the UI engine goroutine and platform callbacks.
type KeyboardProxy interface {
	Mode() KeyboardMode
	InsertText(text string)
	DeleteBackward(count int)
	SetMarkedText(text string, selectedLocation, selectedLength int)
	UnmarkText()
	AdjustCursor(offset int)
	DocumentContext() KeyboardDocumentContext
	Traits() KeyboardTraits
	CursorRect() Bounds
	SetHeight(height Points)
	ShowPanel(size Size)
	HidePanel()
	AdvanceToNextInputMode()
	Dismiss()
}

// KeyboardSessionHandler receives lifecycle, context and hardware-key callbacks from
// the platform keyboard host. Nil callbacks are ignored.
type KeyboardSessionHandler struct {
	OnActivate          func()
	OnDeactivate        func()
	OnContextChange     func()
	OnCursorRectChange  func(rect Bounds)
	OnKey               func(ev KeyboardKeyEvent) bool
	OnCommitComposition func()
	OnReset             func()
}

// KeyboardRuntimeOptions carries process-wide options passed to a platform keyboard host.
type KeyboardRuntimeOptions struct {
	ID               string
	Name             string
	Appearance       Appearance
	DefaultHeight    Points
	DefaultPanelSize Size
	Fonts            []string
	DataDir          string
	OnError          func(error)
}

// KeyboardBindResult holds the bound view builder (func(*core.Scope) core.Node,
// typed as any to keep core out of driver), session callbacks, and a setter that
// connects the view's Scope.Post dispatcher once mounted.
type KeyboardBindResult struct {
	View     any
	Handler  KeyboardSessionHandler
	BindPost func(post func(func()))
}

// KeyboardBinder binds a keyboard.Factory to a platform or test KeyboardProxy.
type KeyboardBinder func(factory any, proxy KeyboardProxy) (KeyboardBindResult, bool)

// KeyboardBinderWithOptions binds a keyboard.Factory using explicit runtime
// options (used by nsgo.RunKeyboard).
type KeyboardBinderWithOptions func(factory any, proxy KeyboardProxy, opts KeyboardRuntimeOptions) (KeyboardBindResult, bool)

var (
	keyboardBinder     atomic.Pointer[KeyboardBinder]
	keyboardBinderOpts atomic.Pointer[KeyboardBinderWithOptions]
)

// RegisterKeyboardBinder registers package keyboard's session binder for
// nsgotest and nsgo.RunKeyboard.
func RegisterKeyboardBinder(fn KeyboardBinder, withOpts KeyboardBinderWithOptions) {
	keyboardBinder.Store(&fn)
	keyboardBinderOpts.Store(&withOpts)
}

// BindKeyboardSession invokes the registered keyboard binder for factory and proxy.
func BindKeyboardSession(factory any, proxy KeyboardProxy) (KeyboardBindResult, bool) {
	p := keyboardBinder.Load()
	if p == nil || *p == nil {
		return KeyboardBindResult{}, false
	}
	return (*p)(factory, proxy)
}

// KeyboardOptionsResolver turns []keyboard.Option into KeyboardRuntimeOptions.
type KeyboardOptionsResolver func(rawOpts any) (KeyboardRuntimeOptions, bool)

var keyboardOptsResolver atomic.Pointer[KeyboardOptionsResolver]

// RegisterKeyboardOptionsResolver registers package keyboard's option resolver.
func RegisterKeyboardOptionsResolver(fn KeyboardOptionsResolver) {
	keyboardOptsResolver.Store(&fn)
}

// ResolveKeyboardOptions resolves []keyboard.Option into KeyboardRuntimeOptions.
func ResolveKeyboardOptions(rawOpts any) (KeyboardRuntimeOptions, bool) {
	p := keyboardOptsResolver.Load()
	if p == nil || *p == nil {
		return KeyboardRuntimeOptions{}, false
	}
	return (*p)(rawOpts)
}

// BindKeyboardSessionWithOptions invokes the registered keyboard binder with opts.
func BindKeyboardSessionWithOptions(factory any, proxy KeyboardProxy, opts KeyboardRuntimeOptions) (KeyboardBindResult, bool) {
	p := keyboardBinderOpts.Load()
	if p == nil || *p == nil {
		return KeyboardBindResult{}, false
	}
	return (*p)(factory, proxy, opts)
}

// PlaceKeyboardPanel computes a top-left screen frame for a floating candidate or
// virtual-keyboard panel of size panel anchored near cursor within screen.
// It prefers placing the panel directly below cursor separated by margin, flips above
// cursor when there is not enough space below (and more room above), and clamps the
// frame inside screen.
func PlaceKeyboardPanel(cursor, screen Bounds, panel Size, margin Points) Bounds {
	w := Points(math.Max(0, float64(panel.Width)))
	h := Points(math.Max(0, float64(panel.Height)))
	if margin < 0 {
		margin = 0
	}
	if screen.Size.Width <= 0 || screen.Size.Height <= 0 {
		x := cursor.Origin.X
		y := cursor.Origin.Y + cursor.Size.Height + margin
		return Bounds{Origin: Point{X: x, Y: y}, Size: Size{Width: w, Height: h}}
	}

	minX := screen.Origin.X
	maxX := screen.Origin.X + screen.Size.Width - w
	minY := screen.Origin.Y
	maxY := screen.Origin.Y + screen.Size.Height - h

	x := max(min(cursor.Origin.X, maxX), minX)

	belowY := cursor.Origin.Y + cursor.Size.Height + margin
	aboveY := cursor.Origin.Y - margin - h
	y := belowY
	if belowY+h > screen.Origin.Y+screen.Size.Height {
		if aboveY >= minY || (cursor.Origin.Y-minY) > (screen.Origin.Y+screen.Size.Height-(cursor.Origin.Y+cursor.Size.Height)) {
			y = aboveY
		}
	}
	y = max(min(y, maxY), minY)

	return Bounds{
		Origin: Point{X: x, Y: y},
		Size:   Size{Width: w, Height: h},
	}
}

// ClampMarkedSelection clamps a marked-text selection range (in UTF-16 code
// units) to [0, utf16Len(text)]. Negative location or length places a collapsed
// caret at the end of text.
func ClampMarkedSelection(text string, loc, length int) (int, int) {
	n := UTF16Len(text)
	if loc < 0 || length < 0 {
		return n, 0
	}
	loc = min(loc, n)
	if loc+length > n {
		length = n - loc
	}
	return loc, length
}

// UTF16ToRuneOffset converts a UTF-16 code-unit offset in text into a rune
// (character) offset, clamped to [0, runeCount(text)]. Offsets that fall inside
// a surrogate pair round down to that rune's start.
func UTF16ToRuneOffset(text string, utf16Offset int) int {
	if utf16Offset <= 0 {
		return 0
	}
	units := 0
	runes := 0
	for _, r := range text {
		next := units + utf16.RuneLen(r)
		if next > utf16Offset {
			return runes
		}
		units = next
		runes++
	}
	return runes
}
