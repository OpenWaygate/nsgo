package glsl

import (
	"fmt"
	"go/constant"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo/internal/shaderir"
)

// UniformBlockSlot records the GLSL uniform block name and flattened binding
// slot for a @group(G) @binding(B) uniform buffer.
type UniformBlockSlot struct {
	Group     uint32
	Binding   uint32
	BlockName string
	Slot      uint32
}

// SamplerPair records one synthesized GLSL combined sampler uniform for a
// static (texture, sampler) binding pair referenced by sampling calls.
type SamplerPair struct {
	Name           string
	Unit           uint32
	TextureGroup   uint32
	TextureBinding uint32
	SamplerGroup   uint32
	SamplerBinding uint32
	HasSampler     bool
	TextureType    shaderir.BasicType
	Comparison     bool
}

// StorageBufferSlot records the GLSL SSBO block name and binding slot for a @group(G) @binding(B) storage buffer.
type StorageBufferSlot struct {
	Group     uint32
	Binding   uint32
	BlockName string
	Slot      uint32
	ReadOnly  bool
}

// StorageImageSlot records the GLSL image uniform name and binding slot for a @group(G) @binding(B) storage texture.
type StorageImageSlot struct {
	Group   uint32
	Binding uint32
	Name    string
	Slot    uint32
}

// PipelineSource holds GLSL 3.30 / 4.30 or GLSL ES 3.00 / 3.10 vertex, fragment, and/or compute shader sources plus resource binding tables.
type PipelineSource struct {
	VertexSource   string
	FragmentSource string
	ComputeSource  string
	WorkgroupSize  [3]uint32
	UniformBlocks  []UniformBlockSlot
	StorageBuffers []StorageBufferSlot
	StorageImages  []StorageImageSlot
	SamplerPairs   []SamplerPair
}

// CompilePipeline emits GLSL 3.30/4.30 Core or GLSL ES 3.00/3.10 vertex, fragment, and/or compute shaders for a 3D GPU pipeline program. Vertex shaders automatically remap canonical WebGPU [0, 1] clip-space depth to OpenGL [-1, 1] before exit. Compute shaders and read/write storage buffers require GLSLVersion430 or GLSLVersionES310.
func CompilePipeline(p *shaderir.Program, version GLSLVersion) (PipelineSource, error) {
	if p == nil {
		return PipelineSource{}, fmt.Errorf("glsl: nil program")
	}
	supportsCompute := version == GLSLVersion430 || version == GLSLVersionES310
	if (p.ComputeFunc.Block != nil || len(p.Workgroups) > 0) && !supportsCompute {
		return PipelineSource{}, fmt.Errorf("glsl: compute shaders require GLSL 4.30 or GLSL ES 3.10 (unsupported on GLSL 3.30 / ES 3.00 / WebGL 2)")
	}
	w := &pipeWriter{
		p:           p,
		version:     version,
		structNames: map[string]string{},
		pairByKey:   map[[2]int]string{},
		bindingSlot: make([]uint32, len(p.Bindings)),
	}
	var uboSlot, ssboSlot, imgSlot uint32
	for i, b := range p.Bindings {
		w.registerStructs(b.Type)
		switch b.Kind {
		case shaderir.BindingUniformBuffer:
			w.bindingSlot[i] = uboSlot
			w.uniformBlocks = append(w.uniformBlocks, UniformBlockSlot{
				Group:     b.Group,
				Binding:   b.Binding,
				BlockName: fmt.Sprintf("UB%d", i),
				Slot:      uboSlot,
			})
			uboSlot++
		case shaderir.BindingStorageBufferRead, shaderir.BindingStorageBufferReadWrite:
			if !supportsCompute {
				return PipelineSource{}, fmt.Errorf("glsl: storage buffers require GLSL 4.30 or GLSL ES 3.10 (unsupported on GLSL 3.30 / ES 3.00 / WebGL 2)")
			}
			w.bindingSlot[i] = ssboSlot
			w.storageBuffers = append(w.storageBuffers, StorageBufferSlot{
				Group:     b.Group,
				Binding:   b.Binding,
				BlockName: fmt.Sprintf("SB%d", i),
				Slot:      ssboSlot,
				ReadOnly:  b.Kind == shaderir.BindingStorageBufferRead,
			})
			ssboSlot++
		case shaderir.BindingStorageTexture:
			if !supportsCompute {
				return PipelineSource{}, fmt.Errorf("glsl: storage textures require GLSL 4.30 or GLSL ES 3.10 (unsupported on GLSL 3.30 / ES 3.00 / WebGL 2)")
			}
			w.bindingSlot[i] = imgSlot
			w.storageImages = append(w.storageImages, StorageImageSlot{
				Group:   b.Group,
				Binding: b.Binding,
				Name:    fmt.Sprintf("B%d", i),
				Slot:    imgSlot,
			})
			imgSlot++
		}
	}
	for _, wt := range p.Workgroups {
		w.registerStructs(wt)
	}
	for _, pv := range p.Privates {
		w.registerStructs(pv)
	}

	wgHelpers := computeWorkgroupHelpers(p)
	var helperLines, nonComputeHelpers []string
	for _, f := range p.Funcs {
		fl := w.emitHelper(f)
		helperLines = append(helperLines, fl...)
		if !wgHelpers[f.Index] {
			nonComputeHelpers = append(nonComputeHelpers, fl...)
		}
	}

	var vsBody, fsBody, csBody []string
	if p.VertexFunc.Block != nil {
		vsBody = w.emitVertex()
	}
	if p.FragmentFunc.Block != nil {
		fsBody = w.emitFragment()
	}
	if p.ComputeFunc.Block != nil {
		csBody = w.emitCompute()
	}

	buildStage := func(stage string, body []string) string {
		if len(body) == 0 {
			return ""
		}
		var lines []string
		hasShadow := false
		hasArray := false
		has3D := false
		hasMS := false
		for _, sp := range w.samplerPairs {
			if sp.Comparison {
				hasShadow = true
			}
			if sp.TextureType == shaderir.Texture2DArray {
				hasArray = true
			}
			if sp.TextureType == shaderir.Texture3D {
				has3D = true
			}
			if sp.TextureType == shaderir.TextureMultisampled2D {
				hasMS = true
			}
		}
		hasImage2D := false
		hasUImage2D := false
		hasIImage2D := false
		for _, b := range p.Bindings {
			if b.Kind != shaderir.BindingStorageTexture {
				continue
			}
			switch glslImageType(b.StorageFormat) {
			case "uimage2D":
				hasUImage2D = true
			case "iimage2D":
				hasIImage2D = true
			default:
				hasImage2D = true
			}
		}
		switch version {
		case GLSLVersionES300, GLSLVersionES310:
			if version == GLSLVersionES310 {
				lines = append(lines, "#version 310 es")
			} else {
				lines = append(lines, "#version 300 es")
			}
			lines = append(lines, "precision highp float;", "precision highp int;")
			if hasShadow {
				lines = append(lines, "precision highp sampler2DShadow;")
			}
			if hasArray {
				lines = append(lines, "precision highp sampler2DArray;")
			}
			if has3D {
				lines = append(lines, "precision highp sampler3D;")
			}
			if hasMS {
				lines = append(lines, "precision highp sampler2DMS;")
			}
			if hasImage2D {
				lines = append(lines, "precision highp image2D;")
			}
			if hasUImage2D {
				lines = append(lines, "precision highp uimage2D;")
			}
			if hasIImage2D {
				lines = append(lines, "precision highp iimage2D;")
			}
			lines = append(lines, "")
		case GLSLVersion430:
			lines = append(lines, "#version 430 core", "")
		default:
			lines = append(lines, "#version 330 core", "")
		}
		for i, st := range w.structTypes {
			lines = append(lines, fmt.Sprintf("struct S%d {", i))
			for j, m := range st.Sub {
				lines = append(lines, fmt.Sprintf("\t%s;", w.declVar(m, fmt.Sprintf("M%d", j))))
			}
			lines = append(lines, "};", "")
		}
		for i, b := range p.Bindings {
			slot := w.bindingSlot[i]
			switch b.Kind {
			case shaderir.BindingUniformBuffer:
				if supportsCompute {
					lines = append(lines, fmt.Sprintf("layout(std140, binding = %d) uniform UB%d {", slot, i))
				} else {
					lines = append(lines, fmt.Sprintf("layout(std140) uniform UB%d {", i))
				}
				lines = append(lines, fmt.Sprintf("\t%s;", w.declVar(b.Type, fmt.Sprintf("B%d", i))))
				lines = append(lines, "};")
			case shaderir.BindingStorageBufferRead:
				lines = append(lines, fmt.Sprintf("layout(std430, binding = %d) readonly buffer SB%d {", slot, i))
				lines = append(lines, fmt.Sprintf("\t%s;", w.declVar(b.Type, fmt.Sprintf("B%d", i))))
				lines = append(lines, "};")
			case shaderir.BindingStorageBufferReadWrite:
				lines = append(lines, fmt.Sprintf("layout(std430, binding = %d) buffer SB%d {", slot, i))
				lines = append(lines, fmt.Sprintf("\t%s;", w.declVar(b.Type, fmt.Sprintf("B%d", i))))
				lines = append(lines, "};")
			case shaderir.BindingStorageTexture:
				qual := glslImageAccess(b.StorageAccess)
				imgTyp := glslImageType(b.StorageFormat)
				lines = append(lines, fmt.Sprintf("layout(%s, binding = %d) %suniform %s B%d;", b.StorageFormat.GLSLName(), slot, qual, imgTyp, i))
			}
		}
		for _, sp := range w.samplerPairs {
			glslType := "sampler2D"
			switch {
			case sp.Comparison:
				glslType = "sampler2DShadow"
			case sp.TextureType == shaderir.Texture3D:
				glslType = "sampler3D"
			case sp.TextureType == shaderir.TextureCube:
				glslType = "samplerCube"
			case sp.TextureType == shaderir.Texture2DArray:
				glslType = "sampler2DArray"
			case sp.TextureType == shaderir.TextureMultisampled2D:
				glslType = "sampler2DMS"
			}
			lines = append(lines, fmt.Sprintf("uniform %s %s;", glslType, sp.Name))
		}
		for i, pv := range p.Privates {
			lines = append(lines, fmt.Sprintf("%s;", w.declVar(pv, fmt.Sprintf("P%d", i))))
		}
		lines = append(lines, "")
		switch stage {
		case "vertex":
			for i, a := range p.Attributes {
				loc := uint32(i)
				if i < len(p.AttributeMeta) {
					loc = p.AttributeMeta[i].Location
				}
				lines = append(lines, fmt.Sprintf("layout(location = %d) in %s;", loc, w.declVar(a, fmt.Sprintf("a%d", i))))
			}
			for i, v := range p.Varyings {
				qual := ""
				if i < len(p.VaryingMeta) && p.VaryingMeta[i].Interpolation == shaderir.InterpFlat {
					qual = "flat "
				}
				lines = append(lines, fmt.Sprintf("%sout %s;", qual, w.declVar(v, fmt.Sprintf("v%d", i))))
			}
		case "fragment":
			for i, v := range p.Varyings {
				qual := ""
				if i < len(p.VaryingMeta) && p.VaryingMeta[i].Interpolation == shaderir.InterpFlat {
					qual = "flat "
				}
				lines = append(lines, fmt.Sprintf("%sin %s;", qual, w.declVar(v, fmt.Sprintf("v%d", i))))
			}
			if !p.FragmentVoid {
				if len(p.FragmentOutputs) > 0 {
					for i, ot := range p.FragmentOutputs {
						loc := uint32(i)
						if i < len(p.FragmentOutputMeta) {
							loc = p.FragmentOutputMeta[i].Location
						}
						lines = append(lines, fmt.Sprintf("layout(location = %d) out %s;", loc, w.declVar(ot, fmt.Sprintf("fragColor%d", i))))
					}
				} else {
					lines = append(lines, "layout(location = 0) out vec4 fragColor;")
				}
			}
		case "compute":
			ws := p.ComputeFunc.WorkgroupSize
			if ws[0] == 0 {
				ws[0] = 1
			}
			if ws[1] == 0 {
				ws[1] = 1
			}
			if ws[2] == 0 {
				ws[2] = 1
			}
			lines = append(lines, fmt.Sprintf("layout(local_size_x = %d, local_size_y = %d, local_size_z = %d) in;", ws[0], ws[1], ws[2]))
			for i, wt := range p.Workgroups {
				lines = append(lines, fmt.Sprintf("shared %s;", w.declVar(wt, fmt.Sprintf("W%d", i))))
			}
		}
		lines = append(lines, "")
		if stage == "compute" {
			lines = append(lines, helperLines...)
		} else {
			lines = append(lines, nonComputeHelpers...)
		}
		lines = append(lines, body...)
		return strings.TrimSpace(strings.Join(lines, "\n")) + "\n"
	}

	return PipelineSource{
		VertexSource:   buildStage("vertex", vsBody),
		FragmentSource: buildStage("fragment", fsBody),
		ComputeSource:  buildStage("compute", csBody),
		WorkgroupSize:  p.ComputeFunc.WorkgroupSize,
		UniformBlocks:  w.uniformBlocks,
		StorageBuffers: w.storageBuffers,
		StorageImages:  w.storageImages,
		SamplerPairs:   w.samplerPairs,
	}, nil
}

func computeWorkgroupHelpers(p *shaderir.Program) map[int]bool {
	if len(p.Workgroups) == 0 || len(p.Funcs) == 0 {
		return nil
	}
	usesWG := map[int]bool{}
	callees := map[int][]int{}
	var walkExpr func(fnIdx int, e shaderir.Expr)
	walkExpr = func(fnIdx int, e shaderir.Expr) {
		switch e.Type {
		case shaderir.WorkgroupVariable:
			usesWG[fnIdx] = true
		case shaderir.FunctionExpr:
			callees[fnIdx] = append(callees[fnIdx], e.Index)
		}
		for _, sub := range e.Exprs {
			walkExpr(fnIdx, sub)
		}
	}
	var walkBlock func(fnIdx int, b *shaderir.Block)
	walkBlock = func(fnIdx int, b *shaderir.Block) {
		if b == nil {
			return
		}
		for _, s := range b.Stmts {
			for _, e := range s.Exprs {
				walkExpr(fnIdx, e)
			}
			for _, sub := range s.Blocks {
				walkBlock(fnIdx, sub)
			}
		}
	}
	for _, f := range p.Funcs {
		walkBlock(f.Index, f.Block)
	}
	changed := true
	for changed {
		changed = false
		for fnIdx, list := range callees {
			if usesWG[fnIdx] {
				continue
			}
			for _, c := range list {
				if usesWG[c] {
					usesWG[fnIdx] = true
					changed = true
					break
				}
			}
		}
	}
	return usesWG
}

func glslImageAccess(a shaderir.StorageAccess) string {
	switch a {
	case shaderir.StorageAccessRead:
		return "readonly "
	case shaderir.StorageAccessWrite:
		return "writeonly "
	default:
		return ""
	}
}

func glslImageType(f shaderir.StorageTextureFormat) string {
	switch f {
	case shaderir.StorageFormatR32Uint:
		return "uimage2D"
	case shaderir.StorageFormatR32Sint:
		return "iimage2D"
	default:
		return "image2D"
	}
}

type pipeWriter struct {
	p              *shaderir.Program
	version        GLSLVersion
	structNames    map[string]string
	structTypes    []shaderir.Type
	bindingSlot    []uint32
	uniformBlocks  []UniformBlockSlot
	storageBuffers []StorageBufferSlot
	storageImages  []StorageImageSlot
	samplerPairs   []SamplerPair
	pairByKey      map[[2]int]string
}

func (w *pipeWriter) registerStructs(t shaderir.Type) {
	switch t.Main {
	case shaderir.Struct:
		w.structName(t)
	case shaderir.Array:
		if len(t.Sub) > 0 {
			w.registerStructs(t.Sub[0])
		}
	}
}

func (w *pipeWriter) structName(t shaderir.Type) string {
	key := t.String()
	if n, ok := w.structNames[key]; ok {
		return n
	}
	for _, f := range t.Sub {
		w.registerStructs(f)
	}
	n := fmt.Sprintf("S%d", len(w.structTypes))
	w.structNames[key] = n
	w.structTypes = append(w.structTypes, t)
	return n
}

func (w *pipeWriter) typeStr(t shaderir.Type) string {
	if t.Main == shaderir.Struct {
		return w.structName(t)
	}
	return basicTypeString(t.Main)
}

func (w *pipeWriter) arrayBaseAndDims(t shaderir.Type) (string, string) {
	var dims strings.Builder
	cur := t
	for cur.Main == shaderir.Array {
		if cur.Length == 0 {
			dims.WriteString("[]")
		} else {
			fmt.Fprintf(&dims, "[%d]", cur.Length)
		}
		cur = cur.Sub[0]
	}
	return w.typeStr(cur), dims.String()
}

func (w *pipeWriter) declVar(t shaderir.Type, name string) string {
	if t.Main == shaderir.Array {
		base, dims := w.arrayBaseAndDims(t)
		return fmt.Sprintf("%s %s%s", base, name, dims)
	}
	return fmt.Sprintf("%s %s", w.typeStr(t), name)
}

func (w *pipeWriter) zeroExpr(t shaderir.Type) string {
	switch t.Main {
	case shaderir.Bool:
		return "false"
	case shaderir.Int:
		return "0"
	case shaderir.Uint:
		return "0u"
	case shaderir.Float:
		return "0.0"
	case shaderir.Vec2:
		return "vec2(0.0)"
	case shaderir.Vec3:
		return "vec3(0.0)"
	case shaderir.Vec4:
		return "vec4(0.0)"
	case shaderir.IVec2:
		return "ivec2(0)"
	case shaderir.IVec3:
		return "ivec3(0)"
	case shaderir.IVec4:
		return "ivec4(0)"
	case shaderir.UVec2:
		return "uvec2(0u)"
	case shaderir.UVec3:
		return "uvec3(0u)"
	case shaderir.UVec4:
		return "uvec4(0u)"
	case shaderir.Mat2, shaderir.Mat3, shaderir.Mat4,
		shaderir.Mat2x3, shaderir.Mat2x4, shaderir.Mat3x2,
		shaderir.Mat3x4, shaderir.Mat4x2, shaderir.Mat4x3:
		return fmt.Sprintf("%s(0.0)", basicTypeString(t.Main))
	case shaderir.Struct:
		parts := make([]string, len(t.Sub))
		for i, f := range t.Sub {
			parts[i] = w.zeroExpr(f)
		}
		return fmt.Sprintf("%s(%s)", w.structName(t), strings.Join(parts, ", "))
	case shaderir.Array:
		if len(t.Sub) > 0 && t.Length > 0 {
			elem := w.zeroExpr(t.Sub[0])
			parts := make([]string, t.Length)
			for i := range parts {
				parts[i] = elem
			}
			base, dims := w.arrayBaseAndDims(t)
			return fmt.Sprintf("%s%s(%s)", base, dims, strings.Join(parts, ", "))
		}
	}
	return "0"
}

func hasLargeArray(t shaderir.Type) bool {
	switch t.Main {
	case shaderir.Array:
		if t.Length > 16 {
			return true
		}
		if len(t.Sub) > 0 {
			return hasLargeArray(t.Sub[0])
		}
	case shaderir.Struct:
		if slices.ContainsFunc(t.Sub, hasLargeArray) {
			return true
		}
	}
	return false
}

func (w *pipeWriter) emitInitTarget(indent, target string, t shaderir.Type, depth int) []string {
	switch t.Main {
	case shaderir.None:
		return nil
	case shaderir.Array:
		if len(t.Sub) == 0 || t.Length == 0 {
			return nil
		}
		if t.Length > 16 {
			idxVar := fmt.Sprintf("__i%d", depth)
			lines := []string{fmt.Sprintf("%sfor (int %s = 0; %s < %d; %s++) {", indent, idxVar, idxVar, t.Length, idxVar)}
			lines = append(lines, w.emitInitTarget(indent+"\t", fmt.Sprintf("%s[%s]", target, idxVar), t.Sub[0], depth+1)...)
			lines = append(lines, indent+"}")
			return lines
		}
		var lines []string
		for i := range t.Length {
			lines = append(lines, w.emitInitTarget(indent, fmt.Sprintf("%s[%d]", target, i), t.Sub[0], depth+1)...)
		}
		return lines
	case shaderir.Struct:
		if hasLargeArray(t) {
			var lines []string
			for i, f := range t.Sub {
				lines = append(lines, w.emitInitTarget(indent, fmt.Sprintf("%s.M%d", target, i), f, depth)...)
			}
			return lines
		}
		return []string{fmt.Sprintf("%s%s = %s;", indent, target, w.zeroExpr(t))}
	default:
		return []string{fmt.Sprintf("%s%s = %s;", indent, target, w.zeroExpr(t))}
	}
}

func (w *pipeWriter) emitInitLocal(indent, name string, t shaderir.Type, decl bool) []string {
	if t.Main == shaderir.None {
		return nil
	}
	if decl {
		if t.Main == shaderir.Array || (t.Main == shaderir.Struct && hasLargeArray(t)) {
			lines := []string{fmt.Sprintf("%s%s;", indent, w.declVar(t, name))}
			return append(lines, w.emitInitTarget(indent, name, t, 0)...)
		}
		return []string{fmt.Sprintf("%s%s = %s;", indent, w.declVar(t, name), w.zeroExpr(t))}
	}
	return w.emitInitTarget(indent, name, t, 0)
}

func (w *pipeWriter) texType(texIdx int) shaderir.BasicType {
	if texIdx >= 0 && texIdx < len(w.p.Bindings) {
		return w.p.Bindings[texIdx].Type.Main
	}
	return shaderir.Texture2D
}

func (w *pipeWriter) registerSamplerPair(texIdx, sampIdx int, comparison bool) string {
	key := [2]int{texIdx, sampIdx}
	if name, ok := w.pairByKey[key]; ok {
		return name
	}
	unit := uint32(len(w.samplerPairs))
	name := fmt.Sprintf("S_t%d_s%d", texIdx, sampIdx)
	if sampIdx < 0 {
		name = fmt.Sprintf("S_t%d_raw", texIdx)
	}
	w.pairByKey[key] = name
	var tg, tb, sg, sb uint32
	var texType shaderir.BasicType
	if texIdx >= 0 && texIdx < len(w.p.Bindings) {
		tg, tb = w.p.Bindings[texIdx].Group, w.p.Bindings[texIdx].Binding
		texType = w.p.Bindings[texIdx].Type.Main
	}
	if sampIdx >= 0 && sampIdx < len(w.p.Bindings) {
		sg, sb = w.p.Bindings[sampIdx].Group, w.p.Bindings[sampIdx].Binding
		if w.p.Bindings[sampIdx].Type.Main == shaderir.SamplerComparison {
			comparison = true
		}
	}
	w.samplerPairs = append(w.samplerPairs, SamplerPair{
		Name:           name,
		Unit:           unit,
		TextureGroup:   tg,
		TextureBinding: tb,
		SamplerGroup:   sg,
		SamplerBinding: sb,
		HasSampler:     sampIdx >= 0,
		TextureType:    texType,
		Comparison:     comparison,
	})
	return name
}

func (w *pipeWriter) emitHelper(f shaderir.Func) []string {
	var params []string
	for i, pt := range f.InParams {
		params = append(params, w.declVar(pt, fmt.Sprintf("l%d", i)))
	}
	ret := "void"
	if f.Return.Main != shaderir.None {
		ret = w.typeStr(f.Return)
	}
	lines := []string{fmt.Sprintf("%s F%d(%s) {", ret, f.Index, strings.Join(params, ", "))}
	lines = append(lines, w.emitBlock(f.Block, f.Block, 1, "helper", &f)...)
	lines = append(lines, "}", "")
	return lines
}

func (w *pipeWriter) emitVertex() []string {
	lines := []string{"void main() {"}
	lines = append(lines, w.emitBlock(w.p.VertexFunc.Block, w.p.VertexFunc.Block, 1, "vertex", nil)...)
	lines = append(lines, "\tgl_Position.z = gl_Position.z * 2.0 - gl_Position.w;")
	lines = append(lines, "}", "")
	return lines
}

func (w *pipeWriter) emitFragment() []string {
	lines := []string{"void main() {"}
	lines = append(lines, w.emitBlock(w.p.FragmentFunc.Block, w.p.FragmentFunc.Block, 1, "fragment", nil)...)
	lines = append(lines, "}", "")
	return lines
}

func (w *pipeWriter) emitCompute() []string {
	lines := []string{"void main() {"}
	lines = append(lines, w.emitBlock(w.p.ComputeFunc.Block, w.p.ComputeFunc.Block, 1, "compute", nil)...)
	lines = append(lines, "}", "")
	return lines
}

func (w *pipeWriter) localType(top, b *shaderir.Block, idx int, stage string, fn *shaderir.Func) shaderir.Type {
	switch stage {
	case "vertex":
		na := len(w.p.Attributes)
		nv := len(w.p.Varyings)
		switch {
		case idx < na:
			return w.p.Attributes[idx]
		case idx == na:
			return shaderir.Type{Main: shaderir.Vec4}
		case idx < na+nv+1:
			return w.p.Varyings[idx-na-1]
		}
	case "fragment":
		nv := len(w.p.Varyings)
		no := len(w.p.FragmentOutputs)
		switch {
		case idx == 0:
			return shaderir.Type{Main: shaderir.Vec4}
		case idx < nv+1:
			return w.p.Varyings[idx-1]
		case idx < nv+1+no:
			return w.p.FragmentOutputs[idx-nv-1]
		}
	case "helper":
		if fn != nil {
			ni := len(fn.InParams)
			no := len(fn.OutParams)
			if idx < ni {
				return fn.InParams[idx]
			}
			if idx < ni+no {
				return fn.OutParams[idx-ni]
			}
		}
	}
	if t, ok := findBlockLocalType(top, b, idx); ok {
		return t
	}
	return shaderir.Type{}
}

func findBlockLocalType(cur, target *shaderir.Block, idx int) (shaderir.Type, bool) {
	if cur == nil || !blockContains(cur, target) {
		return shaderir.Type{}, false
	}
	if rel := idx - cur.LocalVarIndexOffset; rel >= 0 && rel < len(cur.LocalVars) {
		return cur.LocalVars[rel], true
	}
	if cur == target {
		return shaderir.Type{}, false
	}
	for _, s := range cur.Stmts {
		for _, child := range s.Blocks {
			if t, ok := findBlockLocalType(child, target, idx); ok {
				return t, true
			}
		}
	}
	return shaderir.Type{}, false
}

func blockContains(cur, target *shaderir.Block) bool {
	if cur == target {
		return true
	}
	for _, s := range cur.Stmts {
		for _, child := range s.Blocks {
			if blockContains(child, target) {
				return true
			}
		}
	}
	return false
}

func (w *pipeWriter) localName(stage string, idx int) string {
	switch stage {
	case "vertex":
		na := len(w.p.Attributes)
		nv := len(w.p.Varyings)
		switch {
		case idx < na:
			return fmt.Sprintf("a%d", idx)
		case idx == na:
			return "gl_Position"
		case idx < na+nv+1:
			return fmt.Sprintf("v%d", idx-na-1)
		}
	case "fragment":
		nv := len(w.p.Varyings)
		no := len(w.p.FragmentOutputs)
		switch {
		case idx == 0:
			return "gl_FragCoord"
		case idx < nv+1:
			return fmt.Sprintf("v%d", idx-1)
		case idx < nv+1+no:
			return fmt.Sprintf("fragColor%d", idx-nv-1)
		}
	}
	return fmt.Sprintf("l%d", idx)
}

func (w *pipeWriter) emitBlock(top, b *shaderir.Block, level int, stage string, fn *shaderir.Func) []string {
	if b == nil {
		return nil
	}
	indent := strings.Repeat("\t", level)
	var lines []string
	for i, lt := range b.LocalVars {
		if lt.Main != shaderir.None {
			lines = append(lines, w.emitInitLocal(indent, fmt.Sprintf("l%d", b.LocalVarIndexOffset+i), lt, true)...)
		}
	}
	for _, s := range b.Stmts {
		switch s.Type {
		case shaderir.ExprStmt:
			if s.Exprs[0].Type == shaderir.Call && len(s.Exprs[0].Exprs) >= 4 && s.Exprs[0].Exprs[0].BuiltinFunc == shaderir.AtomicCompareExchangeWeak {
				call := s.Exprs[0]
				lines = append(lines, fmt.Sprintf("%satomicCompSwap(%s, %s, %s);", indent, w.emitExpr(call.Exprs[1], stage), w.emitExpr(call.Exprs[2], stage), w.emitExpr(call.Exprs[3], stage)))
				break
			}
			lines = append(lines, fmt.Sprintf("%s%s;", indent, w.emitExpr(s.Exprs[0], stage)))
		case shaderir.BlockStmt:
			lines = append(lines, indent+"{")
			lines = append(lines, w.emitBlock(top, s.Blocks[0], level+1, stage, fn)...)
			lines = append(lines, indent+"}")
		case shaderir.Assign:
			if s.Exprs[1].Type == shaderir.Call && len(s.Exprs[1].Exprs) >= 4 && s.Exprs[1].Exprs[0].BuiltinFunc == shaderir.AtomicCompareExchangeWeak {
				call := s.Exprs[1]
				scalar := shaderir.Int
				scalarStr := "int"
				if w.isAtomicUint(call) {
					scalar = shaderir.Uint
					scalarStr = "uint"
				}
				resName := w.typeStr(shaderir.AtomicCompareExchangeResultType(scalar))
				lines = append(lines,
					indent+"{",
					fmt.Sprintf("%s\t%s __cmp = %s;", indent, scalarStr, w.emitExpr(call.Exprs[2], stage)),
					fmt.Sprintf("%s\t%s __orig = atomicCompSwap(%s, __cmp, %s);", indent, scalarStr, w.emitExpr(call.Exprs[1], stage), w.emitExpr(call.Exprs[3], stage)),
					fmt.Sprintf("%s\t%s = %s(__orig, __orig == __cmp);", indent, w.emitExpr(s.Exprs[0], stage), resName),
					indent+"}",
				)
				break
			}
			lines = append(lines, fmt.Sprintf("%s%s = %s;", indent, w.emitExpr(s.Exprs[0], stage), w.emitExpr(s.Exprs[1], stage)))
		case shaderir.Init:
			if t := w.localType(top, b, s.InitIndex, stage, fn); t.Main != shaderir.None {
				lines = append(lines, w.emitInitLocal(indent, w.localName(stage, s.InitIndex), t, false)...)
			}
		case shaderir.If:
			lines = append(lines, fmt.Sprintf("%sif (%s) {", indent, w.emitExpr(s.Exprs[0], stage)))
			lines = append(lines, w.emitBlock(top, s.Blocks[0], level+1, stage, fn)...)
			if len(s.Blocks) > 1 {
				lines = append(lines, indent+"} else {")
				lines = append(lines, w.emitBlock(top, s.Blocks[1], level+1, stage, fn)...)
			}
			lines = append(lines, indent+"}")
		case shaderir.For:
			v := w.localName(stage, s.ForVarIndex)
			var initStr, endStr string
			if len(s.Exprs) >= 2 {
				initStr = w.emitExpr(s.Exprs[0], stage)
				endStr = w.emitExpr(s.Exprs[1], stage)
			} else {
				initStr = glslConstLit(s.ForInit, s.ForVarType.Main == shaderir.Uint)
				endStr = glslConstLit(s.ForEnd, s.ForVarType.Main == shaderir.Uint)
			}
			deltaStr := glslConstLit(s.ForDelta, s.ForVarType.Main == shaderir.Uint)
			lines = append(lines, fmt.Sprintf("%sfor (%s = %s; %s %s %s; %s += %s) {",
				indent, w.declVar(s.ForVarType, v), initStr, v, opString(s.ForOp), endStr, v, deltaStr))
			lines = append(lines, w.emitBlock(top, s.Blocks[0], level+1, stage, fn)...)
			lines = append(lines, indent+"}")
		case shaderir.Continue:
			lines = append(lines, indent+"continue;")
		case shaderir.Break:
			lines = append(lines, indent+"break;")
		case shaderir.Return:
			switch stage {
			case "vertex":
				lines = append(lines, indent+"gl_Position.z = gl_Position.z * 2.0 - gl_Position.w;")
				lines = append(lines, indent+"return;")
			case "fragment":
				if len(s.Exprs) > 0 {
					lines = append(lines, fmt.Sprintf("%sfragColor = %s;", indent, w.emitExpr(s.Exprs[0], stage)))
				}
				lines = append(lines, indent+"return;")
			default:
				if len(s.Exprs) == 0 {
					lines = append(lines, indent+"return;")
				} else {
					lines = append(lines, fmt.Sprintf("%sreturn %s;", indent, w.emitExpr(s.Exprs[0], stage)))
				}
			}
		case shaderir.Discard:
			lines = append(lines, indent+"discard;")
		}
	}
	return lines
}

func (w *pipeWriter) emitExpr(e shaderir.Expr, stage string) string {
	switch e.Type {
	case shaderir.NumberExpr:
		return glslConstLit(e.Const, e.Unsigned)
	case shaderir.LocalVariable:
		return w.localName(stage, e.Index)
	case shaderir.BindingVariable:
		return fmt.Sprintf("B%d", e.Index)
	case shaderir.PrivateVariable:
		return fmt.Sprintf("P%d", e.Index)
	case shaderir.WorkgroupVariable:
		return fmt.Sprintf("W%d", e.Index)
	case shaderir.BuiltinInput:
		switch shaderir.StageBuiltin(e.Index) {
		case shaderir.BuiltinVertexIndex:
			return "uint(gl_VertexID)"
		case shaderir.BuiltinInstanceIndex:
			return "uint(gl_InstanceID)"
		case shaderir.BuiltinFrontFacing:
			return "gl_FrontFacing"
		case shaderir.BuiltinPosition:
			return "gl_FragCoord"
		case shaderir.BuiltinGlobalInvocationID:
			return "gl_GlobalInvocationID"
		case shaderir.BuiltinLocalInvocationID:
			return "gl_LocalInvocationID"
		case shaderir.BuiltinWorkgroupID:
			return "gl_WorkGroupID"
		case shaderir.BuiltinNumWorkgroups:
			return "gl_NumWorkGroups"
		case shaderir.BuiltinLocalInvocationIndex:
			return "gl_LocalInvocationIndex"
		}
	case shaderir.StructConstruct:
		name := w.typeStr(*e.StructType)
		args := make([]string, len(e.Exprs))
		for i, a := range e.Exprs {
			args[i] = w.emitExpr(a, stage)
		}
		return fmt.Sprintf("%s(%s)", name, strings.Join(args, ", "))
	case shaderir.Unary:
		return fmt.Sprintf("(%s%s)", opString(e.Op), w.emitExpr(e.Exprs[0], stage))
	case shaderir.Binary:
		return fmt.Sprintf("(%s %s %s)", w.emitExpr(e.Exprs[0], stage), opString(e.Op), w.emitExpr(e.Exprs[1], stage))
	case shaderir.Selection:
		return fmt.Sprintf("((%s) ? (%s) : (%s))", w.emitExpr(e.Exprs[0], stage), w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
	case shaderir.FieldSelector:
		base := w.emitExpr(e.Exprs[0], stage)
		switch m := e.Exprs[1]; m.Type {
		case shaderir.SwizzlingExpr:
			return fmt.Sprintf("(%s).%s", base, m.Swizzling)
		case shaderir.StructMember:
			return fmt.Sprintf("(%s).M%d", base, m.Index)
		}
	case shaderir.Index:
		return fmt.Sprintf("(%s)[%s]", w.emitExpr(e.Exprs[0], stage), w.emitExpr(e.Exprs[1], stage))
	case shaderir.Call:
		callee := e.Exprs[0]
		if callee.Type == shaderir.FunctionExpr {
			args := make([]string, len(e.Exprs)-1)
			for i, a := range e.Exprs[1:] {
				args[i] = w.emitExpr(a, stage)
			}
			return fmt.Sprintf("F%d(%s)", callee.Index, strings.Join(args, ", "))
		}
		switch callee.BuiltinFunc {
		case shaderir.TextureSample:
			texIdx := e.Exprs[1].Index
			sampIdx := e.Exprs[2].Index
			comb := w.registerSamplerPair(texIdx, sampIdx, false)
			if w.texType(texIdx) == shaderir.Texture2DArray && len(e.Exprs) >= 5 {
				return fmt.Sprintf("texture(%s, vec3(%s, float(%s)))", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage))
			}
			suffix := ""
			if texIdx >= 0 && texIdx < len(w.p.Bindings) && w.p.Bindings[texIdx].Type.Main == shaderir.TextureDepth2D {
				suffix = ".r"
			}
			if len(e.Exprs) >= 5 {
				return fmt.Sprintf("textureOffset(%s, %s, %s)%s", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage), suffix)
			}
			return fmt.Sprintf("texture(%s, %s)%s", comb, w.emitExpr(e.Exprs[3], stage), suffix)
		case shaderir.TextureSampleLevel:
			texIdx := e.Exprs[1].Index
			comb := w.registerSamplerPair(texIdx, e.Exprs[2].Index, false)
			if w.texType(texIdx) == shaderir.Texture2DArray && len(e.Exprs) >= 6 {
				return fmt.Sprintf("textureLod(%s, vec3(%s, float(%s)), %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage), w.emitExpr(e.Exprs[5], stage))
			}
			lod := w.emitExpr(e.Exprs[4], stage)
			suffix := ""
			if texIdx >= 0 && texIdx < len(w.p.Bindings) && w.p.Bindings[texIdx].Type.Main == shaderir.TextureDepth2D {
				lod = fmt.Sprintf("float(%s)", lod)
				suffix = ".r"
			}
			if len(e.Exprs) >= 6 {
				return fmt.Sprintf("textureLodOffset(%s, %s, %s, %s)%s", comb, w.emitExpr(e.Exprs[3], stage), lod, w.emitExpr(e.Exprs[5], stage), suffix)
			}
			return fmt.Sprintf("textureLod(%s, %s, %s)%s", comb, w.emitExpr(e.Exprs[3], stage), lod, suffix)
		case shaderir.TextureSampleBias:
			texIdx := e.Exprs[1].Index
			comb := w.registerSamplerPair(texIdx, e.Exprs[2].Index, false)
			if w.texType(texIdx) == shaderir.Texture2DArray && len(e.Exprs) >= 6 {
				return fmt.Sprintf("texture(%s, vec3(%s, float(%s)), %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage), w.emitExpr(e.Exprs[5], stage))
			}
			if len(e.Exprs) >= 6 {
				return fmt.Sprintf("textureOffset(%s, %s, %s, %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[5], stage), w.emitExpr(e.Exprs[4], stage))
			}
			return fmt.Sprintf("texture(%s, %s, %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage))
		case shaderir.TextureSampleGrad:
			texIdx := e.Exprs[1].Index
			comb := w.registerSamplerPair(texIdx, e.Exprs[2].Index, false)
			if w.texType(texIdx) == shaderir.Texture2DArray && len(e.Exprs) >= 7 {
				return fmt.Sprintf("textureGrad(%s, vec3(%s, float(%s)), %s, %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage), w.emitExpr(e.Exprs[5], stage), w.emitExpr(e.Exprs[6], stage))
			}
			if len(e.Exprs) >= 7 {
				return fmt.Sprintf("textureGradOffset(%s, %s, %s, %s, %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage), w.emitExpr(e.Exprs[5], stage), w.emitExpr(e.Exprs[6], stage))
			}
			return fmt.Sprintf("textureGrad(%s, %s, %s, %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage), w.emitExpr(e.Exprs[5], stage))
		case shaderir.TextureSampleCompare:
			comb := w.registerSamplerPair(e.Exprs[1].Index, e.Exprs[2].Index, true)
			if len(e.Exprs) >= 6 {
				return fmt.Sprintf("textureOffset(%s, vec3(%s, %s), %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage), w.emitExpr(e.Exprs[5], stage))
			}
			return fmt.Sprintf("texture(%s, vec3(%s, %s))", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage))
		case shaderir.TextureSampleCompareLevel:
			comb := w.registerSamplerPair(e.Exprs[1].Index, e.Exprs[2].Index, true)
			if len(e.Exprs) >= 6 {
				return fmt.Sprintf("textureGradOffset(%s, vec3(%s, %s), vec2(0.0), vec2(0.0), %s)", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage), w.emitExpr(e.Exprs[5], stage))
			}
			return fmt.Sprintf("textureGrad(%s, vec3(%s, %s), vec2(0.0), vec2(0.0))", comb, w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage))
		case shaderir.TextureLoad:
			texIdx := e.Exprs[1].Index
			if texIdx >= 0 && texIdx < len(w.p.Bindings) && w.p.Bindings[texIdx].Kind == shaderir.BindingStorageTexture {
				return fmt.Sprintf("imageLoad(B%d, ivec2(%s))", texIdx, w.emitExpr(e.Exprs[2], stage))
			}
			comb := w.registerSamplerPair(texIdx, -1, false)
			if w.texType(texIdx) == shaderir.Texture2DArray && len(e.Exprs) >= 5 {
				return fmt.Sprintf("texelFetch(%s, ivec3(%s, int(%s)), int(%s))", comb, w.emitExpr(e.Exprs[2], stage), w.emitExpr(e.Exprs[3], stage), w.emitExpr(e.Exprs[4], stage))
			}
			if w.texType(texIdx) == shaderir.Texture3D {
				return fmt.Sprintf("texelFetch(%s, ivec3(%s), int(%s))", comb, w.emitExpr(e.Exprs[2], stage), w.emitExpr(e.Exprs[3], stage))
			}
			if texIdx >= 0 && texIdx < len(w.p.Bindings) && w.p.Bindings[texIdx].Type.Main == shaderir.TextureDepth2D {
				return fmt.Sprintf("texelFetch(%s, ivec2(%s), int(%s)).r", comb, w.emitExpr(e.Exprs[2], stage), w.emitExpr(e.Exprs[3], stage))
			}
			return fmt.Sprintf("texelFetch(%s, ivec2(%s), int(%s))", comb, w.emitExpr(e.Exprs[2], stage), w.emitExpr(e.Exprs[3], stage))
		case shaderir.TextureDimensions:
			texIdx := e.Exprs[1].Index
			if texIdx >= 0 && texIdx < len(w.p.Bindings) && w.p.Bindings[texIdx].Kind == shaderir.BindingStorageTexture {
				return fmt.Sprintf("uvec2(imageSize(B%d))", texIdx)
			}
			comb := w.registerSamplerPair(texIdx, -1, false)
			lod := "0"
			if len(e.Exprs) >= 3 {
				lod = fmt.Sprintf("int(%s)", w.emitExpr(e.Exprs[2], stage))
			}
			switch w.texType(texIdx) {
			case shaderir.Texture3D:
				return fmt.Sprintf("uvec3(textureSize(%s, %s))", comb, lod)
			case shaderir.Texture2DArray:
				return fmt.Sprintf("uvec2(textureSize(%s, %s).xy)", comb, lod)
			case shaderir.TextureMultisampled2D:
				return fmt.Sprintf("uvec2(textureSize(%s))", comb)
			default:
				return fmt.Sprintf("uvec2(textureSize(%s, %s))", comb, lod)
			}
		case shaderir.TextureStore:
			return fmt.Sprintf("imageStore(%s, ivec2(%s), %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage), w.emitExpr(e.Exprs[3], stage))
		case shaderir.ArrayLength:
			return fmt.Sprintf("uint((%s).length())", w.emitExpr(e.Exprs[1], stage))
		case shaderir.WorkgroupBarrier:
			return "barrier()"
		case shaderir.StorageBarrier:
			return "memoryBarrierBuffer(); barrier()"
		case shaderir.AtomicLoad:
			zero := "0"
			if w.isAtomicUint(e) {
				zero = "0u"
			}
			return fmt.Sprintf("atomicOr(%s, %s)", w.emitExpr(e.Exprs[1], stage), zero)
		case shaderir.AtomicStore:
			return fmt.Sprintf("atomicExchange(%s, %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
		case shaderir.AtomicAdd:
			return fmt.Sprintf("atomicAdd(%s, %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
		case shaderir.AtomicSub:
			val := w.emitExpr(e.Exprs[2], stage)
			if w.isAtomicUint(e) {
				return fmt.Sprintf("atomicAdd(%s, (0u - (%s)))", w.emitExpr(e.Exprs[1], stage), val)
			}
			return fmt.Sprintf("atomicAdd(%s, -(%s))", w.emitExpr(e.Exprs[1], stage), val)
		case shaderir.AtomicMax:
			return fmt.Sprintf("atomicMax(%s, %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
		case shaderir.AtomicMin:
			return fmt.Sprintf("atomicMin(%s, %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
		case shaderir.AtomicAnd:
			return fmt.Sprintf("atomicAnd(%s, %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
		case shaderir.AtomicOr:
			return fmt.Sprintf("atomicOr(%s, %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
		case shaderir.AtomicXor:
			return fmt.Sprintf("atomicXor(%s, %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
		case shaderir.AtomicExchange:
			return fmt.Sprintf("atomicExchange(%s, %s)", w.emitExpr(e.Exprs[1], stage), w.emitExpr(e.Exprs[2], stage))
		default:
			args := make([]string, len(e.Exprs)-1)
			for i, a := range e.Exprs[1:] {
				args[i] = w.emitExpr(a, stage)
			}
			var cc compileContext
			return fmt.Sprintf("%s(%s)", cc.builtinFuncString(callee.BuiltinFunc), strings.Join(args, ", "))
		}
	}
	return "0"
}

func (w *pipeWriter) isAtomicUint(call shaderir.Expr) bool {
	if call.Unsigned {
		return true
	}
	if len(call.Exprs) > 1 {
		if t := w.storageExprType(call.Exprs[1]); t.Main == shaderir.AtomicUint {
			return true
		}
	}
	return false
}

func (w *pipeWriter) storageExprType(e shaderir.Expr) shaderir.Type {
	switch e.Type {
	case shaderir.BindingVariable:
		if e.Index >= 0 && e.Index < len(w.p.Bindings) {
			return w.p.Bindings[e.Index].Type
		}
	case shaderir.WorkgroupVariable:
		if e.Index >= 0 && e.Index < len(w.p.Workgroups) {
			return w.p.Workgroups[e.Index]
		}
	case shaderir.FieldSelector:
		base := w.storageExprType(e.Exprs[0])
		if m := e.Exprs[1]; m.Type == shaderir.StructMember && base.Main == shaderir.Struct && m.Index >= 0 && m.Index < len(base.Sub) {
			return base.Sub[m.Index]
		}
	case shaderir.Index:
		base := w.storageExprType(e.Exprs[0])
		if base.Main == shaderir.Array && len(base.Sub) > 0 {
			return base.Sub[0]
		}
	}
	return shaderir.Type{}
}

func glslConstLit(c constant.Value, unsigned bool) string {
	switch c.Kind() {
	case constant.Bool:
		if constant.BoolVal(c) {
			return "true"
		}
		return "false"
	case constant.Int:
		if unsigned {
			v, _ := constant.Uint64Val(c)
			return fmt.Sprintf("%du", v)
		}
		v, _ := constant.Int64Val(c)
		return fmt.Sprintf("%d", v)
	case constant.Float:
		f, _ := constant.Float64Val(c)
		s := fmt.Sprintf("%g", f)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s
	}
	return "0"
}
