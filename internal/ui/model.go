package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ctl"
	"github.com/Barben360/proton-calendar-bridge/internal/doctor"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/install"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// TrayState is the tray icon, and the colour of an account's dot.
type TrayState string

// The tray states.
const (
	TrayOK        TrayState = "ok"
	TraySyncing   TrayState = "syncing"
	TrayAttention TrayState = "attention"
)

// View is what the tray and the window show, built from the bridge's status.
type View struct {
	Tray TrayState
	// Bridge is empty while the bridge runs, and "bridge stopped: <why>"
	// once the daemon ended by itself.
	Bridge   string
	Accounts []AccountView
	Listener *ctl.Listener
	Alerts   []ctl.Alert
	// PassRunning is set while a pass of some account runs (shown or not
	// yet): the window then redraws every ProgressTick (RefreshAfter).
	PassRunning bool
}

// ProgressDelay is how long a pass runs before the window shows its
// progress: a quick pass shows nothing.
const ProgressDelay = 2 * time.Second

// ProgressTick is how often the window redraws while a pass runs, so its
// bar and elapsed time move.
const ProgressTick = time.Second

// RefreshAfter is how long the window may wait before it draws v again,
// when nothing pokes it: ProgressTick while a pass runs, else 0 (until the
// next change or tick).
func (v View) RefreshAfter() time.Duration {
	if v.PassRunning {
		return ProgressTick
	}
	return 0
}

// WaitRedraw waits until the window should draw v again: a change on
// changes, or RefreshAfter while a pass runs. It returns false once ctx
// ends.
func WaitRedraw(ctx context.Context, v View, changes <-chan struct{}) bool {
	var tick <-chan time.Time // nil: only a change redraws
	if d := v.RefreshAfter(); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		tick = t.C
	}
	select {
	case <-ctx.Done():
		return false
	case <-changes:
	case <-tick:
	}
	return true
}

// ProgressView is a running pass as the window shows it. Text says what it
// does, where and for how long; Fraction is how far it is, from 0 to 1, or
// -1 when unknown (an indeterminate bar).
type ProgressView struct {
	Text     string
	Fraction float64
}

// AccountView is one account of the window. Short is its one-line state.
// Username is what a CalDAV client signs in with (the account's address).
type AccountView struct {
	ID, Address, Short         string
	Dot                        TrayState
	SignedIn, Pending          bool
	CalDAV, MCP                bool            // the adapter switches
	MCPMode                    service.MCPMode // the MCP switch in full: MCP is MCPMode != off
	Answers                    bool            // the answers switch: pcb sends the replies of the calendar apps
	Aliases                    bool            // the aliases switch: pcb adds the invitations SimpleLogin forwards
	LastSync                   *time.Time
	Progress                   *ProgressView // nil: no pass shown
	Calendars                  []CalendarView
	Alerts                     []ctl.Alert
	URL, Username, Fingerprint string
	// ProtonAddsInvitations is Proton's own "add invitations to my calendar"
	// setting as the last pass read it; nil when not known yet.
	ProtonAddsInvitations *bool
	// MailAvailable is whether Proton lets pcb use email for the account, to
	// send as to read, as the last pass read it; nil when not known yet.
	MailAvailable *bool
	// AnswersFrom is the account's address: the one replies usually leave
	// from (each leaves from the address invited, an alias included).
	AnswersFrom string
	// Activity is the answers' activity, newest first, each with its text
	// cleaned (service.ActivityView.Text). nil: the log was not read (it
	// cannot be); empty: it was read and holds nothing.
	Activity []service.ActivityView
	// Trusted is the account's trusted members, by email. nil: the list was
	// not read; empty: it was read and holds none.
	Trusted []service.TrustedMemberView
}

// CalendarView is one calendar of an account. ReadOnly is set while its
// write gate is closed or undecided, and Info is then the gate's reason. A
// gate not known yet (its keys load on the first read or write) is not read
// only. Color is Proton's ("#RRGGBB", "" when unknown).
type CalendarView struct {
	Name, Color           string
	ReadOnly              bool
	Info, LastSync, Error string
}

// fallbackInterval is the cadence assumed for a pass whose loop did not say
// how long it waits (the idle one: the longest).
const fallbackInterval = service.IdleInterval

// staleAfter is how long after the last pass an account counts as stale:
// the interval plus half of it, as a pass ends a little more than one
// interval after the previous one (the wait plus the pass's own time).
func staleAfter(interval time.Duration) time.Duration { return interval + interval/2 }

// Build turns the status into a View at now.
func Build(s ctl.Status, now time.Time) View {
	v := View{Tray: TrayOK, Listener: s.Listener, Alerts: s.Alerts, Accounts: []AccountView{}}
	attention := hasError(s.Alerts)
	syncing := false
	for _, as := range s.Accounts {
		v.PassRunning = v.PassRunning || (as.Health != nil && as.Health.Pass != nil)
		a := accountView(as, s.Listener, now)
		attention = attention || a.Dot == TrayAttention
		syncing = syncing || a.Dot == TraySyncing
		v.Accounts = append(v.Accounts, a)
	}
	switch {
	case attention:
		v.Tray = TrayAttention
	case syncing:
		v.Tray = TraySyncing
	}
	return v
}

func hasError(alerts []ctl.Alert) bool {
	for _, a := range alerts {
		if a.Severity == ctl.SeverityError {
			return true
		}
	}
	return false
}

func accountView(as ctl.AccountStatus, ln *ctl.Listener, now time.Time) AccountView {
	a := AccountView{
		ID: as.ID, Address: as.Address, Username: as.Address, URL: as.URL,
		SignedIn: as.Phase == "ready", Pending: as.Pending, CalDAV: as.CalDAV, MCP: as.MCP, Answers: as.Answers, Aliases: as.Aliases,
		Alerts: as.Alerts, Calendars: []CalendarView{},
	}
	switch {
	case !as.MCP:
		a.MCPMode = service.MCPOff
	case as.MCPMode == service.MCPReadOnly:
		a.MCPMode = service.MCPReadOnly
	default: // read-write, or a daemon that predates the read-only mode
		a.MCPMode = service.MCPReadWrite
	}
	if a.Address == "" {
		a.Address, a.Username = as.Login.Address, as.Login.Address
	}
	a.AnswersFrom = a.Address
	if ln != nil && ln.TLS {
		a.Fingerprint = ln.Fingerprint
	}
	syncing := false // the last pass is late, or a full listing runs
	if h := as.Health; h != nil {
		interval := fallbackInterval
		if h.IntervalSeconds > 0 {
			interval = time.Duration(h.IntervalSeconds) * time.Second
		}
		syncing = h.LastPass == nil || now.Sub(h.LastPass.At) > staleAfter(interval)
		a.LastSync = lastSync(h)
		a.ProtonAddsInvitations = h.ProtonAddsInvitations
		a.MailAvailable = h.MailAvailable
		if a.SignedIn {
			a.Progress = progressView(h.Pass, now)
		}
		// A shown pass that lists calendars in full is a sync the account
		// waits on: the dot and the tray say syncing. One that only reads
		// change feeds shows its progress in the pane alone, so a slow one
		// does not flip the tray icon back and forth.
		syncing = syncing || (a.Progress != nil && lists(h.Pass))
		for _, c := range h.Calendars {
			a.Calendars = append(a.Calendars, calendarView(c, now))
		}
	} else {
		syncing = true
	}
	a.Dot = TrayOK
	switch {
	case hasError(as.Alerts):
		a.Dot = TrayAttention
	case a.SignedIn && syncing:
		a.Dot = TraySyncing
	}
	a.Short = short(as, a, syncing, now)
	return a
}

// progressView is the running pass p as the window shows it at now: nil
// when none runs or it started less than ProgressDelay ago.
func progressView(p *service.PassProgress, now time.Time) *ProgressView {
	if p == nil || now.Sub(p.StartedAt) < ProgressDelay {
		return nil
	}
	parts := []string{stageText(p)}
	switch {
	case p.Calendar > 0 && p.CalendarName != "":
		parts = append(parts, fmt.Sprintf("%s (%d/%d)", p.CalendarName, p.Calendar, p.Calendars))
	case p.Calendar > 0:
		parts = append(parts, fmt.Sprintf("calendar %d/%d", p.Calendar, p.Calendars))
	}
	v := &ProgressView{Fraction: -1}
	if e := p.EventsExpected; e != nil && *e > 0 {
		v.Fraction = min(float64(p.EventsFetched)/float64(*e), 1)
		parts = append(parts, fmt.Sprintf("%d of %d events", min(p.EventsFetched, *e), *e))
	} else if p.EventsFetched > 0 {
		parts = append(parts, fmt.Sprintf("%d events", p.EventsFetched))
	}
	parts = append(parts, elapsed(now.Sub(p.StartedAt)))
	v.Text = strings.Join(parts, " · ")
	return v
}

// lists reports whether the pass p lists calendars in full: it expects
// events (the syncer keeps the estimate at least what was fetched), or has
// no estimate yet for a calendar never synced. Before it knows its
// calendars it says nothing.
func lists(p *service.PassProgress) bool {
	if p == nil || p.Calendars == 0 {
		return false
	}
	return p.EventsExpected == nil || *p.EventsExpected > 0
}

// stageText says what the pass does for its current calendar, and why a
// full listing runs when that is known.
func stageText(p *service.PassProgress) string {
	switch p.Mode {
	case "initial":
		return "First sync"
	case "full":
		if p.LastFullAt != nil && p.StartedAt.Sub(*p.LastFullAt) >= time.Minute {
			return "Full sync (last one " + ago(p.StartedAt.Sub(*p.LastFullAt)) + ")"
		}
		return "Full sync"
	case "incremental":
		return "Checking for changes"
	}
	return "Starting sync"
}

// elapsed is "<s> s", "<m> min <s> s" or "<h> h <m> min".
func elapsed(d time.Duration) string {
	s := int(d / time.Second)
	switch {
	case s < 60:
		return fmt.Sprintf("%d s", s)
	case s < 3600:
		return fmt.Sprintf("%d min %d s", s/60, s%60)
	default:
		return fmt.Sprintf("%d h %d min", s/3600, s%3600/60)
	}
}

// lastSync is when the account last got through a pass: its last pass when
// it succeeded, else the newest successful sync of a calendar.
func lastSync(h *service.Health) *time.Time {
	if p := h.LastPass; p != nil && p.OK {
		at := p.At
		return &at
	}
	var best *time.Time
	for _, c := range h.Calendars {
		if c.SyncedAt != nil && (best == nil || c.SyncedAt.After(*best)) {
			at := *c.SyncedAt
			best = &at
		}
	}
	return best
}

func calendarView(c service.CalendarHealth, now time.Time) CalendarView {
	cv := CalendarView{Name: c.Name, Color: c.Color, ReadOnly: c.Gate == "closed" || c.Gate == "undecided", Error: c.Error}
	if cv.ReadOnly {
		cv.Info = c.GateReason
	}
	if c.SyncedAt != nil {
		cv.LastSync = "synced " + ago(now.Sub(*c.SyncedAt))
	}
	return cv
}

// ago is "just now", "<n> min ago" or "<n> h ago".
func ago(d time.Duration) string {
	switch m := int(d / time.Minute); {
	case m < 1:
		return "just now"
	case m < 60:
		return fmt.Sprintf("%d min ago", m)
	default:
		return fmt.Sprintf("%d h ago", m/60)
	}
}

// short is the account's one-line state, the most pressing first.
func short(as ctl.AccountStatus, a AccountView, syncing bool, now time.Time) string {
	switch {
	case as.Stopped != nil:
		return "stopped: " + as.Stopped.Message
	case as.Login.Secrets == "locked":
		return "keyring locked"
	case as.Login.Secrets == service.SecretsKeyringUnavailable:
		return "keyring unavailable"
	case as.Login.Secrets == service.SecretsKeyUnavailable:
		return "key unavailable"
	}
	switch as.Phase {
	case "needs-login", "logged-out":
		return "needs login"
	case "needs-totp":
		return "needs 2FA code"
	case "needs-mailbox-password":
		return "needs mailbox password"
	case "needs-captcha":
		return "needs CAPTCHA"
	}
	switch {
	case !a.CalDAV && !a.MCP: // the sync is paused
		return "CalDAV and MCP off"
	case !a.CalDAV:
		return "CalDAV off"
	case syncing || a.LastSync == nil: // no percentage: the tray's menu would change with every page
		return "syncing…"
	}
	return "synced " + ago(now.Sub(*a.LastSync))
}

// View is the bridge's status as the window shows it. Once the daemon ended
// by itself it carries the reason, with the attention tray, and no accounts
// (the Hub is closed).
func (b *Bridge) View(ctx context.Context, now time.Time) View {
	if err := b.Err(); err != nil {
		return View{Tray: TrayAttention, Bridge: "bridge stopped: " + err.Error(), Accounts: []AccountView{}, Alerts: []ctl.Alert{}}
	}
	hub := b.Hub()
	if hub == nil || b.Info().Addr == "" { // not started, or stopped
		return Build(ctl.Status{}, now)
	}
	d := ctl.NewDaemon(kind, "", "", now)
	v := Build(ctl.BuildStatus(ctx, hub, d, b.Info().CTL(), now), now)
	// The answers' activity and the trusted members are read at each redraw,
	// as the rest of the view is (the window's own ticks and changes; no
	// timer of its own), for every account: neither needs a session. A log or
	// list that cannot be read leaves Activity or Trusted nil, which the
	// window never shows as an empty one: no activity, and a trusted list
	// said unreadable rather than none.
	for i, a := range v.Accounts {
		if av, err := hub.Answers(ctx, a.ID); err == nil {
			v.Accounts[i].Activity = av.Activity
		}
		if tv, err := hub.TrustList(ctx, a.ID); err == nil {
			v.Accounts[i].Trusted = tv
		}
	}
	return v
}

// Actions are what the window and the tray ask of the bridge.
type Actions interface {
	// SignOut returns what the sign-out did: the unfinished answers it
	// dropped are told to the person.
	SignOut(ctx context.Context, id string) (service.LogoutResult, error)
	Remove(ctx context.Context, id string) error
	SetCalDAV(ctx context.Context, id string, on bool) error
	SetMCP(ctx context.Context, id string, mode service.MCPMode) error
	// SetAnswers returns the switch as it then stands, with an error too:
	// turned off, it may be off although unfinished answers are left.
	SetAnswers(ctx context.Context, id string, on bool) (bool, error)
	SetAliases(ctx context.Context, id string, on bool) error
	// TrustAdd adds or replaces a trusted member: the member's email and
	// armored public key. It returns the member as stored, with the key's
	// fingerprint, which the window shows to be checked with the member. The
	// change takes effect at the next sign-in.
	TrustAdd(ctx context.Context, id, email, armoredKey string) (service.TrustedMemberView, error)
	// TrustLookup fetches the member's public key from Proton's key server
	// and returns its fingerprint, which the window shows to be checked with
	// the member before anything is pinned. It pins nothing.
	TrustLookup(ctx context.Context, id, email string) (service.TrustedKeyView, error)
	// TrustFetch fetches the key again and pins it only when its fingerprint
	// matches confirm (case-insensitive, whitespace ignored); a mismatch
	// pins nothing. It returns the member as stored. The change takes effect
	// at the next sign-in.
	TrustFetch(ctx context.Context, id, email, confirm string) (service.TrustedMemberView, error)
	// TrustRemove removes a trusted member. The change takes effect at the
	// next sign-in.
	TrustRemove(ctx context.Context, id, email string) error
	// Password is the account's CalDAV password (the client default,
	// created when there is none).
	Password(ctx context.Context, id string) (string, error)
	// NewPassword replaces it: the old one stops working at once.
	NewPassword(ctx context.Context, id string) (string, error)
	Restart(ctx context.Context) error
	// Doctor runs the checks pcb doctor runs on the machine.
	Doctor(ctx context.Context) ([]doctor.Result, error)
}

// defaultClient is the CalDAV client the desktop app shows the password of.
const defaultClient = "default"

type actions struct{ b *Bridge }

// NewActions acts on b.
func NewActions(b *Bridge) Actions { return actions{b} }

var errNotRunning = errors.New("the bridge is not running")

// hub is the running daemon's Hub, or the error an action returns while the
// daemon ended or was stopped (its Hub is closed).
func (a actions) hub() (*service.Hub, error) {
	h := a.b.Hub()
	if h == nil || a.b.Err() != nil || a.b.Info().Addr == "" {
		return nil, &exitcode.Error{Code: exitcode.Blocked, Err: errNotRunning, Hint: "restart the bridge (Settings → Restart bridge), then try again"}
	}
	return h, nil
}

func (a actions) api(id string) (service.API, error) {
	h, err := a.hub()
	if err != nil {
		return nil, err
	}
	api, _, err := h.Account(id)
	return api, err
}

func (a actions) SignOut(ctx context.Context, id string) (service.LogoutResult, error) {
	h, err := a.hub()
	if err != nil {
		return service.LogoutResult{}, err
	}
	return h.SignOut(ctx, id, service.LogoutRequest{})
}

func (a actions) Remove(ctx context.Context, id string) error {
	h, err := a.hub()
	if err != nil {
		return err
	}
	_, err = h.Remove(ctx, id, service.LogoutRequest{By: service.ByWindow})
	return err
}

func (a actions) SetCalDAV(ctx context.Context, id string, on bool) error {
	h, err := a.hub()
	if err != nil {
		return err
	}
	_, err = h.SetCalDAV(ctx, id, on)
	return err
}

func (a actions) SetAnswers(ctx context.Context, id string, on bool) (bool, error) {
	h, err := a.hub()
	if err != nil {
		return !on, err
	}
	info, err := h.SetAnswers(ctx, id, on)
	if info.ID == "" { // refused before the switch was written
		return !on, err
	}
	return info.Answers, err
}

func (a actions) SetAliases(ctx context.Context, id string, on bool) error {
	h, err := a.hub()
	if err != nil {
		return err
	}
	_, err = h.SetAliases(ctx, id, on)
	return err
}

func (a actions) TrustAdd(ctx context.Context, id, email, armoredKey string) (service.TrustedMemberView, error) {
	h, err := a.hub()
	if err != nil {
		return service.TrustedMemberView{}, err
	}
	return h.TrustAdd(ctx, id, email, armoredKey)
}

func (a actions) TrustLookup(ctx context.Context, id, email string) (service.TrustedKeyView, error) {
	h, err := a.hub()
	if err != nil {
		return service.TrustedKeyView{}, err
	}
	return h.TrustLookup(ctx, id, email)
}

func (a actions) TrustFetch(ctx context.Context, id, email, confirm string) (service.TrustedMemberView, error) {
	h, err := a.hub()
	if err != nil {
		return service.TrustedMemberView{}, err
	}
	return h.TrustFetch(ctx, id, email, confirm)
}

func (a actions) TrustRemove(ctx context.Context, id, email string) error {
	h, err := a.hub()
	if err != nil {
		return err
	}
	_, err = h.TrustRemove(ctx, id, email)
	return err
}

func (a actions) SetMCP(ctx context.Context, id string, mode service.MCPMode) error {
	h, err := a.hub()
	if err != nil {
		return err
	}
	_, err = h.SetMCP(ctx, id, mode)
	return err
}

func (a actions) Password(ctx context.Context, id string) (string, error) {
	api, err := a.api(id)
	if err != nil {
		return "", err
	}
	list, err := api.Clients(ctx)
	if err != nil {
		return "", err
	}
	have := false
	for _, c := range list {
		have = have || strings.EqualFold(c.Name, defaultClient)
	}
	if !have {
		s, err := api.AddClient(ctx, defaultClient)
		return s.Password, err
	}
	cr, err := api.ShowClient(ctx, defaultClient)
	if err != nil {
		return "", err
	}
	if !cr.Recoverable || cr.Password == "" { // made before passwords were kept sealed
		return "", &exitcode.Error{Code: exitcode.MustAct, Err: errors.New("the CalDAV password cannot be shown: it was made before pcb kept a copy"),
			Hint: "choose New password for a new one"}
	}
	return cr.Password, nil
}

func (a actions) NewPassword(ctx context.Context, id string) (string, error) {
	api, err := a.api(id)
	if err != nil {
		return "", err
	}
	s, err := api.RotateClient(ctx, defaultClient)
	return s.Password, err
}

func (a actions) Restart(ctx context.Context) error { return a.b.Restart(ctx) }

func (a actions) Doctor(ctx context.Context) ([]doctor.Result, error) {
	env := a.b.o.Env
	host := install.OSHost()
	host.Env = env
	kr := a.b.o.Keyring
	if kr == nil {
		kr = doctor.SystemKeyring()
	}
	var live *doctor.Live
	if i := a.b.Info(); i.Addr != "" {
		live = &doctor.Live{Addr: i.Addr, URL: i.Base, TLS: i.TLS, Fingerprint: i.Fingerprint, NotAfter: i.CertNotAfter}
	}
	return doctor.Run(ctx, doctor.Checks(env, host, kr, live), nil), nil
}
