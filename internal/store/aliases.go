package store

import (
	"context"
	"path/filepath"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// aliasesVersion is the envelope version of aliases.sealed.
const aliasesVersion = 1

// AliasLog is the content of aliases.sealed: the memory of the alias
// invitations feature, which survives restarts. It is sealed because it
// holds the invitations' ICS and the aliases.
type AliasLog struct {
	Position time.Time            // how far the mail was read; zero: never read
	Handled  map[string]time.Time // message ID → its time: the emails dealt with
	Retries  []AliasRetry         // the emails to try again
	Added    []time.Time          // when each new event of the last hour was added
	Events   []AliasEvent         // one record per event
}

// AliasRetry is an email whose handling failed and is tried again at NextTry.
type AliasRetry struct {
	MessageID string
	Attempts  int
	NextTry   time.Time
}

// AliasEvent is what pcb knows of one invitation's event. ChangedAt is the
// DTSTAMP of the last email that moved the series or cancelled it whole: a
// date's email written before it says nothing of the series as it is now.
type AliasEvent struct {
	UID, CalendarID                string
	Alias, ReverseAlias, MailboxID string                 // MailboxID: the address ID the email arrived at
	Organizer, Sender              string                 // Sender: whose email added the event
	Series                         *AliasVersion          // nil: single dates only
	Dates                          map[int64]AliasVersion // by RECURRENCE-ID, unix seconds
	Digest                         string                 // ical.SharedSignedDigest of the series
	ChangedAt                      time.Time
	AnsweredAt, RestoreUntil, Ends time.Time // Ends zero: no end
	Deleted                        bool
	DeletedDates                   []int64
}

// Adding reports whether nothing of e was seen in Proton yet: its rows
// missing then says nothing, where the person deleted any other event.
func (e AliasEvent) Adding() bool {
	if e.Series != nil && !e.Series.Pending {
		return false
	}
	for _, v := range e.Dates {
		if !v.Pending {
			return false
		}
	}
	return true
}

// AliasVersion is the newest version of an event, or of one of its dates,
// the organizer sent.
type AliasVersion struct {
	Sequence  int
	Stamp     time.Time
	Cancelled bool
	// Pending: not yet seen in Proton. Its write may have failed, so a
	// missing row is not one the person deleted.
	Pending bool
	// ICS is, for a date, the VEVENT to write again should Proton delete the
	// row; empty when no row is expected. For the series it is a VEVENT of
	// its times alone, which tell whether a later email moves it.
	ICS []byte
}

// Aliases is the sealed store of the alias invitations' log. Like Answers it
// keeps no generation mirror.
type Aliases struct {
	Path     string // aliases.sealed
	LockPath string // aliases.lock
	Sealer   seal.Sealer
}

// NewAliases returns the store in stateDir, sealed by s.
func NewAliases(stateDir string, s seal.Sealer) *Aliases {
	return &Aliases{
		Path:     filepath.Join(stateDir, "aliases.sealed"),
		LockPath: filepath.Join(stateDir, "aliases.lock"),
		Sealer:   s,
	}
}

func (a *Aliases) file() sealedFile[AliasLog] {
	return sealedFile[AliasLog]{path: a.Path, lock: a.LockPath, aad: "pcb-aliases/v1/", version: aliasesVersion, sealer: a.Sealer}
}

// Load returns the log; a missing file is an empty log. It fails with
// seal.ErrNoKey or seal.ErrCorrupt rather than return an empty log.
func (a *Aliases) Load() (AliasLog, error) { return a.file().load() }

// Update runs fn on the log under aliases.lock and saves the result; an
// empty log removes the file. If the file cannot be opened, or fn fails,
// nothing is written.
func (a *Aliases) Update(ctx context.Context, fn func(*AliasLog) error) error {
	return a.file().update(ctx, fn, func(l AliasLog) bool {
		return l.Position.IsZero() && len(l.Handled) == 0 && len(l.Retries) == 0 && len(l.Added) == 0 && len(l.Events) == 0
	})
}

// Wipe removes the file under the lock (a logout); a missing file is not an
// error.
func (a *Aliases) Wipe(ctx context.Context) error { return a.file().wipe(ctx) }
