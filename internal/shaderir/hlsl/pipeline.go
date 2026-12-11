package hlsl

import (
	"fmt"
	"go/constant"
	"slices"
	"strings"

	"github.com/nsgo-dev/nsgo/internal/shaderir"
)

// RegisterBinding records the HLSL register (bN, tN, or sN) assigned to a
// WGSL @group(G) @binding(B) resource.
type RegisterBinding struct {
	Group    uint32
	Binding  uint32
	Kind     shaderir.BindingKind
	Register uint32
}

// PipelineSource holds HLSL Shader Model 5.0 vertex, pixel, and/or compute shader sources and register bindings compiled from a GPU pipeline shaderir.Program.
type PipelineSource struct {
	VertexSource  string
	PixelSource   string
	ComputeSource string
	VertexEntry   string
	PixelEntry    string
	ComputeEntry  string
	WorkgroupSize [3]uint32
	Registers     []RegisterBinding
}

// CompilePipeline emits HLSL SM 5.0 vertex, pixel, and/or compute shaders for a 3D GPU pipeline program.
func CompilePipeline(p *shaderir.Program) (PipelineSource, error) {
	if p == nil {
		return PipelineSource{}, fmt.Errorf("hlsl: nil program")
	}
	renderStages := p.ComputeFunc.Block == nil || p.VertexFunc.Block != nil || p.FragmentFunc.Block != nil
	rawBindings := make([]bool, len(p.Bindings))
	for i, b := range p.Bindings {
		switch b.Kind {
		case shaderir.BindingStorageBufferRead:
			rawBindings[i] = renderStages || hasEmbeddedRuntimeArray(b.Type)
		case shaderir.BindingStorageBufferReadWrite:
			rawBindings[i] = b.Type.Main == shaderir.None || hasEmbeddedRuntimeArray(b.Type)
		}
	}
	w := &pipeWriter{
		p:              p,
		valueNames:     map[string]string{},
		needStructCtor: map[string]bool{},
		bindingReg:     make([]uint32, len(p.Bindings)),
		usesDimStorage: map[string]bool{},
		lenHelpers:     map[int]bool{},
		storageHelpers: map[storageHelperKey]string{},
		rawBindings:    rawBindings,
	}
	var bReg, tReg, uReg, sReg uint32
	for i, b := range p.Bindings {
		switch b.Kind {
		case shaderir.BindingUniformBuffer:
			w.typeStr(b.Type)
			w.bindingReg[i] = bReg
			w.regs = append(w.regs, RegisterBinding{Group: b.Group, Binding: b.Binding, Kind: b.Kind, Register: bReg})
			bReg++
		case shaderir.BindingStorageBufferRead, shaderir.BindingTexture:
			if b.Kind == shaderir.BindingStorageBufferRead && !w.rawBindings[i] {
				w.typeStr(storageElement(b.Type))
			}
			w.bindingReg[i] = tReg
			w.regs = append(w.regs, RegisterBinding{Group: b.Group, Binding: b.Binding, Kind: b.Kind, Register: tReg})
			tReg++
		case shaderir.BindingStorageBufferReadWrite, shaderir.BindingStorageTexture:
			if b.Kind == shaderir.BindingStorageBufferReadWrite && !w.rawBindings[i] {
				w.typeStr(storageElement(b.Type))
			}
			w.bindingReg[i] = uReg
			w.regs = append(w.regs, RegisterBinding{Group: b.Group, Binding: b.Binding, Kind: b.Kind, Register: uReg})
			uReg++
		case shaderir.BindingSampler:
			w.bindingReg[i] = sReg
			w.regs = append(w.regs, RegisterBinding{Group: b.Group, Binding: b.Binding, Kind: b.Kind, Register: sReg})
			sReg++
		}
	}
	for _, wt := range p.Workgroups {
		elem := wt
		for elem.Main == shaderir.Array && len(elem.Sub) > 0 {
			elem = elem.Sub[0]
		}
		w.typeStr(elem)
	}
	for _, pv := range p.Privates {
		w.typeStr(pv)
	}

	vEntry := p.VertexEntry
	if vEntry == "" && p.VertexFunc.Block != nil {
		vEntry = "vs_main"
	}
	pEntry := p.FragmentEntry
	if pEntry == "" && p.FragmentFunc.Block != nil {
		pEntry = "fs_main"
	}
	cEntry := p.ComputeEntry
	if cEntry == "" && p.ComputeFunc.Block != nil {
		cEntry = "cs_main"
	}

	var common []string
	common = append(common, utilFuncs, "")
	wgHelpers := computeWorkgroupHelpers(p)
	var helperLines, nonComputeHelpers []string
	for _, f := range p.Funcs {
		fl := w.emitHelper(f)
		helperLines = append(helperLines, fl...)
		if !wgHelpers[f.Index] {
			nonComputeHelpers = append(nonComputeHelpers, fl...)
		}
	}

	var vsBody, psBody, csBody []string
	if p.VertexFunc.Block != nil {
		vsBody = w.emitVertex(vEntry)
	}
	if p.FragmentFunc.Block != nil {
		psBody = w.emitPixel(pEntry)
	}
	if p.ComputeFunc.Block != nil {
		csBody = w.emitCompute(cEntry)
	}
	if w.storageErr != nil {
		return PipelineSource{}, w.storageErr
	}
	var varyings []string
	if p.VertexFunc.Block != nil || p.FragmentFunc.Block != nil {
		varyings = w.emitVaryingsStruct()
	}

	var header []string
	header = append(header, common...)
	for i, st := range w.valueTypes {
		if st.Main == shaderir.Array {
			header = append(header, fmt.Sprintf("typedef %s A%d[%d];", w.typeStr(st.Sub[0]), i, st.Length))
			continue
		}
		name := fmt.Sprintf("S%d", i)
		header = append(header, fmt.Sprintf("struct %s {", name))
		header = append(header, w.emitPaddedStructFields(st)...)
		header = append(header, "};", "")
		if w.needStructCtor[name] {
			params := make([]string, len(st.Sub))
			for j, m := range st.Sub {
				params[j] = w.declVar(m, fmt.Sprintf("a%d", j))
			}
			header = append(header, fmt.Sprintf("%s __make_%s(%s) {", name, name, strings.Join(params, ", ")))
			header = append(header, fmt.Sprintf("\t%s r = (%s)0;", name, name))
			for j := range st.Sub {
				header = append(header, fmt.Sprintf("\tr.M%d = a%d;", j, j))
			}
			header = append(header, "\treturn r;", "}", "")
		}
	}
	for i, b := range p.Bindings {
		reg := w.bindingReg[i]
		switch b.Kind {
		case shaderir.BindingUniformBuffer:
			header = append(header, fmt.Sprintf("cbuffer CB%d : register(b%d) {", i, reg))
			header = append(header, fmt.Sprintf("\t%s;", w.declVar(b.Type, fmt.Sprintf("B%d", i))))
			header = append(header, "};")
		case shaderir.BindingStorageBufferRead:
			if w.rawBindings[i] {
				header = append(header, fmt.Sprintf("ByteAddressBuffer B%d : register(t%d);", i, reg))
			} else {
				header = append(header, fmt.Sprintf("StructuredBuffer<%s> B%d : register(t%d);", w.typeStr(storageElement(b.Type)), i, reg))
			}
		case shaderir.BindingStorageBufferReadWrite:
			if w.rawBindings[i] {
				header = append(header, fmt.Sprintf("RWByteAddressBuffer B%d : register(u%d);", i, reg))
			} else {
				header = append(header, fmt.Sprintf("RWStructuredBuffer<%s> B%d : register(u%d);", w.typeStr(storageElement(b.Type)), i, reg))
			}
		case shaderir.BindingTexture:
			header = append(header, fmt.Sprintf("%s B%d : register(t%d);", w.typeStr(b.Type), i, reg))
		case shaderir.BindingStorageTexture:
			header = append(header, fmt.Sprintf("RWTexture2D<%s> B%d : register(u%d);", hlslStorageTexelType(b.StorageFormat), i, reg))
		case shaderir.BindingSampler:
			samp := "SamplerState"
			if b.Type.Main == shaderir.SamplerComparison {
				samp = "SamplerComparisonState"
			}
			header = append(header, fmt.Sprintf("%s B%d : register(s%d);", samp, i, reg))
		}
	}
	if w.usesNumWorkgroups {
		header = append(header, "cbuffer __NSGoComputeMeta : register(b15) {", "\tuint3 __num_workgroups;", "};")
	}
	if w.usesDim2Helper {
		header = append(header, "uint2 __dim2(Texture2D t, uint lod) { uint __w = 0u, __h = 0u, __n = 0u; t.GetDimensions(lod, __w, __h, __n); return uint2(__w, __h); }")
	}
	if w.usesDim2ArrayHelper {
		header = append(header, "uint2 __dim2Array(Texture2DArray t, uint lod) { uint __w = 0u, __h = 0u, __e = 0u, __n = 0u; t.GetDimensions(lod, __w, __h, __e, __n); return uint2(__w, __h); }")
	}
	if w.usesDimCubeHelper {
		header = append(header, "uint2 __dimCube(TextureCube t, uint lod) { uint __w = 0u, __h = 0u, __n = 0u; t.GetDimensions(lod, __w, __h, __n); return uint2(__w, __h); }")
	}
	if w.usesDim3Helper {
		header = append(header, "uint3 __dim3(Texture3D t, uint lod) { uint __w = 0u, __h = 0u, __d = 0u, __n = 0u; t.GetDimensions(lod, __w, __h, __d, __n); return uint3(__w, __h, __d); }")
	}
	if w.usesDim2MSHelper {
		header = append(header, "uint2 __dim2MS(Texture2DMS<float4> t) { uint __w = 0u, __h = 0u, __s = 0u; t.GetDimensions(__w, __h, __s); return uint2(__w, __h); }")
	}
	for _, elem := range []string{"float4", "float", "uint", "int"} {
		if w.usesDimStorage[elem] {
			header = append(header, fmt.Sprintf("uint2 __dimStorage2D_%s(RWTexture2D<%s> t) { uint __w = 0u, __h = 0u; t.GetDimensions(__w, __h); return uint2(__w, __h); }", elem, elem))
		}
	}
	for i := range p.Bindings {
		if !w.lenHelpers[i] {
			continue
		}
		if w.rawBindings[i] {
			header = append(header, fmt.Sprintf("uint __len_B%d(uint base, uint stride) { uint size; B%d.GetDimensions(size); return (max(size, base) - base) / stride; }", i, i))
		} else {
			header = append(header, fmt.Sprintf("uint __len_B%d() { uint __n = 0u, __s = 0u; B%d.GetDimensions(__n, __s); return __n; }", i, i))
		}
	}
	header = append(header, w.storageFuncs...)
	for i, pv := range p.Privates {
		header = append(header, fmt.Sprintf("static %s;", w.declVar(pv, fmt.Sprintf("P%d", i))))
	}
	header = append(header, "")
	var wgDecls []string
	for i, wt := range p.Workgroups {
		elem := wt
		var dims strings.Builder
		for elem.Main == shaderir.Array && len(elem.Sub) > 0 {
			fmt.Fprintf(&dims, "[%d]", elem.Length)
			elem = elem.Sub[0]
		}
		wgDecls = append(wgDecls, fmt.Sprintf("groupshared %s W%d%s;", w.typeStr(elem), i, dims.String()))
	}
	headerWithHelpers := append(append([]string{}, header...), varyings...)
	headerWithHelpers = append(headerWithHelpers, nonComputeHelpers...)

	hdr := strings.Join(headerWithHelpers, "\n")
	var vsSrc, psSrc, csSrc string
	if len(vsBody) > 0 {
		vsSrc = strings.TrimSpace(hdr+"\n"+strings.Join(vsBody, "\n")) + "\n"
	}
	if len(psBody) > 0 {
		psSrc = strings.TrimSpace(hdr+"\n"+strings.Join(psBody, "\n")) + "\n"
	}
	if len(csBody) > 0 {
		csHeader := append(append([]string{}, header...), wgDecls...)
		if len(wgDecls) > 0 {
			csHeader = append(csHeader, "")
		}
		csHeader = append(csHeader, varyings...)
		csHeader = append(csHeader, helperLines...)
		csHdr := strings.Join(csHeader, "\n")
		csSrc = strings.TrimSpace(csHdr+"\n"+strings.Join(csBody, "\n")) + "\n"
	}
	return PipelineSource{
		VertexSource:  vsSrc,
		PixelSource:   psSrc,
		ComputeSource: csSrc,
		VertexEntry:   vEntry,
		PixelEntry:    pEntry,
		ComputeEntry:  cEntry,
		WorkgroupSize: p.ComputeFunc.WorkgroupSize,
		Registers:     w.regs,
	}, nil
}

// emitPaddedStructFields gives HLSL structs the offsets and stride used by
// WGSL storage and uniform buffers. HLSL otherwise packs float3 at the next
// four-byte boundary, while WGSL aligns it to sixteen bytes.
func (w *pipeWriter) emitPaddedStructFields(t shaderir.Type) []string {
	var lines []string
	cursor := 0
	pad := 0
	for i, field := range t.Sub {
		offset := t.StorageStructFieldOffset(i)
		for cursor < offset {
			lines = append(lines, fmt.Sprintf("\tuint __pad%d;", pad))
			pad++
			cursor += 4
		}
		lines = append(lines, fmt.Sprintf("\t%s;", w.declVar(field, fmt.Sprintf("M%d", i))))
		cursor = offset + hlslCbufferFieldSizeBytes(field)
	}
	for cursor < t.StorageSizeBytes() {
		lines = append(lines, fmt.Sprintf("\tuint __pad%d;", pad))
		pad++
		cursor += 4
	}
	return lines
}

func hlslCbufferFieldSizeBytes(t shaderir.Type) int {
	switch t.Main {
	case shaderir.Mat2x3, shaderir.Mat3, shaderir.Mat4x3:
		// In HLSL column_major cbuffer packing, each float3 column starts on a 16-byte boundary
		// except the final column only occupies 12 bytes, leaving 4 bytes in its register.
		return t.StorageSizeBytes() - 4
	default:
		return t.StorageSizeBytes()
	}
}

type pipeWriter struct {
	p                   *shaderir.Program
	valueNames          map[string]string
	valueTypes          []shaderir.Type
	needStructCtor      map[string]bool
	bindingReg          []uint32
	regs                []RegisterBinding
	usesNumWorkgroups   bool
	usesDim2Helper      bool
	usesDim2ArrayHelper bool
	usesDimCubeHelper   bool
	usesDim3Helper      bool
	usesDim2MSHelper    bool
	usesDimStorage      map[string]bool
	lenHelpers          map[int]bool
	rawBindings         []bool
	storageHelpers      map[storageHelperKey]string
	storageFuncs        []string
	storageErr          error
}

// hasEmbeddedRuntimeArray reports whether t is a struct containing a
// runtime-sized array member (directly or nested). HLSL SM 5.0 cannot express
// such structs inside StructuredBuffer<T>/RWStructuredBuffer<T>, so those
// bindings must lower to ByteAddressBuffer/RWByteAddressBuffer.
func hasEmbeddedRuntimeArray(t shaderir.Type) bool {
	if t.Main != shaderir.Struct {
		return false
	}
	return containsRuntimeArray(t)
}

func containsRuntimeArray(t shaderir.Type) bool {
	switch t.Main {
	case shaderir.Array:
		if t.Length == 0 {
			return true
		}
		if len(t.Sub) > 0 {
			return containsRuntimeArray(t.Sub[0])
		}
	case shaderir.Struct:
		if slices.ContainsFunc(t.Sub, containsRuntimeArray) {
			return true
		}
	}
	return false
}

func storageElement(t shaderir.Type) shaderir.Type {
	if t.Main == shaderir.Array && len(t.Sub) > 0 {
		return t.Sub[0]
	}
	return t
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

func (w *pipeWriter) valueTypeName(t shaderir.Type) string {
	key := t.String()
	if n, ok := w.valueNames[key]; ok {
		return n
	}
	for _, f := range t.Sub {
		w.typeStr(f)
	}
	prefix := "S"
	if t.Main == shaderir.Array {
		prefix = "A"
	}
	n := fmt.Sprintf("%s%d", prefix, len(w.valueTypes))
	w.valueNames[key] = n
	w.valueTypes = append(w.valueTypes, t)
	return n
}

func hlslStorageTexelType(f shaderir.StorageTextureFormat) string {
	switch f {
	case shaderir.StorageFormatR32Uint:
		return "uint"
	case shaderir.StorageFormatR32Sint:
		return "int"
	case shaderir.StorageFormatR32Float:
		return "float"
	default:
		return "float4"
	}
}

func (w *pipeWriter) typeStr(t shaderir.Type) string {
	switch t.Main {
	case shaderir.Struct, shaderir.Array:
		return w.valueTypeName(t)
	case shaderir.Texture2D, shaderir.Texture, shaderir.TextureDepth2D:
		return "Texture2D"
	case shaderir.Texture3D:
		return "Texture3D"
	case shaderir.TextureCube:
		return "TextureCube"
	case shaderir.Texture2DArray:
		return "Texture2DArray"
	case shaderir.TextureMultisampled2D:
		return "Texture2DMS<float4>"
	case shaderir.Mat2x3:
		return "float3x2"
	case shaderir.Mat2x4:
		return "float4x2"
	case shaderir.Mat3x2:
		return "float2x3"
	case shaderir.Mat3x4:
		return "float4x3"
	case shaderir.Mat4x2:
		return "float2x4"
	case shaderir.Mat4x3:
		return "float3x4"
	default:
		return basicTypeString(t.Main)
	}
}

func (w *pipeWriter) declVar(t shaderir.Type, name string) string {
	return fmt.Sprintf("%s %s", w.typeStr(t), name)
}

func (w *pipeWriter) emitVaryingsStruct() []string {
	lines := []string{"struct StageOut {", "\tfloat4 position : SV_POSITION;"}
	for i, v := range w.p.Varyings {
		loc := uint32(i)
		interp := ""
		if i < len(w.p.VaryingMeta) {
			loc = w.p.VaryingMeta[i].Location
			switch w.p.VaryingMeta[i].Interpolation {
			case shaderir.InterpFlat:
				interp = "nointerpolation "
			case shaderir.InterpLinear:
				interp = "noperspective "
			}
		}
		lines = append(lines, fmt.Sprintf("\t%s%s : TEXCOORD%d;", interp, w.declVar(v, fmt.Sprintf("v%d", i)), loc))
	}
	lines = append(lines, "};", "")
	return lines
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

func (w *pipeWriter) emitVertex(entry string) []string {
	var lines []string
	lines = append(lines, "struct VertexIn {")
	for i, a := range w.p.Attributes {
		loc := uint32(i)
		if i < len(w.p.AttributeMeta) {
			loc = w.p.AttributeMeta[i].Location
		}
		lines = append(lines, fmt.Sprintf("\t%s : TEXCOORD%d;", w.declVar(a, fmt.Sprintf("a%d", i)), loc))
	}
	lines = append(lines, "\tuint __vertex_id : SV_VertexID;", "\tuint __instance_id : SV_InstanceID;", "};", "")
	lines = append(lines, fmt.Sprintf("StageOut %s(VertexIn __in) {", entry))
	lines = append(lines, "\tStageOut __out = (StageOut)0;")
	lines = append(lines, w.emitBlock(w.p.VertexFunc.Block, w.p.VertexFunc.Block, 1, "vertex", nil)...)
	lines = append(lines, "\treturn __out;", "}", "")
	return lines
}

func (w *pipeWriter) emitPixel(entry string) []string {
	var lines []string
	if w.p.FragmentVoid {
		lines = append(lines, fmt.Sprintf("void %s(StageOut __in, bool __front_facing : SV_IsFrontFace) {", entry))
		lines = append(lines, w.emitBlock(w.p.FragmentFunc.Block, w.p.FragmentFunc.Block, 1, "fragment", nil)...)
		lines = append(lines, "}", "")
		return lines
	}
	if len(w.p.FragmentOutputs) > 0 {
		lines = append(lines, "struct FragOut {")
		for i, ot := range w.p.FragmentOutputs {
			loc := uint32(i)
			if i < len(w.p.FragmentOutputMeta) {
				loc = w.p.FragmentOutputMeta[i].Location
			}
			lines = append(lines, fmt.Sprintf("\t%s : SV_TARGET%d;", w.declVar(ot, fmt.Sprintf("c%d", i)), loc))
		}
		lines = append(lines, "};", "")
		lines = append(lines, fmt.Sprintf("FragOut %s(StageOut __in, bool __front_facing : SV_IsFrontFace) {", entry))
		lines = append(lines, "\tFragOut __fout = (FragOut)0;")
		lines = append(lines, w.emitBlock(w.p.FragmentFunc.Block, w.p.FragmentFunc.Block, 1, "fragment", nil)...)
		lines = append(lines, "\treturn __fout;", "}", "")
		return lines
	}
	lines = append(lines, fmt.Sprintf("float4 %s(StageOut __in, bool __front_facing : SV_IsFrontFace) : SV_TARGET {", entry))
	lines = append(lines, w.emitBlock(w.p.FragmentFunc.Block, w.p.FragmentFunc.Block, 1, "fragment", nil)...)
	lines = append(lines, "}", "")
	return lines
}

func (w *pipeWriter) emitCompute(entry string) []string {
	ws := w.p.ComputeFunc.WorkgroupSize
	if ws[0] == 0 {
		ws[0] = 1
	}
	if ws[1] == 0 {
		ws[1] = 1
	}
	if ws[2] == 0 {
		ws[2] = 1
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("[numthreads(%d, %d, %d)]", ws[0], ws[1], ws[2]))
	lines = append(lines, fmt.Sprintf("void %s(uint3 __global_invocation_id : SV_DispatchThreadID, uint3 __local_invocation_id : SV_GroupThreadID, uint3 __workgroup_id : SV_GroupID, uint __local_invocation_index : SV_GroupIndex) {", entry))
	lines = append(lines, w.emitBlock(w.p.ComputeFunc.Block, w.p.ComputeFunc.Block, 1, "compute", nil)...)
	lines = append(lines, "}", "")
	return lines
}

func (w *pipeWriter) localName(stage string, idx int) string {
	switch stage {
	case "vertex":
		na := len(w.p.Attributes)
		nv := len(w.p.Varyings)
		switch {
		case idx < na:
			return fmt.Sprintf("__in.a%d", idx)
		case idx == na:
			return "__out.position"
		case idx < na+nv+1:
			return fmt.Sprintf("__out.v%d", idx-na-1)
		}
	case "fragment":
		nv := len(w.p.Varyings)
		no := len(w.p.FragmentOutputs)
		switch {
		case idx == 0:
			return "__in.position"
		case idx < nv+1:
			return fmt.Sprintf("__in.v%d", idx-1)
		case idx < nv+1+no:
			return fmt.Sprintf("__fout.c%d", idx-nv-1)
		}
	}
	return fmt.Sprintf("l%d", idx)
}

type blockEnv struct {
	w     *pipeWriter
	top   *shaderir.Block
	b     *shaderir.Block
	stage string
	fn    *shaderir.Func
}

func (e *blockEnv) LocalType(idx int) shaderir.Type {
	p := e.w.p
	switch e.stage {
	case "vertex":
		na := len(p.Attributes)
		nv := len(p.Varyings)
		switch {
		case idx < na:
			return p.Attributes[idx]
		case idx == na:
			return shaderir.Type{Main: shaderir.Vec4}
		case idx < na+nv+1:
			return p.Varyings[idx-na-1]
		}
	case "fragment":
		nv := len(p.Varyings)
		no := len(p.FragmentOutputs)
		switch {
		case idx == 0:
			return shaderir.Type{Main: shaderir.Vec4}
		case idx < nv+1:
			return p.Varyings[idx-1]
		case idx < nv+1+no:
			return p.FragmentOutputs[idx-nv-1]
		}
	case "helper":
		if e.fn != nil {
			ni := len(e.fn.InParams)
			no := len(e.fn.OutParams)
			if idx < ni {
				return e.fn.InParams[idx]
			}
			if idx < ni+no {
				return e.fn.OutParams[idx-ni]
			}
		}
	}
	if t, ok := findBlockLocalType(e.top, e.b, idx); ok {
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

func (e *blockEnv) UniformType(idx int) shaderir.Type {
	if idx >= 0 && idx < len(e.w.p.Uniforms) {
		return e.w.p.Uniforms[idx]
	}
	return shaderir.Type{}
}

func (e *blockEnv) PrivateType(idx int) shaderir.Type {
	if idx >= 0 && idx < len(e.w.p.Privates) {
		return e.w.p.Privates[idx]
	}
	return shaderir.Type{}
}

func (e *blockEnv) FuncReturn(idx int) shaderir.Type {
	for _, f := range e.w.p.Funcs {
		if f.Index == idx {
			return f.Return
		}
	}
	return shaderir.Type{}
}

func (e *blockEnv) BindingType(idx int) shaderir.Type {
	if idx >= 0 && idx < len(e.w.p.Bindings) {
		return e.w.p.Bindings[idx].Type
	}
	return shaderir.Type{}
}

func (e *blockEnv) WorkgroupType(idx int) shaderir.Type {
	if idx >= 0 && idx < len(e.w.p.Workgroups) {
		return e.w.p.Workgroups[idx]
	}
	return shaderir.Type{}
}

func (w *pipeWriter) emitZeroAssign(indent, target string, t shaderir.Type, depth int) []string {
	switch t.Main {
	case shaderir.None:
		return nil
	case shaderir.Array:
		if len(t.Sub) == 0 || t.Length == 0 {
			return nil
		}
		if t.Length > 16 {
			idxVar := fmt.Sprintf("__i%d", depth)
			lines := []string{fmt.Sprintf("%sfor (uint %s = 0u; %s < %du; ++%s) {", indent, idxVar, idxVar, t.Length, idxVar)}
			lines = append(lines, w.emitZeroAssign(indent+"\t", fmt.Sprintf("%s[%s]", target, idxVar), t.Sub[0], depth+1)...)
			lines = append(lines, indent+"}")
			return lines
		}
		var lines []string
		for i := range t.Length {
			lines = append(lines, w.emitZeroAssign(indent, fmt.Sprintf("%s[%d]", target, i), t.Sub[0], depth+1)...)
		}
		return lines
	default:
		return []string{fmt.Sprintf("%s%s = (%s)0;", indent, target, w.typeStr(t))}
	}
}

func (w *pipeWriter) emitMatrixAssign(indent string, lhs, rhs shaderir.Expr, env *blockEnv) ([]string, bool) {
	// m[col] = vec
	if lhs.Type == shaderir.Index && len(lhs.Exprs) >= 2 {
		if matT := shaderir.TypeOf(&lhs.Exprs[0], env); matT.IsMatrix() {
			rows := matT.MatrixRows()
			matExpr := w.emitExpr(lhs.Exprs[0], env)
			colExpr := w.emitExpr(lhs.Exprs[1], env)
			rhsExpr := w.emitExpr(rhs, env)
			lines := []string{
				indent + "{",
				fmt.Sprintf("%s\tfloat%d __col = %s;", indent, rows, rhsExpr),
			}
			colIdx := colExpr
			if lhs.Exprs[1].Type != shaderir.NumberExpr {
				lines = append(lines, fmt.Sprintf("%s\tuint __ci = uint(%s);", indent, colExpr))
				colIdx = "__ci"
			}
			const comps = "xyzw"
			for r := range rows {
				lines = append(lines, fmt.Sprintf("%s\t(%s)[%d][%s] = __col.%c;", indent, matExpr, r, colIdx, comps[r]))
			}
			lines = append(lines, indent+"}")
			return lines, true
		}
		// m[col][row] = scalar
		if base := lhs.Exprs[0]; base.Type == shaderir.Index && len(base.Exprs) >= 2 {
			if shaderir.TypeOf(&base.Exprs[0], env).IsMatrix() {
				return []string{fmt.Sprintf("%s(%s)[%s][%s] = %s;", indent, w.emitExpr(base.Exprs[0], env), w.emitExpr(lhs.Exprs[1], env), w.emitExpr(base.Exprs[1], env), w.emitExpr(rhs, env))}, true
			}
		}
	}
	// m[col].x = scalar
	if lhs.Type == shaderir.FieldSelector && len(lhs.Exprs) >= 2 && lhs.Exprs[1].Type == shaderir.SwizzlingExpr && len(lhs.Exprs[1].Swizzling) == 1 {
		if base := lhs.Exprs[0]; base.Type == shaderir.Index && len(base.Exprs) >= 2 {
			if shaderir.TypeOf(&base.Exprs[0], env).IsMatrix() {
				row := strings.IndexByte("xyzw", lhs.Exprs[1].Swizzling[0])
				if row >= 0 {
					return []string{fmt.Sprintf("%s(%s)[%d][%s] = %s;", indent, w.emitExpr(base.Exprs[0], env), row, w.emitExpr(base.Exprs[1], env), w.emitExpr(rhs, env))}, true
				}
			}
		}
	}
	return nil, false
}

func (w *pipeWriter) emitBlock(top, b *shaderir.Block, level int, stage string, fn *shaderir.Func) []string {
	if b == nil {
		return nil
	}
	env := &blockEnv{w: w, top: top, b: b, stage: stage, fn: fn}
	indent := strings.Repeat("\t", level)
	var lines []string
	for i, lt := range b.LocalVars {
		if lt.Main != shaderir.None {
			name := fmt.Sprintf("l%d", b.LocalVarIndexOffset+i)
			if lt.Main == shaderir.Array {
				lines = append(lines, fmt.Sprintf("%s%s;", indent, w.declVar(lt, name)))
				lines = append(lines, w.emitZeroAssign(indent, name, lt, 0)...)
			} else {
				lines = append(lines, fmt.Sprintf("%s%s = (%s)0;", indent, w.declVar(lt, name), w.typeStr(lt)))
			}
		}
	}
	for _, s := range b.Stmts {
		switch s.Type {
		case shaderir.ExprStmt:
			if s.Exprs[0].Type == shaderir.Call && len(s.Exprs[0].Exprs) > 0 && isAtomicBuiltin(s.Exprs[0].Exprs[0].BuiltinFunc) {
				lines = append(lines, w.emitAtomicStmt(indent, "", s.Exprs[0], env)...)
				break
			}
			lines = append(lines, fmt.Sprintf("%s%s;", indent, w.emitExpr(s.Exprs[0], env)))
		case shaderir.BlockStmt:
			lines = append(lines, indent+"{")
			lines = append(lines, w.emitBlock(top, s.Blocks[0], level+1, stage, fn)...)
			lines = append(lines, indent+"}")
		case shaderir.Assign:
			if s.Exprs[1].Type == shaderir.Call && len(s.Exprs[1].Exprs) > 0 && isAtomicBuiltin(s.Exprs[1].Exprs[0].BuiltinFunc) {
				if w.isRawStorageLHS(s.Exprs[0], env) {
					lines = append(lines, w.emitAtomicToRawStorage(indent, s.Exprs[0], s.Exprs[1], env)...)
					break
				}
				lines = append(lines, w.emitAtomicStmt(indent, w.emitExpr(s.Exprs[0], env), s.Exprs[1], env)...)
				break
			}
			if storeLines, ok := w.emitStorageAssign(indent, s.Exprs[0], s.Exprs[1], env); ok {
				lines = append(lines, storeLines...)
				break
			}
			if matLines, ok := w.emitMatrixAssign(indent, s.Exprs[0], s.Exprs[1], env); ok {
				lines = append(lines, matLines...)
				break
			}
			lines = append(lines, fmt.Sprintf("%s%s = %s;", indent, w.emitExpr(s.Exprs[0], env), w.emitExpr(s.Exprs[1], env)))
		case shaderir.Init:
			if t := env.LocalType(s.InitIndex); t.Main != shaderir.None {
				lines = append(lines, w.emitZeroAssign(indent, w.localName(stage, s.InitIndex), t, 0)...)
			}
		case shaderir.If:
			lines = append(lines, fmt.Sprintf("%sif (%s) {", indent, w.emitExpr(s.Exprs[0], env)))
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
				initStr = w.emitExpr(s.Exprs[0], env)
				endStr = w.emitExpr(s.Exprs[1], env)
			} else {
				initStr = hlslConstLit(s.ForInit, s.ForVarType.Main == shaderir.Uint)
				endStr = hlslConstLit(s.ForEnd, s.ForVarType.Main == shaderir.Uint)
			}
			deltaStr := hlslConstLit(s.ForDelta, s.ForVarType.Main == shaderir.Uint)
			lines = append(lines, fmt.Sprintf("%sfor (%s = %s; %s %s %s; %s += %s) {",
				indent, w.declVar(s.ForVarType, v), initStr, v, opString(s.ForOp), endStr, v, deltaStr))
			lines = append(lines, w.emitBlock(top, s.Blocks[0], level+1, stage, fn)...)
			lines = append(lines, indent+"}")
		case shaderir.Continue:
			lines = append(lines, indent+"continue;")
		case shaderir.Break:
			lines = append(lines, indent+"break;")
		case shaderir.Return:
			if stage == "vertex" {
				lines = append(lines, indent+"return __out;")
			} else if stage == "fragment" && len(w.p.FragmentOutputs) > 0 {
				lines = append(lines, indent+"return __fout;")
			} else if len(s.Exprs) == 0 {
				lines = append(lines, indent+"return;")
			} else {
				lines = append(lines, fmt.Sprintf("%sreturn %s;", indent, w.emitExpr(s.Exprs[0], env)))
			}
		case shaderir.Discard:
			lines = append(lines, indent+"discard;")
			if stage == "fragment" {
				switch {
				case w.p.FragmentVoid:
					lines = append(lines, indent+"return;")
				case len(w.p.FragmentOutputs) > 0:
					lines = append(lines, indent+"return (FragOut)0;")
				default:
					lines = append(lines, indent+"return (float4)0;")
				}
			}
		}
	}
	return lines
}

func (w *pipeWriter) emitExpr(e shaderir.Expr, env *blockEnv) string {
	if ref, ok := w.storageRef(e, env); ok {
		return w.storageLoad(ref)
	}
	switch e.Type {
	case shaderir.NumberExpr:
		return hlslConstLit(e.Const, e.Unsigned)
	case shaderir.LocalVariable:
		return w.localName(env.stage, e.Index)
	case shaderir.BindingVariable:
		if e.Index >= 0 && e.Index < len(w.p.Bindings) {
			b := w.p.Bindings[e.Index]
			if (b.Kind == shaderir.BindingStorageBufferRead || b.Kind == shaderir.BindingStorageBufferReadWrite) && b.Type.Main != shaderir.Array && b.Type.Main != shaderir.None {
				return fmt.Sprintf("B%d[0]", e.Index)
			}
		}
		return fmt.Sprintf("B%d", e.Index)
	case shaderir.PrivateVariable:
		return fmt.Sprintf("P%d", e.Index)
	case shaderir.WorkgroupVariable:
		return fmt.Sprintf("W%d", e.Index)
	case shaderir.BuiltinInput:
		switch shaderir.StageBuiltin(e.Index) {
		case shaderir.BuiltinVertexIndex:
			return "__in.__vertex_id"
		case shaderir.BuiltinInstanceIndex:
			return "__in.__instance_id"
		case shaderir.BuiltinFrontFacing:
			return "__front_facing"
		case shaderir.BuiltinPosition:
			return "__in.position"
		case shaderir.BuiltinGlobalInvocationID:
			return "__global_invocation_id"
		case shaderir.BuiltinLocalInvocationID:
			return "__local_invocation_id"
		case shaderir.BuiltinWorkgroupID:
			return "__workgroup_id"
		case shaderir.BuiltinNumWorkgroups:
			w.usesNumWorkgroups = true
			return "__num_workgroups"
		case shaderir.BuiltinLocalInvocationIndex:
			return "__local_invocation_index"
		}
	case shaderir.StructConstruct:
		name := w.typeStr(*e.StructType)
		if len(e.Exprs) == 0 {
			return fmt.Sprintf("(%s)0", name)
		}
		w.needStructCtor[name] = true
		args := make([]string, len(e.Exprs))
		for i, a := range e.Exprs {
			args[i] = w.emitExpr(a, env)
		}
		return fmt.Sprintf("__make_%s(%s)", name, strings.Join(args, ", "))
	case shaderir.Unary:
		return fmt.Sprintf("(%s%s)", opString(e.Op), w.emitExpr(e.Exprs[0], env))
	case shaderir.Binary:
		switch e.Op {
		case shaderir.MatrixMul:
			// HLSL uses mul(lhs, rhs) for column-major cbuffer matrix * vector / matrix multiplication.
			return fmt.Sprintf("mul(%s, %s)", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env))
		case shaderir.VectorEqualOp:
			return fmt.Sprintf("all((%s) == (%s))", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env))
		case shaderir.VectorNotEqualOp:
			return fmt.Sprintf("!all((%s) == (%s))", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env))
		case shaderir.AndNot:
			return fmt.Sprintf("((%s) & ~(%s))", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env))
		}
		return fmt.Sprintf("(%s %s %s)", w.emitExpr(e.Exprs[0], env), opString(e.Op), w.emitExpr(e.Exprs[1], env))
	case shaderir.Selection:
		return fmt.Sprintf("((%s) ? (%s) : (%s))", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env), w.emitExpr(e.Exprs[2], env))
	case shaderir.FieldSelector:
		base := w.emitExpr(e.Exprs[0], env)
		switch m := e.Exprs[1]; m.Type {
		case shaderir.SwizzlingExpr:
			return fmt.Sprintf("(%s).%s", base, m.Swizzling)
		case shaderir.StructMember:
			return fmt.Sprintf("(%s).M%d", base, m.Index)
		}
	case shaderir.Index:
		if shaderir.TypeOf(&e.Exprs[0], env).IsMatrix() {
			// HLSL matrix subscripting indexes rows; transpose maps WGSL column index to HLSL row index.
			return fmt.Sprintf("transpose(%s)[%s]", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env))
		}
		return fmt.Sprintf("(%s)[%s]", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env))
	case shaderir.Call:
		callee := e.Exprs[0]
		if callee.BuiltinFunc == shaderir.ArrayLength && len(e.Exprs) > 1 {
			array := e.Exprs[1]
			if ref, ok := w.storageRef(array, env); ok && ref.typ.Main == shaderir.Array && len(ref.typ.Sub) > 0 {
				w.lenHelpers[ref.binding] = true
				return fmt.Sprintf("__len_B%d(%s, %du)", ref.binding, ref.address(), ref.typ.Sub[0].StorageStride())
			}
			if array.Type == shaderir.BindingVariable {
				w.lenHelpers[array.Index] = true
				return fmt.Sprintf("__len_B%d()", array.Index)
			}
			return "0u"
		}
		args := make([]string, len(e.Exprs)-1)
		for i, a := range e.Exprs[1:] {
			args[i] = w.emitExpr(a, env)
		}
		if callee.Type == shaderir.FunctionExpr {
			return fmt.Sprintf("F%d(%s)", callee.Index, strings.Join(args, ", "))
		}
		var texKind shaderir.BasicType
		if len(e.Exprs) > 1 {
			texKind = w.texType(e.Exprs[1])
		}
		switch callee.BuiltinFunc {
		case shaderir.TextureSample:
			texIdx := e.Exprs[1].Index
			suffix := ""
			if texIdx >= 0 && texIdx < len(w.p.Bindings) && w.p.Bindings[texIdx].Type.Main == shaderir.TextureDepth2D {
				suffix = ".x"
			}
			if texKind == shaderir.Texture2DArray && len(args) >= 4 {
				return fmt.Sprintf("%s.Sample(%s, float3(%s, float(%s)))", args[0], args[1], args[2], args[3])
			}
			return fmt.Sprintf("%s.Sample(%s, %s)%s", args[0], args[1], strings.Join(args[2:], ", "), suffix)
		case shaderir.TextureSampleLevel:
			texIdx := e.Exprs[1].Index
			suffix := ""
			if texIdx >= 0 && texIdx < len(w.p.Bindings) && w.p.Bindings[texIdx].Type.Main == shaderir.TextureDepth2D {
				suffix = ".x"
			}
			if texKind == shaderir.Texture2DArray && len(args) >= 5 {
				return fmt.Sprintf("%s.SampleLevel(%s, float3(%s, float(%s)), %s)", args[0], args[1], args[2], args[3], args[4])
			}
			if len(args) >= 5 {
				return fmt.Sprintf("%s.SampleLevel(%s, %s, %s, %s)%s", args[0], args[1], args[2], args[3], args[4], suffix)
			}
			return fmt.Sprintf("%s.SampleLevel(%s, %s, %s)%s", args[0], args[1], args[2], args[3], suffix)
		case shaderir.TextureSampleBias:
			if texKind == shaderir.Texture2DArray && len(args) >= 5 {
				return fmt.Sprintf("%s.SampleBias(%s, float3(%s, float(%s)), %s)", args[0], args[1], args[2], args[3], args[4])
			}
			return fmt.Sprintf("%s.SampleBias(%s, %s)", args[0], args[1], strings.Join(args[2:], ", "))
		case shaderir.TextureSampleGrad:
			if texKind == shaderir.Texture2DArray && len(args) >= 6 {
				return fmt.Sprintf("%s.SampleGrad(%s, float3(%s, float(%s)), %s, %s)", args[0], args[1], args[2], args[3], args[4], args[5])
			}
			return fmt.Sprintf("%s.SampleGrad(%s, %s)", args[0], args[1], strings.Join(args[2:], ", "))
		case shaderir.TextureSampleCompare:
			if len(args) >= 5 {
				return fmt.Sprintf("%s.SampleCmp(%s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4])
			}
			return fmt.Sprintf("%s.SampleCmp(%s, %s, %s)", args[0], args[1], args[2], args[3])
		case shaderir.TextureSampleCompareLevel:
			if len(args) >= 5 {
				return fmt.Sprintf("%s.SampleCmpLevelZero(%s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4])
			}
			return fmt.Sprintf("%s.SampleCmpLevelZero(%s, %s, %s)", args[0], args[1], args[2], args[3])
		case shaderir.TextureLoad:
			if e.Exprs[1].Type == shaderir.BindingVariable && e.Exprs[1].Index >= 0 && e.Exprs[1].Index < len(w.p.Bindings) && w.p.Bindings[e.Exprs[1].Index].Kind == shaderir.BindingStorageTexture {
				switch w.p.Bindings[e.Exprs[1].Index].StorageFormat {
				case shaderir.StorageFormatR32Uint:
					return fmt.Sprintf("uint4(%s[%s], 0u, 0u, 1u)", args[0], args[1])
				case shaderir.StorageFormatR32Sint:
					return fmt.Sprintf("int4(%s[%s], 0, 0, 1)", args[0], args[1])
				case shaderir.StorageFormatR32Float:
					return fmt.Sprintf("float4(%s[%s], 0.0, 0.0, 1.0)", args[0], args[1])
				default:
					return fmt.Sprintf("%s[%s]", args[0], args[1])
				}
			}
			if texKind == shaderir.Texture2DArray && len(args) >= 4 {
				return fmt.Sprintf("%s.Load(int4(%s, int(%s), int(%s)))", args[0], args[1], args[2], args[3])
			}
			if texKind == shaderir.Texture3D && len(args) >= 3 {
				return fmt.Sprintf("%s.Load(int4(%s, int(%s)))", args[0], args[1], args[2])
			}
			texIdx := e.Exprs[1].Index
			if texIdx >= 0 && texIdx < len(w.p.Bindings) && w.p.Bindings[texIdx].Type.Main == shaderir.TextureDepth2D {
				return fmt.Sprintf("%s.Load(int3(%s, %s)).x", args[0], args[1], args[2])
			}
			return fmt.Sprintf("%s.Load(int3(%s, %s))", args[0], args[1], args[2])
		case shaderir.TextureDimensions:
			if e.Exprs[1].Type == shaderir.BindingVariable && e.Exprs[1].Index >= 0 && e.Exprs[1].Index < len(w.p.Bindings) && w.p.Bindings[e.Exprs[1].Index].Kind == shaderir.BindingStorageTexture {
				elem := hlslStorageTexelType(w.p.Bindings[e.Exprs[1].Index].StorageFormat)
				w.usesDimStorage[elem] = true
				return fmt.Sprintf("__dimStorage2D_%s(%s)", elem, args[0])
			}
			lod := "0u"
			if len(args) >= 2 {
				lod = fmt.Sprintf("uint(%s)", args[1])
			}
			switch texKind {
			case shaderir.Texture3D:
				w.usesDim3Helper = true
				return fmt.Sprintf("__dim3(%s, %s)", args[0], lod)
			case shaderir.Texture2DArray:
				w.usesDim2ArrayHelper = true
				return fmt.Sprintf("__dim2Array(%s, %s)", args[0], lod)
			case shaderir.TextureCube:
				w.usesDimCubeHelper = true
				return fmt.Sprintf("__dimCube(%s, %s)", args[0], lod)
			case shaderir.TextureMultisampled2D:
				w.usesDim2MSHelper = true
				return fmt.Sprintf("__dim2MS(%s)", args[0])
			default:
				w.usesDim2Helper = true
				return fmt.Sprintf("__dim2(%s, %s)", args[0], lod)
			}
		case shaderir.TextureStore:
			if e.Exprs[1].Type == shaderir.BindingVariable && e.Exprs[1].Index >= 0 && e.Exprs[1].Index < len(w.p.Bindings) {
				switch w.p.Bindings[e.Exprs[1].Index].StorageFormat {
				case shaderir.StorageFormatR32Uint, shaderir.StorageFormatR32Sint, shaderir.StorageFormatR32Float:
					return fmt.Sprintf("%s[%s] = (%s).x", args[0], args[1], args[2])
				}
			}
			return fmt.Sprintf("%s[%s] = %s", args[0], args[1], args[2])
		case shaderir.WorkgroupBarrier:
			return "GroupMemoryBarrierWithGroupSync()"
		case shaderir.StorageBarrier:
			return "DeviceMemoryBarrierWithGroupSync()"
		case shaderir.Atan2:
			return fmt.Sprintf("atan2(%s)", strings.Join(args, ", "))
		case shaderir.Vec2F, shaderir.Vec3F, shaderir.Vec4F,
			shaderir.IVec2F, shaderir.IVec3F, shaderir.IVec4F,
			shaderir.UVec2F, shaderir.UVec3F, shaderir.UVec4F:
			var cc compileContext
			fn := cc.builtinFuncString(callee.BuiltinFunc)
			if len(args) == 1 {
				// HLSL SM 5.0 rejects single-argument vector constructors like float3(x); use a cast.
				return fmt.Sprintf("(%s)(%s)", fn, args[0])
			}
			return fmt.Sprintf("%s(%s)", fn, strings.Join(args, ", "))
		case shaderir.Mat2F:
			if len(args) == 1 {
				return fmt.Sprintf("float2x2FromScalar(%s)", args[0])
			}
			// WGSL constructs matrices column-by-column whereas HLSL floatRxC(...) takes rows.
			return fmt.Sprintf("transpose(float2x2(%s))", strings.Join(args, ", "))
		case shaderir.Mat3F:
			if len(args) == 1 {
				return fmt.Sprintf("float3x3FromScalar(%s)", args[0])
			}
			return fmt.Sprintf("transpose(float3x3(%s))", strings.Join(args, ", "))
		case shaderir.Mat4F:
			if len(args) == 1 {
				return fmt.Sprintf("float4x4FromScalar(%s)", args[0])
			}
			return fmt.Sprintf("transpose(float4x4(%s))", strings.Join(args, ", "))
		case shaderir.Mat2x3F:
			return fmt.Sprintf("transpose(float2x3(%s))", strings.Join(args, ", "))
		case shaderir.Mat2x4F:
			return fmt.Sprintf("transpose(float2x4(%s))", strings.Join(args, ", "))
		case shaderir.Mat3x2F:
			return fmt.Sprintf("transpose(float3x2(%s))", strings.Join(args, ", "))
		case shaderir.Mat3x4F:
			return fmt.Sprintf("transpose(float3x4(%s))", strings.Join(args, ", "))
		case shaderir.Mat4x2F:
			return fmt.Sprintf("transpose(float4x2(%s))", strings.Join(args, ", "))
		case shaderir.Mat4x3F:
			return fmt.Sprintf("transpose(float4x3(%s))", strings.Join(args, ", "))
		case shaderir.Min, shaderir.Max:
			var cc compileContext
			fn := cc.builtinFuncString(callee.BuiltinFunc)
			res := args[0]
			for i := 1; i < len(args); i++ {
				res = fmt.Sprintf("%s(%s, %s)", fn, res, args[i])
			}
			return res
		default:
			var cc compileContext
			return fmt.Sprintf("%s(%s)", cc.builtinFuncString(callee.BuiltinFunc), strings.Join(args, ", "))
		}
	}
	return "0"
}

func isAtomicBuiltin(f shaderir.BuiltinFunc) bool {
	switch f {
	case shaderir.AtomicLoad, shaderir.AtomicStore, shaderir.AtomicAdd, shaderir.AtomicSub,
		shaderir.AtomicMax, shaderir.AtomicMin, shaderir.AtomicAnd, shaderir.AtomicOr,
		shaderir.AtomicXor, shaderir.AtomicExchange, shaderir.AtomicCompareExchangeWeak:
		return true
	}
	return false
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

func (w *pipeWriter) emitAtomicToRawStorage(indent string, lhsExpr, call shaderir.Expr, env *blockEnv) []string {
	unsigned := w.isAtomicUint(call)
	var decl string
	if call.Exprs[0].BuiltinFunc == shaderir.AtomicCompareExchangeWeak {
		scalar := shaderir.Int
		if unsigned {
			scalar = shaderir.Uint
		}
		resName := w.typeStr(shaderir.AtomicCompareExchangeResultType(scalar))
		decl = fmt.Sprintf("%s __ares = (%s)0;", resName, resName)
	} else if unsigned {
		decl = "uint __ares = 0u;"
	} else {
		decl = "int __ares = 0;"
	}
	lines := []string{indent + "{", indent + "\t" + decl}
	lines = append(lines, w.emitAtomicStmt(indent+"\t", "__ares", call, env)...)
	storeLines, _ := w.emitStorageAssignExpr(indent+"\t", lhsExpr, "__ares", env)
	lines = append(lines, storeLines...)
	lines = append(lines, indent+"}")
	return lines
}

func (w *pipeWriter) emitAtomicStmt(indent, lhs string, call shaderir.Expr, env *blockEnv) []string {
	if ref, ok := w.storageRef(call.Exprs[1], env); ok {
		return w.emitRawAtomicStmt(indent, lhs, ref, call, env)
	}
	fn := call.Exprs[0].BuiltinFunc
	dst := w.emitExpr(call.Exprs[1], env)
	unsigned := w.isAtomicUint(call)
	scalarStr, zeroLit := "int", "0"
	if unsigned {
		scalarStr, zeroLit = "uint", "0u"
	}
	emitInterlocked := func(intrinsic, val string) []string {
		if lhs != "" {
			return []string{fmt.Sprintf("%s%s(%s, %s, %s);", indent, intrinsic, dst, val, lhs)}
		}
		return []string{fmt.Sprintf("%s%s(%s, %s);", indent, intrinsic, dst, val)}
	}
	switch fn {
	case shaderir.AtomicLoad:
		if lhs != "" {
			return []string{fmt.Sprintf("%sInterlockedAdd(%s, %s, %s);", indent, dst, zeroLit, lhs)}
		}
		return []string{
			indent + "{",
			fmt.Sprintf("%s\t%s __orig = %s;", indent, scalarStr, zeroLit),
			fmt.Sprintf("%s\tInterlockedAdd(%s, %s, __orig);", indent, dst, zeroLit),
			indent + "}",
		}
	case shaderir.AtomicStore:
		val := w.emitExpr(call.Exprs[2], env)
		return []string{
			indent + "{",
			fmt.Sprintf("%s\t%s __orig = %s;", indent, scalarStr, zeroLit),
			fmt.Sprintf("%s\tInterlockedExchange(%s, %s, __orig);", indent, dst, val),
			indent + "}",
		}
	case shaderir.AtomicAdd:
		return emitInterlocked("InterlockedAdd", w.emitExpr(call.Exprs[2], env))
	case shaderir.AtomicSub:
		val := w.emitExpr(call.Exprs[2], env)
		neg := fmt.Sprintf("-(%s)", val)
		if unsigned {
			neg = fmt.Sprintf("(0u - (%s))", val)
		}
		return emitInterlocked("InterlockedAdd", neg)
	case shaderir.AtomicMax:
		return emitInterlocked("InterlockedMax", w.emitExpr(call.Exprs[2], env))
	case shaderir.AtomicMin:
		return emitInterlocked("InterlockedMin", w.emitExpr(call.Exprs[2], env))
	case shaderir.AtomicAnd:
		return emitInterlocked("InterlockedAnd", w.emitExpr(call.Exprs[2], env))
	case shaderir.AtomicOr:
		return emitInterlocked("InterlockedOr", w.emitExpr(call.Exprs[2], env))
	case shaderir.AtomicXor:
		return emitInterlocked("InterlockedXor", w.emitExpr(call.Exprs[2], env))
	case shaderir.AtomicExchange:
		val := w.emitExpr(call.Exprs[2], env)
		if lhs != "" {
			return []string{fmt.Sprintf("%sInterlockedExchange(%s, %s, %s);", indent, dst, val, lhs)}
		}
		return []string{
			indent + "{",
			fmt.Sprintf("%s\t%s __orig = %s;", indent, scalarStr, zeroLit),
			fmt.Sprintf("%s\tInterlockedExchange(%s, %s, __orig);", indent, dst, val),
			indent + "}",
		}
	case shaderir.AtomicCompareExchangeWeak:
		cmp := w.emitExpr(call.Exprs[2], env)
		val := w.emitExpr(call.Exprs[3], env)
		if lhs == "" {
			return []string{
				indent + "{",
				fmt.Sprintf("%s\t%s __orig = %s;", indent, scalarStr, zeroLit),
				fmt.Sprintf("%s\tInterlockedCompareExchange(%s, %s, %s, __orig);", indent, dst, cmp, val),
				indent + "}",
			}
		}
		scalar := shaderir.Int
		if unsigned {
			scalar = shaderir.Uint
		}
		resName := w.typeStr(shaderir.AtomicCompareExchangeResultType(scalar))
		w.needStructCtor[resName] = true
		return []string{
			indent + "{",
			fmt.Sprintf("%s\t%s __cmp = %s;", indent, scalarStr, cmp),
			fmt.Sprintf("%s\t%s __orig = %s;", indent, scalarStr, zeroLit),
			fmt.Sprintf("%s\tInterlockedCompareExchange(%s, __cmp, %s, __orig);", indent, dst, val),
			fmt.Sprintf("%s\t%s = __make_%s(__orig, __orig == __cmp);", indent, lhs, resName),
			indent + "}",
		}
	}
	return nil
}

func (w *pipeWriter) emitRawAtomicStmt(indent, lhs string, ref storageRef, call shaderir.Expr, env *blockEnv) []string {
	fn := call.Exprs[0].BuiltinFunc
	buf := fmt.Sprintf("B%d", ref.binding)
	addr := ref.address()
	unsigned := w.isAtomicUint(call)
	toUint := func(expr string) string {
		if unsigned {
			return expr
		}
		return fmt.Sprintf("asuint(%s)", expr)
	}
	fromUint := func(expr string) string {
		if unsigned {
			return expr
		}
		return fmt.Sprintf("asint(%s)", expr)
	}
	emitMethod := func(method, uval string) []string {
		if lhs == "" {
			return []string{fmt.Sprintf("%s%s.%s(%s, %s);", indent, buf, method, addr, uval)}
		}
		if unsigned {
			return []string{fmt.Sprintf("%s%s.%s(%s, %s, %s);", indent, buf, method, addr, uval, lhs)}
		}
		return []string{
			indent + "{",
			fmt.Sprintf("%s\tuint __orig = 0u;", indent),
			fmt.Sprintf("%s\t%s.%s(%s, %s, __orig);", indent, buf, method, addr, uval),
			fmt.Sprintf("%s\t%s = asint(__orig);", indent, lhs),
			indent + "}",
		}
	}
	switch fn {
	case shaderir.AtomicLoad:
		if lhs == "" {
			return []string{
				indent + "{",
				fmt.Sprintf("%s\tuint __orig = 0u;", indent),
				fmt.Sprintf("%s\t%s.InterlockedAdd(%s, 0u, __orig);", indent, buf, addr),
				indent + "}",
			}
		}
		return emitMethod("InterlockedAdd", "0u")
	case shaderir.AtomicStore:
		uval := toUint(w.emitExpr(call.Exprs[2], env))
		return []string{
			indent + "{",
			fmt.Sprintf("%s\tuint __orig = 0u;", indent),
			fmt.Sprintf("%s\t%s.InterlockedExchange(%s, %s, __orig);", indent, buf, addr, uval),
			indent + "}",
		}
	case shaderir.AtomicAdd:
		return emitMethod("InterlockedAdd", toUint(w.emitExpr(call.Exprs[2], env)))
	case shaderir.AtomicSub:
		uval := toUint(w.emitExpr(call.Exprs[2], env))
		return emitMethod("InterlockedAdd", fmt.Sprintf("(0u - (%s))", uval))
	case shaderir.AtomicMax, shaderir.AtomicMin:
		if unsigned {
			method := "InterlockedMax"
			if fn == shaderir.AtomicMin {
				method = "InterlockedMin"
			}
			return emitMethod(method, w.emitExpr(call.Exprs[2], env))
		}
		cmpFn := "max"
		if fn == shaderir.AtomicMin {
			cmpFn = "min"
		}
		val := w.emitExpr(call.Exprs[2], env)
		lines := []string{
			indent + "{",
			fmt.Sprintf("%s\tuint __addr = %s;", indent, addr),
			fmt.Sprintf("%s\tint __val = %s;", indent, val),
			fmt.Sprintf("%s\tuint __cur = %s.Load(__addr);", indent, buf),
			fmt.Sprintf("%s\tuint __prev = 0u;", indent),
			fmt.Sprintf("%s\twhile (true) {", indent),
			fmt.Sprintf("%s\t\tint __next = %s(asint(__cur), __val);", indent, cmpFn),
			fmt.Sprintf("%s\t\t%s.InterlockedCompareExchange(__addr, __cur, asuint(__next), __prev);", indent, buf),
			fmt.Sprintf("%s\t\tif (__prev == __cur) {", indent),
			fmt.Sprintf("%s\t\t\tbreak;", indent),
			fmt.Sprintf("%s\t\t}", indent),
			fmt.Sprintf("%s\t\t__cur = __prev;", indent),
			fmt.Sprintf("%s\t}", indent),
		}
		if lhs != "" {
			lines = append(lines, fmt.Sprintf("%s\t%s = asint(__prev);", indent, lhs))
		}
		lines = append(lines, indent+"}")
		return lines
	case shaderir.AtomicAnd:
		return emitMethod("InterlockedAnd", toUint(w.emitExpr(call.Exprs[2], env)))
	case shaderir.AtomicOr:
		return emitMethod("InterlockedOr", toUint(w.emitExpr(call.Exprs[2], env)))
	case shaderir.AtomicXor:
		return emitMethod("InterlockedXor", toUint(w.emitExpr(call.Exprs[2], env)))
	case shaderir.AtomicExchange:
		uval := toUint(w.emitExpr(call.Exprs[2], env))
		if lhs == "" {
			return []string{
				indent + "{",
				fmt.Sprintf("%s\tuint __orig = 0u;", indent),
				fmt.Sprintf("%s\t%s.InterlockedExchange(%s, %s, __orig);", indent, buf, addr, uval),
				indent + "}",
			}
		}
		return emitMethod("InterlockedExchange", uval)
	case shaderir.AtomicCompareExchangeWeak:
		ucmp := toUint(w.emitExpr(call.Exprs[2], env))
		uval := toUint(w.emitExpr(call.Exprs[3], env))
		if lhs == "" {
			return []string{
				indent + "{",
				fmt.Sprintf("%s\tuint __orig = 0u;", indent),
				fmt.Sprintf("%s\t%s.InterlockedCompareExchange(%s, %s, %s, __orig);", indent, buf, addr, ucmp, uval),
				indent + "}",
			}
		}
		scalar := shaderir.Int
		if unsigned {
			scalar = shaderir.Uint
		}
		resName := w.typeStr(shaderir.AtomicCompareExchangeResultType(scalar))
		w.needStructCtor[resName] = true
		return []string{
			indent + "{",
			fmt.Sprintf("%s\tuint __cmp = %s;", indent, ucmp),
			fmt.Sprintf("%s\tuint __orig = 0u;", indent),
			fmt.Sprintf("%s\t%s.InterlockedCompareExchange(%s, __cmp, %s, __orig);", indent, buf, addr, uval),
			fmt.Sprintf("%s\t%s = __make_%s(%s, __orig == __cmp);", indent, lhs, resName, fromUint("__orig")),
			indent + "}",
		}
	}
	return nil
}

func (w *pipeWriter) texType(e shaderir.Expr) shaderir.BasicType {
	if e.Type == shaderir.BindingVariable && e.Index >= 0 && e.Index < len(w.p.Bindings) {
		return w.p.Bindings[e.Index].Type.Main
	}
	return shaderir.Texture2D
}

func hlslConstLit(c constant.Value, unsigned bool) string {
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
