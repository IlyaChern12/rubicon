"""Common weighted representation of raw samples and histograms."""

from __future__ import annotations

import math
from collections.abc import Sequence
from dataclasses import dataclass

import numpy as np
import numpy.typing as npt

from lease_ttl.histogram import FloatArray, Histogram, decay_weights
from lease_ttl.types import Params

Samples = Histogram | Sequence[float] | npt.NDArray[np.float64]

# Relative slack in cumulative-weight comparisons; the Go port uses the same
# value so that a level landing exactly on a bucket boundary picks the same
# bucket despite rounding in the running sum.
CUM_EPS = 1e-9


@dataclass(frozen=True, slots=True)
class Data:
    """Sorted weighted observations.

    For raw samples ``lo == hi`` holds the values themselves. For histograms
    every non-empty bucket is one row with its bounds. Weights always sum to
    ``n_eff``. ``seq`` keeps raw samples in arrival order for sequential
    estimators such as RFC 6298.
    """

    grouped: bool
    lo: FloatArray
    hi: FloatArray
    w: FloatArray
    n_eff: float
    seq: FloatArray | None = None

    @property
    def total(self) -> float:
        """Sum of weights."""
        return float(self.w.sum())

    def quantile(self, level: float, *, upper: bool = True) -> float:
        """Weighted quantile; for histograms the upper or lower bucket bound.

        Returns ``nan`` for empty data, ``inf`` for ``level >= 1`` and the
        smallest value for ``level <= 0``.
        """
        if self.w.size == 0:
            return math.nan
        if level >= 1.0:
            return math.inf
        bounds = self.hi if upper else self.lo
        if level <= 0.0:
            return float(bounds[0])
        cum = np.cumsum(self.w)
        target = level * cum[-1] - CUM_EPS * cum[-1]
        j = int(np.searchsorted(cum, target, side="left"))
        j = min(j, cum.size - 1)
        return float(bounds[j])

    def representative(self) -> FloatArray:
        """Value per row: the sample, the bucket midpoint or the overflow lower bound."""
        if not self.grouped:
            return self.lo
        mid = (self.lo + self.hi) / 2.0
        return np.where(np.isfinite(self.hi), mid, self.lo)

    def mean_std(self) -> tuple[float, float]:
        """Weighted mean and standard deviation of :meth:`representative`."""
        if self.total <= 0:
            return math.nan, math.nan
        x = self.representative()
        mean = float(np.average(x, weights=self.w))
        var = float(np.average((x - mean) ** 2, weights=self.w))
        return mean, math.sqrt(var)


def prepare(samples: Samples, params: Params, half_life: float | None = None) -> Data:
    """Convert raw samples or a histogram into :class:`Data`.

    ``params.window`` keeps only the newest raw samples. With ``half_life``
    raw samples are weighted by age; histograms carry their own decay through
    :func:`lease_ttl.histogram.merge_decayed`, so ``half_life`` is ignored
    for them.
    """
    if isinstance(samples, Histogram):
        return _from_histogram(samples)
    x = np.asarray(samples, dtype=np.float64)
    if x.ndim != 1:
        raise ValueError("raw samples must be a one-dimensional sequence")
    if not np.all(np.isfinite(x)) or np.any(x < 0):
        raise ValueError("hold times must be finite and non-negative")
    if params.window is not None:
        x = x[-params.window :]
    if half_life is None or x.size == 0:
        w = np.ones_like(x)
        n_eff = float(x.size)
    else:
        w = decay_weights(x.size, half_life)
        s1 = float(w.sum())
        n_eff = s1 * s1 / float(np.dot(w, w))
        w = w * (n_eff / s1)
    order = np.argsort(x, kind="stable")
    xs = x[order]
    return Data(False, xs, xs, w[order], n_eff, x)


def _from_histogram(h: Histogram) -> Data:
    lo, hi = h.layout.bounds_ms()
    c = h.array
    keep = c > 0
    total = float(c.sum())
    if total == 0:
        return Data(True, lo[keep], hi[keep], c[keep], 0.0)
    return Data(True, lo[keep], hi[keep], c[keep] * (h.n_eff / total), h.n_eff)
