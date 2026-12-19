package shareurl

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jiuhunwl/short_videos/internal/httpx"
)

// hostRewriteTransport routes real platform hostnames to a local httptest.Server
// while preserving the original Host and Scheme in headers for test assertions.
type hostRewriteTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (t *hostRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header.Set("X-Original-Host", req.URL.Host)
	clone.Header.Set("X-Original-Scheme", req.URL.Scheme)
	clone.URL.Scheme = t.target.Scheme
	clone.URL.Host = t.target.Host
	return t.base.RoundTrip(clone)
}

func newTestRewriteClient(t *testing.T, handler http.HandlerFunc) *httpx.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	hc := &http.Client{
		Transport: &hostRewriteTransport{
			target: target,
			base:   srv.Client().Transport,
		},
	}
	return httpx.NewTestClient(hc)
}

func TestAll13Platforms_RulesAndMatchPlatform(t *testing.T) {
	cases := []struct {
		name         string
		rawURL       string
		wantPlatform string
		wantHost     string
		wantIsShort  bool
		wantURL      string
	}{
		// douyinhome vs douyin auto-detection
		{
			name:         "douyinhome profile path",
			rawURL:       "http://www.douyin.com/user/MS4wLjABAAAA_mock_user_123",
			wantPlatform: "douyinhome",
			wantHost:     "www.douyin.com",
			wantIsShort:  false,
			wantURL:      "https://www.douyin.com/user/MS4wLjABAAAA_mock_user_123",
		},
		{
			name:         "douyinhome iesdouyin share user",
			rawURL:       "https://www.iesdouyin.com/share/user/MS4wLjABAAAA_mock_user_123",
			wantPlatform: "douyinhome",
			wantHost:     "www.iesdouyin.com",
			wantIsShort:  false,
			wantURL:      "https://www.iesdouyin.com/share/user/MS4wLjABAAAA_mock_user_123",
		},
		{
			name:         "douyin profile popup modal_id routes to douyin",
			rawURL:       "https://www.douyin.com/user/MS4wLjABAAAA_mock_user_123?modal_id=7350000000000000001",
			wantPlatform: "douyin",
			wantHost:     "www.douyin.com",
			wantIsShort:  false,
			wantURL:      "https://www.douyin.com/user/MS4wLjABAAAA_mock_user_123?modal_id=7350000000000000001",
		},
		{
			name:         "douyin short link",
			rawURL:       "http://v.douyin.com/iYabc_1-2/",
			wantPlatform: "douyin",
			wantHost:     "v.douyin.com",
			wantIsShort:  true,
			wantURL:      "https://v.douyin.com/iYabc_1-2/",
		},
		{
			name:         "douyin qingtao commercial share host",
			rawURL:       "https://qingtao.douyin.com/video/7709223194523094322?app=yumme&utm_source=copy_link",
			wantPlatform: "douyin",
			wantHost:     "qingtao.douyin.com",
			wantIsShort:  false,
			wantURL:      "https://qingtao.douyin.com/video/7709223194523094322?app=yumme&utm_source=copy_link",
		},
		// kuaishou
		{
			name:         "kuaishou short host",
			rawURL:       "https://v.kuaishou.com/abcDEF",
			wantPlatform: "kuaishou",
			wantHost:     "v.kuaishou.com",
			wantIsShort:  true,
			wantURL:      "https://v.kuaishou.com/abcDEF",
		},
		{
			name:         "kuaishou /f/ short path",
			rawURL:       "https://www.kuaishou.com/f/X-8aBcDeF",
			wantPlatform: "kuaishou",
			wantHost:     "www.kuaishou.com",
			wantIsShort:  true,
			wantURL:      "https://www.kuaishou.com/f/X-8aBcDeF",
		},
		{
			name:         "kuaishou canonical short-video",
			rawURL:       "https://www.kuaishou.com/short-video/3x9876543210987",
			wantPlatform: "kuaishou",
			wantHost:     "www.kuaishou.com",
			wantIsShort:  false,
			wantURL:      "https://www.kuaishou.com/short-video/3x9876543210987",
		},
		{
			name:         "kuaishou kwai and gifshow hosts",
			rawURL:       "http://www.gifshow.com/fw/photo/3x123",
			wantPlatform: "kuaishou",
			wantHost:     "www.gifshow.com",
			wantIsShort:  false,
			wantURL:      "https://www.gifshow.com/fw/photo/3x123",
		},
		// xiaohongshu
		{
			name:         "xiaohongshu explore",
			rawURL:       "https://www.xiaohongshu.com/explore/66112233445566778899aabb?xsec_token=abc",
			wantPlatform: "xiaohongshu",
			wantHost:     "www.xiaohongshu.com",
			wantIsShort:  false,
			wantURL:      "https://www.xiaohongshu.com/explore/66112233445566778899aabb?xsec_token=abc",
		},
		{
			name:         "xiaohongshu xhslink short",
			rawURL:       "http://xhslink.com/a/AbCdEf123",
			wantPlatform: "xiaohongshu",
			wantHost:     "xhslink.com",
			wantIsShort:  true,
			wantURL:      "https://xhslink.com/a/AbCdEf123",
		},
		{
			name:         "xiaohongshu xhs.com normalized to xhslink.com",
			rawURL:       "http://xhs.com/a/123?from=xhs.com&k=v",
			wantPlatform: "xiaohongshu",
			wantHost:     "xhslink.com",
			wantIsShort:  true,
			wantURL:      "https://xhslink.com/a/123?from=xhs.com&k=v",
		},
		// bilibili
		{
			name:         "bilibili web video",
			rawURL:       "https://www.bilibili.com/video/BV1xx411c7mD/?p=2",
			wantPlatform: "bilibili",
			wantHost:     "www.bilibili.com",
			wantIsShort:  false,
			wantURL:      "https://www.bilibili.com/video/BV1xx411c7mD/?p=2",
		},
		{
			name:         "bilibili b23.tv short",
			rawURL:       "https://b23.tv/AbCdEfG",
			wantPlatform: "bilibili",
			wantHost:     "b23.tv",
			wantIsShort:  true,
			wantURL:      "https://b23.tv/AbCdEfG",
		},
		{
			name:         "bilibili bili2233.cn short",
			rawURL:       "https://bili2233.cn/xyz123",
			wantPlatform: "bilibili",
			wantHost:     "bili2233.cn",
			wantIsShort:  true,
			wantURL:      "https://bili2233.cn/xyz123",
		},
		{
			name:         "bilibili bili.im short",
			rawURL:       "https://bili.im/short1",
			wantPlatform: "bilibili",
			wantHost:     "bili.im",
			wantIsShort:  true,
			wantURL:      "https://bili.im/short1",
		},
		// weibo
		{
			name:         "weibo tv show",
			rawURL:       "https://weibo.com/tv/show/1034:5028912345678901",
			wantPlatform: "weibo",
			wantHost:     "weibo.com",
			wantIsShort:  false,
			wantURL:      "https://weibo.com/tv/show/1034:5028912345678901",
		},
		{
			name:         "weibo t.cn short",
			rawURL:       "http://t.cn/A6xyz123",
			wantPlatform: "weibo",
			wantHost:     "t.cn",
			wantIsShort:  true,
			wantURL:      "https://t.cn/A6xyz123",
		},
		// toutiao
		{
			name:         "toutiao /is/ short path",
			rawURL:       "https://m.toutiao.com/is/i8x2abc/",
			wantPlatform: "toutiao",
			wantHost:     "m.toutiao.com",
			wantIsShort:  true,
			wantURL:      "https://m.toutiao.com/is/i8x2abc/",
		},
		{
			name:         "toutiao adshare short host",
			rawURL:       "https://adshare.toutiao.com/abc123",
			wantPlatform: "toutiao",
			wantHost:     "adshare.toutiao.com",
			wantIsShort:  true,
			wantURL:      "https://adshare.toutiao.com/abc123",
		},
		{
			name:         "toutiao ixigua canonical",
			rawURL:       "https://www.ixigua.com/7421234567890123456",
			wantPlatform: "toutiao",
			wantHost:     "www.ixigua.com",
			wantIsShort:  false,
			wantURL:      "https://www.ixigua.com/7421234567890123456",
		},
		// pipixia
		{
			name:         "pipixia /s/ short path",
			rawURL:       "https://h5.pipix.com/s/ppxShort/",
			wantPlatform: "pipixia",
			wantHost:     "h5.pipix.com",
			wantIsShort:  true,
			wantURL:      "https://h5.pipix.com/s/ppxShort/",
		},
		{
			name:         "pipixia canonical item",
			rawURL:       "https://h5.pipix.com/item/7330000000000000002",
			wantPlatform: "pipixia",
			wantHost:     "h5.pipix.com",
			wantIsShort:  false,
			wantURL:      "https://h5.pipix.com/item/7330000000000000002",
		},
		// pipigx
		{
			name:         "pipigx /s/ short path",
			rawURL:       "https://h5.pipigx.com/s/ppgx1",
			wantPlatform: "pipigx",
			wantHost:     "h5.pipigx.com",
			wantIsShort:  true,
			wantURL:      "https://h5.pipigx.com/s/ppgx1",
		},
		{
			name:         "pipigx ippzone post",
			rawURL:       "https://h5.ippzone.com/pp/post/12345678?pid=12345678",
			wantPlatform: "pipigx",
			wantHost:     "h5.ippzone.com",
			wantIsShort:  false,
			wantURL:      "https://h5.ippzone.com/pp/post/12345678?pid=12345678",
		},
		// zuiyou
		{
			name:         "zuiyou s.izuiyou.com short",
			rawURL:       "https://s.izuiyou.com/short1",
			wantPlatform: "zuiyou",
			wantHost:     "s.izuiyou.com",
			wantIsShort:  true,
			wantURL:      "https://s.izuiyou.com/short1",
		},
		{
			name:         "zuiyou /s/ short path",
			rawURL:       "https://h5.izuiyou.com/s/zyShort",
			wantPlatform: "zuiyou",
			wantHost:     "h5.izuiyou.com",
			wantIsShort:  true,
			wantURL:      "https://h5.izuiyou.com/s/zyShort",
		},
		{
			name:         "zuiyou share.xiaochuankeji.cn",
			rawURL:       "https://share.xiaochuankeji.cn/hybrid/share/post?pid=35791357",
			wantPlatform: "zuiyou",
			wantHost:     "share.xiaochuankeji.cn",
			wantIsShort:  false,
			wantURL:      "https://share.xiaochuankeji.cn/hybrid/share/post?pid=35791357",
		},
		// netease
		{
			name:         "netease fragment preserved",
			rawURL:       "http://music.163.com/#/song?id=1901371647&uct2=abc",
			wantPlatform: "netease",
			wantHost:     "music.163.com",
			wantIsShort:  false,
			wantURL:      "https://music.163.com/#/song?id=1901371647&uct2=abc",
		},
		{
			name:         "netease 163cn.tv short",
			rawURL:       "https://163cn.tv/abc123",
			wantPlatform: "netease",
			wantHost:     "163cn.tv",
			wantIsShort:  true,
			wantURL:      "https://163cn.tv/abc123",
		},
		// doubao
		{
			name:         "doubao thread",
			rawURL:       "https://www.doubao.com/thread/xfWrXeAkpf70HCdZq",
			wantPlatform: "doubao",
			wantHost:     "www.doubao.com",
			wantIsShort:  false,
			wantURL:      "https://www.doubao.com/thread/xfWrXeAkpf70HCdZq",
		},
		{
			name:         "doubao /s/ short path",
			rawURL:       "https://www.doubao.com/s/abc123",
			wantPlatform: "doubao",
			wantHost:     "www.doubao.com",
			wantIsShort:  true,
			wantURL:      "https://www.doubao.com/s/abc123",
		},
		// jimeng
		{
			name:         "jimeng short host",
			rawURL:       "https://v.jimeng.aiseet.atry.com/abcXYZ",
			wantPlatform: "jimeng",
			wantHost:     "v.jimeng.aiseet.atry.com",
			wantIsShort:  true,
			wantURL:      "https://v.jimeng.aiseet.atry.com/abcXYZ",
		},
		{
			name:         "jimeng /s/ short path",
			rawURL:       "https://jimeng.jianying.com/s/hop2",
			wantPlatform: "jimeng",
			wantHost:     "jimeng.jianying.com",
			wantIsShort:  true,
			wantURL:      "https://jimeng.jianying.com/s/hop2",
		},
		{
			name:         "jimeng canonical work",
			rawURL:       "https://jimeng.jianying.com/ai-tool/work/7401234567890123456",
			wantPlatform: "jimeng",
			wantHost:     "jimeng.jianying.com",
			wantIsShort:  false,
			wantURL:      "https://jimeng.jianying.com/ai-tool/work/7401234567890123456",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plat, ok := MatchPlatform(tc.rawURL)
			if !ok || plat != tc.wantPlatform {
				t.Fatalf("MatchPlatform(%q) = (%q, %v), want (%q, true)", tc.rawURL, plat, ok, tc.wantPlatform)
			}
			parsed, err := Parse(tc.rawURL)
			if err != nil {
				t.Fatalf("Parse(%q) unexpected error: %v", tc.rawURL, err)
			}
			if parsed.Platform != tc.wantPlatform || parsed.Host != tc.wantHost || parsed.IsShort != tc.wantIsShort || parsed.URL != tc.wantURL {
				t.Fatalf("Parse(%q) = %+v, want platform=%q host=%q isShort=%v url=%q",
					tc.rawURL, parsed, tc.wantPlatform, tc.wantHost, tc.wantIsShort, tc.wantURL)
			}
			// ParseForPlatform must match identically for the resolved platform.
			fp, err := ParseForPlatform(tc.rawURL, tc.wantPlatform)
			if err != nil {
				t.Fatalf("ParseForPlatform(%q, %q) unexpected error: %v", tc.rawURL, tc.wantPlatform, err)
			}
			if fp.URL != tc.wantURL || fp.IsShort != tc.wantIsShort {
				t.Fatalf("ParseForPlatform mismatch: got %+v", fp)
			}
		})
	}

	// Verify douyinhome and douyin can independently validate v.douyin.com short links.
	for _, plat := range []string{"douyinhome", "douyin"} {
		p, err := ParseForPlatform("https://v.douyin.com/iY_user-1/", plat)
		if err != nil {
			t.Fatalf("ParseForPlatform(v.douyin.com, %q) failed: %v", plat, err)
		}
		if p.Platform != plat || !p.IsShort {
			t.Fatalf("expected platform=%q isShort=true, got %+v", plat, p)
		}
	}
}

func TestRejectBareKeywordsWildcardsAndMediaCDNs(t *testing.T) {
	rejected := []string{
		// Bare keywords
		"https://bilibili/video/BV1xx411c7mD",
		"https://xhs/a/123",
		"https://kuaishou/short-video/3x123",
		"https://jimeng/ai-tool/work/123",
		"https://douyin/video/123",
		// Arbitrary subdomains / lookalike domains
		"https://evil.douyin.com/video/7350000000000000001",
		"https://douyin.com.evil.com/video/7350000000000000001",
		"https://sub.xhs.com/a/123",
		"https://myxhs.com/a/123",
		"https://evil.xiaohongshu.com/explore/66112233445566778899aabb",
		"https://evil.bilibili.com/video/BV1xx411c7mD",
		"https://api.bilibili.com/x/web-interface/view?bvid=BV1xx411c7mD",
		"https://evil.weibo.com/1001/abc",
		"https://evil.toutiao.com/video/123",
		"https://evil.jimeng.com/s/abc",
		"https://evil.doubao.com/thread/abc",
		// Media CDNs must never be accepted as share URLs
		"https://weibocdn.com/0001.mp4",
		"https://f.video.weibocdn.com/0001_1080p.mp4",
		"https://toutiaocdn.com/video.mp4",
		"https://v3-web.toutiaocdn.com/video.mp4",
		"https://v3-web.douyinvod.com/video.mp4",
		"https://sns-video-hw.xhscdn.com/video.mp4",
		"https://ci.xiaohongshu.com/simplekey3",
		"https://txmov2.a.kwimgs.com/upic/video.mp4",
		"https://file.ippzone.com/zyvd/99/00/11.mp4",
		"https://tbfile.izuiyou.com/img/2001.jpg",
	}

	for _, raw := range rejected {
		if plat, ok := MatchPlatform(raw); ok {
			t.Errorf("MatchPlatform(%q) unexpectedly matched %q", raw, plat)
		}
		if _, err := Parse(raw); !errors.Is(err, ErrUnsupportedHost) {
			t.Errorf("Parse(%q) err = %v, want ErrUnsupportedHost", raw, err)
		}
	}
}

func TestKuaishouRotatingSubdomainMappingAndBadPaths(t *testing.T) {
	// Valid rotating subdomains + valid /fw/photo/<id> paths map to v.m.chenzhongtech.com
	validCases := []struct {
		in   string
		want string
	}{
		{
			in:   "https://m.chenzhongtech.com/fw/photo/3x9876543210987?fid=123",
			want: "https://v.m.chenzhongtech.com/fw/photo/3x9876543210987?fid=123",
		},
		{
			in:   "http://c.m.chenzhongtech.com/fw/photo/3x_abc-123/?fid=456",
			want: "https://v.m.chenzhongtech.com/fw/photo/3x_abc-123/?fid=456",
		},
		{
			in:   "HTTPS://CDN-01.M.CHENZHONGTECH.COM/fw/photo/3x999",
			want: "https://v.m.chenzhongtech.com/fw/photo/3x999",
		},
	}

	for _, tc := range validCases {
		p, err := ParseForPlatform(tc.in, "kuaishou")
		if err != nil {
			t.Fatalf("ParseForPlatform(%q, kuaishou) failed: %v", tc.in, err)
		}
		if p.Host != "v.m.chenzhongtech.com" || p.URL != tc.want || p.IsShort {
			t.Fatalf("unexpected kuaishou normalized URL: got host=%q url=%q isShort=%v, want %q",
				p.Host, p.URL, p.IsShort, tc.want)
		}
	}

	// Bad paths and non-matching *.chenzhongtech.com hosts must be rejected
	badCases := []string{
		"https://c.m.chenzhongtech.com/admin/secret",
		"https://c.m.chenzhongtech.com/fw/photo/",
		"https://c.m.chenzhongtech.com/fw/photo/3x123/extra",
		"https://c.m.chenzhongtech.com/fw/photo/3x123%2f..%2fadmin",
		"https://m.chenzhongtech.com/short-video/3x123",
		"https://evil.chenzhongtech.com/fw/photo/3x123",
		"https://chenzhongtech.com/fw/photo/3x123",
		"https://a.b.m.chenzhongtech.com/fw/photo/3x123",
		"https://-bad.m.chenzhongtech.com/fw/photo/3x123",
	}
	for _, raw := range badCases {
		if _, err := ParseForPlatform(raw, "kuaishou"); !errors.Is(err, ErrUnsupportedHost) {
			t.Errorf("ParseForPlatform(%q, kuaishou) err = %v, want ErrUnsupportedHost", raw, err)
		}
	}
}

func TestXiaohongshuHostNormalizationPreservesQuery(t *testing.T) {
	p, err := ParseForPlatform("http://xhs.com/o/short99?from=xhs.com&z=1&a=2", "xiaohongshu")
	if err != nil {
		t.Fatalf("ParseForPlatform failed: %v", err)
	}
	want := "https://xhslink.com/o/short99?from=xhs.com&z=1&a=2"
	if p.URL != want || p.Host != "xhslink.com" || !p.IsShort {
		t.Fatalf("got url=%q host=%q isShort=%v, want %q", p.URL, p.Host, p.IsShort, want)
	}

	// Non-xhs.com host containing "xhs.com" in query must remain untouched
	untouched := "https://www.xiaohongshu.com/explore/66112233445566778899aabb?ref=myxhs.com"
	p2, err := ParseForPlatform(untouched, "xiaohongshu")
	if err != nil {
		t.Fatalf("ParseForPlatform untouched failed: %v", err)
	}
	if p2.URL != untouched || p2.IsShort {
		t.Fatalf("expected untouched %q, got %q (isShort=%v)", untouched, p2.URL, p2.IsShort)
	}
}

func TestNeteaseFragmentPreservationAndRequestURL(t *testing.T) {
	raw := "http://music.163.com/#/song?id=1901371647&userid=12"
	p, err := ParseForPlatform(raw, "netease")
	if err != nil {
		t.Fatalf("ParseForPlatform netease failed: %v", err)
	}
	wantFull := "https://music.163.com/#/song?id=1901371647&userid=12"
	wantReq := "https://music.163.com/"
	if p.URL != wantFull {
		t.Fatalf("URL = %q, want %q", p.URL, wantFull)
	}
	if p.RequestURL() != wantReq {
		t.Fatalf("RequestURL() = %q, want %q", p.RequestURL(), wantReq)
	}
	if p.Parsed.Fragment != "/song?id=1901371647&userid=12" {
		t.Fatalf("Fragment = %q, want /song?id=1901371647&userid=12", p.Parsed.Fragment)
	}
}

func TestURLPreValidationAndShortPathChecks(t *testing.T) {
	// Boundary length: exactly 8192 allowed, 8193 rejected.
	prefix := "https://www.douyin.com/video/7350000000000000001?pad="
	exact := prefix + strings.Repeat("a", MaxURLLength-len(prefix))
	if _, err := ParseForPlatform(exact, "douyin"); err != nil {
		t.Fatalf("expected exact %d-byte URL to pass, got %v", MaxURLLength, err)
	}
	if _, err := ParseForPlatform(exact+"a", "douyin"); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("expected %d-byte URL to fail with ErrInvalidURL, got %v", MaxURLLength+1, err)
	}

	// Valid explicit default ports normalize cleanly without port suffix.
	for _, raw := range []string{
		"http://www.douyin.com:80/video/7350000000000000001?a=1",
		"https://www.douyin.com:443/video/7350000000000000001?a=1",
	} {
		p, err := ParseForPlatform(raw, "douyin")
		if err != nil {
			t.Fatalf("ParseForPlatform(%q) failed: %v", raw, err)
		}
		if p.URL != "https://www.douyin.com/video/7350000000000000001?a=1" {
			t.Fatalf("unexpected normalized URL for %q: %q", raw, p.URL)
		}
	}

	// Invalid URLs rejected with ErrInvalidURL
	invalidURLs := []string{
		"",
		"ftp://www.douyin.com/video/123",
		"javascript:alert(1)",
		"https:www.douyin.com/video/123",
		"//www.douyin.com/video/123",
		"https://user:pass@www.douyin.com/video/123",
		"https://evil.com@www.douyin.com/video/123",
		"https://@www.douyin.com/video/123",
		"https://www.douyin.com/video/123\\evil",
		"https://evil.com\\@www.douyin.com/video/123",
		"https://www.douyin.com/video/123 ",
		" https://www.douyin.com/video/123",
		"https://www.douyin.com/video/123\t",
		"https://www.douyin.com/video/123\r\nX-Injected: 1",
		"https://www.douyin.com/video/123\x00",
		"https://www.douyin.com/video/123\x7f",
		"https://www.douyin.com:80/video/123",
		"http://www.douyin.com:443/video/123",
		"https://www.douyin.com:8443/video/123",
		"http://www.douyin.com:080/video/123",
		"https://www.douyin.com:/video/123",
		"https://www.douyin.com./video/123",
	}
	for _, raw := range invalidURLs {
		if _, err := ParseForPlatform(raw, "douyin"); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("ParseForPlatform(%q, douyin) err = %v, want ErrInvalidURL", raw, err)
		}
	}

	// Invalid short paths rejected with ErrInvalidShortPath
	invalidShort := []struct {
		platform string
		rawURL   string
	}{
		{"douyin", "https://v.douyin.com/"},
		{"douyin", "https://v.douyin.com"},
		{"douyin", "https://v.douyin.com/a/../b"},
		{"douyin", "https://v.douyin.com/%2e%2e/secret"},
		{"douyin", "https://v.douyin.com/abc.html"},
		{"douyin", "https://v.douyin.com//double"},
		{"kuaishou", "https://www.kuaishou.com/f/"},
		{"kuaishou", "https://www.kuaishou.com/f/../secret"},
		{"pipixia", "https://h5.pipix.com/s/"},
		{"toutiao", "https://m.toutiao.com/is/"},
	}
	for _, tc := range invalidShort {
		if _, err := ParseForPlatform(tc.rawURL, tc.platform); !errors.Is(err, ErrInvalidShortPath) {
			t.Errorf("ParseForPlatform(%q, %q) err = %v, want ErrInvalidShortPath", tc.rawURL, tc.platform, err)
		}
	}

	// Cross-platform mismatch returns ErrPlatformMismatch (not ErrUnsupportedHost)
	if _, err := ParseForPlatform("https://www.bilibili.com/video/BV1xx411c7mD", "douyin"); !errors.Is(err, ErrPlatformMismatch) {
		t.Errorf("expected ErrPlatformMismatch, got %v", err)
	}
	if _, err := ParseForPlatform("https://www.douyin.com/video/123", "unknown_plat"); !errors.Is(err, ErrPlatformMismatch) {
		t.Errorf("expected ErrPlatformMismatch for unknown platform, got %v", err)
	}
}

func TestAllowsCredentialsAndPlatformHosts(t *testing.T) {
	credCases := []struct {
		platform string
		rawURL   string
		want     bool
	}{
		// Kuaishou: strictly kuaishou.com / www.kuaishou.com / m.kuaishou.com over HTTPS
		{"kuaishou", "https://kuaishou.com/short-video/3x123", true},
		{"kuaishou", "https://www.kuaishou.com/short-video/3x123", true},
		{"kuaishou", "https://m.kuaishou.com/short-video/3x123", true},
		{"kuaishou", "http://www.kuaishou.com/short-video/3x123", false},
		{"kuaishou", "https://v.m.chenzhongtech.com/fw/photo/3x123", false},
		{"kuaishou", "https://m.chenzhongtech.com/fw/photo/3x123", false},
		{"kuaishou", "https://c.m.chenzhongtech.com/fw/photo/3x123", false},
		{"kuaishou", "https://v.kuaishou.com/abcDEF", false},
		{"kuaishou", "https://www.kwai.com/photo/3x123", false},
		{"kuaishou", "https://www.gifshow.com/photo/3x123", false},

		// Xiaohongshu: strictly xiaohongshu.com / www.xiaohongshu.com / m.xiaohongshu.com
		{"xiaohongshu", "https://xiaohongshu.com/explore/6611", true},
		{"xiaohongshu", "https://www.xiaohongshu.com/explore/6611", true},
		{"xiaohongshu", "https://m.xiaohongshu.com/explore/6611", true},
		{"xiaohongshu", "http://www.xiaohongshu.com/explore/6611", false},
		{"xiaohongshu", "https://xhslink.com/a/123", false},
		{"xiaohongshu", "https://www.xhslink.com/a/123", false},
		{"xiaohongshu", "https://xhslink.cn/a/123", false},
		{"xiaohongshu", "https://xhs.com/a/123", false},

		// Bilibili: main hosts + api.bilibili.com, never short hosts
		{"bilibili", "https://www.bilibili.com/video/BV1xx", true},
		{"bilibili", "https://api.bilibili.com/x/web-interface/view?bvid=BV1xx", true},
		{"bilibili", "https://b23.tv/abc", false},
		{"bilibili", "https://bili2233.cn/abc", false},
		{"bilibili", "https://bili.im/abc", false},

		// Douyin / DouyinHome: main hosts, never short or commercial host
		{"douyinhome", "https://www.douyin.com/aweme/v1/web/aweme/post/", true},
		{"douyinhome", "https://v.douyin.com/iY_user-1/", false},
		{"douyin", "https://www.iesdouyin.com/share/video/123", true},
		{"douyin", "https://v.douyin.com/abc", false},
		{"douyin", "https://qingtao.douyin.com/video/123", false},

		// Weibo / Toutiao / NetEase / Doubao / Jimeng
		{"weibo", "https://weibo.com/tv/api/component", true},
		{"weibo", "https://t.cn/A6xyz123", false},
		{"weibo", "https://f.video.weibocdn.com/1.mp4", false},
		{"toutiao", "https://www.toutiao.com/video/123", true},
		{"toutiao", "https://adshare.toutiao.com/abc", false},
		{"netease", "https://interface3.music.163.com/eapi/song/enhance/player/url/v1", true},
		{"netease", "https://163cn.tv/abc123", false},
		{"doubao", "https://api-normal.doubao.com/alice/resource/get_video_model", true},
		{"jimeng", "https://jimeng.jianying.com/mweb/v1/get_item_info", true},
		{"jimeng", "https://v.jimeng.aiseet.atry.com/abc", false},

		// Malformed URL or unknown platform always false
		{"kuaishou", "https://user:pass@www.kuaishou.com/short-video/3x123", false},
		{"unknown", "https://www.douyin.com/video/123", false},
	}

	for _, tc := range credCases {
		if got := AllowsCredentials(tc.platform, tc.rawURL); got != tc.want {
			t.Errorf("AllowsCredentials(%q, %q) = %v, want %v", tc.platform, tc.rawURL, got, tc.want)
		}
	}

	// Verify PlatformHosts returns exact allowlist copies with no bare keywords or media CDNs
	allPlatforms := []string{
		"douyin", "douyinhome", "kuaishou", "xiaohongshu", "bilibili",
		"weibo", "toutiao", "pipixia", "pipigx", "zuiyou", "netease", "doubao", "jimeng",
	}
	for _, plat := range allPlatforms {
		if !HasPlatform(plat) || !HasPlatform(" "+strings.ToUpper(plat)+" ") {
			t.Fatalf("HasPlatform(%q) expected true", plat)
		}
		hosts := PlatformHosts(plat)
		if len(hosts) == 0 {
			t.Fatalf("PlatformHosts(%q) returned empty", plat)
		}
		for _, h := range hosts {
			if !strings.Contains(h, ".") {
				t.Errorf("PlatformHosts(%q) contains bare keyword %q", plat, h)
			}
			if strings.Contains(h, "weibocdn.com") || strings.Contains(h, "toutiaocdn.com") {
				t.Errorf("PlatformHosts(%q) contains media CDN %q", plat, h)
			}
		}
		// Mutating returned slice must not affect internal rules
		origFirst := hosts[0]
		hosts[0] = "mutated.evil.com"
		again := PlatformHosts(plat)
		if again[0] != origFirst {
			t.Fatalf("PlatformHosts(%q) leaked internal slice reference", plat)
		}
	}
	if PlatformHosts("does_not_exist") != nil {
		t.Error("expected nil PlatformHosts for unknown platform")
	}
	for _, unknown := range []string{"", "   ", "does_not_exist", "xhs", "dy", "bili", "panicker"} {
		if HasPlatform(unknown) {
			t.Errorf("HasPlatform(%q) = true, want false", unknown)
		}
	}
	if !slices.Contains(PlatformHosts("bilibili"), "b23.tv") || slices.Contains(PlatformHosts("bilibili"), "api.bilibili.com") {
		t.Errorf("unexpected bilibili PlatformHosts: %v", PlatformHosts("bilibili"))
	}
}

func TestResolve_ZeroNetworkForNonShortAndInvalidInputs(t *testing.T) {
	var hits atomic.Int32
	client := newTestRewriteClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})

	// 1. Non-short URL returns normalized HTTPS URL immediately with 0 hops and 0 HTTP calls.
	res, err := Resolve(context.Background(), client, "http://music.163.com/#/song?id=1901371647", "netease", ResolveOptions{})
	if err != nil {
		t.Fatalf("Resolve non-short netease failed: %v", err)
	}
	if res.Hops != 0 || res.FinalURL != "https://music.163.com/#/song?id=1901371647" || res.Parsed.RequestURL() != "https://music.163.com/" {
		t.Fatalf("unexpected non-short result: %+v", res)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 network calls for non-short URL, got %d", hits.Load())
	}

	// 2. Unknown domain, platform mismatch, and bad short path all fail with 0 network calls.
	errCases := []struct {
		raw      string
		platform string
		wantErr  error
	}{
		{"https://evil.example.com/short", "douyin", ErrUnsupportedHost},
		{"https://b23.tv/AbCdEfG", "douyin", ErrPlatformMismatch},
		{"https://v.douyin.com/a/../b", "douyin", ErrInvalidShortPath},
		{"https://user:pass@v.douyin.com/abc", "douyin", ErrInvalidURL},
	}
	for _, tc := range errCases {
		_, err := Resolve(context.Background(), client, tc.raw, tc.platform, ResolveOptions{})
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("Resolve(%q, %q) err = %v, want %v", tc.raw, tc.platform, err, tc.wantErr)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 network calls for rejected URLs, got %d", hits.Load())
	}
}

func TestResolve_SamePlatformMultiHopAndAll3xxStatuses(t *testing.T) {
	// 1. Multi-hop Jimeng expansion: 307 (absolute) -> 302 (relative) + NetEase fragment preservation on redirect
	client := newTestRewriteClient(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		if r.Method != http.MethodGet {
			t.Errorf("expected GET, got %s", r.Method)
		}
		switch {
		case origHost == "v.jimeng.aiseet.atry.com" && r.URL.Path == "/abcXYZ":
			w.Header().Set("Location", "https://jimeng.jianying.com/s/hop2")
			w.WriteHeader(http.StatusTemporaryRedirect) // 307
		case origHost == "jimeng.jianying.com" && r.URL.Path == "/s/hop2":
			w.Header().Set("Location", "/ai-tool/work-detail?item_id=7401234567890123456")
			w.WriteHeader(http.StatusFound) // 302
		case origHost == "163cn.tv" && r.URL.Path == "/song1":
			w.Header().Set("Location", "http://music.163.com/#/song?id=1901371647")
			w.WriteHeader(http.StatusMovedPermanently) // 301
		case origHost == "v.douyin.com" && r.URL.Path == "/status303":
			w.Header().Set("Location", "https://v.douyin.com/status308")
			w.WriteHeader(http.StatusSeeOther) // 303
		case origHost == "v.douyin.com" && r.URL.Path == "/status308":
			// Also return >4 KiB body to ensure bounded drain does not error
			w.Header().Set("Location", "https://www.douyin.com/user/MS4wLjABAAAA_home_user")
			w.WriteHeader(http.StatusPermanentRedirect) // 308
			_, _ = w.Write(bytes.Repeat([]byte("X"), 16<<10))
		default:
			t.Fatalf("unexpected request: %s %s", origHost, r.URL.String())
		}
	})

	// Jimeng 2-hop
	jmRes, err := Resolve(context.Background(), client, "https://v.jimeng.aiseet.atry.com/abcXYZ", "jimeng", ResolveOptions{})
	if err != nil {
		t.Fatalf("jimeng multi-hop failed: %v", err)
	}
	wantJM := "https://jimeng.jianying.com/ai-tool/work-detail?item_id=7401234567890123456"
	if jmRes.FinalURL != wantJM || jmRes.Hops != 2 {
		t.Fatalf("jimeng result = %+v, want url=%q hops=2", jmRes, wantJM)
	}

	// NetEase 301 preserving #fragment and upgrading http -> https
	neRes, err := Resolve(context.Background(), client, "https://163cn.tv/song1", "netease", ResolveOptions{})
	if err != nil {
		t.Fatalf("netease redirect failed: %v", err)
	}
	wantNE := "https://music.163.com/#/song?id=1901371647"
	if neRes.FinalURL != wantNE || neRes.Hops != 1 {
		t.Fatalf("netease result = %+v, want url=%q hops=1", neRes, wantNE)
	}

	// DouyinHome 2-hop via 303 + 308 with oversized redirect body
	dyRes, err := Resolve(context.Background(), client, "https://v.douyin.com/status303", "douyinhome", ResolveOptions{})
	if err != nil {
		t.Fatalf("douyinhome 303+308 failed: %v", err)
	}
	if dyRes.FinalURL != "https://www.douyin.com/user/MS4wLjABAAAA_home_user" || dyRes.Hops != 2 {
		t.Fatalf("douyinhome result = %+v", dyRes)
	}
}

func TestResolve_StopWhenAndUnwrapRedirect(t *testing.T) {
	var hop2Called atomic.Bool
	client := newTestRewriteClient(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case origHost == "b23.tv" && r.URL.Path == "/short1":
			w.Header().Set("Location", "https://b23.tv/BV1xx411c7mD?p=2")
			w.WriteHeader(http.StatusFound)
		case origHost == "b23.tv" && r.URL.Path == "/BV1xx411c7mD":
			hop2Called.Store(true)
			w.WriteHeader(http.StatusInternalServerError)
		case origHost == "xhslink.com" && r.URL.Path == "/a/login_ok":
			target := url.QueryEscape("https://www.xiaohongshu.com/explore/66112233445566778899aabb?xsec_token=tok1")
			w.Header().Set("Location", "https://www.xiaohongshu.com/login?redirectPath="+target)
			w.WriteHeader(http.StatusFound)
		case origHost == "xhslink.com" && r.URL.Path == "/a/login_evil":
			target := url.QueryEscape("https://evil.example.com/phish")
			w.Header().Set("Location", "https://www.xiaohongshu.com/login?redirectPath="+target)
			w.WriteHeader(http.StatusFound)
		case origHost == "xhslink.com" && r.URL.Path == "/a/login_cross":
			target := url.QueryEscape("https://www.douyin.com/video/7350000000000000001")
			w.Header().Set("Location", "https://www.xiaohongshu.com/login?redirectPath="+target)
			w.WriteHeader(http.StatusFound)
		default:
			t.Fatalf("unexpected request: %s %s", origHost, r.URL.String())
		}
	})

	// 1. StopWhen stops mid-chain even when next URL is still a short host
	biliRes, err := Resolve(context.Background(), client, "https://b23.tv/short1", "bilibili", ResolveOptions{
		StopWhen: func(u *url.URL) bool {
			return strings.Contains(u.Path, "BV1")
		},
	})
	if err != nil {
		t.Fatalf("StopWhen Resolve failed: %v", err)
	}
	if biliRes.FinalURL != "https://b23.tv/BV1xx411c7mD?p=2" || biliRes.Hops != 1 || hop2Called.Load() {
		t.Fatalf("expected immediate stop at hop 1, got res=%+v hop2Called=%v", biliRes, hop2Called.Load())
	}

	unwrapLogin := func(u *url.URL) (string, bool) {
		if rp := strings.TrimSpace(u.Query().Get("redirectPath")); rp != "" {
			return rp, true
		}
		return "", false
	}

	// 2. UnwrapRedirect accepts valid same-platform unwrapped URL (via xhs.com normalized input!)
	xhsRes, err := Resolve(context.Background(), client, "http://xhs.com/a/login_ok", "xiaohongshu", ResolveOptions{
		UnwrapRedirect: unwrapLogin,
	})
	if err != nil {
		t.Fatalf("UnwrapRedirect valid case failed: %v", err)
	}
	wantXHS := "https://www.xiaohongshu.com/explore/66112233445566778899aabb?xsec_token=tok1"
	if xhsRes.FinalURL != wantXHS || xhsRes.Hops != 1 {
		t.Fatalf("unexpected unwrapped result: %+v", xhsRes)
	}

	// 3. UnwrapRedirect MUST reject external host inside redirectPath
	if _, err := Resolve(context.Background(), client, "https://xhslink.com/a/login_evil", "xiaohongshu", ResolveOptions{
		UnwrapRedirect: unwrapLogin,
	}); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("expected ErrUnsupportedHost for evil unwrapped URL, got %v", err)
	}

	// 4. UnwrapRedirect MUST reject cross-platform host inside redirectPath
	if _, err := Resolve(context.Background(), client, "https://xhslink.com/a/login_cross", "xiaohongshu", ResolveOptions{
		UnwrapRedirect: unwrapLogin,
	}); !errors.Is(err, ErrPlatformMismatch) {
		t.Fatalf("expected ErrPlatformMismatch for cross-platform unwrapped URL, got %v", err)
	}
}

func TestResolve_SecurityGuardrails(t *testing.T) {
	var tooManyCalls atomic.Int32
	client := newTestRewriteClient(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch origHost + r.URL.Path {
		case "v.douyin.com/ext":
			w.Header().Set("Location", "https://evil.example.com/steal")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/cross":
			w.Header().Set("Location", "https://www.bilibili.com/video/BV1xx411c7mD")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/loop1":
			w.Header().Set("Location", "https://v.douyin.com/loop2")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/loop2":
			w.Header().Set("Location", "https://v.douyin.com/loop1")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/fragloop":
			w.Header().Set("Location", "https://v.douyin.com/fragloop#changed")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/multiloc":
			w.Header().Add("Location", "https://www.douyin.com/video/1")
			w.Header().Add("Location", "https://www.douyin.com/video/2")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/fake200":
			w.Header().Set("Location", "https://www.douyin.com/video/7350000000000000001")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>not a redirect</html>"))
		case "v.douyin.com/notmod304":
			w.Header().Set("Location", "https://www.douyin.com/video/7350000000000000001")
			w.WriteHeader(http.StatusNotModified)
		case "v.douyin.com/noloc":
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/hop1":
			tooManyCalls.Add(1)
			w.Header().Set("Location", "https://v.douyin.com/hop2")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/hop2":
			tooManyCalls.Add(1)
			w.Header().Set("Location", "https://v.douyin.com/hop3")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/hop3":
			tooManyCalls.Add(1)
			w.Header().Set("Location", "https://v.douyin.com/hop4")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/hop4":
			tooManyCalls.Add(1)
			w.Header().Set("Location", "https://www.douyin.com/video/7350000000000000001")
			w.WriteHeader(http.StatusFound)
		case "v.douyin.com/slow":
			select {
			case <-time.After(300 * time.Millisecond):
				w.Header().Set("Location", "https://www.douyin.com/video/7350000000000000001")
				w.WriteHeader(http.StatusFound)
			case <-r.Context().Done():
			}
		default:
			t.Fatalf("unexpected request: %s%s", origHost, r.URL.Path)
		}
	})

	t.Run("external redirect blocked", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/ext", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrUnsupportedHost) {
			t.Fatalf("got err=%v, want ErrUnsupportedHost", err)
		}
	})

	t.Run("cross-platform redirect blocked", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/cross", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrPlatformMismatch) {
			t.Fatalf("got err=%v, want ErrPlatformMismatch", err)
		}
	})

	t.Run("redirect loop blocked", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/loop1", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrRedirectLoop) {
			t.Fatalf("got err=%v, want ErrRedirectLoop", err)
		}
	})

	t.Run("fragment-mutating loop blocked via RequestURL dedup", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/fragloop#init", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrRedirectLoop) {
			t.Fatalf("got err=%v, want ErrRedirectLoop", err)
		}
	})

	t.Run("multiple Location headers blocked", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/multiloc", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrMultipleLocations) {
			t.Fatalf("got err=%v, want ErrMultipleLocations", err)
		}
	})

	t.Run("200 with fake Location blocked", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/fake200", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrNotRedirect) {
			t.Fatalf("got err=%v, want ErrNotRedirect", err)
		}
	})

	t.Run("304 with Location blocked", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/notmod304", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrNotRedirect) {
			t.Fatalf("got err=%v, want ErrNotRedirect", err)
		}
	})

	t.Run("302 missing Location blocked", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/noloc", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrNotRedirect) {
			t.Fatalf("got err=%v, want ErrNotRedirect", err)
		}
	})

	t.Run("exceeds default MaxHops=3 blocked", func(t *testing.T) {
		tooManyCalls.Store(0)
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/hop1", "douyin", ResolveOptions{})
		if !errors.Is(err, ErrTooManyHops) {
			t.Fatalf("got err=%v, want ErrTooManyHops", err)
		}
		if got := tooManyCalls.Load(); got != DefaultMaxHops {
			t.Fatalf("expected exactly %d hops attempted, got %d", DefaultMaxHops, got)
		}
	})

	t.Run("timeout budget enforced", func(t *testing.T) {
		_, err := Resolve(context.Background(), client, "https://v.douyin.com/slow", "douyin", ResolveOptions{
			Timeout: 60 * time.Millisecond,
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got err=%v, want context.DeadlineExceeded", err)
		}
	})
}

func TestResolve_CollectsAnonymousSessionCookiesWithoutSendingCookies(t *testing.T) {
	var sawOutgoingCookie atomic.Bool
	client := newTestRewriteClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			sawOutgoingCookie.Store(true)
			t.Errorf("unexpected outbound Cookie header on %s%s: %q",
				r.Header.Get("X-Original-Host"), r.URL.Path, r.Header.Get("Cookie"))
		}
		origHost := r.Header.Get("X-Original-Host")
		switch origHost + r.URL.Path {
		case "v.kuaishou.com/short1":
			http.SetCookie(w, &http.Cookie{Name: "didv", Value: "1735660800000", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "did", Value: "web_old", Path: "/"})
			w.Header().Set("Location", "https://www.kuaishou.com/f/hop2")
			w.WriteHeader(http.StatusFound)
		case "www.kuaishou.com/f/hop2":
			http.SetCookie(w, &http.Cookie{Name: "did", Value: "web_new", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "client_key", Value: "anon_1", Path: "/"})
			w.Header().Set("Location", "https://c.m.chenzhongtech.com/fw/photo/3xvideo1080p?fid=123")
			w.WriteHeader(http.StatusFound)
		default:
			t.Fatalf("unexpected request: %s%s", origHost, r.URL.Path)
		}
	})

	res, err := Resolve(context.Background(), client, "https://v.kuaishou.com/short1", "kuaishou", ResolveOptions{
		UserAgent:             httpx.MobileUA,
		Accept:                "text/html,*/*;q=0.8",
		AcceptLanguage:        "zh-CN,zh;q=0.9",
		CollectSessionCookies: true,
	})
	if err != nil {
		t.Fatalf("Resolve kuaishou failed: %v", err)
	}
	if sawOutgoingCookie.Load() {
		t.Fatal("Resolve must NEVER send Cookie headers during short-link expansion")
	}
	wantFinal := "https://v.m.chenzhongtech.com/fw/photo/3xvideo1080p?fid=123"
	if res.FinalURL != wantFinal || res.Hops != 2 {
		t.Fatalf("got final=%q hops=%d, want %q / 2", res.FinalURL, res.Hops, wantFinal)
	}
	wantCookieStr := "client_key=anon_1; did=web_new; didv=1735660800000"
	if got := res.FormatSessionCookies(); got != wantCookieStr {
		t.Fatalf("FormatSessionCookies() = %q, want %q", got, wantCookieStr)
	}

	// Verify CollectSessionCookies=false leaves SessionCookies nil/empty
	resNoCookie, err := Resolve(context.Background(), client, "https://v.kuaishou.com/short1", "kuaishou", ResolveOptions{
		CollectSessionCookies: false,
	})
	if err != nil {
		t.Fatalf("Resolve without cookie collection failed: %v", err)
	}
	if len(resNoCookie.SessionCookies) != 0 || resNoCookie.FormatSessionCookies() != "" {
		t.Fatalf("expected empty session cookies when disabled, got %+v", resNoCookie.SessionCookies)
	}
}

func TestRedNoteXhslinkCnAndCrossTLDCredentialScope(t *testing.T) {
	// 1. rednote.com / www.rednote.com / m.rednote.com and www.xhslink.cn routing
	domainCases := []struct {
		raw       string
		wantHost  string
		wantShort bool
		wantURL   string
	}{
		{
			raw:       "http://rednote.com/explore/66112233445566778899aabb?xsec_token=tok",
			wantHost:  "rednote.com",
			wantShort: false,
			wantURL:   "https://rednote.com/explore/66112233445566778899aabb?xsec_token=tok",
		},
		{
			raw:       "https://www.rednote.com/explore/66112233445566778899aabb",
			wantHost:  "www.rednote.com",
			wantShort: false,
			wantURL:   "https://www.rednote.com/explore/66112233445566778899aabb",
		},
		{
			raw:       "https://m.rednote.com/discovery/item/66112233445566778899aabb",
			wantHost:  "m.rednote.com",
			wantShort: false,
			wantURL:   "https://m.rednote.com/discovery/item/66112233445566778899aabb",
		},
		{
			raw:       "http://www.xhslink.cn/o/AbCd123",
			wantHost:  "www.xhslink.cn",
			wantShort: true,
			wantURL:   "https://www.xhslink.cn/o/AbCd123",
		},
	}

	for _, tc := range domainCases {
		p, err := Parse(tc.raw)
		if err != nil {
			t.Fatalf("Parse(%q) failed: %v", tc.raw, err)
		}
		if p.Platform != "xiaohongshu" || p.Host != tc.wantHost || p.IsShort != tc.wantShort || p.URL != tc.wantURL {
			t.Fatalf("Parse(%q) = %+v, want xiaohongshu host=%q short=%v url=%q", tc.raw, p, tc.wantHost, tc.wantShort, tc.wantURL)
		}
	}

	// 2. Cross-TLD credential isolation: AllowsCredentials MUST stay false for rednote.com (preventing XIAOHONGSHU_COOKIE leak),
	// while IsContentHost is true and CredentialScope separates "xiaohongshu.com" from "rednote.com".
	scopeCases := []struct {
		raw             string
		wantAllowsCreds bool
		wantContentHost bool
		wantScope       string
	}{
		{"https://www.xiaohongshu.com/explore/6611", true, true, "xiaohongshu.com"},
		{"https://xiaohongshu.com/explore/6611", true, true, "xiaohongshu.com"},
		{"https://m.xiaohongshu.com/explore/6611", true, true, "xiaohongshu.com"},
		{"http://www.xiaohongshu.com/explore/6611", false, false, ""},
		{"https://www.rednote.com/explore/6611", false, true, "rednote.com"},
		{"https://rednote.com/explore/6611", false, true, "rednote.com"},
		{"https://m.rednote.com/explore/6611", false, true, "rednote.com"},
		{"http://www.rednote.com/explore/6611", false, false, ""},
		{"https://xhslink.cn/o/abc", false, false, ""},
		{"https://www.xhslink.cn/a/abc", false, false, ""},
		{"https://xhslink.com/a/abc", false, false, ""},
		{"https://xhs.com/a/abc", false, false, ""},
	}

	for _, tc := range scopeCases {
		if got := AllowsCredentials("xiaohongshu", tc.raw); got != tc.wantAllowsCreds {
			t.Errorf("AllowsCredentials(xiaohongshu, %q) = %v, want %v", tc.raw, got, tc.wantAllowsCreds)
		}
		if got := IsContentHost("xiaohongshu", tc.raw); got != tc.wantContentHost {
			t.Errorf("IsContentHost(xiaohongshu, %q) = %v, want %v", tc.raw, got, tc.wantContentHost)
		}
		if got := CredentialScope("xiaohongshu", tc.raw); got != tc.wantScope {
			t.Errorf("CredentialScope(xiaohongshu, %q) = %q, want %q", tc.raw, got, tc.wantScope)
		}
	}
}

func TestExtractBareURLAndExtractAllBareURLs(t *testing.T) {
	// 1. Valid scheme-less bare URLs across platforms
	text := "1) 😆小红书分享 xhslink.cn/o/Abc_123，复制打开！\n" +
		"2) 国际版 (www.rednote.com/explore/66112233445566778899aabb?xsec_token=tok1).\n" +
		"3) 已带协议不重复提取 https://www.xhslink.cn/a/WithScheme?ref=xhslink.cn/o/innerIgnored\n" +
		"4) 重复裸链 xhslink.cn/o/Abc_123\n" +
		"5) 网易云 music.163.com/#/song?id=1901371647\n" +
		"6) 归一化短链 xhs.com/a/ShortXhs"

	first, ok := ExtractBareURL(text, "")
	if !ok || first == nil {
		t.Fatal("ExtractBareURL expected match")
	}
	if first.Platform != "xiaohongshu" || first.Raw != "xhslink.cn/o/Abc_123" || first.URL != "https://xhslink.cn/o/Abc_123" || !first.IsShort {
		t.Fatalf("unexpected first bare URL: %+v", first)
	}

	all := ExtractAllBareURLs(text, "")
	wantURLs := []string{
		"https://xhslink.cn/o/Abc_123",
		"https://www.rednote.com/explore/66112233445566778899aabb?xsec_token=tok1",
		"https://music.163.com/#/song?id=1901371647",
		"https://xhslink.com/a/ShortXhs",
	}
	if len(all) != len(wantURLs) {
		t.Fatalf("ExtractAllBareURLs count = %d, want %d (%+v)", len(all), len(wantURLs), all)
	}
	for i, want := range wantURLs {
		if all[i].URL != want {
			t.Errorf("all[%d].URL = %q, want %q", i, all[i].URL, want)
		}
	}
	if all[3].Raw != "xhs.com/a/ShortXhs" {
		t.Errorf("expected normalized xhs.com to preserve Raw=%q, got %q", "xhs.com/a/ShortXhs", all[3].Raw)
	}

	// 2. Platform-filtered bare URL extraction
	neOnly, ok := ExtractBareURL(text, "netease")
	if !ok || neOnly.URL != "https://music.163.com/#/song?id=1901371647" {
		t.Fatalf("ExtractBareURL(netease) = %+v, ok=%v", neOnly, ok)
	}

	// 3. Hostile / non-bare inputs MUST NOT be laundered into valid platform URLs
	rejected := []string{
		"evil.xhslink.cn/o/abc",
		"evil-xhslink.cn/o/abc",
		"my_xhslink.cn/o/abc",
		"myxhs.com/a/123",
		"evil.rednote.com/explore/66112233445566778899aabb",
		"ftp://www.douyin.com/video/7350000000000000001",
		"javascript:www.xiaohongshu.com/explore/6611",
		"https:www.douyin.com/video/7350000000000000001",
		"//www.douyin.com/video/7350000000000000001",
		"user:pass@xhslink.cn/o/abc",
		"evil.com/xhslink.cn/o/abc",
		"来自 xiaohongshu.com 和 rednote.com/ 的文本",
		"xhslink.cn/a/../secret",
		"www.xiaohongshu.com:8443/explore/66112233445566778899aabb",
	}
	for _, bad := range rejected {
		if got, found := ExtractBareURL(bad, ""); found {
			t.Errorf("ExtractBareURL(%q) unexpectedly matched %+v", bad, got)
		}
	}
}
