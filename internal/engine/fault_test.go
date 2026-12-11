package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

type faultPlatform struct {
	recorder
	broken bool // only the engine goroutine writes or reads it
}

func (p *faultPlatform) Prepare(text *driver.AttributedText) driver.PreparedText {
	if p.broken {
		panic("injected text fault")
	}
	return p.ApproxTextEngine.Prepare(text)
}

// A subprocess keeps this regression safe even before a fault boundary exists, and proves an engine with CheckCommits still terminates the test process.
func TestEngineFaultIsolation(t *testing.T) {
	if mode := os.Getenv("NSGO_TEST_ENGINE_FAULT"); mode != "" {
		runEngineFault(t, mode)
		return
	}
	for _, mode := range []string{"initial", "commit", "message", "thread", "cleanup", "check"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEngineFaultIsolation$", "-test.v")
			cmd.Env = append(os.Environ(), "NSGO_TEST_ENGINE_FAULT="+mode)
			out, err := cmd.CombinedOutput()
			if mode == "check" {
				// The fault report alone also prints the panic, so only the runtime's exit status for an unrecovered panic shows that the engine re-panicked.
				if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 2 || !strings.Contains(string(out), "panic: injected text fault") {
					t.Fatalf("CheckCommits did not re-panic: %v\n%s", err, out)
				}
			} else if err != nil {
				t.Fatalf("engine fault escaped isolation: %v\n%s", err, out)
			}
		})
	}
}

func runEngineFault(t *testing.T, mode string) {
	healthy := &recorder{}
	var goodScope *core.Scope
	var goodSignal *core.Signal[string]
	good := Start(healthy, func(cx *core.Scope) core.Node {
		goodScope, goodSignal = cx, core.NewSignal(cx, "alive")
		return core.Text{ContentFunc: goodSignal.Get}
	}, Options{Size: driver.Size{Width: 200, Height: 100}})
	defer good.Close()
	good.Sync()

	p := &faultPlatform{broken: mode == "initial" || mode == "check"}
	errorsSeen := make(chan error, 4)
	var failedScope *core.Scope
	var signal *core.Signal[string]
	var work context.Context
	opts := Options{CheckCommits: mode == "check", Size: driver.Size{Width: 200, Height: 100}, Host: HostOptions{
		Channel: NewHost(), OnError: func(err error) { errorsSeen <- err },
	}}
	if mode != "initial" && mode != "check" && mode != "thread" {
		opts.Windows = &WindowOptions{Width: 200, Height: 100}
	}
	if mode == "thread" {
		opts.Thread = func() { panic("injected thread fault") }
	}
	e := Start(p, func(cx *core.Scope) core.Node {
		failedScope, signal = cx, core.NewSignal(cx, "before")
		work = cx.Context()
		if opts.Windows != nil {
			cx.OpenWindow(WindowOptions{}, func(*core.Scope) core.Node { return core.Text{Content: "second surface"} })
		}
		if mode == "cleanup" {
			cx.Cleanup(func() { panic("injected cleanup fault") })
		}
		return core.Text{ContentFunc: signal.Get}
	}, opts)
	defer e.Close()
	var resized <-chan struct{}
	var attached, queuedAttach *recorder
	if mode != "initial" && mode != "thread" && mode != "check" {
		e.Sync()
		// Attach a second real surface before the fault, and leave another attachment queued behind a failing message during that pass. The shared graph must never commit again on either platform.
		attached = &recorder{}
		p.wait(t, "the second surface to open", func() bool { return len(p.items(driver.ItemOpenSurface)) > 0 })
		cfg := p.items(driver.ItemOpenSurface)[0].Surface()
		second := e.Attach(cfg.ID, attached)
		second.Resize(driver.Size{Width: 200, Height: 100}, driver.Geometry{})
		attached.wait(t, "the second surface to commit", func() bool { return len(attached.texts()) > 0 })
		queuedAttach = &recorder{}
		blocked, release := make(chan struct{}), make(chan struct{})
		e.push(message{fn: func() { close(blocked); <-release }})
		waitFault(t, blocked)
		if mode == "message" {
			e.enqueue(message{fn: func() { panic("injected message fault") }})
		} else {
			e.enqueue(message{fn: func() { p.broken = true; signal.Set("after") }})
		}
		resized = e.ResizeAndWait(driver.Size{Width: 220, Height: 100}, driver.Geometry{})
		e.Attach(99, queuedAttach)
		close(release)
	}
	waitFault(t, e.exited)
	if mode == "check" {
		t.Fatal("CheckCommits swallowed its panic")
	}
	var reported *core.PanicError
	for len(errorsSeen) > 0 {
		err := <-errorsSeen
		var candidate *core.PanicError
		if errors.As(err, &candidate) && strings.Contains(candidate.Error(), "injected") &&
			!strings.Contains(candidate.Error(), "panic: injected cleanup fault") {
			reported = candidate
		}
	}
	if reported == nil || !strings.Contains(string(reported.Stack), "engine.(*Engine).run") {
		t.Fatalf("OnError did not receive the internal panic and engine stack: %v", reported)
	}
	if !surfaceDestroyed(&p.recorder) {
		t.Fatal("failed engine's surface survived")
	}
	if attached != nil && !surfaceDestroyed(attached) {
		t.Fatal("pending attachment survived")
	}
	if queuedAttach != nil && !surfaceDestroyed(queuedAttach) {
		t.Fatal("pending attachment survived")
	}
	if work != nil {
		waitFault(t, work.Done())
	}
	if resized != nil {
		waitFault(t, resized)
	}
	// Waiters and late events must all finish without accumulating work.
	waitFault(t, e.ResizeAndWait(driver.Size{}, driver.Geometry{}))
	e.Sync()
	e.Hide()
	if lang := e.Language(); lang != "" {
		t.Fatalf("failed engine language = %q", lang)
	}
	late := &recorder{}
	e.Attach(100, late)
	if !surfaceDestroyed(late) {
		t.Fatal("late attachment survived")
	}
	if failedScope != nil {
		failedScope.Post(func() { t.Error("failed graph ran a post") })
	}
	e.mu.Lock()
	queued := len(e.queue)
	e.mu.Unlock()
	if queued != 0 {
		t.Fatalf("stopped engine retained %d messages", queued)
	}
	goodScope.Post(func() { goodSignal.Set("still alive") })
	good.Sync()
	healthy.wait(t, "the other engine's next commit", func() bool {
		return slices.Contains(slices.Collect(values(healthy.texts())), "still alive")
	})
}

func waitFault(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("fault shutdown left a waiter blocked")
	}
}

func surfaceDestroyed(p *recorder) bool {
	return slices.ContainsFunc(p.items(driver.ItemWindow), func(it driver.MountItem) bool {
		return it.Window().Action == driver.WindowDestroy
	})
}

type customRecoverableErr struct {
	msg         string
	recoverable bool
}

func (e customRecoverableErr) Error() string            { return e.msg }
func (e customRecoverableErr) RecoverableSurface() bool { return e.recoverable }

func TestClassifyFaultDomains(t *testing.T) {
	sf := &SurfaceFault{Surface: 1, Op: "mount", Err: errors.New("boom")}
	if got := ClassifyFault(0, sf); got != FaultDomainCore {
		t.Fatalf("surface 0 SurfaceFault classified as %v, want core", got)
	}
	if got := ClassifyFault(1, sf); got != FaultDomainSurface {
		t.Fatalf("surface 1 SurfaceFault classified as %v, want surface", got)
	}
	if got := ClassifyFault(2, customRecoverableErr{msg: "gpu lost", recoverable: true}); got != FaultDomainSurface {
		t.Fatalf("recoverable error on surface 2 classified as %v, want surface", got)
	}
	if got := ClassifyFault(2, customRecoverableErr{msg: "invariant", recoverable: false}); got != FaultDomainCore {
		t.Fatalf("non-recoverable error on surface 2 classified as %v, want core", got)
	}
	if got := ClassifyFault(2, "raw panic string"); got != FaultDomainCore {
		t.Fatalf("untyped panic on surface 2 classified as %v, want core", got)
	}
}

type fallibleSurfacePlatform struct {
	recorder
	failErr   error
	failPanic any
	failFrame any
}

func (p *fallibleSurfacePlatform) BarrierCapabilities() BarrierCapabilities {
	return BarrierCapabilities{Applied: true, Presented: true}
}

func (p *fallibleSurfacePlatform) MountErr(b *driver.MountBatch) error {
	p.mu.Lock()
	err := p.failErr
	panicVal := p.failPanic
	p.mu.Unlock()
	if panicVal != nil {
		panic(panicVal)
	}
	if err != nil {
		return err
	}
	p.recorder.Mount(b)
	return nil
}

func (p *fallibleSurfacePlatform) RequestFrame() {
	p.mu.Lock()
	panicVal := p.failFrame
	p.mu.Unlock()
	if panicVal != nil {
		panic(panicVal)
	}
	p.recorder.RequestFrame()
}

func TestSurfaceFaultDomainIsolationAndRecreation(t *testing.T) {
	modes := []string{"mount_err", "mount_panic", "report_error", "request_frame"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			app := &recorder{mounted: make(chan struct{}, 16)}
			errorsSeen := make(chan error, 8)
			var scope *core.Scope
			var label *core.Signal[string]
			var frameTicks int
			e := Start(app, core.AppRoot(func(cx *core.Scope) {
				scope = cx
				label = core.NewSignal(cx, "hello")
				view := func(wcx *core.Scope) core.Node {
					if mode == "request_frame" {
						wcx.RequestAnimationFrame(func(time.Time) { frameTicks++ })
					}
					return core.Text{ContentFunc: label.Get}
				}
				cx.SetMainView(view)
				cx.OpenWindow(core.WindowOptions{Width: 240, Height: 160}, view)
			}), Options{
				CheckCommits: true, // Surface faults must stay isolated even when CheckCommits is enabled!
				Windows:      &core.WindowOptions{Width: 240, Height: 160},
				Host: HostOptions{
					Channel: NewHost(),
					OnError: func(err error) { errorsSeen <- err },
				},
			})
			t.Cleanup(e.Close)

			app.wait(t, "two windows to open", func() bool {
				return len(app.items(driver.ItemOpenSurface)) == 2
			})
			var ids []uint32
			for _, it := range app.items(driver.ItemOpenSurface) {
				ids = append(ids, it.Surface().ID)
			}
			badID, siblingID := ids[0], ids[1]

			badPlat := &fallibleSurfacePlatform{mounted: make(chan struct{}, 8), frames: make(chan struct{}, 8)}
			siblingPlat := &recorder{mounted: make(chan struct{}, 8), frames: make(chan struct{}, 8)}

			badEng := e.Attach(badID, badPlat)
			siblingEng := e.Attach(siblingID, siblingPlat)
			badEng.Resize(driver.Size{Width: 240, Height: 160}, driver.Geometry{})
			siblingEng.Resize(driver.Size{Width: 240, Height: 160}, driver.Geometry{})
			e.Sync()

			// Start a WaitApplied waiter on badID before triggering the fault so we
			// verify single-surface isolation unblocks it with ErrSurfaceClosed.
			waitAppliedCh := make(chan error, 1)
			go func() {
				waitAppliedCh <- e.WaitApplied(context.Background(), badID)
			}()
			time.Sleep(15 * time.Millisecond)

			// Inject the localized recoverable surface fault on badID.
			switch mode {
			case "mount_err":
				badPlat.mu.Lock()
				badPlat.failErr = errors.New("native window mount failed")
				badPlat.mu.Unlock()
				scope.Post(func() { label.Set("trigger-err") })
			case "mount_panic":
				badPlat.mu.Lock()
				badPlat.failPanic = &SurfaceFault{Err: errors.New("native view panic")}
				badPlat.mu.Unlock()
				scope.Post(func() { label.Set("trigger-panic") })
			case "report_error":
				badEng.ReportSurfaceError(errors.New("surface swapchain lost"))
			case "request_frame":
				badPlat.mu.Lock()
				badPlat.failFrame = &SurfaceFault{Err: errors.New("display link lost")}
				badPlat.mu.Unlock()
				// Focus badID so frameRequests routes the app's next frame request to it.
				badEng.SetFrameWindow(true, true)
				scope.Post(func() {
					scope.RequestAnimationFrame(func(time.Time) { frameTicks++ })
				})
			}
			e.Sync()

			// 1. Engine MUST still be running (e.exited NOT closed).
			select {
			case <-e.exited:
				t.Fatalf("mode %s: recoverable surface fault terminated the whole engine", mode)
			default:
			}

			// 2. ONLY the failing surface received destroyed(); app & sibling did NOT.
			if !surfaceDestroyed(&badPlat.recorder) {
				t.Fatalf("mode %s: failing surface did not receive WindowDestroy", mode)
			}
			if surfaceDestroyed(app) {
				t.Fatalf("mode %s: app surface 0 was erroneously destroyed", mode)
			}
			if surfaceDestroyed(siblingPlat) {
				t.Fatalf("mode %s: sibling surface was erroneously destroyed", mode)
			}

			// 3. OnError heard a *SurfaceFault identifying badID.
			select {
			case err := <-errorsSeen:
				var sf *SurfaceFault
				if !errors.As(err, &sf) || sf.Surface != badID {
					t.Fatalf("mode %s: OnError got %T (%v), want *SurfaceFault for surface %d", mode, err, err, badID)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("mode %s: OnError did not receive SurfaceFault", mode)
			}

			// 4. WaitApplied on badID unblocked with ErrSurfaceClosed.
			select {
			case err := <-waitAppliedCh:
				if !errors.Is(err, ErrSurfaceClosed) {
					t.Fatalf("mode %s: WaitApplied on isolated surface = %v, want ErrSurfaceClosed", mode, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("mode %s: WaitApplied on isolated surface remained blocked", mode)
			}

			// 5. Sibling surface continues receiving updates cleanly!
			scope.Post(func() { label.Set("sibling-alive") })
			e.Sync()
			siblingPlat.wait(t, "sibling surface update", func() bool {
				return slices.Contains(slices.Collect(values(siblingPlat.texts())), "sibling-alive")
			})

			// 6. Replacement platform can re-attach to badID and receive the full
			// reconstructed tree (via Remount) plus subsequent updates!
			replacement := &recorder{mounted: make(chan struct{}, 8)}
			reattached := e.Attach(badID, replacement)
			reattached.Resize(driver.Size{Width: 300, Height: 200}, driver.Geometry{})
			e.Sync()
			replacement.wait(t, "replacement surface full remount", func() bool {
				return slices.Contains(slices.Collect(values(replacement.texts())), "sibling-alive")
			})
			scope.Post(func() { label.Set("after-recreate") })
			e.Sync()
			replacement.wait(t, "replacement surface live update", func() bool {
				return slices.Contains(slices.Collect(values(replacement.texts())), "after-recreate")
			})

			// 7. Opening a brand-new window and attaching it also works cleanly.
			scope.Post(func() {
				scope.OpenWindow(core.WindowOptions{Width: 200, Height: 120}, func(*core.Scope) core.Node {
					return core.Text{Content: "fresh-window"}
				})
			})
			e.Sync()
			app.wait(t, "third window to open", func() bool {
				return len(app.items(driver.ItemOpenSurface)) >= 3
			})
			freshID := app.items(driver.ItemOpenSurface)[2].Surface().ID
			freshPlat := &recorder{mounted: make(chan struct{}, 8)}
			freshEng := e.Attach(freshID, freshPlat)
			freshEng.Resize(driver.Size{Width: 200, Height: 120}, driver.Geometry{})
			e.Sync()
			freshPlat.wait(t, "fresh window mount", func() bool {
				return slices.Contains(slices.Collect(values(freshPlat.texts())), "fresh-window")
			})
		})
	}
}

func TestCoreFaultCheckCommitsClosesExitedOnRepanic(t *testing.T) {
	// Directly invoke Engine.run inside a recovering wrapper so we can observe
	// BOTH the CheckCommits re-panic AND that e.exited is closed even across
	// that re-panic (preventing any <-e.exited / Sync / WaitApplied deadlock).
	p := &faultPlatform{broken: true}
	errorsSeen := make(chan error, 4)
	opts := Options{
		CheckCommits: true,
		Size:         driver.Size{Width: 200, Height: 100},
		Host: HostOptions{
			Channel: NewHost(),
			OnError: func(err error) { errorsSeen <- err },
		},
	}
	e := &Engine{runner: &runner{
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
		quitted: make(chan struct{}),
	}}

	// Start an external waiter on <-e.exited before e.run panics.
	exitedSeen := make(chan struct{})
	go func() {
		<-e.exited
		close(exitedSeen)
	}()

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		e.run(p, func(cx *core.Scope) core.Node {
			return core.Text{Content: "boom"}
		}, opts, Tokens{})
	}()

	if recovered == nil || recovered != "injected text fault" {
		t.Fatalf("CheckCommits re-panic = %v, want %q", recovered, "injected text fault")
	}

	// e.exited MUST already be closed even though CheckCommits re-panicked!
	select {
	case <-e.exited:
	default:
		t.Fatal("e.exited was NOT closed when CheckCommits re-panicked")
	}
	select {
	case <-exitedSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("external <-e.exited waiter remained blocked after CheckCommits re-panic")
	}

	if !surfaceDestroyed(&p.recorder) {
		t.Fatal("surface 0 did not receive WindowDestroy on core fault")
	}
	select {
	case err := <-errorsSeen:
		if _, ok := errors.AsType[*core.PanicError](err); !ok {
			t.Fatalf("OnError got %T, want *core.PanicError", err)
		}
	default:
		t.Fatal("OnError did not receive core PanicError")
	}
	if err := e.WaitApplied(context.Background(), 0); !errors.Is(err, ErrEngineStopped) {
		t.Fatalf("WaitApplied after core fault = %v, want ErrEngineStopped", err)
	}
}
