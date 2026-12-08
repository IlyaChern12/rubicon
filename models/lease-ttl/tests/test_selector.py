from __future__ import annotations

import math

import numpy as np
import pytest
from scipy import stats

from lease_ttl import Histogram, Params, Recommendation, Uncertainty, recommend
from lease_ttl.selector import empirical_min_samples, finalize


def _lognormal(n: int, seed: int = 1) -> np.ndarray:
    rng = np.random.default_rng(seed)
    return np.asarray(stats.lognorm(s=0.8, scale=40.0).rvs(size=n, random_state=rng))


def test_empirical_min_samples_is_max_of_rules() -> None:
    p = Params()
    assert empirical_min_samples(1e-2, p) == pytest.approx(14978.67, rel=1e-4)
    assert empirical_min_samples(0.2, p) == pytest.approx(50.0)


@pytest.mark.parametrize(
    ("n", "eps", "half_life", "want"),
    [
        (50, 1e-3, None, "insufficient"),
        (2000, 1e-2, None, "evt"),
        (5000, 1e-2, None, "evt"),
        (20000, 1e-2, None, "empirical"),
        (200_000, 1e-2, 50_000.0, "ewma"),
        (20000, 1e-2, 2_000.0, "evt"),
    ],
)
def test_fr08_auto_branches(n: int, eps: float, half_life: float | None, want: str) -> None:
    rec = recommend(_lognormal(n), eps, Params(half_life=half_life))
    assert rec.method == want
    assert rec.ttl_ms == math.ceil(rec.ttl_ms)
    if want != "insufficient":
        assert rec.details["capped"] == 0.0
        assert rec.ttl_ms > rec.uncertainty.point_ms


def test_insufficient_returns_default_ttl() -> None:
    rec = recommend([], 1e-3, Params(default_ttl_ms=12345.4))
    assert rec.method == "insufficient"
    assert rec.ttl_ms == 12346.0
    assert rec.n_eff == 0.0
    # Identical holds leave no tail to fit.
    assert recommend(np.full(5000, 0.5), 1e-3).method == "insufficient"


def test_ttl_is_clamped() -> None:
    rng = np.random.default_rng(2)
    small = recommend(rng.lognormal(math.log(0.5), 0.3, 5000), 1e-3)
    assert small.method == "evt"
    assert small.ttl_ms == 10.0
    heavy = stats.pareto(b=0.9, scale=50.0).rvs(size=5000, random_state=rng)
    rec = recommend(heavy, 1e-3, Params(max_ttl_ms=5000.0))
    assert rec.ttl_ms == 5000.0
    assert rec.details["capped"] == 1.0
    unbounded = recommend(_lognormal(2000), 1e-3, method="empirical")
    assert unbounded.ttl_ms == Params().max_ttl_ms


def test_watchdog_mode_scales_by_renewal() -> None:
    x = _lognormal(5000)
    lease = recommend(x, 1e-3, Params())
    wd = recommend(x, 1e-3, Params(mode="watchdog", renew_fraction=0.25))
    assert wd.details["raw_ttl_ms"] == pytest.approx(lease.details["raw_ttl_ms"])
    assert wd.ttl_ms == math.ceil(lease.details["raw_ttl_ms"] / 0.75)


def test_finalize_rejects_nan() -> None:
    rec = Recommendation(math.nan, Uncertainty(math.nan), "evt", 0.0)
    with pytest.raises(ValueError, match="NaN"):
        finalize(rec, Params())


@pytest.mark.parametrize("method", ["empirical", "ewma", "evt", "fixed", "rfc6298", "phi"])
def test_every_method_falls_back_on_empty_input(method: str) -> None:
    rec = recommend([], 1e-2, Params(default_ttl_ms=777.0), method)
    assert rec.method == "insufficient"
    assert rec.ttl_ms == 777.0


def test_unknown_method() -> None:
    with pytest.raises(ValueError, match="unknown method"):
        recommend([1.0], 1e-3, method="magic")


@pytest.mark.parametrize("method", ["auto", "empirical", "ewma", "evt", "fixed", "rfc6298", "phi"])
def test_every_method_accepts_histograms(method: str) -> None:
    rec = recommend(Histogram.from_samples_ms(_lognormal(5000)), 1e-2, method=method)
    assert rec.ttl_ms >= Params().min_ttl_ms
