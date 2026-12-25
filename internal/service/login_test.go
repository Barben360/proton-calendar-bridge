package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"

	"github.com/Barben360/proton-calendar-bridge/internal/access"
	"github.com/Barben360/proton-calendar-bridge/internal/acl/acltest"
	"github.com/Barben360/proton-calendar-bridge/internal/config"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/otp"
	"github.com/Barben360/proton-calendar-bridge/internal/paths"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/auth"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

var t0 = time.Date(2026, 11, 11, 10, 0, 7, 0, time.UTC)

// clock is the injected time: Now for the service and the fake's TOTP, Sleep
// records what the service waited for without waiting.
type clock struct {
	mu    sync.Mutex
	now   time.Time
	slept []time.Duration
	// onSleep, when set, runs on every Sleep (the clock does not move by itself).
	onSleep func(d time.Duration)
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *clock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	c.slept = append(c.slept, d)
	hook := c.onSleep
	c.mu.Unlock()
	if hook != nil {
		hook(d)
	}
	return nil
}

type env struct {
	f    *protontest.Fake
	clk  *clock
	dirs paths.Dirs
	cfg  config.Config
	svc  *service.Local
	// after, when set, is the services' AfterFunc (the pending login's expiry).
	after func(time.Duration, func()) func() bool
	// logger, when set before open, is the service's Logger.
	logger *slog.Logger
}

func newEnv(t *testing.T, fo protontest.Options) *env {
	t.Helper()
	return newEnvWith(t, fo, nil)
}

// newEnvWith is newEnv with after as the service's AfterFunc.
func newEnvWith(t *testing.T, fo protontest.Options, after func(time.Duration, func()) func() bool) *env {
	t.Helper()
	e := &env{clk: &clock{now: t0}, after: after}
	fo.Now = e.clk.Now
	e.f = protontest.New(t, fo)
	root := t.TempDir()
	e.dirs = paths.Dirs{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	e.cfg = config.Defaults(e.dirs)
	e.cfg.Proton.BaseURL = e.f.URL
	e.svc = e.open(t)
	return e
}

// open starts a service on the env's dirs, closed with the test.
func (e *env) open(t *testing.T) *service.Local {
	t.Helper()
	s, err := service.NewLocal(service.Options{Dirs: e.dirs, Config: e.cfg, Now: e.clk.Now, Sleep: e.clk.Sleep, AfterFunc: e.after, Logger: e.logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func (e *env) secrets() *store.Secrets {
	return store.NewSecrets(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
}

func (e *env) accounts(t *testing.T) map[string]store.Account {
	t.Helper()
	a, err := e.secrets().Load()
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (e *env) loadState(t *testing.T) store.State {
	t.Helper()
	s, err := store.LoadState(e.dirs.State)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) req() service.LoginRequest {
	return service.LoginRequest{Username: e.f.Username, Password: e.f.Password}
}

// signIn logs in as e.req() would, but takes the session from the fake's
// pool instead of paying for SRP (about 1.5 s of CPU under -race): all that
// follows SRP (guard, keys, key passphrase, sealing, state, default client)
// runs as usual. Tests of the login itself call login.
func (e *env) signIn(t *testing.T) service.LoginResult {
	t.Helper()
	e.svc.SkipSRP(func(username string) (api.Tokens, string) { return e.f.Login(t, username), e.f.UserID(username) })
	defer e.svc.SkipSRP(nil)
	return e.login(t, e.req())
}

func (e *env) login(t *testing.T, r service.LoginRequest) service.LoginResult {
	t.Helper()
	res, err := e.svc.Login(t.Context(), r)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	return res
}

func (e *env) account(t *testing.T) store.Account {
	t.Helper()
	a, ok := e.accounts(t)[e.f.UserID(e.f.Username)]
	if !ok {
		t.Fatal("the sealed store has no account for the fake's user")
	}
	return a
}

func tokensOf(a store.Account) api.Tokens {
	return api.Tokens{UID: a.UID, AccessToken: a.AccessToken, RefreshToken: a.RefreshToken}
}

func code(t *testing.T, uri string, at time.Time) string {
	t.Helper()
	o, err := otp.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	return o.Code(at)
}

func wantExit(t *testing.T, err error, c exitcode.Code) *exitcode.Error {
	t.Helper()
	var ee *exitcode.Error
	if !errors.As(err, &ee) {
		t.Fatalf("error = %#v, want an *exitcode.Error", err)
	}
	if ee.Code != c {
		t.Fatalf("exit code = %d (%v), want %d", ee.Code, err, c)
	}
	return ee
}

// sessionAlive reports whether tok still authenticates on the fake.
func sessionAlive(t *testing.T, e *env, tok api.Tokens) bool {
	t.Helper()
	c := api.New(tok, api.Options{BaseURL: e.f.URL, HTTP: &http.Client{Timeout: 5 * time.Second}})
	return c.Get(t.Context(), "/core/v4/users", nil, nil) == nil
}

func TestLoginPasswordOnlyReady(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	res := e.login(t, e.req())
	if res.State != service.StateReady || res.AccountID != e.f.UserID(e.f.Username) || res.Username != e.f.Username {
		t.Fatalf("result = %+v", res)
	}
	a := e.account(t)
	if a.Username != e.f.Username || a.UID == "" || a.AccessToken == "" || a.RefreshToken == "" || len(a.KeyPass) == 0 {
		t.Errorf("sealed account is incomplete: username %q, uid %t, access %t, refresh %t, keypass %d bytes",
			a.Username, a.UID != "", a.AccessToken != "", a.RefreshToken != "", len(a.KeyPass))
	}
	if a.Relogin != nil {
		t.Error("Relogin is stored without the opt-in")
	}
	st := e.loadState(t)
	if st.Phase != store.PhaseReady || st.AccountID != res.AccountID || !st.LastLogin.Equal(t0) || st.Captcha != nil || st.Unattended {
		t.Errorf("state = %+v", st)
	}
}

// A refresh during the key calls rotates the tokens: the sealed ones must be
// the fresh pair, not the spent refresh token SRP returned.
func TestLoginSealsTokensRefreshedDuringKeyCalls(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.f.FailNext("GET", "/core/v4/keys/salts", 401, 401, 0)
	e.login(t, e.req())
	if n := e.f.Calls("POST", "/auth/v4/refresh"); n != 1 {
		t.Fatalf("%d refreshes during the login, want 1", n)
	}
	if !sessionAlive(t, e, tokensOf(e.account(t))) {
		t.Error("the sealed session is not the live one")
	}
}

func TestLoginWithTOTPURI(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	r := e.req()
	r.TOTP = e.f.TOTPURI
	if res := e.login(t, r); res.State != service.StateReady {
		t.Fatalf("state = %q, want ready", res.State)
	}
	if n := e.f.Calls("POST", "/auth/v4/2fa"); n != 1 {
		t.Errorf("%d 2FA requests, want 1", n)
	}
	if e.account(t).UID == "" {
		t.Error("nothing sealed")
	}
}

func TestLoginWithStaticTOTPCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	r := e.req()
	r.TOTP = code(t, e.f.TOTPURI, t0)
	if res := e.login(t, r); res.State != service.StateReady {
		t.Fatalf("state = %q, want ready", res.State)
	}
}

func TestLoginNeedsTOTPThenSubmit(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	res := e.login(t, e.req())
	if res.State != service.StateNeedsTOTP {
		t.Fatalf("state = %q, want needs-totp", res.State)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Fatal("secrets sealed before the code was verified")
	}
	if st, err := e.svc.Status(t.Context()); err != nil || st.Phase != "needs-totp" {
		t.Errorf("Status = %+v, %v; want phase needs-totp", st, err)
	}
	res, err := e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, t0))
	if err != nil || res.State != service.StateReady {
		t.Fatalf("SubmitTOTP = %+v, %v", res, err)
	}
	if e.account(t).KeyPass == nil {
		t.Error("nothing sealed after SubmitTOTP")
	}
	if n := e.f.Calls("POST", "/auth/v4"); n != 1 {
		t.Errorf("%d POST /auth/v4, want exactly 1 (no second SRP)", n)
	}
	if st, _ := e.svc.Status(t.Context()); st.Phase != "ready" {
		t.Errorf("phase after SubmitTOTP = %q, want ready", st.Phase)
	}
}

func TestSubmitTOTPWithoutPendingIsMustAct(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	_, err := e.svc.SubmitTOTP(t.Context(), "123456")
	if ee := wantExit(t, err, exitcode.MustAct); ee.Hint == "" {
		t.Error("no hint")
	}
}

func TestSubmitTOTPMalformedIsUsage(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	e.login(t, e.req())
	_, err := e.svc.SubmitTOTP(t.Context(), "not a code")
	_ = wantExit(t, err, exitcode.Usage)
	// The pending login survives a malformed code.
	if _, err := e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, t0)); err != nil {
		t.Fatalf("SubmitTOTP after a malformed code: %v", err)
	}
}

func TestTOTPRetryKeepsPendingLogin(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	e.login(t, e.req())
	for _, left := range []string{"2 tries left", "1 tries left"} {
		_, err := e.svc.SubmitTOTP(t.Context(), "000000")
		if ee := wantExit(t, err, exitcode.MustAct); !strings.Contains(ee.Hint, "enter the current code again") || !strings.Contains(ee.Hint, left) {
			t.Errorf("hint = %q, want it to say %q", ee.Hint, left)
		}
	}
	res, err := e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, t0))
	if err != nil || res.State != service.StateReady {
		t.Fatalf("SubmitTOTP = %+v, %v", res, err)
	}
	if n := e.f.Calls("POST", "/auth/v4"); n != 1 {
		t.Errorf("%d POST /auth/v4, want 1 (no new login)", n)
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 0 {
		t.Errorf("%d revocations, want 0", n)
	}
}

func TestTOTPThirdRejectionAbortsSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	e.login(t, e.req())
	for range 2 {
		if _, err := e.svc.SubmitTOTP(t.Context(), "000000"); err == nil {
			t.Fatal("a wrong code was accepted")
		}
	}
	_, err := e.svc.SubmitTOTP(t.Context(), "000000")
	ee := wantExit(t, err, exitcode.MustAct)
	if !strings.Contains(ee.Error(), "cancelled") {
		t.Errorf("message = %q, want it to say the login was cancelled", ee.Error())
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d revocations, want 1", n)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("secrets sealed after rejected codes")
	}
	// Nothing is pending any more.
	_, err = e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, t0))
	_ = wantExit(t, err, exitcode.MustAct)
	if st, _ := e.svc.Status(t.Context()); st.Phase == "needs-totp" {
		t.Error("Status still reports a pending login")
	}
}

// failStateOnSleep makes the next state.json write fail: during the 2FA wait
// (after SRP, before the sealing) it replaces state.json by a directory. The
// clock is placed 3 s before a TOTP period ends so the wait happens.
func failStateOnSleep(t *testing.T, e *env) {
	t.Helper()
	e.clk.advance(80 * time.Second) // 10:01:27, 3 s before the period ends
	e.clk.onSleep = func(d time.Duration) {
		e.clk.advance(d)
		p := filepath.Join(e.dirs.State, "state.json")
		if err := os.RemoveAll(p); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Error(err)
		}
	}
}

func TestStateWriteFailureKeepsPreviousSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	r := e.req()
	r.TOTP = e.f.TOTPURI
	e.login(t, r)
	before := e.account(t)
	failStateOnSleep(t, e)
	_, err := e.svc.Login(t.Context(), r)
	_ = wantExit(t, err, exitcode.Blocked)
	after := e.account(t)
	if after.UID != before.UID || after.AccessToken != before.AccessToken || string(after.KeyPass) != string(before.KeyPass) {
		t.Error("the stored account changed after a failed attempt")
	}
	if !sessionAlive(t, e, tokensOf(before)) {
		t.Error("the previously stored session was revoked")
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d revocations, want 1 (the new session only)", n)
	}
}

func TestStateWriteFailureOnFirstLoginSealsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	failStateOnSleep(t, e)
	r := e.req()
	r.TOTP = e.f.TOTPURI
	_, err := e.svc.Login(t.Context(), r)
	_ = wantExit(t, err, exitcode.Blocked)
	if accs, lerr := e.secrets().Load(); lerr != nil || len(accs) != 0 {
		t.Errorf("secrets = %d accounts, %v; want an empty store", len(accs), lerr)
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d revocations, want 1", n)
	}
}

func TestLoginCaptchaRecordsState(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{Captcha: "chal-123"})
	res := e.login(t, e.req())
	if res.State != service.StateNeedsCaptcha || res.CaptchaToken != "chal-123" || !strings.Contains(res.CaptchaURL, "verify.proton.me") || !strings.Contains(res.CaptchaURL, "chal-123") {
		t.Fatalf("result = %+v", res)
	}
	st := e.loadState(t)
	if st.Phase != store.PhaseNeedsCaptcha || st.Captcha == nil || st.Captcha.Token != "chal-123" || st.Captcha.URL != res.CaptchaURL {
		t.Errorf("state = %+v", st)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("secrets sealed on a CAPTCHA")
	}
	if n := e.f.Calls("POST", "/auth/v4"); n != 1 {
		t.Errorf("%d POST /auth/v4, want 1", n)
	}
}

func TestCaptchaResumeWaitsOutGuard(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{Captcha: "chal-123"})
	res := e.login(t, e.req())
	e.clk.advance(3 * time.Second)
	r := e.req()
	r.CaptchaToken = res.CaptchaToken
	res = e.login(t, r)
	if res.State != service.StateReady {
		t.Fatalf("state = %q, want ready", res.State)
	}
	if len(e.clk.slept) != 1 || e.clk.slept[0] != 7*time.Second {
		t.Errorf("Sleep calls = %v, want [7s]: the CAPTCHA retry's 10 s floor", e.clk.slept)
	}
	if st := e.loadState(t); st.Phase != store.PhaseReady || st.Captcha != nil {
		t.Errorf("state = %+v, want ready without captcha", st)
	}
	st, _ := e.svc.Status(t.Context())
	if st.CaptchaURL != "" {
		t.Errorf("Status.CaptchaURL = %q after the CAPTCHA was solved", st.CaptchaURL)
	}
}

// A CAPTCHA solved in 30 s is retried at once: the retry is spaced by
// loginguard.CaptchaRetryInterval, not the minute every other login waits.
// The retry still stamps the guard, so a plain login right after it waits
// the full minute.
func TestCaptchaRetryIsNotHeldForAMinute(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{Captcha: "chal-123"})
	t0 := e.clk.Now()
	res := e.login(t, e.req())
	if want := t0.Add(10 * time.Second); !res.CaptchaRetryAt.Equal(want) {
		t.Errorf("CaptchaRetryAt = %v, want %v (the attempt's stamp + 10 s)", res.CaptchaRetryAt, want)
	}
	e.clk.advance(30 * time.Second)
	r := e.req()
	r.CaptchaToken = res.CaptchaToken
	if res = e.login(t, r); res.State != service.StateReady {
		t.Fatalf("state = %q, want ready", res.State)
	}
	if len(e.clk.slept) != 0 {
		t.Errorf("Sleep calls = %v, want none 30 s after the CAPTCHA", e.clk.slept)
	}
	if n := e.f.Calls("POST", "/auth/v4"); n != 2 {
		t.Errorf("%d POST /auth/v4, want 2", n)
	}

	e.clk.advance(10 * time.Second)
	_, err := e.svc.Login(t.Context(), e.req())
	if ee := wantExit(t, err, exitcode.Blocked); ee.Hint != "retry in 50s" {
		t.Errorf("plain login 10 s after the CAPTCHA retry: hint %q, want %q", ee.Hint, "retry in 50s")
	}
}

// Only the token of the CAPTCHA Proton asked for earns the short spacing: a
// made-up one waits out the full minute (it cannot get around the guard).
func TestUnknownCaptchaTokenWaitsTheMinute(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	e.clk.advance(10 * time.Second)
	r := e.req()
	r.CaptchaToken = "made-up"
	_, _ = e.svc.Login(t.Context(), r)
	if len(e.clk.slept) != 1 || e.clk.slept[0] != 50*time.Second {
		t.Errorf("Sleep calls = %v, want [50s]: an unknown token is spaced by the minute", e.clk.slept)
	}
}

// A CAPTCHA met while the stored login is ready leaves state.json as it was;
// the token is still known in memory, so its retry is spaced by 10 s.
func TestCaptchaWhileReadyRetriesSoon(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	e.clk.advance(time.Minute)
	e.f.SetCaptchaFor(e.f.Username, "chal-ready")
	res := e.login(t, e.req())
	if res.State != service.StateNeedsCaptcha || e.loadState(t).Phase != store.PhaseReady {
		t.Fatalf("state %q, stored phase %q; want a CAPTCHA over a ready state", res.State, e.loadState(t).Phase)
	}
	e.clk.advance(30 * time.Second)
	r := e.req()
	r.CaptchaToken = res.CaptchaToken
	if res = e.login(t, r); res.State != service.StateReady {
		t.Fatalf("retry: state %q, want ready", res.State)
	}
	if len(e.clk.slept) != 0 {
		t.Errorf("Sleep calls = %v, want none 30 s after the CAPTCHA", e.clk.slept)
	}
}

func TestLoginTooSoonIsBlocked(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	before := e.f.Calls("POST", "/auth/v4")
	e.clk.advance(10 * time.Second)
	_, err := e.svc.Login(t.Context(), e.req())
	ee := wantExit(t, err, exitcode.Blocked)
	if ee.Hint != "retry in 50s" {
		t.Errorf("hint = %q, want %q", ee.Hint, "retry in 50s")
	}
	if n := e.f.Calls("POST", "/auth/v4"); n != before {
		t.Errorf("%d new POST /auth/v4, want none", n-before)
	}
	if len(e.clk.slept) != 0 {
		t.Errorf("Sleep calls = %v without a CAPTCHA token", e.clk.slept)
	}
}

func TestUnattendedStoresSeed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	r := e.req()
	r.TOTP, r.UnattendedRelogin = e.f.TOTPURI, true
	e.login(t, r)
	a := e.account(t)
	if a.Relogin == nil || a.Relogin.Password != e.f.Password || a.Relogin.TOTPURI != e.f.TOTPURI {
		t.Errorf("Relogin = %+v", a.Relogin)
	}
	if !e.loadState(t).Unattended {
		t.Error("state.Unattended = false")
	}
	if st, _ := e.svc.Status(t.Context()); !st.Unattended {
		t.Error("Status.Unattended = false")
	}
}

func TestUnattendedRefusesStaticCode(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	r := e.req()
	r.TOTP, r.UnattendedRelogin = code(t, e.f.TOTPURI, t0), true
	_, err := e.svc.Login(t.Context(), r)
	ee := wantExit(t, err, exitcode.Usage)
	if !strings.Contains(ee.Hint+ee.Error(), "otpauth://") {
		t.Errorf("message %q / hint %q do not mention otpauth://", ee.Error(), ee.Hint)
	}
	if n := e.f.Calls("", "/"); n != 0 {
		t.Errorf("%d requests to the fake, want 0", n)
	}
}

func TestLoginValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	for name, r := range map[string]service.LoginRequest{
		"empty username": {Password: "x"},
		"empty password": {Username: "u"},
		"bad totp":       {Username: "u", Password: "x", TOTP: "abc"},
	} {
		_, err := e.svc.Login(t.Context(), r)
		if ee := wantExit(t, err, exitcode.Usage); ee.Hint == "" {
			t.Errorf("%s: no hint", name)
		}
	}
	if n := e.f.Calls("", "/"); n != 0 {
		t.Errorf("%d requests to the fake, want 0", n)
	}
}

func TestSecondAccountRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	e.f.AddUser("other", "other-pass")
	e.clk.advance(61 * time.Second)
	_, err := e.svc.Login(t.Context(), service.LoginRequest{Username: "other", Password: "other-pass"})
	ee := wantExit(t, err, exitcode.MustAct)
	if !strings.Contains(ee.Hint, "pcb logout") {
		t.Errorf("hint = %q, want it to name pcb logout", ee.Hint)
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d revocations, want 1 (the second account's session)", n)
	}
	acc := e.accounts(t)
	if len(acc) != 1 || acc[e.f.UserID(e.f.Username)].Username != e.f.Username {
		t.Errorf("the store changed: %d accounts", len(acc))
	}
	if !sessionAlive(t, e, tokensOf(e.account(t))) {
		t.Error("the first account's session was revoked")
	}
}

func TestReloginSameAccountReplacesSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	old := e.account(t)
	e.clk.advance(61 * time.Second)
	e.login(t, e.req())
	now := e.account(t)
	if now.UID == old.UID || now.AccessToken == old.AccessToken || now.RefreshToken == old.RefreshToken {
		t.Error("tokens were not replaced")
	}
	if sessionAlive(t, e, tokensOf(old)) {
		t.Error("the replaced session is still alive")
	}
	if !sessionAlive(t, e, tokensOf(now)) {
		t.Error("the new session does not work")
	}
	if len(e.accounts(t)) != 1 {
		t.Error("more than one account stored")
	}
}

func TestLogoutRevokesAndWipes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	acc := e.account(t)
	res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
	if err != nil || !res.WasLoggedIn || !res.Revoked {
		t.Fatalf("Logout = %+v, %v", res, err)
	}
	if sessionAlive(t, e, tokensOf(acc)) {
		t.Error("the session is still alive")
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("secrets.sealed remains")
	}
	if st := e.loadState(t); st.Phase != store.PhaseLoggedOut || st.AccountID != "" {
		t.Errorf("state = %+v", st)
	}
}

func TestLogoutWhenLoggedOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
	if err != nil || res.WasLoggedIn || res.Revoked {
		t.Fatalf("Logout = %+v, %v", res, err)
	}
	if n := e.f.Calls("", "/"); n != 0 {
		t.Errorf("%d requests to the fake, want 0", n)
	}
}

func TestLogoutClearsPendingCaptcha(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{Captcha: "chal"})
	e.login(t, e.req())
	res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
	if err != nil || res.WasLoggedIn {
		t.Fatalf("Logout = %+v, %v", res, err)
	}
	if st := e.loadState(t); st.Phase != store.PhaseLoggedOut || st.Captcha != nil {
		t.Errorf("state = %+v", st)
	}
}

func TestLogoutUnreadableStoreWipesLocally(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	acc := e.account(t)
	if err := os.Remove(e.cfg.Secrets.KeyFile); err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
	if err != nil || !res.WasLoggedIn || res.Revoked {
		t.Fatalf("Logout = %+v, %v", res, err)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("secrets.sealed remains")
	}
	if st := e.loadState(t); st.Phase != store.PhaseLoggedOut {
		t.Errorf("state = %+v", st)
	}
	if !sessionAlive(t, e, tokensOf(acc)) {
		t.Error("the session was revoked without the tokens (impossible)")
	}
}

func TestCloseAbortsPendingLogin(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{TwoFA: true})
	if res := e.login(t, e.req()); res.State != service.StateNeedsTOTP {
		t.Fatalf("state = %q", res.State)
	}
	if err := e.svc.Close(); err != nil {
		t.Fatal(err)
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d revocations, want 1", n)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("secrets sealed")
	}
	if err := e.svc.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d revocations after a second Close, want 1", n)
	}
}

func TestStatusMakesNoRequests(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{Captcha: "chal"})
	check := func(phase string) service.Status {
		t.Helper()
		st, err := e.svc.Status(t.Context())
		if err != nil || st.Phase != phase {
			t.Fatalf("Status = %+v, %v; want phase %s", st, err, phase)
		}
		if st.KeyFile != e.cfg.Secrets.KeyFile {
			t.Errorf("KeyFile = %q", st.KeyFile)
		}
		return st
	}
	if st := check("logged-out"); st.Secrets != "none" || st.Username != "" {
		t.Errorf("logged-out status = %+v", st)
	}
	res := e.login(t, e.req())
	if st := check("needs-captcha"); st.CaptchaURL != res.CaptchaURL {
		t.Errorf("CaptchaURL = %q", st.CaptchaURL)
	}
	e.clk.advance(61 * time.Second)
	r := e.req()
	r.CaptchaToken = res.CaptchaToken
	e.login(t, r)
	n := e.f.Calls("", "/")
	st := check("ready")
	if st.Username != e.f.Username || st.AccountID != e.f.UserID(e.f.Username) || st.Secrets != "sealed" || st.LastLogin == nil || !st.LastLogin.Equal(e.clk.Now()) {
		t.Errorf("ready status = %+v", st)
	}
	if got := e.f.Calls("", "/"); got != n {
		t.Errorf("Status made %d requests", got-n)
	}
}

func TestStatusUnreadableSecretsNeedsLogin(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	if err := os.Remove(e.cfg.Secrets.KeyFile); err != nil {
		t.Fatal(err)
	}
	st, err := e.svc.Status(t.Context())
	if err != nil || st.Phase != "needs-login" || st.Secrets != "unreadable" || st.Reason == "" || st.Username != "" {
		t.Fatalf("Status = %+v, %v", st, err)
	}
}

// TestEveryErrorIsAnExitError walks the failure paths of the API: each error
// is an *exitcode.Error with the mapped code and a hint, and none carries a
// password, a TOTP seed or a token.
func TestEveryErrorIsAnExitError(t *testing.T) {
	t.Parallel()
	type tc struct {
		name string
		fo   protontest.Options
		code exitcode.Code
		run  func(t *testing.T, e *env) error
	}
	login := func(mod func(*service.LoginRequest)) func(*testing.T, *env) error {
		return func(t *testing.T, e *env) error {
			r := e.req()
			if mod != nil {
				mod(&r)
			}
			_, err := e.svc.Login(t.Context(), r)
			return err
		}
	}
	// calendars runs setup (which logs in), then lists the calendars.
	calendars := func(setup func(*testing.T, *env)) func(*testing.T, *env) error {
		return func(t *testing.T, e *env) error {
			if setup != nil {
				setup(t, e)
			}
			_, err := e.svc.Calendars(t.Context())
			return err
		}
	}
	cases := []tc{
		{"wrong password", protontest.Options{}, exitcode.MustAct, login(func(r *service.LoginRequest) { r.Password = "wrong-" + r.Password })},
		{"totp rejected", protontest.Options{TwoFA: true}, exitcode.MustAct, login(func(r *service.LoginRequest) { r.TOTP = "000000" })},
		{"fido2", protontest.Options{FIDO2Only: true}, exitcode.MustAct, login(nil)},
		{"bad server proof", protontest.Options{BadLoginProof: true}, exitcode.Blocked, login(nil)},
		{"proton down", protontest.Options{}, exitcode.Blocked, func(t *testing.T, e *env) error {
			e.f.FailNext("POST", "/auth/v4/info", 503, 0, 0)
			return login(nil)(t, e)
		}},
		{"rate limited", protontest.Options{}, exitcode.Blocked, func(t *testing.T, e *env) error {
			e.f.FailNext("POST", "/auth/v4/info", 429, 85131, 30)
			return login(nil)(t, e)
		}},
		{"unsupported verification", protontest.Options{Captcha: "c", CaptchaMethods: []string{"sms"}}, exitcode.Blocked, login(nil)},
		{"guard too soon", protontest.Options{}, exitcode.Blocked, func(t *testing.T, e *env) error {
			e.login(t, e.req())
			return login(nil)(t, e)
		}},
		{"closed server", protontest.Options{}, exitcode.Blocked, func(t *testing.T, e *env) error {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			e.cfg.Proton.BaseURL = "http://" + l.Addr().String()
			_ = l.Close()
			e.svc = e.open(t)
			return login(nil)(t, e)
		}},
		{"unreadable store", protontest.Options{}, exitcode.MustAct, func(t *testing.T, e *env) error {
			e.login(t, e.req())
			if err := os.Remove(e.cfg.Secrets.KeyFile); err != nil {
				t.Fatal(err)
			}
			e.clk.advance(61 * time.Second)
			return login(nil)(t, e)
		}},
		{"malformed state", protontest.Options{}, exitcode.MustAct, func(t *testing.T, e *env) error {
			if err := os.MkdirAll(e.dirs.State, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(e.dirs.State, "state.json"), []byte("{secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := e.svc.Status(t.Context())
			return err
		}},
		{"session ended", protontest.Options{TwoFA: true}, exitcode.MustAct, func(t *testing.T, e *env) error {
			e.login(t, e.req())
			e.f.RevokeSessions()
			_, err := e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, t0))
			return err
		}},
		{"captcha rejected", protontest.Options{}, exitcode.MustAct, func(t *testing.T, e *env) error {
			e.f.FailNext("POST", "/auth/v4", 422, int(gpa.HumanValidationInvalidToken), 0)
			return login(func(r *service.LoginRequest) { r.CaptchaToken = "stale-token" })(t, e)
		}},
		{"failing logout", protontest.Options{}, exitcode.MustAct, func(t *testing.T, e *env) error {
			e.login(t, e.req())
			if err := os.WriteFile(e.secrets().Path, []byte(`{"version":99,"sealer":"keyfile","data":""}`), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
			return err
		}},
		{"unwritable state", protontest.Options{TwoFA: true}, exitcode.Blocked, func(t *testing.T, e *env) error {
			failStateOnSleep(t, e)
			_, err := e.svc.Login(t.Context(), service.LoginRequest{Username: e.f.Username, Password: e.f.Password, TOTP: e.f.TOTPURI})
			return err
		}},
		{"empty username", protontest.Options{}, exitcode.Usage, login(func(r *service.LoginRequest) { r.Username = "" })},
		{"no pending totp", protontest.Options{}, exitcode.MustAct, func(t *testing.T, e *env) error {
			_, err := e.svc.SubmitTOTP(t.Context(), "123456")
			return err
		}},
		{"malformed totp", protontest.Options{TwoFA: true}, exitcode.Usage, func(t *testing.T, e *env) error {
			e.login(t, e.req())
			_, err := e.svc.SubmitTOTP(t.Context(), "otpauth://totp/x?secret=!!!")
			return err
		}},
		{"calendars logged out", protontest.Options{}, exitcode.MustAct, calendars(nil)},
		{"refresh transient", protontest.Options{}, exitcode.Blocked, calendars(func(t *testing.T, e *env) {
			e.login(t, e.req())
			e.f.ExpireAccessTokens()
			e.f.FailNext("POST", "/auth/v4/refresh", 503, 0, 0)
		})},
		{"calendars session ended", protontest.Options{}, exitcode.MustAct, calendars(func(t *testing.T, e *env) {
			e.login(t, e.req())
			e.f.RevokeSessions()
		})},
		{"relogin captcha", protontest.Options{}, exitcode.MustAct, calendars(func(t *testing.T, e *env) {
			e.loginUnattended(t, false)
			e.f.RevokeSessions()
			e.f.SetCaptcha("T9")
			e.clk.advance(61 * time.Second)
		})},
		{"relogin wrong password", protontest.Options{}, exitcode.MustAct, calendars(func(t *testing.T, e *env) {
			e.loginUnattended(t, false)
			e.editAccount(t, func(a *store.Account) { a.Relogin.Password = "wrong-" + a.Relogin.Password })
			e.f.RevokeSessions()
			e.clk.advance(61 * time.Second)
		})},
		{"relogin totp rejected", protontest.Options{TwoFA: true}, exitcode.MustAct, calendars(func(t *testing.T, e *env) {
			e.loginUnattended(t, true)
			e.editAccount(t, func(a *store.Account) { a.Relogin.TOTPURI = "otpauth://totp/x?secret=JBSWY3DPEHPK3PXP" })
			e.f.RevokeSessions()
			e.clk.advance(61 * time.Second)
		})},
		{"relogin too soon", protontest.Options{}, exitcode.Blocked, calendars(func(t *testing.T, e *env) {
			e.loginUnattended(t, false)
			e.f.RevokeSessions()
			e.clk.advance(30 * time.Second)
		})},
		{"keys no longer unlock", protontest.Options{}, exitcode.MustAct, calendars(func(t *testing.T, e *env) {
			e.login(t, e.req())
			e.editAccount(t, func(a *store.Account) { a.KeyPass = []byte("not-the-key-passphrase") })
		})},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, c.fo)
			err := c.run(t, e)
			if err == nil {
				t.Fatal("no error")
			}
			ee := wantExit(t, err, c.code)
			if ee.Hint == "" {
				t.Error("no hint")
			}
			u, perr := url.Parse(e.f.TOTPURI)
			if perr != nil || u.Query().Get("secret") == "" {
				t.Fatalf("cannot read the fake's TOTP seed: %v", perr)
			}
			// Every secret the run touched: the password, the seed, and every
			// access token the fake handed out (also the pending sessions').
			secrets := append([]string{e.f.Password, e.f.TOTPURI, u.Query().Get("secret"), "wrong-" + e.f.Password}, e.f.AccessTokens()...)
			if accs, lerr := e.secrets().Load(); lerr == nil {
				for _, a := range accs {
					secrets = append(secrets, a.AccessToken, a.RefreshToken, string(a.KeyPass))
					if a.Relogin != nil {
						secrets = append(secrets, a.Relogin.Password, a.Relogin.TOTPURI, "JBSWY3DPEHPK3PXP")
					}
				}
			}
			for _, s := range secrets {
				if s != "" && strings.Contains(ee.Error()+"\n"+ee.Hint, s) {
					t.Errorf("an error text contains a secret: message %q hint %q", ee.Error(), ee.Hint)
				}
			}
		})
	}
}

func TestLogoutWipesEvenWhenCancelled(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res, err := e.svc.Logout(ctx, service.LogoutRequest{})
	if err != nil || !res.WasLoggedIn {
		t.Fatalf("Logout = %+v, %v", res, err)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("secrets.sealed remains after a cancelled logout")
	}
	if st := e.loadState(t); st.Phase != store.PhaseLoggedOut {
		t.Errorf("state = %+v", st)
	}
}

// A store this pcb cannot read (state-I1) cannot be revoked: a logout
// refuses to forget it unasked, saying so and how to end the session (exit
// 10), and keeps everything; with Discard it wipes it like a lost key.
func TestLogoutOfAStoreThisPcbCannotRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, envelope, cause string
	}{
		{"newer pcb", `{"version":99,"sealer":"keyfile","data":""}`, "secrets.sealed was written by a newer pcb"},
		{"other sealer", `{"version":2,"sealer":"tpm2","data":""}`, `secrets.sealed is sealed with "tpm2", which this pcb cannot use`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, protontest.Options{})
			e.login(t, e.req())
			if err := os.WriteFile(e.secrets().Path, []byte(tc.envelope), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
			ee := wantExit(t, err, exitcode.MustAct)
			if want := tc.cause + ", so pcb cannot revoke the Proton session"; ee.Error() != want {
				t.Errorf("message = %q, want %q", ee.Error(), want)
			}
			if want := "end the session in the Proton web app (Settings → Security → Sessions), then run pcb logout --yes"; ee.Hint != want {
				t.Errorf("hint = %q, want %q", ee.Hint, want)
			}
			if _, err := os.Stat(e.secrets().Path); err != nil {
				t.Errorf("secrets.sealed was removed: %v", err)
			}
			if st := e.loadState(t); st.Phase != store.PhaseReady {
				t.Errorf("state = %+v, want it untouched", st)
			}
			if got, err := e.svc.Status(t.Context()); err != nil || got.Secrets != service.SecretsUnsupported || got.Reason != tc.cause {
				t.Errorf("status secrets %q reason %q (%v), want %q %q", got.Secrets, got.Reason, err, service.SecretsUnsupported, tc.cause)
			}

			res, err := e.svc.Logout(t.Context(), service.LogoutRequest{Discard: true})
			if err != nil || !res.WasLoggedIn || res.Revoked {
				t.Fatalf("Logout(Discard) = %+v, %v; want logged out locally, not revoked", res, err)
			}
			if _, err := os.Stat(e.secrets().Path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("secrets.sealed after the discard: %v", err)
			}
			if st := e.loadState(t); st.Phase != store.PhaseLoggedOut {
				t.Errorf("state after the discard = %+v", st)
			}
		})
	}
}

// A store unreadable for another reason (permissions) is kept, and the
// hint fixes the cause instead of looping back to logout (exit 10).
func TestLogoutKeepsAStoreItCannotRead(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	acltest.Unreadable(t, e.secrets().Path)
	_, err := e.svc.Logout(t.Context(), service.LogoutRequest{Discard: true})
	ee := wantExit(t, err, exitcode.MustAct) // ux-I3: a person fixes the permission
	denied := "permission denied"
	if runtime.GOOS == "windows" {
		denied = "Access is denied."
	}
	if want := "cannot read the stored secrets (open " + e.secrets().Path + ": " + denied + "), so they were kept"; ee.Error() != want {
		t.Errorf("message = %q, want %q", ee.Error(), want)
	}
	if want := "make secrets.sealed in " + e.dirs.State + " readable by the user pcb runs as, then run pcb logout again"; ee.Hint != want {
		t.Errorf("hint = %q, want %q", ee.Hint, want)
	}
	if _, err := os.Stat(e.secrets().Path); err != nil {
		t.Errorf("secrets.sealed was removed: %v", err)
	}
}

func TestLogoutWipesCorruptStore(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	if err := os.WriteFile(e.secrets().Path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
	if err != nil || !res.WasLoggedIn || res.Revoked {
		t.Fatalf("Logout = %+v, %v", res, err)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("the corrupt store remains")
	}
}

func TestEveryMethodAfterCloseIsBlocked(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	if err := e.svc.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	calls := map[string]func() error{
		"Login":       func() error { _, err := e.svc.Login(ctx, e.req()); return err },
		"SubmitTOTP":  func() error { _, err := e.svc.SubmitTOTP(ctx, "123456"); return err },
		"Logout":      func() error { _, err := e.svc.Logout(ctx, service.LogoutRequest{}); return err },
		"Status":      func() error { _, err := e.svc.Status(ctx); return err },
		"Calendars":   func() error { _, err := e.svc.Calendars(ctx); return err },
		"Collections": func() error { _, err := e.svc.Collections(ctx); return err },
		"Objects":     func() error { _, _, err := e.svc.Objects(ctx, "cal"); return err },
		"ObjectsByUID": func() error {
			_, err := e.svc.ObjectsByUID(ctx, "cal", []string{"a@x"})
			return err
		},
		"ObjectsByName": func() error {
			_, err := e.svc.ObjectsByName(ctx, "cal", []string{"a@x.ics"})
			return err
		},
		"Changes": func() error { _, err := e.svc.Changes(ctx, "cal", ""); return err },
		"Serve":   func() error { return e.svc.Serve(ctx, service.ServeOptions{}) },
	}
	for name, call := range calls {
		ee := wantExit(t, call(), exitcode.Blocked)
		if !strings.Contains(ee.Error(), "service closed") || ee.Hint == "" {
			t.Errorf("%s: message %q hint %q", name, ee.Error(), ee.Hint)
		}
	}
	if n := e.f.Calls("", "/"); n != 0 {
		t.Errorf("%d requests after Close", n)
	}
}

// uidRecorder remembers the x-pm-uid of the requests it carries.
type uidRecorder struct {
	mu   sync.Mutex
	uids []string
}

func (u *uidRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	u.mu.Lock()
	u.uids = append(u.uids, r.Header.Get("x-pm-uid"))
	u.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

// A refresh during the key calls spends the refresh token SRP returned; when
// the login then fails, the abort must revoke the refreshed session, not try
// (and fail) with the spent pair.
func TestAbortAfterRefreshRevokesLiveSession(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	rec := &uidRecorder{}
	svc, err := service.NewLocal(service.Options{
		Dirs: e.dirs, Config: e.cfg, Now: e.clk.Now, Sleep: e.clk.Sleep,
		HTTP: &http.Client{Transport: rec, Timeout: 10 * time.Second},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	e.f.FailNext("GET", "/core/v4/keys/salts", 401, 401, 0)
	e.f.FailNext("GET", "/core/v4/addresses", 400, 2000, 0)
	if _, err := svc.Login(t.Context(), e.req()); err == nil {
		t.Fatal("the login succeeded")
	}
	if n := e.f.Calls("POST", "/auth/v4/refresh"); n != 1 {
		t.Fatalf("%d refreshes during the login, want 1", n)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Fatal("a failed login sealed a session")
	}
	minted := e.f.AccessTokens()
	rec.mu.Lock()
	uid := rec.uids[len(rec.uids)-1]
	rec.mu.Unlock()
	live := api.Tokens{UID: uid, AccessToken: minted[len(minted)-1]}
	if sessionAlive(t, e, live) {
		t.Error("the refreshed session is still alive after the failed login")
	}
}

const (
	rolledBackMsg  = "secrets.sealed is older than the last one pcb wrote (generation 1 < 2): it was restored or replaced"
	rolledBackHint = "if you restored it on purpose, run pcb logout, then pcb login"
)

// restoreOlderSecrets puts back secrets.sealed as it was after the login
// (generation 1) once the store sealed generation 2: a restored backup.
func restoreOlderSecrets(t *testing.T, e *env) []byte {
	t.Helper()
	old, err := os.ReadFile(e.secrets().Path)
	if err != nil {
		t.Fatal(err)
	}
	e.editAccount(t, func(a *store.Account) { a.AccessToken += "-rotated" })
	if err := os.WriteFile(e.secrets().Path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	return old
}

func TestRolledBackSecretsNeedALogin(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	restoreOlderSecrets(t, e)
	calls := e.f.Calls("", "/")
	st, err := e.svc.Status(t.Context())
	if err != nil || st.Secrets != "rolled-back" || st.Phase != "needs-login" || st.Reason != rolledBackMsg || st.Username != "" {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	_, err = e.svc.Calendars(t.Context())
	if ee := wantExit(t, err, exitcode.MustAct); ee.Error() != rolledBackMsg || ee.Hint != rolledBackHint {
		t.Errorf("Calendars: message %q hint %q", ee.Error(), ee.Hint)
	}
	e.clk.advance(61 * time.Second)
	_, err = e.svc.Login(t.Context(), e.req())
	if ee := wantExit(t, err, exitcode.MustAct); ee.Error() != rolledBackMsg || ee.Hint != rolledBackHint {
		t.Errorf("Login: message %q hint %q", ee.Error(), ee.Hint)
	}
	if n := e.f.Calls("", "/") - calls; n != 0 {
		t.Errorf("%d requests made with the restored secrets, want 0", n)
	}
}

func TestLogoutWipesRolledBackSecrets(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	acc := e.account(t)
	old := restoreOlderSecrets(t, e)
	res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
	if err != nil || !res.WasLoggedIn || res.Revoked {
		t.Fatalf("Logout = %+v, %v", res, err)
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 0 {
		t.Errorf("%d revocations with the restored tokens, want 0", n)
	}
	if !sessionAlive(t, e, tokensOf(acc)) {
		t.Error("the session was revoked")
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("the restored secrets.sealed remains")
	}
	if st := e.loadState(t); st.Phase != store.PhaseLoggedOut {
		t.Errorf("state = %+v", st)
	}
	// Restored once more after the logout: still refused.
	if err := os.WriteFile(e.secrets().Path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.secrets().Load(); !errors.Is(err, store.ErrRolledBack) {
		t.Errorf("restored after logout: Load err = %v, want ErrRolledBack", err)
	}
	if err := os.Remove(e.secrets().Path); err != nil {
		t.Fatal(err)
	}
	e.clk.advance(61 * time.Second)
	if res := e.login(t, e.req()); res.State != service.StateReady {
		t.Fatalf("login after the logout: %+v", res)
	}
	if st, err := e.svc.Status(t.Context()); err != nil || st.Secrets != "sealed" || st.Phase != "ready" {
		t.Errorf("Status after a new login = %+v, %v", st, err)
	}
}

// Logout is the reset of a damaged state.json: the new one carries the
// wiped generation + 1, so the wiped file is still refused if restored.
func TestLogoutOverMalformedStateKeepsTheGeneration(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	old, err := os.ReadFile(e.secrets().Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dirs.State, "state.json"), []byte("{damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if st := e.loadState(t); st.Phase != store.PhaseLoggedOut || st.SecretsGeneration != 2 {
		t.Fatalf("state = %+v, want logged-out with generation 2", st)
	}
	if err := os.WriteFile(e.secrets().Path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.secrets().Load(); !errors.Is(err, store.ErrRolledBack) {
		t.Errorf("the wiped file restored: Load err = %v, want ErrRolledBack", err)
	}
}

// A mirror edited out of range fails closed with a MustAct; logout resets
// it and a new login works.
func TestGenerationOutOfRangeNeedsALogout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	var st map[string]json.RawMessage
	if err := json.Unmarshal([]byte(mustJSON(t, e.loadState(t))), &st); err != nil {
		t.Fatal(err)
	}
	st["secrets_generation"] = json.RawMessage("18446744073709551615")
	if err := os.WriteFile(filepath.Join(e.dirs.State, "state.json"), []byte(mustJSON(t, st)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Status(t.Context())
	if ee := wantExit(t, err, exitcode.MustAct); ee.Error() != "the login state file holds a secrets generation out of range: it was edited or damaged" ||
		ee.Hint != "run pcb logout, then pcb login" {
		t.Errorf("message %q hint %q", ee.Error(), ee.Hint)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	e.clk.advance(61 * time.Second)
	if res := e.login(t, e.req()); res.State != service.StateReady {
		t.Fatalf("login after the reset: %+v", res)
	}
	if s, err := e.svc.Status(t.Context()); err != nil || s.Secrets != "sealed" {
		t.Errorf("Status = %+v, %v", s, err)
	}
	if g := e.loadState(t).SecretsGeneration; g != 3 {
		t.Errorf("generation after logout and login = %d, want 3", g)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The session pcb holds in memory when the store is found rolled back is
// its newest, sealed only in the file the restore replaced: it is revoked
// (ruling M5-R3), also when its access token has expired (the refresh before
// the revoke stays in memory: the rolled-back store refuses it).
func TestRolledBackSecretsRevokeTheHeldSession(t *testing.T) {
	t.Parallel()
	detects := map[string]func(t *testing.T, e *env){
		"operation": func(t *testing.T, e *env) {
			_, err := e.svc.Calendars(t.Context())
			if ee := wantExit(t, err, exitcode.MustAct); ee.Hint != rolledBackHint {
				t.Errorf("hint = %q", ee.Hint)
			}
		},
		"logout": func(t *testing.T, e *env) {
			if res, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil || !res.WasLoggedIn {
				t.Fatalf("Logout = %+v, %v", res, err)
			}
		},
	}
	for name, detect := range detects {
		for _, expired := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/expired=%v", name, expired), func(t *testing.T) {
				t.Parallel()
				e := newEnv(t, protontest.Options{})
				e.f.AddCalendar(e.f.Username, protontest.Calendar{Name: "A"})
				e.login(t, e.req())
				old, err := os.ReadFile(e.secrets().Path)
				if err != nil {
					t.Fatal(err)
				}
				e.f.ExpireAccessTokens()
				if got := e.calendars(t); len(got) != 1 { // refreshes: the held client has the newest tokens
					t.Fatalf("calendars = %+v", got)
				}
				newest := e.account(t)
				if err := os.WriteFile(e.secrets().Path, old, 0o600); err != nil {
					t.Fatal(err)
				}
				if !sessionAlive(t, e, tokensOf(newest)) {
					t.Fatal("the newest session is not alive before the check")
				}
				if expired {
					e.f.ExpireAccessTokens()
				}
				refreshes := e.f.Calls("POST", "/auth/v4/refresh")
				detect(t, e)
				if sessionRefreshable(t, e, tokensOf(newest)) {
					t.Error("the newest session, held in memory, is still alive")
				}
				if expired && e.f.Calls("POST", "/auth/v4/refresh") == refreshes {
					t.Error("no in-memory refresh before revoking an expired session")
				}
				// A second detection has nothing left to revoke.
				deletes := e.f.Calls("DELETE", "/auth/v4")
				_, _ = e.svc.Calendars(t.Context())
				if n := e.f.Calls("DELETE", "/auth/v4"); n != deletes {
					t.Errorf("%d revocations after a second detection, want %d", n, deletes)
				}
			})
		}
	}
}

// sessionRefreshable reports whether tok's refresh token still opens its
// session on the fake (it rotates it: call it last).
func sessionRefreshable(t *testing.T, e *env, tok api.Tokens) bool {
	t.Helper()
	m := auth.NewManager(e.f.URL, e.cfg.Proton.AppVersion)
	defer m.Close()
	_, err := auth.Refresh(t.Context(), m, tok)
	return err == nil
}

// A mirror edited to exactly the bound is valid but makes the store rolled
// back; a single logout recovers (the next generation saturates).
func TestLogoutAtTheGenerationBoundRecovers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	st := e.loadState(t)
	st.SecretsGeneration = store.MaxSecretsGeneration
	if err := store.SaveState(e.dirs.State, st); err != nil {
		t.Fatal(err)
	}
	if s, err := e.svc.Status(t.Context()); err != nil || s.Secrets != "rolled-back" {
		t.Fatalf("Status = %+v, %v", s, err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if s, err := e.svc.Status(t.Context()); err != nil || s.Phase != "logged-out" {
		t.Fatalf("Status after one logout = %+v, %v", s, err)
	}
	e.clk.advance(61 * time.Second)
	if res := e.login(t, e.req()); res.State != service.StateReady {
		t.Fatalf("login: %+v", res)
	}
	if s, err := e.svc.Status(t.Context()); err != nil || s.Secrets != "sealed" || s.Phase != "ready" {
		t.Errorf("Status after the login = %+v, %v", s, err)
	}
}

// fakeTimers stands in for time.AfterFunc: each timer runs only when the
// test fires it, and never once stopped, as a real one.
type fakeTimers struct {
	mu sync.Mutex
	ts []*fakeTimer
}

type fakeTimer struct {
	d     time.Duration
	f     func()
	state atomic.Int32 // 0 armed, 1 stopped, 2 fired
}

func (ft *fakeTimers) AfterFunc(d time.Duration, f func()) func() bool {
	tm := &fakeTimer{d: d, f: f}
	ft.mu.Lock()
	ft.ts = append(ft.ts, tm)
	ft.mu.Unlock()
	return func() bool { return tm.state.CompareAndSwap(0, 1) }
}

func (ft *fakeTimers) timer(t *testing.T, i int) *fakeTimer {
	t.Helper()
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if i >= len(ft.ts) {
		t.Fatalf("%d timers armed, want at least %d", len(ft.ts), i+1)
	}
	return ft.ts[i]
}

func (ft *fakeTimers) count() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return len(ft.ts)
}

// fire runs the timer as its duration passing would: not at all when it
// was stopped. It reports whether it ran.
func (tm *fakeTimer) fire() bool {
	if !tm.state.CompareAndSwap(0, 2) {
		return false
	}
	tm.f()
	return true
}

// M5-Rpre4: the login a daemon holds for its 2FA code lives 5 minutes; then
// its half session is revoked and SubmitTOTP says it expired.
func TestPendingLoginExpiresAfterFiveMinutes(t *testing.T) {
	t.Parallel()
	ft := &fakeTimers{}
	e := newEnvWith(t, protontest.Options{TwoFA: true}, ft.AfterFunc)
	res := e.login(t, e.req())
	want := t0.Add(5 * time.Minute)
	if res.State != service.StateNeedsTOTP || res.LoginExpires == nil || !res.LoginExpires.Equal(want) {
		t.Fatalf("Login = %+v; want needs-totp expiring at %v", res, want)
	}
	st, err := e.svc.Status(t.Context())
	if err != nil || st.Phase != "needs-totp" || st.LoginExpires == nil || !st.LoginExpires.Equal(want) {
		t.Fatalf("Status = %+v, %v; want needs-totp with login_expires %v", st, err, want)
	}
	if n := ft.count(); n != 1 || ft.timer(t, 0).d != 5*time.Minute {
		t.Fatalf("%d timers (first %v), want one of 5 min", n, ft.timer(t, 0).d)
	}

	if !ft.timer(t, 0).fire() {
		t.Fatal("the expiry timer was stopped before it fired")
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d DELETE /auth/v4, want 1 (the half session revoked)", n)
	}
	_, err = e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, t0))
	ee := wantExit(t, err, exitcode.MustAct)
	if ee.Error() != "the login waiting for its 2FA code expired after 5 minutes" || ee.Hint != "run pcb login again" {
		t.Errorf("SubmitTOTP after expiry = %q (hint %q)", ee.Error(), ee.Hint)
	}
	if n := e.f.Calls("POST", "/auth/v4/2fa"); n != 0 {
		t.Errorf("%d 2FA submissions after the expiry, want 0", n)
	}
	st, err = e.svc.Status(t.Context())
	if err != nil || st.Phase == "needs-totp" || st.LoginExpires != nil {
		t.Errorf("Status after expiry = %+v, %v; want no login waiting", st, err)
	}
	if _, err := os.Stat(e.secrets().Path); err == nil {
		t.Error("secrets sealed by an expired login")
	}
	// A new login starts afresh: the expiry is not remembered for ever.
	e.clk.advance(time.Minute) // past the login guard
	if res := e.login(t, e.req()); res.State != service.StateNeedsTOTP {
		t.Fatalf("Login after expiry = %+v", res)
	}
	if res, err := e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, e.clk.Now())); err != nil || res.State != service.StateReady {
		t.Fatalf("SubmitTOTP of the new login = %+v, %v", res, err)
	}
	_, err = e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, e.clk.Now()))
	if ee := wantExit(t, err, exitcode.MustAct); ee.Error() != "no login is waiting for a 2FA code" {
		t.Errorf("SubmitTOTP with nothing pending = %q; the old expiry still told", ee.Error())
	}
}

func TestSubmitBeforeExpiryStillWorks(t *testing.T) {
	t.Parallel()
	ft := &fakeTimers{}
	e := newEnvWith(t, protontest.Options{TwoFA: true}, ft.AfterFunc)
	e.login(t, e.req())
	e.clk.advance(4*time.Minute + 59*time.Second)
	res, err := e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, e.clk.Now()))
	if err != nil || res.State != service.StateReady {
		t.Fatalf("SubmitTOTP at 4:59 = %+v, %v", res, err)
	}
	if ft.timer(t, 0).fire() {
		t.Error("the expiry timer was left armed after the login completed")
	}
	// Even a timer that fired just before the completion stopped it finds
	// nothing to revoke: the stored session lives on.
	ft.timer(t, 0).f()
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 0 {
		t.Errorf("%d DELETE /auth/v4 after a completed login, want 0", n)
	}
	if !sessionAlive(t, e, tokensOf(e.account(t))) {
		t.Error("the completed login's session was revoked")
	}
	if st, _ := e.svc.Status(t.Context()); st.Phase != "ready" || st.LoginExpires != nil {
		t.Errorf("Status = %+v; want ready without login_expires", st)
	}
}

// A login that replaces one waiting for its code stops the old timer, and a
// stale timer never revokes the newer login.
func TestReplacedLoginsTimerNeverRevokesTheNewOne(t *testing.T) {
	t.Parallel()
	ft := &fakeTimers{}
	e := newEnvWith(t, protontest.Options{TwoFA: true}, ft.AfterFunc)
	e.login(t, e.req())
	e.clk.advance(time.Minute) // past the login guard
	e.login(t, e.req())
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Fatalf("%d DELETE /auth/v4, want 1 (the replaced login aborted)", n)
	}
	if ft.timer(t, 0).fire() {
		t.Error("the replaced login's timer was left armed")
	}
	ft.timer(t, 0).f() // as if it had fired just before the stop
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d DELETE /auth/v4 after the stale timer, want 1", n)
	}
	if st, _ := e.svc.Status(t.Context()); st.Phase != "needs-totp" {
		t.Fatalf("phase after the stale timer = %q, want needs-totp", st.Phase)
	}
	if res, err := e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, e.clk.Now())); err != nil || res.State != service.StateReady {
		t.Fatalf("SubmitTOTP of the newer login = %+v, %v", res, err)
	}
	if ft.timer(t, 1).fire() {
		t.Error("the completed login's timer was left armed")
	}
}

// A rejected code keeps the login waiting under its first deadline: no
// second timer, and expiry still ends it.
func TestRejectedCodeKeepsTheDeadline(t *testing.T) {
	t.Parallel()
	ft := &fakeTimers{}
	e := newEnvWith(t, protontest.Options{TwoFA: true}, ft.AfterFunc)
	e.login(t, e.req())
	if _, err := e.svc.SubmitTOTP(t.Context(), "000000"); err == nil {
		t.Fatal("a wrong code was accepted")
	}
	if n := ft.count(); n != 1 {
		t.Errorf("%d timers after a rejected code, want 1", n)
	}
	if st, _ := e.svc.Status(t.Context()); st.LoginExpires == nil || !st.LoginExpires.Equal(t0.Add(5*time.Minute)) {
		t.Errorf("login_expires after a rejected code = %v, want the first deadline", st.LoginExpires)
	}
	if !ft.timer(t, 0).fire() {
		t.Fatal("the timer was stopped by a rejected code")
	}
	_, err := e.svc.SubmitTOTP(t.Context(), code(t, e.f.TOTPURI, t0))
	if ee := wantExit(t, err, exitcode.MustAct); !strings.Contains(ee.Error(), "expired") {
		t.Errorf("SubmitTOTP after expiry = %v", ee)
	}
	if n := e.f.Calls("DELETE", "/auth/v4"); n != 1 {
		t.Errorf("%d DELETE /auth/v4, want 1", n)
	}
}

// M5-R15 C2: the login's sealing names why the key file cannot be read.
func TestLoginNamesWhyTheKeyCannotBeRead(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	if err := os.MkdirAll(filepath.Dir(e.cfg.Secrets.KeyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.cfg.Secrets.KeyFile, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	acltest.Unreadable(t, e.cfg.Secrets.KeyFile)
	want := "permission denied"
	if runtime.GOOS == "windows" {
		want = "Access is denied"
	}
	_, err := e.svc.Login(t.Context(), e.req())
	if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), e.cfg.Secrets.KeyFile) {
		t.Fatalf("Login = %v, want the key file and %q", err, want)
	}
}

func TestSignInRunsAllThatFollowsSRP(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	res := e.signIn(t)
	if n := e.f.Calls("POST", "/auth/v4"); n != 0 {
		t.Fatalf("POST /auth/v4 calls = %d, want none: signIn must skip SRP", n)
	}
	if res.State != service.StateReady || res.AccountID != e.f.UserID(e.f.Username) || !res.DefaultClientCreated {
		t.Fatalf("signIn = %+v, want ready on the fake's account with the default client", res)
	}
	a := e.account(t)
	if len(a.KeyPass) == 0 || a.Username != e.f.Username {
		t.Fatal("the sealed account lacks the key passphrase or the username")
	}
	if !sessionAlive(t, e, tokensOf(a)) {
		t.Fatal("the sealed session does not authenticate")
	}
	if st := e.loadState(t); st.Phase != store.PhaseReady || st.AccountID != res.AccountID || !st.LastLogin.Equal(t0) {
		t.Fatalf("state = %+v, want ready for the account, last login at the clock's time", st)
	}
	// The switch lasts one login: the next one runs SRP again.
	e.clk.advance(2 * time.Minute) // past the login guard
	e.login(t, e.req())
	if n := e.f.Calls("POST", "/auth/v4"); n != 1 {
		t.Fatalf("POST /auth/v4 calls after a plain login = %d, want 1", n)
	}
}

// KeyFileAbsent means no file there, nothing else: a key file the caller
// cannot stat (its directory unreadable, as /etc/pcb is to a non-root user
// on a system install) is not reported absent.
func TestStatusKeyFileUnreadableIsNotAbsent(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 || os.Geteuid() == -1 {
		t.Skip("needs a non-root user on a POSIX system: root stats through any mode")
	}
	e := newEnv(t, protontest.Options{})
	e.signIn(t)
	dir := filepath.Dir(e.cfg.Secrets.KeyFile)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := os.Stat(e.cfg.Secrets.KeyFile); err == nil || os.IsNotExist(err) {
		t.Fatalf("precondition: stat of the key file = %v, want a permission error", err)
	}
	st, err := e.svc.Status(t.Context())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.KeyFileAbsent {
		t.Error("KeyFileAbsent with the key file present but not stat-able, want false")
	}
}

// otherAccount opens a second account on its own directory, sharing the guard
// directory of the first env's service when guard is set.
func (e *env) otherAccount(t *testing.T, guard string, lim *access.Limiter) (*service.Local, paths.Dirs) {
	t.Helper()
	dirs := paths.Dirs{Config: e.dirs.Config, State: filepath.Join(filepath.Dir(e.dirs.State), "accounts", "second")}
	s, err := service.NewLocal(service.Options{Dirs: dirs, Config: e.cfg, Now: e.clk.Now, Sleep: e.clk.Sleep, GuardDir: guard, Limiter: lim})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dirs
}

func TestGuardDirIsShared(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	guard := filepath.Join(filepath.Dir(e.dirs.State), "guard")
	first, err := service.NewLocal(service.Options{Dirs: e.dirs, Config: e.cfg, Now: e.clk.Now, Sleep: e.clk.Sleep, GuardDir: guard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, _ := e.otherAccount(t, guard, nil)
	for _, s := range []*service.Local{first, second} {
		s.SkipSRP(func(username string) (api.Tokens, string) { return e.f.Login(t, username), e.f.UserID(username) })
	}
	if _, err := first.Login(t.Context(), e.req()); err != nil {
		t.Fatalf("first login: %v", err)
	}
	e.clk.advance(10 * time.Second)
	_, err = second.Login(t.Context(), e.req())
	ee := wantExit(t, err, exitcode.Blocked)
	if ee.Hint != "retry in 50s" {
		t.Errorf("hint = %q, want retry in 50s", ee.Hint)
	}
	if _, err := os.Stat(filepath.Join(guard, "login.lock")); err != nil {
		t.Errorf("no login guard file in the guard directory: %v", err)
	}
	// The guard is not the account directory's.
	e.clk.advance(time.Minute)
	if _, err := second.Login(t.Context(), e.req()); err != nil {
		t.Fatalf("login after the interval: %v", err)
	}
}

func TestAddressSurvivesLogout(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.signIn(t)
	if got := e.loadState(t); got.Address != e.f.Username || got.Created.IsZero() {
		t.Fatalf("state after login = %+v, want the address and a creation time", got)
	}
	created := e.loadState(t).Created
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	st, err := e.svc.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != string(store.PhaseLoggedOut) || st.Address != e.f.Username {
		t.Errorf("Status = phase %q address %q, want logged-out and %q", st.Phase, st.Address, e.f.Username)
	}
	if got := e.loadState(t); !got.Created.Equal(created) {
		t.Errorf("Created = %v after logout, want %v", got.Created, created)
	}
}

func TestLoginKeepsTheCalDAVSwitch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	off := false
	created := t0.Add(-time.Hour)
	if err := store.SaveState(e.dirs.State, store.State{Phase: store.PhaseLoggedOut, CalDAV: &off, Created: created}); err != nil {
		t.Fatal(err)
	}
	e.signIn(t)
	st := e.loadState(t)
	if st.CalDAV == nil || *st.CalDAV {
		t.Errorf("CalDAV = %v after login, want false", st.CalDAV)
	}
	if !st.Created.Equal(created) {
		t.Errorf("Created = %v, want the earlier %v", st.Created, created)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if st := e.loadState(t); st.CalDAV == nil || *st.CalDAV {
		t.Errorf("CalDAV = %v after logout, want false", st.CalDAV)
	}
}

// Only a logout turns the answers and aliases switches off: a login of the
// account keeps them, whoever starts it and whatever it meets.
func TestLoginKeepsTheMailSwitches(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		again func(t *testing.T, e *env) // the login over a session with the three switches on
		phase store.Phase
	}{
		{"signed in again", func(t *testing.T, e *env) { e.signIn(t) }, store.PhaseReady},
		{"after the session ended", func(t *testing.T, e *env) {
			e.editAccount(t, func(a *store.Account) { a.Relogin = nil })
			e.f.RevokeSessions()
			_, err := e.svc.Calendars(t.Context())
			_ = wantExit(t, err, exitcode.MustAct)
			if p := e.loadState(t).Phase; p != store.PhaseNeedsLogin {
				t.Fatalf("phase = %q, want needs-login", p)
			}
			e.signIn(t)
		}, store.PhaseReady},
		{"unattended relogin", func(t *testing.T, e *env) {
			e.f.RevokeSessions()
			_ = e.calendars(t)
			if e.loadState(t).LastRelogin.IsZero() {
				t.Fatal("no relogin ran")
			}
		}, store.PhaseReady},
		{"relogin stopped by a CAPTCHA", func(t *testing.T, e *env) {
			e.f.RevokeSessions()
			e.f.SetCaptcha("T9")
			_, err := e.svc.Calendars(t.Context())
			_ = wantExit(t, err, exitcode.MustAct)
		}, store.PhaseNeedsCaptcha},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, protontest.Options{})
			e.loginUnattended(t, false)
			if err := store.UpdateState(e.dirs.State, func(s *store.State) error {
				s.Answers, s.Aliases, s.Invites = true, true, true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			e.clk.advance(2 * time.Minute)
			c.again(t, e)
			if st := e.loadState(t); st.Phase != c.phase || !st.Answers || !st.Aliases || !st.Invites {
				t.Errorf("phase %q, answers %v, aliases %v, invites %v; want %q and all on", st.Phase, st.Answers, st.Aliases, st.Invites, c.phase)
			}
		})
	}
}

// The answers in progress belong to the session: a logout removes them, so a
// later login never sends a reply recorded under this one.
func TestLogoutWipesAnswers(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	answers := store.NewAnswers(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	if err := answers.Update(t.Context(), func(l *store.AnswerLog) error {
		l.Intents = append(l.Intents, store.AnswerIntent{ID: "i1", Step: store.StepPrepared})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(answers.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("answers.sealed remains after logout: %v", err)
	}
}

// The alias log and its switch belong to the session too: a logout removes
// aliases.sealed and turns the switch off.
func TestLogoutWipesAliases(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	aliases := store.NewAliases(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	if err := aliases.Update(t.Context(), func(l *store.AliasLog) error {
		l.Position = t0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st := e.loadState(t)
	st.Aliases = true
	if err := store.SaveState(e.dirs.State, st); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(aliases.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aliases.sealed remains after logout: %v", err)
	}
	if got := e.loadState(t); got.Aliases {
		t.Errorf("the aliases switch is still on after logout: %+v", got)
	}
	raw, err := os.ReadFile(filepath.Join(e.dirs.State, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("aliases")) {
		t.Errorf("state.json still has aliases: %s", raw)
	}
}

// A wipe of aliases.sealed that fails makes the logout return the error; the
// logout run again, the cause gone, finishes the job.
func TestLogoutAliasesWipeFailureIsReturnedAndRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	aliases := store.NewAliases(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	// A non-empty directory in place of the file cannot be removed.
	if err := os.MkdirAll(filepath.Join(aliases.Path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err == nil {
		t.Fatal("Logout returned no error though aliases.sealed could not be removed")
	}
	if err := os.RemoveAll(aliases.Path); err != nil {
		t.Fatal(err)
	}
	if err := aliases.Update(t.Context(), func(l *store.AliasLog) error { l.Position = t0; return nil }); err != nil {
		t.Fatal(err)
	}
	st := e.loadState(t)
	st.Aliases = true
	if err := store.SaveState(e.dirs.State, st); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatalf("second Logout: %v", err)
	}
	if _, err := os.Stat(aliases.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aliases.sealed remains after the second logout: %v", err)
	}
	if got := e.loadState(t); got.Aliases || got.Phase != store.PhaseLoggedOut {
		t.Errorf("state after the second logout: %+v", got)
	}
}

// The journal of invitations and its switch belong to the session too: nothing
// recorded under this one is sent from a later login, and a logout turns the
// switch off, with answers.
func TestLogoutWipesInvites(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	invites := store.NewInvites(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	if err := invites.Update(t.Context(), func(l *store.InviteLog) error {
		l.Runs = append(l.Runs, store.InviteRun{ID: "r1", Step: store.InviteStepPrepared})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st := e.loadState(t)
	st.Answers, st.Invites = true, true
	if err := store.SaveState(e.dirs.State, st); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(invites.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("invites.sealed remains after logout: %v", err)
	}
	if got := e.loadState(t); got.Answers || got.Invites {
		t.Errorf("a switch is still on after logout: %+v", got)
	}
}

// A wipe of invites.sealed that fails makes the logout return the error; the
// logout run again, the cause gone, finishes the job.
func TestLogoutInvitesWipeFailureIsReturnedAndRetried(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	invites := store.NewInvites(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	// A non-empty directory in place of the file cannot be removed.
	if err := os.MkdirAll(filepath.Join(invites.Path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err == nil {
		t.Fatal("Logout returned no error though invites.sealed could not be removed")
	}
	if err := os.RemoveAll(invites.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invites.Path, []byte("left over"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatalf("second Logout: %v", err)
	}
	if _, err := os.Stat(invites.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("invites.sealed remains after the second logout: %v", err)
	}
}

// A logout drops the unfinished answers with answers.sealed: the result
// counts them by how far each got, so the person learns which may have been
// emailed and which Proton does not hold. An answer whose status Proton
// already holds (only reminders were left) is not counted.
func TestLogoutCountsTheAnswersItDrops(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	answers := store.NewAnswers(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	held := mail.AnswerAccepted.Status()
	if err := answers.Update(t.Context(), func(l *store.AnswerLog) error {
		l.Intents = append(l.Intents,
			store.AnswerIntent{ID: "prepared", Answer: "accepted", Step: store.StepPrepared},
			store.AnswerIntent{ID: "drafted", Answer: "accepted", Step: store.StepDrafted, DraftID: "d1"},
			store.AnswerIntent{ID: "sending", Answer: "accepted", Step: store.StepSending},
			store.AnswerIntent{ID: "sent", Answer: "accepted", Step: store.StepSent},
			store.AnswerIntent{ID: "noreply", Answer: "declined", NoReply: true, Step: store.StepSent},
			store.AnswerIntent{ID: "held", Answer: "accepted", Step: store.StepSent, Previous: held})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
	if err != nil {
		t.Fatal(err)
	}
	want := service.DroppedAnswers{NotSent: 2, OutcomeUnknown: 1, NotRecorded: 2}
	if res.AnswersDropped == nil || *res.AnswersDropped != want {
		t.Errorf("AnswersDropped = %+v, want %+v", res.AnswersDropped, want)
	}

}

// A logout drops the journal of invitations, and says what was in it: the
// unfinished saves by how far each got, those given up too, and the guests not
// told. One whose meeting Proton holds already is not counted. A journal that
// cannot be read is dropped all the same, and said to be unknown.
func TestLogoutCountsTheInvitationsItDrops(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	journal := store.NewInvites(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	journal.Now = e.clk.Now
	login := func() {
		t.Helper()
		e.clk.advance(time.Hour) // logins are paced
		e.login(t, e.req())
	}
	logout := func() *service.DroppedInvites {
		t.Helper()
		res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(journal.Path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("invites.sealed remains after the logout: %v", err)
		}
		return res.InvitesDropped
	}
	login()
	if d := logout(); d != nil {
		t.Errorf("without a journal: %+v dropped, want nothing", d)
	}

	login()
	run := func(id string, step store.InviteStep, givenUp bool, outcomes ...store.InviteOutcome) store.InviteRun {
		r := store.InviteRun{ID: id, Step: step, Started: e.clk.Now()}
		if givenUp {
			r.GivenUp = e.clk.Now()
		}
		for _, o := range outcomes {
			r.Emails = append(r.Emails, store.InviteEmail{To: []string{"bob@example.org"}, Outcome: o})
		}
		return r
	}
	if err := journal.Update(t.Context(), func(l *store.InviteLog) error {
		l.Runs = []store.InviteRun{
			run("prepared", store.InviteStepPrepared, false, ""),
			run("drafted", store.InviteStepSending, false, store.InviteOutcomeDrafted),
			run("unknown", store.InviteStepSending, false, store.InviteOutcomeSent, store.InviteOutcomeUnknown),
			run("told", store.InviteStepTold, false, store.InviteOutcomeSent),
			run("told, given up", store.InviteStepTold, true, store.InviteOutcomeSent),
			run("held", store.InviteStepWritten, false, store.InviteOutcomeSent),
		}
		l.NotTold = []store.NotTold{{UID: "u", Email: "bob@example.org"}, {UID: "u", Email: "cat@example.org"}, {UID: "v", Email: "bob@example.org"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if d, want := logout(), (service.DroppedInvites{NotSent: 2, OutcomeUnknown: 1, NotRecorded: 2, NotTold: 3}); d == nil || *d != want {
		t.Errorf("dropped %+v, want %+v", d, want)
	}

	login()
	if err := os.WriteFile(journal.Path, []byte("not sealed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := logout(); d == nil || *d != (service.DroppedInvites{Unreadable: true}) {
		t.Errorf("an unreadable journal: %+v, want Unreadable", d)
	}
}

// A logout with no unfinished answer says nothing of them; one whose log
// cannot be read still wipes it, and says that what it held is unknown.
func TestLogoutAnswersNoneOrUnreadable(t *testing.T) {
	t.Parallel()
	e := newEnv(t, protontest.Options{})
	e.login(t, e.req())
	if res, err := e.svc.Logout(t.Context(), service.LogoutRequest{}); err != nil || res.AnswersDropped != nil {
		t.Errorf("Logout = %+v, %v; want no answers dropped", res.AnswersDropped, err)
	}

	e = newEnv(t, protontest.Options{})
	e.login(t, e.req())
	answers := store.NewAnswers(e.dirs.State, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	if err := os.WriteFile(answers.Path, []byte("not sealed"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.Logout(t.Context(), service.LogoutRequest{})
	if err != nil || res.AnswersDropped == nil || *res.AnswersDropped != (service.DroppedAnswers{Unreadable: true}) {
		t.Errorf("Logout over an unreadable log = %+v, %v; want Unreadable", res.AnswersDropped, err)
	}
	if _, err := os.Stat(answers.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an unreadable answers.sealed remains after logout: %v", err)
	}
}
