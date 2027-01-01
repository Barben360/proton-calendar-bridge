package ui_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ctl"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/ui"
)

var now = time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) *time.Time { t := now.Add(-d); return &t }

// ready is a signed-in account whose last pass was age ago, every interval
// seconds.
func ready(id string, age time.Duration, interval int) ctl.AccountStatus {
	return ctl.AccountStatus{
		AccountInfo: service.AccountInfo{ID: id, Address: id + "@proton.test", Phase: "ready", CalDAV: true, MCP: true},
		Login:       service.Status{Phase: "ready", Secrets: "ok"},
		Health: &service.Health{Serve: service.ServeServing, IntervalSeconds: interval,
			LastPass: &service.PassHealth{At: *ago(age), OK: true}},
		Alerts: []ctl.Alert{},
	}
}

func status(accts ...ctl.AccountStatus) ctl.Status {
	return ctl.Status{Accounts: accts, Alerts: []ctl.Alert{}}
}

func errAlert(account, code string) ctl.Alert {
	return ctl.Alert{Account: account, Code: code, Severity: ctl.SeverityError, Message: "msg " + code, Fix: "fix " + code}
}

func TestTrayAttentionOnErrorAlert(t *testing.T) {
	a := ready("a", time.Minute, 300)
	if got := ui.Build(status(a), now).Tray; got != ui.TrayOK {
		t.Fatalf("control: Tray = %q, want ok", got)
	}
	b := a
	b.Alerts = []ctl.Alert{errAlert("a", ctl.CodeNeedsLogin)}
	v := ui.Build(status(b), now)
	if v.Tray != ui.TrayAttention || v.Accounts[0].Dot != ui.TrayAttention {
		t.Errorf("account alert: Tray=%q Dot=%q, want attention both", v.Tray, v.Accounts[0].Dot)
	}
	s := status(a)
	s.Alerts = []ctl.Alert{errAlert("", ctl.CodeTLSExpired)}
	if got := ui.Build(s, now).Tray; got != ui.TrayAttention {
		t.Errorf("process alert: Tray = %q, want attention", got)
	}
	w := a
	w.Alerts = []ctl.Alert{{Account: "a", Code: ctl.CodeSyncStalled, Severity: ctl.SeverityWarning}}
	if got := ui.Build(status(w), now).Tray; got != ui.TrayOK {
		t.Errorf("warning only: Tray = %q, want ok", got)
	}
}

func TestTraySyncingBeforeFirstPass(t *testing.T) {
	none := ready("a", 0, 300)
	none.Health.LastPass = nil
	v := ui.Build(status(none), now)
	if v.Tray != ui.TraySyncing || v.Accounts[0].Dot != ui.TraySyncing || v.Accounts[0].Short != "syncing…" {
		t.Errorf("no pass yet: %q %q %q", v.Tray, v.Accounts[0].Dot, v.Accounts[0].Short)
	}
	late := ready("a", 10*time.Minute, 300) // older than its interval
	if got := ui.Build(status(late), now).Tray; got != ui.TraySyncing {
		t.Errorf("pass older than the interval: Tray = %q, want syncing", got)
	}
	mixed := ui.Build(status(ready("b", time.Minute, 300), late), now)
	if mixed.Tray != ui.TraySyncing || mixed.Accounts[0].Dot != ui.TrayOK {
		t.Errorf("one account late: Tray=%q first Dot=%q", mixed.Tray, mixed.Accounts[0].Dot)
	}
	// An error outranks syncing.
	late.Alerts = []ctl.Alert{errAlert("a", ctl.CodeNeedsCaptcha)}
	if got := ui.Build(status(late), now).Tray; got != ui.TrayAttention {
		t.Errorf("syncing with an error: Tray = %q, want attention", got)
	}
}

func TestTrayOK(t *testing.T) {
	v := ui.Build(status(ready("a", time.Minute, 300), ready("b", 2*time.Minute, 300)), now)
	if v.Tray != ui.TrayOK {
		t.Errorf("Tray = %q, want ok", v.Tray)
	}
	if got := ui.Build(status(), now).Tray; got != ui.TrayOK {
		t.Errorf("no account: Tray = %q, want ok", got)
	}
}

func TestShortTexts(t *testing.T) {
	with := func(a ctl.AccountStatus, f func(*ctl.AccountStatus)) ctl.AccountStatus { f(&a); return a }
	tests := []struct {
		name string
		acct ctl.AccountStatus
		want string
	}{
		{"just now", ready("a", 20*time.Second, 300), "synced just now"},
		{"minutes", ready("a", 3*time.Minute+10*time.Second, 300), "synced 3 min ago"},
		{"59 minutes", ready("a", 59*time.Minute, 7200), "synced 59 min ago"},
		{"hours", ready("a", 150*time.Minute, 86400), "synced 2 h ago"},
		{"60 minutes", ready("a", 60*time.Minute, 7200), "synced 1 h ago"},
		{"syncing", with(ready("a", 0, 300), func(a *ctl.AccountStatus) { a.Health.LastPass = nil }), "syncing…"},
		{"needs login", with(ready("a", 0, 300), func(a *ctl.AccountStatus) { a.Phase, a.Login.Phase = "needs-login", "needs-login" }), "needs login"},
		{"logged out", with(ready("a", 0, 300), func(a *ctl.AccountStatus) { a.Phase, a.Login.Phase = "logged-out", "logged-out" }), "needs login"},
		{"needs totp", with(ready("a", 0, 300), func(a *ctl.AccountStatus) { a.Phase, a.Login.Phase = "needs-totp", "needs-totp" }), "needs 2FA code"},
		{"needs captcha", with(ready("a", 0, 300), func(a *ctl.AccountStatus) { a.Phase, a.Login.Phase = "needs-captcha", "needs-captcha" }), "needs CAPTCHA"},
		{"needs mailbox password", with(ready("a", 0, 300), func(a *ctl.AccountStatus) {
			a.Phase, a.Login.Phase = "needs-mailbox-password", "needs-mailbox-password"
		}), "needs mailbox password"},
		{"caldav off", with(ready("a", time.Minute, 300), func(a *ctl.AccountStatus) { a.CalDAV = false }), "CalDAV off"},
		// MCP off alone leaves the sync running: its state is what matters.
		{"mcp off", with(ready("a", time.Minute, 300), func(a *ctl.AccountStatus) { a.MCP = false }), "synced 1 min ago"},
		{"both adapters off", with(ready("a", time.Minute, 300), func(a *ctl.AccountStatus) { a.CalDAV, a.MCP = false, false }), "CalDAV and MCP off"},
		{"stopped", with(ready("a", time.Minute, 300), func(a *ctl.AccountStatus) {
			a.Stopped = &service.StopInfo{Message: "the session was revoked"}
		}), "stopped: the session was revoked"},
		{"keyring locked", with(ready("a", time.Minute, 300), func(a *ctl.AccountStatus) { a.Login.Secrets = "locked" }), "keyring locked"},
		{"keyring unavailable", with(ready("a", time.Minute, 300), func(a *ctl.AccountStatus) { a.Login.Secrets = service.SecretsKeyringUnavailable }), "keyring unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ui.Build(status(tt.acct), now).Accounts[0].Short; got != tt.want {
				t.Errorf("Short = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAccountFields(t *testing.T) {
	a := ready("a", time.Minute, 300)
	a.URL = "https://127.0.0.1:1/a/"
	a.Health.Calendars = []service.CalendarHealth{{Name: "Home", SyncedAt: ago(30 * time.Minute)}, {Name: "Work", SyncedAt: ago(5 * time.Minute)}}
	s := status(a)
	s.Listener = &ctl.Listener{Addr: "127.0.0.1:1", URL: "https://127.0.0.1:1", TLS: true, Fingerprint: "AA:BB"}
	v := ui.Build(s, now)
	got := v.Accounts[0]
	if got.Username != "a@proton.test" || got.Address != "a@proton.test" || got.URL != a.URL || got.Fingerprint != "AA:BB" {
		t.Errorf("credentials: %+v", got)
	}
	if !got.SignedIn || got.Pending || !got.CalDAV || !got.MCP || got.ID != "a" || v.Listener != s.Listener {
		t.Errorf("flags: %+v", got)
	}
	for _, tc := range []struct {
		on   bool
		mode service.MCPMode
		want service.MCPMode
	}{
		{true, service.MCPReadWrite, service.MCPReadWrite},
		{true, service.MCPReadOnly, service.MCPReadOnly},
		{true, "", service.MCPReadWrite}, // a daemon before the read-only mode
		{false, service.MCPOff, service.MCPOff},
		{false, "", service.MCPOff},
	} {
		b := a
		b.MCP, b.MCPMode = tc.on, tc.mode
		if got := ui.Build(status(b), now).Accounts[0]; got.MCP != tc.on || got.MCPMode != tc.want || !got.CalDAV {
			t.Errorf("mcp %v, mode %q: flags %+v, want MCP %v, mode %q, CalDAV true", tc.on, tc.mode, got, tc.on, tc.want)
		}
	}
	if got.LastSync == nil || !got.LastSync.Equal(a.Health.LastPass.At) {
		t.Errorf("LastSync = %v, want the last pass %v", got.LastSync, a.Health.LastPass.At)
	}
	if len(got.Calendars) != 2 || got.Calendars[0].LastSync != "synced 30 min ago" {
		t.Errorf("calendars = %+v", got.Calendars)
	}
	s.Listener = &ctl.Listener{Addr: "127.0.0.1:1", URL: "http://127.0.0.1:1", Fingerprint: "stale"}
	if fp := ui.Build(s, now).Accounts[0].Fingerprint; fp != "" {
		t.Errorf("Fingerprint without TLS = %q, want empty", fp)
	}
}

// A calendar is tagged read-only while its write gate is closed or
// undecided, with the gate's reason as its info; a gate not known yet (no
// client read the calendar, so its keys were not loaded) tags nothing, since
// the first write loads them. The colour passes through.
func TestCalendarReadOnlyFromGate(t *testing.T) {
	a := ready("a", time.Minute, 300)
	a.Health.Calendars = []service.CalendarHealth{
		{Name: "Open", Gate: "open", GateReason: "stale reason", Color: "#3F51B5", SyncedAt: ago(7 * time.Minute)},
		{Name: "Closed", Gate: "closed", GateReason: "our member lacks the Write permission", Error: "boom"},
		{Name: "Undecided", Gate: "undecided", GateReason: "the calendar keys did not unlock"},
		{Name: "Unknown", Gate: "unknown", GateReason: "the keys were not loaded yet"},
	}
	cals := ui.Build(status(a), now).Accounts[0].Calendars
	want := []ui.CalendarView{
		{Name: "Open", Color: "#3F51B5", LastSync: "synced 7 min ago"},
		{Name: "Closed", ReadOnly: true, Info: "our member lacks the Write permission", Error: "boom"},
		{Name: "Undecided", ReadOnly: true, Info: "the calendar keys did not unlock"},
		{Name: "Unknown"},
	}
	if len(cals) != len(want) {
		t.Fatalf("calendars = %+v", cals)
	}
	for i := range want {
		if cals[i] != want[i] {
			t.Errorf("calendar %d = %+v, want %+v", i, cals[i], want[i])
		}
	}
}

func TestNotifyOncePerOccurrence(t *testing.T) {
	var n ui.Notifier
	bad := ready("a", time.Minute, 300)
	bad.Alerts = []ctl.Alert{errAlert("a", ctl.CodeNeedsLogin)}
	bad.Phase = "needs-login"
	v := ui.Build(status(bad), now)
	if got := n.Next(v); len(got) != 1 {
		t.Fatalf("first view: %d notifications, want 1", len(got))
	}
	if got := n.Next(v); len(got) != 0 {
		t.Fatalf("same view again: %d notifications, want 0", len(got))
	}
	if got := n.Next(ui.Build(status(ready("a", time.Minute, 300)), now)); len(got) != 0 {
		t.Fatalf("cleared: %d notifications, want 0", len(got))
	}
	if got := n.Next(v); len(got) != 1 {
		t.Fatalf("back again: %d notifications, want 1", len(got))
	}
	// Another account with the same code is its own occurrence.
	other := bad
	other.ID, other.Address = "b", "b@proton.test"
	other.Alerts = []ctl.Alert{errAlert("b", ctl.CodeNeedsLogin)}
	if got := n.Next(ui.Build(status(bad, other), now)); len(got) != 1 || got[0].Account != "b" {
		t.Fatalf("second account: %+v, want one for b", got)
	}
}

// A notification the desktop refused (its daemon not up yet at login) is
// offered again at the next view: only a delivered alert counts as seen.
func TestNotifyOffersAnUnsentAlertAgain(t *testing.T) {
	var n ui.Notifier
	bad := ready("a", time.Minute, 300)
	bad.Alerts = []ctl.Alert{errAlert("a", ctl.CodeNeedsLogin)}
	bad.Phase = "needs-login"
	v := ui.Build(status(bad), now)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	failed := ui.Send(log, n.Next(v), func(ui.Notification) error { return errors.New("no notification server") })
	if len(failed) != 1 || failed[0].Code != ctl.CodeNeedsLogin {
		t.Fatalf("Send returned %+v, want the one that failed", failed)
	}
	n.Unsent(failed)
	got := n.Next(v)
	if len(got) != 1 || got[0].Code != ctl.CodeNeedsLogin {
		t.Fatalf("next view after a failed send: %+v, want the alert again", got)
	}
	if failed := ui.Send(log, got, func(ui.Notification) error { return nil }); len(failed) != 0 {
		t.Fatalf("failed = %+v", failed)
	}
	n.Unsent(nil)
	if got := n.Next(v); len(got) != 0 {
		t.Fatalf("after a delivery: %+v, want none (once per occurrence)", got)
	}
}

func TestNotifyTitleAndBody(t *testing.T) {
	var n ui.Notifier
	a := ready("a", time.Minute, 300)
	a.Alerts = []ctl.Alert{errAlert("a", ctl.CodeKeyringLocked)}
	got := n.Next(ui.Build(status(a), now))
	if len(got) != 1 || got[0].Title != "a@proton.test" || got[0].Account != "a" ||
		!strings.Contains(got[0].Body, "msg keyring-locked") || !strings.Contains(got[0].Body, "fix keyring-locked") {
		t.Fatalf("notification = %+v", got)
	}
}

func TestNotifyCodes(t *testing.T) {
	for code, want := range map[string]bool{
		ctl.CodeNeedsLogin: true, ctl.CodeNeedsCaptcha: true, ctl.CodeHumanVerification: true,
		ctl.CodeKeyringLocked: true, ctl.CodeKeyringUnavailable: true, ctl.CodeKeyUnavailable: true,
		ctl.CodeAnswerOutcomeUnknown: true, ctl.CodeAnswerNotRecorded: true, ctl.CodeMailScopeMissing: true,
		ctl.CodeAliasMailUnread: true,
		ctl.CodeAccountStopped:  false, ctl.CodeTLSExpired: false, ctl.CodeClientsUnreadable: false,
	} {
		var n ui.Notifier
		a := ready("a", time.Minute, 300)
		a.Alerts = []ctl.Alert{errAlert("a", code)}
		if got := len(n.Next(ui.Build(status(a), now))) == 1; got != want {
			t.Errorf("%s: notified = %v, want %v", code, got, want)
		}
	}
}

// Two pending answers raise the same alert code twice: the person is told
// once, and told again only after the alert cleared (the Notifier keys on
// account and code, documented in docs/desktop.md).
func TestNotifyAnswerAlertOncePerAccountAndCode(t *testing.T) {
	var n ui.Notifier
	a := ready("a", time.Minute, 300)
	a.Alerts = []ctl.Alert{errAlert("a", ctl.CodeAnswerNotRecorded), errAlert("a", ctl.CodeAnswerNotRecorded)}
	if got := n.Next(ui.Build(status(a), now)); len(got) != 1 || got[0].Code != ctl.CodeAnswerNotRecorded {
		t.Fatalf("two alerts of one code: %+v, want one notification", got)
	}
	if got := n.Next(ui.Build(status(a), now)); len(got) != 0 {
		t.Fatalf("same alerts again: %+v, want none", got)
	}
}

// A stalled sync is a warning in the ctl rules, and still notifies.
func TestNotifyStalledSyncWarning(t *testing.T) {
	a := ready("a", time.Minute, 30)
	a.Health.Since = ago(time.Hour)
	a.Health.Calendars = []service.CalendarHealth{{ID: "c1", Name: "Home", SyncedAt: ago(time.Hour)}}
	a.Alerts = ctl.Alerts(ctl.AlertInput{Account: "a", Login: a.Login, Health: a.Health, Now: now})
	if len(a.Alerts) != 1 || a.Alerts[0].Code != ctl.CodeSyncStalled || a.Alerts[0].Severity != ctl.SeverityWarning {
		t.Fatalf("control: alerts = %+v, want one sync-stalled warning", a.Alerts)
	}
	var n ui.Notifier
	got := n.Next(ui.Build(status(a), now))
	if len(got) != 1 || got[0].Title != "a@proton.test" || !strings.Contains(got[0].Body, "no successful sync of Home") {
		t.Fatalf("notifications = %+v, want the stalled sync", got)
	}
}

// A pending add (a first login waiting for its CAPTCHA or 2FA code) is not
// notified: the wizard, or the pcb login that started it, is on that step,
// and a click on the notification would only take the window off it (live
// 2026-11-13, F2). Once the account is no longer pending its alerts notify.
func TestNotifySkipsAPendingAdd(t *testing.T) {
	var n ui.Notifier
	a := ready("a", time.Minute, 300)
	a.Pending, a.Phase, a.Login.Phase = true, "needs-captcha", "needs-captcha"
	a.Alerts = []ctl.Alert{errAlert("a", ctl.CodeNeedsCaptcha)}
	if got := n.Next(ui.Build(status(a), now)); len(got) != 0 {
		t.Fatalf("a pending add notified: %+v", got)
	}
	a.Pending = false // the same alert on an account that exists
	if got := n.Next(ui.Build(status(a), now)); len(got) != 1 || got[0].Account != "a" {
		t.Fatalf("an existing account's needs-captcha: %+v, want one notification", got)
	}
}

// Each notification sent is logged at Info with its alert and the
// account's local ID, never its title (the address) or body; a failure is a
// Warn (live 2026-11-13, F3).
func TestSendLogsEachNotification(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	notes := []ui.Notification{
		{Account: "a1b2c3d4", Code: ctl.CodeKeyringLocked, Title: "alice@proton.test", Body: "the desktop keyring is locked"},
		{Account: "", Code: ctl.CodeNeedsLogin, Title: "pcb", Body: "not logged in"},
	}
	var sent []string
	ui.Send(log, notes, func(n ui.Notification) error {
		sent = append(sent, n.Code)
		if n.Account == "" {
			return errors.New("no notification server")
		}
		return nil
	})
	if !slices.Equal(sent, []string{ctl.CodeKeyringLocked, ctl.CodeNeedsLogin}) {
		t.Fatalf("sent %v", sent)
	}
	out := buf.String()
	for _, want := range []string{
		`level=INFO msg="notification sent" alert=keyring-locked account=a1b2c3d4`,
		`level=WARN msg="notification failed" alert=needs-login account="" err="no notification server"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "@") || strings.Contains(out, "keyring is locked") {
		t.Errorf("the log holds the title or the body:\n%s", out)
	}
}

func TestNotifyIgnoresOtherCodes(t *testing.T) {
	var n ui.Notifier
	a := ready("a", time.Minute, 300)
	a.Alerts = []ctl.Alert{{Account: "a", Code: ctl.CodeWriteGateUndecided, Severity: ctl.SeverityWarning, Message: "m", Fix: "f"}}
	if got := n.Next(ui.Build(status(a), now)); len(got) != 0 {
		t.Fatalf("an unlisted warning notified: %+v", got)
	}
}

func TestNotifierIsSafeConcurrently(t *testing.T) {
	var n ui.Notifier
	a := ready("a", time.Minute, 300)
	a.Alerts = []ctl.Alert{errAlert("a", ctl.CodeNeedsLogin)}
	v := ui.Build(status(a), now)
	var wg sync.WaitGroup
	var total atomic.Int32
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				total.Add(int32(len(n.Next(v))))
			}
		}()
	}
	wg.Wait()
	if total.Load() != 1 {
		t.Errorf("%d notifications for one occurrence, want 1", total.Load())
	}
}

// An existing account's relogin asking for a CAPTCHA (a pending add is not
// notified at all: TestNotifySkipsAPendingAdd).
func TestNotificationCarriesNoSecret(t *testing.T) {
	const token = "SECRETTOKEN123"
	acct := ctl.AccountStatus{
		AccountInfo: service.AccountInfo{ID: "a", Address: "a@proton.test", Phase: "needs-captcha"},
		Login:       service.Status{Phase: "needs-captcha", CaptchaURL: "https://verify.example/captcha?token=" + token},
	}
	acct.Alerts = ctl.Alerts(ctl.AlertInput{Account: "a", Login: acct.Login, Now: now})
	if !strings.Contains(acct.Alerts[0].Message, token) {
		t.Fatalf("control: the alert no longer holds the token: %+v", acct.Alerts[0])
	}
	var n ui.Notifier
	got := n.Next(ui.Build(status(acct), now))
	if len(got) != 1 {
		t.Fatalf("notifications = %+v, want 1", got)
	}
	if all := got[0].Title + got[0].Body; strings.Contains(all, token) || strings.Contains(all, "verify.example") {
		t.Errorf("the notification holds the captcha URL: %+v", got[0])
	}
	if !strings.Contains(got[0].Body, "CAPTCHA") {
		t.Errorf("body = %q, want it to say what is asked", got[0].Body)
	}
}

func TestViewBridgeStopped(t *testing.T) {
	l := newLab(t)
	kill := make(chan struct{})
	var calls int
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, Listen: func(network, addr string) (net.Listener, error) {
		ln, err := net.Listen(network, addr)
		if calls++; err != nil || calls > 1 {
			return ln, err
		}
		return &dyingListener{Listener: ln, kill: kill, closed: make(chan struct{})}, nil
	}})
	t.Cleanup(func() { _ = b.Stop() })
	if err := b.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.login(t, b)
	if v := b.View(t.Context(), time.Now()); v.Bridge != "" || len(v.Accounts) != 1 {
		t.Fatalf("running: Bridge=%q accounts=%d", v.Bridge, len(v.Accounts))
	}
	close(kill)
	deadline := time.Now().Add(30 * time.Second) // a hang guard, not a deadline
	for b.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	v := b.View(t.Context(), time.Now())
	if want := "bridge stopped: " + b.Err().Error(); v.Bridge != want || !strings.Contains(v.Bridge, "listener failed") {
		t.Errorf("Bridge = %q, want %q", v.Bridge, want)
	}
	if v.Tray != ui.TrayAttention {
		t.Errorf("Tray = %q, want attention", v.Tray)
	}
}

// credsOK says whether the account URL accepts password.
func (l *lab) status(t *testing.T, b *ui.Bridge, id, password string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://"+b.Info().Addr+service.AccountPath(id), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("a@proton.test", password)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestPasswordCreatesDefaultWhenMissing(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	api, _, err := b.Hub().Account(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := api.RemoveClient(t.Context(), "default"); err != nil {
		t.Fatalf("the login made no default client: %v", err)
	}
	pw, err := ui.NewActions(b).Password(t.Context(), id)
	if err != nil || pw == "" {
		t.Fatalf("Password = %q, %v", pw, err)
	}
	if got := l.status(t, b, id, pw); got == http.StatusUnauthorized {
		t.Errorf("the created password is refused: %d", got)
	}
	again, err := ui.NewActions(b).Password(t.Context(), id)
	if err != nil || again != pw {
		t.Errorf("a second Password = %q, %v; want the same %q (no second client)", again, err, pw)
	}
	list, _ := api.Clients(t.Context())
	if len(list) != 1 {
		t.Errorf("clients = %+v, want one", list)
	}
}

func TestNewPasswordStopsTheOldOne(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	act := ui.NewActions(b)
	old, err := act.Password(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := l.status(t, b, id, old); got == http.StatusUnauthorized {
		t.Fatalf("control: the shown password is refused: %d", got)
	}
	fresh, err := act.NewPassword(t.Context(), id)
	if err != nil || fresh == "" || fresh == old {
		t.Fatalf("NewPassword = %q, %v (old %q)", fresh, err, old)
	}
	if got := l.status(t, b, id, old); got != http.StatusUnauthorized {
		t.Errorf("the old password answers %d, want 401", got)
	}
	if got := l.status(t, b, id, fresh); got == http.StatusUnauthorized {
		t.Errorf("the new password is refused: %d", got)
	}
}

func TestAccountActionsGoThroughTheHub(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	act := ui.NewActions(b)
	if err := act.SetCalDAV(t.Context(), id, false); err != nil {
		t.Fatalf("SetCalDAV: %v", err)
	}
	if got := b.Hub().Accounts()[0].CalDAV; got {
		t.Errorf("CalDAV = true after SetCalDAV(false)")
	}
	if err := act.SetMCP(t.Context(), id, service.MCPOff); err != nil {
		t.Fatalf("SetMCP: %v", err)
	}
	if got := b.Hub().Accounts()[0]; got.MCP || got.CalDAV {
		t.Errorf("after SetMCP(off): %+v, want MCP and CalDAV off", got)
	}
	if _, err := act.SignOut(t.Context(), id); err != nil {
		t.Fatalf("SignOut: %v", err)
	}
	if got := b.Hub().Accounts()[0].Phase; got == "ready" {
		t.Errorf("Phase = %q after SignOut", got)
	}
	if err := act.Remove(t.Context(), id); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if n := len(b.Hub().Accounts()); n != 0 {
		t.Errorf("%d accounts after Remove", n)
	}
}

// The window's trusted-members actions are the account's: a key that does
// not parse, or holds private material, is refused with the reason, a good
// public key lands in the view with its fingerprint, and a remove takes the
// member back out of it.
func TestTrustActionsGoThroughTheHub(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	act := ui.NewActions(b)
	if _, err := act.TrustAdd(t.Context(), id, "bob@partner.org", "not a key"); err == nil {
		t.Fatal("TrustAdd with a key that does not parse succeeded")
	}
	key, err := crypto.GenerateKey("Bob", "bob@partner.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := act.TrustAdd(t.Context(), "no-such-account", "bob@partner.org", pub); err == nil {
		t.Error("TrustAdd on no account succeeded")
	}
	if _, err := act.TrustAdd(t.Context(), id, "bob@partner.org", pub); err != nil {
		t.Fatalf("TrustAdd: %v", err)
	}
	shown := func() []service.TrustedMemberView {
		t.Helper()
		return b.View(t.Context(), time.Now()).Accounts[0].Trusted
	}
	if got := shown(); len(got) != 1 || got[0].Email != "bob@partner.org" || got[0].Fingerprint != key.GetFingerprint() {
		t.Fatalf("Trusted = %+v after the add, want bob with his fingerprint", got)
	}
	priv, err := key.Armor()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := act.TrustAdd(t.Context(), id, "bob@partner.org", priv); err == nil {
		t.Error("TrustAdd with a private key succeeded")
	}
	if err := act.TrustRemove(t.Context(), id, "bob@partner.org"); err != nil {
		t.Fatalf("TrustRemove: %v", err)
	}
	if got := shown(); len(got) != 0 {
		t.Errorf("Trusted = %+v after the remove, want none", got)
	}
	if err := act.TrustRemove(t.Context(), id, "bob@partner.org"); err == nil {
		t.Error("TrustRemove of a member no longer trusted succeeded")
	}
}

// The window's trusted-members fetch is the account's too: the lookup shows
// the fingerprint Proton's key server returns and pins nothing, and the
// fetch pins only on the confirmed fingerprint, so a key rotated between
// the two is caught.
func TestTrustLookupAndFetchGoThroughTheHub(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	act := ui.NewActions(b)
	key, err := crypto.GenerateKey("Bob", "bob@partner.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	l.f.SetPKSKey("bob@partner.org", pub)
	shown := func() []service.TrustedMemberView {
		t.Helper()
		return b.View(t.Context(), time.Now()).Accounts[0].Trusted
	}
	// The lookup returns the fingerprint and pins nothing.
	kv, err := act.TrustLookup(t.Context(), id, " Bob@Partner.org ")
	if err != nil {
		t.Fatalf("TrustLookup: %v", err)
	}
	if kv.Email != "bob@partner.org" || kv.Fingerprint != key.GetFingerprint() {
		t.Errorf("TrustLookup = %+v, want bob@partner.org with %q", kv, key.GetFingerprint())
	}
	if got := shown(); len(got) != 0 {
		t.Fatalf("the lookup pinned %+v, want none", got)
	}
	if _, err := act.TrustLookup(t.Context(), "no-such-account", "bob@partner.org"); err == nil {
		t.Error("TrustLookup on no account succeeded")
	}
	if _, err := act.TrustLookup(t.Context(), id, "nobody@partner.org"); err == nil {
		t.Error("TrustLookup of an address without a key succeeded")
	}
	// The fetch pins only on the confirmed fingerprint.
	if _, err := act.TrustFetch(t.Context(), id, "bob@partner.org", "0000"); err == nil {
		t.Error("TrustFetch with a wrong fingerprint succeeded")
	}
	if got := shown(); len(got) != 0 {
		t.Errorf("a mismatch pinned %+v, want none", got)
	}
	view, err := act.TrustFetch(t.Context(), id, "bob@partner.org", key.GetFingerprint())
	if err != nil {
		t.Fatalf("TrustFetch: %v", err)
	}
	if view.Email != "bob@partner.org" || view.Fingerprint != key.GetFingerprint() {
		t.Errorf("TrustFetch = %+v, want bob with his fingerprint", view)
	}
	if got := shown(); len(got) != 1 || got[0].Email != "bob@partner.org" || got[0].Fingerprint != key.GetFingerprint() {
		t.Errorf("Trusted = %+v after the fetch, want bob with his fingerprint", got)
	}
}

// The answers switch is told as it stands: on, off, and off too when the
// call fails for the unfinished answers it could not end.
func TestSetAnswersTellsTheSwitchAsItStands(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	act := ui.NewActions(b)
	if on, err := act.SetAnswers(t.Context(), id, true); err != nil || !on {
		t.Fatalf("SetAnswers(on) = %t, %v", on, err)
	}
	if on, err := act.SetAnswers(t.Context(), "no-such-account", false); err == nil || !on {
		t.Errorf("SetAnswers(off) of no account = %t, %v; want the switch unchanged and an error", on, err)
	}
	sealed := filepath.Join(l.dirs.State, "accounts", id, "answers.sealed")
	if err := os.WriteFile(sealed, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if on, err := act.SetAnswers(t.Context(), id, false); err == nil || on {
		t.Errorf("SetAnswers(off) with answers it cannot end = %t, %v; want off and an error", on, err)
	}
	if b.Hub().Accounts()[0].Answers {
		t.Error("precondition: the switch is still on")
	}
}

// The window's aliases switch is the account's: the action sets it, a refusal
// leaves it off with Proton's reason, and the view shows what another program
// (pcb account aliases) set.
func TestAliasesSwitchIsTheAccounts(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	act := ui.NewActions(b)
	shown := func() bool { t.Helper(); return b.View(t.Context(), time.Now()).Accounts[0].Aliases }
	if shown() {
		t.Fatal("the switch is on by default")
	}
	l.f.DenyMail(true)
	if err := act.SetAliases(t.Context(), id, true); err == nil || !strings.Contains(err.Error(), "Proton does not let pcb read email for this account") {
		t.Errorf("SetAliases(on) without mail = %v, want Proton's refusal", err)
	}
	if shown() {
		t.Error("the switch shows on after a refusal")
	}
	l.f.DenyMail(false)
	if err := act.SetAliases(t.Context(), id, true); err != nil || !shown() || b.Hub().Accounts()[0].Answers {
		t.Errorf("SetAliases(on) = %v, shown on = %t; want on, and the answers switch left off", err, shown())
	}
	for _, on := range []bool{false, true} { // as pcb account aliases does
		if _, err := b.Hub().SetAliases(t.Context(), id, on); err != nil || shown() != on {
			t.Errorf("set to %t elsewhere (%v): shown on = %t", on, err, shown())
		}
	}
	if err := act.SetAliases(t.Context(), id, false); err != nil || b.Hub().Accounts()[0].Aliases {
		t.Errorf("SetAliases(off) = %v, want the account's switch off", err)
	}
}

func TestActionsRefuseWhenTheBridgeIsNotRunning(t *testing.T) {
	l := newLab(t)
	never := l.bridge(t, nil)
	stopped := l.start(t)
	if err := stopped.Stop(); err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string]*ui.Bridge{"never started": never, "stopped": stopped} {
		t.Run(name, func(t *testing.T) { refused(t, ui.NewActions(b)) })
	}
}

func TestActionsRefuseAfterTheDaemonEnded(t *testing.T) {
	l := newLab(t)
	kill := make(chan struct{})
	var calls int
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, Listen: func(network, addr string) (net.Listener, error) {
		ln, err := net.Listen(network, addr)
		if calls++; err != nil || calls > 1 {
			return ln, err
		}
		return &dyingListener{Listener: ln, kill: kill, closed: make(chan struct{})}, nil
	}})
	t.Cleanup(func() { _ = b.Stop() })
	if err := b.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	id := l.login(t, b)
	close(kill)
	deadline := time.Now().Add(30 * time.Second) // a hang guard, not a deadline
	for b.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if b.Err() == nil {
		t.Fatal("the daemon did not end")
	}
	act := ui.NewActions(b)
	err := act.SetCalDAV(t.Context(), id, false)
	var ee *exitcode.Error
	if !errors.As(err, &ee) || ee.Code != exitcode.Blocked || !strings.Contains(err.Error(), "the bridge is not running") || ee.Hint == "" {
		t.Errorf("SetCalDAV after the daemon ended = %v, want the Blocked not-running error with a hint", err)
	}
	refused(t, act)
}

func refused(t *testing.T, act ui.Actions) {
	t.Helper()
	for name, err := range map[string]error{
		"SignOut":     func() error { _, err := act.SignOut(context.Background(), "a"); return err }(),
		"Remove":      act.Remove(context.Background(), "a"),
		"SetCalDAV":   act.SetCalDAV(context.Background(), "a", true),
		"SetMCP":      act.SetMCP(context.Background(), "a", service.MCPReadWrite),
		"SetAnswers":  func() error { _, err := act.SetAnswers(context.Background(), "a", true); return err }(),
		"SetAliases":  act.SetAliases(context.Background(), "a", true),
		"TrustAdd":    func() error { _, err := act.TrustAdd(context.Background(), "a", "b@x", "key"); return err }(),
		"TrustRemove": act.TrustRemove(context.Background(), "a", "b@x"),
		"TrustLookup": func() error { _, err := act.TrustLookup(context.Background(), "a", "b@x"); return err }(),
		"TrustFetch":  func() error { _, err := act.TrustFetch(context.Background(), "a", "b@x", "fp"); return err }(),
		"Password":    func() error { _, err := act.Password(context.Background(), "a"); return err }(),
		"NewPassword": func() error { _, err := act.NewPassword(context.Background(), "a"); return err }(),
	} {
		if err == nil || !strings.Contains(err.Error(), "the bridge is not running") || !hasHint(err) {
			t.Errorf("%s: err = %v, want the bridge is not running", name, err)
		}
		// Restart is in Settings, not in the tray menu (review M1).
		if h := exitcode.HintOf(err); !strings.Contains(h, "Settings → Restart bridge") {
			t.Errorf("%s: hint = %q, want it to point at Settings → Restart bridge", name, h)
		}
	}
}

func hasHint(err error) bool {
	var ee *exitcode.Error
	return errors.As(err, &ee) && ee.Hint != ""
}

func TestBuildCarriesProtonInvitationSetting(t *testing.T) {
	a := ready("a", time.Minute, 300)
	if got := ui.Build(status(a), now).Accounts[0].ProtonAddsInvitations; got != nil {
		t.Errorf("unknown setting = %v, want nil", *got)
	}
	for _, want := range []bool{true, false} {
		b := ready("a", time.Minute, 300)
		b.Health.ProtonAddsInvitations = &want
		got := ui.Build(status(b), now).Accounts[0].ProtonAddsInvitations
		if got == nil || *got != want {
			t.Errorf("setting %v read as %v", want, got)
		}
	}
}

func TestBuildCarriesAnswersAndMail(t *testing.T) {
	a := ready("a", time.Minute, 300)
	v := ui.Build(status(a), now).Accounts[0]
	if v.AnswersFrom != "a@proton.test" {
		t.Errorf("AnswersFrom = %q, want the account's address", v.AnswersFrom)
	}
	if v.Answers || v.MailAvailable != nil {
		t.Errorf("defaults = answers %v, mail %v; want off and unknown", v.Answers, v.MailAvailable)
	}
	no := false
	b := ready("a", time.Minute, 300)
	b.Answers, b.Health.MailAvailable = true, &no
	v = ui.Build(status(b), now).Accounts[0]
	if !v.Answers || v.MailAvailable == nil || *v.MailAvailable {
		t.Errorf("answers %v, mail %v; want on and false", v.Answers, v.MailAvailable)
	}
}
