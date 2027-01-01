package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"davcloud/internal/auth"
	"davcloud/internal/store"
)

// Conformance and concurrency tests added by the December 2026 review pass
// (namespace declarations, sync-collection deltas, conditional writes, UID
// rules, MKCALENDAR properties, free-busy-query, loopback default and the
// optional proxy secret). Each one failed before its fix.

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

// TestDeleteHonoursIfMatch: a DELETE carrying the ETag a client last saw must
// not remove an object another client changed since (Radicale answers 412).
func TestDeleteHonoursIfMatch(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/caldav/alice/def-calendar/e1.ics"
	resp, _ := do(t, "PUT", url, testICS, nil)
	etag := resp.Header.Get("ETag")
	if resp, _ := do(t, "DELETE", url, "", map[string]string{"If-Match": `"stale"`}); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("DELETE with a stale If-Match = %d, want 412", resp.StatusCode)
	}
	if resp, _ := do(t, "GET", url, "", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("the object is gone after a refused DELETE: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "DELETE", url, "", map[string]string{"If-Match": etag}); resp.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE with the current If-Match = %d, want 204", resp.StatusCode)
	}
}

// TestConcurrentCreatesOnlyOneWins: If-None-Match: * is how clients create
// without overwriting. Racing creates of the same name must not both succeed.
func TestConcurrentCreatesOnlyOneWins(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/caldav/alice/def-calendar/e1.ics"
	const n = 20
	codes := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := strings.Replace(testICS, "SUMMARY:prueba", fmt.Sprintf("SUMMARY:cliente %d", i), 1)
			req, _ := http.NewRequest("PUT", url, strings.NewReader(body))
			req.Header.Set("If-None-Match", "*")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				codes <- 0
				return
			}
			_ = resp.Body.Close()
			codes <- resp.StatusCode
		}(i)
	}
	wg.Wait()
	close(codes)
	created := 0
	for c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusPreconditionFailed:
		default:
			t.Errorf("unexpected status %d", c)
		}
	}
	if created != 1 {
		t.Errorf("%d concurrent creates succeeded, want exactly 1", created)
	}
}

// TestGetIfNoneMatchWinsOverIfModifiedSince: with both headers the ETag
// decides (RFC 9110 section 13.1.3); the date has one second resolution.
func TestGetIfNoneMatchWinsOverIfModifiedSince(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/caldav/alice/def-calendar/e1.ics"
	do(t, "PUT", url, testICS, nil)
	future := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	resp, _ := do(t, "GET", url, "", map[string]string{"If-None-Match": `"not-the-current-etag"`, "If-Modified-Since": future})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET with a stale If-None-Match = %d, want 200 (If-Modified-Since must be ignored)", resp.StatusCode)
	}
}

// TestProxySecret: with -proxy-secret only requests carrying it are served,
// so X-Remote-User cannot be asserted by anyone else who reaches the port.
func TestProxySecret(t *testing.T) {
	dir := t.TempDir()
	h := auth.ProxySecret("s3cret")(newHandler(store.New(dir), filepath.Join(dir, "ui"), "", false, defaultLimits()))
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	hdr := map[string]string{"Depth": "0", "X-Remote-User": "alice"}
	if resp, _ := do(t, "PROPFIND", srv.URL+"/caldav/alice/", "", hdr); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("PROPFIND without the secret = %d, want 401", resp.StatusCode)
	}
	hdr[auth.ProxySecretHeader] = "wrong"
	if resp, _ := do(t, "PROPFIND", srv.URL+"/caldav/alice/", "", hdr); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("PROPFIND with a wrong secret = %d, want 401", resp.StatusCode)
	}
	hdr[auth.ProxySecretHeader] = "s3cret"
	if resp, _ := do(t, "PROPFIND", srv.URL+"/caldav/alice/", "", hdr); resp.StatusCode != http.StatusMultiStatus {
		t.Errorf("PROPFIND with the secret = %d, want 207", resp.StatusCode)
	}
	if resp, _ := do(t, "OPTIONS", srv.URL+"/caldav/", "", nil); resp.StatusCode != http.StatusOK {
		t.Errorf("OPTIONS without the secret = %d, want 200 (capability probe)", resp.StatusCode)
	}
}

func TestIsLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:5232": true, "[::1]:5232": true, "localhost:5232": true,
		":5232": false, "0.0.0.0:5232": false, "10.0.0.5:5232": false,
	} {
		if got := isLoopback(addr); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

// TestMkcalendarKeepsClientProperties: the component set, colour and
// description sent with MKCALENDAR used to be dropped.
func TestMkcalendarKeepsClientProperties(t *testing.T) {
	srv, _ := newTestServer(t)
	body := `<?xml version="1.0" encoding="utf-8"?>
<C:mkcalendar xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:" xmlns:I="http://apple.com/ns/ical/">
  <D:set><D:prop>
    <D:displayname>Tareas</D:displayname>
    <C:supported-calendar-component-set><C:comp name="VTODO"/></C:supported-calendar-component-set>
    <C:calendar-description>Lista de la compra</C:calendar-description>
    <I:calendar-color>#ff0000ff</I:calendar-color>
  </D:prop></D:set>
</C:mkcalendar>`
	if resp, out := do(t, "MKCALENDAR", srv.URL+"/caldav/alice/tareas/", body, nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("MKCALENDAR = %d: %s", resp.StatusCode, out)
	}
	resp, out := do(t, "PROPFIND", srv.URL+"/caldav/alice/tareas/", "", map[string]string{"Depth": "0"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND = %d: %s", resp.StatusCode, out)
	}
	ms := parseMultiStatus(t, out)
	props := propsOf(ms, "/caldav/alice/tareas/")
	if got := textOf(props["http://apple.com/ns/ical/ calendar-color"]); got != "#ff0000ff" {
		t.Errorf("calendar-color = %q", got)
	}
	if got := textOf(props["urn:ietf:params:xml:ns:caldav calendar-description"]); got != "Lista de la compra" {
		t.Errorf("calendar-description = %q", got)
	}
	if !strings.Contains(out, `name="VTODO"`) || strings.Contains(out, `name="VEVENT"`) {
		t.Errorf("supported-calendar-component-set is not VTODO only: %s", out)
	}
}

// TestFreeBusyQuery: the report was advertised but answered 400 (go-webdav
// does not implement it).
func TestFreeBusyQuery(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	ev := func(uid, extra, start, end string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid +
			"\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:" + start + "\r\nDTEND:" + end + "\r\n" + extra +
			"END:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	for name, data := range map[string]string{
		"a.ics": ev("a", "", "20260105T090000Z", "20260105T100000Z"),
		"b.ics": ev("b", "", "20260105T093000Z", "20260105T110000Z"),                       // overlaps a: merged
		"c.ics": ev("c", "TRANSP:TRANSPARENT\r\n", "20260106T090000Z", "20260106T100000Z"), // free
		"d.ics": ev("d", "STATUS:CANCELLED\r\n", "20260107T090000Z", "20260107T100000Z"),   // free
		"e.ics": ev("e", "STATUS:TENTATIVE\r\n", "20260108T090000Z", "20260108T100000Z"),
		"f.ics": ev("f", "RRULE:FREQ=WEEKLY;COUNT=3\r\n", "20251229T120000Z", "20251229T130000Z"), // instances on 5 and 12 Jan in range
		"g.ics": ev("g", "", "20250101T090000Z", "20250101T100000Z"),                              // out of range
		// Every date of the lists counts: only 19 Jan is left of the rule, and 21 Jan is added.
		"h.ics": ev("h", "RRULE:FREQ=WEEKLY;COUNT=3\r\nEXDATE:20260112T150000Z,20260126T150000Z\r\nRDATE:20260121T150000Z\r\n", "20260112T150000Z", "20260112T160000Z"),
		"i.ics": ev("i", "RDATE:20260123T150000Z\r\n", "20260122T150000Z", "20260122T160000Z"), // no RRULE
	} {
		if resp, out := do(t, "PUT", coll+name, data, nil); resp.StatusCode != http.StatusCreated {
			t.Fatalf("PUT %s = %d: %s", name, resp.StatusCode, out)
		}
	}
	q := `<?xml version="1.0"?><C:free-busy-query xmlns:C="urn:ietf:params:xml:ns:caldav"><C:time-range start="20260101T000000Z" end="20260201T000000Z"/></C:free-busy-query>`
	resp, out := do(t, "REPORT", coll, q, map[string]string{"Content-Type": "application/xml", "Depth": "1"})
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/calendar") {
		t.Fatalf("free-busy-query = %d %s: %s", resp.StatusCode, resp.Header.Get("Content-Type"), out)
	}
	want := []string{
		"FREEBUSY;FBTYPE=BUSY:20260105T090000Z/20260105T110000Z",
		"FREEBUSY;FBTYPE=BUSY:20260105T120000Z/20260105T130000Z",
		"FREEBUSY;FBTYPE=BUSY:20260112T120000Z/20260112T130000Z",
		"FREEBUSY;FBTYPE=BUSY-TENTATIVE:20260108T090000Z/20260108T100000Z",
		"FREEBUSY;FBTYPE=BUSY:20260119T150000Z/20260119T160000Z",
		"FREEBUSY;FBTYPE=BUSY:20260121T150000Z/20260121T160000Z",
		"FREEBUSY;FBTYPE=BUSY:20260122T150000Z/20260122T160000Z",
		"FREEBUSY;FBTYPE=BUSY:20260123T150000Z/20260123T160000Z",
	}
	for _, line := range want {
		if !strings.Contains(out, line) {
			t.Errorf("missing %q in:\n%s", line, out)
		}
	}
	if got := strings.Count(out, "FREEBUSY;"); got != len(want) {
		t.Errorf("%d FREEBUSY lines, want %d:\n%s", got, len(want), out)
	}
}
