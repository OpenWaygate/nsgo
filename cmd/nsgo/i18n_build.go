package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/nsgo-dev/nsgo/internal/cldr"
	"golang.org/x/text/language"
)

// catalogSet is the catalogs of a build: the app's, those of the packages
// it compiles and those they supply.
type catalogSet struct {
	ctx    context.Context
	byPath map[string]*catalog // by import path
	order  []*catalog
	ds     diags
	// writable are the catalogs the tool writes: those of the main module.
	writable map[*catalog]bool
}

func newCatalogSet(ctx context.Context) *catalogSet {
	return &catalogSet{ctx: ctx, byPath: map[string]*catalog{}, writable: map[*catalog]bool{}}
}

// add loads the catalogs in dir, the package importPath.
func (cs *catalogSet) add(dir, importPath, source string, app bool) *catalog {
	if c := cs.byPath[importPath]; c != nil {
		return c
	}
	c, ds := loadCatalog(dir, source)
	c.importPath, c.app = importPath, app
	cs.ds = append(cs.ds, ds...)
	cs.byPath[importPath] = c
	cs.order = append(cs.order, c)
	return c
}

// goPackage is a package go list reports.
type goPackage struct {
	importPath, dir string
	main            bool     // in the main module
	standard        bool     // in the standard library
	err             string   // why it cannot be loaded, such as a module go.mod lacks
	embeds          []string // the files it embeds, relative to dir
	embedPatterns   []string // its //go:embed patterns, relative to dir
}

// goPackages lists pkgs, from dir, with -deps their dependencies too, as a build with tags sees them.
func goPackages(ctx context.Context, dir string, deps bool, tags []string, pkgs ...string) ([]goPackage, error) {
	args := append([]string{"list", "-e"}, tagsArgs(tags)...)
	args = append(args, "-f",
		"{{.ImportPath}}\t{{.Dir}}\t{{if .Module}}{{.Module.Main}}{{end}}\t{{.Standard}}\t{{join .EmbedPatterns \"\\x1f\"}}\t{{if .Error}}{{printf \"%q\" .Error.Err}}{{end}}{{range .EmbedFiles}}\t{{.}}{{end}}")
	if deps {
		args = append(args, "-deps")
	}
	cmd := exec.CommandContext(ctx, "go", append(args, pkgs...)...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %v\n%s", err, strings.TrimSpace(stderr.String()))
	}
	var list []goPackage
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, "\t")
		// A package without Go files yet has no directory. The last line's
		// empty patterns and error, trimmed, leave it fields short.
		if len(f) >= 4 {
			g := goPackage{importPath: f[0], dir: f[1], main: f[2] == "true", standard: f[3] == "true"}
			if len(f) >= 5 && f[4] != "" {
				g.embedPatterns = strings.Split(f[4], "\x1f")
			}
			if len(f) >= 6 {
				g.err, _ = strconv.Unquote(f[5])
				g.embeds = f[6:]
			}
			list = append(list, g)
		}
	}
	return list, nil
}

// appPackages is goPackages of patterns in the app's directory, with their dependencies, under the app's tags. When one comes from a module the app's go.mod or go.sum lacks, as after pasting an app that imports ui into a new module, it runs go mod tidy and lists them again, so the build that follows finds them.
func (p *project) appPackages(ctx context.Context, patterns ...string) ([]goPackage, error) {
	tags, err := goTags(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	pkgs, err := goPackages(ctx, p.Dir, true, tags, patterns...)
	if err != nil || !slices.ContainsFunc(pkgs, func(g goPackage) bool { return lacksModule(g.err) }) {
		return pkgs, err
	}
	if err := p.tidy(ctx); err != nil {
		return nil, err
	}
	return goPackages(ctx, p.Dir, true, tags, patterns...)
}

// nsgoModule is NSGo's module path.
const nsgoModule = "github.com/nsgo-dev/nsgo"

// tidy runs go mod tidy in the app's module.
func (p *project) tidy(ctx context.Context) error {
	stage(ctx, "running go mod tidy")
	cmd := exec.CommandContext(ctx, "go", "mod", "tidy")
	cmd.Dir = p.Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go mod tidy failed\n%s", strings.TrimSpace(string(out)))
	}
	detailIn(ctx, "ran go mod tidy for the modules the app's imports need")
	return nil
}

// lacksModule reports whether go list's error for a package says the main
// module's go.mod or go.sum lacks what provides it.
func lacksModule(err string) bool {
	return strings.Contains(err, "missing go.sum entry") || strings.Contains(err, "no required module provides package") ||
		strings.Contains(err, "updates to go.mod needed")
}

// catalogCanImport applies Go's module import-path rule: the last internal
// element limits imports to packages in the tree rooted at its parent.
func catalogCanImport(importer, imported string) bool {
	parent, terminal := strings.CutSuffix(imported, "/internal")
	if !terminal {
		var ok bool
		parent, _, ok = strings.CutLast(imported, "/internal/")
		if !ok {
			return imported != "internal" && !strings.HasPrefix(imported, "internal/")
		}
	}
	return importer == parent || strings.HasPrefix(importer, parent+"/")
}

func (cs *catalogSet) checkSupplyImport(c *catalog, f *catalogFile, s *supply) bool {
	if s.importPath == c.importPath {
		cs.ds.errorf(f.path, s.line, "supplies its own catalog; write the messages at the top level")
		return false
	}
	if !catalogCanImport(c.importPath, s.importPath) {
		cs.ds.errorf(f.path, s.line, "cannot supply %s: %s cannot import this internal package", s.importPath, c.importPath)
		return false
	}
	return true
}

// resolve finds the catalogs each catalog's files supply, loading those
// outside the set, and checks the supplied messages against them.
func (cs *catalogSet) resolve() {
	for i := 0; i < len(cs.order); i++ {
		c := cs.order[i]
		for _, f := range c.files {
			for _, s := range f.supplies {
				if !cs.checkSupplyImport(c, f, s) {
					continue
				}
				s.target = cs.byPath[s.importPath]
				if s.target == nil {
					pkgs, err := goPackages(cs.ctx, c.dir, false, nil, s.importPath)
					if err != nil || len(pkgs) == 0 || pkgs[0].dir == "" {
						cs.ds.errorf(f.path, s.line, "%s: no such package", s.importPath)
						continue
					}
					source, app, ok := generatedCatalog(pkgs[0].dir)
					if !ok {
						cs.ds.errorf(f.path, s.line, "%s has no catalogs nsgo wrote", s.importPath)
						continue
					}
					s.target = cs.add(pkgs[0].dir, s.importPath, source, app)
				}
				cs.checkSupply(f, s)
			}
		}
	}
}

func (cs *catalogSet) checkSupply(f *catalogFile, s *supply) {
	for _, key := range s.keys {
		m := s.msgs[key]
		params, ok := s.target.params[key]
		if !ok {
			cs.ds.errorf(f.path, m.line, "%s is not a message of %s", key, s.importPath)
			continue
		}
		checkTranslation(m, params, f.lang, f.path, &cs.ds)
	}
}

// checkCoverage warns when a dependency the app's catalog can import
// falls back to its source for messages in a language the app shows.
func (cs *catalogSet) checkCoverage(app *catalog) {
	if app == nil {
		return
	}
	type translations map[string]map[string]bool // language → keys with translations
	supplied := map[*catalog]translations{}
	for _, c := range cs.order {
		for _, f := range c.files {
			for _, s := range f.supplies {
				if s.target == nil {
					continue
				}
				if supplied[s.target] == nil {
					supplied[s.target] = translations{}
				}
				keys := supplied[s.target][f.lang]
				if keys == nil {
					keys = map[string]bool{}
					supplied[s.target][f.lang] = keys
				}
				for _, key := range s.keys {
					if coversMessage(s.msgs[key], s.target.params[key]) {
						keys[key] = true
					}
				}
			}
		}
	}
	appLangs := app.languages()
	for _, c := range cs.order {
		if c == app || len(c.keys) == 0 || !catalogCanImport(app.importPath, c.importPath) {
			continue
		}
		added := supplied[c]
		langs := c.languages()
		own := len(langs)
		for lang := range added {
			if c.files[lang] == nil {
				langs = append(langs, lang)
			}
		}
		slices.Sort(langs[own:])
		tags := make([]language.Tag, len(langs))
		for i, lang := range langs {
			tags[i] = language.Make(lang)
		}
		matcher := language.NewMatcher(tags)
		var lacking []string
		for _, lang := range appLangs {
			if cldr.IsPseudo(lang) {
				continue
			}
			_, i, confidence := matcher.Match(language.Make(lang))
			if confidence < language.High {
				lacking = append(lacking, lang)
				continue
			}
			missing := missingCatalogKeys(c, langs[i], added)
			switch len(missing) {
			case 0:
			case len(c.keys):
				lacking = append(lacking, lang)
			default:
				cs.ds.warnf(c.dir, 0, "in %s, falls back to %s for: %s; the app's catalogs can supply them under the key %s",
					lang, c.source, strings.Join(missing, ", "), c.importPath)
			}
		}
		if len(lacking) > 0 {
			cs.ds.warnf(c.dir, 0, "has no %s, so says %s there; the app's catalogs can supply it under the key %s",
				strings.Join(lacking, ", "), c.source, c.importPath)
		}
	}
}

// missingCatalogKeys follows the generated lookup from the matched
// language through its CLDR parents, before the final source fallback.
func missingCatalogKeys(c *catalog, matched string, supplied map[string]map[string]bool) []string {
	var chain []string
	for lang := matched; lang != ""; lang = cldr.ParentLocale(lang) {
		if lang == c.source {
			return nil
		}
		chain = append(chain, lang)
	}
	var missing []string
keys:
	for _, key := range c.keys {
		for _, lang := range chain {
			f := c.files[lang]
			if supplied[lang][key] || f != nil && coversMessage(f.msgs[key], c.params[key]) {
				continue keys
			}
		}
		missing = append(missing, key)
	}
	return missing
}

// coversMessage counts empty text as missing, like the generated lookup.
func coversMessage(m *catalogMessage, params []param) bool {
	return m != nil && (m.text != "" || len(params) != 0)
}

// write writes each writable catalog's generated code, reporting whether
// it wrote any, or with check only reports the ones out of date.
func (cs *catalogSet) write(check bool) (wrote bool, err error) {
	if err := cs.ds.err(); err != nil {
		return false, err
	}
	var stale []string
	for _, c := range cs.order {
		if !cs.writable[c] {
			continue
		}
		code, err := c.generate()
		if err != nil {
			return wrote, err
		}
		path := filepath.Join(c.dir, genFile)
		if old, err := os.ReadFile(path); err == nil && bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), code) {
			continue
		}
		if check {
			stale = append(stale, rel(path))
			continue
		}
		if err := os.WriteFile(path, code, 0o644); err != nil {
			return wrote, err
		}
		wrote = true
		done("wrote %s", rel(path))
	}
	if len(stale) > 0 {
		return wrote, fmt.Errorf("out of date: %s; nsgo dev, build, test or i18n writes them", strings.Join(stale, ", "))
	}
	return wrote, nil
}

// prepareCatalogs checks the catalogs of the packages patterns name and
// writes the generated code of those in the main module: the app's
// catalogs (nsgo.yaml's i18n) and every package of catalogs the packages
// compile. With check it only reports what is out of date.
func (p *project) prepareCatalogs(ctx context.Context, check bool, patterns ...string) error {
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	pkgs, err := p.appPackages(ctx, patterns...)
	if err != nil {
		return err
	}
	_, err = p.writeCatalogs(ctx, pkgs, check)
	return err
}

// writeCatalogs is prepareCatalogs on packages listed already, with their
// dependencies, reporting whether it wrote any code.
func (p *project) writeCatalogs(ctx context.Context, pkgs []goPackage, check bool) (bool, error) {
	type catalogRef struct {
		dir, importPath, source string
		app, writable, imported bool
	}
	var refs []catalogRef
	var appImport string
	if p.I18n.Dir != "" && hasCatalogs(p.I18n.Dir) {
		importPath, err := importPathOf(p.I18n.Dir)
		if err != nil {
			return false, err
		}
		appImport = importPath
		refs = append(refs, catalogRef{
			dir:        p.I18n.Dir,
			importPath: importPath,
			source:     p.I18n.Source,
			app:        true,
			writable:   true,
			imported:   slices.ContainsFunc(pkgs, func(g goPackage) bool { return g.importPath == importPath }),
		})
	}
	for _, g := range pkgs {
		if g.dir == "" || g.standard || appImport != "" && g.importPath == appImport {
			continue
		}
		if source, isApp, ok := generatedCatalog(g.dir); ok {
			refs = append(refs, catalogRef{
				dir:        g.dir,
				importPath: g.importPath,
				source:     source,
				app:        isApp,
				writable:   g.main,
				imported:   true,
			})
		}
	}
	if len(refs) == 0 {
		return false, nil
	}

	computeKey := func() (string, bool) {
		h := sha256.New()
		fmt.Fprintf(h, "%s\x00%s\x00%d\n", catalogCacheVersion, p.I18n.Coverage, len(refs))
		for _, r := range refs {
			digest, ok := hashCatalogDir(r.dir)
			if !ok {
				return "", false
			}
			fmt.Fprintf(h, "%s\x00%s\x00%s\x00%t\x00%t\x00%t\x00%s\n",
				r.dir, r.importPath, r.source, r.app, r.writable, r.imported, digest)
		}
		return hex.EncodeToString(h.Sum(nil)), true
	}

	if key, ok := computeKey(); ok {
		if entry, hit := loadCatalogCache(key); hit && entry.extraDirsMatch() {
			for _, w := range entry.Warnings {
				d := diag{path: rel(w.Path), line: w.Line, msg: w.Msg, warn: true}
				warn("%s", d)
			}
			return false, nil
		}
	}

	cs := newCatalogSet(ctx)
	var app *catalog
	refDirs := make(map[string]bool, len(refs))
	for _, r := range refs {
		refDirs[r.dir] = true
		c := cs.add(r.dir, r.importPath, r.source, r.app)
		if r.writable {
			cs.writable[c] = true
		}
		if r.app && app == nil && appImport == r.importPath {
			app = c
			if !r.imported {
				cs.ds.warnf(p.I18n.Dir, 0, "the app does not import %s, so shows English and supplies nothing; import it, as _ if it says nothing itself", app.importPath)
			}
		}
	}
	cs.resolve()
	if p.I18n.Coverage != "off" {
		cs.checkCoverage(app)
	}
	cs.ds.printWarnings()
	wrote, err := cs.write(check)
	if err != nil {
		return wrote, err
	}
	if key, ok := computeKey(); ok {
		entry := catalogCacheEntry{}
		for _, d := range cs.ds {
			if d.warn {
				entry.Warnings = append(entry.Warnings, catalogCachedWarning{
					Path: d.path,
					Line: d.line,
					Msg:  d.msg,
				})
			}
		}
		extraOK := true
		for _, c := range cs.order {
			if refDirs[c.dir] {
				continue
			}
			digest, ok := hashCatalogDir(c.dir)
			if !ok {
				extraOK = false
				break
			}
			entry.ExtraDirs = append(entry.ExtraDirs, catalogDirDigest{
				Dir:    c.dir,
				Digest: digest,
			})
		}
		if extraOK {
			saveCatalogCache(key, entry)
		}
	}
	return wrote, nil
}

const catalogCacheVersion = "v3"

type catalogCachedWarning struct {
	Path string `json:"p"`
	Line int    `json:"l,omitzero"`
	Msg  string `json:"m"`
}

type catalogDirDigest struct {
	Dir    string `json:"d"`
	Digest string `json:"h"`
}

type catalogCacheEntry struct {
	ExtraDirs []catalogDirDigest     `json:"e,omitempty"`
	Warnings  []catalogCachedWarning `json:"w,omitempty"`
}

func (e catalogCacheEntry) extraDirsMatch() bool {
	for _, d := range e.ExtraDirs {
		digest, ok := hashCatalogDir(d.Dir)
		if !ok || digest != d.Digest {
			return false
		}
	}
	return true
}

var catalogMemCache sync.Map // string -> catalogCacheEntry

func hashCatalogDir(dir string) (string, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name != genFile && !strings.HasSuffix(name, ".yaml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return "", false
		}
		// Normalize CRLF on genFile just as write() does so cache keys stay consistent.
		if name == genFile {
			data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		}
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(data))
		h.Write(data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

func catalogCachePath(key string) (string, bool) {
	cacheDir, err := os.UserCacheDir()
	if err != nil || cacheDir == "" {
		return "", false
	}
	return filepath.Join(cacheDir, "nsgo", "i18n-cache", catalogCacheVersion, key[:2], key+".json"), true
}

func loadCatalogCache(key string) (catalogCacheEntry, bool) {
	if v, ok := catalogMemCache.Load(key); ok {
		return v.(catalogCacheEntry), true
	}
	path, ok := catalogCachePath(key)
	if !ok {
		return catalogCacheEntry{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return catalogCacheEntry{}, false
	}
	var entry catalogCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return catalogCacheEntry{}, false
	}
	catalogMemCache.Store(key, entry)
	return entry, true
}

func saveCatalogCache(key string, entry catalogCacheEntry) {
	catalogMemCache.Store(key, entry)
	path, ok := catalogCachePath(key)
	if !ok {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
	}
}

// generateCatalog writes the generated code of the catalogs in dir, a
// package of its own: nsgo i18n, which go generate runs for a library's.
// Their source language is the one the generated code says, else source.
func generateCatalog(ctx context.Context, dir, source string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if !hasCatalogs(abs) {
		return fmt.Errorf("%s has no catalogs (*.yaml)", rel(abs))
	}
	importPath, err := importPathOf(abs)
	if err != nil {
		return err
	}
	isApp := false
	if s, a, ok := generatedCatalog(abs); ok {
		if source == "" {
			source = s
		}
		isApp = a
	}
	if source == "" {
		source = "en"
	}
	cs := newCatalogSet(ctx)
	c := cs.add(abs, importPath, source, isApp)
	cs.writable[c] = true
	cs.resolve()
	cs.ds.printWarnings()
	_, err = cs.write(false)
	return err
}

// importPathOf returns the import path of the package in dir, by its
// module's go.mod, which works before the package has Go files.
func importPathOf(dir string) (string, error) {
	for mod := dir; ; mod = filepath.Dir(mod) {
		data, err := os.ReadFile(filepath.Join(mod, "go.mod"))
		if err == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				if path, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
					path = strings.Trim(strings.TrimSpace(path), `"`)
					sub, err := filepath.Rel(mod, dir)
					if err != nil || sub == "." {
						return path, err
					}
					return path + "/" + filepath.ToSlash(sub), nil
				}
			}
			return "", fmt.Errorf("%s has no module line", filepath.Join(mod, "go.mod"))
		}
		if filepath.Dir(mod) == mod {
			return "", fmt.Errorf("%s is in no Go module", rel(dir))
		}
	}
}
