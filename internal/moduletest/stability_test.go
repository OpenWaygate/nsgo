package moduletest

import (
	"bytes"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type apiStabilityManifest struct {
	Version  int               `yaml:"version"`
	Packages map[string]string `yaml:"packages"`
}

// TestAPIStabilityManifest checks that api-stability.yaml classifies every
// public library package in the module as stable or experimental, names no
// missing or internal package, and agrees with Experimental: package doc
// comment markers (docs/architecture/api-stability.md).
func TestAPIStabilityManifest(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(moduleRoot, "api-stability.yaml"))
	if err != nil {
		t.Fatalf("read api-stability.yaml: %v", err)
	}
	var manifest apiStabilityManifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&manifest); err != nil {
		t.Fatalf("parse api-stability.yaml: %v", err)
	}
	if manifest.Version != 1 {
		t.Fatalf("api-stability.yaml version = %d, want 1", manifest.Version)
	}

	// Collect all public packages visible on this host from publicPackages(t)
	// as well as any public package directories in the module snapshot.
	discovered := map[string]bool{}
	for _, rel := range publicPackages(t) {
		if rel == "" {
			rel = "."
		}
		discovered[rel] = true
	}
	snap, err := loadModuleSnapshot()
	if err != nil {
		t.Fatalf("load module snapshot: %v", err)
	}
	for _, d := range snap.dirs {
		rel, ok := inModule(d.importPath)
		if !ok || !publicPackage(rel) {
			continue
		}
		if !dirHasLibraryGo(t, d.dir) {
			continue
		}
		if rel == "" {
			rel = "."
		}
		discovered[rel] = true
	}

	discoveredList := slices.Sorted(maps.Keys(discovered))

	for _, pkg := range discoveredList {
		if _, ok := manifest.Packages[pkg]; !ok {
			t.Errorf("public package %q is missing from api-stability.yaml", pkg)
		}
	}

	var manifestPkgs []string
	for pkg := range manifest.Packages {
		manifestPkgs = append(manifestPkgs, pkg)
	}
	slices.Sort(manifestPkgs)

	for _, pkg := range manifestPkgs {
		tier := manifest.Packages[pkg]
		if tier != "stable" && tier != "experimental" {
			t.Errorf("api-stability.yaml: package %q has unknown tier %q (want stable or experimental)", pkg, tier)
			continue
		}
		if !discovered[pkg] {
			t.Errorf("api-stability.yaml lists %q, which is not a public library package in this module", pkg)
			continue
		}
		marked := packageHasExperimentalDoc(t, pkg)
		if tier == "experimental" && !marked {
			t.Errorf("experimental package %q must carry an \"Experimental:\" line in its package doc comment", pkg)
		}
		if tier == "stable" && marked {
			t.Errorf("stable package %q carries an \"Experimental:\" package doc comment; update api-stability.yaml or remove the marker", pkg)
		}
	}
}

func dirHasLibraryGo(t *testing.T, dir string) bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if fileIsBuildIgnored(src) {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), src, parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", filepath.Join(dir, e.Name()), err)
		}
		if f.Name.Name != "main" && !strings.HasSuffix(f.Name.Name, "_test") {
			return true
		}
	}
	return false
}

func packageHasExperimentalDoc(t *testing.T, relPkg string) bool {
	t.Helper()
	dir := moduleRoot
	if relPkg != "." {
		dir = filepath.Join(moduleRoot, filepath.FromSlash(relPkg))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if fileIsBuildIgnored(src) {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), src, parser.ParseComments|parser.PackageClauseOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", filepath.Join(dir, e.Name()), err)
		}
		if f.Doc == nil {
			continue
		}
		for line := range strings.SplitSeq(f.Doc.Text(), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "Experimental:") {
				return true
			}
		}
	}
	return false
}

func fileIsBuildIgnored(src []byte) bool {
	for line := range strings.SplitSeq(string(src), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "package ") {
			return false
		}
		if constraint.IsGoBuild(trimmed) {
			expr, err := constraint.Parse(trimmed)
			if err != nil {
				continue
			}
			if tagExpr, ok := expr.(*constraint.TagExpr); ok && tagExpr.Tag == "ignore" {
				return true
			}
		}
	}
	return false
}
