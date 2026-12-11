//go:build js && wasm

package canvas2d

import (
	"encoding/binary"
	"math"
	"sync"
	"syscall/js"

	"github.com/nsgo-dev/nsgo/internal/driver"
	"github.com/nsgo-dev/nsgo/internal/platform/wasmhost"
)

// atlasPlayer finds the loader's batch helper on first use. Without a
// loader, the same drawing operations go through syscall/js.
var atlasPlayer = sync.OnceValue(func() js.Value {
	return wasmhost.Field("drawAtlas")
})

func atlasColorParts(c driver.Color) (rgbTint driver.Color, alpha float32) {
	if c == 0 {
		return 0xffffffff, 1
	}
	a := c & 0xff
	if a == 0 {
		return 0xffffffff, 0
	}
	return c | 0xff, float32(a) / 255
}

func (p *Player) atlas(op *driver.DrawOp) {
	imgSrc := p.Drawing.Image(op)
	sprites := p.Drawing.AtlasSprites(op)
	if imgSrc == nil || len(sprites) == 0 {
		return
	}
	hasTint := false
	for _, sprite := range sprites {
		if rgb, a := atlasColorParts(sprite.Color); a != 0 && rgb != 0xffffffff {
			hasTint = true
			break
		}
	}
	effSrc := *imgSrc
	effSrc.ColorSpace = p.Drawing.ImageColorSpace(op)
	img, density, ok := p.Image(effSrc, hasTint)
	if !ok {
		return
	}
	var nw, nh int
	if hasTint {
		w, h := img.Get("width").Float(), img.Get("height").Float()
		if n := img.Get("naturalWidth"); n.Type() == js.TypeNumber {
			w, h = n.Float(), img.Get("naturalHeight").Float()
		}
		if w <= 0 || h <= 0 {
			return
		}
		nw, nh = int(w), int(h)
	}
	var tintIdx map[driver.Color]uint32
	var tintedImgs []js.Value
	resolveTint := func(rgb driver.Color) (uint32, bool) {
		if rgb == 0xffffffff {
			return 0, true
		}
		if idx, found := tintIdx[rgb]; found {
			return idx, idx != ^uint32(0)
		}
		if tintIdx == nil {
			tintIdx = map[driver.Color]uint32{}
		}
		tinted := p.tintedImage(img, nw, nh, rgb, effSrc.ColorSpace)
		if !tinted.Truthy() {
			tintIdx[rgb] = ^uint32(0)
			return 0, false
		}
		tintedImgs = append(tintedImgs, tinted)
		idx := uint32(len(tintedImgs))
		tintIdx[rgb] = idx
		return idx, true
	}

	p.Ctx.Set("imageSmoothingEnabled", op.Sampling != driver.ImageSamplingNearest)
	if draw := atlasPlayer(); draw.Type() == js.TypeFunction {
		data := make([]byte, 0, len(sprites)*48)
		for _, sprite := range sprites {
			rgb, spriteAlpha := atlasColorParts(sprite.Color)
			if spriteAlpha == 0 {
				continue
			}
			idx, ok := resolveTint(rgb)
			if !ok {
				continue
			}
			b, t := sprite.Rect, sprite.Transform
			for _, v := range [11]float32{
				float32(b.Origin.X), float32(b.Origin.Y), float32(b.Size.Width), float32(b.Size.Height),
				t.A, t.B, t.C, t.D, t.TX, t.TY, spriteAlpha,
			} {
				data = binary.LittleEndian.AppendUint32(data, math.Float32bits(v))
			}
			data = binary.LittleEndian.AppendUint32(data, idx)
		}
		if len(data) == 0 {
			return
		}
		packet := js.Global().Get("Uint8Array").New(len(data))
		js.CopyBytesToJS(packet, data)
		if len(tintedImgs) > 0 {
			tintsJS := js.Global().Get("Array").New(len(tintedImgs))
			for i, v := range tintedImgs {
				tintsJS.SetIndex(i, v)
			}
			draw.Invoke(p.Ctx, img, packet, density, tintsJS)
			return
		}
		draw.Invoke(p.Ctx, img, packet, density)
		return
	}
	ctx := p.Ctx
	alpha := ctx.Get("globalAlpha").Float()
	for _, sprite := range sprites {
		rgb, spriteAlpha := atlasColorParts(sprite.Color)
		if spriteAlpha == 0 {
			continue
		}
		idx, ok := resolveTint(rgb)
		if !ok {
			continue
		}
		src := img
		if idx > 0 {
			src = tintedImgs[idx-1]
		}
		b, t := sprite.Rect, sprite.Transform
		w, h := float64(b.Size.Width), float64(b.Size.Height)
		x, y := float64(b.Origin.X)*density, float64(b.Origin.Y)*density
		ctx.Set("globalAlpha", alpha*float64(spriteAlpha))
		if t.B == 0 && t.C == 0 && t.A > 0 && t.D > 0 {
			ctx.Call("drawImage", src, x, y, w*density, h*density, t.TX, t.TY, w*float64(t.A), h*float64(t.D))
			continue
		}
		ctx.Call("save")
		ctx.Call("transform", t.A, t.B, t.C, t.D, t.TX, t.TY)
		ctx.Call("drawImage", src, x, y, w*density, h*density, 0, 0, w, h)
		ctx.Call("restore")
	}
	ctx.Set("globalAlpha", alpha)
}
