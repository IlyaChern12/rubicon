"""Command line interface: ``python -m lease_ttl <command>``.

Exit codes: 0 on success, 1 on invalid input or I/O errors, 2 on usage errors.
"""

from __future__ import annotations

import argparse
import json
import sys
from collections.abc import Mapping, Sequence
from pathlib import Path
from typing import Any

from lease_ttl.data import Samples
from lease_ttl.histogram import Histogram, merge_decayed
from lease_ttl.selector import METHODS, recommend
from lease_ttl.types import Params, as_float

MAX_INPUT_BYTES = 64 << 20
DEFAULT_SEED = 20261207

_SAMPLE_KEYS = ("counts", "histogram", "samples_ms", "histograms")


def load_samples(raw: Mapping[str, Any], params: Params) -> Samples:
    """Decode an input document.

    Accepted shapes: a histogram (``layout`` and ``counts``) at the top level
    or under ``histogram``, ``{"samples_ms": [...]}`` with raw hold times, or
    ``{"histograms": [...]}`` with per-interval histograms, oldest first,
    merged with exponential decay.
    """
    present = [k for k in _SAMPLE_KEYS if k in raw]
    if len(present) != 1:
        raise ValueError(f"input must contain exactly one of {list(_SAMPLE_KEYS)}, got {present}")
    key = present[0]
    if key == "counts":
        return Histogram.from_dict(
            {k: raw[k] for k in ("layout", "counts", "effective_n") if k in raw}
        )
    value = raw[key]
    if key == "histogram":
        return Histogram.from_dict(value)
    if not isinstance(value, list):
        raise ValueError(f"{key} must be a list")
    if key == "samples_ms":
        return [as_float("samples_ms", x) for x in value]
    half_life = params.half_life if params.half_life is not None else params.ewma_half_life
    return merge_decayed([Histogram.from_dict(h) for h in value], half_life)


def read_json_object(path: Path) -> dict[str, Any]:
    """Read a JSON object from a file with a size limit."""
    size = path.stat().st_size
    if size > MAX_INPUT_BYTES:
        raise ValueError(f"{path}: {size} bytes exceeds the {MAX_INPUT_BYTES} byte limit")
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except json.JSONDecodeError as err:
        raise ValueError(f"{path}: invalid JSON: {err}") from None
    if not isinstance(doc, dict):
        raise ValueError(f"{path}: expected a JSON object")
    return doc


def _cmd_recommend(args: argparse.Namespace) -> int:
    raw_params = read_json_object(args.params) if args.params else {}
    if args.mode:
        raw_params["mode"] = args.mode
    params = Params.from_dict(raw_params)
    samples = load_samples(read_json_object(args.input), params)
    rec = recommend(samples, args.eps, params, args.method)
    json.dump(rec.to_dict(), sys.stdout, indent=2, ensure_ascii=False)
    sys.stdout.write("\n")
    return 0


def _cmd_vectors(args: argparse.Namespace) -> int:
    from lease_ttl.vectors import write_vectors  # noqa: PLC0415 - scipy is slow to import

    paths = write_vectors(args.out, args.seed)
    print(f"wrote {len(paths)} vectors to {args.out}")
    return 0


def _cmd_report(args: argparse.Namespace) -> int:
    from lease_ttl.report import build_report  # noqa: PLC0415 - matplotlib is slow to import

    build_report(args.out, trials=args.trials, seed=args.seed, jobs=args.jobs)
    print(f"report written to {args.out}")
    return 0


def _positive_int(text: str) -> int:
    value = int(text)
    if value < 1:
        raise argparse.ArgumentTypeError(f"must be positive, got {value}")
    return value


def _non_negative_int(text: str) -> int:
    value = int(text)
    if value < 0:
        raise argparse.ArgumentTypeError(f"must be non-negative, got {value}")
    return value


def build_parser() -> argparse.ArgumentParser:
    """Argument parser for all commands."""
    parser = argparse.ArgumentParser(
        prog="lease_ttl",
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    sub = parser.add_subparsers(dest="command", required=True)

    rec = sub.add_parser("recommend", help="recommend a TTL for a histogram or samples")
    rec.add_argument("--input", type=Path, required=True, help="histogram or samples JSON")
    rec.add_argument("--eps", type=float, required=True, help="target P(H > T)")
    rec.add_argument("--method", choices=sorted(METHODS), default="auto")
    rec.add_argument("--params", type=Path, help="JSON file with model parameters")
    rec.add_argument("--mode", choices=["lease", "watchdog"], help="overrides params.mode")
    rec.set_defaults(func=_cmd_recommend)

    vec = sub.add_parser("vectors", help="regenerate test vectors for the Go port")
    vec.add_argument("--out", type=Path, default=Path("vectors"))
    vec.add_argument("--seed", type=_non_negative_int, default=DEFAULT_SEED)
    vec.set_defaults(func=_cmd_vectors)

    rep = sub.add_parser("report", help="run the simulation study and draw figures")
    rep.add_argument("--out", type=Path, default=Path("figures"))
    rep.add_argument("--trials", type=_positive_int, default=200)
    rep.add_argument("--seed", type=_non_negative_int, default=DEFAULT_SEED)
    rep.add_argument(
        "--jobs", type=_non_negative_int, default=0, help="worker processes, 0 = CPU count"
    )
    rep.set_defaults(func=_cmd_report)
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    """Entry point; returns the process exit code."""
    args = build_parser().parse_args(argv)
    try:
        code: int = args.func(args)
    except (OSError, ValueError) as err:
        print(f"lease_ttl: {err}", file=sys.stderr)
        return 1
    return code
