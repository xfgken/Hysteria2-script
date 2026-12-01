#!/usr/bin/env bash
set -Eeuo pipefail
umask 027

release_version=v0.1.4
release_repo=xfgken/Hysteria2-script
install_dir=/usr/local/libexec/hy2
baseline=/etc/hy2/install-baseline
packages=(caddy certbot curl ca-certificates iproute2)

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

prepare_caddyfile() {
    local target=$1 backup=$2
    mkdir -p -- "$(dirname -- "$target")"
    if [[ -f $target ]]; then
        cp -a -- "$target" "$backup"
    fi
}

restore_caddyfile() {
    local target=$1 backup=$2
    if [[ -f $backup ]]; then
        cp -a -- "$backup" "$target"
    else
        rm -f -- "$target"
    fi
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
        if (( caddyfile_changed )); then
            restore_caddyfile /etc/caddy/Caddyfile "$workspace/original-Caddyfile" ||
                printf '无法恢复安装前的 Caddy 配置。\n' >&2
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
    [[ ${1:-} != --help ]] || { printf '用法：sudo bash install.sh [--upgrade | --uninstall]\n支持 Ubuntu 24.04 LTS 和 26.10 · x86_64。\n'; return; }
    (( $# <= 1 )) || die "无效参数，请运行 bash install.sh --help"
    local mode=${1:-}
    [[ -z $mode || $mode == --upgrade || $mode == --uninstall || $mode == --uninstall-confirmed ]] || die "无效参数"
    (( EUID == 0 )) || die "请运行 sudo bash install.sh"
    [[ -t 0 && -t 1 ]] || die "请在交互式 SSH 终端运行"
    export LC_ALL=C.UTF-8
    # Ubuntu owns this system file.
    . /etc/os-release
    supports_ubuntu "${ID:-}" "${VERSION_ID:-}" || die "检测到 ${PRETTY_NAME:-未知系统}，安装器支持 Ubuntu 24.04 LTS 和 Ubuntu 26.10"
    [[ -d /run/systemd/system ]] || die "需要正在运行的 systemd"
    case "$(uname -m)" in
        x86_64) architecture=amd64 ;;
        *) die "此发行版仅提供 x86_64 程序" ;;
    esac
    exec 9>/run/lock/hy2-install.lock
    flock -n 9 || die "另一项安装或卸载正在运行"
    case $mode in
        --upgrade) upgrade_manager; return ;;
        --uninstall|--uninstall-confirmed) uninstall_manager "$mode"; return ;;
    esac
    [[ ! -L /etc/caddy/Caddyfile ]] || die "检测到 Caddyfile 符号链接，请保留现有 Caddy 配置"
    if [[ -e /etc/caddy/Caddyfile ]]; then
        package_hash=$(dpkg-query -W -f='${Conffiles}' caddy 2>/dev/null | awk '$1=="/etc/caddy/Caddyfile"{print $2}') || true
        local_hash=$(md5sum /etc/caddy/Caddyfile)
        [[ -n $package_hash && ${local_hash%% *} == "$package_hash" ]] || die "请保留现有 Caddy 配置并选择未使用的 VPS"
    fi
    for existing in /etc/hy2 "$install_dir" /usr/local/bin/hy2 /etc/letsencrypt/renewal-hooks/deploy/hy2-cert-deploy \
        /etc/systemd/system/hy2-core.service /etc/systemd/system/hy2-manager.service /etc/systemd/system/caddy.service.d/90-hy2.conf; do
        [[ ! -e $existing && ! -L $existing ]] || die "检测到现有路径 $existing。本安装器用于全新部署。"
    done
    workspace=$(mktemp -d)
    modified=0
    caddyfile_changed=0
    timer_was_enabled=0
    firewall_added=()
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    snapshot_install

    command -v curl >/dev/null || { apt-get update; install_dependencies curl ca-certificates; }
    command -v ss >/dev/null || { apt-get update; install_dependencies iproute2; }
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

    fetch_manager
    systemctl is-enabled --quiet certbot.timer && timer_was_enabled=1 || true
    apt-get update
    install_dependencies "${packages[@]}"
    modified=1
    systemctl stop caddy.service
    prepare_caddyfile /etc/caddy/Caddyfile "$workspace/original-Caddyfile"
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
    caddyfile_changed=1
    layout_caddy bootstrap >/etc/caddy/Caddyfile
    caddy validate --config /etc/caddy/Caddyfile
    systemctl daemon-reload
    systemctl start caddy.service
    cert_name="hy2-$domain"
    [[ ! -f /etc/letsencrypt/renewal/$cert_name.conf ]] || touch "$workspace/cert-existing"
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
    record_install
    install -m 0755 -- "${BASH_SOURCE[0]}" "$install_dir/maintenance.sh"
    ln -s "$install_dir/hy2" /usr/local/bin/hy2
    modified=0
    printf '\n安装完成。请运行 hy2 进入管理菜单。\n'
}

fetch_manager() {
    binary="hy2-linux-$architecture"
    download="https://github.com/$release_repo/releases/download/$release_version"
    if [[ -n ${HY2_LOCAL_BINARY:-} ]]; then
        [[ -f $HY2_LOCAL_BINARY ]] || die "本地程序文件不存在"
        install -m 0700 "$HY2_LOCAL_BINARY" "$workspace/$binary"
    else
        curl -fLSs --retry 2 --max-time 120 "$download/$binary" -o "$workspace/$binary"
        curl -fLSs --retry 2 --max-time 30 "$download/$binary.sha256" -o "$workspace/$binary.sha256"
        (cd "$workspace"; sha256sum --strict --check "$binary.sha256")
        chmod 0700 "$workspace/$binary"
        [[ $("$workspace/$binary" --version) == "$release_version" ]] || die "管理程序版本不匹配"
    fi
}

upgrade_manager() {
    [[ -f /etc/hy2/manager.json && -x $install_dir/hy2 ]] || die "没有检测到已安装的 hy2"
    exec 8>/run/lock/hy2-admin.lock
    flock -n 8 || die "另一项服务维护正在执行"
    (
        workspace=$(mktemp -d)
        trap 'rm -rf -- "$workspace"' EXIT
        fetch_manager
        cp -a -- "$install_dir/hy2" "$workspace/previous"
        install -m 0755 "$workspace/$binary" "$install_dir/.hy2-new"
        mv -f -- "$install_dir/.hy2-new" "$install_dir/hy2"
        if ! systemctl restart hy2-manager.service || ! wait_manager; then
            install -m 0755 "$workspace/previous" "$install_dir/.hy2-new"
            mv -f -- "$install_dir/.hy2-new" "$install_dir/hy2"
            systemctl restart hy2-manager.service || die "更新失败且旧后台无法启动"
            die "更新失败，已恢复旧管理程序"
        fi
        install -m 0755 -- "${BASH_SOURCE[0]}" "$install_dir/.maintenance-new"
        mv -f -- "$install_dir/.maintenance-new" "$install_dir/maintenance.sh"
    )
    printf '管理程序已升级，请运行 hy2。\n'
}

wait_manager() {
    local try
    for ((try=0;try<20;try++)); do
        if systemctl is-active --quiet hy2-manager.service &&
            curl -fsS --max-time 2 http://127.0.0.1:28127/healthz >/dev/null; then
            return
        fi
        sleep 0.25
    done
    return 1
}

installed_packages() {
    dpkg-query -W -f='${binary:Package} ${db:Status-Status}\n' | awk '$2=="installed"{sub(/:amd64$/, "", $1); print $1}' | LC_ALL=C sort -u
}

install_dependencies() {
    local planned
    planned=$(LC_ALL=C apt-get -s install --no-upgrade -- "$@")
    awk '$1=="Inst"{sub(/:amd64$/, "", $2); print $2}' <<<"$planned" >>"$workspace/packages-planned"
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-upgrade -- "$@"
}

snapshot_install() {
    touch "$workspace/packages-planned"
    installed_packages >"$workspace/packages-before"
    apt-mark showauto >"$workspace/packages-auto"
    if [[ -f /etc/caddy/Caddyfile ]]; then cp -a -- /etc/caddy/Caddyfile "$workspace/caddy-before"; fi
    local unit item
    for unit in caddy.service certbot.timer; do
        (systemctl is-enabled "$unit" || true) >"$workspace/$unit.enabled"
        (systemctl is-active "$unit" || true) >"$workspace/$unit.active"
    done
    for item in user:hy2mgr user:hy2core user:caddy group:hy2mgr group:hy2core group:hy2tls group:caddy dir:/var/lib/hy2-acme dir:/var/lib/hy2-manager dir:/var/lib/caddy dir:/etc/letsencrypt dir:/var/lib/letsencrypt dir:/var/log/letsencrypt; do
        case ${item%%:*} in
            user) getent passwd "${item#*:}" >/dev/null || printf '%s\n' "$item";;
            group) getent group "${item#*:}" >/dev/null || printf '%s\n' "$item";;
            dir) [[ -e ${item#*:} ]] || printf '%s\n' "$item";;
        esac
    done >"$workspace/created-resources"
}

record_install() {
    install -d -m 0700 -o root -g root "$baseline"
    local f
    for f in packages-auto created-resources caddy.service.enabled caddy.service.active certbot.timer.enabled certbot.timer.active; do
        install -m 0600 "$workspace/$f" "$baseline/$f"
    done
    if [[ -f $workspace/caddy-before ]]; then cp -a -- "$workspace/caddy-before" "$baseline/Caddyfile"; fi
    LC_ALL=C comm -12 \
        <(LC_ALL=C comm -13 "$workspace/packages-before" <(installed_packages)) \
        <(LC_ALL=C sort -u "$workspace/packages-planned") >"$baseline/packages-added"
    sha256sum /etc/caddy/Caddyfile | awk '{print $1}' >"$baseline/caddy-after"
    if [[ ! -f $workspace/cert-existing ]]; then printf '%s\n' "$cert_name" >"$baseline/cert-created"; fi
}

restore_unit() {
    local unit=$1 state active
    state=$(cat "$baseline/$unit.enabled")
    active=$(cat "$baseline/$unit.active")
    case $state in
        enabled) systemctl enable "$unit";;
        enabled-runtime) systemctl enable --runtime "$unit";;
        masked) systemctl mask "$unit";;
        masked-runtime) systemctl mask --runtime "$unit";;
        *) systemctl disable "$unit";;
    esac
    if [[ $active == active ]]; then systemctl restart "$unit"; else systemctl stop "$unit"; fi
}

remove_tagged_rules() {
    command -v ufw >/dev/null || return 0
    local rules line port protocol comment
    rules=$(LC_ALL=C ufw show added) || return 1
    while IFS= read -r line; do
        if [[ $line =~ ^ufw[[:space:]]allow[[:space:]]([0-9]+)/(tcp|udp)[[:space:]]comment[[:space:]](.+)$ ]]; then
            port=${BASH_REMATCH[1]} protocol=${BASH_REMATCH[2]} comment=${BASH_REMATCH[3]}
            case $comment in
                "hy2-managed-$port-$protocol"|"'hy2-managed-$port-$protocol'"|\"hy2-managed-$port-$protocol\")
                    ufw --force delete allow "$port/$protocol" || return 1 ;;
            esac
        fi
    done <<<"$rules"
}

purge_owned_packages() {
    local -a owned removable
    local plan package p
    mapfile -t owned <"$baseline/packages-added"
    (( ${#owned[@]} > 0 )) || return 0
    mapfile -t removable < <(installed_packages | grep -Fxf "$baseline/packages-added" || true)
    (( ${#removable[@]} > 0 )) || return 0
    plan=$(LC_ALL=C apt-get -s purge -- "${removable[@]}") || return 1
    while read -r package; do
        [[ -z $package ]] && continue
        p=""
        for p in "${owned[@]}"; do [[ $p == "$package" ]] && break; done
        [[ $p == "$package" ]] || return 1
    done < <(awk '$1=="Remv" || $1=="Purg"{sub(/:amd64$/, "", $2); print $2}' <<<"$plan")
    DEBIAN_FRONTEND=noninteractive apt-get purge -y -- "${removable[@]}"
}

uninstall_manager() {
    [[ -f /etc/hy2/manager.json && -x $install_dir/hy2 ]] || die "没有检测到已安装的 hy2"
    local answer item cert current has_baseline=0 managed_caddy=0 residual=0
    if [[ $1 != --uninstall-confirmed ]]; then
        printf '将删除全部 hy2 用户和连接记录。\n'
        read -r -p '输入 UNINSTALL 确认：' answer
        [[ $answer == UNINSTALL ]] || return 0
    fi
    exec 8>/run/lock/hy2-admin.lock
    flock -n 8 || die "另一项服务维护正在执行"
    domain=$(sed -n 's/^[[:space:]]*"domain":[[:space:]]*"\([^"]*\)".*$/\1/p' /etc/hy2/manager.json)
    domain_valid "$domain" || die "无法识别安装时使用的域名"
    [[ ! -f $baseline/packages-added ]] || has_baseline=1
    if [[ -f /etc/caddy/Caddyfile ]]; then
        if (( has_baseline )); then
            current=$(sha256sum /etc/caddy/Caddyfile)
            [[ ${current%% *} != "$(cat "$baseline/caddy-after")" ]] || managed_caddy=1
        elif cmp -s /etc/caddy/Caddyfile <(layout_caddy final); then
            managed_caddy=1
        fi
    fi
    if (( ! managed_caddy )) && [[ -f /etc/caddy/Caddyfile ]] &&
        grep -Fq '/etc/hy2/tls/' /etc/caddy/Caddyfile; then
        die "Caddyfile 已被改动且仍引用 hy2 证书。请先移除该站点配置再卸载。"
    fi

    systemctl disable --now hy2-core.service hy2-manager.service
    remove_tagged_rules || die "无法清理脚本添加的 UFW 规则"
    if (( managed_caddy )); then
        systemctl stop caddy.service
        if (( has_baseline )) && [[ -f $baseline/Caddyfile ]]; then
            cp -a -- "$baseline/Caddyfile" /etc/caddy/Caddyfile
        else
            rm -f -- /etc/caddy/Caddyfile
            if (( ! has_baseline )); then
                systemctl disable caddy.service
            fi
        fi
    fi
    if (( has_baseline )) && [[ -f $baseline/cert-created ]]; then
        cert=$(cat "$baseline/cert-created")
    elif (( ! has_baseline )); then
        cert="hy2-$domain"
    else
        cert=""
    fi
    if [[ $cert == "hy2-$domain" && -f /etc/letsencrypt/renewal/$cert.conf ]]; then
        certbot delete --non-interactive --cert-name "$cert" || die "旧证书无法删除"
    fi
    rm -f -- /etc/systemd/system/hy2-core.service /etc/systemd/system/hy2-manager.service \
        /etc/systemd/system/caddy.service.d/90-hy2.conf /etc/letsencrypt/renewal-hooks/deploy/hy2-cert-deploy /usr/local/bin/hy2
    systemctl daemon-reload
    if (( has_baseline )); then
        local caddy_gone=0 certbot_gone=0
        if [[ -f /etc/caddy/Caddyfile && $managed_caddy == 0 ]] ||
            find /etc/letsencrypt/renewal -maxdepth 1 -name '*.conf' ! -name "hy2-$domain.conf" -print -quit 2>/dev/null | grep -q . ||
            ! purge_owned_packages; then
            residual=1
            printf '部分软件包被其他软件依赖或无法清除，已保留。\n'
        fi
        if [[ $(dpkg-query -W -f='${db:Status-Status}' caddy 2>/dev/null || true) != installed ]]; then caddy_gone=1; fi
        if [[ $(dpkg-query -W -f='${db:Status-Status}' certbot 2>/dev/null || true) != installed ]]; then certbot_gone=1; fi
        if [[ -f /etc/caddy/Caddyfile ]] && (( managed_caddy )); then restore_unit caddy.service || residual=1; fi
        if command -v certbot >/dev/null; then restore_unit certbot.timer || residual=1; fi
        while IFS= read -r item; do
            case $item in
                user:hy2mgr|user:hy2core) if id "${item#*:}" >/dev/null 2>&1; then userdel "${item#*:}" || residual=1; fi ;;
                group:hy2mgr|group:hy2core|group:hy2tls) if getent group "${item#*:}" >/dev/null; then groupdel "${item#*:}" || residual=1; fi ;;
                user:caddy) if (( caddy_gone )) && id caddy >/dev/null 2>&1; then userdel caddy || residual=1; fi ;;
                group:caddy) if (( caddy_gone )) && getent group caddy >/dev/null; then groupdel caddy || residual=1; fi ;;
                dir:/var/lib/caddy) if (( caddy_gone )); then rm -rf -- /var/lib/caddy; fi ;;
                dir:/etc/letsencrypt|dir:/var/lib/letsencrypt|dir:/var/log/letsencrypt)
                    if (( certbot_gone )); then rm -rf -- "${item#*:}"; fi ;;
                dir:/var/lib/hy2-acme|dir:/var/lib/hy2-manager) rm -rf -- "${item#*:}" ;;
            esac
        done <"$baseline/created-resources"
        for item in "${packages[@]}"; do
            if grep -Fxq "$item" "$baseline/packages-auto" &&
                [[ $(dpkg-query -W -f='${db:Status-Status}' "$item" 2>/dev/null || true) == installed ]]; then
                apt-mark auto "$item" >/dev/null || residual=1
            fi
        done
    else
        rm -rf -- /var/lib/hy2-manager /var/lib/hy2-acme
        printf '旧安装缺少系统快照，保留系统软件包、服务账户和证书续期定时器。\n'
    fi
    rmdir /etc/systemd/system/caddy.service.d 2>/dev/null || true
    rm -rf -- /etc/hy2 "$install_dir"
    if (( residual )); then printf 'hy2 已移除，部分系统组件需手动核对。\n'; else printf 'hy2 已卸载。\n'; fi
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
    install_main "$@"
fi
