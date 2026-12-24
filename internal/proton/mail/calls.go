package mail

// The Proton calls that send a REPLY: the recipient's keys, a draft, its
// invite.ics attachment, the send packages, and the draft's state after a
// send. go-proton-api (MIT) supplies the types and the package builders;
// every request goes through pcb's single-shot client (api.PostOnce,
// PutOnce): go-proton-api's own client retries, and a retried send is a
// second email.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	netmail "net/mail"
	"net/textproto"
	"net/url"
	"slices"
	"strings"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

// The REPLY's attachment, as Proton's own apps name it (research §2.5),
// and the MIME types of the bodies (untyped: go-proton-api's
// rfc822.MIMEType takes them).
const (
	icsName        = "invite.ics"
	textPlain      = "text/plain"
	multipartMixed = "multipart/mixed"
)

// icsType is the attachment's MIME type for the iTIP method of m: REPLY,
// REQUEST or CANCEL; any other (an empty one included) is an error.
func icsType(method string) (string, error) {
	switch method {
	case "REPLY", "REQUEST", "CANCEL":
		return "text/calendar; method=" + method + "; charset=utf-8", nil
	}
	return "", fmt.Errorf("unsupported iTIP method %q", method)
}

// Addressee is one recipient of the email: its address, display name (may
// be empty) and how it is sealed.
type Addressee struct {
	Email, Name string
	Recipient   Recipient
}

// address is the bare address: no mailto: prefix, no surrounding space.
func (a Addressee) address() string {
	e := strings.TrimSpace(a.Email)
	if len(e) >= 7 && strings.EqualFold(e[:7], "mailto:") {
		e = e[7:]
	}
	return e
}

// checkAddressees refuses an empty list, an empty or malformed address and
// a duplicate (compared lowercased, mailto: stripped).
func checkAddressees(to []Addressee) error {
	if len(to) == 0 {
		return errors.New("no recipient")
	}
	seen := make(map[string]bool, len(to))
	for _, a := range to {
		e := a.address()
		if e == "" || strings.ContainsAny(e+a.Name, "\r\n") {
			return errors.New("an empty or malformed address")
		}
		k := strings.ToLower(e)
		if seen[k] {
			return fmt.Errorf("the recipient %s is listed twice", e)
		}
		seen[k] = true
	}
	return nil
}

// ErrAmbiguous means a call may have reached Proton without a usable
// answer (a 5xx, an unexpected 2xx, a transport failure once the request
// could have left): whether it took effect must be read back.
var ErrAmbiguous = errors.New("the mail call may have reached Proton")

// MailAvailable reports whether Proton lets the session use mail: GET
// /mail/v4/settings answers 200 (true) or 403 with code 9101, insufficient
// scope (false). Any other answer is an error.
func MailAvailable(ctx context.Context, c *api.Client) (bool, error) {
	err := c.Get(ctx, "/mail/v4/settings", nil, nil)
	var ae *api.Error
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &ae) && ae.Status == http.StatusForbidden && ae.Code == api.CodeInsufficientScope:
		return false, nil
	}
	return false, fmt.Errorf("asking whether Proton allows mail: %w", err)
}

// defaultRecipientLimit is the limit when the settings name none.
const defaultRecipientLimit = 100

// RecipientLimit is how many recipients one email may have, the mail
// setting RecipientLimit of GET /mail/v4/settings.
func RecipientLimit(ctx context.Context, c *api.Client) (int, error) {
	var out struct{ MailSettings struct{ RecipientLimit int } }
	if err := c.Get(ctx, "/mail/v4/settings", nil, &out); err != nil {
		return 0, fmt.Errorf("reading the recipient limit: %w", err)
	}
	if n := out.MailSettings.RecipientLimit; n > 0 {
		return n, nil
	}
	return defaultRecipientLimit, nil
}

// Recipient is how an email to one address is sealed: Scheme is
// InternalScheme (a Proton address), PGPMIMEScheme (an external address
// with a published key) or ClearScheme; Key is the key to encrypt to (nil
// for Clear).
type Recipient struct {
	Scheme   gpa.EncryptionScheme
	Key      *crypto.KeyRing
	Internal bool
}

// ErrUnreachable is what LookupRecipient wraps when no email can go to the
// address, however often it is tried: a Proton address without an active key,
// any address whose key does not parse, or one Proton refuses, a 4xx answer to
// the keys lookup. Five answers are not it,
// as they say something about the session or the moment, not the address:
// 401, 408, 429, 403 with code 9101 (no mail scope) and 9001 (human
// verification). A 5xx or a transport failure is never it either.
var ErrUnreachable = errors.New("Proton cannot send to this address") //nolint:staticcheck // ST1005: Proton is a proper noun

// LookupRecipient reads the keys of email (GET /core/v4/keys?Email=): an
// internal address is InternalScheme, an external one with an active key
// PGPMIMEScheme, any other ClearScheme. The person's contacts are not read
// (design §6.4: no address book).
func LookupRecipient(ctx context.Context, c *api.Client, email string) (Recipient, error) {
	if email == "" {
		return Recipient{}, errors.New("looking up a recipient: empty address")
	}
	var out struct {
		Keys          []gpa.PublicKey
		RecipientType gpa.RecipientType
	}
	if err := c.Get(ctx, "/core/v4/keys", url.Values{"Email": {email}}, &out); err != nil {
		var ae *api.Error
		if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 &&
			ae.Status != http.StatusUnauthorized && ae.Status != http.StatusRequestTimeout &&
			ae.Status != http.StatusTooManyRequests &&
			ae.Code != api.CodeHumanVerification &&
			(ae.Status != http.StatusForbidden || ae.Code != api.CodeInsufficientScope) {
			return Recipient{}, fmt.Errorf("looking up a recipient's keys: %w: %w", ErrUnreachable, err)
		}
		return Recipient{}, fmt.Errorf("looking up a recipient's keys: %w", err)
	}
	kr, err := encryptionKey(out.Keys)
	if err != nil {
		return Recipient{}, err
	}
	switch {
	case out.RecipientType == gpa.RecipientTypeInternal && kr == nil:
		return Recipient{}, fmt.Errorf("looking up a recipient's keys: %w: a Proton address without an active key", ErrUnreachable)
	case out.RecipientType == gpa.RecipientTypeInternal:
		return Recipient{Scheme: gpa.InternalScheme, Key: kr, Internal: true}, nil
	case kr != nil:
		return Recipient{Scheme: gpa.PGPMIMEScheme, Key: kr}, nil
	}
	return Recipient{Scheme: gpa.ClearScheme}, nil
}

// CanonicalEmails is Proton's canonical form of each address, by the
// address as given: the form a guest's token is computed from
// (AttendeeToken). For some providers it is more than the lowercased
// address: Gmail's has no dots. refused are the addresses Proton answers, one
// by one, that it has no form for: a retry would not give one. An address
// without any answer is an error, since a token from another form would lose
// the guest's answers.
func CanonicalEmails(ctx context.Context, c *api.Client, emails []string) (canonical map[string]string, refused []string, err error) {
	if len(emails) == 0 {
		return map[string]string{}, nil, nil
	}
	var out struct {
		Responses []struct {
			Email    string
			Response struct {
				Code           int
				CanonicalEmail string
			}
		}
	}
	if err := c.Get(ctx, "/core/v4/addresses/canonical", url.Values{"Emails[]": emails}, &out); err != nil {
		return nil, nil, fmt.Errorf("reading canonical addresses: %w", err)
	}
	got := map[string]string{}
	for _, r := range out.Responses {
		if r.Response.Code == api.CodeOK && r.Response.CanonicalEmail != "" {
			got[r.Email] = r.Response.CanonicalEmail
		} else if r.Response.Code != 0 && r.Response.Code != api.CodeOK {
			refused = append(refused, r.Email)
		}
	}
	for _, e := range emails {
		if got[e] == "" && !slices.Contains(refused, e) {
			return nil, nil, errors.New("reading canonical addresses: an address has none in the answer")
		}
	}
	return got, refused, nil
}

// encryptionKey is the first key that is active (Flags has
// KeyStateActive), alone in its ring; nil when there is none.
func encryptionKey(keys gpa.PublicKeys) (*crypto.KeyRing, error) {
	for _, k := range keys {
		if k.Flags&gpa.KeyStateActive == 0 {
			continue
		}
		key, err := crypto.NewKeyFromArmored(k.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("looking up a recipient's keys: %w: a key does not parse", ErrUnreachable)
		}
		kr, err := crypto.NewKeyRing(key)
		if err != nil {
			return nil, fmt.Errorf("looking up a recipient's keys: %w: %w", ErrUnreachable, err)
		}
		return kr, nil
	}
	return nil, nil
}

// Draft is a REPLY's draft: its ID, and once the ICS is attached the
// attachment's ID and session key (the send packages give the key to the
// recipient).
type Draft struct {
	ID     string
	attID  string
	attKey *crypto.SessionKey
}

// State is what a draft became.
type State int

// The states. The zero value is not one: a call that failed returns it.
const (
	StateDraft State = iota + 1 // still a draft: not sent
	StateSent                   // sent (flag Sent, or label Sent / All sent)
	StateGone                   // no such message (deleted)
)

func (s State) String() string {
	switch s {
	case StateDraft:
		return "draft"
	case StateSent:
		return "sent"
	case StateGone:
		return "gone"
	}
	return "unknown"
}

// draftBody is POST /mail/v4/messages's body: no ParentID and no Action
// (design §6.4: the first version does not link the invitation email).
type draftBody struct {
	Message gpa.DraftTemplate
}

// CreateDraft creates the email's draft from the address from to the
// addressees to (each in ToList, by its Name): one POST /mail/v4/messages, its text/plain body encrypted
// to and signed by from's key (kr: its unlocked keyring, first key used as
// go-proton-api does). No attachment yet (AttachICS). Errors: wrapping
// api.ErrNotSent when nothing left, an *api.Error for a refusal, wrapping
// ErrAmbiguous when a draft may have been created.
func CreateDraft(ctx context.Context, c *api.Client, from gpa.Address, kr *crypto.KeyRing, to []Addressee, m Message) (Draft, error) {
	if from.Email == "" || strings.ContainsAny(from.Email, "\r\n") {
		return Draft{}, notSent("creating the email's draft", errors.New("an empty or malformed address"))
	}
	if err := checkAddressees(to); err != nil {
		return Draft{}, notSent("creating the email's draft", err)
	}
	if _, err := icsType(m.Method); err != nil {
		return Draft{}, notSent("creating the email's draft", err)
	}
	key, err := firstKey(kr)
	if err != nil {
		return Draft{}, notSent("creating the email's draft", err)
	}
	enc, err := key.Encrypt(crypto.NewPlainMessageFromString(m.Body), key)
	if err != nil {
		return Draft{}, notSent("creating the email's draft", errors.New("encrypting the body"))
	}
	arm, err := enc.GetArmored()
	if err != nil {
		return Draft{}, notSent("creating the email's draft", errors.New("armoring the body"))
	}
	body := draftBody{Message: gpa.DraftTemplate{
		Subject: m.Subject,
		Sender:  &netmail.Address{Name: from.DisplayName, Address: from.Email},
		ToList:  toList(to),
		CCList:  []*netmail.Address{}, BCCList: []*netmail.Address{},
		Body: arm, MIMEType: textPlain,
	}}
	var out struct{ Message struct{ ID string } }
	if err := c.PostOnce(ctx, "/mail/v4/messages", body, &out); err != nil {
		return Draft{}, classify("creating the email's draft", err)
	}
	if out.Message.ID == "" {
		return Draft{}, fmt.Errorf("creating the email's draft: %w: the answer names no message", ErrAmbiguous)
	}
	return Draft{ID: out.Message.ID}, nil
}

// toList is the addressees as a draft's ToList.
func toList(to []Addressee) []*netmail.Address {
	out := make([]*netmail.Address, len(to))
	for i, a := range to {
		out[i] = &netmail.Address{Name: a.Name, Address: a.address()}
	}
	return out
}

// AttachICS attaches m.ICS to the draft d as invite.ics, text/calendar;
// method=m.Method; charset=utf-8: one multipart POST /mail/v4/attachments,
// signed and encrypted with kr's first key as go-proton-api's
// UploadAttachment does. It sets d's attachment key. Errors are
// CreateDraft's.
func AttachICS(ctx context.Context, c *api.Client, kr *crypto.KeyRing, d *Draft, m Message) error {
	if d == nil || d.ID == "" || len(m.ICS) == 0 {
		return notSent("attaching the calendar email's ICS", errors.New("no draft or no ICS"))
	}
	typ, err := icsType(m.Method)
	if err != nil {
		return notSent("attaching the calendar email's ICS", err)
	}
	key, err := firstKey(kr)
	if err != nil {
		return notSent("attaching the calendar email's ICS", err)
	}
	a, err := sealICS(key, m.ICS)
	if err != nil {
		return notSent("attaching the calendar email's ICS", err)
	}
	var out struct{ Attachment struct{ ID string } }
	err = c.PostMultipartOnce(ctx, "/mail/v4/attachments", map[string]string{
		"MessageID": d.ID, "Filename": icsName, "MIMEType": typ,
		"Disposition": string(gpa.AttachmentDisposition), "ContentID": "",
	}, []api.FilePart{
		{Field: "KeyPackets", Name: "blob", Data: a.keyPacket},
		{Field: "DataPacket", Name: "blob", Data: a.dataPacket},
		{Field: "Signature", Name: "blob", Data: a.signature},
	}, &out)
	if err != nil {
		return classify("attaching the calendar email's ICS", err)
	}
	if out.Attachment.ID == "" {
		return fmt.Errorf("attaching the calendar email's ICS: %w: the answer names no attachment", ErrAmbiguous)
	}
	d.attID, d.attKey = out.Attachment.ID, a.key
	return nil
}

// sealedICS is the ICS encrypted as an attachment: its key packet (to the
// sender's key), data packet, detached signature, and session key.
type sealedICS struct {
	keyPacket, dataPacket, signature []byte
	key                              *crypto.SessionKey
}

func sealICS(key *crypto.KeyRing, ics []byte) (sealedICS, error) {
	sig, err := key.SignDetached(crypto.NewPlainMessage(ics))
	if err != nil {
		return sealedICS{}, errors.New("signing the ICS")
	}
	enc, err := key.EncryptAttachment(crypto.NewPlainMessage(ics), icsName)
	if err != nil {
		return sealedICS{}, errors.New("encrypting the ICS")
	}
	sk, err := key.DecryptSessionKey(enc.KeyPacket)
	if err != nil {
		return sealedICS{}, errors.New("reading the ICS's session key")
	}
	return sealedICS{keyPacket: enc.KeyPacket, dataPacket: enc.DataPacket, signature: sig.GetBinary(), key: sk}, nil
}

// wireMessage is what pcb reads of a message: no content.
type wireMessage struct {
	ID          string
	Flags       int64
	LabelIDs    []string
	Attachments []struct{ ID, Name, MIMEType, KeyPackets string }
}

// readMessage reads one message; gone reports a 404 or 422/2501.
func readMessage(ctx context.Context, c *api.Client, id string) (wireMessage, bool, error) {
	if id == "" {
		return wireMessage{}, false, errors.New("reading a draft: empty ID")
	}
	var out struct{ Message wireMessage }
	err := c.Get(ctx, "/mail/v4/messages/"+url.PathEscape(id), nil, &out)
	var ae *api.Error
	if errors.As(err, &ae) && (ae.Status == http.StatusNotFound || (ae.Status == http.StatusUnprocessableEntity && ae.Code == api.CodeNotFound)) {
		return wireMessage{}, true, nil
	}
	if err != nil {
		return wireMessage{}, false, fmt.Errorf("reading a draft: %w", err)
	}
	return out.Message, false, nil
}

func stateOf(m wireMessage) State {
	if m.Flags&int64(gpa.MessageFlagSent) != 0 || slices.Contains(m.LabelIDs, gpa.SentLabel) || slices.Contains(m.LabelIDs, gpa.AllSentLabel) {
		return StateSent
	}
	return StateDraft
}

// DraftState reads GET /mail/v4/messages/{id}: StateSent when the message
// has the Sent flag or the Sent or All sent label, StateGone on a 404 or
// 422/2501, StateDraft otherwise. Any other failure is an error (and the
// state unknown).
func DraftState(ctx context.Context, c *api.Client, draftID string) (State, error) {
	m, gone, err := readMessage(ctx, c, draftID)
	switch {
	case err != nil:
		return 0, err
	case gone:
		return StateGone, nil
	}
	return stateOf(m), nil
}

// ErrDraftUnread: Proton gave no usable answer to the read of a draft. It
// says nothing about the draft, which a later read may show.
var ErrDraftUnread = errors.New("the draft could not be read")

// LoadDraft reads a draft back (after a restart): its state and, when the
// ICS is attached, the attachment's key, opened with kr. A gone draft is
// returned with StateGone and no error, a sent one with StateSent and no
// error before its attachment is looked at: what left is never taken for a
// draft to abandon. A read that failed wraps ErrDraftUnread; any other
// error is the draft's own (its ICS's key does not open).
func LoadDraft(ctx context.Context, c *api.Client, kr *crypto.KeyRing, draftID string) (Draft, State, error) {
	m, gone, err := readMessage(ctx, c, draftID)
	switch {
	case err != nil:
		return Draft{}, 0, fmt.Errorf("%w: %w", ErrDraftUnread, err)
	case gone:
		return Draft{ID: draftID}, StateGone, nil
	case stateOf(m) == StateSent:
		return Draft{ID: draftID}, StateSent, nil
	}
	d := Draft{ID: draftID}
	for _, a := range m.Attachments {
		if a.Name != icsName || !strings.HasPrefix(strings.ToLower(a.MIMEType), "text/calendar") {
			continue
		}
		kp, err := base64.StdEncoding.DecodeString(a.KeyPackets)
		if err != nil {
			return Draft{}, 0, errors.New("reading a draft: the ICS's key packet is not base64")
		}
		if kr == nil {
			return Draft{}, 0, errors.New("reading a draft: no keyring")
		}
		sk, err := kr.DecryptSessionKey(kp)
		if err != nil {
			return Draft{}, 0, errors.New("reading a draft: the ICS's key does not open with the address key")
		}
		d.attID, d.attKey = a.ID, sk
		break
	}
	return d, StateDraft, nil
}

// SendDraft sends the draft d to the addressees to, each sealed as its
// Recipient says: one text package (body, and the ICS's key) for the
// Internal and Clear ones, one PGP/MIME package (body and ICS as one MIME
// entity) for the PGP/MIME ones. One POST
// /mail/v4/messages/{id}, never retried. Errors: wrapping api.ErrNotSent
// when nothing left (the ICS not attached for a text package included), an
// *api.Error for a refusal, wrapping ErrAmbiguous when it may have been sent.
func SendDraft(ctx context.Context, c *api.Client, d Draft, kr *crypto.KeyRing, to []Addressee, m Message) error {
	if d.ID == "" {
		return notSent("sending the calendar email", errors.New("no draft"))
	}
	var atts map[string]*crypto.SessionKey
	if slices.ContainsFunc(to, func(a Addressee) bool { return a.Recipient.Scheme != gpa.PGPMIMEScheme }) {
		if d.attKey == nil || d.attID == "" {
			return notSent("sending the calendar email", errors.New("the ICS is not attached"))
		}
		atts = map[string]*crypto.SessionKey{d.attID: d.attKey}
	}
	req, err := packages(kr, to, m, atts)
	if err != nil {
		return notSent("sending the calendar email", err)
	}
	if err := c.PostOnce(ctx, "/mail/v4/messages/"+url.PathEscape(d.ID), req, nil); err != nil {
		return classify("sending the calendar email", err)
	}
	return nil
}

// directAttachment is an attachment of a send/direct message (base64).
type directAttachment struct {
	Filename, MIMEType              string
	Contents, KeyPackets, Signature string
}

// directMessage is send/direct's Message: a draft template with its
// attachments.
type directMessage struct {
	gpa.DraftTemplate
	Attachments []directAttachment
}

// directBody is POST /mail/v4/messages/send/direct's body, in the
// research's shape (2026-12-08 §Q1 table: {Message, ParentID, Action,
// AttachmentKeys, AutoSaveContacts, Packages}; no ParentID here, as for a
// draft). The attachment's fields, AttachmentKeys as its session keys in
// order and the packages naming it by index are assumptions E21 checks.
type directBody struct {
	Message          directMessage
	AttachmentKeys   []*gpa.SessionKey
	AutoSaveContacts int
	Packages         []*gpa.MessagePackage
}

// SendDirect sends the REPLY without a draft: one POST
// /mail/v4/messages/send/direct, never retried. Its one user is pcb-lab's
// RSVP probe (--transport direct); pcb sends through drafts. Errors are
// SendDraft's.
func SendDirect(ctx context.Context, c *api.Client, from gpa.Address, kr *crypto.KeyRing, to string, r Recipient, m Message) error {
	if from.Email == "" || to == "" || len(m.ICS) == 0 || strings.ContainsAny(from.Email+to, "\r\n") {
		return notSent("sending the calendar email", errors.New("an empty or malformed address, or no ICS"))
	}
	typ, err := icsType(m.Method)
	if err != nil {
		return notSent("sending the calendar email", err)
	}
	key, err := firstKey(kr)
	if err != nil {
		return notSent("sending the calendar email", err)
	}
	enc, err := key.Encrypt(crypto.NewPlainMessageFromString(m.Body), key)
	if err != nil {
		return notSent("sending the calendar email", errors.New("encrypting the body"))
	}
	arm, err := enc.GetArmored()
	if err != nil {
		return notSent("sending the calendar email", errors.New("armoring the body"))
	}
	a, err := sealICS(key, m.ICS)
	if err != nil {
		return notSent("sending the calendar email", err)
	}
	var atts map[string]*crypto.SessionKey
	if r.Scheme != gpa.PGPMIMEScheme {
		atts = map[string]*crypto.SessionKey{"0": a.key}
	}
	req, err := packages(kr, []Addressee{{Email: to, Recipient: r}}, m, atts)
	if err != nil {
		return notSent("sending the calendar email", err)
	}
	b64 := base64.StdEncoding.EncodeToString
	body := directBody{
		Message: directMessage{
			DraftTemplate: gpa.DraftTemplate{
				Subject: m.Subject,
				Sender:  &netmail.Address{Name: from.DisplayName, Address: from.Email},
				ToList:  []*netmail.Address{{Address: to}},
				CCList:  []*netmail.Address{}, BCCList: []*netmail.Address{},
				Body: arm, MIMEType: textPlain,
			},
			Attachments: []directAttachment{{
				Filename: icsName, MIMEType: typ,
				Contents: b64(a.dataPacket), KeyPackets: b64(a.keyPacket), Signature: b64(a.signature),
			}},
		},
		AttachmentKeys: []*gpa.SessionKey{{Key: a.key.GetBase64Key(), Algorithm: a.key.Algo}},
		Packages:       req.Packages,
	}
	if err := c.PostOnce(ctx, "/mail/v4/messages/send/direct", body, nil); err != nil {
		return classify("sending the calendar email", err)
	}
	return nil
}

// packages builds the packages that send m to to: one text package with
// go-proton-api's AddTextPackage for the Internal addressees (encrypted to
// their key with a detached signature) and the Clear ones (the session keys
// in clear, unsigned), each with its own SendPreferences, then one
// AddMIMEPackage for the PGP/MIME ones (body and ICS as one multipart/mixed
// entity, encrypted to their key, signed). atts are the attachments'
// session keys by the name the packages give them.
func packages(kr *crypto.KeyRing, to []Addressee, m Message, atts map[string]*crypto.SessionKey) (*gpa.SendDraftReq, error) {
	if err := checkAddressees(to); err != nil {
		return nil, err
	}
	typ, err := icsType(m.Method)
	if err != nil {
		return nil, err
	}
	key, err := firstKey(kr)
	if err != nil {
		return nil, err
	}
	text, mimes := map[string]gpa.SendPreferences{}, map[string]gpa.SendPreferences{}
	for _, a := range to {
		r, e := a.Recipient, a.address()
		switch r.Scheme {
		case gpa.InternalScheme:
			if r.Key == nil {
				return nil, errors.New("no key for the Proton recipient")
			}
			text[e] = gpa.SendPreferences{
				Encrypt: true, PubKey: r.Key, SignatureType: gpa.DetachedSignature,
				EncryptionScheme: gpa.InternalScheme, MIMEType: textPlain,
			}
		case gpa.ClearScheme:
			text[e] = gpa.SendPreferences{
				SignatureType: gpa.NoSignature, EncryptionScheme: gpa.ClearScheme, MIMEType: textPlain,
			}
		case gpa.PGPMIMEScheme:
			if r.Key == nil {
				return nil, errors.New("no key for the PGP recipient")
			}
			mimes[e] = gpa.SendPreferences{
				Encrypt: true, PubKey: r.Key, SignatureType: gpa.DetachedSignature,
				EncryptionScheme: gpa.PGPMIMEScheme, MIMEType: multipartMixed,
			}
		default:
			return nil, fmt.Errorf("unsupported encryption scheme %d", r.Scheme)
		}
	}
	req := &gpa.SendDraftReq{}
	if len(text) > 0 {
		if err := req.AddTextPackage(key, m.Body, textPlain, text, atts); err != nil {
			return nil, errors.New("building the send package")
		}
	}
	if len(mimes) > 0 {
		entity, err := replyMIME(m, typ)
		if err != nil {
			return nil, err
		}
		if err := req.AddMIMEPackage(key, entity, mimes); err != nil {
			return nil, errors.New("building the send package")
		}
	}
	return req, nil
}

// replyMIME is the email as one MIME entity, for a PGP/MIME package: a
// multipart/mixed of the text body (quoted-printable) and invite.ics
// (base64).
func replyMIME(m Message, typ string) (string, error) {
	var parts bytes.Buffer
	w := multipart.NewWriter(&parts)
	h := textproto.MIMEHeader{}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	p, err := w.CreatePart(h)
	if err != nil {
		return "", err
	}
	qp := quotedprintable.NewWriter(p)
	if _, err := qp.Write([]byte(m.Body)); err != nil {
		return "", err
	}
	if err := qp.Close(); err != nil {
		return "", err
	}
	h = textproto.MIMEHeader{}
	h.Set("Content-Type", typ+"; name=\""+icsName+"\"")
	h.Set("Content-Transfer-Encoding", "base64")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": icsName}))
	if p, err = w.CreatePart(h); err != nil {
		return "", err
	}
	enc := base64.StdEncoding.EncodeToString(m.ICS)
	for len(enc) > 76 {
		if _, err := p.Write([]byte(enc[:76] + "\r\n")); err != nil {
			return "", err
		}
		enc = enc[76:]
	}
	if _, err := p.Write([]byte(enc + "\r\n")); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return "Content-Type: " + mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": w.Boundary()}) +
		"\r\n\r\n" + parts.String(), nil
}

// deleteBody is PUT /mail/v4/messages/delete's body.
type deleteBody struct {
	IDs []string
}

// DeleteDraft deletes the draft draftID, and nothing else: PUT
// /mail/v4/messages/delete {"IDs":[draftID]}, never retried. A per-ID
// answer other than success or "does not exist" is an error. Errors are
// CreateDraft's.
func DeleteDraft(ctx context.Context, c *api.Client, draftID string) error {
	if draftID == "" {
		return notSent("deleting the email's draft", errors.New("empty ID"))
	}
	var out struct {
		Responses []struct {
			ID       string
			Response struct {
				Code  int
				Error string
			}
		}
	}
	if err := c.PutOnce(ctx, "/mail/v4/messages/delete", deleteBody{IDs: []string{draftID}}, &out); err != nil {
		return classify("deleting the email's draft", err)
	}
	for _, r := range out.Responses {
		if r.ID == draftID && r.Response.Code != api.CodeOK && r.Response.Code != api.CodeNotFound {
			return fmt.Errorf("deleting the email's draft: Proton code %d", r.Response.Code)
		}
	}
	return nil
}

// firstKey is kr's first key alone, the one go-proton-api seals with.
func firstKey(kr *crypto.KeyRing) (*crypto.KeyRing, error) {
	if kr == nil {
		return nil, errors.New("no address keyring")
	}
	k, err := kr.FirstKey()
	if err != nil {
		return nil, errors.New("the address keyring has no key")
	}
	return k, nil
}

// notSent is a failure before anything left: errors.Is(err, api.ErrNotSent).
func notSent(what string, err error) error {
	return fmt.Errorf("%s: %w: %w", what, err, api.ErrNotSent)
}

// classify wraps a failed single-shot call: ErrAmbiguous when it may have
// taken effect (api.MayHaveApplied, the rule of events' writes too), else
// the error as it is.
func classify(what string, err error) error {
	if api.MayHaveApplied(err) {
		return fmt.Errorf("%s: %w: %w", what, ErrAmbiguous, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}
