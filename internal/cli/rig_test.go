package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/cli"
	"github.com/Barben360/proton-calendar-bridge/internal/config"
	"github.com/Barben360/proton-calendar-bridge/internal/ctl"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/otp"
	"github.com/Barben360/proton-calendar-bridge/internal/paths"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/update"
)

// fakeTerm answers prompts from queues and records them.
type fakeTerm struct {
	interactive    bool
	lines, secrets []string
	linePrompts    []string
	secretPrompts  []string
	// block makes every read wait for ctx to end, like a person not answering.
	block bool
	// onBlock runs when a read starts waiting (the test cancels there).
	onBlock func()
	// onLine runs when a ReadLine is answered, before it returns.
	onLine func()
}

func (f *fakeTerm) Interactive() bool { return f.interactive }

func (f *fakeTerm) ReadLine(ctx context.Context, prompt string) (string, error) {
	f.linePrompts = append(f.linePrompts, prompt)
	if f.block {
		if f.onBlock != nil {
			f.onBlock()
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	if len(f.lines) == 0 {
		return "", io.EOF
	}
	l := f.lines[0]
	f.lines = f.lines[1:]
	if f.onLine != nil {
		f.onLine()
	}
	return l, nil
}

func (f *fakeTerm) ReadSecret(ctx context.Context, prompt string) (string, error) {
	f.secretPrompts = append(f.secretPrompts, prompt)
	if f.block {
		if f.onBlock != nil {
			f.onBlock()
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	if len(f.secrets) == 0 {
		return "", io.EOF
	}
	s := f.secrets[0]
	f.secrets = f.secrets[1:]
	return s, nil
}

// stubAPI is a service.API that records what the CLI asks of it.
type stubAPI struct {
	login     func(service.LoginRequest) (service.LoginResult, error)
	logins    []service.LoginRequest
	totps     []string
	submit    func(string) (service.LoginResult, error)
	mailboxes []string
	// submitMailbox answers SubmitMailboxPassword (nil: ready).
	submitMailbox func(string) (service.LoginResult, error)
	closed        int
	closeErr      error
	statusPhase   string
}

func (s *stubAPI) Login(_ context.Context, r service.LoginRequest) (service.LoginResult, error) {
	s.logins = append(s.logins, r)
	return s.login(r)
}

func (s *stubAPI) SubmitTOTP(_ context.Context, c string) (service.LoginResult, error) {
	s.totps = append(s.totps, c)
	return s.submit(c)
}

func (s *stubAPI) SubmitMailboxPassword(_ context.Context, p string) (service.LoginResult, error) {
	s.mailboxes = append(s.mailboxes, p)
	if s.submitMailbox == nil {
		return ready()
	}
	return s.submitMailbox(p)
}

func (s *stubAPI) Logout(context.Context, service.LogoutRequest) (service.LogoutResult, error) {
	return service.LogoutResult{}, nil
}

func (s *stubAPI) Status(context.Context) (service.Status, error) {
	return service.Status{Phase: s.statusPhase}, nil
}

func (*stubAPI) Sync(context.Context, service.SyncRequest) (service.SyncResult, error) {
	return service.SyncResult{}, nil
}

func (*stubAPI) WatchSync(context.Context, service.SyncRequest, time.Duration, func(service.WatchPass)) error {
	return nil
}

func (*stubAPI) Serve(context.Context, service.ServeOptions) error { return nil }

func (*stubAPI) Health(context.Context) (service.Health, error) { return service.Health{}, nil }

func (*stubAPI) Addresses(context.Context) ([]string, error) { return nil, nil }

func (*stubAPI) Events(context.Context, service.EventsRequest) ([]service.Event, error) {
	return nil, nil
}

func (*stubAPI) Collections(context.Context) ([]service.Collection, error) { return nil, nil }

func (*stubAPI) Objects(context.Context, string) ([]service.ObjectInfo, string, error) {
	return nil, "", nil
}

func (*stubAPI) ObjectsByUID(context.Context, string, []string) ([]service.Object, error) {
	return nil, nil
}

func (*stubAPI) ObjectsByName(context.Context, string, []string) ([]service.Object, error) {
	return nil, nil
}

func (*stubAPI) Changes(context.Context, string, string) (service.ChangeSet, error) {
	return service.ChangeSet{}, nil
}

func (*stubAPI) AddClient(context.Context, string) (service.ClientSecret, error) {
	return service.ClientSecret{}, nil
}
func (*stubAPI) Clients(context.Context) ([]service.Client, error) { return nil, nil }
func (*stubAPI) RemoveClient(context.Context, string) (service.Client, error) {
	return service.Client{}, nil
}
func (*stubAPI) CheckClient(context.Context, string, string) (bool, time.Duration) { return false, 0 }
func (*stubAPI) ShowClient(context.Context, string) (service.ClientCredentials, error) {
	return service.ClientCredentials{}, nil
}
func (*stubAPI) RotateClient(context.Context, string) (service.ClientSecret, error) {
	return service.ClientSecret{}, nil
}

func (*stubAPI) PutObject(context.Context, string, string, []byte, service.Precondition) (service.PutResult, error) {
	return service.PutResult{}, nil
}
func (*stubAPI) DeleteObject(context.Context, string, string, service.Precondition) error { return nil }

func (s *stubAPI) Calendars(context.Context) ([]service.Calendar, error) { return nil, nil }
func (s *stubAPI) Close() error                                          { s.closed++; return s.closeErr }

func ready() (service.LoginResult, error) {
	return service.LoginResult{State: service.StateReady, Username: "u", AccountID: "id"}, nil
}

// t0 is the fixed clock of every rig: the service and the fake's TOTP agree
// on it, mid-period, so codes are deterministic and nothing ever waits.
var t0 = time.Date(2026, 11, 11, 10, 0, 7, 0, time.UTC)

// rig runs the CLI against a fake Proton, an isolated directory tree and an
// environment map.
type rig struct {
	t    *testing.T
	f    *protontest.Fake
	dirs paths.Dirs
	env  map[string]string
	term *fakeTerm
	// svc, when set, is a stub service: the one account of a stubHub the
	// commands and pcb serve open instead of the real accounts.
	svc service.API
	// hub, when set, is the stub Hub they open (over its own stubs).
	hub *stubHub
	// open, when set, replaces how the commands open their accounts
	// (noInProcess); production makes them open them as pcb does (the
	// real clock, config.toml read by the default IO.OpenHub).
	open       func() (cli.Hub, error)
	production bool
	// dial, when set, replaces ctl.Dial (IO.DialDaemon).
	dial func(ctx context.Context, path string) (*ctl.Client, error)
	// ctrlC cancels the command like Ctrl-C when it first waits on the terminal.
	ctrlC bool
	// cancelled is when ctrlC fired during the last run; zero if it did not.
	cancelled time.Time
	// hostRoot, when set, is the root of the host's files (systemd,
	// container markers) instead of a root that does not exist.
	hostRoot string
	// keyring, when set, is the desktop keyring the accounts and pcb
	// doctor use (nil: none is reached, as TestMain unsets the session bus).
	keyring *memKeyring
	// upd, when set, is the update checker (IO.Update); exe, when set, the
	// running binary's path (IO.Exe).
	upd *update.Checker
	exe string
	// asRoot makes the host's effective UID 0; userName, when set, names
	// the host's users.
	asRoot   bool
	userName func(uid int) (string, error)
	// reportDSN is where crash reports go (IO.ReportDSN; "": none);
	// stderrTerm makes stderr a terminal (IO.StderrTerminal).
	reportDSN  string
	stderrTerm bool
	out        bytes.Buffer
	errb       bytes.Buffer
	// offset is how far the rig's clock (now) runs ahead of t0.
	offset atomic.Int64
	// slept records the command's own waits (IO.Sleep), which move the
	// rig's clock on instead of waiting; sleepErr, when set, ends each one
	// with it (Ctrl-C during the wait).
	slept    []time.Duration
	sleepErr error
}

// now is the rig's clock: t0 until advance moves it. The fake and every
// service the rig opens read it.
func (r *rig) now() time.Time { return t0.Add(time.Duration(r.offset.Load())) }

// advance moves the rig's clock on by d (the login guard allows one
// login a minute).
func (r *rig) advance(d time.Duration) { r.offset.Add(int64(d)) }

// stubRig is a rig on a stub service, without a Proton: nothing can reach one.
func stubRig(t *testing.T, s *stubAPI) *rig {
	t.Helper()
	r := newRig(t, nil)
	r.svc = s
	return r
}

// newRig is a rig on a fake Proton built with o; with nil o, a rig without
// Proton whose service the caller injects.
func newRig(t *testing.T, o *protontest.Options) *rig {
	t.Helper()
	var f *protontest.Fake
	r := &rig{t: t, term: &fakeTerm{}}
	user, password, baseURL := "user", "pw", "http://127.0.0.1:1"
	if o != nil {
		o.Now = r.now
		f = protontest.New(t, *o)
		user, password, baseURL = f.Username, f.Password, f.URL
	}
	// Not t.TempDir: the control socket's path must fit the 108 bytes of
	// sun_path.
	root, err := os.MkdirTemp("", "pcb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dirs := paths.Dirs{Config: filepath.Join(root, "cfg", "pcb"), State: filepath.Join(root, "state", "pcb")}
	if err := os.MkdirAll(dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	toml := "[proton]\nbase_url = \"" + baseURL + "\"\n"
	if err := os.WriteFile(config.Path(dirs), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	r.f, r.dirs, r.env = f, dirs, map[string]string{
		"XDG_CONFIG_HOME": filepath.Dir(dirs.Config),
		"XDG_STATE_HOME":  filepath.Dir(dirs.State),
		"APPDATA":         filepath.Dir(dirs.Config), // Windows' base of the same directories
		"LOCALAPPDATA":    filepath.Dir(dirs.State),
		"PCB_USERNAME":    user,
		"PCB_PASSWORD":    password,
	}
	return r
}

// openHub is IO.OpenHub for the rig: the stub Hub (hub, else one over
// svc), else the real accounts of the rig's directories on the rig's
// clock, whose services sleep for nothing (a command) or until the next
// pass (serve: no busy loop). nil (the default) with production.
func (r *rig) openHub(serve bool) func(context.Context, func(string) string) (cli.Hub, error) {
	h, svc, open := r.hub, r.svc, r.open
	switch {
	case open != nil:
		return func(context.Context, func(string) string) (cli.Hub, error) { return open() }
	case h != nil:
		return func(context.Context, func(string) string) (cli.Hub, error) { return h, nil }
	case svc != nil:
		return func(context.Context, func(string) string) (cli.Hub, error) { return newStubHub(svc), nil }
	case r.production:
		return nil
	}
	sleep := func(context.Context, time.Duration) error { return nil }
	if serve {
		sleep = func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }
	}
	return func(ctx context.Context, _ func(string) string) (cli.Hub, error) {
		cfg, err := config.Load(config.Path(r.dirs), r.dirs)
		if err != nil {
			return nil, err
		}
		h, err := service.OpenHub(service.HubOptions{Options: service.Options{Dirs: r.dirs, Config: cfg, Now: r.now, Sleep: sleep,
			Logger: cli.LoggerFrom(ctx)}, Keyring: r.keyringOrNil()})
		if err != nil {
			return nil, err
		}
		return h, nil
	}
}

// realHub opens the real accounts of the rig's directories, as a daemon
// holds them (their services sleep until the next pass), closed with the
// test.
func realHub(t *testing.T, r *rig) *service.Hub {
	t.Helper()
	cfg, err := config.Load(config.Path(r.dirs), r.dirs)
	if err != nil {
		t.Fatal(err)
	}
	h, err := service.OpenHub(service.HubOptions{Options: service.Options{Dirs: r.dirs, Config: cfg, Now: r.now,
		Sleep: func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// keyringOrNil is the rig's keyring as the Hub's option: a nil interface
// (not a typed nil) without one.
func (r *rig) keyringOrNil() service.Keyring {
	if r.keyring == nil {
		return nil
	}
	return r.keyring
}

func (r *rig) run(args ...string) exitcode.Code {
	r.t.Helper()
	r.out.Reset()
	r.errb.Reset()
	r.cancelled = time.Time{}
	io := cli.IO{Stdout: &r.out, Stderr: &r.errb, Term: r.term, Env: func(k string) string { return r.env[k] }}
	io.OpenHub = r.openHub(false)
	io.DialDaemon = r.dial
	io.Now = r.now
	io.Sleep = func(_ context.Context, d time.Duration) error {
		r.slept = append(r.slept, d)
		if r.sleepErr != nil {
			return r.sleepErr
		}
		r.advance(d)
		return nil
	}
	if r.keyring != nil {
		io.Keyring = r.keyring
	}
	io.Host = noSystemHost()
	if r.hostRoot != "" {
		io.Host.Root = r.hostRoot
		io.Host.Env = func(k string) string { return r.env[k] }
	}
	if r.asRoot {
		io.Host.Euid = func() int { return 0 }
	}
	if r.userName != nil {
		io.Host.UserName = r.userName
	}
	io.Update = r.upd
	io.ReportDSN = r.reportDSN
	if r.stderrTerm {
		io.StderrTerminal = func() bool { return true }
	}
	if r.exe != "" {
		io.Exe = func() (string, error) { return r.exe, nil }
	}
	ctx, cancel := context.WithTimeout(r.t.Context(), 60*time.Second)
	defer cancel()
	if r.ctrlC {
		r.term.onBlock = func() {
			r.cancelled = time.Now()
			cancel()
		}
	}
	return cli.Main(ctx, args, io)
}

// totpCode is a current code for the fake's account.
func (r *rig) totpCode() string {
	r.t.Helper()
	o, err := otp.Parse(r.f.TOTPURI)
	if err != nil {
		r.t.Fatal(err)
	}
	return o.Code(t0)
}

type envelope struct {
	Command string          `json:"command"`
	OK      bool            `json:"ok"`
	Data    json.RawMessage `json:"data"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Hint    string `json:"hint"`
	} `json:"error"`
}

// envelope decodes the one envelope the last run printed on stdout.
func (r *rig) envelope() envelope {
	r.t.Helper()
	var e envelope
	dec := json.NewDecoder(bytes.NewReader(r.out.Bytes()))
	if err := dec.Decode(&e); err != nil {
		r.t.Fatalf("stdout is not an envelope: %v\n%q", err, r.out.String())
	}
	if dec.More() {
		r.t.Fatalf("more than one JSON value on stdout: %q", r.out.String())
	}
	return e
}

func (r *rig) want(code exitcode.Code, args ...string) {
	r.t.Helper()
	if got := r.run(args...); got != code {
		r.t.Fatalf("pcb %s: exit %d, want %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), got, code, r.out.String(), r.errb.String())
	}
}
