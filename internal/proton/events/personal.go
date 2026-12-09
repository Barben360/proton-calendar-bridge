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
	// Color is always sent null: the row keeps its colour.
	Color *string
}

// PutPersonal writes the alarms of row eventID alone, as Proton's apps do
// for an invitation (design §6.1): {"Notifications": n, "Color": null}, no
// card part, so another author's parts are never re-signed or re-encrypted.
// An empty or nil n is [] (no alarm), never null (the calendar's defaults).
// It is sent once, never retried (PutOnce), and its errors are Sync's:
// ErrAmbiguous when it may have been applied without a usable answer, an
// *api.Error for a refusal, a plain error (api.ErrNotSent) when nothing
// left.
func PutPersonal(ctx context.Context, c *api.Client, calID, eventID string, n NotificationList) error {
	if calID == "" || eventID == "" {
		return errors.New("writing an event's alarms: empty calendar or event ID")
	}
	path := "/calendar/v1/" + url.PathEscape(calID) + "/events/" + url.PathEscape(eventID) + "/personal"
	if err := c.PutOnce(ctx, path, personalBody{Notifications: n}, nil); err != nil {
		if ambiguous(err) {
			return fmt.Errorf("%w: %w", ErrAmbiguous, err)
		}
		return fmt.Errorf("writing an event's alarms: %w", err)
	}
	return nil
}
