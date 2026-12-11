//go:build darwin

package apple

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/imageload"
	"github.com/nsgo-dev/nsgo/internal/platform/objcblock"
	"github.com/nsgo-dev/nsgo/internal/platform/svgdecode"
)

var (
	cfDictionaryGetValue            func(dict, key uintptr) uintptr
	cfNumberGetValue                func(num uintptr, kind int, value unsafe.Pointer) bool
	cgImageGetWidth                 func(uintptr) int
	cgImageGetHeight                func(uintptr) int
	cgImageGetAlphaInfo             func(uintptr) uint32
	cgImageGetColorSpace            func(uintptr) uintptr
	cgImageCreateCopyWithColorSpace func(image, space uintptr) uintptr
	cgImageSourceCreateWithData     func(data, options uintptr) uintptr
	cgImageSourceCopyProperties     func(src uintptr, i int, options uintptr) uintptr
	cgImageSourceCreateImage        func(src uintptr, i int, options uintptr) uintptr
	cgImageSourceCreateThumbnail    func(src uintptr, i int, options uintptr) uintptr
	cgImageSourceGetCount           func(src uintptr) int
	cgColorSpaceCreateWithName      func(name uintptr) uintptr
	cgDataProviderCreateWithData    func(data uintptr) uintptr
	cgImageCreate                   func(w, h, bits, pixelBits, row int, space uintptr, info uint32, provider, decode uintptr, interpolate bool, intent int32) uintptr
	srgb                            uintptr
	cgExtendedLinearSRGB            uintptr
	cgITUR2100PQ                    uintptr
	cgITUR2100HLG                   uintptr
	cgDisplayP3                     uintptr
	cfTrue                          uintptr
	// The dictionaries of the animated formats, each with its delay keys
	// (unclamped first) and loop count.
	animatedKeys                  [][4]uintptr
	keyWidth, keyHeight, keyTurn  uintptr
	keyAlways, keyUpright, keyMax uintptr
	keyDecodeNow                  uintptr

	ciOnce    sync.Once
	ciContext objc.ID

	imageIOOnce        sync.Once
	hdrColorSpacesOnce sync.Once

	selNew, selRelease    = sel("new"), sel("release")
	selSetFrame           = sel("setFrame:")
	selSetContents        = sel("setContents:")
	selSetContentsGravity = sel("setContentsGravity:")
	selSetContentsScale   = sel("setContentsScale:")
	selSetMask            = sel("setMask:")
	selAddAnimation       = sel("addAnimation:forKey:")
	selNumberWithDouble   = sel("numberWithDouble:")
)

func loadImage(cf, cg uintptr) {
	reg := purego.RegisterLibFunc
	reg(&cfDictionaryGetValue, cf, "CFDictionaryGetValue")
	reg(&cfNumberGetValue, cf, "CFNumberGetValue")
	reg(&cgImageGetWidth, cg, "CGImageGetWidth")
	reg(&cgImageGetHeight, cg, "CGImageGetHeight")
	reg(&cgImageGetAlphaInfo, cg, "CGImageGetAlphaInfo")
	reg(&cgImageGetColorSpace, cg, "CGImageGetColorSpace")
	reg(&cgImageCreateCopyWithColorSpace, cg, "CGImageCreateCopyWithColorSpace")
	reg(&cgColorSpaceCreateWithName, cg, "CGColorSpaceCreateWithName")
	reg(&cgDataProviderCreateWithData, cg, "CGDataProviderCreateWithCFData")
	reg(&cgImageCreate, cg, "CGImageCreate")
	srgb = cgColorSpaceCreateWithName(constant(cg, "kCGColorSpaceSRGB"))
	cfTrue = constant(cf, "kCFBooleanTrue")
}

// ensureImageIO loads ImageIO.framework and binds its symbols and property
// keys once, on first raster image decode or encode, rather than in init().
func ensureImageIO() {
	imageIOOnce.Do(func() {
		io := load("/System/Library/Frameworks/ImageIO.framework/ImageIO")
		reg := purego.RegisterLibFunc
		reg(&cgImageSourceCreateWithData, io, "CGImageSourceCreateWithData")
		reg(&cgImageSourceCopyProperties, io, "CGImageSourceCopyPropertiesAtIndex")
		reg(&cgImageSourceCreateImage, io, "CGImageSourceCreateImageAtIndex")
		reg(&cgImageSourceCreateThumbnail, io, "CGImageSourceCreateThumbnailAtIndex")
		reg(&cgImageSourceGetCount, io, "CGImageSourceGetCount")
		for _, k := range [][4]string{
			{"kCGImagePropertyGIFDictionary", "kCGImagePropertyGIFUnclampedDelayTime", "kCGImagePropertyGIFDelayTime", "kCGImagePropertyGIFLoopCount"},
			{"kCGImagePropertyWebPDictionary", "kCGImagePropertyWebPUnclampedDelayTime", "kCGImagePropertyWebPDelayTime", "kCGImagePropertyWebPLoopCount"},
			{"kCGImagePropertyPNGDictionary", "kCGImagePropertyAPNGUnclampedDelayTime", "kCGImagePropertyAPNGDelayTime", "kCGImagePropertyAPNGLoopCount"},
		} {
			var keys [4]uintptr
			for i, name := range k {
				if sym, err := purego.Dlsym(io, name); err == nil && sym != 0 {
					keys[i] = **(**uintptr)(unsafe.Pointer(&sym))
				}
			}
			if keys[0] != 0 {
				animatedKeys = append(animatedKeys, keys)
			}
		}
		keyWidth = constant(io, "kCGImagePropertyPixelWidth")
		keyHeight = constant(io, "kCGImagePropertyPixelHeight")
		keyTurn = constant(io, "kCGImagePropertyOrientation")
		keyAlways = constant(io, "kCGImageSourceCreateThumbnailFromImageAlways")
		keyUpright = constant(io, "kCGImageSourceCreateThumbnailWithTransform")
		keyMax = constant(io, "kCGImageSourceThumbnailMaxPixelSize")
		keyDecodeNow = constant(io, "kCGImageSourceShouldCacheImmediately")
	})
}

// ensureHDRColorSpaces creates the wide-gamut and HDR color spaces used by
// Metal GPU views once, on first use, instead of during package init().
func ensureHDRColorSpaces() {
	hdrColorSpacesOnce.Do(func() {
		loadColorSpace := func(name string) uintptr {
			if sym, err := purego.Dlsym(cgLib, name); err == nil && sym != 0 {
				if ref := **(**uintptr)(unsafe.Pointer(&sym)); ref != 0 {
					return cgColorSpaceCreateWithName(ref)
				}
			}
			return 0
		}
		cgExtendedLinearSRGB = loadColorSpace("kCGColorSpaceExtendedLinearSRGB")
		cgITUR2100PQ = loadColorSpace("kCGColorSpaceITUR_2100_PQ")
		cgITUR2100HLG = loadColorSpace("kCGColorSpaceITUR_2100_HLG")
		cgDisplayP3 = loadColorSpace("kCGColorSpaceDisplayP3")
	})
}

// request is how an image view shows what it loads.
type request struct {
	mode     driver.ResizeMode
	view     CGSize  // the view's size in points; zero before layout
	ratio    float64 // the screen's pixels per point
	scale    float64 // the image's pixels per point at its natural size
	blur     float64 // points
	sampling driver.ImageSampling
	limit    int  // the longest side to decode at, in pixels; 0 for none
	still    bool // decode only the first frame
}

// pointsPerPixel returns how many points one pixel of a w×h image covers
// when r's view shows it; 0 when the view has no size yet.
func (r request) pointsPerPixel(w, h float64) float64 {
	if r.view.Width <= 0 || r.view.Height <= 0 || w <= 0 || h <= 0 {
		return 0
	}
	sx, sy := r.view.Width/w, r.view.Height/h
	switch r.mode {
	case driver.Contain:
		return min(sx, sy)
	case driver.Center:
		return 1 / r.scale
	case driver.ScaleDown:
		return min(sx, sy, 1/r.scale)
	}
	return max(sx, sy)
}

// maxPixels returns the longer side to decode a w×h image at so it stays
// sharp in the view, or 0 to decode all of it.
func (r request) maxPixels(w, h float64) float64 {
	long := max(w, h)
	if r.sampling == driver.ImageSamplingNearest || long <= 0 {
		return 0
	}
	m := 0.0
	if ppp := r.pointsPerPixel(w, h); ppp != 0 {
		if v := math.Ceil(long * ppp * r.ratio); v < long {
			m = v
		}
	}
	if limit := float64(r.limit); limit > 0 && limit < long && (m == 0 || limit < m) {
		return limit
	}
	return m
}

// decoded is a CGImage ImageIO decoded, released by its holder, and the
// source's upright size in pixels. An animated image also has its frames,
// the first being image, each shown for its delay, and its loop count (0
// repeats forever).
type decoded struct {
	image         uintptr
	width, height float64
	scale         float64
	// points is the natural size in points: an SVG's intrinsic size, else
	// the pixels over the scale its name declares.
	points driver.Size
	frames []uintptr
	delays []float64 // seconds
	loops  int
	alpha  map[uintptr]imageAlpha
}

const (
	// maxFrames bounds the frames of an animated image, as NSH's iOS does.
	maxFrames = 600
	// maxAnimationBytes bounds the total decoded pixel buffer of an animated
	// image, matching imagedecode.MaxAnimationBytes (48 MiB): larger animations
	// decode their first frame only.
	maxAnimationBytes = 48 << 20
	// maxBitmapPixels bounds a decoded bitmap, matching
	// imagedecode.MaxBitmapPixels (64 Mi pixels): larger ones are refused.
	maxBitmapPixels = 1 << 26
)

// checkBitmapSize refuses a bitmap without pixels or over maxBitmapPixels,
// matching imagedecode.checkBitmap.
func checkBitmapSize(w, h float64) error {
	if !(w > 0 && h > 0) || math.IsInf(w, 0) || math.IsInf(h, 0) {
		return errors.New("apple: image has no pixels")
	}
	if w > float64(maxBitmapPixels)/h || w*h > float64(maxBitmapPixels) {
		return fmt.Errorf("%w: %.0f×%.0f pixels", svgdecode.ErrTooLarge, w, h)
	}
	return nil
}

// animatedFramesFit reports whether frames of up to maxW×maxH pixels (scaled
// to maxSide on the longer side when maxSide > 0) fit within maxBitmapPixels
// per frame and maxAnimationBytes in total.
func animatedFramesFit(frames int, maxW, maxH, maxSide float64) bool {
	if maxW <= 0 || maxH <= 0 {
		return true
	}
	dw, dh := maxW, maxH
	if maxSide > 0 {
		if long := max(dw, dh); long > maxSide {
			scale := maxSide / long
			dw, dh = dw*scale, dh*scale
		}
	}
	if checkBitmapSize(dw, dh) != nil {
		return false
	}
	return animatedFrameLimit(frames, int(math.Ceil(dw)), int(math.Ceil(dh)), maxAnimationBytes) > 1
}

// animatedFrameLimit returns how many frames of a w×h animation fit within
// budget bytes, matching imagedecode's rule: all frames when they fit, or 1
// still frame when they exceed budget.
func animatedFrameLimit(frames, w, h int, budget int64) int {
	if frames <= 1 || budget <= 0 || w <= 0 || h <= 0 {
		return min(max(frames, 0), 1)
	}
	maxPixels := budget / 4
	if int64(w) > maxPixels/int64(h) {
		return 1
	}
	frameBytes := int64(w) * int64(h) * 4
	if int64(frames) > budget/frameBytes {
		return 1
	}
	return frames
}

// release releases the images d holds.
func (d *decoded) release() {
	Release(d.image)
	for _, f := range d.frames[min(len(d.frames), 1):] {
		Release(f)
	}
}

// animation reads the delays, loop count, and maximum frame dimensions of an
// animated source's frames; ok is false for a still one.
func animation(src uintptr) (delays []float64, loops int, maxW, maxH float64, ok bool) {
	n := min(cgImageSourceGetCount(src), maxFrames)
	if n < 2 {
		return nil, 0, 0, 0, false
	}
	for i := range n {
		delay := 0.1
		props := cgImageSourceCopyProperties(src, i, 0)
		if props != 0 {
			fw, fh := number(props, keyWidth), number(props, keyHeight)
			if number(props, keyTurn) >= 5 {
				fw, fh = fh, fw
			}
			maxW = max(maxW, fw)
			maxH = max(maxH, fh)
			for _, k := range animatedKeys {
				dict := cfDictionaryGetValue(props, k[0])
				if dict == 0 {
					continue
				}
				d := number(dict, k[1])
				if d <= 0 && k[2] != 0 {
					d = number(dict, k[2])
				}
				// Browsers show frames of 10 ms or less for 100 ms.
				if d > 0.01 {
					delay = d
				}
				if i == 0 && k[3] != 0 {
					loops = int(number(dict, k[3]))
				}
				break
			}
			Release(props)
		}
		delays = append(delays, delay)
	}
	return delays, loops, maxW, maxH, true
}

// decode decodes data upright and at once, at the size r shows it, in
// one of imagedecode's slots; it returns ctx's error if ctx ends first.
func decode(ctx context.Context, data []byte, r request) (decoded, error) {
	if len(data) == 0 {
		return decoded{}, errors.New("apple: empty image data")
	}
	done, err := svgdecode.Wait(ctx)
	if err != nil {
		return decoded{}, err
	}
	defer done()
	if svgdecode.Sniff(data) {
		return decodeSVG(data, r)
	}
	if driver.IsKTX2(data) {
		comp, err := driver.ParseKTX2(data)
		if err != nil {
			return decoded{}, err
		}
		return decodeCompressed(comp, r)
	}
	ensureImageIO()
	cfData := cfDataCreate(0, &data[0], len(data))
	defer Release(cfData)
	src := cgImageSourceCreateWithData(cfData, 0)
	if src == 0 {
		return decoded{}, errors.New("apple: unsupported image data")
	}
	defer Release(src)
	props := cgImageSourceCopyProperties(src, 0, 0)
	if props == 0 {
		return decoded{}, errors.New("apple: unsupported image data")
	}
	w, h := number(props, keyWidth), number(props, keyHeight)
	// EXIF orientations 5 to 8 turn the image a quarter.
	if number(props, keyTurn) >= 5 {
		w, h = h, w
	}
	Release(props)
	if !(w > 0 && h > 0) || math.IsInf(w, 0) || math.IsInf(h, 0) {
		return decoded{}, errors.New("apple: image has no pixels")
	}
	m := r.maxPixels(w, h)
	if m == 0 {
		if err := checkBitmapSize(w, h); err != nil {
			return decoded{}, err
		}
	} else {
		scale := m / max(w, h)
		if err := checkBitmapSize(w*scale, h*scale); err != nil {
			return decoded{}, err
		}
	}
	keys := []uintptr{keyAlways, keyUpright, keyDecodeNow}
	values := []uintptr{cfTrue, cfTrue, cfTrue}
	if m > 0 {
		n := float64Number(m)
		defer Release(n)
		keys, values = append(keys, keyMax), append(values, n)
	}
	opts := dictionary(keys, values)
	defer Release(opts)
	img := cgImageSourceCreateThumbnail(src, 0, opts)
	if img == 0 {
		return decoded{}, errors.New("apple: cannot decode the image")
	}
	// An animated image plays unblurred, as NSH's does.
	if !r.still && r.blur <= 0 {
		n := min(cgImageSourceGetCount(src), maxFrames)
		if animatedFrameLimit(n, cgImageGetWidth(img), cgImageGetHeight(img), maxAnimationBytes) > 1 {
			if delays, loops, maxW, maxH, ok := animation(src); ok && animatedFramesFit(len(delays), maxW, maxH, m) {
				d := decoded{image: img, width: w, height: h, scale: r.scale, points: pointsOf(w, h, r.scale), frames: make([]uintptr, 1, len(delays)), loops: loops}
				d.frames[0] = img
				for i := 1; i < len(delays); i++ {
					f := cgImageSourceCreateThumbnail(src, i, opts)
					if f == 0 {
						break
					}
					d.frames = append(d.frames, f)
				}
				if len(d.frames) > 1 {
					d.delays = delays[:len(d.frames)]
					return d, nil
				}
			}
		}
	}
	if r.blur > 0 {
		dw, dh := float64(cgImageGetWidth(img)), float64(cgImageGetHeight(img))
		radius := r.blur * r.ratio
		if ppp := (request{mode: r.mode, view: r.view, scale: r.scale * dw / w}).pointsPerPixel(dw, dh); ppp > 0 {
			radius = r.blur / ppp
		}
		if out := blur(img, radius); out != 0 {
			Release(img)
			img = out
		}
	}
	return decoded{image: img, width: w, height: h, scale: r.scale, points: pointsOf(w, h, r.scale)}, nil
}

// LoadStillImage loads artwork upright. It blocks and returns a retained
// CGImage for the caller to release.
func LoadStillImage(ctx context.Context, src driver.ImageSource) (uintptr, CGSize) {
	r := request{scale: uriScale(src.URI), ratio: 1, still: true}
	var img decoded
	if src.Pixels != nil {
		img = pixelsImage(src, r)
	} else if src.Compressed != nil {
		var err error
		img, err = decodeCompressed(src.Compressed, r)
		if err != nil {
			return 0, CGSize{}
		}
	} else {
		data, err := imageload.Load(ctx, src, nil)
		if err != nil || ctx.Err() != nil {
			return 0, CGSize{}
		}
		img, err = decode(ctx, data, r)
		if err != nil {
			return 0, CGSize{}
		}
	}
	return img.image, CGSize{Width: float64(img.points.Width), Height: float64(img.points.Height)}
}

// decodeSVG draws an SVG with Go's rasterizer for the pixels r's view
// shows it at: its shorter side as long as the view's longer side, so no
// resize mode enlarges the raster; at its own size for the screen before
// layout. Its size is the document's, in points.
func decodeSVG(data []byte, r request) (decoded, error) {
	cover := 0
	if r.view.Width > 0 && r.view.Height > 0 && r.mode != driver.Center {
		cover = int(math.Ceil(max(r.view.Width, r.view.Height) * max(r.ratio, 1)))
	}
	pix, w, h, size, err := svgdecode.Decode(data, cover, float32(max(r.ratio, 1)))
	if err != nil {
		return decoded{}, err
	}
	cg := rgbaImage(pix, w, h)
	if cg == 0 {
		return decoded{}, errors.New("apple: cannot make the SVG's image")
	}
	// Points per pixel of the raster: the contents scale that shows it at
	// the document's size.
	scale := float64(w) / max(float64(size.Width), 1)
	if r.blur > 0 {
		if out := blur(cg, r.blur*scale); out != 0 {
			Release(cg)
			cg = out
		}
	}
	return decoded{image: cg, width: math.Round(float64(size.Width)), height: math.Round(float64(size.Height)),
		scale: scale, points: size}, nil
}

// StillRGBA is a single decoded premultiplied RGBA bitmap for macOS cursors and
// menu icons, decoded with CoreGraphics for raster images and svgdecode for SVG.
type StillRGBA struct {
	Pix    []byte
	Width  int
	Height int
	Size   driver.Size
	IsSVG  bool
}

// DecodeStillRGBA decodes data into a premultiplied sRGB RGBA bitmap, using
// svgdecode for SVG and CoreGraphics for raster formats.
func DecodeStillRGBA(data []byte, cover int, scale float32) (*StillRGBA, error) {
	if len(data) == 0 {
		return nil, errors.New("apple: empty image data")
	}
	if svgdecode.Sniff(data) {
		pix, w, h, size, err := svgdecode.Decode(data, cover, scale)
		if err != nil {
			return nil, err
		}
		return &StillRGBA{Pix: pix, Width: w, Height: h, Size: size, IsSVG: true}, nil
	}
	r := request{scale: 1, ratio: 1, still: true}
	d, err := decode(context.Background(), data, r)
	if err != nil {
		return nil, err
	}
	if d.image == 0 {
		return nil, errors.New("apple: cannot decode the image")
	}
	defer Release(d.image)
	w, h := int(cgImageGetWidth(d.image)), int(cgImageGetHeight(d.image))
	if w <= 0 || h <= 0 {
		return nil, errors.New("apple: image has no pixels")
	}
	bitmapsLoaded.Do(loadBitmaps)
	const premultipliedLast = 1
	ctx := cgBitmapContextCreate(0, uintptr(w), uintptr(h), 8, uintptr(w*4), srgb, premultipliedLast)
	if ctx == 0 {
		return nil, errors.New("apple: cannot allocate RGBA bitmap")
	}
	defer Release(ctx)
	cgContextDrawImage(ctx, Rect(0, 0, float64(w), float64(h)), d.image)
	ptr := cgBitmapContextGetData(ctx)
	pix := make([]byte, w*h*4)
	copy(pix, unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&ptr))), w*h*4))
	return &StillRGBA{
		Pix:    pix,
		Width:  w,
		Height: h,
		Size:   driver.Size{Width: driver.Points(w), Height: driver.Points(h)},
	}, nil
}

// cgColorSpace returns the CoreGraphics CGColorSpaceRef for cs, defaulting to
// sRGB for ImageColorSpaceSRGB or if the requested named space is unavailable.
func cgColorSpace(cs driver.ImageColorSpace) uintptr {
	switch cs {
	case driver.ImageColorSpaceDisplayP3:
		ensureHDRColorSpaces()
		if cgDisplayP3 != 0 {
			return cgDisplayP3
		}
	case driver.ImageColorSpaceExtendedLinearSRGB:
		ensureHDRColorSpaces()
		if cgExtendedLinearSRGB != 0 {
			return cgExtendedLinearSRGB
		}
	}
	return srgb
}

// retagColorSpace returns a CGImage re-tagged with cs (releasing img when a
// copy is created), or img unchanged when cs is sRGB or retagging fails.
func retagColorSpace(img uintptr, cs driver.ImageColorSpace) uintptr {
	if img == 0 || cs == driver.ImageColorSpaceSRGB {
		return img
	}
	space := cgColorSpace(cs)
	if space == 0 || cgImageGetColorSpace(img) == space {
		return img
	}
	if tagged := cgImageCreateCopyWithColorSpace(img, space); tagged != 0 {
		Release(img)
		return tagged
	}
	return img
}

// RGBAImage returns a CGImage of a copy of pix, premultiplied RGBA rows of w
// pixels, or 0. The caller releases it with Release.
func RGBAImage(pix []byte, w, h int) uintptr { return rgbaImage(pix, w, h) }

// rgbaImage returns a CGImage of a copy of pix, premultiplied RGBA rows of w pixels, or 0.
func rgbaImage(pix []byte, w, h int) uintptr {
	return rgbaImageWithSpace(pix, w, h, srgb)
}

func rgbaImageInSpace(pix []byte, w, h int, cs driver.ImageColorSpace) uintptr {
	return rgbaImageWithSpace(pix, w, h, cgColorSpace(cs))
}

func rgbaImageWithSpace(pix []byte, w, h int, space uintptr) uintptr {
	if w <= 0 || h <= 0 || len(pix) < w*h*4 {
		return 0
	}
	if space == 0 {
		space = srgb
	}
	cfData := cfDataCreate(0, &pix[0], w*h*4)
	defer Release(cfData)
	provider := cgDataProviderCreateWithData(cfData)
	defer Release(provider)
	const premultipliedLast = 1
	return cgImageCreate(w, h, 8, 32, w*4, space, premultipliedLast, provider, 0, true, 0)
}

// pixelsImage makes a CGImage of src's pixels, as the core copied them, blurred as r asks: at once, on the main thread, with no load or decode. Its natural size is the one src declares, else a point a pixel.
func pixelsImage(src driver.ImageSource, r request) decoded {
	p := src.Pixels
	w, h := p.Rect.Dx(), p.Rect.Dy()
	img := rgbaImageInSpace(p.Pix, w, h, src.ColorSpace)
	if img == 0 {
		return decoded{}
	}
	if r.blur > 0 {
		radius := r.blur * r.ratio
		if ppp := (request{mode: r.mode, view: r.view, scale: 1}).pointsPerPixel(float64(w), float64(h)); ppp > 0 {
			radius = r.blur / ppp
		}
		if out := blur(img, radius); out != 0 {
			Release(img)
			img = out
		}
	}
	return decoded{image: img, width: float64(w), height: float64(h), scale: 1, points: pointsOf(float64(w), float64(h), 1)}
}

// pointsOf returns the natural size of a w×h image whose pixels per point
// are scale.
func pointsOf(w, h, scale float64) driver.Size {
	if scale <= 0 {
		scale = 1
	}
	return driver.Size{Width: driver.Points(w / scale), Height: driver.Points(h / scale)}
}

// ImageInfo answers an ItemImageInfo on a goroutine of its own: it loads
// the source, keeping its bytes for the views that show it next, and
// dispatches EventImageInfo with the size ImageIO reads, upright, or an
// SVG's in whole points.
func ImageInfo(it *driver.MountItem, dispatch func(driver.Event)) {
	item := *it
	go func() { dispatch(imageload.Info(&item, imageSize)) }()
}

// imageSize returns the size EventLoad reports for data.
func imageSize(data []byte) (driver.Size, error) {
	if len(data) == 0 {
		return driver.Size{}, errors.New("apple: empty image data")
	}
	if svgdecode.Sniff(data) {
		return svgdecode.Size(data)
	}
	if driver.IsKTX2(data) {
		return driver.KTX2Size(data)
	}
	return cgImageSize(data)
}

// cgImageSize returns the pixel dimensions of raster image bytes via ImageIO.
func cgImageSize(data []byte) (driver.Size, error) {
	if len(data) == 0 {
		return driver.Size{}, errors.New("apple: empty image data")
	}
	ensureImageIO()
	cfData := cfDataCreate(0, &data[0], len(data))
	defer Release(cfData)
	src := cgImageSourceCreateWithData(cfData, 0)
	if src == 0 {
		return driver.Size{}, errors.New("apple: unsupported image data")
	}
	defer Release(src)
	props := cgImageSourceCopyProperties(src, 0, 0)
	if props == 0 {
		return driver.Size{}, errors.New("apple: unsupported image data")
	}
	defer Release(props)
	w, h := number(props, keyWidth), number(props, keyHeight)
	if number(props, keyTurn) >= 5 {
		w, h = h, w
	}
	if w <= 0 || h <= 0 {
		return driver.Size{}, errors.New("apple: image has no pixels")
	}
	return driver.Size{Width: driver.Points(w), Height: driver.Points(h)}, nil
}

func number(dict, key uintptr) float64 {
	var v float64
	if n := cfDictionaryGetValue(dict, key); n != 0 {
		const float64Type = 6
		cfNumberGetValue(n, float64Type, unsafe.Pointer(&v))
	}
	return v
}

// blur returns a new CGImage of img blurred by radius pixels with
// CoreImage, or 0.
func blur(img uintptr, radius float64) (out uintptr) {
	ciOnce.Do(func() {
		load("/System/Library/Frameworks/CoreImage.framework/CoreImage")
		withPool(func() {
			ciContext = objc.ID(Class("CIContext")).Send(sel("contextWithOptions:"), objc.ID(0)).Send(sel("retain"))
		})
	})
	withPool(func() {
		in := objc.ID(Class("CIImage")).Send(sel("imageWithCGImage:"), img)
		extent := objc.Send[CGRect](in, sel("extent"))
		f := objc.ID(Class("CIFilter")).Send(sel("filterWithName:"), NSString("CIGaussianBlur"))
		f.Send(sel("setValue:forKey:"), in.Send(sel("imageByClampingToExtent")), NSString("inputImage"))
		f.Send(sel("setValue:forKey:"), objc.ID(Class("NSNumber")).Send(selNumberWithDouble, radius), NSString("inputRadius"))
		out = objc.Send[uintptr](ciContext, sel("createCGImage:fromRect:"), f.Send(sel("outputImage")), extent)
	})
	return out
}

// uriScale returns the pixels per point an "@2x"-style name declares.
func uriScale(uri string) float64 {
	base := uri
	if dot := strings.LastIndexByte(uri, '.'); dot > strings.LastIndexByte(uri, '/') {
		base = uri[:dot]
	}
	at := strings.LastIndexByte(base, '@')
	if at < 0 || !strings.HasSuffix(base, "x") {
		return 1
	}
	if f, err := strconv.ParseFloat(base[at+1:len(base)-1], 64); err == nil && f > 0 {
		return f
	}
	return 1
}

func hasSource(s driver.ImageSource) bool { return !s.Empty() }

func sameSource(a, b driver.ImageSource) bool {
	return a.URI == b.URI && len(a.Data) == len(b.Data) && (len(a.Data) == 0 || &a.Data[0] == &b.Data[0]) &&
		a.Compressed.Same(b.Compressed) && a.Pixels == b.Pixels && a.Offscreen.Same(b.Offscreen) && a.Version == b.Version
}

// ImageView shows an image view's source, and its placeholder until the
// source arrives, in a picture layer framed at the fitted rectangle
// inside a clipping layer it adds to the view's own, as NSH's does (the
// tint and its mask inside the picture). It loads them with imageload and
// decodes them with ImageIO on goroutines, at the size the view shows
// them. Its methods run on the main thread.
type ImageView struct {
	// Dispatch reports an event to the engine if the view listens for it.
	Dispatch func(driver.Event)
	// Changed runs on the main thread after rendered content changes,
	// including an asynchronous image load, for snapshot renderers.
	Changed func()
	// AlphaChanged enables picture hit testing and invalidates a cached hit
	// when the view shows a different image.
	AlphaChanged func()

	layer, picture, mask objc.ID
	config               driver.ImageConfig
	tint                 driver.Color
	corners              driver.ViewStyle // its corners: CornerRadius, Corners, ContinuousCorners
	bounds               CGSize
	ratio                float64

	image   uintptr // the CGImage shown, retained
	shown   decoded // what image was decoded from
	shownID uint64  // monotonic generation bumped each time shown changes
	source  bool    // whether image is the source rather than the placeholder
	reduced bool    // whether image is smaller than the source

	frameAnim frameAnimState

	load    int // numbers loads; an older load's results are dropped
	cancel  context.CancelFunc
	pending bool // a load waits for Start
	quiet   bool // the pending load decodes the source shown again, larger
	closed  bool
}

// NewDrawnImage is an ImageView with no layer, for a backend that draws
// it itself (Draw): changed runs on the main thread each time what it
// shows changes.
func NewDrawnImage(changed func()) *ImageView { return &ImageView{Changed: changed} }

// NewImageView adds an image layer to host, a view's layer.
func NewImageView(host objc.ID) *ImageView {
	layer := objc.ID(Class("CALayer"))
	iv := &ImageView{layer: layer.Send(selNew), picture: layer.Send(selNew)}
	iv.layer.Send(selSetMasksToBounds, true)
	iv.layer.Send(sel("addSublayer:"), iv.picture)
	iv.picture.Send(selRelease)
	host.Send(sel("addSublayer:"), iv.layer)
	iv.layer.Send(selRelease)
	return iv
}

// Configure sets the view's source and look. Start loads what changed.
func (iv *ImageView) Configure(c *driver.ImageConfig) {
	old := iv.config
	iv.config = *c
	switch {
	case !iv.testsAlpha():
		iv.shown.alpha = nil
	case old.HitTestAlpha == 0:
		iv.shown.prepareAlpha()
	}
	if iv.load == 0 || !sameSource(old.Source, c.Source) || !sameSource(old.Placeholder, c.Placeholder) ||
		old.BlurRadius != c.BlurRadius {
		iv.pending, iv.quiet = true, false
	} else if old.Sampling != c.Sampling && c.Sampling == driver.ImageSamplingNearest && (!iv.source || iv.reduced) {
		iv.pending, iv.quiet = true, iv.source
	} else if old.ResizeMode != c.ResizeMode && iv.source && iv.reduced {
		iv.pending, iv.quiet = true, true // the mode may show more pixels
	} else if old.MaxPixels != c.MaxPixels && iv.source {
		iv.pending, iv.quiet = true, true
	} else if old.Still != c.Still && c.Source.Pixels == nil && c.Source.Offscreen == nil && c.Source.Compressed == nil {
		iv.pending, iv.quiet = true, iv.source
	}
	iv.render(0)
}

// SetStyle applies what of a view's style the image layer draws: the
// tint and the corners.
func (iv *ImageView) SetStyle(vs *driver.ViewStyle) {
	iv.corners = driver.ViewStyle{CornerRadius: vs.CornerRadius, Corners: vs.Corners, ContinuousCorners: vs.ContinuousCorners}
	iv.setCorners()
	if vs.TintColor != iv.tint {
		iv.tint = vs.TintColor
		iv.render(0)
	}
}

// setCorners clips the image layer to every corner, leaving the view's own layer free to draw its outer shadow and outline (NeedsClipHolder).
func (iv *ImageView) setCorners() {
	if iv.layer == 0 {
		return
	}
	clip := iv.corners
	clip.Clip = true
	WithoutAnimation(func() {
		iv.layer.Send(selSetFrame, Rect(0, 0, iv.bounds.Width, iv.bounds.Height))
		ClipHolder(iv.layer, &clip, false)
	})
}

// Layout fits the image to the view's new size, decoding the source
// again when the view outgrows or shrinks well below the size it was
// decoded at.
func (iv *ImageView) Layout(size CGSize) {
	iv.bounds = size
	iv.setCorners()
	iv.render(0)
	if !iv.source || iv.pending {
		return
	}
	r, w, h := iv.request(iv.ratio), iv.shown.width, iv.shown.height
	if r.pointsPerPixel(w, h) == 0 {
		return
	}
	// maxPixels is 0 when the view needs all of the source.
	have := max(float64(cgImageGetWidth(iv.image)), float64(cgImageGetHeight(iv.image)))
	// A frame the app draws shows at its own size, so only a decoded
	// source shrinks.
	src := iv.config.Source
	if redecode(iv.reduced, src.Pixels == nil && src.Offscreen == nil && src.Compressed == nil, r.maxPixels(w, h), have) {
		iv.pending, iv.quiet = true, true
	}
}

// redecode reports whether an image decoded with have pixels along its
// longer side decodes again for a view that needs m (0: all of the
// source): when the view outgrows a reduced decode, or, for a source that
// decodes smaller, shrinks well below it.
func redecode(reduced, shrinks bool, m, have float64) bool {
	if reduced && (m == 0 || m > have*1.25) {
		return true
	}
	return shrinks && m > 0 && m <= have*0.75
}

func (iv *ImageView) request(ratio float64) request {
	return request{mode: iv.config.ResizeMode, view: iv.bounds, ratio: ratio,
		scale: uriScale(iv.config.Source.URI), blur: float64(iv.config.BlurRadius), sampling: iv.config.Sampling, limit: iv.config.MaxPixels, still: iv.config.Still}
}

// Start loads what Configure or Layout changed, for a screen of ratio
// pixels per point. Backends call it once a batch has sized the view.
func (iv *ImageView) Start(ratio float64) {
	if !iv.pending || iv.closed {
		return
	}
	if ratio <= 0 {
		ratio = 1
	}
	iv.ratio = ratio
	iv.pending = false
	if iv.cancel != nil {
		iv.cancel()
	}
	iv.load++
	if src := iv.config.Source; src.Pixels != nil {
		// A frame replaces the one shown in place: no blank, no events, no fade.
		iv.cancel = nil
		img := pixelsImage(src, iv.request(ratio))
		if iv.testsAlpha() && iv.config.BlurRadius <= 0 && img.image != 0 {
			p := src.Pixels
			img.alpha = map[uintptr]imageAlpha{img.image: {
				pixels: p.Pix[3:], width: p.Rect.Dx(), height: p.Rect.Dy(), row: p.Stride, step: 4,
			}}
		}
		iv.show(img, true, 0)
		return
	}
	if src := iv.config.Source; src.Offscreen != nil {
		iv.cancel = nil
		if fn := decodeOffscreen.Load(); fn != nil {
			iv.show((*fn)(src, iv.request(ratio)), true, 0)
		}
		return
	}
	if src := iv.config.Source; src.Compressed != nil {
		iv.cancel = nil
		img, err := decodeCompressed(src.Compressed, iv.request(ratio))
		if err != nil {
			if iv.Dispatch != nil {
				iv.Dispatch(driver.Event{Kind: driver.EventError, Text: err.Error()})
				iv.Dispatch(driver.Event{Kind: driver.EventLoadEnd})
			}
			return
		}
		if iv.testsAlpha() {
			img.prepareAlpha()
		}
		iv.show(img, true, 0)
		if iv.Dispatch != nil {
			iv.Dispatch(driver.Event{Kind: driver.EventLoad, Size: driver.Size{Width: driver.Points(img.width), Height: driver.Points(img.height)}})
			iv.Dispatch(driver.Event{Kind: driver.EventLoadEnd})
		}
		return
	}
	c := iv.config
	r := iv.request(ratio)
	alpha := iv.testsAlpha()
	quiet := iv.quiet
	iv.quiet = false
	n := iv.load
	if !alpha && hasSource(c.Source) {
		if key, ok := makeDecodedKey(c.Source, r); ok {
			if hit, found := decodedCache.get(key); found {
				iv.cancel = nil
				if !quiet && iv.Dispatch != nil {
					iv.Dispatch(driver.Event{Kind: driver.EventLoadStart})
				}
				iv.show(hit, true, 0)
				if !quiet && iv.Dispatch != nil {
					size := driver.Size{Width: driver.Points(hit.width), Height: driver.Points(hit.height)}
					OnMain(func() {
						if iv.load != n || iv.closed {
							return
						}
						iv.Dispatch(driver.Event{Kind: driver.EventLoad, Size: size})
						iv.Dispatch(driver.Event{Kind: driver.EventLoadEnd})
					})
				}
				return
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	iv.cancel = cancel
	if !quiet {
		iv.show(decoded{}, false, 0)
		if hasSource(c.Placeholder) {
			pr := r
			pr.scale = uriScale(c.Placeholder.URI)
			go iv.fetch(ctx, n, c.Placeholder, pr, false, true, alpha)
		}
	}
	if !hasSource(c.Source) {
		return
	}
	if !quiet {
		iv.Dispatch(driver.Event{Kind: driver.EventLoadStart})
	}
	go iv.fetch(ctx, n, c.Source, r, true, quiet, alpha)
}

// fetch loads and decodes src on a goroutine of its own, then shows it on
// the main thread unless a later load replaced this one, numbered n.
func (iv *ImageView) fetch(ctx context.Context, n int, src driver.ImageSource, r request, source, quiet, alpha bool) {
	var progress imageload.Progress
	if !quiet {
		var last time.Time
		progress = func(loaded, total int64) {
			if now := time.Now(); now.Sub(last) >= 100*time.Millisecond || loaded == total {
				last = now
				OnMain(func() {
					if iv.load == n {
						iv.Dispatch(driver.Event{Kind: driver.EventProgress, Loaded: loaded, Total: total})
					}
				})
			}
		}
	}
	data, err := imageload.Load(ctx, src, progress)
	if ctx.Err() != nil {
		return
	}
	var img decoded
	if err == nil {
		img, err = decode(ctx, data, r)
		if err == nil {
			if source {
				if key, ok := makeDecodedKey(src, r); ok {
					decodedCache.put(key, img)
				}
			}
			if alpha {
				img.prepareAlpha()
			}
		}
	}
	OnMain(func() {
		if iv.load != n || (!source && iv.source) {
			img.release()
			return
		}
		switch {
		case !source:
			if err == nil {
				iv.show(img, false, 0)
			}
		case err != nil:
			iv.Dispatch(driver.Event{Kind: driver.EventError, Text: err.Error()})
			iv.Dispatch(driver.Event{Kind: driver.EventLoadEnd})
		case quiet:
			iv.show(img, true, 0)
		default:
			iv.show(img, true, iv.config.FadeDuration)
			iv.Dispatch(driver.Event{Kind: driver.EventLoad, Size: driver.Size{Width: driver.Points(img.width), Height: driver.Points(img.height)}})
			iv.Dispatch(driver.Event{Kind: driver.EventLoadEnd})
		}
	})
}

func (iv *ImageView) show(img decoded, source bool, fade time.Duration) {
	iv.shown.release()
	if iv.testsAlpha() {
		img.prepareAlpha()
		defer iv.AlphaChanged()
	} else {
		img.alpha = nil
	}
	iv.image, iv.shown, iv.source = img.image, img, source && img.image != 0
	iv.shownID++
	iv.reduced = img.image != 0 && float64(cgImageGetWidth(img.image)) < img.width
	iv.render(fade)
}

// fitted returns where the picture goes in the view: core's fit of the
// shown image's natural size, or the size its source declares, by the
// resize mode and position.
func (iv *ImageView) fitted() CGRect {
	natural := iv.shown.points
	src := iv.config.Placeholder
	if iv.source {
		src = iv.config.Source
	}
	if size := src.Size; size.Width > 0 && size.Height > 0 {
		natural = size
	}
	box := driver.Size{Width: driver.Points(iv.bounds.Width), Height: driver.Points(iv.bounds.Height)}
	b := iv.config.ResizeMode.Fit(natural, box, iv.config.Position)
	return Rect(float64(b.Origin.X), float64(b.Origin.Y), float64(b.Size.Width), float64(b.Size.Height))
}

// render shows the image in the picture layer: as it is, or as a template
// the tint fills through a mask of the image's alpha.
func (iv *ImageView) render(fade time.Duration) {
	if iv.Changed != nil {
		defer iv.Changed()
	}
	if iv.layer == 0 {
		return
	}
	WithoutAnimation(func() {
		iv.layer.Send(selSetFrame, Rect(0, 0, iv.bounds.Width, iv.bounds.Height))
		fit := iv.fitted()
		iv.picture.Send(selSetFrame, fit)
		target := iv.picture
		if iv.tint == 0 {
			iv.picture.Send(selSetBackgroundColor, uintptr(0))
			iv.picture.Send(selSetMask, objc.ID(0))
		} else {
			if iv.mask == 0 {
				iv.mask = objc.ID(Class("CALayer")).Send(selNew)
			}
			iv.mask.Send(selSetFrame, Rect(0, 0, fit.Size.Width, fit.Size.Height))
			color := CGColor(iv.tint)
			iv.picture.Send(selSetBackgroundColor, color)
			Release(color)
			iv.picture.Send(selSetContents, uintptr(0))
			iv.picture.Send(selSetMask, iv.mask)
			target = iv.mask
		}
		if fade > 0 {
			t := objc.ID(Class("CATransition")).Send(sel("animation"))
			t.Send(sel("setType:"), NSString("fade"))
			t.Send(sel("setDuration:"), fade.Seconds())
			target.Send(selAddAnimation, t, NSString("contents"))
		}
		filter := "linear"
		if iv.config.Sampling == driver.ImageSamplingNearest {
			filter = "nearest"
		}
		target.Send(sel("setMinificationFilter:"), NSString(filter))
		target.Send(sel("setMagnificationFilter:"), NSString(filter))
		target.Send(selSetContents, iv.image)
		if removeFrom, add := iv.frameAnim.sync(target, iv.shownID, len(iv.shown.frames) > 1 && iv.tint == 0); removeFrom != 0 || add {
			key := NSString(frameAnimationKey)
			if removeFrom != 0 {
				removeFrom.Send(selRemoveAnimationForKey, key)
			}
			if add {
				target.Send(selAddAnimation, frameAnimation(&iv.shown), key)
			}
		}
		target.Send(selSetContentsGravity, NSString("resize"))
		scale := iv.shown.scale
		if scale <= 0 {
			scale = 1
		}
		target.Send(selSetContentsScale, scale)
	})
}

// Draw draws a drawn image's picture into ctx, a context of the view's
// box with its y axis down: fitted, clipped to the view's corners, and
// filled with the tint through its alpha where the style tints it.
func (iv *ImageView) Draw(ctx uintptr) {
	if iv.image == 0 || ctx == 0 {
		return
	}
	fit := iv.fitted()
	cgContextSaveGState(ctx)
	defer cgContextRestoreGState(ctx)
	w, h := iv.bounds.Width, iv.bounds.Height
	if radii := iv.corners.Radii(driver.Size{Width: driver.Points(w), Height: driver.Points(h)}); radii != (driver.Corners{}) {
		cgContextBeginPath(ctx)
		path := cgPath(driver.RoundedRect(nil, 0, 0, w, h, radii, iv.corners.ContinuousCorners, false))
		cgContextAddPath(ctx, path)
		Release(path)
		cgContextClip(ctx)
	} else {
		cgContextClipToRect(ctx, Rect(0, 0, w, h))
	}
	// Images draw bottom up: flip them into the top-down space.
	cgContextTranslateCTM(ctx, fit.Origin.X, fit.Origin.Y+fit.Size.Height)
	cgContextScaleCTM(ctx, 1, -1)
	box := Rect(0, 0, fit.Size.Width, fit.Size.Height)
	setImageSampling(ctx, iv.config.Sampling)
	if iv.tint == 0 {
		cgContextDrawImage(ctx, box, iv.image)
		return
	}
	cgContextClipToMask(ctx, box, iv.image)
	color := CGColor(iv.tint)
	cgContextSetFillColor(ctx, color)
	Release(color)
	cgContextFillRect(ctx, box)
}

// setImageSampling changes interpolation in a saved graphics state.
func setImageSampling(ctx uintptr, sampling driver.ImageSampling) {
	if sampling == driver.ImageSamplingNearest {
		const cgInterpolationNone = 1
		cgContextSetInterpolationQuality(ctx, cgInterpolationNone)
	}
}

// Close stops loading and lets the image go; the view is being deleted.
func (iv *ImageView) Close() {
	ForgetHolder(iv.layer)
	if iv.cancel != nil {
		iv.cancel()
	}
	iv.load++
	iv.closed = true
	if removeFrom, _ := iv.frameAnim.sync(0, 0, false); removeFrom != 0 {
		removeFrom.Send(selRemoveAnimationForKey, NSString(frameAnimationKey))
	}
	iv.shown.release()
	iv.image, iv.shown = 0, decoded{}
	iv.shownID++
	if iv.mask != 0 {
		iv.mask.Send(selRelease)
		iv.mask = 0
	}
}

const frameAnimationKey = "nsgoFrames"

var selRemoveAnimationForKey = sel("removeAnimationForKey:")

// frameAnimState tracks which layer currently holds the frameAnimationKey
// CAKeyframeAnimation and which decoded image generation it plays.
type frameAnimState struct {
	layer   objc.ID
	shownID uint64
}

// sync updates s for the desired animation attachment on target and reports
// which layer (if any) must have frameAnimationKey removed and whether a new
// animation must be added to target.
func (s *frameAnimState) sync(target objc.ID, shownID uint64, animate bool) (removeFrom objc.ID, add bool) {
	if !animate || target == 0 {
		if s.layer != 0 {
			removeFrom = s.layer
			*s = frameAnimState{}
		}
		return removeFrom, false
	}
	if s.layer == target && s.shownID == shownID {
		return 0, false
	}
	removeFrom = s.layer
	s.layer = target
	s.shownID = shownID
	return removeFrom, true
}

// frameAnimation plays an animated image's frames on its layer's contents,
// each for its delay: a discrete keyframe animation, which Core Animation
// runs without the app.
func frameAnimation(d *decoded) objc.ID {
	values := objc.ID(Class("NSMutableArray")).Send(sel("array"))
	times := objc.ID(Class("NSMutableArray")).Send(sel("array"))
	number := objc.ID(Class("NSNumber"))
	total := 0.0
	for _, delay := range d.delays {
		total += delay
	}
	at := 0.0
	for i, f := range d.frames {
		values.Send(sel("addObject:"), f)
		times.Send(sel("addObject:"), number.Send(selNumberWithDouble, at/total))
		at += d.delays[i]
	}
	times.Send(sel("addObject:"), number.Send(selNumberWithDouble, 1.0))
	anim := objc.ID(Class("CAKeyframeAnimation")).Send(sel("animationWithKeyPath:"), NSString("contents"))
	anim.Send(sel("setValues:"), values)
	anim.Send(sel("setKeyTimes:"), times)
	anim.Send(sel("setCalculationMode:"), NSString("discrete"))
	anim.Send(sel("setDuration:"), total)
	repeat := float32(math.Inf(1))
	if d.loops > 0 {
		repeat = float32(d.loops)
	}
	anim.Send(sel("setRepeatCount:"), repeat)
	// Keep the last frame once a counted loop ends.
	anim.Send(sel("setFillMode:"), NSString("forwards"))
	anim.Send(sel("setRemovedOnCompletion:"), false)
	return anim
}

// AnimateIn presents a modal's layer as a asks: sliding up from distance points below, or fading in, at up to rate, its screen's highest refresh rate (SetAnimationFrameRate), and calls done once the entrance finishes (at once when there is no animation). Reduced motion fades instead of sliding.
func AnimateIn(layer objc.ID, a driver.ModalAnimation, distance float64, rate int, reduceMotion bool, done func()) {
	if a == driver.ModalSlide && reduceMotion {
		a = driver.ModalFade
	}
	number := objc.ID(Class("NSNumber"))
	basic := objc.ID(Class("CABasicAnimation"))
	var anim objc.ID
	switch a {
	case driver.ModalSlide:
		anim = basic.Send(sel("animationWithKeyPath:"), NSString("transform.translation.y"))
		anim.Send(sel("setFromValue:"), number.Send(selNumberWithDouble, distance))
		anim.Send(sel("setDuration:"), 0.3)
		anim.Send(sel("setTimingFunction:"), objc.ID(Class("CAMediaTimingFunction")).Send(
			sel("functionWithName:"), NSString("easeOut")))
	case driver.ModalFade:
		anim = basic.Send(sel("animationWithKeyPath:"), NSString("opacity"))
		anim.Send(sel("setFromValue:"), number.Send(selNumberWithDouble, 0.0))
		anim.Send(sel("setDuration:"), 0.2)
	default:
		if done != nil {
			done()
		}
		return
	}
	SetAnimationFrameRate(anim, rate)
	if done != nil {
		tx := objc.ID(Class("CATransaction"))
		tx.Send(sel("begin"))
		block := objcblock.New(func(objc.Block) { done() })
		tx.Send(sel("setCompletionBlock:"), block)
		layer.Send(selAddAnimation, anim, NSString("nsgoPresent"))
		tx.Send(sel("commit"))
		block.Release()
		return
	}
	layer.Send(selAddAnimation, anim, NSString("nsgoPresent"))
}
