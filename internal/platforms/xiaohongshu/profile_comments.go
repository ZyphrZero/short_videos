package xiaohongshu

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultRedIDCacheTTL  = 30 * time.Minute
	defaultRedIDCacheMax  = 1024
	authorResolveTimeout  = 4 * time.Second
	maxCommentPictureItem = 200
)

var reSafeAuthorUserID = regexp.MustCompile(`^[A-Za-z0-9_-]{4,64}$`)

type cachedRedIDEntry struct {
	redID     string
	expiresAt time.Time
}

type redIDCache struct {
	mu      sync.RWMutex
	ttl     time.Duration
	maxSize int
	entries map[string]cachedRedIDEntry
}

func newRedIDCache(ttl time.Duration, maxSize int) *redIDCache {
	if ttl <= 0 {
		ttl = defaultRedIDCacheTTL
	}
	if maxSize <= 0 {
		maxSize = defaultRedIDCacheMax
	}
	return &redIDCache{
		ttl:     ttl,
		maxSize: maxSize,
		entries: make(map[string]cachedRedIDEntry),
	}
}

func (c *redIDCache) get(userID string) (string, bool) {
	if c == nil || userID == "" {
		return "", false
	}
	now := time.Now()
	c.mu.RLock()
	entry, ok := c.entries[userID]
	c.mu.RUnlock()
	if !ok {
		return "", false
	}
	if now.After(entry.expiresAt) {
		c.mu.Lock()
		if cur, still := c.entries[userID]; still && now.After(cur.expiresAt) {
			delete(c.entries, userID)
		}
		c.mu.Unlock()
		return "", false
	}
	return entry.redID, true
}

func (c *redIDCache) set(userID, redID string) {
	if c == nil || userID == "" || redID == "" {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.entries) >= c.maxSize {
		// First evict expired entries; if still full, evict the entry with the earliest expiry.
		var oldestKey string
		var oldestExp time.Time
		for k, v := range c.entries {
			if now.After(v.expiresAt) {
				delete(c.entries, k)
				continue
			}
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if len(c.entries) >= c.maxSize && oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[userID] = cachedRedIDEntry{
		redID:     redID,
		expiresAt: now.Add(c.ttl),
	}
}

// resolveAuthorRedID optionally fetches the author's public profile page on the matching TLD host
// to resolve their public Xiaohongshu ID (`redId`).
// Security invariants:
//   - Strict `userID` syntax validation and cleaned `/user/profile/<userID>` path;
//   - Whitelists only `xsec_token` and `xsec_source` query parameters;
//   - Verifies final post-redirect URL still lands strictly on `/user/profile/<userID>` (rejects login/captcha redirects);
//   - Strictly reads ONLY `root.user.userPageData` (unwrapping up to 3 Vue Ref layers) or `root.profile.userInfo`,
//     NEVER reading `root.user.userInfo` (which holds the currently logged-in Cookie owner's own account!);
//   - Non-blocking: any error or timeout degrades gracefully without failing note media parsing.
func (p *Parser) resolveAuthorRedID(
	ctx context.Context,
	note *xhsNote,
	canonicalNoteURL string,
	noteXsec xsecPair,
	cookieStore *scopedCookieStore,
) (redID string, status string) {
	if note == nil {
		return "", "unavailable"
	}
	if embedded := firstNonEmpty(note.User.RedID.trim(), note.User.RedID2.trim()); embedded != "" {
		return embedded, "embedded"
	}

	userID := firstNonEmpty(note.User.UserID.trim(), note.User.UserID2.trim())
	if !reSafeAuthorUserID.MatchString(userID) {
		return "", "unavailable"
	}

	if cached, ok := p.redCache.get(userID); ok {
		return cached, "cached"
	}

	host := canonicalWebHostForURL(canonicalNoteURL)
	profileURL := buildSafeAuthorProfileURL(host, userID, note, noteXsec)

	subCtx, cancel := context.WithTimeout(ctx, authorResolveTimeout)
	defer cancel()

	outcome, err := p.fetchHTML(subCtx, profileURL, p.defaultProfileUA(), cookieStore)
	if err != nil || outcome.gate != gateNone || outcome.status < 200 || outcome.status >= 300 || len(outcome.body) == 0 {
		return "", "unavailable"
	}
	if !isExactAuthorProfileLanding(outcome.finalURL, userID) {
		return "", "unavailable"
	}

	stateJSON, ok := extractStateJSONFromHTML(string(outcome.body))
	if !ok {
		return "", "unavailable"
	}
	resolved := parseAuthorRedIDFromState(stateJSON, userID)
	if resolved == "" {
		return "", "unavailable"
	}

	p.redCache.set(userID, resolved)
	return resolved, "resolved"
}

func buildSafeAuthorProfileURL(host, userID string, note *xhsNote, noteXsec xsecPair) string {
	u := &url.URL{
		Scheme: "https",
		Host:   host,
		Path:   "/user/profile/" + userID,
	}
	q := url.Values{}
	authorToken := firstNonEmpty(note.User.XsecToken.trim(), note.User.XsecToken2.trim())
	if authorToken != "" {
		q.Set("xsec_token", authorToken)
		q.Set("xsec_source", "pc_note")
	} else if noteXsec.Token != "" {
		q.Set("xsec_token", noteXsec.Token)
		if noteXsec.Source != "" {
			q.Set("xsec_source", noteXsec.Source)
		}
	}
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func isExactAuthorProfileLanding(finalURL, expectedUserID string) bool {
	u, err := url.Parse(finalURL)
	if err != nil || u == nil {
		return false
	}
	cleanPath := strings.TrimSuffix(u.Path, "/")
	cleanEscaped := strings.TrimSuffix(u.EscapedPath(), "/")
	want := "/user/profile/" + expectedUserID
	return strings.EqualFold(cleanPath, want) && strings.EqualFold(cleanEscaped, want)
}

// parseAuthorRedIDFromState strictly isolates visited-author profile subtrees (`user.userPageData` and `profile.userInfo`)
// and NEVER inspects `user.userInfo` (the logged-in viewer's own account).
func parseAuthorRedIDFromState(sanitizedJSON, expectedUserID string) string {
	dec := json.NewDecoder(strings.NewReader(sanitizedJSON))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil || len(root) == 0 {
		return ""
	}

	// 1. Desktop SSR: `root.user.userPageData` (optionally wrapped in up to 3 Vue 3 Ref `value/_value/_rawValue` layers) -> `basicInfo` / `basic_info`.
	if userNode, ok := root["user"].(map[string]any); ok {
		if pageData, exists := userNode["userPageData"]; exists && pageData != nil {
			unwrapped := unwrapVueRefMap(pageData, 3)
			if len(unwrapped) > 0 {
				var basic map[string]any
				if b, ok := unwrapped["basicInfo"].(map[string]any); ok {
					basic = b
				} else if b, ok := unwrapped["basic_info"].(map[string]any); ok {
					basic = b
				} else {
					basic = unwrapped
				}
				if uid := mapStringField(basic, "userId", "user_id"); uid != "" && !strings.EqualFold(uid, expectedUserID) {
					return ""
				}
				if rid := mapStringField(basic, "redId", "red_id"); rid != "" {
					return rid
				}
			}
		}
	}

	// 2. Mobile SSR: `root.profile.userInfo` (where `redId`, `red_id`, or mobile public `id` holds the public redId).
	if profileNode, ok := root["profile"].(map[string]any); ok {
		if infoRaw, exists := profileNode["userInfo"]; exists && infoRaw != nil {
			info := unwrapVueRefMap(infoRaw, 3)
			if len(info) > 0 {
				if uid := mapStringField(info, "userId", "user_id"); uid != "" && !strings.EqualFold(uid, expectedUserID) {
					return ""
				}
				if rid := mapStringField(info, "redId", "red_id"); rid != "" {
					return rid
				}
				if pubID := mapStringField(info, "id"); pubID != "" && !strings.EqualFold(pubID, expectedUserID) {
					return pubID
				}
			}
		}
	}

	return ""
}

func unwrapVueRefMap(node any, maxLayers int) map[string]any {
	cur, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	for layer := 0; layer < maxLayers; layer++ {
		unwrapped := false
		for _, key := range []string{"_rawValue", "_value", "value"} {
			if inner, ok := cur[key].(map[string]any); ok && len(inner) > 0 {
				// Only unwrap if `cur` doesn't already directly carry `basicInfo` or `redId`.
				if _, hasBasic := cur["basicInfo"]; !hasBasic {
					if _, hasRed := cur["redId"]; !hasRed {
						cur = inner
						unwrapped = true
						break
					}
				}
			}
		}
		if !unwrapped {
			break
		}
	}
	return cur
}

func mapStringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		val, exists := m[k]
		if !exists || val == nil {
			continue
		}
		switch v := val.(type) {
		case string:
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		case json.Number:
			if s := strings.TrimSpace(v.String()); s != "" {
				return s
			}
		}
	}
	return ""
}

// --- SSR Comment Pictures Extraction (6-Fold Filtering, Converged into `extra.media_items`) ---

type xhsCommentContainer struct {
	List     []xhsCommentNode `json:"list"`
	Comments []xhsCommentNode `json:"comments"`
	HasMore  flexBool         `json:"hasMore"`
	HasMore2 flexBool         `json:"has_more"`
}

type xhsCommentNode struct {
	ID          flexString       `json:"id"`
	CommentID   flexString       `json:"commentId"`
	Content     flexString       `json:"content"`
	UserInfo    xhsUser          `json:"userInfo"`
	User        xhsUser          `json:"user"`
	Pictures    []xhsImageItem   `json:"pictures"`
	Images      []xhsImageItem   `json:"images"`
	SubComments []xhsCommentNode `json:"subComments"`
}

func extractCommentMediaItems(commentsRaw json.RawMessage, noteID string, startIdx int, requestedFormat string) ([]UnifiedMediaItem, CommentStatus) {
	status := CommentStatus{
		Requested: true,
		Loaded:    false,
		HasMore:   false,
		Source:    "ssr_initial_state",
	}
	trimmed := bytes.TrimSpace(commentsRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return nil, status
	}

	var nodes []xhsCommentNode
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &nodes); err == nil {
			status.Loaded = true
		}
	} else if trimmed[0] == '{' {
		var container xhsCommentContainer
		if err := json.Unmarshal(trimmed, &container); err == nil {
			if len(container.List) > 0 {
				nodes = container.List
			} else {
				nodes = container.Comments
			}
			status.HasMore = bool(container.HasMore) || bool(container.HasMore2)
			// Mark loaded if the container explicitly carried a `list` / `comments` array (even when empty `[]`).
			var rawKeys map[string]json.RawMessage
			if json.Unmarshal(trimmed, &rawKeys) == nil {
				if _, hasList := rawKeys["list"]; hasList {
					status.Loaded = true
				} else if _, hasCmts := rawKeys["comments"]; hasCmts {
					status.Loaded = true
				}
			}
		}
	}

	if len(nodes) == 0 {
		return nil, status
	}

	var out []UnifiedMediaItem
	seenPicKey := make(map[string]bool)
	idx := startIdx

	var visitComment func(c xhsCommentNode)
	visitComment = func(c xhsCommentNode) {
		if len(out) >= maxCommentPictureItem {
			return
		}
		cid := firstNonEmpty(c.ID.trim(), c.CommentID.trim())
		uInfo := c.UserInfo
		if uInfo.UserID.trim() == "" && uInfo.Nickname.trim() == "" {
			uInfo = c.User
		}
		uid := firstNonEmpty(uInfo.UserID.trim(), uInfo.UserID2.trim())
		uname := firstNonEmpty(uInfo.Nickname.trim(), uInfo.NickName.trim())
		content := c.Content.trim()

		pics := c.Pictures
		if len(pics) == 0 {
			pics = c.Images
		}
		for picIdx, pic := range pics {
			if len(out) >= maxCommentPictureItem {
				return
			}
			// 6-fold comment picture sanitization:
			// (1) non-empty resolved URL/token, (2) trusted XHS/RedNote CDN host,
			// (3) exclude sticker/emoji/expression assets, (4) non-negative dimensions,
			// (5) deduplicate by canonical token/URL, (6) bounded item cap.
			ri := buildResolvedImage(pic, requestedFormat)
			if ri.topURL == "" {
				continue
			}
			if isStickerOrEmojiImage(ri.token, ri.signedURL) {
				continue
			}
			if ri.token == "" && !isTrustedCommentImageURL(ri.signedURL) {
				continue
			}
			dedupKey := firstNonEmpty(ri.token, ri.topURL)
			if seenPicKey[dedupKey] {
				continue
			}
			seenPicKey[dedupKey] = true

			itemID := makeMediaItemID(noteID, "cmt", len(out))
			if cid != "" {
				itemID = firstNonEmpty(noteID, "note") + "_cmt_" + cid + "_" + string(rune('0'+picIdx%10))
				if picIdx >= 10 {
					itemID = makeMediaItemID(noteID+"_cmt_"+cid, "p", picIdx)
				}
			}

			out = append(out, UnifiedMediaItem{
				ID:              itemID,
				Index:           idx,
				Kind:            "comment_image",
				FileID:          ri.token,
				Width:           max(0, ri.width),
				Height:          max(0, ri.height),
				PreviewURL:      ri.previewURL,
				OriginalURL:     ri.origURL,
				ImageCandidates: ri.candidates,
				CommentMeta: &CommentMediaMeta{
					CommentID: cid,
					UserID:    uid,
					UserName:  uname,
					Content:   content,
				},
			})
			idx++
		}

		for _, sub := range c.SubComments {
			visitComment(sub)
		}
	}

	for _, c := range nodes {
		visitComment(c)
	}

	status.PictureCount = len(out)
	return out, status
}

func isStickerOrEmojiImage(token, rawURL string) bool {
	for _, s := range []string{token, rawURL} {
		lower := strings.TrimLeft(strings.ToLower(strings.TrimSpace(s)), "/")
		if strings.HasPrefix(lower, "expression/") ||
			strings.Contains(lower, "/expression/") ||
			strings.HasPrefix(lower, "emoji/") ||
			strings.Contains(lower, "/emoji/") ||
			strings.Contains(lower, "picasso-static") ||
			strings.Contains(lower, "fe-platform") {
			return true
		}
	}
	return false
}

func isTrustedCommentImageURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	return isXHSImageCDNHost(strings.ToLower(u.Hostname()))
}
