"""Parameters and result types shared by all TTL estimation methods."""

from __future__ import annotations

import dataclasses
import math
from collections.abc import Mapping
from dataclasses import dataclass, field
from typing import Any, Literal

Mode = Literal["lease", "watchdog"]


class InsufficientDataError(ValueError):
    """The sample is too small for the requested estimate."""


def as_float(name: str, value: object) -> float:
    """Decoded JSON number as a float; booleans and other types are rejected."""
    if isinstance(value, bool) or not isinstance(value, int | float):
        raise ValueError(f"{name} must be a number, got {value!r}")
    return float(value)


def as_int(name: str, value: object) -> int:
    """Decoded JSON number with an integral value as an int."""
    x = as_float(name, value)
    if not x.is_integer():
        raise ValueError(f"{name} must be an integer, got {value!r}")
    return int(x)


_INT_FIELDS = frozenset({"window", "min_samples", "min_exceedances"})
_POSITIVE_FIELDS = (
    "evt_factor",
    "ad_critical",
    "default_ttl_ms",
    "fixed_multiplier",
    "rfc_k",
    "phi_min_std_ms",
)


@dataclass(frozen=True, slots=True)
class Params:
    """Tuning knobs of the model.

    Durations are in milliseconds. ``window`` and ``half_life`` count samples
    for raw input and intervals for a series of histograms.
    """

    confidence: float = 0.95
    window: int | None = None
    half_life: float | None = None
    ewma_half_life: float = 1000.0

    evt_factor: float = 10.0
    min_samples: int = 100
    min_exceedances: int = 30
    tail_fractions: tuple[float, ...] = (0.2, 0.15, 0.1, 0.07, 0.05, 0.03, 0.02, 0.01)
    ad_critical: float = 1.0
    xi_min: float = -0.5
    xi_max: float = 1.5

    min_ttl_ms: float = 10.0
    max_ttl_ms: float = 600_000.0
    default_ttl_ms: float = 30_000.0

    fixed_multiplier: float = 3.0
    rfc_alpha: float = 0.125
    rfc_beta: float = 0.25
    rfc_k: float = 4.0
    clock_granularity_ms: float = 1.0
    phi_threshold: float | None = None
    phi_min_std_ms: float = 1.0

    mode: Mode = "lease"
    renew_fraction: float = 1.0 / 3.0

    def __post_init__(self) -> None:
        for f in dataclasses.fields(self):
            v = getattr(self, f.name)
            if isinstance(v, float) and not math.isfinite(v):
                raise ValueError(f"{f.name} must be finite, got {v}")
        for name in ("half_life", "ewma_half_life", "phi_threshold", *_POSITIVE_FIELDS):
            v = getattr(self, name)
            if v is not None and not v > 0:
                raise ValueError(f"{name} must be positive, got {v}")
        checks = (
            (0.5 < self.confidence < 1.0, "confidence must be in (0.5, 1)"),
            (self.window is None or self.window >= 1, "window must be positive"),
            (self.min_samples >= 1, "min_samples must be positive"),
            (self.min_exceedances >= 1, "min_exceedances must be positive"),
            (
                bool(self.tail_fractions) and all(0 < f < 1 for f in self.tail_fractions),
                "tail_fractions must be non-empty and lie in (0, 1)",
            ),
            (self.xi_min < 0 < self.xi_max, "xi range must contain zero"),
            (0 < self.min_ttl_ms <= self.max_ttl_ms, "expected 0 < min_ttl_ms <= max_ttl_ms"),
            (0 < self.rfc_alpha <= 1, "rfc_alpha must be in (0, 1]"),
            (0 < self.rfc_beta <= 1, "rfc_beta must be in (0, 1]"),
            (self.clock_granularity_ms >= 0, "clock_granularity_ms must be non-negative"),
            (self.mode in ("lease", "watchdog"), f"unknown mode {self.mode!r}"),
            (0 < self.renew_fraction < 1, "renew_fraction must be in (0, 1)"),
        )
        for ok, message in checks:
            if not ok:
                raise ValueError(message)

    def to_dict(self) -> dict[str, Any]:
        """JSON-friendly representation."""
        out = dataclasses.asdict(self)
        out["tail_fractions"] = list(self.tail_fractions)
        return out

    @classmethod
    def from_dict(cls, raw: Mapping[str, object]) -> Params:
        """Build parameters from decoded JSON, rejecting unknown keys and wrong types."""
        known = {f.name for f in dataclasses.fields(cls)}
        unknown = set(raw) - known
        if unknown:
            raise ValueError(f"unknown parameters: {sorted(unknown)}")
        kw: dict[str, Any] = {}
        for name, v in raw.items():
            if name == "mode":
                kw[name] = v
            elif name == "tail_fractions":
                if not isinstance(v, list):
                    raise ValueError(f"tail_fractions must be a list, got {v!r}")
                kw[name] = tuple(as_float(name, x) for x in v)
            elif v is None and name in ("window", "half_life", "phi_threshold"):
                kw[name] = None
            elif name in _INT_FIELDS:
                kw[name] = as_int(name, v)
            else:
                kw[name] = as_float(name, v)
        return cls(**kw)


@dataclass(frozen=True, slots=True)
class Uncertainty:
    """Point estimate of the ``1 - eps`` quantile and its confidence interval.

    Bounds are ``nan`` when the method does not provide them and ``inf`` when
    the data cannot bound the quantile from above.
    """

    point_ms: float
    lower_ms: float = math.nan
    upper_ms: float = math.nan
    confidence: float = math.nan


@dataclass(frozen=True, slots=True)
class Recommendation:
    """Recommended TTL together with the estimate it was derived from."""

    ttl_ms: float
    uncertainty: Uncertainty
    method: str
    n_eff: float
    details: Mapping[str, float] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        """JSON-friendly representation; non-finite floats become strings."""
        u = self.uncertainty
        return {
            "ttl_ms": _num(self.ttl_ms),
            "method": self.method,
            "n_eff": _num(self.n_eff),
            "point_ms": _num(u.point_ms),
            "lower_ms": _num(u.lower_ms),
            "upper_ms": _num(u.upper_ms),
            "confidence": _num(u.confidence),
            "details": {k: _num(v) for k, v in sorted(self.details.items())},
        }


def _num(x: float) -> float | str:
    # Strict JSON has no NaN or Infinity; the Go port parses these strings.
    if math.isfinite(x):
        return x
    if math.isnan(x):
        return "NaN"
    return "Infinity" if x > 0 else "-Infinity"


def check_eps(eps: float) -> None:
    """Reject target probabilities outside ``(0, 0.5)``."""
    if not 0.0 < eps < 0.5:
        raise ValueError(f"eps must be in (0, 0.5), got {eps}")
