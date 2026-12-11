package service

// The write planner (Task 7a): given a UID's rows, opened and checked, and a
// client's parsed PUT body, it decides the exact operations of the one Sync
// call that writes it, sealed, or refuses with a *WriteRefusal (CalDAV 403
// with a pcb precondition). It does no I/O and reads no clock: the write time
// and the keys come in through Defaults. The executor (write.go) refreshes the
// rows, evaluates the precondition, calls Plan or PlanDelete, sends the ops in
// one Sync call and reads the result back.

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// The pcb precondition names of a *WriteRefusal (CalDAV: 403 with
// <pcb:name xmlns:pcb="urn:pcb">). A refusal of the iCalendar codec keeps its
// own code under the same prefix: "pcb:" + ical.RefusalCode (for instance
// pcb:unsupported-recurrence, pcb:misrouted-stored-line).
const (
	// RefusePlaceholder: a row of the event renders as a placeholder (it
	// does not decrypt or parse, or the calendar's keys failed; ruling
	// M3-R4). The service's state decides, never an X-PCB-PLACEHOLDER line.
	RefusePlaceholder = "pcb:placeholder"
	// RefuseUndecryptable: a part of a row does not decrypt (a personal part
	// Open skipped), although the row renders.
	RefuseUndecryptable = "pcb:undecryptable"
	// RefuseNotOurs: a part is authored by an address that is not ours
	// (ruling M4-R18): we never re-sign or re-encrypt another author's
	// content.
	RefuseNotOurs = "pcb:not-ours"
	// RefuseUnverified: a part of ours is unsigned or its signature does not
	// verify, whatever its kind (rulings M4-R18, M4-R19).
	RefuseUnverified = "pcb:unverified"
	// RefuseInvitation: the event is someone else's invitation (design
	// §6.1, invitedBy: its ORGANIZER is set and is not one of the
	// account's addresses and it has an ATTENDEE, or a row carries an
	// AddressKeyPacket, research B.3), and
	// the change is more than its alarms (and, with the answers switch on,
	// the account's own PARTSTAT: design §6.3); or the request deletes it.
	RefuseInvitation = "pcb:invitation"
	// RefuseInvitationOccurrence: with the answers switch on, an answer to
	// one occurrence of a recurring invitation (design §6.3): an exception
	// row's PARTSTAT changed to something but the series' answer, or a new
	// exception that is its occurrence but for PARTSTAT. Phase 2 answers
	// whole series only, as Proton's web app does.
	RefuseInvitationOccurrence = "pcb:invitation-occurrence"
	// RefuseUntrustedKey: a row's session key is not proven ours
	// (cards.ErrUntrustedSessionKey, rulings M4-R14, M4-R19), or a row's
	// UID column is not the event's (the proof binds to the UID Open read).
	// The executor's key-packet pinning (M4-R17) uses it too.
	RefuseUntrustedKey = "pcb:untrusted-key"
	// RefuseAttendeeChange: the body adds or removes an attendee, a new
	// event carries attendees, or a new exception has another attendee set
	// than its master (invitations are out of scope; ruling M4-R28).
	RefuseAttendeeChange = "pcb:attendee-change"
	// RefuseUnsupportedChange: a change v1 cannot write: one needing a
	// session key the row lacks (cards.ErrNeedsNewSessionKey, rulings
	// M4-R13, M4-R15), an event without its master, rows Proton should not
	// hold (two exception rows for one occurrence, two parts of one kind).
	RefuseUnsupportedChange = "pcb:unsupported-change"
	// RefuseMisrouted is ical.MisroutedStoredLine's name, and
	// cards.ErrMisroutedProperty's (ruling M4-R16, M4-R19): a signed part
	// would carry a property that belongs in an encrypted part.
	RefuseMisrouted = "pcb:" + string(ical.MisroutedStoredLine)
	// RefusePersonalPart: a row of the event holds a personal part, which an
	// update never re-sends (M4-R29); what Proton does to a part left out is
	// live check L.4 #10, so the update is refused until it passes
	// (write-I3). A delete is not.
	RefusePersonalPart = "pcb:personal-part"
)

// WriteRefusal is a write the bridge refuses (CalDAV 403). Code is a pcb
// precondition name (the Refuse* constants, or "pcb:" + an ical refusal
// code). Reason is short and fixed: it names rules and properties, never
// event content, Proton's text or key material.
type WriteRefusal struct {
	Code   string
	Reason string
}

func (r *WriteRefusal) Error() string { return "write refused (" + r.Code + "): " + r.Reason }

func refused(code, reason string) *WriteRefusal { return &WriteRefusal{Code: code, Reason: reason} }

// asRefusal maps a refusal of the codec or of sealing to a *WriteRefusal and
// returns any other error as it is (a fault, not a refusal).
func asRefusal(err error) error {
	var r *ical.Refusal
	switch {
	case err == nil:
		return nil
	case errors.As(err, &r):
		return refused("pcb:"+string(r.Code), r.Reason)
	case errors.Is(err, cards.ErrMisroutedProperty):
		return refused(RefuseMisrouted, "a signed part would hold a property that belongs in an encrypted part")
	case errors.Is(err, cards.ErrUntrustedSessionKey):
		return refused(RefuseUntrustedKey, "the event's session key is not proven ours")
	case errors.Is(err, cards.ErrNeedsNewSessionKey):
		return refused(RefuseUnsupportedChange, "the change needs a session key the event does not have")
	}
	return err
}

// GroupKeys are the keys a group opens with, as the render uses them.
// Calendar is the calendar's keyring, nil when its keys did not unlock
// (every row is then a placeholder). Addresses are our address keyrings by
// address ID; Own returns our keyring for an email that is one of our
// addresses, nil otherwise.
type GroupKeys struct {
	Calendar  *crypto.KeyRing
	Addresses map[string]*crypto.KeyRing
	Own       func(email string) *crypto.KeyRing
}

// GroupRow is one row of a group: the cached row, its opened event and
// whether the service renders it as a placeholder.
type GroupRow struct {
	cache.StoredRow
	// Event is the row opened (cards.Open); zero for a placeholder.
	Event cards.Event
	// Placeholder: the row renders as a placeholder (ruling M3-R4): the
	// calendar's keys failed, a part does not decrypt, the parts do not
	// merge, or the row's Notifications do not read.
	Placeholder bool
}

// Group is the rows of one UID in one calendar, in the cache's order
// (master first, then by recurrence ID, then by row ID), opened. A create
// plans against a Group with the body's UID and no rows.
type Group struct {
	UID  string
	Rows []GroupRow
}

// OpenGroup opens every row of g as the render does (decryptRow): a row the
// render would serve as a placeholder is marked so.
func OpenGroup(g cache.Group, k GroupKeys) Group {
	out := Group{UID: g.UID, Rows: make([]GroupRow, len(g.Rows))}
	for i, row := range g.Rows {
		ev, ok := openRow(row, k)
		out.Rows[i] = GroupRow{StoredRow: row, Event: ev, Placeholder: !ok}
	}
	return out
}

func openRow(row cache.StoredRow, k GroupKeys) (cards.Event, bool) {
	if k.Calendar == nil {
		return cards.Event{}, false
	}
	ev, err := cards.Open(row.Raw, k.Calendar, k.Addresses, k.Own)
	if err != nil {
		return cards.Event{}, false
	}
	if _, err := ical.MergeEvent(texts(ev.Parts)); err != nil {
		return cards.Event{}, false
	}
	if _, err := ical.Alarms(ev.Notifications, nil, row.FullDay); err != nil {
		return cards.Event{}, false
	}
	return ev, true
}

func texts(parts []cards.Part) [][]byte {
	out := make([][]byte, len(parts))
	for i, p := range parts {
		out[i] = p.Text
	}
	return out
}

// Defaults are the calendar's inputs to a plan: its default notifications
// (part-day and full-day, the rendered set of a row whose Notifications are
// null), the keys that seal (Signer, the primary key of our member's address
// alone in its ring; CalendarPrimary, the primary calendar key alone in its
// ring, the recipient of a create's key packets), the write time (ruling
// M4-R8's DTSTAMP) and the account's addresses (Own, which tells an
// invitation, design §6.1).
type Defaults struct {
	PartDay, FullDay        []ical.Notification
	Signer, CalendarPrimary *crypto.KeyRing
	Now                     time.Time
	// Own reports whether an email is one of the account's addresses
	// (Local.ownAddresses); required.
	Own func(email string) bool
	// Answers: the account's own PARTSTAT on an invitation is an answer
	// (design §6.3). Set when the account's answers switch is on and the
	// request came on its per-account URL (writeDefaults, ruling S4); off,
	// that PARTSTAT is ignored as in phase 1.
	Answers bool
}

func (d Defaults) notifications(allDay bool) []ical.Notification {
	if allDay {
		return d.FullDay
	}
	return d.PartDay
}

// WritePlan is what one write sends: the operations of one Sync call, master
// first, then the exceptions by recurrence ID (updates and creates), then the
// deletes. Ops is empty when the body changes nothing: nothing is sent.
// Created says the event is new (CalDAV 201). Notes are what the plan
// accepted and normalised, for a debug log: fixed strings, no content.
//
// Personal is an invitation's alarm changes (design §6.1), one PUT
// …/personal per row whose alarms change, in the rows' order (master
// first); when it is set, Ops is empty: an invitation's parts are never
// sent. Answer is the account's answer to an invitation (design §6.3),
// beside its alarm changes, if any, which are written as the client sent
// them; Ops is empty then too.
type WritePlan struct {
	Ops      []events.Op
	Created  bool
	Notes    []string
	Personal []PersonalWrite
	Answer   *AnswerWrite
}

// PersonalWrite is one row's new alarms, written alone (events.PutPersonal)
// in the calendar the write is for. Color is the row's, re-sent unchanged
// (rowColor: null when the row has none).
type PersonalWrite struct {
	EventID       string
	Notifications events.NotificationList
	Color         events.Optional[string]
}

// Notes of a plan besides ParseWrite's.
const (
	noteStamp  = "DTSTAMP set to the write time"
	noteEnd    = "DTEND defaulted"
	noteAlarms = "unsupported VALARMs dropped"
)

// row is a group row as the planner reads it.
type row struct {
	*GroupRow
	parts  map[ical.PartKind][]byte // the parts Patch reads (no personal part)
	stored ical.Component           // the parts merged, as rendered before alarms and row data
	meta   rowMeta
}

// rowMeta is what the planner reads from the row as received: the columns
// cards.Open does not return. Only UID is typed (Open read it as a string);
// the others stay raw, so that a shape the render never reads (an
// IsOrganizer of another type, say) neither makes the row unreadable nor
// blocks a delete. They are interpreted only when re-sent, and a value that
// cannot be is a fault (rowFields), not a refusal.
type rowMeta struct {
	UID                                      string
	AddressKeyPacket, IsOrganizer, Attendees json.RawMessage
}

// addressKeyPacket reports whether a row's raw AddressKeyPacket wraps its
// key to one of our addresses (an auto-added invitation, research B.3):
// anything but absent, null or "" counts.
func addressKeyPacket(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", `""`:
		return false
	}
	return true
}

// invitedBy is the invitation rule (design §6.1), the one definition the
// writes (invitationRow, claimsInvitation) and the agents' view
// (invitationOf) share: an event is someone else's invitation when its
// ORGANIZER is set, is not one of own's addresses, and the event has at
// least one ATTENDEE. organizer is the ORGANIZER's value ("" when absent;
// the mailto: scheme, its case and blanks do not count), attendees whether
// the event has an ATTENDEE. An ORGANIZER alone is not an invitation: an
// .ics imported from a ticketing or booking site names a noreply@ organizer
// and stays the account's own event. It returns the organizer's address
// when the event is an invitation. A row carrying an AddressKeyPacket is
// one too, whatever this says (invitationRow; the view has no row).
func invitedBy(organizer string, attendees bool, own func(string) bool) (string, bool) {
	email := calAddress(organizer)
	if email == "" || !attendees || own(email) {
		return "", false
	}
	return email, true
}

// calAddress is an ORGANIZER's or ATTENDEE's address: its value trimmed,
// without its mailto: scheme (any case).
func calAddress(v string) string {
	email := strings.TrimSpace(v)
	if len(email) >= 7 && strings.EqualFold(email[:7], "mailto:") {
		email = strings.TrimSpace(email[7:])
	}
	return email
}

// invitationComp is invitedBy on c, a VEVENT: its ORGANIZER, and its
// ATTENDEE lines or, when it has none, those of fallback (an exception of
// a body judged with its master's; nil: none).
func invitationComp(c ical.Component, fallback *ical.Component, own func(string) bool) bool {
	organizer, _ := c.Get("ORGANIZER")
	_, attendees := c.Get("ATTENDEE")
	if !attendees && fallback != nil {
		_, attendees = fallback.Get("ATTENDEE")
	}
	_, ok := invitedBy(organizer.Value, attendees, own)
	return ok
}

// invitationRow reports whether a row, its raw AddressKeyPacket given, is
// someone else's invitation: it carries an AddressKeyPacket, or it opens
// and its parts make it one by invitedBy (design §6.1: an invitation
// answered in Proton's web app has no AddressKeyPacket left). A row that
// does not open is told by its AddressKeyPacket alone.
func invitationRow(gr *GroupRow, packet json.RawMessage, own func(string) bool) bool {
	if addressKeyPacket(packet) {
		return true
	}
	if gr.Placeholder || len(gr.Event.Parts) == 0 {
		return false
	}
	merged, err := ical.MergeEvent(texts(gr.Event.Parts))
	return err == nil && invitationComp(merged, nil, own)
}

// invitationNoise are what a client changes on every save of an invitation
// without meaning a change (design §6.1): Thunderbird stamps DTSTAMP and
// LAST-MODIFIED and bumps or adds its X-MOZ-* lines (X-MOZ-GENERATION,
// X-MOZ-LASTACK, X-MOZ-SNOOZE-TIME…). They are ignored on an invitation
// and never stored. The attendees' parameters are ignored too (ical.Patch
// knows an ATTENDEE by its address alone); the account's own PARTSTAT is
// read apart, as an answer, while the answers switch is on (design §6.3,
// planner.answer), and ignored while it is off (design §6.2).
var invitationNoise = struct {
	names  map[string]bool
	prefix string
}{names: map[string]bool{"DTSTAMP": true, "LAST-MODIFIED": true}, prefix: "X-MOZ-"}

// isInvitationNoise reports whether property name (any case) is noise on
// an invitation.
func isInvitationNoise(name string) bool {
	name = strings.ToUpper(name)
	return invitationNoise.names[name] || strings.HasPrefix(name, invitationNoise.prefix)
}

// reasonInvitation is the refusal of any change of an invitation but its
// alarms.
const reasonInvitation = "only the alarms of an invitation can change"

// checkGroup applies the group rules before any planning (rulings M4-R18,
// M4-R19, constraints): a row that is a placeholder, of another UID, with a
// part that did not decrypt, two parts of one kind, or two exception rows
// for one occurrence is refused. It reports whether the group is someone
// else's invitation (invitationRow, any row). An invitation's parts are
// never sent (only its alarms are, PUT …/personal), so the checks of what
// a write re-signs do not apply to it; for any other event, a part not
// authored by us or a part of ours that is not verified (unsigned parts of
// every kind included, unlike the render's unverifiedParts), and a
// personal part (write-I3: never re-sent, live check L.4 #10) are refused.
func checkGroup(g Group, own func(string) bool) ([]*row, bool, error) {
	out := make([]*row, len(g.Rows))
	metas := make([]rowMeta, len(g.Rows))
	inv := false
	for i := range g.Rows {
		gr := &g.Rows[i]
		if gr.Placeholder {
			return nil, false, refused(RefusePlaceholder, "the event does not decrypt or cannot be read")
		}
		if err := json.Unmarshal(gr.Raw, &metas[i]); err != nil { // Open read it: a Group built otherwise
			return nil, false, errors.New("planning a write: a row is not an event row")
		}
		inv = inv || invitationRow(gr, metas[i].AddressKeyPacket, own)
	}
	seen := map[int64]bool{}
	for i := range g.Rows {
		gr, meta := &g.Rows[i], metas[i]
		switch {
		case meta.UID != g.UID:
			// The key proof binds to the row's UID (ical.ProvesKey): it
			// must be the event's (Task 4 re-review 3).
			return nil, false, refused(RefuseUntrustedKey, "a row of the event has another UID")
		case gr.Event.SkippedParts > 0:
			return nil, false, refused(RefuseUndecryptable, "a part of the event does not decrypt")
		}
		r := &row{GroupRow: gr, parts: map[ical.PartKind][]byte{}, meta: meta}
		for _, p := range gr.Event.Parts {
			switch {
			case inv && p.Kind == cards.Personal:
				continue // neither compared nor sent: PUT …/personal replaces the alarms
			case inv:
			case !p.Own:
				return nil, false, refused(RefuseNotOurs, "a part of the event is authored by an address that is not ours")
			case !p.Signed || !p.Verified:
				return nil, false, refused(RefuseUnverified, "a part of the event is unsigned or its signature does not verify")
			case p.Kind == cards.Personal:
				return nil, false, refused(RefusePersonalPart, "this event has per-user data pcb cannot rewrite yet")
			}
			k := ical.PartKind(p.Kind)
			if _, dup := r.parts[k]; dup {
				return nil, false, refused(RefuseUnsupportedChange, "a row of the event holds two parts of one kind")
			}
			r.parts[k] = p.Text
		}
		stored, err := ical.MergeEvent(texts(gr.Event.Parts))
		if err != nil { // OpenGroup merged them: a Group built otherwise
			return nil, false, refused(RefusePlaceholder, "the event does not decrypt or cannot be read")
		}
		r.stored = stored
		if rid := gr.RecurrenceID; rid != nil {
			if seen[*rid] {
				return nil, false, refused(RefuseUnsupportedChange, "two rows of the event are exceptions for one occurrence")
			}
			seen[*rid] = true
		}
		out[i] = r
	}
	return out, inv, nil
}

// PlanDelete plans the DELETE of the whole object: every row of the group,
// in one call (deleting a master alone would orphan its exceptions,
// research E.2). A delete re-signs and re-encrypts nothing, so the trust
// checks of a PUT (placeholder, undecryptable, unverified, not ours) do not
// apply: one can delete an event one cannot read (ruling M4-R27). Someone
// else's invitation is still refused, whatever its key packets (design
// §6.1): a row with an AddressKeyPacket, read from the row as received
// (that field alone, whatever the others hold) whether it opens or not, or
// a row that opens and is an invitation by invitedBy (an ORGANIZER that
// is not one of own's addresses, and an ATTENDEE). A row that is not a
// JSON object, which the cache never holds, an empty group (the executor
// answers 404 first) and no own are faults.
func PlanDelete(current Group, own func(string) bool) (WritePlan, error) {
	switch {
	case len(current.Rows) == 0:
		return WritePlan{}, errors.New("planning a delete: the event has no rows")
	case own == nil:
		return WritePlan{}, errors.New("planning a delete: the account's addresses are unknown")
	}
	p := WritePlan{Ops: make([]events.Op, len(current.Rows))}
	for i := range current.Rows {
		r := &current.Rows[i]
		var meta struct{ AddressKeyPacket json.RawMessage }
		switch {
		case json.Unmarshal(r.Raw, &meta) != nil:
			return WritePlan{}, errors.New("planning a delete: a row is not an event row")
		case invitationRow(r, meta.AddressKeyPacket, own):
			return WritePlan{}, refused(RefuseInvitation, "the event is an invitation from someone else")
		}
		p.Ops[i] = events.Op{Delete: &events.Delete{ID: r.ID}}
	}
	return p, nil
}

// Plan plans a PUT of in over current, the rows of in's UID (none for a
// create), with the calendar's defaults d. The group checks come first
// (checkGroup). Someone else's invitation (design §6.1) is planned apart:
// only its alarms change, through PUT …/personal (planner.invitation), and
// a body from ParseLenient need not be in Proton's recurrence write subset.
// Any other plan writes the body: in.Unwritable, if set, refuses it.
// Otherwise the body is mirrored (constraints, research E.2):
//   - no row: the master and its exceptions are created (a body without a
//     master cannot be created);
//   - a master row (the one the render serves when duplicates exist; the
//     others are left alone): the master is updated, an exception row the
//     body still has is updated, one it no longer has is deleted (deleting
//     one occurrence is the master's new EXDATE plus that delete), a new
//     exception is created;
//   - exception rows only (a series whose master is gone, which Thunderbird
//     sends with a faked master that ParseWrite drops, ruling M4-R11): the
//     exception rows are updated or deleted; no master and no new exception
//     is ever created.
//
// Each row is patched in place (ical.Patch) after ruling M4-R8's defaults
// (DTSTAMP the write time, DTEND from DTSTART); an attendee added or removed
// is refused, edits of an existing attendee's parameters are ignored (ruling
// M4-R9), a new exception takes its master's attendees when it has the same
// set and is refused otherwise (ruling M4-R28). SEQUENCE is max(incoming,
// stored), stored+1 when the shared signed content changes and the client
// did not bump it, and an exception's is at least its master's (ruling
// M4-R4). Every master written carries a SEQUENCE, 0 when neither the client
// nor the row has one: Proton refuses an exception of a master whose signed
// part has none (live 2026-11-13, HUMAN-CHECKS 6.3 D7). A master stored
// without one gets SEQUENCE:0 with any write to its series (an exception
// created, updated or deleted), first in the call, its body otherwise
// unchanged; a body that changes nothing still plans nothing. Notifications
// follow the tri-state (research D; never absent on an update, Proton would
// reset the row to null). An update re-sends the row's Color (null when it
// has none), Attendees and IsOrganizer, reuses the row's session keys only
// when SessionKeys trusts both, and carries no key packet; a create mints
// its keys and sends Color null (an exception the master's Color). A row
// whose parts and notifications do not change gets no operation.
func Plan(current Group, in ical.Incoming, d Defaults) (WritePlan, error) {
	if in.UID == "" || in.UID != current.UID {
		return WritePlan{}, errors.New("planning a write: the body's UID is not the event's")
	}
	if d.Now.IsZero() {
		return WritePlan{}, errors.New("planning a write: no write time")
	}
	if d.Own == nil {
		return WritePlan{}, errors.New("planning a write: the account's addresses are unknown")
	}
	rows, inv, err := checkGroup(current, d.Own)
	if err != nil {
		return WritePlan{}, err
	}
	pl := planner{d: d, notes: slices.Clone(in.Notes)}
	master, exceptions := splitRows(rows)
	if inv {
		return pl.invitation(master, exceptions, in)
	}
	if in.Unwritable != nil { // ParseLenient's: this plan writes the body
		return WritePlan{}, asRefusal(in.Unwritable)
	}
	var out WritePlan
	minSeq := 0
	switch {
	case len(rows) == 0:
		if in.Master == nil {
			return WritePlan{}, refused(RefuseUnsupportedChange, "an event cannot be created without its master")
		}
		// A DTSTART off its RRULE is refused when the write introduces it:
		// here a create; below an update changing DTSTART or RRULE.
		if r := ical.StartOffRule(in.Master.Comp); r != nil {
			return WritePlan{}, asRefusal(r)
		}
		seq, op, err := pl.create(*in.Master, 0, nil)
		if err != nil {
			return WritePlan{}, err
		}
		out.Ops, out.Created, minSeq = append(out.Ops, op), true, seq
	case master != nil:
		if in.Master == nil {
			return WritePlan{}, refused(RefuseUnsupportedChange, "the body leaves out the event's master")
		}
		// An update keeping the stored DTSTART and RRULE passes even when
		// the stored series is off its rule (a re-PUT, a title edit).
		if r := ical.StartOffRule(in.Master.Comp); r != nil && !ical.SameRecurrence(master.stored, in.Master.Comp) {
			return WritePlan{}, asRefusal(r)
		}
		seq, op, err := pl.update(master, *in.Master, 0, false)
		if err != nil {
			return WritePlan{}, err
		}
		out.Ops, minSeq = appendOp(out.Ops, op), seq
	case in.Master != nil:
		return WritePlan{}, refused(RefuseUnsupportedChange, "adding a master to exceptions without one is not supported")
	}
	for _, rid := range sortedKeys(in.Exceptions) {
		we := in.Exceptions[rid]
		r := exceptions[rid]
		var op *events.Op
		switch {
		case r != nil:
			_, op, err = pl.update(r, we, minSeq, false)
		case master == nil && len(rows) > 0:
			return WritePlan{}, refused(RefuseUnsupportedChange, "a new exception needs its series' master")
		default:
			var created events.Op
			_, created, err = pl.create(we, minSeq, master)
			op = &created
		}
		if err != nil {
			return WritePlan{}, err
		}
		out.Ops = appendOp(out.Ops, op)
	}
	for _, rid := range sortedKeys(exceptions) {
		if _, kept := in.Exceptions[rid]; !kept {
			out.Ops = append(out.Ops, events.Op{Delete: &events.Delete{ID: exceptions[rid].ID}})
		}
	}
	// A stored master without SEQUENCE gets SEQUENCE:0 with any write to its
	// series, first in the call (Fix 5): Proton refuses an exception of
	// such a master (live D7), and the master's body may be unchanged.
	if master != nil && len(out.Ops) > 0 && !hasSequence(master.stored) && !updates(out.Ops[0], master.ID) {
		_, op, err := pl.update(master, *in.Master, 0, true)
		if err != nil {
			return WritePlan{}, err
		}
		if op != nil {
			out.Ops = append([]events.Op{*op}, out.Ops...)
		}
	}
	out.Notes = pl.notes
	return out, nil
}

// splitRows is the group's master, the one the render serves (rows come in
// order, a later one wins a tie; the others are left alone), and its
// exception rows by recurrence ID.
func splitRows(rows []*row) (master *row, exceptions map[int64]*row) {
	exceptions = map[int64]*row{}
	for _, r := range rows {
		if r.RecurrenceID != nil {
			exceptions[*r.RecurrenceID] = r
			continue
		}
		if master == nil || r.LastEdit >= master.LastEdit {
			master = r
		}
	}
	return master, exceptions
}

// invitation plans a PUT of in over someone else's invitation (design
// §6.1): the body must hold the same rows (the master when the group has
// one, the same exceptions), each equal to its row but for its VALARMs,
// invitationNoise and the attendees' parameters (sameButAlarms); anything
// else is refused (RefuseInvitation). Each row whose alarms change gets a
// PersonalWrite with its new list, as an update computes it (the body's
// device alarms, then the row's email ones; never null), and the row's
// colour (rowColor); the plan has no Ops. With Defaults.Answers, the
// account's own PARTSTAT is an answer (planner.answer, design §6.3), and a
// new exception that is its occurrence but for that PARTSTAT is refused
// RefuseInvitationOccurrence. A body that changes nothing plans nothing.
func (pl *planner) invitation(master *row, exceptions map[int64]*row, in ical.Incoming) (WritePlan, error) {
	other := refused(RefuseInvitation, reasonInvitation)
	if (master == nil) != (in.Master == nil) {
		return WritePlan{}, other
	}
	for rid := range exceptions {
		if _, kept := in.Exceptions[rid]; !kept {
			return WritePlan{}, other
		}
	}
	type pair struct {
		r  *row
		we ical.WriteEvent
	}
	var pairs []pair
	if master != nil {
		pairs = append(pairs, pair{master, *in.Master})
	}
	for _, rid := range sortedKeys(in.Exceptions) {
		r := exceptions[rid]
		if r == nil {
			if pl.d.Answers && master != nil {
				answer, err := pl.occurrenceAnswer(master, in.Master.Comp, in.Exceptions[rid].Comp)
				if err != nil {
					return WritePlan{}, err
				}
				if answer {
					return WritePlan{}, refused(RefuseInvitationOccurrence, reasonOccurrence)
				}
			}
			return WritePlan{}, other
		}
		pairs = append(pairs, pair{r, in.Exceptions[rid]})
	}
	var out WritePlan
	for _, p := range pairs {
		same, err := sameButAlarms(p.r, p.we.Comp)
		if err != nil {
			return WritePlan{}, err
		}
		if !same {
			return WritePlan{}, other
		}
		list, kept, err := pl.notificationList(p.r, pl.alarms(p.we))
		if err != nil {
			return WritePlan{}, err
		}
		if !kept {
			out.Personal = append(out.Personal, PersonalWrite{EventID: p.r.ID, Notifications: list, Color: rowColor(p.r)})
		}
	}
	if pl.d.Answers {
		answer, err := pl.answer(master, exceptions, in)
		if err != nil {
			return WritePlan{}, err
		}
		out.Answer = answer
	}
	out.Notes = pl.notes
	return out, nil
}

// sameButAlarms reports whether c, a client's VEVENT as ParseLenient
// normalised it, means r's stored event but for its VALARMs, its
// invitationNoise and the attendees' parameters. The stored event holds the
// organizer's own iCalendar (Google's, Outlook's…), shapes pcb never
// writes, so it goes through the same normalisation first (ical.Normalised:
// DURATION made DTEND, STATUS:TENTATIVE dropped, an ordinal MONTHLY BYDAY
// with BYSETPOS); it is compared as stored when even that refuses it. Then:
//   - the times and the recurrence (DTSTART, DTEND or DURATION, RRULE,
//     EXDATE, RECURRENCE-ID) by meaning (ical.IsSharedSignedChange: instants
//     and zones, RRULE parts in any order, INTERVAL=1 as absent, EXDATE as a
//     set);
//   - every other line through ical.Patch over r's parts, both sides
//     without those lines and with r's own noise lines, compared byte for
//     byte: Patch never writes a nested component (the VALARMs) and knows
//     an ATTENDEE by its address, and what it normalises in the stored
//     parts counts on neither side.
func sameButAlarms(r *row, c ical.Component) (bool, error) {
	stored, ok := ical.Normalised(r.stored)
	if !ok {
		stored = r.stored
	}
	if ical.IsSharedSignedChange(stored, c) {
		return false, nil
	}
	var noise []ical.Item
	for _, p := range r.stored.Props() {
		if isInvitationNoise(p.Name) {
			noise = append(noise, ical.Item{Prop: p})
		}
	}
	// rest is x without the lines compared by meaning, the noise and its
	// nested components, then r's noise lines.
	rest := func(x ical.Component) ical.Component {
		out := ical.Component{Name: x.Name}
		for _, it := range x.Items {
			if it.Comp != nil || comparedByMeaning[strings.ToUpper(it.Prop.Name)] || isInvitationNoise(it.Prop.Name) {
				continue
			}
			out.Items = append(out.Items, it)
		}
		out.Items = append(out.Items, noise...)
		return out
	}
	want, _, err := ical.Patch(r.parts, rest(stored))
	if err != nil {
		return false, asRefusal(err)
	}
	got, _, err := ical.Patch(r.parts, rest(c))
	if err != nil {
		return false, asRefusal(err)
	}
	if len(got) != len(want) {
		return false, nil
	}
	for k, b := range want {
		if g, ok := got[k]; !ok || !bytes.Equal(g, b) {
			return false, nil
		}
	}
	return true, nil
}

// comparedByMeaning are the properties sameButAlarms compares with
// ical.IsSharedSignedChange rather than line by line.
var comparedByMeaning = map[string]bool{
	"DTSTART": true, "DTEND": true, "DURATION": true, "RRULE": true, "EXDATE": true, "RECURRENCE-ID": true,
}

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

func appendOp(ops []events.Op, op *events.Op) []events.Op {
	if op == nil {
		return ops
	}
	return append(ops, *op)
}

func sortedKeys[V any](m map[int64]V) []int64 {
	keys := make([]int64, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// masterColor is the Color of a new row: null for a new event (master nil),
// its master's for a new exception, so that it looks like the rest of the
// series in Proton's apps (ruling M4-R29).
func masterColor(master *row) events.Optional[string] {
	if master == nil {
		return events.Null[string]()
	}
	return rowColor(master)
}

// rowColor re-sends the row's Color: null when it has none (null on an
// update keeps the row's, research A.2).
func rowColor(r *row) events.Optional[string] {
	if r.Event.Color == "" {
		return events.Null[string]()
	}
	return events.Value(r.Event.Color)
}

type planner struct {
	d     Defaults
	notes []string
}

func (pl *planner) note(s string) {
	if !slices.Contains(pl.notes, s) {
		pl.notes = append(pl.notes, s)
	}
}

// prepared is we's VEVENT with ruling M4-R8's defaults: DTSTAMP the write
// time (UTC) when absent; DTEND, when absent (ParseWrite already made a
// DURATION a DTEND), the next day for an all-day event and DTSTART itself
// for a timed one.
func (pl *planner) prepared(we ical.WriteEvent) (ical.Component, error) {
	c := we.Comp.Clone()
	if _, ok := c.Get("DTSTAMP"); !ok {
		c.Items = append(c.Items, ical.Item{Prop: ical.Property{Name: "DTSTAMP", Value: pl.d.Now.UTC().Format("20060102T150405Z")}})
		pl.note(noteStamp)
	}
	if _, ok := c.Get("DTEND"); !ok {
		start, ok := c.Get("DTSTART")
		if !ok { // ParseWrite refuses a VEVENT without DTSTART
			return ical.Component{}, errors.New("planning a write: an event without DTSTART")
		}
		end := ical.Property{Name: "DTEND", Params: start.Params, Value: start.Value}
		if we.AllDay {
			day, err := time.Parse("20060102", start.Value)
			if err != nil {
				return ical.Component{}, errors.New("planning a write: a malformed all-day DTSTART")
			}
			end.Value = day.AddDate(0, 0, 1).Format("20060102")
		}
		c.Items = append(c.Items, ical.Item{Prop: end})
		pl.note(noteEnd)
	}
	return c, nil
}

// sequence reads a VEVENT's SEQUENCE: its value (0 when absent or not a
// number) and whether it has one.
func sequence(c ical.Component) (int, bool) {
	p, ok := c.Get("SEQUENCE")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(p.Value))
	if err != nil || n < 0 {
		return 0, true
	}
	return n, true
}

// hasSequence reports whether c holds a SEQUENCE.
func hasSequence(c ical.Component) bool {
	_, has := sequence(c)
	return has
}

// updates reports whether op is an update of row id.
func updates(op events.Op, id string) bool {
	return op.Update != nil && op.Update.ID == id
}

// isMaster reports whether c is a master: it has no RECURRENCE-ID.
func isMaster(c ical.Component) bool {
	_, ok := c.Get("RECURRENCE-ID")
	return !ok
}

// setSequence makes c's SEQUENCE the bare value n (research A.4: a
// parameter on it is a 500), in place, or appended.
func setSequence(c *ical.Component, n int) {
	p := ical.Property{Name: "SEQUENCE", Value: strconv.Itoa(n)}
	for i, it := range c.Items {
		if it.Comp == nil && strings.EqualFold(it.Prop.Name, "SEQUENCE") {
			c.Items[i].Prop = p
			return
		}
	}
	c.Items = append(c.Items, ical.Item{Prop: p})
}

// create plans a new row from we: a new event (master nil), or a new
// exception of master. SEQUENCE is at least minSeq; Notifications are null
// when they equal the defaults, else the alarms ([] for none); Color is null
// for a new event, the master's for an exception. A new event with attendees
// is refused (invitations are out of scope); a new exception must carry its
// master's attendee set, by address as AttendeeChanges compares them (ruling
// M4-R28), and then takes the master's attendee lines (their X-PM-TOKEN
// included) and statuses, so the RSVPs stay as stored. It returns the row's
// SEQUENCE.
func (pl *planner) create(we ical.WriteEvent, minSeq int, master *row) (int, events.Op, error) {
	c, err := pl.prepared(we)
	if err != nil {
		return 0, events.Op{}, err
	}
	var attendees events.AttendeeList
	var isOrganizer *int
	if master == nil {
		added, _, err := ical.AttendeeChanges(nil, c)
		if err != nil {
			return 0, events.Op{}, asRefusal(err)
		}
		if len(added) > 0 {
			return 0, events.Op{}, refused(RefuseAttendeeChange, "a new event with attendees is not supported")
		}
	} else {
		if attendees, err = pl.masterAttendees(master, &c); err != nil {
			return 0, events.Op{}, err
		}
		if _, isOrganizer, err = master.rowFields(); err != nil {
			return 0, events.Op{}, err
		}
	}
	seq, has := sequence(c)
	if seq = max(seq, minSeq); has || seq > 0 || isMaster(c) {
		setSequence(&c, seq)
	}
	parts, _, err := ical.Patch(nil, c)
	if err != nil {
		return 0, events.Op{}, asRefusal(err)
	}
	// A new event stores the client's device alarms: null only when they
	// are the calendar's whole default set, so never when it holds an email.
	// A new exception follows its master as an update would (Fix 4 review
	// I1): the master's value when the alarms mean its device part (null
	// stays null), else them plus the master's email entries, so a moved
	// occurrence keeps the series' email reminder.
	list := pl.alarms(we)
	notifications := events.Value(wireNotifications(list))
	switch {
	case master != nil && strings.TrimSpace(string(master.Event.Notifications)) != "":
		if notifications, _, err = pl.notificationsAfter(master, list); err != nil {
			return 0, events.Op{}, err
		}
	case ical.SameNotifications(list, pl.d.notifications(we.AllDay)):
		notifications = events.Null[events.NotificationList]()
	}
	sealed, err := cards.Seal(parts, cards.SealKeys{Signer: pl.d.Signer, CalendarPrimary: pl.d.CalendarPrimary})
	if err != nil {
		return 0, events.Op{}, asRefusal(err)
	}
	body := events.Body{WireEvent: sealed, Notifications: notifications, Color: masterColor(master), Attendees: attendees, IsOrganizer: isOrganizer}
	return seq, events.Op{Create: &body}, nil
}

// masterAttendees checks that c, a new exception of master, has its
// master's attendee set (ruling M4-R28) and makes c's ATTENDEE lines the
// master's, as stored: the client's carry no X-PM-TOKEN (ParseWrite drops
// it) and may differ in parameters, which v1 does not write (ruling M4-R9).
// With attendees comes the master's ORGANIZER line; a client ORGANIZER of
// another address is refused.
// It returns the master's attendee statuses, for the new row (none when the
// master has no attendee).
func (pl *planner) masterAttendees(master *row, c *ical.Component) (events.AttendeeList, error) {
	added, removed, err := ical.AttendeeChanges(master.parts, *c)
	if err != nil {
		return nil, asRefusal(err)
	}
	if len(added) > 0 || len(removed) > 0 {
		return nil, refused(RefuseAttendeeChange, "a new occurrence must have its series' attendees")
	}
	var lines []ical.Item
	for _, p := range master.stored.Props() {
		if strings.EqualFold(p.Name, "ATTENDEE") {
			lines = append(lines, ical.Item{Prop: p})
		}
	}
	if len(lines) == 0 { // no attendee on either side: no statuses either
		return nil, nil
	}
	// The organizer goes with the attendees (Proton refuses attendees
	// without one, research A.4): the master's line, when the client's
	// names the same address or is absent; another one is refused.
	organizer, hasOrganizer := master.stored.Get("ORGANIZER")
	if p, ok := c.Get("ORGANIZER"); ok && (!hasOrganizer || !sameAddress(p.Value, organizer.Value)) {
		return nil, refused(RefuseAttendeeChange, "a new occurrence must have its series' organizer")
	}
	kept := c.Items[:0:0]
	for _, it := range c.Items {
		if it.Comp == nil && (strings.EqualFold(it.Prop.Name, "ATTENDEE") || strings.EqualFold(it.Prop.Name, "ORGANIZER")) {
			continue
		}
		kept = append(kept, it)
	}
	if hasOrganizer {
		kept = append(kept, ical.Item{Prop: organizer})
	}
	kept = append(kept, lines...)
	c.Items = kept
	statuses, _, err := master.rowFields()
	return statuses, err
}

// sameAddress compares two calendar addresses as AttendeeChanges does:
// trimmed and case-folded, scheme included.
func sameAddress(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// update plans row r's update to we (nil when nothing changes) and returns
// its SEQUENCE, at least minSeq. A master gets SEQUENCE:0 when neither we
// nor r has one; when that is its only change, it is written only with
// needSequence (another row of its series is written), else nothing is
// planned.
func (pl *planner) update(r *row, we ical.WriteEvent, minSeq int, needSequence bool) (int, *events.Op, error) {
	c, err := pl.prepared(we)
	if err != nil {
		return 0, nil, err
	}
	added, removed, err := ical.AttendeeChanges(r.parts, c)
	if err != nil {
		return 0, nil, asRefusal(err)
	}
	if len(added) > 0 || len(removed) > 0 {
		return 0, nil, refused(RefuseAttendeeChange, "adding or removing attendees is not supported")
	}
	stored, storedHas := sequence(r.stored)
	seq, has := sequence(c)
	bump := ical.IsSharedSignedChange(r.stored, c) && seq <= stored
	seq = max(seq, stored)
	if bump {
		seq = stored + 1
	}
	bare := c.Clone() // as sent, for a master stored without SEQUENCE
	seq = max(seq, minSeq)
	zero := !has && !storedHas && seq == 0 && isMaster(c)
	if has || storedHas || seq > 0 || zero {
		setSequence(&c, seq)
	}
	parts, changed, err := ical.Patch(r.parts, c)
	if err != nil {
		return 0, nil, asRefusal(err)
	}
	notifications, kept, err := pl.updatedNotifications(r, we)
	if err != nil {
		return 0, nil, err
	}
	if kept && !slices.Contains(mapValues(changed), true) {
		return seq, nil, nil
	}
	if zero && kept && !needSequence {
		_, changedBare, err := ical.Patch(r.parts, bare)
		if err != nil {
			return 0, nil, asRefusal(err)
		}
		if !slices.Contains(mapValues(changedBare), true) {
			return seq, nil, nil // SEQUENCE:0 alone: not worth a write
		}
	}
	shared, calendar, err := r.Event.SessionKeys()
	if err != nil {
		return 0, nil, refused(RefuseUntrustedKey, "the event's session key is not proven ours")
	}
	sealed, err := cards.Seal(parts, cards.SealKeys{Signer: pl.d.Signer, Shared: shared, Calendar: calendar, Update: true})
	if err != nil {
		return 0, nil, asRefusal(err)
	}
	if sealed.SharedKeyPacket != "" || sealed.CalendarKeyPacket != "" { // Seal never makes one on an update
		return 0, nil, errors.New("planning a write: an update would carry a key packet")
	}
	attendees, isOrganizer, err := r.rowFields()
	if err != nil {
		return 0, nil, err
	}
	body := events.Body{
		WireEvent: sealed, Attendees: attendees, Notifications: notifications, Color: rowColor(r),
		IsOrganizer: isOrganizer,
	}
	return seq, &events.Op{Update: &events.Update{ID: r.ID, Body: body}}, nil
}

// rowFields are the row's fields an update re-sends, and a new exception
// takes from its master: the attendee statuses as received (research A.2:
// a [] would wipe the RSVPs) and IsOrganizer (nil when absent or null). A
// value of another shape than Proton's (Attendees: Token string, Status
// number, Comment anything, as cards.Open reads them; IsOrganizer: a
// number) is a fault: we do not guess what to send back.
func (r *row) rowFields() (events.AttendeeList, *int, error) {
	var list []struct {
		Token   string
		Status  int
		Comment json.RawMessage
	}
	if raw := strings.TrimSpace(string(r.meta.Attendees)); raw != "" && raw != "null" {
		if err := json.Unmarshal(r.meta.Attendees, &list); err != nil {
			return nil, nil, errors.New("planning a write: a row's Attendees cannot be re-sent")
		}
	}
	out := make(events.AttendeeList, len(list))
	for i, a := range list {
		out[i] = events.Attendee{Token: a.Token, Status: a.Status, Comment: a.Comment}
	}
	var isOrganizer *int
	if raw := strings.TrimSpace(string(r.meta.IsOrganizer)); raw != "" && raw != "null" {
		if err := json.Unmarshal(r.meta.IsOrganizer, &isOrganizer); err != nil {
			return nil, nil, errors.New("planning a write: a row's IsOrganizer cannot be re-sent")
		}
	}
	return out, isOrganizer, nil
}

func mapValues(m map[ical.PartKind]bool) []bool {
	out := make([]bool, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// alarms maps we's VALARMs to notifications, noting the dropped ones.
func (pl *planner) alarms(we ical.WriteEvent) []ical.Notification {
	list, dropped := ical.NotificationsFromAlarms(we.Alarms, we.AllDay)
	if dropped > 0 {
		pl.note(noteAlarms)
	}
	return list
}

// updatedNotifications is the tri-state on update (research D). Email
// notifications are Proton-side (Fix 4, choice A): the render does not
// serve them and the body's alarms map to device notifications alone. When
// these mean the device part of r's set (the calendar's defaults when r's
// Notifications are null, the row's list, the parts' VALARMs when the row
// has none), r's value is kept as it is (kept: null stays null, a list stays
// that list). A row stored without the field is kept by sending its
// effective set as a list: Proton turns Notifications absent into null on an
// update [verified: live 2026-11-13, L.4 #10], so pcb never sends it absent.
// Otherwise the new list is the body's notifications
// followed by the email ones of r's set, unchanged (none for the parts'
// VALARMs), within Proton's limit: a null row's email default is not lost.
func (pl *planner) updatedNotifications(r *row, we ical.WriteEvent) (events.Optional[events.NotificationList], bool, error) {
	return pl.notificationsAfter(r, pl.alarms(we))
}

// notificationsAfter is updatedNotifications for the device notifications
// list, against r's set: of the row itself on an update, of the master for
// a new exception.
func (pl *planner) notificationsAfter(r *row, list []ical.Notification) (events.Optional[events.NotificationList], bool, error) {
	out, keep, kept, err := pl.notificationsAgainst(r, list)
	if kept || err != nil {
		return keep, kept, err
	}
	return events.Value(out), false, nil
}

// notificationList is notificationsAfter for a write that sends a list
// alone (PUT …/personal): the new list, or kept when r's value stays.
func (pl *planner) notificationList(r *row, list []ical.Notification) (events.NotificationList, bool, error) {
	out, _, kept, err := pl.notificationsAgainst(r, list)
	return out, kept, err
}

// notificationsAgainst is notificationsAfter's work: kept, with r's own
// value (keep), when list means the device part of r's set; else the new
// list.
func (pl *planner) notificationsAgainst(r *row, list []ical.Notification) (events.NotificationList, events.Optional[events.NotificationList], bool, error) {
	raw := strings.TrimSpace(string(r.Event.Notifications))
	var effective []ical.Notification
	var keep events.Optional[events.NotificationList]
	switch raw {
	case "":
		// Never absent: Proton would reset the row to null. Send the parts'
		// VALARMs as the list they mean ([] when none).
		effective, _ = ical.NotificationsFromAlarms(r.stored.Subs("VALARM"), r.FullDay)
		keep = events.Value(wireNotifications(effective))
	case "null":
		effective, keep = pl.d.notifications(r.FullDay), events.Null[events.NotificationList]()
	default:
		// OpenGroup read it with ical.Alarms: a list of {Type, Trigger}.
		if err := json.Unmarshal(r.Event.Notifications, &effective); err != nil {
			return nil, events.Optional[events.NotificationList]{}, false, refused(RefusePlaceholder, "the event does not decrypt or cannot be read")
		}
		keep = events.Value(wireNotifications(effective))
	}
	device, email := ical.SplitEmail(effective)
	if ical.SameNotifications(list, device) {
		return nil, keep, true, nil
	}
	if room := ical.MaxNotifications - len(email); len(list) > room {
		list = list[:max(room, 0)]
		pl.note(noteAlarms)
	}
	return wireNotifications(append(list, email...)), events.Optional[events.NotificationList]{}, false, nil
}

func wireNotifications(list []ical.Notification) events.NotificationList {
	out := make(events.NotificationList, len(list))
	for i, n := range list {
		out[i] = events.Notification{Type: n.Type, Trigger: n.Trigger}
	}
	return out
}
