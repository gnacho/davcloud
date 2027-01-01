package dav

import (
	"bytes"
	"encoding/xml"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"davcloud/internal/auth"
	caldavbe "davcloud/internal/caldav"
)

// syncTokenPrefix is the URI prefix of the opaque sync tokens, analogous to
// Radicale's "http://radicale.org/ns/sync/<token>".
const syncTokenPrefix = "http://davcloud/ns/sync/"

// syncToken is the current sync token of a collection. It names the current
// listing (name -> ETag), which is recorded so that a client presenting the
// token later gets exactly the changes and deletions since then. The listing is
// returned too, so the caller answers with the one the token names and not with
// a later one.
func (h *Handler) syncToken(user, coll string) (string, map[string]string, error) {
	state, tag, err := h.collectionState(user, coll)
	if err != nil {
		return "", nil, err
	}
	if err := h.Store.SaveSyncState(user, coll, tag, state); err != nil {
		log.Printf("dav: cannot record sync state of %s/%s: %v", user, coll, err)
	}
	return syncTokenPrefix + tag, state, nil
}

// ---------------------------------------------------------------------------
// REPORT dispatch
// ---------------------------------------------------------------------------

// reportRootName returns the name of the first element of a REPORT body, or
// an empty name when the body is empty or not XML.
func reportRootName(raw []byte) xml.Name {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return xml.Name{}
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name
		}
	}
}

// handleReport routes REPORT: sync-collection is answered here (go-webdav has
// no server side implementation); everything else keeps going to the library
// with the body restored.
func (h *Handler) handleReport(w http.ResponseWriter, r *http.Request) error {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return bodyError(err, "dav: cannot read the request body")
	}
	name := reportRootName(raw)
	if name.Space == nsDAV && name.Local == "sync-collection" {
		return h.handleSyncCollection(w, r, raw)
	}
	if h.Kind == KindCalendar && name.Space == nsCalDAV && name.Local == "free-busy-query" {
		return h.handleFreeBusy(w, r, raw)
	}
	if h.Kind == KindCalendar && name.Space == nsCalDAV {
		start, end, ok, err := expandRange(raw)
		if err != nil {
			return err
		}
		if ok {
			r = r.WithContext(caldavbe.WithExpansion(r.Context(), start, end))
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	h.Legacy.ServeHTTP(w, r)
	return nil
}

// expandRange reads the CALDAV:expand element of a calendar-query or
// calendar-multiget, and reports whether there is one.
func expandRange(raw []byte) (start, end time.Time, ok bool, err error) {
	var body struct {
		Expand *struct {
			Start string `xml:"start,attr"`
			End   string `xml:"end,attr"`
		} `xml:"prop>calendar-data>expand"`
	}
	// A malformed body is left for the library to answer.
	if xml.Unmarshal(raw, &body) != nil || body.Expand == nil {
		return start, end, false, nil
	}
	start, err1 := time.Parse(icalUTC, body.Expand.Start)
	end, err2 := time.Parse(icalUTC, body.Expand.End)
	if err1 != nil || err2 != nil || !end.After(start) {
		return start, end, false, &davError{code: http.StatusBadRequest, msg: "dav: expand needs a UTC start and end"}
	}
	return start, end, true, nil
}

// ---------------------------------------------------------------------------
// sync-collection (RFC 6578)
// ---------------------------------------------------------------------------

type syncCollectionBody struct {
	SyncToken string    `xml:"DAV: sync-token"`
	SyncLevel string    `xml:"DAV: sync-level"`
	Prop      *propList `xml:"DAV: prop"`
}

// handleSyncCollection answers REPORT sync-collection (RFC 6578) from the
// snapshots recorded under each issued token (see syncToken).
func (h *Handler) handleSyncCollection(w http.ResponseWriter, r *http.Request, raw []byte) error {
	// A client may sync a default collection before any listing.
	if user := auth.User(r.Context()); user != "" {
		if _, err := h.collections(user); err != nil {
			return err
		}
	}
	res, err := h.resolve(r)
	if err != nil {
		return err
	}
	if res.coll == "" {
		return &davError{code: http.StatusForbidden, msg: "dav: sync-collection applies to a collection"}
	}
	if res.item != "" {
		return &davError{code: http.StatusForbidden, msg: "dav: sync-collection applies to a collection"}
	}

	var body syncCollectionBody
	if err := xml.Unmarshal(raw, &body); err != nil {
		return &davError{code: http.StatusBadRequest, msg: "dav: malformed sync-collection body"}
	}

	token, current, err := h.syncToken(res.user, res.coll)
	if err != nil {
		log.Printf("dav: sync-collection: %v", err)
		return &davError{code: http.StatusInternalServerError, msg: "dav: cannot read the collection"}
	}

	// RFC 6578: an empty token asks for the full listing; a known token gets
	// the members added or changed since (200) and the ones removed (404); a
	// token the server cannot resolve is answered 403 valid-sync-token, which
	// makes the client start over with an empty token. Radicale behaves the
	// same way. Answering a stale token with the full listing (the previous
	// behaviour) never reported deletions, so items deleted on one device
	// stayed forever on the others.
	var targets, removed []*resource
	item := func(name string) *resource {
		return &resource{kind: h.Kind, user: res.user, coll: res.coll, collObj: res.collObj, item: name}
	}
	switch body.SyncToken {
	case "":
		for _, n := range sortedKeys(current) {
			targets = append(targets, item(n))
		}
	case token:
		// Nothing changed.
	default:
		old, err := h.Store.LoadSyncState(res.user, res.coll, strings.TrimPrefix(body.SyncToken, syncTokenPrefix))
		if !strings.HasPrefix(body.SyncToken, syncTokenPrefix) || err != nil {
			writeDavError(w, http.StatusForbidden, "valid-sync-token")
			return nil
		}
		for _, n := range sortedKeys(current) {
			if old[n] != current[n] {
				targets = append(targets, item(n))
			}
		}
		for _, n := range sortedKeys(old) {
			if _, ok := current[n]; !ok {
				removed = append(removed, item(n))
			}
		}
	}

	req := &propfindRequest{Prop: body.Prop}
	if body.Prop == nil {
		req.AllProp = true
	}

	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.Header().Set("DAV", davHeader(h.Kind))
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(h.renderMultiStatusWithToken(r, req, targets, removed, token))
	return nil
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// writeDavError answers with a DAV:error body naming the failed precondition
// (RFC 4918, section 16), e.g. valid-sync-token.
func writeDavError(w http.ResponseWriter, code int, condition string) {
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(code)
	_, _ = w.Write([]byte(xml.Header + `<D:error xmlns:D="DAV:"><D:` + condition + `/></D:error>`))
}
