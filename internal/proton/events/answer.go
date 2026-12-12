package events

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

// The attendee statuses Proton stores on an attendee row (the same numbers
// as the Attendees column of a listed row).
const (
	StatusNeedsAction = 0
	StatusTentative   = 1
	StatusDeclined    = 2
	StatusAccepted    = 3
)

// upgradeBody is the body of PUT …/events/{id}/upgrade: the row's shared
// session key wrapped to the calendar key. The shape is the research's
// (Proton's web app read, never copied); E20 measures it live.
type upgradeBody struct {
	SharedKeyPacket string
}

// attendeeBody is the body of PUT …/events/{id}/attendees/{attendeeID}. No
// Comment: pcb sends the comment in the REPLY email only.
type attendeeBody struct {
	Status     int
	UpdateTime int64
}

// Upgrade turns an auto-added row (its shared session key wrapped to our
// address key, AddressKeyPacket) into one wrapped to the calendar key, the
// step Proton's apps take before the member's first answer. sharedKeyPacket
// is the base64 packet (cards.Rewrap). It is sent once, never retried
// (PutOnce); its errors are PutPersonal's: ErrAmbiguous when it may have
// been applied without a usable answer, an *api.Error for a refusal, a plain
// error (api.ErrNotSent) when nothing left.
func Upgrade(ctx context.Context, c *api.Client, calID, eventID, sharedKeyPacket string) error {
	if calID == "" || eventID == "" || sharedKeyPacket == "" {
		return errors.New("upgrading an event: empty calendar, event or key packet")
	}
	if err := c.PutOnce(ctx, eventPath(calID, eventID)+"/upgrade", upgradeBody{SharedKeyPacket: sharedKeyPacket}, nil); err != nil {
		return answerErr("upgrading an event", err)
	}
	return nil
}

// PutAttendeeStatus records the member's answer on its attendee row:
// {"Status": status, "UpdateTime": updateTime} (unix seconds), sent once,
// never retried (PutOnce). Errors are Upgrade's.
func PutAttendeeStatus(ctx context.Context, c *api.Client, calID, eventID, attendeeID string, status int, updateTime int64) error {
	if calID == "" || eventID == "" || attendeeID == "" {
		return errors.New("writing an attendee's status: empty calendar, event or attendee ID")
	}
	path := eventPath(calID, eventID) + "/attendees/" + url.PathEscape(attendeeID)
	if err := c.PutOnce(ctx, path, attendeeBody{Status: status, UpdateTime: updateTime}, nil); err != nil {
		return answerErr("writing an attendee's status", err)
	}
	return nil
}

func eventPath(calID, eventID string) string {
	return "/calendar/v1/" + url.PathEscape(calID) + "/events/" + url.PathEscape(eventID)
}

func answerErr(what string, err error) error {
	if api.MayHaveApplied(err) {
		return fmt.Errorf("%w: %w", ErrAmbiguous, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}
