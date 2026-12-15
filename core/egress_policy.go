package core

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
)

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

func egressIPBlocked(ip net.IP) bool {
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
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve target host: %w", err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("target host has no IP address")
		}
		ips = make([]net.IP, 0, len(addrs))
		for _, addr := range addrs {
			ips = append(ips, addr.IP)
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

// DialEgressContext dials network/address while enforcing egress SSRF policies
// and pinning the validated IP address to prevent DNS rebinding.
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
	var lastErr error
	for _, ip := range ips {
		conn, dialErr := base.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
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
