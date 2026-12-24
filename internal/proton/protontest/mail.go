package protontest

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"slices"
	"strconv"
	"strings"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// The fake's mail: the backend (go-proton-api's server) keeps drafts,
// attachments and the Sent label; the fake adds what pcb's answer code needs
// around it. Each send is opened as its recipient would open it, so a test
// reads what would leave (SentMail).
//
// Shapes the fake encodes that are not measured live (E21 checks them):
//   - /core/v4/keys for an external address with a key (SetRecipientKey):
//     RecipientType 2 and that key in Keys, Flags 3;
//   - /core/v4/keys for an address given to SetUnreachable answers 422/2001
//     (Proton's real answer for an address that does not exist is unknown:
//     neither go-proton-api nor the WebClients name one; E24a measures it);
//   - a second send of a draft already sent is refused 422/2001;
//   - GET /mail/v4/messages/{id} of a message that does not exist answers
//     422/2501 (the backend says 422/2001);
//   - POST /mail/v4/messages/send/direct takes {Message, AttachmentKeys,
//     AutoSaveContacts, Packages}: Message is a draft template with its
//     Attachments [{Filename, MIMEType, Contents, KeyPackets, Signature}]
//     (base64), AttachmentKeys their session keys in that order, and the
//     packages name an attachment by its index ("0") where a draft's name
//     it by ID. It answers {Sent: {ID, Subject}}.

// SentMail is one email the fake let leave: by a draft's send (DraftID) or
// send/direct (Direct). From and To are the addresses, FromName the sender's
// display name as pcb wrote it, Schemes the package
// type of each recipient (gpa.EncryptionScheme), Subject the draft's or the
// direct message's; Body and ICS are the text and calendar part a recipient
// decrypts (ICS is empty when the package gives no key to the attachment):
// those of the first recipient, as Opened[lowercased address] has each
// recipient's own. ICSType is the attachment's MIME type, as the draft's
// attachment or the MIME part names it.
type SentMail struct {
	DraftID  string
	Direct   bool
	From     string
	FromName string
	To       []string
	Schemes  map[string]int
	Subject  string
	Body     string
	ICS      string
	ICSType  string
	Opened   map[string]Opened
}

// Opened is what one recipient decrypts of an email.
type Opened struct{ Body, ICS string }

// mailState is the fake's mail, under Fake.mu.
type mailState struct {
	deny       bool
	recipients map[string]*crypto.Key // lowercased email → its key (SetRecipientKey)
	gone       map[string]bool        // lowercased emails /core/v4/keys refuses (SetUnreachable)
	canonCodes map[string]int         // lowercased email → its canonical answer's code (SetCanonicalCode)
	sent       []SentMail
	forwarded  map[string][]*forwardedRec // username → forwarded emails (AddForwarded)
	total      *int                       // the forwarded list's Total when set (SetForwardedTotal)
	repeatPage bool                       // the forwarded list ignores Page (RepeatForwardedPage)
}

// SentMail returns every email sent so far, in order: a copy.
func (f *Fake) SentMail() []SentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]SentMail, len(f.mail.sent))
	for i, m := range f.mail.sent {
		m.To = slices.Clone(m.To)
		s := make(map[string]int, len(m.Schemes))
		for k, v := range m.Schemes {
			s[k] = v
		}
		m.Schemes = s
		o := make(map[string]Opened, len(m.Opened))
		for k, v := range m.Opened {
			o[k] = v
		}
		m.Opened = o
		out[i] = m
	}
	return out
}

// DenyMail makes every /mail/ route answer 403/9101 (the session has no
// mail scope) while on.
func (f *Fake) DenyMail(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mail.deny = on
}

// SetRecipientKey makes /core/v4/keys serve key for the external address
// email (a PGP recipient, as a WKD key reads). Give a private, unlocked key
// for SentMail to open what is sent to it; its public part is served.
func (f *Fake) SetRecipientKey(email string, key *crypto.Key) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mail.recipients == nil {
		f.mail.recipients = map[string]*crypto.Key{}
	}
	f.mail.recipients[strings.ToLower(email)] = key
}

// SetUnreachable makes /core/v4/keys answer 422/2001 for email, as for an
// address Proton cannot send to.
func (f *Fake) SetUnreachable(email string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mail.gone == nil {
		f.mail.gone = map[string]bool{}
	}
	f.mail.gone[strings.ToLower(email)] = true
}

// SetCanonicalCode makes /core/v4/addresses/canonical answer code for email
// alone, the call's other addresses as usual; 0 leaves email out of the answer.
// Which code Proton gives an address it refuses is not measured live.
func (f *Fake) SetCanonicalCode(email string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mail.canonCodes == nil {
		f.mail.canonCodes = map[string]int{}
	}
	f.mail.canonCodes[strings.ToLower(email)] = code
}

// serveMail answers the /mail/ routes and GET /core/v4/keys.
func (f *Fake) serveMail(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	deny := f.mail.deny
	f.mu.Unlock()
	route := r.Method + " " + r.URL.Path
	switch {
	case deny && strings.HasPrefix(r.URL.Path, "/mail/"):
		reply(w, http.StatusForbidden, 9101, "Access token does not have sufficient scope")
	case route == "GET /core/v4/keys":
		f.serveKeys(w, r)
	case route == "GET /core/v4/addresses/canonical":
		f.serveCanonical(w, r)
	case route == "GET /mail/v4/messages":
		f.serveForwardedList(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/mail/v4/messages/") &&
		!strings.Contains(strings.TrimPrefix(r.URL.Path, "/mail/v4/messages/"), "/"):
		f.serveForwarded(w, r, strings.TrimPrefix(r.URL.Path, "/mail/v4/messages/"), false)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/mail/v4/attachments/") &&
		!strings.Contains(strings.TrimPrefix(r.URL.Path, "/mail/v4/attachments/"), "/"):
		f.serveForwarded(w, r, strings.TrimPrefix(r.URL.Path, "/mail/v4/attachments/"), true)
	case route == "POST /mail/v4/messages/send/direct":
		f.serveSendDirect(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/mail/v4/messages/") &&
		!strings.Contains(strings.TrimPrefix(r.URL.Path, "/mail/v4/messages/"), "/"):
		f.serveSendDraft(w, r, strings.TrimPrefix(r.URL.Path, "/mail/v4/messages/"))
	default:
		f.proxy.ServeHTTP(w, r)
	}
}

// serveKeys serves a SetRecipientKey address as an external one with that
// key; any other goes to the backend (its users' addresses are internal,
// the rest external without a key).
func (f *Fake) serveKeys(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	email := strings.ToLower(r.URL.Query().Get("Email"))
	key, gone := f.mail.recipients[email], f.mail.gone[email]
	f.mu.Unlock()
	if gone {
		if _, ok := f.whoami(r); !ok {
			reply(w, http.StatusUnauthorized, http.StatusUnauthorized, "Invalid access token")
			return
		}
		reply(w, http.StatusUnprocessableEntity, codeInvalid, "Email address does not exist")
		return
	}
	if key == nil {
		f.proxy.ServeHTTP(w, r)
		return
	}
	if _, ok := f.whoami(r); !ok {
		reply(w, http.StatusUnauthorized, http.StatusUnauthorized, "Invalid access token")
		return
	}
	pub, err := key.GetArmoredPublicKey()
	if err != nil {
		f.t.Errorf("protontest: recipient key: %v", err)
		reply(w, http.StatusInternalServerError, 0, "fake: cannot serve the recipient key")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"Code": codeOK, "RecipientType": gpa.RecipientTypeExternal,
		"Keys": []any{map[string]any{"Flags": gpa.KeyStateTrusted | gpa.KeyStateActive, "PublicKey": pub}},
	})
}

// fixMailResponse gives Proton's code to a message the backend does not
// know (it answers 422/2001): 422/2501. It reports whether it set the body.
func fixMailResponse(resp *http.Response) (bool, error) {
	req := resp.Request
	rest, ok := strings.CutPrefix(req.URL.Path, "/mail/v4/messages/")
	if req.Method != http.MethodGet || !ok || rest == "" || strings.Contains(rest, "/") ||
		resp.StatusCode != http.StatusUnprocessableEntity {
		return false, nil
	}
	return true, setBody(resp, http.StatusUnprocessableEntity, errBody(codeGone, "Message does not exist"))
}

// draftMessage is what the fake reads of a draft through the backend.
type draftMessage struct {
	ID          string
	Subject     string
	Flags       int64
	Sender      *netmail.Address
	ToList      []*netmail.Address
	Attachments []struct{ ID, Name, MIMEType string }
}

// serveSendDraft taps POST /mail/v4/messages/{id}: it opens the packages
// as their recipients would, hands the request to the backend, which marks
// the draft sent (and delivers to its own users), then records the email,
// all before it answers. A draft that does not exist answers 422/2501, one
// already sent 422/2001, packages that do not open 422/2001; none is
// recorded.
func (f *Fake) serveSendDraft(w http.ResponseWriter, r *http.Request, id string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: cannot read the body")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var req gpa.SendDraftReq
	if err := json.Unmarshal(body, &req); err != nil || len(req.Packages) == 0 {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: the send body is {Packages}")
		return
	}
	hdr := http.Header{"x-pm-uid": {r.Header.Get("x-pm-uid")}, "Authorization": {r.Header.Get("Authorization")}}
	var got struct{ Message draftMessage }
	status, err := f.backendCall(http.MethodGet, "/mail/v4/messages/"+id, hdr, nil, &got)
	switch {
	case err != nil:
		reply(w, http.StatusInternalServerError, 0, "fake: cannot read the draft")
		return
	case status == http.StatusUnauthorized:
		reply(w, http.StatusUnauthorized, http.StatusUnauthorized, "Invalid access token")
		return
	case status != http.StatusOK:
		reply(w, http.StatusUnprocessableEntity, codeGone, "Message does not exist")
		return
	case got.Message.Flags&int64(gpa.MessageFlagSent) != 0:
		reply(w, http.StatusUnprocessableEntity, codeInvalid, "fake: the message was already sent")
		return
	}
	var atts []sentAttachment
	for _, a := range got.Message.Attachments {
		data, err := f.backendRaw("/mail/v4/attachments/"+a.ID, hdr)
		if err != nil {
			reply(w, http.StatusInternalServerError, 0, "fake: cannot read an attachment")
			return
		}
		atts = append(atts, sentAttachment{ref: a.ID, mimeType: a.MIMEType, data: data})
	}
	m, err := f.openPackages(req.Packages, atts)
	if err != nil {
		reply(w, http.StatusUnprocessableEntity, codeInvalid, "fake: "+err.Error())
		return
	}
	m.DraftID, m.Subject = id, got.Message.Subject
	if got.Message.Sender != nil {
		m.From, m.FromName = got.Message.Sender.Address, got.Message.Sender.Name
	}
	for _, a := range got.Message.ToList {
		m.To = append(m.To, a.Address)
	}
	m.firstRecipient()
	res := httptest.NewRecorder()
	f.proxy.ServeHTTP(res, r)
	if res.Code == http.StatusOK {
		f.mu.Lock()
		f.mail.sent = append(f.mail.sent, m)
		f.mu.Unlock()
	}
	maps.Copy(w.Header(), res.Header())
	w.WriteHeader(res.Code)
	_, _ = w.Write(res.Body.Bytes())
}

// directBody is POST /mail/v4/messages/send/direct's body as the fake reads it.
type directBody struct {
	Message struct {
		Subject     string
		Sender      *netmail.Address
		ToList      []*netmail.Address
		Body        string
		MIMEType    string
		Attachments []struct{ Filename, MIMEType, Contents, KeyPackets, Signature string }
	}
	AttachmentKeys   []*gpa.SessionKey
	AutoSaveContacts *int
	Packages         []*gpa.MessagePackage
}

// serveSendDirect answers send/direct: it opens and records the email,
// keeps no copy in the backend and answers {Sent: {ID, Subject}}.
func (f *Fake) serveSendDirect(w http.ResponseWriter, r *http.Request) {
	if _, ok := f.whoami(r); !ok {
		reply(w, http.StatusUnauthorized, http.StatusUnauthorized, "Invalid access token")
		return
	}
	var req directBody
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Message.Sender == nil || len(req.Message.ToList) == 0 ||
		len(req.Packages) == 0 || req.Message.Body == "" || req.AutoSaveContacts == nil {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: the body is {Message, AttachmentKeys, AutoSaveContacts, Packages}")
		return
	}
	if len(req.AttachmentKeys) != len(req.Message.Attachments) {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: one AttachmentKeys entry per attachment")
		return
	}
	var atts []sentAttachment
	for i, a := range req.Message.Attachments {
		data, err := base64.StdEncoding.DecodeString(a.Contents)
		if err != nil {
			reply(w, http.StatusBadRequest, codeInvalid, "fake: an attachment's Contents is not base64")
			return
		}
		atts = append(atts, sentAttachment{ref: strconv.Itoa(i), mimeType: a.MIMEType, data: data})
	}
	m, err := f.openPackages(req.Packages, atts)
	if err != nil {
		reply(w, http.StatusUnprocessableEntity, codeInvalid, "fake: "+err.Error())
		return
	}
	m.Direct, m.Subject = true, req.Message.Subject
	m.From, m.FromName = req.Message.Sender.Address, req.Message.Sender.Name
	for _, a := range req.Message.ToList {
		m.To = append(m.To, a.Address)
	}
	m.firstRecipient()
	f.mu.Lock()
	f.mail.sent = append(f.mail.sent, m)
	f.mu.Unlock()
	id := "direct" + hex.EncodeToString(random(f.t, 8))
	writeJSON(w, http.StatusOK, map[string]any{"Code": codeOK, "Sent": map[string]any{"ID": id, "Subject": m.Subject}})
}

// sentAttachment is an attachment of a send: how the packages name it (its
// ID, or its index for send/direct), its MIME type and its data packet.
type sentAttachment struct {
	ref, mimeType string
	data          []byte
}

// firstRecipient makes Body and ICS those the first recipient of To opens
// (the first package's, when it is not among those the fake could open).
func (m *SentMail) firstRecipient() {
	if len(m.To) == 0 {
		return
	}
	if o, ok := m.Opened[strings.ToLower(m.To[0])]; ok {
		m.Body, m.ICS = o.Body, o.ICS
	}
}

// openPackages opens the packages as their recipients would: the body
// session key from BodyKey (clear) or a recipient's BodyKeyPacket, opened
// with the keys the fake holds (its users' addresses and the private keys
// of SetRecipientKey). Each recipient the fake can open for gets its entry
// in Opened (a MIME package gives its text and calendar parts, a text
// package its body and the calendar attachment the package gives a key
// to); a package none of whose recipients opens is an error. Body and ICS
// are the first package's first recipient's until firstRecipient chooses.
func (f *Fake) openPackages(pkgs []*gpa.MessagePackage, atts []sentAttachment) (SentMail, error) {
	m := SentMail{Schemes: map[string]int{}, Opened: map[string]Opened{}}
	for i, p := range pkgs {
		if p == nil || len(p.Addresses) == 0 {
			return m, errors.New("a package without recipients")
		}
		for addr, rcp := range p.Addresses {
			if rcp == nil || rcp.Type == 0 {
				return m, errors.New("a recipient without a type")
			}
			m.Schemes[addr] = int(rcp.Type)
		}
		data, err := base64.StdEncoding.DecodeString(p.Body)
		if err != nil {
			return m, errors.New("the body is not base64")
		}
		var opened int
		for _, addr := range slices.Sorted(maps.Keys(p.Addresses)) {
			rcp := p.Addresses[addr]
			sk, err := f.partKey(addr, rcp, p.BodyKey, rcp.BodyKeyPacket)
			if err != nil {
				return m, fmt.Errorf("the body key: %w", err)
			}
			if sk == nil {
				return m, fmt.Errorf("no body key for %s", addr)
			}
			plain, err := sk.Decrypt(data)
			if err != nil {
				return m, errors.New("the body does not decrypt with its key")
			}
			var o Opened
			var typ string
			if strings.HasPrefix(string(p.MIMEType), "multipart/") {
				if o.Body, o.ICS, typ, err = mimeParts(plain.GetBinary()); err != nil {
					return m, err
				}
			} else if o.Body, o.ICS, typ, err = f.textParts(plain.GetBinary(), addr, p, atts); err != nil {
				return m, err
			}
			m.Opened[strings.ToLower(addr)] = o
			if typ != "" && m.ICSType == "" {
				m.ICSType = typ
			}
			opened++
			if i == 0 && opened == 1 {
				m.Body, m.ICS = o.Body, o.ICS
			}
		}
	}
	return m, nil
}

// textParts is a text package's body and, when the package gives the
// recipient a key to the calendar attachment, that attachment's text and
// MIME type.
func (f *Fake) textParts(plain []byte, addr string, p *gpa.MessagePackage, atts []sentAttachment) (body, ics, typ string, err error) {
	body = string(plain)
	for _, a := range atts {
		if !strings.HasPrefix(strings.ToLower(a.mimeType), "text/calendar") {
			continue
		}
		rcp := p.Addresses[addr]
		ak, kerr := f.partKey(addr, rcp, p.AttachmentKeys[a.ref], rcp.AttachmentKeyPackets[a.ref])
		if kerr != nil {
			return "", "", "", kerr
		}
		if ak == nil {
			continue // the recipient gets no key to it: no ICS
		}
		text, derr := ak.Decrypt(a.data)
		if derr != nil {
			return "", "", "", errors.New("an attachment does not decrypt with its key")
		}
		ics, typ = string(text.GetBinary()), a.mimeType
	}
	return body, ics, typ, nil
}

// partKey is the session key addr opens a package's part with. A Clear
// recipient has the package's clear key. An encrypted one (Internal, PGP/MIME)
// never uses it: it opens its own key packet (empty: no key to the part,
// nil, nil) with the keys that are its own (addressRings), and a packet
// they do not open is an error.
func (f *Fake) partKey(addr string, rcp *gpa.MessageRecipient, clear *gpa.SessionKey, packet string) (*crypto.SessionKey, error) {
	if rcp.Type != gpa.InternalScheme && rcp.Type != gpa.PGPMIMEScheme {
		if clear == nil {
			return nil, nil
		}
		k, err := base64.StdEncoding.DecodeString(clear.Key)
		if err != nil || clear.Algorithm == "" {
			return nil, errors.New("a clear session key that does not decode")
		}
		return crypto.NewSessionKeyFromToken(k, clear.Algorithm), nil
	}
	if packet == "" {
		return nil, nil
	}
	kp, err := base64.StdEncoding.DecodeString(packet)
	if err != nil || len(kp) == 0 {
		return nil, fmt.Errorf("the key packet of %s does not decode", addr)
	}
	rings, err := f.addressRings(addr)
	if err != nil {
		return nil, err
	}
	for _, kr := range rings {
		if sk, err := kr.DecryptSessionKey(kp); err == nil {
			return sk, nil
		}
	}
	return nil, fmt.Errorf("the key packet of %s does not open with its keys", addr)
}

// addressRings are the private keys the fake holds for addr: the one
// SetRecipientKey gave it (when private and unlocked), else, for an address
// of its users, their address keys. No other address's key opens it.
func (f *Fake) addressRings(addr string) ([]*crypto.KeyRing, error) {
	f.mu.Lock()
	k := f.mail.recipients[strings.ToLower(addr)]
	f.mu.Unlock()
	if k != nil {
		if !k.IsPrivate() {
			return nil, nil
		}
		unlocked, err := k.IsUnlocked()
		if err != nil {
			return nil, err
		}
		if !unlocked {
			return nil, nil
		}
		kr, err := crypto.NewKeyRing(k)
		if err != nil {
			return nil, err
		}
		return []*crypto.KeyRing{kr}, nil
	}
	s, err := signer()
	if err != nil {
		return nil, err
	}
	o, err := otherSigner()
	if err != nil {
		return nil, err
	}
	return []*crypto.KeyRing{s, o}, nil
}

// mimeParts reads a multipart MIME entity: its text/plain part and its
// text/calendar part, transfer encoding undone.
func mimeParts(entity []byte) (body, ics, icsType string, err error) {
	msg, err := netmail.ReadMessage(bytes.NewReader(entity))
	if err != nil {
		return "", "", "", errors.New("the MIME body does not parse")
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mt, "multipart/") {
		return "", "", "", errors.New("the MIME body is not multipart")
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return body, ics, icsType, nil
		}
		if err != nil {
			return "", "", "", errors.New("a MIME part does not parse")
		}
		data, err := io.ReadAll(p) // quoted-printable is undone by the reader
		if err != nil {
			return "", "", "", errors.New("a MIME part does not read")
		}
		if strings.EqualFold(p.Header.Get("Content-Transfer-Encoding"), "base64") {
			if data, err = base64.StdEncoding.DecodeString(strings.Join(strings.Fields(string(data)), "")); err != nil {
				return "", "", "", errors.New("a base64 MIME part does not decode")
			}
		}
		pt, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		switch pt {
		case "text/plain":
			body = string(data)
		case "text/calendar":
			ics = string(data)
			icsType, _, _ = strings.Cut(p.Header.Get("Content-Type"), "; name=")
		}
	}
}

// backendRaw GETs path from the backend with hdr and returns the raw body
// of a 200.
func (f *Fake) backendRaw(path string, hdr http.Header) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, f.backend.GetHostURL()+path, nil) //nolint:noctx // a loopback test backend
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[http.CanonicalHeaderKey(k)] = v
	}
	req.Header.Set("x-pm-appversion", appVersion)
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("backend: HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// serveCanonical answers GET /core/v4/addresses/canonical: the canonical
// form of each address of Emails[].
func (f *Fake) serveCanonical(w http.ResponseWriter, r *http.Request) {
	if _, ok := f.whoami(r); !ok {
		reply(w, http.StatusUnauthorized, http.StatusUnauthorized, "Invalid access token")
		return
	}
	out := []any{}
	for _, e := range r.URL.Query()["Emails[]"] {
		f.mu.Lock()
		code, set := f.mail.canonCodes[strings.ToLower(e)]
		f.mu.Unlock()
		switch {
		case set && code == 0:
			continue
		case set:
			out = append(out, map[string]any{"Email": e, "Response": map[string]any{"Code": code, "Error": "Invalid email address"}})
			continue
		}
		out = append(out, map[string]any{"Email": e, "Response": map[string]any{"Code": codeOK, "CanonicalEmail": canonicalEmail(e)}})
	}
	writeJSON(w, http.StatusOK, map[string]any{"Code": 1001, "Responses": out})
}

// canonicalEmail is email lowercased, a Gmail one also without its dots and
// its +tag.
func canonicalEmail(email string) string {
	canon := strings.ToLower(email)
	if local, ok := strings.CutSuffix(canon, "@gmail.com"); ok {
		local, _, _ = strings.Cut(local, "+")
		canon = strings.ReplaceAll(local, ".", "") + "@gmail.com"
	}
	return canon
}
