// Package desktop is the window of pcb-ui: the accounts, the CalDAV
// connection, the add-account wizard and the settings. It draws the view
// model of internal/ui and calls its actions; it holds no state of the
// bridge. It takes a fyne.App and never imports the app or driver packages,
// so it builds and tests (fyne's test driver) with CGO_ENABLED=0.
//
// Fyne's rule: a widget changes only on the main goroutine. Everything that
// can block (every Actions call, every Wizard call, Settings that opens
// something) runs in a goroutine, and its result is applied with fyne.Do.
package desktop

import (
	"context"
	"errors"
	"image/color"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/ui"
)

// Settings is what the window's settings ask of the application (restart and
// the doctor report are ui.Actions).
type Settings interface {
	Autostart() bool
	SetAutostart(on bool) error
	Level() slog.Level
	// SetLevel changes the log level of this run only.
	SetLevel(l slog.Level)
	OpenLogs() error
	OpenConfig() error
	// UpdateCheck is the "Check for updates" switch (update.json).
	UpdateCheck() bool
	SetUpdateCheck(on bool) error
	// LegacyMCP is the "Legacy MCP clients" switch (pcb mcp legacy).
	LegacyMCP() bool
	SetLegacyMCP(on bool) error
	// CrashReports is the "Send crash reports" switch: on is always send,
	// off is ask. available is false in a build without a report address,
	// which shows no switch. setBy names the environment variable that sets
	// the mode in force, which the switch then shows but cannot change ("":
	// none).
	CrashReports() (on, available bool, setBy string)
	SetCrashReports(on bool) error
}

// WizardModel is the add-account flow the window draws: *ui.Wizard.
type WizardModel interface {
	Step() ui.Step
	Err() *exitcode.Error
	CaptchaURL() string
	// Account is the local ID of the account the flow logs in (empty before
	// Submit).
	Account() string
	Submit(ctx context.Context, address string, password []byte) error
	SubmitTOTP(ctx context.Context, code string) error
	// SubmitMailboxPassword keeps no copy of password: the caller wipes it.
	SubmitMailboxPassword(ctx context.Context, password []byte) error
	CaptchaSolved(ctx context.Context) error
	// CaptchaWait is how long the CAPTCHA retry waits before it reaches
	// Proton (0: none).
	CaptchaWait() time.Duration
	Done() (ui.AccountView, string)
	Cancel()
}

var _ WizardModel = (*ui.Wizard)(nil)

const mask = "••••••••"

type paneKind int

const (
	paneEmpty paneKind = iota
	paneAccount
	paneWizard
	paneSettings
)

// row is an account in the sidebar: its avatar, address and status line
// over a flat button that takes the tap, and the selection's highlight.
type row struct {
	id          string
	btn         *widget.Button
	av          *avatar
	dot         *canvas.Circle
	initial     *canvas.Text
	addr, short *textLine
	sel         *panel
}

// Window is the pcb-ui window. Every method runs on the main goroutine.
type Window struct {
	act       ui.Actions
	set       Settings
	newWizard func() WizardModel
	open      func(u *url.URL) error
	app       fyne.App
	win       fyne.Window

	view     ui.View
	visible  bool
	mode     paneKind
	selected string // the account of the account pane

	banner     *widget.Label
	bannerBox  fyne.CanvasObject
	upd        *updatePanel
	reports    ReportsModel // nil: no crash reports in this build
	repPanel   *reportPanel
	askPending bool          // AskReports waits for the window to be shown
	notice     *widget.Label // the one-time no-tray line
	rows       []row
	rowBox     *fyne.Container
	right      *fyne.Container
	addBtn     *widget.Button // the sidebar's +
	gear       *widget.Button
	listen     *textLine // under Settings: where the bridge listens

	pane     *accountPane
	wiz      *wizardPane
	wizard   WizardModel // the flow in progress, nil when none
	settings *settingsPane

	// pendingErr is the last error that came while the window was hidden.
	pendingErr error

	// noTrayText is the one-time no-tray line (NoTrayLine by default).
	noTrayText string

	// quitOnClose, when set (no tray host: Attach), is what closing the
	// window runs instead of hiding it.
	quitOnClose func()

	wg sync.WaitGroup // goroutines in flight (tests wait on it)
	// dispatch runs a function on the main goroutine: fyne.Do. Tests
	// replace it by a queue they drain themselves (fyne's test driver runs
	// fyne.Do's function on the calling goroutine, which is not the thread
	// the test is on).
	dispatch func(func())
	tips     *tipLayer // the info icons' hover tips
	// now is the clock the activity's dates are drawn against (tests set it).
	now func() time.Time
}

// NewWindow builds the window, hidden. newWizard starts a fresh add-account
// flow; open opens a URL in the browser.
func NewWindow(a fyne.App, act ui.Actions, set Settings, newWizard func() WizardModel, open func(u *url.URL) error) *Window {
	w := &Window{app: a, act: act, set: set, newWizard: newWizard, open: open, view: ui.View{Accounts: []ui.AccountView{}}, dispatch: fyne.Do, now: time.Now}
	a.Settings().SetTheme(Theme())
	w.win = a.NewWindow("pcb")
	w.banner = widget.NewLabel("")
	w.banner.Wrapping = fyne.TextWrapWord
	w.bannerBox = alertBox(w.banner)
	w.bannerBox.Hide()
	w.upd = newUpdatePanel(w)
	w.repPanel = newReportPanel(w)
	w.notice = widget.NewLabel("")
	w.notice.Wrapping = fyne.TextWrapWord
	w.notice.Importance = widget.LowImportance
	w.notice.Hide()
	w.tips = newTipLayer()
	w.rowBox = vbox(2)
	w.pane = newAccountPane(w)
	w.wiz = &wizardPane{w: w}
	w.settings = newSettingsPane(w)
	w.right = container.NewStack(emptyPane("Add an account to start.", func() { w.openWizard("") }))

	w.addBtn = widget.NewButtonWithIcon("", theme.ContentAddIcon(), func() { w.openWizard("") })
	w.addBtn.Importance = widget.LowImportance
	w.gear = widget.NewButtonWithIcon("Settings", theme.SettingsIcon(), w.openSettings)
	w.gear.Alignment = widget.ButtonAlignLeading
	w.gear.Importance = widget.LowImportance
	w.listen = newTextLine("", theme.ColorNameDisabled, theme.SizeNameCaptionText, fyne.TextStyle{})
	w.listen.Truncate = true
	header := pad(0, 6, 6, 0, container.NewBorder(nil, nil, nil, w.addBtn,
		newTextLine("Accounts", theme.ColorNameForeground, theme.SizeNameSubHeadingText, fyne.TextStyle{Bold: true})))
	footer := vbox(4, widget.NewSeparator(), w.gear, pad(0, 0, 12, 0, w.listen))
	sidebar := fixedWidth(250, newPanel(pad(14, 12, 10, 10, container.NewBorder(header, footer, nil, nil, container.NewVScroll(w.rowBox))), colorCard, "", 0, 0, 0))
	top := pad(16, 0, 28, 28, vbox(8, w.bannerBox, w.upd.box, w.repPanel.box, w.notice))
	main := container.NewBorder(top, nil, nil, nil, w.right)
	w.win.SetContent(container.NewStack(container.NewBorder(nil, nil, container.NewBorder(nil, nil, nil, widget.NewSeparator(), sidebar), nil, main), w.tips.box))
	w.win.SetPadded(false) // the sidebar runs to the window's edges
	w.win.Resize(fyne.NewSize(880, 620))
	w.win.SetCloseIntercept(w.onClose)
	return w
}

// async runs work off the main goroutine, then done on it.
func (w *Window) async(work, done func()) {
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		work()
		w.dispatch(done)
	}()
}

// busy is the waiting state of a screen: its controls are disabled and a
// label says what runs.
type busy struct {
	label *widget.Label
	ctrls []fyne.Disableable
	on    bool
	// abort ends the context of the call in flight (nil when none runs).
	abort context.CancelFunc
}

func newBusy(ctrls ...fyne.Disableable) *busy {
	l := widget.NewLabel("")
	l.Hide()
	return &busy{label: l, ctrls: ctrls}
}

func (b *busy) set(on bool, text string) {
	b.on = on
	b.label.SetText(text)
	if on {
		b.label.Show()
	} else {
		b.label.Hide()
	}
	for _, c := range b.ctrls {
		if on {
			c.Disable()
		} else {
			c.Enable()
		}
	}
}

// run calls work off the main goroutine while b shows text, then done with
// its error on the main one. A second call while one runs is ignored.
func (w *Window) run(b *busy, text string, work func(ctx context.Context) error, done func(err error)) {
	if b.on {
		return
	}
	b.set(true, text)
	ctx, abort := context.WithCancel(context.Background())
	b.abort = abort
	var err error
	w.async(func() { err = work(ctx) }, func() {
		abort()
		b.abort = nil
		b.set(false, "")
		done(err)
	})
}

// showErr tells the person what failed and what to do about it. On a hidden
// window the error waits (the latest only) for the next Show, instead of
// stacking dialogs nobody sees.
func (w *Window) showErr(err error) {
	if !w.visible {
		w.pendingErr = err
		return
	}
	msg := err.Error()
	var ee *exitcode.Error
	if errors.As(err, &ee) && ee.Hint != "" {
		msg += "\n" + ee.Hint
	}
	dialog.NewCustom("Something went wrong", "OK", wrapped(msg), w.win).Show()
}

// inform tells the person text after an action that worked, under title;
// "" opens nothing.
func (w *Window) inform(title, text string) {
	if text == "" {
		return
	}
	dialog.NewCustom(title, "OK", wrapped(text), w.win).Show()
}

func wrapped(text string) *widget.Label {
	l := widget.NewLabel(text)
	l.Wrapping = fyne.TextWrapWord
	return l
}

// confirm asks, and calls yes when the person agrees.
func (w *Window) confirm(title, text, yes string, do func()) {
	w.confirmContent(title, wrapped(text), yes, do)
}

// confirmContent is confirm with the content given, not just text: a dialog
// that asks for a value holds an entry next to its explanation.
func (w *Window) confirmContent(title string, content fyne.CanvasObject, yes string, do func()) {
	dialog.NewCustomConfirm(title, yes, "Cancel", content, func(ok bool) {
		if ok {
			do()
		}
	}, w.win).Show()
}

// dotColor is the colour of an account's dot.
func dotColor(s ui.TrayState) color.Color {
	switch s {
	case ui.TrayAttention:
		return color.NRGBA{R: 0xd9, G: 0x77, B: 0x06, A: 0xff}
	case ui.TraySyncing:
		return color.NRGBA{R: 0x3b, G: 0x82, B: 0xf6, A: 0xff}
	case ui.TrayOK: // nothing to add: the return below is the OK state
	}
	return color.NRGBA{R: 0x1f, G: 0x9d, B: 0x55, A: 0xff}
}

// Update draws a new view (call it through fyne.Do from another goroutine).
// What the person is doing, a wizard or a shown password, is kept.
func (w *Window) Update(v ui.View) {
	w.view = v
	var lines []string
	if v.Bridge != "" {
		lines = append(lines, v.Bridge)
	}
	for _, a := range v.Alerts {
		lines = append(lines, a.Message+" — "+a.Fix)
	}
	w.banner.SetText(strings.Join(lines, "\n"))
	if len(lines) == 0 {
		w.bannerBox.Hide()
	} else {
		w.bannerBox.Show()
	}
	if v.Listener != nil {
		w.listen.SetText("Listening on " + v.Listener.Addr)
	} else {
		w.listen.SetText("Not listening")
	}
	w.drawRows()
	switch w.mode {
	case paneAccount:
		if av, ok := w.account(w.selected); ok {
			w.pane.setAccount(av)
		} else {
			w.showDefault()
		}
	case paneEmpty:
		w.showDefault()
	case paneSettings:
		w.settings.setListener(v.Listener)
	case paneWizard: // keeps what the person is doing
	}
}

func (w *Window) account(id string) (ui.AccountView, bool) {
	for _, a := range w.view.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return ui.AccountView{}, false
}

// drawRows draws the sidebar's rows. When the accounts are the same, in
// the same order, the rows are updated in place: the window redraws every
// second while a pass runs, and new buttons would lose a click pressed
// before a redraw and released after it, the hover and the focus.
func (w *Window) drawRows() {
	if !w.sameRows() {
		w.buildRows()
	}
	for i, a := range w.view.Accounts {
		r := &w.rows[i]
		name := a.Address
		if name == "" {
			name = a.ID
		}
		selected := w.mode == paneAccount && a.ID == w.selected
		r.av.set(initialOf(name), a.SignedIn)
		r.addr.Text, r.addr.Style = name, fyne.TextStyle{Bold: selected}
		r.addr.Refresh()
		r.short.Text, r.short.ColorName = a.Short, theme.ColorNameDisabled
		if a.Dot == ui.TrayAttention {
			r.short.ColorName = theme.ColorNameWarning
		}
		r.short.Refresh()
		r.dot.FillColor = dotColor(a.Dot)
		r.dot.Refresh()
		if selected {
			r.sel.Show()
		} else {
			r.sel.Hide()
		}
	}
	w.gear.Importance = widget.LowImportance
	if w.mode == paneSettings {
		w.gear.Importance = widget.MediumImportance
	}
	w.gear.Refresh()
}

// sameRows reports whether the rows drawn are the view's accounts, in order.
func (w *Window) sameRows() bool {
	if len(w.rows) != len(w.view.Accounts) {
		return false
	}
	for i, a := range w.view.Accounts {
		if w.rows[i].id != a.ID {
			return false
		}
	}
	return true
}

// buildRows makes a row per account of the view; drawRows fills them.
func (w *Window) buildRows() {
	w.rows = w.rows[:0]
	objs := make([]fyne.CanvasObject, 0, len(w.view.Accounts))
	for _, a := range w.view.Accounts {
		id := a.ID
		av := newAvatar()
		addr := newTextLine("", theme.ColorNameForeground, theme.SizeNameText, fyne.TextStyle{})
		addr.Truncate = true
		short := newTextLine("", theme.ColorNameDisabled, theme.SizeNameCaptionText, fyne.TextStyle{})
		short.Truncate = true
		d, dotObj := dot(dotColor(a.Dot), 7)
		status := container.NewBorder(nil, nil, dotObj, nil, short)
		text := container.NewVBox(layout.NewSpacer(), vbox(2, addr, status), layout.NewSpacer())
		content := pad(6, 6, 8, 8, container.NewBorder(nil, nil, av, nil, pad(0, 0, 6, 0, text)))
		sel := newPanel(nil, colorSelected, "", 10, 0, 0)
		btn := widget.NewButton("", func() { w.selectAccount(id) })
		btn.Importance = widget.LowImportance
		w.rows = append(w.rows, row{id: id, btn: btn, av: av, dot: d, initial: av.text, addr: addr, short: short, sel: sel})
		objs = append(objs, container.NewStack(sel, btn, content))
	}
	w.rowBox.Objects = objs
	w.rowBox.Refresh()
}

// initialOf is the avatar's letter: the first of name, upper case.
func initialOf(name string) string {
	for _, r := range name {
		return strings.ToUpper(string(r))
	}
	return "?"
}

// emptyPane is the right pane's message when there is no account to show,
// with the add as its main action when add is set.
func emptyPane(text string, add func()) fyne.CanvasObject {
	l := wrapped(text)
	l.Alignment = fyne.TextAlignCenter
	l.Importance = widget.LowImportance
	objs := []fyne.CanvasObject{l}
	if add != nil {
		b := widget.NewButtonWithIcon("Add account", theme.ContentAddIcon(), add)
		b.Importance = widget.HighImportance
		objs = append(objs, container.NewCenter(b))
	}
	return container.NewCenter(fixedWidth(360, vbox(8, objs...)))
}

func (w *Window) setRight(o fyne.CanvasObject) {
	w.right.Objects = []fyne.CanvasObject{o}
	w.right.Refresh()
}

// leave runs what changing pane means for the pane being left: a shown
// password hides, a wizard in progress is cancelled (off the main goroutine:
// Cancel waits for a call in flight).
func (w *Window) leave(next paneKind) {
	w.pane.pw.hide()
	w.pane.showProgress(nil) // a moving bar out of sight would still animate; setAccount draws it again
	if next != paneWizard {
		w.closeWizard()
	}
}

// closeWizard drops the wizard in progress. Unless it finished, it is
// cancelled, which drops the login the Hub holds for it.
func (w *Window) closeWizard() {
	m := w.wizard
	if m == nil {
		return
	}
	w.wizard = nil
	w.wiz.abortCall()
	w.wiz.reset()
	if m.Step() == ui.StepDone {
		return
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		m.Cancel()
	}()
}

// showDefault shows the selected account, else the first, else nothing.
func (w *Window) showDefault() {
	if _, ok := w.account(w.selected); ok {
		w.selectAccount(w.selected)
	} else if len(w.view.Accounts) > 0 {
		w.selectAccount(w.view.Accounts[0].ID)
	} else {
		w.leave(paneEmpty)
		w.mode, w.selected = paneEmpty, ""
		if w.view.Bridge != "" {
			// A stopped bridge has no accounts to show, not none to have.
			w.setRight(emptyPane(stoppedPane, nil))
		} else {
			w.setRight(emptyPane("Add an account to start.", func() { w.openWizard("") }))
		}
	}
}

// stoppedPane is the right pane while the bridge is stopped (the banner says
// why).
const stoppedPane = "The bridge is stopped. Fix what the banner above says, then Settings → Restart bridge."

// waiting is true while the wizard waits for the person mid-login (the 2FA
// code, the mailbox password or the CAPTCHA) or a call of it runs (a Sign in
// in flight, review M5): leaving it would cancel the login, and Cancel
// removes the account an add created.
func (w *Window) waiting() bool {
	if w.mode != paneWizard || w.wizard == nil {
		return false
	}
	s := w.wizard.Step()
	return s == ui.StepTOTP || s == ui.StepMailboxPassword || s == ui.StepCaptcha || w.wiz.inFlight()
}

// confirmLeaving runs next, after asking when a waiting wizard would be
// cancelled by it: its login, a solved CAPTCHA and the account a first login
// created are lost with it.
func (w *Window) confirmLeaving(next func()) {
	if !w.waiting() {
		next()
		return
	}
	w.confirm("Abandon this login?",
		"The login in progress is cancelled and has to be started again; a verification you solved is lost.",
		"Abandon", next)
}

func (w *Window) selectAccount(id string) {
	if _, ok := w.account(id); !ok {
		return
	}
	if w.waiting() && id == w.wizard.Account() {
		return // the add's own row: its wizard is the place for it
	}
	w.confirmLeaving(func() { w.showAccount(id) })
}

func (w *Window) showAccount(id string) {
	av, ok := w.account(id)
	if !ok {
		return
	}
	w.leave(paneAccount)
	w.mode, w.selected = paneAccount, id
	w.pane.setAccount(av)
	w.setRight(w.pane.root)
	w.drawRows()
}

func (w *Window) openSettings() { w.confirmLeaving(w.showSettings) }

func (w *Window) showSettings() {
	w.leave(paneSettings)
	w.mode = paneSettings
	w.settings.open(w.view.Listener)
	w.setRight(w.settings.root)
	w.drawRows()
}

func (w *Window) openWizard(address string) {
	w.confirmLeaving(func() { w.startWizard(address) })
}

func (w *Window) startWizard(address string) {
	w.leave(paneWizard)
	w.closeWizard() // a flow still in progress is cancelled, a shown password hides
	w.mode = paneWizard
	w.wizard = w.newWizard()
	w.wiz.start(address)
	w.setRight(w.wiz.root)
	w.wiz.render() // once in the window: the first field can take the focus
	w.drawRows()
}

// ShowLogin shows the window on the add-account wizard with username filled
// in (an agent's login tool, pcb-ui being the daemon). A login the person
// is in the middle of (a Sign in in flight, 2FA, mailbox password, CAPTCHA, the Done screen)
// is kept: the window only comes to the front. Call it on the main
// goroutine.
func (w *Window) ShowLogin(username string) {
	if !w.waiting() && (w.mode != paneWizard || w.wizard == nil || w.wizard.Step() == ui.StepCredentials) {
		w.openWizard(username)
	}
	w.reveal()
}

// reveal shows the window, with the error that came while it was hidden
// and the crash reports waiting to be asked about.
func (w *Window) reveal() {
	w.visible = true
	w.win.Show()
	if av, ok := w.account(w.selected); ok && w.mode == paneAccount {
		w.pane.showProgress(av.Progress) // its moving bar waited for the window
	}
	w.win.RequestFocus()
	if err := w.pendingErr; err != nil {
		w.pendingErr = nil
		w.showErr(err)
	}
	if w.reports != nil {
		w.presentReports()
	}
}

// Show shows the window, on account when it names one the window knows. A
// wizard waiting for the person (2FA, mailbox password, CAPTCHA) is kept: a notification click
// or a tray line must not drop the login it holds (live 2026-11-13, F2).
func (w *Window) Show(account string) {
	switch {
	case w.waiting():
		// keep the wizard; the window only comes to the front
	case account != "":
		w.selectAccount(account)
	case w.mode == paneEmpty || w.mode == paneAccount:
		w.showDefault()
	}
	w.reveal()
}

// onClose is what closing the window does: it hides (the app keeps running
// in the tray), or quits when there is no tray to come back from (R14).
func (w *Window) onClose() {
	if w.quitOnClose != nil && w.waiting() {
		// Quitting drops the login the wizard waits on: ask first.
		w.confirm("Abandon this login?",
			"Closing the window quits pcb-ui, and the login in progress is lost; a verification you solved is lost with it.",
			"Quit", func() { w.Hide(); w.quitOnClose() })
		return
	}
	w.Hide() // at once: the quit's drain may take a few seconds
	if w.quitOnClose != nil {
		w.quitOnClose()
	}
}

// Hide hides the window: a shown password hides and a wizard in progress is
// cancelled (nothing lingers in a window nobody sees), unless it waits for
// the person (see waiting): that one survives the hide, as it survives Show,
// so the person comes back to the CAPTCHA they solved.
func (w *Window) Hide() {
	w.visible = false
	w.win.Hide()
	w.pane.pw.hide()
	w.pane.showProgress(nil) // no animation for a hidden window; reveal draws it again
	if w.mode == paneWizard && !w.waiting() {
		w.closeWizard()
		w.showDefault()
	}
}
