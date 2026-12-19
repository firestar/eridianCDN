package certs

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"sync"

	apiv1 "meridian/api/v1"
)

// KeyLabel is the CA-derived key label for TLS private keys at rest
// (enroll.CA.DeriveKey).
const KeyLabel = "tls private keys v1"

// sealer encrypts private keys at rest (AES-256-GCM, AAD = record ID).
// The 32-byte key comes from Options.Key, resolved on first use (the
// cluster CA loads after the store opens).
type sealer struct {
	key  func() ([]byte, error)
	once sync.Mutex
	aead cipher.AEAD
}

func (s *sealer) get() (cipher.AEAD, error) {
	s.once.Lock()
	defer s.once.Unlock()
	if s.aead != nil {
		return s.aead, nil
	}
	if s.key == nil {
		return nil, apiv1.NewError(apiv1.CodeUnavailable, "certificate key encryption is not configured")
	}
	k, err := s.key()
	if err != nil {
		return nil, err
	}
	if len(k) != 32 {
		return nil, apiv1.NewError(apiv1.CodeInternal, "certificate key encryption needs a 32-byte key")
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	if s.aead, err = cipher.NewGCM(block); err != nil {
		return nil, err
	}
	return s.aead, nil
}

func (s *sealer) seal(plain []byte, aad string) ([]byte, error) {
	a, err := s.get()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return a.Seal(nonce, nonce, plain, []byte(aad)), nil
}

func (s *sealer) open(ct []byte, aad string) ([]byte, error) {
	a, err := s.get()
	if err != nil {
		return nil, err
	}
	if len(ct) < a.NonceSize() {
		return nil, errors.New("sealed key too short")
	}
	return a.Open(nil, ct[:a.NonceSize()], ct[a.NonceSize():], []byte(aad))
}
