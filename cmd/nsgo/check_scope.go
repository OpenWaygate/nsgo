package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"go/build"
	"go/build/constraint"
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

// checkIndex caches a module's Go package headers and module-local import graph so checkTargets can narrow redundant cross-target vet and go fix passes to packages whose active Go files or transitive module dependencies actually change for a target or tag overlay.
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
	name        string
	isTest      bool
	expr        constraint.Expr // parsed //go:build or AND of // +build lines, or nil when unconstrained
	fileTags    []string        // GOOS/GOARCH tags implied by the filename suffix, or nil when unconstrained
	fallbackHdr []byte          // non-nil only when header/constraint parsing failed; evaluated via MatchFile
	modImports  []string        // deduplicated module-local import paths
}

type pkgActive struct {
	prodSig     string
	testSig     string
	allSig      string
	prodImports []string
	testImports []string
}

// loadCheckIndex scans root's Go module packages once. It returns nil if root has no go.mod or cannot be walked, in which case callers fall back to full patterns.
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
			cf, uncertain := parseCheckFile(fset, fullPath, name, src, modPath)
			if uncertain {
				pkg.uncertain = true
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

func parseCheckFile(fset *token.FileSet, fullPath, name string, src []byte, modPath string) (checkFile, bool) {
	cf := checkFile{
		name:     name,
		isTest:   strings.HasSuffix(name, "_test.go"),
		fileTags: filenameBuildTags(name),
	}
	parsed, err := parser.ParseFile(fset, fullPath, src, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		cf.fallbackHdr = fallbackGoHeader(src)
		return cf, true
	}
	headerEnd := len(src)
	if tf := fset.File(parsed.Package); tf != nil {
		if off := tf.Offset(parsed.Package); off >= 0 && off <= len(src) {
			headerEnd = off
		}
	}
	expr, err := parseBuildConstraint(src[:headerEnd])
	if err != nil {
		cf.fallbackHdr = fallbackGoHeader(src)
		return cf, true
	}
	cf.expr = expr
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
	return cf, false
}

// parseBuildConstraint parses the leading //go:build line, or the AND of leading // +build lines before the last blank line in header, matching go/build's parseFileHeader and shouldBuild rules.
func parseBuildConstraint(header []byte) (constraint.Expr, error) {
	// go/build's import reader strips a leading UTF-8 BOM before parseFileHeader.
	header = bytes.TrimPrefix(header, []byte{0xef, 0xbb, 0xbf})
	var (
		end         int
		ended       bool
		inSlashStar bool
		goBuildLine []byte
	)
	p := header
Lines:
	for len(p) > 0 {
		line := p
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line, p = line[:i], p[i+1:]
		} else {
			p = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 && !ended {
			end = len(header) - len(p)
			continue Lines
		}
		if !bytes.HasPrefix(line, []byte("//")) {
			ended = true
		}
		if !inSlashStar && isGoBuildLine(line) {
			if goBuildLine != nil {
				return nil, errMultipleGoBuildConstraint
			}
			goBuildLine = line
		}
	Comments:
		for len(line) > 0 {
			if inSlashStar {
				if i := bytes.Index(line, []byte("*/")); i >= 0 {
					inSlashStar = false
					line = bytes.TrimSpace(line[i+2:])
					continue Comments
				}
				continue Lines
			}
			if bytes.HasPrefix(line, []byte("//")) {
				continue Lines
			}
			if bytes.HasPrefix(line, []byte("/*")) {
				inSlashStar = true
				line = bytes.TrimSpace(line[2:])
				continue Comments
			}
			break Lines
		}
	}
	if goBuildLine != nil {
		return constraint.Parse(string(goBuildLine))
	}
	var expr constraint.Expr
	for p := header[:end]; len(p) > 0; {
		line := p
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line, p = line[:i], p[i+1:]
		} else {
			p = nil
		}
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("//")) || !bytes.Contains(line, []byte("+build")) {
			continue
		}
		text := string(line)
		if !constraint.IsPlusBuild(text) {
			continue
		}
		next, err := constraint.Parse(text)
		if err != nil {
			continue
		}
		if expr == nil {
			expr = next
		} else {
			expr = &constraint.AndExpr{X: expr, Y: next}
		}
	}
	return expr, nil
}

var errMultipleGoBuildConstraint = errors.New("multiple //go:build comments")

func isGoBuildLine(line []byte) bool {
	rest, ok := bytes.CutPrefix(line, []byte("//go:build"))
	if !ok {
		return false
	}
	return len(rest) == 0 || len(bytes.TrimSpace(rest)) < len(rest)
}

// filenameBuildTags extracts the GOOS and/or GOARCH tags implied by Go's filename suffix rules (matching go/build.Context.goodOSArchFile).
func filenameBuildTags(name string) []string {
	name, _, _ = strings.Cut(name, ".")
	i := strings.IndexByte(name, '_')
	if i < 0 {
		return nil
	}
	l := strings.Split(name[i:], "_")
	if n := len(l); n > 0 && l[n-1] == "test" {
		l = l[:n-1]
	}
	n := len(l)
	if n >= 2 && knownOS[l[n-2]] && knownArch[l[n-1]] {
		return []string{l[n-2], l[n-1]}
	}
	if n >= 1 && (knownOS[l[n-1]] || knownArch[l[n-1]]) {
		return []string{l[n-1]}
	}
	return nil
}

// knownOS, unixOS and knownArch mirror Go's internal/syslist tables used by go/build for filename matching and the "unix" build tag.
var knownOS = map[string]bool{
	"aix":       true,
	"android":   true,
	"darwin":    true,
	"dragonfly": true,
	"freebsd":   true,
	"hurd":      true,
	"illumos":   true,
	"ios":       true,
	"js":        true,
	"linux":     true,
	"nacl":      true,
	"netbsd":    true,
	"openbsd":   true,
	"plan9":     true,
	"solaris":   true,
	"wasip1":    true,
	"windows":   true,
	"zos":       true,
}

var unixOS = map[string]bool{
	"aix":       true,
	"android":   true,
	"darwin":    true,
	"dragonfly": true,
	"freebsd":   true,
	"hurd":      true,
	"illumos":   true,
	"ios":       true,
	"linux":     true,
	"netbsd":    true,
	"openbsd":   true,
	"solaris":   true,
}

var knownArch = map[string]bool{
	"386":         true,
	"amd64":       true,
	"amd64p32":    true,
	"arm":         true,
	"armbe":       true,
	"arm64":       true,
	"arm64be":     true,
	"loong64":     true,
	"mips":        true,
	"mipsle":      true,
	"mips64":      true,
	"mips64le":    true,
	"mips64p32":   true,
	"mips64p32le": true,
	"ppc":         true,
	"ppc64":       true,
	"ppc64le":     true,
	"riscv":       true,
	"riscv64":     true,
	"s390":        true,
	"s390x":       true,
	"sparc":       true,
	"sparc64":     true,
	"wasm":        true,
}

// fallbackGoHeader retains the leading bytes of a file that failed to parse so go/build.Context.MatchFile can still evaluate its build constraints.
func fallbackGoHeader(src []byte) []byte {
	const maxHeader = 8192
	if len(src) > maxHeader {
		return bytes.Clone(src[:maxHeader])
	}
	return bytes.Clone(src)
}

func checkBuildContext(env, tags []string) (build.Context, map[string]bool, string) {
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
		ToolTags:    build.Default.ToolTags,
		ReleaseTags: build.Default.ReleaseTags,
		Compiler:    build.Default.Compiler,
		JoinPath:    filepath.Join,
	}
	tagSet := make(map[string]bool, 8+len(sortedTags)+len(bctx.ToolTags)+len(bctx.ReleaseTags))
	tagSet[goos] = true
	tagSet[goarch] = true
	if bctx.Compiler != "" {
		tagSet[bctx.Compiler] = true
	}
	if cgo {
		tagSet["cgo"] = true
	}
	switch goos {
	case "android":
		tagSet["linux"] = true
	case "illumos":
		tagSet["solaris"] = true
	case "ios":
		tagSet["darwin"] = true
	}
	if unixOS[goos] {
		tagSet["unix"] = true
	}
	for _, t := range sortedTags {
		tagSet[t] = true
	}
	for _, t := range bctx.ToolTags {
		tagSet[t] = true
	}
	for _, t := range bctx.ReleaseTags {
		tagSet[t] = true
	}
	return bctx, tagSet, key
}

// eval computes and memoizes every package's active files and module-local imports under env and effective build tags.
func (idx *checkIndex) eval(env, tags []string) map[string]pkgActive {
	bctx, tagSet, key := checkBuildContext(env, tags)
	idx.mu.Lock()
	if cached, ok := idx.evals[key]; ok {
		idx.mu.Unlock()
		return cached
	}
	idx.mu.Unlock()

	matchTag := func(tag string) bool {
		if tag == "boringcrypto" {
			tag = "goexperiment.boringcrypto"
		}
		return tagSet[tag]
	}
	var curHeader []byte
	bctx.OpenFile = func(string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(curHeader)), nil
	}

	res := make(map[string]pkgActive, len(idx.pkgs))
	for _, pkg := range idx.pkgs {
		var prodFiles, testFiles []string
		var prodImps, testImps []string
		for _, f := range pkg.files {
			match := true
			if f.fallbackHdr != nil {
				curHeader = f.fallbackHdr
				var err error
				match, err = bctx.MatchFile(pkg.relDir, f.name)
				if err != nil {
					// Conservatively include files whose build constraints errored so go vet reports them.
					match = true
				}
			} else {
				for _, ft := range f.fileTags {
					if !tagSet[ft] {
						match = false
						break
					}
				}
				if match && f.expr != nil {
					match = f.expr.Eval(matchTag)
				}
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

// hasActivePackages reports whether at least one package in the module has active Go files under env and tags.
func (idx *checkIndex) hasActivePackages(env, tags []string) bool {
	ev := idx.eval(env, tags)
	for _, pkg := range idx.pkgs {
		if pkg.uncertain || ev[pkg.relDir].allSig != "" {
			return true
		}
	}
	return false
}

// matchingPackages returns the packages in idx that match any of patterns (written relative to the module root, e.g. ".", "./internal/dev", "./...").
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

// affectedSet returns the import paths of the module's packages whose active Go files or transitive module-local dependencies differ between baseEval and targetEval. It always walks the whole module, never only a pass's scope, so a change in a package outside the scope, such as core under nsgotest, reaches the scoped packages that import it. Non-test changes propagate transitively through non-test imports and one hop into test imports; test-only changes affect only that package itself.
func (idx *checkIndex) affectedSet(baseEval, targetEval map[string]pkgActive) map[string]bool {
	prodChanged := map[string]bool{}
	anyChanged := map[string]bool{}
	revProd := map[string][]string{}
	revTest := map[string][]string{}

	for _, pkg := range idx.pkgs {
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

// fixKeys returns, for each package active under ev, a key that changes whenever the package's own active Go files or the active non-test files of any module-local package it transitively imports change, as go fix's analyzers read the dependencies' types and facts, such as their //go:fix inline directives.
func (idx *checkIndex) fixKeys(ev map[string]pkgActive) map[string]string {
	depSigs := make(map[string]string, len(idx.pkgs))
	var depSig func(importPath string) string
	depSig = func(importPath string) string {
		if sig, ok := depSigs[importPath]; ok {
			return sig
		}
		pkg := idx.byImport[importPath]
		if pkg == nil {
			depSigs[importPath] = ""
			return ""
		}
		a := ev[pkg.relDir]
		h := sha256.New()
		io.WriteString(h, a.prodSig)
		for _, imp := range a.prodImports {
			io.WriteString(h, "\x00"+imp+"\x00"+depSig(imp))
		}
		sig := hex.EncodeToString(h.Sum(nil))
		depSigs[importPath] = sig
		return sig
	}
	keys := make(map[string]string, len(idx.pkgs))
	for _, pkg := range idx.pkgs {
		a := ev[pkg.relDir]
		if a.allSig == "" {
			continue
		}
		h := sha256.New()
		io.WriteString(h, a.allSig)
		for _, imp := range slices.Concat(a.prodImports, a.testImports) {
			if imp == pkg.importPath {
				continue
			}
			io.WriteString(h, "\x00"+imp+"\x00"+depSig(imp))
		}
		keys[pkg.relDir] = hex.EncodeToString(h.Sum(nil))
	}
	return keys
}

// narrowPatterns returns the active package patterns within scopePatterns that belong to affected (or all of everySet when multiple affected sets are intersected). When every active package in scopePatterns is selected, allActive is true so callers can keep compact wildcard patterns like "./...".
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

// vetBaseTarget returns an active sibling target in active that shares target's exact build environment (GOOS, GOARCH, CGO_ENABLED, SDK and JSON overlay) so target only needs to vet packages affected by its extra build tags.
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
