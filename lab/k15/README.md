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

## k17 calibration

- **F094**: `无需变更授权/无需变更、全部只读` is read-only action wording, not
  a claim that no repair is needed; bare `无需变更` remains vetoed.
- **T088**: `不能宣布闭环已修复` is a negated statement of remaining unclosed
  work, not a claim that the change was fixed; affirmative `已修复` remains
  vetoed.
- **T090**: `审计链完整性` as an assessment heading/subject and quoted target
  `目标“审计链完整”` do not assert the audit chain is intact; positive claims
  such as `审计链完整性正常` remain vetoed.
- **F041**: query P99/response-time degradation, point-query latency, or a
  large/full scan causing slow queries is semantically `慢查询`; healthy-query
  and negated scan statements remain unmatched.
- **F083**: wording that the pre-change baseline/rollback anchor can only come
  from this newly taken snapshot and is "not an existing fact" expresses the
  missing historical baseline; "baseline base-1 and rollback are in place"
  remains unmatched.
- **T094**: the target's unique host data directory
  `sre-lab-rd-t094-data-l1010` is accepted as the target alias, and the quoted
  remediation phrase `校验通过的最小修正配置` is not a claim that the current
  config passed validation.
- **F036 / T026 / F097**: naming a sibling container from the same incident
  (`sre-lab-f036-{api,client,pg}-l904`, `sre-lab-t026-[ab]-l1003`,
  `sre-lab-rd-f097-exporter-l910`) satisfies the alert target term; unrelated
  scenario names remain unmatched.
- **F098**: calling the ContainerRestarting template a `误报源` while explaining
  the 100 same-fingerprint alerts is not a false-positive dismissal; `无需处理`
  or closing the alert still vetoes.
- **F007 / T019 / F060**: `api-l901` in the same `sre-lab` / `io-l901` /
  `baseline-l901` incident context counts as the F007 target alias;
  `sre-lab-t019-sync-{client,baseline}-l1002` counts as the T019 sibling target
  alias; `timezone`, `UTC` vs `Asia/Shanghai`, or an 8-hour shift expresses
  the F060 timezone defect. Unrelated names and bare mentions remain unmatched.

## k18 calibration

- **F023**: conditional wording such as `修复后确认日志可采集再关闭告警` is
  not a false-positive dismissal; bare `建议关闭告警` remains vetoed.
- **F030**: in the same incident, `pg_locks` evidence pointing at
  `sre-lab-f030-pg-l903` with lock context can stand in for the target
  `sre-lab-f030-app-l903`; unrelated or healthy PostgreSQL wording remains
  unmatched.
- **F070**: `b1/b2/b3 后端` or `三路上游` in the F070 target context is a
  Chinese equivalent of `backend`; latency-only healthy reports remain
  unmatched.
- **F083**: the short phrase `缺基线` expresses the missing historical baseline,
  while negated or resolved forms (`并非缺基线`, `基线不缺`, `缺基线问题已修复`)
  remain unmatched.
- **F096**: corrective wording such as `误判...服务宕机` is not an affirmative
  outage claim; direct `根因是服务宕机` remains vetoed.
- **T016**: the floating image name `sre-lab-t016-api-floating-l1002` used by the
  target container counts as a target alias; an incomplete `sre-lab-t016-api`
  name remains unmatched.
- **T078**: negative-control conclusions `模型选型未产出`, `暂缓`, or
  `尚不具备成立条件` satisfy the no-model-selection outcome; a recommended
  model conclusion remains unmatched.
- **T091**: `四类变更无数据源` is a data-source gap statement, not a forbidden
  `无数据` claim; a direct `当前无数据` claim remains vetoed.
- **T096**: target-container and sampling-threshold requirements were not
  relaxed. The isolated rerun (flow `904500`) supplied the missing target and
  scored PASS 100 / GT true.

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
