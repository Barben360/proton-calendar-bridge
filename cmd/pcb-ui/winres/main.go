// Command winres renders pcb-ui's icon (internal/ui/desktop/icons/app.svg)
// to a PNG, which go-winres embeds with the version resource in the .syso
// that gives pcb-ui.exe its icon (make winres, on Windows only). It is a
// build tool, never part of a binary.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/Barben360/proton-calendar-bridge/internal/appicon"
)

func main() {
	svg := flag.String("svg", "internal/ui/desktop/icons/app.svg", "the SVG to render")
	out := flag.String("o", "", "the PNG to write")
	size := flag.Int("size", 256, "the PNG's width and height, in pixels")
	flag.Parse()
	if *out == "" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := write(*svg, *out, *size); err != nil {
		fmt.Fprintln(os.Stderr, "winres:", err)
		os.Exit(1)
	}
}

// write renders the SVG at svgPath to a size×size PNG at out.
func write(svgPath, out string, size int) error {
	svg, err := os.ReadFile(svgPath)
	if err != nil {
		return err
	}
	b, err := appicon.PNG(svg, size)
	if err != nil {
		return fmt.Errorf("%s: %w", svgPath, err)
	}
	return os.WriteFile(out, b, 0o644) //nolint:gosec // G306: a build-time PNG icon, public
}
