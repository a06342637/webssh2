package controller

import (
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const maxAuthRateEntries = 4096

type rateWindow struct {
	Started time.Time
	Count   int
}

type circuitState struct {
	Violations   int
	WindowStart  time.Time
	BlockedUntil time.Time
}

const (
	circuitTripViolations = 3
	circuitViolationWin   = 15 * time.Minute
	circuitBlockDuration  = 15 * time.Minute
)

var authRateLimiter = struct {
	sync.Mutex
	Entries  map[string]rateWindow
	Circuits map[string]circuitState
}{
	Entries:  make(map[string]rateWindow),
	Circuits: make(map[string]circuitState),
}

func envPositiveInt(name string, fallback int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || value < 1 {
		return fallback
	}
	return value
}

func maxAccountCount() int   { return envPositiveInt("WEBSSH_MAX_ACCOUNTS", 200) }
func maxActiveSessions() int { return envPositiveInt("WEBSSH_MAX_SESSIONS_PER_USER", 20) }

func parseRequestIP(raw string) net.IP {
	raw = strings.TrimSpace(strings.Trim(raw, `"`))
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	return net.ParseIP(raw)
}

func trustedProxyNetworks() []*net.IPNet {
	var networks []*net.IPNet
	for _, raw := range strings.Split(os.Getenv("WEBSSH_TRUSTED_PROXIES"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if _, network, err := net.ParseCIDR(raw); err == nil {
			networks = append(networks, network)
			continue
		}
		if ip := net.ParseIP(raw); ip != nil {
			bits := 128
			if ip.To4() != nil {
				ip = ip.To4()
				bits = 32
			}
			networks = append(networks, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return networks
}

func trustedProxyIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	for _, network := range trustedProxyNetworks() {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func forwardedIPs(raw string) ([]net.IP, bool) {
	parts := strings.Split(raw, ",")
	ips := make([]net.IP, 0, len(parts))
	for _, part := range parts {
		ip := parseRequestIP(part)
		if ip == nil {
			return nil, false
		}
		ips = append(ips, ip)
	}
	return ips, len(ips) > 0
}

func requestIP(c *gin.Context) string {
	peer := parseRequestIP(c.Request.RemoteAddr)
	if peer == nil {
		return strings.TrimSpace(c.Request.RemoteAddr)
	}
	if !trustedProxyIP(peer) {
		return peer.String()
	}

	if forwardedValues := c.Request.Header.Values("X-Forwarded-For"); len(forwardedValues) > 0 {
		rawForwarded := strings.TrimSpace(strings.Join(forwardedValues, ","))
		if rawForwarded != "" {
			if chain, ok := forwardedIPs(rawForwarded); ok {
				client := peer
				for i := len(chain) - 1; i >= 0 && trustedProxyIP(client); i-- {
					client = chain[i]
				}
				return client.String()
			}
			// A malformed chain is not partially trusted.
			return peer.String()
		}
	}
	if realIP := parseRequestIP(c.GetHeader("X-Real-IP")); realIP != nil {
		return realIP.String()
	}
	return peer.String()
}

func allowAuthAttempt(c *gin.Context, kind string, limit int, window time.Duration) bool {
	now := time.Now()
	clientIP := requestIP(c)
	key := kind + ":" + clientIP
	authRateLimiter.Lock()
	defer authRateLimiter.Unlock()
	if authRateLimiter.Circuits == nil {
		authRateLimiter.Circuits = make(map[string]circuitState)
	}
	if cs, exists := authRateLimiter.Circuits[clientIP]; exists && now.Before(cs.BlockedUntil) {
		retryAfter := int(time.Until(cs.BlockedUntil).Seconds()) + 1
		c.Header("Retry-After", strconv.Itoa(retryAfter))
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "msg": "检测到异常高频请求，已触发安全熔断保护，请稍后再试"})
		return false
	}
	if _, exists := authRateLimiter.Entries[key]; !exists && len(authRateLimiter.Entries) >= maxAuthRateEntries {
		for itemKey, item := range authRateLimiter.Entries {
			if now.Sub(item.Started) >= time.Hour {
				delete(authRateLimiter.Entries, itemKey)
			}
		}
		if len(authRateLimiter.Entries) >= maxAuthRateEntries {
			oldestKey := ""
			var oldestStarted time.Time
			for itemKey, item := range authRateLimiter.Entries {
				if oldestKey == "" || item.Started.Before(oldestStarted) {
					oldestKey = itemKey
					oldestStarted = item.Started
				}
			}
			delete(authRateLimiter.Entries, oldestKey)
		}
	}
	entry := authRateLimiter.Entries[key]
	if entry.Started.IsZero() || now.Sub(entry.Started) >= window {
		entry = rateWindow{Started: now, Count: 0}
	}
	entry.Count++
	authRateLimiter.Entries[key] = entry
	if entry.Count > limit {
		log.Printf("[SECURITY][rate_limit] kind=%s ip=%s count=%d limit=%d", kind, clientIP, entry.Count, limit)
		cs := authRateLimiter.Circuits[clientIP]
		if cs.WindowStart.IsZero() || now.Sub(cs.WindowStart) >= circuitViolationWin {
			cs = circuitState{WindowStart: now}
		}
		cs.Violations++
		if cs.Violations >= circuitTripViolations {
			cs.BlockedUntil = now.Add(circuitBlockDuration)
			cs.Violations = 0
			log.Printf("[SECURITY][circuit_breaker_tripped] ip=%s kind=%s block_minutes=%d", clientIP, kind, int(circuitBlockDuration/time.Minute))
		}
		if _, exists := authRateLimiter.Circuits[clientIP]; !exists && len(authRateLimiter.Circuits) >= maxAuthRateEntries {
			for ipKey, state := range authRateLimiter.Circuits {
				if now.After(state.BlockedUntil) && now.Sub(state.WindowStart) >= circuitViolationWin {
					delete(authRateLimiter.Circuits, ipKey)
				}
			}
			if len(authRateLimiter.Circuits) >= maxAuthRateEntries {
				oldestIP := ""
				var oldestTime time.Time
				for ipKey, state := range authRateLimiter.Circuits {
					if oldestIP == "" || state.WindowStart.Before(oldestTime) {
						oldestIP = ipKey
						oldestTime = state.WindowStart
					}
				}
				delete(authRateLimiter.Circuits, oldestIP)
			}
		}
		authRateLimiter.Circuits[clientIP] = cs
		c.Header("Retry-After", strconv.Itoa(int(time.Until(entry.Started.Add(window)).Seconds())+1))
		c.JSON(http.StatusTooManyRequests, gin.H{"ok": false, "msg": "请求过于频繁，请稍后再试"})
		return false
	}
	return true
}

func AllowBasicAuthAttempt(c *gin.Context) bool {
	if allowAuthAttempt(c, "basic-auth", 30, 5*time.Minute) {
		return true
	}
	c.Abort()
	return false
}

func AllowGatewayProbeAttempt(c *gin.Context) bool {
	if allowAuthAttempt(c, "gateway-probe", 30, time.Minute) {
		return true
	}
	c.Abort()
	return false
}

func AllowTerminalConnectAttempt(c *gin.Context) bool {
	if allowAuthAttempt(c, "term-connect", 60, time.Minute) {
		return true
	}
	c.Abort()
	return false
}

// activeTunnelQuota enforces a unified per-IP and global cap on concurrent
// long-lived WebSocket/SSH/RDP tunnels to prevent FD and memory exhaustion.
var activeTunnelQuota = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

func maxActiveTunnelsPerIP() int { return envPositiveInt("WEBSSH_MAX_TUNNELS_PER_IP", 10) }
func maxActiveTunnelsGlobal() int { return envPositiveInt("WEBSSH_MAX_TUNNELS_GLOBAL", 128) }

func AcquireActiveTunnelSlot(clientIP string) (func(), bool) {
	if runtimeShuttingDown.Load() {
		return nil, false
	}
	perIP := maxActiveTunnelsPerIP()
	global := maxActiveTunnelsGlobal()

	activeTunnelQuota.Lock()
	if activeTunnelQuota.Total >= global || activeTunnelQuota.Clients[clientIP] >= perIP {
		curClient := activeTunnelQuota.Clients[clientIP]
		curTotal := activeTunnelQuota.Total
		activeTunnelQuota.Unlock()
		log.Printf("[SECURITY][tunnel_quota_exceeded] ip=%s ip_active=%d ip_limit=%d total=%d global_limit=%d", clientIP, curClient, perIP, curTotal, global)
		return nil, false
	}
	activeTunnelQuota.Total++
	activeTunnelQuota.Clients[clientIP]++
	activeTunnelQuota.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			activeTunnelQuota.Lock()
			activeTunnelQuota.Total--
			activeTunnelQuota.Clients[clientIP]--
			if activeTunnelQuota.Clients[clientIP] <= 0 {
				delete(activeTunnelQuota.Clients, clientIP)
			}
			activeTunnelQuota.Unlock()
		})
	}, true
}
