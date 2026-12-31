package service_test

import (
	"testing"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/protontest"
	"github.com/Barben360/proton-calendar-bridge/internal/service"
)

// An event Proton's Android app saved with a space at the end of a line is
// signed without that space: it is served unmarked and can be edited, which
// reuses its session keys, and the edit is signed over its exact bytes. The
// same event signed by a stranger stays marked and refused.
func TestEditAnEventProtonAndroidSigned(t *testing.T) {
	t.Parallel()
	seed := func(f *protontest.Fake, cal string) {
		f.AddEvent(cal, protontest.Event{UID: "phone@x", Start: base, End: base + 3600, AndroidSigned: true, Card: card("phone@x", "School ", base, "DESCRIPTION:Bring lunch\t")})
		f.AddEvent(cal, protontest.Event{UID: "forged@x", Start: base, End: base + 3600, AndroidSigned: true, ForeignKey: true, Card: card("forged@x", "School ", base)})
	}
	r := newRig(t, protontest.Options{}, seed).start(t)
	obj := r.object(t, "phone@x")
	contains(t, "the phone's event", obj.Data, "SUMMARY:School \r\n")
	lacks(t, "the phone's event", obj.Data, "X-PCB-INTEGRITY")
	if _, err := r.put(t, "phone@x.ics", edit(t, obj.Data, "SUMMARY:School ", "SUMMARY:School trip "), service.Precondition{IfMatch: obj.ETag}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	got := r.object(t, "phone@x")
	contains(t, "the edited event", got.Data, "SUMMARY:School trip \r\n", "DESCRIPTION:Bring lunch\t\r\n")
	lacks(t, "the edited event", got.Data, "X-PCB-INTEGRITY")

	calls := r.sendCalls()
	forged := r.object(t, "forged@x")
	contains(t, "a stranger's signature", forged.Data, "X-PCB-INTEGRITY:unverified")
	if _, err := r.put(t, "forged@x.ics", edit(t, forged.Data, "SUMMARY:School ", "SUMMARY:Changed "), service.Precondition{IfMatch: forged.ETag}); err == nil {
		t.Error("an event signed by a stranger was edited")
	}
	if n := r.sendCalls(); n != calls {
		t.Errorf("%d write requests for the refused edit, want none", n-calls)
	}
}
