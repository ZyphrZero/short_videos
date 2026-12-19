package doubao

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"html"
	"net/url"
	"regexp"
	"strings"
)

// QAABSaltHex is the fixed 64-byte protocol salt used by Doubao's fplay qAAB stream URL encryption.
const QAABSaltHex = "4dd4c2e6b83162090e52b3c7a6733ba41cb2462b829ab58a196b39db57177524f49baf7f08e8d68d26a72e37c1a95a2f1f05a51892aef2949732b62a38aadd58"

var (
	tosBucketPrefixRe = regexp.MustCompile(`(?i)/tos-cn-[^/]+/`)
	previewSuffixRe   = regexp.MustCompile(`(?i)preview(\.[a-z0-9]+)$`)
	rcGenImageURIRe   = regexp.MustCompile(`(?i)(?:^|/)((?:[^/?#"'<]+/)?rc_gen_image/[^~?#"'<]+)`)
	trailingJunkRe    = regexp.MustCompile(`[,;\])}"']+$`)
)

// ModifyFallbackAPIParams rewrites Doubao fallback_api query parameters to force watermark-free original quality
// (`force_fids=original&logo_type=unwatermarked&codec_type=8&channel=no`) while preserving the order and encoding
// of all other signed query parameters.
func ModifyFallbackAPIParams(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if !hasHTTPPrefix(rawURL) {
		return rawURL
	}

	base := rawURL
	fragment := ""
	if hashIdx := strings.IndexByte(rawURL, '#'); hashIdx >= 0 {
		base = rawURL[:hashIdx]
		fragment = rawURL[hashIdx:]
	}

	overrides := [][2]string{
		{"force_fids", "original"},
		{"logo_type", "unwatermarked"},
		{"codec_type", "8"},
		{"channel", "no"},
	}
	overrideMap := map[string]string{
		"force_fids": "original",
		"logo_type":  "unwatermarked",
		"codec_type": "8",
		"channel":    "no",
	}

	qIdx := strings.IndexByte(base, '?')
	if qIdx < 0 {
		return base + "?force_fids=original&logo_type=unwatermarked&codec_type=8&channel=no" + fragment
	}

	prefix := base[:qIdx]
	rawQuery := base[qIdx+1:]
	seen := make(map[string]bool, 4)
	var parts []string

	if rawQuery != "" {
		for _, pair := range strings.Split(rawQuery, "&") {
			if pair == "" {
				continue
			}
			key := pair
			if eq := strings.IndexByte(pair, '='); eq >= 0 {
				key = pair[:eq]
			}
			if decoded, err := url.QueryUnescape(key); err == nil {
				key = decoded
			}
			lowerKey := strings.ToLower(key)
			if newVal, ok := overrideMap[lowerKey]; ok {
				if !seen[lowerKey] {
					parts = append(parts, lowerKey+"="+newVal)
					seen[lowerKey] = true
				}
				continue
			}
			parts = append(parts, pair)
		}
	}

	for _, kv := range overrides {
		if !seen[kv[0]] {
			parts = append(parts, kv[0]+"="+kv[1])
		}
	}

	return prefix + "?" + strings.Join(parts, "&") + fragment
}

// DecodeMainURL decodes an fplay `main_url` / `play_url` value, supporting direct HTTP(S) URLs,
// plain base64-encoded URLs, and AES-128-CBC `qAAB` encrypted tokens paired with `keySeed`.
func DecodeMainURL(token, keySeed string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	if hasHTTPPrefix(token) {
		return toHTTPS(token)
	}
	if raw := Base64DecodeLoose(token); len(raw) > 0 {
		if plain := asciiHTTPURLFromBytes(raw); plain != "" {
			return toHTTPS(plain)
		}
	}
	if strings.HasPrefix(token, "qAAB") && strings.TrimSpace(keySeed) != "" {
		if decrypted := DecodeQAABToken(token, keySeed); decrypted != "" {
			return toHTTPS(decrypted)
		}
	}
	return ""
}

// DecodeQAABToken decrypts a Doubao `qAAB` token using SHA-512 key derivation + AES-128-CBC.
func DecodeQAABToken(token, keySeed string) string {
	data := Base64DecodeLoose(token)
	seed := Base64DecodeLoose(keySeed)
	if len(data) == 0 || len(seed) == 0 {
		return ""
	}
	salt, err := hex.DecodeString(QAABSaltHex)
	if err != nil || len(salt) == 0 {
		return ""
	}

	seedPrefix := seed
	if len(seedPrefix) > 32 {
		seedPrefix = seedPrefix[:32]
	}
	d1 := sha512.Sum512(seedPrefix)

	h2 := sha512.New()
	h2.Write(d1[:])
	h2.Write(salt)
	d2 := h2.Sum(nil) // 64 bytes

	key := d2[0:16]
	iv := d2[16:32]

	type decryptAttempt struct {
		payload []byte
		key     []byte
		iv      []byte
	}
	var attempts []decryptAttempt

	if len(data) >= 4 && bytes.Equal(data[:4], []byte{0xA8, 0x00, 0x01, 0x00}) {
		attempts = append(attempts,
			decryptAttempt{payload: data[4:], key: key, iv: iv},
			decryptAttempt{payload: data[4:], key: iv, iv: key},
		)
		if len(data) > 36 {
			attempts = append(attempts,
				decryptAttempt{payload: data[36:], key: key, iv: data[20:36]},
				decryptAttempt{payload: data[36:], key: key, iv: iv},
			)
		}
	} else {
		attempts = append(attempts, decryptAttempt{payload: data, key: key, iv: iv})
	}

	for _, att := range attempts {
		if u := decryptAESCBCURL(att.payload, att.key, att.iv); u != "" {
			return u
		}
	}
	return ""
}

func decryptAESCBCURL(payload, key, iv []byte) string {
	if len(payload) == 0 || len(payload)%aes.BlockSize != 0 || len(key) != 16 || len(iv) != 16 {
		return ""
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return ""
	}
	plain := make([]byte, len(payload))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, payload)

	// Prefer PKCS#7 stripped plaintext first so valid control-byte paddings (e.g. 0x09/0x0A/0x0D) are removed cleanly.
	if stripped, ok := stripPKCS7Strict(plain); ok {
		if u := asciiHTTPURLFromBytes(stripped); u != "" {
			return u
		}
	}
	if u := asciiHTTPURLFromBytes(plain); u != "" {
		return u
	}
	return ""
}

func stripPKCS7Strict(b []byte) ([]byte, bool) {
	n := len(b)
	if n == 0 {
		return nil, false
	}
	pad := int(b[n-1])
	if pad < 1 || pad > aes.BlockSize || pad > n {
		return nil, false
	}
	for i := n - pad; i < n; i++ {
		if int(b[i]) != pad {
			return nil, false
		}
	}
	return b[:n-pad], true
}

func asciiHTTPURLFromBytes(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	for _, ch := range b {
		if ch != 9 && ch != 10 && ch != 13 && (ch < 32 || ch > 126) {
			return ""
		}
	}
	s := strings.TrimSpace(string(b))
	if !hasHTTPPrefix(s) {
		return ""
	}
	if parsed, err := url.Parse(s); err != nil || parsed.Hostname() == "" {
		return ""
	}
	return s
}

// Base64DecodeLoose decodes standard, URL-safe, unpadded, or obfuscated (`$`, `@`, `#`) base64 strings.
func Base64DecodeLoose(text string) []byte {
	input := strings.TrimSpace(text)
	if input == "" {
		return nil
	}

	r1 := strings.NewReplacer("$", "_", "@", "/", "#", ".")
	r2 := strings.NewReplacer("$", "+", "@", "/", "#", "=")
	variants := []string{
		input,
		r1.Replace(input),
		r2.Replace(input),
	}

	seen := make(map[string]bool, len(variants))
	stdReplacer := strings.NewReplacer("-", "+", "_", "/")
	for _, cand := range variants {
		if cand == "" || seen[cand] {
			continue
		}
		seen[cand] = true

		norm := stdReplacer.Replace(cand)
		if rem := len(norm) % 4; rem != 0 {
			norm += strings.Repeat("=", 4-rem)
		}
		if decoded, err := base64.StdEncoding.DecodeString(norm); err == nil && len(decoded) > 0 {
			return decoded
		}
	}
	return nil
}

// IsWatermarkedVideoURL strictly checks whether a video URL carries any Doubao watermark stream markers.
// Empty URLs are treated as unusable/watermarked (returns true) so callers never emit empty or watermarked streams.
func IsWatermarkedVideoURL(rawURL string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return true
	}
	lower := strings.ToLower(rawURL)
	for _, marker := range []string{
		"video_gen_watermark",
		"watermark_dyn",
		"watermark_v_sec",
		"watermark_1_5",
		"watermark_1_6",
		"logo_type=video_gen_watermark",
		"lr=video_gen_watermark",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}

	if qIdx := strings.IndexByte(rawURL, '?'); qIdx >= 0 {
		query := rawURL[qIdx+1:]
		if hashIdx := strings.IndexByte(query, '#'); hashIdx >= 0 {
			query = query[:hashIdx]
		}
		for _, pair := range strings.Split(query, "&") {
			eq := strings.IndexByte(pair, '=')
			if eq <= 0 {
				continue
			}
			k := strings.ToLower(pair[:eq])
			if k != "lr" && k != "logo_type" {
				continue
			}
			v := pair[eq+1:]
			if unescaped, err := url.QueryUnescape(v); err == nil {
				v = unescaped
			}
			v = strings.ToLower(strings.TrimSpace(v))
			if v != "" && v != "unwatermarked" && strings.Contains(v, "watermark") {
				return true
			}
		}
	}
	return false
}

// SanitizeVideoURL strips watermark-triggering query parameters (`lr`, `logo_type`, `download`)
// while preserving the exact order and raw percent-encoding of all remaining signed CDN query parameters.
func SanitizeVideoURL(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}

	base := rawURL
	fragment := ""
	if hashIdx := strings.IndexByte(rawURL, '#'); hashIdx >= 0 {
		base = rawURL[:hashIdx]
		fragment = rawURL[hashIdx:]
	}

	qIdx := strings.IndexByte(base, '?')
	if qIdx < 0 {
		return rawURL
	}

	prefix := base[:qIdx]
	rawQuery := base[qIdx+1:]
	if rawQuery == "" {
		return prefix + fragment
	}

	parts := strings.Split(rawQuery, "&")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		key := part
		if eq := strings.IndexByte(part, '='); eq >= 0 {
			key = part[:eq]
		}
		if unescaped, err := url.QueryUnescape(key); err == nil {
			key = unescaped
		}
		switch strings.ToLower(key) {
		case "lr", "logo_type", "download":
			continue
		default:
			kept = append(kept, part)
		}
	}

	if len(kept) == 0 {
		return prefix + fragment
	}
	return prefix + "?" + strings.Join(kept, "&") + fragment
}

// cleanMediaURL unescapes HTML entities / JSON slashes and trims trailing punctuation.
func cleanMediaURL(raw string) string {
	if raw == "" {
		return ""
	}
	s := html.UnescapeString(raw)
	s = strings.ReplaceAll(s, `\/`, "/")
	s = strings.ReplaceAll(s, `\u0026`, "&")
	s = strings.ReplaceAll(s, `\u002f`, "/")
	s = strings.ReplaceAll(s, `\u002F`, "/")
	s = strings.TrimSpace(s)
	s = trailingJunkRe.ReplaceAllString(s, "")
	return toHTTPS(s)
}

// isArtworkImageURL filters out UI icons, static web assets, and user avatars so only generated/shared artwork remains.
func isArtworkImageURL(raw string) bool {
	val := cleanMediaURL(raw)
	if !hasHTTPPrefix(val) {
		return false
	}
	lower := strings.ToLower(val)
	for _, blocked := range []string{
		"bytednsdoc.com",
		"lf-flow-web-cdn.doubao.com",
		"flow-web-cdn",
		"/obj/eden-cn/",
		"/user-avatar/",
		"/filebiztype.",
		"/favicon/",
		"/ai_website/",
	} {
		if strings.Contains(lower, blocked) {
			return false
		}
	}
	return true
}

func extractRCGenImageURI(value string) string {
	text := cleanMediaURL(value)
	if text == "" {
		return ""
	}
	pathPart := text
	if hasHTTPPrefix(text) {
		if u, err := url.Parse(text); err == nil && u.Path != "" {
			pathPart = strings.TrimLeft(u.Path, "/")
		}
	} else {
		pathPart = strings.TrimLeft(text, "/")
	}
	if tilde := strings.IndexByte(pathPart, '~'); tilde >= 0 {
		pathPart = pathPart[:tilde]
	}
	if m := rcGenImageURIRe.FindStringSubmatch(pathPart); len(m) == 2 {
		return m[1]
	}
	return ""
}

func imageURLIdentity(raw string) string {
	pathname := raw
	if u, err := url.Parse(raw); err == nil && u.Path != "" {
		if unescaped, uErr := url.PathUnescape(u.Path); uErr == nil {
			pathname = unescaped
		} else {
			pathname = u.Path
		}
	} else if qIdx := strings.IndexByte(raw, '?'); qIdx >= 0 {
		pathname = raw[:qIdx]
	}

	if tilde := strings.IndexByte(pathname, '~'); tilde >= 0 {
		pathname = pathname[:tilde]
	}
	if loc := tosBucketPrefixRe.FindStringIndex(pathname); loc != nil {
		pathname = pathname[loc[1]:]
	}
	pathname = strings.TrimLeft(pathname, "/")
	pathname = previewSuffixRe.ReplaceAllString(pathname, "$1")
	return strings.ToLower(pathname)
}

func scoreImageURL(raw string) int {
	tpl := ""
	if tilde := strings.IndexByte(raw, '~'); tilde >= 0 {
		after := raw[tilde+1:]
		if q := strings.IndexByte(after, '?'); q >= 0 {
			after = after[:q]
		}
		tpl = strings.ToLower(after)
	}

	var score int
	switch {
	case tpl == "" || strings.Contains(tpl, "noop"):
		score = 100
	case strings.Contains(tpl, "_raw") || strings.Contains(tpl, "image_raw"):
		score = 100
	case strings.Contains(tpl, "dld"):
		score = 80
	case strings.Contains(tpl, "image_pre"):
		score = 65
	case strings.Contains(tpl, "preview_resize"):
		score = 55
	case strings.Contains(tpl, "image"):
		score = 70
	case strings.Contains(tpl, "downsize"):
		score = 35
	default:
		score = 40
	}

	if strings.Contains(tpl, "watermark") {
		score -= 15
	}
	if strings.Contains(tpl, "hcg") {
		score -= 5
	}
	return score
}

type imageSlot struct {
	index int
	score int
}

func addPreferredImageURL(raw string, images *[]string, state map[string]imageSlot) bool {
	cleaned := cleanMediaURL(raw)
	if !isArtworkImageURL(cleaned) {
		return false
	}
	identity := imageURLIdentity(cleaned)
	if identity == "" {
		identity = cleaned
	}
	score := scoreImageURL(cleaned)
	if existing, ok := state[identity]; !ok {
		state[identity] = imageSlot{index: len(*images), score: score}
		*images = append(*images, cleaned)
	} else if score > existing.score {
		existing.score = score
		state[identity] = existing
		(*images)[existing.index] = cleaned
	}
	return true
}

func hasHTTPPrefix(s string) bool {
	return len(s) >= 8 && (strings.EqualFold(s[:7], "http://") || strings.EqualFold(s[:8], "https://"))
}
