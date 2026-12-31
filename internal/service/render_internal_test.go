package service

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/keys"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/cache"
)

// Ruling M3-R16: each address key ID is tagged with whether its key is in
// the address's unlocked keyring, so a reactivated key changes the tags. The
// fixture has the shape go-proton-api produces: the address is JSON-decoded
// from armored keys, and the decode stores each key in binary.
func TestAddressKeyTagsMarkUnlockedKeys(t *testing.T) {
	gen := func() (*crypto.Key, string) {
		k, err := crypto.GenerateKey("a", "a@x", "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		armored, err := k.Armor()
		if err != nil {
			t.Fatal(err)
		}
		return k, armored
	}
	open, openArmor := gen()
	_, lockedArmor := gen()
	kr, err := crypto.NewKeyRing(open)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"ID": "addr1", "Keys": []map[string]any{
		{"ID": "k2", "PrivateKey": lockedArmor, "Active": 1}, {"ID": "k1", "PrivateKey": openArmor, "Active": 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var addr gpa.Address
	if err := json.Unmarshal(raw, &addr); err != nil {
		t.Fatal(err)
	}
	if _, err := crypto.NewKey(addr.Keys[0].PrivateKey); err != nil {
		t.Fatalf("precondition: go-proton-api does not store binary keys: %v", err)
	}
	u := &keys.Unlocked{Addresses: []gpa.Address{addr}, AddrKRs: map[string]*crypto.KeyRing{"addr1": kr}}
	if got, want := addressKeyTags(u), []string{"k1:unlocked", "k2:locked"}; !slices.Equal(got, want) {
		t.Errorf("addressKeyTags = %v, want %v", got, want)
	}
}

// SPEC §5.3, rulings M3-R33 and M3-R36: an own-authored part marks the
// event when its signature fails, or when it is a shared or calendar part
// without one; an attendees or personal part only when signed and failing;
// a part authored by an address not ours never (no key to check it in v1).
func TestUnverifiedOnlyForOwnAuthoredParts(t *testing.T) {
	ok := cards.Part{Kind: cards.SharedSigned, Own: true, Signed: true, Verified: true}
	for _, c := range []struct {
		name string
		part cards.Part
		want bool
	}{
		{"own, verified", ok, false},
		{"own, signed by Proton's Android app", cards.Part{Kind: cards.SharedEncrypted, Own: true, Signed: true, LegacyVerified: true}, false},
		{"own, bad signature", cards.Part{Kind: cards.CalendarSigned, Own: true, Signed: true}, true},
		{"own shared signed part, no signature", cards.Part{Kind: cards.SharedSigned, Own: true}, true},
		{"own shared encrypted part, no signature", cards.Part{Kind: cards.SharedEncrypted, Own: true}, true},
		{"own calendar signed part, no signature", cards.Part{Kind: cards.CalendarSigned, Own: true}, true},
		{"own calendar encrypted part, no signature", cards.Part{Kind: cards.CalendarEncrypted, Own: true}, true},
		{"own attendees part, no signature", cards.Part{Kind: cards.Attendees, Own: true}, false},
		{"own personal part, no signature", cards.Part{Kind: cards.Personal, Own: true}, false},
		{"own attendees part, bad signature", cards.Part{Kind: cards.Attendees, Own: true, Signed: true}, true},
		{"own personal part, bad signature", cards.Part{Kind: cards.Personal, Own: true, Signed: true}, true},
		{"a stranger's, bad signature", cards.Part{Kind: cards.SharedSigned, Signed: true}, false},
		{"a stranger's, no signature", cards.Part{Kind: cards.SharedSigned}, false},
	} {
		if got := unverifiedParts([]cards.Part{ok, c.part}); got != c.want {
			t.Errorf("%s: unverified = %v, want %v", c.name, got, c.want)
		}
	}
	if unverifiedParts(nil) {
		t.Error("no parts: unverified")
	}
}

// Issue #188: a declared trusted member's parts mark like ours — pcb holds
// their key now — while an author nobody knows still never marks.
func TestUnverifiedForTrustedMembersParts(t *testing.T) {
	ok := cards.Part{Kind: cards.SharedSigned, Own: true, Signed: true, Verified: true}
	for _, c := range []struct {
		name string
		part cards.Part
		want bool
	}{
		{"trusted, verified", cards.Part{Kind: cards.SharedSigned, Trusted: true, Signed: true, Verified: true}, false},
		{"trusted, bad signature", cards.Part{Kind: cards.CalendarSigned, Trusted: true, Signed: true}, true},
		{"trusted shared signed part, no signature", cards.Part{Kind: cards.SharedSigned, Trusted: true}, true},
		{"trusted shared encrypted part, no signature", cards.Part{Kind: cards.SharedEncrypted, Trusted: true}, true},
		{"trusted calendar signed part, no signature", cards.Part{Kind: cards.CalendarSigned, Trusted: true}, true},
		{"trusted attendees part, no signature", cards.Part{Kind: cards.Attendees, Trusted: true}, false},
		{"trusted personal part, no signature", cards.Part{Kind: cards.Personal, Trusted: true}, false},
		{"trusted attendees part, bad signature", cards.Part{Kind: cards.Attendees, Trusted: true, Signed: true}, true},
		{"unknown author, bad signature", cards.Part{Kind: cards.SharedSigned, Signed: true}, false},
		{"unknown author, no signature", cards.Part{Kind: cards.SharedSigned}, false},
	} {
		if got := unverifiedParts([]cards.Part{ok, c.part}); got != c.want {
			t.Errorf("%s: unverified = %v, want %v", c.name, got, c.want)
		}
	}
}

// A placeholder's RRULE comes from a plaintext column: one content line,
// without a "RRULE:" prefix should Proton's column carry one.
func TestPlaceholderRRuleIsOneValue(t *testing.T) {
	for in, want := range map[string]string{
		"FREQ=WEEKLY;BYDAY=FR":   "FREQ=WEEKLY;BYDAY=FR",
		"RRULE:FREQ=DAILY":       "FREQ=DAILY",
		"rrule:FREQ=DAILY":       "FREQ=DAILY",
		"FREQ=DAILY\r\nX-EVIL:1": "FREQ=DAILYX-EVIL:1",
		"":                       "",
	} {
		if got := placeholderRRule(in); got != want {
			t.Errorf("placeholderRRule(%q) = %q, want %q", in, got, want)
		}
	}
}

// A placeholder's UID is Proton's column, the unescaped value: it is served
// escaped (RFC 5545 TEXT), as a real event's parts carry it; a newline is
// written `\n`, any other control dropped.
func TestPlaceholderServesTheUIDEscaped(t *testing.T) {
	for uid, want := range map[string]string{
		"u@x":        "UID:u@x\r\n",
		"pcb-a,b":    "UID:pcb-a\\,b\r\n",
		`a;b\c`:      `UID:a\;b\\c` + "\r\n",
		"line\nnext": "UID:line\\nnext\r\n",
		"bell\ahere": "UID:bellhere\r\n",
	} {
		r := &cache.StoredRow{ID: "r", UID: uid, Start: 1793955600, End: 1793959200, Raw: json.RawMessage(`{}`)}
		if got := string(ical.Object(new(placeholder(r)), nil)); !strings.Contains(got, want) {
			t.Errorf("UID %q: want %q in\n%s", uid, want, got)
		}
	}
}

// A recurring timed placeholder keeps the row's local time across a DST
// change, in the row's tzdata zone; any other row stays in UTC (audit
// read-M3).
func TestPlaceholderRecurringUsesTheRowZone(t *testing.T) {
	paris, _ := time.LoadLocation("Europe/Paris")
	at := func(y int, m time.Month, d int) int64 { return time.Date(y, m, d, 9, 0, 0, 0, paris).Unix() }
	row := func(start int64, rrule, raw string) *cache.StoredRow {
		return &cache.StoredRow{ID: "r", UID: "u@x", Start: start, End: start + 3600, RRule: rrule, Raw: json.RawMessage(raw)}
	}
	const parisRaw = `{"StartTimezone":"Europe/Paris","EndTimezone":"Europe/Paris"}`
	render := func(r *cache.StoredRow) string { return string(ical.Object(new(placeholder(r)), nil)) }
	// 09:00 Paris is 08:00Z in winter and 07:00Z in summer: same local time.
	for _, start := range []int64{at(2026, time.January, 12), at(2026, time.July, 13)} {
		got := render(row(start, "FREQ=WEEKLY;BYDAY=MO", parisRaw))
		for _, want := range []string{"DTSTART;TZID=Europe/Paris:", "T090000\r\n", "DTEND;TZID=Europe/Paris:", "T100000\r\n"} {
			if !strings.Contains(got, want) {
				t.Errorf("start %d: missing %q in\n%s", start, want, got)
			}
		}
		if strings.Contains(got, "DTSTART:") {
			t.Errorf("start %d: still a UTC DTSTART:\n%s", start, got)
		}
	}
	// 00:30 Paris on a Monday is Sunday 23:30Z: BYDAY=MO stays right in the zone.
	mon := time.Date(2026, time.July, 13, 0, 30, 0, 0, paris).Unix()
	if got := render(row(mon, "FREQ=WEEKLY;BYDAY=MO", parisRaw)); !strings.Contains(got, "DTSTART;TZID=Europe/Paris:20260713T003000\r\n") {
		t.Errorf("midnight series:\n%s", got)
	}
	// UTC as before: a single event, an unknown zone, no zone, UTC itself, an injection.
	for name, r := range map[string]*cache.StoredRow{
		"single":  row(at(2026, time.July, 13), "", parisRaw),
		"unknown": row(at(2026, time.July, 13), "FREQ=DAILY", `{"StartTimezone":"Mars/Olympus"}`),
		"none":    row(at(2026, time.July, 13), "FREQ=DAILY", `{}`),
		"utc":     row(at(2026, time.July, 13), "FREQ=DAILY", `{"StartTimezone":"UTC"}`),
		"local":   row(at(2026, time.July, 13), "FREQ=DAILY", `{"StartTimezone":"Local"}`),
		"inject":  row(at(2026, time.July, 13), "FREQ=DAILY", `{"StartTimezone":"Europe/Paris\r\nX-EVIL:1"}`),
	} {
		if got := render(r); !strings.Contains(got, "DTSTART:20260713T070000Z\r\n") || strings.Contains(got, "TZID") {
			t.Errorf("%s: want a UTC placeholder:\n%s", name, got)
		}
	}
}

// The ETag, the CTag's hash and the tokens' generation served while the
// invites switch is off are those pcb served before it existed (the literals
// were computed then), so an upgrade makes no client read its calendars
// again. The invites view has its own, but not in a calendar where pcb cannot
// invite: one shared with the account, or whose keys did not unlock.
func TestInvitesViewLeavesTheOthersUnchanged(t *testing.T) {
	type inputs struct{ etag, hash, gen string }
	var (
		off       = inputs{`"v1-6ee30fea90b78bc730a590411960ce6c"`, "ed8073ffa733e4c9", "69b41852"}
		answers   = inputs{`"v1-ee5ad147274b3180cdc1cb2dedaf811a"`, "82b50a473bb253f9", "c8926046"}
		noKeysOff = inputs{`"v1-90e0d7a0c6904f2d964a5dec31817507"`, "016d9f4a3aff5af4", "7ede6e83"}
		noKeysOn  = inputs{`"v1-2dd9f9a0601107571bd3185f1d27410f"`, "184b7b64347bcebc", "00e8301b"}
	)
	g := cache.Listed{UID: "org@x", Rows: []cache.ListedRow{{ID: "row1", ETag: "e1"}, {ID: "row2", ETag: "e2"}}}
	of := func(ck *calKeys) inputs { return inputs{objectETag(g, ck), ck.hash, ck.gen} }
	keysWith := func(permissions int) *calKeys {
		return newCalKeys("cal", &calendar.Access{Type: calendar.Normal, Permissions: permissions, PassphraseVerified: true, PassphraseChecked: true,
			Primary: &crypto.KeyRing{}, Signer: &crypto.KeyRing{}, Keys: []calendar.KeyState{{ID: "calkey", Unlocked: true}},
			Settings: calendar.Settings{DefaultPartDayNotifications: []calendar.Notification{{Type: 1, Trigger: "-PT15M"}}},
		}, []string{"addrkey:unlocked"}, nil)
	}
	owned, shared, noKeys := keysWith(127), keysWith(112), failedCalKeys("cal", calendar.Normal, "x")
	for _, c := range []struct {
		name             string
		ck               *calKeys
		answers, invites bool
		want             inputs
	}{
		{"owned, both off", owned, false, false, off},
		{"owned, answers on", owned, true, false, answers},
		{"owned, invites without answers", owned, false, true, off},
		{"shared, answers on", shared, true, false, answers},
		{"shared, both on", shared, true, true, answers},
		{"no keys, both off", noKeys, false, false, noKeysOff},
		{"no keys, answers on", noKeys, true, false, noKeysOn},
		{"no keys, both on", noKeys, true, true, noKeysOn},
	} {
		if got := of(c.ck.view(c.answers, c.invites)); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
	on := of(owned.view(true, true))
	for _, other := range []inputs{off, answers} {
		if on.etag == other.etag || on.hash == other.hash || on.gen == other.gen {
			t.Errorf("owned, both on: %+v, want none of %+v", on, other)
		}
	}
}

// A state.json that cannot be read turns no switch on. Only switches itself
// can tell: a request reads the file before, and is refused when it is damaged.
func TestSwitchesUnreadableStateIsOff(t *testing.T) {
	t.Parallel()
	l := &Local{}
	l.o.Dirs.State = t.TempDir()
	if err := store.SaveState(l.o.Dirs.State, store.State{Phase: store.PhaseReady, Answers: true, Invites: true}); err != nil {
		t.Fatal(err)
	}
	ctx := WithAccountURL(t.Context())
	if answers, invites := l.switches(ctx); !answers || !invites {
		t.Fatalf("precondition: switches = %v, %v, want both on", answers, invites)
	}
	if err := os.WriteFile(filepath.Join(l.o.Dirs.State, "state.json"), []byte("{damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if answers, invites := l.switches(ctx); answers || invites {
		t.Errorf("state.json damaged: switches = %v, %v, want both off", answers, invites)
	}
}

// Issue #188: the trusted members list is a render input — the integrity
// mark depends on it — so a non-empty list changes the settings, the object
// ETag, the settings hash and the token generation, while an empty one
// leaves the settings byte-identical (the upgrade-stability contract of
// TestInvitesViewLeavesTheOthersUnchanged).
func TestTrustedMembersAreARenderInput(t *testing.T) {
	access := func() *calendar.Access {
		return &calendar.Access{Type: calendar.Normal, Permissions: 127, PassphraseVerified: true, PassphraseChecked: true,
			Primary: &crypto.KeyRing{}, Signer: &crypto.KeyRing{}, Keys: []calendar.KeyState{{ID: "calkey", Unlocked: true}},
			Settings: calendar.Settings{DefaultPartDayNotifications: []calendar.Notification{{Type: 1, Trigger: "-PT15M"}}}}
	}
	base := newCalKeys("cal", access(), []string{"addrkey:unlocked"}, nil)
	trusted := newCalKeys("cal", access(), []string{"addrkey:unlocked"}, []string{"bob@x.test:FP123"})
	if bytes.Equal(base.settings, trusted.settings) {
		t.Error("a trusted member left the settings unchanged")
	}
	if base.hash == trusted.hash || base.gen == trusted.gen {
		t.Errorf("a trusted member left the hash or generation unchanged: %+v vs %+v", base, trusted)
	}
	g := cache.Listed{UID: "org@x", Rows: []cache.ListedRow{{ID: "row1", ETag: "e1"}}}
	if objectETag(g, base) == objectETag(g, trusted) {
		t.Error("a trusted member left the object ETag unchanged")
	}
	for _, tags := range [][]string{nil, {}} {
		empty := newCalKeys("cal", access(), []string{"addrkey:unlocked"}, tags)
		if !bytes.Equal(base.settings, empty.settings) {
			t.Errorf("an empty list changed the settings: %s vs %s", base.settings, empty.settings)
		}
	}
}
