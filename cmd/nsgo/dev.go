package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// session is how dev builds and shows one target. start runs after each successful build and returns the running app; close, when set, cleans up session-wide resources such as an automation browser when dev ends.
type session struct {
	build   func(ctx context.Context, p *project) error
	start   func(ctx context.Context, p *project) (app, error)
	watch   func(*project) string // additional inputs the target packages
	close   func()                // releases a target that lives across rebuilds
	overlap bool                  // start the next process and wait for first-frame readiness before stopping the old one
}

// app is one started dev app. stop ends it, and wait returns once it has
// exited, reporting a failure. The web target only serves, so its wait is
// nil.
type app struct {
	stop func()
	wait func(context.Context) error
}

// devOptions are nsgo dev's flags that do not name a value in the project.
// The rest of the flags have replaced nsgo.yaml's values already, and apply
// replaces them again after each reload.
type devOptions struct {
	apply       func(*project)
	port        int    // the dev server's, which the web target is served from
	host        string // the dev server's bind address; empty listens on every interface
	open        bool   // whether to open the web target in the browser
	androidHost bool   // runs the Go side of an Android app on this machine
	device      string // the iPhone, simulator or Android device to run on
	team        string // the Apple developer team the iOS target signs with
	release     bool   // build as nsgo build does, for measuring

	debug     bool // run a native desktop app under Delve
	debugger  *devDebugger
	trace     bool // print the running app's commits
	profile   devProfileOptions
	highlight bool // outline what the running app's commits changed
	devtools  bool // open DevTools for the running app
	// automation lets tools drive the running app (automation.go); hub relays their requests.

	automation bool
	hub        *automationHub
	layout     string // what DevTools' layout audit starts showing (layoutFlag)
	fps        bool   // show the performance monitor: --nsgo-fps
	lang       string // the locale to run the app in: --nsgo-lang
	clip       string // the URL the App Clip opens from, run in the app's place
	server     *devServer
	nativeDir  string // the native desktop session's window state and Windows build directories
	services   bool   // whether to run nsgo.yaml's dev.services and give the apps dev.env, -services
	preview    *previewSession
}

// automationSupported reports whether nsgo dev -automation drives target on hostOS.
func automationSupported(target, hostOS string) bool {
	return automationTargetError(target, hostOS, false) == nil
}

// dev builds and runs the app, with a dev server its builds connect to: a failed build shows over the app, and Command or Control+R in the app, outside the browser, builds and starts it again unless the app binds the key itself, with OnKey or an enabled item of its application menu (internal/dev's Wrap). It exits once the app does. With nsgo.yaml's hot reload it watches Go sources, embedded files, go.mod, nsgo.yaml and catalogs, and keeps the running app when a build fails; the files a plugin reloads itself, such as a TSX app's, it hands to the plugin without a Go build. After each Go build it runs the plugins' Built hook, for what editors read.
func dev(ctx context.Context, p *project, opts devOptions) error {
	if opts.debug {
		if err := checkDevDebug(p, opts); err != nil {
			return err
		}
		d, err := newDevDebugger(p)
		if err != nil {
			return err
		}
		opts.debugger = d
		defer os.RemoveAll(d.root)
	}
	if opts.automation {
		if err := automationTargetError(p.Dev.Target, runtime.GOOS, opts.release); err != nil {
			return err
		}
		if p.Dev.Target == "web" {
			if _, err := findBrowser(); err != nil {
				return err
			}
		}
	}
	appProject := p
	if opts.preview != nil {
		config := *p
		config.Dir = opts.preview.projectDir
		appProject = &config
	}
	profile, err := opts.profile.forProject(appProject, opts.release)
	if err != nil {
		return err
	}
	p.prepareDev(opts)
	// The services start before the dev server, so a server of the app's on the dev server's port takes it and the dev server the next free one.
	var services *devServices
	defer func() { services.stop() }()
	if opts.services {
		if services, err = startDevServices(ctx, p); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
	if p.Dev.Target == "native" {
		captureFrame := !opts.release && (runtime.GOOS == "darwin" || runtime.GOOS == "windows" || runtime.GOOS == "linux")
		stageWindows := runtime.GOOS == "windows" && opts.debugger == nil
		if captureFrame || stageWindows {
			dir, err := os.MkdirTemp("", "nsgo-dev-native-")
			if err != nil && stageWindows {
				return fmt.Errorf("prepare Windows dev builds: %w", err)
			}
			if err == nil {
				opts.nativeDir = dir
				defer os.RemoveAll(dir)
			}
		}
	}
	srv, err := startDevServer(opts.host, opts.port)
	if err != nil {
		return err
	}
	defer srv.close()
	srv.dir = appProject.Dir
	srv.setTarget(p.Dev.Target)
	opts.server = srv
	if opts.services {
		srv.setAppEnv(devServiceEnv(p.Dev.Env))
	}
	if profile.kind != "" {
		srv.mu.Lock()
		srv.profile = &devProfile{opts: profile}
		srv.mu.Unlock()
	}
	if opts.automation {
		if ip := srv.addr.IP; !ip.IsUnspecified() && !ip.IsLoopback() {
			return errors.New("-automation needs a loopback listener; omit -host or use a loopback address")
		}
		hub, err := newAutomationHub(srv, p.Dev.Target)
		if err != nil {
			return err
		}
		if err := hub.writeSession(p.Dir); err != nil {
			return err
		}
		defer hub.removeSession()
		appConsole.teeTo(hub.log)
		defer appConsole.teeTo(nil)
		opts.hub = hub
	}
	s, err := sessionFor(p, opts)
	if err != nil {
		return err
	}
	if s.close != nil {
		defer s.close()
	}

	proc := devRunningProcess{stop: func() {}}
	defer func() { proc.stop() }()
	header(p.Name, p.Version, "dev "+p.Dev.Target)
	if p.Dev.Target == "android" {
		warnAndroidRuntimeDrift(ctx, p)
	}
	if opts.devtools {
		url := srv.pageURL(srv.url(), "/_nsgo/devtools/")
		note("DevTools %s", link(url))
		if opts.open {
			srv.open(url, p.cache("dev"))
		}
	}
	first, started, hinted := true, false, false
	reloadCycle := 0
	trigger := devReloadTrigger{kind: "initial", detectedAt: time.Now(), settledAt: time.Now()}
	var prevGraph *devGraphSnapshot
	headerCache := map[fileStatKey]string{}
	for {
		buildBegan := time.Now()
		progress := begin("building %s", p.Dev.Target)
		if opts.hub != nil {
			opts.hub.setBuilding(true)
		}
		var (
			pkgs       []goPackage
			dirs       []string
			globs      []string
			watched    []*watchedPlugin
			catalogErr error
		)
		reusedGraph := false
		if prevGraph != nil && prevGraph.canReuse(p, opts, s, headerCache) {
			reusedGraph = true
			pkgs = prevGraph.pkgs
			dirs = prevGraph.dirs
			globs = prevGraph.globs
			watched = prevGraph.watched
			p.devPackages = prevGraph.pkgs
			p.devListedPackages = prevGraph.listedPkgs
			p.devListedKey = prevGraph.listedKey
		} else {
			p.devPackages = nil
			p.devListedPackages = nil
			p.devListedKey = ""
			// The catalogs' code first, which the build and the files watched
			// may need. One listing serves both, listed again when the
			// catalogs' new code may import more.
			stage(ctx, "generating catalogs")
			if opts.preview != nil {
				catalogErr = opts.preview.writeHost(ctx, p, opts.lang)
			}
			if catalogErr == nil {
				pkgs, catalogErr = p.appPackages(ctx, ".")
			}
			if catalogErr == nil {
				var wrote bool
				if wrote, catalogErr = p.writeCatalogs(ctx, pkgs, false); wrote {
					pkgs, _ = p.appPackages(ctx, ".")
				}
			}
			p.devPackages = pkgs
			stage(ctx, "finding sources")
			dirs, globs = sourceDirs(p.Dir, pkgs), embedGlobs(pkgs)
			// The commands the desktop packages hold rebuild them too.
			for _, c := range p.Commands {
				if cmdPkgs, err := p.appPackages(ctx, c.Package); err == nil {
					dirs = append(dirs, sourceDirs(p.Dir, cmdPkgs)...)
					globs = append(globs, embedGlobs(cmdPkgs)...)
				}
			}

			if p.Dev.Target == "android" {
				for _, path := range p.Android.Classes {
					dirs = append(dirs, p.resolve(path))
				}
			}
			if opts.preview != nil {
				dirs = append(dirs, opts.preview.source, opts.preview.projectDir, moduleRootOf(opts.preview.source))
			}
			if p.Web.Host != "" {
				dirs = append(dirs, p.resolve(p.Web.Host))
			}
			if hasCatalogs(p.I18n.Dir) {
				dirs = append(dirs, p.I18n.Dir)
			}
			dirs, watched = p.pluginWatches(ctx, dirs)
		}
		goFP := scan(dirs) + embedMatches(globs)
		scanBuild := func() string {
			files := scan(dirs) + embedMatches(globs)
			if s.watch != nil {
				files += s.watch(p)
			}
			return files
		}
		fingerprint := goFP
		if s.watch != nil {
			fingerprint += s.watch(p)
		}
		p.devGoFingerprint = goFP
		p.devBuildMode = ""
		err = catalogErr
		if opts.debugger != nil {
			opts.debugger.buildDir = ""
			if err == nil {
				err = opts.debugger.nextBuild()
			}
		}
		if err == nil {
			err = s.build(ctx, p)
		}
		buildDur := time.Since(buildBegan)
		buildMode := p.devBuildMode
		if buildMode == "" {
			buildMode = "full"
		}
		if err == nil {
			if reusedGraph {
				prevGraph.refreshStats(dirs, p, s)
			} else if opts.preview == nil && len(p.Commands) == 0 && len(p.Android.Classes) == 0 && p.Web.Host == "" {
				prevGraph = newDevGraphSnapshot(p, s, pkgs, dirs, globs, watched, headerCache)
			} else {
				prevGraph = nil
			}
		} else if !reusedGraph {
			prevGraph = nil
		}
		if err != nil && opts.debugger != nil {
			os.RemoveAll(opts.debugger.buildDir)
		}
		if opts.hub != nil {
			opts.hub.setBuilding(false)
		}
		detectDur := max(trigger.settledAt.Sub(trigger.detectedAt), 0)
		switch {
		case ctx.Err() != nil:
			progress.fail()
			return nil
		case err != nil && first && !p.hotReload():
			progress.fail()
			return err
		case err != nil:
			progress.fail()
			counts := srv.stateCounts()
			if started {
				reloadCycle++
			}
			srv.recordReload(devReloadMetrics{
				Cycle:           reloadCycle,
				Trigger:         trigger.kind,
				Target:          p.Dev.Target,
				BuildMode:       buildMode,
				GraphReused:     reusedGraph,
				Outcome:         "build-error",
				DetectMs:        detectDur.Milliseconds(),
				BuildMs:         buildDur.Milliseconds(),
				TotalMs:         time.Since(trigger.detectedAt).Milliseconds(),
				StateKeys:       counts.Total,
				WindowStateKeys: counts.Window,
				NavStateKeys:    counts.Nav,
				KeptStateKeys:   counts.Kept,
			})
			srv.send("error", strings.TrimSpace(err.Error()))
			report(err)
			detail("waiting for changes")
		default:
			progress.done(fmt.Sprintf("built %s", p.Dev.Target), "")
			reloadNow := started
			if reloadNow {
				reloadCycle++
			}
			var handoffDur time.Duration
			if reloadNow && p.Dev.Target != "web" && !opts.release {
				// Ask the running app to flush any pending DevKeep / Nav / window
				// state before restarting so the next process restores the latest state.
				handoffStart := time.Now()
				srv.prepareHandoff(ctx, 300*time.Millisecond)
				handoffDur = time.Since(handoffStart)
			}
			overlap := reloadNow && s.overlap
			readsBefore := srv.stateReadCount()
			// The web target only serves unless -automation starts its own browser; the others start an app, which may boot, install and launch on a device first.
			var starting *Step
			if p.Dev.Target != "web" || (opts.automation && !started) {
				starting = begin("starting the app")
			}
			ho := handoffDevProcess(ctx, proc, overlap, 2*time.Second, srv.beginReady, func(ctx context.Context) (app, error) {
				return s.start(ctx, p)
			})
			proc = ho.proc
			started = ho.started
			if ho.err != nil {
				if starting != nil {
					starting.fail()
				}
				if opts.debugger != nil && !ho.rolledBack {
					return ho.err
				}
				if ho.rolledBack {
					srv.send("error", strings.TrimSpace(ho.err.Error()))
					fail("reload failed (kept previous run): %v", ho.err)
				} else {
					fail("run failed: %v", ho.err)
				}
			} else {
				if starting != nil {
					starting.done("started the app", "")
				}
				if !hinted && p.hotReload() {
					detail("watching for changes · Control+C stops")
					hinted = true
				}
				srv.send("ok", "")
				if reloadNow {
					srv.send("reload", "")
				}
				// What editors read, such as a TSX app's types, which a Go
				// build may have registered more of.
				p.pluginsBuilt(ctx)
			}
			counts := srv.stateCounts()
			metrics := devReloadMetrics{
				Cycle:           reloadCycle,
				Trigger:         trigger.kind,
				Target:          p.Dev.Target,
				BuildMode:       buildMode,
				GraphReused:     reusedGraph,
				Overlap:         overlap,
				Outcome:         ho.outcome,
				DetectMs:        detectDur.Milliseconds(),
				BuildMs:         buildDur.Milliseconds(),
				HandoffMs:       handoffDur.Milliseconds(),
				StartMs:         ho.startDur.Milliseconds(),
				ReadyMs:         ho.readyDur.Milliseconds(),
				TotalMs:         time.Since(trigger.detectedAt).Milliseconds(),
				StateKeys:       counts.Total,
				WindowStateKeys: counts.Window,
				NavStateKeys:    counts.Nav,
				KeptStateKeys:   counts.Kept,
				StateRestored:   srv.lastRestoredStateCount(readsBefore),
			}
			srv.recordReload(metrics)
			if reloadNow {
				detail("%s", formatReloadSummary(metrics))
			}
		}
		first = false
		nextTrigger, reason := waitForChange(ctx, p, srv, scanBuild, watched, fingerprint, proc.exited)
		if reason != nil {
			return *reason
		}
		trigger = nextTrigger
		// The flags and the rest of nsgo.yaml may have changed too.
		loadNext := func() (*project, error) { return load(p.Dir) }
		if opts.preview != nil {
			loadNext = opts.preview.project
		}
		if next, err := loadNext(); err == nil {
			opts.apply(next)
			if err := checkDevDebug(next, opts); err != nil {
				warn("%v", err)
			} else {
				next.prepareDev(opts)
				if opts.services {
					services = reloadDevServices(ctx, services, p, next)
					srv.setAppEnv(devServiceEnv(next.Dev.Env))
				}
				*p = *next
			}
		} else {
			warn("%v", err)
		}
	}
}

// automationTargetError reports why nsgo dev -automation cannot drive target on goos, or nil when it can.
func automationTargetError(target, goos string, release bool) error {
	if release {
		return errors.New("-automation drives dev builds; -release builds what users run")
	}
	if target == "web" {
		return nil
	}
	if target == "android" {
		return nil
	}
	if _, ok := miniProgramPlatformOf(target); ok {
		return nil
	}
	if goos == "windows" && target == "native" {
		return nil
	}
	switch goos {
	case "darwin":
		switch target {
		case "native", "ios", "tvos", "watchos", "ios_simulator", "tvos_simulator", "watchos_simulator":
			return nil
		}
	case "linux":
		if target == "native" {
			return nil
		}
	}
	return errors.New("-automation drives macOS, Windows, Linux, Android, the web, mini programs and Apple devices and simulators so far: use -target android, web, miniprogram_wechat, miniprogram_qq, miniprogram_alipay or miniprogram_douyin, run it on Windows or Linux with -target native, or on a Mac with -target native, ios, tvos, watchos, ios_simulator, tvos_simulator or watchos_simulator (docs/roadmap.md, Automation)")
}

// checkDevAutomation reports why nsgo dev -automation cannot drive target on goos, or nil when it can.
func checkDevAutomation(target, goos string, release bool) error {
	return automationTargetError(target, goos, release)
}

// prepareDev sets what dev's builds carry: the dev client, -trace's commits, -highlight's outlines, -layout's audit, -automation's agent and the dev icons; -release strips them as nsgo build does.
func (p *project) prepareDev(opts devOptions) {
	p.Release, p.devClient, p.devTrace, p.devHighlight, p.devDevtools, p.devAutomation = opts.release, true, opts.trace, opts.highlight, opts.devtools, opts.automation
	p.devLayout = opts.layout

	p.devDebug = opts.debug
	p.devProfile = opts.profile.kind != ""
	p.useDevIcons()
}

// appFlags are the engine's flags dev starts the app with: -fps's
// --nsgo-fps and -lang's --nsgo-lang.
func (o devOptions) appFlags() []string {
	var flags []string
	if o.fps {
		flags = append(flags, "--nsgo-fps")
	}
	// The preview uses -lang as its initial locale, then restores the
	// locale picked in its own controls on subsequent starts.
	if o.lang != "" && o.preview == nil {
		flags = append(flags, "--nsgo-lang="+o.lang)
	}
	return flags
}

// waitForChange returns a reload trigger and a nil error once dev should build
// again: a reload asked for, or with hot reload a watched file changed. It
// returns the error dev ends with when the run is over: ctx done, or the app exited.
//
// A change of the files a plugin reloads alone builds no Go: the plugin
// gives the running apps what changed (reloadPlugin).
func waitForChange(ctx context.Context, p *project, srv *devServer, scanBuild func() string, watched []*watchedPlugin, fingerprint string, exited chan error) (devReloadTrigger, *error) {
	tick := time.NewTicker(75 * time.Millisecond)
	defer tick.Stop()
	last := make([]string, len(watched))
	for i, w := range watched {
		last[i] = scan(w.files)
	}
	for {
		select {
		case <-ctx.Done():
			var none error
			return devReloadTrigger{}, &none
		case <-srv.reloads:
			now := time.Now()
			return devReloadTrigger{kind: "manual", detectedAt: now, settledAt: now}, nil
		case err := <-exited:
			return devReloadTrigger{}, &err
		case <-tick.C:
			if !p.hotReload() {
				continue
			}
			if scanBuild() != fingerprint {
				detected := time.Now()
				// Let the editor finish writing.
				time.Sleep(25 * time.Millisecond)
				return devReloadTrigger{kind: "file", detectedAt: detected, settledAt: time.Now()}, nil
			}
			for i, w := range watched {
				if now := scan(w.files); now != last[i] {
					last[i] = settled(w.files, now)
					if changed := w.changed(); len(changed) > 0 {
						p.reloadPlugin(ctx, srv, w, changed)
					}
				}
			}
		}
	}
}

// settled waits until the files listed stop changing, as an editor or a
// copy writes them, and returns their fingerprint then.
func settled(files []string, last string) string {
	for range 20 {
		time.Sleep(100 * time.Millisecond)
		now := scan(files)
		if now == last {
			break
		}
		last = now
	}
	return last
}

// devServer is what dev's builds connect to: it streams build results to the apps and pages it started, takes their reload requests and the commits -trace prints, and serves the web target. It answers only requests that name it by an address or this machine's name (ownHost), and, but for the pages' files, carry the run's token (handle).
type devServer struct {
	addr    *net.TCPAddr
	srv     *http.Server
	mux     *http.ServeMux
	reloads chan struct{}
	// token is the run's, which the apps get with their dev server's address and the pages in their address's fragment (pageURL).
	token string

	mu      sync.Mutex
	clients map[chan string]bool
	// pages are the DevTools pages following the app's messages, and dir the app's directory, which their relative sites (a TSX file's) are in.
	pages map[chan string]bool
	dir   string
	last  string // the last error event, for apps that connect later
	files string
	// plugins are the files each plugin's last reload has the server serve, by plugin and name.
	plugins map[string]map[string]string
	// profile is the active runtime capture, set before the app starts.
	profile *devProfile
	// hub relays nsgo dev -automation's requests over the app's DevTools stream, nil without -automation.
	hub *automationHub
	// state keeps dev-only serializable values (core.DevKeep, base.NewNav and window snapshots) across restarts of this dev session.
	state            map[string]json.RawMessage
	stateReads       int
	stateWrites      int
	lastStateRestore int
	// handoffs and readies synchronize restart state flushes and first-frame overlap readiness.
	handoffs map[string]chan struct{}
	readies  map[string]chan struct{}
	nextID   uint64
	readyID  string
	// target, lastReload and reloadHistory record edit-to-visible latency metrics for /_nsgo/metrics.
	target        string
	lastReload    *devReloadMetrics
	reloadHistory []devReloadMetrics
	// opened are the files open wrote, which close removes.
	opened []string
	// appEnv is dev.env as NAME=value, which the apps dev starts on this machine get; it changes with nsgo.yaml.
	appEnv []string
}

// setAppEnv sets the dev.env the next app started gets.
func (s *devServer) setAppEnv(env []string) {
	s.mu.Lock()
	s.appEnv = env
	s.mu.Unlock()
}

// appEnvironment is the dev.env the next app started gets, none without a dev server.
func (s *devServer) appEnvironment() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.appEnv)
}

// setPluginFiles keeps the files a plugin's latest reload gave, which /_nsgo/plugin/<name>/ serves.
func (s *devServer) setPluginFiles(name string, files map[string]string) {
	s.mu.Lock()
	if s.plugins == nil {
		s.plugins = map[string]map[string]string{}
	}
	s.plugins[name] = files
	s.mu.Unlock()
}

// startDevServer listens on host and port, or the next free port on that
// host; 0 takes any port and an empty host listens on all interfaces.
func startDevServer(host string, port int) (*devServer, error) {
	bind := net.JoinHostPort(host, strconv.Itoa(port))
	addr, err := net.ResolveTCPAddr("tcp", bind)
	if err != nil {
		return nil, fmt.Errorf("resolve dev server address: %w", err)
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	var ln *net.TCPListener
	for ; addr.Port <= min(port+100, 65535); addr.Port++ {
		if ln, err = net.ListenTCP("tcp", addr); err == nil || port == 0 {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("listen for the dev server at %s: %w", bind, err)
	}
	s := &devServer{addr: ln.Addr().(*net.TCPAddr), mux: http.NewServeMux(), reloads: make(chan struct{}, 1), token: token,
		clients: map[chan string]bool{}, pages: map[chan string]bool{},
		state: map[string]json.RawMessage{}, handoffs: map[string]chan struct{}{}, readies: map[string]chan struct{}{}}
	s.handle("/_nsgo/events", s.events)
	s.handle("/_nsgo/profile", s.serveProfile)
	s.handle("/_nsgo/state", s.serveState)
	s.handle("/_nsgo/handoff", s.serveHandoff)
	s.handle("/_nsgo/ready", s.serveReady)
	s.handle("/_nsgo/metrics", s.serveMetrics)
	s.serveDevTools()
	s.handle("/_nsgo/plugin/", s.servePluginFile)
	s.handle("/_nsgo/reload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST to reload", http.StatusMethodNotAllowed)
			return
		}
		s.reload()
	})
	// A traced app's commits, printed as the app's output is.
	s.handle("POST /_nsgo/trace", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(&appConsole, r.Body)
	})
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		files := s.files
		s.mu.Unlock()
		if files == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		webFiles(files).ServeHTTP(w, r)
	})
	s.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ownHost(r.Host) {
			http.Error(w, "nsgo dev answers requests for this machine's addresses and name only", http.StatusForbidden)
			return
		}
		s.mux.ServeHTTP(w, r)
	})}
	go s.srv.Serve(ln)
	return s, nil
}

// tokenHeader carries the run's token on the apps' requests; pages, whose EventSource sends no header, put it in the query as nsgo-token.
const tokenHeader = "X-NSGo-Token"

// newToken returns 32 random bytes in hex.
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// tokenIs reports whether got is want, in constant time.
func tokenIs(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// handle serves pattern with h for requests carrying the run's token alone: whatever reads the app's state, the build's or the project's, or changes them.
func (s *devServer) handle(pattern string, h http.HandlerFunc) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get(tokenHeader)
		if token == "" {
			token = r.URL.Query().Get("nsgo-token")
		}
		if !tokenIs(token, s.token) {
			http.Error(w, "nsgo dev's token is needed: open the address nsgo dev prints", http.StatusUnauthorized)
			return
		}
		h(w, r)
	})
}

// ownHost reports whether a request's Host names this server: an IP address, which no site can point its own name at, localhost, or this machine's name, as Bonjour gives it with .local too. Any other name may be a site's whose address was pointed at this machine to reach the server from its pages.
func ownHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ip, _, _ := strings.Cut(strings.Trim(host, "[]"), "%"); net.ParseIP(ip) != nil || host == "localhost" {
		return true
	}
	name, err := os.Hostname()
	if err != nil || name == "" {
		return false
	}
	name = strings.TrimSuffix(strings.ToLower(name), ".local")
	return host == name || host == name+".local"
}

func (s *devServer) close() {
	s.srv.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.opened {
		os.Remove(f)
	}
}

// open shows the page at url, one of pageURL's, in the user's browser (openPage), writing what it may need to in dir.
func (s *devServer) open(url, dir string) {
	cmd, file, err := openPage(url, dir)
	if err == nil {
		if file != "" {
			s.mu.Lock()
			s.opened = append(s.opened, file)
			s.mu.Unlock()
		}
		err = cmd.Start()
	}
	if err != nil {
		warn("could not open the browser: %v", err)
		return
	}
	go cmd.Wait()
}

func (s *devServer) reload() {
	select {
	case s.reloads <- struct{}{}:
	default:
	}
}

// serve serves dir at the server's root, for the web target.
func (s *devServer) serve(dir string) {
	s.mu.Lock()
	s.files = dir
	s.mu.Unlock()
}

// url is the server's address on this machine.
func (s *devServer) url() string {
	if s.addr.IP.IsUnspecified() {
		return s.urlAt("127.0.0.1")
	}
	return (&neturl.URL{Scheme: "http", Host: s.addr.String()}).String()
}

func (s *devServer) urlAt(host string) string {
	return "http://" + net.JoinHostPort(host, strconv.Itoa(s.addr.Port))
}

// pageURL is the address of a page the server serves at base, as url or one of lanURLs, and path, with the run's token in its fragment, which the page reads and no request carries.
func (s *devServer) pageURL(base, path string) string {
	return base + path + "#nsgo-token=" + s.token
}

// lanURLs are the addresses phones can reach. A specific bind address excludes all other addresses; a wildcard bind gives the outbound IPv4 address first.
func (s *devServer) lanURLs() []string {
	switch {
	case s.addr.IP.IsLoopback():
		return nil
	case !s.addr.IP.IsUnspecified():
		return []string{s.url()}
	}
	var ips []net.IP
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ip, ok := a.(*net.IPNet); ok && !ip.IP.IsLoopback() && ip.IP.To4() != nil && ip.IP.IsPrivate() {
			ips = append(ips, ip.IP)
		}
	}
	if out := outboundIP(); out != nil {
		if i := slices.IndexFunc(ips, out.Equal); i > 0 {
			ips = append(append([]net.IP{ips[i]}, ips[:i]...), ips[i+1:]...)
		}
	}
	out := make([]string, len(ips))
	for i, ip := range ips {
		out[i] = s.urlAt(ip.String())
	}
	return out
}

// outboundIP is the address the machine sends from to other hosts, as its default route goes; a UDP socket connects without sending anything. Nil without a route.
func outboundIP() net.IP {
	c, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return nil
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP
	}
	return nil
}

// send tells every client kind: "error" with a failed build's output,
// "ok" once a build succeeds, "reload" for web pages to load it,
// "devtools" with a DevTools page's command for the app, and a plugin's
// name with one of its events, such as nsgo-tsx's with an entry whose new
// bundle /_nsgo/plugin/tsx/<entry> serves.
func (s *devServer) send(kind, text string) {
	msg := kind
	switch {
	case kind == "error":
		msg += " " + strconv.Quote(text)
	case text != "":
		msg += " " + text
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "error":
		s.last = msg
	case "ok":
		s.last = ""
	}
	for ch := range s.clients {
		select {
		case ch <- msg:
		default:
		}
	}
}

// servePluginFile serves /_nsgo/plugin/<name>/<file>: a file the plugin's latest reload gave.
func (s *devServer) servePluginFile(w http.ResponseWriter, r *http.Request) {
	name, file, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/_nsgo/plugin/"), "/")
	s.mu.Lock()
	content, ok := s.plugins[name][file]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	io.WriteString(w, content)
}

// devStateLimit is the most one /_nsgo/state POST may carry, as the app's devStateLimit (internal/dev/state.go), which posts larger state in several.
const devStateLimit = 4 << 20

// serveState keeps dev-only serializable values (core.DevKeep and base.NewNav)
// in memory for the life of this nsgo dev session.
func (s *devServer) serveState(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		snap := make(map[string]json.RawMessage, len(s.state))
		for k, v := range s.state {
			snap[k] = append(json.RawMessage(nil), v...)
		}
		s.stateReads++
		s.lastStateRestore = len(snap)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
	case http.MethodPost:
		var incoming map[string]json.RawMessage
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, devStateLimit)).Decode(&incoming); err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				http.Error(w, fmt.Sprintf("state over %d bytes", devStateLimit), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "invalid state JSON", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		if s.state == nil {
			s.state = map[string]json.RawMessage{}
		}
		for k, v := range incoming {
			if k == "" || len(v) == 0 {
				continue
			}
			s.state[k] = append(json.RawMessage(nil), v...)
		}
		s.stateWrites++
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		var keys []string
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&keys); err != nil {
			http.Error(w, "invalid state JSON", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		for _, k := range keys {
			delete(s.state, k)
		}
		s.stateWrites++
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "GET, POST or DELETE state", http.StatusMethodNotAllowed)
	}
}

func (s *devServer) serveHandoff(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST to acknowledge handoff", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	s.mu.Lock()
	if ch, ok := s.handoffs[id]; ok {
		delete(s.handoffs, id)
		close(ch)
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *devServer) serveReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST to signal readiness", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	s.mu.Lock()
	if ch, ok := s.readies[id]; ok {
		delete(s.readies, id)
		close(ch)
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// prepareHandoff asks a connected dev app over /_nsgo/events to flush any
// pending dev state before restarting, waiting up to timeout for its reply.
func (s *devServer) prepareHandoff(ctx context.Context, timeout time.Duration) {
	s.mu.Lock()
	if len(s.clients) == 0 {
		s.mu.Unlock()
		return
	}
	s.nextID++
	id := fmt.Sprintf("h%d", s.nextID)
	ch := make(chan struct{})
	s.handoffs[id] = ch
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.handoffs, id)
		s.mu.Unlock()
	}()

	s.send("handoff", id)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// beginReady allocates a readiness token for the next launched process so
// waitOverlapReady can wait for its first view batch before stopping the old
// process.
func (s *devServer) beginReady() (string, <-chan struct{}, func()) {
	s.mu.Lock()
	s.nextID++
	id := fmt.Sprintf("r%d", s.nextID)
	ch := make(chan struct{})
	s.readies[id] = ch
	s.readyID = id
	s.mu.Unlock()
	done := func() {
		s.mu.Lock()
		if s.readyID == id {
			s.readyID = ""
		}
		delete(s.readies, id)
		s.mu.Unlock()
	}
	return id, ch, done
}

func (s *devServer) currentReadyID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readyID
}

// waitOverlapReady waits until the new process signals first-frame readiness,
// exits early, or timeout/ctx expires. Any early exit error is put back on
// exited so the caller can roll back or report it.
func waitOverlapReady(ctx context.Context, ready <-chan struct{}, exited chan error, timeout time.Duration) overlapResult {
	if ready == nil {
		return overlapReady
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ready:
		return overlapReady
	case err := <-exited:
		exited <- err
		return overlapEarlyExit
	case <-timer.C:
		return overlapTimeout
	case <-ctx.Done():
		return overlapCanceled
	}
}

// events streams the server's events to an app or a page. The app's DevTools stream, ?devtools, carries the tools' requests as automation events too under -automation (automation.go).
func (s *devServer) events(w http.ResponseWriter, r *http.Request) {
	var requests chan []byte
	s.mu.Lock()
	hub := s.hub
	s.mu.Unlock()
	if hub != nil && r.URL.Query().Has("devtools") {
		var done func()
		var status int
		if requests, done, status = hub.connect(); status != 0 {
			http.Error(w, http.StatusText(status), status)
			return
		}
		defer done()
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch := make(chan string, 8)
	s.mu.Lock()
	s.clients[ch] = true
	last := s.last
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, ch)
		s.mu.Unlock()
	}()
	flusher, _ := w.(http.Flusher)
	write := func(msg string) bool {
		if _, err := fmt.Fprintf(w, "data: %s\n\n", msg); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	if !write("hello") || last != "" && !write(last) {
		return
	}
	for {
		select {
		case msg := <-ch:
			if !write(msg) {
				return
			}
		case req := <-requests:
			if !write("automation " + string(req)) {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

// sessionFor picks how dev builds and shows nsgo.yaml's target.
func sessionFor(p *project, opts devOptions) (session, error) {
	if opts.androidHost && (p.Dev.Target != "android" || opts.release) {
		return session{}, errors.New("-android-host needs -target android and a development build")
	}
	if opts.clip != "" {
		switch {
		case p.AppClip == nil:
			return session{}, fmt.Errorf("-clip: nsgo.yaml has no app_clip")
		case p.Dev.Target != "ios_simulator" && p.Dev.Target != "ios":
			return session{}, fmt.Errorf("-clip runs the App Clip on an iPhone or its simulator: use -target ios or ios_simulator")
		}
	}
	switch p.Dev.Target {
	case "native":
		switch runtime.GOOS {
		case "darwin":
			return macSession(opts), nil
		case "windows":
			return windowsSession(opts), nil
		case "linux":
			return linuxSession(opts), nil
		}
		return session{}, fmt.Errorf("native development runs on macOS, Windows and Linux; use -target web")
	case "tui":
		return tuiSession(opts), nil
	case "web":
		return webSession(opts), nil
	case "ios", "tvos", "watchos":
		sys, _, _ := appleOSOf(p.Dev.Target)
		return iosDeviceSession(sys, opts), nil
	case "ios_simulator", "tvos_simulator", "watchos_simulator":
		sys, _, _ := appleOSOf(p.Dev.Target)
		return iosSession(sys, opts), nil
	case "android":
		if opts.androidHost {
			return androidHostSession(opts)
		}
		return androidSession(opts), nil
	default:
		if mp, ok := miniProgramPlatformOf(p.Dev.Target); ok {
			return miniprogramSession(mp, opts), nil
		}
		if mg, ok := miniGamePlatformOf(p.Dev.Target); ok {
			return minigameSession(mg, opts), nil
		}
		return session{}, fmt.Errorf("unknown dev target %q; use native, tui, web, ios, ios_simulator, tvos, tvos_simulator, watchos, watchos_simulator, android or %s",
			p.Dev.Target, strings.Join(slices.Concat(miniProgramTargets(), miniGameTargets()), ", "))
	}
}

// sourceDirs lists the project's directory and those of every non-standard
// package it compiles, NSGo's own included, and the files they embed.
func sourceDirs(dir string, pkgs []goPackage) []string {
	dirs := []string{dir}
	for _, g := range pkgs {
		if g.standard || g.dir == "" {
			continue
		}
		dirs = append(dirs, g.dir)
		for _, e := range g.embeds {
			dirs = append(dirs, filepath.Join(g.dir, e))
		}
	}
	return dirs
}

// embedGlobs lists the //go:embed patterns of every non-standard package,
// joined to its directory, with all: kept.
func embedGlobs(pkgs []goPackage) []string {
	var globs []string
	for _, g := range pkgs {
		if g.standard || g.dir == "" {
			continue
		}
		for _, pattern := range g.embedPatterns {
			all, ok := strings.CutPrefix(pattern, "all:")
			if ok {
				globs = append(globs, "all:"+filepath.Join(g.dir, all))
			} else {
				globs = append(globs, filepath.Join(g.dir, pattern))
			}
		}
	}
	return globs
}

// embedMatches returns the names of the files the globs match now, which
// scan's listing of the files embedded at the last build misses when a
// new one appears: a directory matched holds its tree, but for names
// starting with . or _ unless the pattern starts with all:, as go:embed
// reads them.
func embedMatches(globs []string) string {
	var b strings.Builder
	for _, glob := range globs {
		glob, all := strings.CutPrefix(glob, "all:")
		matches, _ := filepath.Glob(glob)
		for _, match := range matches {
			filepath.WalkDir(match, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if name := d.Name(); path != match && !all && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if !d.IsDir() {
					b.WriteString(path + "\n")
				}
				return nil
			})
		}
	}
	return b.String()
}

// scan returns a fingerprint of the watched files' names, sizes and times:
// the Go and YAML files of each directory (nsgo.yaml and catalogs), and
// each file listed. Test files are left out, as no build of the app reads
// them: writing one, as nsgo mcp's export does, restarts nothing.
func scan(dirs []string) string {
	var b strings.Builder
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err == nil && !info.IsDir() {
			fmt.Fprintf(&b, "%s %d %d\n", dir, info.Size(), info.ModTime().UnixNano())
			continue
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasSuffix(name, "_test.go") || !(strings.HasSuffix(name, ".go") || strings.HasSuffix(name, ".yaml") || name == "go.mod" || name == "go.sum") {
				continue
			}
			if info, err := e.Info(); err == nil {
				fmt.Fprintf(&b, "%s/%s %d %d\n", dir, name, info.Size(), info.ModTime().UnixNano())
			}
		}
	}
	return b.String()
}

type fileStatEntry struct {
	size    int64
	modTime int64
}

type fileStatKey struct {
	path    string
	size    int64
	modTime int64
}

type devGraphSnapshot struct {
	pkgs        []goPackage
	dirs        []string
	globs       []string
	watched     []*watchedPlugin
	embedFP     string
	targetWatch string
	projectMeta string
	fileStats   map[string]fileStatEntry
	goHeaders   map[string]string
	listedPkgs  []licensePackage
	listedKey   string
}

func devProjectMeta(p *project) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%q\x00%q\x00%q\x00%q\x00%q\x00%q\x00%t\x00%t\x00%t\x00%t\x00",
		p.Dir, p.Dev.Target, p.I18n.Dir, p.I18n.Source, p.I18n.Coverage,
		strings.Join(p.Build.Tags, ","), p.Release, p.devDebug, p.devAutomation, hasCatalogs(p.I18n.Dir))
	if data, err := os.ReadFile(filepath.Join(p.Dir, "nsgo.yaml")); err == nil {
		sum := sha256.Sum256(data)
		b.WriteString(hex.EncodeToString(sum[:]))
	}
	return b.String()
}

func scanFileStats(dirs []string) map[string]fileStatEntry {
	stats := make(map[string]fileStatEntry, len(dirs)*4)
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err == nil && !info.IsDir() {
			stats[dir] = fileStatEntry{size: info.Size(), modTime: info.ModTime().UnixNano()}
			continue
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasSuffix(name, "_test.go") || !(strings.HasSuffix(name, ".go") || strings.HasSuffix(name, ".yaml") || name == "go.mod" || name == "go.sum") {
				continue
			}
			if info, err := e.Info(); err == nil {
				stats[filepath.Join(dir, name)] = fileStatEntry{size: info.Size(), modTime: info.ModTime().UnixNano()}
			}
		}
	}
	return stats
}

// goFileHeaderDigest returns a digest of path's package name, import paths,
// build constraints and //go:embed directives. When a .go file's digest is
// unchanged across an edit, the package dependency graph, catalogs, native
// manifests and embed patterns cannot have changed.
func goFileHeaderDigest(path string, st fileStatEntry, cache map[fileStatKey]string) (string, bool) {
	key := fileStatKey{path: path, size: st.size, modTime: st.modTime}
	if d, ok := cache[key]; ok {
		return d, true
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, parser.ImportsOnly)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	fmt.Fprintf(h, "pkg:%s\n", f.Name.Name)
	for _, imp := range f.Imports {
		if imp.Path != nil {
			fmt.Fprintf(h, "imp:%s\n", imp.Path.Value)
		}
	}
	// Include build constraints and //go:embed lines anywhere in the file.
	for line := range bytes.SplitSeq(src, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("//go:build")) ||
			bytes.HasPrefix(trimmed, []byte("// +build")) ||
			bytes.HasPrefix(trimmed, []byte("//go:embed")) {
			h.Write(trimmed)
			h.Write([]byte{'\n'})
		}
	}
	d := hex.EncodeToString(h.Sum(nil))
	cache[key] = d
	return d, true
}

func newDevGraphSnapshot(p *project, s session, pkgs []goPackage, dirs, globs []string, watched []*watchedPlugin, headerCache map[fileStatKey]string) *devGraphSnapshot {
	stats := scanFileStats(dirs)
	headers := make(map[string]string, len(stats))
	for path, st := range stats {
		if strings.HasSuffix(path, ".go") {
			if d, ok := goFileHeaderDigest(path, st, headerCache); ok {
				headers[path] = d
			}
		}
	}
	tw := ""
	if s.watch != nil {
		tw = s.watch(p)
	}
	return &devGraphSnapshot{
		pkgs:        pkgs,
		dirs:        dirs,
		globs:       globs,
		watched:     watched,
		embedFP:     embedMatches(globs),
		targetWatch: tw,
		projectMeta: devProjectMeta(p),
		fileStats:   stats,
		goHeaders:   headers,
		listedPkgs:  p.devListedPackages,
		listedKey:   p.devListedKey,
	}
}

func (g *devGraphSnapshot) canReuse(p *project, opts devOptions, s session, headerCache map[fileStatKey]string) bool {
	if opts.preview != nil || len(p.Commands) > 0 || len(p.Android.Classes) > 0 || p.Web.Host != "" {
		return false
	}
	if devProjectMeta(p) != g.projectMeta {
		return false
	}
	if embedMatches(g.globs) != g.embedFP {
		return false
	}
	cur := scanFileStats(g.dirs)
	if len(cur) != len(g.fileStats) {
		return false
	}
	for path, st := range cur {
		prev, ok := g.fileStats[path]
		if !ok {
			return false
		}
		if st == prev {
			continue
		}
		// Only Go source files whose package/imports/build-tags/embeds are
		// unchanged can skip relisting and catalog checks.
		if !strings.HasSuffix(path, ".go") {
			return false
		}
		prevHeader, hadHeader := g.goHeaders[path]
		if !hadHeader {
			return false
		}
		curHeader, ok := goFileHeaderDigest(path, st, headerCache)
		if !ok || curHeader != prevHeader {
			return false
		}
	}
	return true
}

func (g *devGraphSnapshot) refreshStats(dirs []string, p *project, s session) {
	g.fileStats = scanFileStats(dirs)
	g.embedFP = embedMatches(g.globs)
	if s.watch != nil {
		g.targetWatch = s.watch(p)
	}
	g.listedPkgs = p.devListedPackages
	g.listedKey = p.devListedKey
}

// devEnv is the environment of a dev app this machine starts: where its dev server is, the run's token for it, and nsgo.yaml's dev.env unless -services=false.
func devEnv(opts devOptions) []string {
	env := append([]string{"NSGO_DEV_SERVER=" + opts.server.url(), "NSGO_DEV_TOKEN=" + opts.server.token}, opts.server.appEnvironment()...)
	if opts.nativeDir != "" && !opts.release {
		env = append(env, "NSGO_DEV_WINDOW_FRAME_FILE="+filepath.Join(opts.nativeDir, "frame"))
	}
	if opts.server != nil && !opts.release {
		if id := opts.server.currentReadyID(); id != "" {
			env = append(env, "NSGO_DEV_READY_ID="+id)
		}
	}
	return env
}

// simulatorEnv is devEnv for an app the simulator starts, which passes it the variables named with SIMCTL_CHILD_.
func simulatorEnv(opts devOptions) []string {
	var env []string
	for _, e := range devEnv(opts) {
		env = append(env, "SIMCTL_CHILD_"+e)
	}
	return env
}

// macSession runs the app's bundle binary in the foreground, its output
// in this terminal. Go-only rebuilds update Contents/MacOS/<name> in place, and
// ordinary dev restarts overlap the old and new processes until the new window
// applies its first view batch.
func macSession(opts devOptions) session {
	var bundle macDevBundle
	return session{
		build: func(ctx context.Context, p *project) error {
			dir := opts.desktopBuildDir(p, "macos")
			_, err := bundle.build(ctx, p, dir, runtime.GOARCH)
			return err
		},
		start: func(ctx context.Context, p *project) (app, error) {
			dir := bundle.currentDir()
			bundle.retain(dir)
			bin := filepath.Join(dir, p.Name+".app", "Contents", "MacOS", p.Name)
			a, err := startDesktopDev(p, opts, dir, bin)
			if err != nil {
				bundle.release(dir)
				return app{}, err
			}
			stop := a.stop
			a.stop = func() {
				stop()
				bundle.release(dir)
			}
			return a, nil
		},
		watch:   macBundleInputs,
		close:   bundle.close,
		overlap: !opts.release && opts.debugger == nil && !opts.automation,
	}
}

// windowsSession builds the app as a Windows executable in versioned staging
// directories so the running executable stays unlocked during rebuilds and
// ready-gated process overlap handoff.
func windowsSession(opts devOptions) session {
	var (
		stage windowsDevStage
		built string
	)
	return session{
		build: func(ctx context.Context, p *project) error {
			dir, _, err := stage.build(ctx, p, opts, runtime.GOARCH)
			if err != nil {
				return err
			}
			built = dir
			return nil
		},
		start: func(ctx context.Context, p *project) (app, error) {
			dir := built
			stage.claimDir(dir)
			bin := filepath.Join(dir, p.Name+".exe")
			a, err := startDesktopDev(p, opts, dir, bin)
			if err != nil {
				stage.retireDir(dir)
				return app{}, err
			}
			if opts.debugger == nil {
				stop := a.stop
				a.stop = func() {
					stop()
					stage.retireDir(dir)
				}
			}
			return a, nil
		},
		watch:   windowsWatchInputs,
		close:   stage.close,
		overlap: !opts.release && opts.debugger == nil && !opts.automation,
	}
}

// linuxSession builds the app as a Linux executable and runs it in the
// foreground. Go-only edits swap the binary atomically to a new inode,
// asset-only edits sync runtime resources without recompiling Go, and ordinary
// dev restarts overlap the old and new processes until first-frame readiness.
func linuxSession(opts devOptions) session {
	var stage linuxDevStage
	return session{
		build: func(ctx context.Context, p *project) error {
			dir := opts.desktopBuildDir(p, "linux")
			_, err := stage.build(ctx, p, dir, runtime.GOARCH)
			return err
		},
		start: func(ctx context.Context, p *project) (app, error) {
			dir := opts.desktopBuildDir(p, "linux")
			bin := filepath.Join(dir, p.Name)
			a, err := startDesktopDev(p, opts, dir, bin)
			if err != nil {
				return app{}, err
			}
			stop := a.stop
			a.stop = func() {
				stop()
				stage.cleanupRetired()
			}
			return a, nil
		},
		watch:   linuxWatchInputs,
		close:   stage.cleanupRetired,
		overlap: !opts.release && opts.debugger == nil && !opts.automation,
	}
}

// webSession serves the build from the dev server, whose page shows a failed build and loads each new one. Under -automation it opens its own headless browser over the DevTools protocol instead of the user's.
func webSession(opts devOptions) session {
	s := webDevBuildSession(opts)
	if opts.automation {
		return webAutomationSession(opts, s)
	}
	var once sync.Once
	s.start = func(ctx context.Context, p *project) (app, error) {
		once.Do(func() {
			query := webQuery(opts.appFlags())
			base := opts.server.url()
			if opts.server.addr.IP.IsUnspecified() {
				base = opts.server.urlAt("localhost")
			}
			url := opts.server.pageURL(base, "/"+query)
			note("%s", link(url))
			for _, lan := range opts.server.lanURLs() {
				if lan == base {
					continue
				}
				detail("%s", link(opts.server.pageURL(lan, "/"+query)))
			}
			if opts.open {
				opts.server.open(url, p.cache("dev"))
			}
		})
		return app{stop: func() {}}, nil
	}
	return s
}

// webAutomationSession builds the web target and opens it in a headless browser over the DevTools protocol with the nsgoTest binding installed, forwarding console output to appConsole and keeping the browser across rebuilds.
func webAutomationSession(opts devOptions, s session) session {
	var (
		mu          sync.Mutex
		browser     *cdp
		cleanupPage func()
	)
	closeBrowser := func() {
		mu.Lock()
		b, cleanup := browser, cleanupPage
		browser, cleanupPage = nil, nil
		mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		if b != nil {
			b.close()
		}
	}
	s.start = func(ctx context.Context, p *project) (app, error) {
		mu.Lock()
		b := browser
		mu.Unlock()
		if b == nil {
			query := webQuery(opts.appFlags())
			base := opts.server.url()
			if opts.server.addr.IP.IsUnspecified() {
				base = opts.server.urlAt("localhost")
			}
			url := opts.server.pageURL(base, "/"+query)
			note("%s", link(url))
			var err error
			b, err = startBrowser(ctx)
			if err != nil {
				return app{}, err
			}
			_, cleanup, err := openWebAutomation(b, url, &appConsole)
			if err != nil {
				b.close()
				return app{}, err
			}
			mu.Lock()
			browser = b
			cleanupPage = cleanup
			mu.Unlock()
		}
		cancelWait := make(chan struct{})
		var stopOnce sync.Once
		return app{
			stop: func() { stopOnce.Do(func() { close(cancelWait) }) },
			wait: func(ctx context.Context) error {
				select {
				case <-cancelWait:
					return nil
				case <-ctx.Done():
					return nil
				case <-b.done:
					if ctx.Err() != nil {
						return nil
					}
					if b.exitErr != nil {
						return fmt.Errorf("the automation browser exited: %w", b.exitErr)
					}
					return errors.New("the automation browser exited")
				}
			},
		}, nil
	}
	closeBuild := s.close
	s.close = func() {
		closeBrowser()
		closeBuild()
	}
	return s
}

// webQuery passes the engine's flags in the page's query, which nsgo.js
// gives the app as flags again: ?nsgo-fps&nsgo-lang=de.
func webQuery(flags []string) string {
	var params []string
	for _, f := range flags {
		name, value, ok := strings.Cut(strings.TrimPrefix(f, "--"), "=")
		if ok {
			name += "=" + neturl.QueryEscape(value)
		}
		params = append(params, name)
	}
	if len(params) == 0 {
		return ""
	}
	return "?" + strings.Join(params, "&")
}

// startProcess runs a command with its output above the tool's lines. stop
// ends the process; wait returns its error once it exits, or nil when stop
// or ctx ended it.
func startProcess(name string, args ...string) (stop func(), wait func(context.Context) error, err error) {
	return startProcessEnv(nil, name, args...)
}

// startProcessEnv is startProcess with env added to this process's.
func startProcessEnv(env []string, name string, args ...string) (stop func(), wait func(context.Context) error, err error) {
	return startProcessIn("", env, name, args...)
}

func startProcessIn(dir string, env []string, name string, args ...string) (stop func(), wait func(context.Context) error, err error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = &appConsole, &appConsole
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	var stopped atomic.Bool
	stop = sync.OnceFunc(func() {
		select {
		case <-done:
			return
		default:
		}
		stopped.Store(true)
		if runtime.GOOS == "windows" {
			// Ask the app's windows to close, so it saves and exits;
			// a process without one is killed below.
			exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		} else {
			cmd.Process.Signal(os.Interrupt)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	})
	wait = func(ctx context.Context) error {
		select {
		case <-done:
			if stopped.Load() {
				return nil
			}
			if exit, ok := errors.AsType[*exec.ExitError](waitErr); ok && exit.ExitCode() < 0 {
				return nil
			}
			return waitErr
		case <-ctx.Done():
			stop()
			return nil
		}
	}
	return stop, wait, nil
}
