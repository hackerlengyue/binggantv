<div align="center">
  <img src="resources/icon.png" width="104" alt="Cookie TV Logo" />
  <h1>Cookie TV</h1>
  <p><strong>饼干TV</strong></p>
  <p>跨平台原生桌面 IPTV 播放器 · 多源管理 · 实时字幕 · 投屏分屏</p>
  <p>
    <a href="https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml"><img src="https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml/badge.svg" alt="自动构建" /></a>
    <img src="https://img.shields.io/badge/version-0.1.0-f2b9c7?style=flat-square" alt="版本 0.1.0" />
    <a href="LICENSE"><img src="https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square" alt="许可 GPL-3.0" /></a>
    <img src="https://img.shields.io/badge/Go-1.27.4-00ADD8?style=flat-square" alt="Go 1.27.4" />
    <img src="https://img.shields.io/badge/MyGo-0.10.0-252525?style=flat-square" alt="MyGo 0.10.0" />
  </p>
  <p><strong>简体中文</strong> · <a href="docs/README.en.md">English</a></p>
  <p><a href="#预览">预览</a> · <a href="#功能">功能</a> · <a href="#快速开始">快速开始</a> · <a href="#构建与打包">构建与打包</a> · <a href="#致谢">致谢</a></p>
</div>

---

**Cookie TV（饼干TV）** 是一款纯 Go（`CGO_ENABLED=0`）与 MyGo 构建的跨平台原生桌面 IPTV 播放器。你可以在同一工作区管理订阅、本地、聚合、Xtream Codes 与 Stalker Portal 直播源，浏览带实时缩略图和延迟测速的频道网格，使用原生硬解播放、多画面分屏、网页视频流嗅探、EPG 节目单与回看、DLNA 投屏与 AI 实时字幕翻译。所有配置、收藏与播放记录均保存在本地 SQLite 数据库中，支持 13 种界面语言及浅色/深色/跟随系统主题。

## 预览

![频道列表](docs/assets/channels.jpg)

| 配置中心 | 应用设置 |
| --- | --- |
| ![配置中心](docs/assets/configs.png) | ![应用设置](docs/assets/settings.png) |

## 功能

| 模块 | 能做什么 |
| --- | --- |
| 频道与收藏 | 支持网格 / 列表 / 紧凑视图、实时缩略图预览、频道测速、分组筛选、自定义排序、批量管理与聚合跨源搜索。 |
| 配置中心 | 支持 M3U/M3U8/TXT 远程订阅、本地文件、空白配置、多源聚合、Xtream Codes、Stalker Portal 与局域网扫码传源；单击卡片即可切换生效配置。 |
| 原生播放内核 | macOS 内置 KSPlayer（FFmpegKit）与 AVPlayer 双引擎及画中画 / AirPlay；Windows 与 Linux 内置 libmpv 引擎，同时支持 VLC、IINA、mpv、PotPlayer、Infuse 等外部播放器。 |
| EPG 与回看 | 支持 XMLTV 与 DIYP 节目单、频道独立绑定、自动缓存与刷新，以及时移回看（Catchup / TVOD）。 |
| 多画面分屏 | 独立分屏窗口，支持多种分屏布局、单格静音/全部静音与一键切换。 |
| 网页嗅探浏览器 | 内置 WebView 嗅探常见视频站点的 m3u8 / mp4 等视频流，一键交由饼干TV 直接播放。 |
| 投屏与接收 | 支持向局域网 DLNA 设备投屏（含增强中继投屏、下一频道预载）以及作为 DLNA 投屏接收端。 |
| AI 实时字幕 | 支持本地 Sherpa-ONNX / Whisper 离线语音识别、标点恢复与实时双语字幕翻译（含自定义字幕样式）。 |
| 扫源与工具 | 内置快速播放、局域网/网段扫源工具、命名代理管理、配置导出 M3U 与 JSON 全量备份恢复。 |
| 多语言与桌面集成 | 内置 13 种语言（含阿拉伯语 RTL 镜像）、浅色/深色主题、系统媒体键、防休眠、文件关联与 `binggantv://` / `aptv://` 深度链接。 |

### 平台支持

| 平台 | 播放引擎与打包范围 |
| --- | --- |
| macOS (`13.0+`) | Apple Silicon (`arm64`) 与 Intel (`amd64`)；内置 Swift `appleplayer`（KSPlayer + AVPlayer）原生硬解模块，自动打包签名 `.dmg`（LZMA 精简压缩，约 20 MB）。 |
| Windows (`x64`) | 内置 `libmpv` 播放与外部播放器回退；自动构建 `.msi` 安装包与便携 `.zip`。 |
| Linux (`x64`) | 内置 `libmpv` 播放与外部播放器回退；自动构建 `.AppImage`、`.deb` 与 `.tar.gz`。 |

> 本软件仅作为本地媒体与 IPTV 播放工具使用，不内置任何频道源。请仅导入和播放您拥有合法授权的内容。

## 快速开始

### 下载安装

可直接前往 [Releases](https://github.com/hackerlengyue/binggantv/releases) 下载对应平台的正式安装包，或在 [GitHub Actions 构建记录](https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml) 中下载最新自动构建产物及 `.sha256` 校验文件。

### 从源码运行

环境要求：

| 工具 | 版本与用途 |
| --- | --- |
| Go | `1.27.4+`，版本下限见 [go.mod](go.mod)，纯 Go 零 CGO 编译（`CGO_ENABLED=0`）。 |
| MyGo CLI | `0.10.0`，已通过 Go `tool` 指令声明在 [go.mod](go.mod) 中，直接执行 `go tool mygo` 即可。 |
| Xcode / Swift（仅 macOS） | macOS 13+ SDK 与 Swift 6.0+，用于编译 `modules/appleplayer` 原生播放模块。 |

在项目根目录执行：

```sh
# 1. 运行测试与静态检查
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go tool mygo vet .

# 2. 启动开发运行
CGO_ENABLED=0 go tool mygo dev
```

macOS 上首次修改 Swift 播放模块后，可执行以下命令重新编译原生模块并运行 Swift 测试：

```sh
swift test --package-path modules/appleplayer/swift
CGO_ENABLED=0 go tool mygo native build -target host ./modules/appleplayer
```

## 构建与打包

项目内置三平台自动化打包脚本与 `Makefile` 目标：

```sh
# macOS (.app + LZMA 精简 .dmg，自动裁剪静态库与局部符号)
make package-macos

# Linux (.AppImage + .deb + .tar.gz)
make package-linux

# Windows (.msi + .zip)
make package-windows
```

### 自动构建与发布（CI/CD）

- **持续集成（[ci.yml](.github/workflows/ci.yml)）**：每次推送到 `main` 或发起 Pull Request 时，自动在 Linux、macOS（Apple Silicon + Intel）与 Windows 上运行静态检查、Go / Swift 单元测试并构建三平台安装包产物，上传至 Actions Artifacts（保留 14 天）。
- **版本发布（[release.yml](.github/workflows/release.yml)）**：推送 `v*` 版本标签（与 [mygo.json](mygo.json) 中 `version` 一致）或在 Actions 中手动触发时，自动执行全平台测试、打包、签名/公证（配置证书密钥后自动启用）、生成 `SHA256SUMS` 并发布到 [GitHub Releases](https://github.com/hackerlengyue/binggantv/releases)。

<details>
<summary>查看项目目录</summary>

```text
binggantv/
├── README.md                    项目说明（简体中文）
├── LICENSE                      GPL-3.0 许可证
├── mygo.json                    MyGo 应用清单、URL Schemes 与文件关联
├── Makefile                     测试、交叉编译与打包快捷入口
├── main.go / window.go          主窗口、侧边栏、窗口管理与菜单栏
├── pages.go / settings_page.go  频道、收藏、配置中心、搜索与设置界面
├── player_window.go             独立播放器窗口、弹幕/字幕/EPG 与投屏控制
├── split_window.go              多画面分屏播放窗口
├── browser_window.go            内置网页流嗅探浏览器
├── quickplay_window.go          快速播放窗口
├── modules/appleplayer/         macOS 原生 Swift 播放模块（KSPlayer + AVPlayer）
├── internal/
│   ├── browser/                 网页嗅探桥接与站点预设
│   ├── dlna/                    SSDP 发现、DLNA 投屏控制与接收端
│   ├── epg/                     XMLTV / DIYP 节目单解析与缓存
│   ├── i18n/                    13 种语言多语言词典与 RTL 支持
│   ├── model/                   配置、频道、分组与深度链接模型
│   ├── netx/                    网络、代理、IPv6 与安全边界工具
│   ├── parser/m3u/              M3U / TXT 播放列表与编码自动检测
│   ├── player/                  播放中继、HLS、回看与 libmpv 后端
│   ├── preview/                 实时缩略图抓取、测速与台标解析
│   ├── scan/                    局域网与网段直播源扫描
│   ├── source/                  订阅拉取、Xtream / Stalker 与局域网传源
│   ├── store/                   SQLite 持久化与配置迁移
│   └── subtitle/                外挂字幕、AI 离线语音识别与翻译管线
├── resources/                   应用图标与浏览器站点图标
├── scripts/                     macOS / Linux / Windows 自动化打包脚本
├── docs/                        英文文档与预览截图资源
└── .github/workflows/           GitHub Actions 自动构建与发布流程
```

</details>

## 许可

Cookie TV（饼干TV）采用 [GNU General Public License v3.0（GPL-3.0）](LICENSE) 开源许可，SPDX 标识为 `GPL-3.0-only`。第三方依赖保留其各自的开源许可证。

## 致谢

感谢以下开源项目的作者与贡献者：

| 项目 | 在 Cookie TV（饼干TV）中的用途 | 链接 |
| --- | --- | --- |
| **MyGo** | 跨平台 GPU 渲染与原生桌面 UI 框架及应用打包。 | [GitHub](https://github.com/egoist/mygo) |
| **Lobe MyGo** | 现代化桌面设计系统、语义色板与组件库。 | [GitHub](https://github.com/lobehub/lobe-mygo) |
| **KSPlayer & FFmpegKit** | macOS 原生硬件解码与全格式流媒体播放引擎。 | [GitHub](https://github.com/kingslay/KSPlayer) |
| **libmpv** | Windows 与 Linux 平台原生硬件播放引擎。 | [GitHub](https://github.com/mpv-player/mpv) |
| **Sherpa-ONNX** | 本地离线与流式语音识别及标点恢复引擎。 | [GitHub](https://github.com/k2-fsa/sherpa-onnx) |
| **ncruces/go-sqlite3** | 零 CGO 嵌入式 SQLite 本地数据库引擎。 | [GitHub](https://github.com/ncruces/go-sqlite3) |
| **purego** | 零 CGO 动态库调用桥接层。 | [GitHub](https://github.com/ebitengine/purego) |
| **klauspost/compress** | EPG 与数据流高性能压缩解压库。 | [GitHub](https://github.com/klauspost/compress) |
| **chardet** | 播放列表与字幕文本字符编码自动检测。 | [GitHub](https://github.com/wlynxg/chardet) |
| **Lucide Icons** | 开源矢量界面图标集。 | [官网](https://lucide.dev) |
