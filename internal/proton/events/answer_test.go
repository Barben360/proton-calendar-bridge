package events_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

// rawRow is the served row's fields the answer tests read.
type rawRow struct {
	ModifyTime       int64
	SharedKeyPacket  *string
	AddressKeyPacket *string
	AddressID        *string
	Attendees        []struct {
		ID     string
		Status int
	}
}

func (r *rig) row(t *testing.T, uid string) rawRow {
	t.Helper()
	rows, err := events.ListByUID(t.Context(), r.c, r.cal, uid)
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListByUID: %d rows, %v", len(rows), err)
	}
	var out rawRow
	if err := json.Unmarshal(rows[0].Raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Upgrade sends {SharedKeyPacket} alone; the row then serves it in place of
// AddressKeyPacket and AddressID. A packet the calendar key cannot open is
// refused, so the row is not left unreadable.
func TestUpgradeBody(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.f.AddEvent(r.cal, protontest.Event{UID: "u@x", Start: 1, End: 2, AddressKeyPacket: true})
	before := r.row(t, "u@x")
	if before.AddressKeyPacket == nil || before.AddressID == nil || before.SharedKeyPacket != nil {
		t.Fatalf("seed row: %+v, want an address-wrapped row", before)
	}

	t.Run("a packet the calendar key cannot open", func(t *testing.T) {
		err := events.Upgrade(t.Context(), r.c, r.cal, id, *before.AddressKeyPacket)
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Code != 2001 || errors.Is(err, events.ErrAmbiguous) {
			t.Fatalf("err = %v, want Proton's 2001, not ambiguous", err)
		}
		if got := r.row(t, "u@x"); got.AddressKeyPacket == nil || got.SharedKeyPacket != nil {
			t.Errorf("row after the refusal: %+v, want it untouched", got)
		}
	})

	packet, err := cards.Rewrap(*before.AddressKeyPacket, r.signer, r.calKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := events.Upgrade(t.Context(), r.c, r.cal, id, packet); err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	calls := r.f.UpgradeCalls()
	if len(calls) != 2 {
		t.Fatalf("%d upgrade calls, want 2 (the refused one and this)", len(calls))
	}
	last := calls[1]
	if last.CalendarID != r.cal || last.EventID != id {
		t.Errorf("call went to %s/%s, want %s/%s", last.CalendarID, last.EventID, r.cal, id)
	}
	if len(last.Body) != 1 {
		t.Errorf("body fields %v, want SharedKeyPacket alone", keys(last.Body))
	}
	var sent string
	if err := json.Unmarshal(last.Body["SharedKeyPacket"], &sent); err != nil || sent != packet {
		t.Errorf("SharedKeyPacket sent %q (%v), want the rewrapped packet", sent, err)
	}
	after := r.row(t, "u@x")
	if after.SharedKeyPacket == nil || *after.SharedKeyPacket != packet || after.AddressKeyPacket != nil || after.AddressID != nil {
		t.Errorf("row after: %+v, want SharedKeyPacket only", after)
	}
	if after.ModifyTime <= before.ModifyTime {
		t.Errorf("ModifyTime %d, was %d: want it moved", after.ModifyTime, before.ModifyTime)
	}
	if n := len(r.f.SyncCalls()); n != 0 {
		t.Errorf("%d sync calls, want none", n)
	}
}

func TestUpgradeSendsNothingForEmptyArguments(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	for _, a := range [][3]string{{"", "e", "p"}, {r.cal, "", "p"}, {r.cal, "e", ""}} {
		if err := events.Upgrade(t.Context(), r.c, a[0], a[1], a[2]); err == nil {
			t.Errorf("Upgrade%q = nil, want an error", a)
		}
	}
	if n := len(r.f.UpgradeCalls()); n != 0 {
		t.Errorf("%d calls sent, want none", n)
	}
}

// PutAttendeeStatus sets the attendee row's status; an UpdateTime older
// than the stored one and an unknown attendee are Proton's refusals.
func TestPutAttendeeStatus(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.f.AddEvent(r.cal, protontest.Event{UID: "a@x", Start: 1, End: 2, Card: "UID:a@x\r\n" +
		"ORGANIZER;CN=O:mailto:o@x\r\nATTENDEE;X-PM-TOKEN=tok1;PARTSTAT=NEEDS-ACTION:mailto:me@x\r\n"})
	before := r.row(t, "a@x")
	if len(before.Attendees) != 1 || before.Attendees[0].Status != events.StatusNeedsAction {
		t.Fatalf("seed attendees %+v, want one NEEDS-ACTION", before.Attendees)
	}
	att := before.Attendees[0].ID

	if err := events.PutAttendeeStatus(t.Context(), r.c, r.cal, id, att, events.StatusAccepted, 2000); err != nil {
		t.Fatalf("PutAttendeeStatus: %v", err)
	}
	after := r.row(t, "a@x")
	if after.Attendees[0].Status != 3 {
		t.Errorf("status = %d, want 3", after.Attendees[0].Status)
	}
	if after.ModifyTime <= before.ModifyTime {
		t.Errorf("ModifyTime %d, was %d: want it moved", after.ModifyTime, before.ModifyTime)
	}
	calls := r.f.AttendeeCalls()
	if len(calls) != 1 || calls[0] != (protontest.AttendeeCall{CalendarID: r.cal, EventID: id, AttendeeID: att, Status: 3, UpdateTime: 2000}) {
		t.Errorf("calls = %+v", calls)
	}

	code := func(err error) int {
		t.Helper()
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Status != http.StatusUnprocessableEntity || errors.Is(err, events.ErrAmbiguous) {
			t.Fatalf("err = %v, want Proton's 422, not ambiguous", err)
		}
		return ae.Code
	}
	if got := code(events.PutAttendeeStatus(t.Context(), r.c, r.cal, id, att, events.StatusDeclined, 1999)); got != 2001 {
		t.Errorf("older UpdateTime: code %d, want 2001", got)
	}
	if s := r.row(t, "a@x").Attendees[0].Status; s != 3 {
		t.Errorf("status after a refused older write = %d, want 3 kept", s)
	}
	if got := code(events.PutAttendeeStatus(t.Context(), r.c, r.cal, id, "nope", events.StatusDeclined, 3000)); got != 2501 {
		t.Errorf("unknown attendee: code %d, want 2501", got)
	}
	if err := events.PutAttendeeStatus(t.Context(), r.c, r.cal, id, att, events.StatusTentative, 2000); err != nil {
		t.Errorf("an equal UpdateTime: %v, want it accepted", err)
	}
	if err := events.PutAttendeeStatus(t.Context(), r.c, r.cal, id, "", 3, 1); err == nil {
		t.Error("an empty attendee ID: nil, want an error")
	}
	if n := len(r.f.AttendeeCalls()); n != 4 {
		t.Errorf("%d calls recorded, want 4 (the empty ID sent nothing)", n)
	}
}

// A 5xx may have been applied: ErrAmbiguous, sent once.
func TestAnswerCallsAmbiguity(t *testing.T) {
	t.Parallel()
	c, n := scripted(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusBadGateway, `{"Code":2500,"Error":"x"}`)
	})
	if err := events.Upgrade(t.Context(), c, "cal", "row", "pkt"); !errors.Is(err, events.ErrAmbiguous) {
		t.Errorf("Upgrade err = %v, want ErrAmbiguous", err)
	}
	if err := events.PutAttendeeStatus(t.Context(), c, "cal", "row", "att", 3, 1); !errors.Is(err, events.ErrAmbiguous) {
		t.Errorf("PutAttendeeStatus err = %v, want ErrAmbiguous", err)
	}
	if n.Load() != 2 {
		t.Errorf("%d requests, want 2 (never retried)", n.Load())
	}
}
