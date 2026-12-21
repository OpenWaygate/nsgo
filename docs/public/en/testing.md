---
title: Testing
description: Test an app the way a user uses it, headless or in a native window.
group: Toolchain
order: 56
---

## A test

`nsgotest` starts the app without a window. A test finds controls by their text, role or test ID and uses them as a person would:

```go
func TestMain(m *testing.M) { nsgotest.Main(m) }

func TestPress(t *testing.T) {
	app := nsgotest.Start(t, Root)
	count := func() int {
		t.Helper()
		text := app.Find("id:presses").Text
		var n int
		if _, err := fmt.Sscanf(text, "Pressed %d", &n); err != nil {
			t.Fatalf("reading the count from %q: %v", text, err)
		}
		return n
	}
	before := count()
	app.Press("role:button Press me")
	if after := count(); after != before+1 {
		t.Fatalf("after one press got %d, want %d", after, before+1)
	}
}
```

Read the starting count because someone may have pressed the button in the target window. Checking the increment catches a button that counts one press twice.

`TestMain` must call `nsgotest.Main`, which lets the same tests run on real platforms. For setup and teardown around the tests, use `MainFunc`:

```go
func TestMain(m *testing.M) {
	nsgotest.MainFunc(func() int {
		setup()
		defer teardown()
		return m.Run()
	})
}
```

An app started with a function, `nsgo.Run(func(app *core.Scope) {...})`, is tested with `nsgotest.StartApp`. An agent can also [record a test](debugging.md#record-a-test) for you.

## Finding views

| Selector | Finds |
| --- | --- |
| `text:Save` | A view showing that text |
| `id:save` | A view's `TestID` |
| `role:header Inbox` | A role, with a name |
| `label:Delete` | An accessible label |
| `id:list >> text:Milk` | A match inside another |

`app.Find` returns the one match, `app.Exists` checks, and `app.Texts` lists text.

## Steps

- **Press and type**: `Press`, `DoublePress`, `LongPress`, `Type`, `Clear`, `Key("mod+a")`, `DragCaret`.
- **Pointer**: `Hover`, `RightClick`, `RightClickAt`, `Drag`, `DragTo`, `LongPressDrag`, `Touch`, `TouchWith` (a pen with its pressure and tilt), `Pan`, `SwipeAction`, `Pinch`, `Wheel`, `Scroll`, `Fling`, `ScrollIntoView`.
- **Focus**: `Focus`, then `Key("Return")`.
- **Menus and alerts**: `ChooseMenu`, `ChoosePopup`; under an iOS `Environment`, `Press` on a `base.MenuButton` opens its menu (`View.Menu`) as `app.PopupMenu` for `ChoosePopup`; `Alerts()` lists alerts, `Answer` picks an action and `AnswerInput` types into an alert's field first, which an environment of Windows, Linux or a watch does not show. An unanswered alert gets its cancel action.
- **Navigation and back gestures**: `Back`, `HeaderBack`, `SwipeClose`, and headless predictive back `StartBack(edge, progress)` (`Progress`, `Cancel`, `Finish`, and `BackPreview()`).
- **Windows and tray**: `Surfaces()` lists windows, panels and tray views; `Surface("title:Settings")` acts on one, and `Surface.Window()` reads the window commands it sent. `Trays()` and `Tray("index:0")` inspect live tray icons (`Title`, `Tooltip`, `Icon`, `Template`, `HasView`, `Visible`, `Surface`), and `ClickTray` invokes primary or secondary tray clicks headless and on macOS, Windows and Linux targets. `CloseWindow` and `RequestQuit` test closing.
- **System**: `HotKey("mod+shift+6")` presses a registered global shortcut (`HotKeyTaken` and `HotKeyUnsupported` simulate failures), `OpenLinks`, `ReceiveShare`, `DropFiles`, `DragFilesOut`, and the requests the app made, such as `app.Shares`, `app.RecentFiles` (`RecentFilesCleared`), `app.FilePicks` and `app.DirectoryPicks` (`PickImages`, `PickFiles` and `PickDirectories` answer headless and on macOS, Windows and Linux targets without opening a system panel).
- **Saving files**: Headless and on macOS, Windows and Linux, set `app.SaveFile` to return a path in `t.TempDir()`. A nil hook or an empty path cancels. `app.Saves` records requests even if the app refuses the destination. Wait for completion before checking the saved bytes.
- **Game controllers**: `ConnectGamepad`, `SetGamepadButton` and `SetGamepadAxis`.
- **From the app's side**: `app.Post(fn)` runs code on the app's goroutine.

Each step waits until the app settles and its finite animations end; endless animations and periodic video or audio playback progress updates do not hold a step (the model still applies them). On a target, other continuous commits within 100 ms still wait up to 5 seconds unless you start with `nsgotest.Measure()`.

### Fakes

- `nsgotest.NewHTTPTransport` answers HTTP requests in the process, headless and on the web.
- `nsgotest.AssetReader` replaces the bundled asset reader in headless tests (skips under `-target`), allowing tests to simulate chunked progress for `Scope.ReadAssetWith`.
- `nsgotest.Storage` starts with saved data; `nsgotest.Environment` sets the platform, appearance, idiom and more; `nsgotest.Locale` and `nsgotest.Idiom` set one thing.
- `nsgotest.VerticalBarEdge` sets the initial vertical bar edge. On a target, `app.SetVerticalBarEdge` changes just that edge without replacing other settings; pass `core.VerticalBarUnspecified` to use the platform's edge.
- `nsgotest.InterfaceOrientation` sets the initial interface orientation. On a target, `app.SetInterfaceOrientation` changes just the orientation without replacing other settings; pass `0` to use the platform's orientation.
- Headless runs use the phone idiom; pass `nsgotest.Idiom(core.IdiomDesktop)` for desktop layouts.

## Time

The app runs on a test clock that starts at 2026-01-01 and moves only when the test moves it. `app.Advance(d)` runs timers as they come due. `app.FastForward(d)` jumps ahead.

- Time the app with `cx.Now()` and `cx.WallTime()`, not `time.Now()`, so tests can move it.
- Wait for work from other goroutines with `app.WaitFor`, `WaitForGone` or `WaitUntil`; their timeouts are real time, and headless they pace pending future timers and endless animations 1:1 with real time while waiting so background results land before the virtual budget runs out.
- `nsgotest.WallTime(t0)` sets today's date, for screens that depend on it.
- `nsgotest.ManualFrames()` stops animations so you can inspect them midway with `Advance`.
- `nsgotest.DisplayRate(120)` sets the simulated headless display refresh rate in Hz (60 Hz by default). `app.PreferredFrameRate()` and `Surface.PreferredFrameRate()` return the `core.FrameRateRange` the app last requested for that surface.

## Run the tests

```sh
nsgo test
```

- `-v` (or `-- -v` headless) prints each test's log output (`t.Log`, `t.Logf`, stdout) under its line, for passing and skipped tests as well as failures.
- `-run` picks tests; `-failfast` stops at the first failure.
- `-junit report.xml` writes a report; `-trace` prints each step's updates.
- `-bench REGEXP` runs benchmarks and prints each result line (with `-v`, any `b.Log` output under it); pass `-- -benchmem` for allocations or `-json` to stream `go test -json` to stdout for tools such as `benchstat`.
- `nsgo test . ./cmd/...` takes package patterns; with none, it tests everything below.
- Flags after `--` go to `go test`: `nsgo test ./pkg -- -count=3`.
- `-tags a,b` before the path adds build tags to those of `GOFLAGS` and `nsgo.yaml`, headless and on a target. A later `-- -tags=x` replaces them headless, as `go test`'s does, but keeps those of `-tags`.
- `-timeout 20m` before the path sets Go's timeout for each package; `-timeout 0` disables it. If omitted, Go's default applies. A later `-- -timeout=30m` overrides it.
- Fuzz with `nsgo test ./pkg -fuzz FuzzX -fuzztime 3s`.

Touch signals and scopes only from the app's goroutine; use `cx.Post` from workers. Tests catch violations.

## Run on a platform

The same tests run in a real window, with the platform's own input:

```sh
nsgo test -target macos
```

On macOS, the window appears on screen by default. Use `nsgo test -target macos -offscreen` to exercise a single hidden native window while working in another app. Primary clicks, drags, scrolling and view captures work offscreen. AppKit redraws the view for captures, so use a visible run to check the desktop composite or window focus.

`-offscreen` requires `nsgotest.Main` or `nsgotest.MainFunc` and cannot be combined with `-activate` or `-fps`. Unsupported operations, including text fields, key steps, panels and system dialogs, fail the test. The flag controls NSGo's test host only. Code that calls system APIs directly can still affect the desktop.

Targets include `macos`, `windows`, `linux`, `tui`, `web`, `ios`, `ios_simulator`, `tvos_simulator`, `watchos_simulator`, `android` and `harmonyos`.

- Tests outside the app's main package need `_ "github.com/nsgo-dev/nsgo"` in a test file to link the platform host; without it, desktop, web and simulator targets warn and run headless.
- As each test ends, the app and its surfaces run their scope `Cleanup` functions before the next test starts. This does not simulate a window close or an app quit.
- `app.Screenshot("en/library")` saves a PNG under `.nsgo/test/screenshots/<target>/`. `app.Capture()` returns the image. Both also capture windows and panels opened with `ExcludeFromCapture` on target runs, while `Scope.Capture` still refuses excluded surfaces as in shipped apps.
- On macOS, `-activate` lets a visible test app take keyboard focus when a test needs it. When a native macOS test fails, `nsgotest` includes the GUI session lock state (`locked`, `unlocked`, or `unknown`) without logging user identifiers so locked-screen input delivery failures stand out from app regressions.
- On phones, tests install beside your app and are removed afterwards.
- `-timeout` sets each test's deadline, three minutes by default.
- `-env KEY=VALUE` passes a variable to the tests, even on a phone.
- `nsgotest.Measure()` runs on the real clock, to measure speed; `app.Mark` labels readings and `nsgotest.ProcessMemory()` reads memory.
- Inside a web view, `page.SendInput(core.WebClick(...))` sends real clicks and keys; `Env.CanSendWebInput` says what the platform supports.
- On the web, the test browser has fake microphones and cameras and allows them without asking.
- On the web, each test runs in a browser context of its own, two at once by default. `-- -parallel=N` sets how many (and still limits `t.Parallel` inside each test), and `-failfast`, `-fps` and `-trace` run them one at a time.
- For tests that need only the test server's origin, `NSGO_WEB_TEST_POOL=1 go tool nsgo test -target web` reuses one browser context and compiled WebAssembly module per worker. Each test gets a fresh tab. The runner clears the test origin's storage, cookies and permissions between tests. Other origins' storage and the HTTP cache can persist.
- `nsgotest.RunBackendContract` runs the shared cross-backend contract suite (lifecycle/disposal, clipping/hit-testing, focus/unmount, gestures/input, accessibility parity, and deterministic fallbacks); single-app targets can invoke each `Contract*` helper in its own test function.
- `nsgotest.RunTextIMECorpus` runs the shared Unicode, selection, and IME composition corpus (CJK preedit/commit/cancel, multi-codepoint Emoji ZWJ & skin tones, RTL/BiDi selection, focus loss, external value updates, and window teardown mid-composition); pass `-env NSGO_REQUIRE_IME=1` on CI runners with IMEs installed to fail instead of skipping when no host IME can compose.

Put NSGo's flags before the directory: `nsgo test -target web ./app`.

## Drawings without a window

`View.Drawing` is a read-only snapshot of a canvas's recorded drawing. `View.Ops` has the operations with animated arguments applied. Save either field (or `Drawing.Ops`) before a step to compare it with the latest frame afterward; saved values stay valid after redraws or when the canvas unmounts.

`nsgotest.Render` turns a recorded drawing into an image without a window, to compare pixels:

```go
img, err := nsgotest.Render(app.Find("id:score").Drawing, core.Size{Width: 600, Height: 800}, 2)
```

- `nsgotest.PlatformTextEngine()` uses the system's real text metrics on desktops.
- `GPUReadPixels` reads a GPU view's pixels; the software GPU is exact on one architecture, so allow a small tolerance across machines.
- `nsgotest.NoGPU()` tests the fallback without a GPU.
- `nsgotest.TranslateShader` checks a shader compiles for every backend.

Compute passes and `Device.ReadBuffer` run on the software renderer and on a `gpu.HardwareRenderer` on macOS and iOS (Metal), Windows (OpenGL 4.3+ via WGL, falling back to Direct3D 11 feature level 11_0+), and Linux (OpenGL 4.3+ / OpenGL ES 3.1+), whose devices report `SupportsCompute()`; elsewhere a hardware renderer reports it false, so check it and fall back to the software renderer. Set `PreciseMath: true` on `gpu.ComputePipelineDesc` or `gpu.PipelineDesc` when a shader relies on IEEE-754 NaN/infinity comparisons or non-contracted multiply-add (Metal compiles with safe math and `#pragma STDC FP_CONTRACT OFF`, Direct3D 11 with `D3DCOMPILE_IEEE_STRICTNESS`, desktop OpenGL 4.3+ with GLSL `precise` qualifiers, and the software renderer always follows IEEE-754).

Ray queries run in compute, vertex and fragment shaders on the software renderer and on Metal with Apple silicon, where `Device.SupportsRayQuery()` reports true; `Device.SupportsHardwareRayQuery()` (`Features.RayQueryHardware`) further distinguishes dedicated ray-tracing hardware (Metal Apple9+, A17 Pro and M3+) from shader-core traversal (Apple7/Apple8 and the software renderer). Build a `gpu.BLAS` from triangle buffers and a `gpu.TLAS` from its instances with the encoder's `BuildBLAS` and `BuildTLAS` (`RefitBLAS` and `RefitTLAS` after moving vertices or instances), bind the TLAS as a `BindingAccelerationStructure`, and trace it in WGSL after `enable wgpu_ray_query;` with `ray_query`, `rayQueryInitialize`, `rayQueryProceed` and `rayQueryGetCommittedIntersection`. Elsewhere `SupportsRayQuery()` is false and creating a BLAS or TLAS, or a render or compute pipeline that uses ray queries, returns a `gpu.ErrUnsupported` error.

On a standalone `gpu.SoftwareRenderer`, readbacks and decoded texture sources arrive inline by default. With `SetPipelined(true)`, call the renderer's `WaitIdle` to receive them on your goroutine, as with `gpu.HardwareRenderer`. Closing the renderer or switching pipelining off also delivers pending results. A frame fence alone does not run callbacks.

## Widgets and Live Activities

`nsgotest.Widgets(true)` records what the app publishes; `app.Widgets()` reads the timelines, `app.WidgetTimeline(kind, config)` what a configured widget shows and `app.WidgetOptions(kind, parameter)` the options it offers. `nsgotest.LiveActivities(true)` records Live Activities; `app.LiveActivities()` reads them. Passing `false` tests the unavailable case.

## Media reports

`app.Play(selector, core.VideoInfo{Duration: time.Second})` reports a video loaded, `app.FirstFrame(selector)` reports that its first video frame is ready to display (`OnFirstFrame`), and `app.VideoError(selector, message, reason)` reports a mounted video failing (`core.Video.OnError` receives a `*core.MediaError`). `app.NowPlaying()` reads what the app published to the system's media controls, and `app.MediaCommand` sends it a command.

## TSX tests

An NSGo TSX app's `*.test.tsx` files run with its Go tests; see [NSGo TSX](https://github.com/nsgo-dev/nsgo-tsx).
