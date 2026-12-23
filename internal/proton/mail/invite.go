package mail

// The emails an organiser's save sends its guests (design
// 2026-12-20-invites §7.3): an iTIP REQUEST to invite them or tell them of
// a change, a CANCEL to take them off a meeting or an occurrence. Like
// BuildReply, it builds the email and sends nothing.

import (
	"crypto/sha1" //nolint:gosec // G505: Proton defines X-PM-TOKEN as a SHA-1; it protects nothing here
	"encoding/base64"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
)

// InviteKind is what an email tells its guests.
type InviteKind int

// The kinds.
const (
	KindInvitation InviteKind = iota + 1 // REQUEST to guests new to the meeting
	KindUpdate                           // REQUEST to guests who stay
	KindCancel                           // CANCEL
)

// Field is what an update changed, for the body.
type Field string

// The fields, in the order the body names them.
const (
	FieldTitle       Field = "title"
	FieldTime        Field = "time"
	FieldLocation    Field = "place"
	FieldDescription Field = "description"
)

var fieldOrder = []Field{FieldTitle, FieldTime, FieldLocation, FieldDescription}

// Invite is one email of a save. Events is the master then its
// exceptions, or one occurrence (RECURRENCE-ID): their SEQUENCE is
// already what the email must carry (the caller computes it). Each event
// carries at least one ATTENDEE, a CANCEL's included (RFC 5546 §3.2.5): a
// CANCEL to removed guests carries those guests' ATTENDEE lines, and a
// CANCEL of the meeting or of an occurrence carries all its guests. Now is
// the DTSTAMP and must not be zero.
type Invite struct {
	Kind           InviteKind
	From, FromName string
	Events         []InviteEvent
	Changed        []Field
	Comment        string // CANCEL only, optional
	Now            time.Time
}

// InviteEvent is one VEVENT of an Invite with its row's shared event ID
// and shared session key: Proton gives each exception row its own.
type InviteEvent struct {
	Event         ical.Component
	SharedEventID string
	SessionKey    []byte // nil or empty: no X-PM-SESSION-KEY (a CANCEL never has one)
}

// requestKept and cancelKept are the VEVENT properties a REQUEST and a
// CANCEL copy from the event (design §7.3, a keep-list: an alarm or a
// client's own line never reaches a guest). DTSTAMP, X-PM-SHARED-EVENT-ID,
// X-PM-SESSION-KEY and COMMENT are written from the Invite, never copied.
var (
	requestKept = map[string]bool{
		"UID": true, "DTSTART": true, "DTEND": true, "DURATION": true, "RRULE": true, "RDATE": true,
		"EXDATE": true, "RECURRENCE-ID": true, "SEQUENCE": true, "SUMMARY": true, "LOCATION": true,
		"DESCRIPTION": true, "STATUS": true, "URL": true, "ORGANIZER": true, "ATTENDEE": true,
		"X-PM-CONFERENCE-ID": true, "X-PM-CONFERENCE-URL": true,
	}
	cancelKept = map[string]bool{
		"UID": true, "DTSTART": true, "DTEND": true, "SEQUENCE": true, "RECURRENCE-ID": true,
		"ORGANIZER": true, "RRULE": true, "LOCATION": true, "SUMMARY": true, "ATTENDEE": true,
	}
)

// attendeeParams and organizerParams are the parameters a REQUEST's
// ATTENDEE and an email's ORGANIZER keep (design §7.3, a keep-list: a
// client's own, CalDAV's SCHEDULE-* (RFC 6638 §7) among them, never reach
// a guest). A CANCEL's ATTENDEE keeps none.
var (
	attendeeParams  = []string{"CN", "ROLE", "RSVP", "PARTSTAT", "CUTYPE", "X-PM-TOKEN"}
	organizerParams = []string{"CN"}
)

// AttendeeToken is Proton's X-PM-TOKEN of a guest: it ties the ATTENDEE
// line, encrypted, to the guest's status on the row. uid is the UID as
// Proton stores it (unescaped); email is the guest's canonical address
// (CanonicalEmails): Proton finds an answer's guest by it.
func AttendeeToken(uid, email string) string {
	sum := sha1.Sum([]byte(uid + strings.ToLower(email))) //nolint:gosec // G401: as Proton computes it
	return hex.EncodeToString(sum[:])
}

// BuildInvite renders the REQUEST or CANCEL of in.
func BuildInvite(in Invite) (Message, error) {
	method, err := in.check()
	if err != nil {
		return Message{}, err
	}
	events, uid, err := series(in.Events)
	if err != nil {
		return Message{}, err
	}
	var vevents []ical.Component
	for _, e := range events {
		vevents = append(vevents, in.vevent(e, uid))
	}
	zones, err := vtimezones(vevents, in.Now)
	if err != nil {
		return Message{}, err
	}
	cal := ical.Component{Name: "VCALENDAR", Items: []ical.Item{
		prop("METHOD", method),
		prop("PRODID", "-//pcb//proton-calendar-bridge//EN"),
		prop("VERSION", "2.0"),
		prop("CALSCALE", "GREGORIAN"),
	}}
	for i := range zones {
		cal.Items = append(cal.Items, ical.Item{Comp: &zones[i]})
	}
	for i := range vevents {
		cal.Items = append(cal.Items, ical.Item{Comp: &vevents[i]})
	}
	ics := cal.Bytes()

	data, err := ical.DecodeEvent(ics)
	if err != nil {
		return Message{}, errors.New("building an invitation: the event does not decode")
	}
	// The summary goes into a mail header and the body's first line: an
	// escaped newline in it must not become a line break there.
	summary := oneLine(data.Summary)
	if strings.TrimSpace(summary) == "" {
		summary = "(no title)"
	}
	start := startText(data.Start)
	prefix := map[InviteKind]string{KindInvitation: "Invitation: ", KindUpdate: "Updated: ", KindCancel: "Cancelled: "}[in.Kind]
	return Message{
		Subject: prefix + summary + ", " + start,
		Body:    in.body(data, summary, start),
		Method:  method,
		ICS:     ics,
	}, nil
}

// check refuses an Invite the builder cannot render faithfully, and names
// its iTIP method.
func (in Invite) check() (string, error) {
	var method string
	switch in.Kind {
	case KindInvitation, KindUpdate:
		method = "REQUEST"
	case KindCancel:
		method = "CANCEL"
	default:
		return "", errors.New("building an invitation: unknown kind")
	}
	if in.From == "" || strings.ContainsAny(in.From, "\r\n") {
		return "", errors.New("building an invitation: the organiser's address is empty or malformed")
	}
	if strings.ContainsAny(in.FromName, "\r\n") {
		return "", errors.New("building an invitation: the organiser's name is malformed")
	}
	if in.Comment != "" && in.Kind != KindCancel {
		return "", errors.New("building an invitation: a comment goes in a cancellation only")
	}
	if len(in.Changed) > 0 && in.Kind != KindUpdate {
		return "", errors.New("building an invitation: changes go in an update only")
	}
	for _, f := range in.Changed {
		if !slices.Contains(fieldOrder, f) {
			return "", errors.New("building an invitation: unknown changed field")
		}
	}
	if in.Now.IsZero() {
		return "", errors.New("building an invitation: no time for the DTSTAMP")
	}
	if len(in.Events) == 0 {
		return "", errors.New("building an invitation: no event")
	}
	for _, e := range in.Events {
		if e.SharedEventID == "" || strings.ContainsFunc(e.SharedEventID, isControl) {
			return "", errors.New("building an invitation: a shared event ID is empty or malformed")
		}
	}
	return method, nil
}

// series is events with the master first, the others in their order, and
// their UID; one UID, at most one master, an ORGANIZER and at least one
// ATTENDEE on each (RFC 5546 §3.2.5 for a CANCEL too).
func series(events []InviteEvent) ([]InviteEvent, string, error) {
	var master []InviteEvent
	var others []InviteEvent
	uid := ""
	for i, row := range events {
		e := row.Event
		if !strings.EqualFold(e.Name, "VEVENT") {
			return nil, "", errors.New("building an invitation: an event is not a VEVENT")
		}
		p, ok := e.Get("UID")
		switch {
		case !ok || p.Value == "":
			return nil, "", errors.New("building an invitation: an event has no UID")
		case i > 0 && p.Value != uid:
			return nil, "", errors.New("building an invitation: the events have different UIDs")
		}
		uid = p.Value
		if _, ok := e.Get("ORGANIZER"); !ok {
			return nil, "", errors.New("building an invitation: an event has no ORGANIZER")
		}
		if _, ok := e.Get("ATTENDEE"); !ok {
			return nil, "", errors.New("building an invitation: an event has no guest")
		}
		if _, ok := e.Get("RECURRENCE-ID"); ok {
			others = append(others, row)
			continue
		}
		if len(master) > 0 {
			return nil, "", errors.New("building an invitation: two events without RECURRENCE-ID")
		}
		master = append(master, row)
	}
	return append(master, others...), uid, nil
}

// vevent is row's event as in's email carries it: the kept properties,
// then pcb's.
func (in Invite) vevent(row InviteEvent, uid string) ical.Component {
	cancel := in.Kind == KindCancel
	kept := requestKept
	if cancel {
		kept = cancelKept
	}
	ev := ical.Component{Name: "VEVENT"}
	for _, p := range row.Event.Props() {
		name := strings.ToUpper(p.Name)
		if !kept[name] {
			continue
		}
		switch {
		case name == "ATTENDEE" && cancel:
			p = ical.Property{Name: p.Name, Value: p.Value}
		case name == "ATTENDEE":
			p = p.KeepParams(attendeeParams...).WithParam("RSVP", "TRUE")
			if _, ok := p.Param("X-PM-TOKEN"); !ok {
				p = p.WithParam("X-PM-TOKEN", AttendeeToken(ical.UnescapeText(uid), address(p.Value)))
			}
		case name == "ORGANIZER":
			p = p.KeepParams(organizerParams...)
		}
		ev.Items = append(ev.Items, ical.Item{Prop: p})
	}
	ev.Items = append(ev.Items,
		prop("DTSTAMP", in.Now.UTC().Format("20060102T150405Z")),
		prop("X-PM-SHARED-EVENT-ID", row.SharedEventID))
	if !cancel && len(row.SessionKey) > 0 {
		ev.Items = append(ev.Items, prop("X-PM-SESSION-KEY", base64.StdEncoding.EncodeToString(row.SessionKey)))
	}
	if cancel && in.Comment != "" {
		ev.Items = append(ev.Items, prop("COMMENT", ical.EscapeText(newlines(in.Comment))))
	}
	return ev
}

// vtimezones is one VTIMEZONE per TZID the events use, sorted by TZID.
// Each covers the times written in its zone up to the latest, or up to now
// when the events repeat (the occurrences guests act on are today's, and a
// zone may have changed its rules since the dates written), from at most
// five years before that end (older occurrences are not what guests act
// on, and ical.VTimezone cannot check decades of a zone without a fixed
// rule) to a year after it.
func vtimezones(events []ical.Component, now time.Time) ([]ical.Component, error) {
	times := map[string][]time.Time{}
	recurring := false
	for _, ev := range events {
		for _, p := range ev.Props() {
			if name := strings.ToUpper(p.Name); name == "RRULE" || name == "RDATE" {
				recurring = true
			}
			tzid, ok := p.Param("TZID")
			if !ok {
				continue
			}
			loc, err := time.LoadLocation(tzid)
			if tzid == "" || tzid == "Local" || err != nil {
				return nil, errors.New("building an invitation: a TZID that is not a known time zone")
			}
			for v := range strings.SplitSeq(p.Value, ",") {
				v, _, _ = strings.Cut(v, "/") // an RDATE period's start
				t, err := time.ParseInLocation("20060102T150405", v, loc)
				if err != nil {
					return nil, errors.New("building an invitation: a malformed zoned time")
				}
				times[tzid] = append(times[tzid], t)
			}
		}
	}
	var out []ical.Component
	for _, tzid := range slices.Sorted(maps.Keys(times)) {
		first, last := slices.MinFunc(times[tzid], time.Time.Compare), slices.MaxFunc(times[tzid], time.Time.Compare)
		if recurring && now.After(last) {
			last = now
		}
		if floor := last.AddDate(-5, 0, 0); first.Before(floor) {
			first = floor
		}
		tz, err := ical.VTimezone(tzid, first.AddDate(0, 0, -1), last.AddDate(1, 0, 0))
		if err != nil {
			return nil, errors.New("building an invitation: no VTIMEZONE for a zone the event uses")
		}
		out = append(out, tz)
	}
	return out, nil
}

// body is the email's text: who, what, when, where, then what changed,
// the description or the comment. One fact per line.
func (in Invite) body(data ical.EventData, summary, start string) string {
	who := in.From
	if in.FromName != "" {
		who = in.FromName + " (" + in.From + ")"
	}
	var lines []string
	switch {
	case in.Kind == KindInvitation:
		lines = append(lines, who+" invites you to: "+summary)
	case in.Kind == KindUpdate && data.RecurrenceID != nil:
		lines = append(lines, who+" has updated one occurrence of: "+summary)
	case in.Kind == KindUpdate:
		lines = append(lines, who+" has updated: "+summary)
	case data.RecurrenceID != nil:
		lines = append(lines, who+" has cancelled one occurrence of: "+summary)
	default:
		lines = append(lines, who+" has cancelled: "+summary)
	}
	if in.Kind == KindUpdate {
		var changed []string
		for _, f := range fieldOrder {
			if slices.Contains(in.Changed, f) {
				changed = append(changed, string(f))
			}
		}
		if len(changed) > 0 {
			lines = append(lines, "Changed: "+strings.Join(changed, ", "))
		}
	}
	if data.Start.Date != "" {
		start += ", all day"
	}
	lines = append(lines, "When: "+start)
	recurring := data.RecurrenceID == nil && data.RRule != ""
	switch {
	case recurring && in.Kind == KindCancel:
		lines = append(lines, "Every occurrence is cancelled.")
	case recurring:
		lines = append(lines, "It repeats: your calendar shows every date.")
	}
	if loc := oneLine(data.Location); strings.TrimSpace(loc) != "" {
		lines = append(lines, "Where: "+loc)
	}
	text := data.Description
	if in.Kind == KindCancel {
		text = in.Comment
	}
	if text = strings.TrimSpace(newlines(text)); text != "" {
		lines = append(lines, "", text)
	}
	return strings.Join(lines, "\n")
}

func prop(name, value string) ical.Item {
	return ical.Item{Prop: ical.Property{Name: name, Value: value}}
}

// address is a calendar address without its "mailto:".
func address(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 7 && strings.EqualFold(v[:7], "mailto:") {
		v = strings.TrimSpace(v[7:])
	}
	return v
}

// newlines turns CRLF and lone CR into LF.
func newlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }
