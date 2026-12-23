SHELL := /usr/bin/env bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help

# ---- versions (bump deliberately, never float; CI runs these same targets) ----
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
GOVULNCHECK   := go run golang.org/x/vuln/cmd/govulncheck@v1.11.0
COVERAGE      := go run github.com/vladopajic/go-test-coverage/v2@v2.23.1
GORELEASER    := go run github.com/goreleaser/goreleaser/v2@v2.20.7

# Google's SDK can speak gRPC as well as HTTP. storelet uses HTTP only, and
# leaving the rest out makes the program a quarter smaller. The release build
# in .goreleaser.yaml and test/binary use the same tag.
TAGS := disable_grpc_modules

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

# Suites that need a storage server fail without one here, instead of skipping.
# The addresses are where compose.dev.yaml puts them; set your own to override.
SERVERS := STORELET_TEST_REQUIRE_SERVERS=1 \
	STORELET_TEST_S3_ENDPOINT=$${STORELET_TEST_S3_ENDPOINT:-http://127.0.0.1:8333} \
	STORELET_TEST_GCS_ENDPOINT=$${STORELET_TEST_GCS_ENDPOINT:-http://127.0.0.1:4443} \
	STORELET_TEST_AZURE_ENDPOINT=$${STORELET_TEST_AZURE_ENDPOINT:-http://127.0.0.1:10000/devstoreaccount1}

# The suites that run the built program. `make cover` runs them apart from the
# rest, so that the program itself does the counting.
PROGRAM := ./test/e2e ./test/security

.PHONY: help
help: ## List targets
	@grep -hE '^[a-zA-Z0-9_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-17s\033[0m %s\n",$$1,$$2}'

# ---- build and run ----
.PHONY: build
build: ## Build ./bin/storelet
	CGO_ENABLED=0 go build -trimpath -tags $(TAGS) -ldflags '$(LDFLAGS)' -o bin/storelet ./cmd/storelet

.PHONY: image
image: ## Build the container image for this machine as storelet:dev
	rm -rf dist/image && mkdir -p dist/image
	arch=$$(docker version --format '{{.Server.Arch}}'); \
	CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -tags $(TAGS) -ldflags '$(LDFLAGS)' -o dist/image/linux/$$arch/storelet ./cmd/storelet; \
	docker build --platform linux/$$arch -f Dockerfile -t storelet:dev dist/image

.PHONY: snapshot
snapshot: ## Build everything a release would, and publish nothing
	$(GORELEASER) release --snapshot --clean --skip=docker

# ---- before a commit ----
.PHONY: check
check: format-check lint test ## Formatting, lint and every test that needs no server

.PHONY: format
format: ## Format the code
	$(GOLANGCI_LINT) fmt

.PHONY: format-check
format-check: ## Fail if anything is not formatted
	$(GOLANGCI_LINT) fmt --diff

.PHONY: lint
lint: ## Run the linters
	$(GOLANGCI_LINT) run

.PHONY: audit
audit: ## Fail on a known vulnerability that the code can reach
	$(GOVULNCHECK) -tags $(TAGS) ./...

# ---- tests ----
.PHONY: test
test: ## Every test that needs no server, with the race detector
	go test -race -count=1 ./...

.PHONY: servers
servers: ## Start the storage servers for the integration tests (Docker)
	docker compose -f compose.dev.yaml up -d --wait

.PHONY: servers-down
servers-down: ## Stop them and throw their files away
	docker compose -f compose.dev.yaml down -v

.PHONY: test-integration
test-integration: ## The S3, GCS and Azure adapters against real servers (`make servers` first)
	$(SERVERS) go test -race -count=1 ./internal/adapters/driven/s3 ./internal/adapters/driven/gcs ./internal/adapters/driven/azure

.PHONY: test-e2e
test-e2e: ## The built program from the outside (`make servers` first)
	$(SERVERS) STORELET_TEST_BUILDFLAGS=-race go test -count=1 $(PROGRAM)

.PHONY: test-live
test-live: ## The conformance suite on real accounts: STORELET_LIVE_CONFIG=file.yaml make test-live
	@test -n "$${STORELET_LIVE_CONFIG:-}" || { echo "set STORELET_LIVE_CONFIG to a config; see docs/runbooks/configure-a-backend.md"; exit 2; }
	go test -count=1 -timeout 30m -v -run '^TestLive$$' ./cmd/storelet

.PHONY: cover
cover: ## Every suite, merged, held to the floors in .testcoverage.yml (`make servers` first)
	rm -rf coverage && mkdir -p coverage/packages coverage/program
	$(SERVERS) go test -race -count=1 -cover $$(go list ./... | grep -v -e /test/e2e -e /test/security) -args -test.gocoverdir=$(CURDIR)/coverage/packages
	$(SERVERS) GOCOVERDIR=$(CURDIR)/coverage/program STORELET_TEST_BUILDFLAGS='-race -cover' go test -count=1 $(PROGRAM)
	go tool covdata textfmt -i=coverage/packages,coverage/program -o coverage/cover.out
	$(COVERAGE) --config=.testcoverage.yml

.PHONY: fuzz
fuzz: ## Fuzz every parser for FUZZTIME each (default 30s)
	@for target in $$(grep -rhoE '^func Fuzz[A-Za-z]+' --include='*_test.go' internal | awk '{print $$2}' | sort); do \
		pkg=$$(grep -rlE "^func $$target\(" --include='*_test.go' internal | xargs -n1 dirname); \
		echo "== $$target ($$pkg)"; go test -run '^$$' -fuzz "^$$target\$$" -fuzztime $${FUZZTIME:-30s} "./$$pkg"; \
	done

.PHONY: load
load: ## Load a running storelet with k6: make load URL=… KEY=… BUCKET=…
	@k6 run -e URL="$(URL)" -e KEY="$(KEY)" -e BUCKET="$(BUCKET)" test/load/load.js
