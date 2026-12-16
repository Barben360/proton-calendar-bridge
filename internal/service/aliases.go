package service

// Reading the invitations forwarded from an alias after a sync pass (design
// 2026-12-16-alias-invitations §4.1, §5.2): which emails, in which order,
// and when one is tried again. aliasapply.go applies one email.
//
// aliases.sealed says at any time what is left to do, so that a reading cut
// short, or pcb stopped, loses nothing: an email is handled, or among the
// Retries, or else received after the Position, from where it is listed
// again.

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

const (
	// aliasListEvery is how often, at most, the mailbox is listed.
	aliasListEvery = time.Minute
	// aliasReadBudget bounds a reading: with the read back of a write it
	// cuts, which goes on, a minute.
	aliasReadBudget = time.Minute - readBackTimeout
	// aliasFirstReading is how far back the first reading looks, and
	// aliasOverlap how far before the position the next ones do.
	aliasFirstReading = 30 * 24 * time.Hour
	aliasOverlap      = 10 * time.Minute
	// aliasHoldTries is how many times an email that cannot be read stops
	// the reading, before the later ones go on without it.
	aliasHoldTries = 4
	// aliasGiveUp is how long after its first failure an email is tried.
	aliasGiveUp = 7 * 24 * time.Hour
	// aliasKeep is how long an event's record outlives its last occurrence.
	aliasKeep = 30 * 24 * time.Hour
)

// aliasReading is one reading of the alias invitations.
type aliasReading struct {
	l     *Local
	serve context.Context // the pass's: its end is Serve's, never a failure
	// account is the one served.
	account string
	// listed says the mailbox was asked for its list, unread why an email
	// or the list could not be read (nil: all were).
	listed bool
	unread error
	wait   time.Duration // how long Proton asked to wait, which ends the reading
}

// readAliases reads the invitations forwarded from an alias, while the
// account's switch is on: first the emails to try again that are due, then,
// at most once a minute, the new ones, oldest first, then the dates Proton
// deleted by itself. It never fails the pass: what went wrong is in the log,
// in aliases.sealed and in Health.
func (l *Local) readAliases(ctx context.Context, v *live) {
	st, err := store.LoadState(l.o.Dirs.State)
	if err != nil {
		return
	}
	now := l.o.Now()
	v.mu.Lock()
	if !st.Aliases {
		v.aliasesFailing = nil
	}
	due := !now.Before(v.aliasesAt.Add(aliasListEvery)) // zero: never
	waits := now.Before(v.aliasesWait)
	v.mu.Unlock()
	if !st.Aliases || waits {
		return
	}
	r := &aliasReading{l: l, serve: ctx}
	ctx, cancel := l.aliasContext(ctx)
	defer cancel()
	err = serveGuarded(l.serveLog(), "reading the alias invitations", func() error { return r.run(ctx, due) })
	if err != nil && !r.stopping() {
		l.serveLog().Warn("the alias invitations could not be read", "error_class", errorClass(err), "cause", answerCause(err), "error", unclassified(err))
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if r.listed {
		v.aliasesAt = now
	}
	if r.wait > 0 {
		v.aliasesWait = l.o.Now().Add(r.wait)
	}
	switch {
	case r.unread != nil && v.aliasesFailing == nil:
		v.aliasesFailing = &now
	case r.unread == nil && r.listed:
		v.aliasesFailing = nil
	}
}

// aliasContext is ctx, ended once the reading's budget is spent. It has no
// deadline, as preSendContext.
func (l *Local) aliasContext(ctx context.Context) (context.Context, func()) {
	after := l.o.AfterFunc
	if l.aliasAfter != nil {
		after = l.aliasAfter
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := after(aliasReadBudget, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// run is the reading; list says the mailbox may be listed. An error is
// aliases.sealed that cannot be read or written: nothing can go on.
func (r *aliasReading) run(ctx context.Context, list bool) error {
	err := r.l.onWriter(func(_ *cache.Cache, s *served) error { r.account = s.account; return nil })
	if err != nil {
		return err
	}
	if err := r.retry(ctx); err != nil {
		return err
	}
	if list {
		if err := r.list(ctx); err != nil {
			return err
		}
	}
	return r.restore(ctx)
}

// ended reports whether the reading stops here: its time is spent, Serve
// ends or Proton asked to wait.
func (r *aliasReading) ended(ctx context.Context) bool { return ctx.Err() != nil || r.wait > 0 }

// stopping reports whether Serve ends: what it cuts did not fail.
func (r *aliasReading) stopping() bool { return r.serve.Err() != nil }

// retry tries the emails of Retries that are due, oldest first. One whose
// event has an earlier email there waits for it, whatever its own time.
func (r *aliasReading) retry(ctx context.Context) error {
	log, err := r.l.loadAliases()
	if err != nil {
		return err
	}
	for _, e := range slices.Clone(log.Retries) {
		if r.ended(ctx) {
			return nil
		}
		// Read again: what came before may have changed it.
		if log, err = r.l.loadAliases(); err != nil {
			return err
		}
		now := r.l.o.Now()
		if now.Before(e.NextTry) || heldBack(log, e.UID, e.MessageID) || e.OverLimit && aliasLimit(log.Added, now) > 0 {
			continue
		}
		unread, err := r.handle(ctx, e)
		if err != nil {
			return err
		}
		if unread != nil {
			if err := r.failed(ctx, e, unread, r.l.aliasEntry(nil, store.ActivityAliasIgnored, reasonAliasUnreadable)); err != nil {
				return err
			}
		}
	}
	return nil
}

// list reads the emails received since the position. One that cannot be read
// stops it there, as its event is not known, and the position stays: the
// later ones wait for its next try, aliasHoldTries times.
func (r *aliasReading) list(ctx context.Context) error {
	log, err := r.l.loadAliases()
	if err != nil || r.ended(ctx) {
		return err
	}
	now := r.l.o.Now()
	if log.Stopped.MessageID != "" && now.Before(log.Stopped.NextTry) {
		return nil
	}
	first, begin := log.Position.IsZero(), log.Position.Add(-aliasOverlap)
	if first {
		begin = now.Add(-aliasFirstReading)
	}
	r.listed = true
	var (
		emails []mail.Listed
		last   time.Time
	)
	err = r.l.aliasCall(ctx, r.account, func(ctx context.Context, c *api.Client, _ store.Account) (err error) {
		emails, last, err = mail.ListForwarded(ctx, c, begin)
		return err
	})
	if err != nil {
		if !r.stopping() {
			r.noteUnread(err)
			r.l.serveLog().Warn("the mailbox could not be listed for the alias invitations", "error_class", errorClass(err), "cause", answerCause(err), "error", unclassified(err))
		}
		return nil
	}
	known := map[string]bool{} // an email listed twice counts once
	for id := range log.Handled {
		known[id] = true
	}
	for _, e := range log.Retries {
		known[e.MessageID] = true
	}
	for _, m := range emails {
		if known[m.ID] {
			continue
		}
		if r.ended(ctx) {
			return nil
		}
		known[m.ID] = true
		e := store.AliasRetry{MessageID: m.ID, Time: m.Time, First: first}
		if m.ID == log.Stopped.MessageID {
			e = log.Stopped
		}
		unread, err := r.handle(ctx, e)
		if err != nil {
			return err
		}
		if unread == nil {
			continue
		}
		if e.Attempts+1 < aliasHoldTries {
			return r.stopAt(ctx, e, unread)
		}
		if err := r.failed(ctx, e, unread, nil); err != nil {
			return err
		}
	}
	if r.stopping() {
		return nil // the last email may not be recorded
	}
	return r.finish(ctx, last)
}

// handle reads the email e and applies it. unread is why it could not be
// read, when a later try may: nothing is recorded then.
func (r *aliasReading) handle(ctx context.Context, e store.AliasRetry) (unread, err error) {
	f, err := r.l.readForwarded(ctx, r.account, e.MessageID)
	switch {
	case errors.Is(err, mail.ErrMessageGone):
		return nil, r.l.aliasDone(ctx, e, nil, nil)
	case errors.Is(err, mail.ErrUnusable):
		return nil, r.l.aliasDone(ctx, e, r.l.aliasEntry(nil, store.ActivityAliasIgnored, reasonAliasUnreadable), nil)
	case err != nil:
		if ctx.Err() == nil {
			r.noteUnread(err)
		}
		return err, nil
	}
	err = serveGuarded(r.l.serveLog(), "an alias invitation", func() error {
		_, err := r.l.applyAliasMail(ctx, f, e.First)
		return err
	})
	if err == nil || errors.Is(err, errAliasWaits) {
		return nil, nil
	}
	return nil, r.failed(ctx, e, err, r.l.aliasEntry(f.ICS, store.ActivityAliasIgnored, reasonAliasRefused))
}

func (r *aliasReading) noteUnread(err error) {
	r.unread = err
	r.wait = max(r.wait, ProtonRetryAfter(err))
}

// failed records that the try of e failed by cause: it is tried again after
// the answers' delays, or Proton's Retry-After if longer. It is given up,
// with the activity over, when Proton or pcb refuses the change for good or
// aliasGiveUp passed. A try that Serve's end cut is none.
func (r *aliasReading) failed(ctx context.Context, e store.AliasRetry, cause error, over *store.ActivityEntry) error {
	if r.stopping() {
		return nil
	}
	log, err := r.l.loadAliases()
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(log.Retries, func(x store.AliasRetry) bool { return x.MessageID == e.MessageID }); i >= 0 {
		e = log.Retries[i] // as applyAliasMail left it
	}
	asked := ProtonRetryAfter(cause)
	r.wait = max(r.wait, asked)
	now := r.l.o.Now()
	if e.Since.IsZero() {
		e.Since = now
	}
	refused, isRefusal := errors.AsType[*WriteRefusal](cause)
	if isRefusal {
		r.l.serveLog().Warn("an alias invitation is refused", "condition", refused.Code)
	} else {
		r.l.serveLog().Warn("an alias invitation could not be handled", "attempt", e.Attempts+1, "error_class", errorClass(cause), "cause", answerCause(cause), "error", unclassified(cause))
	}
	if isRefusal || now.Sub(e.Since) >= aliasGiveUp {
		return r.l.aliasDone(ctx, e, over, nil)
	}
	return r.l.updateAliases(ctx, func(log *store.AliasLog) {
		x := queued(log, e)
		x.Attempts, x.Since, x.OverLimit = e.Attempts+1, e.Since, false
		x.NextTry = now.Add(max(answerBackoff(e.Attempts), asked))
	})
}

// stopAt records that the reading stops at e, which could not be read.
func (r *aliasReading) stopAt(ctx context.Context, e store.AliasRetry, cause error) error {
	if r.stopping() {
		return nil
	}
	now := r.l.o.Now()
	r.l.serveLog().Warn("a forwarded email could not be read: the later ones wait", "attempt", e.Attempts+1, "error_class", errorClass(cause), "cause", answerCause(cause), "error", unclassified(cause))
	if e.Since.IsZero() {
		e.Since = now
	}
	e.NextTry = now.Add(max(answerBackoff(e.Attempts), ProtonRetryAfter(cause)))
	e.Attempts++
	return r.l.updateAliases(ctx, func(log *store.AliasLog) { log.Stopped = e })
}

// finish moves the position to last once every email listed is handled or in
// Retries, and drops what is no longer needed.
func (r *aliasReading) finish(ctx context.Context, last time.Time) error {
	log, err := r.l.loadAliases()
	if err != nil {
		return err
	}
	unwritten := map[string]bool{}
	for _, ev := range log.Events {
		if !ev.Adding() || retried(log, ev.UID) {
			continue
		}
		// Its email is done with, refused or ignored. Rows mean a write that
		// landed unseen: the record stays with them.
		g, err := r.l.cachedRows(ctx, ev.CalendarID, ev.UID)
		if err != nil {
			return nil //nolint:nilerr // the cache says nothing now: the next reading finishes
		}
		unwritten[ev.UID] = len(g.Rows) == 0
	}
	now := r.l.o.Now()
	if !trimAliases(&log, last, now, unwritten) {
		return nil
	}
	return r.l.updateAliases(ctx, func(log *store.AliasLog) { trimAliases(log, last, now, unwritten) })
}

// trimAliases is finish on log; unwritten are the events to forget. It
// reports whether it changed log.
func trimAliases(log *store.AliasLog, last, now time.Time, unwritten map[string]bool) bool {
	size := func() int { return len(log.Handled) + len(log.Added) + len(log.Events) }
	before, changed := size(), log.Stopped.MessageID != ""
	log.Stopped = store.AliasRetry{}
	// An empty listing gives its begin, which is before the position.
	if last = last.Truncate(time.Second); last.After(log.Position) {
		log.Position, changed = last, true
	}
	maps.DeleteFunc(log.Handled, func(_ string, at time.Time) bool { return at.Before(log.Position.Add(-aliasOverlap)) })
	log.Added = slices.DeleteFunc(log.Added, func(at time.Time) bool { return !now.Before(at.Add(aliasLimitWindow)) })
	log.Events = slices.DeleteFunc(log.Events, func(ev store.AliasEvent) bool {
		over := !ev.Ends.IsZero() && !now.Before(ev.Ends.Add(aliasKeep))
		return unwritten[ev.UID] || over && !retried(*log, ev.UID)
	})
	return changed || size() != before
}

// restore puts back the dates Proton deleted by itself (restoreAlias), of
// each event whose series an email changed a short time ago. An event with
// an email to try again waits for it: its record is not up to date.
func (r *aliasReading) restore(ctx context.Context) error {
	log, err := r.l.loadAliases()
	if err != nil {
		return err
	}
	for _, ev := range log.Events {
		if ev.RestoreUntil.IsZero() || ev.Deleted || retried(log, ev.UID) {
			continue
		}
		if r.ended(ctx) {
			return nil
		}
		err := serveGuarded(r.l.serveLog(), "an alias invitation's dates", func() error { return r.l.restoreAlias(ctx, ev) })
		if err != nil && !r.stopping() {
			r.wait = max(r.wait, ProtonRetryAfter(err))
			r.l.serveLog().Warn("the dates of an alias invitation could not be put back", "calendar", ev.CalendarID, "error_class", errorClass(err), "cause", answerCause(err), "error", unclassified(err))
		}
	}
	return nil
}

// queued is the entry of the email e in log's Retries, added in its place
// when it has none: they are kept oldest first.
func queued(log *store.AliasLog, e store.AliasRetry) *store.AliasRetry {
	i := slices.IndexFunc(log.Retries, func(x store.AliasRetry) bool { return x.MessageID == e.MessageID })
	if i < 0 {
		if i = slices.IndexFunc(log.Retries, func(x store.AliasRetry) bool { return x.Time.After(e.Time) }); i < 0 {
			i = len(log.Retries)
		}
		log.Retries = slices.Insert(log.Retries, i, e)
	}
	if log.Stopped.MessageID == e.MessageID {
		log.Stopped = store.AliasRetry{}
	}
	return &log.Retries[i]
}

// heldBack reports whether an email of the event uid older than id is still
// to be tried: id waits for it.
func heldBack(log store.AliasLog, uid, id string) bool {
	if uid == "" {
		return false // never read: not known
	}
	for _, x := range log.Retries {
		if x.MessageID == id {
			return false
		}
		if x.UID == uid {
			return true
		}
	}
	return false
}

// retried reports whether an email of the event uid is to be tried again.
func retried(log store.AliasLog, uid string) bool {
	return slices.ContainsFunc(log.Retries, func(x store.AliasRetry) bool { return x.UID == uid })
}

// loadAliases is the aliases' log.
func (l *Local) loadAliases() (store.AliasLog, error) {
	log, err := l.aliases.Load()
	if err != nil {
		return log, storeError(err, l.keyFile())
	}
	return log, nil
}

// updateAliases runs fn on the aliases' log, as updateAnswers does on the
// answers': even when ctx is cancelled, and only during Serve.
func (l *Local) updateAliases(ctx context.Context, fn func(*store.AliasLog)) error {
	if err := l.fault("aliases"); err != nil {
		return storeError(err, l.keyFile())
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answersLogTimeout)
	defer cancel()
	return l.onWriter(func(*cache.Cache, *served) error {
		err := l.aliases.Update(ctx, func(log *store.AliasLog) error { fn(log); return nil })
		if err != nil {
			return storeError(err, l.keyFile())
		}
		return nil
	})
}

// aliasCall runs op on the session of account (Serve's).
func (l *Local) aliasCall(ctx context.Context, account string, op func(context.Context, *api.Client, store.Account) error) error {
	return l.withSession(ctx, func(ctx context.Context, c *api.Client, acc store.Account) error {
		if acc.ID != account {
			return otherAccount()
		}
		return op(ctx, c, acc)
	})
}

// readForwarded reads the email id. Its errors are mail.ErrMessageGone and
// mail.ErrUnusable, or one a later try may cure.
func (l *Local) readForwarded(ctx context.Context, account, id string) (mail.Forwarded, error) {
	if err := l.ensureKeys(ctx, nil); err != nil {
		return mail.Forwarded{}, err
	}
	var (
		f     mail.Forwarded
		final error // not withSession's to map
	)
	err := l.aliasCall(ctx, account, func(ctx context.Context, c *api.Client, acc store.Account) error {
		_, ks := l.r.acquire()
		defer l.r.release(ks)
		if ks == nil || ks.account != acc.ID {
			return errKeysDropped()
		}
		var err error
		if f, err = mail.ReadForwarded(ctx, c, id, ks.u.AddrKRs); errors.Is(err, mail.ErrNoKey) {
			// Maybe an address added since the keys were unlocked.
			user, addrs, ferr := keys.Fetch(ctx, c)
			if ferr != nil {
				return ferr
			}
			if u, uerr := keys.Unlock(user, addrs, acc.KeyPass); uerr == nil {
				defer u.Close()
				f, err = mail.ReadForwarded(ctx, c, id, u.AddrKRs)
			}
		}
		final = nil
		if errors.Is(err, mail.ErrMessageGone) || errors.Is(err, mail.ErrUnusable) {
			final, err = err, nil
		}
		return err
	})
	if err != nil {
		return mail.Forwarded{}, err
	}
	return f, final
}
