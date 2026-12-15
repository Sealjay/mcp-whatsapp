.PHONY: build test test-race test-cover lint vet fmt clean login serve smoke e2e parity check upgrade-check

SHELL := /bin/bash

BIN := ./bin/whatsapp-mcp
PKGS := ./...
GO := go
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.Version=$(VERSION)

build:
	mkdir -p bin
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/whatsapp-mcp

test:
	$(GO) test $(PKGS)

test-race:
	$(GO) test -race $(PKGS)

test-cover:
	$(GO) test -race -coverprofile=cover.out $(PKGS)
	@set -o pipefail; $(GO) tool cover -func=cover.out | tail -1

vet:
	$(GO) vet $(PKGS)

fmt:
	@files=$$(gofmt -l .) || exit 1; if [[ -n "$$files" ]]; then gofmt -d .; exit 1; fi

lint: vet fmt

e2e: build
	$(GO) test -count=1 -tags=e2e ./e2e/...

login: build
	$(BIN) login

serve: build
	$(BIN) serve

smoke: build
	@set -eu; store=$$(mktemp -d "$${TMPDIR:-/tmp}/whatsapp-mcp-smoke.XXXXXX"); \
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
	$(GO) build ./...
	$(GO) test $(PKGS)
