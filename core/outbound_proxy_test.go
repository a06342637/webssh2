package core

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRequireOutboundProxyFailsClosedWithoutDirectFallback(t *testing.T) {
	t.Setenv("WEBSSH_OUTBOUND_PROXY", "")
	t.Setenv("WEBSSH_REQUIRE_OUTBOUND_PROXY", "true")

	_, err := DialOutboundContext(context.Background(), &net.Dialer{Timeout: time.Second}, "tcp", "8.8.8.8:22")
	if !errors.Is(err, ErrOutboundProxyRequired) {
		t.Fatalf("expected ErrOutboundProxyRequired, got: %v", err)
	}

	t.Setenv("WEBSSH_REQUIRE_OUTBOUND_PROXY", "malformed-bool")
	_, err = DialOutboundContext(context.Background(), &net.Dialer{Timeout: time.Second}, "tcp", "8.8.8.8:22")
	if !errors.Is(err, ErrOutboundProxyRequired) {
		t.Fatalf("expected malformed WEBSSH_REQUIRE_OUTBOUND_PROXY to fail closed, got: %v", err)
	}
}

func TestOutboundProxyUnavailableNeverFallsBackToDirect(t *testing.T) {
	// Start a real listener, capture its port, then close it so the proxy address refuses immediately.
	deadProxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := deadProxy.Addr().String()
	_ = deadProxy.Close()

	// Start a live target listener (permitted via test loopback hook) to prove direct dial is NEVER attempted.
	AllowLoopbackTargetsForTest(t)
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()

	var directHits atomic.Int32
	go func() {
		for {
			c, acceptErr := target.Accept()
			if acceptErr != nil {
				return
			}
			directHits.Add(1)
			_ = c.Close()
		}
	}()

	t.Setenv("WEBSSH_OUTBOUND_PROXY", "socks5://"+deadAddr)
	t.Setenv("WEBSSH_REQUIRE_OUTBOUND_PROXY", "true")

	_, err = DialOutboundContext(context.Background(), &net.Dialer{Timeout: time.Second}, "tcp", target.Addr().String())
	if !errors.Is(err, ErrOutboundProxyUnavailable) {
		t.Fatalf("expected ErrOutboundProxyUnavailable, got: %v", err)
	}
	if directHits.Load() != 0 {
		t.Fatalf("expected 0 direct fallback connections, got %d", directHits.Load())
	}
}

func TestOutboundHTTPConnectProxyRelaysTrafficAndPreservesBufferedBanner(t *testing.T) {
	// Mock HTTP CONNECT proxy that validates Basic Proxy-Authorization and sends
	// early SSH banner bytes right after the 200 Connection Established headers.
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyListener.Close()

	var gotTarget atomic.Value
	var gotAuth atomic.Value
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, acceptErr := proxyListener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		req, readErr := http.ReadRequest(bufio.NewReader(conn))
		if readErr != nil {
			return
		}
		gotTarget.Store(req.Host)
		gotAuth.Store(req.Header.Get("Proxy-Authorization"))
		// Coalesce HTTP response + early SSH banner in one write to test bufferedConn preservation.
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\nSSH-2.0-ProxyTest\r\n"))
		buf := make([]byte, 4)
		if _, rErr := io.ReadFull(conn, buf); rErr == nil {
			_, _ = conn.Write(buf)
		}
	}()

	proxyUser := "alice"
	proxyPass := "token123"
	t.Setenv("WEBSSH_OUTBOUND_PROXY", "http://"+proxyUser+":"+proxyPass+"@"+proxyListener.Addr().String())
	t.Setenv("WEBSSH_REQUIRE_OUTBOUND_PROXY", "true")
	t.Setenv("WEBSSH_SELF_HOSTS", "")
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "true")

	// Self/private targets must STILL be rejected before touching the outbound proxy.
	if _, err := DialOutboundContext(context.Background(), &net.Dialer{Timeout: time.Second}, "tcp", "127.0.0.1:22"); !errors.Is(err, ErrSelfTargetBlocked) {
		t.Fatalf("expected 127.0.0.1 to be blocked even with outbound proxy, got: %v", err)
	}

	conn, err := DialOutboundContext(context.Background(), &net.Dialer{Timeout: 2 * time.Second}, "tcp", "8.8.8.8:22")
	if err != nil {
		t.Fatalf("DialOutboundContext via HTTP CONNECT proxy failed: %v", err)
	}
	defer conn.Close()

	banner := make([]byte, len("SSH-2.0-ProxyTest\r\n"))
	if _, err := io.ReadFull(conn, banner); err != nil {
		t.Fatalf("failed reading buffered banner through HTTP CONNECT proxy: %v", err)
	}
	if string(banner) != "SSH-2.0-ProxyTest\r\n" {
		t.Fatalf("unexpected banner = %q", string(banner))
	}
	if _, err := conn.Write([]byte("PING")); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(conn, echo); err != nil {
		t.Fatal(err)
	}
	if string(echo) != "PING" {
		t.Fatalf("unexpected echo = %q", string(echo))
	}
	<-done

	if got, _ := gotTarget.Load().(string); got != "8.8.8.8:22" {
		t.Fatalf("proxy saw target %q, want 8.8.8.8:22", got)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(proxyUser+":"+proxyPass))
	if got, _ := gotAuth.Load().(string); got != wantAuth {
		t.Fatalf("proxy saw Proxy-Authorization %q, want %q", got, wantAuth)
	}
}

func TestOutboundSOCKS5ProxyRelaysTraffic(t *testing.T) {
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyListener.Close()

	var requestedIP atomic.Value
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, acceptErr := proxyListener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		// Minimal RFC 1928 SOCKS5 no-auth handshake.
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return
		}
		methods := make([]byte, int(hdr[1]))
		if _, err := io.ReadFull(conn, methods); err != nil {
			return
		}
		_, _ = conn.Write([]byte{0x05, 0x00})

		req := make([]byte, 4)
		if _, err := io.ReadFull(conn, req); err != nil {
			return
		}
		if req[3] == 0x01 { // IPv4
			addr := make([]byte, 6)
			if _, err := io.ReadFull(conn, addr); err != nil {
				return
			}
			requestedIP.Store(net.IPv4(addr[0], addr[1], addr[2], addr[3]).String())
		}
		_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		_, _ = conn.Write([]byte("OK"))
	}()

	t.Setenv("WEBSSH_OUTBOUND_PROXY", "socks5://"+proxyListener.Addr().String())
	t.Setenv("WEBSSH_REQUIRE_OUTBOUND_PROXY", "true")
	t.Setenv("WEBSSH_SELF_HOSTS", "")

	conn, err := DialOutboundContext(context.Background(), &net.Dialer{Timeout: 2 * time.Second}, "tcp", "1.1.1.1:22")
	if err != nil {
		t.Fatalf("DialOutboundContext via SOCKS5 proxy failed: %v", err)
	}
	defer conn.Close()
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "OK" {
		t.Fatalf("unexpected SOCKS5 payload %q, err=%v", string(buf), err)
	}
	<-done
	if got, _ := requestedIP.Load().(string); got != "1.1.1.1" {
		t.Fatalf("SOCKS5 proxy received target IP %q, want 1.1.1.1", got)
	}
}

func TestRDPDialViaSSHBlocksSelfAndPrivateTargetBeforeJump(t *testing.T) {
	t.Setenv("WEBSSH_BLOCK_PRIVATE_TARGETS", "true")
	t.Setenv("WEBSSH_SELF_HOSTS", "138.2.13.40")

	dialer := &RDPDialer{
		Relay: &RDPRelay{
			Kind:     RelaySSH,
			Host:     "8.8.8.8",
			Port:     22,
			Username: "jump",
		},
	}

	for _, target := range []string{"127.0.0.1", "138.2.13.40", "192.168.1.50"} {
		_, _, err := dialer.Dial(context.Background(), target, 3389)
		if err == nil || !strings.Contains(err.Error(), "安全策略") {
			t.Fatalf("RDP dialViaSSH(%s) expected policy rejection before dialing jump host, got: %v", target, err)
		}
	}
}

func TestOutboundSOCKS5TargetUnreachableIsNotReportedAsProxyOutage(t *testing.T) {
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyListener.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, acceptErr := proxyListener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(conn, hdr); err != nil {
			return
		}
		methods := make([]byte, int(hdr[1]))
		if _, err := io.ReadFull(conn, methods); err != nil {
			return
		}
		_, _ = conn.Write([]byte{0x05, 0x00})
		req := make([]byte, 10)
		if _, err := io.ReadFull(conn, req); err != nil {
			return
		}
		// Reply with RFC 1928 code 0x04 (Host unreachable) — proxy is healthy, target is dead.
		_, _ = conn.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
	}()

	t.Setenv("WEBSSH_OUTBOUND_PROXY", "socks5://"+proxyListener.Addr().String())
	t.Setenv("WEBSSH_REQUIRE_OUTBOUND_PROXY", "true")
	t.Setenv("WEBSSH_SELF_HOSTS", "")

	_, err = DialOutboundContext(context.Background(), &net.Dialer{Timeout: 2 * time.Second}, "tcp", "1.1.1.1:22")
	<-done
	if err == nil {
		t.Fatal("expected error when SOCKS5 returns host unreachable")
	}
	if errors.Is(err, ErrOutboundProxyUnavailable) {
		t.Fatalf("target host unreachable must NOT be classified as ErrOutboundProxyUnavailable: %v", err)
	}
	diag := DiagnoseConnectionError(err)
	if diag.Code != "network_unreachable" {
		t.Fatalf("DiagnoseConnectionError(%v).Code = %q, want network_unreachable", err, diag.Code)
	}
}
