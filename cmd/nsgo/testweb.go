package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/nsgo-dev/nsgo/internal/keystroke"
)

// webTestCachePage compiles app.wasm once per pooled BrowserContext and hands
// the compiled WebAssembly.Module over postMessage to each test tab it opens
// in the same agent cluster.
const webTestCachePage = `<!doctype html>
<html>
<head><meta charset="utf-8"></head>
<body>
<script type="module">
const compiled = WebAssembly.compileStreaming(fetch("app.wasm"));
globalThis.__nsgoOpenTest = () => window.open("about:blank", "_blank") !== null;
addEventListener("message", async (e) => {
  if (e.origin !== location.origin || e.data !== "nsgo-wasm-module" || !e.source) {
    return;
  }
  try {
    const module = await compiled;
    e.source.postMessage({ type: "nsgo-wasm-module", module }, location.origin);
  } catch (err) {
    e.source.postMessage({ type: "nsgo-wasm-error", error: String(err) }, location.origin);
  }
});
compiled
  .then(() => nsgoWasmCache("ok"))
  .catch((err) => nsgoWasmCache("err:" + String(err)));
</script>
</body>
</html>
`

// webTestPage runs the test binary in the page: its arguments and
// environment come in the query, its exit goes to the tool through the
// nsgoTest binding. When opened by webTestCachePage, it instantiates the
// precompiled WebAssembly.Module from its opener before clearing window.opener,
// falling back to fetching and compiling app.wasm directly.
const webTestPage = `<!doctype html>
<html>
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>html, body { margin: 0; height: 100%; }</style>
<script src="wasm_exec.js"></script>
</head>
<body>
<script type="module">
import { wasmHelpers } from "./nsgo.js";

const query = new URLSearchParams(location.search);
const go = new Go();
go.argv = ["test"].concat(JSON.parse(query.get("args") || "[]"));
go.env = JSON.parse(query.get("env") || "{}");
go.env.NSGO_BASE = new URL(".", document.baseURI).href;
go.exit = (code) => nsgoTest(JSON.stringify({ op: "exit", code }));
const mark = (name) => {
  const entry = performance.mark?.(name);
  return entry && typeof entry.startTime === "number" ? entry.startTime : performance.now();
};
const timings = { fetchStart: mark("nsgo:wasm-fetch-start"), responseEnd: 0, compileEnd: 0, mainStart: 0 };
const loadCachedModule = () => {
  const opener = window.opener;
  if (!opener) {
    return null;
  }
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      removeEventListener("message", onMessage);
      reject(new Error("cached wasm module timed out"));
    }, 5000);
    const onMessage = (e) => {
      if (e.origin !== location.origin || !e.data) {
        return;
      }
      if (e.data.type === "nsgo-wasm-module") {
        clearTimeout(timer);
        removeEventListener("message", onMessage);
        resolve(e.data.module);
      } else if (e.data.type === "nsgo-wasm-error") {
        clearTimeout(timer);
        removeEventListener("message", onMessage);
        reject(new Error(e.data.error));
      }
    };
    addEventListener("message", onMessage);
    opener.postMessage("nsgo-wasm-module", location.origin);
  }).finally(() => {
    window.opener = null;
  });
};
const fetchAndInstantiate = () => fetch("app.wasm")
  .then((response) => {
    const body = response.body.pipeThrough(new TransformStream({
      flush() { timings.responseEnd = mark("nsgo:wasm-response-end"); },
    }));
    return WebAssembly.instantiateStreaming(
      new Response(body, { headers: { "Content-Type": "application/wasm" } }), go.importObject,
    );
  });
const cached = loadCachedModule();
const instantiated = cached
  ? cached.then((module) => {
      timings.responseEnd = mark("nsgo:wasm-response-end");
      return WebAssembly.instantiate(module, go.importObject).then((instance) => ({ module, instance }));
    }).catch(() => fetchAndInstantiate())
  : fetchAndInstantiate();
instantiated
  .then((r) => {
    if (!timings.responseEnd) timings.responseEnd = mark("nsgo:wasm-response-end");
    timings.compileEnd = mark("nsgo:wasm-compile-end");
    timings.mainStart = mark("nsgo:main-start");
    globalThis.__nsgoWasm = {
      module: r.module,
      exec: new URL("wasm_exec.js", document.baseURI).href,
      worker: new URL("nsgo-worker.js", document.baseURI).href,
      timings,
      ...wasmHelpers,
    };
    go.env.NSGO_WASM = "__nsgoWasm";
    go.run(r.instance);
  })
  .catch((e) => { console.error(String(e)); go.exit(2); });
</script>
</body>
</html>
`

// webTestWorkers is how many BrowserContexts of one headless browser run tests at once by default: two keep a multi-core runner busy without starving the browser's shared audio and SwiftShader threads or a container's /dev/shm; -- -parallel=N overrides it.
func webTestWorkers() int {
	return min(max(1, runtime.NumCPU()/2), 2)
}

// webTestRunner serves the test build on this machine and runs each test in a fresh browser context unless the caller opts into sharing a context per worker.
func webTestRunner(ctx context.Context, p *project, dir string) (targetRunner, error) {
	if err := buildWeb(ctx, p, dir, true); err != nil {
		return targetRunner{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "wasm-cache.html"), []byte(webTestCachePage), 0o644); err != nil {
		return targetRunner{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "test.html"), []byte(webTestPage), 0o644); err != nil {
		return targetRunner{}, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return targetRunner{}, err
	}
	srv := &http.Server{Handler: http.FileServer(http.Dir(dir))}
	go srv.Serve(ln)
	browser, err := startBrowser(ctx)
	if err != nil {
		srv.Close()
		return targetRunner{}, err
	}
	origin := fmt.Sprintf("http://%s", ln.Addr())
	base := origin + "/test.html"
	pool := newWebTestPool(browser, origin, origin+"/wasm-cache.html")
	return targetRunner{
		run: func(ctx context.Context, args, env []string, out io.Writer) (int, error) {
			return runWebTest(ctx, browser, pool, base, args, env, out)
		},
		close: func() {
			if pool != nil {
				pool.close()
			}
			browser.close()
			srv.Close()
		},
		parallel: webTestWorkers(),
	}, nil
}

// webTestPool keeps one BrowserContext per concurrent worker so app.wasm is
// compiled once per worker instead of once per test, while each test still
// gets a fresh tab and clean origin storage, cookies and permissions.
type webTestPool struct {
	b        *cdp
	origin   string
	cacheURL string

	mu     sync.Mutex
	closed bool
	idle   []*webTestSlot
}

type webTestSlot struct {
	b             *cdp
	origin        string
	contextID     string
	cacheTargetID string
	cacheSession  string
}

func newWebTestPool(b *cdp, origin, cacheURL string) *webTestPool {
	// Reset clears only the test origin's storage. Other origins and the HTTP cache can retain state across tests.
	if os.Getenv("NSGO_WEB_TEST_POOL") != "1" {
		return nil
	}
	return &webTestPool{b: b, origin: origin, cacheURL: cacheURL}
}

func (p *webTestPool) acquire(ctx context.Context) (*webTestSlot, error) {
	p.mu.Lock()
	if n := len(p.idle); n > 0 {
		slot := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return slot, nil
	}
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return nil, fmt.Errorf("web test pool closed")
	}
	return newWebTestSlot(ctx, p.b, p.origin, p.cacheURL)
}

func (p *webTestPool) release(slot *webTestSlot, healthy bool) {
	if slot == nil {
		return
	}
	if !healthy || slot.reset() != nil {
		slot.dispose()
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		slot.dispose()
		return
	}
	p.idle = append(p.idle, slot)
	p.mu.Unlock()
}

func (p *webTestPool) close() {
	p.mu.Lock()
	p.closed = true
	idle := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, slot := range idle {
		slot.dispose()
	}
}

func newWebTestSlot(ctx context.Context, b *cdp, origin, cacheURL string) (*webTestSlot, error) {
	raw, err := b.call("", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true})
	if err != nil {
		return nil, err
	}
	var bctx struct{ BrowserContextID string }
	if err := json.Unmarshal(raw, &bctx); err != nil {
		return nil, err
	}
	slot := &webTestSlot{b: b, origin: origin, contextID: bctx.BrowserContextID}
	raw, err = b.call("", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": slot.contextID})
	if err != nil {
		slot.dispose()
		return nil, err
	}
	var target struct{ TargetID string }
	if err := json.Unmarshal(raw, &target); err != nil {
		slot.dispose()
		return nil, err
	}
	slot.cacheTargetID = target.TargetID
	raw, err = b.call("", "Target.attachToTarget", map[string]any{"targetId": slot.cacheTargetID, "flatten": true})
	if err != nil {
		slot.dispose()
		return nil, err
	}
	var attached struct{ SessionID string }
	if err := json.Unmarshal(raw, &attached); err != nil {
		slot.dispose()
		return nil, err
	}
	slot.cacheSession = attached.SessionID

	ready := make(chan string, 1)
	b.onSession(slot.cacheSession, func(m cdpMessage) {
		if m.Method != "Runtime.bindingCalled" {
			return
		}
		var ev struct{ Name, Payload string }
		if json.Unmarshal(m.Params, &ev) != nil || ev.Name != "nsgoWasmCache" {
			return
		}
		select {
		case ready <- ev.Payload:
		default:
		}
	})
	defer b.offSession(slot.cacheSession)

	for _, call := range []struct {
		method string
		params any
	}{
		{"Runtime.enable", nil},
		{"Runtime.addBinding", map[string]any{"name": "nsgoWasmCache"}},
		{"Page.navigate", map[string]any{"url": cacheURL}},
	} {
		if _, err := b.call(slot.cacheSession, call.method, call.params); err != nil {
			slot.dispose()
			return nil, err
		}
	}
	select {
	case msg := <-ready:
		if msg != "ok" {
			slot.dispose()
			return nil, fmt.Errorf("compiling cached wasm module: %s", strings.TrimPrefix(msg, "err:"))
		}
		return slot, nil
	case <-b.done:
		slot.dispose()
		return nil, &targetDeviceLostError{fmt.Errorf("the browser exited: %v", b.exitErr)}
	case <-ctx.Done():
		slot.dispose()
		return nil, ctx.Err()
	}
}

func (s *webTestSlot) openBlank(ctx context.Context) (string, error) {
	beforeList, err := s.pageTargets()
	if err != nil {
		return "", err
	}
	before := make(map[string]bool, len(beforeList))
	for _, tid := range beforeList {
		before[tid] = true
	}
	raw, err := s.b.call(s.cacheSession, "Runtime.evaluate", map[string]any{
		"expression":    "globalThis.__nsgoOpenTest()",
		"userGesture":   true,
		"returnByValue": true,
	})
	if err != nil {
		return "", err
	}
	var res struct {
		Result struct{ Value any }
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Result.Value != true {
		return "", fmt.Errorf("window.open from wasm cache page returned %s", raw)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		targets, err := s.pageTargets()
		if err != nil {
			return "", err
		}
		for _, tid := range targets {
			if !before[tid] {
				return tid, nil
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("opened test tab did not appear in context %s", s.contextID)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-s.b.done:
			return "", &targetDeviceLostError{fmt.Errorf("the browser exited: %v", s.b.exitErr)}
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (s *webTestSlot) pageTargets() ([]string, error) {
	raw, err := s.b.call("", "Target.getTargets", nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		TargetInfos []struct {
			TargetID         string `json:"targetId"`
			Type             string `json:"type"`
			BrowserContextID string `json:"browserContextId"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	var ids []string
	for _, info := range list.TargetInfos {
		if info.BrowserContextID == s.contextID && info.Type == "page" && info.TargetID != s.cacheTargetID {
			ids = append(ids, info.TargetID)
		}
	}
	return ids, nil
}

const webTestClearStorageTypes = "cookies,file_systems,indexeddb,local_storage,websql,service_workers,cache_storage,interest_groups,shared_storage"

func (s *webTestSlot) reset() error {
	targets, err := s.pageTargets()
	if err != nil {
		return err
	}
	for _, tid := range targets {
		_, _ = s.b.call("", "Target.closeTarget", map[string]any{"targetId": tid})
	}
	for deadline := time.Now().Add(500 * time.Millisecond); len(targets) > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
		targets, err = s.pageTargets()
		if err != nil {
			return err
		}
	}
	if len(targets) > 0 {
		return fmt.Errorf("test tab did not close in context %s", s.contextID)
	}
	if _, err := s.b.call(s.cacheSession, "Storage.clearDataForOrigin", map[string]any{
		"origin":       s.origin,
		"storageTypes": webTestClearStorageTypes,
	}); err != nil {
		return err
	}
	if _, err := s.b.call("", "Storage.clearCookies", map[string]any{"browserContextId": s.contextID}); err != nil {
		return err
	}
	if _, err := s.b.call("", "Browser.resetPermissions", map[string]any{"browserContextId": s.contextID}); err != nil {
		return err
	}
	return nil
}

func (s *webTestSlot) dispose() {
	if s.cacheSession != "" {
		s.b.offSession(s.cacheSession)
	}
	if s.contextID != "" {
		s.b.call("", "Target.disposeBrowserContext", map[string]any{"browserContextId": s.contextID})
	}
}

// webModifiers is the modifier state the page sends across the test bridge.
type webModifiers struct {
	Control, Alt, Shift, Platform bool
}

// webOp is what the page asks the tool to do.
type webOp struct {
	ID        int          `json:"id"`
	Op        string       `json:"op"`
	X         float64      `json:"x"`
	Y         float64      `json:"y"`
	DX        float64      `json:"dx"`
	DY        float64      `json:"dy"`
	Hold      int64        `json:"hold,omitempty"`
	Modifiers webModifiers `json:"modifiers"`
	Path      []struct {
		X, Y float64
	} `json:"path,omitempty"`
	Scales []float32 `json:"scales,omitempty"`
	Text   string    `json:"text,omitempty"`
	Key    string    `json:"key,omitempty"`
	Button string    `json:"button,omitempty"`
	Width  float64   `json:"width,omitempty"`
	Height float64   `json:"height,omitempty"`
	Code   int       `json:"code,omitempty"`
	// Position is the physical position keyCodeDown and keyCodeUp press, as KeyboardEvent.code names it; Key is then the US layout's key there.
	Position string `json:"position,omitempty"`
}

// webAutomationWidth and webAutomationHeight are the CSS viewport size of nsgo dev -target web -automation's browser.
const (
	webAutomationWidth  = 1280
	webAutomationHeight = 800
)

// webPageOptions configure a page opened over CDP with the nsgoTest binding.
type webPageOptions struct {
	url           string
	width, height int
	out           io.Writer
	// onExit, when set, handles an "exit" op instead of answering it through the page.
	onExit func(int)
}

// openWebPage opens a page in a fresh browser context of b, installs the nsgoTest binding at opts.width×opts.height CSS pixels, routes console output and binding calls, and navigates to opts.url.
func openWebPage(b *cdp, opts webPageOptions) (*webPage, func(), error) {
	raw, err := b.call("", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true})
	if err != nil {
		return nil, nil, err
	}
	var bctx struct{ BrowserContextID string }
	if err := json.Unmarshal(raw, &bctx); err != nil {
		return nil, nil, err
	}
	dispose := func() {
		b.call("", "Target.disposeBrowserContext", map[string]any{"browserContextId": bctx.BrowserContextID})
	}
	raw, err = b.call("", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bctx.BrowserContextID})
	if err != nil {
		dispose()
		return nil, nil, err
	}
	var target struct{ TargetID string }
	if err := json.Unmarshal(raw, &target); err != nil {
		dispose()
		return nil, nil, err
	}
	return attachWebPage(b, target.TargetID, opts, dispose)
}

// attachWebPage attaches to an existing page target in b, installs the nsgoTest
// binding at opts.width×opts.height CSS pixels, routes console output and
// binding calls, navigates to opts.url, and runs releaseTarget on cleanup.
func attachWebPage(b *cdp, targetID string, opts webPageOptions, releaseTarget func()) (*webPage, func(), error) {
	var session string
	cleanup := sync.OnceFunc(func() {
		if session != "" {
			b.offSession(session)
		}
		if releaseTarget != nil {
			releaseTarget()
		}
	})
	raw, err := b.call("", "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true})
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	var attached struct{ SessionID string }
	if err := json.Unmarshal(raw, &attached); err != nil {
		cleanup()
		return nil, nil, err
	}
	session = attached.SessionID
	page := &webPage{b: b, session: session}

	var outMu sync.Mutex
	write := func(s string) {
		if opts.out == nil {
			return
		}
		outMu.Lock()
		io.WriteString(opts.out, s)
		outMu.Unlock()
	}
	b.onSession(session, func(m cdpMessage) {
		switch m.Method {
		case "Runtime.consoleAPICalled":
			write(formatConsoleEvent(m.Params))
		case "Runtime.exceptionThrown":
			write(formatExceptionEvent(m.Params))
		case "Page.frameNavigated":
			var ev struct {
				Frame struct {
					ParentID string `json:"parentId"`
				} `json:"frame"`
			}
			if json.Unmarshal(m.Params, &ev) == nil && ev.Frame.ParentID == "" {
				page.resetHeld()
			}
		case "Runtime.bindingCalled":
			var ev struct{ Name, Payload string }
			if err := json.Unmarshal(m.Params, &ev); err != nil {
				return
			}
			var op webOp
			if ev.Name != "nsgoTest" || json.Unmarshal([]byte(ev.Payload), &op) != nil {
				return
			}
			if op.Op == "exit" && opts.onExit != nil {
				opts.onExit(op.Code)
				return
			}
			// Off the reading goroutine: an op calls the browser itself.
			go page.answer(op)
		}
	})
	for _, call := range []struct {
		method string
		params any
	}{
		{"Runtime.enable", nil},
		{"Page.enable", nil},
		{"Runtime.addBinding", map[string]any{"name": "nsgoTest"}},
		{"Emulation.setDeviceMetricsOverride", map[string]any{"width": opts.width, "height": opts.height, "deviceScaleFactor": webTestScale, "mobile": false}},
		// Each page keeps focus while other contexts' pages open beside it, so its lifecycle stays active and its held keys and buttons stay down.
		{"Emulation.setFocusEmulationEnabled", map[string]any{"enabled": true}},
	} {
		if _, err := b.call(session, call.method, call.params); err != nil {
			cleanup()
			return nil, nil, err
		}
	}
	if _, err := b.call(session, "Page.navigate", map[string]any{"url": opts.url}); err != nil {
		cleanup()
		return nil, nil, err
	}
	return page, cleanup, nil
}

// openWebAutomation opens targetURL in b with the nsgoTest binding installed for nsgo dev -target web -automation, writing console output and uncaught exceptions to out.
func openWebAutomation(b *cdp, targetURL string, out io.Writer) (*webPage, func(), error) {
	return openWebPage(b, webPageOptions{
		url:    targetURL,
		width:  webAutomationWidth,
		height: webAutomationHeight,
		out:    out,
	})
}

func formatConsoleEvent(params json.RawMessage) string {
	var ev struct {
		Args []struct {
			Value       any
			Description string
		}
	}
	if err := json.Unmarshal(params, &ev); err != nil {
		return ""
	}
	var parts []string
	for _, a := range ev.Args {
		if s, ok := a.Value.(string); ok {
			parts = append(parts, s)
		} else if a.Description != "" {
			parts = append(parts, a.Description)
		} else {
			parts = append(parts, fmt.Sprint(a.Value))
		}
	}
	return strings.Join(parts, " ") + "\n"
}

func formatExceptionEvent(params json.RawMessage) string {
	var ev struct {
		ExceptionDetails struct {
			Text      string
			Exception struct{ Description string }
		}
	}
	if err := json.Unmarshal(params, &ev); err != nil {
		return "uncaught: " + err.Error() + "\n"
	}
	return "uncaught: " + ev.ExceptionDetails.Text + " " + ev.ExceptionDetails.Exception.Description + "\n"
}

// runWebTest runs one test's process in a fresh page of a pooled context,
// falling back to a fresh context when pooling is unavailable.
func runWebTest(ctx context.Context, b *cdp, pool *webTestPool, base string, args, env []string, out io.Writer) (int, error) {
	argData, _ := json.Marshal(args)
	envMap := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	envData, _ := json.Marshal(envMap)
	u := base + "?args=" + url.QueryEscape(string(argData)) + "&env=" + url.QueryEscape(string(envData))
	exited := make(chan int, 1)
	opts := webPageOptions{
		url:    u,
		width:  390,
		height: 844,
		out:    out,
		onExit: func(code int) {
			select {
			case exited <- code:
			default:
			}
		},
	}

	var (
		slot    *webTestSlot
		cleanup func()
		err     error
		healthy bool
	)
	if pool != nil {
		if s, serr := pool.acquire(ctx); serr == nil {
			if targetID, terr := s.openBlank(ctx); terr == nil {
				_, cleanup, err = attachWebPage(b, targetID, opts, func() {
					b.call("", "Target.closeTarget", map[string]any{"targetId": targetID})
				})
				if err == nil {
					slot = s
				} else {
					pool.release(s, false)
				}
			} else {
				pool.release(s, false)
				if ctx.Err() != nil {
					return -1, ctx.Err()
				}
				select {
				case <-b.done:
					return -1, &targetDeviceLostError{fmt.Errorf("the browser exited: %v", b.exitErr)}
				default:
				}
			}
		} else if ctx.Err() != nil {
			return -1, ctx.Err()
		} else {
			select {
			case <-b.done:
				return -1, &targetDeviceLostError{fmt.Errorf("the browser exited: %v", b.exitErr)}
			default:
			}
		}
	}
	if slot == nil && cleanup == nil {
		_, cleanup, err = openWebPage(b, opts)
		if err != nil {
			return -1, err
		}
	}
	defer func() {
		cleanup()
		if slot != nil {
			pool.release(slot, healthy)
		}
	}()
	select {
	case code := <-exited:
		healthy = true
		return code, nil
	case <-b.done:
		return -1, &targetDeviceLostError{fmt.Errorf("the browser exited: %v", b.exitErr)}
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

// webPage is a test's page and its session.
type webPage struct {
	b       *cdp
	session string
	// heldMu guards held, the modifiers bitmask of the modifier keys the keyDown op holds, which every key event after it carries, down, the physical keys it holds with the modifier bit of each, and buttons, the held mouse button bitmask.
	heldMu  sync.Mutex
	held    int
	down    map[string]int
	buttons int
}

func (p *webPage) resetHeld() {
	p.heldMu.Lock()
	p.held = 0
	p.down = nil
	p.heldMu.Unlock()
}

func (p *webPage) call(method string, params any) (json.RawMessage, error) {
	return p.b.call(p.session, method, params)
}

func (p *webPage) mouse(kind string, x, y float64, button string, buttons, clicks int) error {
	return p.mouseWith(kind, x, y, button, buttons, clicks, webModifiers{})
}

func (p *webPage) mouseWith(kind string, x, y float64, button string, buttons, clicks int, mods webModifiers) error {
	var flags int
	if mods.Alt {
		flags |= 1
	}
	if mods.Control {
		flags |= 2
	}
	if mods.Platform {
		flags |= 4
	}
	if mods.Shift {
		flags |= 8
	}
	params := map[string]any{"type": kind, "x": x, "y": y, "button": button, "buttons": buttons, "clickCount": clicks, "modifiers": flags}
	_, err := p.call("Input.dispatchMouseEvent", params)
	return err
}

// answer does op with the browser's trusted input and tells the page.
func (p *webPage) answer(op webOp) {
	var data any
	err := p.do(op, &data)
	r := map[string]any{"data": data}
	if err != nil {
		r["error"] = err.Error()
	}
	reply, _ := json.Marshal(r)
	p.call("Runtime.evaluate", map[string]any{"expression": fmt.Sprintf("nsgoTestReply(%d, %s)", op.ID, mustJSON(string(reply)))})
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// webTestScale is the device scale of the page tests run in.
const webTestScale = 2

// pinch sends two trusted touches around one center. The browser finds
// their targets and dispatches the pointer events the app uses.
func (p *webPage) pinch(op webOp) error {
	type touchPoint struct {
		X  float64 `json:"x"`
		Y  float64 `json:"y"`
		ID int     `json:"id"`
	}
	points := func(scale float32) []touchPoint {
		const radius = 12
		d := radius * float64(scale)
		return []touchPoint{{X: op.X - d, Y: op.Y, ID: 0}, {X: op.X + d, Y: op.Y, ID: 1}}
	}
	send := func(kind string, points []touchPoint) error {
		_, err := p.call("Input.dispatchTouchEvent", map[string]any{"type": kind, "touchPoints": points})
		return err
	}
	if err := send("touchStart", points(1)); err != nil {
		return err
	}
	for _, scale := range op.Scales {
		time.Sleep(16 * time.Millisecond)
		if err := send("touchMove", points(scale)); err != nil {
			_ = send("touchCancel", []touchPoint{})
			return err
		}
	}
	return send("touchEnd", []touchPoint{})
}

// touchDrag sends a single trusted touch dragged along op.Path so the browser
// runs its touch-action checks, touchmove listeners and native scroll handling.
func (p *webPage) touchDrag(op webOp) error {
	if len(op.Path) < 2 {
		return fmt.Errorf("a touch drag needs at least two points")
	}
	type touchPoint struct {
		X  float64 `json:"x"`
		Y  float64 `json:"y"`
		ID int     `json:"id"`
	}
	send := func(kind string, points []touchPoint) error {
		_, err := p.call("Input.dispatchTouchEvent", map[string]any{"type": kind, "touchPoints": points})
		return err
	}
	x, y := op.Path[0].X, op.Path[0].Y
	if err := send("touchStart", []touchPoint{{X: x, Y: y, ID: 0}}); err != nil {
		return err
	}
	for _, to := range op.Path[1:] {
		n := int(math.Max(math.Abs(to.X-x), math.Abs(to.Y-y))/10) + 1
		for i := 1; i <= n; i++ {
			time.Sleep(16 * time.Millisecond)
			f := float64(i) / float64(n)
			if err := send("touchMove", []touchPoint{{X: x + (to.X-x)*f, Y: y + (to.Y-y)*f, ID: 0}}); err != nil {
				_ = send("touchCancel", []touchPoint{})
				return err
			}
		}
		x, y = to.X, to.Y
	}
	time.Sleep(16 * time.Millisecond)
	return send("touchEnd", []touchPoint{})
}

func (p *webPage) do(op webOp, data *any) error {
	switch op.Op {
	case "viewport":
		_, err := p.call("Emulation.setDeviceMetricsOverride", map[string]any{
			"width": int(math.Round(op.Width)), "height": int(math.Round(op.Height)), "deviceScaleFactor": webTestScale, "mobile": false})
		return err
	case "press":
		if err := p.mouseWith("mouseMoved", op.X, op.Y, "none", 0, 0, op.Modifiers); err != nil {
			return err
		}
		if err := p.mouseWith("mousePressed", op.X, op.Y, "left", 1, 1, op.Modifiers); err != nil {
			return err
		}
		if op.Hold > 0 {
			time.Sleep(time.Duration(op.Hold+50) * time.Millisecond)
		}
		return p.mouseWith("mouseReleased", op.X, op.Y, "left", 0, 1, op.Modifiers)
	case "rightClick":
		if err := p.mouse("mousePressed", op.X, op.Y, "right", 2, 1); err != nil {
			return err
		}
		return p.mouse("mouseReleased", op.X, op.Y, "right", 0, 1)
	case "mouseDown", "mouseUp":
		bit := map[string]int{"left": 1, "right": 2, "middle": 4, "back": 8, "forward": 16}[op.Button]
		if bit == 0 {
			return fmt.Errorf("unknown mouse button %q", op.Button)
		}
		p.heldMu.Lock()
		if op.Op == "mouseDown" {
			p.buttons |= bit
		} else {
			p.buttons &^= bit
		}
		buttons := p.buttons
		p.heldMu.Unlock()
		kind := "mouseReleased"
		if op.Op == "mouseDown" {
			kind = "mousePressed"
		}
		return p.mouseWith(kind, op.X, op.Y, op.Button, buttons, 1, op.Modifiers)
	case "blurWindow":
		p.heldMu.Lock()
		p.held, p.down, p.buttons = 0, nil, 0
		p.heldMu.Unlock()
		_, err := p.call("Runtime.evaluate", map[string]any{"expression": `window.dispatchEvent(new Event("blur"))`})
		return err
	case "hover":
		return p.mouse("mouseMoved", op.X, op.Y, "none", 0, 0)
	case "drag":
		if len(op.Path) == 0 {
			return fmt.Errorf("an empty drag")
		}
		x, y := op.Path[0].X, op.Path[0].Y
		if err := p.mouse("mouseMoved", x, y, "none", 0, 0); err != nil {
			return err
		}
		if err := p.mouse("mousePressed", x, y, "left", 1, 1); err != nil {
			return err
		}
		time.Sleep(time.Duration(max(op.Hold, 100)) * time.Millisecond)
		for _, to := range op.Path[1:] {
			n := int(math.Max(math.Abs(to.X-x), math.Abs(to.Y-y))/10) + 1
			for i := 1; i <= n; i++ {
				f := float64(i) / float64(n)
				if err := p.mouse("mouseMoved", x+(to.X-x)*f, y+(to.Y-y)*f, "left", 1, 0); err != nil {
					return err
				}
				time.Sleep(16 * time.Millisecond)
			}
			x, y = to.X, to.Y
		}
		// Rest before the release, as a hand does, so a browser drag has the page's last dragover answer when it drops.
		for range 6 {
			if err := p.mouse("mouseMoved", x, y, "left", 1, 0); err != nil {
				return err
			}
			time.Sleep(16 * time.Millisecond)
		}
		return p.mouse("mouseReleased", x, y, "left", 0, 1)
	case "pinch":
		return p.pinch(op)
	case "touchDrag":
		return p.touchDrag(op)
	case "scroll":
		if err := p.mouse("mouseMoved", op.X, op.Y, "none", 0, 0); err != nil {
			return err
		}
		n := int(math.Max(math.Abs(op.DX), math.Abs(op.DY))/20) + 1
		// Small pixel deltas follow the touchpad path, including OnWheel.
		for range n {
			if _, err := p.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseWheel", "x": op.X, "y": op.Y,
				"deltaX": op.DX / float64(n), "deltaY": op.DY / float64(n)}); err != nil {
				return err
			}
			time.Sleep(16 * time.Millisecond)
		}
		return nil
	case "type":
		for _, r := range op.Text {
			if r == '\n' {
				if err := p.key("enter"); err != nil {
					return err
				}
				continue
			}
			s := string(r)
			for _, kind := range []string{"keyDown", "keyUp"} {
				params := map[string]any{"type": kind, "key": s}
				if kind == "keyDown" {
					params["text"], params["unmodifiedText"] = s, s
				}
				if _, err := p.call("Input.dispatchKeyEvent", params); err != nil {
					return err
				}
			}
		}
		return nil
	case "compose":
		// Chrome's input method path: the page hears the composition
		// events an IME's marked text makes.
		n := len(utf16.Encode([]rune(op.Text)))
		_, err := p.call("Input.imeSetComposition", map[string]any{"text": op.Text, "selectionStart": n, "selectionEnd": n})
		return err
	case "commit":
		_, err := p.call("Input.insertText", map[string]any{"text": op.Text})
		return err
	case "key":
		return p.key(op.Key)
	case "keyDown":
		return p.keyDown(op.Key)
	case "keyUp":
		return p.keyUp(op.Key)
	case "keyCodeDown", "keyCodeUp":
		k, location, name, err := positionWebKey(op.Position, op.Key)
		if err != nil {
			return err
		}
		if op.Op == "keyCodeDown" {
			return p.holdDown(k, location, name)
		}
		return p.holdUp(k, location, op.Position)
	case "screenshot":
		raw, err := p.call("Page.captureScreenshot", map[string]any{"format": "png"})
		if err != nil {
			return err
		}
		var shot struct{ Data string }
		if err := json.Unmarshal(raw, &shot); err != nil {
			return err
		}
		*data = shot.Data
		return nil
	}
	return fmt.Errorf("unknown op %q", op.Op)
}

// cdpKey is a key as the browser's key events name it: its DOM key and code, its Windows key code and the text it types.
type cdpKey struct {
	key, code string
	vk        int
	text      string
}

// cdpKeys are the DOM key, code and Windows key code of the keys tests name.
var cdpKeys = map[string]cdpKey{
	"enter": {"Enter", "Enter", 13, "\r"}, "return": {"Enter", "Enter", 13, "\r"}, "backspace": {"Backspace", "Backspace", 8, ""},
	"escape": {"Escape", "Escape", 27, ""}, "tab": {"Tab", "Tab", 9, ""}, "space": {" ", "Space", 32, " "},
	"delete": {"Delete", "Delete", 46, ""}, "left": {"ArrowLeft", "ArrowLeft", 37, ""}, "up": {"ArrowUp", "ArrowUp", 38, ""},
	"right": {"ArrowRight", "ArrowRight", 39, ""}, "down": {"ArrowDown", "ArrowDown", 40, ""},
	"home": {"Home", "Home", 36, ""}, "end": {"End", "End", 35, ""}, "pageup": {"PageUp", "PageUp", 33, ""},
	"pagedown": {"PageDown", "PageDown", 34, ""}, "shift": {"Shift", "ShiftLeft", 16, ""},
	"ctrl": {"Control", "ControlLeft", 17, ""}, "control": {"Control", "ControlLeft", 17, ""},
	"alt": {"Alt", "AltLeft", 18, ""}, "option": {"Alt", "AltLeft", 18, ""},
	"meta": {"Meta", "MetaLeft", 91, ""}, "cmd": {"Meta", "MetaLeft", 91, ""}, "command": {"Meta", "MetaLeft", 91, ""},
}

// macCommands are the editing commands Chrome on macOS runs for keys, as Playwright sends them: without them its headless build edits nothing.
var macCommands = map[string]string{
	"backspace": "deleteBackward", "delete": "deleteForward", "left": "moveLeft", "right": "moveRight",
	"up": "moveUp", "down": "moveDown", "home": "moveToBeginningOfLine", "end": "moveToEndOfLine",
	"shift+left": "moveLeftAndModifySelection", "shift+right": "moveRightAndModifySelection",
	"meta+a": "selectAll", "meta+c": "copy", "meta+x": "cut", "meta+v": "paste", "meta+z": "undo",
}

// key presses key ("Enter", "mod+a") with the browser's key events, with the modifiers keyDown holds as well as its own.
func (p *webPage) key(key string) error {
	k, name, mods, err := parseWebKey(key)
	if err != nil {
		return err
	}
	p.heldMu.Lock()
	mods |= p.held
	p.heldMu.Unlock()
	if err := p.sendKeyDown(k, 0, name, mods|modifierBit(k.key), false); err != nil {
		return err
	}
	return p.sendKeyUp(k, 0, mods)
}

// keyDown holds key, one key without modifiers, down until keyUp: a modifier's bit joins every key event after it. A key it already holds goes down again as an auto-repeat.
func (p *webPage) keyDown(key string) error {
	k, name, mods, err := parseWebKey(key)
	if err != nil {
		return err
	}
	if mods != 0 {
		return fmt.Errorf("%q is a chord: a key held is one key", key)
	}
	return p.holdDown(k, 0, name)
}

// positionKeys are the DOM key location and Windows key code of positions whose US key names another position's: the right-hand modifiers, and the keypad's digits and point, which Num Lock types.
var positionKeys = map[string]struct{ location, vk int }{
	"ShiftRight": {2, 16}, "ControlRight": {2, 17}, "AltRight": {2, 18}, "MetaRight": {2, 92}, "NumpadDecimal": {3, 110},
	"Numpad0": {3, 96}, "Numpad1": {3, 97}, "Numpad2": {3, 98}, "Numpad3": {3, 99}, "Numpad4": {3, 100},
	"Numpad5": {3, 101}, "Numpad6": {3, 102}, "Numpad7": {3, 103}, "Numpad8": {3, 104}, "Numpad9": {3, 105},
}

// positionWebKey is the key event for the physical position code, carrying name, the US layout's key there, with the position as its code, and its DOM key location: 0 for the standard keys, 2 for a right-hand modifier and 3 for the keypad.
func positionWebKey(code, name string) (k cdpKey, location int, _ string, _ error) {
	k, name, mods, err := parseWebKey(name)
	if err != nil {
		return k, 0, "", err
	}
	if mods != 0 {
		return k, 0, "", fmt.Errorf("%q is a chord: a position holds one key", name)
	}
	k.code = code
	if pk, ok := positionKeys[code]; ok {
		location, k.vk = pk.location, pk.vk
	}
	return k, location, name, nil
}

// holdDown sends k going down and holds it, a modifier's bit joining the events after it, as keyDown does.
func (p *webPage) holdDown(k cdpKey, location int, name string) error {
	p.heldMu.Lock()
	if p.down == nil {
		p.down = map[string]int{}
	}
	_, repeat := p.down[heldCode(k)]
	p.down[heldCode(k)] = modifierBit(k.key)
	p.held |= modifierBit(k.key)
	mods := p.held
	p.heldMu.Unlock()
	return p.sendKeyDown(k, location, name, mods, repeat)
}

// keyUp lets key, which keyDown holds, come up, its own modifier bit no longer among those its event and the ones after it carry.
func (p *webPage) keyUp(key string) error {
	k, _, mods, err := parseWebKey(key)
	if err != nil {
		return err
	}
	if mods != 0 {
		return fmt.Errorf("%q is a chord: a key held is one key", key)
	}
	return p.holdUp(k, 0, key)
}

// holdUp lets k, which holdDown held, come up, as keyUp does.
func (p *webPage) holdUp(k cdpKey, location int, key string) error {
	p.heldMu.Lock()
	if _, held := p.down[heldCode(k)]; !held {
		p.heldMu.Unlock()
		return fmt.Errorf("%q is not held", key)
	}
	delete(p.down, heldCode(k))
	// A modifier stays held while its other key is, as KeyDown of its name and KeyCodeDown of its other side can hold both.
	p.held = 0
	for _, bit := range p.down {
		p.held |= bit
	}
	mods := p.held
	p.heldMu.Unlock()
	return p.sendKeyUp(k, location, mods)
}

// heldCode is the physical key k is held by, as the page pairs a key's up with its down.
func heldCode(k cdpKey) string {
	if k.code != "" {
		return k.code
	}
	return k.key
}

// parseWebKey returns the key key ("Enter", "mod+a") names, its name without modifiers and the modifiers bitmask of its chord.
func parseWebKey(key string) (k cdpKey, name string, mods int, err error) {
	modifiers, name := keystroke.Split(strings.ToLower(key))
	for _, m := range modifiers {
		switch m {
		case "mod":
			if runtime.GOOS == "darwin" {
				mods |= 4
			} else {
				mods |= 2
			}
		case "cmd", "meta", "command":
			mods |= 4
		case "ctrl", "control":
			mods |= 2
		case "alt", "option":
			mods |= 1
		case "shift":
			mods |= 8
		default:
			return k, "", 0, fmt.Errorf("unknown modifier %q in %q", m, key)
		}
	}
	k, ok := cdpKeys[name]
	if !ok && utf8.RuneCountInString(name) == 1 {
		c := name[0]
		switch {
		case c >= 'a' && c <= 'z':
			k.key, k.code, k.vk, k.text = name, "Key"+strings.ToUpper(name), int(c-'a')+65, name
		case c >= '0' && c <= '9':
			k.key, k.code, k.vk, k.text = name, "Digit"+name, int(c), name
		default:
			k.key, k.text = name, name
		}
		ok = true
	}
	if n, err := strconv.Atoi(strings.TrimPrefix(name, "f")); !ok && err == nil && name[0] == 'f' && n >= 1 && n <= 24 {
		f := "F" + strconv.Itoa(n)
		k.key, k.code, k.vk, ok = f, f, 111+n, true
	}
	if !ok {
		return k, "", 0, fmt.Errorf("unknown key %q", key)
	}
	return k, name, mods, nil
}

// modifierBit is the bit a modifier key, by its DOM key, sets in a key event's modifiers bitmask, or 0 for another key.
func modifierBit(key string) int {
	switch key {
	case "Shift":
		return 8
	case "Control":
		return 2
	case "Alt":
		return 1
	case "Meta":
		return 4
	}
	return 0
}

// sendKeyDown sends k going down with mods held, its own bit among them when it is a modifier, as the browser reports a modifier pressed alone.
func (p *webPage) sendKeyDown(k cdpKey, location int, name string, mods int, repeat bool) error {
	down := map[string]any{"type": "rawKeyDown", "key": k.key, "code": k.code, "windowsVirtualKeyCode": k.vk, "modifiers": mods, "location": location}
	if k.text != "" && mods&^8 == 0 {
		down["type"], down["text"], down["unmodifiedText"] = "keyDown", k.text, k.text
	}
	if repeat {
		down["autoRepeat"] = true
	}
	if runtime.GOOS == "darwin" {
		var prefix strings.Builder
		for _, m := range []struct {
			bit  int
			name string
		}{{2, "ctrl+"}, {1, "alt+"}, {8, "shift+"}, {4, "meta+"}} {
			if mods&^modifierBit(k.key)&m.bit != 0 {
				prefix.WriteString(m.name)
			}
		}
		if c := macCommands[prefix.String()+name]; c != "" {
			down["commands"] = []string{c}
		}
	}
	_, err := p.call("Input.dispatchKeyEvent", down)
	return err
}

// sendKeyUp sends k coming up with mods still held.
func (p *webPage) sendKeyUp(k cdpKey, location int, mods int) error {
	_, err := p.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": k.key, "code": k.code,
		"windowsVirtualKeyCode": k.vk, "modifiers": mods, "location": location})
	return err
}
