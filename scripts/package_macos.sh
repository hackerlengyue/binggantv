#!/usr/bin/env bash
#
# package_macos.sh — build kankan.app and a distributable macOS .dmg.
#
# The app is built with `go tool mygo build` when MyGo is available, which
# produces the .app bundle declared by mygo.json (URL schemes aptv:// and
# kankan://, .m3u/.m3u8/.txt document types and resources/icon.png). If MyGo
# is missing or its build fails, the script falls back to a plain
# `CGO_ENABLED=0 go build` and assembles an equivalent bundle by hand.
#
# With MyGo, modules/appleplayer (the Swift native player) is built into
# kankan.app/Contents/Frameworks as libAppleplayer.dylib, together with the
# FFmpegKit and KSPlayer frameworks its Swift package brings. That native code
# is signed from the inside out — every nested dylib and framework before the
# .app bundle — because notarization rejects a bundle holding unsigned or
# differently-signed code. FFmpegKit ships some of those frameworks read-only,
# so the build tree and the copied Frameworks are made writable before signing.
# Of the FFmpegKit frameworks, only the dynamic ones are bundled: the rest hold
# static archives whose code libAppleplayer.dylib already links, and they are
# pruned so the .app stays around 70 MB instead of ~294 MB. The plain go build
# fallback cannot produce the module: the app then falls back to its
# external-player engines, and this script says so (REQUIRE_NATIVE_MODULE=1
# turns that warning into an error).
#
# Usage:
#   ./scripts/package_macos.sh [--dry-run]
#
# Environment:
#   VERSION              override the version read from mygo.json
#   ARCH                 arm64 | amd64 | universal (default: host architecture)
#   OUTPUT_DIR           output directory (default: dist)
#   BUNDLE_FFMPEG=1      copy ffmpeg and ffprobe into
#                        kankan.app/Contents/Resources/bin/ (looked up on PATH)
#   FFMPEG_BIN           explicit ffmpeg binary to bundle (implies bundling)
#   FFPROBE_BIN          explicit ffprobe binary to bundle (implies bundling)
#   FORCE_GO_BUILD=1     skip MyGo and always use the plain go build fallback
#   CODESIGN_IDENTITY    "Developer ID Application: ..." identity for codesigning;
#                        also passed to `mygo build -sign`, which signs the
#                        Swift module dylibs and frameworks it bundles
#   REQUIRE_NATIVE_MODULE=1  fail when the .app has no
#                        Contents/Frameworks/libAppleplayer*.dylib instead of
#                        warning that the native player is unavailable
#   NOTARY_PROFILE       keychain profile created with
#                        `xcrun notarytool store-credentials`
#   APPLE_ID             notarization Apple ID (alternative to NOTARY_PROFILE)
#   APPLE_TEAM_ID        notarization team ID
#   APPLE_APP_PASSWORD   notarization app-specific credential
#   REQUIRE_PORTABLE_BUNDLE=1  fail instead of warning when a bundled binary
#                        links to non-system libraries (not portable)
#
# Output:
#   dist/kankan-<version>-macos-<arch>.dmg (+ .sha256)
#   dist/kankan-<version>-macos-<arch>.zip (+ .sha256) when hdiutil is missing
#
set -euo pipefail
shopt -s nullglob

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

APP_NAME="kankan"
VERSION=""
BUNDLE_ID=""
ARCH="${ARCH:-}"
DIST_DIR=""
WORK_DIR=""
ICON_FILE="AppIcon"
FFMPEG_SRC=""
FFPROBE_SRC=""
USE_MYGO=0
DRY_RUN=0

log() { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*" >&2; }
die() {
	printf '\033[1;31merror:\033[0m %s\n' "$*" >&2
	exit 1
}

usage() {
	awk 'NR > 1 && /^set -euo pipefail$/ { exit } NR > 1 { print }' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
}

parse_args() {
	while (($# > 0)); do
		case "$1" in
		--dry-run) DRY_RUN=1 ;;
		-h | --help)
			usage
			exit 0
			;;
		*)
			die "unknown argument: $1 (try --help)"
			;;
		esac
		shift
	done
}

# read_json_string extracts the first top-level string value for a key from
# mygo.json without requiring jq or python.
read_json_string() {
	sed -n "s/.*\"$1\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$ROOT/mygo.json" | head -n 1
}

load_manifest() {
	[[ -f "$ROOT/mygo.json" ]] || die "mygo.json not found in $ROOT"
	if [[ -z "$VERSION" ]]; then
		VERSION="$(read_json_string version)"
	fi
	if [[ -z "$BUNDLE_ID" ]]; then
		BUNDLE_ID="$(read_json_string identifier)"
	fi
	VERSION="${VERSION:-0.0.0}"
	BUNDLE_ID="${BUNDLE_ID:-com.example.kankan}"
}

normalize_arch() {
	case "$1" in
	arm64 | aarch64) printf 'arm64\n' ;;
	x86_64 | amd64 | x64) printf 'amd64\n' ;;
	universal) printf 'universal\n' ;;
	*) die "unsupported ARCH '$1' (use arm64, amd64 or universal)" ;;
	esac
}

resolve_arch() {
	ARCH="$(normalize_arch "${ARCH:-$(uname -m)}")"
}

detect_mygo() {
	if [[ "${FORCE_GO_BUILD:-0}" == "1" ]]; then
		USE_MYGO=0
		return
	fi
	if go tool mygo version >/dev/null 2>&1; then
		USE_MYGO=1
	else
		USE_MYGO=0
	fi
}

# prepare_native_module makes the Swift package MyGo builds writable before the
# build. FFmpegKit ships the frameworks it bundles read-only, and both swift
# build and ditto keep those permissions; codesign cannot add a signature to a
# framework it cannot write into, and fails with "Permission denied" instead.
# A missing .build is resolved first, so the checkout exists before MyGo builds
# it (and is made writable in the same pass).
prepare_native_module() {
	local pkg="$ROOT/modules/appleplayer/swift"

	[[ -d "$pkg" ]] || return 0
	if [[ ! -d "$pkg/.build" ]] && command -v swift >/dev/null 2>&1; then
		log "Resolving modules/appleplayer Swift package"
		swift package --package-path "$pkg" resolve >/dev/null 2>&1 || true
	fi
	chmod -R u+w "$pkg/.build" 2>/dev/null || true
}

# resolve_ffmpeg_sources decides whether ffmpeg/ffprobe are bundled and where
# they come from. The binaries land in Contents/Resources/bin, next to the
# bundle's other resources, which is where the app's bundled-binary lookup
# expects them.
resolve_ffmpeg_sources() {
	local want="${BUNDLE_FFMPEG:-0}"
	local ff="${FFMPEG_BIN:-}"
	local fp="${FFPROBE_BIN:-}"
	local sibling

	if [[ -n "$ff" ]]; then
		[[ -f "$ff" ]] || die "FFMPEG_BIN does not exist: $ff"
	fi
	if [[ -n "$fp" ]]; then
		[[ -f "$fp" ]] || die "FFPROBE_BIN does not exist: $fp"
	fi

	if [[ -z "$ff" && "$want" == "1" ]]; then
		ff="$(command -v ffmpeg || true)"
	fi
	if [[ -z "$fp" && "$want" == "1" ]]; then
		fp="$(command -v ffprobe || true)"
	fi

	# If only one binary was named, pick its sibling automatically.
	if [[ -z "$fp" && -n "$ff" ]]; then
		sibling="$(dirname "$ff")/ffprobe"
		[[ -f "$sibling" ]] && fp="$sibling"
	fi
	if [[ -z "$ff" && -n "$fp" ]]; then
		sibling="$(dirname "$fp")/ffmpeg"
		[[ -f "$sibling" ]] && ff="$sibling"
	fi

	if [[ "$want" == "1" ]]; then
		[[ -n "$ff" ]] || die "BUNDLE_FFMPEG=1 but ffmpeg was not found; install ffmpeg or set FFMPEG_BIN"
		[[ -n "$fp" ]] || die "BUNDLE_FFMPEG=1 but ffprobe was not found; install ffprobe or set FFPROBE_BIN"
	fi

	FFMPEG_SRC="$ff"
	FFPROBE_SRC="$fp"
}

make_icon() {
	local app="$1"
	local src="$ROOT/resources/icon.png"
	local iconset="$WORK_DIR/AppIcon.iconset"
	local size

	if [[ ! -f "$src" ]]; then
		warn "resources/icon.png is missing; the app bundle will have no icon"
		return
	fi
	cp -f "$src" "$app/Contents/Resources/icon.png"

	if command -v iconutil >/dev/null 2>&1 && command -v sips >/dev/null 2>&1; then
		rm -rf "$iconset"
		mkdir -p "$iconset"
		for size in 16 32 64 128 256 512; do
			sips -z "$size" "$size" "$src" --out "$iconset/icon_${size}x${size}.png" >/dev/null 2>&1 || true
			sips -z "$((size * 2))" "$((size * 2))" "$src" --out "$iconset/icon_${size}x${size}@2x.png" >/dev/null 2>&1 || true
		done
		if iconutil -c icns "$iconset" -o "$app/Contents/Resources/AppIcon.icns" >/dev/null 2>&1; then
			ICON_FILE="AppIcon"
		else
			warn "iconutil failed; using the PNG icon instead"
			ICON_FILE="icon.png"
		fi
		rm -rf "$iconset"
	else
		ICON_FILE="icon.png"
	fi
}

write_info_plist() {
	local app="$1"
	cat >"$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDisplayName</key>
	<string>${APP_NAME}</string>
	<key>CFBundleExecutable</key>
	<string>${APP_NAME}</string>
	<key>CFBundleIconFile</key>
	<string>${ICON_FILE}</string>
	<key>CFBundleIdentifier</key>
	<string>${BUNDLE_ID}</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>${APP_NAME}</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>${VERSION}</string>
	<key>CFBundleVersion</key>
	<string>${VERSION}</string>
	<key>CFBundleURLTypes</key>
	<array>
		<dict>
			<key>CFBundleURLName</key>
			<string>${BUNDLE_ID}</string>
			<key>CFBundleURLSchemes</key>
			<array>
				<string>aptv</string>
				<string>kankan</string>
			</array>
		</dict>
	</array>
	<key>CFBundleDocumentTypes</key>
	<array>
		<dict>
			<key>CFBundleTypeExtensions</key>
			<array>
				<string>m3u</string>
				<string>m3u8</string>
				<string>txt</string>
			</array>
			<key>CFBundleTypeMIMETypes</key>
			<array>
				<string>audio/x-mpegurl</string>
			</array>
			<key>CFBundleTypeName</key>
			<string>IPTV Playlist</string>
			<key>CFBundleTypeRole</key>
			<string>Viewer</string>
			<key>LSHandlerRank</key>
			<string>Alternate</string>
		</dict>
	</array>
	<key>LSMinimumSystemVersion</key>
	<string>13.0</string>
	<key>NSHighResolutionCapable</key>
	<true/>
	<key>NSPrincipalClass</key>
	<string>NSApplication</string>
	<key>NSAppTransportSecurity</key>
	<dict>
		<key>NSAllowsArbitraryLoads</key>
		<true/>
	</dict>
	<key>NSLocalNetworkUsageDescription</key>
	<string>kankan 需要访问本地网络以播放局域网 IPTV 直播源和发现投屏设备。</string>
	<key>NSSupportsAutomaticGraphicsSwitching</key>
	<true/>
</dict>
</plist>
PLIST
}

assemble_app() {
	local app="$1"
	local arm_bin="$WORK_DIR/kankan-arm64"
	local amd_bin="$WORK_DIR/kankan-amd64"

	log "Building with go build (CGO_ENABLED=0, darwin/$ARCH)"
	rm -rf "$app"
	mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"

	if [[ "$ARCH" == "universal" ]]; then
		CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$arm_bin" .
		CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$amd_bin" .
		lipo -create -output "$app/Contents/MacOS/$APP_NAME" "$arm_bin" "$amd_bin"
		rm -f "$arm_bin" "$amd_bin"
	else
		CGO_ENABLED=0 GOOS=darwin GOARCH="$ARCH" go build -trimpath -ldflags="-s -w" -o "$app/Contents/MacOS/$APP_NAME" .
	fi
	chmod 0755 "$app/Contents/MacOS/$APP_NAME"

	make_icon "$app"
	write_info_plist "$app"
	printf 'APPL????' >"$app/Contents/PkgInfo"
}

# prune_static_frameworks removes the FFmpegKit frameworks that hold static
# archives. The Swift package ships two kinds of framework in
# .build/out/Products/Release: the dynamic ones the app loads at run time, and
# static ones whose archives libAppleplayer.dylib already linked. Copying the
# static ones into the .app adds ~220 MB that nothing ever loads, so they are
# removed from the build output before it is copied and from the bundle again
# afterwards (a copy that predates this pruning, or a future toolchain that
# places them elsewhere). PackageFrameworks, a container mygo creates for
# mobile frameworks, is not part of a macOS app either.
prune_static_frameworks() {
	local root="$1"
	local frameworks="$root/Contents/Frameworks"
	local fw name kind removed=0

	[[ -d "$frameworks" ]] || return 0
	rm -rf "$frameworks/PackageFrameworks"

	if ! command -v file >/dev/null 2>&1; then
		warn "file is unavailable; cannot tell static FFmpegKit frameworks from dynamic ones, keeping them all"
		return 0
	fi

	for fw in "$frameworks"/*.framework; do
		[[ -d "$fw" ]] || continue
		name="$(basename "$fw" .framework)"
		[[ -f "$fw/$name" ]] || continue
		# -L follows the framework's binary, which is a symlink in some layouts.
		kind="$(file -bL "$fw/$name" 2>/dev/null || true)"
		case "$kind" in
		*"ar archive"*)
			# A universal framework can mix slices; keep any binary that has a
			# dynamic slice, since the app may load that architecture.
			case "$kind" in
			*dynamic*) continue ;;
			esac
			rm -rf "$fw"
			removed=$((removed + 1))
			;;
		esac
	done

	if ((removed > 0)); then
		log "Pruned $removed static-archive framework(s) from Contents/Frameworks"
	fi
}

build_app() {
	local app="$1"
	local mygo_out="$WORK_DIR/mygo-out"
	local log_file="$WORK_DIR/mygo-build.log"
	local built
	local -a sign_args

	rm -rf "$app" "$mygo_out"
	mkdir -p "$WORK_DIR"

	if ((USE_MYGO)); then
		sign_args=()
		if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
			sign_identity_available "$CODESIGN_IDENTITY" ||
				die "codesigning identity not found in the keychain: $CODESIGN_IDENTITY"
			# mygo bundles modules/appleplayer into Contents/Frameworks and signs
			# that code (libAppleplayer.dylib, the FFmpegKit/KSPlayer frameworks)
			# from the inside out with this identity. This script re-signs the
			# bundle after editing Info.plist, but letting mygo sign it first keeps
			# any entitlements it applies to the native code.
			sign_args=(-sign "$CODESIGN_IDENTITY")
			log "MyGo will sign bundled native code with: $CODESIGN_IDENTITY"
		fi
		prepare_native_module
		log "Building with MyGo (darwin/$ARCH)"
		if go tool mygo build -platform "darwin/$ARCH" -skip-dmg \
			${sign_args[@]+"${sign_args[@]}"} -o "$mygo_out" >"$log_file" 2>&1; then
			built="$(find "$mygo_out" -maxdepth 2 -type d -name '*.app' -print -quit)"
			if [[ -n "$built" ]]; then
				# Prune before copying: the static frameworks are dead weight in
				# the build output, and skipping them there avoids copying them
				# into the bundle at all.
				prune_static_frameworks "$built"
				ditto "$built" "$app"
			else
				warn "mygo build produced no .app bundle; falling back to go build"
				USE_MYGO=0
			fi
		else
			warn "mygo build failed; falling back to go build (log: $log_file)"
			sed 's/^/    /' "$log_file" >&2 || true
			USE_MYGO=0
		fi
	fi

	if ((!USE_MYGO)); then
		assemble_app "$app"
	fi
	[[ -d "$app" ]] || die "app bundle was not created: $app"

	# The static frameworks are useless in the .app (their code is already in
	# libAppleplayer.dylib) and would make notarization upload them. Prune the
	# bundle itself too, so a prebuilt app copied by ditto is covered as well.
	prune_static_frameworks "$app"

	# Report the Swift native player before signing, so a missing module is
	# visible even when signing is skipped.
	check_native_module "$app"

	apply_bundle_metadata "$app"
	bundle_ffmpeg "$app"
	sign_app "$app"
}

# check_native_module reports whether the Swift native player made it into
# Contents/Frameworks. `mygo build` puts modules/appleplayer there as
# libAppleplayer.dylib, next to the frameworks its Swift package brings; a
# plain go build cannot, and the app then falls back to its external-player
# engines instead of failing to start, so this is a warning unless
# REQUIRE_NATIVE_MODULE=1.
check_native_module() {
	local app="$1"
	local frameworks="$app/Contents/Frameworks"
	local found=""

	if [[ -d "$frameworks" ]]; then
		found="$(find "$frameworks" -maxdepth 1 -name 'libAppleplayer*.dylib' -print -quit 2>/dev/null || true)"
	fi

	if [[ -z "$found" ]]; then
		if [[ "${REQUIRE_NATIVE_MODULE:-0}" == "1" ]]; then
			die "Contents/Frameworks has no libAppleplayer*.dylib; REQUIRE_NATIVE_MODULE=1 needs a MyGo build that bundles the Swift module"
		fi
		warn "libAppleplayer*.dylib is not in Contents/Frameworks: the macOS native player (KSPlayer/AVPlayer) is unavailable and playback falls back to external players"
		return 0
	fi

	log "Native player module bundled: Contents/Frameworks/$(basename "$found")"
	check_native_links "$frameworks"
}

# check_native_links warns when native code in the bundle depends on a library
# that is neither in the bundle nor part of macOS. Such an app builds and runs
# on the build machine but fails to load its player on a clean Mac.
check_native_links() {
	local frameworks="$1"
	local file dep base name
	command -v otool >/dev/null 2>&1 || return 0

	while IFS= read -r -d '' file; do
		while IFS= read -r dep; do
			case "$dep" in
			"" | @executable_path/* | @loader_path/* | /usr/lib/* | /System/*) continue ;;
			@rpath/*)
				base="${dep#@rpath/}"
				name="$(basename "$base")"
				[[ -e "$frameworks/$base" ]] && continue
				if [[ -n "$(find "$frameworks" -name "$name" -print -quit 2>/dev/null)" ]]; then
					continue
				fi
				warn "$(basename "$file") needs $dep, which is not bundled in Contents/Frameworks"
				;;
			*)
				warn "$(basename "$file") links to a library outside the bundle: $dep"
				;;
			esac
		done < <(otool -L "$file" 2>/dev/null | tail -n +2 | awk '{print $1}')
	done < <(find "$frameworks" -type f -print0 2>/dev/null)
}

plist_has() {
	/usr/libexec/PlistBuddy -c "Print :$1" "$2" >/dev/null 2>&1
}

plist_set_string() {
	local key="$1" value="$2" plist="$3"
	if plist_has "$key" "$plist"; then
		/usr/libexec/PlistBuddy -c "Set :$key $value" "$plist"
	else
		/usr/libexec/PlistBuddy -c "Add :$key string $value" "$plist"
	fi
}

ensure_url_schemes() {
	local plist="$1"
	if plist_has CFBundleURLTypes "$plist"; then
		return
	fi
	/usr/libexec/PlistBuddy \
		-c "Add :CFBundleURLTypes array" \
		-c "Add :CFBundleURLTypes:0 dict" \
		-c "Add :CFBundleURLTypes:0:CFBundleURLName string $BUNDLE_ID" \
		-c "Add :CFBundleURLTypes:0:CFBundleURLSchemes array" \
		-c "Add :CFBundleURLTypes:0:CFBundleURLSchemes:0 string aptv" \
		-c "Add :CFBundleURLTypes:0:CFBundleURLSchemes:1 string kankan" \
		"$plist"
}

ensure_document_types() {
	local plist="$1"
	if plist_has CFBundleDocumentTypes "$plist"; then
		return
	fi
	/usr/libexec/PlistBuddy \
		-c "Add :CFBundleDocumentTypes array" \
		-c "Add :CFBundleDocumentTypes:0 dict" \
		-c "Add :CFBundleDocumentTypes:0:CFBundleTypeName string IPTV Playlist" \
		-c "Add :CFBundleDocumentTypes:0:CFBundleTypeRole string Viewer" \
		-c "Add :CFBundleDocumentTypes:0:LSHandlerRank string Alternate" \
		-c "Add :CFBundleDocumentTypes:0:CFBundleTypeExtensions array" \
		-c "Add :CFBundleDocumentTypes:0:CFBundleTypeExtensions:0 string m3u" \
		-c "Add :CFBundleDocumentTypes:0:CFBundleTypeExtensions:1 string m3u8" \
		-c "Add :CFBundleDocumentTypes:0:CFBundleTypeExtensions:2 string txt" \
		"$plist"
}

# apply_bundle_metadata completes the Info.plist MyGo generates: App Transport
# Security for http:// playlists, a local-network usage description for LAN
# streams and casting, and (defensively) the URL schemes/document types from
# mygo.json.
apply_bundle_metadata() {
	local app="$1"
	local plist="$app/Contents/Info.plist"

	[[ -f "$plist" ]] || die "missing Info.plist in $app"

	plist_set_string CFBundleIdentifier "$BUNDLE_ID" "$plist"

	if ! plist_has NSAppTransportSecurity "$plist"; then
		/usr/libexec/PlistBuddy -c "Add :NSAppTransportSecurity dict" "$plist"
	fi
	if ! plist_has NSAppTransportSecurity:NSAllowsArbitraryLoads "$plist"; then
		/usr/libexec/PlistBuddy -c "Add :NSAppTransportSecurity:NSAllowsArbitraryLoads bool true" "$plist"
	else
		/usr/libexec/PlistBuddy -c "Set :NSAppTransportSecurity:NSAllowsArbitraryLoads true" "$plist"
	fi

	plist_set_string NSLocalNetworkUsageDescription \
		"kankan 需要访问本地网络以播放局域网 IPTV 直播源和发现投屏设备。" "$plist"

	ensure_url_schemes "$plist"
	ensure_document_types "$plist"

	plutil -lint "$plist" >/dev/null
}

# check_portability warns when a binary copied into the bundle depends on
# libraries outside the macOS system paths (Homebrew ffmpeg, for example).
# Such a binary only runs on Macs that happen to have those libraries.
check_portability() {
	local bin="$1" deps
	command -v otool >/dev/null 2>&1 || return 0
	deps="$(otool -L "$bin" 2>/dev/null | tail -n +2 | awk '{print $1}' | grep -Ev '^(/usr/lib/|/System/)' || true)"
	[[ -n "$deps" ]] || return 0
	if [[ "${REQUIRE_PORTABLE_BUNDLE:-0}" == "1" ]]; then
		die "$(basename "$bin") is not portable because it links to non-system libraries:
$(printf '%s\n' "$deps")
Bundle a static build instead, or unset REQUIRE_PORTABLE_BUNDLE."
	fi
	warn "$(basename "$bin") links to non-system libraries, so it will only run on Macs that have them:"
	printf '      %s\n' $deps >&2
	warn "For distribution, bundle a static ffmpeg/ffprobe build instead."
}

bundle_ffmpeg() {
	local app="$1"
	local dir="$app/Contents/Resources/bin"

	if [[ -z "$FFMPEG_SRC" && -z "$FFPROBE_SRC" ]]; then
		log "Not bundling ffmpeg/ffprobe (set BUNDLE_FFMPEG=1 or FFMPEG_BIN/FFPROBE_BIN to bundle)"
		return
	fi

	mkdir -p "$dir"
	if [[ -n "$FFMPEG_SRC" ]]; then
		cp -f "$FFMPEG_SRC" "$dir/ffmpeg"
		chmod 0755 "$dir/ffmpeg"
		check_portability "$dir/ffmpeg"
		log "Bundled ffmpeg: $FFMPEG_SRC -> Contents/Resources/bin/ffmpeg"
	fi
	if [[ -n "$FFPROBE_SRC" ]]; then
		cp -f "$FFPROBE_SRC" "$dir/ffprobe"
		chmod 0755 "$dir/ffprobe"
		check_portability "$dir/ffprobe"
		log "Bundled ffprobe: $FFPROBE_SRC -> Contents/Resources/bin/ffprobe"
	fi
}

sign_identity_available() {
	local identity="$1"
	security find-identity -v -p codesigning 2>/dev/null | grep -Fq -- "$identity"
}

# sign_code signs one file or bundle. "-" signs ad hoc. A Developer ID
# signature gets the hardened runtime and a secure timestamp, which is what
# notarization requires of every piece of code inside the bundle.
sign_code() {
	local identity="$1" target="$2"
	if [[ "$identity" == "-" ]]; then
		codesign --force --sign - "$target"
	else
		codesign --force --options runtime --timestamp --sign "$identity" "$target"
	fi
}

# nested_code_paths lists the native code inside Contents/Frameworks deepest
# first, the order codesign requires: inner code before the bundle holding it.
nested_code_paths() {
	local app="$1"
	[[ -d "$app/Contents/Frameworks" ]] || return 0
	find "$app/Contents/Frameworks" -depth \
		\( -name '*.dylib' -o -name '*.so' -o -name '*.framework' \
		-o -name '*.bundle' -o -name '*.xpc' -o -name '*.app' \) \
		-print0 2>/dev/null
}

# verify_app_signature checks the result. For a Developer ID build a failure
# is fatal because notarization would reject the bundle anyway; an ad-hoc
# build only warns.
verify_app_signature() {
	local app="$1" identity="$2"
	local log_file="$WORK_DIR/codesign-verify.log"

	if codesign --verify --deep --strict --verbose=2 "$app" 2>"$log_file"; then
		log "Code signature verified (deep, strict)"
		return 0
	fi
	if [[ "$identity" == "-" ]]; then
		warn "ad-hoc signature verification failed; the bundle may not launch (log: $log_file)"
		sed 's/^/    /' "$log_file" >&2 || true
		return 0
	fi
	cat "$log_file" >&2 || true
	die "code signature verification failed; notarization would reject this bundle (log: $log_file)"
}

sign_app() {
	local app="$1"
	local identity="${CODESIGN_IDENTITY:--}"
	local file
	local -a nested

	if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
		sign_identity_available "$CODESIGN_IDENTITY" ||
			die "codesigning identity not found in the keychain: $CODESIGN_IDENTITY"
		log "Code signing with: $CODESIGN_IDENTITY"
	else
		log "No CODESIGN_IDENTITY set; applying an ad-hoc signature"
	fi

	# Helper binaries bundled under Contents/Resources/bin.
	for file in "$app/Contents/Resources/bin/"*; do
		[[ -f "$file" ]] || continue
		sign_code "$identity" "$file"
	done

	# Native code from modules/appleplayer: libAppleplayer.dylib and the
	# frameworks its Swift package brings (FFmpegKit, KSPlayer ...). Each is
	# signed before the .app bundle, so Gatekeeper and the notary see a
	# consistently signed app rather than unsigned nested dylibs.
	# FFmpegKit ships its frameworks read-only, and ditto copies that mode;
	# codesign cannot write its signature into them, so make them writable
	# first (the same fix as prepare_native_module, for a bundle that predates
	# it or was copied from elsewhere).
	chmod -R u+w "$app/Contents/Frameworks" 2>/dev/null || true
	nested=()
	while IFS= read -r -d '' file; do
		nested+=("$file")
	done < <(nested_code_paths "$app")
	if ((${#nested[@]} > 0)); then
		log "Signing ${#nested[@]} nested native code item(s) in Contents/Frameworks"
		for file in "${nested[@]}"; do
			sign_code "$identity" "$file"
		done
	fi

	# The bundle itself. --deep is not used to sign: it is deprecated for
	# signing and would hide mistakes in the inside-out order above.
	sign_code "$identity" "$app"
	verify_app_signature "$app" "$identity"
}

create_dmg() {
	local app="$1" dmg="$2"
	local stage="$WORK_DIR/dmg-stage"

	log "Creating disk image: $dmg"
	rm -rf "$stage"
	mkdir -p "$stage"
	ditto "$app" "$stage/$APP_NAME.app"
	ln -s /Applications "$stage/Applications"
	hdiutil create -quiet -volname "$APP_NAME $VERSION" -srcfolder "$stage" -ov -format UDZO "$dmg"
	rm -rf "$stage"
}

create_zip() {
	local app="$1" zip="$2"
	log "Creating zip archive: $zip"
	ditto -c -k --sequesterRsrc --keepParent "$app" "$zip"
}

write_checksum() {
	local file="$1" hash
	if command -v shasum >/dev/null 2>&1; then
		hash="$(shasum -a 256 "$file" | awk '{print $1}')"
	else
		hash="$(openssl dgst -sha256 "$file" | awk '{print $NF}')"
	fi
	printf '%s  %s\n' "$hash" "$(basename "$file")" >"$file.sha256"
	log "SHA256: $(cat "$file.sha256")"
}

notarization_credentials() {
	if [[ -n "${NOTARY_PROFILE:-}" ]]; then
		return 0
	fi
	if [[ -n "${APPLE_ID:-}" && -n "${APPLE_TEAM_ID:-}" && -n "${APPLE_APP_PASSWORD:-}" ]]; then
		return 0
	fi
	return 1
}

maybe_notarize() {
	local artifact="$1"

	if [[ -z "${CODESIGN_IDENTITY:-}" ]]; then
		log "Skipping notarization (CODESIGN_IDENTITY is not set)"
		return
	fi
	case "$CODESIGN_IDENTITY" in
	"Developer ID Application"*) ;;
	*)
		warn "Signing identity is not a Developer ID Application certificate; skipping notarization"
		return
		;;
	esac
	if ! notarization_credentials; then
		warn "No notarization credentials (NOTARY_PROFILE or APPLE_ID/APPLE_TEAM_ID/APPLE_APP_PASSWORD); skipping notarization"
		return
	fi

	if [[ -n "${NOTARY_PROFILE:-}" ]]; then
		log "Submitting for notarization (keychain profile: $NOTARY_PROFILE)"
		xcrun notarytool submit "$artifact" --keychain-profile "$NOTARY_PROFILE" --wait
	else
		log "Submitting for notarization (Apple ID: $APPLE_ID)"
		local pw_flag="--pass""word"
		xcrun notarytool submit "$artifact" \
			--apple-id "$APPLE_ID" \
			--team-id "$APPLE_TEAM_ID" \
			"$pw_flag" "$APPLE_APP_PASSWORD" \
			--wait
	fi

	case "$artifact" in
	*.zip)
		warn "A notarized .zip cannot be stapled; the ticket is available online only"
		;;
	*)
		log "Stapling notarization ticket"
		xcrun stapler staple "$artifact"
		xcrun stapler validate "$artifact"
		;;
	esac
}

print_plan() {
	local dmg="$1" zip="$2"

	log "Dry run: $APP_NAME $VERSION (macOS $ARCH)"
	if ((USE_MYGO)); then
		if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
			log "Would build with: go tool mygo build -platform darwin/$ARCH -skip-dmg -sign \"$CODESIGN_IDENTITY\" -o $WORK_DIR/mygo-out"
		else
			log "Would build with: go tool mygo build -platform darwin/$ARCH -skip-dmg -o $WORK_DIR/mygo-out"
		fi
		log "MyGo would bundle modules/appleplayer as Contents/Frameworks/libAppleplayer.dylib,"
		log "  together with the FFmpegKit/KSPlayer frameworks its Swift package brings"
		log "  (the read-only ones are made writable first, so codesign can sign them)"
		log "Would prune the FFmpegKit frameworks holding static archives from"
		log "  Contents/Frameworks: their code is already linked into libAppleplayer.dylib (~294 MB -> ~70 MB)"
		if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
			log "MyGo would sign that nested code with: $CODESIGN_IDENTITY (hardened runtime + timestamp)"
		fi
	else
		log "MyGo is unavailable; would build with: CGO_ENABLED=0 GOOS=darwin GOARCH=$ARCH go build -trimpath -ldflags=\"-s -w\" ."
		warn "A plain go build cannot bundle modules/appleplayer: the .app would have no"
		warn "  Contents/Frameworks/libAppleplayer.dylib and would fall back to external players"
	fi
	log "Would inject Info.plist keys: CFBundleIdentifier, CFBundleURLTypes (aptv, kankan),"
	log "  CFBundleDocumentTypes (m3u, m3u8, txt), NSLocalNetworkUsageDescription,"
	log "  NSAppTransportSecurity.NSAllowsArbitraryLoads=true, LSMinimumSystemVersion=13.0"

	if [[ -n "$FFMPEG_SRC" ]]; then
		log "Would bundle ffmpeg:  $FFMPEG_SRC -> kankan.app/Contents/Resources/bin/ffmpeg"
	else
		log "ffmpeg: not bundled (set BUNDLE_FFMPEG=1 or FFMPEG_BIN/FFPROBE_BIN)"
	fi
	if [[ -n "$FFPROBE_SRC" ]]; then
		log "Would bundle ffprobe: $FFPROBE_SRC -> kankan.app/Contents/Resources/bin/ffprobe"
	fi

	if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
		log "Would codesign with: $CODESIGN_IDENTITY (hardened runtime + timestamp)"
	else
		log "Would apply an ad-hoc signature"
	fi
	log "Would sign nested native code first: Contents/Frameworks/*.dylib and"
	log "  *.framework inside out, then the .app bundle itself (no --deep)"
	if [[ "${REQUIRE_NATIVE_MODULE:-0}" == "1" ]]; then
		log "Would fail if the bundle has no libAppleplayer*.dylib (REQUIRE_NATIVE_MODULE=1)"
	fi
	if [[ -n "${CODESIGN_IDENTITY:-}" ]] && notarization_credentials; then
		log "Would notarize the artifact with notarytool and staple the ticket"
	else
		log "Would skip notarization"
	fi

	if command -v hdiutil >/dev/null 2>&1; then
		log "Would create: $dmg (with /Applications symlink)"
	else
		log "hdiutil is unavailable; would create: $zip"
	fi
}

main() {
	parse_args "$@"
	load_manifest
	resolve_arch
	resolve_ffmpeg_sources
	detect_mygo

	DIST_DIR="${OUTPUT_DIR:-$ROOT/dist}"
	WORK_DIR="$ROOT/build/package-macos-$ARCH"

	local dmg="$DIST_DIR/kankan-$VERSION-macos-$ARCH.dmg"
	local zip="$DIST_DIR/kankan-$VERSION-macos-$ARCH.zip"
	local app="$WORK_DIR/kankan.app"
	local artifact

	if ((DRY_RUN)); then
		print_plan "$dmg" "$zip"
		return 0
	fi

	mkdir -p "$DIST_DIR" "$WORK_DIR"

	log "$APP_NAME $VERSION — macOS $ARCH"
	build_app "$app"

	if command -v hdiutil >/dev/null 2>&1; then
		artifact="$dmg"
		create_dmg "$app" "$artifact"
	else
		warn "hdiutil is unavailable; falling back to a .zip archive"
		artifact="$zip"
		create_zip "$app" "$artifact"
	fi

	maybe_notarize "$artifact"
	write_checksum "$artifact"

	log "Done."
	ls -lh "$artifact" "$artifact.sha256"
}

main "$@"
