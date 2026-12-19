package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"webssh/core"

	"github.com/gin-gonic/gin"
)

const (
	warpTraceIPv4URL = "https://1.1.1.1/cdn-cgi/trace"
	warpTraceIPv6URL = "https://[2606:4700:4700::1111]/cdn-cgi/trace"
	warpProbeTimeout = 8 * time.Second
)

type warpTraceInfo struct {
	IP   string `json:"ip"`
	Warp string `json:"warp"`
	Colo string `json:"colo"`
	Loc  string `json:"loc"`
}

// WarpEgressStatus 描述当前服务端出口（Cloudflare WARP / 自定义代理 / 本地直连）的实时探测结果。
type WarpEgressStatus struct {
	Mode          string `json:"mode"`
	ProxyEnabled  bool   `json:"proxyEnabled"`
	ProxyRequired bool   `json:"proxyRequired"`
	ProxyScheme   string `json:"proxyScheme,omitempty"`
	ProxyHost     string `json:"proxyHost,omitempty"`
	WarpState     string `json:"warpState"`
	IPv4          string `json:"ipv4"`
	IPv6          string `json:"ipv6"`
	Colo          string `json:"colo"`
	Loc           string `json:"loc"`
	LatencyMs     int64  `json:"latencyMs"`
	CheckedAt     string `json:"checkedAt"`
	CanRotate     bool   `json:"canRotate"`
	RotateHint    string `json:"rotateHint,omitempty"`
	Error         string `json:"error,omitempty"`
}

var (
	warpRotateMu sync.Mutex

	// 可在测试中替换的钩子，默认使用真实的代理探测和 Docker CLI。
	warpProbeTraceFn = probeCloudflareTrace
	warpDockerExecFn = func(ctx context.Context, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "docker", args...)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	warpDockerSocketExistsFn = func() bool {
		_, err := os.Stat("/var/run/docker.sock")
		return err == nil
	}
	warpSleepFn = func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
)

func warpContainerName() string {
	if v := strings.TrimSpace(os.Getenv("WEBSSH_WARP_CONTAINER")); v != "" {
		return v
	}
	return "webssh-warp"
}

func resolveEgressModeInfo() (mode string, proxyEnabled bool, proxyRequired bool, proxyScheme string, proxyHost string) {
	rawProxy := strings.TrimSpace(os.Getenv("WEBSSH_OUTBOUND_PROXY"))
	rawReq := strings.TrimSpace(os.Getenv("WEBSSH_REQUIRE_OUTBOUND_PROXY"))
	if rawReq != "" {
		if parsed, err := strconv.ParseBool(rawReq); err == nil {
			proxyRequired = parsed
		} else {
			proxyRequired = true
		}
	}
	if rawProxy != "" {
		proxyEnabled = true
		if parsed, err := url.Parse(rawProxy); err == nil {
			proxyScheme = strings.ToLower(strings.TrimSpace(parsed.Scheme))
			proxyHost = strings.TrimSpace(parsed.Hostname())
		}
	}
	rawMode := strings.ToLower(strings.TrimSpace(os.Getenv("WEBSSH_EGRESS_MODE")))
	switch rawMode {
	case "cf", "warp":
		mode = "warp"
	case "local", "direct":
		mode = "local"
	case "proxy":
		mode = "proxy"
	default:
		if proxyEnabled {
			if strings.Contains(strings.ToLower(proxyHost), "warp") {
				mode = "warp"
			} else {
				mode = "proxy"
			}
		} else {
			mode = "local"
		}
	}
	return mode, proxyEnabled, proxyRequired, proxyScheme, proxyHost
}

func parseCloudflareTrace(body string) warpTraceInfo {
	var info warpTraceInfo
	scanner := bufio.NewScanner(strings.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "ip":
			info.IP = val
		case "warp":
			info.Warp = val
		case "colo":
			info.Colo = val
		case "loc":
			info.Loc = val
		}
	}
	return info
}

func probeCloudflareTrace(ctx context.Context, targetURL string) (warpTraceInfo, error) {
	dialer := &net.Dialer{
		Timeout:   warpProbeTimeout,
		KeepAlive: 15 * time.Second,
	}
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			return core.DialOutboundContext(dialCtx, dialer, network, addr)
		},
		ForceAttemptHTTP2:     false,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   6 * time.Second,
		ResponseHeaderTimeout: 6 * time.Second,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		Timeout:   warpProbeTimeout,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return warpTraceInfo{}, err
	}
	req.Header.Set("User-Agent", "WebSSH-Egress-Probe/"+AppVersion)

	resp, err := client.Do(req)
	if err != nil {
		return warpTraceInfo{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return warpTraceInfo{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return warpTraceInfo{}, err
	}
	return parseCloudflareTrace(string(raw)), nil
}

func collectWarpEgressStatus(ctx context.Context, isAdmin bool) WarpEgressStatus {
	mode, proxyEnabled, proxyRequired, proxyScheme, proxyHost := resolveEgressModeInfo()
	status := WarpEgressStatus{
		Mode:          mode,
		ProxyEnabled:  proxyEnabled,
		ProxyRequired: proxyRequired,
		ProxyScheme:   proxyScheme,
		ProxyHost:     proxyHost,
		WarpState:     "unknown",
		CheckedAt:     time.Now().UTC().Format(time.RFC3339),
	}

	// 判断是否支持在线更换 WARP 出口 IP（仅管理员可见并可触发）。
	hasDockerSock := warpDockerSocketExistsFn()
	if isAdmin {
		if mode == "warp" && hasDockerSock {
			status.CanRotate = true
		} else if mode != "warp" {
			status.RotateHint = "当前未启用 Cloudflare WARP 出口模式"
		} else {
			status.RotateHint = "需要挂载 Docker Socket（docker-compose.update.yml 或 /var/run/docker.sock）才能在线更换 WARP IP"
		}
	}

	start := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, warpProbeTimeout)
	defer cancel()

	var (
		wg          sync.WaitGroup
		v4Info      warpTraceInfo
		v6Info      warpTraceInfo
		v4Err       error
		v6Err       error
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		v4Info, v4Err = warpProbeTraceFn(probeCtx, warpTraceIPv4URL)
	}()
	go func() {
		defer wg.Done()
		v6Info, v6Err = warpProbeTraceFn(probeCtx, warpTraceIPv6URL)
	}()
	wg.Wait()

	status.LatencyMs = time.Since(start).Milliseconds()

	if v4Err == nil {
		status.IPv4 = v4Info.IP
		if v4Info.Warp != "" {
			status.WarpState = v4Info.Warp
		}
		if v4Info.Colo != "" {
			status.Colo = v4Info.Colo
		}
		if v4Info.Loc != "" {
			status.Loc = v4Info.Loc
		}
	}
	if v6Err == nil {
		status.IPv6 = v6Info.IP
		if status.WarpState == "unknown" && v6Info.Warp != "" {
			status.WarpState = v6Info.Warp
		}
		if status.Colo == "" && v6Info.Colo != "" {
			status.Colo = v6Info.Colo
		}
		if status.Loc == "" && v6Info.Loc != "" {
			status.Loc = v6Info.Loc
		}
	}

	if v4Err != nil && v6Err != nil {
		status.WarpState = "error"
		status.Error = summarizeWarpProbeError(v4Err, v6Err)
	}

	return status
}

func summarizeWarpProbeError(v4Err, v6Err error) string {
	err := v4Err
	if err == nil {
		err = v6Err
	}
	if err == nil {
		return ""
	}
	if errors.Is(err, core.ErrOutboundProxyRequired) {
		return "已开启强制出口代理，但未配置 WEBSSH_OUTBOUND_PROXY"
	}
	if errors.Is(err, core.ErrOutboundProxyUnavailable) {
		return "WARP / 出口代理当前不可达，请检查容器状态"
	}
	msg := strings.TrimSpace(err.Error())
	if len(msg) > 160 {
		msg = msg[:160] + "..."
	}
	return msg
}

func isCurrentUserAdmin(c *gin.Context) bool {
	username, ok := currentAccount(c)
	if !ok {
		return false
	}
	accountStore.mu.RLock()
	defer accountStore.mu.RUnlock()
	return accountStore.db.Users[username].IsAdmin
}

// WarpEgressStatusHandler 检测当前服务端出口 IP 与 Cloudflare WARP 状态。
// 所有可访问页面的用户均可检测，但仅管理员会获得 canRotate=true。
func WarpEgressStatusHandler(c *gin.Context) {
	isAdmin := isCurrentUserAdmin(c)
	status := collectWarpEgressStatus(c.Request.Context(), isAdmin)
	c.JSON(http.StatusOK, gin.H{
		"ok":   true,
		"data": status,
	})
}

// AdminWarpRotateHandler 仅管理员可调用：触发 Cloudflare WARP 容器重新连接/更换出口 IP，
// 等待 WARP 隧道恢复后返回最新的出口 IP 状态。
func AdminWarpRotateHandler(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}

	mode, _, _, _, _ := resolveEgressModeInfo()
	if mode != "warp" {
		c.JSON(http.StatusBadRequest, gin.H{
			"ok":  false,
			"msg": "当前未处于 Cloudflare WARP 出口模式，无法更换 WARP 出口 IP",
		})
		return
	}
	if !warpDockerSocketExistsFn() {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"ok":  false,
			"msg": "未挂载 /var/run/docker.sock，无法在 Web 端控制 WARP 容器（请启用 docker-compose.update.yml 或手动挂载 Docker Socket）",
		})
		return
	}

	if !warpRotateMu.TryLock() {
		c.JSON(http.StatusConflict, gin.H{
			"ok":  false,
			"msg": "正在更换 WARP 出口 IP，请稍候片刻再试",
		})
		return
	}
	defer warpRotateMu.Unlock()

	ctx, cancel := context.WithTimeout(c.Request.Context(), 35*time.Second)
	defer cancel()

	before := collectWarpEgressStatus(ctx, true)
	container := warpContainerName()

	// 先尝试在容器内优雅重连 WARP（disconnect -> connect），如果 warp-cli 不可用则回退到 docker restart。
	rotateMethod := "warp-cli"
	reconnectCmd := "warp-cli --accept-tos disconnect >/dev/null 2>&1 || true; sleep 1; warp-cli --accept-tos connect >/dev/null 2>&1"
	if _, err := warpDockerExecFn(ctx, "exec", container, "sh", "-c", reconnectCmd); err != nil {
		rotateMethod = "restart"
		if out, restartErr := warpDockerExecFn(ctx, "restart", container); restartErr != nil {
			detail := strings.TrimSpace(out)
			if detail == "" {
				detail = restartErr.Error()
			}
			c.JSON(http.StatusInternalServerError, gin.H{
				"ok":  false,
				"msg": fmt.Sprintf("触发 WARP 容器更换出口 IP 失败: %s", detail),
			})
			return
		}
	}

	// 轮询等待 WARP 隧道恢复可用（最多约 18 秒）。
	var after WarpEgressStatus
	for attempt := 0; attempt < 9; attempt++ {
		if err := warpSleepFn(ctx, 2*time.Second); err != nil {
			break
		}
		after = collectWarpEgressStatus(ctx, true)
		if after.Error == "" && (after.IPv4 != "" || after.IPv6 != "") {
			break
		}
	}
	if after.CheckedAt == "" {
		after = collectWarpEgressStatus(ctx, true)
	}

	changed := (after.IPv4 != "" && after.IPv4 != before.IPv4) || (after.IPv6 != "" && after.IPv6 != before.IPv6)
	msg := "已触发 WARP 重新连接"
	if after.Error != "" {
		msg = "已触发 WARP 重连，但隧道仍在恢复中：" + after.Error
	} else if changed {
		msg = "已成功更换 Cloudflare WARP 出口 IP"
	} else {
		msg = "WARP 已重连（Cloudflare 边缘节点本次分配了相同出口 IP）"
	}

	// 顺便避免未使用 encoding/json 的潜在编译问题
	_ = json.Valid

	c.JSON(http.StatusOK, gin.H{
		"ok":           after.Error == "",
		"msg":          msg,
		"changed":      changed,
		"rotateMethod": rotateMethod,
		"previousIPv4": before.IPv4,
		"previousIPv6": before.IPv6,
		"data":         after,
	})
}
