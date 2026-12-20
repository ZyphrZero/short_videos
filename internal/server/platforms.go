package server

import (
	"github.com/jiuhunwl/short_videos/internal/httpx"
	"github.com/jiuhunwl/short_videos/internal/platforms/bilibili"
	"github.com/jiuhunwl/short_videos/internal/platforms/doubao"
	"github.com/jiuhunwl/short_videos/internal/platforms/douyin"
	"github.com/jiuhunwl/short_videos/internal/platforms/douyinhome"
	"github.com/jiuhunwl/short_videos/internal/platforms/jimeng"
	"github.com/jiuhunwl/short_videos/internal/platforms/kuaishou"
	"github.com/jiuhunwl/short_videos/internal/platforms/netease"
	"github.com/jiuhunwl/short_videos/internal/platforms/pipigx"
	"github.com/jiuhunwl/short_videos/internal/platforms/pipixia"
	"github.com/jiuhunwl/short_videos/internal/platforms/toutiao"
	"github.com/jiuhunwl/short_videos/internal/platforms/weibo"
	"github.com/jiuhunwl/short_videos/internal/platforms/xiaohongshu"
	"github.com/jiuhunwl/short_videos/internal/platforms/zuiyou"
	"github.com/jiuhunwl/short_videos/internal/registry"
)

// RegistryOptions configures optional stateful capabilities (such as Xiaohongshu and Douyin Web QR login
// and local session persistence) for built-in platform parsers.
type RegistryOptions struct {
	EnableXHSBrowserAuth    bool
	XHSSessionDir           string
	XHSBrowserBin           string
	XHSBrowserProxy         string
	EnableDouyinBrowserAuth bool
	DouyinSessionDir        string
	DouyinBrowserBin        string
	DouyinBrowserProxy      string
}

// NewDefaultRegistry constructs a hermetic Registry pre-populated with all 13 platform parsers and common aliases.
// Note: douyinhome is registered before douyin so its Matcher captures user profile URLs first.
func NewDefaultRegistry(client *httpx.Client) *registry.Registry {
	return NewDefaultRegistryWithOptions(client, RegistryOptions{})
}

// NewDefaultRegistryWithOptions constructs a Registry pre-populated with all 13 platform parsers and custom options.
func NewDefaultRegistryWithOptions(client *httpx.Client, opts RegistryOptions) *registry.Registry {
	if client == nil {
		client = httpx.NewDefaultClient()
	}

	dyParser := douyin.NewWithOptions(douyin.Options{
		Client:            client,
		EnableBrowserAuth: opts.EnableDouyinBrowserAuth,
		SessionDir:        opts.DouyinSessionDir,
		BrowserBin:        opts.DouyinBrowserBin,
		BrowserProxy:      opts.DouyinBrowserProxy,
	})

	reg := registry.New()
	reg.MustRegister(
		douyinhome.NewWithOptions(douyinhome.Options{
			Client:            client,
			SessionStore:      dyParser.SessionStore(),
			EnableBrowserAuth: opts.EnableDouyinBrowserAuth,
			BrowserBin:        opts.DouyinBrowserBin,
			BrowserProxy:      opts.DouyinBrowserProxy,
		}),
		dyParser,
		kuaishou.New(client),
		xiaohongshu.NewWithOptions(xiaohongshu.Options{
			Client:            client,
			EnableBrowserAuth: opts.EnableXHSBrowserAuth,
			SessionDir:        opts.XHSSessionDir,
			BrowserBin:        opts.XHSBrowserBin,
			BrowserProxy:      opts.XHSBrowserProxy,
		}),
		bilibili.New(client),
		weibo.New(client),
		toutiao.New(client),
		pipixia.New(client),
		pipigx.New(client),
		zuiyou.New(client),
		netease.New(client),
		doubao.New(client),
		jimeng.New(client),
	)

	// Register friendly platform aliases for /api/v1/parse/{platform}
	aliases := map[string]string{
		"douyin-home":   "douyinhome",
		"dyzy":          "douyinhome",
		"dy":            "douyin",
		"iesdouyin":     "douyin",
		"ks":            "kuaishou",
		"ksjx":          "kuaishou",
		"xhs":           "xiaohongshu",
		"xhsjx":         "xiaohongshu",
		"rednote":       "xiaohongshu",
		"bili":          "bilibili",
		"b23":           "bilibili",
		"bili2233":      "bilibili",
		"weibo_v":       "weibo",
		"wb":            "weibo",
		"ppxia":         "pipixia",
		"ppx":           "pipixia",
		"ippzone":       "pipigx",
		"izuiyou":       "zuiyou",
		"wyy":           "netease",
		"music163":      "netease",
		"doubao-video":  "doubao",
		"doubao-duihua": "doubao",
		"jimengai":      "jimeng",
		"dreamina":      "jimeng",
	}
	for alias, canonical := range aliases {
		reg.RegisterAlias(alias, canonical)
	}

	return reg
}
