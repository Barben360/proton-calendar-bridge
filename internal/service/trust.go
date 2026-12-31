package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/pks"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// This file holds the trusted members of a shared calendar (issue #188,
// spec/designs/2026-12-30-trusted-members-design.md): the loading of their
// public keys into the key state, and the commands that manage the list.

// TrustedMemberView is one trusted member as the CLI and the UI show them:
// the email, the fingerprint of their key — what the user confirmed when
// adding the member — and when they were added. The armored key itself is
// not served back.
type TrustedMemberView struct {
	Email       string    `json:"email"`
	Fingerprint string    `json:"fingerprint"`
	Added       time.Time `json:"added"`
}

// canonicalEmail is an email address as the trust list keys it: trimmed and
// lower case. The error is a usage error: the address is the invocation's.
func canonicalEmail(email string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(email))
	local, domain, ok := strings.Cut(e, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || strings.ContainsAny(e, " \t\r\n") {
		return "", usage("an email address is expected, such as bob@example.org", "pass the member's address as it appears in the shared calendar")
	}
	return e, nil
}

// TrustList returns the account's trusted members, by email.
func (l *Local) TrustList(ctx context.Context) ([]TrustedMemberView, error) {
	list, err := l.trusted.Load()
	if err != nil {
		return nil, storeError(err, l.keyFile())
	}
	out := make([]TrustedMemberView, 0, len(list.Members))
	for _, m := range list.Members {
		out = append(out, TrustedMemberView{Email: m.Email, Fingerprint: m.Fingerprint, Added: m.Added})
	}
	slices.SortFunc(out, func(a, b TrustedMemberView) int { return strings.Compare(a.Email, b.Email) })
	return out, nil
}

// TrustAdd adds or replaces a trusted member: the email and the armored
// public key of that member, whose fingerprint the caller shows the user to
// confirm. A key that does not parse or holds private material is refused.
// The change takes effect at the next sign-in (trustedKeys).
func (l *Local) TrustAdd(ctx context.Context, email, armoredKey string) (TrustedMemberView, error) {
	e, err := canonicalEmail(email)
	if err != nil {
		return TrustedMemberView{}, err
	}
	kr, err := publicKeyRing(armoredKey)
	if err != nil {
		return TrustedMemberView{}, usage("the key file must hold one armored public key: "+err.Error(), "export the member's public key (Proton's web app, gpg --export) and give pcb its path (--key-file, or the Key file entry in pcb-ui)")
	}
	keys := kr.GetKeys()
	if len(keys) != 1 {
		return TrustedMemberView{}, usage("the key file must hold exactly one key", "export the member's public key alone")
	}
	return l.pinTrusted(ctx, e, armoredKey, keys[0].GetFingerprint())
}

// pinTrusted adds or replaces the member in the sealed list: the canonical
// email, the armored public key and its fingerprint. Re-adding replaces the
// key in place, keeping one entry per email.
func (l *Local) pinTrusted(ctx context.Context, e, armoredKey, fingerprint string) (TrustedMemberView, error) {
	view := TrustedMemberView{Email: e, Fingerprint: fingerprint, Added: l.o.Now()}
	member := store.TrustedMember{Email: e, Key: armoredKey, Fingerprint: fingerprint, Added: view.Added}
	err := l.trusted.Update(ctx, func(list *store.TrustedList) error {
		for i, m := range list.Members {
			if m.Email == e {
				list.Members[i] = member // re-adding replaces the key
				return nil
			}
		}
		list.Members = append(list.Members, member)
		return nil
	})
	if err != nil {
		return TrustedMemberView{}, storeError(err, l.keyFile())
	}
	return view, nil
}

// TrustedKeyView is a fetched key as the CLI and the UI show it before
// pinning: the member's address and the fingerprint to confirm with them.
// A lookup pins nothing.
type TrustedKeyView struct {
	Email       string `json:"email"`
	Fingerprint string `json:"fingerprint"`
}

// fetchedKey is one validated lookup of Proton's key server.
type fetchedKey struct {
	armored     string
	fingerprint string
}

// fetchKey returns the public key Proton's key server holds for the
// canonical email e, validated with the key file's own refusals
// (publicKeyRing: one armor block, public material only, exactly one key).
// Measured 2026-12-31, the server answers a nonexistent address with a
// generated key too, so a fetched key proves nothing on its own: the
// fingerprint is shown for the user to confirm with the member, and only a
// confirmed match pins (TrustAddFetched).
func (l *Local) fetchKey(ctx context.Context, e string) (fetchedKey, error) {
	armored, err := l.pks.Lookup(ctx, e)
	if err != nil {
		return fetchedKey{}, l.lookupError(err, e)
	}
	kr, err := publicKeyRing(armored)
	if err != nil {
		return fetchedKey{}, usage("the key Proton's server returns for "+e+" must hold one armored public key: "+err.Error(), "check the address with the member; a key file works too (--key-file)")
	}
	keys := kr.GetKeys()
	if len(keys) != 1 {
		return fetchedKey{}, usage("the key Proton's server returns for "+e+" must hold exactly one key", "check the address with the member; a key file works too (--key-file)")
	}
	return fetchedKey{armored: armored, fingerprint: keys[0].GetFingerprint()}, nil
}

// lookupError maps a failed fetch: no key held for the address, or a key
// the server should not serve, is a usage refusal; an HTTP answer is the
// environment preventing the lookup; anything else — the network above
// all — goes through mapError like any Proton call.
func (l *Local) lookupError(err error, e string) error {
	var httpErr *pks.HTTPError
	switch {
	case errors.Is(err, pks.ErrNotFound):
		return usage("Proton's key server holds no key for "+e, "check the address with the member; a key file works too (--key-file)")
	case errors.Is(err, pks.ErrTooLarge):
		return blocked("Proton's key server returned an answer too large to be a key", "try again later; a key file works too (--key-file)")
	case errors.As(err, &httpErr):
		if httpErr.Status == 429 && httpErr.RetryAfter > 0 {
			return blocked("Proton's key server is rate limiting requests", "retry in "+httpErr.RetryAfter.Round(time.Second).String()+"; a key file works too (--key-file)")
		}
		return blocked(fmt.Sprintf("Proton's key server answered HTTP %d", httpErr.Status), "try again later; a key file works too (--key-file)")
	default:
		return mapError(err, l.keyFile())
	}
}

// normFingerprint normalizes a fingerprint for comparison and for naming in
// a refusal: lower case, no whitespace and no colons — the case gopenpgp
// gives and the list shows — so a grouped (spaces or gpg-style colons) or
// upper-case reading matches the key's own.
func normFingerprint(s string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == ':' {
			return -1
		}
		return r
	}, s))
}

// TrustLookup fetches the member's public key from Proton's key server and
// returns its fingerprint for the user to confirm with the member. It pins
// nothing: the sealed list is not touched (issue #190).
func (l *Local) TrustLookup(ctx context.Context, email string) (TrustedKeyView, error) {
	e, err := canonicalEmail(email)
	if err != nil {
		return TrustedKeyView{}, err
	}
	fk, err := l.fetchKey(ctx, e)
	if err != nil {
		return TrustedKeyView{}, err
	}
	return TrustedKeyView{Email: e, Fingerprint: fk.fingerprint}, nil
}

// TrustAddFetched fetches the member's public key from Proton's key server
// and pins it only when its fingerprint matches confirm, compared
// case-insensitively with whitespace ignored, so a fingerprint read out
// grouped matches. A mismatch pins nothing and names both fingerprints; it
// also catches a key rotation between the lookup and the confirm. The
// change takes effect at the next sign-in (trustedKeys).
func (l *Local) TrustAddFetched(ctx context.Context, email, confirm string) (TrustedMemberView, error) {
	e, err := canonicalEmail(email)
	if err != nil {
		return TrustedMemberView{}, err
	}
	if normFingerprint(confirm) == "" {
		return TrustedMemberView{}, usage("a fingerprint to confirm is expected", "run pcb trust lookup "+e+" to see the key's fingerprint, then confirm it with the member")
	}
	fk, err := l.fetchKey(ctx, e)
	if err != nil {
		return TrustedMemberView{}, err
	}
	if normFingerprint(confirm) != normFingerprint(fk.fingerprint) {
		return TrustedMemberView{}, usage("the key Proton's server returns for "+e+" has fingerprint "+fk.fingerprint+", not the confirmed "+normFingerprint(confirm)+"; nothing was pinned", "check the member's key again — it may have been rotated — then re-run with the fingerprint pcb trust lookup shows")
	}
	return l.pinTrusted(ctx, e, fk.armored, fk.fingerprint)
}

// errNotTrusted aborts a TrustRemove whose email is not in the list, so
// nothing is written.
var errNotTrusted = errors.New("not a trusted member")

// TrustRemove removes a trusted member. The change takes effect at the next
// sign-in (trustedKeys).
func (l *Local) TrustRemove(ctx context.Context, email string) error {
	e, err := canonicalEmail(email)
	if err != nil {
		return err
	}
	err = l.trusted.Update(ctx, func(list *store.TrustedList) error {
		for i, m := range list.Members {
			if m.Email == e {
				list.Members = slices.Delete(list.Members, i, i+1)
				return nil
			}
		}
		return errNotTrusted
	})
	if errors.Is(err, errNotTrusted) {
		return usage(e+" is not a trusted member", "list them with pcb trust list")
	}
	if err != nil {
		return storeError(err, l.keyFile())
	}
	return nil
}

// trustedKeys loads the account's trusted members' public keys, by lower-case
// email, for a fresh key state (loadKeys): a change to the list takes effect
// at the next sign-in, as an address-key rotation does. A list that cannot be
// opened, or a key in it that does not parse or holds private material, is
// logged and skipped: the safe direction is today's refusal (pcb:not-ours),
// never a re-sign of something unverified.
func (l *Local) trustedKeys() map[string]*crypto.KeyRing {
	list, err := l.trusted.Load()
	if err != nil {
		l.log().Error("the trusted members list cannot be opened, so no member is trusted", "error_class", errorClass(err))
		return nil
	}
	out := make(map[string]*crypto.KeyRing, len(list.Members))
	for _, m := range list.Members {
		kr, err := publicKeyRing(m.Key)
		if err != nil {
			// no address in the log: the convention is IDs only
			l.log().Error("a trusted member's key is refused, so they are not trusted", "error_class", errorClass(err))
			continue
		}
		out[strings.ToLower(m.Email)] = kr
	}
	return out
}

// publicKeyRing parses an armored public key into a ring that can verify but
// never sign: any private material — the primary key's or a subkey's — is
// refused. The errors are fixed strings: they never echo the key.
func publicKeyRing(armored string) (*crypto.KeyRing, error) {
	key, err := crypto.NewKeyFromArmored(armored)
	if err != nil {
		return nil, errors.New("the key does not parse")
	}
	// gopenpgp reads the first armor block only: count the blocks ourselves,
	// so a file holding several keys is refused instead of having its first
	// key trusted and the rest silently ignored.
	if strings.Count(armored, "-----BEGIN PGP") > 1 {
		return nil, errors.New("the file holds several keys, one is expected")
	}
	if holdsPrivateMaterial(key) {
		return nil, errors.New("the key holds private material, a public key is expected")
	}
	kr, err := crypto.NewKeyRing(key)
	if err != nil {
		return nil, errors.New("the key ring cannot be built")
	}
	return kr, nil
}

// holdsPrivateMaterial reports whether key or any of its subkeys carries
// private material: gopenpgp's IsPrivate looks at the primary key only, and
// an armor can hold a public primary with a secret subkey.
func holdsPrivateMaterial(key *crypto.Key) bool {
	if key.IsPrivate() {
		return true
	}
	entity := key.GetEntity()
	if entity == nil {
		return false
	}
	for _, sub := range entity.Subkeys {
		if sub.PrivateKey != nil {
			return true
		}
	}
	return false
}
