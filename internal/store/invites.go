package store

import (
	"context"
	"path/filepath"
	"slices"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// invitesVersion is the envelope version of invites.sealed.
const invitesVersion = 1

// sentCountAge is how long a SentCount is kept: the longest rate window.
const sentCountAge = 24 * time.Hour

// InviteStep is how far a sending run got: where a restart takes it up.
type InviteStep string

// The steps, in order.
const (
	// No email left. The rows may have been created all the same, the answer
	// lost: Known tells them from the others.
	InviteStepPrepared InviteStep = "prepared"
	// The rows of Created exist: deleted if nothing leaves.
	InviteStepCreated InviteStep = "created"
	// Emails are going: each one's Outcome says whether it may have left.
	InviteStepSending InviteStep = "sending"
	// No email is left to send: Body remains to be written, or the object
	// deleted (a nil Body).
	InviteStepTold InviteStep = "told"
	// Proton holds Body, or the object is deleted (a nil Body). An email may
	// still be unknown: it is read back, and an invitation that did not leave
	// has its guest removed, by another write.
	InviteStepWritten InviteStep = "written"
)

// InviteEmailKind is what an email tells its guests.
type InviteEmailKind string

// The kinds.
const (
	InviteEmailCancel     InviteEmailKind = "cancel"
	InviteEmailUpdate     InviteEmailKind = "update"
	InviteEmailInvitation InviteEmailKind = "invitation"
)

// InviteOutcome is what became of one email.
type InviteOutcome string

// The outcomes.
const (
	InviteOutcomeNotTried InviteOutcome = ""         // nothing called for it: it has not left
	InviteOutcomeDrafted  InviteOutcome = "drafted"  // its draft exists, the send call was not made: it has not left
	InviteOutcomeSending  InviteOutcome = "sending"  // the send call was made: never sent again, read back by DraftID
	InviteOutcomeSent     InviteOutcome = "sent"     // it left: never sent again
	InviteOutcomeNotSent  InviteOutcome = "not-sent" // it certainly did not leave
	InviteOutcomeUnknown  InviteOutcome = "unknown"  // it may have left: never sent again, read back by DraftID
)

// InviteEmail is one email of a run.
type InviteEmail struct {
	Kind          InviteEmailKind
	To            []string // addresses, as the body spells them
	RecurrenceID  *int64   // nil: the series or the single meeting
	Subject, Body string
	ICS           []byte
	DraftID       string
	SendAt        time.Time // when the send call was made
	Outcome       InviteOutcome
}

// InviteRun is one save's sending, recorded before any call so a restart
// resumes from Step and never re-sends an email that may have left.
type InviteRun struct {
	ID, CalendarID, UID, Name, Title, From string
	Step                                   InviteStep
	Emails                                 []InviteEmail
	Body                                   []byte // the object to write, normalised, SEQUENCEs set; nil: delete it
	// Known is the IDs of the UID's rows before the run, recorded at prepared.
	// After a create whose answer was lost, any other row of the UID without
	// guests is the run's own.
	Known                  []string
	Created                []string  // rows made for the occasion, deleted if nothing leaves
	Dropped                []string  // guests added whose invitation did not leave
	Started, NextTry, Ends time.Time // Ends zero: no end
	Attempts               int
}

// NotTold is a guest an email did not reach: one who stays on a meeting and
// was not told of its change or, with Added, one who could not be invited.
type NotTold struct {
	CalendarID, UID, Title, Email string
	RecurrenceID                  *int64 // the occurrence they were not told about; nil: the series or the single meeting
	// Added: the guest was being added and their invitation did not leave, so
	// they are not in Proton. The entry only feeds the alert ("add them
	// again"): no SCHEDULE-STATUS, and not part of the next update.
	Added       bool
	Since, Ends time.Time // Ends zero: no end
}

// SentCount is the recipients of one email sent, kept for the rate.
type SentCount struct {
	At         time.Time
	Recipients int
}

// InviteLog is the content of invites.sealed. It holds titles and addresses:
// never log its fields.
type InviteLog struct {
	Runs    []InviteRun
	NotTold []NotTold
	Sent    []SentCount // the rate, so that a restart keeps it
}

// Invites is the sealed journal of an account's invitations. Like Answers it
// keeps no generation mirror.
type Invites struct {
	Path     string // invites.sealed
	LockPath string // invites.lock
	Sealer   seal.Sealer
	Now      func() time.Time // the clock the counts age by
}

// NewInvites returns the store in stateDir, sealed by s.
func NewInvites(stateDir string, s seal.Sealer) *Invites {
	return &Invites{
		Path:     filepath.Join(stateDir, "invites.sealed"),
		LockPath: filepath.Join(stateDir, "invites.lock"),
		Sealer:   s,
		Now:      time.Now,
	}
}

func (i *Invites) file() sealedFile[InviteLog] {
	return sealedFile[InviteLog]{path: i.Path, lock: i.LockPath, aad: "pcb-invites/v1/", version: invitesVersion, sealer: i.Sealer}
}

// Load returns the log; a missing file is an empty log. It fails with
// seal.ErrNoKey or seal.ErrCorrupt rather than return an empty log.
func (i *Invites) Load() (InviteLog, error) { return i.file().load() }

// Update runs fn on the log under invites.lock and saves the result, without
// the counts older than sentCountAge; an empty log removes the file. If the
// file cannot be opened, or fn fails, nothing is written.
func (i *Invites) Update(ctx context.Context, fn func(*InviteLog) error) error {
	return i.file().update(ctx, func(l *InviteLog) error {
		if err := fn(l); err != nil {
			return err
		}
		now := i.Now()
		l.Sent = slices.DeleteFunc(l.Sent, func(c SentCount) bool { return now.Sub(c.At) > sentCountAge })
		return nil
	}, func(l InviteLog) bool { return len(l.Runs) == 0 && len(l.NotTold) == 0 && len(l.Sent) == 0 })
}

// Wipe removes the file under the lock (a logout); a missing file is not an
// error.
func (i *Invites) Wipe(ctx context.Context) error { return i.file().wipe(ctx) }
