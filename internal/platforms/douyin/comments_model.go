package douyin

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// --- Strongly Typed Wire Models for `data.extra` (Aligned 1:1 with `xiaohongshu/model.go`) ---

// ImageCandidate describes a single CDN candidate URL for a static or Live Photo image.
type ImageCandidate struct {
	URL      string `json:"url"`
	CDN      string `json:"cdn"`
	Format   string `json:"format,omitempty"`
	Original bool   `json:"original"`
	Signed   bool   `json:"signed,omitempty"`
}

// StreamCandidate describes a single video or Live Photo stream candidate with container/codec/duration metadata.
type StreamCandidate struct {
	URL             string   `json:"url"`
	BackupURLs      []string `json:"backup_urls"`
	Codec           string   `json:"codec"`
	Format          string   `json:"format"`
	Quality         string   `json:"quality"`
	QualityType     int      `json:"quality_type"`
	Width           int      `json:"width"`
	Height          int      `json:"height"`
	BitRate         int64    `json:"bit_rate"`
	AudioBitRate    int64    `json:"audio_bit_rate,omitempty"`
	Size            int64    `json:"size"`
	SizeLabel       string   `json:"size_label"`
	DurationMS      int64    `json:"duration_ms"`
	FPS             float64  `json:"fps,omitempty"`
	EstimatedFrames int      `json:"estimated_frames,omitempty"`
	Rotate          *int     `json:"rotate,omitempty"`
	AudioChannels   *int     `json:"audio_channels,omitempty"`
	HDRType         *int     `json:"hdr_type,omitempty"`
	StreamType      int      `json:"stream_type,omitempty"`
	StreamDesc      string   `json:"stream_desc,omitempty"`
	Original        bool     `json:"original"`
	Watermarked     bool     `json:"watermarked"`
}

// CommentMediaMeta carries the comment context for a comment media item
// (`kind == "comment_image" | "comment_live_photo" | "comment_video"`).
type CommentMediaMeta struct {
	CommentID string `json:"comment_id"`
	UserID    string `json:"user_id,omitempty"`
	UserName  string `json:"user_name,omitempty"`
	Content   string `json:"content,omitempty"`
}

// CommentItem represents a structured comment (L1 or expanded L2 sub-comment) under `data.extra.comments`.
type CommentItem struct {
	CommentID   string        `json:"comment_id"`
	UserID      string        `json:"user_id,omitempty"`
	UserName    string        `json:"user_name,omitempty"`
	Avatar      string        `json:"avatar,omitempty"`
	Content     string        `json:"content"`
	LikeCount   int64         `json:"like_count,omitempty"`
	CreateTime  int64         `json:"create_time,omitempty"`
	PublishTime string        `json:"publish_time,omitempty"`
	IPLocation  string        `json:"ip_location,omitempty"`
	ReplyToID   string        `json:"reply_to_id,omitempty"`
	MediaIDs    []string      `json:"media_ids,omitempty"`
	SubComments []CommentItem `json:"sub_comments,omitempty"`
}

// CommentStatus reports comment & comment-media extraction availability under `data.extra.comment_status`.
type CommentStatus struct {
	Requested      bool   `json:"requested"`
	Loaded         bool   `json:"loaded"`
	HasMore        bool   `json:"has_more"`
	PictureCount   int    `json:"picture_count"`
	LivePhotoCount int    `json:"live_photo_count"`
	VideoCount     int    `json:"video_count,omitempty"`
	CommentCount   int    `json:"comment_count,omitempty"`
	Source         string `json:"source"`
	ErrorReason    string `json:"error_reason,omitempty"`
}

// UnifiedMediaItem is the single ordered polymorphic media descriptor under `data.extra.media_items`.
type UnifiedMediaItem struct {
	ID              string            `json:"id"`
	Index           int               `json:"index"`
	Kind            string            `json:"kind"` // "image" | "live_photo" | "video" | "cover" | "comment_image" | "comment_live_photo" | "comment_video"
	FileID          string            `json:"file_id,omitempty"`
	Width           int               `json:"width"`
	Height          int               `json:"height"`
	PreviewURL      string            `json:"preview_url"`
	OriginalURL     string            `json:"original_url,omitempty"`
	ImageCandidates []ImageCandidate  `json:"image_candidates,omitempty"`
	VideoCandidates []StreamCandidate `json:"video_candidates,omitempty"`
	CommentMeta     *CommentMediaMeta `json:"comment_meta,omitempty"`
}

// --- Flexible JSON Scalar Decoders for Heterogeneous Douyin Comment Payloads ---

type cmtFlexBool bool

func (b *cmtFlexBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*b = false
		return nil
	}
	switch trimmed[0] {
	case 't', 'T':
		*b = true
		return nil
	case 'f', 'F':
		*b = false
		return nil
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			lower := strings.ToLower(strings.TrimSpace(s))
			*b = lower == "true" || lower == "1" || lower == "yes"
		}
		return nil
	case '{', '[':
		*b = false
		return nil
	default:
		if f, err := strconv.ParseFloat(string(trimmed), 64); err == nil {
			*b = f != 0
		}
		return nil
	}
}

type cmtFlexInt64 int64

func (n *cmtFlexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*n = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			*n = 0
			return nil
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*n = 0
			return nil
		}
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			*n = cmtFlexInt64(i)
			return nil
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			*n = cmtFlexInt64(int64(f))
		}
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		*n = 0
		return nil
	}
	raw := string(trimmed)
	if i, err := strconv.ParseInt(raw, 10, 64); err == nil {
		*n = cmtFlexInt64(i)
		return nil
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		*n = cmtFlexInt64(int64(f))
	}
	return nil
}

type cmtFlexFloat64 float64

func (f *cmtFlexFloat64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			if val, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				*f = cmtFlexFloat64(val)
			}
		}
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		*f = 0
		return nil
	}
	if val, err := strconv.ParseFloat(string(trimmed), 64); err == nil {
		*f = cmtFlexFloat64(val)
	}
	return nil
}

type cmtFlexString string

func (s *cmtFlexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	switch trimmed[0] {
	case '"':
		var str string
		if err := json.Unmarshal(trimmed, &str); err == nil {
			*s = cmtFlexString(str)
		}
		return nil
	case '{', '[':
		*s = ""
		return nil
	default:
		*s = cmtFlexString(string(trimmed))
		return nil
	}
}

func (s cmtFlexString) trim() string {
	return strings.TrimSpace(string(s))
}

// --- Upstream Douyin Web / Android-AID Comment & Live Photo JSON Models ---

type dyCommentBatchEnvelope struct {
	Loaded            *cmtFlexBool               `json:"loaded"`
	HasMore           *cmtFlexBool               `json:"has_more"`
	HasMore2          *cmtFlexBool               `json:"hasMore"`
	RiskBlocked       cmtFlexBool                `json:"risk_blocked"`
	TruncatedByBudget cmtFlexBool                `json:"truncated_by_budget"`
	StatusCode        *cmtFlexInt64              `json:"status_code"`
	ErrorReason       cmtFlexString              `json:"error_reason"`
	Pages             []json.RawMessage          `json:"pages"`
	Replies          map[string]json.RawMessage `json:"replies"`
	ExhaustedReplies map[string]bool            `json:"exhausted_replies"`
	Comments         []dyCommentNode            `json:"comments"`
	List             []dyCommentNode            `json:"list"`
	Total            cmtFlexInt64               `json:"total"`
	Cursor           cmtFlexInt64               `json:"cursor"`
	ReplyID          cmtFlexString              `json:"reply_id"`
	CommentID        cmtFlexString              `json:"comment_id"`
	RootCommentID    cmtFlexString              `json:"root_comment_id"`
	Data             *dyCommentBatchEnvelope    `json:"data"`
}

type dyCommentNode struct {
	CID               cmtFlexString        `json:"cid"`
	CommentID         cmtFlexString        `json:"comment_id"`
	CommentID2        cmtFlexString        `json:"commentId"`
	ID                cmtFlexString        `json:"id"`
	AwemeID           cmtFlexString        `json:"aweme_id"`
	AwemeID2          cmtFlexString        `json:"awemeId"`
	Text              cmtFlexString        `json:"text"`
	Content           cmtFlexString        `json:"content"`
	ContentType       cmtFlexInt64         `json:"content_type"`
	CreateTime        cmtFlexInt64         `json:"create_time"`
	CreateTime2       cmtFlexInt64         `json:"createTime"`
	DiggCount         cmtFlexInt64         `json:"digg_count"`
	DiggCount2        cmtFlexInt64         `json:"diggCount"`
	LikeCount         cmtFlexInt64         `json:"like_count"`
	LikeCount2        cmtFlexInt64         `json:"likeCount"`
	IPLabel           cmtFlexString        `json:"ip_label"`
	IPLabel2          cmtFlexString        `json:"ipLabel"`
	IPLocation        cmtFlexString        `json:"ip_location"`
	IPLocation2       cmtFlexString        `json:"ipLocation"`
	Level             cmtFlexInt64         `json:"level"`
	ReplyID           cmtFlexString        `json:"reply_id"`
	ReplyToReplyID    cmtFlexString        `json:"reply_to_reply_id"`
	ReplyToID         cmtFlexString        `json:"reply_to_id"`
	ReplyCommentTotal cmtFlexInt64         `json:"reply_comment_total"`
	SubCommentCount   cmtFlexInt64         `json:"sub_comment_count"`
	User              dyCommentUser        `json:"user"`
	UserInfo          dyCommentUser        `json:"user_info"`
	UserInfo2         dyCommentUser        `json:"userInfo"`
	ImageList         []dyCommentImageItem `json:"image_list"`
	ImageList2        []dyCommentImageItem `json:"imageList"`
	Images            []dyCommentImageItem `json:"images"`
	Pictures          []dyCommentImageItem `json:"pictures"`
	Sticker           json.RawMessage      `json:"sticker"`
	ReplyComment      []dyCommentNode      `json:"reply_comment"`
	ReplyComments     []dyCommentNode      `json:"reply_comments"`
	SubComments       []dyCommentNode      `json:"sub_comments"`
	SubComments2      []dyCommentNode      `json:"subComments"`
}

func (c dyCommentNode) resolvedID() string {
	return firstNonEmpty(c.CID.trim(), c.CommentID.trim(), c.CommentID2.trim(), c.ID.trim())
}

func (c dyCommentNode) resolvedAwemeID() string {
	id := firstNonEmpty(c.AwemeID.trim(), c.AwemeID2.trim())
	if id == "0" {
		return ""
	}
	return id
}

func (c dyCommentNode) resolvedUser() dyCommentUser {
	for _, u := range []dyCommentUser{c.User, c.UserInfo, c.UserInfo2} {
		if u.resolvedID() != "" || u.resolvedName() != "" {
			return u
		}
	}
	return c.User
}

func (c dyCommentNode) resolvedImages() []dyCommentImageItem {
	switch {
	case len(c.ImageList) > 0:
		return c.ImageList
	case len(c.ImageList2) > 0:
		return c.ImageList2
	case len(c.Images) > 0:
		return c.Images
	default:
		return c.Pictures
	}
}

func (c dyCommentNode) resolvedInlineReplies() []dyCommentNode {
	var out []dyCommentNode
	for _, list := range [][]dyCommentNode{c.ReplyComment, c.ReplyComments, c.SubComments, c.SubComments2} {
		if len(list) > 0 {
			out = append(out, list...)
		}
	}
	return out
}

func (c dyCommentNode) resolvedReplyToID() string {
	for _, raw := range []string{c.ReplyToReplyID.trim(), c.ReplyToID.trim(), c.ReplyID.trim()} {
		if raw != "" && raw != "0" {
			return raw
		}
	}
	return ""
}

type dyCommentUser struct {
	UID          cmtFlexString   `json:"uid"`
	UserID       cmtFlexString   `json:"user_id"`
	UserID2      cmtFlexString   `json:"userId"`
	SecUID       cmtFlexString   `json:"sec_uid"`
	SecUID2      cmtFlexString   `json:"secUid"`
	UniqueID     cmtFlexString   `json:"unique_id"`
	UniqueID2    cmtFlexString   `json:"uniqueId"`
	ShortID      cmtFlexString   `json:"short_id"`
	ShortID2     cmtFlexString   `json:"shortId"`
	Nickname     cmtFlexString   `json:"nickname"`
	NickName     cmtFlexString   `json:"nickName"`
	UserName     cmtFlexString   `json:"user_name"`
	Avatar       cmtFlexString   `json:"avatar"`
	AvatarThumb  dyCommentURLBox `json:"avatar_thumb"`
	AvatarThumb2 dyCommentURLBox `json:"avatarThumb"`
	AvatarMedium dyCommentURLBox `json:"avatar_medium"`
	AvatarLarger dyCommentURLBox `json:"avatar_larger"`
}

func (u dyCommentUser) resolvedID() string {
	for _, candidate := range []string{
		u.UID.trim(),
		u.UserID.trim(),
		u.UserID2.trim(),
		u.UniqueID.trim(),
		u.UniqueID2.trim(),
		u.ShortID.trim(),
		u.ShortID2.trim(),
		u.SecUID.trim(),
		u.SecUID2.trim(),
	} {
		if candidate != "" && candidate != "0" {
			return candidate
		}
	}
	return ""
}

func (u dyCommentUser) resolvedName() string {
	return firstNonEmpty(u.Nickname.trim(), u.NickName.trim(), u.UserName.trim(), u.UniqueID.trim(), u.UniqueID2.trim())
}

func (u dyCommentUser) resolvedAvatar() string {
	for _, box := range []dyCommentURLBox{u.AvatarThumb, u.AvatarThumb2, u.AvatarMedium, u.AvatarLarger} {
		if first := box.firstURL(); first != "" {
			return cmtSanitizeAvatarURL(first)
		}
	}
	if s := u.Avatar.trim(); s != "" {
		return cmtSanitizeAvatarURL(s)
	}
	return ""
}

type dyCommentURLBox struct {
	URI      cmtFlexString   `json:"uri"`
	Width    cmtFlexInt64    `json:"width"`
	Height   cmtFlexInt64    `json:"height"`
	URL      cmtFlexString   `json:"url"`
	URLList  []cmtFlexString `json:"url_list"`
	URLList2 []cmtFlexString `json:"urlList"`
}

func (b dyCommentURLBox) urls() []string {
	var out []string
	for _, item := range b.URLList {
		if s := item.trim(); s != "" {
			out = append(out, s)
		}
	}
	for _, item := range b.URLList2 {
		if s := item.trim(); s != "" {
			out = append(out, s)
		}
	}
	if s := b.URL.trim(); s != "" {
		out = append(out, s)
	}
	return out
}

func (b dyCommentURLBox) firstURL() string {
	list := b.urls()
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

type dyCommentLiveVideo struct {
	URI        cmtFlexString   `json:"uri"`
	URL        cmtFlexString   `json:"url"`
	URLList    []cmtFlexString `json:"url_list"`
	URLList2   []cmtFlexString `json:"urlList"`
	Duration   cmtFlexFloat64  `json:"duration"`
	Definition cmtFlexString   `json:"definition"`
	Quality    cmtFlexString   `json:"quality"`
	Format     cmtFlexString   `json:"format"`
	CodecType  cmtFlexString   `json:"codec_type"`
	Size       cmtFlexInt64    `json:"size"`
	DataSize   cmtFlexInt64    `json:"data_size"`
	BitRate    cmtFlexInt64    `json:"bit_rate"`
	BitRate2   cmtFlexInt64    `json:"bitrate"`
	Width      cmtFlexInt64    `json:"width"`
	Height     cmtFlexInt64    `json:"height"`
	PlayAddr   dyCommentURLBox `json:"play_addr"`
}

func (lv *dyCommentLiveVideo) rawURLs() []string {
	if lv == nil {
		return nil
	}
	var out []string
	for _, item := range lv.URLList {
		if s := item.trim(); s != "" {
			out = append(out, s)
		}
	}
	for _, item := range lv.URLList2 {
		if s := item.trim(); s != "" {
			out = append(out, s)
		}
	}
	if s := lv.URL.trim(); s != "" {
		out = append(out, s)
	}
	out = append(out, lv.PlayAddr.urls()...)
	return out
}

type dyCommentImageItem struct {
	URI         cmtFlexString       `json:"uri"`
	Width       cmtFlexInt64        `json:"width"`
	Height      cmtFlexInt64        `json:"height"`
	URL         cmtFlexString       `json:"url"`
	URLList     []cmtFlexString     `json:"url_list"`
	URLList2    []cmtFlexString     `json:"urlList"`
	OriginURL   dyCommentURLBox     `json:"origin_url"`
	OriginURL2  dyCommentURLBox     `json:"originUrl"`
	MediumURL   dyCommentURLBox     `json:"medium_url"`
	MediumURL2  dyCommentURLBox     `json:"mediumUrl"`
	CropURL     dyCommentURLBox     `json:"crop_url"`
	CropURL2    dyCommentURLBox     `json:"cropUrl"`
	ThumbURL    dyCommentURLBox     `json:"thumb_url"`
	ThumbURL2   dyCommentURLBox     `json:"thumbUrl"`
	DownloadURL dyCommentURLBox     `json:"download_url"`
	LiveVideo   *dyCommentLiveVideo `json:"live_video"`
	LiveVideo2  *dyCommentLiveVideo `json:"liveVideo"`
	Video       json.RawMessage     `json:"video"`
}

func (img dyCommentImageItem) resolvedLiveVideo() *dyCommentLiveVideo {
	if img.LiveVideo != nil && len(img.LiveVideo.rawURLs()) > 0 {
		return img.LiveVideo
	}
	if img.LiveVideo2 != nil && len(img.LiveVideo2.rawURLs()) > 0 {
		return img.LiveVideo2
	}
	return nil
}
