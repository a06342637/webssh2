package core

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
)

func TestNormalizeHostPort(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		port     int
		wantHost string
		wantPort int
	}{
		{
			name:     "bare IPv6",
			input:    "2603:c021:8012:ef00:0:dd95:ca1:7387",
			port:     22,
			wantHost: "2603:c021:8012:ef00:0:dd95:ca1:7387",
			wantPort: 22,
		},
		{
			name:     "bracketed IPv6",
			input:    "[2603:c021:8012:ef00:0:dd95:ca1:7387]",
			port:     22,
			wantHost: "2603:c021:8012:ef00:0:dd95:ca1:7387",
			wantPort: 22,
		},
		{
			name:     "bracketed IPv6 with port",
			input:    "[2603:c030:304:8200::1234]:2222",
			port:     22,
			wantHost: "2603:c030:304:8200::1234",
			wantPort: 2222,
		},
		{
			name:     "IPv4 with port",
			input:    "192.168.1.100:2200",
			port:     22,
			wantHost: "192.168.1.100",
			wantPort: 2200,
		},
		{
			name:     "hostname",
			input:    "ssh.example.com",
			port:     2222,
			wantHost: "ssh.example.com",
			wantPort: 2222,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, port := normalizeHostPort(tt.input, tt.port, 22)
			if host != tt.wantHost || port != tt.wantPort {
				t.Fatalf("normalizeHostPort(%q, %d) = (%q, %d), want (%q, %d)", tt.input, tt.port, host, port, tt.wantHost, tt.wantPort)
			}
		})
	}
}

func TestIPv6DialAddressUsesBrackets(t *testing.T) {
	host, port := normalizeHostPort("2603:c021:8012:ef00:0:dd95:ca1:7387", 22, 22)
	got := net.JoinHostPort(host, strconv.Itoa(port))
	want := "[2603:c021:8012:ef00:0:dd95:ca1:7387]:22"
	if got != want {
		t.Fatalf("IPv6 dial address = %q, want %q", got, want)
	}
}

func TestSSHClientFromConnHonorsHandshakeDeadline(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	started := time.Now()
	_, err := sshClientFromConn(clientConn, "example.test:22", &ssh.ClientConfig{User: "test"}, 25*time.Millisecond)
	if err == nil {
		t.Fatal("stalled SSH handshake unexpectedly succeeded")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("SSH handshake deadline was not enforced promptly: %v", elapsed)
	}
}

type chunkWriter struct {
	bytes.Buffer
	max int
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	if len(p) > w.max {
		p = p[:w.max]
	}
	return w.Buffer.Write(p)
}

func TestWriteAllHandlesPartialWrites(t *testing.T) {
	writer := &chunkWriter{max: 3}
	payload := []byte("printf '低延迟 SSH 输出'\n")
	if err := writeAll(writer, payload); err != nil {
		t.Fatalf("writeAll returned an error: %v", err)
	}
	if !bytes.Equal(writer.Bytes(), payload) {
		t.Fatalf("writeAll payload = %q, want %q", writer.Bytes(), payload)
	}
}

func TestTerminalIdleTimeoutDefaultsToDisabledAndHonorsEnv(t *testing.T) {
	t.Setenv("WEBSSH_IDLE_TIMEOUT_MINUTES", "")
	if got := terminalIdleTimeout(); got != 0 {
		t.Fatalf("default terminalIdleTimeout() = %v, want 0", got)
	}
	t.Setenv("WEBSSH_IDLE_TIMEOUT_MINUTES", "0")
	if got := terminalIdleTimeout(); got != 0 {
		t.Fatalf("zero terminalIdleTimeout() = %v, want 0", got)
	}
	t.Setenv("WEBSSH_IDLE_TIMEOUT_MINUTES", "-5")
	if got := terminalIdleTimeout(); got != 0 {
		t.Fatalf("negative terminalIdleTimeout() = %v, want 0", got)
	}
	t.Setenv("WEBSSH_IDLE_TIMEOUT_MINUTES", "15")
	if got := terminalIdleTimeout(); got != 15*time.Minute {
		t.Fatalf("explicit terminalIdleTimeout() = %v, want 15m", got)
	}
}

func TestConnectWithReaderSendsSSHAndWebSocketKeepAlives(t *testing.T) {
	origWSInterval, origSSHInterval, origSSHTimeout := wsKeepAliveInterval, sshKeepAliveInterval, sshKeepAliveTimeout
	wsKeepAliveInterval = 25 * time.Millisecond
	sshKeepAliveInterval = 25 * time.Millisecond
	sshKeepAliveTimeout = 200 * time.Millisecond
	t.Cleanup(func() {
		wsKeepAliveInterval = origWSInterval
		sshKeepAliveInterval = origSSHInterval
		sshKeepAliveTimeout = origSSHTimeout
	})
	t.Setenv("WEBSSH_IDLE_TIMEOUT_MINUTES", "")

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	serverCfg := &ssh.ServerConfig{NoClientAuth: true}
	serverCfg.AddHostKey(signer)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	var sshKeepAlives atomic.Int32
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		sConn, chans, reqs, err := ssh.NewServerConn(conn, serverCfg)
		if err != nil {
			return
		}
		defer sConn.Close()
		go func() {
			for req := range reqs {
				if req.Type == "keepalive@openssh.com" {
					sshKeepAlives.Add(1)
				}
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
			}
		}()
		for newChan := range chans {
			ch, chReqs, err := newChan.Accept()
			if err != nil {
				return
			}
			go func() {
				defer ch.Close()
				for req := range chReqs {
					if req.WantReply {
						_ = req.Reply(true, nil)
					}
				}
			}()
		}
	}()

	sshClient, err := ssh.Dial("tcp", listener.Addr().String(), &ssh.ClientConfig{
		User:            "root",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("ssh dial: %v", err)
	}

	client := NewSSHClient()
	client.Client = sshClient
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	handlerDone := make(chan struct{})
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		wsConn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		if err := client.InitTerminalContext(r.Context(), wsConn, 24, 80); err != nil {
			_ = wsConn.Close()
			return
		}
		client.ConnectWithReader(wsConn, 0, "", wsConn.ReadMessage)
	}))
	defer wsServer.Close()

	wsURL := "ws" + strings.TrimPrefix(wsServer.URL, "http")
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	var wsPings atomic.Int32
	wsConn.SetPingHandler(func(appData string) error {
		wsPings.Add(1)
		return wsConn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(time.Second))
	})
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, _, err := wsConn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sshKeepAlives.Load() >= 1 && wsPings.Load() >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if sshKeepAlives.Load() < 1 {
		t.Fatalf("expected SSH keepalive@openssh.com requests, got %d", sshKeepAlives.Load())
	}
	if wsPings.Load() < 1 {
		t.Fatalf("expected server-initiated WebSocket Ping frames, got %d", wsPings.Load())
	}

	_ = wsConn.Close()
	<-readDone
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ConnectWithReader did not exit after WebSocket close")
	}
	<-serverDone
}
