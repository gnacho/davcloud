package caldav

import (
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-ical"
	webdavcaldav "github.com/emersion/go-webdav/caldav"
)

const overrideSeries = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"PRODID:-//davcloud//test//EN\r\n" +
	"BEGIN:VTIMEZONE\r\n" +
	"TZID:Europe/Madrid\r\n" +
	"BEGIN:STANDARD\r\n" +
	"DTSTART:19701025T030000\r\n" +
	"TZOFFSETFROM:+0200\r\n" +
	"TZOFFSETTO:+0100\r\n" +
	"RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\n" +
	"END:STANDARD\r\n" +
	"BEGIN:DAYLIGHT\r\n" +
	"DTSTART:19700329T020000\r\n" +
	"TZOFFSETFROM:+0100\r\n" +
	"TZOFFSETTO:+0200\r\n" +
	"RRULE:FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU\r\n" +
	"END:DAYLIGHT\r\n" +
	"END:VTIMEZONE\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:s1\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"DTSTART;TZID=Europe/Madrid:20260105T100000\r\n" +
	"DTEND;TZID=Europe/Madrid:20260105T110000\r\n" +
	"RRULE:FREQ=WEEKLY;COUNT=6\r\n" +
	"SUMMARY:Reunion\r\n" +
	"END:VEVENT\r\n" +
	overrideBlock +
	"END:VCALENDAR\r\n"

// overrideBlock is the exception the tests move the 26 Jan instance with.
const overrideBlock = "BEGIN:VEVENT\r\n" +
	"UID:s1\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"RECURRENCE-ID;TZID=Europe/Madrid:20260126T100000\r\n" +
	"DTSTART;TZID=Europe/Madrid:20260126T120000\r\n" +
	"DTEND;TZID=Europe/Madrid:20260126T130000\r\n" +
	"SUMMARY:Solo esta\r\n" +
	"END:VEVENT\r\n"

func overrideObject(t *testing.T, ics string) *webdavcaldav.CalendarObject {
	t.Helper()
	cal, err := decodeICS([]byte(ics))
	if err != nil {
		t.Fatalf("decoding fixture: %v", err)
	}
	return &webdavcaldav.CalendarObject{Path: "/caldav/alice/def-calendar/s1.ics", Data: cal}
}

// queryRange builds the filter a client sends for an events-in-range query.
func queryRange(start, end string) webdavcaldav.CompFilter {
	parse := func(s string) time.Time {
		t, err := time.Parse("20060102T150405Z", s)
		if err != nil {
			panic(err)
		}
		return t
	}
	return webdavcaldav.CompFilter{
		Name: ical.CompCalendar,
		Comps: []webdavcaldav.CompFilter{{
			Name:  ical.CompEvent,
			Start: parse(start),
			End:   parse(end),
		}},
	}
}

func TestMatchAppliesOverrides(t *testing.T) {
	obj := overrideObject(t, overrideSeries)

	cases := []struct {
		name       string
		start, end string
		want       bool
	}{
		// The event was moved from 26 Jan 10:00 Madrid (09:00Z) to 12:00 (11:00Z).
		{"original slot only", "20260126T085000Z", "20260126T091000Z", false},
		{"moved time", "20260126T104500Z", "20260126T114500Z", true},
		{"an untouched instance", "20260202T080000Z", "20260202T100000Z", true},
		{"outside every instance", "20260301T080000Z", "20260301T100000Z", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := matchCalendarObject(queryRange(tc.start, tc.end), obj)
			if err != nil {
				t.Fatalf("match: %v", err)
			}
			if got != tc.want {
				t.Errorf("matched = %v, want %v", got, tc.want)
			}
		})
	}
}

// The object the client receives must be the stored one: the correction lives
// in a copy, never in the data that is written back or sent out.
func TestMatchDoesNotTouchTheObject(t *testing.T) {
	obj := overrideObject(t, overrideSeries)
	master := obj.Data.Children[0]
	before := len(master.Props.Values(ical.PropExceptionDates)) + len(master.Props.Values(ical.PropRecurrenceDates))

	if _, err := matchCalendarObject(queryRange("20260126T085000Z", "20260126T091000Z"), obj); err != nil {
		t.Fatalf("match: %v", err)
	}
	after := len(master.Props.Values(ical.PropExceptionDates)) + len(master.Props.Values(ical.PropRecurrenceDates))
	if after != before {
		t.Errorf("matching added %d properties to the stored object", after-before)
	}
}

// A cancelled exception drops the instance and adds nothing in its place.
func TestMatchCancelledOverrideRemovesTheInstance(t *testing.T) {
	cancelled := overrideSeries[:len(overrideSeries)-len("END:VCALENDAR\r\n")] +
		"BEGIN:VEVENT\r\nUID:s1\r\nDTSTAMP:20260101T000000Z\r\n" +
		"RECURRENCE-ID;TZID=Europe/Madrid:20260112T100000\r\nSTATUS:CANCELLED\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"
	obj := overrideObject(t, cancelled)

	got, err := matchCalendarObject(queryRange("20260112T080000Z", "20260112T100000Z"), obj)
	if err != nil {
		t.Fatalf("match: %v", err)
	}
	if got {
		t.Error("the cancelled instance still matched")
	}
}

// Without exceptions nothing changes: the library matches as before.
func TestMatchWithoutOverridesIsUnchanged(t *testing.T) {
	plain := strings.Replace(overrideSeries, overrideBlock, "", 1)
	obj := overrideObject(t, plain)
	if hasOverrides(obj.Data.Component) {
		t.Fatal("the fixture still carries an override")
	}
	got, err := matchCalendarObject(queryRange("20260126T085000Z", "20260126T091000Z"), obj)
	if err != nil {
		t.Fatalf("match: %v", err)
	}
	if !got {
		t.Error("the untouched slot should match when nothing overrides it")
	}
}
