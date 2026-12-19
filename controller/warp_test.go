package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestParseCloudflareTrace(t *testing.T) {
	raw := "fl=123f45\nh=1.1.1.1\nip=104.28.1.2\nts=1700000000.123\nvisit_scheme=https\ncolo=NRT\nloc=JP\nwarp=on\n"
	info := parseCloudflareTrace(raw)
	if info.IP != "104.28.1.2" {
		t.Fatalf("expected ip 104.28.1.2, got %q", info.IP)
	}
	if info.Warp != "on" {
		t.Fatalf("expected warp on, got %q", info.Warp)
	}
	if info.Colo != "NRT" {
		t.Fatalf("expected colo NRT, got %q", info.Colo)
	}
	if info.Loc != "JP" {
		t.Fatalf("expected loc JP, got %q", info.Loc)
	}
}

func TestWarpEgressStatusAndAdminRotate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	adminToken := installTestAccountStore(t)
	accountStore.mu.Lock()
	accountStore.db.Users["alice"] = StoredUser{Username: "alice", IsAdmin: false}
	accountStore.db.Sessions["alice-token"] = StoredSession{
		Username:  "alice",
		ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}
	accountStore.mu.Unlock()
	adminCookie := &http.Cookie{Name: sessionCookieName, Value: adminToken}
	userCookie := &http.Cookie{Name: sessionCookieName, Value: "alice-token"}

	t.Setenv("WEBSSH_EGRESS_MODE", "cf")
	t.Setenv("WEBSSH_OUTBOUND_PROXY", "socks5://warp:1080")
	t.Setenv("WEBSSH_REQUIRE_OUTBOUND_PROXY", "true")

	origProbe := warpProbeTraceFn
	origExec := warpDockerExecFn
	origSock := warpDockerSocketExistsFn
	origSleep := warpSleepFn
	t.Cleanup(func() {
		warpProbeTraceFn = origProbe
		warpDockerExecFn = origExec
		warpDockerSocketExistsFn = origSock
		warpSleepFn = origSleep
	})

	currentIPv4 := "104.28.10.1"
	currentIPv6 := "2a09:bac5:1::1"
	warpProbeTraceFn = func(ctx context.Context, targetURL string) (warpTraceInfo, error) {
		if targetURL == warpTraceIPv4URL {
			return warpTraceInfo{IP: currentIPv4, Warp: "on", Colo: "SIN", Loc: "SG"}, nil
		}
		return warpTraceInfo{IP: currentIPv6, Warp: "on", Colo: "SIN", Loc: "SG"}, nil
	}
	warpDockerSocketExistsFn = func() bool { return true }
	warpSleepFn = func(ctx context.Context, d time.Duration) error { return nil }
	warpDockerExecFn = func(ctx context.Context, args ...string) (string, error) {
		currentIPv4 = "104.28.10.99"
		currentIPv6 = "2a09:bac5:1::99"
		return "ok", nil
	}

	router := gin.New()
	router.GET("/api/egress/status", WarpEgressStatusHandler)
	router.POST("/api/admin/egress/rotate", AdminWarpRotateHandler)

	// 1. 普通用户可以检测出口 IP，但 canRotate 必须为 false
	req := httptest.NewRequest(http.MethodGet, "/api/egress/status", nil)
	req.AddCookie(userCookie)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for user status, got %d: %s", rec.Code, rec.Body.String())
	}
	var statusResp struct {
		OK   bool             `json:"ok"`
		Data WarpEgressStatus `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if !statusResp.OK || statusResp.Data.IPv4 != "104.28.10.1" || statusResp.Data.CanRotate {
		t.Fatalf("unexpected user status response: %+v", statusResp)
	}

	// 2. 普通用户调用更换出口 IP 必须被 403 拒绝
	req = httptest.NewRequest(http.MethodPost, "/api/admin/egress/rotate", nil)
	req.AddCookie(userCookie)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin rotate, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. 管理员检测时 canRotate 为 true，且调用 rotate 后 IP 更新
	req = httptest.NewRequest(http.MethodGet, "/api/egress/status", nil)
	req.AddCookie(adminCookie)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin status, got %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("unmarshal admin status: %v", err)
	}
	if !statusResp.Data.CanRotate {
		t.Fatalf("expected admin canRotate=true, got false")
	}

	req = httptest.NewRequest(http.MethodPost, "/api/admin/egress/rotate", nil)
	req.AddCookie(adminCookie)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin rotate, got %d: %s", rec.Code, rec.Body.String())
	}
	var rotateResp struct {
		OK      bool             `json:"ok"`
		Changed bool             `json:"changed"`
		Data    WarpEgressStatus `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rotateResp); err != nil {
		t.Fatalf("unmarshal rotate: %v", err)
	}
	if !rotateResp.OK || !rotateResp.Changed || rotateResp.Data.IPv4 != "104.28.10.99" {
		t.Fatalf("unexpected rotate response: %+v", rotateResp)
	}
}
