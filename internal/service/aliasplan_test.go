package service

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// The planner of the alias invitations, on the real files Google and Proton
// send (testdata/alias, anonymised) and one written as Outlook writes them.
// aliasCal plays Proton: it stores what each plan writes and serves it
// back, so that a test sends emails in order and reads the calendar.

const (
	guestAlias   = "guest@alias.example.org"
	aliasOrg     = "organizer@example.org"
	reverseAlias = "reverse@simplelogin.example.org"
)

// The dates of the files' series, as they recur before the series moves.
var (
	first22 = time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC).Unix() // 09:00 in Paris
	first23 = time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC).Unix()
	one22   = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC).Unix() // series2, 11:00 in Paris
)

// series is the key of a series' (or single event's) own row in an aliasCal.
const series = int64(0)

type aliasCal struct {
	t    *testing.T
	uid  string
	rows []cache.StoredRow
	rec  *store.AliasEvent
	d    Defaults
	made int
}

func newAliasCal(t *testing.T) *aliasCal { return &aliasCal{t: t, d: planDefaults(t)} }

func (a *aliasCal) group(uid string) Group {
	return OpenGroup(cache.Group{UID: uid, Rows: slices.Clone(a.rows)}, groupKeys(a.t))
}

// swap replaces one line start of a file: "SEQUENCE:0", "SEQUENCE:4".
type swap struct{ old, new string }

// forwarded is the email carrying the file name, edited.
func forwarded(t *testing.T, name string, edits ...swap) mail.Forwarded {
	t.Helper()
	ics, err := os.ReadFile(filepath.Join("testdata", "alias", name+".ics"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range edits {
		if !bytes.Contains(ics, []byte(e.old)) {
			t.Fatalf("%s holds no %q", name, e.old)
		}
		ics = bytes.ReplaceAll(ics, []byte(e.old), []byte(e.new))
	}
	return mail.Forwarded{
		ID: "msg-" + name, AddressID: meAddrID, Alias: guestAlias, ReverseAlias: reverseAlias, Sender: aliasOrg,
		Time: time.Date(2026, 12, 16, 13, 10, 0, 0, time.UTC), ICS: ics,
	}
}

func readMail(t *testing.T, f mail.Forwarded) aliasMail {
	t.Helper()
	m, err := readAliasMail(f, ownTest)
	if err != nil {
		t.Fatalf("readAliasMail: %v", err)
	}
	return m
}

// plan plans f over the calendar, which it leaves alone.
func (a *aliasCal) plan(f mail.Forwarded, adopt bool) aliasPlan {
	a.t.Helper()
	m := readMail(a.t, f)
	p, err := planAliasMail(a.group(m.UID), a.rec, m, adopt, a.d)
	if err != nil {
		a.t.Fatalf("planAliasMail: %v", err)
	}
	return p
}

// deliver plans f and applies the plan.
func (a *aliasCal) deliver(f mail.Forwarded) aliasPlan {
	a.t.Helper()
	p := a.plan(f, false)
	a.apply(p)
	return p
}

func (a *aliasCal) send(name string, edits ...swap) aliasPlan {
	a.t.Helper()
	return a.deliver(forwarded(a.t, name, edits...))
}

// apply stores p as Proton would and keeps its record. It fails on what
// Proton refuses (a changed date below its series' SEQUENCE) and on
// operations out of order: the series, its dates by RECURRENCE-ID, the
// deletes.
func (a *aliasCal) apply(p aliasPlan) {
	a.t.Helper()
	last := [2]int64{-1, 0}
	for _, op := range p.Write.Ops {
		rank := [2]int64{2, 0}
		if op.Delete != nil {
			n := len(a.rows)
			a.rows = slices.DeleteFunc(a.rows, func(r cache.StoredRow) bool { return r.ID == op.Delete.ID })
			if len(a.rows) != n-1 {
				a.t.Fatal("a delete of no row")
			}
		} else if rid := a.store(op); rid == nil {
			rank[0] = 0
		} else {
			rank = [2]int64{1, *rid}
		}
		if slices.Compare(last[:], rank[:]) > 0 {
			a.t.Errorf("operations out of order: %s", describe(p.Write))
		}
		last = rank
	}
	slices.SortStableFunc(a.rows, func(x, y cache.StoredRow) int { return cmp.Compare(ridKey(x), ridKey(y)) })
	if m := a.at(series); m != nil {
		for _, r := range a.rows {
			if d := a.at(ridKey(r)); d.seq < m.seq {
				a.t.Errorf("Proton refuses a date of SEQUENCE %d under a series of SEQUENCE %d", d.seq, m.seq)
			}
		}
	}
	a.rec = &p.Event
}

func ridKey(r cache.StoredRow) int64 {
	if r.RecurrenceID == nil {
		return series
	}
	return *r.RecurrenceID
}

// store creates or updates op's row and returns its recurrence ID.
func (a *aliasCal) store(op events.Op) *int64 {
	a.t.Helper()
	var body events.Body
	row := map[string]any{"Author": meEmail, "AddressID": meAddrID, "PersonalEvents": []any{}}
	at := len(a.rows)
	if op.Create != nil {
		body = *op.Create
		a.made++
		row["ID"], row["SharedKeyPacket"], row["CalendarKeyPacket"] = fmt.Sprintf("row-%d", a.made), body.SharedKeyPacket, body.CalendarKeyPacket
		a.rows = append(a.rows, cache.StoredRow{})
	} else {
		body = op.Update.Body
		if at = slices.IndexFunc(a.rows, func(r cache.StoredRow) bool { return r.ID == op.Update.ID }); at < 0 {
			a.t.Fatal("an update of no row")
		}
		var old map[string]any
		if err := json.Unmarshal(a.rows[at].Raw, &old); err != nil {
			a.t.Fatal(err)
		}
		row["ID"], row["SharedKeyPacket"], row["CalendarKeyPacket"] = old["ID"], old["SharedKeyPacket"], old["CalendarKeyPacket"]
	}
	for list, parts := range map[string]events.PartList{
		"SharedEvents": body.SharedEventContent, "CalendarEvents": body.CalendarEventContent, "AttendeesEvents": body.AttendeesEventContent,
	} {
		served := []map[string]any{}
		for _, p := range parts {
			served = append(served, map[string]any{"Type": p.Type, "Data": p.Data, "Signature": p.Signature, "Author": meEmail})
		}
		row[list] = served
	}
	attendees := []map[string]any{}
	for _, x := range body.Attendees {
		attendees = append(attendees, map[string]any{"ID": "att-" + x.Token, "Token": x.Token, "Status": x.Status, "Comment": x.Comment})
	}
	row["Attendees"], row["Notifications"], row["Color"], row["IsOrganizer"] = attendees, body.Notifications, body.Color, body.IsOrganizer
	in, err := ical.ParseLenient([]byte(body.SharedEventContent[0].Data))
	if err != nil {
		a.t.Fatalf("the signed part: %v", err)
	}
	stored := cache.StoredRow{ID: row["ID"].(string), UID: in.UID}
	for rid := range in.Exceptions {
		stored.RecurrenceID = &rid
	}
	a.uid = in.UID
	row["UID"], row["RecurrenceID"] = in.UID, stored.RecurrenceID
	if stored.Raw, err = json.Marshal(row); err != nil {
		a.t.Fatal(err)
	}
	a.rows[at] = stored
	return stored.RecurrenceID
}

// edit changes the fields of the row at rid, as the person does in Proton.
func (a *aliasCal) edit(rid int64, fields map[string]any) {
	a.t.Helper()
	for i, r := range a.rows {
		if ridKey(r) != rid {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal(r.Raw, &row); err != nil {
			a.t.Fatal(err)
		}
		for k, v := range fields {
			row[k] = v
		}
		raw, err := json.Marshal(row)
		if err != nil {
			a.t.Fatal(err)
		}
		a.rows[i].Raw = raw
		return
	}
	a.t.Fatal("no row to edit")
}

// answer records the person's answer on the row at rid.
func (a *aliasCal) answer(rid int64, status int, at time.Time) {
	a.t.Helper()
	list := []map[string]any{}
	for email, st := range a.at(rid).guests {
		if email == guestAlias {
			st = status
		}
		token := attendeeToken(a.uid, email)
		list = append(list, map[string]any{"ID": "att-" + token, "Token": token, "Status": st})
	}
	a.edit(rid, map[string]any{"Attendees": list})
	a.rec.AnsweredAt = at
}

// drop removes the row at rid, as Proton does to a series' dates.
func (a *aliasCal) drop(rid int64) {
	a.rows = slices.DeleteFunc(a.rows, func(r cache.StoredRow) bool { return ridKey(r) == rid })
}

// kept is a row as the calendar holds it, decrypted.
type kept struct {
	parts                string // every part's text
	comp                 ical.Component
	seq                  int
	summary, status      string
	start                time.Time
	guests               map[string]int // lower-case address → the row's status
	notifications, color string
	isOrganizer          string
}

// at is the row at rid, nil when there is none.
func (a *aliasCal) at(rid int64) *kept {
	a.t.Helper()
	for _, r := range a.group(a.uid).Rows {
		if ridKey(r.StoredRow) != rid {
			continue
		}
		if r.Placeholder {
			a.t.Fatal("a stored row does not open")
		}
		comp, err := ical.MergeEvent(texts(r.Event.Parts))
		if err != nil {
			a.t.Fatal(err)
		}
		k := &kept{comp: comp, guests: map[string]int{}, parts: string(bytes.Join(texts(r.Event.Parts), []byte("\n")))}
		k.seq, _ = sequence(comp)
		k.summary, k.status = value(comp, "SUMMARY"), value(comp, "STATUS")
		occ, _, err := ical.Expand(onceOnly(comp), nil, beginning, farFuture, time.UTC, 1)
		if err != nil || len(occ) != 1 {
			a.t.Fatalf("a stored row's times: %v", err)
		}
		k.start = occ[0].Start
		statuses := map[string]int{}
		for _, s := range r.Event.Attendees {
			statuses[s.Token] = s.Status
		}
		for _, p := range comp.Props() {
			if p.Name != "ATTENDEE" {
				continue
			}
			token, _ := p.Param("X-PM-TOKEN")
			st, ok := statuses[token]
			if !ok {
				a.t.Errorf("a guest's token has no status on the row")
			}
			k.guests[strings.ToLower(calAddress(p.Value))] = st
		}
		if len(statuses) != len(k.guests) {
			a.t.Errorf("%d statuses for %d guests", len(statuses), len(k.guests))
		}
		var raw struct{ Notifications, Color, IsOrganizer json.RawMessage }
		if err := json.Unmarshal(r.Raw, &raw); err != nil {
			a.t.Fatal(err)
		}
		k.notifications, k.color, k.isOrganizer = string(raw.Notifications), string(raw.Color), string(raw.IsOrganizer)
		return k
	}
	return nil
}

func value(c ical.Component, name string) string {
	p, _ := c.Get(name)
	return p.Value
}

// onceOnly is c without its recurrence: Expand then gives its own times.
func onceOnly(c ical.Component) ical.Component {
	out := ical.Component{Name: c.Name}
	for _, p := range c.Props() {
		switch p.Name {
		case "RRULE", "EXDATE", "RECURRENCE-ID":
		default:
			out.Items = append(out.Items, ical.Item{Prop: p})
		}
	}
	return out
}

// must is the row at rid, which has to exist.
func (a *aliasCal) must(rid int64) *kept {
	a.t.Helper()
	k := a.at(rid)
	if k == nil {
		a.t.Fatalf("no row at %d", rid)
	}
	return k
}

func wantKind(t *testing.T, p aliasPlan, want store.ActivityKind) {
	t.Helper()
	if p.Kind != want || p.Reason != "" {
		t.Errorf("kind %q (reason %q), want %q", p.Kind, p.Reason, want)
	}
}

// wantSilent asserts p writes nothing and shows nothing.
func wantSilent(t *testing.T, p aliasPlan) {
	t.Helper()
	wantKind(t, p, "")
	if len(p.Write.Ops) != 0 {
		t.Errorf("ops = %s, want none", describe(p.Write))
	}
}

func wantIgnored(t *testing.T, p aliasPlan, reason string) {
	t.Helper()
	if p.Kind != store.ActivityAliasIgnored || p.Reason != reason {
		t.Errorf("kind %q, reason %q; want ignored, %q", p.Kind, p.Reason, reason)
	}
	if len(p.Write.Ops) != 0 {
		t.Errorf("ops = %s, want none", describe(p.Write))
	}
}

func eventStart(t *testing.T, k *kept, want time.Time) {
	t.Helper()
	if !k.start.Equal(want) {
		t.Errorf("starts %v, want %v", k.start.UTC(), want)
	}
}

func utc(d, h int) time.Time { return time.Date(2026, 12, d, h, 0, 0, 0, time.UTC) }

func TestAttendeeToken(t *testing.T) {
	// printf %s 'u1@pcb.testguest@alias.example.org' | sha1sum
	const want = "1328adabd15698075ad3f1f9427cc03c2ec9b773"
	if got := attendeeToken("u1@pcb.test", "Guest@Alias.example.org"); got != want {
		t.Errorf("token %s, want %s", got, want)
	}
}

func TestAliasRequestAdds(t *testing.T) {
	a := newAliasCal(t)
	p := a.send("event-renamed")
	wantKind(t, p, store.ActivityAliasAdded)
	onlyCreate(t, p.Write)
	if !p.Write.Created {
		t.Error("the plan does not say that the event is new")
	}
	k := a.must(series)
	eventStart(t, k, utc(21, 15))
	if k.summary != "answer 1 renamed" || k.status != "CONFIRMED" {
		t.Errorf("summary %q, status %q", k.summary, k.status)
	}
	if k.guests[guestAlias] != events.StatusAccepted || k.guests[aliasOrg] != events.StatusAccepted || len(k.guests) != 2 {
		t.Errorf("guests %v, want both accepted as the file says", k.guests)
	}
	for _, email := range []string{guestAlias, aliasOrg} {
		line, _ := attendeeLine(k.comp, email)
		if token, _ := line.Param("X-PM-TOKEN"); token != attendeeToken(a.uid, email) {
			t.Errorf("a guest's token is %q", token)
		}
	}
	if k.notifications != "null" || k.color != "null" || k.isOrganizer != "0" {
		t.Errorf("Notifications %s, Color %s, IsOrganizer %s; want null, null, 0", k.notifications, k.color, k.isOrganizer)
	}
	if strings.Contains(k.parts, "VALARM") {
		t.Error("the organizer's alarms are stored")
	}
	e := p.Event
	if e.UID != a.uid || e.Alias != guestAlias || e.ReverseAlias != reverseAlias || e.MailboxID != meAddrID || e.Organizer != aliasOrg || e.Sender != aliasOrg || e.Adding {
		t.Errorf("the record's identity is wrong (Adding %v)", e.Adding)
	}
	if e.Series == nil || e.Series.Sequence != 0 || !e.Series.Stamp.Equal(time.Date(2026, 12, 16, 13, 9, 50, 0, time.UTC)) {
		t.Errorf("the record's version is %+v", e.Series)
	}
	if want := utc(21, 15).Add(30 * time.Minute); !e.Ends.Equal(want) {
		t.Errorf("Ends %v, want %v", e.Ends, want)
	}
	if e.Digest != ical.SharedSignedDigest(k.comp) {
		t.Error("the record's digest is not the stored event's")
	}
	if !e.RestoreUntil.IsZero() {
		t.Error("RestoreUntil is set for an event without dates")
	}
}

func TestAliasUpdateKeepsColourAndAlarms(t *testing.T) {
	a := newAliasCal(t)
	a.send("event-renamed")
	a.edit(series, map[string]any{"Color": "#415DF0", "Notifications": []map[string]any{{"Type": 1, "Trigger": "-PT10M"}, {"Type": 0, "Trigger": "-PT1H"}}})
	p := a.send("event-moved")
	wantKind(t, p, store.ActivityAliasUpdated)
	onlyUpdate(t, p.Write, "row-1")
	k := a.must(series)
	eventStart(t, k, utc(21, 16))
	if k.color != `"#415DF0"` || k.notifications != `[{"Type":1,"Trigger":"-PT10M"},{"Type":0,"Trigger":"-PT1H"}]` {
		t.Errorf("Color %s, Notifications %s: what the person set is lost", k.color, k.notifications)
	}
	if k.seq != 1 || p.Event.Series.Sequence != 1 {
		t.Errorf("SEQUENCE %d, record %d; want 1", k.seq, p.Event.Series.Sequence)
	}
	// A date added later looks like its series.
	b := newAliasCal(t)
	b.send("series-renamed")
	b.edit(series, map[string]any{"Color": "#415DF0", "Notifications": []map[string]any{{"Type": 1, "Trigger": "-PT10M"}}})
	b.send("series-renamed-moved-date")
	if k := b.must(first22); k.color != `"#415DF0"` || k.notifications != `[{"Type":1,"Trigger":"-PT10M"}]` {
		t.Errorf("a new date has Color %s, Notifications %s; want its series'", k.color, k.notifications)
	}
}

// What the person notes on the event (COMMENT, the calendar's own part)
// stays; a COMMENT of the organizer never takes its place, nor blocks the
// update of a row that has no such part.
func TestAliasUpdateKeepsNotes(t *testing.T) {
	a := newAliasCal(t)
	a.send("event-renamed", swap{"SUMMARY:answer", "COMMENT:from the organizer\nSUMMARY:answer"})
	a.send("event-moved", swap{"SUMMARY:answer", "COMMENT:from the organizer\nSUMMARY:answer"})
	k := a.must(series)
	eventStart(t, k, utc(21, 16))
	if strings.Contains(k.parts, "COMMENT") {
		t.Error("the organizer's COMMENT is stored")
	}
	noted := group(t, seed{id: "row-m", parts: map[ical.PartKind]string{
		ical.SharedSigned:      frag("UID:"+planUID, stamp, "SEQUENCE:0", "DTSTART:20261221T150000Z", "DTEND:20261221T153000Z", "ORGANIZER:mailto:"+aliasOrg),
		ical.SharedEncrypted:   frag("UID:"+planUID, stamp, "SUMMARY:old"),
		ical.CalendarSigned:    frag("UID:"+planUID, stamp, "STATUS:CONFIRMED"),
		ical.CalendarEncrypted: frag("UID:"+planUID, stamp, "COMMENT:my note"),
		ical.Attendees:         frag("UID:"+planUID, stamp, "ATTENDEE;X-PM-TOKEN=old:mailto:"+guestAlias),
	}, attendees: `[{"ID":"a","Token":"old","Status":3}]`})
	m := readMail(t, forwarded(t, "event-moved", swap{"e20d5884aa865995ca5f@example.org", planUID}))
	p, err := planAliasMail(noted, nil, m, true, planDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	o := open(t, onlyUpdate(t, p.Write, "row-m"), &noted.Rows[0].StoredRow)
	if got := lineOf(o.parts[ical.CalendarEncrypted], "COMMENT"); got != "COMMENT:my note" {
		t.Errorf("the person's note is %q", got)
	}
	if strings.Contains(o.parts[ical.Attendees], "X-PM-TOKEN=old") {
		t.Error("the guest keeps a token that is not the one sent with its status")
	}
}

func TestAliasUpdateNewGuest(t *testing.T) {
	a := newAliasCal(t)
	a.send("event-renamed")
	a.send("event-moved", swap{"X-MICROSOFT-CDO", "ATTENDEE;PARTSTAT=TENTATIVE;CN=New:mailto:new@example.org\nX-MICROSOFT-CDO"})
	if k := a.must(series); len(k.guests) != 3 || k.guests["new@example.org"] != events.StatusTentative {
		t.Errorf("guests %v, want the new one, tentative", k.guests)
	}
	// What a guest wrote with its answer stays, its line follows the
	// organizer's, and a guest the organizer removes leaves.
	var list []map[string]any
	for email, st := range a.must(series).guests {
		token := attendeeToken(a.uid, email)
		list = append(list, map[string]any{"ID": "att-" + token, "Token": token, "Status": st, "Comment": map[string]any{"Message": email}})
	}
	a.edit(series, map[string]any{"Attendees": list})
	p := a.send("event-moved", swap{"SEQUENCE:1", "SEQUENCE:2"}, swap{"ROLE=REQ-PARTICIPANT", "ROLE=OPT-PARTICIPANT"})
	k := a.must(series)
	if len(k.guests) != 2 {
		t.Errorf("guests %v, want the removed one gone", k.guests)
	}
	if line, _ := attendeeLine(k.comp, aliasOrg); !strings.Contains(line.Params, "ROLE=OPT-PARTICIPANT") {
		t.Error("a guest's line is not the organizer's new one")
	}
	for _, x := range p.Write.Ops[0].Update.Body.Attendees {
		if !strings.Contains(string(x.Comment), "Message") {
			t.Error("a guest's comment is lost")
		}
	}
}

func TestAliasOlderOrEqualDoesNothing(t *testing.T) {
	for name, edits := range map[string][]swap{
		"lower SEQUENCE, later DTSTAMP":  {{"DTSTAMP:20261216T130950Z", "DTSTAMP:20261217T000000Z"}},
		"same SEQUENCE, equal DTSTAMP":   {{"SEQUENCE:0", "SEQUENCE:1"}, {"DTSTAMP:20261216T130950Z", "DTSTAMP:20261216T131131Z"}},
		"same SEQUENCE, earlier DTSTAMP": {{"SEQUENCE:0", "SEQUENCE:1"}},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAliasCal(t)
			a.send("event-moved")
			f := forwarded(t, "event-renamed", edits...)
			f.ReverseAlias = "other@simplelogin.example.org"
			p := a.deliver(f)
			wantSilent(t, p)
			if p.Event.ReverseAlias != reverseAlias || p.Event.Series.Sequence != 1 || !p.Event.Series.Stamp.Equal(time.Date(2026, 12, 16, 13, 11, 31, 0, time.UTC)) {
				t.Errorf("an old email changed the record: %+v", p.Event.Series)
			}
		})
	}
	t.Run("same SEQUENCE, later DTSTAMP", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("event-moved")
		p := a.send("event-renamed", swap{"SEQUENCE:0", "SEQUENCE:1"}, swap{"DTSTAMP:20261216T130950Z", "DTSTAMP:20261216T131132Z"})
		wantKind(t, p, store.ActivityAliasUpdated)
		eventStart(t, a.must(series), utc(21, 15))
	})
}

func TestAliasAnswerOnUpdate(t *testing.T) {
	later := []swap{{"DTSTAMP:20261216T130950Z", "DTSTAMP:20261216T140000Z"}, {"SUMMARY:answer 1 renamed", "SUMMARY:again"}}
	needsAction := swap{"PARTSTAT=ACCEPTED;RSVP=TRUE;CN=Guest:mailto:guest", "PARTSTAT=NEEDS-ACTION;RSVP=TRUE;CN=Guest:mailto:guest"}
	for _, tt := range []struct {
		name  string
		file  string
		edits []swap
		at    time.Time // when the person answered
		want  int
	}{
		{"title, the file says accepted", "event-renamed", later, time.Date(2026, 12, 16, 13, 30, 0, 0, time.UTC), events.StatusAccepted},
		{"title, the file says nothing", "event-renamed", append(slices.Clone(later), needsAction), time.Date(2026, 12, 16, 13, 30, 0, 0, time.UTC), events.StatusTentative},
		{"time, the file says nothing", "event-moved", nil, time.Date(2026, 12, 16, 13, 11, 0, 0, time.UTC), events.StatusNeedsAction},
		{"title, written before the answer", "event-renamed", later, time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC), events.StatusTentative},
		{"time, written before the answer", "event-moved", nil, time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC), events.StatusTentative},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newAliasCal(t)
			a.send("event-renamed")
			a.answer(series, events.StatusTentative, tt.at)
			wantKind(t, a.send(tt.file, tt.edits...), store.ActivityAliasUpdated)
			k := a.must(series)
			if k.guests[guestAlias] != tt.want {
				t.Errorf("the alias's status is %d, want %d", k.guests[guestAlias], tt.want)
			}
			if k.guests[aliasOrg] != events.StatusAccepted {
				t.Errorf("the organizer's status is %d", k.guests[aliasOrg])
			}
			if !a.rec.AnsweredAt.Equal(tt.at) {
				t.Error("the record lost the answer's time")
			}
		})
	}
	// A date written before the person answered its series waits for an
	// answer, as the dates the answer reset: it does not show an older one.
	t.Run("a new date older than the series' answer", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed")
		a.answer(series, events.StatusDeclined, time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC))
		a.send("series-renamed-moved-date")
		if got := a.must(first22).guests[guestAlias]; got != events.StatusNeedsAction {
			t.Errorf("the new date's status is %d, want none yet", got)
		}
	})
}

func TestAliasSeriesThenDate(t *testing.T) {
	a := newAliasCal(t)
	wantKind(t, a.send("series-renamed"), store.ActivityAliasAdded)
	p := a.send("series-renamed-moved-date")
	wantKind(t, p, store.ActivityAliasUpdated)
	onlyCreate(t, p.Write)
	eventStart(t, a.must(series), utc(21, 8))
	eventStart(t, a.must(first22), utc(22, 13))
	// The date's SEQUENCE (1) says nothing of the series' (0): a newer
	// series of SEQUENCE 0 is applied, and the other way round.
	wantKind(t, a.send("series-renamed", swap{"DTSTAMP:20261216T130953Z", "DTSTAMP:20261216T140000Z"}, swap{"SUMMARY:series 1 renamed", "SUMMARY:again"}), store.ActivityAliasUpdated)
	if got := a.must(series).summary; got != "again" {
		t.Errorf("the series' summary is %q", got)
	}
	if v := a.rec.Dates[first22]; v.Sequence != 1 || a.rec.Series.Sequence != 0 {
		t.Errorf("recorded SEQUENCEs: date %d, series %d; want 1, 0", v.Sequence, a.rec.Series.Sequence)
	}
}

func TestAliasDateThenSeries(t *testing.T) {
	a := newAliasCal(t)
	p := a.send("series2-date-moved") // SEQUENCE 1
	wantKind(t, p, store.ActivityAliasAdded)
	if p.Event.Series != nil || !p.Event.Ends.Equal(utc(22, 14).Add(30*time.Minute)) {
		t.Errorf("a date alone: series %v, Ends %v", p.Event.Series, p.Event.Ends)
	}
	p = a.send("series2-request") // SEQUENCE 0
	wantKind(t, p, store.ActivityAliasUpdated)
	eventStart(t, a.must(series), utc(21, 10))
	eventStart(t, a.must(one22), utc(22, 14))
	if p.Event.Series == nil || p.Event.Series.Sequence != 0 || p.Event.Dates[one22].Sequence != 1 {
		t.Errorf("recorded: series %+v, date %d", p.Event.Series, p.Event.Dates[one22].Sequence)
	}
	// A date of a SEQUENCE below its series': applied, written at the
	// series', which Proton asks for; the record keeps the organizer's.
	a.send("series2-request", swap{"SEQUENCE:0", "SEQUENCE:4"}, swap{"SUMMARY:onedate 1", "SUMMARY:again"})
	a.send("series2-date-moved", swap{"SEQUENCE:1", "SEQUENCE:2"}, swap{"20261222T15", "20261222T16"})
	k := a.must(one22)
	eventStart(t, k, utc(22, 15))
	if k.seq != 4 || a.rec.Dates[one22].Sequence != 2 {
		t.Errorf("the date's SEQUENCE is %d, recorded %d; want 4, 2", k.seq, a.rec.Dates[one22].Sequence)
	}
}

// renamedSeries is the series with a moved date (the 22nd) and a cancelled
// one (the 23rd), as Google sends them after a change of title.
func renamedSeries(t *testing.T) *aliasCal {
	a := newAliasCal(t)
	a.send("series-renamed")
	a.send("series-renamed-moved-date")
	a.send("series-renamed-cancelled-date-no-alias")
	if len(a.rows) != 3 {
		t.Fatalf("precondition: %d rows, want the series and two dates", len(a.rows))
	}
	return a
}

func TestAliasSeriesMovedDropsDates(t *testing.T) {
	a := renamedSeries(t)
	wantKind(t, a.send("series-moved-1-cancel-date-seq2"), store.ActivityAliasCancelled)
	if k := a.must(first22); k.status != "CANCELLED" || k.seq != 2 {
		t.Errorf("the moved date: STATUS %s, SEQUENCE %d; want CANCELLED, 2", k.status, k.seq)
	}
	a.send("series-moved-2-cancel-date")
	p := a.send("series-moved-3-series-seq1")
	wantKind(t, p, store.ActivityAliasUpdated)
	if len(a.rows) != 1 {
		t.Errorf("%d rows, want the series alone", len(a.rows))
	}
	eventStart(t, a.must(series), utc(21, 9))
	if !p.Event.RestoreUntil.IsZero() {
		t.Error("RestoreUntil is set though no date is kept")
	}
	// Nothing to put back, and an email of a dropped date that comes late
	// (a retry) brings nothing back either.
	r, err := planAliasRestore(a.group(a.uid), *a.rec, a.d)
	if err != nil {
		t.Fatal(err)
	}
	wantSilent(t, r)
	wantSilent(t, a.send("series-renamed-moved-date"))
}

// One file holding the series and its dates, as RFC 5546 allows: each
// VEVENT is applied, and a date the file names outlives the series' move.
func TestAliasSeriesWithItsDates(t *testing.T) {
	const date = "BEGIN:VEVENT\nUID:e926d144fbb442937e87@example.org\nDTSTAMP:20261216T130953Z\nSEQUENCE:0\n" +
		"ORGANIZER:mailto:organizer@example.org\nATTENDEE;PARTSTAT=ACCEPTED:mailto:guest@alias.example.org\n" +
		"RECURRENCE-ID;TZID=Europe/Paris:20261222T090000\nDTSTART;TZID=Europe/Paris:20261222T140000\n" +
		"DTEND;TZID=Europe/Paris:20261222T143000\nSUMMARY:moved\nEND:VEVENT\nEND:VCALENDAR"
	both := swap{"END:VCALENDAR", date}
	a := newAliasCal(t)
	p := a.send("series-renamed", both)
	wantKind(t, p, store.ActivityAliasAdded)
	if got := describe(p.Write); got != "[create create]" {
		t.Fatalf("ops = %s", got)
	}
	eventStart(t, a.must(first22), utc(22, 13))
	a.send("series-renamed-cancelled-date-no-alias")
	a.send("series-moved-3-series-seq1", both) // the date's version is the one known
	if a.at(first23) != nil {
		t.Error("the date the file leaves out is still there")
	}
	k := a.must(first22)
	eventStart(t, k, utc(22, 13))
	if k.seq != 1 {
		t.Errorf("the date's SEQUENCE is %d, want its series' 1", k.seq)
	}
}

func TestAliasSeriesRenamedKeepsDates(t *testing.T) {
	renamed := []swap{{"SEQUENCE:0", "SEQUENCE:5"}, {"SUMMARY:series 1 renamed", "SUMMARY:again"}}
	check := func(t *testing.T, a *aliasCal, p aliasPlan) {
		t.Helper()
		wantKind(t, p, store.ActivityAliasUpdated)
		if k := a.must(series); k.seq != 5 || k.summary != "again" {
			t.Errorf("the series: SEQUENCE %d, summary %q", k.seq, k.summary)
		}
		k := a.must(first22)
		eventStart(t, k, utc(22, 13))
		if k.seq != 5 || k.summary != "series 1 renamed" || k.guests[guestAlias] != events.StatusAccepted || len(k.guests) != 2 {
			t.Errorf("the moved date: SEQUENCE %d, summary %q, guests %v", k.seq, k.summary, k.guests)
		}
		if k := a.must(first23); k.seq != 5 || k.status != "CANCELLED" {
			t.Errorf("the cancelled date: SEQUENCE %d, STATUS %s", k.seq, k.status)
		}
		if v := p.Event.Dates[first22]; v.Sequence != 1 {
			t.Errorf("the date's recorded SEQUENCE is %d, want the organizer's 1", v.Sequence)
		}
		if want := time.Date(2026, 12, 16, 13, 20, 0, 0, time.UTC); !p.Event.RestoreUntil.Equal(want) {
			t.Errorf("RestoreUntil %v, want the email's time and 10 minutes", p.Event.RestoreUntil)
		}
	}
	t.Run("the dates are there", func(t *testing.T) {
		a := renamedSeries(t)
		p := a.send("series-renamed", renamed...)
		if got := describe(p.Write); got != "[update:row-1 update:row-2 update:row-3]" {
			t.Errorf("ops = %s", got)
		}
		check(t, a, p)
	})
	// Proton deletes them as soon as the series' email arrives, so often
	// before pcb reads it.
	t.Run("Proton already deleted them", func(t *testing.T) {
		a := renamedSeries(t)
		a.drop(first22)
		a.drop(first23)
		check(t, a, a.send("series-renamed", renamed...))
	})
}

func TestAliasCancel(t *testing.T) {
	t.Run("a single event", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("event-renamed")
		before := a.must(series)
		p := a.send("event-cancelled", swap{"SUMMARY:answer 1 renamed", "SUMMARY:another"}, swap{"PARTSTAT=NEEDS-ACTION", "PARTSTAT=DECLINED"})
		wantKind(t, p, store.ActivityAliasCancelled)
		onlyUpdate(t, p.Write, "row-1")
		k := a.must(series)
		if k.status != "CANCELLED" || k.seq != 2 {
			t.Errorf("STATUS %s, SEQUENCE %d; want CANCELLED, 2", k.status, k.seq)
		}
		eventStart(t, k, before.start)
		if k.summary != before.summary || k.guests[guestAlias] != before.guests[guestAlias] || len(k.guests) != 2 {
			t.Errorf("the cancellation changed the content: %q, %v", k.summary, k.guests)
		}
		if !p.Event.Series.Cancelled || p.Event.Series.Sequence != 2 {
			t.Errorf("recorded %+v", p.Event.Series)
		}
		// The organizer may bring it back.
		a.send("event-moved", swap{"SEQUENCE:1", "SEQUENCE:3"})
		if k := a.must(series); k.status != "CONFIRMED" || a.rec.Series.Cancelled {
			t.Errorf("STATUS %s after a newer request", k.status)
		}
	})
	t.Run("one date", func(t *testing.T) {
		a := renamedSeries(t)
		p := a.send("series-moved-1-cancel-date-seq2") // names no guest, and the original time
		onlyUpdate(t, p.Write, "row-2")
		k := a.must(first22)
		if k.status != "CANCELLED" || k.seq != 2 || len(k.guests) != 2 || k.guests[guestAlias] != events.StatusAccepted {
			t.Errorf("STATUS %s, SEQUENCE %d, guests %v", k.status, k.seq, k.guests)
		}
		eventStart(t, k, utc(22, 13))
		if a.must(series).status != "CONFIRMED" || !a.rec.Dates[first22].Cancelled {
			t.Error("the series is cancelled, or the date not recorded so")
		}
	})
	t.Run("a date without a row", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed")
		p := a.send("series-renamed-cancelled-date-no-alias")
		wantKind(t, p, store.ActivityAliasCancelled)
		onlyCreate(t, p.Write)
		k := a.must(first23)
		eventStart(t, k, utc(23, 8))
		if k.status != "CANCELLED" || k.seq != 1 || k.summary != "series 1 renamed" || len(k.guests) != 2 || k.guests[guestAlias] != events.StatusAccepted || k.isOrganizer != "0" {
			t.Errorf("STATUS %s, SEQUENCE %d, summary %q, guests %v, IsOrganizer %s", k.status, k.seq, k.summary, k.guests, k.isOrganizer)
		}
		if _, ok := k.comp.Get("RRULE"); ok {
			t.Error("the date recurs")
		}
	})
	t.Run("a date the series does not have", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed")
		wantSilent(t, a.send("series-renamed-cancelled-date-no-alias", swap{"RECURRENCE-ID;TZID=Europe/Paris:20261223T090000", "RECURRENCE-ID;TZID=Europe/Paris:20261223T113000"}))
	})
	t.Run("a whole series", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-request")
		a.send("series2-date-moved")
		p := a.send("series2-cancelled") // names the series alone
		wantKind(t, p, store.ActivityAliasCancelled)
		for _, rid := range []int64{series, one22} {
			if k := a.must(rid); k.status != "CANCELLED" || k.seq != 2 {
				t.Errorf("row %d: STATUS %s, SEQUENCE %d; want CANCELLED, 2", rid, k.status, k.seq)
			}
		}
		eventStart(t, a.must(one22), utc(22, 14))
		// Put back after Proton deleted it, the date is still cancelled.
		a.drop(one22)
		r, err := planAliasRestore(a.group(a.uid), *a.rec, a.d)
		if err != nil {
			t.Fatal(err)
		}
		a.apply(r)
		if got := a.must(one22).status; got != "CANCELLED" {
			t.Errorf("the date came back with STATUS %s", got)
		}
	})
	t.Run("a whole series whose date Proton deleted", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-request")
		a.send("series2-date-moved")
		a.drop(one22)
		a.send("series2-cancelled")
		r, err := planAliasRestore(a.group(a.uid), *a.rec, a.d)
		if err != nil {
			t.Fatal(err)
		}
		a.apply(r)
		if got := a.must(one22).status; got != "CANCELLED" {
			t.Errorf("the date came back with STATUS %s", got)
		}
	})
	// The person is invited to one date, and the whole series is cancelled.
	t.Run("a series with one date here", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-date-moved")
		wantKind(t, a.send("series2-cancelled"), store.ActivityAliasCancelled)
		if k := a.must(one22); k.status != "CANCELLED" || k.seq != 2 || len(a.rows) != 1 {
			t.Errorf("STATUS %s, SEQUENCE %d, %d rows", k.status, k.seq, len(a.rows))
		}
		wantKind(t, a.send("series2-request", swap{"SEQUENCE:0", "SEQUENCE:3"}), store.ActivityAliasUpdated)
		if a.rec.Deleted || a.at(series) == nil {
			t.Error("the series, invited later, is not added")
		}
	})
	t.Run("an unknown event", func(t *testing.T) {
		a := newAliasCal(t)
		p := a.plan(forwarded(t, "event-cancelled"), true)
		wantSilent(t, p)
		if p.Event.UID != "" {
			t.Error("an unknown event's cancellation makes a record")
		}
	})
}

func TestAliasWhoMayChange(t *testing.T) {
	const tool = "booking@tool.example.org"
	for _, tt := range []struct {
		name, first, sender string
		ok                  bool
	}{
		{"the first sender", tool, "Booking@Tool.example.org", true},
		{"the organizer's address", tool, "Organizer@Example.org", true},
		{"another guest", tool, "other@example.org", false},
		{"no sender", tool, "", false},
		{"no sender, as the first email", "", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := newAliasCal(t)
			f := forwarded(t, "event-renamed")
			f.Sender = tt.first
			a.deliver(f)
			f = forwarded(t, "event-moved")
			f.Sender, f.ReverseAlias = tt.sender, "new@simplelogin.example.org"
			p := a.deliver(f)
			if !tt.ok {
				wantIgnored(t, p, "sent by someone else than the organizer")
				eventStart(t, a.must(series), utc(21, 15))
				if p.Event.ReverseAlias != reverseAlias || p.Event.Series.Sequence != 0 {
					t.Error("an ignored email changed the record")
				}
				return
			}
			wantKind(t, p, store.ActivityAliasUpdated)
			eventStart(t, a.must(series), utc(21, 16))
			if p.Event.ReverseAlias != f.ReverseAlias || p.Event.Sender != tt.first {
				t.Errorf("reverse alias %q, sender %q; want the new one, the first one", p.Event.ReverseAlias, p.Event.Sender)
			}
		})
	}
	// An accepted email without a Reply-To leaves the known one.
	a := newAliasCal(t)
	a.send("event-renamed")
	f := forwarded(t, "event-moved")
	f.ReverseAlias = ""
	if p := a.deliver(f); p.Event.ReverseAlias != reverseAlias {
		t.Errorf("reverse alias %q after an email without one", p.Event.ReverseAlias)
	}
}

func TestAliasIgnoredReasons(t *testing.T) {
	for _, tt := range []struct {
		name, reason string
		f            func() mail.Forwarded
	}{
		{"not iCalendar", "the email holds no invitation pcb can read", func() mail.Forwarded {
			f := forwarded(t, "event-renamed")
			f.ICS = []byte("hello")
			return f
		}},
		{"another METHOD", "the email holds no invitation pcb can read", func() mail.Forwarded {
			return forwarded(t, "event-renamed", swap{"METHOD:REQUEST", "METHOD:REPLY"})
		}},
		{"no METHOD", "the email holds no invitation pcb can read", func() mail.Forwarded {
			return forwarded(t, "event-renamed", swap{"METHOD:REQUEST\n", ""})
		}},
		{"no ORGANIZER", "the email holds no invitation pcb can read", func() mail.Forwarded {
			return forwarded(t, "event-renamed", swap{"ORGANIZER;CN=Guest:mailto:organizer@example.org\n", ""})
		}},
		{"the alias is no guest", "the alias is not among the guests", func() mail.Forwarded {
			f := forwarded(t, "event-renamed")
			f.Alias = "other@alias.example.org"
			return f
		}},
		{"the Proton address is a guest", "your Proton address is invited too: Proton adds it itself", func() mail.Forwarded {
			return forwarded(t, "event-renamed", swap{"X-MICROSOFT-CDO", "ATTENDEE:MAILTO:" + strings.ToUpper(meEmail) + "\nX-MICROSOFT-CDO"})
		}},
		{"the Proton address organizes it", "your Proton address is invited too: Proton adds it itself", func() mail.Forwarded {
			return forwarded(t, "event-renamed", swap{"ORGANIZER;CN=Guest:mailto:organizer@example.org", "ORGANIZER:mailto:" + meEmail})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readAliasMail(tt.f(), ownTest)
			var ignored aliasIgnored
			if !errors.As(err, &ignored) || ignored.Reason != tt.reason {
				t.Errorf("err = %v, want ignored for %q", err, tt.reason)
			}
		})
	}
	known := func(t *testing.T) *aliasCal {
		a := newAliasCal(t)
		a.send("event-renamed")
		return a
	}
	t.Run("an unknown sender", func(t *testing.T) {
		f := forwarded(t, "event-moved")
		f.Sender = "other@example.org"
		wantIgnored(t, known(t).plan(f, false), "sent by someone else than the organizer")
	})
	t.Run("another organizer", func(t *testing.T) {
		f := forwarded(t, "event-moved", swap{"ORGANIZER;CN=Guest:mailto:organizer@", "ORGANIZER;CN=Guest:mailto:boss@"})
		wantIgnored(t, known(t).plan(f, false), "it does not match the event in your calendar")
	})
	t.Run("another alias", func(t *testing.T) {
		f := forwarded(t, "event-moved", swap{"mailto:guest@alias", "mailto:second@alias"})
		f.Alias = "second@alias.example.org"
		wantIgnored(t, known(t).plan(f, false), "it does not match the event in your calendar")
	})
	t.Run("no record", func(t *testing.T) {
		a := known(t)
		a.rec = nil
		p := a.plan(forwarded(t, "event-moved"), false)
		wantIgnored(t, p, "the event was already in your calendar")
		if p.Event.UID != "" {
			t.Error("an event pcb did not add gets a record")
		}
	})
	t.Run("a recurrence", func(t *testing.T) {
		wantIgnored(t, newAliasCal(t).plan(forwarded(t, "series-renamed", swap{"COUNT=4", "COUNT=400"}), false), "Proton Calendar cannot store how it repeats")
	})
	t.Run("over", func(t *testing.T) {
		a := newAliasCal(t)
		a.d.Now = utc(21, 15).Add(30 * time.Minute) // its end
		p := a.plan(forwarded(t, "event-renamed"), false)
		wantIgnored(t, p, "the event is over")
		a.d.Now = a.d.Now.Add(-time.Second)
		wantKind(t, a.plan(forwarded(t, "event-renamed"), false), store.ActivityAliasAdded)
		// A series is over after its last date; an event already there is
		// updated whatever the time.
		a.d.Now = utc(23, 12)
		wantKind(t, a.plan(forwarded(t, "series-renamed"), false), store.ActivityAliasAdded)
		a = known(t)
		a.d.Now = utc(30, 0)
		wantKind(t, a.plan(forwarded(t, "event-moved"), false), store.ActivityAliasUpdated)
	})
}

func TestAliasUnwritableRecurrenceIgnored(t *testing.T) {
	const reason = "Proton Calendar cannot store how it repeats"
	for name, edit := range map[string]swap{
		"RDATE":               {"RRULE:FREQ=DAILY;COUNT=4", "RRULE:FREQ=DAILY;COUNT=4\nRDATE;TZID=Europe/Paris:20261230T090000"},
		"an RRULE":            {"RRULE:FREQ=DAILY;COUNT=4", "RRULE:FREQ=HOURLY;COUNT=4"},
		"a start off its own": {"RRULE:FREQ=DAILY;COUNT=4", "RRULE:FREQ=WEEKLY;BYDAY=TU;COUNT=4"}, // the 21st is a Monday
	} {
		t.Run(name, func(t *testing.T) {
			a := newAliasCal(t)
			wantIgnored(t, a.plan(forwarded(t, "series-renamed", edit), false), reason)
			// An update is ignored too, and the next email goes on.
			a.send("series-renamed")
			p := a.send("series-renamed", edit, swap{"SEQUENCE:0", "SEQUENCE:1"})
			wantIgnored(t, p, reason)
			if p.Event.Series.Sequence != 0 {
				t.Error("an ignored email changed the record")
			}
			wantKind(t, a.send("series-moved-3-series-seq1"), store.ActivityAliasUpdated)
		})
	}
	// Proton's own spelling of a rule is no refusal.
	a := newAliasCal(t)
	wantKind(t, a.send("series-renamed", swap{"RRULE:FREQ=DAILY;COUNT=4", "RRULE:FREQ=MONTHLY;COUNT=4;BYDAY=3MO"}), store.ActivityAliasAdded)
}

func TestAliasOutlookFile(t *testing.T) {
	a := newAliasCal(t)
	p := a.send("outlook-request")
	wantKind(t, p, store.ActivityAliasAdded)
	k := a.must(series)
	eventStart(t, k, time.Date(2027, 7, 5, 8, 0, 0, 0, time.UTC)) // 10:00 in Paris, summer time
	if start, _ := k.comp.Get("DTSTART"); start.Params != ";TZID=Europe/Paris" {
		t.Errorf("DTSTART's parameters are %q, want the IANA zone", start.Params)
	}
	if st, ok := k.guests[guestAlias]; !ok || st != events.StatusNeedsAction || len(k.guests) != 1 {
		t.Errorf("guests %v, want the alias", k.guests)
	}
	// The same moment in the winter of the series: 10:00 is 09:00 UTC.
	if want := time.Date(2027, 11, 15, 9, 30, 0, 0, time.UTC); !p.Event.Ends.Equal(want) {
		t.Errorf("Ends %v, want %v", p.Event.Ends.UTC(), want)
	}
	if p.Event.Organizer != "Organizer@example.org" {
		t.Errorf("organizer %q", p.Event.Organizer)
	}
	wantKind(t, a.send("outlook-request", swap{"SEQUENCE:0", "SEQUENCE:1"}), store.ActivityAliasUpdated)
}

func TestAliasProtonFile(t *testing.T) {
	a := newAliasCal(t)
	p := a.send("proton-request")
	wantKind(t, p, store.ActivityAliasAdded)
	check := func() {
		t.Helper()
		k := a.must(series)
		for _, name := range []string{"X-PM-SESSION-KEY", "X-PM-SHARED-EVENT-ID"} {
			if strings.Contains(k.parts, name) {
				t.Errorf("a stored part holds %s", name)
			}
		}
		// Unfolded: the line is longer than 75 octets.
		line, _ := attendeeLine(k.comp, guestAlias)
		if n := strings.Count(line.Params, "X-PM-TOKEN="); n != 1 {
			t.Errorf("the guest has %d tokens", n)
		}
		if token, _ := line.Param("X-PM-TOKEN"); token != attendeeToken(a.uid, guestAlias) {
			t.Errorf("the guest's token is %q, want pcb's own", token)
		}
	}
	check()
	a.send("proton-request", swap{"SEQUENCE:0", "SEQUENCE:1"})
	check()
	// Nor does the record of a changed date keep them.
	b := newAliasCal(t)
	p = b.send("proton-request", swap{"UID:", "RECURRENCE-ID;TZID=Europe/Paris:20261221T090000\nUID:"})
	for _, v := range p.Event.Dates {
		for _, name := range []string{"X-PM-SESSION-KEY", "X-PM-SHARED-EVENT-ID", "X-PM-TOKEN"} {
			if bytes.Contains(v.ICS, []byte(name)) {
				t.Errorf("the record holds %s", name)
			}
		}
	}
	if len(p.Event.Dates) != 1 {
		t.Errorf("%d dates recorded, want 1", len(p.Event.Dates))
	}
}

func TestAliasRestore(t *testing.T) {
	restore := func(t *testing.T, a *aliasCal) aliasPlan {
		t.Helper()
		p, err := planAliasRestore(a.group(a.uid), *a.rec, a.d)
		if err != nil {
			t.Fatal(err)
		}
		wantKind(t, p, "")
		return p
	}
	t.Run("a missing date comes back", func(t *testing.T) {
		a := renamedSeries(t)
		wantSilent(t, restore(t, a)) // nothing is missing
		a.drop(first22)
		p := restore(t, a)
		onlyCreate(t, p.Write)
		a.apply(p)
		k := a.must(first22)
		eventStart(t, k, utc(22, 13))
		if k.status != "CONFIRMED" || k.guests[guestAlias] != events.StatusAccepted || len(k.guests) != 2 {
			t.Errorf("STATUS %s, guests %v", k.status, k.guests)
		}
		wantSilent(t, restore(t, a))
	})
	t.Run("under a series of a higher SEQUENCE", func(t *testing.T) {
		a := renamedSeries(t)
		a.send("series-renamed", swap{"SEQUENCE:0", "SEQUENCE:5"})
		a.drop(first22)
		a.apply(restore(t, a)) // apply refuses a date below its series
		eventStart(t, a.must(first22), utc(22, 13))
	})
	t.Run("the person's answer on the date is kept", func(t *testing.T) {
		a := renamedSeries(t)
		a.answer(first22, events.StatusDeclined, time.Time{})
		a.send("series-renamed", swap{"SEQUENCE:0", "SEQUENCE:5"})
		a.drop(first22)
		a.apply(restore(t, a))
		if got := a.must(first22).guests[guestAlias]; got != events.StatusDeclined {
			t.Errorf("the date came back with status %d, want the one it had", got)
		}
	})
	t.Run("an answer to the series since resets it", func(t *testing.T) {
		a := renamedSeries(t)
		a.drop(first22)
		a.rec.AnsweredAt = time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
		a.apply(restore(t, a))
		if got := a.must(first22).guests[guestAlias]; got != events.StatusNeedsAction {
			t.Errorf("the date came back with status %d, want none yet", got)
		}
	})
	t.Run("not in EXDATE", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series-renamed", swap{"RRULE:FREQ=DAILY;COUNT=4", "RRULE:FREQ=DAILY;COUNT=4\nEXDATE;TZID=Europe/Paris:20261222T090000"})
		a.send("series-renamed-moved-date")
		a.drop(first22)
		wantSilent(t, restore(t, a))
	})
	t.Run("not in DeletedDates", func(t *testing.T) {
		a := renamedSeries(t)
		a.drop(first22)
		a.rec.DeletedDates = []int64{first22}
		wantSilent(t, restore(t, a))
	})
	t.Run("not without the series", func(t *testing.T) {
		a := renamedSeries(t)
		a.drop(first22)
		a.drop(series)
		wantSilent(t, restore(t, a))
	})
	t.Run("not a deleted event", func(t *testing.T) {
		a := renamedSeries(t)
		a.drop(first22)
		a.rec.Deleted = true
		wantSilent(t, restore(t, a))
	})
}

func TestAliasAdopt(t *testing.T) {
	logout := func(t *testing.T) *aliasCal {
		a := renamedSeries(t)
		a.rec = nil
		return a
	}
	t.Run("adopted", func(t *testing.T) {
		a := logout(t)
		f := forwarded(t, "series-renamed")
		f.ReverseAlias = "again@simplelogin.example.org"
		p := a.plan(f, true) // what the row holds already: nothing to write, a record to keep
		wantSilent(t, p)
		e := p.Event
		if e.UID != a.uid || e.Alias != guestAlias || e.Organizer != aliasOrg || e.ReverseAlias != f.ReverseAlias || e.Series == nil || e.Digest == "" || e.Ends.IsZero() {
			t.Fatalf("the adopted record is incomplete: series %v", e.Series)
		}
		if v := e.Dates[first22]; v.Sequence != 1 || v.Cancelled || !e.Dates[first23].Cancelled {
			t.Errorf("the adopted dates: %d, %v, %v", v.Sequence, v.Cancelled, e.Dates[first23].Cancelled)
		}
		// From then on it is pcb's: updated, its dates put back.
		a.apply(p)
		a.drop(first22)
		r, err := planAliasRestore(a.group(a.uid), *a.rec, a.d)
		if err != nil {
			t.Fatal(err)
		}
		a.apply(r)
		eventStart(t, a.must(first22), utc(22, 13))
		wantKind(t, a.send("series-moved-3-series-seq1"), store.ActivityAliasUpdated)
	})
	t.Run("by a newer email", func(t *testing.T) {
		a := logout(t)
		p := a.plan(forwarded(t, "series-moved-3-series-seq1"), true)
		wantKind(t, p, store.ActivityAliasUpdated)
		a.apply(p)
		eventStart(t, a.must(series), utc(21, 9))
	})
	t.Run("a row pcb may not write again", func(t *testing.T) {
		a := logout(t)
		breakSignature(a)
		wantIgnored(t, a.plan(forwarded(t, "series-moved-3-series-seq1"), true), "the event was already in your calendar")
	})
	refused := func(name string, adopt bool, change func(*mail.Forwarded)) {
		t.Run(name, func(t *testing.T) {
			f := forwarded(t, "series-moved-3-series-seq1")
			change(&f)
			p := logout(t).plan(f, adopt)
			wantIgnored(t, p, "the event was already in your calendar")
			if p.Event.UID != "" {
				t.Error("a record is made")
			}
		})
	}
	refused("not without adopt", false, func(*mail.Forwarded) {})
	refused("another organizer", true, func(f *mail.Forwarded) {
		f.ICS = bytes.ReplaceAll(f.ICS, []byte("ORGANIZER;CN=Guest:mailto:organizer@"), []byte("ORGANIZER;CN=Guest:mailto:boss@"))
	})
	refused("another alias", true, func(f *mail.Forwarded) {
		f.ICS, f.Alias = bytes.ReplaceAll(f.ICS, []byte("mailto:guest@"), []byte("mailto:second@")), "second@alias.example.org"
	})
}

// pcb stopped between the write and the record's confirmation: the rows are
// its own, and the same email is planned over them.
func TestAliasAddingOverItsRows(t *testing.T) {
	a := newAliasCal(t)
	first := a.send("event-renamed")
	a.rec.Adding = true
	p := a.deliver(forwarded(t, "event-renamed"))
	onlyUpdate(t, p.Write, "row-1")
	if p.Write.Created || p.Event.Adding {
		t.Errorf("Created %v, Adding %v; want false, false", p.Write.Created, p.Event.Adding)
	}
	wantKind(t, p, store.ActivityAliasAdded) // the activity the crash lost
	if len(a.rows) != 1 || !p.Event.Series.Stamp.Equal(first.Event.Series.Stamp) {
		t.Errorf("%d rows; recorded %+v", len(a.rows), p.Event.Series)
	}
	// No SEQUENCE comparison: not even with a record that knows a newer one.
	a.rec.Adding, a.rec.Series.Sequence = true, 9
	onlyUpdate(t, a.plan(forwarded(t, "event-renamed"), false).Write, "row-1")
	// An unknown sender stays one.
	f := forwarded(t, "event-renamed")
	f.Sender = "other@example.org"
	wantIgnored(t, a.plan(f, false), "sent by someone else than the organizer")
}

// The write of the first email failed: its record is there, no row is.
func TestAliasAddingWithoutRows(t *testing.T) {
	planned := newAliasCal(t).plan(forwarded(t, "event-renamed"), false).Event
	planned.Adding = true
	a := newAliasCal(t)
	a.rec = &planned
	p := a.plan(forwarded(t, "event-renamed"), false)
	wantKind(t, p, store.ActivityAliasAdded)
	onlyCreate(t, p.Write)
	// One older than what the record knows, the SEQUENCE being the same.
	wantSilent(t, a.plan(forwarded(t, "event-renamed", swap{"DTSTAMP:20261216T130950Z", "DTSTAMP:20261216T130949Z"}), false))
	// Cancelled meanwhile: the retried email must not add it.
	wantSilent(t, a.send("event-cancelled"))
	if !a.rec.Adding || !a.rec.Series.Cancelled {
		t.Errorf("Adding %v, recorded %+v", a.rec.Adding, a.rec.Series)
	}
	wantSilent(t, a.send("event-renamed"))
}

func TestAliasDeletedByThePerson(t *testing.T) {
	t.Run("marked already", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("event-renamed")
		a.rows, a.rec.Deleted = nil, true
		wantSilent(t, a.send("event-moved"))
		f := forwarded(t, "event-moved")
		f.Sender = "other@example.org"
		wantSilent(t, a.deliver(f))
	})
	t.Run("the series' row is gone", func(t *testing.T) {
		a := renamedSeries(t)
		a.drop(series)
		p := a.send("series-moved-3-series-seq1")
		wantSilent(t, p)
		if !p.Event.Deleted {
			t.Error("the record does not say so")
		}
	})
	t.Run("one date, then the series is invited", func(t *testing.T) {
		a := newAliasCal(t)
		a.send("series2-date-moved")
		a.drop(one22)
		p := a.send("series2-date-moved", swap{"SEQUENCE:1", "SEQUENCE:2"})
		wantSilent(t, p)
		if p.Event.Deleted || !slices.Equal(p.Event.DeletedDates, []int64{one22}) {
			t.Errorf("Deleted %v, DeletedDates %v; want the date alone", p.Event.Deleted, p.Event.DeletedDates)
		}
		p = a.send("series2-request")
		wantKind(t, p, store.ActivityAliasAdded)
		if len(a.rows) != 1 || a.at(series) == nil {
			t.Errorf("%d rows, want the series alone", len(a.rows))
		}
	})
}

// The deletion found out is recorded even when the email is ignored.
func TestAliasDeletionKeptByAnIgnoredEmail(t *testing.T) {
	a := newAliasCal(t)
	a.send("series2-date-moved")
	a.drop(one22)
	p := a.send("series2-request", swap{"COUNT=4", "COUNT=400"})
	wantIgnored(t, p, "Proton Calendar cannot store how it repeats")
	wantSilent(t, a.send("series2-date-moved", swap{"SEQUENCE:1", "SEQUENCE:2"}))
	if !slices.Equal(a.rec.DeletedDates, []int64{one22}) {
		t.Errorf("DeletedDates %v, want the date", a.rec.DeletedDates)
	}
}

// breakSignature leaves the series' calendar part with our signature over
// other bytes.
func breakSignature(a *aliasCal) {
	a.t.Helper()
	var row map[string]any
	if err := json.Unmarshal(a.rows[0].Raw, &row); err != nil {
		a.t.Fatal(err)
	}
	part := row["CalendarEvents"].([]any)[0].(map[string]any)
	part["Data"] = strings.Replace(part["Data"].(string), "CONFIRMED", "CANCELLED", 1)
	a.edit(series, map[string]any{"CalendarEvents": row["CalendarEvents"]})
}

// A row whose signature does not verify is never signed again as ours.
func TestAliasRowNotOurs(t *testing.T) {
	a := newAliasCal(t)
	a.send("event-renamed")
	breakSignature(a)
	for _, name := range []string{"event-moved", "event-cancelled"} {
		_, err := planAliasMail(a.group(a.uid), a.rec, readMail(t, forwarded(t, name)), false, a.d)
		refusedWith(t, err, RefuseUnverified)
	}
}

// The planner never changes the record it is given.
func TestAliasPlanLeavesTheRecord(t *testing.T) {
	a := renamedSeries(t)
	before, err := json.Marshal(a.rec)
	if err != nil {
		t.Fatal(err)
	}
	a.plan(forwarded(t, "series-moved-1-cancel-date-seq2"), false)
	a.plan(forwarded(t, "series-moved-3-series-seq1"), false)
	after, err := json.Marshal(a.rec)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("planning changed the stored record")
	}
}
