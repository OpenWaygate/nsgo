package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	appStoreMaxPreviewBytes    = 500 * 1024 * 1024 // 500 MiB
	appStorePreviewMinDuration = 15.0              // seconds
	appStorePreviewMaxDuration = 30.0              // seconds
	appStorePreviewMaxFPS      = 30.05             // 30 fps with tiny container rounding slack

	googlePlayMaxGraphicBytes    = 1 * 1024 * 1024 // 1 MiB (icon, featureGraphic)
	googlePlayMaxScreenshotBytes = 8 * 1024 * 1024 // 8 MiB
	googlePlayScreenshotMinSide  = 320
	googlePlayScreenshotMaxSide  = 3840
	googlePlayWearMinSide        = 384

	pngMetadataScanLimit = 16 << 20 // 16 MiB bound on ancillary PNG chunks before IDAT
	mp4MaxBoxDepth       = 16
	mp4MaxContainerBytes = 32 << 20 // 32 MiB bound on moov/container metadata parsing
)

// mediaDimension is an exact accepted pixel size (width x height).
type mediaDimension struct {
	Width  int
	Height int
}

func (d mediaDimension) String() string {
	return fmt.Sprintf("%dx%d", d.Width, d.Height)
}

func portraitLandscapeDims(width, height int) []mediaDimension {
	return []mediaDimension{
		{Width: width, Height: height},
		{Width: height, Height: width},
	}
}

func singleOrientationDim(width, height int) []mediaDimension {
	return []mediaDimension{{Width: width, Height: height}}
}

func combineMediaDims(groups ...[]mediaDimension) []mediaDimension {
	var out []mediaDimension
	seen := map[mediaDimension]bool{}
	for _, g := range groups {
		for _, d := range g {
			if !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	slices.SortFunc(out, func(a, b mediaDimension) int {
		if c := cmp.Compare(a.Width, b.Width); c != 0 {
			return c
		}
		return cmp.Compare(a.Height, b.Height)
	})
	return out
}

func formatMediaDims(dims []mediaDimension) string {
	parts := make([]string, len(dims))
	for i, d := range dims {
		parts[i] = d.String()
	}
	return strings.Join(parts, ", ")
}

var (
	ascIPhone67Dims = combineMediaDims(
		portraitLandscapeDims(1260, 2736),
		portraitLandscapeDims(1290, 2796),
		portraitLandscapeDims(1320, 2868),
	)
	ascIPhone65Dims = combineMediaDims(
		portraitLandscapeDims(1242, 2688),
		portraitLandscapeDims(1284, 2778),
	)
	ascIPhone61Dims = combineMediaDims(
		portraitLandscapeDims(1179, 2556),
		portraitLandscapeDims(1206, 2622),
	)
	ascIPhone58Dims = combineMediaDims(
		portraitLandscapeDims(1080, 2340),
		portraitLandscapeDims(1125, 2436),
		portraitLandscapeDims(1170, 2532),
	)
	ascIPhone55Dims = combineMediaDims(portraitLandscapeDims(1242, 2208))
	ascIPhone47Dims = combineMediaDims(portraitLandscapeDims(750, 1334))
	ascIPhone40Dims = combineMediaDims(portraitLandscapeDims(640, 1136))
	ascIPhone35Dims = combineMediaDims(portraitLandscapeDims(640, 960))

	ascIPadPro3Gen129Dims = combineMediaDims(
		portraitLandscapeDims(2048, 2732),
		portraitLandscapeDims(2064, 2752),
	)
	ascIPadPro3Gen11Dims = combineMediaDims(
		portraitLandscapeDims(1488, 2266),
		portraitLandscapeDims(1640, 2360),
		portraitLandscapeDims(1668, 2388),
		portraitLandscapeDims(1668, 2420),
	)
	ascIPadPro129Dims = combineMediaDims(portraitLandscapeDims(2048, 2732))
	ascIPad105Dims    = combineMediaDims(portraitLandscapeDims(1668, 2224))
	ascIPad97Dims     = combineMediaDims(portraitLandscapeDims(1536, 2048))

	ascDesktopDims = combineMediaDims(
		singleOrientationDim(1280, 800),
		singleOrientationDim(1440, 900),
		singleOrientationDim(2560, 1600),
		singleOrientationDim(2880, 1800),
	)
	ascWatchUltraDims = combineMediaDims(
		singleOrientationDim(410, 502),
		singleOrientationDim(422, 514),
	)
	ascWatchSeries10Dims = singleOrientationDim(416, 496)
	ascWatchSeries7Dims  = singleOrientationDim(396, 484)
	ascWatchSeries4Dims  = singleOrientationDim(368, 448)
	ascWatchSeries3Dims  = singleOrientationDim(312, 390)
	ascAppleTVDims       = combineMediaDims(
		singleOrientationDim(1920, 1080),
		singleOrientationDim(3840, 2160),
	)
	ascVisionProDims = singleOrientationDim(3840, 2160)
)

// Official App Store Connect screenshotDisplayType accepted pixel dimensions
// (following rorkai/App-Store-Connect-CLI's screenshotcatalog, MIT).
var appStoreScreenshotDimensions = map[string][]mediaDimension{
	"APP_IPHONE_67":                  ascIPhone67Dims,
	"APP_IPHONE_65":                  ascIPhone65Dims,
	"APP_IPHONE_61":                  ascIPhone61Dims,
	"APP_IPHONE_58":                  ascIPhone58Dims,
	"APP_IPHONE_55":                  ascIPhone55Dims,
	"APP_IPHONE_47":                  ascIPhone47Dims,
	"APP_IPHONE_40":                  ascIPhone40Dims,
	"APP_IPHONE_35":                  ascIPhone35Dims,
	"APP_IPAD_PRO_3GEN_129":          ascIPadPro3Gen129Dims,
	"APP_IPAD_PRO_3GEN_11":           ascIPadPro3Gen11Dims,
	"APP_IPAD_PRO_129":               ascIPadPro129Dims,
	"APP_IPAD_105":                   ascIPad105Dims,
	"APP_IPAD_97":                    ascIPad97Dims,
	"APP_DESKTOP":                    ascDesktopDims,
	"APP_WATCH_ULTRA":                ascWatchUltraDims,
	"APP_WATCH_SERIES_10":            ascWatchSeries10Dims,
	"APP_WATCH_SERIES_7":             ascWatchSeries7Dims,
	"APP_WATCH_SERIES_4":             ascWatchSeries4Dims,
	"APP_WATCH_SERIES_3":             ascWatchSeries3Dims,
	"APP_APPLE_TV":                   ascAppleTVDims,
	"APP_APPLE_VISION_PRO":           ascVisionProDims,
	"IMESSAGE_APP_IPHONE_67":         ascIPhone67Dims,
	"IMESSAGE_APP_IPHONE_65":         ascIPhone65Dims,
	"IMESSAGE_APP_IPHONE_61":         ascIPhone61Dims,
	"IMESSAGE_APP_IPHONE_58":         ascIPhone58Dims,
	"IMESSAGE_APP_IPHONE_55":         ascIPhone55Dims,
	"IMESSAGE_APP_IPAD_PRO_3GEN_129": ascIPadPro3Gen129Dims,
	"IMESSAGE_APP_IPAD_PRO_3GEN_11":  ascIPadPro3Gen11Dims,
	"IMESSAGE_APP_IPAD_PRO_129":      ascIPadPro129Dims,
}

// Official App Store Connect previewType accepted video pixel dimensions.
var appStorePreviewDimensions = map[string][]mediaDimension{
	"IPHONE_67":         combineMediaDims(portraitLandscapeDims(886, 1920)),
	"IPHONE_65":         combineMediaDims(portraitLandscapeDims(886, 1920)),
	"IPHONE_61":         combineMediaDims(portraitLandscapeDims(886, 1920)),
	"IPHONE_58":         combineMediaDims(portraitLandscapeDims(886, 1920)),
	"IPHONE_55":         combineMediaDims(portraitLandscapeDims(1080, 1920)),
	"IPHONE_47":         combineMediaDims(portraitLandscapeDims(750, 1334), portraitLandscapeDims(1080, 1920)),
	"IPHONE_40":         combineMediaDims(portraitLandscapeDims(1080, 1920)),
	"IPHONE_35":         combineMediaDims(portraitLandscapeDims(640, 960), portraitLandscapeDims(1080, 1920)),
	"IPAD_PRO_3GEN_129": combineMediaDims(portraitLandscapeDims(1200, 1600)),
	"IPAD_PRO_3GEN_11":  combineMediaDims(portraitLandscapeDims(1200, 1600)),
	"IPAD_PRO_129":      combineMediaDims(portraitLandscapeDims(1200, 1600)),
	"IPAD_105":          combineMediaDims(portraitLandscapeDims(1200, 1600)),
	"IPAD_97":           combineMediaDims(portraitLandscapeDims(900, 1200), portraitLandscapeDims(1200, 1600)),
	"DESKTOP":           singleOrientationDim(1920, 1080),
	"APPLE_TV":          singleOrientationDim(1920, 1080),
	"APPLE_VISION_PRO":  singleOrientationDim(3840, 2160),
}

type listingImageInfo struct {
	Width    int
	Height   int
	Format   string
	Size     int64
	HasAlpha bool
	IsCMYK   bool
}

func sniffImageSignature(sig []byte) string {
	switch {
	case bytes.HasPrefix(sig, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case bytes.HasPrefix(sig, []byte("\xff\xd8\xff")):
		return "jpeg"
	case bytes.HasPrefix(sig, []byte("GIF87a")), bytes.HasPrefix(sig, []byte("GIF89a")):
		return "gif"
	case len(sig) >= 12 && bytes.Equal(sig[:4], []byte("RIFF")) && bytes.Equal(sig[8:12], []byte("WEBP")):
		return "webp"
	default:
		return ""
	}
}

func expectedImageFormatForExt(ext string) string {
	switch strings.ToLower(ext) {
	case ".png":
		return "png"
	case ".jpg", ".jpeg":
		return "jpeg"
	default:
		return ""
	}
}

// inspectListingImage validates file existence, extension, encoded image format,
// pixel dimensions, color space, and PNG alpha metadata without decoding full pixel buffers.
func inspectListingImage(absPath string, allowedExts []string) (listingImageInfo, error) {
	if err := validateMediaFile(absPath, allowedExts); err != nil {
		return listingImageInfo{}, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return listingImageInfo{}, fmt.Errorf("%s: %w", rel(absPath), err)
	}
	f, err := os.Open(absPath)
	if err != nil {
		return listingImageInfo{}, fmt.Errorf("%s: %w", rel(absPath), err)
	}
	defer f.Close()

	var sig [12]byte
	n, err := io.ReadFull(f, sig[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return listingImageInfo{}, fmt.Errorf("%s: %w", rel(absPath), err)
	}
	sniffed := sniffImageSignature(sig[:n])
	ext := strings.ToLower(filepath.Ext(absPath))
	expected := expectedImageFormatForExt(ext)
	if sniffed != "" && expected != "" && sniffed != expected {
		return listingImageInfo{}, fmt.Errorf("%s is %s data but has %s extension", rel(absPath), strings.ToUpper(sniffed), ext)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return listingImageInfo{}, fmt.Errorf("%s: %w", rel(absPath), err)
	}

	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return listingImageInfo{}, fmt.Errorf("%s: decode image header: %w", rel(absPath), err)
	}
	format = strings.ToLower(format)
	if expected != "" && format != expected {
		return listingImageInfo{}, fmt.Errorf("%s is %s data but has %s extension", rel(absPath), strings.ToUpper(format), ext)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return listingImageInfo{}, fmt.Errorf("%s has invalid image dimensions %dx%d", rel(absPath), cfg.Width, cfg.Height)
	}

	out := listingImageInfo{
		Width:  cfg.Width,
		Height: cfg.Height,
		Format: format,
		Size:   info.Size(),
		IsCMYK: cfg.ColorModel == color.CMYKModel,
	}
	if format == "png" {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return listingImageInfo{}, fmt.Errorf("%s: %w", rel(absPath), err)
		}
		hasAlpha, err := pngHasAlphaOrTransparency(f)
		if err != nil {
			return listingImageInfo{}, fmt.Errorf("%s: %w", rel(absPath), err)
		}
		out.HasAlpha = hasAlpha
	}
	return out, nil
}

// pngHasAlphaOrTransparency inspects PNG chunks prior to IDAT for an alpha channel
// (IHDR color type 4 or 6) or a tRNS transparency chunk.
func pngHasAlphaOrTransparency(r io.Reader) (bool, error) {
	limited := &io.LimitedReader{R: r, N: pngMetadataScanLimit}
	var sig [8]byte
	if _, err := io.ReadFull(limited, sig[:]); err != nil {
		return false, fmt.Errorf("read PNG signature: %w", err)
	}
	for {
		if limited.N < 8 {
			return false, errors.New("PNG metadata exceeds 16 MiB limit")
		}
		var hdr [8]byte
		if _, err := io.ReadFull(limited, hdr[:]); err != nil {
			return false, fmt.Errorf("read PNG chunk header: %w", err)
		}
		length := binary.BigEndian.Uint32(hdr[:4])
		if length > 0x7fffffff {
			return false, fmt.Errorf("invalid PNG chunk length %d", length)
		}
		chunkType := string(hdr[4:])
		if chunkType != "IDAT" && chunkType != "IEND" && int64(length)+4 > limited.N {
			return false, errors.New("PNG metadata exceeds 16 MiB limit")
		}
		switch chunkType {
		case "IHDR":
			if length != 13 {
				return false, fmt.Errorf("invalid PNG IHDR length %d", length)
			}
			var ihdr [13]byte
			if _, err := io.ReadFull(limited, ihdr[:]); err != nil {
				return false, fmt.Errorf("read PNG IHDR: %w", err)
			}
			// PNG color types: 4 = grayscale+alpha, 6 = truecolor+alpha.
			if ihdr[9] == 4 || ihdr[9] == 6 {
				return true, nil
			}
			length = 0
		case "tRNS":
			return true, nil
		case "IDAT", "IEND":
			return false, nil
		}
		if _, err := io.CopyN(io.Discard, limited, int64(length)+4); err != nil {
			return false, fmt.Errorf("read PNG chunk %s: %w", chunkType, err)
		}
	}
}

func suggestAppStoreDisplayTypes(width, height int, currentDisplayType string) []string {
	family := "APP_"
	if strings.HasPrefix(currentDisplayType, "IMESSAGE_") {
		family = "IMESSAGE_"
	}
	var matches []string
	for _, dt := range sortedMapKeys(appStoreScreenshotDimensions) {
		if dt == currentDisplayType || !strings.HasPrefix(dt, family) {
			continue
		}
		for _, dim := range appStoreScreenshotDimensions[dt] {
			if dim.Width == width && dim.Height == height {
				matches = append(matches, dt)
				break
			}
		}
	}
	return matches
}

// validateAppStoreScreenshot checks format, color space, alpha, and exact accepted
// pixel dimensions for an App Store Connect screenshot display type.
func validateAppStoreScreenshot(absPath, displayType string) error {
	img, err := inspectListingImage(absPath, []string{".png", ".jpg", ".jpeg"})
	if err != nil {
		return err
	}
	if img.IsCMYK {
		return fmt.Errorf("%s uses CMYK color space; App Store Connect requires RGB PNG or JPEG", rel(absPath))
	}
	if img.HasAlpha {
		return fmt.Errorf("%s has an alpha channel or transparency; App Store Connect requires RGB PNG or JPEG without alpha", rel(absPath))
	}
	allowed, ok := appStoreScreenshotDimensions[displayType]
	if !ok {
		return nil // unknown display type is already reported by listings.validate
	}
	actual := mediaDimension{Width: img.Width, Height: img.Height}
	if slices.Contains(allowed, actual) {
		return nil
	}
	hint := ""
	if suggestions := suggestAppStoreDisplayTypes(img.Width, img.Height, displayType); len(suggestions) > 0 {
		hint = fmt.Sprintf(" (matches: %s)", strings.Join(suggestions, ", "))
	}
	return fmt.Errorf("%s has unsupported size %s for %s (accepted: %s)%s",
		rel(absPath), actual, displayType, formatMediaDims(allowed), hint)
}

type previewVideoInfo struct {
	Width       int
	Height      int
	DurationSec float64
	FPS         float64
	Size        int64
}

// validateAppStorePreview checks file size, container structure, resolution,
// duration (15-30s), and frame rate (<= 30 fps) for an App Store Connect preview.
func validateAppStorePreview(absPath, previewType string) error {
	if err := validateMediaFile(absPath, []string{".mp4", ".mov", ".m4v"}); err != nil {
		return err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return fmt.Errorf("%s: %w", rel(absPath), err)
	}
	if info.Size() > appStoreMaxPreviewBytes {
		return fmt.Errorf("%s is %s (max 500 MB for App Store previews)", rel(absPath), formatSize(info.Size()))
	}
	video, err := inspectPreviewVideo(absPath, info.Size())
	if err != nil {
		return fmt.Errorf("%s: %w", rel(absPath), err)
	}
	if video.DurationSec < appStorePreviewMinDuration || video.DurationSec > appStorePreviewMaxDuration {
		return fmt.Errorf("%s has duration %.2fs for %s (accepted: 15-30s)", rel(absPath), video.DurationSec, previewType)
	}
	if video.FPS > appStorePreviewMaxFPS {
		return fmt.Errorf("%s has frame rate %.2f fps for %s (max 30 fps)", rel(absPath), video.FPS, previewType)
	}
	allowed, ok := appStorePreviewDimensions[previewType]
	if !ok {
		return nil // unknown preview type is already reported by listings.validate
	}
	actual := mediaDimension{Width: video.Width, Height: video.Height}
	if !slices.Contains(allowed, actual) {
		return fmt.Errorf("%s has unsupported size %s for %s (accepted: %s)",
			rel(absPath), actual, previewType, formatMediaDims(allowed))
	}
	return nil
}

// inspectPreviewVideo parses ISO BMFF / QuickTime boxes (mp4, m4v, mov) without
// external tools, seeking over mdat so large files inspect quickly.
func inspectPreviewVideo(absPath string, fileSize int64) (previewVideoInfo, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return previewVideoInfo{}, err
	}
	defer f.Close()

	var (
		hasContainerBox bool
		moovOffset      int64 = -1
		moovSize        int64
		offset          int64
	)
	for offset+8 <= fileSize {
		boxType, headerLen, boxSize, err := readMP4BoxHeader(f, offset, fileSize)
		if err != nil {
			return previewVideoInfo{}, fmt.Errorf("invalid MP4/MOV video container: %w", err)
		}
		if offset == 0 && !isValidMP4TopLevelBox(boxType) {
			return previewVideoInfo{}, fmt.Errorf("not a valid MP4/MOV video container (unexpected header %q)", boxType)
		}
		hasContainerBox = true
		if boxType == "moov" {
			moovOffset = offset + headerLen
			moovSize = boxSize - headerLen
			break
		}
		offset += boxSize
	}
	if !hasContainerBox || moovOffset < 0 || moovSize <= 0 {
		return previewVideoInfo{}, errors.New("not a valid MP4/MOV video (missing moov metadata box)")
	}
	if moovSize > mp4MaxContainerBytes {
		return previewVideoInfo{}, errors.New("MP4/MOV metadata box exceeds 32 MiB limit")
	}

	moov := make([]byte, moovSize)
	if _, err := f.ReadAt(moov, moovOffset); err != nil {
		return previewVideoInfo{}, fmt.Errorf("read video metadata: %w", err)
	}

	var movieDuration float64
	var videoTrack *mp4VideoTrack
	if err := walkMP4Boxes(moov, 0, func(boxType string, payload []byte) error {
		switch boxType {
		case "mvhd":
			if d, ok := parseMP4MovieHeaderDuration(payload); ok {
				movieDuration = d
			}
		case "trak":
			if trk := parseMP4Track(payload); trk != nil && trk.isVideo {
				if videoTrack == nil {
					videoTrack = trk
				}
			}
		}
		return nil
	}); err != nil {
		return previewVideoInfo{}, err
	}
	if videoTrack == nil {
		return previewVideoInfo{}, errors.New("MP4/MOV file contains no video track")
	}
	width, height := videoTrack.width, videoTrack.height
	if width <= 0 || height <= 0 {
		return previewVideoInfo{}, errors.New("MP4/MOV video track has no valid dimensions")
	}
	duration := movieDuration
	if duration <= 0 {
		duration = videoTrack.durationSec
	}
	if duration <= 0 {
		return previewVideoInfo{}, errors.New("MP4/MOV video has no valid duration")
	}
	return previewVideoInfo{
		Width:       width,
		Height:      height,
		DurationSec: duration,
		FPS:         videoTrack.fps,
		Size:        fileSize,
	}, nil
}

func isValidMP4TopLevelBox(boxType string) bool {
	switch boxType {
	case "ftyp", "moov", "mdat", "free", "skip", "wide", "pnot", "pdin", "uuid", "meta", "styp":
		return true
	default:
		return false
	}
}

func readMP4BoxHeader(r io.ReaderAt, offset, limit int64) (boxType string, headerLen, boxSize int64, err error) {
	var hdr [16]byte
	if _, err := r.ReadAt(hdr[:8], offset); err != nil {
		return "", 0, 0, err
	}
	size32 := binary.BigEndian.Uint32(hdr[:4])
	boxType = string(hdr[4:8])
	headerLen = 8
	switch size32 {
	case 0:
		boxSize = limit - offset
	case 1:
		if offset+16 > limit {
			return "", 0, 0, errors.New("truncated extended box header")
		}
		if _, err := r.ReadAt(hdr[8:16], offset+8); err != nil {
			return "", 0, 0, err
		}
		ext := binary.BigEndian.Uint64(hdr[8:16])
		if ext > math.MaxInt64 {
			return "", 0, 0, errors.New("box size overflow")
		}
		boxSize = int64(ext)
		headerLen = 16
	default:
		boxSize = int64(size32)
	}
	if boxSize < headerLen || offset+boxSize > limit {
		return "", 0, 0, fmt.Errorf("invalid box %q size %d", boxType, boxSize)
	}
	return boxType, headerLen, boxSize, nil
}

func walkMP4Boxes(data []byte, depth int, fn func(boxType string, payload []byte) error) error {
	if depth > mp4MaxBoxDepth {
		return errors.New("MP4/MOV box nesting too deep")
	}
	offset := 0
	for offset+8 <= len(data) {
		size32 := binary.BigEndian.Uint32(data[offset : offset+4])
		boxType := string(data[offset+4 : offset+8])
		headerLen := 8
		var boxSize int
		switch size32 {
		case 0:
			boxSize = len(data) - offset
		case 1:
			if offset+16 > len(data) {
				return errors.New("truncated extended MP4/MOV box")
			}
			ext := binary.BigEndian.Uint64(data[offset+8 : offset+16])
			if ext > uint64(len(data)-offset) {
				return fmt.Errorf("invalid MP4/MOV box %q size", boxType)
			}
			boxSize = int(ext)
			headerLen = 16
		default:
			boxSize = int(size32)
		}
		if boxSize < headerLen || offset+boxSize > len(data) {
			return fmt.Errorf("invalid MP4/MOV box %q size", boxType)
		}
		if err := fn(boxType, data[offset+headerLen:offset+boxSize]); err != nil {
			return err
		}
		offset += boxSize
	}
	return nil
}

func parseMP4MovieHeaderDuration(payload []byte) (float64, bool) {
	if len(payload) < 20 {
		return 0, false
	}
	version := payload[0]
	switch version {
	case 0:
		if len(payload) < 20 {
			return 0, false
		}
		timescale := binary.BigEndian.Uint32(payload[12:16])
		duration := binary.BigEndian.Uint32(payload[16:20])
		if timescale == 0 || duration == 0 {
			return 0, false
		}
		return float64(duration) / float64(timescale), true
	case 1:
		if len(payload) < 32 {
			return 0, false
		}
		timescale := binary.BigEndian.Uint32(payload[20:24])
		duration := binary.BigEndian.Uint64(payload[24:32])
		if timescale == 0 || duration == 0 {
			return 0, false
		}
		return float64(duration) / float64(timescale), true
	default:
		return 0, false
	}
}

type mp4VideoTrack struct {
	isVideo     bool
	width       int
	height      int
	codedWidth  int
	codedHeight int
	rotated     bool
	timescale   uint32
	durationSec float64
	fps         float64
}

func parseMP4Track(payload []byte) *mp4VideoTrack {
	trk := &mp4VideoTrack{}
	_ = walkMP4Boxes(payload, 1, func(boxType string, body []byte) error {
		switch boxType {
		case "tkhd":
			w, h, rotated := parseMP4TrackHeader(body)
			trk.width, trk.height, trk.rotated = w, h, rotated
		case "mdia":
			parseMP4Media(body, trk)
		}
		return nil
	})
	if trk.width == 0 || trk.height == 0 {
		trk.width, trk.height = trk.codedWidth, trk.codedHeight
	}
	if trk.rotated {
		trk.width, trk.height = trk.height, trk.width
	}
	return trk
}

func parseMP4TrackHeader(payload []byte) (width, height int, rotated bool) {
	if len(payload) < 84 {
		return 0, 0, false
	}
	version := payload[0]
	var matrixOffset, dimOffset int
	switch version {
	case 0:
		matrixOffset = 40
		dimOffset = 76
	case 1:
		if len(payload) < 96 {
			return 0, 0, false
		}
		matrixOffset = 52
		dimOffset = 88
	default:
		return 0, 0, false
	}
	// Fixed-point 16.16 display dimensions.
	w := int(math.Round(float64(binary.BigEndian.Uint32(payload[dimOffset:dimOffset+4])) / 65536.0))
	h := int(math.Round(float64(binary.BigEndian.Uint32(payload[dimOffset+4:dimOffset+8])) / 65536.0))
	// 3x3 transformation matrix [a, b, u, c, d, v, x, y, w] as 16.16 fixed-point.
	// A 90 or 270 degree rotation has a == 0, d == 0 and non-zero b, c.
	a := int32(binary.BigEndian.Uint32(payload[matrixOffset : matrixOffset+4]))
	b := int32(binary.BigEndian.Uint32(payload[matrixOffset+4 : matrixOffset+8]))
	c := int32(binary.BigEndian.Uint32(payload[matrixOffset+12 : matrixOffset+16]))
	d := int32(binary.BigEndian.Uint32(payload[matrixOffset+16 : matrixOffset+20]))
	rotated = a == 0 && d == 0 && b != 0 && c != 0
	return w, h, rotated
}

func parseMP4Media(payload []byte, trk *mp4VideoTrack) {
	_ = walkMP4Boxes(payload, 2, func(boxType string, body []byte) error {
		switch boxType {
		case "hdlr":
			if len(body) >= 12 && string(body[8:12]) == "vide" {
				trk.isVideo = true
			}
		case "mdhd":
			ts, dur := parseMP4MediaHeader(body)
			trk.timescale = ts
			if ts > 0 && dur > 0 {
				trk.durationSec = float64(dur) / float64(ts)
			}
		case "minf":
			_ = walkMP4Boxes(body, 3, func(bt string, b []byte) error {
				if bt == "stbl" {
					parseMP4SampleTable(b, trk)
				}
				return nil
			})
		}
		return nil
	})
}

func parseMP4MediaHeader(payload []byte) (timescale uint32, duration uint64) {
	if len(payload) < 20 {
		return 0, 0
	}
	switch payload[0] {
	case 0:
		return binary.BigEndian.Uint32(payload[12:16]), uint64(binary.BigEndian.Uint32(payload[16:20]))
	case 1:
		if len(payload) < 32 {
			return 0, 0
		}
		return binary.BigEndian.Uint32(payload[20:24]), binary.BigEndian.Uint64(payload[24:32])
	default:
		return 0, 0
	}
}

func parseMP4SampleTable(payload []byte, trk *mp4VideoTrack) {
	_ = walkMP4Boxes(payload, 4, func(boxType string, body []byte) error {
		switch boxType {
		case "stsd":
			// FullBox (4) + entry_count (4) + VisualSampleEntry (size 4, format 4, reserved 6, data_ref_idx 2, pre_defined/reserved 16, width 2, height 2)
			if len(body) >= 44 {
				entryCount := binary.BigEndian.Uint32(body[4:8])
				if entryCount > 0 {
					trk.codedWidth = int(binary.BigEndian.Uint16(body[40:42]))
					trk.codedHeight = int(binary.BigEndian.Uint16(body[42:44]))
				}
			}
		case "stts":
			if len(body) < 8 || trk.timescale == 0 {
				return nil
			}
			entryCount := binary.BigEndian.Uint32(body[4:8])
			var totalSamples, totalDelta uint64
			for i := range entryCount {
				pos := 8 + int(i)*8
				if pos+8 > len(body) {
					break
				}
				count := uint64(binary.BigEndian.Uint32(body[pos : pos+4]))
				delta := uint64(binary.BigEndian.Uint32(body[pos+4 : pos+8]))
				totalSamples += count
				totalDelta += count * delta
			}
			if totalSamples > 0 && totalDelta > 0 {
				trk.fps = float64(totalSamples) * float64(trk.timescale) / float64(totalDelta)
			}
		}
		return nil
	})
}

// validateGooglePlayImage checks format, file size, color space, alpha, and pixel
// dimensions / aspect ratio for a Google Play listing imageType.
func validateGooglePlayImage(absPath, imageType string) error {
	allowedExts := []string{".png", ".jpg", ".jpeg"}
	if imageType == "icon" {
		allowedExts = []string{".png"}
	}
	img, err := inspectListingImage(absPath, allowedExts)
	if err != nil {
		return err
	}
	if img.IsCMYK {
		return fmt.Errorf("%s uses CMYK color space; Google Play requires RGB PNG or JPEG", rel(absPath))
	}

	switch imageType {
	case "icon":
		if img.Size > googlePlayMaxGraphicBytes {
			return fmt.Errorf("%s is %s for icon (max 1 MB)", rel(absPath), formatSize(img.Size))
		}
		if img.Width != 512 || img.Height != 512 {
			return fmt.Errorf("%s has unsupported size %dx%d for icon (accepted: 512x512)", rel(absPath), img.Width, img.Height)
		}
		return nil

	case "featureGraphic":
		if img.Size > googlePlayMaxGraphicBytes {
			return fmt.Errorf("%s is %s for featureGraphic (max 1 MB)", rel(absPath), formatSize(img.Size))
		}
		if img.HasAlpha {
			return fmt.Errorf("%s for featureGraphic has an alpha channel or transparency; Google Play requires 24-bit PNG without alpha or JPEG", rel(absPath))
		}
		if img.Width != 1024 || img.Height != 500 {
			return fmt.Errorf("%s has unsupported size %dx%d for featureGraphic (accepted: 1024x500)", rel(absPath), img.Width, img.Height)
		}
		return nil

	case "wearScreenshots":
		if img.Size > googlePlayMaxScreenshotBytes {
			return fmt.Errorf("%s is %s for %s (max 8 MB)", rel(absPath), formatSize(img.Size), imageType)
		}
		if img.HasAlpha {
			return fmt.Errorf("%s for %s has an alpha channel or transparency; Google Play requires 24-bit PNG without alpha or JPEG", rel(absPath), imageType)
		}
		if img.Width != img.Height || img.Width < googlePlayWearMinSide || img.Width > googlePlayScreenshotMaxSide {
			return fmt.Errorf("%s has unsupported size %dx%d for %s (accepted: 384-3840 px square 1:1)", rel(absPath), img.Width, img.Height, imageType)
		}
		return nil

	case "tvScreenshots":
		if img.Size > googlePlayMaxScreenshotBytes {
			return fmt.Errorf("%s is %s for %s (max 8 MB)", rel(absPath), formatSize(img.Size), imageType)
		}
		if img.HasAlpha {
			return fmt.Errorf("%s for %s has an alpha channel or transparency; Google Play requires 24-bit PNG without alpha or JPEG", rel(absPath), imageType)
		}
		shortSide := min(img.Width, img.Height)
		longSide := max(img.Width, img.Height)
		if shortSide < googlePlayScreenshotMinSide || longSide > googlePlayScreenshotMaxSide || img.Width <= img.Height || longSide > 2*shortSide {
			return fmt.Errorf("%s has unsupported size %dx%d for %s (accepted: landscape 320-3840 px per side, max 2:1 aspect ratio)", rel(absPath), img.Width, img.Height, imageType)
		}
		return nil

	case "phoneScreenshots", "sevenInchScreenshots", "tenInchScreenshots":
		if img.Size > googlePlayMaxScreenshotBytes {
			return fmt.Errorf("%s is %s for %s (max 8 MB)", rel(absPath), formatSize(img.Size), imageType)
		}
		if img.HasAlpha {
			return fmt.Errorf("%s for %s has an alpha channel or transparency; Google Play requires 24-bit PNG without alpha or JPEG", rel(absPath), imageType)
		}
		shortSide := min(img.Width, img.Height)
		longSide := max(img.Width, img.Height)
		if shortSide < googlePlayScreenshotMinSide || longSide > googlePlayScreenshotMaxSide || longSide > 2*shortSide {
			return fmt.Errorf("%s has unsupported size %dx%d for %s (accepted: 320-3840 px per side, max 2:1 aspect ratio)", rel(absPath), img.Width, img.Height, imageType)
		}
		return nil

	default:
		return nil // unknown screenshot type is already reported by listings.validate
	}
}

func fileSHA256Hex(absPath string) (string, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type mediaActionKind string

const (
	mediaActionKeep   mediaActionKind = "keep"
	mediaActionUpload mediaActionKind = "upload"
	mediaActionDelete mediaActionKind = "delete"
)

type mediaFileAction struct {
	Kind     mediaActionKind
	FileName string
	AssetID  string
}

// mediaSetPlan summarizes the incremental reconciliation plan for one store media set.
type mediaSetPlan struct {
	Store     string // "appstore" or "play"
	Locale    string
	MediaKind string // "screenshots", "previews", "featureGraphic", "icon"
	SetType   string // displayType or imageType
	Offline   bool
	Actions   []mediaFileAction
	Reorder   bool
}

func (p mediaSetPlan) counts() (keep, upload, del int) {
	for _, a := range p.Actions {
		switch a.Kind {
		case mediaActionKeep:
			keep++
		case mediaActionUpload:
			upload++
		case mediaActionDelete:
			del++
		}
	}
	return keep, upload, del
}

func formatMediaSetPlan(p mediaSetPlan) []string {
	label := fmt.Sprintf("%s %s %s", p.Store, p.Locale, p.SetType)
	if p.Offline {
		lines := []string{fmt.Sprintf("%s: %d file(s) validated (offline; remote not checked)", label, len(p.Actions))}
		for _, a := range p.Actions {
			lines = append(lines, fmt.Sprintf("  valid  %s", a.FileName))
		}
		return lines
	}
	keep, upload, del := p.counts()
	var lines []string
	if upload == 0 && del == 0 && !p.Reorder {
		lines = append(lines, fmt.Sprintf("%s: up to date (keep %d)", label, keep))
	} else {
		summary := fmt.Sprintf("%s: keep %d, upload %d, delete %d", label, keep, upload, del)
		if p.Reorder {
			summary += ", reorder"
		}
		lines = append(lines, summary)
	}
	for _, a := range p.Actions {
		switch a.Kind {
		case mediaActionKeep:
			lines = append(lines, fmt.Sprintf("  keep   %s", a.FileName))
		case mediaActionUpload:
			lines = append(lines, fmt.Sprintf("  upload %s", a.FileName))
		case mediaActionDelete:
			name := a.FileName
			if name == "" {
				name = a.AssetID
			}
			if a.AssetID != "" && name != a.AssetID {
				lines = append(lines, fmt.Sprintf("  delete %s (id: %s)", name, a.AssetID))
			} else {
				lines = append(lines, fmt.Sprintf("  delete %s", name))
			}
		}
	}
	return lines
}

// ascRemoteMediaItem is a screenshot or preview already stored in an App Store Connect set.
type ascRemoteMediaItem struct {
	ID       string
	FileName string
	Checksum string // lowercase MD5 hex (sourceFileChecksum)
	Failed   bool
}

type ascMediaSlot struct {
	FilePath    string
	KeptID      string // non-empty when an existing remote asset is kept
	NeedsUpload bool
}

// ascMediaSyncPlan describes the exact minimal mutations to reconcile an App Store Connect set.
type ascMediaSyncPlan struct {
	Slots              []ascMediaSlot
	ToUpload           []int // indices into Slots
	DeleteBeforeUpload []ascRemoteMediaItem
	DeleteAfterUpload  []ascRemoteMediaItem
	NeedsReorder       bool
	Summary            mediaSetPlan
}

// planAppStoreMediaSet compares local files (by MD5) against remote App Store Connect items,
// keeping identical assets, deleting only obsolete ones (respecting maxItems during upload),
// and checking whether a relationship reorder PATCH is required to preserve local order.
func planAppStoreMediaSet(locale, mediaKind, setType string, localFiles, localMD5 []string, remote []ascRemoteMediaItem, maxItems int) ascMediaSyncPlan {
	// Index reusable remote items by lowercase MD5 checksum, preserving order.
	available := map[string][]int{}
	for i, item := range remote {
		sum := strings.ToLower(strings.TrimSpace(item.Checksum))
		if item.ID == "" || sum == "" || item.Failed {
			continue
		}
		available[sum] = append(available[sum], i)
	}

	usedRemote := make([]bool, len(remote))
	slots := make([]ascMediaSlot, len(localFiles))
	var toUpload []int
	var actions []mediaFileAction

	for i, path := range localFiles {
		sum := strings.ToLower(localMD5[i])
		if indices := available[sum]; len(indices) > 0 {
			remoteIdx := indices[0]
			available[sum] = indices[1:]
			usedRemote[remoteIdx] = true
			id := remote[remoteIdx].ID
			slots[i] = ascMediaSlot{FilePath: path, KeptID: id}
			actions = append(actions, mediaFileAction{
				Kind:     mediaActionKeep,
				FileName: filepath.Base(path),
				AssetID:  id,
			})
		} else {
			slots[i] = ascMediaSlot{FilePath: path, NeedsUpload: true}
			toUpload = append(toUpload, i)
			actions = append(actions, mediaFileAction{
				Kind:     mediaActionUpload,
				FileName: filepath.Base(path),
			})
		}
	}

	var obsolete []ascRemoteMediaItem
	for i, item := range remote {
		if !usedRemote[i] && item.ID != "" {
			obsolete = append(obsolete, item)
			actions = append(actions, mediaFileAction{
				Kind:     mediaActionDelete,
				FileName: item.FileName,
				AssetID:  item.ID,
			})
		}
	}

	// Delete only enough obsolete items before upload to stay within the set's item cap
	// (e.g., 10 screenshots or 3 previews), keeping the rest until uploads succeed.
	deleteBefore := min(max(0, len(remote)+len(toUpload)-maxItems), len(obsolete))

	// Predict resulting order if no reorder PATCH were sent:
	// kept remote items keep their original relative order, followed by newly uploaded items in upload order.
	var predicted []string
	for i, item := range remote {
		if usedRemote[i] {
			predicted = append(predicted, item.ID)
		}
	}
	for _, slotIdx := range toUpload {
		predicted = append(predicted, fmt.Sprintf("__new_%d", slotIdx))
	}
	desired := make([]string, len(slots))
	for i, slot := range slots {
		if slot.NeedsUpload {
			desired[i] = fmt.Sprintf("__new_%d", i)
		} else {
			desired[i] = slot.KeptID
		}
	}
	needsReorder := !slices.Equal(predicted, desired)

	return ascMediaSyncPlan{
		Slots:              slots,
		ToUpload:           toUpload,
		DeleteBeforeUpload: obsolete[:deleteBefore],
		DeleteAfterUpload:  obsolete[deleteBefore:],
		NeedsReorder:       needsReorder,
		Summary: mediaSetPlan{
			Store:     storeTargetAppStore,
			Locale:    locale,
			MediaKind: mediaKind,
			SetType:   setType,
			Actions:   actions,
			Reorder:   needsReorder,
		},
	}
}

// playRemoteImage is an image already stored on Google Play for a locale and imageType.
type playRemoteImage struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	SHA1   string `json:"sha1"`
	SHA256 string `json:"sha256"`
}

// playMediaSyncPlan describes the minimal order-preserving reconciliation for a Google Play imageType.
// Because Android Publisher v3 has no reorder endpoint and appends uploaded images at the end,
// preserving order keeps the longest matching prefix untouched, deletes only the differing remote
// suffix, and uploads only the differing local suffix in order.
type playMediaSyncPlan struct {
	KeepPrefix int
	DeleteAll  bool
	ToDelete   []playRemoteImage
	ToUpload   []string
	Summary    mediaSetPlan
}

func planGooglePlayImageSet(locale, mediaKind, imageType string, localFiles, localSHA256 []string, remote []playRemoteImage) playMediaSyncPlan {
	prefix := 0
	for prefix < len(localFiles) && prefix < len(remote) {
		remoteHash := strings.ToLower(strings.TrimSpace(remote[prefix].SHA256))
		if remoteHash == "" || remoteHash != strings.ToLower(localSHA256[prefix]) {
			break
		}
		prefix++
	}

	var actions []mediaFileAction
	for i := range prefix {
		actions = append(actions, mediaFileAction{
			Kind:     mediaActionKeep,
			FileName: filepath.Base(localFiles[i]),
			AssetID:  remote[i].ID,
		})
	}
	toDelete := remote[prefix:]
	for _, img := range toDelete {
		actions = append(actions, mediaFileAction{
			Kind:    mediaActionDelete,
			AssetID: img.ID,
		})
	}
	toUpload := localFiles[prefix:]
	for _, f := range toUpload {
		actions = append(actions, mediaFileAction{
			Kind:     mediaActionUpload,
			FileName: filepath.Base(f),
		})
	}

	return playMediaSyncPlan{
		KeepPrefix: prefix,
		DeleteAll:  prefix == 0 && len(toDelete) > 0,
		ToDelete:   toDelete,
		ToUpload:   toUpload,
		Summary: mediaSetPlan{
			Store:     storeTargetPlay,
			Locale:    locale,
			MediaKind: mediaKind,
			SetType:   imageType,
			Actions:   actions,
		},
	}
}

func buildOfflineMediaPlans(listings *storeListings, stores []string) []mediaSetPlan {
	var plans []mediaSetPlan
	if slices.Contains(stores, storeTargetAppStore) {
		for _, loc := range listings.Locales {
			a := loc.AppStore
			for _, dt := range sortedMapKeys(a.Screenshots) {
				files := a.Screenshots[dt]
				if len(files) == 0 {
					continue
				}
				plans = append(plans, offlineMediaPlan(storeTargetAppStore, a.Locale, "screenshots", dt, files))
			}
			for _, pt := range sortedMapKeys(a.Previews) {
				files := a.Previews[pt]
				if len(files) == 0 {
					continue
				}
				plans = append(plans, offlineMediaPlan(storeTargetAppStore, a.Locale, "previews", pt, files))
			}
		}
	}
	if slices.Contains(stores, storeTargetPlay) {
		for _, loc := range listings.Locales {
			g := loc.GooglePlay
			for _, imgType := range sortedMapKeys(g.Screenshots) {
				files := g.Screenshots[imgType]
				if len(files) == 0 {
					continue
				}
				plans = append(plans, offlineMediaPlan(storeTargetPlay, g.Locale, "screenshots", imgType, files))
			}
			if g.FeatureGraphic != "" {
				plans = append(plans, offlineMediaPlan(storeTargetPlay, g.Locale, "featureGraphic", "featureGraphic", []string{g.FeatureGraphic}))
			}
			if g.Icon != "" {
				plans = append(plans, offlineMediaPlan(storeTargetPlay, g.Locale, "icon", "icon", []string{g.Icon}))
			}
		}
	}
	return plans
}

func offlineMediaPlan(store, locale, mediaKind, setType string, files []string) mediaSetPlan {
	actions := make([]mediaFileAction, len(files))
	for i, f := range files {
		actions[i] = mediaFileAction{Kind: mediaActionUpload, FileName: filepath.Base(f)}
	}
	return mediaSetPlan{
		Store:     store,
		Locale:    locale,
		MediaKind: mediaKind,
		SetType:   setType,
		Offline:   true,
		Actions:   actions,
	}
}

func printMediaPlans(out io.Writer, plans []mediaSetPlan) {
	for _, p := range plans {
		lines := formatMediaSetPlan(p)
		for i, l := range lines {
			if out != nil {
				_, _ = fmt.Fprintln(out, l)
			} else if i == 0 {
				note("%s", l)
			} else {
				detail("%s", strings.TrimPrefix(l, "  "))
			}
		}
	}
}
