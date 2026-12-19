package controller

import (
	"errors"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
)

var sshSlots = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

// Long-lived terminals must not exhaust the short-lived SSH work budget.
var terminalSlots = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

func acquireTerminalSlot(client string) (func(), error) {
	if runtimeShuttingDown.Load() {
		return nil, errRuntimeShuttingDown
	}
	release, ok := tryAcquireClientSlot(client, &terminalSlots,
		envPositiveInt("WEBSSH_MAX_TERMINALS", 64),
		envPositiveInt("WEBSSH_MAX_TERMINALS_PER_CLIENT", 32))
	if !ok {
		return nil, errors.New("SSH 终端数量已达上限，请关闭不用的标签后重试，或联系管理员调整 WEBSSH_MAX_TERMINALS / WEBSSH_MAX_TERMINALS_PER_CLIENT")
	}
	return release, nil
}

var uploadSlots = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

var downloadSlots = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

var folderArchiveSlots = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

var uploadProgressSlots = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

var rdpSlots = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

// Long-lived network monitor WebSockets use their own budget so they cannot
// starve short-lived SSH/SFTP operations.
var sysInfoNetSlots = struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}{Clients: make(map[string]int)}

func acquireClientSlot(c *gin.Context, slots *struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}, globalLimit, clientLimit int, message string) (func(), bool) {
	if runtimeShuttingDown.Load() {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, ResponseBody{Msg: errRuntimeShuttingDown.Error()})
		return nil, false
	}
	release, ok := tryAcquireClientSlot(requestIP(c), slots, globalLimit, clientLimit)
	if !ok {
		c.Header("Retry-After", "5")
		c.AbortWithStatusJSON(http.StatusTooManyRequests, ResponseBody{Msg: message})
	}
	return release, ok
}

func tryAcquireClientSlot(client string, slots *struct {
	sync.Mutex
	Total   int
	Clients map[string]int
}, globalLimit, clientLimit int) (func(), bool) {
	slots.Lock()
	if slots.Total >= globalLimit || slots.Clients[client] >= clientLimit {
		slots.Unlock()
		return nil, false
	}
	slots.Total++
	slots.Clients[client]++
	slots.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			slots.Lock()
			slots.Total--
			slots.Clients[client]--
			if slots.Clients[client] <= 0 {
				delete(slots.Clients, client)
			}
			slots.Unlock()
		})
	}, true
}

func acquireSSHSlot(c *gin.Context) (func(), bool) {
	if runtimeShuttingDown.Load() {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, ResponseBody{Msg: errRuntimeShuttingDown.Error()})
		return nil, false
	}
	globalLimit := envPositiveInt("WEBSSH_MAX_CONCURRENT_SSH", 64)
	clientLimit := envPositiveInt("WEBSSH_MAX_CONCURRENT_SSH_PER_CLIENT", 8)
	client := requestIP(c)

	sshSlots.Lock()
	if sshSlots.Total >= globalLimit || sshSlots.Clients[client] >= clientLimit {
		sshSlots.Unlock()
		c.Header("Retry-After", "5")
		c.AbortWithStatusJSON(http.StatusTooManyRequests, ResponseBody{Msg: "SSH 连接任务过多，请稍后重试"})
		return nil, false
	}
	sshSlots.Total++
	sshSlots.Clients[client]++
	sshSlots.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			sshSlots.Lock()
			sshSlots.Total--
			sshSlots.Clients[client]--
			if sshSlots.Clients[client] <= 0 {
				delete(sshSlots.Clients, client)
			}
			sshSlots.Unlock()
		})
	}, true
}

func acquireUploadSlot(c *gin.Context) (func(), bool) {
	return acquireClientSlot(c, &uploadSlots,
		envPositiveInt("WEBSSH_MAX_CONCURRENT_UPLOADS", 4),
		envPositiveInt("WEBSSH_MAX_CONCURRENT_UPLOADS_PER_CLIENT", 2),
		"上传任务过多，请稍后重试")
}

func acquireDownloadSlot(c *gin.Context) (func(), bool) {
	return acquireClientSlot(c, &downloadSlots,
		envPositiveInt("WEBSSH_MAX_CONCURRENT_DOWNLOADS", 16),
		envPositiveInt("WEBSSH_MAX_CONCURRENT_DOWNLOADS_PER_CLIENT", 3),
		"下载任务过多，请稍后重试")
}

func acquireFolderArchiveSlot(c *gin.Context) (func(), bool) {
	return acquireClientSlot(c, &folderArchiveSlots,
		envPositiveInt("WEBSSH_MAX_CONCURRENT_FOLDER_ARCHIVES", 8),
		envPositiveInt("WEBSSH_MAX_CONCURRENT_FOLDER_ARCHIVES_PER_CLIENT", 2),
		"文件夹压缩任务过多，请稍后重试")
}

func acquireUploadProgressSlot(c *gin.Context) (func(), bool) {
	return acquireClientSlot(c, &uploadProgressSlots,
		envPositiveInt("WEBSSH_MAX_UPLOAD_PROGRESS_CONNECTIONS", 32),
		envPositiveInt("WEBSSH_MAX_UPLOAD_PROGRESS_CONNECTIONS_PER_CLIENT", 4),
		"上传进度连接过多，请稍后重试")
}

func acquireSysInfoNetSlot(c *gin.Context) (func(), bool) {
	return acquireClientSlot(c, &sysInfoNetSlots,
		envPositiveInt("WEBSSH_MAX_SYSINFO_NET", 32),
		envPositiveInt("WEBSSH_MAX_SYSINFO_NET_PER_CLIENT", 4),
		"网络监控连接过多，请稍后重试")
}

// acquireRDPSlot 限制并发 RDP 会话。每条会话都占着一个到目标机的 TLS
// 连接和两个转发 goroutine，单客户端默认比 SSH 更紧一些。
func acquireRDPSlot(c *gin.Context) (func(), bool) {
	return acquireClientSlot(c, &rdpSlots,
		envPositiveInt("WEBSSH_MAX_CONCURRENT_RDP", 16),
		envPositiveInt("WEBSSH_MAX_CONCURRENT_RDP_PER_CLIENT", 4),
		"RDP 连接任务过多，请稍后重试")
}
