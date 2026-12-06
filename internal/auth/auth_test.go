package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// recorder records the identity the handler saw in the request context.
type recorder struct {
	called bool
	user   string
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec.called = true
	rec.user = User(r.Context())
}

// newServer starts a test server with the given middleware in front of a
// recorder.
func newServer(t *testing.T, mw func(http.Handler) http.Handler) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(mw(rec))
	t.Cleanup(srv.Close)
	return srv, rec
}

func request(t *testing.T, srv *httptest.Server, method string, headers map[string]string) int {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+"/caldav/alice/", nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

func TestDefaultHeader(t *testing.T) {
	srv, rec := newServer(t, Middleware(""))
	if code := request(t, srv, http.MethodGet, map[string]string{DefaultUserHeader: "alice"}); code != http.StatusOK {
		t.Fatalf("GET = %d, want 200", code)
	}
	if !rec.called || rec.user != "alice" {
		t.Fatalf("handler saw called=%v user=%q, want true/alice", rec.called, rec.user)
	}
}

func TestCustomHeader(t *testing.T) {
	for _, header := range []string{"Remote-User", "X-Forwarded-User", "Tailscale-User"} {
		t.Run(header, func(t *testing.T) {
			srv, rec := newServer(t, MiddlewareWithHeader("", header))
			if code := request(t, srv, http.MethodGet, map[string]string{header: "bob"}); code != http.StatusOK {
				t.Fatalf("GET = %d, want 200", code)
			}
			if rec.user != "bob" {
				t.Fatalf("user = %q, want bob", rec.user)
			}
		})
	}
}

// A request carrying the default header does not authenticate when another
// header is configured: the proxy is the only source of identity.
func TestConfiguredHeaderIgnoresDefault(t *testing.T) {
	srv, rec := newServer(t, MiddlewareWithHeader("", "Remote-User"))
	if code := request(t, srv, http.MethodGet, map[string]string{DefaultUserHeader: "alice"}); code != http.StatusUnauthorized {
		t.Fatalf("GET with only the default header = %d, want 401", code)
	}
	if rec.called {
		t.Fatal("the handler ran without an identity")
	}
}

func TestMissingHeaderIsUnauthorized(t *testing.T) {
	srv, _ := newServer(t, MiddlewareWithHeader("", "Remote-User"))
	if code := request(t, srv, http.MethodGet, nil); code != http.StatusUnauthorized {
		t.Fatalf("GET without identity = %d, want 401", code)
	}
}

func TestOptionsWithoutIdentity(t *testing.T) {
	srv, rec := newServer(t, MiddlewareWithHeader("", "Remote-User"))
	if code := request(t, srv, http.MethodOptions, nil); code != http.StatusOK {
		t.Fatalf("OPTIONS = %d, want 200", code)
	}
	if !rec.called || rec.user != "" {
		t.Fatalf("handler saw called=%v user=%q, want true/empty", rec.called, rec.user)
	}
}

// -dev-user keeps precedence over the configured header.
func TestDevUserOverridesHeader(t *testing.T) {
	srv, rec := newServer(t, MiddlewareWithHeader("dev", "Remote-User"))
	request(t, srv, http.MethodGet, map[string]string{"Remote-User": "alice"})
	if rec.user != "dev" {
		t.Fatalf("user = %q, want dev", rec.user)
	}
}

// An empty header name falls back to the default instead of rejecting every
// request.
func TestEmptyHeaderFallsBackToDefault(t *testing.T) {
	srv, rec := newServer(t, MiddlewareWithHeader("", ""))
	if code := request(t, srv, http.MethodGet, map[string]string{DefaultUserHeader: "alice"}); code != http.StatusOK {
		t.Fatalf("GET = %d, want 200", code)
	}
	if rec.user != "alice" {
		t.Fatalf("user = %q, want alice", rec.user)
	}
}

func TestValidateHeaderName(t *testing.T) {
	for _, name := range []string{"X-Remote-User", "Remote-User", "X-Forwarded-User", "Tailscale-User", "X-User_Name.2"} {
		if err := ValidateHeaderName(name); err != nil {
			t.Errorf("ValidateHeaderName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{"", "X-Remote-User:", "Remote User", "Bad\nHeader", "Remote-User\t", "Usér"} {
		if err := ValidateHeaderName(name); err == nil {
			t.Errorf("ValidateHeaderName(%q) = nil, want an error", name)
		}
	}
}
