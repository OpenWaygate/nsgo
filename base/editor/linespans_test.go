package editor

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/nsgotest"
)

func TestVisitLineMarksMatchesLinearScan(t *testing.T) {
	const lines = 200
	var b strings.Builder
	for i := range lines {
		fmt.Fprintf(&b, "line %03d alpha beta gamma delta\n", i)
	}
	ref := &Ref{}
	var setDecos func([]Decoration)
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		decos := core.NewSignalFunc(cx, []Decoration(nil), func(a, b []Decoration) bool { return false })
		setDecos = decos.Set
		return Editor{
			Ref:          ref,
			DefaultValue: b.String(),
			Decorations:  decos.Get,
			Style:        core.Style{Width: core.Pt(400), Height: core.Pt(200)},
		}
	})
	app.Settle()

	e := ref.e
	checkAllLines := func(ctx string) {
		t.Helper()
		n := e.st.r().lines()
		for line := range n {
			var want []*Decoration
			for i := range e.marks {
				m := &e.marks[i]
				if m.from.line > line {
					break
				}
				if m.to.line < line {
					continue
				}
				want = append(want, m.deco)
			}
			var got []*Decoration
			e.visitLineMarks(line, func(m *mark) {
				got = append(got, m.deco)
			})
			if !slices.Equal(got, want) {
				t.Fatalf("%s: line %d visited %d marks, want %d (order/membership mismatch)", ctx, line, len(got), len(want))
			}
		}
	}

	// Build a tricky mix of single-line marks, multi-line marks (small and
	// document-wide), marks ending at col 0, ties at the same Start, and an
	// inverted range.
	rng := rand.New(rand.NewPCG(4097, 1))
	decos := []Decoration{
		// Document-wide multi-line mark.
		{Range: Range{Start: Position{0, 0}, End: Position{lines - 1, 5}}, Style: core.Style{Color: core.RGB(0x111111)}},
		// Multi-line mark ending at col 0 of line 15.
		{Range: Range{Start: Position{10, 2}, End: Position{15, 0}}, Style: core.Style{Color: core.RGB(0x222222)}},
		// Ties at line 10 col 2: single-line, multi-line, single-line.
		{Range: Range{Start: Position{10, 2}, End: Position{10, 8}}, Style: core.Style{FontWeight: core.FontWeightBold}},
		{Range: Range{Start: Position{10, 2}, End: Position{12, 4}}, Style: core.Style{FontStyle: core.FontStyleItalic}},
		{Range: Range{Start: Position{10, 2}, End: Position{10, 12}}, Style: core.Style{TextDecoration: core.TextDecorationUnderline}},
		// Inverted range (must be skipped by both linear scan and visitLineMarks).
		{Range: Range{Start: Position{20, 5}, End: Position{18, 2}}, Style: core.Style{Color: core.RGB(0x333333)}},
		// Single-line mark that an edit will split across lines.
		{Range: Range{Start: Position{50, 0}, End: Position{50, 15}}, Style: core.Style{Color: core.RGB(0x444444)}},
		// Multi-line mark that an edit will collapse into a single line.
		{Range: Range{Start: Position{60, 0}, End: Position{61, 6}}, Style: core.Style{Color: core.RGB(0x555555)}},
	}
	for range 300 {
		l := rng.IntN(lines)
		c0 := rng.IntN(10)
		c1 := c0 + 1 + rng.IntN(10)
		if rng.IntN(8) == 0 {
			endL := min(l+1+rng.IntN(12), lines-1)
			decos = append(decos, Decoration{
				Range: Range{Start: Position{l, c0}, End: Position{endL, rng.IntN(10)}},
				Style: core.Style{Color: core.RGB(0x666666)},
			})
		} else {
			decos = append(decos, Decoration{
				Range: Range{Start: Position{l, c0}, End: Position{l, c1}},
				Style: core.Style{Color: core.RGB(0x777777)},
			})
		}
	}
	setDecos(decos)
	app.Settle()
	checkAllLines("initial")

	// Split the single-line mark on line 50 into a multi-line mark.
	ref.SetSelections([]Selection{{Anchor: Position{50, 6}, Head: Position{50, 6}}})
	ref.Insert("\n")
	app.Settle()
	checkAllLines("after splitting single-line mark")

	// Collapse the multi-line mark (now on lines 61..62) into a single line.
	ref.Edit([]Edit{{Range: Range{Start: Position{61, len(ref.Line(61))}, End: Position{62, 0}}, Text: ""}})
	app.Settle()
	checkAllLines("after collapsing multi-line mark")

	// Insert multiple newlines at the top of the document, shifting every mark.
	ref.SetSelections([]Selection{{Anchor: Position{0, 0}, Head: Position{0, 0}}})
	ref.Insert("a\nb\nc\n")
	app.Settle()
	checkAllLines("after shifting all marks")
}

func TestSetMarksContiguousStorageLowAllocs(t *testing.T) {
	const lines = 4000
	var b strings.Builder
	for i := range lines {
		fmt.Fprintf(&b, "func fn%04d() int { return %d }\n", i, i)
	}
	ref := &Ref{}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return Editor{
			Ref:            ref,
			DefaultValue:   b.String(),
			NoHighlighting: true,
			Style:          core.Style{Width: core.Pt(400), Height: core.Pt(200)},
		}
	})
	app.Settle()
	e := ref.e

	makeDecos := func(n int) []Decoration {
		out := make([]Decoration, n)
		for i := range out {
			out[i] = Decoration{
				Range: Range{Start: Position{i, 0}, End: Position{i, 4}},
				Style: core.Style{Color: core.RGB(0x8250df)},
			}
		}
		return out
	}
	makeDiags := func(n int) []Diagnostic {
		out := make([]Diagnostic, n)
		for i := range out {
			out[i] = Diagnostic{
				Range:    Range{Start: Position{i * 2, 5}, End: Position{i * 2, 11}},
				Severity: SeverityWarning,
				Message:  "warn",
			}
		}
		return out
	}

	decosSmall := makeDecos(200)
	diagsSmall := makeDiags(100)
	decosLarge := makeDecos(lines)
	diagsLarge := makeDiags(400)

	// Verify all Decoration and Diagnostic pointers live in single contiguous backing slices.
	e.setMarks(diagsLarge, decosLarge)
	var minDeco, maxDeco, minDiag, maxDiag uintptr
	var firstDeco *Decoration
	for i := range e.marks {
		if d := e.marks[i].deco; d != nil {
			if firstDeco == nil {
				firstDeco = d
			}
			p := uintptr(unsafe.Pointer(d))
			if minDeco == 0 || p < minDeco {
				minDeco = p
			}
			maxDeco = max(maxDeco, p)
		}
		if d := e.marks[i].diag; d != nil {
			p := uintptr(unsafe.Pointer(d))
			if minDiag == 0 || p < minDiag {
				minDiag = p
			}
			maxDiag = max(maxDiag, p)
		}
	}
	wantDecoSpan := uintptr(len(decosLarge)-1) * unsafe.Sizeof(Decoration{})
	if maxDeco-minDeco != wantDecoSpan {
		t.Fatalf("decoration pointers not contiguous: span=%d, want %d", maxDeco-minDeco, wantDecoSpan)
	}
	wantDiagSpan := uintptr(len(diagsLarge)-1) * unsafe.Sizeof(Diagnostic{})
	if maxDiag-minDiag != wantDiagSpan {
		t.Fatalf("diagnostic pointers not contiguous: span=%d, want %d", maxDiag-minDiag, wantDiagSpan)
	}

	// Second call must allocate a fresh contiguous backing slice so keyed views
	// never alias pointers across setMarks updates.
	e.setMarks(diagsLarge, decosLarge)
	var secondDeco *Decoration
	for i := range e.marks {
		if e.marks[i].deco != nil {
			secondDeco = e.marks[i].deco
			break
		}
	}
	if firstDeco == nil || secondDeco == nil || firstDeco == secondDeco {
		t.Fatalf("expected distinct backing pointers across setMarks calls: %p vs %p", firstDeco, secondDeco)
	}

	// Scaling marks 20x (220 -> 4,400) must add O(1) allocations, NOT O(M).
	// Warm up e.marks capacity first so slice growth is excluded.
	e.setMarks(diagsLarge, decosLarge)
	allocsSmall := testing.AllocsPerRun(5, func() {
		e.setMarks(diagsSmall, decosSmall)
	})
	allocsLarge := testing.AllocsPerRun(5, func() {
		e.setMarks(diagsLarge, decosLarge)
	})
	if diff := allocsLarge - allocsSmall; diff > 10 {
		t.Fatalf("allocations scaled with mark count: small(220)=%.1f large(4400)=%.1f diff=%.1f, want <= 10",
			allocsSmall, allocsLarge, diff)
	}
}

func TestRowSpansBinarySearchOnManyMarks(t *testing.T) {
	const lines = 10_000
	var b strings.Builder
	for i := range lines {
		fmt.Fprintf(&b, "func f%05d() int { return %d }\n", i, i)
	}
	ref := &Ref{}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return Editor{
			Ref:            ref,
			DefaultValue:   b.String(),
			NoHighlighting: true,
			Style:          core.Style{Width: core.Pt(400), Height: core.Pt(200)},
		}
	})
	app.Settle()
	e := ref.e

	kwColor := core.RGB(0xaa22cc)
	numColor := core.RGB(0x118833)
	decos := make([]Decoration, 0, lines*2+2)
	// Long multi-line italic decoration spanning lines 4995..5005.
	decos = append(decos, Decoration{
		Range: Range{Start: Position{4995, 0}, End: Position{5005, 0}},
		Style: core.Style{FontStyle: core.FontStyleItalic},
	})
	for i := range lines {
		decos = append(decos,
			Decoration{
				Range: Range{Start: Position{i, 0}, End: Position{i, 4}},
				Style: core.Style{Color: kwColor, FontWeight: core.FontWeightBold},
			},
			Decoration{
				Range: Range{Start: Position{i, 14}, End: Position{i, 17}},
				Style: core.Style{Color: numColor},
			},
		)
	}
	e.setMarks(nil, decos)

	// Line 5000 should carry BOTH the multi-line italic decoration and its own
	// single-line decorations.
	spans := e.rowSpans(5000)
	var sawFunc, sawInt bool
	for _, sp := range spans {
		switch sp.Content {
		case "func":
			sawFunc = true
			if sp.Style.Color != kwColor || sp.Style.FontWeight != core.FontWeightBold || sp.Style.FontStyle != core.FontStyleItalic {
				t.Fatalf("line 5000 'func' style = %+v", sp.Style)
			}
		case "int":
			sawInt = true
			if sp.Style.Color != numColor || sp.Style.FontStyle != core.FontStyleItalic {
				t.Fatalf("line 5000 'int' style = %+v", sp.Style)
			}
		}
	}
	if !sawFunc || !sawInt {
		t.Fatalf("line 5000 spans missing expected runs: %+v", spans)
	}

	// Line 5005 is the exclusive col-0 boundary of the multi-line mark: it must
	// NOT get italic, while still getting its own single-line decorations.
	spans5005 := e.rowSpans(5005)
	for _, sp := range spans5005 {
		if sp.Content == "func" {
			if sp.Style.Color != kwColor || sp.Style.FontStyle != 0 {
				t.Fatalf("line 5005 'func' style = %+v, want non-italic kwColor", sp.Style)
			}
		}
	}
}

func TestLineSpansSynchronousCustomStylesAndMerging(t *testing.T) {
	kwColor := core.RGB(0xff55aa)
	bgColor := core.RGBA(0x334455, 0.3)
	decoColor := core.RGB(0x00cc88)
	diagColor := core.RGB(0xff2222)

	ref := &Ref{}
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return Editor{
			Ref:            ref,
			Language:       "go",
			NoHighlighting: true,
			DefaultValue:   "func hello()\t// 😀 note\nsecond line",
			LineSpans: func(line int, text string) []StyledSpan {
				if line != 0 {
					return nil
				}
				return []StyledSpan{
					// Out-of-bounds negative start and inverted/empty spans must be handled safely.
					{Start: -10, End: 4, Style: core.Style{Color: kwColor, FontWeight: core.FontWeightBold}},
					{Start: 8, End: 5, Style: core.Style{Color: core.RGB(0x999999)}},
					{Start: 5, End: 5, Style: core.Style{Color: core.RGB(0x999999)}},
					// Overlapping spans: later span merges underline over italic.
					{Start: 5, End: 10, Style: core.Style{FontStyle: core.FontStyleItalic}, Class: "tok-fn"},
					{Start: 7, End: 10, Style: core.Style{TextDecoration: core.TextDecorationUnderline, Background: bgColor}, Class: "tok-hi"},
					// Span past end of line (clamped to len(text)) covering tab and UTF-8 emoji.
					{Start: 12, End: len(text) + 50, Style: core.Style{FontStyle: core.FontStyleItalic, Color: core.RGB(0x888888)}},
				}
			},
			Decorations: func() []Decoration {
				return []Decoration{{
					// Decoration overrides color on "lo" (UTF-16 cols 8..10) while preserving LineSpans' italic/underline.
					Range: Range{Start: Position{0, 8}, End: Position{0, 10}},
					Style: core.Style{Color: decoColor},
					Class: "deco-override",
				}}
			},
			Diagnostics: func() []Diagnostic {
				return []Diagnostic{{
					Range:    Range{Start: Position{0, 0}, End: Position{0, 4}},
					Severity: SeverityError,
					Message:  "err",
				}}
			},
			Search: func() Search { return Search{Query: "hello"} },
			Styles: Styles{
				DiagnosticError: core.Style{TextDecoration: core.TextDecorationUnderline, TextDecorationColor: diagColor},
				SearchMatch:     core.Style{Background: core.RGBA(0xfbbf24, 0.25)},
				Selection:       core.Style{Background: core.RGBA(0x3b82f6, 0.22)},
			},
			Style: core.Style{Width: core.Pt(400), Height: core.Pt(200)},
		}
	})
	app.Settle()

	e := ref.e
	if e.hl != nil {
		t.Fatal("expected built-in highlighter to be nil when NoHighlighting is true")
	}
	if e.st.lang.line != "//" {
		t.Fatalf("expected Go language rules to remain active, lang.line = %q", e.st.lang.line)
	}

	// Verify synchronously rendered spans on line 0 (no async wait).
	spans := e.rowSpans(0)
	spanByText := map[string]core.Span{}
	for _, sp := range spans {
		spanByText[sp.Content] = sp
	}

	// "func": LineSpans kwColor+bold merged with DiagnosticError underline+diagColor.
	fnSp, ok := spanByText["func"]
	if !ok {
		t.Fatalf("missing 'func' span in %+v", spans)
	}
	if fnSp.Style.Color != kwColor || fnSp.Style.FontWeight != core.FontWeightBold ||
		fnSp.Style.TextDecoration != core.TextDecorationUnderline || fnSp.Style.TextDecorationColor != diagColor {
		t.Fatalf("'func' span style = %+v", fnSp.Style)
	}

	// "he": italic + class "tok-fn".
	heSp, ok := spanByText["he"]
	if !ok {
		t.Fatalf("missing 'he' span in %+v", spans)
	}
	if heSp.Style.FontStyle != core.FontStyleItalic || heSp.Class != "tok-fn" {
		t.Fatalf("'he' span = %+v", heSp)
	}

	// "l" (byte 7..8): italic + underline + bgColor + "tok-fn tok-hi".
	lSp, ok := spanByText["l"]
	if !ok {
		t.Fatalf("missing 'l' span in %+v", spans)
	}
	if lSp.Style.FontStyle != core.FontStyleItalic || lSp.Style.TextDecoration != core.TextDecorationUnderline ||
		lSp.Style.Background != bgColor || lSp.Class != "tok-fn tok-hi" {
		t.Fatalf("'l' span = %+v", lSp)
	}

	// "lo" (byte 8..10): LineSpans merged under Decoration color + class.
	loSp, ok := spanByText["lo"]
	if !ok {
		t.Fatalf("missing 'lo' span in %+v", spans)
	}
	if loSp.Style.Color != decoColor || loSp.Style.FontStyle != core.FontStyleItalic ||
		loSp.Style.TextDecoration != core.TextDecorationUnderline || loSp.Class != "tok-fn tok-hi deco-override" {
		t.Fatalf("'lo' span = %+v", loSp)
	}

	// Verify search match and selection rects coexist cleanly.
	if len(e.matchRects()) != 1 {
		t.Fatalf("search match rects = %d, want 1", len(e.matchRects()))
	}
	ref.SetSelections([]Selection{{Anchor: Position{0, 0}, Head: Position{0, 5}}})
	app.Settle()
	if len(e.selectionRects()) != 1 {
		t.Fatalf("selection rects = %d, want 1", len(e.selectionRects()))
	}
}

func TestLineSpansLargeFileScrollAndReactiveTheme(t *testing.T) {
	const totalLines = 70_000
	var b strings.Builder
	b.Grow(totalLines * 36)
	for i := range totalLines {
		fmt.Fprintf(&b, "func f%05d() int { return %d }\n", i, i)
	}

	calledLines := map[int]int{}
	ref := &Ref{}
	colorA := core.RGB(0xd29922)
	colorB := core.RGB(0x58a6ff)
	var setTheme func(core.Color)

	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		theme := core.NewSignal(cx, colorA)
		setTheme = theme.Set
		return Editor{
			Ref:            ref,
			Language:       "go",
			NoHighlighting: true,
			DefaultValue:   b.String(),
			LineSpans: func(line int, text string) []StyledSpan {
				calledLines[line]++
				c := theme.Get()
				if strings.HasPrefix(text, "func") {
					return []StyledSpan{{Start: 0, End: 4, Style: core.Style{Color: c, FontWeight: core.FontWeightBold}}}
				}
				return nil
			},
			Style: core.Style{Width: core.Pt(400), Height: core.Pt(200)},
		}
	})
	app.Settle()

	// Only the visible viewport window was styled on mount (never all 70k lines).
	if n := len(calledLines); n == 0 || n > 200 {
		t.Fatalf("initial mount called LineSpans on %d unique lines, want (0, 200]", n)
	}
	// Line 0 is colored synchronously on the very first frame.
	if got := app.SpanStyle("text:func f00000() int >> nth=0").Color; got != colorA {
		t.Fatalf("initial line 0 color = %#x, want %#x", got, colorA)
	}

	// Jump to line 50,000: styled synchronously with no white flash and no full-doc copy.
	ref.ScrollToLine(50_000)
	app.Settle()
	if got := app.SpanStyle("text:func f50000() int >> nth=0").Color; got != colorA {
		t.Fatalf("scrolled line 50000 color = %#x, want %#x", got, colorA)
	}
	if n := len(calledLines); n > 400 {
		t.Fatalf("after scroll jump, LineSpans called on %d unique lines, want <= 400", n)
	}

	// Reactive theme switch updates mounted rows synchronously without touching unmounted lines.
	beforeCount := len(calledLines)
	setTheme(colorB)
	app.Settle()
	if got := app.SpanStyle("text:func f50000() int >> nth=0").Color; got != colorB {
		t.Fatalf("after theme change line 50000 color = %#x, want %#x", got, colorB)
	}
	if len(calledLines) != beforeCount {
		t.Fatalf("theme change touched unmounted lines: %d -> %d", beforeCount, len(calledLines))
	}

	// Row-local edit on line 50,000 re-runs LineSpans synchronously for that line.
	ref.SetSelections([]Selection{{Anchor: Position{50_000, 4}, Head: Position{50_000, 4}}})
	callsBeforeEdit := calledLines[50_000]
	ref.e.typeText("X")
	app.Settle()
	if calledLines[50_000] <= callsBeforeEdit {
		t.Fatalf("expected row-local edit to re-invoke LineSpans on line 50000")
	}
}

func TestLineSpansSoftWrapAndOverlayOverBuiltin(t *testing.T) {
	overlayColor := core.RGB(0xee4499)
	ref := &Ref{}
	longLine := strings.Repeat("word ", 20) // wraps across multiple rows in a 160pt viewport
	app := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return Editor{
			Ref:            ref,
			SoftWrap:       true,
			NoHighlighting: true,
			DefaultValue:   longLine,
			LineSpans: func(line int, text string) []StyledSpan {
				// One span covering the entire wrapped line.
				return []StyledSpan{{Start: 0, End: len(text), Style: core.Style{Color: overlayColor}}}
			},
			Style: core.Style{Width: core.Pt(160), Height: core.Pt(200)},
		}
	})
	app.Settle()

	e := ref.e
	if e.st.disp.count() < 2 {
		t.Fatalf("expected soft-wrapped line to span >= 2 rows, got %d", e.st.disp.count())
	}
	for row := range e.st.disp.count() {
		spans := e.rowSpans(row)
		if len(spans) == 0 || spans[0].Style.Color != overlayColor {
			t.Fatalf("wrapped row %d spans = %+v, want color %#x", row, spans, overlayColor)
		}
	}

	// Verify LineSpans merges over built-in highlighting when NoHighlighting is false.
	ref2 := &Ref{}
	app2 := nsgotest.Start(t, func(cx *core.Scope) core.Node {
		return Editor{
			Ref:          ref2,
			Language:     "go",
			DefaultValue: "func main() {}",
			LineSpans: func(line int, text string) []StyledSpan {
				return []StyledSpan{{Start: 0, End: 4, Style: core.Style{FontWeight: core.FontWeightBold}}}
			},
			Style: core.Style{Width: core.Pt(300), Height: core.Pt(100)},
		}
	})
	app2.WaitUntil(5*1e9, func() bool {
		return ref2.e.hl != nil && ref2.e.hl.isFresh(0)
	})
	app2.Settle()
	spans2 := ref2.e.rowSpans(0)
	if len(spans2) == 0 || spans2[0].Content != "func" {
		t.Fatalf("expected leading 'func' span, got %+v", spans2)
	}
	if spans2[0].Style.Color == 0 || spans2[0].Style.FontWeight != core.FontWeightBold {
		t.Fatalf("expected built-in keyword color merged with LineSpans bold, got %+v", spans2[0].Style)
	}
}

func BenchmarkSetMarks10k(b *testing.B) {
	const lines = 10_000
	var sb strings.Builder
	for i := range lines {
		fmt.Fprintf(&sb, "func f%05d() int { return %d }\n", i, i)
	}
	ref := &Ref{}
	app := nsgotest.Start(b, func(cx *core.Scope) core.Node {
		return Editor{
			Ref:            ref,
			DefaultValue:   sb.String(),
			NoHighlighting: true,
			Style:          core.Style{Width: core.Pt(400), Height: core.Pt(200)},
		}
	})
	app.Settle()
	e := ref.e

	decos := make([]Decoration, lines)
	for i := range decos {
		decos[i] = Decoration{
			Range: Range{Start: Position{i, 0}, End: Position{i, 4}},
			Style: core.Style{Color: core.RGB(0x8250df)},
		}
	}
	e.setMarks(nil, decos)

	b.ReportAllocs()
	for b.Loop() {
		e.setMarks(nil, decos)
	}
}

func BenchmarkRowSpansWith10kMarks(b *testing.B) {
	const lines = 10_000
	var sb strings.Builder
	for i := range lines {
		fmt.Fprintf(&sb, "func f%05d() int { return %d }\n", i, i)
	}
	ref := &Ref{}
	app := nsgotest.Start(b, func(cx *core.Scope) core.Node {
		return Editor{
			Ref:            ref,
			DefaultValue:   sb.String(),
			NoHighlighting: true,
			Style:          core.Style{Width: core.Pt(400), Height: core.Pt(200)},
		}
	})
	app.Settle()
	e := ref.e

	decos := make([]Decoration, lines*2)
	for i := range lines {
		decos[2*i] = Decoration{
			Range: Range{Start: Position{i, 0}, End: Position{i, 4}},
			Style: core.Style{Color: core.RGB(0x8250df)},
		}
		decos[2*i+1] = Decoration{
			Range: Range{Start: Position{i, 14}, End: Position{i, 17}},
			Style: core.Style{Color: core.RGB(0x0a7285)},
		}
	}
	e.setMarks(nil, decos)

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = e.rowSpans(5000)
	}
}

func BenchmarkRowSpansWithLineSpans(b *testing.B) {
	const lines = 70_000
	var sb strings.Builder
	sb.Grow(lines * 36)
	for i := range lines {
		fmt.Fprintf(&sb, "func f%05d() int { return %d }\n", i, i)
	}
	kwStyle := core.Style{Color: core.RGB(0x8250df), FontWeight: core.FontWeightBold}
	typeStyle := core.Style{Color: core.RGB(0x0a7285)}
	ref := &Ref{}
	app := nsgotest.Start(b, func(cx *core.Scope) core.Node {
		return Editor{
			Ref:            ref,
			DefaultValue:   sb.String(),
			NoHighlighting: true,
			LineSpans: func(line int, text string) []StyledSpan {
				return []StyledSpan{
					{Start: 0, End: 4, Style: kwStyle},
					{Start: 14, End: 17, Style: typeStyle},
				}
			},
			Style: core.Style{Width: core.Pt(400), Height: core.Pt(200)},
		}
	})
	app.Settle()
	e := ref.e

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = e.rowSpans(50_000)
	}
}
