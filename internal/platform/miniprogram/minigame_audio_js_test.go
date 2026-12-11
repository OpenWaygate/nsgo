//go:build js && wasm && nsgominigame

package miniprogram

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"syscall/js"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// standInAudioHost is a mini game's API for audio, answering asynchronously as most hosts do (with api.synchronous set, InnerAudioContexts call their listeners from within the call that caused the event, as WeChat's developer tools do): WebAudioContexts whose nodes record what was asked of them and whose decodeAudioData takes callbacks (a first byte 0xEE fails to decode; otherwise a byte is a tenth of a second of stereo at 1000 frames a second), InnerAudioContexts whose events tests emit, a FileSystemManager over files, and a request that fails for a URL with "missing" in it.
const standInAudioHost = `
const later = (f) => setTimeout(f, 0)
const api = { contexts: [], inners: [], files: {}, options: [], requests: [], env: { USER_DATA_PATH: 'wxfile://usr' } }
class Node {
  constructor(kind) { this.kind = kind; this.connected = [] }
  connect(n) { this.connected.push(n) }
  disconnect() { this.connected = [] }
}
api.createWebAudioContext = () => {
  const ctx = { state: 'running', currentTime: 0, destination: new Node('destination'), buffers: [], sources: [] }
  ctx.createBufferSource = () => {
    const s = new Node('source')
    s.playbackRate = { value: 1 }
    s.loop = false
    s.start = (...a) => { s.started = a; ctx.sources.push(s) }
    s.stop = () => { s.stopped = true }
    return s
  }
  ctx.createGain = () => { const g = new Node('gain'); g.gain = { value: 1 }; return g }
  ctx.decodeAudioData = (ab, ok, fail) => later(() => {
    const bytes = new Uint8Array(ab)
    if (bytes[0] === 0xee) fail({ errMsg: 'decodeAudioData:fail bad data' })
    else ok({ duration: bytes.length / 10, length: bytes.length * 100, numberOfChannels: 2 })
  })
  ctx.createBuffer = (channels, frames, rate) => {
    const b = { channels, frames, rate, data: [] }
    b.copyToChannel = (f, c) => { b.data[c] = Array.from(f) }
    ctx.buffers.push(b)
    return b
  }
  ctx.suspend = () => { ctx.state = 'suspended'; return Promise.resolve() }
  ctx.resume = () => { ctx.state = 'running'; return Promise.resolve() }
  ctx.close = () => { ctx.state = 'closed'; return Promise.resolve() }
  api.contexts.push(ctx)
  return ctx
}
api.createInnerAudioContext = () => {
  const c = { listeners: {}, volume: 1, playbackRate: 1, loop: false, duration: 0, currentTime: 0, calls: [] }
  for (const n of ['Canplay', 'Play', 'Pause', 'Stop', 'Ended', 'TimeUpdate', 'Error', 'Waiting']) {
    c['on' + n] = (f) => { c.listeners[n] = f }
    c['off' + n] = () => { delete c.listeners[n] }
  }
  c.emit = (n, arg) => api.synchronous ? c.listeners[n] && c.listeners[n](arg) : later(() => c.listeners[n] && c.listeners[n](arg))
  c.play = () => { c.calls.push('play'); c.emit('Play') }
  c.pause = () => { c.calls.push('pause'); c.emit('Pause') }
  c.seek = (s) => { c.calls.push('seek ' + s); c.currentTime = s }
  c.destroy = () => { c.calls.push('destroy'); c.destroyed = true }
  api.inners.push(c)
  return c
}
const fsm = {
  writeFileSync: (path, ab) => { api.files[path] = Array.from(new Uint8Array(ab)) },
  unlinkSync: (path) => { delete api.files[path] },
  readFile: (o) => later(() => api.files[o.filePath]
    ? o.success({ data: new Uint8Array(api.files[o.filePath]).buffer })
    : o.fail({ errMsg: 'readFile:fail no such file or directory, open ' + o.filePath })),
}
api.getFileSystemManager = () => fsm
api.request = (o) => {
  api.requests.push(o)
  later(() => o.url.includes('missing')
    ? o.fail({ errMsg: 'request:fail url not in domain list' })
    : o.success({ statusCode: 200, data: new Uint8Array([1, 2, 3, 4, 5]).buffer }))
  return { abort() {} }
}
api.setInnerAudioOption = (o) => { api.options.push(o) }
return api
`

type audioHarness struct {
	t   *testing.T
	api js.Value
	mu  sync.Mutex
	a   *gameAudio
	// events are what was reported, by sound or player.
	events []audioReport
	// assets are what readAsset answers.
	assets map[string][]byte
	read   []string
	// finder is the player's asset finder.
	finder *standInFinder
}

// standInFinder puts every asset in subpackages/level1/ and has the paths in lazy wait for that subpackage, answering each waiter when the test calls finish.
type standInFinder struct {
	lazy    map[string]bool
	waiting []func(error)
}

func (f *standInFinder) path(p string) string { return "subpackages/level1/resources/" + p }

func (f *standInFinder) need(p string, done func(error)) bool {
	if !f.lazy[p] {
		return true
	}
	f.waiting = append(f.waiting, done)
	return false
}

// finish answers the waiters with err, as the runtime does once the subpackage loads or fails, without the surface's lock.
func (f *standInFinder) finish(err error) {
	waiting := f.waiting
	f.waiting = nil
	for _, done := range waiting {
		done(err)
	}
}

type audioReport struct {
	id uint32
	driver.AudioEvent
}

func newAudioHarness(t *testing.T) *audioHarness {
	h := &audioHarness{t: t, api: js.Global().Get("Function").New(standInAudioHost).Invoke(), assets: map[string][]byte{}}
	read := func(_ context.Context, p string) ([]byte, error) {
		h.read = append(h.read, p)
		if data, ok := h.assets[p]; ok {
			return data, nil
		}
		return nil, fs.ErrNotExist
	}
	h.finder = &standInFinder{lazy: map[string]bool{}}
	h.a = newGameAudio(h.api, &h.mu, func(ev driver.Event) {
		h.events = append(h.events, audioReport{ev.Count, *ev.Data.(*driver.AudioEvent)})
	}, read, h.finder)
	return h
}

// do sends r for id as Mount does, with the lock held.
func (h *audioHarness) do(id uint32, r driver.AudioRequest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.a.handle(id, &r)
}

// wait waits for a report of phase for id, letting the host's callbacks run, and returns it.
func (h *audioHarness) wait(id uint32, phase driver.AudioPhase) driver.AudioEvent {
	h.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.mu.Lock()
		for _, e := range h.events {
			if e.id == id && e.Phase == phase {
				h.mu.Unlock()
				return e.AudioEvent
			}
		}
		h.mu.Unlock()
		if time.Now().After(deadline) {
			h.t.Fatalf("no phase %d for %d; reported %+v", phase, id, h.events)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// count is how many reports of phase id has.
func (h *audioHarness) count(id uint32, phase driver.AudioPhase) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, e := range h.events {
		if e.id == id && e.Phase == phase {
			n++
		}
	}
	return n
}

// letHostAnswer lets the host's queued callbacks run.
func letHostAnswer() { time.Sleep(20 * time.Millisecond) }

func loadData(data []byte) driver.AudioRequest {
	return driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: data}, MaxDuration: driver.MaxSoundDuration}
}

func TestMiniGameSoundDecodesOnceAndPlaysThroughAGain(t *testing.T) {
	h := newAudioHarness(t)
	h.do(1, loadData(make([]byte, 20)))
	loaded := h.wait(1, driver.AudioLoaded)
	if loaded.Duration != 2*time.Second || loaded.Bytes != 2000*2*4 || loaded.Cut {
		t.Fatalf("loaded = %+v", loaded)
	}
	h.do(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 7, Volume: 0.5, Rate: 1.5})
	h.do(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 8, Volume: 1, Rate: 1})
	ctx := h.api.Get("contexts").Index(0)
	if n := h.api.Get("contexts").Length(); n != 1 {
		t.Fatalf("%d WebAudioContexts, want 1 for every sound", n)
	}
	src := ctx.Get("sources").Index(0)
	gain := src.Get("connected").Index(0)
	master := gain.Get("connected").Index(0)
	if src.Get("playbackRate").Get("value").Float() != 1.5 || gain.Get("gain").Get("value").Float() != 0.5 ||
		master.Get("kind").String() != "gain" || master.Get("connected").Index(0).Get("kind").String() != "destination" {
		t.Fatal("the voice is not a buffer source at its rate through a gain at its volume to the master output destination")
	}
	h.do(1, driver.AudioRequest{Command: driver.AudioPlaybackStop, Playback: 7})
	if e := h.wait(1, driver.AudioPlaybackEnded); e.Playback != 7 || !src.Get("stopped").Truthy() {
		t.Fatalf("stopping playback 7 reported %+v", e)
	}
	h.do(1, driver.AudioRequest{Command: driver.AudioUnload})
	if h.count(1, driver.AudioPlaybackEnded) != 2 || !ctx.Get("sources").Index(1).Get("stopped").Truthy() {
		t.Fatal("unloading did not stop playback 8")
	}
}

func TestMiniGameSoundLimitsAndFailures(t *testing.T) {
	h := newAudioHarness(t)
	h.do(1, loadData([]byte{0xee, 1, 2}))
	if e := h.wait(1, driver.AudioFailure); e.Error != driver.AudioDecode || e.Message != "decodeAudioData:fail bad data" {
		t.Errorf("bad data: %+v", e)
	}
	r := loadData(make([]byte, 10))
	r.MaxBytes = 4
	h.do(2, r)
	if e := h.wait(2, driver.AudioFailure); e.Error != driver.AudioQuotaExceeded {
		t.Errorf("too many bytes: %+v", e)
	}
	r = loadData(make([]byte, 10))
	r.MaxDecodedBytes = 100
	h.do(3, r)
	if e := h.wait(3, driver.AudioFailure); e.Error != driver.AudioQuotaExceeded {
		t.Errorf("too large decoded: %+v", e)
	}
	h.do(4, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{URI: "https://example.com/missing.mp3"}, MaxDuration: time.Second})
	if e := h.wait(4, driver.AudioFailure); e.Error != driver.AudioNetwork || e.Message != "request:fail url not in domain list" {
		t.Errorf("not on the allow-list: %+v", e)
	}
	h.do(5, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{URI: "asset:../secret"}, MaxDuration: time.Second})
	if e := h.wait(5, driver.AudioFailure); e.Error != driver.AudioNotSupported {
		t.Errorf("escaping asset path: %+v", e)
	}
	// Longer than MaxDuration: loaded as cut, and its playbacks end at once.
	h.do(6, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: make([]byte, 30)}, MaxDuration: time.Second})
	if e := h.wait(6, driver.AudioLoaded); !e.Cut {
		t.Errorf("long sound: %+v", e)
	}
	h.do(6, driver.AudioRequest{Command: driver.AudioPlay, Playback: 1})
	h.wait(6, driver.AudioPlaybackEnded)
}

func TestMiniGameSoundSources(t *testing.T) {
	h := newAudioHarness(t)
	h.assets["sfx/hit.wav"] = make([]byte, 5)
	h.do(1, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{URI: "asset:sfx/hit.wav"}, MaxDuration: time.Second})
	if e := h.wait(1, driver.AudioLoaded); e.Duration != 500*time.Millisecond || !slices.Equal(h.read, []string{"sfx/hit.wav"}) {
		t.Errorf("asset: %+v, read %v", e, h.read)
	}
	h.do(2, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{URI: "https://example.com/a.mp3"}, MaxDuration: time.Second})
	h.wait(2, driver.AudioLoaded)
	req := h.api.Get("requests").Index(0)
	if req.Get("responseType").String() != "arraybuffer" || req.Get("dataType").String() == "json" {
		t.Error("the request does not ask for the bytes as they are")
	}
	h.do(3, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{URI: "data:audio/wav;base64,AQIDBAUGBwg="}, MaxDuration: time.Second})
	if e := h.wait(3, driver.AudioLoaded); e.Duration != 800*time.Millisecond {
		t.Errorf("data URL: %+v", e)
	}
	h.api.Get("files").Set("wxfile://usr/saved.wav", js.ValueOf([]any{1, 2}))
	h.do(4, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{URI: "wxfile://usr/saved.wav"}, MaxDuration: time.Second})
	if e := h.wait(4, driver.AudioLoaded); e.Duration != 200*time.Millisecond {
		t.Errorf("user file: %+v", e)
	}
}

func TestMiniGameSoundPlaybackLimits(t *testing.T) {
	h := newAudioHarness(t)
	h.do(1, loadData(make([]byte, 10)))
	h.wait(1, driver.AudioLoaded)
	for i := range uint32(3) {
		h.do(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: i + 1, MaxPlaybacks: 2, Volume: 1, Rate: 1})
	}
	if e := h.wait(1, driver.AudioPlaybackEnded); e.Playback != 1 {
		t.Errorf("the oldest playback did not stop: %+v", e)
	}
	if n := len(h.a.voices); n != 2 {
		t.Errorf("%d voices, want 2", n)
	}
}

// inner is the stand-in's InnerAudioContext number i.
func (h *audioHarness) inner(i int) js.Value { return h.api.Get("inners").Index(i) }

func calls(c js.Value) []string {
	var out []string
	list := c.Get("calls")
	for i := range list.Length() {
		out = append(out, list.Index(i).String())
	}
	return out
}

func TestMiniGamePlayerOverInnerAudioContext(t *testing.T) {
	h := newAudioHarness(t)
	wav := append([]byte("RIFF\x00\x00\x00\x00WAVE"), 1, 2, 3)
	h.do(9, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{Data: wav}, Volume: 0.25, Rate: 1.25,
		ProgressInterval: time.Second, Session: driver.AudioSessionMixWithOthers})
	h.do(9, driver.AudioRequest{Command: driver.AudioResume})
	c := h.inner(0)
	if c.Get("src").String() != "wxfile://usr/nsgo-audio-1.wav" || !h.api.Get("files").Get("wxfile://usr/nsgo-audio-1.wav").Truthy() {
		t.Fatalf("src = %q: the bytes were not written to the user data path", c.Get("src").String())
	}
	if c.Get("volume").Float() != 0.25 || c.Get("playbackRate").Float() != 1.25 {
		t.Error("volume and rate not set")
	}
	if o := h.api.Get("options").Index(0); o.Get("mixWithOther").Bool() != true || o.Get("obeyMuteSwitch").Bool() != false {
		t.Error("the session's audio options were not set")
	}
	c.Set("duration", 3)
	c.Call("emit", "Canplay")
	if e := h.wait(9, driver.AudioOpened); e.Duration != 3*time.Second {
		t.Errorf("opened %+v", e)
	}
	h.wait(9, driver.AudioPlaying)

	h.do(9, driver.AudioRequest{Command: driver.AudioPause})
	letHostAnswer()
	if n := h.count(9, driver.AudioPaused); n != 1 {
		t.Errorf("our pause reported %d pauses, want 1", n)
	}
	h.do(9, driver.AudioRequest{Command: driver.AudioResume})
	letHostAnswer()
	c.Call("emit", "Pause")
	letHostAnswer()
	if n := h.count(9, driver.AudioPaused); n != 2 {
		t.Errorf("the system's pause reported %d pauses in all, want 2", n)
	}
	h.do(9, driver.AudioRequest{Command: driver.AudioResume})
	letHostAnswer()
	h.do(9, driver.AudioRequest{Command: driver.AudioSeek, Position: 5 * time.Second})
	if got := calls(c); got[len(got)-1] != "seek 3" {
		t.Errorf("the seek was not clamped to the duration: %v", got)
	}
	c.Call("emit", "Ended")
	if e := h.wait(9, driver.AudioEnded); e.Position != 3*time.Second {
		t.Errorf("ended %+v", e)
	}
	h.do(9, driver.AudioRequest{Command: driver.AudioClose})
	if !c.Get("destroyed").Truthy() || h.api.Get("files").Get("wxfile://usr/nsgo-audio-1.wav").Truthy() {
		t.Error("closing did not destroy the context and remove its file")
	}
}

// TestMiniGamePlayerOnAHostThatCallsBackSynchronously checks a host whose InnerAudioContext calls onPlay and onPause from within play and pause, which Go calls with the lock held: the player hears of them once the call has returned, in order, instead of deadlocking on the lock.
func TestMiniGamePlayerOnAHostThatCallsBackSynchronously(t *testing.T) {
	h := newAudioHarness(t)
	h.api.Set("synchronous", true)
	wav := append([]byte("RIFF\x00\x00\x00\x00WAVE"), 1, 2, 3)
	h.do(4, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{Data: wav}})
	h.do(4, driver.AudioRequest{Command: driver.AudioResume})
	c := h.inner(0)
	c.Set("duration", 3)
	c.Call("emit", "Canplay")
	h.wait(4, driver.AudioOpened)
	h.wait(4, driver.AudioPlaying)
	h.do(4, driver.AudioRequest{Command: driver.AudioPause})
	letHostAnswer()
	h.do(4, driver.AudioRequest{Command: driver.AudioResume})
	letHostAnswer()
	if paused, playing := h.count(4, driver.AudioPaused), h.count(4, driver.AudioPlaying); paused != 1 || playing != 2 {
		t.Errorf("pause and resume reported %d pauses and %d plays, want 1 and 2: %+v", paused, playing, h.events)
	}
}

func TestMiniGamePlayerSourcesAndErrors(t *testing.T) {
	h := newAudioHarness(t)
	h.do(1, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{URI: "asset:music/theme.mp3"}, Volume: 1, Rate: 1})
	h.do(1, driver.AudioRequest{Command: driver.AudioPreload})
	if src := h.inner(0).Get("src").String(); src != "subpackages/level1/resources/music/theme.mp3" {
		t.Errorf("asset src = %q", src)
	}
	if calls(h.inner(0)) != nil {
		t.Error("preloading played")
	}
	h.inner(0).Call("emit", "Error", map[string]any{"errCode": 10004, "errMsg": "format error"})
	if e := h.wait(1, driver.AudioFailure); e.Error != driver.AudioDecode || e.Message != "format error" {
		t.Errorf("format error: %+v", e)
	}
	h.do(2, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{URI: "https://example.com/a.mp3"}, Volume: 1, Rate: 1})
	h.do(2, driver.AudioRequest{Command: driver.AudioPreload})
	if src := h.inner(1).Get("src").String(); src != "https://example.com/a.mp3" {
		t.Errorf("URL src = %q", src)
	}
	h.do(3, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{URI: "blob:nothing"}, Volume: 1, Rate: 1})
	h.do(3, driver.AudioRequest{Command: driver.AudioResume})
	if e := h.wait(3, driver.AudioFailure); e.Error != driver.AudioNotSupported {
		t.Errorf("unreadable source: %+v", e)
	}
}

// TestMiniGamePlayerWaitsForItsSubpackage checks that a player whose asset is in a subpackage not loaded yet holds its requests until the subpackage loads, then carries them out in order, and fails with the subpackage's error when it does not load.
func TestMiniGamePlayerWaitsForItsSubpackage(t *testing.T) {
	h := newAudioHarness(t)
	h.finder.lazy["music/theme.mp3"] = true
	h.do(1, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{URI: "asset:music/theme.mp3"}, Volume: 1, Rate: 1})
	h.do(1, driver.AudioRequest{Command: driver.AudioSet, Volume: 0.5, Rate: 1})
	h.do(1, driver.AudioRequest{Command: driver.AudioResume})
	if n := h.api.Get("inners").Length(); n != 0 {
		t.Fatalf("%d InnerAudioContexts made before the subpackage loaded", n)
	}
	h.finder.finish(nil)
	c := h.inner(0)
	if src := c.Get("src").String(); src != "subpackages/level1/resources/music/theme.mp3" {
		t.Errorf("src = %q", src)
	}
	if c.Get("volume").Float() != 0.5 || strings.Join(calls(c), ",") != "play" {
		t.Errorf("held requests not carried out in order: volume %v, calls %v", c.Get("volume").Float(), calls(c))
	}

	h.do(2, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{URI: "asset:music/theme.mp3"}, Volume: 1, Rate: 1})
	h.do(2, driver.AudioRequest{Command: driver.AudioResume})
	h.finder.finish(errors.New("subpackage level1 did not load: network down"))
	if e := h.wait(2, driver.AudioFailure); e.Error != driver.AudioNetwork || !strings.Contains(e.Message, "network down") {
		t.Errorf("failed load: %+v", e)
	}
	if n := h.api.Get("inners").Length(); n != 1 {
		t.Errorf("a player whose subpackage failed made an InnerAudioContext")
	}

	// A player closed while its subpackage loads is not opened afterwards.
	h.do(3, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{URI: "asset:music/theme.mp3"}, Volume: 1, Rate: 1})
	h.do(3, driver.AudioRequest{Command: driver.AudioResume})
	h.do(3, driver.AudioRequest{Command: driver.AudioClose})
	h.finder.finish(nil)
	if n := h.api.Get("inners").Length(); n != 1 || h.count(3, driver.AudioFailure) != 0 {
		t.Errorf("a closed player went on after its subpackage loaded")
	}
}

func TestMiniGamePlayerLoopsFromLoopStart(t *testing.T) {
	h := newAudioHarness(t)
	h.do(1, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{URI: "asset:a.mp3"}, Volume: 1, Rate: 1, Loop: true, LoopStart: time.Second})
	h.do(1, driver.AudioRequest{Command: driver.AudioResume})
	c := h.inner(0)
	c.Set("duration", 3)
	c.Call("emit", "Canplay")
	h.wait(1, driver.AudioPlaying)
	if c.Get("loop").Bool() {
		t.Error("the context loops from 0 though the loop starts later")
	}
	c.Call("emit", "Ended")
	if e := h.wait(1, driver.AudioProgress); e.Laps != 1 || e.Position != time.Second {
		t.Errorf("looped %+v", e)
	}
	if got := calls(c); !slices.Contains(got, "seek 1") || h.count(1, driver.AudioEnded) != 0 {
		t.Errorf("calls %v", got)
	}
}

func TestMiniGameAudioFollowsTheLifecycle(t *testing.T) {
	h := newAudioHarness(t)
	h.do(1, loadData(make([]byte, 5)))
	h.wait(1, driver.AudioLoaded)
	h.do(2, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{URI: "asset:a.mp3"}, Volume: 1, Rate: 1})
	h.do(2, driver.AudioRequest{Command: driver.AudioResume})
	h.wait(2, driver.AudioPlaying)
	h.mu.Lock()
	h.a.lifecycle(false)
	h.mu.Unlock()
	letHostAnswer()
	ctx, c := h.api.Get("contexts").Index(0), h.inner(0)
	if ctx.Get("state").String() != "suspended" || !slices.Contains(calls(c), "pause") || h.count(2, driver.AudioPaused) != 0 {
		t.Errorf("hiding: context %s, calls %v, %d pauses reported", ctx.Get("state").String(), calls(c), h.count(2, driver.AudioPaused))
	}
	// The host pausing the game's audio itself is no pause of the app's either.
	c.Call("emit", "Pause")
	letHostAnswer()
	h.mu.Lock()
	h.a.lifecycle(true)
	h.mu.Unlock()
	letHostAnswer()
	if got := calls(c); ctx.Get("state").String() != "running" || got[len(got)-1] != "play" || h.count(2, driver.AudioPaused) != 0 {
		t.Errorf("showing: context %s, calls %v", ctx.Get("state").String(), got)
	}
}

func TestMiniGameOutputSchedulesBuffers(t *testing.T) {
	h := newAudioHarness(t)
	rendered := 0
	out, err := h.a.openOutput(driver.AudioOutputConfig{SampleRate: 48000, Channels: 2, Render: func(buf []float32) int {
		for i := range buf {
			buf[i] = 0.5
		}
		rendered++
		return len(buf) / 2
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := h.api.Get("contexts").Index(0)
	if ctx.Get("state").String() != "suspended" {
		t.Error("the output did not open paused")
	}
	if err := out.Start(); err != nil {
		t.Fatal(err)
	}
	if rendered == 0 || ctx.Get("buffers").Length() == 0 || ctx.Get("state").String() != "running" {
		t.Fatalf("starting rendered %d chunks into %d buffers", rendered, ctx.Get("buffers").Length())
	}
	b := ctx.Get("buffers").Index(0)
	if b.Get("channels").Int() != 2 || b.Get("rate").Int() != 48000 || b.Get("data").Index(1).Index(0).Float() != 0.5 {
		t.Error("the chunk's buffer does not hold the rendered samples per channel")
	}
	if ctx.Get("sources").Length() != ctx.Get("buffers").Length() {
		t.Error("not every buffer was scheduled")
	}
	h.mu.Lock()
	h.a.lifecycle(false)
	h.mu.Unlock()
	if ctx.Get("state").String() != "suspended" {
		t.Error("hiding did not suspend the output")
	}
	h.mu.Lock()
	h.a.lifecycle(true)
	h.mu.Unlock()
	out.Pause()
	if ctx.Get("state").String() != "suspended" {
		t.Error("pausing did not suspend the output")
	}
	out.Close()
	if ctx.Get("state").String() != "closed" || len(h.a.outputs) != 0 {
		t.Error("closing did not close the context and forget the output")
	}
	if err := out.Start(); err == nil {
		t.Error("a closed output started")
	}
}

func TestMiniGameWithoutWebAudio(t *testing.T) {
	h := newAudioHarness(t)
	h.api.Delete("createWebAudioContext")
	h.do(1, loadData(make([]byte, 5)))
	if e := h.wait(1, driver.AudioFailure); e.Error != driver.AudioUnavailable {
		t.Errorf("load: %+v", e)
	}
	if _, err := h.a.openOutput(driver.AudioOutputConfig{SampleRate: 48000, Channels: 1, Render: func([]float32) int { return 0 }}); !errors.Is(err, driver.ErrAudioOutputUnsupported) {
		t.Errorf("output: %v", err)
	}
}

// TestMiniGameDecodeOnAPromiseHost checks a host that follows Web Audio, calling decodeAudioData's callbacks and settling its Promise too: the sound is answered once, and neither call reaches a released Func.
func TestMiniGameDecodeOnAPromiseHost(t *testing.T) {
	console := js.Global().Get("console")
	logged := js.Global().Get("Array").New()
	original := console.Get("error")
	record := js.FuncOf(func(_ js.Value, args []js.Value) any {
		for _, a := range args {
			logged.Call("push", a)
		}
		return nil
	})
	console.Set("error", record)
	defer func() {
		console.Set("error", original)
		record.Release()
	}()
	output := js.Global().Get("Function").New(`
const later = (f) => setTimeout(f, 0)
return { decodeAudioData: (ab, ok, fail) => new Promise((resolve, reject) => later(() => {
  if (new Uint8Array(ab)[0] === 0xee) { fail({ errMsg: 'bad data' }); reject({ message: 'bad data' }) }
  else { const b = { duration: 0.1 }; ok(b); resolve(b) }
})) }`).Invoke()
	for _, data := range [][]byte{{1}, {0xee}} {
		answers := make(chan error, 2)
		decodeAudio(output, data, func(_ js.Value, err error) { answers <- err })
		err := <-answers
		if (err != nil) != (data[0] == 0xee) {
			t.Fatalf("decoding %x: %v", data, err)
		}
		time.Sleep(50 * time.Millisecond)
		if len(answers) > 0 {
			t.Fatalf("decoding %x answered twice", data)
		}
	}
	if n := logged.Length(); n > 0 {
		t.Fatalf("console.error was called: %v", logged.Call("join", " | ").String())
	}
}

func TestMiniGamePlaybackPauseResumeAndMono(t *testing.T) {
	h := newAudioHarness(t)
	h.do(1, loadData(make([]byte, 30))) // 3.0s
	h.wait(1, driver.AudioLoaded)
	ctx := h.api.Get("contexts").Index(0)
	ctx.Set("currentTime", 10.0)

	h.do(0, driver.AudioRequest{Command: driver.AudioSetMono, Mono: true})
	h.do(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 1, Volume: 1, Rate: 1, Pan: -1})
	if !h.a.master.Truthy() || h.a.master.Get("channelCount").Int() != 1 || h.a.master.Get("channelCountMode").String() != "explicit" {
		t.Fatal("mono master gain not configured on mini game")
	}

	// Pause at t=11.0 (1.0s played), resume at t=16.0 (5.0s later) -> restarts at offset 1.0s.
	ctx.Set("currentTime", 11.0)
	h.do(1, driver.AudioRequest{Command: driver.AudioPlaybackPause, Playback: 1})
	if len(h.a.voices) != 1 || !h.a.voices[0].paused {
		t.Fatal("voice was not paused")
	}
	ctx.Set("currentTime", 16.0)
	h.do(1, driver.AudioRequest{Command: driver.AudioPlaybackResume, Playback: 1})
	sources := ctx.Get("sources")
	if sources.Length() < 2 {
		t.Fatalf("expected resumed buffer source, got %d sources", sources.Length())
	}
	resumedStart := sources.Index(sources.Length() - 1).Get("started")
	if resumedStart.Length() < 2 || resumedStart.Index(1).Float() != 1.0 {
		t.Fatalf("resumed source start args = %v, want offset 1.0", resumedStart)
	}
}
