[← PortRelay](../README.md)

# 中转节点与聚合出口部署

只使用直连时，无需部署中转。以下命令均在仓库根目录执行。

文档和模板使用示例地址。按需将 `server.example.json`、`exit.example.json`、`scripts/fleet.example.txt` 和 `scripts/exits.example.txt` 复制为去掉 `.example` 的本机文件，替换地址和端口。客户端可从 `android/assets/client.json` 的空白配置开始。请单独保管私钥和本机配置。

在 PortRelay 目录执行。Mac 需要 Go 和 Swift 工具链。Linux 服务器需要 systemd、tar、bash，部署机需要 Go、OpenSSH、OpenSSL 和已验证的 SSH 主机密钥。

## 安装 Linux 中转节点

```sh
./scripts/deploy.sh 192.0.2.1 22
./scripts/deploy.sh 192.0.2.2 2222 root@192.0.2.1
./scripts/deploy.sh 192.0.2.3 2223 root@192.0.2.1
```

最后一个可选参数只用于 SSH 部署。部署脚本在远端 /opt/portrelay 安装程序，启用 portrelay.service。首次安装复制 server.json，升级保留远端配置和密钥。当二进制变更时会重启对应服务，原连接会断开。节点加入信任列表后，在管理页添加或启用节点并保存。脚本不修改防火墙。

Mac 版安装到 ~/Applications/PortRelay.app，运行配置、日志和密钥位于 ~/Library/Application Support/PortRelay/。全新安装使用空白模板，在「设备同步」中配对。部署脚本优先使用已安装的用户配置目录，也可通过 PORTRELAY_HOME 指定。更新前先退出正在运行的应用。状态栏的「Dock 图标」支持始终显示、仅窗口打开时显示、始终隐藏。

## 中转与证书

在没有 keys 的目录运行 `./portrelay-mac init` 生成一对客户端和服务端身份。不要覆盖已有证书。客户端需要 keys/client.key、keys/client.crt 和 keys/server.crt。每台受信任的中转服务器需要 keys/server.key、keys/server.crt 和 keys/client.crt。私钥只应保存在对应端。使用部署脚本时每台服务器独立生成服务端密钥，Mac 的 server.crt 汇总各服务器公钥证书。证书有效期一年。

Linux amd64 中转端运行 `./portrelay-linux server.json`。各中转的端口范围需与客户端对应，路由名和服务端目标需逐台核对。未启用同步时，Web 只修改本机 client.json。客户端缺少证书时管理页会提示，仅可用直连。补齐证书后保存即可重新加载。

## 动态端口

本项目示例使用 32000/TCP 作为固定控制端口，32001–33000/TCP 为 1000 个候选数据端口。节点的 control 和 ports 与服务端保持一致。两端需同时使用支持动态端口的版本。网络策略需允许客户端访问控制端口和候选数据端口；建议限制允许访问的来源。

第一次需要某节点时，客户端通过双向 TLS 请求分配端口。服务端以随机顺序尝试绑定，跳过已占用的端口。客户端验证数据端口的 TLS 探测响应后才使用该端口。默认每 5 分钟轮换，轮换失败时保留原端口。控制通道每 25 秒发送一次心跳，服务端 90 秒收不到心跳会回收对应监听。已接受的 TCP 连接独立运行。控制端口留空时使用旧版静态模式，最多同时监听 64 个端口。

## 部署聚合出口

先阅读[多路径聚合的运行条件](routing.md#首连接和出口聚合)。

部署时核对 `exit.json` 的监听端口和本机服务白名单，以及 `server.json` 中的 `portrelay-bond-v1` 固定出口地址。签名构建后运行以下命令。

```sh
PORTRELAY_ROLE=exit PORTRELAY_RELEASE=signed ./scripts/deploy.sh 192.0.2.5 2225 root@192.0.2.1
python3 scripts/configure-bond.py
./scripts/fleet.sh core
openssl x509 -in "$HOME/Library/Application Support/PortRelay/keys/192.0.2.5.crt" -outform DER | openssl base64 -A
```

将最后一条命令输出的出口公钥证书填入策略中的 `exitCert`。脚本保留服务器现有配置并备份中转配置，新增路由在下次核心加载后生效。如果已是同一构建，核心升级脚本会跳过，需要在维护窗口重新加载对应进程。出口应单独部署，禁止用普通中转配置覆盖。共享配置中的新字段要求相应客户端先升级核心。恢复普通转发可将当前连接下载加速设为自动或关闭，已建立会话保留原策略。

出口清单单独维护在 `scripts/exits.txt`。完成部署后可用 `./scripts/fleet.sh core scripts/exits.txt` 热升级已安装的出口，再升级客户端。出口滚动升级不会把已有目标 TCP 转移到新进程。

## 备用控制端口（1.2.0）

服务端配置根级和客户端对应的托管中转节点均可加一个 `controlBackup`。例如主端口为 32000，数据端口为 32001 至 33000 时，可以使用下面的端口配置片段。

```json
{
  "control": 32000,
  "controlBackup": 31999,
  "ports": [32001, 33000]
}
```

1. 先升级服务端和所有读写共享配置的客户端。旧版配置解析器可能拒绝新字段。先确认备用端口空闲，并按主端口相同的来源限制配置网络访问权限。TCP 必需，启用 QUIC 时还要允许对应的 UDP。
2. 修改服务端配置并重启。主备 TCP 端口必须都能绑定。两者共用节点身份、授权和数据端口池。
3. 在客户端「中转节点」中填写备用控制端口。配置中心和副本需再从管理设备的「设备同步 → 更新节点名单」确认一次，等其余设备收到更新后再做断网测试。建议在主端口仍可达时完成。
4. 在「网络拓扑」运行网络诊断核对 TLS 实际连接端口。「中转节点」的备用使用标记仅代表当前数据端口租约。已建立的业务连接继续使用原路径。

每次新建控制连接先尝试主端口。配置备用后，首次拨号最多使用剩余时间的一半，失败时将余下预算交给备用。证书校验失败、已发送应用请求或上下文已取消时不会重放请求。主备端口不可相同，均须在数据范围外。未配置或填 0 保持单端口行为。外部 TCP 与静态节点不支持此设置。
