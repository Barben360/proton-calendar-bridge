package service

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/syncer"
)

// Serve's sync cadence (ruling M5-P6). Idle means no request authenticated
// by CheckClient for IdleAfter since Serve began serving: longer than
// Thunderbird's default 30-minute refresh, so a running Thunderbird keeps
// the active cadence. The first authenticated request while idle starts a
// pass at once.
const (
	ActiveInterval = 30 * time.Second
	IdleInterval   = 5 * time.Minute
	IdleAfter      = 35 * time.Minute
)

// ServeState is whether Serve is running, and whether it serves or waits
// for a login.
type ServeState string

// The serve states.
const (
	ServeStopped ServeState = "stopped"
	ServeServing ServeState = "serving"
	// ServeWaitingForLogin: Serve runs with WaitForLogin and waits for a
	// ready login (logged out, or the session ended).
	ServeWaitingForLogin ServeState = "waiting-for-login"
)

// What a waiting Serve waits for (Health.WaitingFor).
const (
	WaitingForLogin   = "login"
	WaitingForKeyring = "keyring"
)

// The error classes (errorClass).
const (
	classRateLimited       = "rate-limited"
	classProtonUnavailable = "proton-unavailable"
	classNetwork           = "network"
	classSession           = "session"
	classRefused           = "refused"
	classDeferred          = "deferred"
	classCache             = "cache"
	classOther             = "other"
)

// The sources of a human verification (HumanVerification.Source).
const (
	hvWrite = "write"
	hvSync  = "sync"
)

// Health is Serve's live state, in memory only: what pcb status shows over
// the control socket. Outside Serve it is {Serve: "stopped"} and no
// calendars; while Serve waits for a login, {Serve: "waiting-for-login"},
// since when, and no calendars (pcb status lists the cached ones).
type Health struct {
	Serve ServeState `json:"serve"`
	// WaitingFor, while Serve waits (waiting-for-login), is what it waits
	// for: WaitingForLogin, or WaitingForKeyring when the desktop keyring is
	// locked and no login is needed (live 2026-11-13, F7).
	WaitingFor string `json:"waiting_for,omitempty"`
	// Since is when Serve entered this state (nil when stopped).
	Since *time.Time `json:"since,omitempty"`
	// IntervalSeconds is the wait the loop last chose before its next pass.
	IntervalSeconds int `json:"interval_seconds,omitempty"`
	// CadenceSeconds is the wait after a pass that got through: the active
	// or the idle interval, never a back-off or Retry-After wait. The
	// sync-stalled threshold is a multiple of it.
	CadenceSeconds int `json:"cadence_seconds,omitempty"`
	// Idle: no client was authenticated for IdleAfter (see ActiveInterval).
	Idle     bool        `json:"idle"`
	LastPass *PassHealth `json:"last_pass,omitempty"`
	// Pass is the pass running now, nil between passes.
	Pass *PassProgress `json:"pass,omitempty"`
	// Calendars are the cached calendars, in cache order.
	Calendars []CalendarHealth `json:"calendars"`
	Render    RenderCounts     `json:"render"`
	// HumanVerification lists the sources Proton asked a person to complete
	// a verification for, still unanswered, by source.
	HumanVerification []HumanVerification `json:"human_verification,omitempty"`
	// ProtonAddsInvitations is Proton's "add invitations to the calendar"
	// setting, as last read (by Serve's pass: at the first good pass and every settingsRefresh); nil
	// while unknown.
	ProtonAddsInvitations *bool `json:"proton_adds_invitations,omitempty"`
	// MailAvailable is whether Proton lets the session use mail, as last
	// read (with ProtonAddsInvitations); nil while unknown.
	MailAvailable *bool `json:"mail_available,omitempty"`
	// AnswersOn is the account's answers switch.
	AnswersOn bool `json:"answers_on,omitempty"`
	// Answers are the answers not finished that raise an alert, one each
	// (PendingAnswer); read from the account's sealed log.
	Answers []PendingAnswer `json:"answers_pending,omitempty"`
	// Invites is what a person may have to act on about the guests of the
	// account's meetings (PendingInvite); read from the account's sealed journal.
	Invites []PendingInvite `json:"invites_pending,omitempty"`
	// AliasesOn is the account's aliases switch.
	AliasesOn bool `json:"aliases_on,omitempty"`
	// AliasMailFailingSince is since when, in this process, pcb could not
	// read the emails of the aliases, or its own log of them (aliases.sealed);
	// nil while it can, or with the switch off.
	AliasMailFailingSince *time.Time `json:"alias_mail_failing_since,omitempty"`
	// AliasFileFix is set when what the last failed reading could not read or
	// write is aliases.sealed, not the mail: what a person does about it.
	AliasFileFix string `json:"alias_file_fix,omitempty"`
}

// PassHealth is the last sync pass. OK is true for a pass that got through
// (no error, or a partial one: the calendars carry their own errors); an
// ErrorClass and Error (secret-free) are set otherwise.
type PassHealth struct {
	At         time.Time `json:"at"`
	OK         bool      `json:"ok"`
	ErrorClass string    `json:"error_class,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// PassProgress is where the running pass is. Calendar is the calendar
// being synced, 1-based (0: none started yet), of Calendars; Mode is its
// mode (initial, incremental or full) and LastFullAt its last full listing
// before this pass (nil: never). EventsFetched is how many events the
// pass's full listings read so far, EventsExpected how many they should
// read in all (nil: no estimate yet, a calendar never synced still to
// list). A calendar read incrementally counts for neither. A relogin in the
// middle of a pass runs it again from its first calendar: the counts start
// over (StartedAt is kept), with the calendars already done now read
// incrementally.
type PassProgress struct {
	StartedAt      time.Time  `json:"started_at"`
	Calendar       int        `json:"calendar"`
	Calendars      int        `json:"calendars"`
	CalendarName   string     `json:"calendar_name,omitempty"`
	Mode           string     `json:"mode,omitempty"`
	LastFullAt     *time.Time `json:"last_full_at,omitempty"`
	EventsFetched  int        `json:"events_fetched"`
	EventsExpected *int       `json:"events_expected,omitempty"`
}

// CalendarHealth is one cached calendar. SyncedAt is its last successful
// pass and LagSeconds its age (nil: never synced). Error is its last sync
// failure with its ErrorClass (a class of the last pass of this process, or
// "other" for a failure the cache holds from an earlier one). Gate is the
// write gate, open, closed, undecided or unknown (keys not loaded yet), and
// GateReason says why unless it is open (M4-R39, M4-R40). KeysError is why
// the keys did not unlock, when they did not. Color is Proton's ("#RRGGBB",
// "" when it has none).
type CalendarHealth struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Color      string     `json:"color,omitempty"`
	Events     int        `json:"events"`
	SyncedAt   *time.Time `json:"synced_at,omitempty"`
	LagSeconds *int       `json:"lag_seconds,omitempty"`
	ErrorClass string     `json:"error_class,omitempty"`
	Error      string     `json:"error,omitempty"`
	Gate       string     `json:"gate"`
	GateReason string     `json:"gate_reason,omitempty"`
	KeysError  string     `json:"keys_error,omitempty"`
}

// HumanVerification is a verification Proton asked for: Source "write" (a
// write's call was answered 9001) or "sync" (a pass's call was).
type HumanVerification struct {
	Source string    `json:"source"`
	Since  time.Time `json:"since"`
}

// The write gate's texts, in the order Access.Gate decides them.
const (
	gtOpen      = "open"
	gtClosed    = "closed"
	gtUndecided = "undecided"
	gtUnknown   = "unknown"

	reasonNotNormal    = "not a normal calendar (subscribed or holidays)"
	reasonNoWrite      = "our member lacks the Write permission"
	reasonBadSignature = "the member passphrase signature does not verify"
	reasonNoUnlock     = "the calendar keys did not unlock"
	reasonNoCheck      = "the member passphrase signature cannot be checked (none served, or our address key is locked)"
	reasonNoPrimary    = "no usable primary calendar key (none unlocked, or two flagged primary)"
	reasonNoSigner     = "our member's address has no unlocked primary key"
	reasonNotLoaded    = "the keys were not loaded yet"
)

// gateOf is the gate and its reason for a calendar whose keys were tried
// (ck), or unknown when they were not.
func gateOf(ck *calKeys) (gate, reason string) {
	if ck == nil {
		return gtUnknown, reasonNotLoaded
	}
	a := ck.access
	switch ck.gate {
	case calendar.GateOpen:
		return gtOpen, ""
	case calendar.GateClosed:
		switch {
		case a == nil, a.Type != calendar.Normal:
			return gtClosed, reasonNotNormal // only the type closes a calendar with no keys
		case a.Permissions&calendar.PermissionWrite == 0:
			return gtClosed, reasonNoWrite
		}
		return gtClosed, reasonBadSignature
	case calendar.GateUndecided: // decided below, from the access
	}
	switch {
	case a == nil:
		return gtUndecided, reasonNoUnlock
	case !a.PassphraseChecked:
		return gtUndecided, reasonNoCheck
	case a.Primary == nil:
		return gtUndecided, reasonNoPrimary
	}
	return gtUndecided, reasonNoSigner
}

// errorClass sorts a failure for Health: rate-limited (429),
// proton-unavailable (5xx), network, session (a person must act, a log in),
// refused (another Proton 4xx), deferred (a full listing waits, M2-R11),
// cache, other. It looks at types only, never at text. Errors the service
// mapped (pass level) carry their class; the raw ones of a calendar's
// failure are read as they are.
func errorClass(err error) string {
	var (
		de *syncer.ResyncDeferredError
		d  *detail
		ee *exitcode.Error
		ae *api.Error
		ne net.Error
		ue *url.Error
	)
	switch {
	case err == nil:
		return ""
	case errors.As(err, &de):
		return classDeferred
	case errors.As(err, &d) && d.class != "":
		return d.class
	case cacheFailure(err) != nil:
		return classCache
	case errors.Is(err, api.ErrSessionEnded), errors.As(err, &ee) && ee.Code == exitcode.MustAct:
		return classSession
	case errors.As(err, &ae):
		switch {
		case ae.Status == http.StatusTooManyRequests:
			return classRateLimited
		case ae.Status >= 500:
			return classProtonUnavailable
		}
		return classRefused
	case errors.As(err, &ne), errors.As(err, &ue):
		return classNetwork
	}
	return classOther
}

// live is what Serve keeps while it runs, in memory only.
type live struct {
	mu       sync.Mutex
	since    time.Time
	active   time.Duration // the interval after a pass when clients are about
	idleIv   time.Duration // and when none is
	interval time.Duration // the last wait chosen
	cadence  time.Duration // the wait after a good pass, as of the last pass (not moved by a wake before the woken pass ends)
	activity time.Time     // the last authenticated request; zero: none yet
	last     *PassHealth
	pass     *PassProgress     // the running pass, nil between passes
	classes  map[string]string // calendar ID → error class, as of its last pass
	wake     chan struct{}     // wakes an idle loop (capacity 1)
	wakes    atomic.Int64      // wakes asked for (tests)
	// invites is Proton's "add invitations to the calendar" setting as last
	// read, nil while unknown; invitesAt is when it was last read.
	invites   *bool
	invitesAt time.Time
	// mailOK is whether Proton lets the session use mail, as last read with
	// invites, nil while unknown.
	mailOK *bool
	// aliasesAt is when the mailbox was last read for the aliases'
	// invitations, aliasesWait until when Proton asked to wait (zero: it did
	// not), aliasesFailing since when that mail, or aliases.sealed, cannot be
	// read (nil: both can), aliasesFileFix the way out when it is the file,
	// "" when it is the mail.
	aliasesAt, aliasesWait time.Time
	aliasesFailing         *time.Time
	aliasesFileFix         string
}

func newLive(now time.Time, active time.Duration) *live {
	return &live{since: now, active: active, idleIv: max(IdleInterval, active), interval: active, cadence: active,
		classes: map[string]string{}, wake: make(chan struct{}, 1)}
}

// idleAt reports whether no client was authenticated for IdleAfter, counted
// from the later of Serve's start and the last request; v.mu held.
func (v *live) idleAt(now time.Time) bool {
	ref := v.since
	if v.activity.After(ref) {
		ref = v.activity
	}
	return now.Sub(ref) >= IdleAfter
}

// next is the wait after a pass that got through.
func (v *live) next(now time.Time) time.Duration {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.idleAt(now) {
		return v.idleIv
	}
	return v.active
}

// beginPass records that a pass starts at at.
func (v *live) beginPass(at time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pass = &PassProgress{StartedAt: at}
}

// noteProgress records where the running pass is (syncer.Options.Progress).
func (v *live) noteProgress(p syncer.Progress) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.pass == nil {
		return // the pass ended meanwhile
	}
	np := &PassProgress{StartedAt: v.pass.StartedAt, Calendar: p.Calendar, Calendars: p.Calendars,
		CalendarName: p.Name, Mode: p.Mode, EventsFetched: p.Fetched}
	if !p.PrevFullAt.IsZero() {
		t := p.PrevFullAt
		np.LastFullAt = &t
	}
	if p.Expected >= 0 {
		e := p.Expected
		np.EventsExpected = &e
	}
	v.pass = np
}

// notePass records a pass's outcome, its wait and each calendar's class;
// the pass no longer runs.
func (v *live) notePass(at time.Time, p WatchPass) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.pass = nil
	ph := &PassHealth{At: at, OK: p.Err == nil || exitcode.From(p.Err) == exitcode.Partial}
	if !ph.OK {
		ph.ErrorClass, ph.Error = errorClass(p.Err), p.Err.Error()
	}
	v.last = ph
	v.cadence = v.active
	if v.idleAt(at) {
		v.cadence = v.idleIv
	}
	if p.Next > 0 {
		v.interval = p.Next
	}
	for _, c := range p.Result.Calendars {
		if c.ErrorClass == "" {
			delete(v.classes, c.ID)
		} else {
			v.classes[c.ID] = c.ErrorClass
		}
	}
}

func (l *Local) liveState() *live {
	l.lmu.Lock()
	defer l.lmu.Unlock()
	return l.live
}

// noteActivity records an authenticated request; when the loop was idle it
// is woken, so a pass starts at once.
func (l *Local) noteActivity() {
	v := l.liveState()
	if v == nil {
		return
	}
	now := l.o.Now()
	v.mu.Lock()
	wasIdle := v.idleAt(now)
	if now.After(v.activity) {
		v.activity = now
	}
	v.mu.Unlock()
	if wasIdle {
		v.wakes.Add(1)
		select {
		case v.wake <- struct{}{}:
		default: // a wake is already waiting
		}
	}
}

// noteHuman records that Proton asked for a human verification (a 9001) for
// source, keeping the time of the first ask.
func (l *Local) noteHuman(source string) {
	l.hmu.Lock()
	defer l.hmu.Unlock()
	if _, ok := l.human[source]; ok {
		return
	}
	if l.human == nil {
		l.human = map[string]time.Time{}
	}
	l.human[source] = l.o.Now()
}

// clearHuman forgets source's verification: a write confirmed, or a pass
// that got through.
func (l *Local) clearHuman(source string) {
	l.hmu.Lock()
	defer l.hmu.Unlock()
	delete(l.human, source)
}

// Health implements API.
func (l *Local) Health(ctx context.Context) (Health, error) {
	if l.closed.Load() {
		return Health{}, errClosed()
	}
	if since, keyring := l.waitState(); since != nil {
		h := Health{Serve: ServeWaitingForLogin, WaitingFor: WaitingForLogin, Since: since, Calendars: []CalendarHealth{}, Render: l.RenderCounts()}
		if keyring {
			h.WaitingFor = WaitingForKeyring
		}
		if h.Render.KeysErrors == nil {
			h.Render.KeysErrors = []string{}
		}
		return h, nil
	}
	v := l.liveState()
	if v == nil {
		return Health{Serve: ServeStopped, Calendars: []CalendarHealth{}, Render: RenderCounts{KeysErrors: []string{}}}, nil
	}
	now := l.o.Now()
	v.mu.Lock()
	since := v.since
	cadence := v.cadence
	h := Health{Serve: ServeServing, Since: &since, IntervalSeconds: int(v.interval / time.Second), CadenceSeconds: int(cadence / time.Second),
		Idle: v.idleAt(now), Calendars: []CalendarHealth{}}
	if v.last != nil {
		last := *v.last
		h.LastPass = &last
	}
	if v.pass != nil {
		cur := *v.pass // noteProgress replaces it whole: its pointers are never written again
		h.Pass = &cur
	}
	classes := maps.Clone(v.classes)
	if v.invites != nil {
		adds := *v.invites
		h.ProtonAddsInvitations = &adds
	}
	if v.mailOK != nil {
		ok := *v.mailOK
		h.MailAvailable = &ok
	}
	failing, fileFix := v.aliasesFailing, v.aliasesFileFix // the time is replaced whole, never written again
	v.mu.Unlock()

	invitesOff := false
	if st, err := store.LoadState(l.o.Dirs.State); err == nil {
		invitesOff = !st.InvitesOn()
		h.AnswersOn, h.AliasesOn = st.Answers, st.Aliases
		if st.Aliases {
			h.AliasMailFailingSince = failing
			if failing != nil {
				h.AliasFileFix = fileFix
			}
		}
	}
	if log, err := l.answers.Load(); err == nil {
		h.Answers = pendingAnswers(log, func(id string) bool { _, ok := l.answerFirst.Load(id); return ok })
	} // else none: a log that cannot be read raises no alert of its own (pcb account answers fails with the cause)
	if log, err := l.invites.Load(); err == nil {
		if invitesOff { // it is being forgotten (dropNotTold)
			log.NotTold = nil
			endRuns(&log, func(r store.InviteRun) bool { return !r.GivenUp.IsZero() })
		}
		h.Invites = pendingInvites(log, now, func(id string) bool { _, ok := l.inviteFirst.Load(id); return ok })
	} // else none, as above
	h.Render = l.RenderCounts()
	if h.Render.KeysErrors == nil {
		h.Render.KeysErrors = []string{}
	}
	l.hmu.Lock()
	for _, src := range []string{hvWrite, hvSync} {
		if t, ok := l.human[src]; ok {
			h.HumanVerification = append(h.HumanVerification, HumanVerification{Source: src, Since: t})
		}
	}
	l.hmu.Unlock()

	db, release, err := l.readCache()
	if err != nil {
		return Health{}, err
	}
	defer release()
	if db == nil {
		return h, nil // the cache is no longer this login's (a logout meanwhile)
	}
	cals, err := db.Calendars(ctx)
	if err != nil {
		return Health{}, l.fail(cacheError(err))
	}
	for _, c := range cals {
		ch := CalendarHealth{ID: c.ID, Name: c.Name, Color: c.Color, Events: c.Events, Error: c.Error}
		if c.Error != "" {
			if ch.ErrorClass = classes[c.ID]; ch.ErrorClass == "" {
				ch.ErrorClass = classOther
			}
		}
		if !c.SyncedAt.IsZero() {
			t := c.SyncedAt
			lag := max(int(now.Sub(t)/time.Second), 0)
			ch.SyncedAt, ch.LagSeconds = &t, &lag
		}
		ck := l.r.calKeys(c.ID)
		ch.Gate, ch.GateReason = gateOf(ck)
		if ck != nil {
			ch.KeysError = ck.err
		}
		h.Calendars = append(h.Calendars, ch)
	}
	return h, nil
}

// refreshInvites reads Proton's "add invitations to the calendar" setting
// when it was never read or settingsRefresh has passed since: one Proton
// call, made by Serve's pass: at the first good pass, then every
// settingsRefresh. A failure is logged at debug and keeps the last value; it
// is not retried before the next settingsRefresh, and never fails the pass.
// An answer without the key makes the value unknown (nil), never false.
func (l *Local) refreshInvites(ctx context.Context, v *live) {
	v.mu.Lock()
	due := v.invitesAt.IsZero() || !l.o.Now().Before(v.invitesAt.Add(settingsRefresh))
	v.mu.Unlock()
	if !due {
		return
	}
	var (
		adds    *bool
		mailOK  *bool
		mailErr error
	)
	err := l.withSession(ctx, func(ctx context.Context, c *api.Client, _ store.Account) error {
		s, err := calendar.UserSettings(ctx, c)
		adds = s.AutoImportInvite
		// The mail answer is read beside it, on the same schedule; the
		// two keep their last value on their own failures.
		if ok, merr := mail.MailAvailable(ctx, c); merr != nil {
			mailErr = merr
		} else {
			mailOK = &ok
		}
		return err
	})
	v.mu.Lock()
	defer v.mu.Unlock()
	v.invitesAt = l.o.Now() // on a failure too: the next try is at the next settingsRefresh
	if mailOK != nil {
		v.mailOK = mailOK
	} else if mailErr != nil {
		l.log().Debug("asking whether Proton allows mail failed", "error", mailErr)
	}
	if err != nil {
		l.log().Debug("reading the calendar settings failed", "error", err)
		return
	}
	v.invites = adds
}

// MailAvailable asks Proton whether it lets the account's session use mail
// (one call, GET /mail/v4/settings): the gate of the answers switch. false
// with no error is Proton saying no; an error is any other answer, or the
// session's (a signed-out account is a MustAct, run pcb login).
func (l *Local) MailAvailable(ctx context.Context) (bool, error) {
	var ok bool
	err := l.withSession(ctx, func(ctx context.Context, c *api.Client, _ store.Account) error {
		var err error
		ok, err = mail.MailAvailable(ctx, c)
		return err
	})
	return ok, err
}
