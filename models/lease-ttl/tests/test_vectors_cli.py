from __future__ import annotations

import json
import math
from pathlib import Path
from typing import Any

import numpy as np
import pytest

from lease_ttl.cli import load_samples, main
from lease_ttl.histogram import Histogram, Layout
from lease_ttl.selector import recommend
from lease_ttl.types import Params
from lease_ttl.vectors import EXACT_REL_TOL, SCHEMA, cases, write_vectors

VECTORS = Path(__file__).resolve().parent.parent / "vectors"
SEED = 20261207


def _vectors() -> list[dict[str, Any]]:
    return [json.loads(p.read_text()) for p in sorted(VECTORS.glob("[0-9]*.json"))]


def test_fr08_vectors_cover_every_branch() -> None:
    docs = _vectors()
    assert len(docs) >= 20
    assert len(docs) == len(cases())
    methods = {d["expected"]["method"] for d in docs}
    assert methods >= {"insufficient", "evt", "empirical", "ewma", "fixed", "rfc6298", "phi"}
    details = [d["expected"]["details"] for d in docs]
    assert any(x.get("capped") == 1.0 for x in details)
    assert any(x.get("gof_failed") == 1.0 for x in details)
    assert any(x.get("gof_failed") == 0.0 for x in details)
    assert any(d["input"]["params"]["mode"] == "watchdog" for d in docs)
    assert any("histograms" in d["input"] for d in docs)
    assert all(d["schema"] == SCHEMA for d in docs)


@pytest.mark.parametrize("doc", _vectors(), ids=lambda d: d["name"])
def test_fr08_vectors_match_implementation(doc: dict[str, Any]) -> None:
    inp = doc["input"]
    params = Params.from_dict(inp["params"])
    samples = load_samples(inp, params)
    rec = recommend(samples, inp["eps"], params, inp["method"])
    exp = doc["expected"]
    assert rec.method == exp["method"]
    tol = max(exp["abs_tol_ms"], exp["rel_tol"] * exp["ttl_ms"])
    assert abs(rec.ttl_ms - exp["ttl_ms"]) <= tol


def _same(a: Any, b: Any, rel_tol: float) -> bool:
    if isinstance(a, float) or isinstance(b, float):
        return math.isclose(a, b, rel_tol=rel_tol, abs_tol=1e-12) or a == b
    if isinstance(a, dict) and isinstance(b, dict):
        return a.keys() == b.keys() and all(_same(a[k], b[k], rel_tol) for k in a)
    if isinstance(a, list) and isinstance(b, list):
        return len(a) == len(b) and all(_same(x, y, rel_tol) for x, y in zip(a, b, strict=True))
    return bool(a == b)


def test_vectors_are_reproducible(tmp_path: Path) -> None:
    write_vectors(tmp_path, SEED)
    fresh = sorted(p.name for p in tmp_path.glob("*.json"))
    assert fresh == sorted(p.name for p in VECTORS.glob("*.json"))
    for name in fresh:
        got = json.loads((tmp_path / name).read_text())
        want = json.loads((VECTORS / name).read_text())
        # Floats may differ in the last digits between platforms; a thousandth
        # of the vector's own tolerance still catches any real change.
        rel_tol = want.get("expected", {}).get("rel_tol", EXACT_REL_TOL) / 1000
        assert _same(got, want, rel_tol), name


def test_layout_document_matches_layout() -> None:
    doc = json.loads((VECTORS / "layout.json").read_text())
    assert doc["edges_us"] == [int(e) for e in Layout().edges_us()]
    assert doc["n_buckets"] == Layout().n_buckets


def test_cli_recommend_histogram(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    rng = np.random.default_rng(1)
    h = Histogram.from_samples_ms(rng.lognormal(3.5, 0.8, 5000))
    path = tmp_path / "hist.json"
    path.write_text(json.dumps(h.to_dict()))
    assert main(["recommend", "--input", str(path), "--eps", "1e-3"]) == 0
    out = json.loads(capsys.readouterr().out)
    assert out["method"] == "evt"
    assert out["ttl_ms"] == recommend(h, 1e-3).ttl_ms


def test_cli_recommend_samples_with_params(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    inp = tmp_path / "samples.json"
    inp.write_text(json.dumps({"samples_ms": [10.0, 20.0, 30.0]}))
    params = tmp_path / "params.json"
    params.write_text(json.dumps({"fixed_multiplier": 2.0}))
    args = ["recommend", "--input", str(inp), "--eps", "0.01", "--method", "fixed"]
    assert main([*args, "--params", str(params), "--mode", "watchdog"]) == 0
    out = json.loads(capsys.readouterr().out)
    assert out["ttl_ms"] == math.ceil(40.0 * 1.5)


@pytest.mark.parametrize(
    ("content", "message"),
    [
        ('{"something": 1}', "exactly one of"),
        ('{"samples_ms": [1.0], "histogram": {}}', "exactly one of"),
        ('{"samples_ms": 5}', "must be a list"),
        ('{"samples_ms": [1.0, -2.0]}', "non-negative"),
        ('{"histograms": []}', "no histograms"),
        ('{"histogram": {"layout": {"min_us": 100}, "counts": []}}', "layout must have"),
        ("[1, 2]", "expected a JSON object"),
        ("{not json", "invalid JSON"),
    ],
)
def test_cli_rejects_bad_input(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], content: str, message: str
) -> None:
    bad = tmp_path / "bad.json"
    bad.write_text(content)
    assert main(["recommend", "--input", str(bad), "--eps", "1e-3"]) == 1
    err = capsys.readouterr().err
    assert err.startswith("lease_ttl: ")
    assert message in err


def test_cli_error_exit_codes(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    good = tmp_path / "samples.json"
    good.write_text(json.dumps({"samples_ms": [1.0, 2.0]}))
    missing = str(tmp_path / "missing.json")
    assert main(["recommend", "--input", missing, "--eps", "1e-3"]) == 1
    assert main(["recommend", "--input", str(good), "--eps", "0.7"]) == 1
    params = tmp_path / "params.json"
    params.write_text(json.dumps({"confidence": "high"}))
    assert main(["recommend", "--input", str(good), "--eps", "1e-3", "--params", str(params)]) == 1
    assert "confidence must be a number" in capsys.readouterr().err
    with pytest.raises(SystemExit) as exc:
        main(["vectors", "--seed", "-1"])
    assert exc.value.code == 2


def test_write_vectors_keeps_unrelated_files(tmp_path: Path) -> None:
    keep = tmp_path / "notes.json"
    keep.write_text("{}")
    stale = tmp_path / "99_stale.json"
    stale.write_text("{}")
    write_vectors(tmp_path, SEED)
    assert keep.exists()
    assert not stale.exists()


def test_cli_vectors_command(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    assert main(["vectors", "--out", str(tmp_path / "v")]) == 0
    assert "wrote" in capsys.readouterr().out
    assert len(list((tmp_path / "v").glob("*.json"))) == len(cases()) + 1
