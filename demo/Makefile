SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO      ?= go
COMPOSE ?= docker compose -f ../deploy/compose/compose.yaml
# Pause of instance A; the services run with LOCK_TTL=30s (DEMO_LOCK_TTL).
PAUSE   ?= 60s
# How many times each scenario runs in a row.
RUNS    ?= 1

SCENARIO = $(COMPOSE) --profile base run --rm scenario -pause $(PAUSE)

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-20s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: up
up: ## Start the stand with the base profile (no gateway)
	$(COMPOSE) --profile base up -d --build --wait

.PHONY: violation
violation: up ## Stale write with two redsync instances; fails unless violations > 0
	@for i in $$(seq $(RUNS)); do \
	  echo "== redsync, run $$i of $(RUNS)"; \
	  $(SCENARIO) -kind inventory -a http://inventory-a:8080 -b http://inventory-b:8080 -expect violations; \
	done

.PHONY: billing-violation
billing-violation: up ## Same scenario with two Redisson instances
	@for i in $$(seq $(RUNS)); do \
	  echo "== redisson, run $$i of $(RUNS)"; \
	  $(SCENARIO) -kind billing -a http://billing-a:8080 -b http://billing-b:8080 -expect violations; \
	done

.PHONY: manual-fencing
manual-fencing: up ## Same scenario with manual fencing tokens; fails unless 0 violations
	@for i in $$(seq $(RUNS)); do \
	  echo "== manual fencing, run $$i of $(RUNS)"; \
	  $(SCENARIO) -kind inventory -a http://manual-a:8080 -b http://manual-b:8080 -expect clean; \
	done

.PHONY: lint
lint: ## Lint the demo module with the repository config
	golangci-lint run --config ../.golangci.yml ./...

.PHONY: test
test: ## Unit tests of the demo module with the race detector
	$(GO) test -race -count=1 ./...

.PHONY: cover
cover: ## Unit tests with coverage per package
	$(GO) test -race -count=1 -cover ./...

.PHONY: test-integration
test-integration: ## Store and checker against PostgreSQL (testcontainers, needs Docker)
	$(GO) test -race -count=1 -tags integration ./...
