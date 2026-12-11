CMD=wsstat
PACKAGE_NAME=./cmd/${CMD}
OS_ARCH_PAIRS=linux/386 linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/386 windows/amd64 windows/arm64
VERSION := $(shell cat VERSION)
VERSION_LABEL ?= $(VERSION)
LDFLAGS=-ldflags "-X main.version=${VERSION_LABEL}"

.PHONY: build build-all build-multi build-os-arch clean fmt lint test test-quick smoke soak hooks explain

.DEFAULT_GOAL := explain

explain:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Options for test targets:"
	@echo "  [N=...]  - Number of times to run burst tests (default 1)"
	@echo "  [RACE=1] - Run tests with race detector"
	@echo "  [V=1]    - Add V=1 for verbose output"
	@echo "  [VERSION_LABEL=...] - Override the version embedded in the binary"
	@echo ""
	@echo "Targets:"
	@echo "  build           - Build the binary for the host OS/Arch."
	@echo "  build-all       - Build binaries for all target OS/Arch pairs."
	@echo "  clean           - Remove built binaries and clear the golangci-lint cache."
	@echo "  fmt             - Format code with gofmt."
	@echo "  lint            - Run linter (golangci-lint)."
	@echo "  test            - Run tests."
	@echo "  test-quick      - Run tests with caching (used by the pre-push hook)."
	@echo "  smoke           - Run the dev-stack smoke test (Docker mock + host binary)."
	@echo "  soak            - Run the dev-stack soak test: full CLI flag-combination matrix."
	@echo "  hooks           - Point git at the repo's .githooks directory."
	@echo "  explain         - Display this help message."

# Number of times to run burst tests, default 1
N ?= 1

TEST_FLAGS :=
ifdef RACE
	TEST_FLAGS += -race
endif
ifdef V
	TEST_FLAGS += -v
endif

build:
	@echo "==> Building binary"
	go build ${LDFLAGS} -o bin/${CMD} ${PACKAGE_NAME}

build-all: TARGETS=$(OS_ARCH_PAIRS)
build-all: build-multi

build-multi:
	@echo "==> Building binaries for all target OS/Arch pairs"
	$(foreach PAIR,$(TARGETS), $(MAKE) --no-print-directory build-os-arch OS_ARCH=$(PAIR) &&) true

build-os-arch:
	@GOOS=$(firstword $(subst /, ,$(OS_ARCH))) \
	GOARCH=$(lastword $(subst /, ,$(OS_ARCH))) \
	go build ${LDFLAGS} -o 'bin/$(CMD)-$(firstword $(subst /, ,$(OS_ARCH)))-$(lastword $(subst /, ,$(OS_ARCH)))' ${PACKAGE_NAME}

clean:
	@echo "==> Cleaning build artifacts and lint cache"
	rm -rf bin/*
	-@golangci-lint cache clean

fmt:
	@echo "==> Formatting code"
	@gofmt -s -w .

lint:
	@echo "==> Running linter (golangci-lint)"
	@golangci-lint run

test:
	@echo "==> Running tests"
	@go test -shuffle=on -count=$(N) $(TEST_FLAGS) ./...

# Cache-friendly test run (no -shuffle/-count) for the pre-push hook.
test-quick:
	@echo "==> Running tests (cached)"
	@go test ./...

hooks:
	@git config core.hooksPath .githooks
	@echo "==> core.hooksPath set to .githooks"

smoke:
	@./dev/run.sh

soak:
	@./dev/run.sh soak
