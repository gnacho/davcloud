package main

import (
	"net/http"
	"strings"
	"testing"
)

// Tests for the fixes of the December 2026 review. Each one failed before its
// fix.

// TestPropfindDeclaresTheOtherServiceNamespace: a client discovering both
// services asks for calendar-home-set and addressbook-home-set in one
// PROPFIND. The property of the other service is answered 404, and its
// prefix must be declared or the whole multistatus is malformed.
func TestPropfindDeclaresTheOtherServiceNamespace(t *testing.T) {
	srv, _ := newTestServer(t)
	body := `<?xml version="1.0"?><D:propfind xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:CR="urn:ietf:params:xml:ns:carddav"><D:prop><C:calendar-home-set/><CR:addressbook-home-set/></D:prop></D:propfind>`
	for _, ep := range []string{"/caldav/alice/", "/carddav/alice/"} {
		resp, out := do(t, "PROPFIND", srv.URL+ep, body, map[string]string{"Depth": "0"})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("PROPFIND %s = %d: %s", ep, resp.StatusCode, out)
		}
		ms := parseMultiStatus(t, out) // also checks every prefix is declared
		if len(notFoundOf(ms, ep)) != 1 {
			t.Errorf("%s: want exactly the other service's home set as 404, got %v", ep, notFoundOf(ms, ep))
		}
	}
}

// TestNoNamespacePropertyKeepsResponsesValid: a property in no namespace
// stored with PROPPATCH used to be echoed with xmlns:ns0="", which is not
// well-formed XML, in every later PROPFIND of the home set.
func TestNoNamespacePropertyKeepsResponsesValid(t *testing.T) {
	srv, _ := newTestServer(t)
	resp, out := do(t, "PROPPATCH", srv.URL+"/caldav/alice/def-calendar/",
		`<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop><color xmlns="">red</color></D:prop></D:set></D:propertyupdate>`, nil)
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH = %d: %s", resp.StatusCode, out)
	}
	if strings.Contains(out, `=""`) {
		t.Errorf("PROPPATCH answer binds a prefix to the empty namespace: %s", out)
	}
	resp, out = do(t, "PROPFIND", srv.URL+"/caldav/alice/", "", map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND = %d: %s", resp.StatusCode, out)
	}
	if strings.Contains(out, `=""`) {
		t.Errorf("PROPFIND binds a prefix to the empty namespace")
	}
	ms := parseMultiStatus(t, out)
	if got := textOf(propsOf(ms, "/caldav/alice/def-calendar/")[" color"]); got != "red" {
		t.Errorf("no-namespace property = %q, want red", got)
	}
}

// syncReport runs REPORT sync-collection and returns the status and body.
func syncReport(t *testing.T, coll, token string) (int, string) {
	t.Helper()
	body := `<?xml version="1.0"?><D:sync-collection xmlns:D="DAV:"><D:sync-token>` + token +
		`</D:sync-token><D:sync-level>1</D:sync-level><D:prop><D:getetag/></D:prop></D:sync-collection>`
	resp, out := do(t, "REPORT", coll, body, map[string]string{"Content-Type": "application/xml"})
	return resp.StatusCode, out
}

// TestSyncCollectionReportsDeletionsAndChanges: RFC 6578 deltas. A deletion
// on the server must reach a client holding an older token as a 404 member;
// before, the stale token got the current listing only, so the deleted item
// stayed on every other device.
func TestSyncCollectionReportsDeletionsAndChanges(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	put := func(uid, summary string) {
		t.Helper()
		ics := strings.Replace(strings.Replace(testICS, "UID:e1", "UID:"+uid, 1), "SUMMARY:prueba", "SUMMARY:"+summary, 1)
		if resp, out := do(t, "PUT", coll+uid+".ics", ics, nil); resp.StatusCode >= 300 {
			t.Fatalf("PUT %s = %d: %s", uid, resp.StatusCode, out)
		}
	}
	put("a", "uno")
	put("b", "dos")
	put("c", "tres")

	code, out := syncReport(t, coll, "")
	if code != http.StatusMultiStatus {
		t.Fatalf("initial sync = %d: %s", code, out)
	}
	first := parseMultiStatus(t, out)
	if len(first.Responses) != 3 {
		t.Fatalf("initial sync hrefs = %v, want 3", hrefsOf(first))
	}

	put("b", "dos editado") // changed
	if resp, _ := do(t, "DELETE", coll+"c.ics", "", nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE = %d", resp.StatusCode)
	}
	put("d", "cuatro") // added

	code, out = syncReport(t, coll, first.SyncToken)
	if code != http.StatusMultiStatus {
		t.Fatalf("delta sync = %d: %s", code, out)
	}
	delta := parseMultiStatus(t, out)
	got := map[string]string{}
	for _, r := range delta.Responses {
		got[r.Href] = r.Status
		for _, ps := range r.Propstats {
			if got[r.Href] == "" {
				got[r.Href] = ps.Status
			}
		}
	}
	want := map[string]string{
		"/caldav/alice/def-calendar/b.ics": "200",
		"/caldav/alice/def-calendar/c.ics": "404",
		"/caldav/alice/def-calendar/d.ics": "200",
	}
	if len(got) != len(want) {
		t.Errorf("delta = %v, want %v", got, want)
	}
	for href, code := range want {
		if !strings.Contains(got[href], code) {
			t.Errorf("delta %s = %q, want %s", href, got[href], code)
		}
	}
	if delta.SyncToken == first.SyncToken {
		t.Error("sync token did not change")
	}
}

// TestSyncCollectionUnknownTokenIs403: a token the server never issued (or
// pruned) must make the client start over, with the precondition RFC 6578
// names.
func TestSyncCollectionUnknownTokenIs403(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	for _, tok := range []string{
		"http://davcloud/ns/sync/" + strings.Repeat("0", 64),
		"http://davcloud/ns/sync/../../../etc/passwd",
		"http://radicale.org/ns/sync/abc",
	} {
		code, out := syncReport(t, coll, tok)
		if code != http.StatusForbidden || !strings.Contains(out, "valid-sync-token") {
			t.Errorf("token %q = %d %s, want 403 valid-sync-token", tok, code, out)
		}
	}
}
