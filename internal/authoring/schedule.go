package authoring

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rvben/werkt/internal/schedule"
)

// ErrUnclearSchedule reports a request for a schedule that Werkt cannot read
// with certainty. Drafting stops there, because a guessed cadence or another
// trigger type would look like a working draft.
var ErrUnclearSchedule = errors.New("the schedule in the request is unclear")

func unclearSchedule(reason string) error {
	return fmt.Errorf(`%w: %s. Name one repetition and one time, such as "every Monday at 08:00" or "op de eerste dag van elke maand om 08:00", or set the schedule with --cron "MINUTE HOUR DAY MONTH WEEKDAY". If the automation should not run on a schedule, say in the request what starts it`, ErrUnclearSchedule, reason)
}

func validateCron(expression string) error {
	// A manifest may also hold "@daily" or a "TZ=" prefix, but a draft keeps its
	// timezone in a field of its own.
	if len(strings.Fields(expression)) != 5 {
		return errors.New("invalid cron schedule: it must have the five fields MINUTE HOUR DAY MONTH WEEKDAY")
	}
	next, err := schedule.Next(expression, time.Now())
	if err != nil {
		return fmt.Errorf("invalid cron schedule: %w", err)
	}
	if next.IsZero() {
		return errors.New("invalid cron schedule: its date never occurs")
	}
	return nil
}

// scheduleTrigger reads the schedule from the request and repeats it as a
// warning, so that whoever reviews the draft sees what was understood.
func scheduleTrigger(intent, timezone string) (Trigger, []string, error) {
	expression, timeAssumed, err := readSchedule(intent, timezone)
	if err != nil {
		return Trigger{}, nil, err
	}
	warning := fmt.Sprintf("Werkt read the schedule in the request as cron %q in timezone %s; check it before deployment.", expression, timezone)
	if timeAssumed {
		warning += " The request names no time, so 09:00 is assumed."
	}
	return Trigger{ID: "scheduled", Type: "schedule", Cron: expression, Timezone: timezone}, []string{warning}, nil
}

const unreadTime = `it holds a number or a word that may be the time; write the time as "at 16:30"`

type clock struct {
	hour, minute int
	// exact is set when the text itself says which half of the day is meant.
	exact bool
	// midnight is set for the word, which can mean either end of a day.
	midnight bool
}

type scheduleReader struct {
	text        string
	repetitions map[string]bool // day, month, and weekday fields, or a whole interval
	interval    bool
	parts       map[string]bool
	clocks      []clock
	problem     string
}

func newScheduleReader(intent string) *scheduleReader {
	return &scheduleReader{text: normalizeIntent(intent), repetitions: map[string]bool{}, parts: map[string]bool{}}
}

// readSchedule turns the one repetition and the one time in a request into a
// cron expression. A timing word that remains after that, and that does not
// describe data, is an error, because the schedule would silently miss it.
func readSchedule(intent, timezone string) (expression string, timeAssumed bool, err error) {
	reader := newScheduleReader(intent)
	undated := undatedWord.MatchString(reader.text)
	reader.readRepetitions()
	reader.dropDataPhrases()
	reader.readWeakRepetitions()
	if numberPurpose.MatchString(reader.text) {
		reader.refuse(unreadTime)
	}
	reader.readClocks(bareClockPhrases)
	if !numberLimit.MatchString(reader.text) {
		reader.readClocks(closingClock)
	}
	reader.text = numberAfterCadence.ReplaceAllString(reader.text, "${1}"+timeMark)
	reader.text = numberBeforeCadence.ReplaceAllString(reader.text, timeMark+"${1}")
	reader.checkZone(timezone)
	reader.checkRepetition(undated)
	reader.checkLeftovers()
	repetition := anyKey(reader.repetitions)
	var at clock
	if !reader.interval {
		at = reader.time(repetition)
	}
	if reader.problem != "" {
		return "", false, unclearSchedule(reader.problem)
	}
	if reader.interval {
		return repetition, false, nil
	}
	return fmt.Sprintf("%d %d %s", at.minute, at.hour, repetition), len(reader.clocks) == 0, nil
}

// namesRepetition reports whether the request states a repetition, readable or
// not. A word such as "daily" does not count, because it may describe a report.
func namesRepetition(intent string) bool {
	reader := newScheduleReader(intent)
	reader.readRepetitions()
	return len(reader.repetitions) > 0 || words(everyWord+` (?:[a-z0-9]+ )?(?:`+unitName+`|`+weekdayName+`)`).MatchString(reader.text)
}

func normalizeIntent(intent string) string {
	text := strings.NewReplacer(
		cadenceMark, " ", timeMark, " ", partMark, " ", numberMark, " ", dataMark, " ", "\u2019", "'", "\u2018", "'", "\u2013", "-", "\u2014", " - ",
		"é", "e", "è", "e", "ë", "e", "ï", "i", "a.m.", "am", "p.m.", "pm", "a.m", "am", "p.m", "pm",
	).Replace(strings.ToLower(intent))
	text = strings.Join(strings.Fields(text), " ")
	// "Friday's orders" describes data, so its weekday must not read as timing.
	// Without such a noun behind it, "Friday's" is a plural.
	text = possessive.ReplaceAllStringFunc(text, func(match string) string {
		owner, noun, _ := strings.Cut(match, "'s")
		if noun == "" || len(findWeekdays(owner)) > 0 && !dataNoun.MatchString(noun+" ") {
			return owner + "s" + noun
		}
		return owner + "_s" + noun
	})
	return purposeClause.ReplaceAllStringFunc(text, func(match string) string {
		if everyOther.MatchString(match) && !purposeOfPeriod.MatchString(match) {
			return match
		}
		return "om_" + strings.TrimPrefix(match, "om")
	})
}

// replace swaps every match for the result of use, which gets the submatches
// and the text on both sides.
func (r *scheduleReader) replace(pattern *regexp.Regexp, use func(match []string, before, after string) string) {
	var result strings.Builder
	end := 0
	for _, bounds := range pattern.FindAllStringSubmatchIndex(r.text, -1) {
		match := make([]string, len(bounds)/2)
		for index := range match {
			if start := bounds[2*index]; start >= 0 {
				match[index] = r.text[start:bounds[2*index+1]]
			}
		}
		result.WriteString(r.text[end:bounds[0]])
		result.WriteString(use(match, result.String(), r.text[bounds[1]:]))
		end = bounds[1]
	}
	r.text = result.String() + r.text[end:]
}

func (r *scheduleReader) refuse(reason string) {
	if r.problem == "" {
		r.problem = reason
	}
}

func (r *scheduleReader) repeat(pattern *regexp.Regexp, fields func(match []string) string) {
	r.replace(pattern, func(match []string, _, _ string) string {
		r.repetitions[fields(match)] = true
		return cadenceMark
	})
}

func (r *scheduleReader) readRepetitions() {
	for _, pattern := range amountPhrases {
		r.dropData(pattern, false)
	}
	r.repeat(intervalPhrase, func(match []string) string { return r.intervalFields(match[1], match[2]) })
	r.readClocks(clockPhrases)
	r.replace(namedClock, func(match []string, _, _ string) string {
		midnight := match[2] == "midnight" || match[2] == "middernacht"
		at := clock{hour: 12, exact: true, midnight: midnight}
		if midnight {
			at.hour = 0
		}
		r.clocks = append(r.clocks, at)
		return markClock(match[1])
	})
	r.repeat(monthPhrase, func(match []string) string { return r.monthDayFields(match[1] + match[2] + match[3]) })
	r.repeat(workweekPhrase, func(match []string) string {
		r.readParts(match[0])
		return weekdayRangeFields(match[1])
	})
	r.repeat(weekdayPhrase, func(match []string) string {
		r.readParts(match[0])
		return "* * " + cronList(findWeekdays(match[0]))
	})
	r.repeat(dayPhrase, func(match []string) string {
		r.readParts(match[0])
		return "* * *"
	})
	r.replace(timedRange, func(match []string, _, _ string) string {
		r.repetitions[weekdayRangeFields(match[1])] = true
		return cadenceMark + match[2]
	})
	r.replace(timedWeek, func(match []string, _, _ string) string {
		r.readParts(match[1])
		r.repetitions["* * "+cronList(findWeekdays(match[1]))] = true
		return cadenceMark + match[2]
	})
	r.replace(partPhrase, func(match []string, _, _ string) string {
		r.readParts(match[0])
		return partMark
	})
}

// readWeakRepetitions accepts "daily" or "hourly" as the cadence when nothing
// else sets it.
func (r *scheduleReader) readWeakRepetitions() {
	firstClause := clauseEnd.Split(r.text, 2)[0]
	if len(r.repetitions) > 0 || otherStart.MatchString(r.text) || startWord.MatchString(firstClause) {
		return
	}
	r.repeat(dailyWord, func([]string) string { return "* * *" })
	r.repeat(hourlyWord, func([]string) string { return r.intervalFields("", "hour") })
}

func (r *scheduleReader) dropDataPhrases() {
	for _, pattern := range attachedPhrases {
		r.dropData(pattern, true)
	}
	for _, pattern := range dataPhrases {
		r.dropData(pattern, false)
	}
	r.replace(descriptionPhrase, func(match []string, before, _ string) string {
		determiner, repeated, noun := match[1]+match[4]+match[7], match[2]+match[5]+match[8], match[3]+match[6]+match[9]
		weak := len(r.repetitions) == 0 && dailyWord.MatchString(repeated)
		joined := determiner == "" && regexp.MustCompile(`\b(?:and|en|or|of|also|ook) $`).MatchString(before)
		if weak || joined || exception.MatchString(before) || notANoun.MatchString(noun) {
			return match[0]
		}
		return determiner + dataMark + noun
	})
}

// dropData removes phrases that describe data. An attached phrase needs a word
// for data directly in front of it.
func (r *scheduleReader) dropData(pattern *regexp.Regexp, attached bool) {
	r.replace(pattern, func(match []string, before, _ string) string {
		if limitBefore.MatchString(before) || attached && (!dataNoun.MatchString(before) || exception.MatchString(before)) {
			return match[0]
		}
		return dataMark
	})
}

func (r *scheduleReader) intervalFields(amount, unit string) string {
	r.interval = true
	size := 1
	if amount != "" {
		size = parseNumber(amount)
	}
	switch {
	case strings.HasPrefix(unit, "half"):
		size *= 30
	case strings.HasPrefix(unit, "quarter"), unit == "kwartier":
		size *= 15
	case strings.HasPrefix(unit, "hour"), strings.HasPrefix(unit, "u"):
		size *= 60
	}
	switch {
	case size == 1:
		return "* * * * *"
	case size == 60:
		return "0 * * * *"
	case size > 1 && size < 60 && 60%size == 0:
		return fmt.Sprintf("*/%d * * * *", size)
	case size > 60 && size < 24*60 && size%60 == 0 && 24*60%size == 0:
		return fmt.Sprintf("0 */%d * * *", size/60)
	}
	r.refuse("the interval does not divide an hour or a day evenly")
	return ""
}

func (r *scheduleReader) monthDayFields(phrase string) string {
	var days []int
	for _, value := range regexp.MustCompile(`\d+|first|eerste`).FindAllString(phrase, -1) {
		day := parseNumber(value)
		if day < 1 || day > 28 {
			r.refuse("not every month has the day it names")
		}
		days = append(days, day)
	}
	return cronList(days) + " * *"
}

func weekdayRangeFields(phrase string) string {
	first, last := 1, 5
	if limits := findWeekdays(phrase); len(limits) == 2 {
		first, last = limits[0], limits[1]
	}
	var days []int
	for offset := range (last-first+7)%7 + 1 {
		days = append(days, (first+offset)%7)
	}
	return "* * " + cronList(days)
}

func (r *scheduleReader) readParts(phrase string) {
	for part, names := range map[string]string{
		"morning": `morning|ochtend|morgen`, "afternoon": `afternoon|middag`, "evening": `evening|avond`, "night": `night|nacht`,
	} {
		if regexp.MustCompile(names).MatchString(phrase) {
			r.parts[part] = true
		}
	}
}

func (r *scheduleReader) readClocks(patterns []*regexp.Regexp) {
	for _, pattern := range patterns {
		r.replace(pattern, func(match []string, _, _ string) string {
			before, preposition, meridiem, after := match[1], match[2], match[5], match[6]
			at := clock{hour: parseNumber(match[3]), exact: meridiem != "" || strings.HasPrefix(match[3], "0")}
			at.exact = at.exact || at.hour > 12
			if match[4] != "" {
				at.minute = parseNumber(match[4])
			}
			if at.hour > 23 || (meridiem != "" && (at.hour < 1 || at.hour > 12)) {
				r.refuse("it names a time that does not exist")
			}
			if meridiem != "" {
				at.hour %= 12
			}
			if meridiem == "pm" {
				at.hour += 12
			}
			r.clocks = append(r.clocks, at)
			return before + markClock(preposition) + after
		})
	}
}

// markClock keeps a time without "at" or "om" apart, because "before 08:00" and
// "orders over 12:00" do not say when to run.
func markClock(preposition string) string {
	if preposition == "" {
		return numberMark
	}
	return timeMark
}

func (r *scheduleReader) checkZone(timezone string) {
	const zoneProblem = "it names a timezone, which belongs in --timezone"
	r.replace(zoneName, func(match []string, _, _ string) string {
		if !strings.EqualFold(match[1], timezone) {
			r.refuse(zoneProblem)
		}
		return dataMark
	})
	if placeOfTime.MatchString(r.text) {
		r.refuse(zoneProblem)
	}
	for _, place := range placeAfter.FindAllStringSubmatch(r.text, -1) {
		if name := place[1] + place[2]; !notAPlace.MatchString(name) && !leftoverWord.MatchString(name) {
			r.refuse(zoneProblem)
		}
	}
}

func (r *scheduleReader) checkRepetition(undated bool) {
	unread := unreadRepetition.MatchString(r.text)
	switch {
	case unread, len(r.repetitions) == 0 && unreadMonthDay.MatchString(r.text):
		r.refuse("Werkt does not read this repetition")
	case len(r.repetitions) == 0 && undated:
		r.refuse("it names a week or a month, but no day that repeats")
	case len(r.repetitions) == 0:
		r.refuse("it does not say how often to run")
	case len(r.repetitions) > 1:
		r.refuse("it names more than one repetition")
	}
}

func (r *scheduleReader) checkLeftovers() {
	word := leftoverWord.FindString(r.text)
	if word == "" {
		word = leftoverOrdinal.FindString(r.text)
	}
	for _, pattern := range []*regexp.Regexp{addedDay, limitBehind} {
		if match := pattern.FindStringSubmatch(r.text); word == "" && match != nil {
			word = match[1]
		}
	}
	strandedPart := strings.Contains(placedPart.ReplaceAllString(r.text, "${1}${2}"), partMark)
	switch {
	case r.interval && (len(r.clocks) > 0 || len(r.parts) > 0 || intervalClock.MatchString(r.text)):
		r.refuse("an interval cannot be limited to certain hours")
	case len(r.clocks) > 1:
		r.refuse("it names more than one time")
	case !r.interval && !strings.Contains(r.text, timeMark) && guessedTime.MatchString(r.text):
		r.refuse(unreadTime)
	case word != "":
		r.refuse(fmt.Sprintf("it also mentions %q, which does not fit one repetition and one time", strings.ReplaceAll(word, "_s", "'s")))
	case secondStart.MatchString(r.text):
		r.refuse("it names another start next to the schedule")
	case strandedPart:
		r.refuse("it names a part of the day that does not stand next to the schedule")
	case aroundCadence.MatchString(r.text):
		r.refuse("it names a moment around the repetition, and not the repetition itself")
	case secondTime.MatchString(r.text), (r.interval || len(r.clocks) == 0) && numberPair.MatchString(r.text):
		r.refuse(unreadTime)
	}
}

// time combines the clock time with the part of the day: "every evening at 9"
// means 21:00, and "every evening at 09:00" contradicts itself.
func (r *scheduleReader) time(repetition string) clock {
	part := anyKey(r.parts)
	if len(r.parts) > 1 {
		r.refuse("it names more than one part of the day")
	}
	if len(r.clocks) == 0 {
		if part != "" && part != "morning" {
			r.refuse("it names a part of the day, but not the time")
		}
		return clock{hour: 9}
	}
	at := r.clocks[0]
	if at.midnight && repetition != "* * *" {
		r.refuse("it is not clear on which date that night time falls")
	}
	if part == "" {
		return at
	}
	if part != "morning" && !inPart(part, at.hour) && !at.exact {
		at.hour = (at.hour + 12) % 24
	}
	if !inPart(part, at.hour) {
		r.refuse("the time does not fall in the part of the day it names")
	}
	if part == "night" && at.hour < 12 && repetition != "* * *" {
		r.refuse("it is not clear on which date that night time falls")
	}
	return at
}

func inPart(part string, hour int) bool {
	switch part {
	case "morning":
		return hour < 12
	case "afternoon":
		return hour >= 12 && hour <= 18
	case "evening":
		return hour >= 17
	default:
		return hour >= 20 || hour <= 6
	}
}

func anyKey(values map[string]bool) string {
	for value := range values {
		return value
	}
	return ""
}

var weekdayStems = [7][2]string{{"sun", "zon"}, {"mon", "maan"}, {"tue", "dins"}, {"wed", "woens"}, {"thu", "donder"}, {"fri", "vrij"}, {"sat", "zater"}}

func findWeekdays(phrase string) []int {
	var days []int
	for _, name := range regexp.MustCompile(weekdayName).FindAllString(phrase, -1) {
		for day, stems := range weekdayStems {
			if strings.HasPrefix(name, stems[0]) || strings.HasPrefix(name, stems[1]) {
				days = append(days, day)
			}
		}
	}
	return days
}

var spokenNumbers = map[string]int{
	"first": 1, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10,
	"eleven": 11, "twelve": 12, "fifteen": 15, "twenty": 20, "thirty": 30,
	"eerste": 1, "een": 1, "twee": 2, "drie": 3, "vier": 4, "vijf": 5, "zes": 6, "zeven": 7, "acht": 8, "negen": 9, "tien": 10,
	"elf": 11, "twaalf": 12, "vijftien": 15, "twintig": 20, "dertig": 30,
}

// parseNumber reads digits or a spoken number that a pattern has matched.
func parseNumber(value string) int {
	if number, ok := spokenNumbers[value]; ok {
		return number
	}
	number, _ := strconv.Atoi(value)
	return number
}

// cronList writes a run of three or more values as a range.
func cronList(values []int) string {
	slices.Sort(values)
	values = slices.Compact(values)
	if len(values) == 7 {
		return "*"
	}
	if last := len(values) - 1; last >= 2 && values[last]-values[0] == last {
		return fmt.Sprintf("%d-%d", values[0], values[last])
	}
	text := make([]string, len(values))
	for index, value := range values {
		text[index] = strconv.Itoa(value)
	}
	return strings.Join(text, ",")
}
