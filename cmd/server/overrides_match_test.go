package main

import (
	"net/http"
	"strings"
	"testing"
)

// Series with one exception in it: weekly from 5 Jan 2026, 10:00 Madrid
// (09:00Z), with the 26 Jan instance moved to 12:00 Madrid (11:00Z).
const seriesWithOverride = "BEGIN:VCALENDAR\r\n" +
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
	"UID:ov1\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"DTSTART;TZID=Europe/Madrid:20260105T100000\r\n" +
	"DTEND;TZID=Europe/Madrid:20260105T110000\r\n" +
	"RRULE:FREQ=WEEKLY;COUNT=6\r\n" +
	"SUMMARY:Reunion\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:ov1\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"RECURRENCE-ID;TZID=Europe/Madrid:20260126T100000\r\n" +
	"DTSTART;TZID=Europe/Madrid:20260126T120000\r\n" +
	"DTEND;TZID=Europe/Madrid:20260126T130000\r\n" +
	"SUMMARY:Solo esta\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

// calendarQuery asks for the objects with an instance inside the range.
func calendarQuery(start, end string) string {
	return `<?xml version="1.0"?>
<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:">
  <D:prop><D:getetag/></D:prop>
  <C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">
    <C:time-range start="` + start + `" end="` + end + `"/>
  </C:comp-filter></C:comp-filter></C:filter>
</C:calendar-query>`
}

// A time-range query must use the recurrence set after its exceptions: an
// instance an override moved no longer exists at its original slot (issue #59).
func TestCalendarQueryAppliesOverrides(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	if resp, body := do(t, "PUT", coll+"ov1.ics", seriesWithOverride, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	cases := []struct {
		name       string
		start, end string
		want       bool
	}{
		{"the slot the override moved the event out of", "20260126T085000Z", "20260126T091000Z", false},
		{"the time the override moved it to", "20260126T104500Z", "20260126T114500Z", true},
		{"an instance nobody touched", "20260202T080000Z", "20260202T100000Z", true},
		{"a range with no instances", "20260301T080000Z", "20260301T100000Z", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := do(t, "REPORT", coll, calendarQuery(tc.start, tc.end), map[string]string{
				"Content-Type": "application/xml", "Depth": "1",
			})
			if resp.StatusCode != http.StatusMultiStatus {
				t.Fatalf("REPORT = %d: %s", resp.StatusCode, body)
			}
			got := strings.Contains(body, "ov1.ics")
			if got != tc.want {
				t.Errorf("the object matched = %v, want %v", got, tc.want)
			}
		})
	}
}

// The correction is only for matching: the object sent to the client is the
// stored one, without the EXDATE/RDATE it would need to be correct on its own.
func TestCalendarQueryReturnsTheStoredObject(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	if resp, body := do(t, "PUT", coll+"ov1.ics", seriesWithOverride, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	query := strings.Replace(calendarQuery("20260126T104500Z", "20260126T114500Z"),
		"<D:prop><D:getetag/></D:prop>",
		`<D:prop><D:getetag/><C:calendar-data/></D:prop>`, 1)
	resp, body := do(t, "REPORT", coll, query, map[string]string{
		"Content-Type": "application/xml", "Depth": "1",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("REPORT = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "RECURRENCE-ID") {
		t.Error("the answer lost the override")
	}
	if strings.Contains(body, "EXDATE") || strings.Contains(body, "RDATE") {
		t.Errorf("the answer carries the properties added for matching: %s", body)
	}
}

// Outlook names zones its own way. The dates of such an event cannot be
// compared with the range, and it used to be left out of every answer.
func TestCalendarQueryReturnsEventsWithAnUnknownZone(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	event := strings.ReplaceAll(seriesWithOverride, "Europe/Madrid", "W. Europe Standard Time")
	if resp, body := do(t, "PUT", coll+"win.ics", event, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}
	query := strings.Replace(calendarQuery("20260101T000000Z", "20260201T000000Z"),
		"<D:getetag/>", "<D:getetag/><C:calendar-data/>", 1)
	resp, body := do(t, "REPORT", coll, query, map[string]string{"Content-Type": "application/xml", "Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus || !strings.Contains(body, "win.ics") {
		t.Errorf("REPORT = %d without the event: %s", resp.StatusCode, body)
	}
	// Matching gives up on the recurrence; the answer must not.
	if !strings.Contains(body, "RRULE:FREQ=WEEKLY;COUNT=6") {
		t.Errorf("the event came back without its rule: %s", body)
	}
}
