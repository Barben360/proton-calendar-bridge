package store_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

func trustedFixture(t *testing.T) (*store.Trusted, string) {
	t.Helper()
	f := newFixture(t)
	return store.NewTrusted(f.state, &seal.KeyFile{Path: f.key}), f.state
}

func setTrusted(t *testing.T, tr *store.Trusted, l store.TrustedList) {
	t.Helper()
	err := tr.Update(ctx(t), func(x *store.TrustedList) error { *x = l; return nil })
	if err != nil {
		t.Fatal(err)
	}
}

func TestTrustedRoundTripSealed(t *testing.T) {
	tr, state := trustedFixture(t)
	if l, err := tr.Load(); err != nil || len(l.Members) != 0 {
		t.Fatalf("missing file: %+v, %v", l, err)
	}
	at := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	want := store.TrustedList{Members: []store.TrustedMember{
		{Email: "bob@example.test", Key: "-----BEGIN PGP PUBLIC KEY BLOCK-----\nbob\n-----END PGP PUBLIC KEY BLOCK-----", Fingerprint: "AAAA BBBB CCCC", Added: at},
		{Email: "alice@example.test", Key: "-----BEGIN PGP PUBLIC KEY BLOCK-----\nalice\n-----END PGP PUBLIC KEY BLOCK-----", Fingerprint: "DDDD EEEE FFFF", Added: at},
	}}
	setTrusted(t, tr, want)
	raw, err := os.ReadFile(filepath.Join(state, "trusted.sealed"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"bob@example.test", "alice@example.test", "BEGIN PGP PUBLIC KEY", "AAAA BBBB"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("trusted.sealed holds %q in clear", s)
		}
	}
	got, err := tr.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load = %+v\nwant %+v", got, want)
	}
	if fi, err := os.Stat(filepath.Join(state, "trusted.sealed")); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi, err)
	}
}

func TestTrustedEmptyListRemovesTheFile(t *testing.T) {
	tr, state := trustedFixture(t)
	at := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	setTrusted(t, tr, store.TrustedList{Members: []store.TrustedMember{{Email: "bob@example.test", Key: "k", Fingerprint: "f", Added: at}}})
	if _, err := os.Stat(filepath.Join(state, "trusted.sealed")); err != nil {
		t.Fatal(err)
	}
	setTrusted(t, tr, store.TrustedList{})
	if _, err := os.Stat(filepath.Join(state, "trusted.sealed")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an empty list left the file: %v", err)
	}
	if l, err := tr.Load(); err != nil || len(l.Members) != 0 {
		t.Errorf("Load after removal = %+v, %v", l, err)
	}
}

func TestTrustedUpdateErrorWritesNothing(t *testing.T) {
	tr, _ := trustedFixture(t)
	at := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	want := store.TrustedList{Members: []store.TrustedMember{{Email: "bob@example.test", Key: "k", Fingerprint: "f", Added: at}}}
	setTrusted(t, tr, want)
	boom := errors.New("boom")
	if err := tr.Update(ctx(t), func(l *store.TrustedList) error { l.Members = nil; return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if got, _ := tr.Load(); !reflect.DeepEqual(got, want) {
		t.Errorf("a failed update changed the list: %+v", got)
	}
	// Nor does one on a file that cannot be opened.
	other := store.NewTrusted(filepath.Dir(tr.Path), &seal.KeyFile{Path: filepath.Join(t.TempDir(), "other.key")})
	called := false
	if err := other.Update(ctx(t), func(*store.TrustedList) error { called = true; return nil }); !errors.Is(err, seal.ErrNoKey) || called {
		t.Errorf("Update opened with the wrong key: %v, called %v", err, called)
	}
	if got, err := tr.Load(); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the file was damaged: %+v, %v", got, err)
	}
}

func TestTrustedCorruptFileRefused(t *testing.T) {
	tr, _ := trustedFixture(t)
	if err := os.MkdirAll(filepath.Dir(tr.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tr.Path, []byte("not a sealed store"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Load(); !errors.Is(err, seal.ErrCorrupt) {
		t.Errorf("Load of a corrupt file = %v, want seal.ErrCorrupt", err)
	}
}

// An answers.sealed renamed to trusted.sealed must not open: the additional
// data names the store. Both stores share the sealer, so the check that
// fires is the additional data's, not the key's. And the other way round.
func TestTrustedAnotherStoresFileRefused(t *testing.T) {
	f := newFixture(t)
	tr := store.NewTrusted(f.state, &seal.KeyFile{Path: f.key})
	answers := store.NewAnswers(f.state, &seal.KeyFile{Path: f.key})
	setLog(t, answers, store.AnswerLog{Activity: []store.ActivityEntry{{At: time.Unix(1, 0).UTC(), Kind: store.ActivityReplySent}}})
	if err := os.Rename(answers.Path, tr.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Load(); !errors.Is(err, seal.ErrCorrupt) {
		t.Errorf("Load of an answers.sealed renamed = %v, want seal.ErrCorrupt", err)
	}
	// And the other way round.
	if err := os.Remove(tr.Path); err != nil {
		t.Fatal(err)
	}
	setTrusted(t, tr, store.TrustedList{Members: []store.TrustedMember{{Email: "bob@example.test", Key: "k", Fingerprint: "f", Added: time.Unix(1, 0).UTC()}}})
	if err := os.Rename(tr.Path, answers.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := answers.Load(); !errors.Is(err, seal.ErrCorrupt) {
		t.Errorf("Answers.Load of a trusted.sealed renamed = %v, want seal.ErrCorrupt", err)
	}
}

// namedSealer is a sealer under another name, to open a file the way a
// sealer this pcb does not have would.
type namedSealer struct {
	seal.Sealer
	name string
}

func (s namedSealer) Name() string { return s.name }

func TestTrustedOtherSealerRefused(t *testing.T) {
	f := newFixture(t)
	keyfile := &seal.KeyFile{Path: f.key}
	tr := store.NewTrusted(f.state, keyfile)
	setTrusted(t, tr, store.TrustedList{Members: []store.TrustedMember{{Email: "bob@example.test", Key: "k", Fingerprint: "f", Added: time.Unix(1, 0).UTC()}}})
	other := store.NewTrusted(f.state, namedSealer{keyfile, "tpm2"})
	var ue *store.UnsupportedError
	if _, err := other.Load(); !errors.As(err, &ue) || ue.Sealer != "keyfile" || errors.Is(err, seal.ErrCorrupt) {
		t.Errorf("Load with another sealer = %v, want an UnsupportedError naming keyfile", err)
	}
	if !errors.Is(func() error { _, err := other.Load(); return err }(), store.ErrUnsupported) {
		t.Error("the error must match store.ErrUnsupported")
	}
	called := false
	if err := other.Update(ctx(t), func(*store.TrustedList) error { called = true; return nil }); !errors.Is(err, store.ErrUnsupported) || called {
		t.Errorf("Update with another sealer = %v, called %v", err, called)
	}
	if got, err := tr.Load(); err != nil || len(got.Members) != 1 {
		t.Errorf("the file was damaged: %+v, %v", got, err)
	}
}

func TestTrustedNewerVersionRefused(t *testing.T) {
	tr, _ := trustedFixture(t)
	newer := []byte(`{"version":2,"sealer":"keyfile","data":"AAAA"}`)
	if err := os.MkdirAll(filepath.Dir(tr.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tr.Path, newer, 0o600); err != nil {
		t.Fatal(err)
	}
	var ue *store.UnsupportedError
	if _, err := tr.Load(); !errors.As(err, &ue) || !ue.Newer {
		t.Fatalf("Load of a newer version = %v, want an UnsupportedError{Newer}", err)
	}
	if got := ue.Explain(); got != "trusted.sealed was written by a newer pcb" {
		t.Errorf("Explain = %q, want it to name trusted.sealed", got)
	}
	called := false
	if err := tr.Update(ctx(t), func(*store.TrustedList) error { called = true; return nil }); !errors.Is(err, store.ErrUnsupported) || called {
		t.Errorf("Update over a newer version = %v, called %v", err, called)
	}
	if raw, _ := os.ReadFile(tr.Path); !bytes.Equal(raw, newer) {
		t.Errorf("the newer file was overwritten: %s", raw)
	}
}
