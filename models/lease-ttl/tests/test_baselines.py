from __future__ import annotations

import math
from collections.abc import Callable
from statistics import NormalDist

import numpy as np
import pytest

from lease_ttl.baselines import recommend_fixed, recommend_phi, recommend_rfc6298
from lease_ttl.data import Samples
from lease_ttl.histogram import Histogram
from lease_ttl.types import InsufficientDataError, Params, Recommendation


def test_fixed_multiplier() -> None:
    rec = recommend_fixed([10.0, 20.0, 30.0], 1e-3, Params(fixed_multiplier=2.5))
    assert rec.ttl_ms == pytest.approx(50.0)
    assert rec.details["mean_ms"] == pytest.approx(20.0)


def test_rfc6298_recurrence() -> None:
    # Worked by hand: R1 = 100 -> SRTT 100, RTTVAR 50;
    # R2 = 200 -> RTTVAR 0.75*50 + 0.25*100 = 62.5, SRTT 112.5.
    rec = recommend_rfc6298([100.0, 200.0], 1e-3, Params())
    assert rec.details["srtt_ms"] == pytest.approx(112.5)
    assert rec.details["rttvar_ms"] == pytest.approx(62.5)
    assert rec.ttl_ms == pytest.approx(112.5 + 4 * 62.5)


def test_rfc6298_clock_granularity() -> None:
    rec = recommend_rfc6298([5.0] * 100, 1e-3, Params(clock_granularity_ms=7.0))
    assert rec.ttl_ms == pytest.approx(5.0 + 7.0)


def test_rfc6298_histogram_uses_stationary_values() -> None:
    h = Histogram.from_samples_ms(np.full(10, 1.0))
    rec = recommend_rfc6298(h, 1e-3, Params())
    mid = (0.951 + 1.037) / 2
    assert rec.details["srtt_ms"] == pytest.approx(mid)
    assert rec.details["rttvar_ms"] == pytest.approx(0.0)
    assert rec.ttl_ms == pytest.approx(mid + 1.0)


@pytest.mark.parametrize(("eps", "phi"), [(1e-3, None), (1e-2, 8.0)])
def test_phi_accrual(eps: float, phi: float | None) -> None:
    x = np.array([90.0, 110.0] * 50)
    rec = recommend_phi(x, eps, Params(phi_threshold=phi))
    level = phi if phi is not None else -math.log10(eps)
    z = NormalDist().inv_cdf(1 - 10**-level)
    assert rec.ttl_ms == pytest.approx(100.0 + 10.0 * z)
    assert rec.details["phi"] == pytest.approx(level)


def test_phi_minimum_std() -> None:
    rec = recommend_phi([50.0] * 10, 1e-3, Params(phi_min_std_ms=2.0))
    assert rec.details["std_ms"] == 2.0


@pytest.mark.parametrize("fn", [recommend_fixed, recommend_rfc6298, recommend_phi])
def test_baselines_reject_empty_input(
    fn: Callable[[Samples, float, Params], Recommendation],
) -> None:
    with pytest.raises(InsufficientDataError):
        fn([], 1e-3, Params())
