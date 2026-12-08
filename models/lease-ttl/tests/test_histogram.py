from __future__ import annotations

import math

import numpy as np
import pytest

from lease_ttl.data import prepare
from lease_ttl.histogram import Histogram, Layout, merge_decayed
from lease_ttl.types import Params


def test_layout_edges_are_integer_and_increasing() -> None:
    lay = Layout()
    e = lay.edges_us()
    assert e.dtype == np.int64
    assert e[0] == 100
    assert e[8] == 200
    assert e[-1] == 100 * 2**25
    assert np.all(np.diff(e) > 0)
    assert lay.n_buckets == e.size + 1


def test_layout_rejects_bad_geometry() -> None:
    with pytest.raises(ValueError, match="collide"):
        Layout(min_us=4, sub_buckets=16)
    with pytest.raises(ValueError, match="invalid"):
        Layout(min_us=0)
    with pytest.raises(ValueError, match="2\\*\\*53"):
        Layout(octaves=50)


@pytest.mark.parametrize(
    ("raw", "message"),
    [
        ([100, 8, 25], "object"),
        ({"min_us": 100, "sub_buckets": 8}, "keys"),
        ({"min_us": 100, "sub_buckets": 8, "octaves": 25, "x": 1}, "keys"),
        ({"min_us": 100.5, "sub_buckets": 8, "octaves": 25}, "integer"),
        ({"min_us": "100", "sub_buckets": 8, "octaves": 25}, "number"),
        ({"min_us": True, "sub_buckets": 8, "octaves": 25}, "number"),
    ],
)
def test_layout_from_dict_rejects_malformed(raw: object, message: str) -> None:
    with pytest.raises(ValueError, match=message):
        Layout.from_dict(raw)


@pytest.mark.parametrize(
    ("value_us", "bucket"),
    [
        (0, 0),
        (99, 0),
        (100, 1),
        (108, 1),
        (109, 2),
        (200, 9),
        (100 * 2**25 - 1, 200),
        (100 * 2**25, 201),
        (1e15, 201),
    ],
)
def test_layout_index_boundaries(value_us: float, bucket: int) -> None:
    assert int(Layout().index_us([value_us])[0]) == bucket


@pytest.mark.parametrize("value", [-1.0, math.nan])
def test_layout_index_rejects_negative_and_nan(value: float) -> None:
    with pytest.raises(ValueError, match="non-negative"):
        Layout().index_us([value])


def test_bounds_match_index() -> None:
    lay = Layout(min_us=1000, sub_buckets=4, octaves=6)
    lo, hi = lay.bounds_ms()
    assert lo[0] == 0.0
    assert math.isinf(hi[-1])
    edges = lay.edges_us()
    assert np.array_equal(lay.index_us(edges), np.arange(1, lay.n_buckets))
    assert np.array_equal(lay.index_us(edges - 1), np.arange(0, lay.n_buckets - 1))
    assert np.allclose(hi[:-1], edges / 1000.0)


def test_from_samples_and_roundtrip() -> None:
    h = Histogram.from_samples_ms([0.05, 0.15, 0.15, 1.0, 1e9])
    assert h.total == 5
    assert h.counts[0] == 1
    assert h.counts[-1] == 1
    back = Histogram.from_dict(h.to_dict())
    assert back == h
    assert all(isinstance(c, int) for c in h.to_dict()["counts"])


@pytest.mark.parametrize(
    ("counts", "message"),
    [
        ([1.0] * 3, "202 buckets, got 3"),
        ([-1.0] + [0.0] * 201, "non-negative"),
        ([math.nan] + [0.0] * 201, "non-negative"),
    ],
)
def test_histogram_validation(counts: list[float], message: str) -> None:
    with pytest.raises(ValueError, match=message):
        Histogram(Layout(), tuple(counts))


def test_histogram_rejects_bad_effective_n() -> None:
    zeros = (0.0,) * Layout().n_buckets
    for bad in (-1.0, math.inf, math.nan):
        with pytest.raises(ValueError, match="effective_n"):
            Histogram(Layout(), zeros, bad)


@pytest.mark.parametrize(
    ("raw", "message"),
    [
        ([], "object"),
        ({"counts": [0] * 202}, "layout and counts"),
        ({"layout": Layout().to_dict(), "counts": 5}, "list"),
        ({"layout": Layout().to_dict(), "counts": [None] * 202}, "number"),
        ({"layout": Layout().to_dict(), "counts": [0] * 202, "extra": 1}, "unknown"),
        ({"layout": Layout().to_dict(), "counts": [0] * 201}, "202 buckets"),
    ],
)
def test_histogram_from_dict_rejects_malformed(raw: object, message: str) -> None:
    with pytest.raises(ValueError, match=message):
        Histogram.from_dict(raw)


def test_merge_decayed_effective_size() -> None:
    lay = Layout()
    one = Histogram.from_samples_ms(np.full(100, 5.0), lay)
    two = Histogram.from_samples_ms(np.full(100, 50.0), lay)
    merged = merge_decayed([one, two], half_life=1.0)
    # weights 0.5 and 1 over 100 samples each
    s1, s2 = 150.0, 125.0
    assert merged.effective_n == pytest.approx(s1 * s1 / s2)
    assert merged.total == pytest.approx(merged.n_eff)
    i5 = int(lay.index_us([5000.0])[0])
    i50 = int(lay.index_us([50000.0])[0])
    assert merged.counts[i50] == pytest.approx(2 * merged.counts[i5])


def test_merge_decayed_validation() -> None:
    h = Histogram.from_samples_ms([1.0])
    with pytest.raises(ValueError, match="no histograms"):
        merge_decayed([], 1.0)
    with pytest.raises(ValueError, match="half_life"):
        merge_decayed([h], 0.0)
    other = Histogram.from_samples_ms([1.0], Layout(min_us=1000))
    with pytest.raises(ValueError, match="layouts"):
        merge_decayed([h, other], 1.0)
    empty = Histogram(Layout(), (0.0,) * Layout().n_buckets)
    assert merge_decayed([empty], 1.0).n_eff == 0.0
    assert prepare(merge_decayed([empty], 1.0), Params()).n_eff == 0.0


def test_prepare_histogram_uses_bucket_bounds() -> None:
    h = Histogram.from_samples_ms([1.0, 1.0, 3.0])
    d = prepare(h, Params())
    assert d.grouped
    assert d.n_eff == 3
    assert d.quantile(0.5) == pytest.approx(1.037)
    assert d.quantile(0.5, upper=False) == pytest.approx(0.951)
    assert d.quantile(0.9) > 3.0
    assert math.isinf(d.quantile(1.0))


def test_prepare_raw_window_and_decay() -> None:
    x = np.arange(1.0, 11.0)
    d = prepare(x, Params(window=4))
    assert list(d.lo) == [7.0, 8.0, 9.0, 10.0]
    d = prepare(x, Params(), half_life=1.0)
    assert d.total == pytest.approx(d.n_eff)
    assert d.n_eff < 10
    with pytest.raises(ValueError, match="finite"):
        prepare([1.0, -2.0], Params())
    with pytest.raises(ValueError, match="finite"):
        prepare([1.0, math.nan], Params())
    with pytest.raises(ValueError, match="one-dimensional"):
        prepare(np.ones((2, 2)), Params())
