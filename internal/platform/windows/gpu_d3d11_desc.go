package windows

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"sync"
	"time"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/shaderir"
	"github.com/nsgo-dev/nsgo/internal/shaderir/hlsl"
)

// Direct3D 11 and DXGI constants used by the Windows GPU view backend. This file has no OS build constraint so descriptor mapping, constant-buffer alignment, HLSL pipeline compilation, and resource-lifecycle logic can be tested on every host platform.
const (
	// DXGI_FORMAT values (dxgiformat.h).
	dxgiFmtUnknown            uint32 = 0
	dxgiFmtR32G32B32A32Float  uint32 = 2
	dxgiFmtR32G32B32A32Uint   uint32 = 3
	dxgiFmtR32G32B32A32Sint   uint32 = 4
	dxgiFmtR32G32B32Float     uint32 = 6
	dxgiFmtR32G32B32Uint      uint32 = 7
	dxgiFmtR32G32B32Sint      uint32 = 8
	dxgiFmtR16G16B16A16Float  uint32 = 10
	dxgiFmtR32G32Float        uint32 = 16
	dxgiFmtR32G32Uint         uint32 = 17
	dxgiFmtR32G32Sint         uint32 = 18
	dxgiFmtR10G10B10A2Unorm   uint32 = 24
	dxgiFmtR8G8B8A8Unorm      uint32 = 28
	dxgiFmtR8G8B8A8UnormSRGB  uint32 = 29
	dxgiFmtR32Typeless        uint32 = 39
	dxgiFmtD32Float           uint32 = 40
	dxgiFmtR32Float           uint32 = 41
	dxgiFmtR32Uint            uint32 = 42
	dxgiFmtR32Sint            uint32 = 43
	dxgiFmtR24G8Typeless      uint32 = 44
	dxgiFmtD24UnormS8Uint     uint32 = 45
	dxgiFmtR24UnormX8Typeless uint32 = 46
	dxgiFmtR16G16Unorm        uint32 = 35
	dxgiFmtR8G8Unorm          uint32 = 49
	dxgiFmtR16Unorm           uint32 = 56
	dxgiFmtR16Uint            uint32 = 57
	dxgiFmtR8Unorm            uint32 = 61
	dxgiFmtB8G8R8A8Unorm      uint32 = 87
	dxgiFmtBC1Unorm           uint32 = 71
	dxgiFmtBC1UnormSRGB       uint32 = 72
	dxgiFmtBC3Unorm           uint32 = 77
	dxgiFmtBC3UnormSRGB       uint32 = 78
	dxgiFmtBC7Unorm           uint32 = 98
	dxgiFmtBC7UnormSRGB       uint32 = 99
	dxgiFmtNV12               uint32 = 103
	dxgiFmtP010               uint32 = 104

	// DXGI_COLOR_SPACE_TYPE values (dxgicommon.h).
	dxgiColorSpaceRGBFullG22NoneP709    uint32 = 0
	dxgiColorSpaceRGBFullG10NoneP709    uint32 = 10
	dxgiColorSpaceRGBFullG2084NoneP2020 uint32 = 12

	// D3D11_USAGE (d3d11.h).
	d3d11UsageDefault   uint32 = 0
	d3d11UsageImmutable uint32 = 1
	d3d11UsageDynamic   uint32 = 2
	d3d11UsageStaging   uint32 = 3

	// D3D11_BIND_FLAG (d3d11.h).
	d3d11BindVertexBuffer   uint32 = 0x1
	d3d11BindIndexBuffer    uint32 = 0x2
	d3d11BindConstantBuffer uint32 = 0x4
	d3d11BindShaderResource uint32 = 0x8
	d3d11BindRenderTarget   uint32 = 0x20
	d3d11BindDepthStencil   uint32 = 0x40

	// D3D11_CPU_ACCESS_FLAG (d3d11.h).
	d3d11CPUAccessWrite uint32 = 0x10000
	d3d11CPUAccessRead  uint32 = 0x20000

	// D3D11_RESOURCE_MISC_FLAG (d3d11.h).
	d3d11MiscTextureCube         uint32 = 0x4
	d3d11MiscDrawIndirectArgs    uint32 = 0x10
	d3d11MiscBufferAllowRawViews uint32 = 0x20
	d3d11MiscSharedKeyedMutex    uint32 = 0x100
	d3d11MiscSharedNTHandle      uint32 = 0x800

	// IDXGIKeyedMutex::AcquireSync's success codes besides S_OK (WAIT_TIMEOUT, WAIT_ABANDONED), and how long a frame waits for an imported texture's key.
	d3dKeyedMutexWaitTimeout      uint32 = 0x102
	d3dKeyedMutexWaitAbandoned    uint32 = 0x80
	d3dKeyedMutexAcquireTimeoutMS        = 100

	// D3D11_MAP (d3d11.h).
	d3d11MapRead uint32 = 1

	// D3D11_INPUT_CLASSIFICATION (d3d11.h).
	d3d11InputPerVertexData   uint32 = 0
	d3d11InputPerInstanceData uint32 = 1

	// D3D11_SRV_DIMENSION (d3d11.h).
	d3d11SRVDimTexture2D      uint32 = 4
	d3d11SRVDimTexture2DArray uint32 = 5
	d3d11SRVDimTexture2DMS    uint32 = 6
	d3d11SRVDimTexture3D      uint32 = 8
	d3d11SRVDimTextureCube    uint32 = 9
	d3d11SRVDimBufferEx       uint32 = 11

	// D3D11_BUFFEREX_SRV_FLAG (d3d11.h).
	d3d11BufferExSRVFlagRaw uint32 = 0x1

	// D3D11_RTV_DIMENSION (d3d11.h).
	d3d11RTVDimTexture2D      uint32 = 4
	d3d11RTVDimTexture2DArray uint32 = 5
	d3d11RTVDimTexture2DMS    uint32 = 6
	d3d11RTVDimTexture3D      uint32 = 8

	// D3D11_DSV_DIMENSION (d3d11.h).
	d3d11DSVDimTexture2D      uint32 = 3
	d3d11DSVDimTexture2DArray uint32 = 4
	d3d11DSVDimTexture2DMS    uint32 = 5

	// D3D11_TEXTURE_ADDRESS_MODE (d3d11.h).
	d3d11AddressWrap   uint32 = 1
	d3d11AddressMirror uint32 = 2
	d3d11AddressClamp  uint32 = 3

	// D3D11_COMPARISON_FUNC (d3d11.h).
	d3d11CompareNever        uint32 = 1
	d3d11CompareLess         uint32 = 2
	d3d11CompareEqual        uint32 = 3
	d3d11CompareLessEqual    uint32 = 4
	d3d11CompareGreater      uint32 = 5
	d3d11CompareNotEqual     uint32 = 6
	d3d11CompareGreaterEqual uint32 = 7
	d3d11CompareAlways       uint32 = 8

	// D3D11_FILL_MODE (d3d11.h).
	d3d11FillSolid uint32 = 3

	// D3D11_CULL_MODE (d3d11.h).
	d3d11CullNone  uint32 = 1
	d3d11CullFront uint32 = 2
	d3d11CullBack  uint32 = 3

	// D3D11_DEPTH_WRITE_MASK (d3d11.h).
	d3d11DepthWriteMaskZero uint32 = 0
	d3d11DepthWriteMaskAll  uint32 = 1

	// D3D11_STENCIL_OP (d3d11.h).
	d3d11StencilOpKeep uint32 = 1

	// D3D11_BLEND (d3d11.h).
	d3d11BlendZero           uint32 = 1
	d3d11BlendOne            uint32 = 2
	d3d11BlendSrcColor       uint32 = 3
	d3d11BlendInvSrcColor    uint32 = 4
	d3d11BlendSrcAlpha       uint32 = 5
	d3d11BlendInvSrcAlpha    uint32 = 6
	d3d11BlendDestAlpha      uint32 = 7
	d3d11BlendInvDestAlpha   uint32 = 8
	d3d11BlendDestColor      uint32 = 9
	d3d11BlendInvDestColor   uint32 = 10
	d3d11BlendBlendFactor    uint32 = 14
	d3d11BlendInvBlendFactor uint32 = 15

	// D3D11_BLEND_OP (d3d11.h).
	d3d11BlendOpAdd         uint32 = 1
	d3d11BlendOpSubtract    uint32 = 2
	d3d11BlendOpRevSubtract uint32 = 3
	d3d11BlendOpMin         uint32 = 4
	d3d11BlendOpMax         uint32 = 5

	// D3D11_PRIMITIVE_TOPOLOGY (d3dcommon.h).
	d3d11TopologyPointList     uint32 = 1
	d3d11TopologyLineList      uint32 = 2
	d3d11TopologyLineStrip     uint32 = 3
	d3d11TopologyTriangleList  uint32 = 4
	d3d11TopologyTriangleStrip uint32 = 5

	// D3D11_CLEAR_FLAG (d3d11.h).
	d3d11ClearDepth   uint32 = 0x1
	d3d11ClearStencil uint32 = 0x2

	// Constant buffer alignment and limit in Direct3D 11.
	d3d11ConstantBufferAlign   uint64 = 16
	d3d11MaxConstantBufferSize uint64 = 65536

	// Device-removed / out-of-memory HRESULT codes.
	dxgiHRErrDeviceRemoved         uint32 = 0x887A0005
	dxgiHRErrDeviceHung            uint32 = 0x887A0006
	dxgiHRErrDeviceReset           uint32 = 0x887A0007
	dxgiHRErrDriverInternalError   uint32 = 0x887A0020
	d2dHRErrRecreateTarget         uint32 = 0x8899000C
	winHRErrOutOfMemory            uint32 = 0x8007000E
	d3d11MaxSimultaneousRenderTgts        = 8
)

// d3d11BufferDesc matches D3D11_BUFFER_DESC (24 bytes).
type d3d11BufferDesc struct {
	byteWidth           uint32
	usage               uint32
	bindFlags           uint32
	cpuAccessFlags      uint32
	miscFlags           uint32
	structureByteStride uint32
}

// d3d11Texture2DDesc matches D3D11_TEXTURE2D_DESC (44 bytes).
type d3d11Texture2DDesc struct {
	width, height, mipLevels, arraySize, format uint32
	sampleCount, sampleQuality                  uint32
	usage, bindFlags, cpuAccess, misc           uint32
}

// d3d11Texture3DDesc matches D3D11_TEXTURE3D_DESC (36 bytes).
type d3d11Texture3DDesc struct {
	width, height, depth, mipLevels, format uint32
	usage, bindFlags, cpuAccess, misc       uint32
}

// d3d11SRVDesc matches D3D11_SHADER_RESOURCE_VIEW_DESC (24 bytes).
type d3d11SRVDesc struct {
	format         uint32
	viewDimension  uint32
	u0, u1, u2, u3 uint32
}

// d3d11RTVDesc matches D3D11_RENDER_TARGET_VIEW_DESC (20 bytes).
type d3d11RTVDesc struct {
	format        uint32
	viewDimension uint32
	u0, u1, u2    uint32
}

// d3d11DSVDesc matches D3D11_DEPTH_STENCIL_VIEW_DESC (24 bytes).
type d3d11DSVDesc struct {
	format        uint32
	viewDimension uint32
	flags         uint32
	u0, u1, u2    uint32
}

// d3d11SamplerDesc matches D3D11_SAMPLER_DESC (52 bytes).
type d3d11SamplerDesc struct {
	filter         uint32
	addressU       uint32
	addressV       uint32
	addressW       uint32
	mipLODBias     float32
	maxAnisotropy  uint32
	comparisonFunc uint32
	borderColor    [4]float32
	minLOD         float32
	maxLOD         float32
}

// d3d11RasterizerDesc matches D3D11_RASTERIZER_DESC (40 bytes).
type d3d11RasterizerDesc struct {
	fillMode              uint32
	cullMode              uint32
	frontCounterClockwise int32
	depthBias             int32
	depthBiasClamp        float32
	slopeScaledDepthBias  float32
	depthClipEnable       int32
	scissorEnable         int32
	multisampleEnable     int32
	antialiasedLineEnable int32
}

// d3d11DepthStencilOpDesc matches D3D11_DEPTH_STENCILOP_DESC (16 bytes).
type d3d11DepthStencilOpDesc struct {
	stencilFailOp      uint32
	stencilDepthFailOp uint32
	stencilPassOp      uint32
	stencilFunc        uint32
}

// d3d11DepthStencilDesc matches D3D11_DEPTH_STENCIL_DESC (52 bytes).
type d3d11DepthStencilDesc struct {
	depthEnable      int32
	depthWriteMask   uint32
	depthFunc        uint32
	stencilEnable    int32
	stencilReadMask  uint8
	stencilWriteMask uint8
	_                [2]byte
	frontFace        d3d11DepthStencilOpDesc
	backFace         d3d11DepthStencilOpDesc
}

// d3d11RenderTargetBlendDesc matches D3D11_RENDER_TARGET_BLEND_DESC (32 bytes).
type d3d11RenderTargetBlendDesc struct {
	blendEnable           int32
	srcBlend              uint32
	destBlend             uint32
	blendOp               uint32
	srcBlendAlpha         uint32
	destBlendAlpha        uint32
	blendOpAlpha          uint32
	renderTargetWriteMask uint8
	_                     [3]byte
}

// d3d11BlendDesc matches D3D11_BLEND_DESC (264 bytes).
type d3d11BlendDesc struct {
	alphaToCoverageEnable  int32
	independentBlendEnable int32
	renderTarget           [8]d3d11RenderTargetBlendDesc
}

// d3d11Box matches D3D11_BOX (24 bytes).
type d3d11Box struct {
	left, top, front, right, bottom, back uint32
}

// d3d11Viewport matches D3D11_VIEWPORT (24 bytes).
type d3d11Viewport struct {
	x, y, w, h, minDepth, maxDepth float32
}

// d3d11Rect matches D3D11_RECT / Win32 RECT (16 bytes).
type d3d11Rect struct {
	left, top, right, bottom int32
}

// d3dInputElementSpec is the portable specification of a D3D11_INPUT_ELEMENT_DESC.
type d3dInputElementSpec struct {
	semanticName         string
	semanticIndex        uint32
	format               uint32
	inputSlot            uint32
	alignedByteOffset    uint32
	inputSlotClass       uint32
	instanceDataStepRate uint32
}

// d3d11Limits returns Direct3D 11 Feature Level 11_0 device limits.
func d3d11Limits() driver.GPULimits {
	return driver.GPULimits{
		MaxTextureDimension2D:     16384,
		MaxTextureDimension3D:     2048,
		MaxBufferSize:             256 << 20,
		MaxUniformBufferSize:      d3d11MaxConstantBufferSize,
		MaxBindGroups:             4,
		MaxVertexBuffers:          8,
		MaxVertexAttributes:       16,
		MinUniformBufferAlignment: 256,
	}
}

// d3d11Features returns the Stage 1 optional GPU features enabled on D3D11.
func d3d11Features() driver.GPUFeatures {
	return driver.GPUFeatures{
		StorageBuffers: false,
		Compute:        false,
		MSAA4x:         true,
		Depth32Float:   true,
		Anisotropy:     true,
		// ID3D11Device1::OpenSharedResource1, which every Windows 10 device has.
		ImportD3D11Shared:    true,
		Texture3D:            true,
		TextureCompressionBC: true,
	}
}

// dxgiVendorName maps a PCI vendor ID from DXGI_ADAPTER_DESC to a vendor name.
func dxgiVendorName(vendorID uint32) string {
	switch vendorID {
	case 0:
		return ""
	case 0x10DE:
		return "NVIDIA"
	case 0x1002, 0x1022:
		return "AMD"
	case 0x8086:
		return "Intel"
	case 0x1414:
		return "Microsoft"
	case 0x5143, 0x4D4F:
		return "Qualcomm"
	case 0x13B5:
		return "ARM"
	case 0x106B:
		return "Apple"
	default:
		return fmt.Sprintf("0x%04x", vendorID)
	}
}

// d3dExternalViewFormat returns the SRV format that samples plane of a shared texture in DXGI format texFmt as the plane format want, or dxgiFmtUnknown if the texture has no such plane.
func d3dExternalViewFormat(texFmt uint32, plane uint32, want driver.GPUTextureFormat) uint32 {
	var view uint32
	switch texFmt {
	case dxgiFmtNV12:
		view = [2]uint32{dxgiFmtR8Unorm, dxgiFmtR8G8Unorm}[min(plane, 1)]
	case dxgiFmtP010:
		view = [2]uint32{dxgiFmtR16Unorm, dxgiFmtR16G16Unorm}[min(plane, 1)]
	case dxgiFmtR8Unorm, dxgiFmtR8G8Unorm, dxgiFmtR16Unorm, dxgiFmtR16G16Unorm, dxgiFmtR8G8B8A8Unorm, dxgiFmtB8G8R8A8Unorm:
		if plane != 0 {
			return dxgiFmtUnknown
		}
		view = texFmt
	default:
		return dxgiFmtUnknown
	}
	if d3dPlaneFormat(want) != view {
		return dxgiFmtUnknown
	}
	return view
}

// d3dExternalSRVDescriptor validates that the shared texture td has the plane ext imports, at its size and format, and returns the SRV that samples it.
func d3dExternalSRVDescriptor(td d3d11Texture2DDesc, ext driver.GPUExternalTextureDesc) (d3d11SRVDesc, error) {
	if td.arraySize != 1 || td.sampleCount > 1 {
		return d3d11SRVDesc{}, fmt.Errorf("d3d11: imported texture must be a single-sampled 2D texture, not an array of %d or %d samples", td.arraySize, td.sampleCount)
	}
	if td.bindFlags&d3d11BindShaderResource == 0 {
		return d3d11SRVDesc{}, errors.New("d3d11: imported texture lacks D3D11_BIND_SHADER_RESOURCE")
	}
	if ext.KeyedMutex && td.misc&d3d11MiscSharedKeyedMutex == 0 {
		return d3d11SRVDesc{}, errors.New("d3d11: imported texture has no keyed mutex (D3D11_RESOURCE_MISC_SHARED_KEYEDMUTEX)")
	}
	view := d3dExternalViewFormat(td.format, ext.Plane, ext.Format)
	if view == dxgiFmtUnknown {
		return d3d11SRVDesc{}, fmt.Errorf("d3d11: plane %d of a DXGI format %d texture cannot be sampled as %s", ext.Plane, td.format, ext.Format)
	}
	if w, h := d3dExternalPlaneSize(td.format, ext.Plane, td.width, td.height); w != ext.Width || h != ext.Height {
		return d3d11SRVDesc{}, fmt.Errorf("d3d11: plane %d of the imported texture is %dx%d, not %dx%d", ext.Plane, w, h, ext.Width, ext.Height)
	}
	// Texture2D SRV: MostDetailedMip 0, MipLevels 1.
	return d3d11SRVDesc{format: view, viewDimension: d3d11SRVDimTexture2D, u0: 0, u1: 1}, nil
}

// d3dPlaneFormat is the DXGI format of an imported plane in format f.
func d3dPlaneFormat(f driver.GPUTextureFormat) uint32 {
	switch f {
	case driver.GPUFormatR8Unorm:
		return dxgiFmtR8Unorm
	case driver.GPUFormatRG8Unorm:
		return dxgiFmtR8G8Unorm
	case driver.GPUFormatR16Unorm:
		return dxgiFmtR16Unorm
	case driver.GPUFormatRG16Unorm:
		return dxgiFmtR16G16Unorm
	case driver.GPUFormatRGBA8Unorm:
		return dxgiFmtR8G8B8A8Unorm
	case driver.GPUFormatBGRA8Unorm:
		return dxgiFmtB8G8R8A8Unorm
	default:
		return dxgiFmtUnknown
	}
}

// d3dExternalPlaneSize is the size in texels of plane of a texture of width x height in DXGI format texFmt: the chroma plane of NV12 and P010 is half the size, rounded up.
func d3dExternalPlaneSize(texFmt, plane, width, height uint32) (uint32, uint32) {
	if plane == 1 && (texFmt == dxgiFmtNV12 || texFmt == dxgiFmtP010) {
		return (width + 1) / 2, (height + 1) / 2
	}
	return width, height
}

// d3dAlignConstantBufferSize rounds size up to a 16-byte multiple (min 16), matching Direct3D 11's D3D11_BIND_CONSTANT_BUFFER ByteWidth requirement.
func d3dAlignConstantBufferSize(size uint64) uint32 {
	if size < d3d11ConstantBufferAlign {
		return uint32(d3d11ConstantBufferAlign)
	}
	aligned := min((size+(d3d11ConstantBufferAlign-1))&^(d3d11ConstantBufferAlign-1), d3d11MaxConstantBufferSize)
	return uint32(aligned)
}

// d3dBufferDescriptor maps a driver.GPUBufferDesc to one or two D3D11_BUFFER_DESC structs. Direct3D 11 forbids combining D3D11_BIND_CONSTANT_BUFFER with any other bind flag, so when Usage includes Uniform alongside Vertex/Index/Storage, a separate 16-byte-aligned constant-buffer descriptor is returned in cbDesc.
func d3dBufferDescriptor(desc driver.GPUBufferDesc) (mainDesc d3d11BufferDesc, hasCB bool, cbDesc d3d11BufferDesc) {
	size := desc.Size
	if size == 0 {
		size = uint64(len(desc.Data))
	}
	if size == 0 {
		size = 16
	}
	var nonCBBind uint32
	if desc.Usage&driver.GPUBufferVertex != 0 {
		nonCBBind |= d3d11BindVertexBuffer
	}
	if desc.Usage&driver.GPUBufferIndex != 0 {
		nonCBBind |= d3d11BindIndexBuffer
	}
	var misc uint32
	if desc.Usage&driver.GPUBufferStorage != 0 {
		nonCBBind |= d3d11BindShaderResource
		// Storage buffers can be bound with different WGSL element types,
		// so the SRV exposes words rather than a fixed structure stride.
		misc |= d3d11MiscBufferAllowRawViews
		size = (size + 3) &^ 3
	}
	if desc.Usage&driver.GPUBufferIndirect != 0 {
		misc |= d3d11MiscDrawIndirectArgs
		size = (size + 3) &^ 3
	}
	isUniform := desc.Usage&driver.GPUBufferUniform != 0
	if isUniform {
		cbDesc = d3d11BufferDesc{
			byteWidth: d3dAlignConstantBufferSize(size),
			usage:     d3d11UsageDefault,
			bindFlags: d3d11BindConstantBuffer,
		}
		if nonCBBind == 0 && misc == 0 {
			return cbDesc, true, cbDesc
		}
		// Combined Uniform + other bind or misc flags: create both main and shadow CB.
		mainDesc = d3d11BufferDesc{
			byteWidth: uint32(size),
			usage:     d3d11UsageDefault,
			bindFlags: nonCBBind,
			miscFlags: misc,
		}
		return mainDesc, true, cbDesc
	}
	// Copy-only buffers still need a valid bind flag or staging usage in D3D11; vertex buffer is accepted universally for D3D11_USAGE_DEFAULT copy buffers. Indirect-argument buffers explicitly allow BindFlags == 0.
	if nonCBBind == 0 && misc&d3d11MiscDrawIndirectArgs == 0 {
		nonCBBind = d3d11BindVertexBuffer
	}
	mainDesc = d3d11BufferDesc{
		byteWidth: uint32(size),
		usage:     d3d11UsageDefault,
		bindFlags: nonCBBind,
		miscFlags: misc,
	}
	return mainDesc, false, d3d11BufferDesc{}
}

func d3dRawBufferSRV(byteWidth uint32) d3d11SRVDesc {
	return d3d11SRVDesc{
		format:        dxgiFmtR32Typeless,
		viewDimension: d3d11SRVDimBufferEx,
		u1:            byteWidth / 4, // NumElements counts 32-bit words.
		u2:            d3d11BufferExSRVFlagRaw,
	}
}

// d3dTextureFormats maps a driver.GPUTextureFormat to DXGI formats for the underlying Texture2D resource and its SRV, RTV, and DSV views. Depth formats that are also sampled use a typeless resource format so both DSV and SRV can be created on the same ID3D11Texture2D.
func d3dTextureFormats(f driver.GPUTextureFormat, sampled bool) (texFmt, srvFmt, rtvFmt, dsvFmt uint32) {
	switch f {
	case driver.GPUFormatRGBA8Unorm:
		return dxgiFmtR8G8B8A8Unorm, dxgiFmtR8G8B8A8Unorm, dxgiFmtR8G8B8A8Unorm, dxgiFmtUnknown
	case driver.GPUFormatRGBA8UnormSRGB:
		return dxgiFmtR8G8B8A8UnormSRGB, dxgiFmtR8G8B8A8UnormSRGB, dxgiFmtR8G8B8A8UnormSRGB, dxgiFmtUnknown
	case driver.GPUFormatBGRA8Unorm:
		return dxgiFmtB8G8R8A8Unorm, dxgiFmtB8G8R8A8Unorm, dxgiFmtB8G8R8A8Unorm, dxgiFmtUnknown
	case driver.GPUFormatRG8Unorm:
		return dxgiFmtR8G8Unorm, dxgiFmtR8G8Unorm, dxgiFmtR8G8Unorm, dxgiFmtUnknown
	case driver.GPUFormatR8Unorm:
		return dxgiFmtR8Unorm, dxgiFmtR8Unorm, dxgiFmtR8Unorm, dxgiFmtUnknown
	case driver.GPUFormatRGBA16Float:
		return dxgiFmtR16G16B16A16Float, dxgiFmtR16G16B16A16Float, dxgiFmtR16G16B16A16Float, dxgiFmtUnknown
	case driver.GPUFormatRGB10A2Unorm:
		return dxgiFmtR10G10B10A2Unorm, dxgiFmtR10G10B10A2Unorm, dxgiFmtR10G10B10A2Unorm, dxgiFmtUnknown
	case driver.GPUFormatBC1RGBAUnorm:
		return dxgiFmtBC1Unorm, dxgiFmtBC1Unorm, dxgiFmtUnknown, dxgiFmtUnknown
	case driver.GPUFormatBC1RGBAUnormSRGB:
		return dxgiFmtBC1UnormSRGB, dxgiFmtBC1UnormSRGB, dxgiFmtUnknown, dxgiFmtUnknown
	case driver.GPUFormatBC3RGBAUnorm:
		return dxgiFmtBC3Unorm, dxgiFmtBC3Unorm, dxgiFmtUnknown, dxgiFmtUnknown
	case driver.GPUFormatBC3RGBAUnormSRGB:
		return dxgiFmtBC3UnormSRGB, dxgiFmtBC3UnormSRGB, dxgiFmtUnknown, dxgiFmtUnknown
	case driver.GPUFormatBC7RGBAUnorm:
		return dxgiFmtBC7Unorm, dxgiFmtBC7Unorm, dxgiFmtUnknown, dxgiFmtUnknown
	case driver.GPUFormatBC7RGBAUnormSRGB:
		return dxgiFmtBC7UnormSRGB, dxgiFmtBC7UnormSRGB, dxgiFmtUnknown, dxgiFmtUnknown
	case driver.GPUFormatDepth32Float, driver.GPUFormatDepth24Plus:
		if sampled {
			return dxgiFmtR32Typeless, dxgiFmtR32Float, dxgiFmtUnknown, dxgiFmtD32Float
		}
		return dxgiFmtD32Float, dxgiFmtUnknown, dxgiFmtUnknown, dxgiFmtD32Float
	case driver.GPUFormatDepth24PlusStencil8:
		if sampled {
			return dxgiFmtR24G8Typeless, dxgiFmtR24UnormX8Typeless, dxgiFmtUnknown, dxgiFmtD24UnormS8Uint
		}
		return dxgiFmtD24UnormS8Uint, dxgiFmtUnknown, dxgiFmtUnknown, dxgiFmtD24UnormS8Uint
	default:
		return dxgiFmtR8G8B8A8Unorm, dxgiFmtR8G8B8A8Unorm, dxgiFmtR8G8B8A8Unorm, dxgiFmtUnknown
	}
}

// d3dTexture2DDescriptor builds D3D11_TEXTURE2D_DESC plus optional SRV, RTV, and DSV view descriptors for a driver.GPUTextureDesc.
func d3dTexture2DDescriptor(desc driver.GPUTextureDesc) (d3d11Texture2DDesc, d3d11SRVDesc, d3d11RTVDesc, d3d11DSVDesc) {
	mipLevels := max(desc.MipLevels, 1)
	arraySize := max(desc.Layers, 1)
	if desc.Dimension == driver.GPUDimCube && arraySize < 6 {
		arraySize = 6
	}
	samples := uint32(max(desc.SampleCount, 1))
	sampled := desc.Usage&driver.GPUTextureSampled != 0
	isDepth := desc.Format.IsDepth()

	texFmt, srvFmt, rtvFmt, dsvFmt := d3dTextureFormats(desc.Format, sampled)

	var bindFlags, misc uint32
	if sampled {
		bindFlags |= d3d11BindShaderResource
	}
	if desc.Usage&driver.GPUTextureRenderAttachment != 0 {
		if isDepth {
			bindFlags |= d3d11BindDepthStencil
		} else {
			bindFlags |= d3d11BindRenderTarget
		}
	}
	if desc.Dimension == driver.GPUDimCube {
		misc |= d3d11MiscTextureCube
	}

	td := d3d11Texture2DDesc{
		width:       max(desc.Width, 1),
		height:      max(desc.Height, 1),
		mipLevels:   mipLevels,
		arraySize:   arraySize,
		format:      texFmt,
		sampleCount: samples,
		usage:       d3d11UsageDefault,
		bindFlags:   bindFlags,
		misc:        misc,
	}

	var srv d3d11SRVDesc
	if sampled && srvFmt != dxgiFmtUnknown {
		srv.format = srvFmt
		switch {
		case samples > 1:
			srv.viewDimension = d3d11SRVDimTexture2DMS
		case desc.Dimension == driver.GPUDim3D:
			srv.viewDimension = d3d11SRVDimTexture3D
			srv.u0 = 0
			srv.u1 = mipLevels
		case desc.Dimension == driver.GPUDimCube:
			srv.viewDimension = d3d11SRVDimTextureCube
			srv.u0 = 0
			srv.u1 = mipLevels
		case desc.Dimension == driver.GPUDim2DArray || arraySize > 1:
			srv.viewDimension = d3d11SRVDimTexture2DArray
			srv.u0 = 0
			srv.u1 = mipLevels
			srv.u2 = 0
			srv.u3 = arraySize
		default:
			srv.viewDimension = d3d11SRVDimTexture2D
			srv.u0 = 0
			srv.u1 = mipLevels
		}
	}

	var rtv d3d11RTVDesc
	if desc.Usage&driver.GPUTextureRenderAttachment != 0 && !isDepth && rtvFmt != dxgiFmtUnknown {
		if desc.Dimension == driver.GPUDim3D {
			rtv = d3d11RTVDesc{format: rtvFmt, viewDimension: d3d11RTVDimTexture3D, u0: 0, u1: 0, u2: max(desc.Depth, 1)}
		} else {
			rtv = d3dRTVDescriptorForSlice(rtvFmt, samples, arraySize, 0, 0)
		}
	}

	var dsv d3d11DSVDesc
	if desc.Usage&driver.GPUTextureRenderAttachment != 0 && isDepth && dsvFmt != dxgiFmtUnknown {
		dsv.format = dsvFmt
		switch {
		case samples > 1:
			dsv.viewDimension = d3d11DSVDimTexture2DMS
		case arraySize > 1:
			dsv.viewDimension = d3d11DSVDimTexture2DArray
			dsv.u0 = 0
			dsv.u1 = 0
			dsv.u2 = 1
		default:
			dsv.viewDimension = d3d11DSVDimTexture2D
			dsv.u0 = 0
		}
	}

	return td, srv, rtv, dsv
}

// d3dTexture3DDescriptor builds D3D11_TEXTURE3D_DESC plus optional SRV and RTV view descriptors for a Dim3D texture.
func d3dTexture3DDescriptor(desc driver.GPUTextureDesc) (d3d11Texture3DDesc, d3d11SRVDesc, d3d11RTVDesc) {
	mipLevels := max(desc.MipLevels, 1)
	depth := max(desc.Depth, 1)
	sampled := desc.Usage&driver.GPUTextureSampled != 0
	texFmt, srvFmt, rtvFmt, _ := d3dTextureFormats(desc.Format, sampled)
	var bindFlags uint32
	if sampled {
		bindFlags |= d3d11BindShaderResource
	}
	if desc.Usage&driver.GPUTextureRenderAttachment != 0 {
		bindFlags |= d3d11BindRenderTarget
	}
	td := d3d11Texture3DDesc{
		width:     max(desc.Width, 1),
		height:    max(desc.Height, 1),
		depth:     depth,
		mipLevels: mipLevels,
		format:    texFmt,
		usage:     d3d11UsageDefault,
		bindFlags: bindFlags,
	}
	var srv d3d11SRVDesc
	if sampled && srvFmt != dxgiFmtUnknown {
		srv = d3d11SRVDesc{
			format:        srvFmt,
			viewDimension: d3d11SRVDimTexture3D,
			u0:            0,
			u1:            mipLevels,
		}
	}
	var rtv d3d11RTVDesc
	if desc.Usage&driver.GPUTextureRenderAttachment != 0 && rtvFmt != dxgiFmtUnknown {
		rtv = d3d11RTVDesc{
			format:        rtvFmt,
			viewDimension: d3d11RTVDimTexture3D,
			u0:            0,
			u1:            0,
			u2:            depth,
		}
	}
	return td, srv, rtv
}

// d3dRTVDescriptorForSlice builds a D3D11_RENDER_TARGET_VIEW_DESC for a given mip level and array slice.
func d3dRTVDescriptorForSlice(rtvFmt, samples, arraySize, mipLevel, arrayLayer uint32) d3d11RTVDesc {
	rtv := d3d11RTVDesc{format: rtvFmt}
	switch {
	case samples > 1:
		rtv.viewDimension = d3d11RTVDimTexture2DMS
	case arraySize > 1:
		rtv.viewDimension = d3d11RTVDimTexture2DArray
		rtv.u0 = mipLevel
		rtv.u1 = arrayLayer
		rtv.u2 = 1
	default:
		rtv.viewDimension = d3d11RTVDimTexture2D
		rtv.u0 = mipLevel
	}
	return rtv
}

// d3dVertexFormatDXGI maps a GPUVertexFormat to DXGI_FORMAT.
func d3dVertexFormatDXGI(f driver.GPUVertexFormat) uint32 {
	switch f {
	case driver.GPUVertexFloat32:
		return dxgiFmtR32Float
	case driver.GPUVertexFloat32x2:
		return dxgiFmtR32G32Float
	case driver.GPUVertexFloat32x3:
		return dxgiFmtR32G32B32Float
	case driver.GPUVertexFloat32x4:
		return dxgiFmtR32G32B32A32Float
	case driver.GPUVertexSint32:
		return dxgiFmtR32Sint
	case driver.GPUVertexSint32x2:
		return dxgiFmtR32G32Sint
	case driver.GPUVertexSint32x3:
		return dxgiFmtR32G32B32Sint
	case driver.GPUVertexSint32x4:
		return dxgiFmtR32G32B32A32Sint
	case driver.GPUVertexUint32:
		return dxgiFmtR32Uint
	case driver.GPUVertexUint32x2:
		return dxgiFmtR32G32Uint
	case driver.GPUVertexUint32x3:
		return dxgiFmtR32G32B32Uint
	case driver.GPUVertexUint32x4:
		return dxgiFmtR32G32B32A32Uint
	case driver.GPUVertexUnorm8x4:
		return dxgiFmtR8G8B8A8Unorm
	default:
		return dxgiFmtUnknown
	}
}

// d3dBuildInputElements converts pipeline vertex buffer layouts into D3D11 input-element specs (matching hlsl.CompilePipeline's TEXCOORD<Location> vertex input semantics) and per-slot vertex buffer strides.
func d3dBuildInputElements(layouts []driver.GPUVertexBufferLayout) ([]d3dInputElementSpec, []uint32) {
	strides := make([]uint32, len(layouts))
	var elements []d3dInputElementSpec
	for slot, vb := range layouts {
		strides[slot] = uint32(vb.Stride)
		slotClass := d3d11InputPerVertexData
		stepRate := uint32(0)
		if vb.StepMode == driver.GPUStepInstance {
			slotClass = d3d11InputPerInstanceData
			stepRate = 1
		}
		for _, attr := range vb.Attributes {
			elements = append(elements, d3dInputElementSpec{
				semanticName:         "TEXCOORD",
				semanticIndex:        attr.Location,
				format:               d3dVertexFormatDXGI(attr.Format),
				inputSlot:            uint32(slot),
				alignedByteOffset:    uint32(attr.Offset),
				inputSlotClass:       slotClass,
				instanceDataStepRate: stepRate,
			})
		}
	}
	return elements, strides
}

// d3dAddressMode maps a GPUAddressMode to D3D11_TEXTURE_ADDRESS_MODE.
func d3dAddressMode(m driver.GPUAddressMode) uint32 {
	switch m {
	case driver.GPUAddressRepeat:
		return d3d11AddressWrap
	case driver.GPUAddressMirrorRepeat:
		return d3d11AddressMirror
	default:
		return d3d11AddressClamp
	}
}

// d3dCompareFunc maps a GPUCompareFunc to D3D11_COMPARISON_FUNC.
func d3dCompareFunc(c driver.GPUCompareFunc) uint32 {
	switch c {
	case driver.GPUCompareNever:
		return d3d11CompareNever
	case driver.GPUCompareLess:
		return d3d11CompareLess
	case driver.GPUCompareEqual:
		return d3d11CompareEqual
	case driver.GPUCompareLessEqual:
		return d3d11CompareLessEqual
	case driver.GPUCompareGreater:
		return d3d11CompareGreater
	case driver.GPUCompareNotEqual:
		return d3d11CompareNotEqual
	case driver.GPUCompareGreaterEqual:
		return d3d11CompareGreaterEqual
	case driver.GPUCompareAlways:
		return d3d11CompareAlways
	default:
		return d3d11CompareNever
	}
}

// d3dSamplerDescriptor builds a D3D11_SAMPLER_DESC from driver.GPUSamplerDesc.
func d3dSamplerDescriptor(desc driver.GPUSamplerDesc) d3d11SamplerDesc {
	var filter uint32
	maxAniso := uint32(desc.MaxAnisotropy)
	if maxAniso > 1 {
		filter = 0x55 // D3D11_FILTER_ANISOTROPIC
		if maxAniso > 16 {
			maxAniso = 16
		}
	} else {
		maxAniso = 1
		if desc.MinFilter == driver.GPUFilterLinear {
			filter |= 0x10
		}
		if desc.MagFilter == driver.GPUFilterLinear {
			filter |= 0x04
		}
		if desc.MipmapFilter == driver.GPUFilterLinear {
			filter |= 0x01
		}
	}
	cmp := d3d11CompareNever
	if desc.Compare != driver.GPUCompareUndefined {
		filter |= 0x80 // D3D11_FILTER_COMPARISON_*
		cmp = d3dCompareFunc(desc.Compare)
	}
	return d3d11SamplerDesc{
		filter:         filter,
		addressU:       d3dAddressMode(desc.AddressU),
		addressV:       d3dAddressMode(desc.AddressV),
		addressW:       d3dAddressMode(desc.AddressW),
		maxAnisotropy:  maxAniso,
		comparisonFunc: cmp,
		minLOD:         0,
		maxLOD:         math.MaxFloat32,
	}
}

// d3dRasterizerDescriptor builds a D3D11_RASTERIZER_DESC. ScissorEnable is always enabled and each render pass initializes the scissor rect to the full render target so SetScissor works without recreating rasterizer state.
func d3dRasterizerDescriptor(prim driver.GPUPrimitiveState, ds *driver.GPUDepthStencilState, sampleCount int) d3d11RasterizerDesc {
	cull := d3d11CullNone
	switch prim.CullMode {
	case driver.GPUCullFront:
		cull = d3d11CullFront
	case driver.GPUCullBack:
		cull = d3d11CullBack
	}
	frontCCW := int32(1)
	if prim.FrontFace == driver.GPUFrontCW {
		frontCCW = 0
	}
	var depthBias int32
	var slopeBias float32
	if ds != nil {
		depthBias = ds.DepthBias
		slopeBias = ds.DepthBiasSlopeScale
	}
	msaa := int32(0)
	if sampleCount > 1 {
		msaa = 1
	}
	return d3d11RasterizerDesc{
		fillMode:              d3d11FillSolid,
		cullMode:              cull,
		frontCounterClockwise: frontCCW,
		depthBias:             depthBias,
		slopeScaledDepthBias:  slopeBias,
		depthClipEnable:       1,
		scissorEnable:         1,
		multisampleEnable:     msaa,
	}
}

// d3dDepthStencilDescriptor builds a D3D11_DEPTH_STENCIL_DESC.
func d3dDepthStencilDescriptor(ds *driver.GPUDepthStencilState) d3d11DepthStencilDesc {
	op := d3d11DepthStencilOpDesc{
		stencilFailOp:      d3d11StencilOpKeep,
		stencilDepthFailOp: d3d11StencilOpKeep,
		stencilPassOp:      d3d11StencilOpKeep,
		stencilFunc:        d3d11CompareAlways,
	}
	if ds == nil {
		return d3d11DepthStencilDesc{
			depthEnable:      0,
			depthWriteMask:   d3d11DepthWriteMaskZero,
			depthFunc:        d3d11CompareAlways,
			stencilReadMask:  0xff,
			stencilWriteMask: 0xff,
			frontFace:        op,
			backFace:         op,
		}
	}
	writeMask := d3d11DepthWriteMaskZero
	if ds.DepthWrite {
		writeMask = d3d11DepthWriteMaskAll
	}
	cmp := d3dCompareFunc(ds.DepthCompare)
	if ds.DepthCompare == driver.GPUCompareUndefined {
		cmp = d3d11CompareLess
	}
	return d3d11DepthStencilDesc{
		depthEnable:      1,
		depthWriteMask:   writeMask,
		depthFunc:        cmp,
		stencilReadMask:  0xff,
		stencilWriteMask: 0xff,
		frontFace:        op,
		backFace:         op,
	}
}

// d3dBlendFactor maps a GPUBlendFactor to D3D11_BLEND. When alphaChannel is true, color-only factors are remapped to their alpha equivalents because Direct3D 11 rejects *_COLOR factors for SrcBlendAlpha/DestBlendAlpha.
func d3dBlendFactor(f driver.GPUBlendFactor, alphaChannel bool) uint32 {
	switch f {
	case driver.GPUBlendZero:
		return d3d11BlendZero
	case driver.GPUBlendOne:
		return d3d11BlendOne
	case driver.GPUBlendSrc:
		if alphaChannel {
			return d3d11BlendSrcAlpha
		}
		return d3d11BlendSrcColor
	case driver.GPUBlendOneMinusSrc:
		if alphaChannel {
			return d3d11BlendInvSrcAlpha
		}
		return d3d11BlendInvSrcColor
	case driver.GPUBlendSrcAlpha:
		return d3d11BlendSrcAlpha
	case driver.GPUBlendOneMinusSrcAlpha:
		return d3d11BlendInvSrcAlpha
	case driver.GPUBlendDst:
		if alphaChannel {
			return d3d11BlendDestAlpha
		}
		return d3d11BlendDestColor
	case driver.GPUBlendOneMinusDst:
		if alphaChannel {
			return d3d11BlendInvDestAlpha
		}
		return d3d11BlendInvDestColor
	case driver.GPUBlendDstAlpha:
		return d3d11BlendDestAlpha
	case driver.GPUBlendOneMinusDstAlpha:
		return d3d11BlendInvDestAlpha
	case driver.GPUBlendConstant:
		return d3d11BlendBlendFactor
	case driver.GPUBlendOneMinusConstant:
		return d3d11BlendInvBlendFactor
	default:
		return d3d11BlendOne
	}
}

// d3dBlendOp maps a GPUBlendOperation to D3D11_BLEND_OP.
func d3dBlendOp(op driver.GPUBlendOperation) uint32 {
	switch op {
	case driver.GPUBlendSubtract:
		return d3d11BlendOpSubtract
	case driver.GPUBlendReverseSubtract:
		return d3d11BlendOpRevSubtract
	case driver.GPUBlendMin:
		return d3d11BlendOpMin
	case driver.GPUBlendMax:
		return d3d11BlendOpMax
	default:
		return d3d11BlendOpAdd
	}
}

// d3dBlendDescriptor builds a D3D11_BLEND_DESC for pipeline color targets.
func d3dBlendDescriptor(targets []driver.GPUColorTargetState) d3d11BlendDesc {
	var bd d3d11BlendDesc
	if len(targets) > 1 {
		bd.independentBlendEnable = 1
	}
	for i := range bd.renderTarget {
		bd.renderTarget[i] = d3d11RenderTargetBlendDesc{
			srcBlend:              d3d11BlendOne,
			destBlend:             d3d11BlendZero,
			blendOp:               d3d11BlendOpAdd,
			srcBlendAlpha:         d3d11BlendOne,
			destBlendAlpha:        d3d11BlendZero,
			blendOpAlpha:          d3d11BlendOpAdd,
			renderTargetWriteMask: uint8(driver.GPUColorWriteAll),
		}
	}
	for i, t := range targets {
		if i >= len(bd.renderTarget) {
			break
		}
		mask := t.WriteMask
		if mask == 0 {
			mask = driver.GPUColorWriteAll
		}
		// GPUColorWriteNone is a bit outside the channel mask; keep only the channel bits so it disables all writes.
		mask &= driver.GPUColorWriteAll
		rt := d3d11RenderTargetBlendDesc{
			srcBlend:              d3d11BlendOne,
			destBlend:             d3d11BlendZero,
			blendOp:               d3d11BlendOpAdd,
			srcBlendAlpha:         d3d11BlendOne,
			destBlendAlpha:        d3d11BlendZero,
			blendOpAlpha:          d3d11BlendOpAdd,
			renderTargetWriteMask: uint8(mask),
		}
		if t.Blend != nil {
			rt.blendEnable = 1
			rt.srcBlend = d3dBlendFactor(t.Blend.Color.SrcFactor, false)
			rt.destBlend = d3dBlendFactor(t.Blend.Color.DstFactor, false)
			rt.blendOp = d3dBlendOp(t.Blend.Color.Operation)
			rt.srcBlendAlpha = d3dBlendFactor(t.Blend.Alpha.SrcFactor, true)
			rt.destBlendAlpha = d3dBlendFactor(t.Blend.Alpha.DstFactor, true)
			rt.blendOpAlpha = d3dBlendOp(t.Blend.Alpha.Operation)
		}
		bd.renderTarget[i] = rt
	}
	return bd
}

// d3dPrimitiveTopology maps a GPUPrimitiveTopology to D3D11_PRIMITIVE_TOPOLOGY.
func d3dPrimitiveTopology(t driver.GPUPrimitiveTopology) uint32 {
	switch t {
	case driver.GPUTopologyTriangleStrip:
		return d3d11TopologyTriangleStrip
	case driver.GPUTopologyLineList:
		return d3d11TopologyLineList
	case driver.GPUTopologyLineStrip:
		return d3d11TopologyLineStrip
	case driver.GPUTopologyPointList:
		return d3d11TopologyPointList
	default:
		return d3d11TopologyTriangleList
	}
}

// d3dIndexFormatDXGI maps a GPUIndexFormat to DXGI_FORMAT.
func d3dIndexFormatDXGI(f driver.GPUIndexFormat) uint32 {
	if f == driver.GPUIndexUint32 {
		return dxgiFmtR32Uint
	}
	return dxgiFmtR16Uint
}

// d3dCalcSubresource matches D3D11CalcSubresource(MipSlice, ArraySlice, MipLevels).
func d3dCalcSubresource(mipSlice, arraySlice, mipLevels uint32) uint32 {
	return mipSlice + arraySlice*max(mipLevels, 1)
}

// d3dSwizzleBGRAtoRGBA copies a width x height region from a BGRA8Unorm buffer with row pitch srcPitch into a tightly packed RGBA8Unorm buffer dst.
func d3dSwizzleBGRAtoRGBA(dst, src []byte, width, height, srcPitch uint32) {
	rowBytes := int(width) * 4
	for y := range height {
		sOff := int(y * srcPitch)
		dOff := int(y) * rowBytes
		for x := range width {
			si := sOff + int(x)*4
			di := dOff + int(x)*4
			dst[di+0] = src[si+2] // R <- B-offset+2
			dst[di+1] = src[si+1] // G
			dst[di+2] = src[si+0] // B <- B-offset+0
			dst[di+3] = src[si+3] // A
		}
	}
}

// d3dCopyPitchedRows copies a width x height region with bpp bytes per pixel from src (stride srcPitch) into tightly packed dst.
func d3dCopyPitchedRows(dst, src []byte, width, height, bpp, srcPitch uint32) {
	rowBytes := int(width * bpp)
	for y := range height {
		sOff := int(y * srcPitch)
		dOff := int(y) * rowBytes
		copy(dst[dOff:dOff+rowBytes], src[sOff:sOff+rowBytes])
	}
}

// d3dIsDeviceLostHR reports whether hr indicates Direct3D device removal or reset.
func d3dIsDeviceLostHR(hr uint32) bool {
	switch hr {
	case dxgiHRErrDeviceRemoved, dxgiHRErrDeviceHung, dxgiHRErrDeviceReset,
		dxgiHRErrDriverInternalError, d2dHRErrRecreateTarget:
		return true
	}
	return false
}

// d3dLostReasonFromHR classifies a device-loss HRESULT into a GPUDeviceLostReason.
func d3dLostReasonFromHR(hr uint32) driver.GPUDeviceLostReason {
	switch hr {
	case dxgiHRErrDeviceRemoved, dxgiHRErrDeviceHung, dxgiHRErrDeviceReset,
		dxgiHRErrDriverInternalError, d2dHRErrRecreateTarget:
		return driver.GPULostReset
	case winHRErrOutOfMemory:
		return driver.GPULostOutOfMemory
	default:
		return driver.GPULostUnknown
	}
}

// d3dCompiledHLSL holds the HLSL SM 5.0 sources, entry points, and register bindings produced from a GPUPipelineDesc via hlsl.CompilePipeline.
// d3dRegisterBinding mirrors hlsl.RegisterBinding without naming the HLSL
// writer's package, so an app that compiles no program links none of it.
type d3dRegisterBinding struct {
	Group    uint32
	Binding  uint32
	Kind     shaderir.BindingKind
	Register uint32
}

// d3dRegisters copies the writer's bindings into d3dRegisterBinding.
func d3dRegisters(bindings []hlsl.RegisterBinding) []d3dRegisterBinding {
	out := make([]d3dRegisterBinding, len(bindings))
	for i, b := range bindings {
		out[i] = d3dRegisterBinding{b.Group, b.Binding, b.Kind, b.Register}
	}
	return out
}

type d3dCompiledHLSL struct {
	VertexSource string
	VertexEntry  string
	PixelSource  string
	PixelEntry   string
	VSRegisters  []d3dRegisterBinding
	PSRegisters  []d3dRegisterBinding
}

// hlslCompilePipeline wraps hlsl.CompilePipeline so unit tests can count IR translations and assert zero calls on warm CachedArtifacts hits.
var hlslCompilePipeline = hlsl.CompilePipeline

// d3dCompileFlagsDefault selects D3DCompile's default flags (0 == D3DCOMPILE_OPTIMIZATION_LEVEL1).
const d3dCompileFlagsDefault uint32 = 0

// d3dHLSLCacheKey computes a deterministic SHA-256 hex digest of (source, entry, target, flags) for process-wide and persistent DXBC bytecode caching (#3718).
func d3dHLSLCacheKey(src, entry, target string, flags uint32) string {
	h := sha256.New()
	var buf [4]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint32(buf[:], uint32(len(s)))
		_, _ = h.Write(buf[:])
		_, _ = h.Write([]byte(s))
	}
	binary.LittleEndian.PutUint32(buf[:], flags)
	_, _ = h.Write(buf[:])
	writeStr(target)
	writeStr(entry)
	writeStr(src)
	return hex.EncodeToString(h.Sum(nil))
}

type d3dHLSLInflight struct {
	done chan struct{}
	bc   []byte
	diag string
}

// d3dHLSLCache caches compiled HLSL DXBC bytecode across devices in the same process, deduplicating concurrent compilations of identical shaders and optionally persisting blobs through driver.GPUPipelineBlobCache (#3718, #3828).
type d3dHLSLCache struct {
	mu       sync.Mutex
	entries  map[string][]byte
	inflight map[string]*d3dHLSLInflight
}

func newD3DHLSLCache() *d3dHLSLCache {
	return &d3dHLSLCache{
		entries:  map[string][]byte{},
		inflight: map[string]*d3dHLSLInflight{},
	}
}

var globalHLSLCache = newD3DHLSLCache()

func (c *d3dHLSLCache) Clear() {
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

func (c *d3dHLSLCache) Len() int {
	c.mu.Lock()
	n := len(c.entries)
	c.mu.Unlock()
	return n
}

func (c *d3dHLSLCache) GetOrCompile(
	src, entry, target string,
	flags uint32,
	blobCache driver.GPUPipelineBlobCache,
	compile func(src, entry, target string, flags uint32) ([]byte, string),
) ([]byte, string) {
	if len(src) == 0 {
		return nil, "empty HLSL source"
	}
	key := d3dHLSLCacheKey(src, entry, target, flags)

	c.mu.Lock()
	if bc, ok := c.entries[key]; ok {
		c.mu.Unlock()
		return bc, ""
	}
	if in, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		<-in.done
		return in.bc, in.diag
	}
	if blobCache != nil {
		// Release lock during disk/cache lookup, registering an inflight entry so concurrent callers coalesce.
		in := &d3dHLSLInflight{done: make(chan struct{})}
		c.inflight[key] = in
		c.mu.Unlock()

		var bc []byte
		var diag string
		if persisted, ok := blobCache.GetBackendBlob(key, "d3d11_dxbc"); ok && len(persisted) > 0 {
			bc = persisted
		} else {
			bc, diag = compile(src, entry, target, flags)
			if diag == "" && len(bc) > 0 {
				_ = blobCache.PutBackendBlob(key, "d3d11_dxbc", bc)
			}
		}
		if diag == "" && len(bc) > 0 {
			bc = slices.Clone(bc)
		}
		c.mu.Lock()
		if diag == "" && len(bc) > 0 {
			c.entries[key] = bc
		}
		delete(c.inflight, key)
		in.bc = bc
		in.diag = diag
		close(in.done)
		c.mu.Unlock()
		return bc, diag
	}
	in := &d3dHLSLInflight{done: make(chan struct{})}
	c.inflight[key] = in
	c.mu.Unlock()

	bc, diag := compile(src, entry, target, flags)
	if diag == "" && len(bc) > 0 {
		bc = slices.Clone(bc)
	}
	c.mu.Lock()
	if diag == "" && len(bc) > 0 {
		c.entries[key] = bc
	}
	delete(c.inflight, key)
	in.bc = bc
	in.diag = diag
	close(in.done)
	c.mu.Unlock()
	return bc, diag
}

// d3dRegistersFromArtifacts copies cached GPUPipelineBindingSlot entries into d3dRegisterBinding.
func d3dRegistersFromArtifacts(slots []driver.GPUPipelineBindingSlot) []d3dRegisterBinding {
	if len(slots) == 0 {
		return nil
	}
	out := make([]d3dRegisterBinding, len(slots))
	for i, s := range slots {
		out[i] = d3dRegisterBinding{
			Group:    s.Group,
			Binding:  s.Binding,
			Kind:     shaderir.BindingKind(s.Kind),
			Register: s.Slot,
		}
	}
	return out
}

// d3dCompiledHLSLFromArtifacts reconstructs d3dCompiledHLSL directly from desc.CachedArtifacts without invoking hlsl.CompilePipeline.
func d3dCompiledHLSLFromArtifacts(desc *driver.GPUPipelineDesc) (d3dCompiledHLSL, bool) {
	if desc == nil || desc.CachedArtifacts == nil {
		return d3dCompiledHLSL{}, false
	}
	art := desc.CachedArtifacts
	if art.HLSLVertexSource == "" || art.HLSLVertexEntry == "" {
		return d3dCompiledHLSL{}, false
	}
	wantPixel := desc.Fragment.IR != nil || (desc.Vertex.IR == nil && art.HLSLPixelSource != "")
	if wantPixel && (art.HLSLPixelSource == "" || art.HLSLPixelEntry == "") {
		return d3dCompiledHLSL{}, false
	}
	out := d3dCompiledHLSL{
		VertexSource: art.HLSLVertexSource,
		VertexEntry:  art.HLSLVertexEntry,
		VSRegisters:  d3dRegistersFromArtifacts(art.HLSLRegisters),
	}
	if desc.Vertex.EntryPoint != "" && desc.Vertex.IR != nil && desc.Vertex.IR.VertexEntry == desc.Vertex.EntryPoint {
		out.VertexEntry = desc.Vertex.EntryPoint
	}
	if !wantPixel {
		return out, true
	}
	out.PixelSource = art.HLSLPixelSource
	out.PixelEntry = art.HLSLPixelEntry
	if desc.Vertex.IR != nil && desc.Fragment.IR != nil && desc.Vertex.IR != desc.Fragment.IR {
		out.PSRegisters = d3dRegistersFromArtifacts(art.HLSLPixelRegisters)
	} else if len(art.HLSLPixelRegisters) > 0 {
		out.PSRegisters = d3dRegistersFromArtifacts(art.HLSLPixelRegisters)
	} else {
		out.PSRegisters = d3dRegistersFromArtifacts(art.HLSLRegisters)
	}
	if desc.Fragment.EntryPoint != "" && desc.Fragment.IR != nil && desc.Fragment.IR.FragmentEntry == desc.Fragment.EntryPoint {
		out.PixelEntry = desc.Fragment.EntryPoint
	}
	return out, true
}

// d3dCompilePipelineHLSL compiles a pipeline's vertex and fragment shader IRs into HLSL SM 5.0 sources and per-stage register tables, bypassing IR translation whenever desc.CachedArtifacts carries valid HLSL sources.
func d3dCompilePipelineHLSL(desc *driver.GPUPipelineDesc) (d3dCompiledHLSL, error) {
	if compiled, ok := d3dCompiledHLSLFromArtifacts(desc); ok {
		return compiled, nil
	}
	if desc == nil || desc.Vertex.IR == nil {
		return d3dCompiledHLSL{}, errors.New("d3d11: pipeline missing vertex shader IR")
	}
	vsOut, err := hlslCompilePipeline(desc.Vertex.IR)
	if err != nil {
		return d3dCompiledHLSL{}, err
	}
	if vsOut.VertexSource == "" {
		return d3dCompiledHLSL{}, errors.New("d3d11: vertex shader IR produced empty HLSL")
	}
	out := d3dCompiledHLSL{
		VertexSource: vsOut.VertexSource,
		VertexEntry:  vsOut.VertexEntry,
		VSRegisters:  d3dRegisters(vsOut.Registers),
	}
	if desc.Vertex.EntryPoint != "" && desc.Vertex.IR.VertexEntry == desc.Vertex.EntryPoint {
		out.VertexEntry = desc.Vertex.EntryPoint
	}
	if desc.Fragment.IR == nil {
		return out, nil
	}
	if desc.Fragment.IR == desc.Vertex.IR {
		out.PixelSource = vsOut.PixelSource
		out.PixelEntry = vsOut.PixelEntry
		out.PSRegisters = d3dRegisters(vsOut.Registers)
	} else {
		psOut, err := hlslCompilePipeline(desc.Fragment.IR)
		if err != nil {
			return d3dCompiledHLSL{}, err
		}
		out.PixelSource = psOut.PixelSource
		out.PixelEntry = psOut.PixelEntry
		out.PSRegisters = d3dRegisters(psOut.Registers)
	}
	if desc.Fragment.EntryPoint != "" && desc.Fragment.IR.FragmentEntry == desc.Fragment.EntryPoint {
		out.PixelEntry = desc.Fragment.EntryPoint
	}
	return out, nil
}

// --- Portable GPU resource lifecycle and device-loss state machine ---

// d3dReleaser is implemented by every retained native D3D11 resource wrapper so the lifecycle controller can release all COM objects deterministically on destroy, device loss, or unmount.
type d3dReleaser interface {
	Release()
}

type d3dTrackedBuffer struct {
	id         driver.GPUID
	desc       driver.GPUBufferDesc
	mainDesc   d3d11BufferDesc
	hasCB      bool
	cbDesc     d3d11BufferDesc
	cbShadow   []byte
	handle     d3dReleaser
	hasInitErr bool
}

type d3dTrackedTexture struct {
	id      driver.GPUID
	desc    driver.GPUTextureDesc
	texDesc d3d11Texture2DDesc
	srvDesc d3d11SRVDesc
	rtvDesc d3d11RTVDesc
	dsvDesc d3d11DSVDesc
	handle  d3dReleaser
	// external describes a texture opened by GPUOpImportTexture, which the controller only samples.
	external *driver.GPUExternalTextureDesc
	// importBatch identifies the Submit that imported this texture so planes imported together share one keyed-mutex acquisition while a recycled NT handle in a later Submit does not alias them.
	importBatch uint64
}

type d3dTrackedSampler struct {
	id      driver.GPUID
	desc    driver.GPUSamplerDesc
	d3dDesc d3d11SamplerDesc
	handle  d3dReleaser
}

type d3dTrackedBindGroup struct {
	id      driver.GPUID
	layout  driver.GPUID
	entries map[uint32]driver.GPUBindGroupEntry
}

type d3dTrackedPipeline struct {
	id        driver.GPUID
	desc      driver.GPUPipelineDesc
	elements  []d3dInputElementSpec
	vbStrides []uint32
	topology  uint32
	vsRegs    []d3dRegisterBinding
	psRegs    []d3dRegisterBinding
	handle    d3dReleaser
}

// d3dPassLookup exposes tracked resources to the native ExecutePass callback.
type d3dPassLookup struct {
	buffers    map[driver.GPUID]*d3dTrackedBuffer
	textures   map[driver.GPUID]*d3dTrackedTexture
	samplers   map[driver.GPUID]*d3dTrackedSampler
	bindGroups map[driver.GPUID]*d3dTrackedBindGroup
	pipelines  map[driver.GPUID]*d3dTrackedPipeline
}

// d3dNativeOps abstracts the Windows COM calls so d3dGPUController can run identically on real Direct3D 11 (gpu.go) and on pure-Go host unit tests.
type d3dNativeOps interface {
	CreateSwapTargets(w, h uint32, cfg driver.GPUViewConfig) (d3dReleaser, uint32, error)
	CreateBuffer(mainDesc d3d11BufferDesc, hasCB bool, cbDesc d3d11BufferDesc, initData, cbShadow []byte) (d3dReleaser, uint32, error)
	WriteBuffer(buf *d3dTrackedBuffer, offset uint64, data []byte) (uint32, error)
	CreateTexture(desc driver.GPUTextureDesc, td d3d11Texture2DDesc, srv d3d11SRVDesc, rtv d3d11RTVDesc, dsv d3d11DSVDesc) (d3dReleaser, uint32, error)
	WriteTexture(tex *d3dTrackedTexture, dst driver.GPUTextureCopy, data []byte, layout driver.GPUDataLayout) (uint32, error)
	CreateSampler(desc d3d11SamplerDesc) (d3dReleaser, uint32, error)
	CreatePipeline(desc *driver.GPUPipelineDesc, compiled d3dCompiledHLSL, elements []d3dInputElementSpec, rs d3d11RasterizerDesc, dss d3d11DepthStencilDesc, bs d3d11BlendDesc) (d3dReleaser, driver.GPUErrorCode, uint32, error)
	ExecuteCopy(cp driver.GPUCopyOp, lookup *d3dPassLookup) (uint32, error)
	ExecutePass(pass driver.GPUPass, swap d3dReleaser, swapW, swapH uint32, lookup *d3dPassLookup) (drewSwap bool, hr uint32, err error)
	ReadTexture(swap d3dReleaser, swapW, swapH uint32, tex *d3dTrackedTexture, region driver.GPUTextureRegion, surface bool) ([]byte, uint32, error)
	// ImportTexture opens a shared texture's plane and returns its handle and the shared texture's descriptor.
	ImportTexture(desc driver.GPUExternalTextureDesc) (d3dReleaser, d3d11Texture2DDesc, uint32, error)
	// EndImportBatch drops per-submit shared-handle cache entries without releasing opened textures, so an NT handle closed and recycled by Windows in a later Submit opens the new resource.
	EndImportBatch()
	// AcquireKeyedMutex and ReleaseKeyedMutex hold an imported texture's IDXGIKeyedMutex; AcquireKeyedMutex returns d3dKeyedMutexWaitTimeout if it timed out.
	AcquireKeyedMutex(tex *d3dTrackedTexture, key uint64, timeoutMS uint32) (uint32, error)
	ReleaseKeyedMutex(tex *d3dTrackedTexture, key uint64)
	DeviceRemovedReason() uint32
}

const d3dMaxPendingTimingFrames = 16

// d3dTimestampPass pairs one timed render pass's metadata with its start and end D3D11_QUERY_TIMESTAMP handles.
type d3dTimestampPass struct {
	label     string
	passIndex int
	queryID   driver.GPUID
	start     d3dReleaser
	end       d3dReleaser
}

// d3dTimestampFrame holds the D3D11_QUERY_TIMESTAMP_DISJOINT query and per-pass timestamp pairs recorded for one submitted frame.
type d3dTimestampFrame struct {
	disjoint d3dReleaser
	passes   []d3dTimestampPass
}

func (f *d3dTimestampFrame) release() {
	if f == nil {
		return
	}
	for i := range f.passes {
		if f.passes[i].start != nil {
			f.passes[i].start.Release()
			f.passes[i].start = nil
		}
		if f.passes[i].end != nil {
			f.passes[i].end.Release()
			f.passes[i].end = nil
		}
	}
	f.passes = nil
	if f.disjoint != nil {
		f.disjoint.Release()
		f.disjoint = nil
	}
}

// d3dTimestampOps is implemented by d3d11NativeOps (and test fakes) when the Direct3D 11 device supports D3D11_QUERY_TIMESTAMP and D3D11_QUERY_TIMESTAMP_DISJOINT.
type d3dTimestampOps interface {
	SupportsTimestampQueries() bool
	BeginTimestampFrame() (d3dReleaser, error)
	EndTimestampFrame(disjoint d3dReleaser)
	WriteTimestamp() (d3dReleaser, error)
	PollTimestampFrame(f *d3dTimestampFrame, block bool) ([]driver.GPUPassTiming, bool)
}

// d3dTimestampDuration converts a Direct3D 11 timestamp tick interval at frequency freq (ticks/second) into time.Duration, returning 0 when disjoint or invalid.
func d3dTimestampDuration(startTicks, endTicks, freq uint64, disjoint bool) time.Duration {
	if disjoint || freq == 0 || endTicks <= startTicks {
		return 0
	}
	delta := endTicks - startTicks
	hi, lo := bits.Mul64(delta, 1_000_000_000)
	if hi >= freq {
		return time.Duration(math.MaxInt64)
	}
	ns, _ := bits.Div64(hi, lo, freq)
	if ns == 0 {
		ns = 1
	}
	return time.Duration(min(ns, math.MaxInt64))
}

// d3dGPUController manages one KindGPU view's swapchain, retained resources, generation tracking, device-loss transitions, and GPUEvent emission.
// d3dSwapInfo is optionally implemented by swap target handles to report the
// negotiated swapchain pixel format and color space.
type d3dSwapInfo interface {
	SurfaceFormat() driver.GPUTextureFormat
	SurfaceColorSpace() driver.GPUColorSpace
}

// d3dResolveSwapFormat chooses the swapchain pixel format, color space, DXGI
// format, and DXGI color space for cfg on Windows D3D11/DXGI.
func d3dResolveSwapFormat(cfg driver.GPUViewConfig) (driver.GPUTextureFormat, driver.GPUColorSpace, uint32, uint32) {
	switch cfg.ColorSpace {
	case driver.GPUColorSpaceExtendedLinearSRGB:
		return driver.GPUFormatRGBA16Float, driver.GPUColorSpaceExtendedLinearSRGB, dxgiFmtR16G16B16A16Float, dxgiColorSpaceRGBFullG10NoneP709
	case driver.GPUColorSpaceHDR10PQ:
		if cfg.ColorFormat == driver.GPUFormatRGBA16Float {
			return driver.GPUFormatRGBA16Float, driver.GPUColorSpaceHDR10PQ, dxgiFmtR16G16B16A16Float, dxgiColorSpaceRGBFullG2084NoneP2020
		}
		return driver.GPUFormatRGB10A2Unorm, driver.GPUColorSpaceHDR10PQ, dxgiFmtR10G10B10A2Unorm, dxgiColorSpaceRGBFullG2084NoneP2020
	}
	return driver.GPUFormatBGRA8Unorm, driver.GPUColorSpaceSRGB, dxgiFmtB8G8R8A8Unorm, dxgiColorSpaceRGBFullG22NoneP709
}

type d3dGPUController struct {
	ops  d3dNativeOps
	emit func(*driver.GPUEvent)

	cfg         driver.GPUViewConfig
	cfgDirty    bool
	pw, ph      uint32
	generation  uint32
	importBatch uint64
	ready       bool
	lost        bool
	disposed    bool

	swap             d3dReleaser
	buffers          map[driver.GPUID]*d3dTrackedBuffer
	textures         map[driver.GPUID]*d3dTrackedTexture
	samplers         map[driver.GPUID]*d3dTrackedSampler
	layouts          map[driver.GPUID]*driver.GPUBindGroupLayoutDesc
	bindGroups       map[driver.GPUID]*d3dTrackedBindGroup
	pipelines        map[driver.GPUID]*d3dTrackedPipeline
	timestampQueries bool
	pendingTimings   []*d3dTimestampFrame
}

func newD3DGPUController(ops d3dNativeOps, emit func(*driver.GPUEvent)) *d3dGPUController {
	return &d3dGPUController{
		ops:        ops,
		emit:       emit,
		buffers:    map[driver.GPUID]*d3dTrackedBuffer{},
		textures:   map[driver.GPUID]*d3dTrackedTexture{},
		samplers:   map[driver.GPUID]*d3dTrackedSampler{},
		layouts:    map[driver.GPUID]*driver.GPUBindGroupLayoutDesc{},
		bindGroups: map[driver.GPUID]*d3dTrackedBindGroup{},
		pipelines:  map[driver.GPUID]*d3dTrackedPipeline{},
	}
}

// Configure sets the view's swapchain format/depth/MSAA configuration.
func (c *d3dGPUController) Configure(cfg driver.GPUViewConfig) {
	if cfg.SampleCount <= 0 {
		cfg.SampleCount = 1
	}
	if c.ready && cfg != c.cfg {
		c.cfgDirty = true
	}
	c.cfg = cfg
}

// MountOrResize initializes the GPU view's swapchain on first mount (emitting GPUEventDeviceReady) or resizes it when physical pixel dimensions change (emitting GPUEventResize).
func (c *d3dGPUController) MountOrResize(pw, ph uint32) bool {
	if c.disposed {
		return false
	}
	pw, ph = max(pw, 1), max(ph, 1)
	if c.ready && !c.lost && !c.cfgDirty && c.pw == pw && c.ph == ph && c.swap != nil {
		return true
	}
	wasReady := c.ready && !c.lost
	if c.swap != nil {
		c.swap.Release()
		c.swap = nil
	}
	swap, hr, err := c.ops.CreateSwapTargets(pw, ph, c.cfg)
	if err != nil {
		if c.checkDeviceLost(hr, err.Error()) {
			return false
		}
		c.emitError(driver.GPUErrorFailed, err.Error())
		return false
	}
	c.swap = swap
	sizeChanged := c.pw != pw || c.ph != ph
	c.pw, c.ph = pw, ph
	c.cfgDirty = false
	if !wasReady {
		c.generation++
		c.ready = true
		c.lost = false
		surfFmt := driver.GPUFormatBGRA8Unorm
		surfCS := driver.GPUColorSpaceSRGB
		if info, ok := swap.(d3dSwapInfo); ok {
			if f := info.SurfaceFormat(); f != driver.GPUFormatUndefined {
				surfFmt = f
			}
			if cs := info.SurfaceColorSpace(); cs != driver.GPUColorSpaceDefault {
				surfCS = cs
			}
		}
		var adapter driver.GPUAdapterInfo
		if p, ok := c.ops.(interface{ AdapterInfo() driver.GPUAdapterInfo }); ok {
			adapter = p.AdapterInfo()
		}
		adapter.API = driver.GPUAPIDirect3D11
		feats := d3d11Features()
		if ts, ok := c.ops.(d3dTimestampOps); ok && ts.SupportsTimestampQueries() {
			c.timestampQueries = true
			feats.TimestampQueries = true
		} else {
			c.timestampQueries = false
		}
		c.emitEvent(&driver.GPUEvent{
			Kind:              driver.GPUEventDeviceReady,
			Generation:        c.generation,
			Width:             int(pw),
			Height:            int(ph),
			SurfaceFormat:     surfFmt,
			SurfaceColorSpace: surfCS,
			Limits:            d3d11Limits(),
			Features:          feats,
			Adapter:           adapter,
		})
	} else if sizeChanged {
		c.emitEvent(&driver.GPUEvent{
			Kind:       driver.GPUEventResize,
			Generation: c.generation,
			Width:      int(pw),
			Height:     int(ph),
		})
	}
	return true
}

// NotifyDeviceLost releases all GPU resources, marks the controller lost, and emits GPUEventDeviceLost once for the active generation.
func (c *d3dGPUController) NotifyDeviceLost(hr uint32, msg string) {
	if c.disposed || c.lost {
		return
	}
	wasReady := c.ready
	gen := c.generation
	c.releaseResourcesOnly()
	c.ready = false
	c.lost = true
	if wasReady {
		if msg == "" {
			msg = fmt.Sprintf("Direct3D 11 device lost (HRESULT 0x%08x)", hr)
		}
		c.emitEvent(&driver.GPUEvent{
			Kind:       driver.GPUEventDeviceLost,
			Generation: gen,
			LostReason: d3dLostReasonFromHR(hr),
			Message:    msg,
		})
	}
}

// Recover recreates the swapchain targets after a device loss, bumping the generation and emitting GPUEventDeviceReady so the app rebuilds resources.
func (c *d3dGPUController) Recover() bool {
	if c.disposed || !c.lost {
		return false
	}
	return c.MountOrResize(c.pw, c.ph)
}

// Release releases every retained GPU resource and swapchain target on unmount or window close. Safe to call multiple times.
func (c *d3dGPUController) Release() {
	c.disposed = true
	c.ready = false
	c.releaseResourcesOnly()
}

func (c *d3dGPUController) releaseResourcesOnly() {
	for id, p := range c.pipelines {
		if p.handle != nil {
			p.handle.Release()
		}
		delete(c.pipelines, id)
	}
	clear(c.bindGroups)
	clear(c.layouts)
	for id, s := range c.samplers {
		if s.handle != nil {
			s.handle.Release()
		}
		delete(c.samplers, id)
	}
	for id, t := range c.textures {
		if t.handle != nil {
			t.handle.Release()
		}
		delete(c.textures, id)
	}
	for id, b := range c.buffers {
		if b.handle != nil {
			b.handle.Release()
		}
		delete(c.buffers, id)
	}
	for _, tf := range c.pendingTimings {
		tf.release()
	}
	c.pendingTimings = nil
	if c.swap != nil {
		c.swap.Release()
		c.swap = nil
	}
}

func (c *d3dGPUController) pollTimings(block bool) {
	ts, ok := c.ops.(d3dTimestampOps)
	if !ok || len(c.pendingTimings) == 0 {
		return
	}
	consumed := 0
	for _, tf := range c.pendingTimings {
		timings, ready := ts.PollTimestampFrame(tf, block)
		if !ready {
			break
		}
		tf.release()
		consumed++
		if len(timings) > 0 {
			c.emitEvent(&driver.GPUEvent{
				Kind:        driver.GPUEventPassTimings,
				Generation:  c.generation,
				PassTimings: timings,
			})
		}
	}
	if consumed > 0 {
		copy(c.pendingTimings, c.pendingTimings[consumed:])
		for i := len(c.pendingTimings) - consumed; i < len(c.pendingTimings); i++ {
			c.pendingTimings[i] = nil
		}
		c.pendingTimings = c.pendingTimings[:len(c.pendingTimings)-consumed]
	}
}

// FlushTimings flushes and collects any pending GPU timestamp query frames, emitting GPUEventPassTimings for completed non-disjoint frames.
func (c *d3dGPUController) FlushTimings() {
	if c.disposed || !c.ready || c.lost {
		return
	}
	c.pollTimings(true)
}

// Submit executes one off-commit GPUFrame (resource ops, copies, render passes, readbacks, destroys) and reports whether the swapchain was modified.
func (c *d3dGPUController) Submit(frame driver.GPUFrame) (drewSwap bool) {
	if c.disposed {
		return false
	}
	if !c.ready || c.lost || (frame.Generation != 0 && frame.Generation != c.generation) {
		for _, op := range frame.Ops {
			if op.Kind == driver.GPUOpReadTexture {
				c.emitEvent(&driver.GPUEvent{
					Kind:       driver.GPUEventReadback,
					Generation: frame.Generation,
					ReadbackID: op.ReadbackID,
					Message:    "GPU device is lost or stale generation",
				})
			}
		}
		return false
	}

	c.pollTimings(false)

	var deferredReadbacks []driver.GPUResourceOp
	var deferredDestroys []driver.GPUResourceOp

	c.importBatch++
	defer c.ops.EndImportBatch()

	// Phase 1: creates and writes.
	for _, op := range frame.Ops {
		switch op.Kind {
		case driver.GPUOpReadTexture:
			deferredReadbacks = append(deferredReadbacks, op)
		case driver.GPUOpDestroyBuffer, driver.GPUOpDestroyTexture, driver.GPUOpDestroySampler,
			driver.GPUOpDestroyBindGroupLayout, driver.GPUOpDestroyBindGroup, driver.GPUOpDestroyPipeline:
			deferredDestroys = append(deferredDestroys, op)
		default:
			if !c.execCreateOrWrite(op) {
				if c.lost {
					c.failReadbacks(deferredReadbacks, "GPU device lost")
					return false
				}
			}
		}
	}

	lookup := &d3dPassLookup{
		buffers:    c.buffers,
		textures:   c.textures,
		samplers:   c.samplers,
		bindGroups: c.bindGroups,
		pipelines:  c.pipelines,
	}

	// Hold the keyed mutexes of the imported textures the passes sample until they are recorded.
	held := c.acquireExternal(frame)
	defer func() { c.releaseExternal(held) }()

	// Phase 2: copies and render passes interleaved in recorded encoder order.
	var tsOps d3dTimestampOps
	var tsFrame *d3dTimestampFrame
	if c.timestampQueries {
		if ts, ok := c.ops.(d3dTimestampOps); ok {
			hasTimedPass := false
			for _, pass := range frame.Passes {
				if pass.TimingLabel != "" || pass.TimestampQueryID != 0 {
					hasTimedPass = true
					break
				}
			}
			if hasTimedPass {
				if disjoint, err := ts.BeginTimestampFrame(); err == nil && disjoint != nil {
					tsOps = ts
					tsFrame = &d3dTimestampFrame{disjoint: disjoint}
				}
			}
		}
	}
	defer func() {
		if tsFrame != nil {
			if tsOps != nil && !c.lost {
				tsOps.EndTimestampFrame(tsFrame.disjoint)
			}
			tsFrame.release()
		}
	}()

	runCopy := func(cp driver.GPUCopyOp) bool {
		hr, err := c.ops.ExecuteCopy(cp, lookup)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				c.failReadbacks(deferredReadbacks, "GPU device lost")
				return false
			}
			c.emitError(driver.GPUErrorFailed, err.Error())
		}
		return true
	}
	copyIdx := 0
	for passIdx, pass := range frame.Passes {
		for ; copyIdx < len(frame.Copies) && frame.Copies[copyIdx].PassIndex <= passIdx; copyIdx++ {
			if !runCopy(frame.Copies[copyIdx]) {
				return false
			}
		}
		var startQ d3dReleaser
		timed := tsFrame != nil && (pass.TimingLabel != "" || pass.TimestampQueryID != 0)
		if timed {
			if q, qErr := tsOps.WriteTimestamp(); qErr == nil && q != nil {
				startQ = q
			}
		}
		sw, hr, err := c.ops.ExecutePass(pass, c.swap, c.pw, c.ph, lookup)
		if sw {
			drewSwap = true
		}
		if err != nil {
			if startQ != nil {
				startQ.Release()
			}
			if c.checkDeviceLost(hr, err.Error()) {
				c.failReadbacks(deferredReadbacks, "GPU device lost")
				return false
			}
			c.emitError(driver.GPUErrorFailed, err.Error())
			continue
		}
		if startQ != nil {
			if endQ, qErr := tsOps.WriteTimestamp(); qErr == nil && endQ != nil {
				tsFrame.passes = append(tsFrame.passes, d3dTimestampPass{
					label:     pass.TimingLabel,
					passIndex: passIdx,
					queryID:   pass.TimestampQueryID,
					start:     startQ,
					end:       endQ,
				})
			} else {
				startQ.Release()
			}
		}
	}
	for ; copyIdx < len(frame.Copies); copyIdx++ {
		if !runCopy(frame.Copies[copyIdx]) {
			return false
		}
	}
	if tsFrame != nil {
		tsOps.EndTimestampFrame(tsFrame.disjoint)
		if len(tsFrame.passes) > 0 {
			if len(c.pendingTimings) >= d3dMaxPendingTimingFrames {
				c.pendingTimings[0].release()
				copy(c.pendingTimings, c.pendingTimings[1:])
				c.pendingTimings[len(c.pendingTimings)-1] = tsFrame
			} else {
				c.pendingTimings = append(c.pendingTimings, tsFrame)
			}
		} else {
			tsFrame.release()
		}
		tsFrame = nil
	}

	// Phase 4: readbacks (after passes so single-frame Pass+ReadTexture works).
	for i, op := range deferredReadbacks {
		var tex *d3dTrackedTexture
		if !op.ReadbackSurface {
			tex = c.textures[op.ID]
			if tex == nil {
				c.emitEvent(&driver.GPUEvent{
					Kind:       driver.GPUEventReadback,
					Generation: c.generation,
					ReadbackID: op.ReadbackID,
					Message:    fmt.Sprintf("d3d11: unknown texture %d for readback", op.ID),
				})
				continue
			}
		}
		pix, hr, err := c.ops.ReadTexture(c.swap, c.pw, c.ph, tex, op.ReadbackRegion, op.ReadbackSurface)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				c.failReadbacks(deferredReadbacks[i:], err.Error())
				return false
			}
			c.emitEvent(&driver.GPUEvent{
				Kind:       driver.GPUEventReadback,
				Generation: c.generation,
				ReadbackID: op.ReadbackID,
				Message:    err.Error(),
			})
			continue
		}
		c.emitEvent(&driver.GPUEvent{
			Kind:       driver.GPUEventReadback,
			Generation: c.generation,
			ReadbackID: op.ReadbackID,
			Pixels:     pix,
		})
	}

	c.releaseExternal(held)
	held = nil

	// Phase 5: deferred destroys (safe because IDs are globally monotonic).
	for _, op := range deferredDestroys {
		c.execDestroy(op)
	}

	// Check for asynchronous device removal after command submission.
	if reason := c.ops.DeviceRemovedReason(); reason != 0 && d3dIsDeviceLostHR(reason) {
		c.NotifyDeviceLost(reason, fmt.Sprintf("Direct3D 11 device removed (HRESULT 0x%08x)", reason))
		return false
	}

	c.pollTimings(false)

	return drewSwap || frame.Present
}

func (c *d3dGPUController) execCreateOrWrite(op driver.GPUResourceOp) bool {
	switch op.Kind {
	case driver.GPUOpCreateBuffer:
		if op.Buffer == nil {
			return false
		}
		mainDesc, hasCB, cbDesc := d3dBufferDescriptor(*op.Buffer)
		var shadow []byte
		if hasCB {
			shadow = make([]byte, cbDesc.byteWidth)
			copy(shadow, op.Buffer.Data)
		}
		handle, hr, err := c.ops.CreateBuffer(mainDesc, hasCB, cbDesc, op.Buffer.Data, shadow)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				return false
			}
			c.emitError(d3dErrorCodeFromHR(hr, driver.GPUErrorFailed), err.Error())
			return false
		}
		if prev := c.buffers[op.ID]; prev != nil && prev.handle != nil {
			prev.handle.Release()
		}
		c.buffers[op.ID] = &d3dTrackedBuffer{
			id:       op.ID,
			desc:     *op.Buffer,
			mainDesc: mainDesc,
			hasCB:    hasCB,
			cbDesc:   cbDesc,
			cbShadow: shadow,
			handle:   handle,
		}
		return true

	case driver.GPUOpWriteBuffer:
		buf := c.buffers[op.ID]
		if buf == nil || len(op.Data) == 0 {
			return false
		}
		if buf.hasCB && len(buf.cbShadow) > 0 && op.Offset < uint64(len(buf.cbShadow)) {
			copy(buf.cbShadow[op.Offset:], op.Data)
		}
		hr, err := c.ops.WriteBuffer(buf, op.Offset, op.Data)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				return false
			}
			c.emitError(driver.GPUErrorFailed, err.Error())
			return false
		}
		return true

	case driver.GPUOpCreateTexture:
		if op.Texture == nil {
			return false
		}
		td, srv, rtv, dsv := d3dTexture2DDescriptor(*op.Texture)
		handle, hr, err := c.ops.CreateTexture(*op.Texture, td, srv, rtv, dsv)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				return false
			}
			c.emitError(d3dErrorCodeFromHR(hr, driver.GPUErrorFailed), err.Error())
			return false
		}
		if prev := c.textures[op.ID]; prev != nil && prev.handle != nil {
			prev.handle.Release()
		}
		c.textures[op.ID] = &d3dTrackedTexture{
			id:      op.ID,
			desc:    *op.Texture,
			texDesc: td,
			srvDesc: srv,
			rtvDesc: rtv,
			dsvDesc: dsv,
			handle:  handle,
		}
		return true

	case driver.GPUOpImportTexture:
		if op.External == nil {
			return false
		}
		ext := *op.External
		ext.Planes = slices.Clone(ext.Planes)
		handle, td, hr, err := c.ops.ImportTexture(ext)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				return false
			}
			c.emitError(d3dErrorCodeFromHR(hr, driver.GPUErrorFailed), err.Error())
			return false
		}
		if prev := c.textures[op.ID]; prev != nil && prev.handle != nil {
			prev.handle.Release()
		}
		c.textures[op.ID] = &d3dTrackedTexture{
			id: op.ID,
			desc: driver.GPUTextureDesc{
				Label:       ext.Label,
				Dimension:   driver.GPUDim2D,
				Width:       ext.Width,
				Height:      ext.Height,
				Layers:      1,
				MipLevels:   1,
				SampleCount: 1,
				Format:      ext.Format,
				Usage:       driver.GPUTextureSampled,
			},
			texDesc:     td,
			handle:      handle,
			external:    &ext,
			importBatch: c.importBatch,
		}
		return true

	case driver.GPUOpWriteTexture:
		tex := c.textures[op.ID]
		if tex == nil || tex.external != nil || len(op.Data) == 0 {
			return false
		}
		hr, err := c.ops.WriteTexture(tex, op.TextureDst, op.Data, op.DataLayout)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				return false
			}
			c.emitError(driver.GPUErrorFailed, err.Error())
			return false
		}
		return true

	case driver.GPUOpCreateSampler:
		if op.Sampler == nil {
			return false
		}
		sd := d3dSamplerDescriptor(*op.Sampler)
		handle, hr, err := c.ops.CreateSampler(sd)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				return false
			}
			c.emitError(d3dErrorCodeFromHR(hr, driver.GPUErrorFailed), err.Error())
			return false
		}
		if prev := c.samplers[op.ID]; prev != nil && prev.handle != nil {
			prev.handle.Release()
		}
		c.samplers[op.ID] = &d3dTrackedSampler{
			id:      op.ID,
			desc:    *op.Sampler,
			d3dDesc: sd,
			handle:  handle,
		}
		return true

	case driver.GPUOpCreateBindGroupLayout:
		if op.BindGroupLayout == nil {
			return false
		}
		cp := *op.BindGroupLayout
		c.layouts[op.ID] = &cp
		return true

	case driver.GPUOpCreateBindGroup:
		if op.BindGroup == nil {
			return false
		}
		entries := make(map[uint32]driver.GPUBindGroupEntry, len(op.BindGroup.Entries))
		for _, e := range op.BindGroup.Entries {
			entries[e.Binding] = e
		}
		c.bindGroups[op.ID] = &d3dTrackedBindGroup{
			id:      op.ID,
			layout:  op.BindGroup.Layout,
			entries: entries,
		}
		return true

	case driver.GPUOpCreatePipeline:
		if op.Pipeline == nil {
			return false
		}
		compiled, err := d3dCompilePipelineHLSL(op.Pipeline)
		if err != nil {
			c.emitError(driver.GPUErrorShaderCompile, err.Error())
			return false
		}
		elements, strides := d3dBuildInputElements(op.Pipeline.VertexBuffers)
		rs := d3dRasterizerDescriptor(op.Pipeline.Primitive, op.Pipeline.DepthStencil, op.Pipeline.SampleCount)
		dss := d3dDepthStencilDescriptor(op.Pipeline.DepthStencil)
		bs := d3dBlendDescriptor(op.Pipeline.Targets)
		handle, errCode, hr, err := c.ops.CreatePipeline(op.Pipeline, compiled, elements, rs, dss, bs)
		if err != nil {
			if c.checkDeviceLost(hr, err.Error()) {
				return false
			}
			if errCode == driver.GPUErrorNone {
				errCode = d3dErrorCodeFromHR(hr, driver.GPUErrorFailed)
			}
			c.emitError(errCode, err.Error())
			return false
		}
		if prev := c.pipelines[op.ID]; prev != nil && prev.handle != nil {
			prev.handle.Release()
		}
		c.pipelines[op.ID] = &d3dTrackedPipeline{
			id:        op.ID,
			desc:      *op.Pipeline,
			elements:  elements,
			vbStrides: strides,
			topology:  d3dPrimitiveTopology(op.Pipeline.Primitive.Topology),
			vsRegs:    compiled.VSRegisters,
			psRegs:    compiled.PSRegisters,
			handle:    handle,
		}
		return true
	}
	return true
}

func (c *d3dGPUController) execDestroy(op driver.GPUResourceOp) {
	switch op.Kind {
	case driver.GPUOpDestroyBuffer:
		if b, ok := c.buffers[op.ID]; ok {
			if b.handle != nil {
				b.handle.Release()
			}
			delete(c.buffers, op.ID)
		}
	case driver.GPUOpDestroyTexture:
		if t, ok := c.textures[op.ID]; ok {
			if t.handle != nil {
				t.handle.Release()
			}
			delete(c.textures, op.ID)
		}
	case driver.GPUOpDestroySampler:
		if s, ok := c.samplers[op.ID]; ok {
			if s.handle != nil {
				s.handle.Release()
			}
			delete(c.samplers, op.ID)
		}
	case driver.GPUOpDestroyBindGroupLayout:
		delete(c.layouts, op.ID)
	case driver.GPUOpDestroyBindGroup:
		delete(c.bindGroups, op.ID)
	case driver.GPUOpDestroyPipeline:
		if p, ok := c.pipelines[op.ID]; ok {
			if p.handle != nil {
				p.handle.Release()
			}
			delete(c.pipelines, op.ID)
		}
	}
}

// acquireExternal acquires the keyed mutex of each imported texture that frame's passes bind, once per shared handle within its import batch, and returns those it holds.
func (c *d3dGPUController) acquireExternal(frame driver.GPUFrame) []*d3dTrackedTexture {
	type sharedKey struct {
		batch  uint64
		handle uintptr
	}
	var held []*d3dTrackedTexture
	seen := map[sharedKey]bool{}
	for _, pass := range frame.Passes {
		for _, cmd := range pass.Commands {
			if cmd.Kind != driver.GPUCmdSetBindGroup {
				continue
			}
			bg := c.bindGroups[cmd.ID]
			if bg == nil {
				continue
			}
			for _, e := range bg.entries {
				t := c.textures[e.Texture]
				if e.Texture == 0 || t == nil || t.external == nil || !t.external.KeyedMutex {
					continue
				}
				key := sharedKey{batch: t.importBatch, handle: t.external.Handle}
				if seen[key] {
					continue
				}
				seen[key] = true
				hr, err := c.ops.AcquireKeyedMutex(t, t.external.AcquireKey, d3dKeyedMutexAcquireTimeoutMS)
				switch {
				case err != nil:
					c.emitError(driver.GPUErrorFailed, err.Error())
				case hr == d3dKeyedMutexWaitTimeout:
					c.emitError(driver.GPUErrorFailed, fmt.Sprintf("d3d11: imported texture %d: keyed mutex key %d not released within %d ms", t.id, t.external.AcquireKey, d3dKeyedMutexAcquireTimeoutMS))
				default:
					held = append(held, t)
				}
			}
		}
	}
	return held
}

// releaseExternal releases the keyed mutexes acquireExternal took on textures that are still open.
func (c *d3dGPUController) releaseExternal(held []*d3dTrackedTexture) {
	for _, t := range held {
		if c.textures[t.id] == t {
			c.ops.ReleaseKeyedMutex(t, t.external.ReleaseKey)
		}
	}
}

func (c *d3dGPUController) checkDeviceLost(hr uint32, msg string) bool {
	if d3dIsDeviceLostHR(hr) {
		c.NotifyDeviceLost(hr, msg)
		return true
	}
	if reason := c.ops.DeviceRemovedReason(); reason != 0 && d3dIsDeviceLostHR(reason) {
		c.NotifyDeviceLost(reason, msg)
		return true
	}
	return false
}

func (c *d3dGPUController) failReadbacks(rbs []driver.GPUResourceOp, msg string) {
	for _, op := range rbs {
		c.emitEvent(&driver.GPUEvent{
			Kind:       driver.GPUEventReadback,
			Generation: c.generation,
			ReadbackID: op.ReadbackID,
			Message:    msg,
		})
	}
}

func (c *d3dGPUController) emitError(code driver.GPUErrorCode, msg string) {
	c.emitEvent(&driver.GPUEvent{
		Kind:       driver.GPUEventError,
		Generation: c.generation,
		ErrorCode:  code,
		Message:    msg,
	})
}

func (c *d3dGPUController) emitEvent(ev *driver.GPUEvent) {
	if c.emit != nil && ev != nil {
		c.emit(ev)
	}
}

func d3dErrorCodeFromHR(hr uint32, fallback driver.GPUErrorCode) driver.GPUErrorCode {
	if hr == winHRErrOutOfMemory {
		return driver.GPUErrorOutOfMemory
	}
	if d3dIsDeviceLostHR(hr) {
		return driver.GPUErrorDeviceLost
	}
	return fallback
}

// d3dResolveBinding maps one HLSL RegisterBinding to the matching resource entry in the currently bound bind groups.
func d3dResolveBinding(rb d3dRegisterBinding, bound [8]*d3dTrackedBindGroup) (driver.GPUBindGroupEntry, bool) {
	if rb.Group >= uint32(len(bound)) {
		return driver.GPUBindGroupEntry{}, false
	}
	bg := bound[rb.Group]
	if bg == nil {
		return driver.GPUBindGroupEntry{}, false
	}
	e, ok := bg.entries[rb.Binding]
	return e, ok
}

// d3dBindingStageKind is a helper alias for readability when dispatching shaderir.BindingKind in native binding loops.
func d3dIsSRVBinding(k shaderir.BindingKind) bool {
	return k == shaderir.BindingTexture || k == shaderir.BindingStorageBufferRead
}
