package service

// The planning of an answer to an invitation (design §6.3): planner.answer
// reads it from a CalDAV PUT, answerWriteFor builds it from the stored
// rows. Like the rest of the planner (writeplan.go), it does no I/O.

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

// The refusals of an answer (design §6.3).
const (
	reasonAnswerValue = "an invitation can only be accepted, declined or answered maybe"
	reasonNoAccount   = "pcb cannot find the account among this invitation's attendees"
	reasonKeyless     = "pcb cannot send from the invited address: its key is not unlocked"
	reasonTwoAnswers  = "the account's addresses on this invitation have different answers: answer with one of them"
	reasonNoOrganizer = "pcb cannot find this invitation's organizer"
	reasonCancelled   = "the organizer cancelled this event: it cannot be answered"
	reasonNotInvited  = "only an invitation from someone else can be answered"
	reasonOccurrence  = "answering one occurrence is not supported yet: answer the whole series"
	// reasonNotInvitation refuses an agent's answer to an event that is no
	// invitation (answerFrom).
	reasonNotInvitation = "the event is not an invitation"
)

// AnswerWrite is the account's answer to an invitation (design §6.3), as
// the stored rows give it (answerWriteFor): what the answer's steps need
// (upgrade, REPLY, attendees PUT, the exception rows' reset) and what the
// intent record keeps to tell, later, whether the answer still holds.
type AnswerWrite struct {
	MasterID, AttendeeID string // the row, and the account's attendee on it
	From, Organizer      string // the invited address of the account; ORGANIZER
	// MailFrom and MailTo are the addresses the email goes from and to when
	// the invitation came through an alias, which From then is: the mailbox's
	// and the reverse alias (routeAnswer). Both empty for a direct one.
	MailFrom, MailTo string
	Answer           mail.Answer
	Previous         int           // the row's status for the account
	NoReply          bool          // the account's ATTENDEE carries SCHEDULE-AGENT=CLIENT
	Upgrade          bool          // the master row carries an AddressKeyPacket
	Exceptions       []AttendeeRef // the exception rows to reset
	Sequence         int
	Title            string
	Event            ical.Component // the stored master, for the REPLY
	Ends             time.Time      // last occurrence's end; zero for no end
	// Seen: the person answered the event as Event and Sequence hold it (a
	// CalDAV PUT, executeAnswer). An event the organizer changed since is
	// then not answered (answerNow).
	Seen bool
	// AlarmsOnChange: the alarms held for the answer are written only when
	// the status changes, as read from Proton (answerNow), never when the
	// account's answer already is this one: an agent's answer, whose alarms
	// are Proton's rule for a new answer (RespondInvitation).
	AlarmsOnChange bool
}

// sameMeeting reports whether a and b answer the same version of the event:
// the same SEQUENCE, and the same times and recurrence by meaning
// (ical.IsSharedSignedChange), since an organizer's app may move an event
// without raising its SEQUENCE. Alarms, colour, text and the attendees do
// not count.
func (a AnswerWrite) sameMeeting(b AnswerWrite) bool {
	return a.Sequence == b.Sequence && !ical.IsSharedSignedChange(a.Event, b.Event)
}

// AttendeeRef is an attendee of one row: the row's ID, the attendee's, and
// the status the row holds for it.
type AttendeeRef struct {
	EventID, AttendeeID string
	Previous            int
}

// answerOf is the answer a PARTSTAT means (any case): accepted, tentative
// or declined; false for any other value.
func answerOf(partstat string) (mail.Answer, bool) {
	for _, a := range []mail.Answer{mail.AnswerAccepted, mail.AnswerTentative, mail.AnswerDeclined} {
		if strings.EqualFold(strings.TrimSpace(partstat), a.PartStat()) {
			return a, true
		}
	}
	return "", false
}

// rowAttendee is one entry of a row's Attendees, as Proton lists it.
type rowAttendee struct {
	ID, Token string
	Status    int
}

// attendees reads the row's Attendees: none when absent or null. Another
// shape than Proton's is a fault, as rowFields'.
func (r *row) attendees() ([]rowAttendee, error) {
	var list []rowAttendee
	if raw := strings.TrimSpace(string(r.meta.Attendees)); raw != "" && raw != "null" {
		if err := json.Unmarshal(r.meta.Attendees, &list); err != nil {
			return nil, errors.New("planning a write: a row's Attendees cannot be read")
		}
	}
	return list, nil
}

// account is the account on one row under one of its addresses (design
// §6.3): that address's ATTENDEE line as stored, and the row's attendee
// whose Token is the line's X-PM-TOKEN.
type account struct {
	email string // the address, as the line spells it
	line  ical.Property
	att   *rowAttendee // nil: no attendee of the row (with an ID) holds the line's token
}

// accountsOn lists the account on r, once per address of mine r invites, in
// the order of the stored ATTENDEE lines: the account may be invited on
// several, each with its own answer. Of two lines of one address the first
// counts, the one the render keeps (ical.ApplyRow).
func accountsOn(r *row, mine func(string) bool) ([]account, error) {
	list, err := r.attendees()
	if err != nil {
		return nil, err
	}
	var out []account
	for _, p := range r.stored.Props() {
		email := calAddress(p.Value)
		if !strings.EqualFold(p.Name, "ATTENDEE") || !mine(email) ||
			slices.ContainsFunc(out, func(a account) bool { return strings.EqualFold(a.email, email) }) {
			continue
		}
		acc := account{email: email, line: p}
		if token, ok := p.Param("X-PM-TOKEN"); ok && token != "" {
			if i := slices.IndexFunc(list, func(a rowAttendee) bool { return a.Token == token && a.ID != "" }); i >= 0 {
				acc.att = &list[i]
			}
		}
		out = append(out, acc)
	}
	return out, nil
}

// accountAs is the account on r under its address email, its att nil when r
// does not invite that address or holds no attendee for it.
func accountAs(r *row, email string) (account, error) {
	list, err := accountsOn(r, func(e string) bool { return strings.EqualFold(e, email) })
	if err != nil || len(list) == 0 {
		return account{}, err
	}
	return list[0], nil
}

// served is the account's PARTSTAT as the render serves it (ical.ApplyRow):
// the row attendee's status, else the stored line's PARTSTAT, else
// NEEDS-ACTION (RFC 5545's default).
func (a account) served() string {
	if a.att != nil {
		if name, ok := ical.Partstat(a.att.Status); ok {
			return name
		}
	}
	return partstatOf(a.line)
}

// partstatOf is an ATTENDEE line's PARTSTAT, upper-cased; NEEDS-ACTION
// when it has none.
func partstatOf(p ical.Property) string {
	if v, ok := p.Param("PARTSTAT"); ok && strings.TrimSpace(v) != "" {
		return strings.ToUpper(strings.TrimSpace(v))
	}
	return "NEEDS-ACTION"
}

// attendeeLine is c's first ATTENDEE line of address email (case-folded,
// mailto: aside).
func attendeeLine(c ical.Component, email string) (ical.Property, bool) {
	for _, p := range c.Props() {
		if strings.EqualFold(p.Name, "ATTENDEE") && strings.EqualFold(calAddress(p.Value), email) {
			return p, true
		}
	}
	return ical.Property{}, false
}

// noReply reports whether an ATTENDEE line asks that the server send
// nothing for it: SCHEDULE-AGENT=CLIENT (RFC 6638 §7.1). Whether
// Thunderbird's "do not send a response" sets it is a live check (design
// §6.3).
func noReply(p ical.Property) bool {
	v, ok := p.Param("SCHEDULE-AGENT")
	return ok && strings.EqualFold(strings.TrimSpace(v), "CLIENT")
}

// mine reports whether email is an address a client may answer as: one of
// the account's (Defaults.Own), or one the principal advertises without its
// key being unlocked (Defaults.Keyless).
func (pl *planner) mine(email string) bool {
	return pl.d.Own(email) || pl.keyless(email)
}

func (pl *planner) keyless(email string) bool {
	return pl.d.Keyless != nil && pl.d.Keyless(email)
}

// answer is the answer in in, with Defaults.Answers (design §6.3), read
// from the client's own ATTENDEE lines (sameButAlarms, which ignores their
// parameters, found the rest unchanged). Every line of the account on the
// body's master counts (accountsOn): the one whose PARTSTAT differs from
// what the render serves (account.served) is the answer, given from that
// line's address. There is none when no line differs. When several do, they
// must give the same answer, and only the first stored one is answered, the
// alias of Defaults.Alias last: one REPLY for one PUT, from that address. The
// other addresses' changed lines get no email and no status: they read back as
// Proton holds them.
//
// Refused (RefuseInvitation): a value other than ACCEPTED, TENTATIVE or
// DECLINED, an address pcb cannot send from (Defaults.Keyless), and two
// different answers. NoReply is the answering line's.
//
// An exception row's line whose PARTSTAT differs both from what its row
// serves and from the same address's new answer on the series is an answer
// to one occurrence: RefuseInvitationOccurrence. That holds when it equals
// the series' old answer, or another address's: nothing would be sent or
// recorded for it, so it is never accepted in silence. One that equals its
// address's new answer on the series is accepted: for the answering address
// the series' answer resets that row; for a second address whose series
// line changed alike, nothing is sent or recorded, as for that series line.
func (pl *planner) answer(master *row, exceptions map[int64]*row, in ical.Incoming) (*AnswerWrite, error) {
	var from account
	var line ical.Property
	var answer mail.Answer
	series := map[string]string{} // the series' new PARTSTAT, by lower-case address
	if master != nil {
		list, err := accountsOn(master, pl.mine)
		if err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(list, func(a account) bool { return strings.EqualFold(a.email, pl.d.Alias) }); i >= 0 {
			list = append(slices.Delete(slices.Clone(list), i, i+1), list[i])
		}
		for _, acc := range list {
			l, ok := attendeeLine(in.Master.Comp, acc.email)
			if !ok || partstatOf(l) == acc.served() {
				continue
			}
			a, ok := answerOf(partstatOf(l))
			switch {
			case !ok:
				return nil, refused(RefuseInvitation, reasonAnswerValue)
			case pl.keyless(acc.email):
				return nil, refused(RefuseInvitation, reasonKeyless)
			case answer == "":
				from, line, answer = acc, l, a
			case answer != a:
				return nil, refused(RefuseInvitation, reasonTwoAnswers)
			}
			series[strings.ToLower(acc.email)] = partstatOf(l)
		}
	}
	for _, rid := range sortedKeys(exceptions) {
		list, err := accountsOn(exceptions[rid], pl.mine)
		if err != nil {
			return nil, err
		}
		for _, acc := range list {
			l, ok := attendeeLine(in.Exceptions[rid].Comp, acc.email)
			if !ok {
				continue
			}
			if ps := partstatOf(l); ps != acc.served() && ps != series[strings.ToLower(acc.email)] {
				return nil, refused(RefuseInvitationOccurrence, reasonOccurrence)
			}
		}
	}
	if answer == "" {
		return nil, nil
	}
	out, err := answerWriteRows(master, exceptions, answer, from.email)
	if err != nil {
		return nil, err
	}
	out.NoReply = noReply(line)
	return &out, nil
}

// occurrenceAnswer reports whether c, a new exception of master in the
// body (no row holds it), is one occurrence's answer: the PARTSTAT of one
// of the account's lines on it differs from that line's on the body's
// master (body), and it is its occurrence otherwise: at its RECURRENCE-ID,
// an occurrence of master's rule, of the same length, and equal to master
// but for its times, its recurrence and what sameButAlarms ignores.
func (pl *planner) occurrenceAnswer(master *row, body, c ical.Component) (bool, error) {
	list, err := accountsOn(master, pl.mine)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(list, func(acc account) bool {
		l, ok := attendeeLine(c, acc.email)
		m, has := attendeeLine(body, acc.email)
		return ok && (!has || partstatOf(m) != partstatOf(l))
	}) || !atItsOccurrence(master.stored, c) {
		return false, nil
	}
	// c with the master's times and recurrence (as sameButAlarms reads the
	// stored master, normalised) in place of its own.
	stored, ok := ical.Normalised(master.stored)
	if !ok {
		stored = master.stored
	}
	as := ical.Component{Name: c.Name}
	for _, it := range c.Items {
		if it.Comp == nil && seriesTiming[strings.ToUpper(it.Prop.Name)] {
			continue
		}
		as.Items = append(as.Items, it)
	}
	for _, p := range stored.Props() {
		if seriesTiming[strings.ToUpper(p.Name)] {
			as.Items = append(as.Items, ical.Item{Prop: p})
		}
	}
	return sameButAlarms(master, as)
}

// atItsOccurrence reports whether c, an exception of master, stands where
// the occurrence it replaces would: it starts at its RECURRENCE-ID, and
// master's rule has an occurrence then, of c's length. The earlier
// occurrences still running then (an event longer than its interval) are
// expanded with it, hence the series' cap. Times that do not expand are
// not.
func atItsOccurrence(master, c ical.Component) bool {
	occ, _, err := ical.Expand(ical.Component{}, []ical.Component{c}, beginning, farFuture, time.UTC, 1)
	if err != nil || len(occ) != 1 || occ[0].RecurrenceID == nil || !occ[0].Start.Equal(*occ[0].RecurrenceID) {
		return false
	}
	o := occ[0]
	rule, _, err := ical.Expand(master, nil, o.Start, o.Start.Add(time.Second), time.UTC, MaxSeriesOccurrences)
	return err == nil && slices.ContainsFunc(rule, func(m ical.Occurrence) bool { return m.Start.Equal(o.Start) && m.End.Equal(o.End) })
}

// seriesTiming are the lines that place an event or an occurrence in
// time.
var seriesTiming = map[string]bool{
	"DTSTART": true, "DTEND": true, "DURATION": true, "RRULE": true, "EXDATE": true, "RDATE": true, "EXRULE": true, "RECURRENCE-ID": true,
}

// beginning bounds the expansions of an answer from below: every
// occurrence ends after it.
var beginning = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)

// answerWriteFor builds the AnswerWrite of answer, given from the invited
// address from, from g, someone else's invitation, opened (OpenGroup): the
// one builder, for a CalDAV PUT (planner.answer), the rows read again (the
// background steps, from the intent's From) and an agent's answer. The
// caller names from, since the account may be invited on several addresses;
// it must be one of own's. g goes through checkGroup first. An event that is not an
// invitation, or whose master row is gone (a series of exception rows
// alone: answering one occurrence is not supported), is refused;
// answerWriteRows' refusals follow.
func answerWriteFor(g Group, answer mail.Answer, from string, own func(string) bool) (AnswerWrite, error) {
	if own == nil {
		return AnswerWrite{}, errors.New("answering: the account's addresses are unknown")
	}
	rows, inv, err := checkGroup(g, own)
	if err != nil {
		return AnswerWrite{}, err
	}
	if !inv {
		return AnswerWrite{}, refused(RefuseUnsupportedChange, reasonNotInvited)
	}
	if !own(from) {
		return AnswerWrite{}, refused(RefuseInvitation, reasonNoAccount)
	}
	master, exceptions := splitRows(rows)
	return answerWriteRows(master, exceptions, answer, from)
}

// answerWriteRows is answerWriteFor on rows checkGroup read. The account
// is found on the master row under its address from (accountAs): without
// its line and attendee, RefuseInvitation (reasonNoAccount); without an
// ORGANIZER to reply to, or cancelled by its organizer (STATUS:CANCELLED on
// the master: Proton's web app offers no answer there, and a REPLY would
// only add mail; live, E21 16.4), RefuseInvitation too. Exceptions lists each
// exception row that address's attendee is on, in recurrence order. NoReply is left false: it is the
// client's to ask.
func answerWriteRows(master *row, exceptions map[int64]*row, answer mail.Answer, from string) (AnswerWrite, error) {
	if answer.PartStat() == "" {
		return AnswerWrite{}, errors.New("answering: an unknown answer")
	}
	if master == nil {
		return AnswerWrite{}, refused(RefuseInvitationOccurrence, reasonOccurrence)
	}
	if st, ok := master.stored.Get("STATUS"); ok && strings.EqualFold(st.Value, "CANCELLED") {
		return AnswerWrite{}, refused(RefuseInvitation, reasonCancelled)
	}
	acc, err := accountAs(master, from)
	if err != nil {
		return AnswerWrite{}, err
	}
	if acc.att == nil {
		return AnswerWrite{}, refused(RefuseInvitation, reasonNoAccount)
	}
	organizer, _ := master.stored.Get("ORGANIZER")
	to := calAddress(organizer.Value)
	if to == "" {
		return AnswerWrite{}, refused(RefuseInvitation, reasonNoOrganizer)
	}
	seq, _ := sequence(master.stored)
	title := ""
	if p, ok := master.stored.Get("SUMMARY"); ok {
		title = ical.UnescapeText(p.Value)
	}
	out := AnswerWrite{
		MasterID: master.ID, AttendeeID: acc.att.ID, From: acc.email, Organizer: to,
		Answer: answer, Previous: acc.att.Status, Upgrade: addressKeyPacket(master.meta.AddressKeyPacket),
		Sequence: seq, Title: title, Event: master.stored.Clone(), Ends: answerEnds(master, exceptions, time.UTC),
	}
	for _, rid := range sortedKeys(exceptions) {
		x := exceptions[rid]
		xa, err := accountAs(x, from)
		if err != nil {
			return AnswerWrite{}, err
		}
		if xa.att != nil {
			out.Exceptions = append(out.Exceptions, AttendeeRef{EventID: x.ID, AttendeeID: xa.att.ID, Previous: xa.att.Status})
		}
	}
	return out, nil
}

// answerEnds is the end of the event's last occurrence, its exception rows
// included (alerts end with the event, design §6.4); zero for a rule
// without end (its expansion passes MaxSeriesOccurrences), and for an end
// pcb cannot tell (a rule it does not expand, more than
// MaxSeriesOccurrences occurrences). All-day and floating times are read in
// loc.
func answerEnds(master *row, exceptions map[int64]*row, loc *time.Location) time.Time {
	overrides := make([]ical.Component, 0, len(exceptions))
	for _, rid := range sortedKeys(exceptions) {
		overrides = append(overrides, exceptions[rid].stored)
	}
	return lastEnd(master.stored, overrides, loc)
}

// lastEnd is answerEnds on VEVENTs: a series, or a single event, and its
// changed dates; a zero master stands for changed dates alone.
func lastEnd(master ical.Component, overrides []ical.Component, loc *time.Location) time.Time {
	occ, truncated, err := ical.Expand(master, overrides, beginning, farFuture, loc, MaxSeriesOccurrences)
	if err != nil || truncated {
		return time.Time{}
	}
	var last time.Time
	for _, o := range occ {
		if o.End.After(last) {
			last = o.End
		}
		if o.Start.After(last) {
			last = o.Start
		}
	}
	return last
}

// answerFrom is the address an agent's answer to g, opened (OpenGroup),
// leaves from (design §6.5): of the account's addresses the master row
// invites, in the order of its ATTENDEE lines (accountsOn), the first that
// holds an attendee of the row and that pcb can send from (own, and not
// keyless). An agent names no address, so the invited one answers, an alias
// included, never the primary by default; of two invited addresses, the
// first line's.
//
// Refused: an event that is not an invitation (RefuseInvitation), a series
// without its master row (RefuseInvitationOccurrence), an invitation whose
// addresses of the account are all keyless (RefuseInvitation, as a CalDAV
// answer from one is), or that invites none of them.
func answerFrom(g Group, own, keyless func(string) bool) (string, error) {
	rows, inv, err := checkGroup(g, own)
	switch {
	case err != nil:
		return "", err
	case !inv:
		return "", refused(RefuseInvitation, reasonNotInvitation)
	}
	master, _ := splitRows(rows)
	if master == nil {
		return "", refused(RefuseInvitationOccurrence, reasonOccurrence)
	}
	list, err := accountsOn(master, func(email string) bool { return own(email) || keyless(email) })
	if err != nil {
		return "", err
	}
	for _, acc := range list {
		if acc.att != nil && own(acc.email) && !keyless(acc.email) {
			return acc.email, nil
		}
	}
	if slices.ContainsFunc(list, func(acc account) bool { return keyless(acc.email) }) {
		return "", refused(RefuseInvitation, reasonKeyless)
	}
	return "", refused(RefuseInvitation, reasonNoAccount)
}
