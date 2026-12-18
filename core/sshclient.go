package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/proxy"
)

func DecodedMsgToSSHClient(sshInfo string) (SSHClient, error) {
	client := NewSSHClient()
	decoded, err := base64.StdEncoding.DecodeString(sshInfo)
	if err != nil {
		return client, err
	}
	defer ZeroBytes(decoded)
	err = json.Unmarshal(decoded, &client)
	if err != nil {
		client.ClearSecrets()
		return client, err
	}
	normalizeSSHClientAddress(&client)
	return client, nil
}

func normalizePort(port int, fallback int) int {
	if port < 1 || port > 65535 {
		return fallback
	}
	return port
}

func normalizeHostPort(host string, port int, fallbackPort int) (string, int) {
	host = strings.TrimSpace(host)
	port = normalizePort(port, fallbackPort)
	if host == "" {
		return host, port
	}

	if h, p, err := net.SplitHostPort(host); err == nil {
		if parsedPort, parseErr := strconv.Atoi(p); parseErr == nil {
			port = normalizePort(parsedPort, port)
		}
		return strings.TrimSpace(h), port
	}

	if strings.HasPrefix(host, "[") {
		if end := strings.LastIndex(host, "]"); end > 0 {
			innerHost := strings.TrimSpace(host[1:end])
			if rest := strings.TrimSpace(host[end+1:]); strings.HasPrefix(rest, ":") {
				if parsedPort, err := strconv.Atoi(strings.TrimPrefix(rest, ":")); err == nil {
					port = normalizePort(parsedPort, port)
				}
			}
			return innerHost, port
		}
	}

	if strings.Count(host, ":") == 1 {
		if idx := strings.LastIndex(host, ":"); idx > 0 && idx < len(host)-1 {
			portPart := host[idx+1:]
			if parsedPort, err := strconv.Atoi(portPart); err == nil {
				return strings.TrimSpace(host[:idx]), normalizePort(parsedPort, port)
			}
		}
	}

	return host, port
}

func normalizeSSHClientAddress(client *SSHClient) {
	client.Hostname, client.Port = normalizeHostPort(client.Hostname, client.Port, 22)
	if client.ProxyHost != "" {
		client.ProxyHost, client.ProxyPort = normalizeHostPort(client.ProxyHost, client.ProxyPort, 1080)
	}
}

const sshConnectTimeout = 15 * time.Second
const sshSetupTimeout = 25 * time.Second

func tuneInteractiveConn(conn net.Conn) {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		// Go enables TCP_NODELAY by default for TCP connections; set it explicitly
		// because proxied connections may come from a custom dialer.
		_ = tcpConn.SetNoDelay(true)
		_ = tcpConn.SetKeepAlive(true)
		_ = tcpConn.SetKeepAlivePeriod(30 * time.Second)
	}
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if n > 0 {
			p = p[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func sshClientFromConn(conn net.Conn, addr string, clientConfig *ssh.ClientConfig, timeout time.Duration) (*ssh.Client, error) {
	return sshClientFromConnContext(context.Background(), conn, addr, clientConfig, timeout)
}

func sshClientFromConnContext(ctx context.Context, conn net.Conn, addr string, clientConfig *ssh.ClientConfig, timeout time.Duration) (*ssh.Client, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stopClosing := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClosing()
	tuneInteractiveConn(conn)
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to set ssh handshake deadline: %v", err)
	}
	connection, channels, requests, err := ssh.NewClientConn(conn, addr, clientConfig)
	stopClosing()
	if ctx.Err() != nil {
		_ = conn.Close()
		return nil, ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = connection.Close()
		return nil, fmt.Errorf("failed to clear ssh handshake deadline: %v", err)
	}
	return ssh.NewClient(connection, channels, requests), nil
}

func (sclient *SSHClient) GenerateClient() error {
	return sclient.GenerateClientContext(context.Background())
}

func (sclient *SSHClient) emitStage(stage, label string) {
	if sclient != nil && sclient.OnStage != nil {
		sclient.OnStage(stage, label)
	}
}

func (sclient *SSHClient) GenerateClientContext(ctx context.Context) error {
	// Wipe plaintext password, private key, passphrase, and proxy password from
	// the SSHClient struct as soon as authentication finishes (success or error).
	defer sclient.ClearSecrets()
	if err := ctx.Err(); err != nil {
		return err
	}
	var (
		auth         []ssh.AuthMethod
		addr         string
		clientConfig *ssh.ClientConfig
		config       ssh.Config
		hostKeyCheck ssh.HostKeyCallback
		err          error
	)
	auth = make([]ssh.AuthMethod, 0)
	normalizeSSHClientAddress(sclient)

	if sclient.LoginType == 0 {
		passwordBytes := []byte(sclient.Password)
		defer ZeroBytes(passwordBytes)
		auth = append(auth, ssh.PasswordCallback(func() (string, error) {
			return string(passwordBytes), nil
		}))
		auth = append(auth, ssh.KeyboardInteractive(
			func(user, instruction string, questions []string, echos []bool) (answers []string, err error) {
				answers = make([]string, len(questions))
				for i := range questions {
					answers[i] = string(passwordBytes)
				}
				return answers, nil
			},
		))
	} else {
		var signer ssh.Signer
		keyBytes := []byte(sclient.PrivateKey)
		defer ZeroBytes(keyBytes)
		if sclient.Passphrase != "" {
			passphraseBytes := []byte(sclient.Passphrase)
			defer ZeroBytes(passphraseBytes)
			signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, passphraseBytes)
			if err != nil {
				return fmt.Errorf("failed to parse private key with passphrase: %v", err)
			}
		} else {
			signer, err = ssh.ParsePrivateKey(keyBytes)
			if err != nil {
				return fmt.Errorf("failed to parse private key: %v", err)
			}
		}
		auth = append(auth, ssh.PublicKeys(signer))
	}

	config.SetDefaults()
	if strings.EqualFold(strings.TrimSpace(os.Getenv("WEBSSH_ALLOW_LEGACY_CIPHERS")), "true") {
		config.Ciphers = append(config.Ciphers, "aes128-cbc", "3des-cbc", "aes192-cbc", "aes256-cbc")
	}
	hostKeyCheck, err = hostKeyCallbackForScope(sclient.TrustScope, sclient.HostKeyAction, sclient.HostKeyFingerprint)
	if err != nil {
		return err
	}
	clientConfig = &ssh.ClientConfig{
		User:            sclient.Username,
		Auth:            auth,
		Timeout:         sshConnectTimeout,
		Config:          config,
		HostKeyCallback: hostKeyCheck,
	}
	if sclient.Port == 0 {
		sclient.Port = 22
	}
	// JoinHostPort automatically converts a bare IPv6 literal into [IPv6]:port.
	addr = net.JoinHostPort(sclient.Hostname, strconv.Itoa(sclient.Port))

	networkDialer := &net.Dialer{Timeout: sshConnectTimeout, KeepAlive: 30 * time.Second, FallbackDelay: 100 * time.Millisecond}
	if sclient.ProxyHost != "" {
		if sclient.ProxyPort == 0 {
			sclient.ProxyPort = 1080
		}
		proxyAddr := net.JoinHostPort(sclient.ProxyHost, strconv.Itoa(sclient.ProxyPort))
		var proxyAuth *proxy.Auth
		if sclient.ProxyUser != "" {
			proxyAuth = &proxy.Auth{User: sclient.ProxyUser, Password: sclient.ProxyPass}
		}
		sclient.emitStage("dns", "正在解析 DNS 并校验安全策略")
		if _, err := ValidateEgressTarget(ctx, sclient.Hostname); err != nil {
			return fmt.Errorf("blocked target host: %w", err)
		}
		sclient.emitStage("tcp", "正在经 SOCKS5 代理建立 TCP 通道")
		dialer, err := proxy.SOCKS5("tcp", proxyAddr, proxyAuth, egressContextDialer{base: networkDialer})
		if err != nil {
			return fmt.Errorf("failed to create socks5 proxy: %v", err)
		}
		contextDialer, ok := dialer.(proxy.ContextDialer)
		if !ok {
			return fmt.Errorf("socks5 proxy does not support bounded dialing")
		}
		dialCtx, cancel := context.WithTimeout(ctx, sshConnectTimeout)
		conn, err := contextDialer.DialContext(dialCtx, "tcp", addr)
		cancel()
		if err != nil {
			return fmt.Errorf("failed to connect via proxy: %v", err)
		}
		sclient.emitStage("ssh", "正在进行 SSH 密钥协商与身份认证")
		client, err := sshClientFromConnContext(ctx, conn, addr, clientConfig, sshConnectTimeout)
		if err != nil {
			return fmt.Errorf("failed to ssh handshake via proxy: %w", err)
		}
		sclient.Client = client
		return nil
	}

	sclient.emitStage("dns", "正在解析 DNS 并校验安全策略")
	if _, err := ValidateEgressTarget(ctx, sclient.Hostname); err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	sclient.emitStage("tcp", "正在建立 TCP/网络通道")
	conn, err := DialEgressContext(ctx, networkDialer, "tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to connect: %v", err)
	}
	sclient.emitStage("ssh", "正在进行 SSH 密钥协商与身份认证")
	client, err := sshClientFromConnContext(ctx, conn, addr, clientConfig, sshConnectTimeout)
	if err != nil {
		return fmt.Errorf("failed to ssh handshake: %w", err)
	}
	sclient.Client = client
	return nil
}

func (sclient *SSHClient) WriteWebSocketMessage(ws *websocket.Conn, messageType int, data []byte) error {
	if sclient.wsWriteMu == nil {
		sclient.wsWriteMu = &sync.Mutex{}
	}
	sclient.wsWriteMu.Lock()
	defer sclient.wsWriteMu.Unlock()
	return ws.WriteMessage(messageType, data)
}

func (sclient *SSHClient) SetWebSocketWriteDeadline(ws *websocket.Conn, deadline time.Time) {
	sclient.wsWriteMu.Lock()
	defer sclient.wsWriteMu.Unlock()
	_ = ws.SetWriteDeadline(deadline)
}

func (sclient *SSHClient) InitTerminal(ws *websocket.Conn, rows, cols int) *SSHClient {
	if err := sclient.InitTerminalContext(context.Background(), ws, rows, cols); err != nil {
		return nil
	}
	return sclient
}

func (sclient *SSHClient) InitTerminalContext(ctx context.Context, ws *websocket.Conn, rows, cols int) (err error) {
	ctx, cancel := context.WithTimeout(ctx, sshSetupTimeout)
	defer cancel()
	transport := sclient.Client
	stopClosing := context.AfterFunc(ctx, func() { _ = transport.Close() })
	defer func() {
		stopClosing()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			sclient.Close()
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	sclient.emitStage("pty", "正在初始化远程 PTY 终端")
	sshSession, err := sclient.Client.NewSession()
	if err != nil {
		log.Println(err)
		return err
	}
	sclient.Session = sshSession
	stdinPipe, err := sshSession.StdinPipe()
	if err != nil {
		log.Println(err)
		sshSession.Close()
		return err
	}
	sclient.StdinPipe = stdinPipe
	if sclient.wsWriteMu == nil {
		sclient.wsWriteMu = &sync.Mutex{}
	}
	wsOutput := new(wsOutput)
	sshSession.Stdout = wsOutput
	sshSession.Stderr = wsOutput
	wsOutput.ws = ws
	wsOutput.mu = sclient.wsWriteMu
	sclient.wsOut = wsOutput
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 115200,
		ssh.TTY_OP_OSPEED: 115200,
	}
	if err := sshSession.RequestPty("xterm", rows, cols, modes); err != nil {
		log.Println(err)
		sshSession.Close()
		return err
	}
	if err := sshSession.Shell(); err != nil {
		log.Println(err)
		sshSession.Close()
		return err
	}
	return nil
}

func (sclient *SSHClient) Connect(ws *websocket.Conn, timeout time.Duration, closeTip string) {
	sclient.ConnectWithReader(ws, timeout, closeTip, ws.ReadMessage)
}

const defaultTerminalIdleTimeout time.Duration = 0

var (
	wsKeepAliveInterval     = 25 * time.Second
	wsKeepAliveWriteTimeout = 10 * time.Second
	sshKeepAliveInterval    = 25 * time.Second
	sshKeepAliveTimeout     = 15 * time.Second
	sshKeepAliveMaxMissed   = 3
)

func terminalIdleTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WEBSSH_IDLE_TIMEOUT_MINUTES"))
	if raw == "" {
		return defaultTerminalIdleTimeout
	}
	minutes, err := strconv.Atoi(raw)
	if err != nil {
		return defaultTerminalIdleTimeout
	}
	if minutes <= 0 {
		return 0
	}
	return time.Duration(minutes) * time.Minute
}

// The same WebSocket reader is used during setup and the live terminal so early
// keystrokes are preserved and browser disconnects can cancel pending setup.
func (sclient *SSHClient) ConnectWithReader(ws *websocket.Conn, timeout time.Duration, closeTip string, readMessage func() (int, []byte, error)) {
	session := sclient.Session
	stdinPipe := sclient.StdinPipe
	if session == nil || stdinPipe == nil {
		_ = ws.Close()
		sclient.Close()
		return
	}
	writeMu := sclient.wsWriteMu
	if writeMu == nil {
		writeMu = &sync.Mutex{}
		sclient.wsWriteMu = writeMu
	}

	type stopReason uint8
	const (
		stopWebSocket stopReason = iota + 1
		stopSSHSession
		stopTimeout
		stopIdleTimeout
	)
	stopCh := make(chan stopReason, 1)
	signalStop := func(reason stopReason) {
		select {
		case stopCh <- reason:
		default:
		}
	}
	activityCh := make(chan struct{}, 1)
	recordActivity := func() {
		select {
		case activityCh <- struct{}{}:
		default:
		}
	}

	doneCh := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		for {
			messageType, p, err := readMessage()
			if err != nil {
				signalStop(stopWebSocket)
				return
			}
			// Keystrokes arrive as binary frames and are written through untouched;
			// only text frames carry control commands. Sharing one frame type made
			// pasted content that happens to be "ping" or start with "resize:"
			// disappear into the control path. Text frames keep the legacy parsing
			// so pages served before this change still work.
			if messageType == websocket.TextMessage {
				if len(p) == 4 && p[0] == 'p' && p[1] == 'i' && p[2] == 'n' && p[3] == 'g' {
					// Bidirectional application-level Ping/Pong keep-alive:
					// keeps Nginx/Cloudflare proxies alive and lets the browser
					// detect silent dead sockets without resetting the idle timer.
					_ = sclient.WriteWebSocketMessage(ws, websocket.TextMessage, []byte(`__WEBSSH_CONTROL__:{"type":"pong"}`))
					continue
				}
				if len(p) >= 7 && p[0] == 'r' && p[1] == 'e' && p[2] == 's' && p[3] == 'i' && p[4] == 'z' && p[5] == 'e' && p[6] == ':' {
					resizeSlice := strings.Split(string(p), ":")
					if len(resizeSlice) != 3 {
						continue
					}
					rows, _ := strconv.Atoi(resizeSlice[1])
					cols, _ := strconv.Atoi(resizeSlice[2])
					if rows <= 0 || cols <= 0 || rows > 1000 || cols > 1000 {
						continue
					}
					err := session.WindowChange(rows, cols)
					if err != nil {
						log.Println(err)
						signalStop(stopSSHSession)
						return
					}
					continue
				}
			}
			recordActivity()
			err = writeAll(stdinPipe, p)
			if err != nil {
				signalStop(stopSSHSession)
				return
			}
		}
	}()
	go func() {
		defer workers.Done()
		// Shell() starts a remote command. Wait is the only reliable signal that
		// the remote shell exited; without it the WebSocket reader can remain
		// blocked forever after the SSH channel has already ended.
		_ = session.Wait()
		signalStop(stopSSHSession)
	}()
	if ws != nil && wsKeepAliveInterval > 0 {
		wsInterval := wsKeepAliveInterval
		wsWriteTimeout := wsKeepAliveWriteTimeout
		workers.Add(1)
		go func() {
			defer workers.Done()
			// Server-initiated WebSocket control Ping frames keep reverse proxies
			// and NAT gateways alive even when browser background tabs throttle JS timers.
			ticker := time.NewTicker(wsInterval)
			defer ticker.Stop()
			for {
				select {
				case <-doneCh:
					return
				case <-ticker.C:
					if err := ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(wsWriteTimeout)); err != nil {
						signalStop(stopWebSocket)
						return
					}
				}
			}
		}()
	}
	if sclient.Client != nil && sshKeepAliveInterval > 0 {
		sshTransport := sclient.Client
		sshInterval := sshKeepAliveInterval
		sshTimeout := sshKeepAliveTimeout
		maxMissed := sshKeepAliveMaxMissed
		if maxMissed < 1 {
			maxMissed = 1
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			// SSH protocol-level keepalive keeps stateful firewalls/NAT and sshd
			// ClientAlive checks satisfied during long idle periods, and detects
			// silently dropped upstream connections.
			ticker := time.NewTicker(sshInterval)
			defer ticker.Stop()
			missed := 0
			for {
				select {
				case <-doneCh:
					return
				case <-ticker.C:
					replyCh := make(chan error, 1)
					go func() {
						_, _, err := sshTransport.SendRequest("keepalive@openssh.com", true, nil)
						replyCh <- err
					}()
					probeTimer := time.NewTimer(sshTimeout)
				probeWait:
					for {
						select {
						case <-doneCh:
							probeTimer.Stop()
							return
						case err := <-replyCh:
							probeTimer.Stop()
							if err != nil {
								signalStop(stopSSHSession)
								return
							}
							missed = 0
							break probeWait
						case <-probeTimer.C:
							missed++
							if missed >= maxMissed {
								signalStop(stopSSHSession)
								return
							}
							probeTimer.Reset(sshTimeout)
						}
					}
				}
			}
		}()
	}

	defer func() {
		close(doneCh)
		_ = ws.Close()
		sclient.Close()
		workers.Wait()
		if err := recover(); err != nil {
			log.Println(err)
		}
	}()

	var stopTimer *time.Timer
	var stopTimerCh <-chan time.Time
	if timeout > 0 {
		stopTimer = time.NewTimer(timeout)
		defer stopTimer.Stop()
		stopTimerCh = stopTimer.C
	}

	idleDuration := terminalIdleTimeout()
	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	if idleDuration > 0 {
		idleTimer = time.NewTimer(idleDuration)
		defer idleTimer.Stop()
		idleCh = idleTimer.C
	}

	var reason stopReason
waitLoop:
	for {
		select {
		case reason = <-stopCh:
			break waitLoop
		case <-stopTimerCh:
			reason = stopTimeout
			break waitLoop
		case <-idleCh:
			reason = stopIdleTimeout
			break waitLoop
		case <-activityCh:
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idleDuration)
			}
		}
	}
	if reason == stopTimeout || reason == stopIdleTimeout {
		notice := closeTip
		if reason == stopIdleTimeout {
			notice = fmt.Sprintf("\r\n会话因超过 %d 分钟无操作已自动断开\r\n", int(idleDuration/time.Minute))
		}
		// The timeout path must not wait behind a stalled terminal-output write.
		// The notice is best effort; closing the socket below is authoritative.
		if writeMu.TryLock() {
			_ = ws.SetWriteDeadline(time.Now().Add(time.Second))
			_ = ws.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf("\033[33m%s\033[0m", notice)))
			writeMu.Unlock()
		}
	}
}
