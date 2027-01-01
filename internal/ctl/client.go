package ctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/output"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// The client's timeouts (ruling M5-Rpre1). An account-changing call through
// the daemon (a logout stops its sync loop and revokes the session) gets the
// login's.
const (
	dialTimeout   = 2 * time.Second
	statusTimeout = 10 * time.Second
	loginTimeout  = 180 * time.Second
)

// firstConnTTL is how long the connection Dial made stays usable for the
// first request: well within the server's readHeaderTimeout.
const firstConnTTL = 2 * time.Second

// maxResponse bounds what the client reads of an answer.
const maxResponse = 16 << 20

// Client talks to pcb serve over its control socket.
type Client struct {
	hc *http.Client

	mu      sync.Mutex
	first   net.Conn         // the connection Dial made, until a request or Close takes it
	firstAt time.Time        // when Dial made it
	now     func() time.Time // the clock that ages it
}

// Dial connects to the daemon at path: ErrNoDaemon when none answers there
// (no socket, or a stale one, or a path too long to bind), and always off
// Unix. Before it dials, the path must be a socket owned by this process's
// effective UID (ruling M5-R2), and on Linux each connection's server must
// run under that UID too (SO_PEERCRED, re-review N1): anything else is
// refused, blocked (20), before a request is sent.
func Dial(ctx context.Context, path string) (*Client, error) {
	return dial(ctx, path, defaultPeerUID)
}

// DialConn opens one connection to the daemon at path, with Dial's checks
// (ErrNoDaemon; a foreign socket or pipe refused, blocked, before anything
// is sent): the control socket on Unix, its named pipe on Windows. pcb
// mcp's relay speaks HTTP to /mcp over it.
func DialConn(ctx context.Context, path string) (net.Conn, error) {
	return dialSocket(ctx, path, defaultPeerUID)
}

// dial is Dial with peer reading a connection's server UID.
func dial(ctx context.Context, path string, peer func(net.Conn) (int, bool)) (*Client, error) {
	first, err := dialSocket(ctx, path, peer)
	if err != nil {
		var ee *exitcode.Error
		if errors.Is(err, ErrNoDaemon) || errors.As(err, &ee) {
			return nil, err
		}
		return nil, unreachable(path, err)
	}
	c := &Client{first: first, now: time.Now}
	c.firstAt = c.now()
	tr := &http.Transport{
		// The first request reuses the connection Dial made.
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if conn := c.takeFirst(); conn != nil {
				return conn, nil
			}
			return dialSocket(ctx, path, peer)
		},
		MaxIdleConns:       1,
		DisableCompression: true,
	}
	c.hc = &http.Client{Transport: tr}
	return c, nil
}

// unreachable is a daemon at path that Dial cannot reach for err, neither
// ErrNoDaemon nor a refusal: blocked (20), naming the control channel
// (endpoint: the socket on Unix, the pipe on Windows).
func unreachable(path string, err error) *exitcode.Error {
	return &exitcode.Error{Code: exitcode.Blocked, Err: fmt.Errorf("cannot reach the pcb daemon on %s: %w", endpoint(path), err), Hint: unreachableHint}
}

// takeFirst returns the connection Dial made, once, while it is fresh: a
// caller may prompt between Dial and its first request (pcb login), and the
// server drops a connection that sent no request within readHeaderTimeout.
// A stale one is closed, and the request dials anew.
func (c *Client) takeFirst() net.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn := c.first
	c.first = nil
	if conn != nil && c.now().Sub(c.firstAt) > firstConnTTL {
		_ = conn.Close()
		return nil
	}
	return conn
}

// Close releases the client's connections, the one Dial made included when
// no request used it.
func (c *Client) Close() error {
	c.mu.Lock()
	conn := c.first
	c.first = nil
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	c.hc.CloseIdleConnections()
	return nil
}

// Accounts lists the daemon's accounts.
func (c *Client) Accounts(ctx context.Context) ([]service.AccountInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	var res Accounts
	err := c.do(ctx, http.MethodGet, "/v2/accounts", nil, &res)
	return res.Accounts, err
}

// Status is the daemon's live status.
func (c *Client) Status(ctx context.Context) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	var st Status
	err := c.do(ctx, http.MethodGet, "/v2/status", nil, &st)
	return st, err
}

// Login asks the daemon to log in or add an account (Hub.Login). The
// credentials travel in the request body only.
func (c *Client) Login(ctx context.Context, req service.LoginRequest) (service.LoginResult, error) {
	var res service.LoginResult
	err := c.post(ctx, "/v2/login", req, &res)
	return res, err
}

// SubmitTOTP sends the 2FA code of the login the daemon holds for the
// account (Hub.SubmitTOTP); accountID is a selector.
func (c *Client) SubmitTOTP(ctx context.Context, accountID, code string) (service.LoginResult, error) {
	var res service.LoginResult
	err := c.post(ctx, accountRoute(accountID, "login/totp"), TOTPRequest{Code: code}, &res)
	return res, err
}

// SubmitMailboxPassword sends the mailbox password of the login the daemon
// holds for the account (Hub.SubmitMailboxPassword); accountID is a selector.
func (c *Client) SubmitMailboxPassword(ctx context.Context, accountID, password string) (service.LoginResult, error) {
	var res service.LoginResult
	err := c.post(ctx, accountRoute(accountID, "login/mailbox-password"), MailboxPasswordRequest{Password: password}, &res)
	return res, err
}

// Logout asks the daemon to sign the account out (Hub.SignOut).
func (c *Client) Logout(ctx context.Context, accountID string, req service.LogoutRequest) (service.LogoutResult, error) {
	var res service.LogoutResult
	err := c.post(ctx, accountRoute(accountID, "logout"), req, &res)
	return res, err
}

// Remove asks the daemon to sign the account out and forget it (Hub.Remove).
func (c *Client) Remove(ctx context.Context, accountID string, req service.LogoutRequest) (service.AccountInfo, error) {
	var res service.AccountInfo
	err := c.post(ctx, accountRoute(accountID, "remove"), req, &res)
	return res, err
}

// SetCalDAV turns the account's CalDAV on or off (Hub.SetCalDAV).
func (c *Client) SetCalDAV(ctx context.Context, accountID string, on bool) (service.AccountInfo, error) {
	var res service.AccountInfo
	err := c.post(ctx, accountRoute(accountID, "caldav"), CalDAVRequest{On: on}, &res)
	return res, err
}

// SetAnswers turns the account's answers switch on or off (Hub.SetAnswers).
func (c *Client) SetAnswers(ctx context.Context, accountID string, on bool) (service.AccountInfo, error) {
	var res service.AccountInfo
	err := c.post(ctx, accountRoute(accountID, "answers"), AnswersRequest{On: on}, &res)
	return res, err
}

// SetAliases turns the account's aliases switch on or off (Hub.SetAliases).
func (c *Client) SetAliases(ctx context.Context, accountID string, on bool) (service.AccountInfo, error) {
	var res service.AccountInfo
	err := c.post(ctx, accountRoute(accountID, "aliases"), AliasesRequest{On: on}, &res)
	return res, err
}

// Answers is the account's answers switch and its activity (Hub.Answers);
// accountID is a selector.
func (c *Client) Answers(ctx context.Context, accountID string) (service.AnswersView, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	var res service.AnswersView
	err := c.do(ctx, http.MethodGet, accountRoute(accountID, "answers"), nil, &res)
	return res, err
}

// TrustList returns the account's trusted members (Hub.TrustList);
// accountID is a selector.
func (c *Client) TrustList(ctx context.Context, accountID string) ([]service.TrustedMemberView, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	var res []service.TrustedMemberView
	err := c.do(ctx, http.MethodGet, accountRoute(accountID, "trust"), nil, &res)
	return res, err
}

// TrustAdd adds or replaces a trusted member (Hub.TrustAdd): the member's
// email and armored public key.
func (c *Client) TrustAdd(ctx context.Context, accountID, email, armoredKey string) (service.TrustedMemberView, error) {
	var res service.TrustedMemberView
	err := c.post(ctx, accountRoute(accountID, "trust"), TrustAddRequest{Email: email, Key: armoredKey}, &res)
	return res, err
}

// TrustRemove removes a trusted member (Hub.TrustRemove) and answers the
// remaining list.
func (c *Client) TrustRemove(ctx context.Context, accountID, email string) ([]service.TrustedMemberView, error) {
	var res []service.TrustedMemberView
	err := c.post(ctx, accountRoute(accountID, "trust/remove"), TrustRemoveRequest{Email: email}, &res)
	return res, err
}

// TrustLookup fetches the member's public key from Proton's key server and
// returns its fingerprint, pinning nothing (Hub.TrustLookup, issue #190).
func (c *Client) TrustLookup(ctx context.Context, accountID, email string) (service.TrustedKeyView, error) {
	var res service.TrustedKeyView
	err := c.post(ctx, accountRoute(accountID, "trust/lookup"), TrustLookupRequest{Email: email}, &res)
	return res, err
}

// TrustFetch fetches the member's public key from Proton's key server and
// pins it only when its fingerprint matches confirm (Hub.TrustFetch, issue
// #190).
func (c *Client) TrustFetch(ctx context.Context, accountID, email, confirm string) (service.TrustedMemberView, error) {
	var res service.TrustedMemberView
	err := c.post(ctx, accountRoute(accountID, "trust/fetch"), TrustFetchRequest{Email: email, Confirm: confirm}, &res)
	return res, err
}

// SetMCP sets the account's MCP mode (Hub.SetMCP).
func (c *Client) SetMCP(ctx context.Context, accountID string, mode service.MCPMode) (service.AccountInfo, error) {
	var res service.AccountInfo
	err := c.post(ctx, accountRoute(accountID, "mcp"), MCPRequest{Mode: mode}, &res)
	return res, err
}

// Restart clears the account's park and starts its loop (Hub.Restart).
func (c *Client) Restart(ctx context.Context, accountID string) (service.AccountInfo, error) {
	var res service.AccountInfo
	err := c.post(ctx, accountRoute(accountID, "restart"), struct{}{}, &res)
	return res, err
}

// ShowUI asks the desktop app that holds the socket to show its window, on
// the account's pane when account is not empty. A pcb serve has no window:
// it answers an unknown endpoint.
func (c *Client) ShowUI(ctx context.Context, account string) error {
	var res ShowUI
	if err := c.post(ctx, "/v2/ui/show", ShowUIRequest{Account: account}, &res); err != nil {
		return err
	}
	if !res.Shown {
		return &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("the daemon did not show its window"), Hint: "use the pcb of the same version as the daemon"}
	}
	return nil
}

// accountRoute is the path of an account's action; the selector (an
// address holds characters a path does not) is escaped.
func accountRoute(selector, action string) string {
	return "/v2/accounts/" + url.PathEscape(selector) + "/" + action
}

// post sends body as JSON to target, within the login's timeout, and
// decodes the answer into out. The body may hold secrets: it is cleared.
func (c *Client) post(ctx context.Context, target string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	b, err := json.Marshal(body)
	if err != nil {
		return &exitcode.Error{Code: exitcode.Blocked, Err: errors.New("cannot encode the request"), Hint: "use the pcb of the same version as the daemon"}
	}
	defer clear(b)
	return c.do(ctx, http.MethodPost, target, b, out)
}

type envelopeIn struct {
	OK    bool              `json:"ok"`
	Data  json.RawMessage   `json:"data"`
	Error *output.ErrorBody `json:"error"`
}

// do sends one request with body (nil: none) and decodes its envelope into
// out: a command error (422) comes back as the daemon's *exitcode.Error, a
// transport error as a blocked one naming the HTTP status.
func (c *Client) do(ctx context.Context, method, target string, body []byte, out any) error {
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://pcb"+target, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return &exitcode.Error{Code: exitcode.Blocked, Err: fmt.Errorf("the pcb daemon did not answer: %w", err),
			Hint: "see the daemon's logs (pcb service logs)"}
	}
	defer func() { _ = resp.Body.Close() }()
	var env envelopeIn
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&env); err != nil {
		return &exitcode.Error{Code: exitcode.Blocked, Err: fmt.Errorf("the pcb daemon answered HTTP %d without an envelope", resp.StatusCode),
			Hint: "use the pcb of the same version as the daemon"}
	}
	switch {
	case resp.StatusCode == http.StatusOK && env.OK:
		if err := json.Unmarshal(env.Data, out); err != nil {
			return &exitcode.Error{Code: exitcode.Blocked, Err: fmt.Errorf("cannot read the pcb daemon's answer: %w", err),
				Hint: "use the pcb of the same version as the daemon"}
		}
		return nil
	case resp.StatusCode == http.StatusUnprocessableEntity && env.Error != nil && env.Error.Code != 0:
		var list Accounts
		if json.Unmarshal(env.Data, &list) == nil && len(list.Accounts) > 0 {
			// The refusal to choose among several accounts: the CLI reads them.
			return &exitcode.Error{Code: exitcode.Code(env.Error.Code), Err: &service.SeveralAccountsError{Accounts: list.Accounts}, Hint: env.Error.Hint}
		}
		return &exitcode.Error{Code: exitcode.Code(env.Error.Code), Err: errors.New(env.Error.Message), Hint: env.Error.Hint}
	}
	msg, hint := http.StatusText(resp.StatusCode), ""
	if env.Error != nil {
		msg, hint = env.Error.Message, env.Error.Hint
	}
	return &exitcode.Error{Code: exitcode.Blocked, Err: fmt.Errorf("the pcb daemon refused the request (HTTP %d): %s", resp.StatusCode, msg), Hint: hint}
}
