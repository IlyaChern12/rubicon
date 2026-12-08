# Reference model of the lock TTL. Requires uv (https://docs.astral.sh/uv/).

UV      ?= uv
SEED    ?= 20261207
TRIALS  ?= 200

.PHONY: all sync lint fmt test test-slow vectors report clean

all: lint test vectors report

sync:
	$(UV) sync --locked

lint: sync
	$(UV) run ruff check .
	$(UV) run ruff format --check .
	$(UV) run mypy

fmt: sync
	$(UV) run ruff format .
	$(UV) run ruff check --fix .

test: sync
	$(UV) run pytest

test-slow: sync
	$(UV) run pytest -m slow --no-cov

vectors: sync
	$(UV) run python -m lease_ttl vectors --out vectors --seed $(SEED)

report: sync
	$(UV) run python -m lease_ttl report --out figures --seed $(SEED) --trials $(TRIALS)

clean:
	rm -rf .venv .pytest_cache .mypy_cache .ruff_cache .coverage
	find . -name __pycache__ -type d -prune -exec rm -rf {} +
