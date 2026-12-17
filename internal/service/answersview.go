package service

// What an account's answers look like from outside: the switch, the
// activity log in words, and the answers still waiting (Health.Answers,
// which the alerts are made from). Titles and addresses come from other
// people: whatever is shown as text goes through Display.

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
)

// PendingAnswer is an answer that is not finished: Stage is
// StageOutcomeUnknown while its email may or may not have left, and
// StageNotRecorded once it left (or none was to) and Proton does not hold
// the answer yet. Title and Counterparty are cut at maxKept: the alerts clean
// them. Since is when the answer was given, NextTry when pcb tries again.
// NoReply is an answer that sends no email.
type PendingAnswer struct {
	Title        string    `json:"title"`
	Counterparty string    `json:"counterparty"`
	Stage        string    `json:"stage"`
	NoReply      bool      `json:"no_reply,omitempty"`
	Since        time.Time `json:"since"`
	NextTry      time.Time `json:"next_try"`
}

// PendingAnswer.Stage's values.
const (
	StageOutcomeUnknown = "outcome-unknown"
	StageNotRecorded    = "not-recorded"
)

// pendingAnswers lists the unfinished answers of log that raise an alert,
// oldest first, one per answer. An answer at "sent" whose row already shows
// its status has only reminders or exception rows left: no alert. One whose
// first try is running now (running says so) is not listed: it is going
// normally, and what a killed process left behind is listed at once.
func pendingAnswers(log store.AnswerLog, running func(id string) bool) []PendingAnswer {
	var out []PendingAnswer
	for _, in := range log.Intents {
		if running(in.ID) {
			continue
		}
		p := PendingAnswer{Title: cut(in.Title, maxKept), Counterparty: cut(in.To, maxKept), NoReply: in.NoReply, Since: in.Created, NextTry: in.NextTry}
		switch {
		case in.Step == store.StepSending:
			p.Stage = StageOutcomeUnknown
		case in.Step == store.StepSent && in.Previous != mail.Answer(in.Answer).Status():
			p.Stage = StageNotRecorded
		default:
			continue
		}
		out = append(out, p)
	}
	return out
}

// DroppedAnswers counts the unfinished answers a logout dropped, by how far
// each got: NotSent left no email (a draft may be left in Proton Mail's
// Drafts), OutcomeUnknown may or may not have been emailed, NotRecorded was
// emailed (or needed no email) but Proton does not hold its status.
// Unreadable: answers.sealed could not be read, so what it held is unknown.
// An answer whose status Proton holds, with only its reminders or single
// dates left, is not counted.
type DroppedAnswers struct {
	NotSent        int  `json:"not_sent,omitempty"`
	OutcomeUnknown int  `json:"outcome_unknown,omitempty"`
	NotRecorded    int  `json:"not_recorded,omitempty"`
	Unreadable     bool `json:"unreadable,omitempty"`
}

// droppedAnswers counts the unfinished answers of log (err: it could not be
// read); nil when there is nothing to tell.
func droppedAnswers(log store.AnswerLog, err error) *DroppedAnswers {
	if err != nil {
		return &DroppedAnswers{Unreadable: true}
	}
	var d DroppedAnswers
	for _, in := range log.Intents {
		switch {
		case in.Step == store.StepSending:
			d.OutcomeUnknown++
		case in.Step == store.StepSent && in.Previous != mail.Answer(in.Answer).Status():
			d.NotRecorded++
		case in.Step != store.StepSent:
			d.NotSent++
		}
	}
	if d == (DroppedAnswers{}) {
		return nil
	}
	return &d
}

// Text is what pcb logout and pcb-ui say of d, one line per kind; "" for
// nil.
func (d *DroppedAnswers) Text() string {
	if d == nil {
		return ""
	}
	answers := func(n int) string {
		if n == 1 {
			return "1 answer to an invitation"
		}
		return strconv.Itoa(n) + " answers to invitations"
	}
	var lines []string
	if d.Unreadable {
		lines = append(lines, "The answers to invitations in progress could not be read before they were dropped: "+
			"check Proton Mail's Sent folder for any that left.")
	}
	if d.OutcomeUnknown > 0 {
		lines = append(lines, "Dropped "+answers(d.OutcomeUnknown)+" that may or may not have been emailed: "+
			"check Proton Mail's Sent folder (one not sent is left in Drafts).")
	}
	if d.NotRecorded > 0 {
		lines = append(lines, "Dropped "+answers(d.NotRecorded)+" that left by email (or needed none) "+
			"but that your Proton calendar does not hold yet.")
	}
	if d.NotSent > 0 {
		lines = append(lines, "Dropped "+answers(d.NotSent)+" before any email left: answer again once signed in.")
	}
	return strings.Join(lines, "\n")
}

// AnswersView is what pcb account answers shows: the switch, whether Proton
// lets pcb send email (nil: not known, as outside Serve), the account's
// address (From: the one replies usually leave from; each leaves from the
// address invited, an alias included), and the activity, newest first.
type AnswersView struct {
	On            bool           `json:"on"`
	MailAvailable *bool          `json:"mail_available"`
	From          string         `json:"from"`
	Activity      []ActivityView `json:"activity"`
}

// ActivityView is one entry of the activity. Title and Counterparty are as
// stored; Text says what happened in one clean line.
type ActivityView struct {
	At           time.Time `json:"at"`
	Kind         string    `json:"kind"`
	Title        string    `json:"title"`
	Counterparty string    `json:"counterparty"`
	Text         string    `json:"text"`
}

// AnswersView is the account's AnswersView. A sealed log that cannot be read
// is an error, never an empty activity.
func (l *Local) AnswersView(context.Context) (AnswersView, error) {
	if l.closed.Load() {
		return AnswersView{}, errClosed()
	}
	st, err := store.LoadState(l.o.Dirs.State)
	if err != nil {
		return AnswersView{}, stateError(err)
	}
	log, err := l.answers.Load()
	if err != nil {
		return AnswersView{}, storeError(err, l.keyFile())
	}
	out := AnswersView{On: st.Answers, From: st.Address, Activity: make([]ActivityView, 0, len(log.Activity))}
	if v := l.liveState(); v != nil {
		v.mu.Lock()
		if v.mailOK != nil {
			ok := *v.mailOK
			out.MailAvailable = &ok
		}
		v.mu.Unlock()
	}
	for _, e := range slices.Backward(log.Activity) {
		out.Activity = append(out.Activity, ActivityView{At: e.At, Kind: string(e.Kind), Title: e.Title, Counterparty: e.Counterparty, Text: ActivityText(e)})
	}
	return out, nil
}

// noTitle stands for a title that is empty once cleaned.
const noTitle = "(no title)"

// maxShown is how many runes of a title or an address Display keeps.
const maxShown = 80

// Display is s as pcb prints text other people wrote: one line, with no
// control character (C0, DEL, C1) and no direction-changing one, cut at
// maxShown runes with an ellipsis; "" when nothing is left.
func Display(s string) string {
	return cut(clean(s), maxShown)
}

// maxKept is how many runes of a title or an address an activity entry and a
// PendingAnswer hold: other people choose their length, and the activity and
// Health are served whole.
const maxKept = 300

// cut is s, or its first n runes and an ellipsis when it has more.
func cut(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i] + "…"
		}
		n--
	}
	return s
}

// OneLine is s cleaned as Display cleans it, but whole: for text the person
// must see all of before it leaves, as the note emailed with an answer.
func OneLine(s string) string {
	return clean(s)
}

// DisplayTitle is Display of an event's title, or noTitle when it is empty.
func DisplayTitle(s string) string {
	if s = Display(s); s != "" {
		return s
	}
	return noTitle
}

// clean makes s one line: line breaks and tabs become spaces, other control
// and direction-changing characters go, and runs of spaces become one.
func clean(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\v' || r == '\f' || r == '\u0085' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case unicode.IsControl(r), isBidi(r):
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// isBidi is the formatting characters that change the direction of text:
// the marks, the embeddings and overrides, the isolates.
func isBidi(r rune) bool {
	return r == '\u061c' || r == '\u200e' || r == '\u200f' || '\u202a' <= r && r <= '\u202e' || '\u2066' <= r && r <= '\u2069'
}

// ActivityText is e in one line, true of what happened: "Kickoff: "accepted"
// sent to bob@partner.org". An entry written before it held the answer says
// "the answer" in its place, and nothing about an email it cannot tell of.
func ActivityText(e store.ActivityEntry) string {
	title, to := DisplayTitle(e.Title), Display(e.Counterparty)
	answer := "the answer"
	if e.Answer != "" {
		answer = `"` + Display(e.Answer) + `"`
	}
	toWho := ""
	if to != "" {
		toWho = " to " + to
	}
	why := ""
	if d := clean(e.Detail); d != "" {
		why = " (" + d + ")"
	}
	var text string
	switch e.Kind {
	case store.ActivityReplySent:
		if e.Answer == "" {
			answer = "reply"
		}
		text = answer + " sent" + toWho
	case store.ActivityReplyNotSent:
		switch {
		case e.Answer != "" && !e.Emailed:
			text = answer + " was not recorded" + why // no email was to leave
		case e.Answer == "":
			text = "reply not sent" + toWho + why
		default:
			text = answer + " not sent" + toWho + why
		}
	case store.ActivityReplyOutcomeUnknown:
		text = answer + " may have been sent" + toWho + why
	case store.ActivityStatusPending:
		sent := answer + " sent" + toWho
		known := e.Answer != "" && e.Held != ""
		switch {
		case !known:
			text = "the answer is not fully recorded yet" + why
		case e.Held == store.HeldYes && e.Emailed:
			text = sent + " and recorded in Proton; its reminders or single dates are not yet" + why
		case e.Held == store.HeldYes:
			text = answer + " recorded in Proton; its reminders or single dates are not yet" + why
		case e.Held == store.HeldUnknown && e.Emailed:
			text = sent + "; pcb could not check that Proton holds it" + why
		case e.Held == store.HeldUnknown:
			text = "pcb could not check that Proton holds " + answer + why
		case e.Emailed:
			text = sent + "; pcb could not record it in Proton yet" + why
		default:
			text = "pcb could not record " + answer + " in Proton yet" + why
		}
	case store.ActivityStatusRecorded:
		text = answer + " recorded in Proton"
		if d := clean(e.Detail); d != "" {
			text += "; " + d
		}
	case store.ActivityAnswerDropped:
		text = answer + " dropped"
		switch {
		case e.Held == store.HeldYes && e.Answer != "":
			text = answer + " recorded in Proton; anything still waiting was dropped"
		case e.Held == store.HeldUnknown && e.Answer != "":
			text = answer + " dropped, and pcb could not tell whether Proton kept it"
		}
		if d := clean(e.Detail); d != "" {
			text += ": " + d
		}
	case store.ActivityAliasAdded:
		text = "Added from your alias"
	case store.ActivityAliasUpdated:
		text = "Updated by the organizer"
	case store.ActivityAliasCancelled:
		text = "Cancelled by the organizer"
	case store.ActivityAliasIgnored:
		text = "Ignored: " + clean(e.Detail)
	default:
		text = clean(string(e.Kind)) + why
	}
	return title + ": " + text
}
