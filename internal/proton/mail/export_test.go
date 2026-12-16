package mail

import "github.com/ProtonMail/gopenpgp/v2/crypto"

// AttKey is d's attachment session key, nil until the ICS is attached.
func AttKey(d Draft) *crypto.SessionKey { return d.attKey }

// Attachment is an attachment as the message's metadata names it.
type Attachment = attachment

// PickCalendar is pickCalendar.
func PickCalendar(atts []Attachment) (Attachment, bool) { return pickCalendar(atts) }

// ParseForwardedHeader is parseForwardedHeader.
func ParseForwardedHeader(raw string) (alias, reverse, sender string) {
	return parseForwardedHeader(raw)
}

// MaxCalendarSize is the largest calendar file ReadForwarded takes.
const MaxCalendarSize = maxCalendarSize
