package engine

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

// asyncMountPlatform simulates a native backend whose Mount returns immediately
// after enqueueing a batch for asynchronous main-thread apply & screen presentation.
type asyncMountPlatform struct {
	core.ApproxTextEngine
	mu      sync.Mutex
	surface uint32
	eng     *Engine
	queued  []queuedBatch
	applied []string
}

type queuedBatch struct {
	seq   uint64
	batch *driver.MountBatch
}

func (p *asyncMountPlatform) Mount(b *driver.MountBatch) {
	p.mu.Lock()
	var seq uint64
	if p.eng != nil {
		seq = p.eng.SurfaceCommitSeq(p.surface)
	}
	p.queued = append(p.queued, queuedBatch{seq: seq, batch: b})
	p.mu.Unlock()
}

func (p *asyncMountPlatform) BarrierCapabilities() BarrierCapabilities {
	return BarrierCapabilities{Applied: true, Presented: true}
}

func (p *asyncMountPlatform) RequestFrame()             {}
func (p *asyncMountPlatform) SubmitGPU(driver.GPUFrame) {}

func (p *asyncMountPlatform) latestSeq() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queued) == 0 {
		return 0
	}
	return p.queued[len(p.queued)-1].seq
}

func (p *asyncMountPlatform) applyAll() uint64 {
	p.mu.Lock()
	items := slices.Clone(p.queued)
	var maxSeq uint64
	for _, q := range items {
		maxSeq = max(maxSeq, q.seq)
		for _, it := range q.batch.Items {
			if it.Kind == driver.ItemText {
				p.applied = append(p.applied, it.Text.Text)
			}
		}
	}
	eng := p.eng
	surf := p.surface
	p.mu.Unlock()
	if eng != nil && maxSeq > 0 {
		eng.MarkApplied(surf, maxSeq)
	}
	return maxSeq
}

func (p *asyncMountPlatform) presentThrough(seq uint64) {
	p.mu.Lock()
	eng := p.eng
	surf := p.surface
	p.mu.Unlock()
	if eng != nil && seq > 0 {
		eng.MarkPresented(surf, seq)
	}
}

func (p *asyncMountPlatform) hasAppliedText(want string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.applied, want)
}

type sequencedRecorder struct {
	recorder
	seqMu sync.Mutex
	seqs  []uint64
}

func (s *sequencedRecorder) MountCommit(seq uint64, b *driver.MountBatch) {
	s.seqMu.Lock()
	s.seqs = append(s.seqs, seq)
	s.seqMu.Unlock()
	s.recorder.Mount(b)
}

func (s *sequencedRecorder) lastSeq() uint64 {
	s.seqMu.Lock()
	defer s.seqMu.Unlock()
	if len(s.seqs) == 0 {
		return 0
	}
	return s.seqs[len(s.seqs)-1]
}

type sharedRecorder struct {
	recorder
	presented bool
}

func (*sharedRecorder) MountsAtOnce() {}

func (s *sharedRecorder) BarrierCapabilities() BarrierCapabilities {
	return BarrierCapabilities{Applied: true, Presented: s.presented}
}

func TestSyncVsWaitAppliedAndPresentedWithDelayedMount(t *testing.T) {
	p := &asyncMountPlatform{surface: 0}
	var scope *core.Scope
	var label *core.Signal[string]
	e := Start(p, func(cx *core.Scope) core.Node {
		scope = cx
		label = core.NewSignal(cx, "initial")
		return core.Text{ContentFunc: label.Get}
	}, Options{Size: driver.Size{Width: 120, Height: 80}})
	t.Cleanup(e.Close)

	p.mu.Lock()
	p.eng = e
	p.mu.Unlock()

	// Sync returns immediately after engine hands initial batch to Platform.Mount,
	// even though native apply and presentation have NOT happened yet!
	e.Sync()
	initSeq := e.CommitSeq()
	if initSeq == 0 {
		t.Fatal("CommitSeq() == 0 after initial Sync")
	}
	if p.hasAppliedText("initial") {
		t.Fatal("expected delayed native apply not to have run yet")
	}

	// Post a state change and Sync: Sync succeeds immediately upon handoff,
	// while WaitApplied and WaitPresented must block until platform signals them.
	scope.Post(func() { label.Set("updated") })
	e.Sync()
	updatedSeq := e.CommitSeq()
	if updatedSeq <= initSeq {
		t.Fatalf("CommitSeq() did not advance: init=%d updated=%d", initSeq, updatedSeq)
	}
	if p.latestSeq() != updatedSeq {
		t.Fatalf("platform observed seq %d inside Mount, want %d", p.latestSeq(), updatedSeq)
	}
	if p.hasAppliedText("updated") {
		t.Fatal("Sync conflated handoff with native apply")
	}

	appliedDone := make(chan error, 1)
	go func() {
		appliedDone <- e.WaitApplied(context.Background(), 0)
	}()
	presentedDone := make(chan error, 1)
	go func() {
		presentedDone <- e.WaitPresented(context.Background(), 0)
	}()

	// Neither WaitApplied nor WaitPresented may return before native apply runs.
	select {
	case err := <-appliedDone:
		t.Fatalf("WaitApplied returned early before MarkApplied: %v", err)
	case err := <-presentedDone:
		t.Fatalf("WaitPresented returned early before MarkPresented: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	// Complete native apply -> WaitApplied unblocks, WaitPresented STILL waits!
	seq := p.applyAll()
	if seq != updatedSeq {
		t.Fatalf("applied seq = %d, want %d", seq, updatedSeq)
	}
	select {
	case err := <-appliedDone:
		if err != nil {
			t.Fatalf("WaitApplied returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitApplied did not unblock after MarkApplied")
	}
	if !p.hasAppliedText("updated") {
		t.Fatal("native view was not updated when WaitApplied returned")
	}

	select {
	case err := <-presentedDone:
		t.Fatalf("WaitPresented returned before MarkPresented: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	// Complete on-screen presentation -> WaitPresented unblocks!
	p.presentThrough(seq)
	select {
	case err := <-presentedDone:
		if err != nil {
			t.Fatalf("WaitPresented returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitPresented did not unblock after MarkPresented")
	}
}

func TestSequencedMounterMultiSurfaceAndSharedMounterBarriers(t *testing.T) {
	// 1. SharedMounter automatically marks commits applied upon Mount return,
	// while still keeping WaitPresented explicit when supported.
	sp := &sharedRecorder{presented: true}
	var sharedSig *core.Signal[string]
	var sharedScope *core.Scope
	se := Start(sp, func(cx *core.Scope) core.Node {
		sharedScope = cx
		sharedSig = core.NewSignal(cx, "a")
		return core.Text{ContentFunc: sharedSig.Get}
	}, Options{Size: driver.Size{Width: 100, Height: 100}})
	t.Cleanup(se.Close)
	se.Sync()

	sharedScope.Post(func() { sharedSig.Set("b") })
	if err := se.WaitApplied(context.Background(), 0); err != nil {
		t.Fatalf("SharedMounter WaitApplied error: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := se.WaitPresented(ctx, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SharedMounter WaitPresented without MarkPresented = %v, want DeadlineExceeded", err)
	}
	se.MarkPresented(0, se.CommitSeq())
	if err := se.WaitPresented(context.Background(), 0); err != nil {
		t.Fatalf("SharedMounter WaitPresented after MarkPresented = %v, want nil", err)
	}

	// 2. Multi-surface SequencedMounter tracks each surface independently.
	app := &recorder{mounted: make(chan struct{}, 8)}
	var scope *core.Scope
	var msg *core.Signal[string]
	e := Start(app, core.AppRoot(func(cx *core.Scope) {
		scope = cx
		msg = core.NewSignal(cx, "v1")
		view := func(*core.Scope) core.Node { return core.Text{ContentFunc: msg.Get} }
		cx.SetMainView(view)
		cx.OpenWindow(core.WindowOptions{Width: 200, Height: 100}, view)
	}), Options{Windows: &core.WindowOptions{Width: 200, Height: 100}})
	t.Cleanup(e.Close)

	app.wait(t, "two surfaces to open", func() bool {
		return len(app.items(driver.ItemOpenSurface)) == 2
	})
	var ids []uint32
	for _, it := range app.items(driver.ItemOpenSurface) {
		ids = append(ids, it.Surface().ID)
	}
	p1 := &sequencedRecorder{}
	p2 := &sequencedRecorder{}
	w1 := e.Attach(ids[0], p1)
	w2 := e.Attach(ids[1], p2)
	e.Sync()

	// Post a change without calling Sync first: WaitApplied must fence first!
	scope.Post(func() { msg.Set("v2") })
	w1Done := make(chan error, 1)
	w2Done := make(chan error, 1)
	go func() { w1Done <- e.WaitApplied(context.Background(), ids[0]) }()
	go func() { w2Done <- e.WaitApplied(context.Background(), ids[1]) }()

	// Wait until the new commit reaches both SequencedMounters.
	e.Sync()
	if p1.lastSeq() != w1.CommitSeq() || p2.lastSeq() != w2.CommitSeq() {
		t.Fatalf("SequencedMounter seqs = (%d, %d), CommitSeq = (%d, %d)", p1.lastSeq(), p2.lastSeq(), w1.CommitSeq(), w2.CommitSeq())
	}

	// Mark ONLY surface 1 applied: surface 1 unblocks while surface 2 stays blocked.
	e.MarkApplied(ids[0], p1.lastSeq())
	select {
	case err := <-w1Done:
		if err != nil {
			t.Fatalf("surface 1 WaitApplied error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("surface 1 WaitApplied did not unblock")
	}
	select {
	case err := <-w2Done:
		t.Fatalf("surface 2 WaitApplied unblocked when only surface 1 was marked: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	e.MarkApplied(ids[1], p2.lastSeq())
	select {
	case err := <-w2Done:
		if err != nil {
			t.Fatalf("surface 2 WaitApplied error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("surface 2 WaitApplied did not unblock")
	}
}

type barrierRecorder struct {
	recorder
	caps BarrierCapabilities
}

func (b *barrierRecorder) BarrierCapabilities() BarrierCapabilities { return b.caps }

func TestWaitAppliedAndPresentedCancelAndLifecycle(t *testing.T) {
	app := &barrierRecorder{
		mounted: make(chan struct{}, 8),
		caps:    BarrierCapabilities{Applied: true, Presented: true},
	}
	e := Start(app, core.AppRoot(func(cx *core.Scope) {
		cx.SetMainView(func(*core.Scope) core.Node { return core.Text{Content: "win1"} })
	}), Options{Windows: &core.WindowOptions{Width: 200, Height: 100}})

	app.wait(t, "surface to open", func() bool {
		return len(app.items(driver.ItemOpenSurface)) == 1
	})
	id := app.items(driver.ItemOpenSurface)[0].Surface().ID
	w1 := e.Attach(id, &barrierRecorder{caps: BarrierCapabilities{Applied: true, Presented: true}})
	e.Sync()

	// 1. Context timeout returns DeadlineExceeded cleanly.
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := e.WaitApplied(ctx, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitApplied timeout = %v, want DeadlineExceeded", err)
	}

	// 2. Detaching surface unblocks WaitPresented with ErrSurfaceClosed.
	presDone := make(chan error, 1)
	go func() {
		presDone <- e.WaitPresented(context.Background(), id)
	}()
	time.Sleep(20 * time.Millisecond)
	w1.Close() // detaches opened surface
	select {
	case err := <-presDone:
		if !errors.Is(err, ErrSurfaceClosed) {
			t.Fatalf("WaitPresented after surface detach = %v, want ErrSurfaceClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitPresented remained blocked after surface detach")
	}

	// 3. Closing engine unblocks WaitApplied on surface 0 with ErrEngineStopped.
	appDone := make(chan error, 1)
	go func() {
		appDone <- e.WaitApplied(context.Background(), 0)
	}()
	time.Sleep(20 * time.Millisecond)
	e.Close()
	select {
	case err := <-appDone:
		if !errors.Is(err, ErrEngineStopped) {
			t.Fatalf("WaitApplied after engine close = %v, want ErrEngineStopped", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitApplied remained blocked after engine close")
	}
	if err := e.WaitApplied(context.Background(), 0); !errors.Is(err, ErrEngineStopped) {
		t.Fatalf("post-close WaitApplied = %v, want ErrEngineStopped", err)
	}
}

type plainSharedRecorder struct {
	recorder
}

func (*plainSharedRecorder) MountsAtOnce() {}

type sequencedFalliblePlatform struct {
	recorder
	mu       sync.Mutex
	eng      *Engine
	failErr  error
	lastSeq  uint64
	bindSeen bool
}

func (p *sequencedFalliblePlatform) BindEngine(e *Engine) {
	p.mu.Lock()
	p.eng = e
	p.bindSeen = true
	p.mu.Unlock()
}

func (p *sequencedFalliblePlatform) BarrierCapabilities() BarrierCapabilities {
	return BarrierCapabilities{Applied: true, Presented: true}
}

func (p *sequencedFalliblePlatform) MountCommitErr(seq uint64, b *driver.MountBatch) error {
	p.mu.Lock()
	err := p.failErr
	eng := p.eng
	p.lastSeq = seq
	p.mu.Unlock()
	if err != nil {
		return err
	}
	p.recorder.Mount(b)
	if eng != nil && seq > 0 {
		eng.MarkApplied(eng.SurfaceID(), seq)
		eng.MarkPresented(eng.SurfaceID(), seq)
	}
	return nil
}

func TestWaitBarriersReturnUnsupportedInsteadOfBlocking(t *testing.T) {
	// 1. Plain Platform (neither SequencedMounter, SharedMounter, nor BarrierReporter):
	// both WaitApplied and WaitPresented fail fast with ErrBarrierUnsupported.
	plain := &recorder{}
	ePlain := Start(plain, func(*core.Scope) core.Node { return core.Text{Content: "plain"} }, Options{Size: driver.Size{Width: 100, Height: 80}})
	t.Cleanup(ePlain.Close)
	if err := ePlain.WaitApplied(context.Background(), 0); !errors.Is(err, ErrBarrierUnsupported) || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("plain Platform WaitApplied = %v, want ErrBarrierUnsupported", err)
	}
	if err := ePlain.WaitPresented(context.Background(), 0); !errors.Is(err, ErrBarrierUnsupported) || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("plain Platform WaitPresented = %v, want ErrBarrierUnsupported", err)
	}

	// 2. SharedMounter without BarrierReporter supports WaitApplied and fails fast on WaitPresented.
	shared := &plainSharedRecorder{}
	eShared := Start(shared, func(*core.Scope) core.Node { return core.Text{Content: "shared"} }, Options{Size: driver.Size{Width: 100, Height: 80}})
	t.Cleanup(eShared.Close)
	if err := eShared.WaitApplied(context.Background(), 0); err != nil {
		t.Fatalf("SharedMounter WaitApplied = %v, want nil", err)
	}
	if err := eShared.WaitPresented(context.Background(), 0); !errors.Is(err, ErrBarrierUnsupported) || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SharedMounter WaitPresented = %v, want ErrBarrierUnsupported", err)
	}

	// 3. SequencedMounter without BarrierReporter supports WaitApplied and fails fast on WaitPresented.
	seqRec := &sequencedRecorder{}
	eSeq := Start(seqRec, func(*core.Scope) core.Node { return core.Text{Content: "seq"} }, Options{Size: driver.Size{Width: 100, Height: 80}})
	t.Cleanup(eSeq.Close)
	eSeq.Sync()
	if err := eSeq.WaitPresented(context.Background(), 0); !errors.Is(err, ErrBarrierUnsupported) || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SequencedMounter WaitPresented = %v, want ErrBarrierUnsupported", err)
	}
	eSeq.MarkApplied(0, seqRec.lastSeq())
	if err := eSeq.WaitApplied(context.Background(), 0); err != nil {
		t.Fatalf("SequencedMounter WaitApplied = %v, want nil", err)
	}
}

func TestEngineBinderAndSequencedFallibleMounter(t *testing.T) {
	app := &sequencedFalliblePlatform{mounted: make(chan struct{}, 8)}
	var scope *core.Scope
	var label *core.Signal[string]
	errorsSeen := make(chan error, 4)
	e := Start(app, core.AppRoot(func(cx *core.Scope) {
		scope = cx
		label = core.NewSignal(cx, "v1")
		view := func(*core.Scope) core.Node { return core.Text{ContentFunc: label.Get} }
		cx.SetMainView(view)
		cx.OpenWindow(core.WindowOptions{Width: 200, Height: 100}, view)
	}), Options{
		Windows: &core.WindowOptions{Width: 200, Height: 100},
		Host: HostOptions{
			Channel: NewHost(),
			OnError: func(err error) { errorsSeen <- err },
		},
	})
	t.Cleanup(e.Close)

	app.wait(t, "two surfaces to open", func() bool {
		return len(app.items(driver.ItemOpenSurface)) == 2
	})
	var ids []uint32
	for _, it := range app.items(driver.ItemOpenSurface) {
		ids = append(ids, it.Surface().ID)
	}
	p1 := &sequencedFalliblePlatform{mounted: make(chan struct{}, 8)}
	p2 := &sequencedFalliblePlatform{mounted: make(chan struct{}, 8)}
	w1 := e.Attach(ids[0], p1)
	w2 := e.Attach(ids[1], p2)
	w1.Resize(driver.Size{Width: 200, Height: 100}, driver.Geometry{})
	w2.Resize(driver.Size{Width: 200, Height: 100}, driver.Geometry{})

	if err := e.WaitPresented(context.Background(), ids[0]); err != nil {
		t.Fatalf("surface 1 WaitPresented = %v, want nil", err)
	}
	if err := e.WaitPresented(context.Background(), ids[1]); err != nil {
		t.Fatalf("surface 2 WaitPresented = %v, want nil", err)
	}
	p1.mu.Lock()
	bound1 := p1.bindSeen
	p1.mu.Unlock()
	if !bound1 {
		t.Fatal("BindEngine was not called before first commit on attached surface")
	}

	// Inject a recoverable mount error on surface 1: only surface 1 isolates, surface 2 keeps presenting.
	p1.mu.Lock()
	p1.failErr = errors.New("lost native window")
	p1.mu.Unlock()
	scope.Post(func() { label.Set("v2") })
	if err := e.WaitPresented(context.Background(), ids[1]); err != nil {
		t.Fatalf("sibling surface WaitPresented after peer fault = %v, want nil", err)
	}
	if err := e.WaitApplied(context.Background(), ids[0]); !errors.Is(err, ErrSurfaceClosed) {
		t.Fatalf("isolated surface WaitApplied = %v, want ErrSurfaceClosed", err)
	}
	select {
	case err := <-errorsSeen:
		var sf *SurfaceFault
		if !errors.As(err, &sf) || sf.Surface != ids[0] {
			t.Fatalf("OnError got %v, want *SurfaceFault for surface %d", err, ids[0])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected SurfaceFault on OnError")
	}
}
