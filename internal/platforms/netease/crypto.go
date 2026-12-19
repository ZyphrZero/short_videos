// Package netease implements the NetEase Cloud Music (网易云音乐) parser using pure Go standard library
// MD5 + AES-128-ECB eapi encryption and outputs Unified Video Parsing JSON Format 3.0.
package netease

import (
	"crypto/aes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// eapiProtocolKey is the public wire-framing block cipher key used by the NetEase Cloud Music
// desktop/mobile client eapi protocol specification (not a user credential or service secret).
const (
	eapiProtocolKey   = "e82ckenh8dichen8"
	eapiPartDelimiter = "-36cd479b6b5-"
)

// EncryptEAPI encodes an API path (e.g. "/api/song/enhance/player/url/v1") and compact JSON payload
// into the lowercase hex `params` string expected by NetEase `/eapi/` endpoints.
func EncryptEAPI(apiPath string, payloadJSON []byte) (string, error) {
	if strings.HasPrefix(apiPath, "/eapi/") {
		apiPath = "/api/" + strings.TrimPrefix(apiPath, "/eapi/")
	}
	payloadStr := string(payloadJSON)
	signText := "nobody" + apiPath + "use" + payloadStr + "md5forencrypt"
	sum := md5.Sum([]byte(signText))
	digest := hex.EncodeToString(sum[:])

	plain := apiPath + eapiPartDelimiter + payloadStr + eapiPartDelimiter + digest
	padded := pkcs7Pad([]byte(plain), aes.BlockSize)

	block, err := aes.NewCipher([]byte(eapiProtocolKey))
	if err != nil {
		return "", fmt.Errorf("netease eapi cipher init: %w", err)
	}

	encrypted := make([]byte, len(padded))
	for offset := 0; offset < len(padded); offset += aes.BlockSize {
		block.Encrypt(encrypted[offset:offset+aes.BlockSize], padded[offset:offset+aes.BlockSize])
	}
	return hex.EncodeToString(encrypted), nil
}

// DecryptEAPI reverses EncryptEAPI and validates the embedded MD5 digest.
// It is used by unit tests and offline mock servers to verify request framing integrity.
func DecryptEAPI(paramsHex string) (apiPath string, payloadJSON []byte, err error) {
	cipherBytes, err := hex.DecodeString(strings.TrimSpace(paramsHex))
	if err != nil {
		return "", nil, fmt.Errorf("netease eapi hex decode: %w", err)
	}
	if len(cipherBytes) == 0 || len(cipherBytes)%aes.BlockSize != 0 {
		return "", nil, errors.New("netease eapi ciphertext length is not a positive multiple of AES block size")
	}

	block, err := aes.NewCipher([]byte(eapiProtocolKey))
	if err != nil {
		return "", nil, fmt.Errorf("netease eapi cipher init: %w", err)
	}

	decrypted := make([]byte, len(cipherBytes))
	for offset := 0; offset < len(cipherBytes); offset += aes.BlockSize {
		block.Decrypt(decrypted[offset:offset+aes.BlockSize], cipherBytes[offset:offset+aes.BlockSize])
	}

	plainBytes, err := pkcs7Unpad(decrypted, aes.BlockSize)
	if err != nil {
		return "", nil, err
	}

	parts := strings.Split(string(plainBytes), eapiPartDelimiter)
	if len(parts) != 3 {
		return "", nil, fmt.Errorf("netease eapi expected 3 delimited segments, got %d", len(parts))
	}

	apiPath = parts[0]
	payloadStr := parts[1]
	gotDigest := strings.ToLower(parts[2])

	sum := md5.Sum([]byte("nobody" + apiPath + "use" + payloadStr + "md5forencrypt"))
	wantDigest := hex.EncodeToString(sum[:])
	if gotDigest != wantDigest {
		return "", nil, fmt.Errorf("netease eapi md5 mismatch: got %s, want %s", gotDigest, wantDigest)
	}
	return apiPath, []byte(payloadStr), nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	if padLen == 0 {
		padLen = blockSize
	}
	out := make([]byte, len(data)+padLen)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(padLen)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("pkcs7: invalid padded data length")
	}
	padLen := int(data[len(data)-1])
	if padLen <= 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("pkcs7: invalid padding byte")
	}
	for i := len(data) - padLen; i < len(data); i++ {
		if int(data[i]) != padLen {
			return nil, errors.New("pkcs7: inconsistent padding bytes")
		}
	}
	return data[:len(data)-padLen], nil
}
