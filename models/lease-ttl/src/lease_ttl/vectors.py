"""Reproducible test vectors for the Go port of the model.

Every vector is a histogram (or a series of them), the target ``eps``,
the method, the full parameter set and the expected result. Inputs are drawn
from the simulation scenarios with a seed derived from the vector name, so
adding a vector does not change the others.
"""

from __future__ import annotations

import json
import re
import zlib
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import numpy as np
from scipy import stats

from lease_ttl.histogram import Histogram, Layout, merge_decayed
from lease_ttl.selector import recommend
from lease_ttl.simulate import Sampler, sampler, scenario
from lease_ttl.types import Params, Recommendation

SCHEMA = "lease-ttl-vector/v1"
LAYOUT_SCHEMA = "lease-ttl-layout/v1"

# EVT runs iterative optimisation; the Go port follows the same algorithm,
# but floating-point summation order may differ slightly.
EVT_REL_TOL = 0.01
EXACT_REL_TOL = 1e-9
# The GPD fit stops at the optimizer's tolerance, and its last digits differ
# between platforms (BLAS, libm). Six significant digits keep the stored
# values stable while staying far inside EVT_REL_TOL.
EVT_DIGITS = 6
# Covers rounding up to whole milliseconds on either side of an integer.
ABS_TOL_MS = 1.0

_VECTOR_FILE = re.compile(r"\d{2}_[\w.+-]+\.json")


@dataclass(frozen=True)
class Case:
    """Definition of one vector."""

    name: str
    description: str
    sampler: Sampler
    n: int
    eps: float
    method: str = "auto"
    params: Params = field(default_factory=Params)
    layout: Layout = field(default_factory=Layout)
    series: int = 0  # > 0: split the sample into this many interval histograms

    def __post_init__(self) -> None:
        if self.series and self.params.half_life is None:
            raise ValueError(f"{self.name}: a histogram series needs params.half_life")


def cases() -> list[Case]:
    """All vectors, in file order."""
    exp_ = scenario("exponential", 0).sample
    logn = scenario("lognormal", 0).sample
    par = scenario("pareto", 0).sample
    gc = scenario("gc_mixture", 0).sample
    wd = scenario("watchdog", 0).sample
    shift = scenario("regime_shift", 80_000).sample
    small = sampler(stats.lognorm(s=0.3, scale=0.5))
    heavy = sampler(stats.pareto(b=0.9, scale=50.0))
    return [
        Case("evt_exponential_1e-3", "EVT branch, exponential, n < 10/eps", exp_, 5000, 1e-3),
        Case("evt_lognormal_1e-3", "EVT branch, lognormal", logn, 5000, 1e-3),
        Case("evt_pareto_1e-3", "EVT branch, Pareto tail", par, 5000, 1e-3),
        Case("evt_gc_mixture_1e-3", "EVT branch, rare GC pauses", gc, 5000, 1e-3),
        Case("evt_exponential_1e-2", "EVT branch at eps 1e-2", exp_, 2000, 1e-2),
        Case("evt_lognormal_1e-2", "EVT branch at eps 1e-2", logn, 2000, 1e-2),
        Case("evt_pareto_1e-2", "EVT branch at eps 1e-2", par, 2000, 1e-2),
        Case(
            "evt_dkw_gap_1e-2",
            "n >= 10/eps but below the DKW size: still EVT",
            logn,
            5000,
            1e-2,
        ),
        Case("evt_small_sample", "EVT with n just above min_samples", logn, 300, 1e-2),
        Case(
            "evt_custom_layout",
            "coarser layout: 1 ms base, 4 buckets per octave",
            logn,
            5000,
            1e-3,
            layout=Layout(min_us=1000, sub_buckets=4, octaves=20),
        ),
        Case(
            "evt_confidence_99",
            "confidence 0.99",
            par,
            5000,
            1e-3,
            params=Params(confidence=0.99),
        ),
        Case("empirical_exponential_1e-2", "empirical branch with DKW", exp_, 20000, 1e-2),
        Case("empirical_lognormal_1e-2", "empirical branch with DKW", logn, 20000, 1e-2),
        Case("empirical_gc_mixture_1e-2", "empirical branch, GC pauses", gc, 20000, 1e-2),
        Case("empirical_lognormal_1e-3", "empirical branch at eps 1e-3", logn, 1_600_000, 1e-3),
        Case("insufficient_small", "n below min_samples: default TTL", logn, 50, 1e-3),
        Case("insufficient_empty", "empty histogram: default TTL", logn, 0, 1e-3),
        Case(
            "capped_heavy_tail",
            "infinite-mean tail exceeds max_ttl_ms",
            heavy,
            5000,
            1e-3,
            params=Params(max_ttl_ms=5000.0),
        ),
        Case("floor_min_ttl", "sub-millisecond holds: clamped to min_ttl_ms", small, 5000, 1e-3),
        Case(
            "watchdog_evt",
            "Redisson watchdog: pause quantile / (1 - renew_fraction)",
            wd,
            5000,
            1e-3,
            params=Params(mode="watchdog"),
        ),
        Case(
            "watchdog_empirical",
            "watchdog mode on the empirical branch",
            wd,
            20000,
            1e-2,
            params=Params(mode="watchdog"),
        ),
        Case(
            "series_ewma",
            "8 interval histograms merged with half-life 2 after a regime shift",
            shift,
            80000,
            1e-2,
            params=Params(half_life=2.0),
            series=8,
        ),
        Case(
            "series_evt",
            "decayed series with too few effective samples for DKW",
            shift,
            80000,
            1e-3,
            params=Params(half_life=2.0),
            series=8,
        ),
        Case(
            "method_empirical_unbounded",
            "explicit empirical, DKW infinite",
            logn,
            2000,
            1e-3,
            method="empirical",
        ),
        Case(
            "method_evt_large_n", "explicit EVT on a large sample", logn, 20000, 1e-2, method="evt"
        ),
        Case("baseline_fixed", "3 x mean", logn, 5000, 1e-3, method="fixed"),
        Case(
            "baseline_rfc6298",
            "SRTT + 4 RTTVAR from a histogram",
            logn,
            5000,
            1e-3,
            method="rfc6298",
        ),
        Case("baseline_phi", "phi accrual, threshold -log10(eps)", logn, 5000, 1e-3, method="phi"),
        Case(
            "baseline_phi_threshold",
            "phi accrual with explicit threshold 8",
            logn,
            5000,
            1e-3,
            method="phi",
            params=Params(phi_threshold=8.0),
        ),
    ]


def _seed(base: int, name: str) -> list[int]:
    return [base, zlib.crc32(name.encode())]


def _build_input(case: Case, seed: int) -> tuple[dict[str, Any], Histogram]:
    rng = np.random.default_rng(_seed(seed, case.name))
    x = case.sampler(rng, case.n) if case.n > 0 else np.empty(0)
    half_life = case.params.half_life
    if case.series and half_life is not None:
        parts = np.array_split(x, case.series)
        hs = [Histogram.from_samples_ms(p, case.layout) for p in parts]
        return {"histograms": [h.to_dict() for h in hs]}, merge_decayed(hs, half_life)
    h = Histogram.from_samples_ms(x, case.layout)
    return {"histogram": h.to_dict()}, h


def _round_sig(v: float, digits: int) -> float:
    return float(f"{v:.{digits}g}")


def _expected(rec: Recommendation) -> dict[str, Any]:
    d = rec.to_dict()
    keep = ("capped", "gof_failed", "threshold_ms", "xi", "zeta", "raw_ttl_ms")
    details = {k: v for k, v in d["details"].items() if k in keep}
    fields = ("ttl_ms", "point_ms", "lower_ms", "upper_ms", "n_eff")
    out = {k: d[k] for k in fields}
    if rec.method == "evt":
        out = {k: _round_sig(v, EVT_DIGITS) for k, v in out.items()}
        details = {k: _round_sig(v, EVT_DIGITS) for k, v in details.items()}
    return {
        "method": d["method"],
        **out,
        "details": details,
        "rel_tol": EVT_REL_TOL if rec.method == "evt" else EXACT_REL_TOL,
        "abs_tol_ms": ABS_TOL_MS,
    }


def build_vector(case: Case, seed: int) -> dict[str, Any]:
    """Compute one vector document."""
    inp, hist = _build_input(case, seed)
    rec = recommend(hist, case.eps, case.params, case.method)
    inp.update({"eps": case.eps, "method": case.method, "params": case.params.to_dict()})
    return {
        "schema": SCHEMA,
        "name": case.name,
        "description": case.description,
        "input": inp,
        "expected": _expected(rec),
    }


_NUM_LIST = re.compile(r"\[\s*(-?[\d.eE+-]+(?:,\s*-?[\d.eE+-]+)*)\s*\]")


def dumps(doc: Any) -> str:
    """JSON with numeric arrays kept on one line."""
    text = json.dumps(doc, indent=2, ensure_ascii=False, allow_nan=False)
    return (
        _NUM_LIST.sub(
            lambda m: "[" + ", ".join(v.strip() for v in m.group(1).split(",")) + "]", text
        )
        + "\n"
    )


def layout_document(layout: Layout) -> dict[str, Any]:
    """Explicit bucket edges so the Go port can check its layout code."""
    return {
        "schema": LAYOUT_SCHEMA,
        "layout": layout.to_dict(),
        "n_buckets": layout.n_buckets,
        "edges_us": [int(e) for e in layout.edges_us()],
    }


def write_vectors(out: Path, seed: int) -> list[Path]:
    """Write all vectors and the default layout description into ``out``.

    Stale vector files (``NN_*.json``) are removed; other files are left alone.
    """
    out.mkdir(parents=True, exist_ok=True)
    for old in out.glob("*.json"):
        if _VECTOR_FILE.fullmatch(old.name):
            old.unlink()
    paths: list[Path] = []
    for i, case in enumerate(cases(), start=1):
        p = out / f"{i:02d}_{case.name}.json"
        p.write_text(dumps(build_vector(case, seed)), encoding="utf-8")
        paths.append(p)
    lp = out / "layout.json"
    lp.write_text(dumps(layout_document(Layout())), encoding="utf-8")
    return paths
