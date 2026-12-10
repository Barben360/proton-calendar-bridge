package mail

import "github.com/ProtonMail/gopenpgp/v2/crypto"

// AttKey is d's attachment session key, nil until the ICS is attached.
func AttKey(d Draft) *crypto.SessionKey { return d.attKey }
