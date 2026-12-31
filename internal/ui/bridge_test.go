package ui_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/config"
	"github.com/Barben360/proton-calendar-bridge/internal/daemon"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/filelock"
	"github.com/Barben360/proton-calendar-bridge/internal/paths"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/report"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/tlsutil"
	"github.com/Barben360/proton-calendar-bridge/internal/ui"
)

// lab is a fake Proton and the PCB_* directories of a state that talks to it.
type lab struct {
	f    *protontest.Fake
	dirs paths.Dirs
	env  func(string) string
}

func newLab(t *testing.T) *lab {
	t.Helper()
	return newLabWith(t, protontest.Options{})
}

// newLabWith is newLab over a fake Proton with these options.
func newLabWith(t *testing.T, o protontest.Options) *lab {
	t.Helper()
	f := protontest.New(t, o)
	root, err := os.MkdirTemp("", "pcbu") // short: the control socket's path must fit sun_path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dirs := paths.Dirs{Config: filepath.Join(root, "cfg"), State: filepath.Join(root, "state")}
	l := &lab{f: f, dirs: dirs, env: func(k string) string {
		switch k {
		case "PCB_CONFIG_DIR":
			return dirs.Config
		case "PCB_STATE_DIR":
			return dirs.State
		}
		return ""
	}}
	l.writeConfig(t, freeAddr(t))
	return l
}

// freeAddr is a loopback address with a port that was free a moment ago:
// config.toml refuses port 0, so the labs name a real one.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func (l *lab) writeConfig(t *testing.T, listen string) {
	t.Helper()
	if err := os.MkdirAll(l.dirs.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[proton]\nbase_url = %q\n[caldav]\nlisten = %q\n", l.f.URL, listen)
	if err := os.WriteFile(config.Path(l.dirs), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (l *lab) bridge(t *testing.T, show func(string)) *ui.Bridge {
	t.Helper()
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, ShowUI: show})
	t.Cleanup(func() { _ = b.Stop() })
	return b
}

func (l *lab) start(t *testing.T) *ui.Bridge {
	t.Helper()
	b := l.bridge(t, nil)
	if err := b.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return b
}

func (l *lab) login(t *testing.T, b *ui.Bridge) string {
	t.Helper()
	res, err := b.Hub().Login(t.Context(), service.LoginRequest{Username: l.f.Username, Password: l.f.Password})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	return res.Account
}

func TestBridgeServesCalDAV(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	info := b.Info()
	_, port, _ := net.SplitHostPort(info.Addr)
	if got := info.AccountURL(id); !strings.HasSuffix(got, ":"+port+service.AccountPath(id)) {
		t.Fatalf("account URL = %q, want it to name the bound port %s", got, port)
	}
	url := "http://" + info.Addr + service.AccountPath(id)
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
	if got, want := resp.Header.Get("WWW-Authenticate"), `realm="pcb `+id+`"`; !strings.Contains(got, want) {
		t.Errorf("WWW-Authenticate = %q, want it to hold %s", got, want)
	}
}

// A session end (the window's logoff or shutdown message closes
// BridgeOptions.SessionEnd) cuts the drain to 2 s: a request still being
// read (its headers half sent) holds the listener's Shutdown, which would
// otherwise wait the full 5 s.
func TestSessionEndCutsTheBridgesDrain(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	ended := make(chan struct{})
	const half = "PROPFIND / HTTP/1.1\r\nHost: x\r\n" // no blank line: the headers go on
	reading := make(chan struct{}, 1)
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, SessionEnd: ended, Listen: func(network, addr string) (net.Listener, error) {
		ln, err := net.Listen(network, addr)
		return &readWatch{Listener: ln, reading: reading, want: len(half)}, err
	}})
	t.Cleanup(func() { _ = b.Stop() })
	if err := b.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	conn, err := net.Dial("tcp", b.Info().Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, half); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reading: // the server has read the half-sent headers and waits for the rest: it holds the Shutdown
	case <-time.After(30 * time.Second): // a hang guard, not a deadline
		t.Fatal("the server never read the half-sent headers")
	}
	close(ended)
	start := time.Now()
	if err := b.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if d := time.Since(start); d < 1800*time.Millisecond || d >= 4500*time.Millisecond {
		t.Errorf("Stop took %s, want the 2 s session-end drain", d)
	}
}

func TestQuitDrainsAndReleases(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	// The first sync pass of the new account stalls on Proton.
	hold := l.f.HoldNext("GET", "/calendar/v1")
	t.Cleanup(hold.Release)
	l.login(t, b)
	select {
	case <-hold.Reached():
	case <-time.After(time.Minute): // only a guard against a hang
		t.Fatal("the sync pass never reached Proton")
	}
	start := time.Now()
	if err := b.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Errorf("Stop took %s, want within the 5 s drain plus a margin", d)
	}
	if _, err := os.Stat(l.dirs.Socket()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pcb.sock outlives Stop: %v", err)
	}
	unlock, ok, err := filelock.TryLock(filepath.Join(l.dirs.State, "serve.lock"))
	if err != nil || !ok {
		t.Fatalf("serve.lock is still held after Stop: ok=%v err=%v", ok, err)
	}
	unlock()
}

// closeSeen is a listener that records its Close: whether the old one is shut
// is asked of it, not of its port, which another listener of a parallel test
// may be handed once it is free.
type closeSeen struct {
	net.Listener
	closed atomic.Bool
}

func (c *closeSeen) Close() error {
	err := c.Listener.Close()
	c.closed.Store(true)
	return err
}

func TestRestartReadsTheConfig(t *testing.T) {
	l := newLab(t)
	var mu sync.Mutex
	var opened []*closeSeen
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, Listen: func(network, addr string) (net.Listener, error) {
		ln, err := net.Listen(network, addr)
		if err != nil {
			return nil, err
		}
		c := &closeSeen{Listener: ln}
		mu.Lock()
		opened = append(opened, c)
		mu.Unlock()
		return c, nil
	}})
	t.Cleanup(func() { _ = b.Stop() })
	if err := b.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	first := b.Info().Addr
	// A free port the new config names.
	want := freeAddr(t)
	l.writeConfig(t, want)
	if err := b.Restart(t.Context()); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if got := b.Info().Addr; got != want || got == first {
		t.Fatalf("Info().Addr = %s after Restart, want the new config's %s (was %s)", got, want, first)
	}
	conn, err := net.DialTimeout("tcp", want, 2*time.Second)
	if err != nil {
		t.Fatalf("nothing listens on %s after Restart: %v", want, err)
	}
	_ = conn.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(opened) != 2 {
		t.Fatalf("%d listeners opened, want 2 (the first and the restarted one)", len(opened))
	}
	if !opened[0].closed.Load() {
		t.Errorf("Restart returned while the old listener on %s is still open", first)
	}
	if got := opened[1].Addr().String(); got != want {
		t.Errorf("the restarted listener is on %s, want the new config's %s", got, want)
	}
	if opened[1].closed.Load() {
		t.Errorf("the new listener on %s is closed after Restart", want)
	}
}

type shown struct {
	mu   sync.Mutex
	got  []string
	seen chan struct{}
}

func newShown() *shown { return &shown{seen: make(chan struct{}, 8)} }

func (s *shown) show(account string) {
	s.mu.Lock()
	s.got = append(s.got, account)
	s.mu.Unlock()
	s.seen <- struct{}{}
}

func TestSecondInstanceShowsTheFirst(t *testing.T) {
	l := newLab(t)
	rec := newShown()
	buf := new(logBuf)
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, ShowUI: rec.show, Logger: slog.New(slog.NewTextHandler(buf, nil))})
	t.Cleanup(func() { _ = b.Stop() })
	if err := b.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.login(t, b)
	buf.waitFor(t, "sync pass") // the first pass is over: it is not a call of the probe
	calls := func() int {
		return l.f.Calls("GET", "/calendar/v1") + l.f.Calls("POST", "/auth/v4") + l.f.Calls("POST", "/auth/v4/info")
	}
	n := calls()

	err := ui.Probe(t.Context(), l.env, "acc-1")
	if !errors.Is(err, ui.ErrShown) {
		t.Fatalf("Probe = %v, want ErrShown", err)
	}
	if exitcode.From(err) != exitcode.OK {
		t.Errorf("ErrShown exit code = %d, want 0", exitcode.From(err))
	}
	select {
	case <-rec.seen:
	case <-time.After(30 * time.Second): // a hang guard, not a deadline
		t.Fatal("ShowUI was never called")
	}
	rec.mu.Lock()
	got := append([]string(nil), rec.got...)
	rec.mu.Unlock()
	if len(got) != 1 || got[0] != "acc-1" {
		t.Errorf("ShowUI got %v, want [acc-1]", got)
	}
	if after := calls(); after != n {
		t.Errorf("Proton saw %d new calls from the probe, want none", after-n)
	}
}

func TestProbeNoDaemon(t *testing.T) {
	l := newLab(t)
	if err := ui.Probe(t.Context(), l.env, ""); err != nil {
		t.Fatalf("Probe with no daemon = %v, want nil", err)
	}
}

func TestProbeNamesARunningServe(t *testing.T) {
	l := newLab(t)
	cfg, err := config.Load(config.Path(l.dirs), l.dirs)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := service.OpenHub(service.HubOptions{Options: service.Options{Dirs: l.dirs, Config: cfg}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	ready, fin := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(fin)
		_ = daemon.Run(ctx, daemon.Options{Dirs: l.dirs, Config: cfg, Hub: hub, Kind: "serve", WaitForLogin: true,
			Ready: func(daemon.Info) { close(ready) }})
	}()
	t.Cleanup(func() { cancel(); <-fin })
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("the serve daemon never got ready")
	}

	err = ui.Probe(t.Context(), l.env, "acc-1")
	var sr *ui.ServeRunningError
	if !errors.As(err, &sr) {
		t.Fatalf("Probe = %v, want *ServeRunningError", err)
	}
	if sr.PID != os.Getpid() {
		t.Errorf("PID = %d, want %d", sr.PID, os.Getpid())
	}
	if want := fmt.Sprintf("pcb serve (PID %d) already serves this state directory", os.Getpid()); err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
	if exitcode.From(err) != exitcode.Blocked {
		t.Errorf("exit code = %d, want 20", exitcode.From(err))
	}
	if got, want := exitcode.HintOf(err), "stop it (pcb service stop when installed as a service) and start pcb-ui again"; got != want {
		t.Errorf("hint = %q, want %q", got, want)
	}
}

func TestStartBlockedByAServeLeaksNothing(t *testing.T) {
	l := newLab(t)
	cfg, _ := config.Load(config.Path(l.dirs), l.dirs)
	hub, err := service.OpenHub(service.HubOptions{Options: service.Options{Dirs: l.dirs, Config: cfg}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	ready, fin := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(fin)
		_ = daemon.Run(ctx, daemon.Options{Dirs: l.dirs, Config: cfg, Hub: hub, Kind: "serve", WaitForLogin: true,
			Ready: func(daemon.Info) { close(ready) }})
	}()
	t.Cleanup(func() { cancel(); <-fin })
	<-ready

	b := l.bridge(t, nil)
	err = b.Start(t.Context())
	if err == nil {
		t.Fatal("Start succeeded against a daemon holding serve.lock")
	}
	if exitcode.From(err) != exitcode.Blocked {
		t.Errorf("Start error exit = %d (%v), want 20", exitcode.From(err), err)
	}
	if err := b.Stop(); err != nil {
		t.Errorf("Stop after a failed Start = %v, want nil", err)
	}
	// Nothing leaked: the Hub of the failed Start is closed, so a second
	// Start after the serve ends works.
	cancel()
	<-fin
	if err := b.Start(t.Context()); err != nil {
		t.Fatalf("Start after the serve stopped: %v", err)
	}
}

func TestChangesFireOnLogin(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	select { // drain what Start itself poked
	case <-b.Changes():
	default:
	}
	l.login(t, b)
	select {
	case <-b.Changes():
	case <-time.After(5 * time.Second):
		t.Fatal("Changes did not fire on a login")
	}
}

// logBuf is a log sink safe for the daemon's goroutines.
type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuf) waitFor(t *testing.T, sub string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(l.String(), sub) {
		if time.Now().After(deadline) {
			t.Fatalf("the log never held %q:\n%s", sub, l.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return l.String()
}

func TestBridgeLogsPassesLikeServe(t *testing.T) {
	l := newLab(t)
	buf := new(logBuf)
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, Logger: slog.New(slog.NewTextHandler(buf, nil))})
	t.Cleanup(func() { _ = b.Stop() })
	if err := b.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	id := l.login(t, b)
	out := buf.waitFor(t, "sync pass")
	if !strings.Contains(out, "account="+id) {
		t.Errorf("the pass record does not name the account %s:\n%s", id, out)
	}
}

func TestBridgeLogsTheCertificateWarning(t *testing.T) {
	l := newLab(t)
	tlsDir := filepath.Join(l.dirs.State, "tls")
	if _, err := tlsutil.SelfSigned(tlsutil.Options{Dir: tlsDir, BindIP: net.IPv4(127, 0, 0, 1),
		Now: func() time.Time { return time.Now().Add(-1000 * 24 * time.Hour) }}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("[proton]\nbase_url = %q\n[caldav]\nlisten = %q\ntls_cert = %q\ntls_key = %q\n",
		l.f.URL, freeAddr(t), filepath.Join(tlsDir, "cert.pem"), filepath.Join(tlsDir, "key.pem"))
	if err := os.WriteFile(config.Path(l.dirs), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	buf := new(logBuf)
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, Logger: slog.New(slog.NewTextHandler(buf, nil))})
	t.Cleanup(func() { _ = b.Stop() })
	if err := b.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	out := buf.waitFor(t, "expired on")
	if !strings.Contains(out, "level=WARN") {
		t.Errorf("the certificate warning is not at warn level:\n%s", out)
	}
}

// readWatch signals on reading once the server has read want bytes of an
// accepted connection: the bytes the client sent, so the server is past
// them, reading the request, and a Shutdown waits for it.
type readWatch struct {
	net.Listener
	reading chan struct{}
	want    int
}

func (w *readWatch) Accept() (net.Conn, error) {
	c, err := w.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &readWatchConn{Conn: c, reading: w.reading, want: w.want}, nil
}

type readWatchConn struct {
	net.Conn
	reading chan struct{}
	want    int
	read    atomic.Int64 // bytes read so far
}

func (c *readWatchConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.read.Add(int64(n)) >= int64(c.want) {
		select {
		case c.reading <- struct{}{}:
		default:
		}
	}
	return n, err
}

// dyingListener accepts nothing and fails its Accept when kill closes: the
// CalDAV listener of the daemon fails.
type dyingListener struct {
	net.Listener
	kill   chan struct{}
	closed chan struct{}
	once   sync.Once
}

func (d *dyingListener) Accept() (net.Conn, error) {
	select {
	case <-d.kill:
		return nil, errors.New("listener broke")
	case <-d.closed:
		return nil, net.ErrClosed
	}
}

func (d *dyingListener) Close() error {
	d.once.Do(func() { close(d.closed) })
	return d.Listener.Close()
}

func TestBridgeNoticesTheDaemonEnding(t *testing.T) {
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
	if err := b.Err(); err != nil {
		t.Fatalf("Err while running = %v, want nil", err)
	}
	select {
	case <-b.Changes():
	default:
	}
	close(kill)
	select {
	case <-b.Changes():
	case <-time.After(10 * time.Second):
		t.Fatal("Changes did not fire when the daemon ended")
	}
	deadline := time.Now().Add(5 * time.Second)
	for b.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	err := b.Err()
	if err == nil || !strings.Contains(err.Error(), "listener failed") {
		t.Fatalf("Err = %v, want the listener failure", err)
	}
	if err := b.Restart(t.Context()); err != nil {
		t.Fatalf("Restart after the daemon ended: %v", err)
	}
	if err := b.Err(); err != nil {
		t.Errorf("Err after the Restart = %v, want nil", err)
	}
	conn, err := net.DialTimeout("tcp", b.Info().Addr, 2*time.Second)
	if err != nil {
		t.Fatalf("nothing serves after the Restart: %v", err)
	}
	_ = conn.Close()
}

// A Restart that fails (here a config.toml edited with an invalid log
// level, the Settings flow) shows the bridge stopped with its reason and the
// attention tray, and the actions refuse; a Restart with a fixed config
// clears it (review I1, ruling R7: never a dead bridge shown alive).
func TestFailedRestartShowsTheBridgeStopped(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	l.login(t, b)
	good, err := os.ReadFile(config.Path(l.dirs))
	if err != nil {
		t.Fatal(err)
	}
	bad := append(append([]byte{}, good...), "[log]\nlevel = \"loud\"\n"...)
	if err := os.WriteFile(config.Path(l.dirs), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	rerr := b.Restart(t.Context())
	if rerr == nil {
		t.Fatal("Restart with an invalid config.toml succeeded")
	}
	if b.Err() == nil {
		t.Error("Err() = nil after a failed Restart")
	}
	v := b.View(t.Context(), time.Now())
	if want := "bridge stopped: " + rerr.Error(); v.Bridge != want {
		t.Errorf("View.Bridge = %q, want %q", v.Bridge, want)
	}
	if v.Tray != ui.TrayAttention {
		t.Errorf("View.Tray = %q, want attention", v.Tray)
	}
	refused(t, ui.NewActions(b))

	if err := os.WriteFile(config.Path(l.dirs), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Restart(t.Context()); err != nil {
		t.Fatalf("Restart with the fixed config: %v", err)
	}
	if b.Err() != nil {
		t.Errorf("Err() = %v after a good Restart, want nil", b.Err())
	}
	if v := b.View(t.Context(), time.Now()); v.Bridge != "" || len(v.Accounts) != 1 {
		t.Errorf("after a good Restart: Bridge = %q, %d accounts; want none and the one account", v.Bridge, len(v.Accounts))
	}
}

// An agent session (pcb mcp's session daemon, kind mcp, no listener)
// blocks pcb-ui like a pcb serve, and the dialog says so: the probe names
// the session, its PID and kind, with the hint to end it; a Start that
// loses the race to it gets serve.lock's refusal, worded the same way.
func TestBridgeNamesAnAgentSession(t *testing.T) {
	l := newLab(t)
	cfg, err := config.Load(config.Path(l.dirs), l.dirs)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := service.OpenHub(service.HubOptions{Options: service.Options{Dirs: l.dirs, Config: cfg}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	ready, fin := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(fin)
		_ = daemon.Run(ctx, daemon.Options{Dirs: l.dirs, Config: cfg, Hub: hub, Kind: "mcp", NoListener: true, WaitForLogin: true,
			Ready: func(daemon.Info) { close(ready) }})
	}()
	t.Cleanup(func() { cancel(); <-fin })
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("the session daemon never got ready")
	}
	const hint = "end the agent session (pcb mcp), then try again"

	err = ui.Probe(t.Context(), l.env, "")
	var sr *ui.ServeRunningError
	if !errors.As(err, &sr) || sr.PID != os.Getpid() || sr.Kind != "mcp" {
		t.Fatalf("Probe = %#v, want a *ServeRunningError of PID %d, kind mcp", err, os.Getpid())
	}
	if want := fmt.Sprintf("an agent session (pcb mcp, PID %d, kind mcp) already serves this state directory", os.Getpid()); err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
	if exitcode.From(err) != exitcode.Blocked || exitcode.HintOf(err) != hint {
		t.Errorf("exit %d, hint %q; want 20, %q", exitcode.From(err), exitcode.HintOf(err), hint)
	}

	b := ui.NewBridge(ui.BridgeOptions{Env: l.env})
	t.Cleanup(func() { _ = b.Stop() })
	err = b.Start(t.Context())
	if want := fmt.Sprintf("pcb is already serving (pid %d, kind mcp)", os.Getpid()); err == nil || err.Error() != want {
		t.Errorf("Start = %v, want %q", err, want)
	}
	if exitcode.From(err) != exitcode.Blocked || exitcode.HintOf(err) != hint {
		t.Errorf("Start: exit %d, hint %q; want 20, %q", exitcode.From(err), exitcode.HintOf(err), hint)
	}
}

// F11 (live 2026-11-14): a port held by another process made pcb-ui exit
// 20 with only the control socket's start and stop in pcb-ui.log. Its log
// now says what failed, where and why.
func TestBridgeLogsAListenerThatCannotStart(t *testing.T) {
	l := newLab(t)
	var buf syncBuffer
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, Logger: slog.New(slog.NewTextHandler(&buf, nil)),
		Listen: func(string, string) (net.Listener, error) {
			return nil, &net.OpError{Op: "listen", Net: "tcp", Err: errors.New("address already in use")}
		}})
	t.Cleanup(func() { _ = b.Stop() })
	err := b.Start(t.Context())
	if exitcode.From(err) != exitcode.Blocked {
		t.Fatalf("Start = %v, want exit 20", err)
	}
	if got := buf.String(); !strings.Contains(got, `level=ERROR msg="the CalDAV listener cannot start" addr=`) ||
		!strings.Contains(got, `error="address already in use"`) {
		t.Errorf("pcb-ui's log:\n%s\nwant the listener's failure at ERROR with its address and reason", got)
	}
}

// syncBuffer is a bytes.Buffer safe for the daemon's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A report saved while pcb-ui runs in mode always is sent by the bridge's
// daemon: the sender and its wake-up reach daemon.Run.
func TestBridgeSendsAReportSavedWhileRunning(t *testing.T) {
	got := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { got <- struct{}{}; w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	dsn := "http://key@" + strings.TrimPrefix(srv.URL, "http://") + "/1"
	l := newLab(t)
	store := report.Store{StateDir: l.dirs.State, Env: l.env}
	if err := os.MkdirAll(l.dirs.State, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMode(t.Context(), report.Always); err != nil {
		t.Fatal(err)
	}
	report.Install(&report.Process{Store: store, Meta: report.Meta{Binary: "pcb-ui"}, DSN: dsn})
	t.Cleanup(report.Uninstall)
	b := ui.NewBridge(ui.BridgeOptions{Env: l.env, Reports: &report.Sender{DSN: dsn, Store: store}})
	t.Cleanup(func() { _ = b.Stop() })
	if err := b.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	report.RecordError(errors.New("a bug"))
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the report saved while running was not sent")
	}
}

// A pass held on a listing shows in the window's view once it has run for
// ProgressDelay, with the calendar it lists, and asks for a redraw every
// ProgressTick; once it ends, neither.
func TestBridgeViewShowsARunningPass(t *testing.T) {
	l := newLab(t)
	cal := l.f.AddCalendar(l.f.Username, protontest.Calendar{Name: "Work"})
	l.f.AddEvent(cal, protontest.Event{UID: "u", Start: 1, End: 2})
	reached, release := make(chan struct{}, 1), make(chan struct{})
	l.f.OnListPage(func(string, int) {
		select {
		case reached <- struct{}{}:
			<-release
		default:
		}
	})
	b := l.start(t)
	l.login(t, b)
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("the first pass never listed the calendar")
	}
	v := b.View(t.Context(), time.Now().Add(ui.ProgressDelay))
	if len(v.Accounts) != 1 || v.Accounts[0].Progress == nil {
		close(release)
		t.Fatalf("pass held on its listing: view %+v, want the account with its progress", v.Accounts)
	}
	if p := v.Accounts[0].Progress; !strings.Contains(p.Text, "First sync · Work (1/1)") || v.RefreshAfter() != ui.ProgressTick {
		t.Errorf("progress %q, refresh %v; want the first sync of Work (1/1), every %v", p.Text, v.RefreshAfter(), ui.ProgressTick)
	}
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for {
		v = b.View(t.Context(), time.Now())
		if !v.PassRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the pass never ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v.Accounts[0].Progress != nil || v.RefreshAfter() != 0 {
		t.Errorf("after the pass: progress %+v, refresh %v; want none, 0", v.Accounts[0].Progress, v.RefreshAfter())
	}
}

// seedActivity writes entries into the account's sealed answers log, as the
// daemon's own sealer (the key file of the lab's config) seals it.
func (l *lab) seedActivity(t *testing.T, id string, entries ...store.ActivityEntry) {
	t.Helper()
	info, err := store.ReadLayout(l.dirs.State)
	if err != nil {
		t.Fatal(err)
	}
	s, err := service.NewSealer(l.dirs.State, info.Sealer, filepath.Join(l.dirs.Config, "secrets.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	log := store.NewAnswers(store.AccountDir(l.dirs.State, id), s)
	if err := log.Update(t.Context(), func(al *store.AnswerLog) error { al.Activity = append(al.Activity, entries...); return nil }); err != nil {
		t.Fatal(err)
	}
}

// The view of a signed-in account carries its answers activity, newest
// first, in the words the service wrote, and the address replies leave from.
func TestViewCarriesTheAnswersActivity(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	at := time.Date(2026, 12, 9, 9, 12, 0, 0, time.UTC)
	l.seedActivity(t, id,
		store.ActivityEntry{At: at, Kind: store.ActivityReplySent, Title: "Kickoff", Counterparty: "bob@partner.org", Answer: "accepted", Emailed: true},
		store.ActivityEntry{At: at.Add(time.Hour), Kind: store.ActivityReplyNotSent, Title: "Review", Counterparty: "bob@partner.org", Detail: "Proton refused"})
	a := b.View(t.Context(), time.Now()).Accounts[0]
	if len(a.Activity) != 2 || a.Activity[0].Title != "Review" || a.Activity[1].Title != "Kickoff" {
		t.Fatalf("activity = %+v, want Review then Kickoff", a.Activity)
	}
	if got, want := a.Activity[1].Text, `Kickoff: "accepted" sent to bob@partner.org`; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// seedTrusted writes members into the account's sealed trusted list, as the
// daemon's own sealer (the key file of the lab's config) seals it.
func (l *lab) seedTrusted(t *testing.T, id string, members ...store.TrustedMember) {
	t.Helper()
	info, err := store.ReadLayout(l.dirs.State)
	if err != nil {
		t.Fatal(err)
	}
	s, err := service.NewSealer(l.dirs.State, info.Sealer, filepath.Join(l.dirs.Config, "secrets.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := store.NewTrusted(store.AccountDir(l.dirs.State, id), s)
	if err := tr.Update(t.Context(), func(tl *store.TrustedList) error {
		tl.Members = append(tl.Members, members...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The view of an account carries its trusted members, by email, with the
// fingerprint the window shows; a list that cannot be read leaves Trusted
// nil, which the window must not show as an empty list.
func TestViewCarriesTheTrustedMembers(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	at := time.Date(2026, 12, 30, 9, 12, 0, 0, time.UTC)
	a := b.View(t.Context(), time.Now()).Accounts[0]
	if a.Trusted == nil || len(a.Trusted) != 0 {
		t.Fatalf("Trusted = %+v before any member, want a read empty list", a.Trusted)
	}
	l.seedTrusted(t, id,
		store.TrustedMember{Email: "carol@example.org", Key: "armored", Fingerprint: "1234ABCD5678EF90", Added: at},
		store.TrustedMember{Email: "bob@partner.org", Key: "armored", Fingerprint: "9F3A1B2C4D5E6F70", Added: at})
	a = b.View(t.Context(), time.Now()).Accounts[0]
	if len(a.Trusted) != 2 || a.Trusted[0].Email != "bob@partner.org" || a.Trusted[1].Email != "carol@example.org" {
		t.Fatalf("Trusted = %+v, want bob then carol, by email", a.Trusted)
	}
	if got, want := a.Trusted[0].Fingerprint, "9F3A1B2C4D5E6F70"; got != want {
		t.Errorf("fingerprint = %q, want %q", got, want)
	}
	sealed := filepath.Join(store.AccountDir(l.dirs.State, id), "trusted.sealed")
	if err := os.WriteFile(sealed, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if a := b.View(t.Context(), time.Now()).Accounts[0]; a.Trusted != nil {
		t.Errorf("Trusted = %+v with an unreadable list, want nil (not read), not an empty list", a.Trusted)
	}
}

// The activity is read for an account that is not signed in too (its log
// needs no session), and an account with nothing in its log reads as an
// empty activity, not as one that was not read.
func TestViewReadsTheActivityOfASignedOutAccount(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	if a := b.View(t.Context(), time.Now()).Accounts[0]; a.Activity == nil || len(a.Activity) != 0 {
		t.Fatalf("an empty log reads as %#v, want an empty, non-nil activity", a.Activity)
	}
	// Signing out wipes the log: entries seeded after it stand for the ones a
	// signed-out account keeps (an expired session, a locked keyring).
	if _, err := ui.NewActions(b).SignOut(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	l.seedActivity(t, id, store.ActivityEntry{At: time.Date(2026, 12, 9, 9, 12, 0, 0, time.UTC), Kind: store.ActivityReplySent, Title: "Kickoff", Counterparty: "bob@partner.org", Answer: "accepted", Emailed: true})
	a := b.View(t.Context(), time.Now()).Accounts[0]
	if a.SignedIn || len(a.Activity) != 1 {
		t.Fatalf("signed in = %v, activity = %+v; want a signed-out account with its one entry", a.SignedIn, a.Activity)
	}
}

// A log nothing can read shows no activity, and the rest of the view
// stays: the window shows no error for it.
func TestViewWithAnUnreadableAnswersLogShowsNoActivity(t *testing.T) {
	l := newLab(t)
	b := l.start(t)
	id := l.login(t, b)
	sealed := filepath.Join(l.dirs.State, "accounts", id, "answers.sealed")
	if err := os.WriteFile(sealed, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := b.View(t.Context(), time.Now())
	if len(v.Accounts) != 1 || v.Accounts[0].Activity != nil || v.Accounts[0].Address == "" {
		t.Fatalf("view = %+v, want the account with a nil activity (not read), not an empty one", v.Accounts)
	}
}
