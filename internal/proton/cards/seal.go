package cards

// Sealing is Open's inverse (research B.2, B.3): it turns per-part
// iCalendar fragments into the parts the sync endpoint stores. A signed part
// is the fragment itself with a detached binary-mode signature over its exact
// bytes; an encrypted part is a SEIPD packet of the fragment under a session
// key, base64, with a detached signature over the plaintext. The shared
// session key covers the shared encrypted and attendees parts, the calendar
// one the calendar encrypted part. Every part is signed by the primary key of
// our member's address. A create mints the session keys and wraps each to
// the primary calendar key only; an update reuses the row's keys and sends no
// key packet (research B.5). Errors name the part kind, never its text or a
// key.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/ical"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
)

// ErrUntrustedSessionKey means a row's session key is not proven by a key we
// hold: a part encrypted under it is not signed by a key held for its author
// (one of our addresses, or a declared trusted member's since issue #188), or
// no shared or calendar encrypted part under it proves it (ical.ProvesKey).
// Reusing it could encrypt an update to a key the server chose (research G,
// rulings M4-R14, M4-R19). With a trusted member the proof widens from
// "signed by us" to "signed by an author we trust" — the primary defence
// stays the key-packet pinning (M4-R17); see SessionKeys.
var ErrUntrustedSessionKey = errors.New("session key not proven by a key we hold")

// ErrNeedsNewSessionKey means an update would encrypt a part under a session
// key the row lacks (ruling M4-R15): an update sends no key packet, so Seal
// does not mint one, and the write is refused.
var ErrNeedsNewSessionKey = errors.New("the update needs a session key the row lacks")

// ErrMisroutedProperty means a signed part holds a property the routing
// table puts in encrypted parts only (ical.HoldsEncryptedOnly). Seal never
// signs one in clear (ruling M4-R16): the text would leak, and the server
// could replay it with our signature as an encrypted part under a key it
// chose, which SessionKeys would take as proof.
var ErrMisroutedProperty = errors.New("a signed part holds an encrypted-only property")

// SessionKeys returns the row's session keys for an update to reuse (see
// Seal). A key is returned only when (rulings M4-R14, M4-R19):
//   - every encrypted part under it (shared: the shared encrypted and
//     attendees parts; calendar: the calendar encrypted part) is Authentic,
//     so signed by a key held for its author — one of our addresses, or a
//     declared trusted member's since issue #188; and
//   - one of its shared or calendar encrypted parts (never the attendees
//     part) proves it: ical.ProvesKey, which asks for Proton's fragment
//     form, the row's UID and an encrypted-only property routed to that
//     part.
//
// A key that fails either test is nil and err wraps ErrUntrustedSessionKey,
// naming the key. Each key is judged alone, so a trusted one is returned
// beside an error about the other. A row with no key packet for a key gives
// nil and no error for it: there is nothing to reuse (and Seal refuses an
// update that needs one).
//
// This is a secondary defence against a server that substitutes a key
// packet; Task 7's key-packet pinning is the primary one (SPEC §5.3). The
// proof rules out the texts the server holds with a held key's signature:
// our cleartext signed parts (Seal never signs an encrypted-only property in
// clear, ErrMisroutedProperty), attendees parts, mail-signed .ics files and
// another event's parts — and, since issue #188, a trusted member's. That
// widening is inherent to editing a shared calendar's events (Proton refuses
// new key packets on an update, so the row's keys must be reused); the
// pinning is unchanged. It cannot rule out a plaintext the server guesses,
// or learnt elsewhere, for the same UID.
func (e Event) SessionKeys() (shared, calendar *crypto.SessionKey, err error) {
	shared, errShared := e.shared.trustedKey("shared", e.uid)
	calendar, errCal := e.calendar.trustedKey("calendar", e.uid)
	return shared, calendar, errors.Join(errShared, errCal)
}

// trustedKey applies SessionKeys' rule. With no encrypted part, proofs is
// empty and nothing proves the key.
func (u keyUse) trustedKey(name, uid string) (*crypto.SessionKey, error) {
	proven := slices.ContainsFunc(u.proofs, func(p proof) bool { return ical.ProvesKey(p.text, uid, ical.PartKind(p.kind)) })
	switch {
	case !u.packet:
		return nil, nil
	case u.authentic != u.parts || !proven:
		return nil, fmt.Errorf("the %s session key: %w", name, ErrUntrustedSessionKey)
	}
	return u.key, nil
}

// SealKeys are the keys Seal uses. Signer is the primary key of our member's
// address alone in its ring (it signs every part). CalendarPrimary is the
// primary calendar key alone in its ring: the recipient of new key packets,
// needed only by a create. Update says the parts replace an existing row's:
// Shared and Calendar are then the row's session keys (from
// Event.SessionKeys), nil where the row has none. A create takes neither.
type SealKeys struct {
	Signer, CalendarPrimary *crypto.KeyRing
	Shared, Calendar        *crypto.SessionKey
	Update                  bool
}

// sealGroup is one of the Event's part lists: its signed and encrypted
// kinds (-1: none) and the session key of the encrypted one.
type sealGroup struct {
	list           *events.PartList
	signed, sealed ical.PartKind
	key            **crypto.SessionKey
}

const noKind ical.PartKind = -1

// Seal makes the wire parts of parts, fragments by kind (the personal part
// is never written). A kind absent from parts is not emitted; each list is
// non-nil, [] when empty. Each session key is handled alone. A create mints
// a fresh AES-256 key only when a part is encrypted under it, wraps it to
// k.CalendarPrimary into SharedKeyPacket or CalendarKeyPacket, and clears it
// once used. An update reuses the given key and makes no key packet; a part
// needing a key not given is ErrNeedsNewSessionKey (ruling M4-R15). A signed
// fragment holding an encrypted-only property is ErrMisroutedProperty
// (ruling M4-R16). Seal refuses a signer or recipient ring that does not hold exactly one key:
// gopenpgp signs with the first key of a ring and wraps to every key of one.
func Seal(parts map[ical.PartKind][]byte, k SealKeys) (events.WireEvent, error) {
	for kind, text := range parts {
		if kind < ical.SharedSigned || kind > ical.Attendees {
			return events.WireEvent{}, fmt.Errorf("sealing: %s cannot be written", Kind(kind))
		}
		if len(text) == 0 {
			return events.WireEvent{}, fmt.Errorf("sealing the %s: empty fragment", kind)
		}
		if (kind == ical.SharedSigned || kind == ical.CalendarSigned) && ical.HoldsEncryptedOnly(text) {
			return events.WireEvent{}, fmt.Errorf("sealing the %s: %w", kind, ErrMisroutedProperty)
		}
	}
	if k.Signer == nil || len(k.Signer.GetKeys()) != 1 {
		return events.WireEvent{}, errors.New("sealing: the signer must be one key")
	}
	if !k.Update && (k.Shared != nil || k.Calendar != nil) {
		return events.WireEvent{}, errors.New("sealing: a create mints its own session keys")
	}
	shared, sharedKP, err := sessionKey(k, k.Shared, has(parts, ical.SharedEncrypted, ical.Attendees))
	if err != nil {
		return events.WireEvent{}, fmt.Errorf("sealing: the shared session key: %w", err)
	}
	if !k.Update && shared != nil { // minted: ours to clear
		defer clear(shared.Key)
	}
	calendar, calKP, err := sessionKey(k, k.Calendar, has(parts, ical.CalendarEncrypted))
	if err != nil {
		return events.WireEvent{}, fmt.Errorf("sealing: the calendar session key: %w", err)
	}
	if !k.Update && calendar != nil {
		defer clear(calendar.Key)
	}

	we := events.WireEvent{
		SharedKeyPacket: sharedKP, CalendarKeyPacket: calKP,
		SharedEventContent: events.PartList{}, CalendarEventContent: events.PartList{}, AttendeesEventContent: events.PartList{},
	}
	for _, g := range []sealGroup{
		{&we.SharedEventContent, ical.SharedSigned, ical.SharedEncrypted, &shared},
		{&we.CalendarEventContent, ical.CalendarSigned, ical.CalendarEncrypted, &calendar},
		{&we.AttendeesEventContent, noKind, ical.Attendees, &shared},
	} {
		if text, ok := parts[g.signed]; ok && g.signed != noKind {
			sig, err := signDetached(k.Signer, text)
			if err != nil {
				return events.WireEvent{}, fmt.Errorf("sealing the %s: %w", g.signed, err)
			}
			*g.list = append(*g.list, events.Part{Type: events.PartSigned, Data: string(text), Signature: sig})
		}
		if text, ok := parts[g.sealed]; ok {
			p, err := encryptPart(*g.key, k.Signer, text)
			if err != nil {
				return events.WireEvent{}, fmt.Errorf("sealing the %s: %w", g.sealed, err)
			}
			*g.list = append(*g.list, p)
		}
	}
	return we, nil
}

// has reports whether parts holds any of kinds.
func has(parts map[ical.PartKind][]byte, kinds ...ical.PartKind) bool {
	for _, k := range kinds {
		if _, ok := parts[k]; ok {
			return true
		}
	}
	return false
}

// sessionKey returns, for a key a part may need: on an update the given key
// (no key packet), ErrNeedsNewSessionKey when needed but not given; on a
// create, when needed, a fresh AES-256 key and its key packet to
// k.CalendarPrimary, base64. Nil when not needed and not given.
func sessionKey(k SealKeys, given *crypto.SessionKey, needed bool) (*crypto.SessionKey, string, error) {
	recipient := k.CalendarPrimary
	switch {
	case k.Update && given == nil && needed:
		return nil, "", ErrNeedsNewSessionKey
	case k.Update:
		return given, "", nil
	case !needed:
		return nil, "", nil
	case recipient == nil || len(recipient.GetKeys()) != 1:
		return nil, "", errors.New("the recipient must be the primary calendar key alone")
	}
	sk, err := crypto.GenerateSessionKey()
	if err != nil {
		return nil, "", errors.New("minting failed")
	}
	kp, err := recipient.EncryptSessionKey(sk)
	if err != nil {
		clear(sk.Key)
		return nil, "", errors.New("wrapping it to the calendar key failed")
	}
	return sk, base64.StdEncoding.EncodeToString(kp), nil
}

// signDetached is an armored detached binary-mode signature of the exact
// bytes of text (NewPlainMessage: binary; a string message would be text
// mode, canonicalising line ends).
func signDetached(signer *crypto.KeyRing, text []byte) (string, error) {
	sig, err := signer.SignDetached(crypto.NewPlainMessage(text))
	if err != nil {
		return "", errors.New("signing failed")
	}
	armored, err := sig.GetArmored()
	if err != nil {
		return "", errors.New("armoring the signature failed")
	}
	return armored, nil
}

// encryptPart is text encrypted under sk (one SEIPD packet, not compressed),
// base64, with a detached signature over text.
func encryptPart(sk *crypto.SessionKey, signer *crypto.KeyRing, text []byte) (events.Part, error) {
	if sk == nil {
		return events.Part{}, errors.New("no session key") // unreachable: sessionKey made one
	}
	data, err := sk.Encrypt(crypto.NewPlainMessage(text))
	if err != nil {
		return events.Part{}, errors.New("encrypting failed")
	}
	sig, err := signDetached(signer, text)
	if err != nil {
		return events.Part{}, err
	}
	return events.Part{Type: events.PartEncrypted, Data: base64.StdEncoding.EncodeToString(data), Signature: sig}, nil
}
