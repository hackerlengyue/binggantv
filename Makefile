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

.DEFAULT_GOAL := test

.PHONY: test test-race vet build-all package-macos package-linux package-windows clean

test:
	CGO_ENABLED=0 $(GO) test -count=1 ./...

test-race:
	$(GO) test -race -count=1 ./...

vet:
	$(GO) tool mygo vet .
	$(GO) vet ./...

build-all:
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/darwin-arm64/binggantv .
	CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/darwin-amd64/binggantv .
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/linux-amd64/binggantv .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o $(BUILD_DIR)/linux-arm64/binggantv .
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS) -H windowsgui" -o $(BUILD_DIR)/windows-amd64/binggantv.exe .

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

clean:
	rm -rf $(BUILD_DIR) dist
