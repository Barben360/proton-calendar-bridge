package service_test

// A meeting deleted, its guests told, then saved again under its UID: what a
// calendar app's Undo does. The invitation must be newer than the
// cancellation, or the guests' calendars keep the meeting cancelled (RFC 5546
// §2.1.5).

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// wantVersions: the last emails sent are a cancellation at SEQUENCE cancelled,
// then an invitation at invited, which Proton holds too.
func (a *inviteRig) wantVersions(t *testing.T, cancelled, invited int) {
	t.Helper()
	mails, emails := a.f.SentMail(), a.emails()
	if n := len(mails); n < 2 || emails[n-2] != "cancel:"+bob || emails[n-1] != "request:"+bob {
		t.Fatalf("sent %v, want a cancellation then an invitation", emails)
	}
	for i, want := range []int{cancelled, invited} {
		if got := line(mails[len(mails)-2+i].Opened[bob].ICS, "SEQUENCE"); got != strconv.Itoa(want) {
			t.Errorf("%s has SEQUENCE %q, want %d", emails[len(mails)-2+i], got, want)
		}
	}
	if got := a.wantGuests(t, bob).value("SEQUENCE"); got != strconv.Itoa(invited) {
		t.Errorf("Proton holds SEQUENCE %q, want the %d emailed", got, invited)
	}
}

func TestInviteAfterACancellationIsNewer(t *testing.T) {
	t.Parallel()
	const grace = mail.SendGrace + time.Second
	remove := func(t *testing.T, a *inviteRig) { wantAnswer(t, a.remove(t), http.StatusNoContent, "") }
	for _, tc := range []struct {
		name      string
		moves     int // before the delete
		remove    func(*testing.T, *inviteRig)
		again     func(body string) string // the body saved again, nil: as it was served
		cancelled int
		invited   int
	}{
		{"undone", 0, remove, nil, 1, 2},
		{"undone after a move", 1, remove, nil, 2, 3},
		{"undone by an app that sends no SEQUENCE", 1, remove, func(body string) string {
			return strings.Replace(body, "SEQUENCE:1\r\n", "", 1)
		}, 2, 3},
		{"a higher SEQUENCE is the app's", 0, remove, func(body string) string {
			return strings.Replace(body, "SEQUENCE:0", "SEQUENCE:7", 1)
		}, 1, 7},
		{"undone twice", 0, func(t *testing.T, a *inviteRig) {
			body := a.body(t)
			remove(t, a)
			wantAnswer(t, a.save(t, body), http.StatusCreated, "")
			remove(t, a)
		}, nil, 3, 4},
		{"the cancellation's answer lost, read back later", 0, func(t *testing.T, a *inviteRig) {
			a.hook(answersTo(map[int]sendFunc{0: lost}), func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/mail/v4/messages/") {
					return nil, errReset
				}
				return nil, nil
			})
			wantAnswer(t, a.remove(t), http.StatusGatewayTimeout, "invitation-outcome-unknown")
			a.hook(nil, nil)
			a.clk.advance(grace)
			if err := a.takeUp(t); err != nil {
				t.Fatal(err)
			}
		}, nil, 1, 2},
		{"pcb died once the cancellation left", 0, func(t *testing.T, a *inviteRig) {
			a.crashing(0, false, a.isSync)
			func() {
				defer func() { _ = recover() }()
				a.remove(t)
			}()
			a.hook(nil, nil)
			if err := a.takeUp(t); err != nil {
				t.Fatal(err)
			}
		}, nil, 1, 2},
		{"its outcome recorded late", 0, func(t *testing.T, a *inviteRig) {
			a.journalFails(false, "0 sent", "told")
			remove(t, a)
			a.svc.SetInviteFault(nil)
		}, nil, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{guests: []string{bob}})
			for range tc.moves {
				wantAnswer(t, a.save(t, hourLater(t, a.body(t))), http.StatusNoContent, "")
			}
			body := a.body(t)
			tc.remove(t, a)
			if rows := a.proton(t, meetUID); len(rows) != 0 {
				t.Fatalf("precondition: Proton holds %d rows, want the meeting deleted", len(rows))
			}
			if tc.again != nil {
				changed := tc.again(body)
				if changed == body {
					t.Fatalf("precondition: the body saved again is the one served:\n%s", body)
				}
				body = changed
			}
			wantAnswer(t, a.save(t, body, "If-None-Match", "*"), http.StatusCreated, "")
			a.wantVersions(t, tc.cancelled, tc.invited)
			a.wantSettled(t)
		})
	}
	t.Run("undone in another calendar", func(t *testing.T) {
		t.Parallel()
		home := ""
		a := newInviteRig(t, inviteOptions{guests: []string{bob}, seed: func(f *protontest.Fake, _ string) {
			home = f.AddCalendar(f.Username, protontest.Calendar{Name: "Home"})
		}})
		body := a.body(t)
		remove(t, a)
		url := strings.Replace(a.url(), a.cal, home, 1)
		wantAnswer(t, a.do(t.Context(), http.MethodPut, url, []byte(body)), http.StatusCreated, "")
		if got := line(last(a.f.SentMail()).Opened[bob].ICS, "SEQUENCE"); got != "2" {
			t.Errorf("invited at SEQUENCE %q, want 2", got)
		}
	})
	t.Run("made again without guests, who come later", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{guests: []string{bob}})
		body := a.body(t)
		remove(t, a)
		wantAnswer(t, a.save(t, dropping(t, body, bob)), http.StatusCreated, "")
		wantAnswer(t, a.save(t, adding(a.body(t), sent(bob))), http.StatusNoContent, "")
		a.wantVersions(t, 1, 2)
	})
	t.Run("a cancellation that did not leave", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{guests: []string{bob}})
		a.hook(answersTo(map[int]sendFunc{0: refused}), nil)
		wantAnswer(t, a.remove(t), http.StatusBadGateway, "invitation-not-sent")
		a.hook(nil, nil)
		// Deleted in the web app, then made again by the app.
		body := a.body(t)
		a.f.DeleteEvent(a.cal, a.proton(t, meetUID)[0].ID)
		wantAnswer(t, a.save(t, body), http.StatusCreated, "")
		if got := a.held(t).value("SEQUENCE"); got != "0" {
			t.Errorf("Proton holds SEQUENCE %q, want the app's 0: nobody was told of a cancellation", got)
		}
	})
}

// What is kept of a deleted meeting names nobody and nothing, and goes once the
// meeting is over: a year after its delete for a series without end.
func TestInviteForgetsACancellation(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	weekly := func(rule string) func(*testing.T, *inviteRig) *httptest.ResponseRecorder {
		return func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder {
			return a.save(t, adding(newMeeting(bob), rule))
		}
	}
	for _, tc := range []struct {
		name string
		make func(*testing.T, *inviteRig) *httptest.ResponseRecorder
		ends time.Duration // after the delete
	}{
		{"a meeting", func(t *testing.T, a *inviteRig) *httptest.ResponseRecorder { return a.save(t, newMeeting(bob)) }, time.Unix(base+3600, 0).Sub(t0)},
		{"a series", weekly("RRULE:FREQ=WEEKLY;COUNT=3"), time.Unix(base+3600, 0).Add(14 * day).Sub(t0)},
		{"a series without end", weekly("RRULE:FREQ=WEEKLY"), 365 * day},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newInviteRig(t, inviteOptions{})
			wantAnswer(t, tc.make(t, a), http.StatusCreated, "")
			begun := a.clk.Now()
			wantAnswer(t, a.remove(t), http.StatusNoContent, "")
			raw, err := json.Marshal(a.runs(t))
			if err != nil {
				t.Fatal(err)
			}
			if s := string(raw); !strings.Contains(s, meetUID) || strings.Contains(s, "@") || strings.Contains(s, "Planning") {
				t.Errorf("the journal holds %s, want the UID, no title and no address", s)
			}
			kept := func() bool {
				t.Helper()
				a.record(t, func(*store.InviteLog) {}) // any later save of the account's
				_, err := os.Stat(a.journal().Path)
				if err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Fatal(err)
				}
				return err == nil
			}
			a.clk.advance(tc.ends - a.clk.Now().Sub(begun) - time.Hour)
			if !kept() {
				t.Error("nothing is kept an hour before the meeting is over")
			}
			a.clk.advance(2 * time.Hour)
			if kept() {
				t.Errorf("the journal still holds %+v once the meeting is over", a.runs(t))
			}
		})
	}
	t.Run("the same UID on a later day", func(t *testing.T) {
		t.Parallel()
		a := newInviteRig(t, inviteOptions{guests: []string{bob}})
		wantAnswer(t, a.remove(t), http.StatusNoContent, "")
		a.clk.advance(time.Unix(base, 0).Add(2 * day).Sub(a.clk.Now()))
		later := string(edit(t, []byte(newMeeting(bob)), "DTSTART:"+stamp(base), "DTSTART:"+stamp(base+7*24*3600)))
		later = string(edit(t, []byte(later), "DTEND:"+stamp(base+3600), "DTEND:"+stamp(base+7*24*3600+3600)))
		wantAnswer(t, a.save(t, later), http.StatusCreated, "")
		if got := a.emails(); !slices.Equal(got, []string{"cancel:" + bob, "request:" + bob}) {
			t.Fatalf("sent %v", got)
		}
		if got := line(last(a.f.SentMail()).Opened[bob].ICS, "SEQUENCE"); got != "0" {
			t.Errorf("invited at SEQUENCE %q, want 0", got)
		}
	})
}
