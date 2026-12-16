package core

import (
	"io"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

var (
	WcMu  sync.Mutex
	WcMap = make(map[string]*WriteCounter)
)

type WriteCounter struct {
	Total int64
	Id    string
}

func (wc *WriteCounter) Write(p []byte) (int, error) {
	n := len(p)
	atomic.AddInt64(&wc.Total, int64(n))
	return n, nil
}

const (
	wsOutputCoalesceWindow   = 12 * time.Millisecond
	wsOutputCoalesceBytes    = 16 << 10
	wsOutputMaxFrameBytes    = 32 << 10
	wsOutputEchoMaxBytes     = 512
	wsOutputBurstGapDuration = 20 * time.Millisecond
)

type wsOutput struct {
	ws        *websocket.Conn
	mu        *sync.Mutex
	bufMu     sync.Mutex
	buf       []byte
	timer     *time.Timer
	lastWrite time.Time
	closed    bool
	lastErr   error
}

func (w *wsOutput) writeFrame(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if w.mu != nil {
		w.mu.Lock()
		defer w.mu.Unlock()
	}
	// SSH is a byte stream. Binary WebSocket frames avoid UTF-8 validation,
	// preserve multibyte characters split across reads and reduce output copies.
	// Slice large bursts into bounded frames so high-throughput commands (cat, top)
	// stream smoothly without stalling the browser main thread.
	for len(data) > 0 {
		n := len(data)
		if n > wsOutputMaxFrameBytes {
			n = wsOutputMaxFrameBytes
		}
		if err := w.ws.WriteMessage(websocket.BinaryMessage, data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

var wsOutputBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, wsOutputCoalesceBytes)
		return &b
	},
}

func acquireWsOutputBuf(minCap int) *[]byte {
	bp := wsOutputBufPool.Get().(*[]byte)
	if cap(*bp) < minCap {
		b := make([]byte, 0, minCap)
		*bp = b
	} else {
		*bp = (*bp)[:0]
	}
	return bp
}

func releaseWsOutputBuf(bp *[]byte) {
	if bp == nil || cap(*bp) > wsOutputMaxFrameBytes*2 {
		return
	}
	*bp = (*bp)[:0]
	wsOutputBufPool.Put(bp)
}

func (w *wsOutput) Flush() error {
	w.bufMu.Lock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if len(w.buf) == 0 {
		err := w.lastErr
		w.bufMu.Unlock()
		return err
	}
	bp := acquireWsOutputBuf(len(w.buf))
	*bp = append(*bp, w.buf...)
	w.buf = w.buf[:0]
	w.bufMu.Unlock()

	err := w.writeFrame(*bp)
	releaseWsOutputBuf(bp)
	if err != nil {
		w.bufMu.Lock()
		w.lastErr = err
		w.bufMu.Unlock()
	}
	return err
}

func (w *wsOutput) Close() {
	w.bufMu.Lock()
	w.closed = true
	w.bufMu.Unlock()
	_ = w.Flush()
}

func (w *wsOutput) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.bufMu.Lock()
	if w.lastErr != nil {
		err := w.lastErr
		w.bufMu.Unlock()
		return 0, err
	}
	if w.closed {
		w.bufMu.Unlock()
		return 0, io.ErrClosedPipe
	}
	now := time.Now()
	isInteractiveEcho := len(w.buf) == 0 && len(p) <= wsOutputEchoMaxBytes && (w.lastWrite.IsZero() || now.Sub(w.lastWrite) >= wsOutputBurstGapDuration)
	w.lastWrite = now
	if isInteractiveEcho {
		bp := acquireWsOutputBuf(len(p))
		*bp = append(*bp, p...)
		w.bufMu.Unlock()
		err := w.writeFrame(*bp)
		releaseWsOutputBuf(bp)
		if err != nil {
			w.bufMu.Lock()
			w.lastErr = err
			w.bufMu.Unlock()
			return 0, err
		}
		return len(p), nil
	}

	w.buf = append(w.buf, p...)
	if len(w.buf) >= wsOutputCoalesceBytes {
		if w.timer != nil {
			w.timer.Stop()
			w.timer = nil
		}
		bp := acquireWsOutputBuf(len(w.buf))
		*bp = append(*bp, w.buf...)
		w.buf = w.buf[:0]
		w.bufMu.Unlock()
		err := w.writeFrame(*bp)
		releaseWsOutputBuf(bp)
		if err != nil {
			w.bufMu.Lock()
			w.lastErr = err
			w.bufMu.Unlock()
			return 0, err
		}
		return len(p), nil
	}
	if w.timer == nil {
		w.timer = time.AfterFunc(wsOutputCoalesceWindow, func() {
			_ = w.Flush()
		})
	}
	w.bufMu.Unlock()
	return len(p), nil
}

type SSHClient struct {
	Username           string `json:"username"`
	Password           string `json:"password"`
	Hostname           string `json:"hostname"`
	Port               int    `json:"port"`
	LoginType          int    `json:"logintype"`
	PrivateKey         string `json:"privateKey"`
	Passphrase         string `json:"passphrase"`
	ProxyHost          string `json:"proxyHost"`
	ProxyPort          int    `json:"proxyPort"`
	ProxyUser          string `json:"proxyUser"`
	ProxyPass          string `json:"proxyPass"`
	HostKeyAction      string `json:"hostKeyAction,omitempty"`
	HostKeyFingerprint string `json:"hostKeyFingerprint,omitempty"`
	TrustScope         string `json:"trustScope,omitempty"`
	Client             *ssh.Client
	Sftp               *sftp.Client
	StdinPipe          io.WriteCloser
	Session            *ssh.Session
	wsWriteMu          *sync.Mutex
	wsOut              *wsOutput
	OnStage            func(stage, label string) `json:"-"`
	closeOnce          *sync.Once
}

func NewSSHClient() SSHClient {
	client := SSHClient{}
	client.Port = 22
	client.wsWriteMu = &sync.Mutex{}
	client.closeOnce = &sync.Once{}
	return client
}

// ZeroBytes overwrites sensitive byte slices (passwords, private keys,
// passphrases, decoded credential JSON) so secrets do not linger in memory.
func ZeroBytes(b []byte) {
	clear(b)
}

// ClearSecrets wipes credential fields from SSHClient after authentication
// completes or when the connection closes.
func (sclient *SSHClient) ClearSecrets() {
	if sclient == nil {
		return
	}
	sclient.Password = ""
	sclient.PrivateKey = ""
	sclient.Passphrase = ""
	sclient.ProxyPass = ""
}

func (sclient *SSHClient) Close() {
	if sclient.closeOnce == nil {
		sclient.closeOnce = &sync.Once{}
	}
	sclient.closeOnce.Do(func() {
		defer func() {
			if err := recover(); err != nil {
				log.Println("SSHClient Close recover from panic: ", err)
			}
		}()
		if sclient.wsOut != nil {
			sclient.wsOut.Close()
		}
		if sclient.Client != nil {
			_ = sclient.Client.Close()
		}
		if sclient.StdinPipe != nil {
			_ = sclient.StdinPipe.Close()
		}
		if sclient.Session != nil {
			_ = sclient.Session.Close()
		}
		if sclient.Sftp != nil {
			_ = sclient.Sftp.Close()
		}
		sclient.ClearSecrets()
	})
}
