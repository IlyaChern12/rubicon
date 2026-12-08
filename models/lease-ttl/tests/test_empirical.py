from __future__ import annotations

import math

import numpy as np
import pytest
from scipy import stats

from lease_ttl.empirical import (
    dkw_margin,
    dkw_min_samples,
    recommend_empirical,
    recommend_ewma,
)
from lease_ttl.histogram import Histogram
from lease_ttl.types import InsufficientDataError, Params


@pytest.mark.parametrize(
    ("n", "confidence", "two_sided", "want"),
    [
        (1000, 0.95, False, math.sqrt(math.log(20) / 2000)),
        (1000, 0.95, True, math.sqrt(math.log(40) / 2000)),
        (50, 0.99, False, math.sqrt(math.log(100) / 100)),
        (0, 0.95, False, math.inf),
    ],
)
def test_dkw_margin(n: float, confidence: float, two_sided: bool, want: float) -> None:
    assert dkw_margin(n, confidence, two_sided=two_sided) == pytest.approx(want)


def test_dkw_min_samples_makes_bound_finite() -> None:
    eps = 1e-2
    n = math.ceil(dkw_min_samples(eps, 0.95))
    assert n == 14979
    assert dkw_margin(n, 0.95) < eps
    assert dkw_margin(n - 1, 0.95) > eps


def test_empirical_order_statistic() -> None:
    x = np.arange(1.0, 100_001.0)
    eps = 0.01
    rec = recommend_empirical(x, eps, Params())
    e = dkw_margin(100_000, 0.95)
    assert rec.method == "empirical"
    assert rec.ttl_ms == math.ceil((1 - eps + e) * 100_000)
    assert rec.uncertainty.point_ms == 99_000.0
    assert rec.uncertainty.lower_ms < 99_000.0 < rec.uncertainty.upper_ms
    assert rec.details["dkw_margin"] == pytest.approx(e)


def test_empirical_is_unbounded_below_dkw_size() -> None:
    rec = recommend_empirical(np.ones(1000), 1e-3, Params())
    assert math.isinf(rec.ttl_ms)


def test_empirical_rejects_empty_input() -> None:
    with pytest.raises(InsufficientDataError):
        recommend_empirical([], 1e-2, Params())


def test_empirical_window_uses_newest_samples() -> None:
    x = np.concatenate((np.full(50_000, 1000.0), np.full(50_000, 10.0)))
    rec = recommend_empirical(x, 0.01, Params(window=50_000))
    assert rec.ttl_ms == 10.0


def test_empirical_histogram_returns_upper_bucket_edge() -> None:
    h = Histogram.from_samples_ms(np.full(100_000, 1.0))
    rec = recommend_empirical(h, 0.01, Params())
    assert rec.ttl_ms == pytest.approx(1.037)
    assert rec.uncertainty.lower_ms == pytest.approx(0.951)


def test_ewma_tracks_newest_regime() -> None:
    rng = np.random.default_rng(5)
    old = rng.exponential(10.0, 200_000)
    new = rng.exponential(40.0, 200_000)
    x = np.concatenate((old, new))
    plain = recommend_empirical(x, 0.01, Params())
    ewma = recommend_ewma(x, 0.01, Params(half_life=20_000))
    true_new = float(stats.expon(scale=40.0).isf(0.01))
    assert ewma.method == "ewma"
    assert ewma.n_eff < x.size
    assert abs(ewma.uncertainty.point_ms - true_new) < abs(plain.uncertainty.point_ms - true_new)
    assert ewma.ttl_ms >= true_new


def test_ewma_default_half_life() -> None:
    rec = recommend_ewma(np.ones(5000), 0.2, Params())
    w = np.exp2(-np.arange(5000) / 1000.0)
    assert rec.n_eff == pytest.approx(w.sum() ** 2 / (w * w).sum())


def test_eps_validation() -> None:
    with pytest.raises(ValueError, match="eps"):
        recommend_empirical([1.0], 0.0, Params())
    with pytest.raises(ValueError, match="eps"):
        recommend_ewma([1.0], 0.7, Params())


@pytest.mark.parametrize(
    "dist",
    [stats.expon(scale=50.0), stats.lognorm(s=0.8, scale=40.0), stats.pareto(b=2.5, scale=20.0)],
)
def test_fr08_empirical_bound_holds_with_fixed_seed(dist: stats.rv_continuous) -> None:
    # 40 trials at n = 20000: the one-sided 95 % bound may fail in a few,
    # never in more than 20 % of them, and the average stays below eps.
    eps = 0.01
    rng = np.random.default_rng(20261207)
    viol = []
    for _ in range(40):
        x = dist.rvs(size=20_000, random_state=rng)
        rec = recommend_empirical(x, eps, Params())
        viol.append(float(dist.sf(rec.ttl_ms)))
    v = np.array(viol)
    assert np.mean(v > eps) <= 0.2
    assert v.mean() <= eps
