package appicon

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"os"
	"testing"
)

func appSVG(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../ui/desktop/icons/app.svg")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The app icon at 256 px, as pcb-ui.exe embeds it: scaled to the full size
// (drawn in the middle, which a 64 px drawing in the top-left corner leaves
// empty), transparent outside its frame.
func TestRenderIcon(t *testing.T) {
	img, err := Render(appSVG(t), 256)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 256 || b.Dy() != 256 {
		t.Fatalf("bounds %v, want 256×256", b)
	}
	if _, _, _, a := img.At(128, 128).RGBA(); a == 0 {
		t.Error("the centre is transparent: nothing was drawn")
	}
	// The frame's two sides: the drawing is scaled to the image, with the
	// tenth of free space an icon of the Dock has.
	for _, x := range []int{28, 227} {
		if _, _, _, a := img.At(x, 128).RGBA(); a == 0 {
			t.Errorf("(%d,128), on the frame, is transparent: the icon does not fill the image", x)
		}
	}
	for _, p := range [][2]int{{0, 0}, {255, 0}, {0, 255}, {255, 255}} {
		if _, _, _, a := img.At(p[0], p[1]).RGBA(); a != 0 {
			t.Errorf("corner %v has alpha %d, want 0 (outside the frame)", p, a)
		}
	}
}

func TestRenderRefusesWhatIsNotSVG(t *testing.T) {
	if _, err := Render([]byte("not an svg"), 256); err == nil {
		t.Error("Render of a non-SVG: no error")
	}
}

// Every entry is a PNG of the size its type stands for, and the lengths add
// up: iconutil and the Finder read nothing of a file whose lengths are off.
func TestICNS(t *testing.T) {
	b, err := ICNS(appSVG(t))
	if err != nil {
		t.Fatal(err)
	}
	if string(b[:4]) != "icns" || int(binary.BigEndian.Uint32(b[4:])) != len(b) {
		t.Fatalf("header %q, length %d for %d bytes", b[:4], binary.BigEndian.Uint32(b[4:]), len(b))
	}
	want := map[string]int{"ic11": 32, "ic12": 64, "ic07": 128, "ic13": 256, "ic08": 256, "ic14": 512, "ic09": 512, "ic10": 1024}
	for rest := b[8:]; len(rest) > 0; {
		kind, n := string(rest[:4]), int(binary.BigEndian.Uint32(rest[4:]))
		cfg, err := png.DecodeConfig(bytes.NewReader(rest[8:n]))
		if err != nil || cfg.Width != want[kind] || cfg.Height != want[kind] {
			t.Errorf("%s: %d×%d (%v), want %d", kind, cfg.Width, cfg.Height, err, want[kind])
		}
		delete(want, kind)
		rest = rest[n:]
	}
	if len(want) > 0 {
		t.Errorf("missing entries: %v", want)
	}
}
