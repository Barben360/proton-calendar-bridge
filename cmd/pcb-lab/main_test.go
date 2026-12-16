package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/cli/clitest"
	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/labtest"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
)

// labEnv logs into the fake and points the CLI at it; it returns the state dir.
func labEnv(t *testing.T, f *labtest.Front, app string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	s, err := session.Login(t.Context(), session.Options{
		BaseURL: f.URL, AppVersion: app, StateDir: dir,
		Creds: session.Creds{Username: labtest.User, Password: labtest.Pass},
		Now:   func() time.Time { return time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	s.Close()
	t.Setenv("PCB_LAB_BASEURL", f.URL)
	t.Setenv("PCB_LAB_APPVERSION", app)
	return dir
}

// run executes the CLI and decodes the single JSON envelope on stdout.
func run(t *testing.T, args ...string) (exitcode.Code, map[string]any) {
	t.Helper()
	var out, errb bytes.Buffer
	code := execute(append(args, "--json"), &out, &errb) // stderr is not asserted
	var env map[string]any
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("stdout is not one JSON envelope: %v\n%s", err, out.String())
	}
	return code, env
}

func TestProbeCalendarAccessPrintsCodesAndRecords(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{Replies: map[string]labtest.Reply{
		"GET /calendar/v1":               labtest.R(403, `{"Code":9100,"Error":"insufficient scope"}`),
		"GET /calendar/v1/user-settings": labtest.R(200, `{"Code":1000}`),
	}})
	dir := labEnv(t, f, "external-drive-x@1.0.0")
	rec := t.TempDir()
	code, env := run(t, "probe", "calendar-access", "--state-dir", dir, "--record-dir", rec)
	if code != exitcode.Blocked || env["ok"] != false {
		t.Fatalf("code %d, envelope %v; want Blocked: the calendar list was refused", code, env)
	}
	if msg := env["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "/calendar/v1") || strings.Contains(msg, "/calendar/v1/user-settings") {
		t.Errorf("error message = %q, want it to name the failed endpoints only", msg)
	}
	data := env["data"].(map[string]any)
	if data["app_version"] != "external-drive-x@1.0.0" {
		t.Errorf("app_version = %v", data["app_version"])
	}
	res := data["results"].([]any)
	first := res[0].(map[string]any)
	if first["status"] != float64(403) || first["code"] != float64(9100) || len(res) != 3 {
		t.Errorf("results = %v", res)
	}
	if m, _ := filepath.Glob(filepath.Join(rec, "external-drive-x_1.0.0-*.json")); len(m) != 2 {
		t.Errorf("recordings = %v, want 2 (list, settings)", m)
	}
}

func TestProbeWithoutSavedSessionIsMustAct(t *testing.T) {
	t.Setenv("PCB_LAB_BASEURL", "http://127.0.0.1:1")
	code, env := run(t, "probe", "calendar-access", "--state-dir", t.TempDir())
	if code != exitcode.MustAct || env["ok"] != false {
		t.Fatalf("code %d, envelope %v", code, env)
	}
}

func TestProbeRefreshReportsRotationAndOldToken(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	dir := labEnv(t, f, "")
	code, env := run(t, "probe", "refresh", "--state-dir", dir)
	if code != exitcode.OK {
		t.Fatalf("code %d, envelope %v", code, env)
	}
	d := env["data"].(map[string]any)
	if d["refresh_rotated"] != true || d["old_token_retried"] != true || d["old_token_works"] != false {
		t.Errorf("data = %v", d)
	}
}

func TestProbeAliveAppendsASampleAndNeverLogsIn(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	dir := labEnv(t, f, "")
	logins := f.AuthCalls
	code, env := run(t, "probe", "alive", "--state-dir", dir)
	if code != exitcode.OK || env["data"].(map[string]any)["ok"] != true {
		t.Fatalf("code %d, envelope %v", code, env)
	}
	b, err := os.ReadFile(filepath.Join(dir, "e01.jsonl"))
	if err != nil || !bytes.Contains(b, []byte(`"ok":true`)) {
		t.Fatalf("e01.jsonl = %q, %v", b, err)
	}
	if f.AuthCalls != logins {
		t.Error("alive logged in")
	}
}

// The timer is the E01 long probe: every 6 h, catching up missed runs, running
// only `probe alive` on its own dedicated state dir (R15), never the lab's.
func TestTimerUnitsMatchTheProtocol(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", "scripts", "e01-timer", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	timer, svc := read("pcb-lab-e01.timer"), read("pcb-lab-e01.service")
	for _, want := range []string{"OnCalendar=*-*-* 00/6:00:00", "Persistent=true", "Unit=pcb-lab-e01.service"} {
		if !strings.Contains(timer, want) {
			t.Errorf("timer lacks %q", want)
		}
	}
	var exec []string
	for _, l := range strings.Split(svc, "\n") {
		if strings.HasPrefix(l, "ExecStart") {
			exec = append(exec, l)
		}
	}
	if len(exec) != 1 || exec[0] != "ExecStart=%h/.local/bin/pcb-lab probe alive --state-dir %S/pcb-lab-e01" {
		t.Errorf("service must run only `probe alive`, got %q", exec)
	}
}

func TestProbeCalendarAccessSucceedsWhenAllEndpointsAnswer(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{Replies: map[string]labtest.Reply{
		"GET /calendar/v1":               labtest.R(200, `{"Code":1000,"Calendars":[{"ID":"c1"}]}`),
		"GET /calendar/v1/c1/bootstrap":  labtest.R(200, `{"Code":1000}`),
		"GET /calendar/v1/user-settings": labtest.R(200, `{"Code":1000}`),
	}})
	dir := labEnv(t, f, "")
	if code, env := run(t, "probe", "calendar-access", "--state-dir", dir); code != exitcode.OK || env["ok"] != true {
		t.Fatalf("code %d, envelope %v", code, env)
	}
}

func TestProbeRefreshFailureIsBlockedWithoutTokens(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	dir := labEnv(t, f, "")
	f.Mu.Lock()
	f.Replies = map[string]labtest.Reply{"POST /auth/v4/refresh": labtest.R(422, `{"Code":10013,"Error":"Invalid refresh token","AccessToken":"LEAKY-ACCESS-TOKEN-VALUE"}`)}
	f.Mu.Unlock()
	code, env := run(t, "probe", "refresh", "--state-dir", dir)
	if code != exitcode.Blocked || env["ok"] != false {
		t.Fatalf("code %d, envelope %v; a refused refresh must exit non-zero", code, env)
	}
	b, _ := json.Marshal(env)
	if !strings.Contains(string(b), "10013") || strings.Contains(string(b), "LEAKY") {
		t.Errorf("envelope %s: want the Proton code and no token", b)
	}
}

func TestRawCallsIdentifyAsPcbLab(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	dir := labEnv(t, f, "")
	run(t, "probe", "alive", "--state-dir", dir)
	run(t, "probe", "refresh", "--state-dir", dir)
	f.Mu.Lock()
	defer f.Mu.Unlock()
	n := 0
	for _, s := range f.Log {
		if s.Path == "/core/v4/users" || s.Path == "/auth/v4/refresh" {
			n++
			if !strings.HasPrefix(s.UserAgent, "pcb-lab/") {
				t.Errorf("%s %s sent User-Agent %q, want pcb-lab/<version>", s.Method, s.Path, s.UserAgent)
			}
		}
	}
	if n < 3 {
		t.Fatalf("only %d raw calls seen", n)
	}
}

func TestUsageContractOfEveryLabCommand(t *testing.T) {
	clitest.CheckUsageContract(t, newRoot)
}

func TestNestedCommandNameAgreesOnSuccessAndFailure(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	dir := labEnv(t, f, "external-drive-x@1.0.0")
	_, ok := run(t, "probe", "alive", "--state-dir", dir)
	if ok["command"] != "probe alive" {
		t.Errorf("success command = %v, want %q", ok["command"], "probe alive")
	}
	code, failed := run(t, "probe", "alive", "--state-dir", t.TempDir())
	if code == exitcode.OK || failed["command"] != "probe alive" {
		t.Errorf("failure: code %d command %v, want a failure named %q", code, failed["command"], "probe alive")
	}
}

func TestWaitForEditsIgnoresEOFAndEndsOnALine(t *testing.T) {
	const wait = 150 * time.Millisecond
	start := time.Now()
	if err := waitForEdits(t.Context(), strings.NewReader(""), wait, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < wait {
		t.Errorf("empty stdin cut the wait short after %s, want the full %s", d, wait)
	}
	start = time.Now()
	if err := waitForEdits(t.Context(), strings.NewReader("\n"), time.Minute, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("a line on stdin did not end the wait (%s)", d)
	}
}

func TestProbeInvitationAlarmNeedsYesAndMakesNoRequest(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	dir := labEnv(t, f, "web-calendar@5.0.1")
	before := f.Requests
	code, env := run(t, "probe", "invitation-alarm", "--state-dir", dir, "--calendar", "c1", "--event", "e1", "--minutes", "15")
	if code != exitcode.Usage || env["ok"] != false {
		t.Fatalf("code %d, envelope %v; want Usage", code, env)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Requests != before {
		t.Errorf("%d request(s) made without --yes", f.Requests-before)
	}
}

func TestProbeMailAccessAndRowsNeedStateDir(t *testing.T) {
	for _, args := range [][]string{
		{"probe", "mail-access"},
		{"probe", "invitation-rows", "--calendar", "c1", "--since", "2026-01-01T00:00:00Z"},
		{"probe", "invitation-alarm", "--calendar", "c1", "--event", "e1", "--minutes", "5", "--yes"},
	} {
		if code, _ := run(t, args...); code != exitcode.Usage {
			t.Errorf("%v without --state-dir: code %d, want Usage", args, code)
		}
	}
}

func TestProbeMailAccessJSON(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{Replies: map[string]labtest.Reply{
		"GET /mail/v4/messages":          labtest.R(403, `{"Code":9101,"Error":"scope"}`),
		"GET /core/v4/events/latest":     labtest.R(200, `{"Code":1000,"EventID":"ev1"}`),
		"GET /core/v4/events/ev1":        labtest.R(200, `{"Code":1000}`),
		"GET /calendar/v1/user-settings": labtest.R(200, `{"Code":1000,"CalendarUserSettings":{"AutoImportInvite":0}}`),
		"GET /core/v4/auth/scopes":       labtest.R(200, `{"Code":1000,"Scopes":["self","mail"]}`),
	}})
	dir := labEnv(t, f, "web-calendar@5.0.1")
	rec := t.TempDir()
	code, env := run(t, "probe", "mail-access", "--state-dir", dir, "--record-dir", rec)
	if code != exitcode.OK || env["ok"] != true {
		t.Fatalf("code %d, envelope %v", code, env)
	}
	data := env["data"].(map[string]any)
	if data["messages"].(map[string]any)["code"] != float64(9101) || data["auto_import_invite"] != float64(0) {
		t.Errorf("data = %v", data)
	}
	if fmt.Sprint(data["session_scopes"]) != "[self mail]" || data["has_mail_scope_session"] != true ||
		data["auth_scopes"].(map[string]any)["status"] != float64(200) {
		t.Errorf("session scopes in data = %v", data)
	}
}

// invitation-rsvp writes and sends email: without --yes it is a bad
// invocation and makes no request at all.
func TestInvitationRSVPNeedsYes(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	dir := labEnv(t, f, "")
	t.Setenv("PCB_LAB_USERNAME", labtest.User)
	t.Setenv("PCB_LAB_PASSWORD", labtest.Pass)
	f.Mu.Lock()
	before := f.Requests
	f.Mu.Unlock()
	for _, args := range [][]string{
		{"--calendar", "c1", "--event", "e1", "--answer", "accepted", "--transport", "drafts"},
		{"--calendar", "c1", "--event", "e1", "--answer", "maybe", "--transport", "drafts", "--yes"},
		{"--calendar", "c1", "--event", "e1", "--answer", "accepted", "--transport", "smtp", "--yes"},
		{"--event", "e1", "--answer", "accepted", "--transport", "direct", "--yes"},
	} {
		code, env := run(t, append([]string{"probe", "invitation-rsvp", "--state-dir", dir}, args...)...)
		if code != exitcode.Usage || env["ok"] != false {
			t.Errorf("%v: code %d, envelope %v; want Usage", args, code, env)
		}
	}
	if code, _ := run(t, "probe", "invitation-rsvp", "--calendar", "c1", "--event", "e1", "--answer", "accepted",
		"--transport", "drafts", "--yes"); code != exitcode.Usage {
		t.Errorf("without --state-dir: code %d, want Usage", code)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if f.Requests != before {
		t.Errorf("%d request(s) made by refused invocations", f.Requests-before)
	}
}

// With --yes it answers the invitation and prints each step.
func TestInvitationRSVPRuns(t *testing.T) {
	f := labtest.NewFront(t, &labtest.Front{})
	cal := f.Backend.AddCalendar(labtest.User, protontest.Calendar{Name: "Personal"})
	dir := labEnv(t, f, "")
	t.Setenv("PCB_LAB_USERNAME", labtest.User)
	t.Setenv("PCB_LAB_PASSWORD", labtest.Pass)
	ev := f.Backend.AddEvent(cal, protontest.Event{UID: "cli-rsvp@example.test", Start: 1797000000, End: 1797003600,
		Card: "DTSTAMP:20261201T000000Z\r\nDTSTART:20261218T090000Z\r\nDTEND:20261218T100000Z\r\nSUMMARY:S\r\n" +
			"ORGANIZER:mailto:o@example.test\r\nATTENDEE;X-PM-TOKEN=tok;PARTSTAT=NEEDS-ACTION:mailto:" + labEmail(t, f, dir)})
	code, env := run(t, "probe", "invitation-rsvp", "--state-dir", dir, "--calendar", cal, "--event", ev,
		"--answer", "declined", "--transport", "drafts", "--yes")
	if code != exitcode.OK || env["ok"] != true {
		t.Fatalf("code %d, envelope %v", code, env)
	}
	d := env["data"].(map[string]any)
	if d["draft_state_after"] != "sent" || d["attendee_put"].(map[string]any)["code"] != float64(1000) ||
		d["upgrade"].(map[string]any)["skipped"] == nil {
		t.Errorf("data = %v", d)
	}
	if calls := f.Backend.AttendeeCalls(); len(calls) != 1 || calls[0].Status != 2 {
		t.Errorf("attendee calls = %+v, want declined (2)", calls)
	}
}

// labEmail is the lab user's first address, read on the saved session.
func labEmail(t *testing.T, f *labtest.Front, dir string) string {
	t.Helper()
	s, err := session.Resume(t.Context(), session.Options{BaseURL: f.URL, StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.API(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, addrs, err := keys.Fetch(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if strings.HasPrefix(a.Email, labtest.User+"@") {
			return a.Email
		}
	}
	t.Fatal("no lab address")
	return ""
}
