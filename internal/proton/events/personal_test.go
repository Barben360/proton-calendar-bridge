package events_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

// PutPersonal writes a row's alarms alone (design §6.1: Proton's own way
// for an invitation): the body is {Notifications, Color}, Color as given
// (the row's colour, or null), no card part, so another author's parts are
// never re-signed. An empty list is [] (no alarm), never null (the
// calendar's defaults).
func TestPutPersonalBody(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.f.AddEvent(r.cal, protontest.Event{UID: "p@x", Start: 1, End: 2, AddressKeyPacket: true,
		Notifications: []protontest.Notification{{Type: 1, Trigger: "-PT30M"}}})
	stored := func() (notifications string, modify int64) {
		t.Helper()
		rows, err := events.ListByUID(t.Context(), r.c, r.cal, "p@x")
		if err != nil || len(rows) != 1 {
			t.Fatalf("ListByUID: %d rows, %v", len(rows), err)
		}
		var f struct {
			Notifications json.RawMessage
			ModifyTime    int64
		}
		if err := json.Unmarshal(rows[0].Raw, &f); err != nil {
			t.Fatal(err)
		}
		return string(f.Notifications), f.ModifyTime
	}
	_, before := stored()

	if err := events.PutPersonal(t.Context(), r.c, r.cal, id, nil, events.Null[string]()); err != nil {
		t.Fatalf("PutPersonal(none): %v", err)
	}
	n, after := stored()
	if n != "[]" {
		t.Errorf("after an empty list: Notifications = %s, want []", n)
	}
	if after <= before {
		t.Errorf("ModifyTime %d, was %d: want it moved", after, before)
	}
	if err := events.PutPersonal(t.Context(), r.c, r.cal, id, events.NotificationList{{Type: 1, Trigger: "-PT10M"}}, events.Value("#3CBB3A")); err != nil {
		t.Fatalf("PutPersonal(-PT10M): %v", err)
	}
	if n, _ := stored(); n != `[{"Type":1,"Trigger":"-PT10M"}]` {
		t.Errorf("after -PT10M: Notifications = %s", n)
	}

	calls := r.f.PersonalCalls()
	if len(calls) != 2 {
		t.Fatalf("%d personal calls, want 2", len(calls))
	}
	colors := []string{"null", `"#3CBB3A"`}
	for i, want := range []string{"[]", `[{"Type":1,"Trigger":"-PT10M"}]`} {
		c := calls[i]
		if c.CalendarID != r.cal || c.EventID != id {
			t.Errorf("call %d went to %s/%s, want %s/%s", i, c.CalendarID, c.EventID, r.cal, id)
		}
		if got := string(c.Body["Notifications"]); got != want {
			t.Errorf("call %d: Notifications %s, want %s", i, got, want)
		}
		if got, ok := c.Body["Color"]; !ok || string(got) != colors[i] {
			t.Errorf("call %d: Color %s (present %v), want %s", i, got, ok, colors[i])
		}
		if len(c.Body) != 2 {
			t.Errorf("call %d: body fields %v, want Notifications and Color alone (no SharedEventContent)", i, keys(c.Body))
		}
	}
	if n := len(r.f.SyncCalls()); n != 0 {
		t.Errorf("%d sync calls, want none", n)
	}

	t.Run("an unknown row", func(t *testing.T) {
		err := events.PutPersonal(t.Context(), r.c, r.cal, "no-such-row", nil, events.Null[string]())
		var ae *api.Error
		if !errors.As(err, &ae) || ae.Status != http.StatusUnprocessableEntity || errors.Is(err, events.ErrAmbiguous) {
			t.Errorf("err = %v, want Proton's 422, not ambiguous", err)
		}
	})
	t.Run("empty IDs send nothing", func(t *testing.T) {
		sent := len(r.f.PersonalCalls())
		for _, ids := range [][2]string{{"", id}, {r.cal, ""}} {
			if err := events.PutPersonal(t.Context(), r.c, ids[0], ids[1], nil, events.Null[string]()); err == nil {
				t.Errorf("PutPersonal(%q, %q) = nil, want an error", ids[0], ids[1])
			}
		}
		if n := len(r.f.PersonalCalls()) - sent; n != 0 {
			t.Errorf("%d calls sent, want none", n)
		}
	})
}

// A 5xx after the send may have been applied: ErrAmbiguous, as Sync's.
func TestPutPersonalAmbiguity(t *testing.T) {
	t.Parallel()
	c, n := scripted(t, func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusBadGateway, `{"Code":2500,"Error":"x"}`)
	})
	err := events.PutPersonal(t.Context(), c, "cal", "row", nil, events.Null[string]())
	if !errors.Is(err, events.ErrAmbiguous) {
		t.Errorf("err = %v, want ErrAmbiguous", err)
	}
	if n.Load() != 1 {
		t.Errorf("%d requests, want one (never retried)", n.Load())
	}
}

func keys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// PutPersonalDefaults sends "Notifications": null: the row takes the
// calendar's default alarms (Proton's rule on an accepted invitation).
func TestPutPersonalDefaults(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	id := r.f.AddEvent(r.cal, protontest.Event{UID: "d@x", Start: 1, End: 2, AddressKeyPacket: true,
		Notifications: []protontest.Notification{{Type: 1, Trigger: "-PT30M"}}})
	if err := events.PutPersonalDefaults(t.Context(), r.c, r.cal, id, events.Value("#3CBB3A")); err != nil {
		t.Fatalf("PutPersonalDefaults: %v", err)
	}
	calls := r.f.PersonalCalls()
	if len(calls) != 1 || string(calls[0].Body["Notifications"]) != "null" || string(calls[0].Body["Color"]) != `"#3CBB3A"` || len(calls[0].Body) != 2 {
		t.Fatalf("personal calls %+v, want one with Notifications null and the colour", calls)
	}
	rows, err := events.ListByUID(t.Context(), r.c, r.cal, "d@x")
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListByUID: %d rows, %v", len(rows), err)
	}
	var f struct{ Notifications json.RawMessage }
	if err := json.Unmarshal(rows[0].Raw, &f); err != nil || string(f.Notifications) != "null" {
		t.Errorf("the row's Notifications %s, %v; want null", f.Notifications, err)
	}
	if err := events.PutPersonalDefaults(t.Context(), r.c, "", id, events.Null[string]()); err == nil || len(r.f.PersonalCalls()) != 1 {
		t.Errorf("an empty calendar ID = %v, want an error and nothing sent", err)
	}
}
