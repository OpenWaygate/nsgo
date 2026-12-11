package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
)

// PackageAPI holds the canonical exported declaration snapshot of a Go package.
type PackageAPI struct {
	Funcs   map[string][]string     // name -> sorted unique canonical signatures
	Methods map[string][]MethodDecl // "Recv.Method" -> unique canonical method declarations
	Types   map[string][]TypeDecl   // name -> unique canonical type declarations
	Vars    map[string][]string     // name -> sorted unique canonical types
	Consts  map[string][]string     // name -> sorted unique canonical types
}

// MethodDecl describes an exported method on an exported receiver type.
type MethodDecl struct {
	RecvType  string
	Pointer   bool
	Name      string
	Signature string
}

// TypeDecl describes an exported type declaration.
type TypeDecl struct {
	Kind       string            // "alias", "struct", "interface", "other"
	TypeParams string            // canonical type params, e.g. "[T0 comparable]"
	Underlying string            // canonical type for "alias" and "other"
	Fields     map[string]string // exported struct fields (including exported embedded types)
	Methods    map[string]string // exported interface methods -> canonical signature
	Embedded   []string          // sorted canonical embedded interface types / type terms
	Sealed     bool              // interface has at least one unexported method
}

func newPackageAPI() *PackageAPI {
	return &PackageAPI{
		Funcs:   map[string][]string{},
		Methods: map[string][]MethodDecl{},
		Types:   map[string][]TypeDecl{},
		Vars:    map[string][]string{},
		Consts:  map[string][]string{},
	}
}

// extractPackageAPI parses the non-test Go source files of a single package
// and extracts its canonical exported API surface.
func extractPackageAPI(files map[string][]byte) (*PackageAPI, error) {
	api := newPackageAPI()
	names := slices.Sorted(maps.Keys(files))

	fset := token.NewFileSet()
	for _, name := range names {
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src := files[name]
		if isBuildIgnored(src) {
			continue
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		if f.Name.Name == "main" || strings.HasSuffix(f.Name.Name, "_test") {
			continue
		}
		ctx := fileFormatCtx{imports: collectImports(f)}
		extractFileAPI(api, f, ctx)
	}
	return api, nil
}

func collectImports(f *ast.File) map[string]string {
	m := map[string]string{}
	for _, imp := range f.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		var local string
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				continue
			}
			local = imp.Name.Name
		} else {
			local = defaultImportName(importPath)
		}
		m[local] = importPath
	}
	return m
}

func defaultImportName(importPath string) string {
	base := path.Base(importPath)
	// Handle semantic import versioning suffixes such as ".../yaml/v3".
	if len(base) >= 2 && base[0] == 'v' {
		if n, err := strconv.Atoi(base[1:]); err == nil && n >= 2 {
			parent := path.Base(path.Dir(importPath))
			if parent != "." && parent != "/" {
				return parent
			}
		}
	}
	return base
}

type fileFormatCtx struct {
	imports    map[string]string
	typeParams map[string]string
}

func (c fileFormatCtx) withTypeParams(list *ast.FieldList) (fileFormatCtx, string) {
	if list == nil || len(list.List) == 0 {
		return c, ""
	}
	next := fileFormatCtx{
		imports:    c.imports,
		typeParams: make(map[string]string, len(c.typeParams)+len(list.List)),
	}
	maps.Copy(next.typeParams, c.typeParams)
	idx := len(c.typeParams)
	var parts []string
	// Register all type parameter names first so mutually recursive constraints
	// (e.g. [S ~[]E, E any]) resolve consistently.
	type paramEntry struct {
		canonical  string
		constraint ast.Expr
	}
	var entries []paramEntry
	for _, field := range list.List {
		if len(field.Names) == 0 {
			canon := fmt.Sprintf("T%d", idx)
			idx++
			entries = append(entries, paramEntry{canonical: canon, constraint: field.Type})
			continue
		}
		for _, id := range field.Names {
			canon := fmt.Sprintf("T%d", idx)
			idx++
			next.typeParams[id.Name] = canon
			entries = append(entries, paramEntry{canonical: canon, constraint: field.Type})
		}
	}
	for _, e := range entries {
		parts = append(parts, e.canonical+" "+next.formatExpr(e.constraint))
	}
	return next, "[" + strings.Join(parts, ", ") + "]"
}

func (c fileFormatCtx) withReceiverTypeParams(names []string) fileFormatCtx {
	if len(names) == 0 {
		return c
	}
	next := fileFormatCtx{
		imports:    c.imports,
		typeParams: make(map[string]string, len(names)),
	}
	for i, name := range names {
		next.typeParams[name] = fmt.Sprintf("T%d", i)
	}
	return next
}

func extractFileAPI(api *PackageAPI, f *ast.File, ctx fileFormatCtx) {
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if !ast.IsExported(d.Name.Name) {
				continue
			}
			if d.Recv == nil || len(d.Recv.List) == 0 {
				fnCtx, tp := ctx.withTypeParams(d.Type.TypeParams)
				sig := "func" + tp + fnCtx.formatFuncSig(d.Type)
				api.Funcs[d.Name.Name] = addUniqueString(api.Funcs[d.Name.Name], sig)
				continue
			}
			recvType, ptr, recvParams := parseReceiver(d.Recv.List[0].Type)
			if recvType == "" || !ast.IsExported(recvType) {
				continue
			}
			mCtx := ctx.withReceiverTypeParams(recvParams)
			sig := mCtx.formatFuncSig(d.Type)
			key := recvType + "." + d.Name.Name
			md := MethodDecl{
				RecvType:  recvType,
				Pointer:   ptr,
				Name:      d.Name.Name,
				Signature: sig,
			}
			api.Methods[key] = addUniqueMethod(api.Methods[key], md)

		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || !ast.IsExported(ts.Name.Name) {
						continue
					}
					td := extractTypeDecl(ts, ctx)
					api.Types[ts.Name.Name] = addUniqueTypeDecl(api.Types[ts.Name.Name], td)
				}
			case token.VAR:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, id := range vs.Names {
						if !ast.IsExported(id.Name) {
							continue
						}
						typ := formatValueType(vs.Type, valueAt(vs.Values, i), ctx)
						api.Vars[id.Name] = addUniqueString(api.Vars[id.Name], typ)
					}
				}
			case token.CONST:
				var lastType ast.Expr
				var lastValues []ast.Expr
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					if vs.Type != nil || len(vs.Values) > 0 {
						lastType = vs.Type
						lastValues = vs.Values
					}
					for i, id := range vs.Names {
						if !ast.IsExported(id.Name) {
							continue
						}
						typ := formatValueType(lastType, valueAt(lastValues, i), ctx)
						api.Consts[id.Name] = addUniqueString(api.Consts[id.Name], typ)
					}
				}
			}
		}
	}
}

func valueAt(vals []ast.Expr, i int) ast.Expr {
	if i < len(vals) {
		return vals[i]
	}
	return nil
}

func formatValueType(explicit ast.Expr, init ast.Expr, ctx fileFormatCtx) string {
	if explicit != nil {
		return ctx.formatExpr(explicit)
	}
	return inferExprType(init, ctx)
}

// inferExprType infers a stable canonical type for common untyped var/const
// initializers (such as sentinel errors and composite literals) while returning
// "<inferred>" for arbitrary expressions so harmless implementation edits do
// not trigger false positives.
func inferExprType(expr ast.Expr, ctx fileFormatCtx) string {
	if expr == nil {
		return "<inferred>"
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		switch e.Kind {
		case token.STRING:
			return "string"
		case token.INT, token.FLOAT, token.IMAG, token.CHAR:
			return "<untyped-num>"
		}
	case *ast.Ident:
		if e.Name == "true" || e.Name == "false" {
			return "bool"
		}
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			if cl, ok := e.X.(*ast.CompositeLit); ok && cl.Type != nil {
				return "*" + ctx.formatExpr(cl.Type)
			}
		}
	case *ast.CompositeLit:
		if e.Type != nil {
			return ctx.formatExpr(e.Type)
		}
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				pkgPath := ctx.imports[id.Name]
				if (pkgPath == "errors" && sel.Sel.Name == "New") ||
					(pkgPath == "fmt" && sel.Sel.Name == "Errorf") {
					return "error"
				}
			}
		}
	}
	return "<inferred>"
}

func parseReceiver(expr ast.Expr) (baseType string, pointer bool, typeParams []string) {
	if star, ok := expr.(*ast.StarExpr); ok {
		pointer = true
		expr = star.X
	}
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name, pointer, nil
	case *ast.IndexExpr:
		if id, ok := e.X.(*ast.Ident); ok {
			if tp, ok := e.Index.(*ast.Ident); ok {
				return id.Name, pointer, []string{tp.Name}
			}
			return id.Name, pointer, nil
		}
	case *ast.IndexListExpr:
		if id, ok := e.X.(*ast.Ident); ok {
			var params []string
			for _, idx := range e.Indices {
				if tp, ok := idx.(*ast.Ident); ok {
					params = append(params, tp.Name)
				}
			}
			return id.Name, pointer, params
		}
	}
	return "", pointer, nil
}

func extractTypeDecl(ts *ast.TypeSpec, ctx fileFormatCtx) TypeDecl {
	tCtx, tp := ctx.withTypeParams(ts.TypeParams)
	if ts.Assign.IsValid() {
		return TypeDecl{
			Kind:       "alias",
			TypeParams: tp,
			Underlying: tCtx.formatExpr(ts.Type),
		}
	}
	switch underlying := ts.Type.(type) {
	case *ast.StructType:
		fields := map[string]string{}
		if underlying.Fields != nil {
			for _, field := range underlying.Fields.List {
				if len(field.Names) == 0 {
					if name := embeddedFieldName(field.Type); name != "" && ast.IsExported(name) {
						fields[name] = tCtx.formatExpr(field.Type)
					}
					continue
				}
				fieldType := tCtx.formatExpr(field.Type)
				for _, id := range field.Names {
					if ast.IsExported(id.Name) {
						fields[id.Name] = fieldType
					}
				}
			}
		}
		return TypeDecl{
			Kind:       "struct",
			TypeParams: tp,
			Fields:     fields,
		}
	case *ast.InterfaceType:
		methods := map[string]string{}
		var embedded []string
		sealed := false
		if underlying.Methods != nil {
			for _, field := range underlying.Methods.List {
				if len(field.Names) == 0 {
					embedded = append(embedded, tCtx.formatExpr(field.Type))
					continue
				}
				for _, id := range field.Names {
					if !ast.IsExported(id.Name) {
						sealed = true
						continue
					}
					if ft, ok := field.Type.(*ast.FuncType); ok {
						methods[id.Name] = tCtx.formatFuncSig(ft)
					} else {
						methods[id.Name] = tCtx.formatExpr(field.Type)
					}
				}
			}
		}
		slices.Sort(embedded)
		return TypeDecl{
			Kind:       "interface",
			TypeParams: tp,
			Methods:    methods,
			Embedded:   embedded,
			Sealed:     sealed,
		}
	default:
		return TypeDecl{
			Kind:       "other",
			TypeParams: tp,
			Underlying: tCtx.formatExpr(ts.Type),
		}
	}
}

func embeddedFieldName(expr ast.Expr) string {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	switch e := expr.(type) {
	case *ast.IndexExpr:
		return embeddedFieldName(e.X)
	case *ast.IndexListExpr:
		return embeddedFieldName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

func (c fileFormatCtx) formatFuncSig(ft *ast.FuncType) string {
	params := c.formatFieldTypes(ft.Params)
	results := c.formatFieldTypes(ft.Results)
	var b strings.Builder
	b.WriteByte('(')
	b.WriteString(strings.Join(params, ", "))
	b.WriteByte(')')
	switch len(results) {
	case 0:
	case 1:
		b.WriteByte(' ')
		b.WriteString(results[0])
	default:
		b.WriteString(" (")
		b.WriteString(strings.Join(results, ", "))
		b.WriteByte(')')
	}
	return b.String()
}

func (c fileFormatCtx) formatFieldTypes(list *ast.FieldList) []string {
	if list == nil {
		return nil
	}
	var out []string
	for _, field := range list.List {
		t := c.formatExpr(field.Type)
		n := max(len(field.Names), 1)
		for range n {
			out = append(out, t)
		}
	}
	return out
}

func (c fileFormatCtx) formatExpr(expr ast.Expr) string {
	if expr == nil {
		return ""
	}
	switch e := expr.(type) {
	case *ast.Ident:
		if canon, ok := c.typeParams[e.Name]; ok {
			return canon
		}
		switch e.Name {
		case "byte":
			return "uint8"
		case "rune":
			return "int32"
		default:
			return e.Name
		}
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok {
			if importPath, imported := c.imports[id.Name]; imported {
				return strconv.Quote(importPath) + "." + e.Sel.Name
			}
		}
		return c.formatExpr(e.X) + "." + e.Sel.Name
	case *ast.StarExpr:
		return "*" + c.formatExpr(e.X)
	case *ast.ArrayType:
		if e.Len == nil {
			return "[]" + c.formatExpr(e.Elt)
		}
		return "[" + c.formatExpr(e.Len) + "]" + c.formatExpr(e.Elt)
	case *ast.Ellipsis:
		return "..." + c.formatExpr(e.Elt)
	case *ast.MapType:
		return "map[" + c.formatExpr(e.Key) + "]" + c.formatExpr(e.Value)
	case *ast.ChanType:
		switch e.Dir {
		case ast.SEND:
			return "chan<- " + c.formatExpr(e.Value)
		case ast.RECV:
			return "<-chan " + c.formatExpr(e.Value)
		default:
			return "chan " + c.formatExpr(e.Value)
		}
	case *ast.FuncType:
		return "func" + c.formatFuncSig(e)
	case *ast.IndexExpr:
		return c.formatExpr(e.X) + "[" + c.formatExpr(e.Index) + "]"
	case *ast.IndexListExpr:
		var args []string
		for _, idx := range e.Indices {
			args = append(args, c.formatExpr(idx))
		}
		return c.formatExpr(e.X) + "[" + strings.Join(args, ", ") + "]"
	case *ast.InterfaceType:
		if e.Methods == nil || len(e.Methods.List) == 0 {
			return "any"
		}
		var parts []string
		for _, m := range e.Methods.List {
			if len(m.Names) == 0 {
				parts = append(parts, c.formatExpr(m.Type))
				continue
			}
			for _, id := range m.Names {
				if ft, ok := m.Type.(*ast.FuncType); ok {
					parts = append(parts, id.Name+c.formatFuncSig(ft))
				} else {
					parts = append(parts, id.Name+" "+c.formatExpr(m.Type))
				}
			}
		}
		slices.Sort(parts)
		return "interface{" + strings.Join(parts, "; ") + "}"
	case *ast.StructType:
		if e.Fields == nil || len(e.Fields.List) == 0 {
			return "struct{}"
		}
		var parts []string
		for _, f := range e.Fields.List {
			ft := c.formatExpr(f.Type)
			if len(f.Names) == 0 {
				parts = append(parts, ft)
				continue
			}
			for _, id := range f.Names {
				if ast.IsExported(id.Name) {
					parts = append(parts, id.Name+" "+ft)
				}
			}
		}
		return "struct{" + strings.Join(parts, "; ") + "}"
	case *ast.UnaryExpr:
		return e.Op.String() + c.formatExpr(e.X)
	case *ast.BinaryExpr:
		return c.formatExpr(e.X) + " " + e.Op.String() + " " + c.formatExpr(e.Y)
	case *ast.ParenExpr:
		return "(" + c.formatExpr(e.X) + ")"
	case *ast.BasicLit:
		return e.Value
	default:
		return fmt.Sprintf("%T", expr)
	}
}

func addUniqueString(list []string, val string) []string {
	if slices.Contains(list, val) {
		return list
	}
	list = append(list, val)
	slices.Sort(list)
	return list
}

func addUniqueMethod(list []MethodDecl, val MethodDecl) []MethodDecl {
	if slices.Contains(list, val) {
		return list
	}
	return append(list, val)
}

func addUniqueTypeDecl(list []TypeDecl, val TypeDecl) []TypeDecl {
	for _, existing := range list {
		if typeDeclsEqual(existing, val) {
			return list
		}
	}
	return append(list, val)
}

func typeDeclsEqual(a, b TypeDecl) bool {
	if a.Kind != b.Kind || a.TypeParams != b.TypeParams || a.Underlying != b.Underlying || a.Sealed != b.Sealed {
		return false
	}
	if !slices.Equal(a.Embedded, b.Embedded) {
		return false
	}
	if len(a.Fields) != len(b.Fields) || len(a.Methods) != len(b.Methods) {
		return false
	}
	for k, v := range a.Fields {
		if b.Fields[k] != v {
			return false
		}
	}
	for k, v := range a.Methods {
		if b.Methods[k] != v {
			return false
		}
	}
	return true
}
