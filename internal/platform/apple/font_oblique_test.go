//go:build darwin

package apple

import (
	"bytes"
	"image"
	"math"
	"strings"
	"testing"

	"github.com/ebitengine/purego/objc"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

type runFontInfo struct {
	postScript  string
	italicTrait bool
	matrix      affine
}

func runFonts(st driver.TextStyle, text string) []runFontInfo {
	str := attributed(&driver.AttributedText{Text: text, Style: st}, text, nil, nil)
	defer Release(str)
	line := ctLineCreateWithAttrString(str)
	defer Release(line)
	runs := ctLineGetGlyphRuns(line)
	out := make([]runFontInfo, 0, cfArrayGetCount(runs))
	for i := range cfArrayGetCount(runs) {
		run := cfArrayGetValueAtIndex(runs, i)
		font := cfDictionaryGetValue(ctRunGetAttributes(run), attrFont)
		ps := ctFontCopyPostScriptName(font)
		out = append(out, runFontInfo{
			postScript:  GoString(objc.ID(ps)),
			italicTrait: ctFontGetSymbolicTraits(font)&ctFontItalicTrait != 0,
			matrix:      ctFontGetMatrix(font),
		})
		Release(ps)
	}
	return out
}

// coreTextHonorsCascadeMatrix reports whether this OS's CoreText propagates
// kCTFontMatrixAttribute from a kCTFontCascadeListAttribute descriptor onto
// fallback runs when the primary font has an identity matrix. macOS 27+ does;
// macOS 26 and earlier overwrite the fallback run with the primary matrix.
func coreTextHonorsCascadeMatrix() bool {
	fbFamily := CFString("Hiragino Sans")
	defer Release(fbFamily)
	fbAttrs := dictionary([]uintptr{attrFamilyName, attrMatrix}, []uintptr{fbFamily, syntheticObliqueData})
	defer Release(fbAttrs)
	fbDesc := ctFontDescriptorCreateWithAttrs(fbAttrs)
	defer Release(fbDesc)
	list := cfArray([]uintptr{fbDesc})
	defer Release(list)

	priFamily := CFString("Menlo")
	defer Release(priFamily)
	priAttrs := dictionary([]uintptr{attrFamilyName, attrCascadeList}, []uintptr{priFamily, list})
	defer Release(priAttrs)
	priDesc := ctFontDescriptorCreateWithAttrs(priAttrs)
	defer Release(priDesc)
	pri := ctFontCreateWithDescriptor(priDesc, 16, 0)
	defer Release(pri)

	s := CFString("a中")
	defer Release(s)
	strAttrs := dictionary([]uintptr{attrFont}, []uintptr{pri})
	defer Release(strAttrs)
	as := cfAttributedStringCreate(0, s, strAttrs)
	defer Release(as)
	line := ctLineCreateWithAttrString(as)
	defer Release(line)
	runs := ctLineGetGlyphRuns(line)
	if cfArrayGetCount(runs) < 2 {
		return false
	}
	run := cfArrayGetValueAtIndex(runs, 1)
	font := cfDictionaryGetValue(ctRunGetAttributes(run), attrFont)
	return math.Abs(ctFontGetMatrix(font).C-syntheticObliqueMatrix.C) < 1e-4
}

func assertNear(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-4 {
		t.Errorf("%s = %.6f, want %.6f", label, got, want)
	}
}

func meanInkX(img *image.RGBA, yMin, yMax int) (float64, int) {
	var sum float64
	var count int
	for y := yMin; y < yMax; y++ {
		for x := img.Rect.Min.X; x < img.Rect.Max.X; x++ {
			c := img.RGBAAt(x, y)
			if c.R < 200 || c.G < 200 || c.B < 200 {
				sum += float64(x)
				count++
			}
		}
	}
	if count == 0 {
		return 0, 0
	}
	return sum / float64(count), count
}

func inkYBounds(img *image.RGBA) (minY, maxY int, ok bool) {
	minY = img.Rect.Max.Y
	maxY = img.Rect.Min.Y - 1
	for y := img.Rect.Min.Y; y < img.Rect.Max.Y; y++ {
		for x := img.Rect.Min.X; x < img.Rect.Max.X; x++ {
			c := img.RGBAAt(x, y)
			if c.R < 200 || c.G < 200 || c.B < 200 {
				minY = min(minY, y)
				maxY = max(maxY, y)
			}
		}
	}
	return minY, maxY, minY <= maxY
}

func TestSyntheticObliqueForUprightOnlyFamilies(t *testing.T) {
	wantC := syntheticObliqueMatrix.C
	const testFamily = "NSGoSyntheticObliqueFont"
	if err := RegisterFont(buildOpenTypeFeatureTestFont(testFamily)); err != nil {
		t.Fatalf("RegisterFont(%s): %v", testFamily, err)
	}

	// Upright-only registered font gets synthetic oblique when Italic is true and identity when false.
	upright := Font(driver.Font{Family: testFamily, Size: 24, Weight: driver.FontWeightNormal, Italic: false})
	defer Release(upright)
	assertNear(t, "upright matrix.C", ctFontGetMatrix(upright).C, 0)

	slanted := Font(driver.Font{Family: testFamily, Size: 24, Weight: driver.FontWeightNormal, Italic: true})
	defer Release(slanted)
	if ctFontGetSymbolicTraits(slanted)&ctFontItalicTrait != 0 {
		t.Fatalf("%s unexpectedly reports native italic trait", testFamily)
	}
	m := ctFontGetMatrix(slanted)
	assertNear(t, "slanted matrix.A", m.A, 1)
	assertNear(t, "slanted matrix.B", m.B, 0)
	assertNear(t, "slanted matrix.C", m.C, wantC)
	assertNear(t, "slanted matrix.D", m.D, 1)

	// OpenType features preserve the synthetic oblique matrix.
	featured := Font(driver.Font{
		Family:   testFamily,
		Size:     24,
		Weight:   driver.FontWeightNormal,
		Italic:   true,
		Features: map[string]int{"ss01": 1, "liga": 0, "calt": 0},
	})
	defer Release(featured)
	assertNear(t, "featured slanted matrix.C", ctFontGetMatrix(featured).C, wantC)

	// Rendered glyphs actually lean right (top ink centroid > bottom ink centroid) for both
	// single-line (CTLineDraw) and multi-line (CTFrameDraw) paths.
	for _, tc := range []struct {
		name string
		text string
		box  driver.Size
	}{
		{"single-line", "A", driver.Size{Width: 120, Height: 90}},
		{"multi-line", "A\n0", driver.Size{Width: 120, Height: 160}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imgNormal, _ := render(t, &driver.AttributedText{
				Text: tc.text,
				Style: driver.TextStyle{
					Font:  driver.Font{Family: testFamily, Size: 56, Weight: driver.FontWeightNormal, Italic: false},
					Color: driver.RGB(0x000000),
				},
			}, tc.box)
			imgItalic, layout := render(t, &driver.AttributedText{
				Text: tc.text,
				Style: driver.TextStyle{
					Font:  driver.Font{Family: testFamily, Size: 56, Weight: driver.FontWeightNormal, Italic: true},
					Color: driver.RGB(0x000000),
				},
			}, tc.box)
			if bytes.Equal(imgNormal.Pix, imgItalic.Pix) {
				t.Fatalf("%s: italic rendered identical pixels to upright", tc.name)
			}
			lines := layout.TextLines()
			if len(lines) == 0 {
				t.Fatalf("%s: expected laid-out lines", tc.name)
			}
			for i, ln := range lines {
				y0 := max(0, int(math.Floor(float64(ln.Bounds.Origin.Y))))
				y1 := min(int(tc.box.Height), int(math.Ceil(float64(ln.Bounds.Origin.Y+ln.Bounds.Size.Height))))
				sub := imgItalic.SubImage(image.Rect(0, y0, int(tc.box.Width), y1)).(*image.RGBA)
				minY, maxY, ok := inkYBounds(sub)
				if !ok || maxY-minY < 20 {
					t.Fatalf("line %d: insufficient ink bounds [%d,%d] ok=%v", i, minY, maxY, ok)
				}
				band := (maxY - minY) / 4
				topX, topN := meanInkX(sub, minY, minY+band)
				botX, botN := meanInkX(sub, maxY-band+1, maxY+1)
				if topN == 0 || botN == 0 {
					t.Fatalf("line %d: empty ink band: top=%d bottom=%d", i, topN, botN)
				}
				if topX <= botX+3 {
					t.Errorf("line %d: synthetic oblique glyph did not slant right: topX=%.2f bottomX=%.2f (y=[%d,%d])", i, topX, botX, minY, maxY)
				}
			}
		})
	}

	// Installed upright-only CJK families on macOS also get synthetic oblique across weights.
	for _, fam := range []string{"PingFang SC", "Hiragino Sans"} {
		if probe := familyFont(driver.Family{Name: fam}, 16, ""); probe == 0 {
			continue
		} else {
			Release(probe)
		}
		for _, weight := range []driver.FontWeight{driver.FontWeightNormal, driver.FontWeightBold} {
			f := Font(driver.Font{Family: fam, Size: 18, Weight: weight, Italic: true})
			traits := ctFontGetSymbolicTraits(f)
			mat := ctFontGetMatrix(f)
			Release(f)
			if traits&ctFontItalicTrait == 0 {
				assertNear(t, fam+" oblique matrix.C", mat.C, wantC)
			} else {
				assertNear(t, fam+" native italic matrix.C", mat.C, 0)
			}
		}
	}
}

func TestNativeItalicFamiliesKeepIdentityMatrix(t *testing.T) {
	for _, fam := range []string{"", "Menlo", "Helvetica", "Times New Roman"} {
		for _, features := range []map[string]int{nil, {"liga": 0, "calt": 0}} {
			f := Font(driver.Font{
				Family:   fam,
				Size:     16,
				Weight:   driver.FontWeightNormal,
				Italic:   true,
				Features: features,
			})
			traits := ctFontGetSymbolicTraits(f)
			mat := ctFontGetMatrix(f)
			Release(f)
			if traits&ctFontItalicTrait == 0 {
				t.Errorf("family %q (features=%v) missing native italic trait", fam, features)
			}
			assertNear(t, fam+" matrix.C", mat.C, 0)
		}
	}
}

func TestSyntheticObliqueCascadeAvoidsDoubleSlant(t *testing.T) {
	wantC := syntheticObliqueMatrix.C
	const testFamily = "NSGoCascadeObliqueFont"
	if err := RegisterFont(buildOpenTypeFeatureTestFont(testFamily)); err != nil {
		t.Fatalf("RegisterFont(%s): %v", testFamily, err)
	}

	// Upright-only primary + native-italic fallback (Menlo):
	// CoreText applies the primary font's synthetic oblique matrix onto cascaded runs,
	// so Menlo must resolve to its upright face (Regular/Bold) and never double-slant Menlo-Italic.
	for _, tc := range []struct {
		name     string
		weight   driver.FontWeight
		features map[string]int
		wantPS   string
	}{
		{"normal", driver.FontWeightNormal, nil, "Menlo-Regular"},
		{"bold", driver.FontWeightBold, nil, "Menlo-Bold"},
		{"with-features", driver.FontWeightNormal, map[string]int{"ss01": 1}, "Menlo-Regular"},
	} {
		t.Run("upright-primary/"+tc.name, func(t *testing.T) {
			st := driver.TextStyle{
				Font: driver.Font{
					Family:   testFamily + ", Menlo",
					Size:     16,
					Weight:   tc.weight,
					Italic:   true,
					Features: tc.features,
				},
				Color: driver.RGB(0),
			}
			runs := runFonts(st, "A b")
			if len(runs) != 2 {
				t.Fatalf("got %d runs %+v, want 2", len(runs), runs)
			}
			if runs[0].italicTrait {
				t.Errorf("primary run unexpectedly has native italic trait: %+v", runs[0])
			}
			assertNear(t, "primary run matrix.C", runs[0].matrix.C, wantC)
			if runs[1].postScript != tc.wantPS {
				t.Errorf("fallback run face = %s, want %s (avoid double-slanting Menlo-Italic)", runs[1].postScript, tc.wantPS)
			}
			if runs[1].italicTrait {
				t.Errorf("fallback run has native italic trait AND synthetic matrix (double slant!): %+v", runs[1])
			}
			assertNear(t, "fallback run matrix.C", runs[1].matrix.C, wantC)
		})
	}

	// Native-italic primary (Menlo) + upright-only fallback (Hiragino Sans):
	// Menlo stays native Menlo-Italic with identity matrix; Hiragino Sans's
	// cascade descriptor carries syntheticObliqueMatrix (which CoreText
	// propagates onto the fallback run on macOS 27+, while macOS 26 and
	// earlier stamp the primary font's identity matrix onto cascade runs).
	if probe := familyFont(driver.Family{Name: "Hiragino Sans"}, 16, ""); probe != 0 {
		Release(probe)
		t.Run("native-primary-upright-fallback", func(t *testing.T) {
			st := driver.TextStyle{
				Font: driver.Font{
					Family: "Menlo, Hiragino Sans",
					Size:   16,
					Weight: driver.FontWeightNormal,
					Italic: true,
				},
				Color: driver.RGB(0),
			}
			// Verify styledCascade attached syntheticObliqueMatrix to the
			// Hiragino Sans descriptor regardless of OS cascade propagation.
			font := Font(st.Font)
			defer Release(font)
			fDesc := ctFontCopyFontDescriptor(font)
			defer Release(fDesc)
			cascade := ctFontDescriptorCopyAttr(fDesc, attrCascadeList)
			if cascade == 0 || cfArrayGetCount(cascade) == 0 {
				t.Fatalf("Font(%q) has empty cascade list", st.Font.Family)
			}
			defer Release(cascade)
			fbDesc := cfArrayGetValueAtIndex(cascade, 0)
			fbFont := ctFontCreateWithDescriptor(fbDesc, float64(st.Font.Size), 0)
			defer Release(fbFont)
			if ctFontGetSymbolicTraits(fbFont)&ctFontItalicTrait == 0 {
				assertNear(t, "cascade Hiragino Sans descriptor matrix.C", ctFontGetMatrix(fbFont).C, wantC)
			}

			runs := runFonts(st, "a中")
			if len(runs) != 2 {
				t.Fatalf("got %d runs %+v, want 2", len(runs), runs)
			}
			if !runs[0].italicTrait || !strings.Contains(runs[0].postScript, "Menlo-Italic") {
				t.Errorf("primary run = %+v, want Menlo-Italic", runs[0])
			}
			assertNear(t, "primary Menlo-Italic matrix.C", runs[0].matrix.C, 0)
			if runs[1].italicTrait {
				assertNear(t, "fallback native italic matrix.C", runs[1].matrix.C, 0)
			} else if coreTextHonorsCascadeMatrix() {
				assertNear(t, "fallback Hiragino Sans matrix.C", runs[1].matrix.C, wantC)
			} else {
				assertNear(t, "fallback Hiragino Sans matrix.C (macOS <= 26 ignores cascade matrices)", runs[1].matrix.C, 0)
			}
		})
	}

	// Native-italic primary (Didot) + native-italic fallback (Times New Roman):
	// Neither run takes a synthetic shear matrix.
	if probe := familyFont(driver.Family{Name: "Times New Roman"}, 16, ""); probe != 0 {
		Release(probe)
		t.Run("native-primary-native-fallback", func(t *testing.T) {
			st := driver.TextStyle{
				Font: driver.Font{
					Family: "Didot, Times New Roman",
					Size:   16,
					Weight: driver.FontWeightNormal,
					Italic: true,
				},
				Color: driver.RGB(0),
			}
			runs := runFonts(st, "aЖ")
			if len(runs) != 2 {
				t.Fatalf("got %d runs %+v, want 2", len(runs), runs)
			}
			for i, r := range runs {
				if !r.italicTrait {
					t.Errorf("run[%d] = %+v, want native italic trait", i, r)
				}
				assertNear(t, r.postScript+" matrix.C", r.matrix.C, 0)
			}
		})
	}
}
