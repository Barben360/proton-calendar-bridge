package service

// What the journal of invitations looks like from outside: what Health shows of
// it, which the alerts are made from.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
// is over but for its record.
func inviteState(run *store.InviteRun) (state string, guests []string) {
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
