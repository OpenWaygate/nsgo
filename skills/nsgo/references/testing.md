# Testing NSGo apps

`nsgotest` starts an app without a window, on a manual clock, and acts on it as a user does. The same tests run in a real window with the platform's input through `nsgo test -target`.

```go
func TestMain(m *testing.M) { nsgotest.Main(m) }

func TestAdd(t *testing.T) {
	app := nsgotest.Start(t, Root)
	app.Type("id:draft", "Milk")
	app.Press("role:button Add")
	app.WaitFor("id:list >> text:Milk", time.Second)
}
```

Target scroll reveal avoids native bars covering viewport edges, including nested scroll views. Physical iPhone test output retains stderr panic diagnostics after the host starts.

Keep `TestMain` in every package with app tests. It gives the main thread to the test host on a target, or on headless macOS runs the main thread's loop for `apple.OnMain` without opening a window. For setup and teardown around the tests, call `nsgotest.MainFunc(func() int { setup(); defer teardown(); return m.Run() })` instead, never code after `nsgotest.Main`, which does not return; on a target it runs once per test, each in a process of its own. On Android, write setup logs to stderr until the host starts: stdout carries its protocol, and a bypassed host or corrupt frame fails the run with a `nsgotest.Main` hint. If a target test times out, `nsgo test` reports whether the host started and includes the tail of that test's logcat. The target runner retries transient screen-state adb reads and stops once with a device-lost error if the device stays unreachable.

An app run with its function, `nsgo.Run(func(app *core.Scope) {...})`, starts with `nsgotest.StartApp(t, fn)`, which runs it once in the app's own scope as `Run` does; never pass `core.AppRoot(fn)` to `Start`, which shows a root view as the main view, so the function's scope would not last.

App and surface scope `Cleanup` callbacks finish when the test ends, including on a target. This does not simulate a window close or an app quit.

Under `-target`, `nsgotest.VerticalBarEdge` pins just the edge without changing platform appearance or capabilities. It takes precedence over `nsgotest.Environment`'s edge in either order. Use `app.SetVerticalBarEdge` to change just the edge later; `core.VerticalBarUnspecified` uses the platform's edge in either call. Likewise, `nsgotest.InterfaceOrientation` and `app.SetInterfaceOrientation` pin just `core.Env.InterfaceOrientation` (with `0` restoring the platform's orientation on a target). Use `Environment` for a wider [environment override](https://nsgo.dev/docs/testing.md#a-test); the target still supplies its OS and idiom.

## Selectors

| Selector | Matches |
| --- | --- |
| `id:<TestID>` | The view whose `TestID` field is that |
| `label:<Label>` | The view with that accessibility label |
| `text:<text>` | A text containing it, or a field holding it (its placeholder while empty) |
| `role:<role>` | A view with that role: `button`, `checkbox`, `textbox`, ... |
| `role:<role> <name>` | One whose label is name, or whose texts contain it |
| `hint:<Hint>` | A view or canvas node with that accessibility hint |
| `value:<Value>` | A view or canvas node with that `ValueText` or current numeric value |
| `live:<polite\|assertive>` | A view or canvas node with that live region |
| `state:<state>` | A view or canvas node in `disabled`, `enabled`, `selected`, `unselected`, `expanded`, `collapsed`, `checked`, `unchecked`, `mixed` or `busy` state |
| anything else | A test ID (or canvas node `ID`), else a label, else a whole text |

`label:`, `text:` and a role's name take `/regexp/flags`. `a >> b` looks for `b` inside `a`, and `>> nth=<i>` keeps one match. A step fails the test when its selector matches no view, more than one, or a disabled one, and prints the view tree.

After an action, check its intended result. In `TestAdd`, scope the wait to the list because the draft already contains “Milk”. When a view keeps its ID but changes value, compare its text or wait for the expected state. For a dismissal, use `WaitForGone` on a view that was present.

Prefer what a user sees, text and roles, and set `TestID` on elements where text repeats or is translated. Tests read words in the language they run in.

Keep each graph on the goroutine that created it, cleanup included. Signal writes, new effects and memos, batches and commits from another goroutine panic in native tests and development builds when they land while the app is idle (`-race` catches the rest; WebAssembly builds skip this check); use `cx.Post` from workers and wait through the app's steps. An internal engine panic still fails the test, even though a shipped app isolates it to that engine.

## Steps

Use `app.Post(func() { signal.Set(value) })` from a test or stubbed worker to queue work on the app's graph goroutine, then `app.Settle()` or a wait before reading views. It runs on the test goroutine headless and the engine goroutine on a target, so the same test may set signals on both; the function takes no steps and does not call `t.Fatal`.

Headless `Settle` stops after 120 passes if the app stays busy. The test log names the busiest poster's call site and leaves remaining callbacks queued. Use `WaitUntil` for a specific result from a worker.

- Pointer and touch: `Press`, `PressWith`, `PressAt`, `PressAtWith`, `DoublePress`, `LongPress`, `RightClick`, `RightClickAt`, `Hover`, `Drag`, `Touch` (headless multi-touch: each call allocates a unique incrementing `nsgotest.Finger.ID`, reports pointer modality, and keeps all held fingers in `EventTouch` with `Changed` set only on the active finger until `Lift`/`LiftAt`/`Cancel`; `TouchWith` puts down a pen or another device as a `core.PointerState` with its pressure, tilt, eraser and barrel, and `Finger.SetDevice` changes it), `Pan`, `SwipeAction` (swipes a `base.SwipeActions` / `ui.SwipeActions` row to reveal and press a named action; `app.AccessibilityAction` triggers it without swiping and `View.Props.ActionList()` lists the row's actions), `Scroll`, `Fling`, `ScrollTo`, `ScrollIntoView`, `PullToRefresh`, `Pinch`, `Wheel`. `app.ScrollIntoView(selector)` scrolls the nearest enclosing scroll view (the innermost when nested) until the match is inside its content-inset viewport, skipping already-visible matches and failing when no scrollable view encloses it. Native `Pan` and `Pinch` run on macOS, Windows, Linux, iOS, the iOS simulator, Android and the web; unsupported targets such as tvOS and watchOS skip at `Pinch`. Native `Wheel` runs discrete mouse wheel input on macOS, Windows, Linux and the web and skips on targets without a mouse.
- Keyboard and text: `Focus`, `Type`, `Clear`, `Submit`, `Key`, `KeyPress`, `Paste`, `Select`, `Compose`, `DragCaret` (simulates a software keyboard's caret trackpad drag into `Input.OnCaretDrag`), and `app.HotKey("mod+shift+6")` (headless only: presses a registered `desktop.RegisterHotKey` shortcut and fails when no live registration matches or when it is taken or unsupported).
- Gamepads (headless only): `app.ConnectGamepad(id, name)`, `app.SetGamepadInfo(id, family, vendorID, productID, canRumble)`, `app.DisconnectGamepad(id)`, `app.SetGamepadButton(id, btn, value)`, `app.SetGamepadAxis(id, axis, value)` drive `gamepad.Pads` and `gamepad.State`, and `app.GamepadRumbles()` / `app.LastGamepadRumble(id)` inspect recorded `gamepad.Rumble` and `gamepad.StopRumble` events.
- Menus and system UI: `ChooseMenu`, `ChooseDockMenu`, `ChoosePopup`, `ClosePopup`, `ClickTray("index:0", core.MouseButtonLeft)` or `ClickTray("title:Tools", core.MouseButtonRight)` (runs headless and on macOS, Windows and Linux targets; Linux skips without a D-Bus session bus, and non-desktop targets skip), `HeaderBack`, `StartBack` (`BackGesture.Progress`, `Cancel`, `Finish` and `BackPreview` for headless Android 14+ predictive back gestures), `Answer` for alerts and `AnswerInput` for one with a text field, which a Windows, Linux or watch environment does not show (start with `nsgotest.PendingAlerts()`), `GrantPermission`, `DropFiles`, `DragFilesOut` (returns the paths a view's `Desktop.DragFiles` offers and ends the drag with a `core.DragOperation`), `ValueDrag` / `ActiveValueDrag` (returns the active `*nsgotest.ValueDrag` started by `desktop.StartDrag`, with `MoveTo`, `MoveToPoint`, `Leave`, `DropOn`, `DropAt`, `DropOutside`, `Cancel` and `Fail`), `DropValue`, `OpenLinks` (delivers the app's own links headless and on iOS and Android targets), `ReceiveShare` (delivers `mobile.SharedItem` values headless and on iOS and Android targets), `CloseWindow` (with a desktop `Environment`, where the main view shows in the main window as `nsgo.Run` opens one: on macOS, and on Windows and Linux for an app's function). `ClickTrayIndex` and `ClickTrayTitle` are convenience forms. `app.Trays()` lists live `nsgotest.Tray` icons in opening order (omitting removed ones) and `app.Tray(selector)` reads one by `index:N` or `title:Title`, exposing `ID`, `Title`, `Tooltip`, `Icon`, `Template`, `HasView`, `Visible` and its open view `Surface` when `HasView` is true. A tray menu becomes available to `ChoosePopup`; headless, omit bounds to model unavailable tray geometry or pass one `core.Bounds` after the button, while desktop targets report the platform's own icon bounds when available. `SetTrayVisible("title:Recording", false)` hides an icon as macOS's crowded menu bar does, so `Tray.Visible` turns false. Headless, a role item without `OnSelect`, chosen by `ChooseMenu` or its shortcut, does what the desktops do: Close runs the main window's `OnClosing`, Quit asks `OnQuitRequest` and counts each approved request in `app.Quits`, Minimize, Zoom and Toggle Full Screen change the main window's reported state alone (`app.SetWindowEnvironment(title, change)` changes any one window's environment, the main window's for `""`, so a test puts one window in the background while another shows), the editing roles act on the focused field; other roles, and Undo or Redo in a field, fail the step; under `-target` such an item skips the test. A focused field takes `mod+c`, `mod+x` and `mod+v` itself, with `app.Clipboard`, unless an application-menu item has the key as its shortcut.
- `app.Menu`, `app.DockMenu` and `app.PopupMenu` expose `nsgotest.MenuItem` snapshots to inspect before choosing an item by its labels. Under an iOS `Environment`, `View.Menu` holds a `base.MenuButton`'s menu, and `Press` on it opens that menu as `app.PopupMenu` for `ChoosePopup`; iOS reports no closing.
- `app.KeyCommands()` lists the titled keyboard shortcuts that can fire with the current focus, visible views and modals ([services](https://nsgo.dev/docs/services.md)).
- Reading: `View.Props` is an owned `nsgotest.ViewProps` snapshot with `HelpText`, `HasAction`, `ActionList` and `FocusStop` policy helpers. `View.Kind` uses `nsgotest.ViewKind` and constants such as `nsgotest.KindText` and `KindCanvas`. `Find`, `Exists`, `Enabled`, `Query`, `Texts`, `Dump`, and `FindMounted` for views outside the window; a view's `Bounds()` is its layout frame in the window's points, `WindowFrame()` its bounding frame including scroll offsets, content zoom and transforms, and an image's `Image.Source.Version` the frame of pixels it shows.
- Timed haptics: set `HapticPatterns` through `nsgotest.Environment` and inspect `app.HapticPatterns`. A nil entry records a cancellation. [Haptics](https://nsgo.dev/docs/haptics.md)
- Waiting: every step settles until finite animations end and style transitions reach their `OnTransitionEnd` (start with `ManualFrames()` to inspect them midway with `Advance`); on a target it, and `Settle`, first waits for the engine's pending commit, then for 100 ms without non-progress batches or finite animations, five seconds at most in total, so never add an empty post to wait for a slow first commit. Periodic video (`EventProgress`) and audio playback progress commits are still applied to the model without resetting that 100 ms quiet timer; other continuous commits still wait up to 5 seconds unless you pass `nsgotest.Measure()`. `WaitFor`, `WaitForGone` and `WaitUntil` wait for what arrives later, such as a `cx.Post` from a goroutine. `WaitFor` waits for exactly one visible match: when a text shows twice, narrow it with `>>` or `nth=`, or wait for any with `app.WaitUntil(timeout, func() bool { return app.Exists(selector) })`. Headless they advance the clock a frame at a time, unless `ManualFrames()` keeps the clock still; on a target only while a style transition waits for its `OnTransitionEnd`. `Advance` and `FastForward` move the clock, which `cx.Now()` reads, so time what the app measures itself, such as a gesture's speed, with `cx.Now()` rather than `time.Now()`; never `time.Sleep`. Use `nsgotest.DisplayRate(120)` to simulate a headless display refresh rate other than 60 Hz (skips under `-target`), and read `app.PreferredFrameRate()` or `nsgotest.Surface.PreferredFrameRate` for the `core.FrameRateRange` the app last requested via `cx.SetPreferredFrameRate`.
- Options of `Start`: `nsgotest.Size(w, h)` (390 by 844 points by default), `Storage(map)` for saved state, `UpdaterState(core.UpdaterState{...})` for initial updater capability and preferences (`app.Update` supplies check results), `UpdaterOrigin(updater.Origin{...})` to start as a Linux copy from that origin, which the policy `updater.Configure` set before `Start` decides (apps also start with its schedule and mirrors), `app.RequestQuit(false)` to quit as the user asks, which installs an update `updater.InstallOnQuit` readied, `Secrets(map)` for what the secure store kept, which `app.Secrets` holds in memory, `Environment(core.Environment{...})` for an appearance, a locale or a safe area, and `app.SetEnvironment` to change it later, `Idiom(core.IdiomDesktop)` for what only desktops show, such as hover tooltips (headless apps start as phones), `WallTime(t0)` for the date the first render reads (`app.Clock` starts at 2026-01-01 UTC otherwise), `Clock(c)` to run the app on a `core.ManualClock` the test shares, `DisplayRate(hz)` for the headless simulated display refresh rate in Hz (60 Hz by default; skips on targets), `AssetReader(fn)` to simulate bundled asset reads and chunked progress for `core.Scope.ReadAssetWith` (headless only; skips on targets), `Host` for an embedding host, `HotKeyTaken(keys...)` and `HotKeyUnsupported(keys...)` for global shortcuts the headless platform refuses, `NoGPU()` and `NoGPUCompute()` for a target without GPU surfaces, or without compute shaders, storage buffers and storage textures as WebGL 2 and OpenGL ES 3.0 do, and `NoCaretMoves()` to keep typing from reporting where the caret moves, for a test that reports it through `app.Report`. On a real target, `Environment` pins only the appearance, locale, text size, reduced motion, contrast, captions, mono audio, differentiate without color, dim flashing lights, switch control, hardware keyboard, thermal state, low-power mode, login launch reason, front application and device name and model; the target keeps its OS, idiom, safe area and header heights, so lay out another OS's scene headless or on that OS's target. `Size` sizes the window on desktop and web targets; Android, iOS, tvOS and watchOS keep the device's screen. On iOS and tvOS, `app.Resize(w, h)` changes the test host's native `UIWindow` for viewport checks; it does not arrange system multitasking, and live automation rejects it.

`nsgotest.PinProcessStart(t, t0)` pins `core.ProcessStart()` before the app starts, restoring it at test cleanup. It is process-wide, cannot be used in parallel tests, and does not change `app.Clock`.

`app.RequestQuit(false)` sends a user quit and `app.RequestQuit(true)` sends a forced quit, headless or on macOS. The app’s `OnQuitRequest` handlers can check `q.Forced()`, and approved requests count in `app.Quits`.

`PressWith(selector, core.Modifiers{Shift: true})` and `PressAtWith(selector, at, mods)` hold `Shift`, `Control`, `Alt` or `Platform` for that press only, including its down and up events. Plain presses carry no modifiers. These steps use native input on a target; watchOS rejects modified presses.

`PressAt` takes viewport points. Headless it hits the frontmost pointer-accepting view or its pressable ancestor, not a control behind it. Pointer picks, visibility and scroll limits include nested and fractional scroll content zoom; `Bounds()` remains the layout frame before transforms.

For trusted events inside a native `WebView`, check `Env.CanSendInput` and call `app.Post(func() { page.SendInput(core.WebClick(12, 16)) })`. Wait for page readiness, and for acknowledged focus before `core.WebText`; Linux needs X11 and XTest. Other buttons, double clicks and modifiers are a `WebClick`'s or `WebKey`'s `Button`, `Clicks` and `Modifiers`; `core.WebMove`, `core.WebDown`, `core.WebUp` and `core.WebWheel` hover, drag and scroll; check each with `Env.CanSendWebInput(in)`, a drag's moves with the button `core.WebDown` pressed, as a move with no `Button` is a hover. [Testing](https://nsgo.dev/docs/testing.md)

A press can name a text field directly. Read `app.Find("id:field").Focused` after the step headless or on any target, including when a press handler focuses the field.

`Select(selector, start, end)` uses UTF-16 offsets. On iOS, Android and HarmonyOS targets it moves the native field's range and reads it back; selection callbacks no longer skip those tests. HarmonyOS typing and clipboard, select-all and Backspace keys act on the reported range after keymap matching. Desktop and web targets retain their select-all/arrow-key path.

Use `app.SelectTab("id:tabs", 1)` to choose the second item of a mounted `mobile.TabBar`. It works headless with an iOS or Android `Environment` and drives the native tab bar on iOS and Android targets; use it for phone navigation instead of model-only `Emit`.

Android native key steps wait for asynchronous consume continuations; `OnKeyDown` can consume before bindings and activation, and `OnKeyUp` returns to the original view. Explicitly focused iPhone/iPad views use the same callbacks. Return promptly from `OnKeyDown`: desktops and iOS/tvOS wait at most two seconds before continuing with the key unconsumed. HarmonyOS supports held-key bridge steps and Go binding consumption; native plain-view focus and native-action consumption remain unavailable there. A native editor's keys do not enter `core.KeysDown`.

`Ref.Focus()` commands follow platform focus stops: text fields everywhere, plus enabled pressable and `Focusable` views on desktops, the web and Apple TV. Use a desktop or web `Environment` when a headless test exercises button focus. The `Focus` step reaches these desktop/web stops through Tab. Any of `OnPress`, `OnPressDown`, `OnPressUp` or `OnLongPress` makes a view a stop; Return or Space sends it the down, up and press events it handles.

`Key("mod+a")` selects a focused field unless a binding or an application-menu item with that shortcut takes it. Headless, on desktop targets and on the web, `KeyAlways` takes Return, Backspace and select-all before the field acts; `KeyAuto` and `KeyNotEditing` leave them to the field. On iOS, software Return also reaches `KeyAlways` before submitting, blurring or inserting a newline, and composition keeps its Return. The Android and iOS test hosts also give `KeyAlways` Backspace and select-all first. A focused view's `OnKeyDown` hears `Key` before any binding, a modifier alone (`Key("shift")`) included, and a key it consumes fires none; `Key` is a full press, so `OnKeyUp` hears its release. `KeyDown(key)` and `KeyUp(key)` hold and release one key, never a chord; a held modifier joins later keys (`KeyDown("shift")` then `Key("a")` is Shift+A), and `KeyUp` of a key not held fails. watchOS targets skip them. `MouseDown` / `MouseUp` (and `At` / `With` / `AtWith` variants) press and release all five `core.MouseButton` values; `BlurWindow()` simulates window focus loss, releasing held keys and mouse buttons.

`View.Style` and `View.Animated` use owned `nsgotest.ViewStyle` and `nsgotest.AnimatedValues` records. Read `app.Animated(selector)` for the style with bound values applied; geometry and animation policy helpers keep their existing behavior.

For a canvas, save `View.Drawing` before a step to keep its read-only recording, or `View.Ops` to keep the operations with animated arguments applied. Saved values stay valid across redraws and unmounting.

Use `app.Window` (for the main window) or `Surface.Window()` (for any window or panel) with `nsgotest.WindowAction` constants such as `nsgotest.WindowSetConstraints`, `nsgotest.WindowSetFrame`, `nsgotest.WindowShow` and `nsgotest.WindowHide` to assert what the app asked of a window. In headless tests, `app.Shares` records the files, text and anchor of each share request. Use `View.Web` to check a web view’s recorded settings, and `View.WebCommands` with `nsgotest.WebCommandKind` constants to check its requests.

For a headless platform report no step provides, `app.Report` takes an owned `nsgotest.Event`; optional `nsgotest.TouchGeometry` supplies native hit targets and local positions. Reports copy their collections and geometry while retaining `Data` payload identity.

`KeyCode("KeyW")` presses a physical position and `KeyCodeDown` / `KeyCodeUp` hold and release it. Headless, override `core.Environment.KeyCodeNames` to exercise a layout (unspecified positions use the US layout); under `-target` on macOS, Windows, Linux and the web the platform's current layout names the key, and iOS, Android and HarmonyOS report the US layout's key. watchOS and mini programs skip them.

For native headless canvas pixels on macOS, Windows and Linux, use `nsgotest.Render` on a recorded `Drawing`. Pass `nsgotest.TextEngine(nsgotest.PlatformTextEngine())` to match CoreText, DirectWrite or Pango metrics, record a drawing built outside a canvas with `core.NewDrawing(nsgotest.PlatformTextEngine())` so its text measures and wraps the same, and call `nsgotest.RegisterFont` before starting the app. Rendering waits for images, returns errors and requires resolved view paints and animation slots; other targets return `nsgotest.ErrNoPlayer`. For runtime offscreen export in apps, use `Scope.RenderDrawing` when `Env.CanRenderDrawings` is true (stubbable in headless tests with `App.RenderDrawing`). [Windowless drawings](https://nsgo.dev/docs/testing.md#drawings-without-a-window)

For headless GPU checks in another window, use `Surface.GPUReadPixels`, `Surface.TriggerGPUDeviceLost` and `Surface.RestoreGPUDevice`; devices, readbacks and recovery follow that window, including its pixel ratio. `App.GPUFrames` records every window's submissions. Under `-target`, `GPUReadPixels` crops a window capture to the view, so it checks what the platform's GPU shows; poll until the frame is presented. The headless software GPU (and `gpu.NewSoftwareRenderer`) is bit-exact only on the same `GOARCH`, `GOAMD64` level and Go version: fused multiply-add on arm64 and other FMA targets shifts a few edge pixels by one level, so compare goldens across architectures with a small per-channel tolerance, not hashes.

`gpu.NewHardwareRenderer` hosts the hardware GPU (Metal, Direct3D 11, OpenGL) without a window. A program that is neither an app nor a test links the backend with a blank import of `gpu/headless`; on `gpu.ErrUnsupported`, fall back to `gpu.NewSoftwareRenderer`. Compute and `ReadBuffer` run on hardware only where `Device.SupportsCompute()` reports it (Metal on macOS and iOS, Direct3D 11 on Windows feature level 11_0+); otherwise use the software renderer. Ray queries (`Device.SupportsRayQuery()`, `Device.SupportsHardwareRayQuery()`, `gpu.BLAS`, `gpu.TLAS`, WGSL `enable wgpu_ray_query;`) run in compute, vertex and fragment shaders on the software renderer and on Metal with Apple silicon, with `SupportsHardwareRayQuery()` true only on dedicated ray-tracing hardware (Metal Apple9+, A17 Pro / M3+) ([Testing](https://nsgo.dev/docs/testing.md)). Use one renderer per goroutine. Call the renderer's `WaitIdle` for readbacks and decoded texture sources on that goroutine, including on software with `SetPipelined(true)`; non-pipelined software delivers them inline.

Use `nsgotest.TranslateShader` on `*core.ShaderProgram` for fragment shaders and `gpu.TranslateShaderModule` on `*gpu.ShaderModule` for 3D pipelines. They translate headlessly into the backend sources and report per-backend errors with panic recovery (`gpu.TranslateShaderModule` links all four backends under `nsgo test` (`nsgocheck`/`nsgotest`) or `-tags nsgo_allshaders`, and only the target's native backends in app builds).

Read mounted image, input, modal, screen, scroll, video and Picture in Picture settings through `nsgotest` records. `View.Sticky` contains `nsgotest.StickyCell` values. Image variant maps and scroll lists are snapshots.

The test's private clipboard models `ReadClipboardItems`, `WriteClipboardItems`, `WriteClipboardFiles` and `ClipboardChangeCount` alongside its text, image and file calls. Inspect `app.ClipboardItems`, `app.ClipboardFiles` (file: URLs), `app.ClipboardChangeCount` and `app.ClipboardSensitive` (the last text write's `Sensitive` mark) after settling the app; a `SetClipboard` `Done` hears `ClipboardWritten`; an expiring write empties `app.Clipboard` once `Advance` passes its `Expire`, unless the test changed it since.

## Tests that fail only sometimes

A step acts on what the app shows, and the app hears of a server's or daemon's change a moment after the server has it. After checking a backend's state, wait for the view that state shows before pressing it: `app.WaitFor("id:needs >> id:row-42", 8*time.Second)`, not a press right after the backend answers.

Repeat a test to find these, and run a few copies at once, which slows each as a busy machine does: `nsgo test -run TestCheckout ./app -- -count=20`. A test that fails only under load is more often a race in the app than in the test; three common ones:

- A load that went out before an optimistic change lands after it and shows the old state again. Drop an answer older than the latest local change, or than a change still on its way to the server; the reload after that change settles the state.
- A save that sends a whole object, built from local state before the app's first read of it, writes defaults over the server's values. Wait for the read before applying the edit.
- A default picked once as a sheet or form opens, from data that arrives after it, leaves the choice empty. Pick it reactively until the user chooses.

Fix the race, then keep the test's timeout as it was.

## Tests without the network

Use `app.AppleSignIn` or `app.PurchaseAnswer` when a test needs to answer Sign in with Apple or a purchase. The hooks receive `nsgotest.AppleSignInRequest` and `nsgotest.PurchaseRequest` records. [Services](https://nsgo.dev/docs/services.md)

Keep a test off the network and disk the user owns: inject the fetcher or the `http.Client` into the component, and serve its answers from `nsgotest.NewHTTPTransport`, whose routes answer in-process with no listener — `net/http/httptest` also serves one, but its listener keeps it off `-target web` — and give storage and secrets through `nsgotest.Storage` and `nsgotest.Secrets`, so no test reaches the machine's keychain. A resource's loading and error states are then tested by answering slowly or with an error.

Set the app's picker, camera or save hook to answer a request in an app test. The hooks receive the `nsgotest` records `ImagePick`, `CodeScan`, `FilePick`, `DirectoryPick` and `FileSave`. When testing a save headless or on macOS, Windows or Linux, have `app.SaveFile` return a path in `t.TempDir()` or `""` to cancel. Wait for completion and check the file contents. `app.Saves` records requests even on cancellation.

Persistent directory picks are kept in `nsgotest.App.PersistedDirectories`, answered by `nsgotest.App.OpenDirectory` and released via `nsgotest.App.ReleaseDirectory` (recorded in `nsgotest.App.ReleasedDirectories`). [Photos and files](https://nsgo.dev/docs/files.md#photos-and-files)

Use `nsgotest.Widgets(true)` and `nsgotest.LiveActivities(true)` to inspect publications with `App.Widgets`, `App.WidgetTimeline` (what a configured widget shows), `App.WidgetOptions` and `App.LiveActivities`. Run tests using these process-wide services sequentially. [Testing widgets and Live Activities](https://nsgo.dev/docs/testing.md#widgets-and-live-activities).

Use `nsgotest.BackgroundRefresh()` and `nsgotest.BackgroundProcessing()` to run `core.OnBackgroundRefresh` / `core.OnBackgroundProcessing` handlers with `app.RunBackgroundRefresh(ctx)` / `app.RunBackgroundProcessing(ctx)` (cancel `ctx` to expire the run), where `r.Storage()`, `r.DataDir()` and `r.Secrets()` share the test app's storage, data directory and `app.Secrets`, inspect schedules with `app.BackgroundRefreshInterval()` / `app.BackgroundProcessingRequest()`, and find `r.Notify`'s notifications in `app.Notifications` once `app.NotificationPermission` is granted. Both are process-wide: run these tests sequentially and reset handlers with `core.OnBackgroundRefresh(nil)` / `core.OnBackgroundProcessing(nil)` in `t.Cleanup`. [Background refresh](https://nsgo.dev/docs/background.md#testing)

Use `nsgotest.SearchIndex()` and `nsgotest.AppShortcuts(static...)` to test Spotlight indexing (`core.IndexItems`, `core.RemoveIndexedItems`, `core.RemoveAllIndexedItems`, `Env.CanIndexItems`) and app shortcuts (`core.SetShortcuts`, `Env.CanSetShortcuts`): inspect `app.IndexedItems()` / `app.Shortcuts()` and deliver links to `OnOpenLinks` with `app.OpenIndexedItem` and `app.OpenShortcut`. Both are process-wide: run these tests sequentially. [Services](https://nsgo.dev/docs/services.md#spotlight-indexing-and-app-shortcuts)

In headless Linux and Android tests, read `app.Installs` and set `app.InstallPackage` to simulate an installer error.

Use `desktop.RequestRestart` when an app restart must honor its `OnQuitRequest` cancellation or deferred save. Headless tests can inspect `app.Restarts` after answering the handler. [Lifecycle](https://nsgo.dev/docs/services.md#lifecycle-and-the-device)

Use `app.Play` with `core.VideoInfo.RateChangeable` set explicitly to test both a video's adjustable-speed controls and its fixed-speed fallback, call `app.FirstFrame` after `app.Play` to deliver `core.Video.OnFirstFrame`, and call `app.VideoError(selector, message, reason)` (or `Surface.VideoError`) to report a mounted video failing (`core.Video.OnError` receives a `*core.MediaError` with `core.MediaErrorOther`, `core.MediaErrorAlphaUnsupported` or `core.MediaErrorNoPlayer`). [Media reports](https://nsgo.dev/docs/testing.md#media-reports)

## On a platform

Cleanup closes native context menus left open by an app, including between subtests in one process.

Use `app.Surface(selector)` for window-local `Exists`, `Texts`, `Enabled`, `Clear`, `Focus`, pointer and gesture steps, `DropFiles`, media reports, captures, `Resize`, `Settle` and waits. Its `Post` schedules through the original app and refuses a closed window; app-wide clocks and service fixtures stay on the parent `App`. Read `Surface.Config()` for opening options, `Surface.Window()` for the window commands that surface sent (headless or on a target), and `app.StatusBar` for the resolved status bar settings.

Test discovery follows the target's build tags, including target-only tests in packages that also have portable files.

```sh
nsgo test -target macos            # windows, linux, web, ios (a connected iPhone), ios_simulator, tvos_simulator, watchos_simulator, android; windows_x64 means windows on an x64 machine (only the architecture the tests run for)
nsgo test -target macos -run TestAdd
nsgo test -target macos -offscreen # hidden native window for pointer and view tests
nsgo test -target macos -activate  # allow the test app to take the keyboard
```

A permission the test answers (`app.PermissionAnswers`, `app.NotificationAnswer` or `app.GrantPermission`) is answered by the model on a target too, never by the system's prompt, and the notifications it allows show in `app.Notifications` instead of the system's; others go to the platform. [Permissions](https://nsgo.dev/docs/permissions.md#testing)

On HarmonyOS, `nsgo test -target harmonyos` uses `build.harmonyos_bundles` and reports whether the HAP used the committed host or a host compiled from templates. See [Building](https://nsgo.dev/docs/building/harmonyos.md).

HarmonyOS target tests have fresh data, cache and log directories under `os.TempDir()` and can use Go file operations there.

For background macOS runs of single-window apps, use `-offscreen` with `nsgotest.Main` or `MainFunc`. Captures redraw the view. Text fields, keyboard steps, menus, panels and system dialogs fail offscreen. Treat a visible rerun as a separate choice. The flag cannot isolate a test's own system calls.

On macOS, test windows accept only the test host's input. Desktop focus changes and clicks in other apps do not hide a `HideOnBlur` panel. Use `Surface.BlurWindow()` to test hiding a panel that takes focus.

Test windows take keys without activating the app. AppKit may refuse a field's click while another app is active, which `Focus` and `Type` diagnose. `-activate` lets the test app take the keyboard on an unlocked desktop before a field click or key step. It needs tests that import `github.com/nsgo-dev/nsgo` (a blank import is enough) and call `nsgotest.Main` in `TestMain`.

Packages whose tests do not import `github.com/nsgo-dev/nsgo` (a blank import `_ "github.com/nsgo-dev/nsgo"` in a test file is enough) warn and run headless on desktop, web, simulator and HarmonyOS targets, and are refused on `android`, `ios` and `tui`.

`app.Screenshot("en/library")` saves `.nsgo/test/screenshots/<target>/en/library.png`, `app.Capture()` returns the pixels, and both skip headless. On macOS and Windows target runs, test host windows keep their OS sharing type and display affinity capturable so `Screenshot` and `Capture` (including `Surface.Screenshot` and `Surface.Capture`) return real pixels for windows and panels opened with `ExcludeFromCapture`, while `Scope.Capture` still refuses excluded surfaces as in production. Captures on macOS, iOS and tvOS use sRGB, and the macOS WindowServer capture includes an open native popup clipped to the window and marks any degraded AppKit fallback with `(fallback)` beside the saved path in `nsgo test` output. Android captures the rendered window including shaders.

`-v` (or `-- -v` headless) prints each test's log output and stdout under its line, for passing and skipped tests and benchmarks as well as failures. `-trace` prints each step's commits, `-junit report.xml` writes a report, `-bench` runs benchmarks and prints each result line (`-json` streams `go test -json` to stdout for tools such as `benchstat`), `-failfast` before the packages stops a run at its first failing test (ending tests still running headless, and starting no further test or repetition on a target), `-tags a,b` adds build tags to those of `GOFLAGS` and `nsgo.yaml` on every run, a target's included, and `-env KEY=VALUE` reaches a phone's tests.

Put NSGo flags before the packages. Headless, `-timeout` sets Go's per-package timeout (`0` disables it), leaving Go's default in place if omitted. Flags after `--` go to `go test`, so a later `-- -timeout=20m` or `-- -v=false` wins. Target runs require `-run`, `-timeout` and `-v` before the packages and accept only `-short`, `-count`, `-cpu`, `-parallel`, `-failfast` and `-fullpath` after them. Host-linked tests repeat in fresh processes for each count and CPU setting, with a timeout per invocation (three minutes by default). On a simulator it starts when the test host starts, the launch limited to five minutes of its own; libraries keep Go's in-process repetitions.

Headless, `test` takes Go package patterns relative to the working directory (a directory is its own package, `/...` its tree, none tests `./...`); a single app directory (with `nsgo.yaml`), a directory in another Go module, a plugin's entry, or a `-target` run takes one directory or entry.

`nsgotest.ProcessMemory()` reads the process's memory in bytes (physical footprint on Apple platforms, resident set on Linux and Android, working set on Windows) and returns false where the platform cannot say, such as on the web; on a target it measures the app's own process. [Run on a platform](https://nsgo.dev/docs/testing.md#run-on-a-platform)

DevTools' Recorder (`nsgo dev -devtools`) writes what you do in the running app as an `nsgotest` test to start from.

With `-target web`, each test runs in a browser context of its own, two at once by default. `-- -parallel=N` sets how many and still limits `t.Parallel` inside each test, and `-failfast`, `-fps` and `-trace` run one at a time. Libraries that do not link the backend run headless inside the browser. Storage stays in memory. `DataDir`, `CacheDir`, `LogsDir` and `ConfigDir` are empty, and the file-backed `nsgotest.MicrophoneInput` fake skips.

Set `NSGO_WEB_TEST_POOL=1` on the runner to reuse one browser context and compiled WebAssembly module per worker with a fresh tab per test. Use it only when tests can share the HTTP cache and storage outside the test server's origin.

`NSGO_BROWSER` names the browser `-target web` runs. macOS discovery prefers an installed Chrome for Testing. Startup waits up to 30 seconds and reports the browser's error output on failure; the dedicated browser stops even if the test runner is killed.

Use `app.Surface("id:palette").WindowState()` on macOS, Windows or Linux to assert the real window’s `Frame`, `Visible` and `Focused`. Check `Frame.Move` before asserting position. This step skips headless tests and unsupported targets; compare both windows’ states to verify a `NoActivate` panel kept native focus in the original window.

Use `nsgotest.RunBackendContract` (or its per-domain `nsgotest.ContractLifecycleAndDisposal`, `nsgotest.ContractClippingAndHitTesting`, `nsgotest.ContractFocusAndUnmount`, `nsgotest.ContractGesturesAndInput`, `nsgotest.ContractAccessibilityParity`, and `nsgotest.ContractDeterministicFallbacks` helpers for single-app target runs) to run the shared cross-backend contract suite against any `nsgotest` host.

Use `nsgotest.RunTextIMECorpus` (or its `nsgotest.ContractTextIMECJKPreeditCommitCancel`, `nsgotest.ContractTextIMEEmojiAndZWJ`, `nsgotest.ContractTextIMERTLAndBiDi`, `nsgotest.ContractTextIMEFocusLossMidComposition`, `nsgotest.ContractTextIMEExternalValueUpdateMidComposition`, and `nsgotest.ContractTextIMEWindowTeardownMidComposition` helpers) for shared Unicode, selection, and IME composition checks, with `NSGO_REQUIRE_IME=1` to fail instead of skipping when a host lacks an active IME.
