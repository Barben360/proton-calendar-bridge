// Package appicon renders pcb-ui's icon (internal/ui/desktop/icons/app.svg)
// for the systems that want it as pixels: the resource of pcb-ui.exe
// (cmd/pcb-ui/winres) and the macOS app bundle (cmd/pcb-ui/macapp). Only those
// build tools import it.
package appicon

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/png"

	"github.com/fyne-io/oksvg"
	"github.com/srwiley/rasterx"
)

// Render draws svg, scaled to fill size×size, on a transparent image.
func Render(svg []byte, size int) (image.Image, error) {
	icon, err := oksvg.ReadIconStream(bytes.NewReader(svg), oksvg.StrictErrorMode)
	if err != nil {
		return nil, err
	}
	if icon.ViewBox.W <= 0 || icon.ViewBox.H <= 0 {
		return nil, errors.New("not an SVG with a view box")
	}
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	icon.SetTarget(0, 0, float64(size), float64(size))
	icon.Draw(rasterx.NewDasher(size, size, rasterx.NewScannerGV(size, size, img, img.Bounds())), 1)
	return img, nil
}

// PNG is Render encoded.
func PNG(svg []byte, size int) ([]byte, error) {
	img, err := Render(svg, size)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// icnsTypes are the PNG entries of an .icns and their size in pixels: 16 to
// 512 points at one and two pixels per point. macOS scales for the two sizes
// left out (16 and 32 px at one pixel per point), whose entries do not take a
// PNG on every version.
var icnsTypes = []struct {
	kind string
	size int
}{
	{"ic11", 32}, {"ic12", 64}, {"ic07", 128}, {"ic13", 256}, {"ic08", 256}, {"ic14", 512}, {"ic09", 512}, {"ic10", 1024},
}

// ICNS is svg as a macOS icon. The drawing must leave about a tenth of the
// canvas free on each side, as Apple's template does and as app.svg does, to
// be as large as its neighbours in the Dock.
func ICNS(svg []byte) ([]byte, error) {
	var body bytes.Buffer
	for _, e := range icnsTypes {
		p, err := PNG(svg, e.size)
		if err != nil {
			return nil, err
		}
		body.WriteString(e.kind)
		_ = binary.Write(&body, binary.BigEndian, uint32(8+len(p))) //nolint:gosec // G115: a PNG of at most 1024×1024
		body.Write(p)
	}
	out := []byte("icns")
	out = binary.BigEndian.AppendUint32(out, uint32(8+body.Len())) //nolint:gosec // G115: as above
	return append(out, body.Bytes()...), nil
}
