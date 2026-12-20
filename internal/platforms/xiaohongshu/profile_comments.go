package xiaohongshu

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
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

// --- Comment Images, Comment Live Photos & Comment Videos Extraction ---
// (6-Fold Security Filtering, Converged into `extra.media_items`)

type xhsCommentContainer struct {
	Code               *flexInt64           `json:"code"`
	Success            *flexBool            `json:"success"`
	List               []xhsCommentNode     `json:"list"`
	Comments           []xhsCommentNode     `json:"comments"`
	HasMore            *flexBool            `json:"hasMore"`
	HasMore2           *flexBool            `json:"has_more"`
	FirstRequestFinish *flexBool            `json:"firstRequestFinish"`
	FirstReqFinish2    *flexBool            `json:"first_request_finish"`
	RootCommentID      flexString           `json:"rootCommentId"`
	RootCommentID2     flexString           `json:"root_comment_id"`
	Data               *xhsCommentContainer `json:"data"`
}

type xhsCommentVideoCover struct {
	URL         flexString `json:"url"`
	OriginURL   flexString `json:"originUrl"`
	OriginURL2  flexString `json:"origin_url"`
	URLDefault  flexString `json:"urlDefault"`
	URLDefault2 flexString `json:"url_default"`
	URLPre      flexString `json:"urlPre"`
	URLPre2     flexString `json:"url_pre"`
	FileID      flexString `json:"fileId"`
	FileID2     flexString `json:"file_id"`
	TraceID     flexString `json:"traceId"`
	TraceID2    flexString `json:"trace_id"`
	Width       flexInt64  `json:"width"`
	Height      flexInt64  `json:"height"`
}

type xhsCommentVideo struct {
	VideoID    flexString            `json:"videoId"`
	VideoID2   flexString            `json:"video_id"`
	URL        flexString            `json:"url"`
	MasterURL  flexString            `json:"masterUrl"`
	MasterURL2 flexString            `json:"master_url"`
	Thumbnail  flexString            `json:"thumbnail"`
	Duration   flexFloat64           `json:"duration"`
	Width      flexInt64             `json:"width"`
	Height     flexInt64             `json:"height"`
	LivePhoto  xhsLivePhotoField     `json:"livePhoto"`
	LivePhoto2 xhsLivePhotoField     `json:"live_photo"`
	Cover      *xhsCommentVideoCover `json:"cover"`
	Stream     *xhsStreamMap         `json:"stream"`
	VideoInfo  json.RawMessage       `json:"videoInfo"`
	VideoInfo2 json.RawMessage       `json:"video_info"`
}

type xhsCommentNode struct {
	ID                 flexString        `json:"id"`
	CommentID          flexString        `json:"commentId"`
	CommentID2         flexString        `json:"comment_id"`
	NoteID             flexString        `json:"noteId"`
	NoteID2            flexString        `json:"note_id"`
	Invalid            flexBool          `json:"invalid"`
	Content            flexString        `json:"content"`
	LikeCount          flexString        `json:"likeCount"`
	LikeCount2         flexString        `json:"like_count"`
	LikeViewCount      flexString        `json:"likeViewCount"`
	LikeViewCount2     flexString        `json:"like_view_count"`
	CreateTime         flexInt64         `json:"createTime"`
	CreateTime2        flexInt64         `json:"create_time"`
	Time               flexString        `json:"time"`
	IPLocation         flexString        `json:"ipLocation"`
	IPLocation2        flexString        `json:"ip_location"`
	UserInfo           xhsUser           `json:"userInfo"`
	UserInfo2          xhsUser           `json:"user_info"`
	User               xhsUser           `json:"user"`
	Pictures           []xhsImageItem    `json:"pictures"`
	Images             []xhsImageItem    `json:"images"`
	Videos             []xhsCommentVideo `json:"videos"`
	Video              *xhsCommentVideo  `json:"video"`
	LivePhoto          xhsLivePhotoField `json:"livePhoto"`
	LivePhoto2         xhsLivePhotoField `json:"live_photo"`
	SubComments        []xhsCommentNode  `json:"subComments"`
	SubComments2       []xhsCommentNode  `json:"sub_comments"`
	HasMore            *flexBool         `json:"hasMore"`
	HasMore2           *flexBool         `json:"has_more"`
	SubCommentHasMore  *flexBool         `json:"subCommentHasMore"`
	SubCommentHasMore2 *flexBool         `json:"sub_comment_has_more"`
	SubCommentCount    flexInt64         `json:"subCommentCount"`
	SubCommentCount2   flexInt64         `json:"sub_comment_count"`
	Expended           flexBool          `json:"expended"`
	TargetComment      *struct {
		ID flexString `json:"id"`
	} `json:"targetComment"`
	TargetComment2 *struct {
		ID flexString `json:"id"`
	} `json:"target_comment"`
}

func (c xhsCommentNode) resolvedSubComments() []xhsCommentNode {
	if len(c.SubComments) > 0 {
		return c.SubComments
	}
	return c.SubComments2
}

func (c xhsCommentNode) resolvedUser() xhsUser {
	for _, u := range []xhsUser{c.UserInfo, c.UserInfo2, c.User} {
		if u.UserID.trim() != "" || u.UserID2.trim() != "" || u.Nickname.trim() != "" || u.NickName.trim() != "" ||
			u.Image.trim() != "" || u.Avatar.trim() != "" || u.Images.trim() != "" || u.ImageB.trim() != "" {
			return u
		}
	}
	return c.UserInfo
}

func (c xhsCommentNode) hasUnloadedSubComments(exhaustedRoots map[string]bool) bool {
	cid := firstNonEmpty(c.ID.trim(), c.CommentID.trim(), c.CommentID2.trim())
	if cid != "" && exhaustedRoots[cid] {
		return false
	}
	if c.HasMore != nil {
		return bool(*c.HasMore)
	}
	if c.HasMore2 != nil {
		return bool(*c.HasMore2)
	}
	if c.SubCommentHasMore != nil {
		return bool(*c.SubCommentHasMore)
	}
	if c.SubCommentHasMore2 != nil {
		return bool(*c.SubCommentHasMore2)
	}
	subCnt := int(c.SubCommentCount)
	if subCnt == 0 {
		subCnt = int(c.SubCommentCount2)
	}
	return subCnt > len(c.resolvedSubComments())
}

func parseCommentLikeCount(c xhsCommentNode) int64 {
	for _, raw := range []string{
		c.LikeCount.trim(),
		c.LikeCount2.trim(),
		c.LikeViewCount.trim(),
		c.LikeViewCount2.trim(),
	} {
		if raw == "" {
			continue
		}
		if lp := parseXHSCount(raw); lp != nil && *lp > 0 {
			return *lp
		}
	}
	return 0
}

func parseCommentTime(createTime, createTime2 int64, rawTime string) (tsSec int64, pubTime string) {
	rawTs := createTime
	if rawTs <= 0 {
		rawTs = createTime2
	}
	if rawTs > 0 {
		tsSec = contract.NormalizeUnixSeconds(rawTs)
		if tsSec > 0 {
			return tsSec, contract.FormatPublishTime(tsSec)
		}
	}
	tStr := strings.TrimSpace(rawTime)
	if tStr == "" {
		return 0, ""
	}
	if iv, err := strconv.ParseInt(tStr, 10, 64); err == nil && iv > 0 {
		tsSec = contract.NormalizeUnixSeconds(iv)
		if tsSec > 0 {
			return tsSec, contract.FormatPublishTime(tsSec)
		}
	}
	if fv, err := strconv.ParseFloat(tStr, 64); err == nil && fv > 0 && !math.IsNaN(fv) && !math.IsInf(fv, 0) {
		tsSec = contract.NormalizeUnixSeconds(int64(fv))
		if tsSec > 0 {
			return tsSec, contract.FormatPublishTime(tsSec)
		}
	}
	if parsed := contract.ParsePublishTime(tStr); parsed > 0 {
		return parsed, contract.FormatPublishTime(parsed)
	}
	return 0, tStr
}

func classifyCommentAPIErrorCode(code int64) string {
	switch code {
	case -100, 401:
		return "login_required"
	case 300012, 300014, 300031:
		return "network_restricted"
	case 461, 471, 429:
		return "captcha_required"
	default:
		return "invalid_response"
	}
}

type decodedCommentsBatch struct {
	nodes            []xhsCommentNode
	repliesByRoot    map[string][]xhsCommentNode
	replyRootOrder   []string
	subHasMoreByRoot map[string]bool
	loaded           bool
	hasMore          bool
	exhaustedRoots   map[string]bool
	errorReason      string
}

func (b *decodedCommentsBatch) appendReplies(rootID string, nodes []xhsCommentNode) {
	if rootID == "" {
		return
	}
	if _, exists := b.repliesByRoot[rootID]; !exists {
		b.replyRootOrder = append(b.replyRootOrder, rootID)
	}
	b.repliesByRoot[rootID] = append(b.repliesByRoot[rootID], nodes...)
}

func decodeCommentsPayload(raw json.RawMessage) decodedCommentsBatch {
	out := decodedCommentsBatch{
		repliesByRoot:    make(map[string][]xhsCommentNode),
		subHasMoreByRoot: make(map[string]bool),
		exhaustedRoots:   make(map[string]bool),
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return out
	}

	decodeSingleContainer := func(objBytes []byte) (nodes []xhsCommentNode, loaded bool, hasMore bool, isSubPage bool, rootID string, errReason string) {
		var container xhsCommentContainer
		if err := json.Unmarshal(objBytes, &container); err != nil {
			return nil, false, false, false, "", ""
		}

		// Reject upstream API error envelopes (`code != 0` or `success: false`) instead of treating empty data as loaded.
		if (container.Code != nil && int64(*container.Code) != 0) || (container.Success != nil && !bool(*container.Success)) {
			var codeVal int64
			if container.Code != nil {
				codeVal = int64(*container.Code)
			}
			return nil, false, true, false, "", classifyCommentAPIErrorCode(codeVal)
		}

		target := &container
		rawCheck := objBytes
		if container.Data != nil {
			target = container.Data
			if (target.Code != nil && int64(*target.Code) != 0) || (target.Success != nil && !bool(*target.Success)) {
				var codeVal int64
				if target.Code != nil {
					codeVal = int64(*target.Code)
				}
				return nil, false, true, false, "", classifyCommentAPIErrorCode(codeVal)
			}
			var envMap map[string]json.RawMessage
			if json.Unmarshal(objBytes, &envMap) == nil {
				if dRaw, ok := envMap["data"]; ok && len(bytes.TrimSpace(dRaw)) > 0 {
					rawCheck = bytes.TrimSpace(dRaw)
				}
			}
		}

		if len(target.List) > 0 {
			nodes = target.List
		} else {
			nodes = target.Comments
		}
		if target.HasMore != nil {
			hasMore = hasMore || bool(*target.HasMore)
		}
		if target.HasMore2 != nil {
			hasMore = hasMore || bool(*target.HasMore2)
		}

		rootID = firstNonEmpty(target.RootCommentID.trim(), target.RootCommentID2.trim(), container.RootCommentID.trim(), container.RootCommentID2.trim())
		if rootID != "" {
			isSubPage = true
		}

		var rawKeys map[string]json.RawMessage
		if json.Unmarshal(rawCheck, &rawKeys) == nil {
			_, hasList := rawKeys["list"]
			_, hasCmts := rawKeys["comments"]
			if hasList || hasCmts {
				loaded = true
			}
		}
		// Respect explicit `firstRequestFinish: false` when the comment list has not loaded yet.
		firstFin := target.FirstRequestFinish
		if firstFin == nil {
			firstFin = target.FirstReqFinish2
		}
		if len(nodes) == 0 && firstFin != nil && !bool(*firstFin) {
			loaded = false
		}
		return nodes, loaded, hasMore, isSubPage, rootID, ""
	}

	if trimmed[0] == '{' {
		nodes, loaded, hasMore, isSubPage, rootID, errReason := decodeSingleContainer(trimmed)
		out.loaded = loaded
		out.hasMore = hasMore
		out.errorReason = errReason
		if isSubPage && rootID != "" {
			out.appendReplies(rootID, nodes)
			out.subHasMoreByRoot[rootID] = hasMore
			if !hasMore && loaded {
				out.exhaustedRoots[rootID] = true
			}
		} else {
			out.nodes = nodes
		}
		return out
	}

	if trimmed[0] == '[' {
		var elemList []json.RawMessage
		if err := json.Unmarshal(trimmed, &elemList); err != nil {
			return out
		}
		if len(elemList) == 0 {
			out.loaded = true
			return out
		}

		// Distinguish `[commentNode, ...]` vs `[pageEnvelope1, pageEnvelope2, ...]`.
		firstElem := bytes.TrimSpace(elemList[0])
		isEnvelopeArray := false
		if len(firstElem) > 0 && firstElem[0] == '{' {
			var probe map[string]json.RawMessage
			if json.Unmarshal(firstElem, &probe) == nil {
				_, hasData := probe["data"]
				_, hasComments := probe["comments"]
				_, hasList := probe["list"]
				_, hasCode := probe["code"]
				_, hasSuccess := probe["success"]
				_, hasID := probe["id"]
				_, hasCID := probe["commentId"]
				_, hasCID2 := probe["comment_id"]
				if (hasData || hasComments || hasList || hasCode || hasSuccess) && !hasID && !hasCID && !hasCID2 {
					isEnvelopeArray = true
				}
			}
		}

		if isEnvelopeArray {
			topHasMore := false
			anyErr := false
			for _, elem := range elemList {
				eb := bytes.TrimSpace(elem)
				if len(eb) == 0 || eb[0] != '{' {
					continue
				}
				nodes, loaded, hasMore, isSubPage, rootID, errReason := decodeSingleContainer(eb)
				if errReason != "" {
					anyErr = true
					if out.errorReason == "" {
						out.errorReason = errReason
					}
					continue
				}
				if loaded {
					out.loaded = true
				}
				if isSubPage && rootID != "" {
					out.appendReplies(rootID, nodes)
					out.subHasMoreByRoot[rootID] = hasMore
					if hasMore {
						delete(out.exhaustedRoots, rootID)
					} else if loaded {
						out.exhaustedRoots[rootID] = true
					}
				} else {
					out.nodes = append(out.nodes, nodes...)
					// Later top-level pagination pages supersede earlier `has_more: true` cursors.
					topHasMore = hasMore
				}
			}
			anySubHasMore := false
			for _, hm := range out.subHasMoreByRoot {
				if hm {
					anySubHasMore = true
					break
				}
			}
			out.hasMore = topHasMore || anySubHasMore || anyErr
			return out
		}

		var directNodes []xhsCommentNode
		if err := json.Unmarshal(trimmed, &directNodes); err == nil {
			out.nodes = directNodes
			out.loaded = true
		}
	}
	return out
}

func extractCommentMediaItems(commentsRaw json.RawMessage, noteID string, startIdx int, opts parseOptions) ([]UnifiedMediaItem, CommentStatus) {
	items, _, st := extractCommentMediaAndRecords(commentsRaw, noteID, startIdx, opts)
	return items, st
}

func extractCommentMediaAndRecords(commentsRaw json.RawMessage, noteID string, startIdx int, opts parseOptions) ([]UnifiedMediaItem, []CommentItem, CommentStatus) {
	sourceLabel := firstNonEmpty(opts.commentSourceLabel, "ssr_initial_state")
	status := CommentStatus{
		Requested: true,
		Loaded:    false,
		HasMore:   false,
		Source:    sourceLabel,
	}

	primaryBatch := decodeCommentsPayload(commentsRaw)
	extraBatch := decodeCommentsPayload(opts.extraCommentsJSON)

	exhaustedRoots := make(map[string]bool)
	for k := range primaryBatch.exhaustedRoots {
		exhaustedRoots[k] = true
	}
	for k := range extraBatch.exhaustedRoots {
		exhaustedRoots[k] = true
	}

	repliesByRoot := make(map[string][]xhsCommentNode)
	var replyRootOrder []string
	mergeReplies := func(b decodedCommentsBatch) {
		for _, rid := range b.replyRootOrder {
			if _, exists := repliesByRoot[rid]; !exists {
				replyRootOrder = append(replyRootOrder, rid)
			}
			repliesByRoot[rid] = append(repliesByRoot[rid], b.repliesByRoot[rid]...)
		}
	}

	var nodes []xhsCommentNode
	if len(opts.extraCommentsJSON) > 0 && (extraBatch.loaded || len(extraBatch.nodes) > 0 || len(extraBatch.repliesByRoot) > 0 || extraBatch.errorReason != "") {
		status.Source = "comments_data"
		status.Loaded = extraBatch.loaded
		status.HasMore = extraBatch.hasMore
		status.ErrorReason = extraBatch.errorReason
		nodes = append(nodes, extraBatch.nodes...)
		// Also append primary SSR nodes at the end so any initial comments not repeated in a partial
		// `comments_data` supplement are retained without duplicating media items.
		nodes = append(nodes, primaryBatch.nodes...)
		mergeReplies(extraBatch)
		mergeReplies(primaryBatch)
	} else {
		status.Loaded = primaryBatch.loaded
		status.HasMore = primaryBatch.hasMore
		status.ErrorReason = primaryBatch.errorReason
		nodes = primaryBatch.nodes
		mergeReplies(primaryBatch)
	}
	if status.ErrorReason != "" {
		status.HasMore = true
	}

	if len(nodes) == 0 && len(repliesByRoot) == 0 {
		return nil, nil, status
	}

	type commentSubState struct {
		decided          bool
		hasMore          bool
		expectedSubCount int
	}

	var out []UnifiedMediaItem
	seenMediaKey := make(map[string]string)
	seenCommentID := make(map[string]bool)
	recordByID := make(map[string]*CommentItem)
	subStateByCID := make(map[string]commentSubState)
	var topRecords []*CommentItem
	idx := startIdx

	recordSubCommentState := func(cid string, c xhsCommentNode) {
		if cid == "" {
			if c.hasUnloadedSubComments(exhaustedRoots) {
				status.HasMore = true
			}
			return
		}
		// Higher-priority batches (`comments_data`) appear before stale SSR nodes; never let a stale
		// duplicate overwrite sub-comment completeness already recorded for `cid`.
		if _, exists := subStateByCID[cid]; exists {
			return
		}
		var st commentSubState
		switch {
		case exhaustedRoots[cid]:
			st.decided = true
			st.hasMore = false
		case c.HasMore != nil:
			st.decided = true
			st.hasMore = bool(*c.HasMore)
		case c.HasMore2 != nil:
			st.decided = true
			st.hasMore = bool(*c.HasMore2)
		case c.SubCommentHasMore != nil:
			st.decided = true
			st.hasMore = bool(*c.SubCommentHasMore)
		case c.SubCommentHasMore2 != nil:
			st.decided = true
			st.hasMore = bool(*c.SubCommentHasMore2)
		}
		subCnt := int(c.SubCommentCount)
		if subCnt == 0 {
			subCnt = int(c.SubCommentCount2)
		}
		st.expectedSubCount = subCnt
		subStateByCID[cid] = st
	}

	attachSubRecord := func(parent, subRec *CommentItem, defaultReplyTo string) {
		if parent == nil || subRec == nil {
			return
		}
		if subRec.ReplyToID == "" && defaultReplyTo != "" && defaultReplyTo != subRec.CommentID {
			subRec.ReplyToID = defaultReplyTo
		}
		if subRec.CommentID != "" {
			for i := range parent.SubComments {
				if parent.SubComments[i].CommentID == subRec.CommentID {
					parent.SubComments[i] = *subRec
					return
				}
			}
		}
		parent.SubComments = append(parent.SubComments, *subRec)
	}

	var visitComment func(c xhsCommentNode, depth int) *CommentItem
	visitComment = func(c xhsCommentNode, depth int) *CommentItem {
		if bool(c.Invalid) {
			return nil
		}
		cNoteID := firstNonEmpty(c.NoteID.trim(), c.NoteID2.trim())
		if noteID != "" && cNoteID != "" && !strings.EqualFold(cNoteID, noteID) {
			return nil
		}

		cid := firstNonEmpty(c.ID.trim(), c.CommentID.trim(), c.CommentID2.trim())
		if cid != "" {
			seenCommentID[cid] = true
		}
		if depth == 0 {
			recordSubCommentState(cid, c)
		}

		uInfo := c.resolvedUser()
		uid := firstNonEmpty(uInfo.UserID.trim(), uInfo.UserID2.trim())
		uname := firstNonEmpty(uInfo.Nickname.trim(), uInfo.NickName.trim())
		uavatar := sanitizeHTTPURL(firstNonEmpty(uInfo.Image.String(), uInfo.Avatar.trim(), uInfo.Images.trim(), uInfo.ImageB.trim()))
		content := c.Content.trim()
		tsSec, pubTime := parseCommentTime(int64(c.CreateTime), int64(c.CreateTime2), c.Time.trim())
		replyTo := ""
		if c.TargetComment != nil && c.TargetComment.ID.trim() != "" {
			replyTo = c.TargetComment.ID.trim()
		} else if c.TargetComment2 != nil && c.TargetComment2.ID.trim() != "" {
			replyTo = c.TargetComment2.ID.trim()
		}

		var rec *CommentItem
		if cid != "" {
			if existing, ok := recordByID[cid]; ok {
				rec = existing
			}
		}
		likeCnt := parseCommentLikeCount(c)
		isNewRec := false
		if rec == nil {
			isNewRec = true
			rec = &CommentItem{
				CommentID:   cid,
				UserID:      uid,
				UserName:    uname,
				Avatar:      uavatar,
				Content:     content,
				LikeCount:   likeCnt,
				CreateTime:  tsSec,
				PublishTime: pubTime,
				IPLocation:  firstNonEmpty(c.IPLocation.trim(), c.IPLocation2.trim()),
				ReplyToID:   replyTo,
			}
			if cid != "" {
				recordByID[cid] = rec
			}
		}
		addMediaID := func(mid string) {
			if mid == "" || rec == nil {
				return
			}
			for _, existing := range rec.MediaIDs {
				if existing == mid {
					return
				}
			}
			rec.MediaIDs = append(rec.MediaIDs, mid)
		}

		meta := &CommentMediaMeta{
			CommentID: cid,
			UserID:    uid,
			UserName:  uname,
			Content:   content,
		}

		// 1. Extract comment `pictures` / `images` (supporting both static images and comment Live Photos).
		pics := c.Pictures
		if len(pics) == 0 {
			pics = c.Images
		}
		for picIdx, pic := range pics {
			// 6-fold comment media sanitization:
			// (1) non-empty resolved URL/token, (2) trusted XHS/RedNote CDN host,
			// (3) exclude sticker/emoji/expression assets, (4) non-negative dimensions,
			// (5) deduplicate by canonical token/URL (linking MediaIDs before cap check), (6) bounded item cap.
			ri := buildResolvedImage(pic, opts.imageFormat)
			if ri.topURL == "" {
				continue
			}
			if isStickerOrEmojiImage(ri.token, ri.signedURL) {
				continue
			}
			if ri.token == "" && !isTrustedCommentImageURL(ri.signedURL) {
				continue
			}

			liveStreams := filterTrustedCommentStreams(collectLivePhotoStreams(pic, opts))
			dedupKey := firstNonEmpty(ri.token, ri.topURL)
			if existingID, dup := seenMediaKey[dedupKey]; dup {
				addMediaID(existingID)
				continue
			}
			if len(out) >= maxCommentPictureItem {
				status.HasMore = true
				continue
			}

			kind := "comment_image"
			idTag := "cmt"
			dispW, dispH := max(0, ri.width), max(0, ri.height)
			if len(liveStreams) > 0 {
				kind = "comment_live_photo"
				idTag = "cmtlive"
				status.LivePhotoCount++
				if (dispW == 0 || dispH == 0) && liveStreams[0].Width > 0 && liveStreams[0].Height > 0 {
					dispW, dispH = liveStreams[0].Width, liveStreams[0].Height
				}
			}
			status.PictureCount++

			itemID := makeCommentMediaItemID(noteID, idTag, cid, picIdx, len(out))
			seenMediaKey[dedupKey] = itemID
			addMediaID(itemID)
			out = append(out, UnifiedMediaItem{
				ID:              itemID,
				Index:           idx,
				Kind:            kind,
				FileID:          ri.token,
				Width:           dispW,
				Height:          dispH,
				PreviewURL:      ri.previewURL,
				OriginalURL:     ri.origURL,
				ImageCandidates: ri.candidates,
				VideoCandidates: liveStreams,
				CommentMeta:     meta,
			})
			idx++
		}

		// 2. Extract standalone comment-level `livePhoto` / `live_photo` (`{image: {...}, video: {...}}`) when not in `pictures`.
		for _, lp := range []xhsLivePhotoField{c.LivePhoto, c.LivePhoto2} {
			if !lp.Active {
				continue
			}
			if lp.Image == nil && lp.Stream == nil && lp.VideoURL == "" {
				continue
			}
			synthPic := xhsImageItem{LivePhoto: lp}
			if lp.Image != nil {
				synthPic = *lp.Image
				synthPic.LivePhoto = lp
			}
			ri := buildResolvedImage(synthPic, opts.imageFormat)
			liveStreams := filterTrustedCommentStreams(collectLivePhotoStreams(synthPic, opts))
			if len(liveStreams) == 0 {
				continue
			}
			if ri.topURL != "" {
				if isStickerOrEmojiImage(ri.token, ri.signedURL) {
					continue
				}
				if ri.token == "" && !isTrustedCommentImageURL(ri.signedURL) {
					continue
				}
			}
			dedupKey := firstNonEmpty(ri.token, liveStreams[0].URL)
			if existingID, dup := seenMediaKey[dedupKey]; dup {
				addMediaID(existingID)
				continue
			}
			if len(out) >= maxCommentPictureItem {
				status.HasMore = true
				continue
			}

			dispW, dispH := max(0, ri.width), max(0, ri.height)
			if (dispW == 0 || dispH == 0) && liveStreams[0].Width > 0 && liveStreams[0].Height > 0 {
				dispW, dispH = liveStreams[0].Width, liveStreams[0].Height
			}

			status.PictureCount++
			status.LivePhotoCount++
			itemID := makeCommentMediaItemID(noteID, "cmtlive", cid, 0, len(out))
			seenMediaKey[dedupKey] = itemID
			addMediaID(itemID)
			out = append(out, UnifiedMediaItem{
				ID:              itemID,
				Index:           idx,
				Kind:            "comment_live_photo",
				FileID:          ri.token,
				Width:           dispW,
				Height:          dispH,
				PreviewURL:      ri.previewURL,
				OriginalURL:     ri.origURL,
				ImageCandidates: ri.candidates,
				VideoCandidates: liveStreams,
				CommentMeta:     meta,
			})
			idx++
		}

		// 3. Extract comment `videos` / `video` (used by Xiaohongshu Web/H5 for comment videos & Live Photo video attachments).
		vids := c.Videos
		if len(vids) == 0 && c.Video != nil {
			vids = []xhsCommentVideo{*c.Video}
		}
		for vidIdx, cv := range vids {
			vidStreams, coverImg, isLive := resolveCommentVideoAttachment(cv, opts)
			if len(vidStreams) == 0 {
				continue
			}
			dedupKey := firstNonEmpty(coverImg.token, vidStreams[0].URL)
			if existingID, dup := seenMediaKey[dedupKey]; dup {
				addMediaID(existingID)
				continue
			}
			if len(out) >= maxCommentPictureItem {
				status.HasMore = true
				continue
			}

			dispW, dispH := max(0, int(cv.Width)), max(0, int(cv.Height))
			if (dispW == 0 || dispH == 0) && len(vidStreams) > 0 && vidStreams[0].Width > 0 && vidStreams[0].Height > 0 {
				dispW, dispH = vidStreams[0].Width, vidStreams[0].Height
			}
			if (dispW == 0 || dispH == 0) && coverImg.width > 0 && coverImg.height > 0 {
				dispW, dispH = coverImg.width, coverImg.height
			}

			kind := "comment_video"
			idTag := "cmtvid"
			if isLive {
				kind = "comment_live_photo"
				idTag = "cmtlive"
				status.PictureCount++
				status.LivePhotoCount++
			} else {
				status.VideoCount++
			}

			itemID := makeCommentMediaItemID(noteID, idTag, cid, vidIdx, len(out))
			seenMediaKey[dedupKey] = itemID
			addMediaID(itemID)
			out = append(out, UnifiedMediaItem{
				ID:              itemID,
				Index:           idx,
				Kind:            kind,
				FileID:          coverImg.token,
				Width:           dispW,
				Height:          dispH,
				PreviewURL:      coverImg.previewURL,
				OriginalURL:     coverImg.origURL,
				ImageCandidates: coverImg.candidates,
				VideoCandidates: vidStreams,
				CommentMeta:     meta,
			})
			idx++
		}

		// Always recurse into inline sub-comments even if parent comment had no pictures or was seen in an earlier page.
		for _, sub := range c.resolvedSubComments() {
			subRec := visitComment(sub, depth+1)
			attachSubRecord(rec, subRec, cid)
		}

		if depth == 0 && isNewRec {
			topRecords = append(topRecords, rec)
		}
		return rec
	}

	// Pass 1: Process all top-level L1 comment nodes.
	for _, c := range nodes {
		visitComment(c, 0)
	}

	// Pass 2: Attach standalone `/sub/page` envelopes under their matching L1 root comment
	// (preserving orphan sub-comments as fallback records when parent L1 was not supplied).
	for _, rootCID := range replyRootOrder {
		subList := repliesByRoot[rootCID]
		if parent, ok := recordByID[rootCID]; ok && parent != nil {
			for _, sub := range subList {
				subRec := visitComment(sub, 1)
				attachSubRecord(parent, subRec, rootCID)
			}
			continue
		}
		for _, sub := range subList {
			subRec := visitComment(sub, 0)
			if subRec != nil && subRec.ReplyToID == "" && rootCID != "" && rootCID != subRec.CommentID {
				subRec.ReplyToID = rootCID
			}
		}
	}

	// Pass 3: Re-evaluate L1 sub-comment completeness after all inline & `/sub/page` replies are merged.
	for cid, st := range subStateByCID {
		if exhaustedRoots[cid] {
			continue
		}
		if st.decided {
			if st.hasMore {
				status.HasMore = true
			}
			continue
		}
		if rec := recordByID[cid]; rec != nil && st.expectedSubCount > len(rec.SubComments) {
			status.HasMore = true
		}
	}

	commentsOut := make([]CommentItem, 0, len(topRecords))
	for _, r := range topRecords {
		if r != nil {
			commentsOut = append(commentsOut, *r)
		}
	}

	if len(seenCommentID) > 0 {
		status.CommentCount = len(seenCommentID)
	} else if len(commentsOut) > 0 {
		status.CommentCount = len(commentsOut)
	}
	return out, commentsOut, status
}

func makeCommentMediaItemID(noteID, tag, cid string, subIdx, fallbackIdx int) string {
	if cid == "" {
		return makeMediaItemID(noteID, tag, fallbackIdx)
	}
	base := firstNonEmpty(noteID, "note") + "_" + tag + "_" + cid + "_" + strconv.Itoa(subIdx)
	return base
}

func resolveCommentVideoAttachment(cv xhsCommentVideo, opts parseOptions) ([]StreamCandidate, resolvedImage, bool) {
	var maps []*xhsStreamMap
	if cv.Stream != nil {
		maps = append(maps, cv.Stream)
	}
	if cv.LivePhoto.Stream != nil {
		maps = append(maps, cv.LivePhoto.Stream)
	}
	if cv.LivePhoto2.Stream != nil {
		maps = append(maps, cv.LivePhoto2.Stream)
	}

	var directURLs []string
	for _, rawVI := range []json.RawMessage{cv.VideoInfo, cv.VideoInfo2} {
		if sm, viURL := parseEmbeddedVideoInfo(rawVI); sm != nil || viURL != "" {
			if sm != nil {
				maps = append(maps, sm)
			}
			if viURL != "" {
				directURLs = append(directURLs, viURL)
			}
		}
	}
	for _, u := range []string{
		cv.MasterURL.trim(),
		cv.MasterURL2.trim(),
		cv.URL.trim(),
		cv.LivePhoto.VideoURL,
		cv.LivePhoto2.VideoURL,
	} {
		if u != "" {
			directURLs = append(directURLs, u)
		}
	}

	var refDurSec float64
	if cv.Duration > 0 {
		refDurSec = float64(cv.Duration)
		if refDurSec >= 1000 || refDurSec > 60 {
			// Comment video `duration` in `xhs-pc-web` (`formatCommentVideoDuration`) is always milliseconds.
			refDurSec /= 1000.0
		}
	}

	seen := make(map[string]bool)
	streams := extractStreamCandidatesFromMaps(maps, refDurSec, seen)
	var durMS int64
	if refDurSec > 0 {
		durMS = int64(math.Round(refDurSec * 1000))
	}
	for _, rawDirect := range directURLs {
		if directURL := toHTTPS(rawDirect); directURL != "" && !seen[directURL] {
			seen[directURL] = true
			streams = append(streams, StreamCandidate{
				URL:         directURL,
				BackupURLs:  []string{},
				Codec:       "",
				Format:      inferStreamFormat("", directURL, true),
				Width:       max(0, int(cv.Width)),
				Height:      max(0, int(cv.Height)),
				DurationMS:  durMS,
				Watermarked: isWatermarkedStream(0, "", directURL),
			})
		}
	}

	streams = filterTrustedCommentStreams(streams)
	isLive := cv.LivePhoto.Active || cv.LivePhoto2.Active || hasLivePhotoStreamMarker(streams)
	sortStreamCandidates(streams, opts, isLive)

	var coverImg resolvedImage
	if cv.Cover != nil {
		urlDef := sanitizeGluedURL(firstNonEmpty(
			cv.Cover.OriginURL.trim(),
			cv.Cover.OriginURL2.trim(),
			cv.Cover.URLDefault.trim(),
			cv.Cover.URLDefault2.trim(),
			cv.Cover.URL.trim(),
		))
		urlPre := sanitizeGluedURL(firstNonEmpty(cv.Cover.URLPre.trim(), cv.Cover.URLPre2.trim()))
		fid := firstNonEmpty(cv.Cover.FileID.trim(), cv.Cover.FileID2.trim())
		tid := firstNonEmpty(cv.Cover.TraceID.trim(), cv.Cover.TraceID2.trim())
		signed := toHTTPS(firstNonEmpty(urlDef, urlPre))
		tok := extractXHSImageToken(fid, tid, urlDef, urlPre)
		if (tok != "" || isTrustedCommentImageURL(signed)) && !isStickerOrEmojiImage(tok, signed) {
			w, h := int(cv.Cover.Width), int(cv.Cover.Height)
			if w <= 0 || h <= 0 {
				w, h = int(cv.Width), int(cv.Height)
			}
			coverImg = assembleImageVariants(tok, signed, toHTTPS(urlPre), "", w, h, opts.imageFormat)
		}
	} else if thumb := sanitizeGluedURL(cv.Thumbnail.trim()); thumb != "" {
		signed := toHTTPS(thumb)
		tok := extractXHSImageToken("", "", thumb)
		if (tok != "" || isTrustedCommentImageURL(signed)) && !isStickerOrEmojiImage(tok, signed) {
			coverImg = assembleImageVariants(tok, signed, "", "", int(cv.Width), int(cv.Height), opts.imageFormat)
		}
	}

	return streams, coverImg, isLive
}

func hasLivePhotoStreamMarker(streams []StreamCandidate) bool {
	for _, s := range streams {
		desc := strings.ToUpper(s.StreamDesc)
		if strings.Contains(desc, "LIVEPHOTO") || strings.HasPrefix(desc, "LIVE_") {
			return true
		}
	}
	return false
}

func filterTrustedCommentStreams(streams []StreamCandidate) []StreamCandidate {
	if len(streams) == 0 {
		return nil
	}
	out := make([]StreamCandidate, 0, len(streams))
	for _, st := range streams {
		if !isTrustedCommentMediaURL(st.URL) {
			continue
		}
		validBackups := make([]string, 0, len(st.BackupURLs))
		for _, bu := range st.BackupURLs {
			if isTrustedCommentMediaURL(bu) {
				validBackups = append(validBackups, bu)
			}
		}
		st.BackupURLs = validBackups
		out = append(out, st)
	}
	return out
}

func isTrustedCommentMediaURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	return isXHSImageCDNHost(strings.ToLower(u.Hostname()))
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

func sanitizeHTTPURL(raw string) string {
	s := toHTTPS(raw)
	if !strings.HasPrefix(strings.ToLower(s), "https://") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return s
}

func isTrustedCommentImageURL(rawURL string) bool {
	return isTrustedCommentMediaURL(rawURL)
}
