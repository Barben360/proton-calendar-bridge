package mcp_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/mcp"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

var (
	deleteArgs = map[string]any{"event_id": invID, "etag": `"inv@x-1"`, "scope": "series"}
	// declines is the preview of a delete that emails the organizer.
	declines = service.DeletePreview{Declines: true, Organizer: "boss@example.org", From: "alice.alias@example.com"}
)

const deleteQuestion = "Delete the event on 2026-11-18 09:00 UTC: «Board review»?"

// The person is asked about the email too, and the result says it left.
func TestDeleteInvitationAsksAboutTheDecline(t *testing.T) {
	hub := respondHub()
	alice := hub.agendas["a1"]
	alice.w.deletePreview = declines
	r := newRig(t, hub)
	g := grant(mcp.CapFreeBusy, mcp.CapRead, mcp.CapWrite, mcp.CapDelete, mcp.CapRespond)
	cs, asked := r.connectAsking(t, g, "2025-11-25", "decline")
	mustFail(t, cs, "event_delete", deleteArgs, "refused")
	want := []string{deleteQuestion + ` pcb first emails its organizer, "boss@example.org", that you decline, from alice.alias@example.com.`}
	if got := asked(); !slices.Equal(got, want) {
		t.Errorf("asked %q, want %q", got, want)
	}
	if n := len(alice.writes().deletes); n != 0 {
		t.Fatalf("%d deletes though the person said no", n)
	}
	cs, _ = r.connectAsking(t, g, "2025-11-25", "accept")
	if out := mustCall(t, cs, "event_delete", deleteArgs); out["deleted"] != true || out["declined"] != true {
		t.Errorf("delete = %v, want deleted and declined", out)
	}
	if d := alice.writes().deletes; len(d) != 1 || !d[0].decline {
		t.Errorf("deletes %+v, want one with the decline agreed", d)
	}
}

func TestDeleteInvitationSaysTheOrganizerIsNotTold(t *testing.T) {
	hub := respondHub()
	alice := hub.agendas["a1"]
	alice.w.deletePreview = service.DeletePreview{Untold: true}
	cs, asked := newRig(t, hub).connectAsking(t, deleteGrant, "2025-11-25", "accept") // no answer, so no respond needed
	if out := mustCall(t, cs, "event_delete", deleteArgs); out["deleted"] != true || out["declined"] != false {
		t.Errorf("delete = %v, want deleted, not declined", out)
	}
	if got, want := asked(), []string{deleteQuestion + " Its organizer is not told."}; !slices.Equal(got, want) {
		t.Errorf("asked %q, want %q", got, want)
	}
	if d := alice.writes().deletes; len(d) != 1 || d[0].decline {
		t.Errorf("deletes %+v, want one without a decline", d)
	}
}

// A delete that answers the organizer needs the grants of an answer.
func TestDeleteInvitationNeedsTheGrantsOfAnAnswer(t *testing.T) {
	all := []mcp.Capability{mcp.CapFreeBusy, mcp.CapRead, mcp.CapWrite, mcp.CapDelete, mcp.CapUnconfirmedDelete}
	for name, c := range map[string]struct {
		caps   []mcp.Capability
		reason string
	}{
		"no respond":             {all, "pcb:needs-respond"},
		"no unconfirmed-respond": {append(slices.Clone(all), mcp.CapRespond), "pcb:unconfirmed-respond"},
		"both":                   {append(slices.Clone(all), mcp.CapRespond, mcp.CapUnconfirmedRespond), ""},
	} {
		t.Run(name, func(t *testing.T) {
			hub := respondHub()
			alice := hub.agendas["a1"]
			alice.w.deletePreview = declines
			cs := newRig(t, hub).connect(t, grant(c.caps...), mcp.EntryRemote)
			if c.reason == "" {
				if out := mustCall(t, cs, "event_delete", deleteArgs); out["declined"] != true {
					t.Errorf("delete = %v", out)
				}
				return
			}
			if terr := mustFail(t, cs, "event_delete", deleteArgs, "refused"); terr.Reason != c.reason {
				t.Errorf("refusal %+v, want reason %s", *terr, c.reason)
			}
			if n := len(alice.writes().deletes); n != 0 {
				t.Errorf("%d deletes, want none", n)
			}
		})
	}
}

// What the person agreed to is not what the delete would do any more: they
// are told, and nothing is deleted.
func TestDeleteInvitationChangedWhileAsked(t *testing.T) {
	hub := respondHub()
	alice := hub.agendas["a1"]
	alice.w.deletePreview = service.DeletePreview{Untold: true}
	g := grant(mcp.CapFreeBusy, mcp.CapRead, mcp.CapWrite, mcp.CapDelete, mcp.CapRespond)
	cs, _ := newRig(t, hub).connectAskingDuring(t, g, "2025-11-25", "accept", func() {
		alice.mu.Lock()
		defer alice.mu.Unlock()
		alice.w.deletePreview = declines // the answers switch was turned on
	})
	mustFail(t, cs, "event_delete", deleteArgs, "conflict")
	if n := len(alice.writes().deletes); n != 0 {
		t.Errorf("%d deletes, want none", n)
	}
}

// The decline left and the delete failed: the agent is not told that
// nothing was done.
func TestDeleteInvitationDeclinedNotDeleted(t *testing.T) {
	hub := respondHub()
	alice := hub.agendas["a1"]
	alice.w.deletePreview = declines
	alice.w.failWrite = &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("%w: %w", service.ErrDeclinedNotDeleted, service.ErrPreconditionFailed)}
	g := grant(mcp.CapFreeBusy, mcp.CapRead, mcp.CapWrite, mcp.CapDelete, mcp.CapRespond)
	cs, _ := newRig(t, hub).connectAsking(t, g, "2025-11-25", "accept")
	terr := mustFail(t, cs, "event_delete", deleteArgs, "conflict")
	if !strings.Contains(terr.Message, "was told") || !strings.Contains(terr.Message, "not deleted") {
		t.Errorf("message %q does not say what was done and what was not", terr.Message)
	}
}

// The person agreed to an email that could not leave after all: the result
// says so.
func TestDeleteInvitationSaysTheAgreedEmailDidNotLeave(t *testing.T) {
	hub := respondHub()
	alice := hub.agendas["a1"]
	alice.w.deletePreview, alice.w.declineUnsent = declines, true
	g := grant(mcp.CapFreeBusy, mcp.CapRead, mcp.CapWrite, mcp.CapDelete, mcp.CapRespond)
	cs, _ := newRig(t, hub).connectAsking(t, g, "2025-11-25", "accept")
	res, err := cs.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "event_delete", Arguments: deleteArgs})
	if err != nil || res.IsError {
		t.Fatalf("delete = %+v, %v", res, err)
	}
	if text := res.Content[0].(*sdkmcp.TextContent).Text; !strings.Contains(text, "no email was sent") {
		t.Errorf("text %q does not say that no email was sent", text)
	}
}

// A delete that failed after the decline for a reason of its own keeps the
// way past it.
func TestDeleteInvitationDeclinedNotDeletedKeepsTheHint(t *testing.T) {
	hub := respondHub()
	alice := hub.agendas["a1"]
	alice.w.deletePreview = declines
	alice.w.failWrite = &exitcode.Error{Code: exitcode.Blocked, Err: fmt.Errorf("%w: %w", service.ErrDeclinedNotDeleted, service.ErrHumanVerification),
		Hint: "complete the verification"}
	g := grant(mcp.CapFreeBusy, mcp.CapRead, mcp.CapWrite, mcp.CapDelete, mcp.CapRespond)
	cs, _ := newRig(t, hub).connectAsking(t, g, "2025-11-25", "accept")
	if terr := mustFail(t, cs, "event_delete", deleteArgs, "must-act"); !strings.Contains(terr.Hint, "complete the verification") {
		t.Errorf("hint %q lost the way out", terr.Hint)
	}
}
