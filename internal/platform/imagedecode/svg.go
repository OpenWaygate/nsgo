//go:build !nsgo_noimagedecode

package imagedecode

import (
	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/svgdecode"
)

// SVGSize returns an SVG's intrinsic size in points: its width and height,
// one of them and its viewBox's aspect ratio, or its viewBox's size.
func SVGSize(data []byte) (driver.Size, error) { return svgdecode.Size(data) }

// decodeSVG draws an SVG at the size opts asks for. Its currentColor is
// black, as an image has no text color to inherit.
func decodeSVG(data []byte, opts Options) (*Image, error) {
	pix, width, height, size, err := svgdecode.Decode(data, opts.Cover, opts.Scale)
	if err != nil {
		return nil, err
	}
	return &Image{
		Width:  width,
		Height: height,
		Size:   size,
		Frames: []Frame{{Pix: pix}},
	}, nil
}
