package textview

import (
	"reflect"
	"slices"
	"strings"
)

// incrementalStep is the target byte size per step when advancing through a
// long document in parts so parsing stays linear in document length.
const incrementalStep = 32 * 1024

// sharedBlock wraps an immutable parsed Block so settled blocks keep the same
// pointer across streaming updates and TextView rows compare them in O(1).
type sharedBlock struct {
	block Block
}

func (a *sharedBlock) equal(b *sharedBlock) bool {
	return a == b || (a != nil && b != nil && reflect.DeepEqual(a.block, b.block))
}

type parsedDoc struct {
	blocks    []*sharedBlock
	footnotes []Footnote
}

func (d parsedDoc) document() Document {
	var blocks []Block
	if len(d.blocks) > 0 {
		blocks = make([]Block, len(d.blocks))
		for i, b := range d.blocks {
			blocks[i] = b.block
		}
	}
	return Document{Blocks: blocks, Footnotes: slices.Clone(d.footnotes)}
}

func parsedFromDocument(doc Document) parsedDoc {
	blocks := make([]*sharedBlock, len(doc.Blocks))
	for i, b := range doc.Blocks {
		blocks[i] = &sharedBlock{block: b}
	}
	return parsedDoc{blocks: blocks, footnotes: doc.Footnotes}
}

// MarkdownStream parses a Markdown document incrementally as its text grows or
// changes, such as a streaming AI reply an app transforms before passing the
// Document to TextView. Each Update takes the full current Markdown source and
// returns the same Document that ParseWith produces for it, re-parsing only the
// blocks that can still change.
//
// The zero value is a ready stream with default Options and no extensions.
type MarkdownStream struct {
	opts Options
	ext  []Extension
	inc  incrementalParser
}

// NewMarkdownStream returns a MarkdownStream configured with opts and
// extensions.
func NewMarkdownStream(opts Options, extensions ...Extension) *MarkdownStream {
	return &MarkdownStream{
		opts: opts,
		ext:  slices.Clone(extensions),
	}
}

// Update parses source incrementally and returns the Document for the whole
// text. The returned Document's slices are independent of the stream's cache,
// so callers may modify them freely.
func (s *MarkdownStream) Update(source string) Document {
	return s.inc.parse(source, s.opts, s.ext).document()
}

// Reset clears the stream's cached parse state so the next Update parses from
// scratch.
func (s *MarkdownStream) Reset() {
	s.inc.clear()
}

// incrementalParser holds the reusable parse state shared by MarkdownStream and
// TextView.
type incrementalParser struct {
	hasCfg bool
	opts   Options
	ext    []Extension
	text   string
	prefix parsePrefix
	edit   *editState
}

func (inc *incrementalParser) clear() {
	*inc = incrementalParser{}
}

func (inc *incrementalParser) parse(source string, opts Options, ext []Extension) parsedDoc {
	return inc.parseInSteps(source, opts, ext, incrementalStep)
}

func (inc *incrementalParser) parseInSteps(source string, opts Options, ext []Extension, step int) parsedDoc {
	edit := inc.edit
	inc.edit = nil

	if !canIncremental(opts, ext) {
		inc.clear()
		return parsedFromDocument(parseWhole(source, opts, ext))
	}

	text := normalizeNewlines(source)
	sameCfg := inc.hasCfg && inc.opts == opts && sameExtensions(inc.ext, ext)

	// A document previously parsed whole because it contains link or footnote
	// definitions: re-parse only the changed top-level region around edits or
	// appends.
	if sameCfg && edit != nil {
		if parsed, next, ok := edit.apply(text, opts, ext); ok {
			inc.text = text
			inc.prefix = parsePrefix{whole: true}
			inc.edit = next
			return parsed
		}
	}

	grew := sameCfg && strings.HasPrefix(text, inc.text)
	read := 0
	if grew {
		read = len(inc.text)
	} else {
		inc.hasCfg = true
		inc.opts = opts
		inc.ext = slices.Clone(ext)
		inc.prefix = parsePrefix{}
	}
	inc.text = text

	if inc.prefix.whole {
		inc.prefix = parsePrefix{}
	}

	inc.prefix.advance(text, opts, ext, read, step)
	if parsed, ok := inc.prefix.read(text, opts, ext); ok {
		inc.edit = inc.prefix.edit
		inc.prefix.edit = nil
		return parsed
	}
	return parsedFromDocument(parseWhole(text, opts, ext))
}

func canIncremental(o Options, ext []Extension) bool {
	if o.MDX {
		return false
	}
	for _, e := range ext {
		if e.Container != "" {
			return false
		}
	}
	return true
}

func sameExtensions(a, b []Extension) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name ||
			a[i].Language != b[i].Language ||
			a[i].Container != b[i].Container ||
			a[i].Tag != b[i].Tag {
			return false
		}
		if (a[i].Pattern == nil) != (b[i].Pattern == nil) {
			return false
		}
		if a[i].Pattern != nil && a[i].Pattern.String() != b[i].Pattern.String() {
			return false
		}
	}
	return true
}

type blankMap struct {
	srcAt int
	outAt int
}

// parsePrefix holds the finalized prefix of an append-only Markdown document
// plus optional strict single-block checkpoints for a growing fenced code block
// or pipe table at the tail.
type parsePrefix struct {
	end        int
	blocks     []*sharedBlock
	slugs      slugs
	whole      bool
	edit       *editState
	code       *codePrefix
	codeFailed bool
	table      *tablePrefix
}

func (pf *parsePrefix) read(text string, opts Options, ext []Extension) (parsedDoc, bool) {
	openBlocks, wholeDoc, ok := pf.settle(text, opts, ext, true)
	if !ok {
		return parsedDoc{}, false
	}
	if wholeDoc != nil {
		return *wholeDoc, true
	}
	blocks := make([]*sharedBlock, 0, len(pf.blocks)+len(openBlocks))
	blocks = append(blocks, pf.blocks...)
	for _, b := range openBlocks {
		blocks = append(blocks, &sharedBlock{block: b})
	}
	return parsedDoc{blocks: blocks}, true
}

// advance moves the boundary across a long text past read in steps of roughly
// step bytes so a large initial document or big pasted chunk stays linear.
func (pf *parsePrefix) advance(text string, opts Options, ext []Extension, read, step int) {
	cut := max(read, pf.end)
	if len(text)-cut <= 2*step || mayDefine(text[pf.end:]) {
		return
	}
	to := cut + step
	probed := false
	for !pf.whole {
		next, ok := afterBlank(text, to)
		if !ok && !probed {
			probed = true
			next, ok = blockProbe(text, cut, to)
		}
		if !ok || len(text)-next < step {
			return
		}
		cut = next
		prevEnd := pf.end
		_, wholeDoc, settled := pf.settle(text[:cut], opts, ext, false)
		if !settled || wholeDoc != nil {
			return
		}
		if pf.end > prevEnd {
			to = cut + step
		} else {
			to = pf.end + 2*(cut-pf.end)
		}
	}
}

func (pf *parsePrefix) settle(text string, opts Options, ext []Extension, open bool) (openBlocks []Block, wholeDoc *parsedDoc, ok bool) {
	tail := text[pf.end:]
	first := pf.end == 0

	// Fast path for a strict open fenced code block checkpointed at the tail:
	// when the document only grew by appending, tail[:len(pf.code.source)] is
	// unchanged, and inside an open fence neither mayDefine nor rewriteTeX
	// applies, while streaming repair only holds back a partial closing fence
	// on the last line.
	if pf.code != nil && !pf.code.closed && !(first && opts.Frontmatter) {
		if blk, ok := pf.code.appendFast(tail, opts.Streaming); ok {
			if open {
				return []Block{blk}, nil, true
			}
			return nil, nil, true
		}
	}

	// If a line in the tail looks like a link/footnote definition, skip the
	// tail parse and parse whole from the start.
	if !first && mayDefine(tail) {
		*pf = parsePrefix{}
		return pf.settle(text, opts, ext, open)
	}

	var blanks []int
	repaired := tail
	repairClean := true
	if opts.Streaming {
		var repOK bool
		repaired, repOK = repairTail(tail, func(at int) { blanks = append(blanks, at) })
		if !repOK {
			return nil, nil, false
		}
		repairClean = repaired == tail
	} else {
		scanBlanks(tail, func(at int) { blanks = append(blanks, at) })
	}

	unchanged := commonPrefixLen(tail, repaired)

	// Handle frontmatter only at document start.
	var front *Custom
	frontOff := 0
	frontPending := false
	rawRest := tail
	repairedRest := repaired
	if first && opts.Frontmatter {
		if yaml, rest, closedLine, found := frontmatterClosed(repaired); found {
			front = &Custom{Name: "frontmatter", Text: yaml}
			frontOff = len(repaired) - len(rest)
			repairedRest = rest
			if !closedLine {
				frontPending = true
			} else if frontOff <= len(tail) {
				rawRest = tail[frontOff:]
				unchanged = max(0, unchanged-frontOff)
				filtered := blanks[:0]
				for _, b := range blanks {
					if b >= frontOff {
						filtered = append(filtered, b-frontOff)
					}
				}
				blanks = filtered
			} else {
				frontPending = true
			}
		} else if strings.HasPrefix(tail, "---") {
			frontPending = true
		}
	}

	var written []blankMap
	source := repairedRest
	if !opts.NoMath {
		source = rewriteTeXBlanks(repairedRest, func(srcAt, outAt int) {
			written = append(written, blankMap{srcAt: srcAt, outAt: outAt})
		})
	} else {
		written = make([]blankMap, len(blanks))
		for i, b := range blanks {
			written[i] = blankMap{srcAt: b, outAt: b}
		}
	}

	// Repair may have turned text into a definition.
	if !first && source != tail && mayDefine(source) {
		*pf = parsePrefix{}
		return pf.settle(text, opts, ext, open)
	}

	// Fast checkpoints for a strict top-level fenced code block or strict GFM
	// pipe table occupying the entire tail (when no frontmatter is attached to
	// this tail).
	if front == nil && !frontPending {
		if pf.code != nil {
			cached := pf.code
			pf.code = nil
			if blk, ok := cached.append(source); ok {
				pf.code = cached
				if open {
					return []Block{blk}, nil, true
				}
				return nil, nil, true
			}
			if len(source) >= len(cached.source) && source[:len(cached.source)] == string(cached.source) && repairClean {
				pf.codeFailed = true
			}
		}
		if !pf.codeFailed {
			blk, cache, status := parseCodePrefix(source, opts, ext)
			switch status {
			case codePrefixBlock:
				pf.code = cache
				if open {
					return []Block{blk}, nil, true
				}
				return nil, nil, true
			case codePrefixMixed:
				if repairClean {
					pf.codeFailed = true
				}
			}
		}
		if pf.table != nil {
			cached := pf.table
			pf.table = nil
			if tbl, ok := cached.append(source, opts, ext); ok {
				pf.table = cached
				if open {
					return []Block{tbl}, nil, true
				}
				return nil, nil, true
			}
		}
		if open {
			if tbl, cache, ok := parseTablePrefix(source, opts, ext); ok {
				pf.table = cache
				return []Block{tbl}, nil, true
			}
		}
	}

	p := newMDParser(opts, ext)
	lines, lineStarts, lineEnds := splitLinesWithOffsets(source)
	rawBlocks := p.parseBlockLines(lines)

	if p.hasDef {
		// Definitions anywhere affect the whole document (link refs and
		// footnote numbering).
		if !first {
			*pf = parsePrefix{}
			return nil, nil, false
		}
		pf.whole = true
		if !open {
			empty := parsedDoc{}
			return nil, &empty, true
		}
		if front == nil && !p.nestedDef && !hasHTMLBlock(rawBlocks) {
			if parsed, edit, ok := readEditState(p, source, rawBlocks, lineStarts, lineEnds); ok {
				pf.edit = edit
				return nil, &parsed, true
			}
		}
		var doc Document
		doc.Blocks = p.renderBlocks(rawBlocks)
		doc.Footnotes = p.renderFootnotes()
		if front != nil {
			doc.Blocks = append([]Block{*front}, doc.Blocks...)
		}
		parsed := parsedFromDocument(doc)
		return nil, &parsed, true
	}

	at, count := 0, 0
	if !frontPending {
		at, count = findBoundary(rawRest, source, unchanged, blanks, written, rawBlocks, lineStarts, lineEnds, opts.NoHTML, ext)
	}

	p.slugs = pf.slugs.clone()
	var done []Block
	if count > 0 {
		if front != nil {
			done = append(done, *front)
		}
		done = append(done, p.renderBlocks(rawBlocks[:count])...)
		pf.slugs = p.slugs.clone()
	}

	var after []Block
	if open {
		if count == 0 && front != nil {
			after = append(after, *front)
		}
		after = append(after, p.renderBlocks(rawBlocks[count:])...)
		if len(after) == 1 && front == nil {
			if tbl, ok := after[0].(Table); ok && count < len(rawBlocks) {
				toOff := lineStarts[rawBlocks[count].startLine]
				if cache, ok := tablePrefixFromRead(source[toOff:], tbl); ok {
					pf.table = cache
				}
			}
		}
	}

	if at > 0 {
		pf.codeFailed = false
		pf.end += frontOff + at
		for _, b := range done {
			pf.blocks = append(pf.blocks, &sharedBlock{block: b})
		}
	}
	return after, nil, true
}

func findBoundary(
	rawTail, source string,
	unchanged int,
	blanks []int,
	written []blankMap,
	rawBlocks []mdBlock,
	lineStarts, lineEnds []int,
	noHTML bool,
	ext []Extension,
) (at, count int) {
	if len(blanks) == 0 || len(rawBlocks) < 2 {
		return 0, 0
	}
	safe := safeHTMLSplits(rawBlocks, noHTML, ext)
	for _, cand := range slices.Backward(blanks) {
		if cand <= 0 || cand >= len(rawTail) {
			continue
		}
		nl := strings.IndexByte(rawTail[cand:], '\n')
		if nl < 0 {
			continue
		}
		if isBlankLine(rawTail[cand : cand+nl]) {
			continue
		}
		if cand+nl+1 > unchanged {
			continue
		}
		to, ok := lookupWritten(written, cand)
		if !ok || to <= 0 || to >= len(source) {
			continue
		}
		// Binary search for the first block starting at or after byte offset to.
		idx, _ := slices.BinarySearchFunc(rawBlocks, to, func(b mdBlock, target int) int {
			start := lineStarts[b.startLine]
			if start < target {
				return -1
			}
			if start > target {
				return 1
			}
			return 0
		})
		if idx <= 0 || idx >= len(rawBlocks) || !safe[idx] {
			continue
		}
		if lineStarts[rawBlocks[idx].startLine] != to {
			continue
		}
		prev := rawBlocks[idx-1]
		if prev.endLine <= 0 || prev.endLine > len(lineEnds) {
			continue
		}
		prevEndOff := lineEnds[prev.endLine-1]
		if prevEndOff >= to {
			continue
		}
		// Require at least one blank line between prev and block idx.
		if !hasBlankLineBetween(source[prevEndOff:to]) {
			continue
		}
		return cand, idx
	}
	return 0, 0
}

func lookupWritten(written []blankMap, srcAt int) (int, bool) {
	i, ok := slices.BinarySearchFunc(written, srcAt, func(m blankMap, target int) int {
		if m.srcAt < target {
			return -1
		}
		if m.srcAt > target {
			return 1
		}
		return 0
	})
	if !ok {
		return 0, false
	}
	return written[i].outAt, true
}

func hasBlankLineBetween(gap string) bool {
	// gap starts at the '\n' ending prev's last line (or end of prev).
	_, rest, ok := strings.Cut(gap, "\n")
	if !ok {
		return false
	}
	for len(rest) > 0 {
		end := strings.IndexByte(rest, '\n')
		var line string
		if end < 0 {
			line = rest
			rest = ""
		} else {
			line = rest[:end]
			rest = rest[end+1:]
		}
		if isBlankLine(line) {
			return true
		}
	}
	return false
}

// safeHTMLSplits reports for each split index k in 0..len(blocks) whether
// rendering blocks[:k] independently from blocks[k:] preserves HTML pairing
// and leaves no unclosed HTML element in blocks[:k] waiting for a future tag.
func safeHTMLSplits(blocks []mdBlock, noHTML bool, ext []Extension) []bool {
	safe := make([]bool, len(blocks)+1)
	if noHTML {
		for i := range safe {
			safe[i] = true
		}
		return safe
	}
	safe[0] = true
	for i := 0; i < len(blocks); {
		b := blocks[i]
		if b.kind == mdKindHTML {
			if name, ok := unclosedElement(b.text); ok {
				depth := 0
				closeIdx := -1
				for j := i + 1; j < len(blocks); j++ {
					if blocks[j].kind != mdKindHTML {
						continue
					}
					s := blocks[j].text
					if inner, ok := unclosedElement(s); ok && strings.EqualFold(inner, name) {
						depth++
					} else if isClosingTag(s, name) {
						if depth == 0 {
							closeIdx = j
							break
						}
						depth--
					}
				}
				if closeIdx < 0 {
					// If this tag can pair with a later closing tag, stop here.
					if htmlTagPairs(b.text, name, ext) {
						return safe
					}
					i++
					safe[i] = true
					continue
				}
				if htmlTagPairs(b.text, name, ext) {
					i = closeIdx + 1
					safe[i] = true
					continue
				}
			}
		}
		i++
		safe[i] = true
	}
	return safe
}

func htmlTagPairs(openSource, name string, ext []Extension) bool {
	elems := htmlBlocks(openSource+"\n</"+name+">", ext)
	if len(elems) == 0 {
		return false
	}
	switch elems[len(elems)-1].(type) {
	case Details, Blockquote, Custom:
		return true
	}
	return false
}

func hasHTMLBlock(blocks []mdBlock) bool {
	for _, b := range blocks {
		if b.kind == mdKindHTML {
			return true
		}
	}
	return false
}

func commonPrefixLen(a, b string) int {
	if a == b {
		return len(a)
	}
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

func splitLinesWithOffsets(s string) (lines []string, starts, ends []int) {
	if s == "" {
		return nil, nil, nil
	}
	trimmed := strings.TrimSuffix(s, "\n")
	n := strings.Count(trimmed, "\n") + 1
	lines = make([]string, 0, n)
	starts = make([]int, 0, n)
	ends = make([]int, 0, n)
	at := 0
	for {
		nl := strings.IndexByte(trimmed[at:], '\n')
		if nl < 0 {
			lines = append(lines, trimmed[at:])
			starts = append(starts, at)
			ends = append(ends, len(trimmed))
			break
		}
		lines = append(lines, trimmed[at:at+nl])
		starts = append(starts, at)
		ends = append(ends, at+nl)
		at += nl + 1
	}
	return lines, starts, ends
}

// --- Strict fenced code block incremental checkpoint ---

type codePrefixStatus uint8

const (
	codePrefixNoFence codePrefixStatus = iota
	codePrefixBlock
	codePrefixMixed
)

// codePrefix checkpoints a strict top-level fenced code block at the end of a
// streaming document: the opening fence is parsed once by mdParser (preserving
// info/meta unescaping, math conversion and language extensions), while
// newline-terminated content lines are appended incrementally.
type codePrefix struct {
	source    []byte
	tmpl      Block
	marker    byte
	fenceLen  int
	indent    int
	closed    bool
	content   []byte
	contentS  string
	contentOk bool
}

func parseCodePrefix(source string, opts Options, ext []Extension) (Block, *codePrefix, codePrefixStatus) {
	if source == "" {
		return nil, nil, codePrefixNoFence
	}
	end := strings.IndexByte(source, '\n')
	ended := end >= 0
	if !ended {
		end = len(source)
	}
	line := source[:end]
	cols, off := leadingColumns(line)
	if cols >= 4 {
		return nil, nil, codePrefixNoFence
	}
	ch, fenceLen, _, ok := parseFencedCodeOpen(line[off:])
	if !ok {
		return nil, nil, codePrefixNoFence
	}
	tmpl, ok := parseFenceOpenBlock(line, ch, fenceLen, opts, ext)
	if !ok {
		if ended {
			return nil, nil, codePrefixMixed
		}
		return nil, nil, codePrefixNoFence
	}
	if !ended {
		blk, ok := withCodeContent(tmpl, "")
		if !ok {
			return nil, nil, codePrefixNoFence
		}
		return blk, nil, codePrefixBlock
	}
	next := end + 1
	cache := &codePrefix{
		source:   []byte(source[:next]),
		tmpl:     tmpl,
		marker:   ch,
		fenceLen: fenceLen,
		indent:   cols,
	}
	blk, ok := cache.append(source)
	if !ok {
		return nil, nil, codePrefixMixed
	}
	return blk, cache, codePrefixBlock
}

func parseFenceOpenBlock(openLine string, ch byte, fenceLen int, opts Options, ext []Extension) (Block, bool) {
	fragment := openLine + "\n" + strings.Repeat(string(ch), fenceLen)
	p := newMDParser(opts, ext)
	raw := p.parseBlockLines(splitLines(fragment))
	if len(raw) != 1 || raw[0].kind != mdKindFencedCode {
		return nil, false
	}
	blocks := p.renderBlocks(raw)
	if len(blocks) != 1 {
		return nil, false
	}
	return blocks[0], true
}

// appendFast updates an open fenced code checkpoint directly from the raw tail
// on append-only growth, avoiding O(N) rescans of earlier code lines in
// mayDefine, repairTail, and rewriteTeX.
func (c *codePrefix) appendFast(tail string, streaming bool) (Block, bool) {
	if c.closed || len(tail) < len(c.source) {
		return nil, false
	}
	suffix := tail[len(c.source):]
	// If streaming and the last unterminated line is a partial closing fence
	// (` `` ` for ` ``` `), hold it back just like RepairStreaming's lastHold.
	if streaming && len(suffix) > 0 && suffix[len(suffix)-1] != '\n' {
		lastStart := strings.LastIndexByte(suffix, '\n') + 1
		// Check whether an earlier line in suffix already closed the fence.
		closedBefore := false
		for at := 0; at < lastStart; {
			nl := strings.IndexByte(suffix[at:lastStart], '\n')
			if isFencedCodeClose(suffix[at:at+nl], c.marker, c.fenceLen) {
				closedBefore = true
				break
			}
			at += nl + 1
		}
		if !closedBefore && closerTyped(stripContainers(suffix[lastStart:]), c.marker, c.fenceLen) {
			// Fall back when the held line would trim trailing whitespace from
			// an earlier line or reach empty content.
			kept := suffix[:lastStart]
			if kept == "" || strings.TrimRight(kept, " \t\n") != strings.TrimSuffix(kept, "\n") {
				return nil, false
			}
			suffix = kept
		}
	}
	return c.appendSuffix(suffix)
}

func (c *codePrefix) append(source string) (Block, bool) {
	if len(source) < len(c.source) || source[:len(c.source)] != string(c.source) {
		return nil, false
	}
	return c.appendSuffix(source[len(c.source):])
}

func (c *codePrefix) appendSuffix(suffix string) (Block, bool) {
	// Verify before mutating that no non-blank line appears after a closing fence.
	scanClosed := c.closed
	for at := 0; at < len(suffix); {
		nl := strings.IndexByte(suffix[at:], '\n')
		var line string
		if nl < 0 {
			line = suffix[at:]
			at = len(suffix)
		} else {
			line = suffix[at : at+nl]
			at += nl + 1
		}
		if scanClosed {
			if !isBlankLine(line) {
				return nil, false
			}
		} else if isFencedCodeClose(line, c.marker, c.fenceLen) {
			scanClosed = true
		}
	}

	var partial []byte
	hasPartial := false
	closed := c.closed
	commitEnd := 0
	contentGrew := false
	for at := 0; at < len(suffix); {
		nl := strings.IndexByte(suffix[at:], '\n')
		ended := nl >= 0
		var line string
		var next int
		if !ended {
			line = suffix[at:]
			next = len(suffix)
		} else {
			line = suffix[at : at+nl]
			next = at + nl + 1
		}
		if closed {
			if !isBlankLine(line) {
				return nil, false
			}
			if ended {
				commitEnd = next
				c.closed = true
			}
		} else if isFencedCodeClose(line, c.marker, c.fenceLen) {
			closed = true
			if ended {
				commitEnd = next
				c.closed = true
			}
		} else {
			body := stripColumns(line, c.indent)
			if ended {
				c.content = append(c.content, body...)
				c.content = append(c.content, '\n')
				contentGrew = true
				commitEnd = next
			} else {
				hasPartial = true
				partial = append(partial, body...)
			}
		}
		at = next
	}
	if commitEnd > 0 {
		c.source = append(c.source, suffix[:commitEnd]...)
	}
	if contentGrew {
		c.contentOk = false
	}

	var text string
	switch {
	case hasPartial:
		if len(partial) == 0 {
			text = string(c.content)
		} else {
			buf := make([]byte, len(c.content)+len(partial))
			copy(buf, c.content)
			copy(buf[len(c.content):], partial)
			text = string(buf)
		}
	case len(c.content) > 0:
		if !c.contentOk {
			// Trim the single final '\n' to match strings.Join(body, "\n").
			c.contentS = string(c.content[:len(c.content)-1])
			c.contentOk = true
		}
		text = c.contentS
	default:
		text = ""
	}
	return withCodeContent(c.tmpl, text)
}

func withCodeContent(tmpl Block, content string) (Block, bool) {
	switch b := tmpl.(type) {
	case CodeBlock:
		b.Code = content
		return b, true
	case Math:
		b.TeX = content
		return b, true
	case Custom:
		b.Text = content
		return b, true
	}
	return nil, false
}

// --- Strict GFM pipe table incremental checkpoint ---

// tablePrefix checkpoints a strict top-level unindented GFM pipe table at the
// end of a streaming document: header, alignments and all newline-terminated
// body rows starting with '|' are cached, and only newly appended rows are
// parsed on each update.
type tablePrefix struct {
	source    string
	headerEnd int
	align     []ColumnAlign
	head      []TableCell
	rows      [][]TableCell
}

func parseTablePrefix(source string, opts Options, ext []Extension) (Table, *tablePrefix, bool) {
	headerEnd, rowCount, ok := strictTableShape(source, true)
	if !ok {
		return Table{}, nil, false
	}
	nl1 := strings.IndexByte(source, '\n')
	headLine := source[:nl1]
	ruleLine := source[nl1+1 : headerEnd-1]
	align, ok := parseTableDelimiter(ruleLine)
	if !ok {
		return Table{}, nil, false
	}
	rawHead := splitTableRow(headLine)
	if len(rawHead) != len(align) {
		return Table{}, nil, false
	}
	p := newMDParser(opts, ext)
	head := make([]TableCell, len(rawHead))
	for i, c := range rawHead {
		head[i] = TableCell{Content: p.parseInlineText(c)}
	}
	body := source[headerEnd:]
	rows, complete, completeBytes := parseTableRows(p, body, len(align))
	if len(rows) != rowCount {
		return Table{}, nil, false
	}
	cache := &tablePrefix{
		source:    source[:headerEnd+completeBytes],
		headerEnd: headerEnd,
		align:     align,
		head:      head,
		rows:      slices.Clone(rows[:complete]),
	}
	tbl := Table{
		Align: slices.Clone(align),
		Head:  slices.Clone(head),
		Rows:  rows,
	}
	return tbl, cache, true
}

func tablePrefixFromRead(source string, tbl Table) (*tablePrefix, bool) {
	headerEnd, rowCount, ok := strictTableShape(source, false)
	if !ok || rowCount != len(tbl.Rows) {
		return nil, false
	}
	body := source[headerEnd:]
	complete, completeBytes := countCompleteLines(body)
	return &tablePrefix{
		source:    source[:headerEnd+completeBytes],
		headerEnd: headerEnd,
		align:     slices.Clone(tbl.Align),
		head:      slices.Clone(tbl.Head),
		rows:      slices.Clone(tbl.Rows[:complete]),
	}, true
}

func (tp *tablePrefix) append(source string, opts Options, ext []Extension) (Table, bool) {
	suffix, ok := strings.CutPrefix(source, tp.source)
	if !ok {
		return Table{}, false
	}
	// Every remaining line must start with '|' (strict table body row).
	for at := 0; at < len(suffix); {
		nl := strings.IndexByte(suffix[at:], '\n')
		var line string
		if nl < 0 {
			line = suffix[at:]
			at = len(suffix)
		} else {
			line = suffix[at : at+nl]
			at += nl + 1
		}
		if !strings.HasPrefix(line, "|") {
			return Table{}, false
		}
	}
	p := newMDParser(opts, ext)
	parsedRows, complete, completeBytes := parseTableRows(p, suffix, len(tp.align))
	if complete > 0 {
		tp.rows = append(tp.rows, parsedRows[:complete]...)
		tp.source += suffix[:completeBytes]
	}
	var outRows [][]TableCell
	if total := len(tp.rows) + len(parsedRows) - complete; total > 0 {
		outRows = make([][]TableCell, total)
		copy(outRows, tp.rows)
		copy(outRows[len(tp.rows):], parsedRows[complete:])
	}
	return Table{
		Align: slices.Clone(tp.align),
		Head:  slices.Clone(tp.head),
		Rows:  outRows,
	}, true
}

func strictTableShape(source string, requireRulePipe bool) (headerEnd, rowCount int, ok bool) {
	nl1 := strings.IndexByte(source, '\n')
	if nl1 < 0 {
		return 0, 0, false
	}
	head := source[:nl1]
	if !strings.HasPrefix(head, "|") {
		return 0, 0, false
	}
	rest := source[nl1+1:]
	nl2 := strings.IndexByte(rest, '\n')
	if nl2 < 0 {
		return 0, 0, false
	}
	rule := rest[:nl2]
	if requireRulePipe && !strings.HasPrefix(rule, "|") {
		return 0, 0, false
	}
	if !strings.Contains(rule, "-") || strings.Trim(strings.TrimSpace(rule), "|-: \t") != "" {
		return 0, 0, false
	}
	headerEnd = nl1 + 1 + nl2 + 1
	body := source[headerEnd:]
	for at := 0; at < len(body); {
		nl := strings.IndexByte(body[at:], '\n')
		var line string
		if nl < 0 {
			line = body[at:]
			at = len(body)
		} else {
			line = body[at : at+nl]
			at += nl + 1
		}
		if !strings.HasPrefix(line, "|") {
			return 0, 0, false
		}
		rowCount++
	}
	return headerEnd, rowCount, true
}

func parseTableRows(p *mdParser, body string, cols int) (rows [][]TableCell, complete, completeBytes int) {
	for at := 0; at < len(body); {
		nl := strings.IndexByte(body[at:], '\n')
		ended := nl >= 0
		var line string
		var next int
		if !ended {
			line = body[at:]
			next = len(body)
		} else {
			line = body[at : at+nl]
			next = at + nl + 1
		}
		rawCells := splitTableRow(line)
		for len(rawCells) < cols {
			rawCells = append(rawCells, "")
		}
		if len(rawCells) > cols {
			rawCells = rawCells[:cols]
		}
		cells := make([]TableCell, cols)
		for i, c := range rawCells {
			cells[i] = TableCell{Content: p.parseInlineText(c)}
		}
		rows = append(rows, cells)
		if ended {
			complete++
			completeBytes = next
		}
		at = next
	}
	return rows, complete, completeBytes
}

func countCompleteLines(s string) (count, bytes int) {
	for at := 0; at < len(s); {
		nl := strings.IndexByte(s[at:], '\n')
		if nl < 0 {
			break
		}
		count++
		at += nl + 1
		bytes = at
	}
	return count, bytes
}

// --- Incremental edit/append state for documents with definitions ---

type editSpan struct {
	startOff    int
	endOff      int
	blockEnd    int
	headingEnd  int
	noteEnd     int
	isParagraph bool
	isDef       bool
}

// editState records top-level block spans for a document containing link
// reference or footnote definitions so subsequent edits or appends re-parse
// only the changed region with the document's definitions attached.
type editState struct {
	source        string
	spans         []editSpan
	blocks        []*sharedBlock
	footnotes     []Footnote
	definitions   string
	defCount      int
	headings      []string
	notes         []string
	fnOrder       []string
	notedHeadings bool
}

func readEditState(p *mdParser, source string, rawBlocks []mdBlock, lineStarts, lineEnds []int) (parsedDoc, *editState, bool) {
	if len(p.topDefs) == 0 {
		return parsedDoc{}, nil, false
	}

	type topItem struct {
		startLine int
		endLine   int
		blockIdx  int // -1 for definition
	}
	items := make([]topItem, 0, len(rawBlocks)+len(p.topDefs))
	for i, b := range rawBlocks {
		items = append(items, topItem{startLine: b.startLine, endLine: b.endLine, blockIdx: i})
	}
	for _, d := range p.topDefs {
		items = append(items, topItem{startLine: d.startLine, endLine: d.endLine, blockIdx: -1})
	}
	slices.SortFunc(items, func(a, b topItem) int {
		if a.startLine < b.startLine {
			return -1
		}
		if a.startLine > b.startLine {
			return 1
		}
		return 0
	})

	var defs strings.Builder
	var headings, notes []string
	p.traceHeadings = &headings
	p.traceNotes = &notes

	var blocks []*sharedBlock
	spans := make([]editSpan, 0, len(items))
	for _, it := range items {
		if it.startLine < 0 || it.endLine <= it.startLine || it.endLine > len(lineEnds) {
			return parsedDoc{}, nil, false
		}
		startOff := lineStarts[it.startLine]
		endOff := lineEnds[it.endLine-1]
		if it.blockIdx < 0 {
			defs.WriteString(source[startOff:endOff])
			defs.WriteString("\n\n")
		} else {
			rendered := p.renderBlocks(rawBlocks[it.blockIdx : it.blockIdx+1])
			for _, b := range rendered {
				blocks = append(blocks, &sharedBlock{block: b})
			}
		}
		spans = append(spans, editSpan{
			startOff:    startOff,
			endOff:      endOff,
			blockEnd:    len(blocks),
			headingEnd:  len(headings),
			noteEnd:     len(notes),
			isParagraph: it.blockIdx >= 0 && rawBlocks[it.blockIdx].kind == mdKindParagraph,
			isDef:       it.blockIdx < 0,
		})
	}

	fnOrder := slices.Clone(p.fnOrder)
	var fnHeadings []string
	p.traceHeadings = &fnHeadings
	p.traceNotes = nil
	footnotes := p.renderFootnotes()

	edit := &editState{
		source:        source,
		spans:         spans,
		blocks:        blocks,
		footnotes:     footnotes,
		definitions:   defs.String(),
		defCount:      len(p.topDefs),
		headings:      headings,
		notes:         notes,
		fnOrder:       fnOrder,
		notedHeadings: len(fnHeadings) > 0,
	}
	return parsedDoc{blocks: slices.Clone(blocks), footnotes: footnotes}, edit, true
}

func (e *editState) apply(text string, opts Options, ext []Extension) (parsedDoc, *editState, bool) {
	if e.definitions == "" {
		return parsedDoc{}, nil, false
	}
	prepared := text
	if opts.Streaming {
		prepared = RepairStreaming(prepared)
	}
	if opts.Frontmatter {
		if _, _, ok := frontmatter(prepared); ok || strings.HasPrefix(prepared, "---") {
			return parsedDoc{}, nil, false
		}
	}
	if !opts.NoMath {
		prepared = rewriteTeX(prepared)
	}

	old := e.source
	if prepared == old {
		return parsedDoc{blocks: slices.Clone(e.blocks), footnotes: e.footnotes}, e, true
	}

	before := commonPrefixLen(old, prepared)
	common := min(len(old), len(prepared))
	after := 0
	for after < common-before && old[len(old)-1-after] == prepared[len(prepared)-1-after] {
		after++
	}
	changed := len(old) - after

	spans := e.spans
	starts := func(i int) bool {
		if i == 0 {
			return true
		}
		return spans[i-1].isParagraph && hasBlankLineBetween(old[spans[i-1].endOff:spans[i].startOff])
	}

	first := 0
	for first < len(spans) && spans[first].startOff <= before {
		first++
	}
	if first > 0 {
		first--
	}
	for first > 0 && !starts(first) {
		first--
	}

	last := 0
	for last < len(spans) && spans[last].startOff < changed {
		last++
	}
	last = max(last, first)
	for last < len(spans) && !starts(last) {
		last++
	}

	at := 0
	if first > 0 {
		at = spans[first].startOff
	}
	oldEnd, newEnd := len(old), len(prepared)
	if last < len(spans) {
		oldEnd = spans[last].startOff
		newEnd = oldEnd + len(prepared) - len(old)
	}
	if oldEnd < changed || newEnd < at || newEnd > len(prepared) {
		return parsedDoc{}, nil, false
	}
	for i := first; i < last; i++ {
		if spans[i].isDef {
			return parsedDoc{}, nil, false
		}
	}

	var regionBuf strings.Builder
	regionBody := prepared[at:newEnd]
	regionBuf.Grow(len(regionBody) + 2 + len(e.definitions))
	regionBuf.WriteString(regionBody)
	if last == len(spans) && !strings.HasSuffix(regionBody, "\n\n") {
		if strings.HasSuffix(regionBody, "\n") {
			regionBuf.WriteByte('\n')
		} else {
			regionBuf.WriteString("\n\n")
		}
	}
	definedAt := regionBuf.Len()
	regionBuf.WriteString(e.definitions)
	region := regionBuf.String()

	p := newMDParser(opts, ext)
	lines, lineStarts, lineEnds := splitLinesWithOffsets(region)
	rawBlocks := p.parseBlockLines(lines)
	if p.nestedDef || len(p.topDefs) != e.defCount {
		return parsedDoc{}, nil, false
	}
	for _, d := range p.topDefs {
		if d.startLine >= len(lineStarts) || lineStarts[d.startLine] < definedAt {
			return parsedDoc{}, nil, false
		}
	}
	insideCount := 0
	for _, b := range rawBlocks {
		if b.startLine >= len(lineStarts) {
			return parsedDoc{}, nil, false
		}
		if lineStarts[b.startLine] >= definedAt {
			break
		}
		if b.kind == mdKindHTML || b.endLine <= 0 || b.endLine > len(lineEnds) || lineEnds[b.endLine-1] > definedAt {
			return parsedDoc{}, nil, false
		}
		insideCount++
	}
	if insideCount != len(rawBlocks) {
		// Definitions section parsed into non-definition blocks.
		return parsedDoc{}, nil, false
	}
	inside := rawBlocks[:insideCount]
	if last < len(spans) {
		if len(inside) == 0 || inside[len(inside)-1].kind != mdKindParagraph {
			return parsedDoc{}, nil, false
		}
		endOff := lineEnds[inside[len(inside)-1].endLine-1]
		if !hasBlankLineBetween(region[endOff:definedAt]) {
			return parsedDoc{}, nil, false
		}
	}

	keptBlocks := 0
	keptHeadings := 0
	keptNotes := 0
	if first > 0 {
		keptBlocks = spans[first-1].blockEnd
		keptHeadings = spans[first-1].headingEnd
		keptNotes = spans[first-1].noteEnd
	}
	endBlocks := 0
	endHeadings := 0
	endNotes := 0
	if last > 0 {
		endBlocks = spans[last-1].blockEnd
		endHeadings = spans[last-1].headingEnd
		endNotes = spans[last-1].noteEnd
	}

	for _, h := range e.headings[:keptHeadings] {
		p.slugs.slug(h)
	}
	for i, id := range e.fnOrder {
		p.fnOrder = append(p.fnOrder, id)
		p.fnIndex[id] = i + 1
	}

	var tracedHeadings, tracedNotes []string
	p.traceHeadings = &tracedHeadings
	p.traceNotes = &tracedNotes

	var readBlocks []*sharedBlock
	regionSpans := make([]editSpan, 0, len(inside))
	for i, b := range inside {
		rendered := p.renderBlocks(inside[i : i+1])
		for _, blk := range rendered {
			readBlocks = append(readBlocks, &sharedBlock{block: blk})
		}
		regionSpans = append(regionSpans, editSpan{
			startOff:    at + lineStarts[b.startLine],
			endOff:      at + lineEnds[b.endLine-1],
			blockEnd:    keptBlocks + len(readBlocks),
			headingEnd:  keptHeadings + len(tracedHeadings),
			noteEnd:     keptNotes + len(tracedNotes),
			isParagraph: b.kind == mdKindParagraph,
		})
	}

	// Appending at the end may introduce new headings unless footnotes contain
	// headings (which are slugged after all document blocks).
	allowNewHeadings := last == len(spans) && !e.notedHeadings
	if (!allowNewHeadings && !slices.Equal(tracedHeadings, e.headings[keptHeadings:endHeadings])) ||
		!slices.Equal(tracedNotes, e.notes[keptNotes:endNotes]) {
		return parsedDoc{}, nil, false
	}

	delta := len(prepared) - len(old)
	blockDelta := len(readBlocks) - (endBlocks - keptBlocks)

	nextBlocks := make([]*sharedBlock, 0, len(e.blocks)+blockDelta)
	nextBlocks = append(nextBlocks, e.blocks[:keptBlocks]...)
	nextBlocks = append(nextBlocks, readBlocks...)
	nextBlocks = append(nextBlocks, e.blocks[endBlocks:]...)

	nextSpans := make([]editSpan, 0, first+len(regionSpans)+len(spans)-last)
	nextSpans = append(nextSpans, spans[:first]...)
	nextSpans = append(nextSpans, regionSpans...)
	for _, s := range spans[last:] {
		s.startOff += delta
		s.endOff += delta
		s.blockEnd += blockDelta
		nextSpans = append(nextSpans, s)
	}

	nextHeadings := e.headings
	if allowNewHeadings {
		nextHeadings = make([]string, 0, keptHeadings+len(tracedHeadings))
		nextHeadings = append(nextHeadings, e.headings[:keptHeadings]...)
		nextHeadings = append(nextHeadings, tracedHeadings...)
	}

	nextEdit := &editState{
		source:        prepared,
		spans:         nextSpans,
		blocks:        nextBlocks,
		footnotes:     e.footnotes,
		definitions:   e.definitions,
		defCount:      e.defCount,
		headings:      nextHeadings,
		notes:         e.notes,
		fnOrder:       e.fnOrder,
		notedHeadings: e.notedHeadings,
	}
	return parsedDoc{blocks: slices.Clone(nextBlocks), footnotes: e.footnotes}, nextEdit, true
}

// --- Probes and definition pre-filter ---

// mayDefine reports whether source contains a line outside fenced code blocks
// that looks like a link reference definition (`[label]: url`) or footnote
// definition (`[^label]: ...`). This is a conservative pre-filter that avoids
// a wasted tail parse; the parser's own hasDef check remains authoritative.
func mayDefine(source string) bool {
	var fence byte
	var fenceLen int
	afterBlockEnd := true
	for start := 0; start < len(source); {
		nl := strings.IndexByte(source[start:], '\n')
		var line string
		var next int
		if nl < 0 {
			line = source[start:]
			next = len(source)
		} else {
			line = source[start : start+nl]
			next = start + nl + 1
		}
		if fence != 0 {
			if isFencedCodeClose(line, fence, fenceLen) {
				fence = 0
				afterBlockEnd = true
			}
			start = next
			continue
		}
		if isBlankLine(line) {
			afterBlockEnd = true
			start = next
			continue
		}
		cols, off := leadingColumns(line)
		if cols < 4 {
			rest := line[off:]
			if ch, n, _, ok := parseFencedCodeOpen(rest); ok {
				fence, fenceLen = ch, n
				afterBlockEnd = false
				start = next
				continue
			}
			// Footnote definitions can interrupt paragraphs.
			if strings.HasPrefix(rest, "[^") && strings.Contains(rest[2:], "]:") {
				return true
			}
			// Link reference definitions start a block (or appear inside a
			// blockquote/list item).
			stripped := stripContainers(line)
			if strings.HasPrefix(stripped, "[^") && strings.Contains(stripped[2:], "]:") {
				return true
			}
			if (afterBlockEnd || len(stripped) != len(rest)) && strings.HasPrefix(stripped, "[") && !strings.HasPrefix(stripped, "[^") {
				if closeIdx := findUnescapedByte(stripped, ']', 1); closeIdx > 1 && closeIdx+1 < len(stripped) && stripped[closeIdx+1] == ':' {
					return true
				}
			}
			if _, _, ok := parseATXHeading(rest); ok || isThematicBreak(rest) {
				afterBlockEnd = true
				start = next
				continue
			}
		}
		afterBlockEnd = false
		start = next
	}
	return false
}

// afterBlank returns the end of the first non-blank complete line following a
// blank line at or after from in text.
func afterBlank(text string, from int) (int, bool) {
	at := min(from, len(text))
	if at > 0 && text[at-1] != '\n' {
		nl := strings.IndexByte(text[at:], '\n')
		if nl < 0 {
			return 0, false
		}
		at += nl + 1
	}
	sawBlank := false
	for at < len(text) {
		nl := strings.IndexByte(text[at:], '\n')
		if nl < 0 {
			return 0, false
		}
		line := text[at : at+nl]
		next := at + nl + 1
		if isBlankLine(line) {
			sawBlank = true
		} else if sawBlank {
			return next, true
		}
		at = next
	}
	return 0, false
}

// blockProbe scans [from, before) in order for the start of a strict top-level
// pipe table or fenced code block that runs to before, returning the end of its
// opening line so advance can checkpoint it.
func blockProbe(text string, from, before int) (int, bool) {
	at := min(from, len(text))
	if at > 0 && text[at-1] != '\n' {
		nl := strings.IndexByte(text[at:], '\n')
		if nl < 0 {
			return 0, false
		}
		at += nl + 1
	}
	limit := min(before, len(text))
	var fence byte
	var fenceLen int
	fenceEnd := -1
	sawBlank := at == 0
	for at < limit {
		nl := strings.IndexByte(text[at:], '\n')
		if nl < 0 {
			break
		}
		line := text[at : at+nl]
		next := at + nl + 1
		if fence != 0 {
			if isFencedCodeClose(line, fence, fenceLen) {
				fence = 0
				fenceEnd = -1
			}
			sawBlank = false
			at = next
			continue
		}
		if isBlankLine(line) {
			sawBlank = true
			at = next
			continue
		}
		cols, off := leadingColumns(line)
		if cols < 4 {
			if ch, n, _, ok := parseFencedCodeOpen(line[off:]); ok {
				fence, fenceLen = ch, n
				if sawBlank {
					fenceEnd = next
				}
				sawBlank = false
				at = next
				continue
			}
			if sawBlank && strings.HasPrefix(line, "|") && tableReaches(text, at, limit) {
				// Return end of the header line (already settled after blank).
				return next, true
			}
		}
		sawBlank = false
		at = next
	}
	if fence != 0 && fenceEnd > 0 {
		return fenceEnd, true
	}
	return 0, false
}

func tableReaches(text string, at, before int) bool {
	nl1 := strings.IndexByte(text[at:], '\n')
	if nl1 < 0 || at+nl1+1 >= before {
		return false
	}
	pos := at + nl1 + 1
	nl2 := strings.IndexByte(text[pos:], '\n')
	if nl2 < 0 {
		return false
	}
	rule := text[pos : pos+nl2]
	if !strings.HasPrefix(rule, "|") || !strings.Contains(rule, "-") || strings.Trim(strings.TrimSpace(rule), "|-: \t") != "" {
		return false
	}
	pos += nl2 + 1
	rows := 0
	for pos < before {
		nl := strings.IndexByte(text[pos:], '\n')
		var line string
		if nl < 0 {
			line = text[pos:]
			pos = len(text)
		} else {
			line = text[pos : pos+nl]
			pos += nl + 1
		}
		if !strings.HasPrefix(line, "|") {
			return false
		}
		rows++
	}
	return rows > 0
}
