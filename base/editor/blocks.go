package editor

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"sort"

	"github.com/nsgo-dev/nsgo/core"
)

// blockSpec is a resolved Block decoration: either replacing or hiding lines
// startLine..endLine, or inserted before/after startLine when inserted is
// true.
type blockSpec struct {
	startLine, endLine int
	inserted           bool
	after              bool
	hidden             bool
	deco               *Decoration
}

// blockPosKey identifies a block's line anchor so its measured height can be
// carried across Decoration rebuilds without a 1-frame jump back to e.lh.
type blockPosKey struct {
	startLine, endLine int
	inserted, after    bool
}

// lineMetric is a line's resolved vertical and horizontal metrics when a
// Decoration's LineStyle sets FontSize, LineHeight, FontFamily, FontWeight,
// FontStyle or Color.
type lineMetric struct {
	height    float32
	charW     float32
	font      core.Font
	textStyle core.Style
}

// fontWidthEntry caches the single-column width measured for a custom font.
type fontWidthEntry struct {
	font  core.Font
	width float32
}

// blockPlacement is a visible Block decoration rendered in blockLayer.
type blockPlacement struct {
	deco *Decoration
	row  int
}

// geoChunkRows is the target number of display rows per geometry chunk.
const geoChunkRows = 512

// geoChunk stores row heights for a contiguous slice of display rows. When
// every row in the chunk has defaultH, tops is nil and offsets compute in O(1).
type geoChunk struct {
	count int
	tops  []float32 // nil when uniform; else len == count+1, relative to chunk top
	sum   float32
}

// rowGeo maintains chunked prefix-sum Y coordinates for variable-height rows
// so single-row or local splices update in O(log(N/512) + chunk) instead of O(N).
type rowGeo struct {
	defaultH  float32
	chunks    []geoChunk
	rowStarts []int     // len == len(chunks)+1; rowStarts[len(chunks)] == total rows
	topStarts []float32 // len == len(chunks)+1; topStarts[len(chunks)] == total height
}

func newGeoChunk(heights []float32, defaultH float32) geoChunk {
	uniform := true
	for _, h := range heights {
		if h != defaultH {
			uniform = false
			break
		}
	}
	if uniform {
		return geoChunk{count: len(heights), sum: float32(len(heights)) * defaultH}
	}
	tops := make([]float32, len(heights)+1)
	y := float32(0)
	for i, h := range heights {
		tops[i] = y
		y += h
	}
	tops[len(heights)] = y
	return geoChunk{count: len(heights), tops: tops, sum: y}
}

func buildRowGeo(n int, defaultH float32, heightAt func(int) float32) *rowGeo {
	if n <= 0 {
		return &rowGeo{defaultH: defaultH, rowStarts: []int{0}, topStarts: []float32{0}}
	}
	numChunks := (n + geoChunkRows - 1) / geoChunkRows
	g := &rowGeo{
		defaultH:  defaultH,
		chunks:    make([]geoChunk, 0, numChunks),
		rowStarts: make([]int, numChunks+1),
		topStarts: make([]float32, numChunks+1),
	}
	var hbuf [geoChunkRows]float32
	for start := 0; start < n; start += geoChunkRows {
		end := min(start+geoChunkRows, n)
		cnt := end - start
		for i := range cnt {
			hbuf[i] = heightAt(start + i)
		}
		g.chunks = append(g.chunks, newGeoChunk(hbuf[:cnt], defaultH))
	}
	g.reindex(0)
	return g
}

func (g *rowGeo) reindex(from int) {
	if len(g.rowStarts) != len(g.chunks)+1 {
		g.rowStarts = make([]int, len(g.chunks)+1)
		g.topStarts = make([]float32, len(g.chunks)+1)
		from = 0
	}
	rows := 0
	y := float32(0)
	if from > 0 {
		rows = g.rowStarts[from]
		y = g.topStarts[from]
	}
	for i := from; i < len(g.chunks); i++ {
		g.rowStarts[i] = rows
		g.topStarts[i] = y
		rows += g.chunks[i].count
		y += g.chunks[i].sum
	}
	g.rowStarts[len(g.chunks)] = rows
	g.topStarts[len(g.chunks)] = y
}

func (g *rowGeo) count() int {
	if g == nil || len(g.rowStarts) == 0 {
		return 0
	}
	return g.rowStarts[len(g.chunks)]
}

func (g *rowGeo) totalHeight() float32 {
	if g == nil || len(g.topStarts) == 0 {
		return 0
	}
	return g.topStarts[len(g.chunks)]
}

func (g *rowGeo) chunkOfRow(i int) int {
	return sort.Search(len(g.chunks), func(c int) bool { return g.rowStarts[c+1] > i })
}

func (g *rowGeo) rowTop(i int) float32 {
	if i <= 0 || g == nil {
		return 0
	}
	n := g.count()
	if n == 0 {
		return 0
	}
	if i >= n {
		return g.totalHeight()
	}
	ci := g.chunkOfRow(i)
	ch := &g.chunks[ci]
	off := i - g.rowStarts[ci]
	if ch.tops == nil {
		return g.topStarts[ci] + float32(off)*g.defaultH
	}
	return g.topStarts[ci] + ch.tops[off]
}

func (g *rowGeo) rowHeight(i int) float32 {
	if g == nil || i < 0 || i >= g.count() {
		if g != nil {
			return g.defaultH
		}
		return 0
	}
	ci := g.chunkOfRow(i)
	ch := &g.chunks[ci]
	if ch.tops == nil {
		return g.defaultH
	}
	off := i - g.rowStarts[ci]
	return ch.tops[off+1] - ch.tops[off]
}

func (g *rowGeo) rowAtY(y float32) int {
	n := g.count()
	if n == 0 || y < 0 {
		return -1
	}
	if y >= g.totalHeight() {
		return n
	}
	ci := sort.Search(len(g.chunks), func(c int) bool { return g.topStarts[c+1] > y })
	if ci >= len(g.chunks) {
		return n
	}
	ch := &g.chunks[ci]
	rem := y - g.topStarts[ci]
	if rem < 0 {
		rem = 0
	}
	if ch.tops == nil {
		off := int(rem / g.defaultH)
		if off >= ch.count {
			off = ch.count - 1
		}
		return g.rowStarts[ci] + off
	}
	off := sort.Search(ch.count, func(j int) bool { return ch.tops[j+1] > rem })
	if off >= ch.count {
		off = ch.count - 1
	}
	return g.rowStarts[ci] + off
}

func (g *rowGeo) setHeight(row int, h float32) bool {
	if g == nil || row < 0 || row >= g.count() {
		return false
	}
	ci := g.chunkOfRow(row)
	ch := &g.chunks[ci]
	off := row - g.rowStarts[ci]
	oldH := g.defaultH
	if ch.tops != nil {
		oldH = ch.tops[off+1] - ch.tops[off]
	}
	if oldH == h {
		return false
	}
	if ch.tops == nil {
		ch.tops = make([]float32, ch.count+1)
		y := float32(0)
		for k := range ch.count {
			ch.tops[k] = y
			if k == off {
				y += h
			} else {
				y += g.defaultH
			}
		}
		ch.tops[ch.count] = y
		ch.sum = y
	} else {
		y := ch.tops[off] + h
		prevNext := ch.tops[off+1]
		ch.tops[off+1] = y
		for k := off + 1; k < ch.count; k++ {
			kh := ch.tops[k+1] - prevNext
			prevNext = ch.tops[k+1]
			y += kh
			ch.tops[k+1] = y
		}
		ch.sum = y
	}
	g.reindex(ci)
	return true
}

// splice replaces rows [atRow, atRow+oldCount) with newHeights incrementally.
func (g *rowGeo) splice(atRow, oldCount int, newHeights []float32) bool {
	if g == nil {
		return false
	}
	if oldCount == len(newHeights) {
		same := true
		for k, h := range newHeights {
			if g.rowHeight(atRow+k) != h {
				same = false
				break
			}
		}
		if same {
			return false
		}
		if oldCount == 1 {
			return g.setHeight(atRow, newHeights[0])
		}
	}
	n := g.count()
	if n == 0 || len(g.chunks) == 0 {
		*g = *buildRowGeo(len(newHeights), g.defaultH, func(i int) float32 { return newHeights[i] })
		return true
	}
	firstChunk := g.chunkOfRow(min(atRow, n-1))
	lastChunk := firstChunk
	if oldCount > 0 {
		lastChunk = g.chunkOfRow(min(max(atRow+oldCount-1, atRow), n-1))
	}

	// Fast path: uniform chunk stays uniform with no allocations.
	if firstChunk == lastChunk && g.chunks[firstChunk].tops == nil {
		allDefault := true
		for _, h := range newHeights {
			if h != g.defaultH {
				allDefault = false
				break
			}
		}
		if allDefault {
			nextCount := g.chunks[firstChunk].count - oldCount + len(newHeights)
			if nextCount > 0 && nextCount <= 2*geoChunkRows {
				g.chunks[firstChunk].count = nextCount
				g.chunks[firstChunk].sum = float32(nextCount) * g.defaultH
				g.reindex(firstChunk)
				return true
			}
		}
	}

	baseRow := g.rowStarts[firstChunk]
	endRow := g.rowStarts[lastChunk+1]
	prefix := atRow - baseRow
	suffixStart := atRow + oldCount - baseRow
	totalOld := endRow - baseRow
	totalNew := totalOld - oldCount + len(newHeights)

	var combined []float32
	if totalNew > 0 {
		combined = make([]float32, 0, totalNew)
		appendChunkHeights := func(ci, from, to int) {
			ch := &g.chunks[ci]
			if ch.tops == nil {
				for range to - from {
					combined = append(combined, g.defaultH)
				}
				return
			}
			for k := from; k < to; k++ {
				combined = append(combined, ch.tops[k+1]-ch.tops[k])
			}
		}
		// Copy prefix from firstChunk..lastChunk.
		rem := prefix
		for ci := firstChunk; ci <= lastChunk && rem > 0; ci++ {
			take := min(rem, g.chunks[ci].count)
			appendChunkHeights(ci, 0, take)
			rem -= take
		}
		combined = append(combined, newHeights...)
		// Copy suffix from firstChunk..lastChunk.
		pos := 0
		for ci := firstChunk; ci <= lastChunk; ci++ {
			cnt := g.chunks[ci].count
			if pos+cnt > suffixStart {
				from := max(suffixStart-pos, 0)
				appendChunkHeights(ci, from, cnt)
			}
			pos += cnt
		}
	}

	var replacement []geoChunk
	if len(combined) > 0 {
		parts := (len(combined) + geoChunkRows - 1) / geoChunkRows
		baseSize := len(combined) / parts
		rem := len(combined) % parts
		pos := 0
		replacement = make([]geoChunk, 0, parts)
		for p := range parts {
			sz := baseSize
			if p < rem {
				sz++
			}
			replacement = append(replacement, newGeoChunk(combined[pos:pos+sz], g.defaultH))
			pos += sz
		}
	}
	g.chunks = slices.Replace(g.chunks, firstChunk, lastChunk+1, replacement...)
	g.reindex(firstChunk)
	return true
}

func rowGeoEqual(a, b *rowGeo) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.count() != b.count() || a.totalHeight() != b.totalHeight() {
		return false
	}
	if len(a.chunks) == len(b.chunks) {
		same := true
		for i := range a.chunks {
			ca, cb := &a.chunks[i], &b.chunks[i]
			if ca.count != cb.count || ca.sum != cb.sum || (ca.tops == nil) != (cb.tops == nil) || !slices.Equal(ca.tops, cb.tops) {
				same = false
				break
			}
		}
		if same {
			return true
		}
	}
	for i := range a.count() {
		if a.rowHeight(i) != b.rowHeight(i) {
			return false
		}
	}
	return true
}

// collectBlocks extracts block decorations from e.marks, sorted by line and
// placement (inserted-before, replacing/hidden, inserted-after), keeping the
// first replacing/hidden block when two overlap.
func (e *ed) collectBlocks() []blockSpec {
	var raw []blockSpec
	n := e.st.r().lines()
	for i := range e.marks {
		m := &e.marks[i]
		d := m.deco
		if d == nil || !d.Block || d.Inlay != "" {
			continue
		}
		if d.Replace == nil && !d.Hidden {
			continue
		}
		if m.to.less(m.from) {
			continue
		}
		if m.from == m.to {
			if d.Replace == nil {
				continue
			}
			line := min(max(m.from.line, 0), max(n-1, 0))
			raw = append(raw, blockSpec{
				startLine: line,
				endLine:   line,
				inserted:  true,
				after:     m.after,
				deco:      d,
			})
			continue
		}
		startLine := min(max(m.from.line, 0), max(n-1, 0))
		endLine := min(max(lastLine(m), startLine), max(n-1, 0))
		raw = append(raw, blockSpec{
			startLine: startLine,
			endLine:   endLine,
			hidden:    d.Replace == nil && d.Hidden,
			deco:      d,
		})
	}
	if len(raw) == 0 {
		return nil
	}
	rank := func(b blockSpec) int {
		switch {
		case b.inserted && !b.after:
			return 0
		case !b.inserted:
			return 1
		default:
			return 2
		}
	}
	slices.SortStableFunc(raw, func(a, b blockSpec) int {
		return cmp.Or(
			cmp.Compare(a.startLine, b.startLine),
			cmp.Compare(rank(a), rank(b)),
		)
	})
	out := make([]blockSpec, 0, len(raw))
	coveredUntil := -1
	for _, b := range raw {
		if !b.inserted {
			if b.startLine <= coveredUntil {
				continue // overlaps an earlier replacing/hidden block
			}
			coveredUntil = b.endLine
		}
		out = append(out, b)
	}
	return out
}

// hasLineTextStyle reports whether st overrides any font, height or color
// property of a line's text.
func hasLineTextStyle(st core.Style) bool {
	return st.LineHeight > 0 || st.FontSize > 0 || st.FontFamily != "" ||
		st.FontWeight != 0 || st.FontStyle != 0 || st.Color != 0
}

// lineTextFields returns only the text-styling fields of st, for merging onto
// a line's core.Text without pulling in box backgrounds or borders.
func lineTextFields(st core.Style) core.Style {
	return core.Style{
		Color:      st.Color,
		FontFamily: st.FontFamily,
		FontSize:   st.FontSize,
		FontWeight: st.FontWeight,
		FontStyle:  st.FontStyle,
		LineHeight: st.LineHeight,
	}
}

// hasLineBoxStyle reports whether st has any non-text box style (background,
// border, padding, etc.) that lineRects should draw behind the line.
func hasLineBoxStyle(st core.Style) bool {
	st.Color = 0
	st.FontFamily = ""
	st.FontSize = 0
	st.FontWeight = 0
	st.FontStyle = 0
	st.LineHeight = 0
	return !st.IsZero()
}

// collectLineMetrics extracts per-line text metrics from LineStyle decorations.
// Returns nil when no decoration sets line text/height overrides.
func (e *ed) collectLineMetrics() map[int]lineMetric {
	var raw map[int]core.Style
	n := e.st.r().lines()
	for i := range e.marks {
		m := &e.marks[i]
		d := m.deco
		if d == nil || d.Block || !hasLineTextStyle(d.LineStyle) {
			continue
		}
		if m.to.less(m.from) {
			continue
		}
		fromLine := min(max(m.from.line, 0), max(n-1, 0))
		toLine := min(max(lastLine(m), fromLine), max(n-1, 0))
		tf := lineTextFields(d.LineStyle)
		if raw == nil {
			raw = map[int]core.Style{}
		}
		for l := fromLine; l <= toLine; l++ {
			raw[l] = merge(raw[l], tf)
		}
	}
	if len(raw) == 0 {
		return nil
	}
	out := make(map[int]lineMetric, len(raw))
	for l, st := range raw {
		font := e.font
		if st.FontFamily != "" {
			font.Family = st.FontFamily
		}
		if st.FontSize > 0 {
			font.Size = st.FontSize
		}
		if st.FontWeight != 0 {
			font.Weight = st.FontWeight
		}
		if st.FontStyle == core.FontStyleItalic {
			font.Italic = true
		}
		if len(st.FontAxes) > 0 {
			font.Axes = maps.Clone(st.FontAxes)
		}
		if len(st.FontFeatures) > 0 {
			font.Features = maps.Clone(st.FontFeatures)
		}
		cw := e.charW
		if !font.Equal(e.font) {
			cw = e.measureFontCharW(font)
		}
		h := e.lh
		switch {
		case st.LineHeight > 0:
			h = float32(st.LineHeight)
		case st.FontSize > 0:
			h = max(e.lh*float32(st.FontSize)/float32(e.font.Size), float32(st.FontSize))
		}
		st.LineHeight = core.Points(h)
		out[l] = lineMetric{height: h, charW: cw, font: font, textStyle: st}
	}
	return out
}

// measureFontCharW caches the single-column width for a custom line font.
func (e *ed) measureFontCharW(font core.Font) float32 {
	for _, entry := range e.fontWidths {
		if entry.font.Equal(font) {
			return entry.width
		}
	}
	w := max(e.cx.MeasureText("0000000000", font).Width/10, 1)
	e.fontWidths = append(e.fontWidths, fontWidthEntry{font: font, width: w})
	return w
}

// lineCharW returns the single-column width in points for line.
func (e *ed) lineCharW(line int) float32 {
	if e.lineMetrics != nil {
		if lm, ok := e.lineMetrics[line]; ok {
			return lm.charW
		}
	}
	return e.charW
}

// lineFontSize returns the font size in points for line.
func (e *ed) lineFontSize(line int) core.Points {
	if e.lineMetrics != nil {
		if lm, ok := e.lineMetrics[line]; ok {
			return lm.font.Size
		}
	}
	return e.font.Size
}

// lineTextStyle returns the text style overrides for line, or zero.
func (e *ed) lineTextStyle(line int) core.Style {
	if e.lineMetrics != nil {
		if lm, ok := e.lineMetrics[line]; ok {
			return lm.textStyle
		}
	}
	return core.Style{}
}

// blockRowHeight returns the current height in points of a block widget row.
func (e *ed) blockRowHeight(b *blockSpec) float32 {
	if b.deco != nil && b.deco.Height > 0 {
		return float32(b.deco.Height)
	}
	if e.blockH != nil {
		if h, ok := e.blockH[b.deco]; ok && h > 0 {
			return h
		}
	}
	if e.blockPosH != nil {
		key := blockPosKey{b.startLine, b.endLine, b.inserted, b.after}
		if h, ok := e.blockPosH[key]; ok && h > 0 {
			return h
		}
	}
	return e.lh
}

// syncLayout refreshes block specs, line metrics, display layout (when
// needed) and row prefix-sum geometry. It returns whether display rows or
// row geometry changed.
func (e *ed) syncLayout(forceRelayout bool) bool {
	if !forceRelayout && !e.hasBlocks && !e.hasLineMetrics && len(e.blocks) == 0 && len(e.lineMetrics) == 0 {
		e.inlayCache = nil
		if !e.uniform || e.tops != nil {
			e.uniform = true
			e.tops = nil
			return true
		}
		return false
	}
	return e.syncLayoutImpl(nil, forceRelayout)
}

// syncLayoutAfterEdit refreshes block specs, line metrics and row geometry
// incrementally after text changes, avoiding full O(N) relayout and geometry
// rebuilds whenever possible.
func (e *ed) syncLayoutAfterEdit(changes []change, forceRelayout bool) bool {
	if !forceRelayout && !e.hasBlocks && !e.hasLineMetrics && len(e.blocks) == 0 && len(e.lineMetrics) == 0 {
		e.inlayCache = nil
		e.st.lastRowEdit = rowEdit{}
		if !e.uniform || e.tops != nil {
			e.uniform = true
			e.tops = nil
			return true
		}
		return false
	}
	return e.syncLayoutImpl(changes, forceRelayout)
}

func (e *ed) syncLayoutImpl(changes []change, forceRelayout bool) bool {
	e.inlayCache = nil
	blocks := e.collectBlocks()
	metrics := e.collectLineMetrics()

	// Prune blockH to live block decorations and carry measured heights by
	// position key when decorations are recreated across renders.
	if len(blocks) == 0 {
		e.blockH = nil
		e.blockPosH = nil
	} else {
		nextH := make(map[*Decoration]float32, len(blocks))
		nextPosH := make(map[blockPosKey]float32, len(blocks))
		for _, b := range blocks {
			if b.deco == nil || b.hidden || b.deco.Height > 0 {
				continue
			}
			key := blockPosKey{b.startLine, b.endLine, b.inserted, b.after}
			if e.blockH != nil {
				if h, ok := e.blockH[b.deco]; ok && h > 0 {
					nextH[b.deco] = h
					nextPosH[key] = h
					continue
				}
			}
			if e.blockPosH != nil {
				if h, ok := e.blockPosH[key]; ok && h > 0 {
					nextH[b.deco] = h
					nextPosH[key] = h
				}
			}
		}
		e.blockH = nextH
		e.blockPosH = nextPosH
	}

	var blocksChanged, metricsChanged bool
	if changes != nil {
		// e.st.blocks already received pure line shifts in state.afterEdit.
		blocksChanged = !slices.Equal(e.st.blocks, blocks)
		metricsChanged = !lineMetricsShiftedCleanly(e.lineMetrics, metrics, changes)
	} else {
		blocksChanged = !slices.Equal(e.blocks, blocks)
		metricsChanged = !mapsEqualLineMetric(e.lineMetrics, metrics)
	}
	e.blocks = blocks
	e.lineMetrics = metrics
	e.st.blocks = blocks

	if len(metrics) > 0 && e.p.SoftWrap {
		avail := float32(e.viewport.GetUntracked().Width) - e.gutterWidth() - 2*pad
		e.st.lineWrap = func(line int) int {
			return max(int(avail/e.lineCharW(line)), 8)
		}
	} else {
		e.st.lineWrap = nil
	}

	if forceRelayout || blocksChanged || (metricsChanged && e.p.SoftWrap) {
		e.st.relayout()
	}

	re := e.st.lastRowEdit
	e.st.lastRowEdit = rowEdit{}

	var geoChanged bool
	if changes != nil && !forceRelayout && !blocksChanged && !metricsChanged && !re.full && !e.uniform && e.tops != nil && e.hasVariableHeight() {
		if re.empty() {
			geoChanged = false
		} else {
			var hbuf [16]float32
			newH := hbuf[:0]
			if re.newCount > len(hbuf) {
				newH = make([]float32, 0, re.newCount)
			}
			r := e.st.r()
			for i := range re.newCount {
				newH = append(newH, e.dispRowHeight(re.atRow+i, r))
			}
			geoChanged = e.tops.splice(re.atRow, re.oldCount, newH)
			if e.tops.count() != e.st.disp.count() {
				geoChanged = e.rebuildGeometry() || geoChanged
			}
		}
	} else {
		geoChanged = e.rebuildGeometry()
	}

	if metricsChanged {
		e.measure()
	}
	return blocksChanged || metricsChanged || geoChanged
}

func lineMetricsShiftedCleanly(oldM, newM map[int]lineMetric, changes []change) bool {
	if len(oldM) == 0 && len(newM) == 0 {
		return true
	}
	if len(changes) != 1 {
		return mapsEqualLineMetric(oldM, newM)
	}
	c := changes[0]
	lineDelta := c.newEnd.line - c.oldEnd.line
	if lineDelta == 0 {
		return mapsEqualLineMetric(oldM, newM)
	}
	if len(oldM) != len(newM) {
		return false
	}
	for k, va := range oldM {
		nk := k
		switch {
		case k < c.from.line:
		case k > c.oldEnd.line:
			nk = k + lineDelta
		default:
			// Line inside edited range: must keep exact same metric at k.
		}
		vb, ok := newM[nk]
		if !ok || va.height != vb.height || va.charW != vb.charW || !va.font.Equal(vb.font) ||
			va.textStyle.Color != vb.textStyle.Color || va.textStyle.FontStyle != vb.textStyle.FontStyle {
			return false
		}
	}
	return true
}

func (e *ed) hasVariableHeight() bool {
	if len(e.blocks) > 0 {
		return true
	}
	for _, lm := range e.lineMetrics {
		if lm.height != e.lh {
			return true
		}
	}
	return false
}

func (e *ed) dispRowHeight(row int, r *rope) float32 {
	d := e.st.disp.row(row, r)
	switch {
	case d.block != nil:
		return e.blockRowHeight(d.block)
	case e.lineMetrics != nil:
		if lm, ok := e.lineMetrics[d.line]; ok {
			return lm.height
		}
	}
	return e.lh
}

func mapsEqualLineMetric(a, b map[int]lineMetric) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va.height != vb.height || va.charW != vb.charW || !va.font.Equal(vb.font) ||
			va.textStyle.Color != vb.textStyle.Color || va.textStyle.FontStyle != vb.textStyle.FontStyle {
			return false
		}
	}
	return true
}

// rebuildGeometry updates uniform/tops from e.st.disp, e.blocks and
// e.lineMetrics. Returns true if uniform or tops changed.
func (e *ed) rebuildGeometry() bool {
	if !e.hasVariableHeight() {
		changed := !e.uniform || e.tops != nil
		e.uniform = true
		e.tops = nil
		return changed
	}
	n := e.st.disp.count()
	oldUniform := e.uniform
	oldTops := e.tops
	e.uniform = false
	r := e.st.r()
	next := buildRowGeo(n, e.lh, func(i int) float32 {
		return e.dispRowHeight(i, r)
	})
	e.tops = next
	return oldUniform || !rowGeoEqual(oldTops, next)
}

// rowTop returns the Y offset of display row i in the rows' box.
func (e *ed) rowTop(i int) float32 {
	if i <= 0 {
		return 0
	}
	if e.uniform {
		return float32(i) * e.lh
	}
	return e.tops.rowTop(i)
}

// rowHeight returns the height in points of display row i.
func (e *ed) rowHeight(i int) float32 {
	if e.uniform {
		return e.lh
	}
	if e.tops == nil || i < 0 || i >= e.tops.count() {
		return e.lh
	}
	return e.tops.rowHeight(i)
}

// totalRowsHeight returns the sum of all display rows' heights.
func (e *ed) totalRowsHeight() float32 {
	if e.uniform {
		return float32(e.st.disp.count()) * e.lh
	}
	return e.tops.totalHeight()
}

// rowAtY returns the display row containing y: -1 when y < 0 or there are no
// rows, and disp.count() when y >= totalRowsHeight().
func (e *ed) rowAtY(y float32) int {
	n := e.st.disp.count()
	if n == 0 || y < 0 {
		return -1
	}
	if e.uniform {
		row := int(y / e.lh)
		return min(row, n)
	}
	return e.tops.rowAtY(y)
}

func (e *ed) findBlockRow(bs blockSpec) int {
	n := e.st.disp.count()
	if n == 0 {
		return -1
	}
	r := e.st.r()
	base := e.st.disp.lineRow(bs.startLine)
	lo := max(base-8, 0)
	hi := min(base+16, n)
	for row := lo; row < hi; row++ {
		if d := e.st.disp.row(row, r); d.block != nil && d.block.deco == bs.deco {
			return row
		}
	}
	return -1
}

// rowAtYClamped returns the display row at y, clamped to [0, disp.count()].
func (e *ed) rowAtYClamped(y float32) int {
	n := e.st.disp.count()
	if n == 0 || y <= 0 {
		return 0
	}
	r := e.rowAtY(y)
	if r < 0 {
		return 0
	}
	return min(r, n)
}

// pageStep returns the row delta for MovePageUp/Down from row, moving by
// roughly one viewport height (always at least 1 row in dir).
func (e *ed) pageStep(row, dir int) int {
	n := e.st.disp.count()
	if n == 0 {
		return 0
	}
	vpH := max(float32(e.viewport.GetUntracked().Height)-e.lh, e.lh)
	if e.uniform {
		return dir * max(int(vpH/e.lh), 1)
	}
	targetY := e.rowTop(row) + float32(dir)*vpH
	target := e.rowAtY(targetY)
	if dir < 0 {
		if target < 0 {
			target = 0
		}
		if target >= row {
			target = max(row-1, 0)
		}
	} else {
		if target >= n {
			target = n - 1
		}
		if target <= row {
			target = min(row+1, n-1)
		}
	}
	return target - row
}

// blockList returns the visible Block widget rows in the active window.
func (e *ed) blockList() []blockPlacement {
	e.textRev.Get()
	e.marksRev.Get()
	if len(e.blocks) == 0 {
		return nil
	}
	s, end := e.windowRows()
	r := e.st.r()
	var out []blockPlacement
	for row := s; row < end; row++ {
		d := e.st.disp.row(row, r)
		if d.block != nil && d.block.deco != nil && d.block.deco.Replace != nil {
			out = append(out, blockPlacement{deco: d.block.deco, row: row})
		}
	}
	return out
}

// blockLayer renders visible Block decorations in the rows' box, keyed by
// *Decoration so unchanged widgets stay mounted as rows shift.
func (e *ed) blockLayer() core.Node {
	list := core.NewMemoFunc(e.cx, e.blockList, slices.Equal[[]blockPlacement])
	return core.Each(list.Get, func(b blockPlacement) *Decoration { return b.deco }, func(cx *core.Scope, item func() blockPlacement, _ func() int) core.Node {
		deco := item().deco
		return core.View{
			Class: joinClasses(deco.LineClass, deco.Class),
			StyleFunc: func() core.Style {
				e.textRev.Get()
				e.marksRev.Get()
				b := item()
				st := core.Style{
					Position: core.Absolute,
					Left:     core.Pt(0),
					Right:    core.Pt(0),
					Top:      core.Pt(core.Points(e.rowTop(b.row))),
					Cursor:   core.CursorDefault,
				}
				if deco.Height > 0 {
					st.Height = core.Pt(deco.Height)
					st.Overflow = core.Hidden
				}
				return merge(st, deco.LineStyle, deco.Style)
			},
			OnLayout: func(bounds core.Bounds) {
				if deco.Height > 0 {
					return
				}
				h := float32(bounds.Size.Height)
				if h <= 0 {
					return
				}
				prev := float32(0)
				if e.blockH != nil {
					prev = e.blockH[deco]
				}
				if math.Abs(float64(h-prev)) <= 0.5 {
					return
				}
				if e.blockH == nil {
					e.blockH = map[*Decoration]float32{}
				}
				e.blockH[deco] = h
				if e.blockPosH == nil {
					e.blockPosH = map[blockPosKey]float32{}
				}
				var found *blockSpec
				for i := range e.blocks {
					if e.blocks[i].deco == deco {
						bs := e.blocks[i]
						found = &bs
						e.blockPosH[blockPosKey{bs.startLine, bs.endLine, bs.inserted, bs.after}] = h
						break
					}
				}
				changed := false
				if found != nil && !e.uniform && e.tops != nil {
					if row := e.findBlockRow(*found); row >= 0 {
						changed = e.tops.setHeight(row, h)
					} else {
						changed = e.rebuildGeometry()
					}
				} else {
					changed = e.rebuildGeometry()
				}
				if changed {
					e.textRev.Update(inc)
				}
			},
			Children: []core.Node{deco.Replace},
		}
	})
}
