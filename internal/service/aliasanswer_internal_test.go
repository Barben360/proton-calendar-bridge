package service

import (
	"cmp"
	"fmt"
	"strings"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// echo is an answer through an alias, and what its event holds as written in
// its lines.
type echo struct{ alias, organizer, uid, cn, title, location, comment string }

// leaks is leaksAccount on the reply pcb builds of e, whose empty fields are
// other people's, for an account with three addresses.
func (e echo) leaks(t *testing.T) bool {
	t.Helper()
	in := store.AnswerIntent{From: cmp.Or(e.alias, "guest@alias.example.org"), To: cmp.Or(e.organizer, "boss@example.org"), UID: cmp.Or(e.uid, "kickoff@example.org")}
	cals, err := ical.Parse([]byte(strings.Join([]string{"BEGIN:VEVENT", "UID:" + in.UID, "DTSTART:20261216T090000Z", "SUMMARY:" + cmp.Or(e.title, "Kickoff"),
		"LOCATION:" + e.location, "ORGANIZER;CN=" + cmp.Or(e.cn, "Boss") + ":mailto:" + in.To, "END:VEVENT", ""}, "\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	m, err := mail.BuildReply(mail.Reply{From: in.From, To: in.To, Answer: mail.AnswerAccepted, Comment: e.comment, Event: cals[0], Now: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	return leaksAccount(in, m, []gpa.Address{{Email: ""}, {Email: "Marc@acme.com"}, {Email: "eve@proton.local"}})
}

// The organizer's address, the alias and the UID are echoed, whatever they
// hold; the account's addresses are refused everywhere else.
func TestLeaksAccount(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		e    echo
		want bool
	}{
		"nothing":                          {echo{comment: "See you", location: "marc@acme.org, marc@com"}, false},
		"a link":                           {echo{location: "https://example.org/?next=%2Fa%2520b%2540c"}, false},
		"another's address as organizer":   {echo{organizer: "jean-marc@acme.com"}, false},
		"in another case":                  {echo{organizer: "Jean.Marc@Acme.com"}, false},
		"a longer domain as organizer":     {echo{organizer: "marc@acme.com.example"}, false},
		"a UID that ends with the address": {echo{uid: "20261216-marc@acme.com"}, false},
		"another's address as alias":       {echo{alias: "lists.marc@acme.com"}, false},
		"its address as its name":          {echo{organizer: "jean-marc@acme.com", cn: "jean-marc@acme.com"}, false},
		"quoted, in another case":          {echo{organizer: "jean-marc@acme.com", cn: `"Jean-Marc@Acme.com"`}, false},
		"its address as its EMAIL":         {echo{organizer: "jean-marc@acme.com", cn: `Jean;EMAIL="Jean-Marc@acme.com"`}, false},
		"as its name and its EMAIL":        {echo{organizer: "jean-marc@acme.com", cn: "jean-marc@acme.com;EMAIL=jean-marc@acme.com"}, false},
		"every character of an address":    {echo{organizer: "J.2_x+y-marc@acme.com"}, false},
		"all three":                        {echo{alias: "lists.marc@acme.com", organizer: "jean-marc@acme.com", uid: "1-marc@acme.com"}, false},

		"the account as organizer":             {echo{organizer: "marc@ACME.com"}, true},
		"as organizer, encoded":                {echo{organizer: "marc%40acme.com"}, true},
		"behind the organizer's address":       {echo{organizer: "boss@example.org?cc=marc@acme.com"}, true},
		"the account as alias":                 {echo{alias: "marc@acme.com"}, true},
		"the organizer's name":                 {echo{organizer: "jean-marc@acme.com", cn: "marc@acme.com"}, true},
		"the organizer's name, encoded":        {echo{cn: `"Jean^nmarc%40acme.com"`}, true},
		"another address as its name":          {echo{organizer: "jean-marc@acme.com", cn: "jean-marc@acme.com.example"}, true},
		"a name around its address":            {echo{organizer: "jean-marc@acme.com", cn: `"Jean jean-marc@acme.com"`}, true},
		"a name that holds the account's":      {echo{organizer: "jean-marc@acme.com", cn: `"Marc marc@acme.com"`}, true},
		"the account's as EMAIL":               {echo{organizer: "jean-marc@acme.com", cn: "Jean;EMAIL=marc@acme.com"}, true},
		"the alias as the organizer's EMAIL":   {echo{alias: "x-marc@acme.com", organizer: "jean-marc@acme.com", cn: "Jean;EMAIL=x-marc@acme.com"}, true},
		"more than its address as EMAIL":       {echo{organizer: "jean-marc@acme.com", cn: "Jean;EMAIL=jean-marc@acme.com.example"}, true},
		"a second name":                        {echo{organizer: "jean-marc@acme.com", cn: "jean-marc@acme.com;CN=marc@acme.com"}, true},
		"a name before its address":            {echo{organizer: "jean-marc@acme.com", cn: "marc@acme.com jean-marc@acme.com"}, true},
		"the alias as the organizer's name":    {echo{alias: "x-marc@acme.com", organizer: "jean-marc@acme.com", cn: "x-marc@acme.com"}, true},
		"the account as organizer and name":    {echo{organizer: "marc@acme.com", cn: "marc@acme.com"}, true},
		"the title":                            {echo{title: "Lunch with Marc@Acme.com"}, true},
		"the location":                         {echo{location: "marc@acme.com"}, true},
		"the comment":                          {echo{comment: "Write to eve@proton.local"}, true},
		"the title, beside such an organizer":  {echo{organizer: "jean-marc@acme.com", title: "marc@acme.com"}, true},
		"the organizer's address in the title": {echo{organizer: "jean-marc@acme.com", title: "Call jean-marc@acme.com"}, true},
		"the alias in the comment":             {echo{alias: "lists.marc@acme.com", comment: "lists.marc@acme.com has accepted"}, true},
		"the UID in the location":              {echo{uid: "1-marc@acme.com", location: "1-marc@acme.com"}, true},
	} {
		if got := tc.e.leaks(t); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}

	// The account's address in disguise, as the organizer or the alias.
	for _, email := range []string{
		"marc@acme.com.", ".marc@acme.com", "(x)marc@acme.com", "marc@acme.com(x)", "'marc@acme.com", "\u200bmarc@acme.com", "\x01marc@acme.com",
		"marc@acme.com\u200b", "émarc@acme.com", "x!marc@acme.com", "x@marc@acme.com", "marc@acme.com_",
	} {
		in := store.AnswerIntent{From: email, To: email, UID: "uid"}
		for name, m := range map[string]mail.Message{
			"organizer": {ICS: []byte("ORGANIZER:mailto:" + email + "\r\n")}, "guest": {ICS: []byte("ATTENDEE:mailto:" + email + "\r\n")},
			"text": {Body: email + " has accepted: Lunch"},
		} {
			if !leaksAccount(in, m, []gpa.Address{{Email: "marc@acme.com"}}) {
				t.Errorf("%q as the %s: not seen", email, name)
			}
		}
	}

	// Glued to anything, or behind any escape.
	for _, text := range []string{
		"xmarc@acme.com", "jean-marc@acme.com", "<marc@acme.com>", "marc@acme.com.Thanks", "marc@acme.community", "émarc@acme.comé",
		`Room 2\nmarc@acme.com`, `C:\\marc@acme.com`, `a\,marc@acme.com\;x`, `\u003cmarc@acme.com`, `&lt;marc@acme.com&gt;`, "^nmarc@acme.com",
		"?user=marc%40acme.com", "?to=mailto%3Amarc@acme.com", "?to=mailto%3amarc%40acme%2ecom", "?user=%4D%61rc@acme.com",
		"?next=%3Fto%3Dmailto%253Amarc%2540acme.com", `?next=a%5Cnmarc%40acme.com`, "marc@acme.com%2Eexample",
		"%1eve%40proton.local",                 // not the escape %1e
		"marc" + encoded("@", 30) + "acme.com", // too deep to tell
	} {
		for field, e := range map[string]echo{"title": {title: text}, "location": {location: text}} {
			if !e.leaks(t) {
				t.Errorf("%q in the %s: not seen", text, field)
			}
		}
	}

	// Wherever the lines are folded.
	for n := range 80 {
		pad := strings.Repeat("a ", n/2) + strings.Repeat(",", n%2)
		if e := (echo{location: strings.ReplaceAll(pad, ",", `\,`) + "marc@acme.com"}); !e.leaks(t) {
			t.Errorf("after %d characters: not seen", n)
		}
		if e := (echo{organizer: "jean-marc@acme.com", cn: `"` + pad + `"`, uid: strings.Repeat("1", n) + "marc@acme.com"}); e.leaks(t) {
			t.Errorf("an organizer and a UID after %d characters: refused", n)
		}
	}

	// Each part of the email alone, and lines that say more than the echoes.
	in := store.AnswerIntent{From: "guest@alias.example.org", To: "boss@example.org", UID: "uid"}
	ics := func(line string) mail.Message { return mail.Message{ICS: []byte(line + "\r\n")} }
	for name, tc := range map[string]struct {
		m    mail.Message
		want bool
	}{
		"subject":                {mail.Message{Subject: "Accepted: marc@acme.com"}, true},
		"text":                   {mail.Message{Body: "guest@alias.example.org has accepted: marc@acme.com"}, true},
		"across two lines":       {ics("LOCATION:marc\r\nSUMMARY:@acme.com"), false},
		"guest":                  {ics("ATTENDEE:mailto:guest@alias.example.org"), false},
		"guest's name":           {ics("ATTENDEE;CN=marc@acme.com:mailto:guest@alias.example.org"), true},
		"the account as guest":   {ics("ATTENDEE:mailto:marc@acme.com"), true},
		"a parameter of the UID": {ics("UID;X=marc@acme.com:uid"), true},
		"sent by the account":    {ics(`ORGANIZER;SENT-BY="mailto:marc@acme.com":mailto:boss@example.org`), true},
	} {
		if got := leaksAccount(in, tc.m, []gpa.Address{{Email: "marc@acme.com"}}); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	// The alias's line may name it too; pcb's own replies do not.
	in = store.AnswerIntent{From: "x-marc@acme.com", To: "jean-marc@acme.com", UID: "1-marc@acme.com"}
	for line, want := range map[string]bool{
		"ATTENDEE;CN=x-marc@acme.com;PARTSTAT=ACCEPTED:mailto:x-marc@acme.com":     false,
		`ATTENDEE;CN="X-Marc@acme.com":mailto:x-marc@acme.com`:                     false,
		"ATTENDEE;EMAIL=x-marc@acme.com;CN=x-marc@acme.com:mailto:x-marc@acme.com": false,
		"ATTENDEE;EMAIL=jean-marc@acme.com:mailto:x-marc@acme.com":                 true,
		"ATTENDEE;CN=jean-marc@acme.com:mailto:x-marc@acme.com":                    true, // the organizer's
		"ATTENDEE;CN=x-marc@acme.com:mailto:other@example.org":                     true, // another guest's line
		"ATTENDEE;X=x-marc@acme.com:mailto:x-marc@acme.com":                        true,
		"UID;CN=1-marc@acme.com:1-marc@acme.com":                                   true,
	} {
		if got := leaksAccount(in, ics(line), []gpa.Address{{Email: "marc@acme.com"}}); got != want {
			t.Errorf("%s: %v, want %v", line, got, want)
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
