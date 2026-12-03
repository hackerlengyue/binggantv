SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c

GO ?= go
PWSH ?= pwsh

# Execution policy for the PowerShell packaging step. No policy flag is passed by
# default, so pwsh enforces whatever script-execution policy the host has
# configured. -ExecutionPolicy Bypass disables that policy for whatever
# package_windows.ps1 (and anything it dot-sources) runs, so it is opt-in only:
# `make package-windows ALLOW_EXEC_BYPASS=1`. PWSH_EXEC_POLICY still overrides
# the flag wholesale for a host that needs some other value.
ALLOW_EXEC_BYPASS ?= 0
ifeq ($(ALLOW_EXEC_BYPASS),1)
PWSH_EXEC_POLICY ?= -ExecutionPolicy Bypass
else
PWSH_EXEC_POLICY ?=
endif

# Pass VERSION as data so the packaging scripts can validate it before use.
ifeq ($(origin VERSION),undefined)
VERSION := $(shell sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' mygo.json | head -n 1)
else
override VERSION := $(value VERSION)
endif
export VERSION
HOST_ARCH ?= $(shell uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')
MACOS_ARCH ?= $(HOST_ARCH)
LINUX_ARCH ?= amd64
WINDOWS_ARCH ?= amd64

BUNDLE_FFMPEG ?= 0
FFMPEG_BIN ?=
FFPROBE_BIN ?=

LDFLAGS := -s -w
BUILD_DIR := build
CROSS_BUILD_DIR := $(BUILD_DIR)/cross
# scripts/package_windows.ps1 writes rsrc_windows_<arch>.syso into the module
# root while it builds, and a windows `go build` picks that object up. The
# packager and the build-all windows cross-build serialize on one fixed
# repo-root lock file, independent of BUILD_DIR (scripts/package_windows.ps1
# uses <repo>/build/windows-resource.lock directly), so `make BUILD_DIR=...`
# still excludes a concurrent packager.
WINDOWS_RESOURCE_LOCK := $(CURDIR)/build/windows-resource.lock

.DEFAULT_GOAL := test

.PHONY: test test-race vet build-all package-macos package-linux package-windows clean

test:
	CGO_ENABLED=0 $(GO) test -count=1 ./...

test-race:
	$(GO) test -race -count=1 ./...

vet:
	$(GO) tool mygo vet .
	$(GO) vet ./...

# Keep plain cross-builds under build/cross so parallel `make -j build-all package-*`
# cannot collide with packager-owned build/windows-<arch> or staging outputs.
build-all:
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o "$(CROSS_BUILD_DIR)/darwin-arm64/binggantv" .
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o "$(CROSS_BUILD_DIR)/darwin-amd64/binggantv" .
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o "$(CROSS_BUILD_DIR)/linux-amd64/binggantv" .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o "$(CROSS_BUILD_DIR)/linux-arm64/binggantv" .
	WINDOWS_RESOURCE_LOCK="$(WINDOWS_RESOURCE_LOCK)" ./scripts/with_windows_resource_lock.sh \
		env CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS) -H windowsgui" -o "$(CROSS_BUILD_DIR)/windows-amd64/binggantv.exe" .
	WINDOWS_RESOURCE_LOCK="$(WINDOWS_RESOURCE_LOCK)" ./scripts/with_windows_resource_lock.sh \
		env CGO_ENABLED=0 GOOS=windows GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS) -H windowsgui" -o "$(CROSS_BUILD_DIR)/windows-arm64/binggantv.exe" .

package-macos:
	ARCH="$(MACOS_ARCH)" \
		BUNDLE_FFMPEG="$(BUNDLE_FFMPEG)" FFMPEG_BIN="$(FFMPEG_BIN)" FFPROBE_BIN="$(FFPROBE_BIN)" \
		./scripts/package_macos.sh

package-linux:
	ARCH="$(LINUX_ARCH)" \
		BUNDLE_FFMPEG="$(BUNDLE_FFMPEG)" FFMPEG_BIN="$(FFMPEG_BIN)" FFPROBE_BIN="$(FFPROBE_BIN)" \
		./scripts/package_linux.sh

package-windows:
	BUNDLE_FFMPEG="$(BUNDLE_FFMPEG)" $(PWSH) -NoProfile $(PWSH_EXEC_POLICY) \
		-File ./scripts/package_windows.ps1 \
		-Arch "$(WINDOWS_ARCH)" -Version "$$VERSION" \
		-FFmpegBin "$(FFMPEG_BIN)" -FFprobeBin "$(FFPROBE_BIN)"

# Clean the contents of BUILD_DIR, never the fixed repo-root lock file itself:
# build/windows-resource.lock is an inode-based kernel lock shared with
# package_windows.ps1 and build-all, and unlinking it while another process
# holds it would let a second Windows resource build start. The cleanup runs
# under that same lock, so a build cannot see its resource inputs disappear
# mid-run. Only the configured lock path's inode is skipped: a file that merely
# shares the name in another BUILD_DIR is unrelated and removed normally. dot
# entries other than the lock are removed too, including names that start with
# two dots such as "..cache".
#
# BUILD_DIR is expanded into a shell glob, so an empty or root-like value would
# turn `"$1"/*` into `/*` and delete system directories. The recipe first
# refuses raw unsafe spellings, then resolves BUILD_DIR physically (following
# symlinks and normalizing "." and ".."). A path that crosses a symbolic link
# anywhere is refused, so cleanup never follows a link into a sibling
# directory. The resolved path is then compared by device and inode (test -ef)
# with the checkout root and every one of its ancestors, so an alias that only
# differs by case (Checkout vs checkout on a case-insensitive filesystem) is
# refused too. A BUILD_DIR that does not exist yet is already clean, but the
# recipe walks its ancestor chain component by component so an ancestor that
# exists and cannot be searched (EACCES) or is not a directory (ENOTDIR) is an
# error instead of a silent success that leaves files behind. A directory on
# the chain to the configured WINDOWS_RESOURCE_LOCK is preserved as a whole, so
# clean can never unlink the lock inode while another caller holds it. The
# `dist` directory is removed under the same lock, so a packager can never
# publish into a dist being deleted.
clean:
	WINDOWS_RESOURCE_LOCK="$(WINDOWS_RESOURCE_LOCK)" ./scripts/with_windows_resource_lock.sh \
		sh -c 'set -u; \
			root=$$(pwd -P) || { echo "cannot resolve the checkout root" >&2; exit 1; }; \
			if ! [ "$$root" -ef "$$root" ] 2>/dev/null; then \
				echo "refusing to clean: this shell cannot compare filesystem identity" >&2; exit 1; \
			fi; \
			case "$$1" in \
				"" | "." | ".." | "/" | "//" | "./") \
					echo "refusing to clean unsafe BUILD_DIR=$$1" >&2; exit 1 ;; \
			esac; \
			case "/$$1/" in \
				*/../*) echo "refusing to clean unsafe BUILD_DIR=$$1" >&2; exit 1 ;; \
			esac; \
			case "$$1" in /*) target=$$1 ;; *) target=$$root/$$1 ;; esac; \
			resolved=""; \
			if [ -d "$$target" ]; then \
				physical=$$(CDPATH= cd -P "$$target" 2>/dev/null && pwd -P) || { \
					echo "refusing to clean unresolvable BUILD_DIR=$$1" >&2; exit 1; }; \
				logical=$$(CDPATH= cd -L "$$target" 2>/dev/null && pwd -L) || { \
					echo "refusing to clean unresolvable BUILD_DIR=$$1" >&2; exit 1; }; \
				if [ "$$physical" != "$$logical" ]; then \
					echo "refusing to clean unsafe BUILD_DIR=$$1: the path crosses a symbolic link or a case-folding alias ($$logical is $$physical)" >&2; exit 1; \
				fi; \
				resolved=$$physical; \
			elif [ -e "$$target" ] || [ -L "$$target" ]; then \
				echo "refusing to clean BUILD_DIR=$$1: it is not a directory" >&2; exit 1; \
			else \
				parent=$$(dirname -- "$$target"); base=$$(basename -- "$$target"); \
				probe=$$parent; cur=/; absent=0; \
				while :; do \
					case "$$probe" in /*) probe=$${probe#/} ;; esac; \
					[ -n "$$probe" ] || break; \
					component=$${probe%%/*}; \
					case "$$probe" in */*) probe=$${probe#*/} ;; *) probe= ;; esac; \
					case "$$component" in "" | ".") continue ;; esac; \
					next=$$cur/$$component; \
					if [ -d "$$next" ]; then cur=$$next; continue; fi; \
					if [ -e "$$next" ] || [ -L "$$next" ]; then \
						echo "refusing to clean BUILD_DIR=$$1: $$next is not a directory" >&2; exit 1; \
					fi; \
					if ! [ -x "$$cur" ]; then \
						echo "refusing to clean BUILD_DIR=$$1: cannot traverse $$cur" >&2; exit 1; \
					fi; \
					absent=1; break; \
				done; \
				if [ "$$absent" = 1 ]; then \
					resolved=$$parent/$$base; \
				else \
					physical=$$(CDPATH= cd -P "$$parent" 2>/dev/null && pwd -P) || { \
						echo "refusing to clean unresolvable BUILD_DIR=$$1" >&2; exit 1; }; \
					logical=$$(CDPATH= cd -L "$$parent" 2>/dev/null && pwd -L) || { \
						echo "refusing to clean unresolvable BUILD_DIR=$$1" >&2; exit 1; }; \
					if [ "$$physical" != "$$logical" ]; then \
						echo "refusing to clean unsafe BUILD_DIR=$$1: the path crosses a symbolic link or a case-folding alias ($$logical is $$physical)" >&2; exit 1; \
					fi; \
					resolved=$$physical/$$base; \
				fi; \
			fi; \
			case "$$resolved" in \
				"" | "/") echo "refusing to clean unsafe BUILD_DIR=$$1" >&2; exit 1 ;; \
			esac; \
			ancestor=$$root; \
			while :; do \
				if [ -e "$$resolved" ] && [ "$$resolved" -ef "$$ancestor" ]; then \
					echo "refusing to clean unsafe BUILD_DIR=$$1: it is the checkout root or one of its ancestors" >&2; exit 1; \
				fi; \
				[ "$$ancestor" = "/" ] && break; \
				ancestor=$$(dirname -- "$$ancestor") || break; \
			done; \
			lock_path=$${WINDOWS_RESOURCE_LOCK:-$$root/build/windows-resource.lock}; \
			case "$$lock_path" in /*) lock_abs=$$lock_path ;; *) lock_abs=$$root/$$lock_path ;; esac; \
			lock_parent=$$(dirname -- "$$lock_abs"); \
			if [ -d "$$lock_parent" ]; then \
				lock_parent_phys=$$(CDPATH= cd -P "$$lock_parent" 2>/dev/null && pwd -P) || lock_parent_phys=""; \
			else \
				lock_parent_phys=""; \
			fi; \
			dist_phys=""; \
			if [ -d dist ]; then \
				dist_phys=$$(CDPATH= cd -P dist 2>/dev/null && pwd -P) || dist_phys=""; \
			fi; \
			if [ -n "$$dist_phys" ] && [ -n "$$lock_parent_phys" ]; then \
				case "$$lock_parent_phys" in \
					"$$dist_phys" | "$$dist_phys"/*) \
						echo "refusing to clean: dist contains the Windows resource lock $$lock_path" >&2; exit 1 ;; \
				esac; \
			fi; \
			if [ -d "$$resolved" ]; then \
				for entry in "$$resolved"/* "$$resolved"/.[!.]* "$$resolved"/..?*; do \
					if [ -e "$$entry" ] || [ -L "$$entry" ]; then \
						if [ -f "$$lock_path" ] && [ "$$entry" -ef "$$lock_path" ]; then continue; fi; \
						if [ -n "$$lock_parent_phys" ] && [ -d "$$entry" ] && [ ! -L "$$entry" ]; then \
							entry_phys=$$(CDPATH= cd -P "$$entry" 2>/dev/null && pwd -P) || entry_phys=""; \
							if [ -n "$$entry_phys" ]; then \
								case "$$lock_parent_phys" in \
									"$$entry_phys" | "$$entry_phys"/*) continue ;; \
								esac; \
							fi; \
						fi; \
						rm -rf "$$entry" || { echo "cannot remove $$entry" >&2; exit 1; }; \
					fi; \
				done; \
			fi; \
			rm -rf dist || { echo "cannot remove dist" >&2; exit 1; }' sh "$(BUILD_DIR)"
