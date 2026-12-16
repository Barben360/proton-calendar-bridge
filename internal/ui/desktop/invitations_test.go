package desktop

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/ui"
)

func boolPtr(b bool) *bool { return &b }

// The Invitations block shows Proton's own setting, read only: a badge and a
// sentence per state, and nothing to press (pcb never changes it).
func TestInvitationsRowStates(t *testing.T) {
	cases := []struct {
		name  string
		set   *bool
		badge string
		hint  string
	}{
		{"on", boolPtr(true), "On (Proton)", "Proton's own setting: invitations and their updates reach your calendar without you opening the email. Change it in Proton Mail's settings."},
		{"off", boolPtr(false), "Off (Proton)", "Invitations reach your calendar only once you answer them in Proton Mail."},
		{"unknown", nil, "Unknown", "Proton's own setting, read at the next sync."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			v := twoAccounts()
			v.Accounts[0].ProtonAddsInvitations = c.set
			f.w.Update(v)
			f.w.Show("")
			p := f.w.pane
			if !f.visible(p.invProton) {
				t.Fatal("Proton's setting is not shown for a signed-in account")
			}
			var texts []string
			walk(p.invProton, func(o fyne.CanvasObject) {
				switch v := o.(type) {
				case *widget.Button, *widget.Check, *toggle, *widget.Select:
					t.Errorf("the Invitations block holds a control: %T", v)
				case *textLine:
					texts = append(texts, v.Text)
				case *widget.Label:
					texts = append(texts, v.Text)
				}
			})
			want := []string{"Proton adds invitations to your calendar", c.badge, c.hint}
			if len(texts) != len(want) {
				t.Fatalf("block texts = %q, want %q", texts, want)
			}
			for i := range want {
				if texts[i] != want[i] {
					t.Errorf("text %d = %q, want %q", i, texts[i], want[i])
				}
			}
		})
	}
}

// Proton's setting is read once signed in; the answers switch stays, to say
// why it cannot be used.
func TestInvitationsHiddenWhileNotReady(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("")
	f.w.pane.setAccount(ui.AccountView{ID: "b2", Address: "bob@example.org", SignedIn: false})
	if f.visible(f.w.pane.invProton) {
		t.Error("Proton's setting is shown for an account that is not signed in")
	}
	if !f.visible(f.w.pane.answers) {
		t.Error("the answers switch is not shown for an account that is not signed in")
	}
}

const answersLabel = "Answer invitations from my calendar apps"

// answersFixture shows alice with her answers settings set by set.
func answersFixture(t *testing.T, set func(*ui.AccountView)) *fixture {
	t.Helper()
	f := newFixture(t)
	f.w.now = func() time.Time { return time.Date(2026, 12, 9, 15, 0, 0, 0, time.Local) }
	v := twoAccounts()
	v.Accounts[0].AnswersFrom = "alice@example.org"
	set(&v.Accounts[0])
	f.w.Update(v)
	f.w.Show("a1")
	return f
}

// hasLine tells whether a label or line shows exactly text.
func (f *fixture) hasLine(text string) bool { return slices.Contains(f.texts(), text) }

// The row's switch, its enabled flag and its sub-line, in each state.
func TestAnswersRowStates(t *testing.T) {
	// The reply leaves from the address invited, an alias included: the
	// account's is only the usual one.
	const sent = "Your accept, maybe or decline in your calendar app, or through an agent, is emailed to the organizer from the address you were invited on (usually alice@example.org)."
	cases := []struct {
		name    string
		set     func(*ui.AccountView)
		on      bool
		enabled bool
		line    string
	}{
		{"off", func(a *ui.AccountView) { a.MailAvailable = boolPtr(true) }, false, true, sent},
		{"on", func(a *ui.AccountView) { a.Answers, a.MailAvailable = true, boolPtr(true) }, true, true, sent},
		{"mail not known yet", func(a *ui.AccountView) {}, false, true, sent},
		{"signed out", func(a *ui.AccountView) { a.SignedIn = false }, false, false, "Sign in to answer invitations from your calendar apps."},
		// Signed out while on (a session that expired): the switch shows on,
		// nothing is sent, and it can be turned off.
		{"signed out while on", func(a *ui.AccountView) { a.SignedIn, a.Answers = false, true }, true, true,
			"Signed out: answers are not sent until you sign in again."},
		{"no mail", func(a *ui.AccountView) { a.MailAvailable = boolPtr(false) }, false, false, "Proton does not let pcb send email for this account."},
		// Mail lost while on: it must stay possible to turn it off.
		{"mail lost while on", func(a *ui.AccountView) { a.Answers, a.MailAvailable = true, boolPtr(false) }, true, true,
			"Proton no longer lets pcb send email for this account: answers are not sent until it does."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := answersFixture(t, c.set)
			sw := f.toggle(answersLabel)
			if sw.On != c.on || sw.Disabled() == c.enabled {
				t.Errorf("switch on=%v enabled=%v, want on=%v enabled=%v", sw.On, !sw.Disabled(), c.on, c.enabled)
			}
			if !f.hasLine(c.line) {
				t.Errorf("no sub-line %q in %q", c.line, f.texts())
			}
		})
	}
}

// A switch disabled for its reason stays disabled after a call ends: the
// window enables its controls again then.
func TestAnswersSwitchStaysDisabledAfterABusyCall(t *testing.T) {
	f := answersFixture(t, func(a *ui.AccountView) { a.MailAvailable = boolPtr(false) })
	f.tap("Sign out") // any call of the pane: its controls go busy and come back
	if !f.toggle(answersLabel).Disabled() {
		t.Error("the answers switch is enabled again although Proton does not let pcb send email")
	}
}

// A tap calls SetAnswers; a failure puts the switch back and shows why.
func TestBridgeSetAnswersError(t *testing.T) {
	f := answersFixture(t, func(a *ui.AccountView) { a.MailAvailable = boolPtr(true) })
	const msg = "Proton does not let pcb send email for this account"
	f.act.err = &exitcode.Error{Code: exitcode.MustAct, Err: errors.New(msg), Hint: "answering invitations stays off"}
	test.Tap(f.toggle(answersLabel))
	f.wait()
	if f.w.pane.answers.On {
		t.Error("the switch stayed on after the call failed")
	}
	if !f.has(msg) {
		t.Errorf("the failure is not shown: %v", f.texts())
	}
	f.tap("OK")
	f.act.err = nil
	test.Tap(f.toggle(answersLabel))
	f.wait()
	if got := f.act.got(); !slices.Equal(got, []string{"answers a1 on", "answers a1 on"}) {
		t.Fatalf("calls = %v", got)
	}
	if !f.w.pane.answers.On {
		t.Error("the switch is off after a call that worked")
	}
}

// Turned off with unfinished answers that cannot be ended, the switch is
// off: the window says what failed and shows it off.
func TestAnswersSwitchShowsOffAfterAnOffThatFailed(t *testing.T) {
	f := answersFixture(t, func(a *ui.AccountView) { a.Answers = true })
	f.act.err, f.act.done = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("the answers switch is off, but unfinished answers could not be ended"), Hint: "turn it off again"}, true
	test.Tap(f.toggle(answersLabel))
	f.wait()
	if f.w.pane.answers.On {
		t.Error("the switch shows on although it is off")
	}
	if !f.has("the answers switch is off, but unfinished answers could not be ended") {
		t.Errorf("the failure is not shown: %v", f.texts())
	}
}

const (
	aliasesLabel = "Add invitations sent to my SimpleLogin aliases"
	aliasesLine  = "pcb reads the calendar emails SimpleLogin forwards to you, and no other, to add these events and keep them up to date."
)

// The aliases switch stands between Proton's own setting and the answers
// switch, with its sub-line. A tap calls SetAliases for the account shown; a
// refusal puts the switch back and shows why.
func TestAliasesToggle(t *testing.T) {
	f := answersFixture(t, func(a *ui.AccountView) { a.MailAvailable = boolPtr(true) })
	sw := f.toggle(aliasesLabel)
	if sw.On || sw.Disabled() {
		t.Fatalf("switch on=%v disabled=%v, want off and usable", sw.On, sw.Disabled())
	}
	texts := f.texts()
	order := []int{slices.Index(texts, "Proton adds invitations to your calendar"), slices.Index(texts, aliasesLabel), slices.Index(texts, aliasesLine), slices.Index(texts, answersLabel)}
	if order[0] < 0 || !slices.IsSorted(order) {
		t.Errorf("Proton's setting, the switch, its sub-line and the answers switch are at %v in %q", order, texts)
	}

	const msg = "Proton does not let pcb read email for this account"
	f.act.err = &exitcode.Error{Code: exitcode.MustAct, Err: errors.New(msg), Hint: "invitations sent to your aliases stay off"}
	test.Tap(sw)
	f.wait()
	if sw.On {
		t.Error("the switch stayed on after a refusal")
	}
	if !f.has(msg) {
		t.Errorf("the refusal is not shown: %v", f.texts())
	}
	f.tap("OK")

	f.act.err = nil
	test.Tap(sw)
	f.wait()
	if !sw.On {
		t.Error("the switch is off after a call that worked")
	}
	test.Tap(sw)
	f.wait()
	if sw.On {
		t.Error("the switch is on after it was turned off")
	}
	if got, want := f.act.got(), []string{"aliases a1 on", "aliases a1 on", "aliases a1 off"}; !slices.Equal(got, want) {
		t.Errorf("calls = %v, want %v", got, want)
	}
}

// Nothing changes when turning it off is refused: the switch still shows on,
// with the reason.
func TestAliasesToggleStaysOnAfterARefusedOff(t *testing.T) {
	f := answersFixture(t, func(a *ui.AccountView) { a.Aliases = true })
	const msg = "the login state file cannot be written"
	f.act.err = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New(msg), Hint: "check the disk"}
	sw := f.toggle(aliasesLabel)
	test.Tap(sw)
	f.wait()
	if got := f.act.got(); !slices.Equal(got, []string{"aliases a1 off"}) {
		t.Fatalf("calls = %v, want one to turn it off", got)
	}
	if !sw.On || sw.Disabled() {
		t.Errorf("switch on=%v disabled=%v, want on and usable", sw.On, sw.Disabled())
	}
	if !f.has(msg) {
		t.Errorf("the refusal is not shown: %v", f.texts())
	}
}

// Signed out, the switch cannot be turned on, whatever call of the pane ends;
// on (a session that expired), it stays usable and a tap turns it off.
func TestAliasesToggleSignedOut(t *testing.T) {
	f := answersFixture(t, func(a *ui.AccountView) { a.SignedIn = false })
	if sw := f.toggle(aliasesLabel); sw.On || !sw.Disabled() {
		t.Errorf("off: switch on=%v disabled=%v, want off and disabled", sw.On, sw.Disabled())
	}
	if line := "Sign in to add the invitations sent to your aliases."; !f.hasLine(line) {
		t.Errorf("off: no sub-line %q in %q", line, f.texts())
	}
	test.Tap(f.toggle("CalDAV")) // the pane's controls go busy and come back
	f.wait()
	if !f.toggle(aliasesLabel).Disabled() {
		t.Error("the switch is enabled again after another call")
	}

	f = answersFixture(t, func(a *ui.AccountView) { a.SignedIn, a.Aliases = false, true })
	sw := f.toggle(aliasesLabel)
	if !sw.On || sw.Disabled() {
		t.Fatalf("on: switch on=%v disabled=%v, want on and usable", sw.On, sw.Disabled())
	}
	if line := "Signed out: these events are not kept up to date until you sign in again."; !f.hasLine(line) {
		t.Errorf("on: no sub-line %q in %q", line, f.texts())
	}
	test.Tap(sw)
	f.wait()
	if got := f.act.got(); sw.On || !slices.Equal(got, []string{"aliases a1 off"}) {
		t.Errorf("turned off: switch on=%v, calls %v", sw.On, got)
	}
}

// Without mail at Proton the switch cannot be turned on; on, it can still be
// turned off. Each says so, and a setting not read yet stops nothing.
func TestAliasesToggleWithoutMail(t *testing.T) {
	for _, c := range []struct {
		name   string
		on     bool
		mail   *bool
		usable bool
		line   string
	}{
		{"off", false, boolPtr(false), false, "Proton does not let pcb read email for this account."},
		{"lost while on", true, boolPtr(false), true, "Proton no longer lets pcb read email for this account: these events are not kept up to date until it does."},
		{"not known yet", false, nil, true, aliasesLine},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := answersFixture(t, func(a *ui.AccountView) { a.Aliases, a.MailAvailable = c.on, c.mail })
			if sw := f.toggle(aliasesLabel); sw.On != c.on || sw.Disabled() == c.usable {
				t.Errorf("switch on=%v usable=%v, want on=%v usable=%v", sw.On, !sw.Disabled(), c.on, c.usable)
			}
			if !f.hasLine(c.line) {
				t.Errorf("no sub-line %q in %q", c.line, f.texts())
			}
		})
	}
}

// What another program set (pcb account aliases) shows at the next view, and
// the two switches of the block do not follow each other.
func TestAliasesToggleFollowsTheAccount(t *testing.T) {
	f := answersFixture(t, func(a *ui.AccountView) { a.MailAvailable = boolPtr(true) })
	for _, on := range []bool{true, false} {
		v := twoAccounts()
		v.Accounts[0].Aliases = on
		f.w.Update(v)
		if sw := f.toggle(aliasesLabel); sw.On != on {
			t.Errorf("set to %v elsewhere, the switch shows %v", on, sw.On)
		}
		if f.toggle(answersLabel).On {
			t.Error("the answers switch shows on with the aliases switch")
		}
	}
	if got := f.act.got(); len(got) != 0 {
		t.Errorf("showing the switch called %v", got)
	}
}

// entries are n activity entries, newest first, one hour apart from at.
func entries(n int, at time.Time) []service.ActivityView {
	var out []service.ActivityView
	for i := range n {
		out = append(out, service.ActivityView{At: at.Add(-time.Duration(i) * time.Hour), Text: fmt.Sprintf("entry %d", i)})
	}
	return out
}

// activityLines are the lines of the RECENT ACTIVITY box, in order.
func (f *fixture) activityLines() []string {
	var out []string
	walk(f.w.pane.activity, func(o fyne.CanvasObject) {
		if l, ok := o.(*widget.Label); ok {
			out = append(out, l.Text)
		}
	})
	return out
}

func TestActivityShowsTenNewestFirst(t *testing.T) {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	f := answersFixture(t, func(a *ui.AccountView) { a.Answers, a.Activity = true, entries(12, at) })
	got := f.activityLines()
	if len(got) != 10 {
		t.Fatalf("%d lines, want 10: %q", len(got), got)
	}
	for i, l := range got {
		want := fmt.Sprintf("today %02d:00  entry %d", 12-i, i)
		if l != want {
			t.Errorf("line %d = %q, want %q", i, l, want)
		}
	}
	if f.has("entry 10") || f.has("entry 11") {
		t.Error("an entry past the tenth is shown")
	}
}

// today, a day of the week, then a date.
func TestActivityDateLabels(t *testing.T) {
	loc := time.Local
	f := answersFixture(t, func(a *ui.AccountView) {
		a.Answers = true
		a.Activity = []service.ActivityView{
			{At: time.Date(2026, 12, 9, 9, 12, 0, 0, loc), Text: "a"},
			{At: time.Date(2026, 12, 8, 23, 59, 0, 0, loc), Text: "b"},
			{At: time.Date(2026, 12, 7, 14, 3, 0, 0, loc), Text: "c"},
			{At: time.Date(2026, 12, 3, 8, 0, 0, 0, loc), Text: "d"},
			{At: time.Date(2026, 12, 2, 8, 0, 0, 0, loc), Text: "e"},
			{At: time.Date(2025, 12, 9, 8, 0, 0, 0, loc), Text: "f"},
			{At: time.Date(2026, 1, 9, 8, 0, 0, 0, loc), Text: "g"},
		}
	})
	want := []string{"today 09:12  a", "Tue 23:59  b", "Mon 14:03  c", "Thu 08:00  d", "2 Dec  e", "9 Dec 2025  f", "9 Jan  g"}
	if got := f.activityLines(); !slices.Equal(got, want) {
		t.Errorf("lines = %q, want %q", got, want)
	}
}

// The section shows while the switch is on and the log was read, or entries
// exist; a log that was not read (nil) says nothing, never "No answers yet.".
func TestActivityHiddenWhenOffAndEmpty(t *testing.T) {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	for _, c := range []struct {
		name    string
		on      bool
		entries []service.ActivityView
		shown   bool
	}{
		{"off and empty", false, nil, false},
		{"on and read empty", true, []service.ActivityView{}, true},
		{"on and not read", true, nil, false},
		{"off and not read", false, nil, false},
		{"off with entries", false, entries(1, at), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := answersFixture(t, func(a *ui.AccountView) { a.Answers, a.Activity = c.on, c.entries })
			if got := f.visible(f.w.pane.activity); got != c.shown {
				t.Errorf("RECENT ACTIVITY shown = %v, want %v", got, c.shown)
			}
			// "No answers yet." is true of a log that was read and is empty, of no other.
			if got, want := slices.Contains(f.activityLines(), "No answers yet."), c.shown && len(c.entries) == 0; got != want {
				t.Errorf("\"No answers yet.\" shown = %v, want %v (lines %q)", got, want, f.activityLines())
			}
		})
	}
}

// Another account's activity does not stay on screen.
func TestActivityFollowsTheAccount(t *testing.T) {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	f := answersFixture(t, func(a *ui.AccountView) { a.Answers, a.Activity = true, entries(2, at) })
	f.w.pane.setAccount(ui.AccountView{ID: "b2", Address: "bob@example.org"})
	if f.visible(f.w.pane.activity) || len(f.activityLines()) != 0 {
		t.Errorf("alice's activity is still shown for bob: %q", f.activityLines())
	}
}

// No control in pcb-ui acts on an event (author's rule): the only controls of
// the invitations block and of the activity are the two switches.
func TestInvitationsBlockHasNoEventButton(t *testing.T) {
	at := time.Date(2026, 12, 9, 12, 0, 0, 0, time.Local)
	f := answersFixture(t, func(a *ui.AccountView) { a.Answers, a.Activity, a.MailAvailable = true, entries(3, at), boolPtr(true) })
	var switches []string
	for _, root := range []fyne.CanvasObject{f.w.pane.invites, f.w.pane.activity} {
		walk(root, func(o fyne.CanvasObject) {
			switch c := o.(type) {
			case *toggle:
				switches = append(switches, c.Label)
			case *widget.Button, *widget.Check, *widget.Select, *widget.Entry, *widget.Hyperlink, *widget.RadioGroup:
				t.Errorf("a control in the invitations block: %T", c)
			}
		})
	}
	if !slices.Equal(switches, []string{aliasesLabel, answersLabel}) {
		t.Errorf("switches %q, want the aliases and the answers switches alone", switches)
	}
}

// A switch that stays usable (mail lost while on, so it can be turned off)
// is disabled during a call of the pane and enabled again after it.
func TestAnswersSwitchEnabledAgainAfterABusyCallWhenUsable(t *testing.T) {
	f := answersFixture(t, func(a *ui.AccountView) { a.Answers, a.MailAvailable = true, boolPtr(false) })
	f.act.block = make(chan struct{})
	test.Tap(f.button("Sign out"))
	if !f.toggle(answersLabel).Disabled() {
		t.Fatal("the switch is enabled while a call runs")
	}
	close(f.act.block)
	f.wait()
	if f.toggle(answersLabel).Disabled() {
		t.Error("the switch stays disabled after the call, so it cannot be turned off")
	}
}
