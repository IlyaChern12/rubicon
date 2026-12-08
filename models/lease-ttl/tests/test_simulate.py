from __future__ import annotations

import numpy as np
import pytest
from scipy import integrate, stats

from lease_ttl.simulate import Scenario, evaluate, scenario, scenarios, wilson_interval
from lease_ttl.types import Params

SEED = 20261207


@pytest.mark.parametrize(
    ("k", "n", "lo", "hi"),
    [
        (0, 10, 0.0, 0.27753),
        (5, 10, 0.23659, 0.76341),
        (10, 10, 0.72247, 1.0),
        (1, 1000, 0.000177, 0.005634),
        (0, 0, 0.0, 1.0),
    ],
)
def test_wilson_interval(k: int, n: int, lo: float, hi: float) -> None:
    got = wilson_interval(k, n)
    assert got[0] == pytest.approx(lo, abs=1e-5)
    assert got[1] == pytest.approx(hi, abs=1e-5)


def test_watchdog_violation_averages_over_renewal_phase() -> None:
    dist = stats.expon(scale=10.0)

    def sample(rng: np.random.Generator, n: int) -> np.ndarray:
        return np.asarray(dist.rvs(size=n, random_state=rng))

    sc = Scenario("w", sample, lambda t: float(dist.sf(t)), Params(mode="watchdog"))
    lease = 60.0
    want = integrate.quad(dist.sf, 40.0, 60.0)[0] / 20.0
    assert sc.violation(lease) == pytest.approx(want, rel=1e-4)
    assert dist.sf(60.0) < sc.violation(lease) < dist.sf(40.0)


@pytest.mark.parametrize("eps", [1e-2, 1e-3])
def test_true_ttl_solves_target(eps: float) -> None:
    for sc in scenarios(1000):
        t = sc.true_ttl(eps)
        assert sc.violation(t) == pytest.approx(eps, rel=1e-4)


def test_scenarios_are_reproducible() -> None:
    for sc in scenarios(1000):
        a = sc.sample(np.random.default_rng(1), 1000)
        b = sc.sample(np.random.default_rng(1), 1000)
        assert np.array_equal(a, b)
        assert np.all(a > 0)


def test_scenario_lookup_and_evaluate_validation() -> None:
    sc = scenario("pareto", 2000)
    assert sc.name == "pareto"
    with pytest.raises(ValueError, match="unknown scenario"):
        scenario("nope", 2000)
    with pytest.raises(ValueError, match="trials"):
        evaluate(sc, ["auto"], 1e-2, 2000, trials=0, seed=SEED)


def test_baselines_violate_on_heavy_tails() -> None:
    sc = scenario("pareto", 2000)
    res = evaluate(sc, ["fixed", "phi"], 1e-3, 2000, trials=5, seed=SEED)
    for r in res.values():
        assert not r.meets_target
        assert r.rate > 5e-3


def _check_nfr05(eps: float, n: int, trials: int, histogram: bool) -> None:
    failures = []
    for sc in scenarios(n):
        r = evaluate(sc, ["auto"], eps, n, trials=trials, seed=SEED, histogram=histogram)["auto"]
        lo, hi = r.wilson
        if not r.meets_target:
            failures.append(f"{sc.name}: rate {r.rate:.2e}, Wilson [{lo:.2e}, {hi:.2e}]")
    assert not failures, failures


@pytest.mark.parametrize(("eps", "n"), [(1e-2, 2000), (1e-3, 5000)])
def test_nfr05_recommended_method_meets_eps(eps: float, n: int) -> None:
    _check_nfr05(eps, n, trials=15, histogram=False)


def test_nfr05_recommended_method_meets_eps_on_histograms() -> None:
    _check_nfr05(1e-3, 5000, trials=10, histogram=True)


@pytest.mark.slow
@pytest.mark.parametrize("histogram", [False, True])
@pytest.mark.parametrize(("eps", "n"), [(1e-2, 2000), (1e-2, 20000), (1e-3, 5000)])
def test_nfr05_full(eps: float, n: int, histogram: bool) -> None:
    _check_nfr05(eps, n, trials=200, histogram=histogram)
