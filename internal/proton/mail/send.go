package mail

// Sending a REPLY exactly once (design §6.4): a draft, its ICS, then one
// send, the caller's journal written before each step that a restart must
// know about. A send whose answer is lost is read back, never sent again.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

// SendGrace is how long after a send call a draft that still reads unsent
// may yet be sent by Proton: until then the outcome is unknown and the
// draft is kept; from then on it is deleted and the reply not sent.
const SendGrace = 15 * time.Minute

// Journal is the caller's durable record of a send. Each method returns
// once the record is durable; Send makes no further call until it has.
type Journal interface {
	// Drafted records the draft's ID, before its ICS is uploaded.
	Drafted(ctx context.Context, draftID string) error
	// Sending records that the send is about to be called: from then on the
	// reply may have left, and a restart resolves it rather than sending.
	Sending(ctx context.Context) error
}

// Outcome is what became of a reply. The zero value is not one.
type Outcome int

// The outcomes.
const (
	OutcomeSent    Outcome = iota + 1 // the email left
	OutcomeNotSent                    // it did not, and will not, leave
	OutcomeUnknown                    // it may have left: Resolve later
)

func (o Outcome) String() string {
	switch o {
	case OutcomeSent:
		return "sent"
	case OutcomeNotSent:
		return "not sent"
	case OutcomeUnknown:
		return "unknown"
	}
	return "invalid"
}

// Result is a send's outcome: the draft's ID once one exists, and the
// failure behind an outcome other than Sent.
type Result struct {
	Outcome Outcome
	DraftID string
	Cause   error
}

// Send sends the REPLY m from from (kr: its unlocked keyring) to the
// organiser to, sealed for r, at most once.
//
// With draftID "" it creates the draft and journals its ID (j.Drafted)
// before uploading the ICS; a journal failure deletes the draft. With a
// draftID (a restart before the send) it reads the draft back: sent is
// Sent, gone NotSent, and a draft without its ICS gets it. It then journals
// j.Sending and calls SendDraft once. A definite refusal (api.ErrNotSent,
// or a 4xx that is not session-wide) deletes the draft: NotSent. Any other
// failure may have sent the email: the draft is read back at once
// (Resolve, now() taken as the send's time). Any failure before the send
// is NotSent, the draft deleted once its ID is known (a draft whose
// creation was ambiguous is left behind). SendDraft is never called twice.
func Send(ctx context.Context, c *api.Client, from gpa.Address, kr *crypto.KeyRing, to string, r Recipient, m Message, draftID string, j Journal, now func() time.Time) Result {
	var d Draft
	if draftID == "" {
		var err error
		if d, err = CreateDraft(ctx, c, from, kr, to, m); err != nil {
			return Result{Outcome: OutcomeNotSent, Cause: err}
		}
		if err := j.Drafted(ctx, d.ID); err != nil {
			return abandon(ctx, c, d.ID, fmt.Errorf("recording the reply's draft: %w", err))
		}
	} else {
		var (
			st  State
			err error
		)
		d, st, err = LoadDraft(ctx, c, kr, draftID)
		switch {
		case err != nil:
			// Never sent: Sending was not journalled, or Send would not be
			// called with this draft.
			return abandon(ctx, c, draftID, err)
		case st == StateSent:
			return Result{Outcome: OutcomeSent, DraftID: draftID}
		case st == StateGone:
			return Result{Outcome: OutcomeNotSent, DraftID: draftID, Cause: errors.New("the reply's draft is gone")}
		}
	}
	if d.attKey == nil {
		if err := AttachICS(ctx, c, kr, &d, m); err != nil {
			return abandon(ctx, c, d.ID, err)
		}
	}
	if err := j.Sending(ctx); err != nil {
		return abandon(ctx, c, d.ID, fmt.Errorf("recording the send: %w", err))
	}
	sendAt := now()
	err := SendDraft(ctx, c, d, kr, to, r, m)
	switch {
	case err == nil:
		return Result{Outcome: OutcomeSent, DraftID: d.ID}
	case refused(ctx, err):
		return abandon(ctx, c, d.ID, err)
	}
	res := Resolve(ctx, c, d.ID, sendAt, now())
	if res.Outcome != OutcomeSent {
		res.Cause = errors.Join(err, res.Cause)
	}
	return res
}

// refused reports a send that definitely did not leave: it never reached
// Proton, or Proton refused it with a 4xx that is about this request (not
// a 429 or the session).
func refused(ctx context.Context, err error) bool {
	if errors.Is(err, api.ErrNotSent) {
		return true
	}
	var ae *api.Error
	return errors.As(err, &ae) && ae.Status >= http.StatusBadRequest && ae.Status < http.StatusInternalServerError &&
		!api.SessionWide(ctx, err)
}

// abandon deletes the draft of a reply that was not sent: NotSent, cause
// first, the delete's failure joined (the draft is then left behind).
func abandon(ctx context.Context, c *api.Client, draftID string, cause error) Result {
	if err := DeleteDraft(ctx, c, draftID); err != nil {
		cause = errors.Join(cause, err)
	}
	return Result{Outcome: OutcomeNotSent, DraftID: draftID, Cause: cause}
}

// errUnsent is the cause of a draft that still reads unsent within the
// grace: the send may yet complete.
var errUnsent = fmt.Errorf("%w: the reply's draft still reads unsent", ErrAmbiguous)

// Resolve reads back the draft of a send called at sendAt whose outcome was
// lost: sent is Sent, gone NotSent; still a draft before sendAt+SendGrace
// is Unknown, the draft kept (the send may still complete), from then on
// the draft is deleted: NotSent (Unknown if the delete fails). A read
// failure is Unknown.
func Resolve(ctx context.Context, c *api.Client, draftID string, sendAt, now time.Time) Result {
	st, err := DraftState(ctx, c, draftID)
	switch {
	case err != nil:
		return Result{Outcome: OutcomeUnknown, DraftID: draftID, Cause: err}
	case st == StateSent:
		return Result{Outcome: OutcomeSent, DraftID: draftID}
	case st == StateGone:
		return Result{Outcome: OutcomeNotSent, DraftID: draftID, Cause: errors.New("the reply's draft is gone")}
	case now.Before(sendAt.Add(SendGrace)):
		return Result{Outcome: OutcomeUnknown, DraftID: draftID, Cause: errUnsent}
	}
	if err := DeleteDraft(ctx, c, draftID); err != nil {
		return Result{Outcome: OutcomeUnknown, DraftID: draftID, Cause: err}
	}
	return Result{Outcome: OutcomeNotSent, DraftID: draftID,
		Cause: fmt.Errorf("the reply's draft still read unsent %s after the send", SendGrace)}
}
