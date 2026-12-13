package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/acl"
	"github.com/Barben360/proton-calendar-bridge/internal/atomicfile"
	"github.com/Barben360/proton-calendar-bridge/internal/filelock"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// MaxActivity is how many activity entries answers.sealed keeps: the newest.
const MaxActivity = 100

// answersVersion is the envelope version of answers.sealed.
const answersVersion = 1

// AnswerStep is how far an answer got. An intent only moves forward, but for
// one whose reply was certainly not sent when pcb stopped: it may go back to
// the step it can be sent from.
type AnswerStep string

// The steps, in order.
const (
	StepPrepared AnswerStep = "prepared" // recorded, nothing called yet
	StepUpgraded AnswerStep = "upgraded" // the auto-added row was upgraded
	StepDrafted  AnswerStep = "drafted"  // the REPLY draft exists (DraftID)
	StepSending  AnswerStep = "sending"  // the send call was made (SendAt)
	StepSent     AnswerStep = "sent"     // the email left, or NoReply: the status write remains
)

// IntentAttendee is an exception row's attendee whose status is reset.
// Previous is its status when the series was answered.
type IntentAttendee struct {
	EventID    string
	AttendeeID string
	Previous   int
}

// IntentAlarm is one row's alarm write: Notifications null is the
// calendar's defaults, [] none; a row with no entry gets no alarm write.
type IntentAlarm struct {
	EventID       string
	Notifications json.RawMessage
}

// AnswerIntent is one answer in progress, recorded before any call so a
// restart resumes from Step and never re-sends an email marked sent.
type AnswerIntent struct {
	ID, CalendarID, EventID, UID string
	RecurrenceID                 *int64 // nil in phase 2: series answers only
	Answer                       string // accepted | tentative | declined
	Comment                      string
	NoReply                      bool   // SCHEDULE-AGENT=CLIENT: record only, no email
	Sequence                     int    // the organizer's SEQUENCE when answered
	Meeting                      string // a digest of the event's times and recurrence when answered; "" in an intent written before it was kept
	Previous                     int    // the account's status before the answer; the answer's once Proton was seen to hold it, or acknowledged it
	Unseen                       bool   // Previous is the answer's from Proton's acknowledgement alone: the rows were not read to see it (false in an intent written before)
	AttendeeID                   string
	Exceptions                   []IntentAttendee // exception rows to reset
	Upgrade                      bool             // the master row carried an AddressKeyPacket
	From, To, Title              string
	ProtonOrganizer              bool
	DraftID                      string
	Step                         AnswerStep
	Created                      time.Time // when the answer was recorded (alerts' Since)
	SendAt                       time.Time // when the send call was made (the 15-minute grace)
	Attempts                     int       // 0-based: answerBackoff(Attempts) is the next wait
	NextTry, Ends                time.Time // Ends zero: no end
	Alarms                       []IntentAlarm
}

// ActivityKind is what an activity entry records.
type ActivityKind string

// The kinds.
const (
	ActivityReplySent           ActivityKind = "reply-sent"
	ActivityReplyNotSent        ActivityKind = "reply-not-sent"
	ActivityReplyOutcomeUnknown ActivityKind = "reply-outcome-unknown"
	ActivityStatusPending       ActivityKind = "status-pending"
	ActivityStatusRecorded      ActivityKind = "status-recorded"
	ActivityAnswerDropped       ActivityKind = "answer-dropped"
)

// ActivityEntry is one line of the answers' activity log.
type ActivityEntry struct {
	At                          time.Time
	Kind                        ActivityKind
	Title, Counterparty, Detail string
	// Answer is what was answered (accepted | tentative | declined), Emailed
	// whether the answer sends an email (no NoReply), and Held whether
	// Proton holds the answer's status when the entry was written. An entry
	// written before they were kept has none of them: it cannot say.
	Answer  string
	Emailed bool
	Held    StatusHeld
}

// StatusHeld is whether Proton holds an answer's status: it does (what is
// left are its reminders or its single dates), it does not as far as pcb
// could write it, or pcb could not read the rows back to tell.
type StatusHeld string

// The values of ActivityEntry.Held.
const (
	HeldYes     StatusHeld = "held"
	HeldNo      StatusHeld = "not-held"
	HeldUnknown StatusHeld = "unknown"
)

// AnswerLog is the content of answers.sealed. Activity is oldest first.
type AnswerLog struct {
	Intents  []AnswerIntent
	Activity []ActivityEntry
}

// Answers is the sealed store of an account's answers in progress and of
// their activity. Unlike Secrets it keeps no generation mirror: exactly once
// does not cover restoring an older answers.sealed (an intent back at
// prepared after its reply left would send a second one).
type Answers struct {
	Path     string // answers.sealed
	LockPath string // answers.lock
	Sealer   seal.Sealer
}

// NewAnswers returns the store in stateDir, sealed by s.
func NewAnswers(stateDir string, s seal.Sealer) *Answers {
	return &Answers{
		Path:     filepath.Join(stateDir, "answers.sealed"),
		LockPath: filepath.Join(stateDir, "answers.lock"),
		Sealer:   s,
	}
}

func answersAAD(sealer string) []byte { return []byte("pcb-answers/v1/" + sealer) }

// Load returns the log; a missing file is an empty log. It fails with
// seal.ErrNoKey or seal.ErrCorrupt rather than return an empty log.
func (a *Answers) Load() (AnswerLog, error) {
	raw, err := atomicfile.ReadFile(a.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return AnswerLog{}, nil
	}
	if err != nil {
		return AnswerLog{}, err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return AnswerLog{}, fmt.Errorf("%s: not a sealed store: %w", a.Path, seal.ErrCorrupt)
	}
	switch {
	case env.Version > answersVersion:
		return AnswerLog{}, &UnsupportedError{Newer: true}
	case env.Version < answersVersion:
		return AnswerLog{}, fmt.Errorf("%s: envelope version %d: %w", a.Path, env.Version, seal.ErrCorrupt)
	case env.Sealer != a.Sealer.Name():
		return AnswerLog{}, &UnsupportedError{Sealer: env.Sealer}
	}
	plain, err := a.Sealer.Open(env.Data, answersAAD(env.Sealer))
	if err != nil {
		return AnswerLog{}, err
	}
	var log AnswerLog
	if err := json.Unmarshal(plain, &log); err != nil { // never echo it: it may quote the plaintext
		return AnswerLog{}, fmt.Errorf("%s: %w", a.Path, seal.ErrCorrupt)
	}
	return log, nil
}

// Update runs fn on the log under answers.lock and saves the result, keeping
// the newest MaxActivity activity entries; an empty log removes the file. If
// the file cannot be opened, or fn fails, nothing is written.
func (a *Answers) Update(ctx context.Context, fn func(*AnswerLog) error) error {
	if err := acl.MkdirAll(filepath.Dir(a.Path)); err != nil {
		return err
	}
	unlock, err := filelock.Lock(ctx, a.LockPath)
	if err != nil {
		return err
	}
	defer unlock()
	log, err := a.Load()
	if err != nil {
		return err
	}
	if err := fn(&log); err != nil {
		return err
	}
	if n := len(log.Activity); n > MaxActivity {
		log.Activity = append([]ActivityEntry(nil), log.Activity[n-MaxActivity:]...)
	}
	if len(log.Intents) == 0 && len(log.Activity) == 0 {
		return a.remove()
	}
	plain, err := json.Marshal(log)
	if err != nil {
		return err
	}
	name := a.Sealer.Name()
	sealed, err := a.Sealer.Seal(plain, answersAAD(name))
	clear(plain)
	if err != nil {
		return err
	}
	out, err := json.Marshal(envelope{Version: answersVersion, Sealer: name, Data: sealed})
	if err != nil {
		return err
	}
	return atomicfile.Write(a.Path, out)
}

// Wipe removes the file under the lock (a logout); a missing file is not an
// error.
func (a *Answers) Wipe(ctx context.Context) error {
	if err := acl.MkdirAll(filepath.Dir(a.Path)); err != nil {
		return err
	}
	unlock, err := filelock.Lock(ctx, a.LockPath)
	if err != nil {
		return err
	}
	defer unlock()
	return a.remove()
}

func (a *Answers) remove() error {
	err := os.Remove(a.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		syncDir(filepath.Dir(a.Path))
	}
	return err
}
