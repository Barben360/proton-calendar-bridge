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
// the Retries, for an earlier email of its event or for the hourly limit.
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
		return store.ActivityAliasIgnored, l.aliasDone(ctx, e, l.aliasEntry(f.ICS, store.ActivityAliasIgnored, reason), nil)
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
	w, g, err := l.openAlias(pre, m.UID, rec)
	if why, ok := errors.AsType[aliasIgnored](err); ok {
		return ignored(why.Reason)
	}
	if err != nil {
		return "", l.unsent(ctx, pre, "", err)
	}
	defer w.unlock()
	var ap aliasPlan
	p, err := l.plan(w, g, func(g Group, a *calendar.Access) (WritePlan, error) {
		var err error
		ap, err = planAliasMail(g, rec, m, first, writeDefaults(pre, a, l.o.Now(), own, false))
		return ap.Write, err
	})
	if err != nil {
		return "", err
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
	var entry *store.ActivityEntry
	if kind != "" {
		entry = l.aliasEntry(f.ICS, kind, ap.Reason)
	}
	return kind, l.aliasDone(ctx, e, entry, func(log *store.AliasLog) {
		keepAliasEvent(log, ap.Event, w.calID)
		if isNew {
			log.Added = append(log.Added, l.o.Now())
		}
	})
}

// aliasDone records that the email e is dealt with: fn's change of the log,
// when set, then the activity entry, when there is one.
func (l *Local) aliasDone(ctx context.Context, e store.AliasRetry, entry *store.ActivityEntry, fn func(*store.AliasLog)) error {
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
	if err != nil || entry == nil {
		return err
	}
	err = l.updateAnswers(ctx, func(log *store.AnswerLog) error {
		log.Activity = append(log.Activity, *entry)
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
			e.Title, e.Counterparty = ical.UnescapeText(title.Value), calAddress(organizer.Value)
			break
		}
	}
	return e
}

// keepAliasEvent makes ev, in the calendar calID, the record of its event;
// one without UID is none.
func keepAliasEvent(log *store.AliasLog, ev store.AliasEvent, calID string) {
	if ev.UID == "" {
		return
	}
	ev.CalendarID = calID
	if i := slices.IndexFunc(log.Events, func(x store.AliasEvent) bool { return x.UID == ev.UID }); i >= 0 {
		log.Events[i] = ev
		return
	}
	log.Events = append(log.Events, ev)
}

// openAlias begins a write in the calendar that holds the event uid, whose
// record is rec (nil: none), and returns its rows, read again from Proton:
// the record's calendar, else another one that holds it (the person moved
// it, or had it already). When none does, the record's again, or the one a
// new event goes to if the record has none left.
func (l *Local) openAlias(ctx context.Context, uid string, rec *store.AliasEvent) (*write, cache.Group, error) {
	cals, err := l.aliasCalendars(ctx)
	if err != nil {
		return nil, cache.Group{}, err
	}
	home := ""
	if rec != nil && slices.Contains(cals, rec.CalendarID) {
		home = rec.CalendarID
	} else if home, err = l.aliasTarget(ctx, cals); err != nil {
		return nil, cache.Group{}, err
	}
	w, g, err := l.aliasRows(ctx, home, uid)
	if err != nil || holdsAlias(g, rec) {
		return w, g, err
	}
	for _, id := range cals {
		cached, err := l.cachedRows(ctx, id, uid)
		if err != nil {
			w.unlock()
			return nil, cache.Group{}, err
		}
		if id == home || !holdsAlias(cached, rec) {
			continue
		}
		w.unlock() // one calendar's lock at a time
		other, there, err := l.aliasRows(ctx, id, uid)
		switch {
		case rec == nil && errors.Is(err, ErrNotWritable):
			return nil, cache.Group{}, aliasIgnored{reasonAliasThere}
		case err != nil:
			return nil, cache.Group{}, err
		case holdsAlias(there, rec):
			return other, there, nil
		}
		other.unlock() // gone since the pass
		if w, g, err = l.aliasRows(ctx, home, uid); err != nil {
			return nil, cache.Group{}, err
		}
	}
	return w, g, nil
}

// holdsAlias reports whether g holds the event of rec (nil: any): its
// series' row once the record saw one, else any row.
func holdsAlias(g cache.Group, rec *store.AliasEvent) bool {
	if rec == nil || rec.Series == nil || rec.Series.Pending {
		return len(g.Rows) > 0
	}
	return slices.ContainsFunc(g.Rows, func(r cache.StoredRow) bool { return r.RecurrenceID == nil })
}

// aliasRows begins a write in calID and reads uid's rows again. A row whose
// key packet changed refuses it, as any write that sends parts (preparePut).
func (l *Local) aliasRows(ctx context.Context, calID, uid string) (*write, cache.Group, error) {
	w, err := l.beginWrite(ctx, calID)
	if err != nil {
		return nil, cache.Group{}, err
	}
	g, _, err := l.refreshRows(ctx, w, uid)
	var pins map[string]cache.Pin
	if err == nil {
		pins, err = l.pinned(ctx, w, storedIDs(g))
	}
	if err == nil {
		fresh := make([]events.Row, len(g.Rows))
		for i, r := range g.Rows {
			fresh[i] = events.Row{ID: r.ID, Raw: r.Raw}
		}
		if row, field := changedPackets(pins, fresh); row != "" {
			w.log.Warn("refusing an alias invitation's write: a row's key packet changed since pcb first stored it", "calendar", calID, "row", row, "field", field)
			err = refusal(refused(RefuseUntrustedKey, "a key packet of the event changed since pcb read it"))
		}
	}
	if err != nil {
		w.unlock()
		return nil, cache.Group{}, err
	}
	return w, g, nil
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
func (l *Local) restoreAlias(ctx context.Context, ev store.AliasEvent) error {
	last := !l.o.Now().Before(ev.RestoreUntil)
	save := func() error {
		if last {
			ev.RestoreUntil = time.Time{}
		}
		return l.updateAliases(ctx, func(log *store.AliasLog) { keepAliasEvent(log, ev, ev.CalendarID) })
	}
	fail := func(err error) error {
		_, refused := errors.AsType[*WriteRefusal](err)
		if refused || !l.o.Now().Before(ev.RestoreUntil.Add(aliasGiveUp)) {
			last = true // for good
			return errors.Join(err, save())
		}
		return err
	}
	cached, err := l.cachedRows(ctx, ev.CalendarID, ev.UID)
	if err != nil {
		return err
	}
	if !missesDate(cached, ev) {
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
	var ap aliasPlan
	p, err := l.plan(w, g, func(g Group, a *calendar.Access) (WritePlan, error) {
		var err error
		ap, err = planAliasRestore(g, ev, writeDefaults(pre, a, l.o.Now(), own, false))
		return ap.Write, err
	})
	if err == nil && len(p.Ops) > 0 {
		if err := l.sendable(pre); err != nil {
			return l.unsent(ctx, pre, w.calID, err)
		}
		// The record before the write (ap.Before) is ev, saved already.
		err = l.execute(ctx, w, ev.UID, g, p, false)
	}
	if err != nil {
		return fail(err)
	}
	ev = ap.Event
	return save()
}

// missesDate reports whether g, which holds the series of ev, lacks one of
// the dates its record keeps.
func missesDate(g cache.Group, ev store.AliasEvent) bool {
	have := map[int64]bool{}
	series := false
	for _, r := range g.Rows {
		if r.RecurrenceID == nil {
			series = true
		} else {
			have[*r.RecurrenceID] = true
		}
	}
	for rid, v := range ev.Dates {
		if series && !have[rid] && (len(v.ICS) > 0 || v.Cancelled) && !slices.Contains(ev.DeletedDates, rid) {
			return true
		}
	}
	return false
}
