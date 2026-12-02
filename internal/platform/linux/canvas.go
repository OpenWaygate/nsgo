//go:build linux && !android

package linux

import (
	"context"
	"image"
	"log"
	"math"
	"slices"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/imageload"
)

// cairoMatrix is cairo_matrix_t: it maps (x, y) to (xx*x + xy*y + x0,
// yx*x + yy*y + y0), the order of a canvas's a, b, c, d, e, f.
type cairoMatrix struct{ xx, yx, xy, yy, x0, y0 float64 }

func (m cairoMatrix) then(n cairoMatrix) cairoMatrix {
	return cairoMatrix{
		xx: m.xx*n.xx + m.xy*n.yx, yx: m.yx*n.xx + m.yy*n.yx,
		xy: m.xx*n.xy + m.xy*n.yy, yy: m.yx*n.xy + m.yy*n.yy,
		x0: m.xx*n.x0 + m.xy*n.y0 + m.x0, y0: m.yx*n.x0 + m.yy*n.y0 + m.y0,
	}
}

func (m cairoMatrix) invert() (cairoMatrix, bool) {
	det := m.xx*m.yy - m.yx*m.xy
	if det == 0 || math.IsNaN(det) {
		return cairoMatrix{}, false
	}
	return cairoMatrix{xx: m.yy / det, yx: -m.yx / det, xy: -m.xy / det, yy: m.xx / det,
		x0: (m.xy*m.y0 - m.yy*m.x0) / det, y0: (m.yx*m.x0 - m.xx*m.y0) / det}, true
}

var (
	cairoSetDash                 func(cr uintptr, dashes *float64, n int32, offset float64)
	cairoSetMiterLimit           func(cr uintptr, limit float64)
	cairoTransform               func(cr uintptr, m *cairoMatrix)
	cairoSetMatrix               func(cr uintptr, m *cairoMatrix)
	cairoGetMatrix               func(cr uintptr, m *cairoMatrix)
	cairoCopyPath                func(cr uintptr) uintptr
	cairoAppendPath              func(cr, path uintptr)
	cairoPathDestroy             func(path uintptr)
	cairoStrokePreserve          func(cr uintptr)
	cairoSetSource               func(cr, pattern uintptr)
	cairoPatternCreateForSurface func(surface uintptr) uintptr
	cairoPatternCreateLinear     func(x0, y0, x1, y1 float64) uintptr
	cairoPatternCreateRadial     func(x0, y0, r0, x1, y1, r1 float64) uintptr
	cairoPatternCreateMesh       func() uintptr
	cairoMeshBeginPatch          func(p uintptr)
	cairoMeshEndPatch            func(p uintptr)
	cairoMeshMoveTo              func(p uintptr, x, y float64)
	cairoMeshLineTo              func(p uintptr, x, y float64)
	cairoMeshCurveTo             func(p uintptr, x1, y1, x2, y2, x, y float64)
	cairoMeshSetCornerColor      func(p uintptr, corner uint32, r, g, b, a float64)
	cairoPatternAddStop          func(p uintptr, offset, r, g, b, a float64)
	cairoPatternSetExtend        func(p uintptr, extend int32)
	cairoPatternSetMatrix        func(p uintptr, m *cairoMatrix)
	cairoPatternDestroy          func(p uintptr)
	cairoMaskSurface             func(cr, surface uintptr, x, y float64)
	cairoMask                    func(cr, pattern uintptr)
	cairoPopGroup                func(cr uintptr) uintptr
	cairoImageSurfaceCreateFor   func(data unsafe.Pointer, format, w, h, stride int32) uintptr
	pangoCairoLayoutPath         func(cr, layout uintptr)
)

// What TextRenderingGeometricPrecision sets on a text's Pango context.
var (
	pangoContextGetFontMap             func(context uintptr) uintptr
	pangoContextGetBaseDir             func(context uintptr) int32
	pangoContextSetRoundGlyphPositions func(context uintptr, round bool)
	pangoCairoContextSetFontOptions    func(context, options uintptr)
	cairoFontOptionsCreate             func() uintptr
	cairoFontOptionsSetHintMetrics     func(options uintptr, metrics int32)
	cairoFontOptionsSetHintStyle       func(options uintptr, style int32)
)

// geometricFontOptions are Cairo's font options for glyphs placed exactly:
// no hinting of their outlines or metrics. They live as long as the
// process.
var geometricFontOptions = sync.OnceValue(func() uintptr {
	const hintStyleNone, hintMetricsOff = 1, 2
	o := cairoFontOptionsCreate()
	cairoFontOptionsSetHintStyle(o, hintStyleNone)
	cairoFontOptionsSetHintMetrics(o, hintMetricsOff)
	return o
})

func bindCanvas(cairoLib, pangocairoLib uintptr) {
	reg := purego.RegisterLibFunc
	reg(&cairoSetDash, cairoLib, "cairo_set_dash")
	reg(&cairoSetMiterLimit, cairoLib, "cairo_set_miter_limit")
	reg(&cairoTransform, cairoLib, "cairo_transform")
	reg(&cairoSetMatrix, cairoLib, "cairo_set_matrix")
	reg(&cairoGetMatrix, cairoLib, "cairo_get_matrix")
	reg(&cairoCopyPath, cairoLib, "cairo_copy_path")
	reg(&cairoAppendPath, cairoLib, "cairo_append_path")
	reg(&cairoPathDestroy, cairoLib, "cairo_path_destroy")
	reg(&cairoStrokePreserve, cairoLib, "cairo_stroke_preserve")
	reg(&cairoSetSource, cairoLib, "cairo_set_source")
	reg(&cairoPatternCreateForSurface, cairoLib, "cairo_pattern_create_for_surface")
	reg(&cairoPatternCreateLinear, cairoLib, "cairo_pattern_create_linear")
	reg(&cairoPatternCreateRadial, cairoLib, "cairo_pattern_create_radial")
	reg(&cairoPatternCreateMesh, cairoLib, "cairo_pattern_create_mesh")
	reg(&cairoMeshBeginPatch, cairoLib, "cairo_mesh_pattern_begin_patch")
	reg(&cairoMeshEndPatch, cairoLib, "cairo_mesh_pattern_end_patch")
	reg(&cairoMeshMoveTo, cairoLib, "cairo_mesh_pattern_move_to")
	reg(&cairoMeshLineTo, cairoLib, "cairo_mesh_pattern_line_to")
	reg(&cairoMeshCurveTo, cairoLib, "cairo_mesh_pattern_curve_to")
	reg(&cairoMeshSetCornerColor, cairoLib, "cairo_mesh_pattern_set_corner_color_rgba")
	reg(&cairoPatternAddStop, cairoLib, "cairo_pattern_add_color_stop_rgba")
	reg(&cairoPatternSetExtend, cairoLib, "cairo_pattern_set_extend")
	reg(&cairoPatternSetMatrix, cairoLib, "cairo_pattern_set_matrix")
	reg(&cairoPatternDestroy, cairoLib, "cairo_pattern_destroy")
	reg(&cairoMaskSurface, cairoLib, "cairo_mask_surface")
	reg(&cairoMask, cairoLib, "cairo_mask")
	reg(&cairoPopGroup, cairoLib, "cairo_pop_group")
	reg(&cairoImageSurfaceCreateFor, cairoLib, "cairo_image_surface_create_for_data")
	reg(&pangoCairoLayoutPath, pangocairoLib, "pango_cairo_layout_path")
	bindSyscall(&pangoContextGetFontMap, pangoLib, "pango_context_get_font_map")
	bindSyscall(&pangoContextGetBaseDir, pangoLib, "pango_context_get_base_dir")
	bindSyscall(&pangoContextSetRoundGlyphPositions, pangoLib, "pango_context_set_round_glyph_positions")
	bindSyscall(&pangoCairoContextSetFontOptions, pangocairoLib, "pango_cairo_context_set_font_options")
	bindSyscall(&cairoFontOptionsCreate, cairoLib, "cairo_font_options_create")
	bindSyscall(&cairoFontOptionsSetHintMetrics, cairoLib, "cairo_font_options_set_hint_metrics")
	bindSyscall(&cairoFontOptionsSetHintStyle, cairoLib, "cairo_font_options_set_hint_style")
	bindRasterCairo(cairoLib)
}

// Cairo's operators of each CompositeOp.
var cairoOperators = [...]int32{
	driver.CompositeSourceOver: 2, driver.CompositeSourceIn: 3, driver.CompositeSourceOut: 4,
	driver.CompositeSourceAtop: 5, driver.CompositeDestinationOver: 7, driver.CompositeDestinationIn: 8,
	driver.CompositeDestinationOut: 9, driver.CompositeDestinationAtop: 10, driver.CompositeLighter: 12,
	driver.CompositeCopy: 1, driver.CompositeXor: 11, driver.CompositeMultiply: 14, driver.CompositeScreen: 15,
	driver.CompositeOverlay: 16, driver.CompositeDarken: 17, driver.CompositeLighten: 18,
	driver.CompositeColorDodge: 19, driver.CompositeColorBurn: 20, driver.CompositeHardLight: 21,
	driver.CompositeSoftLight: 22, driver.CompositeDifference: 23, driver.CompositeExclusion: 24,
	driver.CompositeHue: 25, driver.CompositeSaturation: 26, driver.CompositeColor: 27,
	driver.CompositeLuminosity: 28,
}

// canvasState is what Save and Restore keep while a Drawing plays,
// besides Cairo's own state.
type canvasState struct {
	fill, stroke         driver.Color
	fillGrad, strokeGrad *driver.CanvasGradient
	width, miter         float64
	cap, join            int32
	dash                 []float64
	dashOffset           float64
	alpha                float64
	shadow               driver.DrawOp // DrawShadow, or zero for none
}

// canvasPlayer replays a drawing into a Cairo context, as the web's 2D
// context does.
type canvasPlayer struct {
	w                *window
	v                *view
	drawing          *driver.Drawing
	cr               uintptr
	base             cairoMatrix // the canvas's own coordinates
	size             rect
	scale            float64
	textContext      uintptr
	resolveImage     func(driver.ImageSource) *imageSlot
	resolveOffscreen func(*driver.OffscreenCanvas) *offscreenEntry
	st               canvasState
	stack            []canvasState
	waited           bool
}

// changedNatives hands components the animated props that changed.
func (w *window) changedNatives() {
	w.animator.ChangedNatives(func(id driver.NodeID, b driver.NativeBinding, num float64, col driver.Color) {
		if v := w.view(id); v != nil && v.native != nil {
			driver.SetAnimatedProp(v.native.comp, b, num, col)
		}
	})
}

// playCanvas replays v's drawing into cr at r, as the web's 2D context
// does.
func (w *window) playCanvas(v *view, cr uintptr, r rect) {
	w.playCanvasFrom(v, cr, r, w.animator.CanvasOps(v.id, v.drawing), driver.CanvasSplit{}, nil)
}

// playCanvasFrom replays ops into cr at r, leaving out what split skips
// (raster.go) and calling before, when set, with each op's index first.
func (w *window) playCanvasFrom(v *view, cr uintptr, r rect, ops []driver.DrawOp, split driver.CanvasSplit,
	before func(at int)) {
	w.playCanvasOps(v, v.drawing, cr, r, ops, split, before)
}

func (w *window) playCanvasOps(v *view, d *driver.Drawing, cr uintptr, r rect, ops []driver.DrawOp, split driver.CanvasSplit,
	before func(at int)) bool {
	cairoSave(cr)
	cairoRectangle(cr, r.x, r.y, r.w, r.h)
	cairoClip(cr)
	cairoTranslate(cr, r.x, r.y)
	p := &canvasPlayer{w: w, v: v, drawing: d, cr: cr, size: r,
		st: canvasState{fill: driver.RGB(0x000000), stroke: driver.RGB(0x000000), width: 1, miter: 10, alpha: 1}}
	cairoGetMatrix(cr, &p.base)
	cairoNewPath(cr)
	for i := range ops {
		if before != nil {
			before(i)
		}
		if split.Skips(i, &ops[i]) {
			continue
		}
		p.play(&ops[i])
	}
	for range p.stack {
		cairoRestore(cr)
	}
	cairoRestore(cr)
	return p.waited
}

func (p *canvasPlayer) play(op *driver.DrawOp) {
	cr := p.cr
	f := func(v float32) float64 { return float64(v) }
	switch op.Kind {
	case driver.DrawSave:
		cairoSave(cr)
		p.stack = append(p.stack, p.st)
	case driver.DrawRestore:
		if n := len(p.stack); n > 0 {
			p.st = p.stack[n-1]
			p.stack = p.stack[:n-1]
			cairoRestore(cr)
		}
	case driver.DrawTranslate:
		cairoTranslate(cr, f(op.X), f(op.Y))
	case driver.DrawScale:
		if op.X != 0 && op.Y != 0 {
			cairoScale(cr, f(op.X), f(op.Y))
		}
	case driver.DrawRotate:
		cairoRotate(cr, f(op.A))
	case driver.DrawTransform:
		m := cairoMatrix{f(op.X1), f(op.Y1), f(op.X2), f(op.Y2), f(op.X), f(op.Y)}
		if _, ok := m.invert(); ok {
			cairoTransform(cr, &m)
		}
	case driver.DrawSetTransform:
		m := cairoMatrix{f(op.X1), f(op.Y1), f(op.X2), f(op.Y2), f(op.X), f(op.Y)}
		if _, ok := m.invert(); ok {
			m = p.base.then(m)
			cairoSetMatrix(cr, &m)
		}
	case driver.DrawBeginPath:
		cairoNewPath(cr)
	case driver.DrawMoveTo:
		cairoMoveTo(cr, f(op.X), f(op.Y))
	case driver.DrawLineTo:
		cairoLineTo(cr, f(op.X), f(op.Y))
	case driver.DrawQuadTo:
		var x0, y0 float64
		cairoGetCurrentPoint(cr, &x0, &y0)
		cairoCurveTo(cr, x0+2*(f(op.X1)-x0)/3, y0+2*(f(op.Y1)-y0)/3,
			f(op.X)+2*(f(op.X1)-f(op.X))/3, f(op.Y)+2*(f(op.Y1)-f(op.Y))/3, f(op.X), f(op.Y))
	case driver.DrawCubicTo:
		cairoCurveTo(cr, f(op.X1), f(op.Y1), f(op.X2), f(op.Y2), f(op.X), f(op.Y))
	case driver.DrawArc:
		r := max(f(op.R), 0)
		a0, a1 := f(op.A0), f(op.A1)
		// Cairo turns an arc past a full circle around again; the canvas
		// stops at one.
		if !op.CCW && a1-a0 > 2*math.Pi {
			a1 = a0 + 2*math.Pi
		} else if op.CCW && a0-a1 > 2*math.Pi {
			a1 = a0 - 2*math.Pi
		}
		if op.CCW {
			cairoArcNegative(cr, f(op.X), f(op.Y), r, a0, a1)
		} else {
			cairoArc(cr, f(op.X), f(op.Y), r, a0, a1)
		}
	case driver.DrawRect:
		cairoRectangle(cr, f(op.X), f(op.Y), f(op.W), f(op.H))
		cairoMoveTo(cr, f(op.X), f(op.Y))
	case driver.DrawRoundRect:
		roundRect(cr, rect{x: f(op.X), y: f(op.Y), w: f(op.W), h: f(op.H), r: f(op.R)})
	case driver.DrawEllipse:
		if op.R > 0 && op.RY > 0 {
			cairoNewSubPath(cr)
			cairoSave(cr)
			cairoTranslate(cr, f(op.X), f(op.Y))
			cairoScale(cr, f(op.R), f(op.RY))
			cairoArc(cr, 0, 0, 1, 0, 2*math.Pi)
			cairoRestore(cr)
			cairoClosePath(cr)
		}
	case driver.DrawClosePath:
		cairoClosePath(cr)
	case driver.DrawFill:
		p.shadowed(func(cr uintptr) {
			cairoSetFillRule(cr, fillRule(op.EvenOdd))
			p.source(cr, p.st.fill, p.st.fillGrad)
			cairoFillPreserve(cr)
			cairoSetFillRule(cr, 0)
		})
	case driver.DrawStroke:
		p.shadowed(func(cr uintptr) {
			p.lineStyle(cr)
			p.source(cr, p.st.stroke, p.st.strokeGrad)
			cairoStrokePreserve(cr)
		})
	case driver.DrawClip:
		path := cairoCopyPath(cr)
		cairoSetFillRule(cr, fillRule(op.EvenOdd))
		cairoClip(cr)
		cairoSetFillRule(cr, 0)
		cairoAppendPath(cr, path)
		cairoPathDestroy(path)
	case driver.DrawFillColor:
		p.st.fill, p.st.fillGrad = op.Color, nil
	case driver.DrawStrokeColor:
		p.st.stroke, p.st.strokeGrad = op.Color, nil
	case driver.DrawFillGradient:
		if op.Gradient != nil && len(op.Gradient.Stops) > 0 {
			p.st.fillGrad = op.Gradient
		}
	case driver.DrawStrokeGradient:
		if op.Gradient != nil && len(op.Gradient.Stops) > 0 {
			p.st.strokeGrad = op.Gradient
		}
	case driver.DrawLineWidth:
		p.st.width = f(op.W)
	case driver.DrawLineCap:
		p.st.cap = int32(op.Cap)
	case driver.DrawLineJoin:
		p.st.join = int32(op.Join)
	case driver.DrawMiterLimit:
		p.st.miter = f(op.W)
	case driver.DrawLineDash:
		p.st.dash = nil
		if op.Dash != nil {
			for _, l := range *op.Dash {
				p.st.dash = append(p.st.dash, float64(l))
			}
		}
	case driver.DrawLineDashOffset:
		p.st.dashOffset = f(op.W)
	case driver.DrawAlpha:
		p.st.alpha = min(max(f(op.A), 0), 1)
	case driver.DrawComposite:
		if int(op.Composite) < len(cairoOperators) {
			cairoSetOperator(cr, cairoOperators[op.Composite])
		}
	case driver.DrawShadow:
		p.st.shadow = *op
	case driver.DrawFillText, driver.DrawStrokeText:
		p.text(op)
	case driver.DrawImage:
		if !p.shaded(op) {
			p.image(op)
		}
	case driver.DrawVertices:
		if !p.shaded(op) {
			p.vertices(op)
		}
	case driver.DrawAtlas:
		if !p.shaded(op) {
			p.atlas(op)
		}
	case driver.DrawShader:
		p.shaded(op)
	case driver.DrawClear:
		path := cairoCopyPath(cr)
		cairoSave(cr)
		cairoSetOperator(cr, operatorClear)
		cairoNewPath(cr)
		cairoRectangle(cr, f(op.X), f(op.Y), f(op.W), f(op.H))
		cairoFill(cr)
		cairoRestore(cr)
		cairoAppendPath(cr, path)
		cairoPathDestroy(path)
	}
}

func fillRule(evenOdd bool) int32 {
	if evenOdd {
		return 1
	}
	return 0
}

// lineStyle gives cr the stroke settings.
func (p *canvasPlayer) lineStyle(cr uintptr) {
	cairoSetLineWidth(cr, p.st.width)
	cairoSetLineCap(cr, p.st.cap)
	cairoSetLineJoin(cr, p.st.join)
	cairoSetMiterLimit(cr, p.st.miter)
	if len(p.st.dash) == 0 {
		cairoSetDash(cr, nil, 0, 0)
	} else {
		cairoSetDash(cr, &p.st.dash[0], int32(len(p.st.dash)), p.st.dashOffset)
	}
}

// source sets c, or g when not nil, as cr's source under the global
// alpha.
func (p *canvasPlayer) source(cr uintptr, c driver.Color, g *driver.CanvasGradient) {
	if g == nil {
		setColorAlpha(cr, c, p.st.alpha)
		return
	}
	pat := gradientPattern(g, p.st.alpha, math.Hypot(p.size.w, p.size.h))
	cairoSetSource(cr, pat)
	cairoPatternDestroy(pat)
}

// gradientPattern returns a Cairo pattern of g with alpha multiplied in,
// cover long enough to reach across the canvas for a conic one.
func gradientPattern(g *driver.CanvasGradient, alpha, cover float64) uintptr {
	f := func(v float32) float64 { return float64(v) }
	var pat uintptr
	switch {
	case g.Conic:
		pat = conicPattern(g, alpha, cover+math.Hypot(f(g.X1), f(g.Y1)))
	case g.Radial:
		pat = cairoPatternCreateRadial(f(g.X1), f(g.Y1), max(f(g.R1), 0), f(g.X2), f(g.Y2), max(f(g.R2), 0))
	default:
		pat = cairoPatternCreateLinear(f(g.X1), f(g.Y1), f(g.X2), f(g.Y2))
	}
	if !g.Conic {
		for _, s := range g.Stops {
			r, gg, b, a := s.Color.Components()
			cairoPatternAddStop(pat, min(max(float64(s.Offset), 0), 1), r, gg, b, a*alpha)
		}
		extend := int32(3) // pad
		switch g.Spread {
		case driver.SpreadRepeat:
			extend = 1
		case driver.SpreadReflect:
			extend = 2
		}
		cairoPatternSetExtend(pat, extend)
	}
	if m := g.Matrix(); m != [6]float32{1, 0, 0, 1, 0, 0} {
		// Cairo's pattern matrix maps user space into the pattern's.
		cm := cairoMatrix{f(m[0]), f(m[1]), f(m[2]), f(m[3]), f(m[4]), f(m[5])}
		if inv, ok := cm.invert(); ok {
			cairoPatternSetMatrix(pat, &inv)
		}
	}
	return pat
}

// conicPattern draws a conic gradient as a mesh of wedges reaching r
// from its center, split at its stops and every 1/64 of a turn.
func conicPattern(g *driver.CanvasGradient, alpha, r float64) uintptr {
	pat := cairoPatternCreateMesh()
	cx, cy := float64(g.X1), float64(g.Y1)
	var cuts []float64
	for i := range 64 {
		cuts = append(cuts, float64(i)/64)
	}
	for _, s := range g.Stops {
		cuts = append(cuts, min(max(float64(s.Offset), 0), 1))
	}
	cuts = append(cuts, 1)
	sortFloats(cuts)
	for i := 0; i+1 < len(cuts); i++ {
		t0, t1 := cuts[i], cuts[i+1]
		if t1-t0 < 1e-6 {
			continue
		}
		a0 := float64(g.Angle) + 2*math.Pi*t0
		a1 := float64(g.Angle) + 2*math.Pi*t1
		k := 4.0 / 3 * math.Tan((a1-a0)/4)
		x0, y0 := cx+r*math.Cos(a0), cy+r*math.Sin(a0)
		x1, y1 := cx+r*math.Cos(a1), cy+r*math.Sin(a1)
		c0, c1 := g.At(t0), g.At(t1)
		cairoMeshBeginPatch(pat)
		cairoMeshMoveTo(pat, cx, cy)
		cairoMeshLineTo(pat, x0, y0)
		cairoMeshCurveTo(pat, x0-k*r*math.Sin(a0), y0+k*r*math.Cos(a0), x1+k*r*math.Sin(a1), y1-k*r*math.Cos(a1), x1, y1)
		cairoMeshLineTo(pat, cx, cy)
		for corner, c := range []driver.Color{c0, c0, c1, c1} {
			r, gg, b, a := c.Components()
			cairoMeshSetCornerColor(pat, uint32(corner), r, gg, b, a*alpha)
		}
		cairoMeshEndPatch(pat)
	}
	return pat
}

func sortFloats(v []float64) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// shadowed draws with draw, which paints on the context it is given
// from its current path, first into a mask for the shadow when one is
// on, which it blurs and paints offset in the shadow's color.
func (p *canvasPlayer) shadowed(draw func(cr uintptr)) {
	sh := p.st.shadow
	if sh.Color&0xff == 0 || (sh.X == 0 && sh.Y == 0 && sh.R == 0) {
		draw(p.cr)
		return
	}
	scale := p.scale
	if scale <= 0 {
		scale = 1
		if p.w != nil {
			scale = math.Max(float64(p.w.env.PixelRatio), 1)
		}
		if p.v != nil && p.v.canvas.raster != nil && p.v.canvas.raster.scale > 0 {
			scale = p.v.canvas.raster.scale
		}
	}
	blur := float64(sh.R) / 2 * scale // the Gaussian's deviation
	pad := math.Ceil(3 * blur)
	w, h := int(math.Ceil(p.size.w*scale+2*pad)), int(math.Ceil(p.size.h*scale+2*pad))
	if w <= 0 || h <= 0 || w*h > 1<<24 {
		draw(p.cr)
		return
	}
	const formatA8 = 2
	stride := (w + 3) &^ 3
	buf := make([]byte, stride*h)
	surf := cairoImageSurfaceCreateFor(unsafe.Pointer(&buf[0]), formatA8, int32(w), int32(h), int32(stride))
	mask := cairoCreate(surf)
	// The mask's space: the canvas's points, scaled, inside the padding,
	// then the transform the drawing has now.
	var m cairoMatrix
	cairoGetMatrix(p.cr, &m)
	if inv, ok := p.base.invert(); ok {
		m = cairoMatrix{xx: scale, yy: scale, x0: pad, y0: pad}.then(inv.then(m))
	}
	cairoSetMatrix(mask, &m)
	path := cairoCopyPath(p.cr)
	cairoAppendPath(mask, path)
	cairoPathDestroy(path)
	draw(mask)
	cairoDestroy(mask)
	cairoSurfaceFlush(surf)
	boxBlur(buf, w, h, stride, blur)
	cairoSurfaceMarkDirty(surf)
	cairoSave(p.cr)
	inv := cairoMatrix{xx: 1 / scale, yy: 1 / scale, x0: (float64(sh.X)*scale - pad) / scale,
		y0: (float64(sh.Y)*scale - pad) / scale}
	full := p.base.then(inv)
	cairoSetMatrix(p.cr, &full)
	setColorAlpha(p.cr, sh.Color, 1)
	cairoMaskSurface(p.cr, surf, 0, 0)
	cairoRestore(p.cr)
	cairoSurfaceDestroy(surf)
	draw(p.cr)
}

// boxBlur blurs an alpha mask with three box blurs each way, close to a
// Gaussian of deviation sigma.
func boxBlur(buf []byte, w, h, stride int, sigma float64) {
	if sigma < 0.5 {
		return
	}
	// Three boxes of width sqrt(12σ²/3 + 1) make a Gaussian of σ.
	r := max(int(math.Round((math.Sqrt(4*sigma*sigma+1)-1)/2)), 1)
	line := make([]int, max(w, h))
	pass := func(get func(i int) byte, set func(i int, v byte), n int) {
		for i := range n {
			line[i] = int(get(i))
		}
		sum := 0
		for i := -r; i <= r; i++ {
			sum += line[min(max(i, 0), n-1)]
		}
		for i := range n {
			set(i, byte(sum/(2*r+1)))
			sum += line[min(i+r+1, n-1)] - line[max(i-r, 0)]
		}
	}
	for range 3 {
		for y := range h {
			row := buf[y*stride:]
			pass(func(i int) byte { return row[i] }, func(i int, v byte) { row[i] = v }, w)
		}
		for x := range w {
			pass(func(i int) byte { return buf[i*stride+x] }, func(i int, v byte) { buf[i*stride+x] = v }, h)
		}
	}
}

// text draws one line of text at the op's point, moved by its alignment,
// leaving the current path as it was.
func (p *canvasPlayer) text(op *driver.DrawOp) {
	if op.Text == "" {
		return
	}
	cr := p.cr
	precise := op.TextRendering == driver.TextRenderingGeometricPrecision
	l := p.textLayout(op.Text, op.Font, precise)
	defer gObjectUnref(l)
	baseline := float64(pangoLayoutGetBaseline(l)) / pangoScale
	x, y := float64(op.X+op.X1), float64(op.Y+op.Y1)-baseline
	saved := cairoCopyPath(cr)
	defer func() {
		cairoNewPath(cr)
		cairoAppendPath(cr, saved)
		cairoPathDestroy(saved)
	}()
	cairoNewPath(cr)
	stroke := op.Kind == driver.DrawStrokeText
	// Cairo shows glyphs at whole pixels down, where their outlines
	// fill exactly.
	if !stroke && !precise && p.st.fillGrad == nil && p.st.shadow.Color&0xff == 0 {
		cairoMoveTo(cr, x, y)
		setColorAlpha(cr, p.st.fill, p.st.alpha)
		pangoCairoShowLayout(cr, l)
		return
	}
	cairoMoveTo(cr, x, y)
	pangoCairoLayoutPath(cr, l)
	p.shadowed(func(cr uintptr) {
		if stroke {
			p.lineStyle(cr)
			p.source(cr, p.st.stroke, p.st.strokeGrad)
			cairoStrokePreserve(cr)
			return
		}
		p.source(cr, p.st.fill, p.st.fillGrad)
		cairoFillPreserve(cr)
	})
}

// textLayout returns text in font as a Pango layout for p.cr, using p.textContext
// when set so windowless or off-main-thread renders never touch the default font map.
// A precise layout neither hints nor rounds its glyphs' positions, in a
// context of its own.
func (p *canvasPlayer) textLayout(text string, font driver.Font, precise bool) uintptr {
	if font.Size == 0 {
		font.Size = driver.DefaultFontSize
	}
	var l uintptr
	switch {
	case p.textContext != 0 && precise:
		ctx := pangoFontMapCreateContext(pangoContextGetFontMap(p.textContext))
		pangoContextSetBaseDir(ctx, pangoContextGetBaseDir(p.textContext))
		geometricContext(ctx)
		pangoCairoUpdateContext(p.cr, ctx)
		l = pangoLayoutNew(ctx)
		gObjectUnref(ctx) // the layout keeps it
	case p.textContext != 0:
		pangoCairoUpdateContext(p.cr, p.textContext)
		l = pangoLayoutNew(p.textContext)
	default:
		l = pangoCairoCreateLayout(p.cr) // in a context of its own
		if precise {
			geometricContext(pangoLayoutGetContext(l))
			pangoLayoutContextChanged(l)
		}
	}
	desc := fontDescription(font, uiFontFamily())
	defer pangoFontDescriptionFree(desc)
	pangoLayoutSetFontDescription(l, desc)
	// A description has no OpenType features; an attribute carries them.
	if f := driver.FontPangoFeatures(font); f != "" {
		attrs := pangoAttrListNew()
		pangoAttrListInsert(attrs, pangoAttrFontFeaturesNew(cstr(f)))
		pangoLayoutSetAttributes(l, attrs)
		pangoAttrListUnref(attrs)
	}
	pangoLayoutSetText(l, cstr(text), int32(len(text)))
	return l
}

// geometricContext makes ctx place glyphs exactly.
func geometricContext(ctx uintptr) {
	pangoCairoContextSetFontOptions(ctx, geometricFontOptions())
	pangoContextSetRoundGlyphPositions(ctx, false)
}

// fontDescription returns a new PangoFontDescription of font, whose size is set and whose system families are the UI font ui. The caller frees it.
func fontDescription(font driver.Font, ui string) uintptr {
	desc := pangoFontDescriptionNew()
	pangoFontDescriptionSetFamily(desc, cstr(pangoFamilies(font.Family, ui)))
	pangoFontDescriptionSetAbsoluteSize(desc, float64(font.Size*pangoScale))
	if font.Weight != 0 {
		pangoFontDescriptionSetWeight(desc, int32(font.Weight))
	}
	if font.Italic {
		pangoFontDescriptionSetStyle(desc, pangoStyleItalic)
	}
	if vars := driver.FontPangoVariations(font); vars != "" {
		pangoFontDescriptionSetVariations(desc, cstr(vars))
	}
	return desc
}

// canvasImages are the images a window's canvases draw, by
// ImageSource.Key.
type canvasImages map[string]*imageSlot

// image draws op's image once it is loaded, and the canvas again when it
// loads.
func (p *canvasPlayer) image(op *driver.DrawOp) {
	imgSrc := p.drawing.Image(op)
	if imgSrc == nil {
		return
	}
	var surf uintptr
	var picWidth int
	var nat driver.Size
	if imgSrc.Offscreen != nil {
		e := p.offscreenSurface(imgSrc.Offscreen)
		if e == nil || e.surface == 0 {
			return
		}
		surf, picWidth, nat = e.tinted(op), e.width, offscreenPoints(*imgSrc, e)
		if surf == 0 {
			return
		}
	} else {
		s := p.canvasImage(*imgSrc)
		if s == nil || s.pic == nil {
			p.waited = p.waited || (s != nil && s.load != nil)
			return
		}
		surf = s.canvasSurface(op)
		if surf == 0 {
			return
		}
		picWidth, nat = s.pic.width, natural(s)
	}
	p.drawImage(op, surf, picWidth, nat)
}

// drawImage draws surf, picWidth pixels wide and nat points in size, as op
// places it.
func (p *canvasPlayer) drawImage(op *driver.DrawOp, surf uintptr, picWidth int, nat driver.Size) {
	if surf == 0 || picWidth <= 0 {
		return
	}
	f := func(v float32) float64 { return float64(v) }
	w, h := f(op.W), f(op.H)
	if w == 0 && h == 0 {
		w, h = float64(nat.Width), float64(nat.Height)
	}
	sx, sy, sw, sh := 0.0, 0.0, float64(nat.Width), float64(nat.Height)
	if op.X2 != 0 || op.Y2 != 0 {
		sx, sy, sw, sh = f(op.X1), f(op.Y1), f(op.X2), f(op.Y2)
	}
	if sw <= 0 || sh <= 0 || nat.Width <= 0 {
		return
	}
	cr := p.cr
	saved := cairoCopyPath(cr)
	cairoNewPath(cr)
	cairoRectangle(cr, f(op.X), f(op.Y), w, h)
	p.shadowed(func(cr uintptr) {
		cairoSave(cr)
		cairoClip(cr)
		cairoTranslate(cr, f(op.X), f(op.Y))
		cairoScale(cr, w/sw, h/sh)
		cairoTranslate(cr, -sx, -sy)
		// The picture's pixels in the image's points.
		k := float64(nat.Width) / float64(picWidth)
		cairoScale(cr, k, k)
		setPictureSource(cr, surf, op.Sampling)
		// Pad edge texels so bilinear scaling does not blend with transparent
		// pixels outside the source surface; the clip above bounds the draw.
		cairoPatternSetExtend(cairoGetSource(cr), 3) // CAIRO_EXTEND_PAD
		cairoPaintWithAlpha(cr, p.st.alpha)
		cairoRestore(cr)
	})
	cairoNewPath(cr)
	cairoAppendPath(cr, saved)
	cairoPathDestroy(saved)
}

func (s *imageSlot) canvasSurface(op *driver.DrawOp) uintptr {
	if !op.Tinted || op.Color == 0xffffffff {
		return s.surfaceOf(0)
	}
	if s.canvasTint != 0 && s.canvasTintColor == op.Color {
		return s.canvasTint
	}
	if s.canvasTint != 0 {
		cairoSurfaceDestroy(s.canvasTint)
	}
	s.canvasTint = s.pic.makeSurface(op.Color, true)
	s.canvasTintColor = op.Color
	return s.canvasTint
}

// canvasImage returns src's picture slot, loading it the first time and
// drawing v again when it loads.
func (w *window) canvasImage(src driver.ImageSource, v *view) *imageSlot {
	if w.canvasClosed {
		return nil
	}
	if src.Pixels != nil {
		return w.canvasFrame(src)
	}
	key := src.Key()
	w.canvasImageUse++
	if !w.canvasPassPosted {
		// The frame under way draws every canvas before the main loop runs posted work.
		w.canvasPassPosted = true
		w.post(w.endCanvasPass)
	}
	if s := w.canvasImages[key]; s != nil {
		s.used = w.canvasImageUse
		if s.pic == nil && s.load != nil {
			w.canvasWaiting[key] = appendView(w.canvasWaiting[key], v)
		}
		return s
	}
	if w.canvasImages == nil {
		w.canvasImages = canvasImages{}
		w.canvasWaiting = map[string][]*view{}
	}
	reserve := 0
	if w.canvasKept[key] == 0 {
		reserve = 1
	}
	w.evictCanvasImages(reserve)
	s := &imageSlot{src: src, used: w.canvasImageUse}
	w.canvasImages[key] = s
	w.canvasWaiting[key] = []*view{v}
	ctx, cancel := context.WithCancel(context.Background())
	ld := &imageLoad{cancel: cancel}
	s.load = ld
	go func() {
		data, err := imageload.Load(ctx, src, nil)
		var pic *picture
		if err == nil {
			pic, err = decode(ctx, data)
		}
		if ctx.Err() != nil {
			return
		}
		w.post(func() {
			cancel()
			if w.canvasImages[key] != s {
				return
			}
			s.load = nil
			waiting := w.canvasWaiting[key]
			delete(w.canvasWaiting, key)
			if err != nil {
				log.Printf("nsgo: canvas: image %s: %v", key, err)
				return
			}
			s.pic = pic
			s.bytes = int64(len(data))
			w.redrawWaiting(waiting)
			if _, unkeptBytes := w.unkeptCanvasStats(); unkeptBytes > w.canvasImageBytesLimit() {
				w.evictCanvasImages(0)
			}
		})
	}()
	return s
}

// redrawWaiting draws again the canvases and shaders that waited for an image.
func (w *window) redrawWaiting(waiting []*view) {
	for _, v := range waiting {
		switch {
		case v.deleted:
		case v.shader != nil:
			gtkGLAreaQueueRender(v.shader.area)
		default:
			v.canvas.whole = true
			w.redrawCanvas(v)
		}
	}
}

// maxCanvasImages bounds the unkept encoded sources a window's canvases keep, loaded or failed, and is exceeded only by loads under way, which are never evicted; the least recently drawn go first, but never one kept via keepCanvasImage or drawn by the frame under way, so a frame drawing more keeps them all until a later frame draws others.
const maxCanvasImages = 64

func (w *window) isCanvasImageKept(key string) bool { return w.canvasKept[key] > 0 }

func (w *window) canvasImageBytesLimit() int64 {
	if !w.canvasImageLimitSet {
		return driver.DefaultImageCacheLimit
	}
	return w.canvasImageLimit
}

func (w *window) setCanvasImageCacheLimit(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	w.canvasImageLimit = maxBytes
	w.canvasImageLimitSet = true
	w.canvasPass = w.canvasImageUse
	w.evictCanvasImages(0)
	for _, v := range w.views {
		if v != nil && v.shader != nil {
			v.shader.trimTextures(w, true, maxBytes)
		}
	}
}

func (w *window) keepCanvasImage(key string) {
	if w.canvasClosed || key == "" {
		return
	}
	if w.canvasKept == nil {
		w.canvasKept = map[string]int{}
	}
	w.canvasKept[key]++
}

func (w *window) releaseCanvasImage(key string) {
	if w.canvasClosed || key == "" {
		return
	}
	n := w.canvasKept[key]
	if n <= 0 {
		return
	}
	if n == 1 {
		delete(w.canvasKept, key)
	} else {
		w.canvasKept[key] = n - 1
	}
	w.evictCanvasImages(0)
	for _, v := range w.views {
		if v != nil && v.shader != nil {
			v.shader.trimTextures(w, false, 0)
		}
	}
}

func (w *window) unkeptCanvasImages() int {
	n, _ := w.unkeptCanvasStats()
	return n
}

func (w *window) unkeptCanvasStats() (count int, bytes int64) {
	for key, slot := range w.canvasImages {
		if w.canvasKept[key] == 0 {
			count++
			bytes += slot.bytes
		}
	}
	return count, bytes
}

func (w *window) evictCanvasImages(reserve int) {
	limit := w.canvasImageBytesLimit()
	unkept, unkeptBytes := w.unkeptCanvasStats()
	for unkept+reserve > maxCanvasImages || unkeptBytes > limit || (limit == 0 && unkept > 0) {
		var oldest string
		var at uint64 = math.MaxUint64
		for key, slot := range w.canvasImages {
			// A kept image stays out of eviction; a load under way stays too: cancelling it would leave what waits for it, a canvas or a shader that draws only when its images arrive, without the image until it draws again, and canvases drawn in frames of their own would then cancel each other's loads forever.
			if w.canvasKept[key] == 0 && slot.load == nil && slot.used < at {
				oldest, at = key, slot.used
			}
		}
		if at > w.canvasPass {
			// Every unkept image loaded was drawn by the frame under way, or none has loaded: evicting one would load it again at the next frame, forever.
			break
		}
		old := w.canvasImages[oldest]
		unkeptBytes -= old.bytes
		old.reset(driver.ImageSource{})
		delete(w.canvasImages, oldest)
		unkept--
	}
}

// endCanvasPass ends the frame that drew the images used so far: they may be evicted from now on.
func (w *window) endCanvasPass() {
	w.canvasPassPosted = false
	w.canvasPass = w.canvasImageUse
}

func (w *window) closeCanvasImages() {
	w.canvasClosed = true
	imageload.ReleaseOwner(w)
	w.closeOffscreen()
	for _, s := range w.canvasFrames {
		s.reset(driver.ImageSource{})
	}
	w.canvasFrames = nil
	w.canvasFramePixels = 0
	for key, s := range w.canvasImages {
		s.reset(driver.ImageSource{})
		delete(w.canvasImages, key)
	}
	clear(w.canvasKept)
	clear(w.canvasWaiting)
}

// maxCanvasFrames and maxCanvasFramePixels bound the pictures a window keeps of the pixels its canvases draw, by count and by their pixels together (8 Mi, four 1920x1080 frames): a stream's older versions are never drawn again.
const (
	maxCanvasFrames      = 8
	maxCanvasFramePixels = 1 << 23
)

func pixelCount(p *image.RGBA) int { return p.Rect.Dx() * p.Rect.Dy() }

// canvasFrame returns the slot of src's pixels, made at once. The window keeps the latest few, by the core's copy, the most recently drawn last: a canvas that draws again at the same versions makes none anew, and the rest go, as each version is a copy of its own.
func (w *window) canvasFrame(src driver.ImageSource) *imageSlot {
	for i, s := range w.canvasFrames {
		if s.src.Pixels == src.Pixels {
			w.canvasFrames = append(append(w.canvasFrames[:i:i], w.canvasFrames[i+1:]...), s)
			return s
		}
	}
	s := &imageSlot{}
	s.showPixels(src)
	for len(w.canvasFrames) > 0 && (len(w.canvasFrames) >= maxCanvasFrames || w.canvasFramePixels+pixelCount(src.Pixels) > maxCanvasFramePixels) {
		w.canvasFramePixels -= pixelCount(w.canvasFrames[0].src.Pixels)
		w.canvasFrames[0].reset(driver.ImageSource{})
		w.canvasFrames = slices.Delete(w.canvasFrames, 0, 1)
	}
	w.canvasFramePixels += pixelCount(src.Pixels)
	w.canvasFrames = append(w.canvasFrames, s)
	return s
}

func appendView(vs []*view, v *view) []*view {
	if slices.Contains(vs, v) {
		return vs
	}
	return append(vs, v)
}

// setColorAlpha sets c as the source with alpha multiplied by k.
func setColorAlpha(cr uintptr, c driver.Color, k float64) {
	r, g, b, a := c.Components()
	cairoSetSourceRGBA(cr, r, g, b, a*k)
}
