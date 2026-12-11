//go:build darwin

package apple

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"math/bits"
	"os"
	"runtime"
	"slices"
	"strings"
	"structs"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/ebitengine/purego/objc"
	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/objcblock"
	"github.com/nsgo-dev/nsgo/internal/shaderir"
	"github.com/nsgo-dev/nsgo/internal/shaderir/msl"
)

// Hot Metal render command encoder selectors cached once so draws and bind
// group updates never look up selector strings or dispatch through reflection.
var (
	selSetVertexBufferOffsetAtIndex   = sel("setVertexBuffer:offset:atIndex:")
	selSetFragmentBufferOffsetAtIndex = sel("setFragmentBuffer:offset:atIndex:")
	selSetVertexBufferOffsetOnly      = sel("setVertexBufferOffset:atIndex:")
	selSetFragmentBufferOffsetOnly    = sel("setFragmentBufferOffset:atIndex:")
	selSetVertexBytesLengthAtIndex    = sel("setVertexBytes:length:atIndex:")
	selSetFragmentBytesLengthAtIndex  = sel("setFragmentBytes:length:atIndex:")
	selSetVertexTextureAtIndex        = sel("setVertexTexture:atIndex:")
	selSetFragmentTextureAtIndex      = sel("setFragmentTexture:atIndex:")
	selSetVertexSamplerStateAtIndex   = sel("setVertexSamplerState:atIndex:")
	selSetFragmentSamplerStateAtIndex = sel("setFragmentSamplerState:atIndex:")
	selSetRenderPipelineState         = sel("setRenderPipelineState:")
	selSetDepthStencilState           = sel("setDepthStencilState:")
	selSetFrontFacingWinding          = sel("setFrontFacingWinding:")
	selSetCullMode                    = sel("setCullMode:")
	selSetStencilReferenceValue       = sel("setStencilReferenceValue:")
	selDrawPrimitives                 = sel("drawPrimitives:vertexStart:vertexCount:")
	selDrawPrimitivesInstanced        = sel("drawPrimitives:vertexStart:vertexCount:instanceCount:")
	selDrawPrimitivesInstancedBase    = sel("drawPrimitives:vertexStart:vertexCount:instanceCount:baseInstance:")
	selDrawPrimitivesIndirect         = sel("drawPrimitives:indirectBuffer:indirectBufferOffset:")
	selDrawIndexedPrimitives          = sel("drawIndexedPrimitives:indexCount:indexType:indexBuffer:indexBufferOffset:instanceCount:")
	selDrawIndexedPrimitivesBase      = sel("drawIndexedPrimitives:indexCount:indexType:indexBuffer:indexBufferOffset:instanceCount:baseVertex:baseInstance:")
	selDrawIndexedPrimitivesIndirect  = sel("drawIndexedPrimitives:indexType:indexBuffer:indexBufferOffset:indirectBuffer:indirectBufferOffset:")
	selMTLLength                      = sel("length")
	selEndEncoding                    = sel("endEncoding")
)

const maxFastBindGroups = 8

// A gpu.View on macOS and iOS draws with Metal (docs/architecture/gpu.md). Its GPULayer is a CAMetalLayer whose render goroutine owns every Metal resource the view's frames create: frames arrive from the engine goroutine through Submit, independent of view-tree commits, and run in order on the layer's command queue. Passes that target the view draw into a persistent surface texture, which a presenting frame copies into the layer's next drawable, so a pass that loads the surface sees the last frame and ReadSurface reads what the view shows.

// GPUSupported reports whether the machine has a Metal device for gpu.View, from any goroutine.
func GPUSupported() bool { return loadMetal() }

// gpuGenerations numbers the devices of every GPU layer, so a frame recorded for a released layer's device never runs on a later one's.
var (
	gpuGenerations atomic.Uint32
	gpuRendersMu   sync.Mutex
	gpuRenders     = map[*gpuRender]struct{}{}
)

// GPULayer is a gpu.View's Metal surface.
type GPULayer struct {
	Layer         objc.ID
	render        *gpuRender
	width, height int // the drawable's pixel size, on the main thread
	ready         bool
}

type gpuRender struct {
	layer, queue objc.ID
	device       objc.ID // retained MTLDevice for the current deviceGen
	deviceGen    uint64  // shared Metal device generation this render is bound to
	cfg          driver.GPUViewConfig
	format       driver.GPUTextureFormat // the surface's color format
	colorSpace   driver.GPUColorSpace    // the surface's negotiated color space
	generation   atomic.Uint32
	emit         func(*driver.GPUEvent)
	wake         chan struct{}
	done         chan struct{}

	mu          sync.Mutex
	pending     []gpuWork
	closed      bool
	lossPending bool
	lossDevGen  uint64
	lossReason  driver.GPUDeviceLostReason
	lossMsg     string
	// inflight counts the command buffers committed whose completion handlers have not run.
	inflight      sync.WaitGroup
	width, height int // the surface's pixel size, which the main thread sets

	// The rest belongs to the render goroutine.
	buffers     map[driver.GPUID]objc.ID
	bufferSizes map[driver.GPUID]uint64
	textures    map[driver.GPUID]*gpuTexture
	samplers    map[driver.GPUID]objc.ID
	layouts     map[driver.GPUID]*gpuBindGroupLayout
	groups      map[driver.GPUID]*gpuBindGroup
	pipelines   map[driver.GPUID]*gpuPipeline
	// bindRecorder and bindSizesRecorder are set only in tests to record Metal bind-group calls without a live MTLRenderCommandEncoder.
	bindRecorder      func(op gpuBindOp)
	bindSizesRecorder func(stage driver.GPUShaderStageFlags, slot uint, sizes []uint32)
	// surface is what passes targeting the view draw into, resolved from msaa when the view samples more than once; depth is its depth buffer. fresh says their contents are undefined until a pass clears them.
	surface, msaa, depth *gpuTexture
	freshColor           bool
	freshDepth           bool
	last                 objc.ID // the command buffer committed last
	timestampCounterSet  objc.ID
	calCPU, calGPU       uint64
	samplePoolMu         sync.Mutex
	samplePool           []metalSampleBuf
	samplePoolClosed     bool
	stagingPoolMu        sync.Mutex
	stagingPool          []metalStagingChunk
	stagingPoolBytes     uint
	stagingPoolClosed    bool
	stagingAllocs        atomic.Int64

	sourceCtx    context.Context
	sourceCancel context.CancelFunc
	sourceWG     sync.WaitGroup
}

// gpuWork is a frame for the render goroutine, a closure fn(run), or, with done set, a barrier it closes once the GPU has finished every frame before it.
type gpuWork struct {
	frame driver.GPUFrame
	fn    func(run bool)
	done  chan struct{}
}

type gpuTexture struct {
	object objc.ID
	desc   driver.GPUTextureDesc
	// external marks a texture GPUOpImportTexture opened, which is only sampled.
	external bool
}

// gpuBindingSlot mirrors msl.BindingSlot without naming its package, so an
// app that draws no GPU view links none of the Metal shader writer.
// Stage restricts the slot to vertex and/or fragment binding; zero means both.
type gpuBindingSlot struct {
	Group   uint32
	Binding uint32
	Kind    shaderir.BindingKind
	Slot    uint32
	Stage   driver.GPUShaderStageFlags
}

type gpuBindOpKind uint8

const (
	gpuBindVertexBuffer gpuBindOpKind = iota
	gpuBindFragmentBuffer
	gpuBindVertexBufferOffset
	gpuBindFragmentBufferOffset
	gpuBindVertexTexture
	gpuBindFragmentTexture
	gpuBindVertexSampler
	gpuBindFragmentSampler
)

type gpuBindOp struct {
	kind   gpuBindOpKind
	obj    objc.ID
	offset uint
	slot   uint
}

type gpuBindGroupLayout struct {
	desc *driver.GPUBindGroupLayoutDesc
	// dynamicBindings holds the layout's binding numbers with HasDynamicOffset,
	// sorted ascending once when the layout is created.
	dynamicBindings []uint32
}

func newBindGroupLayout(desc *driver.GPUBindGroupLayoutDesc) *gpuBindGroupLayout {
	if desc == nil {
		return nil
	}
	var dynamic []uint32
	for _, e := range desc.Entries {
		if e.HasDynamicOffset {
			dynamic = append(dynamic, e.Binding)
		}
	}
	slices.Sort(dynamic)
	return &gpuBindGroupLayout{desc: desc, dynamicBindings: dynamic}
}

type gpuBindGroupEntry struct {
	entry        driver.GPUBindGroupEntry
	dynamicIndex int // index into SetBindGroup.DynamicOffsets, or -1
	visibility   driver.GPUShaderStageFlags
}

type gpuBindGroup struct {
	desc    *driver.GPUBindGroupDesc
	entries []gpuBindGroupEntry
}

func (r *gpuRender) newBindGroup(desc *driver.GPUBindGroupDesc) *gpuBindGroup {
	if desc == nil {
		return nil
	}
	layout := r.layouts[desc.Layout]
	entries := make([]gpuBindGroupEntry, len(desc.Entries))
	for i, e := range desc.Entries {
		dynIdx := -1
		vis := driver.GPUStageVertex | driver.GPUStageFragment
		if layout != nil {
			if idx, ok := slices.BinarySearch(layout.dynamicBindings, e.Binding); ok {
				dynIdx = idx
			}
			for _, le := range layout.desc.Entries {
				if le.Binding == e.Binding {
					if le.Visibility != 0 {
						vis = le.Visibility
					}
					break
				}
			}
		}
		entries[i] = gpuBindGroupEntry{entry: e, dynamicIndex: dynIdx, visibility: vis}
	}
	return &gpuBindGroup{desc: desc, entries: entries}
}

type gpuBufferSizeTable struct {
	slot     uint32
	bindings []gpuBindingSlot
}

type gpuPipeline struct {
	device              objc.ID
	desc                *driver.GPUPipelineDesc
	vertex, fragment    objc.ID // MTLFunctions
	slots               []gpuBindingSlot
	groupSlots          [maxFastBindGroups][]gpuBindingSlot
	extraSlots          []gpuBindingSlot
	vertexBufferSizes   gpuBufferSizeTable
	fragmentBufferSizes gpuBufferSizeTable
	depthState          objc.ID
	// states are the pipeline's Metal states by the depth attachment's pixel format, which Metal fixes in each.
	states map[uint]objc.ID
}

func (p *gpuPipeline) indexSlots() {
	for i := range p.groupSlots {
		p.groupSlots[i] = nil
	}
	p.extraSlots = nil
	for _, s := range p.slots {
		if s.Group < maxFastBindGroups {
			p.groupSlots[s.Group] = append(p.groupSlots[s.Group], s)
		} else {
			p.extraSlots = append(p.extraSlots, s)
		}
	}
}

func (p *gpuPipeline) slotsFor(group uint32) []gpuBindingSlot {
	if group < maxFastBindGroups {
		return p.groupSlots[group]
	}
	return p.extraSlots
}

func (p *gpuPipeline) release() {
	p.vertex.Send(selRelease)
	p.fragment.Send(selRelease)
	p.depthState.Send(selRelease)
	for _, s := range p.states {
		s.Send(selRelease)
	}
}

// NewGPULayer makes a GPU view's layer on the main thread, or returns nil where the machine has no Metal device. emit reports the view's events from any goroutine.
func NewGPULayer(cfg driver.GPUViewConfig, emit func(*driver.GPUEvent)) *GPULayer {
	dev, devGen := retainMetalDevice()
	if dev == 0 {
		return nil
	}
	queue := dev.Send(sel("newCommandQueue"))
	if queue == 0 {
		dev.Send(selRelease)
		return nil
	}
	format, colorSpace, cgSpace, edr := resolveAppleGPUSurface(cfg)
	if cfg.SampleCount != 4 {
		cfg.SampleCount = 1
	}
	layer := objc.ID(Class("CAMetalLayer")).Send(selNew)
	layer.Send(sel("setDevice:"), dev)
	layer.Send(sel("setPixelFormat:"), gpuPixelFormat(format))
	// A presenting frame copies the surface into the drawable.
	layer.Send(sel("setFramebufferOnly:"), false)
	layer.Send(sel("setOpaque:"), false)
	layer.Send(sel("setColorspace:"), cgSpace)
	if edr && objc.Send[bool](layer, sel("respondsToSelector:"), sel("setWantsExtendedDynamicRangeContent:")) {
		layer.Send(sel("setWantsExtendedDynamicRangeContent:"), true)
	}
	r := newGPURender(dev, devGen, layer, queue, cfg, format, colorSpace, emit)
	go r.loop()
	return &GPULayer{Layer: layer, render: r}
}

// newGPURender makes the render of a device drawing on queue, which it owns (along with the retained dev), and presenting to layer, or to nothing when layer is 0.
func newGPURender(dev objc.ID, devGen uint64, layer, queue objc.ID, cfg driver.GPUViewConfig, format driver.GPUTextureFormat, colorSpace driver.GPUColorSpace, emit func(*driver.GPUEvent)) *gpuRender {
	cs := metalTimestampCounterSetFor(dev, devGen)
	var calCPU, calGPU uint64
	if cs != 0 {
		calCPU, calGPU = sampleMetalTimestampsFor(dev)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &gpuRender{
		layer: layer, queue: queue, device: dev, deviceGen: devGen,
		cfg: cfg, format: format, colorSpace: colorSpace, emit: emit,
		wake: make(chan struct{}, 1), done: make(chan struct{}),
		sourceCtx: ctx, sourceCancel: cancel,
		buffers: map[driver.GPUID]objc.ID{}, bufferSizes: map[driver.GPUID]uint64{}, textures: map[driver.GPUID]*gpuTexture{}, samplers: map[driver.GPUID]objc.ID{},
		layouts: map[driver.GPUID]*gpuBindGroupLayout{}, groups: map[driver.GPUID]*gpuBindGroup{},
		pipelines:           map[driver.GPUID]*gpuPipeline{},
		timestampCounterSet: cs, calCPU: calCPU, calGPU: calGPU,
	}
	r.generation.Store(gpuGenerations.Add(1))
	registerGPURender(r)
	return r
}

func registerGPURender(r *gpuRender) {
	gpuRendersMu.Lock()
	gpuRenders[r] = struct{}{}
	gpuRendersMu.Unlock()
}

func unregisterGPURender(r *gpuRender) {
	gpuRendersMu.Lock()
	delete(gpuRenders, r)
	gpuRendersMu.Unlock()
}

func resolveAppleGPUSurface(cfg driver.GPUViewConfig) (driver.GPUTextureFormat, driver.GPUColorSpace, uintptr, bool) {
	if cfg.ColorSpace != driver.GPUColorSpaceSRGB {
		ensureHDRColorSpaces()
	}
	switch cfg.ColorSpace {
	case driver.GPUColorSpaceExtendedLinearSRGB:
		if cgExtendedLinearSRGB != 0 {
			return driver.GPUFormatRGBA16Float, driver.GPUColorSpaceExtendedLinearSRGB, cgExtendedLinearSRGB, true
		}
	case driver.GPUColorSpaceHDR10PQ:
		if cgITUR2100PQ != 0 {
			format := driver.GPUFormatRGB10A2Unorm
			if cfg.ColorFormat == driver.GPUFormatRGBA16Float {
				format = driver.GPUFormatRGBA16Float
			}
			return format, driver.GPUColorSpaceHDR10PQ, cgITUR2100PQ, true
		}
	case driver.GPUColorSpaceHDR10HLG:
		if cgITUR2100HLG != 0 {
			format := driver.GPUFormatRGB10A2Unorm
			if cfg.ColorFormat == driver.GPUFormatRGBA16Float {
				format = driver.GPUFormatRGBA16Float
			}
			return format, driver.GPUColorSpaceHDR10HLG, cgITUR2100HLG, true
		}
	case driver.GPUColorSpaceDisplayP3:
		if cgDisplayP3 != 0 {
			format := driver.GPUFormatBGRA8Unorm
			if cfg.ColorFormat == driver.GPUFormatRGBA16Float || cfg.ColorFormat == driver.GPUFormatRGB10A2Unorm {
				format = cfg.ColorFormat
			}
			return format, driver.GPUColorSpaceDisplayP3, cgDisplayP3, false
		}
	}
	format := driver.GPUFormatBGRA8Unorm
	if cfg.ColorFormat == driver.GPUFormatRGBA16Float || cfg.ColorFormat == driver.GPUFormatRGB10A2Unorm {
		format = cfg.ColorFormat
	}
	return format, driver.GPUColorSpaceSRGB, srgb, false
}

// Resize sizes the layer's drawable for w by h points at scale, on the main thread. The first nonzero size makes the view's device ready; later ones report a resize.
func (l *GPULayer) Resize(w, h, scale float64) {
	l.Layer.Send(sel("setContentsScale:"), scale)
	width, height := int(math.Round(w*scale)), int(math.Round(h*scale))
	if width <= 0 || height <= 0 || l.ready && width == l.width && height == l.height {
		return
	}
	l.width, l.height = width, height
	l.Layer.Send(sel("setDrawableSize:"), CGSize{Width: float64(width), Height: float64(height)})
	r := l.render
	r.mu.Lock()
	r.width, r.height = width, height
	r.mu.Unlock()
	ev := &driver.GPUEvent{Kind: driver.GPUEventResize, Generation: r.generation.Load(), Width: width, Height: height}
	if !l.ready {
		l.ready = true
		ev = r.readyEvent(width, height)
	}
	r.emit(ev)
}

// metalCompressionFeaturesFor queries dev's block-compressed texture support.
func metalCompressionFeaturesFor(dev objc.ID) (bc, etc2, astc bool) {
	if dev == 0 {
		return false, false, false
	}
	if objc.Send[bool](dev, sel("respondsToSelector:"), sel("supportsBCTextureCompression")) {
		bc = objc.Send[bool](dev, sel("supportsBCTextureCompression"))
	} else if objc.Send[bool](dev, sel("respondsToSelector:"), sel("supportsFamily:")) {
		bc = objc.Send[bool](dev, sel("supportsFamily:"), int(mtlGPUFamilyMac2))
	}
	if objc.Send[bool](dev, sel("respondsToSelector:"), sel("supportsFamily:")) {
		// MTLGPUFamilyApple2 (1002) and later guarantee ETC2 and ASTC LDR support (iOS, tvOS, Apple Silicon).
		apple2 := objc.Send[bool](dev, sel("supportsFamily:"), int(mtlGPUFamilyApple2))
		etc2 = apple2
		astc = apple2
	}
	return bc, etc2, astc
}

// appleSupportsCompressedFormat reports whether the system Metal device can sample f natively.
func appleSupportsCompressedFormat(f driver.GPUTextureFormat) bool {
	if !f.IsCompressed() {
		return false
	}
	dev, _ := retainMetalDevice()
	if dev == 0 {
		return false
	}
	defer dev.Send(selRelease)
	bc, etc2, astc := metalCompressionFeaturesFor(dev)
	return (driver.GPUFeatures{
		TextureCompressionBC:   bc,
		TextureCompressionETC2: etc2,
		TextureCompressionASTC: astc,
	}).SupportsCompressedFormat(f)
}

// readyEvent is the device's GPUEventDeviceReady for a surface of width by height pixels.
func (r *gpuRender) readyEvent(width, height int) *driver.GPUEvent {
	r.mu.Lock()
	dev := r.device
	if dev != 0 {
		dev.Send(selRetain)
	}
	hasTimestamps := r.timestampCounterSet != 0
	gen := r.generation.Load()
	r.mu.Unlock()
	if dev != 0 {
		defer dev.Send(selRelease)
	}
	ev := &driver.GPUEvent{Kind: driver.GPUEventDeviceReady, Generation: gen, Width: width, Height: height, SurfaceFormat: r.format, SurfaceColorSpace: r.colorSpace}
	ev.Limits = driver.DefaultGPULimits()
	ev.Limits.MaxTextureDimension2D = 8192
	ev.Limits.MaxTextureDimension3D = 2048
	bc, etc2, astc := metalCompressionFeaturesFor(dev)
	ev.Features = driver.GPUFeatures{
		StorageBuffers:         true,
		MSAA4x:                 true,
		Depth32Float:           true,
		Anisotropy:             true,
		TimestampQueries:       hasTimestamps,
		Texture3D:              true,
		ImportIOSurface:        true,
		TextureCompressionBC:   bc,
		TextureCompressionETC2: etc2,
		TextureCompressionASTC: astc,
	}
	ev.Adapter = metalAdapterFor(dev)
	ev.Adapter.API = driver.GPUAPIMetal
	return ev
}

func metalAdapterFor(dev objc.ID) driver.GPUAdapterInfo {
	if dev == 0 {
		return driver.GPUAdapterInfo{}
	}
	name := GoString(dev.Send(sel("name")))
	arch := ""
	selArch := sel("architecture")
	if MsgBool(dev, sel("respondsToSelector:"), uintptr(selArch)) {
		if a := dev.Send(selArch); a != 0 {
			arch = GoString(a.Send(sel("name")))
		}
	}
	return metalAdapterInfo(name, arch)
}

func metalAdapterInfo(name, arch string) driver.GPUAdapterInfo {
	vendor := ""
	lower := strings.ToLower(name)
	switch {
	case strings.HasPrefix(lower, "apple"):
		vendor = "Apple"
	case strings.HasPrefix(lower, "amd"):
		vendor = "AMD"
	case strings.HasPrefix(lower, "intel"):
		vendor = "Intel"
	case strings.HasPrefix(lower, "nvidia"):
		vendor = "NVIDIA"
	}
	return driver.GPUAdapterInfo{
		Vendor:       vendor,
		Architecture: arch,
		Description:  name,
	}
}

// Submit queues frame for the render goroutine, from any goroutine. A frame recorded for another device is dropped.
func (l *GPULayer) Submit(frame driver.GPUFrame) {
	if l == nil || l.render == nil {
		completeFrame(frame)
		return
	}
	l.render.submit(frame)
}

func (r *gpuRender) submit(frame driver.GPUFrame) {
	if r == nil {
		completeFrame(frame)
		return
	}
	if frame.Generation != 0 && frame.Generation != r.generation.Load() {
		completeFrame(frame)
		return
	}
	if !r.enqueue(gpuWork{frame: frame}) {
		completeFrame(frame)
	}
}

// enqueue hands w to the render goroutine, reporting false once the render has closed.
func (r *gpuRender) enqueue(w gpuWork) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.pending = append(r.pending, w)
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return true
}

// Release detaches the layer, on the main thread; its render goroutine then lets every Metal resource go.
func (l *GPULayer) Release() {
	l.Layer.Send(sel("removeFromSuperlayer"))
	l.render.close()
}

// close stops the render goroutine, which then lets every Metal resource go; frames not run yet are dropped as done.
func (r *gpuRender) close() {
	unregisterGPURender(r)
	r.mu.Lock()
	var dropped []gpuWork
	if !r.closed {
		r.closed = true
		if r.sourceCancel != nil {
			r.sourceCancel()
		}
		dropped, r.pending = r.pending, nil
		close(r.wake)
	}
	r.mu.Unlock()
	for _, w := range dropped {
		if w.done != nil {
			close(w.done)
		} else if w.fn != nil {
			w.fn(false)
		} else {
			completeFrame(w.frame)
		}
	}
}

// completeFrame tells the frame's sender it is done with it, so a FrameFence waiting on it never outlives the frame (gpu.Device.BeginFrame).
func completeFrame(frame driver.GPUFrame) {
	if frame.OnComplete != nil {
		frame.OnComplete()
	}
}

func (r *gpuRender) fail(code driver.GPUErrorCode, format string, args ...any) {
	if r.emit == nil {
		return
	}
	r.emit(&driver.GPUEvent{Kind: driver.GPUEventError, Generation: r.generation.Load(), ErrorCode: code, Message: fmt.Sprintf(format, args...)})
}

// notifyMetalDeviceLost fans out Metal device loss for failedDevGen to every live gpuRender,
// and rotates the shared device immediately when no live render exists.
func notifyMetalDeviceLost(failedDevGen uint64, reason driver.GPUDeviceLostReason, msg string) {
	gpuRendersMu.Lock()
	renders := make([]*gpuRender, 0, len(gpuRenders))
	for r := range gpuRenders {
		renders = append(renders, r)
	}
	gpuRendersMu.Unlock()
	if len(renders) == 0 {
		dev, _ := acquireOrRecreateMetalDevice(failedDevGen)
		if dev != 0 {
			dev.Send(selRelease)
		}
		return
	}
	for _, r := range renders {
		r.notifyDeviceLost(failedDevGen, reason, msg)
	}
}

// notifyDeviceLost marks r for device-loss teardown and recovery on its render goroutine,
// draining any queued stale frames immediately so their OnComplete fences never stall.
func (r *gpuRender) notifyDeviceLost(failedDevGen uint64, reason driver.GPUDeviceLostReason, msg string) {
	if r == nil {
		return
	}
	var dropped []gpuWork
	r.mu.Lock()
	if r.closed || (failedDevGen != 0 && r.deviceGen > failedDevGen) {
		r.mu.Unlock()
		return
	}
	if !r.lossPending || failedDevGen > r.lossDevGen {
		r.lossPending = true
		r.lossDevGen = failedDevGen
		r.lossReason = reason
		r.lossMsg = msg
	}
	// Drain queued frames and async upload callbacks while keeping barrier waiters intact.
	if len(r.pending) > 0 {
		kept := r.pending[:0]
		for _, w := range r.pending {
			if w.done != nil {
				kept = append(kept, w)
			} else {
				dropped = append(dropped, w)
			}
		}
		r.pending = kept
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	r.mu.Unlock()
	for _, w := range dropped {
		if w.fn != nil {
			w.fn(false)
		} else {
			completeFrame(w.frame)
		}
	}
}

func (r *gpuRender) takePendingLoss() (bool, uint64, driver.GPUDeviceLostReason, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.lossPending || r.closed {
		return false, 0, 0, ""
	}
	r.lossPending = false
	return true, r.lossDevGen, r.lossReason, r.lossMsg
}

func (r *gpuRender) isClosed() bool {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	return closed
}

// releaseResources releases all Metal objects owned by r. When closing is true,
// staging and sample pools are closed permanently; during device-loss recovery
// they are drained and kept open for the recreated device.
func (r *gpuRender) releaseResources(closing bool) {
	if closing {
		r.closeSamplePool()
		r.closeStagingPool()
	} else {
		r.drainSamplePool()
		r.drainStagingPool()
	}
	for _, b := range r.buffers {
		b.Send(selRelease)
	}
	for _, t := range r.textures {
		t.object.Send(selRelease)
	}
	for _, s := range r.samplers {
		s.Send(selRelease)
	}
	for _, p := range r.pipelines {
		p.release()
	}
	clear(r.buffers)
	clear(r.bufferSizes)
	clear(r.textures)
	clear(r.samplers)
	clear(r.layouts)
	clear(r.groups)
	clear(r.pipelines)
	for _, t := range []*gpuTexture{r.surface, r.msaa, r.depth} {
		if t != nil {
			t.object.Send(selRelease)
		}
	}
	r.surface, r.msaa, r.depth = nil, nil, nil
	r.freshColor, r.freshDepth = true, true
	if r.queue != 0 {
		r.queue.Send(selRelease)
		r.queue = 0
	}
	r.mu.Lock()
	oldDev := r.device
	oldCS := r.timestampCounterSet
	r.device = 0
	r.timestampCounterSet = 0
	r.calCPU, r.calGPU = 0, 0
	r.mu.Unlock()
	if oldCS != 0 {
		oldCS.Send(selRelease)
	}
	if oldDev != 0 {
		oldDev.Send(selRelease)
	}
}

// recoverDevice runs on r's render goroutine to tear down stale Metal resources,
// emit GPUEventDeviceLost, recreate the shared device / queue / layer binding,
// bump the view's generation, and emit GPUEventDeviceReady.
func (r *gpuRender) recoverDevice(failedDevGen uint64, reason driver.GPUDeviceLostReason, msg string) {
	r.mu.Lock()
	if r.closed || (failedDevGen != 0 && r.deviceGen > failedDevGen) {
		r.mu.Unlock()
		return
	}
	oldCancel := r.sourceCancel
	r.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
	}
	r.sourceWG.Wait()
	if r.last != 0 {
		r.last.Send(sel("waitUntilCompleted"))
		r.last.Send(selRelease)
		r.last = 0
	}
	r.inflight.Wait()

	// Drain any frames queued while waiting for in-flight work to finish.
	var dropped []gpuWork
	r.mu.Lock()
	if len(r.pending) > 0 {
		kept := r.pending[:0]
		for _, w := range r.pending {
			if w.done != nil {
				kept = append(kept, w)
			} else {
				dropped = append(dropped, w)
			}
		}
		r.pending = kept
	}
	r.mu.Unlock()
	for _, w := range dropped {
		if w.fn != nil {
			w.fn(false)
		} else {
			completeFrame(w.frame)
		}
	}

	lostGen := r.generation.Load()
	r.releaseResources(false)

	if r.isClosed() {
		return
	}
	if r.emit != nil {
		r.emit(&driver.GPUEvent{
			Kind:       driver.GPUEventDeviceLost,
			Generation: lostGen,
			LostReason: reason,
			Message:    msg,
		})
	}
	if r.isClosed() {
		return
	}

	newDev, newDevGen := acquireOrRecreateMetalDevice(failedDevGen)
	if newDev == 0 {
		r.mu.Lock()
		r.deviceGen = newDevGen
		r.mu.Unlock()
		return
	}
	newQueue := newDev.Send(sel("newCommandQueue"))
	if newQueue == 0 {
		newDev.Send(selRelease)
		r.mu.Lock()
		r.deviceGen = newDevGen
		r.mu.Unlock()
		return
	}
	if r.layer != 0 {
		WithoutAnimation(func() {
			r.layer.Send(sel("setDevice:"), newDev)
		})
	}
	cs := metalTimestampCounterSetFor(newDev, newDevGen)
	var calCPU, calGPU uint64
	if cs != 0 {
		calCPU, calGPU = sampleMetalTimestampsFor(newDev)
	}
	newCtx, newCancel := context.WithCancel(context.Background())
	newGen := gpuGenerations.Add(1)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		newCancel()
		if cs != 0 {
			cs.Send(selRelease)
		}
		newQueue.Send(selRelease)
		newDev.Send(selRelease)
		return
	}
	r.device = newDev
	r.deviceGen = newDevGen
	r.queue = newQueue
	r.timestampCounterSet = cs
	r.calCPU, r.calGPU = calCPU, calGPU
	r.sourceCtx, r.sourceCancel = newCtx, newCancel
	r.generation.Store(newGen)
	width, height := r.width, r.height
	r.mu.Unlock()

	if width > 0 && height > 0 && r.emit != nil {
		r.emit(r.readyEvent(width, height))
	}
}

func (r *gpuRender) loop() {
	defer func() {
		unregisterGPURender(r)
		close(r.done)
	}()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for range r.wake {
		if ok, failedDevGen, reason, msg := r.takePendingLoss(); ok {
			pool := poolPush()
			r.recoverDevice(failedDevGen, reason, msg)
			poolPop(pool)
		}
		r.mu.Lock()
		work := r.pending
		r.pending = nil
		r.mu.Unlock()
		for i, w := range work {
			r.mu.Lock()
			closed := r.closed
			r.mu.Unlock()
			if closed {
				// close found these frames taken already, so they are released here.
				for _, rest := range work[i:] {
					if rest.done != nil {
						close(rest.done)
					} else if rest.fn != nil {
						rest.fn(false)
					} else {
						completeFrame(rest.frame)
					}
				}
				break
			}
			if ok, failedDevGen, reason, msg := r.takePendingLoss(); ok {
				// Complete stale frames in this batch before tearing down, then unblock barriers after recovery.
				var barriers []chan struct{}
				for _, rest := range work[i:] {
					if rest.done != nil {
						barriers = append(barriers, rest.done)
					} else if rest.fn != nil {
						rest.fn(false)
					} else {
						completeFrame(rest.frame)
					}
				}
				pool := poolPush()
				r.recoverDevice(failedDevGen, reason, msg)
				poolPop(pool)
				for _, ch := range barriers {
					close(ch)
				}
				break
			}
			if w.done != nil {
				r.inflight.Wait()
				close(w.done)
				continue
			}
			pool := poolPush()
			if w.fn != nil {
				w.fn(true)
			} else {
				r.run(w.frame)
			}
			poolPop(pool)
		}
	}
	pool := poolPush()
	defer poolPop(pool)
	r.sourceWG.Wait()
	if r.last != 0 {
		r.last.Send(sel("waitUntilCompleted"))
		r.last.Send(selRelease)
		r.last = 0
	}
	r.inflight.Wait()
	r.releaseResources(true)
	if r.layer != 0 {
		r.layer.Send(selRelease)
		r.layer = 0
	}
}

// Metal's enumerations, as MTLPixelFormat, MTLTextureType and the others name them.
const (
	mtlPixelFormatRGBA8UnormSRGB      = 71
	mtlPixelFormatBGRA8UnormSRGB      = 81
	mtlPixelFormatRGB10A2Unorm        = 90
	mtlPixelFormatRG8Unorm            = 30
	mtlPixelFormatR8Unorm             = 10
	mtlPixelFormatRGBA16Float         = 115
	mtlPixelFormatBC1RGBA             = 130
	mtlPixelFormatBC1RGBASRGB         = 131
	mtlPixelFormatBC3RGBA             = 134
	mtlPixelFormatBC3RGBASRGB         = 135
	mtlPixelFormatBC7RGBAUnorm        = 152
	mtlPixelFormatBC7RGBAUnormSRGB    = 153
	mtlPixelFormatEACRGBA8            = 178
	mtlPixelFormatEACRGBA8SRGB        = 179
	mtlPixelFormatETC2RGB8            = 180
	mtlPixelFormatETC2RGB8SRGB        = 181
	mtlPixelFormatASTC4x4SRGB         = 186
	mtlPixelFormatASTC4x4LDR          = 204
	mtlPixelFormatDepth32Float        = 252
	mtlPixelFormatDepth32FloatStencil = 260

	mtlGPUFamilyApple2 = 1002
	mtlGPUFamilyMac2   = 2002

	mtlTextureType2D            = 2
	mtlTextureType2DArray       = 3
	mtlTextureType2DMultisample = 4
	mtlTextureTypeCube          = 5
	mtlTextureType3D            = 7

	mtlTextureUsageShaderRead   = 1
	mtlTextureUsageRenderTarget = 4
	mtlStorageModePrivate       = 2

	mtlLoadActionLoad                  = 1
	mtlStoreActionDontCare             = 0
	mtlStoreActionMultisampleResolve   = 2
	mtlStoreActionStoreAndResolve      = 3
	mtlCommandBufferStatusCompleted    = 4
	mtlCommandBufferStatusError        = 5
	mtlCommandBufferErrorTimeout       = 2
	mtlCommandBufferErrorBlacklisted   = 4
	mtlCommandBufferErrorOutOfMemory   = 8
	mtlCommandBufferErrorDeviceRemoved = 11
	mtlVertexStepFunctionPerVertex     = 1
	mtlVertexStepFunctionPerInstance   = 2
	mtlSamplerMipFilterNearest         = 1 // MTLSamplerMipFilter has NotMipmapped first
	mtlReadbackAlignment               = 256
)

func gpuPixelFormat(f driver.GPUTextureFormat) uint {
	switch f {
	case driver.GPUFormatRGBA8Unorm:
		return mtlPixelFormatRGBA8Unorm
	case driver.GPUFormatRGBA8UnormSRGB:
		return mtlPixelFormatRGBA8UnormSRGB
	case driver.GPUFormatBGRA8Unorm:
		return mtlPixelFormatBGRA8Unorm
	case driver.GPUFormatBGRA8UnormSRGB:
		return mtlPixelFormatBGRA8UnormSRGB
	case driver.GPUFormatRG8Unorm:
		return mtlPixelFormatRG8Unorm
	case driver.GPUFormatR8Unorm:
		return mtlPixelFormatR8Unorm
	case driver.GPUFormatR16Unorm:
		return mtlPixelFormatR16Unorm
	case driver.GPUFormatRG16Unorm:
		return mtlPixelFormatRG16Unorm
	case driver.GPUFormatRGBA16Float:
		return mtlPixelFormatRGBA16Float
	case driver.GPUFormatRGB10A2Unorm:
		return mtlPixelFormatRGB10A2Unorm
	case driver.GPUFormatBC1RGBAUnorm:
		return mtlPixelFormatBC1RGBA
	case driver.GPUFormatBC1RGBAUnormSRGB:
		return mtlPixelFormatBC1RGBASRGB
	case driver.GPUFormatBC3RGBAUnorm:
		return mtlPixelFormatBC3RGBA
	case driver.GPUFormatBC3RGBAUnormSRGB:
		return mtlPixelFormatBC3RGBASRGB
	case driver.GPUFormatBC7RGBAUnorm:
		return mtlPixelFormatBC7RGBAUnorm
	case driver.GPUFormatBC7RGBAUnormSRGB:
		return mtlPixelFormatBC7RGBAUnormSRGB
	case driver.GPUFormatETC2RGB8Unorm:
		return mtlPixelFormatETC2RGB8
	case driver.GPUFormatETC2RGB8UnormSRGB:
		return mtlPixelFormatETC2RGB8SRGB
	case driver.GPUFormatETC2RGBA8Unorm:
		return mtlPixelFormatEACRGBA8
	case driver.GPUFormatETC2RGBA8UnormSRGB:
		return mtlPixelFormatEACRGBA8SRGB
	case driver.GPUFormatASTC4x4Unorm:
		return mtlPixelFormatASTC4x4LDR
	case driver.GPUFormatASTC4x4UnormSRGB:
		return mtlPixelFormatASTC4x4SRGB
	case driver.GPUFormatDepth24Plus, driver.GPUFormatDepth32Float:
		// Apple GPUs have no 24-bit depth; WebGPU lets Depth24Plus be wider.
		return mtlPixelFormatDepth32Float
	case driver.GPUFormatDepth24PlusStencil8:
		return mtlPixelFormatDepth32FloatStencil
	default:
		return 0
	}
}

// gpuCompare maps a comparison onto MTLCompareFunction, which lacks driver's leading Undefined.
func gpuCompare(c driver.GPUCompareFunc, undefined uint) uint {
	if c == driver.GPUCompareUndefined {
		return undefined
	}
	return uint(c) - 1
}

func gpuNewTexture(dev objc.ID, desc driver.GPUTextureDesc) objc.ID {
	if dev == 0 {
		return 0
	}
	d := objc.ID(Class("MTLTextureDescriptor")).Send(selNew)
	defer d.Send(selRelease)
	kind, layers := uint(mtlTextureType2D), uint(1)
	switch {
	case desc.SampleCount > 1:
		kind = mtlTextureType2DMultisample
		d.Send(sel("setSampleCount:"), uint(desc.SampleCount))
	case desc.Dimension == driver.GPUDimCube:
		kind = mtlTextureTypeCube
	case desc.Dimension == driver.GPUDim2DArray:
		kind, layers = mtlTextureType2DArray, uint(max(desc.Layers, 1))
	case desc.Dimension == driver.GPUDim3D:
		kind = mtlTextureType3D
		d.Send(sel("setDepth:"), uint(max(desc.Depth, 1)))
	}
	d.Send(sel("setTextureType:"), kind)
	d.Send(sel("setPixelFormat:"), gpuPixelFormat(desc.Format))
	d.Send(sel("setWidth:"), uint(desc.Width))
	d.Send(sel("setHeight:"), uint(desc.Height))
	d.Send(sel("setArrayLength:"), layers)
	if desc.SampleCount <= 1 {
		d.Send(sel("setMipmapLevelCount:"), uint(max(desc.MipLevels, 1)))
	}
	var usage uint
	if desc.Usage&driver.GPUTextureSampled != 0 || desc.Usage&driver.GPUTextureRenderAttachment == 0 {
		usage |= mtlTextureUsageShaderRead
	}
	if desc.Usage&driver.GPUTextureRenderAttachment != 0 {
		usage |= mtlTextureUsageRenderTarget
	}
	d.Send(sel("setUsage:"), usage)
	// Uploads and readbacks blit through buffers, so no texture needs the CPU.
	d.Send(sel("setStorageMode:"), uint(mtlStorageModePrivate))
	return dev.Send(sel("newTextureWithDescriptor:"), d)
}

func gpuNewSampler(dev objc.ID, s *driver.GPUSamplerDesc) objc.ID {
	if dev == 0 {
		return 0
	}
	d := objc.ID(Class("MTLSamplerDescriptor")).Send(selNew)
	defer d.Send(selRelease)
	d.Send(sel("setMinFilter:"), uint(s.MinFilter))
	d.Send(sel("setMagFilter:"), uint(s.MagFilter))
	d.Send(sel("setMipFilter:"), uint(s.MipmapFilter)+mtlSamplerMipFilterNearest)
	address := [...]uint{0, 2, 3} // ClampToEdge, Repeat, MirrorRepeat
	if int(s.AddressU) < len(address) && int(s.AddressV) < len(address) && int(s.AddressW) < len(address) {
		d.Send(sel("setSAddressMode:"), address[s.AddressU])
		d.Send(sel("setTAddressMode:"), address[s.AddressV])
		d.Send(sel("setRAddressMode:"), address[s.AddressW])
	}
	if s.Compare != driver.GPUCompareUndefined {
		d.Send(sel("setCompareFunction:"), gpuCompare(s.Compare, 0))
	}
	if s.MaxAnisotropy > 1 {
		d.Send(sel("setMaxAnisotropy:"), uint(min(s.MaxAnisotropy, 16)))
	}
	return dev.Send(sel("newSamplerStateWithDescriptor:"), d)
}

type compiledMetalPipeline struct {
	vertexSource        string
	vertexEntry         string
	fragmentSource      string
	fragmentEntry       string
	sharedSource        bool
	slots               []gpuBindingSlot
	vertexBufferSizes   gpuBufferSizeTable
	fragmentBufferSizes gpuBufferSizeTable
}

func artifactBufferSizesToGPU(slot uint32, in []driver.GPUPipelineBindingSlot, stage driver.GPUShaderStageFlags) gpuBufferSizeTable {
	if len(in) == 0 {
		return gpuBufferSizeTable{}
	}
	bindings := make([]gpuBindingSlot, len(in))
	for i, s := range in {
		bindings[i] = gpuBindingSlot{
			Group:   s.Group,
			Binding: s.Binding,
			Kind:    shaderir.BindingKind(s.Kind),
			Slot:    s.Slot,
			Stage:   stage,
		}
	}
	return gpuBufferSizeTable{slot: slot, bindings: bindings}
}

func mslBufferSizesToGPU(slot uint32, in []msl.BindingSlot, stage driver.GPUShaderStageFlags) gpuBufferSizeTable {
	if len(in) == 0 {
		return gpuBufferSizeTable{}
	}
	bindings := make([]gpuBindingSlot, len(in))
	for i, s := range in {
		bindings[i] = gpuBindingSlot{
			Group:   s.Group,
			Binding: s.Binding,
			Kind:    s.Kind,
			Slot:    s.Slot,
			Stage:   stage,
		}
	}
	return gpuBufferSizeTable{slot: slot, bindings: bindings}
}

// mslCompilePipeline wraps msl.CompilePipeline so unit tests can count IR translations and assert zero calls on warm CachedArtifacts hits.
var mslCompilePipeline = msl.CompilePipeline

// compiledMetalFromArtifacts reconstructs a compiledMetalPipeline directly from p.CachedArtifacts without invoking msl.CompilePipeline.
func compiledMetalFromArtifacts(p *driver.GPUPipelineDesc) (compiledMetalPipeline, bool) {
	if p == nil || p.CachedArtifacts == nil {
		return compiledMetalPipeline{}, false
	}
	art := p.CachedArtifacts
	if art.MSLSource == "" || art.MSLVertexEntry == "" {
		return compiledMetalPipeline{}, false
	}
	wantFrag := p.Fragment.IR != nil || (p.Vertex.IR == nil && (art.MSLFragmentEntry != "" || art.MSLFragmentSource != ""))
	if wantFrag && art.MSLFragmentEntry == "" {
		return compiledMetalPipeline{}, false
	}
	if strings.Contains(art.MSLSource, "__nsgo_buffer_sizes") && len(art.MSLBufferSizeBindings) == 0 {
		return compiledMetalPipeline{}, false
	}
	if art.MSLFragmentSource == "" {
		if p.Vertex.IR != nil && p.Fragment.IR != nil && p.Vertex.IR != p.Fragment.IR {
			return compiledMetalPipeline{}, false
		}
		stage := driver.GPUStageVertex
		if wantFrag {
			stage = driver.GPUStageVertex | driver.GPUStageFragment
		}
		slots := make([]gpuBindingSlot, len(art.MSLSlots))
		for i, s := range art.MSLSlots {
			slots[i] = gpuBindingSlot{
				Group:   s.Group,
				Binding: s.Binding,
				Kind:    shaderir.BindingKind(s.Kind),
				Slot:    s.Slot,
				Stage:   stage,
			}
		}
		sizes := artifactBufferSizesToGPU(art.MSLBufferSizesSlot, art.MSLBufferSizeBindings, stage)
		out := compiledMetalPipeline{
			vertexSource:      art.MSLSource,
			vertexEntry:       art.MSLVertexEntry,
			sharedSource:      true,
			slots:             slots,
			vertexBufferSizes: sizes,
		}
		if wantFrag {
			out.fragmentEntry = art.MSLFragmentEntry
			out.fragmentBufferSizes = sizes
		}
		return out, true
	}
	if strings.Contains(art.MSLFragmentSource, "__nsgo_buffer_sizes") && len(art.MSLFragmentBufferSizeBindings) == 0 {
		return compiledMetalPipeline{}, false
	}
	slots := make([]gpuBindingSlot, 0, len(art.MSLSlots)+len(art.MSLFragmentSlots))
	for _, s := range art.MSLSlots {
		slots = append(slots, gpuBindingSlot{
			Group:   s.Group,
			Binding: s.Binding,
			Kind:    shaderir.BindingKind(s.Kind),
			Slot:    s.Slot,
			Stage:   driver.GPUStageVertex,
		})
	}
	for _, s := range art.MSLFragmentSlots {
		slots = append(slots, gpuBindingSlot{
			Group:   s.Group,
			Binding: s.Binding,
			Kind:    shaderir.BindingKind(s.Kind),
			Slot:    s.Slot,
			Stage:   driver.GPUStageFragment,
		})
	}
	return compiledMetalPipeline{
		vertexSource:        art.MSLSource,
		vertexEntry:         art.MSLVertexEntry,
		fragmentSource:      art.MSLFragmentSource,
		fragmentEntry:       art.MSLFragmentEntry,
		sharedSource:        false,
		slots:               slots,
		vertexBufferSizes:   artifactBufferSizesToGPU(art.MSLBufferSizesSlot, art.MSLBufferSizeBindings, driver.GPUStageVertex),
		fragmentBufferSizes: artifactBufferSizesToGPU(art.MSLFragmentBufferSizesSlot, art.MSLFragmentBufferSizeBindings, driver.GPUStageFragment),
	}, true
}

// compileMetalPipeline compiles p's vertex and fragment IR stages to MSL, bypassing IR translation whenever p.CachedArtifacts carries valid MSL sources.
// Single-module pipelines compile once and share a Metal library; separate
// vertex and fragment modules compile independently with stage-tagged binding
// slots so each stage keeps its own resources, helpers, privates, and slot
// numbering.
func compileMetalPipeline(p *driver.GPUPipelineDesc) (compiledMetalPipeline, error) {
	if compiled, ok := compiledMetalFromArtifacts(p); ok {
		return compiled, nil
	}
	if p == nil || p.Vertex.IR == nil || p.Vertex.IR.VertexFunc.Block == nil {
		return compiledMetalPipeline{}, fmt.Errorf("the pipeline has no vertex stage")
	}
	vs, fs := p.Vertex.IR, p.Fragment.IR
	if fs == nil || vs == fs {
		src, err := mslCompilePipeline(vs)
		if err != nil {
			return compiledMetalPipeline{}, err
		}
		stage := driver.GPUStageVertex
		if fs != nil {
			stage = driver.GPUStageVertex | driver.GPUStageFragment
		}
		slots := make([]gpuBindingSlot, len(src.Slots))
		for i, s := range src.Slots {
			slots[i] = gpuBindingSlot{Group: s.Group, Binding: s.Binding, Kind: s.Kind, Slot: s.Slot, Stage: stage}
		}
		sizes := mslBufferSizesToGPU(src.BufferSizesSlot, src.BufferSizeBindings, stage)
		out := compiledMetalPipeline{
			vertexSource:      src.Source,
			vertexEntry:       src.VertexEntry,
			sharedSource:      true,
			slots:             slots,
			vertexBufferSizes: sizes,
		}
		if fs != nil {
			out.fragmentEntry = src.FragmentEntry
			out.fragmentBufferSizes = sizes
		}
		return out, nil
	}
	if fs.FragmentFunc.Block == nil {
		return compiledMetalPipeline{}, fmt.Errorf("the pipeline's fragment stage has no fragment entry point")
	}
	vsSrc, err := mslCompilePipeline(vs)
	if err != nil {
		return compiledMetalPipeline{}, fmt.Errorf("vertex: %w", err)
	}
	fsSrc, err := mslCompilePipeline(fs)
	if err != nil {
		return compiledMetalPipeline{}, fmt.Errorf("fragment: %w", err)
	}
	slots := make([]gpuBindingSlot, 0, len(vsSrc.Slots)+len(fsSrc.Slots))
	for _, s := range vsSrc.Slots {
		slots = append(slots, gpuBindingSlot{Group: s.Group, Binding: s.Binding, Kind: s.Kind, Slot: s.Slot, Stage: driver.GPUStageVertex})
	}
	for _, s := range fsSrc.Slots {
		slots = append(slots, gpuBindingSlot{Group: s.Group, Binding: s.Binding, Kind: s.Kind, Slot: s.Slot, Stage: driver.GPUStageFragment})
	}
	return compiledMetalPipeline{
		vertexSource:        vsSrc.Source,
		vertexEntry:         vsSrc.VertexEntry,
		fragmentSource:      fsSrc.Source,
		fragmentEntry:       fsSrc.FragmentEntry,
		sharedSource:        false,
		slots:               slots,
		vertexBufferSizes:   mslBufferSizesToGPU(vsSrc.BufferSizesSlot, vsSrc.BufferSizeBindings, driver.GPUStageVertex),
		fragmentBufferSizes: mslBufferSizesToGPU(fsSrc.BufferSizesSlot, fsSrc.BufferSizeBindings, driver.GPUStageFragment),
	}, nil
}

// mtlLibCache caches compiled MTLLibrary handles process-wide on the active Metal device and generation by SHA-256 of MSL source so repeated pipelines and devices avoid invoking Metal's source compiler again.
var (
	mtlLibCacheMu    sync.Mutex
	mtlLibCacheDev   objc.ID
	mtlLibCacheGen   uint64
	mtlLibCache      = map[[32]byte]objc.ID{}
	mtlLibCacheOrder [][32]byte
	selRetain        = sel("retain")
)

const mtlLibCacheMaxEntries = 256

func clearMetalLibCache() {
	mtlLibCacheMu.Lock()
	var old []objc.ID
	for k, lib := range mtlLibCache {
		if lib != 0 {
			old = append(old, lib)
		}
		delete(mtlLibCache, k)
	}
	mtlLibCacheOrder = nil
	mtlLibCacheDev = 0
	mtlLibCacheGen = 0
	mtlLibCacheMu.Unlock()
	for _, lib := range old {
		lib.Send(selRelease)
	}
}

func gpuGetMetalLibrary(dev objc.ID, devGen uint64, source string) (objc.ID, error) {
	if dev == 0 {
		return 0, fmt.Errorf("no active Metal device")
	}
	key := sha256.Sum256([]byte(source))
	mtlLibCacheMu.Lock()
	if mtlLibCacheDev != dev || mtlLibCacheGen != devGen {
		for k, lib := range mtlLibCache {
			lib.Send(selRelease)
			delete(mtlLibCache, k)
		}
		mtlLibCacheOrder = nil
		mtlLibCacheDev = dev
		mtlLibCacheGen = devGen
	}
	if cached, ok := mtlLibCache[key]; ok && cached != 0 {
		cached.Send(selRetain)
		mtlLibCacheMu.Unlock()
		return cached, nil
	}
	mtlLibCacheMu.Unlock()

	var errObj objc.ID
	lib := dev.Send(sel("newLibraryWithSource:options:error:"), NSString(source), objc.ID(0), unsafe.Pointer(&errObj))
	if lib == 0 {
		return 0, fmt.Errorf("%s", errorText(errObj))
	}

	mtlLibCacheMu.Lock()
	if mtlLibCacheDev == dev && mtlLibCacheGen == devGen {
		if _, exists := mtlLibCache[key]; !exists {
			if len(mtlLibCacheOrder) >= mtlLibCacheMaxEntries {
				evict := mtlLibCacheOrder[0]
				mtlLibCacheOrder = mtlLibCacheOrder[1:]
				if old := mtlLibCache[evict]; old != 0 {
					old.Send(selRelease)
				}
				delete(mtlLibCache, evict)
			}
			lib.Send(selRetain)
			mtlLibCache[key] = lib
			mtlLibCacheOrder = append(mtlLibCacheOrder, key)
		}
	}
	mtlLibCacheMu.Unlock()
	return lib, nil
}

func gpuLoadMetalBinaryArchive(dev objc.ID, data []byte) objc.ID {
	if len(data) == 0 || dev == 0 {
		return 0
	}
	cls := Class("MTLBinaryArchiveDescriptor")
	if cls == 0 || !objc.Send[bool](dev, sel("respondsToSelector:"), sel("newBinaryArchiveWithDescriptor:error:")) {
		return 0
	}
	tmp, err := os.CreateTemp("", "nsgo-mtl-archive-*.metallib")
	if err != nil {
		return 0
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return 0
	}
	if err := tmp.Close(); err != nil {
		return 0
	}
	desc := objc.ID(cls).Send(selNew)
	if desc == 0 {
		return 0
	}
	defer desc.Send(selRelease)
	url := objc.ID(Class("NSURL")).Send(sel("fileURLWithPath:"), NSString(tmpPath))
	desc.Send(sel("setUrl:"), url)
	var errObj objc.ID
	return dev.Send(sel("newBinaryArchiveWithDescriptor:error:"), desc, unsafe.Pointer(&errObj))
}

func gpuSaveMetalBinaryArchive(dev objc.ID, pipeDesc objc.ID) []byte {
	if pipeDesc == 0 || dev == 0 {
		return nil
	}
	cls := Class("MTLBinaryArchiveDescriptor")
	if cls == 0 || !objc.Send[bool](dev, sel("respondsToSelector:"), sel("newBinaryArchiveWithDescriptor:error:")) {
		return nil
	}
	desc := objc.ID(cls).Send(selNew)
	if desc == 0 {
		return nil
	}
	defer desc.Send(selRelease)
	var errObj objc.ID
	archive := dev.Send(sel("newBinaryArchiveWithDescriptor:error:"), desc, unsafe.Pointer(&errObj))
	if archive == 0 {
		return nil
	}
	defer archive.Send(selRelease)
	errObj = 0
	if !objc.Send[bool](archive, sel("addRenderPipelineFunctionsWithDescriptor:error:"), pipeDesc, unsafe.Pointer(&errObj)) {
		return nil
	}
	tmp, err := os.CreateTemp("", "nsgo-mtl-archive-*.metallib")
	if err != nil {
		return nil
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)
	url := objc.ID(Class("NSURL")).Send(sel("fileURLWithPath:"), NSString(tmpPath))
	errObj = 0
	if !objc.Send[bool](archive, sel("serializeToURL:error:"), url, unsafe.Pointer(&errObj)) {
		return nil
	}
	data, err := os.ReadFile(tmpPath)
	if err != nil || len(data) == 0 {
		return nil
	}
	return data
}

func gpuNewPipeline(dev objc.ID, devGen uint64, p *driver.GPUPipelineDesc) (*gpuPipeline, error) {
	if dev == 0 {
		return nil, fmt.Errorf("no active Metal device")
	}
	compiled, err := compileMetalPipeline(p)
	if err != nil {
		return nil, err
	}
	vsLib, err := gpuGetMetalLibrary(dev, devGen, compiled.vertexSource)
	if err != nil {
		return nil, err
	}
	defer vsLib.Send(selRelease)

	gp := &gpuPipeline{
		device:              dev,
		desc:                p,
		slots:               compiled.slots,
		vertexBufferSizes:   compiled.vertexBufferSizes,
		fragmentBufferSizes: compiled.fragmentBufferSizes,
		states:              map[uint]objc.ID{},
	}
	gp.indexSlots()
	gp.vertex = vsLib.Send(sel("newFunctionWithName:"), NSString(compiled.vertexEntry))
	hasFrag := compiled.fragmentEntry != ""
	if hasFrag {
		if compiled.sharedSource {
			gp.fragment = vsLib.Send(sel("newFunctionWithName:"), NSString(compiled.fragmentEntry))
		} else {
			fsLib, err := gpuGetMetalLibrary(dev, devGen, compiled.fragmentSource)
			if err != nil {
				gp.release()
				return nil, err
			}
			defer fsLib.Send(selRelease)
			gp.fragment = fsLib.Send(sel("newFunctionWithName:"), NSString(compiled.fragmentEntry))
		}
	}
	if gp.vertex == 0 || hasFrag && gp.fragment == 0 {
		gp.release()
		return nil, fmt.Errorf("the Metal library lacks the pipeline's entry points")
	}
	// A pipeline without depth gets the descriptor's default, which always passes and writes nothing: Metal rejects a nil depth state.
	d := objc.ID(Class("MTLDepthStencilDescriptor")).Send(selNew)
	if ds := p.DepthStencil; ds != nil {
		d.Send(sel("setDepthCompareFunction:"), gpuCompare(ds.DepthCompare, 1))
		d.Send(sel("setDepthWriteEnabled:"), ds.DepthWrite)
	}
	gp.depthState = dev.Send(sel("newDepthStencilStateWithDescriptor:"), d)
	d.Send(selRelease)
	return gp, nil
}

// state returns p's Metal state for a pass whose depth attachment has pixel format depth (0 for none), making it the first time.
func (p *gpuPipeline) state(depth uint) (objc.ID, error) {
	if s, ok := p.states[depth]; ok {
		return s, nil
	}
	d := objc.ID(Class("MTLRenderPipelineDescriptor")).Send(selNew)
	defer d.Send(selRelease)
	d.Send(sel("setVertexFunction:"), p.vertex)
	d.Send(sel("setFragmentFunction:"), p.fragment)
	d.Send(sel("setRasterSampleCount:"), uint(max(p.desc.SampleCount, 1)))
	for i, t := range p.desc.Targets {
		a := d.Send(selColorAttachments).Send(selObjectAtIndexedSubscript, uint(i))
		a.Send(sel("setPixelFormat:"), gpuPixelFormat(t.Format))
		// MTLColorWriteMask counts its channels from alpha up.
		var mask uint
		for bit := range 4 {
			if t.WriteMask&(1<<bit) != 0 {
				mask |= 8 >> bit
			}
		}
		a.Send(sel("setWriteMask:"), mask)
		if b := t.Blend; b != nil {
			a.Send(sel("setBlendingEnabled:"), true)
			a.Send(sel("setSourceRGBBlendFactor:"), gpuBlendFactor(b.Color.SrcFactor))
			a.Send(sel("setDestinationRGBBlendFactor:"), gpuBlendFactor(b.Color.DstFactor))
			a.Send(sel("setRgbBlendOperation:"), uint(b.Color.Operation))
			a.Send(sel("setSourceAlphaBlendFactor:"), gpuBlendFactor(b.Alpha.SrcFactor))
			a.Send(sel("setDestinationAlphaBlendFactor:"), gpuBlendFactor(b.Alpha.DstFactor))
			a.Send(sel("setAlphaBlendOperation:"), uint(b.Alpha.Operation))
		}
	}
	d.Send(sel("setDepthAttachmentPixelFormat:"), depth)
	if depth == mtlPixelFormatDepth32FloatStencil {
		d.Send(sel("setStencilAttachmentPixelFormat:"), depth)
	}
	if len(p.desc.VertexBuffers) > 0 {
		vd := objc.ID(Class("MTLVertexDescriptor")).Send(sel("vertexDescriptor"))
		formats := [...]uint{0, 28, 29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 9}
		for i, b := range p.desc.VertexBuffers {
			l := vd.Send(sel("layouts")).Send(selObjectAtIndexedSubscript, uint(i))
			l.Send(sel("setStride:"), uint(b.Stride))
			if b.StepMode == driver.GPUStepInstance {
				l.Send(sel("setStepFunction:"), uint(mtlVertexStepFunctionPerInstance))
				l.Send(sel("setStepRate:"), uint(max(b.StepRate, 1)))
			} else {
				l.Send(sel("setStepFunction:"), uint(mtlVertexStepFunctionPerVertex))
			}
			for _, a := range b.Attributes {
				if int(a.Format) >= len(formats) {
					return 0, fmt.Errorf("vertex attribute %d has an unknown format", a.Location)
				}
				at := vd.Send(sel("attributes")).Send(selObjectAtIndexedSubscript, uint(a.Location))
				at.Send(sel("setBufferIndex:"), uint(i))
				at.Send(sel("setOffset:"), uint(a.Offset))
				at.Send(sel("setFormat:"), formats[a.Format])
			}
		}
		d.Send(sel("setVertexDescriptor:"), vd)
	}
	var (
		archive objc.ID
		blobKey string
	)
	if p.desc != nil && p.desc.BlobCache != nil && p.desc.CacheKey != "" {
		blobKey = fmt.Sprintf("%s_d%d", p.desc.CacheKey, depth)
		if data, ok := p.desc.BlobCache.GetBackendBlob(blobKey, "metal"); ok && len(data) > 0 {
			if archive = gpuLoadMetalBinaryArchive(p.device, data); archive != 0 {
				defer archive.Send(selRelease)
				arr := objc.ID(Class("NSArray")).Send(sel("arrayWithObject:"), archive)
				d.Send(sel("setBinaryArchives:"), arr)
			}
		}
	}
	var errObj objc.ID
	s := p.device.Send(sel("newRenderPipelineStateWithDescriptor:error:"), d, unsafe.Pointer(&errObj))
	if s == 0 && archive != 0 {
		// Stale or incompatible binary archive: retry cleanly without it.
		d.Send(sel("setBinaryArchives:"), objc.ID(0))
		errObj = 0
		s = p.device.Send(sel("newRenderPipelineStateWithDescriptor:error:"), d, unsafe.Pointer(&errObj))
		archive = 0
	}
	if s == 0 {
		return 0, fmt.Errorf("%s", errorText(errObj))
	}
	if archive == 0 && blobKey != "" && p.desc != nil && p.desc.BlobCache != nil {
		if data := gpuSaveMetalBinaryArchive(p.device, d); len(data) > 0 {
			_ = p.desc.BlobCache.PutBackendBlob(blobKey, "metal", data)
		}
	}
	p.states[depth] = s
	return s, nil
}

func gpuBlendFactor(f driver.GPUBlendFactor) uint {
	switch f {
	case driver.GPUBlendConstant:
		return 11 // MTLBlendFactorBlendColor
	case driver.GPUBlendOneMinusConstant:
		return 12
	default:
		return uint(f)
	}
}

func gpuBytes(buffer objc.ID, length int) []byte {
	p := objc.Send[unsafe.Pointer](buffer, sel("contents"))
	return unsafe.Slice((*byte)(p), length)
}

type gpuOrigin struct {
	_       structs.HostLayout
	X, Y, Z uint
}

type gpuViewport struct {
	_                                       structs.HostLayout
	X, Y, Width, Height, MinDepth, MaxDepth float64
}

type gpuScissor struct {
	_                   structs.HostLayout
	X, Y, Width, Height uint
}

// gpuReadback is a texture region copied into a buffer, which becomes a readback event once its command buffer completes.
type gpuReadback struct {
	id        uint64
	buffer    objc.ID
	row, rows uint
	stride    uint
	format    driver.GPUTextureFormat
	failure   string
}

// frameRun is one frame's command buffer and the blit encoder its uploads and copies share.
type frameRun struct {
	r             *gpuRender
	cb, blit      objc.ID
	readbacks     []gpuReadback
	sampleBuf     metalSampleBuf
	timedPasses   []gpuTimedPass
	stagingChunks []metalStagingChunk
	stagingCur    int
}

func (f *frameRun) commandBuffer() objc.ID {
	if f.cb == 0 {
		f.cb = f.r.queue.Send(sel("commandBuffer"))
	}
	return f.cb
}

func (f *frameRun) blitter() objc.ID {
	if f.blit == 0 {
		f.blit = f.commandBuffer().Send(sel("blitCommandEncoder"))
	}
	return f.blit
}

func (f *frameRun) endBlit() {
	if f.blit != 0 {
		f.blit.Send(sel("endEncoding"))
		f.blit = 0
	}
}

// staging copies data into a pooled shared MTLBuffer suballocation aligned to
// align bytes (at least 4), keeping the chunk alive until the frame's command
// buffer completes.
func (f *frameRun) staging(data []byte, align uint) (objc.ID, uint) {
	if len(data) == 0 {
		return 0, 0
	}
	if align < 4 {
		align = 4
	}
	need := uint(len(data))
	if f.stagingCur >= 0 {
		ch := &f.stagingChunks[f.stagingCur]
		off := alignUpUint(ch.used, align)
		if off+need <= ch.cap {
			copy(ch.bytes[off:off+need], data)
			ch.used = off + need
			return ch.buf, off
		}
	}
	ch, ok := f.r.acquireStagingChunk(need)
	if !ok {
		return 0, 0
	}
	copy(ch.bytes[:need], data)
	ch.used = need
	idx := len(f.stagingChunks)
	f.stagingChunks = append(f.stagingChunks, ch)
	if ch.cap <= mtlMaxPooledStagingChunk {
		f.stagingCur = idx
	}
	return ch.buf, 0
}

// run executes one frame: its resource operations, then its copies and passes in recorded encoder order, then presents the surface.
func (r *gpuRender) run(frame driver.GPUFrame) {
	if r.device == 0 || r.queue == 0 || (frame.Generation != 0 && frame.Generation != r.generation.Load()) {
		completeFrame(frame)
		return
	}
	r.mu.Lock()
	width, height := r.width, r.height
	r.mu.Unlock()
	r.sizeSurface(width, height)
	f := &frameRun{r: r, stagingCur: -1}
	if r.timestampCounterSet != 0 {
		timedCount := 0
		for i := range frame.Passes {
			if frame.Passes[i].TimingLabel != "" || frame.Passes[i].TimestampQueryID != 0 {
				timedCount++
			}
		}
		if timedCount > 0 {
			f.sampleBuf = r.acquireSampleBuffer(timedCount * mtlTimestampSamplesPerPass)
		}
	}
	for i := range frame.Ops {
		r.op(f, &frame.Ops[i])
	}
	copyIdx := 0
	for passIdx := range frame.Passes {
		for ; copyIdx < len(frame.Copies) && frame.Copies[copyIdx].PassIndex <= passIdx; copyIdx++ {
			r.copyOp(f, &frame.Copies[copyIdx])
		}
		f.endBlit()
		r.pass(f, passIdx, &frame.Passes[passIdx])
	}
	for ; copyIdx < len(frame.Copies); copyIdx++ {
		r.copyOp(f, &frame.Copies[copyIdx])
	}
	f.endBlit()
	if frame.Present && len(frame.Passes) > 0 && r.surface != nil && r.layer != 0 {
		r.present(f)
	}
	ok := true
	if f.cb != 0 {
		r.commit(f.cb, frame.OnComplete, f.sampleBuf, f.timedPasses, f.stagingChunks)
		if len(f.readbacks) > 0 {
			f.cb.Send(sel("waitUntilCompleted"))
			ok = f.cb.Send(sel("status")) == mtlCommandBufferStatusCompleted
		}
	} else {
		r.releaseSampleBuffer(f.sampleBuf)
		r.releaseStagingChunks(f.stagingChunks)
		// Nothing reached the GPU, so the frame is done already.
		completeFrame(frame)
	}
	for _, rb := range f.readbacks {
		ev := &driver.GPUEvent{Kind: driver.GPUEventReadback, Generation: r.generation.Load(), ReadbackID: rb.id, Message: rb.failure}
		switch {
		case rb.failure != "":
		case !ok:
			ev.Message = "Metal could not read the texture back: " + errorText(f.cb.Send(sel("error")))
		default:
			raw := gpuBytes(rb.buffer, int(rb.stride*rb.rows))
			ev.Pixels = make([]byte, rb.row*rb.rows)
			for y := range rb.rows {
				copy(ev.Pixels[y*rb.row:(y+1)*rb.row], raw[y*rb.stride:y*rb.stride+rb.row])
			}
			if rb.format == driver.GPUFormatBGRA8Unorm || rb.format == driver.GPUFormatBGRA8UnormSRGB {
				for i := 0; i < len(ev.Pixels); i += 4 {
					ev.Pixels[i], ev.Pixels[i+2] = ev.Pixels[i+2], ev.Pixels[i]
				}
			}
		}
		if rb.buffer != 0 {
			rb.buffer.Send(selRelease)
		}
		r.emit(ev)
	}
}

// sizeSurface keeps the surface textures at the drawable's size.
func (r *gpuRender) sizeSurface(width, height int) {
	if width <= 0 || height <= 0 || r.surface != nil && int(r.surface.desc.Width) == width && int(r.surface.desc.Height) == height {
		return
	}
	for _, t := range []*gpuTexture{r.surface, r.msaa, r.depth} {
		if t != nil {
			t.object.Send(selRelease)
		}
	}
	r.surface, r.msaa, r.depth = nil, nil, nil
	alloc := func(desc driver.GPUTextureDesc) *gpuTexture {
		desc.Width, desc.Height, desc.Layers, desc.MipLevels = uint32(width), uint32(height), 1, 1
		if o := gpuNewTexture(r.device, desc); o != 0 {
			return &gpuTexture{object: o, desc: desc}
		}
		r.fail(driver.GPUErrorOutOfMemory, "Metal could not allocate the %dx%d surface", width, height)
		return nil
	}
	attachment := driver.GPUTextureRenderAttachment | driver.GPUTextureSampled
	r.surface = alloc(driver.GPUTextureDesc{Format: r.format, Usage: attachment, SampleCount: 1})
	if r.cfg.SampleCount > 1 {
		r.msaa = alloc(driver.GPUTextureDesc{Format: r.format, Usage: driver.GPUTextureRenderAttachment, SampleCount: r.cfg.SampleCount})
	}
	if r.cfg.DepthFormat.IsDepth() {
		r.depth = alloc(driver.GPUTextureDesc{Format: r.cfg.DepthFormat, Usage: driver.GPUTextureRenderAttachment, SampleCount: r.cfg.SampleCount})
	}
	r.freshColor, r.freshDepth = true, true
}

func (r *gpuRender) op(f *frameRun, op *driver.GPUResourceOp) {
	switch op.Kind {
	case driver.GPUOpCreateBuffer:
		if op.Buffer == nil {
			return
		}
		size := max(op.Buffer.Size, uint64(len(op.Buffer.Data)), 4)
		b := r.device.Send(sel("newBufferWithLength:options:"), uint(size), uint(0))
		if b == 0 {
			r.fail(driver.GPUErrorOutOfMemory, "Metal could not allocate a %d-byte buffer", size)
			return
		}
		// Nothing has used the buffer yet, so its first contents go in directly.
		copy(gpuBytes(b, int(size)), op.Buffer.Data)
		r.replace(r.buffers, op.ID, b)
		if r.bufferSizes == nil {
			r.bufferSizes = map[driver.GPUID]uint64{}
		}
		r.bufferSizes[op.ID] = size
	case driver.GPUOpWriteBuffer:
		b := r.buffers[op.ID]
		if b == 0 || len(op.Data) == 0 {
			return
		}
		if op.Offset+uint64(len(op.Data)) > uint64(b.Send(sel("length"))) {
			r.fail(driver.GPUErrorInvalidDescriptor, "a write to buffer %d runs past its end", op.ID)
			return
		}
		// A blit keeps the write after the frames already committed, which may still read the buffer.
		if s, off := f.staging(op.Data, mtlBufferStagingAlign); s != 0 {
			f.blitter().Send(sel("copyFromBuffer:sourceOffset:toBuffer:destinationOffset:size:"), s, off, b, uint(op.Offset), uint(len(op.Data)))
		}
	case driver.GPUOpDestroyBuffer:
		r.buffers[op.ID].Send(selRelease)
		delete(r.buffers, op.ID)
		delete(r.bufferSizes, op.ID)
	case driver.GPUOpCreateTexture:
		if op.Texture == nil {
			return
		}
		o := gpuNewTexture(r.device, *op.Texture)
		if o == 0 {
			r.fail(driver.GPUErrorOutOfMemory, "Metal could not allocate a %dx%d texture", op.Texture.Width, op.Texture.Height)
			return
		}
		if old := r.textures[op.ID]; old != nil {
			old.object.Send(selRelease)
		}
		r.textures[op.ID] = &gpuTexture{object: o, desc: *op.Texture}
	case driver.GPUOpImportTexture:
		if op.External == nil {
			return
		}
		o, err := importTexture(r.device, op.External)
		if err != nil {
			r.fail(driver.GPUErrorInvalidDescriptor, "%v", err)
			return
		}
		if old := r.textures[op.ID]; old != nil {
			old.object.Send(selRelease)
		}
		ext := op.External
		r.textures[op.ID] = &gpuTexture{object: o, desc: driver.GPUTextureDesc{
			Label: ext.Label, Dimension: driver.GPUDim2D, Width: ext.Width, Height: ext.Height,
			Layers: 1, MipLevels: 1, SampleCount: 1, Format: ext.Format, Usage: driver.GPUTextureSampled,
		}, external: true}
	case driver.GPUOpCreateTextureFromSource:
		if op.TextureSource == nil {
			return
		}
		r.startTextureSource(op.ID, *op.TextureSource)
	case driver.GPUOpWriteTexture:
		r.writeTexture(f, op)
	case driver.GPUOpDestroyTexture:
		if t := r.textures[op.ID]; t != nil {
			t.object.Send(selRelease)
		}
		delete(r.textures, op.ID)
	case driver.GPUOpCreateSampler:
		if op.Sampler == nil {
			return
		}
		r.replace(r.samplers, op.ID, gpuNewSampler(r.device, op.Sampler))
	case driver.GPUOpDestroySampler:
		r.samplers[op.ID].Send(selRelease)
		delete(r.samplers, op.ID)
	case driver.GPUOpCreateBindGroupLayout:
		if op.BindGroupLayout == nil {
			delete(r.layouts, op.ID)
			return
		}
		r.layouts[op.ID] = newBindGroupLayout(op.BindGroupLayout)
	case driver.GPUOpDestroyBindGroupLayout:
		delete(r.layouts, op.ID)
	case driver.GPUOpCreateBindGroup:
		if op.BindGroup == nil {
			delete(r.groups, op.ID)
			return
		}
		r.groups[op.ID] = r.newBindGroup(op.BindGroup)
	case driver.GPUOpDestroyBindGroup:
		delete(r.groups, op.ID)
	case driver.GPUOpCreatePipeline:
		if op.Pipeline == nil {
			return
		}
		p, err := gpuNewPipeline(r.device, r.deviceGen, op.Pipeline)
		if err != nil {
			r.fail(driver.GPUErrorShaderCompile, "Metal could not compile pipeline %q: %v", op.Pipeline.Label, err)
			return
		}
		if old := r.pipelines[op.ID]; old != nil {
			old.release()
		}
		r.pipelines[op.ID] = p
	case driver.GPUOpDestroyPipeline:
		if p := r.pipelines[op.ID]; p != nil {
			p.release()
		}
		delete(r.pipelines, op.ID)
	case driver.GPUOpReadTexture:
		r.readTexture(f, op)
	}
}

func (r *gpuRender) replace(m map[driver.GPUID]objc.ID, id driver.GPUID, o objc.ID) {
	if o == 0 {
		r.fail(driver.GPUErrorOutOfMemory, "Metal could not allocate GPU resource %d", id)
		return
	}
	m[id].Send(selRelease)
	m[id] = o
}

// mipSize is a texture's size at level.
func mipSize(desc driver.GPUTextureDesc, level uint32) (uint32, uint32) {
	return max(desc.Width>>level, 1), max(desc.Height>>level, 1)
}

func (r *gpuRender) writeTexture(f *frameRun, op *driver.GPUResourceOp) {
	t := r.textures[op.TextureDst.Texture]
	if t == nil || t.external {
		return
	}
	if t.desc.Format.IsCompressed() {
		r.writeCompressedTexture(f, t, op)
		return
	}
	bpp := t.desc.Format.BytesPerPixel()
	data := op.Data
	if op.DataLayout.Offset >= uint64(len(data)) || bpp == 0 {
		return
	}
	data = data[op.DataLayout.Offset:]
	w, h := mipSize(t.desc, op.TextureDst.MipLevel)
	ox, oy := op.TextureDst.OriginX, op.TextureDst.OriginY
	if ox >= w || oy >= h {
		return
	}
	stride := op.DataLayout.BytesPerRow
	if stride == 0 {
		stride = (w - ox) * bpp
	}
	width := min(stride/bpp, w-ox)
	if width == 0 || uint64(width*bpp) > uint64(len(data)) {
		return
	}
	if t.desc.Dimension == driver.GPUDim3D {
		_, _, md := driver.GPUMipSize3D(t.desc.Width, t.desc.Height, max(t.desc.Depth, 1), op.TextureDst.MipLevel)
		oz := op.TextureDst.OriginZ
		if oz >= md {
			return
		}
		sliceRows := h - oy
		if op.DataLayout.RowsPerImage > 0 {
			sliceRows = op.DataLayout.RowsPerImage
		}
		rows := min(h-oy, sliceRows)
		if rows == 0 {
			return
		}
		minSlice := uint64(rows-1)*uint64(stride) + uint64(width*bpp)
		if uint64(len(data)) < minSlice {
			return
		}
		sliceBytes := uint64(stride) * uint64(max(sliceRows, 1))
		depth := min(md-oz, uint32((uint64(len(data))-minSlice)/sliceBytes)+1)
		if depth == 0 {
			return
		}
		s, off := f.staging(data, mtlTextureStagingAlign)
		if s == 0 {
			return
		}
		f.blitter().Send(sel("copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:"),
			s, off, uint(stride), uint(sliceBytes), gpuOrigin{X: uint(width), Y: uint(rows), Z: uint(depth)},
			t.object, uint(0), uint(op.TextureDst.MipLevel), gpuOrigin{X: uint(ox), Y: uint(oy), Z: uint(oz)})
		return
	}
	// The rows the data holds whole, up to the texture's edge.
	rows := min(uint32((uint64(len(data))-uint64(width*bpp))/uint64(stride))+1, h-oy)
	if op.DataLayout.RowsPerImage > 0 {
		rows = min(rows, op.DataLayout.RowsPerImage)
	}
	s, off := f.staging(data, mtlTextureStagingAlign)
	if s == 0 {
		return
	}
	f.blitter().Send(sel("copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:"),
		s, off, uint(stride), uint(stride*rows), gpuOrigin{X: uint(width), Y: uint(rows), Z: 1},
		t.object, uint(op.TextureDst.ArrayLayer), uint(op.TextureDst.MipLevel), gpuOrigin{X: uint(ox), Y: uint(oy)})
}

func (r *gpuRender) writeCompressedTexture(f *frameRun, t *gpuTexture, op *driver.GPUResourceOp) {
	data := op.Data
	if op.DataLayout.Offset >= uint64(len(data)) {
		return
	}
	data = data[op.DataLayout.Offset:]
	w, h := mipSize(t.desc, op.TextureDst.MipLevel)
	ox, oy := op.TextureDst.OriginX, op.TextureDst.OriginY
	if ox >= w || oy >= h {
		return
	}
	bw, bh := t.desc.Format.BlockSize()
	bpb := t.desc.Format.BytesPerBlock()
	if bw == 0 || bh == 0 || bpb == 0 || ox%bw != 0 || oy%bh != 0 {
		return
	}
	regionW, regionH := w-ox, h-oy
	if op.DataLayout.RowsPerImage > 0 && op.DataLayout.RowsPerImage*bh < regionH {
		regionH = op.DataLayout.RowsPerImage * bh
	}
	blocksX := (regionW + bw - 1) / bw
	stride := op.DataLayout.BytesPerRow
	if stride == 0 {
		stride = blocksX * bpb
	} else if stride < blocksX*bpb {
		blocksX = stride / bpb
		regionW = min(blocksX*bw, regionW)
	}
	minRow := blocksX * bpb
	if blocksX == 0 || uint64(len(data)) < uint64(minRow) {
		return
	}
	maxBlocksY := (regionH + bh - 1) / bh
	availBlocksY := min(uint32((uint64(len(data))-uint64(minRow))/uint64(stride))+1, maxBlocksY)
	if availBlocksY == 0 {
		return
	}
	copyH := min(availBlocksY*bh, regionH)
	s, off := f.staging(data, mtlTextureStagingAlign)
	if s == 0 {
		return
	}
	f.blitter().Send(sel("copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:"),
		s, off, uint(stride), uint(stride*availBlocksY), gpuOrigin{X: uint(regionW), Y: uint(copyH), Z: 1},
		t.object, uint(op.TextureDst.ArrayLayer), uint(op.TextureDst.MipLevel), gpuOrigin{X: uint(ox), Y: uint(oy)})
}

func (r *gpuRender) readTexture(f *frameRun, op *driver.GPUResourceOp) {
	rb := gpuReadback{id: op.ReadbackID}
	defer func() { f.readbacks = append(f.readbacks, rb) }()
	t := r.surface
	if !op.ReadbackSurface && op.ID != 0 {
		t = r.textures[op.ID]
	}
	if t == nil {
		rb.failure = fmt.Sprintf("there is no texture %d to read", op.ID)
		return
	}
	rb.format = t.desc.Format
	// Metal stores these as the software GPU reads them back, a pixel at a time, little-endian, so they copy as they are; BGRA swaps to RGBA once read.
	switch t.desc.Format {
	case driver.GPUFormatRGBA8Unorm, driver.GPUFormatRGBA8UnormSRGB, driver.GPUFormatBGRA8Unorm, driver.GPUFormatBGRA8UnormSRGB,
		driver.GPUFormatRGBA16Float, driver.GPUFormatRGBA32Float, driver.GPUFormatR32Float, driver.GPUFormatRG11B10Float, driver.GPUFormatRGB10A2Unorm:
	default:
		rb.failure = fmt.Sprintf("Metal cannot read back a %s texture", t.desc.Format)
		return
	}
	if t.desc.SampleCount > 1 {
		rb.failure = "Metal cannot read back a multisampled texture"
		return
	}
	reg := op.ReadbackRegion
	tw, th := mipSize(t.desc, reg.MipLevel)
	if reg.Width == 0 {
		reg.Width = tw - min(reg.X, tw)
	}
	if reg.Height == 0 {
		reg.Height = th - min(reg.Y, th)
	}
	if reg.Width == 0 || reg.Height == 0 || reg.X+reg.Width > tw || reg.Y+reg.Height > th {
		rb.failure = "the readback region is out of bounds"
		return
	}
	slice, oz := uint(reg.ArrayLayer), uint(0)
	if t.desc.Dimension == driver.GPUDim3D {
		_, _, md := driver.GPUMipSize3D(t.desc.Width, t.desc.Height, max(t.desc.Depth, 1), reg.MipLevel)
		if reg.Z >= md {
			rb.failure = "the readback region is out of bounds"
			return
		}
		slice, oz = 0, uint(reg.Z)
	}
	rb.row, rb.rows = uint(reg.Width)*uint(t.desc.Format.BytesPerPixel()), uint(reg.Height)
	rb.stride = (rb.row + mtlReadbackAlignment - 1) &^ (mtlReadbackAlignment - 1)
	rb.buffer = r.device.Send(sel("newBufferWithLength:options:"), rb.stride*rb.rows, uint(0))
	if rb.buffer == 0 {
		rb.failure = "Metal could not allocate the readback buffer"
		return
	}
	f.blitter().Send(sel("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toBuffer:destinationOffset:destinationBytesPerRow:destinationBytesPerImage:"),
		t.object, slice, uint(reg.MipLevel), gpuOrigin{X: uint(reg.X), Y: uint(reg.Y), Z: oz},
		gpuOrigin{X: uint(reg.Width), Y: uint(reg.Height), Z: 1}, rb.buffer, uint(0), rb.stride, rb.stride*rb.rows)
}

func (r *gpuRender) copyOp(f *frameRun, cp *driver.GPUCopyOp) {
	switch cp.Kind {
	case driver.GPUCopyBufferToBuffer:
		src, dst := r.buffers[cp.SrcID], r.buffers[cp.DstID]
		if src == 0 || dst == 0 {
			r.fail(driver.GPUErrorInvalidDescriptor, "a buffer copy names a buffer that does not exist")
			return
		}
		f.blitter().Send(sel("copyFromBuffer:sourceOffset:toBuffer:destinationOffset:size:"), src, uint(cp.SrcOffset), dst, uint(cp.DstOffset), uint(cp.Size))
	case driver.GPUCopyBufferToTexture:
		src, dst := r.buffers[cp.SrcID], r.textures[cp.DstTex.Texture]
		if src == 0 || dst == nil {
			r.fail(driver.GPUErrorInvalidDescriptor, "a buffer-to-texture copy names a resource that does not exist")
			return
		}
		stride := uint(cp.SrcLayout.BytesPerRow)
		var image uint
		if dst.desc.Format.IsCompressed() {
			bw, bh := dst.desc.Format.BlockSize()
			bpb := dst.desc.Format.BytesPerBlock()
			blocksX := (cp.Width + bw - 1) / bw
			blocksY := (cp.Height + bh - 1) / bh
			if stride == 0 {
				stride = uint(blocksX * bpb)
			}
			image = stride * uint(max(cp.SrcLayout.RowsPerImage, blocksY))
		} else {
			if stride == 0 {
				stride = uint(cp.Width * dst.desc.Format.BytesPerPixel())
			}
			image = stride * uint(max(cp.SrcLayout.RowsPerImage, cp.Height))
		}
		if dst.desc.Dimension == driver.GPUDim3D {
			f.blitter().Send(sel("copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:"),
				src, uint(cp.SrcLayout.Offset), stride, image, gpuOrigin{X: uint(cp.Width), Y: uint(cp.Height), Z: uint(max(cp.Layers, 1))},
				dst.object, uint(0), uint(cp.DstTex.MipLevel), gpuOrigin{X: uint(cp.DstTex.OriginX), Y: uint(cp.DstTex.OriginY), Z: uint(cp.DstTex.OriginZ)})
			return
		}
		for l := range uint(max(cp.Layers, 1)) {
			f.blitter().Send(sel("copyFromBuffer:sourceOffset:sourceBytesPerRow:sourceBytesPerImage:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:"),
				src, uint(cp.SrcLayout.Offset)+l*image, stride, image, gpuOrigin{X: uint(cp.Width), Y: uint(cp.Height), Z: 1},
				dst.object, uint(cp.DstTex.ArrayLayer)+l, uint(cp.DstTex.MipLevel), gpuOrigin{X: uint(cp.DstTex.OriginX), Y: uint(cp.DstTex.OriginY)})
		}
	case driver.GPUCopyTextureToTexture:
		src, dst := r.textures[cp.SrcTex.Texture], r.textures[cp.DstTex.Texture]
		if src == nil || dst == nil {
			r.fail(driver.GPUErrorInvalidDescriptor, "a texture copy names a texture that does not exist")
			return
		}
		if src.desc.Dimension == driver.GPUDim3D && dst.desc.Dimension == driver.GPUDim3D {
			f.blitter().Send(sel("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:"),
				src.object, uint(0), uint(cp.SrcTex.MipLevel), gpuOrigin{X: uint(cp.SrcTex.OriginX), Y: uint(cp.SrcTex.OriginY), Z: uint(cp.SrcTex.OriginZ)},
				gpuOrigin{X: uint(cp.Width), Y: uint(cp.Height), Z: uint(max(cp.Layers, 1))},
				dst.object, uint(0), uint(cp.DstTex.MipLevel), gpuOrigin{X: uint(cp.DstTex.OriginX), Y: uint(cp.DstTex.OriginY), Z: uint(cp.DstTex.OriginZ)})
			return
		}
		for l := range uint(max(cp.Layers, 1)) {
			srcSlice, srcZ := uint(cp.SrcTex.ArrayLayer)+l, uint(0)
			if src.desc.Dimension == driver.GPUDim3D {
				srcSlice, srcZ = 0, uint(cp.SrcTex.OriginZ)+l
			}
			dstSlice, dstZ := uint(cp.DstTex.ArrayLayer)+l, uint(0)
			if dst.desc.Dimension == driver.GPUDim3D {
				dstSlice, dstZ = 0, uint(cp.DstTex.OriginZ)+l
			}
			f.blitter().Send(sel("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:"),
				src.object, srcSlice, uint(cp.SrcTex.MipLevel), gpuOrigin{X: uint(cp.SrcTex.OriginX), Y: uint(cp.SrcTex.OriginY), Z: srcZ},
				gpuOrigin{X: uint(cp.Width), Y: uint(cp.Height), Z: 1},
				dst.object, dstSlice, uint(cp.DstTex.MipLevel), gpuOrigin{X: uint(cp.DstTex.OriginX), Y: uint(cp.DstTex.OriginY), Z: dstZ})
		}
	}
}

func gpuLoad(op driver.GPULoadOp, fresh bool) uint {
	if op == driver.GPULoadClear || fresh {
		return mtlLoadActionClear
	}
	return mtlLoadActionLoad
}

func gpuStore(op driver.GPUStoreOp, resolve bool) uint {
	switch {
	case resolve && op == driver.GPUStoreDiscard:
		return mtlStoreActionMultisampleResolve
	case resolve:
		return mtlStoreActionStoreAndResolve
	case op == driver.GPUStoreDiscard:
		return mtlStoreActionDontCare
	default:
		return mtlStoreActionStore
	}
}

// passState is what a render pass has bound so far.
type passState struct {
	enc              objc.ID
	width, height    uint32
	depthFormat      uint
	pipeline         *gpuPipeline
	groups           [maxFastBindGroups]driver.GPUCommand
	extraGroups      map[uint32]driver.GPUCommand
	setGroups        uint64 // fast bind groups set in this pass
	dirtyGroups      uint64 // fast bind groups needing bind before the next draw
	dirtyExtra       bool   // any extra bind group (>= maxFastBindGroups) needs bind
	dirtyBufferSizes bool   // pipeline needs __nsgo_buffer_sizes updated before the next draw
	// boundIDs records the group ID currently bound on enc for the bound pipeline,
	// so updating only dynamic offsets on the same group emits offset-only calls.
	boundIDs    [maxFastBindGroups]driver.GPUID
	index       objc.ID
	indexOffset uint64
	indexFormat driver.GPUIndexFormat
	noScissor   bool // the scissor rectangle is empty, so draws draw nothing
}

func (r *gpuRender) pass(f *frameRun, passIdx int, p *driver.GPUPass) {
	desc := objc.ID(Class("MTLRenderPassDescriptor")).Send(sel("renderPassDescriptor"))
	var ps passState
	colors := p.ColorAttachments
	// A pass with neither color nor depth draws into the view; a depth-only pass, such as a shadow map's, has no color attachment at all.
	if len(colors) == 0 && p.DepthStencil == nil {
		colors = []driver.GPUColorAttachment{{LoadOp: driver.GPULoadLoad}}
	}
	surface := false
	for i, ca := range colors {
		a := desc.Send(selColorAttachments).Send(selObjectAtIndexedSubscript, uint(i))
		var target, resolve *gpuTexture
		fresh := false
		if ca.Texture == 0 {
			surface, fresh = true, r.freshColor
			target = r.surface
			if r.msaa != nil {
				target, resolve = r.msaa, r.surface
			}
		} else {
			target, resolve = r.textures[ca.Texture], r.textures[ca.ResolveTarget]
		}
		if target == nil {
			if ca.Texture != 0 {
				r.fail(driver.GPUErrorInvalidDescriptor, "a render pass targets texture %d, which does not exist", ca.Texture)
			}
			return
		}
		a.Send(sel("setTexture:"), target.object)
		a.Send(sel("setLevel:"), uint(ca.MipLevel))
		if target.desc.Dimension == driver.GPUDim3D {
			a.Send(sel("setDepthPlane:"), uint(ca.ArrayLayer))
		} else {
			a.Send(sel("setSlice:"), uint(ca.ArrayLayer))
		}
		a.Send(sel("setLoadAction:"), gpuLoad(ca.LoadOp, fresh))
		a.Send(sel("setStoreAction:"), gpuStore(ca.StoreOp, resolve != nil))
		if resolve != nil {
			a.Send(sel("setResolveTexture:"), resolve.object)
		}
		red, green, blue, alpha := ca.ClearColor.Components()
		a.Send(sel("setClearColor:"), mtlClearColor{R: red, G: green, B: blue, A: alpha})
		if i == 0 {
			ps.width, ps.height = mipSize(target.desc, ca.MipLevel)
		}
	}
	ds := p.DepthStencil
	if ds == nil && surface && r.depth != nil {
		ds = &driver.GPUDepthStencilAttachment{DepthLoadOp: driver.GPULoadLoad, StencilLoadOp: driver.GPULoadLoad}
	}
	depthFresh := false
	if ds != nil {
		depth := r.textures[ds.Texture]
		if ds.Texture == 0 {
			depth, depthFresh = r.depth, r.freshDepth
		}
		if depth == nil && ds.Texture != 0 {
			r.fail(driver.GPUErrorInvalidDescriptor, "a render pass's depth attachment is texture %d, which does not exist", ds.Texture)
			return
		}
		if depth != nil {
			if len(colors) == 0 {
				ps.width, ps.height = mipSize(depth.desc, 0)
			}
			ps.depthFormat = gpuPixelFormat(depth.desc.Format)
			a := desc.Send(sel("depthAttachment"))
			a.Send(sel("setTexture:"), depth.object)
			a.Send(sel("setLoadAction:"), gpuLoad(ds.DepthLoadOp, depthFresh))
			a.Send(sel("setStoreAction:"), gpuStore(ds.DepthStoreOp, false))
			clearDepth := float64(ds.ClearDepth)
			if ds.DepthLoadOp != driver.GPULoadClear {
				clearDepth = 1
			}
			a.Send(sel("setClearDepth:"), clearDepth)
			if ps.depthFormat == mtlPixelFormatDepth32FloatStencil {
				s := desc.Send(sel("stencilAttachment"))
				s.Send(sel("setTexture:"), depth.object)
				s.Send(sel("setLoadAction:"), gpuLoad(ds.StencilLoadOp, depthFresh))
				s.Send(sel("setStoreAction:"), gpuStore(ds.StencilStoreOp, false))
				s.Send(sel("setClearStencil:"), uint32(ds.ClearStencil))
			}
		}
	}
	timed := f.sampleBuf.buf != 0 && (p.TimingLabel != "" || p.TimestampQueryID != 0)
	sampleBase := len(f.timedPasses) * mtlTimestampSamplesPerPass
	if timed && sampleBase+mtlTimestampSamplesPerPass <= f.sampleBuf.capacity {
		sa := desc.Send(sel("sampleBufferAttachments")).Send(selObjectAtIndexedSubscript, uint(0))
		sa.Send(sel("setSampleBuffer:"), f.sampleBuf.buf)
		sa.Send(sel("setStartOfVertexSampleIndex:"), uint(sampleBase))
		sa.Send(sel("setEndOfVertexSampleIndex:"), uint(sampleBase+1))
		sa.Send(sel("setStartOfFragmentSampleIndex:"), uint(sampleBase+2))
		sa.Send(sel("setEndOfFragmentSampleIndex:"), uint(sampleBase+3))
	} else {
		timed = false
	}
	ps.enc = f.commandBuffer().Send(sel("renderCommandEncoderWithDescriptor:"), desc)
	if ps.enc == 0 {
		r.fail(driver.GPUErrorFailed, "Metal could not begin a render pass")
		return
	}
	if timed {
		f.timedPasses = append(f.timedPasses, gpuTimedPass{
			label:     p.TimingLabel,
			passIndex: passIdx,
			queryID:   p.TimestampQueryID,
			base:      sampleBase,
		})
	}
	if surface {
		r.freshColor = false
	}
	if depthFresh {
		r.freshDepth = false
	}
	for _, c := range p.Commands {
		if err := r.command(&ps, c); err != nil {
			r.fail(driver.GPUErrorInvalidDescriptor, "%v", err)
			break
		}
	}
	Msg(ps.enc, selEndEncoding)
}

func (r *gpuRender) command(ps *passState, c driver.GPUCommand) error {
	e := ps.enc
	switch c.Kind {
	case driver.GPUCmdSetViewport:
		e.Send(sel("setViewport:"), gpuViewport{X: float64(c.F0), Y: float64(c.F1), Width: float64(c.F2), Height: float64(c.F3), MinDepth: float64(c.F4), MaxDepth: float64(c.F5)})
	case driver.GPUCmdSetScissor:
		// Metal wants the rectangle within the attachment.
		x0, y0 := min(max(c.I0, 0), int32(ps.width)), min(max(c.I1, 0), int32(ps.height))
		x1, y1 := min(max(c.I0+c.I2, 0), int32(ps.width)), min(max(c.I1+c.I3, 0), int32(ps.height))
		ps.noScissor = x1 <= x0 || y1 <= y0
		if !ps.noScissor {
			e.Send(sel("setScissorRect:"), gpuScissor{X: uint(x0), Y: uint(y0), Width: uint(x1 - x0), Height: uint(y1 - y0)})
		}
	case driver.GPUCmdSetPipeline:
		p := r.pipelines[c.ID]
		if p == nil {
			return fmt.Errorf("a render pass sets pipeline %d, which does not exist", c.ID)
		}
		state, err := p.state(ps.depthFormat)
		if err != nil {
			return fmt.Errorf("Metal could not make pipeline %q's state: %v", p.desc.Label, err)
		}
		if ps.pipeline != p {
			ps.pipeline = p
			ps.boundIDs = [maxFastBindGroups]driver.GPUID{}
			ps.dirtyGroups = ps.setGroups
			ps.dirtyExtra = len(ps.extraGroups) > 0
			ps.dirtyBufferSizes = len(p.vertexBufferSizes.bindings) > 0 || (p.fragment != 0 && len(p.fragmentBufferSizes.bindings) > 0)
		}
		Msg(e, selSetRenderPipelineState, uintptr(state))
		Msg(e, selSetDepthStencilState, uintptr(p.depthState))
		// MTLWinding has clockwise first.
		Msg(e, selSetFrontFacingWinding, uintptr(1-p.desc.Primitive.FrontFace))
		Msg(e, selSetCullMode, uintptr(p.desc.Primitive.CullMode))
		if ds := p.desc.DepthStencil; ds != nil && (ds.DepthBias != 0 || ds.DepthBiasSlopeScale != 0) {
			e.Send(sel("setDepthBias:slopeScale:clamp:"), float32(ds.DepthBias), ds.DepthBiasSlopeScale, float32(0))
		}
	case driver.GPUCmdSetBindGroup:
		if r.groups[c.ID] == nil {
			return fmt.Errorf("a render pass sets bind group %d, which does not exist", c.ID)
		}
		if c.Slot < maxFastBindGroups {
			bit := uint64(1) << c.Slot
			if ps.setGroups&bit != 0 && ps.groups[c.Slot].ID == c.ID && slices.Equal(ps.groups[c.Slot].DynamicOffsets, c.DynamicOffsets) {
				return nil
			}
			ps.groups[c.Slot] = c
			ps.setGroups |= bit
			ps.dirtyGroups |= bit
		} else {
			if ps.extraGroups == nil {
				ps.extraGroups = map[uint32]driver.GPUCommand{}
			}
			ps.extraGroups[c.Slot] = c
			ps.dirtyExtra = true
		}
	case driver.GPUCmdSetVertexBuffer:
		b := r.buffers[c.ID]
		if b == 0 {
			return fmt.Errorf("a render pass sets vertex buffer %d, which does not exist", c.ID)
		}
		Msg(e, selSetVertexBufferOffsetAtIndex, uintptr(b), uintptr(c.Offset), uintptr(c.Slot))
	case driver.GPUCmdSetIndexBuffer:
		b := r.buffers[c.ID]
		if b == 0 {
			return fmt.Errorf("a render pass sets index buffer %d, which does not exist", c.ID)
		}
		ps.index, ps.indexOffset, ps.indexFormat = b, c.Offset, c.IndexFormat
	case driver.GPUCmdSetStencilReference:
		Msg(e, selSetStencilReferenceValue, uintptr(c.U0))
	case driver.GPUCmdSetBlendConstant:
		e.Send(sel("setBlendColorRed:green:blue:alpha:"), c.F0, c.F1, c.F2, c.F3)
	case driver.GPUCmdDraw, driver.GPUCmdDrawInstanced, driver.GPUCmdDrawIndexed, driver.GPUCmdDrawIndexedInstanced, driver.GPUCmdDrawIndirect, driver.GPUCmdDrawIndexedIndirect:
		return r.draw(ps, c)
	}
	return nil
}

func (r *gpuRender) draw(ps *passState, c driver.GPUCommand) error {
	if ps.pipeline == nil {
		return fmt.Errorf("a render pass draws without a pipeline")
	}
	if ps.noScissor {
		return nil
	}
	if ps.dirtyGroups != 0 || ps.dirtyExtra || ps.dirtyBufferSizes {
		r.bindGroups(ps)
	}
	e := ps.enc
	topology := [...]uint{3, 4, 1, 2, 0} // TriangleList, TriangleStrip, LineList, LineStrip, PointList as MTLPrimitiveType
	if int(ps.pipeline.desc.Primitive.Topology) >= len(topology) {
		return fmt.Errorf("pipeline %q has an unknown topology", ps.pipeline.desc.Label)
	}
	primitive := topology[ps.pipeline.desc.Primitive.Topology]
	switch c.Kind {
	case driver.GPUCmdDraw:
		Msg(e, selDrawPrimitives, uintptr(primitive), uintptr(c.U1), uintptr(c.U0))
	case driver.GPUCmdDrawInstanced:
		if c.U3 == 0 {
			Msg(e, selDrawPrimitivesInstanced, uintptr(primitive), uintptr(c.U2), uintptr(c.U0), uintptr(c.U1))
		} else {
			Msg(e, selDrawPrimitivesInstancedBase, uintptr(primitive), uintptr(c.U2), uintptr(c.U0), uintptr(c.U1), uintptr(c.U3))
		}
	case driver.GPUCmdDrawIndirect:
		indirect := r.buffers[c.ID]
		if indirect == 0 {
			return fmt.Errorf("a render pass draws indirectly from buffer %d, which does not exist", c.ID)
		}
		length := uint64(Msg(indirect, selMTLLength))
		if c.Offset%4 != 0 || c.Offset > length || length-c.Offset < 16 {
			return fmt.Errorf("indirect draw offset %d exceeds buffer %d length %d", c.Offset, c.ID, length)
		}
		Msg(e, selDrawPrimitivesIndirect, uintptr(primitive), uintptr(indirect), uintptr(c.Offset))
	case driver.GPUCmdDrawIndexedIndirect:
		if ps.index == 0 {
			return fmt.Errorf("a render pass draws indexed without an index buffer")
		}
		indirect := r.buffers[c.ID]
		if indirect == 0 {
			return fmt.Errorf("a render pass draws indirectly from buffer %d, which does not exist", c.ID)
		}
		length := uint64(Msg(indirect, selMTLLength))
		if c.Offset%4 != 0 || c.Offset > length || length-c.Offset < 20 {
			return fmt.Errorf("indirect indexed draw offset %d exceeds buffer %d length %d", c.Offset, c.ID, length)
		}
		Msg(e, selDrawIndexedPrimitivesIndirect,
			uintptr(primitive), uintptr(ps.indexFormat), uintptr(ps.index), uintptr(ps.indexOffset), uintptr(indirect), uintptr(c.Offset))
	default:
		if ps.index == 0 {
			return fmt.Errorf("a render pass draws indexed without an index buffer")
		}
		count, instances, first, firstInstance := c.U0, uint32(1), c.U1, uint32(0)
		if c.Kind == driver.GPUCmdDrawIndexedInstanced {
			instances, first, firstInstance = c.U1, c.U2, c.U3
		}
		size := uint64(2)
		if ps.indexFormat == driver.GPUIndexUint32 {
			size = 4
		}
		offset := uint(ps.indexOffset + uint64(first)*size)
		if c.I0 == 0 && firstInstance == 0 {
			Msg(e, selDrawIndexedPrimitives,
				uintptr(primitive), uintptr(count), uintptr(ps.indexFormat), uintptr(ps.index), uintptr(offset), uintptr(instances))
		} else {
			Msg(e, selDrawIndexedPrimitivesBase,
				uintptr(primitive), uintptr(count), uintptr(ps.indexFormat), uintptr(ps.index), uintptr(offset), uintptr(instances), uintptr(int(c.I0)), uintptr(firstInstance))
		}
	}
	return nil
}

// bindGroups binds only the dirty bind groups' resources to the Metal slots
// the bound pipeline's shader gave their @group and @binding, honoring shader
// stage visibility and using offset-only updates when only dynamic offsets
// changed on an already-bound group.
func (r *gpuRender) bindGroups(ps *passState) {
	for dirty := ps.dirtyGroups; dirty != 0; {
		group := uint32(bits.TrailingZeros64(dirty))
		dirty &^= uint64(1) << group
		r.bindGroup(ps, group, ps.groups[group])
	}
	ps.dirtyGroups = 0
	if ps.dirtyExtra {
		for group, set := range ps.extraGroups {
			r.bindGroup(ps, group, set)
		}
		ps.dirtyExtra = false
	}
	r.bindBufferSizes(ps)
	ps.dirtyBufferSizes = false
}

func (r *gpuRender) bindBufferSizes(ps *passState) {
	if ps.pipeline == nil {
		return
	}
	if len(ps.pipeline.vertexBufferSizes.bindings) > 0 {
		r.bindStageBufferSizes(ps, driver.GPUStageVertex, ps.pipeline.vertexBufferSizes)
	}
	if ps.pipeline.fragment != 0 && len(ps.pipeline.fragmentBufferSizes.bindings) > 0 {
		r.bindStageBufferSizes(ps, driver.GPUStageFragment, ps.pipeline.fragmentBufferSizes)
	}
}

func (r *gpuRender) bindStageBufferSizes(ps *passState, stage driver.GPUShaderStageFlags, table gpuBufferSizeTable) {
	var stack [32]uint32
	sizes := stack[:0]
	if len(table.bindings) > len(stack) {
		sizes = make([]uint32, 0, len(table.bindings))
	}
	for _, s := range table.bindings {
		sizes = append(sizes, r.resolveBoundBufferSize(ps, s.Group, s.Binding))
	}
	r.encBindBufferSizes(ps.enc, stage, uint(table.slot), sizes)
}

func (r *gpuRender) resolveBoundBufferSize(ps *passState, group, binding uint32) uint32 {
	var set driver.GPUCommand
	if group < maxFastBindGroups {
		if ps.setGroups&(uint64(1)<<group) == 0 {
			return 0
		}
		set = ps.groups[group]
	} else {
		var ok bool
		set, ok = ps.extraGroups[group]
		if !ok {
			return 0
		}
	}
	g := r.groups[set.ID]
	if g == nil {
		return 0
	}
	for i := range g.entries {
		ge := &g.entries[i]
		if ge.entry.Binding != binding {
			continue
		}
		b := r.buffers[ge.entry.Buffer]
		if b == 0 {
			return 0
		}
		offset := ge.entry.Offset
		if ge.dynamicIndex >= 0 && ge.dynamicIndex < len(set.DynamicOffsets) {
			offset += uint64(set.DynamicOffsets[ge.dynamicIndex])
		}
		bufLen := r.bufferSize(ge.entry.Buffer, b)
		if bufLen > 0 {
			if offset >= bufLen {
				return 0
			}
			rem := bufLen - offset
			if ge.entry.Size > 0 && ge.entry.Size < rem {
				return uint32(ge.entry.Size)
			}
			return uint32(rem)
		}
		if ge.entry.Size > 0 {
			return uint32(ge.entry.Size)
		}
		return 0
	}
	return 0
}

func (r *gpuRender) bufferSize(id driver.GPUID, b objc.ID) uint64 {
	if sz, ok := r.bufferSizes[id]; ok {
		return sz
	}
	if r.bindRecorder == nil && r.bindSizesRecorder == nil && b != 0 {
		return uint64(Msg(b, selMTLLength))
	}
	return 0
}

func (r *gpuRender) encBindBufferSizes(e objc.ID, stage driver.GPUShaderStageFlags, slot uint, sizes []uint32) {
	if len(sizes) == 0 {
		return
	}
	if r.bindSizesRecorder != nil {
		r.bindSizesRecorder(stage, slot, append([]uint32(nil), sizes...))
		return
	}
	byteLen := uint(len(sizes) * 4)
	if stage&driver.GPUStageVertex != 0 {
		e.Send(selSetVertexBytesLengthAtIndex, unsafe.Pointer(&sizes[0]), byteLen, slot)
	}
	if stage&driver.GPUStageFragment != 0 {
		e.Send(selSetFragmentBytesLengthAtIndex, unsafe.Pointer(&sizes[0]), byteLen, slot)
	}
	runtime.KeepAlive(sizes)
}

func (r *gpuRender) bindGroup(ps *passState, group uint32, set driver.GPUCommand) {
	g := r.groups[set.ID]
	if g == nil {
		return
	}
	fast := group < maxFastBindGroups
	offsetOnly := fast && ps.boundIDs[group] == set.ID
	slots := ps.pipeline.slotsFor(group)
	if len(slots) == 0 {
		if fast {
			ps.boundIDs[group] = set.ID
		}
		return
	}
	hasFragment := ps.pipeline.fragment != 0
	e := ps.enc
	for i := range g.entries {
		ge := &g.entries[i]
		if offsetOnly && ge.dynamicIndex < 0 {
			continue
		}
		bindVertex := ge.visibility&driver.GPUStageVertex != 0
		bindFragment := hasFragment && ge.visibility&driver.GPUStageFragment != 0
		if !bindVertex && !bindFragment {
			continue
		}
		for _, s := range slots {
			if s.Group != group || s.Binding != ge.entry.Binding {
				continue
			}
			slotStage := s.Stage
			if slotStage == 0 {
				slotStage = driver.GPUStageVertex | driver.GPUStageFragment
			}
			bindV := bindVertex && slotStage&driver.GPUStageVertex != 0
			bindF := bindFragment && slotStage&driver.GPUStageFragment != 0
			if !bindV && !bindF {
				continue
			}
			switch s.Kind {
			case shaderir.BindingUniformBuffer, shaderir.BindingStorageBufferRead, shaderir.BindingStorageBufferReadWrite:
				b := r.buffers[ge.entry.Buffer]
				if b == 0 {
					continue
				}
				var dyn uint64
				if ge.dynamicIndex >= 0 && ge.dynamicIndex < len(set.DynamicOffsets) {
					dyn = uint64(set.DynamicOffsets[ge.dynamicIndex])
				}
				offset := uint(ge.entry.Offset + dyn)
				if offsetOnly {
					if bindV {
						r.encBind(e, gpuBindOp{kind: gpuBindVertexBufferOffset, offset: offset, slot: uint(s.Slot)})
					}
					if bindF {
						r.encBind(e, gpuBindOp{kind: gpuBindFragmentBufferOffset, offset: offset, slot: uint(s.Slot)})
					}
				} else {
					if bindV {
						r.encBind(e, gpuBindOp{kind: gpuBindVertexBuffer, obj: b, offset: offset, slot: uint(s.Slot)})
					}
					if bindF {
						r.encBind(e, gpuBindOp{kind: gpuBindFragmentBuffer, obj: b, offset: offset, slot: uint(s.Slot)})
					}
				}
			case shaderir.BindingTexture:
				if t := r.textures[ge.entry.Texture]; t != nil {
					if bindV {
						r.encBind(e, gpuBindOp{kind: gpuBindVertexTexture, obj: t.object, slot: uint(s.Slot)})
					}
					if bindF {
						r.encBind(e, gpuBindOp{kind: gpuBindFragmentTexture, obj: t.object, slot: uint(s.Slot)})
					}
				}
			case shaderir.BindingSampler:
				if sm := r.samplers[ge.entry.Sampler]; sm != 0 {
					if bindV {
						r.encBind(e, gpuBindOp{kind: gpuBindVertexSampler, obj: sm, slot: uint(s.Slot)})
					}
					if bindF {
						r.encBind(e, gpuBindOp{kind: gpuBindFragmentSampler, obj: sm, slot: uint(s.Slot)})
					}
				}
			}
		}
	}
	if fast {
		ps.boundIDs[group] = set.ID
	}
}

func (r *gpuRender) encBind(e objc.ID, op gpuBindOp) {
	if r.bindRecorder != nil {
		r.bindRecorder(op)
		return
	}
	switch op.kind {
	case gpuBindVertexBuffer:
		Msg(e, selSetVertexBufferOffsetAtIndex, uintptr(op.obj), uintptr(op.offset), uintptr(op.slot))
	case gpuBindFragmentBuffer:
		Msg(e, selSetFragmentBufferOffsetAtIndex, uintptr(op.obj), uintptr(op.offset), uintptr(op.slot))
	case gpuBindVertexBufferOffset:
		Msg(e, selSetVertexBufferOffsetOnly, uintptr(op.offset), uintptr(op.slot))
	case gpuBindFragmentBufferOffset:
		Msg(e, selSetFragmentBufferOffsetOnly, uintptr(op.offset), uintptr(op.slot))
	case gpuBindVertexTexture:
		Msg(e, selSetVertexTextureAtIndex, uintptr(op.obj), uintptr(op.slot))
	case gpuBindFragmentTexture:
		Msg(e, selSetFragmentTextureAtIndex, uintptr(op.obj), uintptr(op.slot))
	case gpuBindVertexSampler:
		Msg(e, selSetVertexSamplerStateAtIndex, uintptr(op.obj), uintptr(op.slot))
	case gpuBindFragmentSampler:
		Msg(e, selSetFragmentSamplerStateAtIndex, uintptr(op.obj), uintptr(op.slot))
	}
}

// present copies the surface into the layer's next drawable and presents it.
func (r *gpuRender) present(f *frameRun) {
	drawable := r.layer.Send(selNextDrawable)
	if drawable == 0 {
		return
	}
	target := drawable.Send(sel("texture"))
	w := min(uint(target.Send(sel("width"))), uint(r.surface.desc.Width))
	h := min(uint(target.Send(sel("height"))), uint(r.surface.desc.Height))
	if w > 0 && h > 0 {
		blit := f.commandBuffer().Send(sel("blitCommandEncoder"))
		blit.Send(sel("copyFromTexture:sourceSlice:sourceLevel:sourceOrigin:sourceSize:toTexture:destinationSlice:destinationLevel:destinationOrigin:"),
			r.surface.object, uint(0), uint(0), gpuOrigin{}, gpuOrigin{X: w, Y: h, Z: 1}, target, uint(0), uint(0), gpuOrigin{})
		blit.Send(sel("endEncoding"))
	}
	f.cb.Send(sel("presentDrawable:"), drawable)
}

// metalCommandBufferLostReason maps fatal Metal command buffer errors to a GPUDeviceLostReason.
func metalCommandBufferLostReason(errCode uintptr) (driver.GPUDeviceLostReason, bool) {
	switch errCode {
	case mtlCommandBufferErrorDeviceRemoved:
		return driver.GPULostDeviceRemoved, true
	case mtlCommandBufferErrorBlacklisted, mtlCommandBufferErrorTimeout:
		return driver.GPULostReset, true
	default:
		return driver.GPULostUnknown, false
	}
}

// handleCommandBufferError classifies a failed Metal command buffer error code,
// triggering device-loss teardown and recovery for fatal device/hang errors or
// emitting a non-fatal GPUEventError otherwise.
func (r *gpuRender) handleCommandBufferError(gen uint32, devGen uint64, errCode uintptr, msg string) {
	if reason, lost := metalCommandBufferLostReason(errCode); lost {
		notifyMetalDeviceLost(devGen, reason, msg)
		// Ensure standalone/unregistered test renders also recover idempotently.
		r.notifyDeviceLost(devGen, reason, msg)
		return
	}
	if r.emit == nil {
		return
	}
	code := driver.GPUErrorFailed
	if errCode == mtlCommandBufferErrorOutOfMemory {
		code = driver.GPUErrorOutOfMemory
	}
	r.emit(&driver.GPUEvent{Kind: driver.GPUEventError, Generation: gen, ErrorCode: code, Message: msg})
}

// commit commits cb, reporting any GPU failure or pass timings once the GPU finishes it, and runs done, when set, afterwards.
func (r *gpuRender) commit(cb objc.ID, done func(), sampleBuf metalSampleBuf, timedPasses []gpuTimedPass, stagingChunks []metalStagingChunk) {
	if len(timedPasses) == 0 && sampleBuf.buf != 0 {
		r.releaseSampleBuffer(sampleBuf)
		sampleBuf = metalSampleBuf{}
	}
	if cb == 0 {
		if sampleBuf.buf != 0 {
			r.releaseSampleBuffer(sampleBuf)
		}
		if len(stagingChunks) > 0 {
			r.releaseStagingChunks(stagingChunks)
		}
		if done != nil {
			done()
		}
		return
	}
	cb.Send(selRetain)
	gen, devGen, emit := r.generation.Load(), r.deviceGen, r.emit
	dev := r.device
	if dev != 0 {
		dev.Send(selRetain)
	}
	baseCPU, baseGPU := r.calCPU, r.calGPU
	r.inflight.Add(1)
	finish := sync.OnceFunc(func() {
		if dev != 0 {
			dev.Send(selRelease)
		}
		if sampleBuf.buf != 0 {
			r.releaseSampleBuffer(sampleBuf)
		}
		if len(stagingChunks) > 0 {
			r.releaseStagingChunks(stagingChunks)
		}
		if done != nil {
			done()
		}
		r.inflight.Done()
	})
	completed := objcblock.NewWithCleanup(func(_ objc.Block, buffer objc.ID) {
		defer finish()
		status := buffer.Send(sel("status"))
		if status == mtlCommandBufferStatusError {
			err := buffer.Send(sel("error"))
			var errCode uintptr
			if err != 0 {
				errCode = uintptr(err.Send(sel("code")))
			}
			r.handleCommandBufferError(gen, devGen, errCode, errorText(err))
			return
		}
		if status == mtlCommandBufferStatusCompleted && sampleBuf.buf != 0 && len(timedPasses) > 0 {
			var timings []driver.GPUPassTiming
			WithPool(func() {
				nowCPU, nowGPU := sampleMetalTimestampsFor(dev)
				timings = resolveMetalPassTimings(sampleBuf, timedPasses, baseCPU, baseGPU, nowCPU, nowGPU)
			})
			if len(timings) > 0 && emit != nil {
				emit(&driver.GPUEvent{Kind: driver.GPUEventPassTimings, Generation: gen, PassTimings: timings})
			}
		}
	}, finish)
	cb.Send(sel("addCompletedHandler:"), completed)
	completed.Release()
	cb.Send(sel("commit"))
	if r.last != 0 {
		r.last.Send(selRelease)
	}
	r.last = cb
}
