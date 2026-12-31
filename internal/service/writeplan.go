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
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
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
	// RefuseNotOurs: a part is authored by an address that is neither ours
	// nor a declared trusted member's (ruling M4-R18, issue #188): we never
	// re-sign or re-encrypt another author's content unverified.
	RefuseNotOurs = "pcb:not-ours"
	// RefuseUnverified: a part of ours or of a declared trusted member's
	// (issue #188) is unsigned or its signature does not verify, whatever
	// its kind (rulings M4-R18, M4-R19).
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
	// RefuseUntrustedKey: a row's session key is not proven by a key we hold
	// (cards.ErrUntrustedSessionKey, rulings M4-R14, M4-R19; since issue #188
	// the proof may come from a trusted member's key too), or a row's UID
	// column is not the event's (the proof binds to the UID Open read).
	// The executor's key-packet pinning (M4-R17) uses it too.
	RefuseUntrustedKey = "pcb:untrusted-key"
	// RefuseAttendeeChange: the body adds or removes an attendee, a new
	// event carries attendees, or a new exception has another attendee set
	// than its master (invitations are out of scope; ruling M4-R28). With
	// Defaults.Invites guests may change, but not on one occurrence alone.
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
	// The failures of an answer to an invitation (design §6.3, answers.go),
	// told to the client as a *WriteRefusal with its Status.
	//
	// RefuseReplyNotSent (502): the email to the organizer did not leave,
	// and nothing was recorded.
	RefuseReplyNotSent = "pcb:reply-not-sent"
	// RefuseReplyOutcomeUnknown (504): the email may have left; nothing
	// more is written until pcb knows.
	RefuseReplyOutcomeUnknown = "pcb:reply-outcome-unknown"
	// RefuseTooManyAnswers (429): the account sent maxAnswers replies
	// within the hour. RetryAfter is until the oldest leaves the window.
	RefuseTooManyAnswers = "pcb:too-many-answers"
	// RefuseAnswerInFlight (503): another answer is still in flight after
	// the pre-send budget (override S3 of the phase 2 plan).
	RefuseAnswerInFlight = "pcb:answer-in-flight"
	// The refusals (403) of an answer to an invitation received on an alias
	// (routeAnswer), before anything is written.
	//
	// RefuseAliasesOff: the aliases switch is off, so the event may be out of
	// date.
	RefuseAliasesOff = "pcb:aliases-off"
	// RefuseAliasNoReply: there is no address to reply to that hides the
	// account's from the organizer.
	RefuseAliasNoReply = "pcb:alias-no-reply"
	// The failures of a save that emails a meeting's guests (design
	// 2026-12-20-invites §6 to §8, invites.go). Those of status 403, 429 and
	// 503 come before anything is sent or written.
	//
	// RefuseGuestUnreachable (403): Proton cannot send to a guest who was
	// added; the reason names them.
	RefuseGuestUnreachable = "pcb:guest-unreachable"
	// RefuseTooManyGuests (403): more guests than the account's mail setting
	// RecipientLimit, or than pcb emails in a day.
	RefuseTooManyGuests = "pcb:too-many-guests"
	// RefuseInvitesMove (403): a new meeting whose UID another calendar of the
	// account holds: moving it would cancel it and invite everyone again.
	RefuseInvitesMove = "pcb:invites-move"
	// RefuseInvitesAddress (403): the calendar's address is not active, so
	// Proton sends nothing from it.
	RefuseInvitesAddress = "pcb:invites-address"
	// RefuseInvitationNotSent (502): the first email did not leave; nothing
	// was written.
	RefuseInvitationNotSent = "pcb:invitation-not-sent"
	// RefuseInvitationOutcomeUnknown (504): the first email may have left;
	// nothing more is sent or written until pcb knows.
	RefuseInvitationOutcomeUnknown = "pcb:invitation-outcome-unknown"
	// RefuseInvitationInFlight (503): the meeting's last save is not finished,
	// or the account's sending turn did not come within the pre-send budget.
	// That save is tried again at once (askInvite); RetryAfter is askInviteAgain.
	RefuseInvitationInFlight = "pcb:invitation-in-flight"
	// RefuseTooManyInvitations (429): beyond maxInviteEmails an hour or
	// maxInviteRecipients a day. RetryAfter is until this save fits.
	RefuseTooManyInvitations = "pcb:too-many-invitations"
)

// WriteRefusal is a write the bridge refuses (CalDAV 403), or an answer to
// an invitation that failed (its own Status). Code is a pcb precondition
// name (the Refuse* constants, or "pcb:" + an ical refusal code). Reason is
// short and fixed: it names rules and properties, never event content,
// Proton's text or key material. RefuseGuestUnreachable's alone names an
// address, for the client only: LogReason then says the same without it, and
// is what Error gives and what a log must hold (Loggable).
type WriteRefusal struct {
	Code      string
	Reason    string
	LogReason string
	// Status is the HTTP status CalDAV answers; 0 is 403.
	Status int
	// RetryAfter is how long to wait before trying again; 0 says nothing.
	RetryAfter time.Duration
	// Final: the same request would be refused again, where Code alone says
	// that another try may do.
	Final bool
}

func (r *WriteRefusal) Error() string { return "write refused (" + r.Code + "): " + r.Loggable() }

// Loggable is the reason as a log may hold it: LogReason, else Reason.
func (r *WriteRefusal) Loggable() string { return cmp.Or(r.LogReason, r.Reason) }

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
		return refused(RefuseUntrustedKey, "the event's session key is not proven by a key we hold")
	case errors.Is(err, cards.ErrNeedsNewSessionKey):
		return refused(RefuseUnsupportedChange, "the change needs a session key the event does not have")
	}
	return err
}

// GroupKeys are the keys a group opens with, as the render uses them.
// Calendar is the calendar's keyring, nil when its keys did not unlock
// (every row is then a placeholder). Addresses are our address keyrings by
// address ID; Own returns our keyring for an email that is one of our
// addresses, nil otherwise; Trusted returns the public keyring of a declared
// trusted member for their email, nil otherwise (issue #188).
type GroupKeys struct {
	Calendar  *crypto.KeyRing
	Addresses map[string]*crypto.KeyRing
	Own       func(email string) *crypto.KeyRing
	Trusted   func(email string) *crypto.KeyRing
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
	ev, err := cards.Open(row.Raw, k.Calendar, k.Addresses, k.Own, k.Trusted)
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
	// Invites: the guests of a meeting the account organises are emailed.
	// Set as Answers is, when the invites switch is on too and pcb can
	// invite from the calendar (canInvite).
	Invites bool
	// Canonical is Proton's canonical form of an address given in lower case
	// (mail.CanonicalEmails), "" when it was not asked. It tells two
	// spellings of one guest apart from two guests, and an added guest's
	// X-PM-TOKEN stands on it. nil: the first of a save's two plans, where
	// the lower-case address stands in (WritePlan.Unresolved). Read with
	// Invites only, as Organizer.
	Canonical func(email string) string
	// Addresses are the account's addresses, those Own and Keyless accept
	// (Local.accountAddresses): their canonical forms tell the person among
	// the guests under another spelling. Read with Invites only, and required
	// then to add a guest.
	Addresses []string
	// Organizer is the calendar's address (Access.AddressID): who a meeting's
	// guests are invited by.
	Organizer gpa.Address
	// NotTold are the addresses of the guests who stay on the meeting and
	// missed its last email: any save that sends one tells them too. Read with
	// Invites only.
	NotTold []string
	// LeastSequence is the lowest SEQUENCE of a new meeting, and of a stored
	// one that gains guests or is emailed: its guests may know a cancellation
	// of the same UID, which it must be newer than. Read with Invites only.
	LeastSequence int
	// LeastDates is the same of the dates of a series, by RECURRENCE-ID, that
	// their guests were told of and that have no row of their own any more
	// (store.LastTold): the lowest SEQUENCE of what is next said of each, by
	// itself or with the series. Read with Invites only.
	LeastDates map[int64]int
	// ToldSeries is the highest SEQUENCE a guest taken off the series was told
	// (store.LastTold), 0 for none known: above the row's, it is what they are
	// invited at again, and what a later email of the series is above. Read with
	// Invites only.
	ToldSeries int
	// AboveSeries and AboveDates are the lowest SEQUENCE of whatever is next said
	// of the series, and of each date of it by RECURRENCE-ID, after saves given up:
	// guests who stay hold something else than Proton under the one before. Unlike
	// ToldSeries, every email is above it. Read with Invites only.
	AboveSeries int
	AboveDates  map[int64]int
	// Reached are the guests whom a save given up reached: any save or delete that
	// emails somebody emails them too. Read with Invites only.
	Reached []store.Reached
	// Statuses are the guests' answers when they were told, by answerKey
	// (InviteWrite.Statuses): one that changed since is to the new time, and
	// PlanTold keeps it. nil: none was given since.
	Statuses map[string]int
	// Deleted are the IDs of the exception rows a told save deletes
	// (InviteWrite.Deleted), and Cancelled the occurrence it cancels
	// (InviteWrite.Cancelled). Read by PlanTold only.
	Deleted   []string
	Cancelled *ical.Component
	// GuestKey is the key of a guest who has a Proton address, nil for any
	// other guest: the write that adds them gives them the event's key
	// (Body.AddedProtonAttendees). nil: none has.
	GuestKey func(email string) *crypto.KeyRing
	// Keyless reports whether an email is an address of the account pcb
	// cannot send from: its key is not unlocked, though clients may be told
	// it is the account's (Local.keylessAddresses). An answer from one is
	// refused, never ignored. Read with Answers only; nil: none. It never
	// tells an invitation, as Own does.
	Keyless func(email string) bool
	// Alias is the alias the event was invited at ("": none), which Own
	// takes for the account's: a client that answers as both the alias and
	// one of the account's addresses answers from the latter.
	Alias string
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
//
// Invite is whom the write must tell, with Defaults.Invites, and what it
// writes once they are told; nil: nobody. When it is set, Ops and Personal
// are empty, so that no caller writes guests nobody told.
//
// Unresolved is set when the plan, Ops or Invite, adds a guest without
// Defaults.Canonical: every guest's address and the account's own
// (Defaults.Addresses), in lower case. Their canonical forms must be asked
// and the plan made again with them before anything is sent: the tokens it
// holds may be wrong.
//
// Undecided is set, with Unresolved alone, when even whom the write tells
// depends on those forms.
//
// Untold is set when a delete tells nobody of a meeting that seems to have
// guests (UntoldMeeting).
//
// LastTold is what guests were told, or are by Invite, at a SEQUENCE that no row
// has once written (its Run not set): the journal keeps it.
//
// Guests is how many guests the meeting has once written, with
// Defaults.Invites and whatever is told, the account aside; Added are the
// addresses, as the client wrote them, of those the write adds, and Removed
// how many it leaves out: stored ones, and those a save given up invited.
type WritePlan struct {
	Ops      []events.Op
	Created  bool
	Notes    []string
	Personal []PersonalWrite
	Answer   *AnswerWrite

	Invite     *InviteWrite
	Untold     *UntoldMeeting
	Unresolved []string
	Undecided  bool
	Guests     int
	Added      []string
	Removed    int
	LastTold   []store.LastTold
}

// UntoldMeeting is a meeting deleted without telling its guests: its title,
// "" when it cannot be read. TooMany: they are known, and it would take more than
// maxSaveEmails; else who they are is not proven.
type UntoldMeeting struct {
	Title   string
	TooMany bool
}

// PersonalWrite is one row's new alarms, written alone (events.PutPersonal)
// in the calendar the write is for. Color is the row's, re-sent unchanged
// (rowColor: null when the row has none). Defaults writes the calendar's
// default alarms instead ("Notifications": null, events.PutPersonalDefaults),
// Notifications ignored: Proton's rule on an accepted or tentative
// invitation (design §6.5).
type PersonalWrite struct {
	EventID       string
	Notifications events.NotificationList
	Color         events.Optional[string]
	Defaults      bool
}

// notifications is what p sends as Notifications: null for Defaults, else
// the list ([] for none).
func (p PersonalWrite) notifications() json.RawMessage {
	if p.Defaults {
		return json.RawMessage("null")
	}
	raw, _ := json.Marshal(p.Notifications) // ints and strings: never fails
	return raw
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
// LAST-MODIFIED, adds a CREATED pcb never served (live, E21 16.5: on a
// decline) and bumps or adds its X-MOZ-* lines (X-MOZ-GENERATION,
// X-MOZ-LASTACK, X-MOZ-SNOOZE-TIME…). They are ignored on an invitation
// and never stored. The attendees' parameters are ignored too (ical.Patch
// knows an ATTENDEE by its address alone); the account's own PARTSTAT is
// read apart, as an answer, while the answers switch is on (design §6.3,
// planner.answer), and ignored while it is off (design §6.2).
var invitationNoise = struct {
	names  map[string]bool
	prefix string
}{names: map[string]bool{"DTSTAMP": true, "LAST-MODIFIED": true, "CREATED": true}, prefix: "X-MOZ-"}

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
// a write re-signs do not apply to it; for any other event, a part authored
// by neither us nor a declared trusted member (issue #188), or a part of
// ours or a trusted member's that is not verified (unsigned parts of every
// kind included, unlike the render's unverifiedParts), and a personal part
// (write-I3: never re-sent, live check L.4 #10) are refused.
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
			case !inv:
				if err := resignable(p); err != nil {
					return nil, false, err
				}
				if p.Kind == cards.Personal {
					return nil, false, refused(RefusePersonalPart, "this event has per-user data pcb cannot rewrite yet")
				}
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

// resignable refuses a part pcb may not sign again: one authored by an
// address that is neither ours nor a declared trusted member's (issue #188),
// or ours or a trusted member's but unsigned or not verified (rulings M4-R18,
// M4-R19). With no trusted member configured, Trusted is always false and
// this is the old rule exactly.
func resignable(p cards.Part) error {
	switch {
	case !p.Own && !p.Trusted:
		return refused(RefuseNotOurs, "a part of the event is authored by an address that is neither ours nor trusted")
	case !p.Signed || !p.Authentic():
		return refused(RefuseUnverified, "a part of the event is unsigned or its signature does not verify")
	}
	return nil
}

// PlanDelete plans the DELETE of the whole object: every row of the group,
// in one call (deleting a master alone would orphan its exceptions,
// research E.2). A delete re-signs and re-encrypts nothing, so no check of a
// PUT applies: one can delete an event one cannot read (ruling M4-R27), and
// someone else's invitation, whose organizer is told apart
// (declineAndDelete). An empty group (the executor answers 404 first) is a
// fault.
func PlanDelete(current Group) (WritePlan, error) {
	if len(current.Rows) == 0 {
		return WritePlan{}, errors.New("planning a delete: the event has no rows")
	}
	p := WritePlan{Ops: make([]events.Op, len(current.Rows))}
	for i := range current.Rows {
		p.Ops[i] = events.Op{Delete: &events.Delete{ID: current.Rows[i].ID}}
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
//
// With Defaults.Invites the guests of a meeting the account organises may
// change, and are told (planner.organised).
func Plan(current Group, in ical.Incoming, d Defaults) (WritePlan, error) {
	pl, rows, inv, err := newPlanner(current, in, d)
	if err != nil {
		return WritePlan{}, err
	}
	if inv {
		master, exceptions := splitRows(rows)
		return pl.invitation(master, exceptions, in)
	}
	if in.Unwritable != nil { // ParseLenient's: this plan writes the body
		return WritePlan{}, asRefusal(in.Unwritable)
	}
	if d.Invites {
		p, err := pl.organised(rows, in)
		if p.Invite != nil {
			pl.plannedOn(p.Invite, current)
		}
		return p, err
	}
	return pl.mirror(rows, in)
}

// newPlanner checks what every plan of in over current needs, and the group
// (checkGroup, whose rows and verdict it returns).
func newPlanner(current Group, in ical.Incoming, d Defaults) (*planner, []*row, bool, error) {
	if in.UID == "" || in.UID != current.UID {
		return nil, nil, false, errors.New("planning a write: the body's UID is not the event's")
	}
	if d.Now.IsZero() {
		return nil, nil, false, errors.New("planning a write: no write time")
	}
	if d.Own == nil {
		return nil, nil, false, errors.New("planning a write: the account's addresses are unknown")
	}
	rows, inv, err := checkGroup(current, d.Own)
	if err != nil {
		return nil, nil, false, err
	}
	return &planner{d: d, notes: slices.Clone(in.Notes)}, rows, inv, nil
}

// mirror plans in, a body to write, over the event's rows (Plan).
func (pl *planner) mirror(rows []*row, in ical.Incoming) (WritePlan, error) {
	master, exceptions := splitRows(rows)
	var err error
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
		if _, kept := in.Exceptions[rid]; !kept && (!pl.keep || slices.Contains(pl.d.Deleted, exceptions[rid].ID)) {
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
	// meeting: the body is a meeting the account organises as
	// planner.organised made it, its guests and SEQUENCE written as they are.
	meeting bool
	// asked: its guests are asked again when it moves, so their answers go.
	asked bool
	// keep: an exception row the body leaves out stays, but for those of
	// Defaults.Deleted (PlanTold).
	keep bool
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
	setProperty(c, ical.Property{Name: "SEQUENCE", Value: strconv.Itoa(n)})
}

// setProperty replaces c's property of p's name with p, in place, or
// appends it.
func setProperty(c *ical.Component, p ical.Property) {
	for i, it := range c.Items {
		if it.Comp == nil && strings.EqualFold(it.Prop.Name, p.Name) {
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
// is refused, but for a meeting's (planner.meeting), whose exceptions hold their
// guests too (dateStatuses); any other new exception must carry its master's
// attendee set, by address as AttendeeChanges compares them (ruling M4-R28), and
// then takes the master's attendee lines (their X-PM-TOKEN included) and
// statuses, so the RSVPs stay as stored. It returns the row's SEQUENCE.
func (pl *planner) create(we ical.WriteEvent, minSeq int, master *row) (int, events.Op, error) {
	c, err := pl.prepared(we)
	if err != nil {
		return 0, events.Op{}, err
	}
	var attendees events.AttendeeList
	var isOrganizer *int
	switch {
	case master == nil:
		added, _, err := ical.AttendeeChanges(nil, c)
		if err != nil {
			return 0, events.Op{}, asRefusal(err)
		}
		if len(added) > 0 && !pl.meeting {
			return 0, events.Op{}, refused(RefuseAttendeeChange, "a new event with attendees is not supported")
		}
		if pl.meeting {
			attendees, isOrganizer = newStatuses(c), new(1)
		}
	case pl.meeting:
		if attendees, err = pl.dateStatuses(master, c); err != nil {
			return 0, events.Op{}, err
		}
		isOrganizer = new(1)
	default:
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
// planned. A changed attendee set is refused, but for a meeting's
// (planner.meeting), whose SEQUENCE we already holds.
func (pl *planner) update(r *row, we ical.WriteEvent, minSeq int, needSequence bool) (int, *events.Op, error) {
	c, err := pl.prepared(we)
	if err != nil {
		return 0, nil, err
	}
	added, removed, err := ical.AttendeeChanges(r.parts, c)
	if err != nil {
		return 0, nil, asRefusal(err)
	}
	if (len(added) > 0 || len(removed) > 0) && !pl.meeting {
		return 0, nil, refused(RefuseAttendeeChange, "adding or removing attendees is not supported")
	}
	stored, storedHas := sequence(r.stored)
	seq, has := sequence(c)
	bump := !pl.meeting && ical.IsSharedSignedChange(r.stored, c) && seq <= stored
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
	sealed, err := pl.reseal(r, parts)
	if err != nil {
		return 0, nil, err
	}
	attendees, isOrganizer, err := r.rowFields()
	if err != nil {
		return 0, nil, err
	}
	body := events.Body{
		WireEvent: sealed, Attendees: attendees, Notifications: notifications, Color: rowColor(r),
		IsOrganizer: isOrganizer,
	}
	if pl.meeting {
		body.IsOrganizer = new(1)
		var added []string
		body.Attendees, body.RemovedAttendeeAddresses, added = pl.guestFields(r, c, attendees)
		if body.AddedProtonAttendees, err = pl.protonGuests(r, added); err != nil {
			return 0, nil, err
		}
		if body.CancelledOccurrenceContent, err = pl.cancelledContent(r, c); err != nil {
			return 0, nil, err
		}
	}
	return seq, &events.Op{Update: &events.Update{ID: r.ID, Body: body}}, nil
}

// reseal seals parts, the new content of row r, under the row's own session
// keys.
func (pl *planner) reseal(r *row, parts map[ical.PartKind][]byte) (events.WireEvent, error) {
	shared, calendar, err := r.Event.SessionKeys()
	if err != nil {
		return events.WireEvent{}, refused(RefuseUntrustedKey, "the event's session key is not proven by a key we hold")
	}
	sealed, err := cards.Seal(parts, cards.SealKeys{Signer: pl.d.Signer, Shared: shared, Calendar: calendar, Update: true})
	if err != nil {
		return events.WireEvent{}, asRefusal(err)
	}
	if sealed.SharedKeyPacket != "" || sealed.CalendarKeyPacket != "" { // Seal never makes one on an update
		return events.WireEvent{}, errors.New("planning a write: an update would carry a key packet")
	}
	return sealed, nil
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
	effective, keep, err := pl.storedNotifications(r)
	if err != nil {
		return nil, events.Optional[events.NotificationList]{}, false, err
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

// storedNotifications are the notifications r has: the set that applies
// (the calendar's defaults when r's Notifications are null, the parts'
// VALARMs when the row lacks the field), and the value that keeps it as it
// is when re-sent.
func (pl *planner) storedNotifications(r *row) (effective []ical.Notification, keep events.Optional[events.NotificationList], err error) {
	switch strings.TrimSpace(string(r.Event.Notifications)) {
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
			return nil, keep, refused(RefusePlaceholder, "the event does not decrypt or cannot be read")
		}
		keep = events.Value(wireNotifications(effective))
	}
	return effective, keep, nil
}

func wireNotifications(list []ical.Notification) events.NotificationList {
	out := make(events.NotificationList, len(list))
	for i, n := range list {
		out[i] = events.Notification{Type: n.Type, Trigger: n.Trigger}
	}
	return out
}
