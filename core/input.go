package core

import (
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/layout"
)

// EditAction is an editing action of an input's touch edit menu (Ref.OpenEditMenu, Input.OnEditAction).
type EditAction = driver.EditAction

const (
	// EditCut cuts the selection.
	EditCut = driver.EditCut
	// EditCopy copies the selection.
	EditCopy = driver.EditCopy
	// EditPaste pastes from the clipboard through the input's own paste.
	EditPaste = driver.EditPaste
	// EditSelectAll selects the whole document or field.
	EditSelectAll = driver.EditSelectAll
)

// Composition is an input method's composition in a text field.
type Composition struct {
	// Composing is false once the composition ended.
	Composing bool
	// Text is what is being composed; empty once it ended.
	Text string
}

const (
	KeyboardAppearanceDefault KeyboardAppearance = iota
	KeyboardAppearanceLight
	KeyboardAppearanceDark
)

// SetSelection selects start to end, in UTF-16 units, in the element, a
// text field; equal offsets place the caret.
func (r *Ref) SetSelection(start, end int) {
	if r.n == nil || r.n.deleted || r.n.input == nil {
		return
	}
	r.t.commands = append(r.t.commands, driver.MountItem{Kind: driver.ItemSelection, ID: r.n.id, Selection: TextRange{Start: start, End: end}})
	r.t.changed = true
}

// OpenEditMenu opens the platform's touch edit menu on the element, a focused text input, anchored clear of bounds in the surface's points and offering actions (a bitmask of EditCut, EditCopy, EditPaste and EditSelectAll). On iOS and Android, choosing Cut, Copy or Select All runs Input.OnEditAction, and choosing Paste runs Input.OnPaste. Passing 0 closes any edit menu open on the input.
func (r *Ref) OpenEditMenu(bounds Bounds, actions EditAction) {
	if !r.placed() || r.n.input == nil {
		return
	}
	r.t.commands = slices.DeleteFunc(r.t.commands, func(it driver.MountItem) bool {
		return it.Kind == driver.ItemEditMenu && it.ID == r.n.id
	})
	r.t.commands = append(r.t.commands, driver.MountItem{
		Kind:  driver.ItemEditMenu,
		ID:    r.n.id,
		Frame: bounds,
		Count: uint32(actions),
	})
	r.t.changed = true
}

// CloseEditMenu closes any edit menu Ref.OpenEditMenu opened on the input.
func (r *Ref) CloseEditMenu() {
	r.OpenEditMenu(Bounds{}, 0)
}

// defaultInputWidth is a field's width when its style sets none.
const defaultInputWidth Points = 160

func (p *preparedInput) set(e driver.TextEngine, at driver.AttributedText) bool {
	if p.prepared != nil && at.Equal(&p.text) {
		return false
	}
	p.release()
	p.text = at
	p.prepared = e.Prepare(&p.text)
	return true
}

func (p *preparedInput) release() {
	if p.prepared != nil {
		p.prepared.Release()
		p.prepared = nil
	}
}

// inputContentAffectsLayout reports whether a multiline input's text can
// change the size its parent lays out. A fixed height or a zero flex basis
// with growth leaves the parent in charge of the field's height, so the
// text engine can stay out of the edit path until scroll content is asked for.
func inputContentAffectsLayout(n *node) bool {
	if n.input.contentSize != nil {
		return true
	}
	if _, fixed := n.style.Height.Points(); fixed {
		return false
	}
	parent := n.nativeParent()
	if parent != nil && !parent.style.Direction.row() && !parent.style.RowByDefault {
		if basis, fixed := n.style.FlexBasis.Points(); fixed && basis == 0 && n.style.FlexGrow > 0 {
			return false
		}
	}
	return true
}

// inputText is s as field c lays it out. A multiline field's trailing
// line break still takes a line.
func inputText(s string, c *driver.InputConfig) driver.AttributedText {
	at := driver.AttributedText{Text: s, Style: c.Style, MaxLines: 1}
	if c.Multiline {
		at.MaxLines = 0
		if strings.HasSuffix(s, "\n") {
			at.Text += "\u200b"
		}
	}
	return at
}

// prepareInput prepares what measures field n: a multiline field's value
// or placeholder, and the value whose size OnContentSizeChange reports.
func (t *Tree) prepareInput(n *node) {
	in := n.input
	c := &in.config
	if c.Multiline {
		if !inputContentAffectsLayout(n) {
			in.measured.release()
			in.measuredDirty = true
		} else {
			s := in.value
			if s == "" {
				s = c.Placeholder
			}
			if in.measured.set(t.text, inputText(s, c)) {
				in.platformScroll = Size{}
				t.markLayout(n)
			}
			in.measuredDirty = false
		}
	} else if in.measured.prepared != nil {
		in.measured.release()
		in.measuredDirty = false
		in.platformScroll = Size{}
		t.markLayout(n)
	}
	if in.contentSize != nil && in.value != "" {
		in.sized.set(t.text, inputText(in.value, c))
	} else {
		in.sized.release()
	}
}

// measure is a field's content size: a line at the default width, or a
// multiline field's text wrapped at its width.
func (in *inputNode) measure(known layout.Size[layout.Opt], available layout.Size[layout.AvailableSpace]) Size {
	m := Size{Width: defaultInputWidth, Height: ceil(in.lineH, in.ratio)}
	if in.measured.prepared == nil {
		return m
	}
	width := defaultInputWidth
	if available.Width.Kind == layout.SpaceDefinite {
		width = Points(available.Width.Value)
	} else if known.Width.Valid {
		width = Points(known.Width.Value)
	}
	m.Height = max(m.Height, ceil(in.measured.prepared.Measure(max(width, 0)).Height, in.ratio))
	return m
}

// reportContentSize queues OnContentSizeChange when the size of field n's
// value changed: wrapped at its content width when multiline, one empty
// line's when it is empty.
func (t *Tree) reportContentSize(n *node) {
	in := n.input
	if in.contentSize == nil {
		return
	}
	size := Size{Width: 0, Height: ceil(in.lineH, t.ratio)}
	if in.sized.prepared != nil {
		width := Auto
		if in.config.Multiline {
			width = in.config.Content.Size.Width
		}
		m := in.sized.prepared.Measure(width)
		size = Size{Width: ceil(m.Width, t.ratio), Height: ceil(m.Height, t.ratio)}
	}
	if in.reportedOK && size == in.reported {
		return
	}
	in.reported, in.reportedOK = size, true
	fn := in.contentSize
	t.after(n, func() { fn(size) })
}

// The caret and pastes of text inputs, as NSH's onCaretMove and onPaste
// report them.

// CaretEvent is where an input's caret is: Frame in the input's view, as
// wide as the platform draws the caret and as tall as its line, and Page the
// same in the surface, which an Overlay's AnchorBounds takes. An empty Frame
// means the platform could not place it yet.
type CaretEvent struct {
	Frame Bounds
	Page  Bounds
}

// CaretDrag is a keyboard's caret control moving the caret of an input:
// Phase as it begins, moves and ends, and Offset, in the input's points,
// from where it began.
type CaretDrag struct {
	Phase  GesturePhase
	Offset Point
}

// inputScrollContent returns the scrollable content size of multiline input n relative to its frame: frame.Size plus any vertical text overflow beyond its content box. Empty text never overflows.
func (t *Tree) inputScrollContent(n *node) Size {
	in := n.input
	if in == nil || !in.config.Multiline {
		return n.frame.Size
	}
	if in.measuredDirty {
		s := in.value
		if s == "" {
			s = in.config.Placeholder
		}
		in.measured.set(t.text, inputText(s, &in.config))
		in.measuredDirty = false
	}
	size := n.frame.Size
	if in.value == "" || in.measured.prepared == nil {
		return size
	}
	w := max(in.config.Content.Size.Width, 0)
	textH := ceil(in.measured.prepared.Measure(w).Height, t.ratio)
	overflow := max(textH-in.config.Content.Size.Height, 0)
	return Size{Width: size.Width, Height: size.Height + overflow}
}

// inputScrollEvent is where multiline input n's text scroll is at offset p.
func (t *Tree) inputScrollEvent(n *node, p Point) ScrollEvent {
	in := n.input
	content := t.inputScrollContent(n)
	if in.value != "" && in.platformScroll.Height > 0 {
		content = in.platformScroll
	}
	return ScrollEvent{
		Offset:      p,
		ContentSize: content,
		Size:        n.frame.Size,
		ZoomScale:   1,
		Stale:       !in.scroll.Settled(),
	}
}

// scrollInputTo sends multiline input n to offset p, counting the scroll.
func (t *Tree) scrollInputTo(n *node, p Point, animated bool) {
	n.input.scroll.Issue(true, animated, p)
	t.commands = append(t.commands, driver.MountItem{Kind: driver.ItemScrollTo, ID: n.id, Point: p, Animated: animated})
	t.changed = true
}
