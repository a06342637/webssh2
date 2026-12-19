#!/bin/sh
# WebSSH 出口模式一键切换工具（CF WARP 隐匿出口 <-> 本地直连 <-> 自定义代理）
#
# 用法：
#   sh egress.sh cf               切换到 Cloudflare WARP 出口（自动获取 CF 出口 IP，严格防直连泄露）
#   sh egress.sh local            切换到本地服务器直连出口（自动停止 WARP 容器）
#   sh egress.sh proxy <URL>      切换到自定义 SOCKS5/HTTP 出口代理（如 socks5://relay:1080）
#   sh egress.sh status           查看当前出口模式与实时出口 IP
#
# 安装后也可在任意目录直接使用全局快捷命令：
#   webssh-egress cf | webssh-egress local | webssh-egress status
set -eu
umask 077

PROJECT_DIR=""
ACTION=""
PROXY_URL=""

usage() {
    cat <<'EOF'
WebSSH 出口切换命令：

  webssh-egress cf              切换到 Cloudflare WARP 出口（隐藏建站机真实 IP，禁止直连回退）
  webssh-egress local           切换到本地直连出口（释放 WARP 容器）
  webssh-egress proxy <URL>     切换到自定义出口代理（socks5:// 或 http://，禁止直连回退）
  webssh-egress status          查看当前出口模式、容器状态与实时出口 IP

也可在项目目录内运行：
  sh egress.sh cf | local | proxy <URL> | status
EOF
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --project-dir)
            [ "$#" -ge 2 ] || { echo "ERROR: --project-dir 缺少目录参数" >&2; exit 1; }
            PROJECT_DIR=$2
            shift 2
            ;;
        -h|--help|help)
            usage
            exit 0
            ;;
        *)
            if [ -z "$ACTION" ]; then
                ACTION=$1
                shift
            elif [ "$ACTION" = "proxy" ] && [ -z "$PROXY_URL" ]; then
                PROXY_URL=$1
                shift
            else
                echo "ERROR: 未知参数: $1" >&2
                usage >&2
                exit 1
            fi
            ;;
    esac
done

[ -n "$ACTION" ] || ACTION="status"

if [ -z "$PROJECT_DIR" ]; then
    SCRIPT_DIR=$(dirname "$0")
    PROJECT_DIR=$(CDPATH= cd -P "$SCRIPT_DIR" 2>/dev/null && pwd) || { echo "ERROR: 无法定位 WebSSH 项目目录" >&2; exit 1; }
fi
cd "$PROJECT_DIR"

[ -f docker-compose.yml ] || { echo "ERROR: 未在 $PROJECT_DIR 找到 docker-compose.yml" >&2; exit 1; }
command -v docker >/dev/null 2>&1 || { echo "ERROR: 未安装 docker" >&2; exit 1; }
docker compose version >/dev/null 2>&1 || { echo "ERROR: Docker Compose v2 不可用" >&2; exit 1; }

escape_dotenv_value() {
    printf '%s' "$1" | tr -d '\r\n' | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/\$/\\$/g'
}

read_env_val() {
    key=$1
    [ -f .env ] || return 0
    awk -v k="$key" '
        $0 ~ "^[[:space:]]*" k "[[:space:]]*=" {
            sub("^[[:space:]]*" k "[[:space:]]*=", "")
            gsub(/^[[:space:]]+|[[:space:]]+$/, "")
            if ((substr($0, 1, 1) == "'"'"'" && substr($0, length($0), 1) == "'"'"'") ||
                (substr($0, 1, 1) == "\"" && substr($0, length($0), 1) == "\"")) {
                $0 = substr($0, 2, length($0) - 2)
            }
            val = $0
        }
        END { if (val != "") print val }
    ' .env
}

env_bool_true() {
    case "$(printf '%s' "$1" | tr '[:upper:]' '[:lower:]')" in
        true|1|yes) return 0 ;;
        *) return 1 ;;
    esac
}

detect_host_self_ips() {
    ips=""
    if command -v curl >/dev/null 2>&1; then
        pub4=$(curl -4 -fsS --max-time 4 https://api.ipify.org 2>/dev/null | tr -d '[:space:]' || true)
        pub6=$(curl -6 -fsS --max-time 4 https://api64.ipify.org 2>/dev/null | tr -d '[:space:]' || true)
        [ -n "$pub4" ] && ips="${ips}${ips:+,}${pub4}"
        [ -n "$pub6" ] && [ "$pub6" != "$pub4" ] && ips="${ips}${ips:+,}${pub6}"
    fi
    if command -v ip >/dev/null 2>&1; then
        for a in $(ip -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1); do
            case ",${ips}," in
                *",${a},"*) ;;
                *) ips="${ips}${ips:+,}${a}" ;;
            esac
        done
    fi
    printf '%s' "$ips"
}

merge_self_hosts() {
    existing=$(read_env_val WEBSSH_SELF_HOSTS)
    detected=$(detect_host_self_ips || true)
    merged="$existing"
    if [ -n "$detected" ]; then
        old_ifs=$IFS
        IFS=,
        for item in $detected; do
            [ -n "$item" ] || continue
            case ",${merged}," in
                *",${item},"*) ;;
                *) merged="${merged}${merged:+,}${item}" ;;
            esac
        done
        IFS=$old_ifs
    fi
    printf '%s' "$merged"
}

install_global_shortcut() {
    [ "$(id -u)" -eq 0 ] || return 0
    [ -d /usr/local/bin ] || return 0
    cat > /usr/local/bin/webssh-egress <<EOF
#!/bin/sh
exec sh "${PROJECT_DIR}/egress.sh" --project-dir "${PROJECT_DIR}" "\$@"
EOF
    chmod 755 /usr/local/bin/webssh-egress 2>/dev/null || true
}

update_env_egress() {
    new_mode=$1
    new_compose=$2
    new_proxy=$3
    new_require=$4
    new_self_hosts=$5

    env_tmp=$(mktemp ./.env.egress.XXXXXX)
    trap 'rm -f "$env_tmp"' 0 1 2 15
    {
        if [ -f .env ]; then
            awk '
                /^[[:space:]]*(COMPOSE_FILE|WEBSSH_EGRESS_MODE|WEBSSH_OUTBOUND_PROXY|WEBSSH_REQUIRE_OUTBOUND_PROXY|WEBSSH_SELF_HOSTS)[[:space:]]*=/ { next }
                { print }
            ' .env
        fi
        printf 'COMPOSE_FILE=%s\n' "$new_compose"
        printf 'WEBSSH_EGRESS_MODE=%s\n' "$new_mode"
        printf 'WEBSSH_OUTBOUND_PROXY="%s"\n' "$(escape_dotenv_value "$new_proxy")"
        printf 'WEBSSH_REQUIRE_OUTBOUND_PROXY=%s\n' "$new_require"
        if [ -n "$new_self_hosts" ]; then
            printf 'WEBSSH_SELF_HOSTS="%s"\n' "$(escape_dotenv_value "$new_self_hosts")"
        fi
    } > "$env_tmp"
    chmod 600 "$env_tmp"
    mv "$env_tmp" .env
    trap - 0 1 2 15
}

wait_container_healthy() {
    cname=$1
    timeout_sec=$2
    waited=0
    while [ "$waited" -lt "$timeout_sec" ]; do
        st=$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else if .State.Running}}running{{else}}stopped{{end}}' "$cname" 2>/dev/null || echo "missing")
        if [ "$st" = "healthy" ] || [ "$st" = "running" ]; then
            return 0
        fi
        sleep 2
        waited=$((waited + 2))
    done
    return 1
}

fetch_warp_egress_info() {
    trace4=$(docker exec webssh-warp curl -fsS --max-time 8 --socks5-hostname 127.0.0.1:1080 https://1.1.1.1/cdn-cgi/trace 2>/dev/null || true)
    trace6=$(docker exec webssh-warp curl -fsS --max-time 8 --socks5-hostname 127.0.0.1:1080 'https://[2606:4700:4700::1111]/cdn-cgi/trace' 2>/dev/null || true)
    ip4=$(printf '%s\n' "$trace4" | awk -F= '$1=="ip"{print $2}' | tr -d '\r')
    ip6=$(printf '%s\n' "$trace6" | awk -F= '$1=="ip"{print $2}' | tr -d '\r')
    warp_state=$(printf '%s\n%s\n' "$trace4" "$trace6" | awk -F= '$1=="warp"{print $2; exit}' | tr -d '\r')
    colo=$(printf '%s\n%s\n' "$trace4" "$trace6" | awk -F= '$1=="colo"{print $2; exit}' | tr -d '\r')
    loc=$(printf '%s\n%s\n' "$trace4" "$trace6" | awk -F= '$1=="loc"{print $2; exit}' | tr -d '\r')

    echo "☁️  Cloudflare WARP 出口状态: ${warp_state:-unknown} (节点: ${colo:-?} / ${loc:-?})"
    if [ -n "$ip4" ]; then
        echo "🌐 当前 CF 出口 IPv4: ${ip4}"
    fi
    if [ -n "$ip6" ] && [ "$ip6" != "$ip4" ]; then
        echo "🌐 当前 CF 出口 IPv6: ${ip6}"
    fi
    if [ -z "$ip4" ] && [ -z "$ip6" ]; then
        echo "⚠️  暂未获取到 CF 出口 IP，请稍后运行 webssh-egress status 查看"
    fi
}

fetch_local_egress_info() {
    ip4=""
    ip6=""
    if command -v curl >/dev/null 2>&1; then
        ip4=$(curl -4 -fsS --max-time 5 https://api.ipify.org 2>/dev/null | tr -d '[:space:]' || true)
        ip6=$(curl -6 -fsS --max-time 5 https://api64.ipify.org 2>/dev/null | tr -d '[:space:]' || true)
    fi
    [ -n "$ip4" ] && echo "🌐 当前本地出口 IPv4: ${ip4}"
    [ -n "$ip6" ] && [ "$ip6" != "$ip4" ] && echo "🌐 当前本地出口 IPv6: ${ip6}"
    if [ -z "$ip4" ] && [ -z "$ip6" ]; then
        echo "ℹ️  未能自动探测公网出口 IP（本机直连模式已生效）"
    fi
}

build_compose_list() {
    want_warp=$1
    list="docker-compose.yml"
    self_update=$(read_env_val WEBSSH_ENABLE_SELF_UPDATE)
    if [ -f docker-compose.update.yml ] && env_bool_true "$self_update"; then
        list="${list}:docker-compose.update.yml"
    fi
    if [ "$want_warp" = "true" ] && [ -f docker-compose.warp.yml ]; then
        list="${list}:docker-compose.warp.yml"
    fi
    printf '%s' "$list"
}

install_global_shortcut

case "$(printf '%s' "$ACTION" | tr '[:upper:]' '[:lower:]')" in
    cf|warp|cloudflare)
        [ -f docker-compose.warp.yml ] || { echo "ERROR: 未找到 docker-compose.warp.yml，请先更新代码（sh update.sh）" >&2; exit 1; }
        if [ ! -c /dev/net/tun ]; then
            echo "ERROR: 当前宿主机缺少 /dev/net/tun 设备，无法启动 Cloudflare WARP 容器。" >&2
            exit 1
        fi
        self_hosts=$(merge_self_hosts)
        compose_files=$(build_compose_list true)
        update_env_egress "cf" "$compose_files" "socks5://warp:1080" "true" "$self_hosts"
        export COMPOSE_FILE="$compose_files"

        echo "🚀 正在启动 Cloudflare WARP 出口并切换 WebSSH..."
        docker compose up -d warp
        if ! wait_container_healthy webssh-warp 90; then
            echo "⚠️  WARP 容器尚未进入 healthy 状态，近期日志：" >&2
            docker logs --tail 25 webssh-warp >&2 || true
            exit 1
        fi
        docker compose up -d webssh
        wait_container_healthy webssh 60 || true
        echo "✅ 已切换为 Cloudflare WARP 出口（已开启严格防直连泄露）"
        fetch_warp_egress_info
        echo "💡 切回本地直连命令: webssh-egress local"
        ;;

    local|direct|host)
        self_hosts=$(merge_self_hosts)
        compose_files=$(build_compose_list false)
        update_env_egress "local" "$compose_files" "" "false" "$self_hosts"
        export COMPOSE_FILE="$compose_files"

        echo "🚀 正在切换为本地服务器直连出口..."
        docker compose up -d --remove-orphans webssh
        wait_container_healthy webssh 60 || true
        echo "✅ 已切换为本地直连出口（已停止 WARP 容器）"
        fetch_local_egress_info
        echo "💡 切回 CF WARP 出口命令: webssh-egress cf"
        ;;

    proxy)
        if [ -z "$PROXY_URL" ]; then
            echo "ERROR: 请提供代理地址，例如：webssh-egress proxy socks5://relay-host:1080" >&2
            exit 1
        fi
        if ! printf '%s' "$PROXY_URL" | grep -Eq '^(socks5h?|https?)://[^[:space:]"'\''\\]+$'; then
            echo "ERROR: 代理地址格式无效（仅支持 socks5://、socks5h://、http://、https://，且不能包含空白或引号）" >&2
            exit 1
        fi
        self_hosts=$(merge_self_hosts)
        compose_files=$(build_compose_list false)
        update_env_egress "proxy" "$compose_files" "$PROXY_URL" "true" "$self_hosts"
        export COMPOSE_FILE="$compose_files"

        echo "🚀 正在切换为自定义出口代理并重启 WebSSH..."
        docker compose up -d --remove-orphans webssh
        wait_container_healthy webssh 60 || true
        echo "✅ 已切换为自定义出口代理（已开启严格防直连泄露）"
        if command -v curl >/dev/null 2>&1; then
            p_ip=$(curl -fsS --max-time 8 --proxy "$PROXY_URL" https://api.ipify.org 2>/dev/null | tr -d '[:space:]' || true)
            [ -n "$p_ip" ] && echo "🌐 当前代理出口 IP: ${p_ip}"
        fi
        echo "💡 切换命令: webssh-egress cf | webssh-egress local"
        ;;

    status)
        cur_compose=$(read_env_val COMPOSE_FILE)
        cur_proxy=$(read_env_val WEBSSH_OUTBOUND_PROXY)
        cur_req=$(read_env_val WEBSSH_REQUIRE_OUTBOUND_PROXY)
        cur_mode=$(read_env_val WEBSSH_EGRESS_MODE)
        cur_self=$(read_env_val WEBSSH_SELF_HOSTS)
        if [ -z "$cur_mode" ]; then
            case "$cur_compose" in
                *docker-compose.warp.yml*) cur_mode="cf" ;;
                *)
                    if [ -n "$cur_proxy" ]; then cur_mode="proxy"; else cur_mode="local"; fi
                    ;;
            esac
        fi
        web_st=$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else if .State.Running}}running{{else}}stopped{{end}}' webssh 2>/dev/null || echo "not-running")
        warp_st=$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else if .State.Running}}running{{else}}stopped{{end}}' webssh-warp 2>/dev/null || echo "stopped")

        echo "=== WebSSH 出口状态 ==="
        case "$cur_mode" in
            cf)
                echo "当前模式: Cloudflare WARP 隐匿出口 (cf)"
                echo "严格防直连回退: ${cur_req:-true}"
                echo "容器状态: webssh=${web_st}, webssh-warp=${warp_st}"
                [ -n "$cur_self" ] && echo "本机硬禁地址: ${cur_self}"
                if [ "$warp_st" = "healthy" ] || [ "$warp_st" = "running" ]; then
                    fetch_warp_egress_info
                else
                    echo "⚠️  WARP 容器当前未运行，请执行 webssh-egress cf 重新拉起"
                fi
                ;;
            proxy)
                echo "当前模式: 自定义出口代理 (proxy)"
                echo "严格防直连回退: ${cur_req:-true}"
                echo "容器状态: webssh=${web_st}"
                [ -n "$cur_self" ] && echo "本机硬禁地址: ${cur_self}"
                if [ -n "$cur_proxy" ] && command -v curl >/dev/null 2>&1; then
                    p_ip=$(curl -fsS --max-time 8 --proxy "$cur_proxy" https://api.ipify.org 2>/dev/null | tr -d '[:space:]' || true)
                    [ -n "$p_ip" ] && echo "🌐 当前代理出口 IP: ${p_ip}"
                fi
                ;;
            *)
                echo "当前模式: 本地直连 (local)"
                echo "容器状态: webssh=${web_st}"
                [ -n "$cur_self" ] && echo "本机硬禁地址: ${cur_self}"
                fetch_local_egress_info
                ;;
        esac
        echo "切换命令: webssh-egress cf | webssh-egress local | webssh-egress proxy <URL>"
        ;;

    *)
        echo "ERROR: 未知模式 '$ACTION'（仅支持 cf / local / proxy / status）" >&2
        usage >&2
        exit 1
        ;;
esac
