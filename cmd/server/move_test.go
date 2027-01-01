package main

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

func moveEvent(uid string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:x\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTAMP:20260101T000000Z\r\nDTSTART:20260105T090000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

func TestMoveObjectBetweenCalendars(t *testing.T) {
	srv, _ := newTestServer(t)
	from, to := srv.URL+"/caldav/alice/def-calendar/", srv.URL+"/caldav/alice/work/"
	if resp, _ := do(t, "MKCALENDAR", to, "", nil); resp.StatusCode != http.StatusCreated {
		t.Fatalf("MKCALENDAR = %d", resp.StatusCode)
	}
	put := func(url, uid string) string {
		resp, out := do(t, "PUT", url, moveEvent(uid), nil)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("PUT %s = %d: %s", url, resp.StatusCode, out)
		}
		return resp.Header.Get("ETag")
	}
	move := func(src, dst string, hdr map[string]string) int {
		h := map[string]string{"Destination": dst}
		for k, v := range hdr {
			h[k] = v
		}
		resp, _ := do(t, "MOVE", src, "", h)
		return resp.StatusCode
	}
	status := func(url string) int {
		resp, _ := do(t, "GET", url, "", nil)
		return resp.StatusCode
	}

	etag := put(from+"a.ics", "a")
	_, listing := syncReport(t, from, "")
	_, rest, _ := strings.Cut(listing, "sync-token>")
	token, _, _ := strings.Cut(rest, "<")

	if got := move(from+"a.ics", to+"a.ics", map[string]string{"If-Match": `"old"`}); got != http.StatusPreconditionFailed {
		t.Errorf("stale If-Match = %d, want 412", got)
	}
	if got := move(from+"a.ics", to+"a.ics", map[string]string{"If-Match": etag}); got != http.StatusCreated {
		t.Fatalf("MOVE = %d, want 201", got)
	}
	if got := status(from + "a.ics"); got != http.StatusNotFound {
		t.Errorf("the source is still there: %d", got)
	}
	resp, body := do(t, "GET", to+"a.ics", "", nil)
	if body != moveEvent("a") || resp.Header.Get("ETag") != etag {
		t.Errorf("the object changed in the move: %s %q", resp.Header.Get("ETag"), body)
	}
	if _, out := syncReport(t, from, token); !strings.Contains(out, "a.ics") || !strings.Contains(out, "404") {
		t.Errorf("the source collection does not report the deletion: %s", out)
	}

	// A rename, with the destination as a path.
	if got := move(to+"a.ics", "/caldav/alice/work/b.ics", nil); got != http.StatusCreated {
		t.Errorf("rename = %d, want 201", got)
	}

	// The UID is taken in the destination, under another name or the same.
	put(from+"c.ics", "a")
	if got := move(from+"c.ics", to+"c.ics", nil); got != http.StatusConflict {
		t.Errorf("UID taken = %d, want 409", got)
	}
	if got := move(from+"c.ics", to+"b.ics", map[string]string{"Overwrite": "F"}); got != http.StatusPreconditionFailed {
		t.Errorf("Overwrite: F = %d, want 412", got)
	}
	if got := move(from+"c.ics", to+"b.ics", nil); got != http.StatusNoContent {
		t.Errorf("replacing the same event = %d, want 204", got)
	}
	put(from+"d.ics", "d")
	if got := move(from+"d.ics", to+"b.ics", nil); got != http.StatusConflict {
		t.Errorf("replacing another event = %d, want 409", got)
	}

	for dst, want := range map[string]int{
		"":                                 http.StatusBadRequest,
		"d.ics":                            http.StatusBadRequest,
		from + "d.ics":                     http.StatusForbidden,
		to:                                 http.StatusForbidden,
		to + ".Radicale.props":             http.StatusBadRequest,
		srv.URL + "/caldav/bob/work/d.ics": http.StatusForbidden,
		srv.URL + "/caldav/alice/no/d.ics": http.StatusConflict,
		srv.URL + "/carddav/alice/def-addressbook/d.ics": http.StatusForbidden,
		srv.URL + "/caldav/alice/def-addressbook/d.ics":  http.StatusConflict,
		"https://example.org/caldav/alice/work/d.ics":    http.StatusBadGateway,
	} {
		if got := move(from+"d.ics", dst, nil); got != want {
			t.Errorf("MOVE to %q = %d, want %d", dst, got, want)
		}
	}
	if got := move(to, srv.URL+"/caldav/alice/other/", nil); got != http.StatusForbidden {
		t.Errorf("moving a calendar = %d, want 403", got)
	}
	if got := status(from + "d.ics"); got != http.StatusOK {
		t.Errorf("a refused move lost the object: %d", got)
	}
}

// TestOppositeMovesDoNotBlock moves objects both ways at once: each move takes
// the locks of both collections.
func TestOppositeMovesDoNotBlock(t *testing.T) {
	srv, _ := newTestServer(t)
	colls := []string{srv.URL + "/caldav/alice/def-calendar/", srv.URL + "/caldav/alice/work/"}
	do(t, "MKCALENDAR", colls[1], "", nil)
	var wg sync.WaitGroup
	for i, name := range []string{"a", "b"} {
		do(t, "PUT", colls[i]+name+".ics", moveEvent(name), nil)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range 50 {
				src, dst := colls[(i+n)%2], colls[(i+n+1)%2]
				if resp, out := do(t, "MOVE", src+name+".ics", "", map[string]string{"Destination": dst + name + ".ics"}); resp.StatusCode != http.StatusCreated {
					t.Errorf("MOVE %d of %s = %d: %s", n, name, resp.StatusCode, out)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestUserNamedLikeThePrefix: the proxy strips /caldav, and the name of the user
// starts with those letters.
func TestUserNamedLikeThePrefix(t *testing.T) {
	srv := newDavRootServer(t)
	resp, out := do(t, "PROPFIND", srv.URL+"/caldavid/", "", map[string]string{
		"X-Remote-User": "caldavid", "X-Script-Name": "/caldav", "Depth": "0",
	})
	if resp.StatusCode != http.StatusMultiStatus || !strings.Contains(out, "/caldav/caldavid/") {
		t.Errorf("PROPFIND = %d: %s", resp.StatusCode, out)
	}
}
