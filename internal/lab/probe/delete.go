package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"

	"github.com/Barben360/proton-calendar-bridge/internal/exitcode"
	"github.com/Barben360/proton-calendar-bridge/internal/lab/session"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/calendar"
	"github.com/Barben360/proton-calendar-bridge/internal/proton/events"
)

// uidHash is the first 12 hex digits of the SHA-256 of uid, the uid_hash
// invitation-rows prints.
func uidHash(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(sum[:])[:12]
}

// DeleteEvent deletes the row eventID of calID with events/sync, the call
// pcb's own deletes make (events.Sync with a Delete op): the clean-up of a
// test leftover pcb refuses to delete, such as an invitation. The row is
// read first and its UID must hash to wantHash (invitation-rows' uid_hash),
// so a wrong row ID deletes nothing. No key is unlocked: a delete seals
// nothing. It writes, so the caller asks for --yes first.
func DeleteEvent(ctx context.Context, s *session.Session, calID, eventID, wantHash string) (Answer, error) {
	hc, st := newRecorder()
	c, err := s.API(hc, nil)
	if err != nil {
		return Answer{}, err
	}
	var row struct{ Event struct{ UID string } }
	if err := c.Get(ctx, "/calendar/v1/"+url.PathEscape(calID)+"/events/"+url.PathEscape(eventID), nil, &row); err != nil {
		return Answer{}, fmt.Errorf("reading the event: %w", err)
	}
	if got := uidHash(row.Event.UID); got != wantHash {
		return Answer{}, &exitcode.Error{Code: exitcode.Usage,
			Err: fmt.Errorf("event %s: its UID hash is %s, not %s: nothing deleted", eventID, got, wantHash)}
	}
	cals, err := calendar.List(ctx, c)
	if err != nil {
		return Answer{}, err
	}
	member := ""
	for _, cal := range cals {
		if cal.ID == calID {
			member = cal.MemberID
		}
	}
	if member == "" {
		return Answer{}, &exitcode.Error{Code: exitcode.Usage,
			Err: fmt.Errorf("calendar %s is not one of the account's (or lists no member): nothing deleted", calID)}
	}
	res, err := events.Sync(ctx, c, calID, member, []events.Op{{Delete: &events.Delete{ID: eventID}}})
	if err != nil {
		return answerOf(err), nil
	}
	return Answer{Status: st.status(), Code: res[0].Code}, nil
}
