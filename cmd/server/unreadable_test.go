package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUnreadableObjectIsNotReportedAsDeleted: a file the server cannot read (a
// permission or disk problem) used to be left out of every listing and answered
// 404, so clients deleted their copy of it.
func TestUnreadableObjectIsNotReportedAsDeleted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	for _, tc := range []struct{ coll, item, body, query, multiget string }{
		{
			"/caldav/alice/def-calendar/", "a.ics",
			"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:a\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
			`<C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><D:getetag/></D:prop><C:filter><C:comp-filter name="VCALENDAR"/></C:filter></C:calendar-query>`,
			`<C:calendar-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><D:prop><D:getetag/><C:calendar-data/></D:prop><D:href>/caldav/alice/def-calendar/a.ics</D:href></C:calendar-multiget>`,
		},
		{
			"/carddav/alice/def-addressbook/", "a.vcf",
			"BEGIN:VCARD\r\nVERSION:3.0\r\nUID:a\r\nFN:Ana\r\nEND:VCARD\r\n",
			`<C:addressbook-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:getetag/></D:prop><C:filter/></C:addressbook-query>`,
			`<C:addressbook-multiget xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:prop><D:getetag/><C:address-data/></D:prop><D:href>/carddav/alice/def-addressbook/a.vcf</D:href></C:addressbook-multiget>`,
		},
	} {
		t.Run(tc.item, func(t *testing.T) {
			srv, dataDir := newTestServer(t)
			coll := srv.URL + tc.coll
			if resp, out := do(t, "PUT", coll+tc.item, tc.body, nil); resp.StatusCode != http.StatusCreated {
				t.Fatalf("PUT = %d: %s", resp.StatusCode, out)
			}
			_, listing := syncReport(t, coll, "")
			_, rest, _ := strings.Cut(listing, "sync-token>")
			token, _, _ := strings.Cut(rest, "<")
			var file string
			_ = filepath.WalkDir(dataDir, func(p string, _ os.DirEntry, _ error) error {
				if filepath.Base(p) == tc.item {
					file = p
				}
				return nil
			})
			if err := os.Chmod(file, 0); err != nil {
				t.Fatal(err)
			}
			xml := map[string]string{"Content-Type": "application/xml", "Depth": "1"}

			if code, out := syncReport(t, coll, token); code != http.StatusInternalServerError {
				t.Errorf("sync-collection = %d, want 500: %s", code, out)
			}
			if resp, out := do(t, "REPORT", coll, tc.query, xml); resp.StatusCode != http.StatusInternalServerError {
				t.Errorf("query = %d, want 500: %s", resp.StatusCode, out)
			}
			if _, out := do(t, "REPORT", coll, tc.multiget, xml); strings.Contains(out, "404") || !strings.Contains(out, "500") {
				t.Errorf("multiget does not answer 500 for the object: %s", out)
			}
			for _, method := range []string{"GET", "DELETE"} {
				if resp, _ := do(t, method, coll+tc.item, "", nil); resp.StatusCode != http.StatusInternalServerError {
					t.Errorf("%s = %d, want 500", method, resp.StatusCode)
				}
			}
			if resp, _ := do(t, "PUT", coll+tc.item, tc.body, map[string]string{"If-None-Match": "*"}); resp.StatusCode != http.StatusInternalServerError {
				t.Errorf("PUT If-None-Match: * = %d, want 500", resp.StatusCode)
			}
			// The home set is still listed, with the collection in it.
			if resp, out := do(t, "PROPFIND", srv.URL+strings.Join(strings.Split(tc.coll, "/")[:3], "/")+"/", "", xml); resp.StatusCode != http.StatusMultiStatus || !strings.Contains(out, tc.coll) {
				t.Errorf("PROPFIND of the home set = %d: %s", resp.StatusCode, out)
			}

			if err := os.Chmod(file, 0o644); err != nil {
				t.Fatal(err)
			}
			if code, out := syncReport(t, coll, token); code != http.StatusMultiStatus || strings.Contains(out, tc.item) {
				t.Errorf("once readable again nothing has changed, got %d: %s", code, out)
			}
		})
	}
}
