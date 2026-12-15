.PHONY: build test test-race test-cover lint vet fmt clean login serve smoke e2e parity check upgrade-check

SHELL := /bin/bash

BIN := ./bin/whatsapp-mcp
# Keep Go attachments in the local store out of build, test and formatting input.
SOURCE_DIRS := cmd internal
PKGS := $(addsuffix /...,$(addprefix ./,$(SOURCE_DIRS)))
GO := go
# Test subprocesses use fixture settings. Never clear these for login or serve.
TEST_ENV = unset $${!WHATSAPP_MCP_@};
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.Version=$(VERSION)

build:
	mkdir -p bin
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/whatsapp-mcp

test:
	$(TEST_ENV) $(GO) test $(PKGS)

test-race:
	$(TEST_ENV) $(GO) test -race $(PKGS)

test-cover:
	$(TEST_ENV) $(GO) test -race -coverprofile=cover.out $(PKGS)
	@set -o pipefail; $(GO) tool cover -func=cover.out | tail -1

vet:
	$(GO) vet $(PKGS)

fmt:
	@files=$$(gofmt -l $(SOURCE_DIRS) e2e) || exit 1; if [[ -n "$$files" ]]; then gofmt -d $(SOURCE_DIRS) e2e; exit 1; fi

lint: vet fmt

e2e: build
	$(TEST_ENV) $(GO) test -count=1 -tags=e2e ./e2e/...

login: build
	$(BIN) login

serve: build
	$(BIN) serve

smoke: build
	@set -eu; $(TEST_ENV) store=$$(mktemp -d "$${TMPDIR:-/tmp}/whatsapp-mcp-smoke.XXXXXX"); \
	trap 'rm -rf -- "$$store"' EXIT; \
	$(BIN) -store "$$store" smoke

clean:
	rm -rf bin cover.out

parity:
	bash scripts/mdtest-parity.sh

check: lint test-cover e2e smoke parity

upgrade-check:
	$(GO) get go.mau.fi/whatsmeow@main
	$(GO) mod tidy
	$(GO) build $(PKGS)
	$(TEST_ENV) $(GO) test $(PKGS)
