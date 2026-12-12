package editor

import (
	"slices"
	"sort"
	"unicode"
	"unicode/utf8"
)

// dispChunkLines is the target number of source lines per display chunk.
const dispChunkLines = 512

// dispRow is a display row: part of a line (from byte start to end), or a
// block decoration row when block != nil.
type dispRow struct {
	line, start, end int
	block            *blockSpec
}

// chunkRow is a display row stored inside a dispChunk with line relative to
// the chunk's starting source line so edits in earlier chunks never rewrite
// later chunks.
type chunkRow struct {
	relLine  int
	start    int
	end      int
	blockIdx int // -1 for text rows; >= 0 index into display.blocks
}

// dispChunk holds the display layout of a contiguous slice of source lines.
type dispChunk struct {
	lines int
	rows  []chunkRow
	// first[relLine] is the row index relative to this chunk's rowStart.
	// -1 means hidden by a fold or non-hidden replacing block started in an
	// earlier chunk (global row = rowStart - 1).
	first []int
}

// hideSpan is a resolved non-overlapping fold or replacing/hidden block span.
type hideSpan struct {
	start, end int
	fold       bool
	hidden     bool
	blockIdx   int
}

// rowEdit describes how display rows changed after an incremental edit so row
// geometry can patch only the affected rows instead of rebuilding all N rows.
type rowEdit struct {
	full     bool
	atRow    int
	oldCount int
	newCount int
}

func (e rowEdit) empty() bool { return !e.full && e.oldCount == 0 && e.newCount == 0 }

// display lays the text out in rows: a line is a row unless soft wrap
// breaks it, a fold shows its first line and hides the others, and a block
// decoration replaces or hides whole lines or inserts a row between lines.
// With none of those, rows are lines and nothing is laid out, so 200 000
// lines cost nothing to show. Otherwise lines are laid out in chunks of
// dispChunkLines so edits patch only the chunks they touch.
type display struct {
	identity   bool
	lines      int
	chunks     []dispChunk
	lineStarts []int // len == len(chunks)+1; lineStarts[len(chunks)] == lines
	rowStarts  []int // len == len(chunks)+1; rowStarts[len(chunks)] == total rows
	folds      []foldRange
	blocks     []blockSpec
	spans      []hideSpan
}

// resolveSpans merges sorted outermost folds and sorted blocks into strictly
// sorted, non-overlapping hiding spans matching layout's precedence (a block
// starting on a line suppresses any fold starting on or inside it, and a fold
// suppresses any block starting inside it).
func resolveSpans(n int, folds []foldRange, blocks []blockSpec) []hideSpan {
	if len(folds) == 0 && len(blocks) == 0 || n <= 0 {
		return nil
	}
	var out []hideSpan
	fi, bi, cursor := 0, 0, 0
	for {
		for fi < len(folds) && (folds[fi].start < cursor || folds[fi].end <= folds[fi].start || folds[fi].start >= n) {
			fi++
		}
		for bi < len(blocks) && (blocks[bi].inserted || blocks[bi].startLine < cursor || blocks[bi].startLine >= n) {
			bi++
		}
		hasF, hasB := fi < len(folds), bi < len(blocks)
		if !hasF && !hasB {
			break
		}
		if hasB && (!hasF || blocks[bi].startLine <= folds[fi].start) {
			b := blocks[bi]
			endLine := min(max(b.endLine, b.startLine), n-1)
			out = append(out, hideSpan{start: b.startLine, end: endLine, hidden: b.hidden, blockIdx: bi})
			cursor = endLine + 1
			bi++
			continue
		}
		f := folds[fi]
		endFold := min(f.end, n-1)
		out = append(out, hideSpan{start: f.start, end: endFold, fold: true, blockIdx: -1})
		cursor = endFold + 1
		fi++
	}
	return out
}

// layoutChunk builds the dispChunk for source lines [startLine, endLine).
func layoutChunk(r *rope, spans []hideSpan, blocks []blockSpec, wrap, tab int, lineWrap func(int) int, inlays func(int) []inlay, startLine, endLine int) dispChunk {
	count := endLine - startLine
	ch := dispChunk{
		lines: count,
		rows:  make([]chunkRow, 0, count),
		first: make([]int, count),
	}
	si := sort.Search(len(spans), func(i int) bool { return spans[i].end >= startLine })
	bi := sort.Search(len(blocks), func(i int) bool { return blocks[i].startLine >= startLine })

	emitInsertedBefore := func(line int) {
		for bi < len(blocks) && blocks[bi].startLine < line {
			bi++
		}
		for bi < len(blocks) && blocks[bi].startLine == line && blocks[bi].inserted && !blocks[bi].after {
			ch.rows = append(ch.rows, chunkRow{relLine: line - startLine, blockIdx: bi})
			bi++
		}
	}
	emitInsertedAfter := func(at int) {
		for bi < len(blocks) && blocks[bi].startLine < at {
			bi++
		}
		for bi < len(blocks) && blocks[bi].startLine == at {
			if blocks[bi].inserted && blocks[bi].after {
				ch.rows = append(ch.rows, chunkRow{relLine: at - startLine, blockIdx: bi})
			}
			bi++
		}
	}

	var wrapBuf [8][2]int
	line := startLine

	// Handle a fold or replacing/hidden block that started in an earlier chunk.
	if si < len(spans) && spans[si].start < startLine {
		sp := spans[si]
		stop := min(sp.end, endLine-1)
		relFirst := -1
		if sp.hidden {
			relFirst = 0
		}
		for l := startLine; l <= stop; l++ {
			ch.first[l-startLine] = relFirst
		}
		if sp.end <= endLine-1 {
			emitInsertedAfter(sp.end)
			si++
		}
		line = stop + 1
	}

	for line < endLine {
		emitInsertedBefore(line)
		for si < len(spans) && spans[si].end < line {
			si++
		}
		if si < len(spans) && spans[si].start == line {
			sp := spans[si]
			stop := min(sp.end, endLine-1)
			row := len(ch.rows)
			if sp.fold {
				text := r.line(line)
				ch.rows = append(ch.rows, chunkRow{relLine: line - startLine, start: 0, end: len(text), blockIdx: -1})
			} else if !sp.hidden {
				ch.rows = append(ch.rows, chunkRow{relLine: line - startLine, blockIdx: sp.blockIdx})
			}
			for l := line; l <= stop; l++ {
				ch.first[l-startLine] = row
			}
			if sp.end <= endLine-1 {
				emitInsertedAfter(sp.end)
				si++
			}
			line = stop + 1
			continue
		}

		row := len(ch.rows)
		ch.first[line-startLine] = row
		text := r.line(line)
		wcols := wrap
		if wrap > 0 && lineWrap != nil {
			wcols = lineWrap(line)
		}
		if wcols <= 0 {
			ch.rows = append(ch.rows, chunkRow{relLine: line - startLine, start: 0, end: len(text), blockIdx: -1})
		} else {
			var in []inlay
			if inlays != nil {
				in = inlays(line)
			}
			for _, w := range wrapLineAppend(wrapBuf[:0], text, wcols, tab, in) {
				ch.rows = append(ch.rows, chunkRow{relLine: line - startLine, start: w[0], end: w[1], blockIdx: -1})
			}
		}
		emitInsertedAfter(line)
		line++
	}
	return ch
}

// layout lays r out with the folds (sorted, outermost, not overlapping)
// hiding their lines, blocks (sorted, non-overlapping replacing/hidden
// blocks) replacing, hiding or inserting rows between lines, wrapping rows
// at wrap columns (none when 0; lineWrap overrides wrap per line when
// non-nil) with the columns of each line's inlays, when inlays is
// non-nil.
func layout(r *rope, folds []foldRange, blocks []blockSpec, wrap, tab int, lineWrap func(int) int, inlays func(int) []inlay) *display {
	n := r.lines()
	if len(folds) == 0 && len(blocks) == 0 && wrap <= 0 {
		return &display{identity: true, lines: n}
	}
	numChunks := max((n+dispChunkLines-1)/dispChunkLines, 1)
	d := &display{
		lines:      n,
		chunks:     make([]dispChunk, 0, numChunks),
		lineStarts: make([]int, numChunks+1),
		rowStarts:  make([]int, numChunks+1),
		folds:      slices.Clone(folds),
		blocks:     slices.Clone(blocks),
		spans:      resolveSpans(n, folds, blocks),
	}
	for start := 0; start < n; start += dispChunkLines {
		end := min(start+dispChunkLines, n)
		d.chunks = append(d.chunks, layoutChunk(r, d.spans, d.blocks, wrap, tab, lineWrap, inlays, start, end))
	}
	d.reindex(0)
	return d
}

func (d *display) reindex(from int) {
	if len(d.lineStarts) != len(d.chunks)+1 {
		d.lineStarts = make([]int, len(d.chunks)+1)
		d.rowStarts = make([]int, len(d.chunks)+1)
		from = 0
	}
	l, r := 0, 0
	if from > 0 {
		l = d.lineStarts[from]
		r = d.rowStarts[from]
	}
	for i := from; i < len(d.chunks); i++ {
		d.lineStarts[i] = l
		d.rowStarts[i] = r
		l += d.chunks[i].lines
		r += len(d.chunks[i].rows)
	}
	d.lineStarts[len(d.chunks)] = l
	d.rowStarts[len(d.chunks)] = r
}

func (d *display) chunkOfLine(line int) int {
	return sort.Search(len(d.chunks), func(c int) bool { return d.lineStarts[c+1] > line })
}

func (d *display) chunkOfRow(row int) int {
	return sort.Search(len(d.chunks), func(c int) bool { return d.rowStarts[c+1] > row })
}

// patch updates d incrementally after changes were applied to r. When the edit
// touches only a small range and does not structurally alter folds or blocks,
// it updates only the affected line or chunk(s) instead of rebuilding all N
// lines.
func (d *display) patch(r *rope, changes []change, folds []foldRange, blocks []blockSpec, wrap, tab int, lineWrap func(int) int, inlays func(int) []inlay) (*display, rowEdit) {
	n := r.lines()
	if len(folds) == 0 && len(blocks) == 0 && wrap <= 0 {
		if d != nil && d.identity {
			d.lines = n
			if len(changes) == 1 {
				c := changes[0]
				oldCount := c.oldEnd.line - c.from.line + 1
				newCount := c.newEnd.line - c.from.line + 1
				if oldCount == newCount {
					return d, rowEdit{}
				}
				return d, rowEdit{atRow: c.from.line, oldCount: oldCount, newCount: newCount}
			}
			return d, rowEdit{full: true}
		}
		return &display{identity: true, lines: n}, rowEdit{full: true}
	}
	if d == nil || d.identity || len(d.chunks) == 0 || len(changes) == 0 {
		return layout(r, folds, blocks, wrap, tab, lineWrap, inlays), rowEdit{full: true}
	}

	// Multi-cursor single-line edits (all line-preserving) with unchanged folds/blocks.
	if len(changes) > 1 {
		allSameLine := true
		for _, c := range changes {
			if c.from.line != c.oldEnd.line || c.oldEnd.line != c.newEnd.line {
				allSameLine = false
				break
			}
		}
		if allSameLine && d.lines == n && slices.Equal(d.folds, folds) && slices.Equal(d.blocks, blocks) {
			var combined rowEdit
			changedCount := 0
			for _, c := range changes {
				re := d.patchSingleLine(r, c.from.line, wrap, tab, lineWrap, inlays)
				if !re.empty() {
					changedCount++
					combined = re
				}
			}
			if changedCount > 1 {
				return d, rowEdit{full: true}
			}
			return d, combined
		}
		return layout(r, folds, blocks, wrap, tab, lineWrap, inlays), rowEdit{full: true}
	}

	// Single change fast paths.
	c := changes[0]
	oldFrom, oldTo := c.from.line, c.oldEnd.line+1
	newFrom, newTo := c.from.line, c.newEnd.line+1
	lineDelta := (newTo - newFrom) - (oldTo - oldFrom)
	if d.lines+lineDelta != n {
		return layout(r, folds, blocks, wrap, tab, lineWrap, inlays), rowEdit{full: true}
	}

	// Single-line edit (no line count change): fastest path.
	if lineDelta == 0 && oldTo-oldFrom == 1 {
		if !slices.Equal(d.folds, folds) || !slices.Equal(d.blocks, blocks) {
			return layout(r, folds, blocks, wrap, tab, lineWrap, inlays), rowEdit{full: true}
		}
		re := d.patchSingleLine(r, oldFrom, wrap, tab, lineWrap, inlays)
		return d, re
	}

	// Multi-line edit: patch only the touched chunk(s) if folds and blocks shifted
	// cleanly and the replaced span is bounded.
	if newTo-newFrom > 4096 || !foldsShiftedCleanly(d.folds, folds, c) || !blocksShiftedCleanly(d.blocks, blocks, c) {
		return layout(r, folds, blocks, wrap, tab, lineWrap, inlays), rowEdit{full: true}
	}

	d.folds = slices.Clone(folds)
	d.blocks = slices.Clone(blocks)
	d.spans = resolveSpans(n, d.folds, d.blocks)

	firstChunk := d.chunkOfLine(min(oldFrom, d.lines-1))
	lastChunk := d.chunkOfLine(min(max(oldTo-1, oldFrom), d.lines-1))
	oldLineStart := d.lineStarts[firstChunk]
	oldLineEnd := d.lineStarts[lastChunk+1]
	newLineEnd := oldLineEnd + lineDelta
	oldRowStart := d.rowStarts[firstChunk]
	oldRowEnd := d.rowStarts[lastChunk+1]

	d.lines = n
	var replacement []dispChunk
	newRows := 0
	totalNew := newLineEnd - oldLineStart
	if totalNew > 0 {
		// Split evenly into chunks of at most dispChunkLines.
		parts := (totalNew + dispChunkLines - 1) / dispChunkLines
		baseSize := totalNew / parts
		rem := totalNew % parts
		pos := oldLineStart
		replacement = make([]dispChunk, 0, parts)
		for p := range parts {
			sz := baseSize
			if p < rem {
				sz++
			}
			ch := layoutChunk(r, d.spans, d.blocks, wrap, tab, lineWrap, inlays, pos, pos+sz)
			newRows += len(ch.rows)
			replacement = append(replacement, ch)
			pos += sz
		}
	}

	d.chunks = slices.Replace(d.chunks, firstChunk, lastChunk+1, replacement...)
	d.reindex(firstChunk)
	return d, rowEdit{atRow: oldRowStart, oldCount: oldRowEnd - oldRowStart, newCount: newRows}
}

// patchSingleLine updates a single modified source line in place within its
// chunk, returning the rowEdit if its wrapped row count changed.
func (d *display) patchSingleLine(r *rope, line, wrap, tab int, lineWrap func(int) int, inlays func(int) []inlay) rowEdit {
	if line < 0 || line >= d.lines {
		return rowEdit{}
	}
	// Check if line is covered by a fold or replacing/hidden block.
	if si := sort.Search(len(d.spans), func(i int) bool { return d.spans[i].end >= line }); si < len(d.spans) {
		sp := d.spans[si]
		if sp.start < line && line <= sp.end {
			return rowEdit{} // hidden line
		}
		if sp.start == line {
			if sp.fold {
				ci := d.chunkOfLine(line)
				ch := &d.chunks[ci]
				relRow := ch.first[line-d.lineStarts[ci]]
				ch.rows[relRow].end = len(r.line(line))
			}
			return rowEdit{}
		}
	}

	ci := d.chunkOfLine(line)
	ch := &d.chunks[ci]
	relLine := line - d.lineStarts[ci]
	oldStart := ch.first[relLine]
	oldEnd := oldStart + 1
	for oldEnd < len(ch.rows) && ch.rows[oldEnd].blockIdx < 0 && ch.rows[oldEnd].relLine == relLine {
		oldEnd++
	}
	oldCount := oldEnd - oldStart

	text := r.line(line)
	wcols := wrap
	if wrap > 0 && lineWrap != nil {
		wcols = lineWrap(line)
	}
	var wrapBuf [8][2]int
	var segs [][2]int
	if wcols <= 0 {
		segs = append(wrapBuf[:0], [2]int{0, len(text)})
	} else {
		var in []inlay
		if inlays != nil {
			in = inlays(line)
		}
		segs = wrapLineAppend(wrapBuf[:0], text, wcols, tab, in)
	}

	newCount := len(segs)
	if newCount == oldCount {
		for k, w := range segs {
			ch.rows[oldStart+k] = chunkRow{relLine: relLine, start: w[0], end: w[1], blockIdx: -1}
		}
		return rowEdit{}
	}

	var newRowsBuf [8]chunkRow
	newRows := newRowsBuf[:0]
	if newCount > len(newRowsBuf) {
		newRows = make([]chunkRow, 0, newCount)
	}
	for _, w := range segs {
		newRows = append(newRows, chunkRow{relLine: relLine, start: w[0], end: w[1], blockIdx: -1})
	}
	ch.rows = slices.Replace(ch.rows, oldStart, oldEnd, newRows...)
	delta := newCount - oldCount
	for l := relLine + 1; l < ch.lines; l++ {
		if ch.first[l] >= 0 {
			ch.first[l] += delta
		}
	}
	for k := ci + 1; k < len(d.rowStarts); k++ {
		d.rowStarts[k] += delta
	}
	return rowEdit{atRow: d.rowStarts[ci] + oldStart, oldCount: oldCount, newCount: newCount}
}

func foldsShiftedCleanly(oldFolds, newFolds []foldRange, c change) bool {
	if len(oldFolds) != len(newFolds) {
		return false
	}
	cs := [1]change{c}
	for i, f := range oldFolds {
		g, ok := carryFold(f, cs[:])
		if !ok || g != newFolds[i] {
			return false
		}
	}
	return true
}

func blocksShiftedCleanly(oldBlocks, newBlocks []blockSpec, c change) bool {
	if len(oldBlocks) != len(newBlocks) {
		return false
	}
	lineDelta := c.newEnd.line - c.oldEnd.line
	for i, ob := range oldBlocks {
		nb := newBlocks[i]
		if ob.inserted != nb.inserted || ob.after != nb.after || ob.hidden != nb.hidden || ob.deco != nb.deco {
			return false
		}
		switch {
		case ob.endLine < c.from.line:
			if nb.startLine != ob.startLine || nb.endLine != ob.endLine {
				return false
			}
		case ob.startLine > c.oldEnd.line:
			if nb.startLine != ob.startLine+lineDelta || nb.endLine != ob.endLine+lineDelta {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// wrapLine breaks text into rows of at most wrap columns: after white
// space where a row would overflow, else between characters. Inlays take
// their columns, and those at a break start the next row; those at the
// end take a row of their own when they overflow.
func wrapLine(text string, wrap, tab int, inlays []inlay) [][2]int {
	return wrapLineAppend(nil, text, wrap, tab, inlays)
}

func wrapLineAppend(out [][2]int, text string, wrap, tab int, inlays []inlay) [][2]int {
	start, col, lastSpace, ii := 0, 0, -1, 0
	group := func(i int) int {
		for ii < len(inlays) && inlays[ii].at < i {
			ii++
		}
		n := 0
		for k := ii; k < len(inlays) && inlays[k].at == i; k++ {
			n += inlays[k].cols
		}
		return n
	}
	for i, r := range text {
		g := group(i)
		w := runeCols(r, col+g, tab)
		if col+g+w > wrap && i > start {
			cut := i
			if lastSpace > start {
				cut = lastSpace
			}
			out = append(out, [2]int{start, cut})
			start, lastSpace = cut, -1
			col = rowCols(text, start, i, tab, inlays)
			w = runeCols(r, col+g, tab)
		}
		col += g + w
		if r == ' ' || r == '\t' {
			lastSpace = i + 1
		}
	}
	if g := group(len(text)); g > 0 && col+g > wrap && len(text) > start {
		out = append(out, [2]int{start, len(text)})
		start = len(text)
	}
	return append(out, [2]int{start, len(text)})
}

// rowCols is the columns text takes from byte start to end on a row
// starting at start, the inlays there included.
func rowCols(text string, start, end, tab int, inlays []inlay) int {
	col, ii := 0, 0
	for i, r := range text[start:end] {
		for ii < len(inlays) && inlays[ii].at < start+i {
			ii++
		}
		for ; ii < len(inlays) && inlays[ii].at == start+i; ii++ {
			col += inlays[ii].cols
		}
		col += runeCols(r, col, tab)
	}
	return col
}

func (d *display) count() int {
	if d.identity {
		return d.lines
	}
	if len(d.chunks) == 0 {
		return 0
	}
	return d.rowStarts[len(d.chunks)]
}

func (d *display) row(i int, r *rope) dispRow {
	if d.identity {
		return dispRow{line: i, start: 0, end: len(r.line(i))}
	}
	ci := d.chunkOfRow(i)
	cr := d.chunks[ci].rows[i-d.rowStarts[ci]]
	var blk *blockSpec
	if cr.blockIdx >= 0 {
		blk = &d.blocks[cr.blockIdx]
	}
	return dispRow{line: d.lineStarts[ci] + cr.relLine, start: cr.start, end: cr.end, block: blk}
}

// rowOf is the row p shows in.
func (d *display) rowOf(p pos) int {
	if d.identity {
		return min(max(p.line, 0), max(d.lines-1, 0))
	}
	total := d.count()
	if total == 0 || d.lines == 0 || len(d.chunks) == 0 {
		return 0
	}
	line := min(max(p.line, 0), d.lines-1)
	ci := d.chunkOfLine(line)
	ch := &d.chunks[ci]
	relLine := line - d.lineStarts[ci]
	rel := ch.first[relLine]
	row := d.rowStarts[ci] + rel
	if row >= total {
		return total - 1
	}
	if rel < 0 || rel >= len(ch.rows) {
		return max(row, 0)
	}
	if ch.rows[rel].blockIdx >= 0 || ch.rows[rel].relLine != relLine {
		return row
	}
	idx := rel
	for idx+1 < len(ch.rows) && ch.rows[idx+1].blockIdx < 0 && ch.rows[idx+1].relLine == relLine && ch.rows[idx+1].start <= p.col {
		idx++
	}
	return d.rowStarts[ci] + idx
}

// lineRow is the first row of line, or the row hiding it.
func (d *display) lineRow(line int) int {
	if d.identity {
		return min(max(line, 0), max(d.lines-1, 0))
	}
	if d.lines == 0 || len(d.chunks) == 0 {
		return 0
	}
	line = min(max(line, 0), d.lines-1)
	ci := d.chunkOfLine(line)
	row := d.rowStarts[ci] + d.chunks[ci].first[line-d.lineStarts[ci]]
	if total := d.count(); total > 0 && row >= total {
		return total - 1
	}
	return max(row, 0)
}

// visibleLine reports whether line shows (no fold or block hides it).
func (d *display) visibleLine(line int) bool {
	if d.identity {
		return line >= 0 && line < d.lines
	}
	if d.count() == 0 || line < 0 || line >= d.lines || len(d.chunks) == 0 {
		return false
	}
	ci := d.chunkOfLine(line)
	ch := &d.chunks[ci]
	relLine := line - d.lineStarts[ci]
	rel := ch.first[relLine]
	if rel < 0 || rel >= len(ch.rows) {
		return false
	}
	cr := ch.rows[rel]
	return cr.blockIdx < 0 && cr.relLine == relLine
}

// colAt is the display column at byte b of text: tabs to the next stop,
// wide characters two columns.
func colAt(text string, b, tab int) int {
	col := 0
	for _, r := range text[:min(b, len(text))] {
		col += runeCols(r, col, tab)
	}
	return col
}

func runeCols(r rune, col, tab int) int {
	switch {
	case r == '\t':
		return tab - col%tab
	case wide(r):
		return 2
	}
	return 1
}

// wide reports whether r takes two columns: East Asian wide and full-width
// characters.
func wide(r rune) bool {
	return r >= 0x1100 && (r <= 0x115f || r == 0x2329 || r == 0x232a ||
		r >= 0x2e80 && r <= 0xa4cf && r != 0x303f || r >= 0xac00 && r <= 0xd7a3 ||
		r >= 0xf900 && r <= 0xfaff || r >= 0xfe30 && r <= 0xfe4f || r >= 0xff00 && r <= 0xff60 ||
		r >= 0xffe0 && r <= 0xffe6 || r >= 0x1f300 && r <= 0x1f64f || r >= 0x1f900 && r <= 0x1f9ff ||
		r >= 0x20000 && r <= 0x3fffd)
}

// byteAtCol is the byte of text from start nearest column col (of the
// whole line), within start to end.
func byteAtCol(text string, start, end, col, tab int) int {
	c := colAt(text, start, tab)
	for i, r := range text[start:end] {
		w := runeCols(r, c, tab)
		if col < c+(w+1)/2 {
			return start + i
		}
		c += w
	}
	return end
}

// wordChar reports whether r is part of a word in l.
func (l *language) wordChar(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || l.word != "" && containsRune(l.word, r)
}

func containsRune(s string, r rune) bool {
	for _, c := range s {
		if c == r {
			return true
		}
	}
	return false
}

// wordAt is the word around byte col of text, or col to col.
func (l *language) wordAt(text string, col int) (int, int) {
	start, end := col, col
	for start > 0 {
		r, n := utf8.DecodeLastRuneInString(text[:start])
		if !l.wordChar(r) {
			break
		}
		start -= n
	}
	for end < len(text) {
		r, n := utf8.DecodeRuneInString(text[end:])
		if !l.wordChar(r) {
			break
		}
		end += n
	}
	return start, end
}
