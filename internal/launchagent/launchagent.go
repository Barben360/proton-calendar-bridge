// Package launchagent is pcb-ui's autostart entry on macOS: a LaunchAgent,
// ~/Library/LaunchAgents/io.github.barben360.pcb-ui.plist, which launchd
// starts at each login of the user with the absolute path of pcb-ui and
// --background. Switching autostart off deletes the file. Nothing here calls
// macOS, so every system tests it.
package launchagent

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Label is the agent's launchd label and the app's bundle identifier.
const Label = "io.github.barben360.pcb-ui"

// Path is the agent's file for the user whose home directory is home, ""
// when home is not absolute.
func Path(home string) string {
	if !filepath.IsAbs(home) {
		return ""
	}
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

// Plist is the agent that starts exe. RunAtLoad starts it once per login,
// with no KeepAlive: a pcb-ui the user quit stays quit. Aqua keeps it to
// graphical logins (an SSH session loads agents too).
// AssociatedBundleIdentifiers names the app in System Settings, Login Items.
func Plist(exe string) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + Label + `</string>
	<key>AssociatedBundleIdentifiers</key>
	<string>` + Label + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>`)
	_ = xml.EscapeText(&b, []byte(exe)) // a bytes.Buffer never fails
	b.WriteString(`</string>
		<string>--background</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>LimitLoadToSessionType</key>
	<string>Aqua</string>
	<key>ProcessType</key>
	<string>Interactive</string>
</dict>
</plist>
`)
	return b.Bytes()
}

// Exe is the program the agent in plist starts: the first string of its
// ProgramArguments. ok is false when there is none or plist is not XML.
func Exe(plist []byte) (exe string, ok bool) {
	d := xml.NewDecoder(bytes.NewReader(plist))
	found := false // the ProgramArguments key was read: its array follows
	for {
		t, err := d.Token()
		if err != nil {
			return "", false
		}
		el, start := t.(xml.StartElement)
		if !start || el.Name.Local != "key" && el.Name.Local != "string" {
			continue
		}
		var text string
		if err := d.DecodeElement(&text, &el); err != nil {
			return "", false
		}
		switch {
		case el.Name.Local == "key" && found:
			return "", false // ProgramArguments held no string
		case el.Name.Local == "key":
			found = text == "ProgramArguments"
		case found:
			return text, text != ""
		}
	}
}

// Set writes the agent at path to start exe at each login. It is not loaded
// now: launchd would start a second pcb-ui at once.
func Set(path, exe string) error {
	switch {
	case path == "":
		return errors.New("start at login: cannot find the home directory (HOME)")
	case !filepath.IsAbs(exe):
		return fmt.Errorf("start at login needs the absolute path of pcb-ui, got %q", exe)
	case Translocated(exe):
		return errors.New("macOS runs this pcb-ui from a temporary copy: move pcb-ui.app to your Applications folder, open it from there, then switch this on")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, Plist(exe), 0o644) //nolint:gosec // G306: a LaunchAgent, read by launchd, holds no secret
}

// Delete removes the agent at path; an absent one is not an error. A loaded
// agent is left to launchd until logout: unloading it would end the pcb-ui it
// started, which is the one asking.
func Delete(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Starts reports whether the agent at path starts exe: a stale one, after
// the app moved, does not.
func Starts(path, exe string) bool {
	if path == "" || exe == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return false
	}
	got, ok := Exe(b)
	return ok && got == exe
}

// Translocated reports whether exe runs from the random read-only place
// where macOS runs a quarantined app that was never moved (App
// Translocation): that path is gone at the next login.
func Translocated(exe string) bool { return strings.Contains(exe, "/AppTranslocation/") }
