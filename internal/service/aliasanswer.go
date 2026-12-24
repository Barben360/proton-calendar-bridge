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
// and the SEQUENCE its reply names, when a is given as the alias of the
// event's record: the record's, as a's rows may have another. Any other
// answer stays as it is: without a record, or from one of the account's own
// addresses, which the organizer invited too. That one is a direct
// invitation's, whatever the record and the aliases switch say.
//
// Its refusals (*WriteRefusal) come before anything is written:
// RefuseAliasesOff; RefuseAliasNoReply without a reverse alias, or with one
// that is the organizer or the sender (the reply would show them the
// mailbox); RefuseInvitation when pcb has no key for the mailbox's address.
// It takes the keys' lock: not to be called in withKeys.
func (l *Local) routeAnswer(uid string, a *AnswerWrite) error {
	rec, ok := l.aliasFor(uid)
	if !ok || !strings.EqualFold(a.From, rec.Alias) {
		return nil
	}
	to := rec.ReverseAlias
	shown := func(email string) bool { return strings.EqualFold(to, email) }
	switch {
	case !l.aliasesOn():
		return refused(RefuseAliasesOff, reasonAliasesOff)
	case to == "", slices.ContainsFunc([]string{rec.Organizer, rec.Sender, a.Organizer}, shown):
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
// record may be gone (the answer began with it), or say that the person
// deleted the event, and is then kept up to date no more: the row's is the
// best known.
func (l *Local) numberReply(uid string, a *AnswerWrite) {
	rec, ok := l.aliasFor(uid)
	if !ok || rec.Series == nil || rec.Deleted {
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
// from, before it leaves. An answer as the alias of the event's record leaves
// through the reverse alias only: an intent written before pcb knew that route
// is errDirectReply. Through it, a message that holds one of the account's
// addresses is errLeaksAccount, and from loses its display name, the person's.
// A direct reply is left as it is: it comes from the address it names.
func (l *Local) aliasReply(in store.AnswerIntent, msg mail.Message, from *gpa.Address, addrs []gpa.Address) error {
	if !in.Aliased() {
		if rec, ok := l.aliasFor(in.UID); ok && strings.EqualFold(in.From, rec.Alias) {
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
	if leaksAccount(in, msg, addrs) {
		return errLeaksAccount
	}
	from.DisplayName = ""
	return nil
}

// leaksAccount reports whether m, the email of in, holds one of addrs
// anywhere, whatever its case or what it is glued to, but in the values every
// reply repeats (withoutEchoes). It searches m as written and then
// percent-decoded (links), again while that changes something. In doubt it
// says yes: an answer refused is better than an address shown.
func leaksAccount(in store.AnswerIntent, m mail.Message, addrs []gpa.Address) bool {
	text := strings.ToLower(withoutEchoes(in, m, addrs))
	for range maxDecodings {
		// "%1eve%40…" holds eve@… only while %1e is not decoded.
		for _, form := range []string{text, strings.ReplaceAll(text, "%40", "@")} {
			if slices.ContainsFunc(addrs, func(a gpa.Address) bool { return a.Email != "" && strings.Contains(form, strings.ToLower(a.Email)) }) {
				return true
			}
		}
		plain := strings.ToLower(percentEncoded.ReplaceAllStringFunc(text, func(e string) string {
			b, _ := hex.DecodeString(e[1:]) // two hexadecimal digits, as matched
			return string(b)
		}))
		if plain == text {
			return false
		}
		text = plain
	}
	return true // nobody encodes a link so many times: not known
}

// maxDecodings bounds the encodings within encodings leaksAccount undoes.
const maxDecodings = 10

var percentEncoded = regexp.MustCompile(`%[0-9a-f]{2}`) // in lower case

// withoutEchoes is m's subject, text and calendar file (unfolded) without the
// three values every reply repeats, which may hold an address of the account
// though they are not one: the UID, the organizer's address and the alias,
// each where pcb writes it and whole, the rest of its line kept. The name (CN)
// and the EMAIL on an address's line go too when they are that address and
// nothing more, as some apps write them. An organizer or an alias that is one
// of addrs, or no plain address, stays.
func withoutEchoes(in store.AnswerIntent, m mail.Message, addrs []gpa.Address) string {
	echoes := map[string]string{"UID": in.UID}
	for name, email := range map[string]string{"ORGANIZER": in.To, "ATTENDEE": in.From} {
		if plainAddress.MatchString(email) && !slices.ContainsFunc(addrs, func(a gpa.Address) bool { return strings.EqualFold(a.Email, email) }) {
			echoes[name] = email
		}
	}
	body := m.Body
	if alias := echoes["ATTENDEE"]; alias != "" {
		body = strings.TrimPrefix(body, alias+" has ")
	}
	lines := strings.Split(strings.NewReplacer("\r\n ", "", "\r\n\t", "").Replace(string(m.ICS)), "\r\n")
	for i, line := range lines {
		name := line[:max(0, strings.IndexAny(line, ":;"))]
		v := echoes[strings.ToUpper(name)]
		if v == "" || !strings.HasSuffix(line, ":"+v) { // the value, or what follows its "mailto:"
			continue
		}
		if !strings.EqualFold(name, "UID") {
			for _, param := range []string{"CN", "EMAIL"} {
				own := regexp.MustCompile(`(?i)(;` + param + `=)(?:"` + regexp.QuoteMeta(v) + `"|` + regexp.QuoteMeta(v) + `)([;:])`)
				line = own.ReplaceAllString(line, "$1$2")
			}
		}
		lines[i] = strings.TrimSuffix(line, ":"+v)
	}
	// The line break after each value cut keeps what is around it apart.
	return strings.Join(append([]string{m.Subject, body}, lines...), "\n")
}

// plainAddress is an address in its most common characters alone. With any
// other (a quote, a comment, a full stop at an end, an invisible character),
// it could be one of the account's in another spelling.
var plainAddress = regexp.MustCompile(`^[A-Za-z0-9_+-]([A-Za-z0-9._+-]*[A-Za-z0-9_+-])?@[A-Za-z0-9-]([A-Za-z0-9.-]*[A-Za-z0-9-])?$`)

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
		ops, err := aliasStatusOps(g, writes, writeDefaults(ctx, a, l.o.Now(), own, false, false))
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
