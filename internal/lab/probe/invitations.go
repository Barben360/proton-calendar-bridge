package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/lab/record"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
)

// E20 probes: what the invitations feature may rely on. They read facts
// (field names, flags, counts), never message or event content.

// MailAccessResult is what MailAccess measured.
type MailAccessResult struct {
	// Scopes is the list the saved session holds: the login answer's,
	// before any two-factor step.
	Scopes       []string `json:"scopes"`
	HasMailScope bool     `json:"has_mail_scope"`
	// SessionScopes is the list GET /core/v4/auth/scopes answers now, after
	// any two-factor step (issue #133); nil when that request failed
	// (AuthScopes says how).
	SessionScopes        []string `json:"session_scopes"`
	HasMailScopeSession  bool     `json:"has_mail_scope_session"`
	AuthScopes           Access   `json:"auth_scopes"`
	Messages             Access   `json:"messages"`
	MessageFields        []string `json:"message_fields"`
	AttachmentInfo       bool     `json:"attachment_info"`
	SenderIsProton       bool     `json:"sender_is_proton"`
	CoreEvents           Access   `json:"core_events"`
	CoreEventHasMessages bool     `json:"core_event_has_messages"`
	Settings             Access   `json:"settings"`
	AutoImportInvite     *int     `json:"auto_import_invite"`
}

// probeGet is one GET through c: a Proton refusal is a measurement (the
// Access, nil body), any other failure an error. A good answer is recorded
// as the synthesised body keep returns (nil keep: the answer itself), never
// as the raw answer when that holds message content.
func probeGet(ctx context.Context, c *api.Client, st *statusRecorder, rec *record.Recorder, step, path string,
	q url.Values, keep func(raw json.RawMessage) ([]byte, error)) (Access, json.RawMessage, error) {
	var raw json.RawMessage
	err := c.Get(ctx, path, q, &raw)
	var ae *api.Error
	if errors.As(err, &ae) {
		return Access{Path: path, Status: ae.Status, Code: ae.Code}, nil, nil
	}
	if err != nil {
		return Access{Path: path}, nil, err
	}
	a := Access{Path: path, Status: st.status(), Code: api.CodeOK}
	body := []byte(raw)
	if keep != nil { // always: it is also how the caller's measurement is taken
		if body, err = keep(raw); err != nil {
			return a, raw, err
		}
	}
	if rec != nil {
		if _, err := rec.Save("e20-"+step, record.Exchange{
			Method: http.MethodGet, Path: path, Query: q, Status: a.Status, Body: body, At: time.Now().UTC(),
		}); err != nil {
			return a, raw, err
		}
	}
	return a, raw, nil
}

// keyNames is the sorted top-level key names of a JSON object.
func keyNames(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// MailAccess asks whether the saved session may read mail (the invitation
// emails an Proton-to-Proton invitation arrives as), which fields a message
// list row has, whether the core event stream carries messages, and the
// account's AutoImportInvite setting. Only field names and flags leave it.
func MailAccess(ctx context.Context, s *session.Session, rec *record.Recorder) (MailAccessResult, error) {
	res := MailAccessResult{Scopes: s.Scopes, HasMailScope: slices.Contains(s.Scopes, "mail")}
	hc, st := newRecorder()
	c, err := s.API(hc, nil)
	if err != nil {
		return res, err
	}

	// The session's scopes as Proton holds them now: the saved list is the
	// login answer's, from before the two-factor step.
	var scopes json.RawMessage
	res.AuthScopes, scopes, err = probeGet(ctx, c, st, rec, "auth-scopes", "/core/v4/auth/scopes", nil, nil)
	if err != nil {
		return res, err
	}
	if !res.AuthScopes.Failed() {
		var body struct{ Scopes []string }
		if err := json.Unmarshal(scopes, &body); err != nil {
			return res, fmt.Errorf("decoding the session's scopes: %w", err)
		}
		res.SessionScopes = body.Scopes
		res.HasMailScopeSession = slices.Contains(body.Scopes, "mail")
	}

	// The message list: field names only.
	var first map[string]json.RawMessage
	res.Messages, _, err = probeGet(ctx, c, st, rec, "messages", "/mail/v4/messages", url.Values{"Limit": {"1"}},
		func(raw json.RawMessage) ([]byte, error) {
			var body struct{ Messages []map[string]json.RawMessage }
			if err := json.Unmarshal(raw, &body); err != nil {
				return nil, fmt.Errorf("decoding the message list: %w", err)
			}
			if len(body.Messages) > 0 {
				first = body.Messages[0]
			}
			return json.Marshal(map[string]any{"Code": api.CodeOK, "MessageFields": keyNames(first)})
		})
	if err != nil {
		return res, err
	}
	res.MessageFields = keyNames(first)
	_, res.AttachmentInfo = first["AttachmentInfo"]
	var sender struct{ IsProton *int }
	_ = json.Unmarshal(first["Sender"], &sender)
	res.SenderIsProton = sender.IsProton != nil

	// The core event stream: does an event carry a Messages key?
	var latest json.RawMessage
	res.CoreEvents, latest, err = probeGet(ctx, c, st, rec, "core-latest", "/core/v4/events/latest", nil, nil)
	if err != nil {
		return res, err
	}
	var head struct{ EventID string }
	_ = json.Unmarshal(latest, &head)
	if res.CoreEvents.Failed() || head.EventID == "" {
		if !res.CoreEvents.Failed() {
			res.CoreEvents.Skipped = "no event ID"
		}
	} else {
		var ev json.RawMessage
		res.CoreEvents, ev, err = probeGet(ctx, c, st, rec, "core-event", "/core/v4/events/"+url.PathEscape(head.EventID), nil,
			func(raw json.RawMessage) ([]byte, error) {
				var m map[string]json.RawMessage
				if err := json.Unmarshal(raw, &m); err != nil {
					return nil, fmt.Errorf("decoding the core event: %w", err)
				}
				return json.Marshal(map[string]any{"Code": api.CodeOK, "EventKeys": keyNames(m)})
			})
		if err != nil {
			return res, err
		}
		var m map[string]json.RawMessage
		_ = json.Unmarshal(ev, &m)
		_, res.CoreEventHasMessages = m["Messages"]
	}

	// The calendar user settings.
	var set json.RawMessage
	res.Settings, set, err = probeGet(ctx, c, st, rec, "settings-calendar", "/settings/calendar", nil, nil)
	if err != nil {
		return res, err
	}
	var sb struct {
		CalendarUserSettings struct{ AutoImportInvite *int }
	}
	_ = json.Unmarshal(set, &sb)
	res.AutoImportInvite = sb.CalendarUserSettings.AutoImportInvite
	return res, nil
}

// RowFacts is what an event row says about itself, without any content.
type RowFacts struct {
	ID                   string `json:"id"`
	UID                  string `json:"uid_hash"` // first 12 hex of SHA-256 of the UID
	CreateTime           int64  `json:"create_time"`
	ModifyTime           int64  `json:"modify_time"`
	IsOrganizer          int    `json:"is_organizer"`
	HasSharedKeyPacket   bool   `json:"has_shared_key_packet"`
	HasAddressKeyPacket  bool   `json:"has_address_key_packet"`
	HasCalendarKeyPacket bool   `json:"has_calendar_key_packet"`
	HasAddressID         bool   `json:"has_address_id"`
	HasSharedEventID     bool   `json:"has_shared_event_id"`
	RecurrenceID         *int64 `json:"recurrence_id"`
	Attendees            []struct {
		Status int `json:"status"`
	} `json:"attendee_statuses"`
	Parts map[string]int `json:"parts"`
	// Notifications is the row's Notifications as read back: nil when
	// Proton answers null (the calendar's defaults), else their count.
	Notifications *int `json:"notifications"`
}

func present(raw json.RawMessage) bool {
	s := string(raw)
	return s != "" && s != "null" && s != `""`
}

var partKinds = [4]string{"clear", "encrypted", "signed", "encrypted_signed"}

func factsOf(raw json.RawMessage) (RowFacts, int64, error) {
	var w struct {
		ID               string
		UID              string
		CreateTime       int64
		ModifyTime       int64
		IsOrganizer      int
		SharedKeyPacket  json.RawMessage
		AddressKeyPacket json.RawMessage
		CalendarKeyPacket,
		AddressID,
		SharedEventID json.RawMessage
		RecurrenceID *int64
		Attendees    []struct{ Status int }
		SharedEvents,
		CalendarEvents []struct{ Type int }
		PersonalEvents []json.RawMessage
		Notifications  *[]json.RawMessage
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return RowFacts{}, 0, fmt.Errorf("decoding an event row: %w", err)
	}
	sum := sha256.Sum256([]byte(w.UID))
	f := RowFacts{
		ID: w.ID, UID: hex.EncodeToString(sum[:])[:12], CreateTime: w.CreateTime, ModifyTime: w.ModifyTime,
		IsOrganizer: w.IsOrganizer, HasSharedKeyPacket: present(w.SharedKeyPacket),
		HasAddressKeyPacket: present(w.AddressKeyPacket), HasCalendarKeyPacket: present(w.CalendarKeyPacket),
		HasAddressID: present(w.AddressID), HasSharedEventID: present(w.SharedEventID), RecurrenceID: w.RecurrenceID,
		Parts: map[string]int{"personal": len(w.PersonalEvents)},
	}
	if w.Notifications != nil {
		n := len(*w.Notifications)
		f.Notifications = &n
	}
	for _, a := range w.Attendees {
		f.Attendees = append(f.Attendees, struct {
			Status int `json:"status"`
		}{a.Status})
	}
	kind := func(prefix string, parts []struct{ Type int }) {
		for _, p := range parts { // Type: 0 clear, 1 encrypted, 2 signed, 3 encrypted and signed
			if p.Type < 0 || p.Type >= len(partKinds) {
				f.Parts[prefix+"_unknown"]++ // never folded into a known kind
				continue
			}
			f.Parts[prefix+"_"+partKinds[p.Type]]++
		}
	}
	kind("shared", w.SharedEvents)
	kind("calendar", w.CalendarEvents)
	return f, w.ModifyTime, nil
}

// InvitationRows lists the calendar's rows through the listing pcb's feed
// uses and reports the facts of those modified at or after since: which key
// packets they carry, their attendees' statuses and their card parts, never
// a UID or any content.
func InvitationRows(ctx context.Context, s *session.Session, rec *record.Recorder, calID string, since time.Time) ([]RowFacts, error) {
	hc, _ := newRecorder()
	c, err := s.API(hc, nil)
	if err != nil {
		return nil, err
	}
	l, err := events.List(ctx, c, calID)
	if err != nil {
		return nil, err
	}
	out := []RowFacts{}
	for _, r := range l.Rows {
		f, mod, err := factsOf(r.Raw)
		if err != nil {
			return nil, err
		}
		if mod >= since.Unix() {
			out = append(out, f)
		}
	}
	if rec != nil {
		body, err := json.Marshal(map[string]any{"Code": api.CodeOK, "Rows": out})
		if err != nil {
			return nil, err
		}
		if _, err := rec.Save("e20-invitation-rows", record.Exchange{
			Method: http.MethodGet, Path: "/calendar/v1/" + url.PathEscape(calID) + "/events",
			Query: url.Values{"Since": {since.UTC().Format(time.RFC3339)}}, Status: http.StatusOK, Body: body, At: time.Now().UTC(),
		}); err != nil {
			return out, err
		}
	}
	return out, nil
}

// InvitationAlarm writes one personal alarm (a Trigger of minutes before the
// start) on the event: whether Proton lets an invitee set a notification on
// an invited event. It writes, so the caller asks for --yes first.
func InvitationAlarm(ctx context.Context, s *session.Session, rec *record.Recorder, calID, eventID string, minutes int) (Answer, error) {
	hc, st := newRecorder()
	c, err := s.API(hc, nil)
	if err != nil {
		return Answer{}, err
	}
	path := "/calendar/v1/" + url.PathEscape(calID) + "/events/" + url.PathEscape(eventID) + "/personal"
	body := json.RawMessage(fmt.Sprintf(`{"Notifications":[{"Type":1,"Trigger":"-PT%dM"}],"Color":null}`, minutes))
	var out struct{ Code int }
	var a Answer
	if err := c.PutOnce(ctx, path, body, &out); err != nil {
		a = answerOf(err)
	} else {
		a = Answer{Status: st.status(), Code: out.Code}
	}
	if rec != nil && a.Status != 0 {
		b, _ := json.Marshal(map[string]any{"Code": a.Code})
		if _, err := rec.Save("e20-invitation-alarm", record.Exchange{
			Method: http.MethodPut, Path: path, Status: a.Status, Body: b, At: time.Now().UTC(),
		}); err != nil {
			return a, err
		}
	}
	return a, nil
}
