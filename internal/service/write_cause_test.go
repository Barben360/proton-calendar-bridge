package service

import (
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"
)

// A cause may quote the value it could not read, which may be an event's.
func TestLoggedCauseHidesQuotedValues(t *testing.T) {
	t.Parallel()
	_, timeErr := time.Parse(time.RFC3339, `Dinner with "Sam"`)
	_, numErr := strconv.Atoi("Dinner")
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("wrapping it to the calendar key failed"), "wrapping it to the calendar key failed"},
		{fmt.Errorf("sealing: %w", numErr), `sealing: strconv.Atoi: parsing "…": invalid syntax`},
		{fmt.Errorf("DTSTART %q of %q", `a "Dinner"`, "Lunch"), `DTSTART "…" of "…"`},
		{timeErr, `parsing time "…" as "…": cannot parse "…" as "…"`},
		{errors.New(`an unclosed "Dinner`), `an unclosed "…"`},
	} {
		if got := loggedCause(tc.err); got != tc.want {
			t.Errorf("loggedCause(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
