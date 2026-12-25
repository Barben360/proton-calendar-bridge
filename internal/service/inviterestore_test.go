package service_test

// Saves of a series in a row, over CalDAV: what the journal keeps of the dates
// told of that have no row any more (ruling R31), dates brought back (R32), and
// dates whose series is gone.

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// got lists what email received of each email: METHOD, then each event's date
// (0: the series) and SEQUENCE.
func (a *inviteRig) got(t *testing.T, email string) []string {
	t.Helper()
	var out []string
	for i := range a.f.SentMail() {
		method, evs := a.icsOf(t, i, email)
		s := method
		for _, ev := range evs {
			n := "0"
			for week0 := range int64(6) {
				if rid := line(ev, "RECURRENCE-ID"); rid != "" && rid == stamp(base+week0*week) {
					n = string(rune('0' + week0))
				}
			}
			s += " " + n + "#" + line(ev, "SEQUENCE")
		}
		out = append(out, s)
	}
	return out
}

func TestInviteSequenceAcrossSaves(t *testing.T) {
	t.Parallel()
	noContent := func(t *testing.T, a *inviteRig, body string) {
		t.Helper()
		wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
	}
	t.Run("moved, undone, moved, deleted, undone, the series deleted, undone", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, nil, bob, dora)
		plain := a.body(t)
		noContent(t, a, moving(t, plain, 2, 7200))
		noContent(t, a, plain)
		noContent(t, a, moving(t, plain, 2, 7200))
		noContent(t, a, excluding(t, plain, 2))
		if rows := a.wantDates(t, nil, bob, dora); rows[0].value("EXDATE") != stamp(base+2*week) {
			t.Errorf("Proton holds EXDATE %q, want the date deleted", rows[0].value("EXDATE"))
		}
		noContent(t, a, plain)
		if rows := a.wantDates(t, nil, bob, dora); rows[0].value("EXDATE") != "" || rows[0].value("SEQUENCE") != "0" {
			t.Errorf("Proton holds\n%s\nwant the series as it was", rows[0].ev.Bytes())
		}
		raw, err := json.Marshal(a.runs(t))
		if err != nil {
			t.Fatal(err)
		}
		if s := string(raw); !strings.Contains(s, meetUID) || strings.Contains(s, "@") || strings.Contains(s, "Planning") {
			t.Errorf("the journal holds %s, want the UID, no title and no address", s)
		}
		wantAnswer(t, a.remove(t), http.StatusNoContent, "")
		wantAnswer(t, a.save(t, plain), http.StatusCreated, "")
		want := []string{"REQUEST 2#1", "REQUEST 2#2", "REQUEST 2#3", "CANCEL 2#4", "REQUEST 2#5", "CANCEL 0#6", "REQUEST 0#7"}
		for _, email := range []string{bob, dora} {
			if got := a.got(t, email); !slices.Equal(got, want) {
				t.Errorf("%s received %q, want %q", email, got, want)
			}
		}
		a.wantSettled(t)
		a.wantQuietLog(t)
	})
	t.Run("a deletion that did not leave", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, nil, bob)
		plain := a.body(t)
		a.hook(answersTo(map[int]sendFunc{0: refused}), nil)
		wantAnswer(t, a.save(t, excluding(t, plain, 2)), http.StatusBadGateway, "invitation-not-sent")
		a.hook(nil, nil)
		noContent(t, a, moving(t, plain, 2, 7200))
		if got := a.got(t, bob); !slices.Equal(got, []string{"REQUEST 2#1"}) {
			t.Errorf("bob received %q, want the date at 1: he was told of no cancellation", got)
		}
	})
	t.Run("a deletion that did not leave after another email did", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, []int64{2}, bob)
		plain := a.body(t)
		noContent(t, a, moving(t, plain, 2, 7200))
		a.hook(answersTo(map[int]sendFunc{1: refused}), nil)
		noContent(t, a, excluding(t, excluding(t, plain, 1), 2))
		a.hook(nil, nil)
		if rows := a.rows(t); len(rows) != 1 || !slices.Equal(a.untold(t), []string{bob}) {
			t.Fatalf("precondition: %d rows and %v not told, want both dates gone and bob not told of one", len(rows), a.untold(t))
		}
		// Bob, who missed an email, is sent the whole series: above the date he
		// still has at 2.
		noContent(t, a, strings.Replace(plain, vevent(t, plain, 2), "", 1))
		if got := a.got(t, bob); !slices.Equal(got, []string{"REQUEST 2#2", "CANCEL 1#1", "REQUEST 0#4"}) {
			t.Errorf("bob received %q, want the series above the date", got)
		}
	})
	t.Run("pcb died once the cancellation left", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, []int64{1}, bob)
		plain := a.body(t)
		a.crashing(0, false, a.isSync)
		func() {
			defer func() { _ = recover() }()
			a.save(t, excluding(t, plain, 1))
		}()
		a.hook(nil, nil)
		if err := a.takeUp(t); err != nil {
			t.Fatal(err)
		}
		noContent(t, a, plain)
		if got := a.got(t, bob); !slices.Equal(got, []string{"CANCEL 1#2", "REQUEST 1#3"}) {
			t.Errorf("bob received %q, want the date back above its cancellation", got)
		}
		a.wantDates(t, []int64{1}, bob)
	})
	t.Run("a date dropped that nobody is told of", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, nil, bob)
		plain := a.body(t)
		noContent(t, a, moving(t, plain, 2, 7200))
		noContent(t, a, moving(t, plain, 2, 0)) // in place, and still a row of its own
		noContent(t, a, plain)
		a.wantDates(t, nil, bob)
		noContent(t, a, moving(t, plain, 2, 3600))
		if got := a.got(t, bob); !slices.Equal(got, []string{"REQUEST 2#1", "REQUEST 2#2", "REQUEST 2#3"}) {
			t.Errorf("bob received %q, want three updates, each newer", got)
		}
	})
	t.Run("a save that tells nobody and fails, tried again", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, nil, bob)
		plain := a.body(t)
		noContent(t, a, moving(t, plain, 2, 7200))
		noContent(t, a, moving(t, plain, 2, 0))
		for range 3 {
			a.hook(nil, a.failingSync(0, false))
			if rec := a.save(t, plain); rec.Code < 500 {
				t.Fatalf("the save answers %d, want it to fail", rec.Code)
			}
		}
		a.hook(nil, nil)
		noContent(t, a, plain)
		if told := a.runs(t).LastTold; len(told) != 1 || told[0].Sequence != 2 || told[0].RecurrenceID == nil || *told[0].RecurrenceID != base+2*week {
			t.Errorf("the journal holds %+v, want one record of the date, at 2", told)
		}
	})
	t.Run("kept until the date is over", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, nil, bob)
		noContent(t, a, excluding(t, a.body(t), 1))
		kept := func() bool {
			t.Helper()
			a.record(t, func(*store.InviteLog) {}) // any later save of the account's
			_, err := os.Stat(a.journal().Path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			return err == nil
		}
		over := time.Unix(base+week+3600, 0)
		a.clk.advance(over.Sub(a.clk.Now()) - time.Hour)
		if !kept() {
			t.Error("nothing is kept an hour before the date is over")
		}
		a.clk.advance(2 * time.Hour)
		if kept() {
			t.Errorf("the journal still holds %+v once the date is over", a.runs(t))
		}
	})
}

// An occurrence deleted, then the deletion undone: its guests get it again, by the
// series' row when it is as the rule has it, by its own, made first, when not.
func TestInviteRestoreOccurrence(t *testing.T) {
	t.Parallel()
	t.Run("as the series has it", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, nil, bob)
		plain := a.body(t)
		wantAnswer(t, a.save(t, excluding(t, plain, 2)), http.StatusNoContent, "")
		first := len(a.order())
		wantAnswer(t, a.save(t, plain), http.StatusNoContent, "")
		if o := a.order()[first:]; !slices.Equal(o, []string{"send", "sync"}) {
			t.Errorf("writes %v, want the email, then the series", o)
		}
		rows := a.wantDates(t, nil, bob)
		method, evs := a.icsOf(t, 1, bob)
		if method != "REQUEST" || len(evs) != 1 {
			t.Fatalf("bob received %s of %d events, want a REQUEST of one", method, len(evs))
		}
		at := base + 2*week
		wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": stamp(at), "DTSTART": stamp(at), "RRULE": "", "SEQUENCE": "2", "X-PM-SHARED-EVENT-ID": rows[0].shared})
		a.wantSettled(t)
		a.wantActivity(t, "cancellation-sent "+bob, "update-sent "+bob)
	})
	t.Run("moved before it was deleted", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, []int64{1}, bob, dora)
		served := a.body(t)
		wantAnswer(t, a.save(t, excluding(t, served, 1)), http.StatusNoContent, "")
		first := len(a.order())
		wantAnswer(t, a.save(t, served), http.StatusNoContent, "")
		if o := a.order()[first:]; !slices.Equal(o, []string{"sync", "send", "sync"}) {
			t.Errorf("writes %v, want its row, the email, then its guests", o)
		}
		rows := a.wantDates(t, []int64{1}, bob, dora)
		_, evs := a.icsOf(t, 1, dora)
		wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": stamp(base + week), "DTSTART": stamp(base + week + 3600), "SEQUENCE": "3", "X-PM-SHARED-EVENT-ID": rows[1].shared})
		if rows[1].value("SEQUENCE") != "3" || rows[0].value("EXDATE") != "" {
			t.Errorf("Proton holds the date at SEQUENCE %s and EXDATE %q", rows[1].value("SEQUENCE"), rows[0].value("EXDATE"))
		}
	})
	t.Run("its email did not leave", func(t *testing.T) {
		t.Parallel()
		a := newSeriesRig(t, []int64{1}, bob)
		served := a.body(t)
		wantAnswer(t, a.save(t, excluding(t, served, 1)), http.StatusNoContent, "")
		before := raws(a.proton(t, meetUID))
		a.hook(answersTo(map[int]sendFunc{0: refused}), nil)
		wantAnswer(t, a.save(t, served), http.StatusBadGateway, "invitation-not-sent")
		a.hook(nil, nil)
		if got := raws(a.proton(t, meetUID)); !slices.Equal(got, before) {
			t.Errorf("Proton holds\n%s\nwant the series as before", strings.Join(got, "\n"))
		}
		wantAnswer(t, a.save(t, served), http.StatusNoContent, "")
		if got := a.got(t, bob); !slices.Equal(got, []string{"CANCEL 1#2", "REQUEST 1#3"}) {
			t.Errorf("bob received %q", got)
		}
	})
}

// A guest taken off a series, then invited again: at the number they were told
// they were out by, which the others get too, as Proton's web app drops an answer
// to any other than the row's (ruling R34).
func TestInviteGuestOffAndOnAgain(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, []int64{1}, bob, cat)
	served := a.body(t)
	without := served
	for _, n := range []int64{0, 1} {
		old := vevent(t, without, n)
		without = strings.Replace(without, old, dropping(t, old, cat), 1)
	}
	// holds: Proton has the series and its date at these, with guests.
	holds := func(series, date string, guests ...string) {
		t.Helper()
		rows := a.wantDates(t, []int64{1}, guests...)
		if s, d := rows[0].value("SEQUENCE"), rows[1].value("SEQUENCE"); s != series || d != date {
			t.Errorf("Proton holds the series at %s and its date at %s, want %s and %s", s, d, series, date)
		}
	}
	wantAnswer(t, a.save(t, without), http.StatusNoContent, "")
	holds("0", "1", bob)
	raw, err := json.Marshal(a.runs(t))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(raw); !strings.Contains(s, meetUID) || strings.Contains(s, "@") || strings.Contains(s, "Planning") {
		t.Errorf("the journal holds %s, want the UID, no title and no address", s)
	}
	wantAnswer(t, a.save(t, served), http.StatusNoContent, "")
	holds("2", "2", bob, cat)
	wantAnswer(t, a.save(t, strings.Replace(served, "RRULE:FREQ=WEEKLY;COUNT=5", "RRULE:FREQ=WEEKLY;COUNT=4", 1)), http.StatusNoContent, "")
	holds("3", "3", bob, cat)
	for email, want := range map[string][]string{
		bob: {"REQUEST 0#2 1#2", "REQUEST 0#3 1#3"},
		cat: {"CANCEL 0#2", "REQUEST 0#2 1#2", "REQUEST 0#3 1#3"},
	} {
		if got := slices.DeleteFunc(a.got(t, email), func(s string) bool { return s == "" }); !slices.Equal(got, want) {
			t.Errorf("%s received %q, want %q", email, got, want)
		}
	}
	a.wantSettled(t)
	a.wantQuietLog(t)
}

// An occurrence is deleted, and the email that brings it back does not leave: its
// row, edited meanwhile, was kept without guests, who have it cancelled.
func TestInviteRestoreKeptOccurrence(t *testing.T) {
	t.Parallel()
	kept := func(t *testing.T) (a *inviteRig, served string) {
		a = newSeriesRig(t, []int64{1}, bob, dora)
		served = a.body(t)
		wantAnswer(t, a.save(t, excluding(t, served, 1)), http.StatusNoContent, "")
		a.hook(answersTo(map[int]sendFunc{0: unsent}), nil)
		wantAnswer(t, a.save(t, served), http.StatusGatewayTimeout, "invitation-outcome-unknown")
		a.hook(nil, nil)
		a.clk.advance(time.Second)
		body := a.body(t)
		old := vevent(t, body, 1)
		a.webPut(t, meetUID, []byte(strings.Replace(body, old, strings.Replace(old, "SUMMARY:Planning", "SUMMARY:Mine now", 1), 1)))
		a.clk.advance(mail.SendGrace + time.Second)
		wantRefusalCode(t, a.takeUp(t), service.RefuseInvitationNotSent)
		rows := a.rows(t)
		if len(rows) != 2 || len(rows[1].guests()) != 0 || rows[1].value("SUMMARY") != "Mine now" || rows[0].value("EXDATE") != stamp(base+week) {
			t.Fatalf("precondition: Proton holds %d rows, want the series without the date, and its row without guests", len(rows))
		}
		return a, served
	}
	noExdate := func(body string) string { return strings.Replace(body, "EXDATE:"+stamp(base+week)+"\r\n", "", 1) }
	for _, tc := range []struct {
		name  string
		body  func(t *testing.T, a *inviteRig, served string) string
		told  []string // after the cancellation, at 2, and the email that did not leave, at 3
		title string   // of the date as told, and in Proton; "": it has no row
	}{
		{"the same save again", func(_ *testing.T, _ *inviteRig, served string) string { return served }, []string{"REQUEST 1#4"}, "Planning"},
		{"as served, its EXDATE gone", func(t *testing.T, a *inviteRig, _ string) string { return noExdate(a.body(t)) }, []string{"REQUEST 1#4"}, "Mine now"},
		{"dropped, its EXDATE kept", func(t *testing.T, a *inviteRig, _ string) string {
			body := a.body(t)
			return strings.Replace(body, vevent(t, body, 1), "", 1)
		}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a, served := kept(t)
			first := len(a.f.SentMail())
			body := tc.body(t, a, served)
			if body == a.body(t) {
				t.Fatal("precondition: the save changes nothing")
			}
			wantAnswer(t, a.save(t, body), http.StatusNoContent, "")
			for _, email := range []string{bob, dora} {
				if got := a.got(t, email)[first:]; !slices.Equal(got, tc.told) {
					t.Errorf("%s received %q, want %q", email, got, tc.told)
				}
			}
			if tc.title == "" {
				a.wantDates(t, nil, bob, dora)
				return
			}
			_, evs := a.icsOf(t, first, bob)
			wantEvent(t, evs[0], map[string]string{"RECURRENCE-ID": stamp(base + week), "DTSTART": stamp(base + week + 3600), "SUMMARY": tc.title})
			rows := a.wantDates(t, []int64{1}, bob, dora)
			if rows[0].value("EXDATE") != "" || rows[1].value("SEQUENCE") != "4" || rows[1].value("SUMMARY") != tc.title {
				t.Errorf("Proton holds EXDATE %q and\n%s\nwant the date as told", rows[0].value("EXDATE"), rows[1].ev.Bytes())
			}
			a.wantSettled(t)
		})
	}
}

// Changed dates whose series was deleted in the web app: their delete cancels each
// for its guests, then they go.
func TestInviteDeleteDatesWithoutTheirSeries(t *testing.T) {
	t.Parallel()
	a := newSeriesRig(t, []int64{1, 2}, bob, dora)
	for _, row := range a.proton(t, meetUID) {
		if row.RecurrenceID == nil {
			a.f.DeleteEvent(a.cal, row.ID)
		}
	}
	shared := a.rows(t)
	a.clk.advance(mail.SendGrace)
	wantAnswer(t, a.remove(t), http.StatusNoContent, "")
	if rows := a.proton(t, meetUID); len(rows) != 0 {
		t.Errorf("Proton holds %d rows, want none", len(rows))
	}
	for _, email := range []string{bob, dora} {
		if got := a.got(t, email); !slices.Equal(got, []string{"CANCEL 1#2", "CANCEL 2#2"}) {
			t.Errorf("%s received %q, want one cancellation per date", email, got)
		}
	}
	for i, n := range []int64{1, 2} {
		_, evs := a.icsOf(t, i, bob)
		wantEvent(t, evs[0], map[string]string{"X-PM-SHARED-EVENT-ID": shared[n].shared, "DTSTART": stamp(base + n*week + 3600)})
	}
	a.wantSettled(t)
	a.wantQuietLog(t)
}

// Seven of them would take seven emails: they go, and the activity says that
// nobody was told.
func TestInviteDeleteManyDatesWithoutTheirSeries(t *testing.T) {
	t.Parallel()
	a := newInviteRig(t, inviteOptions{seed: func(f *protontest.Fake, cal string) {
		for n := range int64(7) {
			rid := base + n*week
			e := meeting(rid+3600, bob)
			e.RecurrenceID = &rid
			e.Card += "\r\nRECURRENCE-ID:" + stamp(rid)
			f.AddEvent(cal, e)
		}
	}})
	wantAnswer(t, a.remove(t), http.StatusNoContent, "")
	if rows := a.proton(t, meetUID); len(rows) != 0 || len(a.emails()) != 0 {
		t.Errorf("Proton holds %d rows and %v was sent, want neither", len(rows), a.emails())
	}
	if got := a.lastDetail(t); !strings.Contains(got, "more than six emails") {
		t.Errorf("the activity says %q, want why nobody was told", got)
	}
	a.wantQuietLog(t)
}
