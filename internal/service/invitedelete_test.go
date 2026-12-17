package service_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

func (a *answerRig) deleteDAV(t *testing.T, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	return a.do(t.Context(), http.MethodDelete, a.url(), nil, hdr...)
}

// wantDeleted: Proton holds no row of the event, and the writes that led
// there are order.
func (a *answerRig) wantDeleted(t *testing.T, order ...string) {
	t.Helper()
	if rows := a.proton(t, a.uid); len(rows) != 0 {
		t.Errorf("Proton still holds %d rows of the event", len(rows))
	}
	if o := a.order(); !slices.Equal(o, order) {
		t.Errorf("writes in order %v, want %v", o, order)
	}
}

func (a *answerRig) wantKept(t *testing.T) {
	t.Helper()
	if len(a.proton(t, a.uid)) == 0 {
		t.Error("the event is gone from Proton, want it kept")
	}
	if slices.Contains(a.order(), "sync") {
		t.Error("a delete was sent")
	}
}

func (a *answerRig) answersOff(t *testing.T) {
	t.Helper()
	if err := store.UpdateState(a.dirs.State, func(s *store.State) error { s.Answers = false; return nil }); err != nil {
		t.Fatal(err)
	}
}

// Deleting an invitation still to come declines it first: one email, from
// the invited address to the organizer, then the event is gone.
func TestDeleteDeclinesAnUpcomingInvitation(t *testing.T) {
	t.Parallel()
	for name, answered := range map[string]string{"unanswered": "NEEDS-ACTION", "accepted": "ACCEPTED", "maybe": "TENTATIVE"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
				e := invitation()
				e.Card = strings.Replace(e.Card, meAttendee("NEEDS-ACTION"), meAttendee(answered), 1)
				f.AddEvent(cal, e)
			})
			wantAnswer(t, a.deleteDAV(t, "If-Match", a.object(t, invUID).ETag), http.StatusNoContent, "")
			sent := a.f.SentMail()
			if len(sent) != 1 || sent[0].From != answerMe || !slices.Equal(sent[0].To, []string{answerBoss}) {
				t.Fatalf("sent %+v, want one reply from the account to the organizer", sent)
			}
			contains(t, "the reply", []byte(sent[0].ICS), "METHOD:REPLY\r\n", "ATTENDEE;PARTSTAT=DECLINED:mailto:"+answerMe+"\r\n")
			a.wantDeleted(t, "send", "attendees", "sync")
			a.wantLog(t, "", store.ActivityReplySent)
			wantAnswer(t, a.deleteDAV(t), http.StatusNotFound, "")
		})
	}
}

// A whole series goes, its changed dates too, after one email.
func TestDeleteDeclinesASeriesOnce(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		const rule = "FREQ=DAILY;COUNT=4"
		e := invitation()
		e.RRule = rule
		e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:1\r\nRRULE:"+rule, 1)
		f.AddEvent(cal, e)
		rid := base + day
		x := invitation()
		x.Start, x.End, x.RecurrenceID = rid+3600, rid+7200, &rid
		x.Card = card(invUID, "Board review", rid+3600, "SEQUENCE:1", "RECURRENCE-ID:"+icsTime(time.Unix(rid, 0)),
			"ORGANIZER;CN=Boss:mailto:"+answerBoss, bossAttendee, meAttendee("NEEDS-ACTION"))
		f.AddEvent(cal, x)
	})
	if n := len(a.proton(t, invUID)); n != 2 {
		t.Fatalf("precondition: %d rows, want the series and a date", n)
	}
	wantAnswer(t, a.deleteDAV(t), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
	if n := len(a.proton(t, invUID)); n != 0 {
		t.Errorf("%d rows left at Proton, want none", n)
	}
}

// Nothing is sent where the organizer has nothing to learn, where the
// person turned answers off, or where the app said it tells them itself.
func TestDeleteAnInvitationSilently(t *testing.T) {
	t.Parallel()
	ended := base + 3600
	for name, c := range map[string]struct {
		seed   func(e *protontest.Event)
		before func(t *testing.T, a *answerRig)
		hdr    []string
		compat bool
	}{
		"cancelled": {seed: func(e *protontest.Event) {
			e.Card = strings.Replace(e.Card, "SEQUENCE:1", "SEQUENCE:1\r\nSTATUS:CANCELLED", 1)
		}},
		"declined": {seed: func(e *protontest.Event) {
			e.Card = strings.Replace(e.Card, meAttendee("NEEDS-ACTION"), meAttendee("DECLINED"), 1)
		}},
		"over":              {before: func(_ *testing.T, a *answerRig) { a.clk.advance(time.Unix(ended, 0).Sub(a.clk.Now())) }},
		"answers off":       {before: func(t *testing.T, a *answerRig) { a.answersOff(t) }},
		"Schedule-Reply: F": {hdr: []string{"Schedule-Reply", "F"}},
		"compatibility URL": {compat: true},
		"nobody to answer as": {seed: func(e *protontest.Event) {
			e.Card = strings.Replace(e.Card, meAttendee("NEEDS-ACTION"), "ATTENDEE;PARTSTAT=NEEDS-ACTION;X-PM-TOKEN=toklist:mailto:list@example.org", 1)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
				e := invitation()
				if c.seed != nil {
					c.seed(&e)
				}
				f.AddEvent(cal, e)
			})
			if c.before != nil {
				c.before(t, a)
			}
			if c.compat { // as the CalDAV server calls it there: the request is not marked
				if err := a.svc.DeleteObject(t.Context(), a.cal, invUID+".ics", service.Precondition{}); err != nil {
					t.Fatal(err)
				}
			} else {
				wantAnswer(t, a.deleteDAV(t, c.hdr...), http.StatusNoContent, "")
			}
			if n := len(a.f.SentMail()); n != 0 {
				t.Errorf("%d emails, want none", n)
			}
			a.wantDeleted(t, "sync")
			a.wantLog(t, "")
		})
	}
}

// One second before its end, an invitation is still to come.
func TestDeleteDeclinesUntilTheEnd(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(new(string)))
	a.clk.advance(time.Unix(base+3599, 0).Sub(a.clk.Now()))
	wantAnswer(t, a.deleteDAV(t), http.StatusNoContent, "")
	a.wantDeleted(t, "send", "attendees", "sync")
}

// The organizer could not be told: the event stays, and the app is told why.
func TestDeleteKeepsTheInvitationWhenTheEmailFails(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(new(string)))
	a.hook(func(req *http.Request, _ func() (*http.Response, error)) (*http.Response, error) {
		return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
	}, nil)
	wantAnswer(t, a.deleteDAV(t), http.StatusBadGateway, "reply-not-sent")
	a.wantKept(t)

	// Trying again sends and deletes.
	a.hook(nil, nil)
	wantAnswer(t, a.deleteDAV(t), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
	if n := len(a.proton(t, invUID)); n != 0 {
		t.Errorf("%d rows left, want none", n)
	}
}

// The decline left but Proton did not take the delete: the app learns it
// failed, and deleting again sends no second email.
func TestDeleteAgainAfterTheDeclineSendsNothingMore(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(new(string)))
	a.hook(nil, func(req *http.Request) (*http.Response, error) {
		if a.isSync(req) {
			return protonSays(req, http.StatusUnprocessableEntity, 2001), nil
		}
		return nil, nil
	})
	if rec := a.deleteDAV(t); rec.Code < 400 {
		t.Fatalf("answered %d for a delete Proton refused", rec.Code)
	}
	contains(t, "the event kept", a.get(t), "PARTSTAT=DECLINED:mailto:"+answerMe)
	a.hook(nil, nil)
	wantAnswer(t, a.deleteDAV(t), http.StatusNoContent, "")
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
	if n := len(a.proton(t, invUID)); n != 0 {
		t.Errorf("%d rows left, want none", n)
	}
}

// The app hangs up once the email left: the event is deleted all the same.
func TestDeleteGoesOnWhenTheAppHangsUp(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(new(string)))
	ctx, hangUp := context.WithCancel(t.Context())
	defer hangUp()
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		res, err := send()
		hangUp()
		return res, err
	}, nil)
	a.do(ctx, http.MethodDelete, a.url(), nil)
	a.wantDeleted(t, "send", "attendees", "sync")
}

// A stale If-Match deletes nothing and tells nobody.
func TestDeleteAStaleInvitation(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(new(string)))
	wantAnswer(t, a.deleteDAV(t, "If-Match", `"v1-stale"`), http.StatusPreconditionFailed, "")
	a.wantKept(t)
	if n := len(a.f.SentMail()); n != 0 {
		t.Errorf("%d emails, want none", n)
	}
}

// What the person is asked about is what the delete does.
func TestAgentDeletesAnInvitation(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(new(string)))
	p, err := a.svc.PreviewDelete(t.Context(), a.ref())
	if want := (service.DeletePreview{Declines: true, From: answerMe, Organizer: answerBoss}); err != nil || p != want {
		t.Fatalf("preview = %+v, %v; want %+v", p, err, want)
	}
	if o := a.order(); len(o) != 0 {
		t.Fatalf("the preview wrote %v", o)
	}
	etag := a.object(t, invUID).ETag
	// Nobody agreed to the email: nothing is done.
	if told, err := a.svc.DeleteEvent(t.Context(), a.ref(), etag, service.ScopeSeries, false); told || !errors.Is(err, service.ErrPreconditionFailed) {
		t.Fatalf("delete without the decline agreed = %v, want a conflict", err)
	}
	a.wantKept(t)
	if n := len(a.f.SentMail()); n != 0 {
		t.Fatalf("%d emails, want none", n)
	}
	if told, err := a.svc.DeleteEvent(t.Context(), a.ref(), etag, service.ScopeSeries, true); err != nil || !told {
		t.Fatalf("delete = %v, %v; want the organizer told", told, err)
	}
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want 1", n)
	}
	a.wantDeleted(t, "send", "attendees", "sync")
}

func TestPreviewDeleteTellsWhoIsNotTold(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, func(f *protontest.Fake, cal string) {
		f.AddEvent(cal, invitation())
		e := invitation()
		e.UID, e.Card = "off@x", strings.Replace(strings.Replace(e.Card, invUID, "off@x", 1), "SEQUENCE:1", "SEQUENCE:1\r\nSTATUS:CANCELLED", 1)
		f.AddEvent(cal, e)
		e = invitation()
		e.UID, e.Card = "no@x", strings.Replace(strings.Replace(e.Card, invUID, "no@x", 1), meAttendee("NEEDS-ACTION"), meAttendee("DECLINED"), 1)
		f.AddEvent(cal, e)
		f.AddEvent(cal, protontest.Event{UID: "own@x", Start: base, End: base + 3600, Card: card("own@x", "Mine", base)})
	})
	a.answersOff(t)
	for uid, want := range map[string]service.DeletePreview{invUID: {Untold: true}, "off@x": {}, "no@x": {}, "own@x": {}} {
		if p, err := a.svc.PreviewDelete(t.Context(), service.EventRef{CalendarID: a.cal, UID: uid}); err != nil || p != want {
			t.Errorf("%s: preview = %+v, %v; want %+v", uid, p, err, want)
		}
	}
}

// Received on an alias: the decline leaves as the alias, through its
// reverse alias, and the organizer's next update does not bring it back.
func TestDeleteAnAliasInvitation(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	wantAnswer(t, a.deleteDAV(t), http.StatusNoContent, "")
	contains(t, "the reply", []byte(a.wantReply(t, 1).ICS), "PARTSTAT=DECLINED")
	a.wantStarts(t, aliasUID)
	for seq := 1; seq <= 2; seq++ {
		a.mail(invite{title: "Kickoff moved", start: aliasDay.Add(time.Hour), seq: seq})
		a.pass(t, 2*time.Minute)
		a.wantStarts(t, aliasUID)
	}
	if n := len(a.f.SentMail()); n != 1 {
		t.Errorf("%d emails, want still 1", n)
	}
}

// With the aliases switch off the alias cannot answer: the event is deleted,
// and no email shows the account's address.
func TestDeleteAnAliasInvitationWithAliasesOff(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Kickoff"}) })
	a.setSwitch(t, false)
	wantAnswer(t, a.deleteDAV(t), http.StatusNoContent, "")
	a.wantStarts(t, aliasUID)
	if n := len(a.f.SentMail()); n != 0 {
		t.Errorf("%d emails, want none", n)
	}
}

// A Proton organizer's pending invitation, upgraded before the decline.
func TestDeleteDeclinesAProtonOrganizer(t *testing.T) {
	t.Parallel()
	a := newAnswerRig(t, seedInvitation(new(string), autoAdded))
	wantAnswer(t, a.deleteDAV(t), http.StatusNoContent, "")
	a.wantDeleted(t, "upgrade", "send", "attendees", "sync")
}

// The decline would show the organizer the account's address, and never
// leaves: the event is deleted all the same, and the activity says why
// nobody was told.
func TestDeleteAnAliasInvitationWhoseReplyWouldLeak(t *testing.T) {
	t.Parallel()
	a := answeringRig(t, func(a *aliasRig) { a.mail(invite{title: "Lunch with " + answerMe}) })
	told, err := a.svc.DeleteEvent(t.Context(), a.aliasRef(), a.object(t, aliasUID).ETag, service.ScopeSeries, true)
	if err != nil || told {
		t.Fatalf("delete = %v, %v; want it done, nobody told", told, err)
	}
	a.wantStarts(t, aliasUID)
	if n := len(a.f.SentMail()); n != 0 {
		t.Errorf("%d emails, want none", n)
	}
	a.wantLog(t, "", store.ActivityAliasAdded, store.ActivityReplyNotSent)
}

// The organizer moves the event while the decline leaves: it asks for an
// answer again, so it is not deleted unseen, and both callers learn it.
func TestDeleteStopsWhenTheOrganizerChangesTheEvent(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		a.f.UpdateEvent(a.cal, id, bumped())
		return send()
	}, nil)
	told, err := a.svc.DeleteEvent(t.Context(), a.ref(), a.object(t, invUID).ETag, service.ScopeSeries, true)
	if !told || !errors.Is(err, service.ErrDeclinedNotDeleted) || !errors.Is(err, service.ErrPreconditionFailed) {
		t.Fatalf("delete = %v, %v; want told, not deleted, a conflict", told, err)
	}
	a.wantKept(t)
}

// Somebody deletes the event in Proton while the decline leaves: done.
func TestDeleteAnInvitationGoneMeanwhile(t *testing.T) {
	t.Parallel()
	var id string
	a := newAnswerRig(t, seedInvitation(&id))
	a.hook(func(_ *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		a.f.DeleteEvent(a.cal, id)
		return send()
	}, nil)
	wantAnswer(t, a.deleteDAV(t), http.StatusNoContent, "")
	a.wantDeleted(t, "send")
}
