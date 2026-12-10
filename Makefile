SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO        ?= go
BINARIES  := rubicon rubiconctl rubicon-control rubicon-exporter
IMAGES    := rubicon rubicon-control rubicon-exporter
IMAGE_TAG ?= dev
FUZZTIME  ?= 30s
COMPOSE_FILE ?= deploy/compose/compose.yaml
COMPOSE   ?= docker compose -f $(COMPOSE_FILE)

CYCLONEDX_GOMOD_VERSION ?= v1.12.0

# Empty until the first package exists; lint and test then have nothing to do.
GO_PKGS = $(shell $(GO) list ./... 2>/dev/null)

.PHONY: help
help: ## Show this help
	@echo "Usage: make <target> [VAR=value]"
	@echo
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build all binaries into bin/
	@mkdir -p bin
	@for b in $(BINARIES); do $(GO) build -trimpath -o bin/$$b ./cmd/$$b; done

.PHONY: fmt
fmt: ## Format Go code (gofumpt, goimports)
	golangci-lint fmt ./...

.PHONY: lint
lint: ## Run golangci-lint (includes go vet analyzers)
	@if [ -n "$(GO_PKGS)" ]; then golangci-lint run ./...; else echo "lint: no Go packages"; fi

.PHONY: vuln
vuln: ## Check dependencies and stdlib with govulncheck
	govulncheck ./...

.PHONY: test
test: ## Run unit tests with the race detector
	@if [ -n "$(GO_PKGS)" ]; then $(GO) test -race -count=1 ./...; else echo "test: no Go packages"; fi

.PHONY: test-integration
test-integration: ## Run integration tests (testcontainers, needs Docker)
	$(GO) test -race -count=1 -tags integration -timeout 20m ./...

.PHONY: cover
cover: ## Run unit tests with coverage and enforce per-package thresholds
	$(GO) test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./... | tee coverage.txt
	$(GO) tool cover -func=coverage.out | tail -1
	scripts/coverage-check.sh coverage.txt

.PHONY: fuzz
fuzz: ## Run every fuzz target for FUZZTIME (default 30s)
	@for pkg in $$($(GO) list ./...); do \
	  for f in $$($(GO) test -list '^Fuzz' $$pkg | grep '^Fuzz' || true); do \
	    echo "== $$pkg $$f"; \
	    $(GO) test -run '^$$' -fuzz "^$$f\$$" -fuzztime $(FUZZTIME) $$pkg; \
	  done; \
	done

.PHONY: tla
tla: ## Model-check the TLA+ specification with TLC
	$(MAKE) -C models/tla check

.PHONY: ttl-model
ttl-model: ## Build lease model vectors and report
	$(MAKE) -C models/lease-ttl vectors report

.PHONY: compose-up
compose-up: ## Start the demo stand with docker compose
	@test -f $(COMPOSE_FILE) || { echo "$(COMPOSE_FILE) does not exist yet"; exit 1; }
	$(COMPOSE) up -d --build --wait

.PHONY: compose-down
compose-down: ## Stop the demo stand and remove its volumes
	@test -f $(COMPOSE_FILE) || { echo "$(COMPOSE_FILE) does not exist yet"; exit 1; }
	$(COMPOSE) down -v

.PHONY: demo-violation
demo-violation: ## Run the stale write scenario against the stand
	@test -f demo/Makefile || { echo "demo/Makefile does not exist yet"; exit 1; }
	$(MAKE) -C demo violation

.PHONY: demo
demo: ## Stale write without and with the gateway on the compose stand
	$(GO) run ./test/e2e/demo $(DEMO_ARGS)

.PHONY: test-e2e
test-e2e: ## End-to-end tests of the gateway on the compose stand (needs Docker)
	$(GO) test -tags e2e -count=1 -timeout 60m -v ./test/e2e/

.PHONY: experiment
experiment: ## Run experiment series and build reports
	@test -f experiments/Makefile || { echo "experiments/Makefile does not exist yet"; exit 1; }
	$(MAKE) -C experiments run

.PHONY: docker
docker: ## Build container images
	@for i in $(IMAGES); do docker build -f deploy/docker/Dockerfile --build-arg VERSION=$(IMAGE_TAG) --target $$i -t $$i:$(IMAGE_TAG) .; done

.PHONY: sbom
sbom: ## Generate a CycloneDX SBOM of the Go module
	$(GO) run github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod@$(CYCLONEDX_GOMOD_VERSION) \
	  mod -json -output sbom.cdx.json

.PHONY: clean
clean: ## Remove build and coverage artifacts
	rm -f coverage.out coverage.txt sbom.cdx.json
	rm -rf bin

# Demo targets beyond demo-violation (manual fencing, Redisson, demo module).
include demo/demo.mk
