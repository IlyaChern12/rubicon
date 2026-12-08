"""Reference model for choosing a distributed lock lease TTL.

The TTL ``T`` is chosen so that the probability of a hold outliving it,
``P(H > T)``, stays below a target ``eps``. See README.md for the maths.
"""
