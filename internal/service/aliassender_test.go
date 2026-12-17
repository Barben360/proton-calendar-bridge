package service_test

// Who a forwarded email comes from, and what that lets it do (design
// 2026-12-16-alias-invitations §4.2, §4.3): whom pcb believes about an event,
// and where its answers go.

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

const (
	// A booking tool sends the event's first email, not its organizer.
	toolSender  = "booking@tool.example.org"
	toolReverse = "tool-reverse@simplelogin.example.org"
)

// mailFrom delivers ics now, from sender, answered at reverse.
func (a *aliasRig) mailFrom(sender, reverse, ics string) string {
	return a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: reverse, Sender: sender, ICS: ics})
}

// trusts: the record's sender and where the event's answers go.
func (a *aliasRig) trusts(t *testing.T, sender, reverse string) {
	t.Helper()
	if ev := a.event(t, aliasUID); ev.Sender != sender || ev.ReverseAlias != reverse {
		t.Fatalf("the record trusts %s and answers to %s, want %s and %s", ev.Sender, ev.ReverseAlias, sender, reverse)
	}
}

const ignoredSender = ": Ignored: sent by someone else than the organizer"

// Whoever sent an event's first email changes it and gets its answers, until
// the organizer's own address writes: even the very same email, which changes
// nothing in the calendar, puts the organizer in their place.
func TestAliasOrganizerTakesOver(t *testing.T) {
	t.Parallel()
	const second = "second@proton.local"
	a := answeringRig(t, func(a *aliasRig) {
		a.f.AddAddress(a.f.Username, second)
		a.mailFrom(toolSender, toolReverse, a.ics(invite{title: "Kickoff"}))
	})
	a.trusts(t, toolSender, toolReverse)
	moved := a.ics(invite{title: "Moved", start: aliasDay.Add(time.Hour), seq: 1})
	a.mailFrom(toolSender, toolReverse, moved)
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
	a.trusts(t, toolSender, toolReverse)
	writes, shown := a.sendCalls(), []string{"Kickoff: Added from your alias", "Moved: Updated by the organizer"}

	a.f.SetAddressOrder(a.f.Username, second) // the alias's mailbox is now this one
	a.mailFrom("Organizer@Example.org", aliasReverse, moved)
	a.pass(t, 2*time.Minute)
	a.trusts(t, "Organizer@Example.org", aliasReverse)
	a.wantActivity(t, shown...)
	if n := a.sendCalls() - writes; n != 0 {
		t.Errorf("%d writes for an email that changes nothing", n)
	}

	a.mailFrom(toolSender, toolReverse, a.ics(invite{title: "Hijacked", start: aliasDay.Add(5 * time.Hour), seq: 2}))
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
	a.trusts(t, "Organizer@Example.org", aliasReverse)
	a.wantActivity(t, append(shown, "Hijacked"+ignoredSender)...)

	a.mail(invite{title: "Moved again", start: aliasDay.Add(2 * time.Hour), seq: 2})
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(2*time.Hour)))
	if _, err := a.agentAnswers(t, service.AnswerAccepted, ""); err != nil {
		t.Fatal(err)
	}
	if sent := a.f.SentMail(); len(sent) != 1 || sent[0].From != second || !slices.Equal(sent[0].To, []string{aliasReverse}) {
		t.Errorf("sent %+v, want one email from %s to the organizer's reverse alias", sent, second)
	}
}

// noReverse is a Reply-To pcb cannot use: two addresses.
const noReverse = "one@example.net, two@example.net"

// An organizer's email without a usable reply address ends the first sender's
// trust all the same, and the answers no longer go to that sender: they are
// refused until the organizer gives an address. Whether the email changes
// nothing, is applied, is tried again or waits for an earlier one.
func TestAliasOrganizerTakesOverWithoutAReplyAddress(t *testing.T) {
	t.Parallel()
	same := func(a *aliasRig) string { return a.ics(invite{title: "Kickoff"}) }
	moved := func(a *aliasRig) string {
		return a.ics(invite{title: "Moved", start: aliasDay.Add(time.Hour), seq: 1})
	}
	fail := func(a *aliasRig) {
		a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
	}
	for _, tc := range []struct {
		name  string
		then  func(a *aliasRig)
		waits int // the emails to try again after the first pass
		start time.Time
	}{
		{"nothing new", func(a *aliasRig) { a.mailFrom(aliasOrganizer, noReverse, same(a)) }, 0, aliasDay},
		{"applied", func(a *aliasRig) { a.mailFrom(aliasOrganizer, noReverse, moved(a)) }, 0, aliasDay.Add(time.Hour)},
		{"tried again", func(a *aliasRig) { fail(a); a.mailFrom(aliasOrganizer, noReverse, moved(a)) }, 1, aliasDay.Add(time.Hour)},
		{"held back", func(a *aliasRig) {
			fail(a)
			a.mailFrom(toolSender, toolReverse, moved(a))
			a.mailFrom(aliasOrganizer, noReverse, same(a))
		}, 2, aliasDay.Add(time.Hour)},
	} {
		// The first sender's reply address: its own, real one, to which no
		// answer goes as long as it is the sender; or a reverse alias.
		for kind, reverse := range map[string]string{"real address": toolSender, "reverse alias": toolReverse} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				t.Parallel()
				a := answeringRig(t, func(a *aliasRig) { a.mailFrom(toolSender, reverse, same(a)) })
				a.trusts(t, toolSender, reverse)
				if reverse == toolSender {
					_, err := a.agentAnswers(t, service.AnswerAccepted, "")
					respondRefused(t, err, "pcb:alias-no-reply", "")
				}
				tc.then(a)
				a.pass(t, time.Minute)
				if n := len(a.aliasLog(t).Retries); n != tc.waits {
					t.Fatalf("precondition: %d emails wait, want %d", n, tc.waits)
				}
				a.pass(t, time.Minute)
				a.wantStarts(t, aliasUID, icsTime(tc.start))
				a.trusts(t, aliasOrganizer, "")

				_, err := a.agentAnswers(t, service.AnswerAccepted, "")
				respondRefused(t, err, "pcb:alias-no-reply", "")
				wantAnswer(t, a.putDAV(t, a.accepted(t)), http.StatusForbidden, "alias-no-reply")
				if n := len(a.f.SentMail()); n != 0 {
					t.Errorf("%d emails left, want none", n)
				}

				a.mailFrom(aliasOrganizer, aliasReverse, same(a)) // an address at last
				a.pass(t, time.Minute)
				if _, err := a.agentAnswers(t, service.AnswerAccepted, ""); err != nil {
					t.Fatal(err)
				}
				if sent := a.f.SentMail(); len(sent) != 1 || !slices.Equal(sent[0].To, []string{aliasReverse}) {
					t.Errorf("sent %+v, want one email to the organizer's reverse alias", sent)
				}
			})
		}
	}
}

// The reverse alias the organizer gave stays, with the mailbox it belongs to,
// when a later email of theirs has none.
func TestAliasOrganizerKeepsTheirReplyAddress(t *testing.T) {
	t.Parallel()
	const second = "second@proton.local"
	for name, first := range map[string]string{"first sender": aliasOrganizer, "after another": toolSender} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := answeringRig(t, func(a *aliasRig) {
				a.f.AddAddress(a.f.Username, second)
				a.mailFrom(first, aliasReverse, a.ics(invite{title: "Kickoff"}))
			})
			a.mailFrom("Organizer@Example.org", aliasReverse, a.ics(invite{title: "Kickoff"}))
			a.pass(t, time.Minute)
			mailbox := a.event(t, aliasUID).MailboxID
			a.f.SetAddressOrder(a.f.Username, second) // where the next ones arrive
			for seq, title := range []string{"Kickoff", "Moved"} {
				a.mailFrom(aliasOrganizer, noReverse, a.ics(invite{title: title, start: aliasDay.Add(time.Duration(seq) * time.Hour), seq: seq}))
				a.pass(t, time.Minute)
				a.trusts(t, aliasOrganizer, aliasReverse)
				if got := a.event(t, aliasUID).MailboxID; got != mailbox {
					t.Errorf("%s: the mailbox is %q, want %q, the reverse alias's", title, got, mailbox)
				}
			}
			a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
			if _, err := a.agentAnswers(t, service.AnswerAccepted, ""); err != nil {
				t.Fatal(err)
			}
			if sent := a.f.SentMail(); len(sent) != 1 || !slices.Equal(sent[0].To, []string{aliasReverse}) {
				t.Errorf("sent %+v, want one email to the organizer's reverse alias", sent)
			}
		})
	}
}

// An answer the first sender got is not sent again to the organizer who took
// over: the calendar holds it already. Another one is, and then the first too.
func TestAliasAnswerGivenBeforeTheOrganizerWrote(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mailFrom(toolSender, toolReverse, a.ics(invite{title: "Kickoff"})) })
	answer := func(answer service.InvitationAnswer, reply string, to ...string) {
		t.Helper()
		if res, err := a.agentAnswers(t, answer, ""); err != nil || res.Reply != reply {
			t.Fatalf("%s: %+v, %v; want %s", answer, res, err, reply)
		}
		var got []string
		for _, m := range a.f.SentMail() {
			got = append(got, m.To...)
		}
		if !slices.Equal(got, to) {
			t.Fatalf("after %s the emails went to %v, want %v", answer, got, to)
		}
	}
	answer(service.AnswerAccepted, service.ReplySent, toolReverse)
	a.mail(invite{title: "Kickoff"})
	a.pass(t, time.Minute)
	a.trusts(t, aliasOrganizer, aliasReverse)
	answer(service.AnswerAccepted, service.ReplyNone, toolReverse)
	answer(service.AnswerTentative, service.ReplySent, toolReverse, aliasReverse)
	answer(service.AnswerAccepted, service.ReplySent, toolReverse, aliasReverse, aliasReverse)
}

// An email that names another organizer is not the event's organizer's,
// whoever sent it.
func TestAliasOtherOrganizerDoesNotTakeOver(t *testing.T) {
	t.Parallel()
	const other = "other@example.net"
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mailFrom(toolSender, toolReverse, a.ics(invite{title: "Kickoff"})) })
	for _, sender := range []string{other, aliasOrganizer} {
		a.mailFrom(sender, "other-reverse@simplelogin.example.org", strings.ReplaceAll(a.ics(invite{title: "Theirs", seq: 1}), aliasOrganizer, other))
	}
	a.pass(t, 2*time.Minute)
	a.trusts(t, toolSender, toolReverse)
	a.wantActivity(t, "Kickoff: Added from your alias",
		"Theirs: Ignored: it does not match the event in your calendar", "Theirs: Ignored: it does not match the event in your calendar")
}

// The person deleted the event: the organizer takes over its record, and the
// event does not come back.
func TestAliasOrganizerTakesOverADeletedEvent(t *testing.T) {
	t.Parallel()
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mailFrom(toolSender, toolReverse, a.ics(invite{title: "Kickoff"})) })
	a.dropEvent(t)
	for range 2 { // found out with the first email, known with the second
		a.mailFrom(aliasOrganizer, aliasReverse, a.ics(invite{title: "Kickoff", seq: 1}))
		a.pass(t, 2*time.Minute)
		a.wantStarts(t, aliasUID)
		a.trusts(t, aliasOrganizer, aliasReverse)
		if !a.event(t, aliasUID).Deleted {
			t.Error("the record does not say that the person deleted the event")
		}
	}
	a.wantActivity(t, "Kickoff: Added from your alias")
}

// The emails of one event are dealt with in the order they came, whatever
// waits or is tried again: what the first sender sent before the organizer's
// email counts, what it sent after does not.
func TestAliasTakeoverFollowsTheOrderReceived(t *testing.T) {
	t.Parallel()
	tool := func(a *aliasRig, title string, hours, seq int) {
		a.mailFrom(toolSender, toolReverse, a.ics(invite{title: title, start: aliasDay.Add(time.Duration(hours) * time.Hour), seq: seq}))
	}
	t.Run("held back", func(t *testing.T) {
		t.Parallel()
		a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { tool(a, "Kickoff", 0, 0) })
		a.f.FailNext(http.MethodPut, a.syncPath(), http.StatusInternalServerError, 0, 0)
		tool(a, "Moved", 1, 1)
		a.mailFrom(aliasOrganizer, aliasReverse, a.ics(invite{title: "Kickoff"}))
		tool(a, "Hijacked", 5, 2)
		a.pass(t, time.Minute)
		if n := len(a.aliasLog(t).Retries); n != 3 {
			t.Fatalf("precondition: %d emails wait, want the 3", n)
		}
		a.trusts(t, toolSender, toolReverse)
		a.pass(t, time.Minute)
		a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
		a.trusts(t, aliasOrganizer, aliasReverse)
		a.wantActivity(t, "Kickoff: Added from your alias", "Moved: Updated by the organizer", "Hijacked"+ignoredSender)
	})
	t.Run("read late", func(t *testing.T) { // what came after it is applied meanwhile: nothing was known of it
		t.Parallel()
		a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { tool(a, "Kickoff", 0, 0) })
		id := a.mailFrom(aliasOrganizer, aliasReverse, a.ics(invite{title: "Kickoff"}))
		a.hook(nil, failing(http.StatusServiceUnavailable, isRead(id)))
		tool(a, "Moved", 1, 1)
		for _, wait := range []time.Duration{time.Minute, time.Minute, 2 * time.Minute, 10 * time.Minute} {
			a.pass(t, wait)
		}
		a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
		a.trusts(t, toolSender, toolReverse)
		a.hook(nil, nil)
		a.pass(t, time.Hour)
		a.trusts(t, aliasOrganizer, aliasReverse)
		a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
	})
}

// The organizer takes over even when Proton never takes the change of that
// email.
func TestAliasTakeoverOutlivesARefusedChange(t *testing.T) {
	t.Parallel()
	var refuse atomic.Bool
	a := newAliasRig(t, protontest.Options{Write: protontest.WriteOptions{Lab: func(string, bool) protontest.LabAnswer {
		if refuse.Load() {
			return protontest.LabAnswer{Code: 2001}
		}
		return protontest.LabAnswer{}
	}}}, func(a *aliasRig) { a.mailFrom(toolSender, toolReverse, a.ics(invite{title: "Kickoff"})) })
	refuse.Store(true)
	a.mail(invite{title: "Moved", start: aliasDay.Add(time.Hour), seq: 1})
	a.pass(t, 2*time.Minute)
	refuse.Store(false)
	a.trusts(t, aliasOrganizer, aliasReverse)
	a.mailFrom(toolSender, toolReverse, a.ics(invite{title: "Hijacked", start: aliasDay.Add(5 * time.Hour), seq: 2}))
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.wantActivity(t, "Kickoff: Added from your alias", "Moved: Ignored: Proton Calendar refused the change", "Hijacked"+ignoredSender)
}

// The organizer invited two aliases of the person: the email sent to the other
// one says nothing new of the event, and the activity does not show it. It
// does once the event's own alias is no longer among the guests.
func TestAliasCopyForAnotherAliasIsSilent(t *testing.T) {
	t.Parallel()
	const second = "second@alias.example.org"
	both := func(ics string) string {
		return strings.Replace(ics, "BEGIN:VEVENT\r\n", "BEGIN:VEVENT\r\nATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:"+second+"\r\n", 1)
	}
	toSecond := func(a *aliasRig, ics string) {
		a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: second, ReverseAlias: "second-reverse@simplelogin.example.org", Sender: aliasOrganizer, ICS: ics})
	}
	a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) {
		ics := both(a.ics(invite{title: "Kickoff"}))
		a.mailFrom(toolSender, toolReverse, ics)
		toSecond(a, ics)
	})
	moved := both(a.ics(invite{title: "Moved", start: aliasDay.Add(time.Hour), seq: 1}))
	toSecond(a, moved) // first: the event waits for its own alias's
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay))
	a.trusts(t, toolSender, toolReverse)
	a.mailFrom(toolSender, toolReverse, moved)
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
	a.wantActivity(t, "Kickoff: Added from your alias", "Moved: Updated by the organizer")

	const ignored = ": Ignored: it does not match the event in your calendar"
	toSecond(a, strings.ReplaceAll(a.ics(invite{title: "Without you", seq: 2}), aliasAddr, second))
	toSecond(a, strings.ReplaceAll(both(a.ics(invite{title: "Someone else's", seq: 2})), aliasOrganizer, "other@example.net"))
	a.pass(t, 2*time.Minute)
	a.wantStarts(t, aliasUID, icsTime(aliasDay.Add(time.Hour)))
	a.wantActivity(t, "Kickoff: Added from your alias", "Moved: Updated by the organizer", "Without you"+ignored, "Someone else's"+ignored)
}

// Of a header that comes twice, pcb cannot tell which one the forwarding
// service wrote: such an email changes nothing, be it the organizer's by one
// of them.
func TestAliasEmailWithAHeaderTwice(t *testing.T) {
	t.Parallel()
	for _, extra := range []string{
		"X-SimpleLogin-Original-From: guest@example.net", "X-SimpleLogin-Envelope-To: other@alias.example.org",
		"Reply-To: elsewhere@simplelogin.example.org", "From: guest@example.net",
	} {
		t.Run(extra, func(t *testing.T) {
			t.Parallel()
			a := newAliasRig(t, protontest.Options{}, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
			a.f.AddForwarded(a.f.Username, protontest.ForwardedMail{Alias: aliasAddr, ReverseAlias: "other@simplelogin.example.org", Sender: aliasOrganizer, Extra: []string{extra},
				ICS: a.ics(invite{title: "Kickoff", start: aliasDay.Add(time.Hour), seq: 1})})
			a.pass(t, 2*time.Minute)
			a.wantStarts(t, aliasUID, icsTime(aliasDay))
			if got := a.event(t, aliasUID).ReverseAlias; got != aliasReverse {
				t.Errorf("answers now go to %s, want %s still", got, aliasReverse)
			}
			a.wantActivity(t, "Kickoff: Added from your alias", "(no title): Ignored: the email holds no invitation pcb can read")
		})
	}
}
