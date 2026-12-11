package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/mail"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// The planner is pure, so its tests build rows themselves: each stored row
// is sealed with cards.Seal under test keys (our address key signs, the
// calendar key receives the key packets), served in Proton's row shape and
// opened with OpenGroup, as the executor will. Outcomes are checked by
// opening the planned parts again with cards.Open and the same keys: the
// plaintext Proton would store, every signature verified. Keys are made
// here (x25519, fast) rather than borrowed from protontest, whose fake
// starts a Proton backend these tests never call.

const (
	planUID       = "u1@pcb.test"
	meEmail       = "me@pcb.test"
	strangerEmail = "stranger@pcb.test"
	meAddrID      = "addr-me"
	aliasEmail    = "me.alias@pcb.test"
	stamp         = "DTSTAMP:20261101T090000Z"
)

type planKeySet struct{ me, stranger, cal, otherCal *crypto.Key }

var planKeys = sync.OnceValues(func() (planKeySet, error) {
	gen := func(name, email string) (*crypto.Key, error) {
		k, err := crypto.GenerateKey(name, email, "x25519", 0)
		if err == nil {
			_, err = k.Serialize() // warm: go-crypto caches on the first serialisation
		}
		return k, err
	}
	var s planKeySet
	var err error
	for _, k := range []struct {
		dst         **crypto.Key
		name, email string
	}{
		{&s.me, "Me", meEmail}, {&s.stranger, "Stranger", strangerEmail},
		{&s.cal, "Calendar", "cal@pcb.test"}, {&s.otherCal, "Other calendar", "other@pcb.test"},
	} {
		if *k.dst, err = gen(k.name, k.email); err != nil {
			return s, err
		}
	}
	return s, nil
})

func ring(t *testing.T, k *crypto.Key) *crypto.KeyRing {
	t.Helper()
	kr, err := crypto.NewKeyRing(k)
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func keySet(t *testing.T) planKeySet {
	t.Helper()
	s, err := planKeys()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func groupKeys(t *testing.T) GroupKeys {
	s := keySet(t)
	me := ring(t, s.me)
	return GroupKeys{
		Calendar:  ring(t, s.cal),
		Addresses: map[string]*crypto.KeyRing{meAddrID: me},
		Own: func(email string) *crypto.KeyRing {
			if strings.EqualFold(email, meEmail) {
				return me
			}
			return nil
		},
	}
}

var testNow = time.Date(2026, 11, 12, 8, 30, 0, 0, time.UTC)

func planDefaults(t *testing.T) Defaults {
	s := keySet(t)
	return Defaults{
		PartDay: []ical.Notification{{Type: 1, Trigger: "-PT15M"}},
		FullDay: []ical.Notification{{Type: 1, Trigger: "-PT15H"}},
		Signer:  ring(t, s.me), CalendarPrimary: ring(t, s.cal), Now: testNow, Own: ownTest,
	}
}

// ownTest is the account's addresses: meEmail and its alias aliasEmail.
func ownTest(email string) bool {
	return strings.EqualFold(email, meEmail) || strings.EqualFold(email, aliasEmail)
}

// frag is a part in Proton's fragment form.
func frag(lines ...string) string {
	return "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR"
}

// seed is a stored row to build.
type seed struct {
	id        string
	uidColumn string // the row's UID column; "" is planUID
	rid       *int64
	fullDay   bool
	lastEdit  int64
	parts     map[ical.PartKind]string
	// Faults: parts served unsigned, signed by the stranger's key and
	// authored by the stranger, or with our signature over other bytes.
	unsigned, foreign, badSig []ical.PartKind
	// clear replaces a signed part's text after sealing (Seal refuses to
	// sign a misrouted line), signed by us.
	clear map[ical.PartKind]string
	// otherCal seals the key packets to another calendar key: nothing opens.
	otherCal bool
	// invitation wraps the shared session key to our address key
	// (AddressKeyPacket) instead of the calendar key; strangerInvitation to
	// the stranger's, so that the row does not open.
	invitation, strangerInvitation bool
	// personal adds a personal part: "own" (ours, signed, opens),
	// "own-unsigned" (ours, unsigned, opens) or "undecryptable" (encrypted
	// to the stranger).
	personal                        string
	notifications, color, attendees string // raw JSON; "" is null, null, []
	isOrganizer                     *int
	// dup serves the part of each kind twice; fields set (or, nil, drop)
	// top-level fields of the row last.
	dup    []ical.PartKind
	fields map[string]any
}

// kindOf is the kind of a sealed part, from its list and Type.
func kindOf(list string, typ int) ical.PartKind {
	enc := typ&1 != 0
	switch {
	case list == "AttendeesEvents":
		return ical.Attendees
	case list == "SharedEvents" && enc:
		return ical.SharedEncrypted
	case list == "SharedEvents":
		return ical.SharedSigned
	case enc:
		return ical.CalendarEncrypted
	}
	return ical.CalendarSigned
}

func sign(t *testing.T, kr *crypto.KeyRing, text []byte) string {
	t.Helper()
	sig, err := kr.SignDetached(crypto.NewPlainMessage(text))
	if err != nil {
		t.Fatal(err)
	}
	armored, err := sig.GetArmored()
	if err != nil {
		t.Fatal(err)
	}
	return armored
}

func has(kinds []ical.PartKind, k ical.PartKind) bool {
	for _, x := range kinds {
		if x == k {
			return true
		}
	}
	return false
}

// row builds s as Proton serves it.
func (s seed) row(t *testing.T) cache.StoredRow {
	t.Helper()
	ks := keySet(t)
	me, stranger := ring(t, ks.me), ring(t, ks.stranger)
	cal := ring(t, ks.cal)
	if s.otherCal {
		cal = ring(t, ks.otherCal)
	}
	parts := map[ical.PartKind][]byte{}
	for k, text := range s.parts {
		parts[k] = []byte(text)
	}
	we, err := cards.Seal(parts, cards.SealKeys{Signer: me, CalendarPrimary: cal})
	if err != nil {
		t.Fatal(err)
	}
	r := map[string]any{
		"ID": s.id, "CalendarID": "cal1", "UID": planUID, "Author": meEmail, "AddressID": meAddrID,
		"SharedKeyPacket": we.SharedKeyPacket, "CalendarKeyPacket": we.CalendarKeyPacket,
		"PersonalEvents": []any{}, "Notifications": json.RawMessage("null"), "Color": nil,
		"Attendees": json.RawMessage("[]"), "RecurrenceID": s.rid, "LastEditTime": s.lastEdit,
	}
	if s.uidColumn != "" {
		r["UID"] = s.uidColumn
	}
	if s.isOrganizer != nil {
		r["IsOrganizer"] = *s.isOrganizer
	}
	if s.notifications != "" {
		r["Notifications"] = json.RawMessage(s.notifications)
	}
	if s.color != "" {
		r["Color"] = s.color
	}
	if s.attendees != "" {
		r["Attendees"] = json.RawMessage(s.attendees)
	}
	for list, ps := range map[string]events.PartList{
		"SharedEvents": we.SharedEventContent, "CalendarEvents": we.CalendarEventContent, "AttendeesEvents": we.AttendeesEventContent,
	} {
		out := []map[string]any{}
		for _, p := range ps {
			k := kindOf(list, p.Type)
			e := map[string]any{"Type": p.Type, "Data": p.Data, "Signature": p.Signature, "Author": meEmail}
			text := parts[k]
			if c, ok := s.clear[k]; ok {
				text = []byte(c)
				e["Data"], e["Signature"] = c, sign(t, me, text)
			}
			switch {
			case has(s.unsigned, k):
				e["Type"], e["Signature"] = p.Type&^2, ""
			case has(s.foreign, k):
				e["Signature"], e["Author"] = sign(t, stranger, text), strangerEmail
			case has(s.badSig, k):
				e["Signature"] = sign(t, me, append(append([]byte(nil), text...), 'x'))
			}
			out = append(out, e)
			if has(s.dup, k) {
				out = append(out, e)
			}
		}
		r[list] = out
	}
	if s.invitation || s.strangerInvitation {
		kp, err := base64.StdEncoding.DecodeString(we.SharedKeyPacket)
		if err != nil {
			t.Fatal(err)
		}
		sk, err := cal.DecryptSessionKey(kp)
		if err != nil {
			t.Fatal(err)
		}
		to := me
		if s.strangerInvitation {
			to = stranger
		}
		wrapped, err := to.EncryptSessionKey(sk)
		if err != nil {
			t.Fatal(err)
		}
		r["AddressKeyPacket"], r["SharedKeyPacket"] = base64.StdEncoding.EncodeToString(wrapped), ""
	}
	if s.personal != "" {
		to, author := cal, meEmail
		if s.personal == "undecryptable" {
			to = stranger
		}
		text := []byte(frag("UID:"+planUID, stamp, "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT5M", "END:VALARM"))
		msg, err := to.Encrypt(crypto.NewPlainMessage(text), nil)
		if err != nil {
			t.Fatal(err)
		}
		armored, err := msg.GetArmored()
		if err != nil {
			t.Fatal(err)
		}
		part := map[string]any{"Type": 1, "Data": armored, "Signature": "", "Author": author}
		if s.personal == "own" {
			part["Type"], part["Signature"] = 3, sign(t, me, text)
		}
		r["PersonalEvents"] = []map[string]any{part}
	}
	for k, v := range s.fields {
		if v == nil {
			delete(r, k)
			continue
		}
		r[k] = v
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	return cache.StoredRow{ID: s.id, UID: planUID, FullDay: s.fullDay, RecurrenceID: s.rid, LastEdit: s.lastEdit, Raw: raw}
}

func group(t *testing.T, seeds ...seed) Group {
	t.Helper()
	g := cache.Group{UID: planUID}
	for _, s := range seeds {
		g.Rows = append(g.Rows, s.row(t))
	}
	return OpenGroup(g, groupKeys(t))
}

// opened is a planned body as Proton would store it: its parts, opened
// with the test keys (every signature verified), and its JSON fields.
type opened struct {
	parts  map[ical.PartKind]string
	fields map[string]json.RawMessage
}

// open opens op's parts. An update must carry no key packet: its parts open
// with the stored row's key packets (stored), as Proton keeps them.
func open(t *testing.T, op events.Op, stored *cache.StoredRow) opened {
	t.Helper()
	var body events.Body
	r := map[string]any{"ID": "planned", "UID": planUID, "Author": meEmail}
	switch {
	case op.Create != nil:
		body = *op.Create
		r["SharedKeyPacket"], r["CalendarKeyPacket"] = body.SharedKeyPacket, body.CalendarKeyPacket
	case op.Update != nil:
		body = op.Update.Body
		if body.SharedKeyPacket != "" || body.CalendarKeyPacket != "" {
			t.Fatalf("an update carries a key packet")
		}
		if stored == nil {
			t.Fatal("open: an update needs its stored row")
		}
		var kp struct{ SharedKeyPacket, CalendarKeyPacket string }
		if err := json.Unmarshal(stored.Raw, &kp); err != nil {
			t.Fatal(err)
		}
		r["SharedKeyPacket"], r["CalendarKeyPacket"] = kp.SharedKeyPacket, kp.CalendarKeyPacket
	default:
		t.Fatalf("open: not a create or an update")
	}
	for list, ps := range map[string]events.PartList{
		"SharedEvents": body.SharedEventContent, "CalendarEvents": body.CalendarEventContent, "AttendeesEvents": body.AttendeesEventContent,
	} {
		out := []map[string]any{}
		for _, p := range ps {
			out = append(out, map[string]any{"Type": p.Type, "Data": p.Data, "Signature": p.Signature, "Author": meEmail})
		}
		r[list] = out
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	k := groupKeys(t)
	ev, err := cards.Open(raw, k.Calendar, k.Addresses, k.Own)
	if err != nil {
		t.Fatalf("the planned parts do not open: %v", err)
	}
	o := opened{parts: map[ical.PartKind]string{}}
	for _, p := range ev.Parts {
		if !p.Verified {
			t.Errorf("the planned %s does not verify", p.Kind)
		}
		o.parts[ical.PartKind(p.Kind)] = string(p.Text)
	}
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &o.fields); err != nil {
		t.Fatal(err)
	}
	return o
}

// field is a JSON field of the body, "<absent>" when left out.
func (o opened) field(name string) string {
	v, ok := o.fields[name]
	if !ok {
		return "<absent>"
	}
	return string(v)
}

// cal is a PUT body holding the VEVENTs, each a list of content lines.
func cal(vevents ...[]string) string {
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n")
	for _, ev := range vevents {
		b.WriteString("BEGIN:VEVENT\r\n" + strings.Join(ev, "\r\n") + "\r\nEND:VEVENT\r\n")
	}
	b.WriteString("END:VCALENDAR\r\n")
	return b.String()
}

func parse(t *testing.T, body string) ical.Incoming {
	t.Helper()
	in, err := ical.ParseWrite([]byte(body))
	if err != nil {
		t.Fatalf("ParseWrite: %v", err)
	}
	return in
}

// with is lines with each old line replaced by new ("" new drops it), and
// extra lines appended; an old line that is missing fails the test.
func with(t *testing.T, lines []string, swaps map[string]string, extra ...string) []string {
	t.Helper()
	out := append([]string(nil), lines...)
	for old, repl := range swaps {
		found := false
		for i, l := range out {
			if l == old {
				out[i], found = repl, true
			}
		}
		if !found {
			t.Fatalf("with: no line %q", old)
		}
	}
	kept := out[:0]
	for _, l := range out {
		if l != "" {
			kept = append(kept, l)
		}
	}
	return append(kept, extra...)
}

var alarm15 = []string{"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "DESCRIPTION:Reminder", "END:VALARM"}

// The stored master of most tests: a timed event, SEQUENCE 2, no calendar
// encrypted part, Notifications null (the calendar's defaults). Its lines
// are stored in another order than Thunderbird sends them (masterBody), as
// another client may write them: an edit must keep the stored order.
func masterParts() map[ical.PartKind]string {
	return map[ical.PartKind]string{
		ical.SharedSigned:    frag("UID:"+planUID, stamp, "SEQUENCE:2", "DTSTART;TZID=Europe/Paris:20261115T100000", "DTEND;TZID=Europe/Paris:20261115T110000"),
		ical.SharedEncrypted: frag("UID:"+planUID, stamp, "DESCRIPTION:Daily sync", "SUMMARY:Standup", "X-MOZ-GENERATION:3"),
		ical.CalendarSigned:  frag("UID:"+planUID, stamp, "STATUS:CONFIRMED", "TRANSP:OPAQUE"),
	}
}

// masterBody is what Thunderbird sends back for masterParts unchanged: the
// rendered event, with the defaults as its VALARM.
func masterBody() []string {
	return append([]string{
		"UID:" + planUID, stamp, "DTSTART;TZID=Europe/Paris:20261115T100000", "DTEND;TZID=Europe/Paris:20261115T110000",
		"SEQUENCE:2", "SUMMARY:Standup", "DESCRIPTION:Daily sync", "X-MOZ-GENERATION:3", "STATUS:CONFIRMED", "TRANSP:OPAQUE",
	}, alarm15...)
}

func plan(t *testing.T, g Group, body string) WritePlan {
	t.Helper()
	p, err := Plan(g, parse(t, body), planDefaults(t))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return p
}

// refusedWith asserts err is a *WriteRefusal with code.
func refusedWith(t *testing.T, err error, code string) {
	t.Helper()
	var r *WriteRefusal
	if !errors.As(err, &r) {
		t.Fatalf("err = %v, want a *WriteRefusal %s", err, code)
	}
	if r.Code != code {
		t.Fatalf("refusal code = %s (%s), want %s", r.Code, r.Reason, code)
	}
}

func onlyUpdate(t *testing.T, p WritePlan, id string) events.Op {
	t.Helper()
	if len(p.Ops) != 1 || p.Ops[0].Update == nil || p.Ops[0].Update.ID != id {
		t.Fatalf("ops = %s, want one update of %s", describe(p), id)
	}
	return p.Ops[0]
}

func onlyCreate(t *testing.T, p WritePlan) events.Op {
	t.Helper()
	if len(p.Ops) != 1 || p.Ops[0].Create == nil {
		t.Fatalf("ops = %s, want one create", describe(p))
	}
	return p.Ops[0]
}

// describe lists the ops as "update:ID", "create", "delete:ID".
func describe(p WritePlan) string {
	var out []string
	for _, op := range p.Ops {
		switch {
		case op.Create != nil:
			out = append(out, "create")
		case op.Update != nil:
			out = append(out, "update:"+op.Update.ID)
		case op.Delete != nil:
			out = append(out, "delete:"+op.Delete.ID)
		}
	}
	return "[" + strings.Join(out, " ") + "]"
}

func lineOf(part, name string) string {
	for _, l := range strings.Split(part, "\r\n") {
		if strings.HasPrefix(l, name+":") || strings.HasPrefix(l, name+";") {
			return l
		}
	}
	return ""
}

// A title edit patches the SUMMARY line in place: every other part comes
// back byte for byte, the other lines of its part too, SEQUENCE unbumped,
// Notifications still null (research B.5, constraints).
func TestTitleEditChangesOnlyThatLine(t *testing.T) {
	stored := seed{id: "row-m", parts: masterParts()}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	p := plan(t, g, cal(with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"})))
	if p.Created {
		t.Error("Created on an update")
	}
	got := open(t, onlyUpdate(t, p, "row-m"), &stored)
	want := masterParts()
	want[ical.SharedEncrypted] = strings.Replace(want[ical.SharedEncrypted], "SUMMARY:Standup", "SUMMARY:Planning", 1)
	if len(got.parts) != len(want) {
		t.Errorf("parts = %d kinds, want %d", len(got.parts), len(want))
	}
	for k, text := range want {
		if got.parts[k] != text {
			t.Errorf("%s =\n%q\nwant\n%q", k, got.parts[k], text)
		}
	}
	if n := got.field("Notifications"); n != "null" {
		t.Errorf("Notifications = %s, want null", n)
	}
}

// Research D: the alarms Thunderbird sends back are compared, by meaning,
// with the set the render served; the calendar's defaults (a null row)
// stay null, so a later change of the defaults still reaches the event.
func TestUnchangedDefaultAlarmsKeepNull(t *testing.T) {
	stored := seed{id: "row-m", parts: masterParts()}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	title := map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}
	noAlarm := with(t, masterBody(), map[string]string{
		"BEGIN:VALARM": "", "ACTION:DISPLAY": "", "TRIGGER:-PT15M": "", "DESCRIPTION:Reminder": "", "END:VALARM": "",
	})
	for _, c := range []struct {
		name string
		body []string
		want string
	}{
		{"the defaults as rendered", with(t, masterBody(), title), "null"},
		{"the defaults spelt otherwise", with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning", "TRIGGER:-PT15M": "TRIGGER:-P0DT0H15M0S"}), "null"},
		{"another alarm", with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning", "TRIGGER:-PT15M": "TRIGGER:-PT30M"}), `[{"Type":1,"Trigger":"-PT30M"}]`},
		{"no alarm", with(t, noAlarm, title), "[]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := open(t, onlyUpdate(t, plan(t, g, cal(c.body)), "row-m"), &stored)
			if n := got.field("Notifications"); n != c.want {
				t.Errorf("Notifications = %s, want %s", n, c.want)
			}
		})
	}
	t.Run("an unchanged body plans nothing", func(t *testing.T) {
		if p := plan(t, g, cal(masterBody())); len(p.Ops) != 0 {
			t.Errorf("ops = %s, want none", describe(p))
		}
	})
	t.Run("an alarm-only change updates the row", func(t *testing.T) {
		p := plan(t, g, cal(with(t, masterBody(), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT1H"})))
		if got := open(t, onlyUpdate(t, p, "row-m"), &stored); got.field("Notifications") != `[{"Type":1,"Trigger":"-PT1H"}]` {
			t.Errorf("Notifications = %s", got.field("Notifications"))
		}
	})
	t.Run("a row without Notifications", func(t *testing.T) {
		// Proton turns a field left out of an update into null (live L.4
		// #10), so pcb never leaves it out: a row stored without it is
		// kept by sending its effective reminders, the parts' VALARMs.
		bare := seed{id: "row-n", parts: masterParts(), fields: map[string]any{"Notifications": nil}}.row(t)
		gn := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{bare}}, groupKeys(t))
		if p := plan(t, gn, cal(noAlarm)); len(p.Ops) != 0 {
			t.Errorf("unchanged body: ops = %s, want none", describe(p))
		}
		if got := open(t, onlyUpdate(t, plan(t, gn, cal(with(t, noAlarm, title))), "row-n"), &bare); got.field("Notifications") != "[]" {
			t.Errorf("title edit, no VALARM in the parts: Notifications = %s, want [] sent (never left out)", got.field("Notifications"))
		}
		if got := open(t, onlyUpdate(t, plan(t, gn, cal(masterBody())), "row-n"), &bare); got.field("Notifications") != `[{"Type":1,"Trigger":"-PT15M"}]` {
			t.Errorf("an alarm added: Notifications = %s", got.field("Notifications"))
		}
	})
	t.Run("a row without Notifications and a VALARM in its parts", func(t *testing.T) {
		// The live case: the row keeps its reminder through a title edit,
		// as a list sent, not as the field left out (which resets it).
		parts := masterParts()
		parts[ical.SharedEncrypted] = frag(append([]string{"UID:" + planUID, stamp, "DESCRIPTION:Daily sync", "SUMMARY:Standup", "X-MOZ-GENERATION:3"}, alarm15...)...)
		bare := seed{id: "row-v", parts: parts, fields: map[string]any{"Notifications": nil}}.row(t)
		gv := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{bare}}, groupKeys(t))
		if p := plan(t, gv, cal(masterBody())); len(p.Ops) != 0 {
			t.Errorf("unchanged body: ops = %s, want none", describe(p))
		}
		if got := open(t, onlyUpdate(t, plan(t, gv, cal(with(t, masterBody(), title))), "row-v"), &bare); got.field("Notifications") != `[{"Type":1,"Trigger":"-PT15M"}]` {
			t.Errorf("title edit: Notifications = %s, want the parts' reminder sent", got.field("Notifications"))
		}
	})
	t.Run("a row without Notifications whose VALARM is changed", func(t *testing.T) {
		// The parts hold -PT30M. A changed alarm is sent as an explicit
		// list, also when it equals the calendar's defaults (-PT15M):
		// null would follow later changes of the defaults.
		alarm30 := with(t, alarm15, map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT30M"})
		parts := masterParts()
		parts[ical.SharedEncrypted] = frag(append([]string{"UID:" + planUID, stamp, "DESCRIPTION:Daily sync", "SUMMARY:Standup", "X-MOZ-GENERATION:3"}, alarm30...)...)
		bare := seed{id: "row-w", parts: parts, fields: map[string]any{"Notifications": nil}}.row(t)
		gw := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{bare}}, groupKeys(t))
		served := with(t, masterBody(), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT30M"})
		if p := plan(t, gw, cal(served)); len(p.Ops) != 0 {
			t.Errorf("unchanged body: ops = %s, want none", describe(p))
		}
		for _, c := range []struct{ trigger, want string }{
			{"-PT1H", `[{"Type":1,"Trigger":"-PT1H"}]`},
			{"-PT15M", `[{"Type":1,"Trigger":"-PT15M"}]`},
		} {
			p := plan(t, gw, cal(with(t, served, map[string]string{"TRIGGER:-PT30M": "TRIGGER:" + c.trigger})))
			if len(p.Ops) != 1 || p.Ops[0].Update == nil {
				t.Errorf("the alarm changed to %s: ops = %s, want one update", c.trigger, describe(p))
				continue
			}
			if got := open(t, p.Ops[0], &bare).field("Notifications"); got != c.want {
				t.Errorf("the alarm changed to %s: Notifications = %s, want %s sent", c.trigger, got, c.want)
			}
		}
	})
	t.Run("a custom list read back is kept as stored", func(t *testing.T) {
		custom := seed{id: "row-c", parts: masterParts(), notifications: `[{"Type":0,"Trigger":"-PT1H"}]`}.row(t)
		gc := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{custom}}, groupKeys(t))
		body := with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning", "ACTION:DISPLAY": "ACTION:EMAIL", "TRIGGER:-PT15M": "TRIGGER:-P0DT1H"})
		if got := open(t, onlyUpdate(t, plan(t, gc, cal(body)), "row-c"), &custom); got.field("Notifications") != `[{"Type":0,"Trigger":"-PT1H"}]` {
			t.Errorf("Notifications = %s", got.field("Notifications"))
		}
	})
	for _, c := range []struct {
		name string
		body []string
		want string
	}{
		{"a create with the defaults", with(t, masterBody(), nil), "null"},
		{"a create without alarms", noAlarm, "[]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := plan(t, Group{UID: planUID}, cal(c.body))
			if len(p.Ops) != 1 || p.Ops[0].Create == nil {
				t.Fatalf("ops = %s, want one create", describe(p))
			}
			if n := open(t, p.Ops[0], nil).field("Notifications"); n != c.want {
				t.Errorf("Notifications = %s, want %s", n, c.want)
			}
		})
	}
}

// Email reminders are Proton-side (Fix 4, choice A; live 2026-11-13,
// HUMAN-CHECKS 6.3 D4): with the calendar defaults of a new Proton
// calendar, an email and a display reminder, Thunderbird sends back the
// DISPLAY alarm only. The update maps the client's display alarms alone:
// a null row stays null while they are the defaults' display part, and
// otherwise gets them plus the defaults' email part; an explicit row
// keeps its email entries. An incoming EMAIL VALARM is ignored.
func TestEmailNotificationsStayProtonSide(t *testing.T) {
	d := planDefaults(t)
	d.PartDay = []ical.Notification{{Type: 0, Trigger: "-PT15M"}, {Type: 1, Trigger: "-PT15M"}}
	planD := func(t *testing.T, g Group, body []string) WritePlan {
		t.Helper()
		p, err := Plan(g, parse(t, cal(body)), d)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		return p
	}
	planDs := func(t *testing.T, g Group, bodies ...[]string) WritePlan {
		t.Helper()
		p, err := Plan(g, parse(t, cal(bodies...)), d)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		return p
	}
	email := func(trigger string) []string {
		return []string{"BEGIN:VALARM", "ACTION:EMAIL", "TRIGGER:" + trigger, "DESCRIPTION:Reminder", "SUMMARY:Reminder", "ATTENDEE:mailto:" + meEmail, "END:VALARM"}
	}
	title := map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}
	noAlarm := with(t, masterBody(), map[string]string{
		"BEGIN:VALARM": "", "ACTION:DISPLAY": "", "TRIGGER:-PT15M": "", "DESCRIPTION:Reminder": "", "END:VALARM": "",
	})
	stored := seed{id: "row-m", parts: masterParts()}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	t.Run("a null row", func(t *testing.T) {
		for _, c := range []struct {
			name string
			body []string
			want string
		}{
			{"a title edit with the display default", with(t, masterBody(), title), "null"},
			{"the display default spelt otherwise", with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning", "TRIGGER:-PT15M": "TRIGGER:-P0DT0H15M0S"}), "null"},
			{"the display default and an EMAIL alarm", with(t, masterBody(), title, email("-PT2H")...), "null"},
			{"another display alarm", with(t, masterBody(), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT30M"}), `[{"Type":1,"Trigger":"-PT30M"},{"Type":0,"Trigger":"-PT15M"}]`},
			{"no alarm", with(t, noAlarm, title), `[{"Type":0,"Trigger":"-PT15M"}]`},
		} {
			got := open(t, onlyUpdate(t, planD(t, g, c.body), "row-m"), &stored)
			if n := got.field("Notifications"); n != c.want {
				t.Errorf("%s: Notifications = %s, want %s", c.name, n, c.want)
			}
		}
		if p := planD(t, g, masterBody()); len(p.Ops) != 0 {
			t.Errorf("the object re-sent as served (display alarm only): ops = %s, want none", describe(p))
		}
	})
	t.Run("an explicit list with an email entry", func(t *testing.T) {
		const list = `[{"Type":1,"Trigger":"-PT15M"},{"Type":0,"Trigger":"-PT1H"}]`
		custom := seed{id: "row-c", parts: masterParts(), notifications: list}.row(t)
		gc := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{custom}}, groupKeys(t))
		if p := planD(t, gc, masterBody()); len(p.Ops) != 0 {
			t.Errorf("the object re-sent as served: ops = %s, want none", describe(p))
		}
		if p := planD(t, gc, with(t, masterBody(), nil, email("-PT3H")...)); len(p.Ops) != 0 {
			t.Errorf("an EMAIL alarm added: ops = %s, want none (ignored)", describe(p))
		}
		for _, c := range []struct {
			name string
			body []string
			want string
		}{
			{"a title edit", with(t, masterBody(), title), list},
			{"another display alarm", with(t, masterBody(), map[string]string{"TRIGGER:-PT15M": "TRIGGER:-PT45M"}), `[{"Type":1,"Trigger":"-PT45M"},{"Type":0,"Trigger":"-PT1H"}]`},
			{"no alarm", with(t, noAlarm, title), `[{"Type":0,"Trigger":"-PT1H"}]`},
		} {
			got := open(t, onlyUpdate(t, planD(t, gc, c.body), "row-c"), &custom)
			if n := got.field("Notifications"); n != c.want {
				t.Errorf("%s: Notifications = %s, want %s", c.name, n, c.want)
			}
		}
	})
	t.Run("the kept email entries count in Proton's limit of 10", func(t *testing.T) {
		custom := seed{id: "row-c", parts: masterParts(), notifications: `[{"Type":0,"Trigger":"-PT1H"}]`}.row(t)
		gc := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{custom}}, groupKeys(t))
		var ten []string
		want := make([]string, 0, 10)
		for i := 1; i <= 10; i++ {
			ten = append(ten, "BEGIN:VALARM", "ACTION:DISPLAY", fmt.Sprintf("TRIGGER:-PT%dM", i), "END:VALARM")
			if i < 10 {
				want = append(want, fmt.Sprintf(`{"Type":1,"Trigger":"-PT%dM"}`, i))
			}
		}
		p := planD(t, gc, append(slices.Clone(noAlarm), ten...))
		got := open(t, onlyUpdate(t, p, "row-c"), &custom)
		if n, w := got.field("Notifications"), "["+strings.Join(want, ",")+`,{"Type":0,"Trigger":"-PT1H"}]`; n != w {
			t.Errorf("ten display alarms: Notifications = %s, want the first nine and the email entry", n)
		}
		if !slices.Contains(p.Notes, noteAlarms) {
			t.Errorf("notes %v lack %q", p.Notes, noteAlarms)
		}
	})
	t.Run("a new exception follows its master", func(t *testing.T) {
		// Thunderbird moves one occurrence and sends the DISPLAY alarm
		// alone: the new row keeps the master's reminders, email included.
		for _, c := range []struct {
			name, master, trigger, want string
		}{
			{"null master, the display default", "", "-PT15M", "null"},
			{"null master, another display alarm", "", "-PT30M", `[{"Type":1,"Trigger":"-PT30M"},{"Type":0,"Trigger":"-PT15M"}]`},
			{"explicit master, its display alarm", `[{"Type":1,"Trigger":"-PT15M"},{"Type":0,"Trigger":"-PT1H"}]`, "-PT15M", `[{"Type":1,"Trigger":"-PT15M"},{"Type":0,"Trigger":"-PT1H"}]`},
			{"explicit master, another display alarm", `[{"Type":1,"Trigger":"-PT15M"},{"Type":0,"Trigger":"-PT1H"}]`, "-PT30M", `[{"Type":1,"Trigger":"-PT30M"},{"Type":0,"Trigger":"-PT1H"}]`},
		} {
			m := seed{id: "row-m", parts: seriesParts("SEQUENCE:1"), notifications: c.master}.row(t)
			gs := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{m}}, groupKeys(t))
			master := seriesBody("SEQUENCE:1")
			exc := with(t, exceptionBody(22, "SEQUENCE:1"), map[string]string{"TRIGGER:-PT15M": "TRIGGER:" + c.trigger})
			p := planD(t, gs, master)
			if len(p.Ops) != 0 {
				t.Fatalf("%s: the series as served plans %s", c.name, describe(p))
			}
			p = planDs(t, gs, master, exc)
			i := slices.IndexFunc(p.Ops, func(op events.Op) bool { return op.Create != nil })
			if i < 0 {
				t.Fatalf("%s: ops = %s, want the exception's create", c.name, describe(p))
			}
			if n := open(t, p.Ops[i], nil).field("Notifications"); n != c.want {
				t.Errorf("%s: the new exception's Notifications = %s, want %s", c.name, n, c.want)
			}
		}
	})
	t.Run("an all-day null row with the full-day defaults", func(t *testing.T) {
		dd := d
		dd.FullDay = []ical.Notification{{Type: 0, Trigger: "-PT15H"}, {Type: 1, Trigger: "-PT15H"}}
		parts := masterParts()
		parts[ical.SharedSigned] = frag("UID:"+planUID, stamp, "SEQUENCE:2", "DTSTART;VALUE=DATE:20261115", "DTEND;VALUE=DATE:20261116")
		allDay := seed{id: "row-a", fullDay: true, parts: parts}.row(t)
		ga := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{allDay}}, groupKeys(t))
		body := with(t, masterBody(), map[string]string{
			"DTSTART;TZID=Europe/Paris:20261115T100000": "DTSTART;VALUE=DATE:20261115",
			"DTEND;TZID=Europe/Paris:20261115T110000":   "DTEND;VALUE=DATE:20261116",
			"TRIGGER:-PT15M": "TRIGGER:-PT15H",
		})
		for _, c := range []struct{ name, trigger, want string }{
			{"the display default", "-PT15H", "null"},
			{"the display default spelt otherwise", "-P0DT15H0M0S", "null"},
			{"another display alarm", "-PT14H", `[{"Type":1,"Trigger":"-PT14H"},{"Type":0,"Trigger":"-PT15H"}]`},
		} {
			edited := with(t, body, map[string]string{"SUMMARY:Standup": "SUMMARY:Planning", "TRIGGER:-PT15H": "TRIGGER:" + c.trigger})
			p, err := Plan(ga, parse(t, cal(edited)), dd)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if n := open(t, onlyUpdate(t, p, "row-a"), &allDay).field("Notifications"); n != c.want {
				t.Errorf("%s: Notifications = %s, want %s", c.name, n, c.want)
			}
		}
	})
	t.Run("a create", func(t *testing.T) {
		for _, c := range []struct {
			name string
			body []string
			want string
		}{
			{"the display default", masterBody(), `[{"Type":1,"Trigger":"-PT15M"}]`},
			{"the display default and an EMAIL alarm", with(t, masterBody(), nil, email("-PT15M")...), `[{"Type":1,"Trigger":"-PT15M"}]`},
			{"an EMAIL alarm only", with(t, noAlarm, nil, email("-PT15M")...), "[]"},
		} {
			if n := open(t, onlyCreate(t, planD(t, Group{UID: planUID}, c.body)), nil).field("Notifications"); n != c.want {
				t.Errorf("%s: Notifications = %s, want %s", c.name, n, c.want)
			}
		}
	})
}

// Ruling M4-R4: SEQUENCE is max(incoming, stored), stored+1 when the times
// change and the client did not bump it; never lowered, never dropped, not
// bumped by a text edit.
func TestTimeEditBumpsSequence(t *testing.T) {
	stored := seed{id: "row-m", parts: masterParts()}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	moved := map[string]string{
		"DTSTART;TZID=Europe/Paris:20261115T100000": "DTSTART;TZID=Europe/Paris:20261115T140000",
		"DTEND;TZID=Europe/Paris:20261115T110000":   "DTEND;TZID=Europe/Paris:20261115T150000",
	}
	withSeq := func(seq string, swaps map[string]string) []string {
		m := map[string]string{"SEQUENCE:2": seq}
		for k, v := range swaps {
			m[k] = v
		}
		return with(t, masterBody(), m)
	}
	for _, c := range []struct {
		name string
		body []string
		want string
	}{
		{"moved, not bumped", withSeq("SEQUENCE:2", moved), "SEQUENCE:3"},
		{"moved, sent lower", withSeq("SEQUENCE:0", moved), "SEQUENCE:3"},
		{"moved, bumped by the client", withSeq("SEQUENCE:7", moved), "SEQUENCE:7"},
		{"moved, no SEQUENCE sent", withSeq("", moved), "SEQUENCE:3"},
		{"same instants in another zone", withSeq("SEQUENCE:2", map[string]string{
			"DTSTART;TZID=Europe/Paris:20261115T100000": "DTSTART;TZID=Europe/Berlin:20261115T100000",
			"DTEND;TZID=Europe/Paris:20261115T110000":   "DTEND;TZID=Europe/Berlin:20261115T110000",
		}), "SEQUENCE:3"},
		{"title only", withSeq("SEQUENCE:2", map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}), "SEQUENCE:2"},
		{"title only, sent lower", withSeq("SEQUENCE:1", map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}), "SEQUENCE:2"},
		{"title only, no SEQUENCE sent", withSeq("", map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}), "SEQUENCE:2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := open(t, onlyUpdate(t, plan(t, g, cal(c.body)), "row-m"), &stored)
			if l := lineOf(got.parts[ical.SharedSigned], "SEQUENCE"); l != c.want {
				t.Errorf("shared signed SEQUENCE line = %q, want %q", l, c.want)
			}
		})
	}
	t.Run("a stored SEQUENCE:0 the body leaves out stays", func(t *testing.T) {
		parts := masterParts()
		parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "SEQUENCE:2", "SEQUENCE:0", 1)
		zero := seed{id: "row-z", parts: parts}.row(t)
		gz := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{zero}}, groupKeys(t))
		got := open(t, onlyUpdate(t, plan(t, gz, cal(withSeq("", map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))), "row-z"), &zero)
		if got.parts[ical.SharedSigned] != parts[ical.SharedSigned] {
			t.Errorf("shared signed part =\n%q\nwant it as stored", got.parts[ical.SharedSigned])
		}
	})
}

var paris = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		panic(err)
	}
	return loc
}()

// rid is the recurrence ID of the weekly series' occurrence on day d of
// November 2026, 10:00 Paris time (ParseWrite's key, the row's column).
func rid(d int) *int64 {
	v := time.Date(2026, 11, d, 10, 0, 0, 0, paris).Unix()
	return &v
}

func seriesParts(seq string) map[ical.PartKind]string {
	p := masterParts()
	p[ical.SharedSigned] = frag("UID:"+planUID, stamp, "DTSTART;TZID=Europe/Paris:20261115T100000",
		"DTEND;TZID=Europe/Paris:20261115T110000", "RRULE:FREQ=WEEKLY;COUNT=10", seq)
	return p
}

func seriesBody(seq string) []string {
	out := masterBody()
	for i, l := range out {
		if l == "SEQUENCE:2" {
			out[i] = seq
		}
	}
	return append(out, "RRULE:FREQ=WEEKLY;COUNT=10")
}

// exceptionParts is the stored exception of day d, moved to 12:00.
func exceptionParts(d int, seq string) map[ical.PartKind]string {
	day := fmt.Sprintf("202611%02d", d)
	return map[ical.PartKind]string{
		ical.SharedSigned: frag("UID:"+planUID, stamp, "RECURRENCE-ID;TZID=Europe/Paris:"+day+"T100000",
			"DTSTART;TZID=Europe/Paris:"+day+"T120000", "DTEND;TZID=Europe/Paris:"+day+"T130000", seq),
		ical.SharedEncrypted: frag("UID:"+planUID, stamp, "SUMMARY:Standup moved"),
		ical.CalendarSigned:  frag("UID:"+planUID, stamp, "STATUS:CONFIRMED"),
	}
}

func exceptionBody(d int, seq string) []string {
	day := fmt.Sprintf("202611%02d", d)
	return append([]string{
		"UID:" + planUID, stamp, "RECURRENCE-ID;TZID=Europe/Paris:" + day + "T100000",
		"DTSTART;TZID=Europe/Paris:" + day + "T120000", "DTEND;TZID=Europe/Paris:" + day + "T130000", seq,
		"SUMMARY:Standup moved", "STATUS:CONFIRMED",
	}, alarm15...)
}

// Research E.2: an exception row is written with a SEQUENCE at least its
// master's, or Proton refuses it (2001); a create mints its keys.
func TestExceptionCreateHasSequenceAtLeastMaster(t *testing.T) {
	g := group(t, seed{id: "row-m", parts: seriesParts("SEQUENCE:4")})
	for _, seq := range []string{"SEQUENCE:0", "SEQUENCE:3"} {
		t.Run(seq, func(t *testing.T) {
			p := plan(t, g, cal(seriesBody("SEQUENCE:4"), exceptionBody(22, seq)))
			if len(p.Ops) != 1 || p.Ops[0].Create == nil {
				t.Fatalf("ops = %s, want one create (the master is unchanged)", describe(p))
			}
			if p.Created {
				t.Error("Created for a new exception of an existing event")
			}
			body := p.Ops[0].Create
			if body.SharedKeyPacket == "" {
				t.Error("the create carries no shared key packet")
			}
			got := open(t, p.Ops[0], nil)
			ss := got.parts[ical.SharedSigned]
			if l := lineOf(ss, "SEQUENCE"); l != "SEQUENCE:4" {
				t.Errorf("SEQUENCE line = %q, want SEQUENCE:4", l)
			}
			if l := lineOf(ss, "RECURRENCE-ID"); l != "RECURRENCE-ID;TZID=Europe/Paris:20261122T100000" {
				t.Errorf("RECURRENCE-ID line = %q", l)
			}
		})
	}
	t.Run("a higher one is kept", func(t *testing.T) {
		p := plan(t, g, cal(seriesBody("SEQUENCE:4"), exceptionBody(22, "SEQUENCE:9")))
		if l := lineOf(open(t, onlyCreate(t, p), nil).parts[ical.SharedSigned], "SEQUENCE"); l != "SEQUENCE:9" {
			t.Errorf("SEQUENCE line = %q, want SEQUENCE:9", l)
		}
	})
}

// Constraints: deleting one occurrence is the master's new EXDATE, in both
// signed parts, plus the deletion of that occurrence's exception row, in
// one call, master first.
func TestDeleteOneOccurrenceOfASeries(t *testing.T) {
	t.Run("an occurrence without an exception row", func(t *testing.T) {
		stored := seed{id: "row-m", parts: seriesParts("SEQUENCE:1")}.row(t)
		g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
		p := plan(t, g, cal(append(seriesBody("SEQUENCE:1"), "EXDATE;TZID=Europe/Paris:20261129T100000")))
		got := open(t, onlyUpdate(t, p, "row-m"), &stored)
		for _, k := range []ical.PartKind{ical.SharedSigned, ical.CalendarSigned} {
			if l := lineOf(got.parts[k], "EXDATE"); l != "EXDATE;TZID=Europe/Paris:20261129T100000" {
				t.Errorf("%s EXDATE line = %q", k, l)
			}
		}
		if l := lineOf(got.parts[ical.SharedSigned], "SEQUENCE"); l != "SEQUENCE:2" {
			t.Errorf("SEQUENCE line = %q, want SEQUENCE:2 (an EXDATE is a shared signed change)", l)
		}
	})
	t.Run("an occurrence with an exception row", func(t *testing.T) {
		stored := seed{id: "row-m", parts: seriesParts("SEQUENCE:1")}.row(t)
		exc := seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1")}.row(t)
		g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored, exc}}, groupKeys(t))
		p := plan(t, g, cal(append(seriesBody("SEQUENCE:1"), "EXDATE;TZID=Europe/Paris:20261122T100000")))
		if got := describe(p); got != "[update:row-m delete:row-x22]" {
			t.Fatalf("ops = %s", got)
		}
		got := open(t, p.Ops[0], &stored)
		for _, k := range []ical.PartKind{ical.SharedSigned, ical.CalendarSigned} {
			if l := lineOf(got.parts[k], "EXDATE"); l != "EXDATE;TZID=Europe/Paris:20261122T100000" {
				t.Errorf("%s EXDATE line = %q", k, l)
			}
		}
	})
}

// Research E.2 (mirror the body): a master whose times change keeps the
// exception rows the body still holds (updated, SEQUENCE raised to the
// master's), creates the new ones and deletes the absent ones, in one call:
// master, exceptions by recurrence ID, deletes.
func TestMasterEditMirrorsExceptions(t *testing.T) {
	stored := seed{id: "row-m", parts: seriesParts("SEQUENCE:1")}.row(t)
	x22 := seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1")}.row(t)
	x29 := seed{id: "row-x29", rid: rid(29), parts: exceptionParts(29, "SEQUENCE:1")}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored, x22, x29}}, groupKeys(t))
	master := with(t, seriesBody("SEQUENCE:1"), map[string]string{
		"DTSTART;TZID=Europe/Paris:20261115T100000": "DTSTART;TZID=Europe/Paris:20261115T090000",
		"DTEND;TZID=Europe/Paris:20261115T110000":   "DTEND;TZID=Europe/Paris:20261115T100000",
	})
	p := plan(t, g, cal(master, exceptionBody(22, "SEQUENCE:1"), exceptionBody(26, "SEQUENCE:1")))
	if got := describe(p); got != "[update:row-m update:row-x22 create delete:row-x29]" {
		t.Fatalf("ops = %s", got)
	}
	m := open(t, p.Ops[0], &stored)
	if l := lineOf(m.parts[ical.SharedSigned], "DTSTART"); l != "DTSTART;TZID=Europe/Paris:20261115T090000" {
		t.Errorf("master DTSTART = %q", l)
	}
	if l := lineOf(m.parts[ical.SharedSigned], "SEQUENCE"); l != "SEQUENCE:2" {
		t.Errorf("master SEQUENCE = %q, want SEQUENCE:2", l)
	}
	kept := open(t, p.Ops[1], &x22)
	if l := lineOf(kept.parts[ical.SharedSigned], "SEQUENCE"); l != "SEQUENCE:2" {
		t.Errorf("kept exception SEQUENCE = %q, want SEQUENCE:2 (the master's)", l)
	}
	if l := lineOf(kept.parts[ical.SharedSigned], "RECURRENCE-ID"); l != "RECURRENCE-ID;TZID=Europe/Paris:20261122T100000" {
		t.Errorf("kept exception RECURRENCE-ID = %q", l)
	}
	added := open(t, p.Ops[2], nil)
	if l := lineOf(added.parts[ical.SharedSigned], "RECURRENCE-ID"); l != "RECURRENCE-ID;TZID=Europe/Paris:20261126T100000" {
		t.Errorf("new exception RECURRENCE-ID = %q", l)
	}
	if l := lineOf(added.parts[ical.SharedSigned], "SEQUENCE"); l != "SEQUENCE:2" {
		t.Errorf("new exception SEQUENCE = %q, want SEQUENCE:2", l)
	}
}

// attendeeParts is a master with an organizer and one attendee (token tok1).
func attendeeParts() map[ical.PartKind]string {
	p := masterParts()
	p[ical.SharedSigned] = frag("UID:"+planUID, stamp, "DTSTART;TZID=Europe/Paris:20261115T100000",
		"DTEND;TZID=Europe/Paris:20261115T110000", "SEQUENCE:2", "ORGANIZER;CN=Me:mailto:"+meEmail)
	p[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Ann;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tok1:mailto:ann@x.test")
	return p
}

const annStatus = `[{"ID":"att1","Token":"tok1","Status":3,"Comment":{"Message":"see you","Type":0}}]`

func attendeeBody() []string {
	return append(masterBody(), "ORGANIZER;CN=Me:mailto:"+meEmail, "ATTENDEE;CN=Ann;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:ann@x.test")
}

// Constraints, SPEC §8.4: adding or removing an attendee, creating an
// event with attendees, or an occurrence with another attendee set than its
// master's (ruling M4-R28), is refused (invitations are out of scope).
func TestAttendeeChangeIsRefused(t *testing.T) {
	g := group(t, seed{id: "row-m", parts: attendeeParts(), attendees: annStatus})
	for _, c := range []struct {
		name string
		g    Group
		body string
	}{
		{"an attendee added", g, cal(append(attendeeBody(), "ATTENDEE;CN=Bob:mailto:bob@x.test"))},
		{"an attendee removed", g, cal(with(t, attendeeBody(), map[string]string{"ATTENDEE;CN=Ann;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:ann@x.test": ""}))},
		{"a create with organizer and attendee", Group{UID: planUID}, cal(attendeeBody())},
		{"an occurrence with another attendee", g, cal(attendeeBody(), append(exceptionBody(22, "SEQUENCE:2"),
			"ORGANIZER;CN=Me:mailto:"+meEmail, "ATTENDEE;CN=Ann:mailto:ann@x.test", "ATTENDEE;CN=Bob:mailto:bob@x.test"))},
		{"an occurrence without the series' attendee", g, cal(attendeeBody(), append(exceptionBody(22, "SEQUENCE:2"),
			"ORGANIZER;CN=Me:mailto:"+meEmail, "ATTENDEE;CN=Bob:mailto:bob@x.test"))},
		{"an occurrence without attendees", g, cal(attendeeBody(), exceptionBody(22, "SEQUENCE:2"))},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Plan(c.g, parse(t, c.body), planDefaults(t))
			refusedWith(t, err, RefuseAttendeeChange)
		})
	}
	t.Run("the same attendees pass", func(t *testing.T) {
		if p := plan(t, g, cal(with(t, attendeeBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))); len(p.Ops) != 1 {
			t.Errorf("ops = %s, want the master's update", describe(p))
		}
	})
}

// Constraints, research B.3: a row with an AddressKeyPacket is someone
// else's invitation: neither rewritten nor deleted.
func TestInvitationRowIsRefused(t *testing.T) {
	g := group(t, seed{id: "row-m", parts: masterParts(), invitation: true})
	if g.Rows[0].Placeholder {
		t.Fatal("precondition: the invitation row does not open")
	}
	_, err := Plan(g, parse(t, cal(with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))), planDefaults(t))
	refusedWith(t, err, RefuseInvitation)
	_, err = PlanDelete(g, ownTest)
	refusedWith(t, err, RefuseInvitation)
	t.Run("an invitation that does not open", func(t *testing.T) {
		// Ruling M4-R27: a delete skips the trust checks, never this one.
		g := group(t, seed{id: "row-m", parts: masterParts()}, seed{id: "row-b", parts: masterParts(), strangerInvitation: true})
		if !g.Rows[1].Placeholder {
			t.Fatal("precondition: the invitation row opens")
		}
		_, err := PlanDelete(g, ownTest)
		refusedWith(t, err, RefuseInvitation)
	})
}

// Ruling M3-R4, OPEN.md: a group the service serves as a placeholder (keys
// that failed, a row that does not decrypt, notifications that do not read)
// is refused; the X-PCB-PLACEHOLDER property decides nothing. Deleting it is
// planned (ruling M4-R27).
func TestPlaceholderGroupIsRefused(t *testing.T) {
	body := cal(with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))
	noKeys := groupKeys(t)
	noKeys.Calendar = nil
	for _, c := range []struct {
		name string
		g    Group
	}{
		{"the calendar's keys failed", OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{seed{id: "row-m", parts: masterParts()}.row(t)}}, noKeys)},
		{"a row that does not decrypt", group(t, seed{id: "row-m", parts: masterParts(), otherCal: true})},
		{"notifications that do not read", group(t, seed{id: "row-m", parts: masterParts(), notifications: `[{"Trigger":"-PT15M"}]`})},
		{"one exception that does not decrypt", group(t, seed{id: "row-m", parts: seriesParts("SEQUENCE:1")},
			seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1"), otherCal: true})},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := body
			if len(c.g.Rows) > 1 {
				b = cal(seriesBody("SEQUENCE:1"), exceptionBody(22, "SEQUENCE:1"))
			}
			_, err := Plan(c.g, parse(t, b), planDefaults(t))
			refusedWith(t, err, RefusePlaceholder)
			deletesEveryRow(t, c.g)
		})
	}
	t.Run("a readable event that carries the marker", func(t *testing.T) {
		parts := masterParts()
		parts[ical.SharedEncrypted] = frag("UID:"+planUID, stamp, "SUMMARY:Standup", "DESCRIPTION:Daily sync", "X-MOZ-GENERATION:3", "X-PCB-PLACEHOLDER:1")
		stored := seed{id: "row-m", parts: parts}.row(t)
		g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
		p := plan(t, g, cal(with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}, "X-PCB-PLACEHOLDER:1")))
		got := open(t, onlyUpdate(t, p, "row-m"), &stored)
		if strings.Contains(got.parts[ical.SharedEncrypted], "X-PCB-PLACEHOLDER") {
			t.Error("the marker was written back")
		}
	})
}

// Every refusal of the codec and of sealing becomes a *WriteRefusal with a
// stable pcb name and the codec's fixed reason; any other error stays a
// fault (constraints, rulings M4-R13, M4-R15, M4-R16, M4-R19).
func TestRefusalMapping(t *testing.T) {
	for _, code := range []ical.RefusalCode{
		ical.NotOneUID, ical.TooMany, ical.Floating, ical.UnknownTZID, ical.UnsupportedRecurrence,
		ical.Range, ical.RDate, ical.ExRule, ical.BadData, ical.MisroutedStoredLine,
	} {
		t.Run(string(code), func(t *testing.T) {
			err := asRefusal(fmt.Errorf("wrapped: %w", &ical.Refusal{Code: code, Reason: "fixed reason"}))
			refusedWith(t, err, "pcb:"+string(code))
			var r *WriteRefusal
			if errors.As(err, &r); r.Reason != "fixed reason" {
				t.Errorf("reason = %q, want the codec's", r.Reason)
			}
		})
	}
	for _, c := range []struct {
		err  error
		code string
	}{
		{cards.ErrMisroutedProperty, RefuseMisrouted},
		{cards.ErrUntrustedSessionKey, RefuseUntrustedKey},
		{cards.ErrNeedsNewSessionKey, RefuseUnsupportedChange},
	} {
		t.Run(c.err.Error(), func(t *testing.T) {
			refusedWith(t, asRefusal(fmt.Errorf("sealing the shared encrypted part: %w", c.err)), c.code)
		})
	}
	t.Run("a fault stays a fault", func(t *testing.T) {
		fault := errors.New("signing failed")
		if err := asRefusal(fault); err != fault { //nolint:errorlint // the very value, not a wrapper
			t.Errorf("asRefusal(fault) = %v, want it unchanged", err)
		}
		if asRefusal(nil) != nil {
			t.Error("asRefusal(nil) is not nil")
		}
	})
	if RefuseMisrouted != "pcb:misrouted-stored-line" {
		t.Errorf("RefuseMisrouted = %s, SPEC §5.3 names pcb:misrouted-stored-line", RefuseMisrouted)
	}
}

func titleEdit(t *testing.T) string {
	return cal(with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))
}

// deletesEveryRow asserts that PlanDelete plans the deletion of g's rows,
// in order (ruling M4-R27: a delete skips the trust checks).
func deletesEveryRow(t *testing.T, g Group) {
	t.Helper()
	p, err := PlanDelete(g, ownTest)
	if err != nil {
		t.Fatalf("PlanDelete: %v", err)
	}
	var want []string
	for _, r := range g.Rows {
		want = append(want, "delete:"+r.ID)
	}
	if got := describe(p); got != "["+strings.Join(want, " ")+"]" {
		t.Errorf("delete ops = %s, want %v", got, want)
	}
}

// The refusals of Patch, Seal and SessionKeys, reached through Plan.
func TestPlanRefusalsFromPatchSealAndKeys(t *testing.T) {
	t.Run("a stored signed part holding an encrypted-only line", func(t *testing.T) {
		clear := map[ical.PartKind]string{ical.CalendarSigned: frag("UID:"+planUID, stamp, "STATUS:CONFIRMED", "TRANSP:OPAQUE", "LOCATION:Room 4")}
		_, err := Plan(group(t, seed{id: "row-m", parts: masterParts(), clear: clear}), parse(t, titleEdit(t)), planDefaults(t))
		refusedWith(t, err, RefuseMisrouted)
	})
	t.Run("an update needing a session key the row lacks", func(t *testing.T) {
		// No calendar encrypted part, so no calendar session key: a first
		// COMMENT would need one (rulings M4-R13, M4-R15).
		_, err := Plan(group(t, seed{id: "row-m", parts: masterParts()}), parse(t, cal(append(masterBody(), "COMMENT:bring slides"))), planDefaults(t))
		refusedWith(t, err, RefuseUnsupportedChange)
	})
	t.Run("an unproven calendar session key, although the edit leaves it unused", func(t *testing.T) {
		// The calendar encrypted part holds nothing but UID and DTSTAMP:
		// nothing proves its key (ical.ProvesKey). SessionKeys errs, and
		// any error refuses.
		parts := masterParts()
		parts[ical.CalendarEncrypted] = frag("UID:"+planUID, stamp)
		g := group(t, seed{id: "row-m", parts: parts})
		if _, _, err := g.Rows[0].Event.SessionKeys(); !errors.Is(err, cards.ErrUntrustedSessionKey) {
			t.Fatalf("precondition: SessionKeys err = %v", err)
		}
		_, err := Plan(g, parse(t, titleEdit(t)), planDefaults(t))
		refusedWith(t, err, RefuseUntrustedKey)
	})
	t.Run("parts proving another UID", func(t *testing.T) {
		// The row's UID column is the event's, but its parts were made for
		// another UID: the proof is bound to the row's UID and fails.
		parts := masterParts()
		for k, text := range parts {
			parts[k] = strings.ReplaceAll(text, "UID:"+planUID, "UID:other@pcb.test")
		}
		_, err := Plan(group(t, seed{id: "row-m", parts: parts}), parse(t, titleEdit(t)), planDefaults(t))
		refusedWith(t, err, RefuseUntrustedKey)
	})
}

// fullParts is a master with every kind of part we write.
func fullParts() map[ical.PartKind]string {
	p := attendeeParts()
	p[ical.CalendarEncrypted] = frag("UID:"+planUID, stamp, "COMMENT:bring slides")
	return p
}

// Rulings M4-R18, M4-R19: the group is checked before anything is planned:
// a part not authored by us, a part of ours unsigned (any kind, the
// attendees and personal parts included, unlike the render's marker) or
// failing its signature, a part that does not decrypt, a row of another
// UID. The body adds an attendee, which planning would refuse otherwise
// (the control case): the group's refusal comes first. A delete re-signs
// nothing and skips these checks (ruling M4-R27): it is planned.
func TestGroupChecksComeBeforePlanning(t *testing.T) {
	body := parse(t, cal(append(with(t, masterBody(), map[string]string{"SEQUENCE:2": ""}), "SEQUENCE:2", "COMMENT:bring slides",
		"ORGANIZER;CN=Me:mailto:"+meEmail, "ATTENDEE;CN=Ann:mailto:ann@x.test", "ATTENDEE;CN=Bob:mailto:bob@x.test")))
	base := func() seed { return seed{id: "row-m", parts: fullParts(), attendees: annStatus} }
	t.Run("control", func(t *testing.T) {
		_, err := Plan(group(t, base()), body, planDefaults(t))
		refusedWith(t, err, RefuseAttendeeChange)
	})
	all := []ical.PartKind{ical.SharedSigned, ical.SharedEncrypted, ical.CalendarSigned, ical.CalendarEncrypted, ical.Attendees}
	type fault struct {
		name string
		seed func() seed
		code string
	}
	var faults []fault
	for _, k := range all {
		faults = append(faults,
			fault{"foreign " + k.String(), func() seed { s := base(); s.foreign = []ical.PartKind{k}; return s }, RefuseNotOurs},
			fault{"unsigned " + k.String(), func() seed { s := base(); s.unsigned = []ical.PartKind{k}; return s }, RefuseUnverified},
			fault{"bad signature on the " + k.String(), func() seed { s := base(); s.badSig = []ical.PartKind{k}; return s }, RefuseUnverified},
		)
	}
	faults = append(faults,
		fault{"an unsigned personal part of ours", func() seed { s := base(); s.personal = "own-unsigned"; return s }, RefuseUnverified},
		fault{"a personal part that does not decrypt", func() seed { s := base(); s.personal = "undecryptable"; return s }, RefuseUndecryptable},
		// Write-I3: never re-sent, so never left behind by an update.
		fault{"a verified personal part of ours", func() seed { s := base(); s.personal = "own"; return s }, RefusePersonalPart},
		fault{"a row of another UID", func() seed { s := base(); s.uidColumn = "other@pcb.test"; return s }, RefuseUntrustedKey},
		fault{"two shared encrypted parts", func() seed { s := base(); s.dup = []ical.PartKind{ical.SharedEncrypted}; return s }, RefuseUnsupportedChange},
	)
	for _, f := range faults {
		t.Run(f.name, func(t *testing.T) {
			g := group(t, f.seed())
			if g.Rows[0].Placeholder {
				t.Fatal("precondition: the row renders as a placeholder")
			}
			p, err := Plan(g, body, planDefaults(t))
			refusedWith(t, err, f.code)
			if len(p.Ops) != 0 {
				t.Errorf("a refused plan has ops %s", describe(p))
			}
			deletesEveryRow(t, g)
		})
	}
	t.Run("two exception rows for one occurrence", func(t *testing.T) {
		g := group(t, seed{id: "row-m", parts: seriesParts("SEQUENCE:1")},
			seed{id: "row-x1", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1")},
			seed{id: "row-x2", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1")})
		_, err := Plan(g, parse(t, cal(seriesBody("SEQUENCE:1"), exceptionBody(22, "SEQUENCE:1"))), planDefaults(t))
		refusedWith(t, err, RefuseUnsupportedChange)
	})
}

// Ruling M4-R8: a body without DTSTAMP takes the write time (UTC) in every
// part; without DTEND (and DURATION), a timed event ends at its start and
// an all-day one the next day.
func TestMissingStampAndEndAreDefaulted(t *testing.T) {
	for _, c := range []struct {
		name, start, end string
	}{
		{"timed", "DTSTART;TZID=Europe/Paris:20261115T100000", "DTEND;TZID=Europe/Paris:20261115T100000"},
		{"all day", "DTSTART;VALUE=DATE:20261231", "DTEND;VALUE=DATE:20270101"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := plan(t, Group{UID: planUID}, cal([]string{"UID:" + planUID, c.start, "SUMMARY:Party"}))
			if !p.Created || len(p.Ops) != 1 || p.Ops[0].Create == nil {
				t.Fatalf("ops = %s (created %v), want one create", describe(p), p.Created)
			}
			got := open(t, p.Ops[0], nil)
			for k, text := range got.parts {
				if l := lineOf(text, "DTSTAMP"); l != "DTSTAMP:20261112T083000Z" {
					t.Errorf("%s DTSTAMP = %q, want the write time", k, l)
				}
			}
			if l := lineOf(got.parts[ical.SharedSigned], "DTEND"); l != c.end {
				t.Errorf("DTEND = %q, want %q", l, c.end)
			}
		})
	}
	t.Run("a DTSTAMP sent is kept", func(t *testing.T) {
		p := plan(t, Group{UID: planUID}, cal(masterBody()))
		if l := lineOf(open(t, onlyCreate(t, p), nil).parts[ical.SharedSigned], "DTSTAMP"); l != stamp {
			t.Errorf("DTSTAMP = %q, want the body's", l)
		}
	})
}

// Ruling M4-R9: editing an existing attendee's parameters (PARTSTAT, ROLE,
// CN) is not written: the stored line stays byte for byte, and the update
// re-sends the row's attendee statuses (research A.2: a [] would wipe the
// RSVPs).
func TestAttendeeParameterEditsAreIgnored(t *testing.T) {
	stored := seed{id: "row-m", parts: attendeeParts(), attendees: annStatus}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	body := with(t, attendeeBody(), map[string]string{
		"SUMMARY:Standup": "SUMMARY:Planning",
		"ATTENDEE;CN=Ann;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:ann@x.test": "ATTENDEE;CN=Annie;ROLE=OPT-PARTICIPANT;PARTSTAT=DECLINED:mailto:ann@x.test",
	})
	p := plan(t, g, cal(body))
	got := open(t, onlyUpdate(t, p, "row-m"), &stored)
	if got.parts[ical.Attendees] != attendeeParts()[ical.Attendees] {
		t.Errorf("attendees part =\n%q\nwant it as stored", got.parts[ical.Attendees])
	}
	if a := got.field("Attendees"); a != `[{"Token":"tok1","Status":3,"Comment":{"Message":"see you","Type":0}}]` {
		t.Errorf("Attendees = %s, want the row's", a)
	}
}

// Research A.2 (Task 5 review): an update re-sends the stored row's
// Attendees, Color and IsOrganizer, never a zero value; a create sends Color
// null and no attendee; a new exception takes its master's Color.
func TestRowFieldsOnCreateAndUpdate(t *testing.T) {
	one := 1
	stored := seed{id: "row-m", parts: seriesParts("SEQUENCE:1"), attendees: annStatus, color: "#3CBB3A", isOrganizer: &one}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	p := plan(t, g, cal(with(t, seriesBody("SEQUENCE:1"), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}), exceptionBody(22, "SEQUENCE:1")))
	if got := describe(p); got != "[update:row-m create]" {
		t.Fatalf("ops = %s", got)
	}
	up := open(t, p.Ops[0], &stored)
	for name, want := range map[string]string{
		"Color": `"#3CBB3A"`, "IsOrganizer": "1",
		"Attendees": `[{"Token":"tok1","Status":3,"Comment":{"Message":"see you","Type":0}}]`,
	} {
		if got := up.field(name); got != want {
			t.Errorf("update %s = %s, want %s", name, got, want)
		}
	}
	exc := open(t, p.Ops[1], nil)
	if got := exc.field("Color"); got != `"#3CBB3A"` {
		t.Errorf("new exception Color = %s, want the master's", got)
	}
	if got := exc.field("Attendees"); got != "[]" {
		t.Errorf("new exception Attendees = %s, want [] (its master has no attendee line)", got)
	}
	if got := exc.field("IsOrganizer"); got != "1" {
		t.Errorf("new exception IsOrganizer = %s, want the master's", got)
	}
	t.Run("a row without colour", func(t *testing.T) {
		plain := seed{id: "row-p", parts: masterParts()}.row(t)
		gp := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{plain}}, groupKeys(t))
		got := open(t, onlyUpdate(t, plan(t, gp, titleEdit(t)), "row-p"), &plain)
		for name, want := range map[string]string{"Color": "null", "Attendees": "[]", "IsOrganizer": "<absent>"} {
			if v := got.field(name); v != want {
				t.Errorf("update %s = %s, want %s", name, v, want)
			}
		}
	})
	t.Run("a create", func(t *testing.T) {
		got := open(t, onlyCreate(t, plan(t, Group{UID: planUID}, cal(masterBody()))), nil)
		for name, want := range map[string]string{"Color": "null", "Attendees": "[]", "IsOrganizer": "<absent>"} {
			if v := got.field(name); v != want {
				t.Errorf("create %s = %s, want %s", name, v, want)
			}
		}
	})
}

// Research B.5, ruling M4-R15: an update reuses the row's session keys and
// carries no key packet (its parts open with the stored key packets); a
// create mints keys and wraps them to the primary calendar key.
func TestUpdateCarriesNoKeyPacketsAndCreateMints(t *testing.T) {
	stored := seed{id: "row-m", parts: fullParts(), attendees: annStatus}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	body := with(t, append(attendeeBody(), "COMMENT:bring slides"), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"})
	op := onlyUpdate(t, plan(t, g, cal(body)), "row-m")
	if b := op.Update.Body; b.SharedKeyPacket != "" || b.CalendarKeyPacket != "" {
		t.Fatal("the update carries a key packet")
	}
	got := open(t, op, &stored) // the stored key packets open every part
	for _, k := range []ical.PartKind{ical.SharedEncrypted, ical.CalendarEncrypted, ical.Attendees} {
		if got.parts[k] == "" {
			t.Errorf("no %s", k)
		}
	}
	if !strings.Contains(got.parts[ical.SharedEncrypted], "SUMMARY:Planning") {
		t.Error("the edit is not in the shared encrypted part")
	}
	p := plan(t, Group{UID: planUID}, cal(append(masterBody(), "COMMENT:bring slides")))
	c := onlyCreate(t, p).Create
	if c.SharedKeyPacket == "" || c.CalendarKeyPacket == "" {
		t.Fatal("the create carries no key packet")
	}
	other := ring(t, keySet(t).otherCal)
	for _, kp := range []string{c.SharedKeyPacket, c.CalendarKeyPacket} {
		b, err := base64.StdEncoding.DecodeString(kp)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.DecryptSessionKey(b); err == nil {
			t.Error("a key packet opens with another calendar key")
		}
	}
	if got := open(t, p.Ops[0], nil); !strings.Contains(got.parts[ical.CalendarEncrypted], "COMMENT:bring slides") {
		t.Error("the created calendar encrypted part does not open with the calendar key")
	}
}

// Ruling M4-R11, research E.3: a series whose master is gone is sent back
// with Thunderbird's faked master, which ParseWrite drops: its exception
// rows are updated (or deleted when left out), and no master and no new
// exception is ever created.
func TestExceptionsOnlyBodyUpdatesExceptionRows(t *testing.T) {
	x22 := seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1")}.row(t)
	x29 := seed{id: "row-x29", rid: rid(29), parts: exceptionParts(29, "SEQUENCE:1")}.row(t)
	orphans := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{x22, x29}}, groupKeys(t))
	faked := append(with(t, seriesBody("SEQUENCE:1"), nil), "X-MOZ-FAKED-MASTER:1")
	edited := with(t, exceptionBody(22, "SEQUENCE:1"), map[string]string{"SUMMARY:Standup moved": "SUMMARY:Standup moved again"})
	t.Run("an edited exception", func(t *testing.T) {
		in := parse(t, cal(faked, edited, exceptionBody(29, "SEQUENCE:1")))
		if in.Master != nil {
			t.Fatal("precondition: ParseWrite kept the faked master")
		}
		p, err := Plan(orphans, in, planDefaults(t))
		if err != nil {
			t.Fatal(err)
		}
		got := open(t, onlyUpdate(t, p, "row-x22"), &x22)
		if !strings.Contains(got.parts[ical.SharedEncrypted], "SUMMARY:Standup moved again") {
			t.Error("the edit is not written")
		}
	})
	t.Run("an exception left out", func(t *testing.T) {
		p := plan(t, orphans, cal(faked, exceptionBody(22, "SEQUENCE:1")))
		if got := describe(p); got != "[delete:row-x29]" {
			t.Errorf("ops = %s", got)
		}
	})
	t.Run("a new exception", func(t *testing.T) {
		_, err := Plan(orphans, parse(t, cal(faked, exceptionBody(22, "SEQUENCE:1"), exceptionBody(26, "SEQUENCE:1"))), planDefaults(t))
		refusedWith(t, err, RefuseUnsupportedChange)
	})
	t.Run("a real master", func(t *testing.T) {
		_, err := Plan(orphans, parse(t, cal(seriesBody("SEQUENCE:1"), exceptionBody(22, "SEQUENCE:1"))), planDefaults(t))
		refusedWith(t, err, RefuseUnsupportedChange)
	})
	t.Run("an event created without its master", func(t *testing.T) {
		_, err := Plan(Group{UID: planUID}, parse(t, cal(faked, exceptionBody(22, "SEQUENCE:1"))), planDefaults(t))
		refusedWith(t, err, RefuseUnsupportedChange)
	})
	t.Run("a body leaving out an existing master", func(t *testing.T) {
		g := group(t, seed{id: "row-m", parts: seriesParts("SEQUENCE:1")}, seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1")})
		_, err := Plan(g, parse(t, cal(faked, exceptionBody(22, "SEQUENCE:1"))), planDefaults(t))
		refusedWith(t, err, RefuseUnsupportedChange)
	})
}

// A create plans every row of the body in one call, master first; a DELETE
// plans every row of the group, duplicate masters included; a PUT edits the
// master the render serves (ruling M3-R3: the latest edit) and leaves a
// hidden duplicate alone.
func TestCreateDeleteAndDuplicateMasters(t *testing.T) {
	p := plan(t, Group{UID: planUID}, cal(seriesBody("SEQUENCE:1"), exceptionBody(29, "SEQUENCE:0"), exceptionBody(22, "SEQUENCE:0")))
	if got := describe(p); !p.Created || got != "[create create create]" {
		t.Fatalf("ops = %s (created %v)", got, p.Created)
	}
	for i, want := range []string{"", "RECURRENCE-ID;TZID=Europe/Paris:20261122T100000", "RECURRENCE-ID;TZID=Europe/Paris:20261129T100000"} {
		if l := lineOf(open(t, p.Ops[i], nil).parts[ical.SharedSigned], "RECURRENCE-ID"); l != want {
			t.Errorf("op %d RECURRENCE-ID = %q, want %q", i, l, want)
		}
	}
	g := group(t, seed{id: "row-a", parts: masterParts(), lastEdit: 200}, seed{id: "row-b", parts: masterParts(), lastEdit: 100},
		seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:2")})
	d, err := PlanDelete(g, ownTest)
	if err != nil {
		t.Fatal(err)
	}
	if got := describe(d); got != "[delete:row-a delete:row-b delete:row-x22]" {
		t.Errorf("delete ops = %s", got)
	}
	if _, err := PlanDelete(Group{UID: planUID}, ownTest); err == nil {
		t.Error("PlanDelete of no rows succeeded")
	}
	u := plan(t, g, cal(with(t, masterBody(), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}), exceptionBody(22, "SEQUENCE:2")))
	onlyUpdate(t, u, "row-a")
}

// Plan works on the body's UID only.
func TestPlanNeedsTheGroupsUID(t *testing.T) {
	if _, err := Plan(Group{UID: "another@pcb.test"}, parse(t, cal(masterBody())), planDefaults(t)); err == nil {
		t.Error("Plan accepted a body of another UID")
	}
}

// Ruling M4-R28: Thunderbird copies the master's attendees into a new
// exception. The same set, by address (scheme and case folded), is allowed:
// the new row takes the master's attendee lines as stored, X-PM-TOKEN
// included, and its statuses, so the RSVPs stay as they are.
func TestNewExceptionTakesTheMastersAttendees(t *testing.T) {
	parts := attendeeParts()
	parts[ical.SharedSigned] = frag("UID:"+planUID, stamp, "DTSTART;TZID=Europe/Paris:20261115T100000",
		"DTEND;TZID=Europe/Paris:20261115T110000", "RRULE:FREQ=WEEKLY;COUNT=10", "SEQUENCE:2", "ORGANIZER;CN=Me:mailto:"+meEmail)
	one := 1
	g := group(t, seed{id: "row-m", parts: parts, attendees: annStatus, isOrganizer: &one})
	master := append(seriesBody("SEQUENCE:2"), "ORGANIZER;CN=Me:mailto:"+meEmail,
		"ATTENDEE;CN=Ann;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:ann@x.test")
	exception := append(exceptionBody(22, "SEQUENCE:2"), "ORGANIZER;CN=Me:mailto:"+meEmail,
		"ATTENDEE;CN=Ann;PARTSTAT=ACCEPTED:MAILTO:Ann@X.test")
	p := plan(t, g, cal(master, exception))
	got := open(t, onlyCreate(t, p), nil)
	want := frag("UID:"+planUID, stamp, "ATTENDEE;CN=Ann;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tok1:mailto:ann@x.test")
	if got.parts[ical.Attendees] != want {
		t.Errorf("attendees part =\n%q\nwant\n%q", got.parts[ical.Attendees], want)
	}
	if a := got.field("Attendees"); a != `[{"Token":"tok1","Status":3,"Comment":{"Message":"see you","Type":0}}]` {
		t.Errorf("Attendees = %s, want the master's", a)
	}
	if l := lineOf(got.parts[ical.SharedSigned], "RECURRENCE-ID"); l != "RECURRENCE-ID;TZID=Europe/Paris:20261122T100000" {
		t.Errorf("RECURRENCE-ID = %q", l)
	}
	if v := got.field("IsOrganizer"); v != "1" {
		t.Errorf("IsOrganizer = %s, want the master's", v)
	}
	// The organizer goes with the attendees: the master's line, whether the
	// client's names it otherwise or leaves it out; another address is
	// refused (review M5).
	ann := "ATTENDEE;CN=Ann;PARTSTAT=ACCEPTED:mailto:ann@x.test"
	for name, organizer := range map[string][]string{
		"the same organizer spelt otherwise": {"ORGANIZER:MAILTO:ME@PCB.TEST"},
		"no organizer":                       nil,
	} {
		t.Run(name, func(t *testing.T) {
			got := open(t, onlyCreate(t, plan(t, g, cal(master, append(append(exceptionBody(22, "SEQUENCE:2"), organizer...), ann)))), nil)
			if l := lineOf(got.parts[ical.SharedSigned], "ORGANIZER"); l != "ORGANIZER;CN=Me:mailto:"+meEmail {
				t.Errorf("ORGANIZER = %q, want the master's line", l)
			}
		})
	}
	t.Run("another organizer", func(t *testing.T) {
		_, err := Plan(g, parse(t, cal(master, append(exceptionBody(22, "SEQUENCE:2"), "ORGANIZER:mailto:bob@x.test", ann))), planDefaults(t))
		refusedWith(t, err, RefuseAttendeeChange)
	})
}

// Review M1: the row's fields the render never reads are read only when
// re-sent. A shape we cannot re-send is a fault, never a placeholder, and
// never blocks a delete; a row the render cannot open is a placeholder for
// a PUT and deleted all the same.
func TestOddRowShapes(t *testing.T) {
	t.Run("IsOrganizer of another type", func(t *testing.T) {
		g := group(t, seed{id: "row-m", parts: masterParts(), fields: map[string]any{"IsOrganizer": true}})
		if g.Rows[0].Placeholder {
			t.Fatal("precondition: the render cannot open the row")
		}
		deletesEveryRow(t, g)
		if p := plan(t, g, cal(masterBody())); len(p.Ops) != 0 { // nothing re-sent: no fault
			t.Errorf("ops = %s, want none", describe(p))
		}
		_, err := Plan(g, parse(t, titleEdit(t)), planDefaults(t))
		var r *WriteRefusal
		if err == nil || errors.As(err, &r) {
			t.Errorf("err = %v, want a fault", err)
		}
	})
	t.Run("an attendee status that is not a number", func(t *testing.T) {
		g := group(t, seed{id: "row-m", parts: masterParts(), attendees: `[{"ID":"a1","Token":"tok1","Status":"3"}]`})
		if !g.Rows[0].Placeholder {
			t.Fatal("precondition: the render opens the row")
		}
		_, err := Plan(g, parse(t, titleEdit(t)), planDefaults(t))
		refusedWith(t, err, RefusePlaceholder)
		deletesEveryRow(t, g)
	})
	t.Run("an address key packet of another type", func(t *testing.T) {
		g := group(t, seed{id: "row-m", parts: masterParts(), fields: map[string]any{"AddressKeyPacket": map[string]int{"x": 1}}})
		_, err := PlanDelete(g, ownTest)
		refusedWith(t, err, RefuseInvitation)
	})
	t.Run("a row that is not JSON", func(t *testing.T) {
		g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{{ID: "row-m", UID: planUID, Raw: []byte("not json")}}}, groupKeys(t))
		_, err := PlanDelete(g, ownTest)
		var r *WriteRefusal
		if err == nil || errors.As(err, &r) {
			t.Errorf("err = %v, want a fault", err)
		}
	})
}

// 7b must pass the write time: a zero one would stamp year 1.
func TestPlanNeedsTheWriteTime(t *testing.T) {
	d := planDefaults(t)
	d.Now = time.Time{}
	_, err := Plan(Group{UID: planUID}, parse(t, cal(masterBody())), d)
	var r *WriteRefusal
	if err == nil || errors.As(err, &r) {
		t.Errorf("err = %v, want a fault", err)
	}
}

// Without the account's addresses no event can be told an invitation or
// not (design §6.1): a fault, never a guess, for a PUT and a DELETE.
func TestPlanNeedsTheAccountsAddresses(t *testing.T) {
	d := planDefaults(t)
	d.Own = nil
	g := group(t, seed{id: "row-m", parts: masterParts()})
	_, err := Plan(g, parse(t, titleEdit(t)), d)
	var r *WriteRefusal
	if err == nil || errors.As(err, &r) {
		t.Errorf("Plan: err = %v, want a fault", err)
	}
	if _, err := PlanDelete(g, nil); err == nil || errors.As(err, &r) {
		t.Errorf("PlanDelete: err = %v, want a fault", err)
	}
}

// Review M4: edge cases of matching and SEQUENCE.
func TestSeriesEdgeCases(t *testing.T) {
	t.Run("an all-day series exception is updated in place", func(t *testing.T) {
		// ParseWrite keys a DATE RECURRENCE-ID at midnight UTC, as Proton's
		// RecurrenceID column: the row is matched, not deleted and re-created.
		day := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC).Unix()
		mp := map[ical.PartKind]string{
			ical.SharedSigned:    frag("UID:"+planUID, stamp, "DTSTART;VALUE=DATE:20261115", "DTEND;VALUE=DATE:20261116", "RRULE:FREQ=WEEKLY;COUNT=10", "SEQUENCE:1"),
			ical.SharedEncrypted: frag("UID:"+planUID, stamp, "SUMMARY:Holiday"),
			ical.CalendarSigned:  frag("UID:"+planUID, stamp, "STATUS:CONFIRMED"),
		}
		xp := map[ical.PartKind]string{
			ical.SharedSigned:    frag("UID:"+planUID, stamp, "RECURRENCE-ID;VALUE=DATE:20261122", "DTSTART;VALUE=DATE:20261123", "DTEND;VALUE=DATE:20261124", "SEQUENCE:1"),
			ical.SharedEncrypted: frag("UID:"+planUID, stamp, "SUMMARY:Holiday moved"),
			ical.CalendarSigned:  frag("UID:"+planUID, stamp, "STATUS:CONFIRMED"),
		}
		x := seed{id: "row-x", rid: &day, fullDay: true, parts: xp}.row(t)
		g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{seed{id: "row-m", fullDay: true, parts: mp}.row(t), x}}, groupKeys(t))
		alarm := []string{"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15H", "END:VALARM"}
		master := append([]string{"UID:" + planUID, stamp, "DTSTART;VALUE=DATE:20261115", "DTEND;VALUE=DATE:20261116",
			"RRULE:FREQ=WEEKLY;COUNT=10", "SEQUENCE:1", "SUMMARY:Holiday", "STATUS:CONFIRMED"}, alarm...)
		exc := append([]string{"UID:" + planUID, stamp, "RECURRENCE-ID;VALUE=DATE:20261122", "DTSTART;VALUE=DATE:20261123",
			"DTEND;VALUE=DATE:20261124", "SEQUENCE:1", "SUMMARY:Holiday moved again", "STATUS:CONFIRMED"}, alarm...)
		got := open(t, onlyUpdate(t, plan(t, g, cal(master, exc)), "row-x"), &x)
		if !strings.Contains(got.parts[ical.SharedEncrypted], "SUMMARY:Holiday moved again") {
			t.Error("the edit is not written")
		}
	})
	t.Run("an RRULE change raises a kept exception with its master", func(t *testing.T) {
		stored := seed{id: "row-m", parts: seriesParts("SEQUENCE:1")}.row(t)
		x22 := seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1")}.row(t)
		g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored, x22}}, groupKeys(t))
		master := with(t, seriesBody("SEQUENCE:1"), map[string]string{"RRULE:FREQ=WEEKLY;COUNT=10": "RRULE:FREQ=WEEKLY;COUNT=12"})
		p := plan(t, g, cal(master, exceptionBody(22, "SEQUENCE:1")))
		if got := describe(p); got != "[update:row-m update:row-x22]" {
			t.Fatalf("ops = %s", got)
		}
		for i, r := range []*cache.StoredRow{&stored, &x22} {
			if l := lineOf(open(t, p.Ops[i], r).parts[ical.SharedSigned], "SEQUENCE"); l != "SEQUENCE:2" {
				t.Errorf("%s SEQUENCE = %q, want SEQUENCE:2", r.ID, l)
			}
		}
	})
	t.Run("an exception without attendees under a master with some stays editable", func(t *testing.T) {
		// Ruling M4-R28 applies to new exceptions; an existing row is
		// compared with its own attendees (none).
		parts := attendeeParts()
		parts[ical.SharedSigned] = frag("UID:"+planUID, stamp, "DTSTART;TZID=Europe/Paris:20261115T100000",
			"DTEND;TZID=Europe/Paris:20261115T110000", "RRULE:FREQ=WEEKLY;COUNT=10", "SEQUENCE:2", "ORGANIZER;CN=Me:mailto:"+meEmail)
		x22 := seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:2")}.row(t)
		g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{seed{id: "row-m", parts: parts, attendees: annStatus}.row(t), x22}}, groupKeys(t))
		master := append(seriesBody("SEQUENCE:2"), "ORGANIZER;CN=Me:mailto:"+meEmail,
			"ATTENDEE;CN=Ann;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:ann@x.test")
		exc := with(t, exceptionBody(22, "SEQUENCE:2"), map[string]string{"SUMMARY:Standup moved": "SUMMARY:Standup moved again"})
		got := open(t, onlyUpdate(t, plan(t, g, cal(master, exc)), "row-x22"), &x22)
		if !strings.Contains(got.parts[ical.SharedEncrypted], "SUMMARY:Standup moved again") {
			t.Error("the edit is not written")
		}
	})
}

// Fix 3: only a master's DTSTART must be an occurrence of its RRULE. An
// exception moved to a day off the rule (here a Wednesday of a Mondays
// series) carries no rule and is planned, with the series and against a
// stored master alike; the same day as the master's start is refused.
func TestAnExceptionMovedOffTheRuleIsPlanned(t *testing.T) {
	master := []string{"UID:" + planUID, stamp, "DTSTART;TZID=Europe/Paris:20261116T100000", "DTEND;TZID=Europe/Paris:20261116T110000",
		"RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=3", "SUMMARY:Standup"}
	exception := []string{"UID:" + planUID, stamp, "RECURRENCE-ID;TZID=Europe/Paris:20261123T100000",
		"DTSTART;TZID=Europe/Paris:20261125T100000", "DTEND;TZID=Europe/Paris:20261125T110000", "SUMMARY:Standup moved"}
	p := plan(t, Group{UID: planUID}, cal(master, exception))
	if len(p.Ops) != 2 || p.Ops[0].Create == nil || p.Ops[1].Create == nil {
		t.Errorf("the series with its exception: ops = %s, want two creates", describe(p))
	}

	stored := seed{id: "row-m", parts: map[ical.PartKind]string{
		ical.SharedSigned:    frag("UID:"+planUID, stamp, "DTSTART;TZID=Europe/Paris:20261116T100000", "DTEND;TZID=Europe/Paris:20261116T110000", "RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=3"),
		ical.SharedEncrypted: frag("UID:"+planUID, stamp, "SUMMARY:Standup"),
	}}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	if p := plan(t, g, cal(master, exception)); !slices.ContainsFunc(p.Ops, func(op events.Op) bool { return op.Create != nil }) {
		t.Errorf("an exception added to the stored series: ops = %s, want its create", describe(p))
	}

	offMaster := with(t, master, map[string]string{
		"DTSTART;TZID=Europe/Paris:20261116T100000": "DTSTART;TZID=Europe/Paris:20261125T100000",
		"DTEND;TZID=Europe/Paris:20261116T110000":   "DTEND;TZID=Europe/Paris:20261125T110000",
	})
	_, err := Plan(Group{UID: planUID}, parse(t, cal(offMaster)), planDefaults(t))
	refusedWith(t, err, "pcb:"+string(ical.UnsupportedRecurrence))
}

// Fix 5 (live 2026-11-13, HUMAN-CHECKS 6.3 D7): Proton refuses an
// exception of a master whose signed part has no SEQUENCE, so every master
// pcb writes carries one: the client's, or 0. A master stored without one
// gets SEQUENCE:0 when it is written anyway, and when an exception is
// created beside it; an unchanged body still plans nothing.
func TestEveryWrittenMasterCarriesASequence(t *testing.T) {
	seqOf := func(t *testing.T, o opened) string {
		t.Helper()
		var lines []string
		for _, text := range o.parts {
			for l := range strings.SplitSeq(text, "\r\n") {
				if strings.HasPrefix(l, "SEQUENCE") {
					lines = append(lines, l)
				}
			}
		}
		return strings.Join(lines, " ")
	}
	noSeq := with(t, masterBody(), map[string]string{"SEQUENCE:2": ""})
	t.Run("a create", func(t *testing.T) {
		for _, c := range []struct {
			name string
			body string
			want string
		}{
			{"a single event without SEQUENCE", cal(noSeq), "SEQUENCE:0"},
			{"a series without SEQUENCE", cal(with(t, noSeq, nil, "RRULE:FREQ=DAILY;COUNT=5")), "SEQUENCE:0"},
			{"the client's SEQUENCE", cal(masterBody()), "SEQUENCE:2"},
		} {
			if got := seqOf(t, open(t, onlyCreate(t, plan(t, Group{UID: planUID}, c.body)), nil)); got != c.want {
				t.Errorf("%s: %q, want %q", c.name, got, c.want)
			}
		}
	})
	parts := masterParts()
	parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "SEQUENCE:2\r\n", "", 1)
	parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "DTEND;TZID=Europe/Paris:20261115T110000", "DTEND;TZID=Europe/Paris:20261115T110000\r\nRRULE:FREQ=DAILY;COUNT=5", 1)
	stored := seed{id: "row-m", parts: parts}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{stored}}, groupKeys(t))
	series := with(t, noSeq, map[string]string{"DTEND;TZID=Europe/Paris:20261115T110000": "DTEND;TZID=Europe/Paris:20261115T110000\r\nRRULE:FREQ=DAILY;COUNT=5"})
	series = strings.Split(strings.Join(series, "\r\n"), "\r\n")
	if p := plan(t, g, cal(series)); len(p.Ops) != 0 {
		t.Errorf("the stored series re-sent unchanged, no SEQUENCE: ops = %s, want none", describe(p))
	}
	if got := seqOf(t, open(t, onlyUpdate(t, plan(t, g, cal(with(t, series, map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))), "row-m"), &stored)); got != "SEQUENCE:0" {
		t.Errorf("a title edit of the series stored without SEQUENCE: %q, want SEQUENCE:0", got)
	}
	exception := []string{"UID:" + planUID, stamp, "RECURRENCE-ID;TZID=Europe/Paris:20261116T100000",
		"DTSTART;TZID=Europe/Paris:20261116T120000", "DTEND;TZID=Europe/Paris:20261116T130000", "SEQUENCE:1", "SUMMARY:Standup moved"}
	p := plan(t, g, cal(series, exception))
	if len(p.Ops) != 2 || p.Ops[0].Update == nil || p.Ops[0].Update.ID != "row-m" || p.Ops[1].Create == nil {
		t.Fatalf("an exception beside the unchanged series: ops = %s, want the master's update, then the create", describe(p))
	}
	if got := seqOf(t, open(t, p.Ops[0], &stored)); got != "SEQUENCE:0" {
		t.Errorf("the master beside the new exception: %q, want SEQUENCE:0", got)
	}
	if got := seqOf(t, open(t, p.Ops[1], nil)); got != "SEQUENCE:1" {
		t.Errorf("the new exception: %q, want its SEQUENCE:1", got)
	}
	// An exception keeps the earlier rules: none sent, none stored, and its
	// master's 0: no SEQUENCE written (Proton taking it is assumed: the
	// live D7 bisection sent exceptions with SEQUENCE:0 only).
	p = plan(t, g, cal(series, with(t, exception, map[string]string{"SEQUENCE:1": ""})))
	if len(p.Ops) != 2 || p.Ops[1].Create == nil {
		t.Fatalf("an exception without SEQUENCE: ops = %s, want the master's update, then the create", describe(p))
	}
	if got := seqOf(t, open(t, p.Ops[1], nil)); got != "" {
		t.Errorf("the new exception without SEQUENCE: %q, want none written", got)
	}
}

// Fix 5 round 1 (ruling): any write touching a series whose stored master
// has no SEQUENCE (an exception updated, created or deleted) also writes
// SEQUENCE:0 on the master in the same call, its body otherwise
// unchanged; a body that changes nothing still plans nothing.
func TestASeriesWriteGivesAMasterWithoutSequenceItsSequence(t *testing.T) {
	parts := seriesParts("SEQUENCE:0")
	parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "\r\nSEQUENCE:0", "", 1)
	m := seed{id: "row-m", parts: parts}.row(t)
	x := seed{id: "row-x22", rid: rid(22), parts: exceptionParts(22, "SEQUENCE:1")}.row(t)
	g := OpenGroup(cache.Group{UID: planUID, Rows: []cache.StoredRow{m, x}}, groupKeys(t))
	master := with(t, seriesBody("SEQUENCE:0"), map[string]string{"SEQUENCE:0": ""})
	exc := exceptionBody(22, "SEQUENCE:1")
	if p := plan(t, g, cal(master, exc)); len(p.Ops) != 0 {
		t.Errorf("the series as served: ops = %s, want none", describe(p))
	}
	seqOf := func(o opened) string {
		for l := range strings.SplitSeq(o.parts[ical.SharedSigned], "\r\n") {
			if strings.HasPrefix(l, "SEQUENCE") {
				return l
			}
		}
		return ""
	}
	for _, c := range []struct {
		name   string
		bodies [][]string
		want   string
	}{
		{"an exception edited", [][]string{master, with(t, exc, map[string]string{"SUMMARY:Standup moved": "SUMMARY:Standup moved again"})}, "[update:row-m update:row-x22]"},
		{"an exception deleted", [][]string{master}, "[update:row-m delete:row-x22]"},
		{"an exception created", [][]string{master, exc, exceptionBody(29, "SEQUENCE:1")}, "[update:row-m create]"},
	} {
		p := plan(t, g, cal(c.bodies...))
		if got := describe(p); got != c.want {
			t.Errorf("%s: ops = %s, want %s", c.name, got, c.want)
			continue
		}
		got := open(t, p.Ops[0], &m)
		if s := seqOf(got); s != "SEQUENCE:0" {
			t.Errorf("%s: the master's %q, want SEQUENCE:0", c.name, s)
		}
		// Only SEQUENCE is added: every other line of the master, in
		// every part, comes back as stored.
		if len(got.parts) != len(parts) {
			t.Errorf("%s: the master has %d part kinds, want %d", c.name, len(got.parts), len(parts))
		}
		for k, text := range parts {
			have := got.parts[k]
			if k == ical.SharedSigned {
				have = strings.Replace(have, "\r\nSEQUENCE:0", "", 1)
			}
			if have != text {
				t.Errorf("%s: the master's %s, SEQUENCE:0 aside =\n%q\nwant as stored\n%q", c.name, k, have, text)
			}
		}
	}
}

// Invitations (design §6.1): an event whose ORGANIZER is set and is not
// one of the account's addresses, whatever its key packets. Only its
// alarms change, through PUT …/personal (WritePlan.Personal), never
// through the sync call.

const organizerEmail = "boss@external.test"

// allKinds are the kinds of part a row may hold, the personal one aside.
var allKinds = []ical.PartKind{ical.SharedSigned, ical.SharedEncrypted, ical.CalendarSigned, ical.CalendarEncrypted, ical.Attendees}

// invitationParts is masterParts organised by organizerEmail, the account
// (meEmail) its attendee, not answered yet.
func invitationParts() map[ical.PartKind]string {
	p := masterParts()
	p[ical.SharedSigned] = frag("UID:"+planUID, stamp, "SEQUENCE:2", "DTSTART;TZID=Europe/Paris:20261115T100000",
		"DTEND;TZID=Europe/Paris:20261115T110000", "ORGANIZER;CN=Boss:mailto:"+organizerEmail)
	p[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokme:mailto:"+meEmail)
	return p
}

const meStatus = `[{"ID":"att-me","Token":"tokme","Status":0,"Comment":null}]`

// upgradedInvitation is an invitation already answered in Proton's web
// app: its shared key re-wrapped to the calendar key (no AddressKeyPacket),
// every part the organizer's.
func upgradedInvitation() seed {
	return seed{id: "row-m", parts: invitationParts(), attendees: meStatus, foreign: allKinds}
}

// invitationBody is what Thunderbird sends back for invitationParts
// unchanged: the rendered event, PARTSTAT injected, the defaults as its
// VALARM.
func invitationBody() []string {
	return append(masterBody(), "ORGANIZER;CN=Boss:mailto:"+organizerEmail,
		"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:"+meEmail)
}

// alarmTo is body with alarm15's trigger made trigger.
func alarmTo(t *testing.T, body []string, trigger string) []string {
	return with(t, body, map[string]string{"TRIGGER:-PT15M": "TRIGGER:" + trigger})
}

// wantPersonal asserts p writes nothing through the sync call and exactly
// want through PUT …/personal (row ID, then its Notifications as JSON).
func wantPersonal(t *testing.T, p WritePlan, want ...[2]string) {
	t.Helper()
	if len(p.Ops) != 0 || p.Created {
		t.Errorf("ops = %s (created %v), want none", describe(p), p.Created)
	}
	var got [][2]string
	for _, w := range p.Personal {
		b, err := json.Marshal(w.Notifications)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, [2]string{w.EventID, string(b)})
	}
	if !slices.Equal(got, want) {
		t.Errorf("personal writes = %v, want %v", got, want)
	}
}

func TestInvitationAlarmOnlyPlansPersonal(t *testing.T) {
	g := group(t, upgradedInvitation())
	if g.Rows[0].Placeholder || strings.Contains(string(g.Rows[0].Raw), "AddressKeyPacket") {
		t.Fatal("precondition: the upgraded invitation opens and has no AddressKeyPacket")
	}
	wantPersonal(t, plan(t, g, cal(alarmTo(t, invitationBody(), "-PT30M"))), [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	t.Run("every alarm removed is [], not the defaults", func(t *testing.T) {
		body := with(t, invitationBody(), map[string]string{"BEGIN:VALARM": "", "ACTION:DISPLAY": "", "TRIGGER:-PT15M": "",
			"DESCRIPTION:Reminder": "", "END:VALARM": ""})
		wantPersonal(t, plan(t, g, cal(body)), [2]string{"row-m", "[]"})
	})
	t.Run("the row's email reminder is kept", func(t *testing.T) {
		s := upgradedInvitation()
		s.notifications = `[{"Type":1,"Trigger":"-PT15M"},{"Type":0,"Trigger":"-PT1H"}]`
		wantPersonal(t, plan(t, group(t, s), cal(alarmTo(t, invitationBody(), "-PT5M"))),
			[2]string{"row-m", `[{"Type":1,"Trigger":"-PT5M"},{"Type":0,"Trigger":"-PT1H"}]`})
	})
	t.Run("an auto-added invitation (AddressKeyPacket)", func(t *testing.T) {
		s := upgradedInvitation()
		s.invitation = true
		g := group(t, s)
		if g.Rows[0].Placeholder {
			t.Fatal("precondition: the row does not open")
		}
		wantPersonal(t, plan(t, g, cal(alarmTo(t, invitationBody(), "-PT30M"))), [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	})
	t.Run("the row's colour is re-sent, null when it has none", func(t *testing.T) {
		for _, color := range []string{"", "#3CBB3A"} {
			s := upgradedInvitation()
			s.color = color
			p := plan(t, group(t, s), cal(alarmTo(t, invitationBody(), "-PT30M")))
			if len(p.Personal) != 1 {
				t.Fatalf("personal writes %v, want one", p.Personal)
			}
			got, err := json.Marshal(p.Personal[0].Color)
			want := "null"
			if color != "" {
				want = `"` + color + `"`
			}
			if err != nil || string(got) != want {
				t.Errorf("row colour %q: Color sent %s (%v), want %s", color, got, err, want)
			}
		}
	})
	t.Run("a row with a personal part", func(t *testing.T) {
		// pcb:personal-part guards the sync call's update, which would
		// leave the part out; PUT …/personal is the very way to write it.
		s := upgradedInvitation()
		s.personal = "own"
		wantPersonal(t, plan(t, group(t, s), cal(alarmTo(t, invitationBody(), "-PT30M"))), [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	})
	t.Run("a series: each row whose alarms change", func(t *testing.T) {
		organised := func(parts map[ical.PartKind]string) map[ical.PartKind]string {
			parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "SEQUENCE:1", "SEQUENCE:1\r\nORGANIZER:mailto:"+organizerEmail, 1)
			parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokme:mailto:"+meEmail)
			return parts
		}
		g := group(t, seed{id: "row-m", parts: organised(seriesParts("SEQUENCE:1")), attendees: meStatus, foreign: allKinds},
			seed{id: "row-x22", rid: rid(22), parts: organised(exceptionParts(22, "SEQUENCE:1")), attendees: meStatus, foreign: allKinds},
			seed{id: "row-x29", rid: rid(29), parts: organised(exceptionParts(29, "SEQUENCE:1")), attendees: meStatus, foreign: allKinds})
		org := []string{"ORGANIZER:mailto:" + organizerEmail, "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:" + meEmail}
		body := cal(append(seriesBody("SEQUENCE:1"), org...), append(alarmTo(t, exceptionBody(22, "SEQUENCE:1"), "-PT1H"), org...),
			append(exceptionBody(29, "SEQUENCE:1"), org...))
		wantPersonal(t, plan(t, g, body), [2]string{"row-x22", `[{"Type":1,"Trigger":"-PT1H"}]`})
	})
}

// Thunderbird's own lines change on every save of an invitation (design
// §6.1): DTSTAMP, LAST-MODIFIED, X-MOZ-*; and the attendees' parameters.
// None counts: nothing is planned, nothing sent.
func TestInvitationNoiseIsNoop(t *testing.T) {
	g := group(t, upgradedInvitation())
	body := with(t, invitationBody(), map[string]string{
		stamp: "DTSTAMP:20261112T083000Z", "X-MOZ-GENERATION:3": "X-MOZ-GENERATION:4",
		"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:" + meEmail: "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + meEmail,
	}, "LAST-MODIFIED:20261112T083000Z", "X-MOZ-LASTACK:20261112T083000Z", "X-MOZ-RECEIVED-SEQUENCE:2")
	for name, b := range map[string][]string{"as served": invitationBody(), "with Thunderbird's lines changed": body} {
		t.Run(name, func(t *testing.T) {
			wantPersonal(t, plan(t, g, cal(b)))
		})
	}
	t.Run("with an alarm change too: the alarm alone", func(t *testing.T) {
		wantPersonal(t, plan(t, g, cal(alarmTo(t, body, "-PT30M"))), [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	})
}

// Anything but the alarms and the noise is refused, alarms changed or not.
func TestInvitationSummaryChangeRefused(t *testing.T) {
	g := group(t, upgradedInvitation())
	body := invitationBody()
	for _, c := range []struct {
		name string
		body string
	}{
		{"the title", cal(with(t, body, map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))},
		{"the title and an alarm", cal(alarmTo(t, with(t, body, map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}), "-PT30M"))},
		{"the time", cal(with(t, body, map[string]string{"DTSTART;TZID=Europe/Paris:20261115T100000": "DTSTART;TZID=Europe/Paris:20261115T090000"}))},
		{"a description removed", cal(with(t, body, map[string]string{"DESCRIPTION:Daily sync": ""}))},
		{"SEQUENCE", cal(with(t, body, map[string]string{"SEQUENCE:2": "SEQUENCE:3"}))},
		{"the organizer", cal(with(t, body, map[string]string{"ORGANIZER;CN=Boss:mailto:" + organizerEmail: "ORGANIZER;CN=Me:mailto:" + meEmail}))},
		{"an attendee added", cal(append(body, "ATTENDEE:mailto:ann@x.test"))},
		{"a location added", cal(append(body, "LOCATION:Room 4"))},
		{"an occurrence added", cal(body, append(exceptionBody(22, "SEQUENCE:2"), "ORGANIZER:mailto:"+organizerEmail))},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := Plan(g, parse(t, c.body), planDefaults(t))
			refusedWith(t, err, RefuseInvitation)
			var r *WriteRefusal
			if errors.As(err, &r) && r.Reason != "only the alarms of an invitation can change" {
				t.Errorf("reason %q", r.Reason)
			}
			if len(p.Ops) != 0 || len(p.Personal) != 0 {
				t.Errorf("a refused plan writes %s, %v", describe(p), p.Personal)
			}
		})
	}
}

// The account's own answer is not written while the answers switch is off
// (design §6.2; Defaults.Answers false): a PARTSTAT edit is ignored,
// nothing is planned.
func TestInvitationOwnPartstatIgnored(t *testing.T) {
	g := group(t, upgradedInvitation())
	accepted := with(t, invitationBody(), map[string]string{
		"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:" + meEmail: "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:" + meEmail,
	})
	wantPersonal(t, plan(t, g, cal(accepted)))
	wantPersonal(t, plan(t, g, cal(alarmTo(t, accepted, "-PT30M"))), [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
}

// An ORGANIZER that is one of the account's addresses, the primary one or
// another (an alias), however spelt, is the account's own event: written
// as one, not an invitation.
func TestOwnAliasOrganizerNotInvitation(t *testing.T) {
	for name, organizer := range map[string]string{
		"an alias":                 "ORGANIZER;CN=Me:mailto:" + aliasEmail,
		"an alias spelt otherwise": "ORGANIZER:MAILTO:ME.ALIAS@PCB.TEST",
	} {
		t.Run(name, func(t *testing.T) {
			parts := attendeeParts()
			parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "ORGANIZER;CN=Me:mailto:"+meEmail, organizer, 1)
			g := group(t, seed{id: "row-m", parts: parts, attendees: annStatus})
			body := with(t, attendeeBody(), map[string]string{"ORGANIZER;CN=Me:mailto:" + meEmail: organizer, "SUMMARY:Standup": "SUMMARY:Planning"})
			p := plan(t, g, cal(body))
			onlyUpdate(t, p, "row-m")
			if len(p.Personal) != 0 {
				t.Errorf("personal writes %v, want none", p.Personal)
			}
			deletesEveryRow(t, g)
		})
	}
}

// No ORGANIZER (an event without attendees, the most common one) is not an
// invitation: written as the account's own, with its trust checks.
func TestNoOrganizerNotInvitation(t *testing.T) {
	g := group(t, seed{id: "row-m", parts: masterParts()})
	onlyUpdate(t, plan(t, g, titleEdit(t)), "row-m")
	// Parts someone else authored, an alarm-only change: still the trust
	// check's refusal, never a personal write.
	_, err := Plan(group(t, seed{id: "row-m", parts: masterParts(), foreign: allKinds}), parse(t, cal(alarmTo(t, masterBody(), "-PT30M"))), planDefaults(t))
	refusedWith(t, err, RefuseNotOurs)
}

// An ORGANIZER that is not the account's without any ATTENDEE (an .ics
// imported from a ticketing site) is no invitation (design §6.1): the
// account's own event, edited through the sync call and deletable.
func TestOrganizerWithoutAttendeesNotInvitation(t *testing.T) {
	org := "ORGANIZER;CN=Tickets:mailto:noreply@example.org"
	parts := masterParts()
	parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "SEQUENCE:2", "SEQUENCE:2\r\n"+org, 1)
	g := group(t, seed{id: "row-m", parts: parts})
	p := plan(t, g, cal(with(t, append(masterBody(), org), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"})))
	onlyUpdate(t, p, "row-m")
	if len(p.Personal) != 0 {
		t.Errorf("personal writes %v, want none", p.Personal)
	}
	deletesEveryRow(t, g)
	// The body alone: a foreign ORGANIZER without ATTENDEE claims no
	// invitation, so a body outside the write subset is refused at once.
	lenient := func(lines []string) ical.Incoming {
		in, err := ical.ParseLenient([]byte(cal(append(lines, "RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=2MO"))))
		if err != nil || in.Unwritable == nil {
			t.Fatalf("ParseLenient: %v (unwritable %v)", err, in.Unwritable)
		}
		return in
	}
	if claimsInvitation(lenient(append(masterBody(), org)), ownTest) {
		t.Error("a foreign ORGANIZER without ATTENDEE claims an invitation")
	}
	if !claimsInvitation(lenient(invitationBody()), ownTest) {
		t.Error("an invitation's body does not claim one")
	}
}

// Deleting an invitation stays refused whatever its key packets: an
// upgraded one (no AddressKeyPacket) as an auto-added one; an exception row
// alone is enough.
func TestInvitationDeleteRefused(t *testing.T) {
	for name, g := range map[string]Group{
		"upgraded": group(t, upgradedInvitation()),
		"parts signed by the account, organised elsewhere": group(t, seed{id: "row-m", parts: invitationParts(), attendees: meStatus}),
		"an exception organised elsewhere": group(t, seed{id: "row-m", parts: seriesParts("SEQUENCE:1")},
			seed{id: "row-x22", rid: rid(22), parts: map[ical.PartKind]string{
				ical.SharedSigned:    frag("UID:"+planUID, stamp, "SEQUENCE:1", "RECURRENCE-ID;TZID=Europe/Paris:20261122T100000", "DTSTART;TZID=Europe/Paris:20261122T100000", "DTEND;TZID=Europe/Paris:20261122T110000", "ORGANIZER:mailto:"+organizerEmail),
				ical.SharedEncrypted: frag("UID:"+planUID, stamp, "SUMMARY:Standup"),
				ical.CalendarSigned:  frag("UID:"+planUID, stamp, "STATUS:CONFIRMED"),
				ical.Attendees:       frag("UID:"+planUID, stamp, "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokme:mailto:"+meEmail),
			}, attendees: meStatus}),
	} {
		t.Run(name, func(t *testing.T) {
			for _, r := range g.Rows {
				if r.Placeholder {
					t.Fatal("precondition: a row does not open")
				}
			}
			p, err := PlanDelete(g, ownTest)
			refusedWith(t, err, RefuseInvitation)
			if len(p.Ops) != 0 {
				t.Errorf("a refused delete has ops %s", describe(p))
			}
		})
	}
}

// An invitation holds the organizer's own iCalendar (Google's, Outlook's),
// shapes pcb never writes: compared by meaning, a verbatim echo plus an
// alarm change is the alarm alone; its recurrence, compared and never
// written, need not be in Proton's write subset (ParseLenient).
func TestInvitationComparedByMeaning(t *testing.T) {
	org := "ORGANIZER;CN=Boss:mailto:" + organizerEmail
	start := "DTSTART;TZID=Europe/Paris:20261115T100000" // the third Sunday of November 2026
	end := "DTEND;TZID=Europe/Paris:20261115T110000"
	invitation := func(signed []string, calSigned ...string) seed {
		p := invitationParts()
		p[ical.SharedSigned] = frag(append([]string{"UID:" + planUID, stamp, "SEQUENCE:2", start, org}, signed...)...)
		if len(calSigned) > 0 {
			p[ical.CalendarSigned] = frag(append([]string{"UID:" + planUID, stamp}, calSigned...)...)
		}
		s := upgradedInvitation()
		s.parts = p
		return s
	}
	// body is what the render serves for the seed, as Thunderbird echoes
	// it (stored lines verbatim), with lines swapped.
	body := func(t *testing.T, signed []string, calSigned []string, swaps map[string]string) string {
		lines := append([]string{"UID:" + planUID, stamp, "SEQUENCE:2", start, org,
			"SUMMARY:Standup", "DESCRIPTION:Daily sync", "X-MOZ-GENERATION:3",
			"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:" + meEmail}, signed...)
		if calSigned == nil {
			calSigned = []string{"STATUS:CONFIRMED", "TRANSP:OPAQUE"}
		}
		lines = append(append(lines, calSigned...), alarm15...)
		return cal(alarmTo(t, with(t, lines, swaps), "-PT30M"))
	}
	personal := [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`}
	for _, c := range []struct {
		name              string
		signed, calSigned []string
		swaps             map[string]string
	}{
		{name: "a DURATION", signed: []string{"DURATION:PT1H"}},
		{name: "STATUS:TENTATIVE", signed: []string{end}, calSigned: []string{"STATUS:TENTATIVE", "TRANSP:OPAQUE"}},
		{name: "an ordinal MONTHLY BYDAY", signed: []string{end, "RRULE:FREQ=MONTHLY;BYDAY=3SU"}},
		{name: "a weekly rule with UNTIL, its parts reordered and INTERVAL=1 dropped",
			signed: []string{end, "RRULE:FREQ=WEEKLY;INTERVAL=1;UNTIL=20261231T000000Z;BYDAY=SU"},
			swaps:  map[string]string{"RRULE:FREQ=WEEKLY;INTERVAL=1;UNTIL=20261231T000000Z;BYDAY=SU": "RRULE:BYDAY=SU;UNTIL=20261231T000000Z;FREQ=WEEKLY"}},
		{name: "a YEARLY BYDAY rule (outside the write subset)", signed: []string{end, "RRULE:FREQ=YEARLY;BYMONTH=11;BYDAY=3SU"}},
		{name: "COUNT above 49", signed: []string{end, "RRULE:FREQ=WEEKLY;COUNT=60"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := group(t, invitation(c.signed, c.calSigned...))
			in, err := ical.ParseLenient([]byte(body(t, c.signed, c.calSigned, c.swaps)))
			if err != nil {
				t.Fatalf("ParseLenient: %v", err)
			}
			p, err := Plan(g, in, planDefaults(t))
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			wantPersonal(t, p, personal)
		})
	}
	t.Run("a recurrence changed is still refused", func(t *testing.T) {
		signed := []string{end, "RRULE:FREQ=WEEKLY;COUNT=60"}
		in, err := ical.ParseLenient([]byte(body(t, signed, nil, map[string]string{"RRULE:FREQ=WEEKLY;COUNT=60": "RRULE:FREQ=WEEKLY;COUNT=61"})))
		if err != nil {
			t.Fatal(err)
		}
		_, err = Plan(group(t, invitation(signed)), in, planDefaults(t))
		refusedWith(t, err, RefuseInvitation)
	})
	t.Run("a duration changed is still refused", func(t *testing.T) {
		signed := []string{"DURATION:PT1H"}
		in, err := ical.ParseLenient([]byte(body(t, signed, nil, map[string]string{"DURATION:PT1H": "DURATION:PT2H"})))
		if err != nil {
			t.Fatal(err)
		}
		_, err = Plan(group(t, invitation(signed)), in, planDefaults(t))
		refusedWith(t, err, RefuseInvitation)
	})
	t.Run("the write subset still binds the account's own events", func(t *testing.T) {
		parts := masterParts()
		parts[ical.SharedSigned] = frag("UID:"+planUID, stamp, "SEQUENCE:2", start, end, "RRULE:FREQ=WEEKLY;COUNT=60")
		in, err := ical.ParseLenient([]byte(cal(append(masterBody(), "RRULE:FREQ=WEEKLY;COUNT=60"))))
		if err != nil {
			t.Fatal(err)
		}
		_, err = Plan(group(t, seed{id: "row-m", parts: parts}), in, planDefaults(t))
		refusedWith(t, err, "pcb:"+string(ical.UnsupportedRecurrence))
		in, err = ical.ParseLenient([]byte(cal(append(with(t, masterBody(), map[string]string{"UID:" + planUID: "UID:new@pcb.test"}), "RRULE:FREQ=WEEKLY;COUNT=60"))))
		if err != nil {
			t.Fatal(err)
		}
		_, err = Plan(Group{UID: "new@pcb.test"}, in, planDefaults(t))
		refusedWith(t, err, "pcb:"+string(ical.UnsupportedRecurrence))
	})
}

// Answers (phase 2, design §6.3): with the answers switch on and the PUT on
// a per-account URL (Defaults.Answers), the account's own PARTSTAT on an
// invitation becomes an answer (WritePlan.Answer); the rest stays as in
// phase 1.

// meLine is the account's ATTENDEE line as Thunderbird sends it back.
func meLine(partstat string) string {
	return "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=" + partstat + ":mailto:" + meEmail
}

// externalParts is an external organizer's invitation (E20 15.1): two
// attendees, the organizer itself first, then the account.
func externalParts() map[ical.PartKind]string {
	p := invitationParts()
	p[ical.Attendees] = frag("UID:"+planUID, stamp,
		"ATTENDEE;CN=Boss;X-PM-TOKEN=tokboss:mailto:"+organizerEmail,
		"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokme:mailto:"+meEmail)
	return p
}

// externalStatus are the row's attendee statuses: the organizer accepted
// (3), the account not answered yet (0).
const externalStatus = `[{"ID":"att-boss","Token":"tokboss","Status":3,"Comment":null},` +
	`{"ID":"att-me","Token":"tokme","Status":0,"Comment":null}]`

// externalInvitation is the external organizer's row: its shared key
// wrapped to the calendar key (SharedKeyPacket, no AddressKeyPacket),
// every part the organizer's.
func externalInvitation() seed {
	return seed{id: "row-m", parts: externalParts(), attendees: externalStatus, foreign: allKinds}
}

// externalBody is what Thunderbird sends back for externalInvitation with
// the account's PARTSTAT set to partstat.
func externalBody(partstat string) []string {
	return append(masterBody(), "ORGANIZER;CN=Boss:mailto:"+organizerEmail,
		"ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED:mailto:"+organizerEmail, meLine(partstat))
}

func answersDefaults(t *testing.T) Defaults {
	d := planDefaults(t)
	d.Answers = true
	return d
}

func planAnswer(t *testing.T, g Group, body string) WritePlan {
	t.Helper()
	in, err := ical.ParseLenient([]byte(body))
	if err != nil {
		t.Fatalf("ParseLenient: %v", err)
	}
	p, err := Plan(g, in, answersDefaults(t))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return p
}

// refusedFor asserts err is the *WriteRefusal code with reason.
func refusedFor(t *testing.T, err error, code, reason string) {
	t.Helper()
	refusedWith(t, err, code)
	var r *WriteRefusal
	if errors.As(err, &r) && r.Reason != reason {
		t.Errorf("reason %q, want %q", r.Reason, reason)
	}
}

// wantAnswer asserts p sends nothing through the sync call and plans an
// answer.
func wantAnswer(t *testing.T, p WritePlan) AnswerWrite {
	t.Helper()
	if len(p.Ops) != 0 || p.Created {
		t.Errorf("ops = %s (created %v), want none", describe(p), p.Created)
	}
	if p.Answer == nil {
		t.Fatal("no answer planned")
	}
	return *p.Answer
}

// parisAt is a whole hour of Europe/Paris' wall clock, as an instant.
func parisAt(y int, m time.Month, d, h int) time.Time {
	return time.Date(y, m, d, h, 0, 0, 0, paris)
}

func TestAnswerPlansAnswer(t *testing.T) {
	g := group(t, externalInvitation())
	if g.Rows[0].Placeholder || strings.Contains(string(g.Rows[0].Raw), "AddressKeyPacket") {
		t.Fatal("precondition: the external row opens and has no AddressKeyPacket")
	}
	for partstat, want := range map[string]mail.Answer{
		"ACCEPTED": mail.AnswerAccepted, "TENTATIVE": mail.AnswerTentative, "DECLINED": mail.AnswerDeclined, "accepted": mail.AnswerAccepted,
	} {
		t.Run(partstat, func(t *testing.T) {
			p := planAnswer(t, g, cal(externalBody(partstat)))
			if len(p.Personal) != 0 {
				t.Errorf("personal writes %v, want none: the alarms did not change", p.Personal)
			}
			a := wantAnswer(t, p)
			if a.Answer != want {
				t.Errorf("Answer = %q, want %q", a.Answer, want)
			}
			if a.MasterID != "row-m" || a.AttendeeID != "att-me" {
				t.Errorf("MasterID, AttendeeID = %q, %q; want row-m, att-me", a.MasterID, a.AttendeeID)
			}
			if a.From != meEmail || a.Organizer != organizerEmail {
				t.Errorf("From, Organizer = %q, %q; want %q, %q", a.From, a.Organizer, meEmail, organizerEmail)
			}
			if a.Previous != events.StatusNeedsAction || a.NoReply || a.Upgrade || len(a.Exceptions) != 0 {
				t.Errorf("Previous %d, NoReply %v, Upgrade %v, Exceptions %v; want 0, false, false, none", a.Previous, a.NoReply, a.Upgrade, a.Exceptions)
			}
			if a.Sequence != 2 || a.Title != "Standup" {
				t.Errorf("Sequence, Title = %d, %q; want 2, Standup", a.Sequence, a.Title)
			}
			if uid, _ := a.Event.Get("UID"); uid.Value != planUID {
				t.Errorf("Event's UID = %q", uid.Value)
			}
			if org, _ := a.Event.Get("ORGANIZER"); org.Value != "mailto:"+organizerEmail {
				t.Errorf("Event's ORGANIZER = %q, want the stored one", org.Value)
			}
			if !a.Ends.Equal(parisAt(2026, 11, 15, 11)) {
				t.Errorf("Ends = %v, want the event's end", a.Ends)
			}
		})
	}
	t.Run("answerWriteFor builds the same answer", func(t *testing.T) {
		planned := wantAnswer(t, planAnswer(t, g, cal(externalBody("DECLINED"))))
		built, err := answerWriteFor(g, mail.AnswerDeclined, ownTest)
		if err != nil {
			t.Fatalf("answerWriteFor: %v", err)
		}
		if !reflect.DeepEqual(built, planned) {
			t.Errorf("answerWriteFor =\n%+v\nthe plan's\n%+v", built, planned)
		}
		_, err = answerWriteFor(group(t, seed{id: "row-m", parts: masterParts()}), mail.AnswerDeclined, ownTest)
		refusedWith(t, err, RefuseUnsupportedChange)
	})
	t.Run("an alias invited", func(t *testing.T) {
		parts := externalParts()
		parts[ical.Attendees] = strings.Replace(parts[ical.Attendees], "mailto:"+meEmail, "mailto:"+aliasEmail, 1)
		body := with(t, externalBody("ACCEPTED"), map[string]string{meLine("ACCEPTED"): strings.Replace(meLine("ACCEPTED"), meEmail, aliasEmail, 1)})
		a := wantAnswer(t, planAnswer(t, group(t, seed{id: "row-m", parts: parts, attendees: externalStatus, foreign: allKinds}), cal(body)))
		if a.From != aliasEmail || a.AttendeeID != "att-me" {
			t.Errorf("From, AttendeeID = %q, %q; want the alias's", a.From, a.AttendeeID)
		}
	})
	t.Run("an endless series has no end", func(t *testing.T) {
		parts := externalParts()
		parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "SEQUENCE:2", "SEQUENCE:2\r\nRRULE:FREQ=WEEKLY", 1)
		g := group(t, seed{id: "row-m", parts: parts, attendees: externalStatus, foreign: allKinds})
		a := wantAnswer(t, planAnswer(t, g, cal(append(externalBody("ACCEPTED"), "RRULE:FREQ=WEEKLY"))))
		if !a.Ends.IsZero() {
			t.Errorf("Ends = %v, want zero", a.Ends)
		}
	})
}

// The upgrade step is for an auto-added row alone: a Proton organizer's
// (its key wrapped to the account's address key, AddressKeyPacket).
func TestAnswerUpgradeOnlyWithAddressKeyPacket(t *testing.T) {
	body := cal(with(t, invitationBody(), map[string]string{meLine("NEEDS-ACTION"): meLine("ACCEPTED")}))
	auto := upgradedInvitation()
	auto.invitation = true
	for name, c := range map[string]struct {
		s    seed
		want bool
	}{
		"a Proton organizer's auto-added row": {auto, true},
		"a row already upgraded":              {upgradedInvitation(), false},
	} {
		t.Run(name, func(t *testing.T) {
			a := wantAnswer(t, planAnswer(t, group(t, c.s), body))
			if a.Upgrade != c.want || a.AttendeeID != "att-me" {
				t.Errorf("Upgrade = %v (attendee %q), want %v", a.Upgrade, a.AttendeeID, c.want)
			}
		})
	}
}

// Review Focus 2: Thunderbird re-PUTs the answer the row already holds
// (an offline retry, the echo after success): nothing is planned.
func TestAnswerEqualToStoredIsNoop(t *testing.T) {
	for status, partstat := range map[int]string{3: "ACCEPTED", 1: "TENTATIVE", 2: "DECLINED", 0: "NEEDS-ACTION"} {
		t.Run(partstat, func(t *testing.T) {
			s := externalInvitation()
			s.attendees = strings.Replace(externalStatus, `"tokme","Status":0`, fmt.Sprintf(`"tokme","Status":%d`, status), 1)
			p := planAnswer(t, group(t, s), cal(with(t, externalBody(partstat), map[string]string{stamp: "DTSTAMP:20261112T083000Z"}, "X-MOZ-LASTACK:20261112T083000Z")))
			wantPersonal(t, p)
			if p.Answer != nil {
				t.Errorf("an answer equal to the row's is planned: %+v", *p.Answer)
			}
		})
	}
}

// Review Focus 5: an external organizer's row lists the organizer as an
// attendee too (E20 15.1, statuses [3, 0]): the account's attendee is the
// one whose token its own ATTENDEE line carries, wherever it stands.
func TestAnswerPicksOwnAttendeeNotOrganizer(t *testing.T) {
	for name, statuses := range map[string]string{
		"the organizer first": externalStatus,
		"the account first": `[{"ID":"att-me","Token":"tokme","Status":0,"Comment":null},` +
			`{"ID":"att-boss","Token":"tokboss","Status":3,"Comment":null}]`,
	} {
		t.Run(name, func(t *testing.T) {
			s := externalInvitation()
			s.attendees = statuses
			a := wantAnswer(t, planAnswer(t, group(t, s), cal(externalBody("DECLINED"))))
			if a.AttendeeID != "att-me" || a.Previous != events.StatusNeedsAction || a.Answer != mail.AnswerDeclined {
				t.Errorf("AttendeeID %q, Previous %d, Answer %q; want att-me, 0, declined", a.AttendeeID, a.Previous, a.Answer)
			}
		})
	}
	t.Run("the organizer's own PARTSTAT is no answer", func(t *testing.T) {
		body := with(t, externalBody("NEEDS-ACTION"), map[string]string{
			"ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED:mailto:" + organizerEmail: "ATTENDEE;CN=Boss;PARTSTAT=DECLINED:mailto:" + organizerEmail,
		})
		p := planAnswer(t, group(t, externalInvitation()), cal(body))
		wantPersonal(t, p)
		if p.Answer != nil {
			t.Errorf("the organizer's PARTSTAT planned an answer: %+v", *p.Answer)
		}
	})
}

// With the switch off (or the PUT on a compatibility URL), the account's
// PARTSTAT is ignored as in phase 1: nothing is planned, nothing refused.
func TestAnswerOffIgnored(t *testing.T) {
	g := group(t, externalInvitation())
	for _, partstat := range []string{"ACCEPTED", "DELEGATED"} {
		p := plan(t, g, cal(externalBody(partstat)))
		wantPersonal(t, p)
		if p.Answer != nil {
			t.Errorf("%s: an answer planned with the switch off", partstat)
		}
	}
	p := plan(t, g, cal(alarmTo(t, externalBody("ACCEPTED"), "-PT30M")))
	wantPersonal(t, p, [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	if p.Answer != nil {
		t.Error("an answer planned with the switch off")
	}
}

// Only ACCEPTED, TENTATIVE and DECLINED answer: any other value that
// differs from the row's is refused.
func TestAnswerNeedsActionRefused(t *testing.T) {
	const reason = "an invitation can only be accepted, declined or answered maybe"
	accepted := externalInvitation()
	accepted.attendees = strings.Replace(externalStatus, `"tokme","Status":0`, `"tokme","Status":3`, 1)
	for name, c := range map[string]struct {
		s    seed
		body []string
	}{
		"NEEDS-ACTION over an acceptance": {accepted, externalBody("NEEDS-ACTION")},
		"DELEGATED":                       {externalInvitation(), externalBody("DELEGATED")},
		"no PARTSTAT over an acceptance": {accepted, with(t, externalBody("NEEDS-ACTION"), map[string]string{
			meLine("NEEDS-ACTION"): "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT:mailto:" + meEmail,
		})},
	} {
		t.Run(name, func(t *testing.T) {
			in, err := ical.ParseLenient([]byte(cal(c.body)))
			if err != nil {
				t.Fatal(err)
			}
			p, err := Plan(group(t, c.s), in, answersDefaults(t))
			refusedFor(t, err, RefuseInvitation, reason)
			if p.Answer != nil || len(p.Personal) != 0 {
				t.Errorf("a refused plan writes %v, %v", p.Answer, p.Personal)
			}
		})
	}
}

// organised makes a series' parts an invitation from organizerEmail to the
// account (token tokme).
func organised(parts map[ical.PartKind]string) map[ical.PartKind]string {
	parts[ical.SharedSigned] = strings.Replace(parts[ical.SharedSigned], "SEQUENCE:1", "SEQUENCE:1\r\nORGANIZER:mailto:"+organizerEmail, 1)
	parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokme:mailto:"+meEmail)
	return parts
}

// meOn is a row's attendee statuses: the account's attendee id, status.
func meOn(id string, status int) string {
	return fmt.Sprintf(`[{"ID":%q,"Token":"tokme","Status":%d,"Comment":null}]`, id, status)
}

// seriesInvitation is a weekly invitation (COUNT=10 from 15 November) and
// exception rows on the given days (moved to 12:00), each with the
// account's status.
func seriesInvitation(master int, exceptions map[int]int) []seed {
	out := []seed{{id: "row-m", parts: organised(seriesParts("SEQUENCE:1")), attendees: meOn("att-me", master), foreign: allKinds}}
	days := make([]int, 0, len(exceptions))
	for d := range exceptions {
		days = append(days, d)
	}
	slices.Sort(days)
	for _, d := range days {
		out = append(out, seed{id: fmt.Sprintf("row-x%d", d), rid: rid(d), parts: organised(exceptionParts(d, "SEQUENCE:1")),
			attendees: meOn(fmt.Sprintf("att-me-%d", d), exceptions[d]), foreign: allKinds})
	}
	return out
}

// seriesAnswerBody is Thunderbird's body for seriesInvitation: the master
// with PARTSTAT master, then each exception (day, PARTSTAT).
func seriesAnswerBody(master string, exceptions ...any) string {
	org := "ORGANIZER:mailto:" + organizerEmail
	vevents := [][]string{append(seriesBody("SEQUENCE:1"), org, meLine(master))}
	for i := 0; i < len(exceptions); i += 2 {
		vevents = append(vevents, append(exceptionBody(exceptions[i].(int), "SEQUENCE:1"), org, meLine(exceptions[i+1].(string))))
	}
	return cal(vevents...)
}

// occurrenceBody is a new exception of the weekly series on 22 November
// at its own time, a copy of the master but for PARTSTAT, as Thunderbird
// sends one occurrence's answer.
func occurrenceBody(partstat string) []string {
	const day = "20261122"
	return append([]string{
		"UID:" + planUID, stamp, "RECURRENCE-ID;TZID=Europe/Paris:" + day + "T100000",
		"DTSTART;TZID=Europe/Paris:" + day + "T100000", "DTEND;TZID=Europe/Paris:" + day + "T110000", "SEQUENCE:1",
		"SUMMARY:Standup", "DESCRIPTION:Daily sync", "X-MOZ-GENERATION:3", "STATUS:CONFIRMED", "TRANSP:OPAQUE",
		"ORGANIZER:mailto:" + organizerEmail, meLine(partstat),
	}, alarm15...)
}

// Answering one occurrence is refused in phase 2 (design §6.3): an
// exception row's PARTSTAT changed to something but the series' new
// answer, or a new exception that is its occurrence but for PARTSTAT.
func TestAnswerOccurrenceRefused(t *testing.T) {
	const reason = "answering one occurrence is not supported yet: answer the whole series"
	org := "ORGANIZER:mailto:" + organizerEmail
	for name, c := range map[string]struct {
		g    Group
		body string
	}{
		"an existing exception": {group(t, seriesInvitation(0, map[int]int{22: 0})...), seriesAnswerBody("NEEDS-ACTION", 22, "ACCEPTED")},
		"an existing exception answered otherwise than the series": {group(t, seriesInvitation(0, map[int]int{22: 0})...),
			seriesAnswerBody("ACCEPTED", 22, "DECLINED")},
		// The series' answer is an old one: an exception given the same is
		// still one occurrence answered, never dropped in silence (a series
		// answer resets its exceptions to 0).
		"an existing exception given the series' old answer": {group(t, seriesInvitation(3, map[int]int{22: 0})...),
			seriesAnswerBody("ACCEPTED", 22, "ACCEPTED")},
		"a new exception": {group(t, seriesInvitation(0, nil)...),
			cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")), occurrenceBody("ACCEPTED"))},
		"a new exception while the series is answered": {group(t, seriesInvitation(0, nil)...),
			cal(append(seriesBody("SEQUENCE:1"), org, meLine("ACCEPTED")), occurrenceBody("DECLINED"))},
	} {
		t.Run(name, func(t *testing.T) {
			in, err := ical.ParseLenient([]byte(c.body))
			if err != nil {
				t.Fatal(err)
			}
			p, err := Plan(c.g, in, answersDefaults(t))
			refusedFor(t, err, RefuseInvitationOccurrence, reason)
			if p.Answer != nil {
				t.Error("a refused plan carries an answer")
			}
		})
	}
	// Anything else in a new exception is an occurrence added, as in phase
	// 1; so is a new exception with the switch off.
	for name, c := range map[string]struct {
		body string
		d    Defaults
	}{
		"a new exception moved": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"DTSTART;TZID=Europe/Paris:20261122T100000": "DTSTART;TZID=Europe/Paris:20261122T120000",
				"DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261122T130000"})), answersDefaults(t)},
		"a new exception moved onto another occurrence": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"DTSTART;TZID=Europe/Paris:20261122T100000": "DTSTART;TZID=Europe/Paris:20261129T100000",
				"DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261129T110000"})), answersDefaults(t)},
		"a new exception retitled": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"SUMMARY:Standup": "SUMMARY:Mine"})), answersDefaults(t)},
		"a new exception longer": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261122T113000"})), answersDefaults(t)},
		"a new exception off the rule": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")),
			with(t, occurrenceBody("ACCEPTED"), map[string]string{"RECURRENCE-ID;TZID=Europe/Paris:20261122T100000": "RECURRENCE-ID;TZID=Europe/Paris:20261123T100000",
				"DTSTART;TZID=Europe/Paris:20261122T100000": "DTSTART;TZID=Europe/Paris:20261123T100000", "DTEND;TZID=Europe/Paris:20261122T110000": "DTEND;TZID=Europe/Paris:20261123T110000"})), answersDefaults(t)},
		"a new exception, the switch off": {cal(append(seriesBody("SEQUENCE:1"), org, meLine("NEEDS-ACTION")), occurrenceBody("ACCEPTED")), planDefaults(t)},
	} {
		t.Run(name, func(t *testing.T) {
			in, err := ical.ParseLenient([]byte(c.body))
			if err != nil {
				t.Fatal(err)
			}
			_, err = Plan(group(t, seriesInvitation(0, nil)...), in, c.d)
			refusedFor(t, err, RefuseInvitation, reasonInvitation)
		})
	}
}

// A series answer lists every exception row carrying the account's
// attendee, to reset (design §6.3 step 4); an exception sent with its own
// status or with the series' new answer passes.
func TestAnswerSeriesResetsExceptions(t *testing.T) {
	g := group(t, seriesInvitation(0, map[int]int{22: 0, 29: 3})...)
	a := wantAnswer(t, planAnswer(t, g, seriesAnswerBody("ACCEPTED", 22, "ACCEPTED", 29, "ACCEPTED")))
	want := []AttendeeRef{{EventID: "row-x22", AttendeeID: "att-me-22"}, {EventID: "row-x29", AttendeeID: "att-me-29"}}
	if !slices.Equal(a.Exceptions, want) {
		t.Errorf("Exceptions = %v, want %v", a.Exceptions, want)
	}
	if a.MasterID != "row-m" || a.AttendeeID != "att-me" || a.Sequence != 1 {
		t.Errorf("MasterID %q, AttendeeID %q, Sequence %d", a.MasterID, a.AttendeeID, a.Sequence)
	}
	// COUNT=10 weekly from 15 November: the last occurrence is 17 January.
	if !a.Ends.Equal(parisAt(2027, 1, 17, 11)) {
		t.Errorf("Ends = %v, want the last occurrence's end", a.Ends)
	}
	t.Run("exceptions sent with their own status", func(t *testing.T) {
		a := wantAnswer(t, planAnswer(t, g, seriesAnswerBody("DECLINED", 22, "NEEDS-ACTION", 29, "ACCEPTED")))
		if !slices.Equal(a.Exceptions, want) || a.Answer != mail.AnswerDeclined {
			t.Errorf("Exceptions = %v, Answer %q", a.Exceptions, a.Answer)
		}
	})
	t.Run("the series unchanged, an exception sent with the row's status", func(t *testing.T) {
		p := planAnswer(t, g, seriesAnswerBody("NEEDS-ACTION", 22, "NEEDS-ACTION", 29, "ACCEPTED"))
		wantPersonal(t, p)
		if p.Answer != nil {
			t.Error("an answer planned")
		}
	})
}

// Any other change stays refused, with an answer or not.
func TestAnswerWithSummaryChangeRefused(t *testing.T) {
	in, err := ical.ParseLenient([]byte(cal(with(t, externalBody("ACCEPTED"), map[string]string{"SUMMARY:Standup": "SUMMARY:Planning"}))))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Plan(group(t, externalInvitation()), in, answersDefaults(t))
	refusedFor(t, err, RefuseInvitation, reasonInvitation)
	if p.Answer != nil {
		t.Error("a refused plan carries an answer")
	}
}

// The account's ATTENDEE carries SCHEDULE-AGENT=CLIENT (design §6.3): the
// answer is recorded only.
func TestAnswerNoReplyScheduleAgentClient(t *testing.T) {
	g := group(t, externalInvitation())
	noReply := "ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED;SCHEDULE-AGENT=CLIENT:mailto:" + meEmail
	a := wantAnswer(t, planAnswer(t, g, cal(with(t, externalBody("ACCEPTED"), map[string]string{meLine("ACCEPTED"): noReply}))))
	if !a.NoReply || a.Answer != mail.AnswerAccepted {
		t.Errorf("NoReply %v, Answer %q; want true, accepted", a.NoReply, a.Answer)
	}
	t.Run("on the organizer's line only", func(t *testing.T) {
		body := with(t, externalBody("ACCEPTED"), map[string]string{
			"ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED:mailto:" + organizerEmail: "ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED;SCHEDULE-AGENT=CLIENT:mailto:" + organizerEmail,
		})
		if a := wantAnswer(t, planAnswer(t, g, cal(body))); a.NoReply {
			t.Error("NoReply from the organizer's line")
		}
	})
	t.Run("SCHEDULE-AGENT=SERVER", func(t *testing.T) {
		line := strings.Replace(noReply, "CLIENT", "SERVER", 1)
		if a := wantAnswer(t, planAnswer(t, g, cal(with(t, externalBody("ACCEPTED"), map[string]string{meLine("ACCEPTED"): line})))); a.NoReply {
			t.Error("NoReply from SCHEDULE-AGENT=SERVER")
		}
	})
}

// With an answer, the client's alarms are written as sent (design §6.3).
func TestAnswerKeepsClientAlarms(t *testing.T) {
	p := planAnswer(t, group(t, externalInvitation()), cal(alarmTo(t, externalBody("TENTATIVE"), "-PT30M")))
	wantPersonal(t, p, [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	if a := wantAnswer(t, p); a.Answer != mail.AnswerTentative {
		t.Errorf("Answer = %q", a.Answer)
	}
}

// pcb answers for the account's attendee only: without an ATTENDEE line of
// its addresses carrying a token of the row, it refuses.
func TestAnswerAccountNotFoundRefused(t *testing.T) {
	const reason = "pcb cannot find the account among this invitation's attendees"
	t.Run("no ATTENDEE line of the account's addresses", func(t *testing.T) {
		parts := externalParts()
		parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Boss;X-PM-TOKEN=tokboss:mailto:"+organizerEmail,
			"ATTENDEE;CN=List;X-PM-TOKEN=tokme:mailto:team@external.test")
		g := group(t, seed{id: "row-m", parts: parts, attendees: externalStatus, foreign: allKinds})
		_, err := answerWriteFor(g, mail.AnswerAccepted, ownTest)
		refusedFor(t, err, RefuseInvitation, reason)
		// Its alarms still change: no answer is asked for.
		body := append(masterBody(), "ORGANIZER;CN=Boss:mailto:"+organizerEmail, "ATTENDEE;CN=Boss;PARTSTAT=ACCEPTED:mailto:"+organizerEmail,
			"ATTENDEE;CN=List;PARTSTAT=NEEDS-ACTION:mailto:team@external.test")
		wantPersonal(t, planAnswer(t, g, cal(alarmTo(t, body, "-PT30M"))), [2]string{"row-m", `[{"Type":1,"Trigger":"-PT30M"}]`})
	})
	for name, c := range map[string]struct{ attendees, statuses string }{
		"the account's line without X-PM-TOKEN": {"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT:mailto:" + meEmail, externalStatus},
		"a token the row does not hold":         {"ATTENDEE;CN=Me;ROLE=REQ-PARTICIPANT;X-PM-TOKEN=tokgone:mailto:" + meEmail, externalStatus},
	} {
		t.Run(name, func(t *testing.T) {
			parts := externalParts()
			parts[ical.Attendees] = frag("UID:"+planUID, stamp, "ATTENDEE;CN=Boss;X-PM-TOKEN=tokboss:mailto:"+organizerEmail, c.attendees)
			g := group(t, seed{id: "row-m", parts: parts, attendees: c.statuses, foreign: allKinds})
			in, err := ical.ParseLenient([]byte(cal(externalBody("ACCEPTED"))))
			if err != nil {
				t.Fatal(err)
			}
			p, err := Plan(g, in, answersDefaults(t))
			refusedFor(t, err, RefuseInvitation, reason)
			if p.Answer != nil {
				t.Error("a refused plan carries an answer")
			}
			_, err = answerWriteFor(g, mail.AnswerAccepted, ownTest)
			refusedFor(t, err, RefuseInvitation, reason)
		})
	}
}

// S4: answers are planned only for a PUT on a per-account URL, the switch
// on.
func TestWriteDefaultsAnswersNeedAccountURL(t *testing.T) {
	a := &calendar.Access{}
	marked := WithAccountURL(context.Background())
	for _, c := range []struct {
		name string
		ctx  context.Context
		on   bool
		want bool
	}{
		{"a compatibility URL, the switch on", context.Background(), true, false},
		{"a per-account URL, the switch on", marked, true, true},
		{"a per-account URL, the switch off", marked, false, false},
	} {
		if got := writeDefaults(c.ctx, a, testNow, ownTest, c.on).Answers; got != c.want {
			t.Errorf("%s: Answers = %v, want %v", c.name, got, c.want)
		}
	}
	if viaAccountURL(context.Background()) || !viaAccountURL(marked) {
		t.Error("viaAccountURL does not read the mark")
	}
}

// Deleting an invitation stays refused (design §6.3), whatever its shape:
// the switch does not reach PlanDelete.
func TestInvitationDeleteStillRefused(t *testing.T) {
	auto := upgradedInvitation()
	auto.invitation = true
	answered := externalInvitation()
	answered.attendees = strings.Replace(externalStatus, `"tokme","Status":0`, `"tokme","Status":3`, 1)
	for name, g := range map[string]Group{
		"an external organizer's":  group(t, externalInvitation()),
		"answered":                 group(t, answered),
		"a Proton organizer's":     group(t, auto),
		"a series with exceptions": group(t, seriesInvitation(3, map[int]int{22: 0})...),
	} {
		t.Run(name, func(t *testing.T) {
			p, err := PlanDelete(g, ownTest)
			refusedWith(t, err, RefuseInvitation)
			if len(p.Ops) != 0 {
				t.Errorf("a refused delete has ops %s", describe(p))
			}
		})
	}
}
