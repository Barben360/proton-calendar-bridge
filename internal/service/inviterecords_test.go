package service

import (
	"context"
	"testing"
	"time"
)

// A record waits at most its own limit and what its run has left; what one
// spends, the next lack.
func TestRecordContext(t *testing.T) {
	limitOf := func(t *testing.T, ctx context.Context, want time.Duration) (done func()) {
		t.Helper()
		from := time.Now()
		rec, done := recordContext(ctx)
		to := time.Now()
		if end, ok := rec.Deadline(); !ok || end.Before(from.Add(want)) || end.After(to.Add(want)) {
			t.Errorf("a record may take until %v (%t), want %s from now", end, ok, want)
		}
		return done
	}
	limitOf(t, t.Context(), answersLogTimeout)()

	l := &Local{records: answersLogTimeout + 4*time.Second}
	ctx := l.withRecordBudget(t.Context())
	if l.withRecordBudget(ctx) != ctx {
		t.Error("a save's run has another budget than the save")
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	b, _ := ctx.Value(recordBudgetKey{}).(*recordBudget)
	done := limitOf(t, ended, answersLogTimeout) // a caller that hung up stops no record
	time.Sleep(20 * time.Millisecond)
	done()
	if b.left > l.records-20*time.Millisecond {
		t.Errorf("%s are left of %s after a record of 20ms", b.left, l.records)
	}
	b.left = 4 * time.Second
	limitOf(t, ended, b.left)()
	b.left = -time.Second
	limitOf(t, ended, 0)()
}
