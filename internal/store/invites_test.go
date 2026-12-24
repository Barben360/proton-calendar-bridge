package store_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

var invitesNow = time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

// invitesFixture is a journal whose clock is *now.
func invitesFixture(t *testing.T) (*store.Invites, *time.Time) {
	t.Helper()
	f := newFixture(t)
	now := invitesNow
	s := store.NewInvites(f.state, &seal.KeyFile{Path: f.key})
	s.Now = func() time.Time { return now }
	return s, &now
}

func setInvites(t *testing.T, s *store.Invites, log store.InviteLog) {
	t.Helper()
	err := s.Update(ctx(t), func(l *store.InviteLog) error { *l = log; return nil })
	if err != nil {
		t.Fatal(err)
	}
}

// noZeroField fails for any field of v, or of the first element of its
// slices, left zero: a round trip would not see it lost.
func noZeroField(t *testing.T, name string, v reflect.Value) {
	t.Helper()
	if v.IsZero() {
		t.Errorf("the fixture leaves %s zero", name)
		return
	}
	switch {
	case v.Type() == reflect.TypeFor[time.Time]():
	case v.Kind() == reflect.Struct:
		for i := range v.NumField() {
			noZeroField(t, name+"."+v.Type().Field(i).Name, v.Field(i))
		}
	case v.Kind() == reflect.Slice:
		if v.Len() == 0 {
			t.Errorf("the fixture leaves %s empty", name)
			return
		}
		noZeroField(t, name+"[0]", v.Index(0))
	}
}

func TestInvitesRoundTrip(t *testing.T) {
	s, _ := invitesFixture(t)
	if l, err := s.Load(); err != nil || !reflect.DeepEqual(l, store.InviteLog{}) {
		t.Fatalf("missing file: %+v, %v", l, err)
	}
	rid := int64(1700000000)
	at := func(m int) time.Time { return invitesNow.Add(time.Duration(m) * time.Minute) }
	want := store.InviteLog{
		Runs: []store.InviteRun{{
			ID: "r1", CalendarID: "cal", UID: "uid-1", Name: "uid-1.ics", Title: "Secret planning meeting", From: "me@example.test",
			Step: store.InviteStepSending,
			Emails: []store.InviteEmail{{
				Kind: store.InviteEmailUpdate, To: []string{"guest@example.test"}, RecurrenceID: &rid,
				Subject: "Updated invitation", Body: "it moved", ICS: []byte("BEGIN:VCALENDAR"), DraftID: "d1",
				SendAt: at(1), Outcome: store.InviteOutcomeSending, Events: []byte("the events"), Changed: []string{"time"}, Counted: true, Ends: at(9), NoRow: true, Unanswered: true, Why: "the network", Said: store.InviteOutcomeUnknown,
			}},
			Body: []byte("the object"), New: true, Sequence: 4, Statuses: map[string]int{"token": 3}, Skipped: []string{"skipped@example.test"},
			Known: []string{"row-0"}, Stubs: [][]byte{[]byte(`{"SharedKeyPacket":"cGFja2V0"}`)}, Deleted: []string{"row-2"}, Cancelled: []byte("BEGIN:VCALENDAR"), Filled: true,
			LastTold: []store.LastTold{{Run: "r1", UID: "uid-1", RecurrenceID: &rid, Sequence: 3, GivenUp: true, Until: at(10)}},
			Created:  []store.InviteRow{{ID: "row-1", ETag: "v1"}},
			Tokens:   map[string]string{"guest@example.test": "a token"},
			Planned:  []store.SeenRow{{ID: "row-0", RecurrenceID: &rid, Sequence: 2, Sees: "a digest", Exdates: []int64{rid}, Guests: []string{"a token"}}},
			Own:      []string{"the account's token"},
			Replaced: true, Strayed: []string{"strayed@example.test"},
			Started: at(2), NextTry: at(3), Ends: at(4), Attempts: 2, Refused: 1, Unreached: 3, Unanswered: 1, Unrecorded: true, GivenUp: at(3), Offline: true, Tried: at(2), Seen: "a digest",
			Reached: []store.Reached{{Email: "reached@example.test", Token: "a token", RecurrenceID: &rid, Maybe: true, Off: true, Seen: "a digest"}},
		}},
		NotTold: []store.NotTold{{
			CalendarID: "cal2", UID: "uid-2", Title: "Other meeting", Email: "untold@example.test",
			RecurrenceID: &rid, Added: true, Since: at(5), Ends: at(6), Seen: "a digest",
		}},
		Cancelled: []store.Cancelled{{Run: "r0", UID: "uid-3", Sequence: 5, Until: at(8)}},
		LastTold:  []store.LastTold{{Run: "r0", UID: "uid-3", RecurrenceID: &rid, Sequence: 6, GivenUp: true, Until: at(11)}},
		Sent:      []store.SentCount{{At: at(-7), Recipients: 3}},
	}
	noZeroField(t, "InviteLog", reflect.ValueOf(want))
	setInvites(t, s, want)
	raw, err := os.ReadFile(s.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"Secret planning meeting", "guest@example.test", "untold@example.test"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Errorf("invites.sealed holds %q in clear", secret)
		}
	}
	got, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load = %+v\nwant %+v", got, want)
	}
	if fi, err := os.Stat(s.Path); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi, err)
	}
	if filepath.Base(s.Path) != "invites.sealed" || filepath.Base(s.LockPath) != "invites.lock" {
		t.Errorf("paths %s, %s", s.Path, s.LockPath)
	}
	if err := s.Wipe(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Wipe left the file: %v", err)
	}
}

func TestInvitesUnreadableFailsClosed(t *testing.T) {
	s, _ := invitesFixture(t)
	setInvites(t, s, store.InviteLog{Runs: []store.InviteRun{{ID: "r1"}}})
	refused := func(what string, s *store.Invites) {
		t.Helper()
		l, err := s.Load()
		if !errors.Is(err, seal.ErrCorrupt) && !errors.Is(err, seal.ErrNoKey) {
			t.Errorf("%s: Load = %+v, %v", what, l, err)
		}
		before, _ := os.ReadFile(s.Path)
		called := false
		if err := s.Update(ctx(t), func(*store.InviteLog) error { called = true; return nil }); err == nil || called {
			t.Errorf("%s: Update = %v, called %v", what, err, called)
		}
		if after, err := os.ReadFile(s.Path); err != nil || !bytes.Equal(after, before) {
			t.Errorf("%s: the file changed: %v", what, err)
		}
	}
	other := *s
	other.Sealer = &seal.KeyFile{Path: filepath.Join(t.TempDir(), "other.key")}
	refused("another key", &other)

	// Another sealed store renamed is not a journal.
	answers := store.NewAnswers(filepath.Dir(s.Path), s.Sealer)
	setLog(t, answers, store.AnswerLog{Activity: entries(0, 1)})
	if err := os.Rename(answers.Path, s.Path); err != nil {
		t.Fatal(err)
	}
	refused("an answers.sealed renamed", s)

	if err := os.WriteFile(s.Path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("garbage", s)
}

func TestInvitesUpdateDropsOldCounts(t *testing.T) {
	s, now := invitesFixture(t)
	old := store.SentCount{At: invitesNow.Add(-2 * time.Hour), Recipients: 1}
	recent := store.SentCount{At: invitesNow.Add(-time.Hour), Recipients: 2}
	setInvites(t, s, store.InviteLog{Sent: []store.SentCount{old, recent}})
	update := func() []store.SentCount {
		t.Helper()
		if err := s.Update(ctx(t), func(*store.InviteLog) error { return nil }); err != nil {
			t.Fatal(err)
		}
		l, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		return l.Sent
	}
	*now = old.At.Add(24 * time.Hour) // a day old, not older
	if got := update(); !reflect.DeepEqual(got, []store.SentCount{old, recent}) {
		t.Errorf("at 24 h: %+v", got)
	}
	*now = now.Add(time.Second)
	if got := update(); !reflect.DeepEqual(got, []store.SentCount{recent}) {
		t.Errorf("past 24 h: %+v", got)
	}
	*now = recent.At.Add(25 * time.Hour)
	update()
	if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a log with only old counts left the file: %v", err)
	}
}

// Each kind of content alone keeps the file; none leaves no file.
func TestInvitesEmptyRemovesFile(t *testing.T) {
	s, _ := invitesFixture(t)
	setInvites(t, s, store.InviteLog{})
	if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an empty log made a file: %v", err)
	}
	for name, log := range map[string]store.InviteLog{
		"a run":       {Runs: []store.InviteRun{{ID: "r1"}}},
		"not told":    {NotTold: []store.NotTold{{Email: "untold@example.test"}}},
		"a cancelled": {Cancelled: []store.Cancelled{{UID: "uid-1", Until: invitesNow.Add(time.Hour)}}},
		"a date":      {LastTold: []store.LastTold{{UID: "uid-1", Until: invitesNow.Add(time.Hour)}}},
		"a count":     {Sent: []store.SentCount{{At: invitesNow, Recipients: 1}}},
	} {
		setInvites(t, s, log)
		if got, err := s.Load(); err != nil || !reflect.DeepEqual(got, log) {
			t.Errorf("%s: Load = %+v, %v", name, got, err)
		}
		setInvites(t, s, store.InviteLog{})
		if _, err := os.Stat(s.Path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after %s, an empty log left the file: %v", name, err)
		}
	}
}

// The guests not told are forgotten once their meeting is over, and only then.
func TestInvitesUpdateDropsEndedNotTold(t *testing.T) {
	s, now := invitesFixture(t)
	endless := store.NotTold{Email: "a@example.test"}
	ends := store.NotTold{Email: "b@example.test", Ends: invitesNow.Add(time.Hour)}
	setInvites(t, s, store.InviteLog{NotTold: []store.NotTold{endless, ends}})
	for _, c := range []struct {
		after time.Duration
		want  []store.NotTold
	}{{time.Hour - time.Second, []store.NotTold{endless, ends}}, {time.Hour, []store.NotTold{endless}}} {
		*now = invitesNow.Add(c.after)
		if got, err := s.NotTold(); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("after %s: NotTold = %+v, %v; want %+v", c.after, got, err, c.want)
		}
		if err := s.Update(ctx(t), func(*store.InviteLog) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if l, err := s.Load(); err != nil || !reflect.DeepEqual(l.NotTold, c.want) {
			t.Errorf("after %s: the file holds %+v, %v; want %+v", c.after, l.NotTold, err, c.want)
		}
	}
}

// A run given up is forgotten once its meeting is over, a year after its save for
// one without end; one in progress never is.
func TestInvitesUpdateDropsEndedGivenUp(t *testing.T) {
	s, now := invitesFixture(t)
	ends := invitesNow.Add(time.Hour)
	setInvites(t, s, store.InviteLog{Runs: []store.InviteRun{
		{ID: "running", Started: invitesNow, Ends: ends},
		{ID: "ends", Started: invitesNow, Ends: ends, GivenUp: invitesNow},
		{ID: "endless", Started: invitesNow, GivenUp: invitesNow},
	}})
	for _, c := range []struct {
		at   time.Time
		want []string
	}{
		{ends.Add(-time.Second), []string{"running", "ends", "endless"}},
		{ends, []string{"running", "endless"}},
		{invitesNow.AddDate(1, 0, 0).Add(-time.Second), []string{"running", "endless"}},
		{invitesNow.AddDate(1, 0, 0), []string{"running"}},
	} {
		*now = c.at
		if err := s.Update(ctx(t), func(*store.InviteLog) error { return nil }); err != nil {
			t.Fatal(err)
		}
		l, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range l.Runs {
			got = append(got, r.ID)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("at %s: the runs %v, want %v", c.at, got, c.want)
		}
	}
}

// countingSealer counts what it opens.
type countingSealer struct {
	seal.Sealer
	opened int
}

func (c *countingSealer) Open(sealed, aad []byte) ([]byte, error) {
	c.opened++
	return c.Sealer.Open(sealed, aad)
}

// NotTold opens the file once, and again when another process or a logout
// changed it. A file that cannot be opened is said once a minute.
func TestInvitesNotToldReadsAgainOnlyAChangedFile(t *testing.T) {
	s, now := invitesFixture(t)
	sealer := &countingSealer{Sealer: s.Sealer}
	reader := store.NewInvites(filepath.Dir(s.Path), sealer)
	reader.Now = s.Now
	want := func(what string, opened int, emails ...string) {
		t.Helper()
		var got []string
		for range 3 {
			list, err := reader.NotTold()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			got = nil
			for _, n := range list {
				got = append(got, n.Email)
			}
		}
		if !reflect.DeepEqual(got, emails) || sealer.opened != opened {
			t.Errorf("%s: %q after %d opens, want %q after %d", what, got, sealer.opened, emails, opened)
		}
	}
	want("no file", 0)
	setInvites(t, s, store.InviteLog{NotTold: []store.NotTold{{Email: "a@example.test"}}})
	want("one guest", 1, "a@example.test")
	setInvites(t, s, store.InviteLog{NotTold: []store.NotTold{{Email: "b@example.test"}}})
	want("another", 2, "b@example.test")
	if err := s.Wipe(ctx(t)); err != nil {
		t.Fatal(err)
	}
	want("wiped", 2)

	if err := os.WriteFile(s.Path, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, fails := range []bool{true, false, false} {
		if list, err := reader.NotTold(); (err != nil) != fails || len(list) != 0 {
			t.Errorf("garbage, read %d: %+v, %v; want an error: %v", i, list, err, fails)
		}
	}
	*now = now.Add(time.Minute)
	if _, err := reader.NotTold(); err == nil {
		t.Error("garbage a minute later: no error")
	}
}
