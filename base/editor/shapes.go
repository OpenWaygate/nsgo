package editor

import (
	"cmp"
	"slices"
	"sort"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo/core"
)

// A shape is what a decoration makes of its range's characters instead of
// drawing them: no columns at all, or the columns kept for a view. The
// editor lays its text out in columns of the font's 0, so a shape keeps that
// arithmetic exact: a hidden range takes no columns and the text after it
// moves left, a replaced one keeps its columns and its view fills them, and
// carets, selections and presses land where the characters still were.
type shape struct {
	from, to int
	hidden   bool
	deco     *Decoration
}

// byteSpan is a range of bytes in a line.
type byteSpan struct{ a, b int }

// replSpan is a replaced range of a line and the decoration whose view draws
// in it (nil when the decoration spans lines and shows no view).
type replSpan struct {
	a, b int
	deco *Decoration
}

// shapesIn is line's shapes, clipped to its text, merged and ordered. A
// column a Replace covers stays a column even when a Hidden range covers
// it too.
func (e *ed) shapesIn(line int) []shape {
	if !e.hasShapes {
		return nil
	}
	r := e.st.r()
	if line < 0 || line >= r.lines() {
		return nil
	}
	l := r.line(line)
	var hidden []byteSpan
	var replaced []replSpan
	e.visitLineMarks(line, func(m *mark) {
		d := m.deco
		if d == nil || d.Block || d.Inlay != "" || !d.Hidden && d.Replace == nil {
			return
		}
		from, to := 0, len(l)
		if m.from.line == line {
			from = min(max(m.from.col, 0), len(l))
		}
		if m.to.line == line {
			to = min(max(m.to.col, 0), len(l))
		}
		if from >= to {
			return
		}
		// A range across lines keeps its columns and hides its text without
		// a view, as one line's box holds the view.
		if d.Replace != nil {
			var deco *Decoration
			if m.from.line == m.to.line {
				deco = d
			}
			replaced = append(replaced, replSpan{from, to, deco})
			return
		}
		if d.Hidden {
			hidden = append(hidden, byteSpan{from, to})
		}
	})
	if len(replaced) == 0 && len(hidden) == 0 {
		return nil
	}
	replaced = mergeReplSpans(replaced)
	cover := make([]byteSpan, len(replaced))
	for i, s := range replaced {
		cover[i] = byteSpan{s.a, s.b}
	}
	hidden = cutByteSpans(mergeByteSpans(hidden), cover)
	out := make([]shape, 0, len(replaced)+len(hidden))
	for _, s := range replaced {
		out = append(out, shape{from: s.a, to: s.b, deco: s.deco})
	}
	for _, s := range hidden {
		out = append(out, shape{from: s.a, to: s.b, hidden: true})
	}
	slices.SortFunc(out, func(a, b shape) int { return cmp.Compare(a.from, b.from) })
	return out
}

// mergeByteSpans sorts spans and joins the ones that touch or overlap.
func mergeByteSpans(list []byteSpan) []byteSpan {
	if len(list) == 0 {
		return nil
	}
	slices.SortFunc(list, func(a, b byteSpan) int { return cmp.Compare(a.a, b.a) })
	out := []byteSpan{list[0]}
	for _, s := range list[1:] {
		last := &out[len(out)-1]
		if s.a <= last.b {
			last.b = max(last.b, s.b)
			continue
		}
		out = append(out, s)
	}
	return out
}

// mergeReplSpans sorts replaced spans and joins the ones that overlap,
// keeping the first one's view.
func mergeReplSpans(list []replSpan) []replSpan {
	if len(list) == 0 {
		return nil
	}
	slices.SortStableFunc(list, func(a, b replSpan) int { return cmp.Compare(a.a, b.a) })
	out := []replSpan{list[0]}
	for _, s := range list[1:] {
		last := &out[len(out)-1]
		if s.a < last.b {
			last.b = max(last.b, s.b)
			continue
		}
		out = append(out, s)
	}
	return out
}

// cutByteSpans is list without the bytes cover takes.
func cutByteSpans(list, cover []byteSpan) []byteSpan {
	var out []byteSpan
	for _, s := range list {
		cur := s.a
		for _, c := range cover {
			if c.b <= cur || c.a >= s.b {
				continue
			}
			if c.a > cur {
				out = append(out, byteSpan{cur, c.a})
			}
			cur = max(cur, c.b)
			if cur >= s.b {
				break
			}
		}
		if cur < s.b {
			out = append(out, byteSpan{cur, s.b})
		}
	}
	return out
}

// shapeAt is the shape holding byte col.
func shapeAt(shapes []shape, col int) (shape, bool) {
	i := sort.Search(len(shapes), func(i int) bool { return shapes[i].to > col })
	if i < len(shapes) && shapes[i].from <= col {
		return shapes[i], true
	}
	return shape{}, false
}

// colEdge is which column a byte of a line gives when inlays are at it.
type colEdge uint8

const (
	// edgeStart is before the inlays at the byte.
	edgeStart colEdge = iota
	// edgeCaret is where a caret at the byte stands: after the inlays
	// before their place, before those after it.
	edgeCaret
	// edgeChar is where the byte's character starts, after every inlay.
	edgeChar
)

// colAtEdge is the column line shows byte b at, at edge.
func (e *ed) colAtEdge(line, b int, edge colEdge) int {
	r := e.st.r()
	if line < 0 || line >= r.lines() {
		return 0
	}
	return colOf(r.line(line), e.shapesIn(line), e.inlaysIn(line), e.st.tab, b, edge)
}

// colOf is the column l shows byte b at, at edge: hidden shapes take no
// columns, replaced ones keep the columns their text took, inlays take
// theirs, and a tab counts to the next stop in the shown columns.
func colOf(l string, shapes []shape, inlays []inlay, tab, b int, edge colEdge) int {
	b = min(max(b, 0), len(l))
	col, i, si, ii := 0, 0, 0, 0
	for {
		for ii < len(inlays) && inlays[ii].at < i {
			ii++
		}
		for ; ii < len(inlays) && inlays[ii].at == i; ii++ {
			if i == b && (edge == edgeStart || edge == edgeCaret && !inlays[ii].before) {
				return col
			}
			col += inlays[ii].cols
		}
		if i >= b {
			return col
		}
		for si < len(shapes) && shapes[si].to <= i {
			si++
		}
		if si < len(shapes) && shapes[si].from <= i && shapes[si].hidden {
			i = min(shapes[si].to, b)
			continue
		}
		c, n := utf8.DecodeRuneInString(l[i:b])
		col += runeCols(c, col, tab)
		i += n
	}
}

// byteAtShownCol is the byte of line from to to nearest shown column
// target: a hidden range has no column of its own, so a target at or inside
// it lands after it, and a target on inlays lands at their place.
func (e *ed) byteAtShownCol(line, from, to, target int) int {
	r := e.st.r()
	if line < 0 || line >= r.lines() {
		return 0
	}
	l := r.line(line)
	from = min(max(from, 0), len(l))
	to = min(max(to, from), len(l))
	shapes, inlays := e.shapesIn(line), e.inlaysIn(line)
	col := colOf(l, shapes, inlays, e.st.tab, from, edgeStart)
	i, si, ii := from, 0, 0
	for {
		for ii < len(inlays) && inlays[ii].at < i {
			ii++
		}
		for ; ii < len(inlays) && inlays[ii].at == i; ii++ {
			col += inlays[ii].cols
		}
		if i >= to {
			return to
		}
		if target < col {
			return i
		}
		for si < len(shapes) && shapes[si].to <= i {
			si++
		}
		if si < len(shapes) && shapes[si].from <= i && shapes[si].hidden {
			i = min(shapes[si].to, to)
			continue
		}
		c, n := utf8.DecodeRuneInString(l[i:to])
		w := runeCols(c, col, e.st.tab)
		if target < col+(w+1)/2 {
			return i
		}
		col += w
		i += n
	}
}

// replacement is a Decoration.Replace drawn in its range's columns on a row.
type replacement struct {
	deco          *Decoration
	row, line     int
	leftCol, cols int
}

// replacementList is the replacements of the rows made, in order. A range
// across lines, or split by soft wrap, hides its text and shows no view.
func (e *ed) replacementList() []replacement {
	e.textRev.Get()
	e.marksRev.Get()
	if !e.hasShapes {
		return nil
	}
	s, end := e.windowRows()
	r := e.st.r()
	var out []replacement
	line := -1
	var l string
	var shapes []shape
	for row := s; row < end; row++ {
		dr := e.st.disp.row(row, r)
		if dr.block != nil {
			continue
		}
		if dr.line != line {
			line = dr.line
			l = r.line(line)
			shapes = e.shapesIn(line)
		}
		if len(shapes) == 0 {
			continue
		}
		inlays := e.inlaysIn(dr.line)
		base := -1
		for _, sh := range shapes {
			if sh.hidden || sh.deco == nil {
				continue
			}
			// A range split by soft wrap hides its text and shows no view.
			if sh.from < dr.start || sh.to > dr.end {
				continue
			}
			left := colOf(l, shapes, inlays, e.st.tab, sh.from, edgeChar)
			cols := colOf(l, shapes, inlays, e.st.tab, sh.to, edgeStart) - left
			if cols <= 0 {
				continue
			}
			if base < 0 {
				base = colOf(l, shapes, inlays, e.st.tab, dr.start, edgeStart)
			}
			leftCol := left - base
			out = append(out, replacement{
				deco:    sh.deco,
				row:     row,
				line:    dr.line,
				leftCol: leftCol,
				cols:    cols,
			})
		}
	}
	return out
}

// replacementLayer draws the rows' replacements over their text, each in a
// box as wide as the columns it took and as tall as the line.
func (e *ed) replacementLayer() core.Node {
	list := core.NewMemoFunc(e.cx, e.replacementList, slices.Equal[[]replacement])
	return core.Each(list.Get, func(r replacement) *Decoration { return r.deco }, func(cx *core.Scope, rep func() replacement, _ func() int) core.Node {
		deco := rep().deco
		return core.View{
			StyleFunc: func() core.Style {
				e.textRev.Get()
				r := rep()
				cw := e.lineCharW(r.line)
				return merge(at(pad+float32(r.leftCol)*cw, e.rowTop(r.row), float32(r.cols)*cw, e.rowHeight(r.row)),
					core.Style{Overflow: core.Hidden, Cursor: core.CursorDefault})
			},
			Children: []core.Node{deco.Replace},
		}
	})
}
