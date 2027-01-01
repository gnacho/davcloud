// Package dav implements the Radicale-compatible URL semantics of the DAV
// endpoints.
//
// Why this package exists: go-webdav v0.7's own handler decides the resource
// type by counting path segments (1 = principal, 2 = home set, 3 = collection,
// 4 = object) and offers no way to configure it, so it expects a layout with
// one more level than Radicale's:
//
//	go-webdav : /user/calendars/cal1/x.ics
//	Radicale  : /user/cal1/x.ics
//
// With the flat layout, a PROPFIND with Depth: 1 on the home set returns no
// collections and a PROPFIND on a collection returns an empty multistatus,
// which would break the OpenCloud agenda/contacts extensions, DAVx⁵,
// Thunderbird and iOS.
//
// The PROPFIND, MKCALENDAR/MKCOL and OPTIONS methods are therefore implemented
// here with Radicale's semantics. Everything else (REPORT, GET, HEAD, PUT,
// DELETE) is delegated to the library handler, whose backends already parse
// the flat layout themselves.
package dav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"

	"davcloud/internal/auth"
	"davcloud/internal/push"
	"davcloud/internal/store"
)

// Kind is the flavour of DAV collection served by a handler.
type Kind int

const (
	// KindCalendar serves CalDAV.
	KindCalendar Kind = iota
	// KindAddressBook serves CardDAV.
	KindAddressBook
)

// collectionTag is the .Radicale.props tag matching the kind.
func (k Kind) collectionTag() string {
	if k == KindCalendar {
		return "VCALENDAR"
	}
	return "VADDRESSBOOK"
}

// Handler serves one DAV endpoint (CalDAV or CardDAV).
type Handler struct {
	Kind   Kind
	Store  *store.Store
	Prefix string       // mount prefix, e.g. "/caldav"
	Legacy http.Handler // library handler for REPORT/GET/PUT/DELETE/...
	// MaxItemSize is the largest object body the endpoint accepts, in bytes
	// (0 means no endpoint-level cap, only the request cap of the server).
	MaxItemSize int64
	// MaxExpand caps the recurrence instances the free-busy report expands
	// per object (same budget as calendar-query; 0 means the default).
	MaxExpand int
	// Push tells clients about changes (WebDAV-Push); nil turns it off.
	Push *push.Service
}

// resource is the resolved target of a request.
type resource struct {
	kind    Kind
	user    string
	coll    string // "" for the root and the home set
	item    string // "" unless the target is an object
	collObj store.Collection
}

// externalPrefix returns the prefix clients must see in hrefs. OpenCloud's
// proxy may set X-Script-Name when it strips the prefix before forwarding, so
// that header wins when present.
func (h *Handler) externalPrefix(r *http.Request) string {
	if p := r.Header.Get("X-Script-Name"); p != "" {
		return "/" + strings.Trim(p, "/")
	}
	return "/" + strings.Trim(h.Prefix, "/")
}

// internalPath strips both the mount prefix and X-Script-Name, so the handler
// works whether or not the proxy forwards the prefix in the path.
func (h *Handler) internalPath(r *http.Request) string {
	return h.stripPrefix(r, r.URL.Path)
}

// stripPrefix is internalPath for any path a client may send. A prefix only
// counts as whole segments: with "/caldav" already stripped by the proxy,
// "/caldavid/" is the home set of a user.
func (h *Handler) stripPrefix(r *http.Request, p string) string {
	for _, pre := range []string{r.Header.Get("X-Script-Name"), h.Prefix} {
		pre = "/" + strings.Trim(pre, "/")
		if pre != "/" && (p == pre || strings.HasPrefix(p, pre+"/")) {
			p = strings.TrimPrefix(p, pre)
			break
		}
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func splitPath(p string) []string {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

// resolve maps a cleaned internal path to a resource. The authenticated user
// owns everything under its own segment; any other user is forbidden.
func (h *Handler) resolve(r *http.Request) (*resource, error) {
	user := auth.User(r.Context())
	segs := splitPath(h.internalPath(r))

	res := &resource{kind: h.Kind, user: user}
	if len(segs) == 0 {
		return res, nil // root
	}
	if segs[0] != user {
		// A path that starts with a mount point means the proxy did not strip
		// the prefix the handler expects. Reporting that as "another user's
		// data" sends the operator to the identity headers, which are fine.
		if r.Header.Get("X-Script-Name") != "" && (segs[0] == "caldav" || segs[0] == "carddav") {
			return nil, errUnstrippedPrefix
		}
		return nil, errForbidden
	}
	// Names the server reserves for itself (the ".Radicale.props" metadata file
	// of every collection and the ".tmp-*" files of atomic writes) do not exist
	// as far as clients are concerned, which is how Radicale behaves too
	// (pathutils.is_safe_filesystem_path_component in its filesystem storage).
	for _, s := range segs[1:] {
		if !store.ValidName(s) {
			return nil, errNotFound
		}
	}
	switch len(segs) {
	case 1:
	case 2:
		c, err := h.Store.GetCollection(user, segs[1])
		if err != nil || c.Tag != h.Kind.collectionTag() {
			return nil, errNotFound
		}
		res.coll, res.collObj = segs[1], c
	case 3:
		c, err := h.Store.GetCollection(user, segs[1])
		if err != nil || c.Tag != h.Kind.collectionTag() {
			return nil, errNotFound
		}
		if _, err := h.Store.ItemETag(user, segs[1], segs[2]); err != nil {
			return nil, readError(err, segs[1], segs[2])
		}
		res.coll, res.collObj, res.item = segs[1], c, segs[2]
	default:
		return nil, errNotFound
	}
	return res, nil
}

// resolveForCreate maps a path to a collection that is about to be created.
// Unlike resolve it does not require the collection to exist yet, but the
// target must be exactly one level below the user's home set.
func (h *Handler) resolveForCreate(r *http.Request) (*resource, error) {
	user := auth.User(r.Context())
	segs := splitPath(h.internalPath(r))
	if len(segs) != 2 || segs[0] != user {
		return nil, &davError{code: http.StatusForbidden, msg: "dav: collections can only be created under the user home set"}
	}
	if !store.ValidName(segs[1]) {
		return nil, errReservedName
	}
	if _, err := h.Store.GetCollection(user, segs[1]); err == nil {
		return nil, &davError{code: http.StatusMethodNotAllowed, msg: "dav: collection already exists"}
	}
	return &resource{kind: h.Kind, user: user, coll: segs[1]}, nil
}

// href builds the client-visible path of a collection or object.
func (h *Handler) href(r *http.Request, res *resource) string {
	base := h.externalPrefix(r) + "/" + url.PathEscape(res.user)
	switch {
	case res.coll == "":
		return base + "/"
	case res.item == "":
		return base + "/" + url.PathEscape(res.coll) + "/"
	default:
		return base + "/" + url.PathEscape(res.coll) + "/" + url.PathEscape(res.item)
	}
}

// collections lists the user's collections of the handler's kind, creating the
// defaults on first access (Radicale's predefined_collections).
func (h *Handler) collections(user string) ([]store.Collection, error) {
	if err := h.Store.EnsureUser(user); err != nil {
		return nil, err
	}
	all, err := h.Store.ListCollections(user)
	if err != nil {
		return nil, err
	}
	var out []store.Collection
	for _, c := range all {
		if c.Tag == h.Kind.collectionTag() {
			out = append(out, c)
		}
	}
	return out, nil
}

// collectionState lists a collection as name -> ETag and derives its tag: a
// value that changes whenever the collection content changes, so clients can
// detect changes without listing every item. The same value is the getctag
// and the name of the sync token.
//
// An item that is there but cannot be read is an error, not an absence: left
// out of the listing, sync-collection would report it as deleted and every
// client would drop its copy.
func (h *Handler) collectionState(user, coll string) (map[string]string, string, error) {
	names, err := h.Store.ListItems(user, coll)
	if err != nil {
		return nil, "", fmt.Errorf("cannot list %s/%s: %w", user, coll, err)
	}
	state := make(map[string]string, len(names))
	var sb strings.Builder
	for _, n := range names { // ListItems is sorted by name
		etag, err := h.Store.ItemETag(user, coll, n)
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted since the listing
		}
		if err != nil {
			return nil, "", fmt.Errorf("cannot read %s/%s/%s: %w", user, coll, n, err)
		}
		state[n] = etag
		fmt.Fprintf(&sb, "%s:%s\n", n, etag)
	}
	return state, store.ETag([]byte(sb.String())), nil
}

// readError answers a failed read of an object: 404 only when it does not
// exist. Clients delete their copy on a 404, so a permission or disk problem
// has to be a server error.
func readError(err error, coll, item string) error {
	if errors.Is(err, os.ErrNotExist) {
		return errNotFound
	}
	log.Printf("dav: cannot read %s/%s: %v", coll, item, err)
	return &davError{code: http.StatusInternalServerError, msg: "dav: cannot read the object"}
}

// ServeHTTP dispatches by method: the ones whose Radicale semantics differ
// from the library are handled here, the rest are delegated.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "PROPFIND":
		err := h.handlePropfind(w, r)
		if err != nil {
			writeError(w, err)
		}
	case "PROPPATCH":
		err := h.handleProppatch(w, r)
		if err != nil {
			writeError(w, err)
		}
	case "MKCOL", "MKCALENDAR":
		err := h.handleMkcol(w, r)
		if err != nil {
			writeError(w, err)
		}
	case "DELETE":
		// Handled here rather than delegated: the library's CardDAV DELETE
		// resolves the resource type by counting path segments (see the
		// package comment) and returns 403 on the flat layout.
		err := h.handleDelete(w, r)
		if err != nil {
			writeError(w, err)
		}
	case "MOVE":
		err := h.handleMove(w, r)
		if err != nil {
			writeError(w, err)
		}
	case "PUT":
		err := h.handlePut(w, r)
		if err != nil {
			writeError(w, err)
		}
	case "GET", "HEAD":
		err := h.handleGet(w, r)
		if err != nil {
			writeError(w, err)
		}
	case "OPTIONS":
		h.setDavHeaders(w)
		allow := "OPTIONS, GET, HEAD, PUT, DELETE, MOVE, PROPFIND, PROPPATCH, REPORT, MKCOL, MKCALENDAR"
		if h.Push != nil {
			allow += ", POST"
		}
		w.Header().Set("Allow", allow)
		w.WriteHeader(http.StatusOK)
	case "REPORT":
		err := h.handleReport(w, r)
		if err != nil {
			writeError(w, err)
		}
	case "POST":
		if h.Push == nil {
			h.Legacy.ServeHTTP(w, r)
			return
		}
		err := h.handlePost(w, r)
		if err != nil {
			writeError(w, err)
		}
	default:
		h.Legacy.ServeHTTP(w, r)
	}
}

// setDavHeaders advertises the compliance classes of the endpoint.
func (h *Handler) setDavHeaders(w http.ResponseWriter) {
	w.Header().Set("DAV", h.davHeader())
}

// Errors used by resolution and rendering.
type davError struct {
	code int
	msg  string
	// condition is the local name of a failed precondition, and conditionNS
	// the namespace it lives in. When set, the answer carries a DAV:error
	// body naming it (RFC 4918 section 16) instead of a plain text message.
	condition   string
	conditionNS string
}

func (e *davError) Error() string { return e.msg }

var (
	errForbidden = &davError{code: http.StatusForbidden, msg: "dav: access to another user's data is not allowed"}
	// The proxy announced a mount point with X-Script-Name but forwarded a path
	// that still carries one, so the handler cannot tell who the user is.
	errUnstrippedPrefix = &davError{code: http.StatusNotFound, msg: "dav: the path still starts with /caldav or /carddav: the proxy should strip the prefix it announces in X-Script-Name"}
	errNotFound         = &davError{code: http.StatusNotFound, msg: "dav: resource not found"}
	// errReservedName is the answer to a request that tries to create or write a
	// name the server keeps for itself (leading dot, trailing tilde). Radicale
	// answers a PUT with such an href with 400 as well.
	errReservedName = &davError{code: http.StatusBadRequest, msg: "dav: names starting with a dot or ending with a tilde are reserved by the server"}
)

func writeError(w http.ResponseWriter, err error) {
	if de, ok := err.(*davError); ok {
		if de.condition != "" {
			w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
			w.WriteHeader(de.code)
			_, _ = w.Write([]byte(xml.Header + `<D:error xmlns:D="DAV:" xmlns:E="` + de.conditionNS + `">` +
				element("E:"+de.condition, "") + `</D:error>`))
			return
		}
		http.Error(w, de.msg, de.code)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// bodyError maps a body read or decode error to a DAV status: the server caps
// every request body with http.MaxBytesReader, so an oversized one is a 413
// and anything else is a malformed request.
func bodyError(err error, what string) error {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return &davError{
			code: http.StatusRequestEntityTooLarge,
			msg:  fmt.Sprintf("dav: the request body exceeds the %d byte limit", mbe.Limit),
		}
	}
	return &davError{code: http.StatusBadRequest, msg: what}
}

// handleDelete removes a collection or an object. Radicale answers 204 on
// success and 404 when the resource does not exist.
func (h *Handler) handleDelete(w http.ResponseWriter, r *http.Request) error {
	if owner, id, ok := h.registrationID(r); ok {
		return h.deleteRegistration(w, r, owner, id)
	}
	// Same as PROPFIND: a client may delete a default collection before any
	// listing, so the defaults are ensured first.
	if user := auth.User(r.Context()); user != "" {
		if _, err := h.collections(user); err != nil {
			return err
		}
	}
	res, err := h.resolve(r)
	if err != nil {
		return err
	}
	switch {
	case res.user == "":
		return &davError{code: http.StatusForbidden, msg: "dav: cannot delete the endpoint root"}
	case res.coll == "":
		return &davError{code: http.StatusForbidden, msg: "dav: cannot delete the home set"}
	}

	if res.item != "" {
		// A conditional DELETE (DAVx5 and others send If-Match with the ETag
		// they last saw) must not remove an object another client changed in
		// the meantime: 412, as Radicale answers.
		unlock := h.Store.LockCollection(res.user, res.coll)
		defer unlock()
		current, err := h.Store.ItemETag(res.user, res.coll, res.item)
		if err != nil {
			return readError(err, res.coll, res.item)
		}
		if err := matchPreconditions(r, current); err != nil {
			return err
		}
		if err := h.Store.DeleteItem(res.user, res.coll, res.item); err != nil {
			return &davError{code: http.StatusNotFound, msg: "dav: object not found"}
		}
		h.notifyMembers(r, res.user, res.coll)
	} else {
		// The lock keeps a PUT in flight from landing in a collection that is
		// being removed.
		unlock := h.Store.LockCollection(res.user, res.coll)
		defer unlock()
		if err := h.Store.DeleteCollection(res.user, res.coll); err != nil {
			return &davError{code: http.StatusNotFound, msg: "dav: collection not found"}
		}
		h.notifyRemoved(r, res.user, res.coll)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// handleMkcol creates a collection. MKCALENDAR always creates a calendar;
// MKCOL takes the type from the body's resourcetype when present, and falls
// back to the type of the endpoint.
//
// The properties of the body are applied, as RFC 4791 (MKCALENDAR) and RFC
// 5689 (extended MKCOL) ask: the supported-calendar-component-set (a task app
// creates a VTODO-only list), calendar-color, calendar-description and any
// other client property are stored like PROPPATCH stores them. They used to
// be dropped, so every new calendar offered events, tasks and journals and
// lost the colour the client had just chosen.
func (h *Handler) handleMkcol(w http.ResponseWriter, r *http.Request) error {
	res, err := h.resolveForCreate(r)
	if err != nil {
		return err
	}

	var raw []byte
	if r.Body != nil {
		raw, err = io.ReadAll(r.Body)
		if err != nil {
			return bodyError(err, "dav: cannot read the request body")
		}
	}
	var body mkcolBody
	var props struct {
		Sets []propSetRemove `xml:"DAV: set"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := xml.Unmarshal(raw, &body); err != nil {
			return &davError{code: http.StatusBadRequest, msg: "dav: malformed request body"}
		}
		_ = xml.Unmarshal(raw, &props)
	}
	kind := h.Kind
	if r.Method == "MKCALENDAR" {
		kind = KindCalendar
	} else if body.Set.Prop.Resourcetype.AddressBook != nil {
		kind = KindAddressBook
	} else if body.Set.Prop.Resourcetype.Calendar != nil {
		kind = KindCalendar
	}
	if kind != h.Kind {
		// It would be created and then listed nowhere under this home set.
		return &davError{code: http.StatusForbidden, msg: "dav: calendars are created under the CalDAV home set and address books under the CardDAV one"}
	}

	name := body.Set.Prop.DisplayName
	if name == "" {
		name = "Personal Collection"
	}
	c := store.Collection{
		ID:          res.coll,
		Tag:         kind.collectionTag(),
		DisplayName: name,
		Extra:       map[string]string{},
	}
	if kind == KindCalendar {
		c.Components = []string{"VEVENT", "VTODO", "VJOURNAL"}
	}
	for _, set := range props.Sets {
		for _, v := range set.Prop.Values {
			space, local := v.XMLName.Space, v.XMLName.Local
			switch {
			case space == nsDAV && (local == "resourcetype" || local == "displayname"):
				// Handled above.
			case space == nsCalDAV && local == "supported-calendar-component-set":
				if comps := componentNames(v.Inner); kind == KindCalendar && len(comps) > 0 {
					c.Components = comps
				}
			case space == nsCalDAV && local == "calendar-timezone":
				// Protected for PROPPATCH here, but settable at creation.
				c.Extra[radicaleKey(space, local)] = valueText(v.Inner)
			case isProtectedProp(space, local):
				// Server-managed: ignored rather than failing the creation.
			default:
				c.Extra[radicaleKey(space, local)] = valueText(v.Inner)
			}
		}
	}
	if err := h.Store.CreateCollection(res.user, c); err != nil {
		return &davError{code: http.StatusMethodNotAllowed, msg: "dav: collection already exists"}
	}
	h.notifyHome(r, res.user)
	w.WriteHeader(http.StatusCreated)
	return nil
}

// componentNames reads the names of a supported-calendar-component-set value
// (<C:comp name="VTODO"/>...), upper-cased, skipping unknown components.
func componentNames(inner string) []string {
	var v struct {
		Comps []struct {
			Name string `xml:"name,attr"`
		} `xml:"comp"` // any namespace: the fragment lost its prefix declarations
	}
	if err := xml.Unmarshal([]byte("<v>"+inner+"</v>"), &v); err != nil {
		return nil
	}
	var out []string
	for _, c := range v.Comps {
		switch n := strings.ToUpper(strings.TrimSpace(c.Name)); n {
		case "VEVENT", "VTODO", "VJOURNAL", "VFREEBUSY", "VAVAILABILITY":
			out = append(out, n)
		}
	}
	return out
}
