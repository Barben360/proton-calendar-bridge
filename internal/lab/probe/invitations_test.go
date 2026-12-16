package probe_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/lab/labtest"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/probe"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/record"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
)

func resumed(t *testing.T, f *labtest.Front) *session.Session {
	t.Helper()
	s, err := session.Resume(t.Context(), loggedIn(t, f, "web-calendar@5.0.1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func okMail() map[string]labtest.Reply {
	return map[string]labtest.Reply{
		"GET /mail/v4/messages": labtest.R(200, `{"Code":1000,"Total":1,"Messages":[{"ID":"m1","Subject":"secret subject",
			"AttachmentInfo":{"text/calendar":{"attachment":1}},"Sender":{"Address":"x@y","Name":"n","IsProton":1}}]}`),
		"GET /core/v4/events/latest":     labtest.R(200, `{"Code":1000,"EventID":"ev1"}`),
		"GET /core/v4/events/ev1":        labtest.R(200, `{"Code":1000,"EventID":"ev2","Messages":[{"ID":"m1"}]}`),
		"GET /calendar/v1/user-settings": labtest.R(200, `{"Code":1000,"CalendarUserSettings":{"AutoImportInvite":1}}`),
		"GET /core/v4/auth/scopes":       labtest.R(200, `{"Code":1000,"Scopes":["self","user","mail","calendar"]}`),
	}
}

// The saved list is the login answer's, from before two-factor (issue
// #133): the probe also reads the session's scopes as Proton holds them
// now, through the session's own token, and reports both lists.
func TestMailAccessReadsTheSessionScopes(t *testing.T) {
	t.Parallel()
	f := labtest.NewFront(t, &labtest.Front{Replies: okMail()})
	s := resumed(t, f)
	s.Scopes = []string{"self", "user", "twofactor"}
	rec := &record.Recorder{Dir: t.TempDir()}
	f.Mu.Lock()
	loginsBefore := f.AuthCalls
	f.Mu.Unlock()

	res, err := probe.MailAccess(t.Context(), s, rec)
	if err != nil {
		t.Fatal(err)
	}
	if res.HasMailScope || strings.Join(res.Scopes, ",") != "self,user,twofactor" {
		t.Errorf("login scopes %v, mail %v; want the saved list, without mail", res.Scopes, res.HasMailScope)
	}
	if strings.Join(res.SessionScopes, ",") != "self,user,mail,calendar" || !res.HasMailScopeSession {
		t.Errorf("session scopes %v, mail %v; want Proton's answer, with mail", res.SessionScopes, res.HasMailScopeSession)
	}
	if res.AuthScopes.Path != "/core/v4/auth/scopes" || res.AuthScopes.Status != 200 || res.AuthScopes.Code != 1000 {
		t.Errorf("AuthScopes = %+v", res.AuthScopes)
	}
	f.Mu.Lock()
	var auth string
	for _, seen := range f.Log {
		if seen.Path == "/core/v4/auth/scopes" {
			auth = seen.Authorization
		}
	}
	logins := f.AuthCalls - loginsBefore
	f.Mu.Unlock()
	if auth == "" || logins != 0 {
		t.Errorf("scopes request authorization %q, %d logins; want the saved session's token and no login", auth, logins)
	}
	files, _ := filepath.Glob(filepath.Join(rec.Dir, "*auth-scopes*.json"))
	if len(files) != 1 {
		t.Fatalf("recorded scopes files %v, want one", files)
	}
	if b, err := os.ReadFile(files[0]); err != nil || !strings.Contains(string(b), `"calendar"`) || !strings.Contains(string(b), `"status": 200`) && !strings.Contains(string(b), `"status":200`) {
		t.Errorf("recorded scopes: %s, %v", b, err)
	}
}

// A refused scopes request is a measurement: its status and code are
// reported, no list, and the probe still measures the rest.
func TestMailAccessScopesRefused(t *testing.T) {
	t.Parallel()
	r := okMail()
	r["GET /core/v4/auth/scopes"] = labtest.R(403, `{"Code":9101,"Error":"insufficient scope"}`)
	f := labtest.NewFront(t, &labtest.Front{Replies: r})
	s := resumed(t, f)
	s.Scopes = []string{"full", "mail"}

	res, err := probe.MailAccess(t.Context(), s, nil)
	if err != nil {
		t.Fatalf("a refusal is a measurement, got error %v", err)
	}
	if res.AuthScopes.Status != 403 || res.AuthScopes.Code != 9101 || !res.AuthScopes.Failed() {
		t.Errorf("AuthScopes = %+v", res.AuthScopes)
	}
	if res.SessionScopes != nil || res.HasMailScopeSession {
		t.Errorf("session scopes %v, mail %v from a refused request", res.SessionScopes, res.HasMailScopeSession)
	}
	if !res.HasMailScope || res.Messages.Code != 1000 || !res.AttachmentInfo || res.AutoImportInvite == nil {
		t.Errorf("the rest was not measured: %+v", res)
	}
}

func TestMailAccessReportsFieldsNotValues(t *testing.T) {
	t.Parallel()
	f := labtest.NewFront(t, &labtest.Front{Replies: okMail()})
	s := resumed(t, f)
	s.Scopes = []string{"full", "mail"}
	rec := &record.Recorder{Dir: t.TempDir()}

	res, err := probe.MailAccess(t.Context(), s, rec)
	if err != nil {
		t.Fatal(err)
	}
	if !res.AttachmentInfo || !res.SenderIsProton || !res.HasMailScope || !res.CoreEventHasMessages {
		t.Errorf("result = %+v", res)
	}
	if !strings.Contains(strings.Join(res.MessageFields, ","), "Subject") {
		t.Errorf("MessageFields = %v, want Subject among them", res.MessageFields)
	}
	if res.Messages.Status != 200 || res.CoreEvents.Code != 1000 || res.Settings.Code != 1000 {
		t.Errorf("accesses = %+v %+v %+v", res.Messages, res.CoreEvents, res.Settings)
	}
	files, _ := filepath.Glob(filepath.Join(rec.Dir, "*.json"))
	if len(files) != 5 {
		t.Errorf("recorded %d files, want 5", len(files))
	}
	for _, name := range files {
		b, _ := os.ReadFile(name)
		for _, leak := range []string{"secret subject", "x@y"} {
			if strings.Contains(string(b), leak) {
				t.Errorf("%s holds %q", name, leak)
			}
		}
	}
}

func TestMailAccessMeasuresWithoutRecorder(t *testing.T) {
	t.Parallel()
	f := labtest.NewFront(t, &labtest.Front{Replies: okMail()})
	res, err := probe.MailAccess(t.Context(), resumed(t, f), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(res.MessageFields, ","), "Subject") || !res.AttachmentInfo || !res.SenderIsProton {
		t.Errorf("without --record-dir: %+v", res)
	}
}

func TestMailAccessInsufficientScope(t *testing.T) {
	t.Parallel()
	r := okMail()
	r["GET /mail/v4/messages"] = labtest.R(403, `{"Code":9101,"Error":"insufficient scope"}`)
	f := labtest.NewFront(t, &labtest.Front{Replies: r})
	s := resumed(t, f)
	s.Scopes = []string{"full"}

	res, err := probe.MailAccess(t.Context(), s, nil)
	if err != nil {
		t.Fatalf("a refusal is a measurement, got error %v", err)
	}
	if res.Messages.Code != 9101 || res.Messages.Status != 403 {
		t.Errorf("Messages = %+v", res.Messages)
	}
	if res.HasMailScope {
		t.Error("HasMailScope = true without a mail scope")
	}
	if res.AttachmentInfo || len(res.MessageFields) != 0 {
		t.Errorf("fields reported from a refused list: %+v", res)
	}
}

func TestMailAccessAutoImportInvite(t *testing.T) {
	t.Parallel()
	f := labtest.NewFront(t, &labtest.Front{Replies: okMail()})
	res, err := probe.MailAccess(t.Context(), resumed(t, f), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.AutoImportInvite == nil || *res.AutoImportInvite != 1 {
		t.Errorf("AutoImportInvite = %v, want 1", res.AutoImportInvite)
	}

	r := okMail()
	r["GET /calendar/v1/user-settings"] = labtest.R(200, `{"Code":1000,"CalendarUserSettings":{}}`)
	f = labtest.NewFront(t, &labtest.Front{Replies: r})
	res, err = probe.MailAccess(t.Context(), resumed(t, f), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.AutoImportInvite != nil {
		t.Errorf("AutoImportInvite = %d, want nil when absent", *res.AutoImportInvite)
	}
}

func TestInvitationRowsFacts(t *testing.T) {
	t.Parallel()
	const uid = "uid-one@example.org"
	f := labtest.NewFront(t, &labtest.Front{Replies: map[string]labtest.Reply{
		"GET /calendar/v1/c1/events": labtest.R(200, `{"Code":1000,"Total":3,"Events":[
		 {"ID":"e1","UID":"`+uid+`","CreateTime":100,"ModifyTime":2000,"IsOrganizer":0,
		  "AddressKeyPacket":"AAAA","AddressID":"a1","SharedKeyPacket":null,"CalendarKeyPacket":null,"SharedEventID":"s1","RecurrenceID":null,
		  "Attendees":[{"Status":3},{"Status":0}],"Notifications":null,
		  "SharedEvents":[{"Type":0},{"Type":2},{"Type":3}],"CalendarEvents":[{"Type":2}],"PersonalEvents":[{"Type":3}]},
		 {"ID":"e2","UID":"uid-two@example.org","CreateTime":101,"ModifyTime":2001,"IsOrganizer":1,
		  "SharedKeyPacket":"BBBB","CalendarKeyPacket":"CCCC","AddressKeyPacket":null,"AddressID":null,"RecurrenceID":1700000000,
		  "Attendees":[],"Notifications":[{"Type":1,"Trigger":"-PT15M"},{"Type":0,"Trigger":"-PT1H"}],
		  "SharedEvents":[{"Type":2},{"Type":6},{"Type":-1}],"CalendarEvents":[{"Type":2},{"Type":3},{"Type":7}],"PersonalEvents":[]},
		 {"ID":"e3","UID":"uid-three@example.org","CreateTime":102,"ModifyTime":2002,"Notifications":[],
		  "Attendees":[],"SharedEvents":[],"CalendarEvents":[]},
		 {"ID":"old","UID":"uid-old","CreateTime":1,"ModifyTime":5,"Attendees":[],"SharedEvents":[],"CalendarEvents":[]}]}`),
	}})
	s := resumed(t, f)
	rec := &record.Recorder{Dir: t.TempDir()}

	got, err := probe.InvitationRows(t.Context(), s, rec, "c1", time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ID != "e1" || got[1].ID != "e2" || got[2].ID != "e3" {
		t.Fatalf("rows = %+v, want e1, e2 and e3 (e old is before since)", got)
	}
	a, b := got[0], got[1]
	// Notifications read back: null (the calendar's defaults) stays apart
	// from an empty list (no alarm), and a list is counted.
	if a.Notifications != nil {
		t.Errorf("e1 notifications = %d, want null", *a.Notifications)
	}
	if b.Notifications == nil || *b.Notifications != 2 {
		t.Errorf("e2 notifications = %v, want 2", b.Notifications)
	}
	if n := got[2].Notifications; n == nil || *n != 0 {
		t.Errorf("e3 notifications = %v, want 0, not null", n)
	}
	if !a.HasAddressKeyPacket || !a.HasAddressID || a.HasSharedKeyPacket || a.HasCalendarKeyPacket || !a.HasSharedEventID || a.IsOrganizer != 0 {
		t.Errorf("e1 facts = %+v", a)
	}
	if !b.HasSharedKeyPacket || !b.HasCalendarKeyPacket || b.HasAddressKeyPacket || b.HasAddressID || b.RecurrenceID == nil || *b.RecurrenceID != 1700000000 {
		t.Errorf("e2 facts = %+v", b)
	}
	if len(a.Attendees) != 2 || a.Attendees[0].Status != 3 || a.Attendees[1].Status != 0 {
		t.Errorf("e1 attendees = %+v", a.Attendees)
	}
	for k, want := range map[string]int{"shared_clear": 1, "shared_signed": 1, "shared_encrypted_signed": 1, "shared_encrypted": 0, "calendar_signed": 1, "calendar_encrypted_signed": 0, "personal": 1} {
		if a.Parts[k] != want {
			t.Errorf("e1 parts[%s] = %d, want %d", k, a.Parts[k], want)
		}
	}
	// A Type outside 0-3 counts as unknown, never as a known kind (6&3
	// would be signed, 7&3 encrypted_signed).
	for k, want := range map[string]int{"calendar_encrypted_signed": 1, "calendar_signed": 1, "calendar_unknown": 1,
		"shared_signed": 1, "shared_encrypted": 0, "shared_unknown": 2, "personal": 0} {
		if b.Parts[k] != want {
			t.Errorf("e2 parts[%s] = %d, want %d (parts %v)", k, b.Parts[k], want, b.Parts)
		}
	}
	if _, ok := a.Parts["shared_unknown"]; ok {
		t.Errorf("e1 counts unknown parts: %v", a.Parts)
	}
	if !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(a.UID) || a.UID == b.UID {
		t.Errorf("uid hashes = %q, %q, want distinct 12-char hex", a.UID, b.UID)
	}
	files, _ := filepath.Glob(filepath.Join(rec.Dir, "*.json"))
	if len(files) != 1 {
		t.Fatalf("recorded %v", files)
	}
	if raw, _ := os.ReadFile(files[0]); strings.Contains(string(raw), "uid-one") {
		t.Error("the recording holds a UID")
	}
}

func TestInvitationAlarmBody(t *testing.T) {
	t.Parallel()
	var method, path, body string
	f := labtest.NewFront(t, &labtest.Front{})
	f.Intercept = func(m, p string, b []byte) (labtest.Reply, bool) {
		if strings.HasSuffix(p, "/personal") {
			method, path, body = m, p, string(b)
			return labtest.R(200, `{"Code":1000}`), true
		}
		return labtest.Reply{}, false
	}
	s := resumed(t, f)

	a, err := probe.InvitationAlarm(t.Context(), s, nil, "c1", "e1", 15)
	if err != nil {
		t.Fatal(err)
	}
	if !a.OK() || a.Status != 200 {
		t.Errorf("answer = %+v", a)
	}
	if method != "PUT" || path != "/calendar/v1/c1/events/e1/personal" {
		t.Errorf("request = %s %s", method, path)
	}
	if want := `{"Notifications":[{"Type":1,"Trigger":"-PT15M"}],"Color":null}`; strings.TrimSpace(body) != want {
		t.Errorf("body = %s, want %s", body, want)
	}
}

// The mail folders are listed as metadata: per folder at most limit
// messages, the newest first as Proton sends them; only the pcb test title
// of a subject leaves, never the rest of the subject nor an address.
func TestMailFoldersFacts(t *testing.T) {
	t.Parallel()
	f := labtest.NewFront(t, &labtest.Front{Replies: map[string]labtest.Reply{
		"GET /mail/v4/messages": labtest.R(200, `{"Code":1000,"Total":3,"Messages":[
		 {"ID":"m1","Time":1797182400,"Subject":"Invitation: pcb-e21 pro tb 1 @ Sun","Unread":1,"LabelIDs":["0","5"],"NumAttachments":1,
		  "Sender":{"Address":"boss@example.org","Name":"Boss","IsProton":1}},
		 {"ID":"m2","Time":1797182300,"Subject":"Private matters","Unread":0,"LabelIDs":["0"],"NumAttachments":0,
		  "Sender":{"Address":"friend@example.org","Name":"Friend","IsProton":0}},
		 {"ID":"m3","Time":1797182200,"Subject":"pcb-e20 old","Unread":0,"LabelIDs":["0"],"NumAttachments":0,"Sender":{"IsProton":0}}]}`),
	}})
	s := resumed(t, f)

	got, err := probe.MailFolders(t.Context(), s, 2)
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, fo := range got {
		labels = append(labels, fo.Label)
		if fo.Total != 3 || len(fo.Messages) != 2 {
			t.Errorf("%s: total %d, %d messages; want 3 and the limit, 2", fo.Label, fo.Total, len(fo.Messages))
		}
	}
	if strings.Join(labels, ",") != "inbox,spam,trash,all-mail" {
		t.Errorf("folders %v", labels)
	}
	m := got[0].Messages
	if m[0].TestTitle != "pcb-e21 pro tb 1" || m[0].Unread != 1 || m[0].NumAttachments != 1 || m[0].SenderIsProton != 1 ||
		!m[0].Time.Equal(time.Unix(1797182400, 0)) || strings.Join(m[0].LabelIDs, ",") != "0,5" {
		t.Errorf("first message = %+v", m[0])
	}
	if m[1].TestTitle != "" {
		t.Errorf("a subject without a test title gave %q", m[1].TestTitle)
	}
	out, _ := json.Marshal(got)
	for _, leak := range []string{"Private", "matters", "example.org", "Boss", "Invitation", "@ Sun"} {
		if strings.Contains(string(out), leak) {
			t.Errorf("the facts hold %q: %s", leak, out)
		}
	}
}
