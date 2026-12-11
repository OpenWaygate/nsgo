package gpu

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nsgo-dev/nsgo/core"
	"github.com/nsgo-dev/nsgo/internal/driver"
)

const testAsyncDeadlockWGSL = `
struct VSOut {
	@builtin(position) pos: vec4<f32>,
};

@vertex
fn vs_main(@location(0) pos: vec3<f32>) -> VSOut {
	var out: VSOut;
	out.pos = vec4<f32>(pos, 1.0);
	return out;
}

@fragment
fn fs_main(in: VSOut) -> @location(0) vec4<f32> {
	return vec4<f32>(1.0, 0.0, 0.0, 1.0);
}
`

type testPostQueue struct {
	mu     sync.Mutex
	queued []func()
	notify chan struct{}
}

func newTestPostQueue() *testPostQueue {
	return &testPostQueue{notify: make(chan struct{}, 64)}
}

func (q *testPostQueue) Post(fn func()) {
	q.mu.Lock()
	q.queued = append(q.queued, fn)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *testPostQueue) Drain() int {
	total := 0
	for {
		q.mu.Lock()
		batch := q.queued
		q.queued = nil
		q.mu.Unlock()
		if len(batch) == 0 {
			return total
		}
		for _, fn := range batch {
			fn()
			total++
		}
	}
}

func newTestAsyncDevice(t *testing.T, scope *core.Scope) (*Device, PipelineDesc) {
	t.Helper()
	dev := newDevice(
		nil,
		scope,
		1,
		32,
		32,
		FormatRGBA8Unorm,
		ColorSpaceSRGB,
		2,
		Limits{},
		Features{},
		nil,
		AdapterInfo{},
	)
	dev.submitFn = func(f driver.GPUFrame) {
		if f.OnComplete != nil {
			f.OnComplete()
		}
	}
	mod := MustCompileWGSL(testAsyncDeadlockWGSL)
	desc := PipelineDesc{
		Label:    "async-test",
		Vertex:   ShaderStage{Module: mod, EntryPoint: "vs_main"},
		Fragment: ShaderStage{Module: mod, EntryPoint: "fs_main"},
		VertexBuffers: []VertexBufferLayout{{
			Stride:     12,
			Attributes: []VertexAttribute{{Location: 0, Offset: 0, Format: VertexFloat32x3}},
		}},
		Targets: []ColorTargetState{{Format: FormatRGBA8Unorm}},
	}
	return dev, desc
}

func TestCreatePipelineAsyncScopeDisposalUnblocksDone(t *testing.T) {
	q := newTestPostQueue()
	root := core.NewRoot(core.RootOptions{Post: q.Post})
	defer root.Dispose()

	var child *core.Scope
	root.Run(func() {
		child = root.Child()
	})

	dev, desc := newTestAsyncDevice(t, root)

	compileStarted := make(chan struct{}, 4)
	releaseCompile := make(chan struct{})
	prevHook := compilePipelineArtifactsHook
	compilePipelineArtifactsHook = func(dd driver.GPUPipelineDesc) (*driver.GPUPipelineArtifacts, error) {
		compileStarted <- struct{}{}
		<-releaseCompile
		return compilePipelineArtifacts(dd)
	}
	t.Cleanup(func() {
		compilePipelineArtifactsHook = prevHook
	})

	var (
		readyCalls atomic.Int32
		readyErr   error
		readyMu    sync.Mutex
	)
	var pipe *Pipeline
	var (
		precompileCalls atomic.Int32
		precompileErr   error
		precompileMu    sync.Mutex
	)
	var batch []*Pipeline

	child.Run(func() {
		pipe = dev.CreatePipelineAsync(child, desc, func(_ *Pipeline, err error) {
			readyMu.Lock()
			readyErr = err
			readyMu.Unlock()
			readyCalls.Add(1)
		})
		batch = dev.PrecompilePipelines(child, []PipelineDesc{desc, desc}, func(_ []*Pipeline, err error) {
			precompileMu.Lock()
			precompileErr = err
			precompileMu.Unlock()
			precompileCalls.Add(1)
		})
	})

	// Wait until all 3 background compilations are blocked in flight.
	for range 3 {
		select {
		case <-compileStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for background compilations to start")
		}
	}

	// Dispose the owning scope while compilations are still blocked in flight.
	child.Dispose()

	// Done() must unblock promptly even before compilePipelineArtifacts returns, and report ErrDeviceLost.
	for i, p := range append([]*Pipeline{pipe}, batch...) {
		select {
		case <-p.Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("pipeline %d Done() deadlocked after scope disposal", i)
		}
		if gpuErr, ok := errors.AsType[Error](p.Err()); !ok || gpuErr.Code != ErrDeviceLost {
			t.Fatalf("pipeline %d Err() = %v, want ErrDeviceLost", i, p.Err())
		}
	}

	if got := readyCalls.Load(); got != 1 {
		t.Fatalf("onReady calls = %d, want 1", got)
	}
	readyMu.Lock()
	if gotReadyErr, ok := errors.AsType[Error](readyErr); !ok || gotReadyErr.Code != ErrDeviceLost {
		t.Fatalf("onReady err = %v, want ErrDeviceLost", readyErr)
	}
	readyMu.Unlock()

	if got := precompileCalls.Load(); got != 1 {
		t.Fatalf("PrecompilePipelines onDone calls = %d, want 1", got)
	}
	precompileMu.Lock()
	if gotPreErr, ok := errors.AsType[Error](precompileErr); !ok || gotPreErr.Code != ErrDeviceLost {
		t.Fatalf("PrecompilePipelines err = %v, want ErrDeviceLost", precompileErr)
	}
	precompileMu.Unlock()

	// Unblock background workers and drain any late posts: must not panic or double-fire callbacks.
	close(releaseCompile)
	time.Sleep(20 * time.Millisecond)
	q.Drain()
	if got := readyCalls.Load(); got != 1 {
		t.Fatalf("onReady calls after worker completion = %d, want 1", got)
	}
	if got := precompileCalls.Load(); got != 1 {
		t.Fatalf("PrecompilePipelines onDone calls after worker completion = %d, want 1", got)
	}
}

func TestCreatePipelineAsyncScopeDisposalAfterPostQueuedUnblocksDone(t *testing.T) {
	q := newTestPostQueue()
	root := core.NewRoot(core.RootOptions{Post: q.Post})
	defer root.Dispose()

	var child *core.Scope
	root.Run(func() {
		child = root.Child()
	})

	dev, desc := newTestAsyncDevice(t, root)

	var readyCalls atomic.Int32
	var pipe *Pipeline
	child.Run(func() {
		pipe = dev.CreatePipelineAsync(child, desc, func(_ *Pipeline, _ error) {
			readyCalls.Add(1)
		})
	})

	// Wait until compilation finishes and schedules finish via postScope.Post.
	select {
	case <-q.notify:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for postScope.Post")
	}

	// Dispose the scope BEFORE the host drains the posted closure (so Scope.Post drops it).
	child.Dispose()

	select {
	case <-pipe.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done() deadlocked when scope was disposed with finish queued in Post")
	}
	var gpuErr Error
	if !errors.As(pipe.Err(), &gpuErr) || gpuErr.Code != ErrDeviceLost {
		t.Fatalf("pipe.Err() = %v, want ErrDeviceLost", pipe.Err())
	}

	// Drain the dropped Post closure; callback must have fired once and never panic.
	q.Drain()
	if got := readyCalls.Load(); got != 1 {
		t.Fatalf("onReady calls = %d, want 1", got)
	}
}

func TestCreatePipelineAsyncDeviceInvalidateUnblocksDone(t *testing.T) {
	q := newTestPostQueue()
	root := core.NewRoot(core.RootOptions{Post: q.Post})
	defer root.Dispose()

	dev, desc := newTestAsyncDevice(t, root)

	compileStarted := make(chan struct{}, 2)
	releaseCompile := make(chan struct{})
	prevHook := compilePipelineArtifactsHook
	compilePipelineArtifactsHook = func(dd driver.GPUPipelineDesc) (*driver.GPUPipelineArtifacts, error) {
		compileStarted <- struct{}{}
		<-releaseCompile
		return compilePipelineArtifacts(dd)
	}
	t.Cleanup(func() {
		compilePipelineArtifactsHook = prevHook
	})

	var onDoneCalls atomic.Int32
	var onDoneErr error
	var mu sync.Mutex
	var batch []*Pipeline
	root.Run(func() {
		batch = dev.PrecompilePipelines(root, []PipelineDesc{desc}, func(_ []*Pipeline, err error) {
			mu.Lock()
			onDoneErr = err
			mu.Unlock()
			onDoneCalls.Add(1)
		})
	})

	select {
	case <-compileStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background compile to start")
	}

	// Lose the device while the scope is still alive and compilation is in flight.
	dev.invalidate(LostDestroyed, "device lost mid-compile")

	select {
	case <-batch[0].Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done() deadlocked after Device.invalidate")
	}
	var gpuErr Error
	if !errors.As(batch[0].Err(), &gpuErr) || gpuErr.Code != ErrDeviceLost {
		t.Fatalf("batch[0].Err() = %v, want ErrDeviceLost", batch[0].Err())
	}
	if got := onDoneCalls.Load(); got != 1 {
		t.Fatalf("onDone calls = %d, want 1", got)
	}
	mu.Lock()
	if !errors.As(onDoneErr, &gpuErr) || gpuErr.Code != ErrDeviceLost {
		t.Fatalf("onDone err = %v, want ErrDeviceLost", onDoneErr)
	}
	mu.Unlock()

	close(releaseCompile)
	time.Sleep(20 * time.Millisecond)
	q.Drain()
	if got := onDoneCalls.Load(); got != 1 {
		t.Fatalf("onDone calls after late compile finish = %d, want 1", got)
	}
}

func TestPrecompilePipelinesInvalidDescScopeDisposalStillFiresOnDone(t *testing.T) {
	q := newTestPostQueue()
	root := core.NewRoot(core.RootOptions{Post: q.Post})
	defer root.Dispose()

	var child *core.Scope
	root.Run(func() {
		child = root.Child()
	})
	dev, _ := newTestAsyncDevice(t, root)

	var calls atomic.Int32
	var gotErr error
	child.Run(func() {
		dev.PrecompilePipelines(child, []PipelineDesc{{Label: "missing-vs"}}, func(_ []*Pipeline, err error) {
			gotErr = err
			calls.Add(1)
		})
	})

	// Dispose child before draining Post queue; onDone must still fire once.
	child.Dispose()
	q.Drain()
	if got := calls.Load(); got != 1 {
		t.Fatalf("onDone calls = %d, want 1", got)
	}
	var gpuErr Error
	if !errors.As(gotErr, &gpuErr) || gpuErr.Code != ErrInvalidDescriptor {
		t.Fatalf("gotErr = %v, want ErrInvalidDescriptor", gotErr)
	}
}

func TestPipelineCacheAttachesBlobCacheToDriverDesc(t *testing.T) {
	devNoCache, desc := newTestAsyncDevice(t, nil)
	ddNoCache, _, err := devNoCache.preparePipelineDesc(desc)
	if err != nil {
		t.Fatalf("preparePipelineDesc without cache: %v", err)
	}
	if ddNoCache.BlobCache != nil {
		t.Fatalf("expected untyped nil BlobCache when device has no cache, got %T", ddNoCache.BlobCache)
	}

	devWithCache, _ := newTestAsyncDevice(t, nil)
	cache := NewMemoryPipelineCache()
	devWithCache.cache = cache
	ddWithCache, _, err := devWithCache.preparePipelineDesc(desc)
	if err != nil {
		t.Fatalf("preparePipelineDesc with cache: %v", err)
	}
	if ddWithCache.BlobCache != cache {
		t.Fatalf("expected dd.BlobCache to reference device's PipelineCache")
	}
}

func BenchmarkPipelineCacheColdVsWarm(b *testing.B) {
	dev := newDevice(
		nil,
		nil,
		1,
		32,
		32,
		FormatRGBA8Unorm,
		ColorSpaceSRGB,
		2,
		Limits{},
		Features{},
		nil,
		AdapterInfo{},
	)
	mod := MustCompileWGSL(testAsyncDeadlockWGSL)
	desc := PipelineDesc{
		Label:    "bench-pipe",
		Vertex:   ShaderStage{Module: mod, EntryPoint: "vs_main"},
		Fragment: ShaderStage{Module: mod, EntryPoint: "fs_main"},
		VertexBuffers: []VertexBufferLayout{{
			Stride:     12,
			Attributes: []VertexAttribute{{Location: 0, Offset: 0, Format: VertexFloat32x3}},
		}},
		Targets: []ColorTargetState{{Format: FormatRGBA8Unorm}},
	}
	dd, key, err := dev.preparePipelineDesc(desc)
	if err != nil {
		b.Fatalf("preparePipelineDesc: %v", err)
	}

	b.Run("Cold", func(b *testing.B) {
		var translations uint64
		for b.Loop() {
			cache := NewMemoryPipelineCache()
			if _, err := compileOrLoadPipelineArtifacts(cache, key, dd, false); err != nil {
				b.Fatalf("cold compileOrLoadPipelineArtifacts: %v", err)
			}
			translations += cache.CacheStats().Compilations
		}
		b.ReportMetric(float64(translations)/float64(b.N), "ir_translations/op")
	})

	b.Run("Warm", func(b *testing.B) {
		cache := NewMemoryPipelineCache()
		if _, err := compileOrLoadPipelineArtifacts(cache, key, dd, false); err != nil {
			b.Fatalf("prime cache: %v", err)
		}
		cache.ResetStats()
		for b.Loop() {
			art, err := compileOrLoadPipelineArtifacts(cache, key, dd, false)
			if err != nil || art == nil {
				b.Fatalf("warm compileOrLoadPipelineArtifacts: art=%v err=%v", art, err)
			}
		}
		st := cache.CacheStats()
		if st.Compilations != 0 {
			b.Fatalf("expected 0 IR translations on warm cache, got %d", st.Compilations)
		}
		b.ReportMetric(float64(st.Compilations)/float64(b.N), "ir_translations/op")
	})
}
