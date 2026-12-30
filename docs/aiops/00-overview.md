# OpsAGI 架构总览

OpsAGI 是一个面向 SRE 的多 Agent AIOps 智能体内核：接收告警或性能目标，在真实主机、容器、日志、指标和变更面上取证，交付经过代码校验的结构化诊断或调优结论。

它 fork 自 [PentAGI](https://github.com/vxcontrol/pentagi)（MIT）。上游的 flow / task / subtask 状态机、模型 provider 层、工具执行器、GraphQL API 与 React 界面被保留；角色、提示词、工具表与领域校验被替换为运维语义。我们不改变三层骨架，只把运维约束落到每一层里。

## 1. 三层 + 模型

| 层 | 位置 | 职责 |
|---|---|---|
| L0 模型 | 任意 OpenAI 兼容端点 | 决定查什么、怎么查；模型可替换，不承载流程与边界 |
| L1 Harness | `backend/pkg/tools`、`backend/pkg/providers` | 工具表、参数校验、调用执行、容器生命周期与上下文压缩 |
| L2 控制面 | `backend/pkg/controller`、`backend/pkg/database` | flow / task / subtask 状态机、调度、恢复、日志与订阅 |
| L3 领域 | `backend/pkg/templates/prompts`、`backend/pkg/tools/aiops.go`、`backend/pkg/capability` | 角色提示词、类型化出口 schema、证据校验与能力租约 |

设计判据：**模型负责判断，代码负责兜底。** 计划、进度、证据与结论都是结构化数据，落在数据库里；模型调用之外的状态机、校验、调度与恢复全部由确定性代码完成。

## 2. 一条 flow 怎么走

1. **建 flow**：输入告警或性能目标，选择 `diagnosis`、`optimization` 或 `auto`。
2. **规划**：`generator` 把目标拆成 3–5 条可证伪假设（硬上限 5 条），每条写明 `mode`、`assigned_to` 与 `expected_signal`。
3. **执行 / 委派**：`commander` 逐条推进；需要日志、指标、变更或分诊视角时，委派给对应分析师。
4. **独立取证**：分析师运行独立 chain，拥有自己的 prompt、模型槽位、工具白名单与出口，返回 `triage_result` / `log_finding` / `metric_finding` / `change_finding`。
5. **重规划**：`refiner` 在每个结果完成后调整剩余计划，保留收口子任务。
6. **收口**：`commander` 提交 `diagnosis` 或 `optimization_result`，由代码校验证据、字段与判定一致性。
7. **报告**：任务结出结果后，`reporter` 生成最终报告。

委派只向下分叉一层：分析师没有委派工具，也没有终端、文件、浏览器或另一个分析师；`commander` 是唯一看过全部 finding 的角色。

## 3. 角色

十二个角色：`commander`、`generator`、`refiner`、`triage`、`log_analyst`、`metrics_analyst`、`change_analyst`、`reporter`、`reflector`、`summarizer`、`tool_call_fixer`、`assistant`。

完整职责与出口见 [README](../../README.md#角色)。

## 4. 工具与权限边界

| 类别 | 工具 | 边界 |
|---|---|---|
| 只读主机取证 | `ops_system`、`ops_containers`、`ops_logs`、`ops_baseline`、`ops_diff`、`ops_watch`、`ops_exec` | SSH 只读；`ops_exec` 只能从固定只读命令目录选择 ID 与参数 |
| 一次性采集容器 | `ops_sandbox` | `probe` 默认只读无网；`workshop` 可写 / 出网但必须显式放开；降权、丢 capability、不进入宿主机 PID 命名空间 |
| eBPF | `ops_trace` | 五个固定程序：`runqlat`、`offcputime`、`biolatency`、`execsnoop`、`tcpconnlat`；需显式开启 |
| 旁路 | `prom_query`、`k8s_get` | 未配置时工具不出现，而不是出现后报错 |
| 唯一写通道 | `ops_apply` | 仅五种预置动作；受能力租约与审批约束；执行前采基线、执行后复测 |
| 类型化出口 | `diagnosis`、`optimization_result`、`triage_result`、`log_finding`、`metric_finding`、`change_finding` | 字段、证据来源与判定由代码校验，不通过就退回重填 |

四道闸门叠加生效：角色工具表、固定命令目录与容器形状、能力租约（`off` / `shadow` / `enforce`）、部署侧策略与开关。

## 5. 运行模式与门禁

- 新建 flow 前端默认请求 `autonomous`（无人值守）。
- 服务端默认门禁保守：`OPSAGI_AUTONOMOUS_ENABLED=false`、`OPSAGI_AUTONOMOUS_KPIS_GREEN=false`、`OPSAGI_AUTONOMOUS_MAX_WRITE_ACTIONS=0`。
- 门禁未满足时，若允许降级则记录 `AUTONOMOUS_GATE_FAILED` 并降级为 `hitl`（人工介入）；不允许降级则拒绝创建。
- `UNATTENDED=true` 时，`ask` 不阻塞 chain，而是返回无人值守提示，让模型基于已有证据继续并把 `needs_human=true` 写进结论。
- 自动写操作默认关闭；`ops_apply` 只在 `enforce` 租约且策略放行时可用。

## 6. 验证记录

`v2.6.0` 在内部 SRE 参照靶场连续两轮执行 100 个故障 + 100 个调优场景：每轮 200/200 完成，GT 200/200，30/30 硬门禁通过，1,320 条证据全部通过合法性校验。完整口径、角色链统计与代表案例见 [验证记录](05-validation.md)。

## 7. 继续阅读

- [验证记录](05-validation.md)
- [能力租约](04-capability-plan.md)
- [实验场景](../../scripts/scenarios/README.md)
- [平台参考](../platform-reference.md)
- [README](../../README.md)
