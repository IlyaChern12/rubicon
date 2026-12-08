"""Reference model for choosing a distributed lock lease TTL.

The TTL ``T`` is chosen so that the probability of a hold outliving it,
``P(H > T)``, stays below a target ``eps``. See README.md for the maths.
"""

from lease_ttl.histogram import Histogram, Layout, merge_decayed
from lease_ttl.selector import METHODS, recommend
from lease_ttl.types import InsufficientDataError, Params, Recommendation, Uncertainty

__all__ = [
    "METHODS",
    "Histogram",
    "InsufficientDataError",
    "Layout",
    "Params",
    "Recommendation",
    "Uncertainty",
    "merge_decayed",
    "recommend",
]
