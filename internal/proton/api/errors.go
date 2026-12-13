// Package api is the single authenticated JSON transport for every logged-in
// Proton call: identity headers, one in-process token refresh, rate limiting
// and a small, explicit retry policy.
package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
)

// Proton response codes the bridge reacts to.
const (
	CodeOK                = 1000
	CodeMulti             = 1001
	CodeNotFound          = 2501
	CodeHumanVerification = 9001
	CodeInsufficientScope = 9101
	CodeRefreshInvalid    = 10013
)

// ErrSessionEnded means the tokens can no longer authenticate: the user must
// log in again. It is wrapped, so test it with errors.Is.
var ErrSessionEnded = errors.New("proton session ended")

// ErrNotSent marks a failure from before the request could have reached
// Proton: it never left (bad path, body that does not encode, rate limiter
// or context given up while waiting, no connection) or Proton rejected it
// before processing (a 401 whose token refresh then failed). Test it with
// errors.Is; the message is the wrapped error's.
var ErrNotSent = errors.New("request not sent")

type notSentError struct{ err error }

func (e notSentError) Error() string        { return e.err.Error() }
func (e notSentError) Unwrap() error        { return e.err }
func (e notSentError) Is(target error) bool { return target == ErrNotSent }

func notSent(err error) error { return notSentError{err} }

// TransportError marks err as a failure of the HTTP round trip itself: the
// connection was refused, reset or closed (io.EOF, a lost HTTP/2
// connection), TLS failed or the wait timed out; Proton may or may not have
// got the request. A *url.Error is reduced to its cause, since it would echo
// the full URL, query included. The result is a net.Error, so every "cannot
// reach Proton" test sees it: a bare io.EOF is not one. A cancellation is
// only reduced, never marked.
func TransportError(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	if _, ok := errors.AsType[transportError](err); ok || errors.Is(err, context.Canceled) {
		return err // a cancellation is the caller's, not the network's
	}
	return transportError{err}
}

type transportError struct{ err error }

func (e transportError) Error() string { return e.err.Error() }
func (e transportError) Unwrap() error { return e.err }

// Timeout reports whether the cause was a timeout.
func (e transportError) Timeout() bool {
	ne, ok := errors.AsType[net.Error](e.err)
	return ok && ne.Timeout()
}

// Temporary implements the deprecated half of net.Error; nothing reads it.
func (e transportError) Temporary() bool { return false }

// Error is a Proton API failure. It holds nothing from the request.
type Error struct {
	Method, Path string // for diagnostics; never the query or the body
	Status, Code int
	Message      string
	RetryAfter   time.Duration // from the Retry-After header, 0 when absent
}

// Error implements error.
func (e *Error) Error() string {
	return fmt.Sprintf("Proton: %s (code %d, HTTP %d)", e.Message, e.Code, e.Status)
}

// MayHaveApplied reports whether a failed write may have taken effect at
// Proton, the rule exactly-once rests on. Not when it could not have left
// (ErrNotSent), when the session ended (a 401 is answered before
// processing), or when Proton answered with a 3xx or 4xx (429 included:
// rejected before processing). Yes for a 5xx or an unexpected 2xx, and for
// any transport failure once the request could have left: timeout, reset,
// read error, caller cancelled, an answer that does not decode. A TLS
// handshake failure and a Client.Timeout that fires while dialling are
// classed as may-have-applied on purpose although nothing was sent: they
// cannot be told from a failure after the send, and that is the safe
// direction (read back). Do not "fix" them.
func MayHaveApplied(err error) bool {
	if errors.Is(err, ErrNotSent) {
		return false
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Status >= http.StatusInternalServerError || (e.Status >= 200 && e.Status < 300)
	}
	return true
}

// IsCode reports whether err is (or wraps) an *Error with the given Proton code.
func IsCode(err error, code int) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// SessionWide reports whether err stops a whole multi-calendar operation
// rather than one calendar: the session ended, the caller gave up, the caller
// already decided (an *exitcode.Error, e.g. a store failure during a
// refresh), or Proton is unreachable, unavailable or rate limiting. Only a
// deterministic failure of one calendar (another 4xx, keys that do not
// unlock) is reported on it.
func SessionWide(ctx context.Context, err error) bool {
	var (
		ee *exitcode.Error
		ae *Error
		ne net.Error
		ue *url.Error
	)
	switch {
	case ctx.Err() != nil, errors.Is(err, ErrSessionEnded), errors.As(err, &ee):
		return true
	case errors.As(err, &ae):
		return ae.Status == http.StatusTooManyRequests || ae.Status >= 500
	}
	return errors.As(err, &ne) || errors.As(err, &ue)
}
