package service_test

import (
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// gopenpgp's clock stands still between two updates, and a key made after
// it is not valid yet: a calendar made while Serve runs could not be
// written to until a login or a session renewal moved the clock. Not
// parallel: the key generation offset is the whole process's.
func TestWriteToACalendarMadeWhileServing(t *testing.T) {
	r := newRig(t, protontest.Options{}, nil)
	r.start(t)
	time.Sleep(2100 * time.Millisecond)                    // the Date header counts whole seconds
	t.Cleanup(func() { crypto.SetKeyGenerationOffset(0) }) // runs even when the test fails midway
	crypto.SetKeyGenerationOffset(time.Now().Unix() - crypto.GetUnixTime())
	r.cal = r.f.AddCalendar(r.f.Username, protontest.Calendar{Name: "Late"})
	r.s.next(t, false)
	if _, err := r.put(t, "late@x.ics", newEvent("late@x", "Late"), service.Precondition{IfNoneMatchAny: true}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	if n := len(r.proton(t, "late@x")); n != 1 {
		t.Fatalf("Proton holds %d rows of late@x, want 1", n)
	}
}
