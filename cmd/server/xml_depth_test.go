package main

import (
	"net/http"
	"strings"
	"testing"
)

// Issue #83: a REPORT body with deeply nested XML used to kill the process with
// `fatal error: stack overflow`, not a recoverable panic. The recursion is
// RawXMLValue.UnmarshalXML in go-webdav, one frame per nesting level with no
// bound, and REPORT is the one method dav.go delegates to the library handler.
//
// Upstream capped it at 1000 levels in go-webdav 14ed676, which is what the
// v0.8.2 tag this now pins contains. These tests hold us to that cap, because
// the protection lives in a dependency: a future bump that loses it would
// otherwise be silent until a client crashed the server.
//
// Why 1001 levels and not the 13,000,000 that reproduced the crash: with the
// cap in place the rejection happens at 1001, and that body is 7 KB instead of
// 91 MB. The large number is in the issue, measured; the test does not need to
// pay for it on every run.
const (
	overCap  = 1001
	underCap = 100
)

func nestedXML(depth int) string {
	return strings.Repeat("<a>", depth) + strings.Repeat("</a>", depth)
}

// TestDeepREPORTBodyIsRejected is the regression proper. Both queries go
// through the same decoder, and both are covered because the method that
// reaches it is the delegated one, not anything of ours.
func TestDeepREPORTBodyIsRejected(t *testing.T) {
	srv, _ := newLimitTestServer(t, defaultLimits())

	for _, c := range []struct{ name, path, body string }{
		{
			"calendar-query",
			"/caldav/alice/def-calendar/",
			`<?xml version="1.0"?><C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">` +
				`<D:prop>` + nestedXML(overCap) + `</D:prop>` +
				`<C:filter><C:comp-filter name="VCALENDAR"/></C:filter></C:calendar-query>`,
		},
		{
			"addressbook-query",
			"/carddav/alice/def-addressbook/",
			`<?xml version="1.0"?><C:addressbook-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">` +
				`<D:prop>` + nestedXML(overCap) + `</D:prop></C:addressbook-query>`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, body := do(t, "REPORT", srv.URL+c.path, c.body, map[string]string{
				"Content-Type": "application/xml",
				"Depth":        "1",
			})
			// The point is that the process is still here to answer at all. The
			// status is asserted so that "rejected" cannot quietly become
			// "served the whole nested tree back".
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("REPORT with %d nested elements = %d, want 400. body: %s", overCap, resp.StatusCode, body)
			}
			if !strings.Contains(body, "max XML depth") {
				t.Fatalf("rejected for the wrong reason: %s", body)
			}
		})
	}
}

// TestNestedREPORTBodyUnderTheCapIsServed stops the test above from passing
// because everything is refused. A client sending a handful of nested elements
// - CalDAV filters nest four or five deep in normal use - has to still get its
// report.
func TestNestedREPORTBodyUnderTheCapIsServed(t *testing.T) {
	srv, _ := newLimitTestServer(t, defaultLimits())

	body := `<?xml version="1.0"?><C:calendar-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">` +
		`<D:prop>` + nestedXML(underCap) + `</D:prop>` +
		`<C:filter><C:comp-filter name="VCALENDAR"/></C:filter></C:calendar-query>`

	resp, got := do(t, "REPORT", srv.URL+"/caldav/alice/def-calendar/", body, map[string]string{
		"Content-Type": "application/xml",
		"Depth":        "1",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("REPORT with %d nested elements = %d, want 207. body: %s", underCap, resp.StatusCode, got)
	}
}

// TestDeepBodyOnOurOwnParsersIsHarmless records the other half of the
// measurement, which is the half that says where the problem was not.
//
// PROPFIND, PROPPATCH and sync-collection are parsed by internal/dav into flat
// structs, so they never recursed and were never at risk. Measured with
// 13,000,000 levels on a real collection: 207, 207 and 207, no crash. Asserted
// here with 1001, which is above the library's cap, to pin the distinction: if
// one of these parsers is ever rewritten on top of the library decoder, it
// would start answering 400 and this test says so.
func TestDeepBodyOnOurOwnParsersIsHarmless(t *testing.T) {
	srv, _ := newLimitTestServer(t, defaultLimits())
	const coll = "/caldav/alice/def-calendar/"

	for _, c := range []struct{ name, method, body string }{
		{
			"PROPFIND",
			"PROPFIND",
			`<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop>` + nestedXML(overCap) + `</D:prop></D:propfind>`,
		},
		{
			"PROPPATCH",
			"PROPPATCH",
			`<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:"><D:set><D:prop>` + nestedXML(overCap) + `</D:prop></D:set></D:propertyupdate>`,
		},
		{
			"sync-collection",
			"REPORT",
			`<?xml version="1.0"?><D:sync-collection xmlns:D="DAV:"><D:sync-token/><D:prop>` + nestedXML(overCap) + `</D:prop></D:sync-collection>`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp, body := do(t, c.method, srv.URL+coll, c.body, map[string]string{
				"Content-Type": "application/xml",
				"Depth":        "1",
			})
			if resp.StatusCode != http.StatusMultiStatus {
				t.Fatalf("%s with %d nested elements = %d, want 207. body: %s", c.name, overCap, resp.StatusCode, body)
			}
		})
	}
}
