# Hysteria 2 终端管理

在 VPS 上输入 `hy2`，就能管理多用户 Hysteria 2 节点、Clash 订阅、实时流量和连接日志。当前发行版支持 **Ubuntu 24.04 LTS / 26.10 · x86_64（amd64）**。

## 一键安装

在 VPS 的 SSH 终端执行。已用 root 登录时，命令末尾的 `sudo bash` 可写成 `bash`。

```bash
curl -fL https://github.com/xfgken/Hysteria2-script/releases/latest/download/install.sh -o install.sh && sudo bash install.sh
```

## 配置步骤

1. **准备域名和端口。** 准备一个子域名，例如 `v.example.com`。在 VPS 的云防火墙放行 `80/TCP`（证书验证）、`443/TCP`（HTTPS 订阅）以及 `443/UDP`（默认节点端口）。如果使用自定义节点端口，放行对应的 UDP 端口。
2. **填写安装信息。** 按提示输入完整域名、UDP 端口和证书联系邮箱。
3. **添加 DNS 记录。** 安装器会显示要填的主机记录、记录类型 `A` 和这台 VPS 的公网 IPv4。添加后回车，等脚本核对解析，再确认安装。
4. **等待安装完成。** 安装器配置 Hysteria 2、HTTPS 订阅、Let’s Encrypt 证书、自动续期和 systemd 开机自启。首次安装完成时账号列表为空。

## 使用步骤

1. 运行 `sudo hy2` 打开管理界面。root 用户直接运行 `hy2`。
2. 进入 **`1 用户管理`**，输入列表底部「新建用户」对应的序号，再填写自定义名称。界面显示为 `hysteria2-自定义名称`，创建后名称固定。连接密码和订阅码自动生成。
3. 进入 **`2 节点与订阅`**，选择用户，复制 Clash HTTPS 订阅链接或扫描订阅二维码。也可复制 Hysteria 2 节点链接给支持该协议的客户端。
4. 在使用 Mihomo 内核的 Clash 客户端中从 URL 导入订阅。默认规则为局域网和中国大陆 IP 直连，其余流量走 Hysteria 2。
5. 回到 `hy2` 首页确认用户在线、速率和累计流量已更新。

| 菜单 | 用途 |
| --- | --- |
| 首页 | 查看在线状态、连接数、上下行速率与累计流量。每 0.5 秒采样，只更新变化的字段。 |
| `1` 用户管理 | 输入用户序号直接管理。新建使用列表底部的独立序号，0 返回。 |
| `2` 节点与订阅 | 查看 Clash HTTPS 订阅、Hysteria 2 节点链接和 Clash 订阅二维码。 |
| `3` 流量详情 | 查看实时上下行、累计用量和按北京时间汇总的近期流量。 |
| `4` 服务管理 | 查看服务状态、日志、证书和续期状态，设置 UDP 端口，重启或检查更新。 |
| `5` 用户连接日志 | 以北京时间查看接入、断开和连接时长。每页最多 20 条，按终端高度调整。 |
| `6` 卸载 | 输入 `UNINSTALL` 确认后移除程序、账号、流量和连接日志。 |
| `0` 返回／退出 | 返回上一级，或退出管理界面。 |

Clash 配置节点名为 `hysteria2-自定义名称`。终端标题在支持双高字符行的终端上放大，也可以用 `HY2_LARGE_TITLE=1 hy2` 显式启用。

重置订阅后，旧链接返回 404，已下载的旧节点也无法用旧密码重新认证。用户需要重新导入新订阅。

## 升级与卸载

**升级管理程序**时保留账号、订阅地址、证书和历史数据。在已安装的 VPS 上执行：

```bash
curl -fL https://github.com/xfgken/Hysteria2-script/releases/latest/download/install.sh -o install.sh && sudo bash install.sh --upgrade
```

**更新 Hysteria 2 核心**由 `hy2` 在启动时检查，也可在 `4 服务管理` 中手动检查。核心更新会短暂中断连接。新版启动失败时会尝试恢复上一版。

**卸载**可从 `6 卸载` 进入，也可运行 `sudo bash install.sh --uninstall`。旧安装如果缺少安装前记录，卸载器会保留无法确认归属的系统包和账户。DNS 记录和云防火墙规则由对应控制台管理。

## 文件说明

| 文件 | 作用 |
| --- | --- |
| [`README.md`](README.md) | 一键安装命令、配置和使用步骤，以及文件说明。 |
| [`install.sh`](install.sh) | Ubuntu 安装、升级和卸载入口。负责依赖、DNS 核对、证书、防火墙和 systemd 配置。 |
| [`main.go`](main.go) | `hy2` 主入口，分派终端菜单、后台进程及安装器内部命令。 |
| [`ui.go`](ui.go) | 终端菜单、表格、局部刷新、颜色、订阅二维码和用户交互。 |
| [`daemon.go`](daemon.go) | 用户认证、HTTPS 订阅内容生成、流量采集与连接日志读取。 |
| [`store.go`](store.go) | SQLite 表结构，负责账号、凭据、累计流量和连接历史的读写。 |
| [`system.go`](system.go) | 服务控制、证书部署、核心更新回滚、端口与防火墙管理。 |
| [`go.mod`](go.mod) | Go 模块名称、语言版本和依赖清单。 |
| [`go.sum`](go.sum) | Go 依赖的完整性校验记录。 |
| [`manager_test.go`](manager_test.go) | 验证账号、订阅撤销、流量、连接日志、访问控制和更新回滚。 |
| [`integration_test.go`](integration_test.go) | 使用官方 Hysteria 2、Caddy 和 Mihomo 验证实际代理、HTTPS 和配置导入。 |
| [`.github/workflows/release.yml`](.github/workflows/release.yml) | 运行测试、验证 Ubuntu 依赖、构建并发布 amd64 程序及校验文件。 |
| [`.gitignore`](.gitignore) | 排除本地二进制、测试输出和发布产物。 |

<details>
<summary>开发、测试与运行文件</summary>

```bash
go test -race ./...
go vet ./...
bash -n install.sh
go build -tags sqlite_omit_load_extension -o hy2 .
```

使用本地构建的 `hy2` 安装：

```bash
sudo env HY2_LOCAL_BINARY="$PWD/hy2" bash install.sh
```

运行真实组件联调：

```bash
HY2_TEST_HYSTERIA=/path/to/hysteria \
HY2_TEST_CADDY=/path/to/caddy \
HY2_TEST_MIHOMO=/path/to/mihomo \
HY2_TEST_MMDB=/path/to/country.mmdb \
go test -v -run TestOfficialStack
```

配置位于 `/etc/hy2`，账号和统计数据库位于 `/var/lib/hy2-manager`。查看服务状态：

```bash
systemctl status hy2-core hy2-manager caddy certbot.timer
```

</details>
