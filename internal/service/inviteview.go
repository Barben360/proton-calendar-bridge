package service

// What the journal of invitations looks like from outside: what Health shows of
// it, which the alerts are made from, and what a logout drops.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// PendingInvite is something about a meeting's guests a person may have to act
// on. State is
//
//   - StageOutcomeUnknown: the email to Guests may or may not have left;
//   - StageNotRecorded: Guests were told, and Proton does not hold it yet or,
//     once pcb stopped trying, at all;
//   - StageNotTold: Guests were not told of the last change, or not invited.
//
// ID is stable while it lasts, restarts included, and tells nothing. Title and
// Guests (addresses) are cut at maxKept: the alerts clean them.
type PendingInvite struct {
	ID     string    `json:"id"`
	Title  string    `json:"title"`
	State  string    `json:"state"`
	Guests []string  `json:"guests"`
	Since  time.Time `json:"since"`
}

// StageNotTold is PendingInvite.State's third value.
const StageNotTold = "not-told"

// inviteState is what run left in the journal says of its guests, and of which:
// StageNotTold when no email left, which only matters once it is given up. "": it
// is over but for its record. Of one given up, the guests are those nothing told
// since (InviteRun.Reached).
func inviteState(run *store.InviteRun) (state string, guests []string) {
	if len(run.Reached) > 0 {
		state = StageNotRecorded
		for _, g := range run.Reached {
			if g.Maybe {
				state = StageOutcomeUnknown
			}
			if !containsFold(guests, g.Email) {
				guests = append(guests, g.Email)
			}
		}
		return state, guests
	}
	var may, told, all []string
	for _, e := range run.Emails {
		all = append(all, e.To...)
		switch {
		case unsettled(e):
			may = append(may, e.To...)
		case e.Outcome == store.InviteOutcomeSent:
			told = append(told, e.To...)
		}
	}
	switch {
	case len(may) > 0:
		return StageOutcomeUnknown, may
	case run.Step == store.InviteStepWritten:
		return "", nil
	case len(told) > 0:
		return StageNotRecorded, told
	}
	return StageNotTold, all
}

// pendingInvites lists what log says that raises an alert: the runs, oldest
// first, then the guests not told, by meeting or occurrence. A run a save is
// making now (running says so) goes normally; one no email of which left is only
// being undone, unless it was given up.
func pendingInvites(log store.InviteLog, now time.Time, running func(id string) bool) []PendingInvite {
	var out []PendingInvite
	for _, r := range log.Runs {
		state, guests := inviteState(&r)
		givenUp := !r.GivenUp.IsZero()
		if running(r.ID) || state == "" || state == StageNotTold && !givenUp || givenUp && r.Over(now) {
			continue
		}
		out = append(out, PendingInvite{ID: r.ID, Title: cut(r.Title, maxKept), State: state, Guests: cutAll(guests), Since: r.Started})
	}
	at := map[string]int{}
	for _, n := range log.NotTold {
		if !n.Ends.IsZero() && !now.Before(n.Ends) {
			continue
		}
		id := notToldID(n)
		i, ok := at[id]
		if !ok {
			i = len(out)
			at[id] = i
			out = append(out, PendingInvite{ID: id, Title: cut(n.Title, maxKept), State: StageNotTold, Since: n.Since})
		}
		p := &out[i]
		if email := cut(n.Email, maxKept); !containsFold(p.Guests, email) {
			p.Guests = append(p.Guests, email)
		}
		if n.Since.Before(p.Since) {
			p.Since = n.Since
		}
	}
	return out
}

func cutAll(list []string) []string {
	var out []string
	for _, s := range list {
		out = append(out, cut(s, maxKept))
	}
	return out
}

// notToldID names the meeting, or its occurrence, of n.
func notToldID(n store.NotTold) string {
	raw, _ := json.Marshal([]any{n.CalendarID, n.UID, n.RecurrenceID}) // strings and a number: it cannot fail
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// DroppedInvites counts what a logout dropped of the journal of invitations: the
// saves of meetings with guests not finished, by how far each got (NotSent: no
// email left; OutcomeUnknown: one may have; NotRecorded: the guests were told and
// Proton does not hold it), and NotTold, the guests an email did not reach.
// Unreadable: invites.sealed could not be read, so what it held is unknown.
type DroppedInvites struct {
	NotSent        int  `json:"not_sent,omitempty"`
	OutcomeUnknown int  `json:"outcome_unknown,omitempty"`
	NotRecorded    int  `json:"not_recorded,omitempty"`
	NotTold        int  `json:"not_told,omitempty"`
	Unreadable     bool `json:"unreadable,omitempty"`
}

// droppedInvites counts what log holds (err: it could not be read); nil when
// there is nothing to tell.
func droppedInvites(log store.InviteLog, err error) *DroppedInvites {
	if err != nil {
		return &DroppedInvites{Unreadable: true}
	}
	d := DroppedInvites{NotTold: len(log.NotTold)}
	for _, r := range log.Runs {
		switch state, _ := inviteState(&r); state {
		case StageOutcomeUnknown:
			d.OutcomeUnknown++
		case StageNotRecorded:
			d.NotRecorded++
		case StageNotTold:
			d.NotSent++
		}
	}
	if d == (DroppedInvites{}) {
		return nil
	}
	return &d
}

// Text is what pcb logout and pcb-ui say of d, one line per kind; "" for nil.
func (d *DroppedInvites) Text() string {
	if d == nil {
		return ""
	}
	changes := func(n int) string {
		if n == 1 {
			return "1 change to a meeting with guests"
		}
		return strconv.Itoa(n) + " changes to meetings with guests"
	}
	var lines []string
	if d.Unreadable {
		lines = append(lines, "The invitations in progress could not be read before they were dropped: "+
			"check Proton Mail's Sent folder for any that left.")
	}
	if d.OutcomeUnknown > 0 {
		lines = append(lines, "Dropped "+changes(d.OutcomeUnknown)+" that may or may not have been emailed: "+
			"check Proton Mail's Sent folder (one not sent is left in Drafts).")
	}
	if d.NotRecorded > 0 {
		lines = append(lines, "Dropped "+changes(d.NotRecorded)+" that left by email but that your Proton calendar does not hold yet.")
	}
	if d.NotSent > 0 {
		lines = append(lines, "Dropped "+changes(d.NotSent)+" before any email left: make it again once signed in.")
	}
	if d.NotTold > 0 {
		guests := "1 guest who was"
		if d.NotTold > 1 {
			guests = strconv.Itoa(d.NotTold) + " guests who were"
		}
		lines = append(lines, "Dropped the note of "+guests+" not told of a change, or not invited: change the meeting once signed in, or add them again.")
	}
	return strings.Join(lines, "\n")
}

// DroppedText is what pcb logout and pcb-ui say of what r dropped, one line per
// kind: the answers, then the invitations.
func (r LogoutResult) DroppedText() string {
	return strings.Trim(r.AnswersDropped.Text()+"\n"+r.InvitesDropped.Text(), "\n")
}
