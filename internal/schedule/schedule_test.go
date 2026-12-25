package schedule

import (
	"strings"
	"testing"
	"time"
)

var friday = time.Date(2027, time.January, 1, 7, 30, 0, 0, time.UTC)

func TestNextReturnsTheFirstOccurrence(t *testing.T) {
	amsterdam, err := time.LoadLocation("Europe/Amsterdam")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		expression string
		after      time.Time
		want       string
	}{
		{"0 8 * * *", friday, "2027-01-01T08:00:00Z"},
		{"0 8 * * *", friday.In(amsterdam), "2027-01-02T08:00:00+01:00"},
		{"TZ=Europe/Amsterdam 0 8 * * *", friday, "2027-01-02T07:00:00Z"},
		{"CRON_TZ=UTC 0 8 * * *", friday, "2027-01-01T08:00:00Z"},
		{"@daily", friday, "2027-01-02T00:00:00Z"},
		{"@every 1h", friday, "2027-01-01T08:30:00Z"},
	} {
		next, err := Next(test.expression, test.after)
		if err != nil {
			t.Errorf("Next(%q) error = %v", test.expression, err)
			continue
		}
		if got := next.Format(time.RFC3339); got != test.want {
			t.Errorf("Next(%q) = %s, want %s", test.expression, got, test.want)
		}
	}
}

func TestNextRejectsExpressionsItCannotRead(t *testing.T) {
	for expression, want := range map[string]string{
		"":                           "empty spec",
		"0 8 * *":                    "expected exactly 5 fields",
		"0 25 * * *":                 "end of range (25)",
		"TZ=Mars/Olympus 0 8 * * *":  "unknown time zone Mars/Olympus",
		"TZ=UTC ":                    "expected exactly 5 fields",
		"TZ=UTC":                     "must follow the time zone",
		"CRON_TZ=Europe/Amsterdam":   "must follow the time zone",
		"TZ=":                        "must follow the time zone",
		"TZ=UTC\t0\t8\t*\t*\t*":      "must follow the time zone",
		"CRON_TZ=UTC\n0\n8\n*\n*\n*": "must follow the time zone",
	} {
		next, err := Next(expression, friday)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Next(%q) = %s, %v; want an error with %q", expression, next, err, want)
		}
	}
}
