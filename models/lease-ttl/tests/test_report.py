from __future__ import annotations

import json
from pathlib import Path

import pytest

from lease_ttl import report
from lease_ttl.cli import main


def test_report_builds_figures_and_tables(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(report, "CONFIGS", ((1e-2, 2000),))
    monkeypatch.setattr(report, "TESTS_PER_TRIAL", 1000)
    report.build_report(tmp_path, trials=2, seed=1, jobs=1)
    names = {p.name for p in tmp_path.iterdir()}
    for fig in ("distributions", "violation_vs_ttl", "methods_eps0.01_n2000", "regime_shift"):
        assert f"{fig}.png" in names
        assert f"{fig}.svg" in names
    rows = json.loads((tmp_path / "nfr05.json").read_text())
    assert {r["method"] for r in rows} == {*report.METHODS, "auto_hist"}
    table = (tmp_path / "nfr05.md").read_text()
    assert "выбор метода (гистограмма)" in table
    assert "EVT" not in table
    assert "EVT (POT/GPD)" in (tmp_path / "methods.md").read_text()
    svg = (tmp_path / "regime_shift.svg").read_text()
    assert "<dc:date>" not in svg
    assert "<dc:creator>" not in svg


def test_cli_report_rejects_non_positive_trials() -> None:
    with pytest.raises(SystemExit) as exc:
        main(["report", "--trials", "0"])
    assert exc.value.code == 2
