"""Synthetic workloads with a known exceedance probability and the NFR-05 check.

Each trial draws a training sample, asks a method for a TTL and computes the
true probability ``p`` that a hold outlives it. The number of premature
expiries among ``tests_per_trial`` future holds is then ``Binomial(m, p)``,
which is exactly what replaying that many holds would give, without drawing
them. Totals over all trials yield the observed rate and its Wilson interval.
"""

from __future__ import annotations

import math
from collections.abc import Callable, Sequence
from dataclasses import dataclass, field
from typing import Any

import numpy as np
from scipy import optimize, stats

from lease_ttl.histogram import FloatArray, Histogram, merge_decayed
from lease_ttl.selector import recommend
from lease_ttl.types import Params

Sampler = Callable[[np.random.Generator, int], FloatArray]
Survival = Callable[[float], float]

# A frozen scipy distribution; its stub type is private and heavily overloaded.
Dist = Any

_Z95 = 1.959963984540054


def wilson_interval(k: int, n: int, z: float = _Z95) -> tuple[float, float]:
    """Wilson score interval for a binomial proportion."""
    if n <= 0:
        return 0.0, 1.0
    p = k / n
    z2 = z * z
    den = 1.0 + z2 / n
    centre = (p + z2 / (2 * n)) / den
    half = z / den * math.sqrt(p * (1 - p) / n + z2 / (4 * n * n))
    return max(0.0, centre - half), min(1.0, centre + half)


@dataclass(frozen=True)
class Scenario:
    """A workload: how training samples are drawn and the true tail after them."""

    name: str
    sample: Sampler
    survival: Survival
    params: Params = field(default_factory=Params)

    def violation(self, ttl_ms: float) -> float:
        """True probability that the lock expires before the holder is done."""
        if self.params.mode == "lease":
            return self.survival(ttl_ms)
        # A pause starts at a uniform phase of the renewal period, so it must
        # outlast what is left of the lease: L - U * r * L with U ~ U(0, 1).
        r = self.params.renew_fraction
        grid = np.linspace((1.0 - r) * ttl_ms, ttl_ms, 257)
        vals = np.array([self.survival(float(t)) for t in grid])
        return float(np.trapezoid(vals, grid) / (r * ttl_ms))

    def true_ttl(self, eps: float) -> float:
        """Smallest TTL with violation probability ``eps``."""
        hi = 1.0
        while self.violation(hi) > eps:
            hi *= 2.0
        return float(optimize.brentq(lambda t: self.violation(t) - eps, hi / 2.0, hi, xtol=1e-6))


def _frozen(dist: Dist) -> Survival:
    return lambda t: float(dist.sf(t))


def _mixture(p: float, base: Dist, extra: Dist) -> tuple[Sampler, Survival]:
    def sample(rng: np.random.Generator, n: int) -> FloatArray:
        x = np.asarray(base.rvs(size=n, random_state=rng), dtype=np.float64)
        mask = rng.random(n) < p
        x[mask] = np.asarray(extra.rvs(size=int(mask.sum()), random_state=rng), dtype=np.float64)
        return x

    def sf(t: float) -> float:
        return float((1 - p) * base.sf(t) + p * extra.sf(t))

    return sample, sf


def sampler(dist: Dist) -> Sampler:
    """Sampler drawing from a frozen scipy distribution."""
    return lambda rng, n: np.asarray(dist.rvs(size=n, random_state=rng), dtype=np.float64)


def scenarios(n: int) -> list[Scenario]:
    """Workloads used in tests, vectors and the report.

    ``n`` is the training size the regime-shift half-life is tuned for.
    """
    expon = stats.expon(scale=50.0)
    lognorm = stats.lognorm(s=0.8, scale=40.0)
    pareto = stats.pareto(b=2.5, scale=20.0)
    work = stats.truncnorm(a=-5.0, b=np.inf, loc=50.0, scale=10.0)
    gc = stats.lognorm(s=0.5, scale=400.0)
    gc_sample, gc_sf = _mixture(0.005, work, gc)

    before = stats.lognorm(s=0.5, scale=40.0)
    after = stats.lognorm(s=0.6, scale=80.0)
    new_share = 0.375
    n_new = max(1, round(n * new_share))

    def shift_sample(rng: np.random.Generator, size: int) -> FloatArray:
        k = max(1, round(size * new_share))
        old = np.asarray(before.rvs(size=size - k, random_state=rng), dtype=np.float64)
        new = np.asarray(after.rvs(size=k, random_state=rng), dtype=np.float64)
        return np.concatenate((old, new))

    pause = stats.lognorm(s=0.6, scale=5.0)
    long_pause = stats.lognorm(s=0.5, scale=300.0)
    wd_sample, wd_sf = _mixture(0.01, pause, long_pause)

    return [
        Scenario("exponential", sampler(expon), _frozen(expon)),
        Scenario("lognormal", sampler(lognorm), _frozen(lognorm)),
        Scenario("pareto", sampler(pareto), _frozen(pareto)),
        Scenario("gc_mixture", gc_sample, gc_sf),
        Scenario(
            "regime_shift",
            shift_sample,
            _frozen(after),
            # Four half-lives since the shift: the old regime keeps 1/16 of the weight.
            Params(half_life=n_new / 4.0),
        ),
        Scenario("watchdog", wd_sample, wd_sf, Params(mode="watchdog")),
    ]


def scenario(name: str, n: int) -> Scenario:
    """Scenario by name, see :func:`scenarios`."""
    for s in scenarios(n):
        if s.name == name:
            return s
    raise ValueError(f"unknown scenario {name!r}")


@dataclass(frozen=True)
class MethodResult:
    """Aggregated outcome of one method on one scenario."""

    scenario: str
    method: str
    eps: float
    n: int
    trials: int
    tests: int
    exceedances: int
    mean_violation: float
    share_above_eps: float
    mean_ttl_ms: float
    true_ttl_ms: float
    branches: dict[str, int]

    @property
    def rate(self) -> float:
        """Observed share of premature expiries."""
        return self.exceedances / self.tests

    @property
    def wilson(self) -> tuple[float, float]:
        """95 % Wilson interval of :attr:`rate`."""
        return wilson_interval(self.exceedances, self.tests)

    @property
    def meets_target(self) -> bool:
        """NFR-05: the interval does not lie entirely above ``eps``."""
        return self.wilson[0] <= self.eps

    @property
    def ttl_ratio(self) -> float:
        """Mean TTL relative to the smallest TTL that meets ``eps``."""
        return self.mean_ttl_ms / self.true_ttl_ms


HISTOGRAM_INTERVALS = 20


def to_histogram(x: FloatArray, params: Params) -> Histogram:
    """Bucket a sample the way the gateway stores it.

    With a half-life the stream is cut into equal intervals, one histogram
    each, and merged with decay, since a single histogram has no order.
    """
    if params.half_life is None:
        return Histogram.from_samples_ms(x)
    parts = np.array_split(x, HISTOGRAM_INTERVALS)
    per_interval = x.size / HISTOGRAM_INTERVALS
    series = [Histogram.from_samples_ms(p) for p in parts]
    return merge_decayed(series, params.half_life / per_interval)


def evaluate(
    scenario: Scenario,
    methods: Sequence[str],
    eps: float,
    n: int,
    *,
    trials: int,
    seed: int,
    tests_per_trial: int = 20_000,
    histogram: bool = False,
) -> dict[str, MethodResult]:
    """Run ``trials`` independent trials; all methods see the same samples."""
    if trials < 1 or tests_per_trial < 1:
        raise ValueError("trials and tests_per_trial must be positive")
    data_rng = np.random.default_rng(seed)
    test_rng = np.random.default_rng([seed, 1])
    params = scenario.params
    acc: dict[str, list[tuple[float, float, int, str]]] = {m: [] for m in methods}
    for _ in range(trials):
        x = scenario.sample(data_rng, n)
        inp = to_histogram(x, params) if histogram else x
        for m in methods:
            rec = recommend(inp, eps, params, m)
            v = scenario.violation(rec.ttl_ms)
            k = int(test_rng.binomial(tests_per_trial, v))
            acc[m].append((rec.ttl_ms, v, k, rec.method))
    true_ttl = scenario.true_ttl(eps)
    out: dict[str, MethodResult] = {}
    for m, rows in acc.items():
        branches: dict[str, int] = {}
        for *_, b in rows:
            branches[b] = branches.get(b, 0) + 1
        out[m] = MethodResult(
            scenario=scenario.name,
            method=m,
            eps=eps,
            n=n,
            trials=trials,
            tests=trials * tests_per_trial,
            exceedances=sum(r[2] for r in rows),
            mean_violation=float(np.mean([r[1] for r in rows])),
            share_above_eps=float(np.mean([r[1] > eps for r in rows])),
            mean_ttl_ms=float(np.mean([r[0] for r in rows])),
            true_ttl_ms=true_ttl,
            branches=branches,
        )
    return out
