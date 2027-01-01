package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

// Web Push needs message encryption (RFC 8291 over RFC 8188) and VAPID (RFC
// 8292). Both are a few lines over the standard library.

var b64 = base64.RawURLEncoding

// decodeB64 accepts base64url with or without padding.
func decodeB64(s string) ([]byte, error) {
	return b64.DecodeString(strings.TrimRight(strings.TrimSpace(s), "="))
}

const recordSize = 4096

// encrypt returns the aes128gcm body of a push message for one subscription.
func encrypt(plain []byte, client *ecdh.PublicKey, auth []byte) ([]byte, error) {
	ephemeral, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return encryptWith(plain, client, auth, ephemeral, salt)
}

func encryptWith(plain []byte, client *ecdh.PublicKey, auth []byte, server *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	// One record: its content, the delimiter byte and the 16 byte tag.
	if len(plain)+1+16 > recordSize {
		return nil, errors.New("push: message too long")
	}
	shared, err := server.ECDH(client)
	if err != nil {
		return nil, err
	}
	serverPub := server.PublicKey().Bytes()

	prkKey, err := hkdf.Extract(sha256.New, shared, auth)
	if err != nil {
		return nil, err
	}
	ikm, err := hkdf.Expand(sha256.New, prkKey, "WebPush: info\x00"+string(client.Bytes())+string(serverPub), 32)
	if err != nil {
		return nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	out := append([]byte{}, salt...)
	out = binary.BigEndian.AppendUint32(out, recordSize)
	out = append(out, byte(len(serverPub)))
	out = append(out, serverPub...)
	record := append(append([]byte{}, plain...), 2) // 2 marks the last record
	return gcm.Seal(out, nonce, record, nil), nil
}

// vapidAuthorization signs the Authorization header for one push service.
func vapidAuthorization(key *ecdsa.PrivateKey, publicKey string, endpoint *url.URL, contact string, now time.Time) (string, error) {
	claims, err := json.Marshal(map[string]any{
		"aud": endpoint.Scheme + "://" + strings.TrimSuffix(endpoint.Host, ":443"),
		"exp": now.Add(12 * time.Hour).Unix(), // RFC 8292 allows 24 hours
		"sub": contact,
	})
	if err != nil {
		return "", err
	}
	token := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64.EncodeToString(claims)
	digest := sha256.Sum256([]byte(token))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return "vapid t=" + token + "." + b64.EncodeToString(sig) + ", k=" + publicKey, nil
}
