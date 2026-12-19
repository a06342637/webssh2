package core

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// ErrOutboundProxyRequired is returned when WEBSSH_REQUIRE_OUTBOUND_PROXY=true
// but no WEBSSH_OUTBOUND_PROXY is configured.
var ErrOutboundProxyRequired = errors.New("outbound proxy required")

// ErrOutboundProxyUnavailable is returned when the configured server outbound
// proxy cannot be parsed or reached, preventing silent fallback to direct dial.
var ErrOutboundProxyUnavailable = errors.New("outbound proxy unavailable")

type outboundProxyConfig struct {
	enabled  bool
	scheme   string
	host     string
	addr     string
	username string
	password string
}

func requireOutboundProxy() bool {
	raw := strings.TrimSpace(os.Getenv("WEBSSH_REQUIRE_OUTBOUND_PROXY"))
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

func parseOutboundProxyConfig() (outboundProxyConfig, error) {
	raw := strings.TrimSpace(os.Getenv("WEBSSH_OUTBOUND_PROXY"))
	if raw == "" {
		return outboundProxyConfig{}, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return outboundProxyConfig{}, fmt.Errorf("invalid WEBSSH_OUTBOUND_PROXY: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	switch scheme {
	case "socks5", "socks5h", "http", "https":
	default:
		return outboundProxyConfig{}, fmt.Errorf("invalid WEBSSH_OUTBOUND_PROXY: unsupported scheme %q (supported: socks5, socks5h, http, https)", scheme)
	}
	host := strings.TrimSpace(parsed.Hostname())
	if host == "" {
		return outboundProxyConfig{}, fmt.Errorf("invalid WEBSSH_OUTBOUND_PROXY: missing proxy host")
	}
	port := strings.TrimSpace(parsed.Port())
	if port == "" {
		switch scheme {
		case "socks5", "socks5h":
			port = "1080"
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	} else {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return outboundProxyConfig{}, fmt.Errorf("invalid WEBSSH_OUTBOUND_PROXY: invalid port %q", port)
		}
	}
	var user, pass string
	if parsed.User != nil {
		user = parsed.User.Username()
		pass, _ = parsed.User.Password()
	}
	return outboundProxyConfig{
		enabled:  true,
		scheme:   scheme,
		host:     host,
		addr:     net.JoinHostPort(host, port),
		username: user,
		password: pass,
	}, nil
}

func (c outboundProxyConfig) socksAuth() *proxy.Auth {
	if c.username == "" && c.password == "" {
		return nil
	}
	return &proxy.Auth{User: c.username, Password: c.password}
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func dialHTTPConnectProxy(ctx context.Context, base *net.Dialer, cfg outboundProxyConfig, targetAddr string) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{Timeout: sshConnectTimeout, KeepAlive: 30 * time.Second}
	}
	rawConn, err := base.DialContext(ctx, "tcp", cfg.addr)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to reach HTTP proxy %s: %v", ErrOutboundProxyUnavailable, cfg.addr, err)
	}
	conn := rawConn
	closeOnCancel := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
	handshakeCompleted := false
	defer func() {
		closeOnCancel()
		if !handshakeCompleted {
			_ = conn.Close()
		}
	}()

	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		timeout := base.Timeout
		if timeout <= 0 {
			timeout = sshConnectTimeout
		}
		deadline = time.Now().Add(timeout)
	}
	_ = conn.SetDeadline(deadline)

	if cfg.scheme == "https" {
		tlsConn := tls.Client(rawConn, &tls.Config{
			ServerName: cfg.host,
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("%w: HTTPS proxy TLS handshake with %s failed: %v", ErrOutboundProxyUnavailable, cfg.addr, err)
		}
		conn = tlsConn
	}

	var reqBuilder strings.Builder
	reqBuilder.WriteString("CONNECT ")
	reqBuilder.WriteString(targetAddr)
	reqBuilder.WriteString(" HTTP/1.1\r\nHost: ")
	reqBuilder.WriteString(targetAddr)
	reqBuilder.WriteString("\r\nProxy-Connection: Keep-Alive\r\n")
	if cfg.username != "" || cfg.password != "" {
		token := base64.StdEncoding.EncodeToString([]byte(cfg.username + ":" + cfg.password))
		reqBuilder.WriteString("Proxy-Authorization: Basic ")
		reqBuilder.WriteString(token)
		reqBuilder.WriteString("\r\n")
	}
	reqBuilder.WriteString("\r\n")
	if err := writeAll(conn, []byte(reqBuilder.String())); err != nil {
		return nil, fmt.Errorf("%w: send HTTP CONNECT to %s failed: %v", ErrOutboundProxyUnavailable, cfg.addr, err)
	}

	br := bufio.NewReader(conn)
	connectReq := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: targetAddr}}
	resp, err := http.ReadResponse(br, connectReq)
	if err != nil {
		return nil, fmt.Errorf("%w: read HTTP CONNECT response from %s failed: %v", ErrOutboundProxyUnavailable, cfg.addr, err)
	}
	// On 200 Connection Established, everything after the header terminator is
	// raw tunneled traffic (e.g. the remote SSH server's immediate banner).
	// Never drain resp.Body here or it would swallow tunnel bytes and block until EOF.
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: HTTP proxy %s rejected CONNECT %s with %s", ErrOutboundProxyUnavailable, cfg.addr, targetAddr, resp.Status)
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("%w: clear proxy deadline: %v", ErrOutboundProxyUnavailable, err)
	}
	handshakeCompleted = true
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: br}, nil
	}
	return conn, nil
}

func isSOCKS5TargetSideError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	// If dialing the proxy server itself failed ("dial tcp ..."), it's a proxy outage.
	if !strings.Contains(lower, "socks connect") || strings.Contains(lower, "dial tcp") {
		return false
	}
	return strings.Contains(lower, "host unreachable") ||
		strings.Contains(lower, "network unreachable") ||
		strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "ttl expired") ||
		strings.Contains(lower, "connection not allowed")
}

func dialSingleViaOutboundProxy(ctx context.Context, base *net.Dialer, cfg outboundProxyConfig, network, targetAddr string) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{Timeout: sshConnectTimeout, KeepAlive: 30 * time.Second}
	}
	switch cfg.scheme {
	case "socks5", "socks5h":
		d, err := proxy.SOCKS5("tcp", cfg.addr, cfg.socksAuth(), base)
		if err != nil {
			return nil, fmt.Errorf("%w: create SOCKS5 proxy %s: %v", ErrOutboundProxyUnavailable, cfg.addr, err)
		}
		ctxDialer, ok := d.(proxy.ContextDialer)
		if !ok {
			return nil, fmt.Errorf("%w: SOCKS5 proxy does not support context dialing", ErrOutboundProxyUnavailable)
		}
		conn, err := ctxDialer.DialContext(ctx, network, targetAddr)
		if err != nil {
			if isSOCKS5TargetSideError(err) {
				return nil, fmt.Errorf("via outbound proxy %s -> %s: %w", cfg.addr, targetAddr, err)
			}
			return nil, fmt.Errorf("%w: SOCKS5 proxy %s -> %s: %v", ErrOutboundProxyUnavailable, cfg.addr, targetAddr, err)
		}
		return conn, nil
	case "http", "https":
		return dialHTTPConnectProxy(ctx, base, cfg, targetAddr)
	default:
		return nil, fmt.Errorf("%w: unsupported proxy scheme %q", ErrOutboundProxyUnavailable, cfg.scheme)
	}
}

// DialOutboundContext validates the destination against self-target and egress
// policies, then dials the pinned target IPs through WEBSSH_OUTBOUND_PROXY when
// configured (or direct when unconfigured and WEBSSH_REQUIRE_OUTBOUND_PROXY is false).
// It never falls back to direct dialing when an outbound proxy is configured or required.
func DialOutboundContext(ctx context.Context, base *net.Dialer, network, address string) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{Timeout: sshConnectTimeout, KeepAlive: 30 * time.Second}
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := ValidateEgressTarget(ctx, host)
	if err != nil {
		return nil, err
	}

	cfg, cfgErr := parseOutboundProxyConfig()
	if cfgErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrOutboundProxyUnavailable, cfgErr)
	}
	if !cfg.enabled {
		if requireOutboundProxy() {
			return nil, fmt.Errorf("%w: WEBSSH_REQUIRE_OUTBOUND_PROXY is enabled but WEBSSH_OUTBOUND_PROXY is empty", ErrOutboundProxyRequired)
		}
		return dialPinnedIPsContext(ctx, base, network, ips, port)
	}

	ordered := interleaveIPFamilies(ips)
	return dialOrderedViaOutboundProxy(ctx, base, cfg, network, ordered, port)
}

func dialOrderedViaOutboundProxy(ctx context.Context, base *net.Dialer, cfg outboundProxyConfig, network string, ordered []net.IP, port string) (net.Conn, error) {
	var lastErr error
	for i, ip := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target := net.JoinHostPort(ip.String(), port)
		attemptCtx := ctx
		var cancelAttempt context.CancelFunc
		// When multiple address families are available, cap non-final attempts
		// so a blackholed IPv6 route through a proxy cannot consume the entire
		// connection budget before trying IPv4.
		if len(ordered) > 1 && i < len(ordered)-1 {
			attemptCtx, cancelAttempt = context.WithTimeout(ctx, 5*time.Second)
		}
		conn, dialErr := dialSingleViaOutboundProxy(attemptCtx, base, cfg, network, target)
		if cancelAttempt != nil {
			cancelAttempt()
		}
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

// DialValidatedIPsViaOutboundProxy dials an already-validated set of pinned
// destination IPs while strictly honoring WEBSSH_OUTBOUND_PROXY and
// WEBSSH_REQUIRE_OUTBOUND_PROXY (never falling back to direct dial when an
// outbound proxy is configured or required).
func DialValidatedIPsViaOutboundProxy(ctx context.Context, base *net.Dialer, network string, ips []net.IP, port string) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{Timeout: sshConnectTimeout, KeepAlive: 30 * time.Second}
	}
	cfg, cfgErr := parseOutboundProxyConfig()
	if cfgErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrOutboundProxyUnavailable, cfgErr)
	}
	if !cfg.enabled {
		if requireOutboundProxy() {
			return nil, fmt.Errorf("%w: WEBSSH_REQUIRE_OUTBOUND_PROXY is enabled but WEBSSH_OUTBOUND_PROXY is empty", ErrOutboundProxyRequired)
		}
		return dialPinnedIPsContext(ctx, base, network, ips, port)
	}
	return dialOrderedViaOutboundProxy(ctx, base, cfg, network, interleaveIPFamilies(ips), port)
}

// outboundContextDialer adapts DialOutboundContext to proxy.ContextDialer so
// user-supplied SOCKS5 proxies both pass self/egress checks and chain through
// WEBSSH_OUTBOUND_PROXY when configured.
type outboundContextDialer struct {
	base *net.Dialer
}

func (d outboundContextDialer) Dial(network, addr string) (net.Conn, error) {
	return DialOutboundContext(context.Background(), d.base, network, addr)
}

func (d outboundContextDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return DialOutboundContext(ctx, d.base, network, addr)
}

// dialViaUserSocks5Context validates and pins the final destination IPs (preventing
// DNS rebinding through user proxies), validates the user proxy host, and dials
// through WEBSSH_OUTBOUND_PROXY (if configured) -> user SOCKS5 -> pinned target IP.
func dialViaUserSocks5Context(ctx context.Context, base *net.Dialer, proxyHost string, proxyPort int, proxyUser, proxyPass, targetHost string, targetPort int) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{Timeout: sshConnectTimeout, KeepAlive: 30 * time.Second}
	}
	targetIPs, err := ValidateEgressTarget(ctx, targetHost)
	if err != nil {
		return nil, fmt.Errorf("blocked target host: %w", err)
	}
	if proxyPort == 0 {
		proxyPort = 1080
	}
	proxyAddr := net.JoinHostPort(proxyHost, strconv.Itoa(proxyPort))
	var proxyAuth *proxy.Auth
	if strings.TrimSpace(proxyUser) != "" || proxyPass != "" {
		proxyAuth = &proxy.Auth{User: proxyUser, Password: proxyPass}
	}
	dialer, err := proxy.SOCKS5("tcp", proxyAddr, proxyAuth, outboundContextDialer{base: base})
	if err != nil {
		return nil, fmt.Errorf("failed to create socks5 proxy: %v", err)
	}
	contextDialer, ok := dialer.(proxy.ContextDialer)
	if !ok {
		return nil, fmt.Errorf("socks5 proxy does not support bounded dialing")
	}

	ordered := interleaveIPFamilies(targetIPs)
	portStr := strconv.Itoa(targetPort)
	var lastErr error
	for _, ip := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pinnedAddr := net.JoinHostPort(ip.String(), portStr)
		conn, dialErr := contextDialer.DialContext(ctx, "tcp", pinnedAddr)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}
