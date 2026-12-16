package service

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// Emails applied late: a failed write goes to the retries and the next
// emails go on, so an email can meet a calendar that newer ones changed.

// fail plans the file name and loses the write: the record stays as it is
// saved before one.
func (a *aliasCal) fail(name string, edits ...swap) {
	a.t.Helper()
	p := a.plan(forwarded(a.t, name, edits...), false)
	if len(p.Write.Ops) == 0 {
		a.t.Fatalf("precondition: %s writes nothing, so nothing can fail", name)
	}
	a.rec = &p.Before
}

// lines are the calendar's rows, one text each, in order: what the person
// sees, and what decides of the next emails.
func (a *aliasCal) lines() []string {
	a.t.Helper()
	var out []string
	for _, r := range a.rows {
		rid := ridKey(r)
		k, at := a.at(rid), "series"
		if rid != series {
			at = time.Unix(rid, 0).UTC().Format("02T15:04")
		}
		out = append(out, fmt.Sprintf("%s: %s %q at %s, SEQUENCE %d, alias %d of %d",
			at, k.status, k.summary, k.start.UTC().Format("02T15:04"), k.seq, k.guests[guestAlias], len(k.guests)))
	}
	return out
}

func wantRows(t *testing.T, a *aliasCal, want ...string) {
	t.Helper()
	if got := a.lines(); !slices.Equal(got, want) {
		t.Errorf("the calendar holds\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
	if a.rec.Deleted || len(a.rec.DeletedDates) != 0 {
		t.Errorf("Deleted %v, DeletedDates %v: the person deleted nothing", a.rec.Deleted, a.rec.DeletedDates)
	}
}

// wantDates asserts which dates the record holds, and that none is pending.
func wantDates(t *testing.T, a *aliasCal, want ...int64) {
	t.Helper()
	if got := sortedKeys(a.rec.Dates); !slices.Equal(got, want) {
		t.Errorf("recorded dates %v, want %v", got, want)
	}
	for rid, v := range a.rec.Dates {
		if v.Pending {
			t.Errorf("the date %d is still pending", rid)
		}
	}
}

func clock(h, m, s int) time.Time { return time.Date(2026, 12, 16, h, m, s, 0, time.UTC) }

// onThe23rd makes series2-date-moved the same change of the next day.
var onThe23rd = []swap{
	{"RECURRENCE-ID;TZID=Europe/Paris:20261222T110000", "RECURRENCE-ID;TZID=Europe/Paris:20261223T110000"},
	{"20261222T15", "20261223T15"},
}

// longer makes series-moved-3 a change of the end alone: its dates keep
// their RECURRENCE-ID.
var longer = swap{"DTSTART;TZID=Europe/Paris:20261221T100000", "DTSTART;TZID=Europe/Paris:20261221T090000"}

const exdate24 = "RRULE:FREQ=DAILY;COUNT=4\nEXDATE;TZID=Europe/Paris:20261224T090000"

// An event's first write fails and something else of the event is written
// before the retry: the retry still adds what was never there.
func TestAliasFirstWriteFails(t *testing.T) {
	t.Run("the series, then its date", func(t *testing.T) {
		a := newAliasCal(t)
		a.fail("series-renamed")
		wantKind(t, a.send("series-renamed-moved-date"), store.ActivityAliasAdded)
		if a.rec.Series == nil || !a.rec.Series.Pending {
			t.Errorf("the series is recorded as %+v, want pending", a.rec.Series)
		}
		wantKind(t, a.send("series-renamed"), store.ActivityAliasUpdated) // the event was shown as added with its date
		wantRows(t, a,
			`series: CONFIRMED "series 1 renamed" at 21T08:00, SEQUENCE 0, alias 3 of 2`,
			`22T08:00: CONFIRMED "series 1 renamed" at 22T13:00, SEQUENCE 1, alias 3 of 2`)
		wantDates(t, a, first22)
		if a.rec.Series.Pending || a.rec.Series.ICS != nil {
			t.Error("the series is still recorded as not written")
		}
		// The organizer's next changes are still followed.
		wantKind(t, a.send("series-moved-3-series-seq1"), store.ActivityAliasUpdated)
		wantRows(t, a, `series: CONFIRMED "series 1 renamed" at 21T09:00, SEQUENCE 1, alias 0 of 2`)
	})
	t.Run("a date, then another", func(t *testing.T) {
		a := newAliasCal(t)
		a.fail("series2-date-moved")
		a.send("series2-date-moved", onThe23rd...)
		a.send("series2-date-moved")
		wantRows(t, a,
			`22T10:00: CONFIRMED "onedate 1" at 22T14:00, SEQUENCE 1, alias 0 of 2`,
			`23T10:00: CONFIRMED "onedate 1" at 23T14:00, SEQUENCE 1, alias 0 of 2`)
		wantDates(t, a, one22, one22+86400)
	})
	t.Run("the series, then its whole cancellation and a late date", func(t *testing.T) {
		a := newAliasCal(t)
		a.fail("series2-request")
		for _, name := range []string{"series2-cancelled", "series2-date-moved", "series2-request"} {
			wantSilent(t, a.send(name))
		}
		wantRows(t, a)
		if s := a.rec.Series; s == nil || !s.Pending || !s.Cancelled || s.Sequence != 2 {
			t.Errorf("the series is recorded as %+v, want pending and cancelled", s)
		}
		// Invited again, it is added.
		wantKind(t, a.send("series2-request", swap{"SEQUENCE:0", "SEQUENCE:3"}), store.ActivityAliasAdded)
		wantRows(t, a, `series: CONFIRMED "onedate 1" at 21T10:00, SEQUENCE 3, alias 0 of 2`)
	})
	// Invited to a date first, so the record is not new when the series'
	// write fails.
	t.Run("the series of a known date, then its whole cancellation", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-date-moved")
		a.fail("series2-request", swap{"DTSTAMP:20261216T131319Z", "DTSTAMP:20261216T131600Z"})
		a.send("series2-cancelled")
		wantSilent(t, a.send("series2-request", swap{"DTSTAMP:20261216T131319Z", "DTSTAMP:20261216T131600Z"}))
		wantRows(t, a, `22T10:00: CANCELLED "onedate 1" at 22T14:00, SEQUENCE 2, alias 0 of 2`)
	})
	t.Run("the series of a known date, then its move", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-date-moved")
		a.fail("series2-request", swap{"DTSTAMP:20261216T131319Z", "DTSTAMP:20261216T131600Z"})
		a.send("series2-moved-2-series")
		wantRows(t, a, `series: CONFIRMED "onedate 1" at 21T11:00, SEQUENCE 1, alias 0 of 2`)
		wantDates(t, a)
	})
	// A date seen in the calendar and gone since was deleted; one never
	// written was not.
	t.Run("a date the person deleted, beside one never written", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-date-moved")
		a.fail("series2-date-moved", onThe23rd...)
		a.drop(one22)
		a.send("series2-date-moved", onThe23rd...)
		if !slices.Equal(a.rec.DeletedDates, []int64{one22}) || a.rec.Deleted {
			t.Errorf("Deleted %v, DeletedDates %v; want the 22nd alone", a.rec.Deleted, a.rec.DeletedDates)
		}
		if a.at(one22) != nil || a.at(one22+86400) == nil {
			t.Errorf("the calendar holds %v, want the 23rd alone", a.lines())
		}
	})
}

// What is cancelled before it was ever written shows once its series is
// there, and not without.
func TestAliasCancelledBeforeItsWrite(t *testing.T) {
	again := []swap{{"SEQUENCE:1", "SEQUENCE:3"}, {"DTSTAMP:20261216T131812Z", "DTSTAMP:20261216T133000Z"}}
	t.Run("a date, then its series", func(t *testing.T) {
		a := newAliasCal(t)
		a.fail("series2-date-moved")
		wantSilent(t, a.send("series2-date-cancelled"))
		a.send("series2-request")
		wantRows(t, a,
			`series: CONFIRMED "onedate 1" at 21T10:00, SEQUENCE 0, alias 0 of 2`,
			`22T10:00: CANCELLED "onedate 1" at 22T14:00, SEQUENCE 2, alias 0 of 2`)
		wantDates(t, a, one22)
	})
	t.Run("a series, invited again at another time", func(t *testing.T) {
		a := newAliasCal(t)
		a.fail("series2-request")
		a.send("series2-date-moved")
		a.send("series2-cancelled")
		a.send("series2-moved-2-series", again...)
		wantRows(t, a, `series: CONFIRMED "onedate 1" at 21T11:00, SEQUENCE 3, alias 0 of 2`)
	})
	t.Run("not a date the person deleted", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-date-moved")
		a.send("series2-date-moved", onThe23rd...)
		a.drop(one22)
		a.send("series2-cancelled")
		a.send("series2-request", swap{"SEQUENCE:0", "SEQUENCE:3"})
		if a.at(one22) != nil || a.at(series) == nil || !slices.Equal(a.rec.DeletedDates, []int64{one22}) {
			t.Errorf("DeletedDates %v, the calendar holds %v; want the 22nd left out", a.rec.DeletedDates, a.lines())
		}
	})
}

// A date's row the record knows nothing of follows its series all the same,
// by its own DTSTAMP.
func TestAliasRowTheRecordLacks(t *testing.T) {
	start := func(t *testing.T) *aliasCal {
		a := newAliasCal(t)
		a.send("series2-request")
		a.send("series2-date-moved")
		a.rec.Dates = nil
		return a
	}
	a := start(t)
	a.send("series2-cancelled")
	if got := a.must(one22).status; got != "CANCELLED" {
		t.Errorf("the date's STATUS is %s after the whole cancellation", got)
	}
	a = start(t)
	a.send("series2-moved-2-series", swap{"DTSTAMP:20261216T131812Z", "DTSTAMP:20261216T131400Z"}) // before the date's
	if a.at(one22) == nil {
		t.Error("a move older than the date deleted it")
	}
	a = start(t)
	a.send("series2-moved-2-series")
	if a.at(one22) != nil {
		t.Error("the moved series still has its old date")
	}
}

// A write that did succeed though pcb never knew: once its row was seen,
// the person may delete it.
func TestAliasPendingRowSeenThenDeleted(t *testing.T) {
	t.Run("a date alone", func(t *testing.T) {
		a := newAliasCal(t)
		p := a.plan(forwarded(t, "series2-date-moved"), false)
		a.apply(p)
		a.rec = &p.Before
		a.send("series2-date-moved", onThe23rd...)
		a.drop(one22)
		wantSilent(t, a.send("series2-date-moved", swap{"SEQUENCE:1", "SEQUENCE:2"}))
		if !slices.Equal(a.rec.DeletedDates, []int64{one22}) {
			t.Errorf("DeletedDates %v, want the date", a.rec.DeletedDates)
		}
	})
	a := newAliasCal(t)
	p := a.plan(forwarded(t, "series-renamed"), false)
	a.apply(p)
	a.rec = &p.Before
	a.send("series-renamed-moved-date")
	if a.rec.Series.Pending {
		t.Error("the series is still pending though its row is there")
	}
	a.drop(series)
	wantSilent(t, a.send("series-moved-3-series-seq1"))
	if !a.rec.Deleted {
		t.Error("the person's deletion is not recorded")
	}
}

// A date's email older than the series' last move or whole cancellation
// says nothing of the series as it is now.
func TestAliasDateOlderThanTheSeriesChange(t *testing.T) {
	t.Run("a change, after the whole cancellation", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-request")
		a.send("series2-cancelled")
		if !a.rec.ChangedAt.Equal(clock(13, 20, 42)) {
			t.Errorf("ChangedAt %v, want the cancellation's DTSTAMP", a.rec.ChangedAt)
		}
		wantSilent(t, a.send("series2-date-moved"))
		wantSilent(t, a.send("series2-date-moved", swap{"SEQUENCE:1", "SEQUENCE:7"}))
		wantRows(t, a, `series: CANCELLED "onedate 1" at 21T10:00, SEQUENCE 2, alias 0 of 2`)
		wantDates(t, a)
	})
	t.Run("a known date of a higher SEQUENCE, after the whole cancellation", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-request")
		a.send("series2-date-moved")
		a.send("series2-cancelled")
		wantSilent(t, a.send("series2-date-moved", swap{"SEQUENCE:1", "SEQUENCE:5"}, swap{"DTSTAMP:20261216T131506Z", "DTSTAMP:20261216T132041Z"}))
		wantRows(t, a,
			`series: CANCELLED "onedate 1" at 21T10:00, SEQUENCE 2, alias 0 of 2`,
			`22T10:00: CANCELLED "onedate 1" at 22T14:00, SEQUENCE 2, alias 0 of 2`)
	})
	t.Run("a date alone, after the whole cancellation", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-date-moved")
		a.send("series2-cancelled")
		wantSilent(t, a.send("series2-date-moved", onThe23rd...))
		wantRows(t, a, `22T10:00: CANCELLED "onedate 1" at 22T14:00, SEQUENCE 2, alias 0 of 2`)
	})
	t.Run("a cancellation, after the series got longer", func(t *testing.T) {
		a := renamedSeries(t)
		a.send("series-moved-3-series-seq1", longer)
		if !a.rec.ChangedAt.Equal(clock(13, 11, 50)) {
			t.Errorf("ChangedAt %v, want the move's DTSTAMP", a.rec.ChangedAt)
		}
		wantSilent(t, a.send("series-moved-1-cancel-date-seq2"))
		wantRows(t, a, `series: CONFIRMED "series 1 renamed" at 21T08:00, SEQUENCE 1, alias 0 of 2`)
		wantDates(t, a)
		// At the same second, it counts.
		wantKind(t, a.send("series-moved-1-cancel-date-seq2", swap{"DTSTAMP:20261216T131135Z", "DTSTAMP:20261216T131150Z"}), store.ActivityAliasCancelled)
		if k := a.must(first22); k.status != "CANCELLED" {
			t.Errorf("the date's STATUS is %s", k.status)
		}
	})
	// The series' own file says which dates it has now, whenever they were
	// written.
	t.Run("a date in a newer file of the series", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed")
		a.send("series-moved-3-series-seq1", longer)
		a.send("series-moved-3-series-seq1", longer, swap{"SEQUENCE:1", "SEQUENCE:2"}, withDate(clock(13, 9, 53), "ACCEPTED", "140000", "143000"))
		eventStart(t, a.must(first22), utc(22, 13))
	})
	// A rename is not such a change: the dates' emails count, even late.
	t.Run("after a rename", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed")
		a.send("series-renamed", swap{"DTSTAMP:20261216T130953Z", "DTSTAMP:20261216T140000Z"}, swap{"SUMMARY:series 1 renamed", "SUMMARY:again"})
		if !a.rec.ChangedAt.IsZero() {
			t.Errorf("ChangedAt %v after a rename, want none", a.rec.ChangedAt)
		}
		wantKind(t, a.send("series-renamed-moved-date"), store.ActivityAliasUpdated)
		wantKind(t, a.send("series-renamed-cancelled-date-no-alias"), store.ActivityAliasCancelled)
		wantRows(t, a,
			`series: CONFIRMED "again" at 21T08:00, SEQUENCE 0, alias 3 of 2`,
			`22T08:00: CONFIRMED "series 1 renamed" at 22T13:00, SEQUENCE 1, alias 3 of 2`,
			`23T08:00: CANCELLED "again" at 23T08:00, SEQUENCE 1, alias 3 of 2`)
	})
}

// The series' own email comes late: what was written after it stays.
func TestAliasSeriesChangeOlderThanADate(t *testing.T) {
	t.Run("a move", func(t *testing.T) {
		a := renamedSeries(t)
		a.send("series-renamed-moved-date",
			swap{"RECURRENCE-ID;TZID=Europe/Paris:20261222T090000", "RECURRENCE-ID;TZID=Europe/Paris:20261222T100000"},
			swap{"SEQUENCE:1", "SEQUENCE:2"}, swap{"DTSTAMP:20261216T131009Z", "DTSTAMP:20261216T131300Z"}, swap{"20261222T14", "20261222T16"})
		wantKind(t, a.send("series-moved-3-series-seq1"), store.ActivityAliasUpdated)
		wantRows(t, a,
			`series: CONFIRMED "series 1 renamed" at 21T09:00, SEQUENCE 1, alias 0 of 2`,
			`22T09:00: CONFIRMED "series 1 renamed" at 22T15:00, SEQUENCE 2, alias 3 of 2`)
		wantDates(t, a, first22+3600)
	})
	t.Run("a whole cancellation", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-request")
		a.send("series2-date-moved")
		a.send("series2-date-moved", append([]swap{{"SEQUENCE:1", "SEQUENCE:4"}, {"DTSTAMP:20261216T131506Z", "DTSTAMP:20261216T133000Z"}}, onThe23rd...)...)
		a.send("series2-cancelled")
		wantRows(t, a,
			`series: CANCELLED "onedate 1" at 21T10:00, SEQUENCE 2, alias 0 of 2`,
			`22T10:00: CANCELLED "onedate 1" at 22T14:00, SEQUENCE 2, alias 0 of 2`,
			`23T10:00: CONFIRMED "onedate 1" at 23T14:00, SEQUENCE 4, alias 0 of 2`)
		if a.rec.Dates[one22+86400].Cancelled {
			t.Error("the newer date is recorded as cancelled")
		}
	})
}

// A dropped date starts again: the organizer numbers its next change from
// the series', below what the date had.
func TestAliasDroppedDateChangedAgain(t *testing.T) {
	a := renamedSeries(t)
	a.send("series-renamed-moved-date", swap{"SEQUENCE:1", "SEQUENCE:3"})
	a.send("series-moved-1-cancel-date-seq2", swap{"SEQUENCE:2", "SEQUENCE:4"})
	a.send("series-moved-3-series-seq1", longer)
	wantDates(t, a)
	wantKind(t, a.send("series-renamed-moved-date", swap{"SEQUENCE:1", "SEQUENCE:2"}, swap{"DTSTAMP:20261216T131009Z", "DTSTAMP:20261217T090000Z"}), store.ActivityAliasUpdated)
	wantRows(t, a,
		`series: CONFIRMED "series 1 renamed" at 21T08:00, SEQUENCE 1, alias 0 of 2`,
		`22T08:00: CONFIRMED "series 1 renamed" at 22T13:00, SEQUENCE 2, alias 3 of 2`)
}

// EXDATE alone is not a move: only the dates it newly names go, and the
// alias's answer stays.
func TestAliasExdateIsNotAMove(t *testing.T) {
	needsAction := swap{"PARTSTAT=ACCEPTED", "PARTSTAT=NEEDS-ACTION"}
	kept := []string{
		`22T08:00: CONFIRMED "series 1 renamed" at 22T13:00, SEQUENCE 1, alias 3 of 2`,
		`23T08:00: CANCELLED "series 1 renamed" at 23T08:00, SEQUENCE 1, alias 3 of 2`,
	}
	t.Run("added, of another date", func(t *testing.T) {
		a := renamedSeries(t)
		a.send("series-renamed", swap{"RRULE:FREQ=DAILY;COUNT=4", exdate24}, swap{"SEQUENCE:0", "SEQUENCE:1"}, needsAction)
		wantRows(t, a, append([]string{`series: CONFIRMED "series 1 renamed" at 21T08:00, SEQUENCE 1, alias 3 of 2`}, kept...)...)
		wantDates(t, a, first22, first23)
		if !a.rec.ChangedAt.IsZero() {
			t.Errorf("ChangedAt %v, want none", a.rec.ChangedAt)
		}
	})
	t.Run("added, of a changed date", func(t *testing.T) {
		a := renamedSeries(t)
		at22 := []swap{
			{"RRULE:FREQ=DAILY;COUNT=4", "RRULE:FREQ=DAILY;COUNT=4\nEXDATE;TZID=Europe/Paris:20261222T090000"},
			{"SEQUENCE:0", "SEQUENCE:1"}, {"DTSTAMP:20261216T130953Z", "DTSTAMP:20261216T140000Z"},
		}
		a.send("series-renamed", at22...)
		want := []string{`series: CONFIRMED "series 1 renamed" at 21T08:00, SEQUENCE 1, alias 3 of 2`, kept[1]}
		wantRows(t, a, want...)
		wantDates(t, a, first23)
		// Its older emails, late, do not bring it back.
		wantSilent(t, a.send("series-renamed-moved-date"))
		wantSilent(t, a.send("series-moved-1-cancel-date-seq2"))
		wantRows(t, a, want...)
	})
	t.Run("late, of a date changed since", func(t *testing.T) {
		a := renamedSeries(t)
		a.send("series-renamed", swap{"RRULE:FREQ=DAILY;COUNT=4", "RRULE:FREQ=DAILY;COUNT=4\nEXDATE;TZID=Europe/Paris:20261222T090000"},
			swap{"SEQUENCE:0", "SEQUENCE:1"}, swap{"DTSTAMP:20261216T130953Z", "DTSTAMP:20261216T131000Z"})
		wantRows(t, a, append([]string{`series: CONFIRMED "series 1 renamed" at 21T08:00, SEQUENCE 1, alias 3 of 2`}, kept...)...)
	})
	t.Run("known already, of a date changed since", func(t *testing.T) {
		a := newAliasCal(t)
		at22 := swap{"RRULE:FREQ=DAILY;COUNT=4", "RRULE:FREQ=DAILY;COUNT=4\nEXDATE;TZID=Europe/Paris:20261222T090000"}
		a.send("series-renamed", at22)
		wantKind(t, a.send("series-renamed-moved-date"), store.ActivityAliasUpdated)
		a.send("series-renamed", at22, swap{"DTSTAMP:20261216T130953Z", "DTSTAMP:20261216T140000Z"})
		wantRows(t, a, `series: CONFIRMED "series 1 renamed" at 21T08:00, SEQUENCE 0, alias 3 of 2`, kept[0])
	})
	t.Run("removed", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed", swap{"RRULE:FREQ=DAILY;COUNT=4", exdate24})
		a.send("series-renamed-moved-date")
		a.answer(series, events.StatusTentative, clock(13, 20, 0))
		a.send("series-renamed", swap{"DTSTAMP:20261216T130953Z", "DTSTAMP:20261216T140000Z"}, needsAction)
		wantRows(t, a, `series: CONFIRMED "series 1 renamed" at 21T08:00, SEQUENCE 0, alias 1 of 2`, kept[0])
	})
}

// A date without a row whose times are the series' own is no new question:
// it shows what the person said of the series, or of that date.
func TestAliasStatusOfANewDate(t *testing.T) {
	sameTimes := swap{"20261222T15", "20261222T11"}
	start := func(t *testing.T) *aliasCal {
		a := newAliasCal(t)
		a.send("series2-request")
		a.answer(series, events.StatusAccepted, clock(13, 14, 0))
		return a
	}
	for _, tt := range []struct {
		name     string
		answered time.Time
		edits    []swap
		want     int
	}{
		{"the same times", clock(13, 14, 0), []swap{sameTimes}, events.StatusAccepted},
		{"the same times, written before the answer", clock(14, 0, 0), []swap{sameTimes}, events.StatusAccepted},
		{"the same times, the file answers", clock(13, 14, 0), []swap{sameTimes, {"PARTSTAT=NEEDS-ACTION", "PARTSTAT=DECLINED"}}, events.StatusDeclined},
		{"other times", clock(13, 14, 0), nil, events.StatusNeedsAction},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := start(t)
			a.rec.AnsweredAt = tt.answered
			a.send("series2-date-moved", tt.edits...)
			if got := a.must(one22).guests[guestAlias]; got != tt.want {
				t.Errorf("the alias's status is %d, want %d", got, tt.want)
			}
		})
	}
	t.Run("the date's own, recorded", func(t *testing.T) {
		a := start(t)
		a.send("series2-date-moved", sameTimes, swap{"PARTSTAT=NEEDS-ACTION", "PARTSTAT=DECLINED"})
		a.drop(one22)
		a.send("series2-date-moved", sameTimes, swap{"SEQUENCE:1", "SEQUENCE:2"})
		if got := a.must(one22).guests[guestAlias]; got != events.StatusDeclined {
			t.Errorf("the alias's status is %d, want the one the date had", got)
		}
	})
	t.Run("the date's own, reset by an answer since", func(t *testing.T) {
		a := start(t)
		a.send("series2-date-moved", sameTimes, swap{"PARTSTAT=NEEDS-ACTION", "PARTSTAT=DECLINED"})
		a.drop(one22)
		a.rec.AnsweredAt = clock(14, 0, 0)
		r, err := planAliasRestore(a.group(a.uid), *a.rec, a.d)
		if err != nil {
			t.Fatal(err)
		}
		a.apply(r)
		if got := a.must(one22).guests[guestAlias]; got != events.StatusNeedsAction {
			t.Errorf("the alias's status is %d, want none yet", got)
		}
	})
	t.Run("never written, the series answered since", func(t *testing.T) {
		a := start(t)
		a.fail("series2-date-moved", sameTimes)
		a.answer(series, events.StatusDeclined, clock(14, 0, 0))
		a.send("series2-date-moved", sameTimes)
		if got := a.must(one22).guests[guestAlias]; got != events.StatusDeclined {
			t.Errorf("the alias's status is %d, want the series' present one", got)
		}
	})
	t.Run("in its series' own file", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed", withDate(clock(13, 9, 53), "NEEDS-ACTION", "090000", "093000"))
		if got := a.must(first22).guests[guestAlias]; got != events.StatusAccepted {
			t.Errorf("the alias's status is %d, want the one the file gives the series", got)
		}
	})
	t.Run("cancelled, the series declined", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed") // it says ACCEPTED
		a.answer(series, events.StatusDeclined, clock(13, 10, 0))
		a.send("series-renamed-cancelled-date-no-alias")
		if got := a.must(first23).guests[guestAlias]; got != events.StatusDeclined {
			t.Errorf("the alias's status is %d, want what the person answered", got)
		}
	})
}

// withDate adds to a file of the first series its changed date of the 22nd,
// written at stamp.
func withDate(stamp time.Time, partstat, from, to string) swap {
	return swap{"END:VCALENDAR", "BEGIN:VEVENT\nUID:e926d144fbb442937e87@example.org\nDTSTAMP:" + stamp.Format("20060102T150405Z") + "\nSEQUENCE:0\n" +
		"ORGANIZER:mailto:organizer@example.org\nATTENDEE;PARTSTAT=" + partstat + ":mailto:guest@alias.example.org\n" +
		"RECURRENCE-ID;TZID=Europe/Paris:20261222T090000\nDTSTART;TZID=Europe/Paris:20261222T" + from + "\n" +
		"DTEND;TZID=Europe/Paris:20261222T" + to + "\nSUMMARY:in the file\nEND:VEVENT\nEND:VCALENDAR"}
}

// Only the organizer's own address takes over an event pcb has no record
// of: every guest holds its file.
func TestAliasAdoptOnlyFromTheOrganizer(t *testing.T) {
	a := newAliasCal(t)
	a.send("event-renamed")
	a.rec = nil
	for _, sender := range []string{"other@example.org", "booking@tool.example.org", ""} {
		f := forwarded(t, "event-moved")
		f.Sender, f.ReverseAlias = sender, "other@simplelogin.example.org"
		p := a.plan(f, true)
		wantIgnored(t, p, "sent by someone else than the organizer")
		if p.Event.UID != "" {
			t.Errorf("from %q: a record is made", sender)
		}
	}
	f := forwarded(t, "event-moved")
	f.Sender = "Organizer@Example.org"
	p := a.plan(f, true)
	wantKind(t, p, store.ActivityAliasUpdated)
	a.apply(p)
	eventStart(t, a.must(series), utc(21, 16))
	if a.rec.ReverseAlias != reverseAlias {
		t.Errorf("reverse alias %q", a.rec.ReverseAlias)
	}
}

// After a logout the old emails are read again over the calendar they led
// to: the adopted record does not bring a dropped date back.
func TestAliasAdoptThenOldEmails(t *testing.T) {
	a := renamedSeries(t)
	a.send("series-moved-3-series-seq1")
	want := a.lines()
	a.rec = nil
	for _, name := range []string{"series-renamed", "series-renamed-moved-date", "series-renamed-cancelled-date-no-alias", "series-moved-1-cancel-date-seq2", "series-moved-3-series-seq1"} {
		p := a.plan(forwarded(t, name), true)
		wantSilent(t, p)
		a.apply(p)
	}
	wantRows(t, a, want...)
	// A date that is there still takes its own newer emails.
	b := renamedSeries(t)
	b.send("series-renamed", swap{"DTSTAMP:20261216T130953Z", "DTSTAMP:20261216T140000Z"})
	b.rec = nil
	b.apply(b.plan(forwarded(t, "series-renamed"), true))
	wantKind(t, b.send("series-moved-1-cancel-date-seq2"), store.ActivityAliasCancelled)
}

// The organizer's emails of three real events, in the order they were sent.
var aliasHistories = map[string][]string{
	"renamed and moved": {
		"series-renamed", "series-renamed-moved-date", "series-renamed-cancelled-date-no-alias",
		"series-moved-1-cancel-date-seq2", "series-moved-2-cancel-date", "series-moved-3-series-seq1",
	},
	"one date, moved, cancelled": {
		"series2-request", "series2-date-moved", "series2-date-cancelled", "series2-moved-1-cancel-date",
		"series2-moved-2-series", "series2-date-moved-again", "series2-cancelled",
	},
	"a single event": {"event-renamed", "event-moved", "event-cancelled"},
}

// Whichever email's write fails, and whenever it is tried again, the
// calendar ends as if none had failed.
func TestAliasOneFailedWriteInEveryOrder(t *testing.T) {
	// Where it cannot: the move comes after the whole cancellation, which is
	// newer. A cancellation keeps the content it finds, so the event stays
	// cancelled at its times before the move. Nothing of it takes place, in
	// either order.
	differ := map[string][]string{
		"one date, moved, cancelled/series2-moved-2-series after series2-cancelled": {
			`series: CANCELLED "onedate 1" at 21T10:00, SEQUENCE 2, alias 0 of 2`,
			`22T10:00: CANCELLED "onedate 1" at 22T14:00, SEQUENCE 2, alias 0 of 2`,
			`23T11:00: CANCELLED "onedate 1" at 23T14:00, SEQUENCE 2, alias 0 of 2`,
		},
		"a single event/event-moved after event-cancelled": {
			`series: CANCELLED "answer 1 renamed" at 21T15:00, SEQUENCE 2, alias 3 of 2`,
		},
	}
	met := 0
	for name, files := range aliasHistories {
		// Every prefix: a calendar is right at every moment, not only last.
		for n := 2; n <= len(files); n++ {
			inOrder := newAliasCal(t)
			for _, f := range files[:n] {
				inOrder.send(f)
			}
			want := inOrder.lines()
			for i := range n - 1 {
				for j := i + 1; j < n; j++ {
					// The retry runs after files[j], then the emails go on.
					order := fmt.Sprintf("%s/%s after %s", name, files[i], files[j])
					t.Run(fmt.Sprintf("%s, %d emails", order, n), func(t *testing.T) {
						a := newAliasCal(t)
						for k, f := range files[:n] {
							if k == i {
								// One with nothing to write can still fail to be
								// read: the record then stays as it was.
								if p := a.plan(forwarded(t, f), false); len(p.Write.Ops) > 0 {
									a.fail(f)
								}
								continue
							}
							a.send(f)
							if k == j {
								a.send(files[i])
							}
						}
						want := want
						if other, ok := differ[order]; ok {
							want = other
							met++
						}
						wantRows(t, a, want...)
						if a.rec.Series.Pending && len(a.rows) > 0 || slices.ContainsFunc(slices.Collect(maps.Values(a.rec.Dates)), func(v store.AliasVersion) bool { return v.Pending }) {
							t.Error("the record still waits for a write")
						}
					})
				}
			}
		}
	}
	if met != len(differ) {
		t.Errorf("%d of the %d orders that differ were met", met, len(differ))
	}
}
