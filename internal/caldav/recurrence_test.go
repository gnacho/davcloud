package caldav

import (
	"strings"
	"testing"
)

func TestTimeRangeOnRecurrenceDates(t *testing.T) {
	const day = "DTSTART:20260105T090000Z\nDTEND:20260105T100000Z\n"
	cases := []struct {
		name, event string
		start, end  string
		want        bool
	}{
		{"EXDATE list, first excluded", day + "RRULE:FREQ=WEEKLY;COUNT=5\nEXDATE:20260112T090000Z,20260119T090000Z", "20260112T000000Z", "20260113T000000Z", false},
		{"EXDATE list, second excluded", day + "RRULE:FREQ=WEEKLY;COUNT=5\nEXDATE:20260112T090000Z,20260119T090000Z", "20260119T000000Z", "20260120T000000Z", false},
		{"EXDATE list, later instance kept", day + "RRULE:FREQ=WEEKLY;COUNT=5\nEXDATE:20260112T090000Z,20260119T090000Z", "20260126T000000Z", "20260127T000000Z", true},
		{"EXDATE list with a zone", "DTSTART;TZID=Europe/Madrid:20260105T100000\nDTEND;TZID=Europe/Madrid:20260105T110000\nRRULE:FREQ=WEEKLY;COUNT=5\nEXDATE;TZID=Europe/Madrid:20260112T100000,20260119T100000", "20260119T000000Z", "20260120T000000Z", false},
		{"EXDATE list of dates", "DTSTART;VALUE=DATE:20260105\nRRULE:FREQ=DAILY;COUNT=5\nEXDATE;VALUE=DATE:20260106,20260107", "20260107T060000Z", "20260107T070000Z", false},
		{"RDATE alone, DTSTART", day + "RDATE:20260107T090000Z", "20260105T000000Z", "20260106T000000Z", true},
		{"RDATE alone, the date", day + "RDATE:20260107T090000Z", "20260107T000000Z", "20260108T000000Z", true},
		{"RDATE alone, in between", day + "RDATE:20260107T090000Z", "20260106T000000Z", "20260107T000000Z", false},
		{"RDATE list", day + "RDATE:20260107T090000Z,20260108T090000Z", "20260108T000000Z", "20260109T000000Z", true},
		{"RDATE period", day + "RDATE;VALUE=PERIOD:20260107T090000Z/PT1H", "20260107T000000Z", "20260108T000000Z", true},
		{"range equal to the event", day, "20260105T090000Z", "20260105T100000Z", true},
		{"range with the same start", day, "20260105T090000Z", "20260105T093000Z", true},
		{"range with the same end", day, "20260105T093000Z", "20260105T100000Z", true},
		{"range ending where it starts", day, "20260105T080000Z", "20260105T090000Z", false},
		{"range starting where it ends", day, "20260105T100000Z", "20260105T110000Z", false},
		{"all-day event, its own day", "DTSTART;VALUE=DATE:20260105", "20260105T000000Z", "20260106T000000Z", true},
		{"no length, at the start of the range", "DTSTART:20260105T090000Z", "20260105T090000Z", "20260105T100000Z", true},
		{"range ending where an instance starts", day + "RRULE:FREQ=WEEKLY", "20260112T080000Z", "20260112T090000Z", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := overrideObject(t, strings.ReplaceAll("BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:x\nBEGIN:VEVENT\nUID:u\nDTSTAMP:20260101T000000Z\n"+tc.event+"\nEND:VEVENT\nEND:VCALENDAR\n", "\n\n", "\n"))
			got, err := matchCalendarObject(queryRange(tc.start, tc.end), obj)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
