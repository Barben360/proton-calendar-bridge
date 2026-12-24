package cards_test

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/cards"
)

// The rewrapped packet opens with the calendar key to the very session key
// the address key's packet held, and no longer needs the address key.
func TestRewrapOpensWithCalendarKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	sk, err := crypto.GenerateSessionKey()
	if err != nil {
		t.Fatal(err)
	}
	packet, err := r.addr.EncryptSessionKey(sk)
	if err != nil {
		t.Fatal(err)
	}
	out, err := cards.Rewrap(base64.StdEncoding.EncodeToString(packet), r.addr, r.calKR)
	if err != nil {
		t.Fatalf("Rewrap: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(out)
	if err != nil {
		t.Fatalf("result is not base64: %v", err)
	}
	got, err := r.calKR.DecryptSessionKey(raw)
	if err != nil {
		t.Fatalf("the calendar key cannot open the result: %v", err)
	}
	if !bytes.Equal(got.Key, sk.Key) || got.Algo != sk.Algo {
		t.Error("the rewrapped session key differs from the original")
	}
	if _, err := r.addr.DecryptSessionKey(raw); err == nil {
		t.Error("the address key opens the result: want it wrapped to the calendar key alone")
	}

	t.Run("refusals", func(t *testing.T) {
		if _, err := cards.Rewrap("***", r.addr, r.calKR); err == nil {
			t.Error("a non-base64 packet: nil error")
		}
		// a packet for the calendar key does not open with the address key
		if _, err := cards.Rewrap(out, r.addr, r.calKR); err == nil {
			t.Error("a packet the address key cannot open: nil error")
		}
		if _, err := cards.Rewrap(out, nil, r.calKR); err == nil {
			t.Error("a nil keyring: nil error")
		}
	})
}

// A guest's packet opens with their own key to the event's session key, and
// with no other.
func TestSessionKeyPacketOpensWithTheGuestsKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	shared, err := crypto.GenerateSessionKey()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cards.SessionKeyPacket(shared, r.addr)
	if err != nil {
		t.Fatalf("SessionKeyPacket: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(out)
	if err != nil {
		t.Fatalf("result is not base64: %v", err)
	}
	got, err := r.addr.DecryptSessionKey(raw)
	if err != nil {
		t.Fatalf("the guest's key cannot open it: %v", err)
	}
	if !bytes.Equal(got.Key, shared.Key) || got.Algo != shared.Algo {
		t.Error("the packet holds another session key")
	}
	if _, err := r.calKR.DecryptSessionKey(raw); err == nil {
		t.Error("another key opens the packet")
	}
	if _, err := cards.SessionKeyPacket(nil, r.addr); err == nil {
		t.Error("no session key: nil error")
	}
	if _, err := cards.SessionKeyPacket(shared, nil); err == nil {
		t.Error("no guest's key: nil error")
	}
}
