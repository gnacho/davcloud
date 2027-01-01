package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The web UI keeps an app token in the browser, so its pages must not run
// scripts that came in the data.
func TestWebUIHasAContentSecurityPolicy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/some/route"} {
		w := httptest.NewRecorder()
		spaHandler(dir)(w, httptest.NewRequest("GET", path, nil))
		csp := w.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "default-src 'self'") || strings.Contains(csp, "script-src") {
			t.Errorf("%s: unexpected policy %q", path, csp)
		}
	}
}
