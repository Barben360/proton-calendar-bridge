package service

// Deleting someone else's invitation (decision 0028, RFC 6638 §3.2.2.3). The
// organizer keeps a guest who deletes the event without a word, so one still
// to come is declined first, like any answer (answers.go), and then deleted.
// Where the organizer has nothing to learn, or pcb cannot tell them, the
// event is only deleted.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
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
	in, err := l.intentOf(w.calID, uid)
	if err != nil {
		return nil, false, err
	}
	by := decliner{account: l.ownAddresses(), keyless: l.keylessAddresses(), given: in} // before withKeys: they take the keys' lock themselves
	by.own = l.ownWith(by.account, uid)
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		a, open = declineBefore(OpenGroup(g, k), by, l.o.Now())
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

// decliner is whom a decline can come from.
type decliner struct {
	// account are the account's addresses, own those and the alias of the
	// event's record, keyless those pcb cannot send from.
	account, own, keyless func(string) bool
	// given is the unfinished answer to the event, nil if none: the organizer
	// may have it already, though no row says so yet.
	given *store.AnswerIntent
}

// expected ranks how much the organizer counts on acc: 2 when it accepted
// (maybe included), 1 unanswered, 0 declined.
func (d decliner) expected(acc account) int {
	status := acc.att.Status
	if d.given != nil && strings.EqualFold(d.given.From, acc.email) && d.given.Answer != string(mail.AnswerDeclined) {
		status = mail.Answer(d.given.Answer).Status()
	}
	switch status {
	case mail.AnswerDeclined.Status():
		return 0
	case mail.AnswerAccepted.Status(), mail.AnswerTentative.Status():
		return 2
	}
	return 1
}

// from is the address that declines on the row r: of those pcb can send from,
// the one the organizer counts on most, then an address of the account
// before the alias, then the first line's; "" when there is none. One email
// is enough, as it is the same person: once an address declined, those that
// never answered do not count. declined says that the organizer expects none.
func (d decliner) from(r *row) (email string, declined bool) {
	list, err := accountsOn(r, func(e string) bool { return d.own(e) || d.keyless(e) })
	if err != nil {
		return "", false
	}
	list = slices.DeleteFunc(list, func(acc account) bool { return acc.att == nil })
	declined = slices.ContainsFunc(list, func(acc account) bool { return d.expected(acc) == 0 })
	least := 1
	if declined {
		least = 2
	}
	best := 0
	for _, acc := range list {
		n := d.expected(acc)
		if n < least {
			continue
		}
		declined = false
		n *= 2
		if d.account(acc.email) {
			n++
		}
		if n > best && d.own(acc.email) && !d.keyless(acc.email) {
			best, email = n, acc.email
		}
	}
	return email, declined
}

// declineBefore is declineOf on g, opened (OpenGroup), but for the switch and
// the alias's route. A group it cannot read is no invitation to it: one can
// delete an event one cannot read (ruling M4-R27).
func declineBefore(g Group, by decliner, now time.Time) (a *AnswerWrite, open bool) {
	rows, inv, err := checkGroup(g, by.account)
	if err != nil || !inv {
		return nil, false
	}
	master, exceptions := splitRows(rows)
	if master == nil {
		// Dates of a series alone, which pcb cannot answer (answerFrom).
		for _, x := range exceptions {
			if _, declined := by.from(x); !declined && toCome(x, nil, now) {
				return nil, true
			}
		}
		return nil, false
	}
	if !toCome(master, exceptions, now) {
		return nil, false
	}
	from, declined := by.from(master)
	if declined {
		return nil, false
	}
	d, err := answerWriteFor(g, mail.AnswerDeclined, from, by.own)
	if err != nil {
		return nil, true // no address to decline from included
	}
	return &d, true
}

// anywhere is the zone where a day ends last (UTC-12): a time that names no
// instant is over once it is there.
var anywhere = time.FixedZone("UTC-12", -12*3600)

// toCome reports whether the event of row r, with its changed dates, is
// neither cancelled nor over. An end pcb cannot tell is still to come.
func toCome(r *row, exceptions map[int64]*row, now time.Time) bool {
	if st, ok := r.stored.Get("STATUS"); ok && strings.EqualFold(st.Value, "CANCELLED") {
		return false
	}
	ends := answerEnds(r, exceptions, anywhere)
	return ends.IsZero() || ends.After(now)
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
	uid, st, p, err := l.prepareDelete(pre, w, name, Precondition{}, nil)
	if errors.Is(err, ErrNoSuchObject) {
		return told, nil
	}
	if err != nil {
		return told, failed(l.unsent(ctx, pre, calID, err))
	}
	if p.needsLookup() { // it became a meeting of the account's own
		return told, failed(preconditionFailed())
	}
	changed, err := l.changedSince(w, uid, st.group, a)
	if err == nil && !changed && out.Dropped != "" {
		var again *AnswerWrite // an answer given elsewhere meanwhile
		again, _, err = l.declineOf(w, uid, st.group)
		changed = again != nil
	}
	if err != nil {
		return told, failed(err)
	}
	if changed {
		return told, failed(preconditionFailed())
	}
	if err := l.execute(ctx, w, uid, st.group, p, true); err != nil {
		return told, failed(err)
	}
	return told, nil
}

// changedSince reports whether the rows g of the event uid are another
// version of the meeting than the one a declines (sameMeeting), which then
// asks for an answer again. One that can be answered no more, as a cancelled
// one, does not.
func (l *Local) changedSince(w *write, uid string, g cache.Group, a AnswerWrite) (changed bool, err error) {
	own := l.ownFor(uid) // before withKeys: it takes the keys' lock itself
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error {
		now, err := answerWriteFor(OpenGroup(g, k), a.Answer, a.From, own)
		changed = err == nil && !a.sameMeeting(now)
		return nil
	})
	return changed, err
}

// declinedNotDeleted is err, a delete that failed after its decline left,
// saying so. The decline changed the event's ETag.
func declinedNotDeleted(err error) error {
	var ee *exitcode.Error
	if !errors.As(err, &ee) {
		return err
	}
	hint := "read the event again, then delete it again"
	if ee.Hint != "" && !errors.Is(err, ErrPreconditionFailed) {
		hint = ee.Hint + " (read the event again first)"
	}
	return writeFail(ee.Code, fmt.Errorf("%w: %w", ErrDeclinedNotDeleted, ee.Err), hint)
}
