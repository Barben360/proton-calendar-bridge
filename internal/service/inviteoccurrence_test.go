package service_test

// The occurrences of a series whose guests pcb emails, over CalDAV: what each
// guest receives, in what order the calls go, and the rows Proton holds in the
// end, wherever a run stops.

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

const (
	week     = 7 * 24 * 3600
	fiveRule = "FREQ=WEEKLY;COUNT=5"
)

// weekly seeds the meeting as a weekly series of five; its dates in moved were
// moved an hour later (SEQUENCE 1), with the same guests.
func weekly(moved []int64, guests ...string) func(*protontest.Fake, string) {
	return func(f *protontest.Fake, cal string) {
		withDora(f, cal)
		e := meeting(base, guests...)
		e.RRule, e.Card = fiveRule, e.Card+"\r\nRRULE:"+fiveRule
		f.AddEvent(cal, e)
		for _, n := range moved {
			rid := base + n*week
			e := meeting(rid+3600, guests...)
			e.RecurrenceID = &rid
			e.Card = strings.Replace(e.Card, "SEQUENCE:0", "SEQUENCE:1", 1) + "\r\nRECURRENCE-ID:" + stamp(rid)
			f.AddEvent(cal, e)
		}
	}
}

func newSeriesRig(t *testing.T, moved []int64, guests ...string) *inviteRig {
	t.Helper()
	return newInviteRig(t, inviteOptions{seed: weekly(moved, guests...)})
}

// vevent is the VEVENT of body for the nth date, the series' for n = 0.
func vevent(t *testing.T, body string, n int64) string {
	t.Helper()
	for _, ev := range strings.Split(body, "BEGIN:VEVENT\r\n")[1:] {
		ev, _, _ = strings.Cut(ev, "END:VEVENT")
		if want := map[bool]string{false: stamp(base + n*week)}[n == 0]; line(ev, "RECURRENCE-ID") == want {
			return "BEGIN:VEVENT\r\n" + ev + "END:VEVENT\r\n"
		}
	}
	return ""
}

// moving is body with its nth date made by dur later than the series has it, as
// a calendar app changes one occurrence: a copy of the series.
func moving(t *testing.T, body string, n, dur int64) string {
	t.Helper()
	if old := vevent(t, body, n); old != "" {
		body = strings.Replace(body, old, "", 1)
	}
	ev, at := vevent(t, body, 0), base+n*week
	var out []string
	for _, l := range strings.Split(ev, "\r\n") {
		switch name, _, _ := strings.Cut(l, ":"); name {
		case "RRULE", "EXDATE":
		case "DTSTART":
			out = append(out, "RECURRENCE-ID:"+stamp(at), "DTSTART:"+stamp(at+dur))
		case "DTEND":
			out = append(out, "DTEND:"+stamp(at+dur+3600))
		default:
			out = append(out, l)
		}
	}
	return strings.Replace(body, "END:VCALENDAR", strings.Join(out, "\r\n")+"END:VCALENDAR", 1)
}

// excluding is body with its nth date deleted.
func excluding(t *testing.T, body string, n int64) string {
	t.Helper()
	if old := vevent(t, body, n); old != "" {
		body = strings.Replace(body, old, "", 1)
	}
	return strings.Replace(body, "RRULE:", "EXDATE:"+stamp(base+n*week)+"\r\nRRULE:", 1)
}

// rows are the meeting's as Proton holds them, by date: 0 for the series.
func (a *inviteRig) rows(t *testing.T) map[int64]held {
	t.Helper()
	out := map[int64]held{}
	for _, row := range a.proton(t, meetUID) {
		n := int64(0)
		if row.RecurrenceID != nil {
			n = (*row.RecurrenceID - base) / week
		}
		if _, twice := out[n]; twice {
			t.Errorf("Proton holds two rows for date %d", n)
		}
		out[n] = a.opened(t, row)
	}
	return out
}

// wantDates: Proton holds the series and these dates, all with guests.
func (a *inviteRig) wantDates(t *testing.T, dates []int64, guests ...string) map[int64]held {
	t.Helper()
	rows := a.rows(t)
	if len(rows) != len(dates)+1 {
		t.Fatalf("Proton holds %d rows, want the series and the dates %v", len(rows), dates)
	}
	for _, n := range append([]int64{0}, dates...) {
		h, ok := rows[n]
		if !ok {
			t.Fatalf("Proton lacks the row of date %d", n)
		}
		// A date made for the save has its guests in the app's order.
		if got := h.guests(); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(guests))) || len(h.statuses) != len(guests) {
			t.Errorf("date %d has the guests %v with the statuses %v, want %v", n, got, h.statuses, guests)
		}
	}
	return rows
}

// icsOf is what email received in the ith email, one VEVENT per event.
func (a *inviteRig) icsOf(t *testing.T, i int, email string) (method string, vevents []string) {
	t.Helper()
	sent := a.f.SentMail()
	if i >= len(sent) {
		t.Fatalf("%d emails were sent, want more than %d", len(sent), i)
	}
	ics := unfold(sent[i].Opened[email].ICS)
	for _, ev := range strings.Split(ics, "BEGIN:VEVENT\r\n")[1:] {
		ev, _, _ = strings.Cut(ev, "END:VEVENT")
		vevents = append(vevents, ev)
	}
	return line(ics, "METHOD"), vevents
}

// wantEvent: ev, a VEVENT a guest received, has these values; "" for a line it
// must lack.
func wantEvent(t *testing.T, ev string, want map[string]string) {
	t.Helper()
	for name, value := range want {
		if got := line(ev, name); got != value {
			t.Errorf("%s = %q, want %q in\n%s", name, got, value, ev)
		}
	}
}

// One occurrence is moved: its row is made without guests, the guests get it
// alone, then they are written on it.
func TestInviteMoveOccurrence(t *testing.T) {
	t.Parallel()
	t.Run("a new exception", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, nil, bob, dora)
		before := a.rows(t)[0]
		wantAnswer(t, a.save(t, moving(t, a.body(t), 2, 7200)), http.StatusNoContent, "")
		if o := a.order(); !slices.Equal(o, []string{"sync", "send", "sync"}) {
			t.Errorf("writes %v, want the occurrence, the email, then its guests", o)
		}
		if got := a.emails(); !slices.Equal(got, []string{"update:" + bob + "," + dora}) {
			t.Fatalf("sent %v, want one update to both", got)
		}
		calls := a.f.SyncCalls()
		if ops := calls[0].Body.Events; len(ops) != 1 || ops[0].ID != "" || len(ops[0].Event.Attendees) != 0 || len(ops[0].Event.AttendeesEventContent) != 0 || len(ops[0].Event.AddedProtonAttendees) != 0 {
			t.Errorf("before the email Proton was sent %+v, want the occurrence made without guests", ops)
		}
		packets := 0
		for _, op := range calls[1].Body.Events {
			for _, g := range op.Event.AddedProtonAttendees {
				if packets++; g.Email != dora {
					t.Errorf("%s was given a key, want dora alone", g.Email)
				}
			}
		}
		if packets != 1 {
			t.Errorf("%d keys given, want the occurrence's to dora", packets)
		}
		rows := a.wantDates(t, []int64{2}, bob, dora)
		if rows[0].value("SEQUENCE") != before.value("SEQUENCE") || rows[0].value("EXDATE") != "" || rows[0].id != before.id {
			t.Errorf("the series changed: %s", rows[0].ev.Bytes())
		}
		at := base + 2*week
		for _, email := range []string{bob, dora} {
			method, evs := a.icsOf(t, 0, email)
			if method != "REQUEST" || len(evs) != 1 {
				t.Fatalf("%s received %s of %d events, want a REQUEST of one", email, method, len(evs))
			}
			wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": stamp(at), "DTSTART": stamp(at + 7200), "DTEND": stamp(at + 10800),
				"RRULE": "", "EXDATE": "", "SEQUENCE": "1", "X-PM-SHARED-EVENT-ID": rows[2].shared})
		}
		if rows[2].shared == rows[0].shared || rows[2].value("SEQUENCE") != "1" || rows[2].value("DTSTART") != stamp(at+7200) {
			t.Errorf("Proton holds the occurrence\n%s", rows[2].ev.Bytes())
		}
		a.wantSettled(t)
		a.wantActivity(t, "update-sent "+bob+","+dora)
		a.wantQuietLog(t)
	})
	t.Run("an exception moved again", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, []int64{1}, bob, cat)
		wantAnswer(t, a.save(t, moving(t, a.body(t), 1, 7200)), http.StatusNoContent, "")
		if o := a.order(); !slices.Equal(o, []string{"send", "sync"}) {
			t.Errorf("writes %v, want the email, then the occurrence", o)
		}
		rows := a.wantDates(t, []int64{1}, bob, cat)
		method, evs := a.icsOf(t, 0, cat)
		if method != "REQUEST" || len(evs) != 1 {
			t.Fatalf("cat received %s of %d events, want a REQUEST of one", method, len(evs))
		}
		wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": stamp(base + week), "DTSTART": stamp(base + week + 7200), "SEQUENCE": "2", "X-PM-SHARED-EVENT-ID": rows[1].shared})
		if rows[1].value("SEQUENCE") != "2" {
			t.Errorf("Proton holds SEQUENCE %s, want the 2 emailed", rows[1].value("SEQUENCE"))
		}
	})
	t.Run("the whole series", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, []int64{1}, bob)
		wantAnswer(t, a.save(t, strings.Replace(a.body(t), "SUMMARY:Planning", "SUMMARY:Planning v2", 1)), http.StatusNoContent, "")
		rows := a.wantDates(t, []int64{1}, bob)
		method, evs := a.icsOf(t, 0, bob)
		if method != "REQUEST" || len(evs) != 2 || len(a.emails()) != 1 {
			t.Fatalf("bob received %s of %d events in %d emails, want one REQUEST of the series and its date", method, len(evs), len(a.emails()))
		}
		// Each event goes by its own row.
		wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": "", "RRULE": fiveRule, "X-PM-SHARED-EVENT-ID": rows[0].shared, "SUMMARY": "Planning v2"})
		wantEvent(t, evs[1], map[string]string{"RECURRENCE-ID": stamp(base + week), "RRULE": "", "X-PM-SHARED-EVENT-ID": rows[1].shared, "DTSTART": stamp(base + week + 3600)})
	})
	t.Run("a new series with a date moved already", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{seed: withDora})
		body := moving(t, adding(newMeeting(dora, bob), "RRULE:"+fiveRule), 1, 3600)
		wantAnswer(t, a.save(t, body), http.StatusCreated, "")
		if o := a.order(); !slices.Equal(o, []string{"sync", "send", "sync"}) {
			t.Errorf("writes %v, want both rows, the email, then the guests", o)
		}
		rows := a.wantDates(t, []int64{1}, dora, bob)
		_, evs := a.icsOf(t, 0, dora)
		if len(evs) != 2 {
			t.Fatalf("dora received %d events, want two", len(evs))
		}
		wantEvent(t, evs[0], map[string]string{"X-PM-SHARED-EVENT-ID": rows[0].shared})
		wantEvent(t, evs[1], map[string]string{"X-PM-SHARED-EVENT-ID": rows[1].shared})
	})
	t.Run("alarms and nothing", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, []int64{1}, bob)
		// The first save writes the seeded rows as pcb does; the same again, nothing.
		wantAnswer(t, a.save(t, a.body(t)), http.StatusNoContent, "")
		first := len(a.order())
		body := a.body(t)
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
		if o := a.order(); len(o) != first {
			t.Errorf("writes %v, want none by the save that changes nothing", o[first:])
		}
		old := vevent(t, body, 1)
		alarm := strings.Replace(old, "END:VEVENT", "BEGIN:VALARM\r\nACTION:DISPLAY\r\nDESCRIPTION:x\r\nTRIGGER:-PT7M\r\nEND:VALARM\r\nEND:VEVENT", 1)
		wantAnswer(t, a.save(t, strings.Replace(body, old, alarm, 1)), http.StatusNoContent, "")
		if o := a.order()[first:]; !slices.Equal(o, []string{"sync"}) {
			t.Errorf("writes %v, want the alarm's alone", o)
		}
		a.wantDates(t, []int64{1}, bob)
		a.wantNobodyTold(t)
		if !strings.Contains(vevent(t, a.body(t), 1), "TRIGGER:-PT7M") {
			t.Error("the alarm is not served")
		}
	})
}

// One occurrence is deleted: its guests get its cancellation alone, then its
// row goes and the series excludes it.
func TestInviteDeleteOccurrence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		moved    []int64
		date     int64
		sequence string
	}{
		{"as the series has it", nil, 2, "1"},
		{"moved before", []int64{1}, 1, "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newSeriesRig(t, tc.moved, bob, dora)
			before := a.rows(t)
			about := before[0] // whose ID the email gives
			if len(tc.moved) > 0 {
				about = before[tc.date]
			}
			wantAnswer(t, a.save(t, excluding(t, a.body(t), tc.date)), http.StatusNoContent, "")
			if o := a.order(); !slices.Equal(o, []string{"send", "sync"}) {
				t.Errorf("writes %v, want the email, then the series", o)
			}
			if got := a.emails(); !slices.Equal(got, []string{"cancel:" + bob + "," + dora}) {
				t.Fatalf("sent %v, want one cancellation to both", got)
			}
			for _, email := range []string{bob, dora} {
				method, evs := a.icsOf(t, 0, email)
				if method != "CANCEL" || len(evs) != 1 {
					t.Fatalf("%s received %s of %d events, want a CANCEL of one", email, method, len(evs))
				}
				wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": stamp(base + tc.date*week), "RRULE": "", "EXDATE": "",
					"SEQUENCE": tc.sequence, "X-PM-SHARED-EVENT-ID": about.shared})
			}
			rows := a.wantDates(t, nil, bob, dora)
			if got := rows[0].value("EXDATE"); got != stamp(base+tc.date*week) || rows[0].value("SEQUENCE") != "0" {
				t.Errorf("the series excludes %q at SEQUENCE %s, want the date at 0", got, rows[0].value("SEQUENCE"))
			}
			told := false // Proton's own guest, by the update of the series
			for _, op := range a.f.SyncCalls()[0].Body.Events {
				told = told || op.ID == before[0].id && op.Event != nil && len(op.Event.CancelledOccurrenceContent) == 1
			}
			if !told {
				t.Error("the series' update does not carry the cancelled occurrence")
			}
			a.wantSettled(t)
			a.wantActivity(t, "cancellation-sent "+bob+","+dora)
			a.wantQuietLog(t)
		})
	}
	t.Run("one that is over", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, nil, bob)
		body := excluding(t, a.body(t), 1)
		a.clk.advance(time.Unix(base+week+3600, 0).Sub(a.clk.Now()))
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
		a.wantNobodyTold(t)
		if got := a.wantDates(t, nil, bob)[0].value("EXDATE"); got != stamp(base+week) {
			t.Errorf("the series excludes %q, want the date", got)
		}
	})
	t.Run("the whole series", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, []int64{1}, bob, cat)
		wantAnswer(t, a.remove(t), http.StatusNoContent, "")
		method, evs := a.icsOf(t, 0, cat)
		if got := a.emails(); !slices.Equal(got, []string{"cancel:" + bob + "," + cat}) || method != "CANCEL" || len(evs) != 1 {
			t.Fatalf("sent %v, cat received %s of %d events; want one CANCEL of the series to both", got, method, len(evs))
		}
		wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": "", "SEQUENCE": "2"})
		if rows := a.proton(t, meetUID); len(rows) != 0 {
			t.Errorf("Proton holds %d rows, want none", len(rows))
		}
	})
}

// The guests added get the series and its dates, those who stay the occurrence
// changed at once, and those removed one cancellation of it all.
func TestInviteGuestsOfASeries(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, []int64{1}, bob, cat)
	body := a.body(t)
	for _, n := range []int64{0, 1} {
		old := vevent(t, body, n)
		body = strings.Replace(body, old, adding(dropping(t, old, cat), sent(dora)), 1)
	}
	wantAnswer(t, a.save(t, moving(t, body, 2, 7200)), http.StatusNoContent, "")
	want := []string{"cancel:" + cat, "request:" + dora, "update:" + bob}
	if got := a.emails(); !slices.Equal(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
	if _, evs := a.icsOf(t, 0, cat); len(evs) != 1 {
		t.Errorf("cat received %d events, want the series'", len(evs))
	} else {
		// It cancels the date moved too, which cat has at SEQUENCE 1.
		wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": "", "SEQUENCE": "2"})
	}
	if _, evs := a.icsOf(t, 1, dora); len(evs) != 3 {
		t.Errorf("dora received %d events, want the series and its two dates", len(evs))
	}
	if _, evs := a.icsOf(t, 2, bob); len(evs) != 1 {
		t.Errorf("bob received %d events, want the occurrence", len(evs))
	} else {
		wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": stamp(base + 2*week)})
	}
	if rows := a.wantDates(t, []int64{1, 2}, bob, dora); rows[0].value("SEQUENCE") != "0" {
		t.Errorf("Proton holds the series at SEQUENCE %s, want 0, as bob and dora have it", rows[0].value("SEQUENCE"))
	}
	a.wantSettled(t)
}

// A guest whose invitation did not leave, after another email did, is on none of
// the series' rows, the one made for the save included.
func TestInviteNotInvitedToASeries(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, []int64{1}, bob, cat)
	body := a.body(t)
	for _, n := range []int64{0, 1} {
		old := vevent(t, body, n)
		body = strings.Replace(body, old, adding(dropping(t, old, cat), sent(dan)), 1)
	}
	a.hook(answersTo(map[int]sendFunc{1: refused}), nil)
	wantAnswer(t, a.save(t, moving(t, body, 2, 7200)), http.StatusNoContent, "")
	if got := a.emails(); !slices.Equal(got, []string{"cancel:" + cat, "update:" + bob}) {
		t.Errorf("sent %v, want all but dan's invitation", got)
	}
	a.wantDates(t, []int64{1, 2}, bob)
	if got := a.untold(t); !slices.Equal(got, []string{"+" + dan}) {
		t.Errorf("not told %v, want dan, who was being added", got)
	}
	a.wantSettled(t)
}

// Wherever the run of a new exception stops before an email has left, the series
// is exactly as it was; once one has, Proton holds what the guests were told,
// and nobody is told twice.
func TestInviteOccurrenceRunStops(t *testing.T) {
	t.Parallel()
	const grace = mail.SendGrace + time.Second
	dies := func(nth int, done bool, is func(*inviteRig, *http.Request) bool) func(*testing.T, *inviteRig, string) {
		return func(t *testing.T, a *inviteRig, body string) {
			a.crashing(nth, done, func(req *http.Request) bool { return is(a, req) })
			defer a.hook(nil, nil)
			defer func() {
				if recover() == nil {
					t.Fatal("pcb did not die")
				}
			}()
			a.save(t, body)
		}
	}
	syncs := func(a *inviteRig, req *http.Request) bool { return a.isSync(req) }
	answered := func(send sendFunc, sync func(*inviteRig) func(*http.Request) (*http.Response, error), status int, code string) func(*testing.T, *inviteRig, string) {
		return func(t *testing.T, a *inviteRig, body string) {
			var on func(*http.Request) (*http.Response, error)
			if sync != nil {
				on = sync(a)
			}
			a.hook(answersTo(map[int]sendFunc{0: send}), on)
			defer a.hook(nil, nil)
			wantAnswer(t, a.save(t, body), status, code)
		}
	}
	refusedSync := func(a *inviteRig) func(*http.Request) (*http.Response, error) {
		return func(req *http.Request) (*http.Response, error) {
			if a.isSync(req) {
				return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
			}
			return nil, nil
		}
	}
	for _, tc := range []struct {
		name  string
		stops func(*testing.T, *inviteRig, string)
		left  bool // the run stays in the journal, to be taken up
		told  bool // the email leaves, in the end
	}{
		{"its create refused", func(t *testing.T, a *inviteRig, body string) {
			a.hook(nil, refusedSync(a))
			defer a.hook(nil, nil)
			if rec := a.save(t, body); rec.Code < 400 {
				t.Errorf("answered %d, want a refusal", rec.Code)
			}
		}, false, false},
		{"dead before its create", dies(0, false, syncs), true, false},
		{"dead after its create", dies(0, true, syncs), true, false},
		{"dead before the draft", dies(0, false, drafts), true, false},
		{"the email refused", answered(refused, nil, http.StatusBadGateway, "invitation-not-sent"), false, false},
		{"the email unknown, not sent", answered(unsent, nil, http.StatusGatewayTimeout, "invitation-outcome-unknown"), true, false},
		{"the email sent, the write failing", answered(nil, func(a *inviteRig) func(*http.Request) (*http.Response, error) { return a.failingSync(1, false) },
			http.StatusNoContent, ""), true, true},
		{"dead before the write", dies(1, false, syncs), true, true},
		{"dead after the write", dies(1, true, syncs), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newSeriesRig(t, []int64{1}, bob, dora)
			before := raws(a.proton(t, meetUID))
			tc.stops(t, a, moving(t, a.body(t), 2, 7200))
			if got := len(a.runs(t).Runs) == 1; got != tc.left {
				t.Fatalf("the journal holds %+v, want a run left: %t", a.runs(t).Runs, tc.left)
			}
			if tc.left {
				a.clk.advance(grace)
				if err := a.takeUp(t); tc.told && err != nil {
					t.Fatal(err)
				} else if !tc.told {
					wantRefusalCode(t, err, service.RefuseInvitationNotSent)
				}
			}
			a.wantSettled(t)
			a.wantQuietLog(t)
			if !tc.told {
				if got := raws(a.proton(t, meetUID)); !slices.Equal(got, before) {
					t.Errorf("Proton holds\n%s\nwant the series exactly as before\n%s", strings.Join(got, "\n"), strings.Join(before, "\n"))
				}
				if got := a.emails(); len(got) != 0 {
					t.Errorf("sent %v, want nothing", got)
				}
				return
			}
			if got := a.emails(); !slices.Equal(got, []string{"update:" + bob + "," + dora}) {
				t.Errorf("sent %v, want the one update", got)
			}
			rows := a.wantDates(t, []int64{1, 2}, bob, dora)
			if got := rows[2].value("DTSTART"); got != stamp(base+2*week+7200) {
				t.Errorf("Proton holds the occurrence at %s, want the time emailed", got)
			}
			_, evs := a.icsOf(t, 0, bob)
			wantEvent(t, evs[0], map[string]string{"X-PM-SHARED-EVENT-ID": rows[2].shared})
		})
	}
}

// The occurrence made to email its guests was edited in Proton before the email
// turned out not to have left: the edit stays, and is said. What is saved next
// tells the series' guests of it (ruling R33).
func TestInviteUndoKeepsAnEditedDate(t *testing.T) {
	t.Parallel()
	rid := base + 2*week
	// kept leaves the 2nd date with the web app's title, moved, without guests.
	kept := func(t *testing.T) *inviteRig {
		a := newSeriesRig(t, []int64{1}, bob, dora)
		a.hook(answersTo(map[int]sendFunc{0: unsent}), nil)
		wantAnswer(t, a.save(t, moving(t, moving(t, a.body(t), 2, 7200), 3, 7200)), http.StatusGatewayTimeout, "invitation-outcome-unknown")
		a.hook(nil, nil)
		if rows := a.rows(t); len(rows) != 4 {
			t.Fatalf("precondition: Proton holds %d rows, want the two dates made", len(rows))
		}
		a.clk.advance(time.Second)
		body := a.body(t)
		old := vevent(t, body, 2)
		a.webPut(t, meetUID, []byte(strings.Replace(body, old, strings.Replace(old, "SUMMARY:Planning", "SUMMARY:Mine now", 1), 1)))
		a.clk.advance(mail.SendGrace + time.Second)
		err := a.takeUp(t)
		wantRefusalCode(t, err, service.RefuseInvitationNotSent)
		if err != nil && !strings.Contains(err.Error(), "an occurrence was changed meanwhile: it was kept without") {
			t.Errorf("refused with %v, want that the occurrence was kept", err)
		}
		a.wantSettled(t)
		now := a.rows(t)
		if _, third := now[3]; len(now) != 3 || third || now[2].value("SUMMARY") != "Mine now" || len(now[2].guests()) != 0 {
			t.Fatalf("Proton holds %d rows, want the series, its date and the edited one alone, without guests", len(now))
		}
		if got := a.lastDetail(t); !strings.Contains(got, "an occurrence of the meeting was changed meanwhile, so it was kept without its guests") {
			t.Errorf("the activity says %q, want that the occurrence was kept", got)
		}
		return a
	}
	both := bob + "," + dora
	for _, tc := range []struct {
		name  string
		body  func(t *testing.T, a *inviteRig, body string) string
		sent  []string
		dates []int64 // Proton's in the end, all with the guests
		more  string  // a guest added
		event map[string]string
	}{
		{"the same move again", func(t *testing.T, _ *inviteRig, body string) string { return moving(t, body, 2, 7200) },
			[]string{"update:" + both}, []int64{1, 2}, "", map[string]string{"RECURRENCE-ID": stamp(rid), "DTSTART": stamp(rid + 7200), "SUMMARY": "Planning"}},
		{"the series retitled", func(t *testing.T, _ *inviteRig, body string) string {
			return strings.Replace(body, "SUMMARY:Planning", "SUMMARY:Planning v2", 1)
		}, []string{"update:" + both}, []int64{1, 2}, "", map[string]string{"RECURRENCE-ID": stamp(rid), "DTSTART": stamp(rid + 7200), "SUMMARY": "Mine now"}},
		{"a guest added", func(t *testing.T, _ *inviteRig, body string) string {
			for _, n := range []int64{0, 1} {
				old := vevent(t, body, n)
				body = strings.Replace(body, old, strings.Replace(old, "END:VEVENT", sent(cat)+"\r\nEND:VEVENT", 1), 1)
			}
			return body
		}, []string{"request:" + cat, "update:" + both}, []int64{1, 2}, cat, map[string]string{"RECURRENCE-ID": stamp(rid), "DTSTART": stamp(rid + 7200), "SUMMARY": "Mine now"}},
		{"the date deleted", func(t *testing.T, _ *inviteRig, body string) string { return excluding(t, body, 2) },
			[]string{"cancel:" + both}, []int64{1}, "", map[string]string{"RECURRENCE-ID": stamp(rid), "DTSTART": stamp(rid)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := kept(t)
			calls := len(a.f.SyncCalls())
			wantAnswer(t, a.save(t, tc.body(t, a, a.body(t))), http.StatusNoContent, "")
			if got := a.emails(); !slices.Equal(got, tc.sent) {
				t.Fatalf("sent %v, want %v", got, tc.sent)
			}
			guests := []string{bob, dora}
			if tc.more != "" {
				guests = append(guests, tc.more)
			}
			a.wantDates(t, tc.dates, guests...)
			for n, s := range tc.sent { // each has the date as it is now
				_, to, _ := strings.Cut(s, ":")
				for _, email := range strings.Split(to, ",") {
					_, evs := a.icsOf(t, n, email)
					i := slices.IndexFunc(evs, func(ev string) bool { return line(ev, "RECURRENCE-ID") == stamp(rid) })
					if i < 0 {
						t.Fatalf("%s received %q, want the date in it", email, evs)
					}
					wantEvent(t, evs[i], tc.event)
				}
			}
			// dora, who has a Proton address, is given the key of the date's row.
			packets := 0
			for _, c := range a.f.SyncCalls()[calls:] {
				for _, op := range c.Body.Events {
					if op.Event != nil {
						packets += len(op.Event.AddedProtonAttendees)
					}
				}
			}
			if want := len(tc.dates) - 1; packets != want {
				t.Errorf("%d keys given, want %d", packets, want)
			}
			a.wantSettled(t)
		})
	}
}

// A changed date made in Proton's web app between the emails and the write is
// nobody's to delete, while the one the save deletes goes.
func TestInviteKeepsADateMadeMeanwhile(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, []int64{1, 2}, bob)
	a.hook(nil, a.failingSync(0, false))
	wantAnswer(t, a.save(t, excluding(t, a.body(t), 1)), http.StatusNoContent, "")
	a.hook(nil, nil)
	a.wantRun(t, store.InviteStepTold)
	rid := base + 3*week
	a.f.AddEvent(a.cal, protontest.Event{UID: meetUID, Start: rid + 3600, End: rid + 7200, RecurrenceID: &rid})
	if err := a.takeUp(t); err != nil {
		t.Fatal(err)
	}
	a.wantSettled(t)
	rows := a.rows(t)
	_, deleted := rows[1]
	_, kept := rows[2]
	_, made := rows[3]
	if deleted || !kept || !made || rows[0].value("EXDATE") != stamp(base+week) {
		t.Errorf("Proton holds %d rows (date 1 %t, 2 %t, 3 %t), want date 1 gone and the others kept", len(rows), deleted, kept, made)
	}
	if got := a.emails(); !slices.Equal(got, []string{"cancel:" + bob}) {
		t.Errorf("sent %v, want the one cancellation", got)
	}
}

// The occurrence is edited in Proton's web app between the plan and the write:
// what the guests were told is written over it.
func TestInviteDateEditedMeanwhile(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, []int64{1}, bob)
	a.hook(nil, a.failingSync(0, false))
	wantAnswer(t, a.save(t, moving(t, a.body(t), 1, 7200)), http.StatusNoContent, "")
	a.hook(nil, nil)
	a.clk.advance(time.Second)
	a.webPut(t, meetUID, []byte(moving(t, a.body(t), 1, 1800)))
	if got := a.rows(t)[1].value("DTSTART"); got != stamp(base+week+1800) {
		t.Fatalf("precondition: Proton holds the occurrence at %s, want the web app's time", got)
	}
	if err := a.takeUp(t); err != nil {
		t.Fatal(err)
	}
	a.wantSettled(t)
	rows := a.wantDates(t, []int64{1}, bob)
	if got := rows[1].value("DTSTART"); got != stamp(base+week+7200) {
		t.Errorf("Proton holds the occurrence at %s, want the %s emailed", got, stamp(base+week+7200))
	}
	if got := a.emails(); len(got) != 1 {
		t.Errorf("sent %v, want the one update", got)
	}
}

// An occurrence's cancellation that did not leave, after another email did: the
// guest stays on the series, which says that they were not told, and the next
// save that emails anybody tells them.
func TestInviteCancelledDateNotTold(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, []int64{1}, bob)
	a.hook(answersTo(map[int]sendFunc{1: refused}), nil)
	body := a.body(t)
	for _, n := range []int64{0, 1} {
		old := vevent(t, body, n)
		body = strings.Replace(body, old, adding(old, sent(dan)), 1)
	}
	wantAnswer(t, a.save(t, excluding(t, body, 2)), http.StatusNoContent, "")
	a.hook(nil, nil)
	if got := a.emails(); !slices.Equal(got, []string{"request:" + dan}) {
		t.Fatalf("sent %v, want dan's invitation alone", got)
	}
	if got := a.untold(t); !slices.Equal(got, []string{bob}) {
		t.Fatalf("not told %v, want bob", got)
	}
	if got := vevent(t, a.body(t), 0); !strings.Contains(got, "SCHEDULE-STATUS") {
		t.Errorf("the series does not say that bob was not told:\n%s", got)
	}
	wantAnswer(t, a.save(t, moving(t, a.body(t), 3, 7200)), http.StatusNoContent, "")
	if got := a.untold(t); len(got) != 0 {
		t.Errorf("not told %v, want nobody any more", got)
	}
	for i, to := range a.emails() {
		if strings.HasPrefix(to, "update:"+bob) {
			if _, evs := a.icsOf(t, i, bob); len(evs) > 0 && line(evs[0], "EXDATE") == stamp(base+2*week) {
				return
			}
		}
	}
	t.Errorf("sent %v, want bob sent the series without the date", a.emails())
}

// An update of an occurrence that is over by the time the run is taken up is
// not sent, though the series goes on.
func TestInviteDateOverWhenTakenUp(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, nil, bob)
	a.dies(t, excluding(t, a.body(t), 1), 0, isDraft)
	a.clk.advance(time.Unix(base+week+3600, 0).Sub(a.clk.Now()))
	wantRefusalCode(t, a.takeUp(t), service.RefuseInvitationNotSent)
	a.wantSettled(t)
	if got := a.emails(); len(got) != 0 {
		t.Errorf("sent %v, want nothing", got)
	}
}

// A series deleted then saved again, its dates with it: every event is above the
// cancellation.
func TestInviteSeriesAfterItsCancellation(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, []int64{1}, bob)
	body := a.body(t)
	wantAnswer(t, a.remove(t), http.StatusNoContent, "")
	wantAnswer(t, a.save(t, body, "If-None-Match", "*"), http.StatusCreated, "")
	_, evs := a.icsOf(t, 1, bob)
	if len(evs) != 2 {
		t.Fatalf("bob received %d events, want the series and its date", len(evs))
	}
	rows := a.wantDates(t, []int64{1}, bob)
	for i, ev := range evs {
		seq, _ := strconv.Atoi(line(ev, "SEQUENCE"))
		if seq < 3 || rows[int64(i)].value("SEQUENCE") != strconv.Itoa(seq) {
			t.Errorf("event %d was sent at SEQUENCE %d and stored at %s; want the same, above the cancellation's 2", i, seq, rows[int64(i)].value("SEQUENCE"))
		}
	}
}

// A series whose only attendee is the account, under a spelling only Proton knows
// for its own, has no guests: it is any series.
func TestInviteSeriesOfOneself(t *testing.T) {
	t.Parallel()
	const own, respelt = "my.self@gmail.com", "myself@gmail.com"
	seed := func(f *protontest.Fake, cal string) {
		weekly([]int64{1}, respelt)(f, cal)
		f.AddAddress(f.Username, own)
	}
	t.Run("saved", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{seed: seed})
		wantAnswer(t, a.save(t, moving(t, a.body(t), 1, 7200)), http.StatusNoContent, "")
		a.wantNobodyTold(t)
		if got := a.rows(t)[1].value("DTSTART"); got != stamp(base+week+7200) {
			t.Errorf("Proton holds the occurrence at %s, want it moved", got)
		}
	})
	t.Run("deleted", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{seed: seed})
		wantAnswer(t, a.remove(t), http.StatusNoContent, "")
		a.wantNobodyTold(t)
		if rows := a.proton(t, meetUID); len(rows) != 0 {
			t.Errorf("Proton holds %d rows, want none", len(rows))
		}
	})
}

// Six emails: the series' three, then an occurrence's three at most.
func TestInviteSixEmails(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, nil, bob, cat)
	body := a.body(t)
	body = adding(dropping(t, body, cat), sent(dan))
	for _, n := range []int64{1, 2, 3} {
		body = moving(t, body, n, 7200)
	}
	wantAnswer(t, a.save(t, excluding(t, body, 4)), http.StatusNoContent, "")
	want := []string{"cancel:" + cat, "request:" + dan, "cancel:" + bob, "update:" + bob, "update:" + bob, "update:" + bob}
	if got := a.emails(); !slices.Equal(got, want) {
		t.Errorf("sent\n%v\nwant\n%v", got, want)
	}
	a.wantDates(t, []int64{1, 2, 3}, bob, dan)
	a.wantSettled(t)
}
