package richeditor

import (
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo/base/internal/editsink"
	"github.com/nsgo-dev/nsgo/core"
)

const (
	edgeTick         = 16 * time.Millisecond
	edgeZone         = 16.0
	edgeMin, edgeMax = 12.0, 64.0
	edgeRamp         = 80.0
)

// pressState is a drag's: where it started and by what unit.
type pressState struct {
	dragging bool
	unit     int
	anchor   int
	// from and to are what the press selected, for a drag by words or
	// blocks.
	from, to int
	last     core.Point
	// mod held, a drag across blocks covers them whole on release.
	mod bool
}

// sinkView is the invisible input at the caret that takes typing and input
// methods, as the code Editor's.
func (v *rv) sinkView() core.Node {
	clear := core.RGBA(0xffffff, 0)
	return core.Input{Ref: v.sinkRef, Label: v.p.Label, AutoFocus: v.p.AutoFocus, Value: v.sink.Get, HideCaret: true,
		PasteBehavior: core.PasteReport, SubmitBehavior: core.SubmitBehaviorSubmit,
		ReadonlyFunc: func() bool { v.rev.Get(); return !v.s.Editable() },
		OnPaste:      v.pasted, OnEditAction: v.editAction, OnTextCommand: v.textCommand, OnChange: v.sinkChanged,
		OnSubmit: func(string) {
			v.s.HandleKey("Enter")
		},
		// A Backspace at the sink's start deletes nothing there: the
		// document takes it, joining or lifting the block.
		OnKeyPress: func(key string) {
			if editsink.ShouldForwardBackspace(key, v.composing.GetUntracked(), v.sinkSel) {
				v.s.HandleKey("Backspace")
			}
		},
		OnSelectionChange: v.sinkMoved,
		OnCaretDrag:       v.caretDragged,
		OnCompositionChange: func(c core.Composition) {
			if c.Composing {
				v.setComposing(c.Text)
				return
			}
			v.setComposing("")
			v.flushSink(true)
		},
		OnFocus: func() {
			v.focused.Set(true)
			v.syncSink()
			if v.p.OnFocus != nil {
				v.p.OnFocus()
			}
		},
		OnBlur: func() {
			v.focused.Set(false)
			v.closeEditMenu()
			v.clearSink()
			if v.p.OnBlur != nil {
				v.p.OnBlur()
			}
		},
		StyleFunc: func() core.Style {
			v.rev.Get()
			v.geo.Get()
			r, _ := v.CoordsAtPos(v.s.State().Selection.Head())
			y := core.Points(r.Y) - v.scrollY.Get()
			caret := v.looks.Get().Caret.Background
			if caret == core.CurrentColor || caret&0xff == 0 {
				caret = 0
			}
			return core.Style{Position: core.Absolute, Left: core.Pt(core.Points(r.X)), Top: core.Pt(max(y, 0)), Width: core.Pt(1), Height: core.Pt(core.Points(max(r.Height, 1))),
				Color: clear, Background: clear, SelectionColor: clear, CaretColor: caret, Padding: core.Edges{}, BorderWidth: 0}
		}}
}

func (v *rv) pasted(p core.PasteEvent) {
	if len(p.Files) > 0 || len(p.URIs) > 0 {
		if v.p.OnPasteFiles != nil {
			paths := slices.Clone(p.URIs)
			for _, f := range p.Files {
				paths = append(paths, f.Name)
			}
			v.p.OnPasteFiles(paths)
		}
		return
	}
	if v.s.Editable() && (p.Text != "" || p.HTML != "") {
		v.s.Paste(p.Text, p.HTML)
	}
}

func (v *rv) setComposing(text string) {
	starts := v.composing.GetUntracked() == "" && text != ""
	// Composing first: the sink keeps what the input method composes in
	// through the block a gap cursor opens.
	v.composing.Set(text)
	if starts {
		v.compID++
		v.s.OpenGap()
	}
	if b := v.textblockAt(v.s.State().Selection.From()); b != nil {
		v.buildText(b)
	}
}

func (v *rv) sinkChanged(text string) {
	v.sink.Set(text)
	if v.composing.GetUntracked() == "" {
		v.flushSink(false)
	}
}

// flushSink turns how the sink's text differs from what it held into
// typing: the commit of a composition is one transaction, tagged for the
// history. The change is the span between the texts' common start, which
// goes no further than the caret was, and their common end.
// Avoid resetting the sink mid-stream: programmatic replacement on a focused
// native input (e.g. UIKit inputDelegate textWillChange:/replaceRange:) aborts
// active iOS/iPadOS voice dictation and drops predictive-text revision context.
// The sink is set again only when the document stops matching it: the caret
// moving to another textblock, or a change that leaves the block's text
// other than the sink's.
func (v *rv) flushSink(composed bool) {
	v.flushing, v.dirty = true, false
	text, held := v.sink.GetUntracked(), v.typed
	diff := editsink.Diff(held, text, v.sinkSel.Start)
	start, end, removed, added := diff.Start, diff.End, diff.Removed, diff.Added
	st := v.s.State()
	sel := st.Selection
	mapped := v.held && st.Doc == v.sinkDoc && held == v.sinkText
	from, to := 0, 0
	if mapped {
		from, to = v.sinkPos(utf16Len(held[:start])), v.sinkPos(utf16Len(held[:len(held)-end]))
	}
	switch {
	case !mapped:
		for range utf8.RuneCountInString(removed) {
			v.s.HandleKey("Backspace")
		}
	// A Backspace of one character is the keymap's first, which may undo
	// an input rule.
	case added == "" && utf8.RuneCountInString(removed) == 1 && sel.Empty() && sel.Head() == to && v.s.HandleKey("Backspace"):
	default:
		if sel.From() != from || sel.To() != to {
			v.s.Dispatch(st.Tr().SetSelection(TextSelectionAt(st.Doc, from, to)))
		}
		if added == "" {
			v.s.Run(DeleteSelection)
		}
	}
	if added != "" && v.s.Editable() {
		var comp any
		if composed {
			comp = v.compID
		}
		v.s.TypeText(added, comp)
	}
	caret := diff.Caret
	v.typed, v.sinkSel = text, core.TextRange{Start: caret, End: caret}
	v.edits++
	v.flushing = false
	if v.dirty {
		v.syncSink()
	}
}

// sinkBlock places a textblock in the sink's text: the UTF-16 offset of
// its text there, and the document position of its content.
type sinkBlock struct {
	at, pos int
	atoms   wordAtoms
}

const sinkBreak, sinkAtom = editsink.Break, editsink.Atom

// firstTextblock returns the first descendant of n (or n itself) with inline
// content, along with the document position of its content start.
func firstTextblock(n *Node, nodePos int) (*Node, int, bool) {
	if n.InlineContent() {
		return n, nodePos + 1, true
	}
	if n.IsLeaf() {
		return nil, 0, false
	}
	pos := nodePos + 1
	for _, c := range n.Content.Content {
		if tb, at, ok := firstTextblock(c, pos); ok {
			return tb, at, true
		}
		pos += c.NodeSize()
	}
	return nil, 0, false
}

// lastTextblock returns the last descendant of n (or n itself) with inline
// content, along with the document position of its content start.
func lastTextblock(n *Node, nodePos int) (*Node, int, bool) {
	if n.InlineContent() {
		return n, nodePos + 1, true
	}
	if n.IsLeaf() {
		return nil, 0, false
	}
	pos := nodePos + 1 + n.Content.Size
	for _, c := range slices.Backward(n.Content.Content) {
		pos -= c.NodeSize()
		if tb, at, ok := lastTextblock(c, pos); ok {
			return tb, at, true
		}
	}
	return nil, 0, false
}

// prevTextblock finds the textblock immediately preceding r.Parent() in the
// document without walking the entire tree.
func prevTextblock(r *ResolvedPos) (*Node, int, bool) {
	for d := r.Depth - 1; d >= 0; d-- {
		anc := r.Node(d)
		idx := r.Index(d)
		pos := r.Before(d + 1)
		for i := idx - 1; i >= 0; i-- {
			c := anc.Child(i)
			pos -= c.NodeSize()
			if tb, at, ok := lastTextblock(c, pos); ok {
				return tb, at, true
			}
		}
	}
	return nil, 0, false
}

// nextTextblock finds the textblock immediately following r.Parent() in the
// document without walking the entire tree.
func nextTextblock(r *ResolvedPos) (*Node, int, bool) {
	for d := r.Depth - 1; d >= 0; d-- {
		anc := r.Node(d)
		idx := r.Index(d)
		pos := r.After(d + 1)
		for i := idx + 1; i < anc.ChildCount(); i++ {
			c := anc.Child(i)
			if tb, at, ok := firstTextblock(c, pos); ok {
				return tb, at, true
			}
			pos += c.NodeSize()
		}
	}
	return nil, 0, false
}

// sinkWindowOf joins a local window of textblocks around r.Parent() (immediate
// previous textblock, active textblock, and immediate next textblock) and
// preserves UTF-16 offsets within each one.
func sinkWindowOf(r *ResolvedPos, os core.OS) (string, []sinkBlock) {
	separator, replacer := editsink.Replacer(os)
	type windowBlock struct {
		node *Node
		pos  int
	}
	var items [3]windowBlock
	n := 0
	if prev, pos, ok := prevTextblock(r); ok {
		items[n] = windowBlock{prev, pos}
		n++
	}
	items[n] = windowBlock{r.Parent(), r.Start(r.Depth)}
	n++
	if next, pos, ok := nextTextblock(r); ok {
		items[n] = windowBlock{next, pos}
		n++
	}
	var text strings.Builder
	blocks := make([]sinkBlock, 0, n)
	at := 0
	for i := range n {
		if i > 0 {
			text.WriteString(separator)
			at++
		}
		t, atoms := wordText(items[i].node)
		t = replacer.Replace(t)
		blocks = append(blocks, sinkBlock{at: at, pos: items[i].pos, atoms: atoms})
		text.WriteString(t)
		at += utf16Len(t)
	}
	return text.String(), blocks
}

// sinkPos is the document position at UTF-16 offset at of the sink's
// text; a line's end is its textblock's.
func (v *rv) sinkPos(at int) int {
	i := sort.Search(len(v.sinkBlocks), func(i int) bool { return v.sinkBlocks[i].at > at }) - 1
	b := v.sinkBlocks[i]
	return b.pos + b.atoms.docOffset(at-b.at)
}

// sinkAt is the UTF-16 offset in the sink's text of pos, in a textblock.
func (v *rv) sinkAt(pos int) int {
	i := sort.Search(len(v.sinkBlocks), func(i int) bool { return v.sinkBlocks[i].pos > pos }) - 1
	b := v.sinkBlocks[i]
	return b.at + b.atoms.textOffset(pos-b.pos)
}

// sinkMoved follows the input method moving the sink's selection, as iOS's
// space bar trackpad and Android keyboards' cursor swipes do. A move that
// comes with an edit, which Android reports before the text, is the edit's.
func (v *rv) sinkMoved(r core.TextRange) {
	r = editsink.NormalizeRange(r)
	edits, doc, center := v.edits, v.sinkDoc, v.sinkCenter
	v.cx.Post(func() {
		st := v.s.State()
		if !v.held || edits != v.edits || doc != v.sinkDoc || center != v.sinkCenter || st.Doc != v.sinkDoc || v.typed != v.sinkText || r == v.sinkSel || v.composing.GetUntracked() != "" || r.Start < 0 || r.End > utf16Len(v.typed) {
			return
		}
		v.sinkSel = r
		if sel := TextSelectionAt(st.Doc, v.sinkPos(r.Start), v.sinkPos(r.End)); !sel.Eq(st.Selection) {
			v.s.Dispatch(st.Tr().SetSelection(sel))
		}
	})
}

// syncSink gives the sink, while the editor has the focus and no input
// method composes, a local window around the active textblock (with its
// immediate neighbors) and the caret in it, keeping its text when theirs is
// the same: input methods move the caret from one line to the next without
// serializing the entire document. Any other selection leaves it empty, so
// typing replaces the selection.
func (v *rv) syncSink() {
	if !v.focused.GetUntracked() || v.composing.GetUntracked() != "" {
		return
	}
	st := v.s.State()
	text, sel := "", core.TextRange{}
	_, isText := st.Selection.(*TextSelection)
	r := st.Selection.HeadPos()
	if r.Doc() != st.Doc {
		r = st.Doc.Resolve(st.Selection.Head())
	}
	v.held = isText && st.Selection.Empty() && r.Parent().InlineContent()
	if v.held {
		center := r.Start(r.Depth)
		if st.Doc != v.sinkDoc || center != v.sinkCenter {
			v.sinkDoc = st.Doc
			v.sinkCenter = center
			v.sinkText, v.sinkBlocks = sinkWindowOf(r, v.cx.Env().OS())
		}
		text = v.sinkText
		at := v.sinkAt(st.Selection.Head())
		sel = core.TextRange{Start: at, End: at}
	} else {
		v.sinkDoc = nil
		v.sinkCenter = -1
	}
	if text != v.typed {
		v.typed = text
		v.sink.Set(text)
	} else if sel == v.sinkSel {
		return
	}
	v.sinkSel = sel
	v.sinkRef.SetSelection(sel.Start, sel.End)
}

// caretDragged moves the caret as a keyboard's caret control drags it,
// through the editor's own lines: to where the caret was as the drag
// began, moved by the drag's offset.
func (v *rv) caretDragged(d core.CaretDrag) {
	st := v.s.State()
	switch d.Phase {
	case core.GestureBegan:
		r, ok := v.CoordsAtPos(st.Selection.Head())
		v.dragging, v.dragX, v.dragY = ok, r.X, r.Y+r.Height/2
	case core.GestureChanged:
		if !v.dragging {
			return
		}
		pos, ok := v.PosAtCoords(v.dragX+float64(d.Offset.X), v.dragY+float64(d.Offset.Y))
		if head := st.Selection.Head(); ok && (pos != head || !st.Selection.Empty()) {
			dir := 1
			if pos < head {
				dir = -1
			}
			v.s.setHead(pos, false, dir)
		}
	default:
		v.dragging = false
	}
}

func (v *rv) clearSink() {
	if v.composing.GetUntracked() == "" {
		v.typed, v.held, v.sinkSel = "", false, core.TextRange{}
		v.sinkDoc, v.sinkCenter = nil, -1
		v.sink.Set("")
	}
}

// keyChars are what the modifiers combine with.
const keyChars = "abcdefghijklmnopqrstuvwxyz0123456789,./;'[]\\-=`"

// keys binds, while it has the keyboard, every key a keymap could use, each
// offered to the session first.
func (v *rv) keys(cx *core.Scope) {
	apple := core.Untracked(cx, cx.Env().AppleKeys)
	bind := func(key, name string, def func()) {
		cx.OnKeyWith(key, core.KeyOptions{When: core.KeyAlways, Repeat: true}, func() {
			if !v.s.HandleKey(name) && def != nil {
				def()
			}
		})
	}
	for _, c := range keyChars {
		ch := string(c)
		switch ch {
		case "c", "x", "v":
			bind("mod+shift+"+ch, "Mod-Shift-"+ch, nil)
			bind("mod+alt+"+ch, "Alt-Mod-"+ch, nil)
			continue
		}
		bind("mod+"+ch, "Mod-"+ch, nil)
		bind("mod+shift+"+ch, "Mod-Shift-"+ch, nil)
		bind("mod+alt+"+ch, "Alt-Mod-"+ch, nil)
	}
	cx.OnKeyWith("mod+c", core.KeyOptions{When: core.KeyAlways}, v.copy)
	cx.OnKeyWith("mod+x", core.KeyOptions{When: core.KeyAlways}, v.cut)
	word := "ctrl"
	wordName := "Mod"
	if apple {
		word, wordName = "alt", "Alt"
	}
	move := func(dir int, extend bool) func() { return func() { v.s.MoveChar(dir, extend) } }
	bind("left", "ArrowLeft", move(-1, false))
	bind("right", "ArrowRight", move(1, false))
	bind("shift+left", "Shift-ArrowLeft", move(-1, true))
	bind("shift+right", "Shift-ArrowRight", move(1, true))
	bind(word+"+left", wordName+"-ArrowLeft", func() { v.s.MoveWord(-1, false) })
	bind(word+"+right", wordName+"-ArrowRight", func() { v.s.MoveWord(1, false) })
	bind(word+"+shift+left", wordName+"-Shift-ArrowLeft", func() { v.s.MoveWord(-1, true) })
	bind(word+"+shift+right", wordName+"-Shift-ArrowRight", func() { v.s.MoveWord(1, true) })
	line := func(dir int, extend bool) func() { return func() { v.moveLine(dir, extend) } }
	bind("up", "ArrowUp", line(-1, false))
	bind("down", "ArrowDown", line(1, false))
	bind("shift+up", "Shift-ArrowUp", line(-1, true))
	bind("shift+down", "Shift-ArrowDown", line(1, true))
	ends := func(dir int, extend bool) func() { return func() { v.lineEnd(dir, extend) } }
	bind("home", "Home", ends(-1, false))
	bind("end", "End", ends(1, false))
	bind("shift+home", "Shift-Home", ends(-1, true))
	bind("shift+end", "Shift-End", ends(1, true))
	if apple {
		bind("mod+left", "Mod-ArrowLeft", ends(-1, false))
		bind("mod+right", "Mod-ArrowRight", ends(1, false))
		bind("mod+shift+left", "Mod-Shift-ArrowLeft", ends(-1, true))
		bind("mod+shift+right", "Mod-Shift-ArrowRight", ends(1, true))
	}
	doc := func(dir int, extend bool) func() { return func() { v.docEnd(dir, extend) } }
	first, last := "mod+up", "mod+down"
	bind(first, "Mod-ArrowUp", doc(-1, false))
	bind(last, "Mod-ArrowDown", doc(1, false))
	bind("mod+shift+up", "Mod-Shift-ArrowUp", doc(-1, true))
	bind("mod+shift+down", "Mod-Shift-ArrowDown", doc(1, true))
	page := func(dir int, extend bool) func() { return func() { v.movePage(dir, extend) } }
	bind("pageup", "PageUp", page(-1, false))
	bind("pagedown", "PageDown", page(1, false))
	bind("shift+pageup", "Shift-PageUp", page(-1, true))
	bind("shift+pagedown", "Shift-PageDown", page(1, true))
	bind("enter", "Enter", nil)
	bind("shift+enter", "Shift-Enter", nil)
	bind("mod+enter", "Mod-Enter", nil)
	bind("backspace", "Backspace", nil)
	bind("shift+backspace", "Shift-Backspace", nil)
	bind("delete", "Delete", nil)
	bind(word+"+backspace", wordName+"-Backspace", func() { v.deleteWord(-1) })
	bind(word+"+delete", wordName+"-Delete", func() { v.deleteWord(1) })
	if apple {
		bind("mod+backspace", "Mod-Backspace", func() { v.deleteToLineStart() })
	}
	bind("tab", "Tab", nil)
	bind("shift+tab", "Shift-Tab", nil)
	bind("escape", "Escape", nil)
}

func (v *rv) copy() {
	if v.s.State().Selection.Empty() {
		return
	}
	text, _ := v.s.Copy()
	v.cx.SetClipboard(text)
}

func (v *rv) cut() {
	if !v.s.Editable() {
		v.copy()
		return
	}
	text, _ := v.s.Cut()
	if text != "" {
		v.cx.SetClipboard(text)
	}
}

func (v *rv) deleteWord(dir int) {
	before := v.s.State().Selection
	if !before.Empty() {
		v.s.Run(DeleteSelection)
		return
	}
	v.s.MoveWord(dir, true)
	v.s.Run(DeleteSelection)
}

func (v *rv) deleteToLineStart() {
	if !v.s.State().Selection.Empty() {
		v.s.Run(DeleteSelection)
		return
	}
	v.lineEnd(-1, true)
	v.s.Run(DeleteSelection)
}

// moveLine goes to the line above or below at the goal x.
func (v *rv) moveLine(dir int, extend bool) {
	st := v.s.State()
	sel := st.Selection
	if !extend {
		if _, cell := sel.(*CellSelection); cell || !sel.Empty() {
			at := sel.From()
			if dir > 0 {
				at = sel.To()
			}
			v.s.setHead(at, false, dir)
			return
		}
	}
	head := sel.Head()
	r, ok := v.CoordsAtPos(head)
	if !ok {
		return
	}
	if !v.hasGoal {
		v.goalX, v.hasGoal = r.X, true
	}
	pos, upstream, ok := v.adjacentLine(v.textblockAt(head), r, v.goalX, dir)
	if !ok {
		v.docEnd(dir, extend)
		return
	}
	to := st.Doc.Resolve(pos)
	from := to
	if extend {
		from = sel.AnchorPos()
	}
	v.s.Dispatch(st.Tr().SetSelection(TextSelectionBetween(from, to, dir)).SetMeta(keepGoal, upstream).ScrollIntoView())
}

func (v *rv) movePage(dir int, extend bool) {
	r, ok := v.CoordsAtPos(v.s.State().Selection.Head())
	if !ok {
		return
	}
	y := r.Y + float64(dir)*float64(v.viewport.GetUntracked().Height)
	if pos, ok := v.PosAtCoords(r.X, y); ok {
		v.s.setHead(pos, extend, dir)
	}
}

// lineEndPos returns the visual line's start or end position for the current caret.
func (v *rv) lineEndPos(dir int) (int, bool) {
	head := v.s.State().Selection.Head()
	b := v.textblockAt(head)
	if b == nil {
		return 0, false
	}
	r, ok := v.CoordsAtPos(head)
	if !ok {
		return 0, false
	}
	frame, _ := v.boxOf(b)
	x := frame.X - 1
	if dir > 0 {
		x = frame.X + frame.Width + 1
	}
	return v.PosAtCoords(x, r.Y+r.Height/2)
}

// lineEnd goes to the visual line's start or end.
func (v *rv) lineEnd(dir int, extend bool) {
	if pos, ok := v.lineEndPos(dir); ok {
		v.s.setHead(pos, extend, dir)
	}
}

func (v *rv) docEnd(dir int, extend bool) {
	doc := v.s.State().Doc
	at := SelectionAtStart(doc).From()
	if dir > 0 {
		at = SelectionAtEnd(doc).To()
	}
	v.s.setHead(at, extend, dir)
}

// wordAt is the word under content point pt in its textblock, pos the caret
// PosAtCoords put there, by the platform's word breaker (Apple's dictionary
// tokenizer) or Unicode word boundaries. The nearest caret stands after the
// character a point is on when the point is on its trailing half, so the word
// is that character's, as a native double click takes it.
func (v *rv) wordAt(pt core.Point, pos int) (int, int) {
	r := v.s.State().Doc.Resolve(pos)
	text, atoms := wordText(r.Parent())
	at := atoms.textOffset(r.ParentOffset)
	start := r.Start(r.Depth)
	if at > 0 {
		prev, _ := utf8.DecodeLastRuneInString(text[:byteAt(text, at)])
		if n := utf16.RuneLen(prev); v.onRange(pt, start+atoms.docOffset(at-n), pos) {
			at -= n
		}
	}
	a, z := v.cx.WordRange(text, at)
	return start + atoms.docOffset(a), start + atoms.docOffset(z)
}

// onRange reports whether content point pt is on the characters from from to
// to of one textblock.
func (v *rv) onRange(pt core.Point, from, to int) bool {
	b := v.textblockAt(to)
	if b == nil || from <= b.pos {
		return false
	}
	frame, ok := v.boxOf(b)
	if !ok {
		return false
	}
	p := core.Point{X: pt.X - core.Points(frame.X), Y: pt.Y - core.Points(frame.Y)}
	for _, box := range b.ref.TextRangeBoxes(b.textOf(from-b.pos-1), b.textOf(to-b.pos-1)) {
		if box.Contains(p) {
			return true
		}
	}
	return false
}

func (v *rv) pressDown(pt core.Point, clicks int, mods core.Modifiers) {
	// Focus is applied after layout. Queue it during the press, while
	// the click still lets a confined editor take focus.
	defer v.sinkRef.Focus()
	x, y := float64(pt.X), float64(pt.Y)
	pos, ok := v.PosAtCoords(x, y)
	if !ok {
		return
	}
	mod := mods.Control
	if core.Untracked(v.cx, v.cx.Env().AppleKeys) {
		mod = mods.Platform
	}
	// A press between blocks offers the plugins the gap's position.
	at := pos
	if gap, ok := v.gapAt(x, y); ok && !mods.Shift {
		at = gap
	}
	st := v.s.State()
	for _, p := range st.Plugins {
		if p.HandleClick != nil && p.HandleClick(v.s, at, clicks, mod) {
			return
		}
	}
	if l := v.leafAt(x, y); l != nil && isNodeSelectable(l.nowNode) {
		v.s.Dispatch(st.Tr().SetSelection(NodeSelectionAt(st.Doc, l.pos)))
		return
	}
	r := st.Doc.Resolve(pos)
	v.press = pressState{unit: max(min(clicks, 3), 1), anchor: pos, from: pos, to: pos, last: pt, mod: mod}
	var sel Selection
	switch {
	case mods.Shift:
		v.press.anchor = st.Selection.Anchor()
		v.press.from, v.press.to = v.press.anchor, v.press.anchor
		sel = TextSelectionBetween(st.Selection.AnchorPos(), r, 0)
	case clicks == 2:
		a, z := v.wordAt(pt, pos)
		v.press.from, v.press.to = a, z
		sel = TextSelectionAt(st.Doc, a, z)
	case clicks >= 3:
		a, z := r.Start(r.Depth), r.End(r.Depth)
		v.press.from, v.press.to = a, z
		sel = TextSelectionAt(st.Doc, a, z)
	default:
		sel = NewTextSelection(r, nil)
	}
	v.s.Dispatch(st.Tr().SetSelection(sel))
}

func (v *rv) extendTo(pt core.Point) {
	pos, ok := v.PosAtCoords(float64(pt.X), float64(pt.Y))
	if !ok {
		return
	}
	st := v.s.State()
	r := st.Doc.Resolve(pos)
	from, to := v.press.from, v.press.to
	anchor, head := v.press.anchor, pos
	if v.press.unit > 1 && r.Parent().InlineContent() {
		a, z := r.Start(r.Depth), r.End(r.Depth)
		if v.press.unit == 2 {
			a, z = v.wordAt(pt, pos)
		}
		anchor, head = sweepSelection(from, to, a, z)
	}
	sel := TextSelectionBetween(st.Doc.Resolve(anchor), st.Doc.Resolve(head), 0)
	if !sel.Eq(st.Selection) {
		v.s.Dispatch(st.Tr().SetSelection(sel))
	}
}

// dragMove extends the selection to pt and, near or past the viewport's
// edges, scrolls on a timer and extends it again, faster the farther out.
func (v *rv) dragMove(pt core.Point) {
	v.press.dragging, v.press.last = true, pt
	v.extendTo(pt)
	if v.stop == nil && v.edgeSpeed() != 0 {
		v.stop = v.cx.AfterFunc(edgeTick, v.edgeTick)
	}
}

func (v *rv) edgeSpeed() float64 {
	y := float64(v.press.last.Y) - float64(v.scrollY.GetUntracked())
	height := float64(v.viewport.GetUntracked().Height)
	over := 0.0
	dir := 0.0
	switch {
	case y < edgeZone:
		over, dir = edgeZone-y, -1
	case y > height-edgeZone:
		over, dir = y-(height-edgeZone), 1
	default:
		return 0
	}
	return dir * (edgeMin + (edgeMax-edgeMin)*min(over/edgeRamp, 1))
}

func (v *rv) edgeTick() {
	v.stop = nil
	speed := v.edgeSpeed()
	if speed == 0 || !v.press.dragging {
		return
	}
	y := float64(v.scrollY.GetUntracked()) + speed
	if box, ok := v.content.Frame(); ok {
		y = min(y, float64(box.Size.Height)-float64(v.viewport.GetUntracked().Height))
	}
	y = max(y, 0)
	v.vs.ScrollTo(core.Point{Y: core.Points(y)}, false)
	v.press.last.Y += core.Points(y) - v.scrollY.GetUntracked()
	v.scrollY.Set(core.Points(y))
	v.extendTo(v.press.last)
	v.stop = v.cx.AfterFunc(edgeTick, v.edgeTick)
}

func (v *rv) stopEdge() {
	if v.stop != nil {
		v.stop()
		v.stop = nil
	}
}

func (v *rv) dragEnd() {
	if v.press.dragging && v.press.mod {
		v.coverBlocks()
	}
	v.press.dragging = false
	v.stopEdge()
}

// coverBlocks widens a text selection across blocks to the whole of them,
// Tiptap's NodeRange, ready for a handle to carry.
func (v *rv) coverBlocks() {
	st := v.s.State()
	sel, ok := st.Selection.(*TextSelection)
	if !ok || sel.FromPos().SameParent(sel.ToPos()) {
		return
	}
	rng := sel.FromPos().BlockRange(sel.ToPos(), nil)
	if rng == nil {
		return
	}
	a := SelectionFindFrom(st.Doc.Resolve(rng.Start()), 1, true)
	z := SelectionFindFrom(st.Doc.Resolve(rng.End()), -1, true)
	if a == nil || z == nil {
		return
	}
	anchor, head := a.From(), z.To()
	if sel.Head() < sel.Anchor() {
		anchor, head = head, anchor
	}
	if next := TextSelectionAt(st.Doc, anchor, head); !next.Eq(sel) {
		v.s.Dispatch(st.Tr().SetSelection(next))
	}
}
