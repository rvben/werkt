package authoring

import "regexp"

// Phrases that were understood are replaced by a mark. Later patterns then see
// what surrounds them, and whatever timing is left over was not understood.
const (
	cadenceMark = "\uE000"
	timeMark    = "\uE001"
	partMark    = "\uE002"
	// numberMark is a clock time without "at" or "om" in front of it.
	numberMark = "\uE003"
	// dataMark is a phrase that describes data, such as "of last week".
	dataMark = "\uE004"
	anyMark  = "[" + cadenceMark + timeMark + partMark + numberMark + "]"
)

// The vocabulary covers English and Dutch.
const (
	everyWord   = `(?:every|each|elke|elk|iedere|ieder)`
	onceWord    = `(?:once|eens|een keer|eenmaal)`
	joinWord    = `(?:[-,]? (?:and|en|&) |, | ?/ ?)`
	dayWord     = `(?:day|dag)`
	monthWord   = `(?:month|maand)`
	partName    = `(?:morning|afternoon|evening|night|ochtend|morgen|middag|avond|nacht)`
	weekdayName = `(?:sunday|monday|tuesday|wednesday|thursday|friday|saturday|sun|mon|tues?|wed|thu(?:rs?)?|fri|sat|zondag|maandag|dinsdag|woensdag|donderdag|vrijdag|zaterdag)`
	workday     = `(?:weekday|workday|working day|business day|werkdag|doordeweekse dag)`
	workdays    = `(?:weekdays|workdays|working days|business days|werkdagen|doordeweekse dagen)`
	// "May" is left out, because it is mostly a verb.
	monthName   = `(?:january|february|march|april|june|july|august|september|october|november|december|januari|februari|maart|mei|juni|juli|augustus|oktober)`
	unitName    = `(?:minutes?|minuut|minuten|hours?|uur|uren|days?|dag|dagen|weeks?|weken|weekends?|weekenden|months?|maand|maanden|quarters?|kwartaal|kwartalen|years?|jaar|jaren)`
	numberWord  = `(?:one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|fifteen|twenty|thirty|een|twee|drie|vier|vijf|zes|zeven|acht|negen|tien|elf|twaalf|vijftien|twintig|dertig)`
	ordinalWord = `(?:first|second|third|fourth|fifth|last|eerste|tweede|derde|vierde|vijfde|laatste)`
	ordinal     = `\d{1,2}(?:st|nd|rd|th|ste|de|e)`
	number      = `(?:\d+|` + numberWord + `)`
	// A number after the schedule may be a second time, but "een" is an article.
	timeNumber = `(?:\d|(?:one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|half|twee|drie|vier|vijf|zes|zeven|acht|negen|tien|elf|twaalf)\b)`
	determiner = `(?:the|a|an|our|my|your|this|that|new|latest|de|het|een|onze|ons|mijn|dit|deze|dat|die|nieuwe|laatste)`
	pastWord   = `(?:last|past|previous|vorige?|afgelopen|voorbije|laatste)`
	adverb     = `(?:hourly|daily|nightly|weekly|monthly|quarterly|yearly|uurlijks|dagelijks|wekelijks|maandelijks|jaarlijks)`

	dataNouns = `(?:orders?|bookings?|reservations?|appointments?|meetings?|events?|tasks?|invoices?|payments?|sales|revenue|costs|totals?|figures|numbers|hours|results?|reports?|summary|summaries|overview|digest|planning|agenda|calendar|roster|shifts?|menu|messages?|e-?mails?|news|newsletters?|notes?|data|rows|entries|records|statistics|stats|transcripts?|recordings?|readings?|visitors|tickets?|quote|forecast|weather` +
		`|bestelling(?:en)?|boeking(?:en)?|reservering(?:en)?|afspraken|vergadering(?:en)?|taken|facturen|betaling(?:en)?|omzet|kosten|verkopen|verkoopcijfers|totalen|totaal|cijfers|uren|resultaten|rapport(?:en)?|samenvatting(?:en)?|overzicht(?:en)?|rooster|diensten|berichten|nieuws|nieuwsbrief|notities|gegevens|rijen|statistieken|opnames|meterstanden|bezoekers|weersverwachting)`

	weekdayPart  = weekdayName + `(?: ?` + partName + `)?`
	weekdayList  = weekdayPart + `(?:` + joinWord + `(?:(?:on|op|` + everyWord + `) )*` + weekdayPart + `)*`
	weekdaysList = weekdayPart + `(?:s|en)(?:` + joinWord + `(?:(?:on|op) )?` + weekdayPart + `(?:s|en))*`
	weekdayRange = weekdayName + `(?: (?:to|through|thru|t/m|tot en met) | ?- ?)` + weekdayName
	weekly       = `(?:` + everyWord + ` week|weekly|wekelijks|` + onceWord + ` (?:a|per) week)`
	monthDay     = `(?:(?:first|eerste|\d{1,2} ?(?:st|nd|rd|th|ste|de|e))(?: ` + dayWord + `)?|` + dayWord + ` \d{1,2})`
	monthDays    = monthDay + `(?:` + joinWord + `(?:(?:on|op) )?(?:(?:the|de) )?` + monthDay + `)*`
)

func words(pattern string) *regexp.Regexp { return regexp.MustCompile(`\b(?:` + pattern + `)\b`) }

var (
	possessive = regexp.MustCompile(`\b([a-z0-9]+)'s\b( [a-z]+)?`)
	// "om de week samen te vatten" states a purpose; "om de week" alone, or with
	// another object, means every other week.
	purposeClause   = regexp.MustCompile(`\bom (?:(?:de|het) [^,.;]*? )?te `)
	everyOther      = regexp.MustCompile(`^om (?:de|het) ` + unitName + ` `)
	purposeOfPeriod = regexp.MustCompile(`^om (?:de|het) ` + unitName + ` (?:(?:samen|af|door|voor) )?te $`)

	intervalPhrase = words(`(?:` + everyWord + `(?: single)?|om de|om het) (?:(\d{1,3}|` + numberWord + `) )?(minutes?|mins?|minuut|minuten|hours?|uur|uren|half(?: an)? hour|half ?uur|quarter(?: of an)? hour|kwartier)`)
	monthPhrase    = words(`(?:(?:on|op) )?(?:(?:the|de) )?(` + monthDays + `) (?:of|van|in) ` + everyWord + ` ` + monthWord +
		`|(?:(?:on|op)(?: the| de)?|^the|^de|` + everyWord + `) (` + monthDays + `) (?:of|van) (?:the|de) ` + monthWord +
		`|(?:` + everyWord + ` ` + monthWord + `|monthly|maandelijks),? (?:on|op) (?:(?:the|de) )?(` + monthDays + `)`)
	workweekPhrase = words(`(?:^|` + everyWord + ` (?:` + dayWord + `,? (?:from |van )?)?|(?:daily|dagelijks),? (?:from |van )?)(` + weekdayRange + `)` +
		`|` + everyWord + ` ` + workday + `(?: ?` + partName + `)?` +
		`|(?:^|(?:` + everyWord + ` ` + dayWord + ` |daily |dagelijks )?(?:on|op) )` + workdays + `|doordeweeks`)
	weekdayPhrase = words(everyWord + ` ` + weekdayList +
		`|` + weekly + `,? (?:on|op) (?:` + weekdaysList + `|` + weekdayList + `)` +
		`|(?:^|(?:on|op) )` + weekdayList + `,? ` + weekly +
		`|(?:^|(?:on|op) )` + weekdaysList +
		`|(?:zon|maan|dins|woens|donder|vrij|zater)dags`)
	dayPhrase  = words(`everyday|` + everyWord + ` (?:single )?(?:` + dayWord + `(?: of the week| van de week)?|` + partName + `(?:` + joinWord + `(?:` + everyWord + ` )?` + partName + `)*)`)
	partPhrase = regexp.MustCompile(`\b(?:(?:in|during) the|in de|at) ` + partName + `\b|'s ` + partName + `s\b`)

	// These two name weekdays without "every", so the time must stand next to them.
	timedRange = regexp.MustCompile(`\b(?:(?:from|van) )?(` + weekdayRange + `)(,? ` + timeMark + `)`)
	timedWeek  = regexp.MustCompile(`\b(?:on|op) (` + weekdayList + `)(,? ` + timeMark + `),? ` + weekly + `\b`)

	// Words such as "daily" often describe a report, so they set the cadence
	// only when the request states it in no other way.
	dailyWord  = words(`daily|dagelijkse?|` + onceWord + ` (?:a|per) ` + dayWord)
	hourlyWord = words(`hourly|` + onceWord + ` (?:an|per) (?:hour|uur)`)
	// "When I ask, send the daily report" names another start than a schedule.
	otherStart = regexp.MustCompile(`^(?:if|once (?:the|i|we|you|it|there)|after|as soon as|als|nadat|for|voor) |\b(?:on request|on demand|op verzoek)\b`)
	// Behind the first clause, "when" belongs to the work: "daily at 9, notify me
	// when stock is low".
	startWord = words(`when|whenever|wanneer|zodra`)
	clauseEnd = regexp.MustCompile(`[,.;]| (?:and|en) `)
)

// Each clock pattern captures what precedes the time, "at" or "om", the hour,
// the minute, am or pm, and what follows. A bare "at 9" counts only next to the
// cadence, because "look at 3 sheets" is not a time.
var (
	clockPhrases = []*regexp.Regexp{
		regexp.MustCompile(`()(?:\b(at|om) )?\b([01]?\d|2[0-3]):([0-5]\d)(?: ?(am|pm))?(?: ?(?:hours|hrs|uur|u|h))?\b()`),
		regexp.MustCompile(`()\b(at|om) ([01]?\d|2[0-3])\.([0-5]\d)(?: ?(am|pm))?(?: ?(?:uur|u|h))?\b()`),
		regexp.MustCompile(`()(?:\b(at) )?\b(\d{1,2})() ?(am|pm)\b()`),
		regexp.MustCompile(`()(?:\b(at|om) )?\b(\d{1,2}) ?[hu]([0-5]\d)?()\b()`),
		regexp.MustCompile(`()(?:\b(at|om) )?\b(\d{1,2})()()(?: uur| o'clock)\b()`),
	}
	bareClockPhrases = []*regexp.Regexp{
		regexp.MustCompile(`(` + cadenceMark + `(?:,? ` + partMark + `)?,? )()([01]?\d|2[0-3])\.([0-5]\d)()\b()`),
		regexp.MustCompile(`(` + cadenceMark + `(?:,? ` + partMark + `)?,? )(at|om) (\d{1,2})()()\b()`),
		regexp.MustCompile(`()\b(at|om) (\d{1,2})()()(,? ` + cadenceMark + `)`),
	}
	// "Send me a summary at 9." ends a clause with the time; "cap the list at 10."
	// ends it with a limit.
	closingClock = []*regexp.Regexp{regexp.MustCompile(`()\b(at|om) (\d{1,2})()()([.,;)]|$)`)}
	numberLimit  = words(`cap|limit|stops?|starts?|starting|keep|set|max|maximum|meeting|appointment|call|shift|standup|event|afspraak|vergadering|dienst|begint|start|first|last|second|eerste|laatste|tweede`)
	namedClock   = words(`(?:(at|om) )?(?:12 )?(noon|midday|midnight|middernacht)`)
	// "Elke dag om 3 rijen te lezen" states a purpose, and not three o'clock.
	numberPurpose = words(`om \d{1,2} [a-z]+ te`)

	numberAfterCadence  = regexp.MustCompile(`(^|[` + cadenceMark + partMark + `],? \(?)` + numberMark)
	numberBeforeCadence = regexp.MustCompile(numberMark + `(,? [` + cadenceMark + partMark + `])`)
)

// Phrases that describe data hold timing words that say nothing about when to
// run. They count only when the word before them does not limit the schedule.
var (
	// These are read first, because "older than 8 hours" is not a time.
	amountPhrases = []*regexp.Regexp{
		words(`(?:(?:of|from|for|over|in|since|van|uit|voor|sinds) )?(?:(?:the|de|het) )?` + pastWord + ` (?:` + number + ` (?:` + unitName + `)|minute|minuut|hour|uur|week|weekend|` + monthWord + `|quarter|kwartaal|year|jaar|` + weekdayName + `|` + monthName + `|night|nacht)`),
		words(`(?:older|newer|longer|more|less|fewer|ouder|nieuwer|langer|meer|minder|korter) (?:than|dan|zijn dan) ` + number + ` ` + unitName +
			`|` + number + ` ` + unitName + ` (?:old|ago|overdue|late|oud|geleden|te laat)` +
			`|not [a-z]+ (?:for|in) ` + number + ` ` + unitName + `|al ` + number + ` ` + unitName),
	}

	dataPhrases = []*regexp.Regexp{
		words(`(?:the|de|het|our|onze|total|worked|gewerkte|[a-z]+_s) (?:hours|uren)`),
		words(`(?:rows?|columns?|lines?|rijen|rij|kolommen|kolom|regels?) ` + number + `(?: ?(?:-|to|and|t/m|tot|en) ?` + number + `)?`),
		words(`(?:` + ordinalWord + `|` + ordinal + `) (?:sheet|tab|column|row|cell|page|line|item|blad|tabblad|kolom|rij|cel|pagina|regel)`),
		words(`good ` + partName + `|time ?sheets?|meeting minutes|om_ (?:de|het) (?:dag|week|maand|kwartaal|jaar)`),
	}
	// These count only behind a word for data: "the orders of Monday" is data, and
	// "with the exception of Monday" is not.
	attachedPhrases = []*regexp.Regexp{
		words(`(?:of|van) (?:(?:the|this|next|the next|the coming|de|het|deze|dit|volgende|de volgende|komende|de komende) )?(?:day|week|month|quarter|year|dag|maand|kwartaal|jaar)`),
		words(`(?:for|voor) (?:the|this|next|de|het|deze|dit|volgende|de volgende|komende|de komende) (?:day|week|month|quarter|year|dag|maand|kwartaal|jaar)`),
		words(`(?:of|van|for|voor) (?:` + weekdayName + `(?: (?:and|en) ` + weekdayName + `)*|` + monthName + `(?: 20\d\d)?|today|tomorrow|vandaag|morgen)`),
		words(`per (?:minute|minuut|hour|uur|day|dag|week|month|maand|quarter|kwartaal|year|jaar|` + weekdayName + `)`),
	}
	dataNoun    = regexp.MustCompile(`\b(?:` + dataNouns + `|weer) $`)
	limitBefore = regexp.MustCompile(`(?:^|[^a-z])(?:only|just|not|no|never|except|excluding|without|skip|skipping|until|till|from|since|starting|beginning|before|after|during|through|by|on|in|within|for|if|alleen|enkel|niet|nooit|geen|behalve|zonder|tot|vanaf|sinds|na|tijdens|binnen|op|als|` + everyWord + `|` + number + `|` + ordinalWord + `|start|end|rest|half|middle|begin|eind|einde) $`)

	// "Skip the Sunday report" and "no report for Sunday" limit the schedule.
	exception = regexp.MustCompile(`\b(?:skip|skipping|except|excluding|no|not|without|geen|niet|behalve|zonder|uitgezonderd) (?:[a-z]+ ){0,2}$`)

	// descriptionPhrase captures the determiner, the word that repeats, and the
	// noun: "the weekly report" is a report, not a schedule.
	descriptionPhrase = regexp.MustCompile(`\b(` + determiner + ` )(` + adverb + `|(?:dage|weke|maande|jaar)lijkse)( [a-z]{3,})` +
		`|()\b(` + adverb + `|(?:dage|weke|maande|jaar)lijkse)( ` + dataNouns + `)\b` +
		`|\b(` + determiner + ` )(` + weekdayName + `|` + partName + `|q[1-4])( ` + dataNouns + `)\b`)
	notANoun = regexp.MustCompile(`^ (?:basis|schedule|cadence|schema|ritme|and|from|for|` + partName + `)$`)
)

// Timing that a five-field cron expression cannot hold or that Werkt does not
// read, as it appears once the marks are in place.
var (
	unreadRepetition = words(everyWord + ` (?:(?:other|andere|even|odd|oneven|few|paar|` + number + `|` + ordinalWord + `|` + ordinal + `) )+(?:` + unitName + `|` + weekdayName + `|` + workday + `)` +
		`|` + everyWord + ` (?:quarter|kwartaal|year|jaar|weekend|` + monthName + `)` +
		`|om de (?:(?:andere|` + number + `) )?(?:` + unitName + `|` + weekdayName + `)|bi-?weekly|fortnight(?:ly)?|tweewekelijkse?|nightly|quarterly|yearly|annually|jaarlijkse?`)
	unreadMonthDay = words(`(?:` + ordinalWord + `|` + ordinal + `) (?:` + weekdayName + `|` + workday + `|day|dag|week)`)
	undatedWord    = words(everyWord + ` (?:week|` + monthWord + `)|weekly|wekelijkse?|monthly|maandelijkse?|` + onceWord + ` (?:a|per) (?:week|month|maand)`)

	aroundCadence = regexp.MustCompile(`(?:\b(?:before|after|past|around|about|by|until|till|since|not|never|except|end|start|beginning|middle|rest|half|to|through|for|during|from|of|voor|na|over|rond|tegen|tot|t/m|met|niet|behalve|sinds|eind|einde|begin|vanaf|tijdens|van)|-) ?(?:(?:the|de|het|of|van|on|op) )*[` + cadenceMark + timeMark + `]`)
	// "Except" or "until" right behind the schedule limits it, whatever follows.
	limitBehind = regexp.MustCompile(anyMark + `[,;:.)]*(?: -)? \(?(?:(?:but|and|maar|en) )?(except|excluding|exclude|excl|skip|skipping|not|never|until|till|during|starting|beginning|ending|effective|once|after|as of|as from|behalve|uitgezonderd|m\.?u\.?v|m\.?i\.?v|met ingang|met uitzondering|niet|tot|tijdens|ingaande|beginnend|zodra|nadat)\b`)
	// Without a clock time, "every day after lunch" names a moment to guess.
	guessedTime = regexp.MustCompile(`\b(?:at|om) \d|\b(?:at|om) ` + numberWord + `\b|\bhalf (?:past|` + number + `)|\b(?:quarter|kwart) (?:past|to|over|voor)\b|` + numberMark +
		`|\b(?:by|before|after|around|about|voor|na|tegen|rond|omstreeks|uiterlijk) ` + number + `,? ` + cadenceMark +
		`|` + cadenceMark + `,? (?:at|om|by|before|after|around|about|when|once|as soon as|na|rond|omstreeks|tegen|uiterlijk|zodra) `)
	secondTime = regexp.MustCompile(
		// A number that follows the schedule, possibly behind "and", "to" or "past".
		anyMark + `[,;:.(]*(?: ?(?:and|en|or|of|then|also|again|plus|at|om|to|tot|until|till|from|van|vanaf|between|tussen|through|t/m|past|over|voor|before|after|dan|daarna|ook|weer|nogmaals|a|een|&|\+|/|-|,|\()[ (]*)* ?` + timeNumber +
			// A number joined to a time that follows it.
			`|\b` + number + ` ?(?:and|en|or|of|to|tot|until|till|t/m|-|/|&|,) ?(?:(?:at|om) )?[` + timeMark + numberMark + `]` +
			// A bare "at 5" that no noun follows, or that something repeats.
			`|\b(?:at|om) ` + number + `(?:[,.;)]|$| (?:and|en|or|of|to|tot|too|again|uur|sharp|for|with|on|in|from|via|the|a|voor|met|op|aan|naar|precies|de|het)\b)|\b(?:again|also|repeat|nogmaals|ook|weer|and|en) (?:at|om) ` + number + `\b` +
			// A second moment without a number.
			`|` + anyMark + `,? (?:and|en|or|of|&|\+) (?:(?:again|also|ook|weer) )*(?:at|om|by|before|after|around|na|rond|tegen) ` +
			`|\b(?:and|also|again|repeat|en|ook|weer|nogmaals) (?:at|om|around|rond|tegen) `)
	// "Every Monday at 08:00 or when I ask" needs a second trigger.
	secondStart = regexp.MustCompile(anyMark + `,? (?:and|or|plus|en|of) (?:(?:also|ook) )?(?:when|whenever|every time|each time|on request|on demand|wanneer|zodra|telkens|elke keer|op verzoek)\b`)
	// A part of the day belongs to the schedule only next to it: "orders received
	// in the evening" says nothing about when to run.
	placedPart    = regexp.MustCompile(`([` + cadenceMark + timeMark + numberMark + `],?) \(?` + partMark + `|` + partMark + `(,? [` + cadenceMark + timeMark + numberMark + `])`)
	numberPair    = regexp.MustCompile(`\b` + number + ` ?(?:-|to|until|till|t/m|tot|and|en) ?` + number + `\b`)
	intervalClock = regexp.MustCompile(cadenceMark + `,? (?:at|om) `)

	zoneName     = words(`(?:(?:in )?(?:the )?(?:time ?zone|tijdzone) )?(utc|gmt|cet|cest|est|edt|cst|cdt|mst|mdt|pst|pdt|bst|ist|jst|hkt|sgt|msk|aest|aedt|nzst|nzdt|zulu|(?:europe|america|asia|africa|australia|pacific|atlantic|indian|antarctica|etc)/[a-z_/+-]+)`)
	placeOfTime  = regexp.MustCompile(`[` + timeMark + numberMark + `],?(?: -)? \(?(?:in )?(?:[a-z.]+ ){1,3}(?:time|tijd)\b|[` + timeMark + numberMark + `],? \(?(?:et|ct|mt|pt|eastern|central|mountain|pacific)\b|\b(?:time ?zone|tijdzone|times (?:are|is) in|tijden zijn in)\b`)
	placeAfter   = regexp.MustCompile(`[` + timeMark + numberMark + `],? (?:\(?in ([a-z]+)|\(([a-z]+(?: [a-z]+){0,2})\))`)
	notAPlace    = regexp.MustCompile(`^(?:the|a|an|our|my|your|this|that|each|every|all|one|both|google|gmail|sheets|excel|slack|zoom|notion|ntfy|werkt|english|dutch|de|het|een|ons|onze|mijn|dit|deze|dat|die|alle|elk|elke|engels|nederlands|sharp|exactly|precies|stipt)$`)
	leftoverWord = words(unitName + `|seconds|seconden|\d+ ?mins?|half ?uur|kwartier(?:en)?` +
		`|` + weekdayName + `(?:s|en)?(?: ?` + partName + `s?)?|weekdays?|workdays?|werkdag(?:en)?|doordeweeks` +
		`|(?:ma|di|wo|do|vr|za|zo)(?: ?(?:t/m|tot en met|en|of|-|/|,) ?(?:ma|di|wo|do|vr|za|zo))+|(?:op|niet|ook|alleen|behalve|en) (?:ma|di|wo|vr|za)|(?:op|en|geen|behalve|ook|niet|tevens) do|(?:op|en|geen|behalve) zo|(?:tevens|geen) (?:ma|di|wo|vr|za)|(?:ma|di|wo|do|vr|za|zo) niet` +
		`|(?:mo|tu|we|th|fr|sa|su)(?: ?(?:and|or|&|-|/|,) ?(?:mo|tu|we|th|fr|sa|su))+|m-f|wknds?` +
		`|` + monthName + `|feb|apr|jun|jul|aug|sept?|oct|okt|nov|dec|(?:\d{1,2}|in|until|since|during|vanaf|tot|sinds) (?:jan|mar|mrt)|q[1-4]` +
		`|(?:in|of|from|until|till|since|by|before|after|during|through|to|this|next|only|\d{1,2}|` + ordinal + `) may|may \d{1,2}` +
		`|(?:public |bank )?holidays?|feestdag(?:en)?|[a-z]*vakanties?|christmas|xmas|easter|new year|kerst(?:mis|dag|dagen)?|pasen|pinksteren|nieuwjaar|koningsdag` +
		`|summer|winter|autumn|spring|in (?:the )?fall|zomer|herfst|lente|voorjaar|najaar|season|seizoen` +
		`|` + partName + `s?|tonight|overnight|today|tomorrow|vanavond|vanmorgen|vanmiddag|vannacht|vandaag|overmorgen` +
		`|noon|midday|midnight|middernacht|sunrise|sunset|dawn|dusk|zonsopgang|zonsopkomst|zonsondergang|daytime|overdag|early|vroeg|late (?:in|at|on)|first thing|last thing|close of business|(?:closing|opening|lunch|tea|dinner|bed) ?time|(?:sluitings|openings|lunch)tijd|bij (?:sluiting|opening)|eod|cob|eow|eom` +
		`|(?:before|after|at|during|na|voor|tijdens) (?:(?:the|de|het) )?(?:lunch|breakfast|dinner|work|school|ontbijt|diner|werk)` +
		`|` + adverb + `|annually|fortnight(?:ly)?|bi-?weekly|tweewekelijkse?|(?:dage|weke|maande|jaar)lijkse` +
		`|twice|thrice|tweemaal|driemaal|` + number + ` ?(?:x|times|keer|keren|maal|runs?|executions?)|(?:only|just) once|eenmalig|one-off` +
		`|until|till|totdat|zolang|(?:as|so) long as|gedurende|while (?:the|we|i|it|they)|terwijl|kantooruren|kantoortijd(?:en)?|werktijd(?:en)?|werkuren|openingstijd(?:en)?` +
		`|half (?:past|` + number + `)|(?:quarter|kwart) (?:past|to|over|voor)|at the (?:latest|earliest)|uiterlijk|op zijn (?:laatst|vroegst)|or (?:later|earlier|so)|of (?:later|eerder)` +
		`|` + ordinal + `|(?:day|week|month|year)_s (?:end|start|close)` +
		`|alternat(?:e|ing|ely)|om en om|afwisselend|\d{4}-\d{2}-\d{2}|\d{1,2}[/.-]\d{1,2}[/.-]\d{2,4}|\d{1,2}/\d{1,2}|(?:in|vanaf|starting) (?:from )?20\d\d|from 20\d\d on`)
	// "Elke maandag, do om 9 uur" adds a day right between the schedule and its time.
	addedDay = regexp.MustCompile(cadenceMark + `[ ,+&]*((?:ma|di|wo|do|vr|za|zo|mo|tu|we|th|fr|sa|su)) [` + timeMark + numberMark + `]`)
	// "On the first" and "except the first" name a day when no noun follows.
	leftoverOrdinal = regexp.MustCompile(`\b(?:on|op|not|except|excluding|niet|behalve) (?:the|de) ` + ordinalWord + `(?:[,.;)]|$| (?:and|en|or|of)\b)`)
)
