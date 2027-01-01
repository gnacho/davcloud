package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

// TestRecurrenceVectors stores each object and asks for it with a time-range,
// as a client does. The vectors are shared with the web UI; see
// testdata/README.md.
func TestRecurrenceVectors(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/recurrence-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name    string   `json:"name"`
		ICS     []string `json:"ics"`
		Windows []struct {
			Start    string `json:"start"`
			End      string `json:"end"`
			Expected bool   `json:"expected"`
		} `json:"windows"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		t.Run(v.Name, func(t *testing.T) {
			srv, _ := newTestServer(t)
			coll := srv.URL + "/caldav/alice/def-calendar/"
			body := strings.Join(v.ICS, "\r\n") + "\r\n"
			if resp, out := do(t, "PUT", coll+"v.ics", body, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
				t.Fatalf("PUT = %d: %s", resp.StatusCode, out)
			}
			for _, w := range v.Windows {
				resp, out := do(t, "REPORT", coll, calendarQuery(w.Start, w.End), map[string]string{"Content-Type": "application/xml", "Depth": "1"})
				if resp.StatusCode != http.StatusMultiStatus {
					t.Fatalf("REPORT = %d: %s", resp.StatusCode, out)
				}
				if got := strings.Contains(out, "v.ics"); got != w.Expected {
					t.Errorf("%s to %s: got %v, want %v", w.Start, w.End, got, w.Expected)
				}
			}
		})
	}
}
