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
