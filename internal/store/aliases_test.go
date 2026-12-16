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

func aliasesFixture(t *testing.T) (*store.Aliases, string) {
	t.Helper()
	f := newFixture(t)
	return store.NewAliases(f.state, &seal.KeyFile{Path: f.key}), f.state
}

func setAliases(t *testing.T, a *store.Aliases, log store.AliasLog) {
	t.Helper()
	err := a.Update(ctx(t), func(l *store.AliasLog) error { *l = log; return nil })
	if err != nil {
		t.Fatal(err)
	}
}

func TestAliasesRoundTrip(t *testing.T) {
	a, state := aliasesFixture(t)
	if l, err := a.Load(); err != nil || !reflect.DeepEqual(l, store.AliasLog{}) {
		t.Fatalf("missing file: %+v, %v", l, err)
	}
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	want := store.AliasLog{
		Position: at, Next: at.Add(-time.Second), Adopting: true,
		Handled: map[string]time.Time{"msg-1": at.Add(-time.Hour), "msg-2": at},
		Retries: []store.AliasRetry{{MessageID: "msg-3", UID: "secret-uid-43", Time: at.Add(-time.Minute), First: true, Attempts: 2,
			Since: at.Add(-time.Second), NextTry: at.Add(time.Minute), OverLimit: true, Kind: store.ActivityAliasCancelled,
			Refused: &store.ActivityEntry{At: at, Kind: store.ActivityAliasIgnored, Detail: "refused"}}},
		Stopped: store.AliasRetry{MessageID: "msg-4", Time: at, Attempts: 1, Since: at, NextTry: at.Add(30 * time.Second)},
		Added:   []time.Time{at.Add(-time.Minute), at},
		Events: []store.AliasEvent{{
			UID: "secret-uid-42", CalendarID: "cal",
			Alias: "secret.alias@simplelogin.test", ReverseAlias: "reverse.zed@simplelogin.test", MailboxID: "addr-1",
			Organizer: "boss@elsewhere.test", Sender: "friend@elsewhere.test",
			Series: &store.AliasVersion{Sequence: 3, Stamp: at, Cancelled: true, Pending: true, ICS: []byte("BEGIN:VEVENT\r\nEND:VEVENT\r\n")},
			Dates: map[int64]store.AliasVersion{
				1700000000: {Sequence: 1, Stamp: at, ICS: []byte("one")},
				1700086400: {Sequence: 2, Stamp: at.Add(time.Hour), Cancelled: true, Pending: true, ICS: []byte("two")},
			},
			Digest:       "digest-1",
			ChangedAt:    at.Add(-time.Minute),
			AnsweredAt:   at.Add(time.Minute),
			RestoreUntil: at.Add(2 * time.Minute),
			Ends:         at.Add(24 * time.Hour),
			Deleted:      true,
			DeletedDates: []int64{1700000000, 1700086400},
			Tries:        2, Since: at, NextTry: at.Add(time.Hour),
		}},
	}
	setAliases(t, a, want)
	path := filepath.Join(state, "aliases.sealed")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"secret.alias@simplelogin.test", "secret-uid-42", "secret-uid-43", "reverse.zed", "boss@elsewhere.test"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("aliases.sealed holds %q in clear", s)
		}
	}
	got, err := a.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load = %+v\nwant %+v", got, want)
	}
	if fi, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi, err)
	}
}

// The two sealed files use the same key and envelope: one renamed to the
// other's name must not open.
func TestAliasesNotAnswers(t *testing.T) {
	f := newFixture(t)
	sealer := &seal.KeyFile{Path: f.key}
	answers := store.NewAnswers(f.state, sealer)
	if err := answers.Update(ctx(t), func(l *store.AnswerLog) error {
		l.Intents = append(l.Intents, store.AnswerIntent{ID: "i1", Step: store.StepPrepared})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	aliases := store.NewAliases(f.state, sealer)
	if err := os.Rename(answers.Path, aliases.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := aliases.Load(); !errors.Is(err, seal.ErrCorrupt) {
		t.Errorf("Load of an answers.sealed renamed = %v, want seal.ErrCorrupt", err)
	}
	// And the other way round.
	if err := os.Remove(aliases.Path); err != nil {
		t.Fatal(err)
	}
	setAliases(t, aliases, store.AliasLog{Position: time.Unix(1, 0).UTC()})
	if err := os.Rename(aliases.Path, answers.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := answers.Load(); !errors.Is(err, seal.ErrCorrupt) {
		t.Errorf("Answers.Load of an aliases.sealed renamed = %v, want seal.ErrCorrupt", err)
	}
}

func TestAliasesUpdateErrorWritesNothing(t *testing.T) {
	a, _ := aliasesFixture(t)
	pos := time.Unix(1700000000, 0).UTC()
	setAliases(t, a, store.AliasLog{Position: pos})
	boom := errors.New("boom")
	if err := a.Update(ctx(t), func(l *store.AliasLog) error { l.Position = time.Time{}; return boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if got, _ := a.Load(); !got.Position.Equal(pos) {
		t.Errorf("a failed update changed the log: %+v", got)
	}
	// Nor does one on a file that cannot be opened.
	other := store.NewAliases(filepath.Dir(a.Path), &seal.KeyFile{Path: filepath.Join(t.TempDir(), "other.key")})
	called := false
	if err := other.Update(ctx(t), func(*store.AliasLog) error { called = true; return nil }); err == nil || called {
		t.Errorf("Update opened with the wrong key: %v, called %v", err, called)
	}
	if got, err := a.Load(); err != nil || !got.Position.Equal(pos) {
		t.Errorf("the file was damaged: %+v, %v", got, err)
	}
}

func TestAliasesNewerVersionRefused(t *testing.T) {
	a, _ := aliasesFixture(t)
	newer := []byte(`{"version":2,"sealer":"keyfile","data":"AAAA"}`)
	if err := os.MkdirAll(filepath.Dir(a.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.Path, newer, 0o600); err != nil {
		t.Fatal(err)
	}
	var ue *store.UnsupportedError
	if _, err := a.Load(); !errors.As(err, &ue) || !ue.Newer {
		t.Fatalf("Load of a newer version = %v, want an UnsupportedError{Newer}", err)
	}
	called := false
	if err := a.Update(ctx(t), func(*store.AliasLog) error { called = true; return nil }); !errors.Is(err, store.ErrUnsupported) || called {
		t.Errorf("Update over a newer version = %v, called %v", err, called)
	}
	if raw, _ := os.ReadFile(a.Path); !bytes.Equal(raw, newer) {
		t.Errorf("the newer file was overwritten: %s", raw)
	}
}

func TestAliasesEmptyRemovesFileAndWipe(t *testing.T) {
	a, state := aliasesFixture(t)
	path := filepath.Join(state, "aliases.sealed")
	if err := a.Wipe(ctx(t)); err != nil {
		t.Fatalf("Wipe with no file: %v", err)
	}
	setAliases(t, a, store.AliasLog{Position: time.Unix(1, 0).UTC()})
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	setAliases(t, a, store.AliasLog{})
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an empty log left the file: %v", err)
	}
	setAliases(t, a, store.AliasLog{Handled: map[string]time.Time{"m": time.Unix(1, 0).UTC()}})
	if err := a.Wipe(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Wipe left the file: %v", err)
	}
}

// Each part of the log keeps the file: a log that holds only one of them is
// not empty.
func TestAliasesEachPartKeepsTheFile(t *testing.T) {
	at := time.Unix(1700000000, 0).UTC()
	for name, log := range map[string]store.AliasLog{
		"position": {Position: at},
		"handled":  {Handled: map[string]time.Time{"m": at}},
		"retries":  {Retries: []store.AliasRetry{{MessageID: "m"}}},
		"stopped":  {Stopped: store.AliasRetry{MessageID: "m"}},
		"added":    {Added: []time.Time{at}},
		"events":   {Events: []store.AliasEvent{{UID: "u"}}},
	} {
		a, state := aliasesFixture(t)
		setAliases(t, a, log)
		if _, err := os.Stat(filepath.Join(state, "aliases.sealed")); err != nil {
			t.Errorf("%s: the file is gone: %v", name, err)
		}
	}
}

func TestAliasEventAdding(t *testing.T) {
	seen, pending := store.AliasVersion{}, store.AliasVersion{Pending: true}
	for _, tt := range []struct {
		name string
		e    store.AliasEvent
		want bool
	}{
		{"a pending series", store.AliasEvent{Series: &pending}, true},
		{"a written series", store.AliasEvent{Series: &seen}, false},
		{"a pending series, a written date", store.AliasEvent{Series: &pending, Dates: map[int64]store.AliasVersion{1: pending, 2: seen}}, false},
		{"a written series, a pending date", store.AliasEvent{Series: &seen, Dates: map[int64]store.AliasVersion{1: pending}}, false},
		{"pending dates", store.AliasEvent{Dates: map[int64]store.AliasVersion{1: pending, 2: pending}}, true},
	} {
		if got := tt.e.Adding(); got != tt.want {
			t.Errorf("%s: Adding = %v, want %v", tt.name, got, tt.want)
		}
	}
}
