package xhsapp

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// sskKeyLen is the only SSK size the app accepts (AccountSskClient rejects
// anything else).
const sskKeyLen = 32

// SSKState mirrors the app's cached `_sid_ssk_v3` entry: a 32-byte per-session
// key agreed with the server during device activation (X25519), handed to the
// native shield library through Native.updateCachedSsk.
//
// When a profile is exported from an activated app install this state is
// copied verbatim; the server never has to redo the handshake. The
// handshake helpers below exist for the (currently blocked) synthetic path.
type SSKState struct {
	SID       string    `json:"sid"`
	KeyB64    string    `json:"key_b64"`
	StateB64  string    `json:"state_b64,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// Validate enforces a present SID and a 32-byte SSK.
func (s *SSKState) Validate() error {
	if s == nil {
		return errors.New("xhsapp: nil ssk state")
	}
	if strings.TrimSpace(s.SID) == "" {
		return errors.New("xhsapp: ssk.sid is required")
	}
	if _, err := s.Key(); err != nil {
		return err
	}
	return nil
}

// Key decodes the raw 32-byte SSK.
func (s *SSKState) Key() ([]byte, error) {
	if s == nil {
		return nil, errors.New("xhsapp: nil ssk state")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s.KeyB64))
	if err != nil {
		return nil, fmt.Errorf("xhsapp: ssk.key_b64 is not valid base64: %w", err)
	}
	if len(key) != sskKeyLen {
		return nil, fmt.Errorf("xhsapp: ssk key must be %d bytes, got %d", sskKeyLen, len(key))
	}
	return key, nil
}

// GenerateClientKeyPair creates the X25519 key pair whose public half is sent
// as `client_public_key_base64` in POST /api/sns/v1/user/activate.
func GenerateClientKeyPair() (*ecdh.PrivateKey, string, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("xhsapp: generate x25519 key: %w", err)
	}
	return priv, base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes()), nil
}

// DeriveSharedSecret computes the raw X25519 shared secret against the
// server's public key (base64, 32 bytes) from the activation handshake.
// Turning that secret into the 32-byte SSK requires the AccountSskClient
// key-derivation/unwrap scheme, which has not been reproduced yet (see
// README.md, "缺口").
func DeriveSharedSecret(priv *ecdh.PrivateKey, serverPublicB64 string) ([]byte, error) {
	if priv == nil {
		return nil, errors.New("xhsapp: nil private key")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(serverPublicB64))
	if err != nil {
		return nil, fmt.Errorf("xhsapp: server public key is not valid base64: %w", err)
	}
	pub, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("xhsapp: invalid server public key: %w", err)
	}
	secret, err := priv.ECDH(pub)
	if err != nil {
		return nil, fmt.Errorf("xhsapp: x25519 ecdh: %w", err)
	}
	return secret, nil
}
