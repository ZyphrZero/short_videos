package ssrf

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"path/filepath"
	"testing"
)

func TestIsPublicAddr(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.1.2.3",
		"127.0.0.1",
		"127.255.255.254",
		"10.0.0.1",
		"172.16.0.1",
		"172.31.255.255",
		"192.168.1.1",
		"169.254.169.254", // AWS/GCP/Azure Cloud Metadata
		"100.64.0.1",      // CGNAT
		"100.100.100.200", // Alibaba Cloud Metadata
		"192.0.2.1",
		"198.18.0.1",
		"224.0.0.1",
		"255.255.255.255",
		"::",
		"::1",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.1",
		"::ffff:169.254.169.254",
		"64:ff9b::127.0.0.1",
		"2002:7f00:1::",
		"2001:db8::1",
		"fc00::1",
		"fd00:ec2::254", // AWS IPv6 IMDS
		"fe80::1",
		"ff02::1",
	}
	for _, raw := range blocked {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("failed to parse test IP %q: %v", raw, err)
		}
		if IsPublicAddr(ip) {
			t.Errorf("expected %q to be BLOCKED, but IsPublicAddr returned true", raw)
		}
	}

	public := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"220.181.38.148",
		"2606:4700:4700::1111",
		"240e:97c:2f:1::1",
		"::ffff:8.8.8.8",
	}
	for _, raw := range public {
		ip, err := netip.ParseAddr(raw)
		if err != nil {
			t.Fatalf("failed to parse public IP %q: %v", raw, err)
		}
		if !IsPublicAddr(ip) {
			t.Errorf("expected %q to be ALLOWED, but IsPublicAddr returned false", raw)
		}
	}
}

func TestValidateURLBlocksSSRFVectors(t *testing.T) {
	g := DefaultGuard()

	badURLs := []string{
		"",
		"file:///etc/passwd",
		"ftp://example.com/a.mp4",
		"gopher://127.0.0.1:6379/_INFO",
		"http://127.0.0.1/secret",
		"http://10.0.0.1/admin",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://[::1]/",
		"http://[fe80::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://localhost/api",
		"http://sub.localhost/api",
		"http://2130706433/",      // Decimal 127.0.0.1
		"http://0x7f000001/",      // Hex 127.0.0.1
		"http://0177.0.0.1/",      // Octal 127.0.0.1
		"http://127.1/",           // Shortened 127.0.0.1
		"http://example.com:8080", // Non-80/443 port
		"https://example.com:8443/video.mp4",
		"https://user:pass@example.com/video.mp4",
	}
	for _, u := range badURLs {
		if _, err := g.ValidateURL(u); err == nil {
			t.Errorf("expected URL %q to be rejected, but got nil error", u)
		}
	}

	goodURLs := []string{
		"https://v26-web.douyinvod.com/abc/video.mp4?a=1&b=2",
		"http://f.video.weibocdn.com:80/stream.mp4",
		"https://93.184.216.34:443/test.mp4",
	}
	for _, u := range goodURLs {
		if _, err := g.ValidateURL(u); err != nil {
			t.Errorf("expected URL %q to pass pre-flight validation, got %v", u, err)
		}
	}
}

func TestDialContextPinsVerifiedIPAndBlocksRebinding(t *testing.T) {
	var dialedAddr string
	dnsCalls := 0

	// Simulate DNS returning a public IP; verify DialContext dials the IP literal (not hostname) and only looks up DNS once.
	g := NewGuard(Config{
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			dnsCalls++
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		RawDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialedAddr = addr
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	})

	conn, err := g.DialContext(context.Background(), "tcp", "v3-web.douyinvod.com:443")
	if err != nil {
		t.Fatalf("expected DialContext to succeed, got %v", err)
	}
	_ = conn.Close()

	if dnsCalls != 1 {
		t.Errorf("expected exactly 1 DNS lookup, got %d", dnsCalls)
	}
	if dialedAddr != "93.184.216.34:443" {
		t.Errorf("expected DialContext to pin IP 93.184.216.34:443, got %q", dialedAddr)
	}

	// Simulate DNS Rebinding where attacker domain returns [public, 127.0.0.1] or [169.254.169.254].
	rebindGuard := NewGuard(Config{
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("127.0.0.1"),
			}, nil
		},
		RawDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			t.Fatalf("RawDial must never be called when DNS resolves to any private IP (got %s)", addr)
			return nil, nil
		},
	})

	if _, err := rebindGuard.DialContext(context.Background(), "tcp", "rebind.attacker.example:80"); !errors.Is(err, ErrBlockedIP) {
		t.Errorf("expected ErrBlockedIP on DNS rebinding response, got %v", err)
	}
}

func TestLoadDownloadWhitelistTxt(t *testing.T) {
	wlPath := filepath.Join("..", "..", "download_whitelist.txt")
	al, err := LoadWhitelistFile(wlPath)
	if err != nil {
		t.Fatalf("LoadWhitelistFile(%s) failed: %v", wlPath, err)
	}
	if al.IsEmpty() {
		t.Fatal("expected non-empty allowlist from download_whitelist.txt")
	}

	if !al.Allows("v26-web.douyinvod.com") {
		t.Error("expected v26-web.douyinvod.com to be allowed")
	}
	// Commercial / Qingtao CDN hosts, play gateways, and dynamic IPv6 load-balancer redirect hosts
	for _, host := range []string{
		"v6-qingtao.douyinvod.com",
		"v9-qingtao.douyinvod.com",
		"v11-qingtao.douyinvod.com",
		"v26-qingtao.douyinvod.com",
		"v5-se2-yz-chd.douyinvod.com",
		"240e-f7-a060-210-1-0-0-f9-neabd457.free-lbv6.idouyinvod.com",
		"api-play.amemv.com",
		"api.amemv.com",
		"p3.douyinpic.com",
		"p11.douyinpic.com",
		"p26.douyinpic.com",
	} {
		if !al.Allows(host) {
			t.Errorf("expected commercial/CDN host %q to be allowed by download_whitelist.txt", host)
		}
	}
	// https://douyin.com is a 2-label root in download_whitelist.txt, so subdomains should match too
	if !al.Allows("www.douyin.com") {
		t.Error("expected www.douyin.com to be allowed")
	}
	for _, bad := range []string{
		"evil-attacker.example.org",
		"douyinvod.com.evil.org",
		"fake-idouyinvod.com",
	} {
		if al.Allows(bad) {
			t.Errorf("expected %q to be rejected", bad)
		}
	}
}
