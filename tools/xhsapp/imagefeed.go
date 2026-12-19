package xhsapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ImageFeedPath is the App note-detail endpoint declared by
// com.xingin.notebase.notedetail.service.NoteDetailService.
const ImageFeedPath = "/api/sns/v1/note/imagefeed"

// ImageFeedParams are the query parameters of queryNoteDetailFeedData3Up
// (9.48). Only note_id is mandatory; the remaining fields mirror the
// client's parameter names. Defaults for page/num are placeholders that must
// be aligned with a real capture before production use.
type ImageFeedParams struct {
	NoteID       string
	Page         int
	Num          int
	HasAdsTag    string
	FetchMode    string
	Source       string
	SourceScene  string
	AdsTrackID   string
	AdsTrackURL  string
	FromRecLocal string
	ExtraParams  string
	BizExtJSON   string
	// Extra holds any additional query parameter (for example xsec_token or
	// fields added by newer app builds). It overrides the typed fields.
	Extra map[string]string
}

// Values renders the query string.
func (p ImageFeedParams) Values() url.Values {
	q := url.Values{}
	if id := strings.TrimSpace(p.NoteID); id != "" {
		q.Set("note_id", id)
	}
	page := p.Page
	if page <= 0 {
		page = 1
	}
	num := p.Num
	if num <= 0 {
		num = 1
	}
	q.Set("page", strconv.Itoa(page))
	q.Set("num", strconv.Itoa(num))
	set := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			q.Set(k, v)
		}
	}
	set("has_ads_tag", p.HasAdsTag)
	set("fetch_mode", p.FetchMode)
	set("source", p.Source)
	set("source_scene", p.SourceScene)
	set("ads_track_id", p.AdsTrackID)
	set("ads_track_url", p.AdsTrackURL)
	set("from_rec_local", p.FromRecLocal)
	set("extra_params", p.ExtraParams)
	set("biz_ext_json", p.BizExtJSON)
	for k, v := range p.Extra {
		if strings.TrimSpace(k) != "" {
			q.Set(k, v)
		}
	}
	return q
}

// ImageFeedData is the snake_case App note model returned under `data`.
type ImageFeedData struct {
	NoteID     string     `json:"note_id"`
	Title      string     `json:"title,omitempty"`
	Desc       string     `json:"desc,omitempty"`
	ImagesList []AppImage `json:"images_list"`
	Video      *AppVideo  `json:"video,omitempty"`
}

// AppImage is one entry of images_list. Live Photos carry a nested
// live_photo (VideoInfoV2) whose media.stream holds the playable streams.
type AppImage struct {
	FileID          string        `json:"file_id,omitempty"`
	URL             string        `json:"url,omitempty"`
	Width           flexInt       `json:"width,omitempty"`
	Height          flexInt       `json:"height,omitempty"`
	LivePhoto       *AppLivePhoto `json:"live_photo,omitempty"`
	LivePhotoFileID string        `json:"live_photo_file_id,omitempty"`
	LivePhotoURL    string        `json:"live_photo_url,omitempty"`
}

// AppVideo is the main video payload of a video note.
type AppVideo struct {
	Media *AppMedia `json:"media,omitempty"`
}

// AppLivePhoto is VideoInfoV2 as embedded in images_list.
type AppLivePhoto struct {
	Media           *AppMedia `json:"media,omitempty"`
	VideoID         string    `json:"video_id,omitempty"`
	LivePhotoFileID string    `json:"live_photo_file_id,omitempty"`
	LivePhotoURL    string    `json:"live_photo_url,omitempty"`
}

// AppMedia wraps the stream map and video id.
type AppMedia struct {
	Stream  *AppMediaStream `json:"stream,omitempty"`
	VideoID string          `json:"video_id,omitempty"`
}

// AppMediaStream groups stream candidates by codec.
type AppMediaStream struct {
	H264      []AppVideoStream `json:"h264,omitempty"`
	H265      []AppVideoStream `json:"h265,omitempty"`
	H266      []AppVideoStream `json:"h266,omitempty"`
	AV1       []AppVideoStream `json:"av1,omitempty"`
	MasterURL string           `json:"master_url,omitempty"`
}

// AppVideoStream is one stream candidate (VideoStream in the app model).
// UnmarshalJSON normalises keys (case, underscores, dashes) so both the
// snake_case app model and camelCase payloads decode into the same fields.
type AppVideoStream struct {
	MasterURL     string    `json:"master_url"`
	BackupURLs    []string  `json:"backup_urls,omitempty"`
	StreamType    flexInt   `json:"stream_type,omitempty"`
	StreamDesc    string    `json:"stream_desc,omitempty"`
	VideoCodec    string    `json:"video_codec,omitempty"`
	AudioCodec    string    `json:"audio_codec,omitempty"`
	Width         flexInt   `json:"width,omitempty"`
	Height        flexInt   `json:"height,omitempty"`
	Duration      flexInt   `json:"duration,omitempty"`
	FPS           flexFloat `json:"fps,omitempty"`
	AvgBitrate    flexInt   `json:"avg_bitrate,omitempty"`
	VideoBitrate  flexInt   `json:"video_bitrate,omitempty"`
	AudioBitrate  flexInt   `json:"audio_bitrate,omitempty"`
	AudioChannels *flexInt  `json:"audio_channels,omitempty"`
	Rotate        *flexInt  `json:"rotate,omitempty"`
	HDRType       *flexInt  `json:"hdr_type,omitempty"`
	Size          flexInt   `json:"size,omitempty"`
	Format        string    `json:"format,omitempty"`
	QualityType   string    `json:"quality_type,omitempty"`
	Watermarked   flexBool  `json:"watermarked,omitempty"`
}

func (s *AppVideoStream) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	norm := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		norm[normalizeJSONKey(k)] = v
	}
	*s = AppVideoStream{
		MasterURL:    rawToString(norm["masterurl"]),
		BackupURLs:   rawToStrings(norm["backupurls"]),
		StreamType:   rawToFlexInt(norm["streamtype"]),
		StreamDesc:   rawToString(norm["streamdesc"]),
		VideoCodec:   rawToString(norm["videocodec"]),
		AudioCodec:   rawToString(norm["audiocodec"]),
		Width:        rawToFlexInt(norm["width"]),
		Height:       rawToFlexInt(norm["height"]),
		Duration:     rawToFlexInt(norm["duration"]),
		FPS:          rawToFlexFloat(norm["fps"]),
		AvgBitrate:   rawToFlexInt(norm["avgbitrate"]),
		VideoBitrate: rawToFlexInt(norm["videobitrate"]),
		AudioBitrate: rawToFlexInt(norm["audiobitrate"]),
		Size:         rawToFlexInt(norm["size"]),
		Format:       rawToString(norm["format"]),
		QualityType:  rawToString(norm["qualitytype"]),
		Watermarked:  rawToFlexBool(norm["watermarked"]),
	}
	if rawPresent(norm["audiochannels"]) {
		n := rawToFlexInt(norm["audiochannels"])
		s.AudioChannels = &n
	}
	if rawPresent(norm["rotate"]) {
		n := rawToFlexInt(norm["rotate"])
		s.Rotate = &n
	}
	if rawPresent(norm["hdrtype"]) {
		n := rawToFlexInt(norm["hdrtype"])
		s.HDRType = &n
	}
	return nil
}

// LivePhotoStream is a flattened Live Photo stream candidate with its audio
// metadata surfaced, because the audio track is the whole reason for using
// the App API (Web Live Photo streams are transcoded without audio).
type LivePhotoStream struct {
	ImageIndex    int      `json:"image_index"`
	Codec         string   `json:"codec"` // stream map key: h264 / h265 / h266 / av1
	URL           string   `json:"url"`
	BackupURLs    []string `json:"backup_urls,omitempty"`
	StreamType    int      `json:"stream_type,omitempty"`
	StreamDesc    string   `json:"stream_desc,omitempty"`
	VideoCodec    string   `json:"video_codec,omitempty"`
	AudioCodec    string   `json:"audio_codec,omitempty"`
	Width         int      `json:"width,omitempty"`
	Height        int      `json:"height,omitempty"`
	DurationMS    int64    `json:"duration_ms,omitempty"`
	FPS           float64  `json:"fps,omitempty"`
	AvgBitrate    int64    `json:"avg_bitrate,omitempty"`
	VideoBitrate  int64    `json:"video_bitrate,omitempty"`
	AudioBitrate  int64    `json:"audio_bitrate,omitempty"`
	AudioChannels *int     `json:"audio_channels,omitempty"`
	HDRType       *int     `json:"hdr_type,omitempty"`
	Rotate        *int     `json:"rotate,omitempty"`
	Size          int64    `json:"size,omitempty"`
	Watermarked   bool     `json:"watermarked,omitempty"`
	HasAudio      bool     `json:"has_audio"`
}

// ParseImageFeed decodes the `data` object of an imagefeed response.
func ParseImageFeed(raw json.RawMessage) (*ImageFeedData, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return nil, errors.New("xhsapp: imagefeed returned empty data")
	}
	var out ImageFeedData
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, fmt.Errorf("xhsapp: decode imagefeed data: %w", err)
	}
	return &out, nil
}

// ImageFeed requests /api/sns/v1/note/imagefeed and decodes the note payload.
func (c *Client) ImageFeed(ctx context.Context, params ImageFeedParams) (*ImageFeedData, *Envelope, error) {
	env, err := c.Do(ctx, http.MethodGet, ImageFeedPath, params.Values(), nil)
	if err != nil {
		return nil, nil, err
	}
	data, err := ParseImageFeed(env.Data)
	if err != nil {
		return nil, env, err
	}
	return data, env, nil
}

// ExtractLivePhotoStreams flattens every Live Photo stream candidate in
// images_list[*].live_photo.media.stream, deduplicated by URL, in model order
// (h264, h265, h266, av1).
func ExtractLivePhotoStreams(data *ImageFeedData) []LivePhotoStream {
	if data == nil {
		return nil
	}
	var out []LivePhotoStream
	seen := map[string]bool{}
	for idx, img := range data.ImagesList {
		lp := img.LivePhoto
		if lp == nil || lp.Media == nil || lp.Media.Stream == nil {
			continue
		}
		st := lp.Media.Stream
		groups := []struct {
			codec string
			items []AppVideoStream
		}{
			{"h264", st.H264},
			{"h265", st.H265},
			{"h266", st.H266},
			{"av1", st.AV1},
		}
		for _, g := range groups {
			for _, item := range g.items {
				u := strings.TrimSpace(item.MasterURL)
				if u == "" || seen[u] {
					continue
				}
				seen[u] = true
				ls := LivePhotoStream{
					ImageIndex:   idx,
					Codec:        g.codec,
					URL:          u,
					BackupURLs:   item.BackupURLs,
					StreamType:   item.StreamType.Int(),
					StreamDesc:   item.StreamDesc,
					VideoCodec:   item.VideoCodec,
					AudioCodec:   item.AudioCodec,
					Width:        item.Width.Int(),
					Height:       item.Height.Int(),
					DurationMS:   item.Duration.Int64(),
					FPS:          item.FPS.Float64(),
					AvgBitrate:   item.AvgBitrate.Int64(),
					VideoBitrate: item.VideoBitrate.Int64(),
					AudioBitrate: item.AudioBitrate.Int64(),
					Size:         item.Size.Int64(),
					Watermarked:  item.Watermarked.Bool(),
					HasAudio:     streamHasAudio(item),
				}
				if item.AudioChannels != nil {
					v := item.AudioChannels.Int()
					ls.AudioChannels = &v
				}
				if item.HDRType != nil {
					v := item.HDRType.Int()
					ls.HDRType = &v
				}
				if item.Rotate != nil {
					v := item.Rotate.Int()
					ls.Rotate = &v
				}
				out = append(out, ls)
			}
		}
	}
	return out
}

// FilterAudioStreams keeps only streams that carry an audio track.
func FilterAudioStreams(in []LivePhotoStream) []LivePhotoStream {
	var out []LivePhotoStream
	for _, s := range in {
		if s.HasAudio {
			out = append(out, s)
		}
	}
	return out
}

// streamHasAudio prefers the explicit audio_channels count (0 means silent,
// as on the Web WEB_LIVEPHOTO_19 transcodes) and falls back to bitrate/codec.
func streamHasAudio(s AppVideoStream) bool {
	if s.AudioChannels != nil {
		return *s.AudioChannels > 0
	}
	if s.AudioBitrate > 0 {
		return true
	}
	ac := strings.ToLower(strings.TrimSpace(s.AudioCodec))
	return ac != "" && ac != "none" && ac != "0"
}

func normalizeJSONKey(k string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(k))
}

func rawPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func rawToString(raw json.RawMessage) string {
	if !rawPresent(raw) {
		return ""
	}
	var s flexString
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s.String()
}

func rawToStrings(raw json.RawMessage) []string {
	if !rawPresent(raw) {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err == nil {
		return out
	}
	if one := rawToString(raw); one != "" {
		return []string{one}
	}
	return nil
}

func rawToFlexInt(raw json.RawMessage) flexInt {
	if !rawPresent(raw) {
		return 0
	}
	var n flexInt
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0
	}
	return n
}

func rawToFlexFloat(raw json.RawMessage) flexFloat {
	if !rawPresent(raw) {
		return 0
	}
	var n flexFloat
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0
	}
	return n
}

func rawToFlexBool(raw json.RawMessage) flexBool {
	if !rawPresent(raw) {
		return false
	}
	var b flexBool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false
	}
	return b
}
