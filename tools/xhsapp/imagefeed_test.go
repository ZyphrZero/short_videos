package xhsapp

import (
	"encoding/json"
	"testing"
)

// imageFeedFixture is a synthetic payload written from the App model notes in
// docs/XHS_APP_MEDIA_RESEARCH.md (snake_case ImageBean / VideoInfoV2 / Media /
// MediaStream / VideoStream). It is NOT a captured server response.
const imageFeedFixture = `{
  "note_id": "65a000000000000000000001",
  "title": "synthetic live photo audio fixture",
  "images_list": [
    {
      "file_id": "img-0",
      "live_photo": {
        "video_id": "v-0",
        "live_photo_file_id": "lp-0",
        "media": {
          "video_id": "v-0",
          "stream": {
            "h265": [
              {
                "master_url": "https://sns-video-bd.xhscdn.com/live/h265_audio.mp4",
                "backup_urls": ["https://sns-video-hw.xhscdn.com/live/h265_audio_bak.mp4"],
                "stream_type": 114,
                "stream_desc": "LIVE_CLEAN",
                "video_codec": "hevc",
                "audio_codec": "aac",
                "width": 1080,
                "height": 1920,
                "duration": 3200,
                "fps": 30,
                "avg_bitrate": 2200000,
                "video_bitrate": 2000000,
                "audio_bitrate": 128000,
                "audio_channels": 2,
                "hdr_type": 0,
                "rotate": 0,
                "size": 900000,
                "format": "mp4",
                "watermarked": false
              }
            ],
            "h264": [
              {
                "master_url": "https://sns-video-bd.xhscdn.com/live/h264_silent.mp4",
                "stream_type": 19,
                "stream_desc": "WEB_LIVEPHOTO_19",
                "audio_channels": 0,
                "width": 1080,
                "height": 1440,
                "duration": 3200
              }
            ]
          }
        }
      }
    },
    {"file_id": "img-1", "url": "https://sns-webpic-qc.xhscdn.com/img-1.jpg", "width": 1080, "height": 1440},
    {
      "file_id": "img-2",
      "live_photo": {
        "media": {
          "stream": {
            "h264": [
              {
                "masterUrl": "https://sns-video-bd.xhscdn.com/live/camel_case.mp4",
                "streamType": 114,
                "streamDesc": "LIVE_CLEAN",
                "audioChannels": 2,
                "audioBitrate": 96000,
                "audioCodec": "aac",
                "width": 720,
                "height": 1280,
                "duration": 2500
              }
            ]
          }
        }
      }
    }
  ]
}`

func TestParseImageFeedAndExtractLivePhotoStreams(t *testing.T) {
	data, err := ParseImageFeed(json.RawMessage(imageFeedFixture))
	if err != nil {
		t.Fatalf("ParseImageFeed: %v", err)
	}
	if data.NoteID != "65a000000000000000000001" || len(data.ImagesList) != 3 {
		t.Fatalf("decoded note = %q images=%d", data.NoteID, len(data.ImagesList))
	}

	streams := ExtractLivePhotoStreams(data)
	if len(streams) != 3 {
		t.Fatalf("streams = %d, want 3", len(streams))
	}

	// [0] h264 on image 0: explicit audio_channels=0 means silent.
	silent := streams[0]
	if silent.Codec != "h264" || silent.URL != "https://sns-video-bd.xhscdn.com/live/h264_silent.mp4" {
		t.Fatalf("stream[0] = %+v", silent)
	}
	if silent.HasAudio {
		t.Fatal("stream[0] has audio_channels=0 and must be treated as silent")
	}
	if silent.AudioChannels == nil || *silent.AudioChannels != 0 {
		t.Fatalf("stream[0] audio_channels = %v, want explicit 0", silent.AudioChannels)
	}
	if silent.StreamType != 19 || silent.StreamDesc != "WEB_LIVEPHOTO_19" || silent.ImageIndex != 0 {
		t.Fatalf("stream[0] metadata = %+v", silent)
	}

	// [1] h265 on image 0: full audio metadata.
	audio := streams[1]
	if audio.Codec != "h265" || audio.VideoCodec != "hevc" || audio.AudioCodec != "aac" {
		t.Fatalf("stream[1] codecs = %+v", audio)
	}
	if !audio.HasAudio || audio.AudioChannels == nil || *audio.AudioChannels != 2 {
		t.Fatalf("stream[1] audio = %+v", audio)
	}
	if audio.AudioBitrate != 128000 || audio.AvgBitrate != 2200000 || audio.VideoBitrate != 2000000 {
		t.Fatalf("stream[1] bitrates = %+v", audio)
	}
	if audio.Width != 1080 || audio.Height != 1920 || audio.DurationMS != 3200 || audio.FPS != 30 {
		t.Fatalf("stream[1] geometry = %+v", audio)
	}
	if len(audio.BackupURLs) != 1 || audio.Size != 900000 || audio.StreamType != 114 || audio.StreamDesc != "LIVE_CLEAN" {
		t.Fatalf("stream[1] extra = %+v", audio)
	}
	if audio.HDRType == nil || *audio.HDRType != 0 || audio.Rotate == nil || *audio.Rotate != 0 {
		t.Fatalf("stream[1] explicit zero pointers = %+v", audio)
	}
	if audio.Watermarked {
		t.Fatal("stream[1] must not be marked watermarked")
	}

	// [2] camelCase payload on image 2 decodes into the same model.
	camel := streams[2]
	if camel.Codec != "h264" || camel.URL != "https://sns-video-bd.xhscdn.com/live/camel_case.mp4" {
		t.Fatalf("stream[2] = %+v", camel)
	}
	if !camel.HasAudio || camel.AudioChannels == nil || *camel.AudioChannels != 2 || camel.AudioBitrate != 96000 {
		t.Fatalf("stream[2] audio = %+v", camel)
	}
	if camel.StreamType != 114 || camel.StreamDesc != "LIVE_CLEAN" || camel.ImageIndex != 2 || camel.Width != 720 {
		t.Fatalf("stream[2] metadata = %+v", camel)
	}

	withAudio := FilterAudioStreams(streams)
	if len(withAudio) != 2 {
		t.Fatalf("audio streams = %d, want 2", len(withAudio))
	}
	if withAudio[0].URL != audio.URL || withAudio[1].URL != camel.URL {
		t.Fatalf("audio streams order = %q, %q", withAudio[0].URL, withAudio[1].URL)
	}
}

func TestExtractLivePhotoStreamsDeduplicatesURLs(t *testing.T) {
	data := &ImageFeedData{
		ImagesList: []AppImage{
			{LivePhoto: &AppLivePhoto{Media: &AppMedia{Stream: &AppMediaStream{
				H264: []AppVideoStream{{MasterURL: "https://cdn.test/dup.mp4", AudioChannels: intPtr(2)}},
			}}}},
			{LivePhoto: &AppLivePhoto{Media: &AppMedia{Stream: &AppMediaStream{
				H265: []AppVideoStream{{MasterURL: "https://cdn.test/dup.mp4", AudioChannels: intPtr(2)}},
				H264: []AppVideoStream{{MasterURL: "https://cdn.test/unique.mp4"}},
			}}}},
		},
	}
	streams := ExtractLivePhotoStreams(data)
	if len(streams) != 2 {
		t.Fatalf("streams = %d, want 2 after dedupe: %+v", len(streams), streams)
	}
	if streams[0].URL != "https://cdn.test/dup.mp4" || streams[0].Codec != "h264" {
		t.Fatalf("streams[0] = %+v", streams[0])
	}
	if streams[1].URL != "https://cdn.test/unique.mp4" || streams[1].HasAudio {
		t.Fatalf("streams[1] = %+v", streams[1])
	}
}

func TestStreamHasAudioFallbacks(t *testing.T) {
	if streamHasAudio(AppVideoStream{}) {
		t.Fatal("empty stream must not be treated as having audio")
	}
	if !streamHasAudio(AppVideoStream{AudioBitrate: 64000}) {
		t.Fatal("audio_bitrate > 0 must imply audio")
	}
	if !streamHasAudio(AppVideoStream{AudioCodec: "aac"}) {
		t.Fatal("audio_codec aac must imply audio")
	}
	if streamHasAudio(AppVideoStream{AudioCodec: "none"}) {
		t.Fatal("audio_codec none must not imply audio")
	}
	if streamHasAudio(AppVideoStream{AudioChannels: intPtr(0), AudioBitrate: 64000}) {
		t.Fatal("explicit audio_channels=0 must win over bitrate")
	}
}

func TestImageFeedParamsValues(t *testing.T) {
	q := ImageFeedParams{
		NoteID: "65a000000000000000000001",
		Source: "explore",
		Extra:  map[string]string{"xsec_token": "tok", "source": "override"},
	}.Values()
	if q.Get("note_id") != "65a000000000000000000001" {
		t.Fatalf("note_id = %q", q.Get("note_id"))
	}
	if q.Get("page") != "1" || q.Get("num") != "1" {
		t.Fatalf("defaults page=%q num=%q", q.Get("page"), q.Get("num"))
	}
	if q.Get("source") != "override" {
		t.Fatalf("extra must override typed fields, source = %q", q.Get("source"))
	}
	if q.Get("xsec_token") != "tok" {
		t.Fatalf("xsec_token = %q", q.Get("xsec_token"))
	}
	if q.Has("fetch_mode") || q.Has("biz_ext_json") {
		t.Fatalf("unset optional params must be omitted: %v", q)
	}

	q = ImageFeedParams{NoteID: "n", Page: 2, Num: 10, FetchMode: "0", BizExtJSON: "{}"}.Values()
	if q.Get("page") != "2" || q.Get("num") != "10" || q.Get("fetch_mode") != "0" || q.Get("biz_ext_json") != "{}" {
		t.Fatalf("explicit params = %v", q)
	}
}

func TestParseImageFeedRejectsEmptyData(t *testing.T) {
	for _, raw := range []string{"", "null", "{}", "[]"} {
		if _, err := ParseImageFeed(json.RawMessage(raw)); err == nil {
			t.Fatalf("ParseImageFeed(%q) succeeded, want error", raw)
		}
	}
}

func intPtr(v int) *flexInt {
	n := flexInt(v)
	return &n
}
