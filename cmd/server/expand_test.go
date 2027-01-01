package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const expandSeries = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\n" +
	"BEGIN:VTIMEZONE\r\nTZID:Europe/Madrid\r\nBEGIN:STANDARD\r\nDTSTART:19701025T030000\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
	"BEGIN:VEVENT\r\nUID:s\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;TZID=Europe/Madrid:20260316T090000\r\nDTEND;TZID=Europe/Madrid:20260316T100000\r\n" +
	"RRULE:FREQ=WEEKLY;COUNT=5\r\nEXDATE;TZID=Europe/Madrid:20260406T090000\r\nSUMMARY:Serie\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:s\r\nDTSTAMP:20260101T000000Z\r\nRECURRENCE-ID;TZID=Europe/Madrid:20260323T090000\r\nDTSTART;TZID=Europe/Madrid:20260324T120000\r\nDTEND;TZID=Europe/Madrid:20260324T130000\r\nSUMMARY:Movida\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

func expandQuery(start, end string) string {
	return fmt.Sprintf(`<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><d:getetag/><c:calendar-data><c:expand start="%[1]s" end="%[2]s"/></c:calendar-data></d:prop><c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"><c:time-range start="%[1]s" end="%[2]s"/></c:comp-filter></c:comp-filter></c:filter></c:calendar-query>`, start, end)
}

func expandMultiget(href, start, end string) string {
	return fmt.Sprintf(`<c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><c:calendar-data><c:expand start="%s" end="%s"/></c:calendar-data></d:prop><d:href>%s</d:href></c:calendar-multiget>`, start, end, href)
}

// RFC 4791 section 9.6.5: with expand, the server returns the instances that
// overlap the range, in UTC, without the rule or the zones.
func TestExpand(t *testing.T) {
	ts, _ := newTestServer(t)
	xmlHdr := map[string]string{"Content-Type": "application/xml", "Depth": "1"}
	const coll = "/caldav/alice/def-calendar/"
	put := func(name, body string) {
		t.Helper()
		resp, out := do(t, "PUT", ts.URL+coll+name, body, map[string]string{"Content-Type": "text/calendar"})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("PUT %s: %d %s", name, resp.StatusCode, out)
		}
	}
	put("s.ics", expandSeries)
	single := func(uid, props string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTAMP:20260101T000000Z\r\n" + props + "END:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	put("day.ics", single("day", "DTSTART;VALUE=DATE:20270301\r\nDTEND;VALUE=DATE:20270302\r\nRRULE:FREQ=DAILY;COUNT=3\r\n"))
	put("float.ics", single("float", "DTSTART:20280301T080000\r\nDURATION:PT1H\r\nRRULE:FREQ=DAILY;COUNT=2\r\n"))
	put("big.ics", single("big", "DTSTART:20290101T080000Z\r\nRRULE:FREQ=DAILY\r\nDESCRIPTION:"+strings.Repeat("x", 300_000)+"\r\n"))

	report := func(body string) (int, string) {
		resp, out := do(t, "REPORT", ts.URL+coll, body, xmlHdr)
		return resp.StatusCode, strings.ReplaceAll(out, "&#xD;", "")
	}
	tests := []struct {
		name, body   string
		want, absent []string
		events       int
	}{
		{
			"query with a clock change, an exclusion and a moved instance",
			expandQuery("20260301T000000Z", "20260501T000000Z"),
			[]string{
				"DTSTART:20260316T080000Z", "RECURRENCE-ID:20260316T080000Z",
				"DTSTART:20260324T110000Z", "RECURRENCE-ID:20260323T080000Z", "SUMMARY:Movida",
				"DTSTART:20260330T070000Z", "DTEND:20260330T080000Z",
				"DTSTART:20260413T070000Z",
			},
			[]string{"RRULE", "EXDATE", "VTIMEZONE", "TZID", "20260406", "DTSTART:20260323"}, 4,
		},
		{
			"only the instances of the range",
			expandQuery("20260330T073000Z", "20260331T000000Z"),
			[]string{"DTSTART:20260330T070000Z"}, []string{"Movida", "20260316", "20260413"}, 1,
		},
		{
			"multiget",
			expandMultiget(coll+"s.ics", "20260410T000000Z", "20260420T000000Z"),
			[]string{"DTSTART:20260413T070000Z"}, []string{"RRULE"}, 1,
		},
		{
			"whole days stay as dates",
			expandQuery("20270302T000000Z", "20270303T000000Z"),
			[]string{"DTSTART;VALUE=DATE:20270302", "DTEND;VALUE=DATE:20270303", "RECURRENCE-ID;VALUE=DATE:20270302"}, []string{"RRULE"}, 1,
		},
		{
			"floating times stay floating",
			expandQuery("20280302T000000Z", "20280303T000000Z"),
			[]string{"DTSTART:20280302T080000\n", "DURATION:PT1H"}, []string{"RRULE"}, 1,
		},
		{
			"too much data comes back as the series",
			expandQuery("20290101T000000Z", "20300101T000000Z"),
			[]string{"RRULE:FREQ=DAILY"}, []string{"RECURRENCE-ID"}, 1,
		},
		{
			"no instance in the range comes back as the series",
			expandMultiget(coll+"s.ics", "20250101T000000Z", "20250201T000000Z"),
			[]string{"RRULE:FREQ=WEEKLY;COUNT=5"}, nil, 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, out := report(tt.body)
			out = strings.ReplaceAll(strings.ReplaceAll(out, "&#xD;", ""), "\r", "")
			out = strings.ReplaceAll(out, "&#xA;", "\n")
			if len(out) > 400_000 {
				t.Fatalf("answer of %d bytes", len(out))
			}
			if code != http.StatusMultiStatus {
				t.Fatalf("status %d: %s", code, out)
			}
			if n := strings.Count(out, "BEGIN:VEVENT"); n != tt.events {
				t.Errorf("%d events, want %d\n%.1200s", n, tt.events, out)
			}
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q\n%.1200s", w, out)
				}
			}
			for _, a := range tt.absent {
				if strings.Contains(out, a) {
					t.Errorf("unexpected %q\n%.1200s", a, out)
				}
			}
		})
	}

	if code, _ := report(expandMultiget(coll+"s.ics", "20260101", "20260201")); code != http.StatusBadRequest {
		t.Errorf("expand without UTC times: %d, want 400", code)
	}
	if _, out := do(t, "GET", ts.URL+coll+"s.ics", "", nil); !strings.Contains(out, "RRULE:FREQ=WEEKLY;COUNT=5") {
		t.Error("the stored series lost its rule")
	}
}
