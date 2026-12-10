SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

ROOT    := $(abspath ../..)
REGISTRY ?= $(or $(DOCKER_HUB_REGISTRY),docker.io)
PROFILES ?= --profile base --profile observability
COMPOSE ?= docker compose -f $(ROOT)/deploy/compose/compose.yaml -f $(ROOT)/deploy/observability/compose.yaml

PROMETHEUS_IMAGE   := $(REGISTRY)/prom/prometheus:v3.16.0@sha256:e04987641b57704f408e31f6373ba4138ecf27cb4a165d24aabb6c38fddd0f06
ALERTMANAGER_IMAGE := $(REGISTRY)/prom/alertmanager:v0.35.1@sha256:4e3d029e69c7f61dd53a2b31a3dc427a2b81736cffca185c0854075e07969e36
OTELCOL_IMAGE      := $(REGISTRY)/otel/opentelemetry-collector-contrib:0.166.0@sha256:3e18fe04181de50bdd72e23ad4a4d6214b54351e63d496f1c58127cc4541ad7f

PROMTOOL = docker run --rm -v $(CURDIR):/w:ro -w /w --entrypoint promtool $(PROMETHEUS_IMAGE)

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-14s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: up
up: ## Start the stand with the observability profile (PROFILES to change)
	$(COMPOSE) $(PROFILES) up -d --build --wait

.PHONY: down
down: ## Stop the stand and remove its volumes
	$(COMPOSE) --profile base --profile gateway --profile pool --profile observability down -v

.PHONY: db-reader
db-reader: ## Create the read-only grafana_reader login after the fence migrations
	$(COMPOSE) --profile observability run --rm --no-deps grafana-db-init

.PHONY: check
check: check-rules check-config check-dashboards ## Validate rules, configs and dashboards

.PHONY: check-rules
check-rules: ## promtool check rules and the alert tests of every chaos scenario
	$(PROMTOOL) check rules prometheus/rules/recording.yml prometheus/rules/alerts.yml
	docker run --rm -v $(CURDIR):/w:ro -w /w/prometheus/tests --entrypoint promtool $(PROMETHEUS_IMAGE) test rules alerts.test.yml

.PHONY: check-config
check-config: ## Prometheus, Alertmanager and Collector configuration
	docker run --rm -v $(CURDIR)/prometheus:/etc/prometheus:ro --entrypoint promtool $(PROMETHEUS_IMAGE) \
	  check config /etc/prometheus/prometheus.yml
	docker run --rm -v $(CURDIR)/alertmanager:/etc/alertmanager:ro --entrypoint amtool $(ALERTMANAGER_IMAGE) \
	  check-config /etc/alertmanager/alertmanager.yml
	docker run --rm -v $(CURDIR)/otel-collector/config.yaml:/etc/otelcol/config.yaml:ro $(OTELCOL_IMAGE) \
	  validate --config=/etc/otelcol/config.yaml
	$(COMPOSE) --profile base --profile gateway --profile observability config --quiet

# Every PromQL expression of the dashboards becomes a recording rule, so that
# promtool parses it; Grafana variables are replaced with plain values first.
.PHONY: check-dashboards
check-dashboards: ## JSON structure (go test) and PromQL of every dashboard panel
	cd $(ROOT) && go test -count=1 ./deploy/observability/
	jq -s '{groups: [{name: "dashboards", rules: [.[] | .. | objects | select(has("expr")) | .expr | gsub("\\$$__rate_interval"; "1m") | gsub("\\$$[a-z_]+"; ".*") | {record: "dashboard:expr:check", expr: .}]}]}' grafana/dashboards/*.json \
	  | docker run --rm -i --entrypoint promtool $(PROMETHEUS_IMAGE) check rules --lint=none /dev/stdin
