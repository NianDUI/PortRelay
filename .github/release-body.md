## 下载与安装

| 平台 | 文件 | 使用方法 |
| --- | --- | --- |
| macOS · Apple Silicon | `PortRelay-macOS-arm64.zip` | 解压后将 PortRelay.app 拖入应用程序目录。此包使用本地签名，未经 Apple 公证。 |
| Windows · x64 | `PortRelay-windows-amd64.zip` | 解压，在解压目录用 PowerShell 运行 `./scripts/install-windows.ps1`。 |
| Android · ARM64 | `PortRelay-android-arm64.apk` | 在 Android 8.0 或更高版本安装。 |
| Linux · x64 / ARM64 | `portrelay-linux-amd64` / `portrelay-linux-arm64` | 按架构选择，用于自建中转和聚合出口。 |

桌面用户首次安装请选择 ZIP。`core-darwin-arm64` 和 `core-windows-amd64.exe` 是独立核心，`release.json` 是自建更新通道使用的签名清单。Android 的核心随 APK 更新。

## 文件校验

下载 `SHA256SUMS`，对照下方摘要校验对应文件。Windows 可用 `Get-FileHash`，macOS 可用 `shasum -a 256`，Linux 可用 `sha256sum`。
