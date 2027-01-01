// Command davcloud is a CalDAV/CardDAV server designed as a drop-in,
// Go-based replacement for the Radicale sidecar in an OpenCloud deployment.
//
// Contract with OpenCloud (same as Radicale):
//   - listens on 127.0.0.1:5232 (internal network only!)
//   - trusts the identity header injected by the authenticating proxy
//     (X-Remote-User by default, configurable for other forward-auth stacks)
//   - stores data in the Radicale "multifilesystem" layout, so the existing
//     radicale-data volume can be mounted directly (zero migration)
//   - auto-creates "Personal Calendar" and "Personal Address Book" per user
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-webdav/caldav"
	"github.com/emersion/go-webdav/carddav"

	"davcloud/internal/auth"
	caldavbe "davcloud/internal/caldav"
	carddavbe "davcloud/internal/carddav"
	"davcloud/internal/dav"
	"davcloud/internal/push"
	"davcloud/internal/store"
)

// limits holds the request limits applied by the server. They exist because a
// DAV client (or anyone who can reach the port and set the identity header)
// must not
// be able to fill the disk or the memory of the host: Radicale bounds the same
// things with max_content_length, max_resource_size, max_expand_occurrence,
// max_connections and a socket timeout.
type limits struct {
	// RequestSize caps any request body, in bytes.
	RequestSize int64
	// ItemSize caps a single calendar object or vCard, in bytes.
	ItemSize int64
	// Expand caps the recurrence instances one object may produce while a
	// time-range query is matched.
	Expand int
}

// Defaults, mirroring Radicale's configuration so a drop-in deployment keeps
// the same expectations: max_content_length (100 MB), max_resource_size
// (10 MB) and max_expand_occurrence (10000).
const (
	defaultMaxRequestSize = 100 << 20 // 100 MiB
	defaultMaxItemSize    = 10 << 20  // 10 MiB
	defaultMaxExpand      = 10000
)

// defaultLimits are the limits used when a caller passes none.
func defaultLimits() limits {
	return limits{RequestSize: defaultMaxRequestSize, ItemSize: defaultMaxItemSize, Expand: defaultMaxExpand}
}

// newHandler wires the DAV endpoints and the SPA into one handler, with the
// default identity header (X-Remote-User). It is a separate function so tests
// can exercise the real routing.
func newHandler(st *store.Store, uiDir, devUser string, davRoot bool, lim limits) http.Handler {
	return newHandlerWithHeader(st, uiDir, devUser, auth.DefaultUserHeader, davRoot, lim)
}

// newHandlerWithHeader is newHandler with the identity header configurable,
// for forward-auth proxies that emit a header other than X-Remote-User.
//
// The DAV endpoints are served by internal/dav, which implements the flat
// Radicale URL layout (/<user>/<collection>/<item>) and delegates REPORT,
// GET, HEAD and PUT to go-webdav. The mount prefix is deliberately NOT
// stripped: the library backend and our own handler both expect server paths
// ("/caldav/<user>/...") so that the hrefs they emit match Radicale's.
//
// With davRoot the DAV handler is additionally mounted at "/", which is how
// the OpenCloud proxy reaches davcloud: it forwards /caldav/ with the prefix
// stripped from the path and X-Script-Name set (verified against a live
// deployment's proxy.yaml). The SPA is not served in that mode, because every
// path belongs to DAV; that matches how Radicale runs behind the proxy.
func newHandlerWithHeader(st *store.Store, uiDir, devUser, userHeader string, davRoot bool, lim limits) http.Handler {
	return newHandlerWithPush(st, uiDir, devUser, userHeader, davRoot, lim, nil)
}

// newHandlerWithPush is newHandlerWithHeader with WebDAV-Push, unless pushes
// is nil.
func newHandlerWithPush(st *store.Store, uiDir, devUser, userHeader string, davRoot bool, lim limits, pushes *push.Service) http.Handler {
	mw := auth.MiddlewareWithHeader(devUser, userHeader)

	calBackend := caldavbe.New(st, "/caldav")
	calBackend.MaxExpandedInstances = lim.Expand
	cardBackend := carddavbe.New(st, "/carddav")

	calHandler := &dav.Handler{
		Kind:        dav.KindCalendar,
		Store:       st,
		Prefix:      "/caldav",
		MaxItemSize: lim.ItemSize,
		MaxExpand:   lim.Expand,
		Push:        pushes,
		Legacy:      &caldav.Handler{Backend: calBackend, Prefix: "/caldav"},
	}
	cardHandler := &dav.Handler{
		Kind:        dav.KindAddressBook,
		Store:       st,
		Prefix:      "/carddav",
		MaxItemSize: lim.ItemSize,
		Push:        pushes,
		Legacy:      &carddav.Handler{Backend: cardBackend, Prefix: "/carddav"},
	}

	mux := http.NewServeMux()
	if davRoot {
		// RFC 6764 discovery does not depend on how the DAV endpoints are
		// mounted. The OpenCloud proxy forwards /.well-known/caldav and
		// /.well-known/carddav here with X-Remote-User already resolved, and a
		// client that is only given a hostname asks these paths before any
		// other. Without them the catch-all below treats the path as
		// /<user>/<collection> and rejects it as another user's data.
		mux.Handle("/.well-known/caldav", mw(wellKnownHandler("/caldav")))
		mux.Handle("/.well-known/carddav", mw(wellKnownHandler("/carddav")))
		// Behind the OpenCloud proxy every path is DAV and the signal telling
		// calendars from address books is X-Script-Name, which the proxy sets
		// to /caldav or /carddav. Any other forward-auth front end forwards the
		// path instead and never sets that header, so the prefix in the path is
		// the fallback: without it, CardDAV requests would be answered by the
		// calendar handler and look like an authentication failure.
		root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Header.Get("X-Script-Name") == "/carddav":
				cardHandler.ServeHTTP(w, r)
			case r.Header.Get("X-Script-Name") == "/caldav":
				calHandler.ServeHTTP(w, r)
			case strings.HasPrefix(r.URL.Path, "/carddav/"):
				cardHandler.ServeHTTP(w, r)
			default:
				calHandler.ServeHTTP(w, r)
			}
		})
		mux.Handle("/", mw(root))
		return limitRequestBody(mux, lim.RequestSize)
	}
	// Same paths OpenCloud's proxy forwards: /caldav and /carddav
	mux.Handle("/caldav/", mw(calHandler))
	mux.Handle("/carddav/", mw(cardHandler))
	// RFC 6764 service discovery: clients that are only given a hostname ask
	// here first and follow the redirect to their home set.
	mux.Handle("/.well-known/caldav", mw(wellKnownHandler("/caldav")))
	mux.Handle("/.well-known/carddav", mw(wellKnownHandler("/carddav")))
	mux.HandleFunc("/", spaHandler(uiDir))
	return limitRequestBody(mux, lim.RequestSize)
}

// limitRequestBody caps every request body before any handler sees it, so no
// handler can be made to buffer an unbounded amount of data. A handler that
// wants a tighter cap (a single calendar object, say) wraps the body again.
func limitRequestBody(next http.Handler, max int64) http.Handler {
	if max <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, max)
		}
		next.ServeHTTP(w, r)
	})
}

// newServer builds the HTTP server with explicit timeouts. Radicale sets a
// 30 second socket timeout and caps concurrent connections; without any
// timeout here a slow client could hold connections open forever.
func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10, // 64 KiB of request headers
	}
}

// wellKnownHandler redirects /.well-known/caldav|carddav to the user's home
// set, as RFC 6764 requires. The user is escaped like in every href, so a
// name with "?", "#" or "%" still points at its home set.
func wellKnownHandler(prefix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := auth.User(r.Context())
		http.Redirect(w, r, prefix+"/"+url.PathEscape(user)+"/", http.StatusMovedPermanently)
	})
}

// isLoopback reports whether a listen address only accepts local
// connections.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// spaHandler serves the built web UI, falling back to index.html so client
// side routes work on reload.
func spaHandler(uiDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The UI keeps an app token in the session storage and shows text written by other
		// people (invitations, shared contacts), so nothing but its own
		// scripts may run. FullCalendar and React set styles inline.
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		clean := filepath.Clean("/" + r.URL.Path)
		full := filepath.Join(uiDir, clean)
		if fi, err := os.Stat(full); err == nil && !fi.IsDir() {
			http.ServeFile(w, r, full)
			return
		}
		http.ServeFile(w, r, filepath.Join(uiDir, "index.html"))
	}
}

// envOr returns the value of the environment variable key, or def if unset.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envInt64 returns the integer value of the environment variable key, or def
// when it is unset or unparseable.
func envInt64(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
		log.Printf("davcloud: ignoring unparseable %s=%q", key, v)
	}
	return def
}

// Build information, stamped at build time:
//
//	go build -ldflags "-X main.version=... -X main.commit=... -X main.date=..."
var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	showVersion := flag.Bool("version", false, "print version information and exit")
	// Loopback by default: identity is a header, so the port must only be
	// reachable by the authenticating proxy. The container image and the
	// compose overlay pass -addr :5232 explicitly, inside their own network.
	addr := flag.String("addr", envOr("DAVCLOUD_ADDR", "127.0.0.1:5232"), "listen address (bind to the internal network ONLY)")
	dataDir := flag.String("data-dir", envOr("DAVCLOUD_DATA", "./data"), "data directory (Radicale multifilesystem layout)")
	uiDir := flag.String("ui-dir", envOr("DAVCLOUD_UI", "web/dist"), "directory with the built web UI (SPA)")
	devUser := flag.String("dev-user", envOr("DAVCLOUD_DEV_USER", ""), "development only: force this user, ignore the identity header")
	remoteUserHeader := flag.String("remote-user-header", envOr("DAVCLOUD_REMOTE_USER_HEADER", auth.DefaultUserHeader), "request header the authenticating proxy uses to pass the user identity")
	davRoot := flag.Bool("dav-root", envOr("DAVCLOUD_DAV_ROOT", "") != "", "mount the DAV endpoints at / (mode used behind the OpenCloud proxy, which strips the /caldav and /carddav prefixes); the SPA is not served")
	maxRequestSize := flag.Int64("max-request-size", envInt64("DAVCLOUD_MAX_REQUEST_SIZE", defaultMaxRequestSize), "maximum request body size in bytes")
	maxItemSize := flag.Int64("max-item-size", envInt64("DAVCLOUD_MAX_ITEM_SIZE", defaultMaxItemSize), "maximum size of a single calendar object or vCard in bytes")
	proxySecret := flag.String("proxy-secret", envOr("DAVCLOUD_PROXY_SECRET", ""), "if set, every request must carry it in the "+auth.ProxySecretHeader+" header (set by the proxy), so only the proxy can assert X-Remote-User")
	maxExpand := flag.Int("max-expand", int(envInt64("DAVCLOUD_MAX_EXPAND", int64(defaultMaxExpand))), "maximum recurrence instances one object may expand to while matching a time-range query")
	pushURL := flag.String("push-url", envOr("DAVCLOUD_PUSH_URL", ""), "turn on WebDAV-Push; the value is the public URL of the server, e.g. https://cloud.example.com. davcloud then sends requests to the push services of the clients")
	pushAllowHosts := flag.String("push-allow-hosts", envOr("DAVCLOUD_PUSH_ALLOW_HOSTS", ""), "comma separated push service hosts that may be at a private address, such as an ntfy server in the same network")
	flag.Parse()
	if *showVersion {
		fmt.Printf("davcloud %s (commit %s, built %s)\n", version, commit, date)
		return
	}

	st := store.New(*dataDir)
	if err := auth.ValidateHeaderName(*remoteUserHeader); err != nil {
		log.Fatalf("davcloud: invalid -remote-user-header %q: %v", *remoteUserHeader, err)
	}
	if *devUser != "" {
		log.Printf("davcloud: DEV MODE, every request is treated as user %q", *devUser)
	} else if *remoteUserHeader != auth.DefaultUserHeader {
		log.Printf("davcloud: identity header is %q (default %q)", *remoteUserHeader, auth.DefaultUserHeader)
	}
	if *davRoot {
		log.Printf("davcloud: DAV root mode (endpoint kind from X-Script-Name or the path prefix), the SPA is not served")
	}

	log.Printf("davcloud %s listening on %s (data: %s, ui: %s)", version, *addr, *dataDir, *uiDir)
	log.Printf("davcloud: limits: request %d bytes, object %d bytes, %d expanded instances", *maxRequestSize, *maxItemSize, *maxExpand)
	lim := limits{RequestSize: *maxRequestSize, ItemSize: *maxItemSize, Expand: *maxExpand}
	if *proxySecret != "" {
		log.Printf("davcloud: requests must carry the proxy secret in %s", auth.ProxySecretHeader)
	} else if *devUser == "" && !isLoopback(*addr) {
		log.Printf("davcloud: WARNING listening on %s without -proxy-secret: anyone who can reach this port can act as any user by setting X-Remote-User", *addr)
	}
	var pushes *push.Service
	if *pushURL != "" {
		var err error
		pushes, err = push.New(push.Config{DataDir: *dataDir, PublicURL: *pushURL, AllowHosts: strings.Split(*pushAllowHosts, ",")})
		if err != nil {
			log.Fatalf("davcloud: %v", err)
		}
		log.Printf("davcloud: WebDAV-Push is on, registration URLs start with %s", pushes.PublicURL())
	}
	h := auth.ProxySecret(*proxySecret)(newHandlerWithPush(st, *uiDir, *devUser, *remoteUserHeader, *davRoot, lim, pushes))
	if err := newServer(*addr, h).ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
