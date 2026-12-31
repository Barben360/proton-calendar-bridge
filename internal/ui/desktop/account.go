package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	"github.com/Barben360/proton-calendar-bridge/internal/ctl"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/ui"
)

// pwBox is a CalDAV password, masked, with Show and Copy. The password is
// fetched at each use and held, as the label's text, only while shown: it
// hides again when the pane changes, the window hides or the wizard leaves.
type pwBox struct {
	w *Window
	b *busy
	// fetch binds, on the main goroutine, what the call needs (the account)
	// and returns the call, which runs off it.
	fetch   func() func(ctx context.Context) (string, error)
	label   *widget.Label
	showBtn *widget.Button
	copyBtn *widget.Button
	shown   bool
	gen     int // bumped by hide: a password fetched before it never shows
}

func newPwBox(w *Window) *pwBox {
	p := &pwBox{w: w, label: widget.NewLabel(mask)}
	p.label.TextStyle = fyne.TextStyle{Monospace: true}
	p.showBtn = widget.NewButtonWithIcon("Show", theme.VisibilityIcon(), p.toggle)
	p.copyBtn = widget.NewButtonWithIcon("Copy", theme.ContentCopyIcon(), p.copy)
	p.showBtn.Importance, p.copyBtn.Importance = widget.LowImportance, widget.LowImportance
	return p
}

// hide masks the password again and drops any fetch still out.
func (p *pwBox) hide() {
	p.gen++
	p.shown = false
	p.label.SetText(mask)
	p.showBtn.SetText("Show")
}

func (p *pwBox) reveal(pw string) {
	p.shown = true
	p.label.SetText(pw)
	p.showBtn.SetText("Hide")
}

func (p *pwBox) toggle() {
	if p.shown {
		p.hide()
		return
	}
	gen := p.gen
	fetch := p.fetch()
	var pw string
	p.w.run(p.b, "Working…", func(ctx context.Context) (err error) {
		pw, err = fetch(ctx)
		return err
	}, func(err error) {
		switch {
		case err != nil:
			p.w.showErr(err)
		case gen == p.gen:
			p.reveal(pw)
		}
	})
}

func (p *pwBox) copy() {
	fetch := p.fetch()
	var pw string
	p.w.run(p.b, "Working…", func(ctx context.Context) (err error) {
		pw, err = fetch(ctx)
		return err
	}, func(err error) {
		if err != nil {
			p.w.showErr(err)
			return
		}
		p.w.app.Clipboard().SetContent(pw)
	})
}

// copyOf is a Copy button that puts what l shows on the clipboard (the
// CalDAV URL or username, never a secret: the password has its pwBox),
// drawn like the password's Copy.
func (w *Window) copyOf(l *textLine) *widget.Button {
	b := widget.NewButtonWithIcon("Copy", theme.ContentCopyIcon(), func() { w.app.Clipboard().SetContent(l.Text) })
	b.Importance = widget.LowImportance
	return b
}

// accountPane is the right-hand pane of the selected account. One instance
// serves every account, so that changing account can hide the password.
type accountPane struct {
	w  *Window
	av ui.AccountView

	root               *fyne.Container
	addr, status       *widget.Label
	statusDot          *canvas.Circle
	signBtn, removeBtn *widget.Button
	caldav             *toggle
	answers            *toggle
	answersLock        *lockable // keeps the switch disabled for its reason, whatever enables the controls
	answersHint        *widget.Label
	aliases            *toggle
	aliasesLock        *lockable // as answersLock
	aliasesHint        *widget.Label
	invProton          *fyne.Container // Proton's own setting and its sentence, shown once signed in
	activity           *fyne.Container // RECENT ACTIVITY, shown while the answers switch is on or entries exist
	activityRows       *fyne.Container
	drawnActivity      []string                    // what activityRows draws
	trustGroup         *fyne.Container             // TRUSTED MEMBERS, always shown
	trustRows          *fyne.Container             // the member rows, rebuilt when the list changes
	drawnTrusted       []service.TrustedMemberView // what trustRows draws, for drawnTrustID
	drawnTrustID       string
	trustEmail         *widget.Entry // the add form: the member's address
	trustKeyFile       *widget.Entry // and the path of their armored public key
	trustAddBtn        *widget.Button
	trustFetchBtn      *widget.Button // fetch the key from Proton's key server instead of a file
	trustHint          *widget.Label
	mcp                *widget.Select  // off, read-only, read-write (mcpChoices)
	mcpSilent          bool            // setAccount is selecting: no call
	agentRow           *fyne.Container // the agent command and the mode's hint, hidden when MCP is off
	agentCopy          *widget.Button
	agentHint          *widget.Label
	invites            *fyne.Container // Proton's own invitation setting, read only
	invState           *fyne.Container // holds the setting's state, in plain text
	invHint            *widget.Label
	conn               *fyne.Container
	url, user, fp      *textLine
	urlCopy, userCopy  *widget.Button // the URL's and the username's Copy (F6)
	fpRow              *fyne.Container
	pw                 *pwBox
	newPw              *widget.Button
	progress           *fyne.Container // the running pass: a bar and what it does, hidden between passes
	progBar            *widget.ProgressBar
	progWait           *widget.ProgressBarInfinite // in place of progBar while the pass has no estimate
	progText           *widget.Label
	calGroup           *fyne.Container
	calendars          *fyne.Container
	drawnCals          []ui.CalendarView // what calendars draws, for the account drawnID
	drawnID            string
	drawnAlerts        []ctl.Alert // what alertBox draws
	alertBox           *fyne.Container
	b                  *busy
}

// keyWidth is the width of a grouped row's key column.
const keyWidth = 110

func key(s string) fyne.CanvasObject {
	return newTextLine(s, theme.ColorNameForeground, theme.SizeNameText, fyne.TextStyle{})
}

func mono(s string) *textLine {
	l := newTextLine(s, theme.ColorNameForeground, theme.SizeNameText, fyne.TextStyle{Monospace: true})
	l.Truncate = true
	return l
}

// adapterKey is a switch's name and, muted, what it is for.
func adapterKey(name, what string) fyne.CanvasObject {
	return container.NewHBox(key(name), newTextLine("· "+what, theme.ColorNameDisabled, theme.SizeNameText, fyne.TextStyle{}))
}

func newAccountPane(w *Window) *accountPane {
	p := &accountPane{w: w}
	p.addr = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	p.addr.SizeName = theme.SizeNameSubHeadingText
	p.addr.Truncation = fyne.TextTruncateEllipsis
	p.status = widget.NewLabel("")
	p.status.Importance = widget.LowImportance
	var dotObj fyne.CanvasObject
	p.statusDot, dotObj = dot(dotColor(ui.TrayOK), 8)
	p.signBtn = widget.NewButton("Sign out", p.signInOut)
	p.removeBtn = widget.NewButton("Remove", p.remove)
	p.removeBtn.Importance = widget.DangerImportance
	p.caldav = newToggle("CalDAV", p.setCalDAV)
	p.mcp = widget.NewSelect(mcpLabels(), p.setMCP)
	p.answers = newToggle("Answer invitations from my calendar apps", p.setAnswers)
	p.answersHint = wrapped("")
	p.answersHint.Importance = widget.LowImportance
	p.answersHint.SizeName = theme.SizeNameCaptionText
	p.aliases = newToggle("Add invitations sent to my SimpleLogin aliases", p.setAliases)
	p.aliasesHint = wrapped("")
	p.aliasesHint.Importance = widget.LowImportance
	p.aliasesHint.SizeName = theme.SizeNameCaptionText
	agentCmd := mono(agentCommand)
	p.agentCopy = w.copyOf(agentCmd)
	p.agentHint = wrapped("")
	p.agentHint.Importance = widget.LowImportance
	p.agentHint.SizeName = theme.SizeNameCaptionText
	p.url, p.user, p.fp = mono(""), mono(""), mono("")
	p.urlCopy, p.userCopy = w.copyOf(p.url), w.copyOf(p.user)
	p.pw = newPwBox(w)
	p.pw.fetch = func() func(context.Context) (string, error) {
		id := p.av.ID
		return func(ctx context.Context) (string, error) { return w.act.Password(ctx, id) }
	}
	p.newPw = widget.NewButtonWithIcon("New password", theme.ViewRefreshIcon(), p.newPassword)
	p.newPw.Alignment = widget.ButtonAlignLeading
	p.newPw.Importance = widget.LowImportance
	p.answersLock = &lockable{Disableable: p.answers}
	p.aliasesLock = &lockable{Disableable: p.aliases}
	p.trustRows = vbox(0)
	p.trustEmail = widget.NewEntry()
	p.trustEmail.PlaceHolder = "member@example.org"
	p.trustKeyFile = widget.NewEntry()
	p.trustKeyFile.PlaceHolder = "path to their public key file"
	p.trustAddBtn = widget.NewButton("Add", p.trustAdd)
	p.trustFetchBtn = widget.NewButton("Fetch", p.trustFetch)
	p.trustHint = wrapped("Events these members wrote can be edited like your own, unless they organised the meeting " +
		"with attendees: those stay invitations. Check the fingerprint with the member; changes take effect at the next sign-in.")
	p.trustHint.Importance = widget.LowImportance
	p.trustHint.SizeName = theme.SizeNameCaptionText
	p.trustGroup = group("TRUSTED MEMBERS",
		p.trustRows,
		divided(groupRow(key("Email"), keyWidth, p.trustEmail)),
		divided(groupRow(key("Key file"), keyWidth, p.trustKeyFile, vcenter(p.trustFetchBtn), vcenter(p.trustAddBtn))),
		pad(0, 6, 4, 8, p.trustHint),
	)
	p.b = newBusy(p.signBtn, p.removeBtn, p.caldav, p.mcp, p.aliasesLock, p.answersLock, p.newPw, p.pw.showBtn, p.pw.copyBtn,
		p.trustEmail, p.trustKeyFile, p.trustAddBtn, p.trustFetchBtn)
	p.pw.b = p.b
	p.calendars, p.alertBox = vbox(0), vbox(8)
	p.progBar, p.progWait = widget.NewProgressBar(), widget.NewProgressBarInfinite()
	p.progText = wrapped("")
	p.progText.Importance = widget.LowImportance
	p.progText.SizeName = theme.SizeNameCaptionText
	p.progress = vbox(2, container.NewStack(p.progBar, p.progWait), p.progText)
	p.showProgress(nil)

	header := container.NewBorder(nil, nil, nil, vcenter(container.NewHBox(p.signBtn, p.removeBtn)),
		vbox(0, p.addr, container.NewBorder(nil, nil, pad(0, 0, 8, 0, dotObj), nil, p.status)))
	p.agentRow = divided(vbox(0, groupRow(nil, 0, agentCmd, p.agentCopy), pad(0, 6, 4, 8, p.agentHint)))
	adapters := group("ADAPTERS",
		groupRow(adapterKey("CalDAV", "calendar apps"), 0, nil, vcenter(p.caldav)),
		divided(groupRow(adapterKey("MCP", "AI agents"), 0, nil, vcenter(p.mcp))),
		p.agentRow,
	)
	p.invState = container.NewStack()
	p.invHint = wrapped("")
	p.invHint.Importance = widget.LowImportance
	p.invHint.SizeName = theme.SizeNameCaptionText
	p.invProton = vbox(0,
		groupRow(key("Proton adds invitations to your calendar"), 0, nil, vcenter(p.invState)),
		pad(0, 6, 4, 8, p.invHint),
	)
	p.invites = group("INVITATIONS",
		p.invProton,
		divided(groupRow(key(p.aliases.Label), 0, nil, vcenter(p.aliases))),
		pad(0, 6, 4, 8, p.aliasesHint),
		divided(groupRow(key(p.answers.Label), 0, nil, vcenter(p.answers))),
		pad(0, 6, 4, 8, p.answersHint),
	)
	p.activityRows = vbox(0)
	p.activity = group("RECENT ACTIVITY", p.activityRows)
	p.fpRow = divided(groupRow(key("Fingerprint"), keyWidth, p.fp))
	p.conn = group("CALDAV CONNECTION",
		groupRow(key("Server"), keyWidth, p.url, p.urlCopy),
		divided(groupRow(key("Username"), keyWidth, p.user, p.userCopy)),
		divided(groupRow(key("Password"), keyWidth, vcenter(p.pw.label), p.pw.showBtn, p.pw.copyBtn)),
		p.fpRow,
		divided(pad(2, 2, 4, 4, p.newPw)),
	)
	p.calGroup = group("CALENDARS", p.calendars)
	body := vbox(18, header, p.b.label, p.alertBox, p.progress, adapters, p.invites, p.activity, p.trustGroup, p.conn, p.calGroup)
	p.root = container.NewStack(container.NewVScroll(pad(4, 24, 28, 28, body)))
	return p
}

// setAccount draws av. A shown password hides, and the trusted-members add
// form clears, when it is another account: one pane serves every account, so
// what was typed for one must not be submitted to another.
func (p *accountPane) setAccount(av ui.AccountView) {
	if av.ID != p.av.ID {
		p.pw.hide()
		p.trustEmail.SetText("")
		p.trustKeyFile.SetText("")
	}
	p.av = av
	p.addr.SetText(av.Address)
	last := "not synced yet"
	if av.LastSync != nil {
		last = "last sync " + av.LastSync.Local().Format("15:04:05 2 Jan")
	}
	p.status.SetText(av.Short + " · " + last)
	p.statusDot.FillColor = dotColor(av.Dot)
	p.statusDot.Refresh()
	p.showProgress(av.Progress)
	if av.SignedIn {
		p.signBtn.SetText("Sign out")
		p.signBtn.Importance = widget.MediumImportance
	} else {
		p.signBtn.SetText("Sign in")
		p.signBtn.Importance = widget.HighImportance
	}
	p.signBtn.Refresh()
	p.caldav.SetOn(av.CalDAV)
	p.mcpSilent = true
	p.mcp.SetSelected(mcpLabel(av.MCPMode))
	p.mcpSilent = false
	p.showAgentHint(av.MCPMode)
	p.showAliases(av)
	p.showAnswers(av)
	p.url.SetText(av.URL)
	p.user.SetText(av.Username)
	p.fp.SetText(av.Fingerprint)
	p.showInvitations(av)
	p.drawTrusted(av)
	if av.CalDAV {
		p.conn.Show()
	} else {
		p.conn.Hide()
	}
	if av.Fingerprint != "" {
		p.fpRow.Show()
	} else {
		p.fpRow.Hide()
	}
	p.drawCalendars(av)
	if !slices.Equal(av.Alerts, p.drawnAlerts) { // the same alerts draw the same, whatever the account
		alerts := make([]fyne.CanvasObject, 0, len(av.Alerts))
		for _, a := range av.Alerts {
			msg := widget.NewLabelWithStyle(a.Message, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
			msg.Wrapping = fyne.TextWrapWord
			fix := wrapped("Fix: " + a.Fix)
			alerts = append(alerts, alertBox(vbox(0, msg, fix)))
		}
		p.alertBox.Objects = alerts
		p.alertBox.Refresh()
		p.drawnAlerts = slices.Clone(av.Alerts)
	}
	// Whatever moved above it (the progress line, an alert, a group shown
	// or hidden), an open reason stays under its icon.
	p.root.Refresh()
	p.w.tips.follow()
}

// invitationTexts are the state and the sentence of Proton's setting: on,
// off, or unknown (nil).
func invitationTexts(on *bool) (state, hint string) {
	switch {
	case on == nil:
		return "Unknown", "Proton's own setting, read at the next sync."
	case *on:
		return "On (Proton)", "Proton's own setting: invitations and their updates reach your calendar without you opening the email. Change it in Proton Mail's settings."
	default:
		return "Off (Proton)", "Invitations reach your calendar only once you answer them in Proton Mail."
	}
}

// showInvitations draws Proton's setting, shown for a signed-in account.
func (p *accountPane) showInvitations(av ui.AccountView) {
	b, hint := invitationTexts(av.ProtonAddsInvitations)
	p.invState.Objects = []fyne.CanvasObject{newTextLine(b, theme.ColorNameForeground, theme.SizeNameText, fyne.TextStyle{})}
	p.invState.Refresh()
	p.invHint.SetText(hint)
	if av.SignedIn {
		p.invProton.Show()
	} else {
		p.invProton.Hide()
	}
}

// sameTrusted tells whether two trusted lists draw the same: nil (not read)
// and empty (read, none) draw differently, which slices.Equal alone would
// not see.
func sameTrusted(a, b []service.TrustedMemberView) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}

// groupedFingerprint spaces a fingerprint into groups of four, the shape
// fingerprints are read out and compared in. Fingerprints are hex ASCII, so
// grouping by byte is grouping by character.
func groupedFingerprint(fp string) string {
	var b strings.Builder
	for i, r := range fp {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// drawTrusted draws av's trusted members, unless the pane already shows
// these for this account: the window redraws often, and rebuilding the rows
// would drop a half-pressed click on a Remove button. The add entries are
// not rebuilt, so what the person typed survives a redraw. The fingerprint
// is shown in full, wrapped in a plain label (textLine does not wrap),
// rather than cut as mono() cuts: checking it with the member is the point
// of the list, so it keeps the foreground colour and has a Copy.
func (p *accountPane) drawTrusted(av ui.AccountView) {
	if av.ID == p.drawnTrustID && sameTrusted(av.Trusted, p.drawnTrusted) {
		return
	}
	p.drawnTrustID, p.drawnTrusted = av.ID, slices.Clone(av.Trusted)
	var rows []fyne.CanvasObject
	switch {
	case av.Trusted == nil:
		rows = append(rows, groupRow(nil, 0, newTextLine("The trusted list cannot be read; pcb trust list says why.",
			theme.ColorNameDisabled, theme.SizeNameText, fyne.TextStyle{})))
	case len(av.Trusted) == 0:
		rows = append(rows, groupRow(nil, 0, newTextLine("No trusted members.",
			theme.ColorNameDisabled, theme.SizeNameText, fyne.TextStyle{})))
	}
	for i, m := range av.Trusted {
		email, fingerprint := m.Email, m.Fingerprint // the row's buttons call for this member
		fp := widget.NewLabel(groupedFingerprint(fingerprint))
		fp.TextStyle = fyne.TextStyle{Monospace: true}
		fp.Wrapping = fyne.TextWrapWord
		copyBtn := widget.NewButtonWithIcon("Copy", theme.ContentCopyIcon(), func() {
			p.w.app.Clipboard().SetContent(fingerprint)
		})
		copyBtn.Importance = widget.LowImportance
		rm := widget.NewButton("Remove", func() { p.trustRemove(email) })
		rm.Importance = widget.LowImportance
		row := groupRow(nil, 0, vbox(2, key(m.Email), fp), vcenter(copyBtn), vcenter(rm))
		if i > 0 {
			row = divided(row)
		}
		rows = append(rows, row)
	}
	p.trustRows.Objects = rows
	p.trustRows.Refresh()
}

// trustAdd adds the member the entries name: their email, and the file their
// armored public key is read from. The service refuses a key that does not
// parse or holds private material, with the reason; the list redraws when
// the hub announces the change. A success tells the member's fingerprint, to
// check with them as pcb trust add prints it.
func (p *accountPane) trustAdd() {
	id := p.av.ID
	email := strings.TrimSpace(p.trustEmail.Text)
	path := strings.TrimSpace(p.trustKeyFile.Text)
	if email == "" || path == "" {
		p.w.showErr(&exitcode.Error{Code: exitcode.Usage,
			Err:  errors.New("the member's email and the key file are both needed"),
			Hint: "export the member's public key (Proton's web app, gpg --export) and pass its path"})
		return
	}
	var view service.TrustedMemberView
	p.w.run(p.b, "Working…", func(ctx context.Context) (err error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("cannot read the key file: %w", err)}
		}
		view, err = p.w.act.TrustAdd(ctx, id, email, string(raw))
		return err
	}, func(err error) {
		if err != nil {
			p.w.showErr(err)
			return
		}
		if p.av.ID == id { // the pane may show another account by now
			p.trustEmail.SetText("")
			p.trustKeyFile.SetText("")
		}
		p.w.inform("Trusted member", trustAddedText(view))
	})
}

// trustAddedText is the confirmation an add shows: the member, the
// fingerprint to check with them, and when the change takes effect.
func trustAddedText(v service.TrustedMemberView) string {
	return v.Email + "\nKey fingerprint: " + groupedFingerprint(v.Fingerprint) +
		"\nCheck it with the member before relying on it.\nTakes effect at the next sign-in."
}

// trustFetch fetches the member's public key from Proton's key server
// instead of reading a key file: the email entry is all it needs. The lookup
// pins nothing — Proton's server answers a nonexistent address with a
// generated key too — so it shows the fingerprint for the person to check
// with the member, and only the confirmed add pins (confirmFetched).
func (p *accountPane) trustFetch() {
	id := p.av.ID
	email := strings.TrimSpace(p.trustEmail.Text)
	if email == "" {
		p.w.showErr(&exitcode.Error{Code: exitcode.Usage,
			Err:  errors.New("the member's email is needed"),
			Hint: "pass the member's address as it appears in the shared calendar, or give their key file"})
		return
	}
	var key service.TrustedKeyView
	p.w.run(p.b, "Working…", func(ctx context.Context) (err error) {
		key, err = p.w.act.TrustLookup(ctx, id, email)
		return err
	}, func(err error) {
		if err != nil {
			p.w.showErr(err)
			return
		}
		p.confirmFetched(id, email, key)
	})
}

// confirmFetched shows the fetched fingerprint and asks for the one the
// person checked with the member out-of-band: the add sends what the person
// entered, never the looked-up fingerprint, so one click cannot pin whatever
// the server says. The service pins only when the entered fingerprint
// matches the key it re-fetches.
func (p *accountPane) confirmFetched(id, email string, key service.TrustedKeyView) {
	entry := widget.NewEntry()
	entry.PlaceHolder = "fingerprint you checked with the member"
	entry.TextStyle = fyne.TextStyle{Monospace: true}
	p.w.confirmContent("Trust "+email+"?",
		vbox(4, wrapped("Key fingerprint: "+groupedFingerprint(key.Fingerprint)+
			"\nCheck it with the member before relying on it; nothing is pinned until you add."), entry),
		"Add", func() { p.trustFetchAdd(id, email, strings.TrimSpace(entry.Text)) })
}

// trustFetchAdd pins the fetched key the person confirmed: the service
// re-fetches and pins only when the entered fingerprint matches the key it
// gets, so a wrong entry, or a key rotated between the lookup and the add,
// pins nothing. An empty entry refuses before any call. A success clears the
// form and tells the member's fingerprint, as trustAdd does.
func (p *accountPane) trustFetchAdd(id, email, confirm string) {
	if confirm == "" {
		p.w.showErr(&exitcode.Error{Code: exitcode.Usage,
			Err:  errors.New("the confirmed fingerprint is needed"),
			Hint: "check the fingerprint with the member, then enter the one they give"})
		return
	}
	var view service.TrustedMemberView
	p.w.run(p.b, "Working…", func(ctx context.Context) (err error) {
		view, err = p.w.act.TrustFetch(ctx, id, email, confirm)
		return err
	}, func(err error) {
		if err != nil {
			p.w.showErr(err)
			return
		}
		if p.av.ID == id { // the pane may show another account by now
			p.trustEmail.SetText("")
			p.trustKeyFile.SetText("")
		}
		p.w.inform("Trusted member", trustAddedText(view))
	})
}

// trustRemove removes the member whose row's button calls it. The list
// redraws when the hub announces the change.
func (p *accountPane) trustRemove(email string) {
	id := p.av.ID
	p.w.run(p.b, "Working…", func(ctx context.Context) error {
		return p.w.act.TrustRemove(ctx, id, email)
	}, func(err error) {
		if err != nil {
			p.w.showErr(err)
		}
	})
}

// showProgress draws the running pass pv, or hides the progress (nil): a
// bar of its fraction, or a moving one while it has no estimate, and what
// it does under it.
func (p *accountPane) showProgress(pv *ui.ProgressView) {
	if pv == nil {
		p.stopWait()
		p.progress.Hide()
		return
	}
	p.progText.SetText(pv.Text)
	switch {
	case pv.Fraction < 0 && !p.w.visible:
		// The window redraws every second during a pass, shown or not:
		// a hidden one animates nothing. reveal draws the bar again.
		p.progBar.Hide()
		p.stopWait()
	case pv.Fraction < 0:
		p.progBar.Hide()
		p.progWait.Start() // Show restarts it too (its Refresh), Start says so
		p.progWait.Show()
	default:
		p.stopWait()
		p.progBar.SetValue(pv.Fraction)
		p.progBar.Show()
	}
	p.progress.Show()
}

// stopWait stops and hides the moving bar. Stop first: Fyne's Hide clears
// the running flag without a refresh, so the renderer would go on
// animating, and redrawing the window, while hidden.
func (p *accountPane) stopWait() {
	p.progWait.Stop()
	p.progWait.Hide()
}

// drawCalendars draws av's calendars, unless the pane already shows these
// for this account: the window redraws every second while a pass runs, and
// rebuilding the rows would close a reason the person is reading.
func (p *accountPane) drawCalendars(av ui.AccountView) {
	if av.ID == p.drawnID && slices.Equal(av.Calendars, p.drawnCals) {
		return
	}
	p.drawnID, p.drawnCals = av.ID, slices.Clone(av.Calendars)
	p.w.tips.hide(nil) // its icon goes with the rows
	cals := make([]fyne.CanvasObject, 0, len(av.Calendars))
	for i, c := range av.Calendars {
		var tags []fyne.CanvasObject
		if c.ReadOnly {
			tags = append(tags, badge("read-only"))
			if c.Info != "" {
				tags = append(tags, vcenter(newInfoTip(p.w.tips, sentence(c.Info))))
			}
		}
		if c.LastSync != "" {
			tags = append(tags, newTextLine(c.LastSync, theme.ColorNameDisabled, theme.SizeNameCaptionText, fyne.TextStyle{}))
		}
		if c.Error != "" {
			tags = append(tags, newTextLine("error: "+c.Error, theme.ColorNameError, theme.SizeNameCaptionText, fyne.TextStyle{}))
		}
		name := newTextLine(c.Name, theme.ColorNameForeground, theme.SizeNameText, fyne.TextStyle{})
		name.Truncate = true
		r := groupRow(nil, 0, container.NewBorder(nil, nil, pad(0, 0, 0, 8, calendarDot(c.Color)), nil, name), tags...)
		if i > 0 {
			r = divided(r)
		}
		cals = append(cals, r)
	}
	p.calendars.Objects = cals
	p.calendars.Refresh()
	if len(cals) == 0 {
		p.calGroup.Hide()
	} else {
		p.calGroup.Show()
	}
}

func (p *accountPane) setCalDAV(on bool) { p.flip(p.caldav, allOrNothing(p.w.act.SetCalDAV), on) }

func (p *accountPane) setAliases(on bool) { p.flip(p.aliases, allOrNothing(p.w.act.SetAliases), on) }

func (p *accountPane) setAnswers(on bool) { p.flip(p.answers, p.w.act.SetAnswers, on) }

// answersLimit is how many entries of the activity are shown.
const answersLimit = 10

// answersState is the answers switch's sub-line and whether it can be used.
// Signed out, or with Proton refusing mail while the switch is off, it
// cannot be turned on. With the switch on it stays usable whatever the mail
// or the session says, so that it can be turned off. The reply leaves from
// the address invited, which may be an alias: the account's address is only
// the usual one.
func answersState(av ui.AccountView) (line string, usable bool) {
	mailRefused := av.MailAvailable != nil && !*av.MailAvailable
	switch {
	case !av.SignedIn && av.Answers: // a session that expired, or a CAPTCHA
		return "Signed out: answers are not sent until you sign in again.", true
	case !av.SignedIn:
		return "Sign in to answer invitations from your calendar apps.", false
	case mailRefused && av.Answers:
		return "Proton no longer lets pcb send email for this account: answers are not sent until it does.", true
	case mailRefused:
		return "Proton does not let pcb send email for this account.", false
	}
	from := av.AnswersFrom
	if from == "" {
		from = av.Address
	}
	return "Your accept, maybe or decline in your calendar app, or through an agent, is emailed to the organizer from the address you were invited on (usually " + from + ").", true
}

// aliasesState is the aliases switch's sub-line and whether it can be used,
// by the rules of answersState.
func aliasesState(av ui.AccountView) (line string, usable bool) {
	mailRefused := av.MailAvailable != nil && !*av.MailAvailable
	switch {
	case !av.SignedIn && av.Aliases:
		return "Signed out: these events are not kept up to date until you sign in again.", true
	case !av.SignedIn:
		return "Sign in to add the invitations sent to your aliases.", false
	case mailRefused && av.Aliases:
		return "Proton no longer lets pcb read email for this account: these events are not kept up to date until it does.", true
	case mailRefused:
		return "Proton does not let pcb read email for this account.", false
	}
	return "pcb reads the calendar emails SimpleLogin forwards to you, and no other, to add these events and keep them up to date.", true
}

// showAliases draws the aliases switch and its sub-line.
func (p *accountPane) showAliases(av ui.AccountView) {
	line, usable := aliasesState(av)
	p.aliases.SetOn(av.Aliases)
	p.allow(p.aliasesLock, usable)
	p.aliasesHint.SetText(line)
}

// showAnswers draws the answers switch, its sub-line and the activity.
func (p *accountPane) showAnswers(av ui.AccountView) {
	line, usable := answersState(av)
	p.answers.SetOn(av.Answers)
	p.allow(p.answersLock, usable)
	p.answersHint.SetText(line)
	p.showActivity(av)
}

// allow locks the switch of l unless usable; a usable one is enabled, at the
// end of the call that runs when there is one.
func (p *accountPane) allow(l *lockable, usable bool) {
	l.locked = !usable
	if usable && !p.b.on {
		l.Enable()
	} else if !usable {
		l.Disable()
	}
}

// showActivity draws the last entries of the activity, newest first, unless
// the pane already shows these: the window redraws every second while a pass
// runs.
func (p *accountPane) showActivity(av ui.AccountView) {
	// Entries are shown whenever there are some; the switch on shows the
	// box for a log read empty. A log that was not read (nil) says nothing.
	if len(av.Activity) == 0 && (!av.Answers || av.Activity == nil) {
		p.activity.Hide()
		p.drawnActivity = nil
		p.activityRows.Objects = nil
		return
	}
	now := p.w.now()
	var lines []string
	for _, e := range av.Activity[:min(len(av.Activity), answersLimit)] {
		lines = append(lines, activityLabel(e.At, now)+"  "+e.Text)
	}
	if !slices.Equal(lines, p.drawnActivity) || len(lines) == 0 {
		rows := make([]fyne.CanvasObject, 0, len(lines))
		for i, l := range lines {
			r := fyne.CanvasObject(pad(6, 6, 4, 8, wrapped(l))) // as the hints under the rows: a label has its own inset
			if i > 0 {
				r = divided(r)
			}
			rows = append(rows, r)
		}
		if len(rows) == 0 {
			none := wrapped("No answers yet.")
			none.Importance = widget.LowImportance
			rows = append(rows, pad(6, 6, 4, 8, none))
		}
		p.activityRows.Objects = rows
		p.activityRows.Refresh()
		p.drawnActivity = lines
	}
	p.activity.Show()
}

// activityLabel is when an entry happened, in the local zone: the time
// today, the day and time within the week, else the date.
func activityLabel(at, now time.Time) string {
	at, now = at.Local(), now.Local()
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	ay, am, ad := at.Date()
	day := time.Date(ay, am, ad, 0, 0, 0, 0, time.Local)
	switch days := int(today.Sub(day).Round(24*time.Hour) / (24 * time.Hour)); {
	case days == 0:
		return "today " + at.Format("15:04")
	case days > 0 && days < 7:
		return at.Format("Mon 15:04")
	case at.Year() != now.Year():
		return at.Format("2 Jan 2006")
	}
	return at.Format("2 Jan")
}

// mcpChoices are the MCP selector's choices, in its order.
var mcpChoices = []struct {
	label string
	mode  service.MCPMode
}{{"Off", service.MCPOff}, {"Read-only", service.MCPReadOnly}, {"Read-write", service.MCPReadWrite}}

func mcpLabels() []string {
	out := make([]string, len(mcpChoices))
	for i, c := range mcpChoices {
		out[i] = c.label
	}
	return out
}

// agentCommand adds pcb to Claude Code, for every project, with the
// default (full) profile.
const agentCommand = "claude mcp add --scope user pcb -- pcb mcp"

// agentHints say what the agents may do under each mode that lets them see
// the account: the account's mode and the agent's profile both apply.
var agentHints = map[service.MCPMode]string{
	service.MCPReadWrite: "Agents read and edit this account, unless you add them with --profile read-only.",
	service.MCPReadOnly:  "Agents only read this account: every change is refused, whatever their profile.",
}

// showAgentHint shows the agent command and mode's hint, or hides them
// when agents do not see the account.
func (p *accountPane) showAgentHint(mode service.MCPMode) {
	hint, ok := agentHints[mode]
	if !ok {
		p.agentRow.Hide()
		return
	}
	p.agentHint.SetText(hint)
	p.agentRow.Show()
}

// mcpLabel is mode's choice; an unknown mode selects none.
func mcpLabel(mode service.MCPMode) string {
	for _, c := range mcpChoices {
		if c.mode == mode {
			return c.label
		}
	}
	return ""
}

// setMCP runs the person's choice on the MCP selector; a failure selects
// the account's mode back, unless the pane shows another account by then.
func (p *accountPane) setMCP(label string) {
	if p.mcpSilent {
		return
	}
	var mode service.MCPMode
	for _, c := range mcpChoices {
		if c.label == label {
			mode = c.mode
		}
	}
	if mode == "" || mode == p.av.MCPMode {
		return
	}
	id, prev := p.av.ID, p.av.MCPMode
	p.w.run(p.b, "Working…", func(ctx context.Context) error { return p.w.act.SetMCP(ctx, id, mode) }, func(err error) {
		if err != nil {
			p.w.showErr(err)
			if p.av.ID == id {
				p.mcpSilent = true
				p.mcp.SetSelected(mcpLabel(prev))
				p.mcpSilent = false
			}
			return
		}
		if p.av.ID == id { // the next Update brings the same; until then, a second choice compares with this one
			p.av.MCPMode = mode
			p.showAgentHint(mode)
		}
	})
}

// flip runs set for the person's tap on the switch sw. After a failure sw
// shows the state set returned, unless the pane shows another account by
// then.
func (p *accountPane) flip(sw *toggle, set func(ctx context.Context, id string, on bool) (bool, error), on bool) {
	id, now := p.av.ID, !on
	p.w.run(p.b, "Working…", func(ctx context.Context) (err error) {
		now, err = set(ctx, id, on)
		return err
	}, func(err error) {
		if err != nil {
			p.w.showErr(err)
			if p.av.ID == id { // the pane may show another account by now
				sw.SetOn(now)
			}
		}
	})
}

// allOrNothing is set as flip takes it, for a switch a failure leaves as it
// was.
func allOrNothing(set func(ctx context.Context, id string, on bool) error) func(context.Context, string, bool) (bool, error) {
	return func(ctx context.Context, id string, on bool) (bool, error) {
		err := set(ctx, id, on)
		return on == (err == nil), err
	}
}

func (p *accountPane) signInOut() {
	if !p.av.SignedIn {
		p.w.openWizard(p.av.Address)
		return
	}
	id := p.av.ID
	var res service.LogoutResult
	p.w.run(p.b, "Working…", func(ctx context.Context) (err error) {
		res, err = p.w.act.SignOut(ctx, id)
		return err
	}, func(err error) {
		p.report(err)
		if err == nil {
			p.w.inform("Signed out", res.DroppedText())
		}
	})
}

func (p *accountPane) report(err error) {
	if err != nil {
		p.w.showErr(err)
	}
}

func (p *accountPane) remove() {
	id, addr := p.av.ID, p.av.Address
	p.w.confirm("Remove account", "Remove "+addr+"? Its cache and its CalDAV passwords are deleted, and the session is signed out.", "Remove account", func() {
		p.w.run(p.b, "Working…", func(ctx context.Context) error { return p.w.act.Remove(ctx, id) }, p.report)
	})
}

func (p *accountPane) newPassword() {
	id := p.av.ID
	p.w.confirm("New password", "Make a new CalDAV password for "+p.av.Address+": the old password stops working at once, so update every calendar app that uses it.", "Replace password", func() {
		gen := p.pw.gen
		var pw string
		p.w.run(p.b, "Working…", func(ctx context.Context) (err error) {
			pw, err = p.w.act.NewPassword(ctx, id)
			return err
		}, func(err error) {
			switch {
			case err != nil:
				p.w.showErr(err)
			case gen == p.pw.gen:
				p.pw.reveal(pw)
			}
		})
	})
}
