//go:build js && wasm && nsgominigame && !nsgo_noshader

package miniprogram

import (
	"strings"
	"syscall/js"
	"testing"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// standInGLHost is a mini game's host for WebGL: createCanvas makes canvases whose webgl2 context records every call it takes as "name" in host.calls[canvas], reports host.version as its VERSION and compiles and links as host.links says; 2D contexts count what they draw in host.drawn and set host.sharedDrawn when they draw a canvas marked shared. The screen is host.canvases[0].
const standInGLHost = `
const host = { version: 'WebGL 2.0 (OpenGL ES 3.0 Chromium)', links: true, canvases: [], calls: [], drawn: 0, contexts: [] }
function makeGL(i) {
  const consts = {}
  let next = 0x1000
  const fns = {
    getParameter: (p) => p === consts.VERSION ? host.version : 0,
    getShaderParameter: () => host.links,
    getProgramParameter: () => host.links,
    getShaderInfoLog: () => 'stand-in',
    getProgramInfoLog: () => 'stand-in',
    getExtension: (name) => name === 'WEBGL_lose_context' ? { loseContext: () => host.calls[i].push('loseContext') } : null,
  }
  return new Proxy({}, {
    get(_, name) {
      if (typeof name !== 'string') return undefined
      if (/^[A-Z0-9_]+$/.test(name)) {
        if (!(name in consts)) consts[name] = next++
        return consts[name]
      }
      return (...args) => {
        host.calls[i].push(name === 'texImage2D' ? 'texImage2D/' + args.length : name)
        if (fns[name]) return fns[name](...args)
        if (name.startsWith('create') || name.startsWith('get')) return { name }
        return undefined
      }
    },
  })
}
function make2D() {
  const ctx = new Proxy({}, {
    get(t, name) {
      if (name in t) return t[name]
      if (name === 'canvas') return undefined
      return (...args) => {
        if (['fill', 'fillRect', 'drawImage'].includes(name)) host.drawn++
        if (name === 'drawImage' && args[0] && args[0].shared) host.sharedDrawn = true
        if (name === 'measureText') return { width: 0 }
        return undefined
      }
    },
    set(t, name, v) { t[name] = v; return true },
  })
  return ctx
}
host.api = {
  createCanvas() {
    const i = host.canvases.length
    host.calls.push([])
    host.contexts.push([])
    const canvas = {
      width: 300, height: 150,
      getContext(type) {
        host.contexts[i].push(type)
        if (type === 'webgl2') return host.webgl2 === false ? null : makeGL(i)
        return make2D()
      },
    }
    host.canvases.push(canvas)
    return canvas
  },
  createOffscreenCanvas(o) {
    const c = host.api.createCanvas()
    c.width = o.width
    c.height = o.height
    return c
  },
}
host.bridge = { tick() {} }
return host
`

type glHarness struct {
	t    *testing.T
	host js.Value
	gm   *game
}

func newGLHarness(t *testing.T) *glHarness {
	t.Helper()
	host := js.Global().Get("Function").New(standInGLHost).Invoke()
	s := &surface{bridge: host.Get("bridge"), api: host.Get("api")}
	s.ensureFiles()
	gm := &game{surface: s, screen: host.Get("api").Call("createCanvas")}
	s.m = newMounter(gm)
	s.m.emitOps = false
	s.env.PixelRatio = 1
	s.m.viewport = driver.Size{Width: 300, Height: 150}
	return &glHarness{t: t, host: host, gm: gm}
}

// calls are the GL calls canvas i took.
func (h *glHarness) calls(i int) []string {
	list := h.host.Get("calls").Index(i)
	out := make([]string, list.Length())
	for k := range out {
		out[k] = list.Index(k).String()
	}
	return out
}

// contexts are the kinds of context canvas i was asked for.
func (h *glHarness) contexts(i int) string {
	list := h.host.Get("contexts").Index(i)
	var kinds []string
	for k := range list.Length() {
		kinds = append(kinds, list.Index(k).String())
	}
	return strings.Join(kinds, ",")
}

func count(calls []string, name string) int {
	n := 0
	for _, c := range calls {
		if c == name {
			n++
		}
	}
	return n
}

func TestMiniGameProbesWebGL2BeforeTakingTheScreen(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup string
	}{
		{"WebGL 1 answers webgl2", "host.version = 'WebGL 1.0 (OpenGL ES 2.0)'"},
		{"the screen's program does not link", "host.links = false"},
		{"no webgl2", "host.webgl2 = false"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newGLHarness(t)
			js.Global().Get("Function").New("host", c.setup).Invoke(h.host)
			if h.gm.openGL() {
				t.Fatal("the game draws through a WebGL 2 that does not work")
			}
			if h.gm.gl != nil || h.gm.canvas != nil {
				t.Fatal("the game kept WebGL's state")
			}
			if got := h.contexts(0); got != "" {
				t.Fatalf("the screen was asked for %q; it must stay free for 2D", got)
			}
			if c.setup != "host.webgl2 = false" && count(h.calls(1), "loseContext") != 1 {
				t.Fatalf("the probe's context was not let go: %v", h.calls(1))
			}
		})
	}
}

func TestMiniGameTakesTheScreenOnceTheProbePasses(t *testing.T) {
	h := newGLHarness(t)
	if !h.gm.openGL() {
		t.Fatal("a working WebGL 2 was refused")
	}
	if got := h.contexts(0); got != "webgl2" {
		t.Fatalf("the screen was asked for %q", got)
	}
	if count(h.calls(1), "loseContext") != 1 || count(h.calls(1), "deleteProgram") != 1 {
		t.Fatalf("the probe's context was not let go: %v", h.calls(1))
	}
}

func TestMiniGameDrawsGLOnlyFramesWithoutWalkingTheViews(t *testing.T) {
	h := newGLHarness(t)
	gm := h.gm
	if !gm.openGL() {
		t.Fatal("a working WebGL 2 was refused")
	}
	uploads := func() int { return count(h.calls(0), "texImage2D/6") }
	draws := func() int { return count(h.calls(0), "drawArrays") }
	paint := func() { gm.paintScreen() }

	gm.invalidate()
	paint()
	drawn := h.host.Get("drawn").Int()
	if uploads() != 1 || draws() != 1 || drawn == 0 {
		t.Fatalf("the first paint uploaded %d times, drew %d times and drew %d things in 2D", uploads(), draws(), drawn)
	}

	gm.invalidateGL()
	paint()
	if uploads() != 1 || h.host.Get("drawn").Int() != drawn {
		t.Fatalf("a frame where only GL changed uploaded %d times and drew %d things in 2D", uploads(), h.host.Get("drawn").Int()-drawn)
	}
	if draws() != 2 {
		t.Fatalf("a frame where only GL changed drew the kept run %d times", draws()-1)
	}

	gm.invalidate()
	paint()
	if uploads() != 2 || h.host.Get("drawn").Int() == drawn {
		t.Fatal("a frame where the views changed did not walk and upload them")
	}

	// A new screen size walks the views again even where only GL changed.
	gm.screen.Set("width", 200)
	gm.invalidateGL()
	paint()
	if uploads() != 3 {
		t.Fatal("a resized screen drew the old run")
	}
}

func TestMiniGameKeepsTheTexturesItsPassReads(t *testing.T) {
	h := newGLHarness(t)
	if !h.gm.openGL() {
		t.Fatal("a working WebGL 2 was refused")
	}
	sg := h.gm.gl
	sg.pass = 5
	for i := range maxImageTextures + 6 {
		used := uint64(4)
		if i%10 == 0 {
			used = 5
		}
		sg.textures[i] = &passTexture{tex: js.ValueOf(i), used: used}
	}
	before := count(h.calls(0), "deleteTexture")
	sg.endPass()
	if len(sg.textures) != 7 {
		t.Fatalf("%d textures kept, want the 7 the pass read", len(sg.textures))
	}
	for key, tex := range sg.textures {
		if tex.used != 5 {
			t.Errorf("texture %v kept, which the pass did not read", key)
		}
	}
	if got := count(h.calls(0), "deleteTexture") - before; got != maxImageTextures-1 {
		t.Fatalf("%d textures deleted", got)
	}
	// Under the bound, a texture the pass did not read stays for the next.
	sg.pass = 6
	sg.endPass()
	if len(sg.textures) != 7 {
		t.Fatalf("%d textures kept under the bound", len(sg.textures))
	}
}

// TestMiniGameFollowsTheRuntimesWebGL2Verdict checks that where the runtime tried WebGL 2 before its loader took the screen (minigame.js screenContext), Go takes its verdict without probing again: the screen's WebGL 2 context where it worked, 2D where it did not.
func TestMiniGameFollowsTheRuntimesWebGL2Verdict(t *testing.T) {
	h := newGLHarness(t)
	h.host.Get("bridge").Set("webgl2", true)
	if !h.gm.openGL() {
		t.Fatal("the runtime's working WebGL 2 was refused")
	}
	if got := h.host.Get("canvases").Length(); got != 2 || h.contexts(0) != "webgl2" {
		t.Fatalf("with the runtime's verdict Go made %d canvases and asked the screen for %q", got, h.contexts(0))
	}
	h = newGLHarness(t)
	h.host.Get("bridge").Set("webgl2", "the host has no WebGL 2")
	if h.gm.openGL() || h.gm.gl != nil {
		t.Fatal("the game draws through a WebGL 2 the runtime refused")
	}
	if got := h.host.Get("canvases").Length(); got != 1 || h.contexts(0) != "" {
		t.Fatalf("Go probed again (%d canvases) or asked the screen for %q", got, h.contexts(0))
	}
}

// TestMiniGameDrawsTheRankingAsATexture checks that a game drawing with WebGL uploads the open data context's shared canvas as a texture each frame it shows, never draws it onto a 2D canvas, and keeps painting while it shows.
func TestMiniGameDrawsTheRankingAsATexture(t *testing.T) {
	h := newGLHarness(t)
	gm := h.gm
	shared := js.Global().Get("Object").New()
	shared.Set("width", 200)
	shared.Set("height", 100)
	shared.Set("shared", true)
	host := js.Global().Get("Object").New()
	host.Set("sharedCanvas", js.FuncOf(func(js.Value, []js.Value) any { return shared }))
	h.host.Get("bridge").Set("host", host)
	if !gm.openGL() {
		t.Fatal("a working WebGL 2 was refused")
	}
	gm.m.mount(&driver.MountBatch{Root: 1, Items: []driver.MountItem{
		{Kind: driver.ItemCreate, ID: 1, View: driver.KindView},
		{Kind: driver.ItemCreate, ID: 2, View: driver.KindImage},
		{Kind: driver.ItemInsert, ID: 2, Parent: 1},
		frame(1, 0, 0, 300, 150), frame(2, 10, 10, 100, 50),
		{Kind: driver.ItemViewStyle, ID: 2, ViewStyle: &driver.ViewStyle{Opacity: 1}},
		{Kind: driver.ItemImage, ID: 2, Payload: &driver.ImageConfig{Source: driver.ImageSource{URI: driver.MiniProgramRankingURI}}},
	}})
	uploads := func() int { return count(h.calls(0), "texImage2D/6") }
	gm.invalidate()
	gm.paintScreen()
	// The run under the ranking and the ranking itself.
	if got := uploads(); got != 2 {
		t.Fatalf("the first paint uploaded %d times, want the layer and the ranking", got)
	}
	if h.host.Get("sharedDrawn").Truthy() {
		t.Fatal("the shared canvas was drawn onto a 2D canvas")
	}
	if !gm.dirty {
		t.Fatal("the screen stopped painting while the ranking shows")
	}
	gm.paintScreen()
	if got := uploads(); got < 3 {
		t.Fatalf("the next frame uploaded the ranking %d times in all, want it again", got-1)
	}
}
