package base

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo/base/internal/editsink"
	"github.com/nsgo-dev/nsgo/core"
)

// tokenObjectRune is the single UTF-16 object replacement placeholder used by
// core.Text for each inline attachment span, so document positions and
// core.Text UTF-16 offsets align 1:1.
const tokenObjectRune = '\uFFFC'

const (
	tokenHistoryLimit  = 200
	tokenCoalesceDelay = time.Second
	tokenDefaultLine   = core.Points(20)
)

// InlineToken is an atomic inline chip inside a TokenInput's draft, such as a
// file, agent, mention or quoted selection. The editor renders it as a
// non-editable attachment that moves with surrounding text, steps over with
// arrow keys, deletes whole, copies as Label, and announces itself to
// assistive technology as Label with Kind.
type InlineToken struct {
	ID    string
	Label string
	Kind  string
}

// AccessibleLabel returns how assistive technology reads the token: Label with
// Kind when both are set.
func (t InlineToken) AccessibleLabel() string {
	switch {
	case t.Label != "" && t.Kind != "":
		return t.Label + ", " + t.Kind
	case t.Label != "":
		return t.Label
	default:
		return t.Kind
	}
}

// TokenRun is one segment of a TokenDraft: either plain Text or an atomic
// InlineToken. When Token is non-nil, Text is ignored.
type TokenRun struct {
	Text  string
	Token *InlineToken
}

// TokenDraft is an ordered sequence of plain-text runs and atomic inline
// tokens.
type TokenDraft struct {
	Runs []TokenRun
}

// Normalized returns an equivalent TokenDraft with empty text runs dropped,
// adjacent text runs merged and token pointers cloned.
func (d TokenDraft) Normalized() TokenDraft {
	var out []TokenRun
	for _, r := range d.Runs {
		if r.Token != nil {
			t := *r.Token
			out = append(out, TokenRun{Token: &t})
			continue
		}
		if r.Text == "" {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Token == nil {
			out[n-1].Text += r.Text
		} else {
			out = append(out, TokenRun{Text: r.Text})
		}
	}
	return TokenDraft{Runs: out}
}

// Text returns the draft as plain text with each inline token replaced by its
// Label.
func (d TokenDraft) Text() string {
	var b strings.Builder
	for _, r := range d.Runs {
		if r.Token != nil {
			b.WriteString(r.Token.Label)
		} else {
			b.WriteString(r.Text)
		}
	}
	return b.String()
}

// AccessibleText returns the draft text as assistive technology reads it, with
// each inline token replaced by its AccessibleLabel.
func (d TokenDraft) AccessibleText() string {
	var b strings.Builder
	for _, r := range d.Runs {
		if r.Token != nil {
			b.WriteString(r.Token.AccessibleLabel())
		} else {
			b.WriteString(r.Text)
		}
	}
	return b.String()
}

// Tokens returns the draft's inline tokens in order.
func (d TokenDraft) Tokens() []InlineToken {
	var out []InlineToken
	for _, r := range d.Runs {
		if r.Token != nil {
			out = append(out, *r.Token)
		}
	}
	return out
}

// Empty reports whether the draft holds no tokens and no text.
func (d TokenDraft) Empty() bool {
	for _, r := range d.Runs {
		if r.Token != nil || r.Text != "" {
			return false
		}
	}
	return true
}

// Blank reports whether the draft holds no tokens and only whitespace text.
func (d TokenDraft) Blank() bool {
	for _, r := range d.Runs {
		if r.Token != nil || strings.TrimSpace(r.Text) != "" {
			return false
		}
	}
	return true
}

// Equal reports whether d and other normalize to the same sequence of runs.
func (d TokenDraft) Equal(other TokenDraft) bool {
	a, b := d.Normalized().Runs, other.Normalized().Runs
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if (a[i].Token == nil) != (b[i].Token == nil) {
			return false
		}
		if a[i].Token != nil {
			if *a[i].Token != *b[i].Token {
				return false
			}
		} else if a[i].Text != b[i].Text {
			return false
		}
	}
	return true
}

// TokenInputState exposes reactive draft access and imperative suggestion
// acceptance for a mounted TokenInput. Create it with NewTokenInputState.
type TokenInputState struct {
	draft  *core.Signal[TokenDraft]
	accept func(from, to int, run TokenRun)
}

// NewTokenInputState creates state that can be shared between a TokenInput and
// surrounding controls (such as a send button or a suggestion list).
func NewTokenInputState(cx *core.Scope) *TokenInputState {
	return &TokenInputState{
		draft: core.NewSignalFunc(cx, TokenDraft{}, TokenDraft.Equal),
	}
}

// Draft returns the editor's current draft reactively.
func (s *TokenInputState) Draft() TokenDraft {
	if s == nil || s.draft == nil {
		return TokenDraft{}
	}
	return s.draft.Get()
}

// DraftUntracked returns the editor's current draft without tracking.
func (s *TokenInputState) DraftUntracked() TokenDraft {
	if s == nil || s.draft == nil {
		return TokenDraft{}
	}
	return s.draft.GetUntracked()
}

// Accept replaces UTF-16 range [from, to) with run as a distinct undo step,
// placing the caret immediately after the inserted content.
func (s *TokenInputState) Accept(from, to int, run TokenRun) {
	if s != nil && s.accept != nil {
		s.accept(from, to, run)
	}
}

// TokenInput is an unstyled multiline editor supporting inline atomic tokens,
// IME composition, dictation, undo/redo, clipboard operations, platform text
// commands, drag selection and accessibility. Styled components such as
// ui/chat.Composer build their look on top of it.
type TokenInput struct {
	// State optionally binds reactive draft reads and imperative suggestion
	// acceptance to this editor.
	State *TokenInputState
	// Value supplies the controlled draft when non-nil.
	Value func() TokenDraft
	// OnChange reports every user edit with the normalized draft.
	OnChange func(TokenDraft)
	// OnSubmit runs when Return submits according to SubmitBehavior.
	OnSubmit func(TokenDraft)
	// SubmitBehavior decides what Return does: SubmitBehaviorSubmit calls
	// OnSubmit; any other value inserts a newline.
	SubmitBehavior core.SubmitBehavior
	// RenderToken draws an inline token chip; selected is true while the
	// editor's selection covers it. When nil, a plain unstyled text span of
	// token.Label is drawn.
	RenderToken func(cx *core.Scope, token InlineToken, selected bool) core.Node
	// Label and LabelFunc name the input for assistive technology.
	Label     string
	LabelFunc func() string
	// Placeholder and PlaceholderFunc show when the draft and composition are
	// empty.
	Placeholder     string
	PlaceholderFunc func() string
	// Role overrides the input's accessibility role; when zero and Suggest is
	// non-nil, RoleCombobox is used.
	Role core.Role
	// Expanded reports whether an associated popup (such as a SuggestList) is
	// currently open.
	Expanded func() bool
	// Suggest tracks trigger queries around the caret.
	Suggest *core.Suggest
	// AutoFocus focuses the input as it mounts.
	AutoFocus bool
	// Ref binds the underlying focusable input element.
	Ref *core.Ref
	// OnFocus, OnBlur, OnSelectionChange, OnCaretMove, OnPaste and
	// PasteBehavior mirror core.Input's callbacks and paste handling.
	OnFocus, OnBlur   func()
	OnSelectionChange func(core.TextRange)
	OnCaretMove       func(core.CaretEvent)
	OnPaste           func(core.PasteEvent)
	PasteBehavior     core.PasteBehavior
	// OnContentSizeChange receives the laid-out size of the text content,
	// mirroring core.Input.OnContentSizeChange.
	OnContentSizeChange func(core.Size)
	// Style and StyleFunc style the editor: Padding, MinHeight, Height, FontSize, LineHeight, FontFamily, FontWeight, Color, PlaceholderColor, SelectionColor and CaretColor follow core.Input's conventions, except that the editor reads no theme: without a SelectionColor the selection is the text color at 30%, and without a CaretColor the caret is the text color.
	Style     core.Style
	StyleFunc func() core.Style
	// Class styles the editor's box under Style, as a core.View's does; the text inherits its text classes.
	Class  string
	TestID string
}

// Render implements core.Node.
func (p TokenInput) Render(cx *core.Scope) core.Node {
	e := newTokenInput(cx, p)
	return e.view()
}

type tokenEditKind uint8

const (
	tokenEditDistinct tokenEditKind = iota
	tokenEditInsert
	tokenEditDelete
)

type tokenUndoEntry struct {
	draft     TokenDraft
	anchor    int
	head      int
	kind      tokenEditKind
	timestamp time.Time
}

// tokenDocRun is an internal run of tokenDoc; each token occurrence gets a
// monotonic seq so core.Text keeps its mounted chip view across edits.
type tokenDocRun struct {
	text  string
	token *InlineToken
	seq   int
}

type tokenDoc struct {
	runs    []tokenDocRun
	nextSeq int
}

func (d *tokenDoc) allocSeq() int {
	d.nextSeq++
	return d.nextSeq
}

func (d *tokenDoc) draft() TokenDraft {
	if len(d.runs) == 0 {
		return TokenDraft{}
	}
	runs := make([]TokenRun, len(d.runs))
	for i, r := range d.runs {
		if r.token != nil {
			t := *r.token
			runs[i] = TokenRun{Token: &t}
		} else {
			runs[i] = TokenRun{Text: r.text}
		}
	}
	return TokenDraft{Runs: runs}
}

// setDraft replaces the document with next while reusing existing token seqs
// greedily in order so unchanged chips keep their mounted scopes.
func (d *tokenDoc) setDraft(next TokenDraft) {
	norm := next.Normalized()
	reused := make([]bool, len(d.runs))
	out := make([]tokenDocRun, 0, len(norm.Runs))
	for _, r := range norm.Runs {
		if r.Token == nil {
			out = append(out, tokenDocRun{text: r.Text})
			continue
		}
		tok := *r.Token
		seq := 0
		for i, old := range d.runs {
			if !reused[i] && old.token != nil && *old.token == tok {
				reused[i] = true
				seq = old.seq
				break
			}
		}
		if seq == 0 {
			seq = d.allocSeq()
		}
		out = append(out, tokenDocRun{token: &tok, seq: seq})
	}
	d.runs = out
}

// len returns the document's length in UTF-16 units (1 per token).
func (d *tokenDoc) len() int {
	n := 0
	for _, r := range d.runs {
		if r.token != nil {
			n++
		} else {
			n += core.UTF16Len(r.text)
		}
	}
	return n
}

// suggestString projects the document to a string with tokenObjectRune in each
// token's place, matching UTF-16 offsets 1:1.
func (d *tokenDoc) suggestString() string {
	var b strings.Builder
	for _, r := range d.runs {
		if r.token != nil {
			b.WriteRune(tokenObjectRune)
		} else {
			b.WriteString(r.text)
		}
	}
	return b.String()
}

// accessibleText returns the document text as assistive technology reads it,
// substituting each token with its AccessibleLabel.
func (d *tokenDoc) accessibleText() string {
	var b strings.Builder
	for _, r := range d.runs {
		if r.token != nil {
			b.WriteString(r.token.AccessibleLabel())
		} else {
			b.WriteString(r.text)
		}
	}
	return b.String()
}

// sliceText returns the plain text for UTF-16 range [from, to), replacing each
// token inside the range with its Label.
func (d *tokenDoc) sliceText(from, to int) string {
	if from >= to {
		return ""
	}
	var b strings.Builder
	at := 0
	for _, r := range d.runs {
		if r.token != nil {
			if at >= from && at+1 <= to {
				b.WriteString(r.token.Label)
			}
			at++
			continue
		}
		n := core.UTF16Len(r.text)
		lo := max(from, at) - at
		hi := min(to, at+n) - at
		if lo < hi {
			b.WriteString(r.text[core.UTF16Offset(r.text, lo):core.UTF16Offset(r.text, hi)])
		}
		at += n
	}
	return b.String()
}

// posOfSeq returns the UTF-16 start offset of the token with seq, or -1.
func (d *tokenDoc) posOfSeq(seq int) int {
	at := 0
	for _, r := range d.runs {
		if r.token != nil {
			if r.seq == seq {
				return at
			}
			at++
		} else {
			at += core.UTF16Len(r.text)
		}
	}
	return -1
}

// tokenAt returns the token covering [pos, pos+1), if any.
func (d *tokenDoc) tokenAt(pos int) (InlineToken, bool) {
	at := 0
	for _, r := range d.runs {
		if r.token != nil {
			if at == pos {
				return *r.token, true
			}
			at++
		} else {
			at += core.UTF16Len(r.text)
		}
	}
	return InlineToken{}, false
}

// prevPos returns the previous caret boundary before pos (stepping whole over
// a token or surrogate-pair rune).
func (d *tokenDoc) prevPos(pos int) int {
	if pos <= 0 {
		return 0
	}
	at := 0
	for _, r := range d.runs {
		if r.token != nil {
			if pos == at+1 {
				return at
			}
			at++
			continue
		}
		n := core.UTF16Len(r.text)
		if pos <= at+n {
			b := core.UTF16Offset(r.text, pos-at)
			_, size := utf8.DecodeLastRuneInString(r.text[:b])
			return at + core.UTF16Len(r.text[:b-size])
		}
		at += n
	}
	return d.len()
}

// nextPos returns the next caret boundary after pos (stepping whole over a
// token or surrogate-pair rune).
func (d *tokenDoc) nextPos(pos int) int {
	total := d.len()
	if pos >= total {
		return total
	}
	at := 0
	for _, r := range d.runs {
		if r.token != nil {
			if pos == at {
				return at + 1
			}
			at++
			continue
		}
		n := core.UTF16Len(r.text)
		if pos < at+n {
			b := core.UTF16Offset(r.text, pos-at)
			_, size := utf8.DecodeRuneInString(r.text[b:])
			return at + core.UTF16Len(r.text[:b+size])
		}
		at += n
	}
	return total
}

// prevWord returns the previous word boundary before pos, treating each inline
// token as an atomic word.
func (d *tokenDoc) prevWord(cx *core.Scope, pos int) int {
	if pos <= 0 {
		return 0
	}
	if _, ok := d.tokenAt(pos - 1); ok {
		return pos - 1
	}
	s := d.suggestString()
	next := cx.NextWord(s, pos, -1)
	if next >= pos {
		return d.prevPos(pos)
	}
	return next
}

// nextWord returns the next word boundary after pos, treating each inline token
// as an atomic word.
func (d *tokenDoc) nextWord(cx *core.Scope, pos int) int {
	total := d.len()
	if pos >= total {
		return total
	}
	if _, ok := d.tokenAt(pos); ok {
		return pos + 1
	}
	s := d.suggestString()
	next := cx.NextWord(s, pos, 1)
	if next <= pos {
		return d.nextPos(pos)
	}
	return next
}

// wordRange returns the [start, end) range of the word or token at pos.
func (d *tokenDoc) wordRange(cx *core.Scope, pos int) (int, int) {
	total := d.len()
	if total == 0 {
		return 0, 0
	}
	if pos < total {
		if _, ok := d.tokenAt(pos); ok {
			return pos, pos + 1
		}
	}
	if pos > 0 && pos == total {
		if _, ok := d.tokenAt(pos - 1); ok {
			return pos - 1, pos
		}
	}
	return cx.WordRange(d.suggestString(), min(pos, total))
}

// replace replaces UTF-16 range [from, to) with insert, normalizes adjacent
// text runs, preserves seqs on untouched tokens, and returns the UTF-16 offset
// immediately after the inserted runs.
func (d *tokenDoc) replace(from, to int, insert ...TokenRun) int {
	total := d.len()
	from = max(0, min(from, total))
	to = max(from, min(to, total))

	var out []tokenDocRun
	appendRun := func(r tokenDocRun) {
		if r.token == nil {
			if r.text == "" {
				return
			}
			if n := len(out); n > 0 && out[n-1].token == nil {
				out[n-1].text += r.text
				return
			}
		}
		out = append(out, r)
	}

	at := 0
	inserted := false
	emitInsert := func() int {
		added := 0
		for _, r := range insert {
			if r.Token != nil {
				t := *r.Token
				appendRun(tokenDocRun{token: &t, seq: d.allocSeq()})
				added++
			} else if r.Text != "" {
				appendRun(tokenDocRun{text: r.Text})
				added += core.UTF16Len(r.Text)
			}
		}
		return added
	}

	added := 0
	for _, r := range d.runs {
		if r.token != nil {
			if !inserted && from == at {
				added = emitInsert()
				inserted = true
			}
			if at+1 <= from || at >= to {
				appendRun(r)
			}
			at++
			continue
		}
		n := core.UTF16Len(r.text)
		end := at + n
		if end <= from {
			appendRun(r)
		} else if at >= to {
			if !inserted {
				added = emitInsert()
				inserted = true
			}
			appendRun(r)
		} else {
			if from > at {
				b := core.UTF16Offset(r.text, from-at)
				appendRun(tokenDocRun{text: r.text[:b]})
			}
			if !inserted {
				added = emitInsert()
				inserted = true
			}
			if to < end {
				b := core.UTF16Offset(r.text, to-at)
				appendRun(tokenDocRun{text: r.text[b:]})
			}
		}
		at = end
	}
	if !inserted {
		added = emitInsert()
	}
	d.runs = slices.Clip(out)
	return from + added
}

type tokenInput struct {
	cx *core.Scope
	p  TokenInput

	doc          tokenDoc
	docRev       int
	anchor, head int
	undo, redo   []tokenUndoEntry

	lastEmitted TokenDraft
	hasEmitted  bool

	rev       *core.Signal[int]
	selRev    *core.Signal[int]
	geo       *core.Signal[int]
	focused   *core.Signal[bool]
	composing *core.Signal[string]
	sink      *core.Signal[string]

	// Hidden sink mirror state (matching base/richeditor's contract).
	typed        string
	sinkSel      core.TextRange
	held         bool
	sinkDocRev   int
	sinkRunStart int
	sinkText     string
	edits        int
	flushing     bool
	dirty        bool

	sinkRef    *core.Ref
	textRef    *core.Ref
	contentRef *core.Ref
	scrollRef  *core.Ref

	scrollY  *core.Signal[core.Points]
	viewport *core.Signal[core.Size]

	goalX   core.Points
	hasGoal bool

	dragging   bool
	dragUnit   int
	dragAnchor int
	dragFrom   int
	dragTo     int

	caretDragging bool
	caretDragX    core.Points
	caretDragY    core.Points

	lastSel       core.TextRange
	hasLastSel    bool
	lastCaret     core.Bounds
	lastPageCaret core.Bounds
	hasLastCaret  bool
}

func newTokenInput(cx *core.Scope, p TokenInput) *tokenInput {
	sinkRef := p.Ref
	if sinkRef == nil {
		sinkRef = new(core.Ref)
	}
	e := &tokenInput{
		cx:           cx,
		p:            p,
		rev:          core.NewSignal(cx, 0),
		selRev:       core.NewSignal(cx, 0),
		geo:          core.NewSignal(cx, 0),
		focused:      core.NewSignal(cx, false),
		composing:    core.NewSignal(cx, ""),
		sink:         core.NewSignal(cx, ""),
		sinkDocRev:   -1,
		sinkRunStart: -1,
		sinkRef:      sinkRef,
		textRef:      new(core.Ref),
		contentRef:   new(core.Ref),
		scrollRef:    new(core.Ref),
		scrollY:      core.NewSignal(cx, core.Points(0)),
		viewport:     core.NewSignal(cx, core.Size{}),
	}
	if p.State != nil {
		if p.State.draft == nil {
			p.State.draft = core.NewSignalFunc(cx, TokenDraft{}, TokenDraft.Equal)
		}
		p.State.accept = e.acceptRun
	}
	if p.Value != nil {
		initial := core.Untracked(cx, p.Value).Normalized()
		e.doc.setDraft(initial)
		e.docRev++
		end := e.doc.len()
		e.anchor, e.head = end, end
		e.lastEmitted, e.hasEmitted = initial, true
		if p.State != nil {
			p.State.draft.Set(initial)
		}
		if p.Suggest != nil {
			p.Suggest.Sync(e.doc.suggestString())
		}
		cx.Effect(func() {
			ext := p.Value().Normalized()
			cx.Untrack(func() {
				if e.hasEmitted && ext.Equal(e.lastEmitted) {
					return
				}
				e.syncExternal(ext)
			})
		})
	} else if p.State != nil {
		p.State.draft.Set(TokenDraft{})
	}
	cx.Effect(func() {
		e.rev.Get()
		e.selRev.Get()
		e.geo.Get()
		focused := e.focused.Get()
		cx.Untrack(func() {
			e.updateCaretAndReveal(focused)
		})
	})
	return e
}

func (e *tokenInput) from() int { return min(e.anchor, e.head) }
func (e *tokenInput) to() int   { return max(e.anchor, e.head) }

func (e *tokenInput) resolvedStyle() core.Style {
	s := e.p.Style
	if e.p.StyleFunc != nil {
		s = s.Merge(e.p.StyleFunc())
	}
	return s
}

func (e *tokenInput) lineHeight() core.Points {
	s := e.resolvedStyle()
	if s.LineHeight > 0 {
		return s.LineHeight
	}
	if s.FontSize > 0 {
		return s.FontSize * 1.4
	}
	return tokenDefaultLine
}

// activeTextRun reports the contiguous plain-text run covering the current
// selection, if the selection does not cross or cover any inline token.
func (e *tokenInput) activeTextRun() (held bool, runStart int, rawText string, sel core.TextRange) {
	from, to := e.from(), e.to()
	at := 0
	for _, r := range e.doc.runs {
		if r.token != nil {
			at++
			continue
		}
		n := core.UTF16Len(r.text)
		end := at + n
		if from >= at && to <= end {
			return true, at, r.text, core.TextRange{Start: from - at, End: to - at}
		}
		at = end
	}
	if from == to {
		// Collapsed caret between tokens, at document start/end next to a
		// token, or in an empty document: mirror an empty run at from so
		// typing or dictation grows in place without resetting the sink.
		return true, from, "", core.TextRange{}
	}
	return false, -1, "", core.TextRange{}
}

// syncSink mirrors the active text run around the caret into the hidden sink
// while focused and not composing, avoiding programmatic replacement when the
// native input already holds the same text and selection.
func (e *tokenInput) syncSink() {
	if !e.focused.GetUntracked() || e.composing.GetUntracked() != "" {
		return
	}
	held, runStart, rawText, sel := e.activeTextRun()
	text := ""
	e.held = held
	if held {
		if e.docRev != e.sinkDocRev || runStart != e.sinkRunStart {
			e.sinkDocRev = e.docRev
			e.sinkRunStart = runStart
			e.sinkText = editsink.Sanitize(rawText, e.cx.Env().OS())
		}
		text = e.sinkText
	} else {
		e.sinkDocRev = -1
		e.sinkRunStart = -1
		e.sinkText = ""
		sel = core.TextRange{}
	}
	if text != e.typed {
		e.typed = text
		e.sink.Set(text)
	} else if sel == e.sinkSel {
		return
	}
	e.sinkSel = sel
	e.sinkRef.SetSelection(sel.Start, sel.End)
}

func (e *tokenInput) syncOrDeferSink() {
	if e.flushing {
		e.dirty = true
		return
	}
	e.syncSink()
}

func (e *tokenInput) clearSink() {
	if e.composing.GetUntracked() == "" {
		e.typed, e.held, e.sinkSel = "", false, core.TextRange{}
		e.sinkDocRev, e.sinkRunStart, e.sinkText = -1, -1, ""
		if e.sink.GetUntracked() != "" {
			e.sink.Set("")
		}
	}
}

func (e *tokenInput) syncExternal(next TokenDraft) {
	wasEmpty := e.doc.len() == 0
	e.doc.setDraft(next)
	e.docRev++
	e.lastEmitted, e.hasEmitted = next, true
	total := e.doc.len()
	if wasEmpty && total > 0 {
		e.anchor, e.head = total, total
	} else {
		e.anchor = min(e.anchor, total)
		e.head = min(e.head, total)
	}
	e.hasGoal = false
	if e.p.State != nil {
		e.p.State.draft.Set(next)
	}
	if e.p.Suggest != nil {
		e.p.Suggest.Sync(e.doc.suggestString())
	}
	e.bumpDoc()
	e.reportSelection()
	e.syncOrDeferSink()
}

func (e *tokenInput) bumpDoc() {
	e.rev.Update(func(n int) int { return n + 1 })
	e.selRev.Update(func(n int) int { return n + 1 })
}

func (e *tokenInput) bumpSel() {
	e.selRev.Update(func(n int) int { return n + 1 })
}

func (e *tokenInput) setSelection(anchor, head int, clearGoal bool) {
	total := e.doc.len()
	anchor = max(0, min(anchor, total))
	head = max(0, min(head, total))
	if anchor == e.anchor && head == e.head {
		return
	}
	e.anchor, e.head = anchor, head
	if clearGoal {
		e.hasGoal = false
	}
	e.bumpSel()
	e.reportSelection()
	e.syncOrDeferSink()
	if e.p.Suggest != nil {
		e.p.Suggest.Feed(e.doc.suggestString(), core.TextRange{Start: e.from(), End: e.to()})
	}
}

func (e *tokenInput) reportSelection() {
	r := core.TextRange{Start: e.from(), End: e.to()}
	if e.hasLastSel && r == e.lastSel {
		return
	}
	e.lastSel, e.hasLastSel = r, true
	if e.p.OnSelectionChange != nil {
		e.p.OnSelectionChange(r)
	}
}

func (e *tokenInput) pushUndo(kind tokenEditKind) {
	now := e.cx.Now()
	if kind != tokenEditDistinct && len(e.undo) > 0 {
		last := &e.undo[len(e.undo)-1]
		if last.kind == kind && now.Sub(last.timestamp) <= tokenCoalesceDelay {
			last.timestamp = now
			e.redo = nil
			return
		}
	}
	e.undo = append(e.undo, tokenUndoEntry{
		draft:     e.doc.draft(),
		anchor:    e.anchor,
		head:      e.head,
		kind:      kind,
		timestamp: now,
	})
	if len(e.undo) > tokenHistoryLimit {
		e.undo = slices.Clone(e.undo[len(e.undo)-tokenHistoryLimit:])
	}
	e.redo = nil
}

func (e *tokenInput) applyEdit(from, to int, kind tokenEditKind, insert ...TokenRun) {
	e.pushUndo(kind)
	caret := e.doc.replace(from, to, insert...)
	e.docRev++
	e.anchor, e.head = caret, caret
	e.hasGoal = false
	e.emitChange()
}

func (e *tokenInput) emitChange() {
	next := e.doc.draft()
	e.lastEmitted, e.hasEmitted = next, true
	if e.p.State != nil {
		e.p.State.draft.Set(next)
	}
	e.bumpDoc()
	e.reportSelection()
	if e.p.OnChange != nil {
		e.p.OnChange(next)
	}
	if e.p.Value != nil {
		actual := core.Untracked(e.cx, e.p.Value).Normalized()
		if !actual.Equal(next) {
			e.syncExternal(actual)
			return
		}
	}
	e.syncOrDeferSink()
	if e.p.Suggest != nil {
		e.p.Suggest.Feed(e.doc.suggestString(), core.TextRange{Start: e.from(), End: e.to()})
	}
}

func (e *tokenInput) acceptRun(from, to int, run TokenRun) {
	if run.Token != nil {
		e.applyEdit(from, to, tokenEditDistinct, run)
		return
	}
	if run.Text == "" {
		e.applyEdit(from, to, tokenEditDistinct)
		return
	}
	e.applyEdit(from, to, tokenEditDistinct, run)
}

func (e *tokenInput) insertText(text string, kind tokenEditKind) {
	if text == "" {
		return
	}
	from, to := e.from(), e.to()
	if from < to && e.rangeHasToken(from, to) {
		kind = tokenEditDistinct
	}
	e.applyEdit(from, to, kind, TokenRun{Text: text})
}

func (e *tokenInput) rangeHasToken(from, to int) bool {
	at := 0
	for _, r := range e.doc.runs {
		if r.token != nil {
			if at >= from && at < to {
				return true
			}
			at++
		} else {
			at += core.UTF16Len(r.text)
		}
	}
	return false
}

func (e *tokenInput) deleteBackward() {
	from, to := e.from(), e.to()
	if from < to {
		kind := tokenEditDelete
		if e.rangeHasToken(from, to) || to-from > 2 {
			kind = tokenEditDistinct
		}
		e.applyEdit(from, to, kind)
		return
	}
	if from == 0 {
		return
	}
	prev := e.doc.prevPos(from)
	kind := tokenEditDelete
	if _, isTok := e.doc.tokenAt(prev); isTok {
		kind = tokenEditDistinct
	}
	e.applyEdit(prev, from, kind)
}

func (e *tokenInput) deleteForward() {
	from, to := e.from(), e.to()
	if from < to {
		kind := tokenEditDelete
		if e.rangeHasToken(from, to) || to-from > 2 {
			kind = tokenEditDistinct
		}
		e.applyEdit(from, to, kind)
		return
	}
	if from >= e.doc.len() {
		return
	}
	next := e.doc.nextPos(from)
	kind := tokenEditDelete
	if _, isTok := e.doc.tokenAt(from); isTok {
		kind = tokenEditDistinct
	}
	e.applyEdit(from, next, kind)
}

func (e *tokenInput) deleteWord(dir int) {
	from, to := e.from(), e.to()
	if from < to {
		e.applyEdit(from, to, tokenEditDistinct)
		return
	}
	if dir < 0 {
		if target := e.doc.prevWord(e.cx, from); target < from {
			e.applyEdit(target, from, tokenEditDistinct)
		}
	} else {
		if target := e.doc.nextWord(e.cx, from); target > from {
			e.applyEdit(from, target, tokenEditDistinct)
		}
	}
}

func (e *tokenInput) deleteToLineEnd(dir int) {
	from, to := e.from(), e.to()
	if from < to {
		e.applyEdit(from, to, tokenEditDistinct)
		return
	}
	target := e.lineEndPos(dir)
	if dir < 0 && target < from {
		e.applyEdit(target, from, tokenEditDistinct)
	} else if dir > 0 && target > from {
		e.applyEdit(from, target, tokenEditDistinct)
	}
}

func (e *tokenInput) deleteToParagraphEnd(dir int) {
	from, to := e.from(), e.to()
	if from < to {
		e.applyEdit(from, to, tokenEditDistinct)
		return
	}
	target := e.paragraphEndPos(dir)
	if dir < 0 && target < from {
		e.applyEdit(target, from, tokenEditDistinct)
	} else if dir > 0 && target > from {
		e.applyEdit(from, target, tokenEditDistinct)
	}
}

func (e *tokenInput) doUndo() {
	if len(e.undo) == 0 {
		return
	}
	entry := e.undo[len(e.undo)-1]
	e.undo = e.undo[:len(e.undo)-1]
	e.redo = append(e.redo, tokenUndoEntry{
		draft:  e.doc.draft(),
		anchor: e.anchor,
		head:   e.head,
		kind:   tokenEditDistinct,
	})
	e.doc.setDraft(entry.draft)
	e.docRev++
	total := e.doc.len()
	e.anchor = max(0, min(entry.anchor, total))
	e.head = max(0, min(entry.head, total))
	e.hasGoal = false
	e.emitChange()
}

func (e *tokenInput) doRedo() {
	if len(e.redo) == 0 {
		return
	}
	entry := e.redo[len(e.redo)-1]
	e.redo = e.redo[:len(e.redo)-1]
	e.undo = append(e.undo, tokenUndoEntry{
		draft:  e.doc.draft(),
		anchor: e.anchor,
		head:   e.head,
		kind:   tokenEditDistinct,
	})
	e.doc.setDraft(entry.draft)
	e.docRev++
	total := e.doc.len()
	e.anchor = max(0, min(entry.anchor, total))
	e.head = max(0, min(entry.head, total))
	e.hasGoal = false
	e.emitChange()
}

func (e *tokenInput) copySelection() string {
	from, to := e.from(), e.to()
	if from >= to {
		return ""
	}
	text := e.doc.sliceText(from, to)
	e.cx.SetClipboard(text)
	return text
}

func (e *tokenInput) cutSelection() {
	from, to := e.from(), e.to()
	if from >= to {
		return
	}
	e.copySelection()
	e.applyEdit(from, to, tokenEditDistinct)
}

func (e *tokenInput) selectAll() {
	e.setSelection(0, e.doc.len(), true)
}

func (e *tokenInput) moveChar(dir int, extend bool) {
	if !extend && e.anchor != e.head {
		if dir < 0 {
			e.setSelection(e.from(), e.from(), true)
		} else {
			e.setSelection(e.to(), e.to(), true)
		}
		return
	}
	next := e.doc.nextPos(e.head)
	if dir < 0 {
		next = e.doc.prevPos(e.head)
	}
	if extend {
		e.setSelection(e.anchor, next, true)
	} else {
		e.setSelection(next, next, true)
	}
}

func (e *tokenInput) moveWord(dir int, extend bool) {
	if !extend && e.anchor != e.head {
		at := e.to()
		if dir < 0 {
			at = e.from()
		}
		e.setSelection(at, at, true)
		return
	}
	next := e.doc.nextWord(e.cx, e.head)
	if dir < 0 {
		next = e.doc.prevWord(e.cx, e.head)
	}
	if extend {
		e.setSelection(e.anchor, next, true)
	} else {
		e.setSelection(next, next, true)
	}
}

func (e *tokenInput) docEnd(dir int, extend bool) {
	target := 0
	if dir > 0 {
		target = e.doc.len()
	}
	if extend {
		e.setSelection(e.anchor, target, true)
	} else {
		e.setSelection(target, target, true)
	}
}

func (e *tokenInput) lineEndPos(dir int) int {
	box, ok := e.textRef.TextCaretBox(e.caretTextOffset(), false)
	if !ok {
		if dir < 0 {
			return 0
		}
		return e.doc.len()
	}
	bounds, hasBounds := e.textRef.Bounds()
	x := core.Points(-1)
	if dir > 0 {
		if hasBounds {
			x = bounds.Size.Width + 1
		} else {
			x = 1e6
		}
	}
	off, _, ok := e.textRef.TextCaretAt(core.Point{X: x, Y: box.Origin.Y + box.Size.Height/2})
	if !ok {
		if dir < 0 {
			return 0
		}
		return e.doc.len()
	}
	return min(off, e.doc.len())
}

func (e *tokenInput) paragraphEndPos(dir int) int {
	s := e.doc.suggestString()
	total := e.doc.len()
	pos := e.head
	if dir < 0 {
		b := core.UTF16Offset(s, pos)
		if i := strings.LastIndexByte(s[:b], '\n'); i >= 0 {
			return core.UTF16Len(s[:i+1])
		}
		return 0
	}
	b := core.UTF16Offset(s, pos)
	if i := strings.IndexByte(s[b:], '\n'); i >= 0 {
		return pos + core.UTF16Len(s[b:b+i])
	}
	return total
}

func (e *tokenInput) moveLineEnd(dir int, extend bool) {
	target := e.lineEndPos(dir)
	if extend {
		e.setSelection(e.anchor, target, true)
	} else {
		e.setSelection(target, target, true)
	}
}

func (e *tokenInput) moveParagraphEnd(dir int, extend bool) {
	target := e.paragraphEndPos(dir)
	if extend {
		e.setSelection(e.anchor, target, true)
	} else {
		e.setSelection(target, target, true)
	}
}

func (e *tokenInput) moveLine(dir int, extend bool) {
	if !extend && e.anchor != e.head {
		at := e.to()
		if dir < 0 {
			at = e.from()
		}
		e.setSelection(at, at, true)
		return
	}
	box, ok := e.textRef.TextCaretBox(e.caretTextOffset(), false)
	if !ok {
		e.docEnd(dir, extend)
		return
	}
	if !e.hasGoal {
		e.goalX, e.hasGoal = box.Origin.X, true
	}
	y := box.Origin.Y - 1
	if dir > 0 {
		y = box.Origin.Y + box.Size.Height + 1
	}
	off, _, ok := e.textRef.TextCaretAt(core.Point{X: e.goalX, Y: y})
	if !ok {
		e.docEnd(dir, extend)
		return
	}
	pos := min(off, e.doc.len())
	if pos == e.head {
		e.docEnd(dir, extend)
		return
	}
	goal := e.goalX
	if extend {
		e.setSelection(e.anchor, pos, false)
	} else {
		e.setSelection(pos, pos, false)
	}
	e.goalX, e.hasGoal = goal, true
}

func (e *tokenInput) movePage(dir int, extend bool) {
	box, ok := e.textRef.TextCaretBox(e.caretTextOffset(), false)
	if !ok {
		e.docEnd(dir, extend)
		return
	}
	vh := e.viewport.GetUntracked().Height
	if vh <= 0 {
		vh = e.lineHeight() * 4
	}
	y := box.Origin.Y + core.Points(dir)*vh
	off, _, ok := e.textRef.TextCaretAt(core.Point{X: box.Origin.X, Y: y})
	if !ok {
		e.docEnd(dir, extend)
		return
	}
	pos := min(off, e.doc.len())
	if extend {
		e.setSelection(e.anchor, pos, true)
	} else {
		e.setSelection(pos, pos, true)
	}
}

// caretTextOffset returns the UTF-16 offset of the caret in the rendered
// core.Text (after any active IME composition text).
func (e *tokenInput) caretTextOffset() int {
	if comp := e.composing.GetUntracked(); comp != "" {
		return e.from() + core.UTF16Len(comp)
	}
	return e.head
}

// caretGeometry returns the caret's box relative to the content container and
// in surface coordinates.
func (e *tokenInput) caretGeometry() (local, page core.Bounds, ok bool) {
	textBounds, haveText := e.textRef.Bounds()
	contentBounds, haveContent := e.contentRef.Bounds()
	if !haveText || !haveContent {
		return core.Bounds{}, core.Bounds{}, false
	}
	off := e.caretTextOffset()
	box, haveBox := e.textRef.TextCaretBox(off, false)
	lh := e.lineHeight()
	if !haveBox {
		box = core.Bounds{Size: core.Size{Width: 1.5, Height: lh}}
	}
	if box.Size.Height <= 0 {
		box.Size.Height = lh
	}
	dx := textBounds.Origin.X - contentBounds.Origin.X
	dy := textBounds.Origin.Y - contentBounds.Origin.Y
	local = core.Bounds{
		Origin: core.Point{X: dx + box.Origin.X, Y: dy + box.Origin.Y},
		Size:   core.Size{Width: 1.5, Height: box.Size.Height},
	}
	page = core.Bounds{
		Origin: core.Point{X: textBounds.Origin.X + box.Origin.X, Y: textBounds.Origin.Y + box.Origin.Y},
		Size:   core.Size{Width: 1.5, Height: box.Size.Height},
	}
	return local, page, true
}

func (e *tokenInput) updateCaretAndReveal(focused bool) {
	local, page, ok := e.caretGeometry()
	if !ok {
		return
	}
	if e.p.Suggest != nil {
		e.p.Suggest.SetAnchor(page)
	}
	if focused {
		if !e.hasLastCaret || local != e.lastCaret || page != e.lastPageCaret {
			e.lastCaret, e.lastPageCaret, e.hasLastCaret = local, page, true
			if e.p.OnCaretMove != nil {
				e.p.OnCaretMove(core.CaretEvent{Frame: local, Page: page})
			}
		}
		vh := e.viewport.GetUntracked().Height
		if vh > 0 {
			sy := e.scrollY.GetUntracked()
			top := local.Origin.Y
			bottom := local.Origin.Y + local.Size.Height
			switch {
			case top < sy:
				e.scrollRef.ScrollTo(core.Point{Y: max(0, top)}, false)
			case bottom > sy+vh:
				e.scrollRef.ScrollTo(core.Point{Y: max(0, bottom-vh)}, false)
			}
		}
	}
}

func (e *tokenInput) sinkChanged(text string) {
	e.sink.Set(text)
	if e.composing.GetUntracked() == "" {
		e.flushSink(false)
	}
}

// flushSink applies how the hidden sink differs from e.typed to the document.
// Matching base/richeditor's contract, it never resets the focused sink
// mid-stream (avoiding aborting iOS/iPadOS voice dictation or dropping
// predictive-text revision context): syncSink only updates the sink when the
// document stops matching it.
func (e *tokenInput) flushSink(composed bool) {
	if e.flushing {
		return
	}
	e.flushing, e.dirty = true, false
	text, held := e.sink.GetUntracked(), e.typed
	diff := editsink.Diff(held, text, e.sinkSel.Start)

	if diff.Removed == "" && diff.Added == "" {
		e.typed = text
		e.sinkSel = core.TextRange{Start: diff.Caret, End: diff.Caret}
		e.edits++
		e.flushing = false
		if e.dirty {
			e.syncSink()
		}
		return
	}

	mapped := e.held && e.docRev == e.sinkDocRev && held == e.sinkText
	var from, to int
	if mapped {
		from = e.sinkRunStart + core.UTF16Len(held[:diff.Start])
		to = e.sinkRunStart + core.UTF16Len(held[:len(held)-diff.End])
	} else {
		from, to = e.from(), e.to()
		// Clamp backward deletion to the contiguous plain-text suffix before
		// the caret so autocorrection or IME revision never consumes a chip.
		if delUTF16 := core.UTF16Len(diff.Removed); delUTF16 > 0 && from == to {
			delStart := from
			rem := delUTF16
			for rem > 0 && delStart > 0 {
				prev := e.doc.prevPos(delStart)
				if _, isTok := e.doc.tokenAt(prev); isTok {
					break
				}
				rem -= delStart - prev
				delStart = prev
			}
			from = delStart
		}
	}

	kind := tokenEditInsert
	if composed || (diff.Removed != "" && diff.Added != "") || strings.ContainsRune(diff.Added, '\n') || (from < to && e.rangeHasToken(from, to)) {
		kind = tokenEditDistinct
	} else if diff.Removed != "" && diff.Added == "" {
		kind = tokenEditDelete
	}
	if diff.Added != "" {
		e.applyEdit(from, to, kind, TokenRun{Text: diff.Added})
	} else if from < to {
		e.applyEdit(from, to, kind)
	}

	e.typed = text
	e.sinkSel = core.TextRange{Start: diff.Caret, End: diff.Caret}
	e.edits++
	e.flushing = false
	if e.dirty {
		e.syncSink()
	}
}

// sinkMoved follows the native field moving its selection (such as iOS's
// space-bar trackpad or Android keyboard cursor swipes). A selection change
// arriving alongside an edit is skipped via the posted edits guard.
func (e *tokenInput) sinkMoved(r core.TextRange) {
	r = editsink.NormalizeRange(r)
	edits, docRev, runStart := e.edits, e.sinkDocRev, e.sinkRunStart
	e.cx.Post(func() {
		if !e.held || edits != e.edits || docRev != e.sinkDocRev || runStart != e.sinkRunStart ||
			e.docRev != e.sinkDocRev || e.typed != e.sinkText || r == e.sinkSel ||
			e.composing.GetUntracked() != "" || r.Start < 0 || r.End > core.UTF16Len(e.typed) {
			return
		}
		e.sinkSel = r
		e.setSelection(e.sinkRunStart+r.Start, e.sinkRunStart+r.End, true)
	})
}

// caretDragged moves the caret through the editor's lines as a keyboard's
// caret control drags it (such as iOS's held space bar).
func (e *tokenInput) caretDragged(d core.CaretDrag) {
	switch d.Phase {
	case core.GestureBegan:
		local, _, ok := e.caretGeometry()
		e.caretDragging, e.caretDragX, e.caretDragY = ok, local.Origin.X, local.Origin.Y+local.Size.Height/2
	case core.GestureChanged:
		if !e.caretDragging {
			return
		}
		pos := e.posAtContentPoint(core.Point{X: e.caretDragX + d.Offset.X, Y: e.caretDragY + d.Offset.Y})
		e.setSelection(pos, pos, true)
	default:
		e.caretDragging = false
	}
}

func (e *tokenInput) setComposing(text string) {
	e.composing.Set(text)
	if e.p.Suggest != nil {
		e.p.Suggest.SetComposing(text != "")
	}
	e.rev.Update(func(n int) int { return n + 1 })
}

func (e *tokenInput) pasted(p core.PasteEvent) {
	if e.p.OnPaste != nil {
		e.p.OnPaste(p)
	}
	if e.p.PasteBehavior == core.PasteReport {
		return
	}
	if len(p.Files) > 0 || len(p.URIs) > 0 {
		return
	}
	if p.Text != "" {
		e.insertText(p.Text, tokenEditDistinct)
	}
}

func (e *tokenInput) editAction(action core.EditAction) {
	switch action {
	case core.EditCopy:
		e.copySelection()
	case core.EditCut:
		e.cutSelection()
	case core.EditSelectAll:
		e.selectAll()
	}
}

func (e *tokenInput) submitReturn() {
	if e.p.SubmitBehavior == core.SubmitBehaviorSubmit {
		if e.p.OnSubmit != nil {
			e.p.OnSubmit(e.doc.draft())
		}
		return
	}
	e.insertText("\n", tokenEditDistinct)
}

func (e *tokenInput) textCommand(cmd string) {
	if e.composing.GetUntracked() != "" {
		return
	}
	listed := e.p.Expanded != nil && core.Untracked(e.cx, e.p.Expanded)
	switch cmd {
	case "moveForward:", "moveRight:":
		e.moveChar(1, false)
	case "moveBackward:", "moveLeft:":
		e.moveChar(-1, false)
	case "moveForwardAndModifySelection:", "moveRightAndModifySelection:":
		e.moveChar(1, true)
	case "moveBackwardAndModifySelection:", "moveLeftAndModifySelection:":
		e.moveChar(-1, true)
	case "moveDown:":
		if !listed {
			e.moveLine(1, false)
		}
	case "moveUp:":
		if !listed {
			e.moveLine(-1, false)
		}
	case "moveDownAndModifySelection:":
		e.moveLine(1, true)
	case "moveUpAndModifySelection:":
		e.moveLine(-1, true)
	case "moveWordForward:", "moveWordRight:":
		e.moveWord(1, false)
	case "moveWordBackward:", "moveWordLeft:":
		e.moveWord(-1, false)
	case "moveWordForwardAndModifySelection:", "moveWordRightAndModifySelection:":
		e.moveWord(1, true)
	case "moveWordBackwardAndModifySelection:", "moveWordLeftAndModifySelection:":
		e.moveWord(-1, true)
	case "moveToBeginningOfParagraph:":
		e.moveParagraphEnd(-1, false)
	case "moveToEndOfParagraph:":
		e.moveParagraphEnd(1, false)
	case "moveToBeginningOfParagraphAndModifySelection:":
		e.moveParagraphEnd(-1, true)
	case "moveToEndOfParagraphAndModifySelection:":
		e.moveParagraphEnd(1, true)
	case "moveToBeginningOfLine:", "moveToLeftEndOfLine:":
		e.moveLineEnd(-1, false)
	case "moveToEndOfLine:", "moveToRightEndOfLine:":
		e.moveLineEnd(1, false)
	case "moveToBeginningOfLineAndModifySelection:", "moveToLeftEndOfLineAndModifySelection:":
		e.moveLineEnd(-1, true)
	case "moveToEndOfLineAndModifySelection:", "moveToRightEndOfLineAndModifySelection:":
		e.moveLineEnd(1, true)
	case "moveToBeginningOfDocument:":
		e.docEnd(-1, false)
	case "moveToEndOfDocument:":
		e.docEnd(1, false)
	case "moveToBeginningOfDocumentAndModifySelection:":
		e.docEnd(-1, true)
	case "moveToEndOfDocumentAndModifySelection:":
		e.docEnd(1, true)
	case "pageUp:", "scrollPageUp:":
		if !listed {
			e.movePage(-1, false)
		}
	case "pageDown:", "scrollPageDown:":
		if !listed {
			e.movePage(1, false)
		}
	case "pageUpAndModifySelection:":
		e.movePage(-1, true)
	case "pageDownAndModifySelection:":
		e.movePage(1, true)
	case "selectAll:":
		e.selectAll()
	case "deleteBackward:", "deleteBackwardByDecomposingPreviousCharacter:":
		e.deleteBackward()
	case "deleteForward:":
		e.deleteForward()
	case "deleteWordBackward:":
		e.deleteWord(-1)
	case "deleteWordForward:":
		e.deleteWord(1)
	case "deleteToBeginningOfLine:":
		e.deleteToLineEnd(-1)
	case "deleteToEndOfLine:":
		e.deleteToLineEnd(1)
	case "deleteToBeginningOfParagraph:":
		e.deleteToParagraphEnd(-1)
	case "deleteToEndOfParagraph:":
		e.deleteToParagraphEnd(1)
	case "insertNewlineIgnoringFieldEditor:", "insertLineBreak:":
		e.insertText("\n", tokenEditDistinct)
	}
}

func (e *tokenInput) posAtContentPoint(pt core.Point) int {
	textBounds, haveText := e.textRef.Bounds()
	contentBounds, haveContent := e.contentRef.Bounds()
	if !haveText || !haveContent {
		return e.doc.len()
	}
	local := core.Point{
		X: pt.X - (textBounds.Origin.X - contentBounds.Origin.X),
		Y: pt.Y - (textBounds.Origin.Y - contentBounds.Origin.Y),
	}
	off, _, ok := e.textRef.TextCaretAt(local)
	if !ok {
		return e.doc.len()
	}
	return min(off, e.doc.len())
}

func (e *tokenInput) pressDown(pt core.Point, clicks int, mods core.Modifiers) {
	e.sinkRef.Focus()
	pos := e.posAtContentPoint(pt)
	switch {
	case mods.Shift:
		e.dragging, e.dragUnit, e.dragAnchor = true, 1, e.anchor
		e.setSelection(e.anchor, pos, true)
	case clicks >= 3:
		total := e.doc.len()
		e.dragging, e.dragUnit, e.dragFrom, e.dragTo = true, 3, 0, total
		e.setSelection(0, total, true)
	case clicks == 2:
		from, to := e.doc.wordRange(e.cx, pos)
		e.dragging, e.dragUnit, e.dragFrom, e.dragTo = true, 2, from, to
		e.setSelection(from, to, true)
	default:
		e.dragging, e.dragUnit, e.dragAnchor = true, 1, pos
		e.setSelection(pos, pos, true)
	}
}

func (e *tokenInput) dragMove(pt core.Point) {
	if !e.dragging {
		return
	}
	pos := e.posAtContentPoint(pt)
	switch e.dragUnit {
	case 3:
		e.setSelection(0, e.doc.len(), true)
	case 2:
		from, to := e.doc.wordRange(e.cx, pos)
		if from < e.dragFrom {
			e.setSelection(e.dragTo, from, true)
		} else if to > e.dragTo {
			e.setSelection(e.dragFrom, to, true)
		} else {
			e.setSelection(e.dragFrom, e.dragTo, true)
		}
	default:
		e.setSelection(e.dragAnchor, pos, true)
	}
}

func (e *tokenInput) dragEnd() {
	e.dragging = false
}

func (e *tokenInput) spans() []core.Span {
	e.rev.Get()
	comp := e.composing.Get()
	if len(e.doc.runs) == 0 && comp == "" {
		return []core.Span{{Content: "\u200b"}}
	}
	from, to := e.from(), e.to()
	var out []core.Span
	compSpan := core.Span{Content: comp, Style: core.Style{TextDecoration: core.TextDecorationUnderline}}
	emitRun := func(r tokenDocRun) {
		if r.token != nil {
			out = append(out, core.Span{
				Content:    r.token.Label,
				Attachment: tokenChipAttachment{ed: e, seq: r.seq, token: *r.token},
			})
		} else if r.text != "" {
			out = append(out, core.Span{Content: r.text})
		}
	}

	if comp == "" {
		for _, r := range e.doc.runs {
			emitRun(r)
		}
	} else {
		at := 0
		emittedComp := false
		for _, r := range e.doc.runs {
			if r.token != nil {
				if !emittedComp && from == at {
					out = append(out, compSpan)
					emittedComp = true
				}
				if at+1 <= from || at >= to {
					emitRun(r)
				}
				at++
				continue
			}
			n := core.UTF16Len(r.text)
			end := at + n
			if end <= from {
				emitRun(r)
			} else if at >= to {
				if !emittedComp {
					out = append(out, compSpan)
					emittedComp = true
				}
				emitRun(r)
			} else {
				if from > at {
					b := core.UTF16Offset(r.text, from-at)
					out = append(out, core.Span{Content: r.text[:b]})
				}
				if !emittedComp {
					out = append(out, compSpan)
					emittedComp = true
				}
				if to < end {
					b := core.UTF16Offset(r.text, to-at)
					out = append(out, core.Span{Content: r.text[b:]})
				}
			}
			at = end
		}
		if !emittedComp {
			out = append(out, compSpan)
		}
	}

	if len(out) == 0 {
		return []core.Span{{Content: "\u200b"}}
	}
	if last := out[len(out)-1]; last.Attachment == nil && strings.HasSuffix(last.Content, "\n") {
		out = append(out, core.Span{Content: "\u200b"})
	}
	return out
}

// tokenChipAttachment is a comparable inline attachment node for a single
// token occurrence so core.Text preserves its mounted view across edits.
type tokenChipAttachment struct {
	ed    *tokenInput
	seq   int
	token InlineToken
}

func (w tokenChipAttachment) Render(cx *core.Scope) core.Node {
	e := w.ed
	selected := func() bool {
		e.selRev.Get()
		pos := e.doc.posOfSeq(w.seq)
		return pos >= 0 && e.from() <= pos && pos+1 <= e.to()
	}
	selectSelf := func(core.PressEvent) {
		e.sinkRef.Focus()
		if pos := e.doc.posOfSeq(w.seq); pos >= 0 {
			e.setSelection(pos, pos+1, true)
		}
	}
	var face core.Node
	if e.p.RenderToken != nil {
		face = core.Dynamic(func(cx *core.Scope) core.Node {
			return e.p.RenderToken(cx, w.token, selected())
		})
	} else {
		face = core.View{
			ImportantForAccessibility: core.ImportantNoHideDescendants,
			Children:                  []core.Node{core.Text{Content: w.token.Label, MaxLines: 1}},
		}
	}
	return core.View{
		Accessible: true,
		Label:      w.token.AccessibleLabel(),
		NoFocus:    true,
		OnPress:    selectSelf,
		Style: core.Style{
			Padding:       core.Symmetric(0, 1),
			VerticalAlign: core.VerticalAlignMiddle,
		},
		Children: []core.Node{face},
	}
}

func (e *tokenInput) sinkView() core.Node {
	clear := core.RGBA(0xffffff, 0)
	in := core.Input{
		Ref:            e.sinkRef,
		TestID:         e.p.TestID,
		Label:          e.p.Label,
		LabelFunc:      e.p.LabelFunc,
		Role:           e.p.Role,
		Expanded:       e.p.Expanded,
		AutoFocus:      e.p.AutoFocus,
		Value:          e.sink.Get,
		HideCaret:      true,
		PasteBehavior:  core.PasteReport,
		SubmitBehavior: core.SubmitBehaviorSubmit,
		AccessibilityValue: func() core.AccessibilityValue {
			e.rev.Get()
			return core.AccessibilityValue{Text: e.doc.accessibleText()}
		},
		OnPaste:           e.pasted,
		OnEditAction:      e.editAction,
		OnTextCommand:     e.textCommand,
		OnChange:          e.sinkChanged,
		OnSelectionChange: e.sinkMoved,
		OnCaretDrag:       e.caretDragged,
		OnSubmit: func(string) {
			e.submitReturn()
		},
		OnKeyPress: func(key string) {
			if editsink.ShouldForwardBackspace(key, e.composing.GetUntracked(), e.sinkSel) {
				e.deleteBackward()
			}
		},
		OnCompositionChange: func(c core.Composition) {
			if c.Composing {
				e.setComposing(c.Text)
				return
			}
			e.setComposing("")
			e.flushSink(true)
		},
		OnFocus: func() {
			e.focused.Set(true)
			e.syncSink()
			if e.p.Suggest != nil {
				e.p.Suggest.SetFocused(true)
			}
			if e.p.OnFocus != nil {
				e.p.OnFocus()
			}
		},
		OnBlur: func() {
			e.focused.Set(false)
			e.clearSink()
			if e.p.Suggest != nil {
				e.p.Suggest.SetFocused(false)
			}
			if e.p.OnBlur != nil {
				e.p.OnBlur()
			}
		},
		StyleFunc: func() core.Style {
			e.rev.Get()
			e.selRev.Get()
			e.geo.Get()
			local, _, ok := e.caretGeometry()
			x, y, h := core.Points(0), core.Points(0), e.lineHeight()
			if ok {
				x = local.Origin.X
				y = max(local.Origin.Y-e.scrollY.Get(), 0)
				h = max(local.Size.Height, 1)
			}
			caret := e.resolvedStyle().CaretColor
			if caret == core.CurrentColor || caret&0xff == 0 {
				caret = 0
			}
			return core.Style{
				Position:       core.Absolute,
				Left:           core.Pt(x),
				Top:            core.Pt(y),
				Width:          core.Pt(1),
				Height:         core.Pt(h),
				Color:          clear,
				Background:     clear,
				SelectionColor: clear,
				CaretColor:     caret,
				Padding:        core.Edges{},
				BorderWidth:    0,
			}
		},
	}
	if e.p.Suggest != nil && in.Role == 0 {
		in.Role = core.RoleCombobox
	}
	return in
}

func (e *tokenInput) keys(cx *core.Scope) {
	apple := core.Untracked(cx, cx.Env().AppleKeys)
	bind := func(key string, repeat bool, fn func()) {
		cx.OnKeyWith(key, core.KeyOptions{When: core.KeyAlways, Repeat: repeat}, fn)
	}
	word := "ctrl"
	if apple {
		word = "alt"
	}
	bind("left", true, func() { e.moveChar(-1, false) })
	bind("right", true, func() { e.moveChar(1, false) })
	bind("shift+left", true, func() { e.moveChar(-1, true) })
	bind("shift+right", true, func() { e.moveChar(1, true) })
	bind(word+"+left", true, func() { e.moveWord(-1, false) })
	bind(word+"+right", true, func() { e.moveWord(1, false) })
	bind(word+"+shift+left", true, func() { e.moveWord(-1, true) })
	bind(word+"+shift+right", true, func() { e.moveWord(1, true) })
	bind("up", true, func() { e.moveLine(-1, false) })
	bind("down", true, func() { e.moveLine(1, false) })
	bind("shift+up", true, func() { e.moveLine(-1, true) })
	bind("shift+down", true, func() { e.moveLine(1, true) })
	bind("home", false, func() { e.moveLineEnd(-1, false) })
	bind("end", false, func() { e.moveLineEnd(1, false) })
	bind("shift+home", false, func() { e.moveLineEnd(-1, true) })
	bind("shift+end", false, func() { e.moveLineEnd(1, true) })
	if apple {
		bind("mod+left", false, func() { e.moveLineEnd(-1, false) })
		bind("mod+right", false, func() { e.moveLineEnd(1, false) })
		bind("mod+shift+left", false, func() { e.moveLineEnd(-1, true) })
		bind("mod+shift+right", false, func() { e.moveLineEnd(1, true) })
	}
	bind("mod+up", false, func() { e.docEnd(-1, false) })
	bind("mod+down", false, func() { e.docEnd(1, false) })
	bind("mod+shift+up", false, func() { e.docEnd(-1, true) })
	bind("mod+shift+down", false, func() { e.docEnd(1, true) })
	bind("pageup", true, func() { e.movePage(-1, false) })
	bind("pagedown", true, func() { e.movePage(1, false) })
	bind("shift+pageup", true, func() { e.movePage(-1, true) })
	bind("shift+pagedown", true, func() { e.movePage(1, true) })
	bind("mod+a", false, e.selectAll)
	cx.OnKeyWith("mod+c", core.KeyOptions{When: core.KeyAlways}, func() { e.copySelection() })
	cx.OnKeyWith("mod+x", core.KeyOptions{When: core.KeyAlways}, e.cutSelection)
	bind("mod+z", true, e.doUndo)
	bind("mod+shift+z", true, e.doRedo)
	if !apple {
		bind("mod+y", true, e.doRedo)
	}
	bind("backspace", true, e.deleteBackward)
	bind("shift+backspace", true, e.deleteBackward)
	bind("delete", true, e.deleteForward)
	bind(word+"+backspace", true, func() { e.deleteWord(-1) })
	bind(word+"+delete", true, func() { e.deleteWord(1) })
	if apple {
		bind("mod+backspace", true, func() { e.deleteToLineEnd(-1) })
	}
	bind("enter", false, e.submitReturn)
	bind("shift+enter", false, func() { e.insertText("\n", tokenEditDistinct) })
	bind("alt+enter", false, func() { e.insertText("\n", tokenEditDistinct) })
}

func (e *tokenInput) selectionRects() []core.Bounds {
	from, to := e.from(), e.to()
	if from >= to || e.composing.GetUntracked() != "" {
		return nil
	}
	textBounds, haveText := e.textRef.Bounds()
	contentBounds, haveContent := e.contentRef.Bounds()
	if !haveText || !haveContent {
		return nil
	}
	dx := textBounds.Origin.X - contentBounds.Origin.X
	dy := textBounds.Origin.Y - contentBounds.Origin.Y
	boxes := e.textRef.TextRangeBoxes(from, to)
	out := make([]core.Bounds, len(boxes))
	for i, b := range boxes {
		out[i] = core.Bounds{
			Origin: core.Point{X: dx + b.Origin.X, Y: dy + b.Origin.Y},
			Size:   b.Size,
		}
	}
	return out
}

func (e *tokenInput) view() core.Node {
	placeholder := func() string {
		if e.p.PlaceholderFunc != nil {
			return e.p.PlaceholderFunc()
		}
		return e.p.Placeholder
	}
	// Without a SelectionColor, the selection is the text color at 30%, as base has no theme to take one from.
	selHighlight := func() core.Style {
		s := e.resolvedStyle()
		c := cmp.Or(s.SelectionColor, s.Color)
		if c == 0 {
			return core.Style{Background: core.CurrentColor, Opacity: core.Alpha(0.3)}
		}
		if _, _, _, a := c.Components(); a >= 1 {
			return core.Style{Background: c.Faded(0.3)}
		}
		return core.Style{Background: c}
	}
	caretColor := func() core.Color {
		s := e.resolvedStyle()
		if s.CaretColor != 0 {
			return s.CaretColor
		}
		if s.Color != 0 {
			return s.Color
		}
		return core.CurrentColor
	}
	textStyle := func() core.Style {
		s := e.resolvedStyle()
		lh := e.lineHeight()
		return core.Style{
			FontFamily: s.FontFamily,
			FontSize:   s.FontSize,
			FontWeight: s.FontWeight,
			LineHeight: lh,
			MinHeight:  core.Pt(lh),
			Color:      s.Color,
		}
	}
	selRects := core.NewMemoFunc(e.cx, func() []core.Bounds {
		e.rev.Get()
		e.selRev.Get()
		e.geo.Get()
		return e.selectionRects()
	}, slices.Equal[[]core.Bounds])

	selectionLayer := core.Each(func() []int {
		out := make([]int, len(selRects.Get()))
		for i := range out {
			out[i] = i
		}
		return out
	}, func(i int) int { return i }, func(_ *core.Scope, i func() int, _ func() int) core.Node {
		return core.View{
			PointerEvents: core.PointerEventsNone,
			StyleFunc: func() core.Style {
				var r core.Bounds
				if all := selRects.Get(); i() < len(all) {
					r = all[i()]
				}
				return core.Style{
					Position:     core.Absolute,
					Left:         core.Pt(r.Origin.X),
					Top:          core.Pt(r.Origin.Y),
					Width:        core.Pt(r.Size.Width),
					Height:       core.Pt(r.Size.Height),
					CornerRadius: 2,
				}.Merge(selHighlight())
			},
		}
	})

	caret := core.Show{
		When: func() bool {
			e.selRev.Get()
			return e.focused.Get() && e.anchor == e.head
		},
		Then: func(*core.Scope) core.Node {
			return core.View{
				PointerEvents: core.PointerEventsNone,
				StyleFunc: func() core.Style {
					e.rev.Get()
					e.selRev.Get()
					e.geo.Get()
					local, _, ok := e.caretGeometry()
					if !ok {
						pad := e.resolvedStyle().Padding
						local = core.Bounds{
							Origin: core.Point{X: pad.Left, Y: pad.Top},
							Size:   core.Size{Width: 1.5, Height: e.lineHeight()},
						}
					}
					return core.Style{
						Position:   core.Absolute,
						Left:       core.Pt(local.Origin.X),
						Top:        core.Pt(local.Origin.Y),
						Width:      core.Pt(1.5),
						Height:     core.Pt(local.Size.Height),
						Background: caretColor(),
					}
				},
			}
		},
	}

	placeholderView := core.Show{
		When: func() bool {
			e.rev.Get()
			return len(e.doc.runs) == 0 && e.composing.Get() == "" && placeholder() != ""
		},
		Then: func(*core.Scope) core.Node {
			return core.Text{
				ContentFunc:   placeholder,
				PointerEvents: core.PointerEventsNone,
				StyleFunc: func() core.Style {
					s := e.resolvedStyle()
					c := s.PlaceholderColor
					if c == 0 {
						c = s.Color
					}
					return core.Style{
						Position:   core.Absolute,
						Left:       core.Pt(s.Padding.Left),
						Top:        core.Pt(s.Padding.Top),
						Right:      core.Pt(s.Padding.Right),
						FontFamily: s.FontFamily,
						FontSize:   s.FontSize,
						FontWeight: s.FontWeight,
						LineHeight: e.lineHeight(),
						Color:      c,
					}
				},
			}
		},
	}

	textNode := core.Text{
		Ref:           e.textRef,
		SpansFunc:     e.spans,
		PointerEvents: core.PointerEventsBoxNone,
		StyleFunc:     textStyle,
		OnLayout: func(b core.Bounds) {
			e.geo.Update(func(n int) int { return n + 1 })
			if e.p.OnContentSizeChange != nil {
				e.p.OnContentSizeChange(b.Size)
			}
		},
		OnTextLayout: func([]core.TextLine) {
			e.geo.Update(func(n int) int { return n + 1 })
		},
	}

	desktop := core.Untracked(e.cx, e.cx.Env().Desktop)
	content := core.View{
		Ref:     e.contentRef,
		NoFocus: true,
		Style: core.Style{
			Position: core.Relative,
			Cursor:   core.CursorText,
		},
		StyleFunc: func() core.Style {
			s := e.resolvedStyle()
			minH := e.viewport.Get().Height
			if pt, ok := s.MinHeight.Points(); ok && pt > minH {
				minH = pt
			}
			return core.Style{
				Padding:   s.Padding,
				MinHeight: core.Pt(minH),
			}
		},
		OnLayout: func(core.Bounds) {
			e.geo.Update(func(n int) int { return n + 1 })
		},
		Children: []core.Node{selectionLayer, textNode, placeholderView, caret},
	}
	if desktop {
		content.OnPressDown = func(ev core.PressEvent) {
			e.pressDown(ev.Position, ev.Clicks, ev.Modifiers)
		}
		content.Responder = &core.Responder{
			Claims:      []core.TouchClaim{{OnMove: true}},
			OnMove:      func(ev core.ResponderEvent) { e.dragMove(ev.Position) },
			OnRelease:   func(core.ResponderEvent) { e.dragEnd() },
			OnTerminate: func(core.ResponderEvent) { e.dragEnd() },
		}
	} else {
		content.OnPress = func(ev core.PressEvent) {
			e.pressDown(ev.Position, ev.Clicks, ev.Modifiers)
			e.dragEnd()
		}
	}

	return core.View{
		Class: e.p.Class,
		StyleFunc: func() core.Style {
			s := e.resolvedStyle()
			out := core.Style{
				Position:  core.Relative,
				MinHeight: s.MinHeight,
				Height:    s.Height,
				MaxHeight: s.MaxHeight,
				FlexGrow:  s.FlexGrow,
				Overflow:  core.Hidden,
			}
			if out.MinHeight.IsAuto() {
				out.MinHeight = core.Pt(e.lineHeight())
			}
			return out
		},
		Children: []core.Node{
			e.sinkView(),
			core.Scroll{
				Ref:      e.scrollRef,
				Behavior: core.ScrollBehavior{KeyboardShouldPersistTaps: core.KeyboardTapsAlways},
				Style: core.Style{
					Position: core.Absolute,
					Left:     core.Pt(0),
					Top:      core.Pt(0),
					Right:    core.Pt(0),
					Bottom:   core.Pt(0),
				},
				OnScroll: func(ev core.ScrollEvent) { e.scrollY.Set(ev.Offset.Y) },
				OnLayout: func(b core.Bounds) { e.viewport.Set(b.Size) },
				Children: []core.Node{content},
			},
			core.Show{
				When: func() bool { return e.focused.Get() && e.composing.Get() == "" },
				Then: func(cx *core.Scope) core.Node {
					e.keys(cx)
					return core.Group{}
				},
			},
		},
	}
}
