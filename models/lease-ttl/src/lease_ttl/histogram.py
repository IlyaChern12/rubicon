"""Logarithmic hold-time histograms in the layout stored by ``hold_histogram``.

Bucket edges are integer microseconds ``e_i = round(min_us * 2**(i / sub_buckets))``
for ``i = 0 .. sub_buckets * octaves``. Bucket 0 is ``[0, e_0)``, bucket ``i``
for ``1 <= i <= sub_buckets * octaves`` is ``[e_{i-1}, e_i)``, and the last
bucket is the overflow ``[e_last, inf)``. Edges are integers so that the Go
port and SQL can reproduce bucket assignment bit for bit.
"""

from __future__ import annotations

import math
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from typing import Any

import numpy as np
import numpy.typing as npt

from lease_ttl.types import as_float, as_int

FloatArray = npt.NDArray[np.float64]
IntArray = npt.NDArray[np.int64]

# Edges must stay exact in a float64, which is how JSON numbers reach Go.
_MAX_EDGE_US = 2**53


@dataclass(frozen=True, slots=True)
class Layout:
    """Geometry of a logarithmic histogram."""

    min_us: int = 100
    sub_buckets: int = 8
    octaves: int = 25

    def __post_init__(self) -> None:
        if self.min_us < 1 or self.sub_buckets < 1 or self.octaves < 1:
            raise ValueError(f"invalid layout {self}")
        if self.min_us * 2**self.octaves > _MAX_EDGE_US:
            raise ValueError(f"layout {self} reaches beyond 2**53 microseconds")
        if np.any(np.diff(self.edges_us()) <= 0):
            raise ValueError("min_us is too small for this many sub_buckets: edges collide")

    @property
    def n_buckets(self) -> int:
        """Total number of buckets including underflow and overflow."""
        return self.sub_buckets * self.octaves + 2

    def edges_us(self) -> IntArray:
        """Finite bucket edges in microseconds, strictly increasing."""
        i = np.arange(self.sub_buckets * self.octaves + 1, dtype=np.float64)
        return np.rint(self.min_us * np.exp2(i / self.sub_buckets)).astype(np.int64)

    def bounds_ms(self) -> tuple[FloatArray, FloatArray]:
        """Lower and upper bound of every bucket in milliseconds."""
        e = self.edges_us().astype(np.float64) / 1000.0
        lo = np.concatenate(([0.0], e))
        hi = np.concatenate((e, [math.inf]))
        return lo, hi

    def index_us(self, values_us: npt.ArrayLike) -> IntArray:
        """Bucket index for each value given in microseconds."""
        v = np.asarray(values_us, dtype=np.float64)
        if np.any(np.isnan(v)) or np.any(v < 0):
            raise ValueError("hold times must be non-negative numbers")
        return np.searchsorted(self.edges_us(), v, side="right").astype(np.int64)

    def to_dict(self) -> dict[str, int]:
        """JSON representation."""
        return {"min_us": self.min_us, "sub_buckets": self.sub_buckets, "octaves": self.octaves}

    @classmethod
    def from_dict(cls, raw: object) -> Layout:
        """Inverse of :meth:`to_dict`."""
        if not isinstance(raw, Mapping):
            raise ValueError(f"layout must be an object, got {raw!r}")
        keys = ("min_us", "sub_buckets", "octaves")
        if set(raw) != set(keys):
            raise ValueError(f"layout must have exactly the keys {list(keys)}, got {sorted(raw)}")
        return cls(*(as_int(f"layout.{k}", raw[k]) for k in keys))


@dataclass(frozen=True, slots=True)
class Histogram:
    """Bucket counts over a :class:`Layout`.

    Counts may be fractional after exponential decay; ``effective_n`` then
    holds the Kish effective sample size that confidence bounds must use.
    """

    layout: Layout
    counts: tuple[float, ...]
    effective_n: float | None = None

    def __post_init__(self) -> None:
        if len(self.counts) != self.layout.n_buckets:
            raise ValueError(
                f"layout {self.layout.to_dict()} has {self.layout.n_buckets} buckets, "
                f"got {len(self.counts)} counts"
            )
        if any(not (c >= 0 and math.isfinite(c)) for c in self.counts):
            raise ValueError("counts must be finite and non-negative")
        if self.effective_n is not None and not (
            self.effective_n >= 0 and math.isfinite(self.effective_n)
        ):
            raise ValueError(f"effective_n must be finite and non-negative, got {self.effective_n}")

    @property
    def array(self) -> FloatArray:
        """Counts as a float array."""
        return np.asarray(self.counts, dtype=np.float64)

    @property
    def total(self) -> float:
        """Sum of all counts."""
        return float(self.array.sum())

    @property
    def n_eff(self) -> float:
        """Sample size to use in confidence bounds."""
        return self.total if self.effective_n is None else self.effective_n

    @classmethod
    def from_samples_ms(cls, samples_ms: npt.ArrayLike, layout: Layout | None = None) -> Histogram:
        """Bucket raw hold times given in milliseconds."""
        lay = layout or Layout()
        idx = lay.index_us(np.asarray(samples_ms, dtype=np.float64) * 1000.0)
        counts = np.bincount(idx, minlength=lay.n_buckets)
        return cls(lay, tuple(float(c) for c in counts))

    def to_dict(self) -> dict[str, Any]:
        """JSON representation; integral counts are written as integers."""
        counts: list[int | float] = [int(c) if float(c).is_integer() else c for c in self.counts]
        out: dict[str, Any] = {"layout": self.layout.to_dict(), "counts": counts}
        if self.effective_n is not None:
            out["effective_n"] = self.effective_n
        return out

    @classmethod
    def from_dict(cls, raw: object) -> Histogram:
        """Inverse of :meth:`to_dict`."""
        if not isinstance(raw, Mapping):
            raise ValueError(f"histogram must be an object, got {type(raw).__name__}")
        if "layout" not in raw or "counts" not in raw:
            raise ValueError("histogram needs layout and counts")
        unknown = set(raw) - {"layout", "counts", "effective_n"}
        if unknown:
            raise ValueError(f"unknown histogram fields: {sorted(unknown)}")
        counts = raw["counts"]
        if not isinstance(counts, list):
            raise ValueError("histogram counts must be a list")
        eff = raw.get("effective_n")
        return cls(
            Layout.from_dict(raw["layout"]),
            tuple(as_float("counts", c) for c in counts),
            None if eff is None else as_float("effective_n", eff),
        )


def decay_weights(n: int, half_life: float) -> FloatArray:
    """Weights ``2**(-age / half_life)`` for ``n`` items, oldest first."""
    ages = np.arange(n - 1, -1, -1, dtype=np.float64)
    return np.exp2(-ages / half_life)


def merge_decayed(histograms: Sequence[Histogram], half_life: float) -> Histogram:
    """Combine per-interval histograms, oldest first, with exponential decay.

    The interval ``j`` steps before the newest one gets weight
    ``2**(-j / half_life)``. Weights are rescaled so that the counts sum to
    the Kish effective sample size, which keeps quantiles unchanged and makes
    count-based bounds (DKW, likelihood ratio) use the right ``n``.
    """
    if not histograms:
        raise ValueError("no histograms to merge")
    if not (half_life > 0 and math.isfinite(half_life)):
        raise ValueError(f"half_life must be positive and finite, got {half_life}")
    layout = histograms[0].layout
    if any(h.layout != layout for h in histograms):
        raise ValueError("histograms have different layouts")
    w = decay_weights(len(histograms), half_life)
    mat = np.vstack([h.array for h in histograms])
    sizes = mat.sum(axis=1)
    sum_w = float(np.dot(w, sizes))
    if sum_w == 0:
        return Histogram(layout, (0.0,) * layout.n_buckets, 0.0)
    n_eff = sum_w * sum_w / float(np.dot(w * w, sizes))
    merged = (w @ mat) * (n_eff / sum_w)
    return Histogram(layout, tuple(float(c) for c in merged), n_eff)
