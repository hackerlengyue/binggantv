<div align="center">
  <img src="../resources/icon.png" width="104" alt="Cookie TV logo" />
  <h1>Cookie TV</h1>
  <p><strong>饼干TV</strong></p>
  <p>Cross-platform desktop IPTV player · Multi-source · Live AI subtitles · Casting & Split-view</p>
  <p>
    <a href="https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml"><img src="https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml/badge.svg" alt="Build" /></a>
    <img src="https://img.shields.io/badge/version-0.1.11-f2b9c7?style=flat-square" alt="Version 0.1.11" />
    <a href="../LICENSE"><img src="https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square" alt="GPL-3.0 license" /></a>
    <img src="https://img.shields.io/badge/Go-1.27.4-00ADD8?style=flat-square" alt="Go 1.27.4" />
    <img src="https://img.shields.io/badge/MyGo-1.0.0--beta.2-252525?style=flat-square" alt="MyGo 1.0.0-beta.2" />
  </p>
  <p><a href="../README.md">简体中文</a> · <strong>English</strong></p>
  <p><a href="#preview">Preview</a> · <a href="#features">Features</a> · <a href="#getting-started">Getting started</a> · <a href="#build-and-packaging">Build & Packaging</a> · <a href="#acknowledgements">Acknowledgements</a></p>
</div>

---

**Cookie TV (饼干TV)** is a cross-platform desktop IPTV player written in pure Go (`CGO_ENABLED=0`) and MyGo. It manages remote M3U subscriptions, local playlists, merged configs, Xtream Codes, and Stalker Portal sources, with live thumbnail previews, latency probes, EPG & catchup, multi-view split screen, built-in stream sniffing, DLNA casting, and local AI subtitles. Playlists, favorites, and settings stay in local SQLite, with 13 UI languages (including Arabic RTL) and light/dark/system themes.

> I really like **APTV**—this project draws inspiration and learns a lot from its interface and feature ideas, and I'm grateful to the APTV author for building such a great app. This repo is also a personal experiment to test an end-to-end automated development workflow. Code and builds are for learning and discussion only (no commercial use). No channel sources are bundled; please play only content you are authorized to access.

## Preview

![Channel grid](assets/channels.jpg)

| Configurations | Settings |
| --- | --- |
| ![Configurations](assets/configs.png) | ![Settings](assets/settings.png) |

## Features

| Area | Capabilities |
| --- | --- |
| Channels & Favorites | Browse in grid, list, or compact mode with live thumbnails, latency probes, group filters, drag-to-reorder, batch actions, and cross-config search. |
| Configurations | Import remote M3U/M3U8/TXT, local files, blank or merged configs, Xtream Codes, Stalker Portal, or LAN upload; single-click a card to switch active configs. |
| Playback Engines | Built-in KSPlayer (FFmpegKit) and AVPlayer on macOS with Picture-in-Picture and AirPlay; built-in libmpv on Windows and Linux, plus external players (VLC, IINA, mpv, PotPlayer, Infuse). |
| EPG & Catchup | XMLTV and DIYP program guides with per-channel binding, caching, and time-shifted catchup/TVOD playback. |
| Multi-view Split Screen | Dedicated split-screen window with multiple layouts, per-tile mute, and mute-all controls. |
| Web Stream Sniffer | Built-in WebView browser that detects m3u8/mp4 streams on video sites and hands them directly to Cookie TV. |
| DLNA Cast & Receive | Cast to LAN DLNA renderers (including enhanced relay casting and next-channel preload) or run as a DLNA receiver. |
| Live AI Subtitles | Offline Sherpa-ONNX / Whisper speech recognition, punctuation restoration, and real-time bilingual subtitle translation with customizable styling. |
| Tools & Integration | Quick Play, LAN/subnet scanner, named proxies, M3U export, JSON backup/restore, system media keys, wake locks, file associations, and `binggantv://` / `aptv://` deep links. |

### Platforms

| Platform | Scope |
| --- | --- |
| macOS (`13.0+`) | Apple Silicon (`arm64`) and Intel (`amd64`) with native Swift `appleplayer` (KSPlayer + AVPlayer); packaged as a signed LZMA `.dmg` (~20 MB). |
| Windows (`x64`) | Built-in `libmpv` with external-player fallback; packaged as `.msi` and portable `.zip`. |
| Linux (`x64`) | Built-in `libmpv` with external-player fallback; packaged as `.AppImage`, `.deb`, and `.tar.gz`. |

## Getting started

### Downloads

Download prebuilt installers from [GitHub Releases](https://github.com/hackerlengyue/binggantv/releases) or grab the latest CI builds and `.sha256` checksums from [GitHub Actions](https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml).

Linux requires Ubuntu 24.04+ / Debian 13+ / Fedora 40+ (GTK 4.14+ and WebKitGTK 6.0), matching Debian dependencies `libgtk-4-1 (>= 4.14)` and `libwebkitgtk-6.0-4`. Recommended packages are `libmpv2 | libmpv1` for playback. System tray uses session D-Bus StatusNotifierItem with no extra library; installing `xdg-desktop-portal` enables portal file dialogs and system dark mode. `ffmpeg` is optional.

### Run from source

Requirements:

| Tool | Version and purpose |
| --- | --- |
| Go | `1.27.4+` (minimum declared in [go.mod](../go.mod)); builds with `CGO_ENABLED=0`. |
| MyGo CLI | `v1.0.0-beta.2`, declared via Go `tool` in [go.mod](../go.mod) and invoked with `go tool mygo`. |
| Xcode / Swift (macOS only) | macOS 13+ SDK and Swift 6.0+ to compile `modules/appleplayer`. |

Run from the repository root:

```sh
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go tool mygo vet .
CGO_ENABLED=0 go tool mygo dev
```

After changing the Swift playback module on macOS, rebuild the native module before running the Swift tests.

```sh
CGO_ENABLED=0 go tool mygo native build -target host ./modules/appleplayer
swift test --package-path modules/appleplayer/swift
```

## Build and packaging

```sh
make package-macos     # macOS .app + slimmed LZMA .dmg
make package-linux     # Linux .AppImage + .deb + .tar.gz
make package-windows   # Windows .msi + .zip
```

## License

Cookie TV is licensed under the [GNU General Public License v3.0 (GPL-3.0)](../LICENSE) (`GPL-3.0-only`). Third-party dependencies remain under their respective licenses.

## Acknowledgements

Thanks to **APTV** and its author for the inspiration, and to the open-source projects powering Cookie TV:

| Project | Role in Cookie TV | Link |
| --- | --- | --- |
| **MyGo** | Cross-platform GPU rendering, desktop UI framework, and app bundling. | [GitHub](https://github.com/egoist/mygo) |
| **Lobe MyGo** | Desktop design system, semantic tokens, and UI components. | [GitHub](https://github.com/lobehub/lobe-mygo) |
| **KSPlayer & FFmpegKit** | Native macOS hardware decoding and streaming playback engine. | [GitHub](https://github.com/kingslay/KSPlayer) |
| **libmpv** | Playback engine for Windows and Linux. | [GitHub](https://github.com/mpv-player/mpv) |
| **Sherpa-ONNX** | Local offline/streaming speech recognition and punctuation restoration. | [GitHub](https://github.com/k2-fsa/sherpa-onnx) |
| **ncruces/go-sqlite3** | Zero-CGO embedded SQLite database. | [GitHub](https://github.com/ncruces/go-sqlite3) |
| **purego** | Zero-CGO dynamic library bridge. | [GitHub](https://github.com/ebitengine/purego) |
| **klauspost/compress** | Compression for EPG and data streams. | [GitHub](https://github.com/klauspost/compress) |
| **chardet** | Character encoding detection for playlists and subtitles. | [GitHub](https://github.com/wlynxg/chardet) |
| **Lucide Icons** | Open-source vector icon library. | [Website](https://lucide.dev) |
