package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"davcloud/internal/auth"
	"davcloud/internal/store"
)

// TestConfiguredIdentityHeaderReachesRouting proves the -remote-user-header
// value is wired all the way from the handler construction to the auth
// middleware: the configured header is the only one that authenticates.
func TestConfiguredIdentityHeaderReachesRouting(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(newHandlerWithHeader(
		store.New(dir), filepath.Join(dir, "missing-ui"), "", "Remote-User", false, defaultLimits()))
	t.Cleanup(srv.Close)

	resp, body := do(t, "PROPFIND", srv.URL+"/caldav/", propfindBody, map[string]string{
		"Remote-User": "alice",
		"Depth":       "0",
	})
	if resp.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND with the configured header = %d: %s", resp.StatusCode, body)
	}

	resp, _ = do(t, "PROPFIND", srv.URL+"/caldav/", propfindBody, map[string]string{
		auth.DefaultUserHeader: "alice",
		"Depth":                "0",
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("PROPFIND with only the default header = %d, want 401", resp.StatusCode)
	}
}
