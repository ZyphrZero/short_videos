// Package ssrf provides public IP validation (IPv4, IPv6, and IPv4-mapped IPv6),
// DNS-rebinding-proof DialContext IP pinning, scheme/port whitelisting, and domain allowlist loading.
package ssrf

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// MaxURLLength caps accepted URL length in ValidateURL to prevent parser and memory abuse.
const MaxURLLength = 8192

// Sentinel errors returned by SSRF checks.
var (
	ErrInvalidURL     = errors.New("ssrf: invalid URL")
	ErrDisallowedScheme = errors.New("ssrf: scheme not allowed (only http/https)")
	ErrDisallowedPort = errors.New("ssrf: port not allowed (only 80/443)")
	ErrDisallowedHost = errors.New("ssrf: host not in allowlist")
	ErrBlockedIP      = errors.New("ssrf: target resolves to non-public or reserved IP")
	ErrDNSResolution  = errors.New("ssrf: DNS resolution failed")
)

var blockedPrefixes = mustParsePrefixes([]string{
	// IPv4 reserved / non-public ranges (IANA Special-Purpose Address Registry)
	"0.0.0.0/8",          // "This network" / unspecified (RFC 1122)
	"10.0.0.0/8",         // Private-Use (RFC 1918)
	"100.64.0.0/10",      // Shared Address Space / CGNAT & Alibaba Cloud metadata 100.100.100.200 (RFC 6598)
	"127.0.0.0/8",        // Loopback (RFC 1122)
	"169.254.0.0/16",     // Link-Local & Cloud IMDS 169.254.169.254 (RFC 3927)
	"172.16.0.0/12",      // Private-Use (RFC 1918)
	"192.0.0.0/24",       // IETF Protocol Assignments (RFC 6890)
	"192.0.2.0/24",       // TEST-NET-1 Documentation (RFC 5737)
	"192.88.99.0/24",     // 6to4 Relay Anycast (RFC 7526)
	"192.168.0.0/16",     // Private-Use (RFC 1918)
	"198.18.0.0/15",      // Benchmarking (RFC 2544)
	"198.51.100.0/24",    // TEST-NET-2 Documentation (RFC 5737)
	"203.0.113.0/24",     // TEST-NET-3 Documentation (RFC 5737)
	"224.0.0.0/4",        // Multicast (RFC 5771)
	"240.0.0.0/4",        // Reserved for Future Use & Broadcast 255.255.255.255 (RFC 1112)

	// IPv6 reserved / non-public / translation ranges
	"::/96",              // Deprecated IPv4-compatible IPv6 (includes ::/128 and ::1/128)
	"::ffff:0:0/96",      // IPv4-mapped IPv6 (also handled by Unmap)
	"::ffff:0:0:0/96",    // IPv4-translated IPv6 (RFC 2765)
	"64:ff9b::/96",       // NAT64 Well-Known Prefix (RFC 6052)
	"64:ff9b:1::/48",     // NAT64 Local-Use Translation Prefix (RFC 8215)
	"100::/64",           // Discard-Only Prefix (RFC 6666)
	"2001::/23",          // IETF Protocol Assignments: Teredo 2001::/32, Benchmarking 2001:2::/48, ORCHID
	"2001:db8::/32",      // Documentation (RFC 3849)
	"2002::/16",          // 6to4 Translation (prevents embedded private IPv4)
	"3fff::/20",          // Documentation (RFC 9637)
	"fc00::/7",           // Unique-Local ULA & AWS IPv6 IMDS fd00:ec2::254 (RFC 4193)
	"fe80::/10",          // Link-Local Unicast (RFC 4291)
	"fec0::/10",          // Deprecated Site-Local (RFC 3879)
	"ff00::/8",           // Multicast (RFC 4291)
})

func mustParsePrefixes(cidrs []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			panic("ssrf: invalid CIDR " + c + ": " + err.Error())
		}
		out = append(out, p)
	}
	return out
}

// IsPublicAddr reports whether addr is a globally routable public unicast IPv4 or IPv6 address.
// IPv4-mapped IPv6 addresses (e.g. ::ffff:127.0.0.1) are unmapped and validated against IPv4 rules.
func IsPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return addr.IsGlobalUnicast()
}

// Allowlist checks hostnames against exact domain matches and domain suffix rules.
type Allowlist struct {
	exact    map[string]struct{}
	suffixes []string
}

// NewAllowlist builds an Allowlist from domain patterns.
// Entries may be full URLs ("https://v3.douyinvod.com"), wildcards ("*.douyinvod.com" / ".douyinvod.com"),
// or bare domain suffixes ("douyinvod.com" matches both "douyinvod.com" and "*.douyinvod.com").
func NewAllowlist(entries ...string) *Allowlist {
	a := &Allowlist{
		exact: make(map[string]struct{}),
	}
	seenSuffix := make(map[string]struct{})
	for _, raw := range entries {
		a.addEntry(raw, seenSuffix)
	}
	return a
}

// LoadWhitelistFile loads domain/URL allowlist entries from a line-delimited file (such as download_whitelist.txt).
func LoadWhitelistFile(path string) (*Allowlist, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return NewAllowlist(lines...), nil
}

func (a *Allowlist) addEntry(raw string, seenSuffix map[string]struct{}) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" {
			return
		}
		host := strings.ToLower(u.Hostname())
		a.exact[host] = struct{}{}
		// A root/2-label domain in whitelist like https://douyin.com also permits subdomains (*.douyin.com).
		if strings.Count(host, ".") == 1 {
			if _, ok := seenSuffix[host]; !ok {
				seenSuffix[host] = struct{}{}
				a.suffixes = append(a.suffixes, host)
			}
		}
		return
	}

	s = strings.TrimPrefix(s, "*.")
	s = strings.TrimPrefix(s, ".")
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		s = s[:idx]
	}
	if h, _, err := net.SplitHostPort(s); err == nil && h != "" {
		s = h
	}
	s = strings.Trim(s, ".")
	if s == "" {
		return
	}
	a.exact[s] = struct{}{}
	if _, ok := seenSuffix[s]; !ok {
		seenSuffix[s] = struct{}{}
		a.suffixes = append(a.suffixes, s)
	}
}

// IsEmpty reports whether the allowlist contains zero rules.
func (a *Allowlist) IsEmpty() bool {
	return a == nil || (len(a.exact) == 0 && len(a.suffixes) == 0)
}

// Allows reports whether host matches the allowlist (an empty allowlist permits all public hosts).
func (a *Allowlist) Allows(host string) bool {
	if a.IsEmpty() {
		return true
	}
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if _, ok := a.exact[h]; ok {
		return true
	}
	for _, suffix := range a.suffixes {
		if h == suffix || strings.HasSuffix(h, "."+suffix) {
			return true
		}
	}
	return false
}

// LookupIPFunc abstracts DNS resolution so DialContext can be deterministically unit-tested.
type LookupIPFunc func(ctx context.Context, host string) ([]netip.Addr, error)

// DialFunc abstracts raw socket connection establishment.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Config controls SSRF validation and IP-pinned dialing behavior.
type Config struct {
	// AllowedPorts restricts outbound ports. Defaults to {80, 443} when empty.
	AllowedPorts []int
	// Allowlist optionally restricts target hostnames. Nil or empty allows any public hostname.
	Allowlist *Allowlist
	// DialTimeout sets the TCP connect timeout per candidate IP (default 10s).
	DialTimeout time.Duration
	// KeepAlive sets the TCP keep-alive period (default 30s).
	KeepAlive time.Duration
	// LookupIP overrides DNS resolution (defaults to net.DefaultResolver.LookupNetIP).
	LookupIP LookupIPFunc
	// RawDial overrides the underlying socket dialer (defaults to net.Dialer.DialContext).
	RawDial DialFunc
}

// Guard enforces URL, port, host allowlist, and DNS-rebinding-safe IP validation.
type Guard struct {
	allowedPorts             map[int]struct{}
	enforceDefaultSchemePort bool
	allowlist                *Allowlist
	lookupIP                 LookupIPFunc
	rawDial                  DialFunc
}

// NewGuard creates a new SSRF Guard with safe defaults (ports 80/443, public IPs only).
func NewGuard(cfg Config) *Guard {
	ports := cfg.AllowedPorts
	enforceDefaultSchemePort := false
	if len(ports) == 0 {
		ports = []int{80, 443}
		enforceDefaultSchemePort = true
	}
	portSet := make(map[int]struct{}, len(ports))
	for _, p := range ports {
		if p > 0 && p <= 65535 {
			portSet[p] = struct{}{}
		}
	}

	timeout := cfg.DialTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	keepAlive := cfg.KeepAlive
	if keepAlive <= 0 {
		keepAlive = 30 * time.Second
	}

	rawDial := cfg.RawDial
	if rawDial == nil {
		dialer := &net.Dialer{
			Timeout:   timeout,
			KeepAlive: keepAlive,
		}
		rawDial = dialer.DialContext
	}

	lookupIP := cfg.LookupIP
	if lookupIP == nil {
		lookupIP = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}

	return &Guard{
		allowedPorts:             portSet,
		enforceDefaultSchemePort: enforceDefaultSchemePort,
		allowlist:                cfg.Allowlist,
		lookupIP:                 lookupIP,
		rawDial:                  rawDial,
	}
}

// DefaultGuard returns a default production Guard permitting HTTP(S) on ports 80/443 to public IPs.
func DefaultGuard() *Guard {
	return NewGuard(Config{})
}

// ValidateURL performs pre-flight length, character, scheme, userinfo, port, hostname, literal-IP, and allowlist validation.
func (g *Guard) ValidateURL(rawURL string) (*url.URL, error) {
	if rawURL == "" || len(rawURL) > MaxURLLength {
		return nil, ErrInvalidURL
	}
	for i := 0; i < len(rawURL); i++ {
		if rawURL[i] <= 0x20 || rawURL[i] == 0x7f || rawURL[i] == '\\' {
			return nil, ErrInvalidURL
		}
	}

	u, err := url.Parse(rawURL)
	if err != nil || u == nil || u.Opaque != "" {
		return nil, ErrInvalidURL
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: %q", ErrDisallowedScheme, u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: userinfo not permitted", ErrInvalidURL)
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, ErrInvalidURL
	}

	defaultPort := defaultPortForScheme(scheme)
	port := defaultPort
	if pStr := u.Port(); pStr != "" {
		p, err := strconv.Atoi(pStr)
		if err != nil || p <= 0 || p > 65535 {
			return nil, ErrDisallowedPort
		}
		port = p
	}
	if !g.isPortAllowed(port) {
		return nil, fmt.Errorf("%w: %d", ErrDisallowedPort, port)
	}
	if g.enforceDefaultSchemePort && port != defaultPort {
		return nil, fmt.Errorf("%w: port %d not allowed for scheme %s", ErrDisallowedPort, port, scheme)
	}

	if err := g.validateHostStatic(host); err != nil {
		return nil, err
	}
	return u, nil
}

func (g *Guard) isPortAllowed(port int) bool {
	_, ok := g.allowedPorts[port]
	return ok
}

func (g *Guard) validateHostStatic(host string) error {
	host = strings.ToLower(strings.Trim(host, "."))
	if host == "" {
		return ErrInvalidURL
	}
	for i := 0; i < len(host); i++ {
		if host[i] <= 0x20 || host[i] == 0x7f || host[i] == '\\' {
			return ErrInvalidURL
		}
	}
	if strings.Contains(host, "%") {
		return fmt.Errorf("%w: IPv6 zone identifier not allowed", ErrBlockedIP)
	}
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("%w: reserved local hostname %q", ErrBlockedIP, host)
	}

	// Literal canonical IPv4 or IPv6
	if ip, err := netip.ParseAddr(host); err == nil {
		if !IsPublicAddr(ip) {
			return fmt.Errorf("%w: %s", ErrBlockedIP, ip.String())
		}
		if !g.allowlist.IsEmpty() && !g.allowlist.Allows(host) {
			return fmt.Errorf("%w: %s", ErrDisallowedHost, host)
		}
		return nil
	}

	// Reject non-canonical numeric/octal/hex IPv4 encodings (e.g. 2130706433, 0x7f000001, 0177.0.0.1, 127.1).
	// Valid ICANN domain TLDs are never purely numeric or 0x-hex.
	if isObfuscatedNumericHost(host) {
		return fmt.Errorf("%w: non-canonical numeric IP %q", ErrBlockedIP, host)
	}

	if !g.allowlist.Allows(host) {
		return fmt.Errorf("%w: %s", ErrDisallowedHost, host)
	}
	return nil
}

// DialContext resolves the target hostname, verifies every resolved IP is public, and dials
// the verified IP literal directly so the OS socket never re-resolves DNS (preventing DNS Rebinding).
func (g *Guard) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || !g.isPortAllowed(port) {
		return nil, fmt.Errorf("%w: %s", ErrDisallowedPort, portStr)
	}

	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "."))
	if err := g.validateHostStatic(host); err != nil {
		return nil, err
	}

	// Fast path: host is already a validated public IP literal.
	if ip, err := netip.ParseAddr(host); err == nil {
		pinned := net.JoinHostPort(ip.Unmap().String(), strconv.Itoa(port))
		return g.rawDial(ctx, network, pinned)
	}

	resolved, err := g.lookupIP(ctx, host)
	if err != nil || len(resolved) == 0 {
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrDNSResolution, err)
		}
		return nil, ErrDNSResolution
	}

	// Reject if ANY resolved record is non-public (prevents round-robin / split-answer DNS rebinding).
	validIPs := make([]netip.Addr, 0, len(resolved))
	seen := make(map[netip.Addr]struct{}, len(resolved))
	for _, ip := range resolved {
		if !IsPublicAddr(ip) {
			return nil, fmt.Errorf("%w: %s resolved to %s", ErrBlockedIP, host, ip.String())
		}
		unmapped := ip.Unmap()
		if _, dup := seen[unmapped]; !dup {
			seen[unmapped] = struct{}{}
			validIPs = append(validIPs, unmapped)
		}
	}

	var lastErr error
	for _, ip := range validIPs {
		pinned := net.JoinHostPort(ip.String(), strconv.Itoa(port))
		conn, dialErr := g.rawDial(ctx, network, pinned)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func defaultPortForScheme(scheme string) int {
	if scheme == "https" {
		return 443
	}
	return 80
}

func isObfuscatedNumericHost(host string) bool {
	if strings.Contains(host, ":") {
		// Unparseable colon host
		return true
	}
	labels := strings.Split(host, ".")
	last := labels[len(labels)-1]
	if last == "" {
		return true
	}
	if strings.HasPrefix(last, "0x") && len(last) > 2 {
		allHex := true
		for i := 2; i < len(last); i++ {
			c := last[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				allHex = false
				break
			}
		}
		if allHex {
			return true
		}
	}
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			return false
		}
	}
	return true
}
