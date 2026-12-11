package desktop

import (
	"errors"
	"slices"
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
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
			if !f.visible(p.invites) {
				t.Fatal("the Invitations block is not shown for a signed-in account")
			}
			var texts []string
			walk(p.invites, func(o fyne.CanvasObject) {
				switch v := o.(type) {
				case *widget.Button, *widget.Check, *toggle, *widget.Select:
					t.Errorf("the Invitations block holds a control: %T", v)
				case *textLine:
					texts = append(texts, v.Text)
				case *widget.Label:
					texts = append(texts, v.Text)
				}
			})
			want := []string{"INVITATIONS", "Proton adds invitations to your calendar", c.badge, c.hint}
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

func TestInvitationsHiddenWhileNotReady(t *testing.T) {
	f := newFixture(t)
	f.w.Update(twoAccounts())
	f.w.Show("")
	f.w.pane.setAccount(ui.AccountView{ID: "b2", Address: "bob@example.org", SignedIn: false})
	if f.visible(f.w.pane.invites) {
		t.Error("the Invitations block is shown for an account that is not signed in")
	}
}

// The answers switch shows the account's state, a tap calls SetAnswers, a
// failure puts it back and says why, and the hint says when Proton does not
// let pcb send email.
func TestAnswersSwitchCallsSetAnswers(t *testing.T) {
	f := newFixture(t)
	v := twoAccounts()
	v.Accounts[0].Answers = false
	v.Accounts[0].MailAvailable = boolPtr(false)
	f.w.Update(v)
	f.w.Show("a1")
	const label = "Answer invitations from my calendar apps"
	sw := f.toggle(label)
	if sw.On {
		t.Fatal("the switch is on for an account with answers off")
	}
	if !f.has("Proton does not let pcb send email for this account, so answering invitations stays off.") {
		t.Errorf("no hint about mail: %v", f.texts())
	}
	f.act.err = &exitcode.Error{Code: exitcode.MustAct, Err: errors.New("Proton does not let pcb send email for this account"), Hint: "answering invitations stays off"}
	test.Tap(sw)
	f.wait()
	if f.w.pane.answers.On {
		t.Error("the switch stayed on after the call failed")
	}
	f.tap("OK")
	f.act.err = nil
	test.Tap(f.toggle(label))
	f.wait()
	if got := f.act.got(); !slices.Equal(got, []string{"answers a1 on", "answers a1 on"}) {
		t.Fatalf("calls = %v", got)
	}
}

// Turned off with unfinished answers that cannot be ended, the switch is
// off: the window says what failed and shows it off.
func TestAnswersSwitchShowsOffAfterAnOffThatFailed(t *testing.T) {
	f := newFixture(t)
	v := twoAccounts()
	v.Accounts[0].Answers = true
	f.w.Update(v)
	f.w.Show("a1")
	f.act.err, f.act.done = &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("the answers switch is off, but unfinished answers could not be ended"), Hint: "turn it off again"}, true
	test.Tap(f.toggle("Answer invitations from my calendar apps"))
	f.wait()
	if f.w.pane.answers.On {
		t.Error("the switch shows on although it is off")
	}
	if !f.has("the answers switch is off, but unfinished answers could not be ended") {
		t.Errorf("the failure is not shown: %v", f.texts())
	}
}
