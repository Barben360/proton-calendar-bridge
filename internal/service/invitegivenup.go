package service

// What a save of a meeting that pcb gave up leaves (rulings R47 to R49): its
// guests hold what Proton does not, so the next save that emails anybody emails
// them too, above every number they were told, and Health names them until then.

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// notOnMeeting is what the activity says of the guests an alert ends with who
// were invited, when nothing tells them that they are out.
const notOnMeeting = "they were invited and are not on the meeting in Proton"

// givenUpOf reports whether r is a run of the event uid of calendar calID that was
// given up.
func givenUpOf(r store.InviteRun, calID, uid string) bool {
	return r.CalendarID == calID && r.UID == uid && !r.GivenUp.IsZero()
}

// recordGivenUp marks the run id of log as given up at now, with the guests its
// emails reached and the numbers they say; ev is the meeting as Proton holds it.
// It takes over those of the run of the meeting given up before. It returns the
// run, nil when it is not in log.
func recordGivenUp(log *store.InviteLog, id string, ev eventSeen, now time.Time) *store.InviteRun {
	at := func() int { return slices.IndexFunc(log.Runs, func(x store.InviteRun) bool { return x.ID == id }) }
	i := at()
	if i < 0 {
		return nil
	}
	r := log.Runs[i]
	r.GivenUp, r.Seen = now, ev.digest(nil)
	r.Reached = reachedBy(&r, ev)
	r.LastTold = append(slices.Clone(r.LastTold), toldBy(&r)...)
	older := func(x store.InviteRun) bool { return x.ID != id && givenUpOf(x, r.CalendarID, r.UID) }
	for _, x := range log.Runs {
		if !older(x) {
			continue
		}
		for _, g := range leftToReach(x.Reached, &r) {
			j := slices.IndexFunc(r.Reached, func(o store.Reached) bool {
				return (strings.EqualFold(o.Email, g.Email) || o.Token != "" && o.Token == g.Token) && sameDate(o.RecurrenceID, g.RecurrenceID)
			})
			if j < 0 {
				r.Reached = append(r.Reached, g)
				continue
			}
			o := &r.Reached[j]
			o.Maybe = o.Maybe && g.Maybe // what is sure stays so
			o.Token = cmp.Or(o.Token, g.Token)
		}
	}
	endRuns(log, older)
	keepCancelled(&r, log)
	log.Runs[at()] = r
	return &log.Runs[at()]
}

// sameDate reports whether a and b are one occurrence, or both the series.
func sameDate(a, b *int64) bool { return a == b || a != nil && b != nil && *a == *b }

// guestTokens is the X-PM-TOKEN of each guest of ev, by lower-case address: it
// stands on the canonical one, so two spellings of an address have the same.
func guestTokens(ev ical.Component) map[string]string {
	out := map[string]string{}
	for _, p := range ev.Props() {
		if token, _ := p.Param("X-PM-TOKEN"); token != "" && strings.EqualFold(p.Name, "ATTENDEE") {
			out[strings.ToLower(calAddress(p.Value))] = token
		}
	}
	return out
}

// writtenTokens is guestTokens for the guests run writes.
func writtenTokens(run *store.InviteRun) map[string]string {
	out := map[string]string{}
	body, err := ical.ParseJournalled(run.Body)
	if run.Body == nil || err != nil {
		return out // a delete; pcb wrote any other: it can be read
	}
	if body.Master != nil {
		maps.Copy(out, guestTokens(body.Master.Comp))
	}
	for _, we := range body.Exceptions {
		maps.Copy(out, guestTokens(we.Comp))
	}
	return out
}

// sameGuest reports whether email, as tokens knows it, is g under this spelling or
// another.
func sameGuest(g store.Reached, email string, tokens map[string]string) bool {
	return strings.EqualFold(g.Email, email) || g.Token != "" && tokens[strings.ToLower(email)] == g.Token
}

// has reports whether g is a guest of e.
func (e eventSeen) has(g store.Reached) bool {
	return slices.ContainsFunc(e.guests, func(email string) bool { return sameGuest(g, email, e.tokens) })
}

// reachedBy are the guests who hold something else than Proton, as ev has it, by
// an email of run: one that left, or may have. Of a run Proton holds, only those
// who may not have been told.
func reachedBy(run *store.InviteRun, ev eventSeen) (out []store.Reached) {
	tokens := writtenTokens(run)
	for _, e := range run.Emails {
		may := unsettled(e)
		if !may && (e.Outcome != store.InviteOutcomeSent || run.Step == store.InviteStepWritten) {
			continue
		}
		for _, email := range e.To {
			key := strings.ToLower(email)
			g := store.Reached{Email: email, Token: cmp.Or(tokens[key], ev.tokens[key]), RecurrenceID: e.RecurrenceID, Maybe: may, Off: e.Kind == store.InviteEmailInvitation, Seen: ev.digest(e.RecurrenceID)}
			if ev.known {
				g.Off = !ev.has(g)
			}
			if g.Off && e.Kind == store.InviteEmailCancel && !may {
				continue // told they are out, and they are
			}
			out = append(out, g)
		}
	}
	return out
}

// leftToReach are those of reached whom no email of run, one that surely left,
// told of the meeting, or of their occurrence.
func leftToReach(reached []store.Reached, run *store.InviteRun) []store.Reached {
	tokens := writtenTokens(run)
	return slices.DeleteFunc(slices.Clone(reached), func(g store.Reached) bool {
		return slices.ContainsFunc(run.Emails, func(e store.InviteEmail) bool {
			return e.Outcome == store.InviteOutcomeSent && (e.RecurrenceID == nil || sameDate(e.RecurrenceID, g.RecurrenceID)) &&
				slices.ContainsFunc(e.To, func(email string) bool { return sameGuest(g, email, tokens) })
		})
	})
}

// toldBy are the SEQUENCEs the emails of run say, those that left or may have:
// its write is never made, so no row says them. A run Proton holds has none, and
// a delete's is its Cancelled.
func toldBy(run *store.InviteRun) (told []store.LastTold) {
	if run.Body == nil || run.Step == store.InviteStepWritten {
		return nil
	}
	until := run.Ends
	if until.IsZero() {
		until = run.Started.AddDate(1, 0, 0)
	}
	for _, e := range run.Emails {
		if e.Outcome != store.InviteOutcomeSent && !unsettled(e) {
			continue
		}
		evs, err := eventsOf(e.ICS)
		if err != nil {
			continue // pcb wrote it: it can be read
		}
		for _, ev := range evs {
			if ev.Name != "VEVENT" {
				continue
			}
			last := store.LastTold{Run: run.ID, UID: run.UID, RecurrenceID: e.RecurrenceID, GivenUp: true, Until: until}
			if rid, ok := ical.RecurrenceID(ev); ok && e.RecurrenceID == nil {
				last.RecurrenceID = &rid
			}
			last.Sequence, _ = sequence(ev)
			told = append(told, last)
		}
	}
	return mergeTold(told)
}

// stillReached is g as it stays once the meeting is what ev says, and whether it
// does. ours: pcb just wrote it, and emailed whom it could. Else somebody edited
// it in Proton's web app, which told the guests on it of what they see, one it
// added or took off included. stranger: g ends without having been told, invited
// and not on the meeting.
func stillReached(g store.Reached, ev eventSeen, ours bool) (now store.Reached, stays, stranger bool) {
	switch on := ev.has(g); {
	case ev.gone:
		return g, false, g.Off
	case !ev.known:
		g.Seen = ""
		return g, true, false
	case ours || !seenKnown(g.Seen):
		g.Seen, g.Off = ev.digest(g.RecurrenceID), !on
		return g, true, false
	case on == g.Off:
		return g, false, false
	}
	stays = g.Seen == ev.digest(g.RecurrenceID)
	return g, stays, !stays && g.Off
}

// reviewGivenUp is run, given up, once its meeting is what ev says, and whether it
// stays (stillReached). by is the save that pcb just wrote, nil when it emailed
// nobody or, without ours, for a change made elsewhere. strangers are the guests
// it ends with who were invited, and whom nobody told that they are out.
func reviewGivenUp(run store.InviteRun, ev eventSeen, ours bool, by *store.InviteRun) (now store.InviteRun, stays bool, strangers []string) {
	if len(run.Reached) == 0 {
		if !ev.gone && ev.known && !seenKnown(run.Seen) {
			run.Seen = ev.digest(nil)
		}
		return run, !ours && !ev.gone && (!ev.known || run.Seen == ev.digest(nil)), nil
	}
	left := run.Reached
	if by != nil {
		left = leftToReach(left, by)
	}
	run.Reached = nil
	for _, g := range left {
		g, stays, stranger := stillReached(g, ev, ours)
		if stays {
			run.Reached = append(run.Reached, g)
		}
		if stranger && !containsFold(strangers, g.Email) {
			strangers = append(strangers, g.Email)
		}
	}
	return run, len(run.Reached) > 0, strangers
}

// seenNow is the event uid of calendar calID as the cache holds it: not known when
// it cannot be read, or opened.
func (l *Local) seenNow(ctx context.Context, calID, uid string) (eventSeen, error) {
	w := &write{calID: calID, log: l.serveLog()}
	if err := l.onWriter(func(_ *cache.Cache, s *served) error { w.account = s.account; return nil }); err != nil {
		return eventSeen{}, err
	}
	st, err := l.read(ctx, w, uid, "")
	if err != nil {
		return eventSeen{}, err
	}
	if !st.live {
		return eventSeen{gone: true}, nil
	}
	var ev eventSeen
	err = l.withKeys(w, func(_ *calendar.Access, k GroupKeys) error { ev = seenOf(OpenGroup(st.group, k)); return nil })
	return ev, err
}

// strangers are the guests a save given up invited (Defaults.Reached) who are not
// on the meeting, whose guests are stored, nor among those the save gives it: they
// are told that they are out. uid is the event's.
func (pl *planner) strangers(uid string, stored, guests []guest) []guest {
	var out []guest
	for _, g := range pl.d.Reached {
		key, _ := pl.canonical(g.Email)
		s := guest{line: addedLine(ical.Property{}, g.Email, cmp.Or(g.Token, mail.AttendeeToken(uid, key))), email: g.Email, key: key}
		if !pl.self(g.Email) && !slices.ContainsFunc(slices.Concat(stored, guests, out), s.is) {
			out = append(out, s)
		}
	}
	return out
}

// behind reports whether g, who stays, needs the next email of the series: they
// missed the last (Defaults.NotTold), or hold what a save given up told them, and
// not of the dates of told alone, which are told by themselves.
func (pl *planner) behind(g guest, told []*seriesDate) bool {
	return pl.missed(g) || slices.ContainsFunc(pl.d.Reached, func(r store.Reached) bool {
		key, _ := pl.canonical(r.Email)
		token, _ := g.line.Param("X-PM-TOKEN")
		if key != g.key && !sameGuest(r, g.email, map[string]string{strings.ToLower(g.email): token}) {
			return false
		}
		return r.RecurrenceID == nil || !slices.ContainsFunc(told, func(o *seriesDate) bool { return o.rid == *r.RecurrenceID })
	})
}

// aboveGivenUp is the lowest SEQUENCE of an email about the whole series, c now and
// series as stored, that is above what the saves given up told
// (Defaults.AboveSeries): of the series, and of each date of it the email says
// something of without an event of its own, as toldOfDates. cancel: of them all.
func (pl *planner) aboveGivenUp(c, series ical.Component, list []*seriesDate, cancel bool) int {
	out := pl.d.AboveSeries
	c, series = ical.TimedExdates(c), ical.TimedExdates(series)
	for rid, above := range pl.d.AboveDates {
		if above <= out || !cancel && slices.ContainsFunc(list, func(o *seriesDate) bool { return o.rid == rid && o.we != nil }) {
			continue
		}
		_, on := ical.OccurrenceAt(c, rid)
		_, was := ical.OccurrenceAt(series, rid)
		if on || was || cancel {
			out = above
		}
	}
	return out
}

// datesAbove reports whether a save given up told a date of list that has a row by
// a number its row does not reach: an email that says it raises it, for all.
func (pl *planner) datesAbove(list []*seriesDate) bool {
	return slices.ContainsFunc(list, func(o *seriesDate) bool {
		if o.we == nil || o.row == nil || o.over {
			return false
		}
		seq, _ := sequence(o.row.stored)
		return pl.d.AboveDates[o.rid] > seq
	})
}

// setTold sets in d what log keeps that the guests of the event uid of calendar
// calID were told, and no row in Proton says.
func (d *Defaults) setTold(log store.InviteLog, calID, uid string, now time.Time) {
	d.LeastSequence, d.ToldSeries, d.AboveSeries = 0, 0, 0
	d.LeastDates, d.AboveDates, d.Reached = map[int64]int{}, map[int64]int{}, nil
	for _, t := range log.LastTold {
		switch rid := t.RecurrenceID; {
		case t.UID != uid || t.Over(now):
		case rid == nil && t.GivenUp:
			d.AboveSeries = max(d.AboveSeries, t.Sequence+1)
		case rid == nil:
			d.ToldSeries = max(d.ToldSeries, t.Sequence)
		case t.GivenUp:
			d.AboveDates[*rid] = max(d.AboveDates[*rid], t.Sequence+1)
		default:
			d.LeastDates[*rid] = max(d.LeastDates[*rid], t.Sequence+1)
		}
	}
	for _, c := range log.Cancelled {
		if c.UID == uid && !c.Over(now) {
			d.LeastSequence = max(d.LeastSequence, c.Sequence+1)
		}
	}
	for _, r := range log.Runs {
		if givenUpOf(r, calID, uid) && !r.Over(now) {
			d.Reached = append(d.Reached, r.Reached...)
		}
	}
}
