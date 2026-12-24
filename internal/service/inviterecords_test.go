package service

import (
	"context"
	"testing"
	"time"
)

// A record waits at most its own limit and what its run has left; what one
// spends, the next lack.
func TestRecordContext(t *testing.T) {
	if got := (*recordBudget)(nil).limit(); got != answersLogTimeout {
		t.Errorf("a record out of a run may take %s, want %s", got, answersLogTimeout)
	}
	l := &Local{records: answersLogTimeout + 4*time.Second}
	ctx := l.withRecordBudget(t.Context())
	if l.withRecordBudget(ctx) != ctx {
		t.Error("a save's run has another budget than the save")
	}
	b, _ := ctx.Value(recordBudgetKey{}).(*recordBudget)
	clock := testNow
	b.now = func() time.Time { return clock }
	ended, cancel := context.WithCancel(ctx)
	cancel()
	for i, c := range []struct{ limit, takes time.Duration }{
		{answersLogTimeout, answersLogTimeout - time.Second},
		{5 * time.Second, 3 * time.Second},
		{2 * time.Second, 6 * time.Second}, // its file came late
		{0, 0},
	} {
		if got := b.limit(); got != c.limit {
			t.Errorf("record %d may take %s, want %s", i+1, got, c.limit)
		}
		rec, done := recordContext(ended)
		if _, ok := rec.Deadline(); !ok || c.limit > 0 && rec.Err() != nil {
			t.Errorf("record %d: deadline %t, %v; want one, and that a caller that hung up stops no record", i+1, ok, rec.Err())
		}
		clock = clock.Add(c.takes)
		done()
	}
}
