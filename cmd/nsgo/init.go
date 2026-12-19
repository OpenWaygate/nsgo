package main

import (
	"cmp"
	"context"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"

	projectcfg "github.com/nsgo-dev/nsgo/project"
)

// templates are the apps nsgo init writes of its own: a Go app. Others are
// module templates, such as NSGo's own (nsgoTemplates), NSGo Game's and
// nsgo-tsx's (init_module.go).
var templates = []string{"go"}

type initData struct{ Name, ID, Module, Slug string }

// stdModules is the standard library's import paths, as the go tool lists them.
var stdModules = sync.OnceValue(func() []string {
	out, err := exec.Command("go", "list", "std").Output()
	if err != nil {
		return nil
	}
	return strings.Fields(string(out))
})

// moduleCollidesWithStd reports whether path is a standard library package or a prefix of one, which an app's module path cannot be.
func moduleCollidesWithStd(path string) bool {
	for _, std := range stdModules() {
		if std == path || strings.HasPrefix(std, path+"/") {
			return true
		}
	}
	return false
}

// initApp writes a new app of template kind into dir: nsgo.yaml, a main package, tests and a .gitignore for what the tool writes. Outside any module, or with -module, it writes the app's go.mod too, and completeModule then makes the module build. A .gitignore already in dir, such as a repository's own, is kept, with a warning naming the entries it lacks.
func initApp(ctx context.Context, dir, name, module, kind string) error {
	if name == "" {
		var err error
		if name, err = dirAppName(dir); err != nil {
			return err
		}
	}
	if !regexp.MustCompile(`^[A-Za-z][A-Za-z0-9 _-]*$`).MatchString(name) {
		return fmt.Errorf("init: %q is not an app name; use letters, digits, spaces, - and _", name)
	}
	if _, err := os.Stat(filepath.Join(dir, manifestFileName)); err == nil {
		return fmt.Errorf("init: %s already has an nsgo.yaml", rel(dir))
	}
	id := "dev.nsgo." + strings.ToLower(regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(name, ""))
	slug := strings.Trim(strings.ToLower(regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(name, "-")), "-")
	if module != "" && moduleCollidesWithStd(module) {
		return fmt.Errorf("init: module path %q is a standard library package; pass -module with a path of your own, such as example.com/%s", module, slug)
	}
	data := initData{name, id, module, slug}
	// The go.mod of the module dir is in, found before init writes one of its own.
	enclosing, err := enclosingGoMod(dir)
	if err != nil {
		return err
	}
	if !slices.Contains(templates, kind) {
		return initModuleTemplate(ctx, dir, kind, data, enclosing)
	}
	newModule := module != "" || enclosing == ""
	if newModule {
		data.Module = cmp.Or(module, defaultModule(slug))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	files := map[string]*template.Template{manifestFileName: initYAML, "app.go": initApp_, "app_test.go": initTest, ".gitignore": initIgnore}
	if newModule {
		files["go.mod"] = initMod
	}
	ignore := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(ignore); err == nil {
		delete(files, ".gitignore")
	} else {
		ignore = ""
	}
	names := slices.Sorted(maps.Keys(files))
	for _, file := range names {
		if _, err := os.Stat(filepath.Join(dir, file)); err == nil {
			return fmt.Errorf("init: %s exists", rel(filepath.Join(dir, file)))
		}
	}
	for _, file := range names {
		t := files[file]
		f, err := os.OpenFile(filepath.Join(dir, file), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return err
		}
		err = t.Execute(f, data)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		done("create %s", rel(filepath.Join(dir, file)))
	}
	if ignore != "" {
		// The check is advisory: the app is already written, so an unreadable .gitignore only warns rather than failing an init a rerun would refuse.
		if lacks, err := gitignoreLacks(ignore); err != nil {
			warn("%s is kept and could not be checked for .nsgo/ and dist/: %v", rel(ignore), err)
		} else if len(lacks) > 0 {
			warn("%s is kept and does not ignore %s, which nsgo writes", rel(ignore), strings.Join(lacks, " or "))
		}
	}
	// The built-in template imports nothing but NSGo and the standard library, so it has no Go files whose imports the enclosing module could lack.
	return completeModule(ctx, dir, enclosing, newModule, initNSGoVersion(), nil)
}

// defaultModule is the module path of an app init names after its slug, which takes a domain of its own when it names a standard library package.
func defaultModule(slug string) string {
	if moduleCollidesWithStd(slug) {
		return "example.com/" + slug
	}
	return slug
}

// enclosingGoMod is the go.mod of the module dir belongs to, the first found walking up from it, or empty outside any module.
func enclosingGoMod(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		gomod := filepath.Join(dir, "go.mod")
		if info, err := os.Stat(gomod); err == nil && info.Mode().IsRegular() {
			return gomod, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", nil
		}
		dir = parent
	}
}

// initNSGoVersion is the version of NSGo a module init completes requires, this nsgo's; tests replace it.
var initNSGoVersion = toolVersion

// requirableVersion reports whether version is one a go.mod can require: a release or a pseudo-version, which go install of a tag or commit builds, but not what a checkout's build records, nothing or a version marked +dirty.
func requirableVersion(version string) bool {
	_, meta, _ := strings.Cut(version, "+")
	return version != "" && (meta == "" || meta == "incompatible")
}

// completeModule makes the module of the app init wrote into dir build, so nsgo dev runs next: a module init wrote, at dir's go.mod, requires NSGo at version, this nsgo's or that of the NSGo template it wrote, declares it as a tool and is tidied, which fills go.sum; an enclosing module gets the require and tool lines it lacks, and go get adds the modules of what goFiles, the Go files init wrote under dir, import that it requires nothing for, without tidying the rest of it. A development build, with no version to require, leaves go.mod as it is and prints the go get commands that add them.
func completeModule(ctx context.Context, dir, enclosing string, newModule bool, version string, goFiles []string) error {
	gomod := enclosing
	if newModule {
		gomod = filepath.Join(dir, "go.mod")
	}
	tools, err := initPluginTools(dir)
	if err != nil {
		return err
	}
	var missing []string
	if !newModule {
		if missing, err = missingImports(ctx, dir, gomod, goFiles); err != nil {
			return err
		}
	}
	if !requirableVersion(version) {
		edits, err := nsgoModuleEdits(ctx, gomod, "", tools)
		if err != nil {
			return err
		}
		if len(edits) > 0 {
			var gets strings.Builder
			for _, t := range tools {
				gets.WriteString(" && go get -tool " + t)
			}
			if len(missing) > 0 {
				gets.WriteString(" && go get " + strings.Join(missing, " "))
			}
			detail("next: cd %s && go get %s && go get -tool %s%s && %s dev", rel(dir), nsgoModule, nsgoTool, gets.String(), nsgoCommand())
			return nil
		}
		if err := requireImports(ctx, dir, gomod, missing); err != nil {
			return err
		}
		detail("next: %s dev %s", nsgoCommand(), rel(dir))
		return nil
	}
	edits, err := nsgoModuleEdits(ctx, gomod, version, tools)
	if err != nil {
		return err
	}
	if len(edits) > 0 {
		if _, err := execute(ctx, processCommand{name: "go", args: append(append([]string{"mod", "edit"}, edits...), gomod)}); err != nil {
			return fmt.Errorf("init: add NSGo to %s: %w", rel(gomod), err)
		}
		if !newModule {
			done("add %s %s and its tool to %s", nsgoModule, version, rel(gomod))
		}
	}
	if newModule {
		stage(ctx, "running go mod tidy")
		cmd := exec.CommandContext(ctx, "go", "mod", "tidy")
		// The new module is in no workspace, whatever go.work encloses it.
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("init: wrote the app, but go mod tidy in %s failed; run it there again\n%s", rel(dir), strings.TrimSpace(string(out)))
		}
		done("require %s %s in %s and run go mod tidy", nsgoModule, version, rel(gomod))
	} else if err := requireImports(ctx, dir, gomod, missing); err != nil {
		return err
	}
	detail("next: %s dev %s", nsgoCommand(), rel(dir))
	return nil
}

// missingImports are the imports of goFiles, Go files init wrote under dir named relative to it, that no module provides, as gomod requires them: not the standard library's, gomod's own module's or NSGo's, which completeModule requires apart, nor any under a module gomod requires. Only the files init wrote are read, never other code of the module, and like the go command it skips those under testdata, a directory whose name starts with . or _, or a nested module.
func missingImports(ctx context.Context, dir, gomod string, goFiles []string) ([]string, error) {
	if len(goFiles) == 0 {
		return nil, nil
	}
	mod, err := readGoMod(ctx, gomod)
	if err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	provided := []string{mod.Module.Path, nsgoModule}
	for _, r := range mod.Require {
		provided = append(provided, r.Path)
	}
	var missing []string
	for _, name := range goFiles {
		if !goBuilds(dir, name) {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.ImportsOnly)
		if err != nil {
			// A file that does not parse is the go command's to report, once the app is written.
			continue
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			// An import whose first element has no dot is the standard library's, or one no module proxy serves.
			if err != nil || !strings.Contains(strings.SplitN(p, "/", 2)[0], ".") {
				continue
			}
			if !slices.ContainsFunc(provided, func(m string) bool { return p == m || strings.HasPrefix(p, m+"/") }) && !slices.Contains(missing, p) {
				missing = append(missing, p)
			}
		}
	}
	slices.Sort(missing)
	return missing, nil
}

// goBuilds reports whether the go command builds name, a file under dir named relative to it, in dir's module: not under testdata, a directory whose name starts with . or _, or a directory below dir with a go.mod of its own.
func goBuilds(dir, name string) bool {
	sub := dir
	for elem := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(name)), "/") {
		if elem == "." {
			continue
		}
		if elem == "testdata" || strings.HasPrefix(elem, ".") || strings.HasPrefix(elem, "_") {
			return false
		}
		sub = filepath.Join(sub, elem)
		if _, err := os.Stat(filepath.Join(sub, "go.mod")); err == nil {
			return false
		}
	}
	return true
}

// requireImports has go get add the modules of the packages missing names to gomod, the go.mod of the module enclosing the app in dir, and reports the modules of those packages it added.
func requireImports(ctx context.Context, dir, gomod string, missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	before, err := readGoMod(ctx, gomod)
	if err != nil {
		return fmt.Errorf("init: %w", err)
	}
	stage(ctx, "running go get for the app's imports")
	cmd := exec.CommandContext(ctx, "go", append([]string{"get"}, missing...)...)
	// The module is gomod's alone, whatever go.work encloses it.
	cmd.Dir, cmd.Env = dir, append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("init: wrote the app, but %s lacks modules the app imports and go get failed; run cd %s && go get %s\n%s", rel(gomod), rel(dir), strings.Join(missing, " "), strings.TrimSpace(string(out)))
	}
	after, err := readGoMod(ctx, gomod)
	if err != nil {
		return fmt.Errorf("init: %w", err)
	}
	for _, r := range after.Require {
		imported := slices.ContainsFunc(missing, func(p string) bool { return p == r.Path || strings.HasPrefix(p, r.Path+"/") })
		if imported && !slices.ContainsFunc(before.Require, func(b struct{ Path, Version string }) bool { return b.Path == r.Path }) {
			doneIn(ctx, "require %s %s in %s", r.Path, r.Version, rel(gomod))
		}
	}
	// A vendored module builds from vendor/, which must list what go get added.
	root := filepath.Dir(gomod)
	if _, err := os.Stat(filepath.Join(root, "vendor", "modules.txt")); err != nil {
		return nil
	}
	stage(ctx, "running go mod vendor")
	vendor := exec.CommandContext(ctx, "go", "mod", "vendor")
	vendor.Dir, vendor.Env = root, append(os.Environ(), "GOWORK=off")
	if out, err := vendor.CombinedOutput(); err != nil {
		return fmt.Errorf("init: wrote the app and added its modules to %s, but go mod vendor failed; run cd %s && go mod vendor\n%s", rel(gomod), rel(root), strings.TrimSpace(string(out)))
	}
	done("run go mod vendor in %s", rel(root))
	return nil
}

// nsgoModuleEdits are the go mod edit flags that give gomod the lines it lacks of a require of NSGo at version and the tools of NSGo and of the plugins the app enables (initPluginTools). NSGo's own module needs neither of NSGo's.
func nsgoModuleEdits(ctx context.Context, gomod, version string, plugins []string) ([]string, error) {
	mod, err := readGoMod(ctx, gomod)
	if err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	var edits []string
	if mod.Module.Path != nsgoModule {
		if !slices.ContainsFunc(mod.Require, func(r struct{ Path, Version string }) bool { return r.Path == nsgoModule }) {
			edits = append(edits, "-require="+nsgoModule+"@"+version)
		}
		if !slices.ContainsFunc(mod.Tool, func(t struct{ Path string }) bool { return t.Path == nsgoTool }) {
			edits = append(edits, "-tool="+nsgoTool)
		}
	}
	for _, tool := range plugins {
		if !slices.ContainsFunc(mod.Tool, func(t struct{ Path string }) bool { return t.Path == tool }) {
			edits = append(edits, "-tool="+tool)
		}
	}
	return edits, nil
}

// initPluginTools are the tools of the plugins the nsgo.yaml init wrote into dir enables, such as a TSX template's. An nsgo.yaml with fields this nsgo does not know, as a template newer than it writes, gives its plugins all the same; one it cannot read at all enables none, and nsgo dev then says what is wrong with it.
func initPluginTools(dir string) ([]string, error) {
	cfg, err := projectcfg.Load(dir)
	if err != nil {
		lenient, lerr := projectcfg.LoadPlugins(dir)
		if lerr != nil {
			warn("init: %v", err)
			return nil, nil
		}
		cfg = lenient
	}
	plugins, err := cfg.ParsePlugins()
	if err != nil {
		return nil, fmt.Errorf("init: %w", err)
	}
	tools := make([]string, len(plugins))
	for i, pl := range plugins {
		tools[i] = pl.Tool
	}
	return tools, nil
}

// executable is os.Executable, which tests replace.
var executable = os.Executable

// nsgoCommand is the command that ran this nsgo, as the commands it suggests name it: go tool nsgo for a build the go command runs, and nsgo for an installed one, including the module's nsgo an installed one delegated to.
func nsgoCommand() string {
	if os.Getenv("NSGO_DELEGATED") == "1" {
		return "nsgo"
	}
	if exe, err := executable(); err == nil && builtByGo(exe) {
		return "go tool nsgo"
	}
	return "nsgo"
}

// goCacheEntry is the directory of an executable in Go's build cache, the output's SHA-256 with -d (cmd/go/internal/cache's DiskCache.fileName).
var goCacheEntry = regexp.MustCompile(`^[0-9a-f]{64}-d$`)

// builtByGo reports whether exe is a binary the go command built to run, as go tool does and sets nothing in the environment to say: one in its build cache, at <GOCACHE>/<first byte>/<hash>-d/<name>, or one it has just linked in its work directory, at go-build<N>/b<N>/exe/<name> (cmd/go/internal/tool's buildAndRunModtool).
func builtByGo(exe string) bool {
	dir := filepath.Dir(exe)
	parent, grandparent := filepath.Dir(dir), filepath.Dir(filepath.Dir(dir))
	if base := filepath.Base(dir); goCacheEntry.MatchString(base) {
		return filepath.Base(parent) == base[:2]
	}
	return filepath.Base(dir) == "exe" && regexp.MustCompile(`^b[0-9]+$`).MatchString(filepath.Base(parent)) && strings.HasPrefix(filepath.Base(grandparent), "go-build")
}

// dirAppName names an app after its directory, made absolute so that .
// names the current one, without what an app's name cannot hold.
func dirAppName(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	base := filepath.Base(abs)
	name := strings.Trim(regexp.MustCompile(`[^A-Za-z0-9 _-]+`).ReplaceAllString(base, "-"), " _-")
	name = strings.TrimLeft(name, "0123456789 _-")
	if name == "" {
		return "", fmt.Errorf("init: cannot name an app after %q; give one with -name", base)
	}
	return name, nil
}

var initYAML = template.Must(template.New("yaml").Parse(`name: {{.Name}}
id: {{.ID}}
version: 0.1.0

# macOS and iOS use assets/AppIcon.icon with Xcode 26 or later. macOS also
# accepts assets/AppIcon.icns; with older Xcode it uses that .icns, then
# assets/Icon.png. The other targets, and Apple ones without those, use the
# PNG. An Apple TV's icon is a wide layered card and an Apple Watch's is drawn
# in circles, so each takes files of its own; name them here:
# icon:
#   apple: assets/AppIcon.icon  # an Icon Composer .icon; macOS also takes .icns
#   png: assets/Icon.png        # a square PNG, 1024 pixels wide
#   tvos: assets/AppIconTV.brandassets  # layered brand assets, or a wide PNG
#   watchos: assets/AppIconWatch.icon   # an .icon drawn in circles, or a square PNG
# nsgo dev uses the same names ending in -dev where they exist, or the files
# dev.icon names.

dev:
  # native: this machine's backend; web: the browser; ios: a connected iPhone; ios_simulator; android: a connected device or emulator.
  target: native
  # true, the default, rebuilds and restarts on save; false runs once and exits with the app.
  hot_reload: true

build:
  output: dist
  # true opens the output directory after building.
  open: false
  targets: [macos_arm64, windows_x64, ios_simulator, android_arm64, web]
`))

var initMod = template.Must(template.New("mod").Parse("module {{.Module}}\n\ngo " + strings.TrimPrefix(minGo, "go") + "\n"))

var initApp_ = template.Must(template.New("app").Parse(`// Command {{.Name}} is an NSGo app.
package main

import (
	"fmt"

	"github.com/nsgo-dev/nsgo"
	"github.com/nsgo-dev/nsgo/base"
	"github.com/nsgo-dev/nsgo/core"
)

// Root is the app's first screen.
func Root(cx *core.Scope) core.Node {
	count := core.NewSignal(cx, 0)
	return core.View{Style: core.Style{FlexGrow: 1, Padding: core.All(24), PaddingEnv: core.EnvAll(core.EnvSafeArea), Gap: 16}, Children: []core.Node{
		core.Text{Content: "{{.Name}}", Style: core.Style{FontSize: 28, FontWeight: core.FontWeightBold}},
		core.Text{TestID: "presses", ContentFunc: func() string {
			n := count.Get()
			if n == 1 {
				return "Pressed 1 time"
			}
			return fmt.Sprintf("Pressed %d times", n)
		}},
		base.Button{OnPress: func(core.PressEvent) { count.Update(func(n int) int { return n + 1 }) }, Label: "Press me",
			Style: core.Style{Background: core.RGB(0x0969da), CornerRadius: 8, Padding: core.Symmetric(10, 16),
				AlignSelf: core.AlignStart, Active: &core.Style{Opacity: core.Alpha(0.8)}},
			Children: []core.Node{core.Text{Content: "Press me", Style: core.Style{Color: core.RGB(0xffffff)}}}},
	}}
}

func main() { nsgo.Run(Root) }
`))

var initTest = template.Must(template.New("test").Parse(`package main

import (
	"fmt"
	"testing"

	"github.com/nsgo-dev/nsgo/nsgotest"
)

// TestMain gives the platform the main thread under nsgo test -target.
func TestMain(m *testing.M) { nsgotest.Main(m) }

func TestPress(t *testing.T) {
	app := nsgotest.Start(t, Root)
	count := func() int {
		t.Helper()
		text := app.Find("id:presses").Text
		var n int
		if _, err := fmt.Sscanf(text, "Pressed %d", &n); err != nil {
			t.Fatalf("reading the count from %q: %v", text, err)
		}
		return n
	}
	before := count()
	app.Press("role:button Press me")
	if after := count(); after != before+1 {
		t.Fatalf("after one press got %d, want %d", after, before+1)
	}
}
`))

// ignoredDirs are the directories nsgo writes into an app, the tool's own files and build's packages, which the .gitignore init writes lists.
var ignoredDirs = []string{".nsgo/", "dist/"}

var initIgnore = template.Must(template.New("ignore").Parse(strings.Join(ignoredDirs, "\n") + "\n"))

// gitignoreLacks is the ignoredDirs the .gitignore at path has no line for, written as dir with an optional leading / or **/ and an optional trailing /, /* or /**.
func gitignoreLacks(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(strings.TrimPrefix(line, "**/"), "/")
		line = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(line, "/**"), "/*"), "/")
		have[line] = true
	}
	var lacks []string
	for _, d := range ignoredDirs {
		if !have[strings.TrimSuffix(d, "/")] {
			lacks = append(lacks, d)
		}
	}
	return lacks, nil
}
