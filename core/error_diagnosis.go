package core

import "strings"

// ConnectionErrorDiagnosis translates low-level network, egress policy, and
// SSH handshake errors into clear Chinese troubleshooting guidance.
type ConnectionErrorDiagnosis struct {
	Code    string `json:"code"`
	Title   string `json:"title"`
	Hint    string `json:"hint"`
	Message string `json:"message"`
}

func DiagnoseConnectionError(err error) ConnectionErrorDiagnosis {
	raw := ""
	if err != nil {
		raw = strings.TrimSpace(err.Error())
	}
	lower := strings.ToLower(raw)

	switch {
	case strings.Contains(lower, "blocked self/host target"):
		return ConnectionErrorDiagnosis{
			Code:    "egress_self_blocked",
			Title:   "安全策略禁止连接 WebSSH 本机地址",
			Hint:    "为防止建站服务器被反连或横向渗透，已永久禁止连接回环地址（127.0.0.1 / ::1）、本机网卡、容器宿主机网关、建站机自身公网 IP 及当前站点域名。",
			Message: raw,
		}
	case strings.Contains(lower, "outbound proxy required"):
		return ConnectionErrorDiagnosis{
			Code:    "outbound_proxy_required",
			Title:   "服务端强制出口代理未配置",
			Hint:    "服务端已开启 WEBSSH_REQUIRE_OUTBOUND_PROXY=true，为防止暴露建站服务器真实 IP 已拒绝直连。请在服务端配置 WEBSSH_OUTBOUND_PROXY（例如 WARP sidecar 或 SOCKS5/HTTP 代理）。",
			Message: raw,
		}
	case strings.Contains(lower, "outbound proxy unavailable"), strings.Contains(lower, "invalid webssh_outbound_proxy"):
		return ConnectionErrorDiagnosis{
			Code:    "outbound_proxy_unavailable",
			Title:   "服务端出口代理不可用（已阻止直连防泄露 IP）",
			Hint:    "当前无法通过服务端配置的出口代理建立连接。为避免泄露建站机真实 IP，系统已中止直连回退；请检查 WARP 容器或出口代理服务是否正常运行。",
			Message: raw,
		}
	case strings.Contains(lower, "blocked private/internal"):
		return ConnectionErrorDiagnosis{
			Code:    "egress_private_blocked",
			Title:   "安全策略拦截了内网/私有地址",
			Hint:    "当前服务端已开启私网拦截 (WEBSSH_BLOCK_PRIVATE_TARGETS=true)，禁止连接 127.0.0.1、局域网或云元数据地址。请确认目标为公网 IP，或在服务端白名单中放行。",
			Message: raw,
		}
	case strings.Contains(lower, "webssh_allowed_targets"):
		return ConnectionErrorDiagnosis{
			Code:    "egress_not_allowlisted",
			Title:   "目标地址不在允许白名单内",
			Hint:    "服务端启用了 WEBSSH_ALLOWED_TARGETS 出口白名单，请检查目标主机/IP 是否已加入白名单。",
			Message: raw,
		}
	case strings.Contains(lower, "no such host"), strings.Contains(lower, "resolve target host"), strings.Contains(lower, "has no ip address"):
		return ConnectionErrorDiagnosis{
			Code:    "dns_failed",
			Title:   "域名解析 (DNS) 失败",
			Hint:    "无法将主机名解析为 IP 地址。请检查域名拼写是否正确、DNS 解析是否已生效，或尝试直接填写服务器 IP 地址。",
			Message: raw,
		}
	case strings.Contains(lower, "connection refused"):
		return ConnectionErrorDiagnosis{
			Code:    "connection_refused",
			Title:   "目标端口拒绝连接",
			Hint:    "服务器已可达，但目标端口没有 SSH 服务监听或被拒绝。请核对 SSH 端口号（默认 22），并检查目标机 sshd 是否正在运行。",
			Message: raw,
		}
	case strings.Contains(lower, "i/o timeout"), strings.Contains(lower, "deadline exceeded"), strings.Contains(lower, "timed out"), strings.Contains(lower, "ttl expired"):
		return ConnectionErrorDiagnosis{
			Code:    "timeout",
			Title:   "连接超时（服务器无响应）",
			Hint:    "请求在规定时间内未收到响应。请检查目标服务器云安全组 / 防火墙（iptables / ufw / firewalld）是否放行该端口，以及当前网络链路是否丢包。",
			Message: raw,
		}
	case strings.Contains(lower, "network is unreachable"), strings.Contains(lower, "network unreachable"), strings.Contains(lower, "host unreachable"), strings.Contains(lower, "no route to host"):
		return ConnectionErrorDiagnosis{
			Code:    "network_unreachable",
			Title:   "目标服务器不可达或无路由",
			Hint:    "出口网络无法到达目标地址（目标服务器可能已关机、防火墙丢弃或无路由）。请检查目标 IP 是否正确、服务器是否开机以及防火墙规则。",
			Message: raw,
		}
	case strings.Contains(lower, "unable to authenticate"), strings.Contains(lower, "permission denied"):
		return ConnectionErrorDiagnosis{
			Code:    "auth_failed",
			Title:   "SSH 身份认证失败",
			Hint:    "用户名、密码或私钥未通过验证。请核对账号名（如 root / ubuntu / debian）、密码大小写，或确认目标机 ~/.ssh/authorized_keys 与 sshd_config 登录方式配置。",
			Message: raw,
		}
	case strings.Contains(lower, "parse private key"), strings.Contains(lower, "passphrase"):
		return ConnectionErrorDiagnosis{
			Code:    "invalid_private_key",
			Title:   "私钥格式错误或口令不匹配",
			Hint:    "未能解析您输入的私钥。请粘贴完整的 OpenSSH / PEM 私钥内容（包含 BEGIN/END 头尾行）；若私钥已加密，请填写正确的 Passphrase 口令。",
			Message: raw,
		}
	case strings.Contains(lower, "no common algorithm"), strings.Contains(lower, "handshake failed"):
		return ConnectionErrorDiagnosis{
			Code:    "handshake_failed",
			Title:   "SSH 协议协商失败",
			Hint:    "与目标服务器的加密算法协商未成功或目标端口并非 SSH 服务。若是老旧系统设备，可在服务端环境变量设置 WEBSSH_ALLOW_LEGACY_CIPHERS=true。",
			Message: raw,
		}
	case strings.Contains(lower, "connection reset"), strings.Contains(lower, "eof"):
		return ConnectionErrorDiagnosis{
			Code:    "connection_reset",
			Title:   "连接被远端意外中断",
			Hint:    "远端主机在握手阶段主动关闭了连接，常见于 Fail2ban / TCP Wrappers 封禁 IP 或目标机连接数已满。",
			Message: raw,
		}
	default:
		return ConnectionErrorDiagnosis{
			Code:    "connect_failed",
			Title:   "SSH 连接失败",
			Hint:    "请核对主机地址、端口、登录凭据及网络连通性后重试。",
			Message: raw,
		}
	}
}
