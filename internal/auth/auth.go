// Package auth implements the forward-auth contract: the identity arrives in
// a header injected by the authenticating reverse proxy after it has
// authenticated the user (session cookie or app token).
//
// The header is X-Remote-User by default, which is what the OpenCloud proxy
// sets, and it can be changed with -remote-user-header /
// DAVCLOUD_REMOTE_USER_HEADER for proxies that emit a different name
// (Remote-User for tinyauth and Authelia, X-Forwarded-User for oauth2-proxy).
//
// SECURITY: this server must NEVER be reachable from outside the internal
// internal network. Anyone able to send arbitrary values in the configured
// identity header can impersonate any user. The proxy must overwrite that
// header on every request (including the default X-Remote-User when a
// different header is configured), not merely append to it.
package auth

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
)

// DefaultUserHeader is the identity header injected by the OpenCloud reverse
// proxy.
const DefaultUserHeader = "X-Remote-User"

type ctxKey struct{}

// User returns the authenticated username stored in the context.
func User(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKey{}).(string); ok {
		return v
	}
	return ""
}

// Middleware extracts the identity from DefaultUserHeader. See
// MiddlewareWithHeader.
func Middleware(devUser string) func(http.Handler) http.Handler {
	return MiddlewareWithHeader(devUser, DefaultUserHeader)
}

// MiddlewareWithHeader extracts the identity from the given header. In dev
// mode (devUser != "") the header is ignored and the given user is forced.
//
// OPTIONS is the one exception: it is capability discovery, answered with the
// compliance headers and an Allow list that are identical for every user and
// touch no data, while some proxies (OpenCloud's) do not authenticate that
// method and therefore never set the identity header. Rejecting it made every
// capability probe look like an authentication failure. Every method that
// reads or writes data still requires the identity.
//
// Header lookup is case-insensitive (http.Header.Get).
func MiddlewareWithHeader(devUser, header string) func(http.Handler) http.Handler {
	if header == "" {
		header = DefaultUserHeader
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := devUser
			if user == "" {
				user = r.Header.Get(header)
			}
			if user == "" && r.Method != http.MethodOptions {
				http.Error(w, fmt.Sprintf("davcloud: missing identity (the authenticating proxy must set %s)", header), http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, user)))
		})
	}
}

// ValidateHeaderName reports whether name is a valid MIME header field name
// (RFC 7230 token). It is checked at startup so a typo in the configured
// identity header fails fast instead of making every request unauthenticated.
func ValidateHeaderName(name string) error {
	if name == "" {
		return fmt.Errorf("empty header name")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z',
			c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9':
		case c == '!', c == '#', c == '$', c == '%', c == '&', c == '\'',
			c == '*', c == '+', c == '-', c == '.', c == '^', c == '_',
			c == '`', c == '|', c == '~':
		default:
			return fmt.Errorf("invalid character %q at offset %d", c, i)
		}
	}
	return nil
}

// ProxySecretHeader is the header the authenticating proxy adds, carrying the
// shared secret configured with -proxy-secret.
const ProxySecretHeader = "X-Davcloud-Proxy-Secret"

// ProxySecret is an optional second factor for the header contract. With an
// empty secret it changes nothing. With a secret, every request (OPTIONS
// aside, which touches no data) must carry it in ProxySecretHeader, so a
// client that can reach the port but is not the proxy (another container on
// the same Docker network, a process on the host) cannot impersonate users
// by setting X-Remote-User. The OpenCloud proxy adds it with one more entry
// in additional_headers.
func ProxySecret(secret string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if secret == "" {
			return next
		}
		want := []byte(secret)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodOptions &&
				subtle.ConstantTimeCompare([]byte(r.Header.Get(ProxySecretHeader)), want) != 1 {
				http.Error(w, "davcloud: request did not come through the authenticating proxy", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
