package service

// Deleting someone else's invitation (decision 0025, RFC 6638 §3.2.2.3). The
// organizer keeps a guest who deletes the event without a word, so one still
// to come is declined first, like any answer (answers.go), and then deleted.
// Where the organizer has nothing to learn, or pcb cannot tell them, the
// event is only deleted.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// declining says whether a delete may decline the invitation it deletes.
type declining int

const (
	declineNever  declining = iota // the app tells the organizer itself, or asked that nobody does
	declineAgreed                  // yes
	declineAsk                     // the person was not told of it: a delete that needs it is ErrPreconditionFailed
)

type withoutReplyKey struct{}

// WithoutReply marks ctx as a DELETE whose client asked that the organizer is
// not told (Schedule-Reply: F, RFC 6638 §8.1).
func WithoutReply(ctx context.Context) context.Context {
	return context.WithValue(ctx, withoutReplyKey{}, true)
}

// decliningOf is what a calendar app's DELETE may do. On the compatibility
// URLs, where calendar-auto-schedule is never advertised, the app sends the
// organizer its own email (ruling S4, WithAccountURL).
func decliningOf(ctx context.Context) declining {
	if off, _ := ctx.Value(withoutReplyKey{}).(bool); off || !viaAccountURL(ctx) {
		return declineNever
	}
	return declineAgreed
}

// DeletePreview is what deleting an event does beside deleting it.
type DeletePreview struct {
	// Declines: From emails Organizer that the person declines, first.
	Declines        bool
	From, Organizer string
	// Untold: it is someone else's invitation, still to come and not
	// declined, and its organizer is not told.
	Untold bool
}

// PreviewDelete implements Agenda.
func (l *Local) PreviewDelete(ctx context.Context, ref EventRef) (DeletePreview, error) {
	if err := checkRef(ref); err != nil {
		return DeletePreview{}, err
	}
	if l.closed.Load() {
		return DeletePreview{}, errClosed()
	}
	if err := l.waitingErr(); err != nil {
		return DeletePreview{}, err
	}
	w, err := l.beginWrite(ctx, ref.CalendarID)
	if err != nil {
		return DeletePreview{}, err
	}
	defer w.unlock()
	st, err := l.read(ctx, w, ref.UID, "")
	if err != nil {
		return DeletePreview{}, err
	}
	if !st.live {
		return DeletePreview{}, noSuchObject()
	}
	a, open, err := l.declineOf(w, ref.UID, st.group)
	switch {
	case err != nil:
		return DeletePreview{}, err
	case a != nil:
		return DeletePreview{Declines: true, From: a.From, Organizer: a.Organizer}, nil
	}
	return DeletePreview{Untold: open}, nil
}

// declineOf is the decline that goes before deleting the event uid, whose
// rows are g: nil when there is none to send. open says the event is someone
// else's invitation, still to come and not declined. The calendar's lock is
// held.
func (l *Local) declineOf(w *write, uid string, g cache.Group) (a *AnswerWrite, open bool, err error) {
	on, err := l.answersSwitch()
	if err != nil {
		return nil, false, err
	}
	account, keyless := l.ownAddresses(), l.keylessAddresses() // before withKeys: they take the keys' lock themselves
	own := l.ownWith(account, uid)
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		a, open = declineBefore(OpenGroup(g, k), account, own, keyless, l.o.Now())
		return nil
	})
	if err != nil || a == nil || !on {
		return nil, open, err
	}
	err = l.routeAnswer(uid, a)
	if _, ok := errors.AsType[*WriteRefusal](err); ok {
		return nil, open, nil // the alias cannot answer: never from another address
	}
	if err != nil {
		return nil, open, err
	}
	return a, open, nil
}

// declineBefore is declineOf on g, opened (OpenGroup), but for the switch and
// the alias's route. account are the account's addresses, own those and the
// alias of the event's record. A group it cannot read is no invitation to it:
// one can delete an event one cannot read (ruling M4-R27).
func declineBefore(g Group, account, own, keyless func(string) bool, now time.Time) (a *AnswerWrite, open bool) {
	rows, inv, err := checkGroup(g, account)
	if err != nil || !inv {
		return nil, false
	}
	master, exceptions := splitRows(rows)
	if master == nil {
		return nil, false // dates of a series alone: Proton's web app answers none either
	}
	if st, ok := master.stored.Get("STATUS"); ok && strings.EqualFold(st.Value, "CANCELLED") {
		return nil, false
	}
	if ends := answerEnds(master, exceptions); !ends.IsZero() && !ends.After(now) {
		return nil, false
	}
	from, err := answerFrom(g, account, keyless)
	if err != nil {
		from, err = answerFrom(g, own, keyless)
	}
	if err != nil {
		return nil, true
	}
	d, err := answerWriteFor(g, mail.AnswerDeclined, from, own)
	if err != nil {
		return nil, true
	}
	if d.Previous == mail.AnswerDeclined.Status() {
		return nil, false
	}
	return &d, true
}

// ErrDeclinedNotDeleted: the organizer was told that the person declines, but
// the event could not be deleted. It comes with the delete's own cause.
var ErrDeclinedNotDeleted = errors.New("the organizer was told that you decline, but the event was not deleted")

// declineAndDelete gives a, the decline of the event uid, then deletes the
// event, served at name. No lock is held. An answer that fails is its own
// error, and the event stays, unless its email could never leave
// (WriteRefusal.Final): the event is then deleted and told is false. After
// the answer the delete runs even when the caller hung up, on the event as it
// is by then: the answer changed its ETag. One the organizer changed
// meanwhile, which waits for an answer again, is ErrPreconditionFailed.
func (l *Local) declineAndDelete(ctx context.Context, calID, uid, name string, a AnswerWrite) (told bool, err error) {
	a.Seen = true // planned on the version the caller's precondition holds for
	out, err := l.answer(ctx, calID, uid, a, nil, "")
	if wr, ok := errors.AsType[*WriteRefusal](err); ok && wr.Final {
		err = nil
	} else {
		told = err == nil && out.Reply == replySent
	}
	if err != nil {
		return false, err
	}
	failed := func(err error) error {
		if told {
			return declinedNotDeleted(err)
		}
		return err
	}
	ctx = context.WithoutCancel(ctx)
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	w, err := l.beginWrite(pre, calID)
	if err != nil {
		return told, failed(l.unsent(ctx, pre, calID, err))
	}
	defer w.unlock()
	uid, st, p, err := l.prepareDelete(pre, w, name, Precondition{})
	if errors.Is(err, ErrNoSuchObject) {
		return told, nil
	}
	if err != nil {
		return told, failed(l.unsent(ctx, pre, calID, err))
	}
	if out.Dropped != "" {
		again, _, err := l.declineOf(w, uid, st.group)
		if err != nil {
			return told, failed(err)
		}
		if again != nil {
			return told, failed(preconditionFailed())
		}
	}
	if err := l.execute(ctx, w, uid, st.group, p, true); err != nil {
		return told, failed(err)
	}
	return told, nil
}

// declinedNotDeleted is err, a delete that failed after its decline left,
// saying so.
func declinedNotDeleted(err error) error {
	var ee *exitcode.Error
	if !errors.As(err, &ee) {
		return err
	}
	return writeFail(ee.Code, fmt.Errorf("%w: %w", ErrDeclinedNotDeleted, ee.Err), "read the event again, then delete it again")
}
