package main

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"davcloud/internal/store"
)

// --- multistatus parsing helpers -------------------------------------------

type propElt struct {
	XMLName xml.Name
	Inner   string `xml:",innerxml"`
}

// textOf returns the text content of a property. encoding/xml does not fill a
// chardata field on a struct that also captures innerxml, so the escaped text
// is decoded here.
func textOf(p propElt) string {
	var v struct {
		Text string `xml:",chardata"`
	}
	if err := xml.Unmarshal([]byte("<v>"+p.Inner+"</v>"), &v); err != nil {
		return p.Inner
	}
	return v.Text
}

type propContainer struct {
	Props []propElt `xml:",any"`
}

type propstatElt struct {
	Prop   propContainer `xml:"prop"`
	Status string        `xml:"status"`
}

type responseElt struct {
	Href      string        `xml:"href"`
	Status    string        `xml:"status"` // set for members without propstat (sync-collection 404)
	Propstats []propstatElt `xml:"propstat"`
}

type multistatusDoc struct {
	XMLName   xml.Name      `xml:"DAV: multistatus"`
	Responses []responseElt `xml:"response"`
	SyncToken string        `xml:"sync-token"`
}

func parseMultiStatus(t *testing.T, body string) multistatusDoc {
	t.Helper()
	var doc multistatusDoc
	if err := xml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("multistatus is not valid XML: %v\nbody: %s", err, body)
	}
	assertDeclaredPrefixes(t, body)
	return doc
}

// assertDeclaredPrefixes checks that every element prefix used in the
// document is declared on the root element. Go's decoder is lenient with
// unbound prefixes, so without this a multistatus that a strict parser (and
// some DAV clients) would reject slips through the tests.
func assertDeclaredPrefixes(t *testing.T, body string) {
	t.Helper()
	declared := map[string]bool{}
	for _, m := range declaredRe.FindAllStringSubmatch(body, -1) {
		declared[m[1]] = true
	}
	for _, m := range usedRe.FindAllStringSubmatch(body, -1) {
		if !declared[m[1]] {
			t.Errorf("prefix %q is used but not declared on the root element", m[1])
		}
	}
}

var (
	declaredRe = regexp.MustCompile(`xmlns:([A-Za-z0-9]+)=`)
	usedRe     = regexp.MustCompile(`</?([A-Za-z0-9]+):[A-Za-z0-9]`)
)

// propsOf returns the properties answered with 200 for one href, keyed by
// "space local".
func propsOf(ms multistatusDoc, href string) map[string]propElt {
	out := map[string]propElt{}
	for _, resp := range ms.Responses {
		if resp.Href != href {
			continue
		}
		for _, ps := range resp.Propstats {
			if !strings.Contains(ps.Status, "200") {
				continue
			}
			for _, p := range ps.Prop.Props {
				out[p.XMLName.Space+" "+p.XMLName.Local] = p
			}
		}
	}
	return out
}

// notFoundOf returns the property names answered with 404 for one href.
func notFoundOf(ms multistatusDoc, href string) []string {
	var out []string
	for _, resp := range ms.Responses {
		if resp.Href != href {
			continue
		}
		for _, ps := range resp.Propstats {
			if !strings.Contains(ps.Status, "404") {
				continue
			}
			for _, p := range ps.Prop.Props {
				out = append(out, p.XMLName.Space+" "+p.XMLName.Local)
			}
		}
	}
	return out
}

func hrefsOf(ms multistatusDoc) []string {
	out := make([]string, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		out = append(out, r.Href)
	}
	return out
}

// keysOf lists the property names of a parsed resource, for diagnostics.
func keysOf(props map[string]propElt) []string {
	out := make([]string, 0, len(props))
	for k := range props {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- tests -----------------------------------------------------------------

// TestPropfindHomeSetListsFlatCollections is the core parity test: a PROPFIND
// with Depth: 1 on the home set must list the user's collections with the same
// hrefs Radicale produces, one level flatter than go-webdav's own layout.
func TestPropfindHomeSetListsFlatCollections(t *testing.T) {
	srv, _ := newTestServer(t)

	body := `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:cs="http://calendarserver.org/ns/">
  <d:prop><d:resourcetype/><d:displayname/><cs:getctag/></d:prop>
</d:propfind>`
	resp, out := do(t, "PROPFIND", srv.URL+"/caldav/alice/", body, map[string]string{
		"Depth":        "1",
		"Content-Type": "application/xml; charset=utf-8",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND home set = %d, want 207: %s", resp.StatusCode, out)
	}
	ms := parseMultiStatus(t, out)
	hrefs := hrefsOf(ms)
	if len(hrefs) < 2 {
		t.Fatalf("home set listing returned %d responses, want the home set plus the default calendar: %v", len(hrefs), hrefs)
	}
	if hrefs[0] != "/caldav/alice/" {
		t.Errorf("first href = %q, want /caldav/alice/", hrefs[0])
	}
	cal := propsOf(ms, "/caldav/alice/def-calendar/")
	if len(cal) == 0 {
		t.Fatalf("default calendar not listed under the home set: %v", hrefs)
	}
	if !strings.Contains(cal["DAV: resourcetype"].Inner, "calendar") {
		t.Errorf("calendar resourcetype = %q, want a caldav calendar element", cal["DAV: resourcetype"].Inner)
	}
	if !strings.Contains(textOf(cal["DAV: displayname"]), "Personal Calendar") {
		t.Errorf("calendar displayname = %q, want Personal Calendar\ndoc: %s", textOf(cal["DAV: displayname"]), out)
	}
	if textOf(cal["http://calendarserver.org/ns/ getctag"]) == "" {
		t.Errorf("calendar has no getctag\nprops sent: %v\ndoc: %s", keysOf(cal), out)
	}
}

// TestPropfindCollectionListsItems checks the Depth: 1 listing of a calendar
// itself: the objects, with their ETags and the flat hrefs.
func TestPropfindCollectionListsItems(t *testing.T) {
	srv, _ := newTestServer(t)

	if resp, body := do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/e1.ics", testICS, map[string]string{
		"Content-Type": "text/calendar",
	}); resp.StatusCode >= 300 {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	req := `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:"><d:prop><d:getetag/><d:getcontenttype/><d:displayname/></d:prop></d:propfind>`
	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/alice/def-calendar/", req, map[string]string{
		"Depth":        "1",
		"Content-Type": "application/xml; charset=utf-8",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND collection = %d, want 207: %s", resp.StatusCode, body)
	}
	ms := parseMultiStatus(t, body)
	itemHref := "/caldav/alice/def-calendar/e1.ics"
	item := propsOf(ms, itemHref)
	if len(item) == 0 {
		t.Fatalf("item %s not listed: %v", itemHref, hrefsOf(ms))
	}
	if !strings.HasPrefix(textOf(item["DAV: getetag"]), `"`) {
		t.Errorf("item getetag = %q, want a quoted ETag", textOf(item["DAV: getetag"]))
	}
	if !strings.Contains(textOf(item["DAV: getcontenttype"]), "text/calendar") {
		t.Errorf("item getcontenttype = %q", textOf(item["DAV: getcontenttype"]))
	}
}

// TestPropfindUnknownPropertyIs404 checks the RFC 4918 requirement that
// unsupported properties are answered in a separate 404 propstat instead of
// being silently dropped.
func TestPropfindUnknownPropertyIs404(t *testing.T) {
	srv, _ := newTestServer(t)

	req := `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:ic="http://apple.com/ns/ical/">
  <d:prop><d:displayname/><d:quota-available-bytes/><ic:calendar-color/></d:prop>
</d:propfind>`
	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/alice/def-calendar/", req, map[string]string{
		"Depth":        "0",
		"Content-Type": "application/xml; charset=utf-8",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND = %d, want 207: %s", resp.StatusCode, body)
	}
	ms := parseMultiStatus(t, body)
	href := "/caldav/alice/def-calendar/"
	if got := propsOf(ms, href); len(got) == 0 {
		t.Error("displayname was not answered with 200")
	}
	missing := strings.Join(notFoundOf(ms, href), ",")
	if !strings.Contains(missing, "quota-available-bytes") || !strings.Contains(missing, "calendar-color") {
		t.Errorf("404 propstat = %q, want quota-available-bytes and calendar-color", missing)
	}
}

// TestPropfindCtagChangesWithContent checks that the collection tag changes
// when the collection content changes: without sync-collection this is what
// lets clients detect changes cheaply.
func TestPropfindCtagChangesWithContent(t *testing.T) {
	srv, _ := newTestServer(t)

	req := `<?xml version="1.0" encoding="utf-8"?>
<d:propfind xmlns:d="DAV:" xmlns:cs="http://calendarserver.org/ns/">
  <d:prop><cs:getctag/></d:prop></d:propfind>`
	getCtag := func() string {
		t.Helper()
		resp, body := do(t, "PROPFIND", srv.URL+"/caldav/alice/def-calendar/", req, map[string]string{"Depth": "0"})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("PROPFIND = %d: %s", resp.StatusCode, body)
		}
		return textOf(propsOf(parseMultiStatus(t, body), "/caldav/alice/def-calendar/")["http://calendarserver.org/ns/ getctag"])
	}

	before := getCtag()
	if before == "" {
		t.Fatal("no ctag")
	}
	if resp, body := do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/e1.ics", testICS, map[string]string{
		"Content-Type": "text/calendar",
	}); resp.StatusCode >= 300 {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}
	if after := getCtag(); after == before {
		t.Errorf("ctag did not change after adding an item: %q", after)
	}
}

// TestMkcalendarCreatesCollection covers collection creation, which the
// library handler refuses on the flat layout.
func TestMkcalendarCreatesCollection(t *testing.T) {
	srv, dataDir := newTestServer(t)

	body := `<?xml version="1.0" encoding="utf-8"?>
<cal:mkcalendar xmlns:cal="urn:ietf:params:xml:ns:caldav" xmlns:d="DAV:">
  <d:set><d:prop><d:displayname>Trabajo</d:displayname></d:prop></d:set>
</cal:mkcalendar>`
	resp, out := do(t, "MKCALENDAR", srv.URL+"/caldav/alice/trabajo", body, map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("MKCALENDAR = %d, want 201: %s", resp.StatusCode, out)
	}
	props := filepath.Join(dataDir, "collection-root", "alice", "trabajo", ".Radicale.props")
	b, err := os.ReadFile(props)
	if err != nil {
		t.Fatalf("collection props missing: %v", err)
	}
	if !strings.Contains(string(b), "Trabajo") || !strings.Contains(string(b), "VCALENDAR") {
		t.Errorf("collection props = %s, want the displayname and the VCALENDAR tag", b)
	}

	// Recreating it is a conflict, not a silent overwrite.
	resp, _ = do(t, "MKCALENDAR", srv.URL+"/caldav/alice/trabajo", body, map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
	})
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("second MKCALENDAR = %d, want 405", resp.StatusCode)
	}
}

// TestWellKnownRedirects implements RFC 6764 discovery.
func TestWellKnownRedirects(t *testing.T) {
	srv, _ := newTestServer(t)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for _, tc := range []struct{ path, want string }{
		{"/.well-known/caldav", "/caldav/alice/"},
		{"/.well-known/carddav", "/carddav/alice/"},
	} {
		resp, err := client.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMovedPermanently {
			t.Errorf("GET %s = %d, want 301", tc.path, resp.StatusCode)
		}
		if got := resp.Header.Get("Location"); got != tc.want {
			t.Errorf("GET %s redirected to %q, want %q", tc.path, got, tc.want)
		}
	}
}

// TestWellKnownRedirectsInDavRootMode covers issue #47: discovery must keep
// working in the mode the OpenCloud proxy uses, where the DAV handler owns
// every path and would otherwise claim the well-known paths as a collection.
func TestWellKnownRedirectsInDavRootMode(t *testing.T) {
	dir := t.TempDir()
	st := store.New(dir)
	srv := httptest.NewServer(newHandler(st, filepath.Join(dir, "missing-ui"), "alice", true, defaultLimits()))
	t.Cleanup(srv.Close)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for _, tc := range []struct{ path, want string }{
		{"/.well-known/caldav", "/caldav/alice/"},
		{"/.well-known/carddav", "/carddav/alice/"},
	} {
		resp, err := client.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMovedPermanently {
			t.Errorf("GET %s = %d, want 301", tc.path, resp.StatusCode)
		}
		if got := resp.Header.Get("Location"); got != tc.want {
			t.Errorf("GET %s redirected to %q, want %q", tc.path, got, tc.want)
		}
	}

	// The redirect target must still be served by the catch-all DAV handler.
	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/alice/", "", map[string]string{"Depth": "0"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /caldav/alice/ in dav-root mode = %d, want 207: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "current-user-principal") {
		t.Errorf("PROPFIND body has no current-user-principal: %s", body)
	}
}

// TestOptionsNeedsNoIdentity covers issue #48: the OpenCloud proxy does not
// authenticate OPTIONS, so capability probing must work without a user while
// every method that touches data keeps requiring one.
func TestOptionsNeedsNoIdentity(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(newHandler(store.New(dir), filepath.Join(dir, "missing-ui"), "", true, defaultLimits()))
	t.Cleanup(srv.Close)

	resp, body := do(t, "OPTIONS", srv.URL+"/caldav/", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OPTIONS without identity = %d, want 200: %s", resp.StatusCode, body)
	}
	if dav := resp.Header.Get("DAV"); !strings.Contains(dav, "calendar-access") {
		t.Errorf("DAV header = %q, want calendar-access", dav)
	}
	if allow := resp.Header.Get("Allow"); !strings.Contains(allow, "REPORT") || !strings.Contains(allow, "PROPFIND") {
		t.Errorf("Allow header = %q, want the DAV method list", allow)
	}

	for _, method := range []string{"GET", "PROPFIND", "REPORT", "PUT", "DELETE"} {
		resp, body := do(t, method, srv.URL+"/caldav/alice/", "", map[string]string{"Depth": "0"})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without identity = %d, want 401: %s", method, resp.StatusCode, body)
		}
	}
}

// TestPutGetAreByteIdentical is the core of issue #6: the file on disk must
// be exactly the request body (like Radicale, which stores the item as sent)
// and GET must serve exactly those bytes. That is what keeps the data volume
// interchangeable with Radicale for the rollback drill.
func TestPutGetAreByteIdentical(t *testing.T) {
	srv, dataDir := newTestServer(t)

	raw := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//odd order//test//ES\r\n" +
		"X-WR-CALNAME:Raw\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:raw-1\r\n" +
		"DTSTAMP:20261016T120000Z\r\n" +
		"DTSTART:20261020T090000Z\r\n" +
		"DTEND:20261020T100000Z\r\n" +
		"SUMMARY:Orden no alfabetico, con acentos: ñ\r\n" +
		"X-ODD-PROP;PARAM=uno:valor\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"

	if resp, body := do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/raw-1.ics", raw, map[string]string{
		"Content-Type": "text/calendar; charset=utf-8",
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	onDisk, err := os.ReadFile(filepath.Join(dataDir, "collection-root", "alice", "def-calendar", "raw-1.ics"))
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != raw {
		t.Errorf("the file on disk is not byte identical to the request body:\n--- disk ---\n%q\n--- sent ---\n%q", onDisk, raw)
	}

	resp, body := do(t, "GET", srv.URL+"/caldav/alice/def-calendar/raw-1.ics", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d", resp.StatusCode)
	}
	if body != raw {
		t.Errorf("GET body is not byte identical to what was PUT:\n%q", body)
	}
}

// TestPutUIDRules: like Radicale (and RFC 4791/6352), the resource name is
// free, but one UID lives under one name only and an object keeps its UID.
// The name used to have to equal the UID, which rejected clients that name
// objects their own way and left items migrated from Radicale under other
// names read-only.
func TestPutUIDRules(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	resp, body := do(t, "PUT", coll+"otro-nombre.ics", testICS, map[string]string{
		"Content-Type": "text/calendar",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT with a name that differs from the UID = %d, want 201: %s", resp.StatusCode, body)
	}
	// The same UID under a second name is a conflict naming the holder.
	resp, body = do(t, "PUT", coll+"e1.ics", testICS, map[string]string{"Content-Type": "text/calendar"})
	if resp.StatusCode != http.StatusConflict || !strings.Contains(body, "no-uid-conflict") ||
		!strings.Contains(body, "/caldav/alice/def-calendar/otro-nombre.ics") {
		t.Errorf("PUT of a duplicate UID = %d %s, want 409 no-uid-conflict naming otro-nombre.ics", resp.StatusCode, body)
	}
	// An existing object cannot change its UID.
	resp, body = do(t, "PUT", coll+"otro-nombre.ics", strings.Replace(testICS, "UID:e1", "UID:e9", 1), map[string]string{"Content-Type": "text/calendar"})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("PUT changing the UID of an object = %d %s, want 409", resp.StatusCode, body)
	}
	// Updating it with the same UID is fine, and is a 204.
	resp, body = do(t, "PUT", coll+"otro-nombre.ics", strings.Replace(testICS, "SUMMARY:prueba", "SUMMARY:cambio", 1), map[string]string{"Content-Type": "text/calendar"})
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("ETag") == "" {
		t.Errorf("PUT update = %d (ETag %q) %s, want 204 with an ETag", resp.StatusCode, resp.Header.Get("ETag"), body)
	}
}

// twoUIDsICS carries two unrelated events, in the order that used to slip
// through: validateItem kept the last UID it saw, so a body whose final UID
// matched the resource name was accepted and the first event became a
// component no client could address on its own.
const twoUIDsICS = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"PRODID:-//davcloud//test//EN\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:e1\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"DTSTART:20260102T100000Z\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:e2\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"DTSTART:20260103T100000Z\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

// noUIDICS holds a second component without UID, which used to be skipped by
// the loop: the object was stored and one of its components was unaddressable.
const noUIDICS = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"PRODID:-//davcloud//test//EN\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:e1\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"DTSTART:20260102T100000Z\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"DTSTART:20260103T100000Z\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

// recurringWithOverrideICS is the legitimate multi-component body: a master
// event plus one occurrence override, both with the same UID.
const recurringWithOverrideICS = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"PRODID:-//davcloud//test//EN\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:serie-1\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"DTSTART:20260102T100000Z\r\n" +
	"DTEND:20260102T110000Z\r\n" +
	"RRULE:FREQ=DAILY;COUNT=3\r\n" +
	"SUMMARY:serie\r\n" +
	"END:VEVENT\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:serie-1\r\n" +
	"RECURRENCE-ID:20260104T100000Z\r\n" +
	"DTSTAMP:20260101T000000Z\r\n" +
	"DTSTART:20260104T120000Z\r\n" +
	"DTEND:20260104T130000Z\r\n" +
	"SUMMARY:serie movida\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

// TestPutRejectsMultipleUIDs: a calendar object resource holds one component
// plus, for a recurring event, overrides sharing its UID (RFC 4791). Two
// unrelated events under a single href share one ETag, so a client cannot
// move, edit or delete them individually, and sync breaks. Radicale refuses
// these bodies too.
func TestPutRejectsMultipleUIDs(t *testing.T) {
	for _, tc := range []struct {
		name string
		url  string
		body string
		want string
	}{
		{"two different UIDs", "/caldav/alice/def-calendar/e2.ics", twoUIDsICS, "valid-calendar-data"},
		{"a component without UID", "/caldav/alice/def-calendar/e1.ics", noUIDICS, "valid-calendar-data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newTestServer(t)
			url := srv.URL + tc.url
			resp, body := do(t, "PUT", url, tc.body, map[string]string{
				"Content-Type": "text/calendar",
			})
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("PUT = %d, want 400: %s", resp.StatusCode, body)
			}
			if !strings.Contains(body, tc.want) {
				t.Errorf("refusal does not name the %s precondition: %s", tc.want, body)
			}
			resp, _ = do(t, "GET", url, "", nil)
			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET after the rejected PUT = %d, want 404 (nothing may be written)", resp.StatusCode)
			}
		})
	}
}

// TestPutAcceptsRecurringEventWithOverride keeps the legitimate case working:
// overrides that share the master UID are part of the same resource.
func TestPutAcceptsRecurringEventWithOverride(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/caldav/alice/def-calendar/serie-1.ics"
	resp, body := do(t, "PUT", url, recurringWithOverrideICS, map[string]string{
		"Content-Type": "text/calendar",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT of a master event plus a same-UID override = %d, want 201: %s", resp.StatusCode, body)
	}
	resp, body = do(t, "GET", url, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(body, "RECURRENCE-ID:20260104T100000Z") {
		t.Errorf("GET lost the override: %s", body)
	}
}

// TestPutRejectsMultipleVCards applies the same rule to an address book: one
// vCard per resource. The body below holds two cards and its first card
// matches the resource name, which is the shape that used to be stored.
func TestPutRejectsMultipleVCards(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/carddav/alice/def-addressbook/c1.vcf"
	twoCards := testVCF + strings.Replace(testVCF, "UID:c1", "UID:c2", 1)

	resp, body := do(t, "PUT", url, twoCards, map[string]string{
		"Content-Type": "text/vcard",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT of two vCards = %d, want 400: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "valid-address-data") {
		t.Errorf("refusal does not name the valid-address-data precondition: %s", body)
	}
	resp, _ = do(t, "GET", url, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET after the rejected PUT = %d, want 404 (nothing may be written)", resp.StatusCode)
	}

	resp, body = do(t, "PUT", url, testVCF, map[string]string{
		"Content-Type": "text/vcard",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("PUT of a single vCard = %d, want 201: %s", resp.StatusCode, body)
	}
}

// TestPutAcceptsLaxContentType documents that PUT validates the content, not
// the Content-Type header (issue #5): a parseable stream is accepted even
// with a lax media type, an unparseable one is rejected.
func TestPutAcceptsLaxContentType(t *testing.T) {
	srv, _ := newTestServer(t)

	resp, body := do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/e1.ics", testICS, map[string]string{
		"Content-Type": "text/plain",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("PUT text/plain with a valid stream = %d, want 201: %s", resp.StatusCode, body)
	}

	resp, body = do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/basura.ics", "esto no es ical", map[string]string{
		"Content-Type": "text/calendar",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT with an unparseable stream = %d, want 400: %s", resp.StatusCode, body)
	}
}

// TestGetConditionalRequests covers the 304 handling of GET: If-None-Match
// with the current ETag and If-Modified-Since both answer 304.
func TestGetConditionalRequests(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/caldav/alice/def-calendar/e1.ics"

	if resp, body := do(t, "PUT", url, testICS, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}
	resp, _ := do(t, "GET", url, "", nil)
	etag := resp.Header.Get("ETag")

	resp, _ = do(t, "GET", url, "", map[string]string{"If-None-Match": etag})
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("GET with If-None-Match = %d, want 304", resp.StatusCode)
	}

	resp, _ = do(t, "GET", url, "", map[string]string{"If-Modified-Since": "Wed, 01 Jan 2042 00:00:00 GMT"})
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("GET with a future If-Modified-Since = %d, want 304", resp.StatusCode)
	}
}

// TestReportTimeRangeExpandsRecurrences is the characterization test the PLAN
// requires for phase 2: a weekly recurring event whose master started long
// before the query range must still appear, because go-webdav expands the
// RRULE when evaluating the time-range.
func TestReportTimeRangeExpandsRecurrences(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	weekly := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//davcloud//test//EN\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:semanal\r\n" +
		"DTSTAMP:20250101T000000Z\r\n" +
		"DTSTART:20250106T090000Z\r\n" +
		"DTEND:20250106T100000Z\r\n" +
		"RRULE:FREQ=WEEKLY\r\n" +
		"SUMMARY:Reunion semanal\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	single := strings.Replace(testICS, "UID:e1", "UID:puntual", 1)

	for _, tc := range []struct{ name, data string }{
		{"semanal.ics", weekly},
		{"puntual.ics", single},
	} {
		if resp, body := do(t, "PUT", coll+tc.name, tc.data, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
			t.Fatalf("PUT %s = %d: %s", tc.name, resp.StatusCode, body)
		}
	}

	queryRange := func(start, end string) multistatusDoc {
		t.Helper()
		body := `<?xml version="1.0"?>
<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:">
  <D:prop><D:getetag/></D:prop>
  <C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">
    <C:time-range start="` + start + `" end="` + end + `"/>
  </C:comp-filter></C:comp-filter></C:filter>
</C:calendar-query>`
		resp, out := do(t, "REPORT", coll, body, map[string]string{"Content-Type": "application/xml", "Depth": "1"})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("REPORT time-range = %d, want 207: %s", resp.StatusCode, out)
		}
		return parseMultiStatus(t, out)
	}

	// A range in October 2026: the master is from January 2025, but the
	// weekly series has occurrences inside the range.
	ms := queryRange("20261001T000000Z", "20261031T235959Z")
	hrefs := strings.Join(hrefsOf(ms), " ")
	if !strings.Contains(hrefs, "semanal.ics") {
		t.Errorf("the weekly recurring event is missing from a range its series crosses: %v", hrefs)
	}
	if strings.Contains(hrefs, "puntual.ics") {
		t.Errorf("the one-off event of January 2026 leaked into October 2026: %v", hrefs)
	}
}

// TestReportTimeRangeUnboundedEndAndOverlap covers issue #63: a recurring
// event must match a time-range whose window starts inside the event's body
// (overlap), and must survive a time-range with a start but no end (the zero
// end used to drop every recurring master).
func TestReportTimeRangeUnboundedEndAndOverlap(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	weekly := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//davcloud//test//EN\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:overlap\r\n" +
		"DTSTAMP:20261026T120000Z\r\n" +
		"DTSTART;TZID=Europe/Vienna:20261026T161500\r\n" +
		"DTEND;TZID=Europe/Vienna:20261026T171500\r\n" +
		"RRULE:FREQ=WEEKLY;UNTIL=20270428T215959Z;BYDAY=MO\r\n" +
		"SUMMARY:Serie con solape\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	if resp, body := do(t, "PUT", coll+"overlap.ics", weekly, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	query := func(start, end string) []string {
		t.Helper()
		tr := `<C:time-range start="` + start + `"`
		if end != "" {
			tr += ` end="` + end + `"`
		}
		tr += "/>"
		body := `<?xml version="1.0"?>
<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:">
  <D:prop><D:getetag/></D:prop>
  <C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">
    ` + tr + `
  </C:comp-filter></C:comp-filter></C:filter>
</C:calendar-query>`
		resp, out := do(t, "REPORT", coll, body, map[string]string{"Content-Type": "application/xml", "Depth": "1"})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("REPORT = %d, want 207: %s", resp.StatusCode, out)
		}
		return hrefsOf(parseMultiStatus(t, out))
	}

	// A start with no end must keep the recurring master (it was dropped).
	if hrefs := strings.Join(query("20200101T000000Z", ""), " "); !strings.Contains(hrefs, "overlap.ics") {
		t.Errorf("start-only query dropped the recurring event: %v", hrefs)
	}
	// A window that starts inside the body (15:15-16:15 UTC) must match.
	if hrefs := strings.Join(query("20261214T160000Z", "20261214T170000Z"), " "); !strings.Contains(hrefs, "overlap.ics") {
		t.Errorf("overlap window missed the recurring event: %v", hrefs)
	}
	// A window after the body must not match.
	if hrefs := strings.Join(query("20261214T170000Z", "20261214T180000Z"), " "); strings.Contains(hrefs, "overlap.ics") {
		t.Errorf("the recurring event leaked into a window after its body: %v", hrefs)
	}
}

// TestReportTimeRangeToleratesBrokenRRULE documents the failure mode the
// library has on its own: an event whose RRULE cannot be expanded must not
// kill the whole query with a 500; the event is evaluated as non recurring.
func TestReportTimeRangeToleratesBrokenRRULE(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	broken := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//davcloud//test//EN\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:roto\r\n" +
		"DTSTAMP:20250101T000000Z\r\n" +
		"DTSTART:20261020T090000Z\r\n" +
		"DTEND:20261020T100000Z\r\n" +
		"RRULE:FREQ=NOEXISTE\r\n" +
		"SUMMARY:Serie rota\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	if resp, body := do(t, "PUT", coll+"roto.ics", broken, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	body := `<?xml version="1.0"?>
<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:">
  <D:prop><D:getetag/></D:prop>
  <C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">
    <C:time-range start="20261001T000000Z" end="20261031T235959Z"/>
  </C:comp-filter></C:comp-filter></C:filter>
</C:calendar-query>`
	resp, out := do(t, "REPORT", coll, body, map[string]string{"Content-Type": "application/xml", "Depth": "1"})
	if resp.StatusCode == http.StatusInternalServerError {
		t.Fatalf("a broken RRULE killed the whole query with a 500: %s", out)
	}
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("REPORT with a broken RRULE = %d, want 207: %s", resp.StatusCode, out)
	}
	// Evaluated as non recurring, its DTSTART is inside the range.
	if hrefs := strings.Join(hrefsOf(parseMultiStatus(t, out)), " "); !strings.Contains(hrefs, "roto.ics") {
		t.Errorf("the event with the broken RRULE did not fall back to its DTSTART: %v", hrefs)
	}
}

// TestReportTimeRangeHonoursTZID characterizes timezone handling: an event
// at 18:00 Europe/Madrid (17:00 UTC in winter time) must be found by a UTC
// range covering that instant, and not by one covering 18:00 UTC. Clients
// often send TZID without a VTIMEZONE.
func TestReportTimeRangeHonoursTZID(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	tzEvent := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//davcloud//test//EN\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:tz1\r\n" +
		"DTSTAMP:20261016T120000Z\r\n" +
		"DTSTART;TZID=Europe/Madrid:20261026T180000\r\n" +
		"DTEND;TZID=Europe/Madrid:20261026T190000\r\n" +
		"SUMMARY:Cena en Madrid\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	if resp, body := do(t, "PUT", coll+"tz1.ics", tzEvent, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	queryRange := func(start, end string) []string {
		t.Helper()
		body := `<?xml version="1.0"?>
<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:">
  <D:prop><D:getetag/></D:prop>
  <C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">
    <C:time-range start="` + start + `" end="` + end + `"/>
  </C:comp-filter></C:comp-filter></C:filter>
</C:calendar-query>`
		resp, out := do(t, "REPORT", coll, body, map[string]string{"Content-Type": "application/xml", "Depth": "1"})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("REPORT = %d: %s", resp.StatusCode, out)
		}
		return hrefsOf(parseMultiStatus(t, out))
	}

	// 26-Oct-2026 18:00 Europe/Madrid is 17:00 UTC (winter time).
	if hrefs := strings.Join(queryRange("20261026T164500Z", "20261026T180000Z"), " "); !strings.Contains(hrefs, "tz1.ics") {
		t.Errorf("the 18:00 Europe/Madrid event was not found by the 16:45-18:00 UTC range: %v", hrefs)
	}
	if hrefs := strings.Join(queryRange("20261026T180500Z", "20261026T190000Z"), " "); strings.Contains(hrefs, "tz1.ics") {
		t.Errorf("the event leaked into a UTC range after its end (18:05-19:00 UTC): %v", hrefs)
	}
}

// TestCarddavQueryWithoutFilterIsNotEmpty is the regression test for a bug
// found in production: go-webdav's carddav.Match answers "no match" to an
// addressbook-query without <C:filter> (the "give me everything" form
// opencloud-contacts sends), so the address book looked empty even though
// writes worked. Our backend now treats the filterless query as match-all.
func TestCarddavQueryWithoutFilterIsNotEmpty(t *testing.T) {
	srv, _ := newTestServer(t)
	book := srv.URL + "/carddav/alice/def-addressbook/"

	contact := func(uid, fn string) string {
		return "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:" + fn + "\r\nTEL;TYPE=CELL:600\r\nEND:VCARD\r\n"
	}
	for _, c := range []struct{ uid, fn string }{{"c1", "Uno"}, {"c2", "Dos"}} {
		if resp, body := do(t, "PUT", book+c.uid+".vcf", contact(c.uid, c.fn), map[string]string{
			"Content-Type": "text/vcard",
		}); resp.StatusCode != http.StatusCreated {
			t.Fatalf("PUT %s = %d: %s", c.uid, resp.StatusCode, body)
		}
	}

	// The exact report opencloud-contacts sends: no <C:filter> at all.
	query := `<?xml version="1.0" encoding="utf-8" ?>
<C:addressbook-query xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">
  <D:prop>
    <D:getetag/>
    <C:address-data/>
  </D:prop>
</C:addressbook-query>`
	resp, body := do(t, "REPORT", book, query, map[string]string{
		"Depth":        "1",
		"Content-Type": "application/xml",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("REPORT addressbook-query = %d, want 207: %s", resp.StatusCode, body)
	}
	ms := parseMultiStatus(t, body)
	if len(ms.Responses) != 2 {
		t.Fatalf("addressbook-query without filter returned %d responses, want 2: %s", len(ms.Responses), body)
	}
	if !strings.Contains(body, "FN:Uno") || !strings.Contains(body, "FN:Dos") {
		t.Errorf("address-data missing the vCards: %s", body)
	}

	// A query WITH a filter keeps going through the library's matching.
	filtered := strings.Replace(query, "</D:prop>",
		"</D:prop><C:filter><C:prop-filter name=\"FN\"><C:text-match>Uno</C:text-match></C:prop-filter></C:filter>", 1)
	resp, body = do(t, "REPORT", book, filtered, map[string]string{
		"Depth":        "1",
		"Content-Type": "application/xml",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("filtered REPORT = %d, want 207: %s", resp.StatusCode, body)
	}
	hrefs := strings.Join(hrefsOf(parseMultiStatus(t, body)), " ")
	if !strings.Contains(hrefs, "c1.vcf") || strings.Contains(hrefs, "c2.vcf") {
		t.Errorf("filtered query hrefs = %q, want only c1.vcf", hrefs)
	}
}

// TestSyncCollection covers RFC 6578 with the semantics the multifilesystem
// store can honestly provide: a stale or empty token gets the full listing,
// a current token gets an empty response.
func TestSyncCollection(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	if resp, body := do(t, "PUT", coll+"e1.ics", testICS, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	sync := func(token string) multistatusDoc {
		t.Helper()
		body := `<?xml version="1.0"?><D:sync-collection xmlns:D="DAV:"><D:sync-token>` + token + `</D:sync-token><D:prop><D:getetag/></D:prop></D:sync-collection>`
		resp, out := do(t, "REPORT", coll, body, map[string]string{"Content-Type": "application/xml"})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("REPORT sync-collection = %d, want 207: %s", resp.StatusCode, out)
		}
		return parseMultiStatus(t, out)
	}

	// Empty token: full sync with every item and a token to remember.
	first := sync("")
	if len(first.Responses) != 1 || first.Responses[0].Href != "/caldav/alice/def-calendar/e1.ics" {
		t.Fatalf("full sync hrefs = %v, want the one item", hrefsOf(first))
	}
	token := first.SyncToken
	if !strings.HasPrefix(token, "http://davcloud/ns/sync/") {
		t.Fatalf("sync token = %q, want a davcloud token", token)
	}

	// Current token: nothing changed, so an empty response is enough.
	again := sync(token)
	if len(again.Responses) != 0 {
		t.Errorf("sync with the current token returned %d responses, want 0", len(again.Responses))
	}
	if again.SyncToken != token {
		t.Errorf("sync token changed without content changes: %q != %q", again.SyncToken, token)
	}

	if resp, body := do(t, "PUT", coll+"e2.ics", strings.Replace(testICS, "UID:e1", "UID:e2", 1), map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}
	// After a change, the old token gets only what changed since it.
	third := sync(token)
	if len(third.Responses) != 1 || third.Responses[0].Href != "/caldav/alice/def-calendar/e2.ics" {
		t.Errorf("sync with an old token returned %v, want only the new item", hrefsOf(third))
	}
	if third.SyncToken == token {
		t.Error("sync token did not change after a content change")
	}
}

// TestSyncCollectionIsAdvertised checks that PROPFIND announces the report
// and the token, so clients actually use this code path.
func TestSyncCollectionIsAdvertised(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	req := `<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:sync-token/><D:supported-report-set/></D:prop></D:propfind>`
	resp, body := do(t, "PROPFIND", coll, req, map[string]string{"Depth": "0"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND = %d: %s", resp.StatusCode, body)
	}
	props := propsOf(parseMultiStatus(t, body), "/caldav/alice/def-calendar/")
	if !strings.HasPrefix(textOf(props["DAV: sync-token"]), "http://davcloud/ns/sync/") {
		t.Errorf("collection has no sync-token: %q", textOf(props["DAV: sync-token"]))
	}
	if !strings.Contains(props["DAV: supported-report-set"].Inner, "sync-collection") {
		t.Errorf("supported-report-set does not include sync-collection: %q", props["DAV: supported-report-set"].Inner)
	}
}

// TestReportCalendarQueryAndMultiget measures what the delegated REPORT
// handler does on the flat layout: it must answer 207 with hrefs that keep the
// mount prefix, which is what the OpenCloud extensions resolve against.
func TestReportCalendarQueryAndMultiget(t *testing.T) {
	srv, _ := newTestServer(t)

	if resp, body := do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/e1.ics", testICS, map[string]string{
		"Content-Type": "text/calendar",
	}); resp.StatusCode >= 300 {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	query := `<?xml version="1.0" encoding="utf-8"?>
<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>
  <c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT"/></c:comp-filter></c:filter>
</c:calendar-query>`
	resp, body := do(t, "REPORT", srv.URL+"/caldav/alice/def-calendar/", query, map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
		"Depth":        "1",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("REPORT calendar-query = %d, want 207: %s", resp.StatusCode, body)
	}
	ms := parseMultiStatus(t, body)
	hrefs := hrefsOf(ms)
	if len(hrefs) != 1 || hrefs[0] != "/caldav/alice/def-calendar/e1.ics" {
		t.Fatalf("calendar-query hrefs = %v, want [/caldav/alice/def-calendar/e1.ics]", hrefs)
	}
	if !strings.Contains(body, "UID:e1") {
		t.Error("calendar-query did not return the calendar data")
	}

	multiget := `<?xml version="1.0" encoding="utf-8"?>
<c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:prop><d:getetag/><c:calendar-data/></d:prop>
  <d:href>/caldav/alice/def-calendar/e1.ics</d:href>
</c:calendar-multiget>`
	resp, body = do(t, "REPORT", srv.URL+"/caldav/alice/def-calendar/", multiget, map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("REPORT calendar-multiget = %d, want 207: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "UID:e1") {
		t.Errorf("calendar-multiget did not return the object: %s", body)
	}
}

// TestProppatchStoresClientProperties covers the issue #3 behaviour: renaming
// a collection and setting a client property (calendar-color) via PROPPATCH
// must be persisted in .Radicale.props with the canonical Radicale keys and
// served back by PROPFIND.
func TestProppatchStoresClientProperties(t *testing.T) {
	srv, dataDir := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	patch := `<?xml version="1.0" encoding="utf-8"?>
<D:propertyupdate xmlns:D="DAV:" xmlns:IC="http://apple.com/ns/ical/">
  <D:set><D:prop>
    <D:displayname>Calendario renombrado</D:displayname>
    <IC:calendar-color>#3498db</IC:calendar-color>
  </D:prop></D:set>
</D:propertyupdate>`
	resp, body := do(t, "PROPPATCH", coll, patch, map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH = %d, want 207: %s", resp.StatusCode, body)
	}
	ms := parseMultiStatus(t, body)
	if got := propsOf(ms, "/caldav/alice/def-calendar/"); len(got) != 2 {
		t.Errorf("PROPPATCH answered 200 for %d properties, want 2: %v", len(got), keysOf(got))
	}

	// Persisted with the canonical Radicale keys, no invented prefix.
	b, err := os.ReadFile(filepath.Join(dataDir, "collection-root", "alice", "def-calendar", ".Radicale.props"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"D:displayname": "Calendario renombrado"`) {
		t.Errorf("props file missing the renamed displayname: %s", b)
	}
	if !strings.Contains(string(b), `"ICAL:calendar-color": "#3498db"`) {
		t.Errorf("props file missing the canonical ICAL key: %s", b)
	}

	// And served back by PROPFIND, in the right namespaces.
	req := `<?xml version="1.0"?>
<D:propfind xmlns:D="DAV:" xmlns:IC="http://apple.com/ns/ical/">
  <D:prop><D:displayname/><IC:calendar-color/></D:prop>
</D:propfind>`
	resp, body = do(t, "PROPFIND", coll, req, map[string]string{"Depth": "0"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND = %d: %s", resp.StatusCode, body)
	}
	props := propsOf(parseMultiStatus(t, body), "/caldav/alice/def-calendar/")
	if got := textOf(props["DAV: displayname"]); got != "Calendario renombrado" {
		t.Errorf("PROPFIND displayname = %q", got)
	}
	if got := textOf(props["http://apple.com/ns/ical/ calendar-color"]); got != "#3498db" {
		t.Errorf("PROPFIND calendar-color = %q", got)
	}
}

// TestProppatchProtectedPropertyIsAtomic checks RFC 4918 atomicity: a patch
// touching a protected property must fail with 403 for that property, 424
// for the rest, and apply nothing.
func TestProppatchProtectedPropertyIsAtomic(t *testing.T) {
	srv, dataDir := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	patch := `<?xml version="1.0" encoding="utf-8"?>
<D:propertyupdate xmlns:D="DAV:">
  <D:set><D:prop>
    <D:getetag>"hacked"</D:getetag>
    <D:displayname>No se aplica</D:displayname>
  </D:prop></D:set>
</D:propertyupdate>`
	resp, body := do(t, "PROPPATCH", coll, patch, map[string]string{
		"Content-Type": "application/xml; charset=utf-8",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH = %d, want 207: %s", resp.StatusCode, body)
	}
	ms := parseMultiStatus(t, body)
	resp0 := ms.Responses[0]
	var status []string
	for _, ps := range resp0.Propstats {
		status = append(status, ps.Status)
	}
	joined := strings.Join(status, ",")
	if !strings.Contains(joined, "403") || !strings.Contains(joined, "424") {
		t.Errorf("propstat statuses = %q, want 403 (protected) and 424 (dependency)", joined)
	}

	b, err := os.ReadFile(filepath.Join(dataDir, "collection-root", "alice", "def-calendar", ".Radicale.props"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"D:displayname": "Personal Calendar"`) {
		t.Errorf("atomicity broken: the displayname changed despite the failed patch: %s", b)
	}
}

// TestProppatchRemove deletes a client property.
func TestProppatchRemove(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"

	setPatch := `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:" xmlns:IC="http://apple.com/ns/ical/">
  <D:set><D:prop><IC:calendar-color>#000000</IC:calendar-color></D:prop></D:set></D:propertyupdate>`
	if resp, body := do(t, "PROPPATCH", coll, setPatch, map[string]string{"Content-Type": "application/xml"}); resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("set = %d: %s", resp.StatusCode, body)
	}
	removePatch := `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:" xmlns:IC="http://apple.com/ns/ical/">
  <D:remove><D:prop><IC:calendar-color/></D:prop></D:remove></D:propertyupdate>`
	if resp, body := do(t, "PROPPATCH", coll, removePatch, map[string]string{"Content-Type": "application/xml"}); resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("remove = %d: %s", resp.StatusCode, body)
	}

	req := `<?xml version="1.0"?><D:propfind xmlns:D="DAV:" xmlns:IC="http://apple.com/ns/ical/">
  <D:prop><IC:calendar-color/></D:prop></D:propfind>`
	resp, body := do(t, "PROPFIND", coll, req, map[string]string{"Depth": "0"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND = %d: %s", resp.StatusCode, body)
	}
	if missing := strings.Join(notFoundOf(parseMultiStatus(t, body), "/caldav/alice/def-calendar/"), ","); !strings.Contains(missing, "calendar-color") {
		t.Errorf("removed property did not come back as 404: %q", missing)
	}
}

// TestProppatchErrors covers the error cases: missing collection and
// unsupported targets.
func TestProppatchErrors(t *testing.T) {
	srv, _ := newTestServer(t)
	patch := `<?xml version="1.0"?><D:propertyupdate xmlns:D="DAV:">
  <D:set><D:prop><D:displayname>x</D:displayname></D:prop></D:set></D:propertyupdate>`

	resp, _ := do(t, "PROPPATCH", srv.URL+"/caldav/alice/no-existe/", patch, map[string]string{"Content-Type": "application/xml"})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("PROPPATCH on missing collection = %d, want 404", resp.StatusCode)
	}
	resp, _ = do(t, "PROPPATCH", srv.URL+"/caldav/alice/", patch, map[string]string{"Content-Type": "application/xml"})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("PROPPATCH on the home set = %d, want 403", resp.StatusCode)
	}
}

// TestProxyForwardsWithoutPrefix is a parity test against the real OpenCloud
// proxy contract (read from the deployment's proxy.yaml): /caldav/ is
// forwarded with the prefix STRIPPED from the path and X-Script-Name set, so
// davcloud runs in dav-root mode and must still emit prefixed hrefs
// (/caldav/<user>/... and /carddav/<user>/...).
func TestProxyForwardsWithoutPrefix(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(newHandler(store.New(dir), filepath.Join(dir, "missing-ui"), "alice", true, defaultLimits()))
	t.Cleanup(srv.Close)

	// CalDAV: X-Script-Name /caldav, request path without the prefix.
	resp, body := do(t, "PROPFIND", srv.URL+"/", propfindBody, map[string]string{
		"Depth":         "1",
		"X-Script-Name": "/caldav",
		"X-Remote-User": "alice",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND at / with X-Script-Name = %d, want 207: %s", resp.StatusCode, body)
	}
	if hrefs := strings.Join(hrefsOf(parseMultiStatus(t, body)), " "); !strings.Contains(hrefs, "/caldav/alice/def-calendar/") {
		t.Errorf("hrefs = %q, want the prefixed /caldav/alice/def-calendar/", hrefs)
	}

	// CardDAV: X-Script-Name /carddav selects the other endpoint.
	resp, body = do(t, "PROPFIND", srv.URL+"/", propfindBody, map[string]string{
		"Depth":         "1",
		"X-Script-Name": "/carddav",
		"X-Remote-User": "alice",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("CardDAV PROPFIND at / = %d, want 207: %s", resp.StatusCode, body)
	}
	if hrefs := strings.Join(hrefsOf(parseMultiStatus(t, body)), " "); !strings.Contains(hrefs, "/carddav/alice/def-addressbook/") {
		t.Errorf("hrefs = %q, want the prefixed /carddav/alice/def-addressbook/", hrefs)
	}
}

// TestETagIsCanonicalAndUsableForPreconditions is a regression guard for a
// subtle interoperability bug: the store used to return a pre-quoted ETag and
// go-webdav quotes again, so the server emitted ETag: "\"hex\"" and If-Match
// only worked with that same double-quoted value. A client using the canonical
// quoted-string (what Radicale sends) would have failed.
func TestETagIsCanonicalAndUsableForPreconditions(t *testing.T) {
	srv, _ := newTestServer(t)
	url := srv.URL + "/caldav/alice/def-calendar/e1.ics"

	if resp, body := do(t, "PUT", url, testICS, map[string]string{
		"Content-Type": "text/calendar",
	}); resp.StatusCode >= 300 {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	resp, _ := do(t, "GET", url, "", nil)
	etag := resp.Header.Get("ETag")
	if len(etag) != 66 || !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) || strings.Contains(etag, `\"`) {
		t.Fatalf("ETag header = %s, want a canonical quoted 64 hex digit ETag", etag)
	}

	// The PROPFIND getetag must be the very same string.
	req := `<?xml version="1.0"?><D:propfind xmlns:D="DAV:"><D:prop><D:getetag/></D:prop></D:propfind>`
	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/alice/def-calendar/", req, map[string]string{
		"Depth":        "1",
		"Content-Type": "application/xml",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND = %d: %s", resp.StatusCode, body)
	}
	got := textOf(propsOf(parseMultiStatus(t, body), "/caldav/alice/def-calendar/e1.ics")["DAV: getetag"])
	if got != etag {
		t.Errorf("PROPFIND getetag = %s, GET ETag = %s: they must match", got, etag)
	}

	// A conditional update with that ETag must succeed...
	resp, body = do(t, "PUT", url, strings.Replace(testICS, "SUMMARY:prueba", "SUMMARY:revisado", 1), map[string]string{
		"Content-Type": "text/calendar",
		"If-Match":     etag,
	})
	if resp.StatusCode >= 300 {
		t.Errorf("PUT with the canonical ETag = %d, want success: %s", resp.StatusCode, body)
	}
	// ...and with a stale one must fail.
	resp, body = do(t, "PUT", url, testICS, map[string]string{
		"Content-Type": "text/calendar",
		"If-Match":     etag,
	})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("PUT with a stale ETag = %d, want 412: %s", resp.StatusCode, body)
	}
}

// TestDeleteIsAvailableOnBothEndpoints is a regression guard: the library's
// CardDAV DELETE rejects the flat layout with 403, so DELETE is handled by
// davcloud itself on both endpoints.
func TestDeleteIsAvailableOnBothEndpoints(t *testing.T) {
	srv, _ := newTestServer(t)

	for _, tc := range []struct{ url, body, ctype string }{
		{"/caldav/alice/def-calendar/e1.ics", testICS, "text/calendar"},
		{"/carddav/alice/def-addressbook/c1.vcf", testVCF, "text/vcard"},
	} {
		if resp, body := do(t, "PUT", srv.URL+tc.url, tc.body, map[string]string{
			"Content-Type": tc.ctype,
		}); resp.StatusCode >= 300 {
			t.Fatalf("PUT %s = %d: %s", tc.url, resp.StatusCode, body)
		}
		resp, body := do(t, "DELETE", srv.URL+tc.url, "", nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Errorf("DELETE %s = %d, want 204: %s", tc.url, resp.StatusCode, body)
		}
		resp, _ = do(t, "GET", srv.URL+tc.url, "", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET after DELETE %s = %d, want 404", tc.url, resp.StatusCode)
		}
	}
}

// TestPropfindRejectsCrossUserAccess makes sure the flat layout does not open
// a hole: another user's segment is forbidden, never served.
func TestPropfindRejectsCrossUserAccess(t *testing.T) {
	srv, _ := newTestServer(t)

	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/bob/", propfindBody, map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("PROPFIND on another user = %d, want 403: %s", resp.StatusCode, body)
	}
}

// TestPropfindInfinityDepth covers the recursive listing: the tree is shallow,
// so Depth: infinity is answered in full instead of being refused.
func TestPropfindInfinityDepth(t *testing.T) {
	srv, _ := newTestServer(t)

	if resp, body := do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/e1.ics", testICS, map[string]string{
		"Content-Type": "text/calendar",
	}); resp.StatusCode >= 300 {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, body)
	}

	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/", propfindBody, map[string]string{"Depth": "infinity"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND infinity = %d, want 207: %s", resp.StatusCode, body)
	}
	hrefs := strings.Join(hrefsOf(parseMultiStatus(t, body)), " ")
	for _, want := range []string{"/caldav/alice/", "/caldav/alice/def-calendar/", "/caldav/alice/def-calendar/e1.ics"} {
		if !strings.Contains(hrefs, want) {
			t.Errorf("infinity listing is missing %s: %v", want, hrefs)
		}
	}
}

// TestSpaFallbackStillWorks guards the non-DAV routes after the DAV wiring
// change.
func TestSpaFallbackStillWorks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>spa</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newHandler(store.New(t.TempDir()), dir, "alice", false, defaultLimits()))
	t.Cleanup(srv.Close)

	resp, body := do(t, "GET", srv.URL+"/some/client/route", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET spa route = %d, want 200: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "spa") {
		t.Errorf("spa fallback body = %q", body)
	}
}

// TestServerManagedNamesAreUnreachable covers issue #38: no DAV request may
// touch the ".Radicale.props" metadata file of a collection, because losing it
// makes the whole collection disappear from the tree (404) with no way back.
func TestServerManagedNamesAreUnreachable(t *testing.T) {
	srv, dir := newTestServer(t)

	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/alice/", propfindBody, map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND home = %d, want 207: %s", resp.StatusCode, body)
	}
	props := filepath.Join(dir, "collection-root", "alice", "def-calendar", store.PropsFile)
	before, err := os.ReadFile(props)
	if err != nil {
		t.Fatalf("metadata file missing before the requests: %v", err)
	}

	// A valid stream whose UID matches the reserved name must still be refused.
	evil := strings.Replace(testICS, "UID:e1", "UID:"+store.PropsFile, 1)
	resp, body = do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/"+store.PropsFile, evil, map[string]string{"Content-Type": "text/calendar"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT on the metadata file = %d, want 400: %s", resp.StatusCode, body)
	}

	resp, body = do(t, "DELETE", srv.URL+"/caldav/alice/def-calendar/"+store.PropsFile, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("DELETE on the metadata file = %d, want 404: %s", resp.StatusCode, body)
	}

	resp, body = do(t, "GET", srv.URL+"/caldav/alice/def-calendar/"+store.PropsFile, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET on the metadata file = %d, want 404: %s", resp.StatusCode, body)
	}

	// Hidden names are reserved for every object, not only for the metadata file.
	resp, body = do(t, "PUT", srv.URL+"/caldav/alice/def-calendar/.hidden.ics", testICS, map[string]string{"Content-Type": "text/calendar"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT on a hidden name = %d, want 400: %s", resp.StatusCode, body)
	}

	// A collection cannot take a reserved name either.
	resp, body = do(t, "MKCALENDAR", srv.URL+"/caldav/alice/.reserved/", "", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("MKCALENDAR with a reserved name = %d, want 400: %s", resp.StatusCode, body)
	}

	// The metadata file survived, the collection still serves and the listing
	// does not expose the reserved name.
	after, err := os.ReadFile(props)
	if err != nil {
		t.Fatalf("metadata file is gone after the requests: %v", err)
	}
	if string(before) != string(after) {
		t.Error("metadata file was modified")
	}
	resp, body = do(t, "PROPFIND", srv.URL+"/caldav/alice/def-calendar/", propfindBody, map[string]string{"Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Errorf("PROPFIND on the collection after the requests = %d, want 207: %s", resp.StatusCode, body)
	}
	if strings.Contains(body, store.PropsFile) {
		t.Error("the listing exposes the metadata file")
	}
}

// seedFilterFixtures writes two events used by the prop-filter tests: one with
// mixed-case text, two attendees and a location, and one with none of those.
func seedFilterFixtures(t *testing.T, coll string) {
	t.Helper()
	dentist := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//davcloud//test//EN\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:dentista\r\n" +
		"DTSTAMP:20260101T000000Z\r\n" +
		"DTSTART:20261210T090000Z\r\n" +
		"DTEND:20261210T100000Z\r\n" +
		"SUMMARY:Dentist appointment\r\n" +
		"LOCATION:Clinica Central\r\n" +
		"ATTENDEE:mailto:ana@example.org\r\n" +
		"ATTENDEE:mailto:bruno@example.org\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	offsite := "BEGIN:VCALENDAR\r\n" +
		"VERSION:2.0\r\n" +
		"PRODID:-//davcloud//test//EN\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:offsite\r\n" +
		"DTSTAMP:20260101T000000Z\r\n" +
		"DTSTART:20270315T090000Z\r\n" +
		"DTEND:20270315T170000Z\r\n" +
		"SUMMARY:Team offsite\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	for _, tc := range []struct{ name, data string }{
		{"dentista.ics", dentist},
		{"offsite.ics", offsite},
	} {
		if resp, body := do(t, "PUT", coll+tc.name, tc.data, map[string]string{"Content-Type": "text/calendar"}); resp.StatusCode != http.StatusCreated {
			t.Fatalf("PUT %s = %d: %s", tc.name, resp.StatusCode, body)
		}
	}
}

// queryEventFilter runs a calendar-query whose VEVENT comp-filter contains the
// given XML, and returns the matching hrefs joined by a space.
func queryEventFilter(t *testing.T, coll, inner string) string {
	t.Helper()
	body := `<?xml version="1.0"?>
<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:">
  <D:prop><D:getetag/></D:prop>
  <C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="VEVENT">` +
		inner + `</C:comp-filter></C:comp-filter></C:filter>
</C:calendar-query>`
	resp, out := do(t, "REPORT", coll, body, map[string]string{"Content-Type": "application/xml", "Depth": "1"})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("REPORT = %d, want 207: %s", resp.StatusCode, out)
	}
	return strings.Join(hrefsOf(parseMultiStatus(t, out)), " ")
}

// TestReportTextMatchHonoursNegateCondition covers issue #67. RFC 4791 9.7.5
// says negate-condition="yes" matches when the text is NOT there, and
// matchTextMatch has always honoured the flag. The flag just never arrived:
// go-webdav dropped it while decoding, so the branch was dead and a negated
// search was answered as if it had not been negated, returning the opposite
// set. Fixed upstream in emersion/go-webdav 1a94c13, released in v0.8.2,
// which is what we now depend on.
func TestReportTextMatchHonoursNegateCondition(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	seedFilterFixtures(t, coll)

	negated := func(prop, text string) string {
		return `<C:prop-filter name="` + prop + `"><C:text-match negate-condition="yes">` +
			text + `</C:text-match></C:prop-filter>`
	}
	plain := func(prop, text string) string {
		return `<C:prop-filter name="` + prop + `"><C:text-match>` + text + `</C:text-match></C:prop-filter>`
	}

	// The two fixtures split on this word, so each query names exactly one of
	// them and a dropped flag shows up as the wrong one rather than as silence.
	if hrefs := queryEventFilter(t, coll, plain("SUMMARY", "offsite")); !strings.Contains(hrefs, "offsite.ics") ||
		strings.Contains(hrefs, "dentista.ics") {
		t.Fatalf(`SUMMARY contains "offsite" = %q, want only offsite.ics`, hrefs)
	}
	hrefs := queryEventFilter(t, coll, negated("SUMMARY", "offsite"))
	if strings.Contains(hrefs, "offsite.ics") {
		t.Errorf("negate-condition still matched the event it names: %q", hrefs)
	}
	if !strings.Contains(hrefs, "dentista.ics") {
		t.Errorf("negate-condition did not match the other event: %q", hrefs)
	}

	// Negation folds case the same way the plain form does: the flag changes
	// the answer, not the collation.
	if hrefs := queryEventFilter(t, coll, negated("SUMMARY", "OFFSITE")); strings.Contains(hrefs, "offsite.ics") {
		t.Errorf("negated match stopped folding case: %q", hrefs)
	}

	// A word in neither event negates to both, which is the case that would
	// pass even with the flag dropped, so it is here to pin the whole set
	// rather than to catch the bug.
	if hrefs := queryEventFilter(t, coll, negated("SUMMARY", "root canal")); !strings.Contains(hrefs, "offsite.ics") ||
		!strings.Contains(hrefs, "dentista.ics") {
		t.Errorf("negating a word in neither event did not match both: %q", hrefs)
	}
}

// TestReportTextMatchFoldsAsciiCase covers issue #65. RFC 4791 9.7.5 gives
// collation a default of i;ascii-casemap, so text-match folds ASCII case. It
// used to compare bytes, which made every search in a client case-sensitive:
// looking for "dentist" found nothing when the event said "Dentist".
func TestReportTextMatchFoldsAsciiCase(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	seedFilterFixtures(t, coll)

	textMatch := func(prop, text string) string {
		return `<C:prop-filter name="` + prop + `"><C:text-match>` + text + `</C:text-match></C:prop-filter>`
	}

	for _, tc := range []struct{ name, prop, text, want, unwanted string }{
		{"the stored capitalisation", "SUMMARY", "Dentist", "dentista.ics", "offsite.ics"},
		{"all lowercase", "SUMMARY", "dentist", "dentista.ics", "offsite.ics"},
		{"all uppercase", "SUMMARY", "DENTIST", "dentista.ics", "offsite.ics"},
		{"mixed case in the middle of a word", "SUMMARY", "oFFsiTe", "offsite.ics", "dentista.ics"},
		{"a location whose first letter is capitalised", "LOCATION", "clinica", "dentista.ics", "offsite.ics"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hrefs := queryEventFilter(t, coll, textMatch(tc.prop, tc.text))
			if !strings.Contains(hrefs, tc.want) {
				t.Errorf("%s %q did not match %s: %q", tc.prop, tc.text, tc.want, hrefs)
			}
			if strings.Contains(hrefs, tc.unwanted) {
				t.Errorf("%s %q matched %s as well: %q", tc.prop, tc.text, tc.unwanted, hrefs)
			}
		})
	}

	// Case folding must not turn the filter into a match-everything.
	if hrefs := queryEventFilter(t, coll, textMatch("SUMMARY", "root canal")); hrefs != "" {
		t.Errorf("a text nobody stores matched something: %q", hrefs)
	}

	// i;ascii-casemap folds ASCII only, so an accented letter is not a
	// different case of its unaccented form.
	if hrefs := queryEventFilter(t, coll, textMatch("LOCATION", "clínica")); strings.Contains(hrefs, "dentista.ics") {
		t.Errorf("the accented spelling matched the unaccented one, which is unicode-casemap, not the default collation: %q", hrefs)
	}
}

// TestReportIsNotDefinedMatchesOnlyWhatIsMissing covers issue #66. A filter
// asking for a property or component to be absent used to report a match for
// the objects that do define it, so it returned the exact complement of the
// right answer.
func TestReportIsNotDefinedMatchesOnlyWhatIsMissing(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	seedFilterFixtures(t, coll)

	// Only offsite.ics has no LOCATION.
	hrefs := queryEventFilter(t, coll, `<C:prop-filter name="LOCATION"><C:is-not-defined/></C:prop-filter>`)
	if strings.Contains(hrefs, "dentista.ics") {
		t.Errorf("an event with LOCATION:Clinica Central matched a filter asking for no LOCATION: %q", hrefs)
	}
	if !strings.Contains(hrefs, "offsite.ics") {
		t.Errorf("the event without a LOCATION is missing: %q", hrefs)
	}

	// Both events do define SUMMARY, so nothing may match.
	if hrefs := queryEventFilter(t, coll, `<C:prop-filter name="SUMMARY"><C:is-not-defined/></C:prop-filter>`); hrefs != "" {
		t.Errorf("every event has a SUMMARY, yet a filter for its absence matched: %q", hrefs)
	}

	// The same question one level up: these objects contain a VEVENT and no
	// VTODO. A bare comp-filter is used, since RFC 4791 9.7.1 forbids pairing
	// is-not-defined with anything else.
	bare := func(name, inner string) string {
		return `<?xml version="1.0"?>
<C:calendar-query xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:D="DAV:">
  <D:prop><D:getetag/></D:prop>
  <C:filter><C:comp-filter name="VCALENDAR"><C:comp-filter name="` + name + `">` +
			inner + `</C:comp-filter></C:comp-filter></C:filter>
</C:calendar-query>`
	}
	ask := func(name, inner string) string {
		t.Helper()
		resp, out := do(t, "REPORT", coll, bare(name, inner), map[string]string{"Content-Type": "application/xml", "Depth": "1"})
		if resp.StatusCode != http.StatusMultiStatus {
			t.Fatalf("REPORT = %d, want 207: %s", resp.StatusCode, out)
		}
		return strings.Join(hrefsOf(parseMultiStatus(t, out)), " ")
	}

	if hrefs := ask("VTODO", `<C:is-not-defined/>`); !strings.Contains(hrefs, "dentista.ics") || !strings.Contains(hrefs, "offsite.ics") {
		t.Errorf("neither object has a VTODO, so both should match its absence: %q", hrefs)
	}
	if hrefs := ask("VEVENT", `<C:is-not-defined/>`); hrefs != "" {
		t.Errorf("both objects contain a VEVENT, yet a filter for its absence matched: %q", hrefs)
	}
}

// TestReportPropFilterTestsEveryInstance covers issue #68. A property may
// appear several times and Props.Get returns the first, so filtering by
// ATTENDEE used to see the organiser's first guest and nobody else.
func TestReportPropFilterTestsEveryInstance(t *testing.T) {
	srv, _ := newTestServer(t)
	coll := srv.URL + "/caldav/alice/def-calendar/"
	seedFilterFixtures(t, coll)

	attendee := func(text string) string {
		return `<C:prop-filter name="ATTENDEE"><C:text-match>` + text + `</C:text-match></C:prop-filter>`
	}

	if hrefs := queryEventFilter(t, coll, attendee("ana@example.org")); !strings.Contains(hrefs, "dentista.ics") {
		t.Errorf("the first attendee is not found: %q", hrefs)
	}
	// The second ATTENDEE line is the one that used to be invisible.
	if hrefs := queryEventFilter(t, coll, attendee("bruno@example.org")); !strings.Contains(hrefs, "dentista.ics") {
		t.Errorf("the second attendee is not found, so only the first instance is being tested: %q", hrefs)
	}
	if hrefs := queryEventFilter(t, coll, attendee("carla@example.org")); hrefs != "" {
		t.Errorf("somebody who is not invited matched: %q", hrefs)
	}
}
