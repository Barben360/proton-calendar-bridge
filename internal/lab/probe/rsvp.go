package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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

// E21: answer one invitation as pcb will (design §6.3): upgrade an
// auto-added row, send the REPLY email, write the attendee status. It
// writes to the account and sends email, so the caller asks for --yes.

// The REPLY transports the probe compares.
const (
	TransportDrafts = "drafts" // a draft, its invite.ics, then the send (pcb's)
	TransportDirect = "direct" // POST /mail/v4/messages/send/direct, no draft
)

// RSVPOptions configure RSVP.
type RSVPOptions struct {
	CalendarID, EventID string
	Answer              mail.Answer
	Transport           string // TransportDrafts or TransportDirect
	// Username and Password are the test account's: the password unlocks
	// the keys in memory (and proves itself for the locked scope when
	// Proton asks); it is never stored.
	Username string
	Password []byte
	// Limiter paces every request (nil: pcb's transport default).
	Limiter *rate.Limiter
	// Now is the answer's time (DTSTAMP, UpdateTime); nil: time.Now.
	Now func() time.Time
}

// RSVPResult is what each step of the answer got. Scheme is how the REPLY
// was sealed for the organizer (internal, pgp-mime, clear); DraftStateAfter
// the draft's state read right after its send (drafts only).
type RSVPResult struct {
	Transport       string   `json:"transport"`
	Scheme          string   `json:"scheme,omitempty"`
	Upgrade         Answer   `json:"upgrade"`
	Reply           Answer   `json:"reply"`
	DraftStateAfter string   `json:"draft_state_after,omitempty"`
	Attendee        Answer   `json:"attendee_put"`
	RowAfter        RowFacts `json:"row_after"`
	RowAfterNote    string   `json:"row_after_note,omitempty"`
}

// invitation is what RSVP reads of the row before answering.
type invitation struct {
	from             gpa.Address     // the calendar's address: the attendee who answers
	kr               *crypto.KeyRing // from's keys
	organizer        string
	attendeeID       string
	event            ical.Component
	addressKeyPacket string
	addressID        string
}

// RSVP answers the invitation o.EventID of o.CalendarID with o.Answer, in
// the design's order: the upgrade (only for a row whose key is wrapped to
// the address key), the REPLY email to the organizer by o.Transport, then
// the attendees PUT, written only once the REPLY is sent. The keys are
// unlocked as WriteMatrix does (no login). The recordings keep statuses,
// codes and row facts, never an address, a subject or an ID.
func RSVP(ctx context.Context, s *session.Session, rec *record.Recorder, o RSVPOptions) (RSVPResult, error) {
	res := RSVPResult{Transport: o.Transport}
	switch {
	case o.Answer.PartStat() == "":
		return res, &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("unknown answer %q (accepted, tentative or declined)", string(o.Answer))}
	case o.Transport != TransportDrafts && o.Transport != TransportDirect:
		return res, &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("unknown transport %q (drafts or direct)", o.Transport)}
	case o.CalendarID == "" || o.EventID == "":
		return res, &exitcode.Error{Code: exitcode.Usage, Err: errors.New("a calendar and an event ID are required")}
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	if rec != nil {
		rec.Forbid(string(o.Password))
		rec.Forbid(o.CalendarID)
		rec.Forbid(o.EventID)
	}
	hc, st := newRecorder()
	c, err := s.API(hc, o.Limiter)
	if err != nil {
		return res, err
	}
	cals, err := calendar.List(ctx, c)
	if err != nil {
		return res, err
	}
	var cal *calendar.Calendar
	for i := range cals {
		if cals[i].ID == o.CalendarID {
			cal = &cals[i]
		}
	}
	if cal == nil {
		return res, &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("calendar %s is not one of the account's", o.CalendarID)}
	}
	unl, _, err := unlockKeys(ctx, s, c, o.Username, o.Password)
	if err != nil {
		return res, err
	}
	defer unl.Close()
	acc, err := calendar.Unlock(ctx, c, unl, *cal)
	if err != nil {
		return res, err
	}
	defer acc.Close()
	if acc.Primary == nil {
		return res, errors.New("the calendar's primary key did not unlock")
	}
	row, err := events.Get(ctx, c, o.CalendarID, o.EventID)
	if err != nil {
		return res, err
	}
	inv, err := readInvitation(row.Raw, acc, unl)
	if err != nil {
		return res, err
	}
	if rec != nil {
		rec.Forbid(inv.organizer)
		rec.Forbid(inv.from.Email)
		rec.Forbid(inv.attendeeID)
	}
	ok := func() Answer { return Answer{Status: st.status(), Code: api.CodeOK} }
	evPath := "/calendar/v1/{calendar}/events/{event}"

	// 1. The upgrade.
	if inv.addressKeyPacket == "" {
		res.Upgrade = Answer{Skipped: "the row has no AddressKeyPacket"}
	} else {
		packet, err := cards.Rewrap(inv.addressKeyPacket, unl.AddrKRs[inv.addressID], acc.Primary)
		if err != nil {
			return res, err
		}
		if err := events.Upgrade(ctx, c, o.CalendarID, o.EventID, packet); err != nil {
			res.Upgrade = answerOf(err)
		} else {
			res.Upgrade = ok()
		}
		if err := saveStep(rec, "upgrade", http.MethodPut, evPath+"/upgrade", res.Upgrade, nil); err != nil {
			return res, err
		}
	}
	if res.Upgrade.Skipped == "" && !res.Upgrade.OK() {
		res.Reply = Answer{Skipped: "the upgrade failed"}
		res.Attendee = Answer{Skipped: "the upgrade failed"}
		return res, rowAfter(ctx, c, rec, o, &res)
	}

	// 2. The REPLY.
	rcp, err := mail.LookupRecipient(ctx, c, inv.organizer)
	if err != nil {
		return res, err
	}
	res.Scheme = schemeName(rcp.Scheme)
	msg, err := mail.BuildReply(mail.Reply{From: inv.from.Email, To: inv.organizer, ProtonOrganizer: rcp.Internal,
		Answer: o.Answer, Event: inv.event, Now: now()})
	if err != nil {
		return res, err
	}
	if rec != nil {
		rec.Forbid(msg.Subject)
	}
	replyPath := "/mail/v4/messages/send/direct"
	if o.Transport == TransportDirect {
		if err := mail.SendDirect(ctx, c, inv.from, inv.kr, inv.organizer, rcp, msg); err != nil {
			res.Reply = answerOf(err)
		} else {
			res.Reply = ok()
		}
	} else {
		replyPath = "/mail/v4/messages/{draft}"
		res.Reply, res.DraftStateAfter = sendByDraft(ctx, c, rec, inv.from, inv.kr,
			[]mail.Addressee{{Email: inv.organizer, Recipient: rcp}}, msg, ok)
	}
	if err := saveStep(rec, "reply", http.MethodPost, replyPath, res.Reply,
		map[string]any{"Scheme": res.Scheme, "Transport": o.Transport, "DraftStateAfter": res.DraftStateAfter}); err != nil {
		return res, err
	}

	// 3. The status, only once the REPLY left.
	if !res.Reply.OK() {
		res.Attendee = Answer{Skipped: "the reply was not sent"}
		return res, rowAfter(ctx, c, rec, o, &res)
	}
	if err := events.PutAttendeeStatus(ctx, c, o.CalendarID, o.EventID, inv.attendeeID, o.Answer.Status(), now().Unix()); err != nil {
		res.Attendee = answerOf(err)
	} else {
		res.Attendee = ok()
	}
	if err := saveStep(rec, "attendee", http.MethodPut, evPath+"/attendees/{attendee}", res.Attendee, nil); err != nil {
		return res, err
	}
	return res, rowAfter(ctx, c, rec, o, &res)
}

// sendByDraft sends msg by a draft: create, attach the ICS, send, then read
// the draft's state. The answer is the first failed call's (its step in the
// Note), else the send's. A draft whose ICS did not attach, or whose send
// definitely failed, is deleted.
func sendByDraft(ctx context.Context, c *api.Client, rec *record.Recorder, from gpa.Address, kr *crypto.KeyRing,
	to []mail.Addressee, msg mail.Message, ok func() Answer) (Answer, string) {
	failed := func(step string, err error) Answer {
		a := answerOf(err)
		a.Note = strings.TrimSuffix(step+"; "+a.Note, "; ")
		return a
	}
	d, err := mail.CreateDraft(ctx, c, from, kr, to, msg)
	if err != nil {
		return failed("creating the draft", err), ""
	}
	if rec != nil {
		rec.Forbid(d.ID)
	}
	if err := mail.AttachICS(ctx, c, kr, &d, msg); err != nil {
		a := failed("attaching the ICS", err)
		if derr := mail.DeleteDraft(ctx, c, d.ID); derr != nil {
			a.Note += "; the draft is left: " + answerOf(derr).String()
		}
		return a, ""
	}
	var a Answer
	if err := mail.SendDraft(ctx, c, d, kr, to, msg); err != nil {
		a = failed("sending the draft", err)
		// Design F5: a send that definitely did not leave (nothing sent, or
		// a 4xx) has its draft deleted; an ambiguous one keeps it, its state
		// read below.
		if definitelyNotSent(err) {
			if derr := mail.DeleteDraft(ctx, c, d.ID); derr != nil {
				a.Note += "; the draft is left: " + answerOf(derr).String()
			}
		}
	} else {
		a = ok()
	}
	st, err := mail.DraftState(ctx, c, d.ID)
	if err != nil {
		if r := answerOf(err); r.Status != 0 {
			return a, fmt.Sprintf("unknown: HTTP %d, code %d", r.Status, r.Code)
		}
		return a, "unknown: no answer"
	}
	return a, st.String()
}

// definitelyNotSent: the send failed before it could leave
// (api.ErrNotSent) or Proton refused it with a 4xx.
func definitelyNotSent(err error) bool {
	var ae *api.Error
	return errors.Is(err, api.ErrNotSent) ||
		(errors.As(err, &ae) && ae.Status >= http.StatusBadRequest && ae.Status < http.StatusInternalServerError)
}

// readInvitation opens the row: the calendar's address (the attendee who
// answers) and its key, the organizer, the attendee row of that address
// (joined by X-PM-TOKEN) and the merged VEVENT.
func readInvitation(raw json.RawMessage, acc *calendar.Access, u *keys.Unlocked) (invitation, error) {
	var w struct{ AddressKeyPacket, AddressID string }
	if err := json.Unmarshal(raw, &w); err != nil {
		return invitation{}, errors.New("decoding the event row")
	}
	inv := invitation{addressKeyPacket: w.AddressKeyPacket, addressID: w.AddressID}
	for _, a := range u.Addresses {
		if a.ID == acc.AddressID {
			inv.from = a
		}
	}
	if inv.from.Email == "" || u.AddrKRs[inv.from.ID] == nil {
		return invitation{}, errors.New("the calendar's address or its key is not the account's")
	}
	inv.kr = u.AddrKRs[inv.from.ID]
	if inv.addressKeyPacket != "" && u.AddrKRs[inv.addressID] == nil {
		return invitation{}, errors.New("the row's key is wrapped to an address whose key did not unlock")
	}
	opened, err := cards.Open(raw, acc.KR, u.AddrKRs, ownKeys(u), nil)
	if err != nil {
		return invitation{}, err
	}
	var parts [][]byte
	for _, p := range opened.Parts {
		if p.Kind != cards.Personal {
			parts = append(parts, p.Text)
		}
	}
	if inv.event, err = ical.MergeEvent(parts); err != nil {
		return invitation{}, err
	}
	org, found := inv.event.Get("ORGANIZER")
	if !found || mailto(org.Value) == "" {
		return invitation{}, errors.New("the event has no organizer: not an invitation")
	}
	inv.organizer = mailto(org.Value)
	token := ""
	for _, p := range inv.event.Props() {
		if strings.EqualFold(p.Name, "ATTENDEE") && strings.EqualFold(mailto(p.Value), inv.from.Email) {
			token = param(p.Params, "X-PM-TOKEN")
		}
	}
	for _, a := range opened.Attendees {
		if token != "" && a.Token == token {
			inv.attendeeID = a.ID
		}
	}
	if inv.attendeeID == "" {
		return invitation{}, errors.New("the calendar's address is not an attendee of the event")
	}
	return inv, nil
}

// mailto is a CAL-ADDRESS's email ("" when it is not a mailto: URI).
func mailto(v string) string {
	if len(v) < len("mailto:") || !strings.EqualFold(v[:len("mailto:")], "mailto:") {
		return ""
	}
	return strings.TrimSpace(v[len("mailto:"):])
}

// param is the value of the parameter name in a raw ";a=b;c=d" list.
func param(params, name string) string {
	for _, p := range strings.Split(params, ";") {
		if k, v, ok := strings.Cut(p, "="); ok && strings.EqualFold(k, name) {
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

// rowAfter reads the row back into res.RowAfter and records its facts
// without the row's ID. A failed read is a note, not an error: the steps
// before it are done and their answers must reach the caller.
func rowAfter(ctx context.Context, c *api.Client, rec *record.Recorder, o RSVPOptions, res *RSVPResult) error {
	row, err := events.Get(ctx, c, o.CalendarID, o.EventID)
	if err == nil {
		res.RowAfter, _, err = factsOf(row.Raw)
	}
	if err != nil { // the steps' answers are kept: the writes are done
		res.RowAfterNote = "not read: " + answerOf(err).String()
		return nil
	}
	if rec == nil {
		return nil
	}
	facts := res.RowAfter
	facts.ID = ""
	body, err := json.Marshal(map[string]any{"Code": api.CodeOK, "Row": facts})
	if err != nil {
		return err
	}
	_, err = rec.Save("e21-rsvp-row-after", record.Exchange{
		Method: http.MethodGet, Path: "/calendar/v1/{calendar}/events/{event}", Status: http.StatusOK, Body: body, At: time.Now().UTC(),
	})
	return err
}

// saveStep records one step's answer as e21-rsvp-<step>, with extra fields.
func saveStep(rec *record.Recorder, step, method, path string, a Answer, extra map[string]any) error {
	return saveAnswer(rec, "e21-rsvp-"+step, method, path, a, extra)
}

// saveAnswer records a as name: its status and codes, and extra.
func saveAnswer(rec *record.Recorder, name, method, path string, a Answer, extra map[string]any) error {
	if rec == nil || a.Status == 0 && a.Note == "" {
		return nil
	}
	// Codes only: a Note may quote a request path, with an ID in it.
	b := map[string]any{"Code": a.Code, "NoAnswer": a.Status == 0}
	for k, v := range extra {
		b[k] = v
	}
	body, err := json.Marshal(b)
	if err != nil {
		return err
	}
	_, err = rec.Save(name, record.Exchange{Method: method, Path: path, Status: a.Status, Body: body, At: time.Now().UTC()})
	return err
}

func schemeName(s gpa.EncryptionScheme) string {
	switch s {
	case gpa.InternalScheme:
		return "internal"
	case gpa.PGPMIMEScheme:
		return "pgp-mime"
	case gpa.ClearScheme:
		return "clear"
	default:
		return fmt.Sprintf("scheme-%d", s)
	}
}
