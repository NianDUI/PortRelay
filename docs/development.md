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

- 关闭现有客户端后，在 Windows 桌面运行 `./scripts/test-windows.ps1 -Package <安装包路径> -CheckWindow`。脚本在临时目录检查托盘就绪、静默启动、重复实例、自启开关、暂停与重启，分别通过托盘左键通知和重复启动打开 WebView2 窗口，关闭窗口后核对核心进程。托盘通知限定到测试进程，不移动鼠标。检查登录项时使用临时 APPDATA。省略 `-CheckWindow` 可跳过窗口测试。

- `./scripts/test-native-windows.ps1 -Package <安装包路径>` 使用 Windows Shell 在临时目录创建快捷方式，并检查升级及启动失败后的文件恢复。仓库 Actions 中可手动运行 Windows validation。托管临时机还会模拟 WebView2 版本查询返回空值，检查系统默认浏览器是否加载管理页并发起实时事件请求。该测试通过临时回环服务提供页面，不卸载运行时。实际登录、鼠标点击托盘和切网仍需单独验收。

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

### 安装提醒

完整签名时，`scripts/native-versions.py` 比较当前源码和已合并的发布标签，按平台追溯连续兼容的最早版本，写入签名清单 `MinApp` 和签名页面。比较范围包括桌面原生代码、打包资源、管理进程和核心通信接口，忽略 macOS 包版本字段。Android 使用本次包版本。历史标签不足时保守缩短兼容范围。独立核心和页面签名沿用原清单。新增原生依赖时同步维护脚本中的路径列表。用 `python3 scripts/test-native-versions.py` 和 `node scripts/test-release-notice.cjs` 验证。

### 发布后更新本机 Mac

GitHub 正式公开或应用内通道发布成功后，脚本会在 Apple Silicon Mac 上检查已有的 `~/Applications/PortRelay.app`。首次安装、其他安装位置和预览发布会跳过。设置 `PORTRELAY_SKIP_MAC_INSTALL=1` 可跳过本机更新。

脚本校验签名清单和应用签名。仅网页、可热更新的核心或版本号变化时保留当前进程。原生程序、打包资源、应用元数据、管理进程或核心接口变化时替换应用。缺少可比较的版本标签时也会完整安装。运行中的应用会退出并重新打开，现有连接可能中断。已退出的应用保持关闭。

用 `python3 scripts/update-local-mac.py --check` 只检查。替换后校验或启动失败时脚本会尝试回滚。本机失败不影响已发布的版本，恢复同一份完整签名产物到 `dist/` 后运行 `python3 scripts/update-local-mac.py` 即可重试。用 `python3 scripts/test-update-local-mac.py` 在临时副本上测试安装流程。


## 发布维护

发布脚本优先使用第一个参数指定的主机，其次读取环境变量 `PORTRELAY_PUBLISH_HOST` 或本机 `scripts/publish-host` 文件中的单行主机名。

在构建机保管 ~/.config/PortRelayRelease/signing.key 和 ~/.android/portrelay.jks 及对应口令，单独备份，不分发给节点。发布公钥在 internal/release/release.pub。首次创建独立发行版才需要生成新的密钥对，已安装的客户端只信任内置公钥。

- 仅页面调整时保留 dist 内上一版所有安装包，执行 `./scripts/publish-web.sh`，重新签署并只上传含压缩页面的发布清单。无需重新构建 APK 或重启节点。
- 原生变更时同步提升 internal/release/release.go、安卓清单和 mac/build.sh 的版本。页面依赖新核心接口时提升 WebAPI。执行 `./scripts/build-release.sh`，用 `go run ./cmd/release verify` 校验，再执行 `./scripts/publish-release.sh`。两种发布脚本可传主节点地址和 SSH 端口。
- `./scripts/fleet.sh check` 查看服务器版本。`./scripts/fleet.sh apply` 使用签名清单校验本地 Linux 包后按 scripts/fleet.txt 顺序逐台升级，服务启动失败时尝试回滚。升级会断开对应节点连接。清单每行填写主机、SSH 端口及可选跳板。新增节点先通过 deploy.sh 完成部署。

### 独立核心和节点升级

- 仅发布 Go 核心时保持应用 Version 和 Build 不变，在 internal/release/release.go 提升 CoreVersion 与 CoreBuild。执行 scripts/build-core.sh，再执行 scripts/publish-release.sh。应用与核心通信方式变化时递增 CoreAPI 并完整发布。Windows 和 Mac 下载对应平台的独立核心。安卓需要原生升级时另行提升 APK 版本。
- 已安装管理进程的 Linux 节点可用 scripts/fleet.sh core 顺序投放签名核心，scripts/fleet.sh rollback 切回上一核心。第二个参数可指定只含目标节点的清单。执行前核对清单。管理进程通过 SIGUSR1 和 SIGUSR2 接收切换与回滚请求，按构建号检查结果，失败时停止后续节点操作。scripts/fleet.sh apply 用于完整升级，会重启服务。

当本机到中转节点的上传速度较低时，可在 GitHub 正式发布后运行 `./scripts/fleet.sh pull [节点清单]`。本机需要与公开版本一致的签名 dist，目标节点需要 curl 或 GNU Wget、sha256sum 和 GitHub HTTPS 访问能力。脚本先验证本地签名与文件，再通过 SSH 发送版本、构建号和摘要。节点以 portrelay 用户下载清单及本架构的 Linux 核心。两份摘要均匹配后才提交给管理进程验证签名和切换。仅支持公开发布，无需在节点保存 GitHub 令牌。仅发布到应用内通道时继续使用 `core`。同一节点一次只运行一种升级方式。

## 虚拟局域网长连接回归

在回环环境保持同一组 TCP 和 UDP 套接字五分钟，完成 150 轮双协议回显。测试会在主控制端口失效后，运行两端的后台同步循环，关闭状态共享，通过备用端口自动续期并核对授权有效期，并在第 30 和 90 轮后同时重建两端传输。默认测试跳过五分钟阶段。

```sh
PORTRELAY_LAN_SOAK=1 go test -race -count=1 -timeout=11m -run '^TestLANAssistedTransport$' -v ./internal/core
```

本测试不修改系统网络，不能替代真实跨运营商断网验收。

## Android 模拟器切网回归

在 Apple Silicon Mac 上安装 Android SDK 的 emulator、platform-tools 和 `system-images;android-31;google_apis;arm64-v8a`。如 SDK 位于非默认目录，设置 `ANDROID_HOME`。构建 APK 后在仓库根目录运行 `python3 scripts/test-android-switch.py`。

脚本使用空白临时 AVD，要求模拟器端口 5584 空闲。启动后核对随机生成的 AVD 名，再安装 `dist/PortRelay-android-arm64.apk`。目标为模拟器的宿主机别名，宿主机只在回环地址提供临时 TCP 和 UDP 回显。脚本在临时模拟器上交替启用数据网络、Wi-Fi、数据网络、Wi-Fi。首次切到 Wi-Fi 后模拟熄屏和亮屏，确认核心进程和出口不变。每轮先确认出口稳定并连续两次直接收发 800 字节 UDP 报文，再经过应用验证新建 TCP 连接和固定源端口的 UDP 回显。若 UDP 验证失败，脚本区分宿主机是否收到报文，不重试业务请求。每次切换都核对核心 PID、界面返回的出口、TCP 源地址和两种协议的回显内容。

模拟器中的 `eth0` 是模拟网络。移动运营商切换、已有连接存续和真机耗电需单独验证。

### 双端后台断网恢复（独立联测）

此项需额外的临时配置中心和两台独立 AVD，单设备切网脚本不覆盖。使用宿主机回环地址提供配置中心，通过模拟器的 `10.0.2.2` 访问。两端关闭远程状态共享，分别配对、分配虚拟地址、登记公钥。授权客户端访问服务端的虚拟端口 8000（TCP 和 UDP）。配置受管自动互联，在服务端提供本地双协议回显，客户端从本地映射访问。两端回到桌面，记录进程号和路径字节数。

1. 保持原 TCP 和 UDP 套接字，每轮核对 16 KiB 和 1000 字节随机数据。只对临时模拟器关闭数据网络和 Wi-Fi，确认两端均无默认网络且到配置中心无路由。持续 12 秒后启用 Wi-Fi。核对原套接字、双向路径字节增量、进程号以及超过一个授权周期后的回显。
2. 再次让两端离线，持续至少 120 秒。检查两端权限过期、有效端口数归零和本地 TCP 连接被拒。打开数据网络，测量从发出联网指令到两端自动重新配对的时间。保持应用在后台，使用新套接字验证两种协议。此阶段旧连接会随过期授权关闭。
3. 分别记录网络恢复、通道建立和业务回显结果。模拟器共享宿主机网络，不能据此推断跨运营商或系统深度休眠时的表现。

## Android 真机后台验收

使用已授权的 Android 真机和默认管理端口 16380。采样在手机上运行，切换无线网络时无需保持 ADB 连接。记录按开机时长计时，不申请唤醒锁，不修改充电状态、网络或系统电源策略。输出仅含设备类型、构建号、耗电读数、核心进程号、网络类型、网络标识摘要，以及耗电测试中的屏幕和系统空闲状态。切网和耗电分别测试，避免高频访问干扰耗电数据。

在 Mac 终端选择设备，安装对应构建并启动转发后，执行以下命令。请保存打印的目录名，重新连接后仍需使用。

```sh
adb devices -l
export ANDROID_SERIAL='替换为已授权设备的序列号'
d=$(adb shell mktemp -d /data/local/tmp/portrelay.XXXXXXXX)
echo "$d"
adb push scripts/android-soak.sh "$d/check.sh"
adb shell "cd '$d' && nohup setsid sh check.sh switch >switch.csv 2>switch.err </dev/null &"
```

把应用退到后台，保持 Wi-Fi 约 30 秒，关闭 Wi-Fi 并确认已使用移动数据，约 60 秒后重新连上 Wi-Fi。采样持续 180 秒，每 2 秒读取一次核心网络摘要。重新连接后取回结果。某些设备的系统网络信息受限，若无法识别默认网络，不应据此判定通过。采样只能反映核心是否感知变化，业务连通性要另行核验。

```sh
adb shell cat "$d/switch.err"
adb pull "$d/switch.csv" dist/switch.csv
python3 scripts/analyze-android-soak.py --switch dist/switch.csv
```

耗电试验需使用无线 ADB，拔掉充电线并停用无线充电。两轮测试尽量使用相同起始电量、屏幕状态、网络、环境和其他应用负载。第一轮保持转发运行，第二轮完全退出 PortRelay 后再开始。每轮独立运行 8 小时，间隔 10 分钟。脚本拒绝模拟器、模拟电池读数或采样时正在充电的设备。若系统休眠造成大段数据缺失，分析脚本会报告无法验收。

```sh
adb shell "cd '$d' && nohup setsid sh check.sh battery >battery.csv 2>battery.err </dev/null &"
# 8 小时后检查结果，退出 PortRelay 再启动基线
adb shell cat "$d/battery.err"
adb pull "$d/battery.csv" dist/battery.csv
adb shell "cd '$d' && nohup setsid sh check.sh baseline >baseline.csv 2>baseline.err </dev/null &"
# 再过 8 小时取回对照数据
adb shell cat "$d/baseline.err"
adb pull "$d/baseline.csv" dist/baseline.csv
python3 scripts/analyze-android-soak.py --battery dist/battery.csv --baseline dist/baseline.csv --require-doze
```

`--require-doze` 要求运行组和基线组都至少采到一次熄屏、系统深度空闲状态为 `IDLE` 且 `mForceIdle=false` 的样本。任一组出现强制空闲时拒绝这项验收。仅熄屏、轻度空闲和维护窗口均不计入。脚本只读取系统状态，设备不提供的字段标为 `unknown`。每 10 分钟一次的采样可能错过空闲时段，样本数无法换算为休眠时长，也不能证明休眠时业务一直可用。省略此选项可分析旧记录和普通耗电数据，但不能据此确认经历过深度空闲。运行 `python3 scripts/test-android-soak.py` 可用合成数据检查判定逻辑。

输出为整机平均电量变化。电量百分比读数精度有限，差值不能直接归为应用耗电。确认结果已保存后，可删除本轮设备端临时目录中的脚本和记录。

### 已授权多跳路径实测

默认测试会跳过 `TestMeshLive`。只在有权测试的环境中显式指定本机客户端配置、已启用的 TCP 映射和三至四个已登记的中转。首项是入口，其余是候选，实际顺序以日志为准。示例地址需替换为现有节点。

```sh
PORTRELAY_LIVE_CONFIG="$HOME/.config/portrelay/client.json" \
PORTRELAY_LIVE_LISTEN=127.0.0.1:63821 \
PORTRELAY_LIVE_RELAYS=192.0.2.1,192.0.2.2,192.0.2.3 \
go test -count=1 -v -run '^TestMeshLive$' ./internal/core
```

测试会核对同目录的同步名单、节点证书及主备控制端口。测试使用正常的目标 TCP 建连和节点间测速，会产生探测记录及网络费用。每条多跳候选传输最多 512 KiB 测速载荷，连接测试限时 20 秒。结果反映入口至出口之间的吞吐量。至少一条达到指定跳数的路径完成测速才通过。短路径成功无法代替长路径验收，通过也不代表所有排列均可用。日志可能包含节点地址，分享前请脱敏。

## Windows UDP 回归

主模块的最低 Go 版本为 1.26.2。Go 1.26.0 与 1.26.1 的 Windows 异步 UDP 接收存在[栈内存损坏风险](https://github.com/golang/go/commit/1a44be4cecdc742ac6cce9825f9ffc19857c99f3)。[首次异常](https://github.com/NianDUI/PortRelay/actions/runs/50729770130/attempts/1)发生在 Go 1.26.0 关闭发现连接时，堆栈停在 `runtime.deferreturn`。这与[上游报告](https://github.com/golang/go/issues/80195)相符，但未能独立确认因果关系。最低版本和发行工具链均应通过全仓测试和三轮受管局域网中断恢复测试。

### 双链路持续传输验收

运行 `PORTRELAY_BOND_SOAK=1 go test -race -count=1 -timeout 4m -v ./internal/core -run "^TestBondSoak$"`。测试仅监听回环地址，持续约两分钟。每十秒轮流重建一条 TLS 链路，最后再断开一条，核验回显内容、目标连接次数和两路流量总和。
