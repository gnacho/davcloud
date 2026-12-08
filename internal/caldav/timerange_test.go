package caldav

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	webdavcaldav "github.com/emersion/go-webdav/caldav"
)

// weeklyVienna is the recurring event from issue #63: a weekly series on
// Mondays 16:15-17:15 Europe/Vienna (15:15-16:15 UTC in winter).
const weeklyVienna = `BEGIN:VCALENDAR
VERSION:2.0
BEGIN:VEVENT
UID:u1
DTSTART;TZID=Europe/Vienna:20261026T161500
DTEND;TZID=Europe/Vienna:20261026T171500
RRULE:FREQ=WEEKLY;UNTIL=20270428T215959Z;BYDAY=MO
END:VEVENT
END:VCALENDAR`

// expiredWeekly is a series whose UNTIL is already past.
const expiredWeekly = `BEGIN:VCALENDAR
VERSION:2.0
BEGIN:VEVENT
UID:u2
DTSTART:20200106T090000Z
DTEND:20200106T100000Z
RRULE:FREQ=WEEKLY;UNTIL=20200301T000000Z
END:VEVENT
END:VCALENDAR`

// singleEvent is a non-recurring event 15:15-16:15 UTC.
const singleEvent = `BEGIN:VCALENDAR
VERSION:2.0
BEGIN:VEVENT
UID:u3
DTSTART:20261214T151500Z
DTEND:20261214T161500Z
END:VEVENT
END:VCALENDAR`

func match63(t *testing.T, ics, start, end string) bool {
	t.Helper()
	cal, err := ical.NewDecoder(strings.NewReader(ics)).Decode()
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	var s, e time.Time
	if start != "" {
		s, err = time.Parse("20060102T150405Z", start)
		if err != nil {
			t.Fatal(err)
		}
	}
	if end != "" {
		e, err = time.Parse("20060102T150405Z", end)
		if err != nil {
			t.Fatal(err)
		}
	}
	filter := webdavcaldav.CompFilter{
		Name: "VCALENDAR",
		Comps: []webdavcaldav.CompFilter{
			{Name: "VEVENT", Start: s, End: e},
		},
	}
	ok, err := matchFilter(filter, &webdavcaldav.CalendarObject{Data: cal, Path: "x"})
	if err != nil {
		t.Fatalf("matchFilter: %v", err)
	}
	return ok
}

func TestMatchTimeRangeRecurring(t *testing.T) {
	cases := []struct {
		name       string
		ics        string
		start, end string
		want       bool
	}{
		// A start with no end must not drop the recurring master.
		{"start-only 2020", weeklyVienna, "20200101T000000Z", "", true},
		{"start-only 2026", weeklyVienna, "20260101T000000Z", "", true},
		// An occurrence that began before the window but overlaps it must match.
		{"body overlap", weeklyVienna, "20261214T160000Z", "20261214T170000Z", true},
		// Start inside the window still matches.
		{"start inside", weeklyVienna, "20261214T151500Z", "20261214T154959Z", true},
		// A window after the occurrence's end does not match.
		{"after occurrence", weeklyVienna, "20261214T170000Z", "20261214T180000Z", false},
		// A window before the series starts does not match.
		{"before series", weeklyVienna, "20200101T000000Z", "20200102T000000Z", false},
		// A series whose UNTIL passed does not match a start-only query.
		{"expired start-only", expiredWeekly, "20260101T000000Z", "", false},
	}
	for _, tc := range cases {
		got := match63(t, tc.ics, tc.start, tc.end)
		if got != tc.want {
			t.Errorf("%s: start=%q end=%q => got=%v, want=%v", tc.name, tc.start, tc.end, got, tc.want)
		}
	}
}

func TestMatchTimeRangeSingle(t *testing.T) {
	// The non-recurring branch keeps its original behaviour.
	cases := []struct {
		name       string
		start, end string
		want       bool
	}{
		{"start inside", "20261214T153000Z", "20261214T154000Z", true},
		{"end inside", "20261214T160000Z", "20261214T170000Z", true},
		{"covers range", "20261214T153000Z", "20261214T160000Z", true},
		{"after end", "20261214T161500Z", "20261214T170000Z", false},
		{"before start", "20261214T150000Z", "20261214T151500Z", false},
		{"start-only", "20260101T000000Z", "", true},
	}
	for _, tc := range cases {
		got := match63(t, singleEvent, tc.start, tc.end)
		if got != tc.want {
			t.Errorf("%s: start=%q end=%q => got=%v, want=%v", tc.name, tc.start, tc.end, got, tc.want)
		}
	}
}

func TestOverInstanceBudgetUnbounded(t *testing.T) {
	// A start-only range must still be budgeted: otherwise a rule like
	// FREQ=SECONDLY from 1970 would walk billions of instances in rset.After.
	pathological := decodeCalendar(t, `BEGIN:VCALENDAR
VERSION:2.0
BEGIN:VEVENT
UID:p
DTSTART:19700101T000000Z
RRULE:FREQ=SECONDLY
END:VEVENT
END:VCALENDAR`)

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if !overInstanceBudget(pathological, []timeRange{{start: start}}, defaultMaxExpandedInstances) {
		t.Errorf("a FREQ=SECONDLY rule from 1970 with a start-only range was not budgeted")
	}

	ordinary := decodeCalendar(t, `BEGIN:VCALENDAR
VERSION:2.0
BEGIN:VEVENT
UID:o
DTSTART:20200101T000000Z
RRULE:FREQ=YEARLY
END:VEVENT
END:VCALENDAR`)
	if overInstanceBudget(ordinary, []timeRange{{start: start}}, defaultMaxExpandedInstances) {
		t.Errorf("a FREQ=YEARLY rule from 2020 with a start-only range was over budgeted")
	}
}
