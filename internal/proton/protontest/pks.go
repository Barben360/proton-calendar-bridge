package protontest

import (
	"fmt"
	"net/http"
	"strings"
)

// PKS support (issue #190): the fake serves GET /pks/lookup?op=get&search=
// ADDRESS like Proton's public key server — measured 2026-12-31 against the
// real endpoint: no auth, 200 with the armored public key as
// application/pgp-keys, 404 with the plain text "No key found" when the
// address has none. Unlike the real server, the fake answers 404 for an
// address with no key set (the real one generates a key for a nonexistent
// @proton.me address; a test says what it means by setting the key).

// SetPKSKey sets the armored public key the fake's key server returns for
// email (canonicalised lower case), replacing any earlier one.
func (f *Fake) SetPKSKey(email, armored string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pks[strings.ToLower(strings.TrimSpace(email))] = armored
}

// servePKS answers GET /pks/lookup from the keys SetPKSKey set.
func (f *Fake) servePKS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Query().Get("op") != "get" {
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, "bad PKS request")
		return
	}
	email := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("search")))
	f.mu.Lock()
	armored, ok := f.pks[email]
	f.mu.Unlock()
	if !ok {
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "No key found")
		return
	}
	w.Header().Set("Content-Type", "application/pgp-keys")
	w.Header().Set("Content-Disposition", `attachment; filename="pubkey.asc"`)
	fmt.Fprint(w, armored)
}
