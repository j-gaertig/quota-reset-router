GO_VERSION := 1.26.12
IMAGE := golang:$(GO_VERSION)-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff
# SHA-256 of https://go.dev/dl/go$(GO_VERSION).src.tar.gz, the source of the patched darwin_amd64 toolchain.
GO_SRC_SHA256 := 7ba849c2d7d0c485c79be44670a3693106e6c16adb373d8d50f92f5bd1003c01
CPA_VERSION := 8.1.23
CPA_DIR := dist/cpa/$(CPA_VERSION)
CPA_CHECKSUMS_8.1.23 := 05292711ff91111fd06f8452d03723cdd49882b0e27728ccb405ec51f56b8353
CPA_CHECKSUMS_7.3.15 := 6f498eb22add193de5e4875ab94e2417ec2bf25f8487133e3e00bc00af663e68
PLUGIN := $(shell sed -n 's/^const pluginID = "\(.*\)"/\1/p' config.go)
VERSION := $(shell sed -n 's/^const pluginVersion = "\(.*\)"/\1/p' config.go)
TARGETS := linux_amd64 linux_arm64 darwin_amd64 darwin_arm64 windows_amd64

TARGET ?= linux_amd64
TARGET_OS := $(word 1,$(subst _, ,$(TARGET)))
TARGET_ARCH := $(word 2,$(subst _, ,$(TARGET)))
EXT := $(if $(filter windows,$(TARGET_OS)),dll,$(if $(filter darwin,$(TARGET_OS)),dylib,so))
LIB := dist/$(TARGET)/$(PLUGIN).$(EXT)
ZIP := dist/release/$(PLUGIN)_$(VERSION)_$(TARGET).zip
CPA_ARCH := $(if $(filter arm64,$(TARGET_ARCH)),aarch64,$(TARGET_ARCH))
CPA_ASSET := CLIProxyAPI_$(CPA_VERSION)_$(TARGET_OS)_$(CPA_ARCH).$(if $(filter windows,$(TARGET_OS)),zip,tar.gz)
CPA_URL := https://github.com/router-for-me/CLIProxyAPI/releases/download/v$(CPA_VERSION)
# Stock Go on darwin/amd64 keeps g in TSD slot 6, which CLIProxyAPI's own runtime already uses, so darwin_amd64 is built and tested with scripts/go-tls-slot.patch. The _ prefix keeps the toolchain's Go sources out of ./... patterns.
TLS_GO := dist/_go-tls/$(GO_VERSION)/go/bin/go
ifeq ($(TARGET),darwin_amd64)
TOOLCHAIN := $(TLS_GO)
GO := GOTOOLCHAIN=local $(CURDIR)/$(TLS_GO)
DARWIN_GO := $(GO)
else
GO := go
DARWIN_GO := GOTOOLCHAIN=go$(GO_VERSION) go
endif
# -buildvcs=false: output depends only on the sources, and git in the build container rejects the mounted checkout's owner.
GO_BUILD := -trimpath -buildvcs=false -buildmode=c-shared -ldflags="-s -w"
CHECKS := test -z "$$(gofmt -l $$(find . -path ./dist -prune -o -name "*.go" -print) | tee /dev/stderr)" && $(GO) vet ./... && $(GO) test -race -count=1 ./...
# THIRD_PARTY_NOTICES.md names this runtime version, so the Windows build fails if the image installs another.
MINGW_VERSION := 10.0.0-3
# macOS 12 is the oldest release Go 1.26 supports. Passed as CGO flags because the Go build cache ignores MACOSX_DEPLOYMENT_TARGET.
MACOS_MIN := -mmacosx-version-min=12.0

docker = docker run --rm --platform linux/$(1) -v "$(CURDIR):/src" -v $(PLUGIN)-go-mod:/go/pkg/mod -v $(PLUGIN)-go-build-$(1):/root/.cache/go-build -w /src
ISOLATED := --network none --add-host api.anthropic.com:127.0.0.1 --add-host chatgpt.com:127.0.0.1 -e PLUGIN_ISOLATED_TEST=1
LINUX_ONLY = $(if $(filter linux,$(TARGET_OS)),,$(error $@ loads the plugin in a Linux container; set TARGET to linux_amd64 or linux_arm64))

ifeq ($(filter $(TARGET),$(TARGETS)),)
$(error TARGET must be one of: $(TARGETS))
endif

.PHONY: test linux-test build zip checksums release-assets native-test host-test load-test cpa version clean

test: $(TOOLCHAIN)
	$(CHECKS)

linux-test:
	$(call docker,$(TARGET_ARCH)) $(IMAGE) sh -c '$(CHECKS)'

# Linux and Windows builds run in the pinned image; macOS builds need a macOS host.
build: $(TOOLCHAIN)
	mkdir -p dist/$(TARGET)
ifeq ($(TARGET_OS),linux)
	$(call docker,$(TARGET_ARCH)) $(IMAGE) sh -c 'CGO_ENABLED=1 go build $(GO_BUILD) -o $(LIB) .'
else ifeq ($(TARGET_OS),windows)
	$(call docker,amd64) $(IMAGE) sh -c '\
		apt-get update -qq && \
		apt-get install -y -qq --no-install-recommends gcc-mingw-w64-x86-64-win32 >/dev/null && \
		test "$$(dpkg-query -W mingw-w64-x86-64-dev | cut -f2)" = $(MINGW_VERSION) && \
		CC=x86_64-w64-mingw32-gcc-win32 CGO_ENABLED=1 GOOS=windows GOARCH=amd64 go build $(GO_BUILD) -o $(LIB) .'
else
	CGO_ENABLED=1 GOOS=darwin GOARCH=$(TARGET_ARCH) CGO_CFLAGS="-O2 -g $(MACOS_MIN)" CGO_LDFLAGS="$(MACOS_MIN)" \
		$(DARWIN_GO) build $(GO_BUILD) -o $(LIB) .
endif
ifeq ($(TARGET),darwin_amd64)
# A stock-toolchain library would crash CLIProxyAPI, so fail unless every g access uses slot 11 (%gs:0x58).
	otool -tv $(LIB) | awk '/%gs:0x30/ {stock++} /%gs:0x58/ {patched++} \
		END {printf "g accesses: slot 11 x%d, slot 6 x%d\n", patched, stock; exit !(patched && !stock)}'
endif

# Go $(GO_VERSION) from checksum-verified source plus scripts/go-tls-slot.patch, bootstrapped by stock Go $(GO_VERSION).
$(TLS_GO): scripts/go-tls-slot.patch
	mkdir -p dist/_go-tls/$(GO_VERSION)
	cd dist/_go-tls/$(GO_VERSION) && \
		curl -fsSL -o src.tar.gz https://go.dev/dl/go$(GO_VERSION).src.tar.gz && \
		echo "$(GO_SRC_SHA256)  src.tar.gz" | shasum -a 256 -c - && \
		tar -xzf src.tar.gz && patch -d go -p1 < "$(CURDIR)/scripts/go-tls-slot.patch" && \
		cd go/src && GOROOT_BOOTSTRAP="$$(GOTOOLCHAIN=go$(GO_VERSION) go env GOROOT)" ./make.bash

zip:
	python3 scripts/package_release.py zip $(VERSION) $(TARGET)

checksums:
	python3 scripts/package_release.py checksums $(VERSION)

# Builds every target; needs a macOS host with Docker.
release-assets:
	for target in $(TARGETS); do $(MAKE) build zip TARGET=$$target || exit 1; done
	$(MAKE) checksums

native-test:
	$(LINUX_ONLY)
	$(call docker,$(TARGET_ARCH)) $(ISOLATED) -e SSL_CERT_FILE=/tmp/quota-router-fixture.pem $(IMAGE) python3 tests/native_smoke.py $(LIB)

# On macOS this runs on the host, so it needs the fixture setup from .github/workflows/ci.yml; TARGET must match the machine.
host-test: cpa
ifeq ($(TARGET_OS),darwin)
	python3 tests/host_smoke.py $(CPA_DIR)/$(CPA_ASSET) $(CPA_DIR)/checksums.txt $(LIB)
else ifeq ($(TARGET_OS),linux)
	$(call docker,$(TARGET_ARCH)) --cpus 1 --memory 384m --memory-swap 384m $(ISOLATED) -e SOAK_SECONDS=$(or $(SOAK_SECONDS),0) $(IMAGE) python3 tests/host_smoke.py $(CPA_DIR)/$(CPA_ASSET) $(CPA_DIR)/checksums.txt $(LIB)
else
	$(error host-test needs a linux or darwin TARGET)
endif

# Runs on this machine, so TARGET must match it.
load-test: cpa
	python3 tests/load_smoke.py $(CPA_DIR)/$(CPA_ASSET) $(CPA_DIR)/checksums.txt $(ZIP)

cpa:
	mkdir -p $(CPA_DIR)
	test -f $(CPA_DIR)/checksums.txt || curl --remove-on-error -fsSL -o $(CPA_DIR)/checksums.txt $(CPA_URL)/checksums.txt
	echo "$(CPA_CHECKSUMS_$(CPA_VERSION))  $(CPA_DIR)/checksums.txt" | shasum -a 256 -c -
	test -f $(CPA_DIR)/$(CPA_ASSET) || curl --remove-on-error -fsSL -o $(CPA_DIR)/$(CPA_ASSET) $(CPA_URL)/$(CPA_ASSET)

version:
	@echo $(VERSION)

clean:
	rm -rf dist coverage.out
