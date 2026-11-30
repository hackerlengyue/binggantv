<div align="center">
  <img src="../resources/icon.png" width="104" alt="Cookie TV logo" />
  <h1>Cookie TV</h1>
  <p><strong>饼干TV</strong></p>
  <p>Cross-platform native desktop IPTV player · Multi-source · Live AI subtitles · Casting & Split-view</p>
  <p>
    <a href="https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml"><img src="https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml/badge.svg" alt="Build" /></a>
    <img src="https://img.shields.io/badge/version-0.1.0-f2b9c7?style=flat-square" alt="Version 0.1.0" />
    <a href="../LICENSE"><img src="https://img.shields.io/badge/license-GPL--3.0-blue?style=flat-square" alt="GPL-3.0 license" /></a>
    <img src="https://img.shields.io/badge/Go-1.27.4-00ADD8?style=flat-square" alt="Go 1.27.4" />
    <img src="https://img.shields.io/badge/MyGo-0.10.0-252525?style=flat-square" alt="MyGo 0.10.0" />
  </p>
  <p><a href="../README.md">简体中文</a> · <strong>English</strong></p>
  <p><a href="#preview">Preview</a> · <a href="#features">Features</a> · <a href="#getting-started">Getting started</a> · <a href="#build-and-packaging">Build & Packaging</a> · <a href="#acknowledgements">Acknowledgements</a></p>
</div>

---

**Cookie TV (饼干TV)** is a cross-platform native desktop IPTV player built with pure Go (`CGO_ENABLED=0`) and MyGo. Manage remote M3U subscriptions, local playlists, merged playlists, Xtream Codes, and Stalker Portal sources in one workspace; browse channels with live thumbnails and latency probes; and watch with native hardware decoding, multi-view split screen, built-in stream sniffing, EPG & catchup, DLNA casting, and real-time AI subtitles. All playlists, favorites, and preferences are stored locally in SQLite, with 13 UI languages (including Arabic RTL) and light/dark/system themes.

## Preview

![Channel grid](assets/channels.jpg)

| Configurations | Settings |
| --- | --- |
| ![Configurations](assets/configs.png) | ![Settings](assets/settings.png) |

## Features

| Area | Capabilities |
| --- | --- |
| Channels & Favorites | Grid, list, and compact views with live thumbnail previews, latency badges, group filters, drag-to-reorder, batch actions, and cross-config global search. |
| Configurations | Remote M3U/M3U8/TXT, local files, blank playlists, merged configs, Xtream Codes, Stalker Portal, and LAN upload; single-click a card to switch active configs. |
| Native Playback | Built-in KSPlayer (FFmpegKit) and AVPlayer on macOS with Picture-in-Picture and AirPlay; built-in libmpv on Windows and Linux, plus external players (VLC, IINA, mpv, PotPlayer, Infuse). |
| EPG & Catchup | XMLTV and DIYP program guides with per-channel binding, caching, and time-shifted catchup/TVOD playback. |
| Multi-view Split Screen | Dedicated split-screen window supporting multiple layouts, per-tile mute, and mute-all controls. |
| Web Stream Sniffer | Built-in WebView browser that detects m3u8/mp4 streams on video sites and hands them straight to Cookie TV. |
| DLNA Cast & Receive | Cast to LAN DLNA renderers (including enhanced relay casting and next-channel preload) or act as a DLNA cast receiver. |
| Live AI Subtitles | Offline Sherpa-ONNX / Whisper speech recognition, punctuation restoration, and real-time bilingual subtitle translation with customizable styling. |
| Tools & Integration | Quick Play, LAN/subnet scanner, named proxies, M3U export, full JSON backup/restore, system media keys, wake locks, file associations, and `binggantv://` / `aptv://` deep links. |

### Platforms

| Platform | Scope |
| --- | --- |
| macOS (`13.0+`) | Apple Silicon (`arm64`) and Intel (`amd64`) with native Swift `appleplayer` (KSPlayer + AVPlayer); packaged as a signed LZMA `.dmg` (~20 MB). |
| Windows (`x64`) | In-process `libmpv` playback with external-player fallback; packaged as `.msi` and portable `.zip`. |
| Linux (`x64`) | In-process `libmpv` playback with external-player fallback; packaged as `.AppImage`, `.deb`, and `.tar.gz`. |

> Cookie TV is a local media and IPTV player and includes no built-in channel sources. Use it only with streams and content you are authorized to access.

## Getting started

### Downloads

Grab prebuilt installers from [GitHub Releases](https://github.com/hackerlengyue/binggantv/releases) or download the latest CI builds and `.sha256` checksums from [GitHub Actions](https://github.com/hackerlengyue/binggantv/actions/workflows/ci.yml).

### Run from source

Requirements:

| Tool | Version and purpose |
| --- | --- |
| Go | `1.27.4+` (minimum declared in [go.mod](../go.mod)); builds with `CGO_ENABLED=0`. |
| MyGo CLI | `0.10.0`, declared via Go `tool` in [go.mod](../go.mod) and invoked with `go tool mygo`. |
| Xcode / Swift (macOS only) | macOS 13+ SDK and Swift 6.0+ to compile the native `modules/appleplayer` package. |

Run from the repository root:

```sh
CGO_ENABLED=0 go test -count=1 ./...
CGO_ENABLED=0 go vet ./...
CGO_ENABLED=0 go tool mygo vet .
CGO_ENABLED=0 go tool mygo dev
```

## Build and packaging

```sh
make package-macos     # macOS .app + slimmed LZMA .dmg
make package-linux     # Linux .AppImage + .deb + .tar.gz
make package-windows   # Windows .msi + .zip
```

- **Continuous integration ([ci.yml](../.github/workflows/ci.yml))**: Runs on pushes to `main`, pull requests, and manual dispatch; executes vet/unit tests and builds macOS (`arm64` + `amd64`), Linux (`amd64`), and Windows (`amd64`) artifacts retained for 14 days.
- **Releases ([release.yml](../.github/workflows/release.yml))**: Runs on `v*` tags matching [mygo.json](../mygo.json) or manual dispatch; packages all platforms, optionally signs and notarizes macOS builds, generates `SHA256SUMS`, and publishes to [GitHub Releases](https://github.com/hackerlengyue/binggantv/releases).

## License

Cookie TV is licensed under the [GNU General Public License v3.0 (GPL-3.0)](../LICENSE) (`GPL-3.0-only`). Third-party dependencies remain under their respective licenses.

## Acknowledgements

| Project | Role in Cookie TV | Link |
| --- | --- | --- |
| **MyGo** | Cross-platform GPU rendering, native desktop UI framework, and app bundling. | [GitHub](https://github.com/egoist/mygo) |
| **Lobe MyGo** | Modern desktop design system, semantic tokens, and component library. | [GitHub](https://github.com/lobehub/lobe-mygo) |
| **KSPlayer & FFmpegKit** | Native macOS hardware decoding and streaming playback engine. | [GitHub](https://github.com/kingslay/KSPlayer) |
| **libmpv** | Native hardware playback engine for Windows and Linux. | [GitHub](https://github.com/mpv-player/mpv) |
| **Sherpa-ONNX** | Local offline/streaming speech recognition and punctuation restoration. | [GitHub](https://github.com/k2-fsa/sherpa-onnx) |
| **ncruces/go-sqlite3** | Zero-CGO embedded SQLite database engine. | [GitHub](https://github.com/ncruces/go-sqlite3) |
| **purego** | Zero-CGO dynamic library calling bridge. | [GitHub](https://github.com/ebitengine/purego) |
| **klauspost/compress** | High-performance compression for EPG and data streams. | [GitHub](https://github.com/klauspost/compress) |
| **chardet** | Automatic character encoding detection for playlists and subtitles. | [GitHub](https://github.com/wlynxg/chardet) |
| **Lucide Icons** | Open-source vector icon library. | [Website](https://lucide.dev) |
