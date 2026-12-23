package store_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

func answersFixture(t *testing.T) (*store.Answers, string) {
	t.Helper()
	f := newFixture(t)
	return store.NewAnswers(f.state, &seal.KeyFile{Path: f.key}), f.state
}

func setLog(t *testing.T, a *store.Answers, log store.AnswerLog) {
	t.Helper()
	err := a.Update(ctx(t), func(l *store.AnswerLog) error { *l = log; return nil })
	if err != nil {
		t.Fatal(err)
	}
}

func TestAnswersRoundTripSealed(t *testing.T) {
	a, state := answersFixture(t)
	if l, err := a.Load(); err != nil || len(l.Intents) != 0 || len(l.Activity) != 0 {
		t.Fatalf("missing file: %+v, %v", l, err)
	}
	rid := int64(1700000000)
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	want := store.AnswerLog{
		Intents: []store.AnswerIntent{{
			ID: "i1", CalendarID: "cal", EventID: "ev", UID: "uid-1", RecurrenceID: &rid,
			Answer: "accepted", Comment: "see you", Sequence: 2, Previous: 3,
			AttendeeID: "att", Exceptions: []store.IntentAttendee{{EventID: "ex", AttendeeID: "exatt"}},
			Upgrade: true, From: "me@example.test", To: "org@example.test", Title: "Secret planning meeting",
			ProtonOrganizer: true, DraftID: "d1", Step: store.StepSending,
			Created: at, SendAt: at.Add(time.Minute), Attempts: 2, NextTry: at.Add(time.Hour),
			Alarms: []store.IntentAlarm{{EventID: "ev", Notifications: json.RawMessage(`[{"Type":1}]`)}},
		}},
		Activity: []store.ActivityEntry{{At: at, Kind: store.ActivityReplySent, Title: "Secret planning meeting", Counterparty: "Zed Counterparty", Detail: "ok", Guests: []string{"guest@example.test"}}},
	}
	setLog(t, a, want)
	raw, err := os.ReadFile(filepath.Join(state, "answers.sealed"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"Secret planning meeting", "Zed Counterparty", "org@example.test"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("answers.sealed holds %q in clear", s)
		}
	}
	got, err := a.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load = %+v\nwant %+v", got, want)
	}
	if fi, err := os.Stat(filepath.Join(state, "answers.sealed")); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi, err)
	}
}

// An entry with no guests is written as before there were any.
func TestActivityEntryWithoutGuests(t *testing.T) {
	raw, err := json.Marshal(store.ActivityEntry{Kind: store.ActivityReplySent})
	if err != nil || bytes.Contains(raw, []byte("Guests")) {
		t.Errorf("Marshal = %s, %v", raw, err)
	}
}

func TestAnswersKeepsNewest100(t *testing.T) {
	a, _ := answersFixture(t)
	setLog(t, a, store.AnswerLog{Activity: entries(0, 130)})
	got, err := a.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Activity, entries(30, 130)) {
		t.Errorf("kept %d entries, first %q, last %q", len(got.Activity), got.Activity[0].Title, got.Activity[len(got.Activity)-1].Title)
	}
	// Appending to a full log drops the oldest.
	if err := a.Update(ctx(t), func(l *store.AnswerLog) error {
		l.Activity = append(l.Activity, entries(130, 131)...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, _ = a.Load()
	if len(got.Activity) != store.MaxActivity || got.Activity[0].Title != "e31" || got.Activity[99].Title != "e130" {
		t.Errorf("after an append: %d entries, %q..%q", len(got.Activity), got.Activity[0].Title, got.Activity[len(got.Activity)-1].Title)
	}
}

func entries(from, to int) []store.ActivityEntry {
	var out []store.ActivityEntry
	for i := from; i < to; i++ {
		out = append(out, store.ActivityEntry{At: time.Unix(int64(i), 0).UTC(), Kind: store.ActivityReplySent, Title: fmt.Sprintf("e%d", i)})
	}
	return out
}

func TestAnswersWrongKeyFails(t *testing.T) {
	a, state := answersFixture(t)
	setLog(t, a, store.AnswerLog{Activity: entries(0, 1)})
	other := store.NewAnswers(state, &seal.KeyFile{Path: filepath.Join(t.TempDir(), "other.key")})
	l, err := other.Load()
	if !errors.Is(err, seal.ErrCorrupt) && !errors.Is(err, seal.ErrNoKey) {
		t.Fatalf("Load with another key = %+v, %v", l, err)
	}
	// An update must not overwrite what it cannot open.
	called := false
	if err := other.Update(ctx(t), func(*store.AnswerLog) error { called = true; return nil }); err == nil || called {
		t.Errorf("Update opened with the wrong key: %v, called %v", err, called)
	}
	if got, err := a.Load(); err != nil || len(got.Activity) != 1 {
		t.Errorf("the file was damaged: %+v, %v", got, err)
	}
	// A file that is not an envelope is corrupt.
	if err := os.WriteFile(filepath.Join(state, "answers.sealed"), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Load(); !errors.Is(err, seal.ErrCorrupt) {
		t.Errorf("garbage: %v", err)
	}
}

func TestAnswersEmptyRemovesFile(t *testing.T) {
	a, state := answersFixture(t)
	path := filepath.Join(state, "answers.sealed")
	setLog(t, a, store.AnswerLog{Activity: entries(0, 1)})
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	setLog(t, a, store.AnswerLog{})
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an empty log left the file: %v", err)
	}
}

func TestAnswersWipe(t *testing.T) {
	a, state := answersFixture(t)
	path := filepath.Join(state, "answers.sealed")
	if err := a.Wipe(ctx(t)); err != nil {
		t.Fatalf("Wipe with no file: %v", err)
	}
	setLog(t, a, store.AnswerLog{Activity: entries(0, 1)})
	if err := a.Wipe(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file remains: %v", err)
	}
}

func TestAnswersFailedUpdateWritesNothing(t *testing.T) {
	a, _ := answersFixture(t)
	setLog(t, a, store.AnswerLog{Activity: entries(0, 1)})
	boom := errors.New("boom")
	if err := a.Update(ctx(t), func(l *store.AnswerLog) error { l.Activity = nil; return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if got, _ := a.Load(); len(got.Activity) != 1 {
		t.Errorf("a failed update changed the log: %+v", got)
	}
}

func TestAnswersAlarmsNullAndEmptyKept(t *testing.T) {
	a, _ := answersFixture(t)
	setLog(t, a, store.AnswerLog{Intents: []store.AnswerIntent{{ID: "i", Alarms: []store.IntentAlarm{
		{EventID: "defaults", Notifications: json.RawMessage(`null`)},
		{EventID: "none", Notifications: json.RawMessage(`[]`)},
	}}}})
	got, err := a.Load()
	if err != nil || len(got.Intents) != 1 || len(got.Intents[0].Alarms) != 2 {
		t.Fatalf("Load = %+v, %v", got, err)
	}
	al := got.Intents[0].Alarms
	if string(al[0].Notifications) != "null" || string(al[1].Notifications) != "[]" {
		t.Errorf("alarms read back as %q and %q, want null and []", al[0].Notifications, al[1].Notifications)
	}
}
