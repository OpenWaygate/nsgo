package terminal

import (
	"bytes"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo/base/terminal/internal/vt"
	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/i18n"
)

// View shows a terminal and takes its keyboard. Its size sets the
// terminal's, in cells of its font; a press gives it the keyboard focus.
// A terminal shows in one view at a time.
//
// The screen is a canvas. A vertical Scroll over it is the hit layer:
// the wheel, the touchpad, a finger and the scroll bar move through the
// scrollback, and a press and a drag select (two presses a word, three a
// line, Shift extends), a long press of a finger a word. An invisible
// text input at the cursor, the sink, takes typed text and input methods;
// the keys that type no text are bound while it has the focus. Copy is
// Command+C on Apple platforms and Control+Shift+C elsewhere; paste
// Command+V, or Control+Shift+V; Ref gives them to the app's menus.
//
// Links, programs' hyperlinks (OSC 8), URLs printed as text and existing
// local paths, underline faintly under the mouse, fully with a hand with
// Command held, or Control off Apple platforms. A modifier-click calls
// OnOpenLink first when set; if nil or it returns false, URLs accepted by
// core.CheckLinkURL (http, https, mailto, tel, the app's nsgo.yaml
// url_schemes, and LinkSchemes) open with Scope.OpenURL and existing local
// paths open with Scope.OpenFile. Relative paths use the shell's OSC 7
// directory, or Options.Dir before a local shell reports one.
//
// On touch screens a bar of the keys software keyboards lack shows over
// the keyboard while the view has the focus, and the grid keeps to what
// the keyboard leaves of the view.
type View struct {
	Terminal *Terminal
	// AllowClipboardRead and AllowClipboardWrite permit program-initiated reads and writes (OSC 52 / Kitty), denied by default. Apps own consent UI. An explicit user paste independently offers only its text/PNG snapshot.
	AllowClipboardRead, AllowClipboardWrite bool
	// Font is the terminal's font: the platform's fixed-pitch font at 13
	// points when its family and size are unset. Bold and italic text
	// take its variants.
	Font core.Font
	// Theme colors the terminal in light appearances, and DarkTheme in
	// dark ones; LightTheme and DarkTheme when nil.
	Theme, DarkTheme *Theme
	// Padding is the room around the grid: 6 points across and 4 down
	// when zero, none when negative.
	Padding Padding
	// PaddingColor chooses the background outside the grid.
	PaddingColor PaddingColor
	// MinimumContrast is the minimum text-to-cell contrast ratio, 1 to
	// 21. Zero preserves colors. Graphics, emoji and images are unchanged.
	MinimumContrast float64
	// AutoFocus gives the view the keyboard focus as it mounts.
	AutoFocus bool
	// Transparent leaves the terminal's default background undrawn, so
	// what is behind the view shows through.
	Transparent bool
	// HideIndicator hides the scroll bar; the scrollback still scrolls.
	HideIndicator bool
	// NoLinkHighlight disables the hover underline on OSC 8 hyperlinks,
	// detected URLs, and local paths. Modifier-click link activation remains
	// independent.
	NoLinkHighlight bool
	// OptionAsMeta makes Option-modified character keys send Meta/ESC-prefixed
	// sequences on Apple platforms instead of typing composed or accented
	// characters. False preserves the default macOS text-input behavior.
	OptionAsMeta bool
	// Cols and Rows, when positive, override the grid size derived from the
	// view's pixel bounds and apply to the backing PTY. Either axis may be set
	// independently; zero sizes that axis automatically to fit the view.
	Cols, Rows int
	// Keybinds override the terminal's defaults while its input is focused. They use core's key names and Ghostty's actions; later entries win.
	Keybinds []Keybind
	// PassKeys lists single shortcuts the terminal leaves to the app. It skips
	// terminal bindings, including Keybinds, that start with those shortcuts.
	// Use core's key names; mod is Command on Apple keyboards and Control elsewhere.
	PassKeys []string
	// RightClickAction is ContextMenu by default. RightClickIgnore leaves secondary clicks to an enclosing app menu.
	RightClickAction RightClickAction
	// MenuClass and MenuStyle style the default context menu's surface; MenuItemClass and MenuItemStyle style its four items; MenuItemLeading supplies an optional leading node per action. A part's StyleFunc merges over its Style and follows the signals it reads.
	MenuClass         string
	MenuStyle         core.Style
	MenuStyleFunc     func() core.Style
	MenuItemClass     string
	MenuItemStyle     core.Style
	MenuItemStyleFunc func() core.Style
	MenuItemLeading   func(cx *core.Scope, action Action) core.Node
	// MouseReporting allows programs to capture the mouse when they request it; nil means true. Turning it off leaves selection and scrolling to the view. Shift also bypasses mouse capture for selection.
	MouseReporting func() bool
	// MouseScrollMultiplier scales wheel reports and alternate-screen arrow keys, separately for touchpads and discrete wheels. It does not change the platform's ordinary scrollback scrolling.
	MouseScrollMultiplier MouseScrollMultiplier
	// Class is Tailwind CSS classes, as core.View's, under Style.
	Class string
	Style core.Style
	Label string
	// TestID names the view, and with a suffix its parts for tests: the
	// screen "-screen", the key bar's keys "-key-" and the key's name.
	TestID  string
	OnFocus func()
	OnBlur  func()
	// OnSizeChange receives the size of the screen in cells as the view
	// sets it.
	OnSizeChange func(cols, rows int)
	// OnOpenLink, when set, sees an activated link first. Returning true means
	// the app handled it; false falls back to Scope.OpenFile for local paths
	// and Scope.OpenURL for URLs allowed by core.CheckLinkURL (http, https,
	// mailto, tel, the app's nsgo.yaml url_schemes, and LinkSchemes).
	OnOpenLink func(Link) bool
	// LinkSchemes are additional URL schemes the terminal opens with
	// Scope.OpenURL beyond http, https, mailto, tel, and the app's
	// url_schemes. Schemes refused by core.CheckURL (such as javascript:,
	// file:, search-ms: or ms-msdt:) are never opened via Scope.OpenURL.
	LinkSchemes []string
	// Ref, when set, is bound to the view as it mounts.
	Ref *Ref

	// KeyBarKeys are the keys of the bar over a touch screen's keyboard,
	// as core names them ("escape", "ctrl", "left") or characters ("|"):
	// DefaultKeyBar when nil. NoKeyBar shows none.
	KeyBarKeys []string
	NoKeyBar   bool
	// KeyBarClass and KeyBarStyle style the bar, a horizontal Scroll;
	// KeyClass and KeyStyle each key, with KeyOnClass and KeyOnStyle over
	// them while Control or Alt is latched for the next key. A part's
	// StyleFunc merges over its Style and follows the signals it reads.
	KeyBarClass     string
	KeyBarStyle     core.Style
	KeyBarStyleFunc func() core.Style
	KeyClass        string
	KeyStyle        core.Style
	KeyStyleFunc    func() core.Style
	KeyOnClass      string
	KeyOnStyle      core.Style
	KeyOnStyleFunc  func() core.Style
}

// Padding is the room around a terminal's grid, in points (View.Padding).
type Padding struct{ X, Y core.Points }

// Render implements core.Node.
func (p View) Render(cx *core.Scope) core.Node {
	v := &view{p: p, t: p.Terminal, cx: cx,
		rev: core.NewSignal(cx, 0), sink: core.NewSignal(cx, ""), composing: core.NewSignal(cx, ""),
		focused: core.NewSignal(cx, false), content: core.NewSignal(cx, core.Points(0)),
		caret: core.NewSignal(cx, core.Point{}), sinkRef: &core.Ref{}, scrollRef: &core.Ref{},
		selected: core.NewSignal(cx, false), ctrlOn: core.NewSignal(cx, false), altOn: core.NewSignal(cx, false),
		linkOn:   core.NewSignal(cx, false),
		fontSize: core.NewSignal(cx, configuredFontSize(p.Font)),
		gridSize: core.NewSignal(cx, [2]int{clampGridDim(p.Cols), clampGridDim(p.Rows)}),
		bounds:   core.NewSignal(cx, core.Bounds{}), rootRef: &core.Ref{}}
	v.cursorBlink()
	if p.Ref != nil {
		p.Ref.v = v
		cx.Cleanup(func() {
			if p.Ref.v == v {
				p.Ref.v = nil
			}
		})
	}
	v.cellW, v.cellH = 8, 16
	if v.t != nil {
		v.bindClipboard()
		draw := func() {
			if !v.pending.Swap(true) {
				cx.Post(func() {
					if v.lastSize == (core.Size{}) {
						v.pending.Store(false)
					}
					v.rev.Update(func(n int) int { return n + 1 })
				})
			}
		}
		v.t.draw.Store(&draw)
		cx.Cleanup(func() {
			v.t.draw.CompareAndSwap(&draw, nil)
			v.t.mu.Lock()
			if v.gesture != nil {
				v.gesture.Free(v.t.term)
			}
			if v.keys != nil {
				v.keys.Free()
			}
			if v.mouse != nil {
				v.mouse.Free()
			}
			v.t.mu.Unlock()
		})
	}
	style := p.Style
	if style.Position == 0 {
		style.Position = core.Relative
	}
	style.Overflow = core.Hidden
	fill := core.Style{Position: core.Absolute, Left: core.Pt(0), Top: core.Pt(0), Right: core.Pt(0), Bottom: core.Pt(0)}
	return core.View{
		Class: p.Class, Style: style, TestID: p.TestID, Ref: v.rootRef,
		OnLayout: func(core.Bounds) {
			if b, ok := v.rootRef.Bounds(); ok {
				v.bounds.Set(b)
			}
		},
		Children: v.withContextMenu([]core.Node{
			// The grid and the key bar keep above a software keyboard.
			core.View{StyleFunc: func() core.Style {
				return core.Style{Position: core.Absolute, Left: core.Pt(0), Top: core.Pt(0), Right: core.Pt(0), Bottom: core.Pt(v.keyboardOverlap())}
			}, Children: []core.Node{
				core.View{Style: core.Style{FlexGrow: 1, FlexShrink: core.Shrink(1), MinHeight: core.Pt(0), Position: core.Relative, Overflow: core.Hidden}, Children: []core.Node{
					core.Canvas{Style: fill, Draw: v.draw},
					core.Scroll{
						Ref: v.scrollRef, Style: fill, TestID: v.testID("scroll"), OnScroll: v.scrolled, Behavior: keepKeyboard,
						HideIndicator: p.HideIndicator,
						Children:      []core.Node{v.hitView()},
					},
					v.sinkView(),
				}},
				v.keyBar(),
			}},
			// Keys go to an input method while it composes.
			core.Show{When: func() bool { return v.focused.Get() && v.composing.Get() == "" }, Then: func(cx *core.Scope) core.Node {
				v.bindKeys(cx)
				return nil
			}},
		}),
	}
}

// view is a View's state, on the engine's goroutine.
type view struct {
	graphics   []graphic
	imageCache map[uint32]graphicImage
	// searched is the status OnSearch was last told; matches are the
	// search's spans the viewport shows, in matchBuf's memory.
	searched SearchStatus
	matches  []matchSpan
	matchBuf []vt.Selection

	p  View
	t  *Terminal
	cx *core.Scope
	// rev changes when the terminal asks for a frame; pending is a frame
	// asked for and not yet posted.
	rev       *core.Signal[int]
	pending   atomic.Bool
	clipboard *clipboardHost
	// sink is what the sink holds, composing what an input method
	// composes in it, and sent the sink's text the program has.
	sink, composing *core.Signal[string]
	sent            string
	focused         *core.Signal[bool]
	cursor          *core.Signal[vt.Cursor]
	cursorAlpha     *core.AnimatedValue
	fontSize        *core.Signal[core.Points]
	gridSize        *core.Signal[[2]int]
	// content is the scroll layer's height, caret the sink's place.
	content            *core.Signal[core.Points]
	caret              *core.Signal[core.Point]
	sinkRef, scrollRef *core.Ref
	// selected says whether text is selected (Ref.Selected); ctrlOn and
	// altOn are Control and Alt latched on the key bar for the next key.
	selected, ctrlOn, altOn *core.Signal[bool]
	// bounds is the view's frame in the surface, for the keyboard.
	bounds  *core.Signal[core.Bounds]
	rootRef *core.Ref
	// link is the link under the mouse, hover the cell of the viewport the
	// mouse is over while hovered, armed that the key opening links is
	// held, linkOn that the mouse shows a hand as a press would open link,
	// and pressedLink the link a press opens as it ends there.
	link                         link
	hover                        [2]int
	hovered                      bool
	armed                        bool
	linkOn                       *core.Signal[bool]
	pressedLink                  Link
	promptPress                  gridCell
	promptPressed, promptDragged bool

	// The grid as the last drawing laid it out, in points.
	cellW, cellH, padX, padY float32
	cols, rows               int
	reported                 [2]int // the size OnSizeChange last had
	ratio                    float32
	lastSize                 core.Size
	// scrollY is the scroll layer's offset; setY the one the view last
	// scrolled it to, whose report it ignores as it ignores stale ones.
	scrollY, setY     float64
	wantScrollRow     int
	scrollPostPending bool
	// rowCache retains precomputed row spans, runs, and decorations across
	// frames using RenderState dirty tracking.
	rowCache    []cachedRow
	cacheKey    rowCacheKey
	rowsRebuilt int
	// paintHook, when non-nil in tests, runs inside draw after t.mu is
	// released and before painting finishes.
	paintHook func()

	// Guarded by the terminal's mu.
	keys  *vt.KeyEncoder
	mouse *vt.MouseEncoder
	// mouseHeld are the buttons whose press was reported to the program.
	mouseHeld      uint8
	wheelX, wheelY float64
	gesture        *vt.Gesture
	selecting      bool
	extending      bool
	// lastMouse is where the pointer was in the scroll layer's content
	// while it selects.
	lastMouse core.Point
}

// font returns the font of a variant: bold, italic.
func (v *view) font(bold, italic bool) core.Font {
	f := v.p.Font
	if f.Family == "" {
		f.Family = core.FontMonospace
	}
	if f.Size == 0 {
		f.Size = 13
	}
	if v.fontSize != nil {
		f.Size = v.fontSize.Get()
	}
	if bold {
		f.Weight = core.FontWeightBold
	}
	f.Italic = f.Italic || italic
	return f
}

func (v *view) theme(dark bool) *Theme {
	if dark {
		if v.p.DarkTheme != nil {
			return v.p.DarkTheme
		}
		return defaultTheme(true)
	}
	if v.p.Theme != nil {
		return v.p.Theme
	}
	return defaultTheme(false)
}

// clampGridDim clamps an explicit grid dimension to libghostty-vt's uint16
// range, returning 0 for automatic sizing when n <= 0.
func clampGridDim(n int) int {
	if n <= 0 {
		return 0
	}
	return min(n, 0xFFFF)
}

// layout sizes the grid for the canvas's size, applying any explicit Cols/Rows
// override, and returns the primary font's text metrics.
func (v *view) layout(d *core.Drawing, size core.Size) core.TextMetrics {
	f := v.font(false, false)
	m := d.TextMetrics("M", f)
	v.cellW = max(d.MeasureText(strings.Repeat("M", 16), f)/16, 1)
	v.cellH = max(float32(math.Ceil(float64(max(m.LineHeight, m.Ascent+m.Descent)))), 1)
	v.padX, v.padY = 6, 4
	if p := v.p.Padding; p != (Padding{}) {
		v.padX, v.padY = max(float32(p.X), 0), max(float32(p.Y), 0)
	}
	v.cols = max(int((float32(size.Width)-2*v.padX)/v.cellW), 1)
	v.rows = max(int((float32(size.Height)-2*v.padY)/v.cellH), 1)
	if explicit := v.gridSize.Get(); explicit != ([2]int{}) {
		if explicit[0] > 0 {
			v.cols = explicit[0]
		}
		if explicit[1] > 0 {
			v.rows = explicit[1]
		}
	}
	return m
}

// draw draws the terminal's screen as the render state has it.
func (v *view) draw(d *core.Drawing, size core.Size) {
	v.rev.Get()
	cx := v.cx
	now := cx.Now()
	dark := cx.Env().Dark()
	hidden := v.p.Style.Visibility == core.VisibilityHidden || cx.Env().Minimized()
	v.ratio = max(cx.Env().PixelRatio(), 1)
	th := v.theme(dark)
	focused := v.focused.Get()
	composing := v.composing.Get()
	metrics := v.layout(d, size)
	resized := size != v.lastSize
	v.lastSize = size
	t := v.t
	if t == nil {
		d.SetFillColor(th.Background).FillRect(0, 0, float32(size.Width), float32(size.Height))
		return
	}
	t.rsMu.Lock()
	t.mu.Lock()
	v.pending.Store(false)
	if t.term == nil || t.rs == nil {
		t.mu.Unlock()
		t.rsMu.Unlock()
		d.SetFillColor(th.Background).FillRect(0, 0, float32(size.Width), float32(size.Height))
		return
	}
	themeDropped := t.useTheme(th)
	t.lang = i18n.Language(cx)
	t.viewResize(gridSize{v.cols, v.rows, int(v.cellW * v.ratio), int(v.cellH * v.ratio)})
	// A synchronized update shows when it ends, or after a second.
	if t.held && time.Since(t.heldSince) > time.Second {
		t.term.SetMode(vt.ModeSyncOutput, false)
		t.held = false
	}
	searching := t.driveSearch()
	searched := t.find.status
	held := t.held
	altScreen := t.term.AltScreen()
	sb := t.term.Scrollbar()
	updated := false
	var gsnap graphicsSnapshot
	var animDelay time.Duration
	animPlaying := false
	if !held {
		// Tick Kitty graphics animations once per visible prepared frame before
		// reading the render state or acquiring any image handle or pixels,
		// because AnimationTick mutates storage and invalidates prior handles.
		if !hidden {
			nowMS := t.animationNowMS(now)
			if nextMS, playing := t.term.AnimationTick(nowMS); playing {
				animDelay = animationDelay(now, t.animEpoch, nowMS, nextMS)
				animPlaying = true
			}
		}
		updated = t.rs.BeginUpdate(t.term) == nil
		gsnap = v.captureGraphicsLocked()
		// Output and scrolling move what is under the mouse.
		v.findLink()
		cols, rows := t.term.Size()
		v.matches, v.matchBuf = t.viewportMatches(v.matches, v.matchBuf, cols, rows)
	}
	t.mu.Unlock()

	if updated {
		t.rs.EndUpdate()
		v.finishGraphics(gsnap, t.rs)
	}
	if v.paintHook != nil {
		v.paintHook()
	}
	fr := frame{
		v: v, d: d, rs: t.rs, th: th, metrics: metrics,
		focused: focused, composing: composing, altScreen: altScreen,
	}
	fr.paint(size)
	t.rs.Clean()
	t.rsMu.Unlock()
	if themeDropped {
		t.notifyInputDropped()
	}

	if cols, rows := v.cols, v.rows; v.p.OnSizeChange != nil && [2]int{cols, rows} != v.reported {
		v.reported = [2]int{cols, rows}
		cx.Post(func() { v.p.OnSizeChange(cols, rows) })
	}
	if searched != v.searched {
		v.searched = searched
		if on := t.opts.OnSearch; on != nil {
			cx.Post(func() { on(searched) })
		}
	}
	if searching {
		cx.Post(func() { v.rev.Update(func(n int) int { return n + 1 }) })
	}
	if animPlaying {
		// Owned by the canvas draw effect, so re-draws, DisplayNone (zero size),
		// minimization and unmount automatically cancel the pending timer.
		cx.AfterFunc(animDelay, func() {
			v.rev.Update(func(n int) int { return n + 1 })
		})
	}
	cx.Untrack(func() {
		if fr.cursor != v.cursor.GetUntracked() {
			v.cursor.Set(fr.cursor)
		}
		if fr.hasCaret && fr.caret != v.caret.GetUntracked() {
			v.caret.Set(fr.caret)
		}
		if sel := fr.anySel; sel != v.selected.GetUntracked() {
			v.selected.Set(sel)
		}
		v.syncScroll(size, sb, resized)
	})
}

// searchColors returns the match colors under a cell, including the configured foreground. Search backgrounds are painted before glyphs and the cursor.
func (f *frame) searchColors(x, y int) (bg, fg core.Color, matched bool) {
	for _, m := range f.matchRows[y] {
		if x < m.x0 || x > m.x1 {
			continue
		}
		bg, fg = f.th.Search, f.th.SearchText
		if m.selected {
			bg, fg = f.th.SearchSelected, f.th.SearchSelectedText
		}
		if bg == 0 {
			bg = core.RGB(0xffe082)
			if m.selected {
				bg = core.RGB(0xf2a57e)
			}
		}
		if fg == 0 {
			fg = core.RGB(0x000000)
		}
		return bg, fg, true
	}
	return 0, 0, false
}

func (f *frame) paintMatches(y int) {
	v := f.v
	for _, m := range f.matchRows[y] {
		bg, _, _ := f.searchColors(m.x0, y)
		f.d.SetFillColor(bg).FillRect(v.padX+float32(m.x0)*v.cellW, v.padY+float32(y)*v.cellH, float32(m.x1-m.x0+1)*v.cellW, v.cellH)
	}
}

// syncScroll sizes the scroll layer for the scrollback and brings it to the
// row of the terminal's viewport from the frame's snapshot, keeping steady-state
// updates in the same commit as the canvas draw without re-locking Terminal.mu.
// A layer already on that row stays where it is: it rests between rows as the
// user scrolls it, and moving it would stop the gesture and its momentum.
func (v *view) syncScroll(size core.Size, sb vt.Scrollbar, resized bool) {
	contentH := size.Height + core.Points(float32(sb.Total-min(sb.Len, sb.Total))*v.cellH)
	if contentH != v.content.GetUntracked() {
		v.content.Set(contentH)
	}
	wantRow := int(sb.Offset)
	v.wantScrollRow = wantRow
	if int(math.Round(v.scrollY/float64(v.cellH))) == wantRow {
		return
	}
	if resized {
		// draw ran inside Tree.sizeCanvases during commitRound: hitView's
		// updated height will lay out on the next round of this commit, so
		// defer ScrollTo until that frame has been emitted.
		if !v.scrollPostPending {
			v.scrollPostPending = true
			v.cx.Post(func() {
				v.scrollPostPending = false
				if int(math.Round(v.scrollY/float64(v.cellH))) == v.wantScrollRow {
					return
				}
				y := float64(v.wantScrollRow) * float64(v.cellH)
				v.setY, v.scrollY = y, y
				v.scrollRef.ScrollTo(core.Point{Y: core.Points(y)}, false)
			})
		}
		return
	}
	y := float64(wantRow) * float64(v.cellH)
	v.setY, v.scrollY = y, y
	v.scrollRef.ScrollTo(core.Point{Y: core.Points(y)}, false)
}

// scrolled moves the terminal's viewport with the scroll layer. A report
// from before the layer took the row syncScroll sent is the old row, not
// the user's scroll: taking it would leave the end of fast output.
func (v *view) scrolled(e core.ScrollEvent) {
	if e.Stale {
		return
	}
	y := float64(e.Offset.Y)
	v.scrollY = y
	if math.Abs(y-v.setY) < 0.5 || v.t == nil {
		return
	}
	v.setY = math.NaN()
	row := int(math.Round(y / float64(v.cellH)))
	// A layer at its end follows the output, wherever the content ended
	// as the platform clamped it.
	end := y >= float64(e.ContentSize.Height-e.Size.Height)-0.5
	t := v.t
	t.mu.Lock()
	moved := false
	switch {
	case t.term == nil:
	case end:
		if moved = !t.term.AtBottom(); moved {
			t.term.ScrollToBottom()
		}
	case uint64(row) != t.term.Scrollbar().Offset:
		t.term.ScrollToRow(row)
		moved = true
	}
	if moved && v.selecting {
		v.dragTo(v.lastMouse)
	}
	t.mu.Unlock()
	t.redraw()
}

type bgSpan struct {
	x0, x1 int
	c      core.Color
}

type deco struct {
	x0, x1, kind int
	c            core.Color
}

type cachedRow struct {
	valid    bool
	bgSpans  []bgSpan
	padRects []padRect
	runs     []run
	decos    []deco
	selA     int
	selB     int
	hasSel   bool
	linkA    int
	linkB    int
	hasLink  bool
	matches  []matchSpan
}

type rowCacheKey struct {
	cols, rows        int
	cellW, cellH      float32
	padX, padY        float32
	ratio             float32
	size              core.Size
	colors            vt.Colors
	transparent       bool
	paddingColor      PaddingColor
	altScreen         bool
	minContrast       float64
	selection         core.Color
	selectionText     core.Color
	search            core.Color
	searchText        core.Color
	searchSelected    core.Color
	searchSelectedTxt core.Color
	noLinkHighlight   bool
	armed             bool
}

// frame draws one frame.
type frame struct {
	v         *view
	d         *core.Drawing
	rs        *vt.RenderState
	th        *Theme
	metrics   core.TextMetrics
	fonts     [2][2]core.Font
	colors    vt.Colors
	matchRows map[int][]matchSpan
	focused   bool
	altScreen bool
	anySel    bool
	cursor    vt.Cursor
	caret     core.Point
	hasCaret  bool
	// composing is what an input method composes.
	composing string
	contrast  map[[2]core.Color]core.Color
}

// resolved is a cell's style with its colors resolved.
type resolved struct {
	fg, bg, ul         core.Color
	hasBg, hasUl       bool
	bold, italic       bool
	inverse, invisible bool
	underline          int
	strike, overline   bool
}

func (f *frame) resolve(s vt.Style) resolved {
	pal := &f.colors.Palette
	col := func(c vt.Color, def vt.RGB) (core.Color, bool) {
		switch c.Kind {
		case 1:
			return color(pal[c.Index]), true
		case 2:
			return color(c.RGB), true
		}
		return color(def), false
	}
	var r resolved
	r.fg, _ = col(s.FG, f.colors.Foreground)
	r.bg, r.hasBg = col(s.BG, f.colors.Background)
	r.ul, r.hasUl = col(s.UnderlineColor, f.colors.Foreground)
	if s.Inverse {
		r.fg, r.bg, r.hasBg, r.inverse = r.bg, r.fg, true, true
	}
	if s.Faint {
		r.fg = r.fg.Faded(0.5)
	}
	r.bold, r.italic = s.Bold, s.Italic
	r.invisible, r.underline, r.strike, r.overline = s.Invisible, s.Underline, s.Strikethrough, s.Overline
	return r
}

// cursorCell is the character and cell width under the cursor.
type cursorCell struct {
	col          int
	width        int
	text         []rune
	bold, italic bool
}

// run is text of one style in consecutive cells.
type run struct {
	x            int
	text         []rune
	str          string
	graphic      rune
	fg           core.Color
	bold, italic bool
}

func (f *frame) fontOf(bold, italic bool) core.Font {
	b, it := 0, 0
	if bold {
		b = 1
	}
	if italic {
		it = 1
	}
	return f.fonts[b][it]
}

func (f *frame) paint(size core.Size) {
	v, d, rs := f.v, f.d, f.rs
	f.colors = rs.Colors()
	f.fonts = [2][2]core.Font{
		{v.font(false, false), v.font(false, true)},
		{v.font(true, false), v.font(true, true)},
	}
	if len(v.matches) > 0 {
		f.matchRows = make(map[int][]matchSpan)
		for _, m := range v.matches {
			f.matchRows[m.y] = append(f.matchRows[m.y], m)
		}
	}
	cw, ch := v.cellW, v.cellH
	ox, oy := v.padX, v.padY
	m := f.metrics
	base := (ch-(m.Ascent+m.Descent))/2 + m.Ascent
	bg := color(f.colors.Background)
	if !v.p.Transparent {
		d.SetFillColor(bg).FillRect(0, 0, float32(size.Width), float32(size.Height))
	}
	f.paintGraphics(0, 0)
	selection := f.th.Selection
	if selection == 0 {
		selection = color(f.colors.Foreground).Faded(0.3)
	}
	cur := rs.Cursor()
	f.cursor = cur
	cursorColor := color(f.colors.Foreground)
	if f.colors.HasCursor {
		cursorColor = color(f.colors.Cursor)
	}
	cursorText := f.th.CursorText
	if cursorText == 0 {
		cursorText = bg
	}
	var cursorRun cursorCell
	def := resolved{fg: color(f.colors.Foreground), bg: bg}
	cols, rows := rs.Size()
	dirty := rs.Dirty()
	key := rowCacheKey{
		cols: cols, rows: rows, cellW: cw, cellH: ch, padX: ox, padY: oy,
		ratio: v.ratio, size: size, colors: f.colors,
		transparent: v.p.Transparent, paddingColor: v.p.PaddingColor,
		altScreen: f.altScreen, minContrast: v.p.MinimumContrast,
		selection: selection, selectionText: f.th.SelectionText,
		search: f.th.Search, searchText: f.th.SearchText,
		searchSelected: f.th.SearchSelected, searchSelectedTxt: f.th.SearchSelectedText,
		noLinkHighlight: v.p.NoLinkHighlight, armed: v.armed,
	}
	fullRebuild := dirty == vt.Full || key != v.cacheKey || len(v.rowCache) != rows
	if fullRebuild {
		if cap(v.rowCache) < rows {
			v.rowCache = make([]cachedRow, rows)
		} else {
			v.rowCache = v.rowCache[:rows]
			for i := range v.rowCache {
				v.rowCache[i].valid = false
			}
		}
		v.cacheKey = key
	}
	v.rowsRebuilt = 0
	var buf []rune
	rs.Rows()
	for y := 0; rs.NextRow(); y++ {
		if y >= rows {
			break
		}
		ry := oy + float32(y)*ch
		selA, selB, sel := rs.RowSelection()
		linkA, linkB, linked := v.link.cells(y)
		rowMatches := f.matchRows[y]
		onCursorRow := cur.Visible && cur.InView && cur.Y == y

		cr := &v.rowCache[y]
		rowDirty := fullRebuild || !cr.valid || onCursorRow ||
			(dirty != vt.Clean && rs.RowDirty()) ||
			cr.hasSel != sel || (sel && (cr.selA != selA || cr.selB != selB)) ||
			cr.hasLink != linked || (linked && (cr.linkA != linkA || cr.linkB != linkB)) ||
			!slices.Equal(cr.matches, rowMatches)

		if rowDirty {
			v.rowsRebuilt++
			f.buildRow(cr, y, rows, cols, size, selA, selB, sel, linkA, linkB, linked, rowMatches, def, bg, selection, cur, &cursorRun, &buf)
		}
		f.emitRow(cr, y, ry, cw, ch, ox, base, m.Ascent, selection)
	}
	f.paintGraphics(2, 0)
	if cur.Visible && cur.InView {
		cursorCol := cur.X
		cursorW := cw
		if cursorRun.width > 0 {
			cursorCol = cursorRun.col
			cursorW = cw * float32(cursorRun.width)
		}
		x, y := ox+float32(cursorCol)*cw, oy+float32(cur.Y)*ch
		d.Save()
		if f.focused && cur.Blinking && f.composing == "" {
			d.SetAlpha(1).Bind(core.ArgA, v.cursorAlpha)
		}
		d.SetFillColor(cursorColor)
		switch {
		case !f.focused || cur.Style == vt.CursorBlockHollow:
			d.SetStrokeColor(cursorColor).SetLineWidth(1).StrokeRect(x+0.5, y+0.5, cursorW-1, ch-1)
		case cur.Style == vt.CursorBar:
			barX := ox + float32(cur.X)*cw
			d.FillRect(barX, y, max(1, cw/8), ch)
		case cur.Style == vt.CursorUnderline:
			d.FillRect(x, y+ch-2, cursorW, 2)
		default:
			d.FillRect(x, y, cursorW, ch)
			if len(cursorRun.text) > 0 && cursorRun.text[0] != ' ' {
				if len(cursorRun.text) != 1 || !drawGraphics(d, cursorRun.text[0], x, y, cw, ch, v.ratio, cursorText) {
					d.SetFillColor(cursorText).FillText(string(cursorRun.text), x, y+base, f.fontOf(cursorRun.bold, cursorRun.italic))
				}
			}
		}
		d.Restore()
		f.caret, f.hasCaret = core.Point{X: core.Points(x), Y: core.Points(y)}, true
		// What an input method composes shows at the cursor, over the
		// cells it will take: the sink shows nothing.
		if text := f.composing; text != "" {
			font := f.fonts[0][0]
			w := d.MeasureText(text, font)
			d.SetFillColor(bg).FillRect(x, y, w, ch)
			d.SetFillColor(cursorColor).FillText(text, x, y+base, font)
			d.FillRect(x, y+ch-1, w, 1)
		}
	}
}

func (f *frame) buildRow(
	cr *cachedRow,
	y, rows, cols int,
	size core.Size,
	selA, selB int, sel bool,
	linkA, linkB int, linked bool,
	rowMatches []matchSpan,
	def resolved, bg, selection core.Color,
	cur vt.Cursor, cursorRun *cursorCell, buf *[]rune,
) {
	v, rs := f.v, f.rs
	cells := rs.RowCells()
	styles := map[uint16]resolved{}
	styleOf := func(c vt.Cell, x int) resolved {
		if c.Style == 0 {
			return def
		}
		if r, ok := styles[c.Style]; ok {
			return r
		}
		r := f.resolve(rs.CellStyle(x))
		styles[c.Style] = r
		return r
	}
	cr.padRects = f.paddingRow(cr.padRects[:0], y, rows, cols, cells, styleOf, size)
	cr.bgSpans = cr.bgSpans[:0]
	runs := cr.runs[:0]
	var cur0 *run
	decos := cr.decos[:0]
	addDeco := func(x0, x1, kind int, c core.Color) {
		if n := len(decos); n > 0 && decos[n-1].x1 == x0 && decos[n-1].kind == kind && decos[n-1].c == c {
			decos[n-1].x1 = x1
			return
		}
		decos = append(decos, deco{x0, x1, kind, c})
	}
	spanX, spanEnd, spanC := 0, 0, core.Color(0)
	flushSpan := func() {
		if spanEnd > spanX {
			cr.bgSpans = append(cr.bgSpans, bgSpan{x0: spanX, x1: spanEnd, c: spanC})
		}
		spanEnd = spanX
	}
	for x := 0; x < len(cells) && x < cols; x++ {
		c := cells[x]
		if c.Wide == vt.SpacerTail || c.Wide == vt.SpacerHead {
			continue
		}
		w := 1
		if c.Wide == vt.WideChar {
			w = 2
		}
		st := styleOf(c, x)
		if c.HasBackground {
			b := c.Background
			if c.Palette {
				b = f.colors.Palette[c.Background.R]
			}
			st.bg, st.hasBg = color(b), true
		}
		if st.hasBg && st.bg != bg {
			if spanEnd == x && spanC == st.bg {
				spanEnd = x + w
			} else {
				flushSpan()
				spanX, spanEnd, spanC = x, x+w, st.bg
			}
		}
		if sel && x >= selA && x <= selB && f.th.SelectionText != 0 {
			st.fg = f.th.SelectionText
		}
		if v.p.MinimumContrast > 1 && !graphicsRune(c.Codepoint) && !emojiRune(c.Codepoint) {
			background := st.bg
			if sel && x >= selA && x <= selB {
				background = compositeColor(selection, background)
			}
			key := [2]core.Color{st.fg, background}
			if f.contrast == nil {
				f.contrast = make(map[[2]core.Color]core.Color)
			}
			adjusted, ok := f.contrast[key]
			if !ok {
				adjusted = minimumContrast(st.fg, background, v.p.MinimumContrast)
				f.contrast[key] = adjusted
			}
			st.fg = adjusted
		}
		if _, fg, matched := f.searchColors(x, y); matched {
			st.fg = fg
		}
		if c.Codepoint == kittyPlaceholder {
			continue
		}
		if st.underline != 0 {
			ul := st.fg
			if st.hasUl {
				ul = st.ul
			}
			addDeco(x, x+w, st.underline, ul)
		} else if !v.p.NoLinkHighlight && linked && x >= linkA && x <= linkB {
			ul := st.fg
			if !v.armed {
				ul = ul.Faded(0.5)
			}
			addDeco(x, x+w, vt.UnderlineSingle, ul)
		}
		if st.strike {
			addDeco(x, x+w, decoStrike, st.fg)
		}
		if st.overline {
			addDeco(x, x+w, decoOverline, st.fg)
		}
		*buf = (*buf)[:0]
		if c.Codepoint != 0 && !st.invisible {
			*buf = append(*buf, c.Codepoint)
			if c.Grapheme {
				*buf = rs.CellGraphemes(x, (*buf)[:0])
			}
		}
		if cur.Visible && cur.InView && cur.Y == y && (cur.X == x || (cur.WideTail && cur.X == x+1 && w == 2)) {
			*cursorRun = cursorCell{col: x, width: w, text: slices.Clone(*buf), bold: st.bold, italic: st.italic}
		}
		if len(*buf) == 0 || (*buf)[0] == ' ' {
			continue
		}
		// ASCII joins a run of its style; anything else, which a
		// fallback font may draw wider, stands in its own cells.
		ascii := len(*buf) == 1 && (*buf)[0] < 0x7f && w == 1
		if cur0 != nil && ascii && cur0.fg == st.fg && cur0.bold == st.bold && cur0.italic == st.italic {
			for len(cur0.text) < x-cur0.x {
				cur0.text = append(cur0.text, ' ')
			}
			cur0.text = append(cur0.text, (*buf)[0])
			continue
		}
		runs = append(runs, run{x: x, text: append([]rune(nil), *buf...), fg: st.fg, bold: st.bold, italic: st.italic})
		cur0 = nil
		if ascii {
			cur0 = &runs[len(runs)-1]
		}
	}
	flushSpan()
	for i := range runs {
		if len(runs[i].text) == 1 && graphicsRune(runs[i].text[0]) {
			runs[i].graphic = runs[i].text[0]
			runs[i].str = ""
		} else {
			runs[i].graphic = 0
			runs[i].str = string(runs[i].text)
		}
		runs[i].text = nil
	}
	cr.runs = runs
	cr.decos = decos
	cr.selA, cr.selB, cr.hasSel = selA, selB, sel
	cr.linkA, cr.linkB, cr.hasLink = linkA, linkB, linked
	cr.matches = append(cr.matches[:0], rowMatches...)
	cr.valid = true
}

func (f *frame) emitRow(cr *cachedRow, y int, ry, cw, ch, ox, base, ascent float32, selection core.Color) {
	v, d := f.v, f.d
	for _, pr := range cr.padRects {
		pixelRect(d, pr.c, pr.x, pr.y, pr.w, pr.h, v.ratio)
	}
	for _, sp := range cr.bgSpans {
		pixelRect(d, sp.c, ox+float32(sp.x0)*cw, ry, float32(sp.x1-sp.x0)*cw, ch, v.ratio)
	}
	f.paintGraphics(1, y)
	if cr.hasSel {
		f.anySel = true
		d.SetFillColor(selection).FillRect(ox+float32(cr.selA)*cw, ry, float32(cr.selB-cr.selA+1)*cw, ch)
	}
	f.paintMatches(y)
	for _, r := range cr.runs {
		x := ox + float32(r.x)*cw
		if r.graphic != 0 {
			drawGraphics(d, r.graphic, x, ry, cw, ch, v.ratio, r.fg)
			continue
		}
		d.SetFillColor(r.fg).FillText(r.str, x, ry+base, f.fontOf(r.bold, r.italic))
	}
	for _, dc := range cr.decos {
		x0, x1 := ox+float32(dc.x0)*cw, ox+float32(dc.x1)*cw
		d.SetFillColor(dc.c)
		switch dc.kind {
		case decoStrike:
			d.FillRect(x0, ry+base-ascent*0.3, x1-x0, 1)
		case decoOverline:
			d.FillRect(x0, ry, x1-x0, 1)
		case vt.UnderlineDouble:
			d.FillRect(x0, ry+base+1, x1-x0, 1).FillRect(x0, ry+base+3, x1-x0, 1)
		default:
			d.FillRect(x0, ry+base+1, x1-x0, 1)
		}
	}
}

const (
	decoStrike   = 10
	decoOverline = 11
)

// sinkView is the input that takes typing, at the cursor, invisible.
func (v *view) sinkView() core.Node {
	// Not RGBA(0, 0), which is the unset color: the text would show.
	clear := core.RGBA(0xffffff, 0)
	return core.Input{
		Ref:            v.sinkRef,
		Label:          v.p.Label,
		AutoFocus:      v.p.AutoFocus,
		Value:          v.sink.Get,
		HideCaret:      true,
		NoAutoCorrect:  true,
		AutoCapitalize: core.AutoCapitalizeNone,
		PasteBehavior:  core.PasteReport,
		OnPaste:        v.pasted,
		OnChange:       v.sinkChanged,
		// A software keyboard's Return and Backspace reach no key binding:
		// Return submits, keeping the keyboard, and Backspace in an empty
		// sink changes nothing.
		SubmitBehavior: core.SubmitBehaviorSubmit,
		OnSubmit: func(string) {
			v.sent = ""
			v.sink.Set("")
			v.key(v.latched() + "enter")
		},
		OnKeyPress: func(key string) {
			if key == "Backspace" && v.sink.GetUntracked() == "" {
				v.key(v.latched() + "backspace")
			}
		},
		OnCompositionChange: func(c core.Composition) {
			if c.Composing {
				v.composing.Set(c.Text)
				return
			}
			v.composing.Set("")
			v.flushSink()
		},
		OnFocus: func() {
			v.focused.Set(true)
			v.focusReport(true)
			if v.p.OnFocus != nil {
				v.p.OnFocus()
			}
		},
		OnBlur: func() {
			v.focused.Set(false)
			v.focusReport(false)
			if v.p.OnBlur != nil {
				v.p.OnBlur()
			}
		},
		StyleFunc: func() core.Style {
			c := v.caret.Get()
			return core.Style{Position: core.Absolute, Left: core.Pt(c.X), Top: core.Pt(c.Y),
				Width: core.Pt(1), Height: core.Pt(core.Points(v.cellH)), Color: clear, Background: clear,
				SelectionColor: clear, FontSize: v.font(false, false).Size, Padding: core.Edges{}, BorderWidth: 0}
		},
	}
}

// sinkChanged takes what the sink holds now. Platforms report the text an
// input method commits before the composition's end, which sends it.
func (v *view) sinkChanged(text string) {
	v.sink.Set(text)
	if v.composing.GetUntracked() == "" {
		v.flushSink()
	}
}

// flushSink sends how the sink differs from what was sent, as backspaces
// and typed text, as autocorrection and input methods replace their text.
func (v *view) flushSink() {
	text, held := v.sink.GetUntracked(), v.sent
	common := 0
	for common < len(held) && common < len(text) && held[common] == text[common] {
		common++
	}
	for common > 0 && common < len(held) && !utf8.RuneStart(held[common]) {
		common--
	}
	for range utf8.RuneCountInString(held[common:]) {
		v.key("backspace")
	}
	v.typed(text[common:])
	v.sent = text
	if len(text) > 256 {
		v.sent = ""
		v.sink.Set("")
	}
}

// typed sends text typed or committed by an input method: a character as
// its key, for programs that ask for keys (the Kitty keyboard protocol),
// and more as text.
func (v *view) typed(text string) {
	if text == "" || v.t == nil {
		return
	}
	r, size := utf8.DecodeRuneInString(text)
	latched := v.latched()
	if size == len(text) {
		if k, unshifted, shift := keyOfRune(r); k != vt.KeyUnidentified {
			var mods vt.Mods
			if shift {
				mods = vt.ModShift
			}
			if latched != "" {
				// Control or Alt from the key bar: the key with them.
				_, _, m := parseKey(latched + "a")
				v.send(vt.KeyEvent{Action: vt.KeyPress, Key: k, Mods: mods | m, Text: text, Unshifted: unshifted}, true)
				return
			}
			v.send(vt.KeyEvent{Action: vt.KeyPress, Key: k, Mods: mods, Consumed: mods, Text: text, Unshifted: unshifted}, false)
			return
		}
	}
	t := v.t
	t.mu.Lock()
	if t.term != nil {
		t.term.ScrollToBottom()
		t.term.SetSelection(nil)
	}
	t.mu.Unlock()
	t.Send([]byte(text))
	t.redraw()
}

// optionAsAlt reports whether Alt/Option-modified text keys should encode as
// Meta/ESC-prefixed sequences.
func (v *view) optionAsAlt() bool {
	return !core.Untracked(v.cx, v.cx.Env().AppleKeys) || v.p.OptionAsMeta
}

// key sends a bound key, as core names it.
func (v *view) key(name string) {
	if ev, ok := keyEvent(name); ok {
		v.send(ev, v.optionAsAlt())
	}
}

// send encodes a key as the terminal's modes ask and sends it, scrolling
// to the bottom and clearing the selection as Ghostty does.
func (v *view) send(k vt.KeyEvent, optionAsAlt bool) {
	t := v.t
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.term == nil {
		t.mu.Unlock()
		return
	}
	if v.keys == nil {
		var err error
		if v.keys, err = vt.NewKeyEncoder(); err != nil {
			t.mu.Unlock()
			return
		}
	}
	v.keys.Sync(t.term, optionAsAlt)
	var res pushResult
	sent := false
	if b := v.keys.Encode(k); len(b) > 0 {
		sent = true
		res = t.in.pushKind(bytes.Clone(b), inputNormal)
		if res == pushAccepted {
			t.term.ScrollToBottom()
			t.term.SetSelection(nil)
		}
	}
	t.mu.Unlock()
	if sent && res == pushRefused {
		t.notifyInputDropped()
		return
	}
	t.redraw()
}

// focusReport tells a program that asked (mode 1004) of the focus.
func (v *view) focusReport(gained bool) {
	t := v.t
	if t == nil {
		return
	}
	var dropped bool
	t.mu.Lock()
	if t.term != nil && t.term.Mode(vt.ModeFocusEvent) {
		dropped = t.in.pushKind(vt.EncodeFocus(gained), inputNormal) == pushRefused
	}
	t.mu.Unlock()
	if dropped {
		t.notifyInputDropped()
	}
	t.redraw()
}

// bindKeys binds the keys the sink must not take while the view has the
// focus: those typing no text, Control's and, but on Apple platforms,
// where Option types characters, Alt's; and copy and paste.
func (v *view) bindKeys(cx *core.Scope) {
	apple := core.Untracked(cx, cx.Env().AppleKeys)
	var pass map[string]bool
	if len(v.p.PassKeys) != 0 {
		pass = make(map[string]bool, len(v.p.PassKeys))
		for _, name := range v.p.PassKeys {
			if key := core.NormalizeShortcut(name, apple); key != "" && !strings.Contains(key, " ") {
				pass[key] = true
			}
		}
	}
	opts := core.KeyOptions{When: core.KeyAlways, Repeat: true, FocusWithin: v.sinkRef}
	bind := func(name string, fn func()) {
		if len(pass) != 0 {
			key, _, _ := strings.Cut(core.NormalizeShortcut(name, apple), " ")
			if pass[key] {
				return
			}
		}
		cx.OnKeyWith(name, opts, fn)
	}
	sendKey := func(name string) { bind(name, func() { v.key(name) }) }
	for _, k := range namedKeys {
		for m := range 8 {
			name := k
			if m&4 != 0 {
				name = "alt+" + name
			}
			if m&2 != 0 {
				name = "ctrl+" + name
			}
			if m&1 != 0 {
				name = "shift+" + name
			}
			sendKey(name)
		}
	}
	for _, k := range textKeys {
		sendKey("ctrl+" + k)
		sendKey("ctrl+shift+" + k)
		if !apple || v.p.OptionAsMeta {
			sendKey("alt+" + k)
			sendKey("alt+shift+" + k)
			sendKey("ctrl+alt+" + k)
			sendKey("ctrl+alt+shift+" + k)
		}
	}
	bind("shift+pageup", func() { v.scrollPages(-1) })
	bind("shift+pagedown", func() { v.scrollPages(1) })
	if apple {
		bind("meta+c", v.copy)
		bind("meta+a", v.selectAll)
		bind("meta+v", v.paste)
	} else {
		bind("ctrl+shift+c", v.copy)
		bind("ctrl+shift+a", v.selectAll)
		bind("ctrl+shift+v", v.paste)
	}
	v.bindActions(bind)
}

// scrollToTop, scrollToBottom, scrollLines and scrollPages move the viewport
// when the primary screen is active, redrawing so follow syncs the scroll view.
func (v *view) scrollToTop() bool {
	t := v.t
	if t == nil {
		return false
	}
	t.mu.Lock()
	if t.term == nil || t.term.AltScreen() {
		t.mu.Unlock()
		return false
	}
	t.term.ScrollToTop()
	t.mu.Unlock()
	t.redraw()
	return true
}

func (v *view) scrollToBottom() bool {
	t := v.t
	if t == nil {
		return false
	}
	t.mu.Lock()
	if t.term == nil || t.term.AltScreen() {
		t.mu.Unlock()
		return false
	}
	t.term.ScrollToBottom()
	t.mu.Unlock()
	t.redraw()
	return true
}

func (v *view) scrollLines(lines int) bool {
	t := v.t
	if t == nil {
		return false
	}
	t.mu.Lock()
	if t.term == nil || t.term.AltScreen() {
		t.mu.Unlock()
		return false
	}
	if lines != 0 {
		t.term.ScrollBy(lines)
	}
	t.mu.Unlock()
	t.redraw()
	return true
}

func (v *view) scrollPages(pages int) bool {
	t := v.t
	if t == nil {
		return false
	}
	t.mu.Lock()
	if t.term == nil || t.term.AltScreen() {
		t.mu.Unlock()
		return false
	}
	rows := v.rows
	if rows <= 0 {
		_, rows = t.term.Size()
	}
	if pages != 0 && rows > 0 {
		t.term.ScrollBy(pages * rows)
	}
	t.mu.Unlock()
	t.redraw()
	return true
}

// copy puts the selection on the clipboard.
func (v *view) copy() {
	t := v.t
	if t == nil {
		return
	}
	t.mu.Lock()
	var text string
	if t.term != nil {
		text, _ = t.term.SelectionText()
	}
	t.mu.Unlock()
	if text != "" {
		v.cx.SetClipboard(text)
	}
}

// selectAll selects the scrollback and the screen.
func (v *view) selectAll() {
	t := v.t
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.term != nil {
		if s, ok := t.term.SelectAll(); ok {
			t.term.SetSelection(&s)
		}
	}
	t.mu.Unlock()
	t.redraw()
}

// cellAt returns the cell under a point of the scroll layer's content, and
// the point in the grid's pixels.
func (v *view) cellAt(p core.Point) (col, row int, px, py float64) {
	x := float32(p.X) - v.padX
	y := float32(float64(p.Y)-v.scrollY) - v.padY
	col = max(0, min(int(math.Floor(float64(x/v.cellW))), v.cols-1))
	row = max(0, min(int(math.Floor(float64(y/v.cellH))), v.rows-1))
	return col, row, float64(x * v.ratio), float64(y * v.ratio)
}

func (v *view) pressDown(e core.PressEvent) {
	v.sinkRef.Focus()
	enabled := v.mouseEnabled()
	t := v.t
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.redraw()
	defer t.mu.Unlock()
	if t.term == nil {
		return
	}
	col, row, px, py := v.cellAt(e.Position)
	v.promptPressed, v.promptDragged = false, false
	if v.opensLinks(e.Modifiers) {
		if l := v.linkAt(col, row); l.url != "" {
			v.pressedLink = l.target()
			return
		}
	}
	if enabled && t.term.MouseTracking() && !e.Modifiers.Shift {
		return
	}
	if e.Modifiers.Alt && !e.Modifiers.Control && !e.Modifiers.Platform && !e.Modifiers.Shift {
		if _, _, inside := v.promptCell(e.Position); inside {
			if _, ok := t.promptDistance(col, row); ok {
				v.promptPress, v.promptPressed = gridCell{col, row}, true
				return
			}
		}
	}
	v.hovered = false
	v.findLink()
	if !v.ensureGesture() {
		return
	}
	ref, ok := t.term.CellAt(col, row)
	if !ok {
		return
	}
	v.selecting, v.lastMouse = true, e.Position
	v.extending = e.Modifiers.Shift && t.term.ExtendSelection(ref)
	if v.extending {
		v.gesture.Reset(t.term)
		return
	}
	if s, ok := v.gesture.Press(t.term, ref, px, py, uint64(time.Now().UnixNano())); ok {
		t.term.SetSelection(&s)
	} else {
		t.term.SetSelection(nil)
	}
}

func (v *view) mouseMove(e core.MouseEvent) {
	t := v.t
	if t == nil {
		return
	}
	if v.promptPressed {
		col, row, inside := v.promptCell(e.Position)
		v.promptDragged = !inside || v.promptDragged || v.promptPress != (gridCell{col, row})
		return
	}
	v.reportMotion(e)
	if v.selecting {
		v.lastMouse = e.Position
		t.mu.Lock()
		v.dragTo(e.Position)
		t.mu.Unlock()
		t.redraw()
		return
	}
	col, row, _, _ := v.cellAt(e.Position)
	hover, armed := [2]int{col, row}, v.opensLinks(e.Modifiers)
	if v.hovered && hover == v.hover && armed == v.armed {
		return
	}
	draw := armed != v.armed && v.link.url != ""
	v.hovered, v.hover, v.armed = true, hover, armed
	t.mu.Lock()
	if t.term != nil && v.findLink() {
		draw = true
	}
	t.mu.Unlock()
	if draw {
		t.redraw()
	}
}

func (v *view) mouseLeave(core.MouseEvent) {
	if v.promptPressed {
		v.promptDragged = true
	}
	t := v.t
	if t == nil {
		return
	}
	v.hovered = false
	t.mu.Lock()
	draw := v.findLink()
	t.mu.Unlock()
	if draw {
		t.redraw()
	}
}

// opensLinks reports whether held has the key that opens links.
func (v *view) opensLinks(held core.Modifiers) bool {
	if core.Untracked(v.cx, v.cx.Env().AppleKeys) {
		return held.Platform
	}
	return held.Control
}

// findLink finds the link under the mouse, and reports whether it changed;
// t.mu is held and the terminal is running while the mouse hovers.
func (v *view) findLink() bool {
	var l link
	if v.hovered && (!v.p.NoLinkHighlight || v.armed) {
		l = v.linkAt(v.hover[0], v.hover[1])
	}
	if on := l.url != "" && v.armed; on != v.linkOn.GetUntracked() {
		v.cx.Post(func() { v.linkOn.Set(on) })
	}
	if v.p.NoLinkHighlight {
		l = link{}
	}
	if l.same(v.link) {
		return false
	}
	v.link = l
	return true
}

// dragTo extends the selection the press started to p; t.mu is held.
func (v *view) dragTo(p core.Point) {
	t := v.t
	if t.term == nil || v.gesture == nil {
		return
	}
	col, row, px, py := v.cellAt(p)
	ref, ok := t.term.CellAt(col, row)
	if !ok {
		return
	}
	if v.extending {
		t.term.ExtendSelection(ref)
		return
	}
	geo := vt.Geometry{Columns: v.cols, CellWidth: int(v.cellW * v.ratio), Height: int(float32(v.rows) * v.cellH * v.ratio)}
	if s, ok := v.gesture.Drag(t.term, ref, px, py, geo, false); ok {
		t.term.SetSelection(&s)
	}
}

func (v *view) pressUp(e core.PressEvent) {
	t := v.t
	if v.promptPressed {
		v.promptPressed = false
		col, row, inside := v.promptCell(e.Position)
		if inside && !v.promptDragged && v.promptPress == (gridCell{col, row}) {
			v.movePrompt(col, row)
		}
		return
	}
	if pressed := v.pressedLink; pressed.URL != "" && t != nil {
		v.pressedLink = Link{}
		col, row, _, _ := v.cellAt(e.Position)
		t.mu.Lock()
		var target link
		if t.term != nil {
			target = v.linkAt(col, row)
		}
		same := target.target() == pressed
		t.mu.Unlock()
		if same {
			v.openLink(target.target())
		}
		return
	}
	if !v.selecting || t == nil {
		return
	}
	t.mu.Lock()
	v.selecting = false
	if t.term != nil && v.gesture != nil {
		if v.extending {
			v.extending = false
		} else {
			col, row, _, _ := v.cellAt(e.Position)
			if ref, ok := t.term.CellAt(col, row); ok {
				v.gesture.Release(t.term, &ref)
			} else {
				v.gesture.Release(t.term, nil)
			}
		}
	}
	t.mu.Unlock()
	t.redraw()
}

func (v *view) openLink(l Link) {
	if v.p.OnOpenLink != nil && v.p.OnOpenLink(l) {
		return
	}
	if l.Path != "" {
		v.cx.OpenFile(core.SharedFile{Path: l.Path}, nil)
		return
	}
	if core.CheckLinkURL(l.URL, v.p.LinkSchemes...) == nil {
		v.cx.OpenURL(l.URL, nil)
	}
}
