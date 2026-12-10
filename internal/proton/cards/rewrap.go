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
