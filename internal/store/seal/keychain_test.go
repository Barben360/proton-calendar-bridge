package seal

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
)

// fakeTools answers macOS's tools, as GitHub's macOS runner did (2026-12-15).
type fakeTools struct {
	status string // what the status script prints
	out    string
	stderr string
	code   int
	err    error
	calls  [][]string // security's only
	stdin  string
}

func (f *fakeTools) run(_ context.Context, stdin, name string, args ...string) (string, string, int, error) {
	if name == osascriptBin {
		return f.status + "\n", "", 0, nil
	}
	f.calls, f.stdin = append(f.calls, args), stdin
	if f.code == 0 && args[0] == "delete-generic-password" && len(f.calls) > 1 {
		return "", "", codeNotFound, nil // one item was there
	}
	return f.out, f.stderr, f.code, f.err
}

var keychainAttrs = map[string]string{"application": "pcb", "state": `/Users/Zoë O'Brien "x" \y/state/pcb`}

func TestKeychainGet(t *testing.T) {
	key := bytes.Repeat([]byte{0xa5, 0}, 16)
	for name, c := range map[string]struct {
		f    fakeTools
		want error
	}{
		"there":                    {fakeTools{status: "0 7", out: hex.EncodeToString(key) + "\n"}, nil},
		"none":                     {fakeTools{status: "0 7", code: 44, stderr: "could not be found"}, ErrNoKey},
		"locked, nobody to ask":    {fakeTools{status: "0 7", code: 36}, ErrLocked},
		"no keychain":              {fakeTools{status: "-25294 0"}, ErrNoService},
		"security cannot run":      {fakeTools{status: "0 7", err: errors.New("no such file")}, ErrNoService},
		"another failure":          {fakeTools{status: "0 7", code: 51, stderr: "x"}, ErrNoService},
		"not what pcb wrote there": {fakeTools{status: "0 7", out: "hunter2\n"}, ErrCorrupt}, // gitleaks:allow (a made-up value)
	} {
		t.Run(name, func(t *testing.T) {
			got, err := keychain{path: "/k", run: c.f.run}.Get(t.Context(), keychainAttrs)
			if !errors.Is(err, c.want) || c.want == nil && !bytes.Equal(got, key) {
				t.Errorf("Get = %x, %v; want %v", got, err, c.want)
			}
			if err != nil && strings.Contains(err.Error(), "hunter2") {
				t.Errorf("the error shows the item: %v", err)
			}
		})
	}
}

// security opens a dialog on a locked keychain: it must not run at all.
func TestKeychainLockedNeverRunsSecurity(t *testing.T) {
	f := &fakeTools{status: "0 2"}
	k := keychain{run: f.run}
	if locked, err := k.Locked(t.Context()); !locked || err != nil {
		t.Errorf("Locked = %v, %v", locked, err)
	}
	if _, err := k.Get(t.Context(), keychainAttrs); !errors.Is(err, ErrLocked) {
		t.Errorf("Get: %v, want ErrLocked", err)
	}
	if err := k.Set(t.Context(), "l", keychainAttrs, []byte("k")); !errors.Is(err, ErrLocked) {
		t.Errorf("Set: %v, want ErrLocked", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("security ran: %q", f.calls)
	}
}

// The key is never an argument (ps shows those), and the path is quoted as
// security -i reads it.
func TestKeychainSetHandsTheKeyOverStdin(t *testing.T) {
	f := &fakeTools{status: "0 7"}
	k := keychain{path: "/k", run: f.run}
	if err := k.Set(t.Context(), "pcb sealing key", keychainAttrs, []byte{0, 0xff}); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || !slices.Equal(f.calls[0], []string{"-i"}) {
		t.Errorf("security ran with %q, want -i alone", f.calls)
	}
	want := `"add-generic-password" "-U" "-l" "pcb sealing key" "-w" "00ff" "-s" "pcb sealing key" "-a" "/Users/Zoë O'Brien \"x\" \\y/state/pcb" "/k" ` + "\n"
	if f.stdin != want {
		t.Errorf("stdin %s\nwant  %s", f.stdin, want)
	}
	// It exits 0 on a failed command: stderr is the failure.
	f.stderr = "security: SecKeychainItemCreateFromContent: write permissions error"
	if err := k.Set(t.Context(), "l", keychainAttrs, []byte{1}); !errors.Is(err, ErrNoService) || !strings.Contains(err.Error(), "write permissions") {
		t.Errorf("a refused add: %v", err)
	}
	f.calls = nil
	if err := k.Set(t.Context(), "l", map[string]string{"state": "/a\ndelete-keychain"}, []byte{1}); err == nil || len(f.calls) != 0 {
		t.Errorf("a path with a line break: %v, %d runs; want a refusal", err, len(f.calls))
	}
}

func TestKeychainDelete(t *testing.T) {
	f := &fakeTools{status: "0 2"} // a locked keychain deletes without a dialog
	if err := (keychain{run: f.run}).Delete(t.Context(), keychainAttrs); err != nil || len(f.calls) != 2 {
		t.Errorf("Delete: %v after %d runs, want nil after the item and a look for another", err, len(f.calls))
	}
	if err := (keychain{run: (&fakeTools{code: 44}).run}).Delete(t.Context(), keychainAttrs); err != nil {
		t.Errorf("nothing to delete: %v", err)
	}
	if err := (keychain{run: (&fakeTools{code: 51, stderr: "x"}).run}).Delete(t.Context(), keychainAttrs); !errors.Is(err, ErrNoService) {
		t.Errorf("a failure: %v, want it reported", err)
	}
}
