//go:build android || nsgoandroidhost

// Package android is NSGo's Android backend. The app is a plain Go executable that the prebuilt Java runtime in java/ starts as a child process; nsgo packages it as libnsgo.so in an APK. The two talk over the process's pipes: one batch per commit, with separate messages for pixel frames, and one message per event and per step of text. Java keeps the text the engine prepares, measures it and lays it out with StaticLayout, and mounts one Android view per node; text calls have correlated replies and deadlines. Go fetches images and Java decodes them, animated GIF and WebP included; Go rasterizes SVG with imagedecode first, as Android cannot. Java hosts web views, videos and native components' views, plays canvas drawings, runs style transitions, a port of core.Animator and layout animations on Choreographer frames, shows input accessory bars above the keyboard and reports the environment, back, keys, presses outside overlays and answers to alerts and clipboard reads. An overlay over other apps shows in a window of its own, an NsgoView the first view hands its surface's batches, images and events on to (overlay.go).
//
// Go builds Android shared libraries only with cgo and the NDK; a second
// process keeps every build an executable, so arm64 needs only Go. An
// x86_64 emulator needs cgo and the NDK's clang, as Go links android/amd64
// no other way.
package android

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/engine"
	"github.com/nsgo-dev/nsgo/internal/logging"
	"github.com/nsgo-dev/nsgo/internal/platform/fontfile"
	"github.com/nsgo-dev/nsgo/internal/platform/imageload"
	"github.com/nsgo-dev/nsgo/internal/platform/updates"
	"github.com/nsgo-dev/nsgo/internal/testhost"
)

// Message types, kept in sync with Protocol.java.
const (
	// Go to Java.
	msgBatch   = 1 // a MountBatch, applied on the UI thread
	msgRelease = 5 // frees a prepared text or a pending layout
	msgImage   = 6 // bytes of an image view's source or placeholder
	// msgCanvasImage is the bytes of an image canvases draw, by its key.
	msgCanvasImage = 8
	// msgFonts lists the app's font files, with each face's family,
	// weight and slant, before anything else.
	msgFonts = 9
	// msgTest is a test host's step for the runtime's test agent.
	msgTest = 10
	// msgHostCall is the app's call of an embedding host's handler, a URL
	// for its handler or a failure (host.go).
	msgHostCall = 11
	// msgWantFrame asks for msgFrame at the next Choreographer frame.
	msgWantFrame = 13
	// msgFontData is a font the app registers as it runs, its bytes with
	// its face's family, weight and slant, before the text that uses it.
	msgFontData = 14
	// msgFolder lists a folder of a picked tree or reads part of its file
	// (folders.go).
	msgFolder = 15
	// msgFetch starts or cancels an image's download (fetch.go).
	msgFetch = 16
	// msgLiveUpdate starts, updates or ends one of package widget's Live
	// Activities, JSON (driver.SendLiveUpdate).
	msgLiveUpdate = 17
	// msgRecording starts or stops package microphone's recording or
	// asks for the microphone, JSON (driver.SendRecording).
	msgRecording = 18
	// msgSecret reads, writes or deletes a secret in the runtime's keystore (secrets.go).
	msgSecret = 19
	// msgCookies sets, lists or clears the web views' CookieManager and storage (webcookie.go).
	msgCookies = 20
	// msgScan starts or stops the runtime's code scanner (scan.go).
	msgScan = 21
	// msgPixelFrame carries a bitmap for an item of the next batch on its surface.

	msgPixelFrame = 22
	// msgDiskSpace asks what the app can allocate on the volume containing its data directory.
	msgDiskSpace = 23
	// This slot is inside the prior runtime's accepted range. A stale
	// prebuilt runtime can ignore the optional monitor and keep running.
	msgPerfPanel = 24
	// msgShaderRelease lists the shader programs no view draws any more, which Java forgets and deletes. A prior runtime logs it as unknown.
	msgShaderRelease = 25
	msgTextRequest   = 26
	// msgGamepadRumble starts or stops rumble on a connected game controller (gamepad.go, Gamepads.java).
	msgGamepadRumble = 27
	// msgExtended is a Go-to-Java message of an extended kind (ext* below): its sub-kind byte, then that message's payload (sendExtended). The kinds above stop at 31, the most Protocol.readMessage takes, so that stray text on stdout, whose first byte is a space or a letter, is refused rather than read as a message; slots 2, 3, 4, 7 and 12 belonged to retired messages a stale runtime could still read. Add new Go-to-Java messages as extended kinds.
	msgExtended = 31

	// Java to Go.
	msgStart       = 1 // the view's size and the folds measured at it (readSize), as msgResize
	msgResize      = 2 // as msgStart, then the environment as msgEnvironment's when it changed with the size
	msgEvent       = 3
	msgEnvironment = 5  // the environment, before msgStart and on change
	msgDNS         = 6  // the default network's DNS servers
	msgTestReply   = 9  // the test agent's answer to a msgTest
	msgHost        = 10 // the embedding host's part of the channel (host.go)
	msgFrame       = 12 // a Choreographer frame began: its frameTimeNanos, a u64, then the optional surface ID
	msgFolderReply = 13 // a folder's entries or a file's bytes, answering msgFolder
	msgFetched     = 14 // a download's progress or response, answering msgFetch
	// msgLiveReport is what the runtime reports of Live Activities, JSON
	// (driver.ReportLiveUpdate).
	msgLiveReport = 15
	// msgSurface is what an overlay's view reports of its surface: its size, frame and environment, the first of which attaches its tree, or its end (overlay.go).
	msgSurface = 16
	// msgTimeZone is the device's time zone, after the process starts and as it changes (timezone.go).
	msgTimeZone = 17
	// msgRecordingReport is what the runtime's recording service reports, JSON (driver.ReportRecording).
	msgRecordingReport = 18
	// msgSecretReply answers a msgSecret.
	msgSecretReply = 19
	// msgSensorReport is a sensor session's report or coalesced packet (sensors.go).
	msgSensorReport = 20
	// msgCookiesSet answers a msgCookies (webcookie.go).
	msgCookiesSet = 21
	// msgCanvasRequest requests or cancels a canvas image: surface, key, request, cancel.
	msgCanvasRequest = 22
	// msgScanReport is what the code scanner reports: a frame of the camera, its close or its failure (scan.go).
	msgScanReport = 23
	// msgGamepad reports a game controller connecting, disconnecting or changing buttons and axes (gamepad.go).
	msgGamepad = 24
	// msgDiskSpaceReply answers msgDiskSpace, with byte counts or the reason it failed.
	msgDiskSpaceReply = 25
	msgBulkReply      = 26 // empty acknowledgement or one fragment of a bulk reply
	msgTextReply      = 27
	msgPerfFrame      = 28 // a monitored Choreographer frame and UI work since the previous frame
	// msgPhysicalKey reports a hardware key and its scan code (keycodes.go).
	msgPhysicalKey = 30
	// msgDiscoveryReply is a resolved service, its removal or an NSD error, answering extDiscovery (discovery.go).
	msgDiscoveryReply = 40
	// msgPlayUpdateReply answers extPlayUpdate with native UI ownership and failure.
	msgPlayUpdateReply = 42
	// msgAssetReply is one chunk or the final result of an extAssetRead.
	msgAssetReply = 29
	// msgAudioReport is a sound or player's status (audio.go).
	msgAudioReport = 33
	// msgGameServicesReport is what the runtime's Play Games Services hook reports, JSON (driver.ReportGameServices).
	msgGameServicesReport = 31
	// msgDownloadReport is a background download's progress or result, JSON (driver.ReportDownload).
	msgDownloadReport = 36
	// msgGPUEvent is what GpuView.java reports: ready, resize, deviceLost, error, or readback (gpu.go).
	msgGPUEvent       = 34
	msgGeometryReport = 38 // displayed border boxes of one native surface
	// msgAudioOutputReport answers an extAudioOutput message, pulls the next PCM block or reports an interruption (audiooutput.go, AudioOutput.java).
	msgAudioOutputReport = 37
	// msgCaptureReply is a capture result answering ItemCapture: surface, count, error and PNG (capture.go, SurfaceCapture.java).
	msgCaptureReply = 39
	// msgDataSyncReport is what the runtime's DataSyncService reports for mobile.StartDataSync, JSON (driver.ReportDataSync).
	msgDataSyncReport = 43
	// msgNowPlayingCommand is a media transport command from NowPlaying's MediaSession: revision, MediaCommandKind byte and seek position in ms.
	msgNowPlayingCommand = 44
	// msgAgeSignalsReply answers extAgeSignals with JSON (AgeSignals.java, agesignals.go).
	msgAgeSignalsReply = 45
	// msgAttestReport is what the runtime's Play Integrity hook reports for package attest, JSON (driver.ReportAttest).
	msgAttestReport = 46
	// msgMemoryPressure reports system memory pressure from ComponentCallbacks2.onTrimMemory / onLowMemory: one MemoryPressure byte.
	msgMemoryPressure = 47
	// msgEngineHandshake is Java's startup greeting exchanging protocol version, minimum version, engine ID and feature bitmap (handshake.go).
	msgEngineHandshake = 48
	// msgPurchaseReply answers extPurchase or delivers an unsolicited transaction update as JSON (Purchases.java, purchases.go).
	msgPurchaseReply = 49
	// msgBackgroundRefresh is what BackgroundRefreshService reports for core's background refresh, JSON: a run to start or stop, or a notification's answer (background.go).
	msgBackgroundRefresh = 50
	// msgAppShortcutsReply answers extAppShortcuts with JSON (shortcuts.go, Shortcuts.java).
	msgAppShortcutsReply = 51
)

// Extended Go-to-Java message kinds, the sub-kind byte of a msgExtended message, kept in sync with Protocol.java's EXT_* constants (TestJavaExtendedKindsMatchGo). Each is extName = n, with n from 1 up: 0 is never a kind, so a msgExtended message whose sub-kind was left out is refused rather than read as one.
const (
	// extBulk is an empty hello, or one fragment of a bulk message, bulk.go's. Go sends the hello once the environment says the runtime reads extended messages and keeps the single-frame path until the runtime answers it with msgBulkReply.
	extBulk = 4
	// extFrameRate sets the preferred callback rate of the named surface: its ID and a float in Hz.
	extFrameRate = 1
	// extAudioFile supplies a file staged for a sound or player (audio.go): surface, object, path, error code and message.
	extAudioFile = 2
	// extGameServices is a JSON command for package gameservices to the runtime's Play Games Services hook, from driver.SendGameServices.
	extGameServices = 8
	// extAssetRead reads a bundled file through the APK's AssetManager for assets.go: its request ID and the path under assets/.
	extAssetRead = 9
	// extDiscovery starts or stops an NSD operation on a surface (discovery.go, Discovery.java).
	extDiscovery = 10
	// extSurfaceReset tells Java that a full native tree of the surface's attachment generation follows: surface ID and generation (overlay.go, ViewAttachment.java).
	extSurfaceReset = 11
	// extKeyReply answers a hardware key down that msgPhysicalKey asked about: surface, request and whether the focused view's OnKeyDown consumed it (keyboard.go, HardwareKeys.java).
	extKeyReply = 12
	// extPlayUpdate asks Google Play to check and offer its immediate update flow.
	extPlayUpdate = 13
	// extCloudStorage is a JSON command for package cloud to the runtime's Play Games Saved Games bridge (CloudStorage.java), from driver.SendCloudStorage, answered by msgCloudStorageReport.
	extCloudStorage = 14
	// extDataSync carries a process-wide dataSync foreground service command as JSON, which NsgoEngine hands to DataSyncService, answered by msgDataSyncReport.
	extDataSync = 15
	// extNowPlaying publishes or clears Now Playing metadata, artwork and supported commands (nowplaying.go, NowPlaying.java).
	extNowPlaying = 16
	// extAgeSignals requests age signals through Play's Age Signals reflection hook (agesignals.go, AgeSignals.java), answered by msgAgeSignalsReply.
	extAgeSignals = 17
	// extAttest is a JSON command for package attest to the runtime's Play Integrity hook (Attestation.java), from driver.SendAttest, answered by msgAttestReport.
	extAttest = 18
	// extTrimMemory asks Java to drop unkept entries from CanvasImages after memory pressure handlers return.
	extTrimMemory = 19
	// extAudioObserve starts observing audio route changes, interruptions and other-app music state on a surface (audio.go, Audio.java).
	extAudioObserve = 20
	// extEngineHandshake answers msgEngineHandshake with the negotiated protocol version, feature bitmap or rejection reason (handshake.go).
	extEngineHandshake = 21
	// extPurchase sends an in-app purchase request as JSON to the embedded host's NsgoBillingBridge (purchases.go, Purchases.java), answered by msgPurchaseReply.
	extPurchase = 22
	// extClipboard puts text on the clipboard, marked sensitive or not, or clears it if it still holds the text this runtime last put there (clipboard.go, Services.java), where the runtime negotiated featClipboard.
	extClipboard = 23
	// extBackgroundRefresh is a JSON command for BackgroundRefreshService: a schedule, its cancel, a notification shown without a view or a run's end (background.go), answered by msgBackgroundRefresh.
	extBackgroundRefresh = 24
	// extAppShortcuts replaces the app's dynamic launcher shortcuts through ShortcutManager as JSON (shortcuts.go, Shortcuts.java), answered by msgAppShortcutsReply.
	extAppShortcuts = 25
	// extDownload carries a process-wide background download command as JSON, which NsgoEngine hands to BackgroundDownloadService.
	extDownload = 5
	// extGPUFrame submits an off-commit 3D GPU frame to GpuView.java, gpu.go's encoding.
	extGPUFrame = 3
	// extGeometry turns a surface's native DevTools border-box snapshots on or off: its ID and a flag.
	extGeometry = 7
	// extAudioOutput controls a pull PCM output stream and carries its rendered samples, as audiooutput.go and AudioOutput.java have them.
	extAudioOutput = 6
	// msgCloudStorageReport is what the runtime's Play Games Saved Games bridge reports for package cloud, JSON (driver.ReportCloudStorage), answering extCloudStorage or probing the sign-in.
	msgCloudStorageReport = 32
)

// The parts of an image view's request msgImage carries.
const (
	imagePlaceholder = 0
	imageSource      = 1
)

type surface struct {
	sensorReports   sensorReports
	geometryMu      sync.Mutex
	geometryReports map[uint32]func(driver.GeometrySnapshot)

	mu        sync.Mutex // guards out and buf
	mountMu   sync.Mutex // keeps a batch and its pixel frames together
	bulk      bulkWriter
	bulkReady atomic.Bool
	// bulkHello is set once Go has sent the extBulk hello.
	bulkHello   atomic.Bool
	in          io.Reader
	out         io.WriteCloser
	buf         []byte
	ids         atomic.Uint32 // the last prepared text or layout id
	textRPC     *textRPC
	textCache   *textCache
	textKeyPool sync.Pool
	engine      *engine.Engine
	boundEngine atomic.Pointer[engine.Engine]
	started     chan struct{}      // closed once engine is set
	envMu       sync.Mutex         // guards env, which the battery watcher also reads
	env         driver.Environment // the last reported, on the reader goroutine
	// omu guards overlays, the overlays over other apps the app opened, by their surface IDs (overlay.go).
	omu           sync.Mutex
	overlays      map[uint32]*overlay
	pendingScenes map[uint32]*overlay
	// fence tracks each surface's active 64-bit attachment generation and detach boundary so stale events are dropped.
	fence *surfaceFence
	// Handshake state negotiated from msgEngineHandshake (or degraded v1).
	handshakeMu         sync.Mutex
	engineID            string
	protocolVer         atomic.Uint32
	protocolFeatures    atomic.Uint64
	handshakeDone       atomic.Bool
	nativeCheckpointCap atomic.Bool
	textBatchCap        atomic.Bool
	// frameWanted is set while the app waits for a display frame, from
	// its request until the runtime's answer.
	frameWanted atomic.Bool
	// extendedMessages is set once the runtime's environment says it reads msgExtended messages (capExtendedMessages), which a runtime built before them refuses as a corrupt pipe.
	extendedMessages atomic.Bool
	// fetchToFile is set once the runtime's environment says it streams a fetch to a file (capFetchToFile).
	fetchToFile atomic.Bool
	// playUpdates guards the newer extended command against an older runtime.
	playUpdates     atomic.Bool
	extendedSensors atomic.Bool
	// authSessions is set once the runtime's environment says it reads ItemAuthSession (capAuthSession); until then Go answers sessions unavailable.
	authSessions atomic.Bool
	// captures is set once the runtime's environment says it reads ItemCapture (capCapture); until then Go answers captures unavailable.
	captures atomic.Bool
	// webSubresources is set once the runtime's environment says it reads a web view's subresource policy (capWebSubresources); until then Go loads no page in a view that has one.
	webSubresources atomic.Bool
	// webSnapshots is set once the runtime's environment says it renders a web view's page for a WebSnapshot command (capWebSnapshot); until then Go answers snapshots unavailable.
	webSnapshots atomic.Bool
	// audioEvents is set once the runtime's environment says it reads extAudioObserve (capAudioEvents).
	audioEvents atomic.Bool
	// videoPiP is set once the runtime's environment says it answers native video PiP commands (capVideoPiP); until then Go reports PiP unsupported.
	videoPiP atomic.Bool
	// folderHandles is set once the runtime's environment says it keeps opened document descriptors across folder reads (capFolderHandles).
	folderHandles atomic.Bool
	// folderPersist is set once the runtime's environment says it supports persistent directory grants (capFolderPersist).
	folderPersist atomic.Bool
	// fetchNoRedirect is set once the runtime's environment says Downloads.java honors fetchNoRedirect (capFetchNoRedirect).
	fetchNoRedirect atomic.Bool
	// dataSync is set once the runtime's environment says it reads extDataSync and runs DataSyncService (capDataSync).
	dataSync atomic.Bool
	// background is core's background refresh host, nil where the manifest declares no BackgroundRefreshService (background.go).
	background *backgroundRefresh
	// shortcuts is core's dynamic app shortcuts host, nil where the runtime did not negotiate featAppShortcuts (shortcuts.go).
	shortcuts *appShortcuts
	// nowPlayingCap is set once the runtime's environment says it reads extNowPlaying (capNowPlaying).
	nowPlayingCap atomic.Bool
	// ageSignalsCap is set once the runtime's environment says it reads extAgeSignals with Play's Age Signals SDK present (capAgeSignals).
	ageSignalsCap atomic.Bool
	// attestCap is set once the runtime's environment says it reads extAttest with Play Integrity configured (capAttest).
	attestCap atomic.Bool
	// trimMemoryCap is set once the runtime's environment says it reads extTrimMemory (capTrimMemory).
	trimMemoryCap atomic.Bool
	// compressedETC2 and compressedASTC are set when the runtime supports native GLES 3.0 NSGC canvas textures.
	compressedETC2      atomic.Bool
	compressedASTC      atomic.Bool
	scrollTargetCap     atomic.Bool
	imageStillCap       atomic.Bool
	deviceCredentialCap atomic.Bool
	headerSearchCap     atomic.Bool
	purchasesCap        atomic.Bool
	purchasePendingMu   sync.Mutex
	purchasePending     [][]byte
	nowPlaying          nowPlayingState
	// perf measures the surface when an app or test asks (-fps).
	perf *performance

	ratio atomic.Uint32 // the pixel ratio's float32 bits, for rasterizing SVG

	canvasRequests canvasRequests // mounts and cache misses, on separate goroutines
	audioFiles     audioFiles     // the byte sources staged for the runtime
	soundVoices    soundVoices    // the sound playbacks the runtime's SoundPool plays
	imageLoadOnce  sync.Once
	cacheDir       string

	// On the engine goroutine.
	// main is the activity's view, the first surface; requests is the last image request number, across surfaces.
	main     treeView
	requests uint32
	// programs are the shader programs translated, numbered from nextProgram, while a shader view draws them; unusedPrograms are those left without views, which releasePrograms releases.
	programs       map[*driver.ShaderProgram]*glProgram
	nextProgram    uint32
	unusedPrograms []*glProgram

	// The native components; cmu guards them, as the reader goroutine
	// hands them their views' events.
	cmu        sync.Mutex
	components driver.NativeComponents
	natives    map[nativeKey]*nativeView

	// staged are the directories of the files saves of data were written to for Java to copy, by save and its surface (answerKey), until it answers; smu guards them.
	smu    sync.Mutex
	staged map[uint64]string
	// folders are the folder picks and reads Java has yet to answer.
	folders folders
	// assets are the bundled files Java is reading.
	assets assetReads
	// downloads are the image downloads Java has yet to finish.
	downloads downloads
	// secrets are the secret requests Java has yet to answer.
	secrets secretWaits
	// audioOutputs are the open pull PCM output streams (audiooutput.go).
	audioOutputs audioOutputManager

	// testReply takes the runtime's answers to a test host's steps.
	testReply func(r *reader)
	// host is the channel to the app embedding the view.
	host *embedHost
}

// Options configures Run.
type Options struct {
	// Components are the native components Native elements name.
	Components driver.NativeComponents
	// Fonts are font files under the app's resources, registered before
	// the first view.
	Fonts []string
	// Appearance is the appearance the app starts in.
	Appearance driver.Appearance
	// AuthoredFontSizes uses the app's own font sizes as the baseline instead of scaling text by a platform's TypeScale (nsgo.UseAuthoredFontSizes).
	AuthoredFontSizes bool
	// Perf shows the performance monitor (--nsgo-fps).
	Perf bool
	// Updates is how the app updates (updates.go).
	Updates updates.Config
}

// Run serves app to the Java runtime over standard input and output until
// the runtime closes them. Call it from main.
func Run(app engine.App, opts Options) {
	updateConfig = opts.Updates
	s := connect(opts)
	setLiveSurface(s)
	defer clearLiveSurface(s)
	defer s.out.Close()
	s.serve(app, opts, nil)
}

// connect keeps the pipe to the runtime to the surface, and sends the
// app's own prints to standard error, which the runtime logs.
func connect(opts Options) *surface {
	in, out := runtimeStreams()
	s := &surface{
		in:            in,
		out:           out,
		started:       make(chan struct{}),
		env:           driver.Environment{OS: driver.OSAndroid, HasWebView: true, WebViewCapabilities: driver.WebViewCapabilities{FilterNavigation: true}, ScheduledNotifications: true, NotificationActions: true, NotificationReply: true, NotificationSound: true, Gamepads: true},
		main:          treeView{images: map[driver.NodeID]*imageView{}},
		overlays:      map[uint32]*overlay{},
		pendingScenes: map[uint32]*overlay{},
		fence:         newSurfaceFence(),

		components: opts.Components,
		natives:    map[nativeKey]*nativeView{},
		host:       newEmbedHost(),
	}
	s.textCache = newTextCache(defaultTextCacheMaxEntries)
	s.textKeyPool.New = func() any {
		b := make([]byte, 0, 256)
		return &b
	}
	s.textRPC = newTextRPC(func(payload []byte, deadline time.Time) error {
		s.bulk.priority.Lock()
		defer s.bulk.priority.Unlock()
		return s.sendRawBefore(msgTextRequest, deadline, payload)
	})
	s.textRPC.setRecovery(s.recoverText)
	if !hostRuntime {
		useDNS()
	}
	s.sendFonts(opts.Fonts)
	driver.ConnectLiveUpdates(func(msg []byte) {
		s.send(msgLiveUpdate, func(w *writer) { w.buf = append(w.buf, msg...) })
	})
	driver.ConnectRecordings(func(msg []byte) {
		s.send(msgRecording, func(w *writer) { w.buf = append(w.buf, msg...) })
	})
	driver.ConnectGamepadRumble(func(id int, lowFreq, highFreq float32, duration time.Duration) {
		var ms int32
		if duration > 0 {
			d := duration.Milliseconds()
			if d <= 0 {
				d = 1
			}
			d = min(d, math.MaxInt32)
			ms = int32(d)
		}
		s.send(msgGamepadRumble, func(w *writer) {
			w.u32(uint32(int32(id)))
			w.float(lowFreq)
			w.float(highFreq)
			w.u32(uint32(ms))
		})
	})
	driver.ConnectGameServices(func(msg []byte) {
		err := s.sendExtended(extGameServices, func(w *writer) { w.buf = append(w.buf, msg...) })
		// A runtime that reads no extended messages has no game services: the command's caller hears it is unavailable rather than waiting for a report that never comes.
		if errors.Is(err, errNoExtendedMessages) {
			driver.ReportGameServices(gameServicesUnavailable(msg))
		}
	})
	driver.ConnectAttest(func(msg []byte) {
		if !s.attestCap.Load() {
			driver.ReportAttest(attestUnavailable(msg))
			return
		}
		err := s.sendExtended(extAttest, func(w *writer) { w.buf = append(w.buf, msg...) })
		if err != nil {
			driver.ReportAttest(attestUnavailable(msg))
		}
	})
	driver.ConnectDownloads(func(command driver.DownloadCommand) error {
		msg := marshalDownloadCommandJSON(command)
		err := s.sendExtended(extDownload, func(w *writer) { w.buf = append(w.buf, msg...) })
		if errors.Is(err, errNoExtendedMessages) {
			// A runtime built before extended messages has no background download service.
			return driver.ErrDownloadUnavailable
		}
		return err
	})
	s.audioOutputs.init(func(body func(*writer)) error {
		err := s.sendExtended(extAudioOutput, body)
		if errors.Is(err, errNoExtendedMessages) {
			// A runtime built before extended messages has no pull PCM output.
			return driver.ErrAudioOutputUnsupported
		}
		return err
	})
	driver.ConnectCloudStorage(func(msg []byte) {
		err := s.sendExtended(extCloudStorage, func(w *writer) { w.buf = append(w.buf, msg...) })
		// If the runtime reads no extended messages or writing fails, answer unavailable immediately rather than leaving package cloud waiting for a reply that never comes.
		if err != nil {
			driver.ReportCloudStorage(cloudStorageUnavailable(msg))
		}
	})
	driver.ConnectDataSync(func(msg []byte) error {
		if !s.dataSync.Load() {
			return driver.ErrDataSyncUnavailable
		}
		err := s.sendExtended(extDataSync, func(w *writer) { w.buf = append(w.buf, msg...) })
		if errors.Is(err, errNoExtendedMessages) {
			return driver.ErrDataSyncUnavailable
		}
		return err
	})
	s.connectBackgroundRefresh()
	return s
}

// serve takes the runtime's messages until it closes the pipe. A test
// host's app is the test's: the runtime's size goes to test, and the
// test starts the engine.
func (s *surface) serve(app engine.App, opts Options, test *testOpen) {
	stopBattery := watchBattery(s.batteryChanged)
	defer stopBattery()
	in := bufio.NewReader(s.in)
	bulk := bulkReader{accept: func(kind byte) bool { return kind == msgFolderReply || kind == msgFetched }}
	var readScratch []byte
	for {
		kind, payload, err := readMessageInto(in, &readScratch)
		if err == nil && kind == msgBulkReply {
			if len(payload) == 0 {
				s.bulkReady.Store(true)
				continue
			}
			kind, payload, err = bulk.add(payload)
			if err != nil {
				logging.Errorf("nsgo: Android runtime pipe: %v", err)
			}
			if err == nil && payload == nil {
				continue
			}
		}
		if err != nil {
			// The runtime is gone, and the app with it.
			stopBattery()
			s.textRPC.close()
			if s.textCache != nil {
				s.textCache.clear()
			}
			s.assets.close()
			s.folders.close()
			s.downloads.close()
			s.secrets.close()
			driver.ConnectCloudStorage(nil)
			if s.background != nil {
				driver.ConnectBackgroundRefresh(nil)
				s.background.close()
			}
			if s.shortcuts != nil {
				driver.ConnectAppShortcuts(nil)
				s.shortcuts.close()
			}
			s.closeAudioOutputs()
			s.out.Close()
			s.envMu.Lock()
			eng := s.engine
			s.engine = nil
			s.envMu.Unlock()
			if eng != nil {
				eng.Close()
			}
			if cr := canvasReqs.Load(); cr != nil {
				cr.closeAll(&s.canvasRequests)
			}
			s.closeNowPlaying()
			s.audioFiles.close()
			if nh := natives.Load(); nh != nil {
				nh.closeAll(s)
			}
			return
		}
		r := reader{payload}
		switch kind {
		case msgGeometryReport:
			s.receiveGeometry(payload)
		case msgEngineHandshake:
			req, herr := readHandshakeRequest(&r)
			if herr != nil {
				logging.Errorf("nsgo: %v", herr)
				s.extendedMessages.Store(true)
				_ = s.sendExtended(extEngineHandshake, func(w *writer) {
					writeHandshakeReply(w, handshakeReply{
						Status:              handshakeRejected,
						ProtocolVersion:     protocolVersion,
						MinSupportedVersion: protocolMinVersion,
						Reason:              herr.Error(),
					})
				})
				return
			}
			reply, nerr := negotiateHandshake(protocolVersion, protocolMinVersion, supportedProtocolFeatures, req)
			s.extendedMessages.Store(true)
			_ = s.sendExtended(extEngineHandshake, func(w *writer) {
				writeHandshakeReply(w, reply)
			})
			if nerr != nil {
				logging.Errorf("nsgo: %v", nerr)
				return
			}
			s.handshakeMu.Lock()
			s.engineID = reply.EngineID
			s.handshakeMu.Unlock()
			s.protocolVer.Store(reply.NegotiatedVersion)
			s.protocolFeatures.Store(reply.NegotiatedFeatures)
			s.handshakeDone.Store(true)
			if reply.NegotiatedFeatures&featBulkTransfer != 0 {
				s.bulkReady.Store(true)
			}
			if reply.NegotiatedFeatures&featNativeCheckpoint != 0 {
				s.nativeCheckpointCap.Store(true)
			}
			if reply.NegotiatedFeatures&featTextBatch != 0 {
				s.textBatchCap.Store(true)
			}
			if reply.NegotiatedFeatures&featAppShortcuts != 0 {
				s.connectAppShortcuts()
			}
		case msgStart:
			size, folds := readSize(&r)
			g := foldGeometry(size, folds)
			if s.fence.activeGeneration(0) == 0 {
				s.fence.attach(0, 0)
			}
			if test != nil {
				test.geometry = g
				test.size <- size
				<-s.started
				break
			}
			s.startEngine(app, size, g, opts, nil)
		case msgFrame:
			at := frameTime(&r)
			if id := r.u32(); id != 0 {
				s.overlayFrame(id, at)
			} else {
				s.frameWanted.Store(false)
				s.engine.FrameAt(at)
			}
		case msgPerfFrame:
			s.perfFrame(&r)
		case msgResize:
			size, g, env := readResize(&r)
			if env != nil {
				env.Battery = readBattery()
				fillDeviceHints(env)
			}
			s.envMu.Lock()
			if env == nil || env.Equal(s.env) {
				eng := s.engine
				s.envMu.Unlock()
				eng.Resize(size, g)
				break
			}
			// The environment that changed with the size, as a rotation's safe area, goes with it.
			densityChanged := env.PixelRatio != s.env.PixelRatio || env.TypeScale != s.env.TypeScale
			s.env = *env
			s.ratio.Store(math.Float32bits(env.PixelRatio))
			if s.engine != nil {
				s.engine.ResizeWithEnvironment(size, g, *env)
			}
			s.envMu.Unlock()
			if densityChanged {
				s.invalidateTextSurface(0)
			}
		case msgEvent:
			from, ev, data, gen := readEventWithGeneration(&r)
			if !s.fence.permits(from, ev.ID, gen) {
				break
			}
			if ev.Kind == driver.EventNative {
				if ev.Text == driver.PictureInPictureEventName {
					if vh := videos.Load(); vh != nil && vh.pipEvent != nil {
						vh.pipEvent(s, from, ev.ID, ev.Text, data)
					}
					break
				}
				if nh := natives.Load(); nh != nil && nh.nativeEvent != nil {
					nh.nativeEvent(s, from, ev.ID, ev.Text, data)
				}
				break
			}
			target := s.target(from)
			if target == nil {
				// An overlay that ended, or never attached.
				break
			}
			if ev.Kind == driver.EventInputModality {
				target.InputModality(ev.Count)
				break
			}
			if ev.Kind == driver.EventTouch {
				ev.Touches, ev.TouchGeometry = readTouchEvent(data)
			}
			switch ev.Kind {
			case driver.EventOpenLinks:
				ev.Data, ev.Text = []string{ev.Text}, ""
			case driver.EventShared:
				if items, ok := parseSharedItemsJSON(ev.Text); ok {
					ev.Data = items
				} else {
					logging.Errorf("android share: %v", err)
				}
				ev.Text = ""
			case driver.EventPaste:
				ev.Data, ev.Text = readPaste(ev.Text, data), ""
			case driver.EventClipboard:
				readClipboard(&ev, data)
			case driver.EventPick:
				ev.Data, ev.Index = readPicked(data, ev.Index), 0
			case driver.EventSpeak:
				if fn, ok := andSpeaks.Get(); ok {
					ev.Data, ev.Text, ev.Index = fn(ev, data), "", 0
				} else {
					ev.Data, ev.Text, ev.Index = &driver.SpeakEvent{Error: ev.Text, Stopped: ev.Index != 0}, "", 0
				}
			case driver.EventSpeech:
				ev.Data, ev.Text, ev.Index, ev.Finished = readSpeech(ev, data), "", 0, false
			case driver.EventAuthSession:
				ev.Data, ev.Text, ev.Index = readAuthSession(ev, data), "", 0
			case driver.EventFiles:
				if s.pickedFolders(answerKey(from, ev.Count)) {
					ev.Data = s.readFolders(data)
				} else if strings.HasPrefix(data, "content://") {
					ev.Data = data
				} else {
					ev.Data, ev.Index = readFiles(data, s.pickCacheDir(), ev.Index), 0
				}
				s.unstage(answerKey(from, ev.Count))
			case driver.EventDownload:
				if wh := webViews.Load(); wh != nil && wh.readDownload != nil {
					if dl := wh.readDownload(data); dl != nil {
						ev.Data = dl
					}
				}
			case driver.EventMessage:
				// WebNode takes only the top frame's, with the URL of its page.
				ev.Origin, ev.URL, ev.MainFrame = driver.WebOrigin(data), data, true
			}
			if ev.Kind == driver.EventWheel {
				decodeWheelEvent(&ev)
			}
			if ev.Kind == driver.EventPan {
				// A pan's start and end carry its bound values as the size.
				ev.Values, ev.Size = driver.Point{X: ev.Size.Width, Y: ev.Size.Height}, driver.Size{}
			}
			if ev.Kind == driver.EventScroll && s.awaitingFrame(from) {
				// The runtime reports the offsets the app's commits set as
				// it applies them: while the app waits for a frame, the
				// report rides with it, where it cost a pass of its own
				// every frame of an app scrolling in its frames.
				target.DispatchBeforeFrame(ev)
			} else {
				target.Dispatch(ev)
			}
		case msgTextReply:
			s.receiveText(&r)
		case msgEnvironment:
			if !s.handshakeDone.Load() {
				ver, lerr := evaluateLegacyPeer(protocolVersion, protocolMinVersion)
				if lerr != nil {
					logging.Errorf("nsgo: %v", lerr)
					return
				}
				s.protocolVer.Store(ver)
			}
			env, third, fourth := readEnvironmentCapabilities(&r)
			fifth := readFifthCapabilities(&r)
			env.InterfaceOrientation = readInterfaceOrientation(&r)
			readAccessibilityFlags(&r, &env)
			env.OtherAudioPlaying = readAudioEnvironmentTail(&r)
			sixth := readSixthCapabilities(&r)
			s.webSubresources.Store(fifth&capWebSubresources != 0)
			env.WebViewCapabilities.RestrictSubresources = fifth&capWebSubresources != 0
			s.webSnapshots.Store(fifth&capWebSnapshot != 0)
			s.audioEvents.Store(fifth&capAudioEvents != 0 && third&capExtendedMessages != 0)
			s.extendedMessages.Store(third&capExtendedMessages != 0)
			s.fetchToFile.Store(third&capFetchToFile != 0)
			s.playUpdates.Store(third&capPlayUpdates != 0)
			s.extendedSensors.Store(fourth&capExtendedSensors != 0)
			s.authSessions.Store(fourth&capAuthSession != 0)
			s.captures.Store(fourth&capCapture != 0)
			s.videoPiP.Store(fourth&capVideoPiP != 0)
			s.folderHandles.Store(fourth&capFolderHandles != 0)
			s.folderPersist.Store(fourth&capFolderPersist != 0)
			s.fetchNoRedirect.Store(fourth&capFetchNoRedirect != 0)
			s.dataSync.Store(fourth&capDataSync != 0)
			env.NowPlaying = nowPlayingSupported(third, fifth)
			env.HardwareKeyboard = fifth&capHardwareKeyboard != 0
			s.nowPlayingCap.Store(env.NowPlaying)
			env.AgeRange = ageSignalsSupported(third, fifth)
			s.ageSignalsCap.Store(env.AgeRange)
			attestOK := attestSupported(third, fifth)
			s.attestCap.Store(attestOK)
			driver.SetAttestAvailable(attestOK)
			s.trimMemoryCap.Store(trimMemorySupported(third, fifth))
			s.compressedETC2.Store(sixth&capCompressedETC2 != 0)
			s.compressedASTC.Store(sixth&capCompressedASTC != 0)
			s.scrollTargetCap.Store(sixth&capScrollTarget != 0)
			s.imageStillCap.Store(sixth&capImageStill != 0)
			s.deviceCredentialCap.Store(sixth&capDeviceCredential != 0)
			s.headerSearchCap.Store(sixth&capHeaderSearch != 0)
			env.WideColor = sixth&capWideColor != 0
			env.Purchases = purchasesSupported(third, sixth)
			s.purchasesCap.Store(env.Purchases)
			// The bulk hello waits for the first environment, which says whether the runtime reads extended messages: one that does not keeps both sides on complete messages (errNoExtendedMessages).
			if s.extendedMessages.Load() && s.bulkHello.CompareAndSwap(false, true) {
				_ = s.sendExtended(extBulk, func(*writer) {})
			}
			env.Battery = readBattery()
			fillDeviceHints(&env)
			var densityChanged bool
			s.envMu.Lock()
			if !env.Equal(s.env) {
				densityChanged = env.PixelRatio != s.env.PixelRatio || env.TypeScale != s.env.TypeScale
				s.env = env
				s.ratio.Store(math.Float32bits(env.PixelRatio))
				if s.engine != nil {
					s.engine.SetEnvironment(env)
				}
			}
			s.envMu.Unlock()
			if densityChanged {
				s.invalidateTextSurface(0)
			}
		case msgSurface:
			s.surfaceReport(&r)
		case msgFolderReply:
			if fn, ok := andFolderReply.Get(); ok {
				fn(s, &r)
			}
		case msgPlayUpdateReply:
			s.playUpdateReply(&r)
		case msgDiscoveryReply:
			if fn, ok := andDiscoveryReplies.Get(); ok {
				fn(s, &r)
			}
		case msgDiskSpaceReply:
			if fn, ok := andDiskSpaceReplies.Get(); ok {
				fn(s, &r)
			}
		case msgAssetReply:
			s.assets.reply(&r)
		case msgSecretReply:
			s.secretReply(&r)
		case msgFetched:
			s.fetched(&r)
		case msgCaptureReply:
			surface, count, failure := r.u32(), r.u32(), r.str()
			s.dispatchTo(surface, driver.Event{Kind: driver.EventFiles, Count: count, Text: failure, Data: r.buf})
		case msgTestReply:
			if s.testReply != nil {
				s.testReply(&r)
			}
		case msgHost:
			s.hostMessage(&r)
		case msgSensorReport:
			if fn, ok := andSensors.Get(); ok {
				fn(s, payload)
			}
		case msgLiveReport:
			driver.ReportLiveUpdate(slices.Clone(payload))
		case msgTimeZone:
			// Go has no other way to change the zone: the store races with readers of time.Local, but it is one pointer, which none sees torn.
			time.Local = readTimeZone(&r)
		case msgRecordingReport:
			driver.ReportRecording(slices.Clone(payload))
		case msgDownloadReport:
			if progress, ok := unmarshalDownloadProgressJSON(payload); ok {
				driver.ReportDownload(progress)
			}
		case msgCanvasRequest:
			if cr := canvasReqs.Load(); cr != nil {
				cr.request(s, &r)
			}
		case msgCookiesSet:
			if wh := webViews.Load(); wh != nil {
				wh.cookiesSet(s, &r)
			}
		case msgScanReport:
			if fn, ok := andScanReports.Get(); ok {
				fn(s, &r)
			}
		case msgGamepad:
			readGamepad(&r)
		case msgPhysicalKey:
			s.physicalKey(&r)
		case msgAudioReport:
			if fn, ok := andAudioReport.Get(); ok {
				fn(s, &r)
			}
		case msgGameServicesReport:
			driver.ReportGameServices(slices.Clone(payload))
		case msgAttestReport:
			driver.ReportAttest(slices.Clone(payload))
		case msgGPUEvent:
			s.gpuEvent(&r)
		case msgAudioOutputReport:
			if fn, ok := andAudioOutReport.Get(); ok {
				fn(s, &r)
			}
		case msgCloudStorageReport:
			driver.ReportCloudStorage(slices.Clone(payload))
		case msgDataSyncReport:
			driver.ReportDataSync(slices.Clone(payload))
		case msgBackgroundRefresh:
			if s.background != nil {
				s.extendedMessages.Store(true)
				s.background.report(payload)
			}
		case msgAppShortcutsReply:
			if s.shortcuts != nil {
				s.shortcuts.report(payload)
			}
		case msgNowPlayingCommand:
			if fn, ok := andNowPlayingCmd.Get(); ok {
				fn(s, &r)
			}
		case msgAgeSignalsReply:
			if fn, ok := andAgeSignalsReply.Get(); ok {
				fn(s, payload)
			}
		case msgPurchaseReply:
			s.receivePurchaseReply(payload)
		case msgMemoryPressure:
			if level, ok := readMemoryPressure(&r); ok {
				s.dispatchTo(0, driver.Event{Kind: driver.EventMemoryPressure, Index: int(level)})
			}
		case msgDNS:
			servers := make([]string, r.u32())
			for i := range servers {
				servers[i] = r.str()
			}
			dnsServers.Store(&servers)
		}
	}
}

// init points os.TempDir at the app's cache, as Android gives an app's process no TMPDIR and its default, /data/local/tmp, is the shell's, and time.Local at the zone the runtime passes as TZ, which Go on Android does not read (timezone.go).
func init() {
	if dir := os.Getenv("NSGO_CACHE_DIR"); dir != "" && os.Getenv("TMPDIR") == "" {
		os.Setenv("TMPDIR", dir)
	}
	if tz := os.Getenv("TZ"); tz != "" {
		if loc, err := loadZone(tz); err == nil {
			time.Local = loc
		}
	}
}

// startEngine starts app's engine at size with the fold geometry g measured at it; test, when set, is what a test host opens it with.
func (s *surface) startEngine(app engine.App, size driver.Size, g driver.Geometry, opts Options, test *testOpen) {
	s.envMu.Lock()
	initialEnv := s.env
	s.envMu.Unlock()
	eopts := engine.Options{Updater: updateConfig.State(false), Size: size, Geometry: g, Environment: initialEnv, Appearance: opts.Appearance,
		AuthoredFontSizes: opts.AuthoredFontSizes, Host: s.hostOptions(), Secrets: keystore{s}, ReadAsset: s.readAsset}
	eopts.SetDirs(engine.AppDirs(""))
	if test != nil {
		eopts.UseTest(test.options, &test.pin)
		// A phone's screen is what it is.
		eopts.Size, eopts.Geometry = size, g
	}
	if opts.Perf || test != nil && test.options.FPS {
		s.perf = &performance{monitor: engine.NewPerfMonitor()}
		eopts.Perf = s.perf.monitor
		if test == nil {
			s.perf.showPanel = true
		}
		s.send(msgPerfPanel, func(w *writer) { w.flags(s.perf.showPanel) })
	}
	s.cacheDir = eopts.CacheDir
	eng := engine.Start(s, app, eopts)
	s.envMu.Lock()
	s.engine = eng
	if !s.env.Equal(initialEnv) {
		eng.SetEnvironment(s.env)
	}
	s.envMu.Unlock()
	close(s.started)
}

// testOpen is what a test host opens the app with: the test's options,
// the environment it pins and the runtime's size, once it starts.
type testOpen struct {
	options testhost.Options
	pin     engine.TestPin
	size    chan driver.Size
	// geometry is the fold geometry measured at the runtime's size, set before it is sent.
	geometry driver.Geometry
}

// readClipboard fills in what an EventClipboard carries in its data:
// "image", the PNG's size and the PNG in base64, "toolarge" and its
// bytes or "error" and why for one Java could not give, or "uri" lines of
// a file's file: URL.
func readClipboard(ev *driver.Event, data string) {
	for line := range strings.SplitSeq(data, "\n") {
		kind, rest, _ := strings.Cut(line, "\t")
		switch kind {
		case "uri":
			ev.URIs = append(ev.URIs, rest)
		case "image":
			f := strings.SplitN(rest, "\t", 3)
			if len(f) != 3 {
				continue
			}
			w, _ := strconv.Atoi(f[0])
			h, _ := strconv.Atoi(f[1])
			b, err := base64.StdEncoding.DecodeString(f[2])
			ev.Data = driver.ReadClipboardImage(b, driver.Size{Width: driver.Points(w), Height: driver.Points(h)}, err)
		case "toolarge":
			n, _ := strconv.Atoi(rest)
			ev.Data = &driver.ClipboardImage{TooLarge: n}
		case "error":
			ev.Data = &driver.ClipboardImage{Err: rest}
		}
	}
}

// enableImageLoad wires imageload's HTTP transport and disk cache on first use
// of images, audio, canvas images, shaders, or update checks.
func (s *surface) enableImageLoad() {
	if s == nil {
		return
	}
	s.imageLoadOnce.Do(func() {
		imageload.HTTP = s.httpGet
		imageload.HTTPNoRedirect = s.httpGetNoRedirect
		imageload.HTTPToFile = s.httpGetToFile
		imageload.UseDiskCache(s.cacheDir)
	})
}

func (s *surface) pickCacheDir() string {
	if s != nil && s.cacheDir != "" {
		return s.cacheDir
	}
	return os.Getenv("NSGO_CACHE_DIR")
}

// stage writes the data of the batch's saves and byte-backed shares that
// have no file on disk to the cache, for Java to read. A save that cannot
// be written fails at once, and Java, seeing no path, leaves it.
func (s *surface) stage(id uint32, b *driver.MountBatch) {
	for i := range b.Items {
		it := &b.Items[i]
		switch it.Kind {
		case driver.ItemSaveFile:
			if it.Save().Path != "" {
				continue
			}
			r := *it.Save()
			path, err := r.Stage(filepath.Join(os.Getenv("NSGO_CACHE_DIR"), "nsgo-save"))
			if err != nil {
				ev := driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: err.Error()}
				go s.dispatchTo(id, ev)
			} else {
				r.Path = path
				s.smu.Lock()
				if s.staged == nil {
					s.staged = map[uint64]string{}
				}
				s.staged[answerKey(id, it.Count)] = filepath.Dir(path)
				s.smu.Unlock()
			}
			it.Payload = &r
		case driver.ItemShare:
			r := *it.Share()
			var files []driver.SharedFile
			for j, f := range r.Files {
				if f.URI != "" {
					continue
				}
				if f.Path != "" {
					continue
				}
				if files == nil {
					files = append([]driver.SharedFile(nil), r.Files...)
				}
				path, err := f.Stage(filepath.Join(os.Getenv("NSGO_CACHE_DIR"), "nsgo-share"))
				if err != nil {
					continue
				}
				files[j].Path = path
			}
			if files != nil {
				r.Files = files
				it.Payload = &r
			}
		}
	}
}

// unstage removes what stage wrote for save, an answerKey, once Java answered it.
func (s *surface) unstage(save uint64) {
	s.smu.Lock()
	dir, ok := s.staged[save]
	delete(s.staged, save)
	s.smu.Unlock()
	if ok {
		os.RemoveAll(dir)
	}
}

// dnsServers are the DNS servers the runtime last reported.
var dnsServers atomic.Pointer[[]string]

// BeginCommit resets the per-commit text RPC time budget before core lays out a commit.
func (s *surface) BeginCommit() {
	if s.textRPC != nil {
		s.textRPC.beginCommit()
	}
}

// EndCommit closes the active commit budget window and arms recovery if any text
// RPC fell back transiently during the commit.
func (s *surface) EndCommit() {
	if s.textRPC != nil {
		s.textRPC.endCommit()
	}
}

func (s *surface) recoverText() {
	s.envMu.Lock()
	eng := s.engine
	s.envMu.Unlock()
	if eng != nil {
		eng.FontsChanged()
	}
}

func (s *surface) releaseTargets(targets []releaseTarget) {
	for _, t := range targets {
		_ = s.sendRelease(t.id, t.owner)
	}
}

func (s *surface) invalidateTextSurface(owner uint32) {
	if s.textCache == nil {
		return
	}
	s.releaseTargets(s.textCache.invalidateSurface(owner))
}

func (s *surface) dropTextSurface(owner uint32) {
	if s.textCache == nil {
		return
	}
	s.textCache.dropSurface(owner)
}

func (s *surface) invalidateTextFonts() {
	if s.textCache == nil {
		return
	}
	s.releaseTargets(s.textCache.invalidateFonts())
}

func (s *surface) getTextKeyBuf() *[]byte {
	if v := s.textKeyPool.Get(); v != nil {
		bp := v.(*[]byte)
		*bp = (*bp)[:0]
		return bp
	}
	b := make([]byte, 0, 256)
	return &b
}

func (s *surface) putTextKeyBuf(bp *[]byte) {
	if bp != nil && cap(*bp) <= 64<<10 {
		*bp = (*bp)[:0]
		s.textKeyPool.Put(bp)
	}
}

func (s *surface) requestTextReplyErr(kind byte, body func(*writer)) (textReply, error) {
	var start time.Time
	if s.perf != nil {
		start = time.Now()
	}
	id, reply := s.textRPC.call(kind, 0, body)
	if !start.IsZero() {
		s.perf.monitor.RecordTextRoundTrip(time.Since(start))
	}
	if reply.err != nil {
		if !errors.Is(reply.err, errTextClosed) && !errors.Is(reply.err, errTextBudgetExceeded) {
			logging.Errorf("android text %s %d: %v", textOperation(kind), id, reply.err)
		}
		return textReply{}, reply.err
	}
	return reply, nil
}

func (s *surface) requestTextReply(kind byte, body func(*writer)) (textReply, bool) {
	reply, err := s.requestTextReplyErr(kind, body)
	return reply, err == nil
}

func (s *surface) requestTextBatch(ops []textBatchOp) ([]textReply, error) {
	var start time.Time
	if s.perf != nil {
		start = time.Now()
	}
	id, replies, err := s.textRPC.callBatch(0, ops)
	if !start.IsZero() {
		s.perf.monitor.RecordTextRoundTrip(time.Since(start))
	}
	if err != nil {
		if !errors.Is(err, errTextClosed) && !errors.Is(err, errTextBudgetExceeded) {
			logging.Errorf("android text batch %d (%d ops): %v", id, len(ops), err)
		}
		return nil, err
	}
	return replies, nil
}

func (s *surface) requestText(kind byte, body func(*writer)) ([]byte, bool) {
	reply, ok := s.requestTextReply(kind, body)
	if !ok {
		return nil, false
	}
	return replyBytesCopy(&reply), true
}

func replyBytesCopy(reply *textReply) []byte {
	if reply.data != nil {
		return reply.data
	}
	if reply.inlineLen == 0 {
		return nil
	}
	out := make([]byte, reply.inlineLen)
	copy(out, reply.inline[:reply.inlineLen])
	return out
}

func (s *surface) receiveText(r *reader) {
	if len(r.buf) < 10 {
		logging.Errorf("android text: truncated reply")
		return
	}
	id, kind, failed := r.u64(), r.byte(), r.byte()
	var reply textReply
	if failed != 0 {
		if failed == 1 && len(r.buf) >= 4 && uint32(len(r.buf)-4) == binary.BigEndian.Uint32(r.buf) {
			reply = textReply{err: errors.New(r.str())}
		} else {
			reply = textReply{err: errors.New("malformed error reply")}
		}
	} else if len(r.buf) <= len(reply.inline) {
		reply.inlineLen = uint8(len(r.buf))
		copy(reply.inline[:], r.buf)
	} else {
		reply.data = slices.Clone(r.buf)
	}
	if !s.textRPC.complete(id, kind, reply) {
		logging.Errorf("android text: unexpected %s reply %d", textOperation(kind), id)
	}
}

// Prepare implements core.TextEngine for the first surface.
func (s *surface) Prepare(t *driver.AttributedText) driver.PreparedText {
	return s.prepare(0, t)
}

func (s *surface) prepare(owner uint32, t *driver.AttributedText) preparedText {
	p := preparedText{s: s, owner: owner, text: *t}
	// StaticLayout ellipsizes a head or a middle on one line only.
	p.cut = (t.Ellipsize == driver.EllipsizeHead || t.Ellipsize == driver.EllipsizeMiddle) && t.MaxLines > 1
	for _, a := range t.Attachments {
		p.attachments = append(p.attachments, a.Size)
	}
	bp := s.getTextKeyBuf()
	w := writer{(*bp)[:0]}
	writeTextPrepare(&w, t, owner)
	*bp = w.buf

	if s.textCache != nil {
		if entry := s.textCache.acquire(owner, *bp); entry != nil {
			s.putTextKeyBuf(bp)
			p.id = entry.id
			p.ready = true
			p.entry = entry
			return p
		}
	}

	if s.textRPC.isClosed() || s.textRPC.isBudgetExhausted() {
		s.putTextKeyBuf(bp)
		// Charge stats / arm recovery without blocking on the pipe.
		_, _ = s.requestTextReplyErr(textPrepare, func(*writer) {})
		return p
	}

	p.id = s.ids.Add(1)
	noJustify := t.Style.Align != driver.TextAlignJustify

	// When the runtime supports TEXT_BATCH, defer TEXT_PREPARE so the first
	// Measure or Layout fuses Prepare+Measure or Prepare+Layout into one round-trip.
	if s.textBatchCap.Load() && s.textCache != nil {
		surfGen, fontGen := s.textCache.snapshotGenerations(owner)
		key := string(*bp)
		s.putTextKeyBuf(bp)
		entry := s.textCache.newPendingEntry(owner, p.id, surfGen, fontGen, key, noJustify)
		p.ready = true
		p.entry = entry
		return p
	}

	var surfGen, fontGen uint64
	var key string
	if s.textCache != nil {
		surfGen, fontGen = s.textCache.snapshotGenerations(owner)
		key = string(*bp)
	}
	_, err := s.requestTextReplyErr(textPrepare, func(w *writer) {
		w.u32(p.id)
		w.buf = append(w.buf, *bp...)
	})
	s.putTextKeyBuf(bp)
	if err == nil {
		p.ready = true
		if s.textCache != nil {
			entry := s.textCache.newPendingEntry(owner, p.id, surfGen, fontGen, key, noJustify)
			evicted := s.textCache.commitPrepared(entry)
			s.releaseTargets(evicted)
			p.entry = entry
		}
	} else if isTransientTextError(err) {
		p.maybeOnJava = true
	}
	return p
}

// preparedText is text Java keeps under id until Release, and the sizes
// of its attachments.
type preparedText struct {
	s           *surface
	id          uint32
	owner       uint32
	attachments []driver.Size
	text        driver.AttributedText
	ready       bool
	// cut means Layout cuts the last line at its head or middle.
	cut         bool
	maybeOnJava bool
	entry       *preparedCacheEntry
}

func (p preparedText) entryID() uint32 {
	if p.entry != nil && p.s.textCache != nil {
		p.s.textCache.mu.Lock()
		id := p.entry.id
		p.s.textCache.mu.Unlock()
		return id
	}
	return p.id
}

func (p preparedText) entryNeedsPrepare() bool {
	if p.entry == nil || p.s.textCache == nil {
		return false
	}
	p.s.textCache.mu.Lock()
	need := !p.entry.preparedOnJava && !p.entry.failed
	p.s.textCache.mu.Unlock()
	return need
}

func (p preparedText) entryFailed() bool {
	if p.entry == nil || p.s.textCache == nil {
		return false
	}
	p.s.textCache.mu.Lock()
	failed := p.entry.failed
	p.s.textCache.mu.Unlock()
	return failed
}

func parseMeasureSize(data []byte) (driver.Size, bool) {
	if len(data) != 8 {
		return driver.Size{}, false
	}
	r := reader{data}
	return driver.Size{Width: r.points(), Height: r.points()}, true
}

func encodePrepareOpBody(id uint32, key string) []byte {
	w := writer{make([]byte, 0, 4+len(key))}
	w.u32(id)
	w.buf = append(w.buf, key...)
	return w.buf
}

func encodeMeasureOpBody(id uint32, maxWidth driver.Points, owner uint32) []byte {
	w := writer{make([]byte, 0, 12)}
	w.u32(id)
	w.points(maxWidth)
	w.u32(owner)
	return w.buf
}

func encodeLayoutOpBody(prepID, layoutID uint32, width driver.Points, owner uint32) []byte {
	w := writer{make([]byte, 0, 16)}
	w.u32(prepID)
	w.u32(layoutID)
	w.points(width)
	w.u32(owner)
	return w.buf
}

func encodeLayoutLinesOpBody(layoutID, owner uint32) []byte {
	w := writer{make([]byte, 0, 8)}
	w.u32(layoutID)
	w.u32(owner)
	return w.buf
}

func (p preparedText) prepareAndMeasureBatch(maxWidth driver.Points) (driver.Size, bool) {
	e := p.entry
	id := p.entryID()
	ops := [2]textBatchOp{
		{kind: textPrepare, body: encodePrepareOpBody(id, e.key)},
		{kind: textMeasure, body: encodeMeasureOpBody(id, maxWidth, p.owner)},
	}
	replies, err := p.s.requestTextBatch(ops[:])
	if err != nil {
		if isTransientTextError(err) {
			p.s.textCache.mu.Lock()
			e.maybeOnJava = true
			p.s.textCache.mu.Unlock()
		}
		return driver.Size{}, false
	}
	if replies[0].err != nil {
		logging.Errorf("android text batch prepare: %v", replies[0].err)
		p.s.textCache.mu.Lock()
		e.failed = true
		p.s.textCache.mu.Unlock()
		return driver.Size{}, false
	}
	evicted := p.s.textCache.commitPrepared(e)
	p.s.releaseTargets(evicted)
	if replies[1].err != nil {
		logging.Errorf("android text batch measure: %v", replies[1].err)
		return driver.Size{}, false
	}
	size, ok := parseMeasureSize(replies[1].bytes())
	if !ok {
		logging.Errorf("android text measure: malformed size")
		return driver.Size{}, false
	}
	p.s.textCache.recordMeasure(e, maxWidth, size)
	return size, true
}

func (p preparedText) resetStaleEntryForReprepare() uint32 {
	e := p.entry
	p.s.textCache.evict(e)
	newID := p.s.ids.Add(1)
	surfGen, fontGen := p.s.textCache.snapshotGenerations(p.owner)
	p.s.textCache.mu.Lock()
	e.id = newID
	e.surfaceGen = surfGen
	e.fontGen = fontGen
	e.evicted = false
	e.failed = false
	e.preparedOnJava = false
	e.maybeOnJava = false
	p.s.textCache.mu.Unlock()
	return newID
}

func (p preparedText) reprepareAndMeasure(maxWidth driver.Points) (driver.Size, bool) {
	newID := p.resetStaleEntryForReprepare()
	if p.s.textBatchCap.Load() {
		return p.prepareAndMeasureBatch(maxWidth)
	}
	e := p.entry
	if _, err := p.s.requestTextReplyErr(textPrepare, func(w *writer) {
		w.u32(newID)
		w.buf = append(w.buf, e.key...)
	}); err != nil {
		if isTransientTextError(err) {
			p.s.textCache.mu.Lock()
			e.maybeOnJava = true
			p.s.textCache.mu.Unlock()
		}
		return driver.Size{}, false
	}
	evicted := p.s.textCache.commitPrepared(e)
	p.s.releaseTargets(evicted)
	reply, err := p.s.requestTextReplyErr(textMeasure, func(w *writer) {
		w.u32(newID)
		w.points(maxWidth)
		w.u32(p.owner)
	})
	if err != nil {
		return driver.Size{}, false
	}
	size, ok := parseMeasureSize(reply.bytes())
	if !ok {
		logging.Errorf("android text measure: malformed size")
		return driver.Size{}, false
	}
	p.s.textCache.recordMeasure(e, maxWidth, size)
	return size, true
}

// Measure asks the runtime's StaticLayout and estimates the size on failure.
func (p preparedText) Measure(maxWidth driver.Points) driver.Size {
	if !p.ready || p.entryFailed() {
		return engine.ApproximateTextSize(&p.text, maxWidth)
	}
	if p.entry != nil && p.s.textCache != nil {
		if size, ok := p.s.textCache.lookupMeasure(p.entry, maxWidth); ok {
			return size
		}
		if p.entryNeedsPrepare() {
			if size, ok := p.prepareAndMeasureBatch(maxWidth); ok {
				return size
			}
			return engine.ApproximateTextSize(&p.text, maxWidth)
		}
	}
	id := p.entryID()
	reply, err := p.s.requestTextReplyErr(textMeasure, func(w *writer) {
		w.u32(id)
		w.points(maxWidth) // Auto, a NaN, does not wrap
		w.u32(p.owner)
	})
	if isUnknownPreparedTextError(err) && p.entry != nil && p.s.textCache != nil {
		if size, ok := p.reprepareAndMeasure(maxWidth); ok {
			return size
		}
		return engine.ApproximateTextSize(&p.text, maxWidth)
	}
	if err == nil {
		if size, ok := parseMeasureSize(reply.bytes()); ok {
			if p.entry != nil && p.s.textCache != nil {
				p.s.textCache.recordMeasure(p.entry, maxWidth, size)
			}
			return size
		}
		logging.Errorf("android text measure: malformed size")
	}
	return engine.ApproximateTextSize(&p.text, maxWidth)
}

func (p preparedText) fillLayoutReply(l *textLayout, data []byte) {
	if len(data) < 4 {
		logging.Errorf("android text layout: missing attachments count")
		return
	}
	r := reader{data}
	n := int(r.u32())
	if n > len(r.buf)/8 || len(r.buf) != n*8 {
		logging.Errorf("android text layout: malformed attachment boxes")
		return
	}
	l.native = true
	if n > 0 {
		l.attachments = make([]attachmentBox, n)
		l.sizes = p.attachments
		for i := range l.attachments {
			x, y := r.points(), r.points()
			l.attachments[i] = attachmentBox{driver.Point{X: x, Y: y}, !math.IsNaN(float64(x))}
		}
	}
}

func (p preparedText) prepareAndLayoutBatch(l *textLayout, width driver.Points) bool {
	e := p.entry
	id := p.entryID()
	ops := [2]textBatchOp{
		{kind: textPrepare, body: encodePrepareOpBody(id, e.key)},
		{kind: textLayoutOp, body: encodeLayoutOpBody(id, l.id, width, p.owner)},
	}
	replies, err := p.s.requestTextBatch(ops[:])
	if err != nil {
		if isTransientTextError(err) {
			p.s.textCache.mu.Lock()
			e.maybeOnJava = true
			p.s.textCache.mu.Unlock()
		}
		return false
	}
	if replies[0].err != nil {
		logging.Errorf("android text batch prepare: %v", replies[0].err)
		p.s.textCache.mu.Lock()
		e.failed = true
		p.s.textCache.mu.Unlock()
		return false
	}
	evicted := p.s.textCache.commitPrepared(e)
	p.s.releaseTargets(evicted)
	if replies[1].err != nil {
		logging.Errorf("android text batch layout: %v", replies[1].err)
		return false
	}
	p.fillLayoutReply(l, replies[1].bytes())
	return l.native
}

// Layout asks Java to keep the final StaticLayout for the upcoming mount.
func (p preparedText) Layout(size driver.Size) driver.TextLayout {
	if p.cut && p.ready {
		if l := p.layoutCut(size); l != nil {
			return l
		}
	}
	l := &textLayout{s: p.s, owner: p.owner}
	if !p.ready || p.entryFailed() {
		return l
	}
	l.id = p.s.ids.Add(1)
	if p.entry != nil && p.s.textCache != nil && p.entryNeedsPrepare() {
		p.prepareAndLayoutBatch(l, size.Width)
		return l
	}
	id := p.entryID()
	reply, err := p.s.requestTextReplyErr(textLayoutOp, func(w *writer) {
		w.u32(id)
		w.u32(l.id)
		w.points(size.Width)
		w.u32(p.owner)
	})
	if isUnknownPreparedTextError(err) && p.entry != nil && p.s.textCache != nil {
		newID := p.resetStaleEntryForReprepare()
		if p.s.textBatchCap.Load() {
			p.prepareAndLayoutBatch(l, size.Width)
			return l
		}
		e := p.entry
		if _, perr := p.s.requestTextReplyErr(textPrepare, func(w *writer) {
			w.u32(newID)
			w.buf = append(w.buf, e.key...)
		}); perr != nil {
			if isTransientTextError(perr) {
				p.s.textCache.mu.Lock()
				e.maybeOnJava = true
				p.s.textCache.mu.Unlock()
			}
			return l
		}
		evicted := p.s.textCache.commitPrepared(e)
		p.s.releaseTargets(evicted)
		reply, err = p.s.requestTextReplyErr(textLayoutOp, func(w *writer) {
			w.u32(newID)
			w.u32(l.id)
			w.points(size.Width)
			w.u32(p.owner)
		})
	}
	if err != nil {
		return l
	}
	p.fillLayoutReply(l, reply.bytes())
	return l
}

func (p preparedText) Release() {
	if p.entry != nil && p.s.textCache != nil {
		if target, ok := p.s.textCache.release(p.entry); ok {
			_ = p.s.sendRelease(target.id, target.owner)
		}
		return
	}
	if p.id != 0 && (p.ready || p.maybeOnJava) {
		_ = p.s.sendRelease(p.id, p.owner)
	}
}

func (p preparedText) layoutCutWholeLinesBatched(whole *driver.AttributedText, size driver.Size) []driver.TextLine {
	prepID := p.s.ids.Add(1)
	layID := p.s.ids.Add(1)
	var prepBuf writer
	prepBuf.u32(prepID)
	writeTextPrepare(&prepBuf, whole, p.owner)
	ops := [3]textBatchOp{
		{kind: textPrepare, body: prepBuf.buf},
		{kind: textLayoutOp, body: encodeLayoutOpBody(prepID, layID, size.Width, p.owner)},
		{kind: textLines, body: encodeLayoutLinesOpBody(layID, p.owner)},
	}
	replies, err := p.s.requestTextBatch(ops[:])
	_ = p.s.sendRelease(layID, p.owner)
	_ = p.s.sendRelease(prepID, p.owner)
	if err != nil || replies[0].err != nil || replies[1].err != nil || replies[2].err != nil {
		return nil
	}
	return parseTextLines(replies[2].bytes())
}

// layoutCut lays p out with its last line's rest cut at its head or
// middle, as driver.AttributedText.CutRest does, from where StaticLayout
// breaks its lines at size's width; nil when the lines fit.
func (p preparedText) layoutCut(size driver.Size) driver.TextLayout {
	whole := p.text
	whole.MaxLines = 0
	var lines []driver.TextLine
	if p.s.textBatchCap.Load() {
		lines = p.layoutCutWholeLinesBatched(&whole, size)
	} else {
		q := p.s.prepare(p.owner, &whole)
		ql := q.Layout(size).(*textLayout)
		lines = ql.TextLines()
		ql.Release()
		q.Release()
	}
	if len(lines) <= p.text.MaxLines {
		return nil
	}
	fits := func(c *driver.AttributedText) bool {
		r := p.s.prepare(p.owner, c)
		defer r.Release()
		return r.Measure(driver.Auto).Width <= size.Width+0.01
	}
	cut := p.text.CutRest(lines[p.text.MaxLines-1].Start, fits)
	r := p.s.prepare(p.owner, &cut)
	defer r.Release()
	l := r.Layout(size).(*textLayout)
	// Attachments by the app's indices: those cut out are hidden.
	if n := len(p.text.Attachments); n > 0 {
		boxes, sizes := make([]attachmentBox, n), make([]driver.Size, n)
		for k, o := range cut.Origin {
			if k < len(l.attachments) && o < n {
				boxes[o], sizes[o] = l.attachments[k], l.sizes[k]
			}
		}
		l.attachments, l.sizes = boxes, sizes
	}
	return l
}

// textLayout names a StaticLayout Java built, and where it put the
// text's attachments. The runtime drops the layout itself when a later
// ItemText replaces it or its view is deleted.
type textLayout struct {
	native      bool
	id          uint32
	owner       uint32
	s           *surface
	attachments []attachmentBox
	sizes       []driver.Size

	linesMu     sync.Mutex
	linesLoaded bool
	cachedLines []driver.TextLine

	caretMu     sync.Mutex
	caretLoaded bool
	caretCache  driver.CaretLayout
	released    bool
}

func (l *textLayout) loadCarets() driver.CaretLayout {
	l.caretMu.Lock()
	if l.caretLoaded {
		out := l.caretCache
		l.caretMu.Unlock()
		return out
	}
	if l.released || !l.native {
		l.caretMu.Unlock()
		return nil
	}
	l.caretMu.Unlock()

	reply, err := l.s.requestTextReplyErr(textCarets, func(w *writer) {
		w.u32(l.id)
		w.u32(l.owner)
	})
	if err != nil {
		// Transient timeouts must not permanently poison hit testing with empty carets.
		if !isTransientTextError(err) {
			l.caretMu.Lock()
			l.caretLoaded = true
			l.caretMu.Unlock()
		}
		return nil
	}
	out, ok := readCarets(reply.bytes())
	if !ok {
		logging.Errorf("android text carets: malformed lines")
		l.caretMu.Lock()
		l.caretLoaded = true
		l.caretMu.Unlock()
		return nil
	}
	l.caretMu.Lock()
	l.caretCache = out
	l.caretLoaded = true
	l.caretMu.Unlock()
	return out
}

// HitTest implements driver.TextHitTester.
func (l *textLayout) HitTest(p driver.Point) driver.Caret { return l.loadCarets().HitTest(p) }

// CaretRect implements driver.TextHitTester.
func (l *textLayout) CaretRect(c driver.Caret) (driver.Bounds, bool) {
	return l.loadCarets().CaretRect(c)
}

// RangeRects implements driver.TextHitTester.
func (l *textLayout) RangeRects(start, end int, out []driver.Bounds) []driver.Bounds {
	return l.loadCarets().RangeRects(start, end, out)
}

// caretLines asks Java where the StaticLayout's characters are, which it
// keeps while a text view shows it, and waits for the answer.
func (l *textLayout) caretLines() driver.CaretLayout {
	return l.loadCarets()
}

// readCarets reads each line's UTF-16 range, box and direction, then its clusters.
func readCarets(data []byte) (driver.CaretLayout, bool) {
	if len(data) < 4 {
		return nil, false
	}
	r := reader{data}
	n := int(r.u32())
	if n > len(r.buf)/29 {
		return nil, false
	}
	out := make(driver.CaretLayout, n)
	for i := range out {
		if len(r.buf) < 29 {
			return nil, false
		}
		l := &out[i]
		l.Start, l.End = int(r.u32()), int(r.u32())
		l.Box = driver.Bounds{Origin: driver.Point{X: r.points(), Y: r.points()},
			Size: driver.Size{Width: r.points(), Height: r.points()}}
		l.RTL = r.byte() != 0
		n := int(r.u32())
		if n > len(r.buf)/17 {
			return nil, false
		}
		l.Clusters = make([]driver.CaretCluster, n)
		for k := range l.Clusters {
			c := &l.Clusters[k]
			c.Start, c.End = int(r.u32()), int(r.u32())
			c.Left, c.Right = r.points(), r.points()
			c.RTL = r.byte() != 0
		}
	}
	return out, len(r.buf) == 0
}

func parseTextLines(data []byte) []driver.TextLine {
	if len(data) < 4 {
		logging.Errorf("android text lines: missing line count")
		return nil
	}
	r := reader{data}
	n := int(r.u32())
	if n > len(r.buf)/40 || len(r.buf) != n*40 {
		logging.Errorf("android text lines: malformed lines")
		return nil
	}
	lines := make([]driver.TextLine, n)
	for i := range lines {
		l := &lines[i]
		l.Start, l.End = int(r.u32()), int(r.u32()) // UTF-8 offsets
		l.Bounds = driver.Bounds{Origin: driver.Point{X: r.points(), Y: r.points()},
			Size: driver.Size{Width: r.points(), Height: r.points()}}
		l.Ascender, l.Descender, l.CapHeight, l.XHeight = r.points(), r.points(), r.points(), r.points()
	}
	return lines
}

// TextLines implements core.LineLayout, through the runtime's StaticLayout.
func (l *textLayout) TextLines() []driver.TextLine {
	if !l.native {
		return nil
	}
	l.linesMu.Lock()
	if l.linesLoaded {
		out := l.cachedLines
		l.linesMu.Unlock()
		return out
	}
	l.linesMu.Unlock()

	reply, err := l.s.requestTextReplyErr(textLines, func(w *writer) {
		w.u32(l.id)
		w.u32(l.owner)
	})
	if err != nil {
		return nil
	}
	lines := parseTextLines(reply.bytes())
	if lines == nil {
		return nil
	}
	l.linesMu.Lock()
	l.cachedLines = lines
	l.linesLoaded = true
	l.linesMu.Unlock()
	return lines
}

// attachmentBox is the top left of an attachment in the content box.
type attachmentBox struct {
	origin driver.Point
	shown  bool
}

// Release frees a StaticLayout that no mount batch will name.
func (l *textLayout) Release() {
	l.caretMu.Lock()
	l.released = true
	l.caretMu.Unlock()
	if l.id != 0 {
		_ = l.s.sendRelease(l.id, l.owner)
	}
}

// Attachment implements core.AttachmentLayout.
func (l *textLayout) Attachment(i int) (driver.Bounds, bool) {
	if i < 0 || i >= len(l.attachments) || i >= len(l.sizes) || !l.attachments[i].shown {
		return driver.Bounds{}, false
	}
	return driver.Bounds{Origin: l.attachments[i].origin, Size: l.sizes[i]}, true
}

// RequestFrame implements engine.Platform: Java answers with msgFrame
// when its next Choreographer frame begins, before it steps the native
// animations.
func (s *surface) RequestFrame() {
	s.frameWanted.Store(true)
	s.send(msgWantFrame, func(*writer) {})
}

// SetPreferredFrameRate sets the window's refresh hint and callback
// cadence in the Android runtime.
func (s *surface) SetPreferredFrameRate(rate driver.FrameRateRange) {
	s.setFrameRate(0, rate)
}

func (s *surface) setFrameRate(id uint32, rate driver.FrameRateRange) {
	// A runtime that reads no extended messages keeps its default cadence (errNoExtendedMessages).
	_ = s.sendExtended(extFrameRate, func(w *writer) {
		w.u32(id)
		w.float(rate.Preferred)
	})
}

func (s *surface) surfaceEngine() *engine.Engine {
	if eng := s.boundEngine.Load(); eng != nil {
		return eng
	}
	return s.engine
}

// BindEngine implements engine.EngineBinder.
func (s *surface) BindEngine(e *engine.Engine) {
	s.boundEngine.Store(e)
}

// BarrierCapabilities implements engine.BarrierReporter: WaitApplied completes
// once the batch has been written to the Java runtime pipe; WaitPresented is
// unsupported until the Java runtime emits a Choreographer presentation ack.
func (s *surface) BarrierCapabilities() engine.BarrierCapabilities {
	return engine.BarrierCapabilities{Applied: true, Presented: false}
}

// Mount implements engine.Platform: the commit and any follow-up shader
// pixel batches, then the loads of the image sources it changed.
func (s *surface) Mount(b *driver.MountBatch) {
	s.MountCommit(0, b)
}

// MountCommit implements engine.SequencedMounter.
func (s *surface) MountCommit(seq uint64, b *driver.MountBatch) {
	b = s.openOverlays(b)
	if err := s.mount(&s.main, b); err == nil && seq > 0 {
		if eng := s.surfaceEngine(); eng != nil {
			eng.MarkApplied(0, seq)
		}
	}
}

// mount sends the batch of v's tree to Java, which names its surface, and loads the image sources it changed.
func (s *surface) mount(v *treeView, b *driver.MountBatch) error {
	if v.detached.Load() {
		// Services keep running while the native tree is absent. A root of zero marks a control-only batch, safe for a detached runtime.
		control := &driver.MountBatch{}
		for _, it := range b.Items {
			if it.ID == 0 {
				control.Items = append(control.Items, it)
			}
		}
		if len(control.Items) == 0 {
			return nil
		}
		b = control
	}
	b = filterExtendedSensors(s.extendedSensors.Load(), b, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
	b = filterAuthSessions(s.authSessions.Load(), b, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
	b = filterCaptures(s.captures.Load(), b, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
	b = filterWebSubresources(s.webSubresources.Load(), b, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
	b = filterWebDataStore(b, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
	b = filterWebProxy(b, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
	b = filterWebSnapshots(s.webSnapshots.Load(), b, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
	b = filterDeviceCredentials(s.deviceCredentialCap.Load(), b, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
	b = s.withoutUpdateChecks(v.id, withoutDesktopItems(b))
	if wh := webViews.Load(); wh != nil {
		b = wh.withoutCookies(s, v.id, b)
	}
	if fn, ok := andCameras.Get(); ok {
		b = fn(s, v.id, b)
	}
	b = withoutOffscreenReleases(b)
	if fn, ok := andAudioLimit.Get(); ok {
		b = fn(s, v.id, b)
	}
	// A runtime that reads extClipboard takes every text write and clear through it, so text writes keep their order among themselves. An image, items or files write stays in the batch, and as each write replaces the clipboard, the commit's last write decides what it holds: when that is text after another kind, the extClipboard messages go after the batch, else before it.
	clipboardExt := s.protocolFeatures.Load()&featClipboard != 0
	var clipboardAfter []driver.MountItem
	if clipboardExt {
		otherWrite, textLast := false, false
		for i := range b.Items {
			switch b.Items[i].Kind {
			case driver.ItemSetClipboard:
				textLast = true
			case driver.ItemSetClipboardImage, driver.ItemSetClipboardItems, driver.ItemSetClipboardFiles:
				otherWrite, textLast = true, false
			}
		}
		if otherWrite && textLast {
			clipboardAfter = []driver.MountItem{}
		}
	}
	// Disk space and discovery use messages of their own, disk space on a worker. Android has no file manager an app can reveal in or trash through, and keeps no local network from an app at the runtime's target SDK, so Go answers that permission. Go also loads images itself, so image size queries and encoded-byte cache limits stay in Go instead of reaching Java. A test's observer may hold the batch, so filter these items from a copy.
	allItems := b.Items
	outsideBatch := func(it driver.MountItem) bool {
		return it.Kind == driver.ItemRevealFile || it.Kind == driver.ItemTrashFile ||
			it.Kind == driver.ItemOpenDirectory || it.Kind == driver.ItemReleaseDirectory ||
			it.Kind == driver.ItemRenderDrawing ||
			it.Kind == driver.ItemDiskSpace || it.Kind == driver.ItemDiscovery ||
			it.Kind == driver.ItemNowPlaying || it.Kind == driver.ItemAgeRange ||
			it.Kind == driver.ItemPurchase || it.Kind == driver.ItemTrimMemory ||
			it.Kind == driver.ItemClearTextSelection ||
			it.Kind == driver.ItemImageInfo || it.Kind == driver.ItemImageCacheLimit ||
			it.Kind == driver.ItemClearClipboard || it.Kind == driver.ItemSetClipboard && clipboardExt ||
			it.Kind == driver.ItemPermission && it.Permission().Name == driver.PermissionLocalNetwork
	}
	if slices.ContainsFunc(b.Items, outsideBatch) {
		for _, it := range b.Items {
			switch it.Kind {
			case driver.ItemRevealFile, driver.ItemTrashFile:
				s.dispatchTo(v.id, driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoFileRevealer})
			case driver.ItemOpenDirectory:
				if fn, ok := andOpenDir.Get(); ok {
					fn(s, v.id, it.Count, it.Value)
				}
			case driver.ItemReleaseDirectory:
				if fn, ok := andReleaseDir.Get(); ok {
					fn(s, v.id, it.Count, it.Value)
				}
			case driver.ItemRenderDrawing:
				s.dispatchTo(v.id, driver.Event{Kind: driver.EventFiles, Count: it.Count, Text: driver.NoDrawingRenderer})
			case driver.ItemDiskSpace:
				if fn, ok := andDiskSpaces.Get(); ok {
					fn(s, v.id, it.Count, it.Value)
				}
			case driver.ItemDiscovery:
				if fn, ok := andDiscoveries.Get(); ok {
					fn(s, v.id, it.Count, it.Discovery())
				}
			case driver.ItemNowPlaying:
				if fn, ok := andNowPlaying.Get(); ok {
					fn(s, it.Count, it.NowPlaying())
				}
			case driver.ItemAgeRange:
				if fn, ok := andAgeSignals.Get(); ok {
					fn(s, v.id, it.Count)
				}
			case driver.ItemPurchase:
				if fn, ok := andPurchases.Get(); ok {
					fn(s, v.id, it.Count, it.Purchase())
				} else {
					s.dispatchTo(v.id, driver.Event{
						Kind:  driver.EventPurchase,
						Count: it.Count,
						Data:  &driver.PurchaseAnswer{Error: driver.PurchasesUnavailable},
					})
				}
			case driver.ItemSetClipboard, driver.ItemClearClipboard:
				// Without extClipboard a text write stays in the batch, unmarked, and a clear is dropped.
				if clipboardAfter != nil {
					clipboardAfter = append(clipboardAfter, it)
				} else if clipboardExt {
					s.sendClipboardItem(it)
				}
			case driver.ItemTrimMemory:
				imageload.Trim()
				if s.trimMemoryCap.Load() {
					_ = s.sendExtended(extTrimMemory, func(*writer) {})
				}
			case driver.ItemPermission:
				driver.AnswerPermission(it.Count, *it.Permission(), func(string) int { return driver.PermissionNotGated }, func(ev driver.Event) { s.dispatchTo(v.id, ev) })
			}
		}
		out := *b
		out.Items = slices.DeleteFunc(slices.Clone(b.Items), outsideBatch)
		b = &out
	}
	s.reportUnsupportedPiP(v.id, b)
	if cr := canvasReqs.Load(); cr != nil {
		cr.update(&s.canvasRequests, v.id, b)
	}
	var frames []pixelFrame
	var requests []uint32
	var loads []imageLoad
	if fn, ok := andImages.Get(); ok {
		requests, loads = fn(s, v, b, &frames)
	}
	var canvasesMap map[int][]string
	if ch := canvases.Load(); ch != nil {
		canvasesMap = ch.trackPixels(v, b, &frames)
	}
	s.stage(v.id, b)
	for i := range b.Items {
		it := &b.Items[i]
		switch it.Kind {
		case driver.ItemPickDirectories:
			if fn, ok := andPickFolders.Get(); ok {
				fn(s, answerKey(v.id, it.Count))
			}
		case driver.ItemText:
			if l, ok := it.Text.Layout.(*textLayout); ok && !l.native {
				// A timed-out layout may have reached Java. Release its ID
				// before the batch, which sends an empty layout instead.
				l.Release()
			}
		}
	}
	var nativeItems []nativeItem
	if nh := natives.Load(); nh != nil {
		nativeItems = nh.track(s, v.id, b)
	}
	for i := range b.Items {
		if b.Items[i].Kind == driver.ItemDirection {
			v.language = b.Items[i].Language
		}
	}
	first := !v.defaultsSent
	v.defaultsSent = true
	var sendErr error
	for batch := b; ; {
		var shaderItems []shaderItem
		var pending []driver.MountItem
		if sh := shaders.Load(); sh != nil {
			shaderItems, pending = sh.track(s, v, batch)
		}
		err := s.sendBatch(frames, func(w *writer) {
			w.u32(v.id)
			encodeBatch(w, batch, first, s.scrollTargetCap.Load(), s.nativeCheckpointCap.Load(), s.imageStillCap.Load(), s.deviceCredentialCap.Load(), s.headerSearchCap.Load(), v.language, requests, nativeItems, shaderItems, canvasesMap)
		})
		if err != nil {
			sendErr = err
			break
		}
		if v.id == 0 && s.perf != nil && !batch.Sent.IsZero() {
			// Record Go-side encode + pipe flush handoff latency on the primary surface
			// (matching other backends' RecordLatency; Java UI queue wait is measured by Perfetto/gfxinfo).
			s.perf.monitor.RecordLatency(time.Since(batch.Sent))
		}
		if len(pending) == 0 {
			break
		}
		// A fresh budget can send at least one deferred copy per batch.
		// Keep these batches ahead of the next commit to this tree.
		batch = &driver.MountBatch{Root: b.Root, Items: pending}
		first, requests, nativeItems, frames, canvasesMap = false, nil, nil, nil, nil
	}
	for i := range clipboardAfter {
		s.sendClipboardItem(clipboardAfter[i])
	}
	s.releasePrograms()
	if fn, ok := andAudioStage.Get(); ok {
		fn(s, v.id, b)
	}
	if loadFn, ok := andImageLoad.Get(); ok {
		for _, l := range loads {
			go loadFn(s, l)
		}
	}
	// Go loads the images Java shows, so it answers ImageSize and enforces imageload's encoded-byte budget and KeepImage pins too.
	for i := range allItems {
		switch it := allItems[i]; it.Kind {
		case driver.ItemImageInfo:
			if fn, ok := andImageSizes.Get(); ok {
				fn(s, v.id, it)
			}
		case driver.ItemImageCacheLimit:
			if fn, ok := andImageCacheLimit.Get(); ok {
				fn(it.Bytes)
			}
		case driver.ItemKeepImage:
			if fn, ok := andImageKeep.Get(); ok {
				fn(v, it.Value)
			}
		case driver.ItemReleaseImage:
			if fn, ok := andImageRelease.Get(); ok {
				fn(v, it.Value)
			}
		}
	}
	return sendErr
}

// treeView is what Go keeps of a tree a view of the runtime shows, on the engine goroutine: the activity's, the first surface, or an overlay's.
type treeView struct {
	// id is the surface's, 0 for the activity's view.
	id uint32
	// language is the app's language from driver.ItemDirection, used for any
	// fallback dismissal action if an empty AlertConfig bypasses core.ShowAlert.
	language string
	// defaultsSent is set once a batch carried the defaults.
	defaultsSent bool
	detached     atomic.Bool
	images       map[driver.NodeID]*imageView
	// canvasPixels keeps the copies Java's mounted drawings hold, preventing their address-based keys from being reused.
	canvasPixels map[driver.NodeID]map[string]*image.RGBA
	// shaderPixels are the copies of pixels each shader view was sent last, by image, which Java keeps.
	shaderPixels map[driver.NodeID][]*image.RGBA
	// shaders are the programs the shader views draw.
	shaders map[driver.NodeID]*glProgram
}

// target is the Engine of surface id, for the reader goroutine: the first's, else an attached overlay's that has not ended, else nil.
func (s *surface) target(id uint32) *engine.Engine {
	if id == 0 {
		return s.engine
	}
	s.omu.Lock()
	defer s.omu.Unlock()
	if o := s.overlays[id]; o != nil && !o.ended {
		return o.engine
	}
	return nil
}

// dispatchTo reports ev to surface id from any goroutine, once the first surface's engine started; an overlay gone takes nothing.
func (s *surface) dispatchTo(id uint32, ev driver.Event) {
	<-s.started
	if e := s.target(id); e != nil {
		e.Dispatch(ev)
	}
}

// answerKey keys a service request Java answers by the surface that asked and its count, which each tree numbers on its own.
func answerKey(surface, count uint32) uint64 { return uint64(surface)<<32 | uint64(count) }

// imageView is what Go keeps of an image view: the sources of its
// current request and how to stop loading them.
type imageView struct {
	source, placeholder driver.ImageSource
	sampling            driver.ImageSampling
	still               bool
	events              driver.EventMask
	request             uint32
	cancel              context.CancelFunc
	size                driver.Size // the view's, which an SVG is drawn for
	// A pixel source keeps the same request across frames. A style update with the same copy sends no pixels.
	pixels          *image.RGBA
	pixelColorSpace driver.ImageColorSpace
}

func (v *imageView) stop() {
	if v.cancel != nil {
		v.cancel()
	}
}

// imageLoad fetches the sources of one request of an image view, node id of surface's tree.
type imageLoad struct {
	ctx                 context.Context
	surface             uint32
	id                  driver.NodeID
	request             uint32
	source, placeholder driver.ImageSource
	events              driver.EventMask
	size                driver.Size
}

// trackImages follows the image views of b. A view whose sources change
// gets a new request number, which its ItemImage carries and its bytes
// name, so Java drops the bytes of requests it has moved past. It returns
// the request of each ItemImage in b, in order, and the loads to start.
func (s *surface) trackImages(tv *treeView, b *driver.MountBatch, frames *[]pixelFrame) ([]uint32, []imageLoad) {
	var requests []uint32
	var loads []imageLoad
	images := tv.images
	for i := range b.Items {
		it := &b.Items[i]
		v := images[it.ID]
		switch it.Kind {
		case driver.ItemCreate, driver.ItemDelete:
			if v != nil {
				v.stop()
				delete(images, it.ID)
			}
			if it.Kind == driver.ItemCreate && it.View == driver.KindImage {
				images[it.ID] = &imageView{}
			}
		case driver.ItemEvents:
			if v != nil {
				v.events = it.Events
			}
		case driver.ItemFrame:
			if v != nil {
				v.size = it.Frame.Size
			}
		case driver.ItemImage:
			if v == nil {
				v = &imageView{}
				images[it.ID] = v
			}
			c := it.Image()
			px := c.Source.Pixels
			source, placeholder := c.Source, c.Placeholder
			if px != nil {
				// A pixel source needs no placeholder, loader or load events.
				source, placeholder = driver.ImageSource{}, driver.ImageSource{}
				if px != v.pixels || c.Source.ColorSpace != v.pixelColorSpace {
					*frames = append(*frames, pixelFrame{item: i, pixels: px, colorSpace: c.Source.ColorSpace})
				}
			}
			// A decoded source turning nearest or toggling still reloads; pixels are never downsampled or animated.
			if v.request == 0 || (v.pixels == nil) != (px == nil) || !sameSource(v.source, source) || !sameSource(v.placeholder, placeholder) ||
				(px == nil && v.sampling != c.Sampling && c.Sampling == driver.ImageSamplingNearest) ||
				(px == nil && v.still != c.Still) {
				v.stop()
				s.requests++
				v.source, v.placeholder, v.request = source, placeholder, s.requests
				v.cancel = nil
				if px == nil {
					ctx, cancel := context.WithCancel(context.Background())
					v.cancel = cancel
					loads = append(loads, imageLoad{ctx, tv.id, it.ID, v.request, source, placeholder, v.events, v.size})
				}
			}
			v.pixels, v.pixelColorSpace = px, c.Source.ColorSpace
			v.sampling = c.Sampling
			v.still = c.Still
			requests = append(requests, v.request)
		}
	}
	// A frame may follow its view's ItemImage.
	for i := range loads {
		if v := images[loads[i].id]; v != nil {
			loads[i].size = v.size
		}
	}
	return requests, loads
}

func sameSource(a, b driver.ImageSource) bool {
	return a.URI == b.URI && len(a.Data) == len(b.Data) && (len(a.Data) == 0 || &a.Data[0] == &b.Data[0]) &&
		a.Compressed.Same(b.Compressed) && a.Pixels == b.Pixels && a.Offscreen.Same(b.Offscreen) && a.Version == b.Version
}

func withoutOffscreenReleases(b *driver.MountBatch) *driver.MountBatch {
	isRelease := func(it driver.MountItem) bool { return it.Kind == driver.ItemReleaseOffscreen }
	if !slices.ContainsFunc(b.Items, isRelease) {
		return b
	}
	out := *b
	out.Items = slices.DeleteFunc(slices.Clone(b.Items), isRelease)
	return &out
}

func isEmpty(src driver.ImageSource) bool {
	return src.URI == "" && len(src.Data) == 0 && src.Compressed == nil
}

// load fetches l's placeholder and source side by side and hands their
// bytes to Java, which decodes them and reports EventLoad, or EventError
// for bytes that are no image.
func (s *surface) load(l imageLoad) {
	if !isEmpty(l.placeholder) {
		go func() {
			if l.placeholder.Compressed != nil {
				if pngBytes, err := decodeCompressedToPNG(l.placeholder.Compressed); err == nil && l.ctx.Err() == nil {
					s.sendImage(l, imagePlaceholder, decodedImage{data: pngBytes, scale: 1})
				}
				return
			}
			if data, err := imageload.Load(l.ctx, l.placeholder, nil); err == nil && l.ctx.Err() == nil {
				if img, err := s.prepareImage(l.ctx, data, l.placeholder.URI, l.size); err == nil {
					s.sendImage(l, imagePlaceholder, img)
				}
			}
		}()
	}
	if isEmpty(l.source) {
		return
	}
	s.report(l, driver.Event{Kind: driver.EventLoadStart})
	if l.source.Compressed != nil {
		pngBytes, err := decodeCompressedToPNG(l.source.Compressed)
		if l.ctx.Err() != nil {
			return
		}
		if err != nil {
			s.report(l, driver.Event{Kind: driver.EventError, Text: err.Error()})
			s.report(l, driver.Event{Kind: driver.EventLoadEnd})
			return
		}
		if err := s.sendImage(l, imageSource, decodedImage{data: pngBytes, scale: 1}); err != nil {
			s.report(l, driver.Event{Kind: driver.EventError, Text: err.Error()})
			s.report(l, driver.Event{Kind: driver.EventLoadEnd})
		}
		return
	}
	var last time.Time
	data, err := imageload.Load(l.ctx, l.source, func(loaded, total int64) {
		if now := time.Now(); l.ctx.Err() == nil && now.Sub(last) >= 100*time.Millisecond {
			last = now
			s.report(l, driver.Event{Kind: driver.EventProgress, Loaded: loaded, Total: total})
		}
	})
	switch {
	case l.ctx.Err() != nil:
		// The view is gone or shows other sources.
	case err != nil:
		s.report(l, driver.Event{Kind: driver.EventError, Text: err.Error()})
		s.report(l, driver.Event{Kind: driver.EventLoadEnd})
	default:
		img, err := s.prepareImage(l.ctx, data, l.source.URI, l.size)
		if err != nil {
			s.report(l, driver.Event{Kind: driver.EventError, Text: err.Error()})
			s.report(l, driver.Event{Kind: driver.EventLoadEnd})
			return
		}
		if err := s.sendImage(l, imageSource, img); err != nil {
			s.report(l, driver.Event{Kind: driver.EventError, Text: err.Error()})
			s.report(l, driver.Event{Kind: driver.EventLoadEnd})
		}
	}
}

// report dispatches ev about l's view if the view reports its kind.
func (s *surface) report(l imageLoad, ev driver.Event) {
	if l.events.Has(ev.Kind) {
		ev.ID = l.id
		s.dispatchTo(l.surface, ev)
	}
}

func (s *surface) sendImage(l imageLoad, part byte, img decodedImage) error {
	return s.sendData(msgImage, img.data, func(w *writer) {
		w.u32(l.surface)
		w.u32(uint32(l.id))
		w.u32(l.request)
		w.byte(part)
		w.float(img.scale)
		w.points(img.size.Width) // 0: the bitmap's own pixels
		w.points(img.size.Height)
		w.u32(uint32(len(img.data)))
	})
}

// imageScale is the pixels per point a file name declares, as "@2x".
func imageScale(uri string) float32 {
	if strings.HasPrefix(uri, "data:") {
		return 1
	}
	// Strip an optional final word-character extension (matching (?:\.\w+)?$).
	s := uri
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 {
		ext := s[dot+1:]
		if len(ext) > 0 {
			word := true
			for i := range len(ext) {
				c := ext[i]
				if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_') {
					word = false
					break
				}
			}
			if word {
				s = s[:dot]
			}
		}
	}
	if !strings.HasSuffix(s, "x") {
		return 1
	}
	s = s[:len(s)-1]
	at := strings.LastIndexByte(s, '@')
	if at < 0 || at+1 >= len(s) {
		return 1
	}
	num := s[at+1:]
	dots := 0
	for i := range len(num) {
		c := num[i]
		if c == '.' {
			dots++
			if dots > 1 || i == 0 || i == len(num)-1 {
				return 1
			}
			continue
		}
		if c < '0' || c > '9' {
			return 1
		}
	}
	f, err := strconv.ParseFloat(num, 32)
	if err != nil || f <= 0 {
		return 1
	}
	return float32(f)
}

// send writes one message whose payload body writes, or none and an error when the payload is longer than Java reads, as an image's or a font's bytes can be.
func (s *surface) send(kind byte, body func(w *writer)) error {
	return s.sendBefore(kind, time.Time{}, body)
}

// gameServicesUnavailable is the report the runtime's hook gives a command it cannot run: the result of command's request ID, with the error "unavailable". A command without an ID gets a report no request waits for.
func gameServicesUnavailable(command []byte) []byte {
	return unavailableReplyJSON("result", command)
}

// attestUnavailable is the reply to an attestation command when the connected
// Android runtime predates extAttest or has no Play Integrity capability.
func attestUnavailable(command []byte) []byte {
	return unavailableReplyJSON("token", command)
}

// cloudStorageUnavailable is the reply to a cloud storage command that cannot reach the runtime, in the JSON CloudStorage.java replies with.
func cloudStorageUnavailable(command []byte) []byte {
	return unavailableReplyJSON("reply", command)
}

// errNoExtendedMessages is sendExtended's error for a runtime that does not read msgExtended messages, built before them; the caller does without the message.
var errNoExtendedMessages = errors.New("the Android runtime does not read extended messages")

// sendClipboardItem sends an ItemSetClipboard or ItemClearClipboard as an extClipboard message; only a runtime that negotiated featClipboard gets one.
func (s *surface) sendClipboardItem(it driver.MountItem) {
	op, sensitive := clipboardSet, it.On
	if it.Kind == driver.ItemClearClipboard {
		op, sensitive = clipboardClear, false
	}
	if err := s.sendExtended(extClipboard, func(w *writer) { writeClipboard(w, op, it.Value, sensitive) }); err != nil {
		logging.Errorf("nsgo: clipboard: %v", err)
	}
}

// sendExtended writes a msgExtended message of the extended kind ext, whose payload body writes after the sub-kind byte, as send does. It writes nothing and returns errNoExtendedMessages until the runtime's environment, which comes before msgStart, has said it reads them, since a runtime built before them would end the pipe.
func (s *surface) sendExtended(ext byte, body func(w *writer)) error {
	if !s.extendedMessages.Load() {
		return errNoExtendedMessages
	}
	return s.send(msgExtended, func(w *writer) {
		w.byte(ext)
		body(w)
	})
}

// sendData writes metadata followed by a potentially large body.
func (s *surface) sendData(kind byte, body []byte, metadata func(*writer)) error {
	var head writer
	metadata(&head)
	return s.sendParts(kind, head.buf, body)
}

func (s *surface) sendParts(kind byte, head, body []byte) error {
	size := len(head) + len(body)
	if err := checkMessage(kind, size); err != nil {
		return err
	}
	if size > bulkChunk {
		if s.bulkReady.Load() {
			return s.bulk.write(kind, head, body, func(fragment []byte) error {
				return s.sendExtended(extBulk, func(w *writer) { w.buf = append(w.buf, fragment...) })
			})
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		// Preserve the direct write of large raw buffers to older runtimes.
		buf := append(s.buf[:0], kind, 0, 0, 0, 0)
		buf = append(buf, head...)
		binary.BigEndian.PutUint32(buf[1:], uint32(size))
		if _, err := s.out.Write(buf); err != nil {
			return err
		}
		_, err := s.out.Write(body)
		return err
	}
	return s.send(kind, func(w *writer) {
		w.buf = append(w.buf, head...)
		w.buf = append(w.buf, body...)
	})
}

func (s *surface) sendRelease(id, owner uint32) error {
	var payload [8]byte
	binary.BigEndian.PutUint32(payload[0:], id)
	binary.BigEndian.PutUint32(payload[4:], owner)
	return s.sendRawBefore(msgRelease, time.Time{}, payload[:])
}

func (s *surface) sendRawBefore(kind byte, deadline time.Time, payload []byte) error {
	if err := checkMessage(kind, len(payload)); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return errTextTimeout
	}
	buf := append(s.buf[:0], kind, 0, 0, 0, 0)
	binary.BigEndian.PutUint32(buf[1:], uint32(len(payload)))
	buf = append(buf, payload...)
	_, err := s.out.Write(buf)
	if cap(buf) <= 1<<20 {
		s.buf = buf
	}
	return err
}

func (s *surface) sendBefore(kind byte, deadline time.Time, body func(w *writer)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return errTextTimeout
	}
	w := writer{append(s.buf[:0], kind, 0, 0, 0, 0)}
	body(&w)
	if err := checkMessage(kind, len(w.buf)-5); err != nil {
		return err
	}
	binary.BigEndian.PutUint32(w.buf[1:], uint32(len(w.buf)-5))
	_, err := s.out.Write(w.buf)
	if cap(w.buf) <= 1<<20 { // let an image's buffer go
		s.buf = w.buf
	}
	return err
}

func readMessage(r *bufio.Reader) (byte, []byte, error) {
	return readMessageInto(r, nil)
}

func readMessageInto(r *bufio.Reader, scratch *[]byte) (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(head[1:])
	if head[0] == msgBulkReply && size > bulkHeader+bulkChunk {
		return 0, nil, errBulkFrame
	}
	reuse := head[0] == msgTextReply || head[0] == msgFrame || head[0] == msgPerfFrame || head[0] == msgEvent
	payload, err := readFramePayload(r, size, scratch, reuse)
	if err != nil {
		return 0, nil, err
	}
	return head[0], payload, nil
}

var (
	defaultsOnce   sync.Once
	defaultsVal    []byte
	defaultsSTOnce sync.Once
	defaultsSTVal  []byte
)

// defaults are a new view's style and props as writeViewStyle and
// writeViewProps write them, which a surface's first batch carries:
// NsgoView starts each view it creates in them, with no events, so the
// core sends neither for a view that keeps them.
func defaults(sendScrollTarget bool) []byte {
	build := func() []byte {
		style, props := driver.DefaultViewStyle, driver.ViewProps{}
		var sw, pw writer
		writeViewStyle(&sw, &style)
		writeViewPropsWith(&pw, &props, sendScrollTarget)
		var w writer
		w.u32(uint32(len(sw.buf)))
		w.buf = append(w.buf, sw.buf...)
		w.u32(uint32(len(pw.buf)))
		w.buf = append(w.buf, pw.buf...)
		return w.buf
	}
	if sendScrollTarget {
		defaultsSTOnce.Do(func() { defaultsSTVal = build() })
		return defaultsSTVal
	}
	defaultsOnce.Do(func() { defaultsVal = build() })
	return defaultsVal
}

// encode writes a batch in the format NsgoView.mount reads, after the surface's ID mount writes: each item is its kind, its ID and the fields of that kind; requests numbers its ItemImage items in order, and natives says what its ItemNative items send. Kinds it does not know, ItemBackUnhandled and the desktop-only ItemMenu, which Java ignores, have no fields, and ItemWindow only an overlay's (writeWindow). The batch's layout animation comes before its items, and the first batch's defaults after it.
func encode(w *writer, b *driver.MountBatch, first bool, requests []uint32, nativeItems []nativeItem, shaderItems []shaderItem, canvasesMap map[int][]string) {
	encodeWith(w, b, first, false, false, false, false, false, requests, nativeItems, shaderItems, canvasesMap)
}

func encodeWith(w *writer, b *driver.MountBatch, first, sendScrollTarget, sendCheckpoint, sendImageStill, sendDeviceCredential, sendHeaderSearch bool, requests []uint32, nativeItems []nativeItem, shaderItems []shaderItem, canvasesMap map[int][]string) {
	encodeBatch(w, b, first, sendScrollTarget, sendCheckpoint, sendImageStill, sendDeviceCredential, sendHeaderSearch, "", requests, nativeItems, shaderItems, canvasesMap)
}

func encodeBatch(w *writer, b *driver.MountBatch, first, sendScrollTarget, sendCheckpoint, sendImageStill, sendDeviceCredential, sendHeaderSearch bool, lang string, requests []uint32, nativeItems []nativeItem, shaderItems []shaderItem, canvasesMap map[int][]string) {
	w.u32(uint32(b.Root))
	writeLayoutAnimation(w, b.LayoutAnimation)
	w.flags(first)
	if first {
		w.buf = append(w.buf, defaults(sendScrollTarget)...)
	}
	w.u32(uint32(len(b.Items)))
	for i := range b.Items {
		it := &b.Items[i]
		kind := it.Kind
		if kind == driver.ItemSaveFile && it.Save().Preflight {
			kind = driver.ItemSaveFilePreflight
		}
		if kind == driver.ItemSaveFile && it.Save().Photo {
			kind = driver.ItemSavePhoto
		}
		if kind == driver.ItemPictureInPictureCommand {
			// Existing runtimes safely consume and ignore this native command.
			kind = driver.ItemNativeCommand
		}
		w.byte(byte(kind))
		w.u32(uint32(it.ID))
		switch it.Kind {
		case driver.ItemCreate:
			w.byte(byte(it.View))
		case driver.ItemInsert:
			w.u32(uint32(it.Parent))
			w.u32(uint32(it.Before))
		case driver.ItemFrame:
			w.bounds(it.Frame)
			writeLayoutTransition(w, it.Transition())
		case driver.ItemMatch:
			w.u32(uint32(it.Before))
		case driver.ItemHistory:
			w.flags(it.BackTaken)
		case driver.ItemBackPreview:
			w.u32(uint32(it.Uncovered))
			w.u32(uint32(it.Scrim))
		case driver.ItemViewStyle:
			writeViewStyle(w, it.ViewStyle)
		case driver.ItemText:
			t := it.Text
			var layout uint32
			if l, ok := t.Layout.(*textLayout); ok && l.native {
				layout = l.id
			}
			w.str(t.Text)
			w.u32(layout)
			w.points(t.Content.Origin.X)
			w.points(t.Content.Origin.Y)
		case driver.ItemInput:
			in := it.Input()
			writeStyle(w, &in.Style, false)
			w.str(in.Placeholder)
			w.byte(byte(in.KeyboardType))
			w.flags(in.Masked, in.Readonly, in.Disabled)
			w.bounds(in.Content)
			w.u32(uint32(in.Accessory))
			writeEditing(w, in)
		case driver.ItemInputValue:
			w.str(it.Value)
			w.u32(it.Count)
		case driver.ItemSelection:
			w.u32(uint32(max(it.Selection.Start, 0)))
			w.u32(uint32(max(it.Selection.End, 0)))
		case driver.ItemEditMenu:
			w.bounds(it.Frame)
			w.u32(it.Count)
		case driver.ItemScrollBy:
			w.points(it.Point.X)
			w.points(it.Point.Y)
		case driver.ItemStickyCells:
			w.u32(uint32(len(it.Sticky())))
			for _, c := range it.Sticky() {
				w.u32(uint32(c.Cell))
				w.points(c.Start)
				w.points(c.End)
				w.u32(c.Node)
				w.points(c.Inset)
			}
		case driver.ItemEvents:
			w.u64(uint64(it.Events))
		case driver.ItemViewProps:
			writeViewPropsWith(w, it.ViewProps, sendScrollTarget)
		case driver.ItemScrollConfig:
			writeScrollConfig(w, it.Scroll())
		case driver.ItemScrollContent:
			w.points(it.Size.Width)
			w.points(it.Size.Height)
		case driver.ItemImage:
			c := it.Image()
			w.u32(requests[0])
			requests = requests[1:]
			w.byte(byte(c.ResizeMode - driver.Cover)) // Java's are 0-based
			w.points(c.BlurRadius)
			w.u32(uint32(max(c.FadeDuration.Milliseconds(), 0))) // 0: the platform's
			writeImageFlags(w, c, sendImageStill)
			// Each axis of the position as a fraction of the free space
			// plus points, which is what any position resolves to.
			for _, a := range [...]driver.PositionAxis{c.Position.X, c.Position.Y} {
				at := a.Resolve(0)
				w.float(float32(a.Resolve(1) - at))
				w.points(at)
			}
		case driver.ItemModal:
			w.byte(byte(it.Modal().Animation))
		case driver.ItemAlert:
			writeAlert(w, it.Alert(), lang)
		case driver.ItemScrollTo:
			w.points(it.Point.X)
			w.points(it.Point.Y)
			w.flags(it.Animated)
		case driver.ItemZoomTo:
			z := it.Zoom()
			w.float(z.Scale)
			var center driver.Point
			if z.Center != nil {
				center = *z.Center
			}
			w.flags(z.Center != nil)
			w.points(center.X)
			w.points(center.Y)
			w.flags(it.Animated)
		case driver.ItemCanvas:
			// The ops' length first: Java keeps them as they are and plays
			// them on each draw.
			if ch := canvases.Load(); ch != nil {
				ch.write(w, it.Drawing)
			} else {
				// An empty drawing: no ops, slots or nodes, at full resolution.
				w.u32(0)
				w.u32(0)
				w.u32(0)
				w.float(1)
				w.flags(false)
			}
			keys := canvasesMap[i]
			w.u32(uint32(len(keys)))
			for _, key := range keys {
				w.str(key)
			}
		case driver.ItemShader:
			if sh := shaders.Load(); sh != nil && it.Shader() != nil && len(shaderItems) > 0 {
				sh.write(w, it.Shader(), shaderItems[0])
				shaderItems = shaderItems[1:]
			} else {
				w.u32(0) // no program
			}
		case driver.ItemGPU:
			if g := gpus.Load(); g != nil {
				g.writeViewConfig(w, it.GPU())
			} else {
				// NsgoView.apply reads the payload whatever the enabler says: a
				// defaulted one keeps the rest of the batch in step without
				// referencing writeGPUViewConfig directly.
				w.byte(0)
				w.byte(0)
				w.u32(1)
			}
		case driver.ItemSetClipboard, driver.ItemAnnounce, driver.ItemTitle, driver.ItemAccessibilityLabel,
			driver.ItemAccessibilityFocus, driver.ItemKeepImage, driver.ItemReleaseImage:
			w.str(it.Value)
		case driver.ItemReadClipboard:
			w.u32(it.Count)
			w.byte(byte(it.Clipboard))
		case driver.ItemSetClipboardImage:
			data, _ := it.Data().([]byte)
			w.str(string(data))
		case driver.ItemOpenURL:
			w.u32(it.Count)
			w.str(it.Value)
		case driver.ItemSystemGestures:
			w.u32(uint32(len(it.SystemGestures().AndroidRects)))
			for _, rect := range it.SystemGestures().AndroidRects {
				w.bounds(rect)
			}
		case driver.ItemHaptic, driver.ItemBadge, driver.ItemReleaseAwake:
			w.u32(it.Count)
		case driver.ItemOrientation:
			w.byte(byte(it.Count))
		case driver.ItemKeepAwake:
			w.u32(it.Count)
			w.flags(it.Awake() != nil && it.Awake().Display)
		case driver.ItemHapticPattern:
			var waveform []driver.HapticSegment
			if it.HapticPattern() != nil {
				waveform = driver.HapticWaveform(*it.HapticPattern())
			}
			w.u32(uint32(len(waveform)))
			for _, segment := range waveform {
				w.u64(uint64(segment.Milliseconds))
				w.byte(segment.Amplitude)
			}
		case driver.ItemSpeech:
			writeSpeechRequest(w, it.Count, *it.Speech())
		case driver.ItemSpeak:
			r := it.Speak()
			w.u32(it.Count)
			w.byte(byte(r.Command))
			w.str(r.Text)
			w.str(r.Lang)
			w.str(r.Voice)
			w.float(r.Rate)
			w.float(r.Pitch)
		case driver.ItemAudio:
			writeAudio(w, it.Count, it.Audio())
		case driver.ItemAuthSession:
			writeAuthRequest(w, it.Count, it.Auth())
		case driver.ItemBiometricAvailability:
			writeBiometricAvailability(w, it.Count, it.On, sendDeviceCredential)
		case driver.ItemBiometricAuthenticate:
			writeBiometricAuthenticate(w, it.Count, it.Value, it.On, sendDeviceCredential)
		case driver.ItemSensor:
			if fn, ok := andSensorWrite.Get(); ok {
				fn(w, it.Count, *it.Sensor())
			}
		case driver.ItemNotificationPermission, driver.ItemOverlayPermission:
			w.u32(it.Count)
			w.flags(it.On)
		case driver.ItemPermission:
			writePermission(w, it.Count, it.Permission())
		case driver.ItemOpenSurface:
			writeSurface(w, it.Surface())
		case driver.ItemWindow:
			writeWindow(w, it.Window())
		case driver.ItemShowNotification:
			n := it.Notification()
			w.u32(it.Count)
			w.str(n.ID)
			w.str(n.Title)
			w.str(n.Body)
			w.flags(n.Silent)
			// When it shows, in Unix milliseconds, 0 for now, and how it repeats.
			var at int64
			if !n.At.IsZero() {
				at = n.At.UnixMilli()
			}
			w.u64(uint64(at))
			w.byte(byte(n.Repeat))
			w.str(notificationActionsJSON(n.Actions))
			// The sound's file in the APK's assets, "" for the default.
			w.str(n.Sound.File)
		case driver.ItemCloseNotification:
			w.str(it.Value)
		case driver.ItemPickImages, driver.ItemTakePhoto:
			// The request, as NsgoView reads it: the limit, the longest
			// side (0: any), the JPEG quality (0: the default, keeping
			// a pick's JPEGs) and whether the stored format stays.
			r := it.Pick()
			w.u32(it.Count)
			w.u32(uint32(r.Limit))
			w.u32(uint32(r.MaxDimension))
			w.float(r.Quality)
			w.flags(r.Format == driver.PickCurrent)
		case driver.ItemPickFiles:
			// The limit and the media types offered, none for every file.
			types, _ := it.Files().MIMETypes()
			w.u32(it.Count)
			w.u32(uint32(it.Files().Limit))
			w.u32(uint32(len(types)))
			for _, t := range types {
				w.str(t)
			}
		case driver.ItemPickDirectories:
			w.u32(it.Count)
			flags := uint32(it.Directories().Limit)
			if it.Directories().Persist {
				flags |= pickDirPersist
			}
			w.u32(flags)
		case driver.ItemSaveFile:
			// The file Java copies to where the user chose, "" for a save
			// that failed already, then the name and type suggested.
			w.u32(it.Count)
			w.str(it.Save().Path)
			w.str(it.Save().Name)
			w.str(it.Save().MIME)
		case driver.ItemSavePreflightAnswer:
			w.u32(it.Count)
			w.flags(it.On)
			w.str(it.Value)
		case driver.ItemOpenFile:
			// The file, the name the app opening it sees and its type.
			w.u32(it.Count)
			path := it.Open().Path
			if it.Open().URI != "" {
				path = it.Open().URI
			}
			w.str(path)
			w.str(it.Open().Name)
			w.str(it.Open().MIME)
		case driver.ItemInstallPackage:
			// The APK, under its name.
			w.u32(it.Count)
			w.str(it.Open().Path)
			w.str(it.Open().Name)
		case driver.ItemCanInstallPackages, driver.ItemInstallSettings:
			w.u32(it.Count)
		case driver.ItemCapture:
			w.u32(it.Count)
			w.flags(it.ID == 0)
		case driver.ItemShare:
			// The text, then each file as ItemOpenFile's.
			w.u32(it.Count)
			w.str(it.Share().Text)
			w.u32(uint32(len(it.Share().Files)))
			for _, f := range it.Share().Files {
				path := f.Path
				if f.URI != "" {
					path = f.URI
				}
				w.str(path)
				w.str(f.Name)
				w.str(f.MIME)
			}
		case driver.ItemAppearance:
			w.byte(byte(it.Appearance))
		case driver.ItemDirection:
			writeDirection(w, it)
		case driver.ItemKeymap:
			w.u32(uint32(len(it.Keys())))
			for _, k := range it.Keys() {
				w.str(k.Key)
				// InText and Repeat, then from bit 2 on the keys it yields (Protocol.java's KEY_USE_*).
				var flags byte
				if k.InText {
					flags |= 1
				}
				if k.Repeat {
					flags |= 2
				}
				w.byte(flags | byte(k.Yields)<<2)
				// The ID EventKey reports when the binding fires.
				w.u32(k.ID)
			}
			w.flags(it.HeldKeys)
		case driver.ItemStatusBar:
			c := it.StatusBar()
			w.byte(byte(c.Style))
			w.flags(c.Hidden, c.Animated, c.Immersive)
		case driver.ItemOverflow:
			w.bounds(it.Frame)
		case driver.ItemScreen:
			writeScreenConfig(w, it.Screen(), sendHeaderSearch)
		case driver.ItemWeb:
			if wh := webViews.Load(); wh != nil {
				wh.writeWeb(w, it.Web(), sendCheckpoint)
			}
		case driver.ItemVideo:
			if vh := videos.Load(); vh != nil {
				vh.writeVideo(w, it.Video())
			}
		case driver.ItemPictureInPictureCommand:
			w.str(driver.PictureInPictureEventName)
			w.str(pictureInPictureCommandJSON(it.Count, uint32(it.Before)))
		case driver.ItemVideoSeek:
			if vh := videos.Load(); vh != nil {
				vh.writeSeek(w, it)
			}
		case driver.ItemNative:
			n := nativeItems[0]
			nativeItems = nativeItems[1:]
			if nh := natives.Load(); nh != nil {
				nh.writeNative(w, it, n)
			}
		case driver.ItemNativeCommand:
			if nh := natives.Load(); nh != nil {
				nh.writeCommand(w, it)
			}
		case driver.ItemAnimation:
			writeAnimation(w, it.Animation())
		case driver.ItemWebCommand:
			if wh := webViews.Load(); wh != nil {
				wh.writeCommand(w, it)
			}
		}
	}
	writeBatchFooter(w, b)
}

// sendFonts tells Java the app's font files, paths in the APK's assets,
// with their faces' families, which Java loads as Typefaces before it
// prepares any text.
func (s *surface) sendFonts(paths []string) {
	type font struct {
		path string
		face fontfile.Face
	}
	var fonts []font
	for _, p := range paths {
		data, err := imageload.ReadResource(p)
		if err != nil {
			logging.Errorf("nsgo: font %s: %v", p, err)
			continue
		}
		faces, err := fontfile.Describe(data)
		if err != nil || len(faces) == 0 {
			logging.Errorf("nsgo: font %s: %v", p, err)
			continue
		}
		// Typeface reads a collection's first face.
		fonts = append(fonts, font{p, faces[0]})
	}
	if len(fonts) == 0 {
		return
	}
	s.send(msgFonts, func(w *writer) {
		w.u32(uint32(len(fonts)))
		for _, f := range fonts {
			w.str(f.path)
			w.str(f.face.Family)
			w.u16(uint16(f.face.Weight))
			w.flags(f.face.Italic)
		}
	})
}

// RegisterFont implements driver.FontRegistrar: Java makes a Typeface of
// it before it prepares the text sent after it.
func (s *surface) RegisterFont(data []byte) error {
	faces, err := fontfile.Describe(data)
	if err != nil {
		return err
	}
	if len(faces) == 0 {
		return errors.New("no faces")
	}
	// Typeface reads a collection's first face.
	f := faces[0]
	err = s.sendData(msgFontData, data, func(w *writer) {
		w.str(f.Family)
		w.u16(uint16(f.Weight))
		w.flags(f.Italic)
		w.u32(uint32(len(data)))
	})
	if err == nil {
		s.invalidateTextFonts()
	}
	return err
}

// canvasRequest handles a cache miss or cancellation from one Java surface.
func (s *surface) canvasRequest(r *reader) {
	surface, key, request, stop := r.u32(), r.str(), r.u32(), r.byte() != 0
	if stop {
		s.canvasRequests.cancel(surface, key, request)
		return
	}
	ctx, src, load, known := s.canvasRequests.start(surface, key, request)
	if load == nil {
		if !known {
			s.sendCanvasImage(surface, key, request, decodedImage{}, true)
		}
		return
	}
	if src.Offscreen != nil {
		// Android's canvases draw no offscreen drawings yet: a failed entry, with no log line for each version.
		s.canvasRequests.finish(surface, key, load)
		s.sendCanvasImage(surface, key, request, decodedImage{}, false)
		return
	}
	go func() {
		var img decodedImage
		var err error
		if src.Compressed != nil {
			var payload []byte
			if s.supportsCompressedCanvas(src.Compressed.Format) {
				payload, err = encodeCompressedCanvasPayload(src.Compressed)
			} else {
				payload, err = decodeCompressedToPNG(src.Compressed)
			}
			if err == nil {
				img = decodedImage{data: payload, scale: 1}
			}
		} else {
			var data []byte
			data, err = imageload.Load(ctx, src, nil)
			if err == nil && driver.IsKTX2(data) {
				var comp *driver.CompressedImage
				comp, err = driver.ParseKTX2(data)
				if err == nil {
					var payload []byte
					if s.supportsCompressedCanvas(comp.Format) {
						payload, err = encodeCompressedCanvasPayload(comp)
					} else {
						payload, err = decodeCompressedToPNG(comp)
					}
					if err == nil {
						img = decodedImage{data: payload, scale: imageScale(src.URI)}
					}
				}
			} else if err == nil {
				img, err = s.prepareImage(ctx, data, src.URI, driver.Size{})
			}
		}
		if !s.canvasRequests.finish(surface, key, load) {
			return
		}
		if err != nil {
			logging.Errorf("nsgo: canvas: image %s: %v", key, err)
		}
		// An empty response records a bounded failed entry, avoiding a retry loop on every redraw. Java rejects obsolete request generations.
		s.sendCanvasImage(surface, key, request, img, false)
	}()
}

// sendCanvasImage returns bytes, a failed decode (empty bytes), or an obsolete source (unavailable). The latter removes the pending entry so a later drawing of the source can request it after its mount has registered it again.
func (s *surface) sendCanvasImage(surface uint32, key string, request uint32, img decodedImage, unavailable bool) {
	if err := s.sendData(msgCanvasImage, img.data, func(w *writer) {
		w.u32(surface)
		w.str(key)
		w.u32(request)
		w.flags(unavailable)
		w.float(img.scale)
		w.u32(uint32(len(img.data)))
	}); err != nil {
		logging.Errorf("nsgo: canvas: image %s: %v", key, err)
	}
}

// writeDecor writes what a view style draws past React Native's styles,
// after the rest, in the order NsgoView.style reads it.
func writeDecor(w *writer, v *driver.ViewStyle) {
	c := v.Corners
	w.points(c.TopLeft)
	w.points(c.TopRight)
	w.points(c.BottomRight)
	w.points(c.BottomLeft)
	w.byte(byte(v.BorderStyle))
	o := v.Outline
	w.points(o.Width)
	w.points(o.Offset)
	w.u32(uint32(o.Color))
	w.byte(byte(o.Style))
	tr := v.Transform
	w.floats(tr.RotateX, tr.RotateY)
	w.points(tr.Perspective)
	w.points(v.Origin.X)
	w.points(v.Origin.Y)
	w.points(v.ChildPerspective)
	// Android has no plus-darker, which stays normal.
	blend := v.BlendMode
	if blend == driver.BlendPlusDarker {
		blend = driver.BlendNormal
	}
	w.byte(byte(blend))
	e := v.Effects
	if e == nil {
		e = &driver.Effects{}
	}
	w.byte(byte(min(len(e.Shadows), 255)))
	for _, sh := range e.Shadows[:min(len(e.Shadows), 255)] {
		w.points(sh.Offset.X)
		w.points(sh.Offset.Y)
		w.points(sh.Blur)
		w.points(sh.Spread)
		w.u32(uint32(sh.Color))
		w.flags(sh.Inset)
	}
	w.byte(byte(min(len(e.Gradients), 255)))
	for _, g := range e.Gradients[:min(len(e.Gradients), 255)] {
		w.byte(byte(g.Kind))
		w.floats(g.X0, g.Y0, g.X1, g.Y1, g.CX, g.CY, g.RX, g.RY, g.Angle)
		w.u32(uint32(len(g.Stops)))
		for _, s := range g.Stops {
			w.float(s.Offset)
			w.u32(uint32(s.Color))
		}
	}
	// Filters: their color matrix, blur and widest drop shadow, the last
	// of equals, which Android draws from Android 12.
	m, color, blur, shadows := driver.SplitFilters(e.Filters)
	w.flags(color)
	if color {
		w.floats(m[:]...)
	}
	w.points(blur)
	w.byte(byte(min(len(shadows), 1)))
	if len(shadows) > 0 {
		sh := shadows[0]
		for _, s := range shadows[1:] {
			if s.Blur >= sh.Blur {
				sh = s
			}
		}
		w.points(sh.Offset.X)
		w.points(sh.Offset.Y)
		w.points(sh.Blur)
		w.u32(uint32(sh.Color))
	}
	writeKeyframes(w, v.Animation)
}

// writeViewStyle writes a view's style as NsgoView.style reads it.
func writeViewStyle(w *writer, v *driver.ViewStyle) {
	w.u32(uint32(v.Background))
	w.points(v.CornerRadius)
	w.points(v.BorderWidth)
	w.u32(uint32(v.BorderColor))
	// Each side's border, all 0 unless they differ.
	b, c := v.Borders, v.BorderColors
	w.points(b.Top)
	w.points(b.Right)
	w.points(b.Bottom)
	w.points(b.Left)
	w.u32(uint32(c.Top))
	w.u32(uint32(c.Right))
	w.u32(uint32(c.Bottom))
	w.u32(uint32(c.Left))
	w.float(v.Opacity)
	// Android draws shadows from elevation, which has no offset:
	// the view's own, cast in the system's black, else its style's.
	shadow, radius := v.ShadowColor, v.ShadowRadius
	if v.Elevation > 0 && (shadow&0xff == 0 || radius <= 0) {
		shadow, radius = driver.RGB(0), v.Elevation
	}
	w.u32(uint32(shadow))
	w.points(radius)
	w.u32(uint32(v.TintColor))
	// The scales as they are, 0 unset, for Java to combine with
	// animated ones as core.Transform.Scales does.
	tr := v.Transform.InPlane()
	w.points(tr.TranslateX)
	w.points(tr.TranslateY)
	w.floats(tr.Scale, tr.ScaleX, tr.ScaleY)
	// Android turns a view in its plane once: RotateZ joins Rotate,
	// which is exact unless RotateX or RotateY tilt it between.
	w.float(tr.Rotate + tr.RotateZ)
	tn := v.Transition
	w.u32(uint32(max(tn.Duration.Milliseconds(), 0)))
	w.u32(uint32(max(tn.Delay.Milliseconds(), 0)))
	w.float(tn.Easing.X1)
	w.float(tn.Easing.Y1)
	w.float(tn.Easing.X2)
	w.float(tn.Easing.Y2)
	w.byte(byte(tn.Properties))
	w.flags(v.Clip, v.Hidden, v.ContinuousCorners, v.BackfaceHidden)
	writeDecor(w, v)
}

func fillDeviceHints(env *driver.Environment) {
	env.HardwareConcurrency = runtime.NumCPU()
	env.DeviceMemoryGB = physicalMemoryGB()
}

var physicalMemoryGB = sync.OnceValue(func() float32 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(data)) {
		rest, ok := strings.CutPrefix(line, "MemTotal:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || kb == 0 {
			return 0
		}
		return float32(float64(kb) / (1024 * 1024))
	}
	return 0
})

func (s *surface) supportsCompressedCanvas(format driver.CompressedFormat) bool {
	return supportsCompressedCanvasFormat(format, s.compressedETC2.Load(), s.compressedASTC.Load())
}

// connectBackgroundRefresh connects the host where the runtime says the manifest declares BackgroundRefreshService.
func (s *surface) connectBackgroundRefresh() {
	if os.Getenv(backgroundRefreshEnv) != "1" {
		return
	}
	// A runtime that sets NSGO_BACKGROUND_REFRESH reads msgExtended; a headless run started by BackgroundRefreshService sends msgBackgroundRefresh without a surface's msgEnvironment or msgEngineHandshake.
	s.extendedMessages.Store(true)
	dataDir := func() string {
		dir := os.Getenv("NSGO_DATA_DIR")
		if dir != "" {
			_ = os.MkdirAll(dir, 0o755)
		}
		return dir
	}
	store := func() any {
		dir := dataDir()
		if dir == "" {
			return nil
		}
		return engine.OpenFileStorage(dir)
	}
	s.background = newBackgroundRefresh(func(msg []byte) error {
		err := s.sendExtended(extBackgroundRefresh, func(w *writer) { w.buf = append(w.buf, msg...) })
		if errors.Is(err, errNoExtendedMessages) {
			return driver.ErrBackgroundRefreshUnavailable
		}
		return err
	}, dataDir, store, keystore{s})
	driver.ConnectBackgroundRefresh(s.background.host())
}

func (s *surface) connectAppShortcuts() {
	if s.shortcuts != nil {
		return
	}
	s.shortcuts = newAppShortcuts(func(msg []byte) error {
		err := s.sendExtended(extAppShortcuts, func(w *writer) { w.buf = append(w.buf, msg...) })
		if err == errNoExtendedMessages {
			return driver.ErrShortcutsUnavailable
		}
		return err
	})
	driver.ConnectAppShortcuts(s.shortcuts.host())
}
