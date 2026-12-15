package main

import (
	"bytes"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

const appSVG = "../../../internal/ui/desktop/icons/app.svg"

// main writes the PNG named by -o.
func TestMainWritesThePNG(t *testing.T) {
	out := filepath.Join(t.TempDir(), "icon.png")
	if err := write(appSVG, out, 256); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width != 256 || cfg.Height != 256 {
		t.Errorf("PNG %dx%d, %v; want 256×256", cfg.Width, cfg.Height, err)
	}
}
