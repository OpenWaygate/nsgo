package main

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Change describes a single exported API difference in a package.
type Change struct {
	Package  string
	Tier     Tier
	Breaking bool
	Message  string
}

func (c Change) String() string {
	kind := "additive"
	if c.Breaking {
		kind = "breaking"
	}
	return fmt.Sprintf("[%s/%s] %s: %s", c.Tier, kind, c.Package, c.Message)
}

// DiffResult groups all detected API changes across compared packages.
type DiffResult struct {
	Breaking     []Change // breaking changes in stable packages (or removed/downgraded stable packages)
	Additive     []Change // compatible additions in stable packages
	Experimental []Change // any changes in experimental packages (informational)
}

func (r *DiffResult) sort() {
	cmpChange := func(a, b Change) int {
		if c := cmp.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		if a.Breaking != b.Breaking {
			if a.Breaking {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Message, b.Message)
	}
	slices.SortFunc(r.Breaking, cmpChange)
	slices.SortFunc(r.Additive, cmpChange)
	slices.SortFunc(r.Experimental, cmpChange)
}

// diffPackageAPI compares oldAPI and newAPI for pkg and returns breaking and
// additive changes.
func diffPackageAPI(pkg string, tier Tier, oldAPI, newAPI *PackageAPI) (breaking, additive []Change) {
	if oldAPI == nil {
		oldAPI = newPackageAPI()
	}
	if newAPI == nil {
		newAPI = newPackageAPI()
	}
	addBreak := func(format string, args ...any) {
		breaking = append(breaking, Change{
			Package:  pkg,
			Tier:     tier,
			Breaking: true,
			Message:  fmt.Sprintf(format, args...),
		})
	}
	addCompat := func(format string, args ...any) {
		additive = append(additive, Change{
			Package:  pkg,
			Tier:     tier,
			Breaking: false,
			Message:  fmt.Sprintf(format, args...),
		})
	}

	// Functions
	for _, name := range sortedKeys(oldAPI.Funcs) {
		oldSigs := oldAPI.Funcs[name]
		newSigs, ok := newAPI.Funcs[name]
		if !ok {
			addBreak("removed func %s", name)
			continue
		}
		for _, osig := range oldSigs {
			if !slices.Contains(newSigs, osig) {
				addBreak("changed func %s: %s -> %s", name, osig, strings.Join(newSigs, " | "))
			}
		}
	}
	for _, name := range sortedKeys(newAPI.Funcs) {
		if _, ok := oldAPI.Funcs[name]; !ok {
			addCompat("added func %s", name)
		}
	}

	// Methods
	for _, key := range sortedKeys(oldAPI.Methods) {
		oldMethods := oldAPI.Methods[key]
		newMethods, ok := newAPI.Methods[key]
		if !ok {
			addBreak("removed method %s", key)
			continue
		}
		for _, om := range oldMethods {
			matched := false
			var mismatchReason string
			for _, nm := range newMethods {
				if om.Signature == nm.Signature {
					if !om.Pointer && nm.Pointer {
						mismatchReason = fmt.Sprintf("changed method %s receiver from value (%s) to pointer (*%s)", key, om.RecvType, nm.RecvType)
						continue
					}
					// Identical signature with same receiver or widened (*T -> T) is compatible.
					matched = true
					break
				}
			}
			if !matched {
				if mismatchReason != "" {
					addBreak("%s", mismatchReason)
				} else {
					addBreak("changed method %s: %s -> %s", key, formatMethodSigs(oldMethods), formatMethodSigs(newMethods))
				}
			}
		}
	}
	for _, key := range sortedKeys(newAPI.Methods) {
		if _, ok := oldAPI.Methods[key]; !ok {
			addCompat("added method %s", key)
		}
	}

	// Types
	for _, name := range sortedKeys(oldAPI.Types) {
		oldDecls := oldAPI.Types[name]
		newDecls, ok := newAPI.Types[name]
		if !ok {
			addBreak("removed type %s", name)
			continue
		}
		if len(oldDecls) == 1 && len(newDecls) == 1 {
			tb, ta := diffTypeDecl(pkg, tier, name, oldDecls[0], newDecls[0])
			breaking = append(breaking, tb...)
			additive = append(additive, ta...)
			continue
		}
		// Multi-variant (build-tagged) type declarations: every old variant
		// must have a compatible counterpart in newDecls.
		for _, od := range oldDecls {
			compat := false
			for _, nd := range newDecls {
				tb, _ := diffTypeDecl(pkg, tier, name, od, nd)
				if len(tb) == 0 {
					compat = true
					break
				}
			}
			if !compat {
				addBreak("changed build-tagged type %s", name)
			}
		}
	}
	for _, name := range sortedKeys(newAPI.Types) {
		if _, ok := oldAPI.Types[name]; !ok {
			addCompat("added type %s", name)
		}
	}

	// Vars
	for _, name := range sortedKeys(oldAPI.Vars) {
		oldTypes := oldAPI.Vars[name]
		newTypes, ok := newAPI.Vars[name]
		if !ok {
			addBreak("removed var %s", name)
			continue
		}
		for _, ot := range oldTypes {
			if ot == "<inferred>" {
				continue
			}
			if !slices.Contains(newTypes, ot) {
				addBreak("changed var %s: %s -> %s", name, ot, strings.Join(newTypes, " | "))
			}
		}
	}
	for _, name := range sortedKeys(newAPI.Vars) {
		if _, ok := oldAPI.Vars[name]; !ok {
			addCompat("added var %s", name)
		}
	}

	// Consts
	for _, name := range sortedKeys(oldAPI.Consts) {
		oldTypes := oldAPI.Consts[name]
		newTypes, ok := newAPI.Consts[name]
		if !ok {
			addBreak("removed const %s", name)
			continue
		}
		for _, ot := range oldTypes {
			if ot == "<inferred>" {
				continue
			}
			if !slices.Contains(newTypes, ot) {
				addBreak("changed const %s: %s -> %s", name, ot, strings.Join(newTypes, " | "))
			}
		}
	}
	for _, name := range sortedKeys(newAPI.Consts) {
		if _, ok := oldAPI.Consts[name]; !ok {
			addCompat("added const %s", name)
		}
	}

	return breaking, additive
}

func diffTypeDecl(pkg string, tier Tier, name string, oldT, newT TypeDecl) (breaking, additive []Change) {
	addBreak := func(format string, args ...any) {
		breaking = append(breaking, Change{
			Package:  pkg,
			Tier:     tier,
			Breaking: true,
			Message:  fmt.Sprintf(format, args...),
		})
	}
	addCompat := func(format string, args ...any) {
		additive = append(additive, Change{
			Package:  pkg,
			Tier:     tier,
			Breaking: false,
			Message:  fmt.Sprintf(format, args...),
		})
	}

	if oldT.Kind != newT.Kind {
		addBreak("changed type %s from %s to %s", name, oldT.Kind, newT.Kind)
		return breaking, additive
	}
	if oldT.TypeParams != newT.TypeParams {
		addBreak("changed type parameters of %s: %s -> %s", name, oldT.TypeParams, newT.TypeParams)
	}

	switch oldT.Kind {
	case "alias", "other":
		if oldT.Underlying != newT.Underlying {
			addBreak("changed type %s: %s -> %s", name, oldT.Underlying, newT.Underlying)
		}
	case "struct":
		for _, field := range sortedKeys(oldT.Fields) {
			oldFT := oldT.Fields[field]
			newFT, ok := newT.Fields[field]
			if !ok {
				addBreak("removed field %s.%s", name, field)
				continue
			}
			if oldFT != newFT {
				addBreak("changed field %s.%s: %s -> %s", name, field, oldFT, newFT)
			}
		}
		for _, field := range sortedKeys(newT.Fields) {
			if _, ok := oldT.Fields[field]; !ok {
				addCompat("added field %s.%s", name, field)
			}
		}
	case "interface":
		if !oldT.Sealed && newT.Sealed {
			addBreak("sealed previously open interface %s", name)
		}
		for _, m := range sortedKeys(oldT.Methods) {
			oldSig := oldT.Methods[m]
			newSig, ok := newT.Methods[m]
			if !ok {
				addBreak("removed interface method %s.%s", name, m)
				continue
			}
			if oldSig != newSig {
				addBreak("changed interface method %s.%s: %s -> %s", name, m, oldSig, newSig)
			}
		}
		for _, m := range sortedKeys(newT.Methods) {
			if _, ok := oldT.Methods[m]; !ok {
				if oldT.Sealed {
					addCompat("added method %s.%s to sealed interface %s", name, m, name)
				} else {
					addBreak("added method %s.%s to open interface %s", name, m, name)
				}
			}
		}
		for _, emb := range oldT.Embedded {
			if !slices.Contains(newT.Embedded, emb) {
				addBreak("removed embedded %s from interface %s", emb, name)
			}
		}
		for _, emb := range newT.Embedded {
			if !slices.Contains(oldT.Embedded, emb) {
				if oldT.Sealed {
					addCompat("added embedded %s to sealed interface %s", emb, name)
				} else {
					addBreak("added embedded %s to open interface %s", emb, name)
				}
			}
		}
	}
	return breaking, additive
}

func formatMethodSigs(methods []MethodDecl) string {
	parts := make([]string, 0, len(methods))
	for _, m := range methods {
		recv := m.RecvType
		if m.Pointer {
			recv = "*" + recv
		}
		parts = append(parts, "("+recv+")"+m.Signature)
	}
	slices.Sort(parts)
	return strings.Join(parts, " | ")
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}
