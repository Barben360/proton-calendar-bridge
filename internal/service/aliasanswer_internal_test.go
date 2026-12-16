package service

import (
	"fmt"
	"strings"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

func TestLeaksAccount(t *testing.T) {
	t.Parallel()
	addrs := []gpa.Address{{Email: ""}, {Email: "Marc@acme.com"}, {Email: "second@proton.local"}}
	for name, tc := range map[string]struct {
		m    mail.Message
		want bool
	}{
		"nothing":            {mail.Message{Subject: "Accepted: Lunch", Body: "guest@alias.example.org has accepted", ICS: []byte("SUMMARY:Lunch\r\n")}, false},
		"subject":            {mail.Message{Subject: "Accepted: call marc@acme.com"}, true},
		"text, another case": {mail.Message{Body: "ask SECOND@Proton.Local"}, true},
		"calendar file":      {mail.Message{ICS: []byte("LOCATION:marc@acme.com\r\n")}, true},
		"across two lines":   {mail.Message{ICS: []byte("LOCATION:marc\r\nSUMMARY:@acme.com\r\n")}, false},
	} {
		if got := leaksAccount(tc.m, addrs); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}

	// Each text in the calendar file, as a line of it holds it.
	for text, want := range map[string]bool{
		// Another address, which only holds one of the account's.
		"jean-marc@acme.com":           false,
		"jean.marc@acme.com":           false,
		"jean_marc@acme.com":           false,
		"jeanmarc@acme.com":            false,
		"2marc@acme.com":               false,
		"mailto:Jean-Marc@Acme.com":    false,
		"marc@acme.com.example":        false,
		"marc@acme.community":          false,
		"marc@acme.com2":               false,
		"marc@acme.com-other.example":  false,
		"jean-\r\n marc@acme.com":      false, // folded
		"marc@acme.com\r\n .example":   false,
		"?user=jean%2Dmarc%40acme.com": false,
		"?user=jean%252Dmarc@acme.com": false,
		"marc%40acme%2Ecommunity":      false,
		"marc@acme.org, marc@com":      false,

		// The account's, whatever is around it.
		"write to marc@acme.com.":                    true,
		"write to marc@acme.com. Thanks":             true,
		"marc@acme.com.\\nThanks":                    true,
		"marc@acme.com-":                             true,
		"marc@acme.com - his own":                    true,
		"<marc@acme.com>":                            true,
		"'marc@acme.com'":                            true,
		"l'marc@acme.com":                            true,
		"_marc@acme.com_":                            true,
		"-marc@acme.com":                             true,
		"...marc@acme.com...":                        true,
		"émarc@acme.comé":                            true,
		"to=marc@acme.com&x=1":                       true,
		"marc@acme.com/room":                         true,
		"jean-marc@acme.com, marc@acme.com":          true, // the second one
		"marc@acme.community marc@acme.com":          true,
		"mar\r\n c@acme.com":                         true, // folded
		"marc\r\n\t@acme.com":                        true,
		"Room 2\\nmarc@acme.com":                     true, // escapes
		"Room 2\\Nmarc@acme.com":                     true,
		"Room 2\\\r\n nmarc@acme.com":                true,
		"C:\\\\marc@acme.com":                        true,
		"marc@acme.com%2Eexample":                    true, // as written, it ends there
		"a\\,marc@acme.com\\;x":                      true,
		"CN=\"Jean^nmarc@acme.com\"":                 true,
		"CN=\"Jean^'marc@acme.com^'\"":               true,
		"?user=marc%40acme.com":                      true, // links
		"?to=mailto%3Amarc@acme.com":                 true,
		"?to=mailto%3amarc%40acme%2ecom":             true,
		"?user=%4D%61rc@acme.com":                    true,
		"?next=%3Fto%3Dmailto%253Amarc%2540acme.com": true,
		"?next=a%5Cnmarc%40acme.com":                 true, // an escape in a link
		"marc" + encoded("@", 30) + "acme.com":       true, // too deep to tell
	} {
		if got := leaksAccount(mail.Message{ICS: []byte("X-TEXT:" + text + "\r\n")}, addrs); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

// encoded is c percent-encoded times times, its percent sign again each time.
func encoded(c string, times int) string {
	out := fmt.Sprintf("%%%02X", c[0])
	for range times - 1 {
		out = strings.Replace(out, "%", "%25", 1)
	}
	return out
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
