package service

// Applying one email forwarded from an alias (design
// 2026-12-16-alias-invitations §5): the calendar that holds its event, the
// plan (aliasplan.go), the write, and the record of both in aliases.sealed,
// saved before the write too, so that a stop in between leaves an email to
// try again and a record that recognises what it wrote.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// The limit of new events: maxAliasEvents within aliasLimitWindow.
const (
	maxAliasEvents   = 20
	aliasLimitWindow = time.Hour
)

// errAliasWaits: the email was not applied and did not fail. It waits among
// the Retries, for an earlier email of its event, for the hourly limit or
// for the switch, turned off meanwhile.
var errAliasWaits = errors.New("the email waits")

// aliasLimit is how long until one more new event is allowed, 0 when it is
// now; added is when those of the last hour were.
func aliasLimit(added []time.Time, now time.Time) time.Duration {
	recent := slices.DeleteFunc(slices.Clone(added), func(at time.Time) bool { return !now.Before(at.Add(aliasLimitWindow)) })
	if len(recent) < maxAliasEvents {
		return 0
	}
	slices.SortFunc(recent, time.Time.Compare)
	return recent[len(recent)-maxAliasEvents].Add(aliasLimitWindow).Sub(now)
}

// applyAliasMail applies the email f; first says the first reading met it,
// which may adopt an event already there. It returns what the activity shows
// of it, "" for nothing. On an error f is still to be dealt with: it is among
// the Retries once its event is known, and errAliasWaits is no failure.
func (l *Local) applyAliasMail(ctx context.Context, f mail.Forwarded, first bool) (store.ActivityKind, error) {
	e := store.AliasRetry{MessageID: f.ID, Time: f.Time, First: first}
	ignored := func(reason string) (store.ActivityKind, error) {
		return store.ActivityAliasIgnored, l.aliasDone(ctx, e, nil, l.aliasEntry(f.ICS, store.ActivityAliasIgnored, reason))
	}
	own := l.ownAddresses()
	m, err := readAliasMail(f, own)
	if why, ok := errors.AsType[aliasIgnored](err); ok {
		return ignored(why.Reason)
	}
	if err != nil {
		return "", err
	}

	var (
		rec   *store.AliasEvent
		held  bool
		added []time.Time
	)
	err = l.updateAliases(ctx, func(log *store.AliasLog) {
		x := queued(log, e)
		if x.UID == "" { // read at last: what failed until then was not its write
			x.UID, x.Attempts, x.Since = m.UID, 0, time.Time{}
		}
		e, held, added = *x, heldBack(*log, m.UID, f.ID), log.Added
		if i := slices.IndexFunc(log.Events, func(ev store.AliasEvent) bool { return ev.UID == m.UID }); i >= 0 {
			// In its turn among the event's emails, and whatever becomes of
			// its change.
			if !held {
				m.takeOver(&log.Events[i])
			}
			ev := cloneAliasEvent(log.Events[i])
			rec = &ev
		}
	})
	if err != nil {
		return "", err
	}
	if held {
		return "", errAliasWaits
	}

	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	w, g, elsewhere, err := l.openAlias(pre, m, rec)
	if why, ok := errors.AsType[aliasIgnored](err); ok {
		return ignored(why.Reason)
	}
	if err != nil {
		return "", l.unsent(ctx, pre, "", err)
	}
	defer w.unlock()
	if rec != nil {
		l.lastAnswer(rec)
	}
	var ap aliasPlan
	p, err := l.plan(w, g, func(g Group, a *calendar.Access) (WritePlan, error) {
		var err error
		ap, err = planAliasMail(g, elsewhere.without(rec), m, first, writeDefaults(pre, a, l.o.Now(), own, false, false))
		return ap.Write, err
	})
	if err != nil {
		return "", err
	}
	if rec != nil {
		elsewhere.keep(&ap.Event, *rec)
		elsewhere.keep(&ap.Before, *rec)
	}
	kind := ap.Kind
	if kind == "" && e.Kind == store.ActivityAliasCancelled && len(g.Rows) > 0 && !ap.Event.Deleted {
		kind = e.Kind // written by an earlier try, which did not see it confirmed
	}
	isNew := len(p.Ops) > 0 && (p.Created || rec != nil && rec.Adding())
	if len(p.Ops) > 0 {
		if wait := aliasLimit(added, l.o.Now()); p.Created && wait > 0 {
			err := l.updateAliases(ctx, func(log *store.AliasLog) {
				x := queued(log, e)
				x.OverLimit, x.NextTry = true, l.o.Now().Add(wait)
			})
			if err != nil {
				return "", err
			}
			return "", errAliasWaits
		}
		if err := l.sendable(pre); err != nil {
			return "", l.unsent(ctx, pre, w.calID, err)
		}
		if !l.aliasesOn() {
			return "", errAliasWaits
		}
		err := l.updateAliases(ctx, func(log *store.AliasLog) {
			queued(log, e).Kind = kind
			keepAliasEvent(log, ap.Before, w.calID)
		})
		if err != nil {
			return "", err
		}
		if err := l.execute(ctx, w, m.UID, g, p, false); err != nil {
			return "", err
		}
	}
	if len(p.Ops) > 0 { // its dates are to be put back anew
		ap.Event.Tries, ap.Event.Since, ap.Event.NextTry = 0, time.Time{}, time.Time{}
	}
	var entry, skipped *store.ActivityEntry
	if kind != "" {
		entry = l.aliasEntry(f.ICS, kind, ap.Reason)
	}
	moved := func(rid int64) bool { return slices.Contains(elsewhere, rid) }
	if kind != store.ActivityAliasIgnored && slices.ContainsFunc(ap.Skipped, moved) {
		skipped = l.aliasEntry(f.ICS, store.ActivityAliasIgnored, reasonAliasMovedDate)
	}
	return kind, l.aliasDone(ctx, e, func(log *store.AliasLog) {
		keepAliasEvent(log, ap.Event, w.calID)
		if isNew {
			log.Added = append(log.Added, l.o.Now())
		}
	}, entry, skipped)
}

// aliasDone records that the email e is dealt with: fn's change of the log,
// when set, then the activity entries, those that are not nil.
func (l *Local) aliasDone(ctx context.Context, e store.AliasRetry, fn func(*store.AliasLog), entries ...*store.ActivityEntry) error {
	err := l.updateAliases(ctx, func(log *store.AliasLog) {
		if fn != nil {
			fn(log)
		}
		log.Retries = slices.DeleteFunc(log.Retries, func(x store.AliasRetry) bool { return x.MessageID == e.MessageID })
		if log.Stopped.MessageID == e.MessageID {
			log.Stopped = store.AliasRetry{}
		}
		if log.Handled == nil {
			log.Handled = map[string]time.Time{}
		}
		log.Handled[e.MessageID] = e.Time
	})
	entries = slices.DeleteFunc(entries, func(x *store.ActivityEntry) bool { return x == nil })
	if err != nil || len(entries) == 0 {
		return err
	}
	err = l.updateAnswers(ctx, func(log *store.AnswerLog) error {
		for _, x := range entries {
			log.Activity = append(log.Activity, *x)
		}
		return nil
	})
	if err != nil {
		l.serveLog().Warn("an alias invitation's activity could not be recorded", "error_class", errorClass(err))
	}
	return nil
}

// aliasEntry is the activity of an email whose calendar file is ics (nil:
// none was read): the event's title and organizer, as an answer's.
func (l *Local) aliasEntry(ics []byte, kind store.ActivityKind, detail string) *store.ActivityEntry {
	e := &store.ActivityEntry{At: l.o.Now(), Kind: kind, Detail: detail}
	top, err := ical.Parse(ics)
	if err != nil || len(top) == 0 {
		return e
	}
	for _, it := range top[0].Items {
		if it.Comp != nil && strings.EqualFold(it.Comp.Name, "VEVENT") {
			title, _ := it.Comp.Get("SUMMARY")
			organizer, _ := it.Comp.Get("ORGANIZER")
			e.Title, e.Counterparty = cut(ical.UnescapeText(title.Value), maxKept), cut(calAddress(organizer.Value), maxKept)
			break
		}
	}
	return e
}

// keepAliasEvent makes ev, in the calendar calID, the record of its event;
// one without UID is none. An answer recorded since ev was read stays.
func keepAliasEvent(log *store.AliasLog, ev store.AliasEvent, calID string) {
	if ev.UID == "" {
		return
	}
	ev.CalendarID = calID
	if i := slices.IndexFunc(log.Events, func(x store.AliasEvent) bool { return x.UID == ev.UID }); i >= 0 {
		if at := log.Events[i].AnsweredAt; at.After(ev.AnsweredAt) {
			ev.AnsweredAt = at
		}
		log.Events[i] = ev
		return
	}
	log.Events = append(log.Events, ev)
}

// aliasHeld is which occurrences of an event a calendar holds: its series'
// row (or a single event's) and those of single dates, by RECURRENCE-ID.
type aliasHeld struct {
	series bool
	dates  map[int64]bool
}

func (h *aliasHeld) add(rid *int64) {
	if rid == nil {
		h.series = true
		return
	}
	if h.dates == nil {
		h.dates = map[int64]bool{}
	}
	h.dates[*rid] = true
}

func (h aliasHeld) empty() bool { return !h.series && len(h.dates) == 0 }

// shares reports whether h and o have an occurrence in common.
func (h aliasHeld) shares(o aliasHeld) bool {
	for rid := range h.dates {
		if o.dates[rid] {
			return true
		}
	}
	return h.series && o.series
}

func heldIn(g cache.Group) aliasHeld {
	var h aliasHeld
	for _, r := range g.Rows {
		h.add(r.RecurrenceID)
	}
	return h
}

// aliasMissing is what the planner takes as deleted by the person when a
// calendar holds have, or puts back: the rows that rec saw in Proton and
// have lacks (aliasPlanner.deleted, restore).
func aliasMissing(rec store.AliasEvent, have aliasHeld) aliasHeld {
	var out aliasHeld
	switch {
	case rec.Deleted:
		return out // known already
	case rec.Series != nil && !rec.Series.Pending:
		if out.series = !have.series; out.series {
			return out
		}
		for _, rid := range missingDates(rec, have) {
			out.add(&rid)
		}
		return out
	}
	for rid, v := range rec.Dates {
		if !have.dates[rid] && len(v.ICS) > 0 && !v.Pending {
			out.add(&rid)
		}
	}
	return out
}

// aliasPlace is a calendar that holds rows of an event.
type aliasPlace struct {
	calID string
	held  aliasHeld
}

// openAlias begins a write in the calendar that holds m's event, whose
// record is rec (nil: none), and returns its rows, read again from Proton:
// the record's calendar, else another one that holds it (the person moved
// it, or had it already). When none does, the record's again, or the one a
// new event goes to if the record has none left.
//
// A row the record saw and its calendar lacks is looked for in every other
// calendar, at Proton: the cache may not show a move yet, and what is taken
// as deleted is never written again. So is an event none of whose rows pcb
// saw: one the last pass could not read there would be added twice. A calendar
// that cannot be read is an error: the email waits. elsewhere is which dates
// the calendars not opened hold then: the person moved some of the event's
// single dates alone.
func (l *Local) openAlias(ctx context.Context, m aliasMail, rec *store.AliasEvent) (w *write, g cache.Group, elsewhere datesElsewhere, err error) {
	fail := func(err error) (*write, cache.Group, datesElsewhere, error) { return nil, cache.Group{}, nil, err }
	cals, err := l.aliasCalendars(ctx)
	if err != nil {
		return fail(err)
	}
	home := ""
	if rec != nil && slices.Contains(cals, rec.CalendarID) {
		home = rec.CalendarID
	} else if home, err = l.aliasTarget(ctx, cals); err != nil {
		return fail(err)
	}
	if w, g, err = l.aliasRows(ctx, home, m.UID); err != nil {
		return fail(err)
	}
	here := heldIn(g)
	wanted, enough := func(aliasHeld) bool { return true }, !here.empty()
	if rec != nil && !rec.Adding() { // its rows may be missing because the person deleted them
		missing := aliasMissing(*rec, here)
		wanted, enough = missing.shares, missing.empty()
	}
	if enough {
		return w, g, nil, nil
	}
	places, err := l.protonPlaces(ctx, w.account, m.UID)
	if err != nil {
		w.unlock()
		return fail(err)
	}
	var named aliasHeld
	for rid := range m.In.Exceptions {
		named.add(&rid)
	}
	// The series stays where it is; of single dates in two calendars, the
	// one whose date m names is opened.
	stays := rec != nil && rec.Series != nil && here.series
	i := slices.IndexFunc(places, func(p aliasPlace) bool {
		return p.calID != home && wanted(p.held) && !stays && (p.held.series || here.empty() || p.held.shares(named))
	})
	if i < 0 {
		return w, g, elsewhereThan(home, places, rec), nil
	}
	there := places[i]
	w.unlock() // one calendar's lock at a time
	if w, g, err = l.aliasRows(ctx, there.calID, m.UID); err != nil {
		if rec == nil && errors.Is(err, ErrNotWritable) {
			err = aliasIgnored{reasonAliasThere}
		}
		return fail(err)
	}
	if !heldIn(g).shares(there.held) {
		w.unlock()
		return fail(errors.New("the event left the calendar pcb found it in"))
	}
	return w, g, elsewhereThan(there.calID, places, rec), nil
}

// datesElsewhere are the dates of a record that a calendar other than the
// one written to holds: neither deleted nor to be put back.
type datesElsewhere []int64

func elsewhereThan(calID string, places []aliasPlace, rec *store.AliasEvent) datesElsewhere {
	var out datesElsewhere
	if rec == nil {
		return nil
	}
	for _, p := range places {
		for rid := range p.held.dates {
			if _, ok := rec.Dates[rid]; ok && p.calID != calID && !slices.Contains(out, rid) {
				out = append(out, rid)
			}
		}
	}
	return out
}

// without is rec as the planner is to see it, which leaves the dates of
// DeletedDates alone.
func (e datesElsewhere) without(rec *store.AliasEvent) *store.AliasEvent {
	if len(e) == 0 {
		return rec
	}
	ev := cloneAliasEvent(*rec)
	for _, rid := range e {
		if !slices.Contains(ev.DeletedDates, rid) {
			ev.DeletedDates = append(ev.DeletedDates, rid)
		}
	}
	return &ev
}

// keep undoes without on ev, what was planned of the record rec.
func (e datesElsewhere) keep(ev *store.AliasEvent, rec store.AliasEvent) {
	ev.DeletedDates = slices.DeleteFunc(ev.DeletedDates, func(rid int64) bool {
		return slices.Contains(e, rid) && !slices.Contains(rec.DeletedDates, rid)
	})
}

// cachedPlaces are the calendars of cals that hold rows of uid, as the last
// pass left them.
func (l *Local) cachedPlaces(ctx context.Context, cals []string, uid string) ([]aliasPlace, error) {
	var out []aliasPlace
	for _, id := range cals {
		g, err := l.cachedRows(ctx, id, uid)
		if err != nil {
			return nil, err
		}
		if len(g.Rows) > 0 {
			out = append(out, aliasPlace{id, heldIn(g)})
		}
	}
	return out, nil
}

// protonPlaces are the account's normal calendars that hold rows of uid, read
// from Proton. One that cannot be read is an error.
func (l *Local) protonPlaces(ctx context.Context, account, uid string) ([]aliasPlace, error) {
	var out []aliasPlace
	err := l.aliasCall(ctx, account, func(ctx context.Context, c *api.Client, _ store.Account) error {
		out = nil // withSession may run it again
		cals, err := calendar.List(ctx, c)
		if err != nil {
			return err
		}
		for _, cal := range cals {
			if cal.Type != calendar.Normal {
				continue
			}
			rows, err := events.ListByUID(ctx, c, cal.ID, uid)
			if err != nil {
				return err
			}
			var held aliasHeld
			for _, r := range rows {
				if r.UID == uid {
					held.add(r.RecurrenceID)
				}
			}
			if !held.empty() {
				out = append(out, aliasPlace{cal.ID, held})
			}
		}
		return nil
	})
	return out, err
}

// settleAlias makes the record of the event uid, none of whose rows pcb saw
// (Adding), what Proton holds of it, once no email is left to write it
// again: a version whose row is there landed, the others are dropped, and
// the record with them when none is left.
func (l *Local) settleAlias(ctx context.Context, account, uid string) error {
	log, err := l.loadAliases()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(log.Events, func(ev store.AliasEvent) bool { return ev.UID == uid })
	if i < 0 || !log.Events[i].Adding() {
		return nil
	}
	ev := cloneAliasEvent(log.Events[i])
	ev.Tries, ev.Since, ev.NextTry = 0, time.Time{}, time.Time{}
	places, err := l.protonPlaces(ctx, account, uid)
	if err != nil {
		return err
	}
	var held aliasHeld
	if len(places) > 0 {
		at := max(0, slices.IndexFunc(places, func(p aliasPlace) bool { return p.calID == ev.CalendarID }))
		ev.CalendarID, held = places[at].calID, places[at].held
	}
	if ev.Series != nil && held.series {
		ev.Series.Pending = false
	} else {
		ev.Series, ev.Digest, ev.ChangedAt = nil, "", time.Time{}
	}
	for rid, v := range ev.Dates {
		if v.Pending = false; held.dates[rid] {
			ev.Dates[rid] = v
		} else {
			delete(ev.Dates, rid)
		}
	}
	return l.updateAliases(ctx, func(log *store.AliasLog) {
		if ev.Series == nil && len(ev.Dates) == 0 {
			log.Events = slices.DeleteFunc(log.Events, func(x store.AliasEvent) bool { return x.UID == uid })
			return
		}
		keepAliasEvent(log, ev, ev.CalendarID)
	})
}

// aliasRows begins a write in calID and reads uid's rows again. A row whose
// key packet changed refuses it, as any write that sends parts (preparePut).
func (l *Local) aliasRows(ctx context.Context, calID, uid string) (*write, cache.Group, error) {
	w, err := l.beginWrite(ctx, calID)
	if err != nil {
		return nil, cache.Group{}, err
	}
	g, _, err := l.refreshRows(ctx, w, uid)
	if err == nil {
		err = l.trustedRows(ctx, w, g)
	}
	if err != nil {
		w.unlock()
		return nil, cache.Group{}, err
	}
	return w, g, nil
}

// trustedRows refuses the write of an alias's event one of whose rows g, read
// again, has another key packet than pcb first stored.
func (l *Local) trustedRows(ctx context.Context, w *write, g cache.Group) error {
	pins, err := l.pinned(ctx, w, storedIDs(g))
	if err != nil {
		return err
	}
	fresh := make([]events.Row, len(g.Rows))
	for i, r := range g.Rows {
		fresh[i] = events.Row{ID: r.ID, Raw: r.Raw}
	}
	if row, field := changedPackets(pins, fresh); row != "" {
		w.log.Warn("refusing an alias invitation's write: a row's key packet changed since pcb first stored it", "calendar", w.calID, "row", row, "field", field)
		return refusal(refused(RefuseUntrustedKey, "a key packet of the event changed since pcb read it"))
	}
	return nil
}

// aliasCalendars are the calendars of the account that may hold an
// invitation: the normal ones, in the cache's order.
func (l *Local) aliasCalendars(ctx context.Context) ([]string, error) {
	var out []string
	err := l.onWriter(func(db *cache.Cache, _ *served) error {
		cals, err := db.Calendars(ctx)
		for _, c := range cals {
			if calendar.ParseType(c.Type) == calendar.Normal {
				out = append(out, c.ID)
			}
		}
		return l.cacheFail(err)
	})
	return out, err
}

// cachedRows are uid's rows in calID as the last pass left them.
func (l *Local) cachedRows(ctx context.Context, calID, uid string) (cache.Group, error) {
	var g cache.Group
	err := l.onWriter(func(db *cache.Cache, _ *served) error {
		return l.cacheFail(db.Snapshot(ctx, calID, func(v cache.View) error {
			var err error
			g, _, err = v.Group(uid)
			return err
		}))
	})
	return g, err
}

// aliasTarget is the calendar of cals a new event goes to: the account's
// default one, else the first, that pcb may write to.
func (l *Local) aliasTarget(ctx context.Context, cals []string) (string, error) {
	var def string
	err := l.withSession(ctx, func(ctx context.Context, c *api.Client, _ store.Account) error {
		s, err := calendar.UserSettings(ctx, c)
		def = s.DefaultCalendarID
		return err
	})
	if err != nil {
		return "", err
	}
	if i := slices.Index(cals, def); i > 0 {
		cals = slices.Insert(slices.Delete(slices.Clone(cals), i, i+1), 0, def)
	}
	for _, id := range cals {
		if err := l.ensureKeys(ctx, map[string]calendar.Type{id: calendar.Normal}); err != nil {
			return "", err
		}
		if ck := l.r.calKeys(id); ck != nil && ck.gate == calendar.GateOpen {
			return id, nil
		}
	}
	return "", blocked("no calendar pcb may write to for an alias invitation", "pcb calendar list shows why")
}

// restoreAlias puts back the single dates of ev that Proton deleted by
// itself when the organizer renumbered the series (§5.2). The cache, which
// the pass just refreshed, says whether one is missing; the plan is made on
// rows read again. The first check after RestoreUntil is the last: pcb may
// have been away until then.
//
// A try that failed is made again after the answers' delays, but one whose
// error is noFailure: the end of Serve or of the reading's budget cut it.
func (l *Local) restoreAlias(ctx context.Context, noFailure func(error) bool, ev store.AliasEvent) error {
	last := !l.o.Now().Before(ev.RestoreUntil)
	save := func() error {
		if last {
			ev.RestoreUntil = time.Time{}
		}
		return l.updateAliases(ctx, func(log *store.AliasLog) { keepAliasEvent(log, ev, ev.CalendarID) })
	}
	fail := func(err error) error {
		if noFailure(err) {
			return err
		}
		now := l.o.Now()
		_, refused := errors.AsType[*WriteRefusal](err)
		putOff(&ev, now, err)
		last = refused || givenUp(ev.Tries, ev.Since, now) // for good
		return errors.Join(err, save())
	}
	cached, err := l.cachedRows(ctx, ev.CalendarID, ev.UID)
	if err != nil {
		return err
	}
	missing := missingDates(ev, heldIn(cached))
	if len(missing) > 0 { // one the cache shows in another calendar is not
		cals, err := l.aliasCalendars(ctx)
		if err != nil {
			return err
		}
		places, err := l.cachedPlaces(ctx, cals, ev.UID)
		if err != nil {
			return err
		}
		away := elsewhereThan(ev.CalendarID, places, &ev)
		missing = slices.DeleteFunc(missing, func(rid int64) bool { return slices.Contains(away, rid) })
	}
	if len(missing) == 0 {
		if last {
			return save()
		}
		return nil
	}
	own := l.ownAddresses()
	pre, cancel := l.preSendContext(ctx)
	defer cancel()
	w, g, err := l.aliasRows(pre, ev.CalendarID, ev.UID)
	if err != nil {
		return fail(l.unsent(ctx, pre, ev.CalendarID, err))
	}
	defer w.unlock()
	l.lastAnswer(&ev)
	places, err := l.protonPlaces(pre, w.account, ev.UID)
	if err != nil {
		return fail(l.unsent(ctx, pre, ev.CalendarID, err))
	}
	elsewhere := elsewhereThan(ev.CalendarID, places, &ev)
	var ap aliasPlan
	p, err := l.plan(w, g, func(g Group, a *calendar.Access) (WritePlan, error) {
		var err error
		ap, err = planAliasRestore(g, *elsewhere.without(&ev), writeDefaults(pre, a, l.o.Now(), own, false, false))
		return ap.Write, err
	})
	if err == nil && len(p.Ops) > 0 {
		if err := l.sendable(pre); err != nil {
			return fail(l.unsent(ctx, pre, w.calID, err))
		}
		if !l.aliasesOn() {
			return errAliasWaits
		}
		// The record before the write (ap.Before) is ev, saved already.
		err = l.execute(ctx, w, ev.UID, g, p, false)
	}
	if err != nil {
		return fail(err)
	}
	elsewhere.keep(&ap.Event, ev)
	ev = ap.Event
	ev.Tries, ev.Since, ev.NextTry = 0, time.Time{}, time.Time{}
	return save()
}

// missingDates are the dates the record ev keeps that have, which holds its
// series, lacks; none without the series.
func missingDates(ev store.AliasEvent, have aliasHeld) []int64 {
	var out []int64
	for rid, v := range ev.Dates {
		if have.series && !have.dates[rid] && (len(v.ICS) > 0 || v.Cancelled) && !slices.Contains(ev.DeletedDates, rid) {
			out = append(out, rid)
		}
	}
	return out
}
