package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/config"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/paths"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// trustFixture builds a Local with its own directories and sealer, and the
// store to seed trusted.sealed with.
func trustFixture(t *testing.T) (*Local, *store.Trusted) {
	t.Helper()
	root := t.TempDir()
	dirs := paths.Dirs{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	cfg := config.Defaults(dirs)
	cfg.Proton.BaseURL = "https://proton.example.test"
	sealer := &seal.KeyFile{Path: filepath.Join(root, "secrets.key")}
	l, err := NewLocal(Options{Dirs: dirs, Config: cfg, Sealer: sealer, Now: func() time.Time {
		return time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, store.NewTrusted(dirs.State, sealer)
}

// armoredPair returns the armored private and public keys of a fresh key.
func armoredPair(t *testing.T, name, email string) (priv, pub string) {
	t.Helper()
	key, err := crypto.GenerateKey(name, email, "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	priv, err = key.Armor()
	if err != nil {
		t.Fatal(err)
	}
	pub, err = key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub
}

func TestPublicKeyRingRefusesPrivateMaterial(t *testing.T) {
	t.Parallel()
	priv, pub := armoredPair(t, "Bob", "bob@example.test")
	if _, err := publicKeyRing(pub); err != nil {
		t.Errorf("a public key is refused: %v", err)
	}
	if _, err := publicKeyRing(priv); err == nil {
		t.Error("a private key must be refused")
	}
	if _, err := publicKeyRing("not a key"); err == nil {
		t.Error("garbage must be refused")
	}
	// holdsPrivateMaterial looks at the subkeys too, not only the primary.
	privKey, err := crypto.NewKeyFromArmored(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubKey, err := crypto.NewKeyFromArmored(pub)
	if err != nil {
		t.Fatal(err)
	}
	if !holdsPrivateMaterial(privKey) {
		t.Error("a private key must hold private material")
	}
	if holdsPrivateMaterial(pubKey) {
		t.Error("a public key must not hold private material")
	}
	if n := len(pubKey.GetEntity().Subkeys); n == 0 {
		t.Error("precondition: the generated key has subkeys, or the subkey walk proves nothing")
	}
	// The ring verifies but cannot sign: the feature's invariant.
	kr, err := publicKeyRing(pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kr.SignDetached(crypto.NewPlainMessage([]byte("x"))); err == nil {
		t.Error("a trusted ring must not sign")
	}
}

func TestTrustedKeysLoadsPublicKeysByLowerCaseEmail(t *testing.T) {
	t.Parallel()
	l, tr := trustFixture(t)
	priv, pub := armoredPair(t, "Bob", "bob@example.test")
	err := tr.Update(t.Context(), func(x *store.TrustedList) error {
		x.Members = []store.TrustedMember{{Email: "Bob@Example.TEST", Key: pub, Fingerprint: "fp", Added: time.Unix(1, 0).UTC()}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got := l.trustedKeys()
	kr := got["bob@example.test"]
	if kr == nil {
		t.Fatalf("no keyring for the member, got %v", got)
	}
	// The loaded ring verifies what the member signed.
	key, err := crypto.NewKeyFromArmored(priv)
	if err != nil {
		t.Fatal(err)
	}
	private, err := crypto.NewKeyRing(key)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := private.SignDetached(crypto.NewPlainMessage([]byte("fragment")))
	if err != nil {
		t.Fatal(err)
	}
	if err := kr.VerifyDetached(crypto.NewPlainMessage([]byte("fragment")), sig, 0); err != nil {
		t.Errorf("the loaded keyring does not verify the member's signature: %v", err)
	}
	if err := kr.VerifyDetached(crypto.NewPlainMessage([]byte("tampered")), sig, 0); err == nil {
		t.Error("the loaded keyring verifies a tampered text")
	}
}

func TestTrustedKeysSkipsBadEntriesAndUnopenableList(t *testing.T) {
	t.Parallel()
	t.Run("private and unparseable keys are skipped, good ones kept", func(t *testing.T) {
		l, tr := trustFixture(t)
		priv, _ := armoredPair(t, "Bob", "bob@example.test")
		_, goodPub := armoredPair(t, "Ann", "ann@example.test")
		err := tr.Update(t.Context(), func(x *store.TrustedList) error {
			x.Members = []store.TrustedMember{
				{Email: "bob@example.test", Key: priv, Fingerprint: "fp", Added: time.Unix(1, 0).UTC()},
				{Email: "mallory@example.test", Key: "not a key", Fingerprint: "fp", Added: time.Unix(1, 0).UTC()},
				{Email: "ann@example.test", Key: goodPub, Fingerprint: "fp", Added: time.Unix(1, 0).UTC()},
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		got := l.trustedKeys()
		if len(got) != 1 || got["ann@example.test"] == nil {
			t.Errorf("trustedKeys = %v, want only ann@example.test", got)
		}
	})
	t.Run("an unopenable list means no trusted members", func(t *testing.T) {
		l, tr := trustFixture(t)
		// Seal the list with another key, so this Local's sealer cannot open it.
		other := store.NewTrusted(filepath.Dir(tr.Path), &seal.KeyFile{Path: filepath.Join(t.TempDir(), "other.key")})
		err := other.Update(t.Context(), func(x *store.TrustedList) error {
			x.Members = []store.TrustedMember{{Email: "bob@example.test", Key: "k", Fingerprint: "f", Added: time.Unix(1, 0).UTC()}}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := l.trustedKeys(); len(got) != 0 {
			t.Errorf("trustedKeys of an unopenable list = %v, want empty", got)
		}
	})
	t.Run("a corrupt list means no trusted members", func(t *testing.T) {
		l, tr := trustFixture(t)
		if err := tr.Update(t.Context(), func(x *store.TrustedList) error {
			x.Members = []store.TrustedMember{{Email: "bob@example.test", Key: "k", Fingerprint: "f", Added: time.Unix(1, 0).UTC()}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tr.Path, []byte("not a sealed store"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := l.trustedKeys(); len(got) != 0 {
			t.Errorf("trustedKeys of a corrupt list = %v, want empty", got)
		}
	})
}

// TestNewKeyStateKeepsTrustedKeys checks the map reaches the key state.
func TestNewKeyStateKeepsTrustedKeys(t *testing.T) {
	t.Parallel()
	_, pub := armoredPair(t, "Bob", "bob@example.test")
	kr, err := publicKeyRing(pub)
	if err != nil {
		t.Fatal(err)
	}
	ks := newKeyState("acc", &keys.Unlocked{}, nil, map[string]*crypto.KeyRing{"bob@example.test": kr})
	if ks.trusted["bob@example.test"] != kr {
		t.Error("the key state lost the trusted keyrings")
	}
	if ks.own == nil || len(ks.own) != 0 {
		t.Error("the own map must be built as before")
	}
}

func TestCanonicalEmail(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"bob@example.org", "bob@example.org", true},
		{"  Bob@Example.ORG ", "bob@example.org", true},
		{"a@b@c", "", false},
		{"@example.org", "", false},
		{"bob@", "", false},
		{"bob", "", false},
		{"bo b@example.org", "", false},
		{"", "", false},
	} {
		got, err := canonicalEmail(c.in)
		if c.ok && (err != nil || got != c.want) {
			t.Errorf("canonicalEmail(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
		if !c.ok && err == nil {
			t.Errorf("canonicalEmail(%q) = %q, no error; want a usage error", c.in, got)
		}
	}
}

// The Local trust commands: add lists and replaces, remove refuses an
// unknown member, and a store that cannot be opened is an error, not an
// empty list (issue #188).
func TestLocalTrustCommands(t *testing.T) {
	t.Parallel()
	l, tr := trustFixture(t)
	ctx := t.Context()
	_, pub := armoredPair(t, "Bob", "bob@example.org")
	_, pub2 := armoredPair(t, "Bob", "bob@example.org")

	if list, err := l.TrustList(ctx); err != nil || len(list) != 0 {
		t.Fatalf("TrustList empty = %+v, %v", list, err)
	}
	view, err := l.TrustAdd(ctx, "Bob@Example.ORG", pub)
	if err != nil || view.Email != "bob@example.org" || view.Fingerprint == "" {
		t.Fatalf("TrustAdd = %+v, %v", view, err)
	}
	if view2, err := l.TrustAdd(ctx, "bob@example.org", pub2); err != nil || view2.Fingerprint == view.Fingerprint {
		t.Fatalf("TrustAdd replace = %+v, %v (first %q)", view2, err, view.Fingerprint)
	}
	if list, err := l.TrustList(ctx); err != nil || len(list) != 1 {
		t.Fatalf("TrustList = %+v, %v", list, err)
	}
	// The stored record carries what the load path needs.
	stored, err := tr.Load()
	if err != nil || len(stored.Members) != 1 || stored.Members[0].Key != pub2 || stored.Members[0].Fingerprint == "" {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	if err := l.TrustRemove(ctx, "mallory@example.org"); exitcode.From(err) != exitcode.Usage {
		t.Errorf("TrustRemove of an unknown member = %v; want exit 2", err)
	}
	if err := l.TrustRemove(ctx, "bob@example.org"); err != nil {
		t.Fatalf("TrustRemove: %v", err)
	}
	if list, err := l.TrustList(ctx); err != nil || len(list) != 0 {
		t.Fatalf("TrustList after remove = %+v, %v", list, err)
	}
	// bad inputs are usage errors and write nothing.
	if _, err := l.TrustAdd(ctx, "bob@example.org", "not a key"); exitcode.From(err) != exitcode.Usage {
		t.Errorf("TrustAdd garbage key = %v; want exit 2", err)
	}
	priv, _ := armoredPair(t, "Bob", "bob@example.org")
	if _, err := l.TrustAdd(ctx, "bob@example.org", priv); exitcode.From(err) != exitcode.Usage {
		t.Errorf("TrustAdd private key = %v; want exit 2", err)
	}
	if _, err := l.TrustAdd(ctx, "bob@example.org", pub+"\n"+pub2); exitcode.From(err) != exitcode.Usage {
		t.Errorf("TrustAdd two keys = %v; want exit 2", err)
	}
	if _, err := l.TrustAdd(ctx, "not-an-email", pub); exitcode.From(err) != exitcode.Usage {
		t.Errorf("TrustAdd bad email = %v; want exit 2", err)
	}

	// A store that cannot be opened is an error, never an empty list.
	other := store.NewTrusted(filepath.Dir(tr.Path), &seal.KeyFile{Path: filepath.Join(t.TempDir(), "other.key")})
	if err := other.Update(ctx, func(x *store.TrustedList) error {
		x.Members = []store.TrustedMember{{Email: "bob@example.org", Key: pub, Fingerprint: "f", Added: time.Unix(1, 0).UTC()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.TrustList(ctx); err == nil {
		t.Error("TrustList of an unopenable store = no error; want one")
	}
	if _, err := l.TrustAdd(ctx, "ann@example.org", pub); err == nil {
		t.Error("TrustAdd over an unopenable store = no error; want one")
	}
}

// TestTrustedKeysReachTheKeyStateAndGroupKeys wires the feature through the
// real plumbing (issue #188): a trusted.sealed seeded before sign-in loads
// into the key state at the first key load, and withKeys serves it as
// GroupKeys.Trusted — case-insensitively, and never as Own. The render's
// decryptRow reads the same map the same way; what it does with the parts is
// covered by TestUnverifiedForTrustedMembersParts.
func TestTrustedKeysReachTheKeyStateAndGroupKeys(t *testing.T) {
	f := protontest.New(t, protontest.Options{})
	root := t.TempDir()
	dirs := paths.Dirs{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	cfg := config.Defaults(dirs)
	cfg.Proton.BaseURL = f.URL
	l, err := NewLocal(Options{Dirs: dirs, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })

	// Seed the trust list before sign-in, with the sealer NewLocal defaults to.
	tr := store.NewTrusted(dirs.State, &seal.KeyFile{Path: cfg.Secrets.KeyFile})
	_, pub := armoredPair(t, "Bob", "bob@example.org")
	if err := tr.Update(t.Context(), func(x *store.TrustedList) error {
		x.Members = []store.TrustedMember{{Email: "bob@example.org", Key: pub, Fingerprint: "fp", Added: time.Unix(1, 0).UTC()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	cal := f.AddCalendar(f.Username, protontest.Calendar{Name: "Work"})
	l.SkipSRP(func(username string) (api.Tokens, string) { return f.Login(t, username), f.UserID(username) })
	defer l.SkipSRP(nil)
	if _, err := l.Login(t.Context(), LoginRequest{Username: f.Username, Password: f.Password}); err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, err := l.Sync(t.Context(), SyncRequest{Full: true}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	// A read that renders loads the keys (Sync alone stores rows without
	// unlocking them).
	if _, err := l.Collections(t.Context()); err != nil {
		t.Fatalf("Collections: %v", err)
	}

	l.r.kmu.RLock()
	ks := l.r.ks
	l.r.kmu.RUnlock()
	if ks == nil {
		t.Fatal("no key state after a sync")
	}
	if ks.trusted["bob@example.org"] == nil {
		t.Errorf("the key state lost the trusted member: %v", ks.trusted)
	}
	if len(ks.trustedTags) != 1 || !strings.HasPrefix(ks.trustedTags[0], "bob@example.org:") {
		t.Errorf("trustedTags = %v, want one tag for bob@example.org", ks.trustedTags)
	}

	// withKeys serves the same map as GroupKeys.Trusted, lower-cased, and
	// never as Own.
	w := &write{calID: cal, account: ks.account}
	err = l.withKeys(w, func(a *calendar.Access, k GroupKeys) error {
		if k.Trusted("bob@example.org") == nil || k.Trusted("Bob@Example.ORG") == nil {
			t.Error("GroupKeys.Trusted lost the member or its case folding")
		}
		if k.Own("bob@example.org") != nil {
			t.Error("a trusted member must not read as one of our addresses")
		}
		if k.Trusted("mallory@example.org") != nil {
			t.Error("an unknown author must not read as trusted")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("withKeys: %v", err)
	}
}

// pksFixture builds a Local whose Proton base URL is the httptest server
// serving handler, and the store to inspect trusted.sealed with.
func pksFixture(t *testing.T, handler http.HandlerFunc) (*Local, *store.Trusted) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	root := t.TempDir()
	dirs := paths.Dirs{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	cfg := config.Defaults(dirs)
	cfg.Proton.BaseURL = ts.URL
	sealer := &seal.KeyFile{Path: filepath.Join(root, "secrets.key")}
	l, err := NewLocal(Options{Dirs: dirs, Config: cfg, Sealer: sealer, Now: func() time.Time {
		return time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, store.NewTrusted(dirs.State, sealer)
}

// serveArmor answers every lookup with armor.
func serveArmor(armor string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pgp-keys")
		fmt.Fprint(w, armor)
	}
}

// fingerprintOf is the fingerprint publicKeyRing reads from armor.
func fingerprintOf(t *testing.T, armor string) string {
	t.Helper()
	kr, err := publicKeyRing(armor)
	if err != nil {
		t.Fatal(err)
	}
	return kr.GetKeys()[0].GetFingerprint()
}

func TestTrustLookupFetchesTheFingerprintAndPinsNothing(t *testing.T) {
	t.Parallel()
	_, pub := armoredPair(t, "Bob", "bob@example.test")
	l, trusted := pksFixture(t, serveArmor(pub))
	view, err := l.TrustLookup(context.Background(), " Bob@Example.TEST ")
	if err != nil {
		t.Fatal(err)
	}
	if view.Email != "bob@example.test" {
		t.Errorf("email = %q, want the canonical address", view.Email)
	}
	if want := fingerprintOf(t, pub); view.Fingerprint != want {
		t.Errorf("fingerprint = %q, want %q", view.Fingerprint, want)
	}
	list, err := trusted.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Members) != 0 {
		t.Errorf("lookup pinned %d members, want none", len(list.Members))
	}
	if _, err := os.Stat(trusted.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("trusted.sealed exists after a lookup: %v", err)
	}
}

func TestTrustLookupRefusals(t *testing.T) {
	t.Parallel()
	priv, pub := armoredPair(t, "Bob", "bob@example.test")
	cases := []struct {
		name    string
		handler http.HandlerFunc
		want    exitcode.Code
	}{
		{"no key found", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) }, exitcode.Usage},
		{"a private key", serveArmor(priv), exitcode.Usage},
		{"several keys", serveArmor(pub + pub), exitcode.Usage},
		{"garbage", serveArmor("not a key"), exitcode.Usage},
		{"server error", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }, exitcode.Blocked},
		{"oversized answer", serveArmor(strings.Repeat("x", 2<<20)), exitcode.Blocked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l, _ := pksFixture(t, tc.handler)
			_, err := l.TrustLookup(context.Background(), "bob@example.test")
			var ee *exitcode.Error
			if !errors.As(err, &ee) {
				t.Fatalf("err = %v, want an *exitcode.Error", err)
			}
			if ee.Code != tc.want {
				t.Errorf("code = %d, want %d (err %v)", ee.Code, tc.want, err)
			}
		})
	}
	// A network failure is the environment preventing the lookup.
	t.Run("network", func(t *testing.T) {
		t.Parallel()
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := ts.URL
		ts.Close() // the dial now fails
		root := t.TempDir()
		dirs := paths.Dirs{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
		cfg := config.Defaults(dirs)
		cfg.Proton.BaseURL = url
		sealer := &seal.KeyFile{Path: filepath.Join(root, "secrets.key")}
		l, err := NewLocal(Options{Dirs: dirs, Config: cfg, Sealer: sealer})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		_, err = l.TrustLookup(context.Background(), "bob@example.test")
		var ee *exitcode.Error
		if !errors.As(err, &ee) || ee.Code != exitcode.Blocked {
			t.Errorf("err = %v, want a blocked (network) refusal", err)
		}
	})
}

func TestTrustAddFetchedPinsOnMatch(t *testing.T) {
	t.Parallel()
	_, pub := armoredPair(t, "Bob", "bob@example.test")
	fp := fingerprintOf(t, pub)
	l, trusted := pksFixture(t, serveArmor(pub))
	// The confirmed fingerprint may be grouped and lower case, as a person
	// reads it out.
	grouped := strings.ToLower(fp[:8] + " " + fp[8:])
	view, err := l.TrustAddFetched(context.Background(), "bob@example.test", grouped)
	if err != nil {
		t.Fatal(err)
	}
	if view.Fingerprint != fp || view.Email != "bob@example.test" {
		t.Errorf("view = %+v, want the member and %q", view, fp)
	}
	list, err := trusted.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Members) != 1 || list.Members[0].Email != "bob@example.test" || list.Members[0].Key != pub {
		t.Errorf("stored = %+v, want the one member with the fetched key", list.Members)
	}
	// A colon-grouped, upper-case reading matches too (gpg style).
	colon := strings.ToUpper(fp[:4] + ":" + fp[4:8] + ":" + fp[8:])
	if _, err := l.TrustAddFetched(context.Background(), "bob@example.test", colon); err != nil {
		t.Errorf("colon-grouped confirm refused: %v", err)
	}
}

func TestTrustAddFetchedRefusesAMismatchAndPinsNothing(t *testing.T) {
	t.Parallel()
	_, pub := armoredPair(t, "Bob", "bob@example.test")
	_, other := armoredPair(t, "Mallory", "mallory@example.test")
	l, trusted := pksFixture(t, serveArmor(pub))
	wrong := fingerprintOf(t, other)
	_, err := l.TrustAddFetched(context.Background(), "bob@example.test", wrong)
	var ee *exitcode.Error
	if !errors.As(err, &ee) || ee.Code != exitcode.Usage {
		t.Fatalf("err = %v, want a usage refusal", err)
	}
	if !strings.Contains(err.Error(), wrong) || !strings.Contains(err.Error(), fingerprintOf(t, pub)) {
		t.Errorf("err = %q, want it to name both fingerprints", err)
	}
	list, _ := trusted.Load()
	if len(list.Members) != 0 {
		t.Errorf("a mismatch pinned %d members, want none", len(list.Members))
	}
}

func TestTrustAddFetchedDetectsARotationBetweenLookupAndConfirm(t *testing.T) {
	t.Parallel()
	_, pub1 := armoredPair(t, "Bob", "bob@example.test")
	_, pub2 := armoredPair(t, "Bob", "bob@example.test")
	var calls atomic.Int32
	l, trusted := pksFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			fmt.Fprint(w, pub1)
			return
		}
		fmt.Fprint(w, pub2) // the server now holds another key
	})
	view, err := l.TrustLookup(context.Background(), "bob@example.test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = l.TrustAddFetched(context.Background(), "bob@example.test", view.Fingerprint)
	var ee *exitcode.Error
	if !errors.As(err, &ee) || ee.Code != exitcode.Usage {
		t.Fatalf("err = %v, want a usage refusal on the rotated key", err)
	}
	list, _ := trusted.Load()
	if len(list.Members) != 0 {
		t.Errorf("a rotated key pinned %d members, want none", len(list.Members))
	}
}

func TestTrustAddFetchedRefusesAnEmptyConfirm(t *testing.T) {
	t.Parallel()
	_, pub := armoredPair(t, "Bob", "bob@example.test")
	l, _ := pksFixture(t, serveArmor(pub))
	_, err := l.TrustAddFetched(context.Background(), "bob@example.test", "  ")
	var ee *exitcode.Error
	if !errors.As(err, &ee) || ee.Code != exitcode.Usage {
		t.Errorf("err = %v, want a usage refusal", err)
	}
}

func TestTrustLookupRateLimitedNamesTheWait(t *testing.T) {
	t.Parallel()
	l, _ := pksFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(429)
	})
	_, err := l.TrustLookup(context.Background(), "bob@example.test")
	var ee *exitcode.Error
	if !errors.As(err, &ee) || ee.Code != exitcode.Blocked {
		t.Fatalf("err = %v, want blocked", err)
	}
	if !strings.Contains(ee.Hint, "retry in 1h0m0s") {
		t.Errorf("hint = %q, want it to name the server's wait", ee.Hint)
	}
}
