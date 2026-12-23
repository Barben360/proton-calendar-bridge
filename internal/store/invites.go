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
	InviteStepPrepared InviteStep = "prepared" // recorded, nothing called yet: no email left
	InviteStepCreated  InviteStep = "created"  // the rows of Created exist: deleted if nothing leaves
	InviteStepSending  InviteStep = "sending"  // emails are going: each one's Outcome says whether it may have left
	InviteStepTold     InviteStep = "told"     // the emails are settled: Body remains to be written
	InviteStepWritten  InviteStep = "written"  // Proton holds Body: nothing to send or write again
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
	Body                                   []byte    // the object to write, normalised, SEQUENCEs set; nil: delete it
	Created                                []string  // rows made for the occasion, deleted if nothing leaves
	Dropped                                []string  // guests added whose invitation did not leave
	Started, NextTry, Ends                 time.Time // Ends zero: no end
	Attempts                               int
}

// NotTold is a guest who stays on a meeting and was not told of its change.
type NotTold struct {
	CalendarID, UID, Title, Email string
	Since, Ends                   time.Time // Ends zero: no end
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
