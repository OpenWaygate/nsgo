package driver

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// WrapText lays text out in font wrapped at width, or only at its line
// breaks when width is not positive, as the drawing's text engine breaks
// lines, and returns its lines from the top of a box at (0, 0): each line's
// characters, box, ascender and descender. The last line's bottom is the
// text's height. Without an engine it approximates as TextMetrics does,
// breaking lines at spaces.
func (d *Drawing) WrapText(text string, width float32, font Font) []TextLine {
	font = drawFont(font)
	if text == "" {
		return nil
	}
	if d.text == nil {
		return approxWrap(text, width, font)
	}
	p := d.text.Prepare(&AttributedText{Text: text, Style: TextStyle{Font: font, Color: RGB(0x000000),
		Align: TextAlignStart}})
	defer p.Release()
	limit := Auto
	if width > 0 {
		limit = Points(width)
	}
	fit := p.Measure(limit)
	if width > 0 {
		fit.Width = Points(width)
	}
	l := p.Layout(fit)
	defer l.Release()
	ll, ok := l.(interface{ TextLines() []TextLine })
	if !ok {
		size := Points(font.Size)
		return []TextLine{{Text: text, End: len(text), Bounds: Bounds{Size: fit},
			Ascender: 0.8 * size, Descender: 0.2 * size}}
	}
	lines := slices.Clone(ll.TextLines())
	for i := range lines {
		s, e := min(max0(lines[i].Start), len(text)), min(max0(lines[i].End), len(text))
		lines[i].Text = text[s:max(s, e)]
	}
	return lines
}

func max0(n int) int { return max(n, 0) }

// FillTextBox draws text wrapped at width, as WrapText lays it out, with
// its first line's top at y and each line aligned between x and x+width by
// the text alignment, less the white space ending it; the text baseline
// does not apply. It records one
// FillText for each line.
func (d *Drawing) FillTextBox(text string, x, y, width float32, font Font) *Drawing {
	return d.drawTextBox(DrawFillText, text, x, y, width, font)
}

// StrokeTextBox draws the outline of text wrapped at width with the stroke
// settings, placed as FillTextBox places it.
func (d *Drawing) StrokeTextBox(text string, x, y, width float32, font Font) *Drawing {
	return d.drawTextBox(DrawStrokeText, text, x, y, width, font)
}

func (d *Drawing) drawTextBox(kind DrawKind, text string, x, y, width float32, font Font) *Drawing {
	font = drawFont(font)
	align := d.tracked().st.align
	for _, line := range d.WrapText(text, width, font) {
		s := strings.TrimRightFunc(line.Text, unicode.IsSpace)
		if s == "" {
			continue
		}
		op := DrawOp{Kind: kind, Text: s, X: x + float32(line.Bounds.Origin.X), Font: font, TextAlign: align,
			TextBaseline: BaselineAlphabetic}
		// The line's leading splits above and below its font's extent.
		lead := line.Bounds.Size.Height - line.Ascender - line.Descender
		op.Y = y + float32(line.Bounds.Origin.Y+lead/2+line.Ascender)
		if width > 0 {
			// Engines count the white space ending a wrapped line in its
			// width, which hangs past the box; the text drawn is without it.
			w := d.MeasureText(s, font)
			switch align {
			case TextAlignCenter:
				op.X, op.X1 = x+width/2, -w/2
			case TextAlignEnd, TextAlignRight:
				op.X, op.X1 = x+width, -w
			}
		}
		d.op(op)
	}
	return d
}

// approxWrap breaks text into lines at its line breaks and, when width is
// positive, at the spaces before a word that would pass it, each character
// 0.6 of the font size wide and each line 1.2 of it tall.
func approxWrap(text string, width float32, font Font) []TextLine {
	size := float32(font.Size)
	adv := func(s string) float32 { return 0.6 * size * float32(utf8.RuneCountInString(s)) }
	var lines []TextLine
	add := func(start, end int) {
		y := 1.2 * size * float32(len(lines))
		w := adv(strings.TrimRightFunc(text[start:end], unicode.IsSpace))
		lines = append(lines, TextLine{Text: text[start:end], Start: start, End: end,
			Bounds:   Bounds{Origin: Point{Y: Points(y)}, Size: Size{Width: Points(w), Height: Points(1.2 * size)}},
			Ascender: Points(0.8 * size), Descender: Points(0.4 * size), CapHeight: Points(0.7 * size),
			XHeight: Points(size / 2)})
	}
	start := 0
	for start <= len(text) {
		end := strings.IndexByte(text[start:], '\n')
		next := len(text) + 1
		if end < 0 {
			end = len(text)
		} else {
			end += start
			next = end + 1
		}
		line := start
		for width > 0 && adv(strings.TrimRight(text[line:end], " ")) > width {
			cut := line
			for i := line; i < end; {
				j := strings.IndexByte(text[i:end], ' ')
				if j < 0 {
					break
				}
				j += i
				if cut > line && adv(text[line:j]) > width {
					break
				}
				for j < end && text[j] == ' ' {
					j++
				}
				cut, i = j, j
			}
			if cut == line {
				break
			}
			add(line, cut)
			line = cut
		}
		add(line, min(next, len(text)))
		start = next
	}
	return lines
}
