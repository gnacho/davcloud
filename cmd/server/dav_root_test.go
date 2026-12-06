package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"davcloud/internal/store"
)

// newDavRootServer builds the dav-root handler: every path is DAV and the
// endpoint kind comes from X-Script-Name or, when no proxy sets it, from the
// prefix the path carries.
func newDavRootServer(t *testing.T) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	srv := httptest.NewServer(newHandler(store.New(dir), filepath.Join(dir, "missing-ui"), "", true, defaultLimits()))
	t.Cleanup(srv.Close)
	return srv
}

// A proxy that forwards the prefix without X-Script-Name (Traefik, nginx,
// Caddy without the OpenCloud convention) must still reach the address book
// handler: otherwise CardDAV is answered by the calendar handler and looks like
// an authorization failure.
func TestDavRootRoutesCarddavByPath(t *testing.T) {
	srv := newDavRootServer(t)

	resp, body := do(t, "OPTIONS", srv.URL+"/carddav/", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OPTIONS /carddav/ = %d: %s", resp.StatusCode, body)
	}
	if dav := resp.Header.Get("DAV"); !strings.Contains(dav, "addressbook") {
		t.Errorf("OPTIONS /carddav/ advertises %q, want addressbook", dav)
	}

	resp, body = do(t, "PROPFIND", srv.URL+"/carddav/alice/", propfindBody, map[string]string{
		"Depth": "0", "X-Remote-User": "alice",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /carddav/alice/ = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "/carddav/alice/") {
		t.Errorf("the answer does not point at the address book home: %s", body)
	}
}

func TestDavRootRoutesCaldavByPath(t *testing.T) {
	srv := newDavRootServer(t)

	resp, body := do(t, "OPTIONS", srv.URL+"/caldav/", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OPTIONS /caldav/ = %d: %s", resp.StatusCode, body)
	}
	if dav := resp.Header.Get("DAV"); !strings.Contains(dav, "calendar-access") {
		t.Errorf("OPTIONS /caldav/ advertises %q, want calendar-access", dav)
	}

	resp, body = do(t, "PROPFIND", srv.URL+"/caldav/alice/", propfindBody, map[string]string{
		"Depth": "0", "X-Remote-User": "alice",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /caldav/alice/ = %d: %s", resp.StatusCode, body)
	}
}

// The OpenCloud contract stays: the proxy strips the prefix and announces it in
// X-Script-Name, so the path no longer carries the mount point.
func TestDavRootKeepsScriptNameContract(t *testing.T) {
	srv := newDavRootServer(t)

	resp, body := do(t, "OPTIONS", srv.URL+"/", "", map[string]string{"X-Script-Name": "/carddav"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("OPTIONS / (X-Script-Name: /carddav) = %d: %s", resp.StatusCode, body)
	}
	if dav := resp.Header.Get("DAV"); !strings.Contains(dav, "addressbook") {
		t.Errorf("OPTIONS advertises %q, want addressbook", dav)
	}

	resp, body = do(t, "PROPFIND", srv.URL+"/alice/", propfindBody, map[string]string{
		"Depth": "0", "X-Remote-User": "alice", "X-Script-Name": "/carddav",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND /alice/ = %d: %s", resp.StatusCode, body)
	}
}

// X-Script-Name keeps precedence. If a proxy announces a mount point and still
// forwards a path with one, that is a proxy misconfiguration and must not be
// reported as "another user's data".
func TestDavRootUnstrippedPrefixIsNotAnAuthError(t *testing.T) {
	srv := newDavRootServer(t)

	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/alice/", propfindBody, map[string]string{
		"Depth": "0", "X-Remote-User": "alice", "X-Script-Name": "/carddav",
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("PROPFIND = %d, want 404: %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "strip") {
		t.Errorf("the error does not explain the prefix: %s", body)
	}
	if strings.Contains(body, "another user") {
		t.Errorf("still reported as an identity problem: %s", body)
	}
}

// A path naming somebody else is still forbidden, and without X-Script-Name the
// mount-point hint does not apply.
func TestDavRootOtherUserIsStillForbidden(t *testing.T) {
	srv := newDavRootServer(t)

	resp, body := do(t, "PROPFIND", srv.URL+"/bob/", propfindBody, map[string]string{
		"Depth": "0", "X-Remote-User": "alice",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("PROPFIND /bob/ = %d, want 403: %s", resp.StatusCode, body)
	}
}
