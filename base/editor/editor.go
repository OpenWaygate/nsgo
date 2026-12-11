package editor

import (
	"cmp"
	"github.com/nsgo-dev/nsgo/base/internal/syntax"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo/base/internal/window"
	"github.com/nsgo-dev/nsgo/core"
)

const (
	// hoverDelay is how long the mouse rests before OnHover.
	hoverDelay = 150 * time.Millisecond
	// doubleTap is the longest between two taps that select a word.
	doubleTap = 300 * time.Millisecond
	// measureAll is the most lines whose widths are all measured; past it
	// the scroll width grows to the widest row shown.
	measureAll = 20_000
	// pad is the room before the text, after the gutter.
	pad = 4
	// inlineDelay is how long typing pauses before an inline completion
	// is asked for.
	inlineDelay = 300 * time.Millisecond
	// searchDebounce is how long typing pauses on large files before a full
	// background search restarts when incremental match patching cannot apply.
	searchDebounce = 50 * time.Millisecond
	// edgeInner is how far inside the viewport's edges a drag starts
	// scrolling; edgeTick how often it scrolls, from edgeMin to edgeMax
	// points a tick over edgeRamp points past the edge.
	edgeInner        = 16
	edgeTick         = 16 * time.Millisecond
	edgeMin, edgeMax = 12, 64
	edgeRamp         = 80
)

// mark is a diagnostic or decoration resolved to the text and carried
// through edits.
type mark struct {
	from, to pos
	after    bool
	diag     *Diagnostic
	deco     *Decoration
}

// completion is a completion session: where its query starts, the
// request out and the answer.
type completion struct {
	id      int
	start   pos
	items   []CompletionItem
	shown   bool
	partial bool
}

// ed is an editor's controller: the state, the revisions bindings follow
// and what props, keys, typing, presses and the ref do to them.
type ed struct {
	p  Editor
	cx *core.Scope
	// looks are the parts' styles, Styles or what StylesFunc returns.
	looks *core.Memo[*Styles]
	st    *state
	hl    *highlighter
	// textRev counts structural text or layout changes, editRev counts any
	// text edit (for background highlighting), selRev counts selection changes,
	// hlRev counts highlighting results, marksRev counts diagnostics and
	// decorations, matchRev counts search matches, and compRev counts the
	// completion list. slotRevs invalidates only edited mounted row slots on
	// row-local edits.
	textRev, editRev, selRev, hlRev, marksRev, matchRev, compRev *core.Signal[int]
	slotRevs                                                     map[int]*core.Signal[int]
	winRange                                                     *core.Memo[[2]int]
	rowSlots                                                     rowSlots
	scrollX, scrollY                                             *core.Signal[core.Points]
	viewport                                                     *core.Signal[core.Size]
	focused                                                      *core.Signal[bool]
	composing                                                    *core.Signal[string]
	sink                                                         *core.Signal[string]
	typed                                                        string // the sink's text the editor has
	link                                                         *core.Signal[span]
	hasLink                                                      *core.Signal[bool]
	sinkRef, vs, hs, box                                         *core.Ref
	win                                                          *window.Rows
	font                                                         core.Font
	charW, lh                                                    float32
	widest                                                       int
	widestPx                                                     float32
	// The last text OnChange/Value synced, to know its echo when Value != nil.
	reported        string
	reportedVersion int
	langName        string
	// Search.
	search         Search
	re             *regexp.Regexp
	searchErr      string
	matches        []span
	scope          []span
	searchGen      int
	searchCancel   *atomic.Bool
	searchStop     func() bool
	searchComplete bool
	marks          []mark
	multiMarks     []int // indices into marks where to.line > from.line, in marks order
	markReach      int   // max(m.to.line - m.from.line) across marks
	// strip says the gutter holds its strip of marks, hasShapes that a
	// decoration hides or replaces its inline range, hasInlays that one
	// has an Inlay, hasLineBoxes that one styles a line box, hasBlocks
	// that one is a block decoration, hasLineMetrics that one overrides
	// line text metrics, and hasRuler that one marks the overview ruler.
	strip, hasShapes, hasInlays                       bool
	hasLineBoxes, hasBlocks, hasLineMetrics, hasRuler bool
	// inlayCache is each line's inlays, inlayText their texts' widths by
	// font and inlayFixes the widths their views laid out at when their
	// classes made them other than measured.
	inlayCache map[int][]inlay
	inlayText  map[inlayKey]float32
	inlayFixes map[inlayKey]inlayFix
	// Variable row geometry: block decorations, per-line font/height metrics,
	// measured block heights and chunked prefix-sum row tops (nil while uniform).
	blocks      []blockSpec
	blockH      map[*Decoration]float32
	blockPosH   map[blockPosKey]float32
	lineMetrics map[int]lineMetric
	fontWidths  []fontWidthEntry
	tops        *rowGeo
	uniform     bool
	comp        completion
	compSel     int
	nextID      int
	// nextInline numbers the inline completion requests apart.
	nextInline int
	// The pending definition request and the hover.
	defID     int
	hoverWord span
	hoverStop func() bool
	// A press's anchor and unit, for drags: 1 characters, 2 words, 3 lines.
	pressAt   selection
	unit      int
	lastTap   time.Time
	touchSel  *selection
	hlRunning bool
	// block is a block drag's press: its row and x in the rows' box.
	block   bool
	blockAt core.Point
	// The selections moves left, for undoSelection, and expandSelection's
	// steps, for shrinkSelection.
	selHist              [][]selection
	selAt                int
	restoring, keepGrown bool
	grown                []grownSels
	// The inline completion: the request out, its text and the pause it
	// waits for.
	inlineID   int
	inlineStop func() bool
	inline     *core.Signal[string]
	// The drag's pointer in the viewport and the timer scrolling past an
	// edge.
	dragAt   core.Point
	dragStop func() bool
	dragging bool
}

func newEd(cx *core.Scope, p Editor) *ed {
	text := p.DefaultValue
	reported := ""
	if p.Value != nil {
		text = core.Untracked(cx, p.Value)
		reported = text
	}
	e := &ed{p: p, cx: cx, st: newState(text), reported: reported, looks: stylesMemo(cx, p.Under, p.Styles, p.StylesFunc),
		textRev: core.NewSignal(cx, 0), editRev: core.NewSignal(cx, 0), selRev: core.NewSignal(cx, 0), hlRev: core.NewSignal(cx, 0),
		marksRev: core.NewSignal(cx, 0), matchRev: core.NewSignal(cx, 0), compRev: core.NewSignal(cx, 0),
		scrollX: core.NewSignal(cx, core.Points(0)), scrollY: core.NewSignal(cx, core.Points(0)),
		viewport: core.NewSignal(cx, core.Size{}), focused: core.NewSignal(cx, false),
		composing: core.NewSignal(cx, ""), sink: core.NewSignal(cx, ""),
		link: core.NewSignalFunc(cx, span{}, func(a, b span) bool { return a == b }), hasLink: core.NewSignal(cx, false),
		inline:  core.NewSignal(cx, ""),
		sinkRef: &core.Ref{}, vs: &core.Ref{}, hs: &core.Ref{}, box: &core.Ref{}, win: window.New(4, 16), uniform: true,
		searchComplete: true}
	cx.Cleanup(e.cancelSearch)
	initialLang := p.Language
	if p.LanguageFunc != nil {
		cx.Untrack(func() { initialLang = p.LanguageFunc() })
	}
	e.st.autoClose, e.st.autoIndent = !p.NoAutoClose, !p.NoAutoIndent
	e.font = core.Font{Family: p.FontFamily, Size: p.FontSize}
	if e.font.Family == "" {
		e.font.Family = core.FontMonospace
	}
	if e.font.Size == 0 {
		e.font.Size = 13
	}
	e.lh = float32(p.LineHeight)
	if e.lh == 0 {
		e.lh = 20
	}
	e.charW = max(cx.MeasureText("0000000000", e.font).Width/10, 1)
	e.st.lineInlays = e.inlaysIn
	e.setLanguage(initialLang, false)
	if p.Ref != nil {
		p.Ref.e = e
	}
	e.measure()
	e.recordSelections()
	e.winRange = core.NewMemo(cx, e.computeWindowRows)
	e.rowSlots = newRowSlots(cx, e.winRange)
	e.follow()
	return e
}

// setLanguage resolves name into language rules and a fresh highlighter.
func (e *ed) setLanguage(name string, notify bool) {
	prevTab := e.st.tab
	e.langName = name
	lang := languageOf(name)
	e.st.lang = lang
	e.st.tab, e.st.hard = lang.tabSize, lang.hardTabs
	if e.p.TabSize > 0 {
		e.st.tab = e.p.TabSize
	}
	if e.p.HardTabs {
		e.st.hard = true
	}
	e.hl = nil
	if e.p.Highlighter != nil {
		if app := e.p.Highlighter(name); app != nil {
			e.hl = newHighlighterWith(nil, app, e.st.r().lines())
		}
	}
	if e.hl == nil && !e.p.NoHighlighting {
		e.hl = newHighlighter(lang, e.st.r().lines())
	}
	if notify {
		if e.st.tab != prevTab {
			e.st.candOK = false
			e.syncLayout(true)
			e.measure()
		}
		e.cx.Batch(func() {
			e.hlRev.Update(inc)
			e.textRev.Update(inc)
			e.selRev.Update(inc)
		})
	}
}

// follow keeps the editor following its props.
func (e *ed) follow() {
	if e.p.LanguageFunc != nil {
		e.cx.Effect(func() {
			name := e.p.LanguageFunc()
			e.cx.Untrack(func() {
				if name == e.langName {
					return
				}
				e.setLanguage(name, true)
			})
		})
	}
	if e.p.Value != nil {
		e.cx.Effect(func() {
			v := e.p.Value()
			e.cx.Untrack(func() {
				if v == e.reported && e.st.buf.version == e.reportedVersion {
					return
				}
				e.reported = v
				// The app's text is not the user's edit: undo keeps its own steps.
				e.changed(e.st.replaceText(v, false), false)
				e.reportedVersion = e.st.buf.version
			})
		})
	}
	if e.p.FoldRanges != nil {
		e.cx.Effect(func() {
			folds := e.p.FoldRanges()
			e.cx.Untrack(func() {
				e.st.appFolds = []foldRange{}
				for _, f := range folds {
					if f.EndLine > f.StartLine {
						e.st.appFolds = append(e.st.appFolds, foldRange{f.StartLine, f.EndLine})
					}
				}
				slices.SortFunc(e.st.appFolds, func(a, b foldRange) int { return cmp.Compare(a.start, b.start) })
				e.textRev.Update(inc)
			})
		})
	}
	if e.p.Search != nil {
		e.cx.Effect(func() {
			q := e.p.Search()
			e.cx.Untrack(func() { e.setSearch(q) })
		})
	}
	if e.p.Diagnostics != nil || e.p.Decorations != nil {
		e.cx.Effect(func() {
			var diags []Diagnostic
			var decos []Decoration
			if e.p.Diagnostics != nil {
				diags = e.p.Diagnostics()
			}
			if e.p.Decorations != nil {
				decos = e.p.Decorations()
			}
			e.cx.Untrack(func() { e.setMarks(diags, decos) })
		})
	}
	// Inlays measure in the parts' styles.
	e.cx.Effect(func() {
		e.looks.Get()
		e.cx.Untrack(func() {
			if e.hasInlays {
				e.inlaysChanged()
			}
		})
	})
	// Soft wrap follows the width.
	if e.p.SoftWrap {
		e.cx.Effect(func() {
			e.viewport.Get()
			e.cx.Untrack(func() {
				if e.wrapToWidth() {
					e.textRev.Update(inc)
				}
			})
		})
	}
	// Highlighting runs jobs for the rows in view.
	if e.hl != nil || (e.p.LanguageFunc != nil && (!e.p.NoHighlighting || e.p.Highlighter != nil)) {
		e.cx.Effect(func() {
			e.textRev.Get()
			e.editRev.Get()
			s, end := e.windowRows()
			e.cx.Untrack(func() { e.highlight(s, end) })
		})
	}
}

// wrapToWidth wraps soft-wrapped text at the columns the viewport holds,
// and says whether they changed.
func (e *ed) wrapToWidth() bool {
	if !e.p.SoftWrap {
		return false
	}
	w := e.viewport.GetUntracked().Width
	avail := float32(w) - e.gutterWidth() - 2*pad
	cols := max(int(avail/e.charW), 8)
	if len(e.lineMetrics) > 0 {
		e.st.lineWrap = func(line int) int {
			return max(int(avail/e.lineCharW(line)), 8)
		}
	} else {
		e.st.lineWrap = nil
	}
	if cols == e.st.wrap && len(e.lineMetrics) == 0 {
		return false
	}
	e.st.wrap = cols
	e.st.relayout()
	e.rebuildGeometry()
	return true
}

func inc(n int) int { return n + 1 }

// pos and position convert between places and UTF-16 positions.
func (e *ed) pos(p Position) pos {
	r := e.st.r()
	line := min(max(p.Line, 0), r.lines()-1)
	return pos{line, byteCol(r.line(line), p.Column)}
}

func (e *ed) position(p pos) Position {
	return Position{p.line, utf16Col(e.st.line(p.line), p.col)}
}

func (e *ed) rangeOf(s span) Range { return Range{e.position(s.from), e.position(s.to)} }

// changed follows changes of the text: the highlighting, marks, matches,
// completion and the app.
func (e *ed) changed(changes []change, report bool) {
	if len(changes) == 0 {
		e.selRev.Update(inc)
		e.reportSelection()
		return
	}
	if e.hl != nil {
		e.hl.edited(changes)
	}
	e.selHist, e.selAt, e.grown = nil, 0, nil
	e.recordSelections()
	e.hideInline()
	prevMarks := len(e.marks)
	e.dropDeletedInlays(changes)
	marksMoved := len(e.marks) != prevMarks
	for i := range len(e.marks) {
		m := &e.marks[i]
		before := true
		if m.deco != nil && m.deco.Inlay != "" && m.deco.InlaySide == InlayAfter {
			// What is typed at an inlay after its place goes before it.
			before = false
		}
		nf, nt := mapThrough(changes, m.from, before), mapThrough(changes, m.to, false)
		if nf != m.from || nt != m.to {
			m.from, m.to = nf, nt
			marksMoved = true
		}
	}
	if e.hasInlays && marksMoved {
		// Inlays after their places moved past marks inserted at them.
		slices.SortStableFunc(e.marks, func(a, b mark) int { return cmpPos(a.from, b.from) })
		e.inlayCache = nil
	}
	if marksMoved {
		e.indexMarks()
	}
	rowEditSnap := e.st.lastRowEdit
	layoutChanged := e.syncLayoutAfterEdit(changes, e.hasInlays && e.p.SoftWrap)
	if len(e.scope) > 0 {
		for i := range e.scope {
			e.scope[i] = span{mapThrough(changes, e.scope[i].from, true), mapThrough(changes, e.scope[i].to, false)}
		}
	}
	widestChanged := e.measureChanged(changes)
	matchesChanged := e.updateSearchAfterEdit(changes)
	rowLocal := len(changes) == 1 &&
		changes[0].from.line == changes[0].oldEnd.line &&
		changes[0].oldEnd.line == changes[0].newEnd.line &&
		rowEditSnap.empty() && !layoutChanged &&
		(e.p.SoftWrap || !widestChanged) &&
		!marksMoved && !e.hasShapes && !e.hasInlays &&
		!e.p.ShowWhitespaces &&
		(e.p.Placeholder == "" || e.st.r().lines() > 1) &&
		((e.p.NoFolding && e.p.NoIndentGuides) || hasNonSpaceBefore(e.st.line(changes[0].from.line), changes[0].from.col))
	e.cx.Batch(func() {
		e.editRev.Update(inc)
		if rowLocal {
			e.bumpLineRowRevs(changes[0].from.line)
		} else {
			e.textRev.Update(inc)
		}
		e.selRev.Update(inc)
		if marksMoved || len(e.marks) > 0 && !rowLocal {
			e.marksRev.Update(inc)
		}
		if matchesChanged {
			e.matchRev.Update(inc)
		}
	})
	e.hideLink()
	if report && e.p.OnEdit != nil {
		e.p.OnEdit(e.editEvent(changes))
	}
	if report && e.p.OnChange != nil {
		text := e.st.r().text()
		if e.p.Value != nil {
			e.reported = text
			e.reportedVersion = e.st.buf.version
		}
		e.p.OnChange(text)
	}
	e.reportSelection()
	e.reportSearch()
}

func (e *ed) editEvent(changes []change) EditEvent {
	out := make([]Change, len(changes))
	for i, c := range changes {
		start := Position{Line: c.from.line, Column: c.fromCol16}
		out[i] = Change{
			Range:   Range{Start: start, End: advanceUTF16(start, c.old)},
			NewEnd:  advanceUTF16(start, c.text),
			OldText: c.old,
			Text:    c.text,
		}
	}
	return EditEvent{Version: e.st.buf.version, Changes: out}
}

func (e *ed) reportSelection() {
	if e.p.OnSelectionChange != nil {
		e.p.OnSelectionChange(e.selections())
	}
}

func (e *ed) selections() []Selection {
	out := make([]Selection, len(e.st.sels))
	for i, s := range e.st.sels {
		out[i] = Selection{e.position(s.anchor), e.position(s.head)}
	}
	return out
}

// moved follows a move of the selections: the caret into view, the
// completion and the touch selection.
func (e *ed) moved() {
	e.reveal(e.st.primary().head, false)
	e.selMoved()
}

// selMoved follows a move of the selections that leaves the scrolling
// alone, as a drag's does.
func (e *ed) selMoved() {
	e.selRev.Update(inc)
	e.checkCompletion()
	e.touchSel = nil
	e.hideInline()
	if !e.restoring {
		e.recordSelections()
	}
	if !e.keepGrown {
		e.grown = nil
	}
	e.reportSelection()
	e.reportSearch()
}

// measure takes the widest line, every line up to measureAll.
func (e *ed) measure() {
	r := e.st.r()
	if r.lines() > measureAll {
		e.widestPx = max(e.widestPx, float32(e.widest)*e.charW)
		return
	}
	w := 0
	var wpx float32
	for i := range r.lines() {
		cols := colAt(r.line(i), len(r.line(i)), e.st.tab)
		if e.hasInlays {
			cols += e.inlaySum(i)
		}
		w = max(w, cols)
		if e.lineMetrics != nil {
			wpx = max(wpx, float32(cols)*e.lineCharW(i))
		}
	}
	e.widest = w
	if e.lineMetrics == nil {
		e.widestPx = float32(w) * e.charW
	} else {
		e.widestPx = wpx
	}
}

func hasNonSpaceBefore(line string, col int) bool {
	end := min(col, len(line))
	for i := range end {
		if line[i] != ' ' && line[i] != '\t' {
			return true
		}
	}
	return false
}

func (e *ed) bumpLineRowRevs(line int) {
	if len(e.slotRevs) == 0 || e.st.disp.count() == 0 {
		return
	}
	w := e.rowSlots.window.GetUntracked()
	count := e.rowSlots.count.GetUntracked()
	if count == 0 {
		return
	}
	n := e.st.disp.count()
	r := e.st.r()
	first := e.st.disp.lineRow(line)
	for row := first; row < n; row++ {
		d := e.st.disp.row(row, r)
		if d.block != nil || d.line != line {
			break
		}
		if row >= w[0] && row < w[1] {
			if sig, ok := e.slotRevs[row%count]; ok {
				sig.Update(inc)
			}
		}
	}
}

func (e *ed) measureChanged(changes []change) bool {
	r := e.st.r()
	oldW, oldPx := e.widest, e.widestPx
	if r.lines() <= measureAll {
		e.measure()
		return e.widest != oldW || e.widestPx != oldPx
	}
	for _, c := range changes {
		for l := c.from.line; l <= c.newEnd.line && l < r.lines(); l++ {
			cols := e.lineCols(l)
			e.widest = max(e.widest, cols)
			e.widestPx = max(e.widestPx, float32(cols)*e.lineCharW(l))
		}
	}
	return e.widest != oldW || e.widestPx != oldPx
}

// edit runs a command that edits, unless the editor is read-only.
func (e *ed) edit(f func() []change) {
	if e.p.ReadOnly {
		return
	}
	e.clearSink()
	changes := f()
	e.changed(changes, true)
	e.reveal(e.st.primary().head, false)
}

// type types text from the sink or a key: brackets close, completion asks.
func (e *ed) typeText(text string) {
	if e.p.ReadOnly || text == "" {
		return
	}
	e.changed(e.st.insert(text, true), true)
	e.reveal(e.st.primary().head, false)
	e.touchSel = nil
	e.waitInline()
	r, _ := utf8.DecodeLastRuneInString(text)
	switch {
	case e.p.OnCompletionRequest == nil || !e.p.Completion:
	case e.typedTrigger() != "":
		e.requestCompletion(CompletionCharacter, e.typedTrigger())
	case e.st.lang.wordChar(r) && e.comp.id == 0:
		h := e.st.primary().head
		l := e.st.line(h.line)
		if h.col >= len(l) || !e.st.lang.wordChar(firstRune(l[h.col:])) {
			e.requestCompletion(CompletionTyping, "")
		}
	case e.comp.id != 0 && !e.st.lang.wordChar(r):
		e.endCompletion()
	default:
		e.checkCompletion()
	}
}

func firstRune(s string) rune { r, _ := utf8.DecodeRuneInString(s); return r }

// sinkChanged takes what the sink holds now. Platforms report the text an
// input method commits before the composition's end, which types it.
func (e *ed) sinkChanged(text string) {
	e.sink.Set(text)
	if e.composing.GetUntracked() == "" {
		e.flushSink()
	}
}

// flushSink takes how the sink differs from what was typed: backspaces and
// typed text, as autocorrection and input methods replace their text.
func (e *ed) flushSink() {
	text, held := e.sink.GetUntracked(), e.typed
	common := 0
	for common < len(held) && common < len(text) && held[common] == text[common] {
		common++
	}
	for common > 0 && !startsRune(held[min(common, len(held)-1)]) {
		common--
	}
	for range utf8.RuneCountInString(held[common:]) {
		e.edit(func() []change { return e.st.deleteBy(e.st.prevChar, true) })
	}
	e.typeText(text[common:])
	e.typed = text
	if len(text) > 256 {
		e.typed = ""
		e.sink.Set("")
	}
}

func (e *ed) clearSink() {
	if e.composing.GetUntracked() == "" && e.sink.GetUntracked() != "" {
		e.typed = ""
		e.sink.Set("")
	}
}

// run runs a command.
func (e *ed) run(c Command) {
	s := e.st
	move := func(extend bool, f func(p pos) pos) { s.moveBy(extend, f); e.moved() }
	vert := func(extend bool, n int) {
		s.move(extend, func(sel selection) selection { return s.vertical(sel, n) })
		e.moved()
	}
	pageVert := func(extend bool, dir int) {
		s.move(extend, func(sel selection) selection {
			return s.vertical(sel, e.pageStep(s.disp.rowOf(sel.head), dir))
		})
		e.moved()
	}
	switch c {
	case MoveLeft, SelectLeft:
		s.moveChar(c == SelectLeft, true)
		e.moved()
	case MoveRight, SelectRight:
		s.moveChar(c == SelectRight, false)
		e.moved()
	case MoveUp, SelectUp:
		vert(c == SelectUp, -1)
	case MoveDown, SelectDown:
		vert(c == SelectDown, 1)
	case MovePageUp, SelectPageUp:
		pageVert(c == SelectPageUp, -1)
	case MovePageDown, SelectPageDown:
		pageVert(c == SelectPageDown, 1)
	case MoveWordLeft, SelectWordLeft:
		move(c == SelectWordLeft, s.wordLeft)
	case MoveWordRight, SelectWordRight:
		move(c == SelectWordRight, s.wordRight)
	case MoveSubwordLeft, SelectSubwordLeft:
		move(c == SelectSubwordLeft, s.subwordLeft)
	case MoveSubwordRight, SelectSubwordRight:
		move(c == SelectSubwordRight, s.subwordRight)
	case MoveLineStart, SelectLineStart:
		move(c == SelectLineStart, s.lineStart)
	case MoveLineEnd, SelectLineEnd:
		move(c == SelectLineEnd, s.lineEnd)
	case MoveDocumentStart, SelectDocumentStart:
		move(c == SelectDocumentStart, func(pos) pos { return pos{} })
	case MoveDocumentEnd, SelectDocumentEnd:
		move(c == SelectDocumentEnd, func(pos) pos { return s.r().end() })
	case MoveToMatchingBracket:
		move(false, func(p pos) pos {
			if _, m, ok := s.matchingBracket(p); ok {
				return m
			}
			return p
		})
	case SelectAll:
		s.setSels([]selection{{anchor: pos{}, head: s.r().end(), goal: -1}})
		e.moved()
	case SelectLine:
		s.selectLine()
		e.moved()
	case SelectNextOccurrence:
		s.selectNext()
		e.moved()
	case SelectPreviousOccurrence:
		s.selectPrevious()
		e.moved()
	case SelectWord:
		next := make([]selection, len(s.sels))
		for i, sel := range s.sels {
			a, b := s.lang.wordAt(s.line(sel.head.line), sel.head.col)
			next[i] = selection{anchor: pos{sel.head.line, a}, head: pos{sel.head.line, b}, goal: -1}
		}
		s.setSels(next)
		e.moved()
	case MoveParagraphUp, SelectParagraphUp, MoveParagraphDown, SelectParagraphDown:
		down := c == MoveParagraphDown || c == SelectParagraphDown
		s.moveBy(c == SelectParagraphUp || c == SelectParagraphDown, func(p pos) pos { return s.paragraphEdge(p, down) })
		e.moved()
	case SelectAllOccurrences:
		s.selectAllOccurrences()
		e.moved()
	case AddCaretAbove:
		s.addCaret(-1)
		e.moved()
	case AddCaretBelow:
		s.addCaret(1)
		e.moved()
	case SingleSelection:
		if len(s.sels) > 1 {
			s.setSels([]selection{s.primary()})
		} else if p := s.primary(); !p.empty() {
			s.setSels([]selection{caret(p.head)})
		}
		e.moved()
	case DeleteBackward:
		e.edit(func() []change { return s.deleteBy(s.prevChar, true) })
		e.checkCompletion()
	case DeleteForward:
		e.edit(func() []change { return s.deleteBy(s.nextChar, false) })
	case DeleteWordLeft:
		e.edit(func() []change { return s.deleteBy(s.wordLeft, false) })
	case DeleteWordRight:
		e.edit(func() []change { return s.deleteBy(s.wordRight, false) })
	case DeleteToLineStart:
		e.edit(func() []change { return s.deleteBy(func(p pos) pos { return pos{p.line, 0} }, false) })
	case DeleteToLineEnd:
		e.edit(func() []change { return s.deleteBy(s.lineEnd, false) })
	case DeleteLine:
		e.edit(s.deleteLines)
	case Newline:
		e.endCompletion()
		e.edit(s.newline)
	case NewlineBelow:
		s.moveBy(false, s.lineEnd)
		e.edit(s.newline)
	case NewlineAbove:
		e.edit(func() []change {
			s.moveBy(false, func(p pos) pos { return pos{p.line, 0} })
			changes := s.insert("\n", false)
			s.moveBy(false, func(p pos) pos { return pos{p.line - 1, 0} })
			return changes
		})
	case Indent:
		e.edit(s.indent)
	case Outdent:
		e.edit(s.outdent)
	case ToggleComment:
		e.edit(s.toggleComment)
	case ToggleBlockComment:
		e.edit(s.toggleBlockComment)
	case SortLinesAscending, SortLinesDescending:
		e.edit(func() []change { return s.sortLines(c == SortLinesDescending) })
	case TransformToUppercase:
		e.edit(func() []change { return s.transform(strings.ToUpper) })
	case TransformToLowercase:
		e.edit(func() []change { return s.transform(strings.ToLower) })
	case TransformToTitleCase:
		e.edit(func() []change { return s.transform(titleCase) })
	case TrimTrailingWhitespace:
		e.edit(s.trimTrailing)
	case MoveLinesUp, MoveLinesDown:
		e.edit(func() []change {
			if c == MoveLinesUp {
				return s.moveLines(-1)
			}
			return s.moveLines(1)
		})
	case DuplicateLinesUp, DuplicateLinesDown:
		e.edit(func() []change { return s.duplicateLines(c == DuplicateLinesUp) })
	case JoinLines:
		e.edit(s.joinLines)
	case TransposeCharacters:
		e.edit(s.transpose)
	case Undo, Redo:
		if e.p.ReadOnly {
			return
		}
		take := s.buf.takeUndo
		if c == Redo {
			take = s.buf.takeRedo
		}
		if changes, sels, ok := take(); ok {
			s.afterEdit(changes)
			s.setSels(slices.Clone(sels))
			e.changed(changes, true)
			e.reveal(s.primary().head, false)
		}
	case Fold:
		e.fold(s.primary().head.line, true)
	case Unfold:
		e.fold(s.primary().head.line, false)
	case FoldAll:
		s.folded = slices.Clone(s.foldCandidates())
		e.foldsChanged()
	case UnfoldAll:
		s.folded = nil
		e.foldsChanged()
	case FoldRecursive:
		(&Ref{e}).FoldRecursive(s.primary().head.line)
	case UnfoldRecursive:
		(&Ref{e}).UnfoldRecursive(s.primary().head.line)
	case FoldSelection:
		for _, sel := range slices.Clone(s.sels) {
			if a, b := sel.start(), sel.end(); b.line > a.line {
				(&Ref{e}).FoldRange(FoldRange{a.line, b.line})
			}
		}
	case FindNext, FindPrevious:
		e.findStep(c == FindNext)
	case FindWithSelection:
		if e.p.OnFindWithSelection != nil {
			p := s.primary()
			text := s.r().slice(p.start(), p.end())
			if p.empty() {
				a, b := s.lang.wordAt(s.line(p.head.line), p.head.col)
				text = s.line(p.head.line)[a:b]
			}
			e.p.OnFindWithSelection(text)
		}
	case Copy, Cut:
		text, _ := s.copyText()
		e.cx.SetClipboard(text)
		if c == Cut {
			e.edit(func() []change {
				for _, sel := range s.sels {
					if !sel.empty() {
						return s.deleteBy(func(p pos) pos { return p }, false)
					}
				}
				return s.deleteLines()
			})
		}
	case Paste:
		e.cx.ReadClipboard(func(text string) {
			if text != "" {
				e.edit(func() []change { return s.paste(text, false) })
			}
		})
	case ShowCompletions:
		e.requestCompletion(CompletionInvoked, "")
	case GoToDefinition:
		e.requestDefinition(s.primary().head, DefinitionKey)
	case ShowCodeActions:
		if e.p.OnCodeActionRequest != nil {
			p := s.primary()
			req := CodeActionRequest{Range: e.rangeOf(span{p.start(), p.end()}), Position: e.position(p.head)}
			if b, ok := (&Ref{e}).CaretBounds(); ok {
				req.Bounds = &b
			}
			e.p.OnCodeActionRequest(req)
		}
	case ExpandSelection:
		e.expandSelections()
	case ShrinkSelection:
		e.shrinkSelections()
	case UndoSelection:
		e.stepSelections(-1)
	case RedoSelection:
		e.stepSelections(1)
	case SplitSelectionIntoLines:
		s.splitLines()
		e.moved()
	}
}

// keys binds the editor's keys while it has the focus: Apple's
// conventions on Apple platforms, the others' elsewhere, on a common set.
func (e *ed) keys(cx *core.Scope) {
	apple := core.Untracked(cx, cx.Env().AppleKeys)
	mod := "ctrl"
	if apple {
		mod = "cmd"
	}
	word := "ctrl"
	if apple {
		word = "alt"
	}
	bind := func(c Command, keys ...string) {
		for _, k := range keys {
			cx.OnKeyWith(k, core.KeyOptions{When: core.KeyAlways, Repeat: true}, func() { e.run(c) })
		}
	}
	bind(MoveLeft, "left")
	bind(MoveRight, "right")
	bind(MoveUp, "up")
	bind(MoveDown, "down")
	bind(SelectLeft, "shift+left")
	bind(SelectRight, "shift+right")
	bind(SelectUp, "shift+up")
	bind(SelectDown, "shift+down")
	bind(MoveWordLeft, word+"+left")
	bind(MoveWordRight, word+"+right")
	bind(SelectWordLeft, word+"+shift+left")
	bind(SelectWordRight, word+"+shift+right")
	bind(MovePageUp, "pageup")
	bind(MovePageDown, "pagedown")
	bind(SelectPageUp, "shift+pageup")
	bind(SelectPageDown, "shift+pagedown")
	bind(DeleteBackward, "backspace", "shift+backspace")
	bind(DeleteForward, "delete")
	bind(DeleteWordLeft, word+"+backspace")
	bind(DeleteWordRight, word+"+delete")
	bind(Newline, "enter", "shift+enter")
	bind(NewlineBelow, mod+"+enter")
	bind(NewlineAbove, mod+"+shift+enter")
	bind(Indent, "tab", mod+"+]")
	bind(Outdent, "shift+tab", mod+"+[")
	bind(Undo, mod+"+z")
	bind(Redo, mod+"+shift+z")
	bind(SelectAll, mod+"+a")
	bind(SelectLine, mod+"+l")
	bind(SelectNextOccurrence, mod+"+d")
	bind(SelectAllOccurrences, mod+"+shift+l")
	bind(AddCaretAbove, mod+"+alt+up")
	bind(AddCaretBelow, mod+"+alt+down")
	bind(SingleSelection, "escape")
	bind(MoveLinesUp, "alt+up")
	bind(MoveLinesDown, "alt+down")
	bind(DuplicateLinesUp, "alt+shift+up")
	bind(DuplicateLinesDown, "alt+shift+down")
	bind(DeleteLine, mod+"+shift+k")
	bind(ToggleComment, mod+"+/")
	bind(ToggleBlockComment, "shift+alt+a")
	bind(MoveToMatchingBracket, mod+"+shift+\\")
	bind(JoinLines, "ctrl+j")
	bind(FindNext, "f3")
	bind(FindPrevious, "shift+f3")
	bind(GoToDefinition, "f12")
	bind(ShowCodeActions, mod+"+.")
	bind(Copy, mod+"+c")
	bind(Cut, mod+"+x")
	bind(SplitSelectionIntoLines, "shift+alt+i")
	if apple {
		bind(MoveLineStart, "cmd+left", "home", "ctrl+a")
		bind(MoveLineEnd, "cmd+right", "end", "ctrl+e")
		bind(SelectLineStart, "cmd+shift+left", "shift+home")
		bind(SelectLineEnd, "cmd+shift+right", "shift+end")
		bind(MoveDocumentStart, "cmd+up")
		bind(MoveDocumentEnd, "cmd+down")
		bind(SelectDocumentStart, "cmd+shift+up")
		bind(SelectDocumentEnd, "cmd+shift+down")
		bind(DeleteToLineStart, "cmd+backspace")
		bind(DeleteToLineEnd, "cmd+delete", "ctrl+k")
		bind(TransposeCharacters, "ctrl+t")
		bind(MoveSubwordLeft, "ctrl+alt+left")
		bind(MoveSubwordRight, "ctrl+alt+right")
		bind(SelectSubwordLeft, "ctrl+alt+shift+left")
		bind(SelectSubwordRight, "ctrl+alt+shift+right")
		bind(FindNext, "cmd+g")
		bind(FindPrevious, "cmd+shift+g")
		bind(FindWithSelection, "cmd+e")
		bind(Fold, "cmd+alt+[")
		bind(Unfold, "cmd+alt+]")
		bind(UndoSelection, "cmd+u")
		bind(RedoSelection, "cmd+shift+u")
		bind(ExpandSelection, "ctrl+shift+cmd+right")
		bind(ShrinkSelection, "ctrl+shift+cmd+left")
	} else {
		bind(MoveLineStart, "home")
		bind(MoveLineEnd, "end")
		bind(SelectLineStart, "shift+home")
		bind(SelectLineEnd, "shift+end")
		bind(MoveDocumentStart, "ctrl+home")
		bind(MoveDocumentEnd, "ctrl+end")
		bind(SelectDocumentStart, "ctrl+shift+home")
		bind(SelectDocumentEnd, "ctrl+shift+end")
		bind(DeleteToLineStart, "ctrl+shift+backspace")
		bind(DeleteToLineEnd, "ctrl+shift+delete")
		bind(Redo, "ctrl+y")
		bind(Fold, "ctrl+shift+[")
		bind(Unfold, "ctrl+shift+]")
		bind(UndoSelection, "ctrl+u")
		bind(RedoSelection, "ctrl+shift+u")
		bind(ExpandSelection, "shift+alt+right")
		bind(ShrinkSelection, "shift+alt+left")
	}
}

// reveal scrolls p into view, a row's margin around it, to the middle
// with center.
func (e *ed) reveal(p pos, center bool) {
	vp := e.viewport.GetUntracked()
	if vp.Height == 0 || e.st.disp.count() == 0 {
		return
	}
	row := e.st.disp.rowOf(p)
	top := e.rowTop(row)
	rh := e.rowHeight(row)
	y := float32(e.scrollY.GetUntracked())
	h := float32(vp.Height)
	around := e.p.CursorSurroundingLines
	if around <= 0 {
		around = 1
	}
	margin := min(float32(around)*e.lh, h/4)
	to := y
	switch {
	case center:
		to = top - h/2 + rh/2
	case top-margin < y:
		to = top - margin
	case top+rh+margin > y+h:
		to = top + rh + margin - h
	}
	to = max(min(to, e.contentHeight()-h), 0)
	if to != y {
		e.vs.ScrollTo(core.Point{Y: core.Points(to)}, false)
		e.scrollY.Set(core.Points(to))
	}
	if !e.p.SoftWrap {
		x := e.xOf(p)
		cw := e.lineCharW(p.line)
		sx := float32(e.scrollX.GetUntracked())
		w := float32(vp.Width) - e.gutterWidth()
		toX := sx
		switch {
		case x-cw < sx:
			toX = max(x-4*cw, 0)
		case x+2*cw > sx+w:
			toX = x + 4*cw - w
		}
		if toX != sx {
			e.hs.ScrollTo(core.Point{X: core.Points(toX)}, false)
			e.scrollX.Set(core.Points(toX))
		}
	}
}

// xOf is where p is across its row, in the rows' box.
func (e *ed) xOf(p pos) float32 {
	if e.st.disp.count() == 0 {
		return pad
	}
	d := e.st.disp.row(e.st.disp.rowOf(p), e.st.r())
	if d.block != nil {
		return pad
	}
	return pad + float32(e.colAtEdge(p.line, p.col, edgeCaret)-e.colAtEdge(p.line, d.start, edgeStart))*e.lineCharW(p.line)
}

// posAt is the place at pt in the rows' box.
func (e *ed) posAt(pt core.Point) pos {
	n := e.st.disp.count()
	if n == 0 || float32(pt.Y) < 0 {
		return pos{}
	}
	row := e.rowAtY(float32(pt.Y))
	if row < 0 {
		return pos{}
	}
	if row >= n {
		return e.st.r().end()
	}
	d := e.st.disp.row(row, e.st.r())
	if d.block != nil {
		line := min(max(d.block.startLine, 0), e.st.r().lines()-1)
		return pos{line, 0}
	}
	l := e.st.line(d.line)
	end := d.end
	if row+1 < n {
		next := e.st.disp.row(row+1, e.st.r())
		if next.block == nil && next.line == d.line && end > d.start {
			_, w := utf8.DecodeLastRuneInString(l[:end])
			end -= w
		}
	}
	cw := e.lineCharW(d.line)
	col := e.colAtEdge(d.line, d.start, edgeStart) + int((float32(pt.X)-pad+cw/2)/cw)
	return pos{d.line, e.byteAtShownCol(d.line, d.start, end, col)}
}

func (e *ed) gutterWidth() float32 {
	if e.p.NoLineNumbers && e.p.NoFolding {
		return e.stripWidth()
	}
	w := e.stripWidth()
	if !e.p.NoLineNumbers {
		w += float32(max(len(itoa(e.st.r().lines())), 2))*e.charW + 12
	}
	if !e.p.NoFolding {
		w += e.lh
	}
	return w + 4
}

func (e *ed) contentHeight() float32 {
	rows := e.totalRowsHeight()
	switch {
	case e.autoHeight() || e.p.ScrollBeyondLastLine < 0:
		return rows
	case e.p.ScrollBeyondLastLine > 0:
		return rows + float32(e.p.ScrollBeyondLastLine)*e.lh
	}
	h := float32(e.viewport.GetUntracked().Height)
	return rows + max(h-2*e.lh, 0)
}

// autoHeight reports whether the editor grows with its text.
func (e *ed) autoHeight() bool { return e.p.MinRows > 0 || e.p.MaxRows > 0 }

// rootHeight is the height of an editor growing with its text: its rows
// within MinRows and MaxRows.
func (e *ed) rootHeight() float32 {
	n := e.st.disp.count()
	if e.uniform {
		if e.p.MinRows > 0 {
			n = max(n, e.p.MinRows)
		}
		if e.p.MaxRows > 0 {
			n = min(n, e.p.MaxRows)
		}
		return float32(n) * e.lh
	}
	h := e.totalRowsHeight()
	if e.p.MaxRows > 0 && n > e.p.MaxRows {
		h = e.rowTop(e.p.MaxRows)
	}
	if e.p.MinRows > 0 {
		h = max(h, float32(e.p.MinRows)*e.lh)
	}
	return h
}

// computeWindowRows computes the display-row window [start, end) to materialize.
func (e *ed) computeWindowRows() [2]int {
	e.textRev.Get()
	vp := e.viewport.Get()
	y := float32(e.scrollY.Get())
	n := e.st.disp.count()
	if n == 0 {
		return [2]int{}
	}
	first := e.rowAtYClamped(y)
	vh := float32(vp.Height)
	if vh <= 0 {
		vh = 40 * e.lh
	}
	last := min(e.rowAtYClamped(y+vh)+1, n)
	s, end := e.win.Span(first, max(last, first), n)
	return [2]int{s, end}
}

// windowRows is the rows made (tracked).
func (e *ed) windowRows() (int, int) {
	r := e.computeWindowRows()
	return r[0], r[1]
}

// highlight hands the next job to a goroutine of its own.
func (e *ed) highlight(from, to int) {
	if e.hlRunning || e.hl == nil || e.st.disp.count() == 0 {
		return
	}
	r := e.st.r()
	lineFrom := e.st.disp.row(min(from, max(e.st.disp.count()-1, 0)), r).line
	lineTo := e.st.disp.row(min(max(to-1, 0), max(e.st.disp.count()-1, 0)), r).line + 1
	hl := e.hl
	start, end, ok := hl.next(r, lineFrom, lineTo)
	if !ok {
		return
	}
	version := e.st.buf.version
	lexer, app := hl.lexer, hl.app
	var lines []string
	if app != nil {
		// The app's highlighter sees the whole text.
		lines = make([]string, r.lines())
		for i := range lines {
			lines[i] = r.line(i)
		}
	} else {
		lines = make([]string, end-start)
		for i := range lines {
			lines[i] = r.line(start + i)
		}
	}
	e.hlRunning = true
	go func() {
		var toks [][]tok
		if app != nil {
			toks = syntax.HighlightLines(app, lines, start, end)
		} else {
			toks = syntax.LexLines(lexer, lines)
		}
		e.cx.Post(func() {
			e.hlRunning = false
			if e.hl == hl && e.st.buf.version == version {
				hl.take(start, toks)
				e.hlRev.Update(inc)
			}
			var s, end int
			e.cx.Untrack(func() { s, end = e.windowRows() })
			e.highlight(s, end)
		})
	}()
}

// setSearch finds q's matches.
func (e *ed) setSearch(q Search) {
	turnedOn := q.InSelection && !e.search.InSelection
	e.search = q
	e.re = nil
	result := SearchResult{Current: -1}
	if turnedOn {
		e.scope = nil
		for _, s := range e.st.sels {
			if s.empty() {
				e.scope = append(e.scope, span{pos{s.head.line, 0}, pos{s.head.line, len(e.st.line(s.head.line))}})
			} else {
				e.scope = append(e.scope, span{s.start(), s.end()})
			}
		}
	}
	if !q.InSelection {
		e.scope = nil
	}
	e.searchErr = ""
	if q.Query != "" {
		re, err := compile(q)
		if err != nil {
			e.searchErr = err.Error()
		}
		e.re = re
	}
	e.findMatches()
	if e.p.OnSearchChange != nil {
		result.Count, result.Current, result.Error = len(e.matches), e.currentMatch(), e.searchErr
		e.p.OnSearchChange(result)
	}
}

// reportSearch reports the matches of the search after an edit or a
// move, as NSH's editor does, while there is a query.
func (e *ed) reportSearch() {
	if e.search.Query != "" && e.p.OnSearchChange != nil {
		e.p.OnSearchChange(SearchResult{Count: len(e.matches), Current: e.currentMatch(), Error: e.searchErr})
	}
}

func (e *ed) cancelSearch() {
	e.searchGen++
	if e.searchCancel != nil {
		e.searchCancel.Store(true)
		e.searchCancel = nil
	}
	if e.searchStop != nil {
		e.searchStop()
		e.searchStop = nil
	}
}

func (e *ed) findMatches() {
	e.cancelSearch()
	e.matches = nil
	if e.re == nil {
		e.searchComplete = true
		e.matchRev.Update(inc)
		return
	}
	if e.st.r().lines() <= syncSearchLines {
		e.matches = findAll(e.st.r(), e.re, e.scope)
		e.searchComplete = true
		e.matchRev.Update(inc)
		return
	}
	e.searchComplete = false
	e.matchRev.Update(inc)
	e.startAsyncSearch(false)
}

// updateSearchAfterEdit updates search matches after an edit and reports
// whether matchRev needs to be bumped inside the caller's batch.
func (e *ed) updateSearchAfterEdit(changes []change) bool {
	if e.re == nil {
		if len(e.matches) > 0 {
			e.matches = nil
			return true
		}
		return false
	}
	if e.st.r().lines() <= syncSearchLines {
		e.cancelSearch()
		e.matches = findAll(e.st.r(), e.re, e.scope)
		e.searchComplete = true
		return true
	}
	if patched, changed := e.patchMatches(changes); patched {
		return changed
	}
	e.cancelSearch()
	e.searchComplete = false
	e.startAsyncSearch(true)
	return false
}

func (e *ed) patchMatches(changes []change) (patched, changed bool) {
	if !e.searchComplete || len(e.matches) >= maxMatches || len(e.scope) > 0 || len(changes) != 1 {
		return false, false
	}
	c := changes[0]
	oldFrom, oldTo := c.from.line, c.oldEnd.line+1
	newFrom, newTo := c.from.line, c.newEnd.line+1
	if newTo-newFrom > 64 {
		return false, false
	}
	lineDelta := (newTo - newFrom) - (oldTo - oldFrom)
	r := e.st.r()
	var freshBuf [8]span
	fresh := freshBuf[:0]
	for line := newFrom; line < newTo && line < r.lines(); line++ {
		fresh = findLineMatchesAppend(fresh, line, r.line(line), e.re)
	}
	lo := sort.Search(len(e.matches), func(i int) bool { return e.matches[i].from.line >= oldFrom })
	hi := lo
	for hi < len(e.matches) && e.matches[hi].from.line < oldTo {
		hi++
	}
	if len(e.matches)-(hi-lo)+len(fresh) >= maxMatches {
		return false, false
	}
	if lineDelta == 0 && len(fresh) == hi-lo {
		if slices.Equal(e.matches[lo:hi], fresh) {
			return true, false
		}
		copy(e.matches[lo:hi], fresh)
		return true, true
	}
	e.matches = slices.Replace(e.matches, lo, hi, fresh...)
	if lineDelta != 0 {
		for i := lo + len(fresh); i < len(e.matches); i++ {
			e.matches[i].from.line += lineDelta
			e.matches[i].to.line += lineDelta
		}
	}
	return true, true
}

func (e *ed) startAsyncSearch(debounce bool) {
	if e.re == nil {
		return
	}
	gen := e.searchGen
	run := func() {
		e.searchStop = nil
		if e.searchGen != gen || e.re == nil {
			return
		}
		cancel := &atomic.Bool{}
		e.searchCancel = cancel
		snap := e.st.r().snapshot()
		re := e.re
		scope := slices.Clone(e.scope)
		version := e.st.buf.version
		go func() {
			found, ok := findAllCancelable(snap, re, scope, cancel)
			if !ok {
				return
			}
			e.cx.Post(func() {
				if e.searchGen != gen || e.st.buf.version != version {
					return
				}
				e.searchCancel = nil
				e.matches = found
				e.searchComplete = true
				e.matchRev.Update(inc)
				e.reportSearch()
			})
		}()
	}
	if debounce {
		e.searchStop = e.cx.AfterFunc(searchDebounce, run)
		return
	}
	run()
}

func (e *ed) ensureMatchesSync() {
	if e.re == nil || e.searchComplete {
		return
	}
	e.cancelSearch()
	e.matches = findAll(e.st.r(), e.re, e.scope)
	e.searchComplete = true
	e.matchRev.Update(inc)
}

// currentMatch is the match the primary selection is on, -1 for none.
func (e *ed) currentMatch() int {
	p := e.st.primary()
	start, end := p.start(), p.end()
	i := sort.Search(len(e.matches), func(i int) bool { return !e.matches[i].from.less(start) })
	if i < len(e.matches) && e.matches[i].from == start && e.matches[i].to == end {
		return i
	}
	return -1
}

func (e *ed) findStep(next bool) {
	e.ensureMatchesSync()
	if len(e.matches) == 0 {
		return
	}
	p := e.st.primary()
	i := matchBefore(e.matches, p.start())
	if next {
		i = matchAfter(e.matches, p.end())
	}
	m := e.matches[i]
	e.st.setSels([]selection{{anchor: m.from, head: m.to, goal: -1}})
	e.moved()
}

// replace replaces the current match with with and selects the next.
func (e *ed) replace(with string) {
	e.ensureMatchesSync()
	i := e.currentMatch()
	if i < 0 {
		e.findStep(true)
		return
	}
	m := e.matches[i]
	text := expand(e.re, e.search.Regex, e.st.line(m.from.line), m, with)
	e.st.setSels([]selection{{anchor: m.from, head: m.to, goal: -1}})
	e.edit(func() []change { return e.st.paste(text, false) })
	e.findStep(true)
}

// replaceAll replaces every match as one edit.
func (e *ed) replaceAll(with string) int {
	e.ensureMatchesSync()
	if len(e.matches) == 0 || e.p.ReadOnly {
		return 0
	}
	edits := make([]edit, len(e.matches))
	if !e.search.Regex {
		for i, m := range e.matches {
			edits[i] = edit{from: m.from, to: m.to, text: with}
		}
	} else {
		cachedLine := -1
		var line string
		var submatches [][]int
		mi := 0
		for i, m := range e.matches {
			if m.from.line != cachedLine {
				cachedLine = m.from.line
				line = e.st.line(cachedLine)
				submatches = e.re.FindAllStringSubmatchIndex(line, -1)
				mi = 0
			}
			for mi < len(submatches) && (submatches[mi][0] < m.from.col || (submatches[mi][0] == m.from.col && submatches[mi][1] != m.to.col)) {
				mi++
			}
			text := with
			if mi < len(submatches) && submatches[mi][0] == m.from.col && submatches[mi][1] == m.to.col {
				text = string(e.re.ExpandString(nil, with, line, submatches[mi]))
				mi++
			}
			edits[i] = edit{from: m.from, to: m.to, text: text}
		}
	}
	n := len(edits)
	e.edit(func() []change {
		before := slices.Clone(e.st.sels)
		changes := e.st.buf.apply(edits)
		next := make([]selection, len(e.st.sels))
		for i, sel := range e.st.sels {
			next[i] = selection{anchor: mapThrough(changes, sel.anchor, false), head: mapThrough(changes, sel.head, false), goal: -1}
		}
		e.st.afterEdit(changes)
		e.st.setSels(next)
		e.st.buf.record(changes, before, slices.Clone(e.st.sels), kindOther)
		return changes
	})
	return n
}

func cmpPos(a, b pos) int {
	if a.line != b.line {
		return cmp.Compare(a.line, b.line)
	}
	return cmp.Compare(a.col, b.col)
}

// indexMarks records multi-line mark indices and the maximum line span of e.marks.
func (e *ed) indexMarks() {
	e.multiMarks = e.multiMarks[:0]
	reach := 0
	for i := range e.marks {
		if span := e.marks[i].to.line - e.marks[i].from.line; span > 0 {
			e.multiMarks = append(e.multiMarks, i)
			reach = max(reach, span)
		}
	}
	e.markReach = reach
}

// visitLineMarks calls fn for every mark in e.marks that can cover line
// (from.line <= line <= to.line), in e.marks order.
func (e *ed) visitLineMarks(line int, fn func(m *mark)) {
	if len(e.marks) == 0 {
		return
	}
	if len(e.multiMarks) > 0 {
		lo := sort.Search(len(e.multiMarks), func(i int) bool {
			return e.marks[e.multiMarks[i]].from.line >= line-e.markReach
		})
		for i := lo; i < len(e.multiMarks); i++ {
			m := &e.marks[e.multiMarks[i]]
			if m.from.line >= line {
				break
			}
			if m.to.line >= line {
				fn(m)
			}
		}
	}
	from := sort.Search(len(e.marks), func(i int) bool {
		return e.marks[i].from.line >= line
	})
	for i := from; i < len(e.marks) && e.marks[i].from.line == line; i++ {
		m := &e.marks[i]
		if m.to.line >= line {
			fn(m)
		}
	}
}

// setMarks resolves the app's diagnostics and decorations.
func (e *ed) setMarks(diags []Diagnostic, decos []Decoration) {
	hadInlays := e.hasInlays
	var oldInlays []inlayMark
	if hadInlays {
		oldInlays = e.inlayMarks()
	}
	total := len(diags) + len(decos)
	if cap(e.marks) < total {
		e.marks = make([]mark, 0, total)
	} else {
		clear(e.marks)
		e.marks = e.marks[:0]
	}
	var diagStore []Diagnostic
	if len(diags) > 0 {
		diagStore = make([]Diagnostic, len(diags))
		copy(diagStore, diags)
	}
	for i := range diagStore {
		d := &diagStore[i]
		from, to := e.pos(d.Range.Start), e.pos(d.Range.End)
		if from == to {
			// An empty range marks the character after it, or before it
			// at a line's end.
			if l := e.st.line(from.line); from.col < len(l) {
				to = e.st.nextChar(from)
			} else if from.col > 0 {
				from = e.st.prevChar(from)
			}
		}
		e.marks = append(e.marks, mark{from: from, to: to, diag: d})
	}
	hasShapes, hasInlays := false, false
	hasLineBoxes, hasBlocks, hasLineMetrics, hasRuler := false, false, false, false
	strip := false
	lines := e.st.r().lines()
	var decoStore []Decoration
	if len(decos) > 0 {
		decoStore = make([]Decoration, len(decos))
		copy(decoStore, decos)
	}
	for i := range decoStore {
		d := &decoStore[i]
		if d.Inlay != "" {
			hasInlays = true
		} else if d.Block {
			if d.Replace != nil || d.Hidden {
				hasBlocks = true
			}
		} else if d.Hidden || d.Replace != nil {
			hasShapes = true
		}
		if !d.Block {
			if d.LineClass != "" {
				hasLineBoxes = true
			}
			if (!hasLineBoxes || !hasLineMetrics) && !d.LineStyle.IsZero() {
				if !hasLineBoxes && hasLineBoxStyle(d.LineStyle) {
					hasLineBoxes = true
				}
				if !hasLineMetrics && hasLineTextStyle(d.LineStyle) {
					hasLineMetrics = true
				}
			}
		}
		if d.Gutter != nil {
			strip = true
		}
		if d.OverviewRuler != nil {
			hasRuler = true
		}
		after := d.Range.Start.Column > 0 || d.Range.Start.Line >= lines
		e.marks = append(e.marks, mark{from: e.pos(d.Range.Start), to: e.pos(d.Range.End), after: after, deco: d})
	}
	e.hasShapes, e.hasInlays = hasShapes, hasInlays
	e.hasLineBoxes, e.hasBlocks, e.hasLineMetrics, e.hasRuler = hasLineBoxes, hasBlocks, hasLineMetrics, hasRuler
	slices.SortStableFunc(e.marks, func(a, b mark) int { return cmpPos(a.from, b.from) })
	e.indexMarks()
	var newInlays []inlayMark
	if hasInlays {
		newInlays = e.inlayMarks()
	}
	inlaysChanged := (hadInlays || hasInlays) && !slices.Equal(oldInlays, newInlays)
	e.inlayCache = nil
	layoutChanged := e.syncLayout(inlaysChanged && e.p.SoftWrap)
	if inlaysChanged {
		e.measure()
		e.measureInlays()
		layoutChanged = true
	}
	e.cx.Batch(func() {
		e.marksRev.Update(inc)
		if strip != e.strip {
			// The text moves over or back, and may wrap otherwise.
			e.strip = strip
			e.wrapToWidth()
			e.textRev.Update(inc)
		} else if layoutChanged {
			e.textRev.Update(inc)
		}
	})
}

// fold folds or unfolds the fold starting on line, or the innermost one
// around it.
func (e *ed) fold(line int, fold bool) {
	s := e.st
	if !fold {
		before := len(s.folded)
		s.folded = slices.DeleteFunc(s.folded, func(f foldRange) bool { return f.start == line || f.start < line && line <= f.end })
		if len(s.folded) != before {
			e.foldsChanged()
		}
		return
	}
	var best *foldRange
	for i, f := range s.foldCandidates() {
		if f.start == line {
			best = &s.foldCandidates()[i]
			break
		}
		if f.start < line && line <= f.end && (best == nil || f.start > best.start) {
			best = &s.foldCandidates()[i]
		}
	}
	if best == nil || slices.Contains(s.folded, *best) {
		return
	}
	s.folded = append(s.folded, *best)
	// Carets inside it go to the end of its first line.
	sels := slices.Clone(s.sels)
	for i, sel := range sels {
		if sel.head.line > best.start && sel.head.line <= best.end {
			sels[i] = caret(pos{best.start, len(s.line(best.start))})
		}
	}
	s.sels = sels
	e.foldsChanged()
}

func (e *ed) foldsChanged() {
	e.st.relayout()
	e.rebuildGeometry()
	e.textRev.Update(inc)
	e.selRev.Update(inc)
	if e.p.OnFoldChange != nil {
		e.p.OnFoldChange(e.folds())
	}
}

// folds are the folded ranges in the order of their lines, as NSH's.
func (e *ed) folds() []FoldRange {
	out := make([]FoldRange, len(e.st.folded))
	for i, f := range e.st.folded {
		out[i] = FoldRange{f.start, f.end}
	}
	slices.SortStableFunc(out, func(a, b FoldRange) int { return cmp.Or(a.StartLine-b.StartLine, a.EndLine-b.EndLine) })
	return out
}

// typedTrigger is the trigger of CompletionTriggerCharacters the text
// before the primary caret ends in, the longest; "" for none.
func (e *ed) typedTrigger() string {
	h := e.st.primary().head
	before := e.st.line(h.line)[:h.col]
	found := ""
	for _, t := range e.p.CompletionTriggerCharacters {
		if t != "" && len(t) > len(found) && strings.HasSuffix(before, t) {
			found = t
		}
	}
	return found
}

// requestCompletion asks the app for completions at the primary caret.
func (e *ed) requestCompletion(trigger CompletionTrigger, char string) {
	if e.p.OnCompletionRequest == nil {
		return
	}
	h := e.st.primary().head
	a, _ := e.st.lang.wordAt(e.st.line(h.line), h.col)
	if trigger == CompletionCharacter {
		a = h.col
	}
	e.nextID++
	e.comp = completion{id: e.nextID, start: pos{h.line, a}}
	e.compRev.Update(inc)
	e.p.OnCompletionRequest(CompletionRequest{ID: e.nextID, Offset: e.offset(h), Position: e.position(h),
		Query: e.st.line(h.line)[a:h.col], QueryStart: e.offset(pos{h.line, a}), Trigger: trigger, Character: char})
}

// checkCompletion ends the session when the caret left its word.
func (e *ed) checkCompletion() {
	if e.comp.id == 0 {
		return
	}
	p := e.st.primary()
	h := p.head
	if !p.empty() || len(e.st.sels) > 1 || h.line != e.comp.start.line || h.col < e.comp.start.col {
		e.endCompletion()
		return
	}
	for _, r := range e.st.line(h.line)[e.comp.start.col:h.col] {
		if !e.st.lang.wordChar(r) {
			e.endCompletion()
			return
		}
	}
	if e.comp.partial {
		e.requestCompletion(CompletionTyping, "")
		return
	}
	e.compSel = 0
	e.compRev.Update(inc)
}

func (e *ed) endCompletion() {
	if e.comp.id != 0 {
		e.comp = completion{}
		e.compRev.Update(inc)
	}
}

// query is the session's query: from its start to the caret.
func (e *ed) query() string {
	h := e.st.primary().head
	if e.comp.id == 0 || h.line != e.comp.start.line || h.col < e.comp.start.col {
		return ""
	}
	return e.st.line(h.line)[e.comp.start.col:h.col]
}

// filtered is the items matching the query, best first: prefix matches,
// then the most compact subsequence, then their sort text.
func (e *ed) filtered() ([]CompletionItem, [][]int) {
	typed := e.query()
	q := strings.ToLower(typed)
	type scored struct {
		item                    CompletionItem
		prefix                  bool
		gaps, first, caseMisses int
		hits                    []int
	}
	var list []scored
	for _, it := range e.comp.items {
		text := it.FilterText
		if text == "" {
			text = it.Label
		}
		lower := strings.ToLower(text)
		hits, gaps, ok := subsequence(lower, q)
		if !ok {
			continue
		}
		first, misses := 0, 0
		if len(hits) > 0 {
			first = utf8.RuneCountInString(lower[:hits[0]])
			misses = caseMisses(text, typed, hits)
		}
		if it.FilterText != "" {
			hits, _, _ = subsequence(strings.ToLower(it.Label), q)
		}
		list = append(list, scored{it, strings.HasPrefix(lower, q), gaps, first, misses, hits})
	}
	// As NSH's: prefixes first, then the most compact matches, the
	// earliest, those in the query's case (rec puts receipt before
	// Receipt), then by sortText in any case.
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		switch {
		case a.prefix != b.prefix:
			return a.prefix
		case a.gaps != b.gaps:
			return a.gaps < b.gaps
		case a.first != b.first:
			return a.first < b.first
		case a.caseMisses != b.caseMisses:
			return a.caseMisses < b.caseMisses
		}
		ka, kb := sortText(a.item), sortText(b.item)
		if la, lb := strings.ToLower(ka), strings.ToLower(kb); la != lb {
			return la < lb
		}
		return ka < kb
	})
	items := make([]CompletionItem, len(list))
	hits := make([][]int, len(list))
	for i, s := range list {
		items[i], hits[i] = s.item, s.hits
	}
	return items, hits
}

// caseMisses counts the characters of text at hits, byte offsets of its
// lowercased form, in another case than typed's.
func caseMisses(text, typed string, hits []int) int {
	n := 0
	for i, c := range []rune(typed) {
		if i >= len(hits) || hits[i] >= len(text) {
			break
		}
		if r, _ := utf8.DecodeRuneInString(text[hits[i]:]); r != c {
			n++
		}
	}
	return n
}

func sortText(it CompletionItem) string {
	if it.SortText != "" {
		return it.SortText
	}
	return it.Label
}

// subsequence finds q's characters in order in text, the most compact
// match: the bytes matched and the characters between them.
func subsequence(text, q string) ([]int, int, bool) {
	if q == "" {
		return nil, 0, true
	}
	var best []int
	bestGaps := -1
	for start := range len(text) {
		if r, _ := utf8.DecodeRuneInString(text[start:]); r != firstRune(q) {
			continue
		}
		var hits []int
		at := start
		for _, c := range q {
			i := strings.IndexRune(text[at:], c)
			if i < 0 {
				hits = nil
				break
			}
			hits = append(hits, at+i)
			at += i + utf8.RuneLen(c)
		}
		if hits == nil {
			break
		}
		gaps := hits[len(hits)-1] - hits[0] - len(hits) + 1
		if bestGaps < 0 || gaps < bestGaps {
			best, bestGaps = hits, gaps
		}
	}
	return best, bestGaps, bestGaps >= 0
}

// accept puts item in place of its range, at the primary caret and every
// caret after the same text, as one undo step.
func (e *ed) accept(item CompletionItem) {
	text := item.InsertText
	if text == "" {
		text = item.Label
	}
	start := e.comp.start
	h := e.st.primary().head
	if item.Range != nil {
		start = e.pos(item.Range.Start)
	}
	prefix := e.st.r().slice(start, h)
	var edits []edit
	for _, sel := range e.st.sels {
		c := sel.head
		from := pos{c.line, c.col - len(prefix)}
		if from.col >= 0 && e.st.r().slice(from, c) == prefix {
			edits = append(edits, edit{from: from, to: c, text: text})
		}
	}
	e.endCompletion()
	e.edit(func() []change {
		before := slices.Clone(e.st.sels)
		e.st.buf.open = false
		changes := e.st.buf.apply(edits)
		next := make([]selection, len(e.st.sels))
		for i, sel := range e.st.sels {
			next[i] = caret(mapThrough(changes, sel.head, false))
		}
		e.st.afterEdit(changes)
		e.st.setSels(next)
		e.st.buf.record(changes, before, slices.Clone(e.st.sels), kindOther)
		return changes
	})
	if e.p.OnCompletionAccept != nil {
		e.p.OnCompletionAccept(CompletionAcceptEvent{Item: item})
	}
}

// requestDefinition asks the app for the definition of the word at p.
func (e *ed) requestDefinition(p pos, trigger DefinitionTrigger) {
	if e.p.OnDefinitionRequest == nil {
		return
	}
	l := e.st.line(p.line)
	a, b := e.st.lang.wordAt(l, p.col)
	if a == b {
		return
	}
	e.nextID++
	e.defID = e.nextID
	e.hoverWord = span{pos{p.line, a}, pos{p.line, b}}
	e.p.OnDefinitionRequest(DefinitionRequest{ID: e.nextID, Position: e.position(p), Offset: e.offset(p),
		Range: e.rangeOf(e.hoverWord), Trigger: trigger})
}

func (e *ed) hideLink() {
	e.defID = 0
	if e.hasLink.GetUntracked() {
		e.hasLink.Set(false)
	}
}

// pointer is a hover move at pt in the rows' box, with mods held.
func (e *ed) pointer(pt core.Point, page core.Point, mods core.Modifiers) {
	p := e.posAt(pt)
	l := e.st.line(p.line)
	a, b := e.st.lang.wordAt(l, p.col)
	word := span{pos{p.line, a}, pos{p.line, b}}
	cmd := mods.Control
	if core.Untracked(e.cx, e.cx.Env().AppleKeys) {
		cmd = mods.Platform
	}
	switch {
	case !cmd || mods.Alt || a == b:
		e.hideLink()
	case e.hasLink.GetUntracked() && !p.less(e.link.GetUntracked().from) && p.less(e.link.GetUntracked().to):
	case word != e.hoverWord || e.defID == 0:
		e.hideLink()
		e.requestDefinition(p, DefinitionHover)
	}
	if e.p.OnHover == nil {
		return
	}
	if e.hoverStop != nil {
		e.hoverStop()
	}
	e.hoverStop = e.cx.AfterFunc(hoverDelay, func() {
		var diags []Diagnostic
		e.visitLineMarks(p.line, func(m *mark) {
			if m.diag != nil && !p.less(m.from) && p.less(m.to) {
				diags = append(diags, *m.diag)
			}
		})
		var bounds core.Bounds
		if rs := e.rowRects(word.from, word.to, e.st.disp.rowOf(word.from), e.st.disp.rowOf(word.from)+1, nil, "", nil); len(rs) > 0 {
			b, _ := e.boxOf(rs[0])
			bounds = b.Page
		}
		e.p.OnHover(HoverEvent{Position: e.position(p), Offset: e.offset(p), Range: e.rangeOf(word), PagePosition: page, PageBounds: bounds,
			Modifiers: mods, Diagnostics: diags})
	})
}

func (e *ed) pointerLeft() {
	if e.hoverStop != nil {
		e.hoverStop()
		e.hoverStop = nil
	}
	e.hideLink()
	if e.p.OnHoverEnd != nil {
		e.p.OnHoverEnd()
	}
}

// pressDown places the caret at pt: a word with two clicks, a line with
// three, extending with Shift, adding a caret with Alt.
func (e *ed) pressDown(pt core.Point, clicks int, mods core.Modifiers) {
	e.endCompletion()
	e.st.buf.open = false
	p := e.posAt(pt)
	sel := caret(p)
	e.unit = max(min(clicks, 3), 1)
	switch e.unit {
	case 2:
		a, b := e.st.lang.wordAt(e.st.line(p.line), p.col)
		sel = selection{anchor: pos{p.line, a}, head: pos{p.line, b}, goal: -1}
	case 3:
		end := pos{p.line + 1, 0}
		if end.line >= e.st.r().lines() {
			end = e.st.r().end()
		}
		sel = selection{anchor: pos{p.line, 0}, head: end, goal: -1}
	}
	e.pressAt = sel
	e.block = mods.Alt && mods.Shift || mods.Control && mods.Alt && core.Untracked(e.cx, e.cx.Env().OS) == core.OSLinux
	if e.block {
		// A block from the press's x, as the pointer drags it.
		e.blockAt = pt
		e.st.setSels(e.blockSels(pt))
		e.moved()
		return
	}
	switch {
	case mods.Shift:
		pr := e.st.primary()
		e.st.setSels(append(slices.Clone(e.st.sels[:len(e.st.sels)-1]), selection{anchor: pr.anchor, head: p, goal: -1}))
		e.pressAt = selection{anchor: pr.anchor, head: pr.anchor, goal: -1}
	case mods.Alt:
		e.st.setSels(append(slices.Clone(e.st.sels), sel))
	default:
		e.st.setSels([]selection{sel})
	}
	e.moved()
	cmd := mods.Control
	if core.Untracked(e.cx, e.cx.Env().AppleKeys) {
		cmd = mods.Platform
	}
	if cmd && !mods.Alt {
		e.requestDefinition(p, DefinitionPress)
	}
}

// dragTo extends the press's selection to pt, by its unit.
func (e *ed) dragTo(pt core.Point) {
	if e.block {
		e.st.setSels(e.blockSels(pt))
		e.selMoved()
		return
	}
	p := e.posAt(pt)
	a := e.pressAt
	head := p
	anchor := a.anchor
	switch e.unit {
	case 2:
		x, y := e.st.lang.wordAt(e.st.line(p.line), p.col)
		if p.less(a.start()) {
			head, anchor = pos{p.line, x}, a.end()
		} else {
			head, anchor = pos{p.line, y}, a.start()
		}
	case 3:
		if p.less(a.start()) {
			head, anchor = pos{p.line, 0}, a.end()
		} else {
			head = pos{p.line + 1, 0}
			if head.line >= e.st.r().lines() {
				head = e.st.r().end()
			}
			anchor = a.start()
		}
	}
	sels := slices.Clone(e.st.sels)
	sels[len(sels)-1] = selection{anchor: anchor, head: head, goal: -1}
	e.st.setSels(sels)
	e.selMoved()
}

// dragMove is a drag's move to pt in the rows' box: it extends the
// selection there and, while the pointer is near or past the viewport's
// edges, scrolls on and extends it again, faster the farther out.
func (e *ed) dragMove(pt core.Point) {
	e.dragging = true
	e.dragAt = core.Point{X: pt.X - e.scrollX.GetUntracked(), Y: pt.Y - e.scrollY.GetUntracked()}
	e.dragTo(pt)
	if e.dragStop == nil {
		e.edgeScroll()
	}
}

func (e *ed) dragEnd() {
	e.dragging = false
	e.recordSelections()
	if e.dragStop != nil {
		e.dragStop()
		e.dragStop = nil
	}
}

// edgeScroll scrolls a tick while the drag is near an edge.
func (e *ed) edgeScroll() {
	e.dragStop = nil
	if !e.dragging {
		return
	}
	vp := e.viewport.GetUntracked()
	dy := edgeSpeed(float32(e.dragAt.Y), float32(vp.Height))
	dx := float32(0)
	if !e.p.SoftWrap {
		dx = edgeSpeed(float32(e.dragAt.X), float32(vp.Width)-e.gutterWidth())
	}
	if dx == 0 && dy == 0 {
		return
	}
	y := float32(e.scrollY.GetUntracked())
	toY := max(min(y+dy, e.contentHeight()-float32(vp.Height)), 0)
	x := float32(e.scrollX.GetUntracked())
	toX := max(min(x+dx, core.Untracked(e.cx, e.boxWidth)-(float32(vp.Width)-e.gutterWidth())), 0)
	if toY != y {
		e.vs.ScrollTo(core.Point{Y: core.Points(toY)}, false)
		e.scrollY.Set(core.Points(toY))
	}
	if toX != x {
		e.hs.ScrollTo(core.Point{X: core.Points(toX)}, false)
		e.scrollX.Set(core.Points(toX))
	}
	e.dragTo(core.Point{X: e.dragAt.X + core.Points(toX), Y: e.dragAt.Y + core.Points(toY)})
	e.dragStop = e.cx.AfterFunc(edgeTick, e.edgeScroll)
}

// edgeSpeed is how far a tick scrolls with the pointer at at along a
// viewport length long: from edgeMin inside the edge's band to edgeMax
// far past it, negative toward the start.
func edgeSpeed(at, length float32) float32 {
	if length <= 0 {
		return 0
	}
	inner := min(float32(edgeInner), length/4)
	ramp := func(past float32) float32 {
		t := min(past/(inner+edgeRamp), 1)
		return edgeMin + t*(edgeMax-edgeMin)
	}
	switch {
	case at > length-inner:
		return ramp(at - (length - inner))
	case at < inner:
		return -ramp(inner - at)
	}
	return 0
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func isWordStart(r rune) bool { return unicode.IsLetter(r) || r == '_' }

// waitInline asks for an inline completion once typing pauses: one wait,
// whatever the number of keystrokes.
func (e *ed) waitInline() {
	if e.p.OnInlineCompletionRequest == nil || !e.p.Completion {
		return
	}
	if e.inlineStop != nil {
		e.inlineStop()
	}
	d := e.p.InlineCompletionDelay
	if d <= 0 {
		d = inlineDelay
	}
	e.inlineStop = e.cx.AfterFunc(d, func() {
		e.inlineStop = nil
		if e.comp.shown && e.comp.id != 0 {
			return
		}
		// Inline requests count apart from the list's, as NSH's.
		e.nextInline++
		e.inlineID = e.nextInline
		h := e.st.primary().head
		e.p.OnInlineCompletionRequest(InlineCompletionRequest{ID: e.inlineID, Offset: e.offset(h), Position: e.position(h)})
	})
}

// hideInline clears the inline completion and drops its request.
func (e *ed) hideInline() {
	e.inlineID = 0
	if e.inlineStop != nil {
		e.inlineStop()
		e.inlineStop = nil
	}
	if e.inline.GetUntracked() != "" {
		e.inline.Set("")
	}
}

// acceptInline inserts the inline completion at the caret as one undo
// step.
func (e *ed) acceptInline() {
	text := e.inline.GetUntracked()
	e.hideInline()
	if text == "" || e.p.ReadOnly {
		return
	}
	e.st.buf.open = false
	e.edit(func() []change { return e.st.insert(text, false) })
	e.st.buf.open = false
}

// offset is p in UTF-16 units of the text.
func (e *ed) offset(p pos) int {
	r := e.st.r()
	n := 0
	for i := range p.line {
		n += utf16Col(r.line(i), len(r.line(i))) + 1
	}
	return n + utf16Col(r.line(p.line), p.col)
}

// stylesMemo holds the parts' styles: styles, or what fn returns as it
// changes. Reading it is tracked, so a part's style follows.
func stylesMemo(cx *core.Scope, under, styles Styles, fn func() Styles) *core.Memo[*Styles] {
	return core.NewMemoFunc(cx, func() *Styles {
		s := styles
		if fn != nil {
			s = fn()
		}
		s = underStyles(under, s)
		return &s
	}, nil)
}

// underStyles is s over under, part by part.
func underStyles(under, s Styles) Styles {
	u, o := reflect.ValueOf(&under).Elem(), reflect.ValueOf(&s).Elem()
	for i := range o.NumField() {
		if st, ok := u.Field(i).Interface().(core.Style); ok {
			o.Field(i).Set(reflect.ValueOf(st.Merge(o.Field(i).Interface().(core.Style))))
		}
	}
	return s
}

// styles are the parts' styles, read where a part is styled.
func (e *ed) styles() *Styles { return e.looks.Get() }
