package core

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	egressDNSCacheTTL        = 30 * time.Second
	egressDNSCacheMaxEntries = 1024
)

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
		ips = append(ips, addr.IP)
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
		return false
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
	host = strings.ToLower(strings.TrimSpace(host))
	for _, allowed := range a.hosts {
		if allowed == host {
			return true
		}
	}
	return false
}

func (a egressAllowlist) allowsIP(ip net.IP) bool {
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

func parseEgressAllowlist() egressAllowlist {
	raw := strings.TrimSpace(os.Getenv("WEBSSH_ALLOWED_TARGETS"))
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
		if ip := net.ParseIP(trimmed); ip != nil {
			list.ips = append(list.ips, ip)
			continue
		}
		list.hosts = append(list.hosts, strings.ToLower(item))
	}
	return list
}

// IsBlockedPrivateIP reports whether ip belongs to a loopback, private,
// link-local/metadata, multicast, or reserved address block.
func IsBlockedPrivateIP(ip net.IP) bool {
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

// ValidateEgressTarget resolves host and enforces WEBSSH_ALLOWED_TARGETS and
// WEBSSH_BLOCK_PRIVATE_TARGETS. It returns the validated IPs for DNS pinning.
func ValidateEgressTarget(ctx context.Context, host string) ([]net.IP, error) {
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" {
		return nil, fmt.Errorf("missing target host")
	}

	allowlist := parseEgressAllowlist()
	blockPrivate := blockPrivateTargets()
	if allowlist.empty() && !blockPrivate {
		return nil, nil
	}

	var ips []net.IP
	if literal := net.ParseIP(host); literal != nil {
		ips = []net.IP{literal}
	} else {
		var err error
		ips, err = lookupEgressHostIPs(ctx, host)
		if err != nil {
			return nil, err
		}
	}

	hostExplicitlyAllowed := allowlist.allowsHost(host)
	for _, ip := range ips {
		ipExplicitlyAllowed := hostExplicitlyAllowed || allowlist.allowsIP(ip)
		if !allowlist.empty() && !ipExplicitlyAllowed {
			log.Printf("[SECURITY][egress_blocked] host=%s ip=%s reason=not_in_allowlist", host, ip)
			return nil, fmt.Errorf("target host %s (%s) is not in WEBSSH_ALLOWED_TARGETS", host, ip)
		}
		if blockPrivate && !ipExplicitlyAllowed && egressIPBlocked(ip) {
			log.Printf("[SECURITY][egress_blocked] host=%s ip=%s reason=private_or_internal", host, ip)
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
	if len(ips) == 0 {
		return base.DialContext(ctx, network, address)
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
