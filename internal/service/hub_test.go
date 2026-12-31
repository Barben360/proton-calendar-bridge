package service_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/acl"
	"github.com/Barben360/proton-calendar-bridge/internal/acl/acltest"
	"github.com/Barben360/proton-calendar-bridge/internal/config"
	"github.com/Barben360/proton-calendar-bridge/internal/ctl"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/filelock"
	"github.com/Barben360/proton-calendar-bridge/internal/loginguard"
	"github.com/Barben360/proton-calendar-bridge/internal/paths"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// The fake's users of the Hub tests, and the password of b (a's is the
// fake's own).
const (
	userA     = "a@x"
	userB     = "b@x"
	userC     = "c@x"
	passwordB = "hub-test-password-b"
	// aliasA is another address of a's Proton user: SkipSRP signs it in
	// as a.
	aliasA = "second-a@x"
)

type hubEnv struct {
	f    *protontest.Fake
	clk  *clock
	dirs paths.Dirs
	cfg  config.Config

	amu    sync.Mutex
	expiry []func() // the pending logins' expiry timers, fired by hand
	// sleep, when set before open, is the services' Sleep (else the
	// clock's).
	sleep func(ctx context.Context, d time.Duration) error
	// sessions records the tokens SkipSRP handed out, by username.
	smu      sync.Mutex
	sessions map[string]api.Tokens
	// http, when set before open, is the services' HTTP client.
	http *http.Client
	// keyring, when set before open, is the Hub's desktop keyring (else
	// one with no Secret Service: a test never reaches the real one).
	keyring service.Keyring
}

func newHubEnv(t *testing.T) *hubEnv {
	t.Helper()
	e := &hubEnv{clk: &clock{now: t0}, sessions: map[string]api.Tokens{}}
	e.f = protontest.New(t, protontest.Options{Now: e.clk.Now, Username: userA})
	e.f.AddUser(userB, passwordB)
	e.f.AddUser(userC, passwordB)
	root := t.TempDir()
	e.dirs = paths.Dirs{Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	e.cfg = config.Defaults(e.dirs)
	e.cfg.Proton.BaseURL = e.f.URL
	return e
}

// afterFunc records each expiry timer instead of arming it.
func (e *hubEnv) afterFunc(_ time.Duration, f func()) func() bool {
	e.amu.Lock()
	defer e.amu.Unlock()
	e.expiry = append(e.expiry, f)
	return func() bool { return true }
}

// expireAll fires every recorded expiry timer, as 5 minutes passing would.
func (e *hubEnv) expireAll() {
	e.amu.Lock()
	fs := slices.Clone(e.expiry)
	e.amu.Unlock()
	for _, f := range fs {
		f()
	}
}

func (e *hubEnv) options() service.HubOptions {
	sleep := e.clk.Sleep
	if e.sleep != nil {
		sleep = e.sleep
	}
	kr := e.keyring
	if kr == nil {
		kr = &fakeKeyring{absent: true}
	}
	return service.HubOptions{Options: service.Options{
		Dirs: e.dirs, Config: e.cfg, Now: e.clk.Now, Sleep: sleep, AfterFunc: e.afterFunc, HTTP: e.http,
	}, Keyring: kr}
}

// open opens a Hub on the env's state, closed with the test.
func (e *hubEnv) open(t *testing.T) *service.Hub {
	t.Helper()
	h, err := service.OpenHub(e.options())
	if err != nil {
		t.Fatalf("OpenHub: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// skip makes h's logins take their session from the fake's pool instead of
// SRP; aliasA signs in as a's user.
func (e *hubEnv) skip(t *testing.T, h *service.Hub) {
	t.Helper()
	h.SkipSRP(func(username string) (api.Tokens, string) {
		u := strings.ToLower(username)
		if u == aliasA {
			u = userA
		}
		tok := e.f.Login(t, u)
		e.smu.Lock()
		e.sessions[strings.ToLower(username)] = tok
		e.smu.Unlock()
		return tok, e.f.UserID(u)
	})
}

func (e *hubEnv) session(username string) api.Tokens {
	e.smu.Lock()
	defer e.smu.Unlock()
	return e.sessions[username]
}

func (e *hubEnv) password(username string) string {
	if strings.EqualFold(username, userA) || username == aliasA {
		return e.f.Password
	}
	return passwordB
}

// login logs in as username on h after the login guard's interval.
func (e *hubEnv) login(t *testing.T, h *service.Hub, username string) (service.LoginResult, error) {
	t.Helper()
	e.clk.advance(loginguard.MinInterval + time.Second)
	return h.Login(t.Context(), service.LoginRequest{Username: username, Password: e.password(username)})
}

func (e *hubEnv) mustLogin(t *testing.T, h *service.Hub, username string) service.LoginResult {
	t.Helper()
	res, err := e.login(t, h, username)
	if err != nil {
		t.Fatalf("Login(%s): %v", username, err)
	}
	return res
}

// accountDirs lists the directories under accounts/.
func (e *hubEnv) accountDirs(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(store.AccountsDir(e.dirs.State))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, en := range entries {
		if en.IsDir() {
			out = append(out, en.Name())
		}
	}
	return out
}

func status(t *testing.T, h *service.Hub, selector string) service.Status {
	t.Helper()
	a, _, err := h.Account(selector)
	if err != nil {
		t.Fatalf("Account(%q): %v", selector, err)
	}
	st, err := a.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func ids(list []service.AccountInfo) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.ID)
	}
	slices.Sort(out)
	return out
}

// writeM5 makes an M5 state at the root: a Local on it logs in as a, which
// creates its default CalDAV client. It returns that client's password.
func (e *hubEnv) writeM5(t *testing.T) string {
	t.Helper()
	l, err := service.NewLocal(service.Options{Dirs: e.dirs, Config: e.cfg, Now: e.clk.Now, Sleep: e.clk.Sleep})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	l.SkipSRP(func(username string) (api.Tokens, string) { return e.f.Login(t, username), e.f.UserID(username) })
	if _, err := l.Login(t.Context(), service.LoginRequest{Username: userA, Password: e.f.Password}); err != nil {
		t.Fatal(err)
	}
	creds, err := l.ShowClient(t.Context(), "")
	if err != nil || creds.Password == "" {
		t.Fatalf("ShowClient = %v, %v", creds.Password != "", err)
	}
	return creds.Password
}

func TestOpenHubMigratesM5State(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	pw := e.writeM5(t)
	h := e.open(t)
	list := h.Accounts()
	if len(list) != 1 || list[0].Address != userA || list[0].Phase != string(service.StateReady) || list[0].Pending || !list[0].CalDAV {
		t.Fatalf("Accounts = %+v, want a, ready, CalDAV on", list)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{list[0].ID}) {
		t.Fatalf("accounts/ = %v, want [%s]", got, list[0].ID)
	}
	if _, err := os.Stat(filepath.Join(e.dirs.State, "state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("root state.json still there: %v", err)
	}
	a, _, err := h.Account("")
	if err != nil {
		t.Fatal(err)
	}
	if st, err := a.Status(t.Context()); err != nil || st.Phase != string(service.StateReady) || st.Secrets != "sealed" {
		t.Fatalf("Status = %+v, %v, want ready and sealed", st, err)
	}
	if ok, _ := a.CheckClient(t.Context(), pw, "192.0.2.1:1"); !ok {
		t.Error("the M5 CalDAV password no longer verifies")
	}
}

func TestOpenHubRefusesWhileM5SyncLockHeld(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	if err := store.SaveState(e.dirs.State, store.State{Phase: store.PhaseLoggedOut, Address: userA}); err != nil {
		t.Fatal(err)
	}
	unlock, err := filelock.Lock(t.Context(), filepath.Join(e.dirs.State, "sync.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	_, err = service.OpenHub(e.options())
	ee := wantExit(t, err, exitcode.Blocked)
	if ee.Error() != "another pcb holds the state" || ee.Hint != "stop the running pcb first" {
		t.Errorf("error = %q, hint %q", ee.Error(), ee.Hint)
	}
	if _, err := os.Stat(filepath.Join(e.dirs.State, "state.json")); err != nil {
		t.Errorf("the M5 state moved while its lock was held: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.dirs.State, "layout.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("layout.json written while the lock was held: %v", err)
	}
}

// With layout v2 the root sync.lock is the serving process's: a Hub opens
// while it is held (ruling R2).
func TestOpenHubIgnoresSyncLockOnLayoutV2(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	_ = e.open(t).Close()
	unlock, err := filelock.Lock(t.Context(), filepath.Join(e.dirs.State, "sync.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	h, err := service.OpenHub(e.options())
	if err != nil {
		t.Fatalf("OpenHub on layout v2 with the root sync.lock held: %v", err)
	}
	_ = h.Close()
}

func TestOpenHubRefusesLegacyBesideLayout(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	_ = e.open(t).Close()
	if err := store.SaveState(e.dirs.State, store.State{Phase: store.PhaseLoggedOut}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dirs.State, "secrets.sealed"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Ruling R36: a person must act (10), so a unit that does not restart
	// on 10 stops instead of looping.
	_, err := service.OpenHub(e.options())
	ee := wantExit(t, err, exitcode.MustAct)
	if msg := ee.Error(); !strings.Contains(msg, "state.json, secrets.sealed") || !strings.Contains(msg, e.dirs.State) {
		t.Errorf("message %q does not name the files and the directory", msg)
	}
	if ee.Hint != "remove them or move the state directory aside: this pcb version cannot be downgraded" {
		t.Errorf("hint = %q", ee.Hint)
	}
}

func TestOpenHubRefusesNewerLayout(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	if err := os.MkdirAll(e.dirs.State, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dirs.State, "layout.json"), []byte(`{"version": 3}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := service.OpenHub(e.options())
	if ee := wantExit(t, err, exitcode.MustAct); ee.Hint == "" || !strings.Contains(ee.Error(), "newer pcb") {
		t.Errorf("error = %q, hint %q, want a newer pcb named and a hint", ee.Error(), ee.Hint)
	}
}

// Ruling R36: a damaged layout.json needs a person (10), as a damaged
// state.json does.
func TestOpenHubRefusesDamagedLayout(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	if err := os.MkdirAll(e.dirs.State, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dirs.State, "layout.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := service.OpenHub(e.options())
	if ee := wantExit(t, err, exitcode.MustAct); !strings.Contains(ee.Error(), "damaged") || ee.Hint != "run pcb doctor" {
		t.Errorf("error = %q, hint %q, want the damaged layout and pcb doctor", ee.Error(), ee.Hint)
	}
}

// Ruling R36: a layout.json pcb cannot read (permissions) needs a person
// too: no restart fixes it.
func TestOpenHubRefusesUnreadableLayout(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	_ = e.open(t).Close()
	path := filepath.Join(e.dirs.State, "layout.json")
	acltest.Unreadable(t, path)
	_, err := service.OpenHub(e.options())
	if ee := wantExit(t, err, exitcode.MustAct); !strings.Contains(ee.Error(), "cannot use the state layout") || !strings.Contains(ee.Error(), path) {
		t.Errorf("error = %q, want the unreadable layout.json named", ee.Error())
	}
}

// Ruling R36: another pcb moving the state (layout.lock held) may pass by
// itself: Blocked (20), unlike the layout errors.
func TestOpenHubRefusesWhileLayoutLockHeld(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	if err := os.MkdirAll(e.dirs.State, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := filelock.Lock(t.Context(), filepath.Join(e.dirs.State, "layout.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	_, err = service.OpenHub(e.options())
	if ee := wantExit(t, err, exitcode.Blocked); !strings.Contains(ee.Error(), "another pcb is moving the state") {
		t.Errorf("error = %q, want another pcb moving the state", ee.Error())
	}
}

func TestLoginAddsSecondAccount(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	rb := e.mustLogin(t, h, userB)
	if ra.State != service.StateReady || rb.State != service.StateReady {
		t.Fatalf("states = %q, %q, want ready", ra.State, rb.State)
	}
	if ra.Account == "" || ra.Account == rb.Account || !store.ValidLocalID(ra.Account) || !store.ValidLocalID(rb.Account) {
		t.Fatalf("local IDs = %q, %q, want two distinct ones", ra.Account, rb.Account)
	}
	if got, want := ids(h.Accounts()), ids([]service.AccountInfo{{ID: ra.Account}, {ID: rb.Account}}); !slices.Equal(got, want) {
		t.Fatalf("Accounts = %v, want %v", got, want)
	}
	if got := e.accountDirs(t); len(got) != 2 {
		t.Fatalf("accounts/ = %v, want two directories", got)
	}
	for id, want := range map[string]string{ra.Account: userA, rb.Account: userB} {
		if st := status(t, h, id); st.Address != want || st.Phase != string(service.StateReady) {
			t.Errorf("account %s: address %q phase %q, want %q ready", id, st.Address, st.Phase, want)
		}
	}
	list := h.Accounts()
	if list[0].Address != userA || list[1].Address != userB {
		t.Errorf("Accounts not sorted by address: %+v", list)
	}
	// One login guard for every account, at the root.
	if _, err := os.Stat(filepath.Join(e.dirs.State, "login.lock")); err != nil {
		t.Errorf("no login guard at the root: %v", err)
	}
	for _, id := range []string{ra.Account, rb.Account} {
		if _, err := os.Stat(filepath.Join(store.AccountDir(e.dirs.State, id), "login.lock")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("account %s has its own login guard: %v", id, err)
		}
	}
}

func TestHubSharesTheLimiter(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	e.mustLogin(t, h, userA)
	e.mustLogin(t, h, userB)
	a, _, err := h.Account(userA)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := h.Account(userB)
	if err != nil {
		t.Fatal(err)
	}
	sec, err := b.AddClient(t.Context(), "Phone")
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if ok, _ := a.CheckClient(t.Context(), "wrong", "203.0.113.5:1"); ok {
			t.Fatal("a wrong password was accepted")
		}
	}
	if ok, retry := b.CheckClient(t.Context(), sec.Password, "203.0.113.5:2"); ok || retry <= 0 {
		t.Errorf("b after 5 failures on a: ok=%v retry=%v, want refused with a wait", ok, retry)
	}
}

// The 2FA path of an add: the account joins once its code is in (ruling R10).
func TestLoginAddsSecondAccountWithTOTP(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	uri := e.f.SetTwoFA(userB, true)
	h.SkipSRP(nil) // SkipSRP opens sessions without 2FA
	rb := e.mustLogin(t, h, userB)
	if rb.State != service.StateNeedsTOTP || rb.Account == "" || rb.Account == ra.Account {
		t.Fatalf("Login(b) = %+v, want needs-totp on a new account", rb)
	}
	if info := find(h.Accounts(), rb.Account); info == nil || !info.Pending || info.Address != userB || info.Phase != string(service.StateNeedsTOTP) {
		t.Fatalf("b while its code is awaited = %+v, want pending, needs-totp", info)
	}
	res, err := h.SubmitTOTP(t.Context(), rb.Account, code(t, uri, e.clk.Now()))
	if err != nil {
		t.Fatalf("SubmitTOTP: %v", err)
	}
	if res.State != service.StateReady || res.Account != rb.Account {
		t.Fatalf("SubmitTOTP = %+v, want ready on %s", res, rb.Account)
	}
	if info := find(h.Accounts(), rb.Account); info == nil || info.Pending || info.Phase != string(service.StateReady) {
		t.Fatalf("b after its code = %+v, want ready, not pending", info)
	}
	if st := status(t, h, userB); st.Address != userB {
		t.Errorf("b's address = %q", st.Address)
	}
}

func TestSubmitTOTPWrongCodesLeaveNothing(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	uri := e.f.SetTwoFA(userB, true)
	h.SkipSRP(nil)
	rb := e.mustLogin(t, h, userB)
	wrong := wrongCode(t, uri, e.clk.Now())
	for try := 1; try <= 3; try++ {
		_, err := h.SubmitTOTP(t.Context(), userB, wrong)
		_ = wantExit(t, err, exitcode.MustAct)
		dirs := e.accountDirs(t)
		if try < 3 && !slices.Contains(dirs, rb.Account) {
			t.Fatalf("after %d wrong codes b's directory is gone, want it kept for the next try", try)
		}
		if try == 3 && !slices.Equal(dirs, []string{ra.Account}) {
			t.Fatalf("after 3 wrong codes accounts/ = %v, want only a's %s", dirs, ra.Account)
		}
	}
	if got := ids(h.Accounts()); !slices.Equal(got, []string{ra.Account}) {
		t.Errorf("Accounts = %v, want only a", got)
	}
}

func wrongCode(t *testing.T, uri string, at time.Time) string {
	t.Helper()
	right := map[string]bool{code(t, uri, at): true, code(t, uri, at.Add(-30*time.Second)): true, code(t, uri, at.Add(30*time.Second)): true}
	for _, c := range []string{"000000", "111111", "222222", "333333"} {
		if !right[c] {
			return c
		}
	}
	t.Fatal("no wrong code")
	return ""
}

func find(list []service.AccountInfo, id string) *service.AccountInfo {
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

func TestLoginExistingAddressRelogsThatAccount(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	if _, err := h.SignOut(t.Context(), userA, service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if info := find(h.Accounts(), ra.Account); info == nil || info.Phase != string(store.PhaseLoggedOut) || info.Pending || info.Address != userA {
		t.Fatalf("a after sign out = %+v, want listed, logged-out, not pending", info)
	}
	again := e.mustLogin(t, h, strings.ToUpper(userA))
	if again.Account != ra.Account {
		t.Fatalf("relogin went to %q, want %q", again.Account, ra.Account)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{ra.Account}) {
		t.Fatalf("accounts/ = %v, want only %s", got, ra.Account)
	}
	if st := status(t, h, ra.Account); st.Phase != string(service.StateReady) {
		t.Errorf("phase = %q, want ready", st.Phase)
	}
}

func TestFailedAddLeavesNothing(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	h.SkipSRP(nil) // the password is checked by SRP
	e.clk.advance(loginguard.MinInterval + time.Second)
	_, err := h.Login(t.Context(), service.LoginRequest{Username: userC, Password: "not-the-password"})
	_ = wantExit(t, err, exitcode.MustAct)
	if got := e.accountDirs(t); !slices.Equal(got, []string{ra.Account}) {
		t.Fatalf("accounts/ = %v, want only a's %s", got, ra.Account)
	}
	if got := ids(h.Accounts()); !slices.Equal(got, []string{ra.Account}) {
		t.Errorf("Accounts = %v, want only a", got)
	}
}

func TestCaptchaAddIsPending(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	e.f.SetCaptchaFor(userB, "tok")
	h.SkipSRP(nil) // SkipSRP skips the CAPTCHA too
	rb := e.mustLogin(t, h, userB)
	if rb.State != service.StateNeedsCaptcha || rb.Account == "" || rb.Account == ra.Account {
		t.Fatalf("Login(b) = %+v, want needs-captcha on a new account", rb)
	}
	info := find(h.Accounts(), rb.Account)
	if info == nil || !info.Pending || info.Address != userB || info.Phase != string(store.PhaseNeedsCaptcha) {
		t.Fatalf("b = %+v, want pending, needs-captcha", info)
	}
	if a := find(h.Accounts(), ra.Account); a == nil || a.Pending {
		t.Fatalf("a = %+v, want not pending", a)
	}
	_, got, err := h.Account("")
	if err != nil || got.ID != ra.Account {
		t.Fatalf(`Account("") = %+v, %v, want a (b is pending)`, got, err)
	}
	if _, got, err := h.Account(userB); err != nil || got.ID != rb.Account {
		t.Errorf("Account(b) = %+v, %v, want the pending b", got, err)
	}
}

func TestLoginSameAddressReusesPendingAccount(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.f.SetTwoFA(userB, true)
	first := e.mustLogin(t, h, userB)
	second := e.mustLogin(t, h, userB)
	if first.State != service.StateNeedsTOTP || second.State != service.StateNeedsTOTP {
		t.Fatalf("states = %q, %q, want needs-totp twice", first.State, second.State)
	}
	if second.Account != first.Account {
		t.Fatalf("second login on %q, want the pending %q", second.Account, first.Account)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{first.Account}) {
		t.Fatalf("accounts/ = %v, want one directory", got)
	}
}

func TestPendingExpiresAfter24h(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.f.SetCaptchaFor(userB, "tok")
	rb := e.mustLogin(t, h, userB)
	if rb.State != service.StateNeedsCaptcha {
		t.Fatalf("state = %q", rb.State)
	}
	created := e.clk.Now()
	_ = h.Close()

	e.clk.set(created.Add(23 * time.Hour))
	h = e.open(t)
	if find(h.Accounts(), rb.Account) == nil || !slices.Equal(e.accountDirs(t), []string{rb.Account}) {
		t.Fatalf("pending b gone after 23 h; accounts/ = %v", e.accountDirs(t))
	}
	_ = h.Close()

	e.clk.set(created.Add(24*time.Hour + time.Second))
	h = e.open(t)
	if len(h.Accounts()) != 0 || len(e.accountDirs(t)) != 0 {
		t.Fatalf("pending b kept after 24 h: %+v, accounts/ = %v", h.Accounts(), e.accountDirs(t))
	}
}

// A signed-out account whose relogin met a CAPTCHA is not a pending add
// (it lost its Proton user ID with the sign-out, not its history): it is
// counted by the selector and never expires.
func TestSignedOutAccountStoppedByCaptchaDoesNotExpire(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	if _, err := h.SignOut(t.Context(), ra.Account, service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	e.f.SetCaptchaFor(userA, "tok")
	h.SkipSRP(nil) // SkipSRP skips the CAPTCHA too
	if res := e.mustLogin(t, h, userA); res.State != service.StateNeedsCaptcha || res.Account != ra.Account {
		t.Fatalf("relogin = %+v, want needs-captcha on %s", res, ra.Account)
	}
	if info := find(h.Accounts(), ra.Account); info == nil || info.Pending {
		t.Fatalf("a = %+v, want listed, not pending", info)
	}
	_ = h.Close()
	e.clk.advance(48 * time.Hour)
	h = e.open(t)
	if find(h.Accounts(), ra.Account) == nil {
		t.Fatalf("signed-out a gone after 48 h; accounts/ = %v", e.accountDirs(t))
	}
	if _, got, err := h.Account(""); err != nil || got.ID != ra.Account {
		t.Errorf(`Account("") = %+v, %v, want a`, got, err)
	}
}

func TestSameUserOtherAddressIsRefused(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	_, err := e.login(t, h, aliasA)
	ee := wantExit(t, err, exitcode.MustAct)
	if !strings.Contains(ee.Error(), userA) {
		t.Errorf("message %q does not name %s", ee.Error(), userA)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{ra.Account}) {
		t.Fatalf("accounts/ = %v, want only a's %s", got, ra.Account)
	}
	// Ruling R12: the session the refused login opened is revoked.
	if tok := e.session(aliasA); tok.AccessToken == "" || sessionAliveOn(t, e.f.URL, tok) {
		t.Errorf("the refused login's session is still alive (tokens recorded: %t)", tok.AccessToken != "")
	}
	if !sessionAliveOn(t, e.f.URL, e.session(userA)) {
		t.Error("a's own session was revoked")
	}
	if st := status(t, h, ra.Account); st.Phase != string(service.StateReady) {
		t.Errorf("a's phase = %q, want ready", st.Phase)
	}
}

// sessionAliveOn reports whether tok still authenticates on the fake at url.
func sessionAliveOn(t *testing.T, url string, tok api.Tokens) bool {
	t.Helper()
	c := api.New(tok, api.Options{BaseURL: url, HTTP: &http.Client{Timeout: 5 * time.Second}})
	return c.Get(t.Context(), "/core/v4/users", nil, nil) == nil
}

func (c *clock) set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at
}

func TestSelectorRules(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	_, _, err := h.Account("")
	if ee := wantExit(t, err, exitcode.MustAct); ee.Error() != "no account" || !errors.Is(err, service.ErrNoAccount) {
		t.Errorf("zero accounts: %q, want no account", ee.Error())
	}
	_, _, err = h.Account("nobody@x")
	if ee := wantExit(t, err, exitcode.Usage); ee.Error() != "no account nobody@x" {
		t.Errorf("unknown: %q", ee.Error())
	}

	ra := e.mustLogin(t, h, userA)
	if _, got, err := h.Account(""); err != nil || got.ID != ra.Account {
		t.Fatalf(`one account: Account("") = %+v, %v`, got, err)
	}

	rb := e.mustLogin(t, h, userB)
	_, _, err = h.Account("")
	ee := wantExit(t, err, exitcode.Usage)
	if ee.Error() != "several accounts: name one with --account" {
		t.Errorf("two accounts: %q", ee.Error())
	}
	var several *service.SeveralAccountsError
	if !errors.As(err, &several) || !slices.Equal(ids(several.Accounts), ids([]service.AccountInfo{{ID: ra.Account}, {ID: rb.Account}})) {
		t.Errorf("two accounts: the error does not list both: %+v", several)
	}
	for sel, want := range map[string]string{rb.Account: rb.Account, "B@X": rb.Account, "A@x": ra.Account, ra.Account: ra.Account} {
		if _, got, err := h.Account(sel); err != nil || got.ID != want {
			t.Errorf("Account(%q) = %+v, %v, want %s", sel, got, err, want)
		}
	}
}

func TestRemoveDeletesOnlyThatAccount(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	rb := e.mustLogin(t, h, userB)
	info, err := h.Remove(t.Context(), userA, service.LogoutRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != ra.Account {
		t.Errorf("Remove returned %+v, want a", info)
	}
	if _, err := os.Stat(store.AccountDir(e.dirs.State, ra.Account)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a's directory is still there: %v", err)
	}
	if sessionAliveOn(t, e.f.URL, e.session(userA)) {
		t.Error("a's session was not revoked")
	}
	if got := ids(h.Accounts()); !slices.Equal(got, []string{rb.Account}) {
		t.Fatalf("Accounts = %v, want only b", got)
	}
	if st := status(t, h, ""); st.Phase != string(service.StateReady) || st.Address != userB {
		t.Errorf("b = %+v, want ready", st)
	}
}

func TestSetCalDAVPersists(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	info, err := h.SetCalDAV(t.Context(), userA, false)
	if err != nil || info.CalDAV {
		t.Fatalf("SetCalDAV(off) = %+v, %v", info, err)
	}
	_ = h.Close()
	h = e.open(t)
	if got := find(h.Accounts(), ra.Account); got == nil || got.CalDAV {
		t.Fatalf("after reopening: %+v, want CalDAV off", got)
	}
	if info, err := h.SetCalDAV(t.Context(), ra.Account, true); err != nil || !info.CalDAV {
		t.Fatalf("SetCalDAV(on) = %+v, %v", info, err)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || !got.CalDAV {
		t.Fatalf("after on: %+v", got)
	}
}

// Design §5.5b: the MCP switch is the state.json key "mcp"; absent (every
// account before M8) it is on. It survives a reopening and a sign-out, and
// leaves the CalDAV switch alone.
func TestSetMCPPersists(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	dir := store.AccountDir(e.dirs.State, ra.Account)
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"mcp"`) {
		t.Fatalf("a new account's state.json has an mcp key: %s", raw)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || !got.MCP {
		t.Fatalf("a new account: %+v, want MCP on (no mcp key)", got)
	}
	info, err := h.SetMCP(t.Context(), userA, service.MCPOff)
	if err != nil || info.MCP || !info.CalDAV || info.ID != ra.Account {
		t.Fatalf("SetMCP(off) = %+v, %v; want MCP off, CalDAV on", info, err)
	}
	if st, err := store.LoadState(dir); err != nil || st.MCP == nil || *st.MCP || st.CalDAV != nil {
		t.Fatalf("state.json after off: mcp %v, caldav %v, %v; want mcp false, caldav absent", st.MCP, st.CalDAV, err)
	}
	_ = h.Close()
	h = e.open(t)
	if got := find(h.Accounts(), ra.Account); got == nil || got.MCP || !got.CalDAV {
		t.Fatalf("after reopening: %+v, want MCP off, CalDAV on", got)
	}
	if _, err := h.SignOut(t.Context(), ra.Account, service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || got.MCP {
		t.Fatalf("after a sign-out: %+v, want MCP still off", got)
	}
	if info, err := h.SetMCP(t.Context(), ra.Account, service.MCPReadWrite); err != nil || !info.MCP {
		t.Fatalf("SetMCP(on) = %+v, %v", info, err)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || !got.MCP {
		t.Fatalf("after on: %+v", got)
	}
	if _, err := h.SetMCP(t.Context(), "nobody@x", service.MCPOff); exitcode.From(err) != exitcode.Usage {
		t.Errorf("SetMCP of an unknown account = %v, want exit 2", err)
	}
}

// The MCP switch's read-only mode is the state.json key mcp_read_only
// beside mcp: absent (every account before it) is read-write. It survives
// a reopening and a sign-out; off then on (the alias of read-write) drops
// it; an unknown mode writes nothing.
func TestSetMCPReadOnlyPersists(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	dir := store.AccountDir(e.dirs.State, ra.Account)
	if got := find(h.Accounts(), ra.Account); got == nil || got.MCPMode != service.MCPReadWrite || !got.MCP {
		t.Fatalf("a new account: %+v, want MCP read-write", got)
	}
	info, err := h.SetMCP(t.Context(), userA, service.MCPReadOnly)
	if err != nil || info.MCPMode != service.MCPReadOnly || !info.MCP || !info.CalDAV {
		t.Fatalf("SetMCP(read-only) = %+v, %v; want MCP read-only (on), CalDAV on", info, err)
	}
	if st, err := store.LoadState(dir); err != nil || st.MCP == nil || !*st.MCP || !st.MCPReadOnly {
		t.Fatalf("state.json after read-only: mcp %v, mcp_read_only %v, %v; want true, true", st.MCP, st.MCPReadOnly, err)
	}
	_ = h.Close()
	h = e.open(t)
	if got := find(h.Accounts(), ra.Account); got == nil || got.MCPMode != service.MCPReadOnly {
		t.Fatalf("after reopening: %+v, want MCP read-only", got)
	}
	if _, err := h.SignOut(t.Context(), ra.Account, service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || got.MCPMode != service.MCPReadOnly {
		t.Fatalf("after a sign-out: %+v, want MCP still read-only", got)
	}
	if _, err := h.SetMCP(t.Context(), ra.Account, "write-only"); exitcode.From(err) != exitcode.Usage {
		t.Errorf("SetMCP(write-only) = %v, want exit 2", err)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || got.MCPMode != service.MCPReadOnly {
		t.Fatalf("after an unknown mode: %+v, want MCP still read-only", got)
	}
	if info, err := h.SetMCP(t.Context(), ra.Account, service.MCPOff); err != nil || info.MCPMode != service.MCPOff || info.MCP {
		t.Fatalf("SetMCP(off) = %+v, %v", info, err)
	}
	if st, err := store.LoadState(dir); err != nil || st.MCPReadOnly {
		t.Fatalf("state.json after off: mcp_read_only %v, %v; want it dropped", st.MCPReadOnly, err)
	}
	mode, err := service.ParseMCPMode("on")
	if err != nil {
		t.Fatal(err)
	}
	if info, err := h.SetMCP(t.Context(), ra.Account, mode); err != nil || info.MCPMode != service.MCPReadWrite {
		t.Fatalf("SetMCP(on) = %+v, %v; want read-write", info, err)
	}
}

// ParseMCPMode takes the three modes and on (read-write); anything else
// is a usage error.
func TestParseMCPMode(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]service.MCPMode{"off": service.MCPOff, "read-only": service.MCPReadOnly,
		"read-write": service.MCPReadWrite, "on": service.MCPReadWrite} {
		if got, err := service.ParseMCPMode(in); err != nil || got != want {
			t.Errorf("ParseMCPMode(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "ro", "Read-Only", "true", "full"} {
		if got, err := service.ParseMCPMode(in); exitcode.From(err) != exitcode.Usage {
			t.Errorf("ParseMCPMode(%q) = %q, %v; want exit 2", in, got, err)
		}
	}
}

// Ruling R11, lazily: an add whose 2FA code never came is gone at the next
// listing once its login expired.
func TestExpiredTOTPAddIsRemovedLazily(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.f.SetTwoFA(userB, true)
	rb := e.mustLogin(t, h, userB)
	if rb.State != service.StateNeedsTOTP || find(h.Accounts(), rb.Account) == nil {
		t.Fatalf("Login(b) = %+v, want a listed needs-totp add", rb)
	}
	e.expireAll()
	if got := h.Accounts(); len(got) != 0 {
		t.Fatalf("Accounts after the login expired = %+v, want none", got)
	}
	if got := e.accountDirs(t); len(got) != 0 {
		t.Errorf("accounts/ = %v, want empty", got)
	}
}

// Ruling R11, at open: an abandoned add's directory goes once it is older
// than the login TTL and a margin; a younger one may be another process's
// add in flight and stays (unlisted). One that holds answers.sealed or
// trusted.sealed holds data, so it is not an abandoned add, however old.
func TestOpenHubRemovesOldAbandonedAdds(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	_ = e.open(t).Close()
	old, young, answers, trusted := "0000000a", "0000000b", "0000000c", "0000000d"
	for id, age := range map[string]time.Duration{old: 7 * time.Minute, young: time.Minute, answers: 7 * time.Minute, trusted: 7 * time.Minute} {
		dir := store.AccountDir(e.dirs.State, id)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		switch id {
		case answers:
			if err := os.WriteFile(filepath.Join(dir, "answers.sealed"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		case trusted:
			// issue #188: a trust list written on a pending add keeps the
			// directory from the abandoned-add sweep, as answers.sealed does.
			if err := os.WriteFile(filepath.Join(dir, "trusted.sealed"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		at := e.clk.Now().Add(-age)
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
	}
	h := e.open(t)
	if got := h.Accounts(); len(got) != 2 || got[0].ID != answers || got[1].ID != trusted {
		t.Errorf("Accounts = %+v, want only %s and %s listed", got, answers, trusted)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{young, answers, trusted}) {
		t.Fatalf("accounts/ = %v, want the young %s and the data-holding %s, %s", got, young, answers, trusted)
	}
}

func TestSecondLoginWhileOneRunsIsRefused(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	// Hold the first login at its key call until the second was refused:
	// no timer decides how long it runs, and no deadline how long it takes
	// to get there, whatever the load.
	hold := e.f.HoldNext("GET", "/core/v4/keys/salts")
	t.Cleanup(hold.Release)
	done := make(chan error, 1)
	go func() {
		_, err := e.login(t, h, userA)
		done <- err
	}()
	select {
	case <-hold.Reached():
	case err := <-done:
		t.Fatalf("the first login ended before its key call: %v", err)
	}
	if !h.LoginInProgress() {
		t.Error("LoginInProgress is false while a login runs")
	}
	_, err := h.Login(t.Context(), service.LoginRequest{Username: userB, Password: passwordB})
	if ee := wantExit(t, err, exitcode.MustAct); ee.Error() != "a login is already in progress" {
		t.Errorf("second login: %q", ee.Error())
	}
	hold.Release()
	if err := <-done; err != nil {
		t.Fatalf("first login: %v", err)
	}
	if h.LoginInProgress() {
		t.Error("LoginInProgress is still true after the login ended")
	}
}

func TestOnChangeRunsOutsideTheHubLock(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	var calls atomic.Int32
	var seen atomic.Int32
	h.OnChange(func() {
		calls.Add(1)
		seen.Store(int32(len(h.Accounts()))) // deadlocks if called under the Hub's lock
	})
	ra := e.mustLogin(t, h, userA)
	if calls.Load() != 1 || seen.Load() != 1 {
		t.Fatalf("after an add: %d calls, %d accounts seen", calls.Load(), seen.Load())
	}
	if _, err := h.SetCalDAV(t.Context(), ra.Account, false); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("after a switch: %d calls, want 2", calls.Load())
	}
	// Ruling R17: a sign-out is a change too.
	if _, err := h.SignOut(t.Context(), ra.Account, service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 || seen.Load() != 1 {
		t.Fatalf("after a sign-out: %d calls, %d accounts seen, want 3 and 1", calls.Load(), seen.Load())
	}
	if _, err := h.Remove(t.Context(), ra.Account, service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 4 || seen.Load() != 0 {
		t.Fatalf("after a remove: %d calls, %d accounts seen, want 4 and 0", calls.Load(), seen.Load())
	}
}

// A trust change notifies outside the account's gate, as OnChange promises:
// a callback that calls the Hub back — here removing the very account, which
// takes that gate for writing — must not deadlock. It did when the notify ran
// under the gate's read lock: the writer waited for the reader that waited
// for the callback.
func TestTrustChangeNotifiesOutsideTheAccountGate(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	key, err := crypto.GenerateKey("Bob", "bob@example.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	var firing atomic.Bool // the Remove below notifies again: fire once
	h.OnChange(func() {
		if firing.CompareAndSwap(false, true) {
			_, err := h.Remove(context.Background(), ra.Account, service.LogoutRequest{})
			removed <- err
		}
	})
	added := make(chan error, 1)
	go func() {
		_, err := h.TrustAdd(context.Background(), ra.Account, "bob@example.org", pub)
		added <- err
	}()
	select {
	case err := <-added:
		if err != nil {
			t.Fatalf("TrustAdd: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("TrustAdd deadlocked with a callback that calls the Hub back: the notify ran under the account's gate")
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("the callback's Remove: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the callback's Remove did not run")
	}
	if n := len(h.Accounts()); n != 0 {
		t.Errorf("%d accounts after the callback's Remove, want 0", n)
	}
}

// stripAddress removes the address from the root state.json, as an M5
// pcb wrote it (M5 had no such field).
func (e *hubEnv) stripAddress(t *testing.T) { t.Helper(); stripAddressIn(t, e.dirs.State) }

// stripAddressIn removes the address from the state.json of dir.
func stripAddressIn(t *testing.T, dir string) {
	t.Helper()
	if err := store.UpdateState(dir, func(s *store.State) error {
		s.Address = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"address"`) {
		t.Fatalf("state.json still has an address: %s", raw)
	}
}

// Ruling R16: an M5 state.json has no address; the Hub takes it from the
// sealed account, so the next login of that address finds the account.
func TestOpenHubBackfillsTheM5Address(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	e.writeM5(t)
	e.stripAddress(t)
	h := e.open(t)
	list := h.Accounts()
	if len(list) != 1 || list[0].Address != userA {
		t.Fatalf("Accounts = %+v, want a@x", list)
	}
	e.skip(t, h)
	if res := e.mustLogin(t, h, userA); res.Account != list[0].ID {
		t.Fatalf("Login(a) went to %q, want the migrated %q", res.Account, list[0].ID)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{list[0].ID}) {
		t.Errorf("accounts/ = %v, want only the migrated one", got)
	}
}

// Ruling R16: an M5 account migrated signed out has neither a session nor
// an address: the first login of an unknown address adopts it, keeping its
// CalDAV clients.
func TestLoginAdoptsTheSignedOutM5Account(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	pw := e.writeM5(t)
	l, err := service.NewLocal(service.Options{Dirs: e.dirs, Config: e.cfg, Now: e.clk.Now, Sleep: e.clk.Sleep})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Logout(t.Context(), service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	e.stripAddress(t)
	h := e.open(t)
	list := h.Accounts()
	if len(list) != 1 || list[0].Address != "" || list[0].Phase != string(store.PhaseLoggedOut) {
		t.Fatalf("Accounts = %+v, want one signed out with no address", list)
	}
	e.skip(t, h)
	if res := e.mustLogin(t, h, userA); res.Account != list[0].ID {
		t.Fatalf("Login(a) went to %q, want the migrated %q", res.Account, list[0].ID)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{list[0].ID}) {
		t.Fatalf("accounts/ = %v, want only the migrated one", got)
	}
	a, info, err := h.Account(userA)
	if err != nil || info.ID != list[0].ID {
		t.Fatalf("Account(a) = %+v, %v", info, err)
	}
	if ok, _ := a.CheckClient(t.Context(), pw, "192.0.2.1:1"); !ok {
		t.Error("the M5 CalDAV client was lost")
	}
}

// Ruling R37: only a signed-out account whose state.json reads is adopted
// by the login of an unknown address. One whose state.json cannot be read
// has no address to show either: the login adds a new account and leaves
// the broken one as it was.
func TestLoginDoesNotAdoptAnUnreadableAccount(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	rb := e.mustLogin(t, h, userB)
	broken := filepath.Join(store.AccountDir(e.dirs.State, rb.Account), "state.json")
	if err := os.WriteFile(broken, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rc, err := e.login(t, h, userC)
	if err != nil {
		t.Fatalf("Login(c) with b's state.json broken: %v", err)
	}
	if rc.Account == ra.Account || rc.Account == rb.Account {
		t.Fatalf("Login(c) went to %q, want a new account (a %q, b %q)", rc.Account, ra.Account, rb.Account)
	}
	if got, want := e.accountDirs(t), ids([]service.AccountInfo{{ID: ra.Account}, {ID: rb.Account}, {ID: rc.Account}}); !slices.Equal(got, want) {
		t.Errorf("accounts/ = %v, want %v", got, want)
	}
	if raw, err := os.ReadFile(broken); err != nil || string(raw) != "{not json" {
		t.Errorf("b's state.json = %q, %v; want it untouched", raw, err)
	}
	if st := status(t, h, userC); st.Phase != string(service.StateReady) || st.Address != userC {
		t.Errorf("c = %+v, want ready", st)
	}
}

// Ruling R37: an account whose state.json cannot be read is still found by
// the address of its sealed account: the login of that address meets the
// account's fault (exit 10, the way out named) instead of adding a second
// account for the same Proton user; another address of that user is
// refused as a duplicate.
func TestLoginOfAnUnreadableAccountsUserAddsNothing(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	broken := filepath.Join(store.AccountDir(e.dirs.State, ra.Account), "state.json")
	if err := os.WriteFile(broken, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.login(t, h, userA)
	if ee := wantExit(t, err, exitcode.MustAct); ee.Hint != "run pcb logout to reset it" {
		t.Errorf("Login(a): %q, hint %q; want a's state fault", ee.Error(), ee.Hint)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{ra.Account}) {
		t.Fatalf("accounts/ after Login(a) = %v, want only a's", got)
	}
	_, err = e.login(t, h, aliasA)
	if ee := wantExit(t, err, exitcode.MustAct); !strings.Contains(ee.Error(), ra.Account) {
		t.Errorf("Login(alias of a): %q, want the duplicate of %s refused", ee.Error(), ra.Account)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{ra.Account}) {
		t.Errorf("accounts/ after Login(alias of a) = %v, want only a's", got)
	}
	if sessionAliveOn(t, e.f.URL, e.session(aliasA)) {
		t.Error("the duplicate login's session was not revoked")
	}
}

// Ruling R37: a logged-in account with no address in its state.json is
// not adopted either: the login of an unknown address adds an account
// instead of colliding with that account's session.
func TestLoginDoesNotAdoptALoggedInAddresslessAccount(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	dirA := store.AccountDir(e.dirs.State, ra.Account)
	stripAddressIn(t, dirA)
	rc, err := e.login(t, h, userC)
	if err != nil {
		t.Fatalf("Login(c) beside a logged-in account with no address: %v", err)
	}
	if rc.Account == ra.Account {
		t.Fatalf("Login(c) adopted a's account %q", ra.Account)
	}
	st, err := store.LoadState(dirA)
	if err != nil || st.AccountID != e.f.UserID(userA) {
		t.Errorf("a's state = %+v, %v; want still a's user", st, err)
	}
	if got, want := e.accountDirs(t), ids([]service.AccountInfo{{ID: ra.Account}, {ID: rc.Account}}); !slices.Equal(got, want) {
		t.Errorf("accounts/ = %v, want %v", got, want)
	}
}

// Ruling R12: a refused duplicate whose session pcb could not revoke says
// where to end it.
func TestDuplicateRefusalNamesTheSessionsPageWhenTheRevokeFails(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	e.f.FailNext("DELETE", "/auth/v4", 400, 2001, 0)
	_, err := e.login(t, h, aliasA)
	ee := wantExit(t, err, exitcode.MustAct)
	if !strings.Contains(ee.Hint, service.SessionsPage) {
		t.Errorf("hint %q does not name %s", ee.Hint, service.SessionsPage)
	}
	if !strings.Contains(ee.Error(), userA) {
		t.Errorf("message %q does not name %s", ee.Error(), userA)
	}
	if got := e.accountDirs(t); !slices.Equal(got, []string{ra.Account}) {
		t.Errorf("accounts/ = %v, want only a's", got)
	}
}

// A call in flight on the account's API when Remove begins ends before the
// directory goes: it cannot bring the directory back.
func TestRemoveWaitsForTheCallsInFlight(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	a, _, err := h.Account(userA)
	if err != nil {
		t.Fatal(err)
	}
	dir := store.AccountDir(e.dirs.State, ra.Account)
	// Two client adds in flight: the first waits for clients.lock (held
	// here, as another process would), the second for the first.
	unlock, err := filelock.Lock(t.Context(), filepath.Join(dir, "clients.lock"))
	if err != nil {
		t.Fatal(err)
	}
	adds := make(chan error, 2)
	for _, name := range []string{"one", "two"} {
		go func() {
			_, err := a.AddClient(context.WithoutCancel(t.Context()), name)
			adds <- err
		}()
		// Room for this add to enter and block on clients.lock: it blocks in
		// a file lock, which nothing observes. Were it late, Remove would
		// win and the add's error below would fail the test, never pass it.
		time.Sleep(100 * time.Millisecond)
	}
	removed := make(chan error, 1)
	go func() {
		_, err := h.Remove(t.Context(), ra.Account, service.LogoutRequest{})
		removed <- err
	}()
	select {
	case err := <-removed:
		unlock()
		t.Fatalf("Remove returned while calls were in flight: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	for range 2 {
		if err := <-adds; err != nil {
			t.Errorf("a client add in flight before Remove failed: %v", err)
		}
	}
	if err := <-removed; err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a's directory is back after Remove: %v", err)
	}
	if _, err := a.Clients(t.Context()); err == nil {
		t.Error("a call after Remove succeeded")
	}
}

// A call that comes while Remove runs waits for it, then finds no account.
func TestCallDuringRemoveFindsNoAccount(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	a, _, err := h.Account(userA)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	h.LocalOf(ra.Account).OnWipe(func() {
		close(entered)
		<-release
	})
	removed := make(chan error, 1)
	go func() {
		_, err := h.Remove(t.Context(), ra.Account, service.LogoutRequest{})
		removed <- err
	}()
	<-entered
	added := make(chan error, 1)
	go func() {
		_, err := a.AddClient(t.Context(), "late")
		added <- err
	}()
	select {
	case err := <-added:
		close(release)
		t.Fatalf("AddClient returned during Remove: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-removed; err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if ee := wantExit(t, <-added, exitcode.Usage); !strings.HasPrefix(ee.Error(), "no account") {
		t.Errorf("AddClient after Remove: %q, want no account", ee.Error())
	}
	if _, err := os.Stat(store.AccountDir(e.dirs.State, ra.Account)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a's directory is there after Remove: %v", err)
	}
}

// AbandonLogin drops the login waiting for an account's 2FA code and
// nothing else: a ready account's stored session stays (review C I1).
func TestAbandonLoginKeepsTheStoredSession(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	e.f.SetTwoFA(userA, true)
	h.SkipSRP(nil)
	e.clk.advance(2 * time.Minute) // past the one-login-a-minute guard
	if res := e.mustLogin(t, h, userA); res.State != service.StateNeedsTOTP || res.Account != ra.Account {
		t.Fatalf("relogin = %+v, want needs-totp on %s", res, ra.Account)
	}
	if err := h.AbandonLogin(t.Context(), ra.Account); err != nil {
		t.Fatalf("AbandonLogin: %v", err)
	}
	if info := find(h.Accounts(), ra.Account); info == nil || info.Phase != string(service.StateReady) {
		t.Fatalf("after AbandonLogin: %+v, want ready", info)
	}
	if _, err := h.SubmitTOTP(t.Context(), ra.Account, "123456"); err == nil {
		t.Error("a code was taken after the login was abandoned")
	}
	// Nothing waiting: nothing changes.
	if err := h.AbandonLogin(t.Context(), ra.Account); err != nil {
		t.Errorf("AbandonLogin with nothing waiting: %v", err)
	}
	if info := find(h.Accounts(), ra.Account); info == nil || info.Phase != string(service.StateReady) {
		t.Errorf("after a second AbandonLogin: %+v, want ready", info)
	}
}

// On Windows a new state is sealed with DPAPI unless [secrets] backend is
// keyfile, without asking the desktop keyring; elsewhere the choice is
// unchanged.
func TestChooseSealerOnWindows(t *testing.T) {
	kr := &fakeKeyring{}
	for _, tc := range []struct{ goos, backend, want string }{
		{"windows", "auto", service.SealerDPAPI},
		{"windows", "keyfile", service.SealerKeyFile},
		{"linux", "keyfile", service.SealerKeyFile},
		{"linux", "auto", service.SealerSecretService}, // an unlocked keyring answers
	} {
		name, reason, err := service.ChooseSealerOn(tc.goos, tc.backend, kr)
		if name != tc.want || reason != "" || err != nil {
			t.Errorf("chooseSealerOn(%q, %q) = %q, %q, %v; want %q", tc.goos, tc.backend, name, reason, err, tc.want)
		}
	}
	if asked, _, _ := kr.counts(); asked != 1 {
		t.Errorf("the keyring was asked %d times, want once (linux auto only)", asked)
	}
	if _, _, err := service.ChooseSealerOn("windows", "auto", nil); err != nil {
		t.Errorf("windows auto with no keyring: %v", err)
	}
}

// On macOS the keyring is the keychain: auto and secret-service seal with it,
// and when it cannot be used the reason and the fix name it, not a Secret
// Service no Mac has.
func TestChooseSealerOnMacOS(t *testing.T) {
	for _, backend := range []string{"auto", "secret-service"} {
		if name, reason, err := service.ChooseSealerOn("darwin", backend, &fakeKeyring{}); name != service.SealerSecretService || reason != "" || err != nil {
			t.Errorf("%s, unlocked: %q, %q, %v; want the keychain", backend, name, reason, err)
		}
	}
	broken := brokenKeychain{&fakeKeyring{}}
	name, reason, err := service.ChooseSealerOn("darwin", "auto", broken)
	if name != service.SealerKeyFile || err != nil || reason != "the macOS keychain cannot be used: OSStatus -25307" {
		t.Errorf("auto, no keychain: %q, %q, %v; want the key file and why", name, reason, err)
	}
	_, _, err = service.ChooseSealerOn("darwin", "secret-service", broken)
	if exitcode.From(err) != exitcode.MustAct || !strings.Contains(exitcode.HintOf(err), "Keychain Access") {
		t.Errorf("secret-service, no keychain: %v (hint %q); want a MustAct naming Keychain Access", err, exitcode.HintOf(err))
	}
}

// brokenKeychain is a macOS keychain that does not answer.
type brokenKeychain struct{ *fakeKeyring }

func (brokenKeychain) Locked(context.Context) (bool, error) {
	return false, &seal.KeychainError{Cause: "OSStatus -25307"}
}

// A state whose layout.json names another system's sealer (a dpapi state
// copied off Windows, a secret-service one onto it) is a MustAct naming that
// system, with the way out.
func TestForeignStateNamesItsOS(t *testing.T) {
	t.Parallel()
	foreign, sys := service.SealerDPAPI, "Windows"
	if runtime.GOOS == "windows" {
		foreign, sys = service.SealerSecretService, "Linux"
	}
	e := newHubEnv(t)
	if err := os.MkdirAll(filepath.Join(e.dirs.State, "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dirs.State, "layout.json"), []byte(`{"version":2,"sealer":"`+foreign+`"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := service.OpenHub(e.options())
	if got := exitcode.From(err); got != exitcode.MustAct {
		t.Fatalf("OpenHub = %v (exit %d), want exit %d", err, got, exitcode.MustAct)
	}
	if msg := err.Error(); !strings.Contains(msg, "created on "+sys) || !strings.Contains(msg, "sealer "+foreign) || !strings.Contains(msg, e.dirs.State) {
		t.Errorf("message %q does not name %s, the sealer and the state", msg, sys)
	}
	if h := exitcode.HintOf(err); !strings.Contains(h, "pcb on "+sys) || !strings.Contains(h, "move "+e.dirs.State) || !strings.Contains(h, "pcb login") {
		t.Errorf("hint = %q", h)
	}
}

func TestNewSealerDPAPIKeyLivesInTheState(t *testing.T) {
	root := t.TempDir()
	cfgKey := filepath.Join(t.TempDir(), "secrets.key")
	s, err := service.NewSealer(root, service.SealerDPAPI, cfgKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := s.(*seal.DPAPI)
	if !ok || d.Path != filepath.Join(root, "secrets.key.dpapi") || s.Name() != service.SealerDPAPI {
		t.Fatalf("NewSealer(dpapi) = %#v, want a DPAPI sealer on %s", s, filepath.Join(root, "secrets.key.dpapi"))
	}
	if s, _ := service.NewSealer(root, service.SealerKeyFile, cfgKey, nil); s.(*seal.KeyFile).Path != cfgKey {
		t.Errorf("NewSealer(keyfile) = %#v", s)
	}
}

// On Windows a new state records dpapi and its first login writes the
// DPAPI key in the state directory, never the configured key file; Status
// names that key.
func TestNewStateOnWindowsSealsWithDPAPI(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("DPAPI is Windows only: TestChooseSealerOnWindows covers the choice here")
	}
	t.Parallel()
	e := newHubEnv(t)
	e.keyring = &fakeKeyring{}
	h := e.open(t)
	if got := layoutSealer(t, e); got != service.SealerDPAPI {
		t.Fatalf("layout sealer = %q, want dpapi", got)
	}
	if h.Sealer() != service.SealerDPAPI {
		t.Errorf("Hub.Sealer = %q", h.Sealer())
	}
	e.skip(t, h)
	id := e.mustLogin(t, h, userA).Account
	key := filepath.Join(e.dirs.State, seal.DPAPIKeyName)
	if err := (&seal.DPAPI{Path: key}).Check(); err != nil {
		t.Fatalf("DPAPI key after the login: %v", err)
	}
	if _, err := os.Stat(e.cfg.Secrets.KeyFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the configured key file %s was written (%v)", e.cfg.Secrets.KeyFile, err)
	}
	st := accountStatus(t, h, id)
	if st.Secrets != "sealed" || st.Sealer != service.SealerDPAPI || st.KeyFile != key || st.KeyFileAbsent {
		t.Errorf("status = secrets %q sealer %q key %q absent %v; want sealed, dpapi, %s", st.Secrets, st.Sealer, st.KeyFile, st.KeyFileAbsent, key)
	}
	if asked, _, _ := e.keyring.(*fakeKeyring).counts(); asked != 0 {
		t.Errorf("the keyring was asked %d times, want 0", asked)
	}
}

// OpenHub removes from the state root the temporary key files a crash left
// while the DPAPI key was being created (older than atomicfile.StaleAfter),
// not a recent one (a creation in progress) nor another file.
func TestOpenHubRemovesStaleKeyTempsAtTheRoot(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	if err := acl.MkdirAll(e.dirs.State); err != nil {
		t.Fatal(err)
	}
	now := e.clk.Now()
	files := map[string]time.Time{
		".key-stale":  now.Add(-2 * time.Hour),
		".key-recent": now.Add(-time.Minute),
		"other-old":   now.Add(-2 * time.Hour),
	}
	for name, at := range files {
		p := filepath.Join(e.dirs.State, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	e.open(t)
	for name, keep := range map[string]bool{".key-stale": false, ".key-recent": true, "other-old": true} {
		_, err := os.Stat(filepath.Join(e.dirs.State, name))
		if gone := errors.Is(err, os.ErrNotExist); gone == keep {
			t.Errorf("%s: gone %v, want kept %v (%v)", name, gone, keep, err)
		}
	}
}

// flakySealer is a key-file sealer that names itself dpapi and, once fail
// is set, cannot open its key as Windows cannot in a logon without the
// password (an unprotect *seal.ProtectError); with failSeal, only sealing
// fails, as a new key Windows cannot protect.
type flakySealer struct {
	seal.KeyFile
	fail, failSeal atomic.Bool
}

func (*flakySealer) Name() string { return service.SealerDPAPI }

func unprotectFailure() error {
	return &seal.ProtectError{Unprotect: true, Err: errors.New("CryptUnprotectData: Access is denied")}
}

func (s *flakySealer) Open(sealed, aad []byte) ([]byte, error) {
	if s.fail.Load() {
		return nil, unprotectFailure()
	}
	return s.KeyFile.Open(sealed, aad)
}

func (s *flakySealer) Seal(plaintext, aad []byte) ([]byte, error) {
	switch {
	case s.fail.Load():
		return nil, unprotectFailure()
	case s.failSeal.Load():
		return nil, &seal.ProtectError{Err: errors.New("CryptProtectData: Access is denied")}
	}
	return s.KeyFile.Seal(plaintext, aad)
}

// openFlaky opens a Hub sealed by a flakySealer, logged in as userA.
func openFlaky(t *testing.T, e *hubEnv) (*flakySealer, *service.Hub, string, service.API) {
	t.Helper()
	sealer := &flakySealer{KeyFile: seal.KeyFile{Path: e.cfg.Secrets.KeyFile}}
	o := e.options()
	o.Sealer = sealer
	h, err := service.OpenHub(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	e.skip(t, h)
	a := e.mustLogin(t, h, userA).Account
	api, _, err := h.Account(a)
	if err != nil {
		t.Fatal(err)
	}
	return sealer, h, a, api
}

// The CalDAV client commands give DPAPI's own fixes, never the key file's:
// a key out of this session's reach is Blocked with the sign-in hint (add
// and show), a new password Windows cannot protect is a MustAct with the
// protect hint (add).
func TestClientCommandsNameDPAPIFailures(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	sealer, _, _, api := openFlaky(t, e)
	if _, err := api.AddClient(t.Context(), "phone"); err != nil {
		t.Fatal(err)
	}
	check := func(what string, err error, code exitcode.Code, hint string) {
		t.Helper()
		if got := exitcode.From(err); got != code || exitcode.HintOf(err) != hint || !strings.Contains(err.Error(), "DPAPI could not") {
			t.Errorf("%s = %v (exit %d, hint %q), want exit %d, hint %q", what, err, got, exitcode.HintOf(err), code, hint)
		}
	}
	sealer.failSeal.Store(true)
	_, err := api.AddClient(t.Context(), "tablet")
	protectHint := "sign in to Windows once with this account's password (not over SSH with a key), then retry; or set [secrets] backend = \"keyfile\" in config.toml and move " +
		filepath.Dir(e.cfg.Secrets.KeyFile) + " aside before the next pcb login"
	check("add, protect failure", err, exitcode.MustAct, protectHint)
	sealer.failSeal.Store(false)
	sealer.fail.Store(true)
	_, err = api.AddClient(t.Context(), "tablet")
	check("add, unprotect failure", err, exitcode.Blocked, service.DPAPIUnprotectFix)
	_, err = api.ShowClient(t.Context(), "phone")
	check("show, unprotect failure", err, exitcode.Blocked, service.DPAPIUnprotectFix)
}

// A DPAPI key Windows cannot unprotect in this session is treated as an
// unavailable keyring: a pass fails Blocked with the cause and the
// sign-in hint (never a logout), Status keeps the phase and names the
// cause, the alert is key-unavailable without needs-login, and state.json
// keeps its phase.
func TestUnavailableDPAPIKeyIsNotANeedsLogin(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	sealer, h, a, api := openFlaky(t, e)
	sealer.fail.Store(true)

	const cause = "DPAPI could not unprotect the sealing key for this Windows user: CryptUnprotectData: Access is denied"
	_, err := api.Sync(t.Context(), service.SyncRequest{})
	if got := exitcode.From(err); got != exitcode.Blocked || err.Error() != cause {
		t.Errorf("Sync = %v (exit %d), want exit 20 %q", err, got, cause)
	}
	if hint := exitcode.HintOf(err); hint != service.DPAPIUnprotectFix || strings.Contains(hint, "logout") {
		t.Errorf("hint = %q, want %q", hint, service.DPAPIUnprotectFix)
	}
	st := accountStatus(t, h, a)
	if st.Secrets != service.SecretsKeyUnavailable || st.Phase != "ready" || st.SecretsCause != cause {
		t.Errorf("Status = secrets %q phase %q cause %q, want key-unavailable, the phase kept (ready), the cause", st.Secrets, st.Phase, st.SecretsCause)
	}
	var codes []string
	for _, al := range ctl.Alerts(ctl.AlertInput{Account: a, Login: st, Now: e.clk.Now()}) {
		codes = append(codes, al.Code)
		if al.Code == ctl.CodeKeyUnavailable && (al.Message != cause || al.Fix != service.DPAPIUnprotectFix) {
			t.Errorf("alert = %+v, want the cause and the sign-in fix", al)
		}
	}
	if !slices.Contains(codes, ctl.CodeKeyUnavailable) || slices.Contains(codes, ctl.CodeNeedsLogin) {
		t.Errorf("alerts = %v, want %s and no %s", codes, ctl.CodeKeyUnavailable, ctl.CodeNeedsLogin)
	}
	if stored, err := store.LoadState(store.AccountDir(e.dirs.State, a)); err != nil || stored.Phase != store.PhaseReady {
		t.Errorf("state.json phase = %q (%v), want ready kept", stored.Phase, err)
	}
	// Once the key opens again, the account serves with nothing re-sealed.
	sealer.fail.Store(false)
	if _, err := api.Sync(t.Context(), service.SyncRequest{}); err != nil {
		t.Errorf("Sync after the key opens again = %v", err)
	}
}

func TestHubRemoveDeletesAnswers(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	dir := store.AccountDir(e.dirs.State, ra.Account)
	answers := store.NewAnswers(dir, &seal.KeyFile{Path: e.cfg.Secrets.KeyFile})
	if err := answers.Update(t.Context(), func(l *store.AnswerLog) error {
		l.Intents = append(l.Intents, store.AnswerIntent{ID: "i1", Step: store.StepPrepared})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(answers.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Remove(t.Context(), userA, service.LogoutRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(answers.Path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("answers.sealed remains after the account was removed: %v", err)
	}
}

// answersState is the account's state.json, raw and decoded.
func answersState(t *testing.T, e *hubEnv, id string) (string, store.State) {
	t.Helper()
	dir := store.AccountDir(e.dirs.State, id)
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), st
}

// Turning the answers switch on needs Proton to allow mail: without it the
// call is a MustAct with the exact words, and nothing is written.
func TestSetAnswersOnNeedsMail(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	e.f.DenyMail(true)
	_, err := h.SetAnswers(t.Context(), userA, true)
	if exitcode.From(err) != exitcode.MustAct {
		t.Fatalf("SetAnswers(on) without mail = %v, want exit 10", err)
	}
	if got := err.Error(); !strings.Contains(got, "Proton does not let pcb send email for this account") {
		t.Errorf("message = %q", got)
	}
	if got := exitcode.HintOf(err); got != "answering invitations stays off" {
		t.Errorf("hint = %q", got)
	}
	raw, st := answersState(t, e, ra.Account)
	if strings.Contains(raw, "answers") || st.Answers {
		t.Errorf("state.json after the refusal: %s", raw)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || got.Answers {
		t.Errorf("account after the refusal: %+v, want Answers off", got)
	}
}

// A mail settings call that fails without saying "no mail" is Blocked, and
// nothing is written.
func TestSetAnswersOnBlockedOnError(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	for range 3 { // a GET is tried three times on a 5xx
		e.f.FailNext(http.MethodGet, "/mail/v4/settings", http.StatusServiceUnavailable, 0, 0)
	}
	_, err := h.SetAnswers(t.Context(), userA, true)
	if exitcode.From(err) != exitcode.Blocked {
		t.Fatalf("SetAnswers(on) on a 503 = %v, want exit 20", err)
	}
	if raw, st := answersState(t, e, ra.Account); strings.Contains(raw, "answers") || st.Answers {
		t.Errorf("state.json after the error: %s", raw)
	}
}

func TestSetAnswersOnAndOff(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	if got := find(h.Accounts(), ra.Account); got == nil || got.Answers {
		t.Fatalf("a new account: %+v, want Answers off", got)
	}
	info, err := h.SetAnswers(t.Context(), userA, true)
	if err != nil || !info.Answers || info.ID != ra.Account || !info.CalDAV {
		t.Fatalf("SetAnswers(on) = %+v, %v", info, err)
	}
	if _, st := answersState(t, e, ra.Account); !st.Answers {
		t.Error("state.json after on: Answers false")
	}
	if got := find(h.Accounts(), ra.Account); got == nil || !got.Answers {
		t.Errorf("Accounts after on: %+v", got)
	}
	// Off needs no mail: it writes at once.
	e.f.DenyMail(true)
	info, err = h.SetAnswers(t.Context(), userA, false)
	if err != nil || info.Answers {
		t.Fatalf("SetAnswers(off) = %+v, %v", info, err)
	}
	if raw, st := answersState(t, e, ra.Account); st.Answers || strings.Contains(raw, "answers") {
		t.Errorf("state.json after off: %s", raw)
	}
	if _, err := h.SetAnswers(t.Context(), "nobody@x", false); exitcode.From(err) != exitcode.Usage {
		t.Errorf("SetAnswers of an unknown account = %v, want exit 2", err)
	}
}

// Inviting needs the answers switch on, then Proton to allow mail; each
// refusal writes nothing. Off needs neither, and leaves answers on.
func TestSetInvitesNeedsAnswersAndMail(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	refused := func(when string, code exitcode.Code, msg, hint string) {
		t.Helper()
		before, _ := answersState(t, e, ra.Account)
		_, err := h.SetInvites(t.Context(), userA, true)
		if exitcode.From(err) != code {
			t.Fatalf("%s: SetInvites(on) = %v, want exit %d", when, err, code)
		}
		if got := err.Error(); !strings.Contains(got, msg) || exitcode.HintOf(err) != hint {
			t.Errorf("%s: %q (hint %q), want %q (hint %q)", when, got, exitcode.HintOf(err), msg, hint)
		}
		if after, _ := answersState(t, e, ra.Account); after != before {
			t.Errorf("%s: state.json is %s, was %s", when, after, before)
		}
		if got := find(h.Accounts(), ra.Account); got == nil || got.Invites {
			t.Errorf("%s: account %+v, want Invites off", when, got)
		}
	}
	// Without mail either: answers is asked for first, and Proton is not called.
	e.f.DenyMail(true)
	asked := e.f.Calls(http.MethodGet, "/mail/v4/settings")
	refused("answers off", exitcode.Usage, "inviting guests needs", "turn answering on first: pcb account answers on")
	if n := e.f.Calls(http.MethodGet, "/mail/v4/settings"); n != asked {
		t.Errorf("answers off: %d calls to the mail settings, want none", n-asked)
	}
	e.f.DenyMail(false)
	if _, err := h.SetAnswers(t.Context(), userA, true); err != nil {
		t.Fatal(err)
	}
	e.f.DenyMail(true)
	refused("no mail", exitcode.MustAct, "Proton does not let pcb send email for this account", "inviting guests stays off")
	e.f.DenyMail(false)

	info, err := h.SetInvites(t.Context(), userA, true)
	if err != nil || !info.Invites || !info.Answers || info.ID != ra.Account {
		t.Fatalf("SetInvites(on) = %+v, %v", info, err)
	}
	if _, st := answersState(t, e, ra.Account); !st.Invites || !st.Answers {
		t.Errorf("state.json after on: %+v", st)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || !got.Invites {
		t.Errorf("Accounts after on: %+v", got)
	}
	e.f.DenyMail(true)
	if info, err = h.SetInvites(t.Context(), userA, false); err != nil || info.Invites || !info.Answers {
		t.Fatalf("SetInvites(off) = %+v, %v; want answers left on", info, err)
	}
	if raw, st := answersState(t, e, ra.Account); strings.Contains(raw, "invites") || !st.Answers {
		t.Errorf("state.json after off: %s", raw)
	}
	if _, err := h.SetInvites(t.Context(), "nobody@x", true); exitcode.From(err) != exitcode.Usage || exitcode.HintOf(err) == "turn answering on first: pcb account answers on" {
		t.Errorf("SetInvites of an unknown account = %v (hint %q), want exit 2 for the account", err, exitcode.HintOf(err))
	}
}

// Turning answers off turns invites off with it, for good.
func TestAnswersOffTurnsInvitesOff(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	for _, set := range []func(context.Context, string, bool) (service.AccountInfo, error){h.SetAnswers, h.SetInvites} {
		if _, err := set(t.Context(), userA, true); err != nil {
			t.Fatal(err)
		}
	}
	info, err := h.SetAnswers(t.Context(), userA, false)
	if err != nil || info.Answers || info.Invites {
		t.Fatalf("SetAnswers(off) = %+v, %v; want both off", info, err)
	}
	if raw, _ := answersState(t, e, ra.Account); strings.Contains(raw, "answers") || strings.Contains(raw, "invites") {
		t.Errorf("state.json after answers off: %s", raw)
	}
	if info, err = h.SetAnswers(t.Context(), userA, true); err != nil || !info.Answers || info.Invites {
		t.Errorf("answers on again = %+v, %v; want invites still off", info, err)
	}
}

// The guests an email did not reach are forgotten with the invites switch,
// whichever switch turns it off: on again, nobody is shown as not told of a
// change of long ago. On says nothing about them.
func TestInvitesOffForgetsThoseNotTold(t *testing.T) {
	t.Parallel()
	for name, off := range map[string]func(*service.Hub) func(context.Context, string, bool) (service.AccountInfo, error){
		"invites": func(h *service.Hub) func(context.Context, string, bool) (service.AccountInfo, error) {
			return h.SetInvites
		},
		"answers": func(h *service.Hub) func(context.Context, string, bool) (service.AccountInfo, error) {
			return h.SetAnswers
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newHubEnv(t)
			h := e.open(t)
			e.skip(t, h)
			ra := e.mustLogin(t, h, userA)
			// The sealer of the state: DPAPI on Windows, where the Hub chose it.
			sealer, err := service.NewSealer(e.dirs.State, layoutSealer(t, e), e.cfg.Secrets.KeyFile, nil)
			if err != nil {
				t.Fatal(err)
			}
			journal := store.NewInvites(store.AccountDir(e.dirs.State, ra.Account), sealer)
			journal.Now = e.clk.Now
			held := func() store.InviteLog {
				t.Helper()
				log, err := journal.Load()
				if err != nil {
					t.Fatal(err)
				}
				return log
			}
			if _, err := h.SetAnswers(t.Context(), userA, true); err != nil {
				t.Fatal(err)
			}
			if err := journal.Update(t.Context(), func(l *store.InviteLog) error {
				l.NotTold = []store.NotTold{{CalendarID: "c", UID: "u", Email: "bob@example.org", Since: e.clk.Now()}}
				l.Sent = []store.SentCount{{At: e.clk.Now(), Recipients: 1}}
				l.Runs = []store.InviteRun{{ID: "given up", Started: e.clk.Now(), GivenUp: e.clk.Now()}, {ID: "in progress", Started: e.clk.Now()}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.SetInvites(t.Context(), userA, true); err != nil {
				t.Fatal(err)
			}
			if log := held(); len(log.NotTold) != 1 || len(log.Runs) != 2 {
				t.Fatalf("the journal holds %+v once the switch is on, want all of it", log)
			}
			if _, err := off(h)(t.Context(), userA, false); err != nil {
				t.Fatal(err)
			}
			if log := held(); len(log.NotTold) != 0 || len(log.Sent) != 1 || len(log.Runs) != 1 || log.Runs[0].ID != "in progress" {
				t.Errorf("the journal holds %+v, want nobody not told, no save given up, the one in progress and the rate kept", log)
			}
		})
	}
}

// Answers turned off while Proton is asked about mail: invites is refused, and
// not left in state.json to come back with answers.
func TestSetInvitesAnswersTurnedOffMeanwhile(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	tr := &transport{}
	e.http = &http.Client{Transport: tr}
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	if _, err := h.SetAnswers(t.Context(), userA, true); err != nil {
		t.Fatal(err)
	}
	tr.set(func(r *http.Request, send func() (*http.Response, error)) (*http.Response, error) {
		if r.URL.Path == "/mail/v4/settings" {
			if _, err := h.SetAnswers(r.Context(), userA, false); err != nil {
				t.Errorf("SetAnswers(off) meanwhile = %v", err)
			}
		}
		return send()
	})
	if info, err := h.SetInvites(t.Context(), userA, true); exitcode.From(err) != exitcode.Usage {
		t.Errorf("SetInvites(on) = %+v, %v; want exit 2", info, err)
	}
	if raw, _ := answersState(t, e, ra.Account); strings.Contains(raw, "invites") {
		t.Errorf("state.json: %s", raw)
	}
}

// An account whose state.json holds invites without answers does not show it
// as on, and turning answers on does not start inviting.
func TestAccountInvitesNeedsAnswers(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	if err := store.UpdateState(store.AccountDir(e.dirs.State, ra.Account), func(s *store.State) error { s.Invites = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || got.Invites {
		t.Errorf("account %+v, want Invites off without answers", got)
	}
	if info, err := h.SetAnswers(t.Context(), userA, true); err != nil || !info.Answers || info.Invites {
		t.Errorf("answers on = %+v, %v; want invites still off", info, err)
	}
}

// Turning the aliases switch on needs Proton to allow mail, as the answers'
// does: without it, a MustAct that says what stays off, and state.json is
// not touched.
func TestSetAliasesNeedsMail(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	before, _ := answersState(t, e, ra.Account)
	e.f.DenyMail(true)
	_, err := h.SetAliases(t.Context(), userA, true)
	if exitcode.From(err) != exitcode.MustAct {
		t.Fatalf("SetAliases(on) without mail = %v, want exit 10", err)
	}
	if got := err.Error(); !strings.Contains(got, "Proton does not let pcb read email for this account") {
		t.Errorf("message = %q", got)
	}
	if got := exitcode.HintOf(err); got != "invitations sent to your aliases stay off" {
		t.Errorf("hint = %q", got)
	}
	if after, st := answersState(t, e, ra.Account); after != before || st.Aliases {
		t.Errorf("state.json after the refusal: %s, was %s", after, before)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || got.Aliases {
		t.Errorf("account after the refusal: %+v, want Aliases off", got)
	}
	// A Proton that does not say is Blocked, and writes nothing either.
	e.f.DenyMail(false)
	for range 3 {
		e.f.FailNext(http.MethodGet, "/mail/v4/settings", http.StatusServiceUnavailable, 0, 0)
	}
	if _, err := h.SetAliases(t.Context(), userA, true); exitcode.From(err) != exitcode.Blocked {
		t.Fatalf("SetAliases(on) on a 503 = %v, want exit 20", err)
	}
	if after, _ := answersState(t, e, ra.Account); after != before {
		t.Errorf("state.json after the error: %s, was %s", after, before)
	}
}

// The aliases switch is written on its own: the answers' stays off, and off
// needs no mail.
func TestSetAliasesOnAndOff(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	if got := find(h.Accounts(), ra.Account); got == nil || got.Aliases {
		t.Fatalf("a new account: %+v, want Aliases off", got)
	}
	info, err := h.SetAliases(t.Context(), userA, true)
	if err != nil || !info.Aliases || info.Answers || info.ID != ra.Account {
		t.Fatalf("SetAliases(on) = %+v, %v", info, err)
	}
	if _, st := answersState(t, e, ra.Account); !st.Aliases || st.Answers {
		t.Errorf("state.json after on: %+v, want aliases only", st)
	}
	if got := find(h.Accounts(), ra.Account); got == nil || !got.Aliases {
		t.Errorf("Accounts after on: %+v", got)
	}
	e.f.DenyMail(true)
	if info, err = h.SetAliases(t.Context(), userA, false); err != nil || info.Aliases {
		t.Fatalf("SetAliases(off) = %+v, %v", info, err)
	}
	if raw, st := answersState(t, e, ra.Account); st.Aliases || strings.Contains(raw, "aliases") {
		t.Errorf("state.json after off: %s", raw)
	}
	if _, err := h.SetAliases(t.Context(), "nobody@x", false); exitcode.From(err) != exitcode.Usage {
		t.Errorf("SetAliases of an unknown account = %v, want exit 2", err)
	}
}

// A signed-out account cannot turn the answers, the aliases or the invites
// switch on; the refusal writes nothing. The first two have no session to ask
// Proton with, and say to log in; invites says to turn answering on first, as
// the sign-out reset it to off. Off is allowed.
func TestSetSwitchSignedOutRefused(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set  func(*service.Hub, context.Context, string, bool) (service.AccountInfo, error)
		code exitcode.Code
		hint string
	}{
		"answers": {(*service.Hub).SetAnswers, exitcode.MustAct, "run pcb login"},
		"aliases": {(*service.Hub).SetAliases, exitcode.MustAct, "run pcb login"},
		"invites": {(*service.Hub).SetInvites, exitcode.Usage, "turn answering on first: pcb account answers on"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newHubEnv(t)
			h := e.open(t)
			e.skip(t, h)
			ra := e.mustLogin(t, h, userA)
			if _, err := h.SignOut(t.Context(), ra.Account, service.LogoutRequest{}); err != nil {
				t.Fatal(err)
			}
			_, err := tc.set(h, t.Context(), userA, true)
			if exitcode.From(err) != tc.code || exitcode.HintOf(err) != tc.hint {
				t.Fatalf("on, signed out = %v (hint %q), want exit %d, %s", err, exitcode.HintOf(err), tc.code, tc.hint)
			}
			if raw, st := answersState(t, e, ra.Account); strings.Contains(raw, name) || st.Answers || st.Aliases || st.Invites {
				t.Errorf("state.json after the refusal: %s", raw)
			}
			// Off is still allowed signed out.
			if info, err := tc.set(h, t.Context(), userA, false); err != nil || info.Answers || info.Aliases || info.Invites {
				t.Errorf("off, signed out = %+v, %v", info, err)
			}
		})
	}
}

// A directory holding aliases.sealed or invites.sealed holds data too: not
// an abandoned add, however old.
func TestAbandonedStateKeepsSealedLogs(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	_ = e.open(t).Close()
	old, aliases, invites := "0000000a", "0000000d", "0000000e"
	holds := map[string]string{aliases: "aliases.sealed", invites: "invites.sealed"}
	for _, id := range []string{old, aliases, invites} {
		dir := store.AccountDir(e.dirs.State, id)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if name := holds[id]; name != "" {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		at := e.clk.Now().Add(-7 * time.Minute)
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
	}
	h := e.open(t)
	var listed []string
	for _, a := range h.Accounts() {
		listed = append(listed, a.ID)
	}
	slices.Sort(listed)
	want := []string{aliases, invites}
	if !slices.Equal(listed, want) {
		t.Errorf("Accounts = %v, want %v listed", listed, want)
	}
	if got := e.accountDirs(t); !slices.Equal(got, want) {
		t.Errorf("accounts/ = %v, want only %v, which hold data (and %s gone)", got, want, old)
	}
}

func TestTrustLookupAndFetchThroughTheHub(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	key, err := crypto.GenerateKey("Bob", "bob@example.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	fp := key.GetFingerprint()
	e.f.SetPKSKey("bob@example.org", pub)

	// The lookup shows the fingerprint and pins nothing.
	kv, err := h.TrustLookup(context.Background(), ra.Account, " Bob@Example.ORG ")
	if err != nil {
		t.Fatal(err)
	}
	if kv.Email != "bob@example.org" || kv.Fingerprint != fp {
		t.Errorf("TrustLookup = %+v, want bob@example.org / %q", kv, fp)
	}
	if list, err := h.TrustList(context.Background(), ra.Account); err != nil || len(list) != 0 {
		t.Fatalf("TrustList after lookup = %+v, %v; want empty", list, err)
	}

	// The fetch pins only on the confirmed fingerprint.
	if _, err := h.TrustFetch(context.Background(), ra.Account, "bob@example.org", "0000"); err == nil {
		t.Error("TrustFetch with a wrong fingerprint must refuse")
	}
	if list, _ := h.TrustList(context.Background(), ra.Account); len(list) != 0 {
		t.Errorf("a mismatch pinned %d members, want none", len(list))
	}
	view, err := h.TrustFetch(context.Background(), ra.Account, "bob@example.org", fp)
	if err != nil {
		t.Fatal(err)
	}
	if view.Email != "bob@example.org" || view.Fingerprint != fp {
		t.Errorf("TrustFetch = %+v, want the member and %q", view, fp)
	}
	if list, err := h.TrustList(context.Background(), ra.Account); err != nil || len(list) != 1 || list[0].Email != "bob@example.org" || list[0].Fingerprint != fp {
		t.Errorf("TrustList after fetch = %+v, %v; want the one member", list, err)
	}

	// No key set for the address: the fake answers 404, a usage refusal.
	if _, err := h.TrustLookup(context.Background(), ra.Account, "nobody@example.org"); exitcode.From(err) != exitcode.Usage {
		t.Errorf("TrustLookup without a key = %v; want exit 2", err)
	}
	// An unknown account is refused before any fetch.
	if _, err := h.TrustLookup(context.Background(), "zzzzzzzz", "bob@example.org"); exitcode.From(err) != exitcode.Usage {
		t.Errorf("TrustLookup of an unknown account = %v; want exit 2", err)
	}
}

func TestTrustFetchNotifiesOutsideTheAccountGate(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	key, err := crypto.GenerateKey("Bob", "bob@example.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	e.f.SetPKSKey("bob@example.org", pub)
	removed := make(chan error, 1)
	var firing atomic.Bool // the Remove below notifies again: fire once
	h.OnChange(func() {
		if firing.CompareAndSwap(false, true) {
			_, err := h.Remove(context.Background(), ra.Account, service.LogoutRequest{})
			removed <- err
		}
	})
	added := make(chan error, 1)
	go func() {
		_, err := h.TrustFetch(context.Background(), ra.Account, "bob@example.org", key.GetFingerprint())
		added <- err
	}()
	select {
	case err := <-added:
		if err != nil {
			t.Fatalf("TrustFetch: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("TrustFetch deadlocked with a callback that calls the Hub back: the notify ran under the account's gate")
	}
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("the callback's Remove: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the callback's Remove never ran")
	}
}

func TestTrustLookupDoesNotNotify(t *testing.T) {
	t.Parallel()
	e := newHubEnv(t)
	h := e.open(t)
	e.skip(t, h)
	ra := e.mustLogin(t, h, userA)
	key, err := crypto.GenerateKey("Bob", "bob@example.org", "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := key.GetArmoredPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	e.f.SetPKSKey("bob@example.org", pub)
	var fired atomic.Bool
	h.OnChange(func() { fired.Store(true) })
	if _, err := h.TrustLookup(context.Background(), ra.Account, "bob@example.org"); err != nil {
		t.Fatal(err)
	}
	if fired.Load() {
		t.Error("TrustLookup notified OnChange; a lookup pins nothing and changes nothing")
	}
}
