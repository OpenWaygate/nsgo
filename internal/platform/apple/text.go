//go:build darwin

package apple

import (
	"math"
	"slices"
	"strings"
	"structs"
	"sync"
	"unicode/utf8"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

var (
	cfAttributedStringCreate      func(alloc, str, attrs uintptr) uintptr
	cfAttributedStringLength      func(uintptr) int
	cfAttributedStringSubstr      func(alloc, str uintptr, loc, length int) uintptr
	cfAttributedStringAttrsAt     func(str uintptr, loc int, effective *cfRange) uintptr
	cfArrayGetCount               func(uintptr) int
	cfArrayGetValueAtIndex        func(arr uintptr, i int) uintptr
	cgPathCreateWithRect          func(rect CGRect, transform uintptr) uintptr
	cgPathRelease                 func(uintptr)
	cgContextSaveGState           func(uintptr)
	cgContextRestoreGState        func(uintptr)
	cgContextTranslateCTM         func(ctx uintptr, x, y float64)
	cgContextScaleCTM             func(ctx uintptr, x, y float64)
	cgContextSetTextPosition      func(ctx uintptr, x, y float64)
	ctFontCreateUIFont            func(kind uint32, size float64, lang uintptr) uintptr
	ctFontCreateWithName          func(name uintptr, size float64, matrix uintptr) uintptr
	ctFontCopyFontDescriptor      func(font uintptr) uintptr
	ctFontCopyFamilyName          func(font uintptr) uintptr
	ctFontCopyPostScriptName      func(font uintptr) uintptr
	ctFontDescriptorCopyAttrs     func(desc, attrs uintptr) uintptr
	ctFontCreateWithDescriptor    func(desc uintptr, size float64, matrix uintptr) uintptr
	ctFontGetAscent               func(uintptr) float64
	ctFontGetDescent              func(uintptr) float64
	ctFontGetLeading              func(uintptr) float64
	ctFontGetSymbolicTraits       func(uintptr) uint32
	ctFontGetMatrix               func(uintptr) affine
	ctParagraphStyleCreate        func(settings unsafe.Pointer, n uintptr) uintptr
	ctFramesetterCreate           func(str uintptr) uintptr
	ctFramesetterSuggestSize      func(fs uintptr, loc, length int, attrs uintptr, width, height float64, fit uintptr) CGSize
	ctFramesetterCreateFrame      func(fs uintptr, loc, length int, path, attrs uintptr) uintptr
	ctFrameGetLines               func(frame uintptr) uintptr
	ctFrameGetLineOrigins         func(frame uintptr, loc, length int, origins *CGPoint)
	ctFrameDraw                   func(frame, ctx uintptr)
	ctLineGetTypographicBounds    func(line uintptr, ascent, descent, leading *float64) float64
	ctLineGetStringRange          func(line uintptr) cfRange
	ctLineCreateWithAttrString    func(str uintptr) uintptr
	ctLineCreateTruncatedLine     func(line uintptr, width float64, kind uint32, token uintptr) uintptr
	ctLineDraw                    func(line, ctx uintptr)
	ctLinePenOffsetForFlush       func(line uintptr, flush, width float64) float64
	ctLineTrailingWhitespace      func(line uintptr) float64
	ctLineIndexForPosition        func(line uintptr, p CGPoint) int
	ctLineOffsetForIndex          func(line uintptr, i int, secondary *float64) float64
	cfAttributedStringMutable     func(alloc uintptr, max int, str uintptr) uintptr
	cfAttributedStringSetAttrs    func(str uintptr, loc, length int, attrs uintptr, clear bool)
	ctLineGetGlyphRuns            func(line uintptr) uintptr
	ctRunGetGlyphCount            func(run uintptr) int
	ctRunGetStringRange           func(run uintptr) cfRange
	ctRunGetStringIndices         func(run uintptr, r cfRange, buffer *int)
	ctRunGetPositions             func(run uintptr, r cfRange, buffer *CGPoint)
	ctRunGetAdvances              func(run uintptr, r cfRange, buffer *CGSize)
	ctRunGetStatus                func(run uintptr) uint32
	ctRunGetAttributes            func(run uintptr) uintptr
	ctRunGetTypographicBounds     func(run uintptr, loc, length int, ascent, descent, leading *float64) float64
	ctRunDraw                     func(run, ctx uintptr, loc, length int)
	cfDictionaryCreateMutableCopy func(alloc uintptr, cap int, dict uintptr) uintptr
	cfDictionarySet               func(dict, key, val uintptr)
	ctFontGetCapHeight            func(uintptr) float64
	cgContextSetShadowWithColor   func(ctx uintptr, offset CGSize, blur float64, color uintptr)
	cgContextClipToRect           func(ctx uintptr, r CGRect)

	attrFont, attrColor, attrKern, attrUnderline, attrParagraph uintptr
	attrTraits, attrWeight, attrSymbolic, attrUnderlineColor    uintptr
	attrFeatureSettings, attrFeatureTag, attrFeatureValue       uintptr
	attrVariation                                               uintptr
	attrCascadeList, attrFamilyName, attrWidth, attrLanguage    uintptr
	attrMatrix                                                  uintptr
	attrHidden, attrTruncToken, hiddenAttrVal                   uintptr
	syntheticObliqueData                                        uintptr

	ctFontDescriptorCreateWithAttrs func(attrs uintptr) uintptr
	ctFontDescriptorCopyAttr        func(desc, attr uintptr) uintptr
	ctFontCreateCopyWithAttrs       func(font uintptr, size float64, matrix *affine, desc uintptr) uintptr
)

// A CFRange or CGSize argument above is declared as its two fields: both
// arm64 and x86-64 pass these 16-byte structs in two registers, as they
// pass two such scalars, and purego works out a struct argument's layout
// with reflection on every call, which cost more than the call itself.

func loadText(cf, cg uintptr) {
	ct := load("/System/Library/Frameworks/CoreText.framework/CoreText")
	reg := purego.RegisterLibFunc
	registerSyscall(&cfAttributedStringCreate, cf, "CFAttributedStringCreate")
	registerSyscall(&cfAttributedStringLength, cf, "CFAttributedStringGetLength")
	reg(&cfAttributedStringSubstr, cf, "CFAttributedStringCreateWithSubstring")
	reg(&cfAttributedStringAttrsAt, cf, "CFAttributedStringGetAttributes")
	registerSyscall(&cfArrayGetCount, cf, "CFArrayGetCount")
	registerSyscall(&cfArrayGetValueAtIndex, cf, "CFArrayGetValueAtIndex")
	reg(&cgPathCreateWithRect, cg, "CGPathCreateWithRect")
	registerSyscall(&cgPathRelease, cg, "CGPathRelease")
	registerSyscall(&cgContextSaveGState, cg, "CGContextSaveGState")
	registerSyscall(&cgContextRestoreGState, cg, "CGContextRestoreGState")
	reg(&cgContextTranslateCTM, cg, "CGContextTranslateCTM")
	reg(&cgContextScaleCTM, cg, "CGContextScaleCTM")
	reg(&cgContextSetTextPosition, cg, "CGContextSetTextPosition")
	reg(&ctFontCreateUIFont, ct, "CTFontCreateUIFontForLanguage")
	reg(&ctFontCreateWithName, ct, "CTFontCreateWithName")
	reg(&ctFontCopyFontDescriptor, ct, "CTFontCopyFontDescriptor")
	reg(&ctFontCopyFamilyName, ct, "CTFontCopyFamilyName")
	reg(&ctFontCopyPostScriptName, ct, "CTFontCopyPostScriptName")
	reg(&ctFontDescriptorCopyAttrs, ct, "CTFontDescriptorCreateCopyWithAttributes")
	reg(&ctFontCreateWithDescriptor, ct, "CTFontCreateWithFontDescriptor")
	reg(&ctFontGetAscent, ct, "CTFontGetAscent")
	reg(&ctFontGetDescent, ct, "CTFontGetDescent")
	reg(&ctFontGetLeading, ct, "CTFontGetLeading")
	reg(&ctFontGetSymbolicTraits, ct, "CTFontGetSymbolicTraits")
	reg(&ctFontGetMatrix, ct, "CTFontGetMatrix")
	reg(&ctParagraphStyleCreate, ct, "CTParagraphStyleCreate")
	registerSyscall(&ctFramesetterCreate, ct, "CTFramesetterCreateWithAttributedString")
	reg(&ctFramesetterSuggestSize, ct, "CTFramesetterSuggestFrameSizeWithConstraints")
	reg(&ctFramesetterCreateFrame, ct, "CTFramesetterCreateFrame")
	registerSyscall(&ctFrameGetLines, ct, "CTFrameGetLines")
	reg(&ctFrameGetLineOrigins, ct, "CTFrameGetLineOrigins")
	registerSyscall(&ctFrameDraw, ct, "CTFrameDraw")
	reg(&ctLineGetTypographicBounds, ct, "CTLineGetTypographicBounds")
	reg(&ctLineGetStringRange, ct, "CTLineGetStringRange")
	registerSyscall(&ctLineCreateWithAttrString, ct, "CTLineCreateWithAttributedString")
	reg(&ctLineCreateTruncatedLine, ct, "CTLineCreateTruncatedLine")
	registerSyscall(&ctLineDraw, ct, "CTLineDraw")
	reg(&ctLinePenOffsetForFlush, ct, "CTLineGetPenOffsetForFlush")
	reg(&ctLineTrailingWhitespace, ct, "CTLineGetTrailingWhitespaceWidth")
	reg(&ctLineIndexForPosition, ct, "CTLineGetStringIndexForPosition")
	reg(&ctLineOffsetForIndex, ct, "CTLineGetOffsetForStringIndex")
	reg(&cfAttributedStringMutable, cf, "CFAttributedStringCreateMutableCopy")
	reg(&cfAttributedStringSetAttrs, cf, "CFAttributedStringSetAttributes")
	registerSyscall(&ctLineGetGlyphRuns, ct, "CTLineGetGlyphRuns")
	registerSyscall(&ctRunGetGlyphCount, ct, "CTRunGetGlyphCount")
	reg(&ctRunGetStringRange, ct, "CTRunGetStringRange")
	reg(&ctRunGetStringIndices, ct, "CTRunGetStringIndices")
	reg(&ctRunGetPositions, ct, "CTRunGetPositions")
	reg(&ctRunGetAdvances, ct, "CTRunGetAdvances")
	reg(&ctRunGetStatus, ct, "CTRunGetStatus")
	registerSyscall(&ctRunGetAttributes, ct, "CTRunGetAttributes")
	reg(&ctRunGetTypographicBounds, ct, "CTRunGetTypographicBounds")
	reg(&ctRunDraw, ct, "CTRunDraw")
	reg(&cfDictionaryCreateMutableCopy, cf, "CFDictionaryCreateMutableCopy")
	reg(&cfDictionarySet, cf, "CFDictionarySetValue")
	reg(&ctFontGetCapHeight, ct, "CTFontGetCapHeight")
	reg(&cgContextSetShadowWithColor, cg, "CGContextSetShadowWithColor")
	reg(&cgContextClipToRect, cg, "CGContextClipToRect")
	attrFont = constant(ct, "kCTFontAttributeName")
	attrColor = constant(ct, "kCTForegroundColorAttributeName")
	attrKern = constant(ct, "kCTKernAttributeName")
	attrUnderline = constant(ct, "kCTUnderlineStyleAttributeName")
	attrParagraph = constant(ct, "kCTParagraphStyleAttributeName")
	attrTraits = constant(ct, "kCTFontTraitsAttribute")
	attrWeight = constant(ct, "kCTFontWeightTrait")
	attrSymbolic = constant(ct, "kCTFontSymbolicTrait")
	attrUnderlineColor = constant(ct, "kCTUnderlineColorAttributeName")
	attrFeatureSettings = constant(ct, "kCTFontFeatureSettingsAttribute")
	attrVariation = constant(ct, "kCTFontVariationAttribute")
	attrCascadeList = constant(ct, "kCTFontCascadeListAttribute")
	attrFamilyName = constant(ct, "kCTFontFamilyNameAttribute")
	attrWidth = constant(ct, "kCTFontWidthTrait")
	attrLanguage = constant(ct, "kCTLanguageAttributeName")
	attrMatrix = constant(ct, "kCTFontMatrixAttribute")
	attrFeatureTag = constant(ct, "kCTFontOpenTypeFeatureTag")
	attrFeatureValue = constant(ct, "kCTFontOpenTypeFeatureValue")
	attrHidden = CFString("NSGoHidden")
	attrTruncToken = CFString("NSGoTruncToken")
	hiddenAttrVal = int32Number(1)
	syntheticObliqueData = cfDataCreate(0, (*byte)(unsafe.Pointer(&syntheticObliqueMatrix)), int(unsafe.Sizeof(syntheticObliqueMatrix)))
	reg(&ctFontDescriptorCreateWithAttrs, ct, "CTFontDescriptorCreateWithAttributes")
	reg(&ctFontDescriptorCopyAttr, ct, "CTFontDescriptorCopyAttribute")
	reg(&ctFontCreateCopyWithAttrs, ct, "CTFontCreateCopyWithAttributes")
	loadInline(ct, cg)
}

// CoreText weights of CSS's 100 to 900, from UIFontWeight.
var weights = [...]float64{-0.8, -0.6, -0.4, 0, 0.23, 0.3, 0.4, 0.56, 0.62}

const ctFontItalicTrait uint32 = 1 << 0

// syntheticObliqueMatrix shears upright glyphs right by 14 degrees
// (CSS Fonts 4's default oblique angle, matching WebKit/Skia) when a font
// family lacks a native italic face, since CoreText does not synthesize
// oblique glyphs on its own.
var syntheticObliqueMatrix = affine{A: 1, C: math.Tan(14 * math.Pi / 180), D: 1}

// fontKey identifies a font by everything that chooses one. A table
// of numbers has two or three of these for the whole screen, and asks for
// them once per changed cell per frame.
type fontKey struct {
	family   string
	language string
	size     float64
	weight   driver.FontWeight
	italic   bool
	variant  driver.FontVariant
	axes     string
	features string
}

// fontKeyOf returns the key Font and fontStrut cache f under.
func fontKeyOf(f driver.Font) fontKey {
	return fontKey{
		family:   f.Family,
		language: f.Language,
		size:     float64(f.Size),
		weight:   f.Weight,
		italic:   f.Italic,
		variant:  f.Variant,
		axes:     driver.FontAxesKey(f),
		features: driver.FontFeaturesKey(f),
	}
}

// fontCacheLimit bounds the cache. A screen uses a handful of fonts; an
// app that animates its font size would otherwise add one per frame.
const fontCacheLimit = 64

var fontCache = newRefCache[fontKey](fontCacheLimit)

var fontStrutCache struct {
	sync.RWMutex
	entries map[fontKey]strutSpec
}

// clearFontStrutCache drops cached font strut metrics when RegisterFont adds a
// new font family that may supersede an earlier fallback lookup.
func clearFontStrutCache() {
	fontStrutCache.Lock()
	clear(fontStrutCache.entries)
	fontStrutCache.Unlock()
}

// fontStrut returns the immutable ascent, descent and leading metrics of f,
// caching them per fontKey so Prepare does not repeat three reflected CoreText
// calls on every text run.
func fontStrut(f driver.Font) strutSpec {
	k := fontKeyOf(f)
	fontStrutCache.RLock()
	s, ok := fontStrutCache.entries[k]
	fontStrutCache.RUnlock()
	if ok {
		return s
	}
	ref := Font(f)
	s = strutSpec{
		ascent:  ctFontGetAscent(ref),
		descent: ctFontGetDescent(ref),
		leading: ctFontGetLeading(ref),
	}
	Release(ref)
	fontStrutCache.Lock()
	if fontStrutCache.entries == nil || len(fontStrutCache.entries) >= fontCacheLimit {
		fontStrutCache.entries = make(map[fontKey]strutSpec, fontCacheLimit)
	}
	fontStrutCache.entries[k] = s
	fontStrutCache.Unlock()
	return s
}

// Font returns a CTFont (an NSFont or UIFont) for f: the system face
// unless f names a family. The caller releases it.
//
// Fonts are immutable and few, so they are built once and handed out
// again by reference. Building one is seven CoreText calls through purego;
// a frame of a table asks for the same font forty times.
func Font(f driver.Font) uintptr {
	k := fontKeyOf(f)
	if ref := fontCache.get(k); ref != 0 {
		return ref
	}
	font := buildFont(f)
	if font == 0 {
		return 0
	}
	return fontCache.put(k, font)
}

// buildFont returns a new CTFont for f. The caller releases it.
func buildFont(f driver.Font) uintptr {
	font := buildFace(f)
	if font == 0 {
		return 0
	}
	axes := driver.ResolvedFontAxes(f)
	features := driver.ResolvedFontFeatures(f)
	if len(axes) > 0 || len(features) > 0 {
		font = withVariationsAndFeatures(font, axes, features)
	}
	return font
}

// withVariationsAndFeatures returns a copy of font with the given OpenType
// variation axes and feature settings applied, releasing font.
func withVariationsAndFeatures(font uintptr, axes []driver.FontAxis, features []driver.FontFeature) uintptr {
	var keys, values, owned []uintptr
	if len(axes) > 0 {
		axisKeys := make([]uintptr, len(axes))
		axisVals := make([]uintptr, len(axes))
		for i, a := range axes {
			axisKeys[i] = int32Number(int32(driver.FontTagBE(a.Tag)))
			axisVals[i] = float64Number(float64(a.Value))
			owned = append(owned, axisKeys[i], axisVals[i])
		}
		varDict := dictionary(axisKeys, axisVals)
		keys = append(keys, attrVariation)
		values = append(values, varDict)
		owned = append(owned, varDict)
	}
	if len(features) > 0 {
		items := make([]uintptr, len(features))
		for i, feat := range features {
			t := CFString(feat.Tag)
			v := int32Number(int32(feat.Value))
			items[i] = dictionary([]uintptr{attrFeatureTag, attrFeatureValue}, []uintptr{t, v})
			owned = append(owned, t, v, items[i])
		}
		list := cfArray(items)
		keys = append(keys, attrFeatureSettings)
		values = append(values, list)
		owned = append(owned, list)
	}
	attrs := dictionary(keys, values)
	desc := ctFontDescriptorCreateWithAttrs(attrs)
	out := ctFontCreateCopyWithAttrs(font, 0, nil, desc)
	for _, ref := range append(owned, attrs, desc, font) {
		Release(ref)
	}
	return out
}

// listedFont returns a new CTFont of the first family of f's list the
// system has, taking what it lacks from the others it has, in their order,
// before the system's fallback fonts: CoreText's cascade list.
func listedFont(f driver.Font) uintptr {
	var fonts []uintptr
	for _, family := range driver.FontFamilies(f.Family) {
		if font := familyFont(family, f.Size, f.Language); font != 0 {
			fonts = append(fonts, font)
		}
	}
	if len(fonts) == 0 {
		const uiFontSystem = 2
		return uiFont(uiFontSystem, f.Size, f.Language)
	}
	if len(fonts) == 1 {
		return fonts[0]
	}
	first := fonts[0]
	descriptors := make([]uintptr, len(fonts)-1)
	for i, font := range fonts[1:] {
		descriptors[i] = ctFontCopyFontDescriptor(font)
		Release(font)
	}
	list := cfArray(descriptors)
	attrs := dictionary([]uintptr{attrCascadeList}, []uintptr{list})
	desc := ctFontDescriptorCreateWithAttrs(attrs)
	out := ctFontCreateCopyWithAttrs(first, 0, nil, desc)
	for _, ref := range append(descriptors, list, attrs, desc, first) {
		Release(ref)
	}
	return out
}

// styledCascade returns a new cascade list of cascade's families with traits,
// the weight and slant asked for: listedFont's entries name the regular faces
// they were made from, which CoreText would otherwise use for every character
// the first family lacks. When synthesizeOblique is true (an italic request
// whose primary face is natively italic and keeps an identity matrix), fallback
// entries lacking a native italic face take syntheticObliqueMatrix on their
// descriptor.
func styledCascade(cascade, traits uintptr, synthesizeOblique bool, size driver.Points) uintptr {
	descriptors := make([]uintptr, cfArrayGetCount(cascade))
	for i := range descriptors {
		old := cfArrayGetValueAtIndex(cascade, i)
		family := ctFontDescriptorCopyAttr(old, attrFamilyName)
		var attrs, d uintptr
		if family == 0 || strings.HasPrefix(GoString(objc.ID(family)), ".") {
			// The system's UI fonts take the traits onto their own descriptor, as buildFace does.
			attrs = dictionary([]uintptr{attrTraits}, []uintptr{traits})
			d = ctFontDescriptorCopyAttrs(old, attrs)
		} else {
			attrs = dictionary([]uintptr{attrFamilyName, attrTraits}, []uintptr{family, traits})
			d = ctFontDescriptorCreateWithAttrs(attrs)
		}
		Release(attrs)
		Release(family)
		if synthesizeOblique && d != 0 {
			probe := ctFontCreateWithDescriptor(d, float64(size), 0)
			needsOblique := probe != 0 && (ctFontGetSymbolicTraits(probe)&ctFontItalicTrait) == 0
			Release(probe)
			if needsOblique {
				matAttrs := dictionary([]uintptr{attrMatrix}, []uintptr{syntheticObliqueData})
				slanted := ctFontDescriptorCopyAttrs(d, matAttrs)
				Release(matAttrs)
				Release(d)
				d = slanted
			}
		}
		descriptors[i] = d
	}
	list := cfArray(descriptors)
	for _, descriptor := range descriptors {
		Release(descriptor)
	}
	return list
}

// familyFont returns a new CTFont of a family, 0 for a named one the
// system does not have: CTFontCreateWithName answers those with another.
func familyFont(family driver.Family, size driver.Points, language string) uintptr {
	const uiFontSystem, uiFontUserFixedPitch = 2, 1
	switch family.Kind {
	case driver.FamilySystem, driver.FamilyRounded:
		return uiFont(uiFontSystem, size, language)
	case driver.FamilyMonospace:
		return uiFont(uiFontUserFixedPitch, size, language)
	case driver.FamilySerif:
		family.Name = "Times New Roman"
	}
	name := CFString(family.Name)
	defer Release(name)
	font := ctFontCreateWithName(name, float64(size), 0)
	if font == 0 {
		return 0
	}
	have := ctFontCopyFamilyName(font)
	full := ctFontCopyPostScriptName(font)
	defer Release(have)
	defer Release(full)
	if GoString(objc.ID(have)) != family.Name && GoString(objc.ID(full)) != family.Name {
		Release(font)
		return 0
	}
	return font
}

func uiFont(kind uint32, size driver.Points, language string) uintptr {
	var lang uintptr
	if language != "" {
		lang = CFString(language)
		defer Release(lang)
	}
	return ctFontCreateUIFont(kind, float64(size), lang)
}

// buildFace returns a new CTFont of f's family, size, weight and slant.
func buildFace(f driver.Font) uintptr {
	var base uintptr
	if f.Family == driver.FontMonospace {
		const uiFontUserFixedPitch = 1
		base = uiFont(uiFontUserFixedPitch, f.Size, f.Language)
	} else if f.Family != "" {
		base = listedFont(f)
	} else {
		const uiFontSystem = 2
		base = uiFont(uiFontSystem, f.Size, f.Language)
	}
	if f.Weight == driver.FontWeightNormal && !f.Italic {
		return base
	}
	i := min(max(int(f.Weight+50)/100, 1), 9) - 1
	weight := float64Number(weights[i])
	var symbolic int32
	if f.Italic {
		symbolic = int32(ctFontItalicTrait)
	}
	sym := int32Number(symbolic)
	width := float64Number(0)
	traits := dictionary([]uintptr{attrWeight, attrSymbolic, attrWidth}, []uintptr{weight, sym, width})
	desc := ctFontCopyFontDescriptor(base)
	family := ctFontCopyFamilyName(base)
	var primaryDesc, primaryAttrs uintptr
	if strings.HasPrefix(GoString(objc.ID(family)), ".") {
		// The system's UI fonts take the traits onto their own descriptor.
		primaryAttrs = dictionary([]uintptr{attrTraits}, []uintptr{traits})
		primaryDesc = ctFontDescriptorCopyAttrs(desc, primaryAttrs)
	} else {
		// A named face's descriptor keeps its face over the traits, so the
		// face is matched in its family.
		primaryAttrs = dictionary([]uintptr{attrFamilyName, attrTraits}, []uintptr{family, traits})
		primaryDesc = ctFontDescriptorCreateWithAttrs(primaryAttrs)
	}
	font := ctFontCreateWithDescriptor(primaryDesc, float64(f.Size), 0)
	primarySlanted := font != 0 && f.Italic && (ctFontGetSymbolicTraits(font)&ctFontItalicTrait) == 0
	// A list's later families take the weight and slant too.
	var cascade, cascadeAttrs, cascadeDesc uintptr
	if list := ctFontDescriptorCopyAttr(desc, attrCascadeList); list != 0 {
		cascadeTraits := traits
		var uprightSym, uprightTraits uintptr
		if primarySlanted {
			// CoreText applies a non-identity primary font matrix onto every
			// cascaded fallback run, ignoring per-descriptor matrices. Request
			// upright faces for fallback families so families with a native
			// italic face are not double-slanted.
			uprightSym = int32Number(0)
			uprightTraits = dictionary([]uintptr{attrWeight, attrSymbolic, attrWidth}, []uintptr{weight, uprightSym, width})
			cascadeTraits = uprightTraits
		}
		cascade = styledCascade(list, cascadeTraits, f.Italic && !primarySlanted, f.Size)
		Release(list)
		Release(uprightTraits)
		Release(uprightSym)
		cascadeAttrs = dictionary([]uintptr{attrCascadeList}, []uintptr{cascade})
		cascadeDesc = ctFontDescriptorCreateWithAttrs(cascadeAttrs)
	}
	if font != 0 && (primarySlanted || cascadeDesc != 0) {
		var matrix *affine
		if primarySlanted {
			matrix = &syntheticObliqueMatrix
		}
		styled := ctFontCreateCopyWithAttrs(font, 0, matrix, cascadeDesc)
		Release(font)
		font = styled
	}
	for _, ref := range []uintptr{weight, sym, width, traits, family, primaryAttrs, primaryDesc, cascade, cascadeAttrs, cascadeDesc, desc, base} {
		Release(ref)
	}
	return font
}

type paragraphSetting struct {
	_     structs.HostLayout
	spec  uint32
	size  uintptr
	value unsafe.Pointer
}

// CoreText alignments and paragraph specifiers.
const (
	alignLeft, alignRight, alignCenter = 0, 1, 2
	alignJustified                     = 3
	specAlignment                      = 0
	// specBaseWritingDirection's values are CTWritingDirection's: left
	// to right 0, right to left 1.
	specBaseWritingDirection = 13
	specMaxLineHeight        = 8
	specMinLineHeight        = 9
)

// CoreText's underline styles and patterns.
const (
	underlineSingle = 0x01
	underlineDouble = 0x09
	underlineDot    = 0x0100
	underlineDash   = 0x0200
)

// LanguageAttr is CoreText's kCTLanguageAttributeName, which selects language-specific Han glyph forms, fallback fonts and line breaking.
func LanguageAttr() objc.ID { return objc.ID(attrLanguage) }

// SetKern gives a mutable dictionary of AppKit's or UIKit's text attributes the letter spacing of a core.Text, NSKernAttributeName being kCTKernAttributeName. A kern of 0 would turn the font's own kerning off, so 0 sets none.
func SetKern(attrs objc.ID, spacing driver.Points) {
	if spacing != 0 {
		attrs.Send(sel("setObject:forKey:"), nsNumber(float64(spacing)), objc.ID(attrKern))
	}
}

// KernStorage gives the n UTF-16 units of a text view's storage the letter spacing of SetKern.
func KernStorage(storage objc.ID, n uint, spacing driver.Points) {
	r := NSRange{Length: n}
	if spacing != 0 {
		storage.Send(sel("addAttribute:value:range:"), objc.ID(attrKern), nsNumber(float64(spacing)), r)
	} else {
		storage.Send(sel("removeAttribute:range:"), objc.ID(attrKern), r)
	}
}

// runAttributes returns a new dictionary of what st sets per character:
// font, color, letter spacing and underline, plus extra keys and values.
// An underline CoreText cannot draw is drawn from the lines instead. The caller releases
// it.
func runAttributes(st driver.TextStyle, keys, values []uintptr, noUnderline, noLanguage bool) uintptr {
	font := Font(st.Font)
	color := CGColor(st.Color)
	var line int32
	if !noUnderline && st.Decoration&driver.TextDecorationUnderline != 0 && !drawsUnderline(st) {
		switch st.DecorationStyle {
		case driver.DecorationDouble:
			line = underlineDouble
		case driver.DecorationDotted:
			line = underlineSingle | underlineDot
		case driver.DecorationDashed:
			line = underlineSingle | underlineDash
		default:
			line = underlineSingle
		}
	}
	underline := int32Number(line)
	owned := []uintptr{font, color, underline}
	keys = append(keys, attrFont, attrColor, attrUnderline)
	values = append(values, font, color, underline)
	if !noLanguage && st.Font.Language != "" {
		lang := CFString(driver.KeepAllLanguage(st.Font.Language))
		keys, values, owned = append(keys, attrLanguage), append(values, lang), append(owned, lang)
	}
	if line != 0 && st.DecorationColor != 0 {
		c := CGColor(st.DecorationColor)
		keys, values, owned = append(keys, attrUnderlineColor), append(values, c), append(owned, c)
	}
	// A kern of 0 would turn the font's own kerning off.
	if st.LetterSpacing != 0 {
		kern := float64Number(float64(st.LetterSpacing))
		keys, values, owned = append(keys, attrKern), append(values, kern), append(owned, kern)
	}
	attrs := dictionary(keys, values)
	for _, ref := range owned {
		Release(ref)
	}
	return attrs
}

// emptyLinePad opens each empty line between two line breaks in the string
// CoreText lays out. A framesetter that hangs a line's last punctuation
// past the frame's edge, as it does a CJK full stop, takes the break after
// it and the next one into that line, and the empty line between them is
// gone; a character on the empty line keeps it. It is zero-width and
// default-ignorable, so the line draws as it did.
const emptyLinePad = '\u200b'

// isLineBreak reports whether r ends a line.
func isLineBreak(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// utf16Offsets returns text as CoreText lays it out, with emptyLinePad
// opening each empty line and invalid UTF-8 bytes replaced by U+FFFD so
// CFStringCreateWithBytes never fails, and maps text's UTF-8 byte offsets to
// that string's UTF-16 offsets and back: toUTF16 has an entry per byte and one
// past the end, toUTF8 one per UTF-16 unit and one past the end, a pad's
// the byte offset of the break after it. pads holds the pads' UTF-16
// offsets, in order.
func utf16Offsets(text string) (laid string, toUTF16, toUTF8, pads []int) {
	toUTF16 = make([]int, len(text)+1)
	n := 0
	var b strings.Builder
	rewriting := false
	startRewrite := func(i int) {
		if !rewriting {
			b.Grow(len(text) + 3)
			b.WriteString(text[:i])
			rewriting = true
		}
	}
	prev := rune(-1)
	for i := 0; i < len(text); {
		r, w := utf8.DecodeRuneInString(text[i:])
		if isLineBreak(r) && isLineBreak(prev) && (prev != '\r' || r != '\n') {
			startRewrite(i)
			b.WriteRune(emptyLinePad)
			toUTF8 = append(toUTF8, i)
			pads = append(pads, n)
			n++
		}
		if r == utf8.RuneError && w == 1 {
			startRewrite(i)
			b.WriteRune(utf8.RuneError)
		} else if rewriting {
			b.WriteString(text[i : i+w])
		}
		prev = r
		for j := range w {
			toUTF16[i+j] = n
		}
		units := 1
		if r >= 0x10000 {
			units = 2
		}
		for range units {
			toUTF8 = append(toUTF8, i)
		}
		n += units
		i += w
	}
	toUTF16[len(text)] = n
	toUTF8 = append(toUTF8, len(text))
	if !rewriting {
		return text, toUTF16, toUTF8, nil
	}
	return b.String(), toUTF16, toUTF8, pads
}

// textOffset returns the text's UTF-16 offset of i, a UTF-16 offset of
// the string CoreText lays out: pads before it left out, a pad at the
// offset of the break after it.
func textOffset(pads []int, i int) int {
	k, _ := slices.BinarySearch(pads, i)
	return i - k
}

// attrsKey is everything buildAttributes reads: the style, whether the
// text has attachments (a line holding one may grow past its line
// height), and whether it is a whole text, which alone takes the
// paragraph style. All are small and fixed, so all belong in the key.
type attrsKey struct {
	st              driver.TextStyleKey
	withAttachments bool
	paragraph       bool
	hidden          bool
	noUnderline     bool
	noLanguage      bool
}

// attrsCacheLimit bounds the cache. A screen has a handful of styles.
const attrsCacheLimit = 256

var attrsCache = newRefCache[attrsKey](attrsCacheLimit)

// textAttributes returns a new CFDictionary of a whole text's attributes:
// what st sets per character and the paragraph style its alignment and
// line height ask for. The caller releases it.
//
// The attributes depend on the style, never on the text — except that a
// line holding an attachment may grow past its line height, which the
// paragraph style says. A screen builds a handful and asks for them again
// for every cell of every frame: without the cache each ask rebuilt a
// font, a colour, four CFNumbers, a paragraph style and the dictionary,
// all through purego.
func textAttributes(st driver.TextStyle, withAttachments bool) uintptr {
	return attributes(attrsKey{st: driver.TextStyleKeyOf(st), withAttachments: withAttachments, paragraph: true}, st)
}

// spanAttributes returns a new CFDictionary of what a span sets per
// character. The paragraph style belongs to the whole text, as NSH sets
// it, so a span's own alignment or line height changes nothing. The
// caller releases it.
func spanAttributes(st driver.TextStyle) uintptr {
	return attributes(attrsKey{st: driver.TextStyleKeyOf(st)}, st)
}

// attributes returns the cached dictionary for k, building it on a miss.
func attributes(k attrsKey, st driver.TextStyle) uintptr {
	if d := attrsCache.get(k); d != 0 {
		return d
	}
	d := buildAttributes(k, st)
	if d == 0 {
		return 0
	}
	return attrsCache.put(k, d)
}

// buildAttributes returns a new dictionary of k's attributes: the font,
// colour, letter spacing and underline from runAttributes, plus, for a
// whole text, the paragraph style its alignment and line height ask for.
// The caller releases it.
func buildAttributes(k attrsKey, st driver.TextStyle) uintptr {
	var keys, values, owned []uintptr
	if k.paragraph {
		// Start and end follow the base direction.
		start, end := uint8(alignLeft), uint8(alignRight)
		direction := int8(0)
		if st.RTL {
			start, end, direction = alignRight, alignLeft, 1
		}
		align := start
		switch st.Align {
		case driver.TextAlignCenter:
			align = alignCenter
		case driver.TextAlignEnd:
			align = end
		case driver.TextAlignJustify:
			align = alignJustified
		}
		lineHeight := float64(st.LineHeight)
		settings := []paragraphSetting{{spec: specAlignment, size: 1, value: unsafe.Pointer(&align)},
			{spec: specBaseWritingDirection, size: 1, value: unsafe.Pointer(&direction)}}
		if lineHeight > 0 {
			settings = append(settings, paragraphSetting{spec: specMinLineHeight, size: 8, value: unsafe.Pointer(&lineHeight)})
			// A line grows where an attachment reaches past it.
			if !k.withAttachments {
				settings = append(settings, paragraphSetting{spec: specMaxLineHeight, size: 8, value: unsafe.Pointer(&lineHeight)})
			}
		}
		para := ctParagraphStyleCreate(unsafe.Pointer(&settings[0]), uintptr(len(settings)))
		keys, values, owned = append(keys, attrParagraph), append(values, para), append(owned, para)
	}
	if k.hidden {
		keys, values = append(keys, attrHidden), append(values, hiddenAttrVal)
	}
	attrs := runAttributes(st, keys, values, k.noUnderline || k.hidden, k.noLanguage)
	for _, ref := range owned {
		Release(ref)
	}
	return attrs
}

// needsLanguageAttr reports whether CoreText needs kCTLanguageAttributeName for
// text in lang. For English and CJK languages (en, zh, ja, ko), ASCII and
// Latin-1 text needs no language tag; setting kCTLanguageAttributeName forces
// CoreText to query CFBundleCopyLocalizationsForPreferences and ICU's
// ualoc_localizationsToUse on every CTLine and CTFramesetter creation.
func needsLanguageAttr(text, lang string) bool {
	if lang == "" {
		return false
	}
	base := lang
	if i := strings.IndexAny(base, "-_"); i >= 0 {
		base = base[:i]
	}
	switch {
	case strings.EqualFold(base, "en"),
		strings.EqualFold(base, "zh"),
		strings.EqualFold(base, "ja"),
		strings.EqualFold(base, "ko"):
		for i := 0; i < len(text); {
			b := text[i]
			if b < utf8.RuneSelf {
				i++
				continue
			}
			r, w := utf8.DecodeRuneInString(text[i:])
			if r >= 0x1100 {
				return true
			}
			i += w
		}
		return false
	default:
		return true
	}
}

// attributed returns a new CFAttributedString of laid, t's text as
// utf16Offsets lays it out, its spans styled over its style. The caller
// releases it.
func attributed(t *driver.AttributedText, laid string, toUTF16 []int, fonts []driver.FontExtent) uintptr {
	hasHidden := t.HasHidden()
	noLang := !needsLanguageAttr(laid, t.Style.Font.Language)
	attrs := attributes(attrsKey{st: driver.TextStyleKeyOf(t.Style), withAttachments: len(t.Attachments) > 0, paragraph: true, noUnderline: hasHidden, noLanguage: noLang}, t.Style)
	str := CFString(laid)
	out := cfAttributedStringCreate(0, str, attrs)
	Release(str)
	Release(attrs)
	if len(t.Spans) == 0 && len(t.Attachments) == 0 {
		return out
	}
	m := cfAttributedStringMutable(0, 0, out)
	Release(out)
	for _, sp := range t.Spans {
		start, end := min(max(sp.Start, 0), len(t.Text)), min(max(sp.End, 0), len(t.Text))
		if end <= start {
			continue
		}
		a := attributes(attrsKey{st: driver.TextStyleKeyOf(sp.Style), hidden: sp.Hidden, noUnderline: hasHidden, noLanguage: !needsLanguageAttr(t.Text[start:end], sp.Style.Font.Language)}, sp.Style)
		r := cfRange{Location: toUTF16[start], Length: toUTF16[end] - toUTF16[start]}
		cfAttributedStringSetAttrs(m, r.Location, r.Length, a, false)
		Release(a)
	}
	// An attachment's placeholder is a run of its size that draws nothing.
	for i, at := range t.Attachments {
		if at.Offset < 0 || at.Offset >= len(t.Text) {
			continue
		}
		above, below := at.Extent(fonts[i])
		d := runDelegate(extent{above: float64(above), below: float64(below), width: float64(at.Size.Width)})
		st := placeholderStyle(t, at.Offset)
		st.Color = 0
		a := runAttributes(st, []uintptr{attrRunDelegate}, []uintptr{d}, true, true)
		r := cfRange{Location: toUTF16[at.Offset], Length: toUTF16[at.Offset+len(string(driver.AttachmentRune))] - toUTF16[at.Offset]}
		cfAttributedStringSetAttrs(m, r.Location, r.Length, a, false)
		Release(a)
		Release(d)
	}
	return m
}

// placeholderStyle is the style of the span at byte offset i: the font an
// attachment there is placed against.
func placeholderStyle(t *driver.AttributedText, i int) driver.TextStyle {
	for _, sp := range t.Spans {
		if sp.Start <= i && i < sp.End {
			return sp.Style
		}
	}
	return t.Style
}

// TextEngine implements core.TextEngine with CoreText. Strikethrough and
// span backgrounds, which CoreText has no attributes for, are drawn from
// the lines' offsets; attachments' placeholders are sized by run
// delegates.
type TextEngine struct{}

// Prepare implements core.TextEngine. It is safe off the main thread.
func (TextEngine) Prepare(t *driver.AttributedText) driver.PreparedText {
	plainASCII := isASCIILine(t.Text)
	var laid string
	var toUTF16, toUTF8, pads []int
	var decos []decoration
	var fonts []driver.FontExtent
	if len(t.Attachments) > 0 {
		fonts = make([]driver.FontExtent, len(t.Attachments))
		for i, at := range t.Attachments {
			fonts[i] = fontExtent(placeholderStyle(t, at.Offset))
		}
	}
	if plainASCII && len(t.Spans) == 0 && len(t.Attachments) == 0 {
		laid = t.Text
		if t.Style.Decoration != 0 {
			_, toUTF16, toUTF8, _ = utf16Offsets(t.Text)
			decos = decorations(t, toUTF16)
		}
	} else {
		laid, toUTF16, toUTF8, pads = utf16Offsets(t.Text)
		decos = decorations(t, toUTF16)
	}
	str := attributed(t, laid, toUTF16, fonts)
	strut := fontStrut(t.Style.Font)
	if t.Style.LineHeight > 0 {
		strut.minLineHeight = float64(t.Style.LineHeight)
		if len(t.Attachments) == 0 {
			strut.maxLineHeight = float64(t.Style.LineHeight)
		}
	}
	p := &prepared{str: str, style: t.Style, maxLines: t.MaxLines, ellipsize: t.Ellipsize,
		shadow: t.Shadow, strut: strut, hasHidden: t.HasHidden(), plainASCII: plainASCII, text: t.Text, toUTF8: toUTF8,
		toUTF16: toUTF16, pads: pads, decos: decos, atts: t.Attachments, fonts: fonts}
	p.oneLine = oneLineFast && (plainASCII || len(t.Spans) == 0 && isSingleLine(t.Text)) && len(t.Attachments) == 0 && len(p.decos) == 0 && t.Style.LineHeight == 0
	if p.oneLine || p.maxLines > 0 && p.ellipsize != driver.EllipsizeClip {
		p.flush = flushOf(t.Style)
	}
	if len(laid) == 0 {
		p.emptyHeight = strut.ascent + strut.descent + strut.leading
		if t.Style.LineHeight > 0 {
			p.emptyHeight = float64(t.Style.LineHeight)
		}
	}
	return p
}

// ensureOffsets populates the UTF-8/UTF-16 offset tables lazily for plain
// single-line ASCII runs that skipped utf16Offsets during Prepare.
func (p *prepared) ensureOffsets() {
	if p.toUTF8 == nil {
		_, p.toUTF16, p.toUTF8, _ = utf16Offsets(p.text)
	}
}

// isASCIILine reports whether s is one line of ASCII with no tabs, whose UTF-8 and UTF-16 offsets match and which a text's font draws without falling back to another for some of its characters: a line whose runs fall back, Japanese in Menlo say, is taller as a CTLine than the framesetter lays it out on some macOS versions, so only an ASCII text takes the one-line shortcut.
func isASCIILine(s string) bool {
	for i := range len(s) {
		switch b := s[i]; {
		case b >= utf8.RuneSelf, b == '\n', b == '\r', b == '\t', b == '\v', b == '\f':
			return false
		}
	}
	return true
}

// isSingleLine reports whether s has no line breaks or tabs.
func isSingleLine(s string) bool {
	for _, r := range s {
		if r == '\t' || isLineBreak(r) {
			return false
		}
	}
	return true
}

type prepared struct {
	// fs is made when first needed: a text on one line never needs it
	// (oneLine).
	str, fs     uintptr
	style       driver.TextStyle
	maxLines    int
	ellipsize   driver.EllipsizeMode
	shadow      driver.TextShadow
	strut       strutSpec
	hasHidden   bool
	plainASCII  bool
	emptyHeight float64
	text        string
	toUTF8      []int // byte offsets of UTF-16 offsets
	toUTF16     []int
	pads        []int // utf16Offsets'
	decos       []decoration
	atts        []driver.TextAttachment
	fonts       []driver.FontExtent // the attachments'
	// measured caches Measure by wrap width: layout asks the same prepared
	// text its size at the width it tried before, two or three times per
	// frame for a table of numbers. Each entry costs one CTFramesetter call
	// through purego, so the answer is kept per width.
	m0Key    measureKey
	m0Size   driver.Size
	m0Set    bool
	measured map[measureKey]driver.Size
	// oneLine is set for a text that may be laid out as one CTLine where it fits: no breaks, attachments, drawn decorations or line height. A table's cells are; a framesetter typesets the text again for each size asked and each frame made, and line is typeset once. flush aligns that line or a truncated one.
	oneLine bool
	flush   float64
	line    uintptr
	// lineWidth, lineHeight, ascent and descent are line's, once it is made.
	lineWidth, lineHeight, ascent, descent float64
}

// oneLineFast lets texts on one line skip the framesetter; tests turn it
// off to compare.
var oneLineFast = true

// flushOf is where a paragraph of st aligns a line: 0 at the left, 1 at
// the right.
func flushOf(st driver.TextStyle) float64 {
	start, end := 0.0, 1.0
	if st.RTL {
		start, end = 1, 0
	}
	switch st.Align {
	case driver.TextAlignCenter:
		return 0.5
	case driver.TextAlignEnd:
		return end
	}
	return start
}

// framesetter is p's, made on first use.
func (p *prepared) framesetter() uintptr {
	if p.fs == 0 {
		p.fs = ctFramesetterCreate(p.str)
	}
	return p.fs
}

// hasTrailingSpace reports whether s may have trailing whitespace that CoreText
// excludes from typographic line width and flush alignment.
func hasTrailingSpace(s string) bool {
	if len(s) == 0 {
		return false
	}
	c := s[len(s)-1]
	return c <= ' ' || c >= 0x80
}

// fitsOneLine reports whether p is a text on one line no wider than
// width, making its line on first use.
func (p *prepared) fitsOneLine(width float64) bool {
	if !p.oneLine {
		return false
	}
	if p.line == 0 {
		var leading float64
		p.line = ctLineCreateWithAttrString(p.str)
		// As a frame measures it, without its trailing spaces.
		w := ctLineGetTypographicBounds(p.line, &p.ascent, &p.descent, &leading)
		if hasTrailingSpace(p.text) {
			w -= ctLineTrailingWhitespace(p.line)
		}
		p.lineWidth = w
		// A frame leaves a font's typographic leading out of its last line, or some of it, where the line's bounds add all of it: Hiragino Sans GB at 12 points is 19 points tall as a line and 13 in a frame. A text in such a font stays on the framesetter, for measuring and drawing alike.
		if leading != 0 || p.strut.leading != 0 {
			p.oneLine = false
			Release(p.line)
			p.line = 0
			return false
		}
		p.ascent = max(p.ascent, p.strut.ascent)
		p.descent = max(p.descent, p.strut.descent)
		// A frame puts a line's baseline on a whole point.
		p.lineHeight = framedHeight(math.Round(p.ascent) + p.descent)
	}
	return p.lineWidth <= width
}

// measureKey is a wrap width. Auto is a NaN, which no map can key on, so
// it gets its own field.
type measureKey struct {
	auto  bool
	width float32
}

func keyOf(maxWidth driver.Points) measureKey {
	if maxWidth.IsAuto() {
		return measureKey{auto: true}
	}
	return measureKey{width: float32(maxWidth)}
}

// unbounded is a size limit nothing reaches; tall is a frame height
// whose line origins keep their precision.
const (
	unbounded = math.MaxFloat32
	tall      = 1e7
)

func (p *prepared) Measure(maxWidth driver.Points) driver.Size {
	k := keyOf(maxWidth)
	if p.m0Set && p.m0Key == k {
		return p.m0Size
	}
	if size, ok := p.measured[k]; ok {
		return size
	}
	size := p.measure(maxWidth)
	if !p.m0Set {
		p.m0Key, p.m0Size, p.m0Set = k, size, true
		return size
	}
	if p.measured == nil {
		p.measured = make(map[measureKey]driver.Size, 2)
	}
	p.measured[k] = size
	return size
}

// measure is Measure without the cache.
func (p *prepared) measure(maxWidth driver.Points) driver.Size {
	if p.emptyHeight > 0 {
		return driver.Size{Height: driver.Points(framedHeight(p.emptyHeight))}
	}
	w := float64(unbounded)
	if !maxWidth.IsAuto() {
		w = float64(maxWidth)
		if w > 0 {
			// Wrapped where Layout wraps a box this wide: a line that fits only in the slack would otherwise measure on two lines and draw on one (#2733).
			w += wrapSlack
		}
	}
	if p.fitsOneLine(w) {
		return driver.Size{Width: withinSlack(p.lineWidth, maxWidth), Height: driver.Points(p.lineHeight)}
	}
	frameW := w
	if frameW <= 0 && p.maxLines <= 0 {
		// CTFramesetterSuggestFrameSizeWithConstraints treats width 0 as unbounded.
		frameW = float64(unbounded)
	}
	frame := p.frame(CGSize{Width: frameW, Height: tall})
	defer Release(frame)
	lines := ctFrameGetLines(frame)
	n := cfArrayGetCount(lines)
	if n == 0 {
		size := ctFramesetterSuggestSize(p.framesetter(), 0, 0, 0, w, unbounded, 0)
		return driver.Size{Width: driver.Points(size.Width), Height: driver.Points(size.Height)}
	}
	if p.maxLines > 0 && n > p.maxLines {
		return p.limitedSize(frame, lines, maxWidth)
	}
	_, _, _, height, width := stackFrameLines(frame, lines, n, tall, p.strut)
	return driver.Size{Width: withinSlack(width, maxWidth), Height: driver.Points(height)}
}

// wrapSlack is how much wider than its box Layout wraps a text, so that a box sized to a measured width rounding left a hair short still holds the lines measured. Measure wraps a bounded width there too, or a line only the slack fits would measure on two lines and draw on one.
const wrapSlack = 0.5

// withinSlack is width, a measure at maxWidth, kept to maxWidth where only the slack let it past.
func withinSlack(width float64, maxWidth driver.Points) driver.Points {
	if !maxWidth.IsAuto() && width > float64(maxWidth) && width <= float64(maxWidth)+wrapSlack {
		return maxWidth
	}
	return driver.Points(width)
}

// framedHeight rounds a height measured outside a framesetter up to a whole point, as a framesetter sizes a frame: CoreText puts lines on whole points, so its heights are whole points while its widths keep their fractions, which the core rounds up to a device pixel. A text cut to its line limit is then as tall as its lines uncut.
func framedHeight(h float64) float64 { return math.Ceil(h - 1e-3) }

// limitedSize keeps the height of the first maxLines wrapped lines.
func (p *prepared) limitedSize(frame, lines uintptr, maxWidth driver.Points) driver.Size {
	last := cfArrayGetValueAtIndex(lines, p.maxLines-1)
	_, _, _, height, _ := stackFrameLines(frame, lines, p.maxLines, tall, p.strut)
	h := driver.Points(height)
	if !maxWidth.IsAuto() && p.ellipsize != driver.EllipsizeClip {
		r := ctLineGetStringRange(last)
		p.ensureOffsets()
		c, _ := utf8.DecodeLastRuneInString(p.text[:p.toUTF8[r.Location+r.Length]])
		switch c {
		case '\n', '\r', '\v', '\f', '\u0085', '\u2028', '\u2029':
			// A forced break alone does not make the text wider.
		default:
			// The ellipsis can follow characters past the word wrap, so keep the width that lets those characters be drawn.
			return driver.Size{Width: maxWidth, Height: h}
		}
	}
	var w float64
	for i := range p.maxLines {
		w = max(w, ctLineGetTypographicBounds(cfArrayGetValueAtIndex(lines, i), nil, nil, nil))
	}
	return driver.Size{Width: driver.Points(w), Height: h}
}

func (p *prepared) frame(size CGSize) uintptr {
	path := rectPath(size)
	defer cgPathRelease(path)
	return ctFramesetterCreateFrame(p.framesetter(), 0, 0, path, 0)
}

// pathCacheLimit bounds the cache. Text boxes come in few sizes: a table's
// cells share one.
const pathCacheLimit = 128

var pathCache = newRefCache[CGSize](pathCacheLimit)

// rectPath returns a CGPath of a rectangle of size at the origin, the
// shape of a text frame. The caller releases it.
//
// Paths are immutable, so one is kept per size: each new one cost a
// CGRect argument, which purego lays out with reflection on every call.
func rectPath(size CGSize) uintptr {
	if path := pathCache.get(size); path != 0 {
		return path
	}
	return pathCache.put(size, cgPathCreateWithRect(Rect(0, 0, size.Width, size.Height), 0))
}

// Layout implements core.PreparedText: the CTFrame the main thread draws.
func (p *prepared) Layout(size driver.Size) driver.TextLayout {
	l := p.layout(size)
	if len(p.decos) > 0 || len(p.atts) > 0 {
		p.ensureOffsets()
		l.toUTF8 = p.toUTF8
		l.place(p.decos, p.atts, p.fonts, p.toUTF16)
	}
	return l
}

func (p *prepared) layout(size driver.Size) *Layout {
	l := &Layout{height: float64(size.Height), text: p.text, toUTF8: p.toUTF8, pads: p.pads, shadow: p.shadow, strut: p.strut, hasHidden: p.hasHidden}
	if p.emptyHeight > 0 {
		return l
	}
	// A pixel of slack keeps the last line, which rounding could drop.
	if width := float64(size.Width) + wrapSlack; p.fitsOneLine(width) {
		// Drawn as the last line of a limited text is, where a frame of
		// that width puts it.
		l.truncated, l.shown = cfRetain(p.line), 1
		var penX float64
		if !hasTrailingSpace(p.text) {
			if p.flush != 0 {
				penX = p.flush * (width - p.lineWidth)
			}
		} else {
			penX = ctLinePenOffsetForFlush(p.line, p.flush, width)
		}
		l.origin0[0] = CGPoint{X: penX, Y: math.Round(p.ascent)}
		l.metric0[0] = lineMetrics{ascent: p.ascent, descent: p.descent}
		l.origins = l.origin0[:]
		l.metrics = l.metric0[:]
		return l
	}
	box := CGSize{Width: float64(size.Width) + wrapSlack, Height: float64(size.Height) + 1}
	if p.maxLines <= 0 && len(p.decos) == 0 && len(p.atts) == 0 {
		// Drawing or reading it makes its frame: a long transcript's texts
		// wrap again at each width of a drag, off the screen too.
		l.str, l.box = cfRetain(p.str), box
		return l
	}
	if p.maxLines <= 0 {
		l.frame = p.frame(box)
		l.prepareFrame()
		return l
	}
	all := p.frame(CGSize{Width: box.Width, Height: tall})
	defer Release(all)
	lines := ctFrameGetLines(all)
	if cfArrayGetCount(lines) <= p.maxLines {
		l.frame = p.frame(box)
		l.prepareFrame()
		return l
	}
	// The last line shown takes the rest of the text, truncated.
	r := ctLineGetStringRange(cfArrayGetValueAtIndex(lines, p.maxLines-1))
	rest := cfAttributedStringSubstr(0, p.str, r.Location, cfAttributedStringLength(p.str)-r.Location)
	line := ctLineCreateWithAttrString(rest)
	if p.ellipsize == driver.EllipsizeClip {
		// The rest on one line, cut where the box ends.
		l.truncated, l.clip = line, float64(size.Width)
	} else {
		kind := uint32(truncateEnd)
		switch p.ellipsize {
		case driver.EllipsizeHead:
			kind = truncateStart
		case driver.EllipsizeMiddle:
			kind = truncateMiddle
		}
		token := ellipsisToken(rest, p.style, p.hasHidden)
		l.truncated = ctLineCreateTruncatedLine(line, float64(size.Width), kind, token)
		l.ellipsized = l.truncated != 0
		Release(token)
		Release(line)
	}
	Release(rest)
	l.shown, l.restStart = p.maxLines, r.Location
	l.origins, l.metrics, _, _, _ = stackFrameLines(all, lines, p.maxLines, tall, p.strut)
	if l.truncated != 0 && p.ellipsize != driver.EllipsizeClip {
		l.origins[p.maxLines-1].X = ctLinePenOffsetForFlush(l.truncated, p.flush, float64(size.Width))
	}
	l.lines = make([]uintptr, p.maxLines-1)
	for i := range l.lines {
		l.lines[i] = cfRetain(cfArrayGetValueAtIndex(lines, i))
	}
	if l.truncated == 0 {
		l.shown = len(l.lines)
	}
	return l
}

// CTLineTruncationType.
const (
	truncateStart  = 0
	truncateEnd    = 1
	truncateMiddle = 2
)

// ellipsisToken returns a line of "…" in the attributes str starts with, falling back to base when str starts in a hidden span.
func ellipsisToken(str uintptr, base driver.TextStyle, noUnderline bool) uintptr {
	text := CFString("…")
	defer Release(text)
	attrs := cfAttributedStringAttrsAt(str, 0, nil)
	if cfDictionaryGetValue(attrs, attrHidden) != 0 {
		a := attributes(attrsKey{st: driver.TextStyleKeyOf(base), noUnderline: noUnderline}, base)
		defer Release(a)
		attrs = a
	}
	tagged := cfDictionaryCreateMutableCopy(0, 0, attrs)
	defer Release(tagged)
	cfDictionarySet(tagged, attrTruncToken, hiddenAttrVal)
	ellipsis := cfAttributedStringCreate(0, text, tagged)
	defer Release(ellipsis)
	return ctLineCreateWithAttrString(ellipsis)
}

func (p *prepared) Release() {
	Release(p.fs)
	Release(p.str)
	Release(p.line)
	p.fs, p.str, p.line = 0, 0, 0
}

// Layout is text CoreText laid out on the engine goroutine, drawn on the
// main thread.
type Layout struct {
	frame uintptr
	// str, box and made make frame when first asked (laid), on whichever
	// goroutine asks, with a framesetter of its own: prepared's stays on
	// the engine goroutine.
	str    uintptr
	box    CGSize
	made   sync.Once
	height float64
	strut  strutSpec
	// frameOrigins, frameMetrics and strutted are populated for frame by prepareFrame (either eagerly in layout or lazily inside made.Do).
	frameOrigins []CGPoint
	frameMetrics []lineMetrics
	strutted     bool
	// With a line limit: the lines shown before the last, the last one
	// truncated, and their baselines and effective metrics from the top.
	lines      []uintptr
	truncated  uintptr
	ellipsized bool // true when truncated was made by CTLineCreateTruncatedLine
	origins    []CGPoint
	metrics    []lineMetrics
	origin0    [1]CGPoint
	metric0    [1]lineMetrics
	shown      int
	restStart  int // the truncated line's first UTF-16 offset
	// clip is the width a clipped last line is cut at, 0 for none.
	clip float64
	// shadow is drawn behind the glyphs and their lines.
	shadow    driver.TextShadow
	hasHidden bool

	text   string
	toUTF8 []int
	pads   []int // utf16Offsets'

	// under are span backgrounds, over strikethroughs, both from the
	// box's top left.
	under, over []box
	attachments []attachmentBox

	// carets hit-tests the lines, read from them when first asked.
	carets driver.LazyCarets
}

// laid returns l's frame, 0 for none, making it when first asked.
func (l *Layout) laid() uintptr {
	if l.str != 0 {
		l.made.Do(func() {
			fs := ctFramesetterCreate(l.str)
			defer Release(fs)
			path := rectPath(l.box)
			defer cgPathRelease(path)
			l.frame = ctFramesetterCreateFrame(fs, 0, 0, path, 0)
			l.prepareFrame()
		})
	}
	return l.frame
}

// prepareFrame computes the strut-adjusted baselines and effective metrics for l.frame. When any line is adjusted by the strut, l.strutted is set so drawGlyphs draws each line at its adjusted baseline instead of calling CTFrameDraw.
func (l *Layout) prepareFrame() {
	if l.frame == 0 {
		return
	}
	arr := ctFrameGetLines(l.frame)
	n := cfArrayGetCount(arr)
	if n == 0 {
		return
	}
	l.frameOrigins, l.frameMetrics, l.strutted, _, _ = stackFrameLines(l.frame, arr, n, l.height+1, l.strut)
}

// empty reports whether l has nothing to show: an empty text.
func (l *Layout) empty() bool { return l.str == 0 && l.frame == 0 && l.truncated == 0 }

// HitTest implements driver.TextHitTester.
func (l *Layout) HitTest(p driver.Point) driver.Caret {
	return l.carets.LinesWith(l.caretLines).HitTest(p)
}

// CaretRect implements driver.TextHitTester.
func (l *Layout) CaretRect(c driver.Caret) (driver.Bounds, bool) {
	return l.carets.LinesWith(l.caretLines).CaretRect(c)
}

// RangeRects implements driver.TextHitTester.
func (l *Layout) RangeRects(start, end int, out []driver.Bounds) []driver.Bounds {
	return l.carets.LinesWith(l.caretLines).RangeRects(start, end, out)
}

// caretLines reads where the lines' characters are from their glyph runs:
// each run's glyphs grouped by the characters they show, its direction
// from the run's status. The truncation token's run is left out.
func (l *Layout) caretLines() driver.CaretLayout {
	if l.empty() {
		// An empty text: one empty line, as high as the box.
		return driver.CaretLayout{{Box: driver.Bounds{Size: driver.Size{Height: driver.Points(l.height)}}}}
	}
	lines, baselines, bases, metrics := l.placedMetrics()
	units := l.utf16Units()
	out := make(driver.CaretLayout, 0, len(lines))
	for i, line := range lines {
		width := ctLineGetTypographicBounds(line, nil, nil, nil)
		if line == l.truncated && l.clip > 0 {
			width = min(width, l.clip)
		}
		m := metrics[i]
		r := ctLineGetStringRange(line)
		from, to := r.Location+bases[i], r.Location+r.Length+bases[i]
		origin := baselines[i]
		cl := driver.CaretLine{Start: from, End: min(to, units),
			Box: driver.Bounds{Origin: driver.Point{X: driver.Points(origin.X), Y: driver.Points(origin.Y - m.ascent)},
				Size: driver.Size{Width: driver.Points(width), Height: driver.Points(m.ascent + m.descent + m.leading)}}}
		runs := ctLineGetGlyphRuns(line)
		for k := range cfArrayGetCount(runs) {
			cl.Clusters = runClusters(cfArrayGetValueAtIndex(runs, k), r, bases[i], origin.X, cl.Clusters)
		}
		// Logical order, each run's last character reaching to the next
		// run's first, without the line's break.
		slices.SortFunc(cl.Clusters, func(a, b driver.CaretCluster) int { return a.Start - b.Start })
		for k := 1; k < len(cl.Clusters); k++ {
			cl.Clusters[k-1].End = min(cl.Clusters[k-1].End, cl.Clusters[k].Start)
		}
		for n := len(cl.Clusters); n > 0 && l.breaksAt(cl.Clusters[n-1].Start); n-- {
			cl.Clusters = cl.Clusters[:n-1]
		}
		if l.pads != nil {
			cl.Start, cl.End = textOffset(l.pads, cl.Start), textOffset(l.pads, cl.End)
			for k := range cl.Clusters {
				c := &cl.Clusters[k]
				c.Start, c.End = textOffset(l.pads, c.Start), textOffset(l.pads, c.End)
			}
		}
		cl.RTL = len(cl.Clusters) > 0 && cl.Clusters[0].RTL
		out = append(out, cl)
	}
	return out
}

// runClusters appends the clusters of run, of a line whose string range
// is line, its offsets based at base, drawn at x: its glyphs grouped by
// the first character each shows, every group reaching to the next
// character a glyph of the run shows, the last to the line's end.
func runClusters(run uintptr, line cfRange, base int, x float64, out []driver.CaretCluster) []driver.CaretCluster {
	n := ctRunGetGlyphCount(run)
	if n == 0 {
		return out
	}
	indices := make([]int, n)
	positions := make([]CGPoint, n)
	advances := make([]CGSize, n)
	ctRunGetStringIndices(run, cfRange{}, &indices[0])
	ctRunGetPositions(run, cfRange{}, &positions[0])
	ctRunGetAdvances(run, cfRange{}, &advances[0])
	const rightToLeft = 1 // kCTRunStatusRightToLeft
	rtl := ctRunGetStatus(run)&rightToLeft != 0
	starts := slices.Clone(indices)
	slices.Sort(starts)
	starts = slices.Compact(starts)
	lineEnd := line.Location + line.Length
	if starts[0] < line.Location || starts[len(starts)-1] >= lineEnd {
		return out // the truncation token's
	}
	first := len(out)
	for k, s := range starts {
		end := lineEnd
		if k+1 < len(starts) {
			end = starts[k+1]
		}
		out = append(out, driver.CaretCluster{Start: s + base, End: end + base, Left: math.MaxFloat32,
			Right: -math.MaxFloat32, RTL: rtl})
	}
	for g := range n {
		k, _ := slices.BinarySearch(starts, indices[g])
		c := &out[first+k]
		left := driver.Points(x + positions[g].X)
		c.Left, c.Right = min(c.Left, left), max(c.Right, left+driver.Points(advances[g].Width))
	}
	return out
}

// HasBackgrounds reports whether l has any inline span background boxes.
func (l *Layout) HasBackgrounds() bool { return l != nil && len(l.under) > 0 }

// Release implements core.TextLayout.
func (l *Layout) Release() {
	if l == nil {
		return
	}
	l.carets.Drop()
	// A frame not made yet stays unmade.
	l.made.Do(func() {})
	Release(l.str)
	Release(l.frame)
	Release(l.truncated)
	for _, line := range l.lines {
		Release(line)
	}
	l.str, l.frame, l.lines, l.truncated, l.ellipsized, l.origins, l.metrics = 0, 0, nil, 0, false, nil, nil
	l.frameOrigins, l.frameMetrics, l.strutted = nil, nil, false
	l.under, l.over, l.attachments = nil, nil, nil
}

// placedMetrics returns l's lines, their strut-adjusted baselines from the box's top, the UTF-16 offset each line's string range starts from (0, or the rest's start for the truncated last line), and each line's effective vertical metrics.
func (l *Layout) placedMetrics() (lines []uintptr, baselines []CGPoint, bases []int, metrics []lineMetrics) {
	if frame := l.laid(); frame != 0 {
		arr := ctFrameGetLines(frame)
		n := cfArrayGetCount(arr)
		if n == 0 {
			return nil, nil, nil, nil
		}
		lines = make([]uintptr, n)
		for i := range n {
			lines[i] = cfArrayGetValueAtIndex(arr, i)
		}
		return lines, l.frameOrigins, make([]int, n), l.frameMetrics
	}
	lines = make([]uintptr, 0, l.shown)
	lines = append(lines, l.lines...)
	if l.truncated != 0 {
		lines = append(lines, l.truncated)
	}
	bases = make([]int, len(lines))
	if l.truncated != 0 {
		bases[len(lines)-1] = l.restStart
	}
	return lines, l.origins[:len(lines)], bases, l.metrics[:len(lines)]
}

// placed returns l's lines, their baselines from the box's top and the UTF-16 offset each line's string range starts from: 0, or the rest's start for the truncated last line.
func (l *Layout) placed() (lines []uintptr, baselines []CGPoint, bases []int) {
	lines, baselines, bases, _ = l.placedMetrics()
	return lines, baselines, bases
}

// TextLines implements core.LineLayout: each line's range, box and its
// first run's font metrics.
func (l *Layout) TextLines() []driver.TextLine {
	if l == nil || l.empty() {
		return nil
	}
	lines, baselines, bases, metrics := l.placedMetrics()
	out := make([]driver.TextLine, 0, len(lines))
	for i, line := range lines {
		width := ctLineGetTypographicBounds(line, nil, nil, nil)
		if line == l.truncated && l.clip > 0 {
			width = min(width, l.clip)
		}
		m := metrics[i]
		r := ctLineGetStringRange(line)
		start, end := r.Location+bases[i], r.Location+r.Length+bases[i]
		if line == l.truncated {
			end = l.utf16Units() // the rest, which the line stands for
		}
		tl := driver.TextLine{Ascender: driver.Points(m.ascent), Descender: driver.Points(m.descent),
			Bounds: driver.Bounds{Origin: driver.Point{X: driver.Points(baselines[i].X), Y: driver.Points(baselines[i].Y - m.ascent - m.leading/2)},
				Size: driver.Size{Width: driver.Points(width), Height: driver.Points(m.ascent + m.descent + m.leading)}}}
		if n := l.utf16Units(); n >= 0 {
			tl.Start, tl.End = l.byteAt(min(max(start, 0), n)), l.byteAt(min(max(end, 0), n))
		}
		if runs := ctLineGetGlyphRuns(line); cfArrayGetCount(runs) > 0 {
			if font := cfDictionaryGetValue(ctRunGetAttributes(cfArrayGetValueAtIndex(runs, 0)), attrFont); font != 0 {
				tl.CapHeight, tl.XHeight = driver.Points(ctFontGetCapHeight(font)), driver.Points(ctFontGetXHeight(font))
			}
		}
		out = append(out, tl)
	}
	return out
}

// IndexAt returns the UTF-8 byte offset of the character at p, a point of
// the view Draw drew l in at box, or -1 when no character is there.
func (l *Layout) IndexAt(p CGPoint, box CGRect) int {
	if l == nil || l.empty() {
		return -1
	}
	x, y := p.X-box.Origin.X, p.Y-box.Origin.Y // from the box's top left
	lines, baselines, bases, metrics := l.placedMetrics()
	for i, line := range lines {
		width := ctLineGetTypographicBounds(line, nil, nil, nil)
		m := metrics[i]
		o := baselines[i]
		if y < o.Y-m.ascent-m.leading/2 || y > o.Y+m.descent+m.leading/2 {
			continue
		}
		lx := x - o.X
		if lx < 0 || lx > width {
			return -1
		}
		r := ctLineGetStringRange(line)
		idx := ctLineIndexForPosition(line, CGPoint{X: lx})
		// The index is the caret's: step back when it is past the point.
		if idx > r.Location && ctLineOffsetForIndex(line, idx, nil) > lx {
			idx--
		}
		idx = min(max(idx, r.Location), r.Location+r.Length-1) + bases[i]
		if idx < 0 || idx >= l.utf16Units() {
			return -1
		}
		return l.byteAt(idx)
	}
	return -1
}

// utf16Units returns the number of UTF-16 code units in l's laid text.
// Plain ASCII layouts skip toUTF8 allocation and map 1-to-1 with l.text.
func (l *Layout) utf16Units() int {
	if l.toUTF8 == nil {
		return len(l.text)
	}
	return len(l.toUTF8) - 1
}

// byteAt returns the UTF-8 byte offset for UTF-16 offset i.
func (l *Layout) byteAt(i int) int {
	if l.toUTF8 == nil {
		return i
	}
	return l.toUTF8[i]
}

// OffsetAt returns the UTF-16 offset of the caret nearest p, a point of
// the view Draw drew l in at box: on the line nearest p, before the
// line's break.
func (l *Layout) OffsetAt(p CGPoint, box CGRect) int {
	if l == nil {
		return 0
	}
	return l.HitTest(driver.Point{X: driver.Points(p.X - box.Origin.X), Y: driver.Points(p.Y - box.Origin.Y)}).Offset
}

// breaksAt reports whether UTF-16 offset i is a line break.
func (l *Layout) breaksAt(i int) bool {
	if i < 0 || i >= l.utf16Units() {
		return false
	}
	c := l.text[l.byteAt(i)]
	return c == '\n' || c == '\r'
}

// SelectionRects returns the boxes of the UTF-16 range from start to end
// in the view Draw draws l in at box: per line, a box per run of adjacent
// characters. A range that goes on past a line covers the rest of it.
func (l *Layout) SelectionRects(start, end int, box CGRect) []CGRect {
	if l == nil || end <= start {
		return nil
	}
	var out []CGRect
	for _, b := range l.RangeRects(start, end, nil) {
		out = append(out, Rect(box.Origin.X+float64(b.Origin.X), box.Origin.Y+float64(b.Origin.Y),
			float64(b.Size.Width), float64(b.Size.Height)))
	}
	return out
}

// FillRects fills rects with color, a CGColor.
func FillRects(ctx uintptr, rects []CGRect, color uintptr) {
	if ctx == 0 || len(rects) == 0 {
		return
	}
	cgContextSaveGState(ctx)
	cgContextSetFillColor(ctx, color)
	for _, r := range rects {
		cgContextAddRect(ctx, r)
	}
	cgContextFillPath(ctx)
	cgContextRestoreGState(ctx)
}

// DrawDirect draws a plain single-line layout directly into an unflipped
// (bottom-up) CoreGraphics context without flipping to top-down and back.
// layerHeight and (originX, originY) are the content layer's frame height and
// origin in view points. Returns false when l needs the full DrawTopDown + Draw
// path (multi-line, shadow, strikethrough, hidden spans, or clipping).
func (l *Layout) DrawDirect(ctx uintptr, layerHeight, originX, originY float64, box CGRect) bool {
	if l == nil || ctx == 0 || l.empty() {
		return true
	}
	if l.shadow.Color != 0 || len(l.over) > 0 || l.hasHidden ||
		l.frame != 0 || l.str != 0 || l.shown != 1 || l.clip > 0 || l.truncated == 0 {
		return false
	}
	o := l.origins[0]
	cgContextSetTextPosition(ctx, box.Origin.X+o.X-originX, layerHeight+originY-box.Origin.Y-o.Y)
	ctLineDraw(l.truncated, ctx)
	return true
}

// Draw draws l in box of a flipped context of a view viewHeight tall,
// whose base space points up when baseUp is set (DrawTopDown).
func (l *Layout) Draw(ctx uintptr, viewHeight float64, box CGRect, baseUp bool) {
	if l == nil || ctx == 0 || l.empty() {
		return
	}
	cgContextSaveGState(ctx)
	defer cgContextRestoreGState(ctx)
	if s := l.shadow; s.Color != 0 {
		c := CGColor(s.Color)
		cgContextSetShadowWithColor(ctx, shadowOffset(float64(s.Offset.X), float64(s.Offset.Y), baseUp),
			float64(s.Radius), c)
		Release(c)
	}
	l.drawGlyphs(ctx, viewHeight, box)
	if len(l.over) > 0 {
		drawLines(ctx, l.over, box)
	}
}

// ContentFrame is the frame of the layer a text view of size w by h
// draws l into, its text in box: the view's bounds, grown to hold the
// decoration lines, backgrounds and shadow that reach past them, as a
// browser draws a text's ink outside its box. It is in whole points.
func (l *Layout) ContentFrame(w, h float64, box CGRect) CGRect {
	x0, y0, x1, y1 := 0.0, 0.0, w, h
	grow := func(r CGRect) {
		x0, y0 = min(x0, r.Origin.X), min(y0, r.Origin.Y)
		x1, y1 = max(x1, r.Origin.X+r.Size.Width), max(y1, r.Origin.Y+r.Size.Height)
	}
	if l != nil {
		for _, b := range append(l.under[:len(l.under):len(l.under)], l.over...) {
			r := b.rect
			// A wave or a double line reaches past its box.
			pad := 2 * max(r.Size.Height, 1)
			r.Origin.Y -= pad
			r.Size.Height += 2 * pad
			grow(Rect(box.Origin.X+r.Origin.X, box.Origin.Y+r.Origin.Y, r.Size.Width, r.Size.Height))
		}
		if s := l.shadow; s.Color != 0 {
			r := float64(s.Radius)
			grow(Rect(box.Origin.X+float64(s.Offset.X)-r, box.Origin.Y+float64(s.Offset.Y)-r,
				box.Size.Width+2*r, max(box.Size.Height, l.height)+2*r))
		}
	}
	x0, y0 = math.Floor(x0), math.Floor(y0)
	return Rect(x0, y0, math.Ceil(x1)-x0, math.Ceil(y1)-y0)
}

// KeptContent returns the frame for the content layer of a text, laid
// at laid, whose content needs need (ContentFrame): laid grown to hold
// need while that is no more than four times need's area, else need.
// Core Animation makes a new backing store for each new size of a layer,
// and a number changing every frame changes its width with it.
func KeptContent(laid, need CGRect) CGRect {
	x0, y0 := min(laid.Origin.X, need.Origin.X), min(laid.Origin.Y, need.Origin.Y)
	x1 := max(laid.Origin.X+laid.Size.Width, need.Origin.X+need.Size.Width)
	y1 := max(laid.Origin.Y+laid.Size.Height, need.Origin.Y+need.Size.Height)
	if (x1-x0)*(y1-y0) > 4*need.Size.Width*need.Size.Height {
		return need
	}
	return Rect(x0, y0, x1-x0, y1-y0)
}

// TranslateCTM moves ctx's origin by x, y.
func TranslateCTM(ctx uintptr, x, y float64) { cgContextTranslateCTM(ctx, x, y) }

func (l *Layout) drawGlyphs(ctx uintptr, viewHeight float64, box CGRect) {
	cgContextSaveGState(ctx)
	defer cgContextRestoreGState(ctx)
	// CoreText draws bottom-up; flip the view's top-down coordinates.
	cgContextTranslateCTM(ctx, 0, viewHeight)
	cgContextScaleCTM(ctx, 1, -1)
	if l.hasHidden {
		l.drawVisibleRuns(ctx, viewHeight, box)
		return
	}
	if frame := l.laid(); frame != 0 {
		if !l.strutted {
			cgContextTranslateCTM(ctx, box.Origin.X, viewHeight-box.Origin.Y-l.height-1)
			ctFrameDraw(frame, ctx)
			return
		}
		top := viewHeight - box.Origin.Y
		arr := ctFrameGetLines(frame)
		for i, o := range l.frameOrigins {
			cgContextSetTextPosition(ctx, box.Origin.X+o.X, top-o.Y)
			ctLineDraw(cfArrayGetValueAtIndex(arr, i), ctx)
		}
		return
	}
	top := viewHeight - box.Origin.Y
	for i := range l.shown {
		line := l.truncated
		if i < len(l.lines) {
			line = l.lines[i]
		}
		o := l.origins[i]
		if line == l.truncated && l.clip > 0 {
			cgContextSaveGState(ctx)
			cgContextClipToRect(ctx, Rect(box.Origin.X, -tall, l.clip, 2*tall))
		}
		cgContextSetTextPosition(ctx, box.Origin.X+o.X, top-o.Y)
		ctLineDraw(line, ctx)
		if line == l.truncated && l.clip > 0 {
			cgContextRestoreGState(ctx)
		}
	}
}

// drawVisibleRuns draws l line by line and run by run, skipping runs marked hidden so their glyphs, color emoji and shadow are never drawn.
func (l *Layout) drawVisibleRuns(ctx uintptr, viewHeight float64, box CGRect) {
	lines, baselines, _ := l.placed()
	top := viewHeight - box.Origin.Y
	for i, line := range lines {
		o := baselines[i]
		if line == l.truncated && l.clip > 0 {
			cgContextSaveGState(ctx)
			cgContextClipToRect(ctx, Rect(box.Origin.X, -tall, l.clip, 2*tall))
		}
		runs := ctLineGetGlyphRuns(line)
		for k := range cfArrayGetCount(runs) {
			run := cfArrayGetValueAtIndex(runs, k)
			if cfDictionaryGetValue(ctRunGetAttributes(run), attrHidden) != 0 {
				continue
			}
			cgContextSetTextPosition(ctx, box.Origin.X+o.X, top-o.Y)
			ctRunDraw(run, ctx, 0, 0)
		}
		if line == l.truncated && l.clip > 0 {
			cgContextRestoreGState(ctx)
		}
	}
}
