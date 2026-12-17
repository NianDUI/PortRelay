[← PortRelay](../README.md)

# 构建、测试与发布

## 源码目录

| 目录 | 内容 |
| --- | --- |
| [cmd/portrelay](../cmd/portrelay) | 客户端、中转和聚合出口共用的程序入口 |
| [internal/core](../internal/core) | Go 转发核心、配置、管理接口、策略与测试 |
| [web](../web) | 管理页的 HTML、CSS、JavaScript 及资源嵌入代码 |
| [mac](../mac)、[windows](../windows)、[android](../android) | 各平台的应用窗口、托盘或移动端服务 |
| [icons](../icons) | 管理页和 Windows 托盘使用的图标 |
| [cmd/release](../cmd/release) | 生成和校验签名发布清单 |

在仓库根目录运行 `go run ./cmd/portrelay version` 检查入口。内置页面和签名热更新都通过 `web.Page()` 生成，运行时无需单独复制 `web/` 目录。

## 本地构建

在仓库根目录运行 `go test -race ./...` 和 `go vet ./...`。运行 `./mac/build.sh` 构建本地签名的 Mac 应用。运行 `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o portrelay-linux ./cmd/portrelay` 构建 Linux 服务端。

- 独立核心通过 `go build ./cmd/portrelay` 构建，Windows 桌面构建额外指定 `-tags desktop -ldflags '-H=windowsgui'`。桌面程序和核心更新文件不可互换。

### 图标资源

Mac 的 mac/Icon.swift 定义 Dock 及菜单栏图标。修改后在 Mac 上运行 ./scripts/build-icons.sh，提交 icons/ 下的图标与 `cmd/portrelay/icon_windows_amd64.syso`，供网页和 Windows 构建直接使用。安卓自适应图标由 android/res/drawable/relay_mark.xml 按同一坐标绘制，浅色和深色配色分别位于 values 和 values-night 的 icon.xml。系统桌面可能缓存主题切换前的图标。

## 开发验收

- 在已安装 Chrome 和 Node.js 且可以加载 `playwright-core` 的环境运行 `node scripts/test-udp.cjs`。它会构建临时程序，使用独立证书和本机回环地址验证双协议配置、QUIC、TCP/TLS 回退和实时会话界面。

- [进度与验收边界](../ROADMAP.md) 和 [网络扩展评估](network-evaluation.md) 记录桌面、移动端、拓扑与独立传输实验。
- `pwsh -NoProfile -File scripts/test-install-windows.ps1` 使用临时目录验证安装文件的替换和回滚，模拟快捷方式与启动信号。Windows 实际桌面仍使用 `scripts/test-windows.ps1` 检查核心控制。
- 签名核心集成测试需准备独立的可信目录。放入旧版客户端程序 `old`、当前配置中心程序 `current`（Windows 均追加 `.exe`）、已签名的 `release.json` 和对应的 `core-darwin-arm64` 或 `core-windows-amd64.exe`。旧客户端构建号必须低于签名核心。将环境变量 `PORTRELAY_UPGRADE_FIXTURE` 指向该目录，运行 `go test -run '^TestSignedUpgradeIntegration$' -count=1 -v ./internal/core`。测试会执行目录中的两个程序，在回环地址启动临时配置中心和回显服务，不读取正式配置。未设置时自动跳过。

- 关闭现有客户端后，在 Windows 桌面运行 `./scripts/test-windows.ps1 -Package <安装包路径> -CheckWindow`。脚本在临时目录检查托盘就绪、静默启动、重复实例、自启开关、暂停与重启，并两次打开和关闭 WebView2 窗口。检查登录项时使用临时 APPDATA。省略 `-CheckWindow` 可跳过窗口测试。

- `./scripts/test-native-windows.ps1 -Package <安装包路径>` 使用 Windows Shell 在临时目录创建快捷方式，并检查升级及启动失败后的文件恢复。仓库 Actions 中可手动运行 Windows validation。实际登录、托盘点击和切网仍需单独验收。

- 在 Mac 构建完发行包后运行 python3 scripts/test-handoff.py。测试使用临时目录、隔离证书和本地回显服务，覆盖启动失败回滚、两代进程长连接及手动回退。

## GitHub Releases

使用带注释的应用版本标签，注释会写入「本次更新」。轻量标签省略这一段。先在 macOS ARM64 构建机上安装 Go、GitHub CLI 并执行 `gh auth login`。完整构建还需各平台构建工具、正式 Android 密钥与发布签名密钥。

```sh
# 以应用版本 1.1.13 为例。发布前同步应用版本与构建号。
./scripts/release.sh v1.1.13 --no-build --dry-run
git tag -a v1.1.13 -m "更新说明"
git push origin refs/tags/v1.1.13
./scripts/release.sh v1.1.13 --no-build
```

- 默认从当前提交导出源码并在临时目录完整构建。已有正式签名产物时用 `--no-build` 复用 `dist/`，确保 GitHub 与应用内通道的文件一致。
- `--dry-run` 仅在本地校验并预览，无需预先创建标签。正式发布要求工作区干净，GitHub 和本地标签一致且指向当前提交。
- 脚本先创建草稿，上传各平台安装包、独立核心、签名清单和 `SHA256SUMS`，核对所有远端摘要后公开为最新版。失败后用相同命令加 `--resume` 续传草稿。已公开版本不能覆盖。
- 应用和独立核心版本分别校验。此脚本不会更新自建节点或应用内通道。

## 发布维护

发布脚本优先使用第一个参数指定的主机，其次读取环境变量 `PORTRELAY_PUBLISH_HOST` 或本机 `scripts/publish-host` 文件中的单行主机名。

在构建机保管 ~/.config/PortRelayRelease/signing.key 和 ~/.android/portrelay.jks 及对应口令，单独备份，不分发给节点。发布公钥在 internal/release/release.pub。首次创建独立发行版才需要生成新的密钥对，已安装的客户端只信任内置公钥。

- 仅页面调整时保留 dist 内上一版所有安装包，执行 `./scripts/publish-web.sh`，重新签署并只上传含压缩页面的发布清单。无需重新构建 APK 或重启节点。
- 原生变更时同步提升 internal/release/release.go、安卓清单和 mac/build.sh 的版本。页面依赖新核心接口时提升 WebAPI。执行 `./scripts/build-release.sh`，用 `go run ./cmd/release verify` 校验，再执行 `./scripts/publish-release.sh`。两种发布脚本可传主节点地址和 SSH 端口。
- `./scripts/fleet.sh check` 查看服务器版本。`./scripts/fleet.sh apply` 使用签名清单校验本地 Linux 包后按 scripts/fleet.txt 顺序逐台升级，服务启动失败时尝试回滚。升级会断开对应节点连接。清单每行填写主机、SSH 端口及可选跳板。新增节点先通过 deploy.sh 完成部署。

### 独立核心和节点升级

- 仅发布 Go 核心时保持应用 Version 和 Build 不变，在 internal/release/release.go 提升 CoreVersion 与 CoreBuild。执行 scripts/build-core.sh，再执行 scripts/publish-release.sh。应用与核心通信方式变化时递增 CoreAPI 并完整发布。Windows 和 Mac 下载对应平台的独立核心。安卓需要原生升级时另行提升 APK 版本。
- 已安装管理进程的 Linux 节点可用 scripts/fleet.sh core 顺序投放签名核心，scripts/fleet.sh rollback 切回上一核心。第二个参数可指定只含目标节点的清单。执行前核对清单。管理进程通过 SIGUSR1 和 SIGUSR2 接收切换与回滚请求，按构建号检查结果，失败时停止后续节点操作。scripts/fleet.sh apply 用于完整升级，会重启服务。
