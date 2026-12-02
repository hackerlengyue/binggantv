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
# hard dependency: the .deb declares it as "Recommends: libmpv2 | libmpv1",
# never Depends. LIBMPV_SO bundles a specific libmpv.so.N into the AppImage,
# the .deb and the tarball for machines without a system copy. The player
# looks for <exedir>/lib/libmpv.so.{2,1} before the system paths, so bundled
# copies are staged in a lib directory next to the executable, with
# libmpv.so.2 and libmpv.so.1 linked to the copy when readelf cannot name its
# SONAME. After staging, ldd reports libraries required outside the bundle
# and the base system.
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
#   REQUIRE_PORTABLE_BUNDLE=1  fail on unresolved or non-base shared libraries
#   LIBMPV_SO            libmpv.so.N to bundle, e.g.
#                        /usr/lib/x86_64-linux-gnu/libmpv.so.2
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

# resolve_libmpv_source validates LIBMPV_SO. Bundling is opt-in: without it
# the package declares libmpv as a recommendation and the app falls back to
# other engines when the system has none.
resolve_libmpv_source() {
	LIBMPV_SRC="${LIBMPV_SO:-}"
	LIBMPV_SONAME=""
	LIBMPV_SONAME_KNOWN=0
	[[ -n "$LIBMPV_SRC" ]] || return 0

	[[ -f "$LIBMPV_SRC" ]] || die "LIBMPV_SO does not exist: $LIBMPV_SRC"
	# Catch the common mistake of bundling something that is not a Linux shared
	# library, or a library built for another architecture: the package would
	# install, but the player could not load it. Inspecting the ELF header bytes
	# works on every host and locale and does not need readelf.
	check_libmpv_elf LIBMPV_SO "$LIBMPV_SRC"
	libmpv_soname "$LIBMPV_SRC"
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
# AppRun for binggantv: put the bundled ffmpeg/ffprobe on PATH and the bundled
# libmpv on the loader's search path, then start the app.
set -eu
APPDIR="$(cd "$(dirname "$0")" && pwd)"
export PATH="$APPDIR/usr/bin/bin:${PATH:-}"
if [ -d "$APPDIR/usr/lib" ]; then
	LD_LIBRARY_PATH="$APPDIR/usr/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
	export LD_LIBRARY_PATH
fi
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

mkdir -p "$libdir/bin" "$bindir" "$prefix/share/applications" \
	"$prefix/share/icons/hicolor/256x256/apps"
cp -f "$here/binggantv" "$libdir/binggantv"
chmod 0755 "$libdir/binggantv"
# Replace files owned by the package, including components omitted in this
# edition. Preserve unrelated files in the installation directories.
for component in ffmpeg ffprobe; do
	rm -f "$libdir/bin/$component"
	if [ -f "$here/bin/$component" ]; then
		cp "$here/bin/$component" "$libdir/bin/$component"
		chmod 0755 "$libdir/bin/$component"
	fi
done
# The player loads <exedir>/lib/libmpv.so.* before the system copy.
rm -f "$libdir/lib/libmpv.so" "$libdir/lib/"libmpv.so.[0-9]*
if [ -d "$here/lib" ]; then
	mkdir -p "$libdir/lib"
	cp -R "$here/lib/." "$libdir/lib/"
elif [ -d "$libdir/lib" ]; then
	rmdir "$libdir/lib" 2>/dev/null || true
fi
if [ -f "$here/binggantv.png" ]; then
	cp -f "$here/binggantv.png" "$prefix/share/icons/hicolor/256x256/apps/binggantv.png"
fi
if [ -f "$here/binggantv.desktop" ]; then
	# Desktop entries unescape the value before unquoting the Exec argument.
	# Use a fixed executable because some launchers check it before expanding %%.
	exec_path=$(printf '%s\n' "$bindir/binggantv" |
		sed -e 's/\\/\\\\\\\\/g' -e 's/["$`]/\\\\&/g' -e 's/%/%%/g')
	while IFS= read -r line; do
		case "$line" in
			Exec=*) printf 'Exec=/bin/sh "%s" %%U\n' "$exec_path" ;;
			*) printf '%s\n' "$line" ;;
		esac
	done < "$here/binggantv.desktop" > "$prefix/share/applications/binggantv.desktop"
fi

quoted_libdir=$(printf '%s\n' "$libdir" | sed "s/'/'\\\\''/g")
{
printf "#!/bin/sh\nlibdir='%s'\n" "$quoted_libdir"
cat <<'EOF'
PATH="$libdir/bin:${PATH:-}"; export PATH
if [ -d "$libdir/lib" ]; then
	LD_LIBRARY_PATH="$libdir/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"; export LD_LIBRARY_PATH
fi
exec "$libdir/binggantv" "$@"
EOF
} > "$bindir/binggantv"
chmod 0755 "$bindir/binggantv"

if command -v update-desktop-database >/dev/null 2>&1; then
	update-desktop-database "$prefix/share/applications" >/dev/null 2>&1 || true
fi
if command -v gtk-update-icon-cache >/dev/null 2>&1; then
	gtk-update-icon-cache -t "$prefix/share/icons/hicolor" >/dev/null 2>&1 || true
fi

echo "installed binggantv to $libdir"
echo "run: $bindir/binggantv"
if [ ! -d "$here/lib" ]; then
	echo "note: libmpv is not bundled; install libmpv2 (Debian/Ubuntu: apt install libmpv2)"
	echo "      for in-app playback, otherwise binggantv falls back to other engines."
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
	# is started through AppRun or as usr/bin/binggantv directly.
	if [[ -n "$LIBMPV_SRC" ]]; then
		mkdir -p "$APPDIR/usr/lib"
		install -m 0644 "$LIBMPV_SRC" "$APPDIR/usr/lib/$LIBMPV_SONAME"
		link_libmpv_aliases "$APPDIR/usr/lib"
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

# A library resolving under /usr/lib may have been installed by apt. Allow
# only the loader and glibc libraries there, including multiarch directories.
is_base_library() {
	case "$1" in
	/lib/* | /lib64/* | /usr/lib/* | /usr/lib64/*)
		case "${1##*/}" in
		ld-linux*.so.* | libc.so.6 | libm.so.6 | libpthread.so.0 | libdl.so.2 | librt.so.1 | libresolv.so.2 | libutil.so.1)
			return 0 ;;
		esac
		;;
	esac
	return 1
}

check_bundle_closure() {
	local root="$1"
	local libpath="$root/usr/lib:$root/usr/bin/bin"
	local file dynamic dependencies line target missing=0

	if ! command -v readelf >/dev/null 2>&1 || ! command -v ldd >/dev/null 2>&1; then
		[[ "${REQUIRE_PORTABLE_BUNDLE:-0}" != 1 ]] || die "Checking bundle portability requires readelf and ldd"
		return 0
	fi

	while IFS= read -r -d '' file; do
		# Skip non-ELF files and static binaries before invoking ldd.
		dynamic="$(LC_ALL=C readelf -d "$file" 2>/dev/null)" || continue
		[[ "$dynamic" == *"(NEEDED)"* ]] || continue
		if ! dependencies="$(LC_ALL=C LD_LIBRARY_PATH="$libpath" ldd "$file" 2>&1)"; then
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
		install -m 0644 "$LIBMPV_SRC" "$stage/lib/$LIBMPV_SONAME"
		link_libmpv_aliases "$stage/lib"
	fi
	if [[ -f "$icon" ]]; then
		install -m 0644 "$icon" "$stage/binggantv.png"
	fi
	write_desktop_file "$stage/binggantv.desktop"
	write_install_script "$stage/install.sh"

	GZIP=-9 tar -C "$WORK_DIR" -czf "$tarball" "$(basename "$stage")"
	printf '%s\n' "$tarball"
}

create_appimage() {
	local appimage="$DIST_DIR/binggantv-$VERSION-linux-$ARCH.AppImage"

	log "Creating AppImage: $appimage"
	if ! ARCH="$(appimage_arch)" APPIMAGE_EXTRACT_AND_RUN=1 VERSION="$VERSION" \
		appimagetool "$APPDIR" "$appimage"; then
		return 1
	fi
	[[ -s "$appimage" ]]
}

# create_deb builds a Debian package when dpkg-deb is available (it is not on
# macOS, where the tarball and AppImage are still produced). The layout mirrors
# install.sh, under /usr/lib/binggantv, so the player finds a bundled libmpv at
# <exedir>/lib. libmpv is a Recommends, never a Depends: binggantv runs without
# it and falls back to its other engines, so installing must never fail on a
# distro whose libmpv is named or packaged differently.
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

	if [[ -n "$LIBMPV_SRC" ]]; then
		mkdir -p "$stage/usr/lib/binggantv/lib"
		install -m 0644 "$LIBMPV_SRC" "$stage/usr/lib/binggantv/lib/$LIBMPV_SONAME"
		link_libmpv_aliases "$stage/usr/lib/binggantv/lib"
	fi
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
if [ -d "$here/lib" ]; then
	LD_LIBRARY_PATH="$here/lib${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"; export LD_LIBRARY_PATH
fi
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
Depends: libgtk-3-0 | libgtk-3-0t64, libwebkit2gtk-4.1-0 | libwebkit2gtk-4.0-37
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
		log "Would create: $deb (Recommends: libmpv2 | libmpv1, Suggests: ffmpeg)"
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

	if command -v appimagetool >/dev/null 2>&1; then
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
