package service

// The planning of whom a save must tell (design 2026-12-20-invites §7.2):
// the guests of a meeting the account organises. Like the rest of the
// planner (writeplan.go), it does no I/O.

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

// InviteWrite is what a save or a delete tells a meeting's guests, and what
// it writes once they are told (design §7.1): Before is sent, then an email
// per group, then Body is written (PlanTold) or, with Delete, the event
// deleted (PlanDelete).
type InviteWrite struct {
	Groups []InviteGroup // one email each, in sending order
	// Before creates a new meeting without its guests: their email names its
	// row.
	Before []events.Op
	// Body is the meeting to write: the client's, with its organizer, its
	// guests' lines as stored (X-PM-TOKEN included, which ical.ParseWrite
	// drops) and its SEQUENCE. Zero with Delete.
	Body   ical.Incoming
	Delete bool
	// Statuses are the guests' answers on the row, by X-PM-TOKEN, as the
	// guests are told (Defaults.Statuses). nil for a new meeting and with
	// Delete.
	Statuses map[string]int
	// Ends is when the meeting is over (planner.over), before or after the
	// save, whichever is later: nobody needs the write after it. Zero for no
	// end.
	Ends time.Time
}

// InviteGroup is one email: what its guests are told, and of which events.
type InviteGroup struct {
	Kind         mail.InviteKind
	Update       bool     // a REQUEST to guests who stay
	To           []string // addresses, as their ATTENDEE lines spell them
	RecurrenceID *int64   // the occurrence it is about; nil: the whole meeting
	Changed      []mail.Field
	// Events are the master then its exceptions, or one occurrence, as
	// mail.BuildInvite takes them: SEQUENCE set, and in a REQUEST each guest's
	// answer so far as PARTSTAT.
	Events []ical.Component
}

// The refusals of a meeting's save.
const (
	reasonOtherOrganizer = "the event has another organizer: pcb invites guests only in the account's name"
	reasonGuestAddress   = "a guest has no email address"
	// reasonOneOccurrence stands for what a series needs (its exceptions,
	// EXDATE), which is not planned yet.
	reasonOneOccurrence = "changing one occurrence of a meeting with guests is not supported"
	reasonMeetingGone   = "the meeting is no longer in Proton"
)

// guest is one ATTENDEE of a meeting.
type guest struct {
	line  ical.Property // as stored, or as it will be
	email string        // the address, as the line spells it
	key   string        // its canonical form (planner.canonical)
	added bool          // not in the stored event
}

// silent reports whether g's line says that the server emails them nothing
// (SCHEDULE-AGENT=CLIENT or NONE, RFC 6638 §7.1): stored with the guest, so
// that no later save emails them either.
func (g guest) silent() bool { return scheduleAgent(g.line) != "" }

// is reports whether g and o are one guest: one canonical address, or one
// X-PM-TOKEN, which stands on it and tells so when it was not asked.
func (g guest) is(o guest) bool {
	token, _ := g.line.Param("X-PM-TOKEN")
	other, _ := o.line.Param("X-PM-TOKEN")
	return g.key == o.key || token != "" && token == other
}

// scheduleAgent is an ATTENDEE's SCHEDULE-AGENT when it is CLIENT or NONE,
// in upper case, else "".
func scheduleAgent(p ical.Property) string {
	v, _ := p.Param("SCHEDULE-AGENT")
	if v = strings.ToUpper(strings.TrimSpace(v)); v == "CLIENT" || v == "NONE" {
		return v
	}
	return ""
}

// PlanTold plans writing body, an InviteWrite's, over the event's rows as
// they are now, its guests told: it tells nobody. The guests' answers are
// the rows' own, unless the write moves the meeting. A body written already
// plans nothing, so a write whose outcome was lost can be planned again. A
// meeting without rows was deleted meanwhile: refused, never made again. An
// added guest without X-PM-TOKEN is a fault: Proton would never apply their
// answer.
//
// An exception row the body does not hold stays: it was changed in Proton
// after the save was planned, and nobody asked for its deletion.
func PlanTold(current Group, body ical.Incoming, d Defaults) (WritePlan, error) {
	pl, rows, inv, err := newPlanner(current, body, d)
	switch {
	case err != nil:
		return WritePlan{}, err
	case inv:
		return WritePlan{}, refused(RefuseInvitation, reasonInvitation)
	case len(rows) == 0:
		return WritePlan{}, refused(RefuseUnsupportedChange, reasonMeetingGone)
	}
	if master, _ := splitRows(rows); master != nil && body.Master != nil {
		for _, p := range body.Master.Comp.Props() {
			token, _ := p.Param("X-PM-TOKEN")
			_, stored := attendeeLine(master.stored, calAddress(p.Value))
			if strings.EqualFold(p.Name, "ATTENDEE") && token == "" && !stored {
				return WritePlan{}, errors.New("planning a write: an added guest has no X-PM-TOKEN")
			}
		}
	}
	pl.meeting, pl.asked, pl.keep = true, true, true
	return pl.mirror(rows, body)
}

// PlanDeleteTelling is PlanDelete, telling the guests of a meeting the
// account organises (Defaults.Invites). Nobody is told of one that is over,
// nor of one pcb cannot read or whose parts are not proven the account's: it
// can still be deleted (ruling M4-R27), but its guest list is not to be
// trusted with an email.
func PlanDeleteTelling(current Group, d Defaults) (WritePlan, error) {
	p, err := PlanDelete(current)
	if err != nil || !d.Invites {
		return p, err
	}
	if d.Own == nil {
		return WritePlan{}, errors.New("planning a delete: the account's addresses are unknown")
	}
	rows, inv, unproven := checkGroup(withoutPersonal(current), d.Own)
	pl := planner{d: d}
	if unproven != nil || inv {
		if !inv {
			p.Untold = pl.untold(current)
		}
		return p, nil // deleted all the same, nobody told
	}
	master, exceptions := splitRows(rows)
	ends, over := time.Time{}, false
	if master != nil {
		ends, over = pl.over(answerEnds(master, exceptions, time.UTC), master.stored)
	}
	if over || !slices.ContainsFunc(rows, func(r *row) bool { return pl.hasGuest(r.stored) }) {
		return p, nil
	}
	if master == nil || len(exceptions) > 0 {
		return WritePlan{}, refused(RefuseAttendeeChange, reasonOneOccurrence)
	}
	guests := pl.storedGuests(master)
	to := pl.emailed(guests)
	if len(to) == 0 {
		return p, nil
	}
	organizer, err := pl.organizer()
	if err != nil {
		return WritePlan{}, err
	}
	seq, _ := sequence(master.stored)
	return WritePlan{Invite: &InviteWrite{
		Groups: []InviteGroup{{Kind: mail.KindCancel, To: addresses(to), Events: []ical.Component{meetingOf(master.stored, organizer, guests, seq+1)}}},
		Delete: true, Ends: ends,
	}}, nil
}

// untold is g, a meeting whose parts are not proven the account's, when it
// seems to be one the account organises, with guests, and not over; else nil.
// The columns Proton serves in clear say so, and the parts when they can be
// read.
func (pl *planner) untold(g Group) *UntoldMeeting {
	var out *UntoldMeeting
	for i := range g.Rows {
		r := &g.Rows[i]
		var meta struct {
			IsOrganizer int
			Attendees   []struct{ Token string }
		}
		if json.Unmarshal(r.Raw, &meta) != nil || meta.IsOrganizer != 1 || len(meta.Attendees) == 0 {
			continue
		}
		title := ""
		if ev, err := ical.MergeEvent(texts(r.Event.Parts)); err == nil && !r.Placeholder {
			if _, over := pl.over(lastEnd(ev, nil, time.UTC), ev); over || !pl.hasGuest(ev) {
				continue
			}
			title = titleOf(ev)
		} else if r.RRule == "" && r.End != 0 && !time.Unix(r.End, 0).Add(12*time.Hour).After(pl.d.Now) {
			continue
		}
		if out == nil || r.RecurrenceID == nil {
			out = &UntoldMeeting{Title: title}
		}
	}
	return out
}

// invites reports whether g, or in over it (nil: a delete), has guests the
// account may have emailed, or would. A row whose guests cannot be read is
// told by its columns in clear; someone else's invitation has none.
func (pl *planner) invites(g Group, in *ical.Incoming) bool {
	guests := false
	for i := range g.Rows {
		r := &g.Rows[i]
		var meta struct {
			AddressKeyPacket json.RawMessage
			IsOrganizer      int
			Attendees        []struct{ Token string }
		}
		columns := json.Unmarshal(r.Raw, &meta) == nil && meta.IsOrganizer == 1 && len(meta.Attendees) > 0
		if invitationRow(r, meta.AddressKeyPacket, pl.d.Own) {
			return false
		}
		if ev, err := ical.MergeEvent(texts(r.Event.Parts)); err == nil && !r.Placeholder && r.Event.SkippedParts == 0 {
			guests = guests || pl.hasGuest(ev)
		} else {
			guests = guests || columns
		}
	}
	if in == nil {
		return guests
	}
	if in.Master != nil {
		guests = guests || pl.hasGuest(in.Master.Comp)
	}
	for _, we := range in.Exceptions {
		guests = guests || pl.hasGuest(we.Comp)
	}
	return guests
}

// titleOf is c's SUMMARY as text.
func titleOf(c ical.Component) string {
	p, _ := c.Get("SUMMARY")
	return ical.UnescapeText(p.Value)
}

// withoutPersonal is g without its rows' personal parts, readable or not:
// they say nothing of the guests.
func withoutPersonal(g Group) Group {
	g.Rows = slices.Clone(g.Rows)
	for i := range g.Rows {
		ev := &g.Rows[i].Event
		ev.SkippedParts = 0
		ev.Parts = slices.DeleteFunc(slices.Clone(ev.Parts), func(p cards.Part) bool { return p.Kind == cards.Personal })
	}
	return g
}

// organised plans in over an event of the account's own, with
// Defaults.Invites. Without a guest on either side it is any event's plan,
// less the person's own ATTENDEE line (Thunderbird adds the organizer as
// CHAIR). A meeting goes to planner.single. An event that names another
// organizer and has attendees is refused, as an invitation.
//
// What is about one occurrence (an exception, a change of EXDATE) is refused
// here and in single: this is where a series' own planning goes.
func (pl *planner) organised(rows []*row, in ical.Incoming) (WritePlan, error) {
	if claimsInvitation(in, pl.d.Own) {
		return WritePlan{}, refused(RefuseInvitation, reasonOtherOrganizer)
	}
	if in.Master != nil && len(rows) == 0 {
		if seq, _ := sequence(in.Master.Comp); seq < pl.d.LeastSequence {
			we := *in.Master
			we.Comp = we.Comp.Clone()
			setSequence(&we.Comp, pl.d.LeastSequence)
			in.Master = &we
		}
	}
	master, exceptions := splitRows(rows)
	guests := in.Master != nil && pl.hasGuest(in.Master.Comp)
	for _, we := range in.Exceptions {
		guests = guests || pl.hasGuest(we.Comp)
	}
	for _, r := range rows {
		guests = guests || pl.hasGuest(r.stored)
	}
	switch {
	case !guests:
		return pl.mirror(rows, pl.withoutSelf(master, exceptions, in))
	case len(exceptions) > 0 || len(in.Exceptions) > 0 || in.Master == nil:
		return WritePlan{}, refused(RefuseAttendeeChange, reasonOneOccurrence)
	}
	return pl.single(master, in)
}

// single plans the save of a meeting that is one row (master nil: a new
// one), its rule included, by design §7.2's table: a CANCEL to the guests
// removed, a REQUEST to those who stay when something they see changed, a
// REQUEST to those added. When there is nobody to email, or the meeting was
// over and stays so, the plan is the write alone, its guests changed like
// the rest.
//
// SEQUENCE is pcb's, whatever the client sent: the stored one, one more when
// the time, the all-day or the rule changes; a new meeting's is the client's,
// or Defaults.LeastSequence.
// A stored guest keeps their line; the organizer is the calendar's address.
func (pl *planner) single(master *row, in ical.Incoming) (WritePlan, error) {
	c, err := pl.prepared(*in.Master)
	if err != nil {
		return WritePlan{}, err
	}
	var rows []*row
	var stored []guest
	var changed []string
	var moved bool
	seq, hasSeq := sequence(c)
	ends, over := pl.over(lastEnd(c, nil, time.UTC), c)
	if master != nil {
		rows, stored = []*row{master}, pl.storedGuests(master)
		if pl.hasGuest(master.stored) && !sameExclusions(master.stored, c) {
			return WritePlan{}, refused(RefuseAttendeeChange, reasonOneOccurrence)
		}
		changed, moved = visibleChanges(master, c)
		var has bool
		seq, has = sequence(master.stored)
		if moved {
			seq++
		}
		hasSeq = hasSeq || has || seq > 0
		was, wasOver := pl.over(answerEnds(master, nil, time.UTC), master.stored)
		over = over && wasOver
		if was.IsZero() || !ends.IsZero() && was.After(ends) {
			ends = was
		}
	}
	guests, removed, err := pl.guestsAfter(stored, c, in.UID)
	if err != nil {
		return WritePlan{}, err
	}
	stay, added := split(guests)
	if len(added) > 0 {
		if err := pl.knowsSelf(); err != nil {
			return WritePlan{}, err
		}
	}

	// The organizer's line: as stored while nothing the guests know changes.
	var organizer *ical.Property
	if master != nil && len(changed)+len(removed)+len(added) == 0 {
		if p, ok := master.stored.Get("ORGANIZER"); ok {
			organizer = &p
		}
	} else if p, err := pl.organizer(); err != nil {
		return WritePlan{}, err
	} else {
		organizer = &p
	}
	body := in
	we := *in.Master
	we.Comp = meetingLines(c, organizer, guests)
	if hasSeq {
		setSequence(&we.Comp, seq)
	}
	body.Master = &we

	out := WritePlan{Added: addresses(added), Removed: len(removed)}
	for _, g := range guests {
		if !pl.self(g.email) {
			out.Guests++
		}
	}
	if pl.d.Canonical == nil && len(added) > 0 {
		for _, email := range slices.Concat(addresses(stored), addresses(added), pl.d.Addresses) {
			if email = strings.ToLower(email); !slices.Contains(out.Unresolved, email) {
				out.Unresolved = append(out.Unresolved, email)
			}
		}
	}

	var groups []InviteGroup
	if !over {
		// One who stays under another spelling is not told they are out.
		gone := slices.DeleteFunc(pl.emailed(removed), func(g guest) bool {
			return slices.ContainsFunc(guests, g.is)
		})
		if len(gone) > 0 { // of the meeting as they know it
			was, _ := sequence(master.stored)
			groups = append(groups, InviteGroup{Kind: mail.KindCancel, To: addresses(gone),
				Events: []ical.Component{meetingOf(master.stored, *organizer, gone, was)}})
		}
		request := func(kind mail.InviteKind, to []guest, fields []mail.Field) error {
			if len(to) == 0 {
				return nil
			}
			answered, err := pl.withAnswers(master, guests, moved)
			if err != nil {
				return err
			}
			groups = append(groups, InviteGroup{Kind: kind, Update: kind == mail.KindUpdate, To: addresses(to), Changed: fields,
				Events: []ical.Component{meetingOf(we.Comp, *organizer, answered, seq)}})
			return nil
		}
		updated := pl.emailed(stay)
		if len(changed) == 0 { // nothing new to them, but for those who missed an email
			updated = slices.DeleteFunc(updated, func(g guest) bool {
				return len(gone)+len(pl.emailed(added)) == 0 || !pl.missed(g)
			})
		}
		if err := request(mail.KindUpdate, updated, fieldsOf(changed)); err != nil {
			return WritePlan{}, err
		}
		if err := request(mail.KindInvitation, pl.emailed(added), nil); err != nil {
			return WritePlan{}, err
		}
	}

	// The write is planned whatever is told: one that is refused is refused
	// before anybody is.
	pl.meeting, pl.asked = true, !over
	write := body
	if len(groups) > 0 {
		setSequence(&we.Comp, seq)
		if master == nil {
			bare := we
			bare.Comp = meetingLines(we.Comp, organizer, nil)
			write.Master = &bare
		}
	}
	p, err := pl.mirror(rows, write)
	if err != nil {
		return WritePlan{}, err
	}
	out.Created, out.Notes = p.Created, p.Notes
	if len(groups) == 0 {
		out.Ops = p.Ops
		return out, nil
	}
	out.Invite = &InviteWrite{Groups: groups, Body: body, Ends: ends}
	if master == nil {
		out.Invite.Before = p.Ops
		return out, nil
	}
	list, _, err := master.rowFields()
	if err != nil {
		return WritePlan{}, err
	}
	out.Invite.Statuses = make(map[string]int, len(list))
	for _, a := range list {
		out.Invite.Statuses[a.Token] = a.Status
	}
	return out, nil
}

// missed reports whether g is one of Defaults.NotTold.
func (pl *planner) missed(g guest) bool {
	return slices.ContainsFunc(pl.d.NotTold, func(email string) bool {
		key, _ := pl.canonical(email)
		return strings.EqualFold(email, g.email) || key == g.key
	})
}

// over is when the meeting c, whose last occurrence ends at ends (zero: no
// end), is over, and whether it is: changing or deleting it then tells
// nobody (design §7.2). An all-day one, whose end is read at midnight UTC,
// is over 12 hours later, when its day is over everywhere.
func (pl *planner) over(ends time.Time, c ical.Component) (time.Time, bool) {
	if ends.IsZero() {
		return ends, false
	}
	if start, ok := c.Get("DTSTART"); ok && len(strings.TrimSpace(start.Value)) == len(time.DateOnly)-2 {
		ends = ends.Add(12 * time.Hour)
	}
	return ends, !ends.After(pl.d.Now)
}

// visibleChanges are ical.VisibleChanges of c over r's stored event,
// normalised as c is (sameButAlarms): a rule another client stored in a form
// pcb rewrites has not changed.
func visibleChanges(r *row, c ical.Component) ([]string, bool) {
	stored, ok := ical.Normalised(r.stored)
	if !ok {
		stored = r.stored
	}
	return ical.VisibleChanges(stored, c)
}

// sameExclusions reports whether c excludes the occurrences stored does.
func sameExclusions(stored, c ical.Component) bool {
	as := withoutLines(stored, "EXDATE")
	for _, p := range c.Props() {
		if strings.EqualFold(p.Name, "EXDATE") {
			as.Items = append(as.Items, ical.Item{Prop: p})
		}
	}
	return !ical.IsSharedSignedChange(stored, as)
}

// fieldsOf is what the update's email says changed, in its order: nothing
// for the conference, which it has no word for.
func fieldsOf(changed []string) []mail.Field {
	var out []mail.Field
	for _, f := range []struct {
		field mail.Field
		names []string
	}{
		{mail.FieldTitle, []string{"SUMMARY"}},
		{mail.FieldTime, []string{"DTSTART", "DTEND", "RRULE"}},
		{mail.FieldLocation, []string{"LOCATION"}},
		{mail.FieldDescription, []string{"DESCRIPTION"}},
	} {
		if slices.ContainsFunc(f.names, func(n string) bool { return slices.Contains(changed, n) }) {
			out = append(out, f.field)
		}
	}
	return out
}

// canonical is email's canonical form, lower-cased; ok is false when
// Defaults.Canonical does not know it, and the lower-case address stands in.
func (pl *planner) canonical(email string) (key string, ok bool) {
	email = strings.ToLower(email)
	if pl.d.Canonical == nil {
		return email, true
	}
	if c := pl.d.Canonical(email); c != "" {
		return strings.ToLower(c), true
	}
	return email, false
}

// self reports whether email is the account's own, in any spelling: Proton
// canonicalises the account's addresses as it does a guest's.
func (pl *planner) self(email string) bool {
	key, _ := pl.canonical(email)
	return pl.mine(email) || pl.mine(key) || slices.ContainsFunc(pl.d.Addresses, func(own string) bool {
		k, _ := pl.canonical(own)
		return k == key
	})
}

// knowsSelf is a fault when an added guest could be the account itself under
// another spelling: its addresses, or the canonical form of one, are not
// known.
func (pl *planner) knowsSelf() error {
	if len(pl.d.Addresses) == 0 {
		return errors.New("planning a write: the account's addresses are unknown")
	}
	for _, own := range pl.d.Addresses {
		if _, known := pl.canonical(own); !known {
			return errors.New("planning a write: the canonical form of an address of the account is unknown")
		}
	}
	return nil
}

// hasGuest reports whether c has an ATTENDEE besides the account.
func (pl *planner) hasGuest(c ical.Component) bool {
	return slices.ContainsFunc(c.Props(), func(p ical.Property) bool {
		return strings.EqualFold(p.Name, "ATTENDEE") && !pl.self(calAddress(p.Value))
	})
}

// withoutSelf is in without the account's own ATTENDEE lines, but for those
// the rows hold: a new exception's are its series'.
func (pl *planner) withoutSelf(master *row, exceptions map[int64]*row, in ical.Incoming) ical.Incoming {
	strip := func(we ical.WriteEvent, r *row) ical.WriteEvent {
		kept := we.Comp.Items[:0:0]
		for _, it := range we.Comp.Items {
			if it.Comp == nil && strings.EqualFold(it.Prop.Name, "ATTENDEE") {
				if r == nil {
					continue
				}
				if _, stored := attendeeLine(r.stored, calAddress(it.Prop.Value)); !stored {
					continue
				}
			}
			kept = append(kept, it)
		}
		we.Comp.Items = kept
		return we
	}
	if in.Master != nil {
		we := strip(*in.Master, master)
		in.Master = &we
	}
	all := make(map[int64]ical.WriteEvent, len(in.Exceptions))
	for rid, we := range in.Exceptions {
		r := exceptions[rid]
		if r == nil {
			r = master
		}
		all[rid] = strip(we, r)
	}
	in.Exceptions = all
	return in
}

// storedGuests are r's ATTENDEE lines, the account's own included.
func (pl *planner) storedGuests(r *row) []guest {
	var out []guest
	for _, p := range r.stored.Props() {
		if strings.EqualFold(p.Name, "ATTENDEE") {
			email := calAddress(p.Value)
			key, _ := pl.canonical(email)
			out = append(out, guest{line: p, email: email, key: key})
		}
	}
	return out
}

// guestsAfter are the guests of c, the save of a meeting with the guests
// stored, in c's order, and the stored ones it removes. A guest is known by
// their address, then by its canonical form: a stored one keeps their line,
// an added one named twice counts once, and the account is no guest. uid is
// the event's, for the added guests' tokens.
func (pl *planner) guestsAfter(stored []guest, c ical.Component, uid string) (guests, removed []guest, err error) {
	kept := make([]bool, len(stored))
	for _, p := range c.Props() {
		if !strings.EqualFold(p.Name, "ATTENDEE") {
			continue
		}
		email := calAddress(p.Value)
		key, known := pl.canonical(email)
		i := slices.IndexFunc(stored, func(g guest) bool { return strings.EqualFold(g.email, email) })
		if i < 0 {
			i = slices.IndexFunc(stored, func(g guest) bool { return g.key == key })
		}
		if i >= 0 {
			if !kept[i] {
				kept[i] = true
				guests = append(guests, stored[i])
			}
			continue
		}
		if pl.self(email) || slices.ContainsFunc(guests, func(g guest) bool { return g.key == key }) {
			continue
		}
		if at := strings.LastIndexByte(email, '@'); at < 1 || at == len(email)-1 || strings.ContainsAny(email, " \t<>,;\"") {
			return nil, nil, refused(RefuseAttendeeChange, reasonGuestAddress)
		}
		if !known {
			return nil, nil, errors.New("planning a write: an added guest's canonical address is unknown")
		}
		guests = append(guests, guest{line: addedLine(p, email, mail.AttendeeToken(uid, key)), email: email, key: key, added: true})
	}
	for i, g := range stored {
		if !kept[i] {
			removed = append(removed, g)
		}
	}
	return guests, removed, nil
}

// addedLine is the ATTENDEE line of a guest the client added as p: optional
// when it says so, else required.
func addedLine(p ical.Property, email, token string) ical.Property {
	name, _ := p.Param("CN")
	if strings.TrimSpace(name) == "" {
		name = email
	}
	role, _ := p.Param("ROLE")
	if role = strings.ToUpper(strings.TrimSpace(role)); role != "OPT-PARTICIPANT" {
		role = "REQ-PARTICIPANT"
	}
	out := ical.Property{Name: "ATTENDEE", Value: "mailto:" + email}.
		WithParam("CN", paramValue(name)).WithParam("ROLE", role).WithParam("RSVP", "TRUE").WithParam("X-PM-TOKEN", token)
	if agent := scheduleAgent(p); agent != "" {
		out = out.WithParam("SCHEDULE-AGENT", agent)
	}
	return out
}

// paramValue is v as a parameter's value (RFC 5545 §3.2): no control
// character, no double quote, and quoted when it needs to be.
func paramValue(v string) string {
	v = strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f:
			return -1
		case r == '"':
			return '\''
		}
		return r
	}, v)
	if strings.ContainsAny(v, ":;,") {
		return `"` + v + `"`
	}
	return v
}

// organizer is the ORGANIZER of the account's meetings: the calendar's
// address, under its display name.
func (pl *planner) organizer() (ical.Property, error) {
	a := pl.d.Organizer
	if a.Email == "" {
		return ical.Property{}, errors.New("planning a write: the calendar's address is unknown")
	}
	name := a.DisplayName
	if strings.TrimSpace(name) == "" {
		name = a.Email
	}
	return ical.Property{Name: "ORGANIZER", Value: "mailto:" + a.Email}.WithParam("CN", paramValue(name)), nil
}

// split tells the guests who stay from those added.
func split(guests []guest) (stay, added []guest) {
	for _, g := range guests {
		if g.added {
			added = append(added, g)
		} else {
			stay = append(stay, g)
		}
	}
	return stay, added
}

// emailed are those of guests pcb emails, each once: not the account, nor a
// silent one.
func (pl *planner) emailed(guests []guest) []guest {
	var out []guest
	for _, g := range guests {
		if !g.silent() && !pl.self(g.email) && !slices.ContainsFunc(out, g.is) {
			out = append(out, g)
		}
	}
	return out
}

func addresses(guests []guest) []string {
	out := make([]string, len(guests))
	for i, g := range guests {
		out[i] = g.email
	}
	return out
}

// withAnswers are guests with their answers so far on their lines, as an
// email gives them: PARTSTAT from master's statuses, NEEDS-ACTION once the
// meeting moved.
func (pl *planner) withAnswers(master *row, guests []guest, moved bool) ([]guest, error) {
	statuses := map[string]string{} // PARTSTAT by token
	if master != nil {
		list, _, err := master.rowFields()
		if err != nil {
			return nil, err
		}
		for _, a := range list {
			statuses[a.Token], _ = ical.Partstat(a.Status)
		}
	}
	out := slices.Clone(guests)
	for i, g := range out {
		answer := partstatOf(g.line)
		if token, ok := g.line.Param("X-PM-TOKEN"); ok {
			if name := statuses[token]; name != "" {
				answer = name
			}
		}
		if moved {
			answer = "NEEDS-ACTION"
		}
		out[i].line = g.line.WithParam("PARTSTAT", answer)
	}
	return out, nil
}

// meetingOf is meetingLines with SEQUENCE seq.
func meetingOf(c ical.Component, organizer ical.Property, guests []guest, seq int) ical.Component {
	out := meetingLines(c, &organizer, guests)
	setSequence(&out, seq)
	return out
}

// meetingLines is c with this organizer (nil: none) and these guests in
// place of its own.
func meetingLines(c ical.Component, organizer *ical.Property, guests []guest) ical.Component {
	out := withoutLines(c, "ORGANIZER", "ATTENDEE")
	if organizer != nil {
		out.Items = append(out.Items, ical.Item{Prop: *organizer})
	}
	for _, g := range guests {
		out.Items = append(out.Items, ical.Item{Prop: g.line})
	}
	return out
}

// withoutLines is a copy of c without its properties called one of names.
func withoutLines(c ical.Component, names ...string) ical.Component {
	out := c.Clone()
	out.Items = slices.DeleteFunc(out.Items, func(it ical.Item) bool {
		return it.Comp == nil && slices.Contains(names, strings.ToUpper(it.Prop.Name))
	})
	return out
}

// newStatuses are the statuses of c's guests on a new row: no answer yet.
func newStatuses(c ical.Component) events.AttendeeList {
	var out events.AttendeeList
	for _, p := range c.Props() {
		if token, ok := p.Param("X-PM-TOKEN"); ok && strings.EqualFold(p.Name, "ATTENDEE") {
			out = append(out, events.Attendee{Token: token})
		}
	}
	return out
}

// guestFields are what an update of row r to the meeting c sends beside its
// parts: the statuses, from the row's list (the guests removed left out, the
// added ones not answered yet, every answer back to none when the meeting
// moves and its guests are asked again: planner.asked; but for one given since
// they were told, Defaults.Statuses), and the addresses of the guests removed
// and of those added. One of whom a line stays, known by its token, is not
// removed.
func (pl *planner) guestFields(r *row, c ical.Component, list events.AttendeeList) (statuses events.AttendeeList, removed, added []string) {
	stays, gone := map[string]bool{}, map[string]bool{}
	for _, a := range newStatuses(c) {
		stays[a.Token] = true
	}
	for _, p := range r.stored.Props() {
		email := calAddress(p.Value)
		if !strings.EqualFold(p.Name, "ATTENDEE") {
			continue
		}
		token, hasToken := p.Param("X-PM-TOKEN")
		if _, kept := attendeeLine(c, email); kept || token != "" && stays[token] {
			continue
		}
		if hasToken {
			gone[token] = true
		}
		if !pl.self(email) {
			removed = append(removed, email)
		}
	}
	_, moved := visibleChanges(r, c)
	var out events.AttendeeList
	for _, a := range list {
		if gone[a.Token] {
			continue
		}
		if was, known := pl.d.Statuses[a.Token]; moved && pl.asked && (pl.d.Statuses == nil || known && was == a.Status) {
			a.Status = 0
		}
		out = append(out, a)
	}
	for _, p := range c.Props() {
		email := calAddress(p.Value)
		token, ok := p.Param("X-PM-TOKEN")
		if !ok || !strings.EqualFold(p.Name, "ATTENDEE") {
			continue
		}
		if _, stored := attendeeLine(r.stored, email); stored || slices.ContainsFunc(out, func(o events.Attendee) bool { return o.Token == token }) {
			continue
		}
		out = append(out, events.Attendee{Token: token})
		added = append(added, email)
	}
	return out, removed, added
}

// protonGuests are those of the guests added to row r who have a Proton
// address (Defaults.GuestKey), each with the event's key.
func (pl *planner) protonGuests(r *row, added []string) ([]events.AddedAttendee, error) {
	if pl.d.GuestKey == nil {
		return nil, nil
	}
	var out []events.AddedAttendee
	for _, email := range added {
		key := pl.d.GuestKey(email)
		if key == nil {
			continue
		}
		shared, _, err := r.Event.SessionKeys()
		if err != nil {
			return nil, refused(RefuseUntrustedKey, "the event's session key is not proven ours")
		}
		packet, err := cards.SessionKeyPacket(shared, key)
		if err != nil {
			return nil, err
		}
		out = append(out, events.AddedAttendee{Email: email, AddressKeyPacket: packet})
	}
	return out, nil
}
