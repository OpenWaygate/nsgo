package datatable

import (
	"cmp"
	"math"
	"slices"
	"sort"
)

// The pure parts of DataTable: one axis's scaled scroll range, the
// columns' order and widths, what a key moves the selection to, and the
// window of rows or columns made.

// maxExtent is the longest an unwindowed scroll view's content is made:
// platforms keep offsets and sizes in 32-bit floats and browsers cap DOM
// scroll heights, so past it the scroll view scrolls 1:1 over a sliding
// window of windowExtent points while the scroll bar maps the full range.
const (
	maxExtent    = 3_000_000.0
	windowExtent = 1_000_000.0
	windowMargin = 200_000.0
)

// tableAxis is one axis of a table: the content's and the viewport's
// lengths.
type tableAxis struct{ total, viewport float64 }

// extent is the length of a scaled scroll bar's box.
func (a tableAxis) extent() float64 { return math.Min(a.total, maxExtent) }

func (a tableAxis) scaled() bool { return a.total > maxExtent }

// windowExtent is the length of the 1:1 native scroll view along this axis:
// total while unscaled, else a sliding window large enough for continuous
// scrolling and small enough to keep sub-pixel float32 precision everywhere.
func (a tableAxis) windowExtent() float64 {
	if !a.scaled() {
		return a.total
	}
	return math.Min(a.total, math.Max(windowExtent, a.viewport*4))
}

// maxOrigin is the largest content offset a sliding window's 0 may sit at.
func (a tableAxis) maxOrigin() float64 {
	if !a.scaled() {
		return 0
	}
	return math.Max(a.total-a.windowExtent(), 0)
}

// contentAt is the content offset for a 1:1 scroll view at scroll whose
// window starts at origin.
func (a tableAxis) contentAt(origin, scroll float64) float64 {
	if !a.scaled() {
		origin = 0
	}
	return clampF(origin+scroll, 0, math.Max(a.total-a.viewport, 0))
}

// idealOrigin centers the sliding window around content, pinning to 0 near
// the start and maxOrigin near the end so both table edges stop and bounce
// natively without rebasing.
func (a tableAxis) idealOrigin(content float64) float64 {
	if !a.scaled() {
		return 0
	}
	w := a.windowExtent()
	maxO := a.maxOrigin()
	if content <= w/2 {
		return 0
	}
	if content >= a.total-w/2 {
		return maxO
	}
	return clampF(math.Round(content-(w-a.viewport)/2), 0, maxO)
}

// rebase reports whether a continuous scroll near an inner edge of the
// sliding window should shift its origin, returning the new origin and
// shift (newOrigin - origin).
func (a tableAxis) rebase(origin, scroll float64) (nextOrigin, shift float64, ok bool) {
	if !a.scaled() {
		return 0, 0, false
	}
	w := a.windowExtent()
	maxO := a.maxOrigin()
	span := math.Max(w-a.viewport, 0)
	margin := math.Min(windowMargin, span/4)
	needLow := origin > 0 && scroll < margin
	needHigh := origin < maxO && scroll > span-margin
	if !needLow && !needHigh {
		return origin, 0, false
	}
	next := a.idealOrigin(a.contentAt(origin, scroll))
	if next == origin {
		return origin, 0, false
	}
	return next, next - origin, true
}

// jump places target within the 1:1 sliding window. When target is already
// comfortably inside the current window, jumped is false so the caller may
// scroll smoothly; otherwise nextOrigin centers on target.
func (a tableAxis) jump(origin, target float64) (nextOrigin, scroll float64, jumped bool) {
	target = clampF(target, 0, math.Max(a.total-a.viewport, 0))
	if !a.scaled() {
		return 0, target, false
	}
	w := a.windowExtent()
	maxO := a.maxOrigin()
	span := math.Max(w-a.viewport, 0)
	margin := math.Min(windowMargin/2, span/4)
	inLow := origin >= 0 && (origin == 0 || target >= origin+margin)
	inHigh := origin <= maxO && (origin == maxO || target <= origin+span-margin)
	if inLow && inHigh {
		return origin, clampF(target-origin, 0, span), false
	}
	next := a.idealOrigin(target)
	return next, clampF(target-next, 0, span), true
}

// ratio is content points per scroll point.
func (a tableAxis) ratio() float64 {
	if !a.scaled() {
		return 1
	}
	return math.Max(a.total-a.viewport, 0) / math.Max(a.extent()-a.viewport, 1)
}

// contentOffset is the content offset a scroll offset stands for.
func (a tableAxis) contentOffset(scroll float64) float64 {
	return clampF(scroll*a.ratio(), 0, math.Max(a.total-a.viewport, 0))
}

// scrollOffset is the scroll offset showing content at the start.
func (a tableAxis) scrollOffset(content float64) float64 {
	return clampF(content/a.ratio(), 0, math.Max(a.extent()-a.viewport, 0))
}

// scrollPoints is scrollOffset as the 32-bit float platforms keep, the
// first that does not stop short of content: far down a scaled axis one
// step of that float is several content points.
func (a tableAxis) scrollPoints(content float64) float32 {
	top := float32(math.Max(a.extent()-a.viewport, 0))
	at := min(float32(a.scrollOffset(content)), top)
	for at < top && a.contentOffset(float64(at)) < content-1e-6 {
		at = min(math.Nextafter32(at, float32(math.Inf(1))), top)
	}
	return at
}

// reveal is the content offset that brings start to end into view from
// offset from, moving the least.
func (a tableAxis) reveal(from, start, end float64) float64 {
	switch {
	case start < from || end-start > a.viewport:
		return start
	case end > from+a.viewport:
		return end - a.viewport
	}
	return from
}

func clampF(v, lo, hi float64) float64 { return math.Max(lo, math.Min(v, hi)) }

// columnSpec is a column's widths and whether it is fixed, at the left
// or with right at the right.
type columnSpec struct {
	width, min, max float32
	fixed, right    bool
}

// group is where the column goes: 0 the fixed ones at the left, 1 the
// scrolling ones, 2 the fixed ones at the right.
func (s columnSpec) group() int {
	switch {
	case s.fixed && s.right:
		return 2
	case s.fixed:
		return 0
	}
	return 1
}

func (s columnSpec) clamp(w float32) float32 { return max(s.min, min(w, max(s.max, s.min))) }

// tableColumns is a table's columns as shown: their order (fixed ones
// at the left first, those at the right last), widths and the prefix sums of the widths, so finding the column
// at an x is a binary search over a million columns. Columns are named by
// their definition index (def) or their place as shown (display).
type tableColumns struct {
	specs  []columnSpec
	widths []float32
	order  []int // def at each display index
	shown  []int // display index of each def
	starts []float64
	// fixed and right count the columns fixed at the left and the right.
	fixed, right int
}

func newTableColumns(specs []columnSpec) *tableColumns {
	c := &tableColumns{specs: specs, widths: make([]float32, len(specs)), order: make([]int, len(specs))}
	for i, s := range specs {
		c.widths[i] = s.clamp(s.width)
		c.order[i] = i
		switch s.group() {
		case 0:
			c.fixed++
		case 2:
			c.right++
		}
	}
	slices.SortStableFunc(c.order, func(a, b int) int { return cmp.Compare(specs[a].group(), specs[b].group()) })
	c.reindex()
	c.rebuild(0)
	return c
}

// updated is the columns of specs, keeping the widths a user dragged and
// the order they moved to for the columns that stay; oldOf gives a new
// column's old def, or -1.
func (c *tableColumns) updated(specs []columnSpec, oldOf func(def int) int) *tableColumns {
	next := newTableColumns(specs)
	position := make([]int, len(specs))
	for def, s := range specs {
		position[def] = math.MaxInt
		old := oldOf(def)
		if old < 0 || old >= len(c.widths) {
			continue
		}
		if c.specs[old].width == s.width {
			next.widths[def] = s.clamp(c.widths[old])
		}
		position[def] = c.shown[old]
	}
	slices.SortStableFunc(next.order, func(da, db int) int {
		return cmp.Or(
			cmp.Compare(specs[da].group(), specs[db].group()),
			cmp.Compare(position[da], position[db]),
			cmp.Compare(da, db),
		)
	})
	next.reindex()
	next.rebuild(0)
	return next
}

func (c *tableColumns) reindex() {
	c.shown = make([]int, len(c.order))
	for display, def := range c.order {
		c.shown[def] = display
	}
}

func (c *tableColumns) rebuild(from int) {
	if len(c.starts) != len(c.order)+1 {
		c.starts = make([]float64, len(c.order)+1)
		from = 0
	}
	x := c.starts[from]
	for display := from; display < len(c.order); display++ {
		c.starts[display] = x
		x += float64(c.widths[c.order[display]])
	}
	c.starts[len(c.order)] = x
}

func (c *tableColumns) len() int                   { return len(c.order) }
func (c *tableColumns) def(display int) int        { return c.order[display] }
func (c *tableColumns) displayOf(def int) int      { return c.shown[def] }
func (c *tableColumns) width(def int) float32      { return c.widths[def] }
func (c *tableColumns) start(display int) float64  { return c.starts[display] }
func (c *tableColumns) displayWidth(d int) float32 { return c.widths[c.order[d]] }
func (c *tableColumns) total() float64             { return c.starts[len(c.order)] }
func (c *tableColumns) fixedWidth() float64        { return c.starts[c.fixed] }
func (c *tableColumns) scrollEnd() int             { return len(c.order) - c.right }
func (c *tableColumns) rightWidth() float64        { return c.total() - c.starts[c.scrollEnd()] }
func (c *tableColumns) scrollWidth() float64       { return c.starts[c.scrollEnd()] - c.fixedWidth() }
func (c *tableColumns) scrolls(display int) bool {
	return display >= c.fixed && display < c.scrollEnd()
}
func (c *tableColumns) hasDef(def int) bool         { return def >= 0 && def < len(c.shown) }
func (c *tableColumns) startOf(display int) float64 { return c.starts[min(display, len(c.order))] }

// displayAt is the column under x in the viewport, view wide, the
// scrolling columns scrolled by scrollX; -1 for none.
func (c *tableColumns) displayAt(x, scrollX, view float64) int {
	right := c.fixedWidth() + view
	switch {
	case c.right > 0 && x >= right:
		x = c.starts[c.scrollEnd()] + x - right
	case x >= c.fixedWidth():
		x += scrollX
		if x >= c.starts[c.scrollEnd()] {
			return -1
		}
	}
	return c.displayAtTable(x)
}

// displayAtTable is the column under x in the unscrolled table.
func (c *tableColumns) displayAtTable(x float64) int {
	if x < 0 || x >= c.total() {
		return -1
	}
	n := len(c.order)
	return sort.Search(n, func(i int) bool { return c.starts[i] > x }) - 1
}

// visible is the display indexes of the scrolling columns from to to, in
// table coordinates.
func (c *tableColumns) visible(from, to float64) (int, int) {
	n := c.scrollEnd()
	if c.fixed >= n || to <= from || from >= c.starts[n] {
		return n, n
	}
	first := max(sort.Search(n, func(i int) bool { return c.starts[i] > from })-1, c.fixed)
	end := max(sort.Search(n, func(i int) bool { return c.starts[i] >= to }), first)
	return first, min(end, n)
}

// setWidth sets def's width within its limits; it reports a change.
func (c *tableColumns) setWidth(def int, w float32) bool {
	w = c.specs[def].clamp(w)
	if c.widths[def] == w {
		return false
	}
	c.widths[def] = w
	c.rebuild(c.shown[def])
	return true
}

// groupOf is the group the column at display is in (columnSpec.group).
func (c *tableColumns) groupOf(display int) int {
	switch {
	case display < c.fixed:
		return 0
	case display >= c.scrollEnd():
		return 2
	}
	return 1
}

// groupRange is the display indexes of display's group, first to last.
func (c *tableColumns) groupRange(display int) (int, int) {
	switch c.groupOf(display) {
	case 0:
		return 0, max(c.fixed-1, 0)
	case 2:
		return c.scrollEnd(), len(c.order) - 1
	}
	return c.fixed, max(c.scrollEnd()-1, c.fixed)
}

// moveTo moves the column at display from to display to, within the
// columns fixed at either side or the others; it reports a move.
func (c *tableColumns) moveTo(from, to int) bool {
	n := len(c.order)
	if from < 0 || to < 0 || from >= n || to >= n || from == to || c.groupOf(from) != c.groupOf(to) {
		return false
	}
	def := c.order[from]
	c.order = slices.Delete(c.order, from, from+1)
	c.order = slices.Insert(c.order, to, def)
	c.reindex()
	c.rebuild(min(from, to))
	return true
}

// tableSel is a table's selection: nothing, a row, a column (a def) or a
// cell.
type tableSel struct {
	kind     selKind
	row, col int
}

type selKind uint8

const (
	selNone selKind = iota
	selRow
	selColumn
	selCell
)

func (s tableSel) rowOf() (int, bool) { return s.row, s.kind == selRow || s.kind == selCell }
func (s tableSel) colOf() (int, bool) { return s.col, s.kind == selColumn || s.kind == selCell }

// selectable is what a table selects.
type selectable struct{ rows, columns, cells bool }

func (s tableSel) fits(a selectable) bool {
	switch s.kind {
	case selRow:
		return a.rows
	case selColumn:
		return a.columns
	case selCell:
		return a.cells
	}
	return true
}

// clampSel is s if the table selects its kind and has its row and column.
func clampSel(s tableSel, a selectable, rows, columns int) tableSel {
	r, hasRow := s.rowOf()
	c, hasCol := s.colOf()
	if !s.fits(a) || hasRow && r >= rows || hasCol && c >= columns {
		return tableSel{}
	}
	return s
}

// rowSpan is a non-empty half-open range of selected rows [start, end).
type rowSpan struct {
	start, end int
}

func compareRowSpan(sp rowSpan, row int) int {
	if sp.end <= row {
		return -1
	}
	if sp.start > row {
		return 1
	}
	return 0
}

// rowSelection is a sorted set of non-negative row indexes stored as minimal
// coalesced half-open spans.
type rowSelection struct {
	spans []rowSpan
	count int
}

func (s rowSelection) len() int { return s.count }

func (s rowSelection) contains(row int) bool {
	if row < 0 || len(s.spans) == 0 {
		return false
	}
	_, found := slices.BinarySearchFunc(s.spans, row, compareRowSpan)
	return found
}

func (s rowSelection) equal(other rowSelection) bool {
	return s.count == other.count && slices.Equal(s.spans, other.spans)
}

// equalRows reports whether rows is strictly ascending, below limit, and
// identical to s.
func (s rowSelection) equalRows(rows []int, limit int) bool {
	if len(rows) != s.count {
		return false
	}
	if len(rows) == 0 {
		return true
	}
	if s.spans[len(s.spans)-1].end > limit {
		return false
	}
	idx := 0
	for _, sp := range s.spans {
		for r := sp.start; r < sp.end; r++ {
			if rows[idx] != r {
				return false
			}
			idx++
		}
	}
	return true
}

func (s rowSelection) slice() []int {
	if s.count == 0 {
		return nil
	}
	out := make([]int, s.count)
	idx := 0
	for _, sp := range s.spans {
		for r := sp.start; r < sp.end; r++ {
			out[idx] = r
			idx++
		}
	}
	return out
}

// clamp drops every row >= limit from s in place, reporting whether s changed.
func (s *rowSelection) clamp(limit int) bool {
	if len(s.spans) == 0 {
		return false
	}
	if limit <= 0 {
		*s = rowSelection{}
		return true
	}
	if s.spans[len(s.spans)-1].end <= limit {
		return false
	}
	i, _ := slices.BinarySearchFunc(s.spans, limit, func(sp rowSpan, target int) int {
		if sp.end <= target {
			return -1
		}
		if sp.start >= target {
			return 1
		}
		return 0
	})
	if i == 0 && s.spans[0].start >= limit {
		*s = rowSelection{}
		return true
	}
	var kept int
	if i < len(s.spans) && s.spans[i].start < limit {
		if i < len(s.spans)-1-i {
			for j := range i {
				kept += s.spans[j].end - s.spans[j].start
			}
			kept += limit - s.spans[i].start
		} else {
			dropped := s.spans[i].end - limit
			for j := i + 1; j < len(s.spans); j++ {
				dropped += s.spans[j].end - s.spans[j].start
			}
			kept = s.count - dropped
		}
		s.spans = s.spans[: i+1 : i+1]
		s.spans[i].end = limit
	} else {
		if i < len(s.spans)-i {
			for j := range i {
				kept += s.spans[j].end - s.spans[j].start
			}
		} else {
			dropped := 0
			for j := i; j < len(s.spans); j++ {
				dropped += s.spans[j].end - s.spans[j].start
			}
			kept = s.count - dropped
		}
		s.spans = s.spans[:i:i]
	}
	s.count = kept
	return true
}

func (s rowSelection) toggle(row, limit int) rowSelection {
	if row < 0 || row >= limit {
		return s
	}
	i, found := slices.BinarySearchFunc(s.spans, row, compareRowSpan)
	if found {
		sp := s.spans[i]
		var next []rowSpan
		switch {
		case sp.start == row && sp.end == row+1:
			if len(s.spans) > 1 {
				next = make([]rowSpan, 0, len(s.spans)-1)
				next = append(next, s.spans[:i]...)
				next = append(next, s.spans[i+1:]...)
			}
		case sp.start == row:
			next = slices.Clone(s.spans)
			next[i].start = row + 1
		case sp.end == row+1:
			next = slices.Clone(s.spans)
			next[i].end = row
		default:
			next = make([]rowSpan, 0, len(s.spans)+1)
			next = append(next, s.spans[:i]...)
			next = append(next, rowSpan{start: sp.start, end: row}, rowSpan{start: row + 1, end: sp.end})
			next = append(next, s.spans[i+1:]...)
		}
		return rowSelection{spans: next, count: s.count - 1}
	}
	mergePrev := i > 0 && s.spans[i-1].end == row
	mergeNext := i < len(s.spans) && s.spans[i].start == row+1
	var next []rowSpan
	switch {
	case mergePrev && mergeNext:
		next = make([]rowSpan, 0, len(s.spans)-1)
		next = append(next, s.spans[:i-1]...)
		next = append(next, rowSpan{start: s.spans[i-1].start, end: s.spans[i].end})
		next = append(next, s.spans[i+1:]...)
	case mergePrev:
		next = slices.Clone(s.spans)
		next[i-1].end = row + 1
	case mergeNext:
		next = slices.Clone(s.spans)
		next[i].start = row
	default:
		next = make([]rowSpan, 0, len(s.spans)+1)
		next = append(next, s.spans[:i]...)
		next = append(next, rowSpan{start: row, end: row + 1})
		next = append(next, s.spans[i:]...)
	}
	return rowSelection{spans: next, count: s.count + 1}
}

func singleRowSelection(row, limit int) rowSelection {
	if row < 0 || row >= limit {
		return rowSelection{}
	}
	return rowSelection{spans: []rowSpan{{start: row, end: row + 1}}, count: 1}
}

func rangeSelection(anchor, row, limit int) rowSelection {
	if limit <= 0 {
		return rowSelection{}
	}
	lo, hi := min(anchor, row), max(anchor, row)
	lo = max(lo, 0)
	hi = min(hi, limit-1)
	if lo > hi {
		return rowSelection{}
	}
	return rowSelection{spans: []rowSpan{{start: lo, end: hi + 1}}, count: hi - lo + 1}
}

func isNonDecreasingInBounds(rows []int, limit int) bool {
	prev := 0
	for _, r := range rows {
		if r < prev || r >= limit {
			return false
		}
		prev = r
	}
	return true
}

func spansFromSorted(rows []int) rowSelection {
	if len(rows) == 0 {
		return rowSelection{}
	}
	var spans []rowSpan
	start, end := rows[0], rows[0]+1
	count := 1
	for _, r := range rows[1:] {
		switch {
		case r < end:
			// Duplicate.
		case r == end:
			end++
			count++
		default:
			spans = append(spans, rowSpan{start: start, end: end})
			start, end = r, r+1
			count++
		}
	}
	spans = append(spans, rowSpan{start: start, end: end})
	return rowSelection{spans: spans, count: count}
}

func normalizeRowSelection(rows []int, limit int) rowSelection {
	if len(rows) == 0 || limit <= 0 {
		return rowSelection{}
	}
	if isNonDecreasingInBounds(rows, limit) {
		return spansFromSorted(rows)
	}
	filtered := make([]int, 0, len(rows))
	for _, r := range rows {
		if r >= 0 && r < limit {
			filtered = append(filtered, r)
		}
	}
	slices.Sort(filtered)
	return spansFromSorted(filtered)
}

func copyLimit(rows, cols int) (int, int) {
	rows = min(max(rows, 0), copyRows)
	cols = min(max(cols, 0), copyCols, copyCells)
	if cols > 0 {
		rows = min(rows, copyCells/cols)
	}
	return rows, cols
}

type tableMove uint8

const (
	moveUp tableMove = iota
	moveDown
	moveLeft
	moveRight
	movePageUp
	movePageDown
	moveFirst
	moveLast
)

// tableNav is what a key moves the selection to: over rows, over the
// selectable columns in display order, or over cells.
type tableNav struct {
	sel     selectable
	rows    int
	columns []int // selectable defs, in display order
	page    int
	wrap    bool
}

func (n tableNav) step(from tableSel, m tableMove) (tableSel, bool) {
	vertical := m == moveUp || m == moveDown || m == movePageUp || m == movePageDown
	horizontal := m == moveLeft || m == moveRight
	switch {
	case from.kind == selRow && n.sel.rows && !horizontal:
		return n.stepRow(from, m)
	case from.kind == selColumn && n.sel.columns && !vertical:
		return n.stepColumn(from, m)
	case n.sel.cells:
		return n.stepCell(from, m)
	case n.sel.rows && !horizontal:
		return n.stepRow(from, m)
	case n.sel.columns && !vertical:
		return n.stepColumn(from, m)
	}
	return tableSel{}, false
}

func (n tableNav) stepRow(from tableSel, m tableMove) (tableSel, bool) {
	if n.rows == 0 {
		return tableSel{}, false
	}
	row := -1
	if from.kind == selRow {
		row = min(from.row, n.rows-1)
	}
	to, ok := n.vertical(row, m)
	return tableSel{kind: selRow, row: to}, ok
}

func (n tableNav) stepColumn(from tableSel, m tableMove) (tableSel, bool) {
	at := -1
	if from.kind == selColumn {
		at = slices.Index(n.columns, from.col)
	}
	to, ok := n.horizontal(at, m)
	if !ok {
		return tableSel{}, false
	}
	return tableSel{kind: selColumn, col: n.columns[to]}, true
}

func (n tableNav) stepCell(from tableSel, m tableMove) (tableSel, bool) {
	if n.rows == 0 || len(n.columns) == 0 {
		return tableSel{}, false
	}
	row, at := -1, -1
	switch from.kind {
	case selCell:
		row, at = min(from.row, n.rows-1), slices.Index(n.columns, from.col)
	case selRow:
		row = min(from.row, n.rows-1)
	case selColumn:
		at = slices.Index(n.columns, from.col)
	default:
		return tableSel{kind: selCell, row: 0, col: n.columns[0]}, true
	}
	switch m {
	case moveLeft, moveRight, moveFirst, moveLast:
		to, ok := n.horizontal(at, m)
		return tableSel{kind: selCell, row: max(row, 0), col: n.columns[to]}, ok
	}
	to, ok := n.vertical(row, m)
	return tableSel{kind: selCell, row: to, col: n.columns[max(at, 0)]}, ok
}

// vertical is where row (-1 for none) goes.
func (n tableNav) vertical(row int, m tableMove) (int, bool) {
	last := n.rows - 1
	if row < 0 {
		if m == moveLast {
			return last, true
		}
		return 0, true
	}
	page := max(n.page, 1)
	switch m {
	case moveUp:
		if row > 0 {
			return row - 1, true
		}
		if n.wrap {
			return last, true
		}
		return row, true
	case moveDown:
		if row < last {
			return row + 1, true
		}
		if n.wrap {
			return 0, true
		}
		return row, true
	case movePageUp:
		return max(row-page, 0), true
	case movePageDown:
		return min(row+page, last), true
	case moveFirst:
		return 0, true
	case moveLast:
		return last, true
	}
	return 0, false
}

// horizontal is where the column at index at of the selectable ones (-1
// for none) goes.
func (n tableNav) horizontal(at int, m tableMove) (int, bool) {
	if len(n.columns) == 0 {
		return 0, false
	}
	last := len(n.columns) - 1
	if at < 0 {
		if m == moveLast {
			return last, true
		}
		return 0, true
	}
	switch m {
	case moveLeft:
		if at > 0 {
			return at - 1, true
		}
		if n.wrap {
			return last, true
		}
		return at, true
	case moveRight:
		if at < last {
			return at + 1, true
		}
		if n.wrap {
			return 0, true
		}
		return at, true
	case moveFirst:
		return 0, true
	case moveLast:
		return last, true
	}
	return 0, false
}

// slotItem is the item slot shows of the window start to end over count
// slots: the one whose index leaves slot divided by count; -1 for none.
// A window that moves by k items gives k slots other items, so no view is
// made or dropped while scrolling.
func slotItem(slot, count, start, end int) int {
	if count == 0 {
		return -1
	}
	item := start + (slot+count-start%count)%count
	if item >= end {
		return -1
	}
	return item
}
