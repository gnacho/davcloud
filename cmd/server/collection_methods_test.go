package main

import (
	"net/http"
	"testing"
)

// A collection of the other kind used to be created with 201 and then listed
// nowhere under the home set where the client had asked for it.
func TestMkcolOfTheOtherKind(t *testing.T) {
	srv, _ := newTestServer(t)
	book := `<d:mkcol xmlns:d="DAV:" xmlns:r="urn:ietf:params:xml:ns:carddav"><d:set><d:prop><d:resourcetype><d:collection/><r:addressbook/></d:resourcetype></d:prop></d:set></d:mkcol>`
	for _, tt := range []struct {
		method, path, body string
		want               int
	}{
		{"MKCALENDAR", "/carddav/alice/one/", "", http.StatusForbidden},
		{"MKCOL", "/caldav/alice/two/", book, http.StatusForbidden},
		{"MKCOL", "/carddav/alice/three/", book, http.StatusCreated},
		{"MKCALENDAR", "/caldav/alice/four/", "", http.StatusCreated},
		{"MKCOL", "/carddav/alice/five/", "", http.StatusCreated},
	} {
		if resp, out := do(t, tt.method, srv.URL+tt.path, tt.body, nil); resp.StatusCode != tt.want {
			t.Errorf("%s %s = %d, want %d: %s", tt.method, tt.path, resp.StatusCode, tt.want, out)
		}
	}
}
