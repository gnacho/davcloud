package dav

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"davcloud/internal/store"
)

// handleMove moves an object to another collection of the same type and user,
// or renames it (RFC 4918 section 9.9). The stored bytes do not change, so
// neither does the ETag. Moving a whole collection is not supported.
func (h *Handler) handleMove(w http.ResponseWriter, r *http.Request) error {
	src, err := h.resolve(r)
	if err != nil {
		return err
	}
	if src.item == "" {
		return &davError{code: http.StatusForbidden, msg: "dav: only objects can be moved"}
	}
	dst, err := h.moveDestination(r)
	if err != nil {
		return err
	}
	if src.coll == dst.coll && src.item == dst.item {
		return &davError{code: http.StatusForbidden, msg: "dav: the source and the destination are the same"}
	}

	defer h.Store.LockTwoCollections(src.user, src.coll, dst.coll)()

	raw, err := h.Store.ReadItem(src.user, src.coll, src.item)
	if err != nil {
		return readError(err, src.coll, src.item)
	}
	if err := matchPreconditions(r, store.ETag(raw)); err != nil {
		return err
	}
	uid := store.ObjectUID(raw)
	existing, err := h.Store.ReadItem(dst.user, dst.coll, dst.item)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return readError(err, dst.coll, dst.item)
	}
	replaces := err == nil
	switch {
	case replaces && strings.EqualFold(strings.TrimSpace(r.Header.Get("Overwrite")), "F"):
		return &davError{code: http.StatusPreconditionFailed, msg: "dav: there is already an object at the destination"}
	case replaces && store.ObjectUID(existing) != uid:
		h.uidConflict(w, r, dst, dst.item)
		return nil
	case !replaces && src.coll != dst.coll:
		if holder, err := h.Store.FindUID(dst.user, dst.coll, uid); err == nil && holder != "" {
			h.uidConflict(w, r, dst, holder)
			return nil
		}
	}

	if err := h.Store.MoveItem(src.user, src.coll, src.item, dst.coll, dst.item); err != nil {
		return &davError{code: http.StatusInternalServerError, msg: fmt.Sprintf("dav: cannot move the item: %v", err)}
	}
	h.notifyMembers(r, src.user, src.coll)
	if src.coll != dst.coll {
		h.notifyMembers(r, dst.user, dst.coll)
	}
	if replaces {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	w.Header().Set("Location", h.href(r, dst))
	w.WriteHeader(http.StatusCreated)
	return nil
}

// moveDestination resolves the Destination header, an absolute URL or an
// absolute path, with the rules of a PUT to it.
func (h *Handler) moveDestination(r *http.Request) (*resource, error) {
	u, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || !strings.HasPrefix(u.Path, "/") {
		return nil, &davError{code: http.StatusBadRequest, msg: "dav: MOVE needs a Destination header"}
	}
	if u.Host != "" && !sameHost(u.Host, r.Host) && !sameHost(u.Host, r.Header.Get("X-Forwarded-Host")) {
		return nil, &davError{code: http.StatusBadGateway, msg: "dav: the destination is on another server"}
	}
	to := r.Clone(r.Context())
	to.URL = &url.URL{Path: u.Path}
	return h.resolveForWrite(to)
}

// sameHost compares host names without the port, which proxies drop or add.
func sameHost(a, b string) bool {
	name := func(s string) string {
		if host, _, err := net.SplitHostPort(s); err == nil {
			return host
		}
		return s
	}
	return b != "" && strings.EqualFold(name(a), name(b))
}
