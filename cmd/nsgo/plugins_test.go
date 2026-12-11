package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/toolplugin"
)

// fakeTool is the tool of the plugin fakePlugins answers for, named fake.
const fakeTool = "example.com/plugins/cmd/nsgo-fake"

// pluginApp writes an app in a module of its own that enables fakeTool with settings, the YAML under its key.
func pluginApp(t *testing.T, settings string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	all := map[string]string{
		"go.mod":    "module example.com/app\n\ngo 1.26\n\ntool " + fakeTool + "\n",
		"nsgo.yaml": "name: App\nplugins:\n  " + fakeTool + ":" + settings + "\n",
		"main.go":   "package main\n\nfunc main() {}\n",
	}
	maps.Copy(all, files)
	writeFiles(t, dir, all)
	return dir
}

// fakePlugins runs the plugins go tool would build as answer answers them, through the process runner, and every other command as it is; it records each request.
func fakePlugins(t *testing.T, answer func(toolplugin.Request) (toolplugin.Response, string)) (context.Context, *[]toolplugin.Request) {
	t.Helper()
	var mu sync.Mutex
	var requests []toolplugin.Request
	// go tool -n names a file of the fake's, which the runner, not the system, runs.
	fake := t.TempDir()
	ctx := withProcessRunner(t, func(ctx context.Context, c processCommand) ([]byte, error) {
		if c.name == "go" && len(c.args) == 3 && c.args[0] == "tool" && c.args[1] == "-n" {
			exe := filepath.Join(fake, filepath.Base(c.args[2]))
			if err := os.WriteFile(exe, nil, 0o755); err != nil {
				t.Fatal(err)
			}
			return []byte(exe + "\n"), nil
		}
		// A run keeps the executable of an earlier fake in the same module.
		if filepath.Base(c.name) == path.Base(fakeTool) {
			var req toolplugin.Request
			if err := json.NewDecoder(c.stdin).Decode(&req); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(c.env, toolplugin.EnvHook+"="+string(req.Hook)) {
				t.Errorf("the plugin ran for %s without %s in its environment", req.Hook, toolplugin.EnvHook)
			}
			mu.Lock()
			requests = append(requests, req)
			mu.Unlock()
			resp, failure := answer(req)
			if failure != "" {
				return nil, &exec.ExitError{Stderr: []byte(failure + "\n")}
			}
			return json.Marshal(resp)
		}
		return execute(context.WithValue(ctx, processRunnerKey{}, nil), c)
	})
	return ctx, &requests
}

func TestPluginsResolveAgainstTheModulesTools(t *testing.T) {
	ctx, _ := fakePlugins(t, func(toolplugin.Request) (toolplugin.Response, string) { return toolplugin.Response{}, "" })
	dir := pluginApp(t, "\n    limits: default\n    nodes: 3", nil)
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.pluginFlags = []string{"fake.limits=nodes=1000,call=500ms", "fake.hot=false"}
	plugins, err := p.plugins(ctx)
	if err != nil || len(plugins) != 1 || plugins[0].name != "fake" || plugins[0].tool != fakeTool {
		t.Fatalf("plugins = %v, %v", plugins, err)
	}
	var settings map[string]any
	if err := json.Unmarshal(plugins[0].settings, &settings); err != nil ||
		settings["limits"] != "nodes=1000,call=500ms" || settings["nodes"] != float64(3) || settings["hot"] != false {
		t.Errorf("settings = %s, %v", plugins[0].settings, err)
	}

	p.pluginFlags, p.pluginsResolved = []string{"other.x=1"}, false
	if _, err := p.plugins(ctx); err == nil || !strings.Contains(err.Error(), "enables no plugin named other") {
		t.Errorf("-plugin for a plugin nsgo.yaml does not enable: %v", err)
	}
	p.pluginFlags, p.pluginsResolved = []string{"fake"}, false
	if _, err := p.plugins(ctx); err == nil || !strings.Contains(err.Error(), "use name.setting=value") {
		t.Errorf("-plugin without a setting: %v", err)
	}

	writeFiles(t, dir, map[string]string{"go.mod": "module example.com/app\n\ngo 1.26\n"})
	p, err = load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.plugins(ctx); err == nil || !strings.Contains(err.Error(), "go get -tool "+fakeTool) {
		t.Errorf("a plugin go.mod does not declare: %v", err)
	}
}

func TestPluginBuildAddsFilesTagsAndLinkerFlags(t *testing.T) {
	ctx, requests := fakePlugins(t, func(req toolplugin.Request) (toolplugin.Response, string) {
		if req.Hook != toolplugin.Build {
			return toolplugin.Response{}, ""
		}
		return toolplugin.Response{
			Files:   []toolplugin.File{{Name: "bundle.go", Content: "package main\n\nvar bundled = true\n"}},
			Tags:    []string{"fake_bundled"},
			LDFlags: []string{"-X 'main.server=http://dev'"},
		}, ""
	})
	dir := pluginApp(t, " {mode: fast}", nil)
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.devURL = "http://dev"
	cmd, done, err := goBuildCommand(ctx, p, filepath.Join(t.TempDir(), "app"), nil, buildExtra{tags: []string{"extra"}})
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	args := strings.Join(cmd.Args, " ")
	if !strings.Contains(args, "fake_bundled") || !strings.Contains(args, "extra") || !strings.Contains(args, "-X 'main.server=http://dev'") {
		t.Errorf("go build ran with %s", args)
	}
	overlay := cmd.Args[slices.Index(cmd.Args, "-overlay")+1]
	data, err := os.ReadFile(overlay)
	if err != nil || !strings.Contains(string(data), "zz_nsgo_fake_bundle.go") {
		t.Fatalf("the overlay %s, %v", data, err)
	}
	if len(*requests) != 1 {
		t.Fatalf("the plugin ran %d times", len(*requests))
	}
	req := (*requests)[0]
	if req.Hook != toolplugin.Build || req.Name != "fake" || string(req.Settings) != `{"mode":"fast"}` || !slices.Contains(req.Tags, "extra") ||
		req.DevServer != "http://dev" || req.Protocol != toolplugin.Protocol || !filepath.IsAbs(req.Dir) {
		t.Errorf("the request %+v", req)
	}

	// A file that is no Go file's name in the package, and a failure, end the build.
	for _, c := range []struct {
		resp    toolplugin.Response
		failure string
		want    string
	}{
		{toolplugin.Response{Files: []toolplugin.File{{Name: "../main.go"}}}, "", `"../main.go" is not a Go file's name`},
		{toolplugin.Response{}, "no entry App.fake", "plugin fake: no entry App.fake"},
	} {
		ctx, _ := fakePlugins(t, func(toolplugin.Request) (toolplugin.Response, string) { return c.resp, c.failure })
		p.pluginsResolved = false
		if _, _, err := goBuildCommand(ctx, p, filepath.Join(t.TempDir(), "app"), nil, buildExtra{}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("goBuildCommand = %v, want %q", err, c.want)
		}
	}
}

func TestPluginTestsRunAnEntry(t *testing.T) {
	ctx, requests := fakePlugins(t, func(req toolplugin.Request) (toolplugin.Response, string) {
		resp := toolplugin.Response{Files: []toolplugin.File{{Name: "steps_test.go", Content: "package main\n"}}}
		if req.Entry == "App.fake" {
			resp.Tests = []string{"TestSteps"}
		}
		return resp, ""
	})
	dir := pluginApp(t, "", map[string]string{"App.fake": "", "Other.txt": ""})
	p, err := loadForTest(filepath.Join(dir, "App.fake"), nil)
	if err != nil {
		t.Fatal(err)
	}
	files, tests, err := p.pluginTests(ctx)
	if err != nil || !slices.Equal(tests, []string{"TestSteps"}) || files["zz_nsgo_fake_steps_test.go"] == "" {
		t.Fatalf("pluginTests = %v, %q, %v", files, tests, err)
	}
	if got := testsPattern(tests); got != "^(TestSteps)$" {
		t.Errorf("testsPattern = %q", got)
	}
	// A run asks once.
	if _, _, err := p.pluginTests(ctx); err != nil || len(*requests) != 1 || (*requests)[0].Entry != "App.fake" {
		t.Errorf("requests %+v, %v", *requests, err)
	}
	p, err = loadForTest(filepath.Join(dir, "Other.txt"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.pluginTests(ctx); err == nil || !strings.Contains(err.Error(), "no plugin nsgo.yaml enables runs Other.txt") {
		t.Errorf("an entry no plugin runs: %v", err)
	}
}

// The files a plugin reloads leave the Go build's inputs, and its reload gives the running apps its files and events, or its failure.
func TestPluginReloadsItsFiles(t *testing.T) {
	failing := false
	ctx, requests := fakePlugins(t, func(req toolplugin.Request) (toolplugin.Response, string) {
		switch req.Hook {
		case toolplugin.Watch:
			return toolplugin.Response{Watch: []string{".fake"}}, ""
		case toolplugin.Reload:
			if failing {
				return toolplugin.Response{Error: "App.fake: 1:1: unexpected end"}, ""
			}
			return toolplugin.Response{Serve: []toolplugin.File{{Name: "App.fake", Content: "bundle"}}, Events: []string{"App.fake"}}, ""
		}
		return toolplugin.Response{}, ""
	})
	dir := pluginApp(t, "", map[string]string{"assets/App.fake": "one", "assets/note.txt": "original"})
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	app, note := filepath.Join(dir, "assets", "App.fake"), filepath.Join(dir, "assets", "note.txt")
	rest, watched := p.pluginWatches(ctx, []string{dir, app, note})
	if !slices.Equal(rest, []string{dir, note}) || len(watched) != 1 || !slices.Equal(watched[0].files, []string{app}) {
		t.Fatalf("inputs %q, watched %v", rest, watched)
	}
	w := watched[0]
	before := scan(rest)
	writeFiles(t, dir, map[string]string{"assets/App.fake": "the replacement differs in size"})
	if scan(rest) != before {
		t.Error("a change of the plugin's file rebuilds Go")
	}
	changed := w.changed()
	if !slices.Equal(changed, []string{app}) {
		t.Fatalf("changed %q", changed)
	}

	srv, err := startDevServer("127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.close()
	events := make(chan string, 8)
	srv.mu.Lock()
	srv.clients[events] = true
	srv.mu.Unlock()
	p.reloadPlugin(ctx, srv, w, changed)
	if last := (*requests)[len(*requests)-1]; last.Hook != toolplugin.Reload || !slices.Equal(last.Changed, []string{app}) {
		t.Errorf("the reload's request %+v", last)
	}
	for _, want := range []string{"ok", "fake App.fake"} {
		if got := <-events; got != want {
			t.Errorf("event %q, want %q", got, want)
		}
	}
	resp := request(t, srv, "GET", "/_nsgo/plugin/fake/App.fake", "", "", srv.token)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "bundle" {
		t.Errorf("the plugin's file: %s %q", resp.Status, body)
	}
	resp = request(t, srv, "GET", "/_nsgo/plugin/other/App.fake", "", "", srv.token)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("another plugin's file: %s", resp.Status)
	}

	failing = true
	p.reloadPlugin(ctx, srv, w, changed)
	if got := <-events; !strings.HasPrefix(got, "error ") || !strings.Contains(got, "unexpected end") {
		t.Errorf("a failed reload sent %q", got)
	}

	// A plugin that names nothing to watch leaves every input to Go.
	ctx, _ = fakePlugins(t, func(toolplugin.Request) (toolplugin.Response, string) { return toolplugin.Response{}, "" })
	p.pluginsResolved = false
	if rest, watched := p.pluginWatches(ctx, []string{dir, app, note}); len(rest) != 3 || len(watched) != 0 {
		t.Errorf("inputs %q, watched %v", rest, watched)
	}
}

// A check runs its plugins' after vetting, or alone for an app without Go, and fails with theirs.
func TestCheckRunsThePluginsChecks(t *testing.T) {
	ctx, requests := fakePlugins(t, func(req toolplugin.Request) (toolplugin.Response, string) {
		if req.Hook == toolplugin.Check {
			return toolplugin.Response{}, "App.fake(1,1): error TS2304: Cannot find name 'x'."
		}
		return toolplugin.Response{}, ""
	})
	dir := pluginApp(t, "", map[string]string{"main.go": ""})
	os.Remove(filepath.Join(dir, "main.go"))
	p, err := load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := check(ctx, p, "", 0); err == nil || !strings.Contains(err.Error(), "TS2304") {
		t.Errorf("check = %v, want the plugin's failure", err)
	}
	if len(*requests) != 1 || (*requests)[0].Hook != toolplugin.Check {
		t.Errorf("requests %+v", *requests)
	}
}

// The site's files a plugin names by content keep the names a release gives its own.
// A plugin go tool -n names but did not keep, as a tool Go's cache does not hold, is built atomically into the module's .nsgo once a run.
func TestPluginBuiltWhenGoKeepsNone(t *testing.T) {
	dir := pluginApp(t, "", nil)
	var builtOut []string
	var builtArgs []string
	ctx := withProcessRunner(t, func(ctx context.Context, c processCommand) ([]byte, error) {
		switch {
		case c.name == "go" && c.args[0] == "tool":
			return []byte(filepath.Join(t.TempDir(), "go-build1", "b001", "exe", "nsgo-fake") + "\n"), nil
		case c.name == "go" && c.args[0] == "build":
			builtArgs = append(builtArgs, strings.Join(c.args, " "))
			outPath := c.args[2]
			builtOut = append(builtOut, outPath)
			if err := os.WriteFile(outPath, []byte("built-plugin-binary"), 0o755); err != nil {
				return nil, err
			}
			return nil, nil
		}
		return execute(context.WithValue(ctx, processRunnerKey{}, nil), c)
	})
	pl := &plugin{name: "fake", tool: fakeTool}
	want := filepath.Join(realPath(dir), ".nsgo", "plugins", "fake")
	if runtime.GOOS == "windows" {
		want += ".exe"
	}
	for range 2 {
		exe, err := pl.executable(ctx, dir)
		if err != nil || exe != want {
			t.Fatalf("executable = %q, %v; want %s", exe, err, want)
		}
	}
	if len(builtArgs) != 1 || !strings.HasSuffix(builtArgs[0], fakeTool) {
		t.Fatalf("go %q", builtArgs)
	}
	if builtOut[0] == want || filepath.Dir(builtOut[0]) != filepath.Dir(want) {
		t.Errorf("go build wrote to %q; want sibling temp file in %q", builtOut[0], filepath.Dir(want))
	}
	if _, err := os.Stat(builtOut[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temp build file %q was not renamed/cleaned: %v", builtOut[0], err)
	}
	if data, err := os.ReadFile(want); err != nil || string(data) != "built-plugin-binary" {
		t.Fatalf("published plugin binary = %q, %v", data, err)
	}
}

func TestHelperPluginBuild(t *testing.T) {
	if os.Getenv("NSGO_TEST_HELPER_PLUGIN") != "1" {
		return
	}
	dir := os.Getenv("NSGO_TEST_PLUGIN_DIR")
	payload := os.Getenv("NSGO_TEST_PLUGIN_PAYLOAD")
	ctx := withProcessRunner(t, func(ctx context.Context, c processCommand) ([]byte, error) {
		switch {
		case c.name == "go" && c.args[0] == "tool":
			return []byte(filepath.Join(t.TempDir(), "missing", "nsgo-fake") + "\n"), nil
		case c.name == "go" && c.args[0] == "build":
			time.Sleep(40 * time.Millisecond)
			return nil, os.WriteFile(c.args[2], []byte(payload), 0o755)
		}
		return execute(context.WithValue(ctx, processRunnerKey{}, nil), c)
	})
	pl := &plugin{name: "fake", tool: fakeTool}
	exe, err := pl.executable(ctx, dir)
	if err != nil {
		t.Fatalf("helper plugin.executable: %v", err)
	}
	data, err := os.ReadFile(exe)
	if err != nil || len(data) == 0 {
		t.Fatalf("helper read published plugin %q: len=%d err=%v", exe, len(data), err)
	}
	fmt.Printf("PLUGIN_EXE=%s\n", exe)
}

func TestPluginBuildLockAtomicReplaceAndMultiProcess(t *testing.T) {
	t.Run("failed build preserves existing binary and leaves no temp file", func(t *testing.T) {
		dir := pluginApp(t, "", nil)
		pluginsDir := filepath.Join(realPath(dir), ".nsgo", "plugins")
		if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(pluginsDir, "fake")
		if runtime.GOOS == "windows" {
			exe += ".exe"
		}
		if err := os.WriteFile(exe, []byte("previous-good-binary"), 0o755); err != nil {
			t.Fatal(err)
		}

		ctx := withProcessRunner(t, func(ctx context.Context, c processCommand) ([]byte, error) {
			switch {
			case c.name == "go" && c.args[0] == "tool":
				return []byte(filepath.Join(t.TempDir(), "missing", "nsgo-fake") + "\n"), nil
			case c.name == "go" && c.args[0] == "build":
				_ = os.WriteFile(c.args[2], []byte("partial"), 0o755)
				return nil, &exec.ExitError{Stderr: []byte("compile error")}
			}
			return execute(context.WithValue(ctx, processRunnerKey{}, nil), c)
		})
		pl := &plugin{name: "fake", tool: fakeTool}
		if _, err := pl.executable(ctx, dir); err == nil || !strings.Contains(err.Error(), "compile error") {
			t.Fatalf("failed plugin build = %v; want compile error", err)
		}
		if data, err := os.ReadFile(exe); err != nil || string(data) != "previous-good-binary" {
			t.Fatalf("existing plugin binary damaged = %q, %v", data, err)
		}
		entries, err := os.ReadDir(pluginsDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != filepath.Base(exe) && e.Name() != filepath.Base(exe)+".lock" {
				t.Errorf("leftover temp file %q", e.Name())
			}
		}
	})

	t.Run("honors lock contention and context cancellation", func(t *testing.T) {
		dir := pluginApp(t, "", nil)
		pluginsDir := filepath.Join(realPath(dir), ".nsgo", "plugins")
		if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(pluginsDir, "fake")
		if runtime.GOOS == "windows" {
			exe += ".exe"
		}
		lock, err := os.OpenFile(exe+".lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if held, err := tryLockFile(lock); err != nil || !held {
			t.Fatalf("tryLockFile = (%v, %v)", held, err)
		}
		defer unlockFile(lock)

		baseCtx := withProcessRunner(t, func(ctx context.Context, c processCommand) ([]byte, error) {
			if c.name == "go" && c.args[0] == "tool" {
				return []byte(filepath.Join(t.TempDir(), "missing", "nsgo-fake") + "\n"), nil
			}
			return nil, errors.New("should not build while lock is held")
		})
		waitCtx, cancel := context.WithTimeout(baseCtx, 40*time.Millisecond)
		defer cancel()
		pl := &plugin{name: "fake", tool: fakeTool}
		if _, err := pl.executable(waitCtx, dir); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("contended plugin build = %v; want context.DeadlineExceeded", err)
		}
	})

	t.Run("multi-process concurrent builds never tear binary", func(t *testing.T) {
		dir := pluginApp(t, "", nil)
		exePath, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		wantExe := filepath.Join(realPath(dir), ".nsgo", "plugins", "fake")
		if runtime.GOOS == "windows" {
			wantExe += ".exe"
		}

		const workers = 4
		var wg sync.WaitGroup
		errs := make([]error, workers)
		outs := make([]string, workers)
		for i := range workers {
			wg.Go(func() {
				payload := fmt.Sprintf("complete-plugin-binary-%02d", i)
				cmd := exec.CommandContext(t.Context(), exePath, "-test.run=^TestHelperPluginBuild$", "-test.v")
				cmd.Env = append(os.Environ(),
					"NSGO_TEST_HELPER_PLUGIN=1",
					"NSGO_TEST_PLUGIN_DIR="+dir,
					"NSGO_TEST_PLUGIN_PAYLOAD="+payload,
				)
				out, err := cmd.CombinedOutput()
				outs[i] = string(out)
				errs[i] = err
			})
		}
		wg.Wait()

		for i := range workers {
			if errs[i] != nil {
				t.Fatalf("worker %d failed: %v\n%s", i, errs[i], outs[i])
			}
			if !strings.Contains(outs[i], "PLUGIN_EXE="+wantExe) {
				t.Fatalf("worker %d missing %q:\n%s", i, wantExe, outs[i])
			}
		}
		data, err := os.ReadFile(wantExe)
		if err != nil || !strings.HasPrefix(string(data), "complete-plugin-binary-") || len(data) != len("complete-plugin-binary-00") {
			t.Fatalf("final plugin binary = %q, %v", data, err)
		}
		entries, err := os.ReadDir(filepath.Dir(wantExe))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() != filepath.Base(wantExe) && e.Name() != filepath.Base(wantExe)+".lock" {
				t.Errorf("leftover temp file %q", e.Name())
			}
		}
	})
}

func TestPluginHashedNamesAreTheSites(t *testing.T) {
	data := []byte("console.log(1)")
	if got, want := toolplugin.HashedName("chunks/a.js", data), hashedName("chunks/a.js", data); got != want || !hashed.MatchString(got) {
		t.Errorf("toolplugin.HashedName = %q, the site's %q", got, want)
	}
}

// The overlay names the package's files by its directory as given and by its real path.
func TestOverlayNamesBothPaths(t *testing.T) {
	dir := t.TempDir()
	p := &project{Dir: dir}
	file, err := p.cacheFile("x", ".go", "package main\n")
	if err != nil {
		t.Fatal(err)
	}
	ov, err := p.overlay(map[string]string{"zz_nsgo_x.go": file})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(ov)
	real, _ := filepath.EvalSymlinks(dir)
	for _, d := range []string{dir, real} {
		key, _ := json.Marshal(filepath.Join(d, "zz_nsgo_x.go"))
		if !strings.Contains(string(data), string(key)) {
			t.Errorf("the overlay %s lacks %s", data, key)
		}
	}
}
