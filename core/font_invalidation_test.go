package core

import (
	"encoding/binary"
	"fmt"
	"maps"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

func testSFNTBytes(sfntTag string, family, typographic string) []byte {
	type rec struct {
		id  uint16
		val string
	}
	var recs []rec
	if family != "" {
		recs = append(recs, rec{1, family})
	}
	if typographic != "" {
		recs = append(recs, rec{16, typographic})
	}
	var strs []byte
	tbl := make([]byte, 6+12*len(recs))
	binary.BigEndian.PutUint16(tbl[2:], uint16(len(recs)))
	binary.BigEndian.PutUint16(tbl[4:], uint16(len(tbl)))
	for i, r := range recs {
		off := len(strs)
		units := utf16.Encode([]rune(r.val))
		raw := make([]byte, len(units)*2)
		for k, u := range units {
			binary.BigEndian.PutUint16(raw[2*k:], u)
		}
		strs = append(strs, raw...)
		p := 6 + 12*i
		binary.BigEndian.PutUint16(tbl[p:], 3)   // Windows
		binary.BigEndian.PutUint16(tbl[p+2:], 1) // Unicode BMP
		binary.BigEndian.PutUint16(tbl[p+4:], 0x409)
		binary.BigEndian.PutUint16(tbl[p+6:], r.id)
		binary.BigEndian.PutUint16(tbl[p+8:], uint16(len(raw)))
		binary.BigEndian.PutUint16(tbl[p+10:], uint16(off))
	}
	nameTbl := append(tbl, strs...)
	out := make([]byte, 28+len(nameTbl))
	copy(out[:4], sfntTag)
	binary.BigEndian.PutUint16(out[4:], 1)
	copy(out[12:16], "name")
	binary.BigEndian.PutUint32(out[20:], 28)
	binary.BigEndian.PutUint32(out[24:], uint32(len(nameTbl)))
	copy(out[28:], nameTbl)
	return out
}

func testTTCBytes(faces ...[]byte) []byte {
	headerLen := uint32(12 + 4*len(faces))
	total := headerLen
	for _, f := range faces {
		total += uint32(len(f))
	}
	out := make([]byte, total)
	copy(out[:4], "ttcf")
	binary.BigEndian.PutUint32(out[4:], 0x00010000)
	binary.BigEndian.PutUint32(out[8:], uint32(len(faces)))
	pos := headerLen
	for i, f := range faces {
		binary.BigEndian.PutUint32(out[12+4*i:], pos)
		copy(out[pos:], f)
		// Adjust the single "name" table offset recorded at byte 20 of f.
		orig := binary.BigEndian.Uint32(f[20:24])
		binary.BigEndian.PutUint32(out[pos+20:], pos+orig)
		pos += uint32(len(f))
	}
	return out
}

type scopedFontEngine struct {
	registered map[string]bool
	all        bool
	prepares   map[string]int
	total      int
}

func newScopedFontEngine() *scopedFontEngine {
	return &scopedFontEngine{
		registered: map[string]bool{},
		prepares:   map[string]int{},
	}
}

func (e *scopedFontEngine) matchesRegistered(family string) bool {
	if e.all {
		return true
	}
	fams := driver.FontFamilies(family)
	hasNamed := false
	for _, f := range fams {
		if f.Kind == driver.FamilyNamed {
			hasNamed = true
			if e.registered[strings.ToLower(f.Name)] {
				return true
			}
		}
	}
	// System/fallback nodes scale when any font registers in this test double.
	return !hasNamed && len(e.registered) > 0
}

func (e *scopedFontEngine) Prepare(t *driver.AttributedText) driver.PreparedText {
	e.total++
	e.prepares[t.Text]++
	scale := false
	if e.matchesRegistered(t.Style.Font.Family) {
		scale = true
	} else {
		for _, sp := range t.Spans {
			if e.matchesRegistered(sp.Style.Font.Family) {
				scale = true
				break
			}
		}
	}
	if scale {
		cp := *t
		cp.Style.Font.Size *= 2
		return ApproxTextEngine{}.Prepare(&cp)
	}
	return ApproxTextEngine{}.Prepare(t)
}

func (e *scopedFontEngine) RegisterFont(data []byte) error {
	fams := driver.FontDataFamilies(data)
	if len(fams) == 0 {
		e.all = true
		return nil
	}
	for _, f := range fams {
		e.registered[strings.ToLower(f)] = true
	}
	return nil
}

func TestRegisterFontScopedInvalidationMultiFontTree(t *testing.T) {
	eng := newScopedFontEngine()
	var scope *Scope
	canvasDraws := map[string]int{}
	var offBrand, offOther *OffscreenImage

	h := newHost(t, Size{Width: 600, Height: 600}, nil)
	h.tree = NewTree(h.root, eng)
	h.tree.Resize(Size{Width: 600, Height: 600}, Geometry{})
	h.tree.Mount(func(cx *Scope) Node {
		scope = cx
		offBrand = cx.NewOffscreenImage(Size{Width: 80, Height: 30}, 1, func(d *Drawing) {
			d.FillText("off-brand", 0, 16, Font{Family: "BrandSans", Size: 14})
		})
		offOther = cx.NewOffscreenImage(Size{Width: 80, Height: 30}, 1, func(d *Drawing) {
			d.FillText("off-other", 0, 16, Font{Family: "OtherFont", Size: 14})
		})
		return View{Style: Style{AlignItems: AlignStart}, Children: []Node{
			Text{TestID: "t-exact", Content: "exact", Style: Style{FontFamily: "BrandSans"}},
			Text{TestID: "t-case", Content: "case", Style: Style{FontFamily: "brandsans"}},
			Text{TestID: "t-stack", Content: "stack", Style: Style{FontFamily: `Inter, "BrandSans", sans-serif`}},
			Text{TestID: "t-span", Style: Style{FontFamily: "OtherFont"}, Spans: []Span{
				{Content: "a"},
				{Content: "b", Style: Style{FontFamily: "BrandSans"}},
			}},
			Text{TestID: "t-other", Content: "other", Style: Style{FontFamily: "OtherFont"}},
			Text{TestID: "t-other-stack", Content: "other-stack", Style: Style{FontFamily: "Roboto, sans-serif"}},
			Text{TestID: "t-fallback-empty", Content: "fallback-empty"},
			Text{TestID: "t-fallback-generic", Content: "fallback-generic", Style: Style{FontFamily: "sans-serif"}},
			Input{TestID: "in-brand", Value: func() string { return "in-brand" }, Multiline: true, Style: Style{FontFamily: "BrandSans"}},
			Input{TestID: "in-other", Value: func() string { return "in-other" }, Multiline: true, Style: Style{FontFamily: "OtherFont"}},
			Input{TestID: "in-fallback", Value: func() string { return "in-fallback" }, Multiline: true},
			Canvas{TestID: "c-brand", Style: Style{Width: Pt(100), Height: Pt(20)}, Draw: func(d *Drawing, _ Size) {
				canvasDraws["c-brand"]++
				d.FillText("hi", 0, 12, Font{Family: "BrandSans", Size: 12})
			}},
			Canvas{TestID: "c-brand-metrics", Style: Style{Width: Pt(100), Height: Pt(20)}, Draw: func(d *Drawing, _ Size) {
				canvasDraws["c-brand-metrics"]++
				w := d.TextMetrics("hi", Font{Family: "BrandSans", Size: 12}).Width
				d.FillRect(0, 0, w, 10)
			}},
			Canvas{TestID: "c-other", Style: Style{Width: Pt(100), Height: Pt(20)}, Draw: func(d *Drawing, _ Size) {
				canvasDraws["c-other"]++
				d.FillText("hi", 0, 12, Font{Family: "OtherFont", Size: 12})
			}},
			Canvas{TestID: "c-vector", Style: Style{Width: Pt(100), Height: Pt(20)}, Draw: func(d *Drawing, _ Size) {
				canvasDraws["c-vector"]++
				d.FillRect(0, 0, 50, 10)
			}},
			Canvas{TestID: "c-fallback", Style: Style{Width: Pt(100), Height: Pt(20)}, Draw: func(d *Drawing, _ Size) {
				canvasDraws["c-fallback"]++
				d.FillText("hi", 0, 12, Font{Size: 12})
			}},
			Canvas{TestID: "c-off", Style: Style{Width: Pt(100), Height: Pt(20)}, Draw: func(d *Drawing, _ Size) {
				d.DrawImage(offBrand.Source(), 0, 0)
				d.DrawImage(offOther.Source(), 0, 0)
			}},
		}}
	})
	h.commit()

	// Mount a secondary surface tree on the same runtime to verify multi-window scoping.
	subScope := h.root.Child()
	subTree := newTree(subScope, eng, 1)
	h.root.rt.surfaces = append(h.root.rt.surfaces, subTree)
	subTree.Resize(Size{Width: 400, Height: 200}, Geometry{})
	subTree.Mount(func(*Scope) Node {
		return View{Style: Style{AlignItems: AlignStart}, Children: []Node{
			Text{TestID: "sub-brand", Content: "sub-brand", Style: Style{FontFamily: "BrandSans"}},
			Text{TestID: "sub-other", Content: "sub-other", Style: Style{FontFamily: "OtherFont"}},
		}}
	})
	subTree.Commit()

	// Snapshot pre-registration prepare/draw counts and versions.
	beforePrep := maps.Clone(eng.prepares)
	beforeDraw := maps.Clone(canvasDraws)
	beforeOffBrand, beforeOffOther := offBrand.Version(), offOther.Version()
	beforeExactWidth := h.find("t-exact").frame.Size.Width
	beforeOtherWidth := h.find("t-other").frame.Size.Width

	// Register BrandSans TTF.
	ttf := testSFNTBytes("\x00\x01\x00\x00", "BrandSans", "BrandSans")
	if err := scope.RegisterFont(ttf); err != nil {
		t.Fatal(err)
	}
	h.commit()
	subTree.Commit()

	// Verify matching and fallback texts re-prepared while unrelated texts did not.
	for _, mustPrepare := range []string{"exact", "case", "stack", "ab", "fallback-empty", "fallback-generic", "in-brand", "in-fallback", "sub-brand"} {
		if eng.prepares[mustPrepare] <= beforePrep[mustPrepare] {
			t.Errorf("text %q did not re-prepare after registering BrandSans (before=%d after=%d)", mustPrepare, beforePrep[mustPrepare], eng.prepares[mustPrepare])
		}
	}
	for _, mustSkip := range []string{"other", "other-stack", "in-other", "sub-other"} {
		if eng.prepares[mustSkip] != beforePrep[mustSkip] {
			t.Errorf("unrelated text %q re-prepared unexpectedly (before=%d after=%d)", mustSkip, beforePrep[mustSkip], eng.prepares[mustSkip])
		}
	}

	if after := h.find("t-exact").frame.Size.Width; after <= beforeExactWidth*1.5 {
		t.Errorf("matching text width = %v, before = %v: layout did not pick up registered font", after, beforeExactWidth)
	}
	if after := h.find("t-other").frame.Size.Width; after != beforeOtherWidth {
		t.Errorf("unrelated text width changed from %v to %v", beforeOtherWidth, after)
	}

	// Verify canvas redraw scoping.
	for _, mustRedraw := range []string{"c-brand", "c-brand-metrics", "c-fallback"} {
		if canvasDraws[mustRedraw] != beforeDraw[mustRedraw]+1 {
			t.Errorf("canvas %q draws = %d, want %d", mustRedraw, canvasDraws[mustRedraw], beforeDraw[mustRedraw]+1)
		}
	}
	for _, mustSkip := range []string{"c-other", "c-vector"} {
		if canvasDraws[mustSkip] != beforeDraw[mustSkip] {
			t.Errorf("unrelated canvas %q redrew unexpectedly (before=%d after=%d)", mustSkip, beforeDraw[mustSkip], canvasDraws[mustSkip])
		}
	}

	// Verify offscreen image invalidation scoping.
	if offBrand.Version() <= beforeOffBrand {
		t.Errorf("matching OffscreenImage version = %d, want > %d", offBrand.Version(), beforeOffBrand)
	}
	if offOther.Version() != beforeOffOther {
		t.Errorf("unrelated OffscreenImage version = %d, want unchanged %d", offOther.Version(), beforeOffOther)
	}
}

func TestRegisterFontTTCCollectionAndUnparseableFallback(t *testing.T) {
	eng := newScopedFontEngine()
	var scope *Scope
	h := newHost(t, Size{Width: 400, Height: 200}, nil)
	h.tree = NewTree(h.root, eng)
	h.tree.Resize(Size{Width: 400, Height: 200}, Geometry{})
	h.tree.Mount(func(cx *Scope) Node {
		scope = cx
		return View{Style: Style{AlignItems: AlignStart}, Children: []Node{
			Text{Content: "alpha", Style: Style{FontFamily: "AlphaFont"}},
			Text{Content: "beta", Style: Style{FontFamily: "BetaFont"}},
			Text{Content: "gamma", Style: Style{FontFamily: "GammaFont"}},
		}}
	})
	h.commit()
	before := map[string]int{"alpha": eng.prepares["alpha"], "beta": eng.prepares["beta"], "gamma": eng.prepares["gamma"]}

	ttc := testTTCBytes(
		testSFNTBytes("\x00\x01\x00\x00", "AlphaFont", ""),
		testSFNTBytes("OTTO", "BetaFont", ""),
	)
	if err := scope.RegisterFont(ttc); err != nil {
		t.Fatal(err)
	}
	h.commit()
	if eng.prepares["alpha"] <= before["alpha"] || eng.prepares["beta"] <= before["beta"] {
		t.Fatalf("TTC families did not re-prepare: %v", eng.prepares)
	}
	if eng.prepares["gamma"] != before["gamma"] {
		t.Fatalf("unrelated gamma re-prepared on TTC: %v", eng.prepares)
	}

	// Unparseable font bytes must fall back to full invalidation.
	beforeGamma := eng.prepares["gamma"]
	if err := scope.RegisterFont([]byte("raw-font")); err != nil {
		t.Fatal(err)
	}
	h.commit()
	if eng.prepares["gamma"] <= beforeGamma {
		t.Fatalf("unparseable RegisterFont did not fall back to full invalidation: gamma prepares = %d", eng.prepares["gamma"])
	}
}

func BenchmarkRegisterFontScopedVsFullMultiWindow(b *testing.B) {
	families := []string{"Inter", "Roboto", "Fira Code", "Merriweather", "BrandSans"}
	buildTree := func(b *testing.B, eng *scopedFontEngine) (*Scope, *Tree, *Tree) {
		b.Helper()
		root := NewRoot(RootOptions{})
		b.Cleanup(root.Dispose)
		mainTree := NewTree(root, eng)
		mainTree.Resize(Size{Width: 800, Height: 600}, Geometry{})
		var scope *Scope
		makeKids := func(prefix string, n int) []Node {
			kids := make([]Node, n)
			for i := range n {
				fam := families[i%4]
				if i%50 == 0 {
					fam = "BrandSans"
				}
				kids[i] = Text{Content: fmt.Sprintf("%s-%d", prefix, i), Style: Style{FontFamily: fam}}
			}
			return kids
		}
		mainTree.Mount(func(cx *Scope) Node {
			scope = cx
			return View{Children: makeKids("w1", 250)}
		})
		mainTree.Commit()
		sub := newTree(root.Child(), eng, 1)
		root.rt.surfaces = append(root.rt.surfaces, sub)
		sub.Resize(Size{Width: 800, Height: 600}, Geometry{})
		sub.Mount(func(*Scope) Node { return View{Children: makeKids("w2", 250)} })
		sub.Commit()
		return scope, mainTree, sub
	}

	ttf := testSFNTBytes("\x00\x01\x00\x00", "BrandSans", "BrandSans")

	b.Run("ScopedRegisterFont", func(b *testing.B) {
		eng := newScopedFontEngine()
		scope, mainTree, sub := buildTree(b, eng)
		eng.total = 0
		for b.Loop() {
			if err := scope.RegisterFont(ttf); err != nil {
				b.Fatal(err)
			}
			mainTree.Commit()
			sub.Commit()
		}
		b.ReportMetric(float64(eng.total)/float64(b.N), "prepares/op")
	})

	b.Run("FullFontsChanged", func(b *testing.B) {
		eng := newScopedFontEngine()
		_, mainTree, sub := buildTree(b, eng)
		eng.total = 0
		for b.Loop() {
			mainTree.FontsChanged()
			sub.FontsChanged()
			mainTree.Commit()
			sub.Commit()
		}
		b.ReportMetric(float64(eng.total)/float64(b.N), "prepares/op")
	})
}
