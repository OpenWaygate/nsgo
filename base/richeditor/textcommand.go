package richeditor

import (
	"slices"

	"github.com/nsgo-dev/nsgo/core"
)

// textCommand runs a text-editing command the sink's Input.OnTextCommand
// reports, a Cocoa NSResponder selector, as macOS's key bindings name it.
func (v *rv) textCommand(cmd string) {
	if v.composing.GetUntracked() != "" {
		return
	}
	// A command an arrow or delete key also gives is offered to the keymap
	// under that key's name first, as keys does, so extensions that take
	// the key (tables, suggestions) take the command too.
	key := func(name string, def func()) {
		if !v.s.HandleKey(name) {
			def()
		}
	}
	switch cmd {
	case "moveForward:", "moveRight:":
		key("ArrowRight", func() { v.s.MoveChar(1, false) })
	case "moveBackward:", "moveLeft:":
		key("ArrowLeft", func() { v.s.MoveChar(-1, false) })
	case "moveForwardAndModifySelection:", "moveRightAndModifySelection:":
		key("Shift-ArrowRight", func() { v.s.MoveChar(1, true) })
	case "moveBackwardAndModifySelection:", "moveLeftAndModifySelection:":
		key("Shift-ArrowLeft", func() { v.s.MoveChar(-1, true) })
	case "moveDown:":
		key("ArrowDown", func() { v.moveLine(1, false) })
	case "moveUp:":
		key("ArrowUp", func() { v.moveLine(-1, false) })
	case "moveDownAndModifySelection:":
		key("Shift-ArrowDown", func() { v.moveLine(1, true) })
	case "moveUpAndModifySelection:":
		key("Shift-ArrowUp", func() { v.moveLine(-1, true) })
	case "moveWordForward:", "moveWordRight:":
		key("Alt-ArrowRight", func() { v.s.MoveWord(1, false) })
	case "moveWordBackward:", "moveWordLeft:":
		key("Alt-ArrowLeft", func() { v.s.MoveWord(-1, false) })
	case "moveWordForwardAndModifySelection:", "moveWordRightAndModifySelection:":
		key("Alt-Shift-ArrowRight", func() { v.s.MoveWord(1, true) })
	case "moveWordBackwardAndModifySelection:", "moveWordLeftAndModifySelection:":
		key("Alt-Shift-ArrowLeft", func() { v.s.MoveWord(-1, true) })
	case "moveToBeginningOfParagraph:":
		v.moveParagraphEnd(-1, false)
	case "moveToEndOfParagraph:":
		v.moveParagraphEnd(1, false)
	case "moveToBeginningOfParagraphAndModifySelection:":
		v.moveParagraphEnd(-1, true)
	case "moveToEndOfParagraphAndModifySelection:":
		v.moveParagraphEnd(1, true)
	case "moveToBeginningOfLine:", "moveToLeftEndOfLine:":
		v.lineEnd(-1, false)
	case "moveToEndOfLine:", "moveToRightEndOfLine:":
		v.lineEnd(1, false)
	case "moveToBeginningOfLineAndModifySelection:", "moveToLeftEndOfLineAndModifySelection:":
		v.lineEnd(-1, true)
	case "moveToEndOfLineAndModifySelection:", "moveToRightEndOfLineAndModifySelection:":
		v.lineEnd(1, true)
	case "moveToBeginningOfDocument:":
		v.docEnd(-1, false)
	case "moveToEndOfDocument:":
		v.docEnd(1, false)
	case "moveToBeginningOfDocumentAndModifySelection:":
		v.docEnd(-1, true)
	case "moveToEndOfDocumentAndModifySelection:":
		v.docEnd(1, true)
	case "pageUp:", "scrollPageUp:":
		v.movePage(-1, false)
	case "pageDown:", "scrollPageDown:":
		v.movePage(1, false)
	case "pageUpAndModifySelection:":
		v.movePage(-1, true)
	case "pageDownAndModifySelection:":
		v.movePage(1, true)
	case "selectAll:":
		v.s.Run(SelectAll)
	case "centerSelectionInVisibleArea:":
		if r, ok := v.SelectionRect(); ok {
			if height := float64(v.viewport.GetUntracked().Height); height > 0 {
				v.vs.ScrollTo(core.Point{Y: core.Points(max(r.Y+(r.Height-height)/2, 0))}, false)
			}
		}
	case "deleteBackward:", "deleteBackwardByDecomposingPreviousCharacter:":
		if !v.s.Editable() {
			return
		}
		if !v.s.HandleKey("Backspace") {
			v.deleteChar(-1)
		}
	case "deleteForward:":
		if !v.s.Editable() {
			return
		}
		if !v.s.HandleKey("Delete") {
			v.deleteChar(1)
		}
	case "deleteWordBackward:":
		if v.s.Editable() {
			key("Alt-Backspace", func() { v.deleteWord(-1) })
		}
	case "deleteWordForward:":
		if v.s.Editable() {
			key("Alt-Delete", func() { v.deleteWord(1) })
		}
	case "deleteToEndOfParagraph:":
		if v.s.Editable() {
			v.killToParagraphEnd()
		}
	case "deleteToBeginningOfParagraph:":
		if v.s.Editable() {
			v.killToParagraphStart()
		}
	case "deleteToEndOfLine:":
		if v.s.Editable() {
			v.killToLineEnd()
		}
	case "deleteToBeginningOfLine:":
		if v.s.Editable() {
			v.killToLineStart()
		}
	case "yank:":
		if v.s.Editable() {
			v.yank()
		}
	case "transpose:":
		if v.s.Editable() {
			v.transpose()
		}
	case "insertNewlineIgnoringFieldEditor:", "insertLineBreak:":
		if !v.s.Editable() {
			return
		}
		if !v.s.HandleKey("Shift-Enter") {
			v.s.Run(SplitBlock)
		}
	}
}

func (v *rv) moveParagraphEnd(dir int, extend bool) {
	st := v.s.State()
	sel := st.Selection
	var r *ResolvedPos
	switch {
	case extend:
		r = sel.HeadPos()
	case dir < 0:
		r = sel.FromPos()
	default:
		r = sel.ToPos()
	}
	if !r.Parent().InlineContent() {
		return
	}
	target := r.Start(r.Depth)
	if dir > 0 {
		target = r.End(r.Depth)
	}
	v.s.setHead(target, extend, dir)
}

func (v *rv) deleteChar(dir int) {
	st := v.s.State()
	if !st.Selection.Empty() {
		v.s.Run(DeleteSelection)
		return
	}
	sel, ok := st.Selection.(*TextSelection)
	if !ok || sel.Cursor() == nil {
		return
	}
	r := sel.Cursor()
	if dir < 0 {
		if r.ParentOffset == 0 {
			v.s.Run(JoinBackward)
			return
		}
		before := r.NodeBefore()
		if before == nil {
			return
		}
		delSize := before.NodeSize()
		if before.IsText() {
			delSize = clusterBefore(before.Text, utf16Len(before.Text))
		}
		if delSize > 0 {
			tr := st.Tr().Delete(r.Pos-delSize, r.Pos).ScrollIntoView()
			tr.Origin = OriginInput
			v.s.Dispatch(tr)
		}
		return
	}
	if r.ParentOffset == r.Parent().Content.Size {
		v.s.Run(JoinForward)
		return
	}
	after := r.NodeAfter()
	if after == nil {
		return
	}
	delSize := after.NodeSize()
	if after.IsText() {
		delSize = clusterAfter(after.Text)
	}
	if delSize > 0 {
		tr := st.Tr().Delete(r.Pos, r.Pos+delSize).ScrollIntoView()
		tr.Origin = OriginInput
		v.s.Dispatch(tr)
	}
}

type killPart struct {
	slice   *Slice
	prepend bool
}

const killPartMeta metaKey = "killPart"

func (v *rv) killRange(from, to int, prepend bool) {
	st := v.s.State()
	if from >= to {
		return
	}
	tr := st.Tr().Delete(from, to).ScrollIntoView()
	if !tr.DocChanged() {
		return
	}
	tr.SetMeta(killPartMeta, killPart{st.Doc.Slice(from, to, false), prepend})
	tr.Origin = OriginInput
	CloseHistory(tr)
	v.s.Dispatch(tr)
}

func (v *rv) killToParagraphEnd() {
	st := v.s.State()
	sel := st.Selection
	from, toPos := sel.From(), sel.ToPos()
	if !toPos.Parent().InlineContent() {
		return
	}
	to := toPos.End(toPos.Depth)
	if from == to {
		boundary := to + 1
		if !CanJoin(st.Doc, boundary) || SelectionPosNext(toPos, 1) != boundary+1 {
			return
		}
		to = boundary + 1
	}
	v.killRange(from, to, false)
}

func (v *rv) killToParagraphStart() {
	st := v.s.State()
	sel := st.Selection
	fromPos, to := sel.FromPos(), sel.To()
	if !fromPos.Parent().InlineContent() {
		return
	}
	from := fromPos.Start(fromPos.Depth)
	if from < to {
		v.killRange(from, to, true)
	}
}

func (v *rv) killToLineEnd() {
	st := v.s.State()
	sel := st.Selection
	if !sel.Empty() {
		v.killRange(sel.From(), sel.To(), false)
		return
	}
	head := sel.Head()
	if pos, ok := v.lineEndPos(1); ok && pos > head {
		v.killRange(head, pos, false)
		return
	}
	v.killToParagraphEnd()
}

func (v *rv) killToLineStart() {
	st := v.s.State()
	sel := st.Selection
	if !sel.Empty() {
		v.killRange(sel.From(), sel.To(), true)
		return
	}
	head := sel.Head()
	if pos, ok := v.lineEndPos(-1); ok && pos < head {
		v.killRange(pos, head, true)
		return
	}
	v.killToParagraphStart()
}

func (v *rv) yank() {
	if len(v.s.killParts) == 0 {
		return
	}
	st := v.s.State()
	tr := st.Tr()
	for _, part := range v.s.killParts {
		tr.ReplaceSelection(part)
	}
	tr.Origin = OriginInput
	CloseHistory(tr)
	v.s.Dispatch(tr.ScrollIntoView())
}

type inlineUnit struct{ from, to int }

func inlineUnits(parent *Node) []inlineUnit {
	var units []inlineUnit
	off := 0
	for _, c := range parent.Content.Content {
		if !c.IsText() {
			sz := c.NodeSize()
			units = append(units, inlineUnit{off, off + sz})
			off += sz
			continue
		}
		text := c.Text
		for len(text) > 0 {
			step := clusterAfter(text)
			if step <= 0 {
				break
			}
			units = append(units, inlineUnit{off, off + step})
			off += step
			text = text[byteAt(text, step):]
		}
	}
	return units
}

func (v *rv) transpose() {
	st := v.s.State()
	sel, ok := st.Selection.(*TextSelection)
	if !ok || !sel.Empty() || sel.Cursor() == nil {
		return
	}
	r := sel.Cursor()
	parent := r.Parent()
	if !parent.IsTextblock() {
		return
	}
	units := inlineUnits(parent)
	if len(units) < 2 {
		return
	}
	idx := slices.IndexFunc(units, func(u inlineUnit) bool { return u.from == r.ParentOffset })
	if idx < 0 {
		if r.ParentOffset == parent.Content.Size {
			idx = len(units)
		} else {
			return
		}
	}
	if idx == 0 {
		return
	}
	first := idx - 1
	if idx == len(units) {
		first = len(units) - 2
	}
	a, b := units[first], units[first+1]
	paraStart := r.Start(r.Depth)
	fragA := parent.Content.Cut(a.from, a.to)
	fragB := parent.Content.Cut(b.from, b.to)
	swapped := fragB.Append(fragA)
	tr := st.Tr().Replace(paraStart+a.from, paraStart+b.to, NewSlice(swapped, 0, 0))
	endPos := paraStart + b.to
	tr.SetSelection(TextSelectionAt(tr.Doc, endPos, endPos))
	tr.Origin = OriginInput
	CloseHistory(tr)
	v.s.Dispatch(tr.ScrollIntoView())
}
