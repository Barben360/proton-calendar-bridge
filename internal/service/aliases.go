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
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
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
	// A try is given up aliasGiveUp after its first failure, and not before
	// aliasMinTries of them (givenUp): pcb may have been away meanwhile.
	aliasGiveUp   = 7 * 24 * time.Hour
	aliasMinTries = 6
	// aliasKeep is how long an event's record outlives its last occurrence.
	aliasKeep = 30 * 24 * time.Hour
)

// aliasReading is one reading of the alias invitations.
type aliasReading struct {
	l     *Local
	serve context.Context // the pass's: its end is Serve's, never a failure
	// account is the one served.
	account string
	// listed says the mailbox was asked for its list, and that the budget did
	// not cut that; unread why an email or the list could not be read (nil: all
	// were).
	listed bool
	unread error
	more   bool          // the listing is to go on, at the next pass
	tried  int           // the emails dealt with so far, the current one included, and the events to settle or restore
	wait   time.Duration // how long Proton asked to wait, which ends the reading
}

// readAliases reads the invitations forwarded from an alias, while the
// account's switch is on: first the emails to try again that are due, then,
// at most once a minute, the new ones, oldest first, then the dates Proton
// deleted by itself. It never fails the pass: what went wrong is in the log,
// in aliases.sealed and in Health, which counts an error of the reading, such
// as aliases.sealed that cannot be opened, as mail that cannot be read, and
// says which of the two the last one was.
func (l *Local) readAliases(ctx context.Context, v *live) {
	on, now := l.aliasesOn(), l.o.Now()
	v.mu.Lock()
	if !on {
		v.aliasesFailing = nil
	}
	due := !now.Before(v.aliasesAt.Add(aliasListEvery)) // zero: never
	waits := now.Before(v.aliasesWait)
	v.mu.Unlock()
	if !on || waits {
		return
	}
	r := &aliasReading{l: l, serve: ctx}
	ctx, cancel := l.aliasContext(ctx)
	defer cancel()
	err := serveGuarded(l.serveLog(), "reading the alias invitations", func() error { return r.run(ctx, due) })
	failed, fix := r.unread, ""
	if err != nil && !r.stopping() {
		failed = err
		if file, ok := errors.AsType[*aliasFileError](err); ok {
			fix = file.fix
		}
		l.serveLog().Warn("the alias invitations could not be read", "error_class", errorClass(err), "cause", answerCause(err), "error", unclassified(err))
	}
	log, err := l.loadAliases()
	stopped := err != nil || log.Stopped.MessageID != ""
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case r.more:
		v.aliasesAt = time.Time{}
	case r.listed:
		v.aliasesAt = now
	}
	if r.wait > 0 {
		v.aliasesWait = l.o.Now().Add(r.wait)
	}
	switch {
	case failed != nil && v.aliasesFailing == nil:
		v.aliasesFailing = &now
	case failed == nil && r.listed && !stopped:
		v.aliasesFailing = nil
	}
	// A reading without failure that listed nothing says nothing new, unless an
	// email that could not be read waits for its next try: that is the mail.
	if failed != nil || r.listed || log.Stopped.MessageID != "" {
		v.aliasesFileFix = fix
	}
}

// aliasFileError is a failure to read or write aliases.sealed, as storeError
// maps it. fix is what a person does about it, as the alert says it.
type aliasFileError struct {
	error
	fix string
}

func (e *aliasFileError) Unwrap() error { return e.error }

// aliasFileFail is err, a failure of aliases.sealed, mapped. Its fix is
// storeError's, but for a damaged file, where it names what the logout
// deletes. A missing or foreign key, the other failures storeError answers
// with a logout, fails the pass before any reading.
func (l *Local) aliasFileFail(err error) error {
	mapped := storeError(err, l.keyFile())
	fix := exitcode.HintOf(mapped)
	switch {
	case errors.Is(err, seal.ErrCorrupt):
		fix = aliasDamagedFix
	case errors.Is(err, context.DeadlineExceeded): // its lock
		fix = "look for a stuck pcb process: it holds the lock of aliases.sealed"
	}
	return &aliasFileError{mapped, fix}
}

const aliasDamagedFix = "the file aliases.sealed is damaged: restore it from a backup, or run pcb logout, pcb login, then pcb account aliases on " +
	"(the logout also turns the answers switch off and deletes the unfinished answers, the activity and what pcb kept of these events)"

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

// aliasesOn is the account's aliases switch (state.json).
func (l *Local) aliasesOn() bool {
	st, err := store.LoadState(l.o.Dirs.State)
	return err == nil && st.Aliases
}

// ended reports whether the reading stops here: its time is spent, Serve
// ends, Proton asked to wait or the switch was turned off.
func (r *aliasReading) ended(ctx context.Context) bool {
	return ctx.Err() != nil || r.wait > 0 || !r.l.aliasesOn()
}

// stopping reports whether Serve ends: what it cuts did not fail.
func (r *aliasReading) stopping() bool { return r.serve.Err() != nil }

// cut reports whether err only says that the budget ended on an email, or on
// an event to settle or restore, after others had taken their part of it: no
// failure of that one, with which the next reading starts again. The first one
// tried had the whole budget, so it did fail: else an email that always takes
// longer would hold the mailbox for ever, unseen. An answer got before the end
// is no cut, nor is a write that may have landed (ErrWriteNotConfirmed). An end
// that comes while the client waits to ask again after a 429 or a 5xx is one,
// as only the cancellation is left to see: that failure counts once it happens
// to the first email of a reading.
func (r *aliasReading) cut(ctx context.Context, err error) bool {
	return r.tried > 1 && spent(ctx, err)
}

// spent reports whether err is the end of ctx, a reading's. The lock of
// aliases.sealed has a time limit of its own, whose error looks the same:
// nothing was saved then, which is a failure.
func spent(ctx context.Context, err error) bool {
	if _, ok := errors.AsType[*aliasFileError](err); ok || ctx.Err() == nil {
		return false
	}
	return errors.Is(err, errCancelled) || errors.Is(err, context.Canceled)
}

// retry tries the emails of Retries that are due, oldest first. One whose
// event has an earlier email there waits for it, whatever its own time. The
// log is read again only after a try: those that wait, maybe by the hundred,
// cost nothing at each pass.
func (r *aliasReading) retry(ctx context.Context) error {
	log, err := r.l.loadAliases()
	if err != nil {
		return err
	}
	for _, e := range slices.Clone(log.Retries) {
		if r.ended(ctx) {
			return nil
		}
		now := r.l.o.Now()
		if now.Before(e.NextTry) || heldBack(log, e.UID, e.MessageID) || e.OverLimit && aliasLimit(log.Added, now) > 0 {
			continue
		}
		if e.Refused != nil {
			r.tried++
			if err := r.refused(ctx, e, now); err != nil {
				return err
			}
		} else {
			unread, err := r.handle(ctx, e)
			if err != nil {
				return err
			}
			if unread != nil {
				if err := r.failed(ctx, e, unread, r.l.unreadable()); err != nil {
					return err
				}
			}
		}
		// That may have let the next ones go, or used the hour's last place.
		if log, err = r.l.loadAliases(); err != nil {
			return err
		}
	}
	return nil
}

// unreadable is the activity of an email that cannot be read.
func (l *Local) unreadable() *store.ActivityEntry {
	return l.aliasEntry(nil, store.ActivityAliasIgnored, reasonAliasUnreadable)
}

// list reads the emails received since the position, one listing call after
// the other while the mailbox has more and the time lasts. The position
// follows each call whose emails are dealt with, so that the next reading
// goes on from there.
func (r *aliasReading) list(ctx context.Context) error {
	log, err := r.l.loadAliases()
	if err != nil || r.ended(ctx) {
		return err
	}
	now := r.l.o.Now()
	if log.Stopped.MessageID != "" && now.Before(log.Stopped.NextTry) {
		return nil
	}
	first, begin := log.Adopting, log.Position.Add(-aliasOverlap)
	switch {
	case !log.Next.IsZero():
		begin = log.Next
	case log.Position.IsZero():
		first, begin = true, now.Add(-aliasFirstReading)
	}
	r.listed = true
	for {
		var (
			emails []mail.Listed
			last   time.Time
			more   bool
		)
		err := r.l.aliasCall(ctx, r.account, func(ctx context.Context, c *api.Client, _ store.Account) (err error) {
			emails, last, more, err = mail.ListForwarded(ctx, c, begin, r.l.o.Now)
			return err
		})
		if err != nil && r.tried > 0 && spent(ctx, err) { // cut, as an email is: no failure, and no news of the mail
			r.more, r.listed = true, false
			return nil
		}
		if err != nil {
			r.more = false // a minute later, not at once
			if !r.stopping() {
				r.noteUnread(err)
				r.l.serveLog().Warn("the mailbox could not be listed for the alias invitations", "error_class", errorClass(err), "cause", answerCause(err), "error", unclassified(err))
			}
			return nil
		}
		r.more = more
		if more && !last.After(begin) {
			last = begin.Add(time.Second) // a whole call within one second: never the same one again
		}
		if done, err := r.take(ctx, emails, first); err != nil || !done {
			return err
		}
		if err := r.finish(ctx, last, more, first); err != nil {
			return err
		}
		if !more || r.ended(ctx) {
			return nil
		}
		begin = last
	}
}

// take deals with the emails listed that are new; done says each one is
// handled or in Retries. One that cannot be read stops the reading there, as
// its event is not known: the later ones wait for its next try,
// aliasHoldTries times. One that the budget cut (cut) stops it too, with
// nothing recorded: it is listed again.
func (r *aliasReading) take(ctx context.Context, emails []mail.Listed, first bool) (done bool, err error) {
	log, err := r.l.loadAliases()
	if err != nil {
		return false, err
	}
	known := map[string]bool{} // an email listed twice counts once
	for id := range log.Handled {
		known[id] = true
	}
	for _, e := range log.Retries {
		known[e.MessageID] = true
	}
	last := "" // the last email tried
	for _, m := range emails {
		if known[m.ID] {
			continue
		}
		if r.ended(ctx) {
			return false, nil
		}
		known[m.ID], last = true, m.ID
		e := store.AliasRetry{MessageID: m.ID, Time: m.Time, First: first}
		if m.ID == log.Stopped.MessageID {
			e = log.Stopped
		}
		unread, err := r.handle(ctx, e)
		if err != nil {
			return false, err
		}
		if unread == nil {
			continue
		}
		if r.cut(ctx, unread) {
			return false, nil
		}
		if e.Attempts+1 < aliasHoldTries {
			return false, r.stopAt(ctx, e, unread)
		}
		if err := r.failed(ctx, e, unread, r.l.unreadable()); err != nil {
			return false, err
		}
	}
	if r.stopping() { // the last email may not be recorded
		return false, nil
	}
	if last == "" || ctx.Err() == nil {
		return true, nil
	}
	// Nor when the budget ended on it: the position never passes an email the
	// log does not hold.
	if log, err = r.l.loadAliases(); err != nil {
		return false, err
	}
	return aliasInLog(log, last), nil
}

// aliasInLog reports whether log holds the email id: handled, to try again or
// the one the reading stops at.
func aliasInLog(log store.AliasLog, id string) bool {
	_, handled := log.Handled[id]
	return handled || log.Stopped.MessageID == id ||
		slices.ContainsFunc(log.Retries, func(x store.AliasRetry) bool { return x.MessageID == id })
}

// handle reads the email e and applies it. unread is why it could not be
// read, when a later try may: nothing is recorded then.
func (r *aliasReading) handle(ctx context.Context, e store.AliasRetry) (unread, err error) {
	r.tried++
	f, err := r.l.readForwarded(ctx, r.account, e.MessageID)
	switch {
	case errors.Is(err, mail.ErrMessageGone):
		return nil, r.l.aliasDone(ctx, e, nil)
	case errors.Is(err, mail.ErrUnusable):
		return nil, r.l.aliasDone(ctx, e, nil, r.l.unreadable())
	case err != nil:
		if !r.stopping() && !r.cut(ctx, err) {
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
// it is givenUp; its event's record then keeps what Proton holds
// (settleAlias). A try that Serve's end or the budget (cut) cut is none: e
// stays due.
func (r *aliasReading) failed(ctx context.Context, e store.AliasRetry, cause error, over *store.ActivityEntry) error {
	if r.stopping() || r.cut(ctx, cause) {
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
	if isRefusal || givenUp(e.Attempts+1, e.Since, now) {
		e.Refused = over
		return r.refused(ctx, e, now)
	}
	return r.later(ctx, e, now, asked)
}

// refused ends the tries of e, whose change is not sent any more, once its
// event's record is settled. While Proton cannot be read for that, e waits
// as after any failure; given up, it ends without (finish tries on). When
// the budget cut that (cut), e stays due, its refusal known.
func (r *aliasReading) refused(ctx context.Context, e store.AliasRetry, now time.Time) error {
	err := r.settle(ctx, e.UID)
	switch {
	case r.cut(ctx, err): // never its last try
		return r.l.updateAliases(ctx, func(log *store.AliasLog) { *queued(log, e) = e })
	case err == nil || givenUp(e.Attempts+1, e.Since, now):
		return r.l.aliasDone(ctx, e, nil, e.Refused)
	case r.stopping():
		return nil
	}
	return r.later(ctx, e, now, ProtonRetryAfter(err))
}

// later makes e wait after one more failure: the answers' delays, or asked
// if longer.
func (r *aliasReading) later(ctx context.Context, e store.AliasRetry, now time.Time, asked time.Duration) error {
	e.NextTry = now.Add(max(answerBackoff(e.Attempts), asked))
	e.Attempts++
	e.OverLimit = false
	return r.l.updateAliases(ctx, func(log *store.AliasLog) { *queued(log, e) = e })
}

// givenUp reports whether what failed tries times since is not to be tried
// again.
func givenUp(tries int, since, now time.Time) bool {
	return now.Sub(since) >= aliasGiveUp && tries >= aliasMinTries
}

// putOff records one more failure of ev: its next try comes after the
// answers' delays, or Proton's Retry-After if longer.
func putOff(ev *store.AliasEvent, now time.Time, cause error) {
	if ev.Since.IsZero() {
		ev.Since = now
	}
	ev.NextTry = now.Add(max(answerBackoff(ev.Tries), ProtonRetryAfter(cause)))
	ev.Tries++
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

// settle is settleAlias, whose failure is logged too, but for a cut.
func (r *aliasReading) settle(ctx context.Context, uid string) error {
	err := r.l.settleAlias(ctx, r.account, uid)
	if err != nil && !r.stopping() && !r.cut(ctx, err) {
		r.wait = max(r.wait, ProtonRetryAfter(err))
		r.l.serveLog().Warn("what Proton holds of an alias invitation could not be read", "error_class", errorClass(err), "cause", answerCause(err), "error", unclassified(err))
	}
	return err
}

// settleLeft settles the events whose email is done with, ignored or deleted
// from the mailbox, and that pcb never saw in Proton. A record that cannot
// be settled is dropped in the end.
func (r *aliasReading) settleLeft(ctx context.Context) error {
	log, err := r.l.loadAliases()
	if err != nil {
		return err
	}
	now := r.l.o.Now()
	for _, ev := range log.Events {
		if !ev.Adding() || retried(log, ev.UID) || now.Before(ev.NextTry) {
			continue
		}
		if r.ended(ctx) {
			return nil
		}
		r.tried++
		err := r.settle(ctx, ev.UID)
		if err == nil || r.stopping() || r.cut(ctx, err) {
			continue
		}
		putOff(&ev, now, err)
		err = r.l.updateAliases(ctx, func(log *store.AliasLog) {
			if givenUp(ev.Tries, ev.Since, now) {
				log.Events = slices.DeleteFunc(log.Events, func(x store.AliasEvent) bool { return x.UID == ev.UID })
				return
			}
			keepAliasEvent(log, ev, ev.CalendarID)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// finish moves the position to last once every email listed is handled or in
// Retries, and drops what is no longer needed. more says the listing goes on
// from last, adopting that it is the first reading's.
func (r *aliasReading) finish(ctx context.Context, last time.Time, more, adopting bool) error {
	if err := r.settleLeft(ctx); err != nil {
		return err
	}
	log, err := r.l.loadAliases()
	if err != nil {
		return err
	}
	now := r.l.o.Now()
	if !trimAliases(&log, last, now, more, adopting) {
		return nil
	}
	return r.l.updateAliases(ctx, func(log *store.AliasLog) { trimAliases(log, last, now, more, adopting) })
}

// trimAliases is finish on log. It reports whether it changed log.
func trimAliases(log *store.AliasLog, last, now time.Time, more, adopting bool) bool {
	size := func() int { return len(log.Handled) + len(log.Added) + len(log.Events) }
	last = last.Truncate(time.Second)
	next := last
	if !more {
		next, adopting = time.Time{}, false
	}
	before, changed := size(), !log.Next.Equal(next) || log.Adopting != adopting
	log.Next, log.Adopting = next, adopting
	if !more && log.Stopped.MessageID != "" { // not listed any more
		log.Stopped, changed = store.AliasRetry{}, true
	}
	// An empty listing gives its begin, which is before the position.
	if last.After(log.Position) {
		log.Position, changed = last, true
	}
	maps.DeleteFunc(log.Handled, func(_ string, at time.Time) bool { return at.Before(log.Position.Add(-aliasOverlap)) })
	log.Added = slices.DeleteFunc(log.Added, func(at time.Time) bool { return !now.Before(at.Add(aliasLimitWindow)) })
	log.Events = slices.DeleteFunc(log.Events, func(ev store.AliasEvent) bool {
		return !ev.Ends.IsZero() && !now.Before(ev.Ends.Add(aliasKeep)) && !retried(*log, ev.UID)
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
		if ev.RestoreUntil.IsZero() || ev.Deleted || ev.Adding() || retried(log, ev.UID) || r.l.o.Now().Before(ev.NextTry) {
			continue
		}
		if r.ended(ctx) {
			return nil
		}
		r.tried++
		noFailure := func(err error) bool { return r.stopping() || r.cut(ctx, err) }
		err := serveGuarded(r.l.serveLog(), "an alias invitation's dates", func() error { return r.l.restoreAlias(ctx, noFailure, ev) })
		if err != nil && !errors.Is(err, errAliasWaits) && !noFailure(err) {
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
	if err = cmp.Or(err, l.fault("aliases-load")); err != nil {
		return log, l.aliasFileFail(err)
	}
	return log, nil
}

// updateAliases runs fn on the aliases' log, as updateAnswers does on the
// answers': even when ctx is cancelled, and only during Serve.
func (l *Local) updateAliases(ctx context.Context, fn func(*store.AliasLog)) error {
	if err := l.fault("aliases"); err != nil {
		return l.aliasFileFail(err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), answersLogTimeout)
	defer cancel()
	return l.onWriter(func(*cache.Cache, *served) error {
		var records map[string]store.AliasEvent
		err := l.aliases.Update(ctx, func(log *store.AliasLog) error {
			fn(log)
			records = recordsOf(*log)
			return nil
		})
		if err != nil {
			return l.aliasFileFail(err)
		}
		l.aliasMu.Lock()
		l.aliasCopy, l.aliasFailed = records, time.Time{}
		l.aliasMu.Unlock()
		return nil
	})
}

// aliasLoadRetry is how long a log that cannot be opened counts as no alias
// before it is opened again.
const aliasLoadRetry = time.Minute

// recordsOf is the records of log by UID. They share the log's slices and
// maps, which nothing changes after the log is saved or dropped.
func recordsOf(log store.AliasLog) map[string]store.AliasEvent {
	out := make(map[string]store.AliasEvent, len(log.Events))
	for _, ev := range log.Events {
		out[ev.UID] = ev
	}
	return out
}

// aliasRecords is the copy of the log's records, opened on first use (a
// one-shot command and the tools never run updateAliases) and replaced by each
// update: a read of the calendar costs no file access and no decryption. Once
// there it is never read again from the file: only Serve writes the log, and
// one process serves a state. The log is opened without aliasMu held, as a
// keyring may take its time; what an update or a logout did meanwhile wins
// over what was read. A log that cannot be opened counts as no alias, with one
// line in the log, and is tried again a minute later. The records are never to
// be changed.
func (l *Local) aliasRecords() map[string]store.AliasEvent {
	for {
		l.aliasMu.RLock()
		m, failed, forgotten := l.aliasCopy, l.aliasFailed, l.aliasForgotten
		l.aliasMu.RUnlock()
		if m != nil || !failed.IsZero() && l.o.Now().Sub(failed) < aliasLoadRetry {
			return m
		}
		log, err := l.aliases.Load()
		err = cmp.Or(err, l.fault("aliases-read"))
		if m, done := l.publishAliases(log, err, failed, forgotten); done {
			return m
		}
	}
}

// publishAliases makes log, read without aliasMu held, or its failure err, the
// copy of the records, unless the copy changed since: failed and forgotten are
// aliasFailed and aliasForgotten as they were before the read. done is false
// when a logout came in between: log is the old login's, to be read again.
func (l *Local) publishAliases(log store.AliasLog, err error, failed time.Time, forgotten uint64) (m map[string]store.AliasEvent, done bool) {
	l.aliasMu.Lock()
	defer l.aliasMu.Unlock()
	switch {
	case l.aliasForgotten != forgotten:
		return nil, false
	case l.aliasCopy != nil || !l.aliasFailed.Equal(failed): // another read, or an update, was first
		return l.aliasCopy, true
	case err != nil:
		// No alias, and no record, address or title in the line.
		l.log().Warn("the alias log cannot be opened, so no alias is recognised", "reason", keyCause(err))
		l.aliasFailed = l.o.Now()
		return nil, true
	}
	l.aliasCopy, l.aliasFailed = recordsOf(log), time.Time{}
	return l.aliasCopy, true
}

// forgetAliases drops the copy of the log's records (a logout wiped the log).
func (l *Local) forgetAliases() {
	l.aliasMu.Lock()
	l.aliasCopy, l.aliasFailed = nil, time.Time{}
	l.aliasForgotten++
	l.aliasMu.Unlock()
}

// aliasFor is the record of the event uid, if it has one. It is the copy of
// the log in memory: see aliasRecords. The record is never to be changed.
func (l *Local) aliasFor(uid string) (store.AliasEvent, bool) {
	ev, ok := l.aliasRecords()[uid]
	return ev, ok
}

// ownFor is ownAddresses for the event uid: the account's addresses and, when
// the event has a record, the alias it was invited at, whatever the aliases
// switch says (turned off, the event stays the person's). Code with no single
// event at hand keeps ownAddresses.
func (l *Local) ownFor(uid string) func(string) bool {
	return l.ownWith(l.ownAddresses(), uid)
}

// ownWith is ownFor over own, the result of ownAddresses: it reads no file,
// for the code that goes through many events.
func (l *Local) ownWith(own func(string) bool, uid string) func(string) bool {
	ev, ok := l.aliasFor(uid)
	if !ok || ev.Alias == "" {
		return own
	}
	alias := strings.ToLower(ev.Alias)
	return func(email string) bool { return own(email) || strings.ToLower(email) == alias }
}

// aliasAddresses is the aliases of the records that are not deleted, by
// address, while the switch is on.
func (l *Local) aliasAddresses() []string {
	if !l.aliasesOn() {
		return nil
	}
	var out []string
	for _, ev := range l.aliasRecords() {
		if !ev.Deleted && ev.Alias != "" {
			out = append(out, ev.Alias)
		}
	}
	slices.SortFunc(out, func(a, b string) int { return cmp.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return out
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
