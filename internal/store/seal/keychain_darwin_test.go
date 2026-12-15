package seal_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// testKeychain is a keychain of this test's own, unlocked, never the login one.
func testKeychain(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pcb-test.keychain-db")
	security(t, "create-keychain", "-p", "pw", path)
	t.Cleanup(func() { _ = exec.Command("/usr/bin/security", "delete-keychain", path).Run() })
	security(t, "set-keychain-settings", path) // no auto-lock
	security(t, "unlock-keychain", "-p", "pw", path)
	return path
}

func security(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("/usr/bin/security", args...).CombinedOutput(); err != nil {
		t.Fatalf("security %s: %v: %s", args[0], err, out)
	}
}

// The sealer against macOS's real keychain: one key per state directory,
// kept across processes, gone after DeleteKey.
func TestKeychainForReal(t *testing.T) {
	path := testKeychain(t)
	dir := filepath.Join(t.TempDir(), `Zoë O'Brien "x" \y`)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &seal.SecretService{Keyring: seal.Keychain(path), StateDir: dir}
	sealed, err := s.Seal([]byte("secret"), []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	again := &seal.SecretService{Keyring: seal.Keychain(path), StateDir: dir}
	if got, err := again.Open(sealed, []byte("aad")); err != nil || !bytes.Equal(got, []byte("secret")) {
		t.Errorf("Open = %q, %v", got, err)
	}
	other := &seal.SecretService{Keyring: seal.Keychain(path), StateDir: t.TempDir()}
	if _, err := other.Open(sealed, []byte("aad")); !errors.Is(err, seal.ErrNoKey) {
		t.Errorf("another state directory: %v, want ErrNoKey", err)
	}

	security(t, "lock-keychain", path)
	if err := seal.Probe(t.Context(), seal.Keychain(path)); !errors.Is(err, seal.ErrLocked) {
		t.Errorf("Probe of a locked keychain: %v, want ErrLocked", err)
	}
	if _, err := s.Open(sealed, []byte("aad")); !errors.Is(err, seal.ErrLocked) {
		t.Errorf("Open on a locked keychain: %v, want ErrLocked", err)
	}
	security(t, "unlock-keychain", "-p", "pw", path)
	if err := s.DeleteKey(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(sealed, []byte("aad")); !errors.Is(err, seal.ErrNoKey) {
		t.Errorf("after DeleteKey: %v, want ErrNoKey", err)
	}
	if err := seal.Probe(t.Context(), seal.Keychain(filepath.Join(dir, "none"))); !errors.Is(err, seal.ErrNoService) {
		t.Errorf("no keychain: %v, want ErrNoService", err)
	}
}

// The keychain a user gets, their default one: only where PCB_TEST_SESSION
// says the session is a throwaway one (CI), as it writes an item there.
func TestDefaultKeychainForReal(t *testing.T) {
	if os.Getenv("PCB_TEST_SESSION") == "" {
		t.Skip("writes to the login keychain: set PCB_TEST_SESSION=1 on a throwaway Mac (CI does)")
	}
	s := &seal.SecretService{Keyring: seal.Keychain(""), StateDir: t.TempDir()}
	t.Cleanup(func() { _ = s.DeleteKey(context.Background()) })
	sealed, err := s.Seal([]byte("secret"), []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	again := &seal.SecretService{Keyring: seal.Keychain(""), StateDir: s.StateDir}
	if got, err := again.Open(sealed, []byte("aad")); err != nil || string(got) != "secret" {
		t.Errorf("Open = %q, %v", got, err)
	}
	if err := s.DeleteKey(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := again.Open(sealed, []byte("aad")); !errors.Is(err, seal.ErrNoKey) {
		t.Errorf("after DeleteKey: %v, want ErrNoKey", err)
	}
}
