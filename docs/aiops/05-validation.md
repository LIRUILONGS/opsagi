# OpsAGI 验证记录

本文汇总公开可复核的验证口径与内部 SRE 参照靶场结果。场景执行器、靶场夹具和主机凭据不随公开仓库分发；仓库保留判卷器 [`lab/k15/`](../../lab/k15/README.md) 与示例场景 [`scripts/scenarios/`](../../scripts/scenarios/README.md)。

## 1. 受测版本

| 项目 | 值 |
|---|---|
| 正式版 | `v2.6.0` |
| 产品提交 | `6d917178`（`fix(aiops): validate flow-grounded evidence`） |
| 镜像 | `liruilong/aiops-kernel:2.6.0`（同时发布 `2`、`2.6`、`2.6.0`） |
| 平台 | `linux/amd64` |
| amd64 digest | `sha256:e373252815d31f22aba82e1f01aa5531b1076dc0c4665ca8596f828cc3bcfa48` |
| OCI index digest | `sha256:38031f7b987d65948dcb0b8556ccea3e6f7ab0c937173534bb761117fa3c6200` |

验证基线是 `v2.6.0` 的代码与镜像；`v2.6.0` 之后仅追加测试侧 matcher 校准，不改变产品行为。

## 2. 验证方法

- **范围**：内部 SRE 参照靶场，100 个故障场景 + 100 个性能调优场景，共 200 个场景。
- **轮次**：连续两轮全量执行——`k17` 与 `k18`；`k18` 使用 5 个 agent、10 条 lane 并行执行。
- **环境**：真实模型、真实主机 / 容器采集；每个 flow 独立运行并落盘证据、工具调用、角色链与最终结论。
- **判卷**：同时检查 ground truth、硬门禁、计划完整性、角色链、证据可追溯性、生命周期与资源清理，而不是只看最终文本是否“像”。
- **覆盖**：故障诊断、性能调优、历史基线、耗时分析、控制组（健康 / 全 INFO 日志）以及“数字否定报障假设”的反迎合场景。

## 3. 全量结果

| 指标 | k17 | k18 |
|---|---|---|
| flow 完成 | 200/200 `completed` | 200/200 `completed` |
| 判卷 | PASS 199 + SOLVED 1（T043 autovacuum） | PASS 199 + SOLVED 1（T043 autovacuum） |
| GT 命中 | 200/200 | 200/200 |
| 总分 | 100 | 100 |
| 硬门禁 | 30/30 | 30/30 |
| hard fails / baseline zero regression | 0 / `true` | 0 / `true` |
| failed_subtask / lifecycle_defect / subtask_defect | 0 / 0 / 0 | 0 / 0 / 0 |
| mode_degraded / exit_not_ok | 0 / 0 | 0 / 0 |
| cleanup / 残留 lab 或 terminal 容器 | 200/200 / 0 | 200/200 / 0 |
| 计划完整性 | 722 个子任务，0 违规 | 745 个子任务，0 违规 |

## 4. 证据与调度审计

- **证据**：1,320 条 evidence 全部通过合法性校验；79/79 个 `fact:<id>` 引用指向真实 task / subtask；`ops_baseline` label mismatch 为 0；28,425 个数值 token 全部可回溯到工具返回。
- **调度与角色**：`k18` 共 200 个 flow、200 个 task、734 个 subtask、3,450 条 msgchain、8,983 次工具调用（8,716 次完成、267 次失败调用均被记录）；每条 flow 的 `report_result` 均通过，reporter 200/200；refiner 在每条 flow 上按 `nsubtask-1` 重排剩余计划，mismatch 为 0。
- **时长**：`k18` 平均 1,771.34 秒，p50 1,724 秒，p95 2,407 秒，最大 3,048 秒。

`k17` 角色链次数：

| 角色 | 链数 | 角色 | 链数 |
|---|---:|---|---:|
| `commander` | 200 | `generator` | 200 |
| `reporter` | 200 | `refiner` | 522 |
| `triage` | 84 | `log_analyst` | 207 |
| `metrics_analyst` | 76 | `change_analyst` | 159 |
| `reflector` | 17 | `summarizer` | 1,621 |
| `tool_call_fixer` | 130 | — | — |

所有计划链路上的必需角色均有实际执行记录，不是“枚举存在但从未被调度”。

## 5. 代表案例

- **故障定位 · flow 136**：目标假设是 CPU 调度延迟。`commander` 调用了 21 次工具（其中 `ops_trace` 7 次、`diagnosis` 4 次），测得 CPU 排队 p99 仅 756.0µs，块设备 IO p99 为 12.00ms。结论没有迎合报障假设，而是标为未闭合，`confidence=0.60`、`needs_human=true`。
- **CPU 饱和调优**：load1 从 1.98 降到 0.41，复测差值由代码判定为 `improved`。
- **慢查询调优**：平均查询耗时从 167.29ms 降到 0.22ms，完整走完“基线 → 变更 → 复测”。
- **对照场景**：日志全为 INFO 时，系统拒绝编造故障，并说明下一步该查哪里。

## 6. 公开仓库可复现的检查

```bash
# 离线 matcher 回归（不需要 LLM、数据库或靶场主机）
python -m unittest discover -s lab/k15 -p "test_*.py" -q

# 端到端验收（需要 Go、Node、PostgreSQL + pgvector 与 Docker）
python scripts/aiops_acceptance/run.py
```

`lab/k15` 的 48 项离线测试已通过；`scripts/scenarios/` 提供 8 个可参考场景（含 2 个控制组）及其判卷说明。完整 200 场景 runner 与靶场夹具依赖内部主机路径和凭据，因此不进入公开仓库。

## 7. 适用边界

- 200 场景结果来自受控参照靶场，不等价于任意生产环境的全量覆盖；上线前仍需按自己的主机、内核、数据库与 Kubernetes 版本复验。
- 模型能力会影响长链指令跟随与工具调用质量。OpsAGI 的约束和校验会拦截不合格结论，但生产部署应使用经过自己场景回归的模型端点。
- 自动写操作默认关闭。启用前应配置能力租约策略、审批通道、回滚与基线复测，并先在 `shadow` 模式观察判定记录。
