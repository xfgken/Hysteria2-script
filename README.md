# Hysteria 2 终端管理

适用于全新 **Ubuntu 24.04 LTS 或 Ubuntu 26.10** VPS，支持 **x86_64（amd64）**。安装后输入 `hy2` 管理用户、订阅、流量、连接日志和服务。

## 安装

如果下载的是包含 `bin/` 的发布压缩包，解压并进入目录后，以下命令使用随包附带的管理程序。Hysteria 2 核心仍由安装器从官方 GitHub 下载：

```bash
sudo env HY2_LOCAL_BINARY="$PWD/bin/hy2-linux-$(dpkg --print-architecture)" bash install.sh
```


准备一个子域名，例如 `v.xxxx.xx`，以及 VPS 的公网 IPv4。在服务商防火墙放行节点端口（默认 `443/UDP`）、证书验证端口（`80/TCP`）和订阅端口（`443/TCP`）。需要可交互的 SSH 终端及 root 或 sudo 权限。安装器检查已使用的端口和现有配置。

在 [GitHub Releases](https://github.com/xfgken/Hysteria2-script/releases) 的 v0.1.2 发布页提供对应文件后，执行：

```bash
curl -fL -o install.sh \
  'https://github.com/xfgken/Hysteria2-script/releases/download/v0.1.2/install.sh'
sudo bash install.sh
```

1. 输入完整域名、UDP 端口和证书邮件地址。安装器检测公网 IPv4，显示需要填写的 DNS A 记录。
2. 添加 DNS 记录，再按回车验证。安装器校验并安装组件，申请证书，配置自动续期和开机自启。
3. 看到安装完成后手动运行 `sudo hy2`。root 用户可直接运行 `hy2`。
4. 进入 `1 用户管理` 创建用户，再进入 `2 节点与订阅` 复制 HTTPS 订阅地址或扫描二维码。在支持 Mihomo 的 Clash 客户端从 URL 导入配置。

安装期间维持空的账号库。一个域名共用一张 Let’s Encrypt 证书。Hysteria 2 使用 UDP，HTTPS 订阅使用 TCP。

## 终端功能

| 入口 | 内容 |
| --- | --- |
| 首页 | 在线状态、连接数、实时上传、实时下载和累计流量。每 0.5 秒采样。数值变化时局部更新。 |
| 1 用户管理 | 新建、删除用户，重置连接密码或订阅码。名称创建后固定。 |
| 2 节点与订阅 | Clash HTTPS 链接、Hysteria 2 节点链接和唯一的 Clash 订阅二维码。 |
| 3 流量详情 | 实时和累计上下行、总流量以及按北京时间汇总的近期用量。 |
| 4 服务管理 | 查看状态、日志、证书和续期状态，设置 UDP 端口，重启核心和检查更新。 |
| 5 用户连接日志 | 按用户查看接入、断开和时长，时区为北京时间，每页 20 条。 |
| 6 卸载 | 输入 UNINSTALL 后停止服务，移除项目文件、账号和日志，并按安装记录还原系统设置。 |
| 0 返回或退出 | 子页返回上一级，首页退出终端界面。 |

账号的 8 位连接密码独立生成。8 位 Salamander 混淆密码全服共用。订阅链接结尾为个人的 6 位小写字母和数字码，示例 `https://v.xxxx.xx/sub/k7m2qx`。订阅返回完整 Mihomo 配置，默认局域网和中国大陆 IP 直连，其余流量走 Hysteria 2。订阅链接和节点链接均包含访问凭据，请按密码保管。

每次打开 `hy2` 都检查官方核心的稳定版。更新开始后会重启核心，连接短暂中断。新版本启动或监听检查失败会恢复上一版核心。统计后台、核心和 Caddy 由 systemd 常驻，关系到公网访问的端口还需要云防火墙放行。

旧版已安装的 VPS 使用同一脚本升级管理程序，保留账号、现有订阅网址、流量和证书：

```bash
sudo bash install.sh --upgrade
```

显示名称统一为 `hysteria2-自定义名称`。Clash 策略组使用该名称，内部节点名加 `-节点`，避免策略组和节点重名。重置订阅时同时更换节点密码，旧链接返回 404，已下载的旧配置也无法重新认证。

卸载依赖首次安装前的记录。早期版本没有该记录，卸载时会保留无法确认归属的系统包和账户。云防火墙、DNS、系统和包管理日志由各自的平台管理。

## 开发和测试

```bash
go test -race ./...
go vet ./...
bash -n install.sh
go build -tags sqlite_omit_load_extension -o hy2 .
```

安装器可以使用自行构建的本地程序：

```bash
sudo env HY2_LOCAL_BINARY="$PWD/hy2" bash install.sh
```

真实组件联调可为测试提供官方 Hysteria 2、Caddy、Mihomo 可执行文件，并用 Mihomo 的 Country.mmdb 做离线配置检查：

```bash
HY2_TEST_HYSTERIA=/path/to/hysteria \
HY2_TEST_CADDY=/path/to/caddy \
HY2_TEST_MIHOMO=/path/to/mihomo \
HY2_TEST_MMDB=/path/to/country.mmdb \
go test -v -run TestOfficialStack
```

配置位于 `/etc/hy2`，账号和统计数据库位于 `/var/lib/hy2-manager`。可通过 `systemctl status hy2-core hy2-manager caddy certbot.timer` 查看服务状态。
