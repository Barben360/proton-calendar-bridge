// Command macapp wraps a macOS pcb-ui binary into pcb-ui.app: the binary, the
// icon and the Info.plist that gives the app its name, its identity
// (notifications, login items) and its version. make macapp then signs it. It
// is a build tool, never part of a binary.
package main

import (
	"bytes"
	"encoding/xml"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"text/template"

	"github.com/Barben360/proton-calendar-bridge/internal/appicon"
	"github.com/Barben360/proton-calendar-bridge/internal/launchagent"
)

func main() {
	bin := flag.String("bin", "", "the pcb-ui binary")
	svg := flag.String("svg", "internal/ui/desktop/icons/app.svg", "the icon, an SVG")
	version := flag.String("version", "", "pcb-ui's version, e.g. v1.2.3")
	minOS := flag.String("min", "", "the oldest macOS it runs on, e.g. 13.0")
	out := flag.String("o", "", "the .app to write, replaced when it exists")
	flag.Parse()
	if *bin == "" || *out == "" || *minOS == "" || filepath.Ext(*out) != ".app" || flag.NArg() > 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := write(*bin, *svg, *version, *minOS, *out); err != nil {
		fmt.Fprintln(os.Stderr, "macapp:", err)
		os.Exit(1)
	}
}

var semver = regexp.MustCompile(`^v?([0-9]+\.[0-9]+\.[0-9]+)`)

// bundleVersion is version as macOS takes it, three numbers: v1.2.3-rc.1 and
// v1.2.3-4-gabc are 1.2.3, anything else (dev) is 0.0.0, as the MSI's.
func bundleVersion(version string) string {
	if m := semver.FindStringSubmatch(version); m != nil {
		return m[1]
	}
	return "0.0.0"
}

var infoPlist = template.Must(template.New("Info.plist").Funcs(template.FuncMap{"xml": escape}).Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key>
	<string>en</string>
	<key>CFBundleExecutable</key>
	<string>pcb-ui</string>
	<key>CFBundleIconFile</key>
	<string>pcb-ui</string>
	<key>CFBundleIdentifier</key>
	<string>{{xml .ID}}</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>pcb-ui</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>{{xml .Version}}</string>
	<key>CFBundleVersion</key>
	<string>{{xml .Version}}</string>
	<key>LSApplicationCategoryType</key>
	<string>public.app-category.productivity</string>
	<key>LSMinimumSystemVersion</key>
	<string>{{xml .MinOS}}</string>
	<key>NSHighResolutionCapable</key>
	<true/>
</dict>
</plist>
`))

func escape(s string) (string, error) {
	var b bytes.Buffer
	err := xml.EscapeText(&b, []byte(s))
	return b.String(), err
}

// write makes the bundle out from the binary and the SVG. A bundle already
// there is removed first: a file it no longer has would break its signature.
func write(bin, svgPath, version, minOS, out string) error {
	exe, err := os.ReadFile(bin)
	if err != nil {
		return err
	}
	svg, err := os.ReadFile(svgPath)
	if err != nil {
		return err
	}
	icns, err := appicon.ICNS(svg)
	if err != nil {
		return fmt.Errorf("%s: %w", svgPath, err)
	}
	var plist bytes.Buffer
	if err := infoPlist.Execute(&plist, struct{ ID, Version, MinOS string }{launchagent.Label, bundleVersion(version), minOS}); err != nil {
		return err
	}
	if err := os.RemoveAll(out); err != nil {
		return err
	}
	for _, f := range []struct {
		path string
		data []byte
		mode os.FileMode
	}{
		{"Contents/Info.plist", plist.Bytes(), 0o644},
		{"Contents/MacOS/pcb-ui", exe, 0o755},
		{"Contents/Resources/pcb-ui.icns", icns, 0o644},
	} {
		p := filepath.Join(out, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // G301: an app bundle, public
			return err
		}
		if err := os.WriteFile(p, f.data, f.mode); err != nil {
			return err
		}
	}
	return nil
}
