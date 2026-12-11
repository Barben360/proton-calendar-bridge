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
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

// The refusals of an answer (design §6.3).
const (
	reasonAnswerValue = "an invitation can only be accepted, declined or answered maybe"
	reasonNoAccount   = "pcb cannot find the account among this invitation's attendees"
	reasonNoOrganizer = "pcb cannot find this invitation's organizer"
	reasonOccurrence  = "answering one occurrence is not supported yet: answer the whole series"
)

// AnswerWrite is the account's answer to an invitation (design §6.3), as
// the stored rows give it (answerWriteFor): what the answer's steps need
// (upgrade, REPLY, attendees PUT, the exception rows' reset) and what the
// intent record keeps to tell, later, whether the answer still holds.
type AnswerWrite struct {
	MasterID, AttendeeID string // the row, and the account's attendee on it
	From, Organizer      string // the invited address of the account; ORGANIZER
	Answer               mail.Answer
	Previous             int           // the row's status for the account
	NoReply              bool          // the account's ATTENDEE carries SCHEDULE-AGENT=CLIENT
	Upgrade              bool          // the master row carries an AddressKeyPacket
	Exceptions           []AttendeeRef // {EventID, AttendeeID}: exception rows to reset
	Sequence             int
	Title                string
	Event                ical.Component // the stored master, for the REPLY
	Ends                 time.Time      // last occurrence's end; zero for no end
}

// AttendeeRef is an attendee of one row: the row's ID, the attendee's.
type AttendeeRef struct {
	EventID, AttendeeID string
}

// statusPartstat is the PARTSTAT the render serves for an attendee status
// (ical.ApplyRow's).
var statusPartstat = map[int]string{
	events.StatusNeedsAction: "NEEDS-ACTION", events.StatusTentative: "TENTATIVE",
	events.StatusDeclined: "DECLINED", events.StatusAccepted: "ACCEPTED",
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

// account is the account on one row (design §6.3): its ATTENDEE line as
// stored, and the row's attendee whose Token is that line's X-PM-TOKEN.
type account struct {
	line    ical.Property
	hasLine bool         // an ATTENDEE line of one of the account's addresses
	att     *rowAttendee // nil: no attendee of the row (with an ID) holds the line's token
}

// accountOn finds the account on r: the first ATTENDEE line of one of
// own's addresses whose X-PM-TOKEN an attendee of the row holds; when none
// does, the first line of one of own's addresses alone (its PARTSTAT is
// what the render serves).
func accountOn(r *row, own func(string) bool) (account, error) {
	list, err := r.attendees()
	if err != nil {
		return account{}, err
	}
	var out account
	for _, p := range r.stored.Props() {
		if !strings.EqualFold(p.Name, "ATTENDEE") || !own(calAddress(p.Value)) {
			continue
		}
		if !out.hasLine {
			out.line, out.hasLine = p, true
		}
		token, ok := p.Param("X-PM-TOKEN")
		if !ok || token == "" {
			continue
		}
		for i := range list {
			if list[i].Token == token && list[i].ID != "" {
				return account{line: p, hasLine: true, att: &list[i]}, nil
			}
		}
	}
	return out, nil
}

// served is the account's PARTSTAT as the render serves it (ical.ApplyRow):
// the row attendee's status, else the stored line's PARTSTAT, else
// NEEDS-ACTION (RFC 5545's default).
func (a account) served() string {
	if a.att != nil {
		if name, ok := statusPartstat[a.att.Status]; ok {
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

// answer is the answer in in, with Defaults.Answers (design §6.3), read
// from the client's own ATTENDEE lines (sameButAlarms, which ignores their
// parameters, found the rest unchanged): the account's line on the body's master (by the stored
// line's address) holds a PARTSTAT that differs from what the render
// serves (account.served). ACCEPTED, TENTATIVE or DECLINED are an answer
// (answerWriteRows; NoReply from the client's line), any other value is
// refused (RefuseInvitation); equal, there is none. An exception whose
// PARTSTAT differs both from what its row serves and from the series' new
// answer is an answer to one occurrence: RefuseInvitationOccurrence. That
// holds when it equals the series' old answer: nothing would be sent or
// recorded for it, so it is never accepted in silence.
func (pl *planner) answer(master *row, exceptions map[int64]*row, in ical.Incoming) (*AnswerWrite, error) {
	var out *AnswerWrite
	series := "" // the series' new answer, "" when the body gives none
	if master != nil {
		acc, err := accountOn(master, pl.d.Own)
		if err != nil {
			return nil, err
		}
		if line, ok := attendeeLine(in.Master.Comp, calAddress(acc.line.Value)); acc.hasLine && ok {
			if ps := partstatOf(line); ps != acc.served() {
				answer, ok := answerOf(ps)
				if !ok {
					return nil, refused(RefuseInvitation, reasonAnswerValue)
				}
				a, err := answerWriteRows(master, exceptions, answer, pl.d.Own)
				if err != nil {
					return nil, err
				}
				a.NoReply = noReply(line)
				out, series = &a, ps
			}
		}
	}
	for _, rid := range sortedKeys(exceptions) {
		acc, err := accountOn(exceptions[rid], pl.d.Own)
		if err != nil {
			return nil, err
		}
		line, ok := attendeeLine(in.Exceptions[rid].Comp, calAddress(acc.line.Value))
		if !acc.hasLine || !ok {
			continue
		}
		if ps := partstatOf(line); ps != acc.served() && ps != series {
			return nil, refused(RefuseInvitationOccurrence, reasonOccurrence)
		}
	}
	return out, nil
}

// occurrenceAnswer reports whether c, a new exception of master in the
// body (no row holds it), is one occurrence's answer: the account's
// PARTSTAT on it differs from the body's master's (body), and it is its
// occurrence otherwise: at its RECURRENCE-ID, an occurrence of master's
// rule, of the same length, and equal to master but for its times, its
// recurrence and what sameButAlarms ignores.
func (pl *planner) occurrenceAnswer(master *row, body, c ical.Component) (bool, error) {
	acc, err := accountOn(master, pl.d.Own)
	if err != nil || !acc.hasLine {
		return false, err
	}
	email := calAddress(acc.line.Value)
	line, ok := attendeeLine(c, email)
	if !ok {
		return false, nil
	}
	if m, ok := attendeeLine(body, email); ok && partstatOf(m) == partstatOf(line) {
		return false, nil
	}
	if !atItsOccurrence(master.stored, c) {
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
// master's rule has an occurrence then, of c's length. Times that do not
// expand are not.
func atItsOccurrence(master, c ical.Component) bool {
	occ, _, err := ical.Expand(ical.Component{}, []ical.Component{c}, beginning, farFuture, time.UTC, 1)
	if err != nil || len(occ) != 1 || occ[0].RecurrenceID == nil || !occ[0].Start.Equal(*occ[0].RecurrenceID) {
		return false
	}
	o := occ[0]
	rule, _, err := ical.Expand(master, nil, o.Start, o.Start.Add(time.Second), time.UTC, 2)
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

// answerWriteFor builds the AnswerWrite of answer from g, someone else's
// invitation, opened (OpenGroup): the one builder, for a CalDAV PUT
// (planner.answer), the rows read again (the background steps) and an
// agent's answer. g goes through checkGroup first. An event that is not an
// invitation, or whose master row is gone (a series of exception rows
// alone: answering one occurrence is not supported), is refused;
// answerWriteRows' refusals follow.
func answerWriteFor(g Group, answer mail.Answer, own func(string) bool) (AnswerWrite, error) {
	if own == nil {
		return AnswerWrite{}, errors.New("answering: the account's addresses are unknown")
	}
	rows, inv, err := checkGroup(g, own)
	if err != nil {
		return AnswerWrite{}, err
	}
	if !inv {
		return AnswerWrite{}, refused(RefuseUnsupportedChange, "only an invitation from someone else can be answered")
	}
	master, exceptions := splitRows(rows)
	return answerWriteRows(master, exceptions, answer, own)
}

// answerWriteRows is answerWriteFor on rows checkGroup read. The account
// is found on the master row (accountOn): without its line and attendee,
// RefuseInvitation (reasonNoAccount); without an ORGANIZER to reply to,
// RefuseInvitation too. Exceptions lists each exception row the account's
// attendee is on, in recurrence order. NoReply is left false: it is the
// client's to ask.
func answerWriteRows(master *row, exceptions map[int64]*row, answer mail.Answer, own func(string) bool) (AnswerWrite, error) {
	if answer.PartStat() == "" {
		return AnswerWrite{}, errors.New("answering: an unknown answer")
	}
	if master == nil {
		return AnswerWrite{}, refused(RefuseInvitationOccurrence, reasonOccurrence)
	}
	acc, err := accountOn(master, own)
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
		MasterID: master.ID, AttendeeID: acc.att.ID, From: calAddress(acc.line.Value), Organizer: to,
		Answer: answer, Previous: acc.att.Status, Upgrade: addressKeyPacket(master.meta.AddressKeyPacket),
		Sequence: seq, Title: title, Event: master.stored.Clone(), Ends: answerEnds(master, exceptions),
	}
	for _, rid := range sortedKeys(exceptions) {
		x := exceptions[rid]
		xa, err := accountOn(x, own)
		if err != nil {
			return AnswerWrite{}, err
		}
		if xa.att != nil {
			out.Exceptions = append(out.Exceptions, AttendeeRef{EventID: x.ID, AttendeeID: xa.att.ID})
		}
	}
	return out, nil
}

// answerEnds is the end of the event's last occurrence, its exception rows
// included (alerts end with the event, design §6.4); zero for a rule
// without end (its expansion passes MaxSeriesOccurrences), and for an end
// pcb cannot tell (a rule it does not expand, more than
// MaxSeriesOccurrences occurrences).
func answerEnds(master *row, exceptions map[int64]*row) time.Time {
	overrides := make([]ical.Component, 0, len(exceptions))
	for _, rid := range sortedKeys(exceptions) {
		overrides = append(overrides, exceptions[rid].stored)
	}
	occ, truncated, err := ical.Expand(master.stored, overrides, beginning, farFuture, time.UTC, MaxSeriesOccurrences)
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
