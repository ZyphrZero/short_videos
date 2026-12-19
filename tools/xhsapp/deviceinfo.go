package xhsapp

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// App build constants recovered from the 8.84.5.5 APK.
const (
	DefaultAppVersion     = "8.84.5.5"
	DefaultBuild          = "8845112"
	DefaultDeviceModel    = "22081212C"
	DefaultManufacturer   = "Xiaomi"
	DefaultAndroidVersion = "13"
	DefaultResolution     = "1080*2400"
	DefaultChannel        = "official"
	DefaultLang           = "zh-Hans"
	DefaultTimeZone       = "Asia/Shanghai"
	DefaultReferer        = "https://app.xhs.cn/"
	DefaultProjectID      = "ECFAAF"
	DefaultAppID          = "ECFAAF01"
)

// DeviceInfo carries the device fields the App puts into User-Agent and the
// xy-common-params header. The header is added by z78.b0 in the App's okhttp
// chain and is part of what the server's risk control expects.
type DeviceInfo struct {
	DeviceID       string
	AppVersion     string
	Build          string
	Model          string
	Manufacturer   string
	AndroidVersion string
	Resolution     string
	Channel        string
	Lang           string
	TimeZone       string
	FolderType     string
	LaunchID       string
}

// NewDeviceInfo fills a DeviceInfo with defaults matching the 8.84.5.5 APK.
func NewDeviceInfo(deviceID string) DeviceInfo {
	return DeviceInfo{
		DeviceID:       strings.TrimSpace(deviceID),
		AppVersion:     DefaultAppVersion,
		Build:          DefaultBuild,
		Model:          DefaultDeviceModel,
		Manufacturer:   DefaultManufacturer,
		AndroidVersion: DefaultAndroidVersion,
		Resolution:     DefaultResolution,
		Channel:        DefaultChannel,
		Lang:           DefaultLang,
		TimeZone:       DefaultTimeZone,
		FolderType:     "phone",
		LaunchID:       randomHex(16),
	}
}

// DeviceInfoFromProfile derives the device fields from a profile.
func DeviceInfoFromProfile(p *Profile) DeviceInfo {
	deviceID := ""
	if p != nil {
		deviceID = p.DeviceID
	}
	d := NewDeviceInfo(deviceID)
	if p == nil {
		return d
	}
	if v := strings.TrimSpace(p.AppVersion); v != "" {
		d.AppVersion = v
	}
	if v := strings.TrimSpace(p.Build); v != "" {
		d.Build = v
	}
	if p.Extra != nil {
		if v := strings.TrimSpace(p.Extra["device_model"]); v != "" {
			d.Model = v
		}
		if v := strings.TrimSpace(p.Extra["device_manufacturer"]); v != "" {
			d.Manufacturer = v
		}
		if v := strings.TrimSpace(p.Extra["android_version"]); v != "" {
			d.AndroidVersion = v
		}
		if v := strings.TrimSpace(p.Extra["resolution"]); v != "" {
			d.Resolution = v
		}
		if v := strings.TrimSpace(p.Extra["channel"]); v != "" {
			d.Channel = v
		}
		if v := strings.TrimSpace(p.Extra["lang"]); v != "" {
			d.Lang = v
		}
		if v := strings.TrimSpace(p.Extra["launch_id"]); v != "" {
			d.LaunchID = v
		}
	}
	return d
}

// UserAgent mirrors com.xingin.utils.core.e.b(): the Android http.agent plus
// resolution / version / build / device / app name.
func (d DeviceInfo) UserAgent() string {
	model := firstNonEmpty(d.Model, DefaultDeviceModel)
	manufacturer := firstNonEmpty(d.Manufacturer, DefaultManufacturer)
	android := firstNonEmpty(d.AndroidVersion, DefaultAndroidVersion)
	version := firstNonEmpty(d.AppVersion, DefaultAppVersion)
	build := firstNonEmpty(d.Build, DefaultBuild)
	resolution := firstNonEmpty(d.Resolution, DefaultResolution)
	return fmt.Sprintf(
		"Dalvik/2.1.0 (Linux; U; Android %s; %s Build/TKQ1.220829.002) Resolution/%s Version/%s Build/%s Device/(%s;%s) discover/%s",
		android, model, resolution, version, build, manufacturer, model, version)
}

type kv struct {
	k string
	v string
}

// CommonParams renders the xy-common-params header value in the same key order
// as h79.a (the App's common-params provider).
func (d DeviceInfo) CommonParams(sid string, now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	pairs := []kv{
		{"platform", "android"},
		{"versionName", firstNonEmpty(d.AppVersion, DefaultAppVersion)},
		{"channel", firstNonEmpty(d.Channel, DefaultChannel)},
		{"lang", firstNonEmpty(d.Lang, DefaultLang)},
		{"deviceId", d.DeviceID},
		{"fid", ""},
		{"project_id", DefaultProjectID},
		{"app_id", DefaultAppID},
		{"build", firstNonEmpty(d.Build, DefaultBuild)},
		{"sid", sid},
		{"t", fmt.Sprintf("%d", now.UnixMilli())},
		{"uis", "light"},
		{"identifier_flag", "0"},
		{"x_trace_page_current", ""},
		{"tz", firstNonEmpty(d.TimeZone, DefaultTimeZone)},
		{"launch_id", d.LaunchID},
		{"teenager", "0"},
		{"cpu_name", "ARM64"},
		{"device_model", firstNonEmpty(d.Model, DefaultDeviceModel)},
		{"gid", ""},
		{"overseas_channel", "0"},
		{"folder_type", firstNonEmpty(d.FolderType, "phone")},
		{"dlang", ""},
		{"did", d.DeviceID},
		{"holder_ctry", "CN"},
		{"active_ctry", "CN"},
		{"auto_trans", "0"},
		{"mlanguage", firstNonEmpty(d.Lang, DefaultLang)},
	}
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		parts = append(parts, p.k+"="+url.QueryEscape(p.v))
	}
	return strings.Join(parts, "&")
}

// ApplyAppHeaders adds the headers the App's okhttp chain attaches before the
// shield interceptor runs: User-Agent, xy-common-params, trace ids, Referer.
//
// The App's header names are NOT canonical MIME names ("xy-common-params",
// "X-B3-TraceId", "x-xray-traceid"). The native shield signer looks headers up
// by exact name, so letting net/http canonicalise them ("Xy-Common-Params",
// "X-B3-Traceid", ...) makes it sign a different payload and the API answers
// HTTP 406 forever. Keep the original casing on the wire.
func (d DeviceInfo) ApplyAppHeaders(h http.Header, sid string, now time.Time) {
	if h == nil {
		return
	}
	if strings.TrimSpace(getHeaderFold(h, "User-Agent")) == "" {
		setRawHeader(h, "User-Agent", d.UserAgent())
	}
	if strings.TrimSpace(getHeaderFold(h, "xy-common-params")) == "" {
		setRawHeader(h, "xy-common-params", d.CommonParams(sid, now))
	}
	if strings.TrimSpace(getHeaderFold(h, "X-B3-TraceId")) == "" {
		setRawHeader(h, "X-B3-TraceId", randomHex(8))
	}
	if strings.TrimSpace(getHeaderFold(h, "x-xray-traceid")) == "" {
		setRawHeader(h, "x-xray-traceid", randomHex(16))
	}
	if strings.TrimSpace(getHeaderFold(h, "Referer")) == "" {
		setRawHeader(h, "Referer", DefaultReferer)
	}
}

// getHeaderFold returns the first value of name, matching case-insensitively
// without canonicalising the stored key.
func getHeaderFold(h http.Header, name string) string {
	for k, vs := range h {
		if strings.EqualFold(k, name) {
			if len(vs) == 0 {
				return ""
			}
			return vs[0]
		}
	}
	return ""
}

// setRawHeader stores a header under its exact wire name. Any existing
// case-variant of name is replaced so the request carries a single value.
func setRawHeader(h http.Header, name, value string) {
	for k := range h {
		if k != name && strings.EqualFold(k, name) {
			delete(h, k)
		}
	}
	h[name] = []string{value}
}

var traceCounter uint32

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		// Fall back to a time + counter value; trace ids only need uniqueness.
		c := atomic.AddUint32(&traceCounter, 1)
		now := time.Now().UnixNano()
		for i := range buf {
			buf[i] = byte(now >> (uint(i%8) * 8)) ^ byte(c>>(uint(i%4)*8))
		}
	}
	return hex.EncodeToString(buf)
}
