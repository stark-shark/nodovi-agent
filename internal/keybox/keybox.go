// Package keybox holds this machine's key pair for provider-key delivery and
// the provider keys the organization assigned to it.
//
// The dashboard encrypts each assigned key to this machine's public key
// ("x1" envelopes, below). The relay passes envelopes along but can't open
// them; only the private key, which never leaves this machine, can.
//
// Envelope format, mirrored in web/lib/node-seal.ts:
//
//	x1.<ephemeral X25519 public key>.<12-byte nonce>.<AES-256-GCM ciphertext+tag>
//
// all base64url without padding. The AES key is
// HKDF-SHA256(ikm = X25519(ephemeral, machine), salt = ephemeral pub || machine pub,
// info = "nodovi provider key x1"), and the additional data is
// "nodovi-pk|x1|<node id>|<key id>", so an envelope only opens for the
// machine and key it was made for.
package keybox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

const info = "nodovi provider key x1"

var b64 = base64.RawURLEncoding

// NewPrivateKey returns a fresh X25519 private key, base64url encoded.
func NewPrivateKey() (string, error) {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	return b64.EncodeToString(k.Bytes()), nil
}

// ParsePrivateKey decodes a key made by NewPrivateKey.
func ParsePrivateKey(s string) (*ecdh.PrivateKey, error) {
	b, err := b64.DecodeString(s)
	if err != nil || len(b) != 32 {
		return nil, errors.New("invalid machine key")
	}
	return ecdh.X25519().NewPrivateKey(b)
}

// PublicKey is the base64url public half, sent to Nodovi.
func PublicKey(k *ecdh.PrivateKey) string { return b64.EncodeToString(k.PublicKey().Bytes()) }

func aad(nodeID, keyID string) []byte { return []byte("nodovi-pk|x1|" + nodeID + "|" + keyID) }

func aesKey(shared, ephPub, nodePub []byte) ([]byte, error) {
	salt := append(append([]byte{}, ephPub...), nodePub...)
	return hkdf.Key(sha256.New, shared, salt, info, 32)
}

// Open decrypts an envelope made for this machine and key.
func Open(k *ecdh.PrivateKey, nodeID, keyID, envelope string) (string, error) {
	parts := strings.Split(envelope, ".")
	if len(parts) != 4 || parts[0] != "x1" {
		return "", errors.New("unknown envelope format")
	}
	ephB, err1 := b64.DecodeString(parts[1])
	nonce, err2 := b64.DecodeString(parts[2])
	ct, err3 := b64.DecodeString(parts[3])
	if err := errors.Join(err1, err2, err3); err != nil || len(nonce) != 12 {
		return "", errors.New("malformed envelope")
	}
	eph, err := ecdh.X25519().NewPublicKey(ephB)
	if err != nil {
		return "", errors.New("malformed envelope")
	}
	shared, err := k.ECDH(eph)
	if err != nil {
		return "", errors.New("malformed envelope")
	}
	key, err := aesKey(shared, ephB, k.PublicKey().Bytes())
	if err != nil {
		return "", err
	}
	blk, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(blk)
	pt, err := gcm.Open(nil, nonce, ct, aad(nodeID, keyID))
	if err != nil {
		return "", errors.New("envelope didn't open with this machine's key")
	}
	return string(pt), nil
}

// Seal encrypts plaintext to a machine public key (tests, and parity with
// the dashboard's implementation).
func Seal(nodePubB64, nodeID, keyID, plaintext string) (string, error) {
	nodePubB, err := b64.DecodeString(nodePubB64)
	if err != nil {
		return "", err
	}
	nodePub, err := ecdh.X25519().NewPublicKey(nodePubB)
	if err != nil {
		return "", err
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	shared, err := eph.ECDH(nodePub)
	if err != nil {
		return "", err
	}
	ephB := eph.PublicKey().Bytes()
	key, err := aesKey(shared, ephB, nodePubB)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	blk, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(blk)
	ct := gcm.Seal(nil, nonce, []byte(plaintext), aad(nodeID, keyID))
	return "x1." + b64.EncodeToString(ephB) + "." + b64.EncodeToString(nonce) + "." + b64.EncodeToString(ct), nil
}

// Key is a provider key delivered to this machine.
type Key struct {
	ID       string
	Provider string // anthropic, openai, openrouter, ...
	Label    string
	BaseURL  string
	secret   string
}

// Secret returns the key itself. Never log it.
func (k Key) Secret() string { return k.secret }

// String keeps the secret out of fmt and logs.
func (k Key) String() string {
	return fmt.Sprintf("%s/%s (…%s)", k.Provider, k.Label, last4(k.secret))
}

func last4(s string) string {
	if len(s) <= 4 {
		return ""
	}
	return s[len(s)-4:]
}

// Store holds delivered keys in memory only.
type Store struct {
	mu   sync.RWMutex
	keys []Key
	set  bool // a delivery has arrived
}

// Default is the process-wide store the relay client fills and bots read.
var Default = &Store{}

// Replace swaps in a full delivery (keys no longer assigned disappear).
func (s *Store) Replace(keys []Key) {
	cp := append([]Key(nil), keys...)
	s.mu.Lock()
	s.keys, s.set = cp, true
	s.mu.Unlock()
}

// ErrAmbiguous means a label matches keys of more than one provider.
var ErrAmbiguous = errors.New("ambiguous key label")

// Find looks a key up by "<provider>/<label>" or by its label alone, among
// providers usable() accepts. A bare label matching several providers' keys
// is ErrAmbiguous (name it as "<provider>/<label>").
func (s *Store) Find(ref string, usable func(provider string) bool) (Key, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if p, l, ok := strings.Cut(ref, "/"); ok {
		for _, k := range s.keys {
			if k.Provider == p && k.Label == l {
				return k, nil
			}
		}
	}
	var found []Key
	for _, k := range s.keys {
		if k.Label == ref && (usable == nil || usable(k.Provider)) {
			found = append(found, k)
		}
	}
	switch len(found) {
	case 0:
		return Key{}, ErrNotFound
	case 1:
		return found[0], nil
	default:
		return Key{}, ErrAmbiguous
	}
}

// ErrNotFound means no delivered key matches.
var ErrNotFound = errors.New("no such key on this machine")

// Lookup finds a key by "<provider>/<label>" or an unambiguous label.
func (s *Store) Lookup(ref string) (Key, bool) {
	k, err := s.Find(ref, nil)
	return k, err == nil
}

// Labels lists delivered keys as "<provider>/<label>" (no secrets).
func (s *Store) Labels() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.keys))
	for _, k := range s.keys {
		out = append(out, k.Provider+"/"+k.Label)
	}
	sort.Strings(out)
	return out
}

// Received reports whether any delivery has arrived since start.
func (s *Store) Received() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.set
}

// NewKey builds a Key (used by the relay client after Open).
func NewKey(id, provider, label, baseURL, secret string) Key {
	return Key{ID: id, Provider: provider, Label: label, BaseURL: baseURL, secret: secret}
}
