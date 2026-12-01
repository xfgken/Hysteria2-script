#!/usr/bin/env bash
set -Eeuo pipefail
umask 027

release_version=v0.1.1
release_repo=xfgken/Hysteria2-script
install_dir=/usr/local/libexec/hy2

die() { printf '安装失败：%s\n' "$*" >&2; exit 1; }

ipv4_valid() {
    local part
    local -a parts
    [[ $1 =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] || return 1
    IFS=. read -r -a parts <<< "$1"
    for part in "${parts[@]}"; do
        (( 10#$part <= 255 )) || return 1
    done
}

domain_valid() {
    local label
    local -a labels
    [[ $1 == *.* && ${#1} -le 253 && $1 != *. ]] || return 1
    IFS=. read -r -a labels <<< "$1"
    for label in "${labels[@]}"; do
        [[ $label =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || return 1
    done
}

check_empty_port() {
    local option=$1 port=$2 found
    found=$(ss -H "$option" sport = ":$port") || die "无法检查端口 $port"
    [[ -z $found ]] || die "端口 $port 已被占用。请先处理现有监听。"
}

layout_caddy() {
    local stage=$1
    cat <<CADDY
{
    auto_https disable_redirects
    servers {
        protocols h1 h2
    }
}

http://$domain {
    handle /.well-known/acme-challenge/* {
        root * /var/lib/hy2-acme
        file_server
    }
    handle {
        respond 404
    }
}
CADDY
    if [[ $stage == final ]]; then
        cat <<CADDY

https://$domain {
    tls /etc/hy2/tls/current/fullchain.pem /etc/hy2/tls/current/privkey.pem
    handle /sub/* {
        reverse_proxy 127.0.0.1:28127
    }
    handle {
        respond 404
    }
}
CADDY
    fi
}

write_units() {
    cat >/etc/systemd/system/hy2-manager.service <<'UNIT'
[Unit]
Description=HY2 user management, subscriptions and statistics
After=network.target

[Service]
User=hy2mgr
Group=hy2mgr
SupplementaryGroups=systemd-journal
StateDirectory=hy2-manager
StateDirectoryMode=0700
UMask=0077
ExecStart=/usr/local/libexec/hy2/hy2 daemon
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
UNIT
    cat >/etc/systemd/system/hy2-core.service <<'UNIT'
[Unit]
Description=Hysteria 2 managed proxy server
Wants=network-online.target hy2-manager.service
After=network-online.target hy2-manager.service

[Service]
User=hy2core
Group=hy2core
SupplementaryGroups=hy2mgr hy2tls
ExecStart=/usr/local/libexec/hy2/hysteria server --config /etc/hy2/server.yaml --log-format json
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
LogRateLimitIntervalSec=0

[Install]
WantedBy=multi-user.target
UNIT
    install -d -m 0755 /etc/systemd/system/caddy.service.d
    cat >/etc/systemd/system/caddy.service.d/90-hy2.conf <<'UNIT'
[Service]
SupplementaryGroups=hy2tls
Restart=on-failure
RestartSec=3
UNIT
}

cleanup() {
    local rc=$?
    trap - EXIT
    if (( rc != 0 && modified == 1 )); then
        printf '\n安装未完成，正在撤销本次服务配置和端口规则。\n' >&2
        systemctl disable --now hy2-core.service hy2-manager.service caddy.service >/dev/null 2>&1 || true
        if (( timer_was_enabled == 0 )); then
            systemctl disable --now certbot.timer >/dev/null 2>&1 || true
        fi
        for rule in "${firewall_added[@]}"; do
            "$install_dir/hy2" remove-firewall "${rule%/*}" "${rule#*/}" || true
        done
        rm -f /usr/local/bin/hy2 /etc/systemd/system/hy2-manager.service /etc/systemd/system/hy2-core.service
        rm -f /etc/systemd/system/caddy.service.d/90-hy2.conf /etc/letsencrypt/renewal-hooks/deploy/hy2-cert-deploy
        if [[ -f $workspace/original-Caddyfile ]]; then
            install -m 0644 "$workspace/original-Caddyfile" /etc/caddy/Caddyfile
        fi
        rm -rf -- /etc/hy2 "$install_dir"
        systemctl daemon-reload || true
        printf '已安装的系统软件包和已签发的证书会保留，可用于重新安装。\n' >&2
    fi
    rm -rf -- "$workspace"
    exit "$rc"
}

supports_ubuntu() {
    [[ $1 == ubuntu && ( $2 == 24.04 || $2 == 26.10 ) ]]
}

install_main() {
    [[ ${1:-} != --help ]] || { printf '用法：sudo bash install.sh\n交互式安装，支持 Ubuntu 24.04 LTS 和 Ubuntu 26.10。\n'; return; }
    (( $# == 0 )) || die "无效参数，请运行 bash install.sh --help"
    (( EUID == 0 )) || die "请运行 sudo bash install.sh"
    [[ -t 0 && -t 1 ]] || die "请在交互式 SSH 终端运行"
    export LC_ALL=C.UTF-8
    # Ubuntu owns this system file.
    . /etc/os-release
    supports_ubuntu "${ID:-}" "${VERSION_ID:-}" || die "检测到 ${PRETTY_NAME:-未知系统}，安装器支持 Ubuntu 24.04 LTS 和 Ubuntu 26.10"
    [[ -d /run/systemd/system ]] || die "需要正在运行的 systemd"
    case "$(uname -m)" in
        x86_64) architecture=amd64 ;;
        aarch64) architecture=arm64 ;;
        *) die "不支持此 CPU 架构" ;;
    esac
    exec 9>/run/lock/hy2-install.lock
    flock -n 9 || die "另一项安装正在运行"
    if [[ -e /etc/caddy/Caddyfile ]]; then
        package_hash=$(dpkg-query -W -f='${Conffiles}' caddy 2>/dev/null | awk '$1=="/etc/caddy/Caddyfile"{print $2}') || true
        local_hash=$(md5sum /etc/caddy/Caddyfile)
        [[ -n $package_hash && ${local_hash%% *} == "$package_hash" ]] || die "请保留现有 Caddy 配置并选择未使用的 VPS"
    fi
    for existing in /etc/hy2 "$install_dir" /usr/local/bin/hy2 /etc/letsencrypt/renewal-hooks/deploy/hy2-cert-deploy \
        /etc/systemd/system/hy2-core.service /etc/systemd/system/hy2-manager.service /etc/systemd/system/caddy.service.d/90-hy2.conf; do
        [[ ! -e $existing && ! -L $existing ]] || die "检测到现有路径 $existing。本安装器用于全新部署。"
    done
    command -v curl >/dev/null || { apt-get update; apt-get install -y curl ca-certificates; }
    command -v ss >/dev/null || { apt-get update; apt-get install -y iproute2; }
    check_empty_port -ltn 80
    check_empty_port -ltn 443
    check_empty_port -ltn 28127
    check_empty_port -ltn 28128

    read -r -p '请输入完整域名（例如 v.xxxx.xx）：' domain
    domain=${domain,,}
    domain=${domain%.}
    domain_valid "$domain" || die "请填写有效的完整域名"
    read -r -p 'Hysteria 2 UDP 端口 [443]：' port
    port=${port:-443}
    [[ $port =~ ^[0-9]{1,5}$ ]] && (( 10#$port >= 1 && 10#$port <= 65535 )) || die "UDP 端口无效"
    port=$((10#$port))
    check_empty_port -lun "$port"
    read -r -p 'Let’s Encrypt 通知邮箱：' email
    [[ $email =~ ^[^[:space:]@]+@[^[:space:]@]+\.[^[:space:]@]+$ ]] || die "邮箱格式无效"
    public_ipv4=$(curl -4fsS --connect-timeout 4 --max-time 8 https://api.ipify.org || true)
    if ipv4_valid "$public_ipv4"; then
        read -r -p "服务器公网 IPv4 [$public_ipv4]（回车确认或手动修改）：" manual_ipv4
        public_ipv4=${manual_ipv4:-$public_ipv4}
    else
        read -r -p '请输入服务商分配的公网 IPv4：' public_ipv4
    fi
    ipv4_valid "$public_ipv4" || die "IPv4 地址格式无效"
    printf '\n请在你的 DNS 管理后台添加：\n  主机记录：%s\n  完整域名：%s\n  记录类型：A\n  记录值：%s\n\n' "${domain%%.*}" "$domain" "$public_ipv4"
    printf '请同时在 VPS 云安全组放行 %s/UDP、80/TCP 和 443/TCP。\n' "$port"
    while true; do
        read -r -p '添加后按回车检查解析，输入 q 退出：' answer
        [[ $answer != q ]] || return
        resolved=$(getent ahostsv4 "$domain" | awk '$2=="STREAM"{print $1}' | sort -u) || true
        printf '当前解析：%s\n期望解析：%s\n' "${resolved:-暂无 IPv4 记录}" "$public_ipv4"
        [[ $resolved == "$public_ipv4" ]] && break
    done
    printf '\n将安装到 %s，证书由 Let’s Encrypt 自动签发和续期。\n' "$domain"
    read -r -p '确认继续？ [y/N]：' answer
    [[ ${answer,,} == y ]] || return

    workspace=$(mktemp -d)
    modified=0
    timer_was_enabled=0
    firewall_added=()
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM

    binary="hy2-linux-$architecture"
    download="https://github.com/$release_repo/releases/download/$release_version"
    if [[ -n ${HY2_LOCAL_BINARY:-} ]]; then
        [[ -f $HY2_LOCAL_BINARY ]] || die "本地程序文件不存在"
        install -m 0700 "$HY2_LOCAL_BINARY" "$workspace/$binary"
    else
        curl -fLSs --retry 2 --max-time 120 "$download/$binary" -o "$workspace/$binary"
        curl -fLSs --retry 2 --max-time 30 "$download/$binary.sha256" -o "$workspace/$binary.sha256"
        (cd "$workspace"; sha256sum --strict --check "$binary.sha256")
    fi
    systemctl is-enabled --quiet certbot.timer && timer_was_enabled=1 || true
    apt-get update
    DEBIAN_FRONTEND=noninteractive apt-get install -y caddy certbot curl ca-certificates iproute2
    modified=1
    systemctl stop caddy.service
    install -m 0644 /etc/caddy/Caddyfile "$workspace/original-Caddyfile"
    getent group hy2tls >/dev/null || groupadd --system hy2tls
    id hy2mgr >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin hy2mgr
    id hy2core >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin hy2core
    install -d -m 2755 -o root -g hy2mgr /etc/hy2
    install -d -m 2750 -o root -g hy2tls /etc/hy2/tls
    install -d -m 0755 /var/lib/hy2-acme "$install_dir"
    install -m 0755 "$workspace/$binary" "$install_dir/hy2"
    "$install_dir/hy2" configure "$domain" "$port"
    "$install_dir/hy2" install-core
    for rule in "$port/udp" 80/tcp 443/tcp; do
        result=$("$install_dir/hy2" allow-firewall "${rule%/*}" "${rule#*/}")
        [[ $result != added ]] || firewall_added+=("$rule")
    done

    write_units
    umask 022
    layout_caddy bootstrap >/etc/caddy/Caddyfile
    caddy validate --config /etc/caddy/Caddyfile
    systemctl daemon-reload
    systemctl start caddy.service
    cert_name="hy2-$domain"
    certbot certonly --webroot -w /var/lib/hy2-acme -d "$domain" --cert-name "$cert_name" \
        --email "$email" --agree-tos --non-interactive --keep-until-expiring --reuse-key
    "$install_dir/hy2" deploy-cert "/etc/letsencrypt/live/$cert_name/fullchain.pem" \
        "/etc/letsencrypt/live/$cert_name/privkey.pem"
    install -d -m 0755 /etc/letsencrypt/renewal-hooks/deploy
    ln -s "$install_dir/hy2" /etc/letsencrypt/renewal-hooks/deploy/hy2-cert-deploy
    layout_caddy final >/etc/caddy/Caddyfile
    caddy validate --config /etc/caddy/Caddyfile
    systemctl restart caddy.service
    systemctl enable --now hy2-manager.service hy2-core.service caddy.service certbot.timer

    ready=0
    for ((try=0; try<20; try++)); do
        core_pid=$(systemctl show -p MainPID --value hy2-core.service)
        sockets=$(ss -H -lunp sport = ":$port")
        if systemctl is-active --quiet hy2-core.service &&
            curl -fsS --max-time 2 http://127.0.0.1:28127/healthz >/dev/null &&
            [[ $core_pid != 0 && $sockets == *"pid=$core_pid,"* ]]; then
            ready=1
            break
        fi
        sleep 0.5
    done
    (( ready == 1 )) || die "服务或 UDP 监听检查失败"
    status=$(curl -sS --max-time 8 --resolve "$domain:443:127.0.0.1" \
        -D "$workspace/sub-headers" -o /dev/null -w '%{http_code}' "https://$domain/sub/a00000")
    [[ $status == 404 ]] && grep -Eiq '^cache-control: private, no-store' "$workspace/sub-headers" ||
        die "HTTPS 订阅路由验证失败"
    ln -s "$install_dir/hy2" /usr/local/bin/hy2
    modified=0
    printf '\n安装完成。请运行 hy2 进入管理菜单。\n'
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
    install_main "$@"
fi
