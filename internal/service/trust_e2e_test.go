package service_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
	"github.com/Barben360/proton-calendar-bridge/internal/store"
	"github.com/Barben360/proton-calendar-bridge/internal/store/seal"
)

// Issue #188, end to end through Serve: on an edit share, an event a second
// member authored is refused to edit (pcb:not-ours) until that member is
// trusted, and the edit lands once they are — re-signed with the account's
// own key, as the design's accepted trade-off says.
func TestEditATrustedMembersEventEndToEnd(t *testing.T) {
	t.Parallel()
	// setup builds a rig whose calendar is an edit share (Write bit 16)
	// holding one event authored and signed by bob@example.org, seeds
	// trusted.sealed with bob's public key when trust is set (before any key
	// load), and starts Serve.
	setup := func(t *testing.T, trust bool) *rig {
		t.Helper()
		bobKey, err := crypto.GenerateKey("Bob", "bob@example.org", "x25519", 0)
		if err != nil {
			t.Fatal(err)
		}
		bobKR, err := crypto.NewKeyRing(bobKey)
		if err != nil {
			t.Fatal(err)
		}
		r := newRig(t, protontest.Options{}, func(f *protontest.Fake, cal string) {
			f.SetPermissions(cal, 112)
			f.AddEvent(cal, protontest.Event{UID: "family@x", Start: base, End: base + 3600,
				Card: card("family@x", "Dinner", base), Author: "bob@example.org", SignKey: bobKR})
		})
		if trust {
			pub, err := bobKey.GetArmoredPublicKey()
			if err != nil {
				t.Fatal(err)
			}
			tr := store.NewTrusted(r.dirs.State, &seal.KeyFile{Path: r.cfg.Secrets.KeyFile})
			if err := tr.Update(t.Context(), func(l *store.TrustedList) error {
				l.Members = []store.TrustedMember{{Email: "bob@example.org", Key: pub, Fingerprint: "fp", Added: time.Unix(1, 0).UTC()}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		return r.start(t)
	}
	// edit puts the served object back with its SUMMARY changed.
	edit := func(t *testing.T, r *rig) error {
		t.Helper()
		o := r.object(t, "family@x")
		body := strings.Replace(string(o.Data), "SUMMARY:Dinner", "SUMMARY:Dinner moved", 1)
		if body == string(o.Data) {
			t.Fatalf("precondition: the served object holds SUMMARY:Dinner:\n%s", o.Data)
		}
		_, err := r.put(t, o.Name, []byte(body), service.Precondition{IfMatch: o.ETag})
		return err
	}

	t.Run("no trusted member: pcb:not-ours", func(t *testing.T) {
		r := setup(t, false)
		wantRefused(t, edit(t, r), "pcb:not-ours")
		// and the event still renders, unmarked: pcb holds no key for bob.
		o := r.object(t, "family@x")
		if strings.Contains(string(o.Data), "X-PCB-INTEGRITY") {
			t.Errorf("an unknown author's event must not mark:\n%s", o.Data)
		}
	})
	t.Run("trusted member: the edit lands, re-signed with our key", func(t *testing.T) {
		r := setup(t, true)
		if err := edit(t, r); err != nil {
			t.Fatalf("put: %v", err)
		}
		// The read-back passes here because the fake stamps every written
		// row's parts with the editor's address (protontest sync.go), so
		// partsHold verifies them with our own key. What real Proton serves
		// as the parts' Author after pcb edits another member's event on a
		// share is the open live question (design §6, docs/status.md): if it
		// keeps the member's address, the read-back verifies the parts —
		// re-signed with our key — against the member's key, fails, and the
		// landed write is answered 503. This test pins the fake's
		// assumption, not Proton's answer.
		o := r.object(t, "family@x")
		if !strings.Contains(string(o.Data), "SUMMARY:Dinner moved") {
			t.Errorf("the read-back lacks the edit:\n%s", o.Data)
		}
	})
}
