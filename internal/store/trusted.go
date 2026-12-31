package store

import (
	"context"
	"path/filepath"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// trustedVersion is the envelope version of trusted.sealed.
const trustedVersion = 1

// TrustedMember is one member of a shared calendar the account trusts: pcb
// verifies the parts they authored with Key before re-signing them (issue
// #188, spec/designs/2026-12-30-trusted-members-design.md). Email is the
// member's address, canonical lower case; Key is the armored public key as
// given, public material only; Fingerprint is that key's fingerprint, what
// the user confirms and what a listing shows.
type TrustedMember struct {
	Email       string
	Key         string
	Fingerprint string
	Added       time.Time
}

// TrustedList is the content of trusted.sealed.
type TrustedList struct {
	Members []TrustedMember
}

// Trusted is the sealed store of an account's trusted members. Like Answers
// it keeps no generation mirror. It is sealed because the email-to-key
// binding is the whole security of the feature: another local process must
// not edit it unnoticed. It is the user's configuration, as clients.json is:
// a logout must not wipe it (the service's Logout sees to that, design
// 2026-12-30-trusted-members §4), and removing the account deletes the whole
// directory with it.
type Trusted struct {
	Path     string // trusted.sealed
	LockPath string // trusted.lock
	Sealer   seal.Sealer
}

// NewTrusted returns the store in stateDir, sealed by s.
func NewTrusted(stateDir string, s seal.Sealer) *Trusted {
	return &Trusted{
		Path:     filepath.Join(stateDir, "trusted.sealed"),
		LockPath: filepath.Join(stateDir, "trusted.lock"),
		Sealer:   s,
	}
}

func (t *Trusted) file() sealedFile[TrustedList] {
	return sealedFile[TrustedList]{path: t.Path, lock: t.LockPath, aad: "pcb-trusted/v1/", version: trustedVersion, sealer: t.Sealer}
}

// Load returns the list; a missing file is an empty list. It fails with
// seal.ErrNoKey or seal.ErrCorrupt rather than return an empty list.
func (t *Trusted) Load() (TrustedList, error) { return t.file().load() }

// Update runs fn on the list under trusted.lock and saves the result; an
// empty list removes the file. If the file cannot be opened, or fn fails,
// nothing is written.
func (t *Trusted) Update(ctx context.Context, fn func(*TrustedList) error) error {
	return t.file().update(ctx, fn, func(l TrustedList) bool { return len(l.Members) == 0 })
}
