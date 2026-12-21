package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebTestPoolRequiresOptIn(t *testing.T) {
	for _, value := range []string{"", "0", "false", "1"} {
		t.Setenv("NSGO_WEB_TEST_POOL", value)
		pool := newWebTestPool(nil, "http://localhost", "http://localhost/wasm-cache.html")
		if got, want := pool != nil, value == "1"; got != want {
			t.Errorf("NSGO_WEB_TEST_POOL=%q enabled pooling = %t, want %t", value, got, want)
		}
	}
}

// TestWebTestPoolReusesCompiledWasmModule verifies that pooled web test BrowserContexts fetch and compile app.wasm once per worker instead of once per test while keeping web.LoadTimings monotonic and positive.
func TestWebTestPoolReusesCompiledWasmModule(t *testing.T) {
	t.Setenv("NSGO_WEB_TEST_POOL", "1")
	if testing.Short() {
		t.Skip("builds a web test binary and runs it in a browser")
	}
	if _, err := findBrowser(); err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	p, err := loadForTest("../../web", nil)
	if err != nil {
		t.Fatal(err)
	}
	p.testBinary = true
	dir := t.TempDir()
	if err := buildWeb(ctx, p, dir, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wasm-cache.html"), []byte(webTestCachePage), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test.html"), []byte(webTestPage), 0o644); err != nil {
		t.Fatal(err)
	}

	var wasmFetches atomic.Int64
	files := http.FileServer(http.Dir(dir))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app.wasm" {
			wasmFetches.Add(1)
		}
		files.ServeHTTP(w, r)
	})}
	go srv.Serve(ln)
	defer srv.Close()

	browser, err := startBrowser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.close()

	origin := fmt.Sprintf("http://%s", ln.Addr())
	pool := newWebTestPool(browser, origin, origin+"/wasm-cache.html")
	defer pool.close()

	for i := range 4 {
		var out bytes.Buffer
		code, err := runWebTest(ctx, browser, pool, origin+"/test.html", []string{"-test.v", "-test.run=^TestLoadTimings$"}, nil, &out)
		if err != nil || code != 0 {
			t.Fatalf("run %d: code=%d err=%v\n%s", i, code, err, out.String())
		}
		if !strings.Contains(out.String(), "PASS: TestLoadTimings") {
			t.Fatalf("run %d did not run TestLoadTimings:\n%s", i, out.String())
		}
	}
	if got := wasmFetches.Load(); got != 1 {
		t.Fatalf("app.wasm fetched %d times across 4 serial tests on one worker, want 1", got)
	}
}

// TestWebTestPoolIsolatesStateBetweenTests verifies that a pooled BrowserContext clears window.opener before Go main runs and resets localStorage and cookies between tests while still reusing the compiled WebAssembly.Module.
func TestWebTestPoolIsolatesStateBetweenTests(t *testing.T) {
	t.Setenv("NSGO_WEB_TEST_POOL", "1")
	if testing.Short() {
		t.Skip("builds a web test binary and runs it in a browser")
	}
	if _, err := findBrowser(); err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	fixtureDir := t.TempDir()
	writeFiles(t, fixtureDir, map[string]string{
		"go.mod": "module example.com/webpooliso\n\ngo 1.26\n",
		"iso_test.go": `//go:build js && wasm

package webpooliso

import (
	"syscall/js"
	"testing"
)

func TestIsolatedState(t *testing.T) {
	g := js.Global()
	if !g.Get("opener").IsNull() {
		t.Fatalf("window.opener = %v, want null", g.Get("opener"))
	}
	ls := g.Get("localStorage")
	if got := ls.Call("getItem", "nsgo_pool_test"); !got.IsNull() {
		t.Fatalf("localStorage leaked %q from an earlier test", got.String())
	}
	ls.Call("setItem", "nsgo_pool_test", "dirty")

	doc := g.Get("document")
	if got := doc.Get("cookie").String(); got != "" {
		t.Fatalf("document.cookie leaked %q from an earlier test", got)
	}
	doc.Set("cookie", "nsgo_pool_cookie=dirty; path=/")
}
`,
	})

	p, err := loadForTest(fixtureDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.testBinary = true
	dir := t.TempDir()
	if err := buildWeb(ctx, p, dir, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wasm-cache.html"), []byte(webTestCachePage), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test.html"), []byte(webTestPage), 0o644); err != nil {
		t.Fatal(err)
	}

	var wasmFetches atomic.Int64
	files := http.FileServer(http.Dir(dir))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app.wasm" {
			wasmFetches.Add(1)
		}
		files.ServeHTTP(w, r)
	})}
	go srv.Serve(ln)
	defer srv.Close()

	browser, err := startBrowser(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer browser.close()

	origin := fmt.Sprintf("http://%s", ln.Addr())
	pool := newWebTestPool(browser, origin, origin+"/wasm-cache.html")
	defer pool.close()

	for i := range 3 {
		var out bytes.Buffer
		code, err := runWebTest(ctx, browser, pool, origin+"/test.html", []string{"-test.v", "-test.run=^TestIsolatedState$"}, nil, &out)
		if err != nil || code != 0 {
			t.Fatalf("run %d: code=%d err=%v\n%s", i, code, err, out.String())
		}
		if !strings.Contains(out.String(), "PASS: TestIsolatedState") {
			t.Fatalf("run %d did not run TestIsolatedState:\n%s", i, out.String())
		}
	}
	if got := wasmFetches.Load(); got != 1 {
		t.Fatalf("app.wasm fetched %d times across 3 serial runs, want 1", got)
	}
}
