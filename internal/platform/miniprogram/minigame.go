//go:build js && wasm && nsgominigame

package miniprogram

import (
	"syscall/js"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/engine"
)

// A mini game (the minigame_<platform> targets, tagged nsgominigame) runs the mini program backend with no render layer: game is the surface, its mounter's operations dropped, and every frame something changed the screen painter (screen.go) draws the views onto the screen canvas the runtime (cmd/nsgo/minigame) hands Go as nsgoMP.screen. Raw touches on the screen come back as gtouch events, which screenInput (gestures.go) turns into presses, pans and scrolls.

// game is a mini game's surface.
type game struct {
	*surface
	screen  js.Value
	input   *screenInput
	painter screenPainter
	// canvas is the painter's context over the screen, with the layers it keeps.
	canvas *jsScreen
	// dirty is set when the screen shows something no longer so.
	dirty bool
	// drawn is set while the views' 2D drawing is as the screen last painted it: a game drawing through WebGL then draws its GL items again over the 2D drawing it kept, without walking the views (minigame_gl.go).
	drawn        bool
	appliedSeq   uint64
	presentedSeq uint64
	// kb is the host's keyboard over the text fields (keyboard.go).
	kb fieldKeyboard
	// speaker plays the app's sounds, players and PCM outputs (minigame_audio.go).
	speaker *gameAudio
	// gl draws shader views, GPU views, effects and canvas shaders through the screen's WebGL 2 context, the views' 2D drawing going on a canvas of its own, in a game built with shaders where the host has WebGL 2 (minigame_gl.go); nil otherwise, and the screen is a 2D canvas.
	gl *screenWebGL
}

// Run runs app in the mini game. Call it from main; it does not return.
func Run(app engine.App, opts Options) {
	bridge := js.Global().Get("nsgoMP")
	s := &surface{bridge: bridge, api: bridge.Get("api"), started: time.Now()}
	s.ensureFiles()
	s.images.onEvict = func(im *canvasImage) { im.release() }
	s.text = NewTextEngine(measurer{s.bridge})
	gm := &game{surface: s, screen: bridge.Get("screen")}
	s.m = newMounter(gm)
	s.m.emitOps = false
	s.m.frame = func() { s.engine.Frame() }
	gm.input = newScreenInput(s.m)
	gm.kb = gm.newKeyboard()
	gm.input.tapField = gm.tapField
	s.m.scrollTo = gm.input.scrollTo
	s.m.scrollBy = gm.input.scrollBy
	s.m.scrollChanged = gm.input.scrollChanged
	s.m.clock = func() time.Duration { return time.Since(s.started) }
	s.m.focusChanged = gm.focusChanged
	assets := gameAssets{bridge: bridge}
	s.assetPath = assets.path
	s.assetRoots = assets.roots
	s.assetNeed = assets.need
	s.assetReady = assets.ready
	s.onImageLoad = gm.invalidate
	s.appearance = opts.Appearance
	s.env = s.environment()
	s.env.GPU = gm.openGL()
	s.m.reduce = s.env.ReduceMotion
	s.m.apple = s.env.AppleKeyboard
	size := s.size()
	s.m.viewport = size
	id := opts.ID
	if id == "" {
		id = "default"
	}
	reader := &assetReader{api: s.api, locate: assets.locate}
	gm.speaker = newGameAudio(s.api, &s.mu, s.dispatch, reader.read, assets)
	updater := s.initUpdates(opts)
	gm.loadFonts(opts.Fonts, reader.read)
	s.engine = engine.Start(gm, app, engine.Options{
		Size: size, Environment: s.env, Appearance: opts.Appearance, AuthoredFontSizes: opts.AuthoredFontSizes,
		Updater:   updater,
		Storage:   engine.NewStorage(&storage{api: s.api, prefix: "nsgo:" + id + ":"}),
		Secrets:   s.secretsStore(),
		ReadAsset: reader.read,
	})
	bridge.Set("event", js.FuncOf(func(_ js.Value, args []js.Value) any {
		gm.event(args)
		return nil
	}))
	bridge.Call("ready")
	s.mu.Lock()
	gm.invalidate()
	s.unlock()
	select {}
}

// BarrierCapabilities implements engine.BarrierReporter: mini games paint
// directly onto the screen canvas on each display frame.
func (gm *game) BarrierCapabilities() engine.BarrierCapabilities {
	return engine.BarrierCapabilities{Applied: true, Presented: true}
}

// MountCommit implements engine.SequencedMounter.
func (gm *game) MountCommit(seq uint64, b *driver.MountBatch) {
	gm.mu.Lock()
	defer gm.unlock()
	driver.Apply(b, gm.m.mount)
	gm.appliedSeq = max(gm.appliedSeq, seq)
	// If the batch made no visual change so paintScreen will not be scheduled,
	// report presentation immediately.
	if !gm.dirty && gm.appliedSeq > gm.presentedSeq {
		gm.presentedSeq = gm.appliedSeq
		if eng := gm.surfaceEngine(); eng != nil {
			eng.MarkPresented(eng.SurfaceID(), gm.presentedSeq)
		}
	}
}

// submit takes the mounter's operations, which no render layer draws: the screen paints again.
func (gm *game) submit([]byte) {
	gm.syncKeyboard()
	gm.invalidate()
}

// loadAsset overrides surface.loadAsset: a mini game paints images directly on the screen canvas through surface.canvasImage, which handles subpackage loading itself, rather than emitting <image> ops.
func (*game) loadAsset(driver.ImageSource, func(error)) bool { return true }

// paint is a canvas's drawing changing, which the screen paints in place.
func (gm *game) paint(driver.NodeID, *driver.Drawing, []driver.DrawOp, driver.Size, float64, bool) string {
	gm.invalidate()
	return "screen"
}

// EnableCanvas implements driver.CanvasEnabler.
func (gm *game) EnableCanvas() { enableCanvasDrawer() }

// invalidate has the next frame paint the screen.
func (gm *game) invalidate() {
	gm.dirty = true
	gm.drawn = false
	gm.m.startTicking()
}

// event handles what the runtime reports: the mini game's own events here, the rest as a mini program's.
func (gm *game) event(args []js.Value) {
	arg := func(i int) js.Value {
		if i < len(args) {
			return args[i]
		}
		return js.Undefined()
	}
	switch name := args[0].String(); name {
	case "frame":
		gm.mu.Lock()
		defer gm.unlock()
		now := time.Since(gm.started)
		gm.m.tick(now)
		if gm.input.step(now) {
			gm.invalidate()
		}
		gm.stepGL()
		if gm.dirty {
			gm.paintScreen()
		}
	case "gtouch":
		gm.mu.Lock()
		defer gm.unlock()
		phase := []driver.GesturePhase{driver.GestureBegan, driver.GestureChanged, driver.GestureEnded,
			driver.GestureCancelled}[arg(2).Int()]
		gm.input.touch(phase, fingers(arg(3)), fingers(arg(4)), time.Since(gm.started))
		gm.invalidate()
	case "kbinput", "kbconfirm", "kbcomplete":
		gm.mu.Lock()
		defer gm.unlock()
		gm.keyboard(name, arg(2).String())
	case "keydown":
		gm.keyDown(arg(2).String(), arg(3).String(), arg(4).Float())
	case "keyup":
		gm.keyUp(arg(2).String(), arg(3).String())
	default:
		gm.surface.event(args)
		if name == "device" || name == "lifecycle" {
			gm.mu.Lock()
			if name == "lifecycle" {
				active := arg(2).Truthy()
				if gm.speaker != nil {
					gm.speaker.lifecycle(active)
				}
				if !active {
					gm.m.releaseKeys(driver.Modifiers{}, true)
				}
			}
			gm.invalidate()
			gm.unlock()
		}
	}
}

// paintScreen paints the views onto the screen canvas, sized for the device by the runtime.
func (gm *game) paintScreen() {
	gm.dirty = false
	// What invalidates the views while they paint has the next frame paint them again.
	redraw := !gm.drawn
	gm.drawn = true
	ratio := float64(gm.env.PixelRatio)
	if ratio <= 0 {
		ratio = 2
	}
	if gm.canvas == nil {
		gm.canvas = &jsScreen{ctx: gm.screen.Call("getContext", "2d"), api: gm.api}
	}
	gm.canvas.width, gm.canvas.height = gm.screen.Get("width").Int(), gm.screen.Get("height").Int()
	gm.painter.m = gm.m
	gm.painter.ctx = gm.canvas
	gm.painter.content = surfaceContent{s: gm.surface, screen: gm.canvas, ratio: ratio}
	gm.painter.ratio = ratio
	background := driver.Color(0xffffffff)
	if gm.dark() {
		background = 0x000000ff
	}
	gm.sharedShown = false
	if !gm.paintGL(background, redraw) {
		gm.painter.paint(gm.m.viewport, background)
	}
	gm.images.endPass()
	if gm.appliedSeq > gm.presentedSeq {
		gm.presentedSeq = gm.appliedSeq
		if eng := gm.surfaceEngine(); eng != nil {
			eng.MarkPresented(eng.SurfaceID(), gm.presentedSeq)
		}
	}
	if gm.painter.animating || gm.sharedShown {
		gm.invalidate()
	}
}
