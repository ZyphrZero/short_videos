// Package contract implements the Unified Video Parsing JSON Format 3.0 data contract.
package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Standard business status codes defined in Unified Video Parsing JSON Format 3.0.
const (
	CodeOK              = 200
	CodeBadRequest      = 400
	CodeUnauthorized    = 401
	CodeNotFound        = 404
	CodeTooManyRequests = 429
	CodeInternalError   = 500
	CodeGatewayTimeout  = 504
)

// Standard media types defined in Unified Video Parsing JSON Format 3.0.
const (
	MediaTypeVideo = "video"
	MediaTypeImage = "image"
	MediaTypeLive  = "live"
)

// Standard video quality_type enum values defined in section 1 of the 3.0 spec.
const (
	QualityType360P     = 1
	QualityType480P     = 2
	QualityType720P     = 4
	QualityType1080P    = 8
	QualityType2K       = 16
	QualityType4K       = 32
	QualityTypeOriginal = 64
	QualityType4KPlus   = 72
)

// ShanghaiZone represents Asia/Shanghai (UTC+8) without relying on OS tzdata files.
var ShanghaiZone = time.FixedZone("Asia/Shanghai", 8*3600)

// PublishTimeLayout is the standard publish_time format in Asia/Shanghai.
const PublishTimeLayout = "2006-01-02 15:04:05"

// AppError represents a structured business error carrying a 3.0 status code.
type AppError struct {
	Code int
	Msg  string
	Err  error
}

func (e *AppError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("[%d] %s: %v", e.Code, e.Msg, e.Err)
	}
	return fmt.Sprintf("[%d] %s", e.Code, e.Msg)
}

func (e *AppError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewError constructs an AppError with a business status code and display message.
func NewError(code int, msg string) *AppError {
	return &AppError{Code: NormalizeCode(code), Msg: msg}
}

// WrapError wraps an underlying error into an AppError with a business status code.
func WrapError(code int, msg string, err error) *AppError {
	return &AppError{Code: NormalizeCode(code), Msg: msg, Err: err}
}

// Convenience constructors for standard 3.0 business errors.
func ErrBadRequest(msg string) *AppError      { return NewError(CodeBadRequest, msg) }
func ErrUnauthorized(msg string) *AppError    { return NewError(CodeUnauthorized, msg) }
func ErrNotFound(msg string) *AppError        { return NewError(CodeNotFound, msg) }
func ErrTooManyRequests(msg string) *AppError { return NewError(CodeTooManyRequests, msg) }
func ErrInternal(msg string) *AppError        { return NewError(CodeInternalError, msg) }
func ErrTimeout(msg string) *AppError         { return NewError(CodeGatewayTimeout, msg) }

// NormalizeCode coerces any non-standard error code to one of the 3.0 standard codes.
func NormalizeCode(code int) int {
	switch code {
	case CodeOK, CodeBadRequest, CodeUnauthorized, CodeNotFound, CodeTooManyRequests, CodeInternalError, CodeGatewayTimeout:
		return code
	default:
		if code >= 400 && code < 500 {
			return CodeBadRequest
		}
		return CodeInternalError
	}
}

// FromError converts any error into a normalized 3.0 failure Response.
func FromError(err error) Response {
	if err == nil {
		return OK(map[string]any{}, "解析成功")
	}
	var appErr *AppError
	if errors.As(err, &appErr) && appErr != nil {
		msg := strings.TrimSpace(appErr.Msg)
		if msg == "" {
			msg = DefaultMessage(appErr.Code)
		}
		return Fail(NormalizeCode(appErr.Code), msg)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Fail(CodeGatewayTimeout, "请求处理超时，请稍后重试")
	}
	return Fail(CodeInternalError, "服务暂不可用，请稍后重试")
}

// DefaultMessage returns a human-readable Chinese message for a standard status code.
func DefaultMessage(code int) string {
	switch code {
	case CodeOK:
		return "解析成功"
	case CodeBadRequest:
		return "请求参数不正确"
	case CodeUnauthorized:
		return "访问密钥缺失或无效"
	case CodeNotFound:
		return "未找到有效内容"
	case CodeTooManyRequests:
		return "请求受限，请稍后重试"
	case CodeGatewayTimeout:
		return "请求处理超时，请稍后重试"
	default:
		return "服务暂不可用，请稍后重试"
	}
}

// Response is the outer envelope `{code, msg, data}` shared by all 3.0 endpoints.
// On failure (Code != 200), Data always marshals as an empty JSON array `[]`.
type Response struct {
	Code  int            `json:"code"`
	Msg   string         `json:"msg"`
	Data  any            `json:"data"`
	Extra map[string]any `json:"-"`
}

// OK builds a successful Response (`code: 200`).
func OK(data any, msg string) Response {
	if strings.TrimSpace(msg) == "" {
		msg = "解析成功"
	}
	if m, ok := data.(*MediaData); ok && m != nil {
		cp := *m
		cp.Normalize()
		data = &cp
	} else if m, ok := data.(MediaData); ok {
		m.Normalize()
		data = m
	}
	if data == nil {
		data = map[string]any{}
	}
	return Response{
		Code: CodeOK,
		Msg:  msg,
		Data: data,
	}
}

// OKWithExtra builds a successful Response with optional legacy top-level fields.
func OKWithExtra(data any, msg string, extra map[string]any) Response {
	resp := OK(data, msg)
	if len(extra) > 0 {
		resp.Extra = extra
	}
	return resp
}

// Fail builds a failed Response where Data is strictly serialized as `[]`.
func Fail(code int, msg string) Response {
	norm := NormalizeCode(code)
	if norm == CodeOK {
		norm = CodeInternalError
	}
	if strings.TrimSpace(msg) == "" {
		msg = DefaultMessage(norm)
	}
	return Response{
		Code: norm,
		Msg:  msg,
		Data: []any{},
	}
}

// MarshalJSON guarantees `data` is `[]` on any non-200 response and never HTML-escapes `&` in URLs.
func (r Response) MarshalJSON() ([]byte, error) {
	data := r.Data
	if r.Code != CodeOK {
		data = []any{}
	} else if data == nil {
		data = map[string]any{}
	} else if m, ok := data.(*MediaData); ok && m != nil {
		cp := *m
		cp.Normalize()
		data = &cp
	} else if m, ok := data.(MediaData); ok {
		m.Normalize()
		data = m
	}

	if len(r.Extra) == 0 {
		type plainResponse struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data any    `json:"data"`
		}
		return marshalNoEscapeHTML(plainResponse{
			Code: r.Code,
			Msg:  r.Msg,
			Data: data,
		})
	}

	merged := make(map[string]any, len(r.Extra)+3)
	for k, v := range r.Extra {
		if k == "code" || k == "msg" || k == "data" {
			continue
		}
		merged[k] = v
	}
	merged["code"] = r.Code
	merged["msg"] = r.Msg
	merged["data"] = data
	return marshalNoEscapeHTML(merged)
}

// Author holds the 3 fixed author string fields required by 3.0.
type Author struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Avatar string `json:"avatar"`
}

// LivePhotoItem represents a paired image + video item in live_photo.
type LivePhotoItem struct {
	Image string `json:"image"`
	Video string `json:"video"`
}

// VideoBackupItem represents an alternate video stream in video_backup.
type VideoBackupItem struct {
	Label       string `json:"label"`
	Quality     string `json:"quality"`
	URL         string `json:"url"`
	BitRate     int64  `json:"bit_rate"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	Format      string `json:"format"`
	Codec       string `json:"codec"`
	QualityType int    `json:"quality_type"`
	GearName    string `json:"gear_name"`
	Size        int64  `json:"size"`
	SizeLabel   string `json:"size_label"`
}

// Normalize ensures VideoBackupItem adheres to size / size_label and quality_type defaults.
func (v *VideoBackupItem) Normalize() {
	if v == nil {
		return
	}
	if v.Size <= 0 {
		v.Size = 0
		v.SizeLabel = ""
	} else if v.SizeLabel == "" {
		v.SizeLabel = FormatSize(v.Size)
	}
	if v.Label == "" && v.Quality != "" {
		v.Label = v.Quality
	}
	if v.Quality == "" && v.Label != "" {
		v.Quality = v.Label
	}
	if v.QualityType == 0 {
		v.QualityType = InferQualityType(v.Quality, v.Width, v.Height)
	}
}

// Music represents background/track metadata. When all fields are empty, it marshals as `{}`.
type Music struct {
	Title  string `json:"title"`
	Author string `json:"author"`
	URL    string `json:"url"`
	Cover  string `json:"cover"`
}

// IsEmpty reports whether no music information is available.
func (m Music) IsEmpty() bool {
	return m.Title == "" && m.Author == "" && m.URL == "" && m.Cover == ""
}

// MarshalJSON marshals an empty Music struct as `{}` per section 4 of the 3.0 spec.
func (m Music) MarshalJSON() ([]byte, error) {
	if m.IsEmpty() {
		return []byte("{}"), nil
	}
	type plainMusic Music
	return marshalNoEscapeHTML(plainMusic(m))
}

// Statistics holds optional work engagement metrics under extra.statistics (section 5).
// Pointer fields allow distinguishing an explicit 0 from an unavailable/omitted metric.
type Statistics struct {
	PlayCount     *int64   `json:"play_count,omitempty"`
	DiggCount     *int64   `json:"digg_count,omitempty"`
	CommentCount  *int64   `json:"comment_count,omitempty"`
	CollectCount  *int64   `json:"collect_count,omitempty"`
	ShareCount    *int64   `json:"share_count,omitempty"`
	InteractCount *int64   `json:"interact_count,omitempty"`
	InteractRate  *float64 `json:"interact_rate,omitempty"`
	FinishRate    *float64 `json:"finish_rate,omitempty"`
}

// MediaData implements the 16 fixed base fields + optional video_backup of the 3.0 media contract.
type MediaData struct {
	Type        string            `json:"type"`
	Title       string            `json:"title"`
	Desc        string            `json:"desc"`
	Author      Author            `json:"author"`
	Cover       string            `json:"cover"`
	URL         string            `json:"url"`
	Quality     string            `json:"quality"`
	Duration    *float64          `json:"duration"`
	Size        int64             `json:"size"`
	SizeLabel   string            `json:"size_label"`
	CreateTime  int64             `json:"create_time"`
	PublishTime string            `json:"publish_time"`
	Images      []string          `json:"images"`
	LivePhoto   []LivePhotoItem   `json:"live_photo"`
	VideoBackup []VideoBackupItem `json:"video_backup,omitempty"`
	Music       Music             `json:"music"`
	Extra       map[string]any    `json:"extra"`
}

// NewMediaData constructs a MediaData pre-initialized with non-nil slices and maps.
func NewMediaData() *MediaData {
	return &MediaData{
		Type:      MediaTypeVideo,
		Images:    []string{},
		LivePhoto: []LivePhotoItem{},
		Extra:     map[string]any{},
	}
}

// Normalize enforces all 16 base-field invariants required by Unified Video Parsing JSON Format 3.0.
func (m *MediaData) Normalize() {
	if m == nil {
		return
	}

	switch m.Type {
	case MediaTypeVideo, MediaTypeImage, MediaTypeLive:
	default:
		if len(m.LivePhoto) > 0 {
			m.Type = MediaTypeLive
		} else if m.URL == "" && len(m.Images) > 0 {
			m.Type = MediaTypeImage
		} else {
			m.Type = MediaTypeVideo
		}
	}

	// Per section 2 & 3: image and live types must have url=null, quality="", duration=null, size=0, size_label="".
	if m.Type == MediaTypeImage || m.Type == MediaTypeLive {
		m.URL = ""
		m.Quality = ""
		m.Duration = nil
		m.Size = 0
		m.SizeLabel = ""
	}

	if m.Duration != nil {
		d := *m.Duration
		if math.IsNaN(d) || math.IsInf(d, 0) || d < 0 {
			m.Duration = nil
		}
	}

	if m.Size <= 0 {
		m.Size = 0
		m.SizeLabel = ""
	} else if m.SizeLabel == "" {
		m.SizeLabel = FormatSize(m.Size)
	}

	m.CreateTime = NormalizeUnixSeconds(m.CreateTime)
	if m.CreateTime > 0 && m.PublishTime == "" {
		m.PublishTime = FormatPublishTime(m.CreateTime)
	} else if m.CreateTime == 0 && m.PublishTime != "" {
		if ts := ParsePublishTime(m.PublishTime); ts > 0 {
			m.CreateTime = ts
			m.PublishTime = FormatPublishTime(ts)
		}
	}

	if m.Images == nil {
		m.Images = []string{}
	}
	if m.LivePhoto == nil {
		m.LivePhoto = []LivePhotoItem{}
	}
	for i := range m.VideoBackup {
		m.VideoBackup[i].Normalize()
	}
	if m.Extra == nil {
		m.Extra = map[string]any{}
	}
}

// MarshalJSON guarantees all 16 fixed fields serialize with exact 3.0 types (`url: null` when empty/image/live,
// `images: []`, `live_photo: []`, `extra: {}`, and unescaped `&` in URLs).
func (m MediaData) MarshalJSON() ([]byte, error) {
	cp := m
	cp.Normalize()

	var urlPtr *string
	if cp.URL != "" && cp.Type == MediaTypeVideo {
		u := cp.URL
		urlPtr = &u
	}

	type wireMedia struct {
		Type        string            `json:"type"`
		Title       string            `json:"title"`
		Desc        string            `json:"desc"`
		Author      Author            `json:"author"`
		Cover       string            `json:"cover"`
		URL         *string           `json:"url"`
		Quality     string            `json:"quality"`
		Duration    *float64          `json:"duration"`
		Size        int64             `json:"size"`
		SizeLabel   string            `json:"size_label"`
		CreateTime  int64             `json:"create_time"`
		PublishTime string            `json:"publish_time"`
		Images      []string          `json:"images"`
		LivePhoto   []LivePhotoItem   `json:"live_photo"`
		VideoBackup []VideoBackupItem `json:"video_backup,omitempty"`
		Music       Music             `json:"music"`
		Extra       map[string]any    `json:"extra"`
	}

	return marshalNoEscapeHTML(wireMedia{
		Type:        cp.Type,
		Title:       cp.Title,
		Desc:        cp.Desc,
		Author:      cp.Author,
		Cover:       cp.Cover,
		URL:         urlPtr,
		Quality:     cp.Quality,
		Duration:    cp.Duration,
		Size:        cp.Size,
		SizeLabel:   cp.SizeLabel,
		CreateTime:  cp.CreateTime,
		PublishTime: cp.PublishTime,
		Images:      cp.Images,
		LivePhoto:   cp.LivePhoto,
		VideoBackup: cp.VideoBackup,
		Music:       cp.Music,
		Extra:       cp.Extra,
	})
}

// FormatSize formats a byte count into a human-readable label (e.g. "10.00MB"); returns "" when size <= 0.
func FormatSize(sizeBytes int64) string {
	if sizeBytes <= 0 {
		return ""
	}
	if sizeBytes < 1024 {
		return fmt.Sprintf("%dB", sizeBytes)
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	val := float64(sizeBytes)
	for i, unit := range units {
		val /= 1024.0
		if val < 1024.0 || i == len(units)-1 {
			return fmt.Sprintf("%.2f%s", val, unit)
		}
	}
	return ""
}

// NormalizeUnixSeconds converts millisecond Unix timestamps (>= 1e12) to seconds and clamps negative values to 0.
func NormalizeUnixSeconds(ts int64) int64 {
	if ts <= 0 {
		return 0
	}
	if ts >= 1_000_000_000_000 {
		ts /= 1000
	}
	return ts
}

// FormatPublishTime formats Unix seconds into `YYYY-MM-DD HH:mm:ss` in Asia/Shanghai (UTC+8).
func FormatPublishTime(unixSeconds int64) string {
	ts := NormalizeUnixSeconds(unixSeconds)
	if ts <= 0 {
		return ""
	}
	return time.Unix(ts, 0).In(ShanghaiZone).Format(PublishTimeLayout)
}

// ParsePublishTime attempts to parse common datetime strings in Asia/Shanghai and returns Unix seconds (0 on failure).
func ParsePublishTime(text string) int64 {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339, text); err == nil && t.Unix() > 0 {
		return t.Unix()
	}
	if t, err := time.Parse("Mon Jan 02 15:04:05 -0700 2006", text); err == nil && t.Unix() > 0 {
		return t.Unix()
	}
	layouts := []string{
		PublishTimeLayout,
		"2006-01-02 15:04",
		"2006-01-02",
		"2006/01/02 15:04:05",
		"2006/01/02 15:04",
		"2006/01/02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, text, ShanghaiZone); err == nil && t.Unix() > 0 {
			return t.Unix()
		}
	}
	return 0
}

// Float64 returns a pointer to v (nil if NaN or Inf).
func Float64(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return &v
}

// DurationSeconds converts a positive duration in seconds (rounding to 2 decimal places) into *float64; returns nil if <= 0.
func DurationSeconds(sec float64) *float64 {
	if math.IsNaN(sec) || math.IsInf(sec, 0) || sec <= 0 {
		return nil
	}
	rounded := math.Round(sec*100) / 100
	return &rounded
}

// DurationMillis converts a positive duration in milliseconds into *float64 seconds; returns nil if <= 0.
func DurationMillis(ms int64) *float64 {
	if ms <= 0 {
		return nil
	}
	return DurationSeconds(float64(ms) / 1000.0)
}

// Int64 returns a pointer to v, useful for optional Statistics fields where 0 is distinct from omitted.
func Int64(v int64) *int64 {
	return &v
}

// InferQualityType maps common quality labels or video dimensions to the 3.0 quality_type enum.
func InferQualityType(quality string, width, height int) int {
	q := strings.ToLower(strings.TrimSpace(quality))
	switch {
	case strings.Contains(q, "original") || strings.Contains(q, "原画") || strings.Contains(q, "源码"):
		return QualityTypeOriginal
	case strings.Contains(q, "4k+") || strings.Contains(q, "8k") || strings.Contains(q, "hdr"):
		return QualityType4KPlus
	case strings.Contains(q, "4k") || strings.Contains(q, "2160"):
		return QualityType4K
	case strings.Contains(q, "2k") || strings.Contains(q, "1440"):
		return QualityType2K
	case strings.Contains(q, "1080"):
		return QualityType1080P
	case strings.Contains(q, "720"):
		return QualityType720P
	case strings.Contains(q, "480") || strings.Contains(q, "540"):
		return QualityType480P
	case strings.Contains(q, "360"):
		return QualityType360P
	}

	shortSide := width
	if height > 0 && (shortSide == 0 || height < shortSide) {
		shortSide = height
	}
	switch {
	case shortSide >= 2160:
		return QualityType4K
	case shortSide >= 1440:
		return QualityType2K
	case shortSide >= 1080:
		return QualityType1080P
	case shortSide >= 720:
		return QualityType720P
	case shortSide >= 480:
		return QualityType480P
	case shortSide > 0:
		return QualityType360P
	default:
		return 0
	}
}

// Marshal encodes v to UTF-8 JSON without HTML-escaping `&`, `<`, or `>` in media URLs.
func Marshal(v any) ([]byte, error) {
	return marshalNoEscapeHTML(v)
}

func marshalNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
