package core

import (
	"context"
	"fmt"
	"reflect"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo/core/internal/parse"
	"github.com/nsgo-dev/nsgo/core/internal/scheduler"
	"github.com/nsgo-dev/nsgo/internal/devtools"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

// The reactive graph, scheduled as Solid's: signals hold values, memos
// cache what they compute, effects run again when what they read changes.
// Bindings of elements run before the app's effects. Every computation
// and every scope owns what is created while it runs, and disposing an
// owner disposes all of it.
//
// One graph belongs to one engine and runs on its goroutine, so nothing
// here locks. Other goroutines reach it with Scope.Post.

// Scope owns what is created under it: memos, effects, cleanups, child
// scopes and the views of its elements. Components receive one as cx.
//
// Go has no goroutine-local state, so cx is how code finds its graph.
// While the graph runs code, reactive primitives (Effect, Memo, Cleanup, AfterFunc, Context, Child, Key.Provide and event registrations) belong to the innermost running owner, whichever cx the code captured, so closures inside an Effect clean up when the Effect runs again; use Scope.Run to switch the running owner when calling those from another handler. Explicit-lifetime resources and surfaces (OpenWindow, OpenPanel, NewTray, OpenOverlay, NewAudioPlayer, LoadSound, NewHolder and Post) instead belong to cx itself, so passing a longer-lived scope such as the app's from an OnPress handler keeps them alive after the button's scope goes.
type Scope struct {
	scopeCausal
	rt       *runtime
	parent   *Scope
	first    *Scope // owned scopes, oldest first
	last     *Scope
	prev     *Scope
	next     *Scope
	cleanups []*cleanup
	removed  int // how many in cleanups cleanup.remove left as holes, so the rest keep their order
	timerMu  sync.Mutex
	timers   map[*afterTimer]struct{}
	values   map[any]any
	catch    func(error)
	ctx      context.Context
	cancel   context.CancelFunc
	work     *workObserver
	comp     *computation // set when the scope is a computation's
	// surf is the tree of the window the scope is in, inherited by what
	// it owns; nil leaves it the graph's first.
	surf *Tree
	// park, set on a list cell's scope, holds back what runs under it while the cell is spare.
	park     *parking
	disposed atomic.Bool
}

// parking holds back the computations under a list cell's scope while the cell is spare, as its index may name a row that is gone or another row's, and runs them when the cell shows a row again: its effects, and its memos read from outside it, for their readers. guard, the list's computation that frees and binds its cells, is brought up to date before anything under the scope runs, so a row's binding never runs with an index its list has not settled.
type parking struct {
	guard    *computation
	parked   bool
	deferred []*computation
	// spare is parked for readers outside the cell (Scope.Spare).
	spare *Signal[bool]
}

// park holds back what runs under p's scope.
func (rt *runtime) park(p *parking) {
	if !p.parked {
		p.parked = true
		rt.parked++
	}
}

// unpark lets what p held back run, in the running batch or the next.
func (rt *runtime) unpark(p *parking) {
	if p.parked {
		p.parked = false
		rt.parked--
	}
	for _, c := range p.deferred {
		if !c.Disposed() && c.state != clean {
			rt.enqueue(c)
		}
	}
	clear(p.deferred)
	p.deferred = p.deferred[:0]
}

// RootOptions connect a graph to its host, an engine or a test driver.
type RootOptions struct {
	// CheckCommits compares incremental commits with a full layout and panics on changes the incremental pass missed. Tests enable it; performance measurements leave it off for their own graph. In a native test build (nsgotest or nsgocheck, not WebAssembly) it also records the goroutine that calls NewRoot as the graph's owner and panics when another goroutine writes to the graph, commits it or runs code in it; a development build (nsgodev) checks every native graph whatever this says.
	CheckCommits bool
	// Post runs fn on the graph's goroutine later. It must be safe to
	// call from any goroutine and must not block.
	Post func(fn func())
	// Clock schedules timers; the system's when nil.
	Clock Clock
	// Report receives failures no Catch handles; they are dropped when nil.
	Report func(error)
	// RequestFrame tells the host that the app waits for the next display frame: it calls Scope.RunFrame, or Scope.RunFrameAt with the display's time for the frame, when that frame begins, and is not asked again until then. It runs on the graph's goroutine, so it must not block. A host without display frames leaves it nil, and the callbacks wait.
	RequestFrame func()
	// RequestSurfaceFrame is RequestFrame for a host with independent displays. It calls Tree.RunFrameAt for the surface named by id.
	RequestSurfaceFrame func(id uint32)
	// SetFrameRate updates the host's preferred display rate for the surface, if the host can change it. It must not block.
	SetFrameRate func(id uint32, rate FrameRateRange)
	// Storage keeps the app's entries; a store in memory when nil.
	Storage *Store
	// Secrets is the platform's secure store, which Scope.Secrets keeps secrets in; nil where there is none, so Secrets fails with ErrSecretsUnavailable.
	Secrets SecretStore
	// NetworkWatcher supplies network state when the app first reads it.
	NetworkWatcher interface {
		WatchNetwork(changed func(Network)) (initial Network, stop func())
	}
	// EnvProbe resolves deferred environment capability groups on first read.
	EnvProbe interface {
		ProbeEnv(surface uint32, group uint32, env *Environment)
	}
	// ReadAsset reads a slash-separated resource path on a worker goroutine; nil where the host cannot read bundled files.
	ReadAsset func(context.Context, string) ([]byte, error)
	// Updater is the initial state of package updater, supplied by the platform.
	Updater UpdaterState
	// GameServices is a per-app game services backend (such as nsgotest's fake) for package gameservices; nil uses the platform backend.
	GameServices GameServices
	// Attest is a per-app device attestation backend (such as nsgotest's fake) for package attest; nil uses the platform backend.
	Attest Attester
	// Cloud is an optional per-app cloud storage backend for package cloud, used by nsgotest to isolate each test app's in-memory cloud store. Nil uses the platform backend.
	Cloud CloudStore
	// DataDir, CacheDir and LogsDir are the app's directories, "" where the target has none.
	DataDir, CacheDir, LogsDir string
	// UserDir answers Scope.UserDir with a folder's absolute path, "" where the platform has none; nil where it has none of them.
	UserDir func(StandardDir) string
	// Host is the channel to the host app that embeds the app: its
	// parameters, events, handlers and URL handler. The graph attaches to
	// it until its root is disposed.
	Host *Host
	// Windows, set where the platform opens windows, are the main
	// window's options (SetMainView). Unless PlatformMain is set, the
	// first tree is then the app's own surface, which shows no view.
	Windows *WindowOptions
	// PlatformMain says the first tree already has a visible window. It
	// is the main window, and OpenWindow and OpenPanel open others beside it.
	PlatformMain bool
	// HotKeys, set where the platform registers global shortcuts but opens no windows, sends RegisterHotKey's shortcuts to the first tree, as a platform that opens windows has them sent to the app's own surface. The platform answers each with EventHotKeyState; elsewhere RegisterHotKey's handles are unsupported at once.
	HotKeys bool
	// Tray is set where the platform supports app-level tray icons without
	// opening additional windows.
	Tray bool
	// AuthoredFontSizes uses the app's own font sizes as the baseline instead of scaling text by Environment.TypeScale (nsgo.UseAuthoredFontSizes).
	AuthoredFontSizes bool
	// MaxComputationRuns caps how many times a single computation may run
	// within one reactive flush before cycle detection aborts the flush.
	// Zero uses the default (100).
	MaxComputationRuns int
	// MaxFlushRuns caps the total number of computation runs executed within
	// one reactive flush before aborting. Zero uses the default (1,000,000).
	MaxFlushRuns int
}

// NewRoot returns the root scope of a new graph.
func NewRoot(opts RootOptions) *Scope {
	if opts.Clock == nil {
		opts.Clock = SystemClock{}
	}
	rt := &runtime{graphOwner: newGraphOwner(opts.CheckCommits), post: opts.Post, clock: opts.Clock, report: opts.Report, checkCommits: opts.CheckCommits,
		store: opts.Storage, secrets: opts.Secrets, readAsset: opts.ReadAsset, gameServices: opts.GameServices, attest: opts.Attest, cloud: opts.Cloud, dataDir: opts.DataDir, cacheDir: opts.CacheDir, logsDir: opts.LogsDir, userDir: opts.UserDir,
		requestFrame: opts.RequestFrame, requestSurfaceFrame: opts.RequestSurfaceFrame, setFrameRate: opts.SetFrameRate, windows: opts.Windows, platformMain: opts.PlatformMain, takesHotKeys: opts.HotKeys, tray: opts.Tray, authoredFontSizes: opts.AuthoredFontSizes, networkWatcher: opts.NetworkWatcher, envProbe: opts.EnvProbe,
		maxCompRuns: opts.MaxComputationRuns, maxFlushRuns: opts.MaxFlushRuns}
	rt.root = &Scope{rt: rt}
	if devtools.Enabled {
		rt.dev = newDevState()
	}
	rt.updater = NewSignal(rt.root, opts.Updater)
	if opts.Host != nil {
		rt.attachHost(opts.Host)
	}
	return rt.root
}

const (
	// defaultMaxCompRuns caps how many times one computation may execute
	// within a single flush before reactive cycle detection aborts it.
	defaultMaxCompRuns = 100
	// defaultMaxFlushRuns caps total computation runs within a single flush.
	defaultMaxFlushRuns = 1_000_000

	// flushQueueShrinkMinCap is the backing capacity above which a flush
	// queue becomes eligible to shrink after sustained low utilization.
	flushQueueShrinkMinCap = scheduler.QueueShrinkMinCap
	// flushQueueShrinkFloor is the minimum retained capacity after shrinking,
	// so steady-state flushes do not reallocate.
	flushQueueShrinkFloor = scheduler.QueueShrinkFloor
	// flushQueueShrinkStreak is the number of consecutive low-utilization
	// flushes required before shrinking an oversized flush queue.
	flushQueueShrinkStreak = scheduler.QueueShrinkStreak

	// cycleTraceCap bounds the stack-allocated ring buffer of recent
	// computations captured once a computation nears the cycle threshold.
	cycleTraceCap = 16
)

// FlushStats reports reactive flush metrics for a graph.
type FlushStats struct {
	// Flushes is the number of reactive flushes completed or aborted.
	Flushes uint64
	// Runs is the total number of computation runs across all flushes.
	Runs uint64
	// LastRuns is the number of computation runs in the most recent flush.
	LastRuns int
	// MaxRuns is the highest number of computation runs in a single flush.
	MaxRuns int
	// LastDuration is the duration of the most recent flush.
	LastDuration time.Duration
	// MaxDuration is the longest single flush duration observed.
	MaxDuration time.Duration
	// PeakRenderCap is the all-time peak backing capacity of the render-effect queue.
	PeakRenderCap int
	// PeakUserCap is the all-time peak backing capacity of the user-effect queue.
	PeakUserCap int
	// RenderCap is the current backing capacity of the render-effect queue.
	RenderCap int
	// UserCap is the current backing capacity of the user-effect queue.
	UserCap int
	// Shrinks is the number of times a flush queue backing slice was shrunk after sustained low utilization.
	Shrinks uint64
	// CycleAborts is the number of flushes aborted due to cycle detection or flush run budget overflow.
	CycleAborts uint64
}

// FlushStats returns reactive flush statistics for the scope's graph.
func (cx *Scope) FlushStats() FlushStats {
	rt := cx.rt
	s := rt.flushStats
	s.RenderCap = rt.render.Cap()
	s.UserCap = rt.user.Cap()
	return s
}

// CycleError is reported when a reactive flush aborts because a single
// computation ran repeatedly without settling or because the flush exceeded
// its total run budget.
type CycleError struct {
	// Kind is the kind of computation that tripped the limit ("effect", "binding" or "memo").
	Kind string
	// Site identifies the cycling computation's source location, when known.
	Site string
	// Runs is how many times that computation ran in this flush (for per-computation
	// cycle detection), or the total flush run count when BudgetExceeded is true.
	Runs int
	// Limit is the threshold that was exceeded.
	Limit int
	// TotalRuns is the total number of computation runs executed in the aborted flush.
	TotalRuns int
	// BudgetExceeded reports whether the flush exceeded the total run budget
	// rather than the per-computation cycle limit.
	BudgetExceeded bool
	// Chain lists the computations participating in the detected cycle, in execution order.
	Chain []string
}

func (e *CycleError) Error() string {
	target := e.Kind
	if target == "" {
		target = "computation"
	}
	if e.Site != "" {
		target += " (" + e.Site + ")"
	}
	if e.BudgetExceeded {
		return fmt.Sprintf("core: reactive flush exceeded %d runs without settling (last: %s)", e.Limit, target)
	}
	if len(e.Chain) > 0 {
		return fmt.Sprintf("core: reactive cycle: %s ran %d times in one flush (limit %d, total runs %d; chain: %s)",
			target, e.Runs, e.Limit, e.TotalRuns, strings.Join(e.Chain, " -> "))
	}
	return fmt.Sprintf("core: reactive cycle: %s ran %d times in one flush (limit %d, total runs %d)",
		target, e.Runs, e.Limit, e.TotalRuns)
}

type runtime struct {
	graphOwner
	causalState
	workObserved      bool
	activeWork        *workObserver
	automation        automationToolRegistry
	aborted           bool // fault recovery must never schedule another computation
	disposing         bool // true while root.Dispose tears down the entire graph
	checkCommits      bool
	authoredFontSizes bool
	classCache        parse.Cache[classSource, *classList]
	templates         parse.Cache[GridTracks, *gridTemplate]
	reported          parse.Cache[string, bool]
	styles            styleIntern
	layoutStyles      layoutStyleIntern
	viewStyles        parse.Cache[driver.ViewStyle, *driver.ViewStyle]
	textFieldCache    parse.Cache[textFields, *textFields]
	iconDrawings      parse.Cache[iconDrawingKey, *driver.Drawing]
	textIconDrawings  parse.Cache[textIconDrawingKey, *driver.Drawing]
	tokenSets         uint64 // the host token sets given so far, which number them

	owner        *Scope       // the owner of what running code creates
	observer     *computation // the computation reads subscribe
	batch        int
	flushing     bool
	committing   bool
	render       scheduler.Queue[*computation]
	user         scheduler.Queue[*computation]
	runs         int
	maxCompRuns  int
	maxFlushRuns int
	flushGen     uint64
	flushStats   FlushStats
	post         func(func())
	clock        Clock
	report       func(error)

	// firstFrames serves the first tree and scopes with no tree. Every
	// other surface keeps its own queue and cadence.
	firstFrames         frameQueue
	frameRequested      bool   // a request to a host with one shared clock
	frameSeq            uint64 // display frames run so far, for package gamepad (FrameState)
	inFrame             bool   // set while a frame's callbacks run, for package gamepad
	requestFrame        func()
	requestSurfaceFrame func(uint32)
	setFrameRate        func(uint32, FrameRateRange)
	env                 *Env
	tree                *Tree
	root                *Scope
	appScope            *Scope // the scope AppRoot ran in, which owns the main window and further scenes
	store               *Store
	storage             *storageWatch
	secrets             driver.SecretStore
	readAsset           func(context.Context, string) ([]byte, error)
	gameServices        driver.GameServices
	attest              driver.Attester
	cloud               CloudStore
	dataDir             string
	cacheDir            string
	logsDir             string
	userDir             func(StandardDir) string
	host                *hostApp
	networkWatcher      driver.NetworkWatcher
	envProbe            driver.EnvProbe
	updater             *Signal[UpdaterState]
	// restricted says an owner was given an Access (ProvideAccess), so
	// requests look for one, and access hooks check services and sources against it.
	restricted bool
	gate       func(cx *Scope, kind service, resource string) error
	access     *accessHooks
	// storageScoped says an owner was given a partition (ProvideStorage), and secretsScoped one of the secrets (ProvideSecrets).
	storageScoped bool
	secretsScoped bool
	// hostScoped says an owner was given a host (ProvideHost).
	hostScoped bool
	// parked counts the parked scopes, so a memo looks for one above it only while there are any.
	parked int
	// refusals are the services a refusal was logged of.
	refusals map[service]bool
	// speech is the speech session running, one per engine.
	speech *SpeechSession
	// speaking is the utterance being spoken, one per engine.
	speaking *utterance
	// audio is the engine's sounds and players, made with the first.
	audio *audioState
	// Now Playing is shared by every surface of the app.
	nowPlaying    *driver.NowPlayingUpdate
	mediaHandlers []*mediaHandler
	mediaRevision uint32
	// causes are what ran since a tree last committed, while driver.TraceCauses is set.
	causes causes
	// dev is what DevTools read, while devtools.Enabled.
	dev *devState
	// guide is the permission guide showing, one per engine.
	guide *permissionGuide
	// clipboardExpiry stops the pending expiry of the app's last clipboard write (ClipboardOptions.Expire), nil without one.
	clipboardExpiry func() bool
	// quits are the OnQuit handlers, oldest first.
	quits []*quitHandler
	// quitRequests are the handlers for user-initiated quit requests.
	quitRequests []*quitRequestHandler
	quitPending  bool
	// notificationPresses hear notifications pressed, and pressesPending
	// keeps those pressed before any did.
	notificationPresses []*notificationPressHandler
	pressesPending      []string
	// notificationActions hear notifications' actions chosen, and actionsPending keeps those chosen before any did.
	notificationActions []*notificationActionHandler
	actionsPending      []NotificationResponse
	// purchaseUpdates hear transactions the store updates, and updatesPending keeps those updated before any did.
	purchaseUpdates []*purchaseUpdateHandler
	updatesPending  []Transaction
	// taskProgress is the task progress sent last, by the tree whose ID is taskProgressFrom, once taskProgressSent. Only a repeat from that same tree sends nothing: the Dock tile and a Linux launcher entry show one progress for the whole app, which another tree may have changed since. It follows the calls' order, not the trees' commits, as those platforms keep the latest call's progress (driver.TaskProgress.Call).
	taskProgress     driver.TaskProgress
	taskProgressFrom uint32
	taskProgressSent bool
	// updateActive says an in-app update downloads or installs (UpdateActive).
	updateActive atomic.Bool
	// windows are the main window's options where the platform opens
	// windows (RootOptions.Windows); surfaces the trees of the windows,
	// panels and tray views opened, keyed those opened with a key.
	windows      *WindowOptions
	platformMain bool
	tray         bool
	surfaces     []*Tree
	surfaceID    uint32
	keyed        map[string]*Window
	// globalKeys are the bindings made with KeyOptions.AllSurfaces, which every tree opened takes.
	globalKeys []*globalKey
	// menuBar is the tree that set the application menu last, whose menu macOS's menu bar shows (menuHasKey).
	menuBar   *Tree
	menuOrder uint64
	// overlay is the overlay over other apps opened last (OpenOverlay).
	overlay *Window
	// shutdown says when the app ends; main is its main window, ownMain the one SetMainView opened to show mainView, and mainFrame the frame SetMainWindowFrame gave it.
	shutdown      ShutdownMode
	main, ownMain *Window
	mainFrame     WindowFrame
	mainView      *Signal[func(cx *Scope) Node]
	// rootView is what the first tree mounted, which a platform's further scenes show when the app set no main view (openScene).
	rootView        func(cx *Scope) Node
	reopens         []*reopenHandler
	memoryPressures []*memoryPressureHandler
	// opens hear the files the system opens with the app, and links the app's own links (desktop.OnOpenLinks).
	opens, links openQueue[string]
	address      *appAddress
	shares       openQueue[driver.SharedDelivery]
	// authLinks claim the private redirect URIs whose callbacks arrive as open links, including sessions started in an opened surface.
	authLinks map[string]*authSession
	// dock is the app icon's menu, the one a surface set last.
	dock   dockMenu
	trays  map[uint32]*Tray
	trayID uint32
	// clickingTray is the tray icon whose primary click is running now, so panels shown during the same event carry its blur guard.
	clickingTray uint32
	hotKeys      []*hotKey
	hotKeyID     uint32
	// takesHotKeys is RootOptions.HotKeys.
	takesHotKeys bool
	// pointerWatchers hear global pointer events across other apps (Scope.WatchPointer).
	pointerWatchers []*pointerWatcher
	pointerWatchOn  bool
	// theme is DefaultTheme's, made on first use; subtreeTheme and subtreeAppearance say whether any scope has forced one.
	theme             *Theme
	subtreeTheme      bool
	subtreeAppearance bool
	// confined is set once a scope is confined (Scope.Confine), as apps without one skip finding its frames and its owners (confinement).
	confined bool
	// devKeep holds per-graph dev-restart state counters in nsgodev builds (empty in release builds).
	devKeep devKeepState
}

// tree is the tree of the surface cx is in: its window's, or the
// graph's first.
func (cx *Scope) tree() *Tree {
	if cx.surf != nil {
		return cx.surf
	}
	return cx.rt.tree
}

// current is the scope that owns what code using cx creates now.
func (cx *Scope) current() *Scope {
	if o := cx.rt.owner; o != nil {
		return o
	}
	return cx
}

func (cx *Scope) adopt(child *Scope) {
	child.rt = cx.rt
	child.parent = cx
	if child.surf == nil {
		child.surf = cx.surf
	}
	if cx.Disposed() {
		child.disposed.Store(true)
		return
	}
	child.prev = cx.last
	if cx.last != nil {
		cx.last.next = child
	} else {
		cx.first = child
	}
	cx.last = child
}

// Child returns a new scope owned by the current one.
func (cx *Scope) Child() *Scope {
	s := &Scope{}
	cx.current().adopt(s)
	return s
}

// Dispose disposes everything the scope owns, runs its cleanups and
// cancels its Context.
func (cx *Scope) Dispose() {
	cx.rt.check()
	if cx.Disposed() {
		return
	}
	rt := cx.rt
	rt.batch++
	defer func() {
		rt.batch--
		if rt.batch == 0 && !rt.flushing {
			rt.flush()
		}
	}()
	disp := rt.beginExplicitDisposal(cx)
	if cx == rt.root {
		rt.disposing = true
	}
	cx.disposeOwned()
	rt.endDisposal(disp)
	cx.disposed.Store(true)
	if devtools.Available && rt.dev != nil {
		rt.dev.forget(cx)
	}
	if cx == rt.root {
		rt.detachHost()
	}
	if cx.comp != nil {
		cx.comp.unlink()
		cx.comp.clearOnDispose()
	}
	cx.catch = nil
	cx.work = nil
	cx.park = nil
	if p := cx.parent; p != nil {
		if cx.prev != nil {
			cx.prev.next = cx.next
		} else if p.first == cx {
			p.first = cx.next
		}
		if cx.next != nil {
			cx.next.prev = cx.prev
		} else if p.last == cx {
			p.last = cx.prev
		}
		cx.prev, cx.next = nil, nil
	}
}

// Abort implements internal/engine's fault shutdown: stop scheduling work, then dispose the graph and cancel its resources. Only a root may abort. Cleanups still run, but cannot restart effects on a partially committed tree.
func (cx *Scope) Abort() {
	cx.rt.check()
	if cx != cx.rt.root {
		panic("core: only the root scope can abort a graph")
	}
	cx.rt.aborted = true
	// Detach before cleanups, even if a damaged graph cannot finish disposal.
	cx.rt.detachHost()
	cx.Dispose()
}

// Disposed reports whether the scope has been disposed. It is safe to
// call from any goroutine. Use Post to run graph work only if the scope
// is still live when the work runs.
func (cx *Scope) Disposed() bool { return cx.disposed.Load() }

// HasTree reports whether the scope belongs to a view tree.
func (cx *Scope) HasTree() bool { return cx.tree() != nil }

func (cx *Scope) disposeOwned() {
	for c := cx.last; c != nil; {
		prev := c.prev
		c.prev, c.next = nil, nil
		c.parent = nil
		c.disposeDetached()
		c = prev
	}
	cx.first, cx.last = nil, nil
	// Cleanups registered while these run join cx.cleanups past the end and are dropped with it, as they always were; a removal compacts into a new array, so this one stays as it is.
	cs := cx.cleanups
	for _, c := range slices.Backward(cs) {
		if c == nil || c.fn == nil {
			continue
		}
		fn := c.fn
		c.fn, c.owner = nil, nil
		cx.rt.noteCleanupRan(c)
		cx.rt.guard(cx, fn)
	}
	cx.cleanups = nil
	cx.removed = 0
	// After the cleanups, which may arm timers of their own.
	cx.stopTimers()
	cx.values = nil
	if cx.cancel != nil {
		cx.cancel()
		cx.ctx, cx.cancel = nil, nil
	}
}

func (cx *Scope) disposeDetached() {
	disp := cx.rt.beginCascadeDisposal(cx)
	cx.disposeOwned()
	cx.rt.endDisposal(disp)
	cx.disposed.Store(true)
	if devtools.Available && cx.rt != nil && cx.rt.dev != nil {
		cx.rt.dev.forget(cx)
	}
	if cx.comp != nil {
		cx.comp.unlink()
		cx.comp.clearOnDispose()
	}
	cx.catch = nil
	cx.work = nil
	cx.park = nil
}

func (c *computation) clearOnDispose() {
	c.effect = nil
	c.fn = nil
	c.sources = nil
	if c.subs != nil && len(c.subs.list) == 0 {
		c.subs.list = nil
	}
}

// Cleanup registers fn to run when the current owner is disposed or runs again, last registered first, as testing.T.Cleanup does. Readers of what fn writes run once the disposal, or the owner's new run, is over, never against a half-disposed tree.
func (cx *Scope) Cleanup(fn func()) {
	o := cx.current()
	o.annotateCleanup(o.addCleanup(fn), "cleanup")
}

// addCleanup registers fn on o, or runs it at once if o is disposed, in which case it returns nil.
func (o *Scope) addCleanup(fn func()) *cleanup {
	if o.Disposed() {
		o.rt.guard(o, fn)
		return nil
	}
	c := &cleanup{owner: o, fn: fn}
	o.cleanups = append(o.cleanups, c)
	return c
}

// cleanup is one function registered on an owner, which runs it as the owner is disposed or runs again.
type cleanup struct {
	cleanupCausal
	owner *Scope
	fn    func()
}

// remove takes c off its owner, which then never runs it and, once enough are removed, keeps nothing of it, so code that registers and removes cleanups under a long-lived owner, as the gpu package's resources do as they close, does not grow it. Removing a cleanup that has run or been removed does nothing.
func (c *cleanup) remove() {
	if c == nil || c.fn == nil {
		return
	}
	o := c.owner
	c.fn, c.owner = nil, nil
	if n := len(o.cleanups); n > 0 && o.cleanups[n-1] == c {
		o.cleanups[n-1] = nil
		o.cleanups = o.cleanups[:n-1]
		return
	}
	o.removed++
	if o.removed*2 <= len(o.cleanups) {
		return
	}
	// A new array, as disposeOwned may be walking the old one.
	live := make([]*cleanup, 0, len(o.cleanups)-o.removed)
	for _, k := range o.cleanups {
		if k != nil && k.fn != nil {
			live = append(live, k)
		}
	}
	o.cleanups = live
	o.removed = 0
}

func init() {
	driver.ScopeCleanup = func(scope any, fn func()) func() {
		o := scope.(*Scope).current()
		c := o.addCleanup(fn)
		o.annotateCleanup(c, "cleanup")
		if c == nil {
			return func() {}
		}
		return c.remove
	}
}

// Context returns a context owned by the running owner in cx's graph when one
// exists (inside an Effect, a Dynamic run, or an event handler on a view that
// a Dynamic or Show built), or by cx itself when no owner is running. The
// context is cancelled when that owner is disposed or runs again, including
// when an event handler inside a Dynamic updates a signal that re-runs that
// Dynamic. Call Context on the graph's goroutine before spawning background
// work; the returned context.Context is safe to use from any goroutine.
//
// To bind background work to cx itself rather than a transient running owner,
// capture cx.Context() while cx is building outside the Dynamic, or call
// Context inside [Scope.Run] on cx.
func (cx *Scope) Context() context.Context { return cx.current().context() }

func (o *Scope) context() context.Context {
	if o.ctx == nil {
		parent := context.Background()
		if o.parent != nil {
			parent = o.parent.context()
		}
		o.ctx, o.cancel = context.WithCancel(parent)
		if o.Disposed() {
			o.cancel()
		}
	}
	return o.ctx
}

// Post runs fn later on the graph's goroutine, under cx and in one
// batch. It is safe to call from any goroutine; fn does not run if cx is
// disposed first.
func (cx *Scope) Post(fn func()) {
	o, rt := cx, cx.rt
	if rt.post == nil {
		panic("core: Post needs a host: start the scope's graph with an engine or a test driver")
	}
	rt.post(func() {
		if !o.Disposed() {
			rt.run(o, fn)
		}
	})
}

// afterTimer is a timer AfterFunc armed. Its owner keeps it in a set from the moment it is armed until its call has run or it is stopped, so disposing the owner, or the owner's computation running again, stops it even after the clock has fired and its call waits in the post queue. stop may be called on any goroutine, so the set is under the owner's timerMu.
type afterTimer struct {
	owner     *Scope
	fn        func()
	clockStop func() bool
	// done is set once fn has run or the timer was stopped, whichever came first.
	done atomic.Bool
}

// fire runs on the clock's goroutine and hands the call to the graph's.
func (t *afterTimer) fire() { t.owner.Post(t.run) }

// run is on the graph's goroutine; a timer stopped since the clock fired does not call fn.
func (t *afterTimer) run() {
	t.owner.removeTimer(t)
	fn := t.fn
	t.fn = nil
	if t.done.CompareAndSwap(false, true) {
		fn()
	}
}

// stop reports whether it stopped the timer before fn ran.
func (t *afterTimer) stop() bool {
	if t.done.Swap(true) {
		return false
	}
	t.owner.removeTimer(t)
	if t.clockStop != nil {
		t.clockStop()
	}
	return true
}

func (o *Scope) addTimer(t *afterTimer) {
	o.timerMu.Lock()
	if o.timers == nil {
		o.timers = make(map[*afterTimer]struct{})
	}
	o.timers[t] = struct{}{}
	o.timerMu.Unlock()
}

func (o *Scope) removeTimer(t *afterTimer) {
	o.timerMu.Lock()
	delete(o.timers, t)
	o.timerMu.Unlock()
}

// stopTimers stops the timers the owner has pending, those whose call waits in the post queue included.
func (o *Scope) stopTimers() {
	o.timerMu.Lock()
	timers := make([]*afterTimer, 0, len(o.timers))
	for t := range o.timers {
		timers = append(timers, t)
	}
	o.timers = nil
	o.timerMu.Unlock()
	for _, t := range timers {
		t.stop()
	}
}

// AfterFunc runs fn on the graph's goroutine after d, unless its owner is
// disposed or runs again first, or stop is called. As with [Scope.Context],
// the owner is the running owner in cx's graph when one exists (inside an
// Effect, a Dynamic run, or an event handler on a view that a Dynamic or Show
// built), not cx itself, so an event handler inside a Dynamic that updates a
// signal and re-runs that Dynamic stops timers it armed unless armed inside
// [Scope.Run] on cx. stop reports whether it stopped the timer before fn ran,
// and may be called on any goroutine. A timer that has fired or been stopped
// keeps nothing on its owner, so re-arming one under a long-lived scope, as a
// debounce or a repeating tick does, does not grow it.
func (cx *Scope) AfterFunc(d time.Duration, fn func()) (stop func() bool) {
	o := cx.current()
	t := &afterTimer{owner: o, fn: fn}
	if o.Disposed() {
		// As a cleanup registered on a disposed owner runs at once, the timer is stopped before it starts.
		t.done.Store(true)
		t.fn = nil
		return t.stop
	}
	// The clock fires on its own goroutine and the call is posted, so the timer is in the set and clockStop is set before run or stop can look for them.
	o.addTimer(t)
	t.clockStop = cx.rt.clock.AfterFunc(d, t.fire)
	return t.stop
}

// Untrack runs fn without subscribing the running computation to what
// it reads.
func (cx *Scope) Untrack(fn func()) {
	cx.rt.check()
	rt := cx.rt
	prev := rt.observer
	rt.observer = nil
	defer func() { rt.observer = prev }()
	fn()
}

// PauseTracking stops subscribing the running computation to what is
// read until resume is called: for code that runs within a computation
// without belonging to it, as a promise's continuation a script runtime
// runs as a call into it returns.
func (cx *Scope) PauseTracking() (resume func()) {
	cx.rt.check()
	rt := cx.rt
	prev := rt.observer
	rt.observer = nil
	return func() { rt.observer = prev }
}

// Untracked returns fn's result without subscribing the running
// computation to what it reads.
func Untracked[T any](cx *Scope, fn func() T) (v T) {
	cx.Untrack(func() { v = fn() })
	return v
}

// Batch runs fn and then the effects its writes scheduled, once each.
//
// Batching defers downstream flushes; it is not a transaction and does not
// roll back Signal.Set calls that ran before a panic. When fn panics inside a
// guarded callback or effect, signals written before the panic retain their
// new values and their surviving subscribers still flush when the batch ends.
// For multi-signal invariants, validate and compute the next state before
// committing writes, or group coupled fields into a single signal.
func (cx *Scope) Batch(fn func()) {
	cx.rt.check()
	rt := cx.rt
	rt.batch++
	defer func() {
		rt.batch--
		if rt.batch == 0 && !rt.flushing {
			rt.flush()
		}
	}()
	fn()
}

// Effect runs fn after the current batch and again whenever what it read
// changes, until the current owner is disposed or stop is called.
func (cx *Scope) Effect(fn func()) (stop func()) {
	c := newComputation(cx.current(), userEffect, nil)
	c.effect = fn
	c.state = dirty
	cx.rt.enqueue(c)
	cx.rt.maybeFlush()
	return c.Dispose
}

// renderEffect runs fn now and again before the app's effects whenever
// what it read changes. Element bindings are render effects.
func (cx *Scope) renderEffect(fn func()) *computation {
	c := newComputation(cx.current(), renderEffect, nil)
	c.effect = fn
	c.run()
	return c
}

// run runs fn under owner o, untracked, in a batch, catching panics.
func (rt *runtime) run(o *Scope, fn func()) {
	rt.check()
	if rt.aborted {
		return
	}
	prevOwner, prevObs := rt.owner, rt.observer
	rt.owner, rt.observer = o, nil
	defer func() { rt.owner, rt.observer = prevOwner, prevObs }()
	rt.batch++
	end := rt.beginWork(o)
	if end != nil {
		defer func() {
			if end != nil {
				end()
			}
		}()
	}
	rt.guard(o, fn)
	if end != nil {
		end()
		end = nil
	}
	rt.batch--
	if rt.batch == 0 && !rt.flushing {
		rt.flush()
	}
}

// guard runs fn and sends a panic to the nearest Catch above o.
func (rt *runtime) guard(o *Scope, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			rt.fail(o, r)
		}
	}()
	fn()
}

// PanicError is a panic recovered from app code or an engine's fault boundary.
type PanicError struct {
	Value any
	Stack []byte
}

func (e *PanicError) Error() string { return fmt.Sprintf("panic: %v\n\n%s", e.Value, e.Stack) }

// Unwrap returns the panic's value when it is an error.
func (e *PanicError) Unwrap() error {
	err, _ := e.Value.(error)
	return err
}

func (rt *runtime) fail(o *Scope, r any) {
	rt.raise(o, &PanicError{Value: r, Stack: debug.Stack()})
}

// raise sends err to the nearest Catch above o, or to the host's Report without one.
func (rt *runtime) raise(o *Scope, err error) {
	for s := o; s != nil; s = s.parent {
		if s.catch != nil && !s.Disposed() {
			s.catch(err)
			return
		}
	}
	if rt.report != nil {
		rt.report(err)
	}
}

// Key is a context key: a value an owner provides to everything below it.
// Declare one as a package-level variable.
type Key[T any] struct {
	name string
	def  T
}

// NewKey returns a key whose Use returns def where nothing provides one.
func NewKey[T any](name string, def T) *Key[T] { return &Key[T]{name: name, def: def} }

func (k *Key[T]) String() string { return k.name }

// Provide makes v the key's value for the current owner and below.
func (k *Key[T]) Provide(cx *Scope, v T) {
	o := cx.current()
	if o.values == nil {
		o.values = map[any]any{}
	}
	o.values[k] = v
}

// Use looks up the nearest provided value starting at the running owner in
// cx's graph, or at cx if no owner is running. It returns the default if
// neither that owner nor an ancestor provides the key.
//
// To look up from cx even under another owner, call Use inside [Scope.Run]
// on cx. Run is untracked; if the key holds a signal, read the signal after
// Run returns to track it in the caller.
func (k *Key[T]) Use(cx *Scope) T {
	for s := cx.current(); s != nil; s = s.parent {
		if v, ok := s.values[k]; ok {
			return v.(T)
		}
	}
	return k.def
}

// Computations.

type compKind uint8

const (
	memoKind compKind = iota
	renderEffect
	userEffect
)

type compState uint8

const (
	clean compState = iota
	check           // a memo it reads may have changed
	dirty           // something it reads changed
)

type source interface {
	readers() *subscribers
	refresh()           // brings a memo up to date
	comp() *computation // the memo's computation, or nil for a signal
}

type computation struct {
	compCausal
	Scope
	fn     func() (changed bool)
	effect func() // an effect's, which changes nothing it is read for, in place of fn
	kind   compKind
	state  compState
	queued bool
	// notifyNeeded is set on a non-clean memo whose downstream reader was
	// dropped when a flush aborted, so the next write still marks its readers.
	notifyNeeded bool
	flushRuns    uint32
	flushGen     uint64
	// sources are what c read, each with c's index in the source's
	// readers, so unlinking takes constant time however many read it.
	sources []sourceLink
	subs    *subscribers // a memo's readers
}

func newComputation(owner *Scope, kind compKind, fn func() bool) *computation {
	owner.rt.check()
	c := &computation{fn: fn, kind: kind}
	c.comp = c
	owner.adopt(&c.Scope)
	if devtools.Available && c.rt.dev != nil {
		c.rt.dev.computation(c)
	}
	c.rt.noteNewComputation(c)
	return c
}

func (c *computation) unlink() {
	for _, s := range c.sources {
		s.src.readers().remove(s.at)
	}
	clear(c.sources)
	c.sources = c.sources[:0]
}

func (c *computation) mark(s compState) {
	if c.Disposed() {
		return
	}
	c.rt.noteMarked(c)
	if c.state >= s && !c.notifyNeeded {
		return
	}
	wasClean := c.state == clean || c.notifyNeeded
	c.notifyNeeded = false
	c.state = max(c.state, s)
	if !wasClean {
		return
	}
	if c.subs != nil {
		for _, r := range c.subs.list {
			r.c.mark(check)
		}
		return
	}
	c.rt.enqueue(c)
}

// update recomputes c if a source really changed.
func (c *computation) update() {
	if c.Disposed() {
		return
	}
	if c.state == check {
		for _, s := range c.sources {
			s.src.refresh()
			if c.state == dirty {
				break
			}
		}
	}
	if c.state == dirty {
		// A memo in a spare cell, read from outside it, keeps its value until the cell shows a row again, and runs then for its readers.
		if c.subs != nil && c.rt.parked > 0 {
			if p := c.parent.heldBack(); p != nil {
				if !slices.Contains(p.deferred, c) {
					p.deferred = append(p.deferred, c)
				}
				return
			}
		}
		c.run()
		return
	}
	c.state = clean
	c.notifyNeeded = false
	c.clearPendingCause()
}

// Spare reports whether the scope is in a List's spare cell, which shows
// no row since its row left the list or its window and waits to show
// another. What runs in the cell waits meanwhile, and its Cleanups do not
// run, so what the content registered outside it, such as an item of a
// group around the list, stays; that group reads Spare to leave the item
// out until the cell shows a row again. Content in the cell never sees
// true, as it runs only once the cell shows a row. Tracked.
func (cx *Scope) Spare() bool {
	spare := false
	for s := cx; s != nil; s = s.parent {
		if s.park != nil && s.park.spare != nil && s.park.spare.Get() {
			spare = true
		}
	}
	return spare
}

// heldBack returns the parking of s or the nearest owner above it that is parked, or nil.
func (s *Scope) heldBack() *parking {
	for ; s != nil; s = s.parent {
		if s.park != nil && s.park.parked {
			return s.park
		}
	}
	return nil
}

// run recomputes c. Writes during the run are batched, and a write to
// something c already read makes it run again.
func (c *computation) run() {
	c.rt.check()
	if c.rt.aborted {
		return
	}
	if driver.TraceCauses {
		c.rt.noteRun(c.kind)
	}
	var began time.Time
	if devtools.Available && c.rt.dev != nil {
		began = time.Now()
	}
	rt := c.rt
	runTok := rt.beginCompRun(c)
	// The batch covers the disposal too, so a cleanup's write runs nothing before c has run again.
	rt.batch++
	end := c.Scope.BeginWork()
	if end != nil {
		defer func() {
			if end != nil {
				end()
			}
		}()
	}
	disp := rt.beginRerunDisposal(c)
	c.disposeOwned()
	rt.endDisposal(disp)
	c.unlink()
	c.state = clean
	c.notifyNeeded = false
	prevOwner, prevObs := rt.owner, rt.observer
	rt.owner, rt.observer = &c.Scope, c
	changed := false
	rt.guard(&c.Scope, func() {
		if c.effect != nil {
			c.effect()
		} else {
			changed = c.fn()
		}
	})
	if end != nil {
		end()
		end = nil
	}
	// Its own time: what its writes run next, in maybeFlush, is theirs.
	if devtools.Available && rt.dev != nil {
		rt.dev.ran(c, time.Since(began))
	}
	rt.endCompRun(c, runTok)
	rt.batch--
	rt.owner, rt.observer = prevOwner, prevObs
	if changed && c.subs != nil {
		memoTok := rt.beginMemoNotify(runTok)
		for _, r := range c.subs.list {
			r.c.mark(dirty)
		}
		rt.endMemoNotify(memoTok)
	}
	rt.maybeFlush()
}

func (rt *runtime) enqueue(c *computation) {
	if rt.aborted {
		return
	}
	if c.queued {
		return
	}
	c.queued = true
	if c.kind == userEffect {
		rt.user.Push(c)
	} else {
		rt.render.Push(c)
	}
}

func (rt *runtime) maybeFlush() {
	if rt.batch == 0 && !rt.flushing {
		rt.flush()
	}
}

func (rt *runtime) compRunLimit() int {
	if rt.maxCompRuns > 0 {
		return rt.maxCompRuns
	}
	return defaultMaxCompRuns
}

func (rt *runtime) flushRunLimit() int {
	if rt.maxFlushRuns > 0 {
		return rt.maxFlushRuns
	}
	return defaultMaxFlushRuns
}

func (rt *runtime) flush() {
	if rt.aborted || (!rt.render.HasPending() && !rt.user.HasPending()) {
		return
	}
	rt.flushing = true
	began := time.Now()
	rt.flushGen++
	gen := rt.flushGen
	compLimit := rt.compRunLimit()
	flushLimit := rt.flushRunLimit()
	traceStart := max(2, compLimit-cycleTraceCap)
	var trace [cycleTraceCap]*computation
	traceHead, traceLen := 0, 0
	defer func() { rt.flushing = false }()
	for {
		c, ok := rt.render.Pop()
		if !ok {
			c, ok = rt.user.Pop()
		}
		if !ok {
			rt.finishFlush(began)
			return
		}
		c.queued = false
		if c.flushGen != gen {
			c.flushGen = gen
			c.flushRuns = 1
		} else {
			c.flushRuns++
		}
		if int(c.flushRuns) >= traceStart {
			trace[traceHead] = c
			traceHead = (traceHead + 1) % cycleTraceCap
			if traceLen < cycleTraceCap {
				traceLen++
			}
		}
		rt.runs++
		if int(c.flushRuns) > compLimit {
			err := rt.cycleError(c, int(c.flushRuns), compLimit, rt.runs, false, trace[:], traceHead, traceLen)
			rt.abortFlush(c, began, err)
			return
		}
		if rt.runs > flushLimit {
			err := rt.cycleError(c, rt.runs, flushLimit, rt.runs, true, trace[:], traceHead, traceLen)
			rt.abortFlush(c, began, err)
			return
		}
		c.runTop()
	}
}

func (rt *runtime) recordFlushStats(began time.Time, aborted bool) {
	dur := time.Since(began)
	s := &rt.flushStats
	s.Flushes++
	s.Runs += uint64(rt.runs)
	s.LastRuns = rt.runs
	s.MaxRuns = max(s.MaxRuns, rt.runs)
	s.LastDuration = dur
	s.MaxDuration = max(s.MaxDuration, dur)
	rt.render.RecordPeak()
	rt.user.RecordPeak()
	s.PeakRenderCap = rt.render.PeakCap()
	s.PeakUserCap = rt.user.PeakCap()
	if aborted {
		s.CycleAborts++
	}
}

func (rt *runtime) finishFlush(began time.Time) {
	rt.recordFlushStats(began, false)
	if rt.render.FinishFlush() {
		rt.flushStats.Shrinks++
	}
	if rt.user.FinishFlush() {
		rt.flushStats.Shrinks++
	}
	rt.runs = 0
}

func (rt *runtime) abortFlush(culprit *computation, began time.Time, err error) {
	rt.recordFlushStats(began, true)
	rt.resetAbortedComputation(culprit)
	for _, q := range rt.render.Remaining() {
		if q != nil {
			rt.resetAbortedComputation(q)
		}
	}
	for _, q := range rt.user.Remaining() {
		if q != nil {
			rt.resetAbortedComputation(q)
		}
	}
	rt.render.AbortReset()
	rt.user.AbortReset()
	rt.runs = 0
	// Clear flushing before reporting so Catch's failure signal flushes
	// immediately and disposes the failing Try subtree.
	rt.flushing = false
	rt.fail(&culprit.Scope, err)
}

func (rt *runtime) resetAbortedComputation(c *computation) {
	c.queued = false
	c.state = clean
	c.notifyNeeded = false
	c.clearPendingCause()
	markUpstreamMemosNotifyNeeded(c)
}

func markUpstreamMemosNotifyNeeded(c *computation) {
	for _, link := range c.sources {
		m := link.src.comp()
		if m == nil || m.state == clean || m.notifyNeeded {
			continue
		}
		m.notifyNeeded = true
		markUpstreamMemosNotifyNeeded(m)
	}
}

func (rt *runtime) compDiagnosticSite(c *computation) string {
	if site := rt.compSite(c); site != "" {
		return site
	}
	var fn any
	if c.effect != nil {
		fn = c.effect
	} else if c.fn != nil {
		fn = c.fn
	}
	if fn == nil {
		return ""
	}
	pc := reflect.ValueOf(fn).Pointer()
	if f := goruntime.FuncForPC(pc); f != nil {
		file, line := f.FileLine(f.Entry())
		if file != "" && line > 0 {
			return fileSite(file, line)
		}
		return f.Name()
	}
	return ""
}

func (rt *runtime) compLabel(c *computation) string {
	kind := compKindName(c.kind)
	if site := rt.compDiagnosticSite(c); site != "" {
		return kind + " " + site
	}
	return kind
}

func (rt *runtime) cycleError(c *computation, runs, limit, totalRuns int, budgetExceeded bool, trace []*computation, head, count int) *CycleError {
	var chain []string
	if count > 0 {
		ordered := make([]*computation, count)
		start := (head - count + len(trace)) % len(trace)
		for i := range count {
			ordered[i] = trace[(start+i)%len(trace)]
		}
		from := 0
		for i := len(ordered) - 2; i >= 0; i-- {
			if ordered[i] == c {
				from = i
				break
			}
		}
		chain = make([]string, 0, len(ordered)-from)
		for _, item := range ordered[from:] {
			chain = append(chain, rt.compLabel(item))
		}
	}
	return &CycleError{
		Kind:           compKindName(c.kind),
		Site:           rt.compDiagnosticSite(c),
		Runs:           runs,
		Limit:          limit,
		TotalRuns:      totalRuns,
		BudgetExceeded: budgetExceeded,
		Chain:          chain,
	}
}

// runTop brings c's stale owners up to date first, outermost first, so a
// branch about to be disposed does not run.
func (c *computation) runTop() {
	slow := false
	for s := c.parent; s != nil && !slow; s = s.parent {
		slow = s.comp != nil && s.comp.state != clean || s.park != nil && (s.park.parked || s.park.guard != nil && s.park.guard.state != clean)
	}
	if !slow {
		c.update()
		return
	}
	// Outermost first: stale owners run before what they own, and a list's guard before its cells. A computation in a cell the guard leaves spare waits with the cell.
	var path []*Scope
	for s := c.parent; s != nil; s = s.parent {
		if s.comp != nil && s.comp.state != clean || s.park != nil {
			path = append(path, s)
		}
	}
	for _, s := range slices.Backward(path) {
		if p := s.park; p != nil {
			if p.guard != nil && p.guard.state != clean {
				p.guard.update()
			}
			if p.parked {
				if !c.Disposed() && c.state != clean {
					p.deferred = append(p.deferred, c)
				}
				return
			}
		}
		if s.comp != nil && s.comp.state != clean {
			s.comp.update()
		}
	}
	c.update()
}

// subscribers are a source's readers, each with the source's index in
// the reader's sources.
type subscribers struct {
	list []readerLink
}

// sourceLink is a source a computation read and its index in the
// source's readers; readerLink a computation reading a source and the
// source's index in the computation's sources. One slice of pairs a side
// keeps the graph to half the objects of a slice of each.
type (
	sourceLink struct {
		src source
		at  int
	}
	readerLink struct {
		c  *computation
		at int
	}
)

// remove takes out the reader at i, moving the last one into its place.
func (s *subscribers) remove(i int) {
	last := len(s.list) - 1
	if i != last {
		moved := s.list[last]
		s.list[i] = moved
		moved.c.sources[moved.at].at = i
	}
	s.list[last] = readerLink{}
	s.list = s.list[:last]
}

func (rt *runtime) track(src source, subs *subscribers) {
	c := rt.observer
	// A disposed computation never runs again, so nothing would take out a link it made (#997).
	if c == nil || c.Disposed() {
		return
	}
	for _, s := range c.sources {
		if s.src == src {
			return
		}
	}
	c.sources = append(c.sources, sourceLink{src, len(subs.list)})
	subs.list = append(subs.list, readerLink{c, len(c.sources) - 1})
}

// Signal is a value computations subscribe to by reading it.
type Signal[T any] struct {
	signalCausal
	rt    *runtime
	value T
	equal func(a, b T) bool
	subs  subscribers
}

// NewSignal returns a signal holding v. Setting an equal value does
// nothing.
func NewSignal[T comparable](cx *Scope, v T) *Signal[T] {
	cx.rt.check()
	s := &Signal[T]{rt: cx.rt, value: v, equal: func(a, b T) bool { return a == b }}
	if devtools.Available && cx.rt.dev != nil {
		devSignal(cx.devOwner(), s)
	}
	return s
}

// NewSignalFunc returns a signal holding v that compares values with
// equal; with a nil equal every Set notifies, as slices and maps need.
func NewSignalFunc[T any](cx *Scope, v T, equal func(a, b T) bool) *Signal[T] {
	cx.rt.check()
	s := &Signal[T]{rt: cx.rt, value: v, equal: equal}
	if devtools.Available && cx.rt.dev != nil {
		devSignal(cx.devOwner(), s)
	}
	return s
}

// Get returns the value and subscribes the running computation to it.
// Must be called on the graph's goroutine; capture snapshots before spawning
// background work and hand updates back through Scope.Post.
func (s *Signal[T]) Get() T {
	s.rt.check()
	s.rt.track(s, &s.subs)
	return s.value
}

// GetUntracked returns the value without subscribing.
// Must be called on the graph's goroutine.
func (s *Signal[T]) GetUntracked() T {
	s.rt.check()
	return s.value
}

// seed sets the initial value before the signal has any subscribers, without
// recording a reactive write or scheduling a flush.
func (s *Signal[T]) seed(v T) { s.value = v }

// Set stores v and schedules the computations that read the signal.
// Must be called on the graph's goroutine; use Scope.Post from other goroutines.
func (s *Signal[T]) Set(v T) {
	s.rt.check()
	s.set(v)
}

func (s *Signal[T]) set(v T) {
	if s.equal != nil && s.equal(s.value, v) {
		return
	}
	s.value = v
	rt := s.rt
	if driver.TraceCauses {
		rt.noteWrite()
	}
	writeTok := rt.beginSignalWrite(&s.signalCausal)
	rt.batch++
	for _, r := range s.subs.list {
		r.c.mark(dirty)
	}
	rt.endSignalWrite(writeTok)
	rt.batch--
	rt.maybeFlush()
}

// Update sets the value fn returns for the current one.
// Must be called on the graph's goroutine; use Scope.Post from other goroutines.
func (s *Signal[T]) Update(fn func(T) T) { s.rt.check(); s.set(fn(s.value)) }

func (s *Signal[T]) readers() *subscribers { return &s.subs }
func (s *Signal[T]) refresh()              {}
func (s *Signal[T]) comp() *computation    { return nil }

// Memo caches a computed value and notifies its readers only when the
// value changes.
type Memo[T any] struct {
	c     *computation
	value T
	equal func(a, b T) bool
}

// NewMemo returns a memo of fn, computed now and again when what fn read
// changes.
func NewMemo[T comparable](cx *Scope, fn func() T) *Memo[T] {
	return newMemo(cx, fn, func(a, b T) bool { return a == b })
}

// NewMemoFunc returns a memo that compares values with equal; with a nil
// equal every computation notifies.
func NewMemoFunc[T any](cx *Scope, fn func() T, equal func(a, b T) bool) *Memo[T] {
	return newMemo(cx, fn, equal)
}

func newMemo[T any](cx *Scope, fn func() T, equal func(a, b T) bool) *Memo[T] {
	m := &Memo[T]{equal: equal}
	first := true
	m.c = newComputation(cx.current(), memoKind, func() bool {
		v := fn()
		if !first && m.equal != nil && m.equal(m.value, v) {
			return false
		}
		first = false
		m.value = v
		return true
	})
	m.c.subs = &subscribers{}
	if devtools.Available {
		if d := m.c.rt.dev; d != nil {
			d.memo(m.c, func() string { return fmt.Sprint(any(m.value)) })
		}
	}
	m.c.run()
	return m
}

// Get returns the value, recomputing it first if needed, and subscribes
// the running computation to it. Must be called on the graph's goroutine.
func (m *Memo[T]) Get() T {
	m.c.rt.check()
	m.refresh()
	m.c.rt.track(m, m.c.subs)
	return m.value
}

// GetUntracked returns the up-to-date value without subscribing.
// Must be called on the graph's goroutine.
func (m *Memo[T]) GetUntracked() T {
	m.c.rt.check()
	m.refresh()
	return m.value
}

func (m *Memo[T]) readers() *subscribers { return m.c.subs }
func (m *Memo[T]) comp() *computation    { return m.c }
func (m *Memo[T]) refresh() {
	if m.c.state != clean {
		m.c.update()
	}
}
