# k15 Offline Ground-Truth Matcher

This directory keeps the secret-free part of the k15 200-scenario evaluation:
the scenario-scoped ground-truth matcher and its offline regression tests.

`gt_matching.py` accepts only semantics that belong to the same scenario and
keeps every synonym hit auditable (`rule`, `reason`, `excerpt`). Forbidden terms
are waived only in narrow, truth-consistent phrases such as a quoted
"no anomaly" or a container that never received SIGTERM. Target container names
are never relaxed.

Run the offline tests without an LLM, database, or lab host:

```bash
python -m unittest discover -s lab/k15 -p "test_*.py" -v
```

The live runners and fixture builders stay on the lab host rather than in this
repository: they embed host-specific paths and read credentials from
`OPSAGI_*` environment variables. Only the scoring rules and scenario
expectations are published here.
