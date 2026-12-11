package textview

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestParseBlocks(t *testing.T) {
	doc := Parse("# Getting started!\n\nSome **bold** and *soft*\ntext with `code`, ~~gone~~ and [a link](https://x.y \"T\").\n\n" +
		"- [x] done\n- [ ] open\n\n3. three\n4. four\n\n```go title=x\nfunc main() {}\n```\n\n---\n\n" +
		"| A | B |\n|:--|--:|\n| 1 | 2 |\n\n> quoted\n\nSee https://nsgo.dev and line<br>break.")
	want := []Block{
		Heading{Level: 1, Content: []Inline{Text{"Getting started!"}}, Anchor: "getting-started"},
		Paragraph{Content: []Inline{
			Text{"Some "}, Strong{[]Inline{Text{"bold"}}}, Text{" and "}, Emphasis{[]Inline{Text{"soft"}}},
			Text{" text with "}, Code{"code"}, Text{", "}, Strikethrough{[]Inline{Text{"gone"}}}, Text{" and "},
			Link{URL: "https://x.y", Title: "T", Content: []Inline{Text{"a link"}}}, Text{"."},
		}},
		List{Items: []ListItem{
			{Task: true, Done: true, Children: []Block{Paragraph{[]Inline{Text{"done"}}}}},
			{Task: true, Children: []Block{Paragraph{[]Inline{Text{"open"}}}}},
		}},
		List{Ordered: true, Start: 3, Items: []ListItem{
			{Children: []Block{Paragraph{[]Inline{Text{"three"}}}}},
			{Children: []Block{Paragraph{[]Inline{Text{"four"}}}}},
		}},
		CodeBlock{Language: "go", Meta: "title=x", Code: "func main() {}"},
		Rule{},
		Table{Align: []ColumnAlign{AlignLeft, AlignRight},
			Head: []TableCell{{Content: []Inline{Text{"A"}}}, {Content: []Inline{Text{"B"}}}},
			Rows: [][]TableCell{{{Content: []Inline{Text{"1"}}}, {Content: []Inline{Text{"2"}}}}}},
		Blockquote{Children: []Block{Paragraph{[]Inline{Text{"quoted"}}}}},
		Paragraph{Content: []Inline{Text{"See "}, Link{URL: "https://nsgo.dev", Content: []Inline{Text{"https://nsgo.dev"}}},
			Text{" and line"}, Break{}, Text{"break."}}},
	}
	for i := range max(len(want), len(doc.Blocks)) {
		if i >= len(want) || i >= len(doc.Blocks) || !reflect.DeepEqual(doc.Blocks[i], want[i]) {
			var got, w any
			if i < len(doc.Blocks) {
				got = doc.Blocks[i]
			}
			if i < len(want) {
				w = want[i]
			}
			t.Errorf("block %d:\n got %#v\nwant %#v", i, got, w)
		}
	}
}

func TestParseAlertsAndFootnotes(t *testing.T) {
	doc := Parse("> [!WARNING]\n> Mind the *gap*.\n\nA claim[^src] and another[^2].\n\n[^src]: The source.\n[^2]: Second.")
	alert := Blockquote{Alert: AlertWarning, Children: []Block{
		Paragraph{[]Inline{Text{"Mind the "}, Emphasis{[]Inline{Text{"gap"}}}, Text{"."}}}}}
	if !reflect.DeepEqual(doc.Blocks[0], alert) {
		t.Errorf("alert = %#v", doc.Blocks[0])
	}
	para := Paragraph{[]Inline{Text{"A claim"}, FootnoteReference{"src", 1}, Text{" and another"}, FootnoteReference{"2", 2}, Text{"."}}}
	if !reflect.DeepEqual(doc.Blocks[1], para) {
		t.Errorf("references = %#v", doc.Blocks[1])
	}
	notes := []Footnote{
		{Label: "src", Index: 1, Children: []Block{Paragraph{[]Inline{Text{"The source."}}}}},
		{Label: "2", Index: 2, Children: []Block{Paragraph{[]Inline{Text{"Second."}}}}},
	}
	if !reflect.DeepEqual(doc.Footnotes, notes) {
		t.Errorf("footnotes = %#v", doc.Footnotes)
	}
}

func TestParseExtensions(t *testing.T) {
	ext := []Extension{
		{Name: "mention", Pattern: regexp.MustCompile(`@(?P<user>\w+)`)},
		{Name: "chart", Language: "chart"},
		{Name: "callout", Container: "note"},
	}
	doc := Parse("Hi @ann, see `@not` and **@bob**.\n\n```chart bar\n1,2\n```\n\n"+
		"::::note[Heads up]{kind=tip .wide #n1}\nInside *note*.\n\n:::note\nNested\n:::\n::::\n\n:::other\ntext", ext...)
	mention := func(u string) Custom {
		return Custom{Name: "mention", Text: "@" + u, Attributes: map[string]string{"1": u, "user": u}}
	}
	want := []Block{
		Paragraph{[]Inline{Text{"Hi "}, mention("ann"), Text{", see "}, Code{"@not"}, Text{" and "},
			Strong{[]Inline{mention("bob")}}, Text{"."}}},
		Custom{Name: "chart", Text: "1,2", Attributes: map[string]string{"meta": "bar"}},
		Custom{Name: "callout", Attributes: map[string]string{"label": "Heads up", "kind": "tip", "class": "wide", "id": "n1"},
			Children: []Block{
				Paragraph{[]Inline{Text{"Inside "}, Emphasis{[]Inline{Text{"note"}}}, Text{"."}}},
				Custom{Name: "callout", Children: []Block{Paragraph{[]Inline{Text{"Nested"}}}}},
			}},
		Paragraph{[]Inline{Text{":::other text"}}},
	}
	if !reflect.DeepEqual(doc.Blocks, want) {
		for i, b := range doc.Blocks {
			t.Logf("block %d: %#v", i, b)
		}
		t.Error("extensions were not read as custom nodes")
	}
}

func TestAnchorsAreUnique(t *testing.T) {
	doc := Parse("# Intro\n## Intro\n## API: `fetch()` & more\n# Intro")
	var got []string
	for _, b := range doc.Blocks {
		got = append(got, b.(Heading).Anchor)
	}
	if want := []string{"intro", "intro-1", "api-fetch--more", "intro-2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("anchors = %q, want %q", got, want)
	}
}

func TestPlainText(t *testing.T) {
	doc := Parse("a **b**\n\n- x\n- y\n\n| h | i |\n|---|---|\n| 1 | 2 |\n\nnote[^1]\n\n[^1]: n")
	if got, want := doc.PlainText(), "a b\n\nx\ny\n\nh\ti\n1\t2\n\nnote[1]\n\nn"; got != want {
		t.Errorf("PlainText = %q, want %q", got, want)
	}
}

func TestStandaloneAutolinksAndType7HTMLBlocks(t *testing.T) {
	autolinkCases := []struct {
		name  string
		src   string
		url   string
		label string
	}{
		{"https", "<https://example.com/issues/582#issuecomment-8461>", "https://example.com/issues/582#issuecomment-8461", "https://example.com/issues/582#issuecomment-8461"},
		{"http", "<http://example.com/path?a=1&b=2>", "http://example.com/path?a=1&b=2", "http://example.com/path?a=1&b=2"},
		{"mailto", "<mailto:user@example.com>", "mailto:user@example.com", "mailto:user@example.com"},
		{"email", "<user@example.com>", "mailto:user@example.com", "user@example.com"},
		{"custom-scheme", "<foo-bar+1.2://host/path>", "foo-bar+1.2://host/path", "foo-bar+1.2://host/path"},
	}
	for _, tc := range autolinkCases {
		for _, noHTML := range []bool{false, true} {
			name := tc.name
			if noHTML {
				name += "/NoHTML"
			}
			t.Run(name, func(t *testing.T) {
				doc := ParseWith("Intro:\n\n"+tc.src, Options{NoHTML: noHTML})
				want := []Block{
					Paragraph{Content: []Inline{Text{"Intro:"}}},
					Paragraph{Content: []Inline{Link{URL: tc.url, Content: []Inline{Text{tc.label}}}}},
				}
				if !reflect.DeepEqual(doc.Blocks, want) {
					t.Errorf("got  %#v\nwant %#v", doc.Blocks, want)
				}
			})
		}
	}

	// Non-tag angle constructs must not start a Type 7 HTML block or scan as
	// inline HTML, so they stay literal text and the next line parses as Markdown.
	for _, invalidTag := range []string{"<foo.bar>", "<foo/bar>", "<a=b>", "</foo:bar>", "</foo.bar>"} {
		for _, noHTML := range []bool{false, true} {
			name := "not-html-block/" + invalidTag
			if noHTML {
				name += "/NoHTML"
			}
			t.Run(name, func(t *testing.T) {
				doc := ParseWith(invalidTag+"\n*em*", Options{NoHTML: noHTML})
				want := []Block{
					Paragraph{Content: []Inline{Text{invalidTag + " "}, Emphasis{[]Inline{Text{"em"}}}}},
				}
				if !reflect.DeepEqual(doc.Blocks, want) {
					t.Errorf("got  %#v\nwant %#v", doc.Blocks, want)
				}
			})
		}
	}

	// Valid Type 6 and Type 7 HTML blocks stay HTML blocks: subsequent lines
	// before a blank line are kept verbatim, and NoHTML renders them literally.
	htmlBlockCases := []string{
		"<div>\n*raw*",
		"<custom-tag>\n*raw*",
		`<custom-tag class="x">` + "\n*raw*",
		"<custom-tag/>\n*raw*",
		"<custom-tag />\n*raw*",
		"</custom-tag>\n*raw*",
	}
	for _, src := range htmlBlockCases {
		t.Run("html-block/"+src, func(t *testing.T) {
			doc := ParseWith(src, Options{NoHTML: true})
			want := []Block{
				Paragraph{Content: []Inline{Text{src}}},
			}
			if !reflect.DeepEqual(doc.Blocks, want) {
				t.Errorf("got  %#v\nwant %#v", doc.Blocks, want)
			}
		})
	}
}

func TestMDXTagNames(t *testing.T) {
	mdx := Options{MDX: true}
	if got, want := ParseWith(`<svg:rect x="1"/>`, mdx).Blocks, []Block{
		Custom{Name: "svg:rect", Attributes: map[string]string{"x": "1"}},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("namespace block: got %#v\nwant %#v", got, want)
	}
	if got, want := ParseWith("Intro <Foo.Bar/> text", mdx).Blocks, []Block{
		Paragraph{Content: []Inline{Text{"Intro "}, Custom{Name: "foo.bar"}, Text{" text"}}},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("member inline: got %#v\nwant %#v", got, want)
	}
	for _, src := range []string{"<https://example.com>", "<mailto:user@example.com>", "<user@example.com>"} {
		doc := ParseWith(src, mdx)
		if len(doc.Blocks) != 1 {
			t.Errorf("%s: got %#v, want one paragraph with a link", src, doc.Blocks)
			continue
		}
		if p, ok := doc.Blocks[0].(Paragraph); !ok || len(p.Content) != 1 {
			t.Errorf("%s: got %#v, want one paragraph with a link", src, doc.Blocks)
		} else if _, ok := p.Content[0].(Link); !ok {
			t.Errorf("%s: got %#v, want a link", src, p.Content[0])
		}
	}
}

func maxBlockNesting(blocks []Block) int {
	best := 0
	for _, b := range blocks {
		d := 0
		switch n := b.(type) {
		case Blockquote:
			d = 1 + maxBlockNesting(n.Children)
		case List:
			for _, it := range n.Items {
				if sub := 1 + maxBlockNesting(it.Children); sub > d {
					d = sub
				}
			}
		case Details:
			d = 1 + maxBlockNesting(n.Children)
		case Custom:
			d = 1 + maxBlockNesting(n.Children)
		}
		best = max(best, d)
	}
	return best
}

func TestMarkdownNestingDepthBound(t *testing.T) {
	t.Run("deep blockquotes", func(t *testing.T) {
		src := strings.Repeat(">", 200000) + " x"
		if len(src) <= 2*incrementalStep {
			t.Fatalf("input too short to exercise incremental path: %d", len(src))
		}
		doc := Parse(src)
		if got := maxBlockNesting(doc.Blocks); got != maxDepth {
			t.Fatalf("incremental nesting depth = %d, want %d", got, maxDepth)
		}
		if plain := doc.PlainText(); !strings.HasSuffix(plain, "> x") {
			t.Fatalf("unexpected plain text tail: %q", plain[max(0, len(plain)-16):])
		}

		whole := parseWhole(src, Options{}, nil)
		if !reflect.DeepEqual(doc, whole) {
			t.Fatal("incremental and whole-document parses disagree on deep blockquotes")
		}

		var stream MarkdownStream
		streamed := stream.Update(src)
		if !reflect.DeepEqual(doc, streamed) {
			t.Fatal("MarkdownStream disagrees with Parse on deep blockquotes")
		}
	})

	t.Run("deep lists", func(t *testing.T) {
		src := strings.Repeat("- ", 100000) + "x"
		if len(src) <= 2*incrementalStep {
			t.Fatalf("input too short to exercise incremental path: %d", len(src))
		}
		doc := Parse(src)
		if got := maxBlockNesting(doc.Blocks); got != maxDepth {
			t.Fatalf("incremental list nesting depth = %d, want %d", got, maxDepth)
		}
		if plain := doc.PlainText(); !strings.HasSuffix(plain, "- x") {
			t.Fatalf("unexpected plain text tail: %q", plain[max(0, len(plain)-16):])
		}

		whole := parseWhole(src, Options{}, nil)
		if !reflect.DeepEqual(doc, whole) {
			t.Fatal("incremental and whole-document parses disagree on deep lists")
		}
	})

	t.Run("deep custom containers", func(t *testing.T) {
		const n = maxDepth + 40
		src := strings.Repeat(":::note\n", n) + "x\n" + strings.Repeat(":::\n", n)
		doc := Parse(src, Extension{Name: "note", Container: "note"})
		if got := maxBlockNesting(doc.Blocks); got != maxDepth {
			t.Fatalf("container nesting depth = %d, want %d", got, maxDepth)
		}
		if !strings.Contains(doc.PlainText(), "x") {
			t.Fatalf("missing inner text: %q", doc.PlainText())
		}
	})

	t.Run("deep HTML blocks in Markdown", func(t *testing.T) {
		const n = maxDepth + 40
		src := strings.Repeat("<details>\n\n", n) + "x\n\n" + strings.Repeat("</details>\n\n", n)
		doc := Parse(src)
		if got := maxBlockNesting(doc.Blocks); got > maxDepth {
			t.Fatalf("HTML-in-Markdown nesting depth = %d, want <= %d", got, maxDepth)
		}
		if !strings.Contains(doc.PlainText(), "x") {
			t.Fatalf("missing inner text: %q", doc.PlainText())
		}
	})

	t.Run("shallow nesting unchanged", func(t *testing.T) {
		if got := maxBlockNesting(Parse(">>>>> hello").Blocks); got != 5 {
			t.Fatalf("blockquote depth = %d, want 5", got)
		}
		if got := maxBlockNesting(Parse("- - - - - hello").Blocks); got != 5 {
			t.Fatalf("list depth = %d, want 5", got)
		}
	})
}
