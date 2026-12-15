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
	calls  [][]string // security's only, default-keychain apart
	// statusErr is the status script failing to run; def the default
	// keychain; asked the keychains whose status was asked.
	statusErr error
	def       string
	asked     []string
	stdin     string
}

func (f *fakeTools) run(_ context.Context, stdin, name string, args ...string) (string, string, int, error) {
	if name == osascriptBin {
		f.asked = append(f.asked, args[len(args)-1])
		return f.status + "\n", "", 0, f.statusErr
	}
	if args[0] == "default-keychain" {
		return "    \"" + f.def + "\"\n", "", 0, nil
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
		"security did not answer":  {fakeTools{status: "0 7", err: context.DeadlineExceeded}, ErrLocked}, // asked again, never given up
		"the status did not come":  {fakeTools{statusErr: context.DeadlineExceeded}, ErrLocked},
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
	k := keychain{path: "/k", run: f.run}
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

// Without a path, every command names the default keychain, the one whose
// state was asked: security would search the others too, and a locked one
// opens a dialog.
func TestKeychainNamesTheDefaultOne(t *testing.T) {
	const def = "/Users/me/Library/Keychains/login.keychain-db"
	f := &fakeTools{status: "0 7", def: def, out: "00ff"}
	k := keychain{run: f.run}
	if _, err := k.Get(t.Context(), keychainAttrs); err != nil {
		t.Fatal(err)
	}
	if err := k.Delete(t.Context(), keychainAttrs); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if c[len(c)-1] != def {
			t.Errorf("security %q does not name the default keychain", c)
		}
	}
	if !slices.Equal(f.asked, []string{def}) {
		t.Errorf("the status of %q was asked, want the default keychain's", f.asked)
	}
	f.def = ""
	if _, err := k.Get(t.Context(), keychainAttrs); !errors.Is(err, ErrNoService) {
		t.Errorf("no default keychain: %v, want ErrNoService", err)
	}
}

func TestKeychainDelete(t *testing.T) {
	f := &fakeTools{status: "0 2"} // a locked keychain deletes without a dialog
	if err := (keychain{path: "/k", run: f.run}).Delete(t.Context(), keychainAttrs); err != nil || len(f.calls) != 2 {
		t.Errorf("Delete: %v after %d runs, want nil after the item and a look for another", err, len(f.calls))
	}
	if err := (keychain{path: "/k", run: (&fakeTools{code: 44}).run}).Delete(t.Context(), keychainAttrs); err != nil {
		t.Errorf("nothing to delete: %v", err)
	}
	if err := (keychain{path: "/k", run: (&fakeTools{code: 51, stderr: "x"}).run}).Delete(t.Context(), keychainAttrs); !errors.Is(err, ErrNoService) {
		t.Errorf("a failure: %v, want it reported", err)
	}
}
