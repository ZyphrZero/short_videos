package xhsapp

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProfileValidate(t *testing.T) {
	if err := testProfile().Validate(); err != nil {
		t.Fatalf("valid profile rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Profile)
	}{
		{"missing device id", func(p *Profile) { p.DeviceID = "" }},
		{"missing build", func(p *Profile) { p.Build = "" }},
		{"no cookies", func(p *Profile) { p.Cookies = nil }},
		{"web cookie only", func(p *Profile) { p.Cookies = map[string]string{"web_session": "x"} }},
		{"bad ssk length", func(p *Profile) {
			p.SSK = &SSKState{SID: "sid-1", KeyB64: base64.StdEncoding.EncodeToString([]byte("short"))}
		}},
		{"ssk without sid", func(p *Profile) {
			p.SSK = &SSKState{KeyB64: base64.StdEncoding.EncodeToString(make([]byte, sskKeyLen))}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := testProfile()
			tc.mutate(p)
			if err := p.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	var nilProfile *Profile
	if err := nilProfile.Validate(); err == nil {
		t.Fatal("expected error for nil profile")
	}
}

func TestProfileCookieHeaderSorted(t *testing.T) {
	p := testProfile()
	p.Cookies = map[string]string{"sid_tt": "3", "a1": "1", "sessionid": "2", "empty": "  "}
	if got, want := p.CookieHeader(), "a1=1; sessionid=2; sid_tt=3"; got != want {
		t.Fatalf("CookieHeader = %q, want %q", got, want)
	}
}

func TestProfileRedacted(t *testing.T) {
	p := testProfile()
	p.HMAC = "secret-hmac"
	p.Tiny = map[string]string{"token": "tiny-token"}
	p.SSK = &SSKState{SID: "sid-1", KeyB64: base64.StdEncoding.EncodeToString(make([]byte, sskKeyLen)), StateB64: "state-secret"}

	r := p.Redacted()
	if r.Cookies["sessionid"] != "***" || r.HMAC != "***" || r.Tiny["token"] != "***" {
		t.Fatalf("secrets not redacted: %+v", r)
	}
	if r.SSK == nil || r.SSK.KeyB64 != "***" || r.SSK.StateB64 != "***" || r.SSK.SID != "sid-1" {
		t.Fatalf("ssk redaction = %+v", r.SSK)
	}
	if p.Cookies["sessionid"] != "sid-value" || p.HMAC != "secret-hmac" || p.SSK.KeyB64 == "***" {
		t.Fatal("Redacted must not mutate the original profile")
	}
}

func TestLoadProfile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "profile.json")
	raw, err := json.Marshal(testProfile())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(good, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadProfile(good)
	if err != nil {
		t.Fatalf("LoadProfile: %v", err)
	}
	if p.DeviceID != "11111111-2222-4333-8444-555555555555" {
		t.Fatalf("device id = %q", p.DeviceID)
	}

	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"device_id":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProfile(bad); err == nil {
		t.Fatal("expected validation error for incomplete profile")
	}
	if _, err := LoadProfile(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestProfileExpired(t *testing.T) {
	p := testProfile()
	now := time.Now()
	if p.Expired(now) {
		t.Fatal("zero ExpiresAt must never be expired")
	}
	p.ExpiresAt = now.Add(-time.Minute)
	if !p.Expired(now) {
		t.Fatal("expected expired profile")
	}
}

func TestGenerateClientKeyPairAndDeriveSharedSecret(t *testing.T) {
	clientPriv, clientPubB64, err := GenerateClientKeyPair()
	if err != nil {
		t.Fatalf("GenerateClientKeyPair: %v", err)
	}
	clientPubRaw, err := base64.StdEncoding.DecodeString(clientPubB64)
	if err != nil || len(clientPubRaw) != 32 {
		t.Fatalf("client public key = %q (len %d, err %v)", clientPubB64, len(clientPubRaw), err)
	}

	serverPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverPubB64 := base64.StdEncoding.EncodeToString(serverPriv.PublicKey().Bytes())

	clientSecret, err := DeriveSharedSecret(clientPriv, serverPubB64)
	if err != nil {
		t.Fatalf("DeriveSharedSecret: %v", err)
	}
	clientPub, err := ecdh.X25519().NewPublicKey(clientPubRaw)
	if err != nil {
		t.Fatal(err)
	}
	serverSecret, err := serverPriv.ECDH(clientPub)
	if err != nil {
		t.Fatal(err)
	}
	if len(clientSecret) != 32 || string(clientSecret) != string(serverSecret) {
		t.Fatalf("shared secrets differ: client=%x server=%x", clientSecret, serverSecret)
	}
	if _, err := DeriveSharedSecret(clientPriv, "not-base64!"); err == nil {
		t.Fatal("expected error for invalid server public key")
	}
}
