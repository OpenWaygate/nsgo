package windows

import (
	"encoding/binary"
	"math"
	"sync"

	"github.com/nsgo-dev/nsgo/internal/driver"
)

// displayWideColor reports whether the active display supports wide color
// (Advanced Color / HDR active on Windows).
func displayWideColor(displays []driver.DisplayInfo, displayID string) bool {
	for _, d := range displays {
		if d.ID == displayID {
			return d.HDR
		}
	}
	for _, d := range displays {
		if d.Main {
			return d.HDR
		}
	}
	return false
}

// displayP3ICCProfile returns a self-contained ICC v2.1.0 Display P3 RGB
// matrix/TRC profile for ID2D1DeviceContext::CreateColorContext.
var displayP3ICCProfile = sync.OnceValue(func() []byte {
	return buildDisplayP3ICCProfile()
})

func buildDisplayP3ICCProfile() []byte {
	type iccTag struct {
		sig  [4]byte
		data []byte
	}
	s15f16 := func(v float64) uint32 {
		return uint32(int32(math.Round(v * 65536)))
	}
	xyzTag := func(x, y, z float64) []byte {
		b := make([]byte, 20)
		copy(b[0:4], "XYZ ")
		binary.BigEndian.PutUint32(b[8:12], s15f16(x))
		binary.BigEndian.PutUint32(b[12:16], s15f16(y))
		binary.BigEndian.PutUint32(b[16:20], s15f16(z))
		return b
	}
	textTag := func(s string) []byte {
		b := make([]byte, 8+len(s)+1)
		copy(b[0:4], "text")
		copy(b[8:], s)
		return b
	}
	descTag := func(s string) []byte {
		asciiLen := len(s) + 1
		// ICC v2 'desc' type: sig(4) + reserved(4) + asciiCount(4) + ascii + unicodeLang(4) + unicodeCount(4) + scriptCode(2) + macCount(1) + macName(67)
		b := make([]byte, 12+asciiLen+4+4+2+1+67)
		copy(b[0:4], "desc")
		binary.BigEndian.PutUint32(b[8:12], uint32(asciiLen))
		copy(b[12:], s)
		return b
	}
	// Exact sRGB transfer curve (shared by Display P3) as a 256-entry ICC 'curv' table.
	const curveEntries = 256
	trc := make([]byte, 12+curveEntries*2)
	copy(trc[0:4], "curv")
	binary.BigEndian.PutUint32(trc[8:12], curveEntries)
	for i := range curveEntries {
		x := float64(i) / float64(curveEntries-1)
		var y float64
		if x <= 0.04045 {
			y = x / 12.92
		} else {
			y = math.Pow((x+0.055)/1.055, 2.4)
		}
		v := uint16(math.Round(min(max(y, 0), 1) * 65535))
		binary.BigEndian.PutUint16(trc[12+i*2:], v)
	}

	// Bradford D50-adapted Display P3 primaries (CIE XYZ).
	desc := descTag("Display P3")
	cprt := textTag("Public Domain")
	wtpt := xyzTag(0.950455, 1.000000, 1.089050)
	rXYZ := xyzTag(0.515121, 0.241196, -0.001053)
	gXYZ := xyzTag(0.291977, 0.692245, 0.041885)
	bXYZ := xyzTag(0.157104, 0.066559, 0.784073)

	// Layout: 128-byte header + 4-byte tag count + 9 * 12-byte tag table entries.
	const (
		headerSize = 128
		tagCount   = 9
	)
	pad4 := func(n int) int { return (n + 3) &^ 3 }
	tableEnd := headerSize + 4 + tagCount*12

	type entry struct {
		sig    [4]byte
		offset uint32
		size   uint32
		data   []byte
	}
	var payload []byte
	addData := func(data []byte) (off, size uint32) {
		off = uint32(tableEnd + len(payload))
		size = uint32(len(data))
		payload = append(payload, data...)
		for len(payload)%4 != 0 {
			payload = append(payload, 0)
		}
		return off, size
	}
	trcOff, trcSize := addData(trc)
	makeEntry := func(sig string, data []byte) entry {
		off, sz := addData(data)
		var s [4]byte
		copy(s[:], sig)
		return entry{sig: s, offset: off, size: sz, data: data}
	}
	trcEntry := func(sig string) entry {
		var s [4]byte
		copy(s[:], sig)
		return entry{sig: s, offset: trcOff, size: trcSize}
	}
	entries := []entry{
		makeEntry("desc", desc),
		makeEntry("cprt", cprt),
		makeEntry("wtpt", wtpt),
		makeEntry("rXYZ", rXYZ),
		makeEntry("gXYZ", gXYZ),
		makeEntry("bXYZ", bXYZ),
		trcEntry("rTRC"),
		trcEntry("gTRC"),
		trcEntry("bTRC"),
	}

	totalSize := pad4(tableEnd + len(payload))
	out := make([]byte, totalSize)
	binary.BigEndian.PutUint32(out[0:4], uint32(totalSize))
	binary.BigEndian.PutUint32(out[8:12], 0x02100000) // ICC v2.1.0
	copy(out[12:16], "mntr")
	copy(out[16:20], "RGB ")
	copy(out[20:24], "XYZ ")
	binary.BigEndian.PutUint16(out[24:26], 2024)
	binary.BigEndian.PutUint16(out[26:28], 1)
	binary.BigEndian.PutUint16(out[28:30], 1)
	copy(out[36:40], "acsp")
	copy(out[40:44], "MSFT")
	// PCS illuminant D50 (0.9642, 1.0000, 0.8249).
	binary.BigEndian.PutUint32(out[68:72], 0x0000F6D6)
	binary.BigEndian.PutUint32(out[72:76], 0x00010000)
	binary.BigEndian.PutUint32(out[76:80], 0x0000D32D)

	binary.BigEndian.PutUint32(out[headerSize:headerSize+4], tagCount)
	for i, e := range entries {
		at := headerSize + 4 + i*12
		copy(out[at:at+4], e.sig[:])
		binary.BigEndian.PutUint32(out[at+4:at+8], e.offset)
		binary.BigEndian.PutUint32(out[at+8:at+12], e.size)
	}
	copy(out[tableEnd:], payload)
	return out
}
