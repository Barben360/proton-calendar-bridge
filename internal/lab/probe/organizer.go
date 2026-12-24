package probe

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"golang.org/x/time/rate"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/record"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
)

// E24a: what Proton takes from pcb's session as an organizer (design
// 2026-12-20-invites §7.1, §13). OrganizerInvite and OrganizerCancel write
// to the account and send email, so the caller asks for --yes.

// TitlePrefix starts the title of every meeting OrganizerInvite creates,
// and of the only ones OrganizerCancel cancels.
const TitlePrefix = "pcb-e24"

// organizerZone is the meetings' zone: a VTIMEZONE goes in the emails.
const organizerZone = "Europe/Paris"

// OrganizerOptions are what the organizer probes share.
type OrganizerOptions struct {
	CalendarID string
	// Username and Password are the test account's, as in RSVPOptions.
	Username string
	Password []byte
	// Limiter paces every request (nil: pcb's transport default).
	Limiter *rate.Limiter
	// Now is the emails' time; nil: time.Now.
	Now func() time.Time
}

func (o OrganizerOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Guest is a counterparty: the role it is printed under, and its address,
// which no result holds.
type Guest struct{ Role, Email string }

// OrganizerInviteOptions configure OrganizerInvite: a one-hour meeting at
// Start. NoSessionKey leaves X-PM-SESSION-KEY out of the email, so a Proton
// guest has the event's key from AddedProtonAttendees alone.
type OrganizerInviteOptions struct {
	OrganizerOptions
	Title        string
	Start        time.Time
	Guests       []Guest
	NoSessionKey bool
}

// OrganizerResult is what each step got. Schemes is how the email was
// sealed for each guest, by role (or guest-1, guest-2 in a cancel).
type OrganizerResult struct {
	Create  Answer            `json:"create"`
	Schemes map[string]string `json:"schemes,omitempty"`
	// CanonicalDiffers says, by role, whether Proton's canonical address is
	// more than the lowercased one: the guest's token is computed from it.
	CanonicalDiffers map[string]bool `json:"canonical_differs,omitempty"`
	SessionKeySent   bool            `json:"session_key_sent"`
	Email            Answer          `json:"email"`
	DraftStateAfter  string          `json:"draft_state_after,omitempty"`
	AddGuests        Answer          `json:"add_guests"`
	Delete           Answer          `json:"delete"`
	Row              RowFacts        `json:"row"`
	RowNote          string          `json:"row_note,omitempty"`
}

// organizer is the account's side of a probe, unlocked.
type organizer struct {
	c    *api.Client
	st   *statusRecorder
	rec  *record.Recorder
	cal  calendar.Calendar
	unl  *keys.Unlocked
	acc  *calendar.Access
	from gpa.Address
	kr   *crypto.KeyRing
}

func (g *organizer) Close() {
	g.acc.Close()
	g.unl.Close()
}

func (g *organizer) ok() Answer { return Answer{Status: g.st.status(), Code: api.CodeOK} }

func (g *organizer) forbid(secrets ...string) {
	if g.rec != nil {
		for _, s := range secrets {
			g.rec.Forbid(s)
		}
	}
}

func usage(format string, args ...any) error {
	return &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf(format, args...)}
}

// openOrganizer unlocks the calendar and its address, without a login.
func openOrganizer(ctx context.Context, s *session.Session, rec *record.Recorder, o OrganizerOptions) (*organizer, error) {
	hc, st := newRecorder()
	c, err := s.API(hc, o.Limiter)
	if err != nil {
		return nil, err
	}
	g := &organizer{c: c, st: st, rec: rec}
	g.forbid(string(o.Password), o.CalendarID)
	cals, err := calendar.List(ctx, c)
	if err != nil {
		return nil, err
	}
	for _, cal := range cals {
		if cal.ID == o.CalendarID {
			g.cal = cal
		}
	}
	if g.cal.ID == "" || g.cal.MemberID == "" {
		return nil, usage("the calendar is not one of the account's")
	}
	if g.unl, _, err = unlockKeys(ctx, s, c, o.Username, o.Password); err != nil {
		return nil, err
	}
	if g.acc, err = calendar.Unlock(ctx, c, g.unl, g.cal); err != nil {
		g.unl.Close()
		return nil, err
	}
	for _, a := range g.unl.Addresses {
		if a.ID == g.acc.AddressID {
			g.from, g.kr = a, g.unl.AddrKRs[a.ID]
		}
	}
	if g.acc.Primary == nil || g.acc.Signer == nil || g.kr == nil {
		g.Close()
		return nil, errors.New("the calendar's or its address's key did not unlock")
	}
	g.forbid(g.from.Email)
	return g, nil
}

// OrganizerInvite creates a meeting as Proton's web app does (§7.1): the
// event without its guests, the REQUEST to them all in one email, then the
// guests on the row, the Proton ones with the event's key in
// AddedProtonAttendees. A step that fails stops the next ones; the row is
// left for delete-event.
func OrganizerInvite(ctx context.Context, s *session.Session, rec *record.Recorder, o OrganizerInviteOptions) (res OrganizerResult, err error) {
	res = OrganizerResult{SessionKeySent: !o.NoSessionKey, Delete: Answer{Skipped: "not a cancel"}}
	if !strings.HasPrefix(o.Title, TitlePrefix) || strings.ContainsAny(o.Title, "\r\n") {
		return res, usage("the title must start with %s", TitlePrefix)
	}
	if len(o.Guests) == 0 {
		return res, usage("at least one guest is required")
	}
	if !o.Start.After(o.now()) {
		return res, usage("the start must be in the future")
	}
	g, err := openOrganizer(ctx, s, rec, o.OrganizerOptions)
	if err != nil {
		return res, err
	}
	defer g.Close()

	// Every guest is looked up before anything is written.
	var to []mail.Addressee
	var emails []string
	res.Schemes = map[string]string{}
	for _, gu := range o.Guests {
		g.forbid(gu.Email)
		rcp, err := mail.LookupRecipient(ctx, g.c, gu.Email)
		if err != nil {
			return res, fmt.Errorf("looking up the %s guest: %w", gu.Role, err)
		}
		res.Schemes[gu.Role] = schemeName(rcp.Scheme)
		to = append(to, mail.Addressee{Email: gu.Email, Recipient: rcp})
		emails = append(emails, gu.Email)
	}
	canon, refused, err := mail.CanonicalEmails(ctx, g.c, emails)
	if err != nil {
		return res, err
	}
	if len(refused) > 0 {
		return res, errors.New("reading canonical addresses: Proton refuses a guest's address")
	}
	res.CanonicalDiffers = map[string]bool{}
	for _, gu := range o.Guests {
		g.forbid(canon[gu.Email])
		res.CanonicalDiffers[gu.Role] = canon[gu.Email] != strings.ToLower(gu.Email)
	}

	uid, err := newUID()
	if err != nil {
		return res, err
	}
	g.forbid(uid, o.Title)
	loc, err := time.LoadLocation(organizerZone)
	if err != nil {
		return res, err
	}
	local := func(t time.Time) string { return t.In(loc).Format("20060102T150405") }
	base := []ical.Property{
		{Name: "UID", Value: uid},
		{Name: "DTSTAMP", Value: o.now().UTC().Format("20060102T150405Z")},
		{Name: "DTSTART", Params: ";TZID=" + organizerZone, Value: local(o.Start)},
		{Name: "DTEND", Params: ";TZID=" + organizerZone, Value: local(o.Start.Add(time.Hour))},
		{Name: "SEQUENCE", Value: "0"},
		{Name: "ORGANIZER", Params: ";CN=" + g.from.Email, Value: "mailto:" + g.from.Email},
		{Name: "SUMMARY", Value: ical.EscapeText(o.Title)},
		{Name: "LOCATION", Value: "Test room"},
		{Name: "DESCRIPTION", Value: "A pcb live check\\, safe to delete."},
		{Name: "STATUS", Value: "CONFIRMED"},
		{Name: "TRANSP", Value: "OPAQUE"},
	}
	stored, invited := append([]ical.Property{}, base...), append([]ical.Property{}, base...)
	var statuses events.AttendeeList
	for _, gu := range o.Guests {
		token := mail.AttendeeToken(uid, canon[gu.Email])
		p := ical.Property{Name: "ATTENDEE", Value: "mailto:" + gu.Email,
			Params: ";CN=" + gu.Email + ";ROLE=REQ-PARTICIPANT;RSVP=TRUE;X-PM-TOKEN=" + token}
		stored = append(stored, p)
		p.Params += ";PARTSTAT=NEEDS-ACTION"
		invited = append(invited, p)
		statuses = append(statuses, events.Attendee{Token: token})
	}

	// 1. The event, without its guests.
	sealed, err := seal(base, cards.SealKeys{Signer: g.acc.Signer, CalendarPrimary: g.acc.Primary})
	if err != nil {
		return res, err
	}
	one := 1
	row, a := g.write(ctx, events.Op{Create: &events.Body{WireEvent: sealed, IsOrganizer: &one}})
	res.Create = a
	if err := g.save("create", http.MethodPut, "/calendar/v1/{calendar}/events/sync", a, nil); err != nil {
		return res, err
	}
	if !a.OK() || row == nil {
		res.Email, res.AddGuests = Answer{Skipped: "the event was not created"}, Answer{Skipped: "the event was not created"}
		return res, nil
	}
	defer g.facts(ctx, row.ID, &res) // res is the named result: read back after the last step
	g.forbid(row.ID)
	shared, sharedID, _, err := g.open(row.Raw)
	if err != nil {
		return res, err
	}

	// 2. The email to every guest.
	inv := mail.Invite{Kind: mail.KindInvitation, From: g.from.Email, FromName: g.from.DisplayName, Now: o.now(),
		Events: []mail.InviteEvent{{Event: vevent(invited), SharedEventID: sharedID}}}
	if !o.NoSessionKey {
		inv.Events[0].SessionKey = shared.Key
	}
	if err := g.email(ctx, "request", inv, to, &res); err != nil {
		return res, err
	}
	if !res.Email.OK() {
		res.AddGuests = Answer{Skipped: "the email was not sent"}
		return res, nil
	}

	// 3. The guests on the row.
	up := events.Body{IsOrganizer: &one, Attendees: statuses}
	if up.WireEvent, err = seal(stored, cards.SealKeys{Signer: g.acc.Signer, Shared: shared, Update: true}); err != nil {
		return res, err
	}
	for _, t := range to {
		if !t.Recipient.Internal || t.Recipient.Key == nil {
			continue
		}
		kp, err := t.Recipient.Key.EncryptSessionKey(shared)
		if err != nil {
			return res, errors.New("wrapping the event's key to a guest failed")
		}
		up.AddedProtonAttendees = append(up.AddedProtonAttendees,
			events.AddedAttendee{Email: t.Email, AddressKeyPacket: base64.StdEncoding.EncodeToString(kp)})
	}
	_, res.AddGuests = g.write(ctx, events.Op{Update: &events.Update{ID: row.ID, Body: up}})
	return res, g.save("add-guests", http.MethodPut, "/calendar/v1/{calendar}/events/sync", res.AddGuests,
		map[string]any{"AddedProtonAttendees": len(up.AddedProtonAttendees), "Attendees": len(statuses)})
}

// OrganizerCancel cancels a meeting OrganizerInvite created: the CANCEL to
// every guest of the row, then, once it left, the row's delete. The row
// must hash to wantHash (invitation-rows' uid_hash), be the account's own
// and carry TitlePrefix.
func OrganizerCancel(ctx context.Context, s *session.Session, rec *record.Recorder, o OrganizerOptions, eventID, wantHash string) (OrganizerResult, error) {
	skipped := Answer{Skipped: "not an invitation"}
	res := OrganizerResult{Create: skipped, AddGuests: skipped}
	g, err := openOrganizer(ctx, s, rec, o)
	if err != nil {
		return res, err
	}
	defer g.Close()
	g.forbid(eventID)
	row, err := events.Get(ctx, g.c, o.CalendarID, eventID)
	if err != nil {
		return res, err
	}
	if got := uidHash(row.UID); got != wantHash {
		return res, usage("the event's UID hash is %s, not %s: nothing sent", got, wantHash)
	}
	g.forbid(row.UID)
	if res.Row, _, err = factsOf(row.Raw); err != nil {
		return res, err
	}
	_, sharedID, ev, err := g.open(row.Raw)
	if err != nil {
		return res, err
	}
	org, _ := ev.Get("ORGANIZER")
	title, _ := ev.Get("SUMMARY")
	if !strings.EqualFold(mailto(org.Value), g.from.Email) || !strings.HasPrefix(title.Value, TitlePrefix) {
		return res, usage("the event is not a %s meeting of the account: nothing sent", TitlePrefix)
	}
	seq := 0
	if p, ok := ev.Get("SEQUENCE"); ok {
		if seq, err = strconv.Atoi(p.Value); err != nil {
			return res, errors.New("the event's SEQUENCE is not a number")
		}
	}
	var to []mail.Addressee
	res.Schemes = map[string]string{}
	props := []ical.Property{}
	for _, p := range ev.Props() {
		if strings.EqualFold(p.Name, "SEQUENCE") {
			continue
		}
		props = append(props, p)
		if email := mailto(p.Value); strings.EqualFold(p.Name, "ATTENDEE") && email != "" {
			g.forbid(email)
			rcp, err := mail.LookupRecipient(ctx, g.c, email)
			if err != nil {
				return res, fmt.Errorf("looking up a guest: %w", err)
			}
			to = append(to, mail.Addressee{Email: email, Recipient: rcp})
			res.Schemes[fmt.Sprintf("guest-%d", len(to))] = schemeName(rcp.Scheme)
		}
	}
	if len(to) == 0 {
		return res, usage("the event has no guest: use delete-event")
	}
	props = append(props, ical.Property{Name: "SEQUENCE", Value: strconv.Itoa(seq + 1)})
	if err := g.email(ctx, "cancel", mail.Invite{Kind: mail.KindCancel, From: g.from.Email, FromName: g.from.DisplayName, Now: o.now(),
		Events: []mail.InviteEvent{{Event: vevent(props), SharedEventID: sharedID}}}, to, &res); err != nil {
		return res, err
	}
	if !res.Email.OK() {
		res.Delete = Answer{Skipped: "the email was not sent"}
		return res, nil
	}
	_, res.Delete = g.write(ctx, events.Op{Delete: &events.Delete{ID: eventID}})
	return res, g.save("delete", http.MethodPut, "/calendar/v1/{calendar}/events/sync", res.Delete, nil)
}

// email sends in to the guests in one email, by a draft.
func (g *organizer) email(ctx context.Context, step string, in mail.Invite, to []mail.Addressee, res *OrganizerResult) error {
	msg, err := mail.BuildInvite(in)
	if err != nil {
		return err
	}
	g.forbid(msg.Subject)
	res.Email, res.DraftStateAfter = sendByDraft(ctx, g.c, g.rec, g.from, g.kr, to, msg, g.ok)
	return g.save(step, http.MethodPost, "/mail/v4/messages/{draft}", res.Email,
		map[string]any{"Schemes": res.Schemes, "SessionKey": res.SessionKeySent, "DraftStateAfter": res.DraftStateAfter})
}

func (g *organizer) save(step, method, path string, a Answer, extra map[string]any) error {
	return saveAnswer(g.rec, "e24-organizer-"+step, method, path, a, extra)
}

// write sends one operation: the row Proton returned, if any, and its answer.
func (g *organizer) write(ctx context.Context, op events.Op) (*events.Row, Answer) {
	out, err := events.Sync(ctx, g.c, g.cal.ID, g.cal.MemberID, []events.Op{op})
	if err != nil {
		return nil, answerOf(err)
	}
	a := Answer{Status: g.st.status(), Code: out[0].Code}
	if out[0].Err != nil {
		a.Note = out[0].Err.Error()
		if a.Code == 0 { // no entry for the operation: not an answer
			a.Status = 0
		}
	}
	return out[0].Row, a
}

// open is the row's shared session key, shared event ID and merged VEVENT.
func (g *organizer) open(raw json.RawMessage) (*crypto.SessionKey, string, ical.Component, error) {
	var w struct{ SharedEventID string }
	if err := json.Unmarshal(raw, &w); err != nil || w.SharedEventID == "" {
		return nil, "", ical.Component{}, errors.New("the row has no SharedEventID")
	}
	g.forbid(w.SharedEventID)
	opened, err := cards.Open(raw, g.acc.KR, g.unl.AddrKRs, ownKeys(g.unl))
	if err != nil {
		return nil, "", ical.Component{}, err
	}
	shared, _, err := opened.SessionKeys()
	if err != nil {
		return nil, "", ical.Component{}, err
	}
	if shared == nil {
		return nil, "", ical.Component{}, errors.New("the row has no shared session key")
	}
	g.forbid(base64.StdEncoding.EncodeToString(shared.Key))
	var parts [][]byte
	for _, p := range opened.Parts {
		if p.Kind != cards.Personal {
			parts = append(parts, p.Text)
		}
	}
	ev, err := ical.MergeEvent(parts)
	return shared, w.SharedEventID, ev, err
}

// facts reads the row back; a failed read is a note, as the writes are done.
func (g *organizer) facts(ctx context.Context, id string, res *OrganizerResult) {
	row, err := events.Get(ctx, g.c, g.cal.ID, id)
	if err == nil {
		res.Row, _, err = factsOf(row.Raw)
	}
	if err != nil {
		res.RowNote = "not read: " + answerOf(err).String()
	}
}

func seal(props []ical.Property, k cards.SealKeys) (events.WireEvent, error) {
	parts := map[ical.PartKind][]byte{}
	for kind, ps := range ical.Route(vevent(props)) {
		parts[kind] = ical.Fragment(ps)
	}
	return cards.Seal(parts, k)
}

func vevent(props []ical.Property) ical.Component {
	ev := ical.Component{Name: "VEVENT"}
	for _, p := range props {
		ev.Items = append(ev.Items, ical.Item{Prop: p})
	}
	return ev
}

func newUID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "pcb-e24-" + hex.EncodeToString(b) + "@pcb.invalid", nil
}

// Lookups is what Proton says of addresses: Missing is the keys lookup of a
// Proton address that does not exist (the answer that marks a guest
// unreachable), NoDomain that of an address whose domain does not exist.
// Busy is the busy-schedule of a Proton guest over the window: whether it
// may be read, how many slots and their field names, never a time.
type Lookups struct {
	Missing          Answer   `json:"missing_proton_address"`
	MissingVerdict   string   `json:"missing_verdict"`
	NoDomain         Answer   `json:"missing_domain"`
	NoDomainVerdict  string   `json:"missing_domain_verdict"`
	Busy             Answer   `json:"busy_schedule"`
	BusyFields       []string `json:"busy_fields,omitempty"`
	IsDataAccessible *bool    `json:"is_data_accessible"`
	Slots            int      `json:"slots"`
	SlotFields       []string `json:"slot_fields,omitempty"`
}

// OrganizerLookups makes the three reads of Lookups; nothing is written.
func OrganizerLookups(ctx context.Context, s *session.Session, rec *record.Recorder, limiter *rate.Limiter, protonGuest string, from, to time.Time) (Lookups, error) {
	var res Lookups
	if protonGuest == "" || !to.After(from) {
		return res, usage("a Proton guest and a window are required")
	}
	hc, st := newRecorder()
	c, err := s.API(hc, limiter)
	if err != nil {
		return res, err
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return res, err
	}
	nobody := "pcb-e24-" + hex.EncodeToString(b)
	if rec != nil {
		rec.Forbid(protonGuest)
	}
	lookup := func(step, email string) (Answer, string, error) {
		rcp, err := mail.LookupRecipient(ctx, c, email)
		a, verdict := Answer{Status: st.status(), Code: api.CodeOK}, ""
		switch {
		case err == nil:
			verdict = "reachable, " + schemeName(rcp.Scheme)
		case errors.Is(err, mail.ErrUnreachable):
			a, verdict = answerOf(err), "unreachable"
		default:
			a, verdict = answerOf(err), "failed"
		}
		return a, verdict, saveAnswer(rec, "e24-lookup-"+step, http.MethodGet, "/core/v4/keys", a, map[string]any{"Verdict": verdict})
	}
	if res.Missing, res.MissingVerdict, err = lookup("missing", nobody+"@proton.me"); err != nil {
		return res, err
	}
	if res.NoDomain, res.NoDomainVerdict, err = lookup("no-domain", "nobody@"+nobody+".invalid"); err != nil {
		return res, err
	}

	var body map[string]json.RawMessage
	err = c.Get(ctx, "/calendar/v1/"+url.PathEscape(protonGuest)+"/busy-schedule", url.Values{
		"Start": {strconv.FormatInt(from.Unix(), 10)}, "End": {strconv.FormatInt(to.Unix(), 10)},
		"Type": {"0"}, "Timezone": {organizerZone},
	}, &body)
	if err != nil {
		res.Busy = answerOf(err)
	} else {
		res.Busy = Answer{Status: st.status(), Code: api.CodeOK}
		res.BusyFields = keyNames(body)
		var w struct {
			IsDataAccessible *bool
			BusyTimeSlots    []map[string]json.RawMessage
			BusySchedule     *struct {
				IsDataAccessible *bool
				BusyTimeSlots    []map[string]json.RawMessage
			}
		}
		whole, err := json.Marshal(body)
		if err != nil {
			return res, err
		}
		if err := json.Unmarshal(whole, &w); err != nil {
			res.Busy.Note = "the answer has another shape"
		}
		if w.BusySchedule != nil {
			w.IsDataAccessible, w.BusyTimeSlots = w.BusySchedule.IsDataAccessible, w.BusySchedule.BusyTimeSlots
		}
		res.IsDataAccessible, res.Slots = w.IsDataAccessible, len(w.BusyTimeSlots)
		if res.Slots > 0 {
			res.SlotFields = keyNames(w.BusyTimeSlots[0])
		}
	}
	return res, saveAnswer(rec, "e24-busy-schedule", http.MethodGet, "/calendar/v1/{guest}/busy-schedule", res.Busy,
		map[string]any{"Fields": res.BusyFields, "Accessible": res.IsDataAccessible, "Slots": res.Slots, "SlotFields": res.SlotFields})
}
