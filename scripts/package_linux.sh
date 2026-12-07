#!/usr/bin/env bash
#
# package_linux.sh — build binggantv as a Linux .deb, AppImage and portable tarball.
#
# The binary is always built with CGO_ENABLED=0 for static portability. The
# AppDir follows the freedesktop layout (usr/bin/binggantv), with optional
# ffmpeg/ffprobe under usr/bin/bin so AppRun can put them on PATH, exactly
# where the app's bundled-binary lookup expects them.
#
# Playback on Linux uses the in-process libmpv backend when libmpv can be
# loaded, and falls back to other engines when it cannot, so libmpv is never a
# hard dependency: the .deb declares it as "Recommends: libmpv2 | libmpv1".
# GTK 4.14+ and WebKitGTK 6.0 (for web pages) are the hard dependencies: the
# .deb depends on libgtk-4-1 (>= 4.14) and libwebkitgtk-6.0-4. Tray icons are
# StatusNotifierItems served on the session D-Bus, so no appindicator library
# is needed, and file dialogs use xdg-desktop-portal when it is installed.
# LIBMPV_SO bundles a specific libmpv.so.N into the portable
# AppImage and tarball for machines without a system copy. The player looks for
# <exedir>/lib/libmpv.so.{2,1} before the system paths, so bundled copies are
# staged in a lib directory next to the executable, with libmpv.so.2 and
# libmpv.so.1 linked to the copy when readelf cannot name its SONAME.
#
# Private dependencies of libmpv (BUNDLE_LIBMPV_DEPS=1 or LIBMPV_DEPS_DIR) are
# isolated in a dedicated <lib>/mpv subdirectory. patchelf gives libmpv a
# $ORIGIN/mpv RUNPATH and each dependency a $ORIGIN RUNPATH, so the bundle is
# relocatable and never puts build-host libraries on a global LD_LIBRARY_PATH
# that would shadow the host GTK/WebKit/OpenSSL stack or leak into child
# processes. Host ABI libraries (GTK, GdkPixbuf, Cairo, Pango, GLib, HarfBuzz,
# WebKit, OpenSSL and system crypto) are never bundled. The .deb always stays
# clean. After staging, ldd reports libraries required outside the bundle and
# the base system with LD_LIBRARY_PATH unset, so a missing or wrong RUNPATH is
# caught instead of being masked by a build-time search path. The tarball's
# install.sh replaces only the files listed in the package manifest, leaving
# user-supplied libraries in the installation's lib directory untouched.
#
# Usage:
#   ./scripts/package_linux.sh [--dry-run]
#
# Environment:
#   VERSION              override the version read from mygo.json
#   APP_DISPLAY_NAME     override the display name from mygo.json
#   ARCH                 amd64 | arm64 (default: amd64)
#   OUTPUT_DIR           output directory (default: dist)
#   BUNDLE_ID            override the bundle identifier from mygo.json
#   URL_SCHEMES          override the MyGo URL schemes (comma separated)
#   FILE_EXTENSIONS      override the MyGo file associations (comma separated)
#   MYGO_LDFLAGS         extra -X flags appended to the build's ldflags
#   BUNDLE_FFMPEG=1      copy ffmpeg and ffprobe into the package (from PATH)
#   FFMPEG_BIN           explicit ffmpeg binary to bundle (implies bundling)
#   FFPROBE_BIN          explicit ffprobe binary to bundle (implies bundling)
#   REQUIRE_APPIMAGE=1  require appimagetool even if it is not on PATH
#   APPIMAGETOOL_DOWNLOAD=1  download pinned appimagetool when not on PATH
#   APPIMAGETOOL_URL     appimagetool release URL (default: pinned 1.9.1)
#   APPIMAGETOOL_SHA256  required SHA-256 digest for downloaded appimagetool
#   REQUIRE_PORTABLE_BUNDLE=1  fail on unresolved or non-base shared libraries
#   LIBMPV_SO            libmpv.so.N to bundle, e.g.
#                        /usr/lib/x86_64-linux-gnu/libmpv.so.2
#   REQUIRE_LIBMPV=1     fail if LIBMPV_SO is not provided
#   BUNDLE_LIBMPV_DEPS=1 also bundle non-base, non-host-ABI shared library deps
#                        of LIBMPV_SO into the AppImage and portable tarball
#                        (requires patchelf)
#   LIBMPV_DEPS_DIR      optional directory of extra private .so files for libmpv
#                        (symlinks are resolved to their target files)
#
# Output:
#   dist/binggantv-<version>-linux-<arch>.deb          (when dpkg-deb exists)
#   dist/binggantv-<version>-linux-<arch>.AppImage     (when appimagetool exists)
#   dist/binggantv-<version>-linux-<arch>.tar.gz       (always)
#   dist/binggantv-<version>-linux-<arch>.*.sha256
#
set -euo pipefail
shopt -s nullglob

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

APP_NAME="binggantv"
DESKTOP_MIME_TYPES="video/mp4;video/x-m4v;video/x-matroska;video/quicktime;video/mp2t;video/x-flv;video/webm;video/x-msvideo;audio/x-mpegurl;audio/mpegurl;application/vnd.apple.mpegurl;application/x-mpegurl;x-scheme-handler/aptv;x-scheme-handler/binggantv;x-scheme-handler/kankan;"
APP_DISPLAY_NAME="${APP_DISPLAY_NAME:-}"
VERSION="${VERSION:-}"
BUNDLE_ID="${BUNDLE_ID:-}"
URL_SCHEMES="${URL_SCHEMES:-}"
FILE_EXTENSIONS="${FILE_EXTENSIONS:-}"
ARCH="${ARCH:-amd64}"
DIST_DIR=""
WORK_DIR=""
APPDIR=""
FFMPEG_SRC=""
FFPROBE_SRC=""
LIBMPV_SRC=""
LIBMPV_SONAME=""
LIBMPV_SONAME_KNOWN=0
DRY_RUN=0
DEFAULT_APPIMAGETOOL_URL="https://github.com/AppImage/appimagetool/releases/download/1.9.1/appimagetool-x86_64.AppImage"
DEFAULT_APPIMAGETOOL_SHA256="ed4ce84f0d9caff66f50bcca6ff6f35aae54ce8135408b3fa33abfc3cb384eb0"
APPIMAGETOOL_URL="${APPIMAGETOOL_URL:-$DEFAULT_APPIMAGETOOL_URL}"
if [[ "$APPIMAGETOOL_URL" == "$DEFAULT_APPIMAGETOOL_URL" ]]; then
	APPIMAGETOOL_SHA256="${APPIMAGETOOL_SHA256-$DEFAULT_APPIMAGETOOL_SHA256}"
else
	APPIMAGETOOL_SHA256="${APPIMAGETOOL_SHA256:-}"
fi
APPIMAGETOOL_DOWNLOAD="${APPIMAGETOOL_DOWNLOAD:-0}"
APPIMAGETOOL_BIN=""
APPIMAGETOOL_DOWNLOADED=0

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

read_json_string() {
	sed -n "s/.*\"$1\"[[:space:]]*:[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$ROOT/mygo.json" | head -n 1
}

# read_json_string_list reads the first top-level array of strings for a key
# from mygo.json and prints its items comma separated, which is the form the
# MyGo -X ldflags take. mygo.json is written with one array per line, which is
# all this needs; a missing key prints nothing.
read_json_string_list() {
	local line
	line="$(grep -m 1 "\"$1\"[[:space:]]*:[[:space:]]*\[" "$ROOT/mygo.json" 2>/dev/null || true)"
	[[ -n "$line" ]] || return 0
	printf '%s\n' "$line" | grep -o '"[^"]*"' | tail -n +2 | tr -d '"' | paste -sd, -
}

# read_all_ext_lists collects the "ext" array of every file association in
# mygo.json, comma separated and in order, so the MyGo file-extension flag
# covers the playlists and the video files alike.
read_all_ext_lists() {
	{ grep '"ext"[[:space:]]*:[[:space:]]*\[' "$ROOT/mygo.json" || true; } |
		while IFS= read -r line; do
			printf '%s\n' "$line" | grep -o '"[^"]*"' | tail -n +2 | tr -d '"'
		done | paste -sd, -
}

load_manifest() {
	[[ -f "$ROOT/mygo.json" ]] || die "mygo.json not found in $ROOT"
	if [[ -z "$VERSION" ]]; then
		VERSION="$(read_json_string version)"
	fi
	VERSION="${VERSION:-0.0.0}"
	validate_version

	# The MyGo -X flags below carry what the app reports about its own package
	# on Linux, where the executable has no metadata of its own: without them
	# deep links and "open with" do not know any scheme or file extension. They
	# come from mygo.json so the fallback build agrees with `mygo build`.
	if [[ -z "$APP_DISPLAY_NAME" ]]; then
		APP_DISPLAY_NAME="$(read_json_string name)"
	fi
	APP_DISPLAY_NAME="${APP_DISPLAY_NAME:-饼干TV}"
	if [[ -z "$BUNDLE_ID" ]]; then
		BUNDLE_ID="$(read_json_string identifier)"
	fi
	BUNDLE_ID="${BUNDLE_ID:-com.example.binggantv}"
	if [[ -z "$URL_SCHEMES" ]]; then
		URL_SCHEMES="$(read_json_string_list urlSchemes)"
	fi
	URL_SCHEMES="${URL_SCHEMES:-aptv,binggantv,kankan}"
	if [[ -z "$FILE_EXTENSIONS" ]]; then
		FILE_EXTENSIONS="$(read_all_ext_lists)"
	fi
	FILE_EXTENSIONS="${FILE_EXTENSIONS:-m3u,m3u8,txt,mp4,m4v,mkv,mov,ts,flv,webm,avi}"
}

# The version becomes part of artifact paths and the build metadata.
validate_version() {
	local LC_ALL=C
	[[ "$VERSION" =~ ^[0-9A-Za-z._+-]{1,32}$ ]] ||
		die "VERSION '$VERSION' is invalid: use 1-32 characters of [0-9A-Za-z._+-]"
}

normalize_arch() {
	case "$1" in
	amd64 | x86_64 | x64) printf 'amd64\n' ;;
	arm64 | aarch64) printf 'arm64\n' ;;
	*) die "unsupported ARCH '$1' (use amd64 or arm64)" ;;
	esac
}

resolve_arch() {
	ARCH="$(normalize_arch "$ARCH")"
}

appimage_arch() {
	case "$ARCH" in
	amd64) printf 'x86_64\n' ;;
	arm64) printf 'aarch64\n' ;;
	esac
}

# Inspect the source bytes so cross-packaging also checks static helpers.
check_helper_arch() {
	local helper="$1" path="$2" header detected
	header="$(LC_ALL=C od -An -v -tx1 -N 20 < "$path" | tr -d '[:space:]')" ||
		die "Cannot read $helper ($path) for ARCH=$ARCH"
	case "${header:0:12}/${header:36:4}" in
	7f454c460201/3e00) detected=amd64 ;;
	7f454c460201/b700) detected=arm64 ;;
	7f454c46*) detected="unsupported ELF (class=${header:8:2}, data=${header:10:2}, machine bytes=${header:36:4})" ;;
	*) detected="non-ELF" ;;
	esac
	[[ "$detected" == "$ARCH" ]] || die "$helper ($path) is $detected; required ARCH=$ARCH (little-endian ELF64)"
}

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

	if [[ -n "$ff" ]]; then
		check_helper_arch ffmpeg "$ff"
	fi
	if [[ -n "$fp" ]]; then
		check_helper_arch ffprobe "$fp"
	fi
	FFMPEG_SRC="$ff"
	FFPROBE_SRC="$fp"
}

# libmpv_soname sets LIBMPV_SONAME to the name the dynamic loader must find
# for a shared object: its SONAME when the toolchain is available, otherwise
# the file name, so a libmpv.so.2 keeps working even on a build host without
# readelf. LIBMPV_SONAME_KNOWN records which of the two it was; a guessed name
# may not be one of the names libmpv_linux.go looks for, and
# link_libmpv_aliases adds those next to the bundled file.
libmpv_soname() {
	local path="$1" name soname=""

	LIBMPV_SONAME=""
	LIBMPV_SONAME_KNOWN=0
	if command -v readelf >/dev/null 2>&1; then
		soname="$(LC_ALL=C readelf -d "$path" 2>/dev/null | sed -n 's/.*SONAME.*\[\(.*\)\].*/\1/p' | head -n 1)"
	fi
	if [[ -n "$soname" ]]; then
		LIBMPV_SONAME="$soname"
		LIBMPV_SONAME_KNOWN=1
		return 0
	fi
	name="$(basename "$path")"
	case "$name" in
	libmpv.so*) LIBMPV_SONAME="$name" ;;
	*) LIBMPV_SONAME="libmpv.so.2" ;;
	esac
}

# check_libmpv_elf validates that LIBMPV_SO is a complete ELF64 little-endian
# shared object for ARCH. check_helper_arch rejects non-ELF, ELF32, big-endian
# and wrong-architecture files; a complete 64-byte header rejects truncated
# files whose first bytes happen to look right; and e_type must be ET_DYN, so
# a relocatable object or a position-dependent executable is refused instead of
# being installed as a libmpv the player can never load.
check_libmpv_elf() {
	local helper="$1" path="$2" size header e_type
	check_helper_arch "$helper" "$path"
	size="$(LC_ALL=C wc -c < "$path" 2>/dev/null | tr -d '[:space:]')" ||
		die "Cannot read $helper ($path) for ARCH=$ARCH"
	[[ "$size" =~ ^[0-9]+$ ]] || die "Cannot determine the size of $helper ($path) for ARCH=$ARCH"
	((size >= 64)) || die "$helper ($path) is only $size byte(s); required a complete ELF64 header (64 bytes) for ARCH=$ARCH"
	header="$(LC_ALL=C od -An -v -tx1 -N 20 < "$path" | tr -d '[:space:]')" ||
		die "Cannot read $helper ($path) for ARCH=$ARCH"
	e_type="${header:32:4}"
	case "$e_type" in
	0300) ;; # e_type = ET_DYN (3), little-endian
	*)
		die "$helper ($path) is not a shared object (e_type bytes ${e_type:-00}, expected ET_DYN=3); required ARCH=$ARCH"
		;;
	esac
}

# resolve_libmpv_source validates LIBMPV_SO. Bundling is opt-in unless
# REQUIRE_LIBMPV=1 is set: without it the .deb declares libmpv as a
# recommendation and the app falls back to other engines when the system has none.
resolve_libmpv_source() {
	LIBMPV_SRC="${LIBMPV_SO:-}"
	LIBMPV_SONAME=""
	LIBMPV_SONAME_KNOWN=0
	if [[ -z "$LIBMPV_SRC" ]]; then
		if [[ "${REQUIRE_LIBMPV:-0}" == "1" ]]; then
			die "REQUIRE_LIBMPV=1 requires LIBMPV_SO (set LIBMPV_SO to a compatible libmpv.so.2 or libmpv.so.1)"
		fi
		return 0
	fi

	[[ -f "$LIBMPV_SRC" ]] || die "LIBMPV_SO does not exist: $LIBMPV_SRC"
	# Catch the common mistake of bundling something that is not a Linux shared
	# library, or a library built for another architecture: the package would
	# install, but the player could not load it. Inspecting the ELF header bytes
	# works on every host and locale and does not need readelf.
	check_libmpv_elf LIBMPV_SO "$LIBMPV_SRC"
	libmpv_soname "$LIBMPV_SRC"
	if [[ -n "${LIBMPV_DEPS_DIR:-}" && ! -d "$LIBMPV_DEPS_DIR" ]]; then
		die "LIBMPV_DEPS_DIR does not exist: $LIBMPV_DEPS_DIR"
	fi
}

# link_libmpv_aliases adds the names libmpv_linux.go looks for (libmpv.so.2 and
# libmpv.so.1, beside the executable and in its lib directory) to a directory
# holding a bundled libmpv. When readelf gave the SONAME, the file is already
# under the loader's name and nothing is needed; without readelf the file
# keeps its own name, which may be libmpv.so.2.2.1 or anything else the player
# never asks for, and the package would ship a libmpv it cannot find.
link_libmpv_aliases() {
	local dir="$1" alias

	[[ -n "$LIBMPV_SRC" && -n "$LIBMPV_SONAME" ]] || return 0
	[[ "$LIBMPV_SONAME_KNOWN" == "1" ]] && return 0
	[[ -d "$dir" ]] || return 0
	for alias in libmpv.so.2 libmpv.so.1; do
		[[ "$alias" == "$LIBMPV_SONAME" ]] && continue
		ln -sfn "$LIBMPV_SONAME" "$dir/$alias"
		log "Linked $dir/$alias -> $LIBMPV_SONAME (SONAME guessed without readelf)"
	done
}

write_desktop_file() {
	local path="$1"
	cat >"$path" <<DESKTOP
[Desktop Entry]
Type=Application
Version=1.0
Name=$APP_DISPLAY_NAME
Comment=IPTV player with live channels, EPG and casting
Exec=binggantv %U
Icon=binggantv
Terminal=false
Categories=AudioVideo;Video;Player;
MimeType=$DESKTOP_MIME_TYPES
StartupWMClass=binggantv
DESKTOP
}

write_apprun() {
	local path="$1"
	cat >"$path" <<'APPRUN'
#!/bin/sh
# AppRun for binggantv: put the bundled ffmpeg/ffprobe on PATH and start the
# app. Bundled libmpv and its private dependencies carry $ORIGIN RUNPATHs, so
# nothing is added to LD_LIBRARY_PATH: that would shadow the host GTK/WebKit/
# OpenSSL stack and leak into every child process.
set -eu
APPDIR="$(cd "$(dirname "$0")" && pwd)"
export PATH="$APPDIR/usr/bin/bin:${PATH:-}"
exec "$APPDIR/usr/bin/binggantv" "$@"
APPRUN
	chmod 0755 "$path"
}

write_install_script() {
	local path="$1"
	cat >"$path" <<'INSTALL'
#!/bin/sh
# Install binggantv for the current user under ~/.local (override with PREFIX).
set -eu
here="$(cd "$(dirname "$0")" && pwd)"
prefix="${PREFIX:-$HOME/.local}"
case "$prefix" in
	/*) ;;
	*) prefix="$PWD/$prefix" ;;
esac
libdir="$prefix/lib/binggantv"
bindir="$prefix/bin"
manifest=".binggantv-package-files"
wrapper_dest="$bindir/binggantv"
desktop_dest="$prefix/share/applications/binggantv.desktop"
icon_dest="$prefix/share/icons/hicolor/256x256/apps/binggantv.png"

# Releases up to 3625505e shipped no package manifest. Their launcher put the
# bundled lib directory on LD_LIBRARY_PATH and the installer always replaced
# lib/libmpv.so*, so a genuine pre-manifest install can be upgraded safely even
# when this payload ships the same SONAME. A user can also authorize replacing
# a pre-manifest install explicitly with --replace-legacy or
# BINGGANTV_REPLACE_LEGACY=1.
replace_legacy=0
case "${BINGGANTV_REPLACE_LEGACY:-0}" in
1 | yes | true) replace_legacy=1 ;;
esac
for arg in "$@"; do
	case "$arg" in
	--replace-legacy) replace_legacy=1 ;;
	*) echo "error: unknown install.sh argument: $arg (use --replace-legacy)" >&2; exit 1 ;;
	esac
done

mkdir -p "$prefix" || { echo "error: cannot create $prefix" >&2; exit 1; }
prefix_phys="$(cd -P "$prefix" 2>/dev/null && pwd -P)" ||
	{ echo "error: cannot resolve $prefix" >&2; exit 1; }
quoted_libdir="$(printf '%s\n' "$libdir" | sed "s/'/'\\\\''/g")"

# physical_within_prefix prints the physical form of absolute path $1 when
# every symbolic link traversed while resolving it stays inside $prefix_phys,
# and fails otherwise. Components are resolved one at a time with readlink, so
# a hop that leaves the prefix and a later hop that returns still fails: the
# escape itself is refused, and no destination is ever collapsed through it.
# Missing trailing components are appended lexically (mkdir creates them as
# real directories), so a destination that does not exist yet is validated
# too. The install root is spelled either as $prefix or as its physical form.
physical_within_prefix() {
	_pwp_path="$1"
	case "$_pwp_path" in /*) ;; *) return 1 ;; esac
	if [ "$prefix_phys" = "/" ]; then
		_pwp_rel="${_pwp_path#/}"
		_pwp_phys="/"
	else
		case "$_pwp_path" in
		"$prefix_phys" | "$prefix_phys"/*)
			_pwp_rel="${_pwp_path#"$prefix_phys"}"
			_pwp_phys="$prefix_phys"
			;;
		"$prefix" | "$prefix"/*)
			_pwp_rel="${_pwp_path#"$prefix"}"
			_pwp_phys="$prefix_phys"
			;;
		*)
			return 1
			;;
		esac
	fi
	_pwp_hops=0
	while [ -n "$_pwp_rel" ]; do
		case "$_pwp_rel" in
		/*) _pwp_rel="${_pwp_rel#/}" ;;
		*) break ;;
		esac
	done
	while [ -n "$_pwp_rel" ]; do
		_pwp_comp="${_pwp_rel%%/*}"
		case "$_pwp_rel" in
		*/*) _pwp_rel="${_pwp_rel#*/}" ;;
		*) _pwp_rel="" ;;
		esac
		case "$_pwp_comp" in
		"" | .) continue ;;
		..)
			# ".." may climb within the prefix but never above it.
			if [ "$_pwp_phys" = "$prefix_phys" ] && [ "$prefix_phys" != "/" ]; then
				return 1
			fi
			_pwp_phys="${_pwp_phys%/*}"
			[ -n "$_pwp_phys" ] || _pwp_phys="/"
			continue
			;;
		esac
		_pwp_next="$_pwp_phys/$_pwp_comp"
		if [ -L "$_pwp_next" ]; then
			_pwp_hops=$((_pwp_hops + 1))
			[ "$_pwp_hops" -le 40 ] || return 1
			_pwp_target="$(readlink "$_pwp_next" 2>/dev/null)" || return 1
			[ -n "$_pwp_target" ] || return 1
			case "$_pwp_target" in
			/*)
				if [ "$prefix_phys" = "/" ]; then
					_pwp_rel="${_pwp_target#/}"
					_pwp_phys="/"
				else
					case "$_pwp_target" in
					"$prefix_phys" | "$prefix_phys"/*)
						_pwp_rel="${_pwp_target#"$prefix_phys"}"
						_pwp_phys="$prefix_phys"
						;;
					"$prefix" | "$prefix"/*)
						_pwp_rel="${_pwp_target#"$prefix"}"
						_pwp_phys="$prefix_phys"
						;;
					*)
						return 1
						;;
					esac
				fi
				;;
			*)
				if [ -n "$_pwp_rel" ]; then
					_pwp_rel="$_pwp_target/$_pwp_rel"
				else
					_pwp_rel="$_pwp_target"
				fi
				;;
			esac
			continue
		fi
		_pwp_phys="$_pwp_next"
	done
	printf '%s\n' "$_pwp_phys"
}

# Validate every directory the install will write into, before mkdir or any
# staged file can follow a symbolic link out of the prefix. A destination that
# does not exist yet is still checked component by component, so a symlinked
# PREFIX/bin cannot redirect the launcher into a sibling directory.
for _checked_dir in "$libdir" "$bindir" "$prefix/share/applications" \
	"$prefix/share/icons/hicolor/256x256/apps"; do
	if ! physical_within_prefix "$_checked_dir" >/dev/null; then
		echo "error: refusing to install into $prefix: $_checked_dir does not stay inside it" >&2
		exit 1
	fi
done

# Installs into the same prefix are serialized: two concurrent tarball
# installers must never interleave their staged trees or renames. A kernel
# lock (flock, or fcntl.flock through python3) is tied to the lock holder and
# released automatically when that process exits, so a crashed installer
# cannot leave a stale lock. The lock file is permanent state, never unlinked.
lock_file="$prefix/.binggantv-install.lock"
lock_holder=""
lock_dir=""
lock_dir_owned=0
lock_recover=""
lock_recover_owned=0
lock_fd=0
lock_timeout=120

release_lock() {
	if [ -n "$lock_holder" ]; then
		kill "$lock_holder" 2>/dev/null || true
		wait "$lock_holder" 2>/dev/null || true
		lock_holder=""
	fi
	if [ "$lock_recover_owned" = 1 ] && [ -n "$lock_recover" ]; then
		rm -rf "$lock_recover"
		lock_recover=""
		lock_recover_owned=0
	fi
	if [ "$lock_dir_owned" = 1 ] && [ -n "$lock_dir" ]; then
		rm -rf "$lock_dir"
		lock_dir=""
		lock_dir_owned=0
	fi
	if [ "$lock_fd" = 1 ]; then
		exec 9>&-
		lock_fd=0
	fi
}

# The cleanup state and the traps are in place before the lock is acquired:
# an installer interrupted while waiting must remove the python readiness file
# or the lock directory it may already have created, and `set -u` means every
# variable the handlers touch has to be initialized first.
# Stage every live entry beside its destination. Nothing in the installation
# changes until the complete staged set has been checked and built.
exe_new="$libdir/binggantv.binggantv-new.$$"
exe_old="$libdir/binggantv.binggantv-old.$$"
bin_new="$libdir/bin.binggantv-new.$$"
bin_old="$libdir/bin.binggantv-old.$$"
lib_new="$libdir/lib.binggantv-new.$$"
lib_old="$libdir/lib.binggantv-old.$$"
wrapper_tmp=""
wrapper_old="$bindir/.binggantv-wrapper-old.$$"
desktop_tmp=""
desktop_old="$prefix/share/applications/.binggantv.desktop-old.$$"
icon_tmp=""
icon_old="$prefix/share/icons/hicolor/256x256/apps/.binggantv.png-old.$$"
legacy_list=""
stage_lib=0
committed=0
installed_exe=0
installed_bin=0
installed_lib=0
installed_wrapper=0
installed_desktop=0
installed_icon=0
backed_exe=0
backed_bin=0
backed_lib=0
backed_wrapper=0
backed_desktop=0
backed_icon=0

rollback() {
	if [ "$installed_exe" = 1 ]; then rm -f "$libdir/binggantv" || true; installed_exe=0; fi
	if [ "$installed_bin" = 1 ]; then rm -rf "$libdir/bin" || true; installed_bin=0; fi
	if [ "$installed_lib" = 1 ]; then rm -rf "$libdir/lib" || true; installed_lib=0; fi
	if [ "$installed_wrapper" = 1 ]; then rm -f "$wrapper_dest" || true; installed_wrapper=0; fi
	if [ "$installed_desktop" = 1 ]; then rm -f "$desktop_dest" || true; installed_desktop=0; fi
	if [ "$installed_icon" = 1 ]; then rm -f "$icon_dest" || true; installed_icon=0; fi
	if [ "$backed_exe" = 1 ] && { [ -e "$exe_old" ] || [ -L "$exe_old" ]; }; then
		if ! mv "$exe_old" "$libdir/binggantv"; then
			echo "warning: cannot restore $libdir/binggantv from $exe_old" >&2
		fi
		backed_exe=0
	fi
	if [ "$backed_bin" = 1 ] && { [ -e "$bin_old" ] || [ -L "$bin_old" ]; }; then
		if ! mv "$bin_old" "$libdir/bin"; then
			echo "warning: cannot restore $libdir/bin from $bin_old" >&2
		fi
		backed_bin=0
	fi
	if [ "$backed_lib" = 1 ] && { [ -e "$lib_old" ] || [ -L "$lib_old" ]; }; then
		if ! mv "$lib_old" "$libdir/lib"; then
			echo "warning: cannot restore $libdir/lib from $lib_old" >&2
		fi
		backed_lib=0
	fi
	if [ "$backed_wrapper" = 1 ] && { [ -e "$wrapper_old" ] || [ -L "$wrapper_old" ]; }; then
		if ! mv "$wrapper_old" "$wrapper_dest"; then
			echo "warning: cannot restore $wrapper_dest from $wrapper_old" >&2
		fi
		backed_wrapper=0
	fi
	if [ "$backed_desktop" = 1 ] && { [ -e "$desktop_old" ] || [ -L "$desktop_old" ]; }; then
		if ! mv "$desktop_old" "$desktop_dest"; then
			echo "warning: cannot restore $desktop_dest from $desktop_old" >&2
		fi
		backed_desktop=0
	fi
	if [ "$backed_icon" = 1 ] && { [ -e "$icon_old" ] || [ -L "$icon_old" ]; }; then
		if ! mv "$icon_old" "$icon_dest"; then
			echo "warning: cannot restore $icon_dest from $icon_old" >&2
		fi
		backed_icon=0
	fi
}

cleanup() {
	if [ "$committed" != 1 ]; then
		rollback
	fi
	rm -rf "$exe_new" "$bin_new" "$lib_new"
	if [ -n "$wrapper_tmp" ]; then
		rm -f "$wrapper_tmp"
	fi
	if [ -n "$desktop_tmp" ]; then
		rm -f "$desktop_tmp"
	fi
	if [ -n "$icon_tmp" ]; then
		rm -f "$icon_tmp"
	fi
	if [ -n "$legacy_list" ]; then
		rm -f "$legacy_list"
	fi
	rm -f "$lock_file.ready.$$"
	release_lock
}
trap 'cleanup' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

if command -v flock >/dev/null 2>&1; then
	exec 9>"$lock_file"
	lock_fd=1
	if ! flock -w "$lock_timeout" 9; then
		exec 9>&-
		lock_fd=0
		echo "error: timed out waiting for another binggantv installer (lock: $lock_file)" >&2
		exit 1
	fi
elif command -v python3 >/dev/null 2>&1; then
	# The background holder owns the flock for as long as this installer
	# runs. It watches its parent so an abnormally killed installer cannot
	# leave an orphan holding the lock forever.
	lock_ready="$lock_file.ready.$$"
	rm -f "$lock_ready"
	python3 - "$lock_file" "$lock_ready" "$lock_timeout" <<'PY' &
import fcntl, os, sys, time

path, ready, timeout = sys.argv[1], sys.argv[2], float(sys.argv[3])
fd = os.open(path, os.O_RDWR | os.O_CREAT, 0o600)
deadline = time.time() + timeout
while True:
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        break
    except OSError:
        if time.time() >= deadline:
            sys.exit(1)
        time.sleep(0.2)
open(ready, "w").close()
parent = os.getppid()
while True:
    time.sleep(0.5)
    if os.getppid() != parent:
        break
PY
	lock_holder=$!
	while [ ! -f "$lock_ready" ]; do
		if ! kill -0 "$lock_holder" 2>/dev/null; then
			rm -f "$lock_ready"
			echo "error: timed out waiting for another binggantv installer (lock: $lock_file)" >&2
			exit 1
		fi
		sleep 1
	done
	rm -f "$lock_ready"
else
	# Last resort: an atomic lock directory whose owner pid is checked, so a
	# crashed owner does not block later installs forever. Dead-PID recovery is
	# serialized through a separate recovery directory and re-verified before
	# removal so two contenders can never delete a freshly acquired lock. An
	# ownerless lock directory (no valid numeric pid) is never deleted blindly:
	# after a bounded grace period the installer fails cleanly for manual cleanup.
	lock_dir="$lock_file.d"
	lock_recover="$lock_file.recover.d"
	tries=0
	empty_tries=0
	while ! mkdir "$lock_dir" 2>/dev/null; do
		owner="$(cat "$lock_dir/pid" 2>/dev/null || true)"
		case "$owner" in
		''|*[!0-9]*)
			empty_tries=$((empty_tries + 1))
			if [ "$empty_tries" -ge 10 ]; then
				echo "error: lock directory $lock_dir has no valid owner pid after ${empty_tries}s; remove it manually if no other binggantv installer is running" >&2
				exit 1
			fi
			;;
		*)
			empty_tries=0
			if [ "$owner" != "$$" ] && ! kill -0 "$owner" 2>/dev/null; then
				if mkdir "$lock_recover" 2>/dev/null; then
					lock_recover_owned=1
					recheck="$(cat "$lock_dir/pid" 2>/dev/null || true)"
					if [ "$recheck" = "$owner" ] && ! kill -0 "$recheck" 2>/dev/null; then
						rm -rf "$lock_dir"
					fi
					rmdir "$lock_recover" 2>/dev/null || rm -rf "$lock_recover"
					lock_recover_owned=0
					continue
				fi
			fi
			;;
		esac
		tries=$((tries + 1))
		if [ "$tries" -ge "$lock_timeout" ]; then
			echo "error: timed out waiting for another binggantv installer (lock: $lock_dir)" >&2
			exit 1
		fi
		sleep 1
	done
	lock_dir_owned=1
	printf '%s\n' "$$" > "$lock_dir/pid.tmp.$$" && mv -f "$lock_dir/pid.tmp.$$" "$lock_dir/pid"
fi

mkdir -p "$libdir" "$bindir" "$prefix/share/applications" \
	"$prefix/share/icons/hicolor/256x256/apps"



# validate_manifest_parents refuses any relative path in manifest $2 whose
# parent component inside root $1 is a symbolic link (or exists but is not a
# directory). The staged library tree carries user entries forward with cp -RP,
# so a link such as mpv -> /outside would otherwise make the later rm or
# overlay delete or write files outside the installation. It runs before
# anything is removed or copied, so a failure aborts the install with the live
# tree untouched.
validate_manifest_parents() {
	[ -f "$2" ] || return 0
	while IFS= read -r _check_rel; do
		case "$_check_rel" in
		"" | /* | .. | ../* | */.. | */../*) continue ;;
		esac
		_check_dir="$1"
		_check_rest="$_check_rel"
		while :; do
			case "$_check_rest" in
			*/*) _check_component="${_check_rest%%/*}"; _check_rest="${_check_rest#*/}" ;;
			*) break ;;
			esac
			_check_dir="$_check_dir/$_check_component"
			if [ -L "$_check_dir" ]; then
				echo "error: refusing to $3 $1/$_check_rel: $_check_component is a symbolic link inside the binggantv install" >&2
				exit 1
			fi
			if [ -e "$_check_dir" ] && [ ! -d "$_check_dir" ]; then
				echo "error: refusing to $3 $1/$_check_rel: $_check_component is not a directory inside the binggantv install" >&2
				exit 1
			fi
		done
	done < "$2"
}

remove_owned() {
	# $1 = lib root, $2 = manifest of package-owned relative paths
	[ -f "$2" ] || return 0
	validate_manifest_parents "$1" "$2" "remove"
	while IFS= read -r owned; do
		case "$owned" in
		"" | /* | .. | ../* | */.. | */../*) continue ;;
		esac
		rm -f "$1/$owned"
	done < "$2"
}

manifest_owns() {
	# $1 = manifest, $2 = relative path
	[ -f "$1" ] || return 1
	while IFS= read -r listed; do
		if [ "$listed" = "$2" ]; then
			return 0
		fi
	done < "$1"
	return 1
}

# physical_path prints the physical form of absolute path $1. Every existing
# component is resolved the way the kernel resolves it (cd -P follows symbolic
# links), and a non-existent remainder is appended lexically, so two spellings
# of the same directory compare equal even before it exists. Relative paths and
# unresolvable roots fail.
physical_path() {
	_pp_path="$1"
	case "$_pp_path" in /*) ;; *) return 1 ;; esac
	_pp_rest=""
	while [ ! -d "$_pp_path" ]; do
		_pp_base="$(basename "$_pp_path" 2>/dev/null)" || return 1
		_pp_parent="$(dirname "$_pp_path" 2>/dev/null)" || return 1
		if [ -z "$_pp_base" ] || [ "$_pp_parent" = "$_pp_path" ]; then
			return 1
		fi
		_pp_rest="/$_pp_base$_pp_rest"
		_pp_path="$_pp_parent"
	done
	_pp_phys="$(cd -P "$_pp_path" 2>/dev/null && pwd -P)" || return 1
	printf '%s%s\n' "${_pp_phys%/}" "$_pp_rest"
}

# wrapper_stored_libdir prints the libdir value the launcher at $bindir records.
# The launcher writes it as single-quoted shell text; it is decoded here as
# data and never passed to eval, so quotes, $ or backticks in the path stay
# literal. A launcher without a well-formed libdir= line prints nothing.
wrapper_stored_libdir() {
	_wsl_found=0
	_wsl_value=""
	while IFS= read -r _wsl_line; do
		case "$_wsl_line" in
		"libdir='"*"'" )
			_wsl_value="${_wsl_line#"libdir='"}"
			_wsl_value="${_wsl_value%"'"}"
			_wsl_found=1
			break
			;;
		esac
	done < "$bindir/binggantv"
	[ "$_wsl_found" = 1 ] || return 1
	_wsl_decoded=""
	_wsl_rest="$_wsl_value"
	while :; do
		case "$_wsl_rest" in
		*"'\''"*)
			_wsl_decoded="${_wsl_decoded}${_wsl_rest%%"'\''"*}'"
			_wsl_rest="${_wsl_rest#*"'\''"}"
			;;
		*) break ;;
		esac
	done
	printf '%s\n' "$_wsl_decoded$_wsl_rest"
}

# Packages before the manifest shipped no ownership record. Only a genuine
# binggantv installation may be upgraded that way: the installed executable,
# or the launcher wrapper that points at it, must already exist. The stored
# libdir is parsed as data and compared by physical directory identity, so
# equivalent spellings (a trailing slash, //, or a symlinked prefix) still
# name this installation instead of blocking the migration.
wrapper_points_at_install() {
	[ -f "$bindir/binggantv" ] || return 1
	_stored_libdir="$(wrapper_stored_libdir)" || return 1
	[ -n "$_stored_libdir" ] || return 1
	_stored_phys="$(physical_path "$_stored_libdir")" || return 1
	_install_phys="$(physical_path "$libdir")" || return 1
	[ "$_stored_phys" = "$_install_phys" ]
}

pre_manifest_install() {
	if [ -f "$libdir/binggantv" ] || [ -L "$libdir/binggantv" ]; then
		return 0
	fi
	wrapper_points_at_install
}

# The 3625505e launcher put $libdir/lib on LD_LIBRARY_PATH; its heredoc kept
# "$libdir" literal, so that line is a stable signature of the release that
# shipped bundled libraries without a manifest. Only a launcher that both names
# this installation and carries that block proves a pre-manifest package
# created the lib directory.
legacy_launcher_owns_libraries() {
	wrapper_points_at_install || return 1
	_legacy_ld_marker='LD_LIBRARY''_PATH="$libdir/lib'
	grep -Fq "$_legacy_ld_marker" "$bindir/binggantv" 2>/dev/null
}

# elf_is_shared_object_library reports whether $1 is an ELF64 little-endian
# shared object: ET_DYN with a complete, in-bounds program header table, no
# PT_INTERP and no DF_1_PIE. The legacy installer shipped bundled .so files,
# never executables, so this shape distinguishes package state from a copied
# executable such as a dynamic PIE (/usr/bin/true has PT_INTERP) or a static
# PIE, which carries DF_1_PIE in its PT_DYNAMIC segment. Everything is read
# with POSIX od because this function is embedded in the generated #!/bin/sh
# installer, where Bash substring expansion is a syntax error under Dash.
elf_is_shared_object_library() {
	[ -f "$1" ] || return 1
	_elf_magic="$(LC_ALL=C od -An -v -tx1 -N 4 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	[ "$_elf_magic" = "7f454c46" ] || return 1
	_elf_size="$(LC_ALL=C wc -c < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	case "$_elf_size" in '' | *[!0-9]*) return 1 ;; esac
	[ "$_elf_size" -ge 64 ] || return 1
	_elf_class="$(LC_ALL=C od -An -v -tx1 -j 4 -N 1 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	_elf_data="$(LC_ALL=C od -An -v -tx1 -j 5 -N 1 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	# ELFCLASS64 (2) and ELFDATA2LSB (1): the only shape Linux packages ship.
	[ "$_elf_class" = "02" ] && [ "$_elf_data" = "01" ] || return 1
	_elf_type="$(LC_ALL=C od -An -v -tu2 -j 16 -N 2 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	[ "$_elf_type" = "3" ] || return 1
	_elf_phoff="$(LC_ALL=C od -An -v -tu8 -j 32 -N 8 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	_elf_ehsize="$(LC_ALL=C od -An -v -tu2 -j 52 -N 2 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	_elf_phentsize="$(LC_ALL=C od -An -v -tu2 -j 54 -N 2 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	_elf_phnum="$(LC_ALL=C od -An -v -tu2 -j 56 -N 2 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
	case "$_elf_phoff" in '' | *[!0-9]*) return 1 ;; esac
	case "$_elf_ehsize" in '' | *[!0-9]*) return 1 ;; esac
	case "$_elf_phentsize" in '' | *[!0-9]*) return 1 ;; esac
	case "$_elf_phnum" in '' | *[!0-9]*) return 1 ;; esac
	[ "$_elf_ehsize" -eq 64 ] || return 1
	[ "$_elf_phentsize" -eq 56 ] || return 1
	[ "$_elf_phnum" -ge 1 ] || return 1
	# The table cannot start inside the ELF header or run past the file.
	[ "$_elf_phoff" -ge "$_elf_ehsize" ] || return 1
	[ "$_elf_phoff" -lt "$_elf_size" ] || return 1
	[ $((_elf_phoff + _elf_phnum * _elf_phentsize)) -le "$_elf_size" ] || return 1
	_elf_pie=0
	_elf_index=0
	while [ "$_elf_index" -lt "$_elf_phnum" ]; do
		_elf_offset=$((_elf_phoff + _elf_index * _elf_phentsize))
		_elf_ptype="$(LC_ALL=C od -An -v -tu4 -j "$_elf_offset" -N 4 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
		case "$_elf_ptype" in '' | *[!0-9]*) return 1 ;; esac
		# PT_INTERP (3) makes the file an executable PIE, not a library.
		[ "$_elf_ptype" = "3" ] && return 1
		if [ "$_elf_ptype" = "2" ]; then
			_elf_dyn_offset="$(LC_ALL=C od -An -v -tu8 -j $((_elf_offset + 8)) -N 8 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
			_elf_dyn_size="$(LC_ALL=C od -An -v -tu8 -j $((_elf_offset + 32)) -N 8 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
			case "$_elf_dyn_offset" in '' | *[!0-9]*) return 1 ;; esac
			case "$_elf_dyn_size" in '' | *[!0-9]*) return 1 ;; esac
			# A PT_DYNAMIC that is not a whole number of Elf64_Dyn entries or
			# runs past the file is not a shape the package ever shipped, so
			# the file stays ambiguous (preserved) instead of removed.
			[ "$_elf_dyn_size" -ge 16 ] || return 1
			[ $((_elf_dyn_size % 16)) -eq 0 ] || return 1
			[ $((_elf_dyn_offset + _elf_dyn_size)) -le "$_elf_size" ] || return 1
			_elf_dyn_index=0
			while [ "$_elf_dyn_index" -lt $((_elf_dyn_size / 16)) ]; do
				_elf_dyn_entry=$((_elf_dyn_offset + _elf_dyn_index * 16))
				_elf_dyn_tag="$(LC_ALL=C od -An -v -tu8 -j "$_elf_dyn_entry" -N 8 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
				_elf_dyn_val="$(LC_ALL=C od -An -v -tu8 -j $((_elf_dyn_entry + 8)) -N 8 < "$1" 2>/dev/null | tr -d '[:space:]')" || return 1
				case "$_elf_dyn_tag" in '' | *[!0-9]*) return 1 ;; esac
				case "$_elf_dyn_val" in '' | *[!0-9]*) return 1 ;; esac
				# DT_NULL ends the segment.
				[ "$_elf_dyn_tag" = "0" ] && break
				# DT_FLAGS_1 (0x6ffffffb) with DF_1_PIE (0x08000000): the file
				# is a static PIE executable, not a shared object.
				if [ "$_elf_dyn_tag" = "1879048187" ] &&
					[ $((_elf_dyn_val & 134217728)) -ne 0 ]; then
					_elf_pie=1
				fi
				_elf_dyn_index=$((_elf_dyn_index + 1))
			done
		fi
		_elf_index=$((_elf_index + 1))
	done
	[ "$_elf_pie" = 1 ] && return 1
	return 0
}

# legacy_owned_library reports whether a pre-manifest package demonstrably
# shipped the relative path $1 under lib/. The 3625505e installer replaced
# libmpv.so and libmpv.so.<N> unconditionally and copied every other payload
# file, so in a launcher-marked legacy install those paths are package state.
# The file must still be an ELF shared object (not merely start with the ELF
# magic), so an executable or an arbitrary user file with the same name stays
# refused.
legacy_owned_library() {
	legacy_launcher_owns_libraries || return 1
	case "$1" in
	libmpv.so | libmpv.so.[0-9]* | mpv/*) ;;
	*) return 1 ;;
	esac
	[ -f "$lib_new/$1" ] || return 1
	elf_is_shared_object_library "$lib_new/$1"
}

# $1 = path of a symlink in the staged library tree. True when its target
# resolves inside the install root: a link that leaves the root could redirect
# the upgrade elsewhere, so it is not package state.
symlink_inside_install_root() {
	_link_target="$(readlink "$1" 2>/dev/null)" || return 1
	case "$_link_target" in
	/*) _link_path="$_link_target" ;;
	*) _link_path="$(dirname "$1")/$_link_target" ;;
	esac
	_link_parent="$(cd -P "$(dirname "$_link_path")" 2>/dev/null && pwd)" || return 1
	_link_resolved="$_link_parent/$(basename "$_link_path")"
	_libdir_phys="$(cd -P "$libdir" 2>/dev/null && pwd)" || return 1
	case "$_link_resolved" in
	"$_libdir_phys" | "$_libdir_phys"/*) return 0 ;;
	esac
	return 1
}

rm -rf "$exe_new" "$bin_new" "$lib_new"
cp -f "$here/binggantv" "$exe_new"
chmod 0755 "$exe_new"

mkdir -p "$bin_new"
if [ -d "$libdir/bin" ]; then
	cp -RP "$libdir/bin/." "$bin_new/"
fi
# Replace files owned by the package, including components omitted in this
# edition. Preserve unrelated files the user added to the tools directory.
for component in ffmpeg ffprobe; do
	rm -f "$bin_new/$component"
	if [ -f "$here/bin/$component" ]; then
		cp "$here/bin/$component" "$bin_new/$component"
		chmod 0755 "$bin_new/$component"
	fi
done
# The player loads <exedir>/lib/libmpv.so.* before the system copy. This
# directory may also hold libraries the user supplied, so only the paths the
# package manifest lists are package-owned: those are replaced or removed and
# every other file survives upgrades. The replacement tree is built beside the
# live directory, checked for unowned collisions, then swapped under the
# prefix lock with rollback.
if [ -d "$here/lib" ] || [ -e "$libdir/lib" ] || [ -L "$libdir/lib" ]; then
	stage_lib=1
	mkdir -p "$lib_new"
	if [ -d "$libdir/lib" ]; then
		# Carry user files forward; cp -RP copies a symbolic link as a link,
		# never through it.
		cp -RP "$libdir/lib/." "$lib_new/"
	fi
	# Validate every parent component of every path the previous manifest
	# lists, and of every payload destination, before removing or overlaying
	# anything. A symlinked parent such as mpv -> /outside would otherwise
	# make the removal below or the overlay later write outside the install.
	validate_manifest_parents "$lib_new" "$lib_new/$manifest" "remove"
	if [ -f "$here/lib/$manifest" ]; then
		validate_manifest_parents "$here/lib" "$here/lib/$manifest" "package"
		validate_manifest_parents "$lib_new" "$here/lib/$manifest" "overlay"
	fi
	if [ -d "$libdir/lib" ]; then
		# Drop everything the previous package owned before this version's
		# payload (if any) is overlaid.
		remove_owned "$lib_new" "$lib_new/$manifest"
		rm -f "$lib_new/$manifest"
	fi
	# A pre-manifest release left no ownership record, but a launcher-marked
	# legacy install proves the package replaced libmpv.so and libmpv.so.<N>.
	# Those file names are the package's own, so verified shared objects are
	# removed during staged removal even when this payload ships no lib
	# directory at all, and an edition without bundled libraries cannot leave
	# them in the player's lookup path. Files under mpv/ have arbitrary names:
	# the legacy installer copied every payload dependency there, but a user
	# may just as well have placed their own library at the same place. They
	# are only removed when --replace-legacy explicitly authorizes replacing
	# the pre-manifest install. Classify every path against the intact staged
	# tree first: a legacy alias such as libmpv.so.2 -> libmpv.so.1 must not
	# fail classification because removing libmpv.so.1 already made it
	# dangling. Only then remove the collected paths.
	if [ -d "$libdir/lib" ] && [ ! -f "$libdir/lib/$manifest" ] && legacy_launcher_owns_libraries; then
		legacy_list="$libdir/.binggantv-legacy-cleanup.$$"
		rm -f "$legacy_list"
		for _legacy_path in "$lib_new"/libmpv.so "$lib_new"/libmpv.so.[0-9]*; do
			[ -e "$_legacy_path" ] || [ -L "$_legacy_path" ] || continue
			legacy_owned_library "${_legacy_path#"$lib_new"/}" || continue
			printf '%s\n' "$_legacy_path" >> "$legacy_list"
		done
		if [ "$replace_legacy" = 1 ] &&
			[ ! -L "$lib_new/mpv" ] && [ -d "$lib_new/mpv" ]; then
			for _legacy_path in "$lib_new"/mpv/*; do
				[ -e "$_legacy_path" ] || [ -L "$_legacy_path" ] || continue
				legacy_owned_library "${_legacy_path#"$lib_new"/}" || continue
				printf '%s\n' "$_legacy_path" >> "$legacy_list"
			done
		fi
		if [ -f "$legacy_list" ]; then
			while IFS= read -r _legacy_path; do
				rm -f "$_legacy_path"
			done < "$legacy_list"
			rm -f "$legacy_list"
		fi
		legacy_list=""
	fi
	if [ -d "$here/lib" ]; then
		# Overlaying the payload must never replace a file the previous
		# package did not own: check every incoming package path against the
		# live tree before anything is copied. A previous manifest proves
		# ownership. Without one (a release that predates the manifest), a
		# symbolic link that stays inside the install root, a launcher-marked
		# pre-manifest install whose ELF libmpv/dependencies this payload
		# replaces, or an explicit --replace-legacy authorization are positive
		# evidence of package state; a regular file may still be user-supplied
		# (for example their own libmpv.so.2), so an ambiguous collision is
		# refused instead of overwritten.
		if [ -f "$here/lib/$manifest" ]; then
			pre_manifest=0
			if [ ! -f "$libdir/lib/$manifest" ] && pre_manifest_install; then
				pre_manifest=1
			fi
			while IFS= read -r incoming; do
				case "$incoming" in
				"" | /* | .. | ../* | */.. | */../*) continue ;;
				esac
				if [ -e "$lib_new/$incoming" ] || [ -L "$lib_new/$incoming" ]; then
					if [ "$pre_manifest" = 1 ]; then
						if [ -L "$lib_new/$incoming" ]; then
							if ! symlink_inside_install_root "$lib_new/$incoming"; then
								echo "error: refusing to overwrite $libdir/lib/$incoming: its symbolic link does not stay inside the binggantv install" >&2
								exit 1
							fi
						elif [ -f "$lib_new/$incoming" ] &&
							{ [ "$replace_legacy" = 1 ] || legacy_owned_library "$incoming"; }; then
							: # an explicitly authorized or demonstrably legacy package file
						else
							echo "error: refusing to overwrite $libdir/lib/$incoming: no package manifest proves a previous binggantv package owns it (use --replace-legacy or BINGGANTV_REPLACE_LEGACY=1 to authorize replacing a pre-manifest install)" >&2
							exit 1
						fi
					elif ! manifest_owns "$libdir/lib/$manifest" "$incoming"; then
						echo "error: refusing to overwrite $libdir/lib/$incoming: it is not owned by a previous binggantv package" >&2
						exit 1
					fi
					# cp follows a destination symbolic link and would write
					# the payload through it into the link's target. Unlink an
					# approved link first so the payload replaces the link
					# itself and never modifies its target.
					if [ -L "$lib_new/$incoming" ]; then
						rm -f "$lib_new/$incoming"
					fi
				fi
			done < "$here/lib/$manifest"
		fi
		cp -RP "$here/lib/." "$lib_new/"
	fi
fi

# Refuse a launcher destination mv would misread: a directory (mv moves the
# wrapper inside it) or a path whose parent chain escapes the prefix. The
# chain is walked one link at a time with a bounded number of hops; every link
# and the final target must resolve inside the physical prefix, and a loop is
# refused. A parent component that leaves the prefix is refused even when a
# later component would resolve back inside. This runs before anything is
# committed, so a refusal leaves the installation untouched.
wrapper_within_prefix() {
	_wwp_dir="$(physical_within_prefix "$(dirname "$1")")" || return 1
	if [ "$prefix_phys" = "/" ]; then
		return 0
	fi
	case "$_wwp_dir" in
	"$prefix_phys" | "$prefix_phys"/*) return 0 ;;
	esac
	return 1
}

# The destination may not exist yet, but its parent directories already have
# to stay inside the prefix: mv would otherwise follow a symlinked PREFIX/bin
# and publish the launcher in a sibling directory.
if ! wrapper_within_prefix "$wrapper_dest"; then
	echo "error: refusing to install $wrapper_dest: its path does not stay inside $prefix" >&2
	exit 1
fi

if [ -L "$wrapper_dest" ]; then
	_wrapper_link="$wrapper_dest"
	_wrapper_hops=0
	while [ -L "$_wrapper_link" ]; do
		_wrapper_hops=$((_wrapper_hops + 1))
		if [ "$_wrapper_hops" -gt 40 ]; then
			echo "error: refusing to install $wrapper_dest: its symbolic link chain is too deep or loops" >&2
			exit 1
		fi
		if ! wrapper_within_prefix "$_wrapper_link"; then
			echo "error: refusing to install $wrapper_dest: its symbolic link does not stay inside $prefix" >&2
			exit 1
		fi
		_wrapper_target="$(readlink "$_wrapper_link" 2>/dev/null)" || {
			echo "error: refusing to install $wrapper_dest: cannot read its symbolic link" >&2
			exit 1
		}
		case "$_wrapper_target" in
		/*) _wrapper_link="$_wrapper_target" ;;
		*) _wrapper_link="$(dirname "$_wrapper_link")/$_wrapper_target" ;;
		esac
	done
	if ! wrapper_within_prefix "$_wrapper_link"; then
		echo "error: refusing to install $wrapper_dest: its symbolic link does not stay inside $prefix" >&2
		exit 1
	fi
	if [ -d "$wrapper_dest" ]; then
		echo "error: refusing to install $wrapper_dest: a directory is in the way" >&2
		exit 1
	fi
elif [ -d "$wrapper_dest" ]; then
	echo "error: refusing to install $wrapper_dest: a directory is in the way" >&2
	exit 1
fi

# install_staged moves staged file $1 onto $2. A directory destination is
# refused instead of having the file moved inside it: mv -T (GNU coreutils,
# BusyBox) rejects that, and the destination is re-checked before the plain
# fallback.
install_staged() {
	if [ -d "$2" ]; then
		return 1
	fi
	if ! mv -T "$1" "$2" 2>/dev/null; then
		if [ -d "$2" ]; then
			return 1
		fi
		mv -f "$1" "$2" || return 1
	fi
	return 0
}

# Stage the launcher, desktop entry and icon beside their destinations before
# any live entry is replaced. A permission error while staging aborts with the
# installation untouched; the staged files are published under the same
# rollback as the executable, tools and libraries.
wrapper_tmp="$bindir/.binggantv-wrapper.$$"
{
	printf "#!/bin/sh\nlibdir='%s'\n" "$quoted_libdir"
	cat <<'EOF'
PATH="$libdir/bin:${PATH:-}"; export PATH
exec "$libdir/binggantv" "$@"
EOF
} > "$wrapper_tmp" || { echo "error: cannot stage $wrapper_dest" >&2; exit 1; }
chmod 0755 "$wrapper_tmp" || { echo "error: cannot stage $wrapper_dest" >&2; exit 1; }

desktop_tmp=""
if [ -f "$here/binggantv.desktop" ]; then
	if [ -d "$desktop_dest" ]; then
		echo "error: refusing to install $desktop_dest: a directory is in the way" >&2
		exit 1
	fi
	desktop_tmp="$prefix/share/applications/.binggantv.desktop.$$"
	# Desktop entries unescape the value before unquoting the Exec argument.
	# Use a fixed executable because some launchers check it before expanding %%.
	exec_path=$(printf '%s\n' "$bindir/binggantv" |
		sed -e 's/\\/\\\\\\\\/g' -e 's/["$`]/\\\\&/g' -e 's/%/%%/g') ||
		{ echo "error: cannot stage $desktop_dest" >&2; exit 1; }
	{
		while IFS= read -r line; do
			case "$line" in
				Exec=*) printf 'Exec=/bin/sh "%s" %%U\n' "$exec_path" ;;
				*) printf '%s\n' "$line" ;;
			esac
		done < "$here/binggantv.desktop"
	} > "$desktop_tmp" || { echo "error: cannot stage $desktop_dest" >&2; exit 1; }
fi

icon_tmp=""
if [ -f "$here/binggantv.png" ]; then
	if [ -d "$icon_dest" ]; then
		echo "error: refusing to install $icon_dest: a directory is in the way" >&2
		exit 1
	fi
	icon_tmp="$prefix/share/icons/hicolor/256x256/apps/.binggantv.png.$$"
	cp -f "$here/binggantv.png" "$icon_tmp" || { echo "error: cannot stage $icon_dest" >&2; exit 1; }
	chmod 0644 "$icon_tmp" || { echo "error: cannot stage $icon_dest" >&2; exit 1; }
fi

# Swap every staged entry into place. Live destinations are moved aside first;
# any failure restores all of them and leaves the installation as it was. The
# backups are kept until every staged file, including the launcher and desktop
# entry, has been published.
if [ -e "$libdir/binggantv" ] || [ -L "$libdir/binggantv" ]; then
	rm -rf "$exe_old"
	mv "$libdir/binggantv" "$exe_old" || { echo "error: cannot move $libdir/binggantv" >&2; exit 1; }
	backed_exe=1
fi
if [ -e "$libdir/bin" ] || [ -L "$libdir/bin" ]; then
	rm -rf "$bin_old"
	mv "$libdir/bin" "$bin_old" || { echo "error: cannot move $libdir/bin" >&2; exit 1; }
	backed_bin=1
fi
if [ "$stage_lib" = 1 ] && { [ -e "$libdir/lib" ] || [ -L "$libdir/lib" ]; }; then
	rm -rf "$lib_old"
	mv "$libdir/lib" "$lib_old" || { echo "error: cannot move $libdir/lib" >&2; exit 1; }
	backed_lib=1
fi
if [ -e "$wrapper_dest" ] || [ -L "$wrapper_dest" ]; then
	rm -rf "$wrapper_old"
	mv "$wrapper_dest" "$wrapper_old" || { echo "error: cannot move $wrapper_dest" >&2; exit 1; }
	backed_wrapper=1
fi
if [ -n "$desktop_tmp" ] && { [ -e "$desktop_dest" ] || [ -L "$desktop_dest" ]; }; then
	rm -rf "$desktop_old"
	mv "$desktop_dest" "$desktop_old" || { echo "error: cannot move $desktop_dest" >&2; exit 1; }
	backed_desktop=1
fi
if [ -n "$icon_tmp" ] && { [ -e "$icon_dest" ] || [ -L "$icon_dest" ]; }; then
	rm -rf "$icon_old"
	mv "$icon_dest" "$icon_old" || { echo "error: cannot move $icon_dest" >&2; exit 1; }
	backed_icon=1
fi

mv "$exe_new" "$libdir/binggantv" || { echo "error: cannot install $libdir/binggantv" >&2; exit 1; }
installed_exe=1
mv "$bin_new" "$libdir/bin" || { echo "error: cannot install $libdir/bin" >&2; exit 1; }
installed_bin=1
if [ "$stage_lib" = 1 ]; then
	# mv -T (GNU coreutils, BusyBox) refuses to move a directory inside an
	# existing one. Under the prefix lock a cooperating installer cannot
	# recreate the destination; without -T the check below still prevents mv
	# from nesting the new tree inside $libdir/lib and reporting success.
	if [ -e "$libdir/lib" ] || [ -L "$libdir/lib" ]; then
		echo "error: $libdir/lib reappeared during the install; refusing to nest the new tree inside it" >&2
		exit 1
	fi
	if ! mv -T "$lib_new" "$libdir/lib" 2>/dev/null; then
		if [ -e "$libdir/lib" ] || [ -L "$libdir/lib" ]; then
			echo "error: $libdir/lib reappeared during the install; refusing to nest the new tree inside it" >&2
			exit 1
		fi
		mv "$lib_new" "$libdir/lib" || { echo "error: cannot install $libdir/lib" >&2; exit 1; }
	fi
	installed_lib=1
fi
if ! install_staged "$wrapper_tmp" "$wrapper_dest"; then
	echo "error: cannot install $wrapper_dest" >&2
	exit 1
fi
wrapper_tmp=""
installed_wrapper=1
if [ -n "$desktop_tmp" ]; then
	if ! install_staged "$desktop_tmp" "$desktop_dest"; then
		echo "error: cannot install $desktop_dest" >&2
		exit 1
	fi
	desktop_tmp=""
	installed_desktop=1
fi
if [ -n "$icon_tmp" ]; then
	if ! install_staged "$icon_tmp" "$icon_dest"; then
		echo "error: cannot install $icon_dest" >&2
		exit 1
	fi
	icon_tmp=""
	installed_icon=1
fi
committed=1
rm -rf "$exe_old" "$bin_old" "$lib_old" "$wrapper_old" "$desktop_old" "$icon_old"
if [ "$stage_lib" = 1 ] && [ ! -d "$here/lib" ]; then
	# This edition bundles no libmpv. Only package-owned paths were removed
	# above; prune directories that are now empty and keep anything the user
	# added.
	rmdir "$libdir/lib/mpv" 2>/dev/null || true
	rmdir "$libdir/lib" 2>/dev/null || true
fi

if command -v update-desktop-database >/dev/null 2>&1; then
	update-desktop-database "$prefix/share/applications" >/dev/null 2>&1 || true
fi
if command -v gtk-update-icon-cache >/dev/null 2>&1; then
	gtk-update-icon-cache -t "$prefix/share/icons/hicolor" >/dev/null 2>&1 || true
fi

echo "installed binggantv to $libdir"
echo "run: $bindir/binggantv"
if [ ! -d "$here/lib" ]; then
	echo "note: libmpv is not bundled; install libmpv2 (Debian/Ubuntu: apt install libmpv2,"
	echo "      or libmpv1 on releases that predate it) for in-app playback, otherwise"
	echo "      binggantv falls back to other engines."
fi
INSTALL
	chmod 0755 "$path"
}

# build_tags and build_ldflags are what `mygo build` would pass. A plain
# `go build` without them ships a development binary: without mygo_noinspector
# it carries the native UI inspector (a debug socket), and without the package
# -X flags it has no name, version, identifier, URL schemes or file
# extensions, so deep links and "open with" stop working. Both are set here by
# hand from mygo.json, since this path never reads it through mygo.
build_tags() {
	printf 'mygo_nodownload,mygo_noinspector\n'
}

# MYGO_LDFLAGS appends extra -X flags, as in package_macos.sh.
build_ldflags() {
	local ldflags="-s -w -X github.com/egoist/mygo.production=1"
	local assignment
	for assignment in "packageName=$APP_DISPLAY_NAME" "packageVersion=$VERSION" \
		"packageIdentifier=$BUNDLE_ID" "packageURLSchemes=$URL_SCHEMES" \
		"packageFileExtensions=$FILE_EXTENSIONS"; do
		assignment="github.com/egoist/mygo.$assignment"
		# cmd/go recognizes quotes at the start of an entire linker argument.
		if [[ "$assignment" == *[$' \t\r\n']* ]]; then
			if [[ "$assignment" != *"'"* ]]; then
				assignment="'$assignment'"
			elif [[ "$assignment" != *'"'* ]]; then
				assignment="\"$assignment\""
			else
				die "cannot quote MyGo linker argument: $assignment"
			fi
		fi
		ldflags="$ldflags -X $assignment"
	done
	ldflags="${ldflags}${MYGO_LDFLAGS:+ $MYGO_LDFLAGS}"
	printf '%s\n' "$ldflags"
}

build_binary() {
	local out="$1"
	local tags ldflags
	tags="$(build_tags)"
	ldflags="$(build_ldflags)"
	mkdir -p "$(dirname "$out")"
	log "Building binggantv $VERSION (linux/$ARCH, tags: $tags)"
	CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build \
		-trimpath -tags "$tags" -ldflags="$ldflags" -o "$out" .
}

write_metainfo_file() {
	local dir="$1" id="${BUNDLE_ID:-com.example.binggantv}"
	local name release_date LC_ALL=C
	[[ "$id" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || die "Invalid AppStream component ID: $id"
	name="$(printf '%s' "$APP_DISPLAY_NAME" | sed -e 's/\&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g')"
	release_date="$(date -u +%Y-%m-%d)"
	mkdir -p "$dir"
	cat >"$dir/$id.metainfo.xml" <<METAINFO
<?xml version="1.0" encoding="UTF-8"?>
<component type="desktop-application">
  <id>$id</id>
  <metadata_license>CC0-1.0</metadata_license>
  <project_license>GPL-3.0-only</project_license>
  <name>$name</name>
  <summary>IPTV player with live channels, program guides and casting</summary>
  <description>
    <p>Play live television from M3U and M3U8 playlists, organize channels, browse electronic program guides and cast streams to compatible devices.</p>
  </description>
  <launchable type="desktop-id">binggantv.desktop</launchable>
  <provides><binary>binggantv</binary></provides>
  <url type="homepage">https://github.com/hackerlengyue/binggantv</url>
  <releases><release version="$VERSION" date="$release_date"/></releases>
</component>
METAINFO
}

stage_appdir() {
	local binary="$1"
	local icon="$ROOT/resources/icon.png"
	local id="${BUNDLE_ID:-com.example.binggantv}"

	rm -rf "$APPDIR"
	mkdir -p "$APPDIR/usr/bin" \
		"$APPDIR/usr/share/applications" \
		"$APPDIR/usr/share/icons/hicolor/256x256/apps"

	install -m 0755 "$binary" "$APPDIR/usr/bin/binggantv"

	if [[ -n "$FFMPEG_SRC" || -n "$FFPROBE_SRC" ]]; then
		mkdir -p "$APPDIR/usr/bin/bin"
		if [[ -n "$FFMPEG_SRC" ]]; then
			install -m 0755 "$FFMPEG_SRC" "$APPDIR/usr/bin/bin/ffmpeg"
			log "Bundled ffmpeg: $FFMPEG_SRC -> usr/bin/bin/ffmpeg"
		fi
		if [[ -n "$FFPROBE_SRC" ]]; then
			install -m 0755 "$FFPROBE_SRC" "$APPDIR/usr/bin/bin/ffprobe"
			log "Bundled ffprobe: $FFPROBE_SRC -> usr/bin/bin/ffprobe"
		fi
	else
		log "Not bundling ffmpeg/ffprobe (set BUNDLE_FFMPEG=1 or FFMPEG_BIN/FFPROBE_BIN to bundle)"
	fi

	# libmpv goes to the freedesktop location (usr/lib) and is linked from
	# usr/bin/lib, the second place the player looks, so it loads whether it
	# is started through AppRun or as usr/bin/binggantv directly. Its private
	# dependencies go to usr/lib/mpv and are found through $ORIGIN RUNPATHs.
	if [[ -n "$LIBMPV_SRC" ]]; then
		mkdir -p "$APPDIR/usr/lib"
		install -m 0644 "$LIBMPV_SRC" "$APPDIR/usr/lib/$LIBMPV_SONAME"
		link_libmpv_aliases "$APPDIR/usr/lib"
		bundle_libmpv_deps "$APPDIR/usr/lib"
		ln -sfn ../lib "$APPDIR/usr/bin/lib"
		log "Bundled libmpv: $LIBMPV_SRC -> usr/lib/$LIBMPV_SONAME"
	else
		log "Not bundling libmpv (set LIBMPV_SO to a libmpv.so.N to bundle it)"
	fi

	if [[ -f "$icon" ]]; then
		install -m 0644 "$icon" "$APPDIR/binggantv.png"
		install -m 0644 "$icon" "$APPDIR/usr/share/icons/hicolor/256x256/apps/binggantv.png"
		ln -sf binggantv.png "$APPDIR/.DirIcon"
	else
		warn "resources/icon.png is missing; the AppImage will have no icon"
	fi

	write_metainfo_file "$APPDIR/usr/share/metainfo"
	# appimagetool derives its legacy metadata filename from the root desktop
	# file. Keep the installed desktop ID used by the metainfo launchable.
	write_desktop_file "$APPDIR/$id.desktop"
	install -m 0644 "$APPDIR/$id.desktop" "$APPDIR/usr/share/applications/binggantv.desktop"
	ln -s "$id.metainfo.xml" "$APPDIR/usr/share/metainfo/$id.appdata.xml"
	write_apprun "$APPDIR/AppRun"
}

# library_family_name reduces a library file name to the unversioned .so name
# the linker uses: libgtk-4.so.1 -> libgtk-4.so, libssl.so -> libssl.so. A name
# that ends in neither .so nor .so.<version> is not a shared library name.
library_family_name() {
	case "$1" in
	*.so) printf '%s\n' "$1" ;;
	*.so.*) printf '%s\n' "${1%%.so*}.so" ;;
	*) return 1 ;;
	esac
}

# A library resolving under /usr/lib may have been installed by apt. Allow
# only the loader and glibc libraries there, including multiarch directories.
# Matching the unversioned family also rejects a libc.so or libm.so linker
# symlink, which the versioned patterns alone would let through.
is_base_library_name() {
	local family
	family="$(library_family_name "$1")" || return 1
	case "$family" in
	ld-linux*.so | libc.so | libm.so | libpthread.so | libdl.so | librt.so | libresolv.so | libutil.so)
		return 0 ;;
	esac
	return 1
}

is_base_library() {
	case "$1" in
	/lib/* | /lib64/* | /usr/lib/* | /usr/lib64/*)
		is_base_library_name "${1##*/}" && return 0
		;;
	esac
	return 1
}

# Host desktop, graphics driver, and C++ runtime ABI libraries that portable
# Linux bundles (AppImage / tarball) must leave on the host so GPU drivers and
# the system GTK 4 / WebKitGTK 6.0 stack are never shadowed by build-host
# copies. OpenSSL, GnuTLS and NSS are included: a bundled TLS stack would
# silently replace the distribution's security updates. Each pattern matches
# the unversioned family, so both libgtk-4.so.1 and an unversioned libgtk-4.so
# (or libssl.so) are rejected.
is_host_abi_library_name() {
	local family
	family="$(library_family_name "$1")" || return 1
	case "$family" in
	libstdc++.so | libgcc_s.so | \
	libGL.so | libGLX.so | libGLdispatch.so | libEGL.so | libOpenGL.so | \
	libdrm.so | libgbm.so | libvulkan.so | \
	libX11.so | libX11-xcb.so | libxcb.so | \
	libxcb-dri2.so | libxcb-dri3.so | libxcb-glx.so | libxcb-present.so | \
	libxcb-randr.so | libxcb-render.so | libxcb-shm.so | libxcb-sync.so | \
	libxcb-xfixes.so | libXext.so | libXfixes.so | \
	libXrender.so | libXrandr.so | libXss.so | libXv.so | \
	libwayland-*.so | libasound.so | libpulse*.so | libpipewire-*.so | \
	libglib-2.0.so | libgobject-2.0.so | libgmodule-2.0.so | libgio-2.0.so | \
	libfontconfig.so | libfreetype.so | libharfbuzz.so | libfribidi.so | \
	libdbus-1.so | libsystemd.so | libudev.so | libz.so | libexpat.so | \
	libuuid.so | libgpg-error.so | libselinux.so | libpcre2-*.so | \
	libmount.so | libblkid.so | libcap.so | libnss_*.so | \
	libgtk-4.so | libgsk-4.so | libgraphene-1.0.so | \
	libgdk_pixbuf-2.0.so | libepoxy.so | \
	libcairo.so | libcairo-gobject.so | \
	libpango-1.0.so | libpangocairo-1.0.so | libpangoft2-1.0.so | \
	libatk-1.0.so | libatk-bridge-2.0.so | libatspi.so | \
	libwebkitgtk-*.so | libjavascriptcoregtk-*.so | libsoup-*.so | \
	libssl.so | libcrypto.so | libgnutls.so | libgcrypt.so | \
	libnss3.so | libnspr4.so | libzstd.so | liblzma.so | libbz2.so)
		return 0 ;;
	esac
	return 1
}

is_host_abi_library() {
	case "$1" in
	/lib/* | /lib64/* | /usr/lib/* | /usr/lib64/*)
		is_host_abi_library_name "${1##*/}" && return 0
		;;
	esac
	return 1
}

# resolve_path prints the absolute path of $1 with every symlink resolved, or
# fails. It is portable (BSD readlink has no -f) and normalizes relative links
# through cd -P, so an absolute or escaping LIBMPV_DEPS_DIR symlink is never
# copied into a package as a link to a build-host path.
resolve_path() {
	local path="$1" target dir hops=0

	while [[ -L "$path" ]]; do
		hops=$((hops + 1))
		((hops <= 40)) || return 1
		target="$(readlink "$path" 2>/dev/null)" || return 1
		case "$target" in
		/*) path="$target" ;;
		*)
			dir="$(cd -P "$(dirname "$path")" 2>/dev/null && pwd)" || return 1
			path="$dir/$target"
			;;
		esac
	done
	[[ -e "$path" ]] || return 1
	dir="$(cd -P "$(dirname "$path")" 2>/dev/null && pwd)" || return 1
	printf '%s/%s\n' "${dir%/}" "$(basename "$path")"
}

# library_soname prints the DT_SONAME of a shared object with whichever ELF
# reader is available. An empty result means the object has no SONAME or the
# readers could not parse it; callers that must reject host ABI names treat a
# total absence of readers as an error instead.
library_soname() {
	local path="$1" soname=""
	if [[ -z "$soname" ]] && command -v patchelf >/dev/null 2>&1; then
		soname="$(LC_ALL=C patchelf --print-soname "$path" 2>/dev/null || true)"
	fi
	if [[ -z "$soname" ]] && command -v readelf >/dev/null 2>&1; then
		soname="$(LC_ALL=C readelf -d "$path" 2>/dev/null |
			awk -F'[][]' '/SONAME/ { print $2; exit }' || true)"
	fi
	if [[ -z "$soname" ]] && command -v objdump >/dev/null 2>&1; then
		soname="$(LC_ALL=C objdump -p "$path" 2>/dev/null |
			awk '$1 == "SONAME" { print $2; exit }' || true)"
	fi
	printf '%s\n' "$soname"
}

# set_bundle_runpath makes bundled private libraries relocatable: libmpv finds
# its dependencies in the sibling mpv directory, and each dependency finds its
# siblings beside itself. No LD_LIBRARY_PATH is needed at run time.
set_bundle_runpath() {
	local root="$1" deps="$root/mpv" file

	command -v patchelf >/dev/null 2>&1 ||
		die "Bundling private libmpv dependencies requires patchelf (install patchelf)"
	patchelf --set-rpath '$ORIGIN/mpv' "$root/$LIBMPV_SONAME" ||
		die "patchelf could not set the RUNPATH of $root/$LIBMPV_SONAME"
	for file in "$deps"/*; do
		[[ -e "$file" || -L "$file" ]] || continue
		patchelf --set-rpath '$ORIGIN' "$file" ||
			die "patchelf could not set the RUNPATH of $file"
	done
	log "Set \$ORIGIN RUNPATHs for $LIBMPV_SONAME and its bundled dependencies"
}

# bundle_libmpv_deps copies private non-base, non-host-ABI shared libraries
# required by LIBMPV_SO into <lib>/mpv, resolving LIBMPV_DEPS_DIR symlinks to
# the regular files they point at so no absolute or escaping link is ever
# packaged. When anything is bundled, libmpv and its dependencies get
# relocatable $ORIGIN RUNPATHs instead of a global LD_LIBRARY_PATH.
bundle_libmpv_deps() {
	local root="$1"
	local deps="$root/mpv"
	local dep base resolved resolved_base name soname target_soname dependencies line target bundled=0

	[[ -n "$LIBMPV_SRC" ]] || return 0
	if [[ -n "${LIBMPV_DEPS_DIR:-}" ]]; then
		if ! command -v patchelf >/dev/null 2>&1 &&
			! command -v readelf >/dev/null 2>&1 &&
			! command -v objdump >/dev/null 2>&1; then
			die "LIBMPV_DEPS_DIR requires patchelf, readelf or objdump to inspect each library's SONAME"
		fi
		for dep in "$LIBMPV_DEPS_DIR"/*.so "$LIBMPV_DEPS_DIR"/*.so.*; do
			[[ -e "$dep" || -L "$dep" ]] || continue
			base="$(basename "$dep")"
			[[ "$base" == "$LIBMPV_SONAME" ]] && continue
			resolved="$(resolve_path "$dep")" ||
				die "LIBMPV_DEPS_DIR entry $dep is a dangling or looping symlink"
			[[ -f "$resolved" ]] ||
				die "LIBMPV_DEPS_DIR entry $dep does not resolve to a regular file"
			resolved_base="$(basename "$resolved")"
			# An explicit deps directory is still untrusted input. Check the
			# entry name, the file its symlink resolves to, and the ELF
			# DT_SONAME: an unversioned libgtk-4.so or libssl.so symlink, or
			# a harmless-looking file whose SONAME is libssl.so.3, would
			# otherwise shadow the host library the system expects to load.
			soname="$(library_soname "$resolved")"
			for name in "$base" "$resolved_base" "$soname"; do
				[[ -n "$name" ]] || continue
				if is_base_library_name "$name" || is_host_abi_library_name "$name"; then
					die "LIBMPV_DEPS_DIR entry $dep is $name, a base or host-ABI library that must stay on the host system"
				fi
			done
			check_libmpv_elf "LIBMPV_DEPS_DIR entry $dep" "$resolved"
			mkdir -p "$deps"
			install -m 0644 "$resolved" "$deps/$base"
			bundled=$((bundled + 1))
		done
	fi

	if [[ "${BUNDLE_LIBMPV_DEPS:-0}" != "1" ]]; then
		if ((bundled > 0)); then
			set_bundle_runpath "$root"
			log "Bundled $bundled private shared library dep(s) for $LIBMPV_SONAME into $deps"
		fi
		return 0
	fi
	command -v ldd >/dev/null 2>&1 || die "BUNDLE_LIBMPV_DEPS=1 requires ldd"
	dependencies="$(LC_ALL=C LD_LIBRARY_PATH="$root:$deps${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}" ldd "$LIBMPV_SRC" 2>&1)" ||
		die "Could not inspect shared library dependencies of $LIBMPV_SRC: $dependencies"

	while IFS= read -r line; do
		line="${line#"${line%%[![:space:]]*}"}"
		case "$line" in
		*"=> not found"*)
			die "LIBMPV_SO ($LIBMPV_SRC) has an unresolved dependency: ${line%% *}"
			;;
		*"=> "*)
			soname="${line%%=>*}"
			soname="${soname%%[[:space:]]*}"
			target="${line#*=> }"
			target="${target%% (*}"
			;;
		*)
			continue
			;;
		esac
		[[ -n "$soname" && -n "$target" && -f "$target" ]] || continue
		[[ "$soname" == "$LIBMPV_SONAME" || "$soname" == linux-vdso.so.* ]] && continue
		# Host-ABI and base libraries must stay on the host even when ldd
		# resolves them from /usr/local/lib, /opt, Linuxbrew or Nix. The path
		# check alone misses those locations, so also match the loader name,
		# the resolved file name, and the DT_SONAME the file declares.
		if is_base_library "$target" || is_host_abi_library "$target" ||
			is_base_library_name "$soname" || is_host_abi_library_name "$soname" ||
			is_base_library_name "${target##*/}" || is_host_abi_library_name "${target##*/}"; then
			continue
		fi
		target_soname="$(library_soname "$target")"
		if [[ -n "$target_soname" ]] &&
			{ is_base_library_name "$target_soname" || is_host_abi_library_name "$target_soname"; }; then
			continue
		fi
		if [[ ! -e "$deps/$soname" ]]; then
			mkdir -p "$deps"
			install -m 0644 "$target" "$deps/$soname"
			bundled=$((bundled + 1))
		fi
	done <<< "$dependencies"

	if ((bundled > 0)); then
		set_bundle_runpath "$root"
		log "Bundled $bundled private shared library dep(s) for $LIBMPV_SONAME into $deps"
	fi
}

check_bundle_closure() {
	local root="$1"
	local file dynamic dependencies line target missing=0

	if ! command -v readelf >/dev/null 2>&1 || ! command -v ldd >/dev/null 2>&1; then
		[[ "${REQUIRE_PORTABLE_BUNDLE:-0}" != 1 ]] || die "Checking bundle portability requires readelf and ldd"
		return 0
	fi

	while IFS= read -r -d '' file; do
		# Skip non-ELF files and static binaries before invoking ldd.
		dynamic="$(LC_ALL=C readelf -d "$file" 2>/dev/null)" || continue
		[[ "$dynamic" == *"(NEEDED)"* ]] || continue
		# LD_LIBRARY_PATH is deliberately unset: the check must prove that the
		# bundled files resolve their dependencies through their own RUNPATHs,
		# not through a build-time search path that masks broken ones.
		if ! dependencies="$(env -u LD_LIBRARY_PATH LC_ALL=C ldd "$file" 2>&1)"; then
			warn "Could not check dependencies of $(basename "$file"): $dependencies"
			missing=$((missing + 1))
			continue
		fi
		while IFS= read -r line; do
			line="${line#"${line%%[![:space:]]*}"}" # ldd indents each line
			case "$line" in
			*"=> not found"*)
				warn "$(basename "$file") needs ${line%% *}, which is neither bundled nor installed on this machine"
				missing=$((missing + 1))
				continue
				;;
			*"=> "*) target="${line#*=> }" ;;
			/*) target="$line" ;;
			*) continue ;;
			esac
			target="${target%% (*}"
			if [[ "$target" != "$root"/* ]] && ! is_base_library "$target"; then
				if [[ "$file" == "$root/usr/lib/"* ]] && is_host_abi_library "$target"; then
					continue
				fi
				warn "$(basename "$file") needs a non-base shared library outside the bundle: $target"
				missing=$((missing + 1))
			fi
		done <<< "$dependencies"
	done < <(find "$root" -type f -print0 2>/dev/null)

	if ((missing > 0)); then
		local message="Bundle closure check found $missing unresolved or non-portable dependencies"
		[[ "${REQUIRE_PORTABLE_BUNDLE:-0}" != 1 ]] || die "$message"
		warn "$message"
	fi
}

create_tarball() {
	local binary="$1"
	local version="$2"
	local stage="$WORK_DIR/binggantv-$version-linux-$ARCH"
	local tarball="$DIST_DIR/binggantv-$version-linux-$ARCH.tar.gz"
	local icon="$ROOT/resources/icon.png"

	log "Staging tarball: $tarball"
	rm -rf "$stage"
	mkdir -p "$stage"
	install -m 0755 "$binary" "$stage/binggantv"

	if [[ -d "$APPDIR/usr/bin/bin" ]]; then
		cp -R "$APPDIR/usr/bin/bin" "$stage/bin"
	fi
	if [[ -n "$LIBMPV_SRC" ]]; then
		mkdir -p "$stage/lib"
		if [[ -d "$APPDIR/usr/lib" ]]; then
			cp -RP "$APPDIR/usr/lib/." "$stage/lib/"
		else
			install -m 0644 "$LIBMPV_SRC" "$stage/lib/$LIBMPV_SONAME"
			link_libmpv_aliases "$stage/lib"
			bundle_libmpv_deps "$stage/lib"
		fi
		# Record exactly which files this package owns in lib/, so install.sh
		# replaces or removes those paths and leaves user-supplied libraries
		# alone on upgrade and uninstall.
		(
			cd "$stage/lib" || exit 1
			find . \( -type f -o -type l \) ! -name .binggantv-package-files -print |
				sed 's|^\./||' | LC_ALL=C sort
		) >"$stage/lib/.binggantv-package-files"
	fi
	if [[ -f "$icon" ]]; then
		install -m 0644 "$icon" "$stage/binggantv.png"
	fi
	write_desktop_file "$stage/binggantv.desktop"
	write_install_script "$stage/install.sh"

	GZIP=-9 tar -C "$WORK_DIR" -czf "$tarball" "$(basename "$stage")"
	printf '%s\n' "$tarball"
}

verify_sha256_file() {
	local file="$1" expected="$2" actual=""
	if [[ ! "$expected" =~ ^[0-9A-Fa-f]{64}$ ]]; then
		return 1
	fi
	if [[ ! -f "$file" ]]; then
		return 1
	fi
	if command -v sha256sum >/dev/null 2>&1; then
		actual="$(sha256sum "$file" | awk '{print $1}')"
	elif command -v shasum >/dev/null 2>&1; then
		actual="$(shasum -a 256 "$file" | awk '{print $1}')"
	else
		return 1
	fi
	[[ "$(printf '%s' "$actual" | tr '[:upper:]' '[:lower:]')" == "$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')" ]]
}

download_appimagetool() {
	local dest="$1"
	local tmp="$dest.tmp.$$"
	if [[ ! "$APPIMAGETOOL_SHA256" =~ ^[0-9A-Fa-f]{64}$ ]]; then
		die "APPIMAGETOOL_SHA256 must be a non-empty 64-character hex SHA-256 digest before downloading appimagetool"
	fi
	if ! command -v curl >/dev/null 2>&1; then
		die "curl is required to download appimagetool"
	fi
	log "Downloading appimagetool from $APPIMAGETOOL_URL"
	rm -f "$tmp"
	if ! curl --proto '=https' --proto-redir '=https' --globoff -fsSL -o "$tmp" -- "$APPIMAGETOOL_URL"; then
		rm -f "$tmp"
		die "failed to download appimagetool from $APPIMAGETOOL_URL"
	fi
	if ! verify_sha256_file "$tmp" "$APPIMAGETOOL_SHA256"; then
		rm -f "$tmp"
		die "appimagetool SHA-256 verification failed (expected $APPIMAGETOOL_SHA256)"
	fi
	chmod 0755 "$tmp"
	mv -f "$tmp" "$dest"
}

resolve_appimagetool() {
	APPIMAGETOOL_BIN=""
	APPIMAGETOOL_DOWNLOADED=0
	if command -v appimagetool >/dev/null 2>&1; then
		APPIMAGETOOL_BIN="$(command -v appimagetool)"
		return 0
	fi
	if [[ "$APPIMAGETOOL_DOWNLOAD" == "1" ]]; then
		local downloaded="$WORK_DIR/appimagetool"
		download_appimagetool "$downloaded"
		APPIMAGETOOL_BIN="$downloaded"
		APPIMAGETOOL_DOWNLOADED=1
		return 0
	fi
	return 1
}

create_appimage() {
	local appimage="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.AppImage"
	local tool="${APPIMAGETOOL_BIN:-appimagetool}"

	if ((APPIMAGETOOL_DOWNLOADED)); then
		if ! verify_sha256_file "$tool" "$APPIMAGETOOL_SHA256"; then
			rm -f "$tool"
			die "refusing to execute unverified downloaded appimagetool"
		fi
	fi

	log "Creating AppImage: $appimage"
	if ! ARCH="$(appimage_arch)" APPIMAGE_EXTRACT_AND_RUN=1 VERSION="$VERSION" \
		"$tool" "$APPDIR" "$appimage"; then
		return 1
	fi
	[[ -s "$appimage" ]]
}

# create_deb builds a Debian package when dpkg-deb is available (it is not on
# macOS, where the tarball and AppImage are still produced). The layout mirrors
# install.sh, under /usr/lib/binggantv, with the binary's bin/ helpers beside
# it. The .deb never bundles libmpv: it stays a Recommends, never a Depends, so
# binggantv runs without it and falls back to its other engines, and installing
# must never fail on a distro whose libmpv is named or packaged differently.
create_deb() {
	local deb="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.deb"
	local stage="$WORK_DIR/deb"
	local deb_version="${VERSION//_/-}"
	local size

	if ! command -v dpkg-deb >/dev/null 2>&1; then
		warn "dpkg-deb is not installed; skipping the .deb (the .tar.gz is still produced)"
		return 1
	fi

	log "Creating Debian package: $deb"
	rm -rf "$stage"
	mkdir -p "$stage/DEBIAN" "$stage/usr/bin" "$stage/usr/lib/binggantv" \
		"$stage/usr/share/applications" \
		"$stage/usr/share/icons/hicolor/256x256/apps"

	install -m 0755 "$WORK_DIR/binggantv" "$stage/usr/lib/binggantv/binggantv"

	if [[ -n "$FFMPEG_SRC" || -n "$FFPROBE_SRC" ]]; then
		mkdir -p "$stage/usr/lib/binggantv/bin"
		if [[ -n "$FFMPEG_SRC" ]]; then
			install -m 0755 "$FFMPEG_SRC" "$stage/usr/lib/binggantv/bin/ffmpeg"
		fi
		if [[ -n "$FFPROBE_SRC" ]]; then
			install -m 0755 "$FFPROBE_SRC" "$stage/usr/lib/binggantv/bin/ffprobe"
		fi
	fi

	cat >"$stage/usr/bin/binggantv" <<'WRAPPER'
#!/bin/sh
here="/usr/lib/binggantv"
PATH="$here/bin:${PATH:-}"; export PATH
exec "$here/binggantv" "$@"
WRAPPER
	chmod 0755 "$stage/usr/bin/binggantv"

	if [[ -f "$ROOT/resources/icon.png" ]]; then
		install -m 0644 "$ROOT/resources/icon.png" \
			"$stage/usr/share/icons/hicolor/256x256/apps/binggantv.png"
	fi
	write_desktop_file "$stage/usr/share/applications/binggantv.desktop"
	write_metainfo_file "$stage/usr/share/metainfo"

	cat >"$stage/DEBIAN/postinst" <<'HOOK'
#!/bin/sh
command -v update-desktop-database >/dev/null 2>&1 && update-desktop-database /usr/share/applications >/dev/null 2>&1 || true
command -v gtk-update-icon-cache >/dev/null 2>&1 && gtk-update-icon-cache -q -t -f /usr/share/icons/hicolor >/dev/null 2>&1 || true
HOOK
	cp "$stage/DEBIAN/postinst" "$stage/DEBIAN/postrm"
	chmod 0755 "$stage/DEBIAN/postinst" "$stage/DEBIAN/postrm"

	size="$(du -sk "$stage" | awk '{print $1}')"
	# Debian requires a digit prefix and a nonempty revision after the last hyphen.
	[[ "$deb_version" == [0-9]* ]] || deb_version="0+$deb_version"
	[[ "$deb_version" != *- ]] || deb_version="${deb_version}0"
	cat >"$stage/DEBIAN/control" <<CONTROL
Package: binggantv
Version: $deb_version
Architecture: $ARCH
Maintainer: binggantv <binggantv@localhost>
Installed-Size: $size
Section: video
Priority: optional
Depends: libgtk-4-1 (>= 4.14), libwebkitgtk-6.0-4
Recommends: libmpv2 | libmpv1
Suggests: ffmpeg
Description: IPTV player with live channels, EPG and casting
 binggantv plays M3U/M3U8 IPTV playlists with EPG, channel management and
 casting. The in-process libmpv backend drives playback when libmpv is
 installed; without it binggantv falls back to its other playback engines.
CONTROL

	if ! dpkg-deb --root-owner-group -Zxz -z9 --build "$stage" "$deb" >/dev/null 2>&1; then
		warn "dpkg-deb --root-owner-group failed; retrying without it"
		dpkg-deb -Zxz -z9 --build "$stage" "$deb" >/dev/null
	fi
	rm -rf "$stage"
	printf '%s\n' "$deb"
}

write_checksum() {
	local file="$1" hash
	if command -v sha256sum >/dev/null 2>&1; then
		hash="$(sha256sum "$file" | awk '{print $1}')"
	elif command -v shasum >/dev/null 2>&1; then
		hash="$(shasum -a 256 "$file" | awk '{print $1}')"
	else
		hash="$(openssl dgst -sha256 "$file" | awk '{print $NF}')"
	fi
	printf '%s  %s\n' "$hash" "$(basename "$file")" >"$file.sha256"
	log "SHA256: $(cat "$file.sha256")"
}

shell_quote() {
	local escaped_quote="'\''"
	printf "'%s'" "${1//\'/$escaped_quote}"
}

print_plan() {
	local tarball="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.tar.gz"
	local appimage="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.AppImage"
	local deb="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.deb"
	local ldflags
	ldflags="$(build_ldflags)"

	log "Dry run: $APP_NAME $VERSION (Linux $ARCH)"
	log "Would build with: CGO_ENABLED=0 GOOS=linux GOARCH=$ARCH go build -trimpath -tags $(build_tags) -ldflags=$(shell_quote "$ldflags") -o $(shell_quote "$WORK_DIR/binggantv") ."
	log "Would stage AppDir at: $APPDIR"
	log "  usr/bin/binggantv"
	if [[ -n "$FFMPEG_SRC" ]]; then
		log "  usr/bin/bin/ffmpeg  (from $FFMPEG_SRC)"
	else
		log "  usr/bin/bin/ffmpeg  (skipped: BUNDLE_FFMPEG/FFMPEG_BIN not set)"
	fi
	if [[ -n "$FFPROBE_SRC" ]]; then
		log "  usr/bin/bin/ffprobe (from $FFPROBE_SRC)"
	fi
	if [[ -n "$LIBMPV_SRC" ]]; then
		log "  usr/lib/$LIBMPV_SONAME  (from $LIBMPV_SRC)"
		log "  usr/bin/lib -> ../lib  (so the player finds the bundled libmpv)"
		if [[ "$LIBMPV_SONAME_KNOWN" != "1" ]]; then
			log "  usr/lib/libmpv.so.2, usr/lib/libmpv.so.1 -> $LIBMPV_SONAME  (SONAME guessed without readelf)"
		fi
		if [[ "${BUNDLE_LIBMPV_DEPS:-0}" == "1" || -n "${LIBMPV_DEPS_DIR:-}" ]]; then
			log "  usr/lib/mpv/  (private deps with \$ORIGIN RUNPATHs; requires patchelf)"
		fi
	else
		log "  libmpv  (skipped: set LIBMPV_SO to bundle it; the .deb recommends libmpv2 | libmpv1)"
	fi
	log "  $BUNDLE_ID.desktop (MimeType=$DESKTOP_MIME_TYPES)"
	log "  binggantv.png, .DirIcon, AppRun"
	log "Would check the library closure of the AppDir (REQUIRE_PORTABLE_BUNDLE=${REQUIRE_PORTABLE_BUNDLE:-0})"
	log "Would always create: $tarball (with install.sh)"
	if command -v appimagetool >/dev/null 2>&1; then
		log "Would create: $appimage (ARCH=$(appimage_arch), APPIMAGE_EXTRACT_AND_RUN=1)"
		log "  and print the libfuse2 / --appimage-extract-and-run note"
	elif [[ "${REQUIRE_APPIMAGE:-0}" == 1 ]]; then
		log "appimagetool is required but unavailable: $appimage"
	else
		log "appimagetool is not installed; would skip: $appimage"
	fi
	if command -v dpkg-deb >/dev/null 2>&1; then
		log "Would create: $deb (Depends: libgtk-4-1 (>= 4.14), libwebkitgtk-6.0-4; Recommends: libmpv2 | libmpv1; Suggests: ffmpeg)"
	else
		log "dpkg-deb is not installed; would skip: $deb"
	fi
}

main() {
	parse_args "$@"
	load_manifest
	resolve_arch
	resolve_ffmpeg_sources
	resolve_libmpv_source

	DIST_DIR="${OUTPUT_DIR:-$ROOT/dist}"
	WORK_DIR="$ROOT/build/package-linux-$ARCH"
	APPDIR="$WORK_DIR/AppDir"
	local binary="$WORK_DIR/binggantv"
	local artifacts=()

	if ((DRY_RUN)); then
		print_plan
		return 0
	fi

	mkdir -p "$DIST_DIR"
	local tarball="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.tar.gz"
	local appimage="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.AppImage"
	local deb="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.deb"
	rm -f "$tarball" "$tarball.sha256" "$deb" "$deb.sha256" "$appimage" "$appimage.sha256"

	# Keep the staging root private without changing modes inside the packages.
	(umask 077; mkdir -p "$WORK_DIR")
	[[ ! -L "$WORK_DIR" && -O "$WORK_DIR" ]] || die "unsafe staging directory: $WORK_DIR"
	chmod 0700 "$WORK_DIR"
	umask 022

	build_binary "$binary"
	stage_appdir "$binary"
	check_bundle_closure "$APPDIR"

	create_tarball "$binary" "$VERSION" >/dev/null
	artifacts+=("$tarball")

	if resolve_appimagetool; then
		if create_appimage; then
			artifacts+=("$appimage")
			log "Note: the .AppImage needs libfuse2 to mount; without it, run it as"
			log "  ./$(basename "$appimage") --appimage-extract-and-run"
		else
			rm -f "$appimage" "$appimage.sha256"
			if [[ "${REQUIRE_APPIMAGE:-0}" == 1 ]]; then
				die "appimagetool failed to produce $appimage"
			fi
			log "Warning: appimagetool failed; continuing without .AppImage (set REQUIRE_APPIMAGE=1 to fail)."
		fi
	elif [[ "${REQUIRE_APPIMAGE:-0}" == 1 ]]; then
		die "appimagetool is required to produce $appimage"
	fi

	if command -v dpkg-deb >/dev/null 2>&1; then
		create_deb >/dev/null
		artifacts+=("$deb")
	fi

	for artifact in "${artifacts[@]}"; do
		write_checksum "$artifact"
	done

	log "Done."
	ls -lh "${artifacts[@]}" "${artifacts[@]/%/.sha256}"
}

main "$@"
