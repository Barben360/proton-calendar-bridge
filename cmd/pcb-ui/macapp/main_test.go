package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const appSVG = "../../../internal/ui/desktop/icons/app.svg"

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	bin, out := filepath.Join(dir, "bin"), filepath.Join(dir, "pcb-ui.app")
	if err := os.WriteFile(bin, []byte("the binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An older bundle: a file left from it would break the signature.
	stale := filepath.Join(out, "Contents", "old")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := write(bin, appSVG, "v1.2.3-rc.1", "13.0", out); err != nil {
		t.Fatal(err)
	}
	var files []string
	if err := filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
		if err == nil && (!d.IsDir() || p == stale) {
			rel, _ := filepath.Rel(out, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Contents/Info.plist", "Contents/MacOS/pcb-ui", "Contents/Resources/pcb-ui.icns"}; !slices.Equal(files, want) {
		t.Errorf("the bundle holds %q, want %q", files, want)
	}
	exe := filepath.Join(out, "Contents", "MacOS", "pcb-ui")
	if b, _ := os.ReadFile(exe); string(b) != "the binary" {
		t.Errorf("the executable is %q", b)
	}
	if fi, err := os.Stat(exe); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		t.Errorf("the executable's mode: %v %v", fi.Mode(), err)
	}
	b, err := os.ReadFile(filepath.Join(out, "Contents", "Info.plist"))
	if err != nil {
		t.Fatal(err)
	}
	for d := xml.NewDecoder(bytes.NewReader(b)); ; {
		if _, err := d.Token(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("Info.plist is not XML: %v", err)
		}
	}
	flat := strings.Join(strings.Fields(string(b)), "")
	for key, want := range map[string]string{
		"CFBundleExecutable": "pcb-ui", "CFBundleIconFile": "pcb-ui", "CFBundleIdentifier": "io.github.barben360.pcb-ui",
		"CFBundleShortVersionString": "1.2.3", "CFBundleVersion": "1.2.3", "LSMinimumSystemVersion": "13.0",
	} {
		if !strings.Contains(flat, "<key>"+key+"</key><string>"+want+"</string>") {
			t.Errorf("Info.plist lacks %s = %s", key, want)
		}
	}
}

// The identity pcb-ui gives Fyne (its preferences, its window class) is the
// bundle's: cmd/pcb-ui's appID is the same string.
func TestTheBundleIsTheApp(t *testing.T) {
	b, err := os.ReadFile("../main_desktop.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `const appID = "io.github.barben360.pcb-ui"`) {
		t.Error("cmd/pcb-ui's appID is no longer the bundle's identifier")
	}
}

func TestBundleVersion(t *testing.T) {
	for in, want := range map[string]string{
		"v1.2.3": "1.2.3", "1.2.3": "1.2.3", "v0.10.0-rc.1": "0.10.0", "v0.9.0-4-g506ec1a-dirty": "0.9.0", "dev": "0.0.0", "": "0.0.0", "506ec1a": "0.0.0",
	} {
		if got := bundleVersion(in); got != want {
			t.Errorf("bundleVersion(%q) = %q, want %q", in, got, want)
		}
	}
}
