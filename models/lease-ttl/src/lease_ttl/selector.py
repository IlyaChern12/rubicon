"""Method selection and the public ``recommend`` entry point."""

from __future__ import annotations

import math
from collections.abc import Callable, Mapping

from lease_ttl.baselines import recommend_fixed, recommend_phi, recommend_rfc6298
from lease_ttl.data import Samples, prepare
from lease_ttl.empirical import (
    dkw_min_samples,
    quantile_bound,
    recommend_empirical,
    recommend_ewma,
)
from lease_ttl.evt import recommend_evt, recommend_evt_data
from lease_ttl.types import (
    InsufficientDataError,
    Params,
    Recommendation,
    Uncertainty,
    check_eps,
)

Method = Callable[[Samples, float, Params], Recommendation]


def empirical_min_samples(eps: float, params: Params) -> float:
    """Sample size from which the auto selector trusts the empirical quantile.

    The rule of thumb ``evt_factor / eps`` alone is not enough: below the DKW
    size the one-sided bound is infinite, so the larger of the two is used.
    """
    return max(params.evt_factor / eps, dkw_min_samples(eps, params.confidence))


def recommend_auto(samples: Samples, eps: float, params: Params) -> Recommendation:
    """Empirical quantile when there is enough data, POT/GPD tail otherwise.

    With ``params.half_life`` both branches use exponentially decayed
    weights and the effective sample size.
    """
    check_eps(eps)
    data = prepare(samples, params, params.half_life)
    n = data.n_eff
    if n < params.min_samples:
        raise InsufficientDataError(f"{n:.0f} samples, need {params.min_samples}")
    need = empirical_min_samples(eps, params)
    if n >= need:
        rec = quantile_bound(data, eps, params.confidence)
        name = "ewma" if params.half_life is not None else "empirical"
    else:
        rec = recommend_evt_data(data, eps, params)
        name = "evt"
    details = dict(rec.details)
    details["empirical_min_samples"] = need
    return Recommendation(rec.ttl_ms, rec.uncertainty, name, n, details)


METHODS: Mapping[str, Method] = {
    "auto": recommend_auto,
    "empirical": recommend_empirical,
    "ewma": recommend_ewma,
    "evt": recommend_evt,
    "fixed": recommend_fixed,
    "rfc6298": recommend_rfc6298,
    "phi": recommend_phi,
}


def recommend(
    samples: Samples, eps: float, params: Params | None = None, method: str = "auto"
) -> Recommendation:
    """Recommend a lock TTL in whole milliseconds.

    The raw estimate of the chosen method is converted for the watchdog mode,
    clamped to ``[min_ttl_ms, max_ttl_ms]`` and rounded up. When the data is
    too small the configured default TTL is returned with method
    ``insufficient``.
    """
    p = params if params is not None else Params()
    check_eps(eps)
    try:
        fn = METHODS[method]
    except KeyError:
        raise ValueError(f"unknown method {method!r}, expected one of {sorted(METHODS)}") from None
    try:
        rec = fn(samples, eps, p)
    except InsufficientDataError:
        n = prepare(samples, p, p.half_life).n_eff
        return Recommendation(
            float(math.ceil(p.default_ttl_ms)), Uncertainty(math.nan), "insufficient", n, {}
        )
    return finalize(rec, p)


def finalize(rec: Recommendation, params: Params) -> Recommendation:
    """Apply the watchdog conversion, clamping and rounding to a raw estimate."""
    ttl = rec.ttl_ms
    if math.isnan(ttl):
        raise ValueError(f"method {rec.method} returned NaN")
    details = dict(rec.details)
    details["raw_ttl_ms"] = ttl
    if params.mode == "watchdog":
        # Redisson renews the lease every renew_fraction * L, so right before a
        # renewal only (1 - renew_fraction) * L is left to absorb a pause.
        ttl /= 1.0 - params.renew_fraction
    capped = ttl > params.max_ttl_ms
    details["capped"] = 1.0 if capped else 0.0
    ttl = min(max(ttl, params.min_ttl_ms), params.max_ttl_ms)
    return Recommendation(float(math.ceil(ttl)), rec.uncertainty, rec.method, rec.n_eff, details)
