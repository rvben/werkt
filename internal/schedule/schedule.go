// Package schedule reads the cron expressions of schedule triggers.
package schedule

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// InvalidError reports a cron expression that cannot be read or that has no date
// in the next five years. Every host gives the same answer: a time zone that this
// host cannot load is a different error.
type InvalidError struct{ reason string }

func (e InvalidError) Error() string { return e.reason }

// Next returns the first time after the given one at which the cron expression
// fires, in the location of that time.
func Next(expression string, after time.Time) (time.Time, error) {
	// The cron library panics on a time zone without a space behind it, and it
	// only looks for a space, not for a tab.
	zone, _, spaced := strings.Cut(expression, " ")
	if strings.HasPrefix(zone, "TZ=") || strings.HasPrefix(zone, "CRON_TZ=") {
		if !spaced {
			return time.Time{}, InvalidError{fmt.Sprintf("a space and the cron fields must follow the time zone: %q", expression)}
		}
		_, name, _ := strings.Cut(zone, "=")
		if _, err := time.LoadLocation(name); err != nil {
			return time.Time{}, err
		}
	}
	parsed, err := cron.ParseStandard(expression)
	if err != nil {
		return time.Time{}, InvalidError{err.Error()}
	}
	// The cron library looks five years ahead and returns the zero time when it
	// finds nothing, as for 31 February.
	next := parsed.Next(after)
	if next.IsZero() {
		return time.Time{}, InvalidError{"its date never occurs"}
	}
	return next, nil
}
