"""Empirical quantile with a Dvoretzky-Kiefer-Wolfowitz confidence margin."""

from __future__ import annotations

import math

from lease_ttl.data import Data, Samples, prepare
from lease_ttl.types import InsufficientDataError, Params, Recommendation, Uncertainty, check_eps


def dkw_margin(n: float, confidence: float, *, two_sided: bool = False) -> float:
    """Massart's DKW margin ``sqrt(ln(c / alpha) / (2 n))``.

    With probability at least ``confidence`` the empirical CDF stays within
    the margin of the true CDF (on one side, or on both with ``two_sided``).
    """
    if n <= 0:
        return math.inf
    alpha = 1.0 - confidence
    c = 2.0 if two_sided else 1.0
    return math.sqrt(math.log(c / alpha) / (2.0 * n))


def dkw_min_samples(eps: float, confidence: float) -> float:
    """Smallest ``n`` for which the one-sided DKW bound of the quantile is finite."""
    return math.log(1.0 / (1.0 - confidence)) / (2.0 * eps * eps)


def quantile_bound(data: Data, eps: float, confidence: float) -> Recommendation:
    """DKW-corrected ``1 - eps`` quantile of prepared data.

    The TTL is the one-sided upper bound: with probability ``confidence``
    the true exceedance probability at that TTL is at most ``eps``. It is
    ``inf`` while the margin exceeds ``eps``.
    """
    if data.total <= 0:
        raise InsufficientDataError("no samples")
    n = data.n_eff
    one = dkw_margin(n, confidence)
    two = dkw_margin(n, confidence, two_sided=True)
    level = 1.0 - eps
    ttl = data.quantile(level + one)
    unc = Uncertainty(
        point_ms=data.quantile(level),
        lower_ms=data.quantile(level - two, upper=False),
        upper_ms=data.quantile(level + two),
        confidence=confidence,
    )
    return Recommendation(ttl, unc, "empirical", n, {"dkw_margin": one})


def recommend_empirical(samples: Samples, eps: float, params: Params) -> Recommendation:
    """Empirical quantile over the newest ``params.window`` samples."""
    check_eps(eps)
    return quantile_bound(prepare(samples, params), eps, params.confidence)


def recommend_ewma(samples: Samples, eps: float, params: Params) -> Recommendation:
    """Exponentially weighted empirical quantile for non-stationary load.

    Raw samples are weighted by ``2**(-age / half_life)`` and the DKW margin
    uses the Kish effective sample size. A single histogram has no order, so
    decay must already be applied by ``merge_decayed``.
    """
    check_eps(eps)
    half_life = params.half_life if params.half_life is not None else params.ewma_half_life
    rec = quantile_bound(prepare(samples, params, half_life), eps, params.confidence)
    return Recommendation(rec.ttl_ms, rec.uncertainty, "ewma", rec.n_eff, rec.details)
