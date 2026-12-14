package api_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

type netErr struct{}

func (netErr) Error() string   { return "network down" }
func (netErr) Timeout() bool   { return true }
func (netErr) Temporary() bool { return true }

var _ net.Error = netErr{}

func TestSessionWide(t *testing.T) {
	t.Parallel()
	apiErr := func(status, code int) error {
		return fmt.Errorf("wrapped: %w", &api.Error{Status: status, Code: code, Message: "x"})
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"session ended", fmt.Errorf("GET /x: %w", api.ErrSessionEnded), true},
		{"exit code error (a refresh failure)", fmt.Errorf("refresh: %w", &exitcode.Error{Code: exitcode.MustAct, Err: errors.New("x")}), true},
		{"429", apiErr(http.StatusTooManyRequests, 0), true},
		{"500", apiErr(http.StatusInternalServerError, 0), true},
		{"503", apiErr(http.StatusServiceUnavailable, 0), true},
		{"network", fmt.Errorf("GET /x: %w", netErr{}), true},
		{"url error", &url.Error{Op: "Get", URL: "u", Err: errors.New("x")}, true},
		{"403", apiErr(http.StatusForbidden, 2011), false},
		{"404", apiErr(http.StatusNotFound, 0), false},
		{"422", apiErr(http.StatusUnprocessableEntity, 2501), false},
		{"499", apiErr(499, 0), false},
		{"plain error", errors.New("decode failed"), false},
	}
	for _, c := range cases {
		if got := api.SessionWide(context.Background(), c.err); got != c.want {
			t.Errorf("%s: SessionWide = %v, want %v", c.name, got, c.want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if !api.SessionWide(ctx, errors.New("decode failed")) {
		t.Error("a done context: SessionWide = false, want true")
	}
}

// MayHaveApplied is the not-sent / unknown split exactly-once rests on:
// each row turns red if its branch flips, the status bounds included.
func TestMayHaveApplied(t *testing.T) {
	t.Parallel()
	pe := func(status int) error { return &api.Error{Method: "POST", Path: "/p", Status: status} }
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"not sent", fmt.Errorf("POST /p: %w", api.ErrNotSent), false},
		{"not sent wins over a 5xx it wraps", fmt.Errorf("%w: %w", pe(502), api.ErrNotSent), false},
		{"session ended (401)", fmt.Errorf("POST /p: %w: %w", api.ErrSessionEnded, pe(401)), false},
		{"3xx", pe(302), false},
		{"300", pe(300), false},
		{"400", pe(400), false},
		{"422", pe(422), false},
		{"429", pe(429), false},
		{"499", pe(499), false},
		{"500", pe(500), true},
		{"502 wrapped", fmt.Errorf("sending: %w", pe(502)), true},
		{"599", pe(599), true},
		{"200 with a bad code", pe(200), true},
		{"299", pe(299), true},
		{"199", pe(199), false},
		{"transport failure", errors.New("read: connection reset"), true},
		{"timeout", netErr{}, true},
		{"caller cancelled", fmt.Errorf("POST /p: %w", context.Canceled), true},
	} {
		if got := api.MayHaveApplied(tc.err); got != tc.want {
			t.Errorf("%s: MayHaveApplied = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTransportErrorLeavesACancellationAlone(t *testing.T) {
	t.Parallel()
	err := api.TransportError(&url.Error{Op: "Get", URL: "https://x/p?q=MARKER", Err: context.Canceled})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("TransportError(cancelled) = %v, want context.Canceled kept", err)
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		t.Errorf("a cancellation is marked a network failure: %T %v", err, err)
	}
	if strings.Contains(err.Error(), "MARKER") {
		t.Errorf("the error echoes the URL: %v", err)
	}
}
