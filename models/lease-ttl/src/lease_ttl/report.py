"""Simulation study, figures (PNG and SVG) and NFR-05 tables for the thesis.

Figure and table text is Russian and lives in the label dictionaries below.
"""

from __future__ import annotations

import json
import os
import zlib
from collections.abc import Sequence
from concurrent.futures import ProcessPoolExecutor
from dataclasses import dataclass, replace
from pathlib import Path
from typing import Any, Literal

import matplotlib.pyplot as plt
import numpy as np
from matplotlib.axes import Axes
from matplotlib.figure import Figure
from scipy import stats

from lease_ttl import selector
from lease_ttl.histogram import Layout
from lease_ttl.selector import recommend
from lease_ttl.simulate import MethodResult, evaluate, scenario, scenarios
from lease_ttl.types import Params

METHODS = tuple(selector.METHODS)
CONFIGS = ((1e-2, 2000), (1e-2, 20000), (1e-3, 5000))
TESTS_PER_TRIAL = 20_000

METHOD_LABELS = {
    "auto": "выбор метода",
    "auto_hist": "выбор метода (гистограмма)",
    "empirical": "эмпирический + DKW",
    "ewma": "EWMA + DKW",
    "evt": "EVT (POT/GPD)",
    "fixed": "3 × среднее",
    "rfc6298": "RFC 6298",
    "phi": "φ accrual",
}
SCENARIO_LABELS = {
    "exponential": "Экспоненциальное",
    "lognormal": "Логнормальное",
    "pareto": "Парето (α = 2,5)",
    "gc_mixture": "Норма + паузы GC",
    "regime_shift": "Смена режима",
    "watchdog": "Redisson watchdog: пауза",
}
TEXT = {
    "table_header": "Испытаний на ячейку: {trials}, будущих удержаний на испытание: {tests}.",
    "table_columns": (
        "| Сценарий | ε | n | Метод | Доля превышений / ε | 95 % Уилсон / ε "
        "| T / T* | P(p > ε) | NFR-05 |"
    ),
    "yes": "да",
    "no": "нет",
    "time_ms": "время, мс",
    "density": "плотность на декаду",
    "distributions_title": "Распределения времени удержания и пауз ({n} выборок)",
    "ttl_ms": "срок блокировки T, мс",
    "violation": "P(нарушение) = P(H > T)",
    "violation_title": (
        "Вероятность преждевременного истечения в зависимости от T\n"
        "точки – рекомендация для ε = 10⁻³ по {n} выборкам"
    ),
    "ttl_ratio": "T / T*  (T* – минимальный срок с P = ε)",
    "methods_title": "Сравнение методов: ε = {eps:g}, n = {n}",
    "rate_ratio": "доля превышений / ε\n(95 % интервал Уилсона)",
    "true_ttl": "истинный T*",
    "window_plain": "окно {window} без затухания",
    "window_decay": "окно + EWMA, полупериод {half_life}",
    "shift": "смена режима",
    "hold_index": "номер удержания",
    "recommended_ttl": "рекомендованный T, мс",
    "shift_title": "Нестационарность: реакция на смену режима (ε = {eps:g})",
}

PALETTE = ("#0072B2", "#E69F00", "#009E73", "#D55E00", "#CC79A7", "#56B4E9", "#7F7F7F", "#000000")

STYLE: dict[str, Any] = {
    "figure.facecolor": "white",
    "axes.facecolor": "white",
    "axes.edgecolor": "#333333",
    "axes.grid": True,
    "grid.color": "#DDDDDD",
    "grid.linewidth": 0.6,
    "axes.spines.top": False,
    "axes.spines.right": False,
    "axes.titlesize": 11,
    "axes.labelsize": 10,
    "xtick.labelsize": 9,
    "ytick.labelsize": 9,
    "legend.fontsize": 8,
    "legend.frameon": False,
    "font.family": "DejaVu Sans",
    "axes.formatter.use_locale": False,
    "svg.hashsalt": "lease-ttl",
    "svg.fonttype": "none",
}


@dataclass(frozen=True)
class Job:
    """One (scenario, eps, n) cell of the study."""

    scenario: str
    eps: float
    n: int
    trials: int
    seed: int
    histogram: bool


def _run(job: Job) -> list[MethodResult]:
    sc = scenario(job.scenario, job.n)
    methods: Sequence[str] = ("auto",) if job.histogram else METHODS
    res = evaluate(
        sc,
        methods,
        job.eps,
        job.n,
        trials=job.trials,
        seed=job.seed,
        tests_per_trial=TESTS_PER_TRIAL,
        histogram=job.histogram,
    )
    out = list(res.values())
    if job.histogram:
        out = [replace(r, method="auto_hist") for r in out]
    return out


def run_study(trials: int, seed: int, jobs: int) -> list[MethodResult]:
    """Evaluate every method on every scenario and configuration."""
    names = [s.name for s in scenarios(1)]
    work = [
        Job(name, eps, n, trials, seed + zlib.crc32(f"{name}/{eps}/{n}/{hist}".encode()), hist)
        for eps, n in CONFIGS
        for name in names
        for hist in (False, True)
    ]
    workers = jobs or os.cpu_count() or 1
    if workers == 1:
        chunks = [_run(j) for j in work]
    else:
        with ProcessPoolExecutor(max_workers=workers) as pool:
            chunks = list(pool.map(_run, work))
    return [r for chunk in chunks for r in chunk]


def results_json(results: Sequence[MethodResult]) -> list[dict[str, Any]]:
    """Rows of the NFR-05 table."""
    rows = []
    for r in results:
        lo, hi = r.wilson
        rows.append(
            {
                "scenario": r.scenario,
                "method": r.method,
                "eps": r.eps,
                "n": r.n,
                "trials": r.trials,
                "tests": r.tests,
                "exceedances": r.exceedances,
                "rate": r.rate,
                "wilson_low": lo,
                "wilson_high": hi,
                "mean_violation": r.mean_violation,
                "share_above_eps": r.share_above_eps,
                "mean_ttl_ms": r.mean_ttl_ms,
                "true_ttl_ms": r.true_ttl_ms,
                "ttl_ratio": r.ttl_ratio,
                "meets_target": r.meets_target,
                "branches": r.branches,
            }
        )
    return rows


def results_markdown(
    results: Sequence[MethodResult], trials: int, methods: Sequence[str] | None = None
) -> str:
    """Markdown table, optionally restricted to some methods."""
    if methods is not None:
        results = [r for r in results if r.method in methods]
    lines = [
        TEXT["table_header"].format(trials=trials, tests=TESTS_PER_TRIAL),
        "",
        TEXT["table_columns"],
        "|---|---|---|---|---|---|---|---|---|",
    ]
    for r in results:
        lo, hi = r.wilson
        verdict = TEXT["yes"] if r.meets_target else TEXT["no"]
        lines.append(
            f"| {SCENARIO_LABELS[r.scenario]} | {r.eps:g} | {r.n} | {METHOD_LABELS[r.method]} "
            f"| {r.rate / r.eps:.3f} | [{lo / r.eps:.3f}; {hi / r.eps:.3f}] "
            f"| {r.ttl_ratio:.2f} | {r.share_above_eps:.2f} | {verdict} |"
        )
    return "\n".join(lines) + "\n"


def _save(fig: Figure, out: Path, name: str) -> None:
    # No dates or tool versions in the files, so rebuilding gives byte-identical output.
    fig.savefig(out / f"{name}.png", dpi=200, bbox_inches="tight", metadata={"Software": None})
    fig.savefig(out / f"{name}.svg", bbox_inches="tight", metadata={"Date": None, "Creator": None})
    plt.close(fig)


def fig_distributions(out: Path, seed: int) -> None:
    """Densities of hold times (pauses for the watchdog scenario)."""
    n = 200_000
    fig, axes = plt.subplots(2, 3, figsize=(10, 5.6), sharex=True)
    lay = Layout()
    lo, hi = lay.bounds_ms()
    rng = np.random.default_rng(seed)
    for ax, sc in zip(axes.flat, scenarios(n), strict=True):
        x = sc.sample(rng, n)
        idx = lay.index_us(x * 1000.0)
        counts = np.bincount(idx, minlength=lay.n_buckets)[1:-1].astype(np.float64)
        width = np.log10(hi[1:-1]) - np.log10(lo[1:-1])
        dens = counts / counts.sum() / width
        ax.stairs(dens, lo[1:], fill=True, color=PALETTE[0], alpha=0.35)
        ax.stairs(dens, lo[1:], color=PALETTE[0], linewidth=0.9)
        ax.set_xscale("log")
        ax.set_yscale("log")
        ax.set_ylim(1e-5, None)
        ax.set_xlim(0.1, 1e4)
        ax.set_title(SCENARIO_LABELS[sc.name])
    for ax in axes[1]:
        ax.set_xlabel(TEXT["time_ms"])
    for ax in axes[:, 0]:
        ax.set_ylabel(TEXT["density"])
    fig.suptitle(TEXT["distributions_title"].format(n=f"{n:,}".replace(",", " ")), fontsize=12)
    fig.tight_layout()
    _save(fig, out, "distributions")


def fig_violation_vs_ttl(out: Path, seed: int) -> None:
    """True violation probability as a function of the TTL."""
    n = 5000
    fig, ax = plt.subplots(figsize=(7.5, 4.8))
    t = np.geomspace(5.0, 5000.0, 300)
    rng = np.random.default_rng(seed)
    for i, sc in enumerate(scenarios(n)):
        p = np.array([sc.violation(float(v)) for v in t])
        ax.plot(t, p, color=PALETTE[i], linewidth=1.4, label=SCENARIO_LABELS[sc.name])
        rec = recommend(sc.sample(rng, n), 1e-3, sc.params)
        ax.plot([rec.ttl_ms], [sc.violation(rec.ttl_ms)], "o", color=PALETTE[i], markersize=5)
    for eps, style in ((1e-2, "--"), (1e-3, ":")):
        ax.axhline(eps, color="#333333", linestyle=style, linewidth=0.9)
        ax.text(5.5, eps * 1.15, f"ε = {eps:g}", fontsize=8, color="#333333")
    ax.set_xscale("log")
    ax.set_yscale("log")
    ax.set_ylim(1e-6, 1.0)
    ax.set_xlabel(TEXT["ttl_ms"])
    ax.set_ylabel(TEXT["violation"])
    ax.set_title(TEXT["violation_title"].format(n=n))
    ax.legend(loc="lower left")
    _save(fig, out, "violation_vs_ttl")


def _grouped(
    ax: Axes, rows: Sequence[MethodResult], value: Literal["ttl", "rate"], methods: Sequence[str]
) -> None:
    names = [s.name for s in scenarios(1)]
    width = 0.8 / len(methods)
    for j, m in enumerate(methods):
        xs, ys, lo, hi = [], [], [], []
        for i, name in enumerate(names):
            r = next(r for r in rows if r.scenario == name and r.method == m)
            xs.append(i - 0.4 + width * (j + 0.5))
            if value == "ttl":
                ys.append(r.ttl_ratio)
            else:
                w = r.wilson
                ys.append(r.rate / r.eps)
                lo.append(max(0.0, (r.rate - w[0]) / r.eps))
                hi.append(max(0.0, (w[1] - r.rate) / r.eps))
        color = PALETTE[j % len(PALETTE)]
        if value == "ttl":
            ax.bar(xs, ys, width, color=color, label=METHOD_LABELS[m])
        else:
            ax.bar(xs, ys, width, color=color, label=METHOD_LABELS[m], alpha=0.85)
            ax.errorbar(
                xs, ys, yerr=[lo, hi], fmt="none", ecolor="#222222", elinewidth=0.7, capsize=1.5
            )
    ax.set_xticks(range(len(names)), [SCENARIO_LABELS[n] for n in names], rotation=20, ha="right")


def fig_methods(out: Path, results: Sequence[MethodResult]) -> None:
    """TTL and violation rate of every method, per scenario."""
    for eps, n in CONFIGS:
        rows = [r for r in results if r.eps == eps and r.n == n]
        fig, (a1, a2) = plt.subplots(2, 1, figsize=(10, 7.6), sharex=True)
        _grouped(a1, rows, "ttl", METHODS)
        a1.set_yscale("log")
        a1.axhline(1.0, color="#333333", linewidth=0.8)
        a1.set_ylabel(TEXT["ttl_ratio"])
        a1.set_title(TEXT["methods_title"].format(eps=eps, n=n))
        a1.legend(ncol=4, loc="upper left")
        _grouped(a2, rows, "rate", METHODS)
        a2.axhline(1.0, color="#D55E00", linewidth=1.0, linestyle="--")
        a2.set_yscale("symlog", linthresh=0.1)
        a2.set_ylabel(TEXT["rate_ratio"])
        fig.tight_layout()
        _save(fig, out, f"methods_eps{eps:g}_n{n}")


def fig_regime_shift(out: Path, seed: int) -> None:
    """Sliding window versus exponential decay after a change of load."""
    before = stats.lognorm(s=0.5, scale=40.0)
    after = stats.lognorm(s=0.6, scale=80.0)
    eps = 1e-2
    total, shift_at, window, step, half_life = 60_000, 30_000, 20_000, 2_000, 2_000
    rng = np.random.default_rng(seed)
    stream = np.concatenate(
        (
            before.rvs(size=shift_at, random_state=rng),
            after.rvs(size=total - shift_at, random_state=rng),
        )
    )
    points = list(range(step * 2, total + 1, step))
    plain = Params(window=window)
    decayed = Params(window=window, half_life=float(half_life))
    t_plain = [recommend(stream[:k], eps, plain).ttl_ms for k in points]
    t_decay = [recommend(stream[:k], eps, decayed).ttl_ms for k in points]
    fig, ax = plt.subplots(figsize=(8, 4.4))
    ax.step(
        [points[0], shift_at, total],
        [float(before.isf(eps)), float(after.isf(eps)), float(after.isf(eps))],
        where="post",
        color="#333333",
        linewidth=1.2,
        label=TEXT["true_ttl"],
    )
    ax.plot(
        points,
        t_plain,
        "o-",
        color=PALETTE[0],
        markersize=3,
        linewidth=1.2,
        label=TEXT["window_plain"].format(window=window),
    )
    ax.plot(
        points,
        t_decay,
        "s-",
        color=PALETTE[3],
        markersize=3,
        linewidth=1.2,
        label=TEXT["window_decay"].format(half_life=half_life),
    )
    ax.axvline(shift_at, color="#999999", linestyle=":", linewidth=1.0)
    ax.text(shift_at * 1.01, ax.get_ylim()[1] * 0.95, TEXT["shift"], fontsize=8, va="top")
    ax.set_xlabel(TEXT["hold_index"])
    ax.set_ylabel(TEXT["recommended_ttl"])
    ax.set_title(TEXT["shift_title"].format(eps=eps))
    ax.legend(loc="lower right")
    _save(fig, out, "regime_shift")


def build_report(out: Path, trials: int = 200, seed: int = 20261207, jobs: int = 0) -> None:
    """Run the study and write all figures and tables into ``out``."""
    out.mkdir(parents=True, exist_ok=True)
    plt.switch_backend("Agg")
    plt.style.use(STYLE)
    results = run_study(trials, seed, jobs)
    (out / "nfr05.json").write_text(
        json.dumps(results_json(results), indent=2, ensure_ascii=False) + "\n", encoding="utf-8"
    )
    (out / "nfr05.md").write_text(
        results_markdown(results, trials, ("auto", "auto_hist")), encoding="utf-8"
    )
    (out / "methods.md").write_text(results_markdown(results, trials), encoding="utf-8")
    fig_distributions(out, seed)
    fig_violation_vs_ttl(out, seed)
    fig_methods(out, results)
    fig_regime_shift(out, seed)
