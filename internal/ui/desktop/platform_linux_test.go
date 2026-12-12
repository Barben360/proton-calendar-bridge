//go:build linux

package desktop

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/Barben360/proton-calendar-bridge/internal/dbustest"
	"github.com/Barben360/proton-calendar-bridge/internal/ui"
)

type call struct {
	app, icon, summary, body string
	actions                  []string
	timeout                  int32
}

type fakeNotifyServer struct {
	mu    sync.Mutex
	calls []call
	next  uint32
	// caps is what GetCapabilities lists (nil: body and body-markup);
	// capCalls counts the asks.
	caps     []string
	capCalls int
}

func (s *fakeNotifyServer) GetCapabilities() ([]string, *dbus.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capCalls++
	if s.caps == nil {
		return []string{"body", "body-markup", "actions"}, nil
	}
	return s.caps, nil
}

func (s *fakeNotifyServer) Notify(app string, _ uint32, icon, summary, body string, actions []string, _ map[string]dbus.Variant, timeout int32) (uint32, *dbus.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	s.calls = append(s.calls, call{app, icon, summary, body, actions, timeout})
	return 40 + s.next, nil
}

func (s *fakeNotifyServer) got() []call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func startFakeNotifier(t *testing.T, addr string) (*fakeNotifyServer, *dbus.Conn) {
	t.Helper()
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	s := &fakeNotifyServer{}
	if err := conn.Export(s, "/org/freedesktop/Notifications", "org.freedesktop.Notifications"); err != nil {
		t.Fatal(err)
	}
	r, err := conn.RequestName("org.freedesktop.Notifications", dbus.NameFlagDoNotQueue)
	if err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("name: %v %v", r, err)
	}
	return s, conn
}

func emit(t *testing.T, c *dbus.Conn, member string, args ...any) {
	t.Helper()
	if err := c.Emit("/org/freedesktop/Notifications", "org.freedesktop.Notifications."+member, args...); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", what)
}

func TestNotifyClickOpensAccount(t *testing.T) {
	addr := dbustest.Start(t)
	srv, sc := startFakeNotifier(t, addr)
	t.Cleanup(closeNotifier)

	var mu sync.Mutex
	var clicked []string
	click := func(a string) { mu.Lock(); clicked = append(clicked, a); mu.Unlock() }
	got := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(clicked) }

	if err := Notify(addr, ui.Notification{Account: "a1", Title: "alice@example.org", Body: "sign in again — pcb login"}, click); err != nil {
		t.Fatal(err)
	}
	if err := Notify(addr, ui.Notification{Account: "a2", Title: "bob@example.org", Body: "b"}, click); err != nil {
		t.Fatal(err)
	}
	calls := srv.got()
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	c := calls[0]
	if c.app != "pcb" || c.icon != "pcb-ui" || c.summary != "alice@example.org" || c.body != "sign in again — pcb login" ||
		!slices.Equal(c.actions, []string{"default", "Open"}) {
		t.Fatalf("Notify call = %+v", c)
	}
	// ids 41 (a1), 42 (a2): a click on the second opens the second account
	emit(t, sc, "ActionInvoked", uint32(42), "default")
	waitFor(t, "click", func() bool { return len(got()) == 1 })
	if g := got(); g[0] != "a2" {
		t.Fatalf("clicked %v, want [a2]", g)
	}
	// an unknown id, or another action, is ignored
	emit(t, sc, "ActionInvoked", uint32(99), "default")
	emit(t, sc, "ActionInvoked", uint32(41), "other")
	// closing forgets the id: a later click on it does nothing
	emit(t, sc, "NotificationClosed", uint32(41), uint32(2))
	emit(t, sc, "ActionInvoked", uint32(41), "default")
	emit(t, sc, "ActionInvoked", uint32(42), "default") // 42 is still ours, a sentinel after the rest
	waitFor(t, "sentinel", func() bool { return len(got()) >= 2 })
	if g := got(); len(g) != 2 || g[1] != "a2" {
		t.Fatalf("clicks = %v, want [a2 a2]", g)
	}
}

// Many notification servers render markup in the body, and an answer alert
// quotes an event title a stranger wrote: for a server that lists
// body-markup the body goes out as text, escaped.
func TestNotifyEscapesMarkupInTheBody(t *testing.T) {
	addr := dbustest.Start(t)
	srv, _ := startFakeNotifier(t, addr)
	t.Cleanup(closeNotifier)
	body := `your reply to "<b>Pay</b> <a href="https://evil.example">here</a> <img src=x> R&D" left`
	if err := Notify(addr, ui.Notification{Account: "a1", Title: "alice@example.org", Body: body}, nil); err != nil {
		t.Fatal(err)
	}
	calls := srv.got()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	want := `your reply to "&lt;b&gt;Pay&lt;/b&gt; &lt;a href="https://evil.example"&gt;here&lt;/a&gt; &lt;img src=x&gt; R&amp;D" left`
	if calls[0].body != want {
		t.Errorf("body = %q, want %q", calls[0].body, want)
	}
}

// A server that shows the body as plain text (no body-markup) would show
// "&amp;" as it is: the body goes out unchanged. The capabilities are asked
// once for the connection.
func TestNotifyLeavesTheBodyAloneWithoutBodyMarkup(t *testing.T) {
	addr := dbustest.Start(t)
	srv, _ := startFakeNotifier(t, addr)
	srv.mu.Lock()
	srv.caps = []string{"body", "actions"}
	srv.mu.Unlock()
	t.Cleanup(closeNotifier)
	const body = `R&D <b>review</b>`
	for range 2 {
		if err := Notify(addr, ui.Notification{Account: "a1", Title: "t", Body: body}, nil); err != nil {
			t.Fatal(err)
		}
	}
	calls := srv.got()
	if len(calls) != 2 || calls[0].body != body || calls[1].body != body {
		t.Fatalf("calls = %+v, want the body unchanged twice", calls)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.capCalls != 1 {
		t.Errorf("GetCapabilities called %d times, want once", srv.capCalls)
	}
}

func TestNotifyIgnoresForgedSignals(t *testing.T) {
	addr := dbustest.Start(t)
	_, sc := startFakeNotifier(t, addr)
	t.Cleanup(closeNotifier)
	var mu sync.Mutex
	var clicked []string
	click := func(a string) { mu.Lock(); clicked = append(clicked, a); mu.Unlock() }
	got := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(clicked) }
	if err := Notify(addr, ui.Notification{Account: "a1", Title: "t"}, click); err != nil { // id 41
		t.Fatal(err)
	}
	// another process on the bus forges a click on the live id
	evil, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = evil.Close() }()
	if err := evil.Emit("/org/freedesktop/Notifications", "org.freedesktop.Notifications.ActionInvoked", uint32(41), "default"); err != nil {
		t.Fatal(err)
	}
	// A round trip on the forger's own connection: the bus has read, and
	// routed, its signal before the real server's follows.
	if err := evil.BusObject().Call("org.freedesktop.DBus.Peer.Ping", 0).Err; err != nil {
		t.Fatal(err)
	}
	emit(t, sc, "ActionInvoked", uint32(41), "default")
	// A sentinel behind both: once its click lands, the forged signal has
	// been handled (a click if it was trusted) and the real one with it.
	if err := Notify(addr, ui.Notification{Account: "sentinel", Title: "t"}, click); err != nil { // id 42
		t.Fatal(err)
	}
	emit(t, sc, "ActionInvoked", uint32(42), "default")
	waitFor(t, "sentinel", func() bool { return slices.Contains(got(), "sentinel") })
	if g := got(); !slices.Equal(g, []string{"a1", "sentinel"}) {
		t.Fatalf("clicks = %v, want exactly the real one then the sentinel", g)
	}
}

func TestNotifyForgetsIdsWhenServerChanges(t *testing.T) {
	addr := dbustest.Start(t)
	_, sc := startFakeNotifier(t, addr)
	t.Cleanup(closeNotifier)
	var mu sync.Mutex
	var clicked []string
	click := func(a string) { mu.Lock(); clicked = append(clicked, a); mu.Unlock() }
	got := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(clicked) }
	if err := Notify(addr, ui.Notification{Account: "a1"}, click); err != nil { // id 41
		t.Fatal(err)
	}
	if err := Notify(addr, ui.Notification{Account: "old2"}, click); err != nil { // id 42
		t.Fatal(err)
	}
	_ = sc.Close() // the server goes away, a new one starts (ids restart)
	_, sc2 := startFakeNotifier(t, addr)
	if err := Notify(addr, ui.Notification{Account: "a2"}, click); err != nil { // id 41 again, a2
		t.Fatal(err)
	}
	emit(t, sc2, "ActionInvoked", uint32(42), "default") // 42 was the old server's: stale
	emit(t, sc2, "ActionInvoked", uint32(41), "default") // the sentinel behind it, from the same connection
	waitFor(t, "click", func() bool { return len(got()) >= 1 })
	if g := got(); !slices.Equal(g, []string{"a2"}) {
		t.Fatalf("clicks = %v, want only a2: the stale entry fired", g)
	}
}

func TestNotifyNilOnClick(t *testing.T) {
	addr := dbustest.Start(t)
	_, sc := startFakeNotifier(t, addr)
	t.Cleanup(closeNotifier)
	if err := Notify(addr, ui.Notification{Account: "a1"}, nil); err != nil {
		t.Fatal(err)
	}
	emit(t, sc, "ActionInvoked", uint32(41), "default") // must not panic
	// A click handled after it, same connection and so in order, proves
	// the nil one was handled and the listener is still alive.
	var mu sync.Mutex
	clicked := false
	if err := Notify(addr, ui.Notification{Account: "a2"}, func(string) { mu.Lock(); clicked = true; mu.Unlock() }); err != nil { // id 42
		t.Fatal(err)
	}
	emit(t, sc, "ActionInvoked", uint32(42), "default")
	waitFor(t, "the click after the nil one", func() bool { mu.Lock(); defer mu.Unlock(); return clicked })
}

func TestNotifyWithoutBus(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	if err := Notify("", ui.Notification{Title: "x"}, func(string) {}); err == nil {
		t.Fatal("Notify with no bus must fail")
	}
}

func TestTrayHostFalseWithoutWatcher(t *testing.T) {
	addr := dbustest.Start(t)
	if TrayHost(addr) {
		t.Fatal("no watcher on the bus, TrayHost must be false")
	}
	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if r, err := conn.RequestName("org.kde.StatusNotifierWatcher", dbus.NameFlagDoNotQueue); err != nil || r != dbus.RequestNameReplyPrimaryOwner {
		t.Fatal(r, err)
	}
	if !TrayHost(addr) {
		t.Fatal("a watcher owns its name, TrayHost must be true")
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	if TrayHost("") {
		t.Fatal("no bus at all: false")
	}
}

func TestAutostartWritesDesktopFile(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	path := filepath.Join(cfg, "autostart", "pcb-ui.desktop")
	if Autostart("/opt/pcb/bin/pcb-ui") {
		t.Fatal("autostart on before it was set")
	}
	if err := SetAutostart(true, "/opt/pcb/bin/pcb-ui"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\nExec=/opt/pcb/bin/pcb-ui --background\n") || !strings.HasPrefix(string(b), "[Desktop Entry]\n") {
		t.Fatalf("desktop file:\n%s", b)
	}
	if !Autostart("/opt/pcb/bin/pcb-ui") {
		t.Fatal("Autostart() false after SetAutostart(true)")
	}
	if Autostart("/home/alice/bin/pcb-ui") {
		t.Fatal("Autostart() true for an executable the entry does not start (a stale entry)")
	}
	if err := SetAutostart(false, "/opt/pcb/bin/pcb-ui"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file still there: %v", err)
	}
	if Autostart("/opt/pcb/bin/pcb-ui") {
		t.Fatal("Autostart() true after off")
	}
	if err := SetAutostart(false, ""); err != nil {
		t.Fatalf("off twice: %v", err)
	}
}

func TestAutostartDefaultDirAndQuoting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	if err := SetAutostart(true, "/opt/my apps/pcb-ui"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(home, ".config", "autostart", "pcb-ui.desktop"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\nExec=\"/opt/my apps/pcb-ui\" --background\n") {
		t.Fatalf("a path with a space must be quoted:\n%s", b)
	}
	if err := SetAutostart(true, "relative/pcb-ui"); err == nil {
		t.Fatal("a relative exe must be refused")
	}
}

func TestAutostartExecEscaping(t *testing.T) {
	cases := map[string]string{
		`/o/a\b c`: `Exec="/o/a\\\\b c" --background`,
		`/o/q"x y`: `Exec="/o/q\\"x y" --background`,
		"/o/b`x y": "Exec=\"/o/b\\\\`x y\" --background",
		`/o/$x y`:  `Exec="/o/\\$x y" --background`,
		`/o/100%`:  `Exec="/o/100%%" --background`,
	}
	for exe, want := range cases {
		cfg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfg)
		if err := SetAutostart(true, exe); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(filepath.Join(cfg, "autostart", "pcb-ui.desktop"))
		if !strings.Contains(string(b), "\n"+want+"\n") {
			t.Errorf("exe %q: want line %s in\n%s", exe, want, b)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := SetAutostart(true, "/o/a\nExec=evil"); err == nil {
		t.Fatal("a newline in the path must be refused")
	}
}

func TestAutostartDirPrivateAndOffKeepsOthers(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	if err := SetAutostart(true, "/opt/pcb-ui"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg, "autostart")
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("autostart dir: %v %v", fi, err)
	}
	other := filepath.Join(dir, "other.desktop")
	if err := os.WriteFile(other, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetAutostart(false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("off removed another file: %v", err)
	}
}

// What SetAutostart writes, Autostart reads back as the same executable,
// whatever the path holds.
func TestAutostartReadsBackWhatWasWritten(t *testing.T) {
	for _, exe := range []string{"/opt/pcb/pcb-ui", "/opt/my apps/pcb-ui", `/o/a\b c`, `/o/q"x y`, "/o/b`x y", `/o/$x y`, `/o/100%`, "/home/josé/bin/pcb-ui", "/o/tab\tx"} {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		if err := SetAutostart(true, exe); err != nil {
			t.Fatal(err)
		}
		if !Autostart(exe) {
			t.Errorf("Autostart(%q) false right after SetAutostart", exe)
		}
		if Autostart(exe + "x") {
			t.Errorf("Autostart(%q) true for a different path", exe+"x")
		}
	}
	// No Exec line, or an unclosed quote: not on.
	for _, content := range []string{"[Desktop Entry]\nName=pcb\n", "[Desktop Entry]\nExec=\"/opt/pcb/pcb-ui --background\n"} {
		cfg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", cfg)
		if err := os.MkdirAll(filepath.Join(cfg, "autostart"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg, "autostart", "pcb-ui.desktop"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if Autostart("/opt/pcb/pcb-ui") {
			t.Errorf("Autostart true for %q", content)
		}
	}
}

// ownerChanged is the bus's NameOwnerChanged signal for the notification
// server's name, from old to new.
func ownerChanged(old, new string) *dbus.Signal {
	return &dbus.Signal{Sender: "org.freedesktop.DBus", Name: "org.freedesktop.DBus.NameOwnerChanged", Body: []any{notifBus, old, new}}
}

func clickFrom(sender string, id uint32) *dbus.Signal {
	return &dbus.Signal{Sender: sender, Name: notifBus + ".ActionInvoked", Body: []any{id, "default"}}
}

// A server restart's NameOwnerChanged signals can reach the listener after
// a Notify already asked the bus for the new owner: they must not forget
// the notification just sent to it.
func TestLateOwnerChangeKeepsTheNewServersIds(t *testing.T) {
	var clicked []string
	n := &notifier{ids: map[uint32]pending{}}
	n.setOwner(":1.4")
	n.ids[42] = pending{account: "old", onClick: func(a string) { clicked = append(clicked, a) }}
	n.setOwner(":1.7") // Notify's GetNameOwner sees the new server first
	n.ids[41] = pending{account: "a2", onClick: func(a string) { clicked = append(clicked, a) }}
	n.handle(ownerChanged(":1.4", "")) // late: the old server leaving
	n.handle(ownerChanged("", ":1.7")) // late: the new server arriving
	n.handle(clickFrom(":1.7", 42))
	n.handle(clickFrom(":1.7", 41))
	if !slices.Equal(clicked, []string{"a2"}) {
		t.Fatalf("clicks = %v, want only a2", clicked)
	}
}

// Signals in order, with no Notify in between, still move the owner on and
// forget the old server's ids.
func TestOwnerChangeInOrderForgetsTheOldIds(t *testing.T) {
	var clicked []string
	n := &notifier{ids: map[uint32]pending{}}
	n.setOwner(":1.4")
	n.ids[41] = pending{account: "old", onClick: func(a string) { clicked = append(clicked, a) }}
	n.handle(ownerChanged(":1.4", ""))
	n.handle(ownerChanged("", ":1.7"))
	n.handle(clickFrom(":1.7", 41)) // the new server reuses id 41
	n.handle(clickFrom(":1.4", 41)) // the old one is no longer the owner
	if len(clicked) != 0 {
		t.Fatalf("clicks = %v, want none: the old server's id outlived it", clicked)
	}
	if !n.isOwner(":1.7") {
		t.Fatal("the owner did not move to the new server")
	}
}
