# lookee build pipeline: Go tests -> gomobile bind -> Gradle APK -> adb install.
# Toolchain paths default to the standard macOS locations; override on the command line,
# e.g. `make bind ANDROID_HOME=/opt/android-sdk`.

ANDROID_HOME     ?= $(HOME)/Library/Android/sdk
NDK_VERSION      ?= 28.2.13676358
ANDROID_NDK_HOME ?= $(ANDROID_HOME)/ndk/$(NDK_VERSION)
JAVA_HOME        ?= $(shell /usr/libexec/java_home -v 17 2>/dev/null)
# Release signing (docs/RELEASING.md): the keystore lives outside the repo; its password comes
# from LOOKEE_KEYSTORE_PASSWORD or, on the Mac, the login Keychain (service "lookee-release").
LOOKEE_KEYSTORE  ?= $(HOME)/.lookee/lookee-release.jks
GOBIN           ?= $(shell go env GOPATH)/bin
# Built from source with the local Go toolchain, so it always understands the Go version in use.
GOLANGCI_LINT    ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0

export ANDROID_HOME ANDROID_NDK_HOME JAVA_HOME LOOKEE_KEYSTORE
export PATH := $(GOBIN):$(ANDROID_HOME)/platform-tools:$(PATH)

# Full paths: GNU Make 3.81 (macOS default) ignores an exported PATH when it runs simple commands.
ADB      ?= $(ANDROID_HOME)/platform-tools/adb
GOMOBILE ?= $(GOBIN)/gomobile

AAR          := app/libs/lookeecore.aar
APK          := app/build/outputs/apk/debug/app-debug.apk
# Release targets the Mi Box (32-bit and 64-bit ARM); debug adds x86 for the Android 9 TV emulator.
TARGETS      ?= android/arm,android/arm64
DEBUG_TARGETS ?= $(TARGETS),android/386
MIBOX_IP     ?=
# Build tags for every Go build. purego_utp: anacrolix's default uTP is C++ (go-libutp)
# and would need libc++_shared.so, which gomobile does not package. nosqlite: anacrolix's
# SQLite piece store bundles a second SQLite that clashes with mattn/go-sqlite3.
GO_TAGS ?= purego_utp,nosqlite

.PHONY: all app-check release test lint cli cli-android push-cli serve-apk bind bind-release apk apk-release install install-release devices clean doctor

## all: the whole pipeline from a clean clone: Go tests and lint, the Android library,
## Android lint, Kotlin unit tests and the debug APK
all: test lint bind app-check

## app-check: Android lint, Kotlin unit tests and the debug APK (needs the library: make bind)
app-check: $(AAR)
	./gradlew lintDebug testDebugUnitTest assembleDebug

## test: run Go unit tests under the race detector
test:
	cd core && go test -race -tags $(GO_TAGS) ./...

## lint: vet and golangci-lint the Go core
lint:
	cd core && go vet -tags $(GO_TAGS) ./... && $(GOLANGCI_LINT) run --build-tags $(GO_TAGS) ./...

## cli: build the local harness to core/lookee-cli
cli:
	cd core && go build -tags $(GO_TAGS) -o lookee-cli ./cmd/lookee-cli

NDK_BIN := $(firstword $(wildcard $(ANDROID_NDK_HOME)/toolchains/llvm/prebuilt/*/bin))

## cli-android: build lookee-cli for the Mi Box (android/arm with cgo, so it uses Android's DNS resolver)
cli-android:
	cd core && CGO_ENABLED=1 GOOS=android GOARCH=arm GOARM=7 \
		CC=$(NDK_BIN)/armv7a-linux-androideabi26-clang CXX=$(NDK_BIN)/armv7a-linux-androideabi26-clang++ \
		go build -tags $(GO_TAGS) -trimpath -ldflags="-s -w" -o lookee-cli-android ./cmd/lookee-cli

## push-cli: copy the Android CLI to /data/local/tmp on the Mi Box
push-cli: cli-android
ifneq ($(MIBOX_IP),)
	$(ADB) connect $(MIBOX_IP):5555
endif
	$(ADB) push core/lookee-cli-android /data/local/tmp/lookee-cli
	$(ADB) shell chmod 755 /data/local/tmp/lookee-cli

## bind: build the Android library (debug: includes x86 for the emulator)
bind:
	@mkdir -p app/libs
	cd core && $(GOMOBILE) bind -tags $(GO_TAGS) -target=$(DEBUG_TARGETS) -androidapi 26 -javapkg com.lookee.core -o ../$(AAR) .

## bind-release: ARM-only Android library for release builds
bind-release:
	@mkdir -p app/libs
	cd core && $(GOMOBILE) bind -tags $(GO_TAGS) -target=$(TARGETS) -androidapi 26 -javapkg com.lookee.core -trimpath -ldflags="-s -w" -o ../$(AAR) .

## apk: build the debug APK (Phase 3+)
apk: $(AAR)
	./gradlew assembleDebug

$(AAR):
	$(MAKE) bind

## install: install the debug APK on the Mi Box (make install MIBOX_IP=192.168.x.x)
install:
ifneq ($(MIBOX_IP),)
	$(ADB) connect $(MIBOX_IP):5555
endif
	$(ADB) install -r $(APK)

## apk-release: build the optimised per-ABI APKs (R8, not debuggable): starts in ~1.5 s on the Mi Box vs ~8.4 s for debug
apk-release: bind-release
	./gradlew assembleRelease

## release: signed release APKs, app/build/outputs/apk/release/app-<abi>-release.apk
release:
	@test -f "$(LOOKEE_KEYSTORE)" || { echo "No keystore at $(LOOKEE_KEYSTORE): see docs/RELEASING.md"; exit 1; }
	@pw="$$LOOKEE_KEYSTORE_PASSWORD"; \
	if [ -z "$$pw" ]; then pw=`security find-generic-password -s lookee-release -w 2>/dev/null`; fi; \
	if [ -z "$$pw" ]; then echo "Set LOOKEE_KEYSTORE_PASSWORD or add it to the Keychain: see docs/RELEASING.md"; exit 1; fi; \
	LOOKEE_KEYSTORE_PASSWORD="$$pw" $(MAKE) apk-release

## install-release: install the release APK on the Mi Box and precompile it (~0.9 s starts)
install-release:
ifneq ($(MIBOX_IP),)
	$(ADB) connect $(MIBOX_IP):5555
endif
	$(ADB) install -r app/build/outputs/apk/release/app-armeabi-v7a-release.apk
	$(ADB) shell cmd package compile -m speed-profile -f com.lookee.tv

## serve-apk: serve the debug APK on the LAN for the TV's Downloader app (no ADB needed, Decision 12)
SERVE_PORT ?= 8686
serve-apk: $(APK)
	@ip=$$(ipconfig getifaddr en0 || ipconfig getifaddr en1); \
	echo ""; echo "  On the TV, open Downloader and enter:  http://$$ip:$(SERVE_PORT)/app-debug.apk"; echo "  Ctrl-C to stop."; echo ""; \
	cd $(dir $(APK)) && python3 -m http.server $(SERVE_PORT) --bind $$ip

$(APK):
	$(MAKE) apk

## devices: show the Mi Box's model, Android version and ABIs
devices:
ifneq ($(MIBOX_IP),)
	$(ADB) connect $(MIBOX_IP):5555
endif
	@$(ADB) shell 'echo "model:   $$(getprop ro.product.model)"; echo "android: $$(getprop ro.build.version.release) (API $$(getprop ro.build.version.sdk))"; echo "abis:    $$(getprop ro.product.cpu.abilist)"'

## doctor: check the toolchain
doctor:
	@go version
	@java -version 2>&1 | head -1
	@test -x "$(GOBIN)/gomobile" && echo "gomobile: $(GOBIN)/gomobile" || echo "gomobile: MISSING (go install golang.org/x/mobile/cmd/gomobile@latest)"
	@test -d "$(ANDROID_NDK_HOME)" && echo "ndk:      $(ANDROID_NDK_HOME)" || echo "ndk:      MISSING ($(ANDROID_NDK_HOME))"
	@$(ADB) version | head -1

clean:
	rm -rf app/libs/*.aar app/libs/*.jar core/lookee-cli core/lookee-cli-android
