package main

import (
	"bytes"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// checkIndex caches a module's Go package headers and module-local import graph
// so checkTargets can narrow redundant cross-target vet and go fix passes to
// packages whose active Go files or transitive module dependencies actually
// change for a target or tag overlay.
type checkIndex struct {
	root     string
	modPath  string
	pkgs     []*checkPkg
	byImport map[string]*checkPkg
	byRel    map[string]*checkPkg

	mu    sync.Mutex
	evals map[string]map[string]pkgActive
}

type checkPkg struct {
	relDir     string // "." or slash-separated path relative to root
	pattern    string // "." or "./" + relDir
	importPath string
	files      []checkFile
	uncertain  bool // true if any Go file in the package failed to read or parse headers
}

type checkFile struct {
	name       string
	isTest     bool
	header     []byte   // file prefix through package + imports for go/build.Context.MatchFile
	modImports []string // deduplicated module-local import paths
}

type pkgActive struct {
	prodSig     string
	testSig     string
	allSig      string
	prodImports []string
	testImports []string
}

// loadCheckIndex scans root's Go module packages once. It returns nil if root
// has no go.mod or cannot be walked, in which case callers fall back to full
// patterns.
func loadCheckIndex(root string) *checkIndex {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	modPath, err := importPathOf(absRoot)
	if err != nil || modPath == "" {
		return nil
	}
	idx := &checkIndex{
		root:     absRoot,
		modPath:  modPath,
		byImport: map[string]*checkPkg{},
		byRel:    map[string]*checkPkg{},
		evals:    map[string]map[string]pkgActive{},
	}
	fset := token.NewFileSet()
	err = filepath.WalkDir(absRoot, func(dirPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			return nil
		}
		if dirPath != absRoot {
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" || name == "node_modules" {
				return filepath.SkipDir
			}
			// Nested modules are excluded from the root module's ./... pattern.
			if _, err := os.Stat(filepath.Join(dirPath, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			return err
		}
		var goNames []string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				continue
			}
			goNames = append(goNames, name)
		}
		if len(goNames) == 0 {
			return nil
		}
		slices.Sort(goNames)
		relDir, err := filepath.Rel(absRoot, dirPath)
		if err != nil {
			return err
		}
		relDir = filepath.ToSlash(relDir)
		pattern := "."
		impPath := modPath
		if relDir != "." {
			pattern = "./" + relDir
			impPath = modPath + "/" + relDir
		}
		pkg := &checkPkg{
			relDir:     relDir,
			pattern:    pattern,
			importPath: impPath,
			files:      make([]checkFile, 0, len(goNames)),
		}
		for _, name := range goNames {
			fullPath := filepath.Join(dirPath, name)
			src, err := os.ReadFile(fullPath)
			if err != nil {
				pkg.uncertain = true
				continue
			}
			cf := parseCheckFile(fset, fullPath, name, src, modPath)
			if cf.header == nil {
				pkg.uncertain = true
				cf.header = fallbackGoHeader(src)
			}
			pkg.files = append(pkg.files, cf)
		}
		idx.pkgs = append(idx.pkgs, pkg)
		idx.byImport[impPath] = pkg
		idx.byRel[relDir] = pkg
		return nil
	})
	if err != nil {
		return nil
	}
	slices.SortFunc(idx.pkgs, func(a, b *checkPkg) int {
		return strings.Compare(a.relDir, b.relDir)
	})
	return idx
}

func parseCheckFile(fset *token.FileSet, fullPath, name string, src []byte, modPath string) checkFile {
	cf := checkFile{
		name:   name,
		isTest: strings.HasSuffix(name, "_test.go"),
	}
	parsed, err := parser.ParseFile(fset, fullPath, src, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		return cf
	}
	end := len(src)
	if tf := fset.File(parsed.Package); tf != nil {
		lastPos := parsed.Name.End()
		for _, decl := range parsed.Decls {
			if decl.End() > lastPos {
				lastPos = decl.End()
			}
		}
		if off := tf.Offset(lastPos); off > 0 && off < len(src) {
			end = off
			// Include the trailing newline if present so MatchFile sees a clean line end.
			if src[end] == '\n' {
				end++
			}
		}
	}
	// Copy only the header slice so the full source buffer can be garbage-collected.
	cf.header = bytes.Clone(src[:end])
	if len(parsed.Imports) > 0 {
		var imps []string
		for _, spec := range parsed.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			if imp == modPath || strings.HasPrefix(imp, modPath+"/") {
				imps = append(imps, imp)
			}
		}
		if len(imps) > 0 {
			slices.Sort(imps)
			cf.modImports = slices.Compact(imps)
		}
	}
	return cf
}

// fallbackGoHeader retains the leading bytes of a file that failed to parse so
// go/build.Context.MatchFile can still evaluate its build constraints.
func fallbackGoHeader(src []byte) []byte {
	const maxHeader = 8192
	if len(src) > maxHeader {
		return bytes.Clone(src[:maxHeader])
	}
	return bytes.Clone(src)
}

func checkBuildContext(env, tags []string) (build.Context, string) {
	goos := lastEnvValue(env, "GOOS")
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := lastEnvValue(env, "GOARCH")
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	cgo := false
	switch lastEnvValue(env, "CGO_ENABLED") {
	case "1":
		cgo = true
	case "0":
		cgo = false
	default:
		if goos != "js" && goos != "wasip1" && goos == runtime.GOOS && goarch == runtime.GOARCH {
			cgo = build.Default.CgoEnabled
		}
	}
	sortedTags := slices.Clone(tags)
	slices.Sort(sortedTags)
	sortedTags = slices.Compact(sortedTags)
	key := goos + "\x00" + goarch + "\x00" + strconv.FormatBool(cgo) + "\x00" + strings.Join(sortedTags, ",")
	bctx := build.Context{
		GOARCH:      goarch,
		GOOS:        goos,
		CgoEnabled:  cgo,
		BuildTags:   sortedTags,
		ReleaseTags: build.Default.ReleaseTags,
		Compiler:    build.Default.Compiler,
		JoinPath:    filepath.Join,
	}
	return bctx, key
}

// eval computes and memoizes every package's active files and module-local
// imports under env and effective build tags.
func (idx *checkIndex) eval(env, tags []string) map[string]pkgActive {
	bctx, key := checkBuildContext(env, tags)
	idx.mu.Lock()
	if cached, ok := idx.evals[key]; ok {
		idx.mu.Unlock()
		return cached
	}
	idx.mu.Unlock()

	res := make(map[string]pkgActive, len(idx.pkgs))
	for _, pkg := range idx.pkgs {
		var prodFiles, testFiles []string
		var prodImps, testImps []string
		for _, f := range pkg.files {
			header := f.header
			bctx.OpenFile = func(string) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(header)), nil
			}
			match, err := bctx.MatchFile(pkg.relDir, f.name)
			if err != nil {
				// Conservatively include files whose build constraints errored so go vet reports them.
				match = true
			}
			if !match {
				continue
			}
			if f.isTest {
				testFiles = append(testFiles, f.name)
				testImps = append(testImps, f.modImports...)
			} else {
				prodFiles = append(prodFiles, f.name)
				prodImps = append(prodImps, f.modImports...)
			}
		}
		if len(prodImps) > 1 {
			slices.Sort(prodImps)
			prodImps = slices.Compact(prodImps)
		}
		if len(testImps) > 1 {
			slices.Sort(testImps)
			testImps = slices.Compact(testImps)
		}
		prodSig := strings.Join(prodFiles, "\n")
		testSig := strings.Join(testFiles, "\n")
		allSig := prodSig
		if testSig != "" {
			if allSig != "" {
				allSig += "\x00" + testSig
			} else {
				allSig = "\x00" + testSig
			}
		}
		res[pkg.relDir] = pkgActive{
			prodSig:     prodSig,
			testSig:     testSig,
			allSig:      allSig,
			prodImports: prodImps,
			testImports: testImps,
		}
	}

	idx.mu.Lock()
	idx.evals[key] = res
	idx.mu.Unlock()
	return res
}

// hasActivePackages reports whether at least one package in the module has
// active Go files under env and tags.
func (idx *checkIndex) hasActivePackages(env, tags []string) bool {
	ev := idx.eval(env, tags)
	for _, pkg := range idx.pkgs {
		if pkg.uncertain || ev[pkg.relDir].allSig != "" {
			return true
		}
	}
	return false
}

// matchingPackages returns the packages in idx that match any of patterns
// (written relative to the module root, e.g. ".", "./internal/dev", "./...").
func (idx *checkIndex) matchingPackages(patterns []string) []*checkPkg {
	seen := make(map[string]bool, len(idx.pkgs))
	var out []*checkPkg
	for _, pattern := range patterns {
		dir, recursive := strings.CutSuffix(pattern, "/...")
		dir = path.Clean(dir)
		if !recursive {
			if pkg, ok := idx.byRel[dir]; ok && !seen[pkg.relDir] {
				seen[pkg.relDir] = true
				out = append(out, pkg)
			}
			continue
		}
		for _, pkg := range idx.pkgs {
			if seen[pkg.relDir] {
				continue
			}
			if dir == "." || pkg.relDir == dir || strings.HasPrefix(pkg.relDir, dir+"/") {
				seen[pkg.relDir] = true
				out = append(out, pkg)
			}
		}
	}
	return out
}

// affectedSet returns the import paths of packages in candidates whose active
// Go files or transitive module-local dependencies within candidates differ
// between baseEval and targetEval. Non-test changes propagate transitively
// through non-test imports and one hop into test imports; test-only changes
// affect only that package itself.
func (idx *checkIndex) affectedSet(candidates []*checkPkg, baseEval, targetEval map[string]pkgActive) map[string]bool {
	prodChanged := map[string]bool{}
	anyChanged := map[string]bool{}
	revProd := map[string][]string{}
	revTest := map[string][]string{}

	for _, pkg := range candidates {
		b := baseEval[pkg.relDir]
		t := targetEval[pkg.relDir]
		if pkg.uncertain || b.prodSig != t.prodSig {
			prodChanged[pkg.importPath] = true
			anyChanged[pkg.importPath] = true
		} else if b.testSig != t.testSig {
			anyChanged[pkg.importPath] = true
		}
		for _, imp := range t.prodImports {
			revProd[imp] = append(revProd[imp], pkg.importPath)
		}
		for _, imp := range t.testImports {
			revTest[imp] = append(revTest[imp], pkg.importPath)
		}
	}

	prodAffected := make(map[string]bool, len(prodChanged))
	stack := make([]string, 0, len(prodChanged))
	for imp := range prodChanged {
		prodAffected[imp] = true
		stack = append(stack, imp)
	}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, parent := range revProd[cur] {
			if !prodAffected[parent] {
				prodAffected[parent] = true
				stack = append(stack, parent)
			}
		}
	}

	affected := make(map[string]bool, len(anyChanged)+len(prodAffected))
	for imp := range anyChanged {
		affected[imp] = true
	}
	for imp := range prodAffected {
		affected[imp] = true
		for _, parent := range revTest[imp] {
			affected[parent] = true
		}
	}
	return affected
}

// narrowPatterns returns the active package patterns within scopePatterns that
// belong to affected (or all of everySet when multiple affected sets are
// intersected). When every active package in scopePatterns is selected,
// allActive is true so callers can keep compact wildcard patterns like "./...".
func (idx *checkIndex) narrowPatterns(targetEval map[string]pkgActive, scopePatterns []string, affectedSets ...map[string]bool) (patterns []string, allActive bool) {
	candidates := idx.matchingPackages(scopePatterns)
	activeCount := 0
	for _, pkg := range candidates {
		if !pkg.uncertain && targetEval[pkg.relDir].allSig == "" {
			continue
		}
		activeCount++
		keep := pkg.uncertain
		if !keep {
			keep = true
			for _, set := range affectedSets {
				if !set[pkg.importPath] {
					keep = false
					break
				}
			}
		}
		if keep {
			patterns = append(patterns, pkg.pattern)
		}
	}
	return patterns, activeCount > 0 && len(patterns) == activeCount
}

// vetBaseTarget returns an active sibling target in active that shares target's
// exact build environment (GOOS, GOARCH, CGO_ENABLED, SDK and JSON overlay) so
// target only needs to vet packages affected by its extra build tags.
func vetBaseTarget(name string, active []string) string {
	has := func(candidate string) bool {
		return candidate != name && slices.Contains(active, candidate)
	}
	if name == "macos_universal" && has("macos_arm64") {
		return "macos_arm64"
	}
	if base, ok := strings.CutPrefix(name, "tui_"); ok && has(base) {
		return base
	}
	if name == "harmonyos" && has("web") {
		return "web"
	}
	if strings.HasPrefix(name, "miniprogram_") {
		for _, candidate := range active {
			if candidate == name {
				break
			}
			if strings.HasPrefix(candidate, "miniprogram_") {
				return candidate
			}
		}
	}
	if strings.HasPrefix(name, "minigame_") {
		for _, candidate := range active {
			if candidate == name {
				break
			}
			if strings.HasPrefix(candidate, "minigame_") {
				return candidate
			}
		}
		for _, candidate := range active {
			if strings.HasPrefix(candidate, "miniprogram_") {
				return candidate
			}
		}
	}
	return ""
}
