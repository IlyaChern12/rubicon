from __future__ import annotations

import math

import pytest

from lease_ttl.types import Params, Recommendation, Uncertainty, check_eps


def test_params_roundtrip() -> None:
    p = Params(half_life=3.0, tail_fractions=(0.1, 0.05), mode="watchdog", window=500)
    assert Params.from_dict(p.to_dict()) == p
    assert Params.from_dict({"min_samples": 200.0}).min_samples == 200


@pytest.mark.parametrize(
    "kw",
    [
        {"confidence": 0.3},
        {"confidence": math.nan},
        {"window": 0},
        {"half_life": -1.0},
        {"half_life": math.inf},
        {"phi_threshold": 0.0},
        {"evt_factor": 0.0},
        {"min_samples": 0},
        {"tail_fractions": []},
        {"tail_fractions": [0.1, 1.0]},
        {"xi_min": 0.1},
        {"min_ttl_ms": 0.0},
        {"min_ttl_ms": 10.0, "max_ttl_ms": 5.0},
        {"max_ttl_ms": math.inf},
        {"rfc_alpha": 0.0},
        {"clock_granularity_ms": -1.0},
        {"mode": "other"},
        {"renew_fraction": 1.0},
    ],
)
def test_params_validation(kw: dict[str, object]) -> None:
    with pytest.raises(ValueError):  # noqa: PT011 - each case has its own message
        Params.from_dict(kw)


@pytest.mark.parametrize(
    ("raw", "message"),
    [
        ({"bogus": 1}, "unknown parameters"),
        ({"confidence": "0.9"}, "number"),
        ({"confidence": True}, "number"),
        ({"window": 2.5}, "integer"),
        ({"tail_fractions": 0.1}, "list"),
        ({"tail_fractions": [0.1, "x"]}, "number"),
    ],
)
def test_params_from_dict_rejects_wrong_types(raw: dict[str, object], message: str) -> None:
    with pytest.raises(ValueError, match=message):
        Params.from_dict(raw)


@pytest.mark.parametrize("eps", [0.0, 0.5, -1e-3, math.nan])
def test_check_eps(eps: float) -> None:
    with pytest.raises(ValueError, match="eps"):
        check_eps(eps)


def test_recommendation_to_dict_encodes_non_finite() -> None:
    rec = Recommendation(5.0, Uncertainty(1.0, math.nan, math.inf, 0.95), "evt", 10.0, {"a": 1.0})
    d = rec.to_dict()
    assert d["lower_ms"] == "NaN"
    assert d["upper_ms"] == "Infinity"
    assert d["details"] == {"a": 1.0}
