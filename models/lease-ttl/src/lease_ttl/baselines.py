"""Heuristics the model is compared against.

None of them bounds the premature-expiry probability; they show what common
practice costs or risks on the same data.
"""

from __future__ import annotations

import math
from statistics import NormalDist

import numpy as np

from lease_ttl.data import Samples, prepare
from lease_ttl.types import InsufficientDataError, Params, Recommendation, Uncertainty, check_eps


def recommend_fixed(samples: Samples, eps: float, params: Params) -> Recommendation:
    """Fixed multiple of the mean hold time."""
    check_eps(eps)
    data = prepare(samples, params)
    mean, _ = data.mean_std()
    if not math.isfinite(mean):
        raise InsufficientDataError("no samples")
    ttl = params.fixed_multiplier * mean
    return Recommendation(ttl, Uncertainty(ttl), "fixed", data.n_eff, {"mean_ms": mean})


def recommend_rfc6298(samples: Samples, eps: float, params: Params) -> Recommendation:
    """Retransmission-timeout rule of RFC 6298: ``SRTT + max(G, K * RTTVAR)``.

    Raw samples run the RFC recurrence in arrival order. A histogram has no
    order, so the stationary values are used instead: the mean for SRTT and
    the mean absolute deviation for RTTVAR.
    """
    check_eps(eps)
    data = prepare(samples, params)
    if data.total <= 0:
        raise InsufficientDataError("no samples")
    if data.seq is not None:
        seq = data.seq
        srtt = float(seq[0])
        rttvar = srtt / 2.0
        a, b = params.rfc_alpha, params.rfc_beta
        for r in seq[1:]:
            rttvar = (1.0 - b) * rttvar + b * abs(srtt - float(r))
            srtt = (1.0 - a) * srtt + a * float(r)
    else:
        srtt, _ = data.mean_std()
        x = data.representative()
        rttvar = float(np.average(np.abs(x - srtt), weights=data.w))
    ttl = srtt + max(params.clock_granularity_ms, params.rfc_k * rttvar)
    details = {"srtt_ms": srtt, "rttvar_ms": rttvar}
    return Recommendation(ttl, Uncertainty(ttl), "rfc6298", data.n_eff, details)


def recommend_phi(samples: Samples, eps: float, params: Params) -> Recommendation:
    """Phi accrual detector of Hayashibara et al. under a normal model.

    ``phi(t) = -log10(1 - F(t))`` with ``F`` normal; the TTL is the time at
    which phi reaches the threshold, ``-log10(eps)`` unless configured.
    """
    check_eps(eps)
    data = prepare(samples, params)
    mean, std = data.mean_std()
    if not math.isfinite(mean):
        raise InsufficientDataError("no samples")
    std = max(std, params.phi_min_std_ms)
    phi = params.phi_threshold if params.phi_threshold is not None else -math.log10(eps)
    p_later = 10.0**-phi
    ttl = mean + std * NormalDist().inv_cdf(1.0 - p_later)
    details = {"mean_ms": mean, "std_ms": std, "phi": phi}
    return Recommendation(ttl, Uncertainty(ttl), "phi", data.n_eff, details)
