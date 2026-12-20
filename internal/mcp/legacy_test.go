package mcp_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Barben360/proton-calendar-bridge/internal/mcp"
)

// The "legacy MCP" switch (issue #166): some clients give their model a
// result's content only, never its structuredContent.

// texts calls tool and returns its result with the text of every content.
func texts(t *testing.T, cs *sdkmcp.ClientSession, tool string, args map[string]any) (*sdkmcp.CallToolResult, []string) {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var out []string
	for _, c := range res.Content {
		out = append(out, c.(*sdkmcp.TextContent).Text)
	}
	return res, out
}

// legacyTexts is texts of a call that must succeed with the one-line
// summary, then the JSON of its structured content, which it returns
// decoded.
func legacyTexts(t *testing.T, cs *sdkmcp.ClientSession, tool string, args map[string]any) map[string]any {
	t.Helper()
	res, got := texts(t, cs, tool, args)
	if res.IsError || len(got) != 2 || got[0] == "" || strings.Contains(got[0], "\n") {
		t.Fatalf("%s: error %v, texts %q, want a one-line summary then JSON", tool, res.IsError, got)
	}
	var out map[string]any
	dec := json.NewDecoder(strings.NewReader(got[1]))
	dec.UseNumber() // as the SDK decodes the structured content
	if err := dec.Decode(&out); err != nil || !reflect.DeepEqual(out, res.StructuredContent) {
		t.Fatalf("%s: text %q (%v), want the JSON of %v", tool, got[1], err, res.StructuredContent)
	}
	if dec.More() {
		t.Fatalf("%s: text %q, want nothing after the JSON", tool, got[1])
	}
	return out
}

func on() bool { return true }

// What the issue could not do: find an event in the texts and read it,
// with its title still under untrusted.
func TestLegacyContentAloneIsEnoughToReadEvents(t *testing.T) {
	cs := newRigWith(t, newHub(), func(o *mcp.Options) { o.Legacy = on }).connect(t, readGrant, mcp.EntryRemote)
	var id any
	for _, e := range list(legacyTexts(t, cs, "events_list", with(monday(), "accounts", []string{"alice@example.com"}))["events"]) {
		if field(e, "untrusted.summary") == "Standup" && field(e, "start.at") != "" {
			id = obj(e)["event_id"]
		}
	}
	if id != standupID {
		t.Fatalf("the standup's event_id read from the text is %v, want %s", id, standupID)
	}
	if got := field(legacyTexts(t, cs, "event_get", map[string]any{"event_id": id}), "event.untrusted.summary"); got != "Standup" {
		t.Errorf("event_get's title read from the text is %v, want Standup", got)
	}
}

// The switch counts from the next call, in a session already open. Off,
// the result's data is in structuredContent only: a client that gives its
// model both fields would show it twice.
func TestLegacySwitchAppliesToAnOpenSession(t *testing.T) {
	var legacy atomic.Bool
	cs := newRigWith(t, newHub(), func(o *mcp.Options) { o.Legacy = legacy.Load }).connect(t, readGrant, mcp.EntryRemote)
	for _, want := range []int{1, 2, 1} {
		legacy.Store(want == 2)
		if _, got := texts(t, cs, "events_list", monday()); len(got) != want {
			t.Errorf("legacy %v: texts %q, want %d", want == 2, got, want)
		}
	}
}

// A tool error stays one text, the error's envelope; a tool that asks the
// person first still asks and answers, on both ways of asking.
func TestLegacyErrorsAndQuestions(t *testing.T) {
	for _, version := range []string{"2026-07-28", "2025-11-25"} {
		r := newRigWith(t, newHub(), func(o *mcp.Options) { o.Legacy = on })
		cs, asked := r.connectAsking(t, deleteGrant, version, "accept")
		args := map[string]any{"event_id": standupID, "etag": `"stale"`, "scope": "series"}
		res, got := texts(t, cs, "event_delete", args)
		if !res.IsError || len(got) != 1 || !strings.Contains(got[0], `"class":"conflict"`) {
			t.Errorf("%s: stale delete: error %v, texts %q, want the conflict alone", version, res.IsError, got)
		}
		out := legacyTexts(t, cs, "event_delete", with(args, "etag", `"standup@x-1"`))
		if out["deleted"] != true || len(asked()) != 1 {
			t.Errorf("%s: delete %v, asked %q", version, out, asked())
		}
	}
}
