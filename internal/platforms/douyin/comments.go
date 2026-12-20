package douyin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

const (
	defaultDouyinCommentMaxPages       = 30
	maxAllowedDouyinCommentMaxPages    = 60
	maxDouyinCommentMediaItems         = 200
	douyinCommentBrowserTimeout        = 55 * time.Second
	douyinCommentSoftDeadlineReserve   = 3500 * time.Millisecond
	minDouyinCommentSoftDeadlineMS     = int64(4000)
	defaultDouyinCommentSoftDeadlineMS = int64((douyinCommentBrowserTimeout - douyinCommentSoftDeadlineReserve) / time.Millisecond)
	douyinIESFallbackTimeout           = 10 * time.Second
	defaultIESCommentFallbackAPI       = "https://www.iesdouyin.com/web/api/v2/comment/list/"
)

var trustedDouyinCommentCDNDomains = []string{
	"douyinpic.com",
	"douyinvod.com",
	"byteimg.com",
	"ibytedtos.com",
	"amemv.com",
	"snssdk.com",
	"iesdouyin.com",
	"douyin.com",
	"zjcdn.com",
}

// CommentBrowserEvalFunc evaluates an async Promise JS expression inside a same-origin Douyin browser page
// (`https://www.douyin.com/video/<awemeID>`) and returns its serialized JSON string output.
type CommentBrowserEvalFunc func(ctx context.Context, targetURL string, cookieHeader string, asyncJSExpr string) (string, error)

// CommentEnrichInput bundles parameters and dependencies for Douyin comment & comment-media enrichment.
type CommentEnrichInput struct {
	Client            *httpx.Client
	Params            map[string]string
	AwemeID           string
	Detail            map[string]any
	Media             *contract.MediaData
	CookieHeader      string
	BrowserEval       CommentBrowserEvalFunc
	IsBrowserNotFound func(error) bool
}

// enrichDouyinComments builds unified primary-work `extra["media_items"]` and, when `include_comments`
// is truthy or `comments_data` is non-empty, extracts Douyin comments, normal comment images (`comment_image`),
// and comment Live Photos (`comment_live_photo`) without ever mutating top-level `MediaData.{Type,Images,LivePhoto}`.
func enrichDouyinComments(ctx context.Context, in CommentEnrichInput) error {
	if in.Media == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if in.Media.Extra == nil {
		in.Media.Extra = map[string]any{}
	}

	awemeID := firstNonEmpty(
		strings.TrimSpace(in.AwemeID),
		asString(in.Detail["aweme_id"]),
		asString(in.Detail["awemeId"]),
		asString(in.Media.Extra["aweme_id"]),
	)

	baseItems := buildPrimaryDouyinMediaItems(awemeID, in.Detail, in.Media)
	if len(baseItems) > 0 {
		in.Media.Extra["media_items"] = baseItems
	}

	rawCommentsData := cmtParam(in.Params, "comments_data", "")
	includeComments := cmtParseBoolFlag(cmtParam(in.Params, "include_comments", ""))
	if rawCommentsData == "" && !includeComments {
		return nil
	}

	// Mode 1: Offline client-injected `comments_data` JSON (zero browser/network calls).
	if rawCommentsData != "" {
		cleaned := strings.TrimSpace(strings.TrimPrefix(rawCommentsData, "\ufeff"))
		if !json.Valid([]byte(cleaned)) {
			return contract.ErrBadRequest("comments_data 格式不正确，请输入有效的评论 JSON 数据")
		}
		batch := decodeDouyinCommentsPayload([]byte(cleaned))
		cmtItems, cmtRecords, cmtStatus := extractDouyinCommentMediaAndRecords(batch, awemeID, len(baseItems), "comments_data")
		attachDouyinCommentOutputs(in.Media, baseItems, cmtItems, cmtRecords, cmtStatus)
		return nil
	}

	// Mode 2: Online comment extraction (`include_comments=1`).
	if awemeID == "" {
		attachDouyinCommentOutputs(in.Media, baseItems, nil, nil, CommentStatus{
			Requested: true,
			Loaded:    false,
			HasMore:   false,
			Source:    "web_comment_api",
		})
		return nil
	}

	maxPages := parseDouyinCommentMaxPages(in.Params)
	paginateAll := true
	if rawAll := cmtParam(in.Params, "comment_all", cmtParam(in.Params, "paginate_comments", "")); rawAll != "" {
		paginateAll = cmtParseBoolFlag(rawAll)
	}

	// Primary online path: same-origin window.fetch via headless CDP (`aid=1128` + `/aweme/v2/web/comment/list/reply/`).
	if in.BrowserEval != nil {
		targetURL := douyinCommentPageURL(awemeID, in.Media)
		cookieHdr := strings.TrimSpace(in.CookieHeader)
		if cookieHdr != "" && !shareurl.AllowsCredentials("douyin", targetURL) {
			cookieHdr = ""
		}
		evalCtx, cancel := cmtWithBoundedTimeout(ctx, douyinCommentBrowserTimeout)
		softDeadlineMS, softDeadlineUnixMS := cmtSoftDeadline(evalCtx)
		jsExpr := buildDouyinCommentFetchJS(awemeID, maxPages, paginateAll, softDeadlineMS, softDeadlineUnixMS)
		rawOut, evalErr := in.BrowserEval(evalCtx, targetURL, cookieHdr, jsExpr)
		cancel()

		if evalErr == nil {
			trimmedOut := strings.TrimSpace(rawOut)
			if trimmedOut != "" && json.Valid([]byte(trimmedOut)) {
				batch := decodeDouyinCommentsPayload([]byte(trimmedOut))
				cmtItems, cmtRecords, cmtStatus := extractDouyinCommentMediaAndRecords(batch, awemeID, len(baseItems), "web_comment_api")
				attachDouyinCommentOutputs(in.Media, baseItems, cmtItems, cmtRecords, cmtStatus)
				return nil
			}
			attachDouyinCommentOutputs(in.Media, baseItems, nil, nil, CommentStatus{
				Requested:   true,
				Loaded:      false,
				HasMore:     true,
				Source:      "web_comment_api",
				ErrorReason: "invalid_response",
			})
			return nil
		}

		if in.IsBrowserNotFound != nil && in.IsBrowserNotFound(evalErr) {
			batch := fetchIESDouyinFallbackComments(ctx, in.Client, awemeID)
			cmtItems, cmtRecords, cmtStatus := extractDouyinCommentMediaAndRecords(batch, awemeID, len(baseItems), "iesdouyin_v2_fallback")
			attachDouyinCommentOutputs(in.Media, baseItems, cmtItems, cmtRecords, cmtStatus)
			return nil
		}

		// Non-browser-missing error (e.g. visible CAPTCHA gate, timeout, or browser error):
		// never attempt CAPTCHA bypass; degrade gracefully while keeping primary parsed media intact
		// and marking HasMore=true + ErrorReason so callers never confuse failure with 0 comments.
		attachDouyinCommentOutputs(in.Media, baseItems, nil, nil, CommentStatus{
			Requested:   true,
			Loaded:      false,
			HasMore:     true,
			Source:      "web_comment_api",
			ErrorReason: classifyCommentEvalErrorReason(evalErr),
		})
		return nil
	}

	// Fallback path when BrowserEval is nil: pure HTTP cookie-free `iesdouyin.com/web/api/v2/comment/list/`.
	batch := fetchIESDouyinFallbackComments(ctx, in.Client, awemeID)
	cmtItems, cmtRecords, cmtStatus := extractDouyinCommentMediaAndRecords(batch, awemeID, len(baseItems), "iesdouyin_v2_fallback")
	attachDouyinCommentOutputs(in.Media, baseItems, cmtItems, cmtRecords, cmtStatus)
	return nil
}

func classifyCommentEvalErrorReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrCaptchaRequired) {
		return "captcha_required"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timeout"
	}
	var appErr *contract.AppError
	if errors.As(err, &appErr) && appErr != nil {
		switch appErr.Code {
		case contract.CodeTooManyRequests:
			return "captcha_required"
		case contract.CodeGatewayTimeout:
			return "timeout"
		case contract.CodeUnauthorized:
			return "login_required"
		}
	}
	return "browser_error"
}

func douyinCommentPageURL(awemeID string, media *contract.MediaData) string {
	escaped := url.PathEscape(strings.TrimSpace(awemeID))
	if media != nil && (media.Type == contract.MediaTypeImage || media.Type == contract.MediaTypeLive) {
		return "https://www.douyin.com/note/" + escaped
	}
	return "https://www.douyin.com/video/" + escaped
}

func attachDouyinCommentOutputs(
	media *contract.MediaData,
	baseItems []UnifiedMediaItem,
	cmtItems []UnifiedMediaItem,
	cmtRecords []CommentItem,
	cmtStatus CommentStatus,
) {
	if media == nil {
		return
	}
	if media.Extra == nil {
		media.Extra = map[string]any{}
	}
	allItems := make([]UnifiedMediaItem, 0, len(baseItems)+len(cmtItems))
	for _, it := range baseItems {
		it.Index = len(allItems)
		allItems = append(allItems, it)
	}
	for _, it := range cmtItems {
		it.Index = len(allItems)
		allItems = append(allItems, it)
	}
	if len(allItems) > 0 {
		media.Extra["media_items"] = allItems
	}
	media.Extra["comment_status"] = cmtStatus
	if len(cmtRecords) > 0 {
		media.Extra["comments"] = cmtRecords
	}
}

// --- Primary Work `UnifiedMediaItem` Builder (`<awemeID>_<vid|img|live|cov>_<idx>`) ---

// buildPrimaryDouyinMediaItems maps the primary Douyin work (video, cover, image gallery, or Live Photos)
// into ordered `UnifiedMediaItem` entries with zero additional network requests.
func buildPrimaryDouyinMediaItems(awemeID string, detail map[string]any, media *contract.MediaData) []UnifiedMediaItem {
	if media == nil {
		return nil
	}
	workID := firstNonEmpty(
		strings.TrimSpace(awemeID),
		asString(detail["aweme_id"]),
		asString(detail["awemeId"]),
		asString(media.Extra["aweme_id"]),
	)

	if media.Type == contract.MediaTypeVideo {
		return cmtBuildPrimaryVideoMediaItems(workID, detail, media)
	}
	return cmtBuildPrimaryGalleryOrLiveMediaItems(workID, detail, media)
}

func cmtBuildPrimaryVideoMediaItems(workID string, detail map[string]any, media *contract.MediaData) []UnifiedMediaItem {
	mainURL := ToHTTPS(media.URL)
	if mainURL == "" && len(media.VideoBackup) == 0 {
		return nil
	}

	videoNode := asMap(detail["video"])
	vid := firstNonEmpty(ExtractVidFromVideoInfo(videoNode), asString(media.Extra["video_id"]))
	defW, _ := asInt(videoNode["width"])
	defH, _ := asInt(videoNode["height"])
	defW = max(0, defW)
	defH = max(0, defH)

	var durMS int64
	if media.Duration != nil && *media.Duration > 0 {
		durMS = int64(math.Round(*media.Duration * 1000))
	} else if durVal, ok := asFloat64(videoNode["duration"]); ok && durVal > 0 {
		if durVal >= 1000 {
			durMS = int64(math.Round(durVal))
		} else {
			durMS = int64(math.Round(durVal * 1000))
		}
	}

	coverURL, coverURI, coverW, coverH, coverCands := cmtResolvePrimaryCover(detail, media.Cover)

	backupByURL := make(map[string]contract.VideoBackupItem, len(media.VideoBackup))
	indexBackupItem := func(b contract.VideoBackupItem) {
		u := ToHTTPS(b.URL)
		if u == "" {
			return
		}
		if _, exists := backupByURL[u]; !exists {
			backupByURL[u] = b
		}
		norm := EnsureVideoMimeType(u)
		if norm != "" && norm != u {
			if _, exists := backupByURL[norm]; !exists {
				backupByURL[norm] = b
			}
		}
	}
	for _, b := range media.VideoBackup {
		indexBackupItem(b)
	}
	for _, tier := range extractVideoStreams(videoNode) {
		indexBackupItem(tier)
	}

	var videoCands []StreamCandidate
	seenStreamURL := make(map[string]bool, len(media.VideoBackup)+1)

	if mainURL != "" {
		seenStreamURL[mainURL] = true
		qual := firstNonEmpty(strings.TrimSpace(media.Quality), "original")
		isOrig := strings.EqualFold(qual, "original")
		codec := "h264"
		format := firstNonEmpty(asString(videoNode["format"]), "mp4")
		w, h := defW, defH
		var br int64
		var gear string
		sz := max(0, media.Size)
		qType := 0
		matched, ok := backupByURL[mainURL]
		if !ok {
			matched, ok = backupByURL[EnsureVideoMimeType(mainURL)]
		}
		if ok {
			if matched.Codec != "" {
				codec = matched.Codec
			}
			if matched.Format != "" {
				format = matched.Format
			}
			if matched.Width > 0 {
				w = matched.Width
			}
			if matched.Height > 0 {
				h = matched.Height
			}
			if matched.BitRate > 0 {
				br = matched.BitRate
			}
			if sz <= 0 && matched.Size > 0 {
				sz = matched.Size
			}
			gear = matched.GearName
			if matched.QualityType > 0 && strings.EqualFold(qual, matched.Quality) {
				qType = matched.QualityType
			}
		} else if len(media.VideoBackup) > 0 && w == 0 && h == 0 {
			w = max(0, media.VideoBackup[0].Width)
			h = max(0, media.VideoBackup[0].Height)
		}
		if qType == 0 {
			qType = contract.InferQualityType(qual, w, h)
		}
		videoCands = append(videoCands, StreamCandidate{
			URL:         mainURL,
			BackupURLs:  []string{},
			Codec:       codec,
			Format:      format,
			Quality:     qual,
			QualityType: qType,
			Width:       max(0, w),
			Height:      max(0, h),
			BitRate:     max(0, br),
			Size:        sz,
			SizeLabel:   contract.FormatSize(sz),
			DurationMS:  max(0, durMS),
			StreamDesc:  gear,
			Original:    isOrig,
			Watermarked: cmtIsWatermarkedURL(mainURL),
		})
	}

	for _, b := range media.VideoBackup {
		bu := ToHTTPS(b.URL)
		if bu == "" || seenStreamURL[bu] {
			continue
		}
		seenStreamURL[bu] = true
		sz := max(0, b.Size)
		qual := firstNonEmpty(b.Quality, b.Label)
		qType := b.QualityType
		if qType == 0 {
			qType = contract.InferQualityType(qual, b.Width, b.Height)
		}
		videoCands = append(videoCands, StreamCandidate{
			URL:         bu,
			BackupURLs:  []string{},
			Codec:       firstNonEmpty(b.Codec, "h264"),
			Format:      firstNonEmpty(b.Format, "mp4"),
			Quality:     qual,
			QualityType: qType,
			Width:       max(0, b.Width),
			Height:      max(0, b.Height),
			BitRate:     max(0, b.BitRate),
			Size:        sz,
			SizeLabel:   firstNonEmpty(b.SizeLabel, contract.FormatSize(sz)),
			DurationMS:  max(0, durMS),
			StreamDesc:  b.GearName,
			Original:    strings.EqualFold(qual, "original"),
			Watermarked: cmtIsWatermarkedURL(bu),
		})
	}

	dispW, dispH := defW, defH
	for _, vc := range videoCands {
		if vc.Width > 0 && vc.Height > 0 {
			dispW, dispH = vc.Width, vc.Height
			break
		}
	}
	if (dispW <= 0 || dispH <= 0) && coverW > 0 && coverH > 0 {
		dispW, dispH = coverW, coverH
	}

	var items []UnifiedMediaItem
	items = append(items, UnifiedMediaItem{
		ID:              cmtMakePrimaryItemID(workID, "vid", 0),
		Index:           0,
		Kind:            "video",
		FileID:          vid,
		Width:           max(0, dispW),
		Height:          max(0, dispH),
		PreviewURL:      coverURL,
		OriginalURL:     coverURL,
		ImageCandidates: coverCands,
		VideoCandidates: videoCands,
	})

	if coverURL != "" {
		cw, ch := coverW, coverH
		if cw <= 0 || ch <= 0 {
			cw, ch = dispW, dispH
		}
		items = append(items, UnifiedMediaItem{
			ID:              cmtMakePrimaryItemID(workID, "cov", 0),
			Index:           len(items),
			Kind:            "cover",
			FileID:          coverURI,
			Width:           max(0, cw),
			Height:          max(0, ch),
			PreviewURL:      coverURL,
			OriginalURL:     coverURL,
			ImageCandidates: coverCands,
		})
	}
	return items
}

func cmtBuildPrimaryGalleryOrLiveMediaItems(workID string, detail map[string]any, media *contract.MediaData) []UnifiedMediaItem {
	liveQueueByImg := make(map[string][]string, len(media.LivePhoto))
	for _, lp := range media.LivePhoto {
		imgKey := ToHTTPS(lp.Image)
		vidURL := EnsureVideoMimeType(ToHTTPS(lp.Video))
		if vidURL != "" {
			liveQueueByImg[imgKey] = append(liveQueueByImg[imgKey], vidURL)
		}
	}
	popLiveVideo := func(imgURL string) string {
		q := liveQueueByImg[imgURL]
		if len(q) == 0 {
			return ""
		}
		head := q[0]
		liveQueueByImg[imgURL] = q[1:]
		return head
	}

	rawImages := asSlice(detail["images"])
	if len(rawImages) == 0 {
		rawImages = asSlice(detail["image_list"])
	}

	var items []UnifiedMediaItem
	if len(rawImages) > 0 {
		slotIdx := 0
		for _, rawImg := range rawImages {
			imgMap := asMap(rawImg)
			if len(imgMap) == 0 {
				continue
			}
			topImgURL := pickImageListItemURL(imgMap)
			uri := strings.TrimSpace(asString(imgMap["uri"]))
			w, _ := asInt(imgMap["width"])
			h, _ := asInt(imgMap["height"])
			imgCands := cmtBuildPrimaryImageCandidates(imgMap, topImgURL)

			videoMap := asMap(imgMap["video"])
			var pairedLiveURL string
			if len(videoMap) > 0 {
				pairedLiveURL = popLiveVideo(topImgURL)
			}
			var liveStreams []StreamCandidate
			if pairedLiveURL != "" || len(videoMap) > 0 {
				liveStreams = cmtBuildPrimaryLiveStreams(pairedLiveURL, videoMap, w, h)
			}

			if len(liveStreams) > 0 {
				items = append(items, UnifiedMediaItem{
					ID:              cmtMakePrimaryItemID(workID, "live", slotIdx),
					Index:           len(items),
					Kind:            "live_photo",
					FileID:          uri,
					Width:           max(0, w),
					Height:          max(0, h),
					PreviewURL:      topImgURL,
					OriginalURL:     topImgURL,
					ImageCandidates: imgCands,
					VideoCandidates: liveStreams,
				})
				slotIdx++
			} else if topImgURL != "" {
				items = append(items, UnifiedMediaItem{
					ID:              cmtMakePrimaryItemID(workID, "img", slotIdx),
					Index:           len(items),
					Kind:            "image",
					FileID:          uri,
					Width:           max(0, w),
					Height:          max(0, h),
					PreviewURL:      topImgURL,
					OriginalURL:     topImgURL,
					ImageCandidates: imgCands,
				})
				slotIdx++
			}
		}
		if len(items) > 0 {
			return items
		}
	}

	// Fallback when `detail` is omitted or lacks raw `images` slice: build directly from `media.Images` & `media.LivePhoto`.
	if len(media.Images) > 0 {
		for i, rawImg := range media.Images {
			imgURL := ToHTTPS(rawImg)
			if imgURL == "" {
				continue
			}
			cands := []ImageCandidate{cmtMakeImageCandidate(imgURL, !cmtIsWatermarkedURL(imgURL))}
			pairedVid := popLiveVideo(imgURL)
			if pairedVid == "" && media.Type == contract.MediaTypeLive && i < len(media.LivePhoto) && strings.TrimSpace(media.LivePhoto[i].Image) == "" {
				pairedVid = EnsureVideoMimeType(ToHTTPS(media.LivePhoto[i].Video))
			}
			if pairedVid != "" {
				items = append(items, UnifiedMediaItem{
					ID:              cmtMakePrimaryItemID(workID, "live", i),
					Index:           len(items),
					Kind:            "live_photo",
					PreviewURL:      imgURL,
					OriginalURL:     imgURL,
					ImageCandidates: cands,
					VideoCandidates: []StreamCandidate{
						{
							URL:         pairedVid,
							BackupURLs:  []string{},
							Codec:       "h264",
							Format:      "mp4",
							Quality:     "original",
							QualityType: contract.QualityTypeOriginal,
							Original:    true,
							Watermarked: false,
						},
					},
				})
			} else {
				items = append(items, UnifiedMediaItem{
					ID:              cmtMakePrimaryItemID(workID, "img", i),
					Index:           len(items),
					Kind:            "image",
					PreviewURL:      imgURL,
					OriginalURL:     imgURL,
					ImageCandidates: cands,
				})
			}
		}
		return items
	}

	for i, lp := range media.LivePhoto {
		imgURL := ToHTTPS(lp.Image)
		vidURL := EnsureVideoMimeType(ToHTTPS(lp.Video))
		if imgURL == "" && vidURL == "" {
			continue
		}
		var cands []ImageCandidate
		if imgURL != "" {
			cands = []ImageCandidate{cmtMakeImageCandidate(imgURL, !cmtIsWatermarkedURL(imgURL))}
		}
		var vCands []StreamCandidate
		if vidURL != "" {
			vCands = []StreamCandidate{
				{
					URL:         vidURL,
					BackupURLs:  []string{},
					Codec:       "h264",
					Format:      "mp4",
					Quality:     "original",
					QualityType: contract.QualityTypeOriginal,
					Original:    true,
					Watermarked: false,
				},
			}
		}
		items = append(items, UnifiedMediaItem{
			ID:              cmtMakePrimaryItemID(workID, "live", i),
			Index:           len(items),
			Kind:            "live_photo",
			PreviewURL:      imgURL,
			OriginalURL:     imgURL,
			ImageCandidates: cands,
			VideoCandidates: vCands,
		})
	}
	return items
}

func cmtResolvePrimaryCover(detail map[string]any, fallbackCover string) (coverURL, coverURI string, width, height int, cands []ImageCandidate) {
	video := asMap(detail["video"])
	seen := make(map[string]bool)
	addCand := func(raw string, orig bool) {
		u := ToHTTPS(raw)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		cands = append(cands, cmtMakeImageCandidate(u, orig && !cmtIsWatermarkedURL(u)))
	}

	coverURL = ToHTTPS(firstNonEmpty(fallbackCover, pickCover(detail)))
	if coverURL != "" {
		addCand(coverURL, true)
	}

	for _, box := range []map[string]any{
		asMap(video["origin_cover"]),
		asMap(video["originCover"]),
		asMap(video["cover"]),
		asMap(detail["cover"]),
	} {
		if len(box) == 0 {
			continue
		}
		if coverURI == "" {
			coverURI = strings.TrimSpace(asString(box["uri"]))
		}
		if width <= 0 || height <= 0 {
			w, _ := asInt(box["width"])
			h, _ := asInt(box["height"])
			if w > 0 && h > 0 {
				width, height = w, h
			}
		}
		for _, u := range asStringSlice(box["url_list"]) {
			addCand(u, true)
		}
		for _, u := range asStringSlice(box["urlList"]) {
			addCand(u, true)
		}
	}
	if coverURL == "" && len(cands) > 0 {
		coverURL = cands[0].URL
	}
	return coverURL, coverURI, max(0, width), max(0, height), cands
}

func cmtBuildPrimaryImageCandidates(imgMap map[string]any, topURL string) []ImageCandidate {
	var cands []ImageCandidate
	seen := make(map[string]bool)
	add := func(raw string, orig bool) {
		u := ToHTTPS(raw)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		cands = append(cands, cmtMakeImageCandidate(u, orig && !cmtIsWatermarkedURL(u)))
	}
	if topURL != "" {
		add(topURL, true)
	}
	for _, u := range asStringSlice(imgMap["url_list"]) {
		add(u, true)
	}
	for _, u := range asStringSlice(imgMap["urlList"]) {
		add(u, true)
	}
	for _, u := range asStringSlice(imgMap["download_url_list"]) {
		add(u, false)
	}
	return cands
}

func cmtNormalizeLivePhotoDurationMS(dur float64) int64 {
	if dur <= 0 || math.IsNaN(dur) || math.IsInf(dur, 0) {
		return 0
	}
	if dur <= 60 {
		return int64(math.Round(dur * 1000))
	}
	return int64(math.Round(dur))
}

func cmtBuildPrimaryLiveStreams(resolvedVideoURL string, videoMap map[string]any, fallbackW, fallbackH int) []StreamCandidate {
	var durMS int64
	if durVal, ok := asFloat64(videoMap["duration"]); ok && durVal > 0 {
		durMS = cmtNormalizeLivePhotoDurationMS(durVal)
	}
	vw, _ := asInt(videoMap["width"])
	vh, _ := asInt(videoMap["height"])
	if vw <= 0 || vh <= 0 {
		playAddr := asMap(videoMap["play_addr"])
		vw, _ = asInt(playAddr["width"])
		vh, _ = asInt(playAddr["height"])
	}
	if vw <= 0 || vh <= 0 {
		vw, vh = fallbackW, fallbackH
	}

	tiers := extractVideoStreams(videoMap)
	tierByURL := make(map[string]contract.VideoBackupItem, len(tiers))
	for _, tier := range tiers {
		tu := EnsureVideoMimeType(ToHTTPS(tier.URL))
		if tu != "" {
			if _, exists := tierByURL[tu]; !exists {
				tierByURL[tu] = tier
			}
		}
	}

	var out []StreamCandidate
	seen := make(map[string]bool)
	if resolvedVideoURL != "" {
		norm := EnsureVideoMimeType(ToHTTPS(resolvedVideoURL))
		if norm != "" {
			seen[norm] = true
			if matched, ok := tierByURL[norm]; ok {
				sz := max(0, matched.Size)
				w, h := matched.Width, matched.Height
				if w <= 0 || h <= 0 {
					w, h = vw, vh
				}
				qual := firstNonEmpty(matched.Quality, matched.Label, "original")
				qType := matched.QualityType
				if qType == 0 {
					qType = contract.InferQualityType(qual, w, h)
				}
				isBitRateTier := matched.BitRate > 0 || matched.GearName != ""
				isOrig := (!isBitRateTier || strings.EqualFold(qual, "original")) && !cmtIsWatermarkedURL(norm)
				out = append(out, StreamCandidate{
					URL:         norm,
					BackupURLs:  []string{},
					Codec:       firstNonEmpty(matched.Codec, "h264"),
					Format:      firstNonEmpty(matched.Format, "mp4"),
					Quality:     qual,
					QualityType: qType,
					Width:       max(0, w),
					Height:      max(0, h),
					BitRate:     max(0, matched.BitRate),
					Size:        sz,
					SizeLabel:   firstNonEmpty(matched.SizeLabel, contract.FormatSize(sz)),
					DurationMS:  max(0, durMS),
					StreamDesc:  matched.GearName,
					Original:    isOrig,
					Watermarked: cmtIsWatermarkedURL(norm),
				})
			} else {
				out = append(out, StreamCandidate{
					URL:         norm,
					BackupURLs:  []string{},
					Codec:       "h264",
					Format:      "mp4",
					Quality:     "original",
					QualityType: contract.QualityTypeOriginal,
					Width:       max(0, vw),
					Height:      max(0, vh),
					DurationMS:  max(0, durMS),
					Original:    !cmtIsWatermarkedURL(norm),
					Watermarked: cmtIsWatermarkedURL(norm),
				})
			}
		}
	}

	for _, tier := range tiers {
		tu := EnsureVideoMimeType(ToHTTPS(tier.URL))
		if tu == "" || seen[tu] {
			continue
		}
		seen[tu] = true
		sz := max(0, tier.Size)
		w, h := tier.Width, tier.Height
		if w <= 0 || h <= 0 {
			w, h = vw, vh
		}
		qual := firstNonEmpty(tier.Quality, tier.Label, "original")
		qType := tier.QualityType
		if qType == 0 {
			qType = contract.InferQualityType(qual, w, h)
		}
		isBitRateTier := tier.BitRate > 0 || tier.GearName != ""
		isOrig := (!isBitRateTier || strings.EqualFold(qual, "original")) && !cmtIsWatermarkedURL(tu)
		out = append(out, StreamCandidate{
			URL:         tu,
			BackupURLs:  []string{},
			Codec:       firstNonEmpty(tier.Codec, "h264"),
			Format:      firstNonEmpty(tier.Format, "mp4"),
			Quality:     qual,
			QualityType: qType,
			Width:       max(0, w),
			Height:      max(0, h),
			BitRate:     max(0, tier.BitRate),
			Size:        sz,
			SizeLabel:   firstNonEmpty(tier.SizeLabel, contract.FormatSize(sz)),
			DurationMS:  max(0, durMS),
			StreamDesc:  tier.GearName,
			Original:    isOrig,
			Watermarked: cmtIsWatermarkedURL(tu),
		})
	}
	return out
}

func cmtMakePrimaryItemID(workID, tag string, idx int) string {
	if workID == "" {
		return tag + "_" + strconv.Itoa(idx)
	}
	return workID + "_" + tag + "_" + strconv.Itoa(idx)
}

func cmtMakeCommentItemID(workID, tag, cid string, subIdx, fallbackIdx int) string {
	if cid == "" {
		return cmtMakePrimaryItemID(workID, tag, fallbackIdx)
	}
	base := firstNonEmpty(workID, "aweme")
	return base + "_" + tag + "_" + cid + "_" + strconv.Itoa(subIdx)
}

// --- Browser Async JS Comment & Sub-Reply Fetcher (`aid=1128` + `/aweme/v2/web/comment/list/reply/`) ---

// buildDouyinCommentFetchJS constructs the same-origin async Promise JS expression executed inside
// `https://www.douyin.com/video/<awemeID>`.
// Critical empirical protocol guarantees (#7):
//   - Uses `aid=1128&device_platform=android&version_code=340000&version_name=34.0.0&count=50` on
//     `/aweme/v1/web/comment/list/` so all comment Live Photos (`image_list[i].live_video`) are unlocked
//     (`aid=6383` hides all Live Photo comments server-side!).
//   - Uses `/aweme/v2/web/comment/list/reply/` with `aid=1128&device_platform=android` and bounded concurrency (3)
//     for sub-replies (`v1` hangs in guest mode due to Douyin frontend login-guide interceptor!).
//   - Checks `bdturing-verify` response headers and visible captcha DOM (excluding hidden `0x0` `#nocaptcha-container`),
//     halting immediately if risk verification is requested without ever attempting to solve or bypass any CAPTCHA.
func buildDouyinCommentFetchJS(awemeID string, maxPages int, paginateAll bool, softDeadlineMS int64, softDeadlineUnixMS ...int64) string {
	if maxPages <= 0 {
		maxPages = defaultDouyinCommentMaxPages
	}
	if maxPages > maxAllowedDouyinCommentMaxPages {
		maxPages = maxAllowedDouyinCommentMaxPages
	}
	if softDeadlineMS <= 0 {
		softDeadlineMS = defaultDouyinCommentSoftDeadlineMS
	} else if softDeadlineMS < minDouyinCommentSoftDeadlineMS {
		softDeadlineMS = minDouyinCommentSoftDeadlineMS
	}
	var absDeadlineUnixMS int64
	if len(softDeadlineUnixMS) > 0 && softDeadlineUnixMS[0] > 0 {
		absDeadlineUnixMS = softDeadlineUnixMS[0]
	}
	awemeIDJSON, _ := json.Marshal(awemeID)
	limitPages := maxPages
	if !paginateAll {
		limitPages = 1
	}

	return fmt.Sprintf(`(async () => {
	const awemeId = %s;
	const limitPages = %d;
	const fetchReplies = true;
	const softDeadlineMS = %d;
	const softDeadlineUnixMS = %d;
	const now0 = Date.now();
	const deadlineAt = (softDeadlineUnixMS > 0 && now0 > 1e12)
		? Math.min(now0 + softDeadlineMS, Math.max(now0 + 1000, softDeadlineUnixMS))
		: (now0 + softDeadlineMS);
	const remainingBudgetMS = () => deadlineAt - Date.now();
	const replyConcurrency = 3;
	const maxReplyPagesPerRoot = 10;
	const maxTotalReplyRequests = Math.max(60, limitPages * 15);
	const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

	const isCaptchaVisible = () => {
		if (typeof document === 'undefined' || !document.querySelectorAll) return false;
		const nodes = document.querySelectorAll('.captcha_verify_container, #captcha_container');
		for (const el of nodes) {
			if (!el || el.id === 'nocaptcha-container') continue;
			if ((el.offsetWidth || 0) > 10 && (el.offsetHeight || 0) > 10) return true;
		}
		return false;
	};

	let riskBlocked = false;
	let truncatedByBudget = false;
	let loginRequired = false;
	let invalidResponse = false;
	let lastStatusCode = 0;

	const isValidCommentPayload = (d) => Boolean(d && typeof d === 'object' && ('status_code' in d || Array.isArray(d.comments)));

	const fetchSignedJSON = async (pathURL, emptyRetries) => {
		const retries = typeof emptyRetries === 'number' ? emptyRetries : (emptyRetries ? 1 : 0);
		const attempts = 1 + Math.max(0, retries);
		for (let attempt = 0; attempt < attempts; attempt++) {
			if (riskBlocked || isCaptchaVisible()) {
				riskBlocked = true;
				return { risk_blocked: true };
			}
			const remBefore = remainingBudgetMS();
			if (remBefore <= 0) {
				truncatedByBudget = true;
				return { truncated_by_budget: true };
			}
			const reqTimeoutMS = Math.max(500, Math.min(10000, remBefore));
			const ctrl = typeof AbortController !== 'undefined' ? new AbortController() : null;
			const timer = ctrl ? setTimeout(() => ctrl.abort(), reqTimeoutMS) : null;
			let text = '';
			try {
				const opts = {
					method: 'GET',
					credentials: 'include',
					headers: { 'Accept': 'application/json, text/plain, */*' }
				};
				if (ctrl) opts.signal = ctrl.signal;
				const resp = await window.fetch(pathURL, opts);
				if (resp && resp.headers && typeof resp.headers.get === 'function') {
					const verifyHdr = resp.headers.get('bdturing-verify') || resp.headers.get('x-vc-bdturing-parameters') || '';
					if (String(verifyHdr).trim() !== '') {
						riskBlocked = true;
						return { risk_blocked: true };
					}
				}
				if (!resp || resp.status === 403 || resp.status === 429) {
					if (resp && resp.status === 429) riskBlocked = true;
					return null;
				}
				text = await resp.text();
			} catch (_) {
				if (remainingBudgetMS() <= 0) {
					truncatedByBudget = true;
					return { truncated_by_budget: true };
				}
				return null;
			} finally {
				if (timer) clearTimeout(timer);
			}
			const trimmed = String(text || '').trim();
			if (!trimmed) {
				if (attempt + 1 < attempts) {
					if (remainingBudgetMS() <= 350) {
						truncatedByBudget = true;
						return { truncated_by_budget: true };
					}
					await sleep(350);
					continue;
				}
				return null;
			}
			try {
				return JSON.parse(trimmed);
			} catch (_) {
				return null;
			}
		}
		return null;
	};

	const pages = [];
	const replies = {};
	const exhaustedReplies = {};
	let cursor = 0;
	let hasMore = false;

	for (let pageIdx = 0; pageIdx < limitPages; pageIdx++) {
		if (riskBlocked || isCaptchaVisible()) {
			riskBlocked = true;
			break;
		}
		if (pageIdx > 0 && remainingBudgetMS() <= 0) {
			truncatedByBudget = true;
			break;
		}
		const listURL = '/aweme/v1/web/comment/list/?device_platform=android&aid=1128&version_code=340000&version_name=34.0.0'
			+ '&aweme_id=' + encodeURIComponent(awemeId)
			+ '&cursor=' + encodeURIComponent(String(cursor))
			+ '&count=50&item_type=0';

		const data = await fetchSignedJSON(listURL, pageIdx === 0 ? 2 : 0);
		if (!data || data.risk_blocked || data.truncated_by_budget) {
			if (!data && !riskBlocked && !truncatedByBudget) {
				invalidResponse = true;
				hasMore = true;
			}
			break;
		}
		if (!isValidCommentPayload(data)) {
			invalidResponse = true;
			hasMore = true;
			break;
		}
		const sc = ('status_code' in data && data.status_code !== null && data.status_code !== undefined)
			? Number(data.status_code)
			: 0;
		if (!Number.isFinite(sc)) {
			invalidResponse = true;
			hasMore = true;
			break;
		}
		lastStatusCode = sc;
		if (sc !== 0) {
			if (sc === 8) loginRequired = true;
			else invalidResponse = true;
			hasMore = true;
			break;
		}

		const cmts = Array.isArray(data.comments) ? data.comments : [];
		hasMore = Boolean(data.has_more === 1 || data.has_more === true || data.has_more === '1');
		const nextCursor = Number(data.cursor);
		const stopEarly = !hasMore || cmts.length === 0 || !Number.isFinite(nextCursor) || nextCursor <= cursor;
		if (stopEarly) {
			hasMore = false;
		}
		pages.push({
			status_code: 0,
			comments: cmts,
			cursor: Number.isFinite(nextCursor) ? nextCursor : 0,
			has_more: hasMore ? 1 : 0,
			total: data.total || 0
		});

		if (stopEarly) {
			break;
		}
		cursor = nextCursor;
		if (pageIdx + 1 < limitPages) {
			if (remainingBudgetMS() <= 80) {
				truncatedByBudget = true;
				break;
			}
			await sleep(80);
		}
	}

	let subHasMore = false;
	if (fetchReplies && !riskBlocked && !truncatedByBudget && pages.length > 0) {
		const replyTargets = [];
		const seenRoot = new Set();
		for (const p of pages) {
			for (const c of (p.comments || [])) {
				if (!c) continue;
				const cid = String(c.cid || c.comment_id || c.id || '').trim();
				const totalReply = Number(c.reply_comment_total || 0);
				if (cid && totalReply > 0 && !seenRoot.has(cid)) {
					seenRoot.add(cid);
					replyTargets.push(cid);
				}
			}
		}

		if (replyTargets.length > 0 && remainingBudgetMS() <= 0) {
			truncatedByBudget = true;
			subHasMore = true;
		}

		let nextTargetIdx = 0;
		let totalReplyReqs = 0;

		const runReplyWorker = async () => {
			while (!riskBlocked && !truncatedByBudget) {
				if (nextTargetIdx >= replyTargets.length) break;
				if (remainingBudgetMS() <= 0) {
					truncatedByBudget = true;
					subHasMore = true;
					break;
				}
				const idx = nextTargetIdx++;
				if (idx >= replyTargets.length) break;
				const cid = replyTargets[idx];
				let rCursor = 0;
				let rHasMore = true;
				let rPages = 0;
				const collected = [];

				while (rHasMore && rPages < maxReplyPagesPerRoot && !riskBlocked && !truncatedByBudget) {
					if (remainingBudgetMS() <= 0) {
						truncatedByBudget = true;
						subHasMore = true;
						break;
					}
					if (totalReplyReqs >= maxTotalReplyRequests) {
						subHasMore = true;
						break;
					}
					totalReplyReqs++;
					const replyURL = '/aweme/v2/web/comment/list/reply/?device_platform=android&aid=1128&version_code=340000&version_name=34.0.0'
						+ '&item_id=' + encodeURIComponent(awemeId)
						+ '&comment_id=' + encodeURIComponent(cid)
						+ '&cursor=' + encodeURIComponent(String(rCursor))
						+ '&count=20&item_type=0';

					const rData = await fetchSignedJSON(replyURL, true);
					if (!rData || rData.risk_blocked || rData.truncated_by_budget) {
						rHasMore = true;
						subHasMore = true;
						break;
					}
					if (!isValidCommentPayload(rData)) {
						rHasMore = true;
						subHasMore = true;
						break;
					}
					const rsc = ('status_code' in rData && rData.status_code !== null && rData.status_code !== undefined)
						? Number(rData.status_code)
						: 0;
					if (!Number.isFinite(rsc) || rsc !== 0) {
						if (rsc === 8) loginRequired = true;
						rHasMore = true;
						subHasMore = true;
						break;
					}
					const subCmts = Array.isArray(rData.comments) ? rData.comments : [];
					for (const sc of subCmts) {
						collected.push(sc);
					}
					rPages++;
					rHasMore = Boolean(rData.has_more === 1 || rData.has_more === true || rData.has_more === '1');
					const nextRCursor = Number(rData.cursor);
					if (!rHasMore || subCmts.length === 0 || !Number.isFinite(nextRCursor) || nextRCursor <= rCursor) {
						rHasMore = false;
						break;
					}
					rCursor = nextRCursor;
					if (rHasMore && rPages < maxReplyPagesPerRoot) {
						if (remainingBudgetMS() <= 60) {
							truncatedByBudget = true;
							subHasMore = true;
							break;
						}
						await sleep(60);
					}
				}

				if (collected.length > 0) {
					replies[cid] = collected;
				}
				if (!rHasMore && !riskBlocked) {
					exhaustedReplies[cid] = true;
				} else if (rHasMore || truncatedByBudget) {
					subHasMore = true;
				}
			}
		};

		const workers = [];
		const workerCount = truncatedByBudget ? 0 : Math.min(replyConcurrency, replyTargets.length);
		for (let w = 0; w < workerCount; w++) {
			workers.push(runReplyWorker());
		}
		if (workers.length > 0) {
			await Promise.all(workers);
		}
		if (truncatedByBudget && nextTargetIdx < replyTargets.length) {
			subHasMore = true;
		}
	}

	let errorReason = '';
	if (riskBlocked) {
		errorReason = 'captcha_required';
	} else if (loginRequired) {
		errorReason = 'login_required';
	} else if (truncatedByBudget) {
		errorReason = 'timeout';
	} else if (invalidResponse) {
		errorReason = 'invalid_response';
	}

	return JSON.stringify({
		loaded: pages.length > 0,
		has_more: Boolean(hasMore || subHasMore || riskBlocked || truncatedByBudget || loginRequired || invalidResponse),
		truncated_by_budget: truncatedByBudget,
		risk_blocked: riskBlocked,
		status_code: lastStatusCode,
		error_reason: errorReason,
		pages: pages,
		replies: replies,
		exhausted_replies: exhaustedReplies
	});
})()`, string(awemeIDJSON), limitPages, softDeadlineMS, absDeadlineUnixMS)
}

// --- Pure HTTP Fallback (`iesdouyin.com/web/api/v2/comment/list/`) ---

func fetchIESDouyinFallbackComments(ctx context.Context, client *httpx.Client, awemeID string) decodedDouyinCommentsBatch {
	var empty decodedDouyinCommentsBatch
	if client == nil || strings.TrimSpace(awemeID) == "" {
		return empty
	}

	subCtx, cancel := cmtWithBoundedTimeout(ctx, douyinIESFallbackTimeout)
	defer cancel()

	endpoint := defaultIESCommentFallbackAPI + "?aweme_id=" + url.QueryEscape(awemeID) + "&cursor=0&count=20"
	body, status, _, err := client.GetBytes(subCtx, endpoint, map[string]string{
		"User-Agent": DetailMobileUA,
		"Accept":     "application/json, text/plain, */*",
		"Referer":    "https://www.iesdouyin.com/share/video/" + url.PathEscape(awemeID) + "/",
	}, 4<<20)
	if err != nil || status < 200 || status >= 300 || len(bytes.TrimSpace(body)) == 0 {
		return empty
	}
	return decodeDouyinCommentsPayload(body)
}

// --- Offline & Online Comment Payload Decoder ---

type decodedDouyinCommentsBatch struct {
	nodes          []dyCommentNode
	repliesByRoot  map[string][]dyCommentNode
	exhaustedRoots map[string]bool
	loaded         bool
	hasMore        bool
	errorReason    string
}

func decodeDouyinCommentsPayload(raw []byte) decodedDouyinCommentsBatch {
	out := decodedDouyinCommentsBatch{
		repliesByRoot:  make(map[string][]dyCommentNode),
		exhaustedRoots: make(map[string]bool),
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return out
	}

	if trimmed[0] == '{' {
		cmtDecodeObjectIntoBatch(trimmed, &out)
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

		firstElem := bytes.TrimSpace(elemList[0])
		isEnvelopeArray := false
		if len(firstElem) > 0 && firstElem[0] == '{' {
			var probe map[string]json.RawMessage
			if json.Unmarshal(firstElem, &probe) == nil {
				_, hasComments := probe["comments"]
				_, hasList := probe["list"]
				_, hasData := probe["data"]
				_, hasPages := probe["pages"]
				_, hasCID := probe["cid"]
				_, hasID := probe["id"]
				_, hasText := probe["text"]
				_, hasContent := probe["content"]
				if (hasComments || hasList || hasData || hasPages) && !hasCID && !hasID && !hasText && !hasContent {
					isEnvelopeArray = true
				}
			}
		}

		if isEnvelopeArray {
			topHasMore := false
			subHasMoreByRoot := make(map[string]bool)
			for _, elem := range elemList {
				eb := bytes.TrimSpace(elem)
				if len(eb) == 0 || eb[0] != '{' {
					continue
				}
				var subOut decodedDouyinCommentsBatch
				subOut.repliesByRoot = make(map[string][]dyCommentNode)
				subOut.exhaustedRoots = make(map[string]bool)
				rootID := cmtDecodeObjectIntoBatch(eb, &subOut)
				if subOut.loaded {
					out.loaded = true
				}
				if out.errorReason == "" && subOut.errorReason != "" {
					out.errorReason = subOut.errorReason
				}
				if rootID != "" {
					out.repliesByRoot[rootID] = append(out.repliesByRoot[rootID], subOut.nodes...)
					subHasMoreByRoot[rootID] = subOut.hasMore
					if subOut.hasMore {
						delete(out.exhaustedRoots, rootID)
					} else if subOut.loaded {
						out.exhaustedRoots[rootID] = true
					}
				} else {
					out.nodes = append(out.nodes, subOut.nodes...)
					for k, v := range subOut.repliesByRoot {
						out.repliesByRoot[k] = append(out.repliesByRoot[k], v...)
					}
					for k, v := range subOut.exhaustedRoots {
						if v {
							out.exhaustedRoots[k] = true
						}
					}
					topHasMore = subOut.hasMore
				}
			}
			anySubHasMore := false
			for _, hm := range subHasMoreByRoot {
				if hm {
					anySubHasMore = true
					break
				}
			}
			out.hasMore = topHasMore || anySubHasMore
			return out
		}

		var directNodes []dyCommentNode
		if err := json.Unmarshal(trimmed, &directNodes); err == nil {
			out.nodes = directNodes
			out.loaded = true
		}
	}
	return out
}

func resolveEnvelopeErrorReason(target *dyCommentBatchEnvelope) string {
	if target == nil {
		return ""
	}
	if er := target.ErrorReason.trim(); er != "" {
		return er
	}
	if bool(target.RiskBlocked) {
		return "captcha_required"
	}
	if target.StatusCode != nil && int64(*target.StatusCode) == 8 {
		return "login_required"
	}
	if bool(target.TruncatedByBudget) {
		return "timeout"
	}
	return ""
}

func cmtDecodeObjectIntoBatch(objBytes []byte, out *decodedDouyinCommentsBatch) string {
	var env dyCommentBatchEnvelope
	if err := json.Unmarshal(objBytes, &env); err != nil {
		return ""
	}
	target := &env
	rawCheck := objBytes
	if env.Data != nil {
		target = env.Data
		var rawMap map[string]json.RawMessage
		if json.Unmarshal(objBytes, &rawMap) == nil {
			if d, ok := rawMap["data"]; ok && len(bytes.TrimSpace(d)) > 0 {
				rawCheck = bytes.TrimSpace(d)
			}
		}
	}

	if er := resolveEnvelopeErrorReason(target); er != "" && out.errorReason == "" {
		out.errorReason = er
	}

	if target.StatusCode != nil && int64(*target.StatusCode) != 0 && len(target.Pages) == 0 && len(target.Comments) == 0 && len(target.List) == 0 {
		if out.errorReason == "" {
			if int64(*target.StatusCode) == 8 {
				out.errorReason = "login_required"
			} else {
				out.errorReason = "invalid_response"
			}
		}
		out.hasMore = true
		return ""
	}

	// 1. Multi-page `{pages: [...], replies: {...}}` batch envelope (BrowserEval output & offline `comments_data`).
	if len(target.Pages) > 0 || len(target.Replies) > 0 {
		lastPageHasMore := false
		pageSubHasMoreByRoot := make(map[string]bool)
		for _, pRaw := range target.Pages {
			pb := bytes.TrimSpace(pRaw)
			if len(pb) == 0 {
				continue
			}
			if pb[0] == '{' {
				var pageBatch decodedDouyinCommentsBatch
				pageBatch.repliesByRoot = make(map[string][]dyCommentNode)
				pageBatch.exhaustedRoots = make(map[string]bool)
				pageRootID := cmtDecodeObjectIntoBatch(pb, &pageBatch)
				if pageBatch.loaded {
					out.loaded = true
				}
				if out.errorReason == "" && pageBatch.errorReason != "" {
					out.errorReason = pageBatch.errorReason
				}
				if pageRootID != "" {
					out.repliesByRoot[pageRootID] = append(out.repliesByRoot[pageRootID], pageBatch.nodes...)
					pageSubHasMoreByRoot[pageRootID] = pageBatch.hasMore
					if pageBatch.hasMore {
						delete(out.exhaustedRoots, pageRootID)
					} else if pageBatch.loaded {
						out.exhaustedRoots[pageRootID] = true
					}
				} else {
					out.nodes = append(out.nodes, pageBatch.nodes...)
					lastPageHasMore = pageBatch.hasMore
				}
				for k, v := range pageBatch.repliesByRoot {
					out.repliesByRoot[k] = append(out.repliesByRoot[k], v...)
				}
				for k, v := range pageBatch.exhaustedRoots {
					if v {
						out.exhaustedRoots[k] = true
					}
				}
			} else if pb[0] == '[' {
				var pageNodes []dyCommentNode
				if json.Unmarshal(pb, &pageNodes) == nil {
					out.loaded = true
					out.nodes = append(out.nodes, pageNodes...)
				}
			}
		}

		anyReplyHasMore := false
		for _, hm := range pageSubHasMoreByRoot {
			if hm {
				anyReplyHasMore = true
				break
			}
		}
		for rootCID, rRaw := range target.Replies {
			rootCID = strings.TrimSpace(rootCID)
			rb := bytes.TrimSpace(rRaw)
			if rootCID == "" || len(rb) == 0 || bytes.Equal(rb, []byte("null")) {
				continue
			}
			rBatch := decodeDouyinCommentsPayload(rb)
			if len(rBatch.nodes) > 0 {
				out.repliesByRoot[rootCID] = append(out.repliesByRoot[rootCID], rBatch.nodes...)
			}
			if rBatch.hasMore {
				anyReplyHasMore = true
			} else if rBatch.loaded && rb[0] == '{' {
				out.exhaustedRoots[rootCID] = true
			}
		}
		for k, v := range target.ExhaustedReplies {
			if v {
				out.exhaustedRoots[k] = true
			} else {
				delete(out.exhaustedRoots, k)
			}
		}

		if target.Loaded != nil {
			out.loaded = bool(*target.Loaded)
		} else if len(target.Replies) > 0 && len(target.Pages) == 0 {
			out.loaded = true
		}
		out.hasMore = lastPageHasMore || anyReplyHasMore || bool(target.RiskBlocked) || bool(target.TruncatedByBudget)
		if target.HasMore != nil && bool(*target.HasMore) {
			out.hasMore = true
		}
		if target.HasMore2 != nil && bool(*target.HasMore2) {
			out.hasMore = true
		}
		return ""
	}

	// 2. Single-page `{comments: [...], has_more: 1, total: ...}` envelope.
	if len(target.Comments) > 0 {
		out.nodes = target.Comments
	} else if len(target.List) > 0 {
		out.nodes = target.List
	}

	var rawKeys map[string]json.RawMessage
	if json.Unmarshal(rawCheck, &rawKeys) == nil {
		_, hasCmts := rawKeys["comments"]
		_, hasList := rawKeys["list"]
		if hasCmts || hasList {
			out.loaded = true
		}
	}
	if target.Loaded != nil {
		out.loaded = bool(*target.Loaded)
	}

	if target.HasMore != nil && bool(*target.HasMore) {
		out.hasMore = true
	}
	if target.HasMore2 != nil && bool(*target.HasMore2) {
		out.hasMore = true
	}
	if int(target.Total) > len(out.nodes) && len(out.nodes) > 0 && target.HasMore == nil && target.HasMore2 == nil {
		out.hasMore = true
	}
	if bool(target.RiskBlocked) || bool(target.TruncatedByBudget) {
		out.hasMore = true
	}

	rootID := firstNonEmpty(target.RootCommentID.trim(), target.CommentID.trim(), target.ReplyID.trim())
	if rootID == "0" {
		rootID = ""
	}
	return rootID
}

// --- Comment Records, Normal Images & Live Photos Extraction (6-Layer Security Filter) ---

func extractDouyinCommentMediaAndRecords(
	batch decodedDouyinCommentsBatch,
	expectedAwemeID string,
	startIdx int,
	source string,
) ([]UnifiedMediaItem, []CommentItem, CommentStatus) {
	status := CommentStatus{
		Requested:   true,
		Loaded:      batch.loaded,
		HasMore:     batch.hasMore,
		Source:      source,
		ErrorReason: batch.errorReason,
	}
	if len(batch.nodes) == 0 && len(batch.repliesByRoot) == 0 {
		return nil, nil, status
	}

	var mediaOut []UnifiedMediaItem
	seenMediaKey := make(map[string]string)
	seenCommentID := make(map[string]bool)
	topRecordByID := make(map[string]*CommentItem)
	var topRecords []*CommentItem
	nextIdx := startIdx

	appendRecMediaID := func(rec *CommentItem, itemID string) {
		if rec == nil || itemID == "" {
			return
		}
		for _, existing := range rec.MediaIDs {
			if existing == itemID {
				return
			}
		}
		rec.MediaIDs = append(rec.MediaIDs, itemID)
	}

	extractNodeMedia := func(c dyCommentNode, cid, uid, uname, content string, rec *CommentItem) {
		meta := &CommentMediaMeta{
			CommentID: cid,
			UserID:    uid,
			UserName:  uname,
			Content:   content,
		}
		// Layer 3: Explicitly ignore `c.Sticker` — only inspect `image_list` (and reject any sticker-tagged URL inside).
		images := c.resolvedImages()
		for subIdx, img := range images {
			item, dedupKey, ok := cmtBuildCommentMediaItem(img, expectedAwemeID, cid, subIdx, len(mediaOut), nextIdx, meta)
			if !ok {
				continue
			}
			// Layer 5: Canonical URI/URL deduplication across L1 and L2 comments (preserving MediaIDs linkage).
			if existingID, exists := seenMediaKey[dedupKey]; exists {
				appendRecMediaID(rec, existingID)
				continue
			}
			// Layer 6: Enforce 200 comment media items hard cap and surface truncation via HasMore.
			if len(mediaOut) >= maxDouyinCommentMediaItems {
				status.HasMore = true
				continue
			}
			seenMediaKey[dedupKey] = item.ID

			if item.Kind == "comment_live_photo" {
				status.LivePhotoCount++
			}
			status.PictureCount++

			appendRecMediaID(rec, item.ID)

			mediaOut = append(mediaOut, item)
			nextIdx++
		}
	}

	buildSingleRecord := func(c dyCommentNode, isSub bool) *CommentItem {
		cAwemeID := c.resolvedAwemeID()
		if expectedAwemeID != "" && cAwemeID != "" && cAwemeID != expectedAwemeID {
			return nil
		}

		cid := c.resolvedID()
		if cid != "" {
			seenCommentID[cid] = true
		}

		u := c.resolvedUser()
		uid := u.resolvedID()
		uname := u.resolvedName()
		uavatar := u.resolvedAvatar()
		content := firstNonEmpty(c.Text.trim(), c.Content.trim())

		likeCnt := int64(c.DiggCount)
		if likeCnt == 0 {
			likeCnt = int64(c.DiggCount2)
		}
		if likeCnt == 0 {
			likeCnt = int64(c.LikeCount)
		}
		if likeCnt == 0 {
			likeCnt = int64(c.LikeCount2)
		}
		likeCnt = max(0, likeCnt)

		rawTS := int64(c.CreateTime)
		if rawTS <= 0 {
			rawTS = int64(c.CreateTime2)
		}
		tsSec := contract.NormalizeUnixSeconds(rawTS)
		pubTime := ""
		if tsSec > 0 {
			pubTime = contract.FormatPublishTime(tsSec)
		}

		ipLoc := firstNonEmpty(c.IPLabel.trim(), c.IPLabel2.trim(), c.IPLocation.trim(), c.IPLocation2.trim())
		replyTo := c.resolvedReplyToID()
		if replyTo == cid {
			replyTo = ""
		}

		rec := &CommentItem{
			CommentID:   cid,
			UserID:      uid,
			UserName:    uname,
			Avatar:      uavatar,
			Content:     content,
			LikeCount:   likeCnt,
			CreateTime:  tsSec,
			PublishTime: pubTime,
			IPLocation:  ipLoc,
			ReplyToID:   replyTo,
		}
		extractNodeMedia(c, cid, uid, uname, content, rec)
		return rec
	}

	consumedReplyRoots := make(map[string]bool, len(batch.repliesByRoot))
	for _, c := range batch.nodes {
		cid := c.resolvedID()
		var rec *CommentItem
		isNewTop := false
		if cid != "" {
			rec = topRecordByID[cid]
		}
		if rec == nil {
			rec = buildSingleRecord(c, false)
			if rec == nil {
				continue
			}
			isNewTop = true
			if cid != "" {
				topRecordByID[cid] = rec
			}
		} else {
			u := c.resolvedUser()
			extractNodeMedia(c, cid, u.resolvedID(), u.resolvedName(), firstNonEmpty(c.Text.trim(), c.Content.trim()), rec)
		}

		// Merge fetched `/aweme/v2/web/comment/list/reply/` replies first (full payloads with `image_list`/`live_video`),
		// followed by any inline `reply_comment` / `sub_comments` items not already present.
		var mergedSubs []dyCommentNode
		seenSubCID := make(map[string]bool)
		for _, existingSub := range rec.SubComments {
			if existingSub.CommentID != "" {
				seenSubCID[existingSub.CommentID] = true
			}
		}
		if cid != "" {
			if fetchedList, hasRoot := batch.repliesByRoot[cid]; hasRoot {
				consumedReplyRoots[cid] = true
				for _, fetchedSub := range fetchedList {
					scid := fetchedSub.resolvedID()
					if scid != "" && seenSubCID[scid] {
						continue
					}
					if scid != "" {
						seenSubCID[scid] = true
					}
					mergedSubs = append(mergedSubs, fetchedSub)
				}
			}
		}
		for _, inlineSub := range c.resolvedInlineReplies() {
			scid := inlineSub.resolvedID()
			if scid != "" && seenSubCID[scid] {
				continue
			}
			if scid != "" {
				seenSubCID[scid] = true
			}
			mergedSubs = append(mergedSubs, inlineSub)
		}

		for _, subNode := range mergedSubs {
			subRec := buildSingleRecord(subNode, true)
			if subRec == nil {
				continue
			}
			if subRec.ReplyToID == "" && cid != "" {
				subRec.ReplyToID = cid
			}
			rec.SubComments = append(rec.SubComments, *subRec)
		}

		expectedTotalReplies := int(c.ReplyCommentTotal)
		if expectedTotalReplies == 0 {
			expectedTotalReplies = int(c.SubCommentCount)
		}
		if expectedTotalReplies > len(rec.SubComments) && !(cid != "" && batch.exhaustedRoots[cid]) {
			status.HasMore = true
		}

		if isNewTop {
			topRecords = append(topRecords, rec)
		}
	}

	// Preserve any standalone reply batches whose parent L1 comment was not included in `batch.nodes`.
	if len(batch.repliesByRoot) > len(consumedReplyRoots) {
		orphanRoots := make([]string, 0, len(batch.repliesByRoot))
		for rootCID := range batch.repliesByRoot {
			if !consumedReplyRoots[rootCID] {
				orphanRoots = append(orphanRoots, rootCID)
			}
		}
		sort.Strings(orphanRoots)
		for _, rootCID := range orphanRoots {
			for _, subNode := range batch.repliesByRoot[rootCID] {
				subRec := buildSingleRecord(subNode, true)
				if subRec == nil {
					continue
				}
				if subRec.ReplyToID == "" {
					subRec.ReplyToID = rootCID
				}
				topRecords = append(topRecords, subRec)
			}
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
	return mediaOut, commentsOut, status
}

func cmtBuildCommentMediaItem(
	img dyCommentImageItem,
	awemeID string,
	cid string,
	subIdx int,
	seqIdx int,
	itemIndex int,
	meta *CommentMediaMeta,
) (UnifiedMediaItem, string, bool) {
	// Resolve static image candidates & preview (Layers 1, 2, 3, 4).
	originBox := img.OriginURL
	if len(originBox.urls()) == 0 {
		originBox = img.OriginURL2
	}
	mediumBox := img.MediumURL
	if len(mediumBox.urls()) == 0 {
		mediumBox = img.MediumURL2
	}
	cropBox := img.CropURL
	if len(cropBox.urls()) == 0 {
		cropBox = img.CropURL2
	}
	thumbBox := img.ThumbURL
	if len(thumbBox.urls()) == 0 {
		thumbBox = img.ThumbURL2
	}

	originURLs := cmtFilterTrustedURLs(originBox.urls(), false)
	if len(originURLs) == 0 {
		var directRaw []string
		for _, u := range img.URLList {
			directRaw = append(directRaw, u.trim())
		}
		for _, u := range img.URLList2 {
			directRaw = append(directRaw, u.trim())
		}
		if s := img.URL.trim(); s != "" {
			directRaw = append(directRaw, s)
		}
		for _, u := range cmtFilterTrustedURLs(directRaw, false) {
			if !cmtIsWatermarkedURL(u) {
				originURLs = append(originURLs, u)
			}
		}
	}

	mediumURLs := cmtFilterTrustedURLs(mediumBox.urls(), false)
	cropURLs := cmtFilterTrustedURLs(cropBox.urls(), false)
	thumbURLs := cmtFilterTrustedURLs(thumbBox.urls(), false)
	downloadURLs := cmtFilterTrustedURLs(img.DownloadURL.urls(), false)

	var imgCands []ImageCandidate
	seenImgURL := make(map[string]bool)
	addImgCand := func(u string, orig bool) {
		if u == "" || seenImgURL[u] {
			return
		}
		seenImgURL[u] = true
		imgCands = append(imgCands, cmtMakeImageCandidate(u, orig))
	}

	var origURL string
	if len(originURLs) > 0 {
		origURL = originURLs[0]
		for _, u := range originURLs {
			addImgCand(u, true)
		}
		for _, u := range mediumURLs {
			addImgCand(u, false)
		}
		for _, u := range cropURLs {
			addImgCand(u, false)
		}
	} else {
		// Only fall back to non-original medium/crop or watermarked `download_url` (`sc=watermark`) when `origin_url` is absent.
		for _, u := range mediumURLs {
			addImgCand(u, false)
		}
		for _, u := range cropURLs {
			addImgCand(u, false)
		}
		for _, u := range thumbURLs {
			addImgCand(u, false)
		}
		for _, u := range downloadURLs {
			addImgCand(u, false)
		}
	}

	previewURL := firstNonEmpty(
		cmtFirstOf(mediumURLs),
		cmtFirstOf(cropURLs),
		cmtFirstOf(thumbURLs),
		origURL,
		cmtFirstOf(downloadURLs),
	)

	fileID := firstNonEmpty(
		originBox.URI.trim(),
		img.URI.trim(),
		mediumBox.URI.trim(),
		cropBox.URI.trim(),
		thumbBox.URI.trim(),
		img.DownloadURL.URI.trim(),
	)
	if cmtIsStickerMarker(fileID) {
		return UnifiedMediaItem{}, "", false
	}

	width, height := cmtResolveCommentImageDims(img, originBox, mediumBox, cropBox, thumbBox)

	// Resolve Live Photo video candidates from `image_list[i].live_video` (or `image_list[i].video` fallback).
	liveStreams := cmtExtractCommentLivePhotoStreams(img, width, height)

	if len(imgCands) == 0 && len(liveStreams) == 0 {
		return UnifiedMediaItem{}, "", false
	}

	kind := "comment_image"
	idTag := "cmt"
	if len(liveStreams) > 0 {
		kind = "comment_live_photo"
		idTag = "cmtlive"
	}

	dedupKey := cmtCanonicalMediaDedupKey(fileID, origURL, previewURL, liveStreams)
	if dedupKey == "" {
		return UnifiedMediaItem{}, "", false
	}

	itemID := cmtMakeCommentItemID(awemeID, idTag, cid, subIdx, seqIdx)
	return UnifiedMediaItem{
		ID:              itemID,
		Index:           itemIndex,
		Kind:            kind,
		FileID:          fileID,
		Width:           max(0, width),
		Height:          max(0, height),
		PreviewURL:      previewURL,
		OriginalURL:     origURL,
		ImageCandidates: imgCands,
		VideoCandidates: liveStreams,
		CommentMeta:     meta,
	}, dedupKey, true
}

func cmtResolveCommentImageDims(img dyCommentImageItem, boxes ...dyCommentURLBox) (int, int) {
	for _, b := range boxes {
		if b.Width > 0 && b.Height > 0 {
			return int(b.Width), int(b.Height)
		}
	}
	if img.Width > 0 && img.Height > 0 {
		return int(img.Width), int(img.Height)
	}
	if w, h := int(img.DownloadURL.Width), int(img.DownloadURL.Height); w > 0 && h > 0 {
		return w, h
	}
	return max(0, int(img.Width)), max(0, int(img.Height))
}

func cmtExtractCommentLivePhotoStreams(img dyCommentImageItem, imgW, imgH int) []StreamCandidate {
	// 1. Primary Douyin comment Live Photo path: `comment.image_list[i].live_video`
	// (`url_list`, `duration` in float64 seconds -> `DurationMS = int64(math.Round(dur*1000))` when <= 60s, `definition`, `size`).
	if lv := img.resolvedLiveVideo(); lv != nil {
		validURLs := cmtFilterTrustedURLs(lv.rawURLs(), true)
		if len(validURLs) > 0 {
			durMS := cmtNormalizeLivePhotoDurationMS(float64(lv.Duration))

			vw := max(0, int(lv.Width))
			vh := max(0, int(lv.Height))
			if vw <= 0 || vh <= 0 {
				if pw, ph := max(0, int(lv.PlayAddr.Width)), max(0, int(lv.PlayAddr.Height)); pw > 0 && ph > 0 {
					vw, vh = pw, ph
				}
			}
			br := int64(lv.BitRate)
			if br <= 0 {
				br = int64(lv.BitRate2)
			}
			br = max(0, br)

			def := firstNonEmpty(lv.Definition.trim(), lv.Quality.trim())
			qual := deriveQualityLabel(def, vw, vh, br)
			if qual == "" {
				qual = def
			}
			qType := contract.InferQualityType(qual, vw, vh)

			sz := int64(lv.Size)
			if sz <= 0 {
				sz = int64(lv.DataSize)
			}
			sz = max(0, sz)

			codec := "h264"
			if cLower := strings.ToLower(lv.CodecType.trim()); strings.Contains(cLower, "265") || strings.Contains(cLower, "bytevc1") || strings.Contains(cLower, "hevc") {
				codec = "h265"
			}
			format := firstNonEmpty(lv.Format.trim(), "mp4")

			backups := make([]string, 0, max(0, len(validURLs)-1))
			if len(validURLs) > 1 {
				backups = append(backups, validURLs[1:]...)
			}

			return []StreamCandidate{
				{
					URL:         validURLs[0],
					BackupURLs:  backups,
					Codec:       codec,
					Format:      format,
					Quality:     qual,
					QualityType: qType,
					Width:       vw,
					Height:      vh,
					BitRate:     br,
					Size:        sz,
					SizeLabel:   contract.FormatSize(sz),
					DurationMS:  max(0, durMS),
					Original:    true,
					Watermarked: false,
				},
			}
		}
	}

	// 2. Fallback path for offline `comments_data`: `comment.image_list[i].video` (main-post style `video` object).
	rawVideo := bytes.TrimSpace(img.Video)
	if len(rawVideo) == 0 || bytes.Equal(rawVideo, []byte("null")) || rawVideo[0] != '{' {
		return nil
	}
	videoMap, err := decodeJSONMap(rawVideo)
	if err != nil || len(videoMap) == 0 {
		return nil
	}

	var durMS int64
	if dur, ok := asFloat64(videoMap["duration"]); ok && dur > 0 {
		durMS = cmtNormalizeLivePhotoDurationMS(dur)
	}

	var rawURLs []string
	rawURLs = append(rawURLs, asStringSlice(videoMap["url_list"])...)
	rawURLs = append(rawURLs, asStringSlice(videoMap["urlList"])...)
	if u := asString(videoMap["url"]); u != "" {
		rawURLs = append(rawURLs, u)
	}
	if playAddr := asMap(videoMap["play_addr"]); len(playAddr) > 0 {
		rawURLs = append(rawURLs, asStringSlice(playAddr["url_list"])...)
		rawURLs = append(rawURLs, asStringSlice(playAddr["urlList"])...)
	}
	for _, addrItem := range asSlice(videoMap["playAddr"]) {
		if src := asString(asMap(addrItem)["src"]); src != "" {
			rawURLs = append(rawURLs, src)
		}
	}
	for _, tier := range extractVideoStreams(videoMap) {
		if tier.URL != "" {
			rawURLs = append(rawURLs, tier.URL)
		}
	}

	validURLs := cmtFilterTrustedURLs(rawURLs, true)
	if len(validURLs) == 0 {
		return nil
	}

	playAddr := asMap(videoMap["play_addr"])
	vw, _ := asInt(playAddr["width"])
	vh, _ := asInt(playAddr["height"])
	if vw <= 0 || vh <= 0 {
		vw, _ = asInt(videoMap["width"])
		vh, _ = asInt(videoMap["height"])
	}
	if vw <= 0 || vh <= 0 {
		vw, vh = max(0, imgW), max(0, imgH)
	}
	sz, _ := asInt64(playAddr["data_size"])
	if sz <= 0 {
		sz, _ = asInt64(videoMap["size"])
	}
	sz = max(0, sz)

	def := firstNonEmpty(asString(videoMap["definition"]), asString(videoMap["ratio"]))
	qual := firstNonEmpty(deriveQualityLabel(def, vw, vh, 0), def, "original")
	qType := contract.InferQualityType(qual, vw, vh)
	if qType == 0 {
		qType = contract.QualityTypeOriginal
	}

	backups := make([]string, 0, max(0, len(validURLs)-1))
	if len(validURLs) > 1 {
		backups = append(backups, validURLs[1:]...)
	}

	return []StreamCandidate{
		{
			URL:         validURLs[0],
			BackupURLs:  backups,
			Codec:       detectVideoCodec(videoMap),
			Format:      firstNonEmpty(asString(videoMap["format"]), "mp4"),
			Quality:     qual,
			QualityType: qType,
			Width:       max(0, vw),
			Height:      max(0, vh),
			Size:        sz,
			SizeLabel:   contract.FormatSize(sz),
			DurationMS:  max(0, durMS),
			Original:    true,
			Watermarked: false,
		},
	}
}

// --- 6-Layer Security Sanitization & URL Normalization Helpers ---

func cmtFilterTrustedURLs(rawList []string, isVideo bool) []string {
	if len(rawList) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]bool, len(rawList))
	for _, raw := range rawList {
		norm, ok := cmtSanitizeCommentMediaURL(raw, isVideo)
		if !ok || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out
}

func cmtSanitizeCommentMediaURL(raw string, isVideo bool) (string, bool) {
	// Layer 1: Non-empty URL upgraded to HTTPS.
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	s = ToHTTPS(s)
	if !strings.HasPrefix(strings.ToLower(s), "https://") {
		return "", false
	}

	// Layer 3: Reject sticker/emoji comment assets (`s=sticker_comment`, `sc=sticker_`).
	if cmtIsStickerMarker(s) {
		return "", false
	}

	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return "", false
	}

	// Layer 2: Trusted Douyin CDN domain whitelist.
	if !isTrustedDouyinCommentCDNHost(u.Hostname()) {
		return "", false
	}

	if isVideo {
		if strings.Contains(strings.ToLower(u.Hostname()), "v26-web") {
			s = ReplacePlayHost(s)
		}
		if strings.Contains(s, "/playwm/") || strings.Contains(s, "/playwm?") {
			s = replacePlayWM(s)
		}
		s = EnsureVideoMimeType(ToHTTPS(s))
	}
	return s, true
}

func isTrustedDouyinCommentCDNHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	for _, allowed := range trustedDouyinCommentCDNDomains {
		if h == allowed || strings.HasSuffix(h, "."+allowed) {
			return true
		}
	}
	return false
}

func cmtIsStickerMarker(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "s=sticker_comment") ||
		strings.Contains(lower, "sc=sticker_") ||
		strings.Contains(lower, "s%3dsticker_comment") ||
		strings.Contains(lower, "sc%3dsticker_")
}

func cmtSanitizeAvatarURL(raw string) string {
	s := ToHTTPS(raw)
	if !strings.HasPrefix(strings.ToLower(s), "https://") {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return s
}

func cmtCanonicalMediaDedupKey(fileID, origURL, previewURL string, liveStreams []StreamCandidate) string {
	if fid := strings.Trim(strings.TrimSpace(fileID), "/"); fid != "" {
		if tilde := strings.Index(fid, "~tplv-"); tilde > 0 {
			fid = fid[:tilde]
		}
		return "uri:" + strings.ToLower(fid)
	}
	primary := firstNonEmpty(origURL, previewURL)
	if primary == "" && len(liveStreams) > 0 {
		primary = liveStreams[0].URL
	}
	if primary == "" {
		return ""
	}
	if u, err := url.Parse(primary); err == nil && u.Hostname() != "" {
		cleanPath := strings.Trim(u.Path, "/")
		if cleanPath != "" && !isPlayDispatcherURL(primary) {
			if tilde := strings.Index(cleanPath, "~tplv-"); tilde > 0 {
				cleanPath = cleanPath[:tilde]
			}
			lowerPath := strings.ToLower(cleanPath)
			if idx := strings.Index(lowerPath, "video/tos/"); idx >= 0 {
				return "tos:" + lowerPath[idx:]
			}
			if idx := strings.Index(lowerPath, "tos-"); idx >= 0 {
				return "tos:" + lowerPath[idx:]
			}
			return "path:" + strings.ToLower(u.Hostname()) + "/" + lowerPath
		}
	}
	return "url:" + primary
}

func cmtMakeImageCandidate(httpsURL string, original bool) ImageCandidate {
	return ImageCandidate{
		URL:      httpsURL,
		CDN:      cmtExtractCDNHost(httpsURL),
		Format:   cmtInferImageFormat(httpsURL),
		Original: original,
		Signed:   cmtIsSignedURL(httpsURL),
	}
}

func cmtExtractCDNHost(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
		return strings.ToLower(u.Hostname())
	}
	return ""
}

func cmtInferImageFormat(rawURL string) string {
	u, err := url.Parse(rawURL)
	pathLower := strings.ToLower(rawURL)
	if err == nil {
		pathLower = strings.ToLower(u.Path)
	}
	switch {
	case strings.HasSuffix(pathLower, ".jpeg") || strings.HasSuffix(pathLower, ".jpg"):
		return "jpeg"
	case strings.HasSuffix(pathLower, ".webp"):
		return "webp"
	case strings.HasSuffix(pathLower, ".png"):
		return "png"
	case strings.HasSuffix(pathLower, ".heic") || strings.HasSuffix(pathLower, ".heif"):
		return "heic"
	case strings.HasSuffix(pathLower, ".avif"):
		return "avif"
	case strings.HasSuffix(pathLower, ".image"):
		return "auto"
	default:
		return ""
	}
}

func cmtIsSignedURL(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	return strings.Contains(lower, "x-signature=") ||
		strings.Contains(lower, "x-expires=") ||
		strings.Contains(lower, "sign=") ||
		strings.Contains(lower, "-sign.")
}

func cmtIsWatermarkedURL(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	return strings.Contains(lower, "sc=watermark") ||
		strings.Contains(lower, "/playwm/") ||
		strings.Contains(lower, "/playwm?") ||
		strings.Contains(lower, "download-webp:")
}

func cmtFirstOf(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

func cmtParam(params map[string]string, key, def string) string {
	if len(params) == 0 {
		return def
	}
	if v, ok := params[key]; ok {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return def
}

func cmtParseBoolFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseDouyinCommentMaxPages(params map[string]string) int {
	raw := cmtParam(params, "comment_max_pages", "")
	if raw == "" {
		return defaultDouyinCommentMaxPages
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return defaultDouyinCommentMaxPages
	}
	if n > maxAllowedDouyinCommentMaxPages {
		return maxAllowedDouyinCommentMaxPages
	}
	return n
}

func cmtWithBoundedTimeout(ctx context.Context, maxDur time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	dur := maxDur
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem > 3*time.Second && rem-2*time.Second < dur {
			dur = rem - 2*time.Second
		}
	}
	return context.WithTimeout(ctx, dur)
}

func cmtSoftDeadline(ctx context.Context) (int64, int64) {
	if ctx != nil {
		if dl, ok := ctx.Deadline(); ok {
			softAt := dl.Add(-douyinCommentSoftDeadlineReserve)
			budget := time.Until(softAt).Milliseconds()
			if budget < minDouyinCommentSoftDeadlineMS {
				budget = minDouyinCommentSoftDeadlineMS
			}
			return budget, softAt.UnixMilli()
		}
	}
	return defaultDouyinCommentSoftDeadlineMS, 0
}

func cmtSoftDeadlineMS(ctx context.Context) int64 {
	ms, _ := cmtSoftDeadline(ctx)
	return ms
}
