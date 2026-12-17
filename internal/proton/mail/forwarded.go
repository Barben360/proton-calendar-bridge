package mail

// Reading the invitations a forwarding service (SimpleLogin) delivered to the
// account's mailbox: which emails (ListForwarded), then one of them (ReadForwarded).
// Only metadata, the header and the calendar attachment are read: a message's
// body is in Proton's answer, encrypted, and never opened. Nothing read here
// (titles, subjects, addresses) appears in an error text.

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"net/http"
	netmail "net/mail"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

const (
	// almostAllMailLabel lists every message but Spam and Trash.
	almostAllMailLabel = "15"
	listPageSize       = 50
	// One ListForwarded reads at most maxListPages pages, and starts none
	// once listTime is spent.
	maxListPages = 20
	listTime     = 10 * time.Second
	// maxCalendarSize is the largest calendar file taken.
	maxCalendarSize = 1 << 20
	// phishingPrefix starts the subject of an email SimpleLogin suspects.
	phishingPrefix = "[Possible phishing attempt]"
)

var (
	// ErrMessageGone: Proton has no such message (any more): 422/2501 or 404.
	ErrMessageGone = errors.New("the message is gone")
	// ErrUnusable: the message cannot be taken as an invitation, and reading
	// it again will not change that: no alias header, one of the headers read
	// that comes twice, no calendar file, one over 1 MiB, or one that does not decrypt.
	ErrUnusable = errors.New("the message is not a usable invitation")
	// ErrNoKey is the ErrUnusable of a message received at an address whose
	// key was not given: one added to the account since, or locked.
	ErrNoKey = fmt.Errorf("%w: no key for the receiving address", ErrUnusable)
)

// Listed is a message ListForwarded kept.
type Listed struct {
	ID   string
	Time time.Time
}

// listedMessage is what pcb reads of a message in a listing: metadata only.
type listedMessage struct {
	ID             string
	Time           int64
	Subject        string
	Flags          int64
	AttachmentInfo map[string]any // keys: the attachments' MIME types
	Sender         struct{ IsSimpleLogin int }
}

// ListForwarded lists the messages that may be invitations forwarded by
// SimpleLogin received since begin, oldest first: GET
// /mail/v4/messages with LabelID=15 (all mail but Spam and Trash),
// Attachments=1, Begin, Sort=Time, Desc=0, Page and PageSize (Limit is
// ignored by Proton). Kept: Proton's own mark of the sender says SimpleLogin
// and a calendar type (text/calendar or application/ics) is among the
// attachments; left out: a message flagged as failing DMARC or as phishing
// (automatic or manual) and one whose subject starts with SimpleLogin's phishing
// warning. Proton's automatic spam flag alone is no reason: a genuine
// email carried it.
//
// A page shorter than listPageSize ends the listing; Total is not trusted (a
// too small one would truncate it), so an exact multiple costs one more, empty
// page. more says that it stopped after maxListPages pages, or after the one
// that spent listTime on the clock now, once last is past begin: the rest is
// listed from last, whose second may hold messages already listed, or not
// listed yet.
//
// last is the time of the newest message Proton listed, kept or left out,
// and begin when it listed none: the caller moves its position with it. On an
// error the list and last are not to be used: the caller keeps its position.
func ListForwarded(ctx context.Context, c *api.Client, begin time.Time, now func() time.Time) (list []Listed, last time.Time, more bool, err error) {
	last = begin
	start := now()
	for page := range maxListPages {
		var out struct{ Messages []listedMessage }
		q := url.Values{
			"LabelID": {almostAllMailLabel}, "Attachments": {"1"}, "Begin": {strconv.FormatInt(begin.Unix(), 10)},
			"Sort": {"Time"}, "Desc": {"0"}, "Page": {strconv.Itoa(page)}, "PageSize": {strconv.Itoa(listPageSize)},
		}
		if err := c.Get(ctx, "/mail/v4/messages", q, &out); err != nil {
			return nil, begin, false, fmt.Errorf("listing the mailbox: %w", err)
		}
		for _, m := range out.Messages {
			t := time.Unix(m.Time, 0)
			if t.After(last) {
				last = t
			}
			if invitation(m) {
				list = append(list, Listed{ID: m.ID, Time: t})
			}
		}
		if len(out.Messages) < listPageSize {
			return list, last, false, nil
		}
		if last.After(begin) && now().Sub(start) >= listTime {
			break
		}
	}
	return list, last, true, nil
}

// invitation reports whether a listed message passes ListForwarded's filter.
func invitation(m listedMessage) bool {
	const ignored = gpa.MessageFlagDMARCFail | gpa.MessageFlagPhishingAuto | gpa.MessageFlagPhishingManual
	if m.Sender.IsSimpleLogin != 1 || gpa.MessageFlag(m.Flags).HasAny(ignored) ||
		strings.HasPrefix(strings.TrimSpace(m.Subject), phishingPrefix) {
		return false
	}
	for typ := range m.AttachmentInfo {
		if isCalendarType(typ) {
			return true
		}
	}
	return false
}

// mediaType is typ without its parameters, lowercased.
func mediaType(typ string) string {
	if mt, _, err := mime.ParseMediaType(typ); err == nil {
		return mt
	}
	mt, _, _ := strings.Cut(typ, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}

func isCalendarType(typ string) bool {
	mt := mediaType(typ)
	return mt == "text/calendar" || mt == "application/ics"
}

// attachment is an attachment of a message, as Proton names it.
type attachment struct {
	ID         string
	Name       string
	MIMEType   string
	Size       int64
	KeyPackets string // base64
}

// pickCalendar is the calendar attachment: text/calendar, else application/ics.
func pickCalendar(atts []attachment) (attachment, bool) {
	var ics *attachment
	for i, a := range atts {
		switch mediaType(a.MIMEType) {
		case "text/calendar":
			return a, true
		case "application/ics":
			if ics == nil {
				ics = &atts[i]
			}
		}
	}
	if ics == nil {
		return attachment{}, false
	}
	return *ics, true
}

// Forwarded is an invitation read from a forwarded email. Alias is the
// address the invitation was sent to (X-SimpleLogin-Envelope-To),
// ReverseAlias where an answer goes (Reply-To, else From), Sender who sent it
// (X-SimpleLogin-Original-From, else From): bare addresses, "" when absent.
// ICS is the calendar file.
type Forwarded struct {
	ID, AddressID, Alias, ReverseAlias, Sender string
	Time                                       time.Time
	ICS                                        []byte
}

// ReadForwarded reads the message id: GET /mail/v4/messages/{id} for its
// header and attachments, then its calendar attachment, decrypted with the
// key of the address that received it (keys, by address ID). The body is
// never decrypted. Errors: ErrMessageGone, ErrUnusable (permanent), or any
// other, which a later read may cure.
func ReadForwarded(ctx context.Context, c *api.Client, id string, keys map[string]*crypto.KeyRing) (Forwarded, error) {
	var out struct {
		Message struct {
			ID, AddressID, Header string
			Time                  int64
			Attachments           []attachment
		}
	}
	if err := c.Get(ctx, "/mail/v4/messages/"+url.PathEscape(id), nil, &out); err != nil {
		if isGone(err) {
			return Forwarded{}, ErrMessageGone
		}
		return Forwarded{}, fmt.Errorf("reading a forwarded email: %w", err)
	}
	m := out.Message
	f := Forwarded{ID: id, AddressID: m.AddressID, Time: time.Unix(m.Time, 0)}
	f.Alias, f.ReverseAlias, f.Sender = parseForwardedHeader(m.Header)
	if f.Alias == "" {
		return Forwarded{}, fmt.Errorf("%w: no alias header, or a header that comes twice", ErrUnusable)
	}
	att, ok := pickCalendar(m.Attachments)
	if !ok {
		return Forwarded{}, fmt.Errorf("%w: no calendar file", ErrUnusable)
	}
	if att.Size > maxCalendarSize {
		return Forwarded{}, fmt.Errorf("%w: the calendar file is over 1 MiB", ErrUnusable)
	}
	kr := keys[m.AddressID]
	if kr == nil {
		return Forwarded{}, ErrNoKey
	}
	keyPacket, err := base64.StdEncoding.DecodeString(att.KeyPackets)
	if err != nil {
		return Forwarded{}, fmt.Errorf("%w: the calendar file's key packet is not base64", ErrUnusable)
	}
	var data []byte
	if err := c.Get(ctx, "/mail/v4/attachments/"+url.PathEscape(att.ID), nil, &data); err != nil {
		if isGone(err) {
			return Forwarded{}, ErrMessageGone
		}
		return Forwarded{}, fmt.Errorf("reading a forwarded email's calendar file: %w", err)
	}
	plain, err := kr.DecryptAttachment(crypto.NewPGPSplitMessage(keyPacket, data))
	if err != nil {
		return Forwarded{}, fmt.Errorf("%w: the calendar file does not decrypt", ErrUnusable)
	}
	f.ICS = plain.GetBinary()
	return f, nil
}

// isGone: a 404 or 422/2501.
func isGone(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && (ae.Status == http.StatusNotFound ||
		(ae.Status == http.StatusUnprocessableEntity && ae.Code == api.CodeNotFound))
}

// parseForwardedHeader reads the three addresses of a raw RFC 822 header: ""
// for one that is missing or is not a single address, and for all three when
// one of the headers it reads comes twice: which of them the forwarding
// service wrote is then not known. SimpleLogin, by its published source, drops
// what a sender puts under these names before it writes its own, so no genuine
// email should have two; this is a safeguard, should that ever change.
//
// SimpleLogin always puts the reverse alias in From in the sender's place, and
// writes a Reply-To only for a sender who set one (Outlook seems not to).
// Without that header, reverse is thus the From address, but only when the
// original sender is known and is another one: From could else be theirs.
func parseForwardedHeader(raw string) (alias, reverse, sender string) {
	msg, err := netmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		return "", "", ""
	}
	const (
		envelopeTo, originalFrom = "X-SimpleLogin-Envelope-To", "X-SimpleLogin-Original-From"
		replyTo, from            = "Reply-To", "From"
	)
	for _, name := range []string{envelopeTo, originalFrom, replyTo, from} {
		if len(msg.Header[textproto.CanonicalMIMEHeaderKey(name)]) > 1 {
			return "", "", ""
		}
	}
	addr := func(name string) string {
		a, err := netmail.ParseAddress(msg.Header.Get(name))
		if err != nil {
			return ""
		}
		return a.Address
	}
	original, writer := addr(originalFrom), addr(from)
	reverse = addr(replyTo)
	if _, asked := msg.Header[replyTo]; !asked && original != "" && !strings.EqualFold(writer, original) {
		reverse = writer
	}
	return addr(envelopeTo), reverse, cmp.Or(original, writer)
}
