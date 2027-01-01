package push

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"davcloud/internal/push/pushtest"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// The example of RFC 8291, section 5.
func TestEncryptRFC8291(t *testing.T) {
	client := must(ecdh.P256().NewPublicKey(must(b64.DecodeString("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"))))
	server := must(ecdh.P256().NewPrivateKey(must(b64.DecodeString("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))))
	got, err := encryptWith([]byte("When I grow up, I want to be a watermelon"), client,
		must(b64.DecodeString("BTBZMqHH6r4Tts7J_aSIgg")), server, must(b64.DecodeString("DGv6ra1nlYgDCS1FRnbzlw")))
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
		"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
		"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if b64.EncodeToString(got) != want {
		t.Errorf("got  %s\nwant %s", b64.EncodeToString(got), want)
	}
}

func TestIsPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"1.1.1.1": true, "2606:4700::1111": true, "64:ff9b::101:101": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "224.0.0.1": false,
		"255.255.255.255": false, "::1": false, "::": false, "fe80::1": false, "fd00::1": false,
		"::ffff:127.0.0.1": false, "::ffff:192.168.1.1": false, "64:ff9b::c0a8:101": false,
		"2002:c0a8:101::1": false, "::7f00:1": false,
	} {
		if got := isPublic(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isPublic(%s) = %v", addr, got)
		}
	}
}

type env struct {
	*Service
	web    *pushtest.Service
	client *pushtest.Client
	dir    string
}

func newEnv(t *testing.T, change ...func(*Config)) *env {
	t.Helper()
	web := pushtest.NewService(t)
	cfg := Config{
		DataDir: t.TempDir(), PublicURL: "https://dav.example.com/", AllowHosts: []string{"127.0.0.1"},
		Roots: web.Roots(), Quiet: 50 * time.Millisecond, MaxWait: 400 * time.Millisecond,
		Backoff: []time.Duration{time.Millisecond, time.Millisecond},
	}
	for _, c := range change {
		c(&cfg)
	}
	return &env{must(New(cfg)), web, pushtest.NewClient(), cfg.DataDir}
}

var work = Target{Endpoint: "caldav", User: "alice", Coll: "work"}

func (e *env) reg(path string) Registration {
	return Registration{
		Target: work, Triggers: Triggers{Content: true, Members: true, Properties: true},
		Resource: e.web.URL + path, PublicKey: e.client.PublicKey(), Auth: e.client.Auth(),
	}
}

func (e *env) text(t *testing.T, m pushtest.Message) string {
	t.Helper()
	s, err := e.client.Decrypt(m.Body)
	if err != nil {
		t.Fatalf("cannot decrypt: %v", err)
	}
	return s
}

func TestDelivery(t *testing.T) {
	e := newEnv(t)
	must(e.Register(e.reg("/a")))
	e.MembersChanged(work, Skip{}, func() string { return "urn:token&1" })
	m := e.web.Next(t)

	body := e.text(t, m)
	for _, want := range []string{"<P:topic>" + e.Topic(work) + "</P:topic>", "<D:sync-token>urn:token&amp;1</D:sync-token>"} {
		if !strings.Contains(body, want) {
			t.Errorf("message without %s: %s", want, body)
		}
	}
	if strings.Contains(body, "property-update") {
		t.Errorf("a content update announced as a property update: %s", body)
	}
	if m.Header.Get("TTL") == "" || m.Header.Get("Content-Encoding") != "aes128gcm" || len(m.Header.Get("Topic")) > 32 {
		t.Errorf("headers: %v", m.Header)
	}

	// The VAPID header carries a signature of the published key.
	token, key, ok := strings.Cut(strings.TrimPrefix(m.Header.Get("Authorization"), "vapid t="), ", k=")
	if !ok || key != e.PublicKey() {
		t.Fatalf("Authorization: %q", m.Header.Get("Authorization"))
	}
	parts := strings.Split(token, ".")
	sig := must(b64.DecodeString(parts[2]))
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&e.key.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the VAPID signature is not valid")
	}
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	if err := json.Unmarshal(must(b64.DecodeString(parts[1])), &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != e.web.URL || claims.Sub != "https://dav.example.com" || time.Until(time.Unix(claims.Exp, 0)) > 24*time.Hour {
		t.Errorf("claims: %+v", claims)
	}
}

func TestVapidAudienceHasNoDefaultPort(t *testing.T) {
	e := newEnv(t)
	u := must(url.Parse("https://push.example.net:443/x"))
	h := must(vapidAuthorization(e.key, e.publicKey, u, "https://dav.example.com", time.Now()))
	claims := string(must(b64.DecodeString(strings.Split(h, ".")[1])))
	if !strings.Contains(claims, `"aud":"https://push.example.net"`) {
		t.Error(claims)
	}
}

func TestChangesAreMerged(t *testing.T) {
	e := newEnv(t)
	must(e.Register(e.reg("/a")))
	for range 20 {
		e.MembersChanged(work, Skip{}, nil)
	}
	e.PropertiesChanged(work, Skip{})
	body := e.text(t, e.web.Next(t))
	if !strings.Contains(body, "content-update") || !strings.Contains(body, "property-update") {
		t.Errorf("merged message: %s", body)
	}
	e.web.None(t, 150*time.Millisecond)
}

func TestSteadyChangesStillNotify(t *testing.T) {
	e := newEnv(t)
	must(e.Register(e.reg("/a")))
	stop := time.After(1200 * time.Millisecond)
	for done := false; !done; {
		select {
		case <-stop:
			done = true
		case <-time.After(20 * time.Millisecond):
			e.MembersChanged(work, Skip{}, nil)
		}
	}
	if n := len(e.web.Messages); n < 1 || n > 4 {
		t.Errorf("%d messages for a steady stream of changes", n)
	}
}

func TestSkip(t *testing.T) {
	e := newEnv(t)
	a := must(e.Register(e.reg("/a")))
	must(e.Register(e.reg("/b")))
	own := Skip{IDs: map[string]bool{a.ID: true}}

	e.MembersChanged(work, own, nil)
	if m := e.web.Next(t); m.Path != "/b" {
		t.Errorf("told %s, whose change it was", m.Path)
	}
	e.MembersChanged(work, Skip{All: true}, nil)
	e.web.None(t, 150*time.Millisecond)

	// A change of somebody else in the same batch still has to reach it.
	e.MembersChanged(work, Skip{}, nil)
	e.MembersChanged(work, own, nil)
	got := map[string]bool{e.web.Next(t).Path: true, e.web.Next(t).Path: true}
	if !got["/a"] || !got["/b"] {
		t.Errorf("told %v", got)
	}
}

func TestTriggersAndTargets(t *testing.T) {
	e := newEnv(t)
	r := e.reg("/a")
	r.Triggers = Triggers{Content: true}
	must(e.Register(r))
	e.MembersChanged(work, Skip{}, nil)
	e.PropertiesChanged(work, Skip{})
	e.MembersChanged(Target{"carddav", "alice", "work"}, Skip{}, nil)
	e.MembersChanged(Target{"caldav", "bob", "work"}, Skip{}, nil)
	e.web.None(t, 150*time.Millisecond)

	e.Removed(work, Skip{})
	e.web.Next(t)
	if len(e.regs) != 0 {
		t.Error("the registrations outlive the collection")
	}
}

func TestFailures(t *testing.T) {
	t.Run("gone", func(t *testing.T) {
		e := newEnv(t)
		must(e.Register(e.reg("/a")))
		e.web.Answer(410)
		e.MembersChanged(work, Skip{}, nil)
		e.web.Next(t)
		deadline := time.Now().Add(2 * time.Second)
		for {
			e.mu.Lock()
			n := len(e.regs)
			e.mu.Unlock()
			if n == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the subscription is still there")
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	t.Run("passing problem", func(t *testing.T) {
		e := newEnv(t)
		must(e.Register(e.reg("/a")))
		e.web.Answer(503, 429)
		e.MembersChanged(work, Skip{}, nil)
		e.web.Next(t)
		e.web.Next(t)
		e.web.Next(t)
		e.web.None(t, 100*time.Millisecond)
	})
	t.Run("refused", func(t *testing.T) {
		e := newEnv(t)
		must(e.Register(e.reg("/a")))
		e.web.Answer(400)
		e.MembersChanged(work, Skip{}, nil)
		e.web.Next(t)
		e.web.None(t, 100*time.Millisecond)
	})
	t.Run("redirect", func(t *testing.T) {
		e := newEnv(t)
		must(e.Register(e.reg("/a")))
		e.web.Answer(307)
		e.MembersChanged(work, Skip{}, nil)
		e.web.Next(t)
		e.web.None(t, 100*time.Millisecond)
	})
}

// A name that resolves to a private address passes the registration, so the
// connection has to be refused.
func TestPrivateAddressIsNotReached(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.AllowHosts = nil })
	r := e.reg("/a")
	if _, err := e.Register(r); !errors.Is(err, ErrInvalid) {
		t.Errorf("a literal private address: %v", err)
	}
	r.Resource = strings.Replace(r.Resource, "127.0.0.1", "localhost", 1)
	r = must(e.Register(r))
	if _, _, err := e.send(r, "x", []byte("x")); !errors.Is(err, errBlockedAddress) {
		t.Errorf("send: %v", err)
	}
	e.web.None(t, 50*time.Millisecond)
}

func TestRegister(t *testing.T) {
	e := newEnv(t)
	for name, change := range map[string]func(*Registration){
		"http":       func(r *Registration) { r.Resource = "http://push.example.net/x" },
		"relative":   func(r *Registration) { r.Resource = "/x" },
		"empty":      func(r *Registration) { r.Resource = "" },
		"userinfo":   func(r *Registration) { r.Resource = "https://a:b@push.example.net/x" },
		"long":       func(r *Registration) { r.Resource += strings.Repeat("x", maxEndpointLen) },
		"bad key":    func(r *Registration) { r.PublicKey = b64.EncodeToString(make([]byte, 65)) },
		"short auth": func(r *Registration) { r.Auth = "AAAA" },
	} {
		r := e.reg("/a")
		change(&r)
		if _, err := e.Register(r); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}

	r := e.reg("/a")
	r.Expires = time.Now().Add(72 * time.Hour)
	first := must(e.Register(r))
	if d := time.Until(first.Expires); d < 71*time.Hour || d > 73*time.Hour {
		t.Errorf("expires in %v", d)
	}
	r.Expires = time.Now().Add(1000 * time.Hour)
	second := must(e.Register(r))
	if second.ID != first.ID || len(e.regs) != 1 {
		t.Error("the same push resource was registered twice")
	}
	if time.Until(second.Expires) > maxLifetime {
		t.Errorf("expires %v", second.Expires)
	}

	if ok := must(e.Unregister("bob", first.ID)); ok {
		t.Error("bob removed a registration of alice")
	}
	if ok := must(e.Unregister("alice", first.ID)); !ok {
		t.Error("alice cannot remove her registration")
	}
	if ok := must(e.Unregister("alice", first.ID)); ok {
		t.Error("removed twice")
	}
}

func TestRegistrationsAreCapped(t *testing.T) {
	e := newEnv(t)
	for i := range maxPerUser {
		id := fmt.Sprint(i)
		r := e.reg("/" + id)
		r.ID, r.Expires = id, time.Now().Add(time.Hour)
		e.regs[id] = r
	}
	if _, err := e.Register(e.reg("/new")); !errors.Is(err, ErrTooMany) {
		t.Errorf("got %v", err)
	}
	if _, err := e.Register(e.reg("/7")); err != nil {
		t.Errorf("renewing at the cap: %v", err)
	}
	other := e.reg("/new")
	other.Target.User = "bob"
	if _, err := e.Register(other); err != nil {
		t.Errorf("another user: %v", err)
	}
}

func TestExpired(t *testing.T) {
	e := newEnv(t)
	r := must(e.Register(e.reg("/a")))
	r.Expires = time.Now().Add(-time.Second)
	e.regs[r.ID] = r
	e.MembersChanged(work, Skip{}, nil)
	e.web.None(t, 150*time.Millisecond)
}

func TestStateSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	r := must(e.Register(e.reg("/a")))
	again := must(New(Config{DataDir: e.dir, PublicURL: "https://dav.example.com"}))
	if again.PublicKey() != e.PublicKey() || again.Topic(work) != e.Topic(work) {
		t.Error("the key or the topic changed")
	}
	if got := again.regs[r.ID]; got.Resource != r.Resource || !got.Expires.Equal(r.Expires) || got.Triggers != r.Triggers {
		t.Errorf("got %+v", got)
	}
	for _, f := range []string{"vapid.pem", "registrations.json"} {
		if fi := must(os.Stat(filepath.Join(e.dir, dirName, f))); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v", f, fi.Mode())
		}
	}

	// A damaged key must not be replaced; damaged registrations come back.
	key := filepath.Join(e.dir, dirName, "vapid.pem")
	if err := os.WriteFile(filepath.Join(e.dir, dirName, "registrations.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := New(Config{DataDir: e.dir, PublicURL: "https://dav.example.com"}); err != nil || len(s.regs) != 0 {
		t.Errorf("damaged registrations: %v", err)
	}
	if err := os.WriteFile(key, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{DataDir: e.dir, PublicURL: "https://dav.example.com"}); err == nil {
		t.Error("started with a damaged key")
	}
}

func TestPublicURL(t *testing.T) {
	for _, u := range []string{"", "cloud.example.com", "http://cloud.example.com", "https://cloud.example.com/dav", "https://"} {
		if _, err := New(Config{DataDir: t.TempDir(), PublicURL: u}); err == nil {
			t.Errorf("%q was accepted", u)
		}
	}
}
