// Package pushtest is a push service and its client for the tests.
package pushtest

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

var b64 = base64.RawURLEncoding

// Client is the receiving end of a subscription.
type Client struct {
	key  *ecdh.PrivateKey
	auth []byte
}

// NewClient makes the keys of a subscription.
func NewClient() *Client {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return &Client{key: key, auth: auth}
}

// PublicKey is the p256dh value.
func (c *Client) PublicKey() string { return b64.EncodeToString(c.key.PublicKey().Bytes()) }

// Auth is the auth secret.
func (c *Client) Auth() string { return b64.EncodeToString(c.auth) }

// Decrypt opens an aes128gcm body (RFC 8291).
func (c *Client) Decrypt(body []byte) (string, error) {
	if len(body) < 86 || body[20] != 65 || binary.BigEndian.Uint32(body[16:20]) < 18 {
		return "", errors.New("bad header")
	}
	salt, serverPub, sealed := body[:16], body[21:86], body[86:]
	pub, err := ecdh.P256().NewPublicKey(serverPub)
	if err != nil {
		return "", err
	}
	shared, err := c.key.ECDH(pub)
	if err != nil {
		return "", err
	}
	derive := func(secret, salt []byte, info string, n int) []byte {
		out, err := hkdf.Key(sha256.New, secret, salt, info, n)
		if err != nil {
			panic(err)
		}
		return out
	}
	ikm := derive(shared, c.auth, "WebPush: info\x00"+string(c.key.PublicKey().Bytes())+string(serverPub), 32)
	block, err := aes.NewCipher(derive(ikm, salt, "Content-Encoding: aes128gcm\x00", 16))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, derive(ikm, salt, "Content-Encoding: nonce\x00", 12), sealed, nil)
	if err != nil {
		return "", err
	}
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		return "", errors.New("bad padding")
	}
	return string(plain[:len(plain)-1]), nil
}

// Message is a request the service got.
type Message struct {
	Path   string
	Header http.Header
	Body   []byte
}

// Service is a push service that records what it gets.
type Service struct {
	*httptest.Server
	Messages chan Message

	mu      sync.Mutex
	answers []int
}

// NewService starts a push service at 127.0.0.1.
func NewService(t *testing.T) *Service {
	s := &Service{Messages: make(chan Message, 100)}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		code := http.StatusCreated
		if len(s.answers) > 0 {
			code, s.answers = s.answers[0], s.answers[1:]
		}
		s.mu.Unlock()
		if code >= 300 && code < 400 {
			w.Header().Set("Location", "/redirected")
		}
		w.WriteHeader(code)
		s.Messages <- Message{r.URL.Path, r.Header, body}
	}))
	t.Cleanup(s.Close)
	return s
}

// Answer sets the status of the next requests; then it is 201 again.
func (s *Service) Answer(codes ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers = codes
}

// Roots trusts the certificate of the service.
func (s *Service) Roots() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(s.Certificate())
	return p
}

// Next waits for a message.
func (s *Service) Next(t *testing.T) Message {
	t.Helper()
	select {
	case m := <-s.Messages:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no push message arrived")
		return Message{}
	}
}

// None checks that nothing arrives for a while.
func (s *Service) None(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case m := <-s.Messages:
		t.Fatalf("unexpected push message to %s", m.Path)
	case <-time.After(wait):
	}
}
