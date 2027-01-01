package main

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"davcloud/internal/auth"
	"davcloud/internal/push"
	"davcloud/internal/push/pushtest"
	"davcloud/internal/store"
)

type pushServer struct {
	url    string
	web    *pushtest.Service
	client *pushtest.Client
	hdr    map[string]string
}

// newPushServer serves like production does: behind the OpenCloud proxy, with
// the prefix in X-Script-Name.
func newPushServer(t *testing.T) *pushServer {
	t.Helper()
	dir := t.TempDir()
	web := pushtest.NewService(t)
	pushes, err := push.New(push.Config{
		DataDir: dir, PublicURL: "https://cloud.example.com", AllowHosts: []string{"127.0.0.1"},
		Roots: web.Roots(), Quiet: 30 * time.Millisecond, MaxWait: time.Second, Backoff: []time.Duration{},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newHandlerWithPush(store.New(dir), "", "", auth.DefaultUserHeader, true, defaultLimits(), pushes))
	t.Cleanup(srv.Close)
	return &pushServer{srv.URL, web, pushtest.NewClient(), map[string]string{"X-Remote-User": "alice", "X-Script-Name": "/caldav"}}
}

func (p *pushServer) do(t *testing.T, method, path, body string, extra ...string) (*http.Response, string) {
	t.Helper()
	hdr := map[string]string{}
	for k, v := range p.hdr {
		hdr[k] = v
	}
	for i := 0; i+1 < len(extra); i += 2 {
		hdr[extra[i]] = extra[i+1]
	}
	return do(t, method, p.url+path, body, hdr)
}

func (p *pushServer) document(resource, triggers string) string {
	return `<?xml version="1.0" encoding="utf-8"?><push-register xmlns="https://bitfire.at/webdav-push" xmlns:D="DAV:">
  <subscription><web-push-subscription>
    <push-resource>` + resource + `</push-resource>
    <content-encoding>aes128gcm</content-encoding>
    <subscription-public-key type="p256dh">` + p.client.PublicKey() + `</subscription-public-key>
    <auth-secret>` + p.client.Auth() + `</auth-secret>
  </web-push-subscription></subscription>
  <trigger>` + triggers + `</trigger>
  <expires>` + time.Now().Add(72*time.Hour).UTC().Format(http.TimeFormat) + `</expires>
</push-register>`
}

const bothTriggers = `<content-update><D:depth>1</D:depth></content-update><property-update><D:depth>0</D:depth></property-update>`

// subscribe registers and returns the registration URL.
func (p *pushServer) subscribe(t *testing.T, path, name string) string {
	t.Helper()
	resp, body := p.do(t, "POST", path, p.document(p.web.URL+"/"+name, bothTriggers), "Content-Type", "application/xml; charset=utf-8")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("register: %d %s", resp.StatusCode, body)
	}
	return resp.Header.Get("Location")
}

func (p *pushServer) next(t *testing.T) (who, text string) {
	t.Helper()
	m := p.web.Next(t)
	text, err := p.client.Decrypt(m.Body)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimPrefix(m.Path, "/"), text
}

const quietFor = 150 * time.Millisecond

func pushEvent(uid, title string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20270101T000000Z\r\nDTSTART:20270102T100000Z\r\nSUMMARY:" + title + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

func TestPushProperties(t *testing.T) {
	p := newPushServer(t)
	resp, _ := p.do(t, "OPTIONS", "/alice/", "")
	if !strings.Contains(resp.Header.Get("DAV"), "webdav-push") || !strings.Contains(resp.Header.Get("Allow"), "POST") {
		t.Errorf("OPTIONS: %v", resp.Header)
	}
	p.do(t, "MKCALENDAR", "/alice/work/", "")
	p.do(t, "PUT", "/alice/work/a.ics", pushEvent("a", "x"))

	ask := `<propfind xmlns="DAV:" xmlns:P="https://bitfire.at/webdav-push"><prop><P:transports/><P:topic/><P:supported-triggers/></prop></propfind>`
	_, body := p.do(t, "PROPFIND", "/alice/", ask, "Depth", "infinity")
	var ms struct {
		Responses []struct {
			Href     string `xml:"DAV: href"`
			Propstat []struct {
				Status string `xml:"DAV: status"`
				Prop   struct {
					Topic string `xml:"https://bitfire.at/webdav-push topic"`
					Key   struct {
						Type  string `xml:"type,attr"`
						Value string `xml:",chardata"`
					} `xml:"https://bitfire.at/webdav-push transports>web-push>vapid-public-key"`
					Content  string `xml:"supported-triggers>content-update>depth"`
					Property string `xml:"supported-triggers>property-update>depth"`
				} `xml:"DAV: prop"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}
	if err := xml.Unmarshal([]byte(body), &ms); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	topics := map[string]string{}
	for _, r := range ms.Responses {
		ps := r.Propstat[0]
		if strings.HasSuffix(r.Href, ".ics") {
			if !strings.Contains(ps.Status, "404") {
				t.Errorf("an object offers push: %s", body)
			}
			continue
		}
		wantProperty := "0"
		if r.Href == "/caldav/alice/" {
			wantProperty = ""
		}
		if ps.Prop.Key.Type != "p256ecdsa" || len(ps.Prop.Key.Value) != 87 || ps.Prop.Content != "1" || ps.Prop.Property != wantProperty {
			t.Errorf("%s: %+v", r.Href, ps.Prop)
		}
		if other, dup := topics[ps.Prop.Topic]; dup || ps.Prop.Topic == "" {
			t.Errorf("topic %q of %s is also of %q", ps.Prop.Topic, r.Href, other)
		}
		topics[ps.Prop.Topic] = r.Href
	}
	if len(topics) != 3 { // the home set, the default calendar and work
		t.Errorf("topics: %v", topics)
	}

	_, body = p.do(t, "PROPPATCH", "/alice/work/", `<propertyupdate xmlns="DAV:"><set><prop><topic xmlns="https://bitfire.at/webdav-push">x</topic></prop></set></propertyupdate>`)
	if !strings.Contains(body, "403 Forbidden") {
		t.Errorf("the topic can be changed: %s", body)
	}
}

func TestPushOnEveryWrite(t *testing.T) {
	p := newPushServer(t)
	p.do(t, "MKCALENDAR", "/alice/work/", "")
	p.do(t, "MKCALENDAR", "/alice/other/", "")
	p.subscribe(t, "/alice/work/", "work")
	p.subscribe(t, "/alice/other/", "other")
	p.subscribe(t, "/alice/", "home")

	tokenOf := func() string {
		_, body := p.do(t, "PROPFIND", "/alice/work/", `<propfind xmlns="DAV:"><prop><sync-token/></prop></propfind>`, "Depth", "0")
		return regexp.MustCompile(`<D:sync-token>[^<]+</D:sync-token>`).FindString(body)
	}
	expect := func(what, kind string, who ...string) {
		t.Helper()
		got := map[string]bool{}
		for range who {
			name, text := p.next(t)
			got[name] = true
			if !strings.Contains(text, kind) {
				t.Errorf("%s: %s", what, text)
			}
		}
		for _, w := range who {
			if !got[w] {
				t.Errorf("%s: %s was not told, only %v", what, w, got)
			}
		}
		p.web.None(t, quietFor)
	}

	p.do(t, "PUT", "/alice/work/a.ics", pushEvent("a", "one"))
	_, text := p.next(t)
	if tok := tokenOf(); tok == "" || !strings.Contains(text, tok) {
		t.Errorf("the message does not have the sync token %s: %s", tok, text)
	}
	p.web.None(t, quietFor)
	p.do(t, "PUT", "/alice/work/a.ics", pushEvent("a", "one"))
	expect("the same content again", "")
	p.do(t, "PUT", "/alice/work/a.ics", "garbage")
	expect("a refused PUT", "")
	p.do(t, "PUT", "/alice/work/a.ics", pushEvent("a", "two"))
	expect("update", "content-update", "work")
	p.do(t, "MOVE", "/alice/work/a.ics", "", "Destination", "https://cloud.example.com/caldav/alice/other/a.ics", "X-Forwarded-Host", "cloud.example.com")
	expect("move", "content-update", "work", "other")
	p.do(t, "DELETE", "/alice/other/a.ics", "")
	expect("delete", "content-update", "other")
	p.do(t, "PROPPATCH", "/alice/work/", `<propertyupdate xmlns="DAV:"><set><prop><displayname>New</displayname></prop></set></propertyupdate>`)
	expect("rename", "property-update", "work")
	p.do(t, "MKCALENDAR", "/alice/third/", "")
	expect("new calendar", "content-update", "home")
	p.do(t, "DELETE", "/alice/work/", "")
	expect("calendar removed", "content-update", "home", "work")
}

func TestPushAddressBooks(t *testing.T) {
	p := newPushServer(t)
	p.subscribe(t, "/alice/", "calendars")
	p.hdr["X-Script-Name"] = "/carddav"
	p.do(t, "MKCOL", "/alice/people/", "")
	loc := p.subscribe(t, "/alice/people/", "people")
	if !strings.HasPrefix(loc, "https://cloud.example.com/carddav/alice/.push/") {
		t.Errorf("Location: %s", loc)
	}
	p.do(t, "PUT", "/alice/people/a.vcf", "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:a\r\nFN:A\r\nN:A;;;;\r\nEND:VCARD\r\n")
	if who, _ := p.next(t); who != "people" {
		t.Errorf("told %s", who)
	}
	p.web.None(t, quietFor)
}

func TestPushRegistrationLifecycle(t *testing.T) {
	p := newPushServer(t)
	p.do(t, "MKCALENDAR", "/alice/work/", "")
	loc := p.subscribe(t, "/alice/work/", "phone")
	p.subscribe(t, "/alice/work/", "tablet")
	if again := p.subscribe(t, "/alice/work/", "phone"); again != loc {
		t.Errorf("renewing changed the URL: %s, %s", loc, again)
	}
	path := strings.TrimPrefix(loc, "https://cloud.example.com/caldav")
	if path == loc {
		t.Fatalf("Location: %s", loc)
	}

	// The phone does not hear about its own change.
	p.do(t, "PUT", "/alice/work/a.ics", pushEvent("a", "x"), "Push-Dont-Notify", `"`+loc+`"`)
	if who, _ := p.next(t); who != "tablet" {
		t.Errorf("told %s", who)
	}
	p.web.None(t, quietFor)
	p.do(t, "DELETE", "/alice/work/a.ics", "", "Push-Dont-Notify", "*")
	p.web.None(t, quietFor)

	if resp, _ := p.do(t, "DELETE", path, "", "X-Remote-User", "bob"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("another user: %d", resp.StatusCode)
	}
	if resp, _ := p.do(t, "DELETE", strings.Replace(path, "/alice/", "/bob/", 1), "", "X-Remote-User", "bob"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("another user under their own home: %d", resp.StatusCode)
	}
	if resp, _ := p.do(t, "DELETE", path, ""); resp.StatusCode != http.StatusNoContent {
		t.Errorf("unsubscribe: %d", resp.StatusCode)
	}
	if resp, _ := p.do(t, "DELETE", path, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unsubscribe again: %d", resp.StatusCode)
	}
	p.do(t, "PUT", "/alice/work/b.ics", pushEvent("b", "x"))
	if who, _ := p.next(t); who != "tablet" {
		t.Errorf("told %s", who)
	}
	p.web.None(t, quietFor)
}

func TestPushRegistrationErrors(t *testing.T) {
	p := newPushServer(t)
	p.do(t, "MKCALENDAR", "/alice/work/", "")
	p.do(t, "PUT", "/alice/work/a.ics", pushEvent("a", "x"))
	good := p.document(p.web.URL+"/x", bothTriggers)
	for name, c := range map[string]struct {
		path, body, contentType string
		code                    int
		condition               string
	}{
		"object":          {"/alice/work/a.ics", good, "application/xml", 403, "push-not-available"},
		"missing":         {"/alice/nope/", good, "application/xml", 404, ""},
		"another user":    {"/bob/", good, "application/xml", 403, ""},
		"form":            {"/alice/work/", good, "text/plain", 415, ""},
		"other document":  {"/alice/work/", `<share xmlns="DAV:"/>`, "application/xml", 400, ""},
		"no subscription": {"/alice/work/", `<push-register xmlns="https://bitfire.at/webdav-push"/>`, "application/xml", 403, "invalid-subscription"},
		"encoding":        {"/alice/work/", strings.Replace(good, "aes128gcm", "aesgcm", 1), "application/xml", 403, "invalid-subscription"},
		"http":            {"/alice/work/", p.document("http://push.example.net/x", bothTriggers), "application/xml", 403, "invalid-subscription"},
		"own network":     {"/alice/work/", p.document("https://192.168.1.1/x", bothTriggers), "application/xml", 403, "invalid-subscription"},
		"no trigger":      {"/alice/work/", p.document(p.web.URL+"/x", ""), "application/xml", 403, "no-supported-trigger"},
		"home properties": {"/alice/", p.document(p.web.URL+"/x", "<property-update/>"), "application/xml", 403, "no-supported-trigger"},
	} {
		resp, body := p.do(t, "POST", c.path, c.body, "Content-Type", c.contentType)
		if resp.StatusCode != c.code || c.condition != "" && !strings.Contains(body, c.condition) {
			t.Errorf("%s: %d %s", name, resp.StatusCode, body)
		}
	}
}

// Without -push-url nothing about push is visible.
func TestPushIsOffByDefault(t *testing.T) {
	srv, _ := newTestServer(t)
	resp, _ := do(t, "OPTIONS", srv.URL+"/caldav/alice/", "", nil)
	if strings.Contains(resp.Header.Get("DAV"), "push") || strings.Contains(resp.Header.Get("Allow"), "POST") {
		t.Errorf("OPTIONS: %v", resp.Header)
	}
	_, body := do(t, "PROPFIND", srv.URL+"/caldav/alice/", "", map[string]string{"X-Remote-User": "alice", "Depth": "1"})
	if strings.Contains(body, "webdav-push") {
		t.Error("PROPFIND mentions push")
	}
}
