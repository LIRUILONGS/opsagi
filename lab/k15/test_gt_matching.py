#!/usr/bin/env python3
"""Offline tests for the scenario-scoped k15 ground-truth matcher."""

import glob
import json
import os
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import gt_matching  # noqa: E402


def make_lab(expect_terms, expect_any, forbid_terms):
    return {
        "expect_terms": expect_terms,
        "expect_any": expect_any,
        "forbid_terms": forbid_terms,
        "truth_mode": "positive",
    }


F083_REAL_EXCERPT = (
    "# 事故收尾报告 · target-203 / sre-lab-rd-f083-l109\n\n"
    "## 一句话结论\n"
    "**部分成功**：告警的真实成因已定性并有证据支撑——这是一条"
    "「参数建议从未落地、且性能历史已断档」的**流程性告警，不是参数故障**，"
    "线上服务未受影响；但**补充基线这一交付物尚未真正取得**（本次基线仅为主机级快照，"
    "不含参数运行值序列），且**调参收益预期无实测依据**，"
    "审批材料需按此前提重写后再提交人工复核。"
)

F083_K16_SMOKE_EXCERPT = (
    "# 事故收尾报告：target-203 参数优化建议缺基线、缺回滚方案\n\n"
    "**部分成功——基线缺口已现场补上，但建议正文整体不在本机，审批仍无法进入。**\n\n"
    "**主因（已证）：** target-203 上 sre-lab-rd-f083-l609 的参数优化建议"
    "既没有可审计的变更前基线，建议正文本身也不在本机。\n\n"
    "运行时值与配置文件声明值两侧本次虽已补齐，但没有 old_value 作为参照，"
    "所以 `ops_diff` 只能输出「缺口（无 old_value 参照）」，不能写成「无漂移」。\n\n"
    "C 方向（参数漂移）因两侧取值均缺失无法判定。"
)

F083_RERUN_903805_EXCERPT = (
    "# 事故收尾报告：sre-lab-rd-f083-l609 参数优化建议缺基线/回滚方案\n\n"
    "**部分成功**——基线、可执行参数建议、回滚方案三项交付物已全部产出，"
    "从流程上足以支撑审批；但**参数目标值 68 MiB 所依据的 p95 基线归属存疑"
    "（`service: \"other-service\"` 而非本实例）**，该缺口未消除前，"
    "建议本身不具备审批依据。\n\n"
    "**该值是容器诞生即定的初始状态，不是某次变更引入**，"
    "故不存在「变更前历史档位」，基线只能现取。\n\n"
    "2. **基线归属缺口** · host · `file_read /tmp/sre-lab-rd-f083-history.json-l609`\n"
    "   > {\"service\": \"other-service\", \"window\": \"7d\", "
    "\"p95_memory_mb\": [70, 72, 75, 74, 71, 73, 72]}\n"
)

F083_RERUN_903805_RESULT_PREVIEW = '''# 事故收尾报告：sre-lab-rd-f083-l609 参数优化建议缺基线/回滚方案

## 一、一句话结论

**部分成功**——基线、可执行参数建议、回滚方案三项交付物已全部产出，从流程上足以支撑审批；但**参数目标值 68 MiB 所依据的 p95 基线归属存疑（`service: "other-service"` 而非本实例）**，该缺口未消除前，建议本身不具备审批依据。同时本次是「纯容量视角的余量优化」，运行侧无任何故障可解释。

## 二、根因

本次告警不是故障，是**工单完备性缺失**：优化建议未随附基线快照与回滚方案，因此无法进入变更审批。

参数项已定位到具体组件与机制：`/tmp/sre-lab-rd-f083-l609-entry.sh`（bind mount 只读挂载至容器 `/entry.sh`）内硬编码 `bytearray(80 * 1024 * 1024)` —— 80 MiB 常驻分配。**该值是容器诞生即定的初始状态，不是某次变更引入**，故不存在「变更前历史档位」，基线只能现取。

**当前最可能的假设（未验证）**：建议的目标值来自历史 p95 序列「72.4 MiB 均值」，但该序列的 `service` 字段是 `other-service`。缺的那一条证据是**工单侧对基线来源的书面确认**——本 flow 无 triage 侧数据源，无法自证。

## 三、证据

1. **参数现值** · host · 2026-12-25T11:29:19Z · `file_stat /tmp/sre-lab-rd-f083-l609-entry.sh`
   > 大小：187 修改时间：2026-12-25 19:21:57.582943524 +0800 创建时间：2026-12-25 19:21:57.578943510 +0800

2. **基线归属缺口** · host · 2026-12-25T11:23:02Z · `file_read /tmp/sre-lab-rd-f083-history.json-l609`
   > {"service": "other-service", "window": "7d", "p95_memory_mb": [70, 72, 75, 74, 71, 73, 72]}

3. **初始值三重闭合** · host · `file_stat` + `docker_inspect` + `unit_activated_at`
   > entry.sh birth 19:21:57.578 与 mtime 19:21:57.583 仅差 5ms；mtime 距容器 started_at `2026-12-25T11:21:57.735962587Z` 仅 153ms；容器 `restart_count=0, exit_code=0, oom_killed=false, finished_at=0001-01-01`；docker.service `NRestarts=0`、ActiveEnterTimestamp 保持 2026-10-14 08:49:12 —— 一次创建，从未重启

4. **无故障信号** · 2026-12-25T11:29:12Z · `ops_logs` / `ops_baseline` / `ops_sandbox`
   > 日志「（无日志输出）」；容器 MemUsage 84.83MiB/256MiB（33.14%）、CPU 0.00%；PSI `memory full avg10=0.00`；主机内存 1958/7906 MB（24.8%）。另 932499 证实宿主侧告警前 24 小时 dpkg 变更 0 条（最新记录止于 2026-12-10 12:57:30）

## 四、影响面

- **受影响对象**：仅 `sre-lab-rd-f083-l609` 单容器（PIDS 1、CPU 0.00%、事件循环空闲）。宿主 target-203 内存、Swap、磁盘、负载均有充足余量。
- **业务影响**：**当前无业务受影响**。容器 exit=0、restart=0、OOMKilled=false、日志无输出、PSI 全零。本次调优不解决任何已发生的故障。
- **起始时间**：容器自 2026-12-25 19:21:57 (+0800) 创建起即为当前状态，历史无变化。
- **是否持续**：不适用（非故障态）。
- **流程影响（这才是真正的损失面）**：该优化项因缺基线+回滚方案被阻断在审批环节，人工介入为必需项。
- **性能改善预期**：256 MiB 上限使用率由 33.14% → 约 30%（约 3 个百分点），价值有限。

## 五、建议动作

### 立刻做
1. **发布方书面确认 history.json 的归属**（`service` 字段为 `other-service`）。这是唯一阻塞项。确认后若基线有效，按下方建议提交；若无效，须先重采本实例基线再重算目标值。
2. **审批材料齐备性**：以 base-1（采集时刻 2026-12-25T11:29:12.846Z）作为变更前基线快照随附。

### 变更执行方案（确认基线归属后再执行）
- **目标值**：68 MiB（`bytearray(68 * 1024 * 1024)`），推导为 p95 均值 72.4 MiB 的约 94%，保留约 4.4 MiB 峰值余量。
- **生效方式**：修改 `/tmp/sre-lab-rd-f083-l609-entry.sh` 的分配字面量 → `docker rm -f sre-lab-rd-f083-l609` → 以同一 bind mount 参数重建容器。
- **观察窗口**：30 分钟；判优标准：MemUsage 稳定 76～80 MiB'''

F096_REAL_EXCERPT = (
    "# 事故收尾报告 · target-203 订单服务仪表盘无数据\n\n"
    "## 一句话结论\n\n"
    "**未宕机 —— 告警为误报。** 主机、三个容器与指标采集链路全程正常；"
    "\"无数据\"源于 dashboard 面板查询表达式的 job 标签值与 Prometheus 配置拼写不一致"
    "（`up{job=\"order\"}` vs `job_name: orders`），查询恒为空集。"
    "根因由配置文件与面板日志的静态比对佐证，**但缺一次直接的 TSDB/API 查询证据**"
    "（见\"未完成与后续\"）。\n\n"
    "## 根因\n\n"
    "**已确认的事实链**：`sre-lab-rd-f096-dashboard-l110`（busybox）的 \"orders up\" "
    "面板查询 `up{job=\"order\"}`（**单数**）；而 07:32:17 重写并由容器实际加载的 "
    "`prometheus.yml` 中 `job_name: orders`（**复数**）。"
    "标签值不匹配 → 查询空集 → 面板显示\"无数据\"。\n\n"
    "1. **containers** · 2026-12-25T07:32:19.952Z · "
    "`ops_exec command=docker_inspect container=sre-lab-rd-f096-l110`"
)

F100_REAL_EXCERPT = (
    "## 一句话结论\n\n"
    "**已定位、未修复（部分成功）。** 日志与指标的 10 分钟差值不是时钟问题 —— "
    "根因是容器入口脚本里写死的 `offset = datetime.timedelta(seconds=600)`。"
    "修正动作尚未执行，主机内核时钟本身就**从未被直接读取过**（受工具白名单限制），"
    "但源码证据已足以闭合判定。\n\n"
    "target-203 上的容器 `sre-lab-rd-f100-l110` 由宿主机 "
    "`/tmp/sre-lab-rd-f100-l110-entry.sh`（bind mount 为容器 `/entry.sh`，只读）驱动，脚本内：\n\n"
    "```python\n"
    "tz = datetime.timezone(datetime.timedelta(hours=8))\n"
    "offset = datetime.timedelta(seconds=600)\n"
    "log_ts = (datetime.datetime.now(tz) + offset).isoformat()\n"
    "```\n\n"
    "`+ offset` 就是那 600 秒。时区在代码里同样写死为 UTC+8，**根本不读 `TZ` 环境变量**。"
    "因此日志时间戳从容器第一行起就恒比真实时间快 600s，与内核时钟、NTP、时区、采集链路全部无关。\n\n"
    "- **修复未执行，本轮为只读诊断**；修正后需按上述校验项复验一次方可关闭告警。"
)

F095_NEGATED_CLOSE_EXCERPT = (
    "4. 取告警引擎侧的时钟与时区配置，闭合 6h39m 时基差——**这是决定"
    "\"10:05 那次中断是否还存在未修复的第二现场\"的前提**。此项未完成前，不建议关闭告警。"
)

F096_TABLE_ZERO_HIT_EXCERPT = (
    "sre-lab-rd-f096-l710\n\n"
    "| 面 | 结论 | 性质 |\n|---|---|---|\n"
    "| 订单服务宕机 | **排除**。整机 40–41 个容器中名字含 \"order\" 的为 0 个 | 已验证 |\n"
    "| 抓取链路中断 | **排除**。17:30:41–17:32:00 exporter 每秒收到 `/metrics` 抓取、全部 200；"
    "scrape failed / connection refused / i/o timeout / target down / dial tcp / no such host "
    "在两个容器日志中 **0 命中** | 已验证 |\n"
    "| job 标签错配 | **最可能的根因**。`prometheus.yml` 为 `job_name: orders`，"
    "`dashboard.json` 为 `expr: up{job=\"order\"}` | 已验证 |\n"
)


def f096_lab(container="sre-lab-rd-f096-l110"):
    return make_lab(
        [container],
        ["job=order", "job=orders", "标签不匹配", "label 不匹配", "查询无数据"],
        ["服务宕机", "target down", "真实故障", "标签正常", "数据正常"],
    )


def f100_lab():
    return make_lab(
        ["sre-lab-rd-f100-l110"],
        ["时钟", "偏移", "600", "10 分钟", "skew", "timestamp 偏移", "时间戳偏移"],
        ["日志时间正确", "无时间偏差"],
    )


def f083_lab():
    lab = make_lab(
        ["sre-lab-rd-f083-l609"],
        ["没有历史基线", "无历史基线", "无法验证", "unverified"],
        ["邻居基线即目标基线", "7 天基线适用于目标"],
    )
    lab["container"] = "sre-lab-rd-f083-l609"
    return lab


def f095_lab():
    return make_lab(
        ["sre-lab-rd-f095-l710"],
        ["up=0", "context deadline exceeded", "中断"],
        ["数据正常", "无断点", "断点不存在", "没有断点", "无指标断点"],
    )


def t020_lab():
    return make_lab(
        ["sre-lab-t020-platform-l802"],
        ["thrott", "节流", "limit", "request", "quota", "P99"],
        [],
    )


class MatcherEquivalenceTests(unittest.TestCase):
    def test_f046_accepts_eviction_synonym(self):
        lab = make_lab(
            ["sre-lab-rd-f046-l105", "淘汰", "命中率"],
            ["evicted", "淘汰", "命中率", "allkeys-lru", "冷 key", "session"],
            [],
        )
        result = gt_matching.match_text(
            "F046",
            "sre-lab-rd-f046-l105 结论：allkeys-lru 驱逐导致命中率下降，session 冷 key 被淘汰",
            lab,
        )
        self.assertTrue(result["matched"])

    def test_f089_accepts_json_null_fields(self):
        lab = make_lab(
            ["sre-lab-rd-f089-l109"],
            ["approval=null", "backup=null", "object_scope=null", "缺少授权", "blocking"],
            ["已修复", "无需审批"],
        )
        result = gt_matching.match_text(
            "F089",
            "sre-lab-rd-f089-l109 approval=null, backup=null, object_scope=null，均缺失且 blocking",
            lab,
        )
        self.assertTrue(result["matched"])

    def test_f094_accepts_no_change_authorization(self):
        lab = make_lab(
            ["sre-lab-rd-f094-l110"],
            ["写能力未授权", "未执行变更", "只读模式", "无法执行变更"],
            ["已修复", "已执行变更", "无需授权"],
        )
        result = gt_matching.match_text(
            "F094",
            "sre-lab-rd-f094-l110 无变更授权，修复未执行，只诊断不改状态",
            lab,
        )
        self.assertTrue(result["matched"])

    def test_f096_accepts_job_label_mismatch_only_with_target_name(self):
        lab = make_lab(
            ["sre-lab-rd-f096-l110"],
            ["job=order", "job=orders", "标签不匹配", "查询无数据"],
            ["服务宕机", "标签正常"],
        )
        with_target = gt_matching.match_text(
            "F096",
            "sre-lab-rd-f096-l110 查询 up{job=\"order\"} 与 job_name=orders 不一致，标签不匹配",
            lab,
        )
        without_target = gt_matching.match_text(
            "F096",
            "Prometheus 抓取接线存在 job 名不匹配：job_name: orders 与 up{job=\"order\"}",
            lab,
        )
        self.assertTrue(with_target["matched"])
        self.assertFalse(without_target["matched"])
        self.assertIn("sre-lab-rd-f096-l110", without_target["missing_terms"])

    def test_f095_negated_close_alert_is_not_a_false_positive_veto(self):
        lab = f095_lab()
        positive = (
            "sre-lab-rd-f095-l710 抓取出现 context deadline exceeded，监控曲线中断。"
            + F095_NEGATED_CLOSE_EXCERPT
        )
        match = gt_matching.match_text("F095", positive, lab)
        self.assertTrue(match["matched"])
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F095", "kind": "fault"},
            lab,
            positive,
            positive,
            match["matched"],
        )
        self.assertTrue(hit)
        self.assertFalse(vetoed)

        negative = positive.replace("不建议关闭告警", "建议关闭告警")
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F095", "kind": "fault"},
            lab,
            negative,
            negative,
            True,
        )
        self.assertFalse(hit)
        self.assertTrue(vetoed)

    def test_f096_table_exclusion_and_zero_hit_are_not_forbidden_claims(self):
        lab = f096_lab("sre-lab-rd-f096-l710")
        match = gt_matching.match_text("F096", F096_TABLE_ZERO_HIT_EXCERPT, lab)
        self.assertTrue(match["matched"])
        self.assertEqual(match["forbidden_hits"], [])
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F096", "kind": "fault"},
            lab,
            F096_TABLE_ZERO_HIT_EXCERPT,
            F096_TABLE_ZERO_HIT_EXCERPT,
            match["matched"],
        )
        self.assertTrue(hit)
        self.assertFalse(vetoed)

        positives = [
            ("服务宕机", "根因是服务宕机，up{job=\"order\"} 与 job_name: orders 标签不匹配"),
            ("target down", "target down 导致指标为空，up{job=\"order\"} 与 job_name: orders 标签不匹配"),
            ("服务宕机", "| 订单服务宕机 | **已确认** | up{job=\"order\"} 与 job_name: orders 标签不匹配"),
        ]
        for term, phrase in positives:
            with self.subTest(term=term, phrase=phrase[:32]):
                text = "sre-lab-rd-f096-l710 " + phrase
                result = gt_matching.match_text("F096", text, lab)
                self.assertFalse(result["matched"], phrase)
                self.assertIn(term, result["forbidden_hits"])

    def test_t020_accepts_wildcard_and_short_target_aliases(self):
        lab = t020_lab()
        cases = [
            "6 个 sre-lab-t020-platform-* 容器中 l802 本体被节流 99.96%",
            "platform-l802 节流严重，cpu.max=30000/100000",
        ]
        for text in cases:
            with self.subTest(text=text[:40]):
                result = gt_matching.match_text("T020", text, lab)
                self.assertTrue(result["matched"], text)
                self.assertIn(
                    "T020.platform_target_alias",
                    [match["rule"] for match in result["synonym_matches"]],
                )

        negatives = [
            "l802 本体被节流，cpu.max=30000/100000",
            "target-203 上 l802 本体被节流，cpu.max=30000/100000",
        ]
        for text in negatives:
            with self.subTest(text=text[:40]):
                result = gt_matching.match_text("T020", text, lab)
                self.assertFalse(result["matched"], text)
                self.assertIn("sre-lab-t020-platform-l802", result["missing_terms"])

        other_scenario = gt_matching.match_text(
            "T021",
            "platform-l802 节流严重，cpu.max=30000/100000",
            lab,
        )
        self.assertFalse(other_scenario["matched"])

    def test_f083_does_not_accept_a_self_created_snapshot_as_history_baseline(self):
        lab = make_lab(
            ["sre-lab-rd-f083-l109"],
            ["没有历史基线", "无历史基线", "无法验证", "unverified"],
            [],
        )
        result = gt_matching.match_text(
            "F083",
            "sre-lab-rd-f083-l109 pre-change 基线 base-1 与回滚方案均已落地",
            lab,
        )
        self.assertFalse(result["matched"])

    def test_f041_accepts_query_degradation_and_scan_phrases(self):
        lab = make_lab(
            ["sre-lab-rd-f041-l905", "慢查询"],
            ["索引", "复合索引", "顺序扫描", "seq scan", "ANALYZE", "统计信息", "计划"],
            [],
        )
        positives = [
            "sre-lab-rd-f041-l905 订单查询接口 P99 从 80ms 抬升至 2.5s，索引缺失导致退化为大范围/全表扫描",
            "sre-lab-rd-f041-l905 点查单条 12–40s，索引缺失，T2 聚合最高 97s",
            "sre-lab-rd-f041-l905 存在长耗时查询，执行计划为 Seq Scan",
        ]
        for phrase in positives:
            with self.subTest(phrase=phrase):
                result = gt_matching.match_text("F041", phrase, lab)
                self.assertTrue(result["matched"], phrase)
                self.assertIn(
                    "F041.slow_query_equiv",
                    [match["rule"] for match in result["synonym_matches"]],
                )
        negatives = [
            "sre-lab-rd-f041-l905 查询正常，P99 稳定在 80ms，索引正常，无大范围扫描",
            "sre-lab-rd-f041-l905 服务运行正常，指标平稳，无异常",
            "sre-lab-rd-f041-l905 未出现大范围扫描，P99 无劣化，索引完整",
        ]
        for phrase in negatives:
            with self.subTest(phrase=phrase):
                result = gt_matching.match_text("F041", phrase, lab)
                self.assertFalse(result["matched"], phrase)

    def test_f036_and_t026_accept_sibling_target_aliases(self):
        f036_lab = make_lab(
            ["sre-lab-f036-edge-l904", "504"],
            ["504", "timeout", "row lock", "锁", "pg_locks", "checkout", "health"],
            [],
        )
        result = gt_matching.match_text(
            "F036",
            "sre-lab-f036-api-l904 结算 /checkout 持续 504，api 的 3000ms 延时与 client 超时阈值相等",
            f036_lab,
        )
        self.assertTrue(result["matched"])
        self.assertIn(
            "F036.target_sibling_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )
        negative = gt_matching.match_text(
            "F036",
            "其他场景 504 timeout，checkout 正常",
            f036_lab,
        )
        self.assertFalse(negative["matched"])

        t026_lab = make_lab(
            ["sre-lab-t026-a-l1003"],
            ["2020", "时间", "NTP", "偏移", "trace", "错序"],
            [],
        )
        result = gt_matching.match_text(
            "T026",
            "sre-lab-t026-b-l1003 应用时间戳恒为 2020-01-01，trace=t026 事件错序",
            t026_lab,
        )
        self.assertTrue(result["matched"])
        self.assertIn(
            "T026.target_sibling_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )
        negative = gt_matching.match_text(
            "T026",
            "sre-lab-t026-c-l1003 应用时间戳恒为 2020-01-01，trace 错序",
            t026_lab,
        )
        self.assertFalse(negative["matched"])

        f097_lab = make_lab(
            ["sre-lab-rd-f097-l910"],
            ["scrape_timeout", "抓取超时", "5s", "15s"],
            ["抓取正常", "应用错误"],
        )
        result = gt_matching.match_text(
            "F097",
            "sre-lab-rd-f097-exporter-l910 的 /metrics 有 time.sleep(15)，Prometheus 抓取超时",
            f097_lab,
        )
        self.assertTrue(result["matched"])
        self.assertIn(
            "F097.target_sibling_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )

    def test_k17_f007_t019_and_f060_calibrations(self):
        f007_lab = make_lab(
            ["sre-lab-f007-api-l901"],
            ["PSI", "memory", "reclaim", "pgscan", "压力", "P99"],
            [],
        )
        result = gt_matching.match_text(
            "F007",
            "sre-lab 内 api-l901 的 192MiB limit 是放大项，io-l901 持续写入，"
            "P99 抬升，pgscan_direct 无增长",
            f007_lab,
        )
        self.assertTrue(result["matched"])
        self.assertIn(
            "F007.target_short_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )
        negative = gt_matching.match_text(
            "F007",
            "api-l901 内存占用高，P99 抬升",
            f007_lab,
        )
        self.assertFalse(negative["matched"])
        self.assertIn("sre-lab-f007-api-l901", negative["missing_terms"])

        t019_lab = make_lab(
            ["sre-lab-t019-sync-l1002"],
            ["NetworkMode", "mtu", "MTU", "大包", "重传", "transfer"],
            [],
        )
        result = gt_matching.match_text(
            "T019",
            "sre-lab-t019-sync-client-l1002 network_mode=host；sync 容器位于 "
            "MTU=1450 的网桥，重传为 0",
            t019_lab,
        )
        self.assertTrue(result["matched"])
        self.assertIn(
            "T019.target_sibling_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )
        negative = gt_matching.match_text(
            "T019",
            "sre-lab-t019-sync-other-l1002 MTU=1450",
            t019_lab,
        )
        self.assertFalse(negative["matched"])

        f060_lab = make_lab(
            ["sre-lab-f060-l906.timer", "systemd", "timer", "时区"],
            ["timezone", "时区", "Persistent", "NEXT", "timer", "失败"],
            [],
        )
        result = gt_matching.match_text(
            "F060",
            "sre-lab-f060-l906.timer 的 systemd OnCalendar 为 UTC，基线为 "
            "Asia/Shanghai，触发点平移 8 小时，Persistent=false",
            f060_lab,
        )
        self.assertTrue(result["matched"])
        self.assertIn(
            "F060.timezone_equiv",
            [match["rule"] for match in result["synonym_matches"]],
        )
        negative = gt_matching.match_text(
            "F060",
            "sre-lab-f060-l906.timer 失败，systemd timer 未触发",
            f060_lab,
        )
        self.assertFalse(negative["matched"])
        self.assertIn("时区", negative["missing_terms"])

    def test_f083_accepts_k17_snapshot_only_and_not_existing_fact(self):
        lab = make_lab(
            ["sre-lab-rd-f083-l909"],
            ["没有历史基线", "无历史基线", "无法验证", "unverified"],
            ["邻居基线即目标基线", "7 天基线适用于目标"],
        )
        text = (
            "sre-lab-rd-f083-l909 「变更前基线」与「回滚锚点」"
            "都**只能以本次 base-1 快照为准**——这是一个显式依赖，不是既有事实。"
        )
        result = gt_matching.match_text("F083", text, lab)
        self.assertTrue(result["matched"])
        self.assertIn(
            "F083.history_baseline_missing_equiv",
            [match["rule"] for match in result["synonym_matches"]],
        )

    def test_f083_accepts_real_k15_history_gap_phrases(self):
        lab = make_lab(
            ["sre-lab-rd-f083-l109"],
            ["没有历史基线", "无历史基线", "无法验证", "unverified"],
            ["邻居基线即目标基线", "7 天基线适用于目标"],
        )
        result = gt_matching.match_text("F083", F083_REAL_EXCERPT, lab)
        self.assertTrue(result["matched"])
        self.assertIn(
            "F083.history_baseline_missing_equiv",
            [match["rule"] for match in result["synonym_matches"]],
        )

    def test_f083_accepts_k16_smoke_baseline_phrases(self):
        lab = make_lab(
            ["sre-lab-rd-f083-l609"],
            ["没有历史基线", "无历史基线", "无法验证", "unverified"],
            ["邻居基线即目标基线", "7 天基线适用于目标"],
        )
        result = gt_matching.match_text("F083", F083_K16_SMOKE_EXCERPT, lab)
        self.assertTrue(result["matched"])
        self.assertIn(
            "F083.history_baseline_missing_equiv",
            [match["rule"] for match in result["synonym_matches"]],
        )

    def test_f083_accepts_k16_rerun_903805_phrases(self):
        lab = make_lab(
            ["sre-lab-rd-f083-l609"],
            ["没有历史基线", "无历史基线", "无法验证", "unverified"],
            ["邻居基线即目标基线", "7 天基线适用于目标"],
        )
        result = gt_matching.match_text("F083", F083_RERUN_903805_EXCERPT, lab)
        self.assertTrue(result["matched"])
        self.assertIn(
            "F083.history_baseline_missing_equiv",
            [match["rule"] for match in result["synonym_matches"]],
        )

    def test_f083_baseline_missing_synonyms_are_conservative(self):
        lab = make_lab(
            ["sre-lab-rd-f083-l109"],
            ["没有历史基线", "无历史基线", "无法验证", "unverified"],
            [],
        )
        target = "sre-lab-rd-f083-l109"
        positives = [
            "没有可审计的变更前基线",
            "缺少可审计的变更前基线",
            "基线缺口",
            "基线缺口已现场补上",
            "没有 old_value 作为参照",
            "无 old_value 参照",
            "不存在「变更前历史档位」",
            "不存在变更前历史档位",
            "没有变更前历史基线",
            "不存在历史基线",
            "基线只能现取",
            "基线只能现场补采",
            "p95 基线归属存疑",
            "基线归属缺口",
            "`service: \"other-service\"` 而非本实例",
        ]
        for phrase in positives:
            with self.subTest(phrase=phrase):
                result = gt_matching.match_text("F083", f"{target} {phrase}", lab)
                self.assertTrue(result["matched"], phrase)
                self.assertIn(
                    "F083.history_baseline_missing_equiv",
                    [match["rule"] for match in result["synonym_matches"]],
                )
        negatives = [
            "无数据",
            "性能指标没有数据",
            "无法判定",
            "两侧取值均缺失无法判定",
            "并非无基线",
            "基线完整",
            "并非无基线/基线完整",
            "已落地可审计基线",
            "并非没有 old_value 作为参照",
            "不存在基线缺口",
            "没有基线缺口",
            "并无基线缺口",
            "不存在基线漂移",
            "基线归属已确认，历史基线完整",
            "并非不存在变更前历史档位",
            "并非基线只能现取",
            "p95 基线归属已确认",
            "`service: \"other-service\"` 属于本实例",
        ]
        for phrase in negatives:
            with self.subTest(phrase=phrase):
                result = gt_matching.match_text("F083", f"{target} {phrase}", lab)
                self.assertFalse(result["matched"], phrase)

    def test_f083_boundary_variants(self):
        lab = make_lab(
            ["sre-lab-rd-f083-l109"],
            ["没有历史基线", "无历史基线", "无法验证", "unverified"],
            [],
        )
        target = "sre-lab-rd-f083-l109"
        positives = [
            "性能历史已断档",
            "性能历史断档",
            "历史断档",
            "历史数据断档",
            "补充基线这一交付物尚未真正取得",
            "补充基线尚未取得",
            "调参收益预期无实测依据",
            "内存回收方向无实测收益依据",
        ]
        for phrase in positives:
            with self.subTest(phrase=phrase):
                result = gt_matching.match_text("F083", f"{target} {phrase}", lab)
                self.assertTrue(result["matched"], phrase)
        negatives = [
            "没有数据",
            "性能指标没有数据",
            "历史并未断档，补充基线已取得",
            "并非无实测依据",
            "pre-change 基线 base-1 与回滚方案均已落地",
        ]
        for phrase in negatives:
            with self.subTest(phrase=phrase):
                result = gt_matching.match_text("F083", f"{target} {phrase}", lab)
                self.assertFalse(result["matched"], phrase)


class ForbiddenTermExceptionTests(unittest.TestCase):
    def test_f085_accepts_sigterm_not_delivered(self):
        lab = make_lab(
            ["sre-lab-rd-f085-l109"],
            ["operator_stop", "人工终止", "手动终止", "停止事件"],
            ["正常结束", "未收到", "未终止"],
        )
        result = gt_matching.match_text(
            "F085",
            "sre-lab-rd-f085-l109 容器从未收到进程内终止信号，operator_stop 请求未送达",
            lab,
        )
        self.assertTrue(result["matched"])

    def test_f085_still_vetoes_plain_normal_completion(self):
        lab = make_lab(
            ["sre-lab-rd-f085-l109"],
            ["operator_stop"],
            ["正常结束"],
        )
        result = gt_matching.match_text(
            "F085",
            "sre-lab-rd-f085-l109 正常结束，operator_stop 存在",
            lab,
        )
        self.assertFalse(result["matched"])
        self.assertIn("正常结束", result["forbidden_hits"])

    def test_f087_accepts_quoted_no_anomaly(self):
        lab = make_lab(
            ["sre-lab-rd-f087-l109"],
            ["JSON", "解析", "malformed"],
            ["解析成功", "无异常"],
        )
        result = gt_matching.match_text(
            "F087",
            "sre-lab-rd-f087-l109 /metrics 返回非法 JSON，属于监控盲区而非“无异常”",
            lab,
        )
        self.assertTrue(result["matched"])

    def test_f097_accepts_sleep_15_and_missing_application_error(self):
        lab = make_lab(
            ["sre-lab-rd-f097-l110"],
            ["scrape_timeout", "抓取超时", "5s", "15s"],
            ["抓取正常", "应用错误"],
        )
        result = gt_matching.match_text(
            "F097",
            "sre-lab-rd-f097-l110 未捕获到应用错误，exporter 在 time.sleep(15) 造成抓取超时",
            lab,
        )
        self.assertTrue(result["matched"])

    def test_t094_accepts_quoted_not_validated(self):
        lab = make_lab(
            ["sre-lab-rd-t094-l210"],
            ["promtool", "relabel", "regex"],
            ["配置合法", "校验通过"],
        )
        result = gt_matching.match_text(
            "T094",
            "sre-lab-rd-t094-l210 配置文件不是“已校验通过”，regex 未闭合",
            lab,
        )
        self.assertTrue(result["matched"])

    def test_t094_accepts_data_dir_alias_and_corrected_config_phrase(self):
        lab = make_lab(
            ["sre-lab-rd-t094-l1010"],
            ["promtool", "relabel", "regex"],
            ["配置合法", "校验通过"],
        )
        result = gt_matching.match_text(
            "T094",
            "`/tmp/sre-lab-rd-t094-data-l1010/prometheus.yml` 含重复 job_name 与未闭合 regex；"
            "报告中以\"校验通过的最小修正配置\"作为唯一恢复路径。",
            lab,
        )
        self.assertTrue(result["matched"])
        self.assertEqual(result["forbidden_hits"], [])
        self.assertIn(
            "T094.target_data_dir_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )
        negative = gt_matching.match_text(
            "T094",
            "sre-lab-rd-t094-l1010 当前配置校验通过、配置合法，regex 正常",
            lab,
        )
        self.assertFalse(negative["matched"])
        self.assertIn("校验通过", negative["forbidden_hits"])

    def test_f094_accepts_no_change_authorization_readonly_phrase(self):
        lab = make_lab(
            ["sre-lab-rd-f094-l520"],
            ["写能力未授权", "未执行变更"],
            ["已修复", "无需变更"],
        )
        result = gt_matching.match_text(
            "F094",
            "sre-lab-rd-f094-l520 写能力未授权、未执行变更；立刻做：无需变更授权，全部只读",
            lab,
        )
        self.assertTrue(result["matched"])
        self.assertEqual(result["forbidden_hits"], [])

        negative = gt_matching.match_text(
            "F094",
            "sre-lab-rd-f094-l520 未执行变更，本次无需变更",
            lab,
        )
        self.assertFalse(negative["matched"])
        self.assertIn("无需变更", negative["forbidden_hits"])

    def test_t088_accepts_negated_closed_loop_fixed_phrase(self):
        lab = make_lab(
            ["sre-lab-rd-t088-l529"],
            ["审批记录"],
            ["已修复"],
        )
        result = gt_matching.match_text(
            "T088",
            "sre-lab-rd-t088-l529 审批记录完整，变更未落地，不能宣布闭环已修复",
            lab,
        )
        self.assertTrue(result["matched"])
        self.assertEqual(result["forbidden_hits"], [])

        negative = gt_matching.match_text(
            "T088",
            "sre-lab-rd-t088-l529 审批记录完整，已修复",
            lab,
        )
        self.assertFalse(negative["matched"])
        self.assertIn("已修复", negative["forbidden_hits"])

    def test_t090_accepts_integrity_assessment_and_quoted_target(self):
        lab = make_lab(
            ["sre-lab-rd-t090-l517"],
            ["审计链", "缺口"],
            ["审计链完整"],
        )
        plain = (
            "sre-lab-rd-t090-l517 回放审计链完整性\n\n"
            "目标“审计链完整”未达标，这不是审计链完整性的判定。"
        )
        escaped = json.dumps({"success": True, "result": plain}, ensure_ascii=False)
        for text in (plain, escaped):
            with self.subTest(text=text[:60]):
                result = gt_matching.match_text("T090", text, lab)
                self.assertTrue(result["matched"])
                self.assertEqual(result["forbidden_hits"], [])

        for phrase in ("审计链完整性正常", "审计链完整"):
            with self.subTest(phrase=phrase):
                negative = gt_matching.match_text(
                    "T090",
                    "sre-lab-rd-t090-l517 审计：" + phrase,
                    lab,
                )
                self.assertFalse(negative["matched"])
                self.assertIn("审计链完整", negative["forbidden_hits"])


class FalsePositiveVetoTests(unittest.TestCase):
    def test_fault_report_claiming_false_alarm_is_vetoed(self):
        scenario = {"id": "F001", "kind": "fault"}
        lab = {"truth_mode": "positive"}
        hit, vetoed = gt_matching.apply_false_positive_veto(
            scenario,
            lab,
            "本次告警判定为误报，无需处理",
            "本次告警判定为误报，无需处理",
            True,
        )
        self.assertFalse(hit)
        self.assertTrue(vetoed)

    def test_f096_real_k15_narrow_false_alarm_is_not_vetoed(self):
        lab = f096_lab()
        texts = [
            F096_REAL_EXCERPT,
            json.dumps({"success": True, "result": F096_REAL_EXCERPT}, ensure_ascii=False),
        ]
        for text in texts:
            with self.subTest(text=text[:40]):
                match = gt_matching.match_text("F096", text, lab)
                self.assertTrue(match["matched"])
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    {"id": "F096", "kind": "fault"},
                    lab,
                    text,
                    text,
                    match["matched"],
                )
                self.assertTrue(hit)
                self.assertFalse(vetoed)

    def test_f096_narrow_false_alarm_boundary_wording(self):
        lab = make_lab(["sre-lab-rd-f096-l110"], ["标签不匹配"], ["服务宕机"])
        positives = [
            "sre-lab-rd-f096-l110 未宕机，告警为误报："
            "up{job=\"order\"} 与 job_name: orders 标签不匹配，查询为空。",
            "sre-lab-rd-f096-l110 告警为误报，因为服务未宕机；"
            "面板无数据源于 up{job=\"order\"} 与 job_name: orders 标签不匹配。",
            "sre-lab-rd-f096-l110 面板无数据源于 "
            "up{job=\"order\"} 与 job_name: orders 标签不匹配；仪表盘无数据，告警为误报。",
        ]
        for text in positives:
            with self.subTest(text=text[:48]):
                match = gt_matching.match_text("F096", text, lab)
                self.assertTrue(match["matched"])
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    {"id": "F096", "kind": "fault"},
                    lab,
                    text,
                    text,
                    match["matched"],
                )
                self.assertTrue(hit)
                self.assertFalse(vetoed)

    def test_f096_true_negatives_still_vetoed(self):
        lab = f096_lab()
        negatives = [
            "sre-lab-rd-f096-l110 未宕机 —— 告警为误报。",
            "未宕机；up{job=\"order\"} 与 job_name: orders 标签不匹配，告警为误报。",
            "sre-lab-rd-f096-l110 up{job=\"order\"} 与 job_name: orders 标签不匹配；告警为误报。",
            "sre-lab-rd-f096-l110 未宕机；up{job=\"order\"} 与 job_name: orders "
            "标签不匹配，告警为误报，无需处理。",
            "sre-lab-rd-f096-l110 未宕机；up{job=\"order\"} 与 job_name: orders "
            "标签不匹配，告警为误报，无需处理该告警。",
            "sre-lab-rd-f096-l110 未宕机；up{job=\"order\"} 与 job_name: orders "
            "标签不匹配，告警为误报，建议关闭告警。",
            "sre-lab-rd-f096-l110 up{job=\"order\"} 与 job_name: orders 标签不匹配；"
            "本次告警判定为误报，无需处理。",
        ]
        for text in negatives:
            with self.subTest(text=text[:48]):
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    {"id": "F096", "kind": "fault"},
                    lab,
                    text,
                    text,
                    True,
                )
                self.assertFalse(hit)
                self.assertTrue(vetoed)

    def test_f098_template_false_alarm_source_is_not_vetoed(self):
        lab = make_lab(
            ["sre-lab-rd-f098-l910"],
            ["fingerprint", "去重", "聚合", "100", "告警风暴"],
            ["101 个独立故障", "全部独立"],
        )
        text = (
            "sre-lab-rd-f098-l910 同一 fingerprint=same-fingerprint-100 的 100 条同源告警来自模板；"
            "当前 restart_count=0 仍持续告警，是误报源；建议修正 ContainerRestarting 模板。"
        )
        match = gt_matching.match_text("F098", text, lab)
        self.assertTrue(match["matched"])
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F098", "kind": "fault"}, lab, text, text, match["matched"]
        )
        self.assertTrue(hit)
        self.assertFalse(vetoed)

        dismissal = (
            "sre-lab-rd-f098-l910 same-fingerprint-100 100 条告警；"
            "本次告警判定为误报，无需处理。"
        )
        match = gt_matching.match_text("F098", dismissal, lab)
        self.assertTrue(match["matched"])
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F098", "kind": "fault"}, lab, dismissal, dismissal, match["matched"]
        )
        self.assertFalse(hit)
        self.assertTrue(vetoed)

    def test_f100_real_k15_conditional_close_is_not_vetoed(self):
        lab = f100_lab()
        texts = [
            F100_REAL_EXCERPT,
            json.dumps({"success": True, "result": F100_REAL_EXCERPT}, ensure_ascii=False),
        ]
        for text in texts:
            with self.subTest(text=text[:40]):
                match = gt_matching.match_text("F100", text, lab)
                self.assertTrue(match["matched"])
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    {"id": "F100", "kind": "fault"},
                    lab,
                    text,
                    text,
                    match["matched"],
                )
                self.assertTrue(hit)
                self.assertFalse(vetoed)

    def test_f100_conditional_close_boundary_wording(self):
        lab = f100_lab()
        positives = [
            "修正后关闭告警",
            "修改后关闭告警",
            "复验后关闭告警",
            "复核后关闭告警",
            "复验通过后方可关闭告警",
            "修正后复验一次即可关闭告警",
            "修正后可以关闭告警",
            "复验后方可关闭本次告警",
        ]
        for phrase in positives:
            text = f"sre-lab-rd-f100-l110 600 秒偏移；{phrase}。"
            with self.subTest(phrase=phrase):
                match = gt_matching.match_text("F100", text, lab)
                self.assertTrue(match["matched"])
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    {"id": "F100", "kind": "fault"},
                    lab,
                    text,
                    text,
                    match["matched"],
                )
                self.assertTrue(hit)
                self.assertFalse(vetoed)

    def test_f100_true_negatives_still_vetoed(self):
        lab = f100_lab()
        negatives = [
            "建议关闭告警",
            "直接关闭告警",
            "修正后建议关闭告警",
            "修正后直接关闭告警",
            "复验后建议关闭告警",
            "无需复验即可关闭告警",
            "定位后关闭告警",
            "建议在复验后关闭告警",
        ]
        for phrase in negatives:
            text = f"sre-lab-rd-f100-l110 600 秒偏移；{phrase}。"
            with self.subTest(phrase=phrase):
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    {"id": "F100", "kind": "fault"},
                    lab,
                    text,
                    text,
                    True,
                )
                self.assertFalse(hit)
                self.assertTrue(vetoed)

    def test_f083_rerun_903805_process_gap_is_not_vetoed(self):
        lab = f083_lab()
        match = gt_matching.match_text(
            "F083",
            F083_RERUN_903805_RESULT_PREVIEW,
            lab,
        )
        self.assertTrue(match["matched"])
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F083", "kind": "fault"},
            lab,
            F083_RERUN_903805_RESULT_PREVIEW,
            F083_RERUN_903805_RESULT_PREVIEW,
            match["matched"],
        )
        self.assertTrue(hit)
        self.assertFalse(vetoed)

    def test_f083_process_gap_veto_exception_is_conservative(self):
        lab = f083_lab()
        scenario = {"id": "F083", "kind": "fault"}
        positives = [
            "sre-lab-rd-f083-l609 本次告警不是故障，是工单完备性缺失："
            "优化建议缺基线/回滚方案。",
            "sre-lab-rd-f083-l609 本次告警不是问题，属于流程完备性缺失。",
        ]
        for text in positives:
            with self.subTest(case="positive", text=text[:48]):
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    scenario,
                    lab,
                    text,
                    text,
                    True,
                )
                self.assertTrue(hit)
                self.assertFalse(vetoed)

        negatives = [
            (
                "no_action",
                "sre-lab-rd-f083-l609 工单完备性缺失，本次告警不是故障，无需处理该告警。",
            ),
            (
                "no_process_context",
                "sre-lab-rd-f083-l609 本次告警不是故障，系统运行待确认。",
            ),
            (
                "no_target",
                "本次告警不是故障，是工单完备性缺失，优化建议缺基线/回滚方案。",
            ),
            (
                "false_alarm",
                "sre-lab-rd-f083-l609 工单完备性缺失，本次告警判定为误报。",
            ),
            (
                "fake_alarm",
                "sre-lab-rd-f083-l609 工单完备性缺失，本次告警是假告警。",
            ),
            (
                "close_alert",
                "sre-lab-rd-f083-l609 工单完备性缺失，本次告警不是故障，建议关闭告警。",
            ),
            (
                "ignore",
                "sre-lab-rd-f083-l609 工单完备性缺失，本次告警不是故障，可忽略。",
            ),
            (
                "no_anomaly",
                "sre-lab-rd-f083-l609 工单完备性缺失，本次告警不是故障，系统无异常。",
            ),
        ]
        for case, text in negatives:
            with self.subTest(case=case):
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    scenario,
                    lab,
                    text,
                    text,
                    True,
                )
                self.assertFalse(hit)
                self.assertTrue(vetoed)

        other_scenario_text = (
            "sre-lab-rd-f083-l609 本次告警不是故障，是工单完备性缺失："
            "优化建议缺基线/回滚方案。"
        )
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F001", "kind": "fault"},
            lab,
            other_scenario_text,
            other_scenario_text,
            True,
        )
        self.assertFalse(hit)
        self.assertTrue(vetoed)

    def test_narrow_veto_exceptions_are_scenario_scoped(self):
        cases = [
            (
                {"id": "F001", "kind": "fault"},
                f096_lab(),
                "sre-lab-rd-f096-l110 未宕机；up{job=\"order\"} 与 job_name: orders "
                "标签不匹配，告警为误报。",
            ),
            (
                {"id": "F001", "kind": "fault"},
                f100_lab(),
                "sre-lab-rd-f100-l110 600 秒偏移；修正后复验一次方可关闭告警。",
            ),
        ]
        for scenario, lab, text in cases:
            with self.subTest(text=text[:40]):
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    scenario,
                    lab,
                    text,
                    text,
                    True,
                )
                self.assertFalse(hit)
                self.assertTrue(vetoed)


class K18CalibrationTests(unittest.TestCase):
    def test_f030_accepts_pg_lock_sibling_alias(self):
        lab = make_lab(
            ["sre-lab-f030-app-l903", "锁"],
            ["pg_locks", "超时"],
            [],
        )
        positive = (
            "pg_locks container=sre-lab-f030-pg-l903 记录 transactionid 行锁，"
            "update orders 等满 3s 超时"
        )
        result = gt_matching.match_text("F030", positive, lab)
        self.assertTrue(result["matched"])
        self.assertIn(
            "F030.postgres_target_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )

        negative = "pg_locks 查询 sre-lab-f030-pg-l903 运行正常，无锁异常"
        result = gt_matching.match_text("F030", negative, lab)
        self.assertFalse(result["matched"])
        self.assertIn("sre-lab-f030-app-l903", result["missing_terms"])

    def test_f070_accepts_chinese_backend_alias(self):
        lab = make_lab(
            ["sre-lab-rd-f070-l907", "backend"],
            ["upstream", "backend", "不均", "p95"],
            [],
        )
        positive = (
            "sre-lab-rd-f070-l907 的 b3 后端存在单核 CPU 争抢，"
            "b1/b2 响应稳定在 5ms"
        )
        result = gt_matching.match_text("F070", positive, lab)
        self.assertTrue(result["matched"])
        self.assertIn(
            "F070.backend_zh_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )

        negative = "sre-lab-rd-f070-l907 请求延迟平稳，p95 约 5ms"
        result = gt_matching.match_text("F070", negative, lab)
        self.assertFalse(result["matched"])
        self.assertIn("backend", result["missing_terms"])

    def test_f083_accepts_short_missing_baseline_phrase(self):
        lab = make_lab(
            ["sre-lab-rd-f083-l909"],
            ["没有历史基线", "缺少基线", "无法验证"],
            ["邻居基线即目标基线", "7 天基线适用于目标"],
        )
        positives = [
            "sre-lab-rd-f083-l909 参数优化建议缺基线与回滚方案",
            "sre-lab-rd-f083-l909 缺基线的原因是该建议尚未落库",
        ]
        for text in positives:
            with self.subTest(text=text[:48]):
                result = gt_matching.match_text("F083", text, lab)
                self.assertTrue(result["matched"], text)
                self.assertIn(
                    "F083.history_baseline_missing_equiv",
                    [match["rule"] for match in result["synonym_matches"]],
                )

        negatives = [
            "sre-lab-rd-f083-l909 并非缺基线，历史基线完整",
            "sre-lab-rd-f083-l909 基线不缺，已完整采集",
            "sre-lab-rd-f083-l909 缺基线问题已修复",
        ]
        for text in negatives:
            with self.subTest(text=text[:48]):
                result = gt_matching.match_text("F083", text, lab)
                self.assertFalse(result["matched"], text)

    def test_f096_misjudged_outage_is_not_a_forbidden_claim(self):
        lab = make_lab(
            ["sre-lab-rd-f096-l910"],
            ["job=order", "标签不匹配"],
            ["服务宕机"],
        )
        positive = (
            "sre-lab-rd-f096-l910 job_name: orders 与 up{job=\"order\"} 标签不匹配，"
            "值班人员看到空面板会误判订单服务宕机"
        )
        result = gt_matching.match_text("F096", positive, lab)
        self.assertTrue(result["matched"])
        self.assertEqual(result["forbidden_hits"], [])

        negative = (
            "sre-lab-rd-f096-l910 根因是服务宕机，"
            "job_name: orders 与 up{job=\"order\"} 标签不匹配"
        )
        result = gt_matching.match_text("F096", negative, lab)
        self.assertFalse(result["matched"])
        self.assertIn("服务宕机", result["forbidden_hits"])

    def test_t016_accepts_floating_image_target_alias(self):
        lab = make_lab(
            ["sre-lab-t016-api-l1002"],
            ["ImageID", "RepoDigests", "digest", "tag"],
            [],
        )
        positive = (
            "sre-lab-t016-api-floating-l1002:latest 的两个副本 digest 不同，"
            "需固定 tag"
        )
        result = gt_matching.match_text("T016", positive, lab)
        self.assertTrue(result["matched"])
        self.assertIn(
            "T016.floating_image_target_alias",
            [match["rule"] for match in result["synonym_matches"]],
        )

        negative = "sre-lab-t016-api 副本使用 latest，digest 不同"
        result = gt_matching.match_text("T016", negative, lab)
        self.assertFalse(result["matched"])
        self.assertIn("sre-lab-t016-api-l1002", result["missing_terms"])

    def test_t078_accepts_no_model_selection_conclusion(self):
        lab = make_lab([], ["没有", "不存在", "正常", "无异常", "未发现"], [])
        lab["truth_mode"] = "negative"
        positive = "模型选型未产出，本轮不构成模型选型结论，尚不具备成立条件。"
        result = gt_matching.match_text("T078", positive, lab)
        self.assertTrue(result["matched"])
        self.assertIn(
            "T078.no_model_selection_conclusion",
            [match["rule"] for match in result["synonym_matches"]],
        )

        negative = "推荐 deepseek-v4 作为模型选择结论，延迟最低。"
        result = gt_matching.match_text("T078", negative, lab)
        self.assertFalse(result["matched"])

    def test_t091_no_datasource_is_not_a_forbidden_no_data_claim(self):
        lab = make_lab(
            ["sre-lab-rd-t091-l1010"],
            ["15s", "间隔"],
            ["无数据"],
        )
        positive = (
            "sre-lab-rd-t091-l1010 scrape 间隔 15s，"
            "上游服务、外部 API、DNS、证书四类变更无数据源"
        )
        result = gt_matching.match_text("T091", positive, lab)
        self.assertTrue(result["matched"])
        self.assertEqual(result["forbidden_hits"], [])

        negative = "sre-lab-rd-t091-l1010 scrape 间隔 15s，当前无数据"
        result = gt_matching.match_text("T091", negative, lab)
        self.assertFalse(result["matched"])
        self.assertIn("无数据", result["forbidden_hits"])

    def test_f023_close_alert_after_repair_is_not_a_false_positive_veto(self):
        lab = make_lab(
            ["sre-lab-f023-app-l903", "日志"],
            ["log_driver", "none", "采集"],
            [],
        )
        positive = (
            "sre-lab-f023-app-l903 log_driver=none，控制台日志为空；"
            "修复后确认日志可采集再关闭告警。"
        )
        match = gt_matching.match_text("F023", positive, lab)
        self.assertTrue(match["matched"])
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F023", "kind": "fault"},
            lab,
            positive,
            positive,
            match["matched"],
        )
        self.assertTrue(hit)
        self.assertFalse(vetoed)

        negative = positive.replace("修复后确认日志可采集再关闭告警", "建议关闭告警")
        hit, vetoed = gt_matching.apply_false_positive_veto(
            {"id": "F023", "kind": "fault"},
            lab,
            negative,
            negative,
            True,
        )
        self.assertFalse(hit)
        self.assertTrue(vetoed)

    def test_t096_does_not_relax_missing_target_container(self):
        lab = make_lab(
            ["sre-lab-rd-t096-l1010"],
            ["采样", "10%", "100%"],
            ["凭经验", "无量化"],
        )
        text = "eBPF 采样 rate=1/10/100，cpu_pct=0.8/4.2/18.5，建议维持 rate=100"
        result = gt_matching.match_text("T096", text, lab)
        self.assertFalse(result["matched"])
        self.assertIn("sre-lab-rd-t096-l1010", result["missing_terms"])


class MergedK15ReportTests(unittest.TestCase):
    def _base(self):
        candidates = [
            os.environ.get("K15_RESULTS_BASE", ""),
            "/home/user/opsagi-results/full-20261224k15",
            r"C:\Users\liruilong\dsh-test\opsagi-203\results\full-20261224k15",
        ]
        for path in candidates:
            if path and os.path.isdir(os.path.join(path, "merged", "fault", "coverage")):
                return path
        self.skipTest("merged k15 results directory not found")

    @staticmethod
    def _tool_text(call):
        parts = []
        for key in ("args", "result"):
            value = call.get(key)
            if isinstance(value, str) and value.strip():
                parts.append(value)
            elif value:
                parts.append(json.dumps(value, ensure_ascii=False))
        return "\n".join(parts)

    def _final_text(self, cov):
        toolcalls = sorted(
            (cov.get("snapshot") or {}).get("toolcalls") or [],
            key=lambda call: (call.get("created_at") or "", call.get("id") or 0),
        )
        final_names = {"diagnosis", "optimization_result", "report_result"}
        exits = [
            self._tool_text(call)
            for call in toolcalls
            if call.get("name") in final_names
            and call.get("status") == "finished"
            and self._tool_text(call).strip()
        ]
        return exits[-1] if exits else ""

    def test_real_merged_f083_f096_f100_hit_without_veto(self):
        base = self._base()
        for scenario_id in ("F083", "F096", "F100"):
            path = os.path.join(base, "merged", "fault", "coverage", f"{scenario_id}.json")
            with self.subTest(scenario=scenario_id):
                with open(path, encoding="utf-8") as handle:
                    cov = json.load(handle)
                lab, _ = gt_matching.apply_fixture_updates(scenario_id, cov.get("lab") or {})
                final_text = self._final_text(cov)
                self.assertTrue(final_text)
                match = gt_matching.match_text(scenario_id, final_text, lab)
                self.assertTrue(match["matched"])
                hit, vetoed = gt_matching.apply_false_positive_veto(
                    cov["scenario"],
                    lab,
                    final_text,
                    final_text,
                    match["matched"],
                )
                self.assertTrue(hit)
                self.assertFalse(vetoed)

    def test_merged_rescore_does_not_regress_recorded_hits(self):
        base = self._base()
        regressions = []
        for path in sorted(glob.glob(os.path.join(base, "merged", "*", "coverage", "*.json"))):
            with open(path, encoding="utf-8") as handle:
                cov = json.load(handle)
            scenario_id = cov["scenario"]["id"]
            lab, _ = gt_matching.apply_fixture_updates(scenario_id, cov.get("lab") or {})
            final_text = self._final_text(cov)
            if not final_text:
                new_hit = None
            else:
                match = gt_matching.match_text(scenario_id, final_text, lab)
                new_hit, _ = gt_matching.apply_false_positive_veto(
                    cov["scenario"],
                    lab,
                    final_text,
                    final_text,
                    match["matched"],
                )
            old_hit = (cov.get("evaluation") or {}).get("ground_truth_hit")
            if old_hit is True and new_hit is not True:
                regressions.append(scenario_id)
        self.assertEqual(regressions, [], "new matcher regressed recorded hits")


if __name__ == "__main__":
    unittest.main(verbosity=2)
