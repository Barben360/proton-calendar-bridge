package pks

import (
	"net/http"
	"net/http/cookiejar"
	"testing"
	"time"
)

// TestNewEnforcesTimeoutAndDropsJar pins the constructor's hardening of a
// caller-provided client: the lookup stays unauthenticated and bounded
// whatever client is passed. (White-box: the fields are unexported.)
func TestNewEnforcesTimeoutAndDropsJar(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := New(Options{BaseURL: "https://keys.example", HTTP: &http.Client{Jar: jar}})
	if c.o.HTTP.Timeout != defaultTimeout {
		t.Errorf("Timeout = %v, want the enforced %v", c.o.HTTP.Timeout, defaultTimeout)
	}
	if c.o.HTTP.Jar != nil {
		t.Error("Jar kept: the lookup must stay unauthenticated")
	}
	// A caller-set timeout is kept, not overridden.
	c2 := New(Options{BaseURL: "https://keys.example", HTTP: &http.Client{Timeout: 5 * time.Second}})
	if c2.o.HTTP.Timeout != 5*time.Second {
		t.Errorf("Timeout = %v, want the caller's 5s kept", c2.o.HTTP.Timeout)
	}
	// The caller's client is left as it was (the copy takes the overrides).
	orig := &http.Client{Jar: jar}
	_ = New(Options{BaseURL: "https://keys.example", HTTP: orig})
	if orig.Jar == nil || orig.CheckRedirect != nil {
		t.Error("the caller's client was modified")
	}
}
