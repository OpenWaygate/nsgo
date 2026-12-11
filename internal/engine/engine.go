// Package engine runs an app on a goroutine of its own and hands the
// platform one MountBatch per commit.
package engine

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/logging"
)

// SharedMounter is a Platform that applies each batch within Mount, on
// the engine goroutine, as the web does: its batches are the tree's own
// items, not copies (core.Tree.CommitShared).
type SharedMounter interface {
	Platform
	MountsAtOnce()
}

// ApproximateTextSize estimates text geometry if a platform cannot measure it.
func ApproximateTextSize(t *driver.AttributedText, width driver.Points) driver.Size {
	return (core.ApproxTextEngine{}).Prepare(t).Measure(width)
}

// Platform is what a backend gives the engine.
type Platform interface {
	driver.TextEngine
	// Mount receives each commit on the engine goroutine. The platform
	// applies it on its main thread, in one hop, without waiting.
	Mount(batch *driver.MountBatch)
	// RequestFrame asks for the next display frame. The platform calls
	// Frame when that frame begins, once for each request, and only then.
	// It is called from the engine goroutine, so it must not block. A
	// platform with no display frame leaves it empty, and the app's frame
	// callbacks wait.
	RequestFrame()
	// SubmitGPU submits an off-commit GPUFrame directly to the platform's
	// render thread without triggering a UI view-tree commit (docs/architecture/gpu.md).
	// Called on the engine goroutine; must not block.
	SubmitGPU(frame driver.GPUFrame)
}

// frameRateSetter is a platform whose display clock takes a preferred rate.
type frameRateSetter interface {
	SetPreferredFrameRate(driver.FrameRateRange)
}

func setPreferredFrameRate(p Platform, rate driver.FrameRateRange) {
	if setter, ok := p.(frameRateSetter); ok {
		setter.SetPreferredFrameRate(rate)
	}
}

// commitLifecycle is an optional Platform interface for backends that bound
// per-commit work (such as Android's per-commit text RPC time budget).
type commitLifecycle interface {
	BeginCommit()
	EndCommit()
}

func unwrapCommitLifecycle(p Platform) commitLifecycle {
	for {
		if lc, ok := p.(commitLifecycle); ok {
			return lc
		}
		if u, ok := p.(driver.PlatformUnwrapper); ok {
			if inner, ok := u.UnwrapPlatform().(Platform); ok {
				p = inner
				continue
			}
		}
		return nil
	}
}

// observed is a platform whose batches a test host sees first. With a
// clipboard of the test's, the app's clipboard items go to it instead:
// reads are answered there, and the platform never sees them.
type observed struct {
	Platform
	surface   uint32
	observe   func(uint32, *driver.MountBatch)
	diskSpace *driver.DiskSpaceResult
	clipboard *driver.MemoryClipboard
	takePhoto func(driver.PickRequest, func(*driver.PickedFile, error))
	scanCode  func(driver.ScanRequest, func(*driver.ScannedCode, error))
	answer    func(uint32, *driver.MountItem, func(driver.Event)) bool
	dispatch  func(driver.Event)
}

// UnwrapPlatform implements driver.PlatformUnwrapper so core can reach the underlying backend's optional feature enablers without observed naming them.
func (o observed) UnwrapPlatform() any { return o.Platform }

// platform is what the engine runs on in o's place: o itself, or, over a platform that registers fonts, o with its RegisterFont, which embedding the Platform interface does not promote (#313).
func (o observed) platform() Platform {
	if _, ok := o.Platform.(driver.FontRegistrar); ok {
		return observedFonts{o}
	}
	return o
}

// observedFonts is an observed platform that registers fonts.
type observedFonts struct{ observed }

var _ driver.FontRegistrar = observedFonts{}

func (o observedFonts) RegisterFont(data []byte) error {
	return o.Platform.(driver.FontRegistrar).RegisterFont(data)
}

func (o observed) SetPreferredFrameRate(rate driver.FrameRateRange) {
	setPreferredFrameRate(o.Platform, rate)
}

// platformGeometrySource unwraps test observers without advertising a native capability that the wrapped platform does not implement.
func platformGeometrySource(p Platform) driver.GeometrySource {
	for {
		switch v := p.(type) {
		case observed:
			p = v.Platform
		case observedFonts:
			p = v.Platform
		default:
			source, _ := p.(driver.GeometrySource)
			return source
		}
	}
}

func (o observed) filterBatch(b *driver.MountBatch) *driver.MountBatch {
	// The test takes what it answers before it sees the batch, which it answers as it applies it.
	var answered []int
	if o.answer != nil {
		for i := range b.Items {
			if answerable(b.Items[i].Kind) && o.answer(o.surface, &b.Items[i], o.dispatch) {
				answered = append(answered, i)
			}
		}
	}
	o.observe(o.surface, b)
	if o.clipboard != nil || o.takePhoto != nil || o.scanCode != nil || o.diskSpace != nil || answered != nil {
		var kept []driver.MountItem
		for i := range b.Items {
			if slices.Contains(answered, i) {
				continue
			}
			if o.takePhoto != nil && b.Items[i].Kind == driver.ItemTakePhoto && b.Items[i].Pick() != nil {
				item := b.Items[i]
				o.takePhoto(*item.Pick(), func(photo *driver.PickedFile, err error) {
					ev := driver.Event{Kind: driver.EventPick, Count: item.Count}
					switch {
					case err != nil:
						ev.Text = err.Error()
					case photo != nil:
						ev.Data = []driver.PickedFile{*photo}
					}
					o.dispatch(ev)
				})
				continue
			}
			if it := b.Items[i]; it.Kind == driver.ItemScanCode && o.scanCode != nil {
				o.answerScan(it)
				continue
			}
			if it := b.Items[i]; it.Kind == driver.ItemDiskSpace && o.diskSpace != nil {
				o.dispatch(driver.DiskSpaceEvent(it.Count, o.diskSpace.Space, o.diskSpace.Err))
				continue
			}
			if o.clipboard == nil {
				kept = append(kept, b.Items[i])
				continue
			}
			ev, answer, taken := o.clipboard.Take(&b.Items[i])
			switch {
			case answer:
				o.dispatch(ev)
			case !taken:
				kept = append(kept, b.Items[i])
			}
		}
		if len(kept) != len(b.Items) {
			// The test reads the batch it observed: the platform gets a
			// copy.
			c := *b
			c.Items = kept
			b = &c
		}
	}
	return b
}

func (o observed) Mount(b *driver.MountBatch) {
	o.Platform.Mount(o.filterBatch(b))
}

func (o observed) mountCommit(seq uint64, b *driver.MountBatch) error {
	return mountPlatform(o.Platform, seq, o.filterBatch(b))
}

func unwrapPlatform(p Platform) Platform {
	for {
		switch v := p.(type) {
		case observed:
			p = v.Platform
		case observedFonts:
			p = v.Platform
		default:
			return p
		}
	}
}

func isSharedMounter(p Platform) bool {
	_, ok := unwrapPlatform(p).(SharedMounter)
	return ok
}

func mountPlatform(p Platform, seq uint64, b *driver.MountBatch) error {
	switch v := p.(type) {
	case observed:
		return v.mountCommit(seq, b)
	case observedFonts:
		return v.mountCommit(seq, b)
	}
	if sfm, ok := p.(SequencedFallibleMounter); ok {
		return sfm.MountCommitErr(seq, b)
	}
	if sm, ok := p.(SequencedMounter); ok {
		sm.MountCommit(seq, b)
		return nil
	}
	if fm, ok := p.(FallibleMounter); ok {
		return fm.MountErr(b)
	}
	p.Mount(b)
	return nil
}

// answerable reports whether a test host may answer an item of kind in the platform's place (Options.Answer): a permission request or a notification to show.
func answerable(kind driver.ItemKind) bool {
	return kind == driver.ItemPermission || kind == driver.ItemNotificationPermission || kind == driver.ItemShowNotification
}

// answerScan answers it, a code to scan, from o's scanCode instead of the platform's camera.
func (o observed) answerScan(it driver.MountItem) {
	o.scanCode(*it.Scan(), func(code *driver.ScannedCode, err error) {
		ev := driver.Event{Kind: driver.EventPick, Count: it.Count}
		switch {
		case err != nil:
			ev.Text = err.Error()
		case code != nil:
			ev.Data = code
		}
		o.dispatch(ev)
	})
}

// App builds the root's content once.
type App = func(cx *core.Scope) core.Node

// Options configure an engine.
type Options struct {
	// CheckCommits enables full-layout diagnostics for this engine only. In a test or development build it also checks that only the engine's goroutine touches its graph, and it re-panics an internal fault after the fault's cleanup, so a test fails rather than only reporting it.
	CheckCommits bool
	// Size is the surface's size at start.
	Size driver.Size
	// Geometry is the fold geometry measured at Size, which the first commit is laid out with (Engine.Resize); the zero Geometry is a surface without a fold.
	Geometry driver.Geometry
	// Environment is what the platform knows at start.
	Environment driver.Environment
	// NetworkWatcher reads and follows the system route on the app's first network read.
	NetworkWatcher driver.NetworkWatcher
	// EnvProbe resolves deferred environment groups (driver.EnvLazy) on first read.
	EnvProbe driver.EnvProbe
	// Updater is known before the app runs, without a network request.
	Updater driver.UpdaterState
	// Clock runs the app's timers; the system's when nil.
	Clock core.Clock
	// TransitionEnds is a test host's (testhost.Options.TransitionEnds): it takes, as the app starts, whether a view of any of its surfaces waits for its style transition to end.
	TransitionEnds func(pending func() bool)
	// StepFrame is a test host's (testhost.Options.StepFrame): it takes, as the app starts, a function that deterministically steps one display frame on the engine's clock.
	StepFrame func(step func() bool)
	// TestCleanup registers teardown of the graph without running quit handlers.
	TestCleanup func(func())
	// TestTempDir is the per-app temporary directory created for a test engine,
	// removed after the engine has shut down so shutdown cleanups never race removal.
	TestTempDir string
	// Storage keeps the app's entries; in memory for the engine's life
	// when nil. Platforms pass OpenFileStorage in the data directory.
	Storage *core.Store
	// Secrets is the platform's secure store (core.Scope.Secrets); nil where it has none.
	Secrets driver.SecretStore
	// ReadAsset supplies core's bundled file reader.
	ReadAsset func(context.Context, string) ([]byte, error)
	// DataDir, CacheDir and LogsDir are the app's directories, made when the engine starts; "" where the target has none.
	DataDir, CacheDir, LogsDir string
	// UserDir answers core.Scope.UserDir; nil where the target has no folders of the user's. Desktops pass SystemUserDir.
	UserDir func(core.StandardDir) string
	// Appearance is the appearance the app starts in, forced as
	// Scope.SetAppearance forces it; the system's by default.
	Appearance driver.Appearance
	// AuthoredFontSizes uses the app's own font sizes as the baseline instead of scaling text by Environment.TypeScale (core.RootOptions.AuthoredFontSizes).
	AuthoredFontSizes bool
	// Host is what an embedding host gives the view the app runs in.
	Host HostOptions
	// Windows, set where the platform opens windows, are the main
	// window's options (core.RootOptions.Windows): the first surface is
	// the app's own, which shows no view, and the platform attaches each
	// surface the app opens.
	Windows *WindowOptions
	// PlatformMain says the platform shows the main view in a window of its
	// own, so core opens none and OpenWindow opens further windows beside it
	// (core.RootOptions.PlatformMain).
	PlatformMain bool
	// HotKeys, set where the platform registers global shortcuts but opens no windows, has the first surface take the app's global shortcuts (core.RootOptions.HotKeys).
	HotKeys bool
	// Tray is set where the platform supports app-level tray icons without
	// opening additional windows (core.RootOptions.Tray).
	Tray bool
	// Perf collects this app's commit timings; nil measures nothing.
	Perf *PerfMonitor
	// Thread runs first on the OS thread the engine keeps, before the
	// app. The engine turns input into frames, as latency-critical as the
	// main thread: a platform whose scheduler would put it on slower
	// cores raises its priority here.
	Thread func()
	// Observe sees each batch of every surface before the platform does, Event each event the platform reports, and FrameRate each preferred frame rate change, with the surface's number (0 for the first), as a test host follows the app; Pin turns each environment the platform reports into the app's. None may block.
	Observe   func(surface uint32, b *driver.MountBatch)
	Event     func(surface uint32, ev driver.Event)
	FrameRate func(surface uint32, rate core.FrameRateRange)
	Pin       func(driver.Environment) driver.Environment
	// Clipboard, with Observe, is the clipboard of a test's own, which
	// the app's clipboard commands use instead of the platform's.
	Clipboard *driver.MemoryClipboard
	// DiskSpace, with Observe, answers capacity requests with the test's readings.
	DiskSpace *driver.DiskSpaceResult
	// TakePhoto, with Observe, answers camera requests in a test instead of handing them to the platform.
	TakePhoto func(driver.PickRequest, func(*driver.PickedFile, error))
	// ScanCode, with Observe, answers code scans in a test instead of handing them to the platform.
	ScanCode func(driver.ScanRequest, func(*driver.ScannedCode, error))
	// Answer, with Observe, takes the permission requests and notifications a test answers instead of the platform (testhost.Options.Answer).
	Answer func(surface uint32, it *driver.MountItem, dispatch func(driver.Event)) bool
	// LogPerf logs Perf's readings once a second while the engine runs.
	LogPerf bool
	// Queue configures message queue batching and backpressure observability.
	Queue QueueOptions
}

// Host, Tokens and WindowOptions are core's, for backends.
type (
	WindowOptions = core.WindowOptions
	Host          = core.Host
	HostCall      = core.HostCall
	Tokens        = core.Tokens
)

// NewHost returns a new channel to an embedding host (core.NewHost).
func NewHost() *Host { return core.NewHost() }

// HostOptions are what an embedding host gives a view's engine.
type HostOptions struct {
	// Channel is the channel between the host and the app
	// (core.RootOptions.Host).
	Channel *Host
	// Settings are the host's settings of the view.
	Settings *HostSettings
	// OnError hears each failure the app does not catch, after the log,
	// on the engine goroutine; it must not block.
	OnError func(error)
	// DataDir is the app's data directory, its storage's, instead of the system's for the app's ID; its logs directory goes in DataDir/logs.
	DataDir string
}

// HostSettings are an embedding host's settings of one view: kept until
// the view's engine starts, which has them from its first frame, and sent
// to it after. Only the platform's main thread uses them.
type HostSettings struct {
	Environment HostEnvironment
	Tokens      Tokens
	engine      *Engine
}

// SetEnvironment sets what the host sets over the platform's environment.
func (h *HostSettings) SetEnvironment(env HostEnvironment) {
	h.Environment = env
	if h.engine != nil {
		h.engine.SetHostEnvironment(env)
	}
}

// SetTokens sets the values the host themes the app with.
func (h *HostSettings) SetTokens(t Tokens) {
	h.Tokens = t
	if h.engine != nil {
		h.engine.SetTokens(t)
	}
}

// HostEnvironment is what an embedding host sets over the platform's
// environment for its view; zero values follow the platform's.
type HostEnvironment struct {
	// Locale is a BCP 47 tag ("de-CH") the app formats for instead of
	// the system's language; the layout direction stays the system's.
	Locale string
	// FontScale is the text size multiplier, standing in for the
	// system's.
	FontScale float32
	// Appearance light or dark stands in for the system's; an appearance
	// the app forces still wins over it.
	Appearance driver.Appearance
}

// over returns env with what h sets.
func (h HostEnvironment) over(env driver.Environment) driver.Environment {
	if h.Locale != "" {
		env.Locale = h.Locale
	}
	if h.FontScale > 0 {
		env.FontScale = h.FontScale
	}
	switch h.Appearance {
	case driver.AppearanceLight:
		env.Dark = false
	case driver.AppearanceDark:
		env.Dark = true
	}
	return env
}

// Engine is one running app: one reactive graph, one goroutine, and a
// tree per surface. An Engine value is one surface's: Start returns the
// first's, and Attach another's, which the app opened. Its methods are
// safe to call from any goroutine and never block, so a platform's main
// thread can call them.
type Engine struct {
	*runner
	surface uint32
	// modality is the input modality last reported (InputModality).
	modality atomic.Uint32
	// frameWindow is the window state last queued (SetFrameWindow).
	// The runner's mutex protects it.
	frameWindow frameWindow
}

// runner is what an app's surfaces share.
type runner struct {
	mu                sync.Mutex
	event             func(uint32, driver.Event)
	pin               func(driver.Environment) driver.Environment
	authoredFontSizes bool
	manualClock       bool
	raw               driver.Environment // the first surface's last, before pinning
	host              HostEnvironment
	messageQueue
	stopped bool // protected by mu; stopped engines reject new messages
	wake    chan struct{}
	done    chan struct{}
	exited  chan struct{}
	// quitted is closed once the OnQuit handlers returned.
	quitted chan struct{}
	once    sync.Once
	// shutdown is set before done closes.
	shutdown shutdownMode
	// tree is the first surface's graph, which only the engine's goroutine reads: Language posts a function there.
	tree *core.Tree
	// graph numbers the engine's reactive graph within the process while devtools.Enabled (core.Tree.Graph), 0 otherwise.
	graph atomic.Int64
	// commits tracks per-surface commit, native-apply, and presentation sequence numbers.
	commits commitTracker
}

type shutdownMode uint8

const (
	shutdownNormal shutdownMode = iota
	shutdownForced
	shutdownHidden
	shutdownTest
)

type message struct {
	// surface identifies the surface a frame, environment, resize, or
	// event came from.
	surface uint32
	frame   bool
	// frameAt is the display's time for the frame, zero where the platform gave none.
	frameAt     time.Time
	frameWindow frameWindow
	event       driver.Event
	resize      *driver.Size
	// geometry is the fold geometry measured at resize, which travels with it.
	geometry driver.Geometry
	// resized are closed once the commit after the resize is mounted.
	resized []chan struct{}
	// synced is closed once this pass's commits have been mounted.
	synced chan struct{}
	// stepFrame runs one deterministic display frame on the engine's clock and
	// reports whether a frame was pending once this pass's commits have mounted.
	stepFrame *stepFrameRequest
	env       *driver.Environment
	at        *driver.Event // a press to hit test
	keyDown   *keyDownRequest
	tokens    *core.Tokens
	fn        func()
	fonts     bool
	// attach is the platform of an opened surface; detach ends it.
	attach Platform
	detach bool
	// remount runs just before this surface's next complete native tree.
	remount func()
	// surfaceErr reports a localized platform error on surface (ReportSurfaceError).
	surfaceErr error
	// hidden is closed once the OnQuit handlers ran for a hidden app.
	hidden chan struct{}
	// enqueuedAt records when this message entered the queue, for wait-time metrics.
	enqueuedAt time.Time
}

// isFence reports whether m carries a synchronization or resize waiter fence
// that should commit promptly without being delayed behind later queued work.
func (m message) isFence() bool {
	return m.synced != nil || m.stepFrame != nil || len(m.resized) > 0
}

const (
	keyDownPending uint32 = iota
	keyDownRunning
	keyDownCancelled
	keyDownAborted
)

// keyDownRequest is a key down a platform waits on (DispatchKeyDown /
// DispatchKeyDownContext): done hears once whether the view consumed it, false
// when the engine ends first. state coordinates atomic cancellation so a
// timed-out key down is never executed later.
type keyDownRequest struct {
	event      driver.Event
	done       chan bool
	enqueuedAt time.Time
	state      atomic.Uint32
}

// stepFrameRequest is a deterministic display frame step (StepFrame): done hears
// once whether a pending frame ran after the pass's commits have mounted, or
// false if the engine exited first.
type stepFrameRequest struct {
	done chan bool
	ran  bool
}

// Trace, when set, hears each commit's batch, before the platform, and
// how long the commit took, on the engine goroutine of every engine the
// process starts from then on; it must not block. nsgo dev -trace's
// builds set it, as their dev client starts.
var Trace func(b *driver.MountBatch, took time.Duration)

// Start runs app on a new goroutine, its first surface on p.
func Start(p Platform, app App, opts Options) *Engine {
	e := &Engine{runner: &runner{
		wake:              make(chan struct{}, 1),
		done:              make(chan struct{}),
		exited:            make(chan struct{}),
		quitted:           make(chan struct{}),
		event:             opts.Event,
		pin:               opts.Pin,
		authoredFontSizes: opts.AuthoredFontSizes,
		manualClock:       opts.Clock != nil,
		maxBatchMessages:  opts.Queue.MaxBatchMessages,
		maxBatchDuration:  opts.Queue.MaxBatchDuration,
		softLimit:         opts.Queue.SoftLimit,
		onBackpressure:    opts.Queue.OnBackpressure,
	}}
	var tokens Tokens
	if hs := opts.Host.Settings; hs != nil {
		e.host, tokens = hs.Environment, hs.Tokens
		hs.engine = e
	}
	if dir := opts.Host.DataDir; dir != "" && opts.Observe == nil {
		opts.DataDir = dir
		opts.LogsDir = filepath.Join(dir, "logs")
		opts.Storage = OpenFileStorage(dir)
	}
	e.raw = opts.Environment
	opts.Environment = e.effective(opts.Environment)
	if observe := opts.Observe; driver.DevToolsAvailable && observe != nil {
		p = observed{Platform: p, surface: 0, observe: observe, clipboard: opts.Clipboard, takePhoto: opts.TakePhoto, scanCode: opts.ScanCode, diskSpace: opts.DiskSpace, answer: opts.Answer, dispatch: e.Dispatch}.platform()
	}
	if binder, ok := unwrapPlatform(p).(EngineBinder); ok {
		binder.BindEngine(e)
	}
	go e.run(p, app, opts, tokens)
	if opts.LogPerf && opts.Perf != nil {
		go e.logPerf(opts.Perf)
	}
	if opts.TestCleanup != nil {
		opts.TestCleanup(func() { e.close(shutdownTest) })
	}
	return e
}

// logPerf logs m's readings once a second until the engine closes.
func (e *Engine) logPerf(m *PerfMonitor) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-e.done:
			return
		case <-tick.C:
			logging.Infof("nsgo: perf %v", m.Snapshot())
		}
	}
}

// Attach attaches platform p to the surface the app opened as id
// (driver.ItemOpenSurface) and returns the surface's Engine, which p
// reports to as the first surface's platform does: its size and
// environment first. Closing it detaches p.
func (e *Engine) Attach(id uint32, p Platform) *Engine {
	sub := &Engine{runner: e.runner, surface: id}
	if binder, ok := unwrapPlatform(p).(EngineBinder); ok {
		binder.BindEngine(sub)
	}
	e.push(message{surface: id, attach: p})
	return sub
}

// surface is an attached surface: its tree and platform.
type surface struct {
	id          uint32
	frameWindow frameWindow
	lastFocused uint64
	tree        *core.Tree
	p           Platform
	commit      func() *driver.MountBatch
	remount     []func()
}

// destroyed is the batch that tells an opened surface's platform that its
// tree is gone.
func destroyed() *driver.MountBatch {
	return &driver.MountBatch{Items: []driver.MountItem{{Kind: driver.ItemWindow,
		Payload: &driver.WindowCommand{Action: driver.WindowDestroy}}}}
}

func (e *Engine) run(p Platform, app App, opts Options, tokens Tokens) {
	// Establish the boundary before thread setup and the initial mount too.
	surfaces := map[uint32]*surface{0: {p: p}}
	var root *core.Scope
	var pending []chan struct{}
	var pendingFrames []*stepFrameRequest
	var taken []message
	var carry []message
	report := func(err error) {
		logging.Errorf("nsgo: the app failed: %v", err)
		if opts.Host.OnError != nil {
			opts.Host.OnError(err)
		}
	}
	// Always close e.exited and wake commit waiters, even if opts.CheckCommits
	// re-panics during fault handling below. Remove TestTempDir only after the
	// graph has disposed or aborted so shutdown writes never race removal.
	defer func() {
		e.commits.closeAll()
		if opts.TestTempDir != "" {
			_ = os.RemoveAll(opts.TestTempDir)
		}
		close(e.exited)
	}()
	defer func() {
		fault := recover()
		var err error
		if fault != nil {
			err = &core.PanicError{Value: fault, Stack: debug.Stack()}
		}
		// Stop accepting work before cleanup callbacks can post any more.
		e.stop()
		for _, done := range pending {
			close(done)
		}
		for _, req := range pendingFrames {
			req.done <- false
		}
		for _, m := range taken {
			discardMessage(m)
		}
		for _, m := range carry {
			discardMessage(m)
		}
		if fault != nil {
			if root != nil {
				faultCleanup(root.Abort)
			}
			for _, s := range surfaces {
				faultCleanup(func() { s.p.Mount(destroyed()) })
			}
			faultCleanup(func() { report(err) })
		}
		if fault != nil && opts.CheckCommits {
			panic(fault)
		}
	}()
	// Text engines such as Android's need the same OS thread each call.
	runtime.LockOSThread()
	if opts.Thread != nil {
		opts.Thread()
	}
	for _, dir := range []string{opts.DataDir, opts.CacheDir, opts.LogsDir} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			logging.Errorf("nsgo: the app's directory could not be made: %v", err)
		}
	}
	if opts.DataDir != "" && opts.Observe == nil {
		driver.SetRecordingsDir(filepath.Join(opts.DataDir, "recordings"))
	}
	// frames routes the app tree's frames to a window that can supply them. Every other surface asks its own platform, at its own cadence.
	// When an explicit Clock is supplied (deterministic test mode), OS display-link requests are suppressed and StepFrame drives frames on the clock.
	var frames frameRequests
	isolateSurface := func(s *surface, op string, err error, stack []byte) {
		if s == nil || s.id == 0 {
			panic(err)
		}
		sf, ok := errors.AsType[*SurfaceFault](err)
		if !ok {
			sf = &SurfaceFault{Surface: s.id, Op: op, Err: err, Stack: stack}
		} else {
			copied := *sf
			if copied.Surface == 0 {
				copied.Surface = s.id
			}
			if copied.Op == "" {
				copied.Op = op
			}
			if len(copied.Stack) == 0 {
				copied.Stack = stack
			}
			sf = &copied
		}
		delete(surfaces, s.id)
		if frames.driver == s {
			frames.driver = nil
		}
		e.commits.closeSurface(s.id)
		if s.tree != nil {
			faultCleanup(s.tree.Remount)
		}
		faultCleanup(func() { s.p.Mount(destroyed()) })
		faultCleanup(func() { report(sf) })
	}
	runSurfaceOp := func(s *surface, op string, fn func() error) (isolated bool) {
		if s == nil || s.id == 0 {
			if err := fn(); err != nil {
				panic(err)
			}
			return false
		}
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			if ClassifyFault(s.id, r) != FaultDomainSurface {
				panic(r)
			}
			var err error
			if eVal, ok := r.(error); ok {
				err = eVal
			} else {
				err = &core.PanicError{Value: r, Stack: debug.Stack()}
			}
			isolateSurface(s, op, err, debug.Stack())
			isolated = true
		}()
		if err := fn(); err != nil {
			if ClassifyFault(s.id, err) != FaultDomainSurface {
				panic(err)
			}
			isolateSurface(s, op, err, nil)
			return true
		}
		return false
	}
	requestFrames := func() {
		if opts.Clock != nil {
			return
		}
		for {
			best := frames.pick(surfaces)
			if best == nil || frames.driver == best {
				return
			}
			frames.driver = best
			if !runSurfaceOp(best, "request_frame", func() error {
				best.p.RequestFrame()
				return nil
			}) {
				return
			}
		}
	}
	requestFrame := func(id uint32) {
		if id == 0 {
			frames.wanted = true
			return
		}
		if opts.Clock != nil {
			return
		}
		if s := surfaces[id]; s != nil {
			runSurfaceOp(s, "request_frame", func() error {
				s.p.RequestFrame()
				return nil
			})
		}
	}
	root = core.NewRoot(core.RootOptions{
		CheckCommits: opts.CheckCommits,
		Post:         func(fn func()) { e.push(message{fn: fn}) },
		Clock:        opts.Clock,
		Report:       report,
		// The platform owns the display frame: the engine only asks.
		RequestSurfaceFrame: requestFrame,
		SetFrameRate: func(id uint32, rate core.FrameRateRange) {
			if opts.FrameRate != nil {
				opts.FrameRate(id, rate)
			}
			if s := surfaces[id]; s != nil {
				runSurfaceOp(s, "set_frame_rate", func() error {
					setPreferredFrameRate(s.p, driver.FrameRateRange(rate))
					return nil
				})
			}
		},
		Storage:           opts.Storage,
		Secrets:           opts.Secrets,
		ReadAsset:         opts.ReadAsset,
		DataDir:           opts.DataDir,
		CacheDir:          opts.CacheDir,
		LogsDir:           opts.LogsDir,
		UserDir:           opts.UserDir,
		Host:              opts.Host.Channel,
		Windows:           opts.Windows,
		PlatformMain:      opts.PlatformMain,
		HotKeys:           opts.HotKeys,
		Tray:              opts.Tray,
		AuthoredFontSizes: opts.AuthoredFontSizes,
		Updater: core.UpdaterState{Managed: core.UpdaterManaged(opts.Updater.Managed), Store: opts.Updater.Store,
			NativePreferences: opts.Updater.NativePreferences, AutomaticChecks: opts.Updater.AutomaticChecks,
			AutomaticDownloads: opts.Updater.AutomaticDownloads, Channel: opts.Updater.Channel, Available: opts.Updater.Available, Notes: opts.Updater.Notes,
			LastCheck: opts.Updater.LastCheck, CheckInterval: opts.Updater.CheckInterval},
		NetworkWatcher: opts.NetworkWatcher,
		EnvProbe:       e.wrapEnvProbe(opts.EnvProbe),
	})
	tree := core.NewTree(root, p)
	e.tree = tree
	e.graph.Store(int64(tree.Graph()))
	tree.Resize(opts.Size, opts.Geometry)
	tree.SetEnvironment(opts.Environment)
	tree.SetAppearance(opts.Appearance)
	tree.SetTokens(tokens)
	if opts.TransitionEnds != nil {
		opts.TransitionEnds(func() bool { return e.transitionsEnding(tree) })
	}
	if opts.StepFrame != nil {
		opts.StepFrame(e.StepFrame)
	}
	perf, trace := opts.Perf, Trace
	// attach makes t's surface p's. A test host's observer may keep a
	// batch past the next commit.
	attach := func(t *core.Tree, p Platform) *surface {
		s := &surface{id: t.ID(), tree: t, p: p, commit: t.Commit}
		t.SetPlatform(p)
		if driver.DevToolsAvailable {
			if source := platformGeometrySource(p); source != nil {
				t.SetDevGeometrySource(source.ObserveGeometry)
			}
		}
		if _, ok := p.(SharedMounter); ok && opts.Observe == nil {
			s.commit = t.CommitShared
		}
		if opts.Observe != nil {
			// A test's steps reach every view, as NSH's test drivers.
			t.SetViewPacing(false)
		}
		surfaces[t.ID()] = s
		e.commits.openSurface(t.ID(), platformBarrierCapabilities(p))
		if rate := t.PreferredFrameRate(); rate != (core.FrameRateRange{}) {
			runSurfaceOp(s, "set_frame_rate", func() error {
				setPreferredFrameRate(p, driver.FrameRateRange(rate))
				return nil
			})
		}
		return s
	}
	attach(tree, p)
	mount := func(s *surface, b *driver.MountBatch) error {
		if opts.CheckCommits {
			validateMountBatch(b)
		}
		before := s.remount
		s.remount = nil
		for _, reset := range before {
			reset()
		}
		seq := e.commits.recordCommit(s.id)
		if err := mountPlatform(s.p, seq, b); err != nil {
			if s.id != 0 {
				if _, ok := errors.AsType[RecoverableSurfaceError](err); !ok {
					return &SurfaceFault{Surface: s.id, Op: "mount", Err: err}
				}
			}
			return err
		}
		if isSharedMounter(s.p) {
			e.commits.markApplied(s.id, seq)
		}
		return nil
	}
	// commitOne applies what changed in s and records what it cost when a
	// monitor measures or a trace hears; start is when the wake-up that
	// led here began.
	commitOne := func(s *surface, start time.Time) bool {
		var committed bool
		runSurfaceOp(s, "commit", func() error {
			if lc := unwrapCommitLifecycle(s.p); lc != nil {
				lc.BeginCommit()
				defer lc.EndCommit()
			}
			if perf == nil && trace == nil {
				if b := s.commit(); b != nil {
					if err := mount(s, b); err != nil {
						return err
					}
					committed = true
				}
				return nil
			}
			coreStart := time.Now()
			b := s.commit()
			coreDur := time.Since(coreStart)
			if b != nil && trace != nil {
				if b.Causes != nil && !start.IsZero() {
					// The app's code ran from the wake-up to the commit.
					b.Causes.App = max(coreStart.Sub(start), 0)
				}
				trace(b, coreDur)
			}
			if perf == nil {
				if b != nil {
					if err := mount(s, b); err != nil {
						return err
					}
					committed = true
				}
				return nil
			}
			if b != nil {
				app := max(time.Since(start)-coreDur, 0)
				b.Sent = time.Now()
				perf.RecordCommit(CommitTiming{App: app, Core: coreDur, Items: len(b.Items)})
				if err := mount(s, b); err != nil {
					return err
				}
				committed = true
			}
			return nil
		})
		return committed
	}
	// commit commits every attached surface, the first first, and ends
	// the opened ones that closed.
	commit := func(start time.Time) bool {
		committed := commitOne(surfaces[0], start)
		for _, t := range slices.Clone(tree.Surfaces()) {
			s := surfaces[t.ID()]
			switch {
			case t.Closed():
				t.Forget()
				if s != nil {
					delete(surfaces, t.ID())
					if frames.driver == s {
						frames.driver = nil
					}
					e.commits.closeSurface(t.ID())
					faultCleanup(func() { s.p.Mount(destroyed()) })
				}
			case s != nil:
				if commitOne(s, start) {
					committed = true
				}
			}
		}
		if perf != nil {
			perf.RecordBusy(time.Since(start))
		}
		return committed
	}
	shutdown := func() {
		switch e.shutdown {
		case shutdownForced:
			tree.Dispatch(driver.Event{Kind: driver.EventQuitRequest, Forced: true})
			root.Quitting()
			close(e.quitted)
		case shutdownNormal:
			root.Quitting()
			close(e.quitted)
		case shutdownHidden:
			close(e.quitted)
		}
		root.Dispose()
	}
	// start is when a wake-up began, for the app's time before its commit: measured while a monitor or a trace hears it.
	var start time.Time
	if perf != nil || trace != nil {
		start = time.Now()
	}
	tree.Mount(app)
	initCommitStart := time.Now()
	if commit(start) {
		e.recordCommit(time.Since(initCommitStart))
	}
	requestFrames()
	var scratch []message
	var queueMore bool
	for {
		select {
		case <-e.done:
			shutdown()
			return
		default:
		}
		if len(carry) > 0 {
			taken = carry
			carry = nil
			e.setCarryDepth(0)
		} else {
			select {
			case <-e.wake:
			case <-e.done:
				shutdown()
				return
			}
			// A push between a wake and the take that drained its message
			// leaves a second wake and nothing to do: no pass for it.
			taken, queueMore = e.takeBatch(scratch)
			if len(taken) == 0 {
				scratch = taken[:0]
				continue
			}
		}
		passStart := time.Now()
		if perf != nil || trace != nil {
			start = passStart
		}
		executed := 0
		timeBudget := e.maxBatchDuration
		timeSplit := false
		// Keep every executed resize and sync wait until this pass commits, including resizes for a surface that closed or has not attached yet. A fault closes them too.
		for i := 0; i < len(taken); i++ {
			if i > 0 && timeBudget > 0 && time.Since(passStart) >= timeBudget {
				carry = append(carry[:0], taken[i:]...)
				clear(taken[i:])
				taken = taken[:i]
				timeSplit = true
				break
			}
			m := taken[i]
			if len(m.resized) > 0 {
				pending = append(pending, m.resized...)
				taken[i].resized = nil
			}
			if m.synced != nil {
				pending = append(pending, m.synced)
				taken[i].synced = nil
			}
			executed++
			switch {
			case m.synced != nil:
				continue
			case m.stepFrame != nil:
				req := m.stepFrame
				taken[i].stepFrame = nil
				pendingFrame := tree.FramePending()
				if !pendingFrame {
					for _, t := range tree.Surfaces() {
						if !t.Closed() && t.FramePending() {
							pendingFrame = true
							break
						}
					}
				}
				if pendingFrame {
					frames.wanted, frames.driver = false, nil
					root.RunFrame()
					req.ran = true
				}
				pendingFrames = append(pendingFrames, req)
				continue
			case m.frame:
				// A display's time is on the system clock's base, which an app's own clock does not share.
				at := m.frameAt
				if opts.Clock != nil {
					at = time.Time{}
				}
				if s := surfaces[m.surface]; s != nil && m.surface != 0 {
					s.tree.RunFrameAt(at)
				}
				if frames.receive(m.surface, surfaces) {
					tree.RunFrameAt(at)
				}
				continue
			case m.fn != nil:
				m.fn()
				continue
			case m.hidden != nil:
				root.Hiding()
				close(m.hidden)
				taken[i].hidden = nil
				continue
			case m.tokens != nil:
				tree.SetTokens(*m.tokens)
				continue
			case m.fonts:
				tree.FontsChanged()
				for _, t := range tree.Surfaces() {
					t.FontsChanged()
				}
				continue
			case m.attach != nil:
				surfaceIndex := slices.IndexFunc(tree.Surfaces(), func(t *core.Tree) bool { return t.ID() == m.surface })
				if surfaceIndex < 0 || tree.Surfaces()[surfaceIndex].Closed() {
					// It closed before its platform attached it.
					m.attach.Mount(destroyed())
					taken[i].attach = nil
					continue
				}
				opened := m.attach
				if driver.DevToolsAvailable && opts.Observe != nil {
					// A test host follows the windows the app opens too, and their clipboard commands use the test's clipboard.
					opened = observed{Platform: opened, surface: m.surface, observe: opts.Observe, clipboard: opts.Clipboard, takePhoto: opts.TakePhoto, scanCode: opts.ScanCode, diskSpace: opts.DiskSpace, answer: opts.Answer, dispatch: (&Engine{runner: e.runner, surface: m.surface}).Dispatch}.platform()
				}
				attached := attach(tree.Surfaces()[surfaceIndex], opened)
				taken[i].attach = nil
				if opts.Clock == nil && surfaces[m.surface] == attached && attached.tree.FramePending() {
					runSurfaceOp(attached, "request_frame", func() error {
						attached.p.RequestFrame()
						return nil
					})
				}
				continue
			}
			s := surfaces[m.surface]
			if s == nil {
				if m.keyDown != nil {
					req := m.keyDown
					taken[i].keyDown = nil
					if req.state.CompareAndSwap(keyDownPending, keyDownRunning) {
						e.recordKeyDownWait(time.Since(req.enqueuedAt))
						req.done <- false
					}
				}
				continue
			}
			t := s.tree
			switch {
			case m.remount != nil:
				t.Remount()
				s.remount = append(s.remount, m.remount)
			case m.surfaceErr != nil:
				err := m.surfaceErr
				if s.id == 0 {
					panic(err)
				}
				if rec, ok := errors.AsType[RecoverableSurfaceError](err); ok && !rec.RecoverableSurface() {
					panic(err)
				}
				isolateSurface(s, "surface_error", err, nil)
			case m.detach:
				if m.surface != 0 {
					delete(surfaces, m.surface)
					if frames.driver == s {
						frames.driver = nil
					}
					e.commits.closeSurface(m.surface)
				}
			case m.frameWindow != frameWindowUnknown:
				frames.updateWindow(s, m.frameWindow)
			case m.resize != nil:
				// One batch, so no effect sees the new size with the old environment it came with.
				root.Batch(func() {
					t.Resize(*m.resize, m.geometry)
					if m.env != nil {
						t.SetEnvironment(*m.env)
					}
				})
			case m.env != nil:
				t.SetEnvironment(*m.env)
			case m.at != nil:
				t.PressAt(*m.at)
			case m.keyDown != nil:
				req := m.keyDown
				if !req.state.CompareAndSwap(keyDownPending, keyDownRunning) {
					taken[i].keyDown = nil
					continue
				}
				// The platform waits for the answer, not for the commit.
				consumed := t.KeyDown(req.event)
				taken[i].keyDown = nil
				e.recordKeyDownWait(time.Since(req.enqueuedAt))
				req.done <- consumed
			default:
				t.Dispatch(m.event)
			}
		}
		commitStart := time.Now()
		committed := commit(start)
		commitDur := time.Since(commitStart)
		requestFrames()
		for _, done := range pending {
			close(done)
		}
		pending = pending[:0]
		for _, req := range pendingFrames {
			req.done <- req.ran
		}
		pendingFrames = pendingFrames[:0]
		clear(taken)
		scratch = taken[:0]
		taken = nil
		e.recordPass(executed, committed, commitDur, len(carry), timeSplit)
		if len(carry) == 0 && queueMore {
			queueMore = false
			select {
			case e.wake <- struct{}{}:
			default:
			}
		}
	}
}

// faultCleanup lets a broken cleanup or platform fail without preventing the remaining surfaces from being destroyed or masking the original fault.
func faultCleanup(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			logging.Errorf("nsgo: fault cleanup failed: %v\n%s", r, debug.Stack())
		}
	}()
	fn()
}

func discardMessage(m message) {
	for _, done := range m.resized {
		close(done)
	}
	if m.synced != nil {
		close(m.synced)
	}
	if m.stepFrame != nil {
		m.stepFrame.done <- false
	}
	if m.hidden != nil {
		close(m.hidden)
	}
	if m.keyDown != nil {
		m.keyDown.state.Store(keyDownAborted)
		select {
		case m.keyDown.done <- false:
		default:
		}
	}
	if m.attach != nil {
		faultCleanup(func() { m.attach.Mount(destroyed()) })
	}
}

func (e *Engine) stop() {
	e.mu.Lock()
	e.stopped = true
	var queued []message
	if e.head < len(e.queue) {
		queued = e.queue[e.head:]
	}
	e.queue = nil
	e.head = 0
	e.fenceCount = 0
	e.carryDepth = 0
	e.backpressureActive = false
	e.coalesceIndex = nil
	e.mu.Unlock()
	e.once.Do(func() { close(e.done) })
	for _, m := range queued {
		discardMessage(m)
	}
}

// push queues m and wakes the engine, reporting whether the message was accepted.
func (e *Engine) push(m message) bool {
	if !e.enqueue(m) {
		return false
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
	return true
}

// enqueue queues m for the engine's next pass in O(1) using an indexed coalescing
// table partitioned by causal segment epochs. Within a barrier-free segment, a
// mergeable event replaces one of the same kind for the same view, a resize and
// environment for the same surface merge into one atomic batch (preserving all
// resize waiters), wheel turns with matching precision and modifiers accumulate
// deltas, and frame, token and font notifications keep only the latest update.
// Causal barriers (callbacks, sync fences, lifecycle operations, frameWindow
// changes, synchronous key downs, hit-tested presses and non-mergeable discrete
// events) advance the segment epoch so later coalesced updates never move ahead
// of them.
func (e *Engine) enqueue(m message) bool {
	class, key, barrier := classifyMessage(m)
	now := time.Now()
	if m.enqueuedAt.IsZero() {
		m.enqueuedAt = now
	}
	contended, waited := e.lockQueue()
	if contended {
		e.stats.lockContentions++
		e.stats.lockWait.record(waited)
	}
	if e.stopped {
		e.stats.dropped++
		e.mu.Unlock()
		discardMessage(m)
		return false
	}
	if m.frameWindow != frameWindowUnknown {
		if m.frameWindow == e.frameWindow {
			e.stats.enqueued++
			e.stats.coalesced++
			e.stats.recordClass(class)
			e.mu.Unlock()
			return false
		}
		e.frameWindow = m.frameWindow
	}
	e.stats.enqueued++
	e.stats.recordClass(class)

	merged := false
	if barrier {
		e.segmentEpoch++
	} else if key.kind != coalesceNone && e.coalesceIndex != nil {
		if entry, ok := e.coalesceIndex[key]; ok && entry.epoch == e.segmentEpoch && entry.seq >= e.headSeq {
			idx := e.head + int(entry.seq-e.headSeq)
			wasFence := e.queue[idx].isFence()
			mergeMessage(&e.queue[idx], m, key.kind)
			if !wasFence && e.queue[idx].isFence() {
				e.fenceCount++
			}
			e.stats.coalesced++
			merged = true
		}
	}
	if !merged {
		seq := e.headSeq + uint64(len(e.queue)-e.head)
		e.queue = append(e.queue, m)
		if m.isFence() {
			e.fenceCount++
		}
		if !barrier && key.kind != coalesceNone {
			if e.coalesceIndex == nil {
				e.coalesceIndex = make(map[coalesceKey]coalesceEntry, 16)
			}
			e.coalesceIndex[key] = coalesceEntry{seq: seq, epoch: e.segmentEpoch}
		}
	}

	depth := e.depthLocked()
	e.stats.peakDepth = max(e.stats.peakDepth, depth)
	var notify func(QueueStats)
	var snap QueueStats
	if limit := e.effectiveSoftLimit(); limit > 0 && depth >= limit && !e.backpressureActive {
		e.backpressureActive = true
		e.stats.backpressureEvents++
		if e.onBackpressure != nil {
			notify = e.onBackpressure
			snap = e.snapshotLocked()
		}
	}
	e.mu.Unlock()
	if notify != nil {
		notify(snap)
	}
	return true
}

func (e *Engine) take() []message {
	batch, _ := e.takeBatch(nil)
	return batch
}

func (e *Engine) takeBatch(dst []message) (batch []message, more bool) {
	contended, waited := e.lockQueue()
	if contended {
		e.stats.lockContentions++
		e.stats.lockWait.record(waited)
	}
	avail := len(e.queue) - e.head
	if avail == 0 {
		e.mu.Unlock()
		return dst[:0], false
	}

	limit := e.effectiveMaxBatch()
	n := avail
	hitCountBudget := false
	if limit > 0 && n > limit {
		n = limit
		hitCountBudget = true
	}

	// Stop the batch right after a Sync, StepFrame, or ResizeAndWait fence so
	// the pass commits strictly what preceded it without delaying early fences
	// behind later callbacks or unrelated work.
	hitFence := false
	if e.fenceCount > 0 {
		for i := 0; i < n; i++ {
			if e.queue[e.head+i].isFence() {
				n = i + 1
				hitFence = true
				hitCountBudget = false
				break
			}
		}
	}
	if hitFence {
		e.fenceCount--
	}

	now := time.Now()
	var maxWait time.Duration
	hasWait := false
	for i := range n {
		if ts := e.queue[e.head+i].enqueuedAt; !ts.IsZero() {
			w := max(now.Sub(ts), 0)
			if !hasWait || w > maxWait {
				maxWait = w
				hasWait = true
			}
		}
	}
	if hasWait {
		e.stats.waitTime.record(maxWait)
	}

	if n == avail && e.head == 0 {
		batch = e.queue
		if cap(dst) > maxRetainedQueueCap {
			dst = nil
		}
		e.queue = dst[:0]
		e.head = 0
		e.headSeq += uint64(n)
		e.resetIndexLocked()
	} else {
		if cap(dst) < n {
			dst = make([]message, n)
		} else {
			dst = dst[:n]
		}
		copy(dst, e.queue[e.head:e.head+n])
		clear(e.queue[e.head : e.head+n])
		batch = dst
		e.head += n
		e.headSeq += uint64(n)
		if e.head == len(e.queue) {
			if cap(e.queue) > maxRetainedQueueCap {
				e.queue = nil
			} else {
				e.queue = e.queue[:0]
			}
			e.head = 0
			e.resetIndexLocked()
		} else if e.head >= 256 && e.head >= len(e.queue)-e.head {
			rem := copy(e.queue, e.queue[e.head:])
			clear(e.queue[rem:])
			e.queue = e.queue[:rem]
			e.head = 0
		}
	}

	more = len(e.queue)-e.head > 0
	if hitCountBudget && more {
		e.stats.budgetSplits++
	}
	e.stats.peakBatchSize = max(e.stats.peakBatchSize, n)
	if limitSoft := e.effectiveSoftLimit(); limitSoft > 0 && e.depthLocked() < limitSoft {
		e.backpressureActive = false
	}
	e.mu.Unlock()
	return batch, more
}

// Dispatch reports a platform event.
func (e *Engine) Dispatch(ev driver.Event) {
	if e.event != nil {
		e.event(e.surface, ev)
	}
	e.push(message{surface: e.surface, event: ev})
}

// DispatchBeforeFrame reports a platform event from a backend whose frame
// clock will call Frame next, as the app waits for a display frame: the
// event waits for that call to wake the engine, which then handles it and
// runs the frame in one pass, with one commit, instead of two.
func (e *Engine) DispatchBeforeFrame(ev driver.Event) {
	if e.event != nil {
		e.event(e.surface, ev)
	}
	e.enqueue(message{surface: e.surface, event: ev})
}

// DispatchKeyDown reports EventKeyDown ev and waits for the engine to run the
// view's OnKeyDown, after what is queued before it, returning whether it
// consumed the key: the platform calls it on its main thread before matching
// the keymap, which a consumed key skips. It returns false once the engine has
// ended. It must not be called from the engine goroutine.
//
// Callers that require a bounded wait budget or cancellation should use
// DispatchKeyDownContext or DispatchKeyDownTimeout instead.
func (e *Engine) DispatchKeyDown(ev driver.Event) bool {
	consumed, _ := e.DispatchKeyDownContext(context.Background(), ev)
	return consumed
}

// DispatchKeyDownTimeout reports EventKeyDown ev and waits at most timeout for
// the engine's OnKeyDown answer (DispatchKeyDownContext). If timeout elapses
// before the engine begins executing ev, the queued key down is atomically
// cancelled so it will not run later. It must not be called from the engine
// goroutine.
func (e *Engine) DispatchKeyDownTimeout(ev driver.Event, timeout time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return e.DispatchKeyDownContext(ctx, ev)
}

// DispatchKeyDownContext reports EventKeyDown ev and waits for the engine's
// OnKeyDown answer until the handler finishes, ctx ends, or the engine stops.
// If ctx ends before the engine starts executing ev, the queued request is
// atomically cancelled and skipped when dequeued so a timed-out key down is
// never executed later. Returns ErrEngineStopped if the engine stopped before
// answering. It must not be called from the engine goroutine.
func (e *Engine) DispatchKeyDownContext(ctx context.Context, ev driver.Event) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		e.recordKeyDownCancelled(0, false)
		return false, err
	}
	req := e.enqueueKeyDown(ev)
	if req == nil {
		return false, ErrEngineStopped
	}
	select {
	case consumed := <-req.done:
		if req.state.Load() == keyDownAborted {
			return false, ErrEngineStopped
		}
		return consumed, nil
	case <-ctx.Done():
		if req.state.CompareAndSwap(keyDownPending, keyDownCancelled) {
			e.recordKeyDownCancelled(time.Since(req.enqueuedAt), true)
			return false, ctx.Err()
		}
		// The engine already claimed req; return the answer if ready, otherwise
		// return ctx.Err() immediately to honor the caller's wait budget.
		select {
		case consumed := <-req.done:
			if req.state.Load() == keyDownAborted {
				return false, ErrEngineStopped
			}
			return consumed, nil
		default:
			e.recordKeyDownCancelled(0, false)
			return false, ctx.Err()
		}
	case <-e.exited:
		select {
		case consumed := <-req.done:
			if req.state.Load() == keyDownAborted {
				return false, ErrEngineStopped
			}
			return consumed, nil
		default:
			return false, ErrEngineStopped
		}
	}
}

// DispatchKeyDownAsync queues a down before returning its buffered answer. A
// platform with an asynchronous transport can keep reading other messages,
// including native text replies and the matching key up, while the handler runs.
func (e *Engine) DispatchKeyDownAsync(ev driver.Event) <-chan bool {
	req := e.enqueueKeyDown(ev)
	if req == nil {
		done := make(chan bool, 1)
		done <- false
		return done
	}
	return req.done
}

func (e *Engine) enqueueKeyDown(ev driver.Event) *keyDownRequest {
	if e.event != nil {
		e.event(e.surface, ev)
	}
	now := time.Now()
	req := &keyDownRequest{event: ev, done: make(chan bool, 1), enqueuedAt: now}
	if !e.push(message{surface: e.surface, keyDown: req, enqueuedAt: now}) {
		return nil
	}
	return req
}

// InputModality reports what the user gives the surface input with
// (driver.ModalityKeyboard or ModalityPointer), as it changes: a backend
// calls it for every key and press, before the focus moves they cause.
func (e *Engine) InputModality(m uint32) {
	if e != nil && e.modality.Swap(m) != m {
		e.Dispatch(driver.Event{Kind: driver.EventInputModality, Count: m})
	}
}

// Launch is what a launch of the app on Windows or Linux asks it to open, which a second launch hands the running copy over the one-instance claim: the files (EventOpenFiles) and the links (EventOpenLinks) its command line names.
type Launch struct {
	Files []string `json:"files,omitempty"`
	Links []string `json:"links,omitempty"`
}

// Launched returns what this process's command line asks the app to open,
// after the backend has removed engine flags. A nil parseFiles uses the
// default file scan.
func Launched(parseFiles func([]string) []string) Launch {
	return parseLaunch(os.Args[1:], parseFiles, runtime.GOOS == "windows")
}

func parseLaunch(args []string, parseFiles func([]string) []string, preferLinks bool) Launch {
	launch := Launch{Links: launchLinks(args)}
	// The Windows shell inserts a link into a quoted argument. If the
	// link breaks out of the quotes, it still cannot name files to open.
	if preferLinks && len(launch.Links) > 0 {
		return launch
	}
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[:i]
	}
	if len(args) == 0 {
		return launch
	}
	if parseFiles != nil {
		launch.Files = parsedFiles(args, parseFiles)
	} else {
		launch.Files = launchFiles(args)
	}
	return launch
}

// parsedFiles runs the app's parser on a copy of args in which local file URLs, as a Linux desktop entry's %U passes them, are already paths, and resolves the relative paths it returns against this process's working directory, since a running instance the launch is handed to may have another.
func parsedFiles(args []string, parse func([]string) []string) []string {
	in := make([]string, len(args))
	for i, arg := range args {
		if path, ok := fileURLPath(arg); ok {
			arg = path
		}
		in[i] = arg
	}
	var paths []string
	for _, path := range parse(in) {
		if path == "" {
			continue
		}
		if abs, err := filepath.Abs(path); err == nil {
			paths = append(paths, abs)
		}
	}
	return paths
}

// launchFiles takes existing regular files and directories (including local
// file URLs, as a Linux desktop entry's %U passes them) and returns their
// absolute paths.
func launchFiles(args []string) []string {
	var paths []string
	for _, arg := range args {
		if path, ok := fileURLPath(arg); ok {
			arg = path
		}
		if fi, err := os.Stat(arg); err != nil || (!fi.Mode().IsRegular() && !fi.IsDir()) {
			continue
		}
		if abs, err := filepath.Abs(arg); err == nil {
			paths = append(paths, abs)
		}
	}
	return paths
}

// LaunchLinks returns the links the command line names (IsLink): what Windows and Linux launch an app with to open a link of a URL scheme its package registers, which their backends send it as EventOpenLinks. The app filters them by scheme itself, so a build that registers none, as a development one, takes those it is started with too.
func LaunchLinks() []string {
	return launchLinks(os.Args[1:])
}

func launchLinks(args []string) []string {
	var links []string
	for _, arg := range args {
		if IsLink(arg) {
			links = append(links, arg)
		}
	}
	return links
}

// IsLink reports whether arg, an argument the app was launched with, is a link: an absolute URL whose scheme is not file's and is longer than one letter, which on Windows is a drive's, and that names no file.
func IsLink(arg string) bool {
	u, err := url.Parse(arg)
	if err != nil || len(u.Scheme) < 2 || u.Scheme == "file" {
		return false
	}
	_, err = os.Stat(arg)
	return err != nil
}

// fileURLPath returns the local path a file URL names.
func fileURLPath(arg string) (string, bool) {
	u, err := url.Parse(arg)
	if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.Path == "" {
		return "", false
	}
	path := u.Path
	// file:///C:/Users/a.txt names C:/Users/a.txt.
	if len(path) > 2 && path[0] == '/' && path[2] == ':' {
		path = path[1:]
	}
	return filepath.FromSlash(path), true
}

// Graph numbers the engine's reactive graph within the process while devtools.Enabled, 0 otherwise.
func (e *Engine) Graph() int {
	if e == nil {
		return 0
	}
	return int(e.graph.Load())
}

// Sync returns once the engine has processed all messages queued before the
// call and handed the resulting MountBatch commits to each surface's
// Platform.Mount, or once the engine exited.
//
// Sync is a delivery barrier only: it guarantees handoff from the engine
// goroutine to the platform, not that an asynchronous platform has finished
// applying the batch to native views, laid them out, or presented them on
// screen. Callers that need confirmation of native mounting or presentation
// should use WaitApplied or WaitPresented instead: macOS, iOS/tvOS, Windows,
// Linux, web, TUI, and mini games support both WaitApplied and WaitPresented;
// Android, HarmonyOS, and page-based mini programs support WaitApplied and
// return ErrBarrierUnsupported for WaitPresented; watchOS currently returns
// ErrBarrierUnsupported for both. It must not be called from the engine
// goroutine.
func (e *Engine) Sync() {
	done := make(chan struct{})
	e.push(message{synced: done})
	select {
	case <-done:
	case <-e.exited:
	}
}

// Language returns the language the app shows on its first surface (core.Env.Language), "" for an app without catalogs. It waits for what is already queued on the engine, the app's mount included, so it sees a locale the app set as it mounted; it returns "" once the engine has ended.
func (e *Engine) Language() string {
	done := make(chan string, 1)
	e.push(message{fn: func() {
		if e.tree == nil {
			done <- ""
			return
		}
		done <- e.tree.Language()
	}})
	select {
	case lang := <-done:
		return lang
	case <-e.exited:
		return ""
	}
}

// transitionsEnding reports whether a view of tree's or of a surface it opened waits for its style transition to end, asking on the engine's goroutine; false once the engine ended.
func (e *Engine) transitionsEnding(tree *core.Tree) bool {
	done := make(chan bool, 1)
	e.push(message{fn: func() {
		pending := tree.PendingTransitionEnds()
		for _, t := range tree.Surfaces() {
			pending = pending || !t.Closed() && t.PendingTransitionEnds()
		}
		done <- pending
	}})
	select {
	case pending := <-done:
		return pending
	case <-e.exited:
		return false
	}
}

// Frame reports that the display frame the app asked for has begun. The
// engine runs the callbacks waiting for it on its goroutine, then commits.
// When Options.Clock is set, asynchronous platform ticks are suppressed so
// tests can step frames deterministically via StepFrame.
func (e *Engine) Frame() {
	if e.manualClock {
		return
	}
	e.push(message{surface: e.surface, frame: true})
}

// StepFrame runs one display frame across the app's surfaces if any awaits
// one, stamping it with the engine's clock, and waits for the resulting pass
// to commit before returning whether a frame ran. It must not be called from
// the engine goroutine.
func (e *Engine) StepFrame() bool {
	req := &stepFrameRequest{done: make(chan bool, 1)}
	e.push(message{surface: e.surface, stepFrame: req})
	select {
	case ran := <-req.done:
		return ran
	case <-e.exited:
		return false
	}
}

// Remount recreates this surface's native views from the current graph. The optional before callback runs on the engine goroutine immediately before its complete batch is mounted, so a platform can reset its native tree in the same ordered stream. Components and their state remain alive.
func (e *Engine) Remount(before func()) {
	if before == nil {
		before = func() {}
	}
	e.push(message{surface: e.surface, remount: before})
}

// FrameAt is Frame for a frame whose time the display gave, on time.Now's base: when it shows, or when it began where the platform tells no more (core.Scope.RunFrameAt). driver.DisplayTime brings a platform's timestamp to that base. When Options.Clock is set, asynchronous platform ticks are suppressed in favor of StepFrame.
func (e *Engine) FrameAt(at time.Time) {
	if e.manualClock {
		return
	}
	e.push(message{surface: e.surface, frame: true, frameAt: at})
}

// SetFrameWindow reports whether this window can drive frame callbacks and
// whether it has the keyboard focus. The engine uses the window's own state
// independently of the environment the app or a test sees.
func (e *Engine) SetFrameWindow(visible, focused bool) {
	state := frameWindowHidden
	if visible {
		state = frameWindowVisible
		if focused {
			state = frameWindowFocused
		}
	}
	e.push(message{surface: e.surface, frameWindow: state})
}

// Resize sets the surface size and the fold geometry measured at it, the zero Geometry for a surface without a fold. A change of the geometry alone is a resize to the same size.
func (e *Engine) Resize(size driver.Size, g driver.Geometry) {
	e.push(message{surface: e.surface, resize: &size, geometry: g})
}

// ResizeAndWait sets the surface size and its fold geometry as Resize does and returns a channel closed once the commit laid out at it is mounted: a platform that shows a new size at once waits on it, briefly.
func (e *Engine) ResizeAndWait(size driver.Size, g driver.Geometry) <-chan struct{} {
	done := make(chan struct{})
	e.push(message{surface: e.surface, resize: &size, geometry: g, resized: []chan struct{}{done}})
	return done
}

// SetEnvironment reports what the platform knows about where the app runs; only the latest report queued is applied.
func (e *Engine) SetEnvironment(env driver.Environment) {
	env = e.reported(env)
	e.push(message{surface: e.surface, env: &env})
}

// ResizeWithEnvironment sets the surface size and geometry as Resize does and reports the environment that changed with them, as a rotation's safe area, as SetEnvironment does: the app sees both in one batch, never one without the other.
func (e *Engine) ResizeWithEnvironment(size driver.Size, g driver.Geometry, env driver.Environment) {
	env = e.reported(env)
	e.push(message{surface: e.surface, resize: &size, geometry: g, env: &env})
}

// reported records env as the platform's last report for the first surface and returns what the app sees of it.
func (e *Engine) reported(env driver.Environment) driver.Environment {
	if e.surface == 0 {
		e.mu.Lock()
		e.raw = env
		e.mu.Unlock()
	}
	return e.effective(env)
}

// effective is the environment the app sees for the platform's env: the
// host's settings over it, then a test's pin.
func (e *Engine) effective(env driver.Environment) driver.Environment {
	e.mu.Lock()
	env = e.host.over(env)
	e.mu.Unlock()
	if e.pin != nil {
		env = e.pin(env)
	}
	if e.authoredFontSizes {
		env.TypeScale = 1
	}
	return env
}

// Repin reports the platform's last environment again, for a pin that
// changed.
func (e *Engine) Repin() {
	e.mu.Lock()
	env := e.raw
	e.mu.Unlock()
	e.SetEnvironment(env)
}

// SetHostEnvironment sets what an embedding host sets over the
// platform's environment, from now on.
func (e *Engine) SetHostEnvironment(h HostEnvironment) {
	e.mu.Lock()
	e.host = h
	e.mu.Unlock()
	e.Repin()
}

func (e *Engine) wrapEnvProbe(probe driver.EnvProbe) driver.EnvProbe {
	if probe == nil {
		return nil
	}
	return engineEnvProbe{e: e, inner: probe}
}

type engineEnvProbe struct {
	e     *Engine
	inner driver.EnvProbe
}

func (p engineEnvProbe) ProbeEnv(surface uint32, group driver.EnvLazy, env *driver.Environment) {
	p.inner.ProbeEnv(surface, group, env)
	if surface == 0 {
		p.e.mu.Lock()
		p.e.raw.MergeLazy(group, *env)
		p.e.mu.Unlock()
	}
	if p.e.pin != nil {
		*env = p.e.pin(*env)
	}
}

// SetTokens gives the app an embedding host's tokens (core.Tokens).
func (e *Engine) SetTokens(t core.Tokens) { e.push(message{tokens: &t}) }

// PressAt reports a press at ev.Page in surface points, with its
// Modifiers and click Count, for platforms that draw their own views and
// leave hit testing to the engine.
func (e *Engine) PressAt(ev driver.Event) { e.push(message{surface: e.surface, at: &ev}) }

// FontsChanged prepares the app's text and records its canvases again, for fonts the platform loaded after they were registered (driver.FontRegistrar).
func (e *Engine) FontsChanged() { e.push(message{fonts: true}) }

// Close stops the app, running its OnQuit handlers and disposing its
// graph, and waits for the engine goroutine to exit; an opened surface's Engine only detaches its
// platform. It must not be called from the engine goroutine.
func (e *Engine) Close() {
	e.close(shutdownNormal)
}

// CloseForForcedQuit delivers the system's quit request on the engine goroutine before OnQuit, under the same bounded wait as Close.
func (e *Engine) CloseForForcedQuit() {
	e.close(shutdownForced)
}

// CloseAfterHide stops the app and disposes its graph without running OnQuit
// handlers again, for a platform that already ran them via Hide as the app
// went to the background and has not shown the app again before terminating.
func (e *Engine) CloseAfterHide() {
	e.close(shutdownHidden)
}

func (e *Engine) close(mode shutdownMode) {
	if e.surface != 0 {
		e.push(message{surface: e.surface, detach: true})
		return
	}
	e.once.Do(func() {
		e.shutdown = mode
		close(e.done)
	})
	if mode == shutdownTest {
		<-e.exited
		return
	}
	// The OnQuit handlers have core.QuitTimeout, and the platform waits
	// no longer for one that overstays it.
	timer := time.NewTimer(core.QuitTimeout + quitGrace)
	defer timer.Stop()
	select {
	case <-e.quitted:
		<-e.exited
	case <-e.exited:
	case <-timer.C:
		logging.Warnf("nsgo: an OnQuit handler outlasted its time; the app ends without it")
	}
}

// Hide runs the OnQuit handlers for an app the system hides and may end
// unheard (core.Scope.Hiding), keeping them and the engine for when it
// shows the app again, and waits for them as Close does.
func (e *Engine) Hide() {
	done := make(chan struct{})
	e.push(message{hidden: done})
	timer := time.NewTimer(core.QuitTimeout + quitGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-e.exited:
	case <-timer.C:
		logging.Warnf("nsgo: an OnQuit handler outlasted its time; the app hides without it")
	}
}

// quitGrace is how long Close waits past core.QuitTimeout for the
// engine to end once its quit handlers' context is done.
const quitGrace = 100 * time.Millisecond
