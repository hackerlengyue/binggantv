<div align="center">
  <img src="resources/icon.png" width="104" alt="Cookie TV Logo" />
  <h1>Cookie TV</h1>
  <p><strong>饼干TV</strong></p>
  <p>跨平台桌面 IPTV 播放器 · 多源管理 · 实时字幕 · 投屏与分屏</p>
  <p>
    <a href="https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml"><img src="https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml/badge.svg" alt="自动构建" /></a>
    <img src="https://img.shields.io/badge/version-0.1.10-f2b9c7?style=flat-square" alt="版本 0.1.10" />
    <a href="LICENSE"><img src="https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square" alt="许可 GPL-3.0" /></a>
    <img src="https://img.shields.io/badge/Go-1.27.4-00ADD8?style=flat-square" alt="Go 1.27.4" />
    <img src="https://img.shields.io/badge/MyGo-1.0.0--beta.2-252525?style=flat-square" alt="MyGo 1.0.0-beta.2" />
  </p>
  <p><strong>简体中文</strong> · <a href="docs/README.en.md">English</a></p>
  <p><a href="#预览">预览</a> · <a href="#功能">功能</a> · <a href="#快速开始">快速开始</a> · <a href="#构建与打包">构建与打包</a> · <a href="#致谢">致谢</a></p>
</div>

---

Cookie TV（饼干TV）是一个用纯 Go（`CGO_ENABLED=0`）和 MyGo 开发的跨平台桌面 IPTV 播放器。它可以管理 M3U 订阅、本地歌单、聚合源、Xtream Codes 和 Stalker Portal，看直播时自带缩略图预览、延迟测速、EPG 节目单与回看，也集成了多画面分屏、网页嗅探、DLNA 投屏和本地 AI 实时字幕。配置、收藏与观看记录全部存在本地 SQLite 里，界面提供 13 种语言以及浅色、深色和跟随系统三种外观。

> 我很喜欢 **APTV**，这个项目在界面和功能思路上借鉴、学习了不少它的做法，感谢 APTV 作者做出这么好用的产品。另外，这个仓库也是我用来验证一套自动化开发全流程的实验项目。代码和安装包仅供学习、交流使用，请勿用于商业用途；软件本身不带任何直播源，请只播放合法授权的内容。

## 预览

![频道列表](docs/assets/channels.jpg)

| 配置中心 | 应用设置 |
| --- | --- |
| ![配置中心](docs/assets/configs.png) | ![应用设置](docs/assets/settings.png) |

## 功能

| 模块 | 能做什么 |
| --- | --- |
| 频道与收藏 | 按网格、列表或紧凑视图浏览，显示实时缩略图与延迟，可按分组筛选、拖拽排序、批量管理，也能跨源搜索。 |
| 配置中心 | 导入 M3U/M3U8/TXT 远程订阅、本地文件、空白、聚合、Xtream Codes 和 Stalker Portal 源，另带局域网扫码传源；单击卡片即可切换当前配置。 |
| 播放内核 | macOS 内置 KSPlayer（FFmpegKit）与 AVPlayer 双引擎，带画中画和 AirPlay；Windows 与 Linux 内置 libmpv，也可调用 VLC、IINA、mpv、PotPlayer、Infuse 等外部播放器。 |
| EPG 与回看 | 解析 XMLTV 和 DIYP 节目单，按频道绑定与缓存刷新，支持时移回看（Catchup / TVOD）。 |
| 多画面分屏 | 独立分屏窗口，可切多种网格与主副画面布局，控制单格静音或全部静音。 |
| 网页嗅探浏览器 | 内置 WebView 嗅探视频页里的 m3u8 / mp4 流地址，直接交给饼干TV 播放。 |
| DLNA 投屏与接收 | 发现局域网 DLNA 设备投屏（含增强中继投屏和下一频道预载），本机也可开启 DLNA 接收端。 |
| AI 实时字幕 | 结合本地 Sherpa-ONNX / Whisper 做离线语音识别、标点恢复和实时双语字幕翻译，可调全屏字幕样式。 |
| 实用工具 | 快速播放、局域网/网段扫源、命名代理管理、导出 M3U 与 JSON 备份恢复。 |
| 桌面集成 | 13 种语言（含阿拉伯语 RTL 镜像）、系统媒体键、防休眠、文件关联以及 `binggantv://` / `aptv://` 深度链接。 |

### 平台情况

| 平台 | 内核与打包产物 |
| --- | --- |
| macOS (`13.0+`) | Apple Silicon (`arm64`) 与 Intel (`amd64`)；内嵌 Swift `appleplayer`（KSPlayer + AVPlayer），打包为签名 LZMA `.dmg`（约 20 MB）。 |
| Windows (`x64`) | 内置 `libmpv` 与外部播放器回退；打包为 `.msi` 安装包与便携 `.zip`。 |
| Linux (`x64`，Ubuntu 24.04+) | 内置 `libmpv` 与外部播放器回退；打包为 `.AppImage`、`.deb` 与 `.tar.gz`。 |

## 快速开始

### 下载安装包

前往 [Releases](https://github.com/hackerlengyue/binggantv/releases) 下载对应平台的安装包，或在 [Actions 构建记录](https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml) 里获取最新自动构建产物与 `.sha256` 校验文件。

Linux 版要求 Ubuntu 24.04+ / Debian 13+ / Fedora 40+（GTK 4.14+ 与 WebKitGTK 6.0），对应 Debian 运行依赖 `libgtk-4-1 (>= 4.14)` 和 `libwebkitgtk-6.0-4`；Ubuntu 22.04 的 GTK 4.6 过旧，无法运行。建议为播放安装 `libmpv2 | libmpv1`。系统托盘通过会话 D-Bus 的 StatusNotifierItem 提供，无需额外库；安装 `xdg-desktop-portal` 后文件对话框与深色模式跟随桌面 portal。`ffmpeg` 可选。

### 从源码运行

开发与编译环境：

| 工具 | 版本与用途 |
| --- | --- |
| Go | `1.27.4+`（见 [go.mod](go.mod)），全程 `CGO_ENABLED=0` 编译。 |
| MyGo CLI | `v1.0.0-beta.2`，已写在 [go.mod](go.mod) 的 `tool` 声明里，直接用 `go tool mygo` 调用。 |
| Xcode / Swift（仅 macOS） | macOS 13+ SDK 与 Swift 6.0+，用来编译 `modules/appleplayer` 原生模块。 |

在仓库根目录执行：

```sh
# 测试与静态检查
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go tool mygo vet .

# 启动开发模式
CGO_ENABLED=0 go tool mygo dev
```

在 macOS 上改动过 Swift 播放模块后，先重编原生模块再跑 Swift 单测：

```sh
CGO_ENABLED=0 go tool mygo native build -target host ./modules/appleplayer
swift test --package-path modules/appleplayer/swift
```

## 构建与打包

仓库自带三平台打包脚本，可以通过 `Makefile` 直接调用：

```sh
make package-macos     # macOS .app 与 LZMA 压缩 .dmg
make package-linux     # Linux .AppImage / .deb / .tar.gz
make package-windows   # Windows .msi / .zip
```

<details>
<summary>查看项目目录</summary>

```text
binggantv/
├── README.md                    项目说明（简体中文）
├── LICENSE                      GPL-3.0 许可证
├── mygo.json                    MyGo 应用清单、URL Schemes 与文件关联
├── Makefile                     测试、交叉编译与打包入口
├── main.go / window.go          主窗口、侧边栏、窗口管理与菜单栏
├── pages.go / settings_page.go  频道、收藏、配置中心、搜索与设置界面
├── player_window.go             独立播放器窗口、字幕、EPG 与投屏控制
├── split_window.go              多画面分屏窗口
├── browser_window.go            内置网页流嗅探浏览器
├── quickplay_window.go          快速播放窗口
├── modules/appleplayer/         macOS 原生 Swift 播放模块（KSPlayer + AVPlayer）
├── internal/
│   ├── browser/                 网页嗅探桥接与站点预设
│   ├── dlna/                    SSDP 发现、DLNA 投屏控制与接收端
│   ├── epg/                     XMLTV / DIYP 节目单解析与缓存
│   ├── i18n/                    13 种语言词典与 RTL 支持
│   ├── model/                   配置、频道、分组与深度链接模型
│   ├── netx/                    网络、代理、IPv6 与安全边界工具
│   ├── parser/m3u/              M3U / TXT 播放列表与编码检测
│   ├── player/                  播放中继、HLS、回看与 libmpv 后端
│   ├── preview/                 缩略图抓取、测速与台标解析
│   ├── scan/                    局域网与网段直播源扫描
│   ├── source/                  订阅拉取、Xtream / Stalker 与局域网传源
│   ├── store/                   SQLite 持久化与配置迁移
│   └── subtitle/                外挂字幕、AI 离线语音识别与翻译管线
├── resources/                   应用图标与浏览器站点图标
├── scripts/                     macOS / Linux / Windows 打包脚本
├── docs/                        英文文档与预览截图
└── .github/workflows/           GitHub Actions 构建与发布配置
```

</details>

## 许可

Cookie TV（饼干TV）采用 [GNU General Public License v3.0（GPL-3.0）](LICENSE) 开源，SPDX 标识为 `GPL-3.0-only`。第三方依赖继续沿用各自的许可证。

## 致谢

感谢 **APTV** 及其作者带来的优秀产品与设计启发，也感谢以下开源项目：

| 项目 | 在 Cookie TV（饼干TV）中的用途 | 链接 |
| --- | --- | --- |
| **MyGo** | 跨平台 GPU 渲染、桌面 UI 框架与应用打包。 | [GitHub](https://github.com/egoist/mygo) |
| **Lobe MyGo** | 桌面设计系统、语义色板与界面组件。 | [GitHub](https://github.com/lobehub/lobe-mygo) |
| **KSPlayer & FFmpegKit** | macOS 硬解与流媒体播放引擎。 | [GitHub](https://github.com/kingslay/KSPlayer) |
| **libmpv** | Windows 与 Linux 播放引擎。 | [GitHub](https://github.com/mpv-player/mpv) |
| **Sherpa-ONNX** | 本地离线与流式语音识别、标点恢复。 | [GitHub](https://github.com/k2-fsa/sherpa-onnx) |
| **ncruces/go-sqlite3** | 零 CGO 嵌入式 SQLite 数据库。 | [GitHub](https://github.com/ncruces/go-sqlite3) |
| **purego** | 零 CGO 动态库调用桥接。 | [GitHub](https://github.com/ebitengine/purego) |
| **klauspost/compress** | EPG 与数据流压缩解压。 | [GitHub](https://github.com/klauspost/compress) |
| **chardet** | 播放列表与字幕编码检测。 | [GitHub](https://github.com/wlynxg/chardet) |
| **Lucide Icons** | 界面矢量图标集。 | [官网](https://lucide.dev) |
