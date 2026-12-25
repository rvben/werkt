package authoring

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// Sixteen drafting requests, eight tasks in English and Dutch, with the trigger
// Jev chooses for each. Only the requests that name a schedule may become one,
// and none of those may turn into another trigger.
func TestDraftKeepsTheRequestedTrigger(t *testing.T) {
	tests := []struct{ id, intent, trigger, cron string }{
		{"en1", "Every Monday at 08:00, read the hours from our planning spreadsheet, write a short summary of the week and send it to the operator.", "schedule", "0 8 * * 1"},
		{"nl1", "Lees elke maandag om 08:00 de uren uit ons planningsblad in Google Sheets, maak een korte samenvatting van de week en stuur die als melding naar de beheerder.", "schedule", "0 8 * * 1"},
		{"en2", "When an email with a voice memo arrives, transcribe the audio and notify the operator with the transcript.", "email", ""},
		{"nl2", "Als er een e-mail met een ingesproken bericht binnenkomt, zet de audio om naar tekst en geef de beheerder een melding met die tekst.", "email", ""},
		{"en3", "On the first day of every month, clear the range with last month's bookings in the reservations spreadsheet.", "schedule", "0 9 1 * *"},
		{"nl3", "Maak op de eerste dag van elke maand het bereik met de boekingen van vorige maand leeg in het reserveringenblad.", "schedule", "0 9 1 * *"},
		{"en4", "When a message arrives on our ntfy topic, notify the operator in the workspace.", "ntfy", ""},
		{"nl4", "Als er een bericht op ons ntfy-topic binnenkomt, geef de beheerder dan een melding in de werkruimte.", "ntfy", ""},
		{"en5", "Look at the photo of the meter that is posted to the endpoint, read the number and write it to the meter readings spreadsheet.", "webhook", ""},
		{"nl5", "Bekijk de foto van de meter die naar het endpoint wordt gestuurd, lees de stand af en schrijf die in het spreadsheet met meterstanden.", "webhook", ""},
		{"en6", "For a supplied Zoom recording UUID, fetch the recording details and notify the operator that it is ready.", "webhook", ""},
		{"nl6", "Haal voor een opgegeven Zoom-opname-UUID de gegevens van de opname op en meld de beheerder dat die klaarstaat.", "webhook", ""},
		{"en7", "Every evening at 21:30, read the list of new orders from the spreadsheet, classify each order as normal or urgent and write the result back to the spreadsheet.", "schedule", "30 21 * * *"},
		{"nl7", "Lees elke avond om 21:30 de nieuwe bestellingen uit het spreadsheet, deel elke bestelling in als normaal of dringend en schrijf het resultaat terug in het spreadsheet.", "schedule", "30 21 * * *"},
		{"en8", "Summarize every newsletter that arrives by email in three sentences and notify the operator.", "email", ""},
		{"nl8", "Vat elke nieuwsbrief die per e-mail binnenkomt samen in drie zinnen en geef de beheerder een melding.", "email", ""},
	}
	for _, test := range tests {
		t.Run(test.id, func(t *testing.T) {
			draft, err := draftFor(t, test.intent, test.trigger, "")
			if err != nil {
				t.Fatal(err)
			}
			if draft.Trigger.Type != test.trigger || draft.Trigger.Cron != test.cron {
				t.Fatalf("trigger = %s %q, want %s %q", draft.Trigger.Type, draft.Trigger.Cron, test.trigger, test.cron)
			}
		})
	}
}

func TestReadScheduleInEnglishAndDutch(t *testing.T) {
	tests := []struct{ intent, cron string }{
		{"Every Friday at 14:30, prepare sheet 12", "30 14 * * 5"},
		{"Every Friday, prepare sheet 12", "0 9 * * 5"},
		{"Prepare sheet 12 every Friday", "0 9 * * 5"},
		{"Every day at 08:00, send the report", "0 8 * * *"},
		{"Stuur elke dag om 08:00 het rapport", "0 8 * * *"},
		{"Send the daily report", "0 9 * * *"},
		{"Stuur het dagelijkse overzicht", "0 9 * * *"},
		{"Every hour, check the sheet", "0 * * * *"},
		{"Controleer elk uur het blad", "0 * * * *"},
		{"Check the sheet hourly", "0 * * * *"},
		{"Every 15 minutes, check the sheet", "*/15 * * * *"},
		{"Controleer elk kwartier het blad", "*/15 * * * *"},
		{"Controleer om de twee uur het blad", "0 */2 * * *"},
		{"Every half hour, check the sheet", "*/30 * * * *"},

		{"Every day at 9 pm, send the report", "0 21 * * *"},
		{"Every day at 12 am, send the report", "0 0 * * *"},
		{"Every day at 12:15 p.m., send the report", "15 12 * * *"},
		{"Every day at 9, send the report", "0 9 * * *"},
		{"Send the report at 9 every day", "0 9 * * *"},
		{"Every Monday 08:00, send the report", "0 8 * * 1"},
		{"08:00 every Monday, send the report", "0 8 * * 1"},
		{"Send the report 08:00 every Monday", "0 8 * * 1"},
		{"Stuur elke dag om 17 uur het rapport", "0 17 * * *"},
		{"Stuur elke dag om 8.30 uur het rapport", "30 8 * * *"},
		{"Every evening at 9, send the report", "0 21 * * *"},
		{"Every morning, send the report", "0 9 * * *"},
		{"Stuur elke ochtend om 7 uur het rapport", "0 7 * * *"},
		{"Stuur elke dag 's avonds om 9 uur het rapport", "0 21 * * *"},
		{"Every night at 2 am, clear the sheet", "0 2 * * *"},
		{"Every afternoon at 4 o'clock, send the report", "0 16 * * *"},

		{"Every weekday at 08:00, send the report", "0 8 * * 1-5"},
		{"Stuur elke werkdag om 08:00 het rapport", "0 8 * * 1-5"},
		{"Stuur het rapport doordeweeks om 08:00", "0 8 * * 1-5"},
		{"Send the report on weekdays at 08:00", "0 8 * * 1-5"},
		{"Every day from Monday to Friday at 08:00, send the report", "0 8 * * 1-5"},
		{"Stuur elke dag van maandag t/m donderdag om 08:00 het rapport", "0 8 * * 1-4"},
		{"Every Friday through Monday at 08:00, send the report", "0 8 * * 0,1,5,6"},
		{"Every Monday and Thursday at 08:00, send the report", "0 8 * * 1,4"},
		{"Every Monday, Wednesday, and Friday at 08:00, send the report", "0 8 * * 1,3,5"},
		{"Every Mon and Fri at 08:00, send the report", "0 8 * * 1,5"},
		{"Every Monday/Thursday at 08:00, send the report", "0 8 * * 1,4"},
		{"Stuur elke dinsdag en vrijdag om 08:00 het rapport", "0 8 * * 2,5"},
		{"Send the report on Tuesdays at 08:00", "0 8 * * 2"},
		{"Stuur het rapport 's maandags om 08:00", "0 8 * * 1"},
		{"Send the report weekly on Sunday at 08:00", "0 8 * * 0"},
		{"Stuur elke maandagochtend om 8 uur het rapport", "0 8 * * 1"},
		{"Stuur elke vrijdagmiddag om 4 uur het rapport", "0 16 * * 5"},

		{"On the 15th of each month at 08:00, send the report", "0 8 15 * *"},
		{"On the 1st and 15th of every month at 08:00, send the report", "0 8 1,15 * *"},
		{"Every month on the 5th at 08:00, send the report", "0 8 5 * *"},
		{"Stuur op de 1e van de maand om 08:00 het rapport", "0 8 1 * *"},
		{"Stuur maandelijks op dag 10 om 08:00 het rapport", "0 8 10 * *"},

		{"Send the report Monday through Friday at 07:30", "30 7 * * 1-5"},
		{"Stuur het rapport van maandag t/m vrijdag om 07:30", "30 7 * * 1-5"},
		{"Send the report on Monday at 07:30 each week", "30 7 * * 1"},
		{"Send the report every day of the week at 08:00", "0 8 * * *"},
		{"Every 15 mins, check the sheet", "*/15 * * * *"},
		{"Every single hour, check the sheet", "0 * * * *"},
		{"Controleer elk uur op nieuwe bestellingen", "0 * * * *"},
		{"Every day at 8 p.m, send the report", "0 20 * * *"},
		{"Every day 8.30, send the report", "30 8 * * *"},
		{"Daily, 8h00: send the report", "0 8 * * *"},
		{"Stuur elke dag om 17u30 het rapport", "30 17 * * *"},
		{"Stuur elke dag om 8:30u het rapport", "30 8 * * *"},
		{"Stuur elke dag om 8u het rapport", "0 8 * * *"},
		{"Every day at noon, send the report", "0 12 * * *"},
		{"Every day at 12 midnight, send the report", "0 0 * * *"},
		{"Stuur elke dag om middernacht het rapport", "0 0 * * *"},
		{"From now on, send the report every day at 08:00", "0 8 * * *"},
		{"On Monday's at 08:00, send the report", "0 8 * * 1"},

		{"Every day at 08:00, summarize Friday's orders", "0 8 * * *"},
		{"Every day at 08:00, send the totals and Friday's orders", "0 8 * * *"},
		{"Vat elke maandag om 08:00 de bestellingen van vrijdag samen", "0 8 * * 1"},
		{"Every Monday at 08:00, classify each order of this week", "0 8 * * 1"},
		{"Every Friday at 16:00, send the weekly report", "0 16 * * 5"},
		{"Stuur elke vrijdag om 16:00 het wekelijkse overzicht", "0 16 * * 5"},
		{"Every day at 08:00, send a daily summary of today's orders", "0 8 * * *"},
		{"Once an hour, check the sheet", "0 * * * *"},
		{"Everyday at 08:00, send the report", "0 8 * * *"},
		{"Every day at 08:00, read the sheet and when a row is overdue send an email", "0 8 * * *"},
		{"Elke maandag- en donderdagochtend om 8 uur het rapport sturen", "0 8 * * 1,4"},
		{"Once a day at 08:00, send the report", "0 8 * * *"},
		{"Every Monday at 08:00, send the Friday report", "0 8 * * 1"},
		{"Stuur elke dag om 08:00 de bestellingen van de afgelopen 24 uur", "0 8 * * *"},
		{"Daily, summarize the hourly sales figures", "0 9 * * *"},
		{"Every Monday at 08:00, send the orders of the last 7 days", "0 8 * * 1"},
		{"Every Monday at 08:00, send the orders placed last week", "0 8 * * 1"},
		{"Stuur elke maandag om 08:00 de bestellingen uit de afgelopen 7 dagen", "0 8 * * 1"},
		{"Stuur elke maandag om 08:00 de taken voor de komende week", "0 8 * * 1"},
		{"Every Monday at 08:00, send the totals for Saturday and Sunday", "0 8 * * 1"},
		{"Every Monday at 08:00, send the planning for next week", "0 8 * * 1"},
		{"Every day at 08:00, list invoices older than 30 days", "0 8 * * *"},
		{"Every day at 08:00, list invoices that are not paid for 3 months", "0 8 * * *"},
		{"Stuur elke dag om 08:00 de facturen die ouder zijn dan 30 dagen", "0 8 * * *"},
		{"Stuur elke dag om 08:00 de afspraken van vandaag", "0 8 * * *"},
		{"Every Monday at 08:00, sum the hours per week", "0 8 * * 1"},
		{"Every hour, clear rows 2 to 10", "0 * * * *"},
		{"Every day at 08:00, read the 2nd sheet", "0 8 * * *"},
		{"Lees elke dag om 08:00 de 3 bladen", "0 8 * * *"},
		{"Every day at 08:00 in Google Sheets, clear the range", "0 8 * * *"},
		{"Every Friday at 16:00, look at 3 sheets", "0 16 * * 5"},
		{"Lees elke maandag om 08:00 het blad om de week samen te vatten", "0 8 * * 1"},
		{"Lees elke maandag om te controleren het blad", "0 9 * * 1"},
		{"Every day at 08:00, send orders that are not paid", "0 8 * * *"},

		{"Every day, send me a summary at 9.", "0 9 * * *"},
		{"Stuur me elke dag een samenvatting om 7.", "0 7 * * *"},
		{"Every Monday, send the invoices at 7", "0 7 * * 1"},
		{"Check the sheet daily at 7 and email me when there are new rows", "0 7 * * *"},
		{"Daily at 7, notify me when stock is low", "0 7 * * *"},
		{"Controleer dagelijks om 7 uur het blad en mail me wanneer er nieuwe rijen zijn", "0 7 * * *"},
		{"Check the site hourly and tell me when it is down", "0 * * * *"},
		{"Elke dag om 07.00u de lijst sturen", "0 7 * * *"},
		{"Every day at 07.00h, send the report", "0 7 * * *"},
		{"Stuur elke vrijdag om 16:00 een mail om de week samen te vatten", "0 16 * * 5"},
		{"Every Monday, do the backup at 7", "0 7 * * 1"},
		{"Every day at 08:00, send me the weather for today", "0 8 * * *"},
		{"Stuur elke ochtend om 7 uur het weer van vandaag", "0 7 * * *"},
		{"Every Friday at 16:00, send this week's hours", "0 16 * * 5"},
		{"Every Friday at 16:00, send this week's highlights", "0 16 * * 5"},
		{"Every day at 08:00, send Friday's orders", "0 8 * * *"},
	}
	for _, test := range tests {
		if got, _, err := readSchedule(test.intent, "Europe/Amsterdam"); err != nil || got != test.cron {
			t.Errorf("%q = %q, %v; want %q", test.intent, got, err, test.cron)
		}
	}
}

func TestReadScheduleRefusesWhatItCannotHold(t *testing.T) {
	for _, intent := range []string{
		"Every other Friday at 10:00, send the report",
		"Every second Monday at 10:00, send the report",
		"Every two weeks on Monday at 10:00, send the report",
		"Stuur om de week op vrijdag om 10:00 het rapport",
		"Stuur elke twee weken op maandag om 10:00 het rapport",
		"Stuur om de dag om 10:00 het rapport",
		"Every other week, send the daily report",
		"Stuur om de week het dagelijkse rapport",
		"Every 7 minutes, check the sheet",
		"Every quarter, send the report",
		"Elk jaar op 1 januari om 08:00 het rapport sturen",
		"On the first Monday of every month at 08:00, send the report",
		"Every month on the first Monday at 08:00, send the report",
		"On the first working day of the month at 08:00, send the report",
		"Stuur op de eerste maandag van de maand om 08:00 het rapport",
		"On the last day of every month at 08:00, send the report",
		"Stuur op de laatste dag van de maand om 08:00 het rapport",
		"On the 31st of every month at 08:00, send the report",
		"Every week, send the report",
		"Stuur maandelijks het rapport",
		"Every weekend at 08:00, send the report",

		"Every day except Sunday at 08:00, send the report",
		"Stuur elke dag behalve zondag om 08:00 het rapport",
		"Every day at 08:00, not on Sunday, send the report",
		"Every Monday at 08:00, unless it is a holiday, send the report",
		"Every Monday at 08:00, but skip public holidays",
		"Stuur elke maandag om 08:00 het rapport, maar in de vakantie niet",
		"Every day at 08:00 if it is a weekday, send the report",
		"Every 10 minutes between 9 and 17, check the sheet",
		"Every hour from 9 to 17, check the sheet",
		"Controleer vanaf 09:00 elk uur het blad",
		"In the evening, check the sheet every hour",
		"Controleer tijdens kantooruren elk uur het blad",
		"Every hour on weekdays, check the sheet",
		"Every Monday in January at 08:00, send the report",
		"Every day at 08:00 until 1 June, send the report",
		"Stuur vanaf morgen elke dag om 08:00 het rapport",
		"Every day at 08:00, from 1 March, send the report",
		"From 1 March, send the report every day at 08:00",
		"Every day at 08:00 for two weeks, send the report",
		"Every day at 08:00 during July, send the report",
		"Stuur gedurende twee weken elke dag om 08:00 het rapport",
		"Every Monday at 08:00 in odd weeks, send the report",
		"Every Monday at 08:00, odd weeks only, send the report",
		"Stuur elke maandag om 08:00 in de even weken het rapport",

		"Every day at 08:00 and 17:00, send the report",
		"Every day at 8 and 17, send the report",
		"Every morning and evening, send the report",
		"Every morning and evening at 8, send the report",
		"Every day at 9 and in the evening, send the report",
		"On the 1st of every month and the 15th at 08:00, send the report",
		"Every month on the 1st and 15 at 08:00, send the report",
		"Stuur elke maandag en wo om 08:00 het rapport",
		"Every Monday at 08:00 and also on Thursday, send the report",
		"Send the report twice a day",
		"Send the daily report twice a week",
		"Send the report twice every day at 08:00",
		"Stuur twee keer per dag het rapport",
		"Every Monday at 08:00 and Thursday at 08:00, send the report",
		"Every Monday at 08:00, and every day at 08:00, send the report",

		"Every evening, send the report",
		"Stuur elke avond het rapport",
		"Every evening at 09:00, send the report",
		"Every Friday night at 1 am, clear the sheet",
		"Every day at 25:00, send the report",
		"Every day at 25, send the report",
		"Every day at 13 pm, send the report",
		"Stuur elke dag om half negen het rapport",
		"Every Monday at midnight, send the report",
		"Every day before noon, check the sheet",
		"Every morning at 19:30, send the report",
		"Every night at 14:00, send the report",
		"Every 15 minutes in the morning, check the sheet",
		"Every 5 hours, check the sheet",
		"Hourly at :15, check the sheet",
		"Send daily and weekly reports",
		"Every Monday at 08:00, on a monthly basis, send the report",
		"When a row is added, check the sheet hourly",
		"Every day at 08:00 during the last week of the year, send the report",
		"Elke dag, om 9 uur en 's avonds, het rapport sturen",
		"Every morning at 12, send the report",
		"Every day at 08:00 but not the first, send the report",
		"Every day at 8am ET, send the report",
		"Every day at 8am Pacific, send the report",
		"Every Monday at 08:00 (Amsterdam), send the report",
		"Every day at 7 or when I ask, send the report",
		"Elke maandag om 08:00 en zodra er een rij bijkomt, stuur het rapport",
		"Lees elke dag om 3 rijen te controleren het blad",
		"Every day at nine, send the report",
		"Every day at sunrise, send the report",
		"Every day after lunch, send the report",
		"Every day at 5 past 9, send the report",
		"Every day at 10 minutes to 9, send the report",
		"Stuur elke dag om 5 voor 9 het rapport",
		"Stuur elke dag om 9 uur 30 het rapport",
		"Every day at 08:60, send the report",
		"Every Friday, look at 3 sheets",
		"Every Friday, read rows 10:20",
		"At the end of every day, send the report",
		"Every day at 08:00 UTC, send the report",

		"On Monday at 08:00, send the report",
		"Tomorrow at 08:00, send the report",
		"Send the report at 08:00",
		"Now and then, send the report",

		"Every day at 08:00, weekdays only, send the report",
		"Send the report every day at 08:00, Monday to Friday",
		"Every hour (Mon-Fri), check the sheet",
		"Stuur elke dag om 08:00 het rapport, alleen werkdagen",
		"Stuur elke dag om 08:00 (ma t/m vr) het rapport",
		"Every day at 08:00, send the report, but not at weekends",
		"Every day at 08:00, Sundays excluded, send the report",
		"Every day at 08:00, Sunday's excluded, send the report",
		"Every day at 08:00, send the report. No holidays.",
		"Every day at 08:00, send the report. Don't run on Sunday.",
		"Every day at 08:00 apart from Sunday, send the report",
		"Every day at 08:00, send the report, but pause on Christmas",
		"Stuur elke dag om 08:00 het rapport, met uitzondering van zondag",
		"Stuur elke dag om 08:00 het rapport, niet op zon- en feestdagen",
		"Stuur elke dag om 08:00 het rapport, niet tijdens de schoolvakantie",
		"Stuur elke dag om 08:00 het rapport en sla weekenden over",

		"Every day at 08:00, starting in March, send the report",
		"Every day at 08:00, send the report until the end of June",
		"Every day at 08:00, send the report, but only in December",
		"Every day at 08:00, send the report only during the summer",
		"Every day at 08:00, send the report this week",
		"Every day at 08:00, send the report for the next week",
		"Every day at 08:00, send the report. Start next week.",
		"Every day at 08:00, send the report. Stop after 10 runs.",
		"Every day at 08:00, send the report, ending 1 May",
		"Every day at 08:00, send the report until 2027-01-31",
		"Stuur elke dag om 08:00 het rapport, met ingang van januari",
		"Every Monday at 08:00, only the first one of the month, send the report",
		"Every Monday at 08:00, only in the last week of the month, send the report",
		"Every Friday at 08:00, if it is the 13th, send the report",
		"Stuur elke maandag om 08:00 het rapport, alleen de eerste van de maand",

		"Every day at 9, noon and 5, send the report",
		"Every day at 9 + 17, send the report",
		"Every day at 9 then 17, send the report",
		"Every day at 9 (and 17), send the report",
		"Every day at 8 and again 17, send the report",
		"Stuur elke dag om 9 uur, 17 uur het rapport",
		"Every day at 08:00, send the report and again at 5",
		"Every day at 08:00, send the report and repeat hourly",
		"Every day at 08:00, send the report and at closing time",
		"Every Monday at 08:00, as well as Thursday, send the report",
		"Every Monday at 08:00, send the report. Fridays too.",
		"Every Monday at 08:00, send the report, and on the 1st send the invoice",
		"Every Monday at 08:00 and monthly, send the report",
		"Every day at 9 sharp and 5 minutes later, send the report",

		"Every day at 8,30, send the report",
		"Every day, send the report. Time: 14 uur.",
		"Every day around 9:00, send the report",
		"Every day early, send the report",
		"Every day, send the report first thing in the morning",
		"Every day at 08:00 at the latest, send the report",
		"Every day, send the report by EOD",
		"Stuur elke dag bij zonsondergang het rapport",

		"On the 1st to 5th of every month at 08:00, send the report",
		"The day after the 1st of every month at 08:00, send the report",
		"The Monday after the 15th of every month at 08:00, send the report",
		"Before the 5th of every month, send the report",
		"Stuur de dag voor de 15e van elke maand om 08:00 het rapport",
		"On the 1st of every month at 08:00, or the next working day, send the report",

		"Every hour and a half, check the sheet",
		"Every minute or two, check the sheet",
		"Every hour, 15 minutes past the hour, check the sheet",
		"Every 15 minutes, 9 to 5, check the sheet",
		"Every 15 minutes, check the sheet from nine to five",
		"Every 15 minutes, daytime only, check the sheet",
		"Every 15 minutes today, check the sheet",
		"Controleer elk uur het blad van negen tot vijf",
		"Controleer elk uur het blad, 9-17 uur",
		"Every hour, check the sheet while the office is open",

		"Every day at 08:00 Tokyo time, send the report",
		"Every day at 08:00 in New York, send the report",
		"Stuur elke dag om 08:00 Londense tijd het rapport",
		"Every day at 08:00, send the report. All times are in New York time.",
		"Every day at 08:00 America/New_York, send the report",

		"When I ask, send the daily report",
		"Read the hourly rates sheet",
		"Send the report on a weekly basis",

		"Before 8:00 every day, send the report",
		"By 8:00 every day, send the report",
		"Before 8 every day, send the report",
		"I want the report by 8 every morning",
		"After 17:00 every day, send the report",
		"Stuur voor 8:00 elke dag het rapport",
		"Tegen 8 uur elke ochtend het rapport sturen",
		"Ik wil het rapport voor 8 elke ochtend hebben",

		"Every day at 08:00 except Dec, send the report",
		"Every day at 08:00, but not Aug",
		"Every day at 08:00, skip Aug",
		"Every day at 08:00, except Jan and Feb",
		"Every day at 08:00, excluding Q3",
		"Every day at 08:00 starting 1/3, send the report",
		"Every day at 08:00 as of 2027, send the report",
		"Every Monday at 08:00 during Q1, send the report",
		"Every Monday at 08:00 once the launch is done, send the report",
		"Every day at 08:00 as long as the campaign runs, send the report",
		"Elke dag om 08:00, m.i.v. 1 jan",
		"Elke dag om 08:00, ingaande 3 jan",
		"Elke maandag om 08:00 vanaf 3 jan het rapport sturen",
		"Elke dag om 08:00 gedurende de actie het rapport sturen",

		"Every 10 minutes at 08:00, check the sheet",
		"Controleer elk uur het blad om 08:00",
		"Every day at 08:00, send the report, but not on the first.",
		"Every day at 08:00, send the report, but not in the last week",
		"If the sheet changes, send the daily report",
		"On request, send the daily report",
		"Als het blad verandert, stuur het dagelijkse rapport",

		"Every day at 08:00, except on Ascension Day",
		"Every day at 08:00, not when the office is closed",
		"Elke dag om 08:00, behalve op Hemelvaart",
		"Elke dag om 08:00, behalve met Sinterklaas",

		"Every day at 08:00, M-F",
		"Every day at 08:00, Tu/Th",
		"Every day at 08:00, except Sa and Su",
		"Every day at 08:00, except wknds",
		"Elke maandag en do om 08:00 het rapport sturen",
		"Elke maandag, do om 08:00 het rapport sturen",
		"Elke dinsdag en zo om 08:00 het rapport sturen",
		"Elke dag om 08:00, geen za of zo",
		"Elke dag om 08:00, di niet",
		"Elke dag om 08:00, ook do",

		"Every day at 08:00, skip Friday's run",
		"Every day at 08:00, but Friday's is skipped",
		"Every day at 08:00, send the report, but skip the Sunday report",
		"Every day at 08:00, send the report, no report for Sunday",
		"Elke dag om 08:00 het rapport, geen rapport van zondag",

		"Elke maandag om 08:00 om de week de planning mailen",
		"Is het mogelijk om elke maandag om de week het rapport te versturen?",
		"Kun je om de week op maandagen om 08:00 een mail sturen om te controleren of alles klopt?",

		"Every Friday, send the report at close of business",
		"At closing time every day, send the report",
		"Every day, last thing, send the report",
		"Stuur elke dag bij sluiting het rapport",
		"Stuur elke dag, lunchtijd, het menu",

		"Every day at 08:00, send the report, with a second run at 5 sharp",
		"Every day at 08:00, send the report and send another at 5 for the team",
		"Elke dag om 08:00 het rapport en nog een mail om 5 voor het team",
		"Every day, send the report 9-17",
		"Every day, send the report from nine to five",
		"Send a reminder every day, the first one at 10.",
		"Every day, cap the list at 10.",

		"Every day at 08:00 New York City time, send the report",
		"Every day at 08:00 (New York), send the report",
		"Every day at 08:00 - London time - send the report",
		"Every day at 08:00 AEST, send the report",
	} {
		if got, _, err := readSchedule(intent, "Europe/Amsterdam"); !errors.Is(err, ErrUnclearSchedule) {
			t.Errorf("%q = %q, %v; want ErrUnclearSchedule", intent, got, err)
		}
	}
}

func TestReadScheduleSaysWhatIsUnclear(t *testing.T) {
	for intent, reason := range map[string]string{
		"Send the weekly report":                               "it names a week or a month, but no day that repeats",
		"Every week, send the report":                          "it names a week or a month, but no day that repeats",
		"On the first Monday of every month, send the report":  "Werkt does not read this repetition",
		"Send the report at 08:00":                             "it does not say how often to run",
		"Every evening, send the report":                       "it names a part of the day, but not the time",
		"Every other Friday at 10:00, send the report":         "Werkt does not read this repetition",
		"Every day except Sunday at 08:00, send the report":    `it also mentions "sunday"`,
		"Every day at 08:00 and 17:00, send the report":        "it names more than one time",
		"Every day at 08:00 New York time, send the report":    "it names a timezone, which belongs in --timezone",
		"Stuur elke dag om half negen het rapport":             `write the time as "at 16:30"`,
		"Every 7 minutes, check the sheet":                     "the interval does not divide an hour or a day evenly",
		"On the 31st of every month at 08:00, send the report": "not every month has the day it names",
		"Every hour on weekdays, check the sheet":              "it names more than one repetition",
		"Every Monday at midnight, send the report":            "it is not clear on which date that night time falls",
		"Every 15 minutes, 9 to 5, check the sheet":            "it holds a number or a word that may be the time",
		"At the end of every day, send the report":             "it names a moment around the repetition",
	} {
		if _, _, err := readSchedule(intent, "Europe/Amsterdam"); err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("%q: error = %v; want %q", intent, err, reason)
		}
	}
}

func TestReadScheduleAcceptsAnExplicitZoneThatMatches(t *testing.T) {
	if got, _, err := readSchedule("Every day at 08:00 UTC, send the report", "UTC"); err != nil || got != "0 8 * * *" {
		t.Fatalf("schedule = %q, %v", got, err)
	}
}

func TestDraftStopsWhenTheScheduleIsUnclear(t *testing.T) {
	const intent = "Every other Friday at 10:00, send the confidential customer report."
	draft, err := draftFor(t, intent, "schedule", "")
	if !errors.Is(err, ErrUnclearSchedule) {
		t.Fatalf("trigger = %s %q, error = %v", draft.Trigger.Type, draft.Trigger.Cron, err)
	}
	if !strings.Contains(err.Error(), "--cron") || strings.Contains(err.Error(), "confidential") {
		t.Fatalf("error must offer --cron and leave the intent out: %v", err)
	}
}

func TestDraftWarnsAboutTheScheduleItRead(t *testing.T) {
	timed, err := draftFor(t, "Every evening at 21:30, read the confidential sheet.", "schedule", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := timed.Warnings[0]; !strings.Contains(got, `"30 21 * * *" in timezone Europe/Amsterdam`) || strings.Contains(got, "assumed") || strings.Contains(got, "confidential") {
		t.Errorf("warning = %q", got)
	}
	untimed, err := draftFor(t, "On the first day of every month, clear the planning range.", "schedule", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := untimed.Warnings[0]; !strings.Contains(got, `"0 9 1 * *"`) || !strings.Contains(got, "09:00 is assumed") {
		t.Errorf("warning = %q", got)
	}
}

func TestDraftWarnsWhenJevOverlooksTheSchedule(t *testing.T) {
	for intent, wanted := range map[string]bool{
		"Every Monday at 08:00, read the confidential sheet.":        true,
		"Every other Friday at 10:00, read the confidential sheet.":  true,
		"Every month, read the confidential sheet.":                  true,
		"For every order that is posted, update the daily overview.": false,
	} {
		draft, err := draftFor(t, intent, "webhook", "")
		if err != nil {
			t.Fatal(err)
		}
		warnings := strings.Join(draft.Warnings, "\n")
		if got := strings.Contains(warnings, "seems to name a schedule"); got != wanted || strings.Contains(warnings, "confidential") {
			t.Errorf("%q: warnings = %q", intent, draft.Warnings)
		}
	}
}

func TestDraftUsesAnExplicitCronSchedule(t *testing.T) {
	for _, trigger := range []string{"schedule", "webhook"} {
		draft, err := draftFor(t, "Every weekday in January, send the report.", trigger, "0 8 * 1 1-5")
		if err != nil {
			t.Fatal(err)
		}
		if draft.Trigger.Type != "schedule" || draft.Trigger.Cron != "0 8 * 1 1-5" || draft.Trigger.Timezone != "Europe/Amsterdam" {
			t.Errorf("trigger for %s = %#v", trigger, draft.Trigger)
		}
	}
	requests := 0
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests++
		return jsonResponse(http.StatusOK, validJevResponse()), nil
	})}
	for _, expression := range []string{"0 8 * *", "0 8 31 2 *", "@daily", "TZ=UTC", "TZ=UTC 0 8 * *"} {
		_, err := (Client{APIBase: "http://localhost/v1", APIKey: "test-key", HTTPClient: client}).Generate(
			context.Background(), "Every Friday, send the report.", "scheduled-draft", "UTC", expression,
		)
		if err == nil || !strings.Contains(err.Error(), "invalid cron schedule") || requests != 0 {
			t.Errorf("%q: error = %v after %d requests", expression, err, requests)
		}
	}
}

// draftFor drafts intent the way the CLI does, with Jev's trigger choice fixed.
func draftFor(t *testing.T, intent, trigger, cronExpression string) (Draft, error) {
	t.Helper()
	response := validJevResponse()
	choice := response.Answers["trigger"]
	for option := range choice.Probabilities {
		choice.Probabilities[option] = 0
	}
	choice.Choice, choice.Probabilities[trigger] = trigger, 1
	response.Answers["trigger"] = choice
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, response), nil
	})}
	return (Client{APIBase: "http://localhost/v1", APIKey: "test-key", HTTPClient: client}).Generate(
		context.Background(), intent, "scheduled-draft", "Europe/Amsterdam", cronExpression,
	)
}
