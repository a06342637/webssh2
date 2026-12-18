#!/bin/sh
# WebSSH 部署向导
set -e
umask 077

echo ""
echo "╔══════════════════════════════════════╗"
echo "║         WebSSH 部署向导              ║"
echo "╚══════════════════════════════════════╝"
echo ""

# 检测宿主机是否同时具有全局 IPv6 地址和默认 IPv6 路由。
# 优先使用 iproute2；精简 Linux 系统则读取 /proc 作为回退。
has_usable_ipv6() {
    if command -v ip >/dev/null 2>&1; then
        if ip -6 addr show scope global 2>/dev/null | grep -q 'inet6 ' && \
           ip -6 route show default 2>/dev/null | grep -q '^default'; then
            return 0
        fi
        return 1
    fi

    if [ -r /proc/net/if_inet6 ] && [ -r /proc/net/ipv6_route ]; then
        if awk '$4 == "00" && $6 != "lo" { found = 1 } END { exit !found }' /proc/net/if_inet6 2>/dev/null && \
           awk '$1 == "00000000000000000000000000000000" && $2 == "00000000" && $10 != "lo" { found = 1 } END { exit !found }' /proc/net/ipv6_route 2>/dev/null; then
            return 0
        fi
    fi

    return 1
}

# 检测已启动容器内是否具有 IPv6 地址和到公网 IPv6 地址的路由。
container_has_usable_ipv6() {
    docker compose exec -T webssh sh -c 'ip -6 addr show scope global 2>/dev/null | grep -q "inet6 " && ip -6 route get 2606:4700:4700::1111 >/dev/null 2>&1 && ping -6 -c 1 -W 3 2606:4700:4700::1111 >/dev/null 2>&1'
}

install_ipv6_egress_helper() {
    helper_dir=$(dirname "$0")
    helper_path="$helper_dir/scripts/webssh-ipv6-egress.sh"
    unit_path="$helper_dir/scripts/webssh-ipv6-egress.service"
    if [ ! -f "$helper_path" ] || [ ! -f "$unit_path" ]; then
        echo "⚠️  IPv6 helper files are missing; continuing without automatic Docker IPv6 NAT."
        return 0
    fi
    if [ "$(id -u)" -ne 0 ] || ! command -v install >/dev/null 2>&1; then
        echo "⚠️  未以 root 运行，无法安装持久化 IPv6 Docker 出口规则。"
        return 0
    fi
    install -m 700 "$helper_path" /usr/local/sbin/webssh-ipv6-egress
    install -m 644 "$unit_path" /etc/systemd/system/webssh-ipv6-egress.service
    if command -v systemctl >/dev/null 2>&1; then
        systemctl daemon-reload >/dev/null 2>&1 || true
        systemctl enable webssh-ipv6-egress.service >/dev/null 2>&1 || true
    fi
}

# 统计 UTF-8 码点数量，不依赖宿主机 locale；od 是 POSIX 基础工具。
utf8_char_count() {
    count=0
    for byte in $(printf '%s' "$1" | LC_ALL=C od -An -tu1); do
        if [ "$byte" -lt 128 ] || [ "$byte" -gt 191 ]; then
            count=$((count + 1))
        fi
    done
    printf '%s' "$count"
}

# 使用 Compose .env 的单引号值，避免密码里的 $ 被变量插值。
# Compose dotenv 支持用 \' 表示单引号；其他字符（含反斜杠和双引号）保持原样。
escape_dotenv_value() {
    printf '%s' "$1" | sed "s/'/\\\\'/g"
}

# ── 1. 端口 ──────────────────────────────────────────────────────────────────
while :; do
    printf "服务端口 [默认 8008，直接回车跳过]: "
    IFS= read -r PORT_INPUT
    if [ -z "$PORT_INPUT" ]; then
        PORT_INPUT=8008
        break
    fi
    if printf '%s' "$PORT_INPUT" | grep -Eq '^[1-9][0-9]{0,4}$' && [ "$PORT_INPUT" -le 65535 ]; then
        break
    fi
    echo "  端口必须是 1-65535 之间的整数。"
done

echo ""
echo "  默认监听 0.0.0.0，安装后可直接通过服务器 IP 或指向服务器的域名访问。"
echo "  公网使用建议尽快配置 HTTPS/WSS；裸 HTTP 会明文传输 Web 登录和 SSH 凭据。"
printf "是否仅允许本机反向代理访问？(y=仅监听 127.0.0.1  [回车]=监听所有网卡): "
IFS= read -r PUBLIC_BIND_INPUT
if [ "$PUBLIC_BIND_INPUT" = "y" ] || [ "$PUBLIC_BIND_INPUT" = "Y" ]; then
    BIND_ADDRESS=127.0.0.1
else
    BIND_ADDRESS=0.0.0.0
fi

# ── 2. 页脚 ──────────────────────────────────────────────────────────────────
echo ""
printf "是否显示底部版权页脚？([回车]=显示  n=不显示): "
IFS= read -r FOOTER_INPUT
if [ "$FOOTER_INPUT" = "n" ] || [ "$FOOTER_INPUT" = "N" ]; then
    SHOW_FOOTER=false
else
    SHOW_FOOTER=true
fi

# ── 3. Web 登录验证 ───────────────────────────────────────────────────────────
echo ""
echo "  [Web 登录验证说明] 启用后浏览器打开页面时会先弹出账号密码对话框，"
echo "  输入正确才能看到 SSH 登录界面。适合将 WebSSH 暴露在公网时使用。"
echo "  与 SSH 本身的账号密码无关，是两层独立的验证。"
printf "是否启用 Web 登录验证？(y=启用  [回车]=不启用): "
IFS= read -r AUTH_INPUT
AUTH_INFO=""
if [ "$AUTH_INPUT" = "y" ] || [ "$AUTH_INPUT" = "Y" ]; then
    while :; do
        printf "  用户名: "
        IFS= read -r AUTH_USER
        case "$AUTH_USER" in
            ""|*:*)
                echo "  用户名不能为空，也不能包含冒号。"
                continue
                ;;
        esac
        printf "  密码: "
        if [ -t 0 ] && command -v stty >/dev/null 2>&1; then
            stty -echo
            IFS= read -r AUTH_PASS
            stty echo
            echo ""
        else
            IFS= read -r AUTH_PASS
        fi
        if [ -z "$AUTH_PASS" ]; then
            echo "  密码不能为空。"
            continue
        fi
        AUTH_INFO="${AUTH_USER}:${AUTH_PASS}"
        break
    done
fi

# ── 4. 游客策略与书签管理员 ────────────────────────────────────────────────────────────────
echo ""
echo "  [游客连接说明] 默认允许未登录书签账号的访客使用 SSH/SFTP 和分享链接。"
echo "  禁止后，必须先登录 WebSSH 书签账号，或通过已配置的 Web 页面 Basic Auth。"
printf "是否禁止游客直接连接 SSH/SFTP？(y=必须登录  [回车]=允许游客): "
IFS= read -r REQUIRE_ACCOUNT_INPUT
if [ "$REQUIRE_ACCOUNT_INPUT" = "y" ] || [ "$REQUIRE_ACCOUNT_INPUT" = "Y" ]; then
    REQUIRE_ACCOUNT=true
else
    REQUIRE_ACCOUNT=false
fi

echo ""
echo "  [脚本书签管理员说明]"
echo "  该账号用于登录账号同步、同步脚本书签和 Emoji 分类，"
echo "  并可进入账号管理和页面版本更新。"
echo "  它不是 SSH 服务器账号，也不是可选的 Web 页面登录验证账号。"
echo "  默认用户名是 admin；密码留空会自动随机生成，并只在首次启动的 Docker 日志中打印。"
while :; do
    printf "书签管理员用户名 [默认 admin]: "
    IFS= read -r ADMIN_USER
    if [ -z "$ADMIN_USER" ]; then
        ADMIN_USER=admin
    fi
    if printf "%s" "$ADMIN_USER" | grep -Eq '^[A-Za-z0-9]{5,32}$'; then
        break
    fi
    echo "  书签管理员用户名只能使用 5-32 位字母或数字。"
done

while :; do
    printf "书签管理员密码 [回车=自动随机生成；至少 7 个字符，最多 72 UTF-8 字节]: "
    if [ -t 0 ] && command -v stty >/dev/null 2>&1; then
        stty -echo
        IFS= read -r ADMIN_PASS
        stty echo
        echo ""
    else
        IFS= read -r ADMIN_PASS
    fi
    if [ -z "$ADMIN_PASS" ]; then
        break
    fi
    ADMIN_PASS_CHARS=$(utf8_char_count "$ADMIN_PASS")
    ADMIN_PASS_BYTES=$(printf '%s' "$ADMIN_PASS" | wc -c | tr -d '[:space:]')
    if [ "$ADMIN_PASS_CHARS" -ge 7 ] && [ "$ADMIN_PASS_BYTES" -le 72 ]; then
        break
    fi
    if [ "$ADMIN_PASS_CHARS" -lt 7 ]; then
        echo "  书签管理员密码必须大于 6 位；也可以直接回车自动随机生成。"
    else
        echo "  书签管理员密码不能超过 72 个 UTF-8 字节（bcrypt 安全限制）。"
    fi
done

# 检测宿主机全局单播 IPv4/IPv6（供 WEBSSH_SELF_HOSTS 防本机自连使用）。
detect_host_global_ips() {
    if command -v ip >/dev/null 2>&1; then
        ip -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | sort -u | tr '\n' ',' | sed 's/,$//'
        return 0
    fi
    return 0
}

# ── 5. 页面内更新 ─────────────────────────────────────────────────────────────
echo ""
echo "  [页面内更新说明] 启用后管理员可以在设置里执行 git pull + docker compose up -d --build。"
echo "  该功能需要 Docker Compose 部署，并会挂载当前源码目录和 Docker socket。"
printf "是否启用页面内版本更新？(y=启用  [回车]=禁用): "
IFS= read -r UPDATE_INPUT
if [ "$UPDATE_INPUT" = "y" ] || [ "$UPDATE_INPUT" = "Y" ]; then
    ENABLE_SELF_UPDATE=true
else
    ENABLE_SELF_UPDATE=false
fi

# ── 6. 出口 IP 隐匿与本机自连防护 ──────────────────────────────────────────────
echo ""
echo "  [本机与内网防护说明] WebSSH 默认禁止连接内网 IP，且永久禁止任何形式的“自己连自己”。"
DETECTED_SELF_HOSTS=$(detect_host_global_ips || true)
if [ -n "$DETECTED_SELF_HOSTS" ]; then
    echo "  已自动检测到本机网卡全局 IP: ${DETECTED_SELF_HOSTS}"
fi
printf "补充需要硬禁的建站机域名或公网 IP（逗号分隔，直接回车使用自动检测）: "
IFS= read -r EXTRA_SELF_HOSTS
SELF_HOSTS_VALUE="$DETECTED_SELF_HOSTS"
if [ -n "$EXTRA_SELF_HOSTS" ]; then
    if [ -n "$SELF_HOSTS_VALUE" ]; then
        SELF_HOSTS_VALUE="${SELF_HOSTS_VALUE},${EXTRA_SELF_HOSTS}"
    else
        SELF_HOSTS_VALUE="$EXTRA_SELF_HOSTS"
    fi
fi

echo ""
echo "  [出口 IP 隐匿说明] 默认由建站服务器直连目标 SSH（目标机 Last login 会看到本机 IP）。"
echo "  可选择通过 Cloudflare WARP 容器或自定义 SOCKS5/HTTP 代理统一出站隐藏本机真实 IP："
echo "    1) 不启用（默认直连）"
echo "    2) 启用内置 Cloudflare WARP sidecar（零额外 VPS，自动强制禁止直连回退）"
echo "    3) 使用自定义全局出口代理（如 socks5://user:pass@relay:1080 或 http://...）"
printf "请选择出口方式 [默认 1]: "
IFS= read -r EGRESS_MODE_INPUT
ENABLE_WARP_EGRESS=false
OUTBOUND_PROXY_VALUE=""
REQUIRE_OUTBOUND_PROXY_VALUE=false
case "$EGRESS_MODE_INPUT" in
    2)
        ENABLE_WARP_EGRESS=true
        REQUIRE_OUTBOUND_PROXY_VALUE=true
        ;;
    3)
        printf "  全局出口代理 URL (socks5:// 或 http://): "
        IFS= read -r OUTBOUND_PROXY_VALUE
        if [ -n "$OUTBOUND_PROXY_VALUE" ]; then
            printf "  代理不可用时是否严格禁止回退直连以防泄露真实 IP？([回车]=严格禁止  n=允许回退): "
            IFS= read -r STRICT_PROXY_INPUT
            if [ "$STRICT_PROXY_INPUT" = "n" ] || [ "$STRICT_PROXY_INPUT" = "N" ]; then
                REQUIRE_OUTBOUND_PROXY_VALUE=false
            else
                REQUIRE_OUTBOUND_PROXY_VALUE=true
            fi
        fi
        ;;
    *)
        ;;
esac

HOST_PROJECT_DIR=$(pwd -P 2>/dev/null || pwd)

# ── 写入 .env ─────────────────────────────────────────────────────────────────
ENV_TMP=$(mktemp ./.env.webssh.XXXXXX)
cleanup_env_tmp() {
    if [ -n "${ENV_TMP:-}" ] && [ -f "$ENV_TMP" ]; then
        rm -f "$ENV_TMP"
    fi
}
trap cleanup_env_tmp 0 1 2 15

ENV_BACKUP=""
if [ -f .env ]; then
    ENV_BACKUP=".env.backup.$(date +%Y%m%d-%H%M%S).$$"
    cp -p .env "$ENV_BACKUP"
    chmod 600 "$ENV_BACKUP"
fi

COMPOSE_FILES="docker-compose.yml"
if [ "$ENABLE_SELF_UPDATE" = "true" ]; then
    COMPOSE_FILES="${COMPOSE_FILES}:docker-compose.update.yml"
fi
if [ "$ENABLE_WARP_EGRESS" = "true" ]; then
    COMPOSE_FILES="${COMPOSE_FILES}:docker-compose.warp.yml"
fi

{
    if [ -f .env ]; then
        awk '
            /^[[:space:]]*(PORT|BIND_ADDRESS|SHOW_FOOTER|WEBSSH_REQUIRE_ACCOUNT|WEBSSH_ADMIN_USER|WEBSSH_ADMIN_PASSWORD|WEBSSH_ENABLE_SELF_UPDATE|WEBSSH_HOST_PROJECT_DIR|COMPOSE_FILE|AUTH_INFO|WEBSSH_SELF_HOSTS|WEBSSH_OUTBOUND_PROXY|WEBSSH_REQUIRE_OUTBOUND_PROXY)[[:space:]]*=/ { next }
            { print }
        ' .env
    fi
    printf 'PORT=%s\n' "$PORT_INPUT"
    printf 'BIND_ADDRESS=%s\n' "$BIND_ADDRESS"
    printf 'SHOW_FOOTER=%s\n' "$SHOW_FOOTER"
    printf 'WEBSSH_REQUIRE_ACCOUNT=%s\n' "$REQUIRE_ACCOUNT"
    printf "WEBSSH_ADMIN_USER='%s'\n" "$(escape_dotenv_value "$ADMIN_USER")"
    printf "WEBSSH_ADMIN_PASSWORD='%s'\n" "$(escape_dotenv_value "$ADMIN_PASS")"
    printf 'WEBSSH_ENABLE_SELF_UPDATE=%s\n' "$ENABLE_SELF_UPDATE"
    printf "WEBSSH_HOST_PROJECT_DIR='%s'\n" "$(escape_dotenv_value "$HOST_PROJECT_DIR")"
    printf 'COMPOSE_FILE=%s\n' "$COMPOSE_FILES"
    if [ -n "$SELF_HOSTS_VALUE" ]; then
        printf "WEBSSH_SELF_HOSTS='%s'\n" "$(escape_dotenv_value "$SELF_HOSTS_VALUE")"
    fi
    if [ -n "$OUTBOUND_PROXY_VALUE" ]; then
        printf "WEBSSH_OUTBOUND_PROXY='%s'\n" "$(escape_dotenv_value "$OUTBOUND_PROXY_VALUE")"
    fi
    printf 'WEBSSH_REQUIRE_OUTBOUND_PROXY=%s\n' "$REQUIRE_OUTBOUND_PROXY_VALUE"
    if [ -n "$AUTH_INFO" ]; then
        printf "AUTH_INFO='%s'\n" "$(escape_dotenv_value "$AUTH_INFO")"
    fi
} > "$ENV_TMP"
chmod 600 "$ENV_TMP"
mv "$ENV_TMP" .env
ENV_TMP=""
trap - 0 1 2 15

echo ""
echo "✅ 配置已写入 .env"
if [ -n "$ENV_BACKUP" ]; then
    echo "🧰 原配置已备份到 ${ENV_BACKUP}，未识别的自定义键已保留。"
fi
if [ -z "$ADMIN_PASS" ]; then
    echo "🔐 书签管理员密码将自动生成；首次启动后运行下面命令查看："
    echo "   docker compose logs webssh | grep -A8 \"WebSSH 管理员账号\""
else
    echo "🔐 书签管理员账号: ${ADMIN_USER}"
fi
echo ""

# ── IPv6 网络检测 ─────────────────────────────────────────────────────────────
# 有可用 IPv6 时保持安静；只有未检测到 IPv6 时才提示并等待确认。
HOST_IPV6_AVAILABLE=true
if ! has_usable_ipv6; then
    HOST_IPV6_AVAILABLE=false
    echo "⚠️  本机没有检测到可用的 IPv6 网络。"
    echo "   IPv6 服务器将不能通过本机直接连接 SSH。"
    echo "   如果需要支持 IPv6，请更换支持 IPv6 的服务器。"
    printf "按回车继续..."
    IFS= read -r IPV6_CONTINUE
    echo ""
fi

if [ "$HOST_IPV6_AVAILABLE" = "true" ]; then
    # A private Docker ULA subnet is not globally routed by providers. Install
    # a host-side, idempotent NAT helper only on machines that actually have a
    # public IPv6 route, avoiding a pointless boot-time wait on IPv4-only hosts.
    install_ipv6_egress_helper
fi

# ── 启动 ──────────────────────────────────────────────────────────────────────
echo "🚀 正在启动 WebSSH..."
docker compose up -d --build

if [ "$HOST_IPV6_AVAILABLE" = "true" ] && [ -x /usr/local/sbin/webssh-ipv6-egress ]; then
    if command -v systemctl >/dev/null 2>&1 && [ -f /etc/systemd/system/webssh-ipv6-egress.service ]; then
        # Keep the oneshot unit active so a later docker.service restart also
        # reapplies the NAT rule through PartOf=docker.service.
        systemctl restart webssh-ipv6-egress.service >/dev/null 2>&1 || \
            /usr/local/sbin/webssh-ipv6-egress --quiet || true
    else
        /usr/local/sbin/webssh-ipv6-egress --quiet || true
    fi
fi

if [ "$HOST_IPV6_AVAILABLE" = "true" ] && ! container_has_usable_ipv6; then
    echo ""
    echo "⚠️  宿主机支持 IPv6，但 WebSSH 容器内没有检测到可用的 IPv6 路由。"
    echo "   已尝试自动配置 IPv6 NAT；如果仍失败，请检查宿主机防火墙是否允许 IPv6 转发。"
fi

echo ""
if [ "$BIND_ADDRESS" = "127.0.0.1" ]; then
    echo "🌐 启动成功！服务仅监听本机: http://127.0.0.1:${PORT_INPUT}"
    echo "   请通过 Nginx/Caddy 配置 HTTPS 反向代理后访问。"
else
    echo "🌐 启动成功！浏览器打开: http://你的服务器IP:${PORT_INPUT}"
    echo "⚠️  公网使用时请尽快配置 HTTPS/WSS；HTTP 会明文传输 Web 登录和 SSH 凭据。"
fi
if [ -z "$ADMIN_PASS" ]; then
    echo "🔐 随机书签管理员密码查看命令: docker compose logs webssh | grep -A8 \"WebSSH 管理员账号\""
fi
echo ""
