package cards

import (
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// Rewrap moves a row's shared session key from our address key to the
// calendar key: it opens addressKeyPacket (base64) with addr and wraps the
// same session key to calendar's key, returned as base64, the SharedKeyPacket
// of an upgrade. calendar should hold the calendar's primary key alone. The
// session key never appears in an error.
func Rewrap(addressKeyPacket string, addr, calendar *crypto.KeyRing) (string, error) {
	if addr == nil || calendar == nil {
		return "", errors.New("rewrapping a session key: a keyring is missing")
	}
	kp, err := base64.StdEncoding.DecodeString(addressKeyPacket)
	if err != nil {
		return "", errors.New("rewrapping a session key: the key packet is not base64")
	}
	sk, err := addr.DecryptSessionKey(kp)
	if err != nil {
		return "", errors.New("rewrapping a session key: it does not open with the address key")
	}
	out, err := calendar.EncryptSessionKey(sk)
	if err != nil {
		return "", fmt.Errorf("rewrapping a session key: encrypting to the calendar key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(out), nil
}

// SessionKeyPacket wraps shared, an event's shared session key, to the key of
// a guest who has a Proton address, as base64: the AddressKeyPacket of an
// events.AddedAttendee. The session key never appears in an error.
func SessionKeyPacket(shared *crypto.SessionKey, to *crypto.KeyRing) (string, error) {
	if shared == nil || to == nil {
		return "", errors.New("wrapping an event's session key to a guest: a key is missing")
	}
	out, err := to.EncryptSessionKey(shared)
	if err != nil {
		return "", errors.New("wrapping an event's session key to a guest failed")
	}
	return base64.StdEncoding.EncodeToString(out), nil
}
