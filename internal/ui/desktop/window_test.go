package desktop

import (
	"context"
	"errors"
	"image/color"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/Barben360/proton-calendar-bridge/internal/ctl"
	"github.com/Barben360/proton-calendar-bridge/internal/doctor"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/ui"
)

// fakeActions records the calls; block, when set, holds every call until it
// is closed.
type fakeActions struct {
	mu           sync.Mutex
	calls        []string
	pw           string
	err          error
	block        chan struct{}
	done         bool                 // SetAnswers sets the switch although it returns err
	out          service.LogoutResult // what SignOut returns
	trustKey     string               // the armored key the last TrustAdd was called with
	trustConfirm string               // the fingerprint the last TrustFetch was called with
}

func (f *fakeActions) rec(s string) error {
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
	return f.err
}

func (f *fakeActions) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeActions) SignOut(_ context.Context, id string) (service.LogoutResult, error) {
	return f.out, f.rec("signout " + id)
}
func (f *fakeActions) Remove(_ context.Context, id string) error { return f.rec("remove " + id) }
func (f *fakeActions) SetCalDAV(_ context.Context, id string, on bool) error {
	if on {
		return f.rec("caldav " + id + " on")
	}
	return f.rec("caldav " + id + " off")
}
func (f *fakeActions) SetAnswers(_ context.Context, id string, on bool) (bool, error) {
	err := f.rec("answers " + id + map[bool]string{true: " on", false: " off"}[on])
	return on == (err == nil || f.done), err
}
func (f *fakeActions) SetAliases(_ context.Context, id string, on bool) error {
	return f.rec("aliases " + id + map[bool]string{true: " on", false: " off"}[on])
}
func (f *fakeActions) SetMCP(_ context.Context, id string, mode service.MCPMode) error {
	return f.rec("mcp " + id + " " + string(mode))
}
func (f *fakeActions) TrustAdd(_ context.Context, id, email, armoredKey string) (service.TrustedMemberView, error) {
	f.trustKey = armoredKey
	if err := f.rec("trustadd " + id + " " + email); err != nil {
		return service.TrustedMemberView{}, err
	}
	return service.TrustedMemberView{Email: email, Fingerprint: "9F3A1B2C4D5E6F7011223344556677888999AABB"}, nil
}
func (f *fakeActions) TrustRemove(_ context.Context, id, email string) error {
	return f.rec("trustremove " + id + " " + email)
}

// lookedUpFP is the fingerprint the fake's TrustLookup returns, and the one
// its TrustFetch pins on.
const lookedUpFP = "9F3A1B2C4D5E6F7011223344556677888999AABB"

func (f *fakeActions) TrustLookup(_ context.Context, id, email string) (service.TrustedKeyView, error) {
	if err := f.rec("trustlookup " + id + " " + email); err != nil {
		return service.TrustedKeyView{}, err
	}
	return service.TrustedKeyView{Email: email, Fingerprint: lookedUpFP}, nil
}
func (f *fakeActions) TrustFetch(_ context.Context, id, email, confirm string) (service.TrustedMemberView, error) {
	f.trustConfirm = confirm
	if err := f.rec("trustfetch " + id + " " + email); err != nil {
		return service.TrustedMemberView{}, err
	}
	// As the service does (normFingerprint): pin only on the confirmed
	// fingerprint, compared case-insensitively with whitespace and colons
	// ignored; a mismatch pins nothing.
	norm := strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == ':' {
			return -1
		}
		return r
	}, confirm))
	if norm != strings.ToLower(lookedUpFP) {
		return service.TrustedMemberView{}, &exitcode.Error{Code: exitcode.Usage,
			Err: errors.New("the key Proton's server returns for " + email + " has fingerprint " + lookedUpFP + ", not the confirmed " + norm + "; nothing was pinned")}
	}
	return service.TrustedMemberView{Email: email, Fingerprint: lookedUpFP}, nil
}
func (f *fakeActions) Password(_ context.Context, id string) (string, error) {
	return f.pw, f.rec("password " + id)
}
func (f *fakeActions) NewPassword(_ context.Context, id string) (string, error) {
	return "fresh-" + f.pw, f.rec("newpassword " + id)
}
func (f *fakeActions) Restart(context.Context) error { return f.rec("restart") }
func (f *fakeActions) Doctor(context.Context) ([]doctor.Result, error) {
	return []doctor.Result{{Name: "keyring", Status: doctor.StatusWarn, Message: "no keyring", Fix: "install one"}}, f.rec("doctor")
}

type fakeSettings struct {
	calls     []string
	autostart bool
	autoErr   error
	level     slog.Level
	updateOff bool
	legacyMCP bool
	legacyErr error
	reportsOn bool
	noReports bool   // a build without a report address
	reportsBy string // the environment variable that sets the mode
}

func (s *fakeSettings) UpdateCheck() bool { return !s.updateOff }
func (s *fakeSettings) SetUpdateCheck(on bool) error {
	s.calls = append(s.calls, "updatecheck")
	s.updateOff = !on
	return nil
}

func (s *fakeSettings) LegacyMCP() bool { return s.legacyMCP }
func (s *fakeSettings) SetLegacyMCP(on bool) error {
	s.calls = append(s.calls, "legacymcp")
	if s.legacyErr != nil {
		return s.legacyErr
	}
	s.legacyMCP = on
	return nil
}

func (s *fakeSettings) CrashReports() (on, available bool, setBy string) {
	return s.reportsOn, !s.noReports, s.reportsBy
}
func (s *fakeSettings) SetCrashReports(on bool) error {
	s.calls = append(s.calls, "crashreports")
	s.reportsOn = on
	return nil
}

func (s *fakeSettings) Autostart() bool { return s.autostart }
func (s *fakeSettings) SetAutostart(on bool) error {
	s.calls = append(s.calls, "autostart")
	if s.autoErr != nil {
		return s.autoErr
	}
	s.autostart = on
	return nil
}
func (s *fakeSettings) Level() slog.Level { return s.level }
func (s *fakeSettings) SetLevel(l slog.Level) {
	s.calls = append(s.calls, "level "+l.String())
	s.level = l
}
func (s *fakeSettings) OpenLogs() error   { s.calls = append(s.calls, "logs"); return nil }
func (s *fakeSettings) OpenConfig() error { s.calls = append(s.calls, "config"); return nil }

type fixture struct {
	t    *testing.T
	app  fyne.App
	w    *Window
	act  *fakeActions
	set  *fakeSettings
	wiz  *fakeWizard
	open []string

	qmu   sync.Mutex
	queue []func()
}

func (f *fixture) enqueue(fn func()) {
	f.qmu.Lock()
	f.queue = append(f.queue, fn)
	f.qmu.Unlock()
}

// wait is the main loop of the tests: it runs, on the test's goroutine, what
// the goroutines in flight asked fyne.Do for, until none is left.
func (f *fixture) wait() {
	for {
		f.w.wg.Wait()
		f.qmu.Lock()
		q := f.queue
		f.queue = nil
		f.qmu.Unlock()
		if len(q) == 0 {
			return
		}
		for _, fn := range q {
			fn()
		}
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, app: test.NewApp(), act: &fakeActions{pw: "s3cret-pw"}, set: &fakeSettings{}, wiz: &fakeWizard{}}
	t.Cleanup(func() { test.NewApp() })
	f.w = NewWindow(f.app, f.act, f.set, func() WizardModel { return f.wiz }, func(u *url.URL) error {
		f.open = append(f.open, u.String())
		return nil
	})
	f.w.dispatch = f.enqueue
	return f
}

func twoAccounts() ui.View {
	return ui.View{Tray: ui.TrayAttention, Accounts: []ui.AccountView{
		{ID: "a1", Address: "alice@example.org", Short: "synced 1 min ago", Dot: ui.TrayOK, SignedIn: true, CalDAV: true, MCP: true, MCPMode: service.MCPReadWrite,
			URL: "http://127.0.0.1:8080/", Username: "alice@example.org", Trusted: []service.TrustedMemberView{},
			Calendars: []ui.CalendarView{{Name: "Personal", Color: "#3F51B5"}, {Name: "Shared", ReadOnly: true, Info: "an ambiguous gate"}},
			Alerts:    []ctl.Alert{{Code: "sync-stalled", Severity: "error", Message: "sync is stalled", Fix: "restart the bridge"}}},
		{ID: "b2", Address: "bob@example.org", Short: "needs login", Dot: ui.TrayAttention, SignedIn: false, CalDAV: false, MCP: false, MCPMode: service.MCPOff, Trusted: []service.TrustedMemberView{}},
	}}
}

// walk visits the visible objects under root, widgets' parts included.
func walk(root fyne.CanvasObject, fn func(fyne.CanvasObject)) {
	if root == nil || !root.Visible() {
		return
	}
	fn(root)
	switch o := root.(type) {
	case *fyne.Container:
		for _, c := range o.Objects {
			walk(c, fn)
		}
	case fyne.Widget:
		for _, c := range test.WidgetRenderer(o).Objects() {
			walk(c, fn)
		}
	}
}

// roots are what the person sees: the top overlay when there is one, else
// the window's content.
func (f *fixture) roots() fyne.CanvasObject {
	c := f.w.win.Canvas()
	if top := c.Overlays().Top(); top != nil {
		return top
	}
	return c.Content()
}

func (f *fixture) button(text string) *widget.Button {
	f.t.Helper()
	var found *widget.Button
	walk(f.roots(), func(o fyne.CanvasObject) {
		if b, ok := o.(*widget.Button); ok && b.Text == text && found == nil {
			found = b
		}
	})
	if found == nil {
		f.t.Fatalf("no visible button %q; visible texts: %v", text, f.texts())
	}
	return found
}

func (f *fixture) hasButton(text string) bool {
	found := false
	walk(f.roots(), func(o fyne.CanvasObject) {
		if b, ok := o.(*widget.Button); ok && b.Text == text {
			found = true
		}
	})
	return found
}

func (f *fixture) texts() []string {
	var out []string
	walk(f.roots(), func(o fyne.CanvasObject) {
		switch v := o.(type) {
		case *widget.Label:
			out = append(out, v.Text)
		case *widget.Button:
			out = append(out, "["+v.Text+"]")
		case *widget.Check:
			out = append(out, "(check "+v.Text+")")
		case *toggle:
			out = append(out, "(toggle "+v.Label+")")
		case *textLine:
			out = append(out, v.Text)
		}
	})
	return out
}

// visible tells whether o is drawn (it and every parent shown).
func (f *fixture) visible(o fyne.CanvasObject) bool {
	found := false
	walk(f.roots(), func(c fyne.CanvasObject) {
		if c == o {
			found = true
		}
	})
	return found
}

func (f *fixture) toggle(label string) *toggle {
	f.t.Helper()
	var found *toggle
	walk(f.roots(), func(o fyne.CanvasObject) {
		if c, ok := o.(*toggle); ok && c.Label == label && found == nil {
			found = c
		}
	})
	if found == nil {
		f.t.Fatalf("no visible toggle %q; visible: %v", label, f.texts())
	}
	return found
}

// line is the visible text line whose text is exactly text.
func (f *fixture) line(text string) *textLine {
	f.t.Helper()
	var found *textLine
	walk(f.roots(), func(o fyne.CanvasObject) {
		if l, ok := o.(*textLine); ok && l.Text == text && found == nil {
			found = l
		}
	})
	if found == nil {
		f.t.Fatalf("no visible line %q; visible: %v", text, f.texts())
	}
	return found
}

// infoTips are the visible info icons.
func (f *fixture) infoTips() []*infoTip {
	var out []*infoTip
	walk(f.roots(), func(o fyne.CanvasObject) {
		if t, ok := o.(*infoTip); ok {
			out = append(out, t)
		}
	})
	return out
}

// tapAdd taps the sidebar's + (add an account).
func (f *fixture) tapAdd() {
	f.t.Helper()
	if !f.visible(f.w.addBtn) {
		f.t.Fatalf("the add-account button is not visible: %v", f.texts())
	}
	test.Tap(f.w.addBtn)
	f.wait()
}

func (f *fixture) has(sub string) bool {
	for _, s := range f.texts() {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func (f *fixture) tap(text string) {
	f.t.Helper()
	test.Tap(f.button(text))
	f.wait()
}

func (f *fixture) entry(placeholder string) *widget.Entry {
	f.t.Helper()
	var found *widget.Entry
	walk(f.roots(), func(o fyne.CanvasObject) {
		if e, ok := o.(*widget.Entry); ok && e.PlaceHolder == placeholder && found == nil {
			found = e
		}
	})
	if found == nil {
		f.t.Fatalf("no visible entry %q", placeholder)
	}
	return found
}

func TestAccountListRendersView(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	if len(f.w.rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(f.w.rows))
	}
	for i, want := range []struct {
		addr string
		dot  ui.TrayState
	}{{"alice@example.org", ui.TrayOK}, {"bob@example.org", ui.TrayAttention}} {
		r := f.w.rows[i]
		if r.addr.Text != want.addr {
			t.Errorf("row %d text = %q, want %q", i, r.addr.Text, want.addr)
		}
		if r.dot.FillColor != dotColor(want.dot) {
			t.Errorf("row %d dot colour = %v, want %v", i, r.dot.FillColor, dotColor(want.dot))
		}
	}
	if dotColor(ui.TrayOK) == dotColor(ui.TrayAttention) {
		t.Error("ok and attention dots share a colour")
	}
	f.w.Show("")
	for _, s := range []string{"alice@example.org", "synced 1 min ago", "Personal", "Shared", "read-only", "sync is stalled", "restart the bridge", "http://127.0.0.1:8080/"} {
		if !f.has(s) {
			t.Errorf("selected account pane lacks %q; visible: %v", s, f.texts())
		}
	}
	if !f.visible(f.w.addBtn) || f.w.addBtn.Icon == nil {
		t.Error("no + (add account) in the sidebar")
	}
	test.Tap(f.w.rows[1].btn)
	if !f.has("needs login") || f.has("Personal") {
		t.Errorf("tapping the second row did not show bob's pane: %v", f.texts())
	}
}

// Paper design: each row has an avatar with the address's initial and a
// status line; only the selected row is highlighted.
func TestAccountRowsAvatarAndSelection(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	for i, want := range []struct{ initial, short string }{{"A", "synced 1 min ago"}, {"B", "needs login"}} {
		r := f.w.rows[i]
		if r.initial.Text != want.initial || r.short.Text != want.short {
			t.Errorf("row %d initial=%q short=%q, want %q %q", i, r.initial.Text, r.short.Text, want.initial, want.short)
		}
		if !f.visible(r.initial) || !f.visible(r.short) {
			t.Errorf("row %d avatar or status line not drawn", i)
		}
	}
	if !f.visible(f.w.rows[0].sel) || f.visible(f.w.rows[1].sel) {
		t.Error("the highlight is not on the selected row only")
	}
	test.Tap(f.w.rows[1].btn)
	if f.visible(f.w.rows[0].sel) || !f.visible(f.w.rows[1].sel) {
		t.Error("the highlight did not follow the selection")
	}
	f.tap("Settings")
	if f.visible(f.w.rows[0].sel) || f.visible(f.w.rows[1].sel) {
		t.Error("a row stays highlighted while Settings shows")
	}
}

// Paper design: the account pane opens with the alerts, then the grouped
// boxes in order; a calendar's badge is a warning-coloured badge.
func TestAccountPaneOrderAndBadge(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	at := func(sub string) int {
		for i, s := range f.texts() {
			if strings.Contains(s, sub) {
				return i
			}
		}
		t.Fatalf("%q not visible: %v", sub, f.texts())
		return -1
	}
	order := []string{"alice@example.org", "sync is stalled", "ADAPTERS", "(toggle CalDAV)", "TRUSTED MEMBERS", "CALDAV CONNECTION", "http://127.0.0.1:8080/", "CALENDARS", "Personal"}
	for i := 1; i < len(order); i++ {
		if at(order[i-1]) >= at(order[i]) {
			t.Errorf("%q is not above %q: %v", order[i-1], order[i], f.texts())
		}
	}
	if l := f.line("read-only"); l.ColorName != theme.ColorNameWarning {
		t.Errorf("badge colour = %v, want warning", l.ColorName)
	}
}

// A read-only calendar shows a short "read-only" badge; its reason waits
// behind an info icon, shown while the pointer is on the icon (or after a
// tap) and gone once it leaves. The pointer moves through the canvas as the
// driver routes it, so a tip that took the pointer from its icon (one drawn
// in an overlay) would vanish at the first move.
func TestReadOnlyReasonShowsOnHover(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.line("read-only")
	if f.has("An ambiguous gate") {
		t.Fatalf("the reason shows before any hover: %v", f.texts())
	}
	f.w.win.Resize(fyne.NewSize(880, 1400)) // the calendars below the fold of 620 px, and of the trusted-members group
	tips := f.infoTips()
	if len(tips) != 1 {
		t.Fatalf("%d info icons, want 1 (the read-only calendar's)", len(tips))
	}
	c := f.w.win.Canvas()
	on := fyne.CurrentApp().Driver().AbsolutePositionForObject(tips[0]).Add(fyne.NewPos(2, 2))
	test.MoveMouse(c, on)
	if !f.has("An ambiguous gate") {
		t.Fatalf("hovering the info icon shows no reason: %v", f.texts())
	}
	test.MoveMouse(c, on.Add(fyne.NewPos(1, 1)))
	if !f.has("An ambiguous gate") {
		t.Error("the reason goes while the pointer stays on the icon")
	}
	test.MoveMouse(c, fyne.NewPos(1, 1))
	if f.has("An ambiguous gate") {
		t.Error("the reason stays after the pointer left the icon")
	}
	test.Tap(tips[0])
	if !f.has("An ambiguous gate") {
		t.Error("a tap on the info icon shows no reason")
	}
	f.w.Update(twoAccounts())
	if !f.has("An ambiguous gate") {
		t.Error("a redraw with the same calendars closed the reason: the rows are the same")
	}
	// What appears above the rows moves them down (the progress block, an
	// alert): the reason follows its icon instead of floating where it was.
	under := func(step string) {
		t.Helper()
		if !f.has("An ambiguous gate") || len(f.w.tips.box.Objects) != 1 {
			t.Fatalf("%s: the reason is gone", step)
		}
		icon := fyne.CurrentApp().Driver().AbsolutePositionForObject(tips[0])
		tip := f.w.tips.box.Objects[0].Position()
		below := icon.Y + tips[0].Size().Height + 4
		above := icon.Y - f.w.tips.box.Objects[0].Size().Height - 4
		if tip.Y != below && tip.Y != above {
			t.Errorf("%s: the reason is at y %v, its icon at y %v: want it right below (%v) or above (%v)", step, tip.Y, icon.Y, below, above)
		}
	}
	before := fyne.CurrentApp().Driver().AbsolutePositionForObject(tips[0])
	moved := twoAccounts()
	moved.Accounts[0].Progress = &ui.ProgressView{Text: "Full sync · Personal (1/2) · 3 s", Fraction: 0.1}
	f.w.Update(moved)
	if after := fyne.CurrentApp().Driver().AbsolutePositionForObject(tips[0]); after.Y <= before.Y {
		t.Fatalf("the progress block did not move the icon (y %v then %v): the scenario needs it", before.Y, after.Y)
	}
	under("progress block shown")
	before = fyne.CurrentApp().Driver().AbsolutePositionForObject(tips[0])
	moved.Accounts[0].Alerts = append(moved.Accounts[0].Alerts, ctl.Alert{Code: "x", Severity: "warning", Message: "another alert", Fix: "do something"})
	f.w.Update(moved)
	if after := fyne.CurrentApp().Driver().AbsolutePositionForObject(tips[0]); !f.has("another alert") || after.Y <= before.Y {
		t.Fatalf("an alert added to the same account: shown %v, icon y %v then %v; want it drawn above the rows", f.has("another alert"), before.Y, after.Y)
	}
	under("an alert added")
	kept := f.w.pane.alertBox.Objects[0]
	f.w.Update(moved)
	if f.w.pane.alertBox.Objects[0] != kept {
		t.Error("a redraw with the same alerts rebuilt them")
	}
	v := twoAccounts()
	v.Accounts[0].Calendars[0].LastSync = "synced just now"
	f.w.Update(v)
	if f.has("An ambiguous gate") {
		t.Error("the reason outlives the row that showed it")
	}
}

// The reason is reachable from the keyboard: the info icon takes the focus
// (Tab) and shows its tip while it has it.
func TestReadOnlyReasonShowsOnFocus(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.w.win.Resize(fyne.NewSize(880, 1400)) // as the hover test: the calendars below the fold
	tips := f.infoTips()
	if len(tips) != 1 {
		t.Fatalf("%d info icons, want 1", len(tips))
	}
	c := f.w.win.Canvas()
	var reached bool
	for i := 0; i < 60 && !reached; i++ {
		c.FocusNext()
		reached = c.Focused() == fyne.Focusable(tips[0])
	}
	if !reached {
		t.Fatal("Tab never reaches the info icon")
	}
	if !f.has("An ambiguous gate") {
		t.Errorf("the focused info icon shows no reason: %v", f.texts())
	}
	c.Unfocus()
	if f.has("An ambiguous gate") {
		t.Error("the reason stays after the icon lost the focus")
	}
}

// A calendar's colour is a dot before its name. One without a colour, or
// with one pcb cannot read, keeps the dot's room, so the names line up.
func TestCalendarColourDot(t *testing.T) {
	f := newFixture(t)
	v := twoAccounts()
	v.Accounts[0].Calendars = append(v.Accounts[0].Calendars, ui.CalendarView{Name: "Odd", Color: "nope"})
	f.w.Update(v)
	f.w.Show("a1")
	want := color.NRGBA{R: 0x3F, G: 0x51, B: 0xB5, A: 0xFF}
	n := 0
	walk(f.roots(), func(o fyne.CanvasObject) {
		if c, ok := o.(*canvas.Circle); ok && c.FillColor == want {
			n++
		}
	})
	if n != 1 {
		t.Errorf("%d dots of #3F51B5, want 1 (Personal's)", n)
	}
	abs := fyne.CurrentApp().Driver().AbsolutePositionForObject
	x := abs(f.line("Personal")).X
	for _, name := range []string{"Shared", "Odd"} {
		if got := abs(f.line(name)).X; got != x {
			t.Errorf("%s starts at x=%v, Personal at x=%v", name, got, x)
		}
	}
}

// Paper design: the pane's main action stands out: Sign in for a signed-out
// account; Remove is drawn as a destructive action.
func TestAccountActionsEmphasis(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("b2")
	if f.button("Sign in").Importance != widget.HighImportance {
		t.Error("Sign in is not the highlighted action of a signed-out account")
	}
	if f.button("Remove").Importance != widget.DangerImportance {
		t.Error("Remove is not drawn as destructive")
	}
	f.w.Show("a1")
	if f.button("Sign out").Importance == widget.HighImportance {
		t.Error("Sign out is highlighted")
	}
}

// With CalDAV off the connection box and its title are gone, and so is the
// calendars box of an account without calendars: no empty boxes.
func TestConnectionGroupHiddenWithCalDAVOff(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("b2")
	if f.has("CALDAV CONNECTION") || f.hasButton("New password") {
		t.Errorf("connection group shown for an account with CalDAV off: %v", f.texts())
	}
	if f.has("CALENDARS") {
		t.Errorf("an empty calendars box is shown: %v", f.texts())
	}
}

func TestCalDAVSwitchCallsSetCalDAV(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	sw := f.toggle("CalDAV")
	if !sw.On {
		t.Fatal("CalDAV switch is off for an account with CalDAV on")
	}
	// a failure puts the switch back and says why.
	f.act.err = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("bridge busy"), Hint: "try later"}
	test.Tap(sw)
	f.wait()
	if !f.w.pane.caldav.On {
		t.Error("the switch stayed off after the call failed")
	}
	if !f.has("bridge busy") || !f.has("try later") {
		t.Errorf("error dialog lacks the message and the hint: %v", f.texts())
	}
	f.tap("OK")
	f.act.err = nil
	test.Tap(f.toggle("CalDAV"))
	f.wait()
	if got := f.act.got(); !slices.Equal(got, []string{"caldav a1 off", "caldav a1 off"}) {
		t.Fatalf("calls = %v", got)
	}
}

// The MCP selector beside the CalDAV switch: it shows the account's mode
// without calling anything, a choice calls SetMCP with that mode and
// leaves CalDAV alone, a failure selects the mode back and says why.
func TestMCPSelectorCallsSetMCP(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	sel := f.w.pane.mcp
	if !f.visible(sel) || sel.Selected != "Read-write" || !slices.Equal(sel.Options, []string{"Off", "Read-only", "Read-write"}) {
		t.Fatalf("MCP selector: visible %v, selected %q, options %v; want Read-write of Off, Read-only, Read-write", f.visible(sel), sel.Selected, sel.Options)
	}
	f.act.err = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("bridge busy"), Hint: "try later"}
	sel.SetSelected("Read-only")
	f.wait()
	if sel.Selected != "Read-write" {
		t.Errorf("selected %q after the call failed, want Read-write back", sel.Selected)
	}
	if !f.has("bridge busy") || !f.has("try later") {
		t.Errorf("error dialog lacks the message and the hint: %v", f.texts())
	}
	f.tap("OK")
	f.act.err = nil
	sel.SetSelected("Read-only")
	f.wait()
	sel.SetSelected("Off")
	f.wait()
	if got := f.act.got(); !slices.Equal(got, []string{"mcp a1 read-only", "mcp a1 read-only", "mcp a1 off"}) {
		t.Fatalf("calls = %v", got)
	}
	if !f.w.pane.caldav.On {
		t.Error("the MCP selector turned the CalDAV switch off")
	}
	test.Tap(f.w.rows[1].btn)
	if sel.Selected != "Off" {
		t.Errorf("b2's MCP selector shows %q for an account with MCP off", sel.Selected)
	}
	v := twoAccounts()
	v.Accounts[1].MCP, v.Accounts[1].MCPMode = true, service.MCPReadOnly
	f.w.Update(v)
	if sel.Selected != "Read-only" {
		t.Errorf("b2's MCP selector shows %q after an update to read-only", sel.Selected)
	}
	if got := f.act.got(); len(got) != 3 {
		t.Errorf("showing accounts called %v, want no call beyond the three choices", got[3:])
	}
}

// Under the MCP selector, the command that adds pcb to Claude Code, with
// its Copy, and what the agents of the shown mode may do: both settings
// apply (issue 13), so Read-write says the agent's profile can still keep
// it to reads. Off has nothing to add an agent to.
func TestMCPAgentHint(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	if !f.visible(f.w.pane.agentRow) || !f.visible(f.w.pane.agentCopy) {
		t.Fatal("no agent command under a Read-write account's MCP selector")
	}
	if !f.has("claude mcp add --scope user pcb -- pcb mcp") || !f.has("--profile read-only") || f.has("every change is refused") {
		t.Errorf("Read-write hint: %v", f.texts())
	}
	test.Tap(f.w.pane.agentCopy)
	if got := f.app.Clipboard().Content(); got != "claude mcp add --scope user pcb -- pcb mcp" {
		t.Errorf("agent Copy: clipboard = %q", got)
	}
	v := twoAccounts()
	v.Accounts[0].MCPMode = service.MCPReadOnly
	f.w.Update(v)
	if !f.visible(f.w.pane.agentRow) || !f.has("every change is refused") || f.has("--profile read-only") {
		t.Errorf("Read-only hint: %v", f.texts())
	}
	f.w.Show("b2")
	if f.visible(f.w.pane.agentRow) {
		t.Error("agent command shown for an account with MCP off")
	}
	if len(f.act.got()) != 0 {
		t.Errorf("the hint or its Copy called the bridge: %v", f.act.got())
	}
	// A choice that went through changes the hint at once, before the
	// next update.
	f.w.Show("a1")
	f.w.pane.mcp.SetSelected("Read-write")
	f.wait()
	if !f.has("--profile read-only") {
		t.Errorf("hint after choosing Read-write: %v", f.texts())
	}
	f.w.pane.mcp.SetSelected("Off")
	f.wait()
	if f.visible(f.w.pane.agentRow) {
		t.Error("agent command still shown after choosing Off")
	}
}

func TestRemoveAsksThenCalls(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.tap("Remove")
	for _, s := range []string{"alice@example.org", "cache", "CalDAV passwords"} {
		if !f.has(s) {
			t.Errorf("confirmation lacks %q: %v", s, f.texts())
		}
	}
	f.tap("Cancel")
	if got := f.act.got(); len(got) != 0 {
		t.Fatalf("cancel still called: %v", got)
	}
	f.tap("Remove")
	f.tap("Remove account")
	if got := f.act.got(); !slices.Equal(got, []string{"remove a1"}) {
		t.Fatalf("calls = %v, want [remove a1]", got)
	}
}

// trustRemoves are the Remove buttons of the trusted-members rows, in row
// order.
func (f *fixture) trustRemoves() []*widget.Button {
	f.t.Helper()
	var out []*widget.Button
	walk(f.w.pane.trustRows, func(o fyne.CanvasObject) {
		if b, ok := o.(*widget.Button); ok && b.Text == "Remove" {
			out = append(out, b)
		}
	})
	return out
}

// trustCopies are the fingerprint Copy buttons of the trusted-members rows,
// in row order.
func (f *fixture) trustCopies() []*widget.Button {
	f.t.Helper()
	var out []*widget.Button
	walk(f.w.pane.trustRows, func(o fyne.CanvasObject) {
		if b, ok := o.(*widget.Button); ok && b.Text == "Copy" {
			out = append(out, b)
		}
	})
	return out
}

// trustedView is twoAccounts with a's trusted list read: bob and carol.
func trustedView() ui.View {
	v := twoAccounts()
	at := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	v.Accounts[0].Trusted = []service.TrustedMemberView{
		{Email: "bob@partner.org", Fingerprint: "9F3A1B2C4D5E6F7011223344556677888999AABB", Added: at},
		{Email: "carol@example.org", Fingerprint: "1234ABCD5678EF90", Added: at},
	}
	v.Accounts[1].Trusted = []service.TrustedMemberView{}
	return v
}

// The trusted-members group draws the account's list: each member with his
// fingerprint in full, grouped for reading. An empty read says so, an
// unreadable list says that instead of showing none, and a redraw that
// changes nothing keeps the rows and what the person typed in the entries.
func TestTrustedMembersDrawn(t *testing.T) {
	f := newFixture(t)
	v := trustedView()
	v.Accounts[0].Trusted = []service.TrustedMemberView{} // read, none
	f.w.Update(v)
	f.w.Show("a1")
	if !f.has("No trusted members.") {
		t.Errorf("an empty list shows no placeholder: %v", f.texts())
	}
	if f.has("cannot be read") {
		t.Errorf("an empty list shows as unreadable: %v", f.texts())
	}
	v = trustedView()
	f.w.Update(v)
	for _, s := range []string{"bob@partner.org", "9F3A 1B2C 4D5E 6F70 1122 3344 5566 7788 8999 AABB", "carol@example.org", "1234 ABCD 5678 EF90"} {
		if !f.has(s) {
			t.Errorf("the list lacks %q: %v", s, f.texts())
		}
	}
	if f.has("No trusted members.") {
		t.Error("the placeholder stays under a drawn member")
	}
	test.Tap(f.trustCopies()[0])
	if got := f.app.Clipboard().Content(); got != "9F3A1B2C4D5E6F7011223344556677888999AABB" {
		t.Errorf("fingerprint Copy: clipboard = %q, want the full fingerprint", got)
	}
	kept := f.w.pane.trustRows.Objects[0]
	f.entry("member@example.org").SetText("typo@")
	f.w.Update(v) // the same list: no rebuild
	if f.w.pane.trustRows.Objects[0] != kept {
		t.Error("a redraw with the same list rebuilt the rows")
	}
	if got := f.entry("member@example.org").Text; got != "typo@" {
		t.Errorf("the email entry lost %q across a redraw", got)
	}
	v.Accounts[0].Trusted = nil // not read
	f.w.Update(v)
	if !f.has("The trusted list cannot be read") || f.has("No trusted members.") {
		t.Errorf("an unreadable list draws as: %v", f.texts())
	}
	f.w.Show("b2") // the other account draws its own list, signed out or not
	if !f.has("No trusted members.") {
		t.Errorf("b2's empty list draws as: %v", f.texts())
	}
}

// The add form reads the key file it names and calls the bridge with the
// member's email and the file's content. A success clears the entries, a
// failure says why and leaves them for a retry, and an empty form or an
// unreadable file refuses before any call.
func TestTrustAddCallsTheBridge(t *testing.T) {
	f := newFixture(t)
	v := trustedView()
	v.Accounts[0].Trusted = []service.TrustedMemberView{}
	f.w.Update(v)
	f.w.Show("a1")
	f.tap("Add")
	if got := f.act.got(); len(got) != 0 {
		t.Fatalf("an empty form called %v", got)
	}
	if !f.has("both needed") {
		t.Errorf("the refusal says nothing about the missing entries: %v", f.texts())
	}
	f.tap("OK")
	f.entry("member@example.org").SetText("bob@partner.org")
	f.entry("path to their public key file").SetText(filepath.Join(t.TempDir(), "missing.asc"))
	f.tap("Add")
	if got := f.act.got(); len(got) != 0 {
		t.Fatalf("an unreadable key file called %v", got)
	}
	if !f.has("cannot read the key file") {
		t.Errorf("the refusal says nothing about the file: %v", f.texts())
	}
	f.tap("OK")
	key := filepath.Join(t.TempDir(), "bob.asc")
	if err := os.WriteFile(key, []byte("armored public key"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.entry("path to their public key file").SetText(key)
	f.tap("Add")
	if got := f.act.got(); !slices.Equal(got, []string{"trustadd a1 bob@partner.org"}) {
		t.Fatalf("calls = %v", got)
	}
	if got := f.act.trustKey; got != "armored public key" {
		t.Errorf("the bridge got the key %q, want the file's content", got)
	}
	// the confirmation names the fingerprint to check with the member
	for _, s := range []string{"bob@partner.org", "9F3A 1B2C 4D5E 6F70 1122 3344 5566 7788 8999 AABB", "Check it with the member", "next sign-in"} {
		if !f.has(s) {
			t.Errorf("the confirmation lacks %q: %v", s, f.texts())
		}
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "" {
		t.Errorf("the email entry keeps %q after a success", got)
	}
	if got := f.entry("path to their public key file").Text; got != "" {
		t.Errorf("the key file entry keeps %q after a success", got)
	}
	f.act.err = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("bridge busy"), Hint: "try later"}
	f.entry("member@example.org").SetText("carol@example.org")
	f.entry("path to their public key file").SetText(key)
	f.tap("Add")
	if !f.has("bridge busy") || !f.has("try later") {
		t.Errorf("error dialog lacks the message and the hint: %v", f.texts())
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "carol@example.org" {
		t.Errorf("the email entry lost %q after a failure", got)
	}
}

// A member's Remove button calls the bridge for that member; a failure says
// why.
func TestTrustRemoveCallsTheBridge(t *testing.T) {
	f := newFixture(t)
	f.w.Update(trustedView())
	f.w.Show("a1")
	rms := f.trustRemoves()
	if len(rms) != 2 {
		t.Fatalf("%d Remove buttons in the trusted rows, want 2", len(rms))
	}
	test.Tap(rms[0]) // bob's row, the first drawn
	f.wait()
	if got := f.act.got(); !slices.Equal(got, []string{"trustremove a1 bob@partner.org"}) {
		t.Fatalf("calls = %v", got)
	}
	f.act.err = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("bridge busy"), Hint: "try later"}
	test.Tap(rms[1])
	f.wait()
	if !f.has("bridge busy") || !f.has("try later") {
		t.Errorf("the failure says nothing: %v", f.texts())
	}
	f.tap("OK")
	if got := f.act.got(); !slices.Equal(got, []string{"trustremove a1 bob@partner.org", "trustremove a1 carol@example.org"}) {
		t.Errorf("calls = %v, want each row's own member", got)
	}
}

// The add form belongs to the account shown: switching accounts clears what
// was typed (one pane serves every account), and an add in flight for one
// account does not clear the form of the account shown when it returns.
func TestTrustAddFormFollowsTheAccount(t *testing.T) {
	f := newFixture(t)
	f.w.Update(trustedView())
	f.w.Show("a1")
	f.entry("member@example.org").SetText("bob@partner.org")
	f.entry("path to their public key file").SetText("/tmp/key.asc")
	test.Tap(f.w.rows[1].btn) // to b2
	if got := f.entry("member@example.org").Text; got != "" {
		t.Errorf("the email entry keeps %q after switching account", got)
	}
	if got := f.entry("path to their public key file").Text; got != "" {
		t.Errorf("the key file entry keeps %q after switching account", got)
	}
	// An add in flight for b2, the pane switched to a1 meanwhile: a1's form
	// keeps what it holds when the call returns, and the confirmation still
	// tells what was added.
	key := filepath.Join(t.TempDir(), "bob.asc")
	if err := os.WriteFile(key, []byte("armored public key"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.entry("member@example.org").SetText("bob@partner.org")
	f.entry("path to their public key file").SetText(key)
	f.act.block = make(chan struct{})
	test.Tap(f.button("Add"))
	test.Tap(f.w.rows[0].btn) // back to a1 while the call runs
	f.entry("member@example.org").SetText("typo@example.org")
	close(f.act.block)
	f.wait()
	if got := f.act.got(); !slices.Equal(got, []string{"trustadd b2 bob@partner.org"}) {
		t.Fatalf("calls = %v, want the add for b2", got)
	}
	if !f.has("bob@partner.org") || !f.has("Check it with the member") {
		t.Errorf("no confirmation after the add: %v", f.texts())
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "typo@example.org" {
		t.Errorf("a1's form lost %q when b2's add returned", got)
	}
}

// The add form's controls are disabled while a call runs, as the pane's
// other controls are.
func TestTrustAddBusyDisablesTheForm(t *testing.T) {
	f := newFixture(t)
	f.w.Update(trustedView())
	f.w.Show("a1")
	key := filepath.Join(t.TempDir(), "bob.asc")
	if err := os.WriteFile(key, []byte("armored public key"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.entry("member@example.org").SetText("bob@partner.org")
	f.entry("path to their public key file").SetText(key)
	f.act.block = make(chan struct{})
	test.Tap(f.button("Add"))
	if !f.w.pane.trustEmail.Disabled() || !f.w.pane.trustKeyFile.Disabled() || !f.w.pane.trustAddBtn.Disabled() {
		t.Error("the add form stays enabled while a call runs")
	}
	close(f.act.block)
	f.wait()
	f.tap("OK") // the confirmation
	if f.w.pane.trustEmail.Disabled() || f.w.pane.trustKeyFile.Disabled() || f.w.pane.trustAddBtn.Disabled() {
		t.Error("the add form stays disabled after the call")
	}
}

// confirmFPPlaceholder is the entry the fingerprint confirmation asks for:
// the fingerprint the person checked with the member out-of-band.
const confirmFPPlaceholder = "fingerprint you checked with the member"

// The Fetch button looks the member's key up on Proton's key server and asks
// for the fingerprint the person checked with the member before anything is
// pinned: the lookup alone calls the bridge, and Add sends the bridge the
// fingerprint the person ENTERED, not the looked-up one. A success tells what
// was pinned, a failure says why and leaves the entries for a retry, and an
// empty email refuses before any call.
func TestTrustFetchCallsTheBridge(t *testing.T) {
	f := newFixture(t)
	v := trustedView()
	v.Accounts[0].Trusted = []service.TrustedMemberView{}
	f.w.Update(v)
	f.w.Show("a1")
	f.tap("Fetch")
	if got := f.act.got(); len(got) != 0 {
		t.Fatalf("an empty email called %v", got)
	}
	if !f.has("email is needed") {
		t.Errorf("the refusal says nothing about the missing email: %v", f.texts())
	}
	f.tap("OK")
	f.entry("member@example.org").SetText("bob@partner.org")
	f.tap("Fetch")
	if got := f.act.got(); !slices.Equal(got, []string{"trustlookup a1 bob@partner.org"}) {
		t.Fatalf("calls = %v, want the lookup only: it pins nothing", got)
	}
	// the confirmation shows the fetched fingerprint to check with the
	// member, and asks for the one the person verified out-of-band
	for _, s := range []string{"Trust bob@partner.org?", "9F3A 1B2C 4D5E 6F70 1122 3344 5566 7788 8999 AABB", "Check it with the member"} {
		if !f.has(s) {
			t.Errorf("the confirmation lacks %q: %v", s, f.texts())
		}
	}
	// The person types the fingerprint as the member read it out, grouped,
	// with stray spaces around it: the bridge must get what was entered,
	// trimmed, not the looked-up fingerprint.
	entered := "  9F3A 1B2C 4D5E 6F70 1122 3344 5566 7788 8999 AABB "
	f.entry(confirmFPPlaceholder).SetText(entered)
	f.tap("Add")
	if got := f.act.got(); !slices.Equal(got, []string{"trustlookup a1 bob@partner.org", "trustfetch a1 bob@partner.org"}) {
		t.Fatalf("calls = %v", got)
	}
	if got := f.act.trustConfirm; got != strings.TrimSpace(entered) {
		t.Errorf("the fetch confirmed %q, want the entered %q, trimmed (not the looked-up %q)", got, strings.TrimSpace(entered), lookedUpFP)
	}
	// the confirmation names the fingerprint to check with the member
	for _, s := range []string{"bob@partner.org", "9F3A 1B2C 4D5E 6F70 1122 3344 5566 7788 8999 AABB", "Check it with the member", "next sign-in"} {
		if !f.has(s) {
			t.Errorf("the confirmation lacks %q: %v", s, f.texts())
		}
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "" {
		t.Errorf("the email entry keeps %q after a success", got)
	}
	// A failed lookup says why and leaves the entry for a retry.
	f.act.err = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("bridge busy"), Hint: "try later"}
	f.entry("member@example.org").SetText("carol@example.org")
	f.tap("Fetch")
	if !f.has("bridge busy") || !f.has("try later") {
		t.Errorf("error dialog lacks the message and the hint: %v", f.texts())
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "carol@example.org" {
		t.Errorf("the email entry lost %q after a failure", got)
	}
	// A failed fetch says why too, and leaves the entry as well.
	f.act.err = nil
	f.tap("Fetch")
	f.entry(confirmFPPlaceholder).SetText(lookedUpFP)
	f.act.err = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("bridge busy"), Hint: "try later"}
	f.tap("Add")
	if !f.has("bridge busy") {
		t.Errorf("the fetch's failure says nothing: %v", f.texts())
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "carol@example.org" {
		t.Errorf("the email entry lost %q after a failed fetch", got)
	}
}

// Add with the confirmation's entry left empty refuses before any call: the
// gate is the fingerprint the person verified with the member, never the
// lookup's own answer.
func TestTrustFetchConfirmNeedsTheFingerprint(t *testing.T) {
	f := newFixture(t)
	f.w.Update(trustedView())
	f.w.Show("a1")
	f.entry("member@example.org").SetText("bob@partner.org")
	f.tap("Fetch")
	f.tap("Add") // the dialog's Add, the entry left empty
	if got := f.act.got(); !slices.Equal(got, []string{"trustlookup a1 bob@partner.org"}) {
		t.Fatalf("calls = %v, want the lookup only: an empty confirmation calls nothing", got)
	}
	if !f.has("the confirmed fingerprint is needed") {
		t.Errorf("the refusal says nothing about the missing fingerprint: %v", f.texts())
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "bob@partner.org" {
		t.Errorf("the email entry lost %q after the refusal", got)
	}
}

// A wrong entered fingerprint reaches the bridge, which refuses the mismatch:
// the error says so, nothing pins, and the entries keep what was typed.
func TestTrustFetchWrongFingerprintPinsNothing(t *testing.T) {
	f := newFixture(t)
	f.w.Update(trustedView())
	f.w.Show("a1")
	f.entry("member@example.org").SetText("bob@partner.org")
	f.tap("Fetch")
	f.entry(confirmFPPlaceholder).SetText("0000 1111 2222 3333")
	f.tap("Add")
	if got := f.act.got(); !slices.Equal(got, []string{"trustlookup a1 bob@partner.org", "trustfetch a1 bob@partner.org"}) {
		t.Fatalf("calls = %v", got)
	}
	if got := f.act.trustConfirm; got != "0000 1111 2222 3333" {
		t.Errorf("the fetch confirmed %q, want the entered wrong fingerprint, not the looked-up one", got)
	}
	if !f.has("nothing was pinned") {
		t.Errorf("the mismatch says nothing: %v", f.texts())
	}
	if f.has("Trusted member") {
		t.Errorf("an add confirmation shows although the fingerprint mismatched: %v", f.texts())
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "bob@partner.org" {
		t.Errorf("the email entry lost %q after a mismatch", got)
	}
}

// Cancel on the fingerprint's confirmation pins nothing: only the lookup
// ran, no add confirmation shows, and the entries keep what was typed.
func TestTrustFetchCancelPinsNothing(t *testing.T) {
	f := newFixture(t)
	f.w.Update(trustedView())
	f.w.Show("a1")
	f.entry("member@example.org").SetText("bob@partner.org")
	f.tap("Fetch")
	f.entry(confirmFPPlaceholder).SetText(lookedUpFP) // even filled in, Cancel pins nothing
	f.tap("Cancel")
	if got := f.act.got(); !slices.Equal(got, []string{"trustlookup a1 bob@partner.org"}) {
		t.Fatalf("calls = %v, want the lookup only: Cancel pins nothing", got)
	}
	if f.has("before relying on it") {
		t.Errorf("an add confirmation shows after Cancel: %v", f.texts())
	}
	if got := f.entry("member@example.org").Text; got != "bob@partner.org" {
		t.Errorf("the email entry lost %q on Cancel", got)
	}
}

// The fetch belongs to the account shown: switching accounts clears what was
// typed (one pane serves every account), and a fetch in flight for one
// account does not clear the form of the account shown when it returns.
func TestTrustFetchFormFollowsTheAccount(t *testing.T) {
	f := newFixture(t)
	f.w.Update(trustedView())
	f.w.Show("a1")
	f.entry("member@example.org").SetText("bob@partner.org")
	test.Tap(f.w.rows[1].btn) // to b2
	if got := f.entry("member@example.org").Text; got != "" {
		t.Errorf("the email entry keeps %q after switching account", got)
	}
	// A fetch in flight for b2, the pane switched to a1 meanwhile: a1's form
	// keeps what it holds when the call returns, and the confirmation still
	// tells what was pinned.
	f.entry("member@example.org").SetText("bob@partner.org")
	f.act.block = make(chan struct{})
	test.Tap(f.button("Fetch"))
	test.Tap(f.w.rows[0].btn) // back to a1 while the lookup runs
	f.entry("member@example.org").SetText("typo@example.org")
	close(f.act.block)
	f.wait()
	if got := f.act.got(); !slices.Equal(got, []string{"trustlookup b2 bob@partner.org"}) {
		t.Fatalf("calls = %v, want the lookup for b2", got)
	}
	if !f.has("Trust bob@partner.org?") {
		t.Errorf("no confirmation after the lookup: %v", f.texts())
	}
	f.entry(confirmFPPlaceholder).SetText(lookedUpFP)
	f.tap("Add")
	if got := f.act.got(); !slices.Equal(got, []string{"trustlookup b2 bob@partner.org", "trustfetch b2 bob@partner.org"}) {
		t.Fatalf("calls = %v, want the fetch for b2", got)
	}
	if !f.has("bob@partner.org") || !f.has("Check it with the member") {
		t.Errorf("no confirmation after the fetch: %v", f.texts())
	}
	f.tap("OK")
	if got := f.entry("member@example.org").Text; got != "typo@example.org" {
		t.Errorf("a1's form lost %q when b2's fetch returned", got)
	}
}

// The add form's controls are disabled while the lookup and the fetch run,
// as the pane's other controls are.
func TestTrustFetchBusyDisablesTheForm(t *testing.T) {
	f := newFixture(t)
	f.w.Update(trustedView())
	f.w.Show("a1")
	f.entry("member@example.org").SetText("bob@partner.org")
	// anyEnabled is true while one of the form's controls can still be used.
	anyEnabled := func() bool {
		return !f.w.pane.trustEmail.Disabled() || !f.w.pane.trustKeyFile.Disabled() ||
			!f.w.pane.trustAddBtn.Disabled() || !f.w.pane.trustFetchBtn.Disabled()
	}
	f.act.block = make(chan struct{})
	test.Tap(f.button("Fetch"))
	if anyEnabled() {
		t.Error("the add form stays enabled while the lookup runs")
	}
	close(f.act.block)
	f.wait()
	f.tap("Cancel") // the confirmation: nothing pinned
	if f.w.pane.trustEmail.Disabled() || f.w.pane.trustKeyFile.Disabled() || f.w.pane.trustAddBtn.Disabled() || f.w.pane.trustFetchBtn.Disabled() {
		t.Error("the add form stays disabled after the lookup")
	}
	// The fetch holds the form too: block it once the lookup has returned.
	f.act.block = make(chan struct{})
	test.Tap(f.button("Fetch"))
	close(f.act.block)
	f.wait() // the confirmation shows, no call in flight
	f.entry(confirmFPPlaceholder).SetText(lookedUpFP)
	f.act.block = make(chan struct{})
	test.Tap(f.button("Add")) // the dialog's Add: the fetch blocks
	if anyEnabled() {
		t.Error("the add form stays enabled while the fetch runs")
	}
	close(f.act.block)
	f.wait()
	f.tap("OK") // the confirmation
	if f.w.pane.trustEmail.Disabled() || f.w.pane.trustKeyFile.Disabled() || f.w.pane.trustAddBtn.Disabled() || f.w.pane.trustFetchBtn.Disabled() {
		t.Error("the add form stays disabled after the fetch")
	}
}

func TestGroupedFingerprint(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"ABC", "ABC"},
		{"9F3A1B2C", "9F3A 1B2C"},
		{"9F3A1B2C4D5E6F7011223344556677888999AABB", "9F3A 1B2C 4D5E 6F70 1122 3344 5566 7788 8999 AABB"},
	} {
		if got := groupedFingerprint(tc.in); got != tc.want {
			t.Errorf("groupedFingerprint(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestShowRevealsAndCopyCopies(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	if got := f.w.pane.pw.label.Text; got != mask {
		t.Fatalf("password shown before Show: %q", got)
	}
	f.tap("Show")
	if got := f.w.pane.pw.label.Text; got != "s3cret-pw" {
		t.Fatalf("after Show the password label = %q", got)
	}
	f.w.pane.pw.hide()
	test.Tap(f.w.pane.pw.copyBtn) // the password row's Copy (the URL and the username have theirs)
	f.wait()
	if got := f.app.Clipboard().Content(); got != "s3cret-pw" {
		t.Fatalf("clipboard = %q, want the password", got)
	}
	if got := f.w.pane.pw.label.Text; got != mask {
		t.Errorf("Copy revealed the password: %q", got)
	}
}

func TestShownPasswordHidesOnAccountChange(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.tap("Show")
	if f.w.pane.pw.label.Text == mask {
		t.Fatal("setup: password not shown")
	}
	test.Tap(f.w.rows[1].btn)
	if got := f.w.pane.pw.label.Text; got != mask {
		t.Fatalf("password still displayed after changing account: %q", got)
	}
	test.Tap(f.w.rows[0].btn)
	if got := f.w.pane.pw.label.Text; got != mask {
		t.Fatalf("password back after returning to the account: %q", got)
	}
}

func TestShownPasswordHidesOnHide(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.tap("Show")
	f.w.Hide()
	if got := f.w.pane.pw.label.Text; got != mask {
		t.Fatalf("password still displayed after Hide: %q", got)
	}
	if f.w.visible {
		t.Error("window still visible after Hide")
	}
}

func TestPasswordArrivingAfterPaneChangeStaysHidden(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.act.block = make(chan struct{})
	test.Tap(f.button("Show"))
	test.Tap(f.w.rows[1].btn) // the pane changes while the call is out
	close(f.act.block)
	f.wait()
	if got := f.w.pane.pw.label.Text; got != mask {
		t.Fatalf("a late password was displayed: %q", got)
	}
}

func TestNewPasswordAsks(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.tap("New password")
	if !f.has("the old password stops working at once") {
		t.Errorf("confirmation lacks the warning: %v", f.texts())
	}
	f.tap("Cancel")
	if got := f.act.got(); len(got) != 0 {
		t.Fatalf("cancel still called: %v", got)
	}
	f.tap("New password")
	f.tap("Replace password")
	if got := f.act.got(); !slices.Equal(got, []string{"newpassword a1"}) {
		t.Fatalf("calls = %v", got)
	}
	if got := f.w.pane.pw.label.Text; got != "fresh-s3cret-pw" {
		t.Errorf("the new password is not shown: %q", got)
	}
}

func TestSignedOutShowsSignIn(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("b2")
	if f.hasButton("Sign out") || !f.hasButton("Sign in") {
		t.Fatalf("signed-out pane buttons: %v", f.texts())
	}
	f.tap("Sign in")
	if got := f.entry("name@example.org").Text; got != "bob@example.org" {
		t.Errorf("wizard address = %q, want the account's", got)
	}
	f.w.Show("a1")
	if !f.hasButton("Sign out") || f.hasButton("Sign in") {
		t.Fatalf("signed-in pane buttons: %v", f.texts())
	}
	f.tap("Sign out")
	if got := f.act.got(); !slices.Equal(got, []string{"signout a1"}) {
		t.Fatalf("calls = %v", got)
	}
}

// A sign-out that dropped unfinished answers says which, in pcb logout's
// words; one that dropped none opens nothing.
func TestSignOutNamesTheAnswersItDropped(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.tap("Sign out")
	if top := f.w.win.Canvas().Overlays().Top(); top != nil {
		t.Fatalf("a sign-out that dropped nothing opened a dialog: %v", f.texts())
	}
	f.act.out = service.LogoutResult{WasLoggedIn: true, Revoked: true, AnswersDropped: &service.DroppedAnswers{OutcomeUnknown: 1}}
	f.tap("Sign out")
	want := f.act.out.AnswersDropped.Text()
	if !strings.HasPrefix(want, "Dropped 1 answer to an invitation that may or may not have been emailed") || !f.has(want) {
		t.Fatalf("the dropped answers are not named (%q): %v", want, f.texts())
	}
	f.tap("OK")
	if f.w.win.Canvas().Overlays().Top() != nil {
		t.Error("the dialog stays open after OK")
	}
	f.act.out = service.LogoutResult{WasLoggedIn: true, Revoked: true, InvitesDropped: &service.DroppedInvites{NotRecorded: 1}}
	f.tap("Sign out")
	if want := f.act.out.InvitesDropped.Text(); !strings.HasPrefix(want, "Dropped 1 change to a meeting with guests") || !f.has(want) {
		t.Fatalf("the dropped invitations are not named (%q): %v", want, f.texts())
	}
}

func TestBusyDisablesButtonsAndShowsWorking(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.act.block = make(chan struct{})
	test.Tap(f.button("Sign out"))
	if !f.has("Working…") {
		t.Errorf("no Working… while a call runs: %v", f.texts())
	}
	if !f.button("Remove").Disabled() || !f.button("Sign out").Disabled() {
		t.Error("buttons stay enabled while a call runs")
	}
	close(f.act.block)
	f.wait()
	if f.has("Working…") || f.button("Remove").Disabled() {
		t.Errorf("still busy after the call: %v", f.texts())
	}
}

func TestSettingsCallsAndListenerShown(t *testing.T) {
	f := newFixture(t)
	v := twoAccounts()
	v.Listener = &ctl.Listener{Addr: "127.0.0.1:8443", URL: "https://127.0.0.1:8443/", TLS: true}
	f.w.Update(v)
	f.w.Show("")
	f.tap("Settings")
	if !f.has("127.0.0.1:8443") || f.w.settings.tls.Text != "on" || !f.visible(f.w.settings.tls) {
		t.Errorf("listener not shown: %v", f.texts())
	}
	if !f.has("set [log] level in config.toml to keep it") {
		t.Errorf("log level hint missing: %v", f.texts())
	}
	test.Tap(f.toggle("Start at login"))
	f.wait()
	var sel *widget.Select
	walk(f.roots(), func(o fyne.CanvasObject) {
		if s, ok := o.(*widget.Select); ok {
			sel = s
		}
	})
	if sel == nil {
		t.Fatal("no log level select")
	}
	sel.SetSelected("debug")
	f.tap("Open logs folder")
	f.tap("Open config.toml")
	f.tap("Restart bridge")
	f.tap("Doctor report")
	if want := []string{"autostart", "level DEBUG", "logs", "config"}; !slices.Equal(f.set.calls, want) {
		t.Errorf("settings calls = %v, want %v", f.set.calls, want)
	}
	if !f.set.autostart {
		t.Error("autostart not switched on")
	}
	if got := f.act.got(); !slices.Equal(got, []string{"restart", "doctor"}) {
		t.Errorf("actions calls = %v", got)
	}
	if !f.has("keyring") || !f.has("install one") {
		t.Errorf("doctor report not shown: %v", f.texts())
	}
	f.tap("Close")
	v.Listener = &ctl.Listener{Addr: "127.0.0.1:8080", URL: "http://127.0.0.1:8080/"}
	f.w.Update(v)
	if f.w.settings.tls.Text != "off" || !f.visible(f.w.settings.tls) {
		t.Errorf("TLS off not shown: %v", f.texts())
	}
}

func TestCloseHides(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	if !f.w.visible {
		t.Fatal("setup: not visible")
	}
	// Fyne's test window has no public way to trigger or read the intercept:
	// reflection only checks that one is installed (no unsafe), and onClose
	// is what it runs.
	rv := reflect.ValueOf(f.w.win).Elem().FieldByName("onCloseIntercepted")
	if !rv.IsValid() || rv.IsNil() {
		t.Fatal("no close intercept registered on the window")
	}
	f.w.onClose()
	if f.w.visible {
		t.Error("closing left the window visible")
	}
	if !slices.Contains(f.app.Driver().AllWindows(), f.w.win) {
		t.Error("closing destroyed the window instead of hiding it")
	}
}

func TestWindowSizeAndNoBranding(t *testing.T) {
	f := newFixture(t)
	if got := f.w.win.Canvas().Size(); got.Width != 880 || got.Height != 620 {
		t.Errorf("size = %v, want 880x620", got)
	}
	if strings.Contains(strings.ToLower(f.w.win.Title()), "proton") {
		t.Errorf("title %q carries the Proton name", f.w.win.Title())
	}
}

func TestBridgeStoppedBanner(t *testing.T) {
	f := newFixture(t)
	f.w.Update(ui.View{Tray: ui.TrayAttention, Bridge: "bridge stopped: port in use", Accounts: []ui.AccountView{}})
	if !f.has("bridge stopped: port in use") {
		t.Errorf("banner missing: %v", f.texts())
	}
}

// A stopped bridge (a failed Restart) has no accounts to show: the pane
// says the bridge is stopped and where to restart it, never "Add an
// account" (review I1).
func TestBridgeStoppedPaneDoesNotOfferAnAdd(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("a1")
	f.w.Update(ui.View{Tray: ui.TrayAttention, Bridge: "bridge stopped: log.level must be one of debug, info, warn, error", Accounts: []ui.AccountView{}})
	if f.has("Add an account to start.") {
		t.Errorf("a stopped bridge's pane offers an add: %v", f.texts())
	}
	if !f.has("Settings → Restart bridge") {
		t.Errorf("the pane does not say where to restart the bridge: %v", f.texts())
	}
	f.w.Update(ui.View{Accounts: []ui.AccountView{}})
	if !f.has("Add an account to start.") {
		t.Errorf("a running bridge with no account does not offer an add: %v", f.texts())
	}
}

func TestCalDAVFailureRevertsOnlyTheSameAccount(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts()) // a1 has CalDAV on, b2 off
	f.w.Show("a1")
	f.act.err = errors.New("bridge busy")
	f.act.block = make(chan struct{})
	test.Tap(f.w.pane.caldav)
	test.Tap(f.w.rows[1].btn) // the pane shows b2 while the call is out
	close(f.act.block)
	f.wait()
	if f.w.pane.caldav.On {
		t.Error("the revert of a1's switch landed on b2's pane")
	}
	test.Tap(f.w.rows[0].btn)
	if !f.w.pane.caldav.On {
		t.Error("a1's switch does not show its CalDAV state")
	}
}

func TestMCPFailureRevertsOnlyTheSameAccount(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts()) // a1 read-write, b2 off
	f.w.Show("a1")
	f.act.err = errors.New("bridge busy")
	f.act.block = make(chan struct{})
	f.w.pane.mcp.SetSelected("Read-only")
	test.Tap(f.w.rows[1].btn) // the pane shows b2 while the call is out
	close(f.act.block)
	f.wait()
	if got := f.w.pane.mcp.Selected; got != "Off" {
		t.Errorf("b2's selector shows %q: the revert of a1's landed on b2's pane", got)
	}
	test.Tap(f.w.rows[0].btn)
	if got := f.w.pane.mcp.Selected; got != "Read-write" {
		t.Errorf("a1's selector shows %q, want its mode Read-write", got)
	}
	if got := f.act.got(); !slices.Equal(got, []string{"mcp a1 read-only"}) {
		t.Errorf("calls = %v, want the one choice", got)
	}
}

func TestAutostartFailureRevertsSwitch(t *testing.T) {
	f := newFixture(t)
	f.set.autoErr = errors.New("cannot write the autostart file")
	f.w.Update(twoAccounts())
	f.w.Show("")
	f.tap("Settings")
	test.Tap(f.toggle("Start at login"))
	f.wait()
	if f.w.settings.autostart.On {
		t.Error("the switch stayed on although SetAutostart failed")
	}
	if !f.has("cannot write the autostart file") {
		t.Errorf("no error shown: %v", f.texts())
	}
}

// The CalDAV connection's URL and username have their own Copy, like the
// password (the author's request at the live run of 2026-11-13, F6): each
// puts what its row shows on the clipboard, for the account shown.
func TestConnectionCopiesURLAndUsername(t *testing.T) {
	f := newFixture(t)
	v := twoAccounts()
	v.Accounts[1].CalDAV, v.Accounts[1].URL, v.Accounts[1].Username = true, "http://127.0.0.1:8080/dav/b2/", "bob@example.org"
	f.w.Update(v)
	f.w.Show("a1")
	if got := f.copies(); len(got) != 4 {
		t.Fatalf("Copy buttons: %d, want 4 (the agent command, then the connection's URL, username, password)", len(got))
	}
	test.Tap(f.w.pane.urlCopy)
	if got := f.app.Clipboard().Content(); got != "http://127.0.0.1:8080/" {
		t.Errorf("URL Copy: clipboard = %q", got)
	}
	test.Tap(f.w.pane.userCopy)
	if got := f.app.Clipboard().Content(); got != "alice@example.org" {
		t.Errorf("username Copy: clipboard = %q", got)
	}
	f.w.Show("b2")
	test.Tap(f.w.pane.urlCopy)
	if got := f.app.Clipboard().Content(); got != "http://127.0.0.1:8080/dav/b2/" {
		t.Errorf("URL Copy on b2: clipboard = %q", got)
	}
	if len(f.act.got()) != 0 {
		t.Errorf("copying the URL or the username called the bridge: %v", f.act.got())
	}
}

// copies are the visible Copy buttons.
func (f *fixture) copies() []*widget.Button {
	var out []*widget.Button
	walk(f.roots(), func(o fyne.CanvasObject) {
		if b, ok := o.(*widget.Button); ok && b.Text == "Copy" {
			out = append(out, b)
		}
	})
	return out
}

// With no account, the empty pane offers the add as its main action; a
// stopped bridge's pane does not (it has nothing to add to).
func TestEmptyPaneOffersAdd(t *testing.T) {
	f := newFixture(t)
	f.w.Update(ui.View{Accounts: []ui.AccountView{}})
	f.w.Show("")
	if b := f.button("Add account"); b.Importance != widget.HighImportance {
		t.Errorf("the empty pane's Add account is not the main action")
	}
	f.tap("Add account")
	if f.w.mode != paneWizard {
		t.Fatalf("Add account did not open the wizard: %v", f.texts())
	}
	f.w.Update(ui.View{Bridge: "bridge stopped", Accounts: []ui.AccountView{}})
	f.tap("Cancel")
	if f.hasButton("Add account") {
		t.Errorf("a stopped bridge's pane offers an add: %v", f.texts())
	}
}

// An error that comes while the window is hidden (a tray line that could not
// open the browser) must not pile modal dialogs on a window nobody sees: the
// latest one is kept and shown once, at the next Show.
func TestErrorsOnAHiddenWindowShowOnceAtTheNextShow(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("")
	f.w.Hide()
	f.w.showErr(errors.New("first failure"))
	f.w.showErr(errors.New("second failure"))
	if f.w.win.Canvas().Overlays().Top() != nil {
		t.Fatal("a dialog was opened on the hidden window")
	}
	f.w.Show("")
	if !f.has("second failure") {
		t.Fatalf("the pending error is not shown at the next Show: %v", f.texts())
	}
	if f.has("first failure") {
		t.Error("an older error is shown as well")
	}
	f.tap("OK")
	if f.w.win.Canvas().Overlays().Top() != nil {
		t.Error("a second dialog is stacked behind the first")
	}
	f.w.Hide()
	f.w.Show("")
	if f.w.win.Canvas().Overlays().Top() != nil {
		t.Error("the error is shown again at a later Show")
	}
}

// A running pass shows under the account's header: a bar of its fraction,
// or a moving bar while it has no estimate, with what it does; between
// passes neither shows and the moving bar does not run.
func TestAccountPaneShowsThePassProgress(t *testing.T) {
	f := newFixture(t)
	v := twoAccounts()
	text := "Full sync (last one 32 h ago) · Personal (1/2) · 400 of 1000 events · 1 min 12 s"
	v.Accounts[0].Progress = &ui.ProgressView{Text: text, Fraction: 0.4}
	f.w.Update(v)
	f.w.Show("a1")
	p := f.w.pane
	if !f.has(text) || !f.visible(p.progBar) || f.visible(p.progWait) || p.progBar.Value != 0.4 {
		t.Errorf("known fraction: text shown %v, bar %v (value %v), moving bar %v; want the text, the bar at 0.4, no moving bar",
			f.has(text), f.visible(p.progBar), p.progBar.Value, f.visible(p.progWait))
	}

	v.Accounts[0].Progress = &ui.ProgressView{Text: "First sync · Personal (1/2) · 5 s", Fraction: -1}
	f.w.Update(v)
	if !f.has("First sync · Personal (1/2) · 5 s") || f.visible(p.progBar) || !f.visible(p.progWait) || !p.progWait.Running() {
		t.Errorf("no estimate: bar %v, moving bar %v running %v; want only the moving bar, running", f.visible(p.progBar), f.visible(p.progWait), p.progWait.Running())
	}

	if !animating(p.progWait) {
		t.Error("no estimate: the moving bar's animation does not run")
	}

	v.Accounts[0].Progress = nil
	f.w.Update(v)
	if f.visible(p.progress) || p.progWait.Running() || f.has("First sync · Personal (1/2) · 5 s") {
		t.Errorf("no pass: progress shown %v, moving bar running %v; want neither", f.visible(p.progress), p.progWait.Running())
	}
	if animating(p.progWait) {
		t.Error("no pass: the hidden moving bar still animates (and redraws the window every frame)")
	}
	v.Accounts[0].Progress = &ui.ProgressView{Text: "First sync · Personal (2/2) · 9 s", Fraction: -1}
	f.w.Update(v)
	if !animating(p.progWait) {
		t.Error("a second pass without an estimate: the moving bar does not animate again")
	}
}

// Leaving the account pane or hiding the window stops a moving bar: out of
// sight it would still redraw the window every frame, and the end of the
// pass would not reach it. Coming back draws it again.
func TestMovingBarStopsOutOfSight(t *testing.T) {
	f := newFixture(t)
	v := twoAccounts()
	v.Accounts[0].Progress = &ui.ProgressView{Text: "First sync · Personal (1/2) · 5 s", Fraction: -1}
	f.w.Update(v)
	f.w.Show("a1")
	p := f.w.pane
	if !animating(p.progWait) {
		t.Fatal("the moving bar does not animate on the account pane (the scenario needs it)")
	}
	f.w.showSettings()
	if animating(p.progWait) {
		t.Error("after leaving for Settings, the moving bar still animates")
	}
	f.w.Show("a1")
	if !animating(p.progWait) {
		t.Error("back on the account, the moving bar does not animate again")
	}
	f.w.Hide()
	if animating(p.progWait) {
		t.Error("with the window hidden, the moving bar still animates")
	}
	f.w.Update(v) // the 1 s redraws go on while hidden
	if animating(p.progWait) {
		t.Error("a redraw of the hidden window started the moving bar again")
	}
	f.w.Show("")
	if !animating(p.progWait) {
		t.Error("the window shown again: the moving bar does not animate")
	}
}

// animating reads whether the moving bar's renderer runs its animation:
// Fyne 2.8's infProgressRenderer.wasRunning, which Running() does not
// reflect (Hide clears the flag Running reads, not the animation).
func animating(b *widget.ProgressBarInfinite) bool {
	r := reflect.ValueOf(test.WidgetRenderer(b))
	if r.Kind() == reflect.Pointer {
		r = r.Elem()
	}
	f := r.FieldByName("wasRunning")
	if !f.IsValid() {
		panic("Fyne's infinite progress renderer has no wasRunning field: update animating for this Fyne version")
	}
	return f.Bool()
}

// A redraw with the same accounts keeps the sidebar's rows, updated in
// place: a click pressed before it and released after it still lands. A
// change of the accounts rebuilds them.
func TestSidebarRowsKeptAcrossRedraws(t *testing.T) {
	f := newFixture(t)
	v := twoAccounts()
	f.w.Update(v)
	btn, short := f.w.rows[0].btn, f.w.rows[0].short
	v.Accounts[0].Short, v.Accounts[0].Dot = "syncing…", ui.TraySyncing
	v.Accounts[1].Address = "robert@example.org"
	f.w.Update(v)
	if f.w.rows[0].btn != btn || f.w.rows[0].short != short {
		t.Fatal("a redraw with the same accounts rebuilt the rows")
	}
	if f.w.rows[0].short.Text != "syncing…" || f.w.rows[0].dot.FillColor != dotColor(ui.TraySyncing) || f.w.rows[1].addr.Text != "robert@example.org" {
		t.Errorf("rows not updated in place: %q, dot %v, %q", f.w.rows[0].short.Text, f.w.rows[0].dot.FillColor, f.w.rows[1].addr.Text)
	}
	test.Tap(f.w.rows[1].btn)
	if f.w.selected != "b2" || !f.w.rows[1].addr.Style.Bold || f.w.rows[0].addr.Style.Bold {
		t.Errorf("tap on a kept row: selected %q, bold %v/%v; want b2, its address bold", f.w.selected, f.w.rows[0].addr.Style.Bold, f.w.rows[1].addr.Style.Bold)
	}
	attention := v
	attention.Accounts = slices.Clone(v.Accounts)
	attention.Accounts[0].Dot = ui.TrayAttention
	f.w.Update(attention)
	if f.w.rows[0].short.ColorName != theme.ColorNameWarning {
		t.Errorf("an account needing attention: its line is %q, want the warning colour", f.w.rows[0].short.ColorName)
	}
	f.w.Update(v)
	if f.w.rows[0].short.ColorName != theme.ColorNameDisabled {
		t.Errorf("back to syncing: its line is %q, want the muted colour", f.w.rows[0].short.ColorName)
	}

	// The same number of accounts, in another order: new rows, each opening
	// its own account.
	swapped := v
	swapped.Accounts = []ui.AccountView{v.Accounts[1], v.Accounts[0]}
	f.w.Update(swapped)
	if f.w.rows[0].id != "b2" || f.w.rows[1].btn == btn {
		t.Fatalf("reordered accounts: rows %q, %q; want b2 then a1, rebuilt", f.w.rows[0].id, f.w.rows[1].id)
	}
	test.Tap(f.w.rows[1].btn)
	if f.w.selected != "a1" {
		t.Errorf("a tap on a1's row after the reorder selected %q", f.w.selected)
	}

	v.Accounts = v.Accounts[:1]
	f.w.Update(v)
	if len(f.w.rows) != 1 || f.w.rows[0].btn == btn {
		t.Errorf("an account gone: %d rows, same button %v; want 1 new row", len(f.w.rows), f.w.rows[0].btn == btn)
	}
}
