BINARY_NAME=kakera
MODULE=github.com/wentf9/kakera
BIN_DIR=bin
DIST_DIR=dist

# Apple Make spawns bare recipes using parent PATH; POSIX shells need `exec` so exported PATH applies (Windows shells cannot). Explicit GOPATH_BIN (even empty) skips discovery.
RUN_TOOL :=
ifeq ($(wildcard /dev/null),/dev/null)
    DEVNULL := /dev/null
else
    DEVNULL := nul
endif

ifeq ($(OS),Windows_NT)
    SHELL_EXT := .exe
    # Windows Make can report sh.exe yet fall back to cmd.exe; `&&` forces shell invocation where cmd keeps single quotes and POSIX strips them.
    POSIX_SHELL :=
    ifneq ($(filter sh sh.exe bash bash.exe dash dash.exe zsh zsh.exe ksh ksh.exe,$(notdir $(subst \,/,$(SHELL)))),)
        ifeq ($(shell echo 'kakera-posix-shell' && echo 'kakera-posix-shell'),kakera-posix-shell kakera-posix-shell)
            POSIX_SHELL := yes
        endif
    endif
    ifeq ($(POSIX_SHELL),yes)
        RUN_TOOL := exec
        ifeq ($(origin GOPATH_BIN),undefined)
            GOPATH_BIN := $(shell if command -v cygpath >/dev/null 2>&1; then cygpath -u "$$(go env GOPATH)/bin"; else printf '%s/bin' "$$(go env GOPATH)"; fi)
        endif
        ifneq ($(shell test -d "$(GOPATH_BIN)" && echo yes),)
            export PATH := $(GOPATH_BIN):$(PATH)
        endif
        VERSION ?= $(shell git describe --tags --match "v[0-9]*" --always --dirty 2>$(DEVNULL) || echo unknown)
        COMMIT  ?= $(shell git rev-parse --short HEAD 2>$(DEVNULL) || echo unknown)
        DATE    ?= $(shell date +%Y-%m-%dT%H:%M:%S%z 2>$(DEVNULL) || git log -1 --format=%cI 2>$(DEVNULL) || echo unknown)
        RM_CMD  := rm -rf $(BIN_DIR) $(DIST_DIR) coverage.out
        ECHO_BLANK := echo ""
    else
        ifeq ($(origin GOPATH_BIN),undefined)
            GOPATH_BIN := $(shell go env GOPATH 2>$(DEVNULL))\bin
        endif
        ifneq ($(wildcard $(GOPATH_BIN)),)
            export PATH := $(GOPATH_BIN);$(PATH)
        endif
        VERSION ?= $(shell git describe --tags --match "v[0-9]*" --always --dirty 2>$(DEVNULL) || echo unknown)
        COMMIT  ?= $(shell git rev-parse --short HEAD 2>$(DEVNULL) || echo unknown)
        DATE    ?= $(shell powershell -NoProfile -Command "Get-Date -Format 'yyyy-MM-ddTHH:mm:sszzz'" 2>$(DEVNULL) || git log -1 --format=%cI 2>$(DEVNULL) || echo unknown)
        RM_CMD  := if exist $(subst /,\,$(BIN_DIR)) ( rmdir /s /q $(subst /,\,$(BIN_DIR)) ) & if exist $(subst /,\,$(DIST_DIR)) ( rmdir /s /q $(subst /,\,$(DIST_DIR)) ) & if exist coverage.out ( del /f /q coverage.out )
        ECHO_BLANK := echo.
    endif
else
    RUN_TOOL := exec
    SHELL_EXT :=
    ifeq ($(origin GOPATH_BIN),undefined)
        GOPATH_BIN := $(shell go env GOPATH 2>$(DEVNULL))/bin
    endif
    ifneq ($(shell test -d "$(GOPATH_BIN)" && echo yes),)
        export PATH := $(GOPATH_BIN):$(PATH)
    endif

    VERSION ?= $(shell git describe --tags --match "v[0-9]*" --always --dirty 2>$(DEVNULL) || echo unknown)
    COMMIT  ?= $(shell git rev-parse --short HEAD 2>$(DEVNULL) || echo unknown)
    DATE    ?= $(shell date +%Y-%m-%dT%H:%M:%S%z 2>$(DEVNULL) || git log -1 --format=%cI 2>$(DEVNULL) || echo unknown)
    RM_CMD  := rm -rf $(BIN_DIR) $(DIST_DIR) coverage.out
    ECHO_BLANK := echo ""
endif

VERSION := $(strip $(VERSION))
COMMIT  := $(strip $(COMMIT))
DATE    := $(strip $(DATE))

VERIFY_CMD := $(RUN_TOOL) go run ./scripts/ci/verify.go
PACKAGE_CMD := $(RUN_TOOL) go run ./scripts/release/package.go

GCFLAGS :=

# Go 1.27 compiles package main with `-p main`; -X must target main.<var> paired with //kakera:buildvar.
LDFLAGS := -s -w \
           -X 'main.buildVersion=$(VERSION)' \
           -X 'main.buildCommit=$(COMMIT)' \
           -X 'main.buildTime=$(DATE)'

GCFLAGS_ARG = $(if $(strip $(GCFLAGS)),-gcflags "$(GCFLAGS)",)
BUILD_FLAGS := -trimpath $(GCFLAGS_ARG) -ldflags "$(LDFLAGS)"
PACKAGE_BUILD_ARGS := --dist="$(DIST_DIR)" --version="$(VERSION)" --commit="$(COMMIT)" --date="$(DATE)" --gcflags="$(GCFLAGS)"

KAKERA_DST_SEEDS ?= 10000
FUZZ_TIME ?= 3s

.PHONY: default all clean help build build-all release
.PHONY: linux linux-arm64 linux-armv7 darwin darwin-amd64 darwin-arm64 windows windows-arm64 freebsd freebsd-amd64 freebsd-arm64
.PHONY: self-test kakeravet core root e2e cross dst gate tla mutate hygiene lean fuzz bench
.PHONY: verify verify-kakeravet verify-core verify-root verify-e2e verify-cross verify-dst verify-gate verify-gate-strict verify-tla verify-mutate verify-hygiene verify-lean verify-fuzz verify-bench verify-quick verify-full verify-release
.PHONY: vet lint test test-race test-cover ci

default: all

all: clean build

build: export CGO_ENABLED := 0
build:
	@echo "Building $(BINARY_NAME) ($(VERSION)) for current OS..."
	$(RUN_TOOL) go build $(BUILD_FLAGS) -o $(BIN_DIR)/$(BINARY_NAME)$(SHELL_EXT) ./cmd/kakera

linux:
	$(PACKAGE_CMD) build --target=linux-amd64 $(PACKAGE_BUILD_ARGS)

linux-arm64:
	$(PACKAGE_CMD) build --target=linux-arm64 $(PACKAGE_BUILD_ARGS)

linux-armv7:
	$(PACKAGE_CMD) build --target=linux-armv7 $(PACKAGE_BUILD_ARGS)

darwin: darwin-amd64 darwin-arm64

darwin-amd64:
	$(PACKAGE_CMD) build --target=darwin-amd64 $(PACKAGE_BUILD_ARGS)

darwin-arm64:
	$(PACKAGE_CMD) build --target=darwin-arm64 $(PACKAGE_BUILD_ARGS)

windows:
	$(PACKAGE_CMD) build --target=windows-amd64 $(PACKAGE_BUILD_ARGS)

windows-arm64:
	$(PACKAGE_CMD) build --target=windows-arm64 $(PACKAGE_BUILD_ARGS)

freebsd: freebsd-amd64 freebsd-arm64

freebsd-amd64:
	$(PACKAGE_CMD) build --target=freebsd-amd64 $(PACKAGE_BUILD_ARGS)

freebsd-arm64:
	$(PACKAGE_CMD) build --target=freebsd-arm64 $(PACKAGE_BUILD_ARGS)

release:
	$(PACKAGE_CMD) build --target=all $(PACKAGE_BUILD_ARGS) --checksums
	@echo "Generated $(DIST_DIR)/checksums.txt."

build-all: release

clean:
	@echo "Cleaning..."
	@$(RM_CMD)
	@$(RUN_TOOL) go clean

self-test:
	$(VERIFY_CMD) --self-test

verify:
	$(VERIFY_CMD) --stage=all

verify-kakeravet:
	$(VERIFY_CMD) --stage=kakeravet

kakeravet: verify-kakeravet

verify-core:
	$(VERIFY_CMD) --stage=core

core: verify-core

verify-root:
	$(VERIFY_CMD) --stage=root

root: verify-root

verify-e2e:
	$(VERIFY_CMD) --stage=e2e

e2e: verify-e2e

verify-cross:
	$(VERIFY_CMD) --stage=cross

cross: verify-cross

verify-dst:
	$(VERIFY_CMD) --stage=dst --dst-seeds=$(KAKERA_DST_SEEDS)

TLA_MODULE ?= all

dst: verify-dst

verify-gate:
	$(VERIFY_CMD) --stage=gate

gate: verify-gate

verify-gate-strict:
	$(VERIFY_CMD) --stage=gate --strict

verify-tla:
	$(VERIFY_CMD) --stage=tla --tla-module=$(TLA_MODULE)

tla: verify-tla

verify-mutate:
	$(VERIFY_CMD) --stage=mutate --tla-module=$(TLA_MODULE)

mutate: verify-mutate

verify-hygiene:
	$(VERIFY_CMD) --stage=hygiene

hygiene: verify-hygiene

verify-lean:
	$(VERIFY_CMD) --stage=lean

lean: verify-lean

verify-fuzz:
	$(VERIFY_CMD) --stage=fuzz --fuzz-time=$(FUZZ_TIME)

fuzz: verify-fuzz

verify-bench:
	$(VERIFY_CMD) --stage=bench

bench: verify-bench

verify-quick:
	$(VERIFY_CMD) --profile=quick

verify-full:
	$(VERIFY_CMD) --profile=full

verify-release:
	$(VERIFY_CMD) --stage=all --gowork-off
	$(VERIFY_CMD) --stage=e2e --gowork-off

vet:
	$(VERIFY_CMD) --layer=L2

lint:
	$(VERIFY_CMD) --stage=all

test:
	$(VERIFY_CMD) --stage=all --skip-lint

test-race:
	$(VERIFY_CMD) --stage=all --skip-lint

test-cover: export GOWORK := off
test-cover:
	@echo "Running core tests with atomic coverage..."
	$(RUN_TOOL) go -C core test -race -shuffle=on -count=1 ./... -covermode=atomic -coverprofile=../coverage.out
	$(RUN_TOOL) go tool cover -func=coverage.out

ci: self-test verify-hygiene verify verify-gate-strict verify-e2e verify-cross

help:
	@echo "Usage: make [target]"
	@$(ECHO_BLANK)
	@echo "Build Targets (CGO_ENABLED=0 -> $(BIN_DIR)/):"
	@echo "  all             Default target: clean and build $(BINARY_NAME)"
	@echo "  build           Build ./cmd/kakera with buildVersion/Commit/Time metadata"
	@echo "  clean           Remove $(BIN_DIR)/, $(DIST_DIR)/, coverage.out, and Go build cache"
	@$(ECHO_BLANK)
	@echo "Release & Cross-Platform Targets (via scripts/release/package.go -> $(DIST_DIR)/):"
	@echo "  release         Cross-build all release archives and generate $(DIST_DIR)/checksums.txt (alias: build-all)"
	@echo "  linux           Build linux-amd64 archive"
	@echo "  linux-arm64     Build linux-arm64 archive"
	@echo "  linux-armv7     Build linux-armv7 archive"
	@echo "  darwin          Build darwin-amd64 and darwin-arm64 archives"
	@echo "  windows         Build windows-amd64 archive"
	@echo "  windows-arm64   Build windows-arm64 archive"
	@echo "  freebsd         Build freebsd-amd64 and freebsd-arm64 archives"
	@$(ECHO_BLANK)
	@echo "Verification & Guardrails (via scripts/ci/verify.go):"
	@echo "  self-test       Run verify.go pre-flight and internal invariant self-tests"
	@echo "  verify          Run all 3 modules: kakeravet + core (GOWORK=off) + root (go.work)"
	@echo "  verify-kakeravet  Test, build, self-vet, and lint tools/kakeravet (GOWORK=off, alias: kakeravet)"
	@echo "  verify-core     Independently verify core/ embeddability (GOWORK=off, alias: core)"
	@echo "  verify-root     Verify root module under go.work (alias: root)"
	@echo "  verify-dst      Run deterministic simulation tests (KAKERA_DST_SEEDS=$(KAKERA_DST_SEEDS), alias: dst)"
	@echo "  verify-gate     Run fast static/AST TLA+ & state-symmetry convergence gate (alias: gate)"
	@echo "  verify-gate-strict  Run convergence gate and fail on any open defect/gap/drift"
	@echo "  verify-tla      Run gate + SANY + TLC suite (TLA_MODULE=$(TLA_MODULE), alias: tla)"
	@echo "  verify-mutate   Run declarative TLA+ mutation probes in isolated temp dir (TLA_MODULE=$(TLA_MODULE), alias: mutate)"
	@echo "  verify-hygiene  Run repo hygiene, 3-module go mod verify, and cross-file parity checks (alias: hygiene)"
	@echo "  verify-lean     Run L0 Lean 4 spec verification and axiom/README audit (alias: lean)"
	@echo "  verify-fuzz     Run dual-module Fuzz* smoke suite (FUZZ_TIME=$(FUZZ_TIME), alias: fuzz)"
	@echo "  verify-bench    Run dual-module Benchmark* smoke suite (-benchtime=1x, alias: bench)"
	@echo "  verify-quick    Run quick profile (hygiene + strict gate + all)"
	@echo "  verify-full     Run full L0-L5 verification profile"
	@echo "  verify-e2e      Run compiled-binary & conformance E2E tests (-tags=e2e, alias: e2e)"
	@echo "  verify-cross    Cross-build, cross-vet, and cross-lint for linux/darwin/windows/freebsd (alias: cross)"
	@echo "  verify-release  Release gate: run all + e2e with --gowork-off"
	@echo "  vet             Run L2 static invariants (hygiene, kakeravet, golangci-lint; no unit tests)"
	@echo "  lint            Run full verification including golangci-lint"
	@echo "  test            Run -race -shuffle=on -count=1 tests across all modules (--skip-lint)"
	@echo "  test-race       Alias for test"
	@echo "  test-cover      Run core/ coverage tests (GOWORK=off) and print summary"
	@echo "  ci              Run full local CI pipeline (self-test, verify-hygiene, verify, verify-gate-strict, verify-e2e, verify-cross)"
