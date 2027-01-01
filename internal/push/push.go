// Package push tells clients that a collection has changed, following the
// WebDAV-Push draft (https://github.com/bitfireAT/webdav-push) with Web Push
// as the transport. It keeps the registrations and sends the messages; the
// DAV side of it (properties, POST, DELETE) is in internal/dav.
//
// The message only says which collection changed. It is encrypted for the
// client, and the client then syncs as usual.
package push

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"davcloud/internal/store"
)

// Namespace is the XML namespace of WebDAV-Push.
const Namespace = "https://bitfire.at/webdav-push"

// dirName lives next to collection-root, so Radicale never sees it.
const dirName = ".davcloud-push"

const (
	maxLifetime = 7 * 24 * time.Hour
	// maxPerUser bounds the registrations of a user. A client makes one per
	// collection and device.
	maxPerUser     = 500
	maxEndpointLen = 2048
	maxRetryAfter  = 10 * time.Minute
	messageTTL     = 24 * time.Hour
	concurrency    = 8
)

var (
	// ErrInvalid is a subscription no message could be sent to.
	ErrInvalid = errors.New("push: invalid subscription")
	// ErrTooMany means that the user has no registrations left.
	ErrTooMany = errors.New("push: too many registrations")
)

// Target is something a client can subscribe to: a collection, or the home
// set of an endpoint when Coll is empty.
type Target struct {
	Endpoint string `json:"endpoint"` // "caldav" or "carddav"
	User     string `json:"user"`
	Coll     string `json:"collection,omitempty"`
}

// Triggers are the changes a registration asks for.
type Triggers struct {
	Content    bool `json:"content,omitempty"`    // the target itself, which is its removal
	Members    bool `json:"members,omitempty"`    // what it contains
	Properties bool `json:"properties,omitempty"` // its properties
}

// Registration is a client waiting for news of a target.
type Registration struct {
	ID        string    `json:"id"`
	Target    Target    `json:"target"`
	Triggers  Triggers  `json:"triggers"`
	Resource  string    `json:"push_resource"`
	PublicKey string    `json:"public_key"`
	Auth      string    `json:"auth_secret"`
	Expires   time.Time `json:"expires"`
}

// Skip names the registrations that must not hear about a change, normally
// because the change is their own.
type Skip struct {
	All bool
	IDs map[string]bool
}

// Config is what New needs.
type Config struct {
	DataDir string
	// PublicURL is the URL clients use to reach the server, without path.
	PublicURL string
	// AllowHosts are push services that may be at a private address.
	AllowHosts []string

	// The rest has defaults and is there for the tests.

	// Roots are the certificate authorities, the ones of the system if nil.
	Roots *x509.CertPool
	// Quiet is how long a target has to go without changes before its message
	// is sent, and MaxWait the longest a change waits for that.
	Quiet, MaxWait time.Duration
	// Backoff are the waits before trying again.
	Backoff []time.Duration
}

// Service keeps the registrations and sends the messages.
type Service struct {
	publicURL string
	dir       string
	key       *ecdsa.PrivateKey
	publicKey string
	topicKey  []byte
	allowed   map[string]bool
	client    *http.Client
	quiet     time.Duration
	maxWait   time.Duration
	backoff   []time.Duration
	slots     chan struct{}

	mu      sync.Mutex
	regs    map[string]Registration
	pending map[Target]*batch
}

// batch gathers the changes of a target until it is quiet.
type batch struct {
	first   time.Time
	timer   *time.Timer
	news    map[string]*news
	token   func() string
	removed bool
}

// news is what one registration is going to be told.
type news struct {
	reg                 Registration
	content, properties bool
}

// New opens the state in the data directory, creating the VAPID key the first
// time.
func New(cfg Config) (*Service, error) {
	u, err := url.Parse(cfg.PublicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.User != nil {
		return nil, fmt.Errorf("push: the public URL must look like https://cloud.example.com, not %q", cfg.PublicURL)
	}
	s := &Service{
		publicURL: "https://" + u.Host,
		dir:       filepath.Join(cfg.DataDir, dirName),
		allowed:   map[string]bool{},
		quiet:     cfg.Quiet,
		maxWait:   cfg.MaxWait,
		backoff:   cfg.Backoff,
		slots:     make(chan struct{}, concurrency),
		regs:      map[string]Registration{},
		pending:   map[Target]*batch{},
	}
	if s.quiet == 0 {
		s.quiet, s.maxWait = 2*time.Second, 15*time.Second
	}
	if s.backoff == nil {
		s.backoff = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}
	}
	for _, h := range cfg.AllowHosts {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			s.allowed[h] = true
		}
	}
	s.client = newClient(s.allowed, cfg.Roots)
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	if err := s.loadKey(); err != nil {
		return nil, err
	}
	s.loadRegistrations()
	return s, nil
}

// loadKey reads the VAPID key. Subscriptions are bound to it, so a key that
// cannot be read is an error and not a reason to make another.
func (s *Service) loadKey() error {
	file := filepath.Join(s.dir, "vapid.pem")
	raw, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return err
		}
		raw = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if err := store.WriteFileAtomic(file, raw, 0o600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return fmt.Errorf("push: %s is not a PEM file", file)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("push: %s: %w", file, err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return fmt.Errorf("push: %s is not a P-256 key", file)
	}
	pub, err := key.PublicKey.ECDH()
	if err != nil {
		return err
	}
	s.key, s.publicKey = key, b64.EncodeToString(pub.Bytes())
	sum := sha256.Sum256(append([]byte("davcloud push topic\x00"), block.Bytes...))
	s.topicKey = sum[:]
	return nil
}

func (s *Service) registrationsFile() string { return filepath.Join(s.dir, "registrations.json") }

// loadRegistrations starts empty when the file is unusable: clients renew
// their registrations every few days.
func (s *Service) loadRegistrations() {
	raw, err := os.ReadFile(s.registrationsFile())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var list []Registration
	if err == nil {
		err = json.Unmarshal(raw, &list)
	}
	if err != nil {
		log.Printf("push: starting without registrations: %v", err)
		return
	}
	for _, r := range list {
		s.regs[r.ID] = r
	}
}

// save writes the registrations that have not expired. The caller holds mu.
func (s *Service) save() error {
	now := time.Now()
	list := make([]Registration, 0, len(s.regs))
	for id, r := range s.regs {
		if !r.Expires.After(now) {
			delete(s.regs, id)
			continue
		}
		list = append(list, r)
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return store.WriteFileAtomic(s.registrationsFile(), raw, 0o600)
}

// PublicURL is the scheme and host clients use.
func (s *Service) PublicURL() string { return s.publicURL }

// PublicKey is the VAPID public key, as the transports property carries it.
func (s *Service) PublicKey() string { return s.publicKey }

// Topic is the identifier of a target in the messages. It is derived, so it
// does not need storing, and it says nothing about the target.
func (s *Service) Topic(t Target) string {
	mac := hmac.New(sha256.New, s.topicKey)
	// A path segment never holds a slash.
	_, _ = io.WriteString(mac, t.Endpoint+"/"+t.User+"/"+t.Coll)
	return b64.EncodeToString(mac.Sum(nil)[:16])
}

// Register adds a registration, or updates the one the same push resource
// already has for the target.
func (s *Service) Register(r Registration) (Registration, error) {
	r.Resource = strings.TrimSpace(r.Resource)
	if err := s.validate(r); err != nil {
		return r, err
	}
	now := time.Now()
	if limit := now.Add(maxLifetime); !r.Expires.After(now) || r.Expires.After(limit) {
		r.Expires = limit
	}
	r.Expires = r.Expires.UTC().Truncate(time.Second)

	s.mu.Lock()
	defer s.mu.Unlock()
	r.ID = ""
	count := 0
	for id, old := range s.regs {
		if old.Target.User != r.Target.User || !old.Expires.After(now) {
			continue
		}
		count++
		if old.Target == r.Target && old.Resource == r.Resource {
			r.ID = id
		}
	}
	var old Registration
	if r.ID != "" {
		old = s.regs[r.ID]
	} else {
		if count >= maxPerUser {
			return r, ErrTooMany
		}
		r.ID = rand.Text()
	}
	s.regs[r.ID] = r
	if err := s.save(); err != nil {
		if old.ID != "" {
			s.regs[r.ID] = old
		} else {
			delete(s.regs, r.ID)
		}
		return r, err
	}
	return r, nil
}

func (s *Service) validate(r Registration) error {
	u, err := url.Parse(r.Resource)
	if err != nil || len(r.Resource) > maxEndpointLen || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return fmt.Errorf("%w: the push resource must be an https URL", ErrInvalid)
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !isPublic(ip) && !s.allowed[strings.ToLower(u.Hostname())] {
		return fmt.Errorf("%w: %w", ErrInvalid, errBlockedAddress)
	}
	if _, _, err := r.keys(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

func (r Registration) keys() (*ecdh.PublicKey, []byte, error) {
	raw, err := decodeB64(r.PublicKey)
	if err != nil {
		return nil, nil, errors.New("the public key is not base64url")
	}
	pub, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		return nil, nil, errors.New("the public key is not an uncompressed P-256 point")
	}
	auth, err := decodeB64(r.Auth)
	if err != nil || len(auth) != 16 {
		return nil, nil, errors.New("the auth secret is not 16 bytes in base64url")
	}
	return pub, auth, nil
}

// Unregister removes a registration of the user and reports whether there was
// one.
func (s *Service) Unregister(user, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.regs[id]
	if !ok || r.Target.User != user {
		return false, nil
	}
	delete(s.regs, id)
	return r.Expires.After(time.Now()), s.save()
}

// drop forgets a registration whose push resource no longer exists.
func (s *Service) drop(r Registration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.regs[r.ID]; !ok {
		return
	}
	delete(s.regs, r.ID)
	if err := s.save(); err != nil {
		log.Printf("push: cannot save the registrations: %v", err)
	}
}

// MembersChanged reports that something in the target was added, changed or
// removed. token returns the sync token to announce, if there is one; it is
// called when the message is sent.
func (s *Service) MembersChanged(t Target, skip Skip, token func() string) {
	s.changed(t, skip, token, false, func(tr Triggers) (bool, bool) { return tr.Members, false })
}

// PropertiesChanged reports a change in the properties of the target.
func (s *Service) PropertiesChanged(t Target, skip Skip) {
	s.changed(t, skip, nil, false, func(tr Triggers) (bool, bool) { return false, tr.Properties })
}

// Removed reports that the target no longer exists. Its registrations end
// with it, after a last message.
func (s *Service) Removed(t Target, skip Skip) {
	s.changed(t, skip, nil, true, func(tr Triggers) (bool, bool) { return tr.Content, false })
}

func (s *Service) changed(t Target, skip Skip, token func() string, removed bool, wants func(Triggers) (content, properties bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	b := s.pending[t]
	dropped := false
	for id, r := range s.regs {
		if r.Target != t {
			continue
		}
		if removed {
			delete(s.regs, id)
			dropped = true
		}
		content, properties := wants(r.Triggers)
		if skip.All || skip.IDs[id] || !content && !properties || !r.Expires.After(now) {
			continue
		}
		if b == nil {
			b = &batch{first: now, news: map[string]*news{}}
			s.pending[t] = b
		}
		n := b.news[id]
		if n == nil {
			n = &news{}
			b.news[id] = n
		}
		n.reg = r
		n.content = n.content || content
		n.properties = n.properties || properties
	}
	if dropped {
		if err := s.save(); err != nil {
			log.Printf("push: cannot save the registrations: %v", err)
		}
	}
	if b == nil {
		return
	}
	if token != nil {
		b.token = token
	}
	b.removed = b.removed || removed
	wait := min(s.quiet, max(0, b.first.Add(s.maxWait).Sub(now)))
	if b.timer != nil {
		b.timer.Stop()
	}
	b.timer = time.AfterFunc(wait, func() { s.flush(t, b) })
}

// flush sends what a batch has gathered.
func (s *Service) flush(t Target, b *batch) {
	s.mu.Lock()
	if s.pending[t] != b {
		s.mu.Unlock() // a timer that was already firing when it was replaced
		return
	}
	delete(s.pending, t)
	var out []*news
	for id, n := range b.news {
		if current, ok := s.regs[id]; ok {
			n.reg = current // renewed in the meantime, maybe with other keys
			out = append(out, n)
		} else if b.removed {
			out = append(out, n)
		}
	}
	token := b.token
	s.mu.Unlock()

	syncToken := ""
	if token != nil && !b.removed {
		syncToken = token()
	}
	topic := s.Topic(t)
	for _, n := range out {
		go s.deliver(n.reg, topic, message(topic, n.content, n.properties, syncToken), n.content, n.properties)
	}
}

// message builds the push-message document.
func message(topic string, content, properties bool, syncToken string) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header + `<P:push-message xmlns:P="` + Namespace + `" xmlns:D="DAV:"><P:topic>` + topic + `</P:topic>`)
	if content {
		b.WriteString(`<P:content-update>`)
		if syncToken != "" {
			b.WriteString(`<D:sync-token>`)
			_ = xml.EscapeText(&b, []byte(syncToken))
			b.WriteString(`</D:sync-token>`)
		}
		b.WriteString(`</P:content-update>`)
	}
	if properties {
		b.WriteString(`<P:property-update/>`)
	}
	b.WriteString(`</P:push-message>`)
	return b.Bytes()
}

// deliver sends one message, trying again when the push service has a passing
// problem.
func (s *Service) deliver(r Registration, topic string, body []byte, content, properties bool) {
	// A message waiting at the push service is replaced by a newer one with
	// the same Topic header. The kind of news is part of it, so that a content
	// update never replaces a property update.
	header := topic + "-"
	if content {
		header += "c"
	}
	if properties {
		header += "p"
	}
	host := r.Resource
	if u, err := url.Parse(r.Resource); err == nil {
		host = u.Host // the rest of the URL is a secret
	}
	for attempt := 0; ; attempt++ {
		if !r.Expires.After(time.Now()) {
			return
		}
		status, retryAfter, err := s.send(r, header, body)
		switch {
		case err == nil && status >= 200 && status < 300:
			return
		case status == http.StatusNotFound || status == http.StatusGone:
			log.Printf("push: %s no longer knows a subscription of %s, removing it", host, r.Target.User)
			s.drop(r)
			return
		case errors.Is(err, errBlockedAddress):
			log.Printf("push: not sending to %s: %v (see -push-allow-hosts)", host, errBlockedAddress)
			return
		case err == nil && status != http.StatusTooManyRequests && status < 500:
			log.Printf("push: %s answered %d", host, status)
			return
		}
		problem := fmt.Sprintf("status %d", status)
		if err != nil {
			problem = scrub(err).Error()
		}
		if attempt >= len(s.backoff) {
			log.Printf("push: giving up on a message to %s: %s", host, problem)
			return
		}
		wait := max(s.backoff[attempt], min(retryAfter, maxRetryAfter))
		log.Printf("push: %s: %s, trying again in %s", host, problem, wait)
		time.Sleep(wait)
	}
}

// scrub takes the URL out of an HTTP client error.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (s *Service) send(r Registration, topic string, body []byte) (status int, retryAfter time.Duration, err error) {
	s.slots <- struct{}{}
	defer func() { <-s.slots }()

	pub, auth, err := r.keys()
	if err != nil {
		return 0, 0, err
	}
	sealed, err := encrypt(body, pub, auth)
	if err != nil {
		return 0, 0, err
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, r.Resource, bytes.NewReader(sealed))
	if err != nil {
		return 0, 0, err
	}
	authorization, err := vapidAuthorization(s.key, s.publicKey, req.URL, s.publicURL, time.Now())
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("Content-Type", `application/xml; charset="UTF-8"`)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", strconv.Itoa(int(messageTTL.Seconds())))
	req.Header.Set("Topic", topic)
	req.Header.Set("User-Agent", "davcloud")
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if n, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && n > 0 {
		retryAfter = time.Duration(min(n, int(maxRetryAfter.Seconds()))) * time.Second
	}
	return resp.StatusCode, retryAfter, nil
}
