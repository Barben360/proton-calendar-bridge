package mail

// Sending a REPLY exactly once (design §6.4): a draft, its ICS, then one
// send, the caller's journal written before each step that a restart must
// know about. A send whose answer is lost is read back, never sent again.

import (
	"context"
	"errors"
	"fmt"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

// SendGrace is how long after a send call a draft that still reads unsent
// may yet be sent by Proton: until then the outcome is unknown and the
// draft is kept; from then on it is deleted and the reply not sent.
const SendGrace = 15 * time.Minute

// cleanupTimeout bounds the delete of a draft that was not sent, run
// detached from the caller's cancellation: a caller that gave up must not
// leave the draft behind.
const cleanupTimeout = 30 * time.Second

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
// failure behind an outcome other than Sent. DraftLeft is set on NotSent
// when the draft was not deleted: it is still in the mailbox, and DeleteErr
// is why (never part of Cause, which says why the reply was not sent).
type Result struct {
	Outcome   Outcome
	DraftID   string
	Cause     error
	DraftLeft bool
	DeleteErr error
}

// Send sends the email m (a REPLY, REQUEST or CANCEL, by m.Method) from
// from (kr: its unlocked keyring) to the addressees to, each sealed as its
// Recipient says, in one email, at most once. An empty or duplicated list of
// addressees, or an unknown method, is NotSent before any call.
//
// With draftID "" it creates the draft and journals its ID (j.Drafted)
// before uploading the ICS; a journal failure deletes the draft. With a
// draftID (a restart before the send) it reads the draft back: sent is
// Sent, gone NotSent, and a draft without its ICS gets it. A draft that
// could not be read is left as it is: NotSent, the Cause wrapping
// ErrDraftUnread and DraftLeft set, and the same Send may be tried again
// later. It then journals
// j.Sending and calls SendDraft once. A failure that cannot have sent the
// email (api.MayHaveApplied false: not sent, a 3xx or 4xx, 429 and 401
// included) deletes the draft: NotSent. Any other failure may have sent
// it: the draft is read back at once (Resolve, now() taken just before the
// send). Any other failure before the send is NotSent, the draft deleted
// once its ID is known (a draft whose creation was ambiguous is left
// behind). Every
// delete runs even when ctx is cancelled (cleanupTimeout); one that fails
// sets DraftLeft. SendDraft is never called twice.
func Send(ctx context.Context, c *api.Client, from gpa.Address, kr *crypto.KeyRing, to []Addressee, m Message, draftID string, j Journal, now func() time.Time) Result {
	var d Draft
	if draftID == "" {
		var err error
		if d, err = CreateDraft(ctx, c, from, kr, to, m); err != nil {
			return Result{Outcome: OutcomeNotSent, Cause: err}
		}
		if err := j.Drafted(ctx, d.ID); err != nil {
			return abandon(ctx, c, d.ID, fmt.Errorf("recording the email's draft: %w", err))
		}
	} else {
		var (
			st  State
			err error
		)
		d, st, err = LoadDraft(ctx, c, kr, draftID)
		switch {
		case errors.Is(err, ErrDraftUnread):
			return Result{Outcome: OutcomeNotSent, DraftID: draftID, Cause: err, DraftLeft: true}
		case err != nil:
			// Never sent: Sending was not journalled, or Send would not be
			// called with this draft.
			return abandon(ctx, c, draftID, err)
		case st == StateSent:
			return Result{Outcome: OutcomeSent, DraftID: draftID}
		case st == StateGone:
			return Result{Outcome: OutcomeNotSent, DraftID: draftID, Cause: ErrDraftGone}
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
	err := SendDraft(ctx, c, d, kr, to, m)
	switch {
	case err == nil:
		return Result{Outcome: OutcomeSent, DraftID: d.ID}
	case !api.MayHaveApplied(err):
		return abandon(ctx, c, d.ID, err)
	}
	res := Resolve(ctx, c, d.ID, sendAt, now())
	if res.Outcome != OutcomeSent {
		res.Cause = errors.Join(err, res.Cause)
	}
	return res
}

// abandon deletes the draft of a reply that was not sent: NotSent, cause
// first. A delete that fails sets DraftLeft and is kept apart, in DeleteErr.
func abandon(ctx context.Context, c *api.Client, draftID string, cause error) Result {
	if err := deleteDetached(ctx, c, draftID); err != nil {
		return Result{Outcome: OutcomeNotSent, DraftID: draftID, Cause: cause, DraftLeft: true, DeleteErr: err}
	}
	return Result{Outcome: OutcomeNotSent, DraftID: draftID, Cause: cause}
}

// deleteDetached is DeleteDraft run even when ctx is cancelled, within
// cleanupTimeout.
func deleteDetached(ctx context.Context, c *api.Client, draftID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return DeleteDraft(ctx, c, draftID)
}

// errUnsent is the cause of a draft that still reads unsent within the
// grace: the send may yet complete.
var errUnsent = fmt.Errorf("%w: %w", ErrAmbiguous, ErrUnsentYet)

// The causes Resolve (and Send) give for a draft they read back, for a
// caller to word truthfully: the draft is gone from Proton Mail; it still
// reads unsent within SendGrace of the send, which may yet complete; it
// still read unsent once SendGrace had passed, and was deleted.
var (
	ErrDraftGone        = errors.New("the email's draft is gone")
	ErrUnsentYet        = errors.New("the email's draft still reads unsent")
	ErrUnsentAfterGrace = errors.New("the email's draft still read unsent after the send's grace")
)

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
		return Result{Outcome: OutcomeNotSent, DraftID: draftID, Cause: ErrDraftGone}
	case now.Before(sendAt.Add(SendGrace)):
		return Result{Outcome: OutcomeUnknown, DraftID: draftID, Cause: errUnsent}
	}
	if err := deleteDetached(ctx, c, draftID); err != nil {
		return Result{Outcome: OutcomeUnknown, DraftID: draftID, Cause: err}
	}
	return Result{Outcome: OutcomeNotSent, DraftID: draftID,
		Cause: fmt.Errorf("%w (%s)", ErrUnsentAfterGrace, SendGrace)}
}
