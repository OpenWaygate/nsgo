package hlsl

import (
	"fmt"
	"go/constant"
	"strings"

	"github.com/nsgo-dev/nsgo/internal/shaderir"
)

// A storageRef is a typed byte address within a raw storage binding
// (ByteAddressBuffer or RWByteAddressBuffer). Keep constant offsets separate
// so, for example, b[1].field accesses only the field and folds the element
// stride and member offset into one literal.
type storageRef struct {
	binding int
	typ     shaderir.Type
	dynamic string
	offset  int
}

func (r storageRef) address() string {
	if r.dynamic == "" {
		return fmt.Sprintf("%du", r.offset)
	}
	if r.offset == 0 {
		return r.dynamic
	}
	return fmt.Sprintf("(%s + %du)", r.dynamic, r.offset)
}

func (w *pipeWriter) storageRef(e shaderir.Expr, env *blockEnv) (storageRef, bool) {
	switch e.Type {
	case shaderir.BindingVariable:
		if e.Index >= 0 && e.Index < len(w.p.Bindings) && e.Index < len(w.rawBindings) && w.rawBindings[e.Index] {
			return storageRef{binding: e.Index, typ: w.p.Bindings[e.Index].Type}, true
		}
	case shaderir.FieldSelector:
		if m := e.Exprs[1]; m.Type == shaderir.StructMember {
			if r, ok := w.storageRef(e.Exprs[0], env); ok {
				r.offset += r.typ.StorageStructFieldOffset(m.Index)
				r.typ = r.typ.Sub[m.Index]
				return r, true
			}
		}
	case shaderir.Index:
		r, ok := w.storageRef(e.Exprs[0], env)
		if !ok {
			break
		}
		switch {
		case r.typ.Main == shaderir.Array:
			r.typ = r.typ.Sub[0]
		case r.typ.IsMatrix():
			r.typ = storageMatrixColumn(r.typ)
		default:
			// Vector subscripts operate on the loaded HLSL vector.
			return storageRef{}, false
		}
		stride := r.typ.StorageStride()
		idx := e.Exprs[1]
		if idx.Type == shaderir.NumberExpr {
			if i, exact := constant.Int64Val(idx.Const); exact {
				r.offset += int(i) * stride
				return r, true
			}
		}
		term := fmt.Sprintf("uint(%s) * %du", w.emitExpr(idx, env), stride)
		if r.dynamic == "" {
			r.dynamic = term
		} else {
			r.dynamic += " + " + term
		}
		return r, true
	}
	return storageRef{}, false
}

func storageMatrixColumn(t shaderir.Type) shaderir.Type {
	return shaderir.Type{Main: shaderir.VectorOf(shaderir.Float, t.MatrixRows())}
}

func (w *pipeWriter) storageLoad(r storageRef) string {
	t := r.typ
	if t.Main == shaderir.Struct || t.Main == shaderir.Array || t.IsMatrix() {
		return fmt.Sprintf("%s(%s)", w.storageHelper(r.binding, t), r.address())
	}
	suffix := [...]string{"", "", "2", "3", "4"}[max(t.VectorElementCount(), 1)]
	load := fmt.Sprintf("B%d.Load%s(%s)", r.binding, suffix, r.address())
	switch t.Scalar() {
	case shaderir.Float:
		return "asfloat(" + load + ")"
	case shaderir.Int:
		return "asint(" + load + ")"
	case shaderir.Uint:
		return load
	case shaderir.Bool:
		return "(" + load + " != 0u)"
	default:
		w.storageErr = fmt.Errorf("hlsl: cannot load %s from a read-only storage buffer", t.String())
		return ""
	}
}

type storageHelperKey struct {
	binding int
	typ     string
	store   bool
}

// Only whole aggregate values need helpers. The uint parameter evaluates the
// address once; nested helpers are emitted before the callers that use them.
func (w *pipeWriter) storageHelper(binding int, t shaderir.Type) string {
	if t.Main == shaderir.Array && t.Length == 0 {
		w.storageErr = fmt.Errorf("hlsl: cannot load a runtime-sized storage array as a value")
		return ""
	}
	key := storageHelperKey{binding: binding, typ: t.String(), store: false}
	if name, ok := w.storageHelpers[key]; ok {
		return name
	}
	name := fmt.Sprintf("__load_B%d_%d", binding, len(w.storageHelpers))
	w.storageHelpers[key] = name
	typ := w.typeStr(t)
	lines := []string{fmt.Sprintf("%s %s(uint at) {", typ, name)}
	switch {
	case t.Main == shaderir.Struct:
		lines = append(lines, fmt.Sprintf("\t%s value = (%s)0;", typ, typ))
		for i, field := range t.Sub {
			r := storageRef{binding: binding, typ: field, dynamic: "at", offset: t.StorageStructFieldOffset(i)}
			lines = append(lines, fmt.Sprintf("\tvalue.M%d = %s;", i, w.storageLoad(r)))
		}
		lines = append(lines, "\treturn value;")
	case t.Main == shaderir.Array:
		elem := t.Sub[0]
		r := storageRef{binding: binding, typ: elem, dynamic: fmt.Sprintf("at + i * %du", elem.StorageStride())}
		lines = append(lines, fmt.Sprintf("\t%s value;", typ),
			fmt.Sprintf("\tfor (uint i = 0u; i < %du; ++i) {", t.Length),
			"\t\tvalue[i] = "+w.storageLoad(r)+";", "\t}", "\treturn value;")
	case t.IsMatrix():
		col := storageMatrixColumn(t)
		parts := make([]string, t.MatrixCols())
		for i := range parts {
			parts[i] = w.storageLoad(storageRef{binding: binding, typ: col, dynamic: "at", offset: i * col.StorageStride()})
		}
		// HLSL constructors take rows, WGSL stores columns.
		lines = append(lines, fmt.Sprintf("\treturn transpose(float%dx%d(%s));", t.MatrixCols(), t.MatrixRows(), strings.Join(parts, ", ")))
	}
	w.storageFuncs = append(w.storageFuncs, append(lines, "}", "")...)
	return name
}

func (w *pipeWriter) isRawStorageLHS(lhs shaderir.Expr, env *blockEnv) bool {
	if _, ok := w.storageRef(lhs, env); ok {
		return true
	}
	if lhs.Type == shaderir.FieldSelector && len(lhs.Exprs) >= 2 && lhs.Exprs[1].Type == shaderir.SwizzlingExpr {
		if r, ok := w.storageRef(lhs.Exprs[0], env); ok && r.typ.VectorElementCount() > 0 {
			return true
		}
	}
	if lhs.Type == shaderir.Index && len(lhs.Exprs) >= 2 {
		if r, ok := w.storageRef(lhs.Exprs[0], env); ok && r.typ.VectorElementCount() > 0 {
			return true
		}
	}
	return false
}

func (w *pipeWriter) emitStorageAssign(indent string, lhs, rhs shaderir.Expr, env *blockEnv) ([]string, bool) {
	if !w.isRawStorageLHS(lhs, env) {
		return nil, false
	}
	return w.emitStorageAssignExpr(indent, lhs, w.emitExpr(rhs, env), env)
}

func (w *pipeWriter) emitStorageAssignExpr(indent string, lhs shaderir.Expr, rhsExpr string, env *blockEnv) ([]string, bool) {
	if ref, ok := w.storageRef(lhs, env); ok {
		return []string{fmt.Sprintf("%s%s;", indent, w.storageStoreExpr(ref, rhsExpr))}, true
	}
	if lhs.Type == shaderir.FieldSelector && len(lhs.Exprs) >= 2 && lhs.Exprs[1].Type == shaderir.SwizzlingExpr {
		baseRef, ok := w.storageRef(lhs.Exprs[0], env)
		if !ok || baseRef.typ.VectorElementCount() <= 0 {
			return nil, false
		}
		swiz := lhs.Exprs[1].Swizzling
		scalarT := shaderir.Type{Main: baseRef.typ.Scalar()}
		if len(swiz) == 1 {
			comp := swizzleIndex(swiz[0])
			if comp < 0 {
				return nil, false
			}
			elemRef := baseRef
			elemRef.offset += comp * 4
			elemRef.typ = scalarT
			return []string{fmt.Sprintf("%s%s;", indent, w.storageStoreExpr(elemRef, rhsExpr))}, true
		}
		vecT := shaderir.Type{Main: shaderir.VectorOf(baseRef.typ.Scalar(), len(swiz))}
		lines := []string{indent + "{"}
		addrRef := baseRef
		if baseRef.dynamic != "" {
			lines = append(lines, fmt.Sprintf("%s\tuint __addr = %s;", indent, baseRef.address()))
			addrRef = storageRef{binding: baseRef.binding, dynamic: "__addr"}
		}
		lines = append(lines, fmt.Sprintf("%s\t%s __val = %s;", indent, w.typeStr(vecT), rhsExpr))
		const comps = "xyzw"
		for i := range len(swiz) {
			comp := swizzleIndex(swiz[i])
			if comp < 0 {
				return nil, false
			}
			elemRef := addrRef
			elemRef.offset += comp * 4
			elemRef.typ = scalarT
			lines = append(lines, fmt.Sprintf("%s\t%s;", indent, w.storageStoreExpr(elemRef, fmt.Sprintf("__val.%c", comps[i]))))
		}
		lines = append(lines, indent+"}")
		return lines, true
	}
	if lhs.Type == shaderir.Index && len(lhs.Exprs) >= 2 {
		baseRef, ok := w.storageRef(lhs.Exprs[0], env)
		if !ok || baseRef.typ.VectorElementCount() <= 0 {
			return nil, false
		}
		elemRef := baseRef
		elemRef.typ = shaderir.Type{Main: baseRef.typ.Scalar()}
		idx := lhs.Exprs[1]
		if idx.Type == shaderir.NumberExpr {
			if i, exact := constant.Int64Val(idx.Const); exact {
				elemRef.offset += int(i) * 4
				return []string{fmt.Sprintf("%s%s;", indent, w.storageStoreExpr(elemRef, rhsExpr))}, true
			}
		}
		term := fmt.Sprintf("uint(%s) * 4u", w.emitExpr(idx, env))
		if elemRef.dynamic == "" {
			elemRef.dynamic = term
		} else {
			elemRef.dynamic += " + " + term
		}
		return []string{fmt.Sprintf("%s%s;", indent, w.storageStoreExpr(elemRef, rhsExpr))}, true
	}
	return nil, false
}

func swizzleIndex(c byte) int {
	switch c {
	case 'x', 'r':
		return 0
	case 'y', 'g':
		return 1
	case 'z', 'b':
		return 2
	case 'w', 'a':
		return 3
	}
	return -1
}

func (w *pipeWriter) storageStoreExpr(r storageRef, val string) string {
	t := r.typ
	if t.Main == shaderir.Struct || t.Main == shaderir.Array || t.IsMatrix() {
		return fmt.Sprintf("%s(%s, %s)", w.storageStoreHelper(r.binding, t), r.address(), val)
	}
	suffix := [...]string{"", "", "2", "3", "4"}[max(t.VectorElementCount(), 1)]
	var bits string
	switch t.Scalar() {
	case shaderir.Float, shaderir.Int:
		bits = "asuint(" + val + ")"
	case shaderir.Uint:
		bits = val
	case shaderir.Bool:
		bits = fmt.Sprintf("((%s) ? 1u : 0u)", val)
	default:
		w.storageErr = fmt.Errorf("hlsl: cannot store %s into a storage buffer", t.String())
		return ""
	}
	return fmt.Sprintf("B%d.Store%s(%s, %s)", r.binding, suffix, r.address(), bits)
}

func (w *pipeWriter) storageStoreHelper(binding int, t shaderir.Type) string {
	if t.Main == shaderir.Array && t.Length == 0 {
		w.storageErr = fmt.Errorf("hlsl: cannot store a runtime-sized storage array as a value")
		return ""
	}
	key := storageHelperKey{binding: binding, typ: t.String(), store: true}
	if name, ok := w.storageHelpers[key]; ok {
		return name
	}
	name := fmt.Sprintf("__store_B%d_%d", binding, len(w.storageHelpers))
	w.storageHelpers[key] = name
	typ := w.typeStr(t)
	lines := []string{fmt.Sprintf("void %s(uint at, %s value) {", name, typ)}
	switch {
	case t.Main == shaderir.Struct:
		for i, field := range t.Sub {
			r := storageRef{binding: binding, typ: field, dynamic: "at", offset: t.StorageStructFieldOffset(i)}
			lines = append(lines, fmt.Sprintf("\t%s;", w.storageStoreExpr(r, fmt.Sprintf("value.M%d", i))))
		}
	case t.Main == shaderir.Array:
		elem := t.Sub[0]
		r := storageRef{binding: binding, typ: elem, dynamic: fmt.Sprintf("at + i * %du", elem.StorageStride())}
		lines = append(lines,
			fmt.Sprintf("\tfor (uint i = 0u; i < %du; ++i) {", t.Length),
			fmt.Sprintf("\t\t%s;", w.storageStoreExpr(r, "value[i]")),
			"\t}")
	case t.IsMatrix():
		col := storageMatrixColumn(t)
		for i := range t.MatrixCols() {
			r := storageRef{binding: binding, typ: col, dynamic: "at", offset: i * col.StorageStride()}
			lines = append(lines, fmt.Sprintf("\t%s;", w.storageStoreExpr(r, fmt.Sprintf("transpose(value)[%d]", i))))
		}
	}
	w.storageFuncs = append(w.storageFuncs, append(lines, "}", "")...)
	return name
}
