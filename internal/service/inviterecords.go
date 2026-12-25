package service

// What the records of a save that emails guests may take of its time.

import (
	"context"
	"time"
)

// inviteRecords bounds the records of one run in its journal and the activity,
// all together (ruling R29): however many emails it sends, and each makes three,
// a record waits for its file's lock no longer than what is left of it.
const inviteRecords = 90 * time.Second

// recordBudget is what is left of inviteRecords to a run.
type recordBudget struct {
	left time.Duration
	now  func() time.Time // time.Now, but in a test
}

// limit is how long the next record may take: answersLogTimeout and, in a run (b
// not nil), no more than what is left to it.
func (b *recordBudget) limit() time.Duration {
	if b == nil {
		return answersLogTimeout
	}
	return min(answersLogTimeout, max(b.left, 0))
}

type recordBudgetKey struct{}

// withRecordBudget is ctx for a save that emails guests, or its run taken up,
// whose records share l.records (inviteRecords): ctx itself if they do already.
func (l *Local) withRecordBudget(ctx context.Context) context.Context {
	if ctx.Value(recordBudgetKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, recordBudgetKey{}, &recordBudget{left: l.records, now: time.Now})
}

// recordContext is ctx for one record, made even when ctx is cancelled, within its
// budget's limit. Past it a record is made only if its file is free at once. done
// ends it.
func recordContext(ctx context.Context) (rec context.Context, done func()) {
	b, _ := ctx.Value(recordBudgetKey{}).(*recordBudget)
	rec, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.limit())
	if b == nil {
		return rec, cancel
	}
	start := b.now()
	return rec, func() {
		cancel()
		b.left -= b.now().Sub(start)
	}
}
