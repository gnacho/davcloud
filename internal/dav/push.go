package dav

import (
	"encoding/xml"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"davcloud/internal/auth"
	"davcloud/internal/push"
)

// WebDAV-Push (https://github.com/bitfireAT/webdav-push): a client registers a
// Web Push subscription on a collection or on the home set, and is told when
// it changes. Everything here is inert while h.Push is nil.

const nsPush = push.Namespace

// registrationsName is the segment of the registration URLs,
// /<user>/.push/<id>. The leading dot is reserved by the server, so no
// collection can have the name.
const registrationsName = ".push"

// endpointName tells the home sets of the two endpoints apart, because both
// are the same directory.
func (k Kind) endpointName() string {
	if k == KindCalendar {
		return "caldav"
	}
	return "carddav"
}

// davHeader is the value of the DAV header of the endpoint.
func (h *Handler) davHeader() string {
	if h.Push != nil {
		return davHeader(h.Kind) + ", webdav-push"
	}
	return davHeader(h.Kind)
}

func (h *Handler) pushTarget(user, coll string) push.Target {
	return push.Target{Endpoint: h.Kind.endpointName(), User: user, Coll: coll}
}

// pushProps are the push properties of a collection or of the home set.
func (h *Handler) pushProps(res *resource) []propEntry {
	if h.Push == nil || res.user == "" || res.item != "" {
		return nil
	}
	triggers := element("P:content-update", element("D:depth", "1"))
	if res.coll != "" {
		triggers += element("P:property-update", element("D:depth", "0"))
	}
	return []propEntry{
		{nsPush, "transports", element("P:web-push", `<P:vapid-public-key type="p256ecdsa">`+h.Push.PublicKey()+`</P:vapid-public-key>`)},
		{nsPush, "topic", h.Push.Topic(h.pushTarget(res.user, res.coll))},
		{nsPush, "supported-triggers", triggers},
	}
}

type pushTrigger struct {
	Depth string `xml:"DAV: depth"`
}

type pushRegister struct {
	XMLName xml.Name `xml:"https://bitfire.at/webdav-push push-register"`
	Expires string   `xml:"https://bitfire.at/webdav-push expires"`
	WebPush *struct {
		Resource  string `xml:"https://bitfire.at/webdav-push push-resource"`
		Encoding  string `xml:"https://bitfire.at/webdav-push content-encoding"`
		PublicKey string `xml:"https://bitfire.at/webdav-push subscription-public-key"`
		Auth      string `xml:"https://bitfire.at/webdav-push auth-secret"`
	} `xml:"https://bitfire.at/webdav-push subscription>web-push-subscription"`
	Trigger struct {
		Content    *pushTrigger `xml:"https://bitfire.at/webdav-push content-update"`
		Properties *pushTrigger `xml:"https://bitfire.at/webdav-push property-update"`
	} `xml:"https://bitfire.at/webdav-push trigger"`
}

func pushError(condition, msg string) error {
	return &davError{code: http.StatusForbidden, msg: msg, condition: condition, conditionNS: nsPush}
}

// handlePost registers a push subscription, the only thing a client can POST.
func (h *Handler) handlePost(w http.ResponseWriter, r *http.Request) error {
	// Besides being what the draft asks for, an XML media type keeps a form on
	// another site from making this request with the cookies of the proxy.
	mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mt != "application/xml" && mt != "text/xml" {
		return &davError{code: http.StatusUnsupportedMediaType, msg: "dav: POST only takes a push-register document"}
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return bodyError(err, "dav: cannot read the request body")
	}
	var body pushRegister
	if err := xml.Unmarshal(raw, &body); err != nil {
		return &davError{code: http.StatusBadRequest, msg: "dav: the request body is not a push-register document"}
	}
	// Same as PROPFIND: the defaults exist from the first request on.
	if _, err := h.collections(auth.User(r.Context())); err != nil {
		return err
	}
	res, err := h.resolve(r)
	if err != nil {
		return err
	}
	if res.item != "" {
		return pushError("push-not-available", "dav: only collections and the home set have push")
	}
	sub := body.WebPush
	if sub == nil || strings.TrimSpace(sub.Encoding) != "aes128gcm" {
		return pushError("invalid-subscription", "dav: no web-push-subscription with aes128gcm")
	}
	var want push.Triggers
	if t := body.Trigger.Content; t != nil {
		// Without a usable depth it means the collection and what it holds.
		want.Content, want.Members = true, strings.TrimSpace(t.Depth) != "0"
	}
	want.Properties = body.Trigger.Properties != nil && res.coll != ""
	if want == (push.Triggers{}) {
		return pushError("no-supported-trigger", "dav: no trigger this resource supports")
	}
	expires, _ := http.ParseTime(strings.TrimSpace(body.Expires)) // zero means the longest allowed

	reg, err := h.Push.Register(push.Registration{
		Target:    h.pushTarget(res.user, res.coll),
		Triggers:  want,
		Resource:  sub.Resource,
		PublicKey: sub.PublicKey,
		Auth:      sub.Auth,
		Expires:   expires,
	})
	switch {
	case errors.Is(err, push.ErrInvalid):
		log.Printf("dav: refusing a push registration: %v", err)
		return pushError("invalid-subscription", err.Error())
	case errors.Is(err, push.ErrTooMany):
		log.Printf("dav: refusing a push registration of %s: %v", res.user, err)
		return pushError("push-not-available", err.Error())
	case err != nil:
		log.Printf("dav: cannot store a push registration: %v", err)
		return &davError{code: http.StatusInternalServerError, msg: "dav: cannot store the registration"}
	}
	w.Header().Set("Location", h.Push.PublicURL()+h.externalPrefix(r)+"/"+url.PathEscape(res.user)+"/"+registrationsName+"/"+reg.ID)
	w.Header().Set("Expires", reg.Expires.Format(http.TimeFormat))
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// registrationID returns the registration a path names, if it names one.
func (h *Handler) registrationID(r *http.Request) (user, id string, ok bool) {
	segs := splitPath(h.internalPath(r))
	if h.Push == nil || len(segs) != 3 || segs[1] != registrationsName {
		return "", "", false
	}
	return segs[0], segs[2], true
}

func (h *Handler) deleteRegistration(w http.ResponseWriter, r *http.Request, owner, id string) error {
	user := auth.User(r.Context())
	if user == "" || owner != user {
		return errForbidden
	}
	found, err := h.Push.Unregister(user, id)
	if err != nil {
		log.Printf("dav: cannot remove a push registration: %v", err)
		return &davError{code: http.StatusInternalServerError, msg: "dav: cannot remove the registration"}
	}
	if !found {
		return errNotFound
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// pushSkip reads Push-Dont-Notify: "*", or a list of quoted registration URLs.
func pushSkip(r *http.Request) push.Skip {
	skip := push.Skip{IDs: map[string]bool{}}
	for _, v := range r.Header.Values("Push-Dont-Notify") {
		if strings.TrimSpace(v) == "*" {
			skip.All = true
			continue
		}
		// What is between quotes is at the odd positions.
		for i, part := range strings.Split(v, `"`) {
			if i%2 == 0 {
				continue
			}
			// The ID is enough: only registrations of this user are notified.
			if _, id, ok := strings.Cut(part, "/"+registrationsName+"/"); ok {
				skip.IDs[id] = true
			}
		}
	}
	return skip
}

// The notifiers are called after a successful write.

func (h *Handler) notifyMembers(r *http.Request, user, coll string) {
	if h.Push == nil {
		return
	}
	h.Push.MembersChanged(h.pushTarget(user, coll), pushSkip(r), func() string {
		// Not syncToken: nobody is given this token to come back with, so it
		// does not need a snapshot.
		_, tag, err := h.collectionState(user, coll)
		if err != nil {
			return ""
		}
		return syncTokenPrefix + tag
	})
}

func (h *Handler) notifyHome(r *http.Request, user string) {
	if h.Push != nil {
		h.Push.MembersChanged(h.pushTarget(user, ""), pushSkip(r), nil)
	}
}

func (h *Handler) notifyProperties(r *http.Request, user, coll string) {
	if h.Push != nil {
		h.Push.PropertiesChanged(h.pushTarget(user, coll), pushSkip(r))
	}
}

func (h *Handler) notifyRemoved(r *http.Request, user, coll string) {
	if h.Push != nil {
		h.Push.Removed(h.pushTarget(user, coll), pushSkip(r))
		h.notifyHome(r, user)
	}
}
