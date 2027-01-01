package pks_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/pks"
)

const testArmor = "-----BEGIN PGP PUBLIC KEY BLOCK-----\n\nxoMEAPublicKeyBody\n-----END PGP PUBLIC KEY BLOCK-----\n"

// lookupServer answers /pks/lookup with status and body, recording the
// requests it saw.
func lookupServer(t *testing.T, status int, body string) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.String()+" UA="+r.Header.Get("User-Agent"))
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(ts.Close)
	return ts, &seen
}

func TestLookupReturnsTheArmoredKey(t *testing.T) {
	t.Parallel()
	ts, seen := lookupServer(t, 200, testArmor)
	c := pks.New(pks.Options{BaseURL: ts.URL})
	got, err := c.Lookup(context.Background(), "Bob@Example.org")
	if err != nil {
		t.Fatal(err)
	}
	if got != testArmor {
		t.Errorf("armor = %q, want the served one", got)
	}
	if len(*seen) != 1 {
		t.Fatalf("requests = %d, want 1", len(*seen))
	}
	req := (*seen)[0]
	if !strings.Contains(req, "/pks/lookup?") || !strings.Contains(req, "op=get") {
		t.Errorf("request %q misses the lookup path or op=get", req)
	}
	if !strings.Contains(req, "search=Bob%40Example.org") {
		t.Errorf("request %q does not carry the URL-escaped address", req)
	}
	if !strings.Contains(req, "UA=pcb/") {
		t.Errorf("request %q misses the pcb User-Agent", req)
	}
}

func TestLookupNotFound(t *testing.T) {
	t.Parallel()
	ts, _ := lookupServer(t, 404, "No key found")
	c := pks.New(pks.Options{BaseURL: ts.URL})
	_, err := c.Lookup(context.Background(), "nobody@example.org")
	if !errors.Is(err, pks.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestLookupHTTPError(t *testing.T) {
	t.Parallel()
	ts, _ := lookupServer(t, 500, "boom")
	c := pks.New(pks.Options{BaseURL: ts.URL})
	_, err := c.Lookup(context.Background(), "bob@example.org")
	if err == nil || errors.Is(err, pks.ErrNotFound) {
		t.Errorf("err = %v, want a status error, not ErrNotFound", err)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("err = %q, want it to name the status", err)
	}
	var he *pks.HTTPError
	if !errors.As(err, &he) || he.Status != 500 {
		t.Errorf("err = %v, want *HTTPError{500}", err)
	}
}

func TestLookupRateLimitedRetriesOnce(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, testArmor)
	}))
	t.Cleanup(ts.Close)
	var slept []time.Duration
	c := pks.New(pks.Options{
		BaseURL: ts.URL,
		Sleep: func(ctx context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
	})
	if _, err := c.Lookup(context.Background(), "bob@example.org"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Errorf("requests = %d, want 2 (one retry)", calls.Load())
	}
	if len(slept) != 1 || slept[0] != time.Second {
		t.Errorf("slept = %v, want one 1 s wait (Retry-After)", slept)
	}
}

func TestLookupRateLimitedTwiceFails(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(429)
	}))
	t.Cleanup(ts.Close)
	c := pks.New(pks.Options{
		BaseURL: ts.URL,
		Sleep:   func(ctx context.Context, d time.Duration) error { return nil },
	})
	_, err := c.Lookup(context.Background(), "bob@example.org")
	if err == nil {
		t.Fatal("two 429s must fail")
	}
	if calls.Load() != 2 {
		t.Errorf("requests = %d, want 2 (no third try)", calls.Load())
	}
}

func TestLookupRefusesRedirect(t *testing.T) {
	t.Parallel()
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
		fmt.Fprint(w, testArmor)
	}))
	t.Cleanup(target.Close)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(302)
	}))
	t.Cleanup(ts.Close)
	c := pks.New(pks.Options{BaseURL: ts.URL})
	if _, err := c.Lookup(context.Background(), "bob@example.org"); err == nil {
		t.Error("a redirect must be refused, not followed")
	}
	if redirected.Load() {
		t.Error("the redirect target was contacted")
	}
}

func TestLookupCapsTheBody(t *testing.T) {
	t.Parallel()
	ts, _ := lookupServer(t, 200, strings.Repeat("x", 2<<20))
	c := pks.New(pks.Options{BaseURL: ts.URL})
	_, err := c.Lookup(context.Background(), "bob@example.org")
	if !errors.Is(err, pks.ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
}

func TestLookupNetworkError(t *testing.T) {
	t.Parallel()
	// A server that is already closed: the dial fails.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := ts.URL
	ts.Close()
	c := pks.New(pks.Options{BaseURL: url})
	_, err := c.Lookup(context.Background(), "bob@example.org")
	if err == nil || errors.Is(err, pks.ErrNotFound) {
		t.Errorf("err = %v, want a network error, not ErrNotFound", err)
	}
}

func TestLookupRefusesEmptyBaseURL(t *testing.T) {
	t.Parallel()
	c := pks.New(pks.Options{})
	if _, err := c.Lookup(context.Background(), "bob@example.org"); err == nil {
		t.Error("an empty BaseURL must be refused")
	}
}

func TestLookupEscapesTheSearchParameter(t *testing.T) {
	t.Parallel()
	var rawQuery, search string
	var auth, cookie string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawQuery = r.URL.RawQuery
		search = r.URL.Query().Get("search")
		auth = r.Header.Get("Authorization")
		cookie = r.Header.Get("Cookie")
		fmt.Fprint(w, testArmor)
	}))
	t.Cleanup(ts.Close)
	c := pks.New(pks.Options{BaseURL: ts.URL})
	if _, err := c.Lookup(context.Background(), "a&b=c#d%e@f"); err != nil {
		t.Fatal(err)
	}
	if search != "a&b=c#d%e@f" {
		t.Errorf("search = %q, want the address round-tripped", search)
	}
	for _, want := range []string{"%26", "%3D", "%23", "%25", "%40"} {
		if !strings.Contains(rawQuery, want) {
			t.Errorf("raw query %q misses the escaped %s", rawQuery, want)
		}
	}
	if auth != "" || cookie != "" {
		t.Errorf("the lookup sent Authorization=%q Cookie=%q; it must be unauthenticated", auth, cookie)
	}
}

func TestLookupRateLimitedWithoutRetryAfter(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(429) // no Retry-After: no wait
	}))
	t.Cleanup(ts.Close)
	var slept []time.Duration
	c := pks.New(pks.Options{
		BaseURL: ts.URL,
		Sleep: func(ctx context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
	})
	_, err := c.Lookup(context.Background(), "bob@example.org")
	var he *pks.HTTPError
	if !errors.As(err, &he) || he.Status != 429 {
		t.Errorf("err = %v, want *HTTPError{429}", err)
	}
	if calls.Load() != 2 {
		t.Errorf("requests = %d, want 2 (one immediate retry)", calls.Load())
	}
	if len(slept) != 1 || slept[0] != 0 {
		t.Errorf("slept = %v, want one zero wait", slept)
	}
}

func TestLookupRefusesALongRetryWait(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "3600") // an hour: over the cap
		w.WriteHeader(429)
	}))
	t.Cleanup(ts.Close)
	var slept []time.Duration
	c := pks.New(pks.Options{
		BaseURL: ts.URL,
		Sleep: func(ctx context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
	})
	_, err := c.Lookup(context.Background(), "bob@example.org")
	var he *pks.HTTPError
	if !errors.As(err, &he) || he.Status != 429 || he.RetryAfter != time.Hour {
		t.Errorf("err = %v, want *HTTPError{429, 1h}", err)
	}
	if calls.Load() != 1 {
		t.Errorf("requests = %d, want 1 (no early retry)", calls.Load())
	}
	if len(slept) != 0 {
		t.Errorf("slept = %v, want no wait", slept)
	}
}

func TestLookupTimesOut(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, testArmor)
	}))
	t.Cleanup(ts.Close)
	c := pks.New(pks.Options{
		BaseURL: ts.URL,
		HTTP:    &http.Client{Timeout: 50 * time.Millisecond},
	})
	_, err := c.Lookup(context.Background(), "bob@example.org")
	if err == nil || errors.Is(err, pks.ErrNotFound) {
		t.Errorf("err = %v, want a timeout error", err)
	}
}

func TestLookupSendsNoCookiesEvenWithAJarredClient(t *testing.T) {
	t.Parallel()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	var cookies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookies = append(cookies, r.Header.Get("Cookie"))
		w.Header().Add("Set-Cookie", "Session-Id=abc; Path=/")
		fmt.Fprint(w, testArmor)
	}))
	t.Cleanup(ts.Close)
	c := pks.New(pks.Options{BaseURL: ts.URL, HTTP: &http.Client{Jar: jar}})
	for i := 0; i < 2; i++ {
		if _, err := c.Lookup(context.Background(), "bob@example.org"); err != nil {
			t.Fatal(err)
		}
	}
	for i, ck := range cookies {
		if ck != "" {
			t.Errorf("request %d sent Cookie %q; the lookup keeps no jar", i, ck)
		}
	}
}
