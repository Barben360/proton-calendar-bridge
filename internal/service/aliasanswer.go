package service

// What is different in the answer to an invitation received on an alias
// (design 2026-12-16-alias-invitations §6): its email goes from the mailbox's
// address to the reverse alias, which hands it to the organizer as the
// alias's, and its status is recorded by writing the event's rows again.
// Everything else is answers.go's.

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	gpa "github.com/ProtonMail/go-proton-api"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

const (
	reasonAliasesOff   = "this alias's invitations are no longer kept up to date: turn them on again to answer"
	reasonAliasNoReply = "this invitation can only be answered from its email"
)

// Why a reply is never sent (sendReply), in the words of describeCause.
var (
	errLeaksAccount = errors.New("the reply holds an address of the account")
	errDirectReply  = errors.New("a direct reply to an invitation received on an alias")
)

// routeAnswer gives a, the answer to the event uid, the route of its email
// and the SEQUENCE its reply names, when pcb has a record of the event: the
// record's, as a's rows may have another. Without a record a stays as it is.
//
// Its refusals (*WriteRefusal) come before anything is written:
// RefuseAliasesOff; RefuseAliasNoReply without a reverse alias, with one that
// is the organizer or the sender (the reply would show them the mailbox), or
// for an answer that is not the alias's; RefuseInvitation when pcb has no key
// for the mailbox's address. It takes the keys' lock: not to be called in
// withKeys.
func (l *Local) routeAnswer(uid string, a *AnswerWrite) error {
	rec, ok := l.aliasFor(uid)
	if !ok {
		return nil
	}
	to := rec.ReverseAlias
	shown := func(email string) bool { return strings.EqualFold(to, email) }
	switch {
	case !l.aliasesOn():
		return refused(RefuseAliasesOff, reasonAliasesOff)
	case to == "", slices.ContainsFunc([]string{rec.Organizer, rec.Sender, a.Organizer}, shown), !strings.EqualFold(a.From, rec.Alias):
		return refused(RefuseAliasNoReply, reasonAliasNoReply)
	}
	_, ks := l.r.acquire()
	defer l.r.release(ks)
	if ks == nil {
		return errKeysDropped()
	}
	i := slices.IndexFunc(ks.u.Addresses, func(x gpa.Address) bool { return x.ID == rec.MailboxID })
	if i < 0 {
		return refused(RefuseInvitation, reasonKeyless)
	}
	if _, _, ok := ks.sender(ks.u.Addresses[i].Email); !ok {
		return refused(RefuseInvitation, reasonKeyless)
	}
	a.MailFrom, a.MailTo = ks.u.Addresses[i].Email, to
	l.numberReply(uid, a)
	return nil
}

// numberReply makes the SEQUENCE of a's reply the one of the organizer's last
// email, as the record of the event uid keeps it; a.Sequence stays the row's,
// which a later read of the row is compared with. The row's own number may be
// one pcb raised, and counts only when the row has other times than the
// record: those of an update whose write pcb could not confirm yet, whose
// number the record lacks. The higher one is then the answered version's. The
// record may be gone (the answer began with it): the row's is then the best
// known.
func (l *Local) numberReply(uid string, a *AnswerWrite) {
	rec, ok := l.aliasFor(uid)
	if !ok || rec.Series == nil {
		return
	}
	seq := rec.Series.Sequence
	if ical.SharedSignedDigest(a.Event) != rec.Digest {
		seq = max(seq, a.Sequence)
	}
	a.Event = a.Event.Clone()
	setSequence(&a.Event, seq)
}

// recipient is the address a's email goes to.
func (a AnswerWrite) recipient() string { return cmp.Or(a.MailTo, a.Organizer) }

// statuses is what a writes on the event's rows.
func (a AnswerWrite) statuses() []rowStatus {
	out := []rowStatus{{eventID: a.MasterID, attendeeID: a.AttendeeID, status: a.Answer.Status()}}
	for _, x := range a.Exceptions {
		out = append(out, rowStatus{eventID: x.EventID, attendeeID: x.AttendeeID, status: events.StatusNeedsAction})
	}
	return out
}

// aliasReply is the last check of in's email msg, from the account's address
// from, before it leaves. An event with a record is answered through its
// alias only: an intent written before pcb knew that route is
// errDirectReply. Through it, a message that holds one of the account's
// addresses is errLeaksAccount, and from loses its display name, the person's.
// A direct reply is left as it is: it comes from the address it names.
func (l *Local) aliasReply(in store.AnswerIntent, msg mail.Message, from *gpa.Address, addrs []gpa.Address) error {
	if !in.Aliased() {
		if _, ok := l.aliasFor(in.UID); ok {
			return errDirectReply
		}
		return nil
	}
	st, err := store.LoadState(l.o.Dirs.State)
	if err != nil {
		return stateError(err)
	}
	if strings.Contains(st.Address, "@") { // what the person logs in with
		addrs = append(slices.Clone(addrs), gpa.Address{Email: st.Address})
	}
	if leaksAccount(msg, addrs) {
		return errLeaksAccount
	}
	from.DisplayName = ""
	return nil
}

// leaksAccount reports whether m's subject, text or calendar file holds one
// of addrs, whatever its case. It reads them as written (the calendar file
// unfolded) and then with their escapes undone, again while that changes
// something: an escape may hide the address, or stand before it as a letter
// would ("\nme@…", "%3Ame@…"). In doubt it says yes: an answer refused is
// better than an address shown.
func leaksAccount(m mail.Message, addrs []gpa.Address) bool {
	ics := strings.NewReplacer("\r\n ", "", "\r\n\t", "").Replace(string(m.ICS))
	text := strings.ToLower(m.Subject + "\n" + m.Body + "\n" + ics)
	for range maxUnescapes {
		if slices.ContainsFunc(addrs, func(a gpa.Address) bool { return holdsAddress(text, strings.ToLower(a.Email)) }) {
			return true
		}
		plain := strings.ToLower(escapes.ReplaceAllStringFunc(text, unescape))
		if plain == text {
			return false
		}
		text = plain
	}
	return true // nobody writes so many escapes in one another: not known
}

// maxUnescapes bounds the escapes within escapes leaksAccount undoes.
const maxUnescapes = 10

// escapes are, in lower case, what may stand for another character in a
// reply: percent-encoding (links), the escapes of iCalendar texts (RFC 5545
// §3.3.11) and those of its parameters (RFC 6868).
var escapes = regexp.MustCompile(`%[0-9a-f]{2}|\\[\\,;n]|\^[\^n']`)

// unescape is the character that e, a match of escapes, stands for.
func unescape(e string) string {
	switch {
	case e[0] == '%':
		b, _ := hex.DecodeString(e[1:]) // two hexadecimal digits, as matched
		return string(b)
	case e[1] == 'n':
		return "\n"
	case e == "^'":
		return `"`
	}
	return e[1:]
}

var (
	// addressGoesOn is the end of a text after which an address is the end of
	// a longer one (jean-marc@…, jean.marc@…).
	addressGoesOn = regexp.MustCompile(`[a-z0-9][._-]?$`)
	// domainGoesOn is the start of a text before which a domain is the start
	// of a longer one (….com.example, ….community), unlike a full stop.
	domainGoesOn = regexp.MustCompile(`^(?:[a-z0-9]|\.[a-z0-9]|-[a-z0-9-]*\.[a-z0-9])`)
)

// holdsAddress reports whether text holds the address email, both in lower
// case, and not only as a part of another address. Only what clearly is
// another address counts as one.
func holdsAddress(text, email string) bool {
	if email == "" {
		return false
	}
	for from := 0; ; {
		i := strings.Index(text[from:], email)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(email)
		if !addressGoesOn.MatchString(text[max(0, start-2):start]) && !domainGoesOn.MatchString(text[end:]) {
			return true
		}
		from = start + 1
	}
}

// aliasStatusOps plans writes on g, an alias's event: each row they name sent
// again as stored, its SEQUENCE included, with only those attendees' statuses
// changed. Proton refuses to change them alone, as it does not know the
// account among the guests.
func aliasStatusOps(g Group, writes []rowStatus, d Defaults) ([]events.Op, error) {
	rows, _, err := checkGroup(g, d.Own)
	if err != nil {
		return nil, err
	}
	pl := &aliasPlanner{planner: planner{d: d}}
	var ops []events.Op
	for _, r := range rows {
		list, _, err := r.rowFields()
		if err != nil {
			return nil, err
		}
		guests, err := r.attendees() // list, with the IDs
		if err != nil {
			return nil, err
		}
		changed := false
		for _, x := range writes {
			if x.eventID != r.ID {
				continue
			}
			i := slices.IndexFunc(guests, func(a rowAttendee) bool { return a.ID == x.attendeeID })
			if i < 0 {
				return nil, errors.New("recording an answer: the row lacks the attendee")
			}
			list[i].Status, changed = x.status, true
		}
		if !changed {
			continue
		}
		op, _, err := pl.updateRow(r, r.parts, r.stored.Clone(), list)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// planStatuses is aliasStatusOps on g, the rows of the event uid as just read
// from Proton. The calendar's lock is held.
func (l *Local) planStatuses(ctx context.Context, w *write, uid string, g cache.Group, writes []rowStatus) (planned, error) {
	if err := l.trustedRows(ctx, w, g); err != nil {
		return planned{}, err
	}
	own := l.ownFor(uid) // before l.plan: it takes the keys' lock itself
	return l.plan(w, g, func(g Group, a *calendar.Access) (WritePlan, error) {
		ops, err := aliasStatusOps(g, writes, writeDefaults(ctx, a, l.o.Now(), own, false))
		return WritePlan{Ops: ops}, err
	})
}

// syncStatuses writes the statuses writes on the rows g of an alias's event,
// in one call, and returns those Proton acknowledged.
func (l *Local) syncStatuses(ctx context.Context, w *write, uid string, g cache.Group, writes []rowStatus) (acked []rowStatus, err error) {
	if len(writes) == 0 {
		return nil, nil
	}
	p, err := l.planStatuses(ctx, w, uid, g, writes)
	if err != nil {
		return nil, err
	}
	res, syncErr, err := l.sendOnce(ctx, w, p)
	if err = cmp.Or(syncErr, err); err != nil {
		l.noteVerification(err)
		return nil, err
	}
	for i, r := range res {
		if r.Err != nil {
			err = cmp.Or(err, r.Err)
			continue
		}
		for _, x := range writes {
			if x.eventID == p.Ops[i].Update.ID {
				acked = append(acked, x)
			}
		}
	}
	return acked, err
}

// tokenOf is the token of the attendee id on row, "" when it has none.
func tokenOf(row cache.StoredRow, id string) string {
	var f struct{ Attendees []rowAttendee }
	if json.Unmarshal(row.Raw, &f) != nil {
		return ""
	}
	if i := slices.IndexFunc(f.Attendees, func(a rowAttendee) bool { return a.ID == id }); i >= 0 {
		return f.Attendees[i].Token
	}
	return ""
}

// answeredAlias notes in the record of in's event, if it has one, when the
// person gave in: an organizer's email written before that never changes the
// answer. It may be repeated, and never moves the time back. The calendar's
// lock is held.
func (l *Local) answeredAlias(ctx context.Context, in store.AnswerIntent) error {
	if !in.Aliased() {
		return nil
	}
	return l.updateAliases(ctx, func(log *store.AliasLog) {
		i := slices.IndexFunc(log.Events, func(ev store.AliasEvent) bool { return ev.UID == in.UID })
		if i >= 0 && in.Created.After(log.Events[i].AnsweredAt) {
			log.Events[i].AnsweredAt = in.Created
		}
	})
}

// lastAnswer brings ev, read before its calendar's lock was held, up to the
// answer recorded since: the one change of a record that the reading of the
// emails does not make.
func (l *Local) lastAnswer(ev *store.AliasEvent) {
	if now, ok := l.aliasFor(ev.UID); ok && now.AnsweredAt.After(ev.AnsweredAt) {
		ev.AnsweredAt = now.AnsweredAt
	}
}
