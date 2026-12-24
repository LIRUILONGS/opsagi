#!/usr/bin/env python3
"""Offline tests for the scenario-scoped k15 ground-truth matcher."""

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


if __name__ == "__main__":
    unittest.main(verbosity=2)
