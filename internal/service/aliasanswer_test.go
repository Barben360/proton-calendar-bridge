package service_test

// Answering an invitation received on an alias (design 2026-12-16 §6): what
// leaves, to whom and what it holds; what Proton then holds of the event; and
// what is refused before anything leaves.

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// answeringRig is an aliasRig with the answers switch on too. Its worker of
// the unfinished answers is at rest.
func answeringRig(t *testing.T, setup func(a *aliasRig)) *aliasRig {
	t.Helper()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		a.setAnswers(t, true)
		setup(a)
	})
	a.untilIdle(t, 0)
	a.mu.Lock()
	a.writes = nil // the event's own
	a.mu.Unlock()
	return a
}

func (a *aliasRig) setAnswers(t *testing.T, on bool) {
	t.Helper()
	if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Answers = on; return nil }); err != nil {
		t.Fatal(err)
	}
}

func (a *aliasRig) aliasRef() service.EventRef {
	return service.EventRef{CalendarID: a.cal, UID: a.uid}
}

func (a *aliasRig) agentAnswers(t *testing.T, answer service.InvitationAnswer, comment string) (service.RespondResult, error) {
	t.Helper()
	return a.svc.RespondInvitation(t.Context(), a.aliasRef(), answer, "", comment)
}

// rowID is the ID of the event's row for the date rid, nil for the series or
// a single event.
func (a *aliasRig) rowID(t *testing.T, rid *time.Time) string {
	t.Helper()
	for _, r := range a.proton(t, a.uid) {
		if rid == nil && r.RecurrenceID == nil || rid != nil && r.RecurrenceID != nil && *r.RecurrenceID == rid.Unix() {
			return r.ID
		}
	}
	t.Fatalf("no row for the date %v", rid)
	return ""
}

// statusIs: Proton holds status for the alias on the event's main row.
func (a *aliasRig) statusIs(t *testing.T, status int) {
	t.Helper()
	if got := a.status(t, a.rowID(t, nil)); got != status {
		t.Errorf("status at Proton %d, want %d", got, status)
	}
}

// editRecord changes the event's record while pcb is stopped.
func (a *aliasRig) editRecord(t *testing.T, fn func(log *store.AliasLog)) {
	t.Helper()
	if err := a.aliases().Update(t.Context(), func(log *store.AliasLog) error { fn(log); return nil }); err != nil {
		t.Fatal(err)
	}
}

// wantReply: exactly n emails left, each from the mailbox to the reverse
// alias, naming the alias alone and nowhere the account. It returns the last.
func (a *aliasRig) wantReply(t *testing.T, n int) protontest.SentMail {
	t.Helper()
	sent := a.f.SentMail()
	if len(sent) != n {
		t.Fatalf("%d emails, want %d: %+v", len(sent), n, sent)
	}
	for _, m := range sent {
		if m.From != answerMe || !slices.Equal(m.To, []string{aliasReverse}) {
			t.Errorf("sent from %q to %q, want from the mailbox to the reverse alias", m.From, m.To)
		}
		if m.FromName != "" {
			t.Errorf("the sender is named %q, want no name", m.FromName)
		}
		if n := strings.Count(m.ICS, "ATTENDEE"); n != 1 {
			t.Errorf("%d guests in the reply, want the alias alone:\n%s", n, m.ICS)
		}
		contains(t, "the reply", []byte(m.ICS), "METHOD:REPLY\r\n", ":mailto:"+aliasAddr+"\r\n", "ORGANIZER;CN=Organizer:mailto:"+aliasOrganizer+"\r\n", "UID:"+a.uid+"\r\n")
		for what, text := range map[string]string{"calendar file": m.ICS, "text": m.Body, "subject": m.Subject} {
			if strings.Contains(strings.ToLower(text), answerMe) {
				t.Errorf("the reply's %s shows the account's address:\n%s", what, text)
			}
		}
		if strings.Contains(m.ICS, "X-PM-") {
			t.Errorf("the reply tells the account is Proton's:\n%s", m.ICS)
		}
	}
	return sent[n-1]
}

func wantRefusalCode(t *testing.T, err error, code string) {
	t.Helper()
	if wr, ok := errors.AsType[*service.WriteRefusal](err); !ok || wr.Code != code {
		t.Fatalf("error %v, want the refusal %s", err, code)
	}
}

// wantUntouched: nothing left, no draft was made and nothing was recorded.
func (a *aliasRig) wantUntouched(t *testing.T) {
	t.Helper()
	if n := len(a.f.SentMail()); n != 0 {
		t.Errorf("%d emails left, want none", n)
	}
	if n := a.f.Calls(http.MethodPost, "/mail/v4/messages"); n != 0 {
		t.Errorf("%d calls that write an email, want none", n)
	}
	if o := a.order(); len(o) != 0 {
		t.Errorf("writes %v, want none", o)
	}
}

func TestAliasAnswerFromCalendarApp(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	before := a.object(t, aliasUID)
	wantAnswer(t, a.putDAV(t, a.accepted(t), "If-Match", before.ETag), http.StatusNoContent, "")

	m := a.wantReply(t, 1)
	contains(t, "the reply", []byte(m.ICS), "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+aliasAddr+"\r\n", "SUMMARY:Kickoff\r\n", "DTSTART:"+icsTime(aliasDay)+"\r\n")
	if m.Subject != "Accepted: Kickoff" || !strings.HasPrefix(m.Body, aliasAddr+" has accepted: Kickoff") {
		t.Errorf("subject %q, text %q; want the alias's answer", m.Subject, m.Body)
	}
	a.statusIs(t, events.StatusAccepted)
	a.wantNothingRecorded(t) // by PUT …/attendees, which Proton refuses on these events
	if o := a.order(); !slices.Equal(o, []string{"send", "sync"}) {
		t.Errorf("writes %v, want the email then the rows, in one call", o)
	}
	a.wantServed(t, "SUMMARY:Kickoff", "ORGANIZER;CN=Organizer:mailto:"+aliasOrganizer)
	contains(t, "the next GET", a.get(t), a.line("ACCEPTED"), "PARTSTAT=ACCEPTED:mailto:"+aliasOrganizer)
	a.wantLog(t, "", store.ActivityAliasAdded, store.ActivityReplySent)
	if at := a.event(t, aliasUID).AnsweredAt; !at.Equal(a.clk.Now()) {
		t.Errorf("answered at %v in the record, want %v", at, a.clk.Now())
	}

	// The same answer again sends nothing.
	wantAnswer(t, a.putDAV(t, a.get(t)), http.StatusNoContent, "")
	if o := a.order(); len(o) != 2 {
		t.Errorf("writes %v after the same answer again, want no more", o)
	}
}

// A client that asks for no email gets none; the answer is recorded.
func TestAliasAnswerWithoutReply(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	body := edit(t, a.get(t), a.line("NEEDS-ACTION"), "SCHEDULE-AGENT=CLIENT;"+a.line("DECLINED"))
	wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 0 {
		t.Errorf("%d emails left, want none", n)
	}
	a.statusIs(t, events.StatusDeclined)
	a.wantNothingRecorded(t)
	if a.event(t, aliasUID).AnsweredAt.IsZero() {
		t.Error("the record does not say it was answered")
	}
}

func TestAliasAnswerFromAgent(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	p, err := a.svc.PreviewRespond(t.Context(), a.aliasRef(), service.AnswerTentative)
	if err != nil || p.From != aliasAddr || p.Organizer != aliasOrganizer {
		t.Fatalf("preview %+v, %v; want the alias and the organizer", p, err)
	}
	a.wantUntouched(t)
	res, err := a.agentAnswers(t, service.AnswerTentative, "Maybe late")
	if err != nil || res != (service.RespondResult{Reply: "sent", Answer: "tentative"}) {
		t.Fatalf("respond = %+v, %v; want sent and tentative", res, err)
	}
	m := a.wantReply(t, 1)
	contains(t, "the reply", []byte(m.ICS), "ATTENDEE;PARTSTAT=TENTATIVE:mailto:"+aliasAddr+"\r\n", "COMMENT:Maybe late\r\n")
	contains(t, "the reply's text", []byte(m.Body), aliasAddr+" has tentatively accepted: Kickoff", "Maybe late")
	a.statusIs(t, events.StatusTentative)
	a.wantNothingRecorded(t)
	if o := a.order(); !slices.Equal(o, []string{"send", "sync"}) { // the alarms are the calendar's defaults already
		t.Errorf("writes %v, want the email then the rows", o)
	}
	a.wantLog(t, "", store.ActivityAliasAdded, store.ActivityReplySent)
}

func TestAliasAnswerNeverWritesOrganizer(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	for i, answer := range []mail.Answer{service.AnswerAccepted, service.AnswerTentative, service.AnswerDeclined} {
		if _, err := a.agentAnswers(t, answer, ""); err != nil {
			t.Fatalf("%s: %v", answer, err)
		}
		a.wantReply(t, i+1)
		a.statusIs(t, answer.Status())
	}
	for _, m := range a.f.SentMail() {
		if slices.Contains(m.To, aliasOrganizer) {
			t.Errorf("an email left to the organizer's address: %+v", m)
		}
	}
}

// The email leaves from the address the invitation arrived at, not from the
// account's first one.
func TestAliasAnswerFromItsMailbox(t *testing.T) {
	t.Parallel()
	const second = "second@proton.local"
	a := answeringRig(t, func(a *aliasRig) {
		a.f.AddAddress(a.f.Username, second)
		a.f.SetAddressOrder(a.f.Username, second)
		a.mail(invite{title: "Kickoff"})
		a.f.SetAddressOrder(a.f.Username, answerMe)
	})
	if _, err := a.agentAnswers(t, service.AnswerAccepted, ""); err != nil {
		t.Fatal(err)
	}
	if sent := a.f.SentMail(); len(sent) != 1 || sent[0].From != second || !slices.Equal(sent[0].To, []string{aliasReverse}) {
		t.Errorf("sent %+v, want one email from %s to the reverse alias", sent, second)
	}
}

// A reverse alias Proton hosts is not an organizer at Proton: the reply does
// not say it comes from a Proton account.
func TestAliasAnswerToAReverseAliasAtProton(t *testing.T) {
	t.Parallel()
	const reverse = "reverse@proton.local"
	a := answeringRig(t, func(a *aliasRig) {
		a.f.AddUser("reverse", "reverse-password") //gitleaks:allow a fake account's throwaway password
		a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: reverse, Sender: aliasOrganizer, ICS: a.ics(invite{title: "Kickoff"})})
	})
	wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
	sent := a.f.SentMail()
	if len(sent) != 1 || !slices.Equal(sent[0].To, []string{reverse}) {
		t.Fatalf("sent %+v, want one email to %s", sent, reverse)
	}
	contains(t, "the reply", []byte(sent[0].ICS), "METHOD:REPLY\r\n", ":mailto:"+aliasAddr+"\r\n")
	lacks(t, "the reply", []byte(sent[0].ICS), "X-PM-")
}

// One of the account's addresses anywhere in what would leave: nothing does.
func TestAliasAnswerLeakRefused(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a long way ", 5)
	for name, i := range map[string]invite{
		"title":    {title: "Lunch with PCBfake@proton.local"},
		"location": {title: "Lunch", extra: []string{"LOCATION:" + long + answerMe + " " + long}}, // folded when written
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := answeringRig(t, func(a *aliasRig) { a.mail(i) })
			wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusBadGateway, "reply-not-sent")
			a.wantUntouched(t)
			a.statusIs(t, events.StatusNeedsAction)
			a.wantLog(t, "", store.ActivityAliasAdded, store.ActivityReplyNotSent)
			if got := a.lastDetail(t); !strings.Contains(got, "one of your own addresses") {
				t.Errorf("the activity says %q, want why", got)
			}
			if !a.event(t, aliasUID).AnsweredAt.IsZero() {
				t.Error("the record says it was answered")
			}
		})
	}
	t.Run("comment", func(t *testing.T) {
		t.Parallel()
		a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Lunch"}) })
		_, err := a.agentAnswers(t, service.AnswerAccepted, "Write to "+answerMe)
		wantRefusalCode(t, err, service.RefuseReplyNotSent)
		if ee, ok := errors.AsType[*exitcode.Error](err); !ok || !strings.Contains(ee.Hint, "do not answer again: the reply would have shown one of your own addresses") {
			t.Errorf("hint of %v, want why, and not to try again", err)
		}
		if wr, _ := errors.AsType[*service.WriteRefusal](err); !wr.Final {
			t.Error("the refusal does not say that it is final")
		}
		a.wantUntouched(t)
		a.statusIs(t, events.StatusNeedsAction)
	})
	t.Run("another cause is not final", func(t *testing.T) {
		t.Parallel()
		a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Lunch"}) })
		a.hook(func(req *http.Request, _ func() (*http.Response, error)) (*http.Response, error) {
			return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
		}, nil)
		_, err := a.agentAnswers(t, service.AnswerAccepted, "")
		wantRefusalCode(t, err, service.RefuseReplyNotSent)
		if wr, _ := errors.AsType[*service.WriteRefusal](err); wr.Final {
			t.Error("the refusal says that it is final, though Proton may take the next answer")
		}
	})
	// What the person logs in with may be no address Proton sends from.
	t.Run("login", func(t *testing.T) {
		t.Parallel()
		const login = "person@mail.example.net"
		a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Lunch"}) })
		if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Address = login; return nil }); err != nil {
			t.Fatal(err)
		}
		_, err := a.agentAnswers(t, service.AnswerAccepted, "Write to "+login)
		wantRefusalCode(t, err, service.RefuseReplyNotSent)
		a.wantUntouched(t)
	})
}

// An organizer whose address ends with the account's is another person: the
// reply, which names them, leaves.
func TestAliasAnswerToANamesake(t *testing.T) {
	t.Parallel()
	const namesake = "jean-" + answerMe
	a := answeringRig(t, func(a *aliasRig) {
		a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: aliasReverse, Sender: namesake,
			ICS: strings.ReplaceAll(a.ics(invite{title: "Kickoff"}), aliasOrganizer, namesake)})
	})
	wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
	sent := a.f.SentMail()
	if len(sent) != 1 || !slices.Equal(sent[0].To, []string{aliasReverse}) {
		t.Fatalf("sent %+v, want one email to the reverse alias", sent)
	}
	contains(t, "the reply", []byte(sent[0].ICS), "ORGANIZER;CN=Organizer:mailto:"+namesake+"\r\n", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+aliasAddr+"\r\n")
	a.statusIs(t, events.StatusAccepted)
}

// The email is sealed for the reverse alias, which has no key, not for the
// organizer, who has one: the alias service could not read it.
func TestAliasAnswerSealedForTheReverseAlias(t *testing.T) {
	t.Parallel()
	key, err := crypto.GenerateKey("Organizer", aliasOrganizer, "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted %v", restarted), func(t *testing.T) {
			t.Parallel()
			a := answeringRig(t, func(a *aliasRig) {
				a.f.SetRecipientKey(aliasOrganizer, key)
				a.mail(invite{title: "Kickoff"})
			})
			if restarted {
				a.killedAt(t, false, isUpload)
				a.restart(t)
				if d := a.idle(t); d != 0 {
					t.Errorf("waits %v, want nothing left", d)
				}
			} else {
				wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
			}
			m := a.wantReply(t, 1)
			if want := map[string]int{aliasReverse: int(gpa.ClearScheme)}; !maps.Equal(m.Schemes, want) {
				t.Errorf("schemes %v, want %v", m.Schemes, want)
			}
		})
	}
}

// The organizer's email asked for no reply address, as Outlook's: SimpleLogin
// adds none, and the reverse alias is the sender it put in the organizer's
// place.
func TestAliasAnswerWithoutReplyTo(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) {
		a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, Sender: aliasOrganizer, From: `"Organizer - organizer at example.org" <` + aliasReverse + ">",
			ICS: a.ics(invite{title: "Kickoff"})})
	})
	wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
	a.wantReply(t, 1)
	a.statusIs(t, events.StatusAccepted)
}

// What cannot be answered is refused before anything is written, to a
// calendar app and to an agent, whose preview says so before anyone is asked.
func TestAliasAnswerRefusals(t *testing.T) {
	t.Parallel()
	const (
		off     = "this alias's invitations are no longer kept up to date: turn them on again to answer"
		noReply = "this invitation can only be answered from its email"
	)
	forwarded := func(reverse, sender string, from ...string) func(a *aliasRig) {
		return func(a *aliasRig) {
			a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: reverse, Sender: sender, From: strings.Join(from, ""), ICS: a.ics(invite{title: "Kickoff"})})
		}
	}
	const helper = "assistant@example.org"
	for _, tc := range []struct {
		name         string
		setup        func(a *aliasRig)
		then         func(t *testing.T, a *aliasRig)
		code, reason string
	}{
		{"aliases off", forwarded(aliasReverse, aliasOrganizer), func(t *testing.T, a *aliasRig) { a.setSwitch(t, false) }, "aliases-off", off},
		{"no Reply-To, From is the sender", forwarded("", aliasOrganizer, "Organizer <Organizer@example.org>"), nil, "alias-no-reply", noReply},
		{"no Reply-To, From is the organizer", forwarded("", helper, "Organizer <Organizer@example.org>"), nil, "alias-no-reply", noReply},
		{"no Reply-To, no original sender", forwarded("", "", "forwarder@simplelogin.example.org"), nil, "alias-no-reply", noReply},
		{"Reply-To is two addresses", forwarded("one@example.net, two@example.net", aliasOrganizer, aliasReverse), nil, "alias-no-reply", noReply},
		{"Reply-To is the organizer", forwarded("Organizer@example.org", aliasOrganizer), nil, "alias-no-reply", noReply},
		{"Reply-To is the sender", forwarded(helper, helper), nil, "alias-no-reply", noReply},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := answeringRig(t, tc.setup)
			if tc.then != nil {
				tc.then(t, a)
			}
			wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusForbidden, tc.code)
			_, err := a.agentAnswers(t, service.AnswerAccepted, "")
			respondRefused(t, err, "pcb:"+tc.code, tc.reason)
			_, err = a.svc.PreviewRespond(t.Context(), a.aliasRef(), service.AnswerAccepted)
			respondRefused(t, err, "pcb:"+tc.code, tc.reason)
			a.wantUntouched(t)
			a.statusIs(t, events.StatusNeedsAction)
			a.wantLog(t, "", store.ActivityAliasAdded)
		})
	}
	for name, mailbox := range map[string]func(a *aliasRig) string{
		"no key for the mailbox":     func(a *aliasRig) string { return a.f.AddKeylessAddress(a.f.Username, "keyless@proton.local") },
		"no address for the mailbox": func(*aliasRig) string { return "gone" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := adopted(t, func(a *aliasRig, rec *store.AliasEvent) { rec.MailboxID = mailbox(a) }, aliasGuestLine)
			wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusForbidden, "invitation")
			_, err := a.agentAnswers(t, service.AnswerAccepted, "")
			respondRefused(t, err, service.RefuseInvitation, "pcb cannot send from the invited address: its key is not unlocked")
			a.wantUntouched(t)
			a.statusIs(t, events.StatusNeedsAction)
		})
	}
	t.Run("answers off", func(t *testing.T) { // as a direct invitation
		t.Parallel()
		a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
		body := a.accepted(t)
		a.setAnswers(t, false)
		wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
		if _, err := a.agentAnswers(t, service.AnswerAccepted, ""); exitcode.From(err) != exitcode.Usage {
			t.Errorf("an agent's answer: %v, want a usage error", err)
		}
		a.wantUntouched(t)
		a.statusIs(t, events.StatusNeedsAction)
	})
	t.Run("a row pcb may not write again", func(t *testing.T) {
		t.Parallel()
		a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
		e := a.asStored(t)
		e.Card = strings.Replace(e.Card, a.line("NEEDS-ACTION"), "PARTSTAT=NEEDS-ACTION;RSVP=TRUE;X-PM-TOKEN="+a.token+":mailto:"+aliasAddr, 1)
		a.f.UpdateEvent(a.cal, a.rowID(t, nil), e) // under another session key
		_, err := a.agentAnswers(t, service.AnswerAccepted, "")
		wantRefusalCode(t, err, service.RefuseUntrustedKey)
		a.wantUntouched(t)
		a.wantLog(t, "", store.ActivityAliasAdded)
	})
}

// One date alone is not answered, with its series or without.
func TestAliasAnswerOccurrenceRefused(t *testing.T) {
	t.Parallel()
	day2 := aliasDay.AddDate(0, 0, 1)
	for name, setup := range map[string]func(a *aliasRig){
		"without its series": func(a *aliasRig) { a.mail(invite{title: "A date", rid: day2, start: day2.Add(time.Hour)}) },
		"of its series":      func(a *aliasRig) { a.seriesWithDate() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := answeringRig(t, setup)
			got := string(a.get(t))
			at := strings.LastIndex(got, "BEGIN:VEVENT")
			body := got[:at] + string(edit(t, []byte(got[at:]), a.line("NEEDS-ACTION"), a.line("ACCEPTED")))
			wantAnswer(t, a.putDAV(t, []byte(body)), http.StatusForbidden, "invitation-occurrence")
			if name == "without its series" {
				_, err := a.agentAnswers(t, service.AnswerAccepted, "")
				respondRefused(t, err, service.RefuseInvitationOccurrence, "")
			}
			a.wantUntouched(t)
		})
	}
}

// Answering a series answers its dates too (design §4.3): each one's earlier
// answer is reset, in the same write, and what it holds stays.
func TestAliasAnswerResetsDates(t *testing.T) {
	t.Parallel()
	day2 := aliasDay.AddDate(0, 0, 1)
	a := answeringRig(t, func(a *aliasRig) {
		a.mail(invite{title: "Daily", rule: "FREQ=DAILY;COUNT=4"})
		a.mailAs(invite{title: "Daily later", rid: day2, start: day2.Add(5 * time.Hour)}, "ACCEPTED")
	})
	series, date := a.rowID(t, nil), a.rowID(t, &day2)
	if st := a.status(t, date); st != events.StatusAccepted {
		t.Fatalf("precondition: the date's status is %d, want accepted", st)
	}
	const pink = "#EC3E7C"
	if err := events.PutPersonal(t.Context(), a.pc, a.cal, date, events.NotificationList{{Type: 1, Trigger: "-PT42M"}}, events.Value(pink)); err != nil {
		t.Fatal(err)
	}
	a.pass(t, time.Minute)
	starts := a.starts(t, aliasUID)
	if _, err := a.agentAnswers(t, service.AnswerDeclined, ""); err != nil {
		t.Fatal(err)
	}
	a.wantReply(t, 1)
	if s, d := a.status(t, series), a.status(t, date); s != events.StatusDeclined || d != events.StatusNeedsAction {
		t.Errorf("statuses %d and %d, want the series declined and the date reset", s, d)
	}
	a.wantStarts(t, aliasUID, starts...)
	a.wantServed(t, "SUMMARY:Daily", "SUMMARY:Daily later", "DTSTART:"+icsTime(day2.Add(5*time.Hour)), "RRULE:FREQ=DAILY;COUNT=4")
	if o := a.order(); !slices.Equal(o, []string{"send", "sync", "personal"}) {
		t.Errorf("writes %v, want both rows in one call", o)
	}
	// The date's own alarm and colour stay.
	for _, r := range a.proton(t, a.uid) {
		var own struct {
			Color         string
			Notifications []events.Notification
		}
		if err := json.Unmarshal(r.Raw, &own); err != nil {
			t.Fatal(err)
		}
		if r.ID == date && (own.Color != pink || !slices.Equal(own.Notifications, []events.Notification{{Type: 1, Trigger: "-PT42M"}})) {
			t.Errorf("the date has the colour %q and the alarms %v, want its own", own.Color, own.Notifications)
		}
	}
	// Proton keeps a row's colour when it is sent none: what left tells.
	calls := a.f.SyncCalls()
	for _, e := range calls[len(calls)-1].Body.Events {
		if e.ID == date && string(e.Event.Color) != `"`+pink+`"` {
			t.Errorf("the date was written with the colour %s, want its own", e.Event.Color)
		}
	}
}

// statusFails accepts the event while Proton fails the writes of rows: the
// email left, the status waits.
func (a *aliasRig) statusFails(t *testing.T) {
	t.Helper()
	a.hook(nil, failing(http.StatusServiceUnavailable, a.isSync))
	wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	a.hook(nil, nil)
	a.wantReply(t, 1)
	a.statusIs(t, events.StatusNeedsAction)
}

// The organizer moves the event while the status waits, its SEQUENCE
// unchanged: the event moves at once, and the answer, given to the earlier
// time, is not written on the new one.
func TestAliasAnswerMovedWithoutSequence(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	a.statusFails(t)
	later := aliasDay.Add(2 * time.Hour)
	a.mail(invite{title: "Kickoff", start: later})
	a.pass(t, time.Minute)
	a.wantStarts(t, aliasUID, icsTime(later))
	if d := a.after(t, 0); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	a.statusIs(t, events.StatusNeedsAction)
	a.wantReply(t, 1)
	a.wantLog(t, "", store.ActivityAliasAdded, store.ActivityReplySent, store.ActivityStatusPending, store.ActivityAliasUpdated, store.ActivityAnswerDropped)
	if got := a.lastDetail(t); got != "the organizer changed the event; the reply had left" {
		t.Errorf("dropped as %q", got)
	}
	if !a.event(t, aliasUID).AnsweredAt.IsZero() {
		t.Error("the record says the new time was answered")
	}
}

// What the organizer changes meanwhile without moving the event stays: the
// status is written on the rows as they are then.
func TestAliasAnswerKeepsAChangeMadeMeanwhile(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	a.statusFails(t)
	a.mail(invite{title: "Kickoff in room 2"})
	a.pass(t, time.Minute)
	if d := a.after(t, 0); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	a.statusIs(t, events.StatusAccepted)
	a.wantServed(t, "SUMMARY:Kickoff in room 2")
	a.wantReply(t, 1)
}

// An answer begun finishes on its route whatever happens to the aliases
// switch and to the record between two of its steps.
func TestAliasAnswerFinishesAfterSwitchOff(t *testing.T) {
	t.Parallel()
	off := func(t *testing.T, a *aliasRig) { a.setSwitch(t, false) }
	gone := func(t *testing.T, a *aliasRig) {
		a.editRecord(t, func(log *store.AliasLog) { log.Events = nil })
	}
	for _, tc := range []struct {
		name string
		at   func(*http.Request) bool
		then func(t *testing.T, a *aliasRig)
	}{
		{"off before the email", isUpload, off},
		{"off before the status", isRecord, off},
		{"no record before the email", isUpload, gone},
		{"no record before the status", isRecord, gone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
			a.killedAt(t, false, tc.at)
			tc.then(t, a)
			a.restart(t)
			if d := a.idle(t); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			a.wantReply(t, 1)
			a.statusIs(t, events.StatusAccepted)
			a.wantNothingRecorded(t)
			a.wantLog(t, "", store.ActivityAliasAdded, store.ActivityReplySent, store.ActivityStatusRecorded)
		})
	}
}

// aliasGuestLine is the alias on an event the person had already.
var aliasGuestLine = "ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE;X-PM-TOKEN=" + aliasGuest(aliasUID).token + ":mailto:" + aliasAddr

// adopted has an event the person had before its record, which change (nil:
// nothing) may change: guest is its ATTENDEE line beside the organizer's. The
// row is the fake's own, which it does not take back as it is.
func adopted(t *testing.T, change func(a *aliasRig, rec *store.AliasEvent), guest string) *aliasRig {
	t.Helper()
	return answeringRig(t, func(a *aliasRig) {
		start := aliasDay.Unix()
		a.f.AddEvent(a.cal, protontest.Event{UID: aliasUID, Start: start, End: start + 3600, Card: card(aliasUID, "Kickoff", start, "SEQUENCE:1",
			"ORGANIZER;CN=Organizer:mailto:"+aliasOrganizer, "ATTENDEE;PARTSTAT=ACCEPTED;X-PM-TOKEN=tokboss:mailto:"+aliasOrganizer, guest)})
		rec := store.AliasEvent{UID: aliasUID, CalendarID: a.cal, Alias: aliasAddr, ReverseAlias: aliasReverse,
			MailboxID: a.mailboxID(t), Organizer: aliasOrganizer, Sender: aliasOrganizer, Series: &store.AliasVersion{Sequence: 1, Stamp: t0}}
		if change != nil {
			change(a, &rec)
		}
		a.editRecord(t, func(log *store.AliasLog) { log.Events = []store.AliasEvent{rec} })
	})
}

// mailboxID is the ID of the account's address.
func (a *aliasRig) mailboxID(t *testing.T) string {
	t.Helper()
	_, addrs, err := keys.Fetch(t.Context(), api.New(a.f.Login(t, a.f.Username), api.Options{BaseURL: a.f.URL}))
	if err != nil {
		t.Fatal(err)
	}
	return addrs[0].ID
}

// The reply is to the version of the event the organizer sent last, which the
// record keeps, whatever number the row has while its times are the same.
func TestAliasAnswerToTheRecordsSequence(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		record int
		at     func(*http.Request) bool
	}{
		"at once":                 {7, nil},
		"after a restart":         {7, isUpload},
		"a higher row":            {2, nil},
		"a higher row, a restart": {2, isUpload},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff", seq: 5}) })
			a.stop(t)
			a.editRecord(t, func(log *store.AliasLog) { log.Events[0].Series.Sequence = tc.record })
			a.restart(t)
			a.untilIdle(t, 0)
			if tc.at == nil {
				wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
			} else {
				a.killedAt(t, false, tc.at)
				a.restart(t)
				if d := a.idle(t); d != 0 {
					t.Errorf("waits %v, want nothing left", d)
				}
			}
			m := a.wantReply(t, 1)
			contains(t, "the reply", []byte(m.ICS), fmt.Sprintf("SEQUENCE:%d\r\n", tc.record))
			a.statusIs(t, events.StatusAccepted)
			a.wantServed(t, "SEQUENCE:5")
		})
	}
}

// An update's rows are at Proton and pcb could not confirm them: its record
// is still the earlier version's. An answer to the new time carries the new
// number, or the organizer would take it for one to the earlier time.
func TestAliasAnswerToAnUnconfirmedUpdate(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff", seq: 1}) })
	later := aliasDay.Add(2 * time.Hour)
	a.lostWrite()
	a.mail(invite{title: "Kickoff", start: later, seq: 2})
	a.pass(t, 10*time.Minute) // past the email's DTSTAMP: the answer comes after it
	a.wantStarts(t, aliasUID, icsTime(later))
	a.tr.set(a.roundTrip)
	a.pass(t, 10*time.Second) // the calendar is read, the email not yet again
	a.wantServed(t, "DTSTART:"+icsTime(later), "SEQUENCE:2")
	if ev := a.event(t, aliasUID); ev.Series == nil || ev.Series.Sequence != 1 || len(a.aliasLog(t).Retries) != 1 {
		t.Fatalf("precondition: the record is at %+v, want the earlier version, and the email to try again", ev.Series)
	}
	wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
	m := a.wantReply(t, 1)
	contains(t, "the reply", []byte(m.ICS), "DTSTART:"+icsTime(later)+"\r\n", "SEQUENCE:2\r\n")
	a.statusIs(t, events.StatusAccepted)

	// The email's next try confirms the update and keeps the answer.
	a.pass(t, time.Minute)
	if ev := a.event(t, aliasUID); ev.Series.Sequence != 2 || len(a.aliasLog(t).Retries) != 0 {
		t.Errorf("the record is at %+v, want the update confirmed", ev.Series)
	}
	a.statusIs(t, events.StatusAccepted)
	a.wantReply(t, 1)
}

// earlierAnswer leaves an answer from the address from unfinished, as a pcb
// that knew no alias recorded it: sent straight to the organizer.
func (a *aliasRig) earlierAnswer(t *testing.T, from string) {
	t.Helper()
	in := store.AnswerIntent{ID: "earlier", CalendarID: a.cal, EventID: a.rowID(t, nil), UID: aliasUID, Answer: "accepted", Sequence: 1,
		From: from, To: aliasOrganizer, Title: "Kickoff", Step: store.StepPrepared, Created: a.clk.Now(), NextTry: a.clk.Now()}
	if err := a.answers().Update(t.Context(), func(log *store.AnswerLog) error { log.Intents = append(log.Intents, in); return nil }); err != nil {
		t.Fatal(err)
	}
}

// An answer as the alias never goes straight to the organizer, whom it would
// show the mailbox: not one begun before pcb knew the alias, and not even
// when the alias is now an address the account could send from.
func TestAliasAnswerNeverDirect(t *testing.T) {
	t.Parallel()
	const route = "the event came through an alias, and the reply was not going back through it"
	ownAlias := func(a *aliasRig, _ *store.AliasEvent) { a.f.AddAddress(a.f.Username, aliasAddr) }
	t.Run("a new answer", func(t *testing.T) {
		t.Parallel()
		a := adopted(t, ownAlias, aliasGuestLine)
		_, err := a.agentAnswers(t, service.AnswerAccepted, "")
		wantRefusalCode(t, err, service.RefuseReplyNotSent) // its address is the account's: not shown either
		wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusBadGateway, "reply-not-sent")
		a.wantUntouched(t)
	})
	for name, tc := range map[string]struct {
		change  func(*aliasRig, *store.AliasEvent)
		kind    store.ActivityKind
		because string
	}{
		"an earlier pcb's answer":                 {nil, store.ActivityAnswerDropped, "pcb cannot send from the invited address: its key is not unlocked; no reply was sent"},
		"an earlier pcb's, from a usable address": {ownAlias, store.ActivityReplyNotSent, route},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := adopted(t, tc.change, aliasGuestLine)
			a.earlierAnswer(t, aliasAddr)
			if d := a.after(t, 0); d != 0 {
				t.Errorf("waits %v, want nothing left", d)
			}
			a.wantUntouched(t)
			a.wantLog(t, "", tc.kind)
			if got := a.lastDetail(t); got != tc.because {
				t.Errorf("the activity says %q, want %q", got, tc.because)
			}
		})
	}
}

// wantDirect: one email left, from the account's own address straight to the
// organizer, naming that address alone, and Proton holds its answer, recorded
// as a direct invitation's.
func (a *aliasRig) wantDirect(t *testing.T) {
	t.Helper()
	sent := a.f.SentMail()
	if len(sent) != 1 || sent[0].From != answerMe || !slices.Equal(sent[0].To, []string{aliasOrganizer}) {
		t.Fatalf("sent %+v, want one email from the account's address to the organizer", sent)
	}
	contains(t, "the reply", []byte(sent[0].ICS), "ATTENDEE;PARTSTAT=ACCEPTED:mailto:"+answerMe+"\r\n")
	for what, text := range map[string]string{"calendar file": sent[0].ICS, "text": sent[0].Body, "subject": sent[0].Subject} {
		if strings.Contains(text, aliasAddr) {
			t.Errorf("the reply's %s names the alias:\n%s", what, text)
		}
	}
	if o := a.order(); !slices.Equal(o, []string{"send", "attendees"}) {
		t.Errorf("writes %v, want the email then the attendee's status", o)
	}
	contains(t, "the next GET", a.get(t), "PARTSTAT=ACCEPTED:mailto:"+answerMe)
}

// The alias was invited, then the account's own address on the same event,
// which Proton added itself once the person had deleted pcb's: that
// invitation is answered as any direct one, whatever the record and the
// switch say.
func TestAliasDirectInvitationIsAnswered(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		for _, deleted := range []bool{true, false} {
			for _, agent := range []bool{true, false} {
				t.Run(fmt.Sprintf("switch %v, record deleted %v, by an agent %v", on, deleted, agent), func(t *testing.T) {
					t.Parallel()
					a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
					a.f.DeleteEvent(a.cal, a.rowID(t, nil))
					if deleted { // the organizer's next email shows it
						a.mail(invite{title: "Kickoff renamed"})
						a.pass(t, 2*time.Minute)
					}
					if got := a.event(t, aliasUID).Deleted; got != deleted {
						t.Fatalf("precondition: the record says deleted %v, want %v", got, deleted)
					}
					start := aliasDay.Unix()
					a.f.AddEvent(a.cal, protontest.Event{UID: aliasUID, Start: start, End: start + 1800, Author: aliasOrganizer, Card: card(aliasUID, "Kickoff", start, "SEQUENCE:1",
						"ORGANIZER;CN=Organizer:mailto:"+aliasOrganizer, meAttendee("NEEDS-ACTION"))})
					a.setSwitch(t, on)
					a.pass(t, 2*time.Minute)
					if agent {
						p, err := a.svc.PreviewRespond(t.Context(), a.aliasRef(), service.AnswerAccepted)
						if err != nil || p.From != answerMe {
							t.Fatalf("preview %+v, %v; want the account's address", p, err)
						}
						if res, err := a.agentAnswers(t, service.AnswerAccepted, ""); err != nil || res.Reply != "sent" {
							t.Fatalf("respond = %+v, %v; want sent", res, err)
						}
					} else {
						wantAnswer(t, a.putDAV(t, partstat(t, a.get(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
					}
					a.wantDirect(t)
				})
			}
		}
	}
}

// The record of an event the person deleted is not kept up to date: an answer
// as the alias to the one Proton added since carries that event's number.
func TestAliasAnswerAfterADeletedRecord(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	e := a.asStored(t)
	a.f.DeleteEvent(a.cal, a.rowID(t, nil))
	a.mail(invite{title: "Kickoff renamed"})
	a.pass(t, 2*time.Minute)
	if !a.event(t, aliasUID).Deleted {
		t.Fatal("precondition: the record does not say that the event was deleted")
	}
	e.Card = strings.NewReplacer("SEQUENCE:0", "SEQUENCE:3", a.line("NEEDS-ACTION"), "X-PM-TOKEN="+a.token+";"+a.line("NEEDS-ACTION")).Replace(e.Card)
	a.f.AddEvent(a.cal, e)
	a.pass(t, 2*time.Minute)
	wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
	contains(t, "the reply", []byte(a.wantReply(t, 1).ICS), "SEQUENCE:3\r\n")
}

// A direct answer left unfinished on an event with a record is finished as a
// direct one, sent once.
func TestAliasDirectAnswerResumed(t *testing.T) {
	t.Parallel()
	t.Run("stopped before the email", func(t *testing.T) {
		t.Parallel()
		a := adopted(t, nil, meAttendee("NEEDS-ACTION"))
		a.guest.line = func(partstat string) string { return "PARTSTAT=" + partstat + ":mailto:" + answerMe }
		a.killedAt(t, false, isUpload)
		a.restart(t)
		if d := a.idle(t); d != 0 {
			t.Errorf("waits %v, want nothing left", d)
		}
		a.wantDirect(t)
	})
	t.Run("an earlier pcb's", func(t *testing.T) {
		t.Parallel()
		a := adopted(t, nil, meAttendee("NEEDS-ACTION"))
		a.earlierAnswer(t, answerMe)
		if d := a.after(t, 0); d != 0 {
			t.Errorf("waits %v, want nothing left", d)
		}
		a.wantDirect(t)
	})
}

// The event names both the alias and the account's own address. Where pcb
// chooses, the account's answers, as Proton handles it, though the alias is
// named first; a client that answers as the alias alone is taken at its word.
func TestAliasAnswerFromEitherAddress(t *testing.T) {
	t.Parallel()
	both := aliasGuestLine + "\r\n" + meAttendee("NEEDS-ACTION")
	t.Run("an agent", func(t *testing.T) {
		t.Parallel()
		a := adopted(t, nil, both)
		if _, err := a.agentAnswers(t, service.AnswerAccepted, ""); err != nil {
			t.Fatal(err)
		}
		a.wantDirect(t)
	})
	t.Run("a client that answers as both", func(t *testing.T) {
		t.Parallel()
		a := adopted(t, nil, both)
		wantAnswer(t, a.putDAV(t, partstat(t, a.accepted(t), "NEEDS-ACTION", "ACCEPTED")), http.StatusNoContent, "")
		a.wantDirect(t)
	})
	t.Run("a client that answers as the alias", func(t *testing.T) {
		t.Parallel()
		a := adopted(t, nil, both)
		body := a.accepted(t)
		a.setSwitch(t, false)
		wantAnswer(t, a.putDAV(t, body), http.StatusForbidden, "aliases-off")
		a.wantUntouched(t)
		a.setSwitch(t, true)
		wantAnswer(t, a.putDAV(t, body), http.StatusNoContent, "")
		a.wantReply(t, 1)
	})
	t.Run("an agent, the account's address without a key", func(t *testing.T) {
		t.Parallel()
		const locked = "keyless@proton.local"
		a := adopted(t, func(a *aliasRig, _ *store.AliasEvent) { a.f.AddKeylessAddress(a.f.Username, locked) },
			aliasGuestLine+"\r\n"+strings.Replace(meAttendee("NEEDS-ACTION"), answerMe, locked, 1))
		p, err := a.svc.PreviewRespond(t.Context(), a.aliasRef(), service.AnswerAccepted)
		if err != nil || p.From != aliasAddr {
			t.Errorf("preview %+v, %v; want the alias", p, err)
		}
	})
}

// An event that invites the alias and has no record is as before: the alias
// is nobody pcb knows there.
func TestAliasAnswerWithoutRecordIsAsBefore(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) {
		start := aliasDay.Unix()
		a.f.AddEvent(a.cal, protontest.Event{UID: aliasUID, Start: start, End: start + 3600, Card: card(aliasUID, "Kickoff", start, "SEQUENCE:1",
			"ORGANIZER;CN=Organizer:mailto:"+aliasOrganizer, aliasGuestLine)})
	})
	wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
	_, err := a.agentAnswers(t, service.AnswerAccepted, "")
	respondRefused(t, err, service.RefuseInvitation, "")
	a.wantUntouched(t)
	a.statusIs(t, events.StatusNeedsAction)
}

// The status is written and the record is not: the next try completes the
// record, and neither sends nor writes the rows again.
func TestAliasAnswerRecordRepaired(t *testing.T) {
	t.Parallel()
	var failing atomic.Bool
	a := answeringRig(t, func(a *aliasRig) {
		a.svc.SetWriteFault(func(stage string) error {
			if stage == "aliases" && failing.Load() {
				return errors.New("disk I/O error")
			}
			return nil
		})
		a.mail(invite{title: "Kickoff"})
	})
	failing.Store(true)
	at := a.clk.Now()
	wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusNoContent, "")
	a.untilIdle(t, 30*time.Second)
	a.statusIs(t, events.StatusAccepted)
	a.wantLog(t, store.StepSent, store.ActivityAliasAdded, store.ActivityReplySent, store.ActivityStatusPending)
	failing.Store(false)
	if d := a.after(t, 30*time.Second); d != 0 {
		t.Errorf("waits %v, want nothing left", d)
	}
	if got := a.event(t, aliasUID).AnsweredAt; !got.Equal(at) {
		t.Errorf("answered at %v in the record, want when the person answered, %v", got, at)
	}
	a.wantReply(t, 1)
	if o := a.order(); !slices.Equal(o, []string{"send", "sync"}) {
		t.Errorf("writes %v, want one email and one write of the rows", o)
	}
}

// An organizer's email whose reading began before an answer was recorded does
// not undo what the answer left in the record.
func TestAliasAnswerDuringAnUpdate(t *testing.T) {
	t.Parallel()
	var (
		armed, writing atomic.Bool
		answer         func() // gives the answer, until its write of the rows
		waits          = make(chan struct{})
		a              *aliasRig
	)
	a = answeringRig(t, func(a *aliasRig) {
		a.svc.SetWriteFault(func(stage string) error {
			if stage == "aliases" && armed.CompareAndSwap(true, false) {
				answer() // the event's record is read next
			}
			return nil
		})
		a.svc.OnWriteWait(func(string) {
			if writing.CompareAndSwap(true, false) {
				close(waits) // the email has read the record, and waits for the calendar
			}
		})
		a.mail(invite{title: "Kickoff"})
	})
	body := a.accepted(t)
	started, answered := make(chan struct{}), make(chan int, 1)
	var once atomic.Bool
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if a.isSync(req) && once.CompareAndSwap(false, true) {
			writing.Store(true)
			close(started)
			<-waits
		}
		return nil, nil
	})
	answer = func() {
		go func() { answered <- a.do(t.Context(), http.MethodPut, a.url(), body).Code }()
		await(t, started, "the answer's write of the rows")
	}
	// Written before the answer, whose time it changes: it does not change the
	// answer (design §5.2).
	later := aliasDay.Add(2 * time.Hour)
	a.mail(invite{title: "Kickoff", start: later, seq: 1})
	armed.Store(true)
	a.pass(t, 10*time.Minute)
	if code := <-answered; code != http.StatusNoContent {
		t.Fatalf("the answer = %d", code)
	}
	a.wantStarts(t, aliasUID, icsTime(later))
	a.statusIs(t, events.StatusAccepted)
	if a.event(t, aliasUID).AnsweredAt.IsZero() {
		t.Error("the record forgot the answer")
	}
}
