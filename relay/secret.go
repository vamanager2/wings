package relay

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// sealer encrypts relay credentials at rest with a key derived from the node's identity
// key, so a copied relay.json is useless without identity.key.
type sealer struct{ aead cipher.AEAD }

func newSealer(identity ed25519.PrivateKey) (*sealer, error) {
	if len(identity) != ed25519.PrivateKeySize {
		return nil, errors.New("relay: invalid node identity key")
	}
	h := sha256.New()
	h.Write([]byte("vamanager2 relay secrets v1\x00"))
	h.Write(identity.Seed())
	block, err := aes.NewCipher(h.Sum(nil))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &sealer{aead: aead}, nil
}

func (s *sealer) seal(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(s.aead.Seal(nonce, nonce, []byte(plain), nil)), nil
}

func (s *sealer) open(sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < s.aead.NonceSize() {
		return "", errors.New("relay: stored secret is corrupt")
	}
	plain, err := s.aead.Open(nil, raw[:s.aead.NonceSize()], raw[s.aead.NonceSize():], nil)
	if err != nil {
		return "", errors.New("relay: stored secret cannot be decrypted (was identity.key replaced?)")
	}
	return string(plain), nil
}
