# check    SANY and TLC on every .cfg, outcomes compared with "expect:"
# results  the same, TLC output kept in results/
# CONFIGS="Fencing FencingBypass" limits the run to these configurations.

CONFIGS ?=
export CONFIGS

.PHONY: check tla results lint clean

check:
	sh ./check.sh

# Same name as the target in the repository root.
tla: check

results:
	OUT=results sh ./check.sh

lint:
	shellcheck check.sh

clean:
	rm -rf .cache/out .cache/states
