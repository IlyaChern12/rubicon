from __future__ import annotations

import math

import numpy as np
import pytest
from scipy import stats

from lease_ttl.data import prepare
from lease_ttl.evt import (
    Exceedances,
    anderson_darling,
    candidates,
    find_root,
    fit_gpd,
    golden_max,
    gpd_cdf,
    gpd_logsf,
    gpd_quantile,
    grid_golden_max,
    loglik,
    profile_loglik,
    recommend_evt,
    tail_quantile,
)
from lease_ttl.histogram import Histogram
from lease_ttl.types import InsufficientDataError, Params


def _points(y: np.ndarray, threshold: float = 0.0, zeta: float = 1.0) -> Exceedances:
    return Exceedances(False, y, y, np.ones_like(y), threshold, zeta)


@pytest.mark.parametrize("xi", [-0.3, 0.0, 1e-10, 0.25, 1.2])
def test_gpd_primitives_match_scipy(xi: float) -> None:
    sigma = 7.0
    ref = stats.genpareto(c=xi, scale=sigma)
    y = np.array([0.0, 0.5, 3.0, 10.0, 20.0])
    if xi < 0:
        y = y[y < sigma / -xi]
    np.testing.assert_allclose(gpd_logsf(y, xi, sigma), ref.logsf(y), rtol=1e-6, atol=1e-12)
    np.testing.assert_allclose(gpd_cdf(y, xi, sigma), ref.cdf(y), rtol=1e-6, atol=1e-12)
    for r in (0.1, 1e-3):
        assert gpd_quantile(xi, sigma, r) == pytest.approx(ref.isf(r), rel=1e-6)
    ex = _points(y + 1e-3)
    assert loglik(ex, xi, sigma) == pytest.approx(float(ref.logpdf(y + 1e-3).sum()), rel=1e-6)


def test_gpd_support_and_invalid_scale() -> None:
    y = np.array([1.0, 5.0, math.inf])
    ls = gpd_logsf(y, -0.5, 2.0)
    assert ls[0] == pytest.approx(2.0 * math.log(0.75))
    assert ls[1] == -math.inf
    assert ls[2] == -math.inf
    assert loglik(_points(np.array([5.0])), -0.5, 2.0) == -math.inf
    assert loglik(_points(np.array([1.0])), 0.1, 0.0) == -math.inf


def test_golden_and_grid_search() -> None:
    x, fx = golden_max(lambda t: -((t - 1.3) ** 2), -5.0, 5.0)
    assert x == pytest.approx(1.3, abs=1e-6)
    assert fx == pytest.approx(0.0, abs=1e-10)
    x, _ = grid_golden_max(lambda t: -abs(t - 0.77), np.linspace(-1.0, 2.0, 21))
    assert x == pytest.approx(0.77, abs=1e-6)
    _, fx = grid_golden_max(lambda t: -math.inf, np.linspace(0.0, 1.0, 5))
    assert fx == -math.inf


def test_find_root() -> None:
    assert find_root(lambda t: t * t - 2.0, 0.0, 3.0) == pytest.approx(math.sqrt(2), rel=1e-6)
    assert find_root(lambda t: math.exp(t) - 10.0, 0.0, 10.0) == pytest.approx(math.log(10))
    assert find_root(lambda t: t, 0.0, 1.0) == 0.0
    with pytest.raises(ValueError, match="sign"):
        find_root(lambda t: t * t + 1.0, -1.0, 1.0)


@pytest.mark.parametrize(("xi", "sigma"), [(0.0, 10.0), (0.3, 5.0), (-0.2, 20.0)])
def test_mle_recovers_parameters(xi: float, sigma: float) -> None:
    rng = np.random.default_rng(3)
    y = stats.genpareto(c=xi, scale=sigma).rvs(size=20_000, random_state=rng)
    fit = fit_gpd(_points(y), Params())
    assert fit.xi == pytest.approx(xi, abs=0.03)
    assert fit.sigma == pytest.approx(sigma, rel=0.05)
    ref_c, _, ref_scale = stats.genpareto.fit(y, floc=0.0)
    assert fit.loglik >= loglik(_points(y), ref_c, ref_scale) - 1e-6


def test_grouped_mle_matches_points() -> None:
    rng = np.random.default_rng(4)
    x = 50.0 + stats.genpareto(c=0.25, scale=10.0).rvs(size=20_000, random_state=rng)
    params = Params(tail_fractions=(0.5,))
    raw = candidates(prepare(x, params), 1e-3, params)[0]
    grouped = candidates(prepare(Histogram.from_samples_ms(x), params), 1e-3, params)[0]
    f_raw, f_grp = fit_gpd(raw, params), fit_gpd(grouped, params)
    assert f_grp.xi == pytest.approx(f_raw.xi, abs=0.05)
    assert f_grp.sigma == pytest.approx(f_raw.sigma, rel=0.1)


def test_anderson_darling_matches_textbook_formula() -> None:
    rng = np.random.default_rng(8)
    y = stats.genpareto(c=0.1, scale=3.0).rvs(size=500, random_state=rng)
    z = np.sort(stats.genpareto(c=0.1, scale=3.0).cdf(y))
    k = z.size
    i = np.arange(1, k + 1)
    textbook = -k - np.mean((2 * i - 1) * (np.log(z) + np.log(1 - z[::-1])))
    assert anderson_darling(_points(np.sort(y)), 0.1, 3.0) == pytest.approx(textbook, rel=1e-6)
    assert anderson_darling(_points(np.sort(y)), 0.1, 30.0) > 10 * textbook


def test_candidates_respect_minimum_exceedances() -> None:
    x = np.arange(1.0, 201.0)
    params = Params(min_exceedances=30)
    cands = candidates(prepare(x, params), 1e-3, params)
    assert [round(c.k) for c in cands] == [40, 30]
    assert cands[0].threshold == 160.0
    assert cands[0].zeta == pytest.approx(0.2)
    assert candidates(prepare(x, params), 0.5 - 1e-9, params) == []


def test_profile_interval_brackets_the_estimate() -> None:
    rng = np.random.default_rng(9)
    x = stats.lognorm(s=0.8, scale=40.0).rvs(size=5000, random_state=rng)
    params = Params()
    ex = candidates(prepare(x, params), 1e-3, params)[0]
    fit = fit_gpd(ex, params)
    x_hat, up1, lo2, up2 = tail_quantile(ex, fit, 1e-3, params)
    assert ex.threshold < lo2 < x_hat < up1 < up2
    r = 1e-3 / ex.zeta
    ll_hat = fit.loglik
    for b, crit in ((up1, 2.705543), (up2, 3.841459), (lo2, 3.841459)):
        assert 2 * (ll_hat - profile_loglik(ex, r, b, params)) == pytest.approx(crit, abs=0.01)


def test_fr08_evt_recommendation_details() -> None:
    rng = np.random.default_rng(10)
    dist = stats.pareto(b=2.5, scale=20.0)
    x = dist.rvs(size=5000, random_state=rng)
    rec = recommend_evt(x, 1e-3, Params())
    assert rec.method == "evt"
    assert rec.details["gof_failed"] == 0.0
    assert 0.2 < rec.details["xi"] < 0.7
    assert rec.uncertainty.lower_ms < float(dist.isf(1e-3)) < rec.uncertainty.upper_ms


def test_evt_gof_failure_takes_largest_bound() -> None:
    # A second mode with few observations cannot be fitted by one GPD.
    rng = np.random.default_rng(3)
    body = rng.normal(50.0, 10.0, 5000).clip(1.0)
    body[:25] = rng.lognormal(math.log(400.0), 0.5, 25)
    params = Params()
    rec = recommend_evt(body, 1e-3, params)
    assert rec.details["gof_failed"] == 1.0
    data = prepare(body, params)
    bounds = []
    for c in candidates(data, 1e-3, params):
        bounds.append(tail_quantile(c, fit_gpd(c, params), 1e-3, params)[1])
    assert rec.ttl_ms == pytest.approx(max(bounds))


def test_evt_insufficient_data() -> None:
    with pytest.raises(InsufficientDataError):
        recommend_evt(np.arange(1.0, 50.0), 1e-3, Params())
    with pytest.raises(InsufficientDataError):
        fit_gpd(_points(np.zeros(40)), Params())


def test_evt_histogram_close_to_raw() -> None:
    rng = np.random.default_rng(12)
    x = stats.lognorm(s=0.8, scale=40.0).rvs(size=5000, random_state=rng)
    raw = recommend_evt(x, 1e-3, Params())
    hist = recommend_evt(Histogram.from_samples_ms(x), 1e-3, Params())
    assert hist.ttl_ms == pytest.approx(raw.ttl_ms, rel=0.1)


def test_evt_weighted_by_half_life() -> None:
    rng = np.random.default_rng(13)
    x = np.concatenate((rng.exponential(10.0, 5000), rng.exponential(40.0, 5000)))
    plain = recommend_evt(x, 1e-3, Params())
    decayed = recommend_evt(x, 1e-3, Params(half_life=500.0))
    assert decayed.n_eff < plain.n_eff
    assert decayed.ttl_ms > plain.ttl_ms * 0.9
