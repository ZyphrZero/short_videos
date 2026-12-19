package registry

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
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

func TestRegistryDetectRejectsBareKeywordsFakeDomainsAndMediaCDNs(t *testing.T) {
	var calls atomic.Int32
	newCountingStub := func(name string, domains []string) *stubParser {
		return &stubParser{
			info: PlatformInfo{
				Name:    name,
				Label:   name,
				Domains: domains,
			},
			handler: func(ctx context.Context, req *ParseRequest) (*ParseResult, error) {
				calls.Add(1)
				m := contract.NewMediaData()
				m.Title = name + ":" + req.URL
				m.URL = "https://cdn.example.com/" + name + ".mp4"
				return NewMediaResult(m), nil
			},
		}
	}

	reg := New()
	// Intentionally include legacy bare keywords & CDNs in stub Info().Domains to prove Registry ignores them.
	reg.MustRegister(
		newCountingStub("douyinhome", []string{"douyin.com/user/"}),
		newCountingStub("douyin", []string{"douyin.com", "iesdouyin.com", "douyin"}),
		newCountingStub("kuaishou", []string{"kuaishou.com", "kuaishou", "chenzhongtech.com"}),
		newCountingStub("xiaohongshu", []string{"xiaohongshu.com", "xhslink.com", "xhs"}),
		newCountingStub("bilibili", []string{"bilibili.com", "b23.tv", "bilibili", "b23"}),
		newCountingStub("weibo", []string{"weibo.com", "weibocdn.com", "t.cn"}),
		newCountingStub("toutiao", []string{"toutiao.com", "toutiaocdn.com"}),
		newCountingStub("jimeng", []string{"jimeng.jianying.com", "jimeng"}),
		// Custom non-built-in parser with a bare keyword + exact domain to verify bare keywords are also rejected for custom parsers.
		newCountingStub("customsite", []string{"customkw", "custom.example.org"}),
	)

	ctx := context.Background()

	// Bilibili link carrying ?from=douyin must route to bilibili, never douyin.
	res, err := reg.ParseAuto(ctx, &ParseRequest{
		RawText: "https://www.bilibili.com/video/BV1xx411c7mD?from=douyin",
	})
	if err != nil {
		t.Fatalf("ParseAuto bilibili?from=douyin failed: %v", err)
	}
	if !strings.HasPrefix(res.Media.Title, "bilibili:") {
		t.Fatalf("expected bilibili match, got %q", res.Media.Title)
	}

	// Custom non-built-in parser matches exact domain, rejects bare keyword lookalike.
	if p, _, ok := reg.Detect("https://custom.example.org/watch/1"); !ok || p.Info().Name != "customsite" {
		t.Fatalf("expected customsite exact domain match, got ok=%v p=%v", ok, p)
	}
	if p, _, ok := reg.Detect("https://evil-customkw.example.net/watch/1"); ok || p != nil {
		t.Fatalf("bare keyword must not match custom non-built-in parser, got %v", p)
	}

	// Reset counter before testing rejections.
	calls.Store(0)

	rejected := []string{
		"https://evil-bilibili.com/video/BV1xx411c7mD",
		"https://my-xhs.org/explore/66112233445566778899aabb",
		"https://b23-fake.com/abc123",
		"https://kuaishou-test.org/short-video/3x9876543210987",
		"https://fake-kuaishou.net/short-video/3x9876543210987",
		"https://jimeng-fake.com/ai-tool/work/7401234567890123456",
		"https://jimeng-phishing.com/s/abc",
		"https://example.org/bilibili",
		"https://evil.douyin.com/video/7350000000000000001",
		"https://weibocdn.com/0001.mp4",
		"https://f.video.weibocdn.com/0001_1080p.mp4",
		"https://toutiaocdn.com/video.mp4",
		"https://v3-web.toutiaocdn.com/video.mp4",
	}

	for _, raw := range rejected {
		if p, _, ok := reg.Detect(raw); ok || p != nil {
			t.Errorf("Detect(%q) unexpectedly matched %v", raw, p.Info().Name)
		}
		_, err := reg.ParseAuto(ctx, &ParseRequest{URL: raw})
		var appErr *contract.AppError
		if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Errorf("ParseAuto(%q) err = %v, want 400 BadRequest", raw, err)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("expected 0 parser invocations for rejected URLs, got %d", got)
	}
}

func TestParsePlatform_PreGateBlocksInvalidDomainsWithoutCallingParser(t *testing.T) {
	var calls atomic.Int32
	newCountingStub := func(name string) *stubParser {
		return &stubParser{
			info: PlatformInfo{Name: name, Label: name},
			handler: func(ctx context.Context, req *ParseRequest) (*ParseResult, error) {
				calls.Add(1)
				m := contract.NewMediaData()
				m.Title = name + "|" + req.ID + "|" + req.URL
				m.URL = "https://cdn.example.com/" + name + ".mp4"
				return NewMediaResult(m), nil
			},
		}
	}

	reg := New()
	reg.MustRegister(
		newCountingStub("douyin"),
		newCountingStub("bilibili"),
		newCountingStub("pipigx"),
		newCountingStub("weibo"),
	)
	reg.RegisterAlias("bili", "bilibili")
	reg.RegisterAlias("dy", "douyin")

	ctx := context.Background()

	blockedCases := []struct {
		name     string
		platform string
		req      *ParseRequest
	}{
		{"unknown domain on douyin", "douyin", &ParseRequest{URL: "https://example.com/item/1"}},
		{"foreign platform domain on douyin alias", "dy", &ParseRequest{URL: "https://www.bilibili.com/video/BV1xx411c7mD"}},
		{"fake keyword domain on bilibili alias", "bili", &ParseRequest{URL: "https://evil-bilibili.com/video/BV1xx411c7mD"}},
		{"media CDN on weibo", "weibo", &ParseRequest{URL: "https://f.video.weibocdn.com/0001.mp4"}},
		{"evil URL with outer pid on pipigx", "pipigx", &ParseRequest{URL: "https://evil.com/?foo=1", ID: "123456"}},
		{"evil URL inside RawText", "douyin", &ParseRequest{RawText: "看这个 https://evil.example.com/video/123"}},
		{"scheme-port mismatch on douyin", "douyin", &ParseRequest{URL: "https://www.douyin.com:80/video/7350000000000000001"}},
	}

	for _, tc := range blockedCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := reg.ParsePlatform(ctx, tc.platform, tc.req)
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Fatalf("ParsePlatform(%q) err = %v, want 400 BadRequest", tc.platform, err)
			}
		})
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("expected 0 parser calls for blocked ParsePlatform requests, got %d", got)
	}

	// Bare ID without URL (cp.URL == "") must pass through to the parser.
	resID, err := reg.ParsePlatform(ctx, "bili", &ParseRequest{URL: "av170001"})
	if err != nil || !strings.HasPrefix(resID.Media.Title, "bilibili|") {
		t.Fatalf("expected bare ID av170001 to pass pre-gate, got res=%+v err=%v", resID, err)
	}
	// Explicit ID without URL to pass pre-gate
	resExplicitID, err := reg.ParsePlatform(ctx, "douyin", &ParseRequest{ID: "7350000000000000001"})
	if err != nil || resExplicitID.Media.Title != "douyin|7350000000000000001|" {
		t.Fatalf("expected explicit ID without URL to pass pre-gate, got res=%+v err=%v", resExplicitID, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 parser calls for bare/explicit IDs, got %d", got)
	}
}

func TestRegistryMultiLinkAndSchemeLessBareURLRouting(t *testing.T) {
	var calls atomic.Int32
	var lastDetectedCount string

	newInspectStub := func(name string) *stubParser {
		return &stubParser{
			info: PlatformInfo{
				Name:    name,
				Label:   name,
				Domains: nil,
			},
			handler: func(ctx context.Context, req *ParseRequest) (*ParseResult, error) {
				calls.Add(1)
				lastDetectedCount = req.Param("detected_url_count", "")
				m := contract.NewMediaData()
				m.Title = name + "|" + req.URL + "|cnt=" + lastDetectedCount
				m.URL = "https://cdn.example.com/" + name + ".mp4"
				return NewMediaResult(m), nil
			},
		}
	}

	reg := New()
	reg.MustRegister(
		newInspectStub("douyin"),
		newInspectStub("xiaohongshu"),
		newInspectStub("bilibili"),
	)
	reg.RegisterAlias("rednote", "xiaohongshu")

	ctx := context.Background()

	// 1. Multi-URL copywriting: skips leading non-platform URL and dispatches to first valid platform URL while counting total platform URLs.
	resMulti, err := reg.ParseAuto(ctx, &ParseRequest{
		RawText: "先看活动说明 https://example.com/intro 再看笔记 https://www.xhslink.cn/a/FirstNote 和 https://www.rednote.com/explore/66112233445566778899aabb",
	})
	if err != nil {
		t.Fatalf("ParseAuto multi-URL failed: %v", err)
	}
	wantMultiTitle := "xiaohongshu|https://www.xhslink.cn/a/FirstNote|cnt=2"
	if resMulti.Media.Title != wantMultiTitle {
		t.Fatalf("ParseAuto multi-URL got %q, want %q", resMulti.Media.Title, wantMultiTitle)
	}

	// 2. Multi-URL copywriting where ALL HTTP(S) URLs are unsupported must still fail with 400 and 0 calls (even if bare text appears later).
	before := calls.Load()
	_, err = reg.ParseAuto(ctx, &ParseRequest{
		RawText: "https://example.com/one https://evil-rednote.org/explore/66112233445566778899aabb",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
		t.Fatalf("expected 400 BadRequest for all-foreign HTTP URLs, got %v", err)
	}
	if calls.Load() != before {
		t.Fatalf("expected 0 parser calls for foreign multi-URLs")
	}

	// 3. Scheme-less bare platform URLs in Detect / ParseAuto.
	resBareAuto, err := reg.ParseAuto(ctx, &ParseRequest{
		RawText: "小红书分享 xhslink.cn/o/BareAuto1 还有 www.rednote.com/explore/66112233445566778899aabb 复制打开",
	})
	if err != nil {
		t.Fatalf("ParseAuto bare URL failed: %v", err)
	}
	if resBareAuto.Media.Title != "xiaohongshu|https://xhslink.cn/o/BareAuto1|cnt=2" {
		t.Fatalf("unexpected ParseAuto bare result: %q", resBareAuto.Media.Title)
	}

	// 4. Spoofed bare domains & unsupported schemes must fail with 400 and 0 calls.
	before = calls.Load()
	for _, bad := range []string{
		"evil-xhslink.cn/o/abc",
		"sub.xhslink.cn/o/abc",
		"myrednote.com/explore/66112233445566778899aabb",
		"ftp://www.xiaohongshu.com/explore/66112233445566778899aabb",
	} {
		if _, err := reg.ParseAuto(ctx, &ParseRequest{RawText: bad}); !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Errorf("ParseAuto(%q) = %v, want 400", bad, err)
		}
		if _, err := reg.ParsePlatform(ctx, "xiaohongshu", &ParseRequest{RawText: bad}); !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
			t.Errorf("ParsePlatform(%q) = %v, want 400", bad, err)
		}
	}
	if calls.Load() != before {
		t.Fatalf("expected 0 parser calls for spoofed bare URLs, got %d", calls.Load()-before)
	}

	// 5. ParsePlatform with rednote alias: skips leading non-target URL to pick first valid xiaohongshu URL, and supports bare URLs.
	resPlatMulti, err := reg.ParsePlatform(ctx, "rednote", &ParseRequest{
		RawText: "参考 https://example.com/help 正文 https://m.rednote.com/explore/66112233445566778899aabb",
	})
	if err != nil || resPlatMulti.Media.Title != "xiaohongshu|https://m.rednote.com/explore/66112233445566778899aabb|cnt=1" {
		t.Fatalf("ParsePlatform multi-URL failed: res=%+v err=%v", resPlatMulti, err)
	}

	resPlatBare, err := reg.ParsePlatform(ctx, "rednote", &ParseRequest{
		RawText: "快看 www.rednote.com/explore/66112233445566778899aabb",
	})
	if err != nil || resPlatBare.Media.Title != "xiaohongshu|https://www.rednote.com/explore/66112233445566778899aabb|cnt=1" {
		t.Fatalf("ParsePlatform bare URL failed: res=%+v err=%v", resPlatBare, err)
	}
}
