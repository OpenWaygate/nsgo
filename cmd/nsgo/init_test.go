package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestInitTemplates writes each template's app, the built-in ones and the module templates of this checkout, and runs its tests against this checkout of NSGo.
func TestInitTemplates(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an app of each template")
	}
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	kinds := slices.Concat(templates, nsgoTemplates)
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "app")
			data := initData{"My App", "dev.nsgo.myapp", "example.com/myapp", "my-app"}
			if slices.Contains(templates, kind) {
				if err := initApp(t.Context(), dir, "My App", "example.com/myapp", kind); err != nil {
					t.Fatal(err)
				}
				if err := initApp(t.Context(), dir, "My App", "", kind); err == nil {
					t.Error("init wrote over the app")
				}
			} else {
				// What init does with the module template once downloaded.
				src, err := os.OpenRoot(filepath.Join(root, "template", kind))
				if err != nil {
					t.Fatal(err)
				}
				defer src.Close()
				files, err := moduleTemplateFiles(src.FS(), data, true)
				if err != nil {
					t.Fatal(err)
				}
				if err := writeModuleTemplate(dir, src, files); err != nil {
					t.Fatal(err)
				}
				if tools, err := initPluginTools(dir); err != nil || len(tools) != 0 {
					t.Fatalf("the template enables the plugins %q, %v; want none", tools, err)
				}
			}
			command := func(args ...string) *exec.Cmd {
				cmd := exec.Command("go", args...)
				cmd.Dir = dir
				// Out of any workspace, and with the module proxy on: a fresh runner's cache lacks go.mod files that tidy reads for modules the build never compiles.
				// Server templates' SQLite uses json/v2, so clear nsgo test's nojsonv2 only for them; other templates share the warm build cache.
				cmdEnv := append(os.Environ(), "GOFLAGS=-mod=mod", "GOWORK=off")
				if strings.HasPrefix(kind, "server") {
					cmdEnv = append(cmdEnv, "GOEXPERIMENT=")
				}
				cmd.Env = cmdEnv
				return cmd
			}
			run := func(args ...string) {
				t.Helper()
				if out, err := command(args...).CombinedOutput(); err != nil {
					t.Fatalf("go %v: %v\n%s", args, err, out)
				}
			}
			run("mod", "edit", "-require=github.com/nsgo-dev/nsgo@v0.0.0", "-replace=github.com/nsgo-dev/nsgo="+root)
			run("mod", "tidy")
			p, err := load(dir)
			if err != nil {
				t.Fatal(err)
			}
			// nsgo dev starts Postgres and cmd/server, and the app calls that server.
			if kind == "server-todolist" {
				var names []string
				for _, s := range p.Dev.Services {
					names = append(names, s.Name)
				}
				if !slices.Equal(names, []string{"db", "server"}) || p.Dev.Env["SERVER_URL"] != "http://localhost:8080" {
					t.Errorf("dev.services %q and dev.env %v, want db and server, and SERVER_URL http://localhost:8080", names, p.Dev.Env)
				}
			}
			// The packages besides the app's, such as a server, build and test as Go does.
			run("vet", "./...")
			// devserver.go builds only into nsgo dev's builds.
			if _, err := os.Stat(filepath.Join(dir, "devserver.go")); err == nil {
				run("vet", "-tags", "nsgodev", ".")
			}
			run("test", "./...")
			if kind == "go" {
				// A test that only compares the two labels would pass even if a press counted twice.
				path := filepath.Join(dir, "app.go")
				src, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				twice := strings.Replace(string(src), "return n + 1", "return n + 2", 1)
				if err := os.WriteFile(path, []byte(twice), 0o600); err != nil {
					t.Fatal(err)
				}
				out, err := command("test", "-run", "^TestPress$", ".").CombinedOutput()
				if err == nil || !strings.Contains(string(out), "got 2, want 1") {
					t.Fatalf("expected TestPress to catch a double increment, got %v\n%s", err, out)
				}
			}
		})
	}
}

// A module template written into a module that already builds NSGo apps imports its packages by their path there, and go get adds the modules it imports, so the app vets with no other command and the rest of the module is left untidied.
func TestInitServerTemplateIntoAnEnclosingModule(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an app of the server template")
	}
	t.Parallel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{
		"go.mod": "module example.com/apps\n\ngo " + strings.TrimPrefix(minGo, "go") + "\n\nrequire github.com/nsgo-dev/nsgo v0.0.0\n\nreplace github.com/nsgo-dev/nsgo => " + root + "\n\ntool github.com/nsgo-dev/nsgo/cmd/nsgo\n",
		// An app the module already has, whose go.sum covers what NSGo's packages need.
		"existing/existing.go": "package existing\n\nimport (\n\t_ \"github.com/nsgo-dev/nsgo\"\n\t_ \"github.com/nsgo-dev/nsgo/core\"\n\t_ \"github.com/nsgo-dev/nsgo/nsgotest\"\n\t_ \"github.com/nsgo-dev/nsgo/ui\"\n)\n",
	})
	run := func(flags string, args ...string) {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = parent
		// GOEXPERIMENT is the app's own, not the nojsonv2 nsgo test gives this package: the server template's SQLite uses json/v2.
		cmd.Env = append(os.Environ(), "GOFLAGS="+flags, "GOWORK=off", "GOEXPERIMENT=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, out)
		}
	}
	run("-mod=mod", "mod", "tidy")
	src, err := os.OpenRoot(filepath.Join(root, "template", "server-todolist"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	data := initData{"Todo", "dev.nsgo.todo", "", "todo"}
	step := &Step{hold: true}
	err = writeTemplate(withStep(t.Context(), step), filepath.Join(parent, "todo"), "server-todolist", src, data, filepath.Join(parent, "go.mod"), "v0.0.0")
	out := strings.Join(step.held, "\n")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	for _, module := range []string{"github.com/gin-gonic/gin", "gorm.io/gorm", "gorm.io/driver/postgres", "github.com/ncruces/go-sqlite3"} {
		if !strings.Contains(out, "require "+module+" ") {
			t.Errorf("init printed\n%s\nwant it to report requiring %s", out, module)
		}
	}
	// -mod=readonly: the build adds nothing init left out.
	run("-mod=readonly", "vet", "./...")
	run("-mod=readonly", "vet", "-tags", "nsgodev", "./todo")
}

// Inside a module, a template's imports of its own packages take their path there, and an import no module the go.mod requires provides makes init name the go get that adds it when that fails.
func TestInitModuleTemplateNamesTheImportsItLacks(t *testing.T) {
	offlineInit(t, "v0.99.0", "off")
	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{"go.mod": "module example.com/apps\n\ngo 1.27.5\n\nrequire github.com/nsgo-dev/nsgo v0.99.0\n\ntool github.com/nsgo-dev/nsgo/cmd/nsgo\n"})
	tmpl := t.TempDir()
	writeFiles(t, tmpl, map[string]string{
		"nsgo.yaml":    "name: {{.Name}}\nid: {{.ID}}\nversion: 0.1.0\n",
		"main.go.tmpl": "package main\n\nimport (\n\t_ \"{{.Module}}/lib\"\n\t_ \"example.com/missing/pkg\"\n)\n\nfunc main() {}\n",
		"lib/lib.go":   "package lib\n",
	})
	src, err := os.OpenRoot(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dir := filepath.Join(parent, "apps", "app")
	err = writeTemplate(t.Context(), dir, "x", src, initData{"App", "dev.nsgo.app", "", "app"}, filepath.Join(parent, "go.mod"), "v0.99.0")
	if err == nil || !strings.Contains(err.Error(), "go get example.com/missing/pkg") {
		t.Errorf("init = %v, want an error naming go get example.com/missing/pkg", err)
	}
	if main, err := os.ReadFile(filepath.Join(dir, "main.go")); err != nil || !strings.Contains(string(main), `"example.com/apps/apps/app/lib"`) {
		t.Errorf("main.go = %q, %v; want it to import its lib by its path in example.com/apps", main, err)
	}
}

// missingImports reads only the Go files init wrote that the go command builds, leaving out what the standard library, the module itself, NSGo and the modules it requires provide.
func TestMissingImports(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"go.mod":              "module example.com/apps\n\ngo 1.27.5\n\nrequire example.com/other v1.2.3\n",
		"app/main.go":         "package main\n\nimport (\n\t\"fmt\"\n\t\"example.com/apps/lib\"\n\t\"example.com/other/sub\"\n\t\"github.com/nsgo-dev/nsgo/core\"\n\t\"github.com/a/b\"\n)\n",
		"app/main_test.go":    "package main\n\nimport \"github.com/a/b/c\"\n",
		"app/x/x.go":          "package x\n\nimport \"github.com/a/b\"\n",
		"app/testdata/t.go":   "package t\n\nimport \"github.com/skipped/testdata\"\n",
		"app/_skip/s.go":      "package s\n\nimport \"github.com/skipped/underscore\"\n",
		"app/nested/go.mod":   "module example.com/nested\n",
		"app/nested/n.go":     "package n\n\nimport \"github.com/skipped/nested\"\n",
		"app/broken.go":       "package main\n\nimport (\n",
		"app/unwritten.go":    "package main\n\nimport \"github.com/skipped/unwritten\"\n",
		"app/notes/README.md": "import \"github.com/skipped/markdown\"\n",
		"gen/gen.go":          "//go:build ignore\n\npackage main\n\nimport \"github.com/skipped/elsewhere\"\n",
	})
	written := []string{"main.go", "main_test.go", filepath.Join("x", "x.go"), filepath.Join("testdata", "t.go"), filepath.Join("_skip", "s.go"), filepath.Join("nested", "n.go"), "broken.go"}
	got, err := missingImports(t.Context(), filepath.Join(dir, "app"), filepath.Join(dir, "go.mod"), written)
	if want := []string{"github.com/a/b", "github.com/a/b/c"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("missingImports = %q, %v; want %q", got, err, want)
	}
	if got, err := missingImports(t.Context(), filepath.Join(dir, "app"), filepath.Join(dir, "go.mod"), nil); err != nil || got != nil {
		t.Errorf("missingImports of no files = %q, %v; want nothing", got, err)
	}
}

// go get adding a module template's imports to a vendored enclosing module vendors them too, so the app builds from vendor/.
func TestInitModuleTemplateVendorsWhatItAdds(t *testing.T) {
	proxy := t.TempDir()
	addNSGoVersion(t, proxy, "v0.99.0", stubNSGoMod, stubNSGo)
	addTemplateVersion(t, proxy, "example.com/lib", "v1.0.0", map[string][]byte{"../pkg/pkg.go": []byte("package pkg\n")})
	offlineInit(t, "v0.99.0", "file://"+filepath.ToSlash(proxy))
	t.Setenv("GOWORK", "off")
	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{
		"go.mod":   "module example.com/apps\n\ngo 1.27.5\n\nrequire github.com/nsgo-dev/nsgo v0.99.0\n\ntool github.com/nsgo-dev/nsgo/cmd/nsgo\n",
		"tools.go": "package apps\n\nimport _ \"github.com/nsgo-dev/nsgo/core\"\n",
	})
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = parent
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("mod", "tidy")
	run("mod", "vendor")
	tmpl := t.TempDir()
	writeFiles(t, tmpl, map[string]string{
		"nsgo.yaml": "name: {{.Name}}\nid: {{.ID}}\nversion: 0.1.0\n",
		"main.go":   "package main\n\nimport _ \"example.com/lib/pkg\"\n\nfunc main() {}\n",
	})
	src, err := os.OpenRoot(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := writeTemplate(t.Context(), filepath.Join(parent, "app"), "x", src, initData{"App", "dev.nsgo.app", "", "app"}, filepath.Join(parent, "go.mod"), "v0.99.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(parent, "vendor", "example.com", "lib", "pkg", "pkg.go")); err != nil {
		t.Errorf("vendor/ lacks the module init added: %v", err)
	}
	run("vet", "-mod=vendor", "./app")
}

// TestInitTestsAssumeNoStartingCount keeps the generated test independent of any presses a person made in the target window before the test's press.
func TestInitTestsAssumeNoStartingCount(t *testing.T) {
	var b strings.Builder
	if err := initTest.Execute(&b, initData{Name: "My App"}); err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`Pressed \d`).MatchString(b.String()) {
		t.Errorf("the test assumes a starting count:\n%s", b.String())
	}
}

func TestDirAppName(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("my.app", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir("my.app")
	for dir, want := range map[string]string{".": "my-app", "": "my-app", "../2048 game": "game", "Hello World": "Hello World"} {
		if got, err := dirAppName(dir); err != nil || got != want {
			t.Errorf("dirAppName(%q) = %q, %v; want %q", dir, got, err, want)
		}
	}
	if _, err := dirAppName("../应用"); err == nil {
		t.Error("named an app after a directory with no letters it can use")
	}
}

// A module path that names a standard library package is refused before any file is written (#2270).
func TestInitRejectsAStandardLibraryModule(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app")
	err := initApp(t.Context(), dir, "My App", "time", "go")
	if err == nil || !strings.Contains(err.Error(), "standard library") || !strings.Contains(err.Error(), "-module") {
		t.Fatalf("init -module time = %v, want a refusal naming the collision and -module", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("init wrote %s before refusing", dir)
	}
}

// The go command sets nothing for a tool it runs, so where the binary lives says how nsgo was called: its build cache and its work directory are go tool's (#2413).
func TestBuiltByGo(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	for exe, want := range map[string]bool{
		filepath.Join("/home/ada/.cache/go-build", "ab", hash+"-d", "nsgo"):               true,
		filepath.Join("/tmp/go-build1234567", "b001", "exe", "nsgo"):                      true,
		filepath.Join(`C:\Users\ada\AppData\Local\go-build`, "ab", hash+"-d", "nsgo.exe"): true,
		filepath.Join("/home/ada/.cache/go-build", "cd", hash+"-d", "nsgo"):               false,
		filepath.Join("/home/ada/go/bin", "nsgo"):                                         false,
		filepath.Join("/opt/homebrew/bin", "nsgo"):                                        false,
		filepath.Join("/home/ada/.local/bin", "nsgo"):                                     false,
		filepath.Join("/home/ada/project", "exe", "nsgo"):                                 false,
	} {
		if got := builtByGo(exe); got != want {
			t.Errorf("builtByGo(%q) = %v, want %v", exe, got, want)
		}
	}
}

// init's next step names the command as it was called: nsgo for an installed one, the one an installed nsgo delegated to included, and go tool nsgo for the module's tool (#2413).
func TestInitNextNamesTheCommand(t *testing.T) {
	// A module that already requires NSGo and runs it as a tool, which init leaves as it is.
	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{"go.mod": "module example.com/apps\n\ngo 1.27.5\n\nrequire github.com/nsgo-dev/nsgo v0.99.0\n\ntool github.com/nsgo-dev/nsgo/cmd/nsgo\n"})
	installed := filepath.Join("/home/ada/.local/bin", "nsgo")
	tool := filepath.Join("/home/ada/.cache/go-build", "ab", strings.Repeat("ab", 32)+"-d", "nsgo")
	for i, c := range []struct {
		exe, delegated, want string
	}{
		{installed, "", "next: nsgo dev "},
		{tool, "", "next: go tool nsgo dev "},
		{tool, "1", "next: nsgo dev "},
	} {
		t.Setenv("NSGO_DELEGATED", c.delegated)
		executable = func() (string, error) { return c.exe, nil }
		t.Cleanup(func() { executable = os.Executable })
		dir := filepath.Join(parent, "app"+strconv.Itoa(i))
		var err error
		out := captureStderr(t, func() { err = initApp(t.Context(), dir, "My App", "", "go") })
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, c.want) {
			t.Errorf("init from %s (NSGO_DELEGATED=%q) printed\n%s\nwant %q", c.exe, c.delegated, out, c.want)
		}
	}
}

// stubNSGo is a stand-in NSGo with the packages a new app imports, which is all go mod tidy reads of them.
var stubNSGo = map[string][]byte{
	"nsgo.go":              []byte("package nsgo\n"),
	"base/base.go":         []byte("package base\n"),
	"core/core.go":         []byte("package core\n"),
	"nsgotest/nsgotest.go": []byte("package nsgotest\n"),
	"cmd/nsgo/main.go":     []byte("package main\n\nfunc main() {}\n"),
}

const stubNSGoMod = "module github.com/nsgo-dev/nsgo\n\ngo 1.27.5\n"

// offlineInit has init require NSGo at version from the module proxy at proxy, offline, with a module cache of its own.
func offlineInit(t *testing.T, version, proxy string) {
	t.Helper()
	t.Setenv("GOPROXY", proxy)
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOFLAGS", os.Getenv("GOFLAGS")+" -modcacherw")
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GONOPROXY", "")
	t.Setenv("GOPRIVATE", "")
	t.Setenv("GOMODCACHE", t.TempDir())
	initNSGoVersion = func() string { return version }
	t.Cleanup(func() { initNSGoVersion = toolVersion })
}

// Outside any module, init writes one that requires this nsgo, declares it as a tool and has its go.sum, named after the directory or -module (#2420).
func TestInitWritesACompleteModule(t *testing.T) {
	proxy := t.TempDir()
	addNSGoVersion(t, proxy, "v0.99.0", stubNSGoMod, stubNSGo)
	offlineInit(t, "v0.99.0", "file://"+filepath.ToSlash(proxy))
	t.Chdir(t.TempDir())
	t.Setenv("NSGO_DELEGATED", "1")
	for _, c := range []struct{ dir, module, kind, want string }{
		{"hello", "", "go", "module hello\n"},
		{"named", "example.com/named", "go", "module example.com/named\n"},
		{"time", "", "go", "module example.com/time\n"},
	} {
		var err error
		out := captureStderr(t, func() { err = initApp(t.Context(), c.dir, "", c.module, c.kind) })
		if err != nil {
			t.Fatalf("init %s: %v\n%s", c.dir, err, out)
		}
		mod, err := os.ReadFile(filepath.Join(c.dir, "go.mod"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{c.want, "require github.com/nsgo-dev/nsgo v0.99.0\n", "tool github.com/nsgo-dev/nsgo/cmd/nsgo\n"} {
			if !strings.Contains(string(mod), want) {
				t.Errorf("%s/go.mod lacks %q:\n%s", c.dir, want, mod)
			}
		}
		if sum, err := os.ReadFile(filepath.Join(c.dir, "go.sum")); err != nil || !strings.Contains(string(sum), "github.com/nsgo-dev/nsgo v0.99.0 h1:") {
			t.Errorf("%s/go.sum = %q, %v; want NSGo's hash", c.dir, sum, err)
		}
		if want := "next: nsgo dev " + c.dir + "\n"; !strings.Contains(out, want) {
			t.Errorf("init %s printed\n%s\nwant %q", c.dir, out, want)
		}
	}
}

// Inside a module, init adds only the require and tool lines it lacks, keeps a required version, and changes nothing else, tidying nothing (#2420).
func TestInitAddsNSGoToTheEnclosingModule(t *testing.T) {
	offlineInit(t, "v0.99.0", "off")
	const head = "module example.com/apps\n\ngo 1.27.5\n\nrequire example.com/other v1.2.3 // a comment\n"
	for _, c := range []struct{ name, before, after string }{
		{"bare", head, "module example.com/apps\n\ngo 1.27.5\n\nrequire (\n\texample.com/other v1.2.3 // a comment\n\tgithub.com/nsgo-dev/nsgo v0.99.0\n)\n\ntool github.com/nsgo-dev/nsgo/cmd/nsgo\n"},
		{"required", head + "\nrequire github.com/nsgo-dev/nsgo v0.98.0\n", head + "\nrequire github.com/nsgo-dev/nsgo v0.98.0\n\ntool github.com/nsgo-dev/nsgo/cmd/nsgo\n"},
		{"complete", head + "\nrequire github.com/nsgo-dev/nsgo v0.98.0\n\ntool github.com/nsgo-dev/nsgo/cmd/nsgo\n", head + "\nrequire github.com/nsgo-dev/nsgo v0.98.0\n\ntool github.com/nsgo-dev/nsgo/cmd/nsgo\n"},
		{"nsgo", "module github.com/nsgo-dev/nsgo\n\ngo 1.27.5\n", "module github.com/nsgo-dev/nsgo\n\ngo 1.27.5\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			parent := t.TempDir()
			writeFiles(t, parent, map[string]string{"go.mod": c.before})
			if err := initApp(t.Context(), filepath.Join(parent, "apps", "hello"), "Hello", "", "go"); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(parent, "go.mod")); err != nil || string(got) != c.after {
				t.Errorf("go.mod = %q, %v; want %q", got, err, c.after)
			}
			for _, name := range []string{"go.sum", "apps/hello/go.mod"} {
				if _, err := os.Stat(filepath.Join(parent, name)); !os.IsNotExist(err) {
					t.Errorf("init wrote %s: %v", name, err)
				}
			}
		})
	}
}

// A build of nsgo that records no version it can require leaves go.mod with module and go only and prints the go get commands that add NSGo (#2420).
func TestInitDevelopmentBuildPrintsGoGet(t *testing.T) {
	t.Setenv("NSGO_DELEGATED", "1")
	for _, version := range []string{"", "v0.31.1-0.20261120000000-0123456789ab+dirty"} {
		offlineInit(t, version, "off")
		dir := filepath.Join(t.TempDir(), "hello")
		var err error
		out := captureStderr(t, func() { err = initApp(t.Context(), dir, "", "", "go") })
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "go.mod")); err != nil || string(got) != "module hello\n\ngo 1.27.5\n" {
			t.Errorf("version %q: go.mod = %q, %v", version, got, err)
		}
		if want := "go get github.com/nsgo-dev/nsgo && go get -tool github.com/nsgo-dev/nsgo/cmd/nsgo && nsgo dev"; !strings.Contains(out, want) {
			t.Errorf("version %q printed\n%s\nwant %q", version, out, want)
		}
	}
}

// Every template writes a .gitignore for .nsgo/ and dist/, which nsgo writes into any app, and keeps one the directory already has, warning when it lacks either (#2830).
func TestInitWritesGitignore(t *testing.T) {
	offlineInit(t, "", "off")
	t.Setenv("NSGO_DELEGATED", "1")
	for _, kind := range templates {
		t.Run(kind, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "hello")
			if err := initApp(t.Context(), dir, "Hello", "", kind); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || string(got) != ".nsgo/\ndist/\n" {
				t.Errorf(".gitignore = %q, %v; want .nsgo/ and dist/", got, err)
			}
		})
		for _, c := range []struct{ name, ignore, warning string }{
			{"complete", "*.log\n/.nsgo\ndist\n", ""},
			{"globbed", "**/.nsgo/\n/dist/*\n", ""},
			{"globbed contents", ".nsgo/**\n**/dist/\n", ""},
			{"partial", "*.log\n.nsgo/\n", "does not ignore dist/"},
			{"unrelated", "*.log\n", "does not ignore .nsgo/ or dist/"},
		} {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				dir := t.TempDir()
				writeFiles(t, dir, map[string]string{".gitignore": c.ignore})
				var err error
				out := captureStderr(t, func() { err = initApp(t.Context(), dir, "Hello", "", kind) })
				if err != nil {
					t.Fatalf("init refused a directory with a .gitignore: %v", err)
				}
				if got, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || string(got) != c.ignore {
					t.Errorf(".gitignore = %q, %v; want it kept as %q", got, err, c.ignore)
				}
				if c.warning == "" && strings.Contains(out, "does not ignore") || c.warning != "" && !strings.Contains(out, c.warning) {
					t.Errorf("init printed\n%s\nwant warning %q", out, c.warning)
				}
			})
		}
		// A .gitignore init cannot read, here a directory, only warns: failing would leave the app written and a rerun refused.
		t.Run(kind+"/unreadable", func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, ".gitignore"), 0o755); err != nil {
				t.Fatal(err)
			}
			var err error
			out := captureStderr(t, func() { err = initApp(t.Context(), dir, "Hello", "", kind) })
			if err != nil {
				t.Fatalf("init failed over an unreadable .gitignore: %v", err)
			}
			if !strings.Contains(out, "could not be checked") {
				t.Errorf("init printed\n%s\nwant a warning that the .gitignore could not be checked", out)
			}
		})
	}
}

func TestRequirableVersion(t *testing.T) {
	for version, want := range map[string]bool{
		"v0.31.0": true, "v0.31.1-0.20261120000000-0123456789ab": true, "v2.0.0+incompatible": true,
		"": false, "v0.31.1-0.20261120000000-0123456789ab+dirty": false,
	} {
		if got := requirableVersion(version); got != want {
			t.Errorf("requirableVersion(%q) = %v, want %v", version, got, want)
		}
	}
}

// A module template's go.mod keeps the NSGo it requires and gains the tool line and go.sum (#2420).
func TestInitModuleTemplateCompletesItsModule(t *testing.T) {
	const module = "github.com/nsgo-dev/game/template"
	proxy := t.TempDir()
	addTemplateVersion(t, proxy, module, "v1.0.0", map[string][]byte{
		"nsgo.yaml":   []byte("name: {{.Name}}\nid: {{.ID}}\nversion: 0.1.0\n"),
		"main.go":     []byte("package main\n\nimport _ \"github.com/nsgo-dev/nsgo/core\"\n\nfunc main() {}\n"),
		"go.mod.tmpl": []byte("module {{.Module}}\n\ngo 1.27.5\n\nrequire github.com/nsgo-dev/nsgo v0.98.0\n"),
	})
	addNSGoVersion(t, proxy, "v0.98.0", stubNSGoMod, stubNSGo)
	offlineInit(t, "v0.99.0", "file://"+filepath.ToSlash(proxy))
	dir := filepath.Join(t.TempDir(), "game")
	if err := initApp(t.Context(), dir, "Game", "", module+"@v1.0.0"); err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"module game\n", "require github.com/nsgo-dev/nsgo v0.98.0\n", "tool github.com/nsgo-dev/nsgo/cmd/nsgo\n"} {
		if !strings.Contains(string(mod), want) {
			t.Errorf("go.mod lacks %q:\n%s", want, mod)
		}
	}
	if sum, err := os.ReadFile(filepath.Join(dir, "go.sum")); err != nil || !strings.Contains(string(sum), "github.com/nsgo-dev/nsgo v0.98.0 h1:") {
		t.Errorf("go.sum = %q, %v", sum, err)
	}
}

// An NSGo template at a version the user names requires NSGo at that version, not this nsgo's, so the module runs the nsgo that reads its nsgo.yaml, and the plugins that nsgo.yaml enables become tools even with fields this nsgo does not know.
func TestInitNSGoTemplateAtAVersionRequiresIt(t *testing.T) {
	const plugin = "github.com/nsgo-dev/nsgo/cmd/nsgo-fake"
	files := maps.Clone(stubNSGo)
	files["cmd/nsgo-fake/main.go"] = []byte("package main\n\nfunc main() {}\n")
	files["template/server-todolist/nsgo.yaml.tmpl"] = []byte("name: {{.Name}}\nid: {{.ID}}\nversion: 0.1.0\ndev:\n  services: [{name: db, run: x}]\nplugins:\n  " + plugin + ":\n")
	files["template/server-todolist/main.go.tmpl"] = []byte("package main\n\nimport _ \"github.com/nsgo-dev/nsgo/core\"\n\nfunc main() {}\n")
	files["template/server-todolist/go.mod.tmpl"] = []byte("module {{.Module}}\n\ngo 1.27.5\n")
	proxy := t.TempDir()
	addNSGoVersion(t, proxy, "v0.98.0", stubNSGoMod, files)
	offlineInit(t, "v0.99.0", "file://"+filepath.ToSlash(proxy))
	dir := filepath.Join(t.TempDir(), "app")
	var err error
	out := captureStderr(t, func() { err = initApp(t.Context(), dir, "App", "", "server-todolist@v0.98.0") })
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"require github.com/nsgo-dev/nsgo v0.98.0\n", "tool (\n\tgithub.com/nsgo-dev/nsgo/cmd/nsgo\n\t" + plugin + "\n)\n"} {
		if !strings.Contains(string(mod), want) {
			t.Errorf("go.mod lacks %q:\n%s", want, mod)
		}
	}
	if strings.Contains(out, "warn") {
		t.Errorf("init warned about an nsgo.yaml the required NSGo reads:\n%s", out)
	}
}

// A module template's nsgo.yaml that enables a plugin gives go.mod the plugin's tool line, which go mod tidy resolves.
func TestInitModuleTemplateAddsItsPlugins(t *testing.T) {
	const module, plugin = "example.com/templates", "example.com/fakeplugin"
	proxy := t.TempDir()
	addTemplateVersion(t, proxy, module, "v1.0.0", map[string][]byte{
		"nsgo.yaml":   []byte("name: {{.Name}}\nid: {{.ID}}\nversion: 0.1.0\nplugins:\n  " + plugin + "/cmd/nsgo-fake:\n"),
		"main.go":     []byte("package main\n\nimport _ \"github.com/nsgo-dev/nsgo/core\"\n\nfunc main() {}\n"),
		"go.mod.tmpl": []byte("module {{.Module}}\n\ngo 1.27.5\n\nrequire github.com/nsgo-dev/nsgo v0.98.0\n"),
	})
	addTemplateVersion(t, proxy, plugin, "v1.0.0", map[string][]byte{
		"../cmd/nsgo-fake/main.go": []byte("package main\n\nfunc main() {}\n"),
	})
	addNSGoVersion(t, proxy, "v0.98.0", stubNSGoMod, stubNSGo)
	offlineInit(t, "v0.99.0", "file://"+filepath.ToSlash(proxy))
	dir := filepath.Join(t.TempDir(), "app")
	if err := initApp(t.Context(), dir, "App", "", module+"@v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if tools, err := initPluginTools(dir); err != nil || !slices.Equal(tools, []string{plugin + "/cmd/nsgo-fake"}) {
		t.Errorf("initPluginTools = %q, %v; want the fake plugin", tools, err)
	}
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{plugin + " v1.0.0", "\t" + plugin + "/cmd/nsgo-fake\n", "\tgithub.com/nsgo-dev/nsgo/cmd/nsgo\n"} {
		if !strings.Contains(string(mod), want) {
			t.Errorf("go.mod lacks %q:\n%s", want, mod)
		}
	}
}

// From an empty directory, nsgo init hello writes an app that builds and passes its tests with no other command, against this checkout served as the running nsgo's version (#2420).
func TestInitThenBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an app against a copy of NSGo")
	}
	const version = checkoutReleaseVersion
	proxy := cachedCheckoutReleaseProxy(t).proxyDir
	// NSGo's dependencies come from the module cache's downloads, the proxy after them only for what a fresh cache lacks.
	hostDownload := hostModDownloadOnce()
	upstream, err := exec.Command("go", "env", "GOPROXY").Output()
	if err != nil {
		t.Fatal(err)
	}
	proxyList := "file://" + filepath.ToSlash(proxy)
	if hostDownload != "" {
		proxyList += ",file://" + filepath.ToSlash(hostDownload)
	}
	if up := strings.TrimSpace(string(upstream)); up != "" {
		proxyList += "," + up
	}
	offlineInit(t, version, proxyList)
	t.Setenv("GOMODCACHE", sharedNSGoFixtureModCache(t))
	t.Chdir(t.TempDir())
	if err := initApp(t.Context(), "hello", "", "", "go"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"list", "-deps", "tool"}, {"test", "."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = "hello"
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, out)
		}
	}
}
