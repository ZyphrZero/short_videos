package registry

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
)

type stubParser struct {
	info    PlatformInfo
	handler func(ctx context.Context, req *ParseRequest) (*ParseResult, error)
}

func (s *stubParser) Info() PlatformInfo { return s.info }
func (s *stubParser) Parse(ctx context.Context, req *ParseRequest) (*ParseResult, error) {
	if s.handler != nil {
		return s.handler(ctx, req)
	}
	m := contract.NewMediaData()
	m.Title = s.info.Name + ":" + req.URL
	m.URL = "https://cdn.example.com/" + s.info.Name + ".mp4"
	return NewMediaResult(m), nil
}

func TestRegistryAutoDetectIgnoresShareTextNoise(t *testing.T) {
	reg := New()
	reg.MustRegister(
		&stubParser{
			info: PlatformInfo{
				Name:    "douyinhome",
				Label:   "抖音主页",
				Domains: []string{"douyin.com/user/"},
			},
		},
		&stubParser{
			info: PlatformInfo{
				Name:    "douyin",
				Label:   "抖音",
				Domains: []string{"douyin.com", "iesdouyin.com"},
			},
		},
		&stubParser{
			info: PlatformInfo{
				Name:    "bilibili",
				Label:   "哔哩哔哩",
				Domains: []string{"bilibili.com", "b23.tv", "bili2233.cn"},
			},
		},
	)
	reg.RegisterAlias("bili", "bilibili")

	ctx := context.Background()

	// Share copywriting mentions "douyin" in text, but actual URL host is b23.tv -> must route to bilibili!
	res, err := reg.ParseAuto(ctx, &ParseRequest{
		RawText: "刷douyin看到的超赞视频 https://b23.tv/BV1xx411c7mD 快来看",
	})
	if err != nil {
		t.Fatalf("ParseAuto failed: %v", err)
	}
	if !strings.HasPrefix(res.Media.Title, "bilibili:https://b23.tv/BV1xx411c7mD") {
		t.Errorf("expected bilibili match, got %q", res.Media.Title)
	}

	// User homepage URL routes to douyinhome rather than generic douyin.
	homeRes, err := reg.ParseAuto(ctx, &ParseRequest{
		RawText: "https://www.douyin.com/user/MS4wLjABAAAA12345",
	})
	if err != nil {
		t.Fatalf("ParseAuto douyinhome failed: %v", err)
	}
	if !strings.HasPrefix(homeRes.Media.Title, "douyinhome:") {
		t.Errorf("expected douyinhome match, got %q", homeRes.Media.Title)
	}

	// Alias lookup via ParsePlatform
	aliasRes, err := reg.ParsePlatform(ctx, "bili", &ParseRequest{URL: "https://www.bilibili.com/video/BV1xx"})
	if err != nil || !strings.HasPrefix(aliasRes.Media.Title, "bilibili:") {
		t.Errorf("expected alias lookup to succeed, got res=%+v err=%v", aliasRes, err)
	}

	// Unsupported platform returns 400 AppError (not legacy non-standard 201)
	_, err = reg.ParseAuto(ctx, &ParseRequest{RawText: "https://unknown-site.example.org/watch/1"})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Errorf("expected 400 AppError for unsupported platform, got %v", err)
	}
}
