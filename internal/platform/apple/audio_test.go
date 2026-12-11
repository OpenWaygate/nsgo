//go:build darwin && !ios

package apple

import (
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/objcblock"
)

// init keeps the main goroutine, and so TestMain, on the main thread.
func init() { runtime.LockOSThread() }

// mainLoop says when TestMain runs the main thread's run loop: only while a test holds it. The package's other tests, the canvas cache's, stand in for the main thread themselves, calling runMain on their own goroutine, so a run loop serving the main queue meanwhile would run their OnMain work on the main thread at the same time as they read what it writes.
var mainLoop struct {
	// running is held by the main thread while it runs the loop, so that the last release waits for the loop to stop.
	running sync.Mutex
	holds   atomic.Int32
	wake    chan struct{}
}

// holdMainLoop has the main thread run its run loop until release.
func holdMainLoop() (release func()) {
	if mainLoop.holds.Add(1) == 1 {
		select {
		case mainLoop.wake <- struct{}{}:
		default:
		}
	}
	return sync.OnceFunc(func() {
		if mainLoop.holds.Add(-1) == 0 {
			mainLoop.running.Lock()
			mainLoop.running.Unlock()
		}
	})
}

// TestMain runs the main thread's run loop while a test holds it, as an app does: OnMain, the players' time observers and their notifications run there.
func TestMain(m *testing.M) {
	mainLoop.wake = make(chan struct{}, 1)
	if _, err := purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
		panic(err)
	}
	// AppKit must install its Core Animation support before any test creates a CALayer; loading it after a layer exists breaks NSView backing layers.
	if _, err := purego.Dlopen("/System/Library/Frameworks/AppKit.framework/AppKit", purego.RTLD_NOW|purego.RTLD_GLOBAL); err != nil {
		panic(err)
	}
	go func() { os.Exit(m.Run()) }()
	loop := objc.ID(Class("NSRunLoop")).Send(sel("mainRunLoop"))
	// A run loop with no port to wait on returns at once.
	loop.Send(sel("addPort:forMode:"), objc.ID(Class("NSMachPort")).Send(sel("port")), NSString("kCFRunLoopDefaultMode"))
	for {
		if mainLoop.holds.Load() == 0 {
			<-mainLoop.wake
			continue
		}
		mainLoop.running.Lock()
		if mainLoop.holds.Load() > 0 {
			withPool(func() {
				until := objc.ID(Class("NSDate")).Send(sel("dateWithTimeIntervalSinceNow:"), 0.05)
				loop.Send(sel("runMode:beforeDate:"), NSString("kCFRunLoopDefaultMode"), until)
			})
		}
		mainLoop.running.Unlock()
	}
}

// wav is length of silence as a WAV: 16-bit mono at 8 kHz.
func wav(length time.Duration) []byte { return wavOf(length, 8000, 1) }

// wavOf is length of 16-bit silence at rate with channels.
func wavOf(length time.Duration, rate, channels int) []byte {
	frame := 2 * channels
	size := int(length.Seconds()*float64(rate)) * frame
	b := make([]byte, 44+size)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+size))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1) // PCM
	binary.LittleEndian.PutUint16(b[22:], uint16(channels))
	binary.LittleEndian.PutUint32(b[24:], uint32(rate))
	binary.LittleEndian.PutUint32(b[28:], uint32(rate*frame))
	binary.LittleEndian.PutUint16(b[32:], uint16(frame))
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(size))
	return b
}

type audioReport struct {
	id uint32
	e  driver.AudioEvent
}

// testAudio is an engine's Audio whose reports a test reads, its temporary files in a directory of the test's.
type testAudio struct {
	t       *testing.T
	audio   *Audio
	reports chan audioReport
	dir     string
}

func newTestAudio(t *testing.T) *testAudio {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	ta := &testAudio{t: t, reports: make(chan audioReport, 256), dir: dir}
	// Registered first, the hold goes last, after the audio closed.
	t.Cleanup(holdMainLoop())
	ta.audio = NewAudio(func(ev driver.Event) {
		ta.reports <- audioReport{ev.Count, *ev.Data.(*driver.AudioEvent)}
	})
	t.Cleanup(func() { onMain(ta.audio.Close) })
	return ta
}

// onMain runs fn on the main thread and waits for it.
func onMain(fn func()) {
	defer holdMainLoop()()
	done := make(chan struct{})
	OnMain(func() {
		fn()
		close(done)
	})
	<-done
}

// native runs fn on the main thread once the sound queue ran what was queued before, so fn may read the engine and the voices' nodes.
func (ta *testAudio) native(fn func()) {
	onMain(func() {
		ta.audio.flush()
		fn()
	})
}

// outputUnavailable starts the sounds' engine and waits for its output to render,
// returning why a test cannot play, or "" once it renders. A headless machine can
// start the engine but run no IO cycle; its first playback then aborts the process
// with an Objective-C exception that Go cannot recover, so the test skips instead.
func (ta *testAudio) outputUnavailable() string {
	var started bool
	onMain(func() {
		ta.audio.queue.push(func() { started = ta.audio.startEngine() != 0 })
		ta.audio.flush()
	})
	if !started {
		return "AVAudioEngine cannot open the test host's audio output"
	}
	for deadline := time.Now().Add(time.Second); ; {
		var rendered bool
		ta.native(func() { rendered = ta.audio.outputRenders() })
		if rendered {
			return ""
		}
		if time.Now().After(deadline) {
			return "AVAudioEngine started but its output ran no IO cycle within a second"
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// outputRenders reports whether the engine's output has rendered, which it does once per IO cycle.
func (a *Audio) outputRenders() bool {
	if a.engine == 0 {
		return false
	}
	node := a.engine.Send(sel("outputNode"))
	return node != 0 && objc.Send[objc.ID](node, sel("lastRenderTime")) != 0
}

func (ta *testAudio) send(id uint32, r driver.AudioRequest) {
	onMain(func() { ta.audio.Handle(id, &r) })
}

// wait returns the next report of id in phase, failing the test after timeout; seen gets the reports of id on the way.
func (ta *testAudio) wait(id uint32, phase driver.AudioPhase, timeout time.Duration, seen func(driver.AudioEvent)) driver.AudioEvent {
	ta.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case r := <-ta.reports:
			if r.id != id {
				continue
			}
			if r.e.Phase == phase {
				return r.e
			}
			if r.e.Phase == driver.AudioFailure && phase != driver.AudioFailure {
				ta.t.Fatalf("audio %d failed: %s: %s", id, r.e.Error, r.e.Message)
			}
			if seen != nil {
				seen(r.e)
			}
		case <-deadline:
			ta.t.Fatalf("audio %d reported no phase %d within %v", id, phase, timeout)
		}
	}
}

// quiet fails the test if id reports anything for d, after what it reported before the call: the main thread reports into the channel as it goes, so a command sent has had its reports queued.
func (ta *testAudio) quiet(id uint32, d time.Duration) {
	ta.t.Helper()
	for len(ta.reports) > 0 {
		<-ta.reports
	}
	deadline := time.After(d)
	for {
		select {
		case r := <-ta.reports:
			if r.id == id {
				ta.t.Fatalf("audio %d reported %+v", id, r.e)
			}
		case <-deadline:
			return
		}
	}
}

func near(got, want time.Duration) bool {
	return got > want-20*time.Millisecond && got < want+20*time.Millisecond
}

func TestASoundDecodesOnceAndPlaysOverlapping(t *testing.T) {
	ta := newTestAudio(t)
	load := driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: wav(200 * time.Millisecond)},
		MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration}
	ta.send(1, load)
	e := ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)
	// 1,600 frames of one channel of 32-bit floats.
	if !near(e.Duration, 200*time.Millisecond) || e.Bytes != 1600*4 || e.Cut {
		t.Fatalf("loaded %+v", e)
	}
	// A second format exercises voice reuse while the engine is running.
	load.Source.Data = wavOf(100*time.Millisecond, 44100, 2)
	ta.send(2, load)
	if e := ta.wait(2, driver.AudioLoaded, 5*time.Second, nil); e.Bytes != 4410*2*4 {
		t.Fatalf("a stereo sound loaded %+v", e)
	}
	for i := range driver.MaxSoundVoices + 8 {
		ta.send(uint32(1+i%2), driver.AudioRequest{Command: driver.AudioPlay, Volume: 0.01, Rate: 2})
	}
	onMain(func() {
		if n := len(ta.audio.voices); n > driver.MaxSoundVoices {
			t.Errorf("%d voices, past the limit of %d", n, driver.MaxSoundVoices)
		}
	})
	ta.send(1, driver.AudioRequest{Command: driver.AudioStop})
	ta.send(1, driver.AudioRequest{Command: driver.AudioUnload})
	ta.send(2, driver.AudioRequest{Command: driver.AudioUnload})
	onMain(func() {
		if len(ta.audio.sounds) != 0 {
			t.Error("the unloaded sound is still held")
		}
	})
	ta.quiet(1, 100*time.Millisecond)
	if files, _ := os.ReadDir(ta.dir); len(files) != 0 {
		t.Errorf("%d temporary files left", len(files))
	}
}

func TestASoundReusesMixerAcrossFormats(t *testing.T) {
	ta := newTestAudio(t)
	for i, source := range [][]byte{wav(200 * time.Millisecond), wavOf(200*time.Millisecond, 44100, 2)} {
		id := uint32(i + 1)
		ta.send(id, driver.AudioRequest{
			Command:     driver.AudioLoad,
			Source:      driver.ImageSource{Data: source},
			MaxBytes:    driver.MaxSoundBytes,
			MaxDuration: driver.MaxSoundDuration,
		})
		ta.wait(id, driver.AudioLoaded, 5*time.Second, nil)
	}
	var offline bool
	onMain(func() { offline = ta.enableOfflineRendering() })
	if !offline {
		return
	}
	ta.native(func() {
		// Offline, nothing renders, so every playback goes on.
		for range driver.MaxSoundVoices {
			ta.audio.Handle(1, &driver.AudioRequest{Command: driver.AudioPlay, Rate: 1})
		}
		ta.audio.flush()
		engine := ta.audio.engine
		if !objc.Send[bool](engine, sel("isRunning")) {
			t.Error("the offline engine did not start")
			return
		}
		first := ta.audio.voices[0]
		mixer := first.mixer
		mainBus := first.mainBus
		if len(ta.audio.voices) != driver.MaxSoundVoices || mixer == 0 {
			t.Error("the mono voices were not connected")
			return
		}
		ta.audio.Handle(2, &driver.AudioRequest{Command: driver.AudioPlay, Rate: 1})
		ta.audio.flush()
		reused := ta.audio.voices[0]
		if reused != first || reused.sound != 2 || reused.mixer != mixer {
			t.Error("taking the oldest voice for a stereo sound replaced its mixer")
			return
		}
		input := engine.Send(sel("inputConnectionPointForNode:inputBus:"), mixer, uint(0))
		if input.Send(sel("node")) != reused.varispeed {
			t.Error("the original mixer did not receive the new source")
		}
		if !objc.Send[bool](reused.format, sel("isEqual:"), ta.audio.sounds[2].format) {
			t.Error("the reused voice kept its old input format")
		}
		output := engine.Send(sel("mainMixerNode")).Send(sel("inputFormatForBus:"), mainBus)
		if !objc.Send[bool](output, sel("isEqual:"), reused.format) {
			t.Error("the mixer did not send the new source format to the same main mixer bus")
		}
	})
}

func TestScheduledSoundsAreHalfASecondApartInTheMixer(t *testing.T) {
	ta := newTestAudio(t)
	const sourceRate = 44100
	data := wavOf(40*time.Millisecond, sourceRate, 1)
	for i := range (len(data) - 44) / 2 {
		sample := int16(4096 * math.Sin(2*math.Pi*400*float64(i)/sourceRate))
		binary.LittleEndian.PutUint16(data[44+i*2:], uint16(sample))
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: data},
		MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration})
	ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)

	var mixer objc.ID
	var first atomic.Int64
	first.Store(-1)
	gap := make(chan time.Duration, 1)
	t.Cleanup(func() {
		if mixer != 0 {
			onMain(func() { mixer.Send(sel("removeTapOnBus:"), uint(0)) })
		}
	})
	if reason := ta.outputUnavailable(); reason != "" {
		t.Skip(reason)
	}
	// Reuse nodes that have already played a buffer, as a running app does when it schedules the next pair of sounds.
	warm := driver.AudioRequest{Command: driver.AudioPlay, Rate: 1}
	ta.send(1, warm)
	ta.send(1, warm)
	time.Sleep(150 * time.Millisecond)
	ta.native(func() {
		if len(ta.audio.voices) != 2 {
			t.Errorf("%d voices warmed, want 2", len(ta.audio.voices))
		}
		engine := ta.audio.engine
		mixer = engine.Send(sel("mainMixerNode"))
		outputFormat := mixer.Send(sel("outputFormatForBus:"), uint(0))
		rate := objc.Send[float64](outputFormat, sel("sampleRate"))
		tap := objcblock.New(func(_ objc.Block, buffer, when objc.ID) {
			count := int(objc.Send[uint32](buffer, sel("frameLength")))
			channels := objc.Send[**float32](buffer, sel("floatChannelData"))
			base := objc.Send[int64](when, sel("sampleTime"))
			if channels == nil || *channels == nil || base < 0 {
				return
			}
			for i, value := range unsafe.Slice(*channels, count) {
				if math.Abs(float64(value)) < 0.025 {
					continue
				}
				frame := base + int64(i)
				if first.CompareAndSwap(-1, frame) {
					continue
				}
				if delta := frame - first.Load(); delta > int64(rate/4) {
					select {
					case gap <- time.Duration(float64(delta) / rate * float64(time.Second)):
					default:
					}
					return
				}
			}
		})
		mixer.Send(sel("installTapOnBus:bufferSize:format:block:"), uint(0), uint32(1024), objc.ID(0), tap)
		tap.Release()

		start := time.Now().Add(time.Second)
		play := driver.AudioRequest{Command: driver.AudioPlay, Volume: 0.5, Rate: 1, StartAt: start}
		ta.audio.Handle(1, &play)
		play.StartAt = start.Add(500 * time.Millisecond)
		ta.audio.Handle(1, &play)
	})
	if mixer == 0 {
		t.Skip("AVAudioEngine cannot open the test host's audio output")
	}
	select {
	case got := <-gap:
		const want = 500 * time.Millisecond
		if got < want-time.Millisecond || got > want+time.Millisecond {
			t.Errorf("recorded PCM starts were %s apart, want %s ± 1ms", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the mixer did not render both scheduled sounds")
	}
}

func TestStoppingAScheduledSoundLetsTheEngineIdle(t *testing.T) {
	ta := newTestAudio(t)
	ta.send(1, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: wav(40 * time.Millisecond)},
		MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration})
	ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)
	engineRunning := func() bool {
		var running bool
		ta.native(func() {
			engine := ta.audio.engine
			running = engine != 0 && objc.Send[bool](engine, sel("isRunning"))
		})
		return running
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Rate: 1, StartAt: time.Now().Add(time.Minute)})
	if !engineRunning() {
		t.Skip("AVAudioEngine cannot open the test host's audio output")
	}
	onMain(func() {
		if len(ta.audio.voices) != 1 || ta.audio.voices[0].sound != 1 {
			t.Error("the engine did not schedule a voice")
		}
	})
	ta.send(1, driver.AudioRequest{Command: driver.AudioStop})
	deadline := time.Now().Add(idleGrace + 2*time.Second)
	for time.Now().Before(deadline) {
		if !engineRunning() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the engine kept running after the scheduled sound stopped")
}

func TestALoopingSoundRendersAMinuteContinuously(t *testing.T) {
	ta := newTestAudio(t)
	const rate = 44100
	data := wavOf(250*time.Millisecond, rate, 1)
	for i := range (len(data) - 44) / 2 {
		sample := int16(8192 * math.Sin(2*math.Pi*400*float64(i)/rate))
		binary.LittleEndian.PutUint16(data[44+i*2:], uint16(sample))
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: data},
		MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration})
	ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)

	onMain(func() {
		const block = 2048
		engine := objc.ID(Class("AVAudioEngine")).Send(sel("alloc")).Send(sel("init"))
		ta.audio.engine = engine
		format := ta.audio.sounds[1].format
		// Manual rendering goes on before the main mixer exists, so the engine never connects to the output device, which later tests in the process would otherwise share.
		var nsErr objc.ID
		if !objc.Send[bool](engine, sel("enableManualRenderingMode:format:maximumFrameCount:error:"), 0, format, uint32(block), unsafe.Pointer(&nsErr)) {
			t.Error(describeError(nsErr, "could not start offline audio rendering"))
			return
		}
		engine.Send(sel("mainMixerNode"))
		ta.audio.Handle(1, &driver.AudioRequest{Command: driver.AudioPlay, Volume: 1, Rate: 1, Loop: true})
		ta.audio.flush()
		if len(ta.audio.voices) != 1 {
			t.Error("the looping sound took no voice")
			return
		}
		voice := ta.audio.voices[0]
		pcm := objc.ID(Class("AVAudioPCMBuffer")).Send(sel("alloc")).Send(sel("initWithPCMFormat:frameCapacity:"), format, uint32(block))
		defer pcm.Send(sel("release"))

		// Ignore the engine's initial output latency, then inspect an entire minute of 400 Hz audio, including every loop boundary.
		var prior, maxStep, peak float64
		var rendered, silence, longestSilence int
		for rendered < rate*61 {
			if status := objc.Send[int](engine, sel("renderOffline:toBuffer:error:"), uint32(block), pcm, unsafe.Pointer(&nsErr)); status != 0 {
				t.Errorf("offline render returned %d: %s", status, describeError(nsErr, "render failed"))
				return
			}
			count := int(objc.Send[uint32](pcm, sel("frameLength")))
			channels := objc.Send[**float32](pcm, sel("floatChannelData"))
			if count == 0 || channels == nil || *channels == nil {
				t.Error("the engine rendered no PCM frames")
				return
			}
			for _, value := range unsafe.Slice(*channels, count) {
				rendered++
				sample := float64(value)
				if rendered > rate {
					peak = max(peak, math.Abs(sample))
					maxStep = max(maxStep, math.Abs(sample-prior))
					if math.Abs(sample) < 0.0001 {
						silence++
						longestSilence = max(longestSilence, silence)
					} else {
						silence = 0
					}
				}
				prior = sample
			}
		}
		if peak < 0.1 || longestSilence > rate/1000 || maxStep > 0.06 {
			t.Errorf("looped PCM peak %g, longest near-silence %d frames, largest sample step %g", peak, longestSilence, maxStep)
		}
		ta.audio.Handle(1, &driver.AudioRequest{Command: driver.AudioStop})
		if voice.sound != 0 {
			t.Error("the looping voice is still active after Stop")
		}
	})
}

func TestRaisedSoundPlaybackLimitKeepsTheRestrictedCap(t *testing.T) {
	ta := newTestAudio(t)
	const limit = 48
	ta.send(1, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: wav(5 * time.Second)},
		MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration})
	ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)
	unavailable := ta.outputUnavailable()
	onMain(func() {
		if unavailable != "" {
			return
		}
		play := driver.AudioRequest{Command: driver.AudioPlay, Volume: 0.01, Rate: 1, MaxPlaybacks: limit}
		for range 12 {
			ta.audio.Handle(1, &play)
		}
		play.Restricted = true
		for range driver.MaxSoundVoices + 8 {
			ta.audio.Handle(1, &play)
		}
		restricted := 0
		for _, voice := range ta.audio.voices {
			if voice.restricted {
				restricted++
			}
		}
		if n := len(ta.audio.voices); n != 12+driver.MaxSoundVoices || restricted != driver.MaxSoundVoices {
			t.Errorf("voices = %d with %d restricted, want %d with %d restricted", n, restricted, 12+driver.MaxSoundVoices, driver.MaxSoundVoices)
		}
		play.Restricted = false
		for range 12 {
			ta.audio.Handle(1, &play)
		}
		if n := len(ta.audio.voices); n != limit {
			t.Errorf("voices = %d, want %d", n, limit)
		}
	})
	if unavailable != "" {
		t.Skip(unavailable)
	}
}

func TestASoundFailsAsTheDesignSays(t *testing.T) {
	ta := newTestAudio(t)
	path := filepath.Join(t.TempDir(), "click.wav")
	if err := os.WriteFile(path, wav(50*time.Millisecond), 0o644); err != nil {
		t.Fatal(err)
	}
	limits := func(src driver.ImageSource) driver.AudioRequest {
		return driver.AudioRequest{Command: driver.AudioLoad, Source: src, MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration}
	}
	ta.send(1, limits(driver.ImageSource{URI: path}))
	if e := ta.wait(1, driver.AudioLoaded, 5*time.Second, nil); !near(e.Duration, 50*time.Millisecond) {
		t.Errorf("a file path loaded %+v", e)
	}
	ta.send(2, limits(driver.ImageSource{Data: wav(6 * time.Second)}))
	if e := ta.wait(2, driver.AudioLoaded, 5*time.Second, nil); !e.Cut || e.Duration != driver.MaxSoundDuration {
		t.Errorf("a sound of 6 seconds loaded %+v, want it cut at 5", e)
	}
	for id, c := range map[uint32]struct {
		src  driver.ImageSource
		code string
	}{
		3: {driver.ImageSource{Data: []byte(strings.Repeat("not audio ", 100))}, driver.AudioDecode},
		4: {driver.ImageSource{Data: make([]byte, driver.MaxSoundBytes+1)}, driver.AudioQuotaExceeded},
		5: {driver.ImageSource{URI: filepath.Join(t.TempDir(), "missing.wav")}, driver.AudioNotSupported},
		6: {driver.ImageSource{URI: "/tmp/\xff\xfe.wav"}, driver.AudioNotSupported},
	} {
		ta.send(id, limits(c.src))
		if e := ta.wait(id, driver.AudioFailure, 5*time.Second, nil); e.Error != c.code {
			t.Errorf("sound %d failed with %q (%s), want %q", id, e.Error, e.Message, c.code)
		}
	}
	decodedLimit := limits(driver.ImageSource{Data: wav(50 * time.Millisecond)})
	decodedLimit.MaxDecodedBytes = 100
	ta.send(8, decodedLimit)
	if e := ta.wait(8, driver.AudioFailure, 5*time.Second, nil); e.Error != driver.AudioQuotaExceeded {
		t.Errorf("decoded sound size failed with %q (%s)", e.Error, e.Message)
	}
	// A sound unloaded while it decodes is never reported.
	ta.send(7, limits(driver.ImageSource{Data: wav(time.Second)}))
	ta.send(7, driver.AudioRequest{Command: driver.AudioUnload})
	ta.quiet(7, 300*time.Millisecond)
}

func openPlayer(ta *testAudio, id uint32, src driver.ImageSource, loop bool) {
	ta.send(id, driver.AudioRequest{Command: driver.AudioOpen, Source: src, Volume: 0.01, Rate: 1, Loop: loop,
		ProgressInterval: 50 * time.Millisecond})
}

func TestAPlayerPlaysToItsEndAndAgain(t *testing.T) {
	ta := newTestAudio(t)
	openPlayer(ta, 1, driver.ImageSource{Data: wav(400 * time.Millisecond)}, false)
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	if e := ta.wait(1, driver.AudioOpened, 5*time.Second, nil); !near(e.Duration, 400*time.Millisecond) {
		t.Fatalf("opened %+v", e)
	}
	ta.wait(1, driver.AudioPlaying, time.Second, nil)
	var last time.Duration
	ta.wait(1, driver.AudioEnded, 5*time.Second, func(e driver.AudioEvent) {
		if e.Phase == driver.AudioProgress {
			if e.Position < last {
				t.Errorf("the position went back from %v to %v", last, e.Position)
			}
			last = e.Position
		}
	})
	onMain(func() {
		if p := ta.audio.players[1]; p.playing || p.release != nil {
			t.Error("an ended player plays on or holds the session")
		}
	})
	// Played again, it starts over.
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(1, driver.AudioPlaying, time.Second, nil)
	if e := ta.wait(1, driver.AudioProgress, 2*time.Second, nil); e.Position >= 300*time.Millisecond {
		t.Errorf("played again from %v", e.Position)
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioClose})
	ta.quiet(1, 300*time.Millisecond)
	if files, _ := os.ReadDir(ta.dir); len(files) != 0 {
		t.Errorf("%d temporary files left", len(files))
	}
}

func TestAPlayerLoopsSeeksAndPauses(t *testing.T) {
	ta := newTestAudio(t)
	path := filepath.Join(t.TempDir(), "loop.wav")
	if err := os.WriteFile(path, wav(300*time.Millisecond), 0o644); err != nil {
		t.Fatal(err)
	}
	openPlayer(ta, 1, driver.ImageSource{URI: path}, true)
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
	for {
		e := ta.wait(1, driver.AudioProgress, 3*time.Second, func(e driver.AudioEvent) {
			if e.Phase == driver.AudioEnded {
				t.Fatal("a looping player ended")
			}
		})
		if e.Laps > 0 {
			break
		}
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioSeek, Position: 100 * time.Millisecond})
	// The reports from before the seek count none.
	e := ta.wait(1, driver.AudioProgress, time.Second, nil)
	for e.Seeks == 0 {
		e = ta.wait(1, driver.AudioProgress, time.Second, nil)
	}
	if e.Seeks != 1 || e.Position != 100*time.Millisecond {
		t.Errorf("after the seek %+v", e)
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioPause})
	ta.wait(1, driver.AudioPaused, time.Second, nil)
	onMain(func() {
		if p := ta.audio.players[1]; p.playing || p.release != nil {
			t.Error("a paused player plays on or holds the session")
		}
	})
	ta.send(1, driver.AudioRequest{Command: driver.AudioClose})
	ta.quiet(1, 200*time.Millisecond)
}

func TestAPlayerQueuesLoopsAfterTheIntro(t *testing.T) {
	ta := newTestAudio(t)
	const start = 300 * time.Millisecond
	ta.send(1, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{Data: wav(750 * time.Millisecond)},
		Loop: true, LoopStart: start, Volume: 0.01, Rate: 1, ProgressInterval: 20 * time.Millisecond})
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
	var native, available bool
	onMain(func() {
		class := objc.ID(Class("AVPlayerLooper"))
		init := sel("initWithPlayer:templateItem:timeRange:existingItemsOrdering:")
		available = objc.Send[bool](class, sel("instancesRespondToSelector:"), init)
		native = ta.audio.players[1].looper != 0
	})
	if available && !native {
		t.Fatal("the player did not queue its loop")
	}
	intro, repeated := false, false
	for deadline := time.Now().Add(4 * time.Second); !repeated && time.Now().Before(deadline); {
		e := ta.wait(1, driver.AudioProgress, time.Second, nil)
		intro = intro || e.Laps == 0 && e.Position < start
		repeated = e.Laps > 0 && e.Position >= start
	}
	if !intro || !repeated {
		t.Fatalf("heard intro %v and repeated range %v", intro, repeated)
	}

	ta.send(1, driver.AudioRequest{Command: driver.AudioSeek, Position: 100 * time.Millisecond})
	var seekLap uint32
	for {
		e := ta.wait(1, driver.AudioProgress, time.Second, nil)
		if e.Seeks == 1 {
			if e.Position != 100*time.Millisecond {
				t.Fatalf("seek into the intro returned %+v", e)
			}
			seekLap = e.Laps
			break
		}
	}
	var introAgain bool
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		e := ta.wait(1, driver.AudioProgress, 3*time.Second, func(event driver.AudioEvent) {
			if event.Phase == driver.AudioPaused || event.Phase == driver.AudioFailure {
				t.Fatalf("the player stopped after seeking: %+v", event)
			}
		})
		introAgain = introAgain || e.Seeks == 1 && e.Position > 100*time.Millisecond && e.Position < start
		if introAgain && e.Laps > seekLap {
			break
		}
	}
	if !introAgain {
		t.Fatal("the native queue did not return to the intro after seeking")
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioSet, Volume: 0.01, Rate: 1})
	ta.wait(1, driver.AudioEnded, 3*time.Second, nil)
}

func TestAPlayerSeeksBeforeItLoads(t *testing.T) {
	ta := newTestAudio(t)
	ta.send(1, driver.AudioRequest{Command: driver.AudioOpen, Source: driver.ImageSource{Data: wav(time.Second)}, Volume: 0.01, Rate: 1,
		ProgressInterval: 50 * time.Millisecond, Position: 600 * time.Millisecond})
	ta.send(1, driver.AudioRequest{Command: driver.AudioPreload})
	ta.wait(1, driver.AudioOpened, 5*time.Second, nil)
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(1, driver.AudioPlaying, time.Second, nil)
	if e := ta.wait(1, driver.AudioProgress, 2*time.Second, nil); e.Position < 600*time.Millisecond {
		t.Errorf("played from %v, want 600ms on", e.Position)
	}
}

func TestAPlayerFailsAsTheDesignSays(t *testing.T) {
	ta := newTestAudio(t)
	for id, c := range map[uint32]struct {
		src  driver.ImageSource
		code string
	}{
		1: {driver.ImageSource{URI: filepath.Join(t.TempDir(), "missing.mp3")}, driver.AudioNotSupported},
		2: {driver.ImageSource{Data: []byte(strings.Repeat("not audio ", 100))}, driver.AudioDecode},
		3: {driver.ImageSource{URI: "/tmp/a\x00b.wav"}, driver.AudioNotSupported},
		4: {driver.ImageSource{URI: "ftp://example.com/a.mp3"}, driver.AudioNotSupported},
	} {
		openPlayer(ta, id, c.src, false)
		ta.send(id, driver.AudioRequest{Command: driver.AudioResume})
		if e := ta.wait(id, driver.AudioFailure, 10*time.Second, nil); e.Error != c.code {
			t.Errorf("player %d failed with %q (%s), want %q", id, e.Error, e.Message, c.code)
		}
		// Played again, it loads again and fails again.
		ta.send(id, driver.AudioRequest{Command: driver.AudioResume})
		ta.wait(id, driver.AudioFailure, 10*time.Second, nil)
	}
}

func TestAPreloadLoadsAFailedPlayerAgain(t *testing.T) {
	ta := newTestAudio(t)
	path := filepath.Join(t.TempDir(), "later.wav")
	openPlayer(ta, 1, driver.ImageSource{URI: path}, false)
	ta.send(1, driver.AudioRequest{Command: driver.AudioPreload})
	if e := ta.wait(1, driver.AudioFailure, 5*time.Second, nil); e.Error != driver.AudioNotSupported {
		t.Fatalf("a missing file failed with %q (%s)", e.Error, e.Message)
	}
	if err := os.WriteFile(path, wav(300*time.Millisecond), 0o644); err != nil {
		t.Fatal(err)
	}
	// The core waits in loading for the preload's answer: the failed player loads again.
	ta.send(1, driver.AudioRequest{Command: driver.AudioPreload})
	if e := ta.wait(1, driver.AudioOpened, 5*time.Second, nil); !near(e.Duration, 300*time.Millisecond) {
		t.Errorf("loaded again %+v", e)
	}
}

func TestAPlayerPlaysOnFromWhereItFailed(t *testing.T) {
	ta := newTestAudio(t)
	openPlayer(ta, 1, driver.ImageSource{Data: wav(3 * time.Second)}, false)
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
	var last time.Duration
	for last < 400*time.Millisecond {
		last = ta.wait(1, driver.AudioProgress, 2*time.Second, nil).Position
	}
	// The output lost while it plays, as AVPlayerItemFailedToPlayToEndTimeNotification reports it.
	onMain(func() { ta.audio.players[1].fail(driver.AudioFailed, "the output went") })
	ta.wait(1, driver.AudioFailure, time.Second, nil)
	// The core keeps the position it had and takes none lower without a seek, so the player plays on from there.
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(1, driver.AudioOpened, 5*time.Second, nil)
	ta.wait(1, driver.AudioPlaying, time.Second, nil)
	if e := ta.wait(1, driver.AudioProgress, 2*time.Second, nil); e.Position < last || e.Seeks != 0 {
		t.Errorf("played again from %v (%d seeks), want %v on", e.Position, e.Seeks, last)
	}
}

// playing opens player id over 3 seconds of silence and plays it until it reported 200 ms played.
func playing(ta *testAudio, id uint32) {
	ta.t.Helper()
	openPlayer(ta, id, driver.ImageSource{Data: wav(3 * time.Second)}, false)
	ta.send(id, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(id, driver.AudioPlaying, 5*time.Second, nil)
	for ta.wait(id, driver.AudioProgress, 2*time.Second, nil).Position < 200*time.Millisecond {
	}
}

// checkSystemPaused fails the test unless player id is paused, its AVPlayer too, holding no session.
func checkSystemPaused(ta *testAudio, id uint32) {
	ta.t.Helper()
	onMain(func() {
		p := ta.audio.players[id]
		if p.playing || p.release != nil || objc.Send[float32](p.player, sel("rate")) != 0 {
			ta.t.Error("a player the system paused plays on or holds the session")
		}
	})
}

// interrupt posts an AVAudioSessionInterruptionNotification of kind, 1 for began and 0 for ended, with options, as iOS posts it.
func interrupt(kind, options uint) {
	number := func(n uint) objc.ID { return objc.ID(Class("NSNumber")).Send(sel("numberWithUnsignedInteger:"), n) }
	info := objc.ID(Class("NSMutableDictionary")).Send(sel("dictionary"))
	info.Send(sel("setObject:forKey:"), number(kind), avName("AVAudioSessionInterruptionTypeKey"))
	info.Send(sel("setObject:forKey:"), number(options), avName("AVAudioSessionInterruptionOptionKey"))
	center := objc.ID(Class("NSNotificationCenter")).Send(sel("defaultCenter"))
	center.Send(sel("postNotificationName:object:userInfo:"), avName("AVAudioSessionInterruptionNotification"), objc.ID(0), info)
}

func TestAnInterruptionPausesThePlayersUntilTheyPlayAgain(t *testing.T) {
	ta := newTestAudio(t)
	playing(ta, 1)
	onMain(func() { interrupt(1, 0) })
	ta.wait(1, driver.AudioPaused, 500*time.Millisecond, nil)
	checkSystemPaused(ta, 1)
	ta.quiet(1, 300*time.Millisecond)
	// Ended with AVAudioSessionInterruptionOptionShouldResume, it leaves them paused: the core has them paused.
	onMain(func() { interrupt(0, 1) })
	ta.quiet(1, 400*time.Millisecond)
	checkSystemPaused(ta, 1)
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(1, driver.AudioPlaying, time.Second, nil)
	ta.wait(1, driver.AudioProgress, time.Second, nil)
}

func TestAStopNoCommandAskedForIsASystemPause(t *testing.T) {
	ta := newTestAudio(t)
	playing(ta, 1)
	onMain(func() {
		p := ta.audio.players[1]
		// Without its time observer, as when its call as the player stops comes while the rate is not yet 0, only the rate's change reports the stop.
		p.player.Send(sel("removeTimeObserver:"), p.timeToken)
		p.timeToken.Send(sel("release"))
		p.timeToken = 0
		p.player.Send(sel("pause"))
	})
	e := ta.wait(1, driver.AudioPaused, 500*time.Millisecond, nil)
	if e.Position <= 0 || e.Position >= 3*time.Second {
		t.Errorf("paused at %v", e.Position)
	}
	checkSystemPaused(ta, 1)
	ta.quiet(1, 300*time.Millisecond)
}

// encoded is a file of name holding length of silence that afconvert encoded with args, skipping the test where the Mac has no afconvert.
func encoded(t *testing.T, length time.Duration, name string, args ...string) string {
	t.Helper()
	afconvert, err := exec.LookPath("afconvert")
	if err != nil {
		t.Skip("no afconvert to encode the audio with")
	}
	dir := t.TempDir()
	source, out := filepath.Join(dir, "source.wav"), filepath.Join(dir, name)
	if err := os.WriteFile(source, wavOf(length, 44100, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command(afconvert, append(args, source, out)...).CombinedOutput(); err != nil {
		t.Fatalf("afconvert %v: %v: %s", args, err, b)
	}
	return out
}

// TestCompressedAudioDecodesAndPlays plays the formats besides WAV that the design names: AAC in an M4A and FLAC, which AVFoundation decodes. MP3 stays a check by hand, as no tool on a Mac encodes it.
func TestCompressedAudioDecodesAndPlays(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
	}{
		{"silence.m4a", []string{"-f", "m4af", "-d", "aac"}},
		{"silence.flac", []string{"-f", "flac", "-d", "flac"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := encoded(t, 400*time.Millisecond, c.name, c.args...)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			ta := newTestAudio(t)
			limits := func(src driver.ImageSource) driver.AudioRequest {
				return driver.AudioRequest{Command: driver.AudioLoad, Source: src, MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration}
			}
			// From its file and from its bytes, which the temporary file is named for.
			for id, src := range []driver.ImageSource{{URI: path}, {Data: data}} {
				ta.send(uint32(id+1), limits(src))
				if e := ta.wait(uint32(id+1), driver.AudioLoaded, 5*time.Second, nil); !near(e.Duration, 400*time.Millisecond) || e.Bytes == 0 || e.Cut {
					t.Errorf("sound %d loaded %+v", id+1, e)
				}
			}
			ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Volume: 0.01, Rate: 1})
			openPlayer(ta, 3, driver.ImageSource{URI: path}, false)
			ta.send(3, driver.AudioRequest{Command: driver.AudioResume})
			if e := ta.wait(3, driver.AudioOpened, 5*time.Second, nil); !near(e.Duration, 400*time.Millisecond) {
				t.Errorf("player opened %+v", e)
			}
			ta.wait(3, driver.AudioPlaying, time.Second, nil)
			ta.wait(3, driver.AudioEnded, 5*time.Second, nil)
		})
	}
}

func TestAudioThatCannotBeDecodedFailsWithDecode(t *testing.T) {
	ta := newTestAudio(t)
	dir := t.TempDir()
	id := uint32(0)
	for _, name := range []string{"broken.m4a", "broken.flac", "broken.mp3"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(strings.Repeat("not audio ", 100)), 0o644); err != nil {
			t.Fatal(err)
		}
		id++
		ta.send(id, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{URI: path}, MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration})
		if e := ta.wait(id, driver.AudioFailure, 5*time.Second, nil); e.Error != driver.AudioDecode {
			t.Errorf("sound of %s failed with %q (%s), want %q", name, e.Error, e.Message, driver.AudioDecode)
		}
		id++
		openPlayer(ta, id, driver.ImageSource{URI: path}, false)
		ta.send(id, driver.AudioRequest{Command: driver.AudioResume})
		if e := ta.wait(id, driver.AudioFailure, 10*time.Second, nil); e.Error != driver.AudioDecode {
			t.Errorf("player of %s failed with %q (%s), want %q", name, e.Error, e.Message, driver.AudioDecode)
		}
	}
}

func TestAudioExtension(t *testing.T) {
	for _, c := range []struct {
		data      []byte
		uri, want string
	}{
		{wav(0), "", ".wav"},
		{[]byte("ID3\x04"), "", ".mp3"},
		{[]byte("????ftypM4A "), "https://example.com/a.mp3", ".m4a"},
		{nil, "https://example.com/voice.MP3?v=2", ".mp3"},
		{nil, "asset:sounds/click.caf", ".caf"},
		{nil, "data:audio/mpeg;base64,AA==", ""},
		{nil, "/tmp/name.with spaces", ""},
	} {
		if got := audioExtension(c.data, c.uri); got != c.want {
			t.Errorf("audioExtension(%q) = %q, want %q", c.uri, got, c.want)
		}
	}
}

func TestAudioFileURLRefusesWhatNoURLNames(t *testing.T) {
	onMain(func() {
		for _, path := range []string{"", "/tmp/\xff.wav", "/tmp/a\x00.wav"} {
			if audioFileURL(path) != 0 {
				t.Errorf("audioFileURL(%q) named a URL", path)
			}
		}
		if audioFileURL("/tmp/a.wav") == 0 {
			t.Error("audioFileURL named no URL for a plain path")
		}
	})
}

// toneWAV is length of a 440 Hz sine wave as 16-bit PCM WAV at rate with channels.
func toneWAV(length time.Duration, rate, channels int) []byte {
	b := wavOf(length, rate, channels)
	frames := (len(b) - 44) / (2 * channels)
	for i := range frames {
		sample := int16(math.Sin(2*math.Pi*440*float64(i)/float64(rate)) * 16000)
		for ch := range channels {
			off := 44 + (i*channels+ch)*2
			binary.LittleEndian.PutUint16(b[off:], uint16(sample))
		}
	}
	return b
}

// enableOfflineRendering installs an engine that can render stereo audio without an output device.
func (ta *testAudio) enableOfflineRendering() bool {
	engine := objc.ID(Class("AVAudioEngine")).Send(sel("alloc")).Send(sel("init"))
	format := objc.ID(Class("AVAudioFormat")).Send(sel("alloc")).Send(sel("initStandardFormatWithSampleRate:channels:"), float64(44100), uint32(2))
	defer format.Send(sel("release"))
	var nsErr objc.ID
	const offline = 0 // AVAudioEngineManualRenderingModeOffline
	if !objc.Send[bool](engine, sel("enableManualRenderingMode:format:maximumFrameCount:error:"), int(offline), format, uint32(4096), unsafe.Pointer(&nsErr)) {
		ta.t.Error(describeError(nsErr, "enable offline rendering"))
		engine.Send(sel("release"))
		return false
	}
	engine.Send(sel("mainMixerNode"))
	ta.audio.engine = engine
	return true
}

// TestASoundPansStereo renders a mono and a stereo sound offline through AVAudioEngine at left (-1), center (0) and right (+1) pan and verifies the rendered stereo channels.
func TestASoundPansStereo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		channels int
	}{
		{"mono", 1},
		{"stereo", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ta := newTestAudio(t)
			ta.send(1, driver.AudioRequest{
				Command:     driver.AudioLoad,
				Source:      driver.ImageSource{Data: toneWAV(100*time.Millisecond, 44100, tc.channels)},
				MaxBytes:    driver.MaxSoundBytes,
				MaxDuration: driver.MaxSoundDuration,
			})
			ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)

			renderRMS := func(pan float32) (left, right float64) {
				onMain(func() {
					if ta.audio.engine == 0 && !ta.enableOfflineRendering() {
						return
					}
					ta.audio.play(1, &driver.AudioRequest{Command: driver.AudioPlay, Volume: 1, Rate: 1, Pan: pan})
					ta.audio.flush()
					if len(ta.audio.voices) == 0 {
						t.Fatal("no voice")
					}
					gotPan := objc.Send[float32](ta.audio.voices[0].mixer, sel("pan"))
					if gotPan != pan {
						t.Errorf("mixer pan = %v, want %v", gotPan, pan)
					}
					outFmt := ta.audio.engine.Send(sel("manualRenderingFormat"))
					buf := objc.ID(Class("AVAudioPCMBuffer")).Send(sel("alloc")).Send(sel("initWithPCMFormat:frameCapacity:"), outFmt, uint32(4096))
					defer buf.Send(sel("release"))
					var nsErr objc.ID
					// Render 2048 frames (about 46 ms) twice and measure the second. Offline, a player started on a reused node may begin only at the next render call, so the first can be silent, and by the second the mixer's click-free pan ramp has settled; the 100 ms tone still covers it.
					for range 2 {
						status := objc.Send[int](ta.audio.engine, sel("renderOffline:toBuffer:error:"), uint32(2048), buf, unsafe.Pointer(&nsErr))
						if status != 0 { // AVAudioEngineManualRenderingStatusSuccess
							t.Fatalf("renderOffline status %d: %s", status, describeError(nsErr, "failed"))
						}
					}
					n := int(objc.Send[uint32](buf, sel("frameLength")))
					chPtrs := objc.Send[*[2]*float32](buf, sel("floatChannelData"))
					lSamples := unsafe.Slice(chPtrs[0], n)
					rSamples := unsafe.Slice(chPtrs[1], n)
					var lSum, rSum float64
					start := n / 2
					for i := start; i < n; i++ {
						lSum += float64(lSamples[i]) * float64(lSamples[i])
						rSum += float64(rSamples[i]) * float64(rSamples[i])
					}
					count := float64(n - start)
					left = math.Sqrt(lSum / count)
					right = math.Sqrt(rSum / count)
					ta.audio.stop(1)
				})
				return left, right
			}

			lLeft, rLeft := renderRMS(-1)
			lCenter, rCenter := renderRMS(0)
			lRight, rRight := renderRMS(1)
			t.Logf("%s RMS: pan=-1 (L=%.4f R=%.4f), pan=0 (L=%.4f R=%.4f), pan=+1 (L=%.4f R=%.4f)",
				tc.name, lLeft, rLeft, lCenter, rCenter, lRight, rRight)
			if lLeft <= 0.1 || rLeft >= 0.01 {
				t.Errorf("%s pan=-1: got L=%.4f R=%.4f, want left audible and right silent", tc.name, lLeft, rLeft)
			}
			if lCenter <= 0.1 || rCenter <= 0.1 || math.Abs(lCenter-rCenter) > 0.02 {
				t.Errorf("%s pan=0: got L=%.4f R=%.4f, want balanced stereo", tc.name, lCenter, rCenter)
			}
			if lRight >= 0.01 || rRight <= 0.1 {
				t.Errorf("%s pan=+1: got L=%.4f R=%.4f, want left silent and right audible", tc.name, lRight, rRight)
			}
		})
	}
}

func TestSoundPlaybackHasIndependentNativeControls(t *testing.T) {
	ta := newTestAudio(t)
	ta.send(1, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: wav(2 * time.Second)},
		MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration})
	ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)
	if reason := ta.outputUnavailable(); reason != "" {
		t.Skip(reason)
	}
	onMain(func() {
		for id := uint32(1); id <= 2; id++ {
			ta.audio.Handle(1, &driver.AudioRequest{Command: driver.AudioPlay, Playback: id, Volume: 0.05, Rate: 1})
		}
		ta.audio.Handle(1, &driver.AudioRequest{Command: driver.AudioPlaybackSet, Playback: 2, Volume: 0, Rate: 2})
		ta.audio.flush()
		voices := 0
		for _, v := range ta.audio.voices {
			if v.sound != 0 {
				voices++
			}
			switch v.playback {
			case 1:
				if got := objc.Send[float32](v.mixer, sel("outputVolume")); got != 0.05 {
					t.Errorf("other playback volume = %g", got)
				}
			case 2:
				volume := objc.Send[float32](v.mixer, sel("outputVolume"))
				rate := objc.Send[float32](v.varispeed, sel("rate"))
				if volume != 0 || rate != 2 {
					t.Errorf("live settings = volume %g, rate %g", volume, rate)
				}
			}
		}
		if voices != 2 {
			t.Errorf("started %d voices, want two", voices)
		}
		ta.audio.Handle(1, &driver.AudioRequest{Command: driver.AudioPlaybackStop, Playback: 1})
	})
	if e := ta.wait(1, driver.AudioPlaybackEnded, time.Second, nil); e.Playback != 1 {
		t.Fatalf("stop ended playback %d", e.Playback)
	}
	if e := ta.wait(1, driver.AudioPlaybackEnded, 3*time.Second, nil); e.Playback != 2 {
		t.Fatalf("natural completion ended playback %d", e.Playback)
	}
	ta.quiet(1, 100*time.Millisecond)
}

func TestSoundPlaybackEndsOldestAtNativeLimit(t *testing.T) {
	ta := newTestAudio(t)
	ta.send(1, driver.AudioRequest{Command: driver.AudioLoad, Source: driver.ImageSource{Data: wav(2 * time.Second)},
		MaxBytes: driver.MaxSoundBytes, MaxDuration: driver.MaxSoundDuration})
	ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)
	onMain(func() {
		for id := uint32(1); id <= driver.MaxSoundVoices+1; id++ {
			ta.audio.Handle(1, &driver.AudioRequest{Command: driver.AudioPlay, Playback: id, Rate: 1})
		}
		active := 0
		for _, v := range ta.audio.voices {
			if v.sound != 0 {
				active++
			}
		}
		if active != driver.MaxSoundVoices {
			t.Errorf("active voices = %d, want %d", active, driver.MaxSoundVoices)
		}
	})
	if e := ta.wait(1, driver.AudioPlaybackEnded, time.Second, nil); e.Playback != 1 {
		t.Fatalf("eviction ended playback %d instead of the oldest", e.Playback)
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioStop})
	for id := uint32(2); id <= driver.MaxSoundVoices+1; id++ {
		e := ta.wait(1, driver.AudioPlaybackEnded, time.Second, nil)
		if e.Playback < 2 || e.Playback > driver.MaxSoundVoices+1 {
			t.Fatalf("stop ended unexpected playback %d", e.Playback)
		}
	}
	ta.quiet(1, 100*time.Millisecond)
}

func TestPlayerMutePreservesNativePlayback(t *testing.T) {
	ta := newTestAudio(t)
	playing(ta, 1)
	var native objc.ID
	onMain(func() { native = ta.audio.players[1].player })
	check := func(volume float32) {
		t.Helper()
		onMain(func() {
			p := ta.audio.players[1]
			got := objc.Send[float32](p.player, sel("volume"))
			rate := objc.Send[float32](p.player, sel("rate"))
			if p.player != native || !p.playing || got != volume || rate != 1 {
				t.Errorf("player %v, playing %v, volume %g, rate %g; want original player playing at volume %g and rate 1",
					p.player == native, p.playing, got, rate, volume)
			}
		})
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioSet, Volume: 0, Rate: 1})
	check(0)
	if p := ta.wait(1, driver.AudioProgress, time.Second, nil).Position; p <= 200*time.Millisecond {
		t.Fatalf("muted player did not advance: %v", p)
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioSet, Volume: 0.5, Rate: 1})
	check(0.5)
}

func TestAPlayerSeeksToOrNearItsEnd(t *testing.T) {
	const length = time.Second
	noPause := func(t *testing.T) func(driver.AudioEvent) {
		return func(e driver.AudioEvent) {
			if e.Phase == driver.AudioPaused || e.Phase == driver.AudioFailure {
				t.Fatalf("expected AudioEnded, got %+v", e)
			}
		}
	}

	for _, tc := range []struct {
		name   string
		target time.Duration
	}{
		{"near_end_995ms", length - 5*time.Millisecond},
		{"near_end_980ms", length - 20*time.Millisecond},
		{"exact_end", length},
		{"past_end", length + 500*time.Millisecond},
	} {
		t.Run("playing_"+tc.name, func(t *testing.T) {
			ta := newTestAudio(t)
			openPlayer(ta, 1, driver.ImageSource{Data: wav(length)}, false)
			ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
			ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
			ta.wait(1, driver.AudioProgress, 2*time.Second, nil)
			ta.send(1, driver.AudioRequest{Command: driver.AudioSeek, Position: tc.target})
			ta.wait(1, driver.AudioEnded, 2*time.Second, noPause(t))
		})
	}

	t.Run("open_at_end_then_play", func(t *testing.T) {
		ta := newTestAudio(t)
		ta.send(1, driver.AudioRequest{
			Command:          driver.AudioOpen,
			Source:           driver.ImageSource{Data: wav(length)},
			Volume:           0.01,
			Rate:             1,
			ProgressInterval: 50 * time.Millisecond,
			Position:         length,
		})
		ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
		ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
		ta.wait(1, driver.AudioEnded, 2*time.Second, noPause(t))
	})

	t.Run("seek_to_end_while_paused_then_play", func(t *testing.T) {
		ta := newTestAudio(t)
		openPlayer(ta, 1, driver.ImageSource{Data: wav(length)}, false)
		ta.send(1, driver.AudioRequest{Command: driver.AudioPreload})
		ta.wait(1, driver.AudioOpened, 5*time.Second, nil)
		ta.send(1, driver.AudioRequest{Command: driver.AudioSeek, Position: length})
		ta.wait(1, driver.AudioProgress, time.Second, nil)
		// Allow the paused seek completion handler to finish before resuming.
		time.Sleep(150 * time.Millisecond)
		ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
		ta.wait(1, driver.AudioPlaying, time.Second, nil)
		ta.wait(1, driver.AudioEnded, 2*time.Second, noPause(t))
	})

	t.Run("end_notification_during_seek_to_end", func(t *testing.T) {
		ta := newTestAudio(t)
		openPlayer(ta, 1, driver.ImageSource{Data: wav(length)}, false)
		ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
		ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
		ta.wait(1, driver.AudioProgress, 2*time.Second, nil)
		// Hold seeking=true across the real end-of-item notification to mirror
		// AVPlayerItemDidPlayToEndTimeNotification beating seekTime's OnMain block.
		var releaseSeek func()
		onMain(func() {
			p := ta.audio.players[1]
			p.seek(length)
			// Supersede the real seek's serial so its completion block won't clear p.seeking
			// before the real AVPlayerItemDidPlayToEndTimeNotification arrives.
			p.seekSerial++
			serial, player := p.seekSerial, p.player
			releaseSeek = func() {
				onMain(func() {
					p.finishSeek(player, serial, false)
				})
			}
		})
		// Wait until AVPlayer actually reached end (rate==0 at duration) while p.seeking was true.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var atEnd bool
			onMain(func() {
				p := ta.audio.players[1]
				atEnd = objc.Send[float32](p.player, sel("rate")) == 0 && p.now() >= p.duration()-10*time.Millisecond
			})
			if atEnd {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		releaseSeek()
		ta.wait(1, driver.AudioEnded, 1*time.Second, noPause(t))
	})

	t.Run("stale_end_notification_during_backward_seek_ignored", func(t *testing.T) {
		ta := newTestAudio(t)
		openPlayer(ta, 1, driver.ImageSource{Data: wav(length)}, false)
		ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
		ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
		ta.wait(1, driver.AudioProgress, 2*time.Second, nil)
		onMain(func() {
			p := ta.audio.players[1]
			p.seek(100 * time.Millisecond)
			// Simulate a stale end notification arriving while seeking backward.
			p.reachedEnd()
		})
		// Must keep playing past 100ms rather than ending immediately.
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			e := ta.wait(1, driver.AudioProgress, time.Second, func(ev driver.AudioEvent) {
				if ev.Phase == driver.AudioEnded || ev.Phase == driver.AudioPaused || ev.Phase == driver.AudioFailure {
					t.Fatalf("backward seek stopped prematurely: %+v", ev)
				}
			})
			if e.Position >= 300*time.Millisecond {
				break
			}
		}
		ta.wait(1, driver.AudioEnded, 2*time.Second, noPause(t))
	})

	t.Run("m4a_seek_to_end", func(t *testing.T) {
		path := encoded(t, length, "seek-end.m4a", "-f", "m4af", "-d", "aac")
		ta := newTestAudio(t)
		openPlayer(ta, 1, driver.ImageSource{URI: path}, false)
		ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
		ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
		ta.wait(1, driver.AudioProgress, 2*time.Second, nil)
		ta.send(1, driver.AudioRequest{Command: driver.AudioSeek, Position: length})
		ta.wait(1, driver.AudioEnded, 2*time.Second, noPause(t))
	})

	t.Run("m4a_open_at_end_then_play", func(t *testing.T) {
		path := encoded(t, length, "open-end.m4a", "-f", "m4af", "-d", "aac")
		ta := newTestAudio(t)
		ta.send(1, driver.AudioRequest{
			Command:          driver.AudioOpen,
			Source:           driver.ImageSource{URI: path},
			Volume:           0.01,
			Rate:             1,
			ProgressInterval: 50 * time.Millisecond,
			Position:         length,
		})
		ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
		ta.wait(1, driver.AudioPlaying, 5*time.Second, nil)
		ta.wait(1, driver.AudioEnded, 2*time.Second, noPause(t))
	})
}

func stereoLeftOnlyWAV(length time.Duration, rate int) []byte {
	const channels = 2
	frame := 2 * channels
	frames := int(length.Seconds() * float64(rate))
	size := frames * frame
	b := make([]byte, 44+size)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+size))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1)
	binary.LittleEndian.PutUint16(b[22:], channels)
	binary.LittleEndian.PutUint32(b[24:], uint32(rate))
	binary.LittleEndian.PutUint32(b[28:], uint32(rate*frame))
	binary.LittleEndian.PutUint16(b[32:], uint16(frame))
	binary.LittleEndian.PutUint16(b[34:], 16)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(size))
	for i := range frames {
		sample := int16(12000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
		binary.LittleEndian.PutUint16(b[44+i*4:], uint16(sample))
		// Right channel remains zero.
	}
	return b
}

func TestSoundPlaybackPauseResumeStopAndEviction(t *testing.T) {
	ta := newTestAudio(t)
	if why := ta.outputUnavailable(); why != "" {
		t.Skip(why)
	}
	const length = 1200 * time.Millisecond
	ta.send(1, driver.AudioRequest{
		Command:     driver.AudioLoad,
		Source:      driver.ImageSource{Data: wav(length)},
		MaxBytes:    driver.MaxSoundBytes,
		MaxDuration: driver.MaxSoundDuration,
	})
	ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)

	// Play, pause after ~300ms, hold paused longer than total duration, then resume.
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 10, Volume: 0.01, Rate: 1})
	ta.native(func() {})
	time.Sleep(300 * time.Millisecond)
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlaybackPause, Playback: 10})
	ta.native(func() {})

	// Wait longer than the full 1.2s sound; paused playback must stay alive.
	select {
	case r := <-ta.reports:
		t.Fatalf("paused playback ended early: %+v", r)
	case <-time.After(1400 * time.Millisecond):
	}

	resumed := time.Now()
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlaybackResume, Playback: 10})
	ev := ta.wait(1, driver.AudioPlaybackEnded, 3*time.Second, nil)
	if ev.Playback != 10 {
		t.Fatalf("ended playback = %d, want 10", ev.Playback)
	}
	if elapsed := time.Since(resumed); elapsed < 400*time.Millisecond {
		t.Fatalf("resumed playback finished too soon (%v), expected remaining ~900ms", elapsed)
	}

	// Stop on a paused playback ends it promptly.
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 11, Volume: 0.01, Rate: 1})
	ta.native(func() {})
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlaybackPause, Playback: 11})
	ta.native(func() {})
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlaybackStop, Playback: 11})
	if ev := ta.wait(1, driver.AudioPlaybackEnded, time.Second, nil); ev.Playback != 11 {
		t.Fatalf("stopped paused playback = %d, want 11", ev.Playback)
	}

	// Eviction prefers playing voices over paused voices at the limit.
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 20, Volume: 0.01, Rate: 1, MaxPlaybacks: 2})
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlaybackPause, Playback: 20})
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 21, Volume: 0.01, Rate: 1, MaxPlaybacks: 2})
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 22, Volume: 0.01, Rate: 1, MaxPlaybacks: 2})
	if ev := ta.wait(1, driver.AudioPlaybackEnded, time.Second, nil); ev.Playback != 21 {
		t.Fatalf("evicted playback = %d, want oldest playing 21 (not paused 20)", ev.Playback)
	}
	// When all voices are paused, the oldest paused voice is evicted.
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlaybackPause, Playback: 22})
	ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 23, Volume: 0.01, Rate: 1, MaxPlaybacks: 2})
	if ev := ta.wait(1, driver.AudioPlaybackEnded, time.Second, nil); ev.Playback != 20 {
		t.Fatalf("all-paused eviction = %d, want oldest paused 20", ev.Playback)
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioStop})
}

func TestMonoOutputSumsPannedSoundAndPlayer(t *testing.T) {
	ta := newTestAudio(t)
	// Enabling mono before any playback must not open the audio engine.
	ta.send(0, driver.AudioRequest{Command: driver.AudioSetMono, Mono: true})
	ta.native(func() {
		if ta.audio.engine != 0 {
			t.Fatal("SetMonoOutput opened AVAudioEngine before any playback")
		}
	})
	if why := ta.outputUnavailable(); why != "" {
		t.Skip(why)
	}

	data := stereoLeftOnlyWAV(800*time.Millisecond, 8000)
	ta.send(1, driver.AudioRequest{
		Command:     driver.AudioLoad,
		Source:      driver.ImageSource{Data: data},
		MaxBytes:    driver.MaxSoundBytes,
		MaxDuration: driver.MaxSoundDuration,
	})
	ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)

	ta.send(1, driver.AudioRequest{Command: driver.AudioPlay, Playback: 1, Volume: 0.01, Rate: 1, Pan: -1})
	ta.native(func() {
		main := ta.audio.engine.Send(sel("mainMixerNode"))
		inFmt := main.Send(sel("inputFormatForBus:"), ta.audio.voices[0].mainBus)
		if ch := objc.Send[uint32](inFmt, sel("channelCount")); ch != 1 {
			t.Fatalf("mono voice input bus channels = %d, want 1", ch)
		}
		if len(ta.audio.voices) == 0 || objc.Send[float32](ta.audio.voices[0].mixer, sel("pan")) != 0 {
			t.Fatalf("mono voice pan = %v, want 0", objc.Send[float32](ta.audio.voices[0].mixer, sel("pan")))
		}
	})

	// Toggling mono off restores the voice's pan and stereo bus format.
	ta.send(0, driver.AudioRequest{Command: driver.AudioSetMono, Mono: false})
	ta.native(func() {
		main := ta.audio.engine.Send(sel("mainMixerNode"))
		inFmt := main.Send(sel("inputFormatForBus:"), ta.audio.voices[0].mainBus)
		if ch := objc.Send[uint32](inFmt, sel("channelCount")); ch != 2 {
			t.Fatalf("restored stereo voice bus channels = %d, want 2", ch)
		}
		if pan := objc.Send[float32](ta.audio.voices[0].mixer, sel("pan")); pan != -1 {
			t.Fatalf("restored stereo voice pan = %v, want -1", pan)
		}
	})

	// Toggling mono back on zeroes pan and returns the voice bus to mono.
	ta.send(0, driver.AudioRequest{Command: driver.AudioSetMono, Mono: true})
	ta.native(func() {
		main := ta.audio.engine.Send(sel("mainMixerNode"))
		inFmt := main.Send(sel("inputFormatForBus:"), ta.audio.voices[0].mainBus)
		if ch := objc.Send[uint32](inFmt, sel("channelCount")); ch != 1 {
			t.Fatalf("re-enabled mono voice bus channels = %d, want 1", ch)
		}
		if pan := objc.Send[float32](ta.audio.voices[0].mixer, sel("pan")); pan != 0 {
			t.Fatalf("re-enabled mono voice pan = %v, want 0", pan)
		}
	})
	ta.send(1, driver.AudioRequest{Command: driver.AudioStop})

	// A Player with mono enabled attaches a mono audioMix and plays to completion.
	ta.send(2, driver.AudioRequest{
		Command:          driver.AudioOpen,
		Source:           driver.ImageSource{Data: data},
		Volume:           0.01,
		Rate:             1,
		ProgressInterval: 50 * time.Millisecond,
	})
	ta.send(2, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(2, driver.AudioPlaying, 5*time.Second, nil)
	onMain(func() {
		p := ta.audio.players[2]
		if p == nil || p.item == 0 || p.item.Send(sel("audioMix")) == 0 {
			t.Fatal("mono AVPlayerItem did not attach an audioMix")
		}
	})
	ta.wait(2, driver.AudioEnded, 3*time.Second, nil)
	ta.send(2, driver.AudioRequest{Command: driver.AudioClose})
}

// TestMonoOutputRendersEqualChannelsOffline renders both a mono sound panned fully left and a left-only stereo sound offline through AVAudioEngine with mono output enabled, verifying equal left and right channel RMS.
func TestMonoOutputRendersEqualChannelsOffline(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"mono_panned_left", toneWAV(200*time.Millisecond, 44100, 1)},
		{"stereo_left_only", stereoLeftOnlyWAV(200*time.Millisecond, 44100)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ta := newTestAudio(t)
			ta.send(1, driver.AudioRequest{
				Command:     driver.AudioLoad,
				Source:      driver.ImageSource{Data: tc.data},
				MaxBytes:    driver.MaxSoundBytes,
				MaxDuration: driver.MaxSoundDuration,
			})
			ta.wait(1, driver.AudioLoaded, 5*time.Second, nil)

			var left, right float64
			onMain(func() {
				if !ta.enableOfflineRendering() {
					return
				}
				ta.audio.Handle(0, &driver.AudioRequest{Command: driver.AudioSetMono, Mono: true})
				ta.audio.play(1, &driver.AudioRequest{Command: driver.AudioPlay, Volume: 1, Rate: 1, Pan: -1})
				ta.audio.flush()
				outFmt := ta.audio.engine.Send(sel("manualRenderingFormat"))
				buf := objc.ID(Class("AVAudioPCMBuffer")).Send(sel("alloc")).Send(sel("initWithPCMFormat:frameCapacity:"), outFmt, uint32(4096))
				defer buf.Send(sel("release"))
				var nsErr objc.ID
				for range 2 {
					if status := objc.Send[int](ta.audio.engine, sel("renderOffline:toBuffer:error:"), uint32(2048), buf, unsafe.Pointer(&nsErr)); status != 0 {
						t.Fatalf("renderOffline status %d: %s", status, describeError(nsErr, "failed"))
					}
				}
				n := int(objc.Send[uint32](buf, sel("frameLength")))
				chPtrs := objc.Send[*[2]*float32](buf, sel("floatChannelData"))
				lSamples := unsafe.Slice(chPtrs[0], n)
				rSamples := unsafe.Slice(chPtrs[1], n)
				var lSum, rSum float64
				start := n / 2
				for i := start; i < n; i++ {
					lSum += float64(lSamples[i]) * float64(lSamples[i])
					rSum += float64(rSamples[i]) * float64(rSamples[i])
				}
				count := float64(n - start)
				left = math.Sqrt(lSum / count)
				right = math.Sqrt(rSum / count)
				ta.audio.stop(1)
			})
			if left < 0.05 || right < 0.05 {
				t.Fatalf("mono render too quiet: L=%.4f R=%.4f", left, right)
			}
			if diff := math.Abs(left - right); diff > 0.001 {
				t.Fatalf("mono render channels differ: L=%.4f R=%.4f (diff=%.4f)", left, right, diff)
			}
		})
	}
}

func TestAudioSystemEventParsers(t *testing.T) {
	if ev, ok := parseAudioInterruption(1, 0); !ok || ev.Kind != driver.AudioInterruptionBegan || ev.ShouldResume {
		t.Fatalf("began = (%+v, %v)", ev, ok)
	}
	if ev, ok := parseAudioInterruption(0, 0); !ok || ev.Kind != driver.AudioInterruptionEnded || ev.ShouldResume {
		t.Fatalf("ended no resume = (%+v, %v)", ev, ok)
	}
	if ev, ok := parseAudioInterruption(0, 1); !ok || ev.Kind != driver.AudioInterruptionEnded || !ev.ShouldResume {
		t.Fatalf("ended should resume = (%+v, %v)", ev, ok)
	}
	if _, ok := parseAudioInterruption(9, 0); ok {
		t.Fatal("unknown interruption kind accepted")
	}

	if c, ok := parseAudioRouteReason(1); !ok || c != driver.AudioRouteNewDevice {
		t.Fatalf("new device = (%v, %v)", c, ok)
	}
	if c, ok := parseAudioRouteReason(2); !ok || c != driver.AudioRouteDeviceUnavailable {
		t.Fatalf("old device unavailable = (%v, %v)", c, ok)
	}
	if _, ok := parseAudioRouteReason(3); ok {
		t.Fatal("category change should not emit route change")
	}

	if playing, ok := parseSecondaryAudioHint(1); !ok || !playing {
		t.Fatalf("hint begin = (%v, %v)", playing, ok)
	}
	if playing, ok := parseSecondaryAudioHint(0); !ok || playing {
		t.Fatalf("hint end = (%v, %v)", playing, ok)
	}
	if _, ok := parseSecondaryAudioHint(2); ok {
		t.Fatal("unknown hint accepted")
	}

	if c, ok := classifyMacRouteChange(10, 10, true); ok {
		t.Fatalf("same device emitted %v", c)
	}
	if c, ok := classifyMacRouteChange(10, 20, false); !ok || c != driver.AudioRouteDeviceUnavailable {
		t.Fatalf("dead previous device = (%v, %v)", c, ok)
	}
	if c, ok := classifyMacRouteChange(10, 0, true); !ok || c != driver.AudioRouteDeviceUnavailable {
		t.Fatalf("no next device = (%v, %v)", c, ok)
	}
	if c, ok := classifyMacRouteChange(10, 20, true); !ok || c != driver.AudioRouteNewDevice {
		t.Fatalf("alive previous device switched to new = (%v, %v)", c, ok)
	}
}

func TestPlayerPauseReasonAppAndSystem(t *testing.T) {
	ta := newTestAudio(t)
	ta.send(0, driver.AudioRequest{Command: driver.AudioObserve})
	playing(ta, 1)
	ta.send(1, driver.AudioRequest{Command: driver.AudioPause})
	if e := ta.wait(1, driver.AudioPaused, 2*time.Second, nil); e.PauseReason != driver.AudioPauseApp {
		t.Fatalf("app pause reason = %v, want app", e.PauseReason)
	}
	ta.send(1, driver.AudioRequest{Command: driver.AudioResume})
	ta.wait(1, driver.AudioPlaying, 2*time.Second, nil)
	onMain(func() { ta.audio.PausePlayers() })
	if e := ta.wait(1, driver.AudioPaused, 2*time.Second, nil); e.PauseReason != driver.AudioPauseSystem {
		t.Fatalf("system pause reason = %v, want system", e.PauseReason)
	}
}

func TestAudioSessionNotificationsReportSystemEvents(t *testing.T) {
	postNote := func(name, key string, value uint) {
		number := objc.ID(Class("NSNumber")).Send(sel("numberWithUnsignedInteger:"), value)
		info := objc.ID(Class("NSMutableDictionary")).Send(sel("dictionary"))
		info.Send(sel("setObject:forKey:"), number, avName(key))
		center := objc.ID(Class("NSNotificationCenter")).Send(sel("defaultCenter"))
		center.Send(sel("postNotificationName:object:userInfo:"), avName(name), objc.ID(0), info)
	}
	ta := newTestAudio(t)
	ta.send(0, driver.AudioRequest{Command: driver.AudioObserve})

	onMain(func() { interrupt(1, 0) })
	if e := ta.wait(0, driver.AudioInterrupted, time.Second, nil); e.Interruption.Kind != driver.AudioInterruptionBegan || e.Interruption.ShouldResume {
		t.Fatalf("began event = %+v", e)
	}
	onMain(func() { interrupt(0, 1) })
	if e := ta.wait(0, driver.AudioInterrupted, time.Second, nil); e.Interruption.Kind != driver.AudioInterruptionEnded || !e.Interruption.ShouldResume {
		t.Fatalf("ended event = %+v", e)
	}

	onMain(func() { postNote("AVAudioSessionRouteChangeNotification", "AVAudioSessionRouteChangeReasonKey", 2) })
	if e := ta.wait(0, driver.AudioRouteChanged, time.Second, nil); e.RouteChange != driver.AudioRouteDeviceUnavailable {
		t.Fatalf("unavailable route = %+v", e)
	}
	onMain(func() { postNote("AVAudioSessionRouteChangeNotification", "AVAudioSessionRouteChangeReasonKey", 1) })
	if e := ta.wait(0, driver.AudioRouteChanged, time.Second, nil); e.RouteChange != driver.AudioRouteNewDevice {
		t.Fatalf("new device route = %+v", e)
	}

	onMain(func() {
		postNote("AVAudioSessionSilenceSecondaryAudioHintNotification", "AVAudioSessionSilenceSecondaryAudioHintTypeKey", 1)
	})
	if e := ta.wait(0, driver.AudioOtherAudio, time.Second, nil); !e.OtherAudio {
		t.Fatalf("other audio begin = %+v", e)
	}
	onMain(func() {
		postNote("AVAudioSessionSilenceSecondaryAudioHintNotification", "AVAudioSessionSilenceSecondaryAudioHintTypeKey", 0)
	})
	if e := ta.wait(0, driver.AudioOtherAudio, time.Second, nil); e.OtherAudio {
		t.Fatalf("other audio end = %+v", e)
	}
}
