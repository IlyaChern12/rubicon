# Demo targets for the root Makefile, which includes this file. demo-violation
# itself is defined in the root Makefile and calls demo/Makefile.

.PHONY: demo-manual-fencing
demo-manual-fencing: ## Stale write scenario against manual fencing (expects 0 violations)
	$(MAKE) -C demo manual-fencing

.PHONY: demo-billing-violation
demo-billing-violation: ## Stale write scenario with the Redisson service
	$(MAKE) -C demo billing-violation

.PHONY: demo-lint
demo-lint: ## Lint the demo Go module (separate go.mod)
	$(MAKE) -C demo lint

.PHONY: demo-test
demo-test: ## Unit tests of the demo Go module
	$(MAKE) -C demo test
