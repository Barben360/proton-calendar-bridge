// Package mail builds the email of an answer to an invitation: the iTIP
// REPLY an organiser's calendar reads. It sends nothing.
package mail

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
)

// Answer is the member's answer to an invitation.
type Answer string

// The answers.
const (
	AnswerAccepted  Answer = "accepted"
	AnswerTentative Answer = "tentative"
	AnswerDeclined  Answer = "declined"
)

// PartStat is the iCalendar PARTSTAT of the answer, "" for an unknown one.
func (a Answer) PartStat() string {
	switch a {
	case AnswerAccepted:
		return "ACCEPTED"
	case AnswerTentative:
		return "TENTATIVE"
	case AnswerDeclined:
		return "DECLINED"
	}
	return ""
}

// Status is the attendee status Proton stores for the answer, -1 for an
// unknown one.
func (a Answer) Status() int {
	switch a {
	case AnswerAccepted:
		return events.StatusAccepted
	case AnswerTentative:
		return events.StatusTentative
	case AnswerDeclined:
		return events.StatusDeclined
	}
	return -1
}

// Reply is what an answer says: From is the member's address, To the
// organiser's, Event the stored VEVENT (as pcb serves it), Now the answer's
// time (DTSTAMP).
type Reply struct {
	From, To        string
	ProtonOrganizer bool
	Answer          Answer
	Comment         string
	Event           ical.Component
	Now             time.Time
}

// Message is the email's subject, text body and calendar part (a VCALENDAR
// with CRLF line ends). Method is its iTIP method, "REPLY", "REQUEST" or
// "CANCEL": the attachment's MIME type says it.
type Message struct {
	Subject, Body string
	Method        string
	ICS           []byte
}

// copied are the VEVENT properties a REPLY repeats, as stored (research E08:
// TZID kept, no VTIMEZONE, as pcb serves them).
var copied = map[string]bool{
	"UID": true, "DTSTART": true, "DTEND": true, "SEQUENCE": true, "RECURRENCE-ID": true,
	"ORGANIZER": true, "RRULE": true, "EXDATE": true, "LOCATION": true, "SUMMARY": true,
}

// BuildReply renders the REPLY of r.
func BuildReply(r Reply) (Message, error) {
	if r.Answer.PartStat() == "" {
		return Message{}, fmt.Errorf("building a reply: unknown answer %q", string(r.Answer))
	}
	if r.From == "" || strings.ContainsAny(r.From, "\r\n") {
		return Message{}, errors.New("building a reply: the answering address is empty or malformed")
	}
	if r.To == "" || strings.ContainsAny(r.To, "\r\n") {
		return Message{}, errors.New("building a reply: the organiser's address is empty or malformed")
	}
	if _, ok := r.Event.Get("UID"); !ok {
		return Message{}, errors.New("building a reply: the event has no UID")
	}
	prop := func(name, params, value string) ical.Item {
		return ical.Item{Prop: ical.Property{Name: name, Params: params, Value: value}}
	}
	ev := ical.Component{Name: "VEVENT"}
	for _, p := range r.Event.Props() {
		if copied[strings.ToUpper(p.Name)] {
			ev.Items = append(ev.Items, ical.Item{Prop: p})
		}
	}
	ev.Items = append(ev.Items, prop("DTSTAMP", "", r.Now.UTC().Format("20060102T150405Z")))
	if r.Comment != "" {
		ev.Items = append(ev.Items, prop("COMMENT", "", ical.EscapeText(r.Comment)))
	}
	if r.ProtonOrganizer {
		ev.Items = append(ev.Items, prop("X-PM-PROTON-REPLY", "", "true"))
	}
	ev.Items = append(ev.Items, prop("ATTENDEE", ";PARTSTAT="+r.Answer.PartStat(), "mailto:"+r.From))
	cal := ical.Component{Name: "VCALENDAR", Items: []ical.Item{
		prop("METHOD", "", "REPLY"),
		prop("PRODID", "", "-//pcb//proton-calendar-bridge//EN"),
		prop("VERSION", "", "2.0"),
		prop("CALSCALE", "", "GREGORIAN"),
		{Comp: &ev},
	}}
	ics := cal.Bytes()

	data, err := ical.DecodeEvent(ics)
	if err != nil {
		return Message{}, errors.New("building a reply: the event does not decode")
	}
	var subject, verb string
	switch r.Answer {
	case AnswerAccepted:
		subject, verb = "Accepted: ", "has accepted"
	case AnswerTentative:
		subject, verb = "Tentatively accepted: ", "has tentatively accepted"
	case AnswerDeclined:
		subject, verb = "Declined: ", "has declined"
	}
	// The summary goes into a mail header and the body's first line: an
	// escaped newline in it must not become a line break there.
	summary := oneLine(data.Summary)
	body := fmt.Sprintf("%s %s: %s, %s", r.From, verb, summary, startText(data.Start))
	if r.Comment != "" {
		body += "\n\n" + r.Comment
	}
	return Message{Subject: subject + summary, Body: body, Method: "REPLY", ICS: ics}, nil
}

// startText is an event's start as people read it: "Mon 9 Dec 2026 09:00
// (Europe/Paris)", an all-day one "Mon 9 Dec 2026". A floating start has no
// zone to name.
func startText(t ical.Time) string {
	const day = "Mon 2 Jan 2006"
	if t.Date != "" {
		d, err := time.Parse("2006-01-02", t.Date)
		if err != nil {
			return t.Date
		}
		return d.Format(day)
	}
	text := t.At.Format(day + " 15:04")
	switch {
	case t.Floating:
		return text
	case t.TZID != "":
		return text + " (" + t.TZID + ")"
	}
	return text + " (UTC)"
}

// oneLine replaces every control character (CR and LF included) by a space.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
