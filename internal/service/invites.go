package service

// Saving a meeting the account organises, once its plan tells its guests
// something or adds one (design 2026-12-20-invites §7.2 and §8). PutObject
// and DeleteObject plan it first without the network, and hand it over to
// Local.invite, which has the guests looked up at Proton and refuses, before
// anything is sent or written, what could not be delivered; what passes is sent
// and written by its run (inviterun.go).

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/report"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// The rate of an account's emails to its guests (design §8), counted apart
// from its replies (maxAnswers) and kept in the journal. A person never sends
// that much; a looping client does.
const (
	maxInviteEmails     = 30 // within inviteEmailWindow
	maxInviteRecipients = 300
	inviteEmailWindow   = time.Hour
	inviteDay           = 24 * time.Hour // the window of maxInviteRecipients
)

// The lookups of a save's guests.
const (
	canonicalBatch  = 50 // addresses in one canonical call
	lookupsAtOnce   = 8
	lookupBudgets   = 3 // the lookups' budget, in pre-send budgets: 200 guests at the client's 4 requests a second
	reasonLostGuest = "Proton cannot send to a guest who was added"
)

// guestBook is what Proton said of a save's guests, by lower-case address.
type guestBook struct {
	// canonical, its keys lower-case as WritePlan.Unresolved gives them, is the
	// canonical form of each: an address Proton refuses stands for itself. nil:
	// not asked (Unresolved was empty).
	canonical   map[string]string
	recipients  map[string]mail.Recipient // how the email to each is sealed
	unreachable map[string]bool           // those Proton cannot send to
}

// canon is Defaults.Canonical by b.
func (b guestBook) canon() func(string) string {
	if b.canonical == nil {
		return nil
	}
	return func(email string) string { return b.canonical[email] }
}

// firstPlan is a save's plan as made before any lookup: the write it was made
// in, whose lock is released, and the rows it was made on.
type firstPlan struct {
	WritePlan
	w     *write
	group cache.Group
}

// telling is a save whose emails may leave: every check passed. The account's
// turn (answerMu) and the calendar's lock (w) are held.
type telling struct {
	w     *write
	name  string // the object's, as requested
	uid   string
	state objectState // its rows as Proton holds them now
	// plan is made on them. Its Invite's groups hold only guests of
	// book.recipients.
	plan planned
	book guestBook
	// skipped are the guests who stay or are removed and whom Proton cannot
	// send to: the activity names them.
	skipped []string
}

// needsLookup reports whether p cannot run as it is: it tells guests
// something, or adds one whose canonical address is not known (Local.invite).
func (p WritePlan) needsLookup() bool { return p.Invite != nil || len(p.Unresolved) > 0 }

// invite saves the meeting uid of calendar calID, served at name, whose first
// plan needsLookup: in is the client's body, nil for a delete, and cond its
// precondition. It is called with the calendar's lock released. In order:
//
//  1. the account's turn, replies included (inviteTurn), and whether the save
//     still holds then. A save that emails nobody (a guest added whom the app
//     emails itself, a meeting that is over) waits for no turn;
//  2. the lookups (lookUpGuests), before the calendar's lock is taken: slow
//     ones hold up no sync nor write;
//  3. the plan again, under the lock, on the rows Proton holds now. It must
//     tell the same guests the same as the plan the lookups were made for,
//     else ErrPreconditionFailed: the client reads the meeting again. One that
//     repeats what Proton holds by now is saved already;
//  4. the guests Proton cannot reach are left out, and all of them from a
//     delete whose email cannot be written (unwritable). Nobody left to tell:
//     an ordinary write;
//  5. the checks that need the lock (inviteRefused). Up to there nothing is
//     sent, written nor recorded, and a caller that hangs up ends it;
//  6. the run: the journal, the emails, the write (runInvite), which nothing
//     stops any more.
//
// Lock order: the turn, then the calendar's lock, as Local.answer.
func (l *Local) invite(ctx context.Context, calID, name, uid string, in *ical.Incoming, cond Precondition, first firstPlan) (PutResult, error) {
	ctx = l.withRecordBudget(ctx)
	quiet := first.Invite == nil && !first.Undecided
	if !quiet {
		unlock, err := l.inviteTurn(ctx, calID, uid, first.w.account)
		if err != nil {
			return PutResult{}, err
		}
		defer unlock()
	}
	want, book, err := l.lookUpGuests(ctx, calID, uid, in, first)
	if err != nil {
		return PutResult{}, err
	}

	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	w, err := l.beginWrite(pre, calID)
	if err != nil {
		return PutResult{}, l.unsent(ctx, pre, calID, err)
	}
	defer w.unlock()
	if w.account != first.w.account {
		return PutResult{}, otherAccount()
	}
	t := telling{w: w, name: name, uid: uid, book: book}
	if in != nil {
		t.state, t.plan, err = l.preparePut(ctx, pre, w, name, *in, cond, book.canon())
	} else {
		var now string
		now, t.state, t.plan, err = l.prepareDelete(pre, w, name, cond, book.canon())
		if err == nil && now != uid {
			err = preconditionFailed()
		}
	}
	if err != nil {
		return PutResult{}, l.unsent(ctx, pre, calID, err)
	}
	if in != nil && t.plan.repeats() { // the same save ended meanwhile
		return PutResult{}, nil
	}
	// quiet: canonical addresses only take guests out of the emails, so a
	// plan that emails somebody now is another one, and its turn was not
	// taken. An answer or alarms alone: it became someone else's invitation.
	if t.plan.stale || !sameTelling(want, t.plan.WritePlan) || quiet && t.plan.Invite != nil || t.plan.Answer != nil || len(t.plan.Personal) > 0 {
		return PutResult{}, preconditionFailed()
	}
	title, detail := "", skippedDetail // for the activity, when nobody is left to tell
	if t.plan.Invite != nil {
		title = titleOf(t.plan.Invite.Groups[0].Events[0])
		t.skipped = t.plan.Invite.leaveOut(book.unreachable)
		if unwritten := l.unwritable(t); len(unwritten) > 0 {
			t.skipped, detail = append(t.skipped, unwritten...), unwrittenDetail
			t.plan.Invite.Groups = nil
		}
		if len(t.plan.Invite.Groups) == 0 {
			told := t.plan.LastTold
			if t.plan, err = l.planUntold(pre, t); err == nil {
				t.plan.LastTold = told
				err = l.sendable(pre)
			}
			if err != nil {
				return PutResult{}, l.unsent(ctx, pre, calID, err)
			}
		}
	}
	if t.plan.Invite == nil {
		if len(t.plan.Ops) == 0 {
			return PutResult{}, nil
		}
		l.keepTold(ctx, w, t.plan.LastTold)
		if err := l.execute(ctx, w, uid, t.state.group, t.plan, in == nil); err != nil {
			return PutResult{}, err
		}
		l.forgetNotTold(ctx, w, uid, nil)
		if detail == unwrittenDetail {
			w.log.Warn("a meeting was deleted without telling its guests: pcb could not write their email", "calendar", calID)
		}
		if len(t.skipped) > 0 {
			l.noteInvites(ctx, calID, l.inviteEntry(title, store.ActivityGuestsNotTold, t.skipped, detail))
		}
		return PutResult{Created: t.plan.Created}, nil
	}
	if err := l.inviteRefused(pre, t); err != nil {
		return PutResult{}, l.unsent(ctx, pre, calID, err)
	}
	if err := l.sendable(pre); err != nil {
		return PutResult{}, l.unsent(ctx, pre, calID, err)
	}
	if l.tellHook != nil {
		l.tellHook(t)
	}
	run, err := l.newInviteRun(t)
	if err != nil {
		return PutResult{}, err
	}
	if t.plan.Created && t.state.hrefOf(uid) != name { // preparePut left it to the run
		if err := l.recordAlias(ctx, w, name, uid, t.state); err != nil {
			return PutResult{}, err
		}
	}
	l.inviteFirst.Store(run.ID, true)
	defer l.wakeInvites() // what the save leaves is inviteLoop's from its first wait on
	defer l.inviteFirst.Delete(run.ID)
	if err := l.runInvite(ctx, w, run, *t.plan.Invite, t.book); err != nil {
		return PutResult{}, err
	}
	return PutResult{Created: t.plan.Created}, nil
}

// unwrittenDetail is why the activity names the guests of a deleted meeting
// (unwritable).
const unwrittenDetail = "deleted without an email: pcb could not write it"

// unwritable are the guests of t, a delete, when the email to them cannot be
// written, for a time zone pcb does not know, say: no try would ever send it,
// and the meeting must not stay for it. A change is refused instead.
func (l *Local) unwritable(t telling) (guests []string) {
	if !t.plan.Invite.Delete || len(t.plan.Invite.Groups) == 0 {
		return nil
	}
	run, err := l.newInviteRun(t)
	if err == nil {
		_, err = l.writeEmails(run, t.state.group)
	}
	if err == nil {
		return nil
	}
	for _, g := range t.plan.Invite.Groups {
		guests = append(guests, g.To...)
	}
	return guests
}

// inviteTurn waits, within the pre-send budget, until the account sends no
// other email of its own (answers and invitations: answerMu), and returns the
// release. The save must still hold then: the account is the one it was
// planned for, the invites switch is on, and no earlier save of the meeting is
// unsettled.
func (l *Local) inviteTurn(ctx context.Context, calID, uid, account string) (func(), error) {
	pre, cancel := l.inviteBudget(ctx, "turn", l.preSendBudget())
	defer cancel()
	unlock, err := l.lockAnswers(pre)
	switch {
	case err != nil && ctx.Err() != nil:
		return nil, l.fail(ctx.Err()) // the caller hung up
	case err != nil:
		return nil, invitationInFlight()
	}
	err = l.onWriter(func(_ *cache.Cache, s *served) error {
		if s.account != account {
			return otherAccount()
		}
		return nil
	})
	if err == nil {
		err = l.invitesStillOn()
	}
	if err == nil {
		var unread error
		if unread, err = l.inviteUnsettled(calID, uid); err == nil && unread != nil {
			err = storeError(unread, l.keyFile())
		}
	}
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// inviteBudget is budgetContext for the step stage of a save, which a test may
// end when it wants (budgetHook).
func (l *Local) inviteBudget(ctx context.Context, stage string, budget time.Duration) (context.Context, func()) {
	pre, cancel := budgetContext(ctx, budget)
	if l.budgetHook == nil {
		return pre, cancel
	}
	pre, spend := context.WithCancelCause(pre)
	l.budgetHook(stage, func() { spend(errPreSendSpent) })
	return pre, func() {
		spend(nil)
		cancel()
	}
}

// invitesStillOn is ErrPreconditionFailed once the invites switch is off, or
// the error of a state.json that does not tell.
func (l *Local) invitesStillOn() error {
	st, err := store.LoadState(l.o.Dirs.State)
	switch {
	case err != nil:
		return stateError(err)
	case !st.InvitesOn():
		return preconditionFailed()
	}
	return nil
}

// inviteUnsettled is RefuseInvitationInFlight while an earlier save of the
// meeting uid is in the journal: an email whose outcome is not known, or a
// write still owed, which would undo any other save, whoever makes it and
// whatever the switches say by then. One given up owes nothing any more. The
// refusal has it tried once more (askInvite), so the client is told to come back
// soon. unread is why the journal cannot tell.
func (l *Local) inviteUnsettled(calID, uid string) (unread, err error) {
	log, err := l.invites.Load()
	if err != nil {
		return err, nil
	}
	for _, r := range log.Runs {
		if r.CalendarID == calID && r.UID == uid && r.GivenUp.IsZero() {
			l.askInvite(r.ID, false)
			return nil, invitationInFlight()
		}
	}
	return nil, nil
}

// withoutJournal is fn, the plan of a write of g by in (nil: a delete), when
// inviteUnsettled could not read the journal: unread is why, nil when it did.
// An event with guests of its own is not planned while invites is on: guests
// says so.
func withoutJournal(unread error, in *ical.Incoming, guests *bool, fn func(Group, Defaults) (WritePlan, error)) func(Group, Defaults) (WritePlan, error) {
	if unread == nil {
		return fn
	}
	return func(g Group, d Defaults) (WritePlan, error) {
		if *guests = d.Invites && (&planner{d: d}).invites(g, in); *guests {
			return WritePlan{}, unread
		}
		return fn(g, d)
	}
}

// journalUnread logs that a write goes on without the journal.
func (w *write) journalUnread(unread error) {
	if unread != nil {
		w.log.Warn("whether an earlier save of the event is unfinished cannot be told: the journal of invitations cannot be opened", "calendar", w.calID, "reason", keyCause(unread))
	}
}

// lookUpGuests asks Proton what the save needs to know of its guests, within
// lookupBudgets pre-send budgets: the canonical addresses first's plan lacks,
// then, for the guests it emails (want: first's plan, made again on the same
// rows with those addresses), how each email is sealed. The save is refused
// when it has too many guests, before their keys are asked, or adds one
// Proton cannot send to.
//
// It is refused over the rate too, before anything is asked, so that a looping
// client costs no lookup; one that would email more guests than a day allows
// is refused for good instead, as no wait would mend it. The guests Proton cannot reach are not known then,
// and count; inviteRefused has the last word. A plan that removes a guest and
// adds one waits for their canonical addresses: they may be the same.
func (l *Local) lookUpGuests(ctx context.Context, calID, uid string, in *ical.Incoming, first firstPlan) (want WritePlan, book guestBook, err error) {
	budget := lookupBudgets * l.preSendBudget()
	look, cancel := l.inviteBudget(ctx, "lookups", budget)
	defer cancel()
	defer func() { err = l.unsentWithin(ctx, look, budget, calID, err) }()

	want = first.WritePlan
	maybeSame := len(first.Unresolved) > 0 && first.Removed > 0
	early := func(p WritePlan) error {
		if err := tooManyGuests(p, math.MaxInt); err != nil { // the account's own limit is asked below
			return err
		}
		return l.inviteRate(p.Invite)
	}
	if !maybeSame {
		if err := early(first.WritePlan); err != nil {
			return want, book, err
		}
	}
	if len(first.Unresolved) > 0 {
		var refused []string
		if book.canonical, refused, err = l.canonicals(look, first.w.account, first.Unresolved); err != nil {
			return want, book, err
		}
		again, err := l.planWith(look, first.w, uid, first.group, true, true, book.canon(), func(g Group, d Defaults) (WritePlan, error) {
			if in == nil {
				return PlanDeleteTelling(g, d)
			}
			return Plan(g, *in, d)
		})
		if err != nil {
			return want, book, err
		}
		want = again.WritePlan
		if err := guestsLost(slices.DeleteFunc(slices.Clone(want.Added), func(email string) bool {
			return !slices.Contains(refused, strings.ToLower(email))
		})); err != nil {
			return want, book, err
		}
		if maybeSame {
			if err := early(want); err != nil {
				return want, book, err
			}
		}
	}
	if want.Invite == nil && len(want.Added) == 0 {
		return want, book, nil
	}
	limit := 0
	err = l.lookUp(look, first.w.account, func(ctx context.Context, c *api.Client) (err error) {
		limit, err = mail.RecipientLimit(ctx, c)
		return err
	})
	if err != nil {
		return want, book, err
	}
	if err := tooManyGuests(want, limit); err != nil || want.Invite == nil {
		return want, book, err
	}
	if book.recipients, book.unreachable, err = l.recipients(look, first.w.account, want.Invite.emailed()); err != nil {
		return want, book, err
	}
	var lost []string
	for _, g := range want.Invite.Groups {
		for _, email := range g.To {
			if g.Kind == mail.KindInvitation && book.unreachable[strings.ToLower(email)] {
				lost = append(lost, email)
			}
		}
	}
	return want, book, guestsLost(lost)
}

// lookUp runs op, which changes nothing at Proton, on the session of account.
// Its error is mapped: Proton's own may quote the address it was asked about.
func (l *Local) lookUp(ctx context.Context, account string, op func(context.Context, *api.Client) error) error {
	err := l.answerCall(ctx, account, op)
	if humanVerificationAsked(err) {
		return humanVerification()
	}
	return l.fail(err)
}

// canonicals is Proton's canonical form of each of emails, given in lower
// case, by that address. One Proton refuses is among refused, and stands for
// itself: a guest already stored, or an address of the account's own, must not
// stop every save of the meeting.
func (l *Local) canonicals(ctx context.Context, account string, emails []string) (out map[string]string, refused []string, err error) {
	out = make(map[string]string, len(emails))
	for batch := range slices.Chunk(emails, canonicalBatch) {
		err := l.lookUp(ctx, account, func(ctx context.Context, c *api.Client) error {
			got, none, err := mail.CanonicalEmails(ctx, c, batch)
			maps.Copy(out, got)
			for _, email := range none {
				out[email] = email
			}
			refused = append(refused, none...)
			return err
		})
		if err != nil {
			return nil, nil, err
		}
	}
	return out, refused, nil
}

// recipients is how an email to each of emails (in lower case) is sealed,
// lookupsAtOnce lookups at a time, and those Proton cannot send to. Any other
// failure ends the lookups. So does a panic in one, raised again here
// (report.Carried): on a goroutine of its own it would end pcb, past the guards
// of the goroutine that saves.
func (l *Local) recipients(ctx context.Context, account string, emails []string) (found map[string]mail.Recipient, unreachable map[string]bool, err error) {
	err = l.lookUp(ctx, account, func(ctx context.Context, c *api.Client) error {
		found, unreachable = map[string]mail.Recipient{}, map[string]bool{} // again on a renewed session
		look, cancel := context.WithCancel(ctx)
		defer cancel()
		var (
			mu     sync.Mutex
			wg     sync.WaitGroup
			failed error
			bug    *report.Carried
			next   = make(chan string)
		)
		for range min(lookupsAtOnce, len(emails)) {
			wg.Go(func() {
				defer func() {
					if v := recover(); v != nil {
						stack := debug.Stack()
						mu.Lock()
						defer mu.Unlock()
						if bug == nil {
							bug = &report.Carried{Value: v, Stack: stack}
						}
						cancel()
					}
				}()
				for email := range next {
					rcp, err := mail.LookupRecipient(look, c, email)
					mu.Lock()
					switch {
					case err == nil:
						found[email] = rcp
					case errors.Is(err, mail.ErrUnreachable):
						unreachable[email] = true
					case failed == nil:
						failed = err
						cancel()
					}
					mu.Unlock()
				}
			})
		}
		for _, email := range emails {
			select {
			case next <- email:
			case <-look.Done():
			}
		}
		close(next)
		wg.Wait()
		if bug != nil {
			panic(bug)
		}
		if failed != nil {
			return failed
		}
		return ctx.Err()
	})
	return found, unreachable, err
}

// emailed are the addresses i's emails go to, in lower case, each once.
func (i *InviteWrite) emailed() []string {
	var out []string
	for _, g := range i.Groups {
		for _, email := range g.To {
			if email = strings.ToLower(email); !slices.Contains(out, email) {
				out = append(out, email)
			}
		}
	}
	return out
}

// leaveOut takes the guests of unreachable (by lower-case address) out of i's
// emails, and the emails left without a guest out of i. It returns those
// guests, each once.
func (i *InviteWrite) leaveOut(unreachable map[string]bool) (skipped []string) {
	var groups []InviteGroup
	for _, g := range i.Groups {
		var to []string
		for _, email := range g.To {
			switch {
			case !unreachable[strings.ToLower(email)]:
				to = append(to, email)
			case !slices.Contains(skipped, email):
				skipped = append(skipped, email)
			}
		}
		if g.To = to; len(to) > 0 {
			groups = append(groups, g)
		}
	}
	i.Groups = groups
	return skipped
}

// planUntold plans t's write alone, as nobody is left to tell of it.
func (l *Local) planUntold(ctx context.Context, t telling) (planned, error) {
	told := t.plan.Invite
	return l.planWith(ctx, t.w, t.uid, t.state.group, true, true, t.book.canon(), func(g Group, d Defaults) (WritePlan, error) {
		if told.Delete {
			return PlanDelete(g)
		}
		return PlanTold(g, told.Body, told.defaults(d))
	})
}

// sameTelling reports whether the plan now tells the guests want tells, the
// same thing. What the emails hold beside may differ: the guests' answers
// arrive at any time. A guest added in now whose canonical address was not
// asked is another plan.
func sameTelling(want, now WritePlan) bool {
	if len(now.Unresolved) > 0 || (want.Invite == nil) != (now.Invite == nil) {
		return false
	}
	return want.Invite == nil || slices.EqualFunc(want.Invite.Groups, now.Invite.Groups, func(a, b InviteGroup) bool {
		sameDate := a.RecurrenceID == b.RecurrenceID || a.RecurrenceID != nil && b.RecurrenceID != nil && *a.RecurrenceID == *b.RecurrenceID
		return a.Kind == b.Kind && sameDate && slices.Equal(a.To, b.To) && slices.Equal(a.Changed, b.Changed)
	})
}

// tooManyGuests is RefuseTooManyGuests when p adds guests to a meeting that
// then has more than limit, whoever emails them, when one of its emails has
// more, or when its emails alone pass a day's recipients, which no wait would
// mend. A save that adds nobody may keep a meeting over the limit: it may be
// bringing it under.
func tooManyGuests(p WritePlan, limit int) error {
	guests, recipients := 0, 0
	if len(p.Added) > 0 {
		guests = p.Guests
	}
	if p.Invite != nil {
		for _, g := range p.Invite.Groups {
			guests = max(guests, len(g.To))
			recipients += len(g.To)
		}
	}
	switch {
	case guests > limit:
		return inviteRefusal(RefuseTooManyGuests, "the meeting has more than "+strconv.Itoa(limit)+" guests, the most this Proton account may invite", "remove guests")
	case recipients > maxInviteRecipients:
		return inviteRefusal(RefuseTooManyGuests, fmt.Sprintf("the change would email more than %d guests, the most pcb emails in a day", maxInviteRecipients), "make the change in the Proton web app")
	}
	return nil
}

// guestsLost is RefuseGuestUnreachable for the added guests lost, whom Proton
// cannot send to: a calendar app cannot ask whether to go on without them. It
// names them all; nil when there are none.
func guestsLost(lost []string) error {
	if len(lost) == 0 {
		return nil
	}
	return writeFail(exitcode.Usage, &WriteRefusal{Code: RefuseGuestUnreachable, Status: http.StatusForbidden,
		Reason: "Proton cannot send to " + strings.Join(lost, ", ") + ": correct the address or remove the guest", LogReason: reasonLostGuest},
		"correct the address or remove the guest")
}

// inviteRefused is the refusal of t, planned under the calendar's lock: a
// meeting moved from another calendar, a calendar whose address cannot send,
// or the rate.
func (l *Local) inviteRefused(ctx context.Context, t telling) error {
	if t.plan.Created {
		switch held, err := l.heldElsewhere(ctx, t.w.calID, t.uid); {
		case err != nil:
			return err
		case held:
			return inviteRefusal(RefuseInvitesMove, "another calendar of the account holds this meeting, and one with guests cannot be moved", "leave the meeting in its calendar")
		}
	}
	var from gpa.Address
	if err := l.withKeys(t.w, func(a *calendar.Access, _ GroupKeys) error { from = l.addressOf(a); return nil }); err != nil {
		return err
	}
	if from.Status != gpa.AddressStatusEnabled {
		return inviteRefusal(RefuseInvitesAddress, "the calendar's address is not active, so Proton sends nothing from it", "enable the address in the Proton account's settings")
	}
	return l.inviteRate(t.plan.Invite)
}

// inviteRate is RefuseTooManyInvitations when the account may not send i's
// emails yet; i is nil when there are none.
func (l *Local) inviteRate(i *InviteWrite) error {
	if i == nil {
		return nil
	}
	log, err := l.invites.Load()
	if err != nil {
		return storeError(err, l.keyFile())
	}
	recipients := 0
	for _, g := range i.Groups {
		recipients += len(g.To)
	}
	if wait := inviteWait(log.Sent, l.o.Now(), len(i.Groups), recipients); wait > 0 {
		return answerFailed(&WriteRefusal{Code: RefuseTooManyInvitations, Status: http.StatusTooManyRequests, RetryAfter: wait,
			Reason: "too many invitation emails within the hour or the day"}, "retry in "+wait.Round(time.Second).String())
	}
	return nil
}

// heldElsewhere reports whether a calendar of the account other than calID
// holds the event uid.
func (l *Local) heldElsewhere(ctx context.Context, calID, uid string) (held bool, err error) {
	err = l.onWriter(func(db *cache.Cache, _ *served) error {
		cals, err := db.Calendars(ctx)
		if err != nil {
			return l.cacheFail(err)
		}
		for _, c := range cals {
			if c.ID == calID || held {
				continue
			}
			err := db.Snapshot(ctx, c.ID, func(v cache.View) (err error) {
				_, held, err = v.Group(uid)
				return err
			})
			if err != nil {
				return l.cacheFail(err)
			}
		}
		return nil
	})
	return held, err
}

// inviteWait is how long until emails more emails, to recipients guests in
// all, are allowed after those of sent; 0 when they are now.
func inviteWait(sent []store.SentCount, now time.Time, emails, recipients int) time.Duration {
	sent = slices.SortedFunc(slices.Values(sent), func(a, b store.SentCount) int { return a.At.Compare(b.At) })
	// until is the wait for the oldest of the window to leave it, as many as
	// it takes for more to fit in limit.
	until := func(window time.Duration, limit, more int, size func(store.SentCount) int) (wait time.Duration) {
		for _, c := range sent {
			if now.Before(c.At.Add(window)) {
				more += size(c)
			}
		}
		for _, c := range sent {
			if left := c.At.Add(window).Sub(now); left > 0 && more > limit {
				more -= size(c)
				wait = left
			}
		}
		return wait
	}
	return max(until(inviteEmailWindow, maxInviteEmails, emails, func(store.SentCount) int { return 1 }),
		until(inviteDay, maxInviteRecipients, recipients, func(c store.SentCount) int { return c.Recipients }))
}

// inviteRefusal is a refusal the same save would get again.
func inviteRefusal(code, reason, hint string) error {
	return writeFail(exitcode.Usage, &WriteRefusal{Code: code, Status: http.StatusForbidden, Reason: reason}, hint)
}

// invitationInFlight refuses a save while the meeting's last one is unsettled, or
// while the account sends another email. The client may come back once the first can
// be asked for again: it is tried at once otherwise (askInvite).
func invitationInFlight() error {
	const wait = askInviteAgain
	return answerFailed(&WriteRefusal{Code: RefuseInvitationInFlight, Status: http.StatusServiceUnavailable, RetryAfter: wait,
		Reason: "an earlier email to guests or organizers is not finished yet"}, "retry in "+wait.Round(time.Second).String())
}
