package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// fieldsHold is the row-field half of a write's confirmation: the
// attendees' tokens and statuses, the notifications and the colour. Through the
// fake every edit re-seals its parts, so the parts alone already differ
// there; here each field is checked alone. The parts half (partsHold) is
// covered by the executor's tests.
func TestFieldsHoldComparesEachFieldSent(t *testing.T) {
	row := func(fields map[string]any) json.RawMessage {
		m := map[string]any{"Notifications": nil, "Color": nil}
		for k, v := range fields {
			m[k] = v
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	list := events.NotificationList{{Type: 1, Trigger: "-PT15M"}, {Type: 0, Trigger: "-PT1H"}}
	body := func(n events.Optional[events.NotificationList], c events.Optional[string]) events.Body {
		return events.Body{Notifications: n, Color: c}
	}
	sentAttendees := events.AttendeeList{{Token: "tok1", Status: 3}, {Token: "tok2", Status: 0}}
	withAttendees := func(b events.Body) events.Body {
		b.Attendees = sentAttendees
		return b
	}
	stored := func(list ...map[string]any) map[string]any {
		out := make([]any, len(list))
		for i, a := range list {
			out[i] = a
		}
		return map[string]any{"Attendees": out}
	}
	none, noColour := events.Null[events.NotificationList](), events.Null[string]()
	reversed := []map[string]any{{"Type": 0, "Trigger": "-PT1H"}, {"Type": 1, "Trigger": "-PT15M"}}
	for _, c := range []struct {
		name string
		row  json.RawMessage
		body events.Body
		want bool
	}{
		{"same", row(nil), body(none, noColour), true},
		{"notifications absent: not checked", row(map[string]any{"Notifications": reversed}), body(events.Optional[events.NotificationList]{}, events.Optional[string]{}), true},
		{"null sent, a list stored", row(map[string]any{"Notifications": reversed}), body(none, noColour), false},
		{"a list sent, null stored", row(nil), body(events.Value(list), noColour), false},
		{"a list sent, [] stored", row(map[string]any{"Notifications": []any{}}), body(events.Value(list), noColour), false},
		{"[] sent, null stored", row(nil), body(events.Value(events.NotificationList{}), noColour), false},
		{"null sent, [] stored", row(map[string]any{"Notifications": []any{}}), body(none, noColour), false},
		{"the list stored in another order", row(map[string]any{"Notifications": reversed}), body(events.Value(list), noColour), true},
		{"another list stored", row(map[string]any{"Notifications": reversed[:1]}), body(events.Value(list), noColour), false},
		{"colour sent and stored", row(map[string]any{"Color": "#3cbb3a"}), body(none, events.Value("#3CBB3A")), true},
		{"colour sent, another stored", row(map[string]any{"Color": "#8080FF"}), body(none, events.Value("#3CBB3A")), false},
		{"colour sent, none stored", row(nil), body(none, events.Value("#3CBB3A")), false},
		{"null colour: the row's kept", row(map[string]any{"Color": "#8080FF"}), body(none, noColour), true},
		{"not a row", json.RawMessage(`[1]`), body(none, noColour), false},
		{"attendees stored as sent, in another order", row(stored(map[string]any{"ID": "a2", "Token": "tok2", "Status": 0}, map[string]any{"ID": "a1", "Token": "tok1", "Status": 3})),
			withAttendees(body(none, noColour)), true},
		{"an attendee's status not stored", row(stored(map[string]any{"Token": "tok1", "Status": 0}, map[string]any{"Token": "tok2", "Status": 0})),
			withAttendees(body(none, noColour)), false},
		{"an attendee not stored", row(stored(map[string]any{"Token": "tok1", "Status": 3})), withAttendees(body(none, noColour)), false},
		{"another token stored", row(stored(map[string]any{"Token": "tok1", "Status": 3}, map[string]any{"Token": "tok9", "Status": 0})),
			withAttendees(body(none, noColour)), false},
		{"attendees stored, none sent", row(stored(map[string]any{"Token": "tok1", "Status": 3})), body(none, noColour), false},
	} {
		if got := fieldsHold(c.row, c.body); got != c.want {
			t.Errorf("%s: fieldsHold = %v, want %v", c.name, got, c.want)
		}
	}
}

// Issue #188: partsHold accepts a row whose parts a declared trusted member
// signed when their plaintext is what pcb sent — the read-back question of
// design §6, modeled both ways — and refuses without the trusted key, with a
// different plaintext, or with a bad signature.
func TestPartsHoldWithTrustedMembers(t *testing.T) {
	gen := func(name, email string) *crypto.Key {
		k, err := crypto.GenerateKey(name, email, "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	ringOf := func(k *crypto.Key) *crypto.KeyRing {
		kr, err := crypto.NewKeyRing(k)
		if err != nil {
			t.Fatal(err)
		}
		return kr
	}
	me, stranger, cal := gen("Me", "me@pcb.test"), gen("Stranger", "stranger@pcb.test"), gen("Cal", "cal@pcb.test")
	meKR, calKR, strangerKR := ringOf(me), ringOf(cal), ringOf(stranger)
	strangerPub, err := stranger.ToPublic()
	if err != nil {
		t.Fatal(err)
	}
	strangerPubKR := ringOf(strangerPub)
	sign := func(kr *crypto.KeyRing, text []byte) string {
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
	const uid = "u@pcb.test"
	frag := func(lines ...string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR")
	}
	shared := frag("UID:"+uid, "DTSTAMP:20261130T090000Z", "DTSTART:20261115T100000Z", "SEQUENCE:2")
	calendar := frag("UID:"+uid, "DTSTAMP:20261130T090000Z", "STATUS:CONFIRMED")
	we, err := cards.Seal(map[ical.PartKind][]byte{ical.SharedSigned: shared, ical.CalendarSigned: calendar},
		cards.SealKeys{Signer: meKR, CalendarPrimary: calKR})
	if err != nil {
		t.Fatal(err)
	}
	// The row as Proton serves it: the parts pcb sent, but authored and
	// signed by the stranger (Proton kept the original author), or by us.
	row := func(author string, signKR *crypto.KeyRing, sharedText, calendarText []byte, calendarSig string) events.Row {
		m := map[string]any{
			"ID": "row1", "UID": uid, "Author": author,
			"SharedEvents":    []any{map[string]any{"Type": 2, "Data": string(sharedText), "Signature": sign(signKR, sharedText), "Author": author}},
			"CalendarEvents":  []any{map[string]any{"Type": 2, "Data": string(calendarText), "Signature": calendarSig, "Author": author}},
			"AttendeesEvents": []any{}, "PersonalEvents": []any{},
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return events.Row{ID: "row1", UID: uid, Raw: raw}
	}
	body := events.Body{WireEvent: we}
	keys := func(trusted bool) GroupKeys {
		k := GroupKeys{Calendar: calKR, Own: func(email string) *crypto.KeyRing {
			if email == "me@pcb.test" {
				return meKR
			}
			return nil
		}}
		if trusted {
			k.Trusted = func(email string) *crypto.KeyRing {
				if email == "stranger@pcb.test" {
					return strangerPubKR
				}
				return nil
			}
		}
		return k
	}
	strangerRow := row("stranger@pcb.test", strangerKR, shared, calendar, sign(strangerKR, calendar))
	ourRow := row("me@pcb.test", meKR, shared, calendar, sign(meKR, calendar))
	// The read-back question of design §6, the failing shape: Proton kept
	// the original author but the parts carry OUR signature (we re-sealed
	// them), so they verify with neither key — the write answers unconfirmed,
	// never confirmed.
	keptAuthorRow := row("stranger@pcb.test", meKR, shared, calendar, sign(meKR, calendar))
	for _, c := range []struct {
		name string
		row  events.Row
		k    GroupKeys
		want bool
	}{
		{"the stranger's row, trusted: holds", strangerRow, keys(true), true},
		{"the stranger's row, no trusted key: refused", strangerRow, keys(false), false},
		{"our row, no trusted key needed: holds", ourRow, keys(false), true},
		{"the author kept but our signature: refused even trusted", keptAuthorRow, keys(true), false},
		{"the stranger's row, tampered plaintext re-signed: refused", row("stranger@pcb.test", strangerKR, frag("UID:"+uid, "DTSTAMP:20261130T090000Z", "DTSTART:20261115T100000Z", "SEQUENCE:2", "SUMMARY:Tampered"), calendar, sign(strangerKR, calendar)), keys(true), false},
		{"the stranger's row, garbage signature: refused", row("stranger@pcb.test", strangerKR, shared, calendar, "not armored"), keys(true), false},
	} {
		if got := partsHold(c.row, body, cache.Pin{}, c.k); got != c.want {
			t.Errorf("%s: partsHold = %v, want %v", c.name, got, c.want)
		}
	}
}

// partsHold needs the exact text signed: a row that verifies only the way
// Proton's Android app signs (LegacyVerified: in text mode, without the space
// at a line end) does not confirm a write, even when it holds the very text
// sent. pcb signs the exact bytes, so such a signature is not its own.
func TestPartsHoldRefusesAnAndroidSignature(t *testing.T) {
	const me, uid = "me@pcb.test", "u@pcb.test"
	ring := func(name, email string) *crypto.KeyRing {
		k, err := crypto.GenerateKey(name, email, "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		kr, err := crypto.NewKeyRing(k)
		if err != nil {
			t.Fatal(err)
		}
		return kr
	}
	meKR, calKR := ring("Me", me), ring("Cal", "cal@pcb.test")
	frag := func(summary string) string {
		return "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20261130T090000Z\r\nSUMMARY:" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR"
	}
	text, trimmed := frag("School "), frag("School")
	we, err := cards.Seal(map[ical.PartKind][]byte{ical.SharedEncrypted: []byte(text)}, cards.SealKeys{Signer: meKR, CalendarPrimary: calKR})
	if err != nil {
		t.Fatal(err)
	}
	body := events.Body{WireEvent: we}
	k := GroupKeys{Calendar: calKR, Own: func(email string) *crypto.KeyRing {
		if email == me {
			return meKR
		}
		return nil
	}}
	// The row is what was sent, ciphertext included; only the signature differs.
	for _, c := range []struct {
		name             string
		signed           *crypto.PlainMessage
		verified, legacy bool
		want             bool
	}{
		{"binary, over the text sent", crypto.NewPlainMessage([]byte(text)), true, false, true},
		{"text mode, over the trimmed text", crypto.NewPlainMessageFromString(trimmed), false, true, false},
	} {
		sig, err := meKR.SignDetached(c.signed)
		if err != nil {
			t.Fatal(err)
		}
		armored, err := sig.GetArmored()
		if err != nil {
			t.Fatal(err)
		}
		content, err := json.Marshal(body.SharedEventContent)
		if err != nil {
			t.Fatal(err)
		}
		var parts []map[string]any
		if err := json.Unmarshal(content, &parts); err != nil || len(parts) != 1 {
			t.Fatalf("%d sealed parts, %v; want 1", len(parts), err)
		}
		parts[0]["Signature"], parts[0]["Author"] = armored, me
		raw, err := json.Marshal(map[string]any{"ID": "row1", "UID": uid, "Author": me, "SharedKeyPacket": we.SharedKeyPacket, "SharedEvents": parts})
		if err != nil {
			t.Fatal(err)
		}
		// The row opens as the case means it to, so the verdict below is
		// about the signature and nothing else.
		ev, err := cards.Open(raw, k.Calendar, k.Addresses, k.Own, k.Trusted)
		if err != nil || len(ev.Parts) != 1 {
			t.Fatalf("%s: %d parts, %v; want 1", c.name, len(ev.Parts), err)
		}
		if p := ev.Parts[0]; string(p.Text) != text || p.Verified != c.verified || p.LegacyVerified != c.legacy {
			t.Fatalf("%s: text %q, Verified %v, LegacyVerified %v; want %q, %v, %v", c.name, p.Text, p.Verified, p.LegacyVerified, text, c.verified, c.legacy)
		}
		if got := partsHold(events.Row{ID: "row1", UID: uid, Raw: raw}, body, cache.PinOf(raw), k); got != c.want {
			t.Errorf("%s: partsHold = %v, want %v", c.name, got, c.want)
		}
	}
}
