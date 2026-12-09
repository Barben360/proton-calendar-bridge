package probe_test

import (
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
		"GET /core/v4/events/latest": labtest.R(200, `{"Code":1000,"EventID":"ev1"}`),
		"GET /core/v4/events/ev1":    labtest.R(200, `{"Code":1000,"EventID":"ev2","Messages":[{"ID":"m1"}]}`),
		"GET /settings/calendar":     labtest.R(200, `{"Code":1000,"CalendarUserSettings":{"AutoImportInvite":1}}`),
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
	if len(files) != 4 {
		t.Errorf("recorded %d files, want 4", len(files))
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
	r["GET /settings/calendar"] = labtest.R(200, `{"Code":1000,"CalendarUserSettings":{}}`)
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
		  "Attendees":[{"Status":3},{"Status":0}],
		  "SharedEvents":[{"Type":0},{"Type":2},{"Type":3}],"CalendarEvents":[{"Type":2}],"PersonalEvents":[{"Type":3}]},
		 {"ID":"e2","UID":"uid-two@example.org","CreateTime":101,"ModifyTime":2001,"IsOrganizer":1,
		  "SharedKeyPacket":"BBBB","CalendarKeyPacket":"CCCC","AddressKeyPacket":null,"AddressID":null,"RecurrenceID":1700000000,
		  "Attendees":[],"SharedEvents":[{"Type":2},{"Type":6},{"Type":-1}],"CalendarEvents":[{"Type":2},{"Type":3},{"Type":7}],"PersonalEvents":[]},
		 {"ID":"old","UID":"uid-old","CreateTime":1,"ModifyTime":5,"Attendees":[],"SharedEvents":[],"CalendarEvents":[]}]}`),
	}})
	s := resumed(t, f)
	rec := &record.Recorder{Dir: t.TempDir()}

	got, err := probe.InvitationRows(t.Context(), s, rec, "c1", time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "e1" || got[1].ID != "e2" {
		t.Fatalf("rows = %+v, want e1 and e2 (e old is before since)", got)
	}
	a, b := got[0], got[1]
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
