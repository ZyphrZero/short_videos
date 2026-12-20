package xiaohongshu

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// flexBool unmarshals heterogeneous JSON booleans (true/false, 1/0, "true"/"1", or a non-empty nested object/array)
// without aborting json.Unmarshal with an UnmarshalTypeError.
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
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
	case '{':
		var m map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &m); err == nil {
			*b = len(m) > 0
		}
		return nil
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(trimmed, &arr); err == nil {
			*b = len(arr) > 0
		}
		return nil
	default:
		if f, err := strconv.ParseFloat(string(trimmed), 64); err == nil {
			*b = f != 0
		}
		return nil
	}
}

// flexInt64 unmarshals JSON integers, floating-point numbers (truncating towards zero), scientific notation,
// and numeric strings without failing on fractional values like 25500.0.
type flexInt64 int64

func (n *flexInt64) UnmarshalJSON(data []byte) error {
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
			*n = flexInt64(i)
			return nil
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			*n = flexInt64(int64(f))
		}
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		*n = 0
		return nil
	}
	raw := string(trimmed)
	if i, err := strconv.ParseInt(raw, 10, 64); err == nil {
		*n = flexInt64(i)
		return nil
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		*n = flexInt64(int64(f))
	}
	return nil
}

// flexFloat64 unmarshals JSON numbers and numeric strings safely.
type flexFloat64 float64

func (f *flexFloat64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			if val, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				*f = flexFloat64(val)
			}
		}
		return nil
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		*f = 0
		return nil
	}
	if val, err := strconv.ParseFloat(string(trimmed), 64); err == nil {
		*f = flexFloat64(val)
	}
	return nil
}

// flexString unmarshals JSON strings, numbers, and booleans into a Go string while safely ignoring objects/arrays.
type flexString string

func (s *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = ""
		return nil
	}
	switch trimmed[0] {
	case '"':
		var str string
		if err := json.Unmarshal(trimmed, &str); err == nil {
			*s = flexString(str)
		}
		return nil
	case '{', '[':
		*s = ""
		return nil
	default:
		*s = flexString(string(trimmed))
		return nil
	}
}

func (s flexString) String() string {
	return string(s)
}

func (s flexString) trim() string {
	return strings.TrimSpace(string(s))
}

// xhsLivePhotoField handles `livePhoto` / `live_photo` regardless of whether upstream encodes it as
// a boolean, integer (0/1), stream map (`{h264:[...], EF4:[...]}`), or nested `{image, video, stream}` object.
type xhsLivePhotoField struct {
	Active   bool
	Image    *xhsImageItem
	Stream   *xhsStreamMap
	VideoURL string
}

func (lp *xhsLivePhotoField) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*lp = xhsLivePhotoField{}
		return nil
	}
	if trimmed[0] == '{' {
		var nested struct {
			Image  *xhsImageItem `json:"image"`
			Stream *xhsStreamMap `json:"stream"`
			Media  *struct {
				Stream *xhsStreamMap `json:"stream"`
			} `json:"media"`
			Video *struct {
				URL        flexString    `json:"url"`
				MasterURL  flexString    `json:"masterUrl"`
				MasterURL2 flexString    `json:"master_url"`
				VideoURL   flexString    `json:"videoUrl"`
				VideoURL2  flexString    `json:"video_url"`
				Stream     *xhsStreamMap `json:"stream"`
				Media      *struct {
					Stream *xhsStreamMap `json:"stream"`
				} `json:"media"`
			} `json:"video"`
			URL        flexString `json:"url"`
			MasterURL  flexString `json:"masterUrl"`
			MasterURL2 flexString `json:"master_url"`
			VideoURL   flexString `json:"videoUrl"`
			VideoURL2  flexString `json:"video_url"`
		}
		if err := json.Unmarshal(trimmed, &nested); err == nil {
			st := nested.Stream
			if st == nil && nested.Media != nil {
				st = nested.Media.Stream
			}
			if st == nil && nested.Video != nil {
				if nested.Video.Stream != nil {
					st = nested.Video.Stream
				} else if nested.Video.Media != nil {
					st = nested.Video.Media.Stream
				}
			}
			if st == nil {
				var directMap xhsStreamMap
				if json.Unmarshal(trimmed, &directMap) == nil && directMap.hasAny() {
					st = &directMap
				}
			}
			var vidURL string
			if nested.Video != nil {
				vidURL = firstNonEmpty(
					nested.Video.MasterURL.trim(),
					nested.Video.MasterURL2.trim(),
					nested.Video.VideoURL.trim(),
					nested.Video.VideoURL2.trim(),
					nested.Video.URL.trim(),
				)
			}
			u := firstNonEmpty(
				nested.MasterURL.trim(),
				nested.MasterURL2.trim(),
				nested.VideoURL.trim(),
				nested.VideoURL2.trim(),
				nested.URL.trim(),
				vidURL,
			)
			var rawMap map[string]json.RawMessage
			_ = json.Unmarshal(trimmed, &rawMap)
			lp.Active = len(rawMap) > 0
			lp.Image = nested.Image
			lp.Stream = st
			lp.VideoURL = u
			return nil
		}
	}
	var b flexBool
	if err := json.Unmarshal(trimmed, &b); err == nil {
		lp.Active = bool(b)
	}
	return nil
}

// --- Upstream SSR & WebView Extractor JSON Models ---

type xhsInitialState struct {
	Note *struct {
		FirstNoteID   flexString                   `json:"firstNoteId"`
		CurrentNoteID flexString                   `json:"currentNoteId"`
		NoteDetailMap map[string]xhsNoteDetailItem `json:"noteDetailMap"`
		Note          *xhsNote                     `json:"note"`
	} `json:"note"`
	NoteData *struct {
		Data *struct {
			NoteData    *xhsNote        `json:"noteData"`
			CommentData json.RawMessage `json:"commentData"`
		} `json:"data"`
	} `json:"noteData"`
}

type xhsNoteDetailItem struct {
	Note     *xhsNote        `json:"note"`
	Comments json.RawMessage `json:"comments"`
}

// xhsExtractorPayload matches the `{note, comments, url}` structure emitted by client WebView JS extractors.
type xhsExtractorPayload struct {
	Note     *xhsNote        `json:"note"`
	Comments json.RawMessage `json:"comments"`
	URL      flexString      `json:"url"`
}

type xhsNote struct {
	NoteID         flexString       `json:"noteId"`
	NoteID2        flexString       `json:"note_id"`
	ID             flexString       `json:"id"`
	Type           flexString       `json:"type"`
	Title          flexString       `json:"title"`
	Desc           flexString       `json:"desc"`
	Time           flexInt64        `json:"time"`
	LastUpdateTime flexInt64        `json:"lastUpdateTime"`
	IPLocation     flexString       `json:"ipLocation"`
	XsecToken      flexString       `json:"xsecToken"`
	XsecSource     flexString       `json:"xsecSource"`
	User           xhsUser          `json:"user"`
	InteractInfo   *xhsInteractInfo `json:"interactInfo"`
	TagList        []xhsTag         `json:"tagList"`
	Cover          *xhsCover        `json:"cover"`
	ImageList      []xhsImageItem   `json:"imageList"`
	ImagesList     []xhsImageItem   `json:"imagesList"`
	Video          *xhsVideo        `json:"video"`
	Music          *xhsMusic        `json:"music"`
	SoundTrack     *xhsMusic        `json:"soundTrack"`
}

func (n *xhsNote) resolvedID() string {
	if n == nil {
		return ""
	}
	return firstNonEmpty(n.NoteID.trim(), n.NoteID2.trim(), n.ID.trim())
}

func (n *xhsNote) resolvedImages() []xhsImageItem {
	if n == nil {
		return nil
	}
	if len(n.ImageList) > 0 {
		return n.ImageList
	}
	return n.ImagesList
}

type xhsTag struct {
	ID   flexString `json:"id"`
	Name flexString `json:"name"`
	Type flexString `json:"type"`
}

type xhsUser struct {
	UserID     flexString `json:"userId"`
	UserID2    flexString `json:"user_id"`
	Nickname   flexString `json:"nickname"`
	NickName   flexString `json:"nickName"`
	Avatar     flexString `json:"avatar"`
	Image      flexString `json:"image"`
	Images     flexString `json:"images"`
	ImageB     flexString `json:"imageb"`
	RedID      flexString `json:"redId"`
	RedID2     flexString `json:"red_id"`
	XsecToken  flexString `json:"xsecToken"`
	XsecToken2 flexString `json:"xsec_token"`
}

type xhsInteractInfo struct {
	LikedCount     any `json:"likedCount"`
	CollectedCount any `json:"collectedCount"`
	CommentCount   any `json:"commentCount"`
	ShareCount     any `json:"shareCount"`
}

type xhsCover struct {
	URL        flexString `json:"url"`
	URLDefault flexString `json:"urlDefault"`
	URLPre     flexString `json:"urlPre"`
	FileID     flexString `json:"fileId"`
	TraceID    flexString `json:"traceId"`
	Width      flexInt64  `json:"width"`
	Height     flexInt64  `json:"height"`
}

type xhsImageItem struct {
	URL         flexString        `json:"url"`
	OriginURL   flexString        `json:"originUrl"`
	OriginURL2  flexString        `json:"origin_url"`
	URLDefault  flexString        `json:"urlDefault"`
	URLDefault2 flexString        `json:"url_default"`
	URLPre      flexString        `json:"urlPre"`
	URLPre2     flexString        `json:"url_pre"`
	TraceID     flexString        `json:"traceId"`
	TraceID2    flexString        `json:"trace_id"`
	FileID      flexString        `json:"fileId"`
	FileID2     flexString        `json:"file_id"`
	Width       flexInt64         `json:"width"`
	Height      flexInt64         `json:"height"`
	LivePhoto   xhsLivePhotoField `json:"livePhoto"`
	LivePhoto2  xhsLivePhotoField `json:"live_photo"`
	InfoList    []xhsImageInfo    `json:"infoList"`
	InfoList2   []xhsImageInfo    `json:"info_list"`
	Stream      *xhsStreamMap     `json:"stream"`
	VideoInfo   json.RawMessage   `json:"videoInfo"`
	VideoInfo2  json.RawMessage   `json:"video_info"`
}

func (img xhsImageItem) resolvedInfoList() []xhsImageInfo {
	if len(img.InfoList) > 0 {
		return img.InfoList
	}
	return img.InfoList2
}

type xhsImageInfo struct {
	ImageScene  flexString `json:"imageScene"`
	ImageScene2 flexString `json:"image_scene"`
	URL         flexString `json:"url"`
	Width       flexInt64  `json:"width"`
	Height      flexInt64  `json:"height"`
}

type xhsVideo struct {
	OriginVideoKey flexString `json:"originVideoKey"`
	Image          *struct {
		ThumbnailFileID  flexString `json:"thumbnailFileid"`
		ThumbnailFileID2 flexString `json:"thumbnailFileId"`
	} `json:"image"`
	Consumer *struct {
		OriginVideoKey flexString `json:"originVideoKey"`
	} `json:"consumer"`
	Media *struct {
		Video *struct {
			Duration flexFloat64 `json:"duration"`
			Width    flexInt64   `json:"width"`
			Height   flexInt64   `json:"height"`
		} `json:"video"`
		Stream *xhsStreamMap `json:"stream"`
	} `json:"media"`
	Stream *xhsStreamMap `json:"stream"`
	Capa   *struct {
		Duration flexFloat64 `json:"duration"`
	} `json:"capa"`
}

type xhsStreamMap struct {
	H265  []xhsStreamItem `json:"h265"`
	H264  []xhsStreamItem `json:"h264"`
	EF5   []xhsStreamItem `json:"EF5"`
	EF5Lo []xhsStreamItem `json:"ef5"`
	EF4   []xhsStreamItem `json:"EF4"`
	EF4Lo []xhsStreamItem `json:"ef4"`
	AV1   []xhsStreamItem `json:"av1"`
	H266  []xhsStreamItem `json:"h266"`
}

func (sm *xhsStreamMap) hasAny() bool {
	if sm == nil {
		return false
	}
	return len(sm.H265) > 0 || len(sm.H264) > 0 ||
		len(sm.EF5) > 0 || len(sm.EF5Lo) > 0 ||
		len(sm.EF4) > 0 || len(sm.EF4Lo) > 0 ||
		len(sm.AV1) > 0 || len(sm.H266) > 0
}

type xhsStreamItem struct {
	MasterURL      flexString   `json:"masterUrl"`
	MasterURL2     flexString   `json:"master_url"`
	URL            flexString   `json:"url"`
	BackupURLs     []flexString `json:"backupUrls"`
	BackupURLs2    []flexString `json:"backup_urls"`
	QualityType    flexString   `json:"qualityType"`
	QualityType2   flexString   `json:"quality_type"`
	StreamDesc     flexString   `json:"streamDesc"`
	StreamDesc2    flexString   `json:"stream_desc"`
	StreamType     flexInt64    `json:"streamType"`
	StreamType2    flexInt64    `json:"stream_type"`
	AvgBitrate     flexInt64    `json:"avgBitrate"`
	AvgBitrate2    flexInt64    `json:"avg_bitrate"`
	VideoBitrate   flexInt64    `json:"videoBitrate"`
	VideoBitrate2  flexInt64    `json:"video_bitrate"`
	AudioBitrate   flexInt64    `json:"audioBitrate"`
	AudioBitrate2  flexInt64    `json:"audio_bitrate"`
	Size           flexInt64    `json:"size"`
	Duration       flexFloat64  `json:"duration"`
	VideoDuration  flexFloat64  `json:"videoDuration"`
	VideoDuration2 flexFloat64  `json:"video_duration"`
	Width          flexInt64    `json:"width"`
	Height         flexInt64    `json:"height"`
	FPS            flexFloat64  `json:"fps"`
	Rotate         *flexInt64   `json:"rotate"`
	AudioChannels  *flexInt64   `json:"audioChannels"`
	AudioChannels2 *flexInt64   `json:"audio_channels"`
	HDRType        *flexInt64   `json:"hdrType"`
	HDRType2       *flexInt64   `json:"hdr_type"`
	Format         flexString   `json:"format"`
	VideoCodec     flexString   `json:"videoCodec"`
	VideoCodec2    flexString   `json:"video_codec"`
	AudioCodec     flexString   `json:"audioCodec"`
	AudioCodec2    flexString   `json:"audio_codec"`
	CodecKey       string       `json:"-"`
}

type xhsMusic struct {
	Title    flexString `json:"title"`
	Name     flexString `json:"name"`
	Author   flexString `json:"author"`
	Artist   flexString `json:"artist"`
	URL      flexString `json:"url"`
	AudioURL flexString `json:"audioUrl"`
	Cover    flexString `json:"cover"`
	CoverURL flexString `json:"coverUrl"`
}

// --- Strongly Typed Wire Models for `data.extra` (iOS & Android Zero-Guessing Contract) ---

// ImageCandidate describes a single CDN candidate URL for a static or Live Photo image.
type ImageCandidate struct {
	URL      string `json:"url"`
	CDN      string `json:"cdn"`
	Format   string `json:"format,omitempty"`
	Original bool   `json:"original"`
	Signed   bool   `json:"signed,omitempty"`
}

// StreamCandidate describes a single video or Live Photo stream candidate with full container/codec/HDR/audio metadata.
// Pointer fields (*int) distinguish explicit 0 values (e.g. `audio_channels: 0` on silent WEB_LIVEPHOTO_19,
// `hdr_type: 0` for SDR) from unprobed unknown fields on raw `originVideoKey` assets (omitted).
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

// CopywritingInfo carries structured, copy-ready note copywriting extracted from `title`, `desc`, and `tagList`
// (cleaning Xiaohongshu internal `[话题]#` / `[用户]#` markup so clients can offer one-tap copy even when the App disables copying).
type CopywritingInfo struct {
	Title     string   `json:"title"`
	Desc      string   `json:"desc"`
	PlainDesc string   `json:"plain_desc"`
	RawDesc   string   `json:"raw_desc,omitempty"`
	FullText  string   `json:"full_text"`
	PlainText string   `json:"plain_text"`
	Tags      []string `json:"tags,omitempty"`
	CharCount int      `json:"char_count"`
}

// CommentMediaMeta carries the comment context for a comment media item
// (`kind == "comment_image" | "comment_live_photo" | "comment_video"`).
type CommentMediaMeta struct {
	CommentID string `json:"comment_id"`
	UserID    string `json:"user_id,omitempty"`
	UserName  string `json:"user_name,omitempty"`
	Content   string `json:"content,omitempty"`
}

// CommentItem represents a structured comment (L1 or expanded sub-comment) under `data.extra.comments`.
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

// CommentStatus reports comment media extraction availability so client UIs can warn on unloaded/partial comments.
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

// locateNoteAndComments extracts the target note (and optional raw comment payload) from sanitized JSON,
// enforcing strict `NoteID == expectedNoteID` verification to prevent returning unrelated feed/recommended notes.
func locateNoteAndComments(sanitizedJSON string, expectedNoteID string) (*xhsNote, json.RawMessage, string) {
	trimmed := strings.TrimSpace(sanitizedJSON)
	if trimmed == "" {
		return nil, nil, ""
	}

	// 1. Check standard SSR state (`note.noteDetailMap`, `note.note`, `noteData.data.noteData`).
	var state xhsInitialState
	if err := json.Unmarshal([]byte(trimmed), &state); err == nil {
		if note, comments := locateFromInitialState(&state, expectedNoteID); note != nil {
			return note, comments, ""
		}
	}

	// 2. Check WebView JS extractor payload (`{note, comments, url}`) or direct note object.
	var ext xhsExtractorPayload
	if err := json.Unmarshal([]byte(trimmed), &ext); err == nil && ext.Note != nil {
		if matchesExpectedNoteID(ext.Note, expectedNoteID, true) && hasNoteContent(ext.Note) {
			return ext.Note, ext.Comments, ext.URL.trim()
		}
	}

	var directNote xhsNote
	if err := json.Unmarshal([]byte(trimmed), &directNote); err == nil && directNote.resolvedID() != "" {
		if matchesExpectedNoteID(&directNote, expectedNoteID, true) && hasNoteContent(&directNote) {
			return &directNote, nil, ""
		}
	}

	// 3. Bounded BFS search across arbitrary SSR trees (e.g. __NEXT_DATA__ / __NUXT__) when expectedNoteID is known.
	if expectedNoteID != "" {
		var generic any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&generic); err == nil {
			if foundNote, foundComments := bfsFindNoteByID(generic, expectedNoteID); foundNote != nil {
				return foundNote, foundComments, ""
			}
		}
	}

	return nil, nil, ""
}

func locateFromInitialState(state *xhsInitialState, expectedNoteID string) (*xhsNote, json.RawMessage) {
	if state == nil {
		return nil, nil
	}
	if state.Note != nil {
		if len(state.Note.NoteDetailMap) > 0 {
			if expectedNoteID != "" {
				if entry, ok := state.Note.NoteDetailMap[expectedNoteID]; ok && entry.Note != nil &&
					matchesExpectedNoteID(entry.Note, expectedNoteID, false) && hasNoteContent(entry.Note) {
					return entry.Note, entry.Comments
				}
				for k, entry := range state.Note.NoteDetailMap {
					if entry.Note == nil || !hasNoteContent(entry.Note) {
						continue
					}
					gotID := entry.Note.resolvedID()
					if strings.EqualFold(k, expectedNoteID) && (gotID == "" || strings.EqualFold(gotID, expectedNoteID)) {
						return entry.Note, entry.Comments
					}
					if gotID != "" && strings.EqualFold(gotID, expectedNoteID) {
						return entry.Note, entry.Comments
					}
				}
			} else if len(state.Note.NoteDetailMap) == 1 {
				for _, entry := range state.Note.NoteDetailMap {
					if entry.Note != nil && hasNoteContent(entry.Note) {
						return entry.Note, entry.Comments
					}
				}
			}
		}
		if state.Note.Note != nil && matchesExpectedNoteID(state.Note.Note, expectedNoteID, false) && hasNoteContent(state.Note.Note) {
			return state.Note.Note, nil
		}
	}
	if state.NoteData != nil && state.NoteData.Data != nil && state.NoteData.Data.NoteData != nil {
		nd := state.NoteData.Data.NoteData
		if matchesExpectedNoteID(nd, expectedNoteID, false) && hasNoteContent(nd) {
			return nd, state.NoteData.Data.CommentData
		}
	}
	return nil, nil
}

func matchesExpectedNoteID(note *xhsNote, expectedNoteID string, requireExplicitID bool) bool {
	if note == nil {
		return false
	}
	if expectedNoteID == "" {
		return true
	}
	gotID := note.resolvedID()
	if gotID == "" {
		return !requireExplicitID
	}
	return strings.EqualFold(gotID, expectedNoteID)
}

func hasNoteContent(n *xhsNote) bool {
	if n == nil {
		return false
	}
	if len(n.resolvedImages()) > 0 {
		return true
	}
	if n.Video != nil {
		if n.Video.OriginVideoKey.trim() != "" {
			return true
		}
		if n.Video.Consumer != nil && n.Video.Consumer.OriginVideoKey.trim() != "" {
			return true
		}
		if hasStreamMapItems(n.Video.Stream) {
			return true
		}
		if n.Video.Media != nil && hasStreamMapItems(n.Video.Media.Stream) {
			return true
		}
	}
	// Support pure-text authored notes that carry copywriting without media attachments.
	if n.Desc.trim() != "" && (n.User.UserID.trim() != "" || n.User.UserID2.trim() != "") {
		return true
	}
	return false
}

func hasStreamMapItems(s *xhsStreamMap) bool {
	return s.hasAny()
}

func bfsFindNoteByID(root any, expectedNoteID string) (*xhsNote, json.RawMessage) {
	const maxNodes = 20000
	queue := []any{root}
	visited := 0

	for len(queue) > 0 && visited < maxNodes {
		cur := queue[0]
		queue = queue[1:]
		visited++

		switch node := cur.(type) {
		case map[string]any:
			// Check if this map is a `{note: {...}, comments: ...}` detail wrapper
			if rawNoteObj, hasNoteKey := node["note"]; hasNoteKey {
				if noteMap, ok := rawNoteObj.(map[string]any); ok {
					if idStr := extractMapNoteID(noteMap); strings.EqualFold(idStr, expectedNoteID) {
						if parsed := unmarshalMapToNote(noteMap); parsed != nil && hasNoteContent(parsed) {
							var cmtRaw json.RawMessage
							if c, hasC := node["comments"]; hasC && c != nil {
								if b, err := json.Marshal(c); err == nil {
									cmtRaw = b
								}
							}
							return parsed, cmtRaw
						}
					}
				}
			}
			// Check if this map itself is the note object
			if idStr := extractMapNoteID(node); strings.EqualFold(idStr, expectedNoteID) {
				if parsed := unmarshalMapToNote(node); parsed != nil && hasNoteContent(parsed) {
					return parsed, nil
				}
			}
			for _, v := range node {
				switch v.(type) {
				case map[string]any, []any:
					queue = append(queue, v)
				}
			}
		case []any:
			for _, item := range node {
				switch item.(type) {
				case map[string]any, []any:
					queue = append(queue, item)
				}
			}
		}
	}
	return nil, nil
}

func extractMapNoteID(m map[string]any) string {
	for _, k := range []string{"noteId", "note_id"} {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func unmarshalMapToNote(m map[string]any) *xhsNote {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	var n xhsNote
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil
	}
	return &n
}
