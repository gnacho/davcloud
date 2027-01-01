package caldav

import (
	"strings"
	"testing"
	"time"

	webdavcaldav "github.com/emersion/go-webdav/caldav"
)

// TestTimeRangeOfTasksAndJournals covers the VTODO and VJOURNAL tables of RFC
// 4791 section 9.9. Any range used to leave both out, always.
func TestTimeRangeOfTasksAndJournals(t *testing.T) {
	const jan, feb, mar = "20260101T000000Z", "20260201T000000Z", "20260301T000000Z"
	cases := []struct {
		name, comp, props, start, end string
		want                          bool
	}{
		{"no dates", "VTODO", "", jan, feb, true},
		{"due in the range", "VTODO", "DUE:20260110T090000Z", jan, feb, true},
		{"due on a date", "VTODO", "DUE;VALUE=DATE:20260110", jan, feb, true},
		{"due out of the range", "VTODO", "DUE:20260110T090000Z", feb, mar, false},
		{"due where the range ends", "VTODO", "DUE:" + feb, jan, feb, true},
		{"due where the range starts", "VTODO", "DUE:" + jan, jan, feb, false},
		{"start and due around the range", "VTODO", "DTSTART:20251201T000000Z\nDUE:20260401T000000Z", jan, feb, true},
		{"start and due before the range", "VTODO", "DTSTART:20251201T000000Z\nDUE:20251202T000000Z", jan, feb, false},
		{"start and duration reaching the range", "VTODO", "DTSTART:20251231T230000Z\nDURATION:PT2H", jan, feb, true},
		{"start only", "VTODO", "DTSTART:20260110T090000Z", jan, feb, true},
		{"start only, out of the range", "VTODO", "DTSTART:20260110T090000Z", feb, mar, false},
		{"completed", "VTODO", "COMPLETED:20260110T090000Z", jan, feb, true},
		{"completed before", "VTODO", "COMPLETED:20260110T090000Z", feb, mar, false},
		{"created before, completed after", "VTODO", "CREATED:20251201T000000Z\nCOMPLETED:20260210T000000Z", jan, feb, true},
		{"created and completed before", "VTODO", "CREATED:20251201T000000Z\nCOMPLETED:20251202T000000Z", jan, feb, false},
		{"created before, still open", "VTODO", "CREATED:20251201T000000Z", jan, feb, true},
		{"created later", "VTODO", "CREATED:20260210T000000Z", jan, feb, false},
		{"series with start and due", "VTODO", "DTSTART:20251201T090000Z\nDUE:20251201T100000Z\nRRULE:FREQ=MONTHLY", jan, feb, true},
		{"series over before the range", "VTODO", "DTSTART:20251101T090000Z\nDUE:20251101T100000Z\nRRULE:FREQ=MONTHLY;COUNT=2", jan, feb, false},
		{"series on the due date", "VTODO", "DUE:20251201T090000Z\nRRULE:FREQ=MONTHLY", jan, feb, true},
		{"rule without any date", "VTODO", "RRULE:FREQ=MONTHLY", jan, feb, true},
		{"journal", "VJOURNAL", "DTSTART:20260110T090000Z", jan, feb, true},
		{"journal on a date", "VJOURNAL", "DTSTART;VALUE=DATE:20260110", "20260110T120000Z", feb, true},
		{"journal out of the range", "VJOURNAL", "DTSTART:20260110T090000Z", feb, mar, false},
		{"journal without date", "VJOURNAL", "", jan, feb, false},
		{"range with an end only", "VEVENT", "DTSTART:20260110T090000Z", "", feb, true},
		{"range with an end only, before", "VEVENT", "DTSTART:20260110T090000Z", "", jan, false},
		{"series, range with an end only", "VEVENT", "DTSTART:20260110T090000Z\nRRULE:FREQ=DAILY", "", feb, true},
		{"series, range with an end only, before", "VEVENT", "DTSTART:20260110T090000Z\nRRULE:FREQ=DAILY", "", jan, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := overrideObject(t, strings.ReplaceAll("BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:x\nBEGIN:"+tc.comp+"\nUID:u\nDTSTAMP:20260101T000000Z\n"+tc.props+"\nEND:"+tc.comp+"\nEND:VCALENDAR\n", "\n\n", "\n"))
			parse := func(s string) (out time.Time) {
				if s != "" {
					out, _ = time.Parse("20060102T150405Z", s)
				}
				return out
			}
			got, err := matchCalendarObject(webdavcaldav.CompFilter{Name: "VCALENDAR", Comps: []webdavcaldav.CompFilter{{
				Name: tc.comp, Start: parse(tc.start), End: parse(tc.end),
			}}}, obj)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestBudgetOfATaskRepeatingOnItsDueDate: the walk starts at DUE when there is
// no DTSTART, however short the range is.
func TestBudgetOfATaskRepeatingOnItsDueDate(t *testing.T) {
	obj := overrideObject(t, "BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:x\nBEGIN:VTODO\nUID:u\nDTSTAMP:20260101T000000Z\nDUE:19700101T000000Z\nRRULE:FREQ=SECONDLY\nEND:VTODO\nEND:VCALENDAR\n")
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if !OverInstanceBudget(obj.Data.Component, start, start.Add(time.Hour), 10000) {
		t.Error("the rule is expanded from 1970")
	}
}
