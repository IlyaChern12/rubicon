"""Peaks-over-threshold tail model with the generalized Pareto distribution.

By the Pickands-Balkema-de Haan theorem the excesses ``Y = H - u`` over a
high threshold ``u`` are approximately GPD(xi, sigma). With the threshold
exceedance probability ``zeta = P(H > u)`` the ``1 - eps`` quantile is

    x_eps = u + sigma / xi * ((eps / zeta) ** -xi - 1).

Raw samples use the ordinary likelihood, histograms the interval-censored
one, so bucketing does not bias the fit. Every optimisation is a bounded
grid search followed by golden-section refinement: the procedure is
deterministic and the Go port reproduces it without a numerical library.
"""

from __future__ import annotations

import math
from collections.abc import Callable
from dataclasses import dataclass
from statistics import NormalDist
from typing import NamedTuple

import numpy as np

from lease_ttl.data import CUM_EPS, Data, Samples, prepare
from lease_ttl.histogram import FloatArray
from lease_ttl.types import (
    InsufficientDataError,
    Params,
    Recommendation,
    Uncertainty,
    check_eps,
)

_XI_ZERO = 1e-8
_GRID = 21
_GOLDEN_ITERS = 40
_ROOT_ITERS = 60
_ROOT_RTOL = 1e-6
_INV_PHI = (math.sqrt(5.0) - 1.0) / 2.0
# An upper bound beyond this many milliseconds (about 30 years) is reported as inf.
_UNBOUNDED_MS = 1e12


@dataclass(frozen=True, slots=True)
class Exceedances:
    """Excesses over a threshold, as points or as censored cells."""

    grouped: bool
    a: FloatArray  # excess, or lower cell bound minus threshold
    b: FloatArray  # equal to ``a`` for points, upper cell bound otherwise
    w: FloatArray
    threshold: float
    zeta: float

    @property
    def k(self) -> float:
        """Weighted number of exceedances."""
        return float(self.w.sum())


@dataclass(frozen=True, slots=True)
class GPDFit:
    """Maximum likelihood fit of a GPD to exceedances."""

    xi: float
    sigma: float
    loglik: float
    ad: float


def _scaled_log1p(xi: float, t: FloatArray) -> FloatArray:
    """``log1p(xi * t) / xi`` with its limit ``t`` at ``xi == 0``."""
    if abs(xi) < _XI_ZERO:
        return t * (1.0 - 0.5 * xi * t)
    with np.errstate(invalid="ignore", divide="ignore"):
        return np.log1p(xi * t) / xi


def gpd_logsf(y: FloatArray, xi: float, sigma: float) -> FloatArray:
    """Log survival function; ``-inf`` beyond the support."""
    t = y / sigma
    with np.errstate(invalid="ignore", over="ignore"):
        out = -_scaled_log1p(xi, t)
    if xi < 0:
        out = np.where(1.0 + xi * t > 0, out, -np.inf)
    return np.where(np.isinf(y), -np.inf, out)


def gpd_cdf(y: FloatArray, xi: float, sigma: float) -> FloatArray:
    """Cumulative distribution function."""
    return -np.expm1(gpd_logsf(y, xi, sigma))


def gpd_quantile(xi: float, sigma: float, r: float) -> float:
    """Excess ``y`` with ``P(Y > y) = r``."""
    lr = -math.log(r)
    if abs(xi) < _XI_ZERO:
        return sigma * lr
    return sigma * math.expm1(xi * lr) / xi


def loglik(ex: Exceedances, xi: float, sigma: float) -> float:
    """Log-likelihood of the GPD for points or censored cells."""
    if not sigma > 0:
        return -math.inf
    if ex.grouped:
        ls_a = gpd_logsf(ex.a, xi, sigma)
        ls_b = gpd_logsf(ex.b, xi, sigma)
        with np.errstate(invalid="ignore", divide="ignore"):
            cell = ls_a + np.log1p(-np.exp(ls_b - ls_a))
        val = float(np.dot(ex.w, cell))
        return val if math.isfinite(val) else -math.inf
    t = ex.a / sigma
    if xi < 0 and np.any(1.0 + xi * t <= 0):
        return -math.inf
    val = -ex.k * math.log(sigma) - (1.0 + xi) * float(np.dot(ex.w, _scaled_log1p(xi, t)))
    return val if math.isfinite(val) else -math.inf


def golden_max(f: Callable[[float], float], a: float, b: float) -> tuple[float, float]:
    """Maximise ``f`` on ``[a, b]`` with a fixed number of golden-section steps."""
    c = b - _INV_PHI * (b - a)
    d = a + _INV_PHI * (b - a)
    fc, fd = f(c), f(d)
    for _ in range(_GOLDEN_ITERS):
        if fc >= fd:
            b, d, fd = d, c, fc
            c = b - _INV_PHI * (b - a)
            fc = f(c)
        else:
            a, c, fc = c, d, fd
            d = a + _INV_PHI * (b - a)
            fd = f(d)
    return (c, fc) if fc >= fd else (d, fd)


def grid_golden_max(f: Callable[[float], float], grid: FloatArray) -> tuple[float, float]:
    """Best grid point refined by golden section between its neighbours."""
    vals = np.array([f(float(g)) for g in grid])
    vals = np.where(np.isnan(vals), -np.inf, vals)
    i = int(np.argmax(vals))
    if not np.isfinite(vals[i]):
        return float(grid[i]), -math.inf
    a = float(grid[max(i - 1, 0)])
    b = float(grid[min(i + 1, grid.size - 1)])
    x, fx = golden_max(f, a, b)
    if fx >= vals[i]:
        return x, fx
    return float(grid[i]), float(vals[i])


def find_root(g: Callable[[float], float], a: float, b: float) -> float:
    """Root of ``g`` in a sign-changing bracket by the Illinois method."""
    ga, gb = g(a), g(b)
    if ga == 0:
        return a
    if gb == 0:
        return b
    if (ga > 0) == (gb > 0):
        raise ValueError("bracket does not change sign")
    side = 0
    c = a
    for _ in range(_ROOT_ITERS):
        c = (a * gb - b * ga) / (gb - ga)
        gc = g(c)
        if gc == 0 or abs(b - a) <= _ROOT_RTOL * max(abs(a), abs(b)):
            break
        if (gc > 0) == (gb > 0):
            b, gb = c, gc
            if side == -1:
                ga /= 2.0
            side = -1
        else:
            a, ga = c, gc
            if side == 1:
                gb /= 2.0
            side = 1
    return c


def candidates(data: Data, eps: float, params: Params) -> list[Exceedances]:
    """Exceedance sets for the configured tail fractions, lowest threshold first."""
    total = data.total
    if total <= 0:
        return []
    rev = np.cumsum(data.w[::-1])
    out: list[Exceedances] = []
    seen: set[float] = set()
    n = data.w.size
    for frac in sorted(params.tail_fractions, reverse=True):
        m = int(np.searchsorted(rev, frac * total - CUM_EPS * total, side="left")) + 1
        if m >= n:
            continue
        start = n - m
        if data.grouped:
            # Cells above the threshold are whole buckets, so u is a bucket edge.
            u = float(data.lo[start])
            a = data.lo[start:] - u
            b = data.hi[start:] - u
        else:
            # The threshold is the largest point that is not an exceedance.
            u = float(data.lo[start - 1])
            a = data.lo[start:] - u
            b = a
        if u <= 0 or u in seen:
            continue
        w = data.w[start:]
        k = float(w.sum())
        zeta = k / total
        if k < params.min_exceedances or not zeta > eps:
            continue
        seen.add(u)
        out.append(Exceedances(data.grouped, a, b, w, u, zeta))
    return out


def _xi_grid(params: Params) -> FloatArray:
    return np.linspace(params.xi_min, params.xi_max, _GRID)


def fit_gpd(ex: Exceedances, params: Params) -> GPDFit:
    """Maximum likelihood fit with ``xi`` restricted to ``[xi_min, xi_max]``."""
    xi, sigma, ll = _fit_grouped(ex, params) if ex.grouped else _fit_points(ex, params)
    return GPDFit(xi, sigma, ll, anderson_darling(ex, xi, sigma))


def _fit_points(ex: Exceedances, params: Params) -> tuple[float, float, float]:
    # Profile over theta = xi / sigma: for fixed theta the likelihood is
    # maximised by xi(theta) = mean log(1 + theta * y), which is increasing
    # in theta, so the xi bounds become theta bounds found by bisection.
    y, w, k = ex.a, ex.w, ex.k
    ymax = float(y.max())
    ymean = float(np.dot(w, y)) / k
    if ymax <= 0 or ymean <= 0:
        raise InsufficientDataError("exceedances are degenerate")

    def xi_of(theta: float) -> float:
        if abs(theta) * ymax < 1e-12:
            return theta * ymean
        return float(np.dot(w, np.log1p(theta * y))) / k

    def theta_for(target: float) -> float:
        lo, hi = (-1.0 / ymax * (1 - 1e-12), 0.0) if target < 0 else (0.0, 1.0 / ymean)
        if target > 0:
            while xi_of(hi) < target:
                hi *= 4.0
        for _ in range(200):
            mid = 0.5 * (lo + hi)
            if xi_of(mid) < target:
                lo = mid
            else:
                hi = mid
        return 0.5 * (lo + hi)

    def prof(theta: float) -> float:
        if abs(theta) * ymax < 1e-12:
            return -k * (math.log(ymean) + 1.0)
        xi = xi_of(theta)
        s = xi / theta
        if not s > 0:
            return -math.inf
        return -k * (math.log(s) + xi + 1.0)

    t_lo, t_hi = theta_for(params.xi_min), theta_for(params.xi_max)
    grid = np.concatenate(
        (np.linspace(t_lo, 0.0, _GRID // 2, endpoint=False), np.geomspace(t_hi * 1e-6, t_hi, _GRID))
    )
    theta, _ = grid_golden_max(prof, grid)
    if abs(theta) * ymax < 1e-12:
        xi, sigma = 0.0, ymean
    else:
        xi = xi_of(theta)
        sigma = xi / theta
    return xi, sigma, loglik(ex, xi, sigma)


def _fit_grouped(ex: Exceedances, params: Params) -> tuple[float, float, float]:
    mid = np.where(np.isfinite(ex.b), 0.5 * (ex.a + ex.b), ex.a)
    scale = float(np.dot(ex.w, mid)) / ex.k
    if not scale > 0:
        raise InsufficientDataError("exceedances are degenerate")
    amax = float(ex.a.max())

    def best_sigma(xi: float) -> tuple[float, float]:
        lo = math.log(scale) - 6.0
        if xi < 0 and amax > 0:
            lo = max(lo, math.log(-xi * amax) + 1e-9)
        hi = max(math.log(scale) + 4.0, lo + 1.0)
        ls, ll = grid_golden_max(lambda s: loglik(ex, xi, math.exp(s)), np.linspace(lo, hi, _GRID))
        return math.exp(ls), ll

    xi, ll = grid_golden_max(lambda x: best_sigma(x)[1], _xi_grid(params))
    sigma, ll = best_sigma(xi)
    return xi, sigma, ll


def anderson_darling(ex: Exceedances, xi: float, sigma: float) -> float:
    """Anderson-Darling statistic of the fitted GPD.

    Points use the exact integral of the weighted empirical CDF, which equals
    the textbook formula for unit weights. Cells use the grouped form of
    Choulakian, Lockhart and Stephens.
    """
    k = ex.k
    if ex.grouped:
        h = gpd_cdf(ex.b, xi, sigma)
        s = np.cumsum(ex.w) / k
        p = np.diff(np.concatenate(([0.0], h)))
        h_, s_, p_ = h[:-1], s[:-1], p[:-1]
        ok = (h_ > 0) & (h_ < 1)
        return float(k * np.sum((s_[ok] - h_[ok]) ** 2 * p_[ok] / (h_[ok] * (1 - h_[ok]))))
    z = np.clip(gpd_cdf(ex.a, xi, sigma), 1e-15, 1 - 1e-15)
    left = np.concatenate(([0.0], z))
    right = np.concatenate((z, [1.0]))
    c = np.concatenate(([0.0], np.cumsum(ex.w) / k))
    c = np.clip(c, 0.0, 1.0)
    with np.errstate(divide="ignore", invalid="ignore"):
        t1 = np.where(c > 0, c * c * np.log(right / left), 0.0)
        t2 = np.where(c < 1, (1 - c) ** 2 * np.log((1 - right) / (1 - left)), 0.0)
    return float(k * np.sum(-(right - left) + t1 - t2))


def select_threshold(
    cands: list[Exceedances], params: Params
) -> tuple[list[tuple[Exceedances, GPDFit]], bool]:
    """Lowest threshold whose fit passes the Anderson-Darling check.

    Returns ``([(exceedances, fit)], True)`` for the accepted candidate, or
    every candidate with ``False`` when none fits.
    """
    if not cands:
        raise InsufficientDataError("not enough exceedances for a tail fit")
    fits: list[tuple[Exceedances, GPDFit]] = []
    for c in cands:
        f = fit_gpd(c, params)
        if f.ad <= params.ad_critical:
            return [(c, f)], True
        fits.append((c, f))
    return fits, False


def profile_loglik(ex: Exceedances, r: float, x: float, params: Params) -> float:
    """Likelihood maximised over ``xi`` with the quantile pinned at ``x``."""
    d = x - ex.threshold
    if not d > 0:
        return -math.inf
    lr = -math.log(r)

    def ll(xi: float) -> float:
        sigma = d / lr if abs(xi) < _XI_ZERO else xi * d / math.expm1(xi * lr)
        return loglik(ex, xi, sigma)

    return grid_golden_max(ll, _xi_grid(params))[1]


def _bound(
    ex: Exceedances,
    r: float,
    params: Params,
    *,
    x_hat: float,
    ll_hat: float,
    crit: float,
    up: bool,
) -> float:
    u = ex.threshold

    def g(x: float) -> float:
        return 2.0 * (ll_hat - profile_loglik(ex, r, x, params)) - crit

    # Bracket the root by doubling (or halving) the distance to the threshold.
    span = x_hat - u
    inner = x_hat
    for step in range(1, 60):
        outer = u + span * (2.0**step if up else 2.0**-step)
        if up and outer > _UNBOUNDED_MS:
            return math.inf
        if g(outer) > 0:
            return find_root(g, inner, outer)
        inner = outer
    return math.inf if up else u


class TailQuantile(NamedTuple):
    """Quantile estimate with its profile-likelihood bounds."""

    point: float
    upper: float
    lower_two: float
    upper_two: float


def tail_quantile(ex: Exceedances, fit: GPDFit, eps: float, params: Params) -> TailQuantile:
    """Point quantile, one-sided upper bound and two-sided interval."""
    r = eps / ex.zeta
    x_hat = ex.threshold + gpd_quantile(fit.xi, fit.sigma, r)
    # The profile search may beat the fit slightly; the deviance must not go negative.
    ll_hat = max(fit.loglik, profile_loglik(ex, r, x_hat, params))
    alpha = 1.0 - params.confidence
    # A one-sided bound at level 1 - alpha is one end of a two-sided 1 - 2 alpha interval.
    one = _chi2_1(1.0 - 2.0 * alpha)
    two = _chi2_1(params.confidence)
    upper_one = _bound(ex, r, params, x_hat=x_hat, ll_hat=ll_hat, crit=one, up=True)
    upper_two = _bound(ex, r, params, x_hat=x_hat, ll_hat=ll_hat, crit=two, up=True)
    lower_two = _bound(ex, r, params, x_hat=x_hat, ll_hat=ll_hat, crit=two, up=False)
    return TailQuantile(x_hat, upper_one, lower_two, upper_two)


def _chi2_1(level: float) -> float:
    # chi2_1 is the square of a standard normal, so no special function is needed.
    z = NormalDist().inv_cdf(0.5 + 0.5 * level)
    return z * z


def recommend_evt_data(data: Data, eps: float, params: Params) -> Recommendation:
    """POT recommendation for prepared data.

    When no threshold passes the goodness-of-fit check the tail is not GPD
    at any available level (typically a second mode such as rare GC pauses
    with few observations). The largest upper bound over all candidates is
    taken then, since underestimating the tail is the costly mistake.
    """
    fits, accepted = select_threshold(candidates(data, eps, params), params)
    scored = [(ex, fit, tail_quantile(ex, fit, eps, params)) for ex, fit in fits]
    ex, fit, q = max(scored, key=lambda t: t[2].upper)
    unc = Uncertainty(q.point, q.lower_two, q.upper_two, params.confidence)
    details = {
        "xi": fit.xi,
        "sigma_ms": fit.sigma,
        "threshold_ms": ex.threshold,
        "zeta": ex.zeta,
        "exceedances": ex.k,
        "anderson_darling": fit.ad,
        "gof_failed": 0.0 if accepted else 1.0,
    }
    return Recommendation(q.upper, unc, "evt", data.n_eff, details)


def recommend_evt(samples: Samples, eps: float, params: Params) -> Recommendation:
    """POT/GPD tail estimate of the ``1 - eps`` quantile.

    The TTL is the one-sided profile-likelihood upper bound at
    ``params.confidence``; the threshold exceedance rate is treated as known.
    """
    check_eps(eps)
    return recommend_evt_data(prepare(samples, params, params.half_life), eps, params)
