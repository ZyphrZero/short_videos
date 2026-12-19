package doubao

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jiuhunwl/short_videos/internal/contract"
	"github.com/jiuhunwl/short_videos/internal/httpx/httpxtest"
	"github.com/jiuhunwl/short_videos/internal/registry"
	"github.com/jiuhunwl/short_videos/internal/shareurl"
)

func newMockDoubaoParser(t *testing.T, handler http.HandlerFunc) *Parser {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return New(httpxtest.NewHostRewriteClient(srv))
}

// encryptQAABForTest builds a real qAAB token matching Doubao's SHA-512 + AES-128-CBC specification.
func encryptQAABForTest(t *testing.T, plainURL string, rawSeed []byte, layout string) (token string, keySeedB64 string) {
	t.Helper()
	salt, err := hex.DecodeString(QAABSaltHex)
	if err != nil {
		t.Fatalf("decode salt: %v", err)
	}
	seedPrefix := rawSeed
	if len(seedPrefix) > 32 {
		seedPrefix = seedPrefix[:32]
	}
	d1 := sha512.Sum512(seedPrefix)
	h2 := sha512.New()
	h2.Write(d1[:])
	h2.Write(salt)
	d2 := h2.Sum(nil)
	key := d2[0:16]
	iv := d2[16:32]

	// PKCS#7 pad plainURL
	rawPlain := []byte(plainURL)
	padLen := aes.BlockSize - (len(rawPlain) % aes.BlockSize)
	padded := append(append([]byte(nil), rawPlain...), bytes.Repeat([]byte{byte(padLen)}, padLen)...)

	header := []byte{0xA8, 0x00, 0x01, 0x00}
	var wire []byte

	switch layout {
	case "standard":
		block, _ := aes.NewCipher(key)
		ct := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)
		wire = append(header, ct...)

	case "swapped_key_iv":
		block, _ := aes.NewCipher(iv)
		ct := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, key).CryptBlocks(ct, padded)
		wire = append(header, ct...)

	case "embedded_iv_at_20":
		meta := bytes.Repeat([]byte{0x11}, 16)
		embeddedIV := []byte("0123456789abcdef")
		block, _ := aes.NewCipher(key)
		ct := make([]byte, len(padded))
		cipher.NewCBCEncrypter(block, embeddedIV).CryptBlocks(ct, padded)
		wire = append(wire, header...)
		wire = append(wire, meta...)
		wire = append(wire, embeddedIV...)
		wire = append(wire, ct...)

	default:
		t.Fatalf("unknown layout %q", layout)
	}

	return base64.StdEncoding.EncodeToString(wire), base64.StdEncoding.EncodeToString(rawSeed)
}

func TestQAABDecrypt_AllHeaderLayouts(t *testing.T) {
	seed := []byte("doubao-test-key-seed-32bytes-xyz!extra")
	// Choose URL length such that PKCS#7 pad is 0x09 ('\t') to ensure control-byte padding is stripped cleanly.
	wantURL := "https://v3-videoweb.doubao.com/orig/clean.mp4?lr=unwatermarked&sig=1234"

	for _, layout := range []string{"standard", "swapped_key_iv", "embedded_iv_at_20"} {
		t.Run(layout, func(t *testing.T) {
			tok, seedB64 := encryptQAABForTest(t, wantURL, seed, layout)
			if !strings.HasPrefix(tok, "qAAB") {
				t.Fatalf("expected token to start with qAAB, got %s", tok[:8])
			}
			got := DecodeMainURL(tok, seedB64)
			if got != wantURL {
				t.Errorf("decrypted URL mismatch:\ngot:  %q\nwant: %q", got, wantURL)
			}
		})
	}
}

func TestConversationShare_PrefixRoutingAndArtworkScoring(t *testing.T) {
	t.Setenv("DOUBAO_COOKIE", "")
	t.Setenv("DOUBAO_TOKEN_SUPPLEMENT", "")

	var chatTtwidCalls int32
	parser := newMockDoubaoParser(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/im/message/share/get":
			// Prefix 'x' must hit IM endpoint first
			if r.URL.Query().Get("samantha_web") != "1" {
				t.Errorf("expected samantha_web=1 on im share endpoint")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"code": 0,
				"data": {
					"share_info": {
						"share_id": "xfWrXeAkpf70HCdZq",
						"share_name": "AI 原图择优图集",
						"share_time": 1735660800,
						"user": {
							"nick_name": "豆包画师",
							"user_id": "u_im_1",
							"image": {"origin_url": "http://p3-flow-imagex-sign.byteimg.com/avatar_ok.png"}
						}
					},
					"message_snapshot": {
						"message_list": [
							{
								"content_block": [
									{
										"gen_image_block": {
											"images": [
												{
													"image_thumb": {"url": "https://p3-flow-imagex-sign.byteimg.com/tos-cn-i-abc/art01preview.png~tplv-downsize-watermark.webp?rk=1"},
													"image_preview": {"url": "https://p9-flow-imagex-sign.byteimg.com/tos-cn-i-xyz/art01.png~tplv-preview_resize.webp?rk=2"},
													"image_ori_raw": {"url": "http://p26-flow-imagex-sign.byteimg.com/tos-cn-i-raw/art01.png~tplv-noop.png?rk=3"}
												},
												{
													"image_thumb": {"url": "https://lf-flow-web-cdn.doubao.com/obj/eden-cn/ui_icon.png"},
													"uri": "tos-cn-i-123/rc_gen_image/art02_signed.png"
												}
											]
										}
									}
								]
							}
						]
					}
				}
			}`))

		case "/chat/":
			atomic.AddInt32(&chatTtwidCalls, 1)
			w.Header().Add("Set-Cookie", "ttwid=guest_cached_ttwid_001; Path=/; HttpOnly")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<html></html>`))

		case "/alice/message/get_file_url":
			if !strings.Contains(r.Header.Get("Cookie"), "ttwid=guest_cached_ttwid_001") {
				t.Errorf("expected cached guest ttwid cookie, got %q", r.Header.Get("Cookie"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"code": 0,
				"data": {
					"file_urls": [
						{
							"uri": "tos-cn-i-123/rc_gen_image/art02_signed.png",
							"main_url": "http://p3-flow-imagex-sign.byteimg.com/tos-cn-i-123/rc_gen_image/art02_signed.png~tplv-noop.png?sig=ok"
						}
					]
				}
			}`))

		default:
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.String())
		}
	})

	// Run twice to verify guest ttwid TTL cache avoids redundant /chat/ fetches.
	for i := 0; i < 2; i++ {
		res, err := parser.Parse(context.Background(), &registry.ParseRequest{
			URL: "https://www.doubao.com/thread/xfWrXeAkpf70HCdZq",
		})
		if err != nil {
			t.Fatalf("iter %d Parse failed: %v", i, err)
		}
		m := res.Media
		if m.Type != contract.MediaTypeImage {
			t.Fatalf("expected type=image, got %s", m.Type)
		}
		if len(m.Images) != 2 {
			t.Fatalf("expected 2 deduplicated artwork images (UI icon filtered), got %d: %v", len(m.Images), m.Images)
		}
		if !strings.Contains(m.Images[0], "~tplv-noop.png?rk=3") || !strings.HasPrefix(m.Images[0], "https://") {
			t.Errorf("expected highest-scored noop template for art01, got %s", m.Images[0])
		}
		if !strings.Contains(m.Images[1], "art02_signed.png~tplv-noop.png") {
			t.Errorf("expected signed get_file_url image for art02, got %s", m.Images[1])
		}
		if m.Author.Name != "豆包画师" || m.Extra["share_id"] != "xfWrXeAkpf70HCdZq" {
			t.Errorf("unexpected meta/extra: author=%+v extra=%+v", m.Author, m.Extra)
		}
	}

	if gotCalls := atomic.LoadInt32(&chatTtwidCalls); gotCalls != 1 {
		t.Errorf("expected guest ttwid to be fetched only once and cached, got %d calls", gotCalls)
	}
}

func TestConversationVideo_EmbeddedFallbackAPI_NoCredentialsNeeded(t *testing.T) {
	t.Setenv("DOUBAO_COOKIE", "")
	t.Setenv("DOUBAO_TOKEN_SUPPLEMENT", "")

	const cleanVideoURL = "https://v26-videoweb.doubao.com/fplay/orig_cat.mp4?lr=unwatermarked&token=xyz"
	qaabTok, seedB64 := encryptQAABForTest(t, cleanVideoURL, []byte("conversation-video-seed-0123456789"), "standard")

	vmJSON, _ := json.Marshal(map[string]any{
		"video_id":       "v0269cg10004convvid001",
		"fallback_api":   "https://vod.doubao.com/fplay?sig_z=9&logo_type=video_gen_watermark&force_fids=720p&sig_a=1",
		"key_seed":       seedB64,
		"poster_url":     "http://p3-flow-imagex-sign.byteimg.com/cat_poster.jpg",
		"video_duration": 10.08,
	})

	getVideoModelCalled := false
	parser := newMockDoubaoParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case r.URL.Path == "/samantha/thread/share/snapshot/get":
			// Prefix 'w' hits snapshot endpoint first!
			w.Header().Set("Content-Type", "application/json")
			resp := map[string]any{
				"code": 0,
				"data": map[string]any{
					"share_info": map[string]any{
						"share_id":   "wb45c07feb112ee4e",
						"share_name": "生成小猫会动视频",
						"share_time": 1735660800,
					},
					"message_snapshot": map[string]any{
						"message_list": []any{
							map[string]any{
								"creations": []any{
									map[string]any{
										"video": map[string]any{
											"vid":         "v0269cg10004convvid001",
											"video_model": string(vmJSON),
										},
									},
								},
							},
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)

		case origHost == "api-normal.doubao.com":
			getVideoModelCalled = true
			w.WriteHeader(http.StatusInternalServerError)

		case origHost == "vod.doubao.com" && r.URL.Path == "/fplay":
			q := r.URL.Query()
			if q.Get("force_fids") != "original" || q.Get("logo_type") != "unwatermarked" || q.Get("codec_type") != "8" || q.Get("channel") != "no" {
				t.Errorf("fplay params not rewritten properly: %s", r.URL.RawQuery)
			}
			// Ensure original signed parameter order sig_z before sig_a was preserved!
			if strings.Index(r.URL.RawQuery, "sig_z=9") > strings.Index(r.URL.RawQuery, "sig_a=1") {
				t.Errorf("fplay signed query parameter order mutated: %s", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"video_info": map[string]any{
					"data": map[string]any{
						"video_list": map[string]any{
							"video_1": map[string]any{
								"quality":      "720p",
								"quality_type": 10,
								"bitrate":      1200000,
								"size":         1048576,
								"main_url":     "https://v26-videoweb.doubao.com/720p.mp4",
							},
							"video_2": map[string]any{
								"quality":      "original",
								"definition":   "original",
								"quality_type": 64,
								"bitrate":      4500000,
								"size":         4762760,
								"vwidth":       1920,
								"vheight":      1080,
								"main_url":     qaabTok,
							},
						},
					},
				},
			})

		default:
			t.Fatalf("unexpected request: %s %s (host=%s)", r.Method, r.URL.String(), origHost)
		}
	})

	// Pass bare share_id directly without URL!
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "wb45c07feb112ee4e",
	})
	if err != nil {
		t.Fatalf("Parse bare share_id failed: %v", err)
	}
	if getVideoModelCalled {
		t.Error("get_video_model must NOT be called when share data already carries fallback_api")
	}

	m := res.Media
	if m.Type != contract.MediaTypeVideo || m.Quality != "original" {
		t.Fatalf("expected type=video quality=original, got %+v", m)
	}
	if m.URL != cleanVideoURL {
		t.Errorf("URL mismatch:\ngot:  %s\nwant: %s", m.URL, cleanVideoURL)
	}
	if m.Size != 4762760 || m.Duration == nil || *m.Duration != 10.08 {
		t.Errorf("unexpected size=%d duration=%v", m.Size, m.Duration)
	}
	if m.Extra["share_id"] != "wb45c07feb112ee4e" || m.Extra["video_id"] != "v0269cg10004convvid001" {
		t.Errorf("unexpected extra: %+v", m.Extra)
	}
}

func TestStreamVidRecovery_BoundedReadPreventsOOM(t *testing.T) {
	const recoveredVid = "v0269cg10004recovered999"
	const cleanOrig = "https://v3-videoweb.doubao.com/orig/recovered.mp4"
	qaabTok, seedB64 := encryptQAABForTest(t, cleanOrig, []byte("seed-for-recovered-vid-012345678"), "standard")

	vmInner, _ := json.Marshal(map[string]any{
		"fallback_api": "https://vod.doubao.com/fplay?from=vm",
		"key_seed":     seedB64,
	})

	parser := newMockDoubaoParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case r.URL.Path == "/alice/message/share/get":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"code": 0,
				"data": {
					"share_info": {"share_id": "a27174e7c9908", "share_name": "流恢复vid测试"},
					"delivery": "https://aka.doubaocdn.com/s/akaStream01"
				}
			}`))

		case origHost == "aka.doubaocdn.com":
			// Upstream ignores Range header and sends 200 OK with 2 MiB payload;
			// parser must cap reading at 512 KiB and still extract vid metadata in the header.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ftypisom...metadata...vid:" + recoveredVid + "...endmeta"))
			_, _ = w.Write(bytes.Repeat([]byte("A"), 2<<20))

		case origHost == "api-normal.doubao.com":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"results": []any{
						map[string]any{
							"video_model_result": map[string]any{
								"video_model": string(vmInner),
							},
						},
					},
				},
			})

		case origHost == "vod.doubao.com":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"video_list": []any{
						map[string]any{
							"quality":  "original",
							"main_url": qaabTok,
						},
					},
				},
			})
		}
	})

	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		ID:     "a27174e7c9908",
		Params: map[string]string{"token_supplement": "mock_test_token_supplement"},
	})
	if err != nil {
		t.Fatalf("stream recovery Parse failed: %v", err)
	}
	if res.Media.URL != cleanOrig || res.Media.Extra["video_id"] != recoveredVid {
		t.Errorf("unexpected result: url=%s extra=%+v", res.Media.URL, res.Media.Extra)
	}
}

func TestDirectVideoShare_CredentialsAndHardWatermarkInterception(t *testing.T) {
	t.Setenv("DOUBAO_COOKIE", "")
	t.Setenv("DOUBAO_TOKEN_SUPPLEMENT", "")

	const shareURL = "https://www.doubao.com/video-sharing?share_id=57216634472798210&video_id=v0269cg10004d81f0ealjht1q4b4sacg"
	const cleanURL = "https://v3-videoweb.doubao.com/orig/direct_clean.mp4?lr=unwatermarked"
	const watermarkedURL = "https://v3-videoweb.doubao.com/video_gen_watermark/wm.mp4?logo_type=video_gen_watermark"

	cleanTok, seedB64 := encryptQAABForTest(t, cleanURL, []byte("direct-video-seed-1234567890abcd"), "embedded_iv_at_20")
	wmTok, _ := encryptQAABForTest(t, watermarkedURL, []byte("direct-video-seed-1234567890abcd"), "standard")

	returnWatermarked := false
	vmCalled := false

	parser := newMockDoubaoParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get("X-Original-Host")
		switch {
		case r.URL.Path == "/creativity/share/get_video_share_info":
			// Even if get_video_share_info contains a watermarked play_info URL, it must ONLY be used for metadata!
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"code": 0,
				"data": {
					"prompt": "太空漫步宇航猫",
					"user_info": {"nickname": "作者A", "user_id": "uid_a", "avatar_url": "http://p3-flow-imagex-sign.byteimg.com/av.jpg"},
					"play_info": {
						"poster_url": "http://p3-flow-imagex-sign.byteimg.com/poster.jpg",
						"duration": 6.5,
						"main_url": "https://v3-videoweb.doubao.com/watermarked_fallback_must_be_ignored.mp4"
					}
				}
			}`))

		case origHost == "api-normal.doubao.com" && r.URL.Path == "/alice/resource/get_video_model":
			vmCalled = true
			if r.Header.Get("x-tt-token-supplement") == "" && r.Header.Get("Cookie") == "" {
				t.Error("get_video_model called without credentials!")
			}
			vmObj, _ := json.Marshal(map[string]any{
				"fallback_api": "https://vod.doubao.com/fplay?direct=1",
				"key_seed":     seedB64,
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"results": []any{
						map[string]any{
							"video_model_result": map[string]any{"video_model": string(vmObj)},
						},
					},
				},
			})

		case origHost == "vod.doubao.com" && r.URL.Path == "/fplay":
			tok := cleanTok
			if returnWatermarked {
				tok = wmTok
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"video_info": map[string]any{
					"data": map[string]any{
						"video_list": map[string]any{
							"video_1": map[string]any{
								"quality":  "original",
								"size":     3145728,
								"main_url": tok,
							},
						},
					},
				},
			})
		}
	})

	// 1. Without Cookie or TokenSupplement -> must NOT call get_video_model and must return 404
	_, err := parser.Parse(context.Background(), &registry.ParseRequest{URL: shareURL})
	if vmCalled {
		t.Fatal("must not call get_video_model when both Cookie and TokenSupplement are empty")
	}
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 without credentials, got %v", err)
	}

	// 2. With DOUBAO_TOKEN_SUPPLEMENT -> resolves clean original URL + metadata from get_video_share_info
	t.Setenv("DOUBAO_TOKEN_SUPPLEMENT", "mock_supplement_token_only")
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{URL: shareURL})
	if err != nil {
		t.Fatalf("Parse with token supplement failed: %v", err)
	}
	if res.Media.URL != cleanURL || res.Media.Title != "太空漫步宇航猫" || res.Media.Author.Name != "作者A" {
		t.Errorf("unexpected direct video media: %+v", res.Media)
	}

	// 3. When fplay decrypts to a watermarked URL -> hard watermark check must block it and return 404!
	returnWatermarked = true
	_, err = parser.Parse(context.Background(), &registry.ParseRequest{URL: shareURL})
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound {
		t.Fatalf("expected 404 when decrypted URL still contains watermark markers, got %v", err)
	}
	errJSON, _ := contract.Marshal(contract.FromError(err))
	if !strings.Contains(string(errJSON), `"data":[]`) {
		t.Errorf("expected data:[], got %s", string(errJSON))
	}
}

func TestExpiredShare_Returns404(t *testing.T) {
	parser := newMockDoubaoParser(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code": 621000008, "msg": "分享不存在或已过期"}`))
	})

	_, err := parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.doubao.com/thread/a_expired_token",
	})
	var appErr *contract.AppError
	if !errors.As(err, &appErr) || appErr.Code != contract.CodeNotFound || !strings.Contains(appErr.Msg, "已失效") {
		t.Fatalf("expected 404 expired share error, got %v", err)
	}
}

func TestInfoDomainsMatchShareURL(t *testing.T) {
	p := New(nil)
	got := p.Info().Domains
	want := shareurl.PlatformHosts("doubao")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Info().Domains = %v, want %v", got, want)
	}
}

func TestShortLinkExpansion_SamePlatformAndDirectZeroRedirect(t *testing.T) {
	t.Setenv("DOUBAO_COOKIE", "secret_env_cookie=must_not_leak")
	t.Setenv("DOUBAO_TOKEN_SUPPLEMENT", "")

	var shortHits int32
	var threadGetHits int32
	parser := newMockDoubaoParser(t, func(w http.ResponseWriter, r *http.Request) {
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "www.doubao.com" && r.URL.Path == "/s/short01":
			atomic.AddInt32(&shortHits, 1)
			if ck := r.Header.Get("Cookie"); ck != "" {
				t.Errorf("short link hop 1 must not send Cookie, got %q", ck)
			}
			w.Header().Set("Location", "https://m.doubao.com/s/hop2")
			w.WriteHeader(http.StatusFound)

		case origHost == "m.doubao.com" && r.URL.Path == "/s/hop2":
			atomic.AddInt32(&shortHits, 1)
			if ck := r.Header.Get("Cookie"); ck != "" {
				t.Errorf("short link hop 2 must not send Cookie, got %q", ck)
			}
			w.Header().Set("Location", "/thread/xfShortResolved01")
			w.WriteHeader(http.StatusTemporaryRedirect)

		case r.URL.Path == "/thread/xfShortResolved01":
			atomic.AddInt32(&threadGetHits, 1)
			t.Errorf("direct/resolved thread URL should not be fetched for redirect expansion")
			w.WriteHeader(http.StatusNotFound)

		case r.URL.Path == "/im/message/share/get":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"code": 0,
				"data": {
					"share_info": {"share_id": "xfShortResolved01", "share_name": "短链展开原图"},
					"message_snapshot": {
						"message_list": [{
							"content_block": [{
								"gen_image_block": {
									"images": [{
										"image_ori_raw": {"url": "https://p26-flow-imagex-sign.byteimg.com/tos-cn-i-raw/short_art.png~tplv-noop.png"}
									}]
								}
							}]
						}]
					}
				}
			}`))

		default:
			t.Fatalf("unexpected request: %s %s (host=%s)", r.Method, r.URL.String(), origHost)
		}
	})

	// 1. Multi-hop same-platform short link expansion succeeds without leaking Cookie.
	res, err := parser.Parse(context.Background(), &registry.ParseRequest{
		RawText: "豆包分享 https://www.doubao.com/s/short01 快来看看",
		Cookie:  "req_cookie=must_not_leak",
	})
	if err != nil {
		t.Fatalf("short link Parse failed: %v", err)
	}
	if res.Media.Type != contract.MediaTypeImage || len(res.Media.Images) != 1 || res.Media.Extra["share_id"] != "xfShortResolved01" {
		t.Fatalf("unexpected short link media: %+v", res.Media)
	}
	if got := atomic.LoadInt32(&shortHits); got != 2 {
		t.Fatalf("expected 2 short-link hops, got %d", got)
	}
	if got := atomic.LoadInt32(&threadGetHits); got != 0 {
		t.Fatalf("expected 0 thread page redirect GETs, got %d", got)
	}

	// 2. Direct non-short URL issues zero redirect requests.
	res, err = parser.Parse(context.Background(), &registry.ParseRequest{
		URL: "https://www.doubao.com/thread/xfShortResolved01",
	})
	if err != nil {
		t.Fatalf("direct URL Parse failed: %v", err)
	}
	if res.Media.Extra["share_id"] != "xfShortResolved01" {
		t.Fatalf("unexpected direct media: %+v", res.Media)
	}
	if got := atomic.LoadInt32(&shortHits); got != 2 {
		t.Fatalf("direct URL must not trigger short-link hops, shortHits=%d", got)
	}
}

func TestShareURLSecurity_UnknownHostZeroRequestsAndOffPlatformRedirectBlocked(t *testing.T) {
	var hits int32
	parser := newMockDoubaoParser(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		origHost := r.Header.Get(httpxtest.HeaderOriginalHost)
		switch {
		case origHost == "www.doubao.com" && r.URL.Path == "/s/evil":
			w.Header().Set("Location", "https://evil.com/thread/xfWrXeAkpf70HCdZq")
			w.WriteHeader(http.StatusFound)
		case origHost == "www.doubao.com" && r.URL.Path == "/s/cross":
			w.Header().Set("Location", "https://www.douyin.com/video/7401234567890123456")
			w.WriteHeader(http.StatusFound)
		default:
			t.Errorf("unexpected outbound request to host=%s path=%s", origHost, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	})

	// 1. Unknown / spoofed / cross-platform / bad-port hosts must make ZERO network requests.
	zeroReqCases := []struct {
		name string
		req  *registry.ParseRequest
	}{
		{"unknown_host", &registry.ParseRequest{URL: "https://evil.com/thread/xfWrXeAkpf70HCdZq"}},
		{"spoofed_keyword_host", &registry.ParseRequest{URL: "https://evil-doubao.com/s/abc123"}},
		{"unlisted_subdomain", &registry.ParseRequest{URL: "https://sub.doubao.com/thread/xfWrXeAkpf70HCdZq"}},
		{"other_platform", &registry.ParseRequest{URL: "https://v.douyin.com/abc123"}},
		{"disallowed_port", &registry.ParseRequest{URL: "https://www.doubao.com:8443/thread/xfWrXeAkpf70HCdZq"}},
		{"invalid_short_path", &registry.ParseRequest{URL: "https://www.doubao.com/s/"}},
		{"evil_url_with_explicit_id", &registry.ParseRequest{URL: "https://evil.com/foo", ID: "xfWrXeAkpf70HCdZq"}},
	}

	for _, tc := range zeroReqCases {
		t.Run(tc.name, func(t *testing.T) {
			before := atomic.LoadInt32(&hits)
			_, err := parser.Parse(context.Background(), tc.req)
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Fatalf("expected 400 BadRequest, got %v", err)
			}
			if after := atomic.LoadInt32(&hits); after != before {
				t.Fatalf("expected zero network requests, got %d", after-before)
			}
		})
	}

	// 2. Short links redirecting off-platform must be blocked immediately without contacting external host.
	for _, shortURL := range []string{
		"https://www.doubao.com/s/evil",
		"https://www.doubao.com/s/cross",
	} {
		t.Run("redirect_block_"+shortURL, func(t *testing.T) {
			before := atomic.LoadInt32(&hits)
			_, err := parser.Parse(context.Background(), &registry.ParseRequest{URL: shortURL})
			var appErr *contract.AppError
			if !errors.As(err, &appErr) || appErr.Code != contract.CodeBadRequest {
				t.Fatalf("expected 400 BadRequest for off-platform redirect %s, got %v", shortURL, err)
			}
			if after := atomic.LoadInt32(&hits); after-before != 1 {
				t.Fatalf("expected exactly 1 short-link hop request before blocking, got %d", after-before)
			}
		})
	}
}
