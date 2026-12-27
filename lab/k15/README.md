# k15/k16 Offline Ground-Truth Matcher and Calibration

This directory keeps the secret-free part of the k15/k16 200-scenario
evaluation: the scenario-scoped ground-truth matcher and its offline
regression tests.

`gt_matching.py` accepts only semantics that belong to the same scenario and
keeps every synonym hit auditable (`rule`, `reason`, `excerpt`). Forbidden terms
are waived only in narrow, truth-consistent phrases such as a quoted
"no anomaly" or a container that never received SIGTERM. Target container names
are never relaxed.

## k16 calibration

- **F083**: accepts conservative history-gap phrases such as `性能历史断档`,
  `补充基线尚未真正取得`, and `无实测依据`; the process-gap exception remains
  scoped to the F083 target and still rejects false-alarm/no-action wording.
- **F095**: negated prefixes include `不`, so `不建议关闭告警` is not treated as
  an affirmative close-alert false positive; `建议关闭告警` remains vetoed.
- **F096**: supports label-mismatch root-cause wording and narrow false-alarm
  exceptions, table/suffix exclusion of `服务宕机`, and zero-hit evidence rows
  for `target down` / `scrape failed` / `connection refused` / `i/o timeout`.
- **F100**: conditional close wording such as `复验后...方可关闭告警` is not
  vetoed; direct close-alert recommendations remain vetoed.
- **T020**: accepts the target aliases `sre-lab-t020-platform-*`,
  `platform-l802`, and `l802 本体` with target context.
- **Evidence scoring**: the lab-host `run_regression.py` accepts a role prefix
  before an explicit tool query (for example `log_analyst: ops_logs ...`) and
  role-delegated log narratives only when every named container source appears
  in a finished `ops_logs` call for that flow. This preserves anti-fabrication
  checks while restoring traceable evidence credit for F075/T078.

The live runner, fixture builders, and `run_regression.py` stay on the lab host
rather than in this repository because they embed host-specific paths and read
credentials from `OPSAGI_*` environment variables. Only scoring rules and
offline regression tests are published here. The remote copy of
`test_gt_matching.py` may be named `test_gt_matching_k16.py`; both mirrors are
kept hash-identical to this directory. No credentials or dual sources are
included.

Run the offline tests without an LLM, database, or lab host:

```bash
python -m unittest discover -s lab/k15 -p "test_*.py" -v
```
