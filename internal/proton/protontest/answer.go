package protontest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
)

// UpgradeCall is one request PUT …/events/{id}/upgrade received: its body's
// top-level fields, raw.
type UpgradeCall struct {
	CalendarID, EventID string
	Body                map[string]json.RawMessage // nil when the body was not a JSON object
}

// AttendeeCall is one request PUT …/events/{id}/attendees/{attendeeID}
// received. Status and UpdateTime are 0 when the body did not carry them.
type AttendeeCall struct {
	CalendarID, EventID, AttendeeID string
	Status                          int
	UpdateTime                      int64
}

// UpgradeCalls returns every request the upgrade endpoint received, in
// order: a copy the caller may change.
func (f *Fake) UpgradeCalls() []UpgradeCall {
	f.cal.mu.Lock()
	defer f.cal.mu.Unlock()
	out := make([]UpgradeCall, len(f.cal.upgrades))
	for i, c := range f.cal.upgrades {
		out[i] = UpgradeCall{CalendarID: c.CalendarID, EventID: c.EventID, Body: maps.Clone(c.Body)}
	}
	return out
}

// AttendeeCalls returns every request the attendees endpoint received, in
// order: a copy the caller may change.
func (f *Fake) AttendeeCalls() []AttendeeCall {
	f.cal.mu.Lock()
	defer f.cal.mu.Unlock()
	return append([]AttendeeCall(nil), f.cal.attCalls...)
}

// serveUpgrade answers PUT /calendar/v1/{cal}/events/{id}/upgrade, which
// moves an auto-added row's shared session key from our address key to the
// calendar key (research 2026-12-09, Proton's web app: {"SharedKeyPacket"},
// nothing else). Assumptions (not measured live; E20): the packet must open
// with the calendar's primary key, else 422/2001, as a key the server
// cannot use; a row that has no AddressKeyPacket is refused 2001; the row
// then serves SharedKeyPacket and neither AddressKeyPacket nor AddressID.
// It moves ModifyTime, not LastEditTime, and records an update in the feed.
// Caller holds f.cal.mu.
func (f *Fake) serveUpgrade(w http.ResponseWriter, r *http.Request, cal *calendarRec, s *eventState, id string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: cannot read the body")
		return
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields) // not an object: nil, refused below
	f.cal.upgrades = append(f.cal.upgrades, UpgradeCall{CalendarID: cal.id, EventID: id, Body: fields})
	var req struct{ SharedKeyPacket string }
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || fields == nil || req.SharedKeyPacket == "" {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: the upgrade body is {SharedKeyPacket} alone")
		return
	}
	if !cal.writable() {
		reply(w, http.StatusForbidden, http.StatusForbidden, "fake: our member cannot write to this calendar")
		return
	}
	i := s.find(id)
	if i < 0 {
		reply(w, http.StatusUnprocessableEntity, codeGone, "Event does not exist")
		return
	}
	row := s.rows[i]
	if err := f.ensureParts(cal, row); err != nil {
		f.t.Errorf("protontest: event parts: %v", err)
		reply(w, http.StatusInternalServerError, 0, "fake: cannot build the event parts")
		return
	}
	if p, _ := row.parts["AddressKeyPacket"].(string); p == "" {
		reply(w, http.StatusUnprocessableEntity, codeInvalid, "fake: the row has no AddressKeyPacket to upgrade")
		return
	}
	kp, err := base64.StdEncoding.DecodeString(req.SharedKeyPacket)
	kr, kerr := cal.primaryRing()
	if err != nil || kerr != nil {
		reply(w, http.StatusUnprocessableEntity, codeInvalid, "fake: SharedKeyPacket is not a key packet")
		return
	}
	if _, err := kr.DecryptSessionKey(kp); err != nil {
		reply(w, http.StatusUnprocessableEntity, codeInvalid, "fake: SharedKeyPacket does not open with the calendar key")
		return
	}
	row.parts["SharedKeyPacket"] = req.SharedKeyPacket
	row.parts["AddressKeyPacket"], row.parts["AddressID"] = nil, nil
	row.modify = f.tick()
	s.record(id, actionUpdate)
	out, ok := f.rowJSON(cal, row)
	if !ok {
		reply(w, http.StatusInternalServerError, 0, "fake: cannot build the event parts")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"Code": codeOK, "Event": out})
}

// serveAttendee answers PUT /calendar/v1/{cal}/events/{id}/attendees/{aid},
// the member's answer on its attendee row: {"Status", "UpdateTime"}.
// Assumptions (not measured live; E20): a field outside the two is refused
// (2001); an UpdateTime older than the one stored is refused 422/2001; an
// unknown attendee ID answers 422/2501. It moves ModifyTime and records an
// update in the feed. Caller holds f.cal.mu.
func (f *Fake) serveAttendee(w http.ResponseWriter, r *http.Request, cal *calendarRec, s *eventState, id, attID string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: cannot read the body")
		return
	}
	var req struct {
		Status     *int
		UpdateTime *int64
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	decodeErr := dec.Decode(&req)
	call := AttendeeCall{CalendarID: cal.id, EventID: id, AttendeeID: attID}
	if req.Status != nil {
		call.Status = *req.Status
	}
	if req.UpdateTime != nil {
		call.UpdateTime = *req.UpdateTime
	}
	f.cal.attCalls = append(f.cal.attCalls, call)
	if decodeErr != nil || req.Status == nil || req.UpdateTime == nil || *req.Status < 0 || *req.Status > 3 {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: the attendee body is {Status 0-3, UpdateTime}")
		return
	}
	if !cal.writable() {
		reply(w, http.StatusForbidden, http.StatusForbidden, "fake: our member cannot write to this calendar")
		return
	}
	i := s.find(id)
	if i < 0 {
		reply(w, http.StatusUnprocessableEntity, codeGone, "Event does not exist")
		return
	}
	row := s.rows[i]
	if err := f.ensureParts(cal, row); err != nil {
		f.t.Errorf("protontest: event parts: %v", err)
		reply(w, http.StatusInternalServerError, 0, "fake: cannot build the event parts")
		return
	}
	var target map[string]any
	atts, _ := row.parts["Attendees"].([]any)
	for _, a := range atts {
		if m, ok := a.(map[string]any); ok && m["ID"] == attID {
			target = m
		}
	}
	if target == nil {
		reply(w, http.StatusUnprocessableEntity, codeGone, "Attendee does not exist")
		return
	}
	if *req.UpdateTime < row.attUpdate[attID] {
		reply(w, http.StatusUnprocessableEntity, codeInvalid, "fake: UpdateTime is older than the stored one")
		return
	}
	if row.attUpdate == nil {
		row.attUpdate = map[string]int64{}
	}
	row.attUpdate[attID] = *req.UpdateTime
	target["Status"] = *req.Status
	row.modify = f.tick()
	s.record(id, actionUpdate)
	writeJSON(w, http.StatusOK, map[string]any{"Code": codeOK})
}
