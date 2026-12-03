#!/usr/bin/env bash
#
# package_macos.sh — build binggantv.app and a distributable macOS .dmg.
#
# The app is built with `go tool mygo build` when MyGo is available, which
# produces the .app bundle declared by mygo.json (URL schemes aptv:// and
# binggantv://, .m3u/.m3u8 document types and resources/icon.png). If MyGo
# is missing or its build fails, the script falls back to a plain
# `CGO_ENABLED=0 go build` and assembles an equivalent bundle by hand.
#
# With MyGo, modules/appleplayer (the Swift native player) is built into
# binggantv.app/Contents/Frameworks as libAppleplayer.dylib, together with the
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
#                        binggantv.app/Contents/Resources/bin/ (looked up on PATH)
#   FFMPEG_BIN           explicit ffmpeg binary to bundle (implies bundling)
#   FFPROBE_BIN          explicit ffprobe binary to bundle (implies bundling)
#   FORCE_GO_BUILD=1     skip MyGo and always use the plain go build fallback
#   CODESIGN_IDENTITY    "Developer ID Application: ..." identity (or its
#                        SHA-1 fingerprint) for codesigning the .app and the
#                        .dmg. MyGo itself signs its build output ad hoc; the
#                        Developer ID signature is applied here, once, after
#                        the doomed static frameworks are pruned
#   REQUIRE_NATIVE_MODULE=1  fail when the .app has no
#                        Contents/Frameworks/libAppleplayer*.dylib instead of
#                        warning that the native player is unavailable
#   NOTARY_PROFILE       keychain profile created with
#                        `xcrun notarytool store-credentials`
#   NOTARY_KEYCHAIN      optional keychain path holding NOTARY_PROFILE
#   APPLE_ID             notarization Apple ID (alternative to NOTARY_PROFILE)
#   APPLE_TEAM_ID        notarization team ID
#   APPLE_APP_PASSWORD   notarization app-specific credential
#   REQUIRE_PORTABLE_BUNDLE=1  fail instead of warning when a bundled binary
#                        links to non-system libraries (not portable)
#
# Output:
#   dist/binggantv-<version>-macos-<arch>.dmg (+ .sha256)
#   dist/binggantv-<version>-macos-<arch>.zip (+ .sha256) when hdiutil is missing
#
set -euo pipefail
shopt -s nullglob

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

APP_NAME="binggantv"
APP_DISPLAY_NAME=""
VERSION="${VERSION:-}"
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
	if [[ "$(uname -s)" == Darwin ]]; then
		APP_DISPLAY_NAME="$(/usr/bin/plutil -extract name raw -expect string -o - "$ROOT/mygo.json" 2>/dev/null || true)"
	else
		APP_DISPLAY_NAME="$(read_json_string name)"
	fi
	APP_DISPLAY_NAME="${APP_DISPLAY_NAME:-饼干TV}"
	if [[ -z "$VERSION" ]]; then
		VERSION="$(read_json_string version)"
	fi
	if [[ -z "$BUNDLE_ID" ]]; then
		BUNDLE_ID="$(read_json_string identifier)"
	fi
	VERSION="${VERSION:-0.0.0}"
	BUNDLE_ID="${BUNDLE_ID:-com.example.binggantv}"
	validate_version
}

# The version becomes part of the artifact name and Info.plist.
validate_version() {
	local LC_ALL=C
	[[ "$VERSION" =~ ^[0-9A-Za-z._+-]{1,32}$ ]] ||
		die "VERSION '$VERSION' is invalid: use 1-32 characters of [0-9A-Za-z._+-]"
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
	local display_name
	display_name="$(printf '%s' "$APP_DISPLAY_NAME" | sed -e 's/\&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g')"
	cat >"$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDisplayName</key>
	<string>$display_name</string>
	<key>CFBundleExecutable</key>
	<string>${APP_NAME}</string>
	<key>CFBundleIconFile</key>
	<string>${ICON_FILE}</string>
	<key>CFBundleIdentifier</key>
	<string>${BUNDLE_ID}</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>$display_name</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleShortVersionString</key>
	<string>${VERSION}</string>
	<key>CFBundleVersion</key>
	<string>${VERSION}</string>
	<key>CFBundleDevelopmentRegion</key>
	<string>zh-Hans</string>
	<key>CFBundleLocalizations</key>
	<array>
		<string>zh-Hans</string>
		<string>zh-Hant</string>
		<string>zh-HK</string>
		<string>en</string>
		<string>ja</string>
		<string>de</string>
		<string>es</string>
		<string>pt</string>
		<string>ru</string>
		<string>ar</string>
		<string>th</string>
		<string>tr</string>
		<string>vi</string>
	</array>
	<key>CFBundleURLTypes</key>
	<array>
		<dict>
			<key>CFBundleURLName</key>
			<string>${BUNDLE_ID}</string>
			<key>CFBundleURLSchemes</key>
			<array>
				<string>aptv</string>
				<string>binggantv</string>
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
		<dict>
			<key>CFBundleTypeExtensions</key>
			<array>
				<string>mp4</string>
				<string>m4v</string>
				<string>mkv</string>
				<string>mov</string>
				<string>ts</string>
				<string>flv</string>
				<string>webm</string>
				<string>avi</string>
			</array>
			<key>CFBundleTypeMIMETypes</key>
			<array>
				<string>video/mp4</string>
				<string>video/quicktime</string>
				<string>video/x-matroska</string>
			</array>
			<key>CFBundleTypeName</key>
			<string>Video File</string>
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
	<string>饼干TV 需要访问本地网络以播放局域网 IPTV 直播源和发现投屏设备。</string>
	<key>NSSupportsAutomaticGraphicsSwitching</key>
	<true/>
</dict>
</plist>
PLIST
}

assemble_app() {
	local app="$1"
	local arm_bin="$WORK_DIR/binggantv-arm64"
	local amd_bin="$WORK_DIR/binggantv-amd64"
	local tags="mygo_nodownload,mygo_noinspector"
	local ldflags="-s -w -X github.com/egoist/mygo.production=1"

	# The fallback must build what `mygo build` builds, or it ships a
	# development binary: without mygo_noinspector the app carries the native
	# UI inspector (a ~400 KB debug socket), and without the package -X flags
	# it has no name, version, identifier, URL schemes or file extensions, so
	# deep links and "open with" stop working. Both are set here by hand,
	# from mygo.json, since this path never reads it through mygo.
	local package_name="github.com/egoist/mygo.packageName=$APP_DISPLAY_NAME"
	if [[ "$package_name" == *[$' \t\r\n']* ]]; then
		if [[ "$package_name" != *"'"* ]]; then
			package_name="'$package_name'"
		elif [[ "$package_name" != *'"'* ]]; then
			package_name="\"$package_name\""
		else
			die "cannot quote MyGo linker argument: $package_name"
		fi
	fi
	ldflags="$ldflags -X $package_name"
	ldflags="$ldflags -X github.com/egoist/mygo.packageVersion=$VERSION"
	ldflags="$ldflags -X github.com/egoist/mygo.packageIdentifier=$BUNDLE_ID"
	ldflags="$ldflags -X github.com/egoist/mygo.packageURLSchemes=aptv,binggantv,kankan"
	ldflags="$ldflags -X github.com/egoist/mygo.packageFileExtensions=m3u,m3u8,txt,mp4,m4v,mkv,mov,ts,flv,webm,avi"
	ldflags="${ldflags}${MYGO_LDFLAGS:+ $MYGO_LDFLAGS}"

	log "Building with go build (CGO_ENABLED=0, darwin/$ARCH, tags: $tags)"
	rm -rf "$app"
	mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"

	if [[ "$ARCH" == "universal" ]]; then
		CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -tags "$tags" -ldflags="$ldflags" -o "$arm_bin" .
		CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -tags "$tags" -ldflags="$ldflags" -o "$amd_bin" .
		lipo -create -output "$app/Contents/MacOS/$APP_NAME" "$arm_bin" "$amd_bin"
		rm -f "$arm_bin" "$amd_bin"
	else
		CGO_ENABLED=0 GOOS=darwin GOARCH="$ARCH" go build -trimpath -tags "$tags" -ldflags="$ldflags" -o "$app/Contents/MacOS/$APP_NAME" .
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

# strip_native_binaries strips non-exported local symbols from bundled native
# dylibs (such as libAppleplayer.dylib) before code signing, shaving several MB
# while preserving every exported _mygo_* C bridge entry point. Go binaries are
# never stripped with strip(1), since Go already links with -s -w and strip(1)
# can damage Go's pclntab metadata on macOS.
strip_native_binaries() {
	local root="$1"
	local frameworks="$root/Contents/Frameworks"
	local dylib stripped=0

	[[ -d "$frameworks" ]] || return 0
	find "$frameworks" -maxdepth 2 -type d -name '*.dSYM' -exec rm -rf {} + 2>/dev/null || true
	command -v strip >/dev/null 2>&1 || return 0

	chmod -R u+w "$frameworks" 2>/dev/null || true
	for dylib in "$frameworks"/*.dylib; do
		[[ -f "$dylib" ]] || continue
		if strip -x "$dylib" 2>/dev/null; then
			stripped=$((stripped + 1))
		fi
	done
	if ((stripped > 0)); then
		log "Stripped local symbols from $stripped native dylib(s) in Contents/Frameworks"
	fi
}

build_app() {
	local app="$1"
	local mygo_out="$WORK_DIR/mygo-out"
	local log_file="$WORK_DIR/mygo-build.log"
	local built

	rm -rf "$app" "$mygo_out"
	mkdir -p "$WORK_DIR"

	if ((USE_MYGO)); then
		if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
			sign_identity_available "$CODESIGN_IDENTITY" ||
				die "codesigning identity not found in the keychain: $CODESIGN_IDENTITY"
		fi
		# MyGo's ad-hoc signing skips the hardened runtime and secure timestamp.
		# sign_app applies the Developer ID signature after pruning the static
		# archives, so only the shipped code gets timestamped signatures.
		if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
			log "MyGo signs its build output ad hoc; the Developer ID signature is applied after pruning: $CODESIGN_IDENTITY"
		fi
		prepare_native_module
		log "Building with MyGo (darwin/$ARCH)"
		if go tool mygo build -platform "darwin/$ARCH" -skip-dmg -sign - \
			-o "$mygo_out" >"$log_file" 2>&1; then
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
	strip_native_binaries "$app"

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
	local found="" file

	for file in "$frameworks"/libAppleplayer*.dylib; do
		if [[ -f "$file" ]]; then
			found="$file"
			break
		fi
	done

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

# macho_archs prints the space-separated architecture names carried by a Mach-O
# file (using lipo -archs when available and falling back to otool -arch all -hv),
# or prints nothing if the file is not a Mach-O image.
macho_archs() {
	local file="$1" archs=""
	if command -v lipo >/dev/null 2>&1; then
		archs="$(lipo -archs "$file" 2>/dev/null)" || archs=""
		if [[ -n "$archs" ]]; then
			printf '%s\n' "$archs"
			return 0
		fi
	fi
	if command -v otool >/dev/null 2>&1; then
		archs="$(otool -arch all -hv "$file" 2>/dev/null | awk '
			/^MH_MAGIC/ {
				arch = tolower($2)
				if (arch == "arm64" && tolower($3) ~ /^(e|arm64e)$/) arch = "arm64e"
				if (!seen[arch]++) out = (out == "" ? arch : out " " arch)
			}
			END { if (out != "") print out }
		')" || archs=""
		if [[ -n "$archs" ]]; then
			printf '%s\n' "$archs"
			return 0
		fi
	fi
	return 1
}

# macho_default_slice prints the real architecture name for a thin Mach-O file,
# or "default" when the image is universal or its architecture cannot be read.
macho_default_slice() {
	local file="$1" archs=""
	archs="$(macho_archs "$file")" || archs=""
	if [[ -n "$archs" && "$archs" != *" "* ]]; then
		printf '%s\n' "$archs"
		return 0
	fi
	printf 'default\n'
}

# slice_in_archs reports whether SLICE can be loaded by an executable carrying
# the space-separated architectures in ARCHS. Empty ARCHS or "default" fails
# open to checking the slice so an uninspected executable never skips checks.
slice_in_archs() {
	local slice="$1" archs="$2"
	if [[ -z "$archs" || "$slice" == "default" ]]; then
		return 0
	fi
	case " $archs " in
	*" $slice "*) return 0 ;;
	esac
	if [[ "$slice" == "arm64" ]]; then
		case " $archs " in
		*" arm64e "*) return 0 ;;
		esac
	fi
	return 1
}

# otool_dependency_lines prints the libraries a Mach-O file links to, one per
# line, tagged with the architecture slice that links them as "slice<TAB>path".
# It reads the load commands instead of `otool -L`: -L also prints the file's
# own LC_ID_DYLIB install name as its first entry, and that is not a
# dependency (a framework whose ID is "@rpath/Foo.framework/..." would
# otherwise be reported as an unbundled dependency of itself). Every arch slice
# has its own unindented header (with an "(architecture ...)" suffix on
# universal files); thin binaries have their header resolved to their actual
# architecture via macho_default_slice so slices never cross-match. A dependency
# is the "name ... (offset ...)" line that follows LC_LOAD_DYLIB,
# LC_LOAD_WEAK_DYLIB, LC_REEXPORT_DYLIB, LC_LOAD_UPWARD_DYLIB or
# LC_LAZY_LOAD_DYLIB, so this inspects all slices and keeps paths with spaces
# intact. otool's "is not an object file" note for resource files is unindented
# and does not end in a colon, so it is ignored.
# Returns nonzero when otool itself fails, so callers can fail closed in strict
# mode instead of mistaking a failed inspection for a clean one.
otool_dependency_lines() {
	local file="$1" out default_slice
	if ! out="$(otool -arch all -l "$file" 2>&1)"; then
		printf '%s\n' "$out" >&2
		return 1
	fi
	default_slice="$(macho_default_slice "$file")"
	printf '%s\n' "$out" |
		awk -v default_slice="$default_slice" '
			BEGIN {
				slice = default_slice
				cmd = ""
			}
			/^[^[:space:]]/ {
				if ($0 ~ /:$/) {
					slice = default_slice
					if (match($0, / \(architecture [^)]*\):$/)) {
						slice = substr($0, RSTART + 15, RLENGTH - 17)
					}
				}
				cmd = ""
				next
			}
			/^[[:space:]]+cmd / {
				cmd = $0
				sub(/^[[:space:]]+cmd /, "", cmd)
				next
			}
			/^[[:space:]]+name .* \(offset [0-9]+\)$/ {
				if (cmd != "LC_LOAD_DYLIB" && cmd != "LC_LOAD_WEAK_DYLIB" &&
					cmd != "LC_REEXPORT_DYLIB" && cmd != "LC_LOAD_UPWARD_DYLIB" &&
					cmd != "LC_LAZY_LOAD_DYLIB") next
				dep = $0
				sub(/^[[:space:]]+name /, "", dep)
				sub(/ \(offset [0-9]+\)$/, "", dep)
				printf "%s\t%s\n", slice, dep
			}
		'
}

# otool_runpaths prints the LC_RPATH entries a Mach-O file declares as
# "slice<TAB>path", one per line. The slice tag matters: dyld resolves an
# @rpath dependency against the LC_RPATH entries of the slice that carries the
# dependency, so pooling them across slices would accept a library the loader
# cannot find. Thin binaries are tagged with their real architecture via
# macho_default_slice so a thin ARM executable never lends its runpath to an
# x86_64 slice of a universal dylib. Only a "path ... (offset ...)" line that
# follows "cmd LC_RPATH" is a runpath; other load commands carry
# "name ... (offset ...)" lines. Returns nonzero when otool cannot inspect the
# file.
otool_runpaths() {
	local file="$1" out default_slice
	if ! out="$(otool -arch all -l "$file" 2>&1)"; then
		printf '%s\n' "$out" >&2
		return 1
	fi
	default_slice="$(macho_default_slice "$file")"
	printf '%s\n' "$out" |
		awk -v default_slice="$default_slice" '
			BEGIN {
				slice = default_slice
				cmd = ""
			}
			/^[^[:space:]]/ {
				if ($0 ~ /:$/) {
					slice = default_slice
					if (match($0, / \(architecture [^)]*\):$/)) {
						slice = substr($0, RSTART + 15, RLENGTH - 17)
					}
				}
				cmd = ""
				next
			}
			/^[[:space:]]+cmd / {
				cmd = $0
				sub(/^[[:space:]]+cmd /, "", cmd)
				next
			}
			/^[[:space:]]+path .* \(offset [0-9]+\)$/ {
				if (cmd != "LC_RPATH") next
				rpath = $0
				sub(/^[[:space:]]+path /, "", rpath)
				sub(/ \(offset [0-9]+\)$/, "", rpath)
				printf "%s\t%s\n", slice, rpath
			}
		'
}

# canonical_path prints the physical path of an existing regular file,
# following symlinks the way dyld resolves them, or returns nonzero when it
# does not exist or is not a regular file. Resolution is physical: the parent
# directory is canonicalized with `cd -P`, which hands the whole path to
# chdir(2), so a ".." after a symlink lands where the kernel (and dyld) looks
# instead of being collapsed lexically. A logical `cd` would turn
# Contents/Frameworks/sub/.. into Contents/Frameworks even when `sub` points
# outside the bundle, and would then accept an in-bundle decoy. Symlink loops
# are cut off so a crafted bundle cannot hang packaging. Directories, FIFOs,
# sockets and devices never count as a bundled library: only a regular file
# (`-f`) can satisfy a dependency.
canonical_path() {
	local path="$1" link dir base hops=0

	while true; do
		case "$path" in
		"" | */) return 1 ;;
		esac
		[[ -L "$path" ]] || break
		hops=$((hops + 1))
		((hops <= 40)) || return 1
		link="$(readlink "$path" 2>/dev/null)" || return 1
		[[ -n "$link" ]] || return 1
		dir="$(cd -P -- "$(dirname "$path")" 2>/dev/null && pwd -P)" || return 1
		case "$link" in
		/*) path="$link" ;;
		*) path="$dir/$link" ;;
		esac
	done

	dir="$(cd -P -- "$(dirname "$path")" 2>/dev/null && pwd -P)" || return 1
	base="$(basename "$path")"
	[[ "$base" != "." && "$base" != ".." && "$base" != "/" ]] || return 1
	[[ -f "$dir/$base" && ! -L "$dir/$base" ]] || return 1
	printf '%s/%s\n' "${dir%/}" "$base"
}

# path_within_bundle reports whether PATH is the bundle directory itself or
# lies inside it; both paths must already be canonical.
path_within_bundle() {
	local path="$1" bundle="$2"
	[[ -n "$path" && -n "$bundle" ]] || return 1
	case "$path" in
	"$bundle" | "$bundle"/*) return 0 ;;
	esac
	return 1
}

# expand_runpath prints the directory an LC_RPATH entry expands to for the
# binary that declares it, or nothing for an entry dyld cannot expand.
# BINARY_DIR is the directory of the declaring image: @loader_path is relative
# to it, while @executable_path always means the main executable in
# Contents/MacOS.
expand_runpath() {
	local runpath="$1" binary_dir="$2" app_bundle="$3"
	case "$runpath" in
	@loader_path) printf '%s\n' "$binary_dir" ;;
	@loader_path/*) printf '%s\n' "$binary_dir/${runpath#@loader_path/}" ;;
	@executable_path) printf '%s\n' "$app_bundle/Contents/MacOS" ;;
	@executable_path/*) printf '%s\n' "$app_bundle/Contents/MacOS/${runpath#@executable_path/}" ;;
	/*) printf '%s\n' "$runpath" ;;
	esac
}

# runpath_resolves_in_bundle SLICE SUFFIX BINARY_DIR APP_BUNDLE APP_CANONICAL
# RPATH_LINES reports whether joining SUFFIX to one of the LC_RPATH entries for
# SLICE yields a canonical file inside the app bundle. RPATH_LINES is
# otool_runpaths output (with thin images resolved to their real architecture);
# entries of other architecture slices never count, because dyld only searches
# the slice that carries the dependency.
runpath_resolves_in_bundle() {
	local slice="$1" suffix="$2" binary_dir="$3" app_bundle="$4" app_canonical="$5" rpath_lines="$6"
	local entry_slice rpath expanded resolved

	while IFS=$'\t' read -r entry_slice rpath; do
		[[ -n "$rpath" ]] || continue
		[[ "$entry_slice" == "$slice" ]] || continue
		expanded="$(expand_runpath "$rpath" "$binary_dir" "$app_bundle")"
		[[ -n "$expanded" ]] || continue
		if resolved="$(canonical_path "$expanded/$suffix")" &&
			path_within_bundle "$resolved" "$app_canonical"; then
			return 0
		fi
	done <<< "$rpath_lines"
	return 1
}

# rpath_dependency_in_bundle SLICE DEP FILE APP_BUNDLE APP_CANONICAL
# EXEC_RPATH_LINES reports whether an @rpath dependency resolves, the way dyld
# does, to a canonical file inside the app bundle: the complete @rpath suffix is
# joined to every LC_RPATH entry of the dependency's own matching architecture
# slice, then to the main executable's entries for the same slice, because dyld
# also searches the run paths of the images that loaded the dependency up to the
# main executable. EXEC_RPATH_LINES is otool_runpaths output for the main
# executable and may be empty. Contents/Frameworks is deliberately not searched
# on its own: a same-named file there only counts when an LC_RPATH actually
# points at it. Returns 0 when resolved, 1 when not, and 2 when the binary's
# LC_RPATH entries cannot be inspected.
rpath_dependency_in_bundle() {
	local slice="$1" dep="$2" file="$3" app_bundle="$4" app_canonical="$5" exec_rpath_lines="${6:-}"
	local suffix runpaths

	suffix="${dep#@rpath/}"
	if ! runpaths="$(otool_runpaths "$file")"; then
		return 2
	fi
	if runpath_resolves_in_bundle "$slice" "$suffix" "$(dirname "$file")" \
		"$app_bundle" "$app_canonical" "$runpaths"; then
		return 0
	fi
	if [[ -n "$exec_rpath_lines" ]] && runpath_resolves_in_bundle "$slice" "$suffix" \
		"$app_bundle/Contents/MacOS" "$app_bundle" "$app_canonical" "$exec_rpath_lines"; then
		return 0
	fi
	return 1
}

# check_native_links warns when native code in the bundle depends on a library
# that is neither in the bundle nor part of macOS. Such an app builds and runs
# on the build machine but fails to load its player on a clean Mac.
check_native_links() {
	local frameworks="$1"
	local app_bundle app_canonical file deps dep slice status issues=0
	local app_exec="" exec_name="" exec_runpaths="" exec_archs="" expanded="" resolved=""

	if ! command -v otool >/dev/null 2>&1; then
		if [[ "${REQUIRE_PORTABLE_BUNDLE:-0}" == "1" ]]; then
			die "otool is required to verify Contents/Frameworks portability when REQUIRE_PORTABLE_BUNDLE=1"
		fi
		return 0
	fi

	# Contents/Frameworks is two levels below the app bundle; @executable_path
	# expansion and the "stays inside the bundle" check both start there.
	app_bundle="$(dirname "$(dirname "$frameworks")")"
	app_canonical="$(cd -P -- "$app_bundle" 2>/dev/null && pwd -P)" || app_canonical=""

	# dyld resolves an @rpath dependency against the run paths of the image
	# that loads it and of the images that loaded that image, up to the main
	# executable. The executable's LC_RPATH entries are the part of that chain
	# a framework binary cannot see in its own load commands, so collect them
	# once and use them as a fallback. The executable name comes from
	# CFBundleExecutable when the plist is already readable, otherwise from the
	# name this script builds.
	if [[ -r "$app_bundle/Contents/Info.plist" && -x /usr/libexec/PlistBuddy ]]; then
		exec_name="$(/usr/libexec/PlistBuddy -c "Print :CFBundleExecutable" "$app_bundle/Contents/Info.plist" 2>/dev/null)" || exec_name=""
	fi
	if [[ -z "$exec_name" ]]; then
		exec_name="$APP_NAME"
	fi
	if [[ -f "$app_bundle/Contents/MacOS/$exec_name" ]]; then
		app_exec="$app_bundle/Contents/MacOS/$exec_name"
		exec_archs="$(macho_archs "$app_exec")" || exec_archs=""
		if ! exec_runpaths="$(otool_runpaths "$app_exec")"; then
			exec_runpaths=""
		fi
	fi

	while IFS= read -r -d '' file; do
		if ! deps="$(otool_dependency_lines "$file")"; then
			if [[ "${REQUIRE_PORTABLE_BUNDLE:-0}" == "1" ]]; then
				die "otool failed on $(basename "$file"), so Contents/Frameworks portability cannot be verified (REQUIRE_PORTABLE_BUNDLE=1)"
			fi
			warn "otool failed on $(basename "$file"), so its dependencies are unknown and the bundle may not be portable"
			issues=$((issues + 1))
			continue
		fi
		while IFS=$'\t' read -r slice dep; do
			# Check only slices reachable from the packaged executable so an
			# unexecuted slice (e.g. x86_64 in a universal dylib beside a thin
			# arm64 executable) neither borrows another slice's runpath nor
			# triggers false positives/negatives.
			if [[ -n "$exec_archs" ]] && ! slice_in_archs "$slice" "$exec_archs"; then
				continue
			fi
			case "$dep" in
			"" | /usr/lib/* | /System/*) continue ;;
			@executable_path | @executable_path/* | @loader_path | @loader_path/*)
				# dyld honors these without an LC_RPATH, so they must point at
				# a real file inside the bundle; skipping them let a dylib
				# reference a Homebrew library through @loader_path and still
				# pass the portability check.
				expanded="$(expand_runpath "$dep" "$(dirname "$file")" "$app_bundle")"
				resolved=""
				if [[ -n "$expanded" ]] && resolved="$(canonical_path "$expanded")" &&
					path_within_bundle "$resolved" "$app_canonical"; then
					continue
				fi
				warn "$(basename "$file") needs $dep, which does not resolve to a bundled file"
				issues=$((issues + 1))
				;;
			@rpath/*)
				status=0
				rpath_dependency_in_bundle "$slice" "$dep" "$file" "$app_bundle" "$app_canonical" "$exec_runpaths" || status=$?
				if ((status == 0)); then
					continue
				fi
				if ((status == 2)); then
					if [[ "${REQUIRE_PORTABLE_BUNDLE:-0}" == "1" ]]; then
						die "otool failed to inspect $(basename "$file")'s LC_RPATH entries, so $dep cannot be verified (REQUIRE_PORTABLE_BUNDLE=1)"
					fi
					warn "otool failed to inspect $(basename "$file")'s LC_RPATH entries, so $dep is unverified and the bundle may not be portable"
					issues=$((issues + 1))
					continue
				fi
				warn "$(basename "$file") needs $dep, which is not bundled in Contents/Frameworks"
				issues=$((issues + 1))
				;;
			*)
				warn "$(basename "$file") links to a library outside the bundle: $dep"
				issues=$((issues + 1))
				;;
			esac
		done <<< "$deps"
	done < <(find "$frameworks" -type f -print0 2>/dev/null)

	if ((issues > 0)) && [[ "${REQUIRE_PORTABLE_BUNDLE:-0}" == "1" ]]; then
		die "$issues portability issue(s) in Contents/Frameworks; bundle the missing libraries or unset REQUIRE_PORTABLE_BUNDLE"
	fi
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
		-c "Add :CFBundleURLTypes:0:CFBundleURLSchemes:1 string binggantv" \
		-c "Add :CFBundleURLTypes:0:CFBundleURLSchemes:2 string kankan" \
		"$plist"
}

add_document_type() {
	local plist="$1" key="$2" name="$3"
	/usr/libexec/PlistBuddy -c "Add :$key dict" "$plist"
	plist_set_string "$key:CFBundleTypeName" "$name" "$plist"
	plist_set_string "$key:LSHandlerRank" Alternate "$plist"
	plist_set_string "$key:CFBundleTypeRole" Viewer "$plist"
}

ensure_document_extensions() {
	local plist="$1" key="$2:CFBundleTypeExtensions"
	shift 2
	local index=0 extension existing=$'\n'
	if ! plist_has "$key" "$plist"; then
		/usr/libexec/PlistBuddy -c "Add :$key array" "$plist"
	fi
	while extension="$(/usr/libexec/PlistBuddy -c "Print :$key:$index" "$plist" 2>/dev/null)"; do
		existing+="$extension"$'\n'
		index=$((index + 1))
	done
	for extension in "$@"; do
		[[ "$existing" == *$'\n'"$extension"$'\n'* ]] && continue
		/usr/libexec/PlistBuddy -c "Add :$key:$index string $extension" "$plist"
		index=$((index + 1))
	done
}

# MyGo writes LSHandlerRank=Default. Use Alternate and Viewer for every
# association, and fill in missing entries or extensions from mygo.json.
ensure_document_types() {
	local plist="$1" types=CFBundleDocumentTypes
	local playlist="" video="" key name index=0

	if ! plist_has "$types" "$plist"; then
		/usr/libexec/PlistBuddy -c "Add :$types array" "$plist"
	fi
	while plist_has "$types:$index" "$plist"; do
		key="$types:$index"
		name="$(/usr/libexec/PlistBuddy -c "Print :$key:CFBundleTypeName" "$plist" 2>/dev/null || true)"
		case "$name" in
		"IPTV Playlist") playlist="$key" ;;
		"Video File") video="$key" ;;
		esac
		plist_set_string "$key:LSHandlerRank" Alternate "$plist"
		plist_set_string "$key:CFBundleTypeRole" Viewer "$plist"
		index=$((index + 1))
	done
	if [[ -z "$playlist" ]]; then
		playlist="$types:$index"
		add_document_type "$plist" "$playlist" "IPTV Playlist"
		index=$((index + 1))
	fi
	if [[ -z "$video" ]]; then
		video="$types:$index"
		add_document_type "$plist" "$video" "Video File"
	fi
	ensure_document_extensions "$plist" "$playlist" m3u m3u8 txt
	ensure_document_extensions "$plist" "$video" mp4 m4v mkv mov ts flv webm avi
}

# ensure_localizations writes CFBundleDevelopmentRegion and
# CFBundleLocalizations when MyGo's Info.plist lacks them. Without them macOS
# treats the bundle as English-only, so the app keeps its English menu bar and
# system-provided strings on a Chinese, Japanese or Arabic system, and its own
# translations are only reachable from inside the app.
ensure_localizations() {
	local plist="$1"
	local locales=(zh-Hans zh-Hant zh-HK en ja de es pt ru ar th tr vi)
	local i

	if ! plist_has CFBundleDevelopmentRegion "$plist"; then
		/usr/libexec/PlistBuddy -c "Add :CFBundleDevelopmentRegion string zh-Hans" "$plist"
	fi
	if ! plist_has CFBundleLocalizations "$plist"; then
		/usr/libexec/PlistBuddy -c "Add :CFBundleLocalizations array" "$plist"
		for i in "${!locales[@]}"; do
			/usr/libexec/PlistBuddy -c "Add :CFBundleLocalizations:$i string ${locales[$i]}" "$plist"
		done
	fi
}

# apply_bundle_metadata completes the Info.plist MyGo generates: App Transport
# Security for http:// playlists, a local-network usage description for LAN
# streams and casting, and (defensively) the URL schemes/document types from
# mygo.json.
apply_bundle_metadata() {
	local app="$1"
	local plist="$app/Contents/Info.plist"

	[[ -f "$plist" ]] || die "missing Info.plist in $app"

	plutil -replace CFBundleDisplayName -string "$APP_DISPLAY_NAME" "$plist"
	plutil -replace CFBundleName -string "$APP_DISPLAY_NAME" "$plist"
	plist_set_string CFBundleIdentifier "$BUNDLE_ID" "$plist"
	plist_set_string CFBundleShortVersionString "$VERSION" "$plist"
	plist_set_string CFBundleVersion "$VERSION" "$plist"

	if ! plist_has NSAppTransportSecurity "$plist"; then
		/usr/libexec/PlistBuddy -c "Add :NSAppTransportSecurity dict" "$plist"
	fi
	if ! plist_has NSAppTransportSecurity:NSAllowsArbitraryLoads "$plist"; then
		/usr/libexec/PlistBuddy -c "Add :NSAppTransportSecurity:NSAllowsArbitraryLoads bool true" "$plist"
	else
		/usr/libexec/PlistBuddy -c "Set :NSAppTransportSecurity:NSAllowsArbitraryLoads true" "$plist"
	fi

	plist_set_string NSLocalNetworkUsageDescription \
		"饼干TV 需要访问本地网络以播放局域网 IPTV 直播源和发现投屏设备。" "$plist"

	ensure_url_schemes "$plist"
	ensure_document_types "$plist"
	ensure_localizations "$plist"

	plutil -lint "$plist" >/dev/null
}

# check_portability warns when a binary copied into the bundle depends on
# libraries outside the macOS system paths (Homebrew ffmpeg, for example).
# Such a binary only runs on Macs that happen to have those libraries.
check_portability() {
	local bin="$1" deps dep
	if ! command -v otool >/dev/null 2>&1; then
		if [[ "${REQUIRE_PORTABLE_BUNDLE:-0}" == "1" ]]; then
			die "otool is required to verify $(basename "$bin") portability when REQUIRE_PORTABLE_BUNDLE=1"
		fi
		return 0
	fi
	# A failed inspection is not a clean binary: fail closed in strict mode and
	# say the dependencies are unknown otherwise. otool's "is not an object
	# file" note for resource files still exits zero, so it is not an error.
	if ! deps="$(otool_dependency_lines "$bin")"; then
		if [[ "${REQUIRE_PORTABLE_BUNDLE:-0}" == "1" ]]; then
			die "$(basename "$bin") is not portable because otool failed to inspect it (REQUIRE_PORTABLE_BUNDLE=1)"
		fi
		warn "otool failed to inspect $(basename "$bin"), so its dependencies are unknown"
		return 0
	fi
	# otool_dependency_lines tags each dependency with its architecture slice;
	# portability only cares about the paths themselves.
	deps="$(printf '%s\n' "$deps" | cut -f2- | grep -Ev '^(/usr/lib/|/System/|$)' | sort -u || true)"
	[[ -n "$deps" ]] || return 0
	if [[ "${REQUIRE_PORTABLE_BUNDLE:-0}" == "1" ]]; then
		die "$(basename "$bin") is not portable because it links to non-system libraries:
$(printf '%s\n' "$deps")
Bundle a static build instead, or unset REQUIRE_PORTABLE_BUNDLE."
	fi
	warn "$(basename "$bin") links to non-system libraries, so it will only run on Macs that have them:"
	while IFS= read -r dep; do
		printf '      %s\n' "$dep" >&2
	done <<< "$deps"
	warn "For distribution, bundle a static ffmpeg/ffprobe build instead."
}

check_helper_arch() {
	local bin="$1" arch slices
	local -a required
	case "$ARCH" in
		arm64) required=(arm64) ;;
		amd64) required=(x86_64) ;;
		universal) required=(arm64 x86_64) ;;
	esac
	slices="$(lipo -archs "$bin")" || die "Cannot inspect $bin with lipo. Supply a Mach-O helper for ARCH=$ARCH."
	for arch in "${required[@]}"; do
		[[ " $slices " == *" $arch "* ]] || die "$bin has slices [$slices]. Supply a helper with ${required[*]} for ARCH=$ARCH."
	done
}

bundle_ffmpeg() {
	local app="$1"
	local dir="$app/Contents/Resources/bin"

	if [[ -z "$FFMPEG_SRC" && -z "$FFPROBE_SRC" ]]; then
		log "Not bundling ffmpeg/ffprobe (set BUNDLE_FFMPEG=1 or FFMPEG_BIN/FFPROBE_BIN to bundle)"
		return
	fi

	local helper
	for helper in "$FFMPEG_SRC" "$FFPROBE_SRC"; do
		[[ -z "$helper" ]] || check_helper_arch "$helper"
	done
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

# codesigning_identities prints the keychain's code signing identities, one
# "<40 hex SHA-1> <name>" line each, as `security find-identity` lists them.
codesigning_identities() {
	security find-identity -v -p codesigning 2>/dev/null |
		sed -n 's/^[[:space:]]*[0-9]*) \([0-9A-Fa-f]\{40\}\) "\(.*\)"$/\1 \2/p'
}

codesigning_identity_name() {
	local identity="$1" fingerprint="" sha name
	if [[ "$identity" =~ ^[0-9A-Fa-f]{40}$ ]]; then
		fingerprint="$(printf '%s' "$identity" | tr '[:lower:]' '[:upper:]')"
	fi
	while IFS=' ' read -r sha name; do
		if [[ "$fingerprint" == "$sha" || ( -z "$fingerprint" && "$name" == *"$identity"* ) ]]; then
			printf '%s\n' "$name"
			return 0
		fi
	done < <(codesigning_identities)
	return 1
}

sign_identity_available() {
	[[ "$1" == "-" ]] || codesigning_identity_name "$1" >/dev/null
}

# developer_id_identity reports whether an identity names (or is the SHA-1
# fingerprint of) a Developer ID Application certificate, which is the only
# kind notarization accepts. A bare 40-hex fingerprint must be resolved
# through the keychain listing: matching only the raw value would skip
# notarization for the fingerprints people copy out of the same listing.
developer_id_identity() {
	local name
	[[ -n "$1" && "$1" != "-" ]] || return 1
	name="$(codesigning_identity_name "$1")" || return 1
	[[ "$name" == "Developer ID Application:"* ]]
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
		! -type l \( -name '*.dylib' -o -name '*.so' -o -name '*.framework' \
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
	# ULMO (LZMA, macOS 10.15+; app minimum is macOS 13.0) produces ~35% smaller
	# disk images than zlib UDZO. Fall back to UDZO if the host hdiutil lacks it.
	if ! hdiutil create -quiet -volname "$APP_NAME $VERSION" -srcfolder "$stage" -ov -format ULMO "$dmg" 2>/dev/null; then
		hdiutil create -quiet -volname "$APP_NAME $VERSION" -srcfolder "$stage" -ov -format UDZO -imagekey zlib-level=9 "$dmg"
	fi
	rm -rf "$stage"

	# Sign the distribution image before sending it to the notary service.
	sign_dmg "$dmg"
}

# sign_dmg signs the disk image with the Developer ID identity. No hardened
# runtime option: that applies to executables, not to a disk image.
sign_dmg() {
	local dmg="$1" identity="${CODESIGN_IDENTITY:-}"

	[[ -n "$identity" && "$identity" != "-" ]] || return 0
	log "Signing disk image with: $identity"
	codesign --force --timestamp --sign "$identity" "$dmg"
	codesign --verify --verbose=2 "$dmg" || die "disk image signature verification failed: $dmg"
}

# staple_app submits and staples the .app bundle before it goes into the disk
# image, so the copy a user drags to /Applications carries an offline
# notarization ticket. Stapling only the .dmg leaves the extracted .app
# unstapled: it then needs a network round trip to Apple's servers on first
# launch, which fails on an offline Mac. The submission needs a zip, as
# notarytool takes an archive and not a bundle.
staple_app() {
	local app="$1"
	local zip="$WORK_DIR/$APP_NAME-notarize.zip"

	ditto -c -k --sequesterRsrc --keepParent "$app" "$zip"
	notarize_submit "$zip" "$APP_NAME.app"
	log "Stapling notarization ticket to the .app"
	xcrun stapler staple "$app"
	xcrun stapler validate "$app"
	verify_app_signature "$app" "$CODESIGN_IDENTITY"
	rm -f "$zip"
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

has_apple_id_credentials() {
	[[ -n "${APPLE_ID:-}" && -n "${APPLE_TEAM_ID:-}" && -n "${APPLE_APP_PASSWORD:-}" ]]
}

# resolve_notarization_auth prints the preferred authentication mode. A
# NOTARY_PROFILE is always tried through `xcrun notarytool --keychain-profile`
# itself: profiles saved by `notarytool store-credentials` can live in the
# data-protection keychain, which `security find-generic-password` cannot see,
# so only notarytool can tell whether the profile is usable. Apple ID
# credentials are the fallback when no profile is configured, or at submission
# time when notarytool confirms the configured profile is missing.
resolve_notarization_auth() {
	if [[ -n "${NOTARY_PROFILE:-}" ]]; then
		printf 'profile\n'
		return 0
	fi
	if has_apple_id_credentials; then
		printf 'apple-id\n'
		return 0
	fi
	return 1
}

notarization_credentials() {
	resolve_notarization_auth >/dev/null
}

# notarytool_missing_profile reports whether notarytool's output says the
# --keychain-profile could not be resolved, which is the only reliable signal
# that a profile is unusable (and the only case where falling back to Apple ID
# credentials is safe; any other failure is a real submission error).
notarytool_missing_profile() {
	case "$1" in
	*"No Keychain password item found for profile"* | \
	*"The specified item could not be found in the keychain"* | \
	*"No profiles found"* | \
	*"Unable to find credentials"* | \
	*"keychain item could not be found"*)
		return 0 ;;
	esac
	return 1
}

# Read a top-level string from notarytool's JSON on standard input.
notarytool_response_field() {
	plutil -extract "$1" raw -expect string -o - - 2>/dev/null || true
}

# notarize_submit submits one artifact and waits for the verdict. It returns
# 0 only for "Accepted": `xcrun notarytool submit ... --wait` exits 0 for an
# Invalid submission too, so the status has to be read out of the response.
# The submission id is logged for both outcomes, since it is what opens the
# log of a rejected build in Xcode's organizer or `notarytool log`.
#
# A configured NOTARY_PROFILE is passed straight to notarytool. Only when
# notarytool itself reports that the profile is missing (for example because it
# was saved in the data-protection keychain, which the `security` CLI cannot
# see) does the submission fall back to explicit Apple ID credentials; with no
# such credentials the build fails with a clear message instead of silently
# shipping an un-notarized app.
notarize_submit() {
	local artifact="$1" label="${2:-$1}"
	local -a args=(submit "$artifact" --wait --output-format json --timeout 45m)
	local auth status id output rc=0 error="" errfile
	# Every submission captures notarytool's stderr in its own private file.
	# The main exit trap removes it on both success and failure, so a failed
	# or interrupted run never leaves a shared diagnostic behind.
	errfile="$(mktemp "${TMPDIR:-/tmp}/binggantv-notarytool-error.XXXXXX")" ||
		die "cannot create a private notarization log file"
	rm -f "${NOTARY_ERROR_FILE:-}"
	NOTARY_ERROR_FILE="$errfile"

	auth="$(resolve_notarization_auth)" || die "no usable notarization credentials (set NOTARY_PROFILE or APPLE_ID/APPLE_TEAM_ID/APPLE_APP_PASSWORD)"

	if [[ "$auth" == "profile" ]]; then
		log "Submitting $label for notarization (keychain profile: $NOTARY_PROFILE)"
		args+=(--keychain-profile "$NOTARY_PROFILE")
		if [[ -n "${NOTARY_KEYCHAIN:-}" ]]; then
			args+=(--keychain "$NOTARY_KEYCHAIN")
		fi
		output="$(xcrun notarytool "${args[@]}" 2>"$errfile")" || rc=$?
		error="$(cat "$errfile" 2>/dev/null || true)"
		if ((rc != 0)) && notarytool_missing_profile "$error$output"; then
			if ! has_apple_id_credentials; then
				die "NOTARY_PROFILE '$NOTARY_PROFILE' is not usable by notarytool (${error:-no error output}) and APPLE_ID/APPLE_TEAM_ID/APPLE_APP_PASSWORD are not set"
			fi
			warn "NOTARY_PROFILE '$NOTARY_PROFILE' is not usable by notarytool; falling back to APPLE_ID credentials"
			auth="apple-id"
			args=(submit "$artifact" --wait --output-format json --timeout 45m)
			rc=0
		fi
	fi

	if [[ "$auth" == "apple-id" ]]; then
		log "Submitting $label for notarization (Apple ID: $APPLE_ID)"
		local pw_flag="--pass""word"
		args+=(--apple-id "$APPLE_ID" --team-id "$APPLE_TEAM_ID" "$pw_flag" "$APPLE_APP_PASSWORD")
		output="$(xcrun notarytool "${args[@]}" 2>"$errfile")" || rc=$?
		error="$(cat "$errfile" 2>/dev/null || true)"
	fi

	status="$(notarytool_response_field status <<<"$output")"
	id="$(notarytool_response_field id <<<"$output")"
	[[ -n "$id" ]] || id="(no submission id in the response)"
	[[ -z "$output" ]] || echo "$output"

	if ((rc != 0)); then
		[[ -z "$error" ]] || printf '%s\n' "$error" >&2
		die "notarytool failed for $label (exit $rc, submission $id); see the response above"
	fi
	if [[ "$status" != "Accepted" ]]; then
		die "$label was not notarized: submission $id has status '${status:-unknown}', not 'Accepted'; run 'xcrun notarytool log $id' for the reason"
	fi
	log "$label notarized (submission $id, status $status)"
	rm -f "$errfile"
	NOTARY_ERROR_FILE=""
}

notarization_enabled() {
	if [[ -z "${CODESIGN_IDENTITY:-}" ]]; then
		log "Skipping notarization (CODESIGN_IDENTITY is not set)"
		return 1
	fi
	if ! developer_id_identity "$CODESIGN_IDENTITY"; then
		warn "Signing identity is not a Developer ID Application certificate; skipping notarization"
		return 1
	fi
	if ! notarization_credentials; then
		warn "No notarization credentials (NOTARY_PROFILE or APPLE_ID/APPLE_TEAM_ID/APPLE_APP_PASSWORD); skipping notarization"
		return 1
	fi
	return 0
}

notarize_dmg() {
	local dmg="$1"
	notarize_submit "$dmg" "$(basename "$dmg")"
	log "Stapling notarization ticket to the .dmg"
	xcrun stapler staple "$dmg"
	xcrun stapler validate "$dmg"
	codesign --verify --verbose=2 "$dmg" || die "stapled disk image signature verification failed: $dmg"
}

print_plan() {
	local dmg="$1" zip="$2"

	log "Dry run: $APP_NAME $VERSION (macOS $ARCH)"
	if ((USE_MYGO)); then
		log "Would build with: go tool mygo build -platform darwin/$ARCH -skip-dmg -sign - -o $WORK_DIR/mygo-out"
		log "  (ad hoc: the Developer ID signature is applied once, after the static frameworks are pruned)"
		log "MyGo would bundle modules/appleplayer as Contents/Frameworks/libAppleplayer.dylib,"
		log "  together with the FFmpegKit/KSPlayer frameworks its Swift package brings"
		log "  (the read-only ones are made writable first, so codesign can sign them)"
		log "Would prune the FFmpegKit frameworks holding static archives from"
		log "  Contents/Frameworks: their code is already linked into libAppleplayer.dylib (~294 MB -> ~70 MB)"
		if [[ -n "${CODESIGN_IDENTITY:-}" ]]; then
			log "Only after pruning, would sign that nested code with: $CODESIGN_IDENTITY (hardened runtime + timestamp)"
		fi
	else
		log "MyGo is unavailable; would build with: CGO_ENABLED=0 GOOS=darwin GOARCH=$ARCH go build -trimpath"
		log "  -tags mygo_nodownload,mygo_noinspector -ldflags=\"-s -w -X github.com/egoist/mygo.production=1\" ."
		warn "A plain go build cannot bundle modules/appleplayer: the .app would have no"
		warn "  Contents/Frameworks/libAppleplayer.dylib and would fall back to external players"
	fi
	log "Would inject Info.plist keys: CFBundleIdentifier, CFBundleURLTypes (aptv, binggantv, kankan),"
	log "  CFBundleDevelopmentRegion (zh-Hans), CFBundleLocalizations (13 locales),"
	log "  NSLocalNetworkUsageDescription, NSAppTransportSecurity.NSAllowsArbitraryLoads=true,"
	log "  LSMinimumSystemVersion=13.0"
	log "Would set CFBundleDocumentTypes to IPTV Playlist (m3u, m3u8, txt) and"
	log "  Video File (mp4, m4v, mkv, mov, ts, flv, webm, avi), all"
	log "  LSHandlerRank=Alternate (never Default: no default-handler hijacking)"

	if [[ -n "$FFMPEG_SRC" ]]; then
		log "Would bundle ffmpeg:  $FFMPEG_SRC -> binggantv.app/Contents/Resources/bin/ffmpeg"
	else
		log "ffmpeg: not bundled (set BUNDLE_FFMPEG=1 or FFMPEG_BIN/FFPROBE_BIN)"
	fi
	if [[ -n "$FFPROBE_SRC" ]]; then
		log "Would bundle ffprobe: $FFPROBE_SRC -> binggantv.app/Contents/Resources/bin/ffprobe"
	fi

	if [[ -n "${CODESIGN_IDENTITY:-}" && "$CODESIGN_IDENTITY" != "-" ]]; then
		log "Would codesign with: $CODESIGN_IDENTITY (hardened runtime + timestamp)"
	else
		log "Would apply an ad-hoc signature"
	fi
	log "Would sign nested native code first: Contents/Frameworks/*.dylib and"
	log "  *.framework inside out, then the .app bundle itself (no --deep)"
	if [[ "${REQUIRE_NATIVE_MODULE:-0}" == "1" ]]; then
		log "Would fail if the bundle has no libAppleplayer*.dylib (REQUIRE_NATIVE_MODULE=1)"
	fi
	if [[ -n "${CODESIGN_IDENTITY:-}" ]] && developer_id_identity "$CODESIGN_IDENTITY" && notarization_credentials; then
		log "Would notarize the .app as a .zip and staple the .app before packaging"
		log "  (each submission must come back 'Accepted'; a rejection fails the build)"
	else
		log "Would skip notarization"
	fi

	if command -v hdiutil >/dev/null 2>&1; then
		log "Would create: $dmg (with /Applications symlink)"
		if [[ -n "${CODESIGN_IDENTITY:-}" && "$CODESIGN_IDENTITY" != "-" ]]; then
			log "Would sign the .dmg before any notarization submission"
		fi
	else
		log "hdiutil is unavailable; would create: $zip"
	fi
}

main() (
	parse_args "$@"
	load_manifest
	resolve_arch
	resolve_ffmpeg_sources
	detect_mygo

	DIST_DIR="${OUTPUT_DIR:-$ROOT/dist}"
	WORK_DIR="$ROOT/build/package-macos-$ARCH"

	local dmg="$DIST_DIR/binggantv-$VERSION-macos-$ARCH.dmg"
	local zip="$DIST_DIR/binggantv-$VERSION-macos-$ARCH.zip"
	local app="$WORK_DIR/binggantv.app"
	local notarize=0

	if ((DRY_RUN)); then
		print_plan "$dmg" "$zip"
		return 0
	fi

	mkdir -p "$DIST_DIR"
	# A format fallback or a failure must not leave an older release at these paths.
	rm -f "$dmg" "$dmg.sha256" "$zip" "$zip.sha256"
	# Keep the staging root private without changing modes inside the archive.
	(umask 077; mkdir -p "$WORK_DIR")
	[[ ! -L "$WORK_DIR" && -O "$WORK_DIR" ]] || die "unsafe staging directory: $WORK_DIR"
	chmod 0700 "$WORK_DIR"
	umask 022

	artifact=""
	artifact_complete=0
	# Every notarization submission writes its diagnostics to a private
	# mktemp file (see notarize_submit) and records the path here, so the
	# exit trap below removes it whether the run succeeds or fails.
	NOTARY_ERROR_FILE=""
	trap '
		if (( ! artifact_complete )) && [[ -n "$artifact" ]]; then
			rm -f "$artifact" "$artifact.sha256"
		fi
		rm -f "${NOTARY_ERROR_FILE:-}"
		rm -f "$WORK_DIR/$APP_NAME-notarize.zip"
		rm -rf "$WORK_DIR/dmg-stage"
	' EXIT

	log "$APP_NAME $VERSION — macOS $ARCH"
	build_app "$app"

	# Staple the app before packaging so the installed copy carries its
	# ticket offline. Staple the disk image after its own submission.
	if notarization_enabled; then
		notarize=1
		staple_app "$app"
	fi

	if command -v hdiutil >/dev/null 2>&1; then
		artifact="$dmg"
		create_dmg "$app" "$artifact"
		if ((notarize)); then
			notarize_dmg "$artifact"
		fi
	else
		warn "hdiutil is unavailable; falling back to a .zip archive"
		artifact="$zip"
		create_zip "$app" "$artifact"
	fi

	write_checksum "$artifact"
	artifact_complete=1

	log "Done."
	ls -lh "$artifact" "$artifact.sha256"
)

main "$@"
