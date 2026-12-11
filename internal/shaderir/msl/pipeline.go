package msl

import (
	"fmt"
	"go/constant"
	"strings"

	"github.com/nsgo-dev/nsgo/internal/shaderir"
)

// BindingSlot records the Metal buffer, texture, or sampler index assigned
// to a WGSL @group(G) @binding(B) resource.
type BindingSlot struct {
	Group   uint32
	Binding uint32
	Kind    shaderir.BindingKind
	Slot    uint32
}

// PipelineSource holds Metal shader source and resource slot mappings
// compiled from a GPU pipeline shaderir.Program.
type PipelineSource struct {
	Source             string
	VertexEntry        string
	FragmentEntry      string
	ComputeEntry       string
	WorkgroupSize      [3]uint32
	Slots              []BindingSlot
	BufferSizesSlot    uint32
	BufferSizeBindings []BindingSlot
}

// CompilePipeline emits Metal Shading Language for a 3D GPU pipeline program with @vertex, @fragment, and/or @compute entry points and explicit @group/@binding resources.
func CompilePipeline(p *shaderir.Program) (PipelineSource, error) {
	if p == nil {
		return PipelineSource{}, fmt.Errorf("msl: nil program")
	}
	w := &pipeWriter{
		p:               p,
		structNames:     map[string]string{},
		bufferStructs:   map[string]bool{},
		needStructCtor:  map[string]bool{},
		bindingSlot:     make([]uint32, len(p.Bindings)),
		bufferSizeIndex: map[int]int{},
		wgHelpers:       computeWorkgroupHelpers(p),
	}
	var bufSlot, texSlot, sampSlot uint32
	// Reserve low buffer slots for vertex buffers (0..7) in render pipelines; compute-only pipelines start buffer slots at 0.
	if p.VertexFunc.Block != nil || p.FragmentFunc.Block != nil {
		bufSlot = 8
	}
	for i, b := range p.Bindings {
		w.registerStructs(b.Type)
		switch b.Kind {
		case shaderir.BindingUniformBuffer, shaderir.BindingStorageBufferRead, shaderir.BindingStorageBufferReadWrite:
			w.markBufferStructs(b.Type)
			w.bindingSlot[i] = bufSlot
			w.slots = append(w.slots, BindingSlot{Group: b.Group, Binding: b.Binding, Kind: b.Kind, Slot: bufSlot})
			bufSlot++
		case shaderir.BindingTexture, shaderir.BindingStorageTexture:
			w.bindingSlot[i] = texSlot
			w.slots = append(w.slots, BindingSlot{Group: b.Group, Binding: b.Binding, Kind: b.Kind, Slot: texSlot})
			texSlot++
		case shaderir.BindingSampler:
			w.bindingSlot[i] = sampSlot
			w.slots = append(w.slots, BindingSlot{Group: b.Group, Binding: b.Binding, Kind: b.Kind, Slot: sampSlot})
			sampSlot++
		}
	}
	for _, wt := range p.Workgroups {
		w.registerStructs(wt)
	}
	for _, pv := range p.Privates {
		w.registerStructs(pv)
	}

	w.collectArrayLengthBindings(&bufSlot)

	var body []string
	// Helper functions
	for _, f := range p.Funcs {
		body = append(body, w.emitHelper(f)...)
	}

	vEntry := p.VertexEntry
	if vEntry == "" && p.VertexFunc.Block != nil {
		vEntry = "vs_main"
	}
	fEntry := p.FragmentEntry
	if fEntry == "" && p.FragmentFunc.Block != nil {
		fEntry = "fs_main"
	}
	cEntry := p.ComputeEntry
	if cEntry == "" && p.ComputeFunc.Block != nil {
		cEntry = "cs_main"
	}

	if p.VertexFunc.Block != nil {
		body = append(body, w.emitVertex(vEntry)...)
	}
	if p.FragmentFunc.Block != nil {
		body = append(body, w.emitFragment(fEntry)...)
	}
	if p.ComputeFunc.Block != nil {
		body = append(body, w.emitCompute(cEntry)...)
	}

	var out []string
	out = append(out, Prelude(), "")
	for i, st := range w.structTypes {
		name := fmt.Sprintf("S%d", i)
		out = append(out, w.emitStructDecl(name, st)...)
		if w.needStructCtor[name] {
			out = append(out, w.emitStructCtor(name, st)...)
		}
	}
	if len(p.Privates) > 0 {
		out = append(out, "struct Privates {")
		for i, pv := range p.Privates {
			out = append(out, fmt.Sprintf("\t%s;", w.declVar(pv, fmt.Sprintf("P%d", i))))
		}
		out = append(out, "};", "")
	}
	out = append(out, body...)

	return PipelineSource{
		Source:             strings.TrimSpace(strings.Join(out, "\n")) + "\n",
		VertexEntry:        vEntry,
		FragmentEntry:      fEntry,
		ComputeEntry:       cEntry,
		WorkgroupSize:      p.ComputeFunc.WorkgroupSize,
		Slots:              w.slots,
		BufferSizesSlot:    w.bufferSizesSlot,
		BufferSizeBindings: w.bufferSizeBindings,
	}, nil
}

type pipeWriter struct {
	p                  *shaderir.Program
	structNames        map[string]string
	structTypes        []shaderir.Type
	bufferStructs      map[string]bool
	needStructCtor     map[string]bool
	bindingSlot        []uint32
	slots              []BindingSlot
	bufferSizesSlot    uint32
	bufferSizeBindings []BindingSlot
	bufferSizeIndex    map[int]int
	wgHelpers          map[int]bool
}

func (w *pipeWriter) resolveArrayLength(e shaderir.Expr) (bindingIdx, baseOffset, elemStride int, ok bool) {
	bIdx, off, typ, found := w.resolveStorageField(e)
	if !found || typ.Main != shaderir.Array || typ.Length != 0 || len(typ.Sub) == 0 {
		return 0, 0, 0, false
	}
	stride := typ.Sub[0].StorageStride()
	if stride <= 0 {
		return 0, 0, 0, false
	}
	return bIdx, off, stride, true
}

func (w *pipeWriter) resolveStorageField(e shaderir.Expr) (bindingIdx, offset int, typ shaderir.Type, ok bool) {
	switch e.Type {
	case shaderir.BindingVariable:
		if e.Index >= 0 && e.Index < len(w.p.Bindings) {
			b := w.p.Bindings[e.Index]
			if b.Kind == shaderir.BindingStorageBufferRead || b.Kind == shaderir.BindingStorageBufferReadWrite {
				return e.Index, 0, b.Type, true
			}
		}
	case shaderir.FieldSelector:
		if len(e.Exprs) >= 2 && e.Exprs[1].Type == shaderir.StructMember {
			bIdx, off, baseT, found := w.resolveStorageField(e.Exprs[0])
			if found && baseT.Main == shaderir.Struct && e.Exprs[1].Index >= 0 && e.Exprs[1].Index < len(baseT.Sub) {
				return bIdx, off + baseT.StorageStructFieldOffset(e.Exprs[1].Index), baseT.Sub[e.Exprs[1].Index], true
			}
		}
	}
	return 0, 0, shaderir.Type{}, false
}

func (w *pipeWriter) collectArrayLengthBindings(bufSlot *uint32) {
	used := map[int]bool{}
	var walkExpr func(e shaderir.Expr)
	walkExpr = func(e shaderir.Expr) {
		if e.Type == shaderir.Call && len(e.Exprs) > 1 && e.Exprs[0].Type == shaderir.BuiltinFuncExpr && e.Exprs[0].BuiltinFunc == shaderir.ArrayLength {
			if bIdx, _, _, ok := w.resolveArrayLength(e.Exprs[1]); ok {
				used[bIdx] = true
			}
		}
		for _, sub := range e.Exprs {
			walkExpr(sub)
		}
	}
	var walkBlock func(b *shaderir.Block)
	walkBlock = func(b *shaderir.Block) {
		if b == nil {
			return
		}
		for _, s := range b.Stmts {
			for _, e := range s.Exprs {
				walkExpr(e)
			}
			for _, sub := range s.Blocks {
				walkBlock(sub)
			}
		}
	}
	for _, f := range w.p.Funcs {
		walkBlock(f.Block)
	}
	walkBlock(w.p.VertexFunc.Block)
	walkBlock(w.p.FragmentFunc.Block)
	walkBlock(w.p.ComputeFunc.Block)

	for i, b := range w.p.Bindings {
		if !used[i] {
			continue
		}
		w.bufferSizeIndex[i] = len(w.bufferSizeBindings)
		w.bufferSizeBindings = append(w.bufferSizeBindings, BindingSlot{
			Group:   b.Group,
			Binding: b.Binding,
			Kind:    b.Kind,
			Slot:    w.bindingSlot[i],
		})
	}
	if len(w.bufferSizeBindings) > 0 {
		w.bufferSizesSlot = *bufSlot
		*bufSlot++
	}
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

func (w *pipeWriter) markBufferStructs(t shaderir.Type) {
	switch t.Main {
	case shaderir.Struct:
		key := t.String()
		if w.bufferStructs[key] {
			return
		}
		w.bufferStructs[key] = true
		for _, f := range t.Sub {
			w.markBufferStructs(f)
		}
	case shaderir.Array:
		if len(t.Sub) > 0 {
			w.markBufferStructs(t.Sub[0])
		}
	}
}

func (w *pipeWriter) isBufferStruct(t shaderir.Type) bool {
	return t.Main == shaderir.Struct && w.bufferStructs[t.String()]
}

func packedVec3TypeName(bt shaderir.BasicType) (packed, unpacked string, ok bool) {
	switch bt {
	case shaderir.Vec3:
		return "packed_float3", "float3", true
	case shaderir.IVec3:
		return "packed_int3", "int3", true
	case shaderir.UVec3:
		return "packed_uint3", "uint3", true
	}
	return "", "", false
}

// mslBufferMemberLayout describes the emitted Metal type. Direct vec3 members
// use packed_*3; array elements use the unpacked type to keep a 16-byte stride.
func mslBufferMemberLayout(t shaderir.Type) (size, align int, runtimeArr bool) {
	switch t.Main {
	case shaderir.Bool:
		return 1, 1, false
	case shaderir.Vec3, shaderir.IVec3, shaderir.UVec3:
		return 12, 4, false
	case shaderir.Array:
		if len(t.Sub) == 0 {
			return 0, 4, t.Length == 0
		}
		elem := t.Sub[0]
		if _, _, packed := packedVec3TypeName(elem.Main); packed {
			return 16 * t.Length, 16, t.Length == 0
		}
		size, align, _ := mslBufferMemberLayout(elem)
		return t.Length * roundUp(size, align), align, t.Length == 0
	default:
		return t.StorageSizeBytes(), t.StorageAlignBytes(), false
	}
}

func (w *pipeWriter) emitStructDecl(name string, st shaderir.Type) []string {
	if !w.isBufferStruct(st) {
		lines := []string{fmt.Sprintf("struct %s {", name)}
		for j, m := range st.Sub {
			lines = append(lines, fmt.Sprintf("\t%s;", w.declVar(m, fmt.Sprintf("M%d", j))))
		}
		lines = append(lines, "};", "")
		return lines
	}

	wgslAlign := st.StorageAlignBytes()
	wgslSize := st.StorageSizeBytes()

	var members []string
	curOff := 0
	maxNaturalAlign := 1
	padIdx := 0
	endsWithRuntimeArr := false
	for j, m := range st.Sub {
		wgslOff := st.StorageStructFieldOffset(j)
		mslSize, mslAlign, runtimeArr := mslBufferMemberLayout(m)
		alignedOff := roundUp(curOff, max(mslAlign, 1))
		if alignedOff < wgslOff {
			members = append(members, fmt.Sprintf("\tuchar __pad%d[%d];", padIdx, wgslOff-curOff))
			padIdx++
			curOff = wgslOff
		} else {
			curOff = alignedOff
		}
		maxNaturalAlign = max(maxNaturalAlign, mslAlign)
		if packed, _, ok := packedVec3TypeName(m.Main); ok {
			members = append(members, fmt.Sprintf("\t%s M%d;", packed, j))
		} else {
			members = append(members, fmt.Sprintf("\t%s;", w.declVar(m, fmt.Sprintf("M%d", j))))
		}
		if runtimeArr {
			endsWithRuntimeArr = true
		} else {
			curOff += mslSize
		}
	}
	if !endsWithRuntimeArr {
		naturalEnd := roundUp(curOff, maxNaturalAlign)
		if naturalEnd < wgslSize {
			members = append(members, fmt.Sprintf("\tuchar __pad%d[%d];", padIdx, wgslSize-curOff))
		}
	}

	header := fmt.Sprintf("struct %s {", name)
	if wgslAlign > maxNaturalAlign {
		header = fmt.Sprintf("struct alignas(%d) %s {", wgslAlign, name)
	}
	lines := make([]string, 0, len(members)+3)
	lines = append(lines, header)
	lines = append(lines, members...)
	lines = append(lines, "};", "")
	return lines
}

func (w *pipeWriter) emitStructCtor(name string, st shaderir.Type) []string {
	params := make([]string, len(st.Sub))
	for j, m := range st.Sub {
		params[j] = w.declVar(m, fmt.Sprintf("a%d", j))
	}
	lines := []string{
		fmt.Sprintf("%s __make_%s(%s) {", name, name, strings.Join(params, ", ")),
		fmt.Sprintf("\t%s r = {};", name),
	}
	for j, m := range st.Sub {
		if packed, _, ok := packedVec3TypeName(m.Main); ok {
			lines = append(lines, fmt.Sprintf("\tr.M%d = %s(a%d);", j, packed, j))
		} else {
			lines = append(lines, fmt.Sprintf("\tr.M%d = a%d;", j, j))
		}
	}
	lines = append(lines, "\treturn r;", "}", "")
	return lines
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
	// Ensure nested structs are registered first.
	for _, f := range t.Sub {
		w.registerStructs(f)
	}
	n := fmt.Sprintf("S%d", len(w.structTypes))
	w.structNames[key] = n
	w.structTypes = append(w.structTypes, t)
	return n
}

func (w *pipeWriter) typeStr(t shaderir.Type) string {
	switch t.Main {
	case shaderir.Struct:
		return w.structName(t)
	case shaderir.Array:
		if t.Length == 0 {
			return fmt.Sprintf("%s*", w.typeStr(t.Sub[0]))
		}
		return fmt.Sprintf("array<%s, %d>", w.typeStr(t.Sub[0]), t.Length)
	case shaderir.Texture2D, shaderir.Texture:
		return "texture2d<float>"
	case shaderir.Texture3D:
		return "texture3d<float>"
	case shaderir.TextureCube:
		return "texturecube<float>"
	case shaderir.Texture2DArray:
		return "texture2d_array<float>"
	case shaderir.TextureDepth2D:
		return "depth2d<float>"
	case shaderir.TextureMultisampled2D:
		return "texture2d_ms<float>"
	case shaderir.TextureStorage2D:
		return "texture2d<float, access::write>"
	case shaderir.Sampler, shaderir.SamplerComparison:
		return "sampler"
	default:
		return basicTypeString(t.Main)
	}
}

func (w *pipeWriter) declVar(t shaderir.Type, name string) string {
	if t.Main == shaderir.Array && t.Length == 0 {
		return fmt.Sprintf("%s %s[1]", w.typeStr(t.Sub[0]), name)
	}
	return fmt.Sprintf("%s %s", w.typeStr(t), name)
}

func mslStorageAccess(a shaderir.StorageAccess) string {
	switch a {
	case shaderir.StorageAccessRead:
		return "access::read"
	case shaderir.StorageAccessReadWrite:
		return "access::read_write"
	default:
		return "access::write"
	}
}

func mslStorageTexelType(f shaderir.StorageTextureFormat) string {
	switch f {
	case shaderir.StorageFormatR32Uint:
		return "uint"
	case shaderir.StorageFormatR32Sint:
		return "int"
	default:
		return "float"
	}
}

func (w *pipeWriter) bindingParam(i int, b shaderir.Binding) string {
	slot := w.bindingSlot[i]
	switch b.Kind {
	case shaderir.BindingUniformBuffer:
		return fmt.Sprintf("constant %s& B%d [[buffer(%d)]]", w.typeStr(b.Type), i, slot)
	case shaderir.BindingStorageBufferRead:
		if b.Type.Main == shaderir.Array && b.Type.Length == 0 {
			return fmt.Sprintf("device const %s* B%d [[buffer(%d)]]", w.typeStr(b.Type.Sub[0]), i, slot)
		}
		return fmt.Sprintf("device const %s& B%d [[buffer(%d)]]", w.typeStr(b.Type), i, slot)
	case shaderir.BindingStorageBufferReadWrite:
		if b.Type.Main == shaderir.Array && b.Type.Length == 0 {
			return fmt.Sprintf("device %s* B%d [[buffer(%d)]]", w.typeStr(b.Type.Sub[0]), i, slot)
		}
		return fmt.Sprintf("device %s& B%d [[buffer(%d)]]", w.typeStr(b.Type), i, slot)
	case shaderir.BindingTexture:
		return fmt.Sprintf("%s B%d [[texture(%d)]]", w.typeStr(b.Type), i, slot)
	case shaderir.BindingStorageTexture:
		return fmt.Sprintf("texture2d<%s, %s> B%d [[texture(%d)]]", mslStorageTexelType(b.StorageFormat), mslStorageAccess(b.StorageAccess), i, slot)
	case shaderir.BindingSampler:
		return fmt.Sprintf("sampler B%d [[sampler(%d)]]", i, slot)
	default:
		return ""
	}
}

func (w *pipeWriter) helperBindingParams() ([]string, []string) {
	var params, args []string
	for i, b := range w.p.Bindings {
		switch b.Kind {
		case shaderir.BindingUniformBuffer:
			params = append(params, fmt.Sprintf("constant %s& B%d", w.typeStr(b.Type), i))
		case shaderir.BindingStorageBufferRead:
			if b.Type.Main == shaderir.Array && b.Type.Length == 0 {
				params = append(params, fmt.Sprintf("device const %s* B%d", w.typeStr(b.Type.Sub[0]), i))
			} else {
				params = append(params, fmt.Sprintf("device const %s& B%d", w.typeStr(b.Type), i))
			}
		case shaderir.BindingStorageBufferReadWrite:
			if b.Type.Main == shaderir.Array && b.Type.Length == 0 {
				params = append(params, fmt.Sprintf("device %s* B%d", w.typeStr(b.Type.Sub[0]), i))
			} else {
				params = append(params, fmt.Sprintf("device %s& B%d", w.typeStr(b.Type), i))
			}
		case shaderir.BindingTexture:
			params = append(params, fmt.Sprintf("%s B%d", w.typeStr(b.Type), i))
		case shaderir.BindingStorageTexture:
			params = append(params, fmt.Sprintf("texture2d<%s, %s> B%d", mslStorageTexelType(b.StorageFormat), mslStorageAccess(b.StorageAccess), i))
		case shaderir.BindingSampler:
			params = append(params, fmt.Sprintf("sampler B%d", i))
		}
		args = append(args, fmt.Sprintf("B%d", i))
	}
	if len(w.bufferSizeBindings) > 0 {
		params = append(params, "constant uint* __nsgo_buffer_sizes")
		args = append(args, "__nsgo_buffer_sizes")
	}
	return params, args
}

func (w *pipeWriter) emitHelper(f shaderir.Func) []string {
	bParams, _ := w.helperBindingParams()
	params := append([]string{}, bParams...)
	if w.wgHelpers[f.Index] {
		for i, wt := range w.p.Workgroups {
			params = append(params, fmt.Sprintf("threadgroup %s& W%d", w.typeStr(wt), i))
		}
	}
	if len(w.p.Privates) > 0 {
		params = append(params, "thread Privates& privates")
	}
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
	if len(w.p.Attributes) > 0 {
		lines = append(lines, "struct VertexIn {")
		for i, a := range w.p.Attributes {
			loc := uint32(i)
			if i < len(w.p.AttributeMeta) {
				loc = w.p.AttributeMeta[i].Location
			}
			lines = append(lines, fmt.Sprintf("\t%s [[attribute(%d)]];", w.declVar(a, fmt.Sprintf("a%d", i)), loc))
		}
		lines = append(lines, "};", "")
	}

	lines = append(lines, "struct StageOut {")
	lines = append(lines, "\tfloat4 position [[position]];")
	for i, v := range w.p.Varyings {
		loc := uint32(i)
		interp := ""
		if i < len(w.p.VaryingMeta) {
			loc = w.p.VaryingMeta[i].Location
			if w.p.VaryingMeta[i].Interpolation == shaderir.InterpFlat {
				interp = " [[flat]]"
			}
		}
		lines = append(lines, fmt.Sprintf("\t%s [[user(locn%d)]]%s;", w.declVar(v, fmt.Sprintf("v%d", i)), loc, interp))
	}
	lines = append(lines, "};", "")

	var params []string
	if len(w.p.Attributes) > 0 {
		params = append(params, "VertexIn __in [[stage_in]]")
	}
	params = append(params, "uint __vertex_id [[vertex_id]]", "uint __instance_id [[instance_id]]")
	for i, b := range w.p.Bindings {
		params = append(params, w.bindingParam(i, b))
	}
	if len(w.bufferSizeBindings) > 0 {
		params = append(params, fmt.Sprintf("constant uint* __nsgo_buffer_sizes [[buffer(%d)]]", w.bufferSizesSlot))
	}
	lines = append(lines, fmt.Sprintf("vertex StageOut %s(%s) {", entry, strings.Join(params, ", ")))
	lines = append(lines, "\tStageOut __out = {};")
	if len(w.p.Privates) > 0 {
		lines = append(lines, "\tPrivates privates = {};")
	}
	lines = append(lines, w.emitBlock(w.p.VertexFunc.Block, w.p.VertexFunc.Block, 1, "vertex", nil)...)
	lines = append(lines, "\treturn __out;", "}", "")
	return lines
}

func (w *pipeWriter) emitFragment(entry string) []string {
	var lines []string
	if w.p.VertexFunc.Block == nil {
		lines = append(lines, "struct StageOut {")
		lines = append(lines, "\tfloat4 position [[position]];")
		for i, v := range w.p.Varyings {
			loc := uint32(i)
			interp := ""
			if i < len(w.p.VaryingMeta) {
				loc = w.p.VaryingMeta[i].Location
				if w.p.VaryingMeta[i].Interpolation == shaderir.InterpFlat {
					interp = " [[flat]]"
				}
			}
			lines = append(lines, fmt.Sprintf("\t%s [[user(locn%d)]]%s;", w.declVar(v, fmt.Sprintf("v%d", i)), loc, interp))
		}
		lines = append(lines, "};", "")
	}
	params := []string{"StageOut __in [[stage_in]]", "bool __front_facing [[front_facing]]"}
	for i, b := range w.p.Bindings {
		params = append(params, w.bindingParam(i, b))
	}
	if len(w.bufferSizeBindings) > 0 {
		params = append(params, fmt.Sprintf("constant uint* __nsgo_buffer_sizes [[buffer(%d)]]", w.bufferSizesSlot))
	}
	if w.p.FragmentVoid {
		lines = append(lines, fmt.Sprintf("fragment void %s(%s) {", entry, strings.Join(params, ", ")))
		if len(w.p.Privates) > 0 {
			lines = append(lines, "\tPrivates privates = {};")
		}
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
			lines = append(lines, fmt.Sprintf("\t%s [[color(%d)]];", w.declVar(ot, fmt.Sprintf("c%d", i)), loc))
		}
		lines = append(lines, "};", "")
		lines = append(lines, fmt.Sprintf("fragment FragOut %s(%s) {", entry, strings.Join(params, ", ")))
		lines = append(lines, "\tFragOut __fout = {};")
		if len(w.p.Privates) > 0 {
			lines = append(lines, "\tPrivates privates = {};")
		}
		lines = append(lines, w.emitBlock(w.p.FragmentFunc.Block, w.p.FragmentFunc.Block, 1, "fragment", nil)...)
		lines = append(lines, "\treturn __fout;", "}", "")
		return lines
	}
	lines = append(lines, fmt.Sprintf("fragment float4 %s(%s) {", entry, strings.Join(params, ", ")))
	if len(w.p.Privates) > 0 {
		lines = append(lines, "\tPrivates privates = {};")
	}
	lines = append(lines, w.emitBlock(w.p.FragmentFunc.Block, w.p.FragmentFunc.Block, 1, "fragment", nil)...)
	lines = append(lines, "}", "")
	return lines
}

func (w *pipeWriter) emitCompute(entry string) []string {
	params := []string{
		"uint3 __global_invocation_id [[thread_position_in_grid]]",
		"uint3 __local_invocation_id [[thread_position_in_threadgroup]]",
		"uint3 __workgroup_id [[threadgroup_position_in_grid]]",
		"uint3 __num_workgroups [[threadgroups_per_grid]]",
		"uint __local_invocation_index [[thread_index_in_threadgroup]]",
	}
	for i, b := range w.p.Bindings {
		params = append(params, w.bindingParam(i, b))
	}
	if len(w.bufferSizeBindings) > 0 {
		params = append(params, fmt.Sprintf("constant uint* __nsgo_buffer_sizes [[buffer(%d)]]", w.bufferSizesSlot))
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("kernel void %s(%s) {", entry, strings.Join(params, ", ")))
	for i, wt := range w.p.Workgroups {
		lines = append(lines, fmt.Sprintf("\tthreadgroup %s;", w.declVar(wt, fmt.Sprintf("W%d", i))))
	}
	if len(w.p.Privates) > 0 {
		lines = append(lines, "\tPrivates privates = {};")
	}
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

func (w *pipeWriter) packedVec3Field(e shaderir.Expr, env *blockEnv) (packed, unpacked string, ok bool) {
	if e.Type != shaderir.FieldSelector || len(e.Exprs) < 2 || e.Exprs[1].Type != shaderir.StructMember {
		return "", "", false
	}
	baseType := shaderir.TypeOf(&e.Exprs[0], env)
	if !w.isBufferStruct(baseType) {
		return "", "", false
	}
	idx := e.Exprs[1].Index
	if idx < 0 || idx >= len(baseType.Sub) {
		return "", "", false
	}
	return packedVec3TypeName(baseType.Sub[idx].Main)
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
			lines = append(lines, fmt.Sprintf("%s%s = {};", indent, w.declVar(lt, fmt.Sprintf("l%d", b.LocalVarIndexOffset+i))))
		}
	}
	for _, s := range b.Stmts {
		switch s.Type {
		case shaderir.ExprStmt:
			if s.Exprs[0].Type == shaderir.Call && len(s.Exprs[0].Exprs) >= 4 && s.Exprs[0].Exprs[0].BuiltinFunc == shaderir.AtomicCompareExchangeWeak {
				call := s.Exprs[0]
				scalarStr := "int"
				if call.Unsigned || shaderir.TypeOf(&call.Exprs[1], env).Main == shaderir.AtomicUint {
					scalarStr = "uint"
				}
				lines = append(lines,
					indent+"{",
					fmt.Sprintf("%s\t%s __expected = %s;", indent, scalarStr, w.emitExpr(call.Exprs[2], env)),
					fmt.Sprintf("%s\tatomic_compare_exchange_weak_explicit(&(%s), &__expected, %s, memory_order_relaxed, memory_order_relaxed);", indent, w.emitLValue(call.Exprs[1], env), w.emitExpr(call.Exprs[3], env)),
					indent+"}",
				)
				break
			}
			lines = append(lines, fmt.Sprintf("%s%s;", indent, w.emitExpr(s.Exprs[0], env)))
		case shaderir.BlockStmt:
			lines = append(lines, indent+"{")
			lines = append(lines, w.emitBlock(top, s.Blocks[0], level+1, stage, fn)...)
			lines = append(lines, indent+"}")
		case shaderir.Assign:
			if s.Exprs[1].Type == shaderir.Call && len(s.Exprs[1].Exprs) >= 4 && s.Exprs[1].Exprs[0].BuiltinFunc == shaderir.AtomicCompareExchangeWeak {
				call := s.Exprs[1]
				scalar := shaderir.Int
				scalarStr := "int"
				if call.Unsigned || shaderir.TypeOf(&call.Exprs[1], env).Main == shaderir.AtomicUint {
					scalar = shaderir.Uint
					scalarStr = "uint"
				}
				resName := w.typeStr(shaderir.AtomicCompareExchangeResultType(scalar))
				lines = append(lines,
					indent+"{",
					fmt.Sprintf("%s\t%s __expected = %s;", indent, scalarStr, w.emitExpr(call.Exprs[2], env)),
					fmt.Sprintf("%s\tbool __exchanged = atomic_compare_exchange_weak_explicit(&(%s), &__expected, %s, memory_order_relaxed, memory_order_relaxed);", indent, w.emitLValue(call.Exprs[1], env), w.emitExpr(call.Exprs[3], env)),
					fmt.Sprintf("%s\t%s = %s{__expected, __exchanged};", indent, w.emitLValue(s.Exprs[0], env), resName),
					indent+"}",
				)
				break
			}
			lhs := w.emitLValue(s.Exprs[0], env)
			rhs := w.emitExpr(s.Exprs[1], env)
			if packed, _, ok := w.packedVec3Field(s.Exprs[0], env); ok {
				rhs = fmt.Sprintf("%s(%s)", packed, rhs)
			}
			lines = append(lines, fmt.Sprintf("%s%s = %s;", indent, lhs, rhs))
		case shaderir.Init:
			lines = append(lines, fmt.Sprintf("%s%s = {};", indent, w.localName(stage, s.InitIndex)))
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
				initStr = constLit(s.ForInit, s.ForVarType.Main == shaderir.Uint)
				endStr = constLit(s.ForEnd, s.ForVarType.Main == shaderir.Uint)
			}
			deltaStr := constLit(s.ForDelta, s.ForVarType.Main == shaderir.Uint)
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
			lines = append(lines, indent+"discard_fragment();")
		}
	}
	return lines
}

func (w *pipeWriter) emitLValue(e shaderir.Expr, env *blockEnv) string {
	switch e.Type {
	case shaderir.FieldSelector:
		base := w.emitLValue(e.Exprs[0], env)
		switch m := e.Exprs[1]; m.Type {
		case shaderir.SwizzlingExpr:
			return fmt.Sprintf("(%s).%s", base, m.Swizzling)
		case shaderir.StructMember:
			return fmt.Sprintf("(%s).M%d", base, m.Index)
		}
	case shaderir.Index:
		return fmt.Sprintf("(%s)[%s]", w.emitLValue(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env))
	}
	return w.emitExpr(e, env)
}

func (w *pipeWriter) emitExpr(e shaderir.Expr, env *blockEnv) string {
	switch e.Type {
	case shaderir.NumberExpr:
		return constLit(e.Const, e.Unsigned)
	case shaderir.LocalVariable:
		return w.localName(env.stage, e.Index)
	case shaderir.BindingVariable:
		return fmt.Sprintf("B%d", e.Index)
	case shaderir.PrivateVariable:
		return fmt.Sprintf("privates.P%d", e.Index)
	case shaderir.WorkgroupVariable:
		return fmt.Sprintf("W%d", e.Index)
	case shaderir.BuiltinInput:
		switch shaderir.StageBuiltin(e.Index) {
		case shaderir.BuiltinVertexIndex:
			return "__vertex_id"
		case shaderir.BuiltinInstanceIndex:
			return "__instance_id"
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
			return "__num_workgroups"
		case shaderir.BuiltinLocalInvocationIndex:
			return "__local_invocation_index"
		}
	case shaderir.StructConstruct:
		name := w.typeStr(*e.StructType)
		if len(e.Exprs) == 0 {
			return fmt.Sprintf("%s{}", name)
		}
		args := make([]string, len(e.Exprs))
		for i, a := range e.Exprs {
			args[i] = w.emitExpr(a, env)
		}
		if w.isBufferStruct(*e.StructType) {
			w.needStructCtor[name] = true
			return fmt.Sprintf("__make_%s(%s)", name, strings.Join(args, ", "))
		}
		return fmt.Sprintf("%s{%s}", name, strings.Join(args, ", "))
	case shaderir.Unary:
		return fmt.Sprintf("(%s%s)", opString(e.Op), w.emitExpr(e.Exprs[0], env))
	case shaderir.Binary:
		return fmt.Sprintf("(%s %s %s)", w.emitExpr(e.Exprs[0], env), opString(e.Op), w.emitExpr(e.Exprs[1], env))
	case shaderir.Selection:
		return fmt.Sprintf("((%s) ? (%s) : (%s))", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env), w.emitExpr(e.Exprs[2], env))
	case shaderir.FieldSelector:
		base := w.emitExpr(e.Exprs[0], env)
		switch m := e.Exprs[1]; m.Type {
		case shaderir.SwizzlingExpr:
			return fmt.Sprintf("(%s).%s", base, m.Swizzling)
		case shaderir.StructMember:
			sel := fmt.Sprintf("(%s).M%d", base, m.Index)
			if _, unpacked, ok := w.packedVec3Field(e, env); ok {
				return fmt.Sprintf("%s(%s)", unpacked, sel)
			}
			return sel
		}
	case shaderir.Index:
		return fmt.Sprintf("(%s)[%s]", w.emitExpr(e.Exprs[0], env), w.emitExpr(e.Exprs[1], env))
	case shaderir.Call:
		callee := e.Exprs[0]
		args := make([]string, len(e.Exprs)-1)
		for i, a := range e.Exprs[1:] {
			args[i] = w.emitExpr(a, env)
		}
		if callee.Type == shaderir.FunctionExpr {
			_, bArgs := w.helperBindingParams()
			if w.wgHelpers[callee.Index] {
				for i := range w.p.Workgroups {
					bArgs = append(bArgs, fmt.Sprintf("W%d", i))
				}
			}
			if len(w.p.Privates) > 0 {
				bArgs = append(bArgs, "privates")
			}
			all := append(bArgs, args...)
			return fmt.Sprintf("F%d(%s)", callee.Index, strings.Join(all, ", "))
		}
		var texKind shaderir.BasicType
		if len(e.Exprs) > 1 {
			texKind = w.texType(e.Exprs[1])
		}
		switch callee.BuiltinFunc {
		case shaderir.TextureSample:
			if texKind == shaderir.Texture2DArray && len(args) >= 4 {
				return fmt.Sprintf("%s.sample(%s, %s, uint(%s))", args[0], args[1], args[2], args[3])
			}
			return fmt.Sprintf("%s.sample(%s, %s)", args[0], args[1], strings.Join(args[2:], ", "))
		case shaderir.TextureSampleLevel:
			if texKind == shaderir.Texture2DArray && len(args) >= 5 {
				return fmt.Sprintf("%s.sample(%s, %s, uint(%s), level(%s))", args[0], args[1], args[2], args[3], args[4])
			}
			if len(args) >= 5 {
				return fmt.Sprintf("%s.sample(%s, %s, level(%s), %s)", args[0], args[1], args[2], args[3], args[4])
			}
			return fmt.Sprintf("%s.sample(%s, %s, level(%s))", args[0], args[1], args[2], args[3])
		case shaderir.TextureSampleBias:
			if texKind == shaderir.Texture2DArray && len(args) >= 5 {
				return fmt.Sprintf("%s.sample(%s, %s, uint(%s), bias(%s))", args[0], args[1], args[2], args[3], args[4])
			}
			if len(args) >= 5 {
				return fmt.Sprintf("%s.sample(%s, %s, bias(%s), %s)", args[0], args[1], args[2], args[3], args[4])
			}
			return fmt.Sprintf("%s.sample(%s, %s, bias(%s))", args[0], args[1], args[2], args[3])
		case shaderir.TextureSampleGrad:
			if texKind == shaderir.Texture2DArray && len(args) >= 6 {
				return fmt.Sprintf("%s.sample(%s, %s, uint(%s), gradient2d(%s, %s))", args[0], args[1], args[2], args[3], args[4], args[5])
			}
			if texKind == shaderir.TextureCube && len(args) >= 5 {
				return fmt.Sprintf("%s.sample(%s, %s, gradientcube(%s, %s))", args[0], args[1], args[2], args[3], args[4])
			}
			if texKind == shaderir.Texture3D && len(args) >= 5 {
				if len(args) >= 6 {
					return fmt.Sprintf("%s.sample(%s, %s, gradient3d(%s, %s), %s)", args[0], args[1], args[2], args[3], args[4], args[5])
				}
				return fmt.Sprintf("%s.sample(%s, %s, gradient3d(%s, %s))", args[0], args[1], args[2], args[3], args[4])
			}
			if len(args) >= 6 {
				return fmt.Sprintf("%s.sample(%s, %s, gradient2d(%s, %s), %s)", args[0], args[1], args[2], args[3], args[4], args[5])
			}
			return fmt.Sprintf("%s.sample(%s, %s, gradient2d(%s, %s))", args[0], args[1], args[2], args[3], args[4])
		case shaderir.TextureSampleCompare:
			if len(args) >= 5 {
				return fmt.Sprintf("%s.sample_compare(%s, %s, %s, %s)", args[0], args[1], args[2], args[3], args[4])
			}
			return fmt.Sprintf("%s.sample_compare(%s, %s, %s)", args[0], args[1], args[2], args[3])
		case shaderir.TextureSampleCompareLevel:
			if len(args) >= 5 {
				return fmt.Sprintf("%s.sample_compare(%s, %s, %s, level(0), %s)", args[0], args[1], args[2], args[3], args[4])
			}
			return fmt.Sprintf("%s.sample_compare(%s, %s, %s, level(0))", args[0], args[1], args[2], args[3])
		case shaderir.TextureLoad:
			if e.Exprs[1].Type == shaderir.BindingVariable && e.Exprs[1].Index >= 0 && e.Exprs[1].Index < len(w.p.Bindings) && w.p.Bindings[e.Exprs[1].Index].Kind == shaderir.BindingStorageTexture {
				return fmt.Sprintf("%s.read(uint2(%s))", args[0], args[1])
			}
			if texKind == shaderir.Texture2DArray && len(args) >= 4 {
				return fmt.Sprintf("%s.read(uint2(%s), uint(%s), uint(%s))", args[0], args[1], args[2], args[3])
			}
			if texKind == shaderir.Texture3D {
				return fmt.Sprintf("%s.read(uint3(%s), uint(%s))", args[0], args[1], args[2])
			}
			return fmt.Sprintf("%s.read(uint2(%s), uint(%s))", args[0], args[1], args[2])
		case shaderir.TextureDimensions:
			if texKind == shaderir.Texture3D {
				if len(args) >= 2 {
					return fmt.Sprintf("uint3(%s.get_width(uint(%s)), %s.get_height(uint(%s)), %s.get_depth(uint(%s)))", args[0], args[1], args[0], args[1], args[0], args[1])
				}
				return fmt.Sprintf("uint3(%s.get_width(), %s.get_height(), %s.get_depth())", args[0], args[0], args[0])
			}
			if len(args) >= 2 {
				return fmt.Sprintf("uint2(%s.get_width(uint(%s)), %s.get_height(uint(%s)))", args[0], args[1], args[0], args[1])
			}
			return fmt.Sprintf("uint2(%s.get_width(), %s.get_height())", args[0], args[0])
		case shaderir.TextureStore:
			return fmt.Sprintf("%s.write(%s, uint2(%s))", args[0], args[2], args[1])
		case shaderir.ArrayLength:
			if len(e.Exprs) > 1 {
				if bIdx, baseOff, stride, ok := w.resolveArrayLength(e.Exprs[1]); ok {
					if sizeIdx, exists := w.bufferSizeIndex[bIdx]; exists {
						if baseOff == 0 {
							return fmt.Sprintf("(__nsgo_buffer_sizes[%d] / %du)", sizeIdx, stride)
						}
						return fmt.Sprintf("((max(__nsgo_buffer_sizes[%d], %du) - %du) / %du)", sizeIdx, baseOff, baseOff, stride)
					}
				}
			}
			return "0u"
		case shaderir.WorkgroupBarrier:
			return "threadgroup_barrier(mem_flags::mem_threadgroup)"
		case shaderir.StorageBarrier:
			return "threadgroup_barrier(mem_flags::mem_device)"
		case shaderir.AtomicLoad:
			return fmt.Sprintf("atomic_load_explicit(&(%s), memory_order_relaxed)", w.emitLValue(e.Exprs[1], env))
		case shaderir.AtomicStore:
			return fmt.Sprintf("atomic_store_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.AtomicAdd:
			return fmt.Sprintf("atomic_fetch_add_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.AtomicSub:
			return fmt.Sprintf("atomic_fetch_sub_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.AtomicMax:
			return fmt.Sprintf("atomic_fetch_max_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.AtomicMin:
			return fmt.Sprintf("atomic_fetch_min_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.AtomicAnd:
			return fmt.Sprintf("atomic_fetch_and_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.AtomicOr:
			return fmt.Sprintf("atomic_fetch_or_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.AtomicXor:
			return fmt.Sprintf("atomic_fetch_xor_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.AtomicExchange:
			return fmt.Sprintf("atomic_exchange_explicit(&(%s), %s, memory_order_relaxed)", w.emitLValue(e.Exprs[1], env), args[1])
		case shaderir.Atan2:
			return fmt.Sprintf("atan2(%s)", strings.Join(args, ", "))
		default:
			return fmt.Sprintf("%s(%s)", builtinFuncString(callee.BuiltinFunc), strings.Join(args, ", "))
		}
	}
	return "0"
}

func (w *pipeWriter) texType(e shaderir.Expr) shaderir.BasicType {
	if e.Type == shaderir.BindingVariable && e.Index >= 0 && e.Index < len(w.p.Bindings) {
		return w.p.Bindings[e.Index].Type.Main
	}
	return shaderir.Texture2D
}

func constLit(c constant.Value, unsigned bool) string {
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
		return s + "f"
	}
	return "0"
}
