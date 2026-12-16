package service

import (
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

func TestLeaksAccount(t *testing.T) {
	t.Parallel()
	addrs := []gpa.Address{{Email: ""}, {Email: "Person@proton.local"}, {Email: "second@proton.local"}}
	for name, tc := range map[string]struct {
		m    mail.Message
		want bool
	}{
		"nothing":            {mail.Message{Subject: "Accepted: Lunch", Body: "guest@alias.example.org has accepted", ICS: []byte("SUMMARY:Lunch\r\n")}, false},
		"subject":            {mail.Message{Subject: "Accepted: call person@proton.local"}, true},
		"text, another case": {mail.Message{Body: "ask SECOND@Proton.Local"}, true},
		"calendar file":      {mail.Message{ICS: []byte("LOCATION:person@proton.local\r\n")}, true},
		"folded":             {mail.Message{ICS: []byte("LOCATION:somewhere per\r\n son@proton.local\r\n")}, true},
		"folded by a tab":    {mail.Message{ICS: []byte("LOCATION:somewhere person\r\n\t@proton.local\r\n")}, true},
		"in a link":          {mail.Message{ICS: []byte("LOCATION:https://meet.example.org/?user=person%40proton.local\r\n")}, true},
		"across two lines":   {mail.Message{ICS: []byte("LOCATION:person\r\nSUMMARY:@proton.local\r\n")}, false},
	} {
		if got := leaksAccount(tc.m, addrs); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// An alias's row is written whole: whatever IDs its attendees then have, the
// token tells the alias's.
func TestStatusHeldByToken(t *testing.T) {
	t.Parallel()
	rows := []events.Row{{ID: "row", Raw: []byte(`{"Attendees":[{"ID":"new","Token":"me","Status":3},{"ID":"b","Token":"boss","Status":0}]}`)}}
	for name, tc := range map[string]struct {
		x    rowStatus
		want bool
	}{
		"another ID":            {rowStatus{"row", "old", 3, "me"}, true},
		"another status":        {rowStatus{"row", "old", 1, "me"}, false},
		"another's token":       {rowStatus{"row", "old", 3, "boss"}, false},
		"a direct invitation's": {rowStatus{"row", "old", 3, ""}, false},
	} {
		if got := statusHeld(tc.x, rows); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The emails' reading saves records it read a while before: it does not undo
// an answer recorded since, and keeps its own later time.
func TestKeepAliasEventKeepsTheAnswer(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct{ known, saved, want time.Time }{
		"recorded since": {at, time.Time{}, at},
		"the later one":  {at, at.Add(time.Hour), at.Add(time.Hour)},
	} {
		log := store.AliasLog{Events: []store.AliasEvent{{UID: "uid", AnsweredAt: tc.known}}}
		keepAliasEvent(&log, store.AliasEvent{UID: "uid", Digest: "new", AnsweredAt: tc.saved}, "cal")
		if ev := log.Events[0]; len(log.Events) != 1 || !ev.AnsweredAt.Equal(tc.want) || ev.Digest != "new" {
			t.Errorf("%s: records %+v, want one, the new one, answered at %v", name, log.Events, tc.want)
		}
	}
}
