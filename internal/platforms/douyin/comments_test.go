package douyin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
)

func TestEnrichDouyinComments_DefaultFastModeZeroBrowserZeroNetwork(t *testing.T) {
	const awemeID = "7350000000000000001"
	const vid = "v0200fg10000cabcde12345"

	var netHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		netHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	var browserHits atomic.Int32
	evalFn := func(ctx context.Context, targetURL, cookieHeader, asyncJSExpr string) (string, error) {
		browserHits.Add(1)
		return "", errors.New("BrowserEval must not run when include_comments is not requested")
	}

	// 1. Video primary work without include_comments / comments_data.
	detail := map[string]any{
		"aweme_id": awemeID,
		"video": map[string]any{
			"duration": 15230,
			"width":    1080,
			"height":   1920,
			"play_addr": map[string]any{
				"uri": vid,
			},
			"origin_cover": map[string]any{
				"uri":      "tos-cn-p-0015/cover_vid_01",
				"width":    1080,
				"height":   1920,
				"url_list": []any{"http://p3-sign.douyinpic.com/origin_cover.jpeg"},
			},
		},
	}
	media := contract.NewMediaData()
	media.Type = contract.MediaTypeVideo
	media.URL = "https://v3-default.douyinvod.com/orig/master.mp4?mime_type=video_mp4"
	media.Quality = "original"
	media.Duration = contract.DurationMillis(15230)
	media.Size = 10485760
	media.Cover = "https://p3-sign.douyinpic.com/origin_cover.jpeg"
	media.VideoBackup = []contract.VideoBackupItem{
		{
			Label:       "1080p",
			Quality:     "1080p",
			URL:         "https://v3-web.douyinvod.com/1080p/video.mp4?mime_type=video_mp4",
			BitRate:     2500000,
			Width:       1080,
			Height:      1920,
			Format:      "mp4",
			Codec:       "h265",
			QualityType: contract.QualityType1080P,
			GearName:    "normal_1080_0",
			Size:        8388608,
			SizeLabel:   "8.00MB",
		},
	}
	media.Extra["aweme_id"] = awemeID
	media.Extra["video_id"] = vid

	err := enrichDouyinComments(context.Background(), CommentEnrichInput{
		Client:       httpxtest.NewHostRewriteClient(srv),
		Params:       map[string]string{"include_comments": "0"},
		AwemeID:      awemeID,
		Detail:       detail,
		Media:        media,
		CookieHeader: "sessionid=should_not_be_used",
		BrowserEval:  evalFn,
	})
	if err != nil {
		t.Fatalf("enrichDouyinComments failed: %v", err)
	}
	if browserHits.Load() != 0 || netHits.Load() != 0 {
		t.Fatalf("expected 0 browser calls and 0 network calls, got browser=%d net=%d", browserHits.Load(), netHits.Load())
	}
	if media.Extra["aweme_id"] != awemeID || media.Extra["video_id"] != vid {
		t.Fatalf("existing Extra fields altered: %+v", media.Extra)
	}
	if _, hasStatus := media.Extra["comment_status"]; hasStatus {
		t.Fatalf("comment_status must not be attached when comments were not requested")
	}
	if _, hasComments := media.Extra["comments"]; hasComments {
		t.Fatalf("comments must not be attached when comments were not requested")
	}
	items, ok := media.Extra["media_items"].([]UnifiedMediaItem)
	if !ok || len(items) != 2 {
		t.Fatalf("expected 2 primary media_items (vid + cov), got %+v", media.Extra["media_items"])
	}
	if items[0].ID != awemeID+"_vid_0" || items[0].Kind != "video" || len(items[0].VideoCandidates) != 2 {
		t.Fatalf("unexpected primary video item: %+v", items[0])
	}
	if items[0].VideoCandidates[0].DurationMS != 15230 || !items[0].VideoCandidates[0].Original {
		t.Fatalf("unexpected primary video candidate[0]: %+v", items[0].VideoCandidates[0])
	}
	if items[1].ID != awemeID+"_cov_0" || items[1].Kind != "cover" || items[1].FileID != "tos-cn-p-0015/cover_vid_01" {
		t.Fatalf("unexpected primary cover item: %+v", items[1])
	}
}

func TestEnrichDouyinComments_DEzYDgAQbh8_BrowserEvalStaticImagesLivePhotosAndSubReplies(t *testing.T) {
	// Models empirical `DEzYDgAQbh8` (`7720936093516518507`, aweme_type=68 Live Photo note) from probe #7.
	const awemeID = "7720936093516518507"

	detail := map[string]any{
		"aweme_id": awemeID,
		"images": []any{
			map[string]any{
				"uri":      "tos-cn-i-0813/main_live_frame_0",
				"width":    1440,
				"height":   1920,
				"url_list": []any{"https://p3-sign.douyinpic.com/tos-cn-i-0813/main_live_frame_0.webp"},
				"video": map[string]any{
					"duration": 2600,
					"play_addr": map[string]any{
						"uri":      "v0d00fg10000mainlive0",
						"width":    1080,
						"height":   1440,
						"url_list": []any{"https://v3-web.douyinvod.com/main_live_0_fallback.mp4"},
					},
				},
			},
		},
	}

	media := contract.NewMediaData()
	media.Type = contract.MediaTypeLive
	media.Cover = "https://p3-sign.douyinpic.com/tos-cn-i-0813/main_live_frame_0.webp"
	media.Images = []string{"https://p3-sign.douyinpic.com/tos-cn-i-0813/main_live_frame_0.webp"}
	media.LivePhoto = []contract.LivePhotoItem{
		{
			Image: "https://p3-sign.douyinpic.com/tos-cn-i-0813/main_live_frame_0.webp",
			Video: "https://v3-default.douyinvod.com/orig/main_live_0.mp4?mime_type=video_mp4",
		},
	}
	media.Extra["aweme_id"] = awemeID

	var capturedTargetURL, capturedCookie, capturedJS string
	browserPayload := `{
		"loaded": true,
		"has_more": false,
		"risk_blocked": false,
		"status_code": 0,
		"pages": [
			{
				"status_code": 0,
				"cursor": 50,
				"has_more": 0,
				"total": 4,
				"comments": [
					{
						"cid": "7721271296784581434",
						"aweme_id": "7720936093516518507",
						"text": "",
						"create_time": 1797748567,
						"digg_count": 2,
						"ip_label": "江苏",
						"content_type": 2,
						"reply_id": "0",
						"reply_comment_total": 0,
						"user": {
							"uid": "1002003001",
							"nickname": "江苏晒图喵",
							"avatar_thumb": {
								"url_list": ["http://p11.douyinpic.com/aweme/100x100/avatar_1.jpeg"]
							}
						},
						"image_list": [
							{
								"origin_url": {
									"uri": "tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354",
									"width": 1440,
									"height": 1920,
									"url_list": [
										"https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354~tplv-p14lwwcsbr-7.image?lk3s=7b078dd2&x-expires=1797771600&x-signature=sig1&sc=image&biz_tag=aweme_comment",
										"https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354~tplv-p14lwwcsbr-7.jpeg?lk3s=7b078dd2&x-expires=1797771600&x-signature=sig2&sc=image&biz_tag=aweme_comment"
									]
								},
								"medium_url": {
									"uri": "tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354",
									"width": 1440,
									"height": 1920,
									"url_list": [
										"https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354~tplv-p14lwwcsbr-x2-q75-r:248:332:q75.image?x-expires=1797771600"
									]
								},
								"crop_url": {
									"uri": "tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354",
									"width": 1440,
									"height": 1920,
									"url_list": [
										"https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354~tplv-p14lwwcsbr-1.image?x-expires=1797771600"
									]
								},
								"download_url": {
									"uri": "tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354",
									"width": 1440,
									"height": 1920,
									"url_list": [
										"https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354~tplv-p14lwwcsbr-download-webp:wm.jpeg?sc=watermark&biz_tag=aweme_comment"
									]
								}
							}
						]
					},
					{
						"cid": "7721258090192012091",
						"aweme_id": "7720936093516518507",
						"text": "给它刷牙全被它吃了[不失礼貌的微笑]",
						"create_time": 1797750000,
						"digg_count": 68,
						"ip_label": "湖南",
						"content_type": 3,
						"reply_comment_total": 2,
						"reply_comment": [
							{
								"cid": "7721260000000000001",
								"text": "内联预览回复（应被 v2 reply 完整节点覆盖且不重复）",
								"create_time": 1797750100,
								"user": {"uid": "2001", "nickname": "回复用户A"}
							}
						],
						"user": {
							"uid": "1002003002",
							"nickname": "湖南实况铲屎官",
							"avatar_thumb": {
								"url_list": ["http://p11.douyinpic.com/aweme/100x100/avatar_2.jpeg"]
							}
						},
						"image_list": [
							{
								"origin_url": {
									"uri": "tos-cn-i-p14lwwcsbr/dd998608d8c34c71bc2a35e3ce853a97",
									"width": 3072,
									"height": 4096,
									"url_list": [
										"http://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/dd998608d8c34c71bc2a35e3ce853a97~tplv-p14lwwcsbr-7.image?x-expires=1797775200&x-signature=sig_lp_img&sc=image&biz_tag=aweme_comment",
										"https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/dd998608d8c34c71bc2a35e3ce853a97~tplv-p14lwwcsbr-7.jpeg?x-expires=1797775200&x-signature=sig_lp_jpg&sc=image&biz_tag=aweme_comment"
									]
								},
								"live_video": {
									"url_list": [
										"http://v11-cold1.douyinvod.com/3a254c/6b279930/video/tos/cn/tos-cn-v-66411e/owr3CyneNBjI2PFZnADEn1sFAJuUgKfw9taDE2/?a=1128&br=874",
										"https://v13-cold.douyinvod.com/70b8e4/6b279930/video/tos/cn/tos-cn-v-66411e/owr3CyneNBjI2PFZnADEn1sFAJuUgKfw9taDE2/?a=1128&mime_type=video_mp4&btag=c0010e"
									],
									"duration": 2.934,
									"definition": "720p",
									"size": 328572
								}
							}
						]
					}
				]
			}
		],
		"replies": {
			"7721258090192012091": [
				{
					"cid": "7721260000000000001",
					"aweme_id": "7720936093516518507",
					"level": 2,
					"reply_id": "7721258090192012091",
					"reply_to_reply_id": "0",
					"text": "我家猫也超爱吃牙膏哈哈",
					"create_time": 1797750100,
					"digg_count": 5,
					"ip_label": "广东",
					"user": {
						"uid": "2001",
						"nickname": "回复用户A",
						"avatar_thumb": {"url_list": ["http://p3.douyinpic.com/avatar_sub1.jpg"]}
					},
					"image_list": [
						{
							"origin_url": {
								"uri": "tos-cn-i-p14lwwcsbr/sub_reply_cat_01",
								"width": 1080,
								"height": 1440,
								"url_list": ["https://p26-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/sub_reply_cat_01~tplv-7.jpeg?x-signature=sub1"]
							}
						}
					]
				},
				{
					"cid": "7721260000000000002",
					"aweme_id": "7720936093516518507",
					"level": 2,
					"reply_id": "7721258090192012091",
					"reply_to_reply_id": "7721260000000000001",
					"text": "鸡肉味的牙膏根本扛不住",
					"create_time": 1797750200,
					"digg_count": 3,
					"ip_label": "浙江",
					"user": {"uid": "2002", "nickname": "回复用户B"}
				}
			]
		},
		"exhausted_replies": {
			"7721258090192012091": true
		}
	}`

	err := enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params: map[string]string{
			"include_comments":  "1",
			"comment_max_pages": "4",
		},
		AwemeID:      awemeID,
		Detail:       detail,
		Media:        media,
		CookieHeader: "sessionid=test_logged_in_cookie",
		BrowserEval: func(ctx context.Context, targetURL, cookieHeader, asyncJSExpr string) (string, error) {
			capturedTargetURL = targetURL
			capturedCookie = cookieHeader
			capturedJS = asyncJSExpr
			return browserPayload, nil
		},
	})
	if err != nil {
		t.Fatalf("enrichDouyinComments failed: %v", err)
	}

	// Verify BrowserEval protocol invariants (#7 & direct /note/ routing for gallery/live works).
	if capturedTargetURL != "https://www.douyin.com/note/"+awemeID {
		t.Errorf("unexpected targetURL for live note: %q", capturedTargetURL)
	}
	if gotVidURL := douyinCommentPageURL(awemeID, &contract.MediaData{Type: contract.MediaTypeVideo}); gotVidURL != "https://www.douyin.com/video/"+awemeID {
		t.Errorf("unexpected targetURL for video work: %q", gotVidURL)
	}
	if capturedCookie != "sessionid=test_logged_in_cookie" {
		t.Errorf("unexpected cookieHeader: %q", capturedCookie)
	}
	for _, mustContain := range []string{
		"/aweme/v1/web/comment/list/",
		"aid=1128",
		"device_platform=android",
		"version_code=340000",
		"version_name=34.0.0",
		"count=50",
		"/aweme/v2/web/comment/list/reply/",
		"bdturing-verify",
		"nocaptcha-container",
		"const limitPages = 4;",
	} {
		if !strings.Contains(capturedJS, mustContain) {
			t.Errorf("generated BrowserEval JS missing required protocol token %q", mustContain)
		}
	}
	if strings.Contains(capturedJS, "aid=6383") || strings.Contains(capturedJS, "/aweme/v1/web/comment/list/reply/") {
		t.Errorf("generated BrowserEval JS must NEVER use aid=6383 or /v1/ reply endpoint")
	}

	// Strict 3.0 top-level MediaData non-pollution check.
	if media.Type != contract.MediaTypeLive {
		t.Fatalf("top-level Media.Type polluted: got %q, want %q", media.Type, contract.MediaTypeLive)
	}
	if len(media.Images) != 1 || len(media.LivePhoto) != 1 {
		t.Fatalf("top-level Images/LivePhoto polluted: images=%d live_photo=%d", len(media.Images), len(media.LivePhoto))
	}
	if _, exists := media.Extra["comment_medias"]; exists {
		t.Fatalf("forbidden extra.comment_medias field must not exist")
	}

	// Verify CommentStatus.
	st, ok := media.Extra["comment_status"].(CommentStatus)
	if !ok {
		t.Fatalf("expected CommentStatus in extra.comment_status, got %T", media.Extra["comment_status"])
	}
	if !st.Requested || !st.Loaded || st.HasMore || st.PictureCount != 3 || st.LivePhotoCount != 1 || st.CommentCount != 4 || st.Source != "web_comment_api" {
		t.Fatalf("unexpected comment_status: %+v", st)
	}

	// Verify UnifiedMediaItems (1 primary live_photo + 1 comment_image + 1 comment_live_photo + 1 L2 comment_image).
	items, ok := media.Extra["media_items"].([]UnifiedMediaItem)
	if !ok || len(items) != 4 {
		t.Fatalf("expected 4 media_items, got %d: %+v", len(items), items)
	}
	for idx, it := range items {
		if it.Index != idx {
			t.Errorf("media_items[%d].Index = %d, want %d", idx, it.Index, idx)
		}
	}
	if items[0].ID != awemeID+"_live_0" || items[0].Kind != "live_photo" || items[0].CommentMeta != nil {
		t.Errorf("unexpected primary live_photo item[0]: %+v", items[0])
	}

	// Item 1: L1 normal comment image (prioritizes origin_url, medium_url preview, omits watermarked download_url).
	cmtImg := items[1]
	if cmtImg.ID != awemeID+"_cmt_7721271296784581434_0" || cmtImg.Kind != "comment_image" {
		t.Fatalf("unexpected comment_image item[1]: %+v", cmtImg)
	}
	if cmtImg.Width != 1440 || cmtImg.Height != 1920 || cmtImg.FileID != "tos-cn-i-p14lwwcsbr/ccac5fa2f03b416a890b5d0ff1170354" {
		t.Errorf("unexpected dimensions/file_id on comment_image: %+v", cmtImg)
	}
	if !strings.Contains(cmtImg.PreviewURL, "248:332:q75") {
		t.Errorf("expected PreviewURL from medium_url, got %q", cmtImg.PreviewURL)
	}
	if len(cmtImg.ImageCandidates) < 2 || !cmtImg.ImageCandidates[0].Original || !cmtImg.ImageCandidates[1].Original {
		t.Errorf("expected origin_url candidates first with Original=true, got %+v", cmtImg.ImageCandidates)
	}
	for _, cand := range cmtImg.ImageCandidates {
		if strings.Contains(cand.URL, "sc=watermark") {
			t.Errorf("watermarked download_url must not pollute ImageCandidates when origin_url exists: %s", cand.URL)
		}
	}
	if cmtImg.CommentMeta == nil || cmtImg.CommentMeta.CommentID != "7721271296784581434" || cmtImg.CommentMeta.UserName != "江苏晒图喵" {
		t.Errorf("unexpected comment_meta on item[1]: %+v", cmtImg.CommentMeta)
	}

	// Item 2: L1 comment Live Photo (`live_video` float seconds 2.934 -> 2934 ms, HTTPS + mime_type=video_mp4, backup URL).
	cmtLive := items[2]
	if cmtLive.ID != awemeID+"_cmtlive_7721258090192012091_0" || cmtLive.Kind != "comment_live_photo" {
		t.Fatalf("unexpected comment_live_photo item[2]: %+v", cmtLive)
	}
	if cmtLive.Width != 3072 || cmtLive.Height != 4096 || len(cmtLive.ImageCandidates) != 2 {
		t.Errorf("unexpected static frame metadata on comment_live_photo: %+v", cmtLive)
	}
	if !strings.HasPrefix(cmtLive.OriginalURL, "https://") {
		t.Errorf("expected OriginalURL upgraded to https://, got %q", cmtLive.OriginalURL)
	}
	if len(cmtLive.VideoCandidates) != 1 {
		t.Fatalf("expected 1 StreamCandidate with backup URLs on comment_live_photo, got %+v", cmtLive.VideoCandidates)
	}
	vc := cmtLive.VideoCandidates[0]
	if vc.DurationMS != 2934 {
		t.Errorf("expected float duration 2.934s -> DurationMS=2934, got %d", vc.DurationMS)
	}
	if vc.Size != 328572 || vc.SizeLabel != "320.87KB" || vc.Quality != "720p" || vc.QualityType != contract.QualityType720P {
		t.Errorf("unexpected StreamCandidate quality/size: %+v", vc)
	}
	if !vc.Original || vc.Watermarked || vc.Codec != "h264" || vc.Format != "mp4" {
		t.Errorf("unexpected StreamCandidate flags/codec: %+v", vc)
	}
	if !strings.HasPrefix(vc.URL, "https://v11-cold1.douyinvod.com/") || !strings.Contains(vc.URL, "mime_type=video_mp4") {
		t.Errorf("expected https + mime_type=video_mp4 on main Live Photo video URL, got %q", vc.URL)
	}
	if len(vc.BackupURLs) != 1 || !strings.HasPrefix(vc.BackupURLs[0], "https://v13-cold.douyinvod.com/") {
		t.Errorf("unexpected StreamCandidate BackupURLs: %+v", vc.BackupURLs)
	}
	if cmtLive.CommentMeta == nil || cmtLive.CommentMeta.CommentID != "7721258090192012091" ||
		cmtLive.CommentMeta.UserID != "1002003002" || !strings.Contains(cmtLive.CommentMeta.Content, "给它刷牙") {
		t.Errorf("unexpected comment_meta on comment_live_photo: %+v", cmtLive.CommentMeta)
	}

	// Item 3: L2 sub-reply comment image.
	if items[3].ID != awemeID+"_cmt_7721260000000000001_0" || items[3].Kind != "comment_image" {
		t.Errorf("unexpected L2 sub-reply comment_image item[3]: %+v", items[3])
	}

	// Verify CommentItems tree, MediaIDs linkage, ReplyToID, and HTTPS avatars.
	cmts, ok := media.Extra["comments"].([]CommentItem)
	if !ok || len(cmts) != 2 {
		t.Fatalf("expected 2 top-level CommentItems, got %+v", media.Extra["comments"])
	}
	if cmts[0].ReplyToID != "" || !slices.Equal(cmts[0].MediaIDs, []string{cmtImg.ID}) || !strings.HasPrefix(cmts[0].Avatar, "https://") {
		t.Errorf("unexpected L1 comment[0]: %+v", cmts[0])
	}
	if !slices.Equal(cmts[1].MediaIDs, []string{cmtLive.ID}) || len(cmts[1].SubComments) != 2 {
		t.Fatalf("expected 2 deduplicated L2 sub-comments on comment[1], got %+v", cmts[1])
	}
	sub0 := cmts[1].SubComments[0]
	if sub0.Content != "我家猫也超爱吃牙膏哈哈" || sub0.ReplyToID != "7721258090192012091" ||
		!slices.Equal(sub0.MediaIDs, []string{items[3].ID}) || !strings.HasPrefix(sub0.Avatar, "https://") {
		t.Errorf("unexpected L2 sub_comments[0] (should use full v2 reply payload): %+v", sub0)
	}
	sub1 := cmts[1].SubComments[1]
	if sub1.ReplyToID != "7721260000000000001" {
		t.Errorf("expected sub_comments[1].ReplyToID to target reply 7721260000000000001, got %q", sub1.ReplyToID)
	}
}

func TestEnrichDouyinComments_OfflineCommentsDataFormatsAndVideoFallback(t *testing.T) {
	const awemeID = "7720936093516518599"

	baseMedia := func() *contract.MediaData {
		m := contract.NewMediaData()
		m.Type = contract.MediaTypeImage
		m.Images = []string{"https://p3-sign.douyinpic.com/main_1.jpg"}
		m.Extra["aweme_id"] = awemeID
		return m
	}

	// 1. Invalid JSON in `comments_data` returns 400 BadRequest AppError.
	badMedia := baseMedia()
	err := enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params:  map[string]string{"comments_data": "{invalid_json"},
		AwemeID: awemeID,
		Media:   badMedia,
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected 400 AppError on malformed comments_data, got %v", err)
	}

	// 2. Raw `[]comment` JSON array with `image_list[i].video` fallback (`v26-web` + `/playwm/`) AND watermark-only `download_url` fallback.
	rawArrayJSON := `[
		{
			"cid": "9001",
			"text": "离线video字段实况兼容",
			"create_time": 1735660800,
			"user": {"uid": "u_off_1", "nickname": "离线用户1"},
			"image_list": [
				{
					"url_list": ["http://p3-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/offline_lp_static.jpg"],
					"width": 720,
					"height": 960,
					"video": {
						"duration": 1850,
						"play_addr": {
							"uri": "v0200fg1_offline_lp",
							"width": 720,
							"height": 960,
							"data_size": 262144,
							"url_list": ["http://v26-web.douyinvod.com/playwm/offline_lp.mp4"]
						}
					}
				}
			]
		},
		{
			"cid": "9002",
			"text": "仅含download_url保底图",
			"user": {"uid": "u_off_2", "nickname": "离线用户2"},
			"image_list": [
				{
					"download_url": {
						"uri": "tos-cn-i-p14lwwcsbr/wm_only_pic",
						"width": 800,
						"height": 600,
						"url_list": ["https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/wm_only_pic.jpeg?sc=watermark"]
					}
				}
			]
		}
	]`

	mArr := baseMedia()
	err = enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params:  map[string]string{"comments_data": rawArrayJSON},
		AwemeID: awemeID,
		Media:   mArr,
		BrowserEval: func(ctx context.Context, targetURL, cookieHeader, asyncJSExpr string) (string, error) {
			t.Fatal("BrowserEval must NOT run when comments_data is provided")
			return "", nil
		},
	})
	if err != nil {
		t.Fatalf("offline []comment parse failed: %v", err)
	}
	stArr := mArr.Extra["comment_status"].(CommentStatus)
	if stArr.Source != "comments_data" || !stArr.Loaded || stArr.PictureCount != 2 || stArr.LivePhotoCount != 1 {
		t.Fatalf("unexpected comments_data status: %+v", stArr)
	}
	arrItems := mArr.Extra["media_items"].([]UnifiedMediaItem)
	if len(arrItems) != 3 {
		t.Fatalf("expected 3 media_items (1 main + 1 comment_live_photo + 1 watermark fallback comment_image), got %d", len(arrItems))
	}
	if arrItems[1].Kind != "comment_live_photo" || len(arrItems[1].VideoCandidates) != 1 {
		t.Fatalf("expected image_list.video fallback to produce comment_live_photo, got %+v", arrItems[1])
	}
	if gotVidURL := arrItems[1].VideoCandidates[0].URL; gotVidURL != "https://v26-luna.douyinvod.com/play/offline_lp.mp4?mime_type=video_mp4" {
		t.Errorf("unexpected rewritten offline live video URL: %q", gotVidURL)
	}
	if arrItems[1].VideoCandidates[0].DurationMS != 1850 {
		t.Errorf("expected millisecond duration 1850 preserved as 1850ms, got %d", arrItems[1].VideoCandidates[0].DurationMS)
	}
	// Watermark-only fallback: OriginalURL must be empty and ImageCandidates[0].Original must be false.
	if arrItems[2].Kind != "comment_image" || arrItems[2].OriginalURL != "" || len(arrItems[2].ImageCandidates) != 1 || arrItems[2].ImageCandidates[0].Original {
		t.Errorf("expected download_url fallback to mark Original=false with empty OriginalURL, got %+v", arrItems[2])
	}

	// 3. `{comments: [...], has_more: 1}` single envelope format.
	mObj := baseMedia()
	err = enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params: map[string]string{
			"comments_data": `{"status_code":0,"has_more":1,"comments":[{"cid":"9101","text":"单页对象注入","create_time":1735660900,"user":{"uid":"u_obj","nickname":"对象用户"}}]}`,
		},
		AwemeID: awemeID,
		Media:   mObj,
	})
	if err != nil {
		t.Fatalf("offline {comments:[...]} parse failed: %v", err)
	}
	stObj := mObj.Extra["comment_status"].(CommentStatus)
	if stObj.Source != "comments_data" || !stObj.Loaded || !stObj.HasMore || stObj.CommentCount != 1 {
		t.Fatalf("unexpected single-object comments_data status: %+v", stObj)
	}
}

func TestEnrichDouyinComments_SixLayerSecurityFilterAnd200ItemCap(t *testing.T) {
	const awemeID = "7720936093516518507"

	// Build payload testing all 6 security filter layers + cross-aweme_id spoofing rejection:
	// - Sticker field (`comment.sticker`) on real DEzYDgAQbh8 sample cid 7720958214648824625 -> ignored
	// - Sticker URL inside `image_list` (`s=sticker_comment` and `sc=sticker_heif`) -> rejected
	// - Untrusted domain (`evil.example.com`, `evil-douyinpic.com`) -> rejected; untrusted backup URL in `live_video.url_list` -> stripped
	// - Negative width/height (`-320`, `-240`) -> clamped to `0, 0`
	// - Duplicate canonical URI & cross-CDN TOS key across L1 and L2 -> deduplicated to 1 item
	// - Mismatched `aweme_id` -> skipped
	secPayload := `{
		"comments": [
			{
				"cid": "7720958214648824625",
				"aweme_id": "7720936093516518507",
				"text": "纯表情包评论",
				"sticker": {
					"id_str": "7342001597301440548",
					"sticker_type": 2,
					"static_url": {"url_list": ["https://p26-sign.douyinpic.com/obj/tos-cn-i-0813/sticker1?s=sticker_comment&sc=sticker_heif&biz_tag=aweme_comment"]},
					"animate_url": {"url_list": ["https://p26-sign.douyinpic.com/obj/tos-cn-i-0813/sticker1.webp?s=sticker_comment&sc=sticker_webp"]}
				},
				"image_list": [
					{
						"origin_url": {
							"url_list": ["https://p26-sign.douyinpic.com/obj/tos-cn-i-0813/fake_img?s=sticker_comment&biz_tag=aweme_comment"]
						}
					},
					{
						"origin_url": {
							"url_list": ["https://p11-sign.douyinpic.com/obj/tos-cn-i-0813/fake_img2?sc=sticker_heif"]
						}
					}
				]
			},
			{
				"cid": "c_untrusted_only",
				"text": "恶意外部域名图片与非HTTP协议",
				"image_list": [
					{"origin_url": {"url_list": ["", "   ", "javascript:alert(1)"]}},
					{"origin_url": {"url_list": ["https://evil.example.com/ssrf.jpg", "https://evil-douyinpic.com/spoof.jpg"]}}
				]
			},
			{
				"cid": "c_cross_aweme",
				"aweme_id": "7999999999999999999",
				"text": "其他作品串台评论必须丢弃",
				"image_list": [
					{"origin_url": {"uri": "tos-cn-i-p14lwwcsbr/cross_work_pic", "url_list": ["https://p11-sign.douyinpic.com/cross.jpg"]}}
				]
			},
			{
				"cid": "c_valid_clamp_and_strip",
				"text": "负宽高钳制+剥离不可信备用链",
				"image_list": [
					{
						"origin_url": {
							"uri": "tos-cn-i-p14lwwcsbr/shared_dedup_key_01",
							"width": -320,
							"height": -240,
							"url_list": [
								"https://evil.example.com/drop_me.jpg",
								"https://p3-bk.byteimg.com/tos-cn-i-p14lwwcsbr/shared_dedup_key_01~tplv-7.jpeg?x-expires=1"
							]
						},
						"live_video": {
							"url_list": [
								"https://evil.example.com/drop_video_main.mp4",
								"https://v9-zj.zjcdn.com/video/tos/cn/tos-cn-v-66411e/trusted_live_01/?a=1128",
								"https://attacker.invalid/drop_video_backup.mp4"
							],
							"duration": 1.969,
							"definition": "720p",
							"size": -50
						}
					}
				],
				"reply_comment": [
					{
						"cid": "c_sub_dup_media",
						"level": 2,
						"reply_id": "c_valid_clamp_and_strip",
						"text": "二级评论重复同一URI图片应去重并保留MediaIDs关联",
						"image_list": [
							{
								"origin_url": {
									"uri": "tos-cn-i-p14lwwcsbr/shared_dedup_key_01",
									"width": 1000,
									"height": 1000,
									"url_list": ["https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/shared_dedup_key_01~tplv-7.jpeg?x-expires=999"]
								}
							}
						]
					}
				]
			},
			{
				"cid": "c_l1_dup_media",
				"text": "另一条一级评论也发了同一URI图片应关联已有ItemID",
				"image_list": [
					{
						"origin_url": {
							"uri": "tos-cn-i-p14lwwcsbr/shared_dedup_key_01",
							"width": 800,
							"height": 800,
							"url_list": ["https://p26-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/shared_dedup_key_01~tplv-7.jpeg?x-expires=888"]
						}
					}
				]
			}
		]
	}`

	media := contract.NewMediaData()
	media.Type = contract.MediaTypeImage
	media.Images = []string{"https://p3-sign.douyinpic.com/main.jpg"}
	media.Extra["aweme_id"] = awemeID

	if err := enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params:  map[string]string{"comments_data": secPayload},
		AwemeID: awemeID,
		Media:   media,
	}); err != nil {
		t.Fatalf("security filter test failed: %v", err)
	}

	st := media.Extra["comment_status"].(CommentStatus)
	if st.PictureCount != 1 || st.LivePhotoCount != 1 {
		t.Fatalf("expected exactly 1 deduplicated trusted comment_live_photo, got status=%+v", st)
	}
	items := media.Extra["media_items"].([]UnifiedMediaItem)
	if len(items) != 2 {
		t.Fatalf("expected 1 primary + 1 comment_live_photo item, got %d: %+v", len(items), items)
	}
	gotItem := items[1]
	if gotItem.Width != 0 || gotItem.Height != 0 {
		t.Errorf("expected negative dimensions clamped to 0x0, got %dx%d", gotItem.Width, gotItem.Height)
	}
	if len(gotItem.ImageCandidates) != 1 || gotItem.ImageCandidates[0].CDN != "p3-bk.byteimg.com" {
		t.Errorf("expected untrusted image URL stripped leaving only byteimg.com, got %+v", gotItem.ImageCandidates)
	}
	if len(gotItem.VideoCandidates) != 1 {
		t.Fatalf("expected 1 trusted VideoCandidate, got %+v", gotItem.VideoCandidates)
	}
	gotVC := gotItem.VideoCandidates[0]
	if !strings.HasPrefix(gotVC.URL, "https://v9-zj.zjcdn.com/") || len(gotVC.BackupURLs) != 0 || gotVC.DurationMS != 1969 || gotVC.Size != 0 {
		t.Errorf("unexpected sanitized StreamCandidate: %+v", gotVC)
	}

	// Verify cross-comment duplicate URI links existing UnifiedMediaItem.ID into second L1 & L2 comment MediaIDs without duplicating media_items.
	secComments, ok := media.Extra["comments"].([]CommentItem)
	if !ok {
		t.Fatalf("expected []CommentItem in extra.comments, got %T", media.Extra["comments"])
	}
	var rootWithMedia, secondL1Dup *CommentItem
	for i := range secComments {
		switch secComments[i].CommentID {
		case "c_valid_clamp_and_strip":
			rootWithMedia = &secComments[i]
		case "c_l1_dup_media":
			secondL1Dup = &secComments[i]
		}
	}
	if rootWithMedia == nil || !slices.Equal(rootWithMedia.MediaIDs, []string{gotItem.ID}) {
		t.Fatalf("expected first L1 comment MediaIDs=[%s], got %+v", gotItem.ID, rootWithMedia)
	}
	if len(rootWithMedia.SubComments) != 1 || !slices.Equal(rootWithMedia.SubComments[0].MediaIDs, []string{gotItem.ID}) {
		t.Fatalf("expected L2 duplicate-URI reply MediaIDs=[%s], got %+v", gotItem.ID, rootWithMedia.SubComments)
	}
	if secondL1Dup == nil || !slices.Equal(secondL1Dup.MediaIDs, []string{gotItem.ID}) {
		t.Fatalf("expected second L1 duplicate-URI comment MediaIDs=[%s], got %+v", gotItem.ID, secondL1Dup)
	}

	// Layer 6: Verify 200 comment media items hard cap sets HasMore=true ONLY when valid remaining media exceed 200.
	var bulkComments []string
	for i := 0; i < 205; i++ {
		bulkComments = append(bulkComments, fmt.Sprintf(`{
			"cid": "bulk_%d",
			"text": "批量图_%d",
			"image_list": [{
				"origin_url": {
					"uri": "tos-cn-i-p14lwwcsbr/bulk_unique_%d",
					"width": 500,
					"height": 500,
					"url_list": ["https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/bulk_unique_%d.jpeg"]
				}
			}]
		}`, i, i, i, i))
	}
	capMedia := contract.NewMediaData()
	capMedia.Type = contract.MediaTypeImage
	capMedia.Images = []string{"https://p3-sign.douyinpic.com/main.jpg"}
	capMedia.Extra["aweme_id"] = awemeID

	err := enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params:  map[string]string{"comments_data": "[" + strings.Join(bulkComments, ",") + "]"},
		AwemeID: awemeID,
		Media:   capMedia,
	})
	if err != nil {
		t.Fatalf("bulk cap test failed: %v", err)
	}
	capStatus := capMedia.Extra["comment_status"].(CommentStatus)
	capItems := capMedia.Extra["media_items"].([]UnifiedMediaItem)
	capRecords := capMedia.Extra["comments"].([]CommentItem)
	if capStatus.PictureCount != maxDouyinCommentMediaItems || len(capItems) != 1+maxDouyinCommentMediaItems {
		t.Fatalf("expected comment media capped at %d (+1 main = %d), got status.PictureCount=%d len(media_items)=%d",
			maxDouyinCommentMediaItems, 1+maxDouyinCommentMediaItems, capStatus.PictureCount, len(capItems))
	}
	if !capStatus.HasMore {
		t.Errorf("expected capStatus.HasMore=true when >%d comment media items remain, got %+v", maxDouyinCommentMediaItems, capStatus)
	}
	if len(capRecords) != 205 || capStatus.CommentCount != 205 {
		t.Errorf("expected all 205 text comment records preserved past media cap, got len=%d count=%d", len(capRecords), capStatus.CommentCount)
	}
	if len(capRecords[199].MediaIDs) != 1 || len(capRecords[200].MediaIDs) != 0 {
		t.Errorf("expected item 199 linked and item 200 unlinked after cap, got [199]=%v [200]=%v",
			capRecords[199].MediaIDs, capRecords[200].MediaIDs)
	}

	// Exact 200 unique items + 201st duplicate URI + 202nd sticker must NOT falsely set HasMore=true.
	exact200 := append([]string{}, bulkComments[:200]...)
	exact200 = append(exact200,
		`{"cid":"dup_200","text":"重复第0张","image_list":[{"origin_url":{"uri":"tos-cn-i-p14lwwcsbr/bulk_unique_0","url_list":["https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/bulk_unique_0.jpeg"]}}]}`,
		`{"cid":"sticker_201","text":"表情包不算超限","image_list":[{"origin_url":{"url_list":["https://p11-sign.douyinpic.com/obj/tos-cn-i-0813/st?s=sticker_comment"]}}]}`,
	)
	exactMedia := contract.NewMediaData()
	exactMedia.Type = contract.MediaTypeImage
	exactMedia.Images = []string{"https://p3-sign.douyinpic.com/main.jpg"}
	exactMedia.Extra["aweme_id"] = awemeID
	if err := enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params:  map[string]string{"comments_data": "[" + strings.Join(exact200, ",") + "]"},
		AwemeID: awemeID,
		Media:   exactMedia,
	}); err != nil {
		t.Fatalf("exact 200 media test failed: %v", err)
	}
	exactStatus := exactMedia.Extra["comment_status"].(CommentStatus)
	exactRecords := exactMedia.Extra["comments"].([]CommentItem)
	if exactStatus.HasMore || exactStatus.PictureCount != 200 {
		t.Fatalf("expected HasMore=false and PictureCount=200 when no new valid media exceed cap, got %+v", exactStatus)
	}
	if !slices.Equal(exactRecords[200].MediaIDs, exactRecords[0].MediaIDs) {
		t.Fatalf("expected 201st duplicate-URI comment to still link existing item %v, got %v",
			exactRecords[0].MediaIDs, exactRecords[200].MediaIDs)
	}
}

func TestEnrichDouyinComments_PaginationLimitsAndRiskBlocked(t *testing.T) {
	// 1. Verify comment_max_pages default (30) and cap (60), plus comment_all / paginate_comments toggles.
	if got := parseDouyinCommentMaxPages(nil); got != 30 {
		t.Errorf("default maxPages = %d, want 30", got)
	}
	if got := parseDouyinCommentMaxPages(map[string]string{"comment_max_pages": "-5"}); got != 30 {
		t.Errorf("negative maxPages = %d, want 30", got)
	}
	if got := parseDouyinCommentMaxPages(map[string]string{"comment_max_pages": "12"}); got != 12 {
		t.Errorf("explicit maxPages = %d, want 12", got)
	}
	if got := parseDouyinCommentMaxPages(map[string]string{"comment_max_pages": "500"}); got != 60 {
		t.Errorf("capped maxPages = %d, want 60", got)
	}

	jsSinglePage := buildDouyinCommentFetchJS("7720936093516518507", 30, false, 0)
	if !strings.Contains(jsSinglePage, "const limitPages = 1;") || !strings.Contains(jsSinglePage, "const fetchReplies = true;") {
		t.Errorf("paginateAll=false (comment_all=0) must restrict limitPages=1 while keeping fetchReplies=true")
	}
	if !strings.Contains(jsSinglePage, "fetchSignedJSON(replyURL, true)") {
		t.Errorf("expected L2 reply fetcher to enable 1 empty-body retry via fetchSignedJSON(replyURL, true)")
	}
	if !strings.Contains(jsSinglePage, "const softDeadlineMS = 51500;") {
		t.Errorf("expected default softDeadlineMS=51500, got JS without expected token")
	}

	jsCapped := buildDouyinCommentFetchJS("7720936093516518507", 999, true, 1500)
	if !strings.Contains(jsCapped, "const limitPages = "+strconv.Itoa(maxAllowedDouyinCommentMaxPages)+";") {
		t.Errorf("expected JS limitPages capped at %d", maxAllowedDouyinCommentMaxPages)
	}
	if !strings.Contains(jsCapped, "const softDeadlineMS = 4000;") {
		t.Errorf("expected softDeadlineMS below 4000ms clamped to minimum 4000ms")
	}

	// Verify cmtSoftDeadline derives ~3500ms shorter than remaining evalCtx budget with 4000ms floor AND absolute Unix-ms anchor.
	ctx15, cancel15 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel15()
	eval15, cancelEval15 := cmtWithBoundedTimeout(ctx15, douyinCommentBrowserTimeout) // ~13s
	defer cancelEval15()
	eval15DL, _ := eval15.Deadline()
	gotBudget, gotAbsUnixMS := cmtSoftDeadline(eval15)
	if gotBudget < 8500 || gotBudget > 10000 {
		t.Errorf("expected ~9500ms softDeadlineMS from ~13s evalCtx, got %dms", gotBudget)
	}
	wantAbsUnixMS := eval15DL.Add(-douyinCommentSoftDeadlineReserve).UnixMilli()
	if gotAbsUnixMS != wantAbsUnixMS {
		t.Errorf("expected softDeadlineUnixMS=%d (evalCtx.Deadline - 3500ms), got %d", wantAbsUnixMS, gotAbsUnixMS)
	}
	ctxTight, cancelTight := context.WithTimeout(context.Background(), 4500*time.Millisecond)
	defer cancelTight()
	evalTight, cancelEvalTight := cmtWithBoundedTimeout(ctxTight, douyinCommentBrowserTimeout) // ~2.5s
	defer cancelEvalTight()
	if gotFloor := cmtSoftDeadlineMS(evalTight); gotFloor != minDouyinCommentSoftDeadlineMS {
		t.Errorf("expected tight evalCtx clamped to %dms, got %dms", minDouyinCommentSoftDeadlineMS, gotFloor)
	}

	// 2. Verify `bdturing-verify` risk_blocked partial payload marks HasMore=true without failing primary parse.
	media := contract.NewMediaData()
	media.Type = contract.MediaTypeImage
	media.Images = []string{"https://p3-sign.douyinpic.com/main.jpg"}

	err := enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params: map[string]string{
			"include_comments":  "true",
			"paginate_comments": "false",
		},
		AwemeID: "7720936093516518507",
		Media:   media,
		BrowserEval: func(ctx context.Context, targetURL, cookieHeader, asyncJSExpr string) (string, error) {
			if !strings.Contains(asyncJSExpr, "const limitPages = 1;") {
				t.Errorf("paginate_comments=false was not forwarded to JS generator")
			}
			dl, ok := ctx.Deadline()
			if !ok {
				t.Errorf("expected evalCtx passed to BrowserEval to carry a deadline")
			} else {
				wantUnixTok := fmt.Sprintf("const softDeadlineUnixMS = %d;", dl.Add(-douyinCommentSoftDeadlineReserve).UnixMilli())
				if !strings.Contains(asyncJSExpr, wantUnixTok) {
					t.Errorf("expected BrowserEval JS to carry %q", wantUnixTok)
				}
			}
			return `{"loaded":true,"has_more":true,"risk_blocked":true,"pages":[{"status_code":0,"has_more":0,"comments":[{"cid":"c_partial_1","text":"首屏已加载评论","user":{"uid":"u1","nickname":"用户1"}}]}]}`, nil
		},
	})
	if err != nil {
		t.Fatalf("risk_blocked partial parse returned unexpected error: %v", err)
	}
	st := media.Extra["comment_status"].(CommentStatus)
	if !st.Loaded || !st.HasMore || st.CommentCount != 1 || st.Source != "web_comment_api" {
		t.Fatalf("expected Loaded=true, HasMore=true on risk_blocked partial result, got %+v", st)
	}
}

func TestEnrichDouyinComments_IESDouyinHTTPFallback(t *testing.T) {
	const awemeID = "7720936093516518507"
	errNoBrowser := errors.New("mock: headless chrome binary not found")

	var fallbackHits atomic.Int32
	var leakedCookies atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		if origHost != "www.iesdouyin.com" || r.URL.Path != "/web/api/v2/comment/list/" {
			t.Errorf("unexpected fallback request: host=%s path=%s", origHost, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("aweme_id") != awemeID || r.URL.Query().Get("cursor") != "0" || r.URL.Query().Get("count") != "20" {
			t.Errorf("unexpected fallback query: %s", r.URL.RawQuery)
		}
		if r.Header.Get("Cookie") != "" {
			leakedCookies.Add(1)
		}
		fallbackHits.Add(1)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{
			"status_code": 0,
			"has_more": 1,
			"cursor": 20,
			"total": 187,
			"comments": [
				{
					"cid": "7721083662988509962",
					"text": "iesdouyin驼峰createTime热评1",
					"createTime": 1797670600,
					"digg_count": 521,
					"ip_label": "北京",
					"reply_comment_total": 12,
					"user": {
						"uid": "3847887118146347",
						"nickname": "噜噜不呼噜",
						"avatar_thumb": {"url_list": ["http://p11.douyinpic.com/avatar_ies_1.jpeg"]}
					}
				},
				{
					"cid": "7721083662988509963",
					"text": "iesdouyin下划线create_time热评2",
					"create_time": 1797670700,
					"digg_count": 88,
					"user": {
						"short_id": "2333942971",
						"nickname": "热评网友2"
					}
				}
			]
		}`))
	}))
	defer srv.Close()

	client := httpxtest.NewHostRewriteClient(srv)

	for _, tc := range []struct {
		name        string
		browserEval CommentBrowserEvalFunc
	}{
		{
			name:        "nil_browser_eval",
			browserEval: nil,
		},
		{
			name: "err_browser_not_found",
			browserEval: func(ctx context.Context, targetURL, cookieHeader, asyncJSExpr string) (string, error) {
				return "", errNoBrowser
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			media := contract.NewMediaData()
			media.Type = contract.MediaTypeLive
			media.Images = []string{"https://p3-sign.douyinpic.com/main.jpg"}
			media.LivePhoto = []contract.LivePhotoItem{{Image: "https://p3-sign.douyinpic.com/main.jpg", Video: "https://v3-default.douyinvod.com/main.mp4?mime_type=video_mp4"}}

			err := enrichDouyinComments(context.Background(), CommentEnrichInput{
				Client:       client,
				Params:       map[string]string{"include_comments": "1"},
				AwemeID:      awemeID,
				Media:        media,
				CookieHeader: "sessionid=secret_douyin_session",
				BrowserEval:  tc.browserEval,
				IsBrowserNotFound: func(err error) bool {
					return errors.Is(err, errNoBrowser)
				},
			})
			if err != nil {
				t.Fatalf("fallback enrichDouyinComments failed: %v", err)
			}

			st := media.Extra["comment_status"].(CommentStatus)
			if st.Source != "iesdouyin_v2_fallback" || !st.Requested || !st.Loaded || !st.HasMore || st.CommentCount != 2 {
				t.Fatalf("unexpected fallback comment_status: %+v", st)
			}

			cmts := media.Extra["comments"].([]CommentItem)
			if len(cmts) != 2 {
				t.Fatalf("expected 2 fallback comments, got %d", len(cmts))
			}
			if cmts[0].CreateTime != 1797670600 || cmts[0].PublishTime == "" || cmts[0].IPLocation != "北京" ||
				!strings.HasPrefix(cmts[0].Avatar, "https://") {
				t.Errorf("unexpected camelCase createTime comment[0]: %+v", cmts[0])
			}
			if cmts[1].CreateTime != 1797670700 || cmts[1].UserID != "2333942971" {
				t.Errorf("unexpected snake_case create_time comment[1]: %+v", cmts[1])
			}

			// Verify wire JSON marshaling matches 3.0 contract.
			rawJSON, mErr := contract.Marshal(contract.OK(media, ""))
			if mErr != nil || !json.Valid(rawJSON) {
				t.Fatalf("contract.Marshal failed: %v", mErr)
			}
		})
	}

	if fallbackHits.Load() != 2 {
		t.Errorf("expected 2 iesdouyin fallback HTTP hits, got %d", fallbackHits.Load())
	}
	if leakedCookies.Load() != 0 {
		t.Errorf("must not leak .douyin.com session cookies to cookie-free iesdouyin fallback, got %d leaks", leakedCookies.Load())
	}
}

func TestBuildPrimaryDouyinMediaItems_MixedGalleryAndWireJSONContractParity(t *testing.T) {
	const awemeID = "7350000000000000088"
	detail := map[string]any{
		"aweme_id": awemeID,
		"images": []any{
			map[string]any{
				"uri":      "tos-cn-i-0813/static_0",
				"width":    1080,
				"height":   1440,
				"url_list": []any{"https://p3-sign.douyinpic.com/static_0.webp"},
			},
			map[string]any{
				"uri":      "tos-cn-i-0813/live_1",
				"width":    1080,
				"height":   1440,
				"url_list": []any{"https://p3-sign.douyinpic.com/live_1.webp"},
				"video": map[string]any{
					"duration": 2100,
					"play_addr": map[string]any{
						"uri":      "v0200fg1_live_1",
						"width":    1080,
						"height":   1440,
						"url_list": []any{"https://v3-web.douyinvod.com/live_1_bak.mp4"},
					},
				},
			},
		},
	}
	media := contract.NewMediaData()
	media.Type = contract.MediaTypeLive
	media.Images = []string{
		"https://p3-sign.douyinpic.com/static_0.webp",
		"https://p3-sign.douyinpic.com/live_1.webp",
	}
	media.LivePhoto = []contract.LivePhotoItem{
		{
			Image: "https://p3-sign.douyinpic.com/live_1.webp",
			Video: "https://v3-default.douyinvod.com/orig/live_1.mp4?mime_type=video_mp4",
		},
	}

	primary := buildPrimaryDouyinMediaItems(awemeID, detail, media)
	if len(primary) != 2 {
		t.Fatalf("expected 2 primary items (1 image + 1 live_photo), got %d: %+v", len(primary), primary)
	}
	if primary[0].ID != awemeID+"_img_0" || primary[0].Kind != "image" || len(primary[0].VideoCandidates) != 0 {
		t.Errorf("unexpected primary[0]: %+v", primary[0])
	}
	if primary[1].ID != awemeID+"_live_1" || primary[1].Kind != "live_photo" || len(primary[1].VideoCandidates) < 1 {
		t.Errorf("unexpected primary[1]: %+v", primary[1])
	}

	// Verify exact wire JSON tag parity with xiaohongshu/model.go (#5 Section 一.2).
	rot := 0
	ch := 0
	hdr := 0
	sampleItem := UnifiedMediaItem{
		ID:          awemeID + "_cmtlive_100_0",
		Index:       2,
		Kind:        "comment_live_photo",
		FileID:      "tos-cn-i-p14lwwcsbr/fid_100",
		Width:       1080,
		Height:      1440,
		PreviewURL:  "https://p11-sign.douyinpic.com/prv.jpeg",
		OriginalURL: "https://p11-sign.douyinpic.com/orig.jpeg",
		ImageCandidates: []ImageCandidate{
			{URL: "https://p11-sign.douyinpic.com/orig.jpeg", CDN: "p11-sign.douyinpic.com", Format: "jpeg", Original: true, Signed: true},
		},
		VideoCandidates: []StreamCandidate{
			{
				URL:           "https://v11-cold1.douyinvod.com/live.mp4?mime_type=video_mp4",
				BackupURLs:    []string{},
				Codec:         "h264",
				Format:        "mp4",
				Quality:       "720p",
				QualityType:   contract.QualityType720P,
				Width:         720,
				Height:        960,
				BitRate:       874000,
				Size:          328572,
				SizeLabel:     "320.87KB",
				DurationMS:    2934,
				Rotate:        &rot,
				AudioChannels: &ch,
				HDRType:       &hdr,
				Original:      true,
				Watermarked:   false,
			},
		},
		CommentMeta: &CommentMediaMeta{
			CommentID: "100",
			UserID:    "u_100",
			UserName:  "测试用户",
			Content:   "实况评论",
		},
	}

	raw, err := contract.Marshal(sampleItem)
	if err != nil {
		t.Fatalf("Marshal UnifiedMediaItem failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal UnifiedMediaItem failed: %v", err)
	}
	for _, key := range []string{
		"id", "index", "kind", "file_id", "width", "height",
		"preview_url", "original_url", "image_candidates", "video_candidates", "comment_meta",
	} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("missing required UnifiedMediaItem JSON key %q in %s", key, string(raw))
		}
	}
}

func TestBuildDouyinCommentFetchJS_RuntimeExecutionWithMockWindowFetch(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping JS runtime verification")
	}

	const awemeID = "7720936093516518507"
	jsExpr := buildDouyinCommentFetchJS(awemeID, 4, true, 0)

	// 1. Verify multi-page list + bounded-concurrency v2 reply pagination + hidden 0x0 #nocaptcha-container immunity.
	harnessNormal := fmt.Sprintf(`
globalThis.document = {
	querySelectorAll: () => [
		{ id: 'nocaptcha-container', offsetWidth: 0, offsetHeight: 0 }
	]
};
let activeReplies = 0;
let maxConcurrentReplies = 0;
const seenURLs = [];
globalThis.window = {
	fetch: async (u, opts) => {
		seenURLs.push(u);
		if (!opts || opts.credentials !== 'include') {
			throw new Error('missing credentials:include');
		}
		if (u.startsWith('/aweme/v1/web/comment/list/')) {
			const isFirst = u.includes('cursor=0');
			const cmts = isFirst
				? [1,2,3,4,5].map(i => ({ cid: 'c_' + i, text: 't_' + i, reply_comment_total: 1 }))
				: [{ cid: 'c_6', text: 't_6', reply_comment_total: 0 }];
			return {
				status: 200,
				headers: { get: () => '' },
				text: async () => JSON.stringify({
					status_code: 0,
					cursor: isFirst ? 50 : 100,
					has_more: isFirst ? 1 : 0,
					total: 11,
					comments: cmts
				})
			};
		}
		if (u.startsWith('/aweme/v2/web/comment/list/reply/')) {
			activeReplies++;
			if (activeReplies > maxConcurrentReplies) maxConcurrentReplies = activeReplies;
			await new Promise(r => setTimeout(r, 15));
			activeReplies--;
			const m = u.match(/comment_id=([^&]+)/);
			const cid = m ? m[1] : 'unknown';
			return {
				status: 200,
				headers: { get: () => '' },
				text: async () => JSON.stringify({
					status_code: 0,
					cursor: 20,
					has_more: 0,
					comments: [{ cid: cid + '_sub_1', level: 2, reply_id: cid, text: 'sub_for_' + cid }]
				})
			};
		}
		throw new Error('unexpected URL: ' + u);
	}
};
(async () => {
	const raw = await (%s);
	const parsed = JSON.parse(raw);
	console.log(JSON.stringify({ parsed, maxConcurrentReplies, urlCount: seenURLs.length }));
})().catch(e => { console.error(e); process.exit(1); });
`, jsExpr)

	outBytes, runErr := exec.Command(nodeBin, "-e", harnessNormal).CombinedOutput()
	if runErr != nil {
		t.Fatalf("node execution of buildDouyinCommentFetchJS failed: %v\noutput: %s", runErr, string(outBytes))
	}
	var res struct {
		Parsed               json.RawMessage `json:"parsed"`
		MaxConcurrentReplies int             `json:"maxConcurrentReplies"`
		URLCount             int             `json:"urlCount"`
	}
	if err := json.Unmarshal(outBytes, &res); err != nil {
		t.Fatalf("unmarshal node output failed: %v (%s)", err, string(outBytes))
	}
	if res.MaxConcurrentReplies < 1 || res.MaxConcurrentReplies > 3 {
		t.Errorf("expected bounded reply concurrency in [1..3], got %d", res.MaxConcurrentReplies)
	}
	if res.URLCount != 7 { // 2 top-level pages + 5 reply threads
		t.Errorf("expected 7 fetch calls (2 list + 5 v2 replies), got %d", res.URLCount)
	}
	batch := decodeDouyinCommentsPayload(res.Parsed)
	if !batch.loaded || batch.hasMore || len(batch.nodes) != 6 || len(batch.repliesByRoot) != 5 {
		t.Fatalf("unexpected decoded batch from real JS execution: loaded=%v hasMore=%v nodes=%d replies=%d",
			batch.loaded, batch.hasMore, len(batch.nodes), len(batch.repliesByRoot))
	}

	// 2. Verify `bdturing-verify` header immediately triggers risk_blocked=true and stops fetching.
	harnessRisk := fmt.Sprintf(`
globalThis.document = { querySelectorAll: () => [] };
let calls = 0;
globalThis.window = {
	fetch: async () => {
		calls++;
		return {
			status: 200,
			headers: { get: (k) => k === 'bdturing-verify' ? '{"verify_type":"slide"}' : '' },
			text: async () => '{}'
		};
	}
};
(async () => {
	const raw = await (%s);
	console.log(JSON.stringify({ parsed: JSON.parse(raw), calls }));
})().catch(e => { console.error(e); process.exit(1); });
`, jsExpr)

	riskBytes, riskErr := exec.Command(nodeBin, "-e", harnessRisk).CombinedOutput()
	if riskErr != nil {
		t.Fatalf("node execution of bdturing-verify test failed: %v\noutput: %s", riskErr, string(riskBytes))
	}
	var riskRes struct {
		Parsed struct {
			Loaded      bool `json:"loaded"`
			HasMore     bool `json:"has_more"`
			RiskBlocked bool `json:"risk_blocked"`
		} `json:"parsed"`
		Calls int `json:"calls"`
	}
	if err := json.Unmarshal(riskBytes, &riskRes); err != nil {
		t.Fatalf("unmarshal risk node output failed: %v", err)
	}
	if !riskRes.Parsed.RiskBlocked || !riskRes.Parsed.HasMore || riskRes.Calls != 1 {
		t.Fatalf("expected immediate stop on bdturing-verify header (calls=1, risk_blocked=true), got %+v", riskRes)
	}

	// 3. Verify `comment_all=0` (paginateAll=false) fetches ONLY 1 L1 page even when has_more=1,
	// STILL expands L2 replies for that first L1 page, and retries once on an empty L2 reply body.
	jsFirstPageWithReplies := buildDouyinCommentFetchJS(awemeID, 30, false, 0)
	harnessSinglePageReplies := fmt.Sprintf(`
globalThis.document = { querySelectorAll: () => [] };
let listCalls = 0;
let replyAttempts = 0;
globalThis.window = {
	fetch: async (u) => {
		if (u.startsWith('/aweme/v1/web/comment/list/')) {
			listCalls++;
			return {
				status: 200,
				headers: { get: () => '' },
				text: async () => JSON.stringify({
					status_code: 0,
					cursor: 50,
					has_more: 1,
					total: 200,
					comments: [{ cid: 'root_1', text: '首屏根评论', reply_comment_total: 1 }]
				})
			};
		}
		if (u.startsWith('/aweme/v2/web/comment/list/reply/')) {
			replyAttempts++;
			if (replyAttempts === 1) {
				// First attempt returns transient empty body -> must retry once and recover!
				return { status: 200, headers: { get: () => '' }, text: async () => '   ' };
			}
			return {
				status: 200,
				headers: { get: () => '' },
				text: async () => JSON.stringify({
					status_code: 0,
					cursor: 20,
					has_more: 0,
					comments: [{
						cid: 'root_1_sub_1',
						level: 2,
						reply_id: 'root_1',
						text: '重试恢复的二级评论',
						image_list: [{
							origin_url: {
								uri: 'tos-cn-i-p14lwwcsbr/l2_retry_pic',
								width: 600,
								height: 800,
								url_list: ['https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/l2_retry_pic.jpeg']
							}
						}]
					}]
				})
			};
		}
		throw new Error('unexpected URL: ' + u);
	}
};
(async () => {
	const raw = await (%s);
	console.log(JSON.stringify({ parsed: JSON.parse(raw), listCalls, replyAttempts }));
})().catch(e => { console.error(e); process.exit(1); });
`, jsFirstPageWithReplies)

	spBytes, spErr := exec.Command(nodeBin, "-e", harnessSinglePageReplies).CombinedOutput()
	if spErr != nil {
		t.Fatalf("node execution of comment_all=0 + L2 retry test failed: %v\noutput: %s", spErr, string(spBytes))
	}
	var spRes struct {
		Parsed        json.RawMessage `json:"parsed"`
		ListCalls     int             `json:"listCalls"`
		ReplyAttempts int             `json:"replyAttempts"`
	}
	if err := json.Unmarshal(spBytes, &spRes); err != nil {
		t.Fatalf("unmarshal comment_all=0 node output failed: %v", err)
	}
	if spRes.ListCalls != 1 || spRes.ReplyAttempts != 2 {
		t.Fatalf("expected listCalls=1 and replyAttempts=2 (1 retry on empty body), got list=%d reply=%d",
			spRes.ListCalls, spRes.ReplyAttempts)
	}
	spBatch := decodeDouyinCommentsPayload(spRes.Parsed)
	spItems, spComments, spStatus := extractDouyinCommentMediaAndRecords(spBatch, awemeID, 0, "web_comment_api")
	if !spStatus.Loaded || !spStatus.HasMore || len(spComments) != 1 || len(spComments[0].SubComments) != 1 || len(spItems) != 1 {
		t.Fatalf("expected 1 L1 + 1 recovered L2 reply + 1 L2 image + HasMore=true, got status=%+v cmts=%+v items=%+v",
			spStatus, spComments, spItems)
	}

	// 4. Verify soft JS deadline (`softDeadlineMS`) stops cleanly before budget expiry on 1,000-comment posts,
	// sets truncated_by_budget=true & has_more=true, and preserves all already-fetched L1/L2 comments & media.
	jsSoftBudget := buildDouyinCommentFetchJS(awemeID, 20, true, 5000)
	harnessBudgetL1 := fmt.Sprintf(`
globalThis.document = { querySelectorAll: () => [] };
let fakeNow = 1000000;
Date.now = () => fakeNow;
let listCalls = 0;
globalThis.window = {
	fetch: async (u) => {
		if (u.startsWith('/aweme/v1/web/comment/list/')) {
			listCalls++;
			fakeNow += 2000; // After 3 pages (6000ms >= 5000ms softDeadlineMS), loop must stop cleanly!
			return {
				status: 200,
				headers: { get: () => '' },
				text: async () => JSON.stringify({
					status_code: 0,
					cursor: listCalls * 50,
					has_more: 1,
					total: 1000,
					comments: [{
						cid: 'l1_page_' + listCalls,
						text: '第' + listCalls + '页大帖评论',
						reply_comment_total: 2,
						image_list: [{
							origin_url: {
								uri: 'tos-cn-i-p14lwwcsbr/budget_pic_' + listCalls,
								width: 720,
								height: 720,
								url_list: ['https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/budget_pic_' + listCalls + '.jpeg']
							}
						}]
					}]
				})
			};
		}
		throw new Error('L2 should not start after L1 budget truncation: ' + u);
	}
};
(async () => {
	const raw = await (%s);
	console.log(JSON.stringify({ parsed: JSON.parse(raw), listCalls }));
})().catch(e => { console.error(e); process.exit(1); });
`, jsSoftBudget)

	b1Bytes, b1Err := exec.Command(nodeBin, "-e", harnessBudgetL1).CombinedOutput()
	if b1Err != nil {
		t.Fatalf("node execution of L1 softDeadlineMS test failed: %v\noutput: %s", b1Err, string(b1Bytes))
	}
	var b1Res struct {
		Parsed    json.RawMessage `json:"parsed"`
		ListCalls int             `json:"listCalls"`
	}
	if err := json.Unmarshal(b1Bytes, &b1Res); err != nil {
		t.Fatalf("unmarshal L1 softDeadlineMS output failed: %v", err)
	}
	if b1Res.ListCalls != 3 {
		t.Fatalf("expected L1 pagination to stop cleanly at 3 pages when 5000ms budget reached, got %d calls", b1Res.ListCalls)
	}
	var b1Flags struct {
		Loaded            bool `json:"loaded"`
		HasMore           bool `json:"has_more"`
		TruncatedByBudget bool `json:"truncated_by_budget"`
	}
	if err := json.Unmarshal(b1Res.Parsed, &b1Flags); err != nil || !b1Flags.Loaded || !b1Flags.HasMore || !b1Flags.TruncatedByBudget {
		t.Fatalf("expected loaded=true, has_more=true, truncated_by_budget=true, got %+v (err=%v)", b1Flags, err)
	}
	b1Batch := decodeDouyinCommentsPayload(b1Res.Parsed)
	b1Items, b1Comments, b1Status := extractDouyinCommentMediaAndRecords(b1Batch, awemeID, 0, "web_comment_api")
	if !b1Status.Loaded || !b1Status.HasMore || len(b1Comments) != 3 || len(b1Items) != 3 {
		t.Fatalf("expected all 3 partial L1 pages + 3 images preserved on soft deadline, got status=%+v cmts=%d items=%d",
			b1Status, len(b1Comments), len(b1Items))
	}

	// 4b. Soft deadline reached mid-way through L2 sub-reply fetching (when L1 itself had has_more=0):
	// must still report has_more=true, truncated_by_budget=true, and preserve L1 + already-fetched L2 replies.
	harnessBudgetL2 := fmt.Sprintf(`
globalThis.document = { querySelectorAll: () => [] };
let fakeNow = 2000000;
Date.now = () => fakeNow;
let replyCalls = 0;
globalThis.window = {
	fetch: async (u) => {
		if (u.startsWith('/aweme/v1/web/comment/list/')) {
			fakeNow += 1000;
			return {
				status: 200,
				headers: { get: () => '' },
				text: async () => JSON.stringify({
					status_code: 0,
					cursor: 50,
					has_more: 0,
					total: 6,
					comments: [1,2,3,4,5,6].map(i => ({ cid: 'r_' + i, text: 'root_' + i, reply_comment_total: 1 }))
				})
			};
		}
		if (u.startsWith('/aweme/v2/web/comment/list/reply/')) {
			replyCalls++;
			fakeNow += 2000;
			const m = u.match(/comment_id=([^&]+)/);
			const cid = m ? m[1] : 'unknown';
			return {
				status: 200,
				headers: { get: () => '' },
				text: async () => JSON.stringify({
					status_code: 0,
					cursor: 20,
					has_more: 0,
					comments: [{ cid: cid + '_s1', level: 2, reply_id: cid, text: 'sub_' + cid }]
				})
			};
		}
		throw new Error('unexpected URL: ' + u);
	}
};
(async () => {
	const raw = await (%s);
	console.log(JSON.stringify({ parsed: JSON.parse(raw), replyCalls }));
})().catch(e => { console.error(e); process.exit(1); });
`, jsSoftBudget)

	b2Bytes, b2Err := exec.Command(nodeBin, "-e", harnessBudgetL2).CombinedOutput()
	if b2Err != nil {
		t.Fatalf("node execution of L2 softDeadlineMS test failed: %v\noutput: %s", b2Err, string(b2Bytes))
	}
	var b2Res struct {
		Parsed     json.RawMessage `json:"parsed"`
		ReplyCalls int             `json:"replyCalls"`
	}
	if err := json.Unmarshal(b2Bytes, &b2Res); err != nil {
		t.Fatalf("unmarshal L2 softDeadlineMS output failed: %v", err)
	}
	if b2Res.ReplyCalls < 1 || b2Res.ReplyCalls >= 6 {
		t.Fatalf("expected partial L2 reply calls (1..5 of 6) before soft deadline, got %d", b2Res.ReplyCalls)
	}
	b2Batch := decodeDouyinCommentsPayload(b2Res.Parsed)
	_, b2Comments, b2Status := extractDouyinCommentMediaAndRecords(b2Batch, awemeID, 0, "web_comment_api")
	if !b2Status.Loaded || !b2Status.HasMore || len(b2Comments) != 6 || b2Status.CommentCount != 6+b2Res.ReplyCalls {
		t.Fatalf("expected all 6 L1 + %d partial L2 replies preserved with HasMore=true, got status=%+v len=%d",
			b2Res.ReplyCalls, b2Status, len(b2Comments))
	}

	// 5. Verify absolute wall-clock anchor (`softDeadlineUnixMS`) when headless Chrome cold-start + bdms ready
	// consumes 6s before `Runtime.evaluate` begins: JS must stop at `softDeadlineUnixMS` (3.5s BEFORE `evalCtx.Deadline()`)
	// rather than drifting to `now0 + softDeadlineMS` past `evalCtx.Deadline()`.
	const (
		simTStartUnixMS       int64 = 1797750000000 // > 1e12 realistic wall-clock epoch ms
		simEvalDeadlineUnixMS int64 = simTStartUnixMS + 13500
		simSoftDeadlineMS     int64 = 10000 // 13500 - 3500
		simSoftDeadlineUnixMS int64 = simEvalDeadlineUnixMS - 3500 // simTStartUnixMS + 10000
		simBrowserStartupMS   int64 = 6000 // 6s spent in Chrome launch + Navigate + waitDouyinPageReadyNoCaptcha
	)
	jsColdStartAnchored := buildDouyinCommentFetchJS(awemeID, 20, true, simSoftDeadlineMS, simSoftDeadlineUnixMS)
	harnessColdStart := fmt.Sprintf(`
globalThis.document = { querySelectorAll: () => [] };
// JS begins 6,000ms after evalCtx started (only 4,000ms left until softDeadlineUnixMS, 7,500ms until hard evalCtx.Deadline).
let fakeNow = %d;
Date.now = () => fakeNow;
let listCalls = 0;
globalThis.window = {
	fetch: async (u) => {
		if (u.startsWith('/aweme/v1/web/comment/list/')) {
			listCalls++;
			fakeNow += 2000;
			return {
				status: 200,
				headers: { get: () => '' },
				text: async () => JSON.stringify({
					status_code: 0,
					cursor: listCalls * 50,
					has_more: 1,
					total: 1000,
					comments: [{ cid: 'anchored_c_' + listCalls, text: '冷启动锚定评论_' + listCalls, reply_comment_total: 0 }]
				})
			};
		}
		throw new Error('unexpected URL: ' + u);
	}
};
(async () => {
	const raw = await (%s);
	console.log(JSON.stringify({ parsed: JSON.parse(raw), listCalls, endedAt: fakeNow }));
})().catch(e => { console.error(e); process.exit(1); });
`, simTStartUnixMS+simBrowserStartupMS, jsColdStartAnchored)

	csBytes, csErr := exec.Command(nodeBin, "-e", harnessColdStart).CombinedOutput()
	if csErr != nil {
		t.Fatalf("node execution of 6s cold-start softDeadlineUnixMS test failed: %v\noutput: %s", csErr, string(csBytes))
	}
	var csRes struct {
		Parsed    json.RawMessage `json:"parsed"`
		ListCalls int             `json:"listCalls"`
		EndedAt   int64           `json:"endedAt"`
	}
	if err := json.Unmarshal(csBytes, &csRes); err != nil {
		t.Fatalf("unmarshal cold-start anchor output failed: %v", err)
	}
	// Without softDeadlineUnixMS, JS would run 5 pages until T+16000ms (2.5s AFTER hard evalCtx.Deadline T+13500ms!).
	// With softDeadlineUnixMS=T+10000ms, JS stops cleanly after 2 pages at T+10000ms (3.5s BEFORE hard evalCtx.Deadline!).
	if csRes.ListCalls != 2 || csRes.EndedAt > simSoftDeadlineUnixMS {
		t.Fatalf("expected cold-start anchored JS to stop after 2 pages at <= %d (3.5s before hard deadline %d), got calls=%d endedAt=%d",
			simSoftDeadlineUnixMS, simEvalDeadlineUnixMS, csRes.ListCalls, csRes.EndedAt)
	}
	csBatch := decodeDouyinCommentsPayload(csRes.Parsed)
	_, csComments, csStatus := extractDouyinCommentMediaAndRecords(csBatch, awemeID, 0, "web_comment_api")
	if !csStatus.Loaded || !csStatus.HasMore || len(csComments) != 2 {
		t.Fatalf("expected 2 partial pages preserved with Loaded=true HasMore=true after 6s browser cold start, got status=%+v len=%d",
			csStatus, len(csComments))
	}
}

func TestEnrichDouyinComments_ErrorReasonClassificationAndOmissionOnSuccess(t *testing.T) {
	const awemeID = "7720936093516518507"
	makeMedia := func() *contract.MediaData {
		m := contract.NewMediaData()
		m.Type = contract.MediaTypeImage
		m.Images = []string{"https://p3-sign.douyinpic.com/main.jpg"}
		return m
	}

	// 1. Normal success MUST omit `error_reason` from marshaled JSON.
	okMedia := makeMedia()
	if err := enrichDouyinComments(context.Background(), CommentEnrichInput{
		Params:  map[string]string{"include_comments": "1"},
		AwemeID: awemeID,
		Media:   okMedia,
		BrowserEval: func(ctx context.Context, targetURL, cookieHeader, asyncJSExpr string) (string, error) {
			return `{"loaded":true,"has_more":false,"status_code":0,"pages":[{"status_code":0,"has_more":0,"comments":[{"cid":"c_ok","text":"ok","user":{"uid":"u1","nickname":"n1"}}]}]}`, nil
		},
	}); err != nil {
		t.Fatalf("normal enrichDouyinComments failed: %v", err)
	}
	okSt := okMedia.Extra["comment_status"].(CommentStatus)
	if okSt.ErrorReason != "" {
		t.Fatalf("expected empty ErrorReason on normal success, got %+v", okSt)
	}
	rawSt, _ := json.Marshal(okSt)
	if strings.Contains(string(rawSt), "error_reason") {
		t.Fatalf("error_reason must be omitted from JSON on normal success: %s", string(rawSt))
	}

	// 2. evalErr != nil MUST set HasMore=true and accurate ErrorReason.
	for _, tc := range []struct {
		name       string
		evalOut    string
		evalErr    error
		wantReason string
	}{
		{name: "captcha", evalErr: contract.WrapError(contract.CodeTooManyRequests, "captcha", ErrCaptchaRequired), wantReason: "captcha_required"},
		{name: "timeout", evalErr: context.DeadlineExceeded, wantReason: "timeout"},
		{name: "browser_error", evalErr: errors.New("cdp crash"), wantReason: "browser_error"},
		{name: "invalid_non_json", evalOut: "not-json", evalErr: nil, wantReason: "invalid_response"},
		{name: "empty_output", evalOut: "   ", evalErr: nil, wantReason: "invalid_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := makeMedia()
			err := enrichDouyinComments(context.Background(), CommentEnrichInput{
				Params:  map[string]string{"include_comments": "1"},
				AwemeID: awemeID,
				Media:   m,
				BrowserEval: func(ctx context.Context, targetURL, cookieHeader, asyncJSExpr string) (string, error) {
					return tc.evalOut, tc.evalErr
				},
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			st := m.Extra["comment_status"].(CommentStatus)
			if st.Loaded || !st.HasMore || st.ErrorReason != tc.wantReason {
				t.Fatalf("got status %+v, want Loaded=false HasMore=true ErrorReason=%q", st, tc.wantReason)
			}
		})
	}
}

func TestBuildDouyinCommentFetchJS_StrictValidationLoginRequiredAndCursorGuards(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping JS strict validation tests")
	}
	const awemeID = "7720936093516518507"
	jsExpr := buildDouyinCommentFetchJS(awemeID, 5, true, 0)

	if !strings.Contains(jsExpr, "finally {\n\t\t\t\tif (timer) clearTimeout(timer);\n\t\t\t}") {
		t.Fatalf("expected clearTimeout(timer) inside finally covering resp.text()")
	}

	runJS := func(t *testing.T, fetchBodyJS string) (decodedDouyinCommentsBatch, json.RawMessage, int) {
		t.Helper()
		harness := fmt.Sprintf(`
globalThis.document = { querySelectorAll: () => [] };
let calls = 0;
globalThis.window = { fetch: async (u) => { calls++; %s } };
(async () => {
	const raw = await (%s);
	console.log(JSON.stringify({ parsed: JSON.parse(raw), calls }));
})().catch(e => { console.error(e); process.exit(1); });
`, fetchBodyJS, jsExpr)
		out, runErr := exec.Command(nodeBin, "-e", harness).CombinedOutput()
		if runErr != nil {
			t.Fatalf("node execution failed: %v\noutput: %s", runErr, string(out))
		}
		var wrap struct {
			Parsed json.RawMessage `json:"parsed"`
			Calls  int             `json:"calls"`
		}
		if err := json.Unmarshal(out, &wrap); err != nil {
			t.Fatalf("unmarshal node output: %v (%s)", err, string(out))
		}
		return decodeDouyinCommentsPayload(wrap.Parsed), wrap.Parsed, wrap.Calls
	}

	t.Run("EmptyObjectResponseNotLoadedAndInvalidResponse", func(t *testing.T) {
		batch, _, _ := runJS(t, `return { status: 200, headers: { get: () => '' }, text: async () => '{}' };`)
		if batch.loaded || !batch.hasMore || batch.errorReason != "invalid_response" {
			t.Fatalf("HTTP 200 {} must NOT report loaded=true; got loaded=%v hasMore=%v reason=%q", batch.loaded, batch.hasMore, batch.errorReason)
		}
	})

	t.Run("L2EmptyObjectDoesNotExhaustReplies", func(t *testing.T) {
		batch, _, _ := runJS(t, `
if (u.includes('/comment/list/?')) {
	return { status: 200, headers: { get: () => '' }, text: async () => JSON.stringify({
		status_code: 0, cursor: 50, has_more: 0, comments: [{ cid: 'r1', text: 'root', reply_comment_total: 5 }]
	}) };
}
return { status: 200, headers: { get: () => '' }, text: async () => '{}' };
`)
		if !batch.loaded || !batch.hasMore || batch.exhaustedRoots["r1"] {
			t.Fatalf("L2 HTTP 200 {} must NOT mark root exhausted; got loaded=%v hasMore=%v exhausted=%v", batch.loaded, batch.hasMore, batch.exhaustedRoots)
		}
	})

	t.Run("StatusCode8PropagatesLoginRequiredOnPage0AndPage1", func(t *testing.T) {
		b0, _, _ := runJS(t, `return { status: 200, headers: { get: () => '' }, text: async () => '{"status_code":8}' };`)
		if b0.loaded || !b0.hasMore || b0.errorReason != "login_required" {
			t.Fatalf("page 0 status_code=8 expected loaded=false hasMore=true login_required, got %+v", b0)
		}

		b1, _, _ := runJS(t, `
if (u.includes('cursor=0')) {
	return { status: 200, headers: { get: () => '' }, text: async () => JSON.stringify({
		status_code: 0, cursor: 50, has_more: 1, comments: [{ cid: 'p1', text: 'first page', reply_comment_total: 0 }]
	}) };
}
return { status: 200, headers: { get: () => '' }, text: async () => '{"status_code":8}' };
`)
		if !b1.loaded || !b1.hasMore || b1.errorReason != "login_required" || len(b1.nodes) != 1 {
			t.Fatalf("page 1 status_code=8 expected partial page preserved + login_required, got loaded=%v hasMore=%v reason=%q nodes=%d",
				b1.loaded, b1.hasMore, b1.errorReason, len(b1.nodes))
		}
	})

	t.Run("NonAdvancingNaNCursorAndEmptyL1PageResetHasMore", func(t *testing.T) {
		// cursor=0 on page 0 -> must stop after 1 call without looping
		bZero, _, callsZero := runJS(t, `return { status: 200, headers: { get: () => '' }, text: async () => JSON.stringify({ status_code: 0, cursor: 0, has_more: 1, comments: [{ cid: 'c1', text: 't' }] }) };`)
		if callsZero != 1 || bZero.hasMore {
			t.Fatalf("expected cursor=0 to stop in 1 call with hasMore=false, got calls=%d hasMore=%v", callsZero, bZero.hasMore)
		}

		// NaN cursor -> must stop after 1 call without looping
		bNaN, _, callsNaN := runJS(t, `return { status: 200, headers: { get: () => '' }, text: async () => JSON.stringify({ status_code: 0, cursor: 'bad_cursor', has_more: 1, comments: [{ cid: 'c1', text: 't' }] }) };`)
		if callsNaN != 1 || bNaN.hasMore {
			t.Fatalf("expected NaN cursor to stop in 1 call with hasMore=false, got calls=%d hasMore=%v", callsNaN, bNaN.hasMore)
		}

		// Empty comments with has_more=1 -> must reset hasMore=false
		bEmpty, _, callsEmpty := runJS(t, `return { status: 200, headers: { get: () => '' }, text: async () => JSON.stringify({ status_code: 0, cursor: 50, has_more: 1, comments: [] }) };`)
		if callsEmpty != 1 || bEmpty.hasMore || !bEmpty.loaded {
			t.Fatalf("expected empty L1 page to reset hasMore=false, got calls=%d loaded=%v hasMore=%v", callsEmpty, bEmpty.loaded, bEmpty.hasMore)
		}
	})
}

func TestDouyinComments_OrphanRepliesEnvelopesPrimaryMetadataAndFineGrainedEdges(t *testing.T) {
	const awemeID = "7720936093516518507"

	t.Run("OrphanRepliesByRootPreservedWhenL1NodesOutnumberOrphans", func(t *testing.T) {
		payload := `{
			"pages": [{
				"status_code": 0,
				"has_more": 0,
				"comments": [
					{"cid": "l1_1", "text": "一级评论1"},
					{"cid": "l1_2", "text": "一级评论2"},
					{"cid": "l1_3", "text": "一级评论3"}
				]
			}],
			"replies": {
				"missing_root_99": [{
					"cid": "orphan_sub_1",
					"text": "孤儿回复含图",
					"image_list": [{
						"origin_url": {
							"uri": "tos-cn-i-p14lwwcsbr/orphan_pic_1",
							"width": 500,
							"height": 500,
							"url_list": ["https://p11-sign.douyinpic.com/tos-cn-i-p14lwwcsbr/orphan_pic_1.jpeg"]
						}
					}]
				}]
			}
		}`
		batch := decodeDouyinCommentsPayload([]byte(payload))
		items, cmts, st := extractDouyinCommentMediaAndRecords(batch, awemeID, 0, "comments_data")
		if len(cmts) != 4 || len(items) != 1 || st.PictureCount != 1 {
			t.Fatalf("expected orphan reply and its media preserved alongside 3 L1 nodes, got cmts=%d items=%d st=%+v", len(cmts), len(items), st)
		}
		if cmts[3].CommentID != "orphan_sub_1" || cmts[3].ReplyToID != "missing_root_99" {
			t.Fatalf("unexpected orphan comment record: %+v", cmts[3])
		}
	})

	t.Run("DecodeEnvelopeFixes_PureArrayRepliesCommentIDArrayStickyHasMoreAndNestedPages", func(t *testing.T) {
		// 1. Pure array `replies` without `exhausted_replies` MUST NOT suppress HasMore when reply_comment_total > len(sub).
		pureArrPayload := `{
			"pages": [{"status_code": 0, "has_more": 0, "comments": [{"cid": "r1", "text": "root", "reply_comment_total": 10}]}],
			"replies": {"r1": [{"cid": "s1", "text": "only 1 of 10"}]}
		}`
		b1 := decodeDouyinCommentsPayload([]byte(pureArrPayload))
		if b1.exhaustedRoots["r1"] {
			t.Fatalf("pure array replies must NOT auto-mark root exhausted")
		}
		_, _, st1 := extractDouyinCommentMediaAndRecords(b1, awemeID, 0, "comments_data")
		if !st1.HasMore {
			t.Fatalf("expected HasMore=true when reply_comment_total=10 > 1 and root not exhausted, got %+v", st1)
		}

		// 2. Envelope array starting with `{"comment_id":"root1","comments":[...]}` must decode as reply envelope.
		cmtIDEnvArr := `[{"comment_id":"root1","has_more":0,"comments":[{"cid":"sub_a","text":"子回复A"}]}]`
		b2 := decodeDouyinCommentsPayload([]byte(cmtIDEnvArr))
		if len(b2.repliesByRoot["root1"]) != 1 || b2.repliesByRoot["root1"][0].resolvedID() != "sub_a" {
			t.Fatalf("expected comment_id reply envelope array decoded into repliesByRoot[root1], got nodes=%d replies=%+v", len(b2.nodes), b2.repliesByRoot)
		}

		// 3. Multi-page sub-reply envelope array: page 1 has_more=1, page 2 has_more=0 -> final hasMore MUST be false!
		multiSubArr := `[
			{"comment_id":"root1","has_more":1,"comments":[{"cid":"s1","text":"p1"}]},
			{"comment_id":"root1","has_more":0,"comments":[{"cid":"s2","text":"p2"}]}
		]`
		b3 := decodeDouyinCommentsPayload([]byte(multiSubArr))
		if b3.hasMore || !b3.exhaustedRoots["root1"] || len(b3.repliesByRoot["root1"]) != 2 {
			t.Fatalf("expected non-sticky subHasMoreByRoot to clear hasMore on page 2, got hasMore=%v exhausted=%v len=%d",
				b3.hasMore, b3.exhaustedRoots, len(b3.repliesByRoot["root1"]))
		}

		// 4. Nested page carrying `replies` / `exhausted_replies` merges back into outer batch.
		nestedPages := `{
			"pages": [{
				"pages": [{"status_code": 0, "has_more": 0, "comments": [{"cid": "nr1", "text": "nested root", "reply_comment_total": 1}]}],
				"replies": {"nr1": [{"cid": "ns1", "text": "nested sub"}]},
				"exhausted_replies": {"nr1": true}
			}]
		}`
		b4 := decodeDouyinCommentsPayload([]byte(nestedPages))
		if len(b4.nodes) != 1 || len(b4.repliesByRoot["nr1"]) != 1 || !b4.exhaustedRoots["nr1"] {
			t.Fatalf("expected nested page replies & exhaustedRoots merged, got nodes=%d replies=%+v exhausted=%+v",
				len(b4.nodes), b4.repliesByRoot, b4.exhaustedRoots)
		}
	})

	t.Run("PrimaryVideoAndLiveStreamsPreserveExtractVideoStreamsMetadata", func(t *testing.T) {
		// Main video selected 720p h265 (excluded from VideoBackup as mainURL) while video top-level is 1080p.
		detailVid := map[string]any{
			"aweme_id": awemeID,
			"video": map[string]any{
				"width":    1080,
				"height":   1920,
				"duration": 12000,
				"bit_rate": []any{
					map[string]any{
						"gear_name": "normal_720_0",
						"bit_rate":  1650000,
						"is_h265":   1,
						"play_addr": map[string]any{
							"width":     720,
							"height":    1280,
							"data_size": 3145728,
							"url_list":  []any{"https://v3-web.douyinvod.com/720_h265.mp4"},
						},
					},
				},
			},
		}
		mVid := contract.NewMediaData()
		mVid.Type = contract.MediaTypeVideo
		mVid.URL = "https://v3-web.douyinvod.com/720_h265.mp4?mime_type=video_mp4"
		mVid.Quality = "720p"
		mVid.Size = 0 // forces fallback to matched tier Size
		itemsVid := buildPrimaryDouyinMediaItems(awemeID, detailVid, mVid)
		if len(itemsVid) == 0 || len(itemsVid[0].VideoCandidates) != 1 {
			t.Fatalf("unexpected primary video items: %+v", itemsVid)
		}
		vc := itemsVid[0].VideoCandidates[0]
		if vc.Codec != "h265" || vc.Width != 720 || vc.Height != 1280 || vc.BitRate != 1650000 || vc.Size != 3145728 || vc.StreamDesc != "normal_720_0" {
			t.Fatalf("primary video candidate lost extractVideoStreams metadata: %+v", vc)
		}

		// Live Photo whose 302 failed and fell back to a bit_rate h265 tier -> must preserve metadata & Original=false.
		liveVideoMap := map[string]any{
			"duration": 500, // 500ms sub-second duration!
			"bit_rate": []any{
				map[string]any{
					"gear_name": "live_720_h265",
					"bit_rate":  980000,
					"is_h265":   1,
					"play_addr": map[string]any{
						"width":     720,
						"height":    960,
						"data_size": 204800,
						"url_list":  []any{"https://v3-web.douyinvod.com/live_fallback.mp4"},
					},
				},
			},
		}
		streams := cmtBuildPrimaryLiveStreams("https://v3-web.douyinvod.com/live_fallback.mp4", liveVideoMap, 1080, 1440)
		if len(streams) != 1 {
			t.Fatalf("expected 1 deduplicated live stream, got %+v", streams)
		}
		ls := streams[0]
		if ls.Codec != "h265" || ls.BitRate != 980000 || ls.Size != 204800 || ls.StreamDesc != "live_720_h265" || ls.Original || ls.DurationMS != 500 {
			t.Fatalf("primary live stream lost metadata or misclassified duration/original: %+v", ls)
		}
	})

	t.Run("FineGrainedEdges_SubSecondLiveNo720pGuessFlatL2ReplyToAndMixedPopGuard", func(t *testing.T) {
		// 1 & 2 & 3: Sub-second duration 500ms, no fabricated "720p", PlayAddr dims fallback, flat L2 without `level`.
		edgePayload := `[
			{
				"cid": "flat_l2_no_level",
				"reply_id": "root_100",
				"text": "缺level字段的扁平二级评论",
				"image_list": [
					{
						"origin_url": {"uri": "tos-cn-i-p14lwwcsbr/no_meta_lp", "url_list": ["https://p11-sign.douyinpic.com/no_meta_lp.jpg"]},
						"live_video": {
							"url_list": ["https://v11-cold1.douyinvod.com/subsec.mp4"],
							"duration": 500
						}
					},
					{
						"origin_url": {"uri": "tos-cn-i-p14lwwcsbr/playaddr_dims_lp", "url_list": ["https://p11-sign.douyinpic.com/playaddr_dims.jpg"]},
						"live_video": {
							"duration": 2.5,
							"play_addr": {
								"width": 1080,
								"height": 1440,
								"url_list": ["https://v11-cold1.douyinvod.com/playaddr_dims.mp4"]
							}
						}
					}
				]
			}
		]`
		batch := decodeDouyinCommentsPayload([]byte(edgePayload))
		items, cmts, _ := extractDouyinCommentMediaAndRecords(batch, awemeID, 0, "comments_data")
		if len(cmts) != 1 || cmts[0].ReplyToID != "root_100" {
			t.Fatalf("expected flat L2 without level to keep ReplyToID=root_100, got %+v", cmts)
		}
		if len(items) != 2 {
			t.Fatalf("expected 2 live photo items, got %d", len(items))
		}
		vc0 := items[0].VideoCandidates[0]
		if vc0.DurationMS != 500 || vc0.Quality != "" || vc0.QualityType != 0 {
			t.Fatalf("expected 500ms preserved and no fabricated 720p quality, got %+v", vc0)
		}
		vc1 := items[1].VideoCandidates[0]
		if vc1.DurationMS != 2500 || vc1.Width != 1080 || vc1.Height != 1440 || vc1.Quality != "1080p" {
			t.Fatalf("expected PlayAddr dims 1080x1440 & 2.5s->2500ms, got %+v", vc1)
		}

		// 4. Mixed work where static slot 0 shares the exact image URL with live slot 1 MUST NOT steal live slot 1's video!
		const sharedURL = "https://p3-sign.douyinpic.com/shared_frame.webp"
		mixedDetail := map[string]any{
			"aweme_id": awemeID,
			"images": []any{
				map[string]any{"uri": "u0", "width": 1080, "height": 1440, "url_list": []any{sharedURL}},
				map[string]any{
					"uri": "u1", "width": 1080, "height": 1440, "url_list": []any{sharedURL},
					"video": map[string]any{
						"duration":  2000,
						"play_addr": map[string]any{"url_list": []any{"https://v3-web.douyinvod.com/slot1_bak.mp4"}},
					},
				},
			},
		}
		mixedMedia := contract.NewMediaData()
		mixedMedia.Type = contract.MediaTypeLive
		mixedMedia.Images = []string{sharedURL, sharedURL}
		mixedMedia.LivePhoto = []contract.LivePhotoItem{{Image: sharedURL, Video: "https://v3-default.douyinvod.com/orig/slot1.mp4?mime_type=video_mp4"}}
		mixedItems := buildPrimaryDouyinMediaItems(awemeID, mixedDetail, mixedMedia)
		if len(mixedItems) != 2 || mixedItems[0].Kind != "image" || mixedItems[1].Kind != "live_photo" {
			t.Fatalf("static slot 0 stole live slot 1 video on shared URL: %+v", mixedItems)
		}
		if len(mixedItems[1].VideoCandidates) == 0 || !strings.Contains(mixedItems[1].VideoCandidates[0].URL, "orig/slot1.mp4") {
			t.Fatalf("expected live slot 1 to keep orig/slot1.mp4, got %+v", mixedItems[1].VideoCandidates)
		}
	})
}
