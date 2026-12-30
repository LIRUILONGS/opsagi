<p align="center">
  <img src="assets/logo.svg" alt="OpsAGI" width="112">
</p>

<h1 align="center">OpsAGI</h1>

<p align="center"><b>面向 SRE 的多 Agent AIOps 智能体内核：在真实主机上取证、诊断与调优，交付经过代码校验的结构化结论。</b></p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/github/license/LIRUILONGS/opsagi" alt="License"></a>
  <a href="backend/go.mod"><img src="https://img.shields.io/github/go-mod/go-version/LIRUILONGS/opsagi?filename=backend/go.mod" alt="Go"></a>
  <img src="https://img.shields.io/badge/release-v2.6.0-2dd4bf" alt="Release v2.6.0">
  <a href="https://hub.docker.com/r/liruilong/aiops-kernel"><img src="https://img.shields.io/badge/docker-liruilong%2Faiops--kernel-2496ED?logo=docker&logoColor=white" alt="Docker image"></a>
  <a href="https://liruilongs.github.io/opsagi/"><img src="https://img.shields.io/badge/GitHub%20Pages-live-2dd4bf" alt="GitHub Pages"></a>
  <img src="https://img.shields.io/badge/%E7%95%8C%E9%9D%A2-%E4%B8%AD%E6%96%87-f59e0b" alt="界面中文">
</p>

<p align="center"><b>导航：</b> <a href="#它是什么">它是什么</a> · <a href="#实际成果">实际成果</a> · <a href="#架构与机制">架构与机制</a> · <a href="#角色">角色</a> · <a href="#工具与边界">工具与边界</a> · <a href="#无人值守与人工模式">运行模式</a> · <a href="#快速开始">快速开始</a> · <a href="#界面">界面</a> · <a href="#验证记录">验证记录</a> · <a href="#开发">开发</a> · <a href="#文档">文档</a></p>

---

## 它是什么

OpsAGI 是一个面向 SRE 的多 Agent AIOps 智能体内核：你给它一条告警，或一句“这台机器为什么慢”，它自己规划、到真实主机上取证、自己下结论，必要时在授权范围内修复，交回来的是一份**经过代码校验的结构化结论**，不是一段聊天记录。

- **面向 SRE。** 核心问题不是“能不能聊”，而是“根因是什么、证据在哪、这次改动到底有没有用”。
- **不是提示词拼接。** 计划、委派、证据、工具调用和结论都落库；角色工具表、出口 schema、能力租约与状态机由代码强制。
- **不是无边界自动修复。** 自动写操作默认关闭；唯一写通道 `ops_apply` 只执行预置动作，且必须经过租约与策略放行，修复后必须重新采集并与基线对比。
- **不挑模型端点。** 支持任意 OpenAI 兼容端点，包括本地 Ollama、自建网关与主流云模型。

OpsAGI fork 自 [PentAGI](https://github.com/vxcontrol/pentagi)（MIT）。上游的 flow / task / subtask 调度、provider 层、工具执行器、GraphQL API 与 React 界面被保留；角色、提示词、工具集与领域校验被重写为 IT 运维语义。

## 实际成果

`v2.6.0` 在内部 SRE 参照靶场完成两轮全量验证：100 个故障场景 + 100 个性能调优场景，真实模型、真实主机 / 容器采集，判卷、证据与生命周期同时验收。

| 验证维度 | 结果 |
|---|---|
| 两轮全量（k17 / k18） | 每轮 **200/200 `completed`**；PASS 199 + SOLVED 1（T043 autovacuum）；GT **200/200**；总分 **100** |
| 硬门禁 | **30/30**；`hard_fails=0`；`baseline_zero_regression=true` |
| 生命周期与清理 | `failed_subtask` / `lifecycle_defect` / `subtask_defect` / `mode_degraded` / `exit_not_ok` 均为 **0**；cleanup 200/200；残留容器 **0** |
| 证据审计 | **1,320** 条 evidence 全部合法；**79/79** 个 `fact:<id>` 指向真实 task / subtask；**28,425** 个数值 token 可回溯 |
| 计划与角色链 | k17（722 子任务）/ k18（745 子任务）均 **0 违规**；reporter 200/200 产出 `report_result`；refiner 每条 flow 按 `nsubtask-1` 重排，mismatch **0** |

真模型、真靶场留下的代表案例：

- **故障定位（flow 136）**：假设是 CPU 调度延迟，21 次工具调用（`ops_trace` 7 次、`diagnosis` 4 次）；实测 CPU 排队 p99 仅 756.0µs，块设备 IO p99 为 12.00ms。结论没有迎合报障假设，标为未闭合，`confidence=0.60`、`needs_human=true`。
- **CPU 饱和调优**：load1 从 1.98 降到 0.41，复测差值由代码判为 `improved`。
- **慢查询调优**：平均查询耗时从 167.29ms 降到 0.22ms，完整走完“基线 → 变更 → 复测”。
- **控制组**：日志全为 INFO 时，系统拒绝编造故障，并说明下一步该查哪里。

200 场景的私有靶场 runner 与主机夹具不随公开仓库分发；完整验证口径、角色链统计与 digest 见 [验证记录](docs/aiops/05-validation.md)。

## 架构与机制

### 三层 + 模型

内核分三层，模型在最上方可替换接入：

| 层 | 位置 | 职责 |
|---|---|---|
| L0 模型 | 任意 OpenAI 兼容端点 | 决定查什么、怎么查；模型不承载流程与边界 |
| L1 Harness | `backend/pkg/tools`、`backend/pkg/providers` | 工具表、参数校验、调用执行、容器生命周期与上下文压缩 |
| L2 控制面 | `backend/pkg/controller`、`backend/pkg/database` | flow / task / subtask 状态机、调度、恢复、日志与订阅 |
| L3 领域 | `backend/pkg/templates/prompts`、`backend/pkg/tools/aiops.go`、`backend/pkg/capability` | 角色提示词、类型化出口 schema、证据校验与能力租约 |

设计判据只有一条：**模型负责判断，代码负责兜底。** 拿掉模型，系统仍能编译、排队、落库、恢复与收口；模型的自由发挥被工具表和出口 schema 收紧。

### 一条 flow 怎么走

```mermaid
flowchart LR
    U["告警 / 性能目标"] --> G["generator<br/>拆 3–5 条可证伪假设"]
    G --> C["commander<br/>逐条执行或委派"]
    C -->|委派| A["分析师独立 chain<br/>只读工具取证"]
    A -->|typed finding| C
    C --> R["refiner<br/>按已完成结果重排剩余计划"]
    R --> C
    C --> O["diagnosis / optimization_result<br/>代码校验证据与判定"]
    O --> P["reporter<br/>任务结束后写最终报告"]
```

1. **规划**：`generator` 把目标拆成 3–5 条可证伪假设（硬上限 5 条），每条写清 `mode`、建议执行者 `assigned_to`、期望信号 `expected_signal` 与排除条件。
2. **执行 / 委派**：`commander` 逐条推进；一次调用能查清的自己查，需要日志、指标、变更或分诊视角时委派给对应分析师。
3. **独立取证**：委派不是转贴，而是启动一条完整专家 chain——自己的 prompt、模型槽位、工具白名单与出口 schema；分析师返回类型化 finding，两边各留记录。
4. **重规划**：`refiner` 在每个子任务完成后调整剩余计划，保留最终的 `commander` 收口子任务。
5. **收口与报告**：`commander` 以 `diagnosis` 或 `optimization_result` 收口，代码校验证据数量、来源与判定一致性；`reporter` 在任务结出结果后写最终报告。

三条硬边界：

1. **计划是数据。** 假设、执行者与期望信号是可逐条核对的结构化字段，不是一段散文。
2. **委派是子 chain。** 分析师没有委派工具，也没有终端、文件、浏览器；委派只向下分叉一层，`commander` 是唯一看过全部 finding 的角色。
3. **结论是类型化的。** 分析师只能用自己那张表收口（`triage_result` / `log_finding` / `metric_finding` / `change_finding`），`commander` 只能提交 `diagnosis` 或 `optimization_result`；不合格的调用被拒绝，模型重填。

## 角色

十二个角色，全部来自 `MsgchainType` 枚举（`backend/pkg/database/models.go`），GraphQL 侧镜像为 `AgentType`：

| 角色 | 中文名 | 职责 | 正常出口 |
|---|---|---|---|
| `commander` | 事故指挥 | 执行计划、委派分析师、合并证据、收口 | `diagnosis` / `optimization_result` |
| `generator` | 诊断规划器 | 把目标拆成可证伪假设 | `subtask_list` |
| `refiner` | 计划修订器 | 按已完成的结果调整剩余计划 | `subtask_patch` |
| `triage` | 分诊员 | 分级、影响面、是否命中已知故障模式 | `triage_result` |
| `log_analyst` | 日志分析员 | 日志面：错误模板、首次出现、实例分布 | `log_finding` |
| `metrics_analyst` | 指标分析员 | 指标面：拐点、先后顺序、未动的序列 | `metric_finding` |
| `change_analyst` | 变更分析员 | 变更面：变更时间线、与起始点的间隔 | `change_finding` |
| `reporter` | 事故报告员 | 任务结出结果后，把结果写成报告 | `report_result` |
| `reflector` | 反思员 | 工具调用接近上限时给出收尾建议 | — |
| `summarizer` | 摘要员 | 压缩长链上下文 | — |
| `tool_call_fixer` | 工具调用修复 | 修复格式错误的工具调用参数 | — |
| `assistant` | 助手 | 挂在 flow 上的交互式助手，共享容器与 provider 设置；不参与诊断计划 | `record_finding` |

分析师只拿一个证据面，工具表是硬边界：

| 分析师 | 能用的取证工具 |
|---|---|
| `triage` | `ops_containers`、`ops_system`、`ops_logs`、`ops_exec`、`k8s_get` |
| `log_analyst` | `ops_logs`、`ops_containers`、`k8s_get` |
| `metrics_analyst` | `ops_system`、`ops_containers`、`prom_query`、`k8s_get` |
| `change_analyst` | `ops_containers`、`ops_system`、`ops_exec`、`k8s_get` |

可选工具还要后端可用才出现：没配 Prometheus 就没有 `prom_query`，没配集群就没有 `k8s_get`。指挥官工具面更宽：`ops_watch`、`ops_sandbox`、`ops_trace`、`ops_baseline` / `ops_diff`、四个委派工具和出口都在它手里；分析师没有这些。

## 工具与边界

### 只读取证（`OPSAGI_TARGETS` 里的主机，走 SSH）

| 工具 | 做什么 |
|---|---|
| `ops_system` | 主机概况：运行时长、负载、CPU、内存与 Swap、文件系统、CPU 占用最高的进程 |
| `ops_containers` | 容器清单：状态、重启次数、退出码、镜像，以及 failed 的 systemd 单元 |
| `ops_logs` | 日志尾部：按容器名读 `docker logs`，或读最近 30 分钟系统错误日志 |
| `ops_baseline` | 采一次带时间戳的指纹，作为性能类目标的“改前”基线；可选带容器与数据库锁等待指标 |
| `ops_diff` | 对比两次指纹，逐项给出变化量、百分比与“改善 / 恶化 / 持平”判定 |
| `ops_exec` | 按 ID 执行预置只读诊断命令：端口 / 连接 / 容量 / inode / PSI / Top / systemd / 内核日志 / 容器 inspect 与 stats / Postgres 与 MySQL 元数据查询等 |
| `ops_watch` | 把一条只读命令在时间窗内重复采样，抓“正在发生”的东西 |

`ops_exec` 的命令目录写死在代码里，模型只能选 ID 和参数，参数仅允许字母、数字与 `._-/`，选不了命令文本。

### 采集容器与 eBPF

- `ops_sandbox`：在目标主机上启一次性容器执行脚本。`probe` 默认 `--network=none --read-only --memory=256m`；`workshop` 可写、可出网、512MB。两者都 `--cap-drop=ALL --security-opt=no-new-privileges --pids-limit=256 --cpus=1`，宿主机 `/proc`、`/sys` 只读挂载，不进入宿主机 PID 命名空间。
- `ops_trace`：五个固定 eBPF 程序（`runqlat` / `offcputime` / `biolatency` / `execsnoop` / `tcpconnlat`），程序正文在代码里，模型只选 ID 与采样窗口；需 `OPSAGI_SANDBOX_BPF=true` 才出现。
- `prom_query` / `k8s_get`：直接查询 Prometheus 兼容接口与 Kubernetes API，不经过主机 shell；未配置时工具不出现。

### 唯一写通道

`ops_apply` 只执行代码里的五种预置动作：`unit_restart`、`container_restart`、`config_restore`、`disk_cleanup`、`k8s_rollout_restart`。它会先采基线、再执行、再复测，返回代码算出的 `improved` / `degraded` / `no_measurable_effect` / `unverified`。租约里没有这条动作时只提交审批，不动手；自动写默认关闭。

### 四道闸门

1. **角色工具表（代码）**：表外工具模型根本选不到。
2. **固定目录与容器形状**：`ops_exec` 只选预置命令 ID；采集容器强制只读 / 降权 / 资源限制。
3. **能力租约（`off` / `shadow` / `enforce`）**：按 flow / 子任务签发并落库，重启后恢复；`shadow` 只记录“会被拒绝”，`enforce` 才真拒绝；租约外调用可走审批，批准后签发限时 grant。
4. **部署侧策略**：能连哪台主机、是否允许出网 / 拉镜像 / eBPF，全由操作员配置决定。

### 它不做什么

- **不做自由写入。** 没有任意 shell 写操作，只有预置动作目录与受控参数。
- **不做单点猜测。** 根因结论需要多来源证据交叉验证，单一信号只能提示方向。
- **不假装查过。** 结论里的证据必须来自本 flow 的真实工具调用，`fact:<id>` 必须能追回真实 task / subtask。
- **不为工单编造故障。** 全 INFO 或健康现场，正确答案是顶回去并说明下一步查哪里。

## 无人值守与人工模式

- 新建 flow 前端默认请求 `autonomous`（无人值守）。
- 服务端默认门禁保守：`OPSAGI_AUTONOMOUS_ENABLED=false`、`OPSAGI_AUTONOMOUS_KPIS_GREEN=false`、`OPSAGI_AUTONOMOUS_MAX_WRITE_ACTIONS=0`。
- 门禁未满足时，若允许降级则记录 `AUTONOMOUS_GATE_FAILED` 并自动降级为 `hitl`（人工介入）；不允许降级则拒绝创建，避免掉进无人值守的队列。
- `UNATTENDED=true` 时，`ask` 不阻塞 chain，而是返回无人值守提示，让模型基于已有证据继续，并把需要人处理的事项写进结论的 `needs_human=true`。
- 自动化目前要求自动写预算为 0；要放开写操作，需显式配置 `enforce` 租约、策略与审批通道，并先用 `shadow` 观察判定记录。

## 快速开始

需要 Docker 与 Docker Compose；准备一个带 pgvector 的 PostgreSQL（compose 已内置）和一个 OpenAI 兼容模型端点。要取证，再配置 `OPSAGI_TARGETS`。

### Docker Compose（含界面）

```bash
cp .env.example .env
# 至少填一个模型 key，例如 OPEN_AI_KEY=sk-...
# 把 COOKIE_SIGNING_SALT 改成随机值
# 固定正式版：在 .env 中设置 OPSAGI_IMAGE=liruilong/aiops-kernel:2.6.0

docker compose pull
docker compose up -d
```

打开 `https://localhost:8443`，用 `admin@opsagi.com` / `admin` 登录，首次登录会要求改密码。应用镜像发布在 Docker Hub 的 `liruilong/aiops-kernel`，当前正式版标签为 `2`、`2.6`、`2.6.0`；`latest` 会随 `main` 移动，生产部署建议钉版本。镜像 digest 见 [验证记录](docs/aiops/05-validation.md)。

基础栈包含四个容器：`opsagi`（API / GraphQL / 界面）、`pgvector`、`pgexporter`、`scraper`。可选叠加层：

```bash
docker compose -f docker-compose.yml -f docker-compose-observability.yml up -d
```

其余叠加层：`docker-compose-langfuse.yml`、`docker-compose-graphiti.yml`；`docker-compose.e2e.yml` 仅供端到端测试。

### 从源码运行后端

```bash
cd backend
go generate ./cmd/installer/files/   # 首次克隆后需执行
go build -trimpath -o opsagi ./cmd/opsagi

export DATABASE_URL='postgres://opsagi:opsagi@localhost:5432/opsagi?sslmode=disable'
export COOKIE_SIGNING_SALT="$(openssl rand -hex 16)"
export LLM_SERVER_URL='http://127.0.0.1:8000/v1'
export LLM_SERVER_KEY='sk-...'
export LLM_SERVER_MODEL='your-model'
export OPSAGI_TARGETS='[{"id":"lab","host":"10.0.0.5","port":22,"user":"ops","password":"..."}]'

./opsagi
```

API 与 GraphQL 在 `http://localhost:8080`。把前端构建产物交给 `STATIC_DIR` 可在同一端口打开界面。也可以建自己的管理员：

```bash
go run ./cmd/opsagi-seed -mail ops@example.com -name "值班" -password-stdin
```

用命令行跑一次并取回结论：

```bash
export OPSAGI_URL='http://127.0.0.1:8080'
export OPSAGI_MAIL='ops@example.com'
export OPSAGI_PASSWORD='...'
python scripts/opsagi_run.py "主机上的订单服务持续 500，帮我定位根因"
```

### 验收自检

不需要真实主机和真实模型也能跑：起一个假模型、起服务、建管理员，断言一条流程以合法的诊断收尾，另一条以带判定的性能结论收尾。

```bash
export DATABASE_URL='postgres://...'
python scripts/aiops_acceptance/run.py
```

需要 Go 1.26.5、Node、一个带 pgvector 的 PostgreSQL 和 Docker。

## 界面

下图来自参照靶场上的真实运行，随 GitHub 主题切换明暗：

<table>
  <tr>
    <td width="50%" align="center">
      <a href="assets/screenshots/dashboard-light.png"><picture>
        <source media="(prefers-color-scheme: dark)" srcset="assets/screenshots/dashboard-dark.png">
        <source media="(prefers-color-scheme: light)" srcset="assets/screenshots/dashboard-light.png">
        <img src="assets/screenshots/dashboard-light.png" alt="概览" width="100%">
      </picture></a>
      <br>
      <sub><b>概览。</b> 会话活动、工具调用与 Token 用量按天铺开。</sub>
    </td>
    <td width="50%" align="center">
      <a href="assets/screenshots/flows-light.png"><picture>
        <source media="(prefers-color-scheme: dark)" srcset="assets/screenshots/flows-dark.png">
        <source media="(prefers-color-scheme: light)" srcset="assets/screenshots/flows-light.png">
        <img src="assets/screenshots/flows-light.png" alt="会话列表" width="100%">
      </picture></a>
      <br>
      <sub><b>会话列表。</b> 标题是告警原文，状态、耗时与终端镜像都在列表上。</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center">
      <a href="assets/screenshots/flow-conclusion-light.png"><picture>
        <source media="(prefers-color-scheme: dark)" srcset="assets/screenshots/flow-conclusion-dark.png">
        <source media="(prefers-color-scheme: light)" srcset="assets/screenshots/flow-conclusion-light.png">
        <img src="assets/screenshots/flow-conclusion-light.png" alt="会话结论" width="100%">
      </picture></a>
      <br>
      <sub><b>结论。</b> 真跑出来的报告：证据缺口逐条列明，置信度 0.60，<code>needs_human=true</code>。</sub>
    </td>
    <td width="50%" align="center">
      <a href="assets/screenshots/flow-roles-light.png"><picture>
        <source media="(prefers-color-scheme: dark)" srcset="assets/screenshots/flow-roles-dark.png">
        <source media="(prefers-color-scheme: light)" srcset="assets/screenshots/flow-roles-light.png">
        <img src="assets/screenshots/flow-roles-light.png" alt="角色视图" width="100%">
      </picture></a>
      <br>
      <sub><b>角色视图。</b> 十二个角色按层摆放，节点带 chain 数、日志条数与 token 用量。</sub>
    </td>
  </tr>
</table>

## 验证记录

- **全量结果**：`v2.6.0` 连续两轮（k17 / k18）各 200/200 completed，GT 200/200，30/30 硬门禁通过，cleanup 200/200，0 残留容器。
- **证据审计**：1,320 条 evidence 合法，79/79 个 `fact:<id>` 可追溯，28,425 个数值 token 可回溯，`ops_baseline` label mismatch 0。
- **公开检查**：`lab/k15` 保留 48 项离线 matcher 测试；`scripts/scenarios/` 保留 8 个示例场景（含 2 个控制组）及判卷口径。

```bash
python -m unittest discover -s lab/k15 -p "test_*.py" -q
```

完整数据、方法论与适用边界见 [验证记录](docs/aiops/05-validation.md)。内部 200 场景 runner 含主机路径和凭据，不进入公开仓库。

## 开发

**后端**（Go 1.26.5）：

```bash
cd backend
go generate ./cmd/installer/files/
go build -trimpath -o opsagi ./cmd/opsagi
go test ./...
golangci-lint run --timeout=5m
```

`go test ./...` 不包含 `postgres` 构建标签下的数据库层：

```bash
OPSAGI_TEST_DSN='postgres://...' go test -p 1 -tags postgres ./pkg/database/... ./pkg/timezone/... ./migrations/
```

**前端**（Node 24.17 + pnpm 11.8）：

```bash
cd frontend
pnpm install
pnpm run dev        # http://localhost:8000
pnpm run build
pnpm run typescript
pnpm run test
pnpm run e2e        # Playwright，默认 mock tier
```

在 `frontend/.env` 中把 `VITE_API_URL` 指向后端（如 `127.0.0.1:8080`）。改 GraphQL schema 或迁移后需重新生成代码，生成物随提交入库；详见 [开发文档](docs/platform-reference.md)。

## 目录

```
backend/                 Go 服务：REST + GraphQL
  cmd/opsagi/            服务入口
  cmd/opsagi-seed/       管理员与密码种子
  cmd/opsagi-probe/      只读取证工具的命令行验证器
  pkg/controller/        flow / task / subtask 运行时与恢复
  pkg/capability/        能力租约：判定、策略、审批与 grant
  pkg/credentials/       凭据 AES-256-GCM 密封与存储
  pkg/tools/             工具表、执行器、出口 schema 与校验
  pkg/opsremote/         只读命令目录、SSH 执行、采集容器与 eBPF
  pkg/templates/         角色提示词（中文）
frontend/                React + TypeScript 界面
docs/aiops/              架构总览、验证记录、能力租约与历史开发记录
docs/platform-reference.md  提供商、配置、部署与平台参考
scripts/                 命令行工具、验收与批测脚本
scripts/scenarios/       示例场景：夹具、任务与判卷口径
lab/k15/                 公开判卷器与 48 项离线回归测试
observability/           可选监控栈配置
docker-compose*.yml      基础栈与监控、LLM 分析、知识图谱、e2e 叠加层
site/                    GitHub Pages 静态站点
```

## 文档

- [架构总览](docs/aiops/00-overview.md) — 三层 + 模型、flow 管线、角色、工具与运行模式
- [验证记录](docs/aiops/05-validation.md) — v2.6.0 两轮 200 场景、证据审计、代表案例与边界
- [能力租约](docs/aiops/04-capability-plan.md) — 判定点、审批通道、策略文件与预算
- [平台参考](docs/platform-reference.md) — 提供商、配置、部署与继承的平台细节
- [实验场景](scripts/scenarios/README.md) — 场景字段、判卷口径与新增方式
- [判卷器与离线测试](lab/k15/README.md) — ground-truth matcher 与 k15–k18 校准说明
- [前端测试手册](frontend/docs/e2e.md) — e2e 三层、cassette 与常见陷阱
- [历史开发记录](docs/aiops/03-handover.md) — 按时间累积的排查与验证细节

## 许可

代码遵循 MIT（见 [LICENSE](LICENSE)）。[EULA](EULA.md) 与 [NOTICE](NOTICE) 说明了随仓库分发的许可条款与第三方组件。
