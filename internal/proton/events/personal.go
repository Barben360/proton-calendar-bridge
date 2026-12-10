package events

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/Barben360/proton-calendar-bridge/internal/proton/api"
)

// personalBody is the body of PUT …/events/{id}/personal: the row's alarms
// and colour for this member, and nothing of the event's card. The shape
// is the research's (2026-12-08, Proton's web app read, never copied); E20
// step 10 measures it live.
type personalBody struct {
	Notifications NotificationList
	// Color is the member's colour of the row, sent as the caller gives
	// it (null when absent). Whether Proton reads null as "keep the row's"
	// or as "no colour" is not measured, so a caller re-sends the row's.
	Color Optional[string]
}

// PutPersonal writes the alarms of row eventID alone, as Proton's apps do
// for an invitation (design §6.1): {"Notifications": n, "Color": color},
// no card part, so another author's parts are never re-signed or
// re-encrypted. color is the row's own colour, re-sent unchanged (the
// service's rowColor: null when the row has none); absent is sent null.
// An empty or nil n is [] (no alarm), never null (the calendar's
// defaults). It is sent once, never retried (PutOnce), and its errors are
// Sync's: ErrAmbiguous when it may have been applied without a usable
// answer, an *api.Error for a refusal, a plain error (api.ErrNotSent) when
// nothing left.
func PutPersonal(ctx context.Context, c *api.Client, calID, eventID string, n NotificationList, color Optional[string]) error {
	if calID == "" || eventID == "" {
		return errors.New("writing an event's alarms: empty calendar or event ID")
	}
	path := "/calendar/v1/" + url.PathEscape(calID) + "/events/" + url.PathEscape(eventID) + "/personal"
	if err := c.PutOnce(ctx, path, personalBody{Notifications: n, Color: color}, nil); err != nil {
		if api.MayHaveApplied(err) {
			return fmt.Errorf("%w: %w", ErrAmbiguous, err)
		}
		return fmt.Errorf("writing an event's alarms: %w", err)
	}
	return nil
}
