package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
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
	Kind         InviteEmailKind
	To           []string // addresses, as the body spells them
	RecurrenceID *int64   // nil: the series or the single meeting
	// Events (a VCALENDAR) and Changed are what the email is made of. Subject,
	// Body and ICS are empty until it is: it names the event's row, which a new
	// meeting does not have before InviteStepCreated.
	Events        []byte
	Changed       []string
	Subject, Body string
	ICS           []byte
	DraftID       string
	SendAt        time.Time // when the send call was made
	Outcome       InviteOutcome
	// Why is why it did not leave, or may not have, in the activity's words: it
	// names nobody. Said is the last Outcome the activity tells of: one that pcb
	// died before telling is told when the run is taken up.
	Why  string
	Said InviteOutcome
	// Ends is when the one occurrence it is about is over, and it is not sent
	// any more; zero: the run's Ends.
	Ends time.Time
	// NoRow: the write leaves the one occurrence it is about without a row of
	// its own, so the email names the series'.
	NoRow bool
	// Unanswered: a draft was asked for it without Proton saying whether it made
	// one. Another is asked for at the run's scheduled tries only, or once one of
	// them ended before it could.
	Unanswered bool
	// Counted: NotTold holds what became of its guests. Set by the write of the
	// journal that makes it so.
	Counted bool
}

// InviteRow is a row as the run made it: under another ETag it was changed
// since.
type InviteRow struct{ ID, ETag string }

// SeenRow is what the guests see of a row, to tell whether somebody changed it since.
type SeenRow struct {
	ID           string
	RecurrenceID *int64
	Sequence     int
	Sees         string   // a digest of what an update tells; "": the row could not be read
	Exdates      []int64  // the dates it excludes
	Guests       []string // the X-PM-TOKEN of each, or the address without one
}

// InviteRun is one save's sending, recorded before any call so a restart
// resumes from Step and never re-sends an email that may have left.
type InviteRun struct {
	ID, CalendarID, UID, Name, Title, From string
	Step                                   InviteStep
	Emails                                 []InviteEmail
	// Body is the object to write, normalised, SEQUENCEs set, its guests' lines
	// with their X-PM-TOKEN and its alarms (ical.Incoming.Bytes); nil: delete
	// the object.
	Body []byte
	// New: the save makes the meeting, all of its rows.
	New bool
	// Sequence is a delete's: the SEQUENCE of its cancellation (Cancelled).
	Sequence int
	// Statuses are the guests' answers when the save was planned, by
	// X-PM-TOKEN, a changed date's by the token, "@" and its RECURRENCE-ID: one
	// given since is to the time they were told, and a write that moves the
	// meeting keeps it. nil for a new meeting.
	Statuses map[string]int
	// Tokens are the X-PM-TOKENs of the guests its emails name, by lower-case
	// address: one for all the spellings of an address.
	Tokens map[string]string
	// Planned is what the guests saw of each row the save was planned on.
	Planned []SeenRow
	// Own is the account on a row, under any spelling, as SeenRow.Guests has a guest.
	Own []string
	// Replaced: the write replaces a change made in Proton since, and takes Strayed
	// off the meeting, the guests added by it. The activity says so once it landed.
	Replaced bool
	Strayed  []string
	// Deleted is the IDs of the exception rows the save deletes, and no other:
	// a row it does not name was made in Proton meanwhile, and stays.
	Deleted []string
	// Cancelled is the one occurrence the save cancels, for Proton's own guests
	// (a VCALENDAR); nil: none, or several.
	Cancelled []byte
	// LastTold is what the save tells above the SEQUENCE of the rows it leaves:
	// kept in InviteLog.LastTold once an email may have left.
	LastTold []LastTold
	// Filled: the save gives a stored date its series' guests.
	Filled bool
	// Skipped are guests who stay or are removed and whom Proton cannot send
	// to: no email is for them, and the activity names them.
	Skipped []string
	// Known is the IDs of the UID's rows before the run, recorded at prepared
	// with Stubs, what each row it makes before the emails is made of (an
	// events.Body): a new meeting and its changed dates, or the dates a save adds
	// to a series. After a create whose answer was lost, another row that holds
	// the signed parts of one is the run's own.
	Known []string
	Stubs [][]byte
	// Created is the rows made for the occasion, deleted if nothing leaves and
	// nobody changed them; a new meeting's stay together, when somebody changed
	// or added one.
	Created                []InviteRow
	Started, NextTry, Ends time.Time // Ends zero: no end
	// Attempts is how many tries of the step failed for a reason another try may
	// meet again, Refused those of them whose write was refused for good, and
	// Unreached how many Proton answered nothing of, or that say nothing against the
	// run: the next one waits longer after each, and the first two are bounded.
	Attempts, Refused, Unreached int
	// Offline: the last try was cut short of an answer of Proton's, so another is
	// made as soon as a pass gets through to it. Tried is when the last scheduled
	// one ended: a pass since then shows that Proton can be reached.
	Offline bool
	Tried   time.Time
	// Unrecorded: the activity says that the guests were told of what Proton does
	// not hold.
	Unrecorded bool
	// GivenUp is when pcb stopped trying: the run is kept for what it says, holds
	// up no other save of its meeting, and ends once none of Reached is left (none
	// from the start: with the next save that lands) or with the meeting (Over).
	// A meeting has one such run. Zero: it is in progress.
	GivenUp time.Time
	Reached []Reached
	// Seen is NotTold.Seen for a run given up that reached nobody.
	Seen string
	// Unanswered is how many drafts the run, taken up, asked for without Proton
	// saying whether it made them: each may be left in Proton Mail.
	Unanswered int
}

// NotTold is a guest an email did not reach: one who stays on a meeting and
// was not told of its change or, with Added, one who could not be invited.
type NotTold struct {
	CalendarID, UID, Title, Email string
	RecurrenceID                  *int64 // the occurrence they were not told about; nil: the series, one occurrence of it cancelled, or the single meeting
	// Added: the guest was being added and their invitation did not leave, so
	// they are not in Proton. The entry only feeds the alert ("add them
	// again"): no SCHEDULE-STATUS, and not part of the next update.
	Added       bool
	Since, Ends time.Time // Ends zero: no end
	// Seen is a digest of what the guests see of the meeting, or of the
	// occurrence, as Proton held it once the run was over, after the version of
	// that digest; "", or another version: not known yet. Another one was told them
	// by whoever wrote it.
	Seen string
}

// Reached is a guest whom an email of a save given up reached, or may have: what
// they hold of the meeting, or of the occurrence, is not what Proton holds.
type Reached struct {
	Email        string
	Token        string // their X-PM-TOKEN, one for all the spellings of their address; "": not known
	RecurrenceID *int64 // the occurrence they were told about; nil: the series, or the single meeting
	Maybe        bool   // whether the email left is not known
	Off          bool   // they are not on the meeting, as Proton held it with Seen
	Seen         string // as NotTold.Seen
}

// Cancelled is a meeting deleted with a cancellation that may have left: made
// again under its UID, in whatever calendar, it is newer than that, or the
// guests' calendars would keep it cancelled. It names nobody and nothing.
type Cancelled struct {
	Run      string // the InviteRun.ID of the delete
	UID      string
	Sequence int       // the cancellation's
	Until    time.Time // once the meeting is over
}

// LastTold is the highest SEQUENCE some calendar may hold of a series, or of one
// date of it, when no row in Proton says so, and it drops anything older: a date
// cancelled, or put back on the rule, has no row of its own any more, and a guest
// taken off the meeting was told so above the dates they know, which nobody else
// was. Like Cancelled it names nobody and nothing.
type LastTold struct {
	Run          string // the InviteRun.ID of the save, while it runs; "": it is over, or told nobody
	UID          string
	RecurrenceID *int64 // nil: the series
	Sequence     int
	// GivenUp: an email of a save given up says so, to guests who stay: they hold
	// something else than Proton under that number, so whatever is said next is
	// above it.
	GivenUp bool
	Until   time.Time // once the date, or the series, is over
}

// SentCount is the recipients of one email sent, kept for the rate.
type SentCount struct {
	At         time.Time
	Recipients int
}

// InviteLog is the content of invites.sealed. It holds titles and addresses:
// never log its fields.
type InviteLog struct {
	Runs      []InviteRun
	NotTold   []NotTold
	Cancelled []Cancelled
	LastTold  []LastTold
	Sent      []SentCount // the rate, so that a restart keeps it
}

// Invites is the sealed journal of an account's invitations. Like Answers it
// keeps no generation mirror.
type Invites struct {
	Path     string // invites.sealed
	LockPath string // invites.lock
	Sealer   seal.Sealer
	Now      func() time.Time // the clock the counts and the guests not told age by
	untold   *untoldCopy
}

// untoldCopy is the last NotTold read, and the file it was read from.
type untoldCopy struct {
	mu   sync.Mutex
	file fs.FileInfo // nil: none
	read time.Time
	list []NotTold
	err  error
}

// untoldRetry is how long a file that cannot be opened counts as nobody
// before it is opened again.
const untoldRetry = time.Minute

// NewInvites returns the store in stateDir, sealed by s.
func NewInvites(stateDir string, s seal.Sealer) *Invites {
	return &Invites{
		Path:     filepath.Join(stateDir, "invites.sealed"),
		LockPath: filepath.Join(stateDir, "invites.lock"),
		Sealer:   s,
		Now:      time.Now,
		untold:   &untoldCopy{},
	}
}

func (i *Invites) file() sealedFile[InviteLog] {
	return sealedFile[InviteLog]{path: i.Path, lock: i.LockPath, aad: "pcb-invites/v1/", version: invitesVersion, sealer: i.Sealer}
}

// Load returns the log; a missing file is an empty log. It fails with
// seal.ErrNoKey or seal.ErrCorrupt rather than return an empty log.
func (i *Invites) Load() (InviteLog, error) { return i.file().load() }

// NotTold are the guests not told of a meeting that is not over. The file is
// opened only when it changed since the last call, whoever wrote it: every read
// of a calendar asks. One that cannot be opened is an error once a minute, and
// nobody in between. The list is never to be changed.
func (i *Invites) NotTold() ([]NotTold, error) {
	u := i.untold
	u.mu.Lock()
	defer u.mu.Unlock()
	fi, err := os.Stat(i.Path)
	if errors.Is(err, fs.ErrNotExist) {
		u.file, u.list, u.err = nil, nil, nil
		return nil, nil
	}
	now := i.Now()
	same := err == nil && u.file != nil && os.SameFile(fi, u.file) && fi.ModTime().Equal(u.file.ModTime()) && fi.Size() == u.file.Size()
	switch {
	case same && u.err != nil && now.Sub(u.read) < untoldRetry:
		return nil, nil
	case !same || u.err != nil:
		var log InviteLog
		if err == nil {
			log, err = i.Load()
		}
		u.file, u.read, u.list, u.err = fi, now, log.NotTold, err
	}
	if u.err != nil {
		return nil, u.err
	}
	ended := func(n NotTold) bool { return n.over(now) }
	if slices.ContainsFunc(u.list, ended) {
		return slices.DeleteFunc(slices.Clone(u.list), ended), nil
	}
	return u.list, nil
}

// over reports whether n's meeting is over at now.
func (n NotTold) over(now time.Time) bool { return !n.Ends.IsZero() && !now.Before(n.Ends) }

// Over reports whether r's meeting is over at now; one without end is a year
// after the save.
func (r InviteRun) Over(now time.Time) bool {
	ends := r.Ends
	if ends.IsZero() {
		ends = r.Started.AddDate(1, 0, 0)
	}
	return !now.Before(ends)
}

// Over reports whether c's meeting is over at now.
func (c Cancelled) Over(now time.Time) bool { return !now.Before(c.Until) }

// Over reports whether what d is about is over at now.
func (d LastTold) Over(now time.Time) bool { return !now.Before(d.Until) }

// Update runs fn on the log under invites.lock and saves the result, without
// the counts older than sentCountAge nor what is kept of a meeting that is over
// (NotTold, Cancelled, LastTold, a run given up); an empty log removes the file. If the file cannot
// be opened, or fn fails, nothing is written.
func (i *Invites) Update(ctx context.Context, fn func(*InviteLog) error) error {
	return i.file().update(ctx, func(l *InviteLog) error {
		if err := fn(l); err != nil {
			return err
		}
		now := i.Now()
		l.Runs = slices.DeleteFunc(l.Runs, func(r InviteRun) bool { return !r.GivenUp.IsZero() && r.Over(now) })
		l.Sent = slices.DeleteFunc(l.Sent, func(c SentCount) bool { return now.Sub(c.At) > sentCountAge })
		l.NotTold = slices.DeleteFunc(l.NotTold, func(n NotTold) bool { return n.over(now) })
		l.Cancelled = slices.DeleteFunc(l.Cancelled, func(c Cancelled) bool { return c.Over(now) })
		l.LastTold = slices.DeleteFunc(l.LastTold, func(d LastTold) bool { return d.Over(now) })
		return nil
	}, func(l InviteLog) bool {
		return len(l.Runs) == 0 && len(l.NotTold) == 0 && len(l.Cancelled) == 0 && len(l.LastTold) == 0 && len(l.Sent) == 0
	})
}

// Wipe removes the file under the lock (a logout); a missing file is not an
// error.
func (i *Invites) Wipe(ctx context.Context) error { return i.file().wipe(ctx) }
