// Command xhsapp-login runs the Xiaohongshu App SMS login flow through the
// native signer bridge and exports the resulting App session as a profile.
//
// Steps (state is persisted between invocations in -state):
//
//	xhsapp-login -step send  -phone 13800000000
//	xhsapp-login -step check -phone 13800000000 -code 123456
//	xhsapp-login -step login -phone 13800000000 -profile profile.json
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jiuhunwl/short_videos/tools/xhsapp"
)

type loginState struct {
	DeviceID    string            `json:"device_id"`
	Phone       string            `json:"phone,omitempty"`
	Zone        string            `json:"zone,omitempty"`
	MobileToken string            `json:"mobile_token,omitempty"`
	HMAC        string            `json:"hmac,omitempty"`
	Cookies     map[string]string `json:"cookies,omitempty"`
	UpdatedAt   time.Time         `json:"updated_at,omitempty"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	statePath := flag.String("state", "login_state.json", "path to the login state file")
	step := flag.String("step", "", "send | check | login | status")
	phone := flag.String("phone", "", "phone number (digits, mainland China unless -zone)")
	zone := flag.String("zone", "86", "phone zone")
	code := flag.String("code", "", "SMS verification code (step=check)")
	mobileToken := flag.String("mobile-token", "", "mobile_token from step=check (step=login)")
	profileOut := flag.String("profile", "", "write the exported profile JSON here (step=login)")
	profileName := flag.String("name", "xhs-android", "profile name")

	java := flag.String("java", "java", "java executable")
	cp := flag.String("cp", "E:/xhs_workspace/signer;E:/xhs_tools/unidbg-fetch/lib/*", "signer classpath")
	so := flag.String("so", "E:/xhs_workspace/apk/lib/arm64-v8a/libxyass.so", "libxyass.so path")
	apk := flag.String("apk", "C:/Users/Administrator/Downloads/xiaohongshu-6.apk", "xiaohongshu apk path")
	deviceID := flag.String("device-id", "", "device id (defaults to state or built-in)")
	androidID := flag.String("android-id", "0123456789abcdef", "android_id reported at login")
	androidVersion := flag.String("android-version", "13", "android_version reported at login")
	userAgent := flag.String("user-agent", "", "User-Agent header (defaults to the App's device UA)")
	timeout := flag.Duration("timeout", 90*time.Second, "overall timeout")
	debug := flag.Bool("debug", false, "dump raw login response status/headers/body")
	flag.Parse()

	stepName := strings.ToLower(strings.TrimSpace(*step))
	if stepName == "" {
		flag.Usage()
		return errors.New("xhsapp-login: -step is required")
	}
	state := loadState(*statePath)
	if strings.TrimSpace(*deviceID) != "" {
		state.DeviceID = strings.TrimSpace(*deviceID)
	}
	if state.DeviceID == "" {
		state.DeviceID = "11111111-2222-4333-8444-555555555555"
	}
	if state.Cookies == nil {
		state.Cookies = map[string]string{}
	}
	if strings.TrimSpace(*phone) != "" {
		state.Phone = strings.TrimSpace(*phone)
	}
	if strings.TrimSpace(*zone) != "" {
		state.Zone = strings.TrimSpace(*zone)
	}
	if state.Zone == "" {
		state.Zone = xhsapp.DefaultZone
	}

	cmd := []string{
		*java, "-cp", *cp, "XhsBridge",
		"--so", *so,
		"--apk", *apk,
		"--device-id", state.DeviceID,
	}
	if strings.TrimSpace(state.HMAC) != "" {
		cmd = append(cmd, "--hmac", state.HMAC)
	}
	signer, err := xhsapp.NewBridgeSigner(xhsapp.BridgeConfig{Command: cmd, Timeout: *timeout})
	if err != nil {
		return err
	}
	defer signer.Close()

	flow, err := xhsapp.NewLoginFlow(xhsapp.LoginConfig{
		Signer:         signer,
		UserAgent:      *userAgent,
		DeviceID:       state.DeviceID,
		AndroidID:      *androidID,
		AndroidVersion: *androidVersion,
		Cookies:        state.Cookies,
	})
	if err != nil {
		return err
	}

	if *debug {
		xhsapp.DebugHook = func(method, target string, header http.Header, body []byte) {
			fmt.Fprintf(os.Stderr, "[req] %s %s\n", method, target)
			keys := make([]string, 0, len(header))
			for k := range header {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(os.Stderr, "[req]   %s: %s\n", k, strings.Join(header.Values(k), " | "))
			}
			fmt.Fprintf(os.Stderr, "[req]   body: %s\n", string(body))
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	switch stepName {
	case "send":
		if state.Phone == "" {
			return errors.New("xhsapp-login: -phone is required for step=send")
		}
		res, err := flow.SendCode(ctx, state.Phone, state.Zone)
		if err != nil {
			saveState(*statePath, state, signer, flow)
			return err
		}
		saveState(*statePath, state, signer, flow)
		fmt.Printf("vfc_code sent: phone=%s zone=%s user_exists=%v\n", state.Phone, state.Zone, res.UserExists)
		return nil

	case "check":
		if state.Phone == "" {
			return errors.New("xhsapp-login: -phone is required for step=check")
		}
		if strings.TrimSpace(*code) == "" {
			return errors.New("xhsapp-login: -code is required for step=check")
		}
		res, err := flow.CheckCode(ctx, state.Phone, state.Zone, *code)
		if err != nil {
			saveState(*statePath, state, signer, flow)
			return err
		}
		state.MobileToken = res.Token
		saveState(*statePath, state, signer, flow)
		fmt.Printf("check_code ok: exists=%v need_passwd=%v token_len=%d\n", res.Exists, res.NeedPassword, len(res.Token))
		return nil

	case "login":
		if state.Phone == "" {
			return errors.New("xhsapp-login: -phone is required for step=login")
		}
		token := strings.TrimSpace(*mobileToken)
		if token == "" {
			token = state.MobileToken
		}
		if token == "" {
			return errors.New("xhsapp-login: no mobile_token; run step=check first or pass -mobile-token")
		}
		resp, err := flow.LoginByCode(ctx, state.Phone, state.Zone, token)
		saveState(*statePath, state, signer, flow)
		if err != nil {
			return err
		}
		fmt.Printf("login/code: http=%d attempts=%d\n", resp.Status, resp.Attempts)
		if *debug {
			keys := make([]string, 0, len(resp.Headers))
			for k := range resp.Headers {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Printf("  hdr %s: %s\n", k, strings.Join(resp.Headers.Values(k), " | "))
			}
			fmt.Printf("  raw body: %s\n", string(resp.Body))
		}
		var env struct {
			Success bool            `json:"success"`
			Code    json.Number     `json:"code"`
			Msg     string          `json:"msg"`
			Data    json.RawMessage `json:"data"`
		}
		dec := json.NewDecoder(strings.NewReader(string(resp.Body)))
		dec.UseNumber()
		_ = dec.Decode(&env)
		fmt.Printf("login/code: success=%v code=%s msg=%q data_bytes=%d\n", env.Success, env.Code.String(), env.Msg, len(env.Data))
		if len(env.Data) > 0 {
			var data map[string]any
			if err := json.Unmarshal(env.Data, &data); err == nil {
				keys := make([]string, 0, len(data))
				for k := range data {
					keys = append(keys, k)
				}
				fmt.Printf("login data keys: %s\n", strings.Join(keys, ","))
				for _, k := range []string{"user_id", "uid", "session", "success", "register", "is_register"} {
					if v, ok := data[k]; ok {
						fmt.Printf("  data.%s=%v\n", k, v)
					}
				}
			}
		}
		if !env.Success {
			return fmt.Errorf("xhsapp-login: login failed: code=%s msg=%q", env.Code.String(), env.Msg)
		}
		cookies := flow.Cookies()
		fmt.Printf("cookies after login: %s\n", strings.Join(sortedKeys(cookies), ","))
		if strings.TrimSpace(*profileOut) != "" {
			device := xhsapp.NewDeviceInfo(state.DeviceID)
			device.AndroidVersion = *androidVersion
			ua := strings.TrimSpace(*userAgent)
			if ua == "" {
				ua = device.UserAgent()
			}
			profile := &xhsapp.Profile{
				Name:       *profileName,
				AppVersion: xhsapp.DefaultAppVersion,
				Build:      xhsapp.DefaultBuild,
				Platform:   "android",
				DeviceID:   state.DeviceID,
				UserAgent:  ua,
				Cookies:    cookies,
				HMAC:       signer.HMAC(),
				Extra: map[string]string{
					"android_id":          *androidID,
					"android_version":     *androidVersion,
					"device_model":        device.Model,
					"device_manufacturer": device.Manufacturer,
					"resolution":          device.Resolution,
					"channel":             device.Channel,
					"lang":                device.Lang,
					"launch_id":           device.LaunchID,
					"login_type":          xhsapp.LoginSMSType,
					"zone":                state.Zone,
				},
				ExportedAt: time.Now(),
			}
			if err := writeProfile(*profileOut, profile); err != nil {
				return err
			}
			fmt.Printf("profile written: %s\n", *profileOut)
		}
		return nil

	case "status":
		fmt.Printf("state: device_id=%s phone=%s cookies=%s hmac_len=%d\n",
			state.DeviceID, state.Phone, strings.Join(sortedKeys(flow.Cookies()), ","), len(signer.HMAC()))
		return nil

	default:
		return fmt.Errorf("xhsapp-login: unknown step %q", *step)
	}
}

func loadState(path string) *loginState {
	st := &loginState{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	_ = json.Unmarshal(raw, st)
	return st
}

func saveState(path string, st *loginState, signer *xhsapp.BridgeSigner, flow *xhsapp.LoginFlow) {
	if flow != nil {
		st.Cookies = flow.Cookies()
	}
	if signer != nil && signer.HMAC() != "" {
		st.HMAC = signer.HMAC()
	}
	st.UpdatedAt = time.Now()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil && !os.IsExist(err) {
		// ignore: dir may be "."
	}
	if raw, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = os.WriteFile(path, raw, 0o600)
	}
}

func writeProfile(path string, p *xhsapp.Profile) error {
	if err := p.Validate(); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil && !os.IsExist(err) {
			return err
		}
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// insertion sort to avoid extra imports in a tiny helper
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}
