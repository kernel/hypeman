SHELL := /bin/bash
.PHONY: oapi-generate generate-vmm-client generate-wire generate-all dev build build-linux test test-linux test-darwin test-guestmemory-linux test-guestmemory-vz install-tools gen-jwt download-ch-binaries download-firecracker-binaries download-ch-spec ensure-ch-binaries ensure-firecracker-binaries build-caddy-binaries build-caddy build-caddy-darwin ensure-caddy-binaries release-prep clean build-embedded

# Directory where local binaries will be installed
BIN_DIR ?= $(CURDIR)/bin
GO_TEST_TIMEOUT ?= 300s

$(BIN_DIR):
	mkdir -p $(BIN_DIR)

# Local binary paths
OAPI_CODEGEN ?= $(BIN_DIR)/oapi-codegen
OAPI_CODEGEN_VERSION ?= v2.5.1
AIR ?= $(BIN_DIR)/air
WIRE ?= $(BIN_DIR)/wire
XCADDY ?= $(BIN_DIR)/xcaddy
TEST_TIMEOUT ?= $(GO_TEST_TIMEOUT)

# Install oapi-codegen (pinned to match committed generated code)
$(OAPI_CODEGEN): | $(BIN_DIR)
	GOBIN=$(BIN_DIR) go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@$(OAPI_CODEGEN_VERSION)

# Install air for hot reload
$(AIR): | $(BIN_DIR)
	GOBIN=$(BIN_DIR) go install github.com/air-verse/air@latest

# Install wire for dependency injection
$(WIRE): | $(BIN_DIR)
	GOBIN=$(BIN_DIR) go install github.com/google/wire/cmd/wire@latest

# Install xcaddy for building Caddy with plugins
$(XCADDY): | $(BIN_DIR)
	GOBIN=$(BIN_DIR) go install github.com/caddyserver/xcaddy/cmd/xcaddy@latest

install-tools: $(OAPI_CODEGEN) $(AIR) $(WIRE) $(XCADDY)

# Download Cloud Hypervisor binaries (v49.0, v51.1 and v51.2 for backwards-compatible upgrades)
download-ch-binaries:
	@echo "Downloading Cloud Hypervisor binaries..."
	@mkdir -p lib/vmm/binaries/cloud-hypervisor/v49.0/{x86_64,aarch64}
	@mkdir -p lib/vmm/binaries/cloud-hypervisor/v51.1/{x86_64,aarch64}
	@mkdir -p lib/vmm/binaries/cloud-hypervisor/v51.2/{x86_64,aarch64}
	@echo "Downloading v49.0..."
	@curl -L -o lib/vmm/binaries/cloud-hypervisor/v49.0/x86_64/cloud-hypervisor \
		https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/v49.0/cloud-hypervisor-static
	@curl -L -o lib/vmm/binaries/cloud-hypervisor/v49.0/aarch64/cloud-hypervisor \
		https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/v49.0/cloud-hypervisor-static-aarch64
	@echo "Downloading v51.1..."
	@curl -L -o lib/vmm/binaries/cloud-hypervisor/v51.1/x86_64/cloud-hypervisor \
		https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/v51.1/cloud-hypervisor-static
	@curl -L -o lib/vmm/binaries/cloud-hypervisor/v51.1/aarch64/cloud-hypervisor \
		https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/v51.1/cloud-hypervisor-static-aarch64
	@echo "Downloading v51.2..."
	@curl -L -o lib/vmm/binaries/cloud-hypervisor/v51.2/x86_64/cloud-hypervisor \
		https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/v51.2/cloud-hypervisor-static
	@curl -L -o lib/vmm/binaries/cloud-hypervisor/v51.2/aarch64/cloud-hypervisor \
		https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/v51.2/cloud-hypervisor-static-aarch64
	@chmod +x lib/vmm/binaries/cloud-hypervisor/v*/*/cloud-hypervisor
	@echo "Binaries downloaded successfully"

# Firecracker versions to embed for backwards-compatible snapshot restores
FIRECRACKER_VERSIONS := v1.14.2 v1.16.1 v1.17.0

# Download Firecracker binaries
download-firecracker-binaries:
	@echo "Downloading Firecracker binaries..."
	@set -euo pipefail; \
	for version in $(FIRECRACKER_VERSIONS); do \
		mkdir -p lib/hypervisor/firecracker/binaries/firecracker/$$version/{x86_64,aarch64}; \
		for arch in x86_64 aarch64; do \
			echo "Downloading $$version for $$arch..."; \
			tgz=$$(mktemp); \
			curl -fL -o "$$tgz" "https://github.com/firecracker-microvm/firecracker/releases/download/$$version/firecracker-$$version-$$arch.tgz"; \
			for bin in firecracker jailer; do \
				tar -xzOf "$$tgz" "release-$$version-$$arch/$$bin-$$version-$$arch" \
					> lib/hypervisor/firecracker/binaries/firecracker/$$version/$$arch/$$bin; \
			done; \
			rm -f "$$tgz"; \
		done; \
	done
	@chmod +x lib/hypervisor/firecracker/binaries/firecracker/v*/*/firecracker lib/hypervisor/firecracker/binaries/firecracker/v*/*/jailer
	@echo "Firecracker binaries downloaded successfully"

# The macOS port is a signed, standalone VMM. Verify the pinned archive before
# extracting both the binary for go:embed and the notices for the release.
FIRECRACKER_MACOS_VERSION := v1.19.0-2
FIRECRACKER_MACOS_SHA256 := 3c3a2338d6d5bece3666db8a06f22a3c85c85d8ac7140c04312cf858b948a09a
FIRECRACKER_MACOS_NAME := firecracker-macos-$(FIRECRACKER_MACOS_VERSION)-aarch64
FIRECRACKER_MACOS_DIR := lib/hypervisor/firecracker/darwin/firecracker/$(FIRECRACKER_MACOS_VERSION)/aarch64

.PHONY: download-firecracker-macos
download-firecracker-macos: | $(BIN_DIR)
	@set -eu; \
	archive="$(BIN_DIR)/$(FIRECRACKER_MACOS_NAME).tgz"; \
	if [ ! -f "$$archive" ]; then \
		curl -fsSL --retry 3 -o "$$archive.tmp" \
			"https://github.com/exoharness/firecracker-macos/releases/download/$(FIRECRACKER_MACOS_VERSION)/$(FIRECRACKER_MACOS_NAME).tgz"; \
		mv "$$archive.tmp" "$$archive"; \
	fi; \
	echo "$(FIRECRACKER_MACOS_SHA256)  $$archive" | shasum -a 256 -c - || { rm -f "$$archive"; exit 1; }; \
	mkdir -p $(FIRECRACKER_MACOS_DIR); \
	tar -xzf "$$archive" --strip-components 1 -C $(FIRECRACKER_MACOS_DIR); \
	codesign --verify $(FIRECRACKER_MACOS_DIR)/firecracker

# Caddy version and modules
CADDY_VERSION := v2.10.2
CADDY_DNS_MODULES := --with github.com/caddy-dns/cloudflare
# Caddy 2.10.2 panics at startup on hypeman's config when built with Go 1.27 or
# newer. xcaddy ignores this repo's go.mod, so without this it uses whichever Go
# is installed. Caddy 2.11 has the fix.
CADDY_GO_TOOLCHAIN ?= go1.26.10

# Build Caddy with DNS modules using xcaddy
# xcaddy builds Caddy from source with the specified modules
build-caddy-binaries: $(XCADDY)
	@echo "Building Caddy $(CADDY_VERSION) with DNS modules..."
	@mkdir -p lib/ingress/binaries/caddy/$(CADDY_VERSION)/x86_64
	@mkdir -p lib/ingress/binaries/caddy/$(CADDY_VERSION)/aarch64
	@echo "Building Caddy $(CADDY_VERSION) for x86_64..."
	GOTOOLCHAIN=$(CADDY_GO_TOOLCHAIN) GOOS=linux GOARCH=amd64 $(XCADDY) build $(CADDY_VERSION) \
		$(CADDY_DNS_MODULES) \
		--output lib/ingress/binaries/caddy/$(CADDY_VERSION)/x86_64/caddy
	@echo "Building Caddy $(CADDY_VERSION) for aarch64..."
	GOTOOLCHAIN=$(CADDY_GO_TOOLCHAIN) GOOS=linux GOARCH=arm64 $(XCADDY) build $(CADDY_VERSION) \
		$(CADDY_DNS_MODULES) \
		--output lib/ingress/binaries/caddy/$(CADDY_VERSION)/aarch64/caddy
	@chmod +x lib/ingress/binaries/caddy/$(CADDY_VERSION)/*/caddy
	@echo "Caddy binaries built successfully with DNS modules"

# Build Caddy with the same DNS modules for macOS hosts, which find it next to
# hypeman (bin/caddy) or on PATH instead of embedding it.
build-caddy-darwin: $(XCADDY) | $(BIN_DIR)
	GOTOOLCHAIN=$(CADDY_GO_TOOLCHAIN) GOOS=darwin GOARCH=arm64 $(XCADDY) build $(CADDY_VERSION) \
		$(CADDY_DNS_MODULES) \
		--output $(BIN_DIR)/caddy

# Build Caddy for current architecture only (faster for development)
build-caddy: $(XCADDY)
	@echo "Building Caddy $(CADDY_VERSION) with DNS modules for current architecture..."
	@ARCH=$$(uname -m); \
	if [ "$$ARCH" = "x86_64" ]; then \
		CADDY_ARCH=x86_64; \
		GOARCH=amd64; \
	elif [ "$$ARCH" = "aarch64" ] || [ "$$ARCH" = "arm64" ]; then \
		CADDY_ARCH=aarch64; \
		GOARCH=arm64; \
	else \
		echo "Unsupported architecture: $$ARCH"; exit 1; \
	fi; \
	mkdir -p lib/ingress/binaries/caddy/$(CADDY_VERSION)/$$CADDY_ARCH; \
	GOTOOLCHAIN=$(CADDY_GO_TOOLCHAIN) GOOS=linux GOARCH=$$GOARCH $(XCADDY) build $(CADDY_VERSION) \
		$(CADDY_DNS_MODULES) \
		--output lib/ingress/binaries/caddy/$(CADDY_VERSION)/$$CADDY_ARCH/caddy; \
	chmod +x lib/ingress/binaries/caddy/$(CADDY_VERSION)/$$CADDY_ARCH/caddy
	@echo "Caddy binary built successfully"

# Download Cloud Hypervisor API spec
# All embedded CH versions currently share the same API spec (v0.3.0).
# Multiple API versions will only be needed once there are breaking changes
# introduced. Use version-specific Capabilities when new features are
# introduced that aren't supported on previous versions.
download-ch-spec:
	@echo "Downloading Cloud Hypervisor API spec..."
	@mkdir -p specs/cloud-hypervisor/api-v0.3.0
	@curl -L -o specs/cloud-hypervisor/api-v0.3.0/cloud-hypervisor.yaml \
		https://raw.githubusercontent.com/cloud-hypervisor/cloud-hypervisor/refs/tags/v51.1/vmm/src/api/openapi/cloud-hypervisor.yaml
	@echo "API spec downloaded"

# Generate Go code from OpenAPI spec
oapi-generate: $(OAPI_CODEGEN)
	@echo "Generating Go code from OpenAPI spec..."
	$(OAPI_CODEGEN) -config ./oapi-codegen.yaml ./openapi.yaml
	@echo "Formatting generated code..."
	go fmt ./lib/oapi/oapi.go

# Generate Cloud Hypervisor client from their OpenAPI spec
generate-vmm-client: $(OAPI_CODEGEN)
	@echo "Generating Cloud Hypervisor client from spec..."
	$(OAPI_CODEGEN) -config ./oapi-codegen-vmm.yaml ./specs/cloud-hypervisor/api-v0.3.0/cloud-hypervisor.yaml
	@echo "Formatting generated code..."
	go fmt ./lib/vmm/vmm.go

# Generate wire dependency injection code
generate-wire: $(WIRE)
	@echo "Generating wire code..."
	cd ./cmd/api && $(WIRE)

# Install proto generators from go.mod versions (pinned via tools.go)
install-proto-tools:
	@echo "Installing proto generators from go.mod versions..."
	go install google.golang.org/protobuf/cmd/protoc-gen-go
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc

# Generate gRPC code from proto
# Run 'make install-proto-tools' first to install generators from go.mod
generate-grpc: install-proto-tools
	@echo "Generating gRPC code from proto..."
	@echo "Using protoc-gen-go: $$(protoc-gen-go --version)"
	@echo "Using protoc-gen-go-grpc: $$(protoc-gen-go-grpc --version)"
	protoc --go_out=. --go_opt=paths=source_relative \
		--go-grpc_out=. --go-grpc_opt=paths=source_relative \
		lib/guest/guest.proto

# Generate all code
generate-all: oapi-generate generate-vmm-client generate-wire generate-grpc

# Check if CH binaries exist for this host and match the expected architecture.
.PHONY: ensure-ch-binaries
ensure-ch-binaries:
	@ARCH=$$(uname -m); \
	if [ "$$ARCH" = "x86_64" ]; then \
		CH_ARCH=x86_64; \
		CH_FILE_PATTERN='x86-64'; \
	elif [ "$$ARCH" = "aarch64" ] || [ "$$ARCH" = "arm64" ]; then \
		CH_ARCH=aarch64; \
		CH_FILE_PATTERN='aarch64|ARM aarch64'; \
	else \
		echo "Unsupported architecture: $$ARCH"; exit 1; \
	fi; \
	NEEDS_DOWNLOAD=0; \
	for CH_VERSION in v49.0 v51.1 v51.2; do \
		CH_BIN=lib/vmm/binaries/cloud-hypervisor/$$CH_VERSION/$$CH_ARCH/cloud-hypervisor; \
		if [ ! -f "$$CH_BIN" ]; then \
			echo "Cloud Hypervisor binary not found: $$CH_BIN"; \
			NEEDS_DOWNLOAD=1; \
			break; \
		fi; \
		CH_FILE_DESC=$$(file -b "$$CH_BIN" 2>/dev/null || true); \
		if ! printf '%s\n' "$$CH_FILE_DESC" | grep -Eiq "$$CH_FILE_PATTERN"; then \
			echo "Cloud Hypervisor binary has unexpected architecture: $$CH_BIN"; \
			echo "file output: $$CH_FILE_DESC"; \
			NEEDS_DOWNLOAD=1; \
			break; \
		fi; \
	done; \
	if [ "$$NEEDS_DOWNLOAD" = "1" ]; then \
		echo "Refreshing Cloud Hypervisor binaries..."; \
		rm -rf lib/vmm/binaries/cloud-hypervisor; \
		$(MAKE) download-ch-binaries; \
	fi

# Check if Firecracker binaries exist, download if missing
.PHONY: ensure-firecracker-binaries
ensure-firecracker-binaries:
	@ARCH=$$(uname -m); \
	if [ "$$ARCH" = "x86_64" ]; then \
		FC_ARCH=x86_64; \
	elif [ "$$ARCH" = "aarch64" ] || [ "$$ARCH" = "arm64" ]; then \
		FC_ARCH=aarch64; \
	else \
		echo "Unsupported architecture: $$ARCH"; exit 1; \
	fi; \
	for version in $(FIRECRACKER_VERSIONS); do \
		if [ ! -f lib/hypervisor/firecracker/binaries/firecracker/$$version/$$FC_ARCH/firecracker ] || \
			[ ! -f lib/hypervisor/firecracker/binaries/firecracker/$$version/$$FC_ARCH/jailer ]; then \
			echo "Firecracker binaries not found, downloading..."; \
			$(MAKE) download-firecracker-binaries; \
			break; \
		fi; \
	done

# Check if Caddy binaries exist, build if missing
.PHONY: ensure-caddy-binaries
ensure-caddy-binaries:
	@ARCH=$$(uname -m); \
	if [ "$$ARCH" = "x86_64" ]; then \
		CADDY_ARCH=x86_64; \
	elif [ "$$ARCH" = "aarch64" ] || [ "$$ARCH" = "arm64" ]; then \
		CADDY_ARCH=aarch64; \
	else \
		echo "Unsupported architecture: $$ARCH"; exit 1; \
	fi; \
	if [ ! -f lib/ingress/binaries/caddy/$(CADDY_VERSION)/$$CADDY_ARCH/caddy ]; then \
		echo "Caddy binary not found, building with xcaddy..."; \
		$(MAKE) build-caddy; \
	fi

# Build guest-agent (guest binary) into its own directory for embedding
# Cross-compile for Linux since it runs inside the VM
lib/system/guest_agent/guest-agent: lib/system/guest_agent/*.go
	@echo "Building guest-agent for Linux..."
	cd lib/system/guest_agent && CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o guest-agent .

# Build the macOS guest-agent, carried on the read-only agent disk of macOS guests.
# Darwin AF_VSOCK needs cgo, so it builds only on macOS, the only host that embeds it.
lib/system/guest_agent/guest-agent-darwin: lib/system/guest_agent/*.go
	@echo "Building guest-agent for macOS..."
	cd lib/system/guest_agent && CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -ldflags="-s -w" -o guest-agent-darwin .

# Build init binary (runs as PID 1 in guest VM) for embedding
# Cross-compile for Linux since it runs inside the VM
lib/system/init/init: lib/system/init/*.go
	@echo "Building init binary for Linux..."
	cd lib/system/init && CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o init .

build-embedded:
	@$(MAKE) -B lib/system/guest_agent/guest-agent
ifeq ($(shell uname -s),Darwin)
	@$(MAKE) download-firecracker-macos
	@$(MAKE) -B lib/system/guest_agent/guest-agent-darwin
endif
	@$(MAKE) -B lib/system/init/init

# Build the binary
build:
ifeq ($(shell uname -s),Darwin)
	$(MAKE) build-darwin
else
	$(MAKE) build-linux
endif

build-linux: ensure-ch-binaries ensure-firecracker-binaries ensure-caddy-binaries build-embedded | $(BIN_DIR)
	go build -tags containers_image_openpgp -o $(BIN_DIR)/hypeman ./cmd/api

# Build all binaries
build-all: build

# Run in development mode with hot reload
# On macOS, redirects to dev-darwin which uses vz instead of cloud-hypervisor
dev:
	@if [ "$$(uname)" = "Darwin" ]; then \
		$(MAKE) dev-darwin; \
	else \
		$(MAKE) dev-linux; \
	fi

# Linux development mode with hot reload
dev-linux: ensure-ch-binaries ensure-firecracker-binaries ensure-caddy-binaries build-embedded $(AIR)
	@rm -f ./tmp/main
	$(AIR) -c .air.toml

# Run tests
# Usage: make test                              - runs all tests
#        make test TEST=TestCreateInstanceWithNetwork  - runs specific test
test:
ifeq ($(shell uname -s),Darwin)
	$(MAKE) test-darwin
else
	$(MAKE) test-linux
endif

# Linux tests (as root for network capabilities)
test-linux: ensure-ch-binaries ensure-firecracker-binaries ensure-caddy-binaries build-embedded
	@VERBOSE_FLAG=""; \
	TEST_PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:$$PATH"; \
	if [ -n "$(VERBOSE)" ]; then VERBOSE_FLAG="-v"; fi; \
	if [ -n "$(TEST)" ]; then \
		echo "Running specific test: $(TEST)"; \
		sudo env "PATH=$$TEST_PATH" "DOCKER_CONFIG=$${DOCKER_CONFIG:-$$HOME/.docker}" "CI=$${CI:-}" \
			"GITHUB_TOKEN=$${GITHUB_TOKEN:-}" \
			"TMPDIR=$${TMPDIR:-/tmp}" \
			"HYPEMAN_TEST_PREWARM_DIR=$${HYPEMAN_TEST_PREWARM_DIR:-}" \
			"HYPEMAN_TEST_PREWARM_STRICT=$${HYPEMAN_TEST_PREWARM_STRICT:-}" \
			"HYPEMAN_TEST_REGISTRY=$${HYPEMAN_TEST_REGISTRY:-}" \
			"HYPEMAN_TEST_FIRECRACKER_JAILER=$${HYPEMAN_TEST_FIRECRACKER_JAILER:-}" \
			"HYPEMAN_HYPERVISOR_BOOT_BENCH=$${HYPEMAN_HYPERVISOR_BOOT_BENCH:-}" \
			"HYPEMAN_HYPERVISOR_BOOT_BENCH_SAMPLES=$${HYPEMAN_HYPERVISOR_BOOT_BENCH_SAMPLES:-}" \
			"HYPEMAN_HYPERVISOR_BOOT_BENCH_TYPES=$${HYPEMAN_HYPERVISOR_BOOT_BENCH_TYPES:-}" \
			go test -tags containers_image_openpgp -run=$(TEST) $$VERBOSE_FLAG -timeout=$(TEST_TIMEOUT) ./...; \
	else \
		sudo env "PATH=$$TEST_PATH" "DOCKER_CONFIG=$${DOCKER_CONFIG:-$$HOME/.docker}" "CI=$${CI:-}" \
			"GITHUB_TOKEN=$${GITHUB_TOKEN:-}" \
			"TMPDIR=$${TMPDIR:-/tmp}" \
			"HYPEMAN_TEST_PREWARM_DIR=$${HYPEMAN_TEST_PREWARM_DIR:-}" \
			"HYPEMAN_TEST_PREWARM_STRICT=$${HYPEMAN_TEST_PREWARM_STRICT:-}" \
			"HYPEMAN_TEST_REGISTRY=$${HYPEMAN_TEST_REGISTRY:-}" \
			"HYPEMAN_TEST_FIRECRACKER_JAILER=$${HYPEMAN_TEST_FIRECRACKER_JAILER:-}" \
			"HYPEMAN_HYPERVISOR_BOOT_BENCH=$${HYPEMAN_HYPERVISOR_BOOT_BENCH:-}" \
			"HYPEMAN_HYPERVISOR_BOOT_BENCH_SAMPLES=$${HYPEMAN_HYPERVISOR_BOOT_BENCH_SAMPLES:-}" \
			"HYPEMAN_HYPERVISOR_BOOT_BENCH_TYPES=$${HYPEMAN_HYPERVISOR_BOOT_BENCH_TYPES:-}" \
			go test -tags containers_image_openpgp $$VERBOSE_FLAG -timeout=$(TEST_TIMEOUT) ./...; \
	fi

# macOS tests (no sudo needed, adds e2fsprogs to PATH)
# Uses 'go list' to discover compilable packages, then filters out packages
# whose test files reference Linux-only symbols (devices, system/init).
DARWIN_EXCLUDE_PKGS := /lib/devices|/lib/system/init
test-darwin: build-embedded sign-vz-shim
	@VERBOSE_FLAG=""; \
	if [ -n "$(VERBOSE)" ]; then VERBOSE_FLAG="-v"; fi; \
	PKGS=$$(PATH="/opt/homebrew/opt/e2fsprogs/sbin:$(PATH)" \
		go list -tags containers_image_openpgp ./... 2>/dev/null | grep -Ev '$(DARWIN_EXCLUDE_PKGS)'); \
	if [ -n "$(TEST)" ]; then \
		echo "Running specific test: $(TEST)"; \
		PATH="/opt/homebrew/opt/e2fsprogs/sbin:$(PATH)" \
		go test -tags containers_image_openpgp -run=$(TEST) $$VERBOSE_FLAG -timeout=$(TEST_TIMEOUT) $$PKGS; \
	else \
		PATH="/opt/homebrew/opt/e2fsprogs/sbin:$(PATH)" \
		go test -tags containers_image_openpgp $$VERBOSE_FLAG -timeout=$(TEST_TIMEOUT) $$PKGS; \
	fi

# Manual-only guest memory policy integration tests (Linux hypervisors).
test-guestmemory-linux: ensure-ch-binaries ensure-firecracker-binaries ensure-caddy-binaries build-embedded
	@TEST_PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:$$PATH"; \
	GUESTMEM_TIMEOUT="$${GUESTMEMORY_TEST_TIMEOUT:-15m}"; \
	echo "Running manual guest memory integration tests (CloudHypervisor, QEMU, Firecracker)"; \
	for TEST_NAME in TestGuestMemoryPolicyCloudHypervisor TestGuestMemoryPolicyQEMU TestGuestMemoryPolicyFirecracker; do \
		echo "Running $$TEST_NAME"; \
		sudo env "PATH=$$TEST_PATH" "DOCKER_CONFIG=$${DOCKER_CONFIG:-$$HOME/.docker}" "CI=$${CI:-}" "HYPEMAN_RUN_GUESTMEMORY_TESTS=1" \
			go test -count=1 -tags containers_image_openpgp -run="^$$TEST_NAME$$" -timeout="$$GUESTMEM_TIMEOUT" ./lib/instances || exit $$?; \
	done

# Manual-only guest memory policy integration test (macOS VZ).
test-guestmemory-vz: build-embedded sign-vz-shim
	@echo "Running manual guest memory integration test (VZ)"; \
	PATH="/opt/homebrew/opt/e2fsprogs/sbin:$(PATH)" \
	HYPEMAN_RUN_GUESTMEMORY_TESTS=1 \
	go test -count=1 -tags containers_image_openpgp -run='^TestGuestMemoryPolicyVZ$$' -timeout=$(TEST_TIMEOUT) ./lib/instances

# Generate JWT token for testing
# Usage: make gen-jwt [USER_ID=test-user]
# Checks CONFIG_PATH, then local config.yaml, then default config paths
gen-jwt:
	@CONFIG_PATH=$${CONFIG_PATH:-$$([ -f config.yaml ] && echo config.yaml)} go run ./cmd/gen-jwt -user-id $${USER_ID:-test-user}

# Build the generic builder image for builds
build-builder:
	docker build -t hypeman/builder:latest -f lib/builds/images/generic/Dockerfile .

# Alias for backwards compatibility
build-builders: build-builder

# Run E2E build system test (requires server running: make dev)
e2e-build-test:
	@./scripts/e2e-build-test.sh

# Clean generated files and binaries
clean:
	rm -rf $(BIN_DIR)
	rm -rf lib/vmm/binaries/cloud-hypervisor/
	rm -rf lib/hypervisor/firecracker/binaries/firecracker/ lib/hypervisor/firecracker/darwin/
	rm -rf lib/ingress/binaries/
	rm -f lib/system/guest_agent/guest-agent lib/system/guest_agent/guest-agent-darwin
	rm -f lib/system/init/init
	rm -f lib/hypervisor/vz/vz-shim/vz-shim

# Prepare for release build (called by GoReleaser)
# Downloads all embedded binaries and builds embedded components
release-prep: download-ch-binaries download-firecracker-binaries build-caddy-binaries build-embedded
	go mod tidy

# =============================================================================
# macOS (vz/Virtualization.framework) targets
# =============================================================================

# Entitlements file for macOS codesigning
ENTITLEMENTS_FILE ?= vz.entitlements

# Build vz-shim (subprocess that hosts vz VMs) from the Swift sources in
# cmd/vz-shim. Also copies to embed directory so it gets embedded in the hypeman
# binary. It links DiskImageKit and the vmnet network API, so it needs the macOS 27
# SDK (Xcode 27); the binary runs on macOS 26, and stacked disks need macOS 27.
VZ_SHIM_SOURCES := $(wildcard cmd/vz-shim/*.swift)
VZ_SHIM_TARGET ?= $(shell uname -m)-apple-macos26.0

# DARWIN_LDFLAGS silences the macOS (Xcode 15+) linker's "ignoring duplicate
# libraries: '-lobjc'" warning: cgo deps that link Virtualization.framework
# specify -lobjc more than once, which the new linker flags. Harmless; suppress.
DARWIN_LDFLAGS := -ldflags=-extldflags=-Wl,-no_warn_duplicate_libraries

.PHONY: build-vz-shim
build-vz-shim: | $(BIN_DIR)
	@echo "Building vz-shim for macOS..."
	@sdk=$$(xcrun --sdk macosx --show-sdk-version); case $$sdk in 2[7-9]*|[3-9][0-9]*) ;; *) echo "vz-shim needs the macOS 27 SDK (Xcode 27); found $$sdk" >&2; exit 1;; esac
	swiftc -O -target $(VZ_SHIM_TARGET) -o $(BIN_DIR)/vz-shim $(VZ_SHIM_SOURCES)
	codesign --sign - --entitlements $(ENTITLEMENTS_FILE) --force $(BIN_DIR)/vz-shim
	mkdir -p lib/hypervisor/vz/vz-shim
	cp $(BIN_DIR)/vz-shim lib/hypervisor/vz/vz-shim/vz-shim
	@echo "Build complete: $(BIN_DIR)/vz-shim"

# build-vz-shim signs the shim before it is embedded; kept for existing callers.
.PHONY: sign-vz-shim
sign-vz-shim: build-vz-shim

# Build for macOS with VZ and Firecracker support
# Guest-agent and init are cross-compiled for Linux (they run inside the VM)
.PHONY: build-darwin
build-darwin: build-embedded build-vz-shim | $(BIN_DIR)
	@echo "Building hypeman for macOS with VZ and Firecracker support..."
	go build -tags containers_image_openpgp $(DARWIN_LDFLAGS) -o $(BIN_DIR)/hypeman ./cmd/api
	@echo "Build complete: $(BIN_DIR)/hypeman"

# Sign the binary with entitlements (required for Virtualization.framework)
# Usage: make sign-darwin
.PHONY: sign-darwin
sign-darwin: build-darwin sign-vz-shim
	@echo "Signing $(BIN_DIR)/hypeman with entitlements..."
	codesign --sign - --entitlements $(ENTITLEMENTS_FILE) --force $(BIN_DIR)/hypeman
	@echo "Verifying signature..."
	codesign --display --entitlements - $(BIN_DIR)/hypeman

# Sign with a specific identity (for distribution)
# Usage: make sign-darwin-identity IDENTITY="Developer ID Application: Your Name"
.PHONY: sign-darwin-identity
sign-darwin-identity: build-darwin
	@if [ -z "$(IDENTITY)" ]; then \
		echo "Error: IDENTITY not set. Usage: make sign-darwin-identity IDENTITY='Developer ID Application: ...'"; \
		exit 1; \
	fi
	@echo "Signing $(BIN_DIR)/hypeman with identity: $(IDENTITY)"
	codesign --sign "$(IDENTITY)" --entitlements $(ENTITLEMENTS_FILE) --force --options runtime $(BIN_DIR)/hypeman
	@echo "Verifying signature..."
	codesign --verify --verbose $(BIN_DIR)/hypeman

# Run on macOS with vz support (development mode)
# Automatically signs the binary before running
.PHONY: dev-darwin
# macOS development mode with hot reload (uses vz, no sudo needed)
dev-darwin: build-embedded $(AIR)
	@rm -f ./tmp/main
	PATH="/opt/homebrew/opt/e2fsprogs/sbin:$(PATH)" $(AIR) -c .air.darwin.toml

# Run without hot reload (for agents)
run:
	@if [ "$$(uname)" = "Darwin" ]; then \
		$(MAKE) run-darwin; \
	else \
		$(MAKE) run-linux; \
	fi

run-linux: ensure-ch-binaries ensure-caddy-binaries build-embedded build
	./bin/hypeman

run-darwin: sign-darwin
	PATH="/opt/homebrew/opt/e2fsprogs/sbin:$(PATH)" ./bin/hypeman

# Quick test of vz package compilation
.PHONY: test-vz-compile
test-vz-compile:
	@echo "Testing vz package compilation..."
	go build ./lib/hypervisor/vz/...
	@echo "vz package compiles successfully"

# Verify entitlements on a signed binary
.PHONY: verify-entitlements
verify-entitlements:
	@if [ ! -f $(BIN_DIR)/hypeman ]; then \
		echo "Error: $(BIN_DIR)/hypeman not found. Run 'make sign-darwin' first."; \
		exit 1; \
	fi
	@echo "Entitlements on $(BIN_DIR)/hypeman:"
	codesign --display --entitlements - $(BIN_DIR)/hypeman
