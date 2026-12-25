// Package schedule reads the cron expressions of schedule triggers.
package schedule

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Next returns the first time after the given one at which the cron expression
// fires, in the location of that time.
func Next(expression string, after time.Time) (time.Time, error) {
	// The cron library panics on a time zone without a space behind it, and it
	// only looks for a space, not for a tab.
	zoned := strings.HasPrefix(expression, "TZ=") || strings.HasPrefix(expression, "CRON_TZ=")
	if zoned && !strings.Contains(expression, " ") {
		return time.Time{}, fmt.Errorf("a space and the cron fields must follow the time zone: %q", expression)
	}
	parsed, err := cron.ParseStandard(expression)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.Next(after), nil
}
