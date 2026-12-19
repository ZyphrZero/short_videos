package contract

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestResponseFailureAlwaysEmptyArray(t *testing.T) {
	cases := []Response{
		Fail(CodeBadRequest, "参数错误"),
		{Code: CodeNotFound, Msg: "未找到", Data: nil},
		FromError(ErrUnauthorized("密钥无效")),
		FromError(context.DeadlineExceeded),
	}

	for i, resp := range cases {
		raw, err := json.Marshal(resp)
		if err != nil {
			t.Fatalf("case %d marshal failed: %v", i, err)
		}
		s := string(raw)
		if !strings.Contains(s, `"data":[]`) {
			t.Fatalf("case %d expected data:[], got %s", i, s)
		}
	}
}

func TestMediaDataFixed16FieldsAndNullConventions(t *testing.T) {
	// 1. Image media object: url and duration must be null, images/live_photo [], music/extra {}.
	imgMedia := &MediaData{
		Type:       MediaTypeImage,
		Title:      "示例图集",
		URL:        "https://should-be-cleared.example.com/a.mp4",
		Quality:    "1080p",
		Duration:   DurationSeconds(12),
		Size:       999,
		CreateTime: 1735660800,
		Images:     []string{"https://example.com/1.jpg?a=1&b=2"},
	}

	resp := OK(imgMedia, "解析成功")
	raw, err := Marshal(resp)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}

	// Ensure `contract.Marshal` does not escape `&` in URLs to `\u0026`.
	if strings.Contains(string(raw), `\u0026`) {
		t.Fatalf("expected unescaped &, got %s", string(raw))
	}

	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	dataMap, ok := envelope["data"].(map[string]any)
	if !ok {
		t.Fatalf("expected data object, got %T", envelope["data"])
	}

	required16 := []string{
		"type", "title", "desc", "author", "cover", "url", "quality", "duration",
		"size", "size_label", "create_time", "publish_time", "images", "live_photo", "music", "extra",
	}
	for _, key := range required16 {
		if _, exists := dataMap[key]; !exists {
			t.Errorf("missing required 3.0 base field %q in JSON: %s", key, string(raw))
		}
	}

	if dataMap["url"] != nil {
		t.Errorf("expected image url to be null, got %v", dataMap["url"])
	}
	if dataMap["duration"] != nil {
		t.Errorf("expected image duration to be null, got %v", dataMap["duration"])
	}
	if dataMap["size"] != float64(0) || dataMap["size_label"] != "" {
		t.Errorf("expected size=0 and size_label='', got size=%v label=%v", dataMap["size"], dataMap["size_label"])
	}
	if dataMap["publish_time"] != "2025-01-01 00:00:00" {
		t.Errorf("expected Asia/Shanghai 2025-01-01 00:00:00, got %v", dataMap["publish_time"])
	}
	if _, hasBackup := dataMap["video_backup"]; hasBackup {
		t.Errorf("expected empty video_backup to be omitted, got %v", dataMap["video_backup"])
	}

	// 2. Video media object with size, duration, music, statistics, and video_backup.
	vidMedia := &MediaData{
		Type:       MediaTypeVideo,
		Title:      "示例视频",
		Desc:       "描述",
		Author:     Author{Name: "作者", ID: "1001", Avatar: "https://example.com/a.jpg"},
		Cover:      "https://example.com/c.jpg",
		URL:        "https://example.com/v.mp4?mime_type=video_mp4&ratio=1080p",
		Quality:    "1080p",
		Duration:   DurationMillis(15250),
		Size:       10485760,
		CreateTime: 1735660800000, // Milliseconds auto-normalized to seconds
		VideoBackup: []VideoBackupItem{
			{Quality: "1080p", URL: "https://example.com/v1080.mp4", Width: 1920, Height: 1080, Size: 10485760},
		},
		Music: Music{Title: "BGM"},
		Extra: map[string]any{
			"aweme_id": "1234567890123456789",
			"statistics": Statistics{
				PlayCount: Int64(0), // Explicit 0 must be preserved
			},
		},
	}

	vidRaw, err := json.Marshal(OK(vidMedia, ""))
	if err != nil {
		t.Fatalf("marshal video failed: %v", err)
	}
	var vidEnv struct {
		Code int       `json:"code"`
		Msg  string    `json:"msg"`
		Data MediaData `json:"data"`
	}
	if err := json.Unmarshal(vidRaw, &vidEnv); err != nil {
		t.Fatalf("unmarshal video into struct failed: %v", err)
	}
	if vidEnv.Data.SizeLabel != "10.00MB" {
		t.Errorf("expected size_label 10.00MB, got %q", vidEnv.Data.SizeLabel)
	}
	if vidEnv.Data.CreateTime != 1735660800 || vidEnv.Data.PublishTime != "2025-01-01 00:00:00" {
		t.Errorf("unexpected time normalization: %d / %s", vidEnv.Data.CreateTime, vidEnv.Data.PublishTime)
	}
	if vidEnv.Data.Duration == nil || *vidEnv.Data.Duration != 15.25 {
		t.Errorf("expected duration 15.25, got %v", vidEnv.Data.Duration)
	}
	if len(vidEnv.Data.VideoBackup) != 1 || vidEnv.Data.VideoBackup[0].QualityType != QualityType1080P || vidEnv.Data.VideoBackup[0].SizeLabel != "10.00MB" {
		t.Errorf("unexpected video_backup normalization: %+v", vidEnv.Data.VideoBackup)
	}
	if !strings.Contains(string(vidRaw), `"play_count":0`) || strings.Contains(string(vidRaw), `"digg_count"`) {
		t.Errorf("expected explicit 0 play_count preserved and nil digg_count omitted: %s", string(vidRaw))
	}
}

func TestFormatSize(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{-10, ""},
		{0, ""},
		{512, "512B"},
		{1024, "1.00KB"},
		{1823456, "1.74MB"},
		{10485760, "10.00MB"},
		{1073741824, "1.00GB"},
	}
	for _, tc := range tests {
		if got := FormatSize(tc.in); got != tc.want {
			t.Errorf("FormatSize(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
