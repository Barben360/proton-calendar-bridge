package protontest

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	gpa "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
)

// The fake's forwarded emails: calendar invitations a forwarding service
// (SimpleLogin) delivered to a user's first address. The fake keeps them
// itself, as shapes measured live (2026-12):
//   - GET /mail/v4/messages answers {Total, Messages: [{ID, Time (unix
//     seconds), Subject, Flags, NumAttachments, AttachmentInfo: {MIME type:
//     {"attachment": n}}, LabelIDs, Sender: {IsSimpleLogin: 0|1}}]}. It
//     requires LabelID (400 without; 15: every label but Spam and Trash), honours Attachments=1,
//     Begin (Time >= Begin), Sort=Time, Desc, Page (from 0) and PageSize
//     (at most 150, default 50), and refuses Limit with 400: Proton ignores
//     it, so a client relying on it would read too much;
//   - GET /mail/v4/messages/{id} answers {Message: {ID, AddressID, Header
//     (the raw RFC 822 header as one string), Time, Subject, Flags, Body
//     (not decryptable: pcb never reads it), Attachments: [{ID, Name,
//     MIMEType, Size, KeyPackets (base64)}]}};
//   - GET /mail/v4/attachments/{id} answers the raw encrypted data packet.
//
// Another user's message does not exist: 422/2501.

// almostAllMail is the label that lists every message but Spam and Trash.
const almostAllMail = "15"

// ForwardedMail is a forwarded email for AddForwarded. Alias, ReverseAlias and
// Sender are written as they are into the headers X-SimpleLogin-Envelope-To,
// Reply-To and X-SimpleLogin-Original-From (they may carry a display name; an
// empty one leaves its header out). From is the sender of the email itself
// (default: the forwarder), Extra more header lines after those. ICS is the
// calendar attachment, sealed to the user's address key; MIMEType is its type (default text/calendar). At is
// the delivery time (default: the fake's now), Flags Proton's message flags.
// NotSimpleLogin makes Proton's own mark of the sender 0, Spam files the email
// under Spam.
type ForwardedMail struct {
	Alias, ReverseAlias, Sender, Subject, ICS string
	From                                      string
	Extra                                     []string
	At                                        time.Time
	Flags                                     int64
	NotSimpleLogin, Spam                      bool
	MIMEType                                  string
}

// forwardedRec is a stored ForwardedMail.
type forwardedRec struct {
	id, attID, addrID string
	at                time.Time
	m                 ForwardedMail
	header            string
	keyPacket, data   []byte
}

// AddForwarded delivers m to username's first address and returns its message
// ID. The attachment is really encrypted to the key of that address.
func (f *Fake) AddForwarded(username string, m ForwardedMail) (id string) {
	f.t.Helper()
	if m.MIMEType == "" {
		m.MIMEType = "text/calendar"
	}
	if m.At.IsZero() {
		m.At = f.o.Now()
	}
	addr := f.firstAddress(username)
	kr, err := publicRing(addr)
	if err != nil {
		f.t.Fatalf("protontest: address key: %v", err)
	}
	enc, err := kr.EncryptAttachment(crypto.NewPlainMessage([]byte(m.ICS)), "invite.ics")
	if err != nil {
		f.t.Fatalf("protontest: sealing a forwarded email: %v", err)
	}
	rec := &forwardedRec{
		addrID: addr.ID, at: m.At.Truncate(time.Second), m: m,
		header: forwardedHeader(m), keyPacket: enc.KeyPacket, data: enc.DataPacket,
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n := hex.EncodeToString(random(f.t, 8))
	rec.id, rec.attID = "fwd"+n, "fwdatt"+n
	if f.mail.forwarded == nil {
		f.mail.forwarded = map[string][]*forwardedRec{}
	}
	f.mail.forwarded[username] = append(f.mail.forwarded[username], rec)
	return rec.id
}

// AddOtherMail delivers to username an email with a PDF from anyone, at each
// of the times at: what a listing holds beside the invitations. It cannot be
// read.
func (f *Fake) AddOtherMail(username string, at ...time.Time) {
	f.t.Helper()
	addrID := f.firstAddress(username).ID
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mail.forwarded == nil {
		f.mail.forwarded = map[string][]*forwardedRec{}
	}
	for _, t := range at {
		n := len(f.mail.forwarded[username])
		f.mail.forwarded[username] = append(f.mail.forwarded[username], &forwardedRec{
			id: "other-" + strconv.Itoa(n), attID: "other-att-" + strconv.Itoa(n), addrID: addrID, at: t.Truncate(time.Second),
			m: ForwardedMail{NotSimpleLogin: true, MIMEType: "application/pdf"}, data: []byte{0},
		})
	}
}

// firstAddress is username's address of the lowest order.
func (f *Fake) firstAddress(username string) gpa.Address {
	f.t.Helper()
	tok := f.Login(f.t, username)
	m := gpa.New(gpa.WithHostURL(f.backend.GetHostURL()), gpa.WithAppVersion(appVersion), gpa.WithRetryCount(0))
	defer m.Close()
	c := m.NewClient(tok.UID, tok.AccessToken, tok.RefreshToken)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	addrs, err := c.GetAddresses(ctx)
	if err != nil || len(addrs) == 0 {
		f.t.Fatalf("protontest: addresses of %q: %v", username, err)
	}
	return slices.MinFunc(addrs, func(a, b gpa.Address) int { return a.Order - b.Order })
}

// publicRing is the public primary key of addr.
func publicRing(addr gpa.Address) (*crypto.KeyRing, error) {
	i := slices.IndexFunc(addr.Keys, func(k gpa.Key) bool { return bool(k.Primary) })
	if i < 0 {
		return nil, errors.New("no primary key")
	}
	locked, err := crypto.NewKey(addr.Keys[i].PrivateKey)
	if err != nil {
		return nil, err
	}
	public, err := locked.ToPublic()
	if err != nil {
		return nil, err
	}
	return crypto.NewKeyRing(public)
}

func forwardedHeader(m ForwardedMail) string {
	from := cmp.Or(m.From, `"Forwarder" <forwarder@forwarding.test>`)
	lines := []string{"From: " + from, "Subject: " + m.Subject}
	for _, h := range [][2]string{
		{"X-SimpleLogin-Envelope-To", m.Alias}, {"Reply-To", m.ReverseAlias}, {"X-SimpleLogin-Original-From", m.Sender},
	} {
		if h[1] != "" {
			lines = append(lines, h[0]+": "+h[1])
		}
	}
	lines = append(lines, m.Extra...)
	return strings.Join(lines, "\r\n") + "\r\n\r\n"
}

// forwardedFor is a copy of username's forwarded emails, oldest first (then in
// the order they were added).
func (f *Fake) forwardedFor(username string) []*forwardedRec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.mail.forwarded[username])
	slices.SortStableFunc(out, func(a, b *forwardedRec) int { return a.at.Compare(b.at) })
	return out
}

// mailUser is the user of r's session, answering 401 itself when there is none.
func (f *Fake) mailUser(w http.ResponseWriter, r *http.Request) (string, bool) {
	name, ok := f.sessionUser(r)
	if !ok {
		name, ok = f.whoami(r)
	}
	if !ok {
		reply(w, http.StatusUnauthorized, http.StatusUnauthorized, "Invalid access token")
	}
	return name, ok
}

// serveForwardedList answers GET /mail/v4/messages.
func (f *Fake) serveForwardedList(w http.ResponseWriter, r *http.Request) {
	name, ok := f.mailUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if _, has := q["Limit"]; has {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: Limit is ignored by Proton: use Page and PageSize")
		return
	}
	if q.Get("LabelID") == "" {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: LabelID is required")
		return
	}
	page, size := 0, 50
	var bad bool
	atoi := func(key string, into *int) {
		if v := q.Get(key); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				bad = true
			}
			*into = n
		}
	}
	atoi("Page", &page)
	atoi("PageSize", &size)
	var begin int
	atoi("Begin", &begin)
	if bad || size < 1 || size > 150 || q.Get("Sort") != "" && q.Get("Sort") != "Time" {
		reply(w, http.StatusBadRequest, codeInvalid, "fake: a malformed parameter")
		return
	}
	var all []*forwardedRec
	for _, m := range f.forwardedFor(name) {
		switch {
		case q.Get("Attachments") == "1" && m.data == nil,
			begin > 0 && m.at.Unix() < int64(begin),
			!slices.Contains(m.labels(), q.Get("LabelID")):
			continue
		}
		all = append(all, m)
	}
	if q.Get("Desc") == "1" {
		slices.Reverse(all)
	}
	f.mu.Lock()
	total, repeat := len(all), f.mail.repeatPage
	if f.mail.total != nil {
		total = *f.mail.total
	}
	f.mu.Unlock()
	if repeat {
		page = 0
	}
	from := min(page*size, len(all))
	var msgs []any
	for _, m := range all[from:min(from+size, len(all))] {
		msgs = append(msgs, m.metadata())
	}
	writeJSON(w, http.StatusOK, map[string]any{"Code": codeOK, "Total": total, "Messages": msgs})
}

// SetForwardedTotal makes the forwarded list report n as its Total, whatever
// it holds: Proton's is only an estimate.
func (f *Fake) SetForwardedTotal(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mail.total = &n
}

// RepeatForwardedPage makes the forwarded list answer its first page whatever
// Page asks for: a server that never ends the listing.
func (f *Fake) RepeatForwardedPage() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mail.repeatPage = true
}

// labels are the labels a message is listed under; almostAllMail is the
// virtual one of every message outside Spam and Trash.
func (m *forwardedRec) labels() []string {
	if m.m.Spam {
		return []string{gpa.SpamLabel, gpa.AllMailLabel}
	}
	return []string{gpa.InboxLabel, gpa.AllMailLabel, almostAllMail}
}

func (m *forwardedRec) metadata() map[string]any {
	sl := 1
	if m.m.NotSimpleLogin {
		sl = 0
	}
	return map[string]any{
		"ID": m.id, "Time": m.at.Unix(), "Subject": m.m.Subject, "Flags": m.m.Flags,
		"NumAttachments": 1, "LabelIDs": m.labels(),
		"AttachmentInfo": map[string]any{m.m.MIMEType: map[string]any{"attachment": 1}},
		"Sender":         map[string]any{"Address": "forwarder@forwarding.test", "Name": "Forwarder", "IsSimpleLogin": sl},
	}
}

// serveForwarded answers GET /mail/v4/messages/{id} and /mail/v4/attachments/{id}
// of a forwarded email; any other goes to the backend.
func (f *Fake) serveForwarded(w http.ResponseWriter, r *http.Request, id string, attachment bool) {
	name, ok := f.mailUser(w, r)
	if !ok {
		return
	}
	var rec *forwardedRec
	f.mu.Lock()
	for _, all := range f.mail.forwarded {
		for _, m := range all {
			if m.id == id || m.attID == id {
				rec = m
			}
		}
	}
	f.mu.Unlock()
	switch {
	case rec == nil:
		f.proxy.ServeHTTP(w, r)
	case !slices.Contains(f.forwardedFor(name), rec) || attachment != (rec.attID == id):
		reply(w, http.StatusUnprocessableEntity, codeGone, "Message does not exist")
	case attachment:
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(rec.data)
	default:
		msg := rec.metadata()
		msg["AddressID"], msg["Header"] = rec.addrID, rec.header
		msg["Body"] = "-----BEGIN PGP MESSAGE-----\n\nnot a message pcb could open\n-----END PGP MESSAGE-----"
		msg["Attachments"] = []any{map[string]any{
			"ID": rec.attID, "Name": "invite.ics", "MIMEType": rec.m.MIMEType, "Size": len(rec.data),
			"KeyPackets": base64.StdEncoding.EncodeToString(rec.keyPacket),
		}}
		writeJSON(w, http.StatusOK, map[string]any{"Code": codeOK, "Message": msg})
	}
}
