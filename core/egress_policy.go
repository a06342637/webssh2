package core

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	egressDNSCacheTTL        = 30 * time.Second
	egressDNSCacheMaxEntries = 1024
	selfNetworkCacheTTL      = 60 * time.Second
	selfIPDetectInterval     = 6 * time.Hour
	selfIPDetectTimeout      = 3 * time.Second
)

// ErrSelfTargetBlocked indicates a connection attempt targeting the WebSSH
// server itself (loopback, local NIC, container host gateway, own public IP,
// or current site hostname). This restriction cannot be disabled by allowlists
// or WEBSSH_BLOCK_PRIVATE_TARGETS=false.
var ErrSelfTargetBlocked = errors.New("blocked self/host target")

// allowLoopbackForTest is strictly gated by testing.Testing() so production
// binaries can never bypass loopback/self-host protection.
var allowLoopbackForTest atomic.Bool

// AllowLoopbackTargetsForTest permits loopback-only fake servers inside unit
// tests without weakening production egress enforcement.
func AllowLoopbackTargetsForTest(t testing.TB) {
	t.Helper()
	if !testing.Testing() {
		panic("AllowLoopbackTargetsForTest may only be called from tests")
	}
	prev := allowLoopbackForTest.Swap(true)
	t.Cleanup(func() { allowLoopbackForTest.Store(prev) })
}

func loopbackTestBypassActive() bool {
	return testing.Testing() && allowLoopbackForTest.Load()
}

type egressRequestContextKey struct{}

type egressRequestInfo struct {
	requestHost string
	localIP     net.IP
}

// WithEgressRequestContext attaches the incoming HTTP request's Host and local
// socket IP so egress validation can unconditionally block attempts to connect
// back to the WebSSH site's own hostname or address.
func WithEgressRequestContext(ctx context.Context, requestHost string, localAddr net.Addr) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	info := egressRequestInfo{
		requestHost: normalizeHostnameForMatch(requestHost),
		localIP:     extractNetAddrIP(localAddr),
	}
	if info.requestHost == "" && info.localIP == nil {
		return ctx
	}
	return context.WithValue(ctx, egressRequestContextKey{}, info)
}

func egressRequestFromContext(ctx context.Context) (egressRequestInfo, bool) {
	if ctx == nil {
		return egressRequestInfo{}, false
	}
	info, ok := ctx.Value(egressRequestContextKey{}).(egressRequestInfo)
	return info, ok
}

// CopyEgressRequestContext preserves request host and local address metadata
// when detaching long-running background jobs (such as directory archiving)
// from an HTTP request's cancellation lifecycle.
func CopyEgressRequestContext(dst, src context.Context) context.Context {
	if dst == nil {
		dst = context.Background()
	}
	if info, ok := egressRequestFromContext(src); ok {
		return context.WithValue(dst, egressRequestContextKey{}, info)
	}
	return dst
}

func extractNetAddrIP(addr net.Addr) net.IP {
	if addr == nil {
		return nil
	}
	switch typed := addr.(type) {
	case *net.TCPAddr:
		return normalizeIP(typed.IP)
	case *net.UDPAddr:
		return normalizeIP(typed.IP)
	case *net.IPAddr:
		return normalizeIP(typed.IP)
	default:
		host := strings.TrimSpace(addr.String())
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		return normalizeIP(net.ParseIP(strings.Trim(host, "[]")))
	}
}

func normalizeIP(ip net.IP) net.IP {
	if ip == nil {
		return nil
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return nil
	}
	addr = addr.Unmap()
	return net.IP(addr.AsSlice())
}

func normalizeHostnameForMatch(raw string) string {
	host := strings.TrimSpace(raw)
	if host == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	} else if strings.HasPrefix(host, "[") {
		if end := strings.LastIndex(host, "]"); end > 0 {
			host = host[1:end]
		}
	} else if strings.Count(host, ":") == 1 {
		if idx := strings.LastIndex(host, ":"); idx > 0 && idx < len(host)-1 {
			if _, err := strconv.Atoi(host[idx+1:]); err == nil {
				host = host[:idx]
			}
		}
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	host = strings.TrimRight(host, ".")
	return strings.ToLower(host)
}

type egressDNSCacheEntry struct {
	ips       []net.IP
	expiresAt time.Time
}

var egressDNSCache = struct {
	mu      sync.RWMutex
	entries map[string]egressDNSCacheEntry
}{
	entries: make(map[string]egressDNSCacheEntry),
}

func lookupEgressHostIPs(ctx context.Context, host string) ([]net.IP, error) {
	key := strings.ToLower(host)
	now := time.Now()

	egressDNSCache.mu.RLock()
	if entry, ok := egressDNSCache.entries[key]; ok && now.Before(entry.expiresAt) {
		cached := make([]net.IP, len(entry.ips))
		copy(cached, entry.ips)
		egressDNSCache.mu.RUnlock()
		return cached, nil
	}
	egressDNSCache.mu.RUnlock()

	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve target host: %w", err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("target host has no IP address")
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		if ip := normalizeIP(addr.IP); ip != nil {
			ips = append(ips, ip)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("target host has no valid IP address")
	}

	egressDNSCache.mu.Lock()
	if len(egressDNSCache.entries) >= egressDNSCacheMaxEntries {
		for k, v := range egressDNSCache.entries {
			if now.After(v.expiresAt) {
				delete(egressDNSCache.entries, k)
			}
		}
		if len(egressDNSCache.entries) >= egressDNSCacheMaxEntries {
			for k := range egressDNSCache.entries {
				delete(egressDNSCache.entries, k)
				break
			}
		}
	}
	stored := make([]net.IP, len(ips))
	copy(stored, ips)
	egressDNSCache.entries[key] = egressDNSCacheEntry{
		ips:       stored,
		expiresAt: now.Add(egressDNSCacheTTL),
	}
	egressDNSCache.mu.Unlock()

	return ips, nil
}

var blockedEgressCIDRs = mustParseEgressCIDRs(
	"0.0.0.0/8",     // "this network" / unspecified block
	"100.64.0.0/10", // carrier-grade NAT and shared address space
	"192.0.0.0/24",  // IETF protocol assignments
	"192.0.2.0/24",  // documentation
	"198.18.0.0/15", // benchmark networks
	"198.51.100.0/24",
	"203.0.113.0/24",
	"240.0.0.0/4",   // reserved IPv4 space
	"2001:db8::/32", // IPv6 documentation
)

func mustParseEgressCIDRs(values ...string) []*net.IPNet {
	networks := make([]*net.IPNet, 0, len(values))
	for _, value := range values {
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			panic(err)
		}
		networks = append(networks, network)
	}
	return networks
}

func blockPrivateTargets() bool {
	raw := strings.TrimSpace(os.Getenv("WEBSSH_BLOCK_PRIVATE_TARGETS"))
	if raw == "" {
		// Hardened default: block all private/internal targets unless explicitly disabled.
		return true
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		// Fail closed if explicitly configured with a malformed value.
		return true
	}
	return parsed
}

type egressAllowlist struct {
	hosts    []string
	ips      []net.IP
	networks []*net.IPNet
}

func (a egressAllowlist) empty() bool {
	return len(a.hosts) == 0 && len(a.ips) == 0 && len(a.networks) == 0
}

func (a egressAllowlist) allowsHost(host string) bool {
	host = normalizeHostnameForMatch(host)
	if host == "" {
		return false
	}
	for _, allowed := range a.hosts {
		if allowed == host {
			return true
		}
	}
	return false
}

func (a egressAllowlist) allowsIP(ip net.IP) bool {
	ip = normalizeIP(ip)
	if ip == nil {
		return false
	}
	for _, allowedIP := range a.ips {
		if allowedIP.Equal(ip) {
			return true
		}
	}
	for _, network := range a.networks {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func parseHostIPList(raw string) egressAllowlist {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return egressAllowlist{}
	}
	var list egressAllowlist
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, network, err := net.ParseCIDR(item); err == nil {
			list.networks = append(list.networks, network)
			continue
		}
		trimmed := strings.Trim(item, "[]")
		if ip := normalizeIP(net.ParseIP(trimmed)); ip != nil {
			list.ips = append(list.ips, ip)
			continue
		}
		if normalized := normalizeHostnameForMatch(item); normalized != "" {
			list.hosts = append(list.hosts, normalized)
		}
	}
	return list
}

func parseEgressAllowlist() egressAllowlist {
	return parseHostIPList(os.Getenv("WEBSSH_ALLOWED_TARGETS"))
}

func parseSelfHostsList() egressAllowlist {
	return parseHostIPList(os.Getenv("WEBSSH_SELF_HOSTS"))
}

var selfNetworkCache = struct {
	mu        sync.Mutex
	ips       []net.IP
	expiresAt time.Time
}{}

func localAndGatewayIPs() []net.IP {
	now := time.Now()
	selfNetworkCache.mu.Lock()
	if now.Before(selfNetworkCache.expiresAt) {
		cached := make([]net.IP, len(selfNetworkCache.ips))
		copy(cached, selfNetworkCache.ips)
		selfNetworkCache.mu.Unlock()
		return cached
	}
	selfNetworkCache.mu.Unlock()

	var collected []net.IP
	seen := make(map[string]struct{})
	addIP := func(ip net.IP) {
		ip = normalizeIP(ip)
		if ip == nil {
			return
		}
		key := ip.String()
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		collected = append(collected, ip)
	}

	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			switch typed := addr.(type) {
			case *net.IPNet:
				addIP(typed.IP)
			case *net.IPAddr:
				addIP(typed.IP)
			}
		}
	}
	for _, gw := range readLinuxDefaultGateways() {
		addIP(gw)
	}

	selfNetworkCache.mu.Lock()
	selfNetworkCache.ips = collected
	selfNetworkCache.expiresAt = now.Add(selfNetworkCacheTTL)
	cached := make([]net.IP, len(collected))
	copy(cached, collected)
	selfNetworkCache.mu.Unlock()
	return cached
}

func readLinuxDefaultGateways() []net.IP {
	var gateways []net.IP
	if f, err := os.Open("/proc/net/route"); err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		first := true
		for scanner.Scan() {
			if first {
				first = false
				continue
			}
			fields := strings.Fields(scanner.Text())
			if len(fields) < 3 || fields[1] != "00000000" || fields[2] == "00000000" {
				continue
			}
			if val, parseErr := strconv.ParseUint(fields[2], 16, 32); parseErr == nil {
				var buf [4]byte
				binary.NativeEndian.PutUint32(buf[:], uint32(val))
				if ip := normalizeIP(net.IPv4(buf[0], buf[1], buf[2], buf[3])); ip != nil {
					gateways = append(gateways, ip)
				}
			}
		}
	}
	if f, err := os.Open("/proc/net/ipv6_route"); err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())
			if len(fields) < 5 {
				continue
			}
			if fields[0] != "00000000000000000000000000000000" || fields[1] != "00" || fields[4] == "00000000000000000000000000000000" {
				continue
			}
			if raw, decErr := hex.DecodeString(fields[4]); decErr == nil && len(raw) == net.IPv6len {
				if ip := normalizeIP(net.IP(raw)); ip != nil {
					gateways = append(gateways, ip)
				}
			}
		}
	}
	return gateways
}

var detectedSelfIPs = struct {
	mu  sync.RWMutex
	ips []net.IP
}{}

func getDetectedSelfIPs() []net.IP {
	detectedSelfIPs.mu.RLock()
	defer detectedSelfIPs.mu.RUnlock()
	if len(detectedSelfIPs.ips) == 0 {
		return nil
	}
	out := make([]net.IP, len(detectedSelfIPs.ips))
	copy(out, detectedSelfIPs.ips)
	return out
}

func setDetectedSelfIPs(ips []net.IP) {
	var cleaned []net.IP
	seen := make(map[string]struct{})
	for _, raw := range ips {
		ip := normalizeIP(raw)
		if ip == nil {
			continue
		}
		key := ip.String()
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		cleaned = append(cleaned, ip)
	}
	detectedSelfIPs.mu.Lock()
	detectedSelfIPs.ips = cleaned
	detectedSelfIPs.mu.Unlock()
}

func autoDetectSelfIPEnabled() bool {
	raw := strings.TrimSpace(os.Getenv("WEBSSH_AUTO_DETECT_SELF_IP"))
	if raw == "" {
		return true
	}
	parsed, err := strconv.ParseBool(raw)
	if err != nil {
		return true
	}
	return parsed
}

// StartSelfIPAutoDetect discovers the hosting machine's own public IPv4/IPv6
// using direct egress (explicitly bypassing WEBSSH_OUTBOUND_PROXY so a proxy
// IP is never misclassified as the host) and registers them in the self-block
// set. Runs asynchronously and silently skips on offline/isolated hosts.
func StartSelfIPAutoDetect(ctx context.Context) {
	if !autoDetectSelfIPEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		detectOnce := func() {
			var found []net.IP
			for _, probe := range []struct {
				network string
				url     string
			}{
				{network: "tcp4", url: "https://api.ipify.org"},
				{network: "tcp6", url: "https://api64.ipify.org"},
			} {
				if ip := probeDirectPublicIP(ctx, probe.network, probe.url); ip != nil {
					found = append(found, ip)
				}
			}
			if len(found) > 0 {
				setDetectedSelfIPs(found)
			}
		}
		detectOnce()
		ticker := time.NewTicker(selfIPDetectInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				detectOnce()
			}
		}
	}()
}

func probeDirectPublicIP(parentCtx context.Context, network, endpoint string) net.IP {
	ctx, cancel := context.WithTimeout(parentCtx, selfIPDetectTimeout)
	defer cancel()
	dialer := &net.Dialer{Timeout: selfIPDetectTimeout}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(dialCtx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(dialCtx, network, addr)
		},
	}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "webssh-self-ip-guard/1.0")
	resp, err := (&http.Client{Transport: transport, Timeout: selfIPDetectTimeout}).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil {
		return nil
	}
	ip := normalizeIP(net.ParseIP(strings.TrimSpace(string(body))))
	if ip == nil || IsBlockedPrivateIP(ip) {
		return nil
	}
	return ip
}

func isStaticSelfHostname(normalizedHost string) bool {
	if normalizedHost == "" {
		return false
	}
	switch normalizedHost {
	case "localhost", "localhost.localdomain", "ip6-localhost", "ip6-loopback", "host.docker.internal", "gateway.docker.internal":
		return true
	}
	if strings.HasSuffix(normalizedHost, ".localhost") || strings.HasSuffix(normalizedHost, ".localhost.localdomain") {
		return true
	}
	if osHost, err := os.Hostname(); err == nil {
		if normOSHost := normalizeHostnameForMatch(osHost); normOSHost != "" && normalizedHost == normOSHost {
			return true
		}
	}
	return false
}

// IsSelfIP reports whether ip points to the WebSSH host itself (loopback,
// unspecified, local network interface, container default gateway, configured
// WEBSSH_SELF_HOSTS, auto-detected host public IP, or incoming request Host).
func IsSelfIP(ctx context.Context, ip net.IP) bool {
	ip = normalizeIP(ip)
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil && ip4[0] == 0 {
		return true
	}
	for _, local := range localAndGatewayIPs() {
		if local.Equal(ip) {
			return true
		}
	}
	for _, pub := range getDetectedSelfIPs() {
		if pub.Equal(ip) {
			return true
		}
	}
	selfList := parseSelfHostsList()
	if selfList.allowsIP(ip) {
		return true
	}
	for _, selfHost := range selfList.hosts {
		if ips, err := lookupEgressHostIPs(ctx, selfHost); err == nil {
			for _, resolved := range ips {
				if resolved.Equal(ip) {
					return true
				}
			}
		}
	}
	if reqInfo, ok := egressRequestFromContext(ctx); ok {
		if reqInfo.localIP != nil && reqInfo.localIP.Equal(ip) {
			return true
		}
		if reqInfo.requestHost != "" {
			if reqIP := normalizeIP(net.ParseIP(reqInfo.requestHost)); reqIP != nil {
				if reqIP.Equal(ip) {
					return true
				}
			} else if ips, err := lookupEgressHostIPs(ctx, reqInfo.requestHost); err == nil {
				for _, resolved := range ips {
					if resolved.Equal(ip) {
						return true
					}
				}
			}
		}
	}
	return false
}

// ValidateSelfTarget unconditionally rejects hostnames or resolved IPs that
// target the WebSSH server itself. It returns the normalized resolved IPs.
func ValidateSelfTarget(ctx context.Context, host string) ([]net.IP, error) {
	normalizedHost := normalizeHostnameForMatch(host)
	if normalizedHost == "" {
		return nil, fmt.Errorf("missing target host")
	}

	bypassLoopback := loopbackTestBypassActive()
	literal := normalizeIP(net.ParseIP(normalizedHost))

	if !(bypassLoopback && literal != nil && literal.IsLoopback()) {
		if isStaticSelfHostname(normalizedHost) {
			log.Printf("[SECURITY][egress_self_blocked] host=%s reason=self_hostname", normalizedHost)
			return nil, fmt.Errorf("%w: target hostname %s refers to the WebSSH host", ErrSelfTargetBlocked, normalizedHost)
		}
		selfList := parseSelfHostsList()
		if selfList.allowsHost(normalizedHost) {
			log.Printf("[SECURITY][egress_self_blocked] host=%s reason=configured_self_host", normalizedHost)
			return nil, fmt.Errorf("%w: target hostname %s is listed in WEBSSH_SELF_HOSTS", ErrSelfTargetBlocked, normalizedHost)
		}
		if reqInfo, ok := egressRequestFromContext(ctx); ok && reqInfo.requestHost != "" && normalizedHost == reqInfo.requestHost {
			log.Printf("[SECURITY][egress_self_blocked] host=%s reason=matches_request_host", normalizedHost)
			return nil, fmt.Errorf("%w: target hostname %s matches current WebSSH site host", ErrSelfTargetBlocked, normalizedHost)
		}
	}

	var ips []net.IP
	if literal != nil {
		ips = []net.IP{literal}
	} else {
		var err error
		ips, err = lookupEgressHostIPs(ctx, normalizedHost)
		if err != nil {
			return nil, err
		}
	}

	deduped := make([]net.IP, 0, len(ips))
	seen := make(map[string]struct{}, len(ips))
	for _, rawIP := range ips {
		ip := normalizeIP(rawIP)
		if ip == nil {
			continue
		}
		if !(bypassLoopback && ip.IsLoopback()) && IsSelfIP(ctx, ip) {
			log.Printf("[SECURITY][egress_self_blocked] host=%s ip=%s reason=self_ip", normalizedHost, ip)
			return nil, fmt.Errorf("%w: target host %s resolves to WebSSH host address %s", ErrSelfTargetBlocked, normalizedHost, ip)
		}
		key := ip.String()
		if _, exists := seen[key]; !exists {
			seen[key] = struct{}{}
			deduped = append(deduped, ip)
		}
	}
	if len(deduped) == 0 {
		return nil, fmt.Errorf("target host has no valid IP address")
	}
	return deduped, nil
}

// IsBlockedPrivateIP reports whether ip belongs to a loopback, private,
// link-local/metadata, multicast, or reserved address block.
func IsBlockedPrivateIP(ip net.IP) bool {
	ip = normalizeIP(ip)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return true
	}
	for _, network := range blockedEgressCIDRs {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func egressIPBlocked(ip net.IP) bool {
	return IsBlockedPrivateIP(ip)
}

// ValidateEgressTarget resolves host and enforces:
//  1. Unconditional self/host-target blocking (cannot be overridden by allowlists
//     or WEBSSH_BLOCK_PRIVATE_TARGETS=false);
//  2. WEBSSH_ALLOWED_TARGETS allowlist (when configured);
//  3. WEBSSH_BLOCK_PRIVATE_TARGETS (enabled by default).
//
// It returns the validated, normalized IPs for DNS pinning.
func ValidateEgressTarget(ctx context.Context, host string) ([]net.IP, error) {
	ips, err := ValidateSelfTarget(ctx, host)
	if err != nil {
		return nil, err
	}

	normalizedHost := normalizeHostnameForMatch(host)
	allowlist := parseEgressAllowlist()
	blockPrivate := blockPrivateTargets()
	bypassLoopback := loopbackTestBypassActive()
	if allowlist.empty() && !blockPrivate {
		return ips, nil
	}

	hostExplicitlyAllowed := allowlist.allowsHost(normalizedHost)
	for _, ip := range ips {
		if bypassLoopback && ip.IsLoopback() {
			continue
		}
		ipExplicitlyAllowed := hostExplicitlyAllowed || allowlist.allowsIP(ip)
		if !allowlist.empty() && !ipExplicitlyAllowed {
			log.Printf("[SECURITY][egress_blocked] host=%s ip=%s reason=not_in_allowlist", normalizedHost, ip)
			return nil, fmt.Errorf("target host %s (%s) is not in WEBSSH_ALLOWED_TARGETS", normalizedHost, ip)
		}
		if blockPrivate && !ipExplicitlyAllowed && egressIPBlocked(ip) {
			log.Printf("[SECURITY][egress_blocked] host=%s ip=%s reason=private_or_internal", normalizedHost, ip)
			return nil, fmt.Errorf("target host resolves to blocked private/internal address %s", ip)
		}
	}
	return ips, nil
}

func interleaveIPFamilies(ips []net.IP) []net.IP {
	if len(ips) <= 1 {
		return ips
	}
	var v6, v4 []net.IP
	for _, ip := range ips {
		if ip.To4() != nil {
			v4 = append(v4, ip)
		} else {
			v6 = append(v6, ip)
		}
	}
	out := make([]net.IP, 0, len(ips))
	for i := 0; i < len(v6) || i < len(v4); i++ {
		if i < len(v6) {
			out = append(out, v6[i])
		}
		if i < len(v4) {
			out = append(out, v4[i])
		}
	}
	return out
}

// DialEgressContext dials network/address while enforcing egress SSRF policies
// and pinning the validated IP address to prevent DNS rebinding. When multiple
// IPs are returned (e.g. dual-stack IPv6+IPv4), it uses Happy Eyeballs parallel
// racing so an unreachable address family never stalls SSH/RDP startup.
func DialEgressContext(ctx context.Context, base *net.Dialer, network, address string) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{}
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := ValidateEgressTarget(ctx, host)
	if err != nil {
		return nil, err
	}
	return dialPinnedIPsContext(ctx, base, network, ips, port)
}

func dialPinnedIPsContext(ctx context.Context, base *net.Dialer, network string, ips []net.IP, port string) (net.Conn, error) {
	if len(ips) == 0 {
		return nil, fmt.Errorf("no validated target IP available")
	}
	if len(ips) == 1 {
		return base.DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
	}

	ordered := interleaveIPFamilies(ips)
	stagger := base.FallbackDelay
	if stagger <= 0 {
		stagger = 100 * time.Millisecond
	}

	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type dialOutcome struct {
		conn net.Conn
		err  error
	}
	results := make(chan dialOutcome, len(ordered))
	started := 0

	startAttempt := func(ip net.IP) {
		started++
		target := net.JoinHostPort(ip.String(), port)
		go func() {
			conn, dialErr := base.DialContext(dialCtx, network, target)
			select {
			case results <- dialOutcome{conn: conn, err: dialErr}:
			case <-dialCtx.Done():
				if conn != nil {
					_ = conn.Close()
				}
			}
		}()
	}

	startAttempt(ordered[0])
	completed := 0
	var lastErr error
	timer := time.NewTimer(stagger)
	defer timer.Stop()

	for completed < len(ordered) {
		if started < len(ordered) {
			select {
			case res := <-results:
				completed++
				if res.err == nil && res.conn != nil {
					cancel()
					return res.conn, nil
				}
				if res.err != nil {
					lastErr = res.err
				}
				// Previous attempt failed fast; launch next candidate immediately.
				if started < len(ordered) {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					startAttempt(ordered[started])
					if started < len(ordered) {
						timer.Reset(stagger)
					}
				}
			case <-timer.C:
				startAttempt(ordered[started])
				if started < len(ordered) {
					timer.Reset(stagger)
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else {
			select {
			case res := <-results:
				completed++
				if res.err == nil && res.conn != nil {
					cancel()
					return res.conn, nil
				}
				if res.err != nil {
					lastErr = res.err
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return nil, lastErr
}

// egressContextDialer adapts a *net.Dialer to proxy.ContextDialer so SOCKS5
// proxy connections also enforce WEBSSH_BLOCK_PRIVATE_TARGETS / WEBSSH_ALLOWED_TARGETS.
type egressContextDialer struct {
	base *net.Dialer
}

func (d egressContextDialer) Dial(network, addr string) (net.Conn, error) {
	return DialEgressContext(context.Background(), d.base, network, addr)
}

func (d egressContextDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return DialEgressContext(ctx, d.base, network, addr)
}
