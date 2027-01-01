// Package pks fetches a member's public key from Proton's public key
// server (issue #190, spec/designs/2026-12-31-trusted-key-lookup-design.md):
// GET {base}/pks/lookup?op=get&search=<address>, no login. The answer is
// untrusted input — measured 2026-12-31, the server answers a well-formed
// but nonexistent address with a generated key too — so the caller validates
// the armor and confirms the fingerprint with the member before pinning
// anything. This package only fetches; it decides nothing about trust.
package pks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/buildinfo"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

// ErrNotFound is the lookup's 404: the server holds no key for the address.
// Measured 2026-12-31: a non-Proton domain and a malformed search answer
// this; a nonexistent @proton.me address answers 200 with a generated key.
var ErrNotFound = errors.New("no key found for this address")

// ErrTooLarge is an answer over the body cap: a public key is a few KB, so
// an answer over 1 MiB is not a key and is refused rather than read.
var ErrTooLarge = errors.New("pks: answer over the size cap")

// HTTPError is a non-200 answer that is neither a 404 nor a 429 still
// being retried: the status class is what the caller maps to its own error.
// RetryAfter is the wait a 429 asked for, when it is the reason the lookup
// fails (over the cap, or still limited after the retry).
type HTTPError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string { return fmt.Sprintf("pks: HTTP %d", e.Status) }

// maxBody caps the answer: a key is a few KB, so 1 MiB is already generous.
const maxBody = 1 << 20

// defaultTimeout bounds one lookup, as the api client's does.
const defaultTimeout = 30 * time.Second

// maxRetryWait caps the Retry-After wait of a lookup: the fetch is user-invoked,
// and waiting over a minute for a key helps nobody (it would also hold the
// account's gate read lock that long). A server asking for longer is answered
// with a failure naming its wait, never an early retry.
const maxRetryWait = time.Minute

// Options configures a Client. BaseURL is required (Lookup refuses to send
// without it); the other zero fields take the documented defaults.
type Options struct {
	BaseURL   string
	HTTP      *http.Client                                     // default: 30 s timeout, redirects never followed, no cookie jar
	UserAgent string                                           // default "pcb/<buildinfo.Version>"
	Sleep     func(ctx context.Context, d time.Duration) error // default: a context-aware timer
	Now       func() time.Time                                 // default: time.Now, for Retry-After dates
}

// Client fetches public keys. It is safe for concurrent use.
type Client struct {
	o Options
}

// New returns a Client with o's defaults filled in.
func New(o Options) *Client {
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: defaultTimeout}
	}
	// A followed redirect would leak the query to another host; the 3xx is
	// answered as a failure instead. Set on a copy, as api.New does. The copy
	// also drops any cookie jar and enforces a timeout: the lookup is
	// unauthenticated and must stay so whatever client the caller passes.
	hc := *o.HTTP
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	hc.Jar = nil
	if hc.Timeout == 0 {
		hc.Timeout = defaultTimeout
	}
	o.HTTP = &hc
	if o.UserAgent == "" {
		o.UserAgent = "pcb/" + buildinfo.Version
	}
	if o.Sleep == nil {
		o.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	o.BaseURL = strings.TrimRight(o.BaseURL, "/")
	return &Client{o: o}
}

// Lookup returns the armored public key the server holds for email, whose
// search parameter is the address as given, URL-escaped. A 404 answers
// ErrNotFound; a 429 waits its Retry-After and retries once; any other
// non-200, a redirect, an oversized body or a network failure is an error.
// The armor is returned unvalidated: the caller validates it.
func (c *Client) Lookup(ctx context.Context, email string) (string, error) {
	if c.o.BaseURL == "" {
		return "", errors.New("pks: no BaseURL configured")
	}
	u := c.o.BaseURL + "/pks/lookup?op=get&search=" + url.QueryEscape(email)
	for attempt := 0; ; attempt++ {
		armored, retryAfter, err := c.get(ctx, u)
		if err != nil {
			return "", err
		}
		if retryAfter == nil {
			return armored, nil
		}
		if attempt > 0 {
			return "", &HTTPError{Status: http.StatusTooManyRequests, RetryAfter: *retryAfter}
		}
		if *retryAfter > maxRetryWait {
			return "", &HTTPError{Status: http.StatusTooManyRequests, RetryAfter: *retryAfter}
		}
		if err := c.o.Sleep(ctx, *retryAfter); err != nil {
			return "", fmt.Errorf("pks: waiting out the rate limit: %w", err)
		}
	}
}

// get sends one GET and answers the armor, or a non-nil *time.Duration when
// the answer is a 429 whose wait the caller should honour before retrying.
func (c *Client) get(ctx context.Context, u string) (string, *time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", nil, fmt.Errorf("pks: build request: %w", err)
	}
	req.Header.Set("User-Agent", c.o.UserAgent)
	req.Header.Set("Accept", "application/pgp-keys")
	res, err := c.o.HTTP.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("pks: lookup: %w", err)
	}
	defer res.Body.Close() //nolint:errcheck // read-only body
	switch res.StatusCode {
	case http.StatusOK:
		body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
		if err != nil {
			return "", nil, fmt.Errorf("pks: read answer: %w", err)
		}
		if len(body) > maxBody {
			return "", nil, ErrTooLarge
		}
		return string(body), nil, nil
	case http.StatusNotFound:
		return "", nil, ErrNotFound
	case http.StatusTooManyRequests:
		wait := api.ParseRetryAfter(res.Header, c.o.Now())
		return "", &wait, nil
	default:
		return "", nil, &HTTPError{Status: res.StatusCode}
	}
}
