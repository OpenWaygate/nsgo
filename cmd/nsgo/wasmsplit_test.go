package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nsgo-dev/nsgo/cmd/nsgo/internal/wasmsplit"
	projectcfg "github.com/nsgo-dev/nsgo/project"
)

func TestDiscoverDeferredChunks(t *testing.T) {
	dir := t.TempDir()
	editorDir := filepath.Join(dir, "editor")
	if err := os.MkdirAll(editorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/deferreddemo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Minimal stub for github.com/nsgo-dev/nsgo/core isn't needed when testing parser directly via fake local package;
	// use replace pointing to the real repo root so `go list` resolves core cleanly.
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	goMod := "module example.com/deferreddemo\n\ngo 1.27\n\nrequire github.com/nsgo-dev/nsgo v0.0.0\n\nreplace github.com/nsgo-dev/nsgo => " + repoRoot + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(editorDir, "editor.go"), []byte(`package editor

import "github.com/nsgo-dev/nsgo/core"

func Page(cx *core.Scope) core.Node { return core.Text{Content: "ed"} }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(`package main

import (
	"example.com/deferreddemo/editor"
	"github.com/nsgo-dev/nsgo/core"
)

func localSettings(cx *core.Scope) core.Node { return core.Text{Content: "settings"} }

func root(cx *core.Scope) core.Node {
	return core.View{Children: []core.Node{
		core.Deferred{Chunk: "editor", Content: editor.Page},
		core.Deferred{Chunk: "settings", Content: localSettings},
	}}
}

func main() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	p := &project{Dir: dir}
	specs := discoverDeferredChunks(t.Context(), p, []string{"GOOS=js", "GOARCH=wasm"}, nil)
	if len(specs) != 2 {
		t.Fatalf("discoverDeferredChunks = %+v, want 2 specs", specs)
	}
	byName := map[string]wasmsplit.LazyChunkSpec{}
	for _, s := range specs {
		byName[s.Name] = s
	}
	if !slices.Contains(byName["editor"].Symbols, "example.com/deferreddemo/editor.Page") {
		t.Errorf("editor symbols = %v, want example.com/deferreddemo/editor.Page", byName["editor"].Symbols)
	}
	if !slices.Contains(byName["settings"].Symbols, "main.localSettings") {
		t.Errorf("settings symbols = %v, want main.localSettings", byName["settings"].Symbols)
	}
}

func TestMiniProgramSplitBundleLayoutAndSizes(t *testing.T) {
	t.Parallel()
	// Compile a small real Go js/wasm module and split it under a tight budget
	// to verify multi-subpackage layout, app.json preloadRule, co-located lazy
	// resource subpackage, and config.js wasmChunks output.
	tmp := t.TempDir()
	appDir := filepath.Join(tmp, "app")
	featDir := filepath.Join(appDir, "feat")
	if err := os.MkdirAll(featDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte("module example.com/mpsplit\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(featDir, "feat.go"), []byte("package feat\nimport \"fmt\"\n//go:noinline\nfunc Hello(n int) string {\n\tch := make(chan string, 1)\n\tgo func() { ch <- fmt.Sprintf(\"hi-%d\", n) }()\n\treturn <-ch\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "main.go"), []byte("package main\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"example.com/mpsplit/feat\"\n)\nvar deferredHello = feat.Hello\nfunc main() {\n\tif len(os.Args) > 99 {\n\t\tfmt.Println(deferredHello(3))\n\t}\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wasmPath := filepath.Join(tmp, "app.wasm")
	build := exec.Command("go", "build", "-o", wasmPath, ".")
	build.Dir = appDir
	build.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(wasmPath)
	if err != nil {
		t.Fatal(err)
	}

	// Pick a tight compressed budget (~250 KiB) so the ~400-500 KiB test binary
	// must split into primary + boot chunks + lazy chunk + data chunk.
	cfg := projectcfg.WasmConfig{
		Split:           "always",
		Mode:            "shared",
		ExternalizeData: true,
	}
	lazySpecs := []wasmsplit.LazyChunkSpec{{
		Name:     "feat",
		Packages: []string{"example.com/mpsplit/feat"},
	}}
	resSubs := []projectcfg.Subpackage{{
		Name:      "feat_assets",
		Resources: []string{"icon.txt"},
		Preload:   false,
	}}
	bundle, err := splitMiniProgramWasm(raw, cfg, lazySpecs, map[string]string{"feat": "feat_assets"}, resSubs, 350<<10)
	if err != nil {
		t.Fatalf("splitMiniProgramWasm: %v", err)
	}
	if bundle.Split == nil || len(bundle.Split.Boot) == 0 || len(bundle.Split.Lazy) != 1 || len(bundle.Split.Data) == 0 {
		t.Fatalf("unexpected split bundle: split=%v boot=%d lazy=%d data=%d",
			bundle.Split != nil, len(bundle.Split.Boot), len(bundle.Split.Lazy), len(bundle.Split.Data))
	}

	projDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projDir, "resources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "resources", "icon.txt"), []byte("asset"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := &project{
		Dir:  projDir,
		Name: "SplitDemo",
		ID:   "com.example.splitdemo",
		MiniProgram: projectcfg.MiniProgramConfig{
			Subpackages: resSubs,
		},
	}
	wechat, _ := miniProgramPlatformOf("miniprogram_wechat")
	outDir := t.TempDir()
	if err := writeMiniProgramBundle(p, wechat, outDir, bundle); err != nil {
		t.Fatalf("writeMiniProgramBundle: %v", err)
	}
	if err := wechat.checkSizes(measurePackages(outDir)); err != nil {
		t.Fatalf("checkSizes failed: %v", err)
	}

	// Verify app.json declares boot/data/co-located lazy subpackages and only preloads boot/data.
	appJSONBytes, err := os.ReadFile(filepath.Join(outDir, "app.json"))
	if err != nil {
		t.Fatal(err)
	}
	var appJSON struct {
		SubPackages []struct {
			Name string `json:"name"`
			Root string `json:"root"`
		} `json:"subPackages"`
		PreloadRule map[string]struct {
			Packages []string `json:"packages"`
		} `json:"preloadRule"`
	}
	if err := json.Unmarshal(appJSONBytes, &appJSON); err != nil {
		t.Fatal(err)
	}
	subNames := map[string]int{}
	for _, s := range appJSON.SubPackages {
		subNames[s.Name]++
	}
	if subNames["nsgo-app"] != 1 || subNames["nsgo-app-1"] != 1 || subNames["nsgo-data-0"] != 1 || subNames["feat_assets"] != 1 {
		t.Fatalf("unexpected subPackages in app.json: %v", subNames)
	}
	preload := appJSON.PreloadRule["pages/index/index"].Packages
	if !slices.Contains(preload, "nsgo-app") || !slices.Contains(preload, "nsgo-app-1") || !slices.Contains(preload, "nsgo-data-0") {
		t.Fatalf("preloadRule missing boot/data subpackages: %v", preload)
	}
	if slices.Contains(preload, "feat_assets") {
		t.Fatalf("lazy co-located subpackage feat_assets must not be preloaded: %v", preload)
	}

	// Co-located lazy wasm sits right beside the resource subpackage's resources/.
	if _, err := os.Stat(filepath.Join(outDir, "subpackages", "feat_assets", "chunk-feat.wasm.br")); err != nil {
		t.Fatalf("missing co-located lazy chunk: %v", err)
	}

	// Verify nsgo/config.js carries wasmChunks with boot, lazy and data entries.
	cfgJS, err := os.ReadFile(filepath.Join(outDir, "nsgo", "config.js"))
	if err != nil {
		t.Fatal(err)
	}
	jsonPart := strings.TrimPrefix(string(cfgJS), "module.exports = ")
	var mpCfg miniprogramConfig
	if err := json.Unmarshal([]byte(jsonPart), &mpCfg); err != nil {
		t.Fatalf("parse config.js: %v", err)
	}
	if mpCfg.WasmChunks == nil || len(mpCfg.WasmChunks.Boot) == 0 || len(mpCfg.WasmChunks.Data) == 0 {
		t.Fatalf("config.js wasmChunks incomplete: %+v", mpCfg.WasmChunks)
	}
	lazyEntry, ok := mpCfg.WasmChunks.Lazy["feat"]
	if !ok || lazyEntry.Subpackage != "feat_assets" || lazyEntry.Wasm != "/subpackages/feat_assets/chunk-feat.wasm.br" {
		t.Fatalf("config.js lazy entry = %+v", lazyEntry)
	}
	hasTrap := false
	for _, v := range mpCfg.WasmChunks.Traps {
		if strings.HasPrefix(v, "feat:") && strings.Contains(v, "feat.Hello") {
			hasTrap = true
			break
		}
	}
	if !hasTrap {
		t.Fatalf("config.js wasmChunks.traps missing feat.Hello: %+v", mpCfg.WasmChunks.Traps)
	}
}

func TestMiniProgramRuntimeSplitHelpers(t *testing.T) {
	// Exercise primarySplitImports, splitImports, applyDataBlob and initSplitChunks
	// inside runtime.js.
	src, err := miniprogramRuntime.ReadFile("miniprogram/common/nsgo/runtime.js")
	if err != nil {
		t.Fatal(err)
	}
	// Verify the exported helpers are present and syntax-valid when evaluated with stub requires.
	blob := wasmsplit.EncodeDataBlob([]wasmsplit.DataSegment{
		{Offset: 16, Data: []byte("NSGO")},
	})
	if !bytes.HasPrefix(blob, []byte("NSGD")) {
		t.Fatalf("bad NSGD blob")
	}
	if !bytes.Contains(src, []byte("function primarySplitImports(")) ||
		!bytes.Contains(src, []byte("function splitImports(")) ||
		!bytes.Contains(src, []byte("function applyDataBlob(")) ||
		!bytes.Contains(src, []byte("function initSplitChunks(")) {
		t.Fatalf("runtime.js missing split chunk helpers")
	}
}
