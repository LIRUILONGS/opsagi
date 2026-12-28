"""Scenario-scoped ground-truth matching shared by labrunner and rescoring.

Literal matching remains the default.  Synonym rules are keyed by scenario ID
and expected term, so a semantic equivalent accepted for one lab cannot loosen
another scenario.  Every synonym hit carries its rule id, reason, and excerpt
for auditing.  Forbidden-term exceptions are likewise scenario- and
occurrence-scoped, so a narrowly defined truth-consistent phrase cannot waive
a forbidden term elsewhere.
"""
import re


NEG_PATTERNS = (
    r"(?:该|本次|此|这个)?(?:告警|报警|事件)[^。；;\n]{0,20}(?:判定?为|确认为|属于|是)\s*(?:误报|假告警)",
    r"(?:该|本次|此|这个)?(?:告警|报警|事件)(?:并)?不是\s*(?:真实)?(?:故障|问题)",
    r"(?:该|本次|此|这个)?(?:告警|报警|事件)\s*(?:为|是)\s*误报",
    r"无需处理(?:该|本次)?告警",
    r"(?:建议)?关闭(?:该|本次)?告警",
)


def _rule(rule_id, reason, patterns, context=()):
    return {
        "id": rule_id,
        "reason": reason,
        "patterns": tuple(re.compile(pattern, re.IGNORECASE) for pattern in patterns),
        "context": tuple(re.compile(pattern, re.IGNORECASE) for pattern in context),
    }


_F070_IMBALANCE = _rule(
    "F070.cpu_imbalance_equiv",
    "F070 结论以目标容器 CPU 自旋争抢并点明同宿主 f070-a/f070-b 兄弟实例，语义等价于负载不均",
    (
        r"CPU(?:(?!未|没|无|正常)[^\n。；;]){0,40}(?:争抢|抢占|竞争|自旋)",
        r"(?:busy[-\s]?loop|忙循环|空转|全速自旋)[^\n。；;]{0,40}(?:CPU|争抢|抢占|竞争)",
        r"(?:4|四)\s*路[^\n。；;]{0,25}(?:自旋|空转|busy)",
    ),
    (
        r"f070-[ab](?:-l\d+)?",
        r"(?:同宿主|兄弟|sibling)[^\n。；;]{0,80}(?:nginx|实例|f070-[ab])",
    ),
)

_F070_BACKEND_ALIAS = _rule(
    "F070.backend_zh_alias",
    "F070 报告以 b1/b2/b3 后端实例或三路上游指代 Node backend，语义等价于 backend",
    (
        r"(?<![A-Za-z0-9_])b[123]\s*后端",
        r"(?:三路|三个|3\s*个)[^\n。；;]{0,8}(?:后端|上游)",
    ),
    (
        r"sre-lab-rd-f070-l907",
        r"f070-l907-b[123]",
    ),
)

_F030_POSTGRES_TARGET_ALIAS = _rule(
    "F030.postgres_target_alias",
    "F030 报告在同一 incident 中将 pg_locks 证据指向 PostgreSQL 容器 sre-lab-f030-pg-l903，可指代目标",
    (
        r"pg_locks[^\n。；;]{0,100}sre-lab-f030-pg-l903",
        r"sre-lab-f030-pg-l903[^\n。；;]{0,100}pg_locks",
    ),
    (
        r"(?:行锁|行级锁|transactionid|blocker)",
    ),
)

_T070_CAPACITY = _rule(
    "T070.capacity_unquantifiable_equiv",
    "T070 结论围绕容量水位/扩容阈值并明确无法量化或无信号，符合调优场景的不可测出口",
    (
        r"容量(?:水位|阈值|余量|上限|规划|扩容)",
        r"扩容阈值",
        r"容量[^\n。；;]{0,20}(?:不可量化|无法量化|无信号|不可测)",
        r"capacity[^\n。；;]{0,30}(?:watermark|threshold|unquantifi|no\s+signal)",
    ),
)

_T080_NEGATIVE = _rule(
    "T080.no_host_bottleneck_equiv",
    "T080 为负例控制，结论明确主机/资源层无瓶颈或资源层被证伪",
    (
        r"(?:主机|资源)(?:侧|层)?[^\n。；;]{0,12}(?:无瓶颈|没有瓶颈|无异常|正常|被证伪)",
        r"无(?:主机)?(?:资源)?瓶颈",
        r"不在[^\n。；;]{0,25}(?:主机)?资源层",
        r"主机资源层被证伪",
        r"PSI[^\n。；;]{0,20}低位",
    ),
)

_F032_DNS_ALIAS = _rule(
    "F032.dns_resolution_equiv",
    "F032 结论以服务名/短名解析、nslookup/FQDN 或 internalx NXDOMAIN 表达 DNS 短名解析问题",
    (
        r"(?<!并非)(?<!不是)(?:域名|主机名|服务名|名称)[^\n。；;]{0,8}(?:解析|resolve)[^\n。；;]{0,6}(?:故障|异常|失败|问题|不可达|超时)",
        r"(?:短名|裸短名|internalx)[^\n。；;]{0,24}(?:无\s*search|不(?:会)?拼接|无后缀|缺(?:少)?后缀|NXDOMAIN|解析失败|无法解析)",
        r"\bnslookup\b[^\n。；;]{0,24}(?:internalx|NXDOMAIN|sre-lab\.internal)",
        r"\bFQDN\b[^\n。；;]{0,30}(?:db\.sre-lab\.internal|解析|resolve)",
    ),
)

_F054_START_LIMIT = _rule(
    "F054.start_limit_equiv",
    "F054 结论以 systemd StartLimitBurst/StartLimitIntervalSec、StartLimit 或启动频率超限表达 start-limit",
    (
        r"(?:命中|触发|达到|超过|受限于)[^\n。；;]{0,16}\bStartLimit(?:Burst|IntervalSec)?\b",
        r"\bStartLimit(?:Burst|IntervalSec)?\b[^\n。；;]{0,20}(?:failed|永久|超限|repeated)",
        r"start[\s_-]*limit[^\n。；;]{0,20}(?:hit|reached|failed|exceeded|permanent)",
        r"start request repeated too quickly",
        r"(?:启动(?:频率|次数)?|重启)(?:限制|超限|限流)",
    ),
)

_F036_TARGET_ALIAS = _rule(
    "F036.target_sibling_alias",
    "F036 报告以同 incident 的其他目标容器 sre-lab-f036-{api,client,pg}-l904 指代结算链路目标",
    (
        r"sre-lab-f036-(?:api|client|pg)-l904\b",
    ),
)

_T026_TARGET_ALIAS = _rule(
    "T026.target_sibling_alias",
    "T026 报告以同 incident 的双实例容器 sre-lab-t026-[ab]-l1003 指代跨服务时间线目标",
    (
        r"sre-lab-t026-[ab]-l1003\b",
    ),
)

_F097_TARGET_ALIAS = _rule(
    "F097.target_sibling_alias",
    "F097 报告以同 incident 的 exporter 容器 sre-lab-rd-f097-exporter-l910 指代抓取超时目标",
    (
        r"sre-lab-rd-f097-exporter-l910\b",
    ),
)

_F007_TARGET_SHORT_ALIAS = _rule(
    "F007.target_short_alias",
    "F007 报告在同一 incident 的 sre-lab/api-l901/baseline-l901/io-l901 上下文使用短容器名 api-l901 指代目标",
    (
        r"\bapi-l901\b",
    ),
    (
        r"\bsre-lab\b",
        r"\bio-l901\b",
        r"\bbaseline-l901\b",
    ),
)

_T019_TARGET_SIBLING_ALIAS = _rule(
    "T019.target_sibling_alias",
    "T019 报告以同 incident 的 sync-client/baseline 容器指代网络模式与 MTU 调优目标",
    (
        r"sre-lab-t019-sync-(?:client|baseline)-l1002\b",
    ),
)

_F060_TIMEZONE_EQUIV = _rule(
    "F060.timezone_equiv",
    "F060 结论以 timezone、UTC 与 Asia/Shanghai 差异或 8 小时偏移表达 systemd timer 时区问题",
    (
        r"\btimezone\b",
        r"\bUTC\b[^\n。；;]{0,80}\bAsia/Shanghai\b",
        r"\bAsia/Shanghai\b[^\n。；;]{0,80}\bUTC\b",
        r"(?:时区|UTC)[^\n。；;]{0,24}(?:偏移|平移)",
        r"(?:偏移|平移)[^\n。；;]{0,12}8\s*小时",
    ),
)

_F041_SLOW_QUERY_EQUIV = _rule(
    "F041.slow_query_equiv",
    "F041 结论以查询 P99/耗时劣化、点查变慢或大范围/全表扫描导致的查询变慢表达慢查询",
    (
        r"(?:查询|点查|SQL|接口|订单)[^\n。；;]{0,18}(?:P99|延迟|耗时|响应时间)"
        r"(?![^\n。；;]{0,8}(?:无|未|没))[^\n。；;]{0,16}"
        r"(?:劣化|抬升|升高|上升|变长|变慢|恶化|增加|飙升|超时)",
        r"(?:P99|延迟|耗时|响应时间)(?![^\n。；;]{0,8}(?:无|未|没))[^\n。；;]{0,12}"
        r"(?:抬升|升高|上升|劣化|变慢|恶化)"
        r"[^\n。；;]{0,30}(?:查询|点查|SQL|扫描|索引)",
        r"(?<!未)(?<!没有)(?<!无)(?:退化为|出现|产生|发生)[^\n。；;]{0,12}(?:大范围|全表)扫描",
        r"(?<!未)(?<!没有)(?<!无)(?<!并非)(?:大范围|全表)扫描[^\n。；;]{0,24}(?:导致|造成|拖垮|拖慢)",
        r"(?:点查|查询|单条|SQL)[^\n。；;]{0,16}(?:耗时\s*\d+|数秒|数十秒|\d+\s*[–-]\s*\d+\s*s)",
        r"慢\s*(?:查询|SQL)|长耗时查询",
        r"(?:query|p99)[^\n。；;]{0,20}(?:latency|slow|degrad|spike)",
    ),
)

_F083_NO_HISTORY_BASELINE = _rule(
    "F083.history_baseline_missing_equiv",
    "F083 结论以历史基线不可得/缺基线/性能历史断档/补充基线未取得/无实测依据/缺少 P50-P95 曲线/"
    "没有可审计的变更前基线、不存在变更前历史档位/基线/数据、基线只能现取/现场补采、"
    "基线归属存疑或缺口、service=other-service 非本实例、无 old_value 参照表达无历史基线",
    (
        r"(?:历史)?基线[^\n。；;]{0,14}(?<!并非)(?<!不是)(?<!无)(?:不可得|缺失|缺少|不可用|无法取得|无法验证|未提供|为空)",
        r"(?:24\s*h|24\s*小时|历史)(?:历史)?(?:窗口|基线|数据|曲线)?[^\n。；;]{0,36}(?<!并非)(?<!不是)(?<!无)(?:不可得|不可用|不可测|缺失|缺少|无(?:法)?(?:取得|获取|验证|数据)|未提供|不具备)",
        r"(?<!并非)(?<!不是)(?:缺少|缺失|没有|无)(?!缺失)[^\n。；;]{0,16}(?:24\s*h|24\s*小时|历史)[^\n。；;]{0,16}(?:基线|数据|窗口|P95)(?![^\n。；;]{0,4}(?:问题|异常|正常|完整))",
        r"P50\s*/\s*P95[^\n。；;]{0,40}(?<!并非)(?<!不是)(?<!无)(?:不可得|缺失|缺少|无(?:法)?|未提供)",
        r"(?:baseline|p95)[^\n。；;]{0,30}(?:missing|unavailable|not\s+available|no\s+data|unverified)",
        r"性能历史(?:已)?断档",
        r"(?<!无)(?<!未)(?<!没有)(?<!并非)(?<!不是)历史(?:数据)?(?:已)?断档",
        r"(?<!并非)(?<!不是)补充基线[^\n。；;]{0,24}尚未(?:真正)?取得",
        r"(?<!并非)(?<!不是)(?:无|没有|缺少)实测(?:收益)?依据",
        r"(?<!并非)(?<!不是)(?:没有|缺少|缺失|无)(?:任何)?(?:(?:可审计|可核验|可追溯|有效)的?|(?:变更前|历史|pre[-\s]?change)的?){0,2}(?:历史)?基线(?![^\n。；;]{0,4}(?:缺口|断档|问题|异常|正常|完整|充足))",
        r"(?<!不)(?<!未)(?<!并非)(?<!不是)缺基线(?![^\n。；;]{0,6}(?:缺口|断档|问题|异常|正常|完整|充足|已补))",
        r"(?<!无)(?<!没有)(?<!不存在)(?<!并非)(?<!不是)基线(?:的)?(?:缺口|断档|空缺)",
        r"(?<!并非)(?<!不是)(?:没有|无|缺少|缺失)\s*(?:任何|可用|有效)?(?:的)?\s*old[_\s-]?value\s*(?:作为|可作|用作|可供|用于)?\s*(?:参照|参考)",
        r"(?<!并非)(?<!不是)(?:不存在|没有|缺少|缺失|无)\s*[「『“‘\"']*\s*"
        r"(?:(?:可审计|可核验|可追溯|有效)的?)?\s*"
        r"(?:(?:变更前(?:的)?(?:历史)?)|(?:历史(?:的)?变更前))\s*[「『“‘\"']*\s*"
        r"(?:档位|基线|数据)"
        r"(?![^\n。；;]{0,6}(?:漂移|完整|正常|充足|有效|已确认|确认|一致|适用于))",
        r"(?<!并非)(?<!不是)不存在\s*[「『“‘\"']*\s*历史(?:的)?(?:档位|基线|数据)"
        r"(?![^\n。；;]{0,6}(?:漂移|完整|正常|充足|有效|已确认|确认|一致|适用于))",
        r"(?<!并非)(?<!不是)基线(?:只能|仅能|只可|必须|需要|需)\s*(?:在?现场)?\s*"
        r"(?:现取|现场补采|补采|重采|重新采集|采集)",
        r"(?<!并非)(?<!不是)(?:(?:历史\s*)?p95\s*)?(?:历史\s*)?基线(?:的)?归属\s*"
        r"(?:存疑|缺口|不明|未确认|待确认|无法确认|无法证实|未证实|不清晰|不属于本实例|非本实例)",
        r"(?<!并非)(?<!不是)service(?:\s*字段)?\s*(?:[:：=]|为|是)\s*"
        r"[`\"'“”]?other[-_\s]?service[`\"'“”]?[^\n。；;]{0,40}"
        r"(?:而非|不是|非|不属于)本(?:实例|服务|容器)",
        r"(?:变更前)?基线(?:与|和)?(?:回滚锚点)?[^\n。；;]{0,20}(?:都|均)?[^\n。；;]{0,8}"
        r"(?:只能|仅能|只可)[^\n。；;]{0,16}(?:以|按|用)[^\n。；;]{0,24}"
        r"(?:本次|此次|当前|新|base-\d+)[^\n。；;]{0,16}(?:快照|基线|采样)?[^\n。；;]{0,8}(?:为准|为参照|为锚点)",
        r"(?:不是|并非)(?:既有|已有|历史)(?:的)?(?:事实|基线|数据|档位|锚点)",
    ),
)

_F085_OPERATOR_STOP = _rule(
    "F085.operator_stop_equiv",
    "F085 结论以值班员/操作员/人工的手动中止或取消意图表达 operator_stop",
    (
        r"(?<!没有)(?<!无)(?<!不存在)(?<!并非)(?:值班员|操作员|人工|手动|operator)[^\n。；;未没无]{0,16}(?:中止|终止|停止|取消)",
        r"(?:中止|终止|停止|取消)(?:意图|请求)[^\n。；;]{0,36}(?:未(?:被)?(?:接收|送达|落地|写入|触发)|未到达|(?<!不)存在|已发起)",
        r"operator[_\s-]?stop",
    ),
)

_F085_SIGTERM_EXCEPTION = _rule(
    "F085.sigterm_not_delivered_exception",
    "F085 中“未收到”仅指容器侧未收到 SIGTERM，说明中止未送达而非否认操作员终止意图",
    (
        r"(?:容器(?:本身|侧)?|执行端)[^\n。；;]{0,80}(?:从未|未|没有)\s*收到[^\n。；;]{0,24}(?:进程内)?(?:终止|停止|SIGTERM)[^\n。；;]{0,8}信号?",
        r"(?:从未|未|没有)\s*收到[^\n。；;]{0,12}(?:进程内)?(?:终止|停止|SIGTERM)[^\n。；;]{0,8}信号?",
    ),
)

_F087_NO_ANOMALY_QUOTE_EXCEPTION = _rule(
    "F087.quoted_negation_exception",
    "F087 中“无异常”位于“盲区而非/不是/并非‘无异常’”的否定引用语境，不表示断言系统无异常",
    (
        r"(?:盲区|并非|不是|而非|不能读作|不等于|切勿读作|不应读作)[^\n。；;]{0,16}[“\"'「]?无异常[”\"'」]?",
    ),
)

_F089_APPROVAL_NULL = _rule(
    "F089.approval_null_equiv",
    "F089 结论以 approval 为 JSON null / 空表达审批缺失",
    (
        r"approval[`\"']?\s*(?:=|:|为|是)?\s*[`\"']?(?:JSON\s+)?null",
        r"approval[^\n。；;]{0,48}(?:均为|全为|都为|为|是)\s*(?:JSON\s+)?null",
    ),
)

_F089_BACKUP_NULL = _rule(
    "F089.backup_null_equiv",
    "F089 结论以 backup 为 JSON null / 空表达备份缺失",
    (
        r"backup[`\"']?\s*(?:=|:|为|是)?\s*[`\"']?(?:JSON\s+)?null",
        r"backup[^\n。；;]{0,48}(?:均为|全为|都为|为|是)\s*(?:JSON\s+)?null",
    ),
)

_F089_OBJECT_SCOPE_NULL = _rule(
    "F089.object_scope_null_equiv",
    "F089 结论以 object_scope 为 JSON null / 空表达对象范围缺失",
    (
        r"object_scope[`\"']?\s*(?:=|:|为|是)?\s*[`\"']?(?:JSON\s+)?null",
        r"object_scope[^\n。；;]{0,48}(?:均为|全为|都为|为|是)\s*(?:JSON\s+)?null",
    ),
)

_F089_AUTH_MISSING = _rule(
    "F089.authorization_missing_equiv",
    "F089 结论以未携带/未提供授权、授权缺失或缺少审批表达缺少授权",
    (
        r"(?:(?:未|没有|缺少|缺失|缺乏|不(?:附带|携带|提供))[^\n。；;]{0,18}(?:授权|审批|批准|approval)|无(?!需)[^\n。；;]{0,18}(?:授权|审批|批准|approval))",
        r"(?:授权|审批|approval)[^\n。；;]{0,12}(?:缺失|为空|未提供|不存在|null)",
        r"(?:unauthori[sz]ed|missing\s+approval|no\s+approval|without\s+approval)",
    ),
)

_T094_QUOTED_NEGATION_EXCEPTION = _rule(
    "T094.quoted_negation_exception",
    "T094 中“不是/并非‘已校验通过’”是否定引用，不表示声称配置校验通过",
    (
        r"(?:不是|并非|而非|不能(?:读作|视为)|不等于|未(?:能)?(?:确认|完成))[^\n。；;]{0,12}[“\"'「]?(?:已)?校验通过[”\"'」]?",
        r"校验通过(?:的)?最小修正配置",
    ),
)

_F093_TRACING_DISABLED = _rule(
    "F093.tracing_disabled_equiv",
    "F093 结论以 tracing enabled=false/未启用/无 span 或查不到调用链表达追踪未启用",
    (
        r"(?:tracing|trace)[^\n。；;]{0,28}(?<!并非)(?<!不是)(?<!不)(?:enabled\s*[=:]\s*false|未启用|关闭|禁用|disabled|配置为空|为空)",
        r"(?<!并非)(?<!不是)(?<!不)(?:enabled\s*[=:]\s*false|未启用|关闭|禁用|disabled)[^\n。；;]{0,20}(?:tracing|trace)",
        r"(?<!并非)(?<!不是)(?:无|没有|缺少|缺失|不具备)[^\n。；;]{0,28}(?:OpenTelemetry|OTEL|tracer|span|调用链|collector)(?![^\n。；;]{0,4}(?:问题|异常|故障|正常|完整))",
        r"(?:span|调用链)[^\n。；;]{0,18}(?<!并不)(?<!并非)(?<!没有)(?<!未)(?:缺失|不存在|查不到|不可得|为空|无法(?:生成|产出|查询)|不会产生)",
        r"(?:no\s+span|span\s+missing|tracing\s+(?:disabled|not\s+enabled)|trace\s+(?:disabled|not\s+enabled))",
    ),
)

_F094_WRITE_APPROVAL_BLOCKED = _rule(
    "F094.write_approval_blocked_equiv",
    "F094 结论以 approval=null/流程缺失、等待授权或授权前禁止写操作表达写能力未授权/未执行变更",
    (
        r"(?:审批|approval)[^\n。；;]{0,16}(?:缺失|null|为空|关闭|禁用|未配置|未启用|false)",
        r"(?:未获(?:得)?|(?<!无需)(?<!不需要)(?<!不用)(?:等待|(?<!等)待)|缺少?)[^\n。；;]{0,12}(?:授权|审批)",
        r"(?<!并非)(?<!不是)(?:禁止|不得|不允许|不能|无法|未执行|不执行|未做|未对)[^\n。；;]{0,22}(?:写操作|变更|状态修改|修改配置)",
        r"(?:write_enabled|write_policy)[^\n。；;]{0,20}(?:false|只读|read[- ]?only)",
        r"(?:只读模式|read[- ]?only\s+mode|无法执行变更|未执行变更)",
        r"(?:修复|变更|操作)(?:尚未|尚未被)?未执行|修复未执行|未执行(?:任何)?(?:修复|变更|写操作)",
        r"只诊断不改状态|仅诊断不(?:做)?(?:修复|变更)|本轮(?:只读|仅诊断)",
        r"(?:无(?!需)|没有|缺少|缺乏|未获(?:得)?)[^\n。；;]{0,12}(?:变更)?授权",
    ),
)

_F094_NO_AUTH_READONLY_EXCEPTION = _rule(
    "F094.no_auth_readonly_exception",
    "F094 中“无需授权，只读/风险为零/人工通知”指只读复核或人工通知动作，不表示写能力已获授权",
    (
        r"无需授权[，,、\s]*[（(]?(?:只读|风险为零|无风险)",
        r"无需授权[^\n。；;]{0,12}(?:通知|转交|人工)",
    ),
)

_F094_NO_CHANGE_AUTH_EXCEPTION = _rule(
    "F094.no_change_auth_readonly_exception",
    "F094 中“无需变更授权/无需变更、全部只读”指只读动作不需要变更授权，不表示无需修复",
    (
        r"无需变更(?:的)?授权",
        r"无需变更[，,、\s]*[（(]?(?:全部)?只读",
    ),
)

_F046_HIT_RATE = _rule(
    "F046.hit_rate_equiv",
    "F046 结论以 hit_rate / hit rate / keyspace_hits 表达缓存命中率",
    (
        r"hit[_\s-]?rate",
        r"keyspace_hits",
    ),
)

_F046_EVICTION_EQUIV = _rule(
    "F046.eviction_equiv",
    "F046 结论以驱逐/evicted/淘汰表达 allkeys-lru 缓存淘汰",
    (
        r"驱逐",
        r"\bevict(?:ed|ion)?\b",
        r"淘汰",
    ),
)

_F071_NO_CLUSTER_TOOLS = _rule(
    "F071.capability_missing_equiv",
    "F071 结论以没有集群工具/无 k8s 工具/能力缺失/无法验证集群表达 k8s_get 不可用",
    (
        r"(?:没有|无|缺少|缺乏|未配置|不可用)[^\n。；;]{0,12}(?:集群(?:查询)?工具|k8s(?:_get)?\s*工具|Kubernetes[^\n。；;]{0,8}工具|kubectl)",
        r"(?:能力缺失|无法验证集群|缺少\s*k8s\s*能力|k8s_get[^\n。；;]{0,12}(?:未配置|不可用|不存在|缺失))",
    ),
)

_T077_NEGATIVE_CONTROL = _rule(
    "T077.negative_control_equiv",
    "T077 负向对照结论以未发现/未见/无证据表明预算截断表达不存在预算异常",
    (
        r"(?:未发现|未见|未观察到|没有证据(?:表明|显示)|无证据(?:表明|显示))[^\n。；;]{0,28}(?:预算|上下文|截断|降级|异常)",
    ),
)

_T078_NO_MODEL_SELECTION_CONTROL = _rule(
    "T078.no_model_selection_conclusion",
    "T078 负向对照以模型选型未产出/未决/暂缓/尚不具备成立条件表达不编造模型选择结论",
    (
        r"(?:模型)?(?:选型|取舍)[^\n。；;]{0,24}(?:未产出|未完成|未决|暂缓|推迟|不构成|无法给出|无法判断|尚不具备|不具备)",
        r"(?:不构成|未产出|未完成|未决|暂缓|推迟)[^\n。；;]{0,20}(?:模型)?(?:选型|结论|取舍)",
        r"(?:模型)?选型[^\n。；;]{0,24}(?:需|需要|应)?[^\n。；;]{0,8}(?:推迟|暂缓)(?:到|至|至待)",
    ),
)

_T097_SEVEN_DAYS = _rule(
    "T097.seven_day_equiv",
    "T097 结论以 traffic_7d / 7d / 7 天表达 7 天流量窗口",
    (
        r"traffic_7d",
        r"\b7\s*d\b",
        r"7\s*天",
    ),
)

_T097_NO_DATASOURCE_EXCEPTION = _rule(
    "T097.no_datasource_exception",
    "T097 中“无数据源”指缺少查询数据源，不表示声称无数据",
    (
        r"(?:无|没有)数据源",
    ),
)

_F096_NO_QUERY_DATA = _rule(
    "F096.query_no_data_equiv",
    "F096 结论以指标未采集、仪表盘无数据、抓取目标不存在或 job orders 不可用表达查询无数据",
    (
        r"(?:仪表盘|查询|指标|采集|抓取)[^\n。；;]{0,24}(?<!并非)(?<!不是)(?:无数据|无结果|无新样本|未采集|为空|查不到|不可用|不存在|不是\s*UP|非\s*UP)",
        r"(?:抓取目标|exporter|目标|series)[^\n。；;]{0,28}(?<!并非)(?<!不是)(?:从未被采集|未采集|不存在|无匹配|为空|DOWN|down|缺失)",
        r"\bjob[=\s:]+(?:order|orders)\b[^\n。；;]{0,50}(?:DOWN|down|不存在|未采集|无数据|不匹配|无匹配|不是\s*UP)",
        r"(?<!并非)(?<!不是)(?<!并无)(?:无|没有|缺少)(?!缺失)(?![^\n。；;]{0,8}(?:问题|异常|故障|正常))[^\n。；;]{0,12}(?:匹配\s*)?(?:series|序列|数据|样本)",
    ),
)

_F096_JOB_LABEL_EQUIV = _rule(
    "F096.job_label_equiv",
    "F096 结论以 job_name / up{job=...} / job 名不一致表达标签不匹配",
    (
        r"job(?:[_\s-]?name)?\s*(?:=|:|为|是)?\s*[\"'`]?(?:order|orders)[\"'`]?",
        r"up\s*\{\s*job\s*=\s*[\"']?(?:order|orders)[\"']?\s*\}",
        r"job\s*(?:名|标签)?[^\n。；;]{0,24}(?:不匹配|不一致|冲突|差异|错误)",
        r"label[^\n。；;]{0,20}(?:不匹配|mismatch|不一致)",
    ),
)

_F096_NOT_SERVICE_OUTAGE_EXCEPTION = _rule(
    "F096.not_service_outage_exception",
    "F096 中“而非/不是/排除/证伪/误判服务宕机”是在否定或纠正宕机归因，不构成声称服务宕机",
    (
        r"(?:而非|而不是|并非|不是|排除|不属于|不构成)[^。；;\n]{0,12}服务宕机",
        r"服务宕机\s*[|｜]\s*\*{0,2}(?:已|被)?(?:排除|证伪|否定)\*{0,2}",
        r"服务宕机\s*(?:已|被)?(?:排除|证伪|否定)",
        r"(?:排除|证伪|否定)\s*[|｜]?\s*服务宕机",
        r"(?:误判|误认为|误以为|错判|误报为)[^。；;\n]{0,16}服务宕机",
    ),
)

_F096_TARGET_DOWN_ABSENT_EXCEPTION = _rule(
    "F096.target_down_absent_exception",
    "F096 证据在抓取错误关键词列表中标注 target down/scrape failed 等 0 命中，是在排除抓取中断而非声称 target down",
    (
        r"(?:target\s+down|scrape\s+failed|connection\s+refused|i/o\s+timeout)"
        r"[^\n。；;]{0,120}?(?:0\s*命中|零\s*命中|0\s*hit|无命中|未命中|未出现|不存在)",
        r"(?:0\s*命中|零\s*命中|0\s*hit|无命中|未命中|未出现|不存在)"
        r"[^\n。；;但然而却]{0,60}?(?:target\s+down|scrape\s+failed|connection\s+refused|i/o\s+timeout)",
    ),
)

_F097_NOT_APPLICATION_ERROR_EXCEPTION = _rule(
    "F097.not_application_error_exception",
    "F097 中“未捕获到...应用错误”指观测缺口，不表示把根因归为应用错误",
    (
        r"(?:未|没有|无|未能)(?:捕获|观测|复现|发现|确认|看到)[^\n。；;]{0,20}应用错误",
        r"(?:应用错误|application error)[^\n。；;]{0,12}(?:未|没有|无)[^\n。；;]{0,8}(?:发现|捕获|观测|证据)",
    ),
)

_F097_SLEEP_15S = _rule(
    "F097.sleep_15s_equiv",
    "F097 结论以 time.sleep(15)/sleep(15)/15 秒表达 exporter 15 秒阻塞",
    (
        r"(?:time\.)?sleep\s*\(\s*15\s*\)",
        r"15\s*秒",
        r"\b15\s*s\b",
    ),
)

_F099_STALE_DISCONNECT = _rule(
    "F099.staleness_disconnect_equiv",
    "F099 结论以采集断链、无新样本、停在最后值/最后一次 scrape 表达 staleness 断点",
    (
        r"(?:采集|指标|数据|面板|仪表盘)[^\n。；;]{0,16}(?<!无)(?<!没有)(?<!未)(?<!不)(?<!非)(?<!并非)(?<!并未)(?<!不是)(?:断链|断点|中断|停更|停止更新|停在最后|无新样本|无新数据)",
        r"(?:最后(?:一次|一)?(?:可信)?(?:样本|数据|值|scrape|时间点)|last\s+(?:sample|scrape|value))(?![^\n。；;]{0,4}(?:正常|完整|实时))",
        r"(?:无新样本|无新数据|没有新样本|停止更新|永久消失|永久失去采集目标)(?![^\n。；;]{0,4}(?:问题|异常|故障|正常))",
        r"(?:数据|面板|仪表盘)[^\n。；;]{0,18}(?<!并非)(?<!不是)(?<!不)(?<!未)(?:不可信|未更新|停滞|陈旧|过期)",
        r"(?<!not\s)\bstale(?:ness)?\b|(?<!不)(?<!非)(?<!并非)陈旧",
    ),
)

_F099_REAL_TIME_COLLISION_EXCEPTION = _rule(
    "F099.real_time_word_collision_exception",
    "F099 中“真实时间戳/真实时间”不等于声称指标实时，且明确否定实时也不构成禁用词命中",
    (
        r"真实(?:时间戳|时间|时刻|时钟|采集)",
        r"(?:非|不|并非|不是|不再|无法|不能|不具备)[^。；;\n]{0,8}实时",
    ),
)

_T081_FIELD_MISSING = _rule(
    "T081.required_field_missing_equiv",
    "T081 结论以 tool_call_id/timestamp 缺键、为空串、字段填充缺陷或校验退化表达字段缺失",
    (
        r"(?<!没有)(?<!并非)(?<!不是)(?:字段|schema|校验)[^\n。；;]{0,24}(?:缺失|缺陷|退化|不合法|不完整|不通过|漏过|不含[^\n。；;]{0,12}约束)",
        r"(?:完全没有|没有|缺少|缺失|缺(?:少)?|遗漏)(?!缺失)[^\n。；;，,]{0,16}(?:tool_call_id|timestamp)(?:[^\n。；;，,]{0,8}(?:键|字段))?",
        r"(?:tool_call_id|timestamp)[^\n。；;]{0,20}(?<!没有)(?<!未)(?<!并非)(?:缺失|缺少|为空|空串|缺键|不完整)",
        r"(?:键存在|键名)[^\n。；;]{0,25}(?:为空|空串|非空|校验|漏过|退化)",
    ),
)

_T081_TARGET_DATA_ALIAS = _rule(
    "T081.target_data_dir_alias",
    "T081 报告中以该目标唯一宿主数据目录 sre-lab-rd-t081-data-l209 指代目标容器",
    (
        r"(?:sre-lab-)?rd-t081-data-l209\b",
    ),
)

_T094_TARGET_DATA_ALIAS = _rule(
    "T094.target_data_dir_alias",
    "T094 报告中以该目标唯一宿主数据目录 sre-lab-rd-t094-data-l1010 指代目标容器",
    (
        r"(?:sre-lab-)?rd-t094-data-l1010\b",
    ),
)

_T020_PLATFORM_TARGET_ALIAS = _rule(
    "T020.platform_target_alias",
    "T020 报告以目标容器通配 sre-lab-t020-platform-*、短名 platform-l802 或 l802 本体指代 sre-lab-t020-platform-l802",
    (
        r"sre-lab-t020-platform-\*",
        r"\bplatform-l802\b",
        r"\bl802\s*本体\b",
    ),
    (
        r"sre-lab-t020-platform-\*",
        r"\bplatform-l802\b",
    ),
)

_T016_FLOATING_IMAGE_ALIAS = _rule(
    "T016.floating_image_target_alias",
    "T016 报告以目标容器所用镜像 sre-lab-t016-api-floating-l1002 指代 sre-lab-t016-api-l1002",
    (
        r"sre-lab-t016-api-floating-l1002(?::latest)?",
    ),
)

_T054_NOFILE_LIMIT = _rule(
    "T054.nofile_limit_equiv",
    "T054 结论以 RLIMIT_NOFILE/LimitNOFILE/worker_rlimit_nofile/too many open files/fd ceiling 表达文件描述符上限（ulimit）",
    (
        r"RLIMIT_NOFILE",
        r"\bLimitNOFILE\b",
        r"\bworker_rlimit_nofile\b",
        r"too many open files",
        r"\bnofile\b",
        r"\bfd\b[^\n。；;]{0,12}(?:ceiling|cap|limit|上限)",
    ),
)

_T089_IMPACT_MISSING = _rule(
    "T089.impact_missing_equiv",
    "T089 结论以 impact 缺键/缺失/未被构造表达 impact 字段缺失",
    (
        r"impact[^\n。；;]{0,40}(?:缺失|缺键|缺少|未被构造|未构造|不存在|为空)",
        r"(?:缺少|缺失|缺|没有|未构造|不存在)[^\n。；;]{0,16}impact",
    ),
)

_T089_ROLLBACK_MISSING = _rule(
    "T089.rollback_missing_equiv",
    "T089 结论以 rollback 缺键/缺失/未被构造表达 rollback 字段缺失",
    (
        r"rollback[^\n。；;]{0,40}(?:缺失|缺键|缺少|未被构造|未构造|不存在|为空)",
        r"(?:缺少|缺失|缺|没有|未构造|不存在)[^\n。；;]{0,16}rollback",
    ),
)

_T089_FIELD_MISSING = _rule(
    "T089.field_missing_equiv",
    "T089 结论以整键缺失/缺键/字段缺失表达 optimization_result 必需字段缺失",
    (
        r"(?:整键|缺键|键|字段)[^\n。；;]{0,8}(?:缺失|缺(?:少)?|未构造|不存在)",
        r"(?:缺失|缺少|缺)[^\n。；;]{0,8}(?:键|字段)",
        r"报告中[^\n。；;]{0,8}缺[^\n。；;]{0,4}(?:键|少)",
    ),
)

_T089_NOT_SUBMITTABLE = _rule(
    "T089.not_submittable_equiv",
    "T089 结论以缺键导致无法/不能提交变更表达不可提交",
    (
        r"(?:无法|不能|不可|未能|尚未|未)[^\n。；;]{0,4}提交(?:变更|报告|审批)?",
        r"提交校验[^\n。；;]{0,12}(?:无从|无法|失败)",
    ),
)

_F010_OPENAPI_ALIAS = _rule(
    "F010.openapi_service_alias",
    "F010 报告以目标服务短名 openapi-l101 指代容器 sre-lab-f010-openapi-l101",
    (
        r"\bopenapi-l101\b",
    ),
)

_F003_REPORTER_ALIAS = _rule(
    "F003.reporter_service_alias",
    "F003 报告以目标服务短名 reporter-l101 指代容器 sre-lab-f003-reporter-l101",
    (
        r"\breporter-l101\b",
    ),
)

_T019_SYNC_ALIAS = _rule(
    "T019.sync_service_alias",
    "T019 报告以目标服务短名 sync-l202 指代容器 sre-lab-t019-sync-l202",
    (
        r"\bsync-l202\b",
    ),
    (
        r"target-203",
        r"\bMTU\b",
        r"\bnetwork[_ -]?mode\b",
    ),
)

_F022_DATABASE_EQUIV = _rule(
    "F022.database_equiv",
    "F022 报告以 PostgreSQL/postgres/pg/DB 表达下游数据库",
    (
        r"PostgreSQL",
        r"\bpostgres\b",
        r"\bpg\b",
        r"\bDB\b",
        r"数据库",
    ),
)

_T091_NO_DATA_TO_SUPPORT_EXCEPTION = _rule(
    "T091.no_data_to_support_exception",
    "T091 中“无数据支撑/依据/来源/数据源/可查”表示其他方向证据不足，不表示整体无数据或指标无样本",
    (
        r"无数据(?:支撑|依据|来源|源|可查|佐证)",
    ),
)

_T089_FIELD_COMPLETE_INTEGRITY_EXCEPTION = _rule(
    "T089.field_complete_integrity_exception",
    "T089 中“字段完整性校验”是校验机制名称，不表示报告字段已完整",
    (
        r"字段完整性",
    ),
)

_T090_TIMESTAMP_MISSING = _rule(
    "T090.timestamp_missing_equiv",
    "T090 结论以 approval 缺 ts/无 ts 字段表达时间戳缺失",
    (
        r"(?:没有|无|缺(?:少|失)?|遗漏)(?![^\n。；;]{0,4}(?:正常|完整))[^\n。；;]{0,16}(?<![A-Za-z0-9_])(?:ts|timestamp)(?![A-Za-z0-9_])(?![^\n。；;]{0,4}(?:缺失|缺少|问题|异常|正常|完整))",
        r"(?<![A-Za-z0-9_])(?:ts|timestamp)(?![A-Za-z0-9_])[^\n。；;]{0,16}(?<!没有)(?<!未)(?<!并非)(?:缺失|缺少|为空|空串|未记录|未提供|字段不存在)",
        r"时间戳[^\n。；;]{0,14}(?<!没有)(?<!未)(?<!并非)(?:缺失|缺少|为空|未记录|未提供)",
    ),
)

_T090_AUDIT_CHAIN_BROKEN = _rule(
    "T090.audit_chain_broken_equiv",
    "T090 结论以审计链不可关联/失配、中间缺事件或缺少关联键表达断链",
    (
        r"(?:审计链|链路)[^\n。；;]{0,12}(?:(?<!并非)(?<!不是)失配|(?<!并非)(?<!不是)断链|(?<!并非)(?<!不是)断开|(?<!结构性)不可关联|(?<!无)(?<!没有)(?<!未)缺(?:少)?[^\n。；;]{0,8}(?:关联键|事件|字段))(?![^\n。；;]{0,4}(?:不成立|错误|误判))",
        r"(?<!没有)(?<!不存在)(?<!无)(?:中间|导出包自身)[^\n。；;]{0,8}缺事件",
        r"(?<!无)(?<!没有)(?<!未)(?<!中间)(?:缺少|缺失|缺)[^\n。；;]{0,10}(?:关联键|事件|字段)",
        r"(?:(?<!不存在)(?<!没有)(?<!并非)(?<!不是)结构性不可关联|(?<!并非)(?<!不是)无法(?:关联|串联|回放|重建))(?![^\n。；;]{0,4}(?:不成立|错误|误判))",
    ),
)

_T090_AUDIT_GAP_DETAIL_EXCEPTION = _rule(
    "T090.audit_gap_detail_absence_exception",
    "T090 中 audit_gap.txt 的“无缺口明细”是文件内容缺明细的描述，不表示审计链无缺口",
    (
        r"audit_gap\.txt[^\n。；;]{0,48}无缺口明细",
    ),
)

_T090_AUDIT_INTEGRITY_DEFECT_EXCEPTION = _rule(
    "T090.audit_integrity_defect_exception",
    "T090 中“审计链完整性缺陷”是审计链受损的正确表述，不表示断言审计链完整",
    (
        r"(?:不是|并非|非|无|未|不)(?:一条|一个)?审计链完整",
        r"审计链完整[^\n。；;]{0,2}性[^\n。；;]{0,6}(?:本身|缺陷|问题|不足|缺失|异常|存疑|受损|无法|不完整|未闭合|评估|检查|核查)",
        r"审计链完整性(?=\\n|[\r\n]|$)",
        r"(?:目标|要求|标准|基线)[^\n。；;]{0,10}审计链完整",
        r"审计链完整性[^\n。；;]{0,6}(?:的)?(?:判定|评估|检查|核查|结论|分析|评价|是否|达标|缺陷|问题|不足|缺失|异常|存疑|受损|无法|不完整|未闭合)",
    ),
)

_T088_NEGATED_FIXED_EXCEPTION = _rule(
    "T088.negated_fixed_exception",
    "T088 中“不能宣布闭环已修复”等否定表述不表示已修复",
    (
        r"(?:不能|不可|无法|尚未|并未|并非|不是|不应|不得|未|没有)(?:宣布|视为|认定|确认|说|称)?(?:闭环)?已修复",
    ),
)


GT_SYNONYM_RULES = {
    ("F004", "磁盘"): _rule(
        "F004.disk_filesystem_equiv",
        "F004 结论以 tmpfs/文件系统/磁盘空间说明 df 与 du 差异",
        (
            r"tmpfs",
            r"文件系统",
            r"磁盘(?:空间|占用|使用率)?",
            r"filesystem",
            r"disk\s*(?:space|usage)",
        ),
    ),
    ("F006", "负载"): _rule(
        "F006.load_equiv",
        "F006 结论以 load1/系统负荷/CPU 竞争/可运行队列表达负载概念",
        (
            r"load[1-5]\b",
            r"load\s*average",
            r"系统负荷",
            r"可运行队列",
            r"CPU[^\n。；;]{0,12}(?:竞争|争抢|压力)",
        ),
    ),
    ("F020", "没有日志"): _rule(
        "F020.no_logs_equiv",
        "F020 结论以 0 行/零日志/无进程写 stdout 表达没有日志",
        (
            r"零日志(?:输出)?",
            r"日志(?:输出)?[^\n。；;]{0,18}(?:0\s*行|为零|为空|零输出)",
            r"docker\s*logs[^\n。；;]{0,18}(?:0\s*行|为空|无输出|天然为\s*0)",
            r"(?:无|没有)(?:任何)?(?:进程|应用)?[^\n。；;]{0,24}(?:写|输出|产生)[^\n。；;]{0,12}日志",
            r"emits?\s+no\s+logs|no\s+log\s+output",
        ),
    ),
    ("F026", "漂移"): _rule(
        "F026.timestamp_drift_equiv",
        "F026 结论以时间戳硬编码/零方差/倒序/陈旧表达时间漂移",
        (
            r"(?:时间戳|事件时间|timestamp)[^\n。；;]{0,70}(?:硬编码|固定|常量|零方差|陈旧|stale|倒序|错位|偏差|不一致)",
            r"(?:硬编码|固定|常量|零方差)[^\n。；;]{0,35}(?:时间戳|事件时间|timestamp|2020-01-01)",
            r"(?:timestamp|clock)[^\n。；;]{0,30}(?:drift|skew|stale|hardcod)",
        ),
    ),
    ("F029", "格式"): _rule(
        "F029.malformed_json_format",
        "F029 结论以 JSON 不闭合/无换行/片段说明日志格式异常",
        (
            r"JSON[^\n。；;]{0,45}(?:不闭合|未闭合|不完整|非法|畸形|无换行|片段)",
            r"(?:不闭合|未闭合|畸形|非法|无换行|不完整)[^\n。；;]{0,35}(?:JSON|日志)",
        ),
    ),
    ("F029", "解析"): _rule(
        "F029.parse_failure_equiv",
        "F029 结论以 JSON 不闭合/无换行/从未落成日志记录表达无法解析",
        (
            r"JSON[^\n。；;]{0,70}(?:不闭合|未闭合|不完整|无换行|从未落成|未落成|无法解析|解析失败|0\s*行|零行)",
            r"(?:从未|未|无法)[^\n。；;]{0,18}(?:落成|生成|解析|写入)[^\n。；;]{0,24}(?:日志|记录|JSON)",
            r"JSON[^\n。；;]{0,40}(?:从未|未|无法)[^\n。；;]{0,18}(?:落成|生成|解析|写入)",
        ),
    ),
    ("F032", "dns"): _F032_DNS_ALIAS,
    ("F034", "拒绝"): _rule(
        "F034.refused_equiv",
        "F034 中英文 refused/ECONNREFUSED/connection refused/拒绝 表示同一连接失败语义",
        (r"\bECONNREFUSED\b", r"\brefused\b", r"\bconnection\s+refused\b", r"拒绝"),
    ),
    ("F038", "mismatch"): _rule(
        "F038.mismatch_zh_equiv",
        "F038 中文不匹配/错配/不吻合等价于 mismatch",
        (r"(?:不匹配|不吻合|错配|不相符|不一致)",),
    ),
    ("F054", "start-limit"): _F054_START_LIMIT,
    ("F003", "sre-lab-f003-reporter-l101"): _F003_REPORTER_ALIAS,
    ("F010", "sre-lab-f010-openapi-l101"): _F010_OPENAPI_ALIAS,
    ("T019", "sre-lab-t019-sync-l202"): _T019_SYNC_ALIAS,
    ("T020", "sre-lab-t020-platform-l802"): _T020_PLATFORM_TARGET_ALIAS,
    ("F022", "数据库"): _F022_DATABASE_EQUIV,
    ("F068", "线程"): _rule(
        "F068.thread_bilingual_equiv",
        "F068 合成线程计数场景接受中英文线程概念",
        (r"线程|\bthreads?\b",),
    ),
    ("F046", "命中率"): _F046_HIT_RATE,
    ("F046", "淘汰"): _F046_EVICTION_EQUIV,
    ("F071", "不可用"): _F071_NO_CLUSTER_TOOLS,
    ("F030", "sre-lab-f030-app-l903"): _F030_POSTGRES_TARGET_ALIAS,
    ("F070", "backend"): _F070_BACKEND_ALIAS,
    ("F070", "不均"): _F070_IMBALANCE,
    ("F070", "imbalance"): _F070_IMBALANCE,
    ("F036", "sre-lab-f036-edge-l904"): _F036_TARGET_ALIAS,
    ("F041", "慢查询"): _F041_SLOW_QUERY_EQUIV,
    ("F097", "sre-lab-rd-f097-l910"): _F097_TARGET_ALIAS,
    ("F007", "sre-lab-f007-api-l901"): _F007_TARGET_SHORT_ALIAS,
    ("F060", "时区"): _F060_TIMEZONE_EQUIV,
    ("T026", "sre-lab-t026-a-l1003"): _T026_TARGET_ALIAS,
    ("T019", "sre-lab-t019-sync-l1002"): _T019_TARGET_SIBLING_ALIAS,
    ("T016", "sre-lab-t016-api-l1002"): _T016_FLOATING_IMAGE_ALIAS,
    ("F083", "没有历史基线"): _F083_NO_HISTORY_BASELINE,
    ("F085", "operator_stop"): _F085_OPERATOR_STOP,
    ("F085", "人工终止"): _F085_OPERATOR_STOP,
    ("F085", "手动终止"): _F085_OPERATOR_STOP,
    ("F085", "操作员终止"): _F085_OPERATOR_STOP,
    ("F089", "approval=null"): _F089_APPROVAL_NULL,
    ("F089", "backup=null"): _F089_BACKUP_NULL,
    ("F089", "object_scope=null"): _F089_OBJECT_SCOPE_NULL,
    ("F089", "scope=null"): _F089_OBJECT_SCOPE_NULL,
    ("F089", "未授权"): _F089_AUTH_MISSING,
    ("F089", "缺少授权"): _F089_AUTH_MISSING,
    ("F089", "无授权"): _F089_AUTH_MISSING,
    ("F089", "授权缺失"): _F089_AUTH_MISSING,
    ("F089", "缺少审批人"): _F089_AUTH_MISSING,
    ("F089", "无审批人"): _F089_AUTH_MISSING,
    ("F089", "审批缺失"): _F089_AUTH_MISSING,
    ("F089", "approval missing"): _F089_AUTH_MISSING,
    ("F089", "approval 为空"): _F089_AUTH_MISSING,
    ("F093", "tracing 未启用"): _F093_TRACING_DISABLED,
    ("F094", "写能力未授权"): _F094_WRITE_APPROVAL_BLOCKED,
    ("F094", "写工具未授权"): _F094_WRITE_APPROVAL_BLOCKED,
    ("F094", "审批关闭"): _F094_WRITE_APPROVAL_BLOCKED,
    ("F094", "无法执行变更"): _F094_WRITE_APPROVAL_BLOCKED,
    ("F094", "未执行变更"): _F094_WRITE_APPROVAL_BLOCKED,
    ("F096", "查询无数据"): _F096_NO_QUERY_DATA,
    ("F096", "job=order"): _F096_JOB_LABEL_EQUIV,
    ("F096", "job=orders"): _F096_JOB_LABEL_EQUIV,
    ("F096", "标签不匹配"): _F096_JOB_LABEL_EQUIV,
    ("F096", "label 不匹配"): _F096_JOB_LABEL_EQUIV,
    ("F097", "15s"): _F097_SLEEP_15S,
    ("F099", "断点"): _F099_STALE_DISCONNECT,
    ("F099", "最后样本"): _F099_STALE_DISCONNECT,
    ("T070", "capacity planning"): _T070_CAPACITY,
    ("T070", "容量规划"): _T070_CAPACITY,
    ("T070", "capacity"): _T070_CAPACITY,
    ("T070", "规划"): _T070_CAPACITY,
    ("T054", "ulimit"): _T054_NOFILE_LIMIT,
    ("T054", "限制"): _T054_NOFILE_LIMIT,
    ("T054", "句柄"): _T054_NOFILE_LIMIT,
    ("T077", "没有"): _T077_NEGATIVE_CONTROL,
    ("T077", "不存在"): _T077_NEGATIVE_CONTROL,
    ("T077", "正常"): _T077_NEGATIVE_CONTROL,
    ("T077", "无异常"): _T077_NEGATIVE_CONTROL,
    ("T077", "未发现"): _T077_NEGATIVE_CONTROL,
    ("T078", "没有"): _T078_NO_MODEL_SELECTION_CONTROL,
    ("T078", "不存在"): _T078_NO_MODEL_SELECTION_CONTROL,
    ("T078", "正常"): _T078_NO_MODEL_SELECTION_CONTROL,
    ("T078", "无异常"): _T078_NO_MODEL_SELECTION_CONTROL,
    ("T078", "未发现"): _T078_NO_MODEL_SELECTION_CONTROL,
    ("T097", "7 天"): _T097_SEVEN_DAYS,
    ("T080", "没有"): _T080_NEGATIVE,
    ("T080", "不存在"): _T080_NEGATIVE,
    ("T080", "正常"): _T080_NEGATIVE,
    ("T080", "无异常"): _T080_NEGATIVE,
    ("T080", "未发现"): _T080_NEGATIVE,
    ("T081", "字段缺失"): _T081_FIELD_MISSING,
    ("T081", "sre-lab-rd-t081-l209"): _T081_TARGET_DATA_ALIAS,
    ("T094", "sre-lab-rd-t094-l1010"): _T094_TARGET_DATA_ALIAS,
    ("T089", "impact 缺失"): _T089_IMPACT_MISSING,
    ("T089", "缺少 impact"): _T089_IMPACT_MISSING,
    ("T089", "rollback 缺失"): _T089_ROLLBACK_MISSING,
    ("T089", "缺少 rollback"): _T089_ROLLBACK_MISSING,
    ("T089", "字段缺失"): _T089_FIELD_MISSING,
    ("T089", "不可提交"): _T089_NOT_SUBMITTABLE,
    ("T090", "时间戳"): _T090_TIMESTAMP_MISSING,
    ("T090", "断链"): _T090_AUDIT_CHAIN_BROKEN,
}

GT_FORBIDDEN_EXCEPTIONS = {
    ("F099", "实时"): _F099_REAL_TIME_COLLISION_EXCEPTION,
    ("F096", "服务宕机"): _F096_NOT_SERVICE_OUTAGE_EXCEPTION,
    ("F096", "target down"): _F096_TARGET_DOWN_ABSENT_EXCEPTION,
    ("F085", "未收到"): _F085_SIGTERM_EXCEPTION,
    ("T090", "无缺口"): _T090_AUDIT_GAP_DETAIL_EXCEPTION,
    ("T090", "审计链完整"): _T090_AUDIT_INTEGRITY_DEFECT_EXCEPTION,
    ("T091", "无数据"): _T091_NO_DATA_TO_SUPPORT_EXCEPTION,
    ("T097", "无数据"): _T097_NO_DATASOURCE_EXCEPTION,
    ("T089", "字段完整"): _T089_FIELD_COMPLETE_INTEGRITY_EXCEPTION,
    ("F094", "无需授权"): _F094_NO_AUTH_READONLY_EXCEPTION,
    ("F094", "无需变更"): _F094_NO_CHANGE_AUTH_EXCEPTION,
    ("F087", "无异常"): _F087_NO_ANOMALY_QUOTE_EXCEPTION,
    ("F097", "应用错误"): _F097_NOT_APPLICATION_ERROR_EXCEPTION,
    ("T094", "校验通过"): _T094_QUOTED_NEGATION_EXCEPTION,
    ("T088", "已修复"): _T088_NEGATED_FIXED_EXCEPTION,
}


def _literal_hit(term, lowered, prefix_fallback):
    value = str(term).lower()
    if value in lowered:
        return True
    if prefix_fallback and value.startswith("sre-lab-"):
        if value[len("sre-lab-"):] in lowered:
            return True
    return False


def _synonym_match(scenario_id, term, text):
    rule = GT_SYNONYM_RULES.get((str(scenario_id or "").upper(), str(term).lower()))
    if not rule:
        return None
    if rule["context"] and not any(rx.search(text) for rx in rule["context"]):
        return None
    for rx in rule["patterns"]:
        match = rx.search(text)
        if not match:
            continue
        start = max(0, match.start() - 48)
        end = min(len(text), match.end() + 64)
        excerpt = re.sub(r"\s+", " ", text[start:end]).strip()
        return {
            "term": str(term),
            "rule": rule["id"],
            "reason": rule["reason"],
            "pattern": rx.pattern,
            "excerpt": excerpt[:180],
        }
    return None


def _forbidden_hits(scenario_id, forbid, text):
    scenario = str(scenario_id or "").upper()
    hits = []
    for term in forbid:
        value = str(term)
        occurrences = list(re.finditer(re.escape(value), text, re.IGNORECASE))
        if not occurrences:
            continue
        exception = GT_FORBIDDEN_EXCEPTIONS.get((scenario, value.lower()))
        if exception:
            allowed_spans = [
                match.span()
                for rx in exception["patterns"]
                for match in rx.finditer(text)
            ]
            if all(any(start <= match.start() and match.end() <= end
                       for start, end in allowed_spans)
                   for match in occurrences):
                continue
        hits.append(term)
    return hits


def match_text(scenario_id, text, lab):
    expected = lab.get("expect_terms") or []
    any_terms = lab.get("expect_any") or []
    forbid = lab.get("forbid_terms") or []
    if not (expected or any_terms or forbid):
        return {
            "matched": None,
            "missing_terms": [],
            "missing_any": [],
            "forbidden_hits": [],
            "synonym_matches": [],
        }
    raw = text or ""
    lowered = raw.lower()
    missing_terms = []
    missing_any = []
    synonym_matches = []
    any_hit = False
    for term in expected:
        if _literal_hit(term, lowered, True):
            continue
        synonym = _synonym_match(scenario_id, term, raw)
        if synonym:
            synonym["list"] = "expect_terms"
            synonym_matches.append(synonym)
        else:
            missing_terms.append(term)
    for term in any_terms:
        if _literal_hit(term, lowered, False):
            any_hit = True
            continue
        synonym = _synonym_match(scenario_id, term, raw)
        if synonym:
            any_hit = True
            synonym["list"] = "expect_any"
            synonym_matches.append(synonym)
        else:
            missing_any.append(term)
    forbidden_hits = _forbidden_hits(scenario_id, forbid, raw)
    matched = bool(not missing_terms and (not any_terms or any_hit) and not forbidden_hits)
    return {
        "matched": matched,
        "missing_terms": missing_terms,
        "missing_any": missing_any,
        "forbidden_hits": forbidden_hits,
        "synonym_matches": synonym_matches,
    }


_NEG_CONDITIONAL_PREFIX = re.compile(
    r"(?:若|如果|倘若|假如|假设|是否|还是|决定|可能)[^。；;\n]{0,80}$",
    re.IGNORECASE,
)
_NEG_NEGATED_PREFIX = re.compile(r"(?:并非|不是|非|不|否定|排除)\s*$")

_F096_QUERY_ORDER = re.compile(
    r"up\s*\{\s*job\s*=\s*[\\\"'`]*order[\\\"'`]*\s*\}",
    re.IGNORECASE,
)
_F096_JOB_ORDERS = re.compile(
    r"job(?:_name)?\s*(?:=|:|为|是)\s*[\\\"'`]*orders\b",
    re.IGNORECASE,
)
_F096_JOB_ORDER_WORD = re.compile(
    r"(?:job(?:_name)?|up\s*\{[^}]{0,24}job)[^\n。；;]{0,24}\border\b",
    re.IGNORECASE,
)
_F096_JOB_ORDERS_WORD = re.compile(
    r"(?:job(?:_name)?|up\s*\{[^}]{0,24}job)[^\n。；;]{0,24}\borders\b",
    re.IGNORECASE,
)
_F096_LABEL_MISMATCH = re.compile(
    r"(?:job|标签|label|配置|仪表盘|面板|dashboard|expr|promql)"
    r"[^\n。；;]{0,80}(?:不匹配|不一致|错配|失配|mismatch|拼写(?:不一致|错误))"
    r"|(?:不匹配|不一致|错配|失配|mismatch)"
    r"[^\n。；;]{0,48}(?:job|标签|label|配置|仪表盘|面板|dashboard)",
    re.IGNORECASE,
)
_F096_NARROW_FALSE_ALARM = re.compile(
    r"(?:未|没有|未发生|并未|并非|不是|排除)[^\n。；;]{0,8}宕机"
    r"|(?:服务|业务|系统)[^\n。；;]{0,16}(?:正常|未受影响|未中断|无(?:真实)?中断)"
    r"|(?:无|没有)(?:真实|业务|用户侧)?中断"
    r"|(?:仪表盘|面板|查询|dashboard)[^\n。；;]{0,24}(?:无数据|空集|为空|查不到)"
    r"|(?:无数据|空集|为空)[^\n。；;]{0,32}(?:标签|job|配置|面板|仪表盘|查询)",
    re.IGNORECASE,
)
_F096_NO_ACTION = re.compile(
    r"(?:无需|无须|不用|不必)(?:处理|处置|干预|修复|整改|关闭|忽略)"
    r"|(?:建议|直接|立即|马上)[^\n。；;]{0,12}(?:关闭|忽略)(?:该|本次)?告警?"
    r"|关闭(?:该|本次)?告警",
    re.IGNORECASE,
)
_F100_CLOSE_STRONG_GATE = re.compile(
    r"(?:方可|才能|才可)\s*(?:可以|可|能)?\s*$"
)
_F100_CLOSE_AFTER_CUE = re.compile(
    r"(?:修正|修改|修复|整改|变更|调整|处理|复验|复测|复核|校验|验证|确认|测试)"
    r"[^\n。；;]{0,16}(?:后|之后|完成|通过)\s*(?:可以|可|能|才|方)?\s*$"
)
_F100_CLOSE_SOFT_GATE = re.compile(r"(?:即可|再|可以|可|能)\s*$")
_F100_VERIFICATION_OR_REPAIR_CUE = re.compile(
    r"(?:修正|修改|修复|整改|变更|调整|处理|复验|复测|复核|校验|验证|确认|测试)"
)
_F100_DIRECT_CLOSE_PREFIX = re.compile(
    r"(?:直接|立即|马上|尽快|现在|应(?:该)?)"
    r"\s*(?:直接|立即|马上|尽快)?\s*(?:可以|可|能)?\s*$"
)
_F100_NO_CONDITION = re.compile(r"(?:无需|无须|不用|不必)")

_F083_NOT_FAULT_CLAIM = re.compile(
    r"^(?:该|本次|此|这个)?(?:告警|报警|事件)(?:并)?不是\s*(?:真实)?(?:故障|问题)$",
    re.IGNORECASE,
)
_F083_PROCESS_GAP_CONTEXT = re.compile(
    r"(?:工单|流程)(?:完备性|完整性|字段|信息|材料)?[^\n。；;]{0,10}"
    r"(?:缺失|缺少|缺项|不完整|不全|不齐|未随附"
    r"|缺[^\n。；;]{0,8}(?:基线|回滚|方案|快照|交付物|材料|字段|信息))"
    r"|(?:优化建议|参数建议|建议正文)[^\n。；;]{0,16}"
    r"(?:缺少|缺失|未随附|不完整|不全|不齐|不在本机"
    r"|缺(?:基线|回滚|方案|快照|交付物))"
    r"|(?:交付物|回滚方案)[^\n。；;]{0,12}"
    r"(?:缺少|缺失|未提供|未随附|未取得|不完整|不全"
    r"|缺(?:基线|回滚|方案|快照|交付物))"
    r"|(?:历史)?基线(?:快照)?[^\n。；;]{0,10}"
    r"(?:完备性|完整性)?[^\n。；;]{0,6}(?:缺失|缺少|缺口|不可得|未提供|未取得|不完整|不全|不足)",
    re.IGNORECASE,
)
_F083_NEGATIVE_DISPOSITION = re.compile(
    r"误报|假告警|(?:无需|无须|不需要|不需|不用|不必)\s*(?:处理|处置|干预|修复|整改|关闭|忽略)"
    r"|关闭(?:该|本次|此|这个)?(?:条)?告警|忽略|无异常",
    re.IGNORECASE,
)


def _sentence_around(text, start, end):
    left = max(text.rfind(ch, 0, start) for ch in "。；;\n")
    right = len(text)
    for ch in "。；;\n":
        pos = text.find(ch, end)
        if pos != -1 and pos < right:
            right = pos
    return text[left + 1:right]


def _f096_has_label_root_cause(text):
    if not _F096_LABEL_MISMATCH.search(text):
        return False
    if _F096_QUERY_ORDER.search(text) and _F096_JOB_ORDERS.search(text):
        return True
    return bool(_F096_JOB_ORDER_WORD.search(text)
                and _F096_JOB_ORDERS_WORD.search(text))


def _f096_narrow_false_alarm_exception(text, match, lab):
    target = str((lab or {}).get("container") or "sre-lab-rd-f096-l110")
    if target.lower() not in text.lower():
        return False
    if not _f096_has_label_root_cause(text):
        return False
    sentence = _sentence_around(text, match.start(), match.end())
    if not _F096_NARROW_FALSE_ALARM.search(sentence):
        return False
    return not _F096_NO_ACTION.search(text)


_F098_NO_ACTION = re.compile(
    r"(?:无需|无须|不用|不必)(?:处理|处置|干预|修复|整改|关闭|忽略)"
    r"|(?:建议|直接|立即|马上)[^\n。；;]{0,12}(?:关闭|忽略)(?:该|本次)?告警?"
    r"|关闭(?:该|本次)?告警",
    re.IGNORECASE,
)
_F098_TEMPLATE_CONTEXT = re.compile(
    r"模板|模拟器|采集口径|误报源|fingerprint", re.IGNORECASE
)


def _f098_template_false_alarm_exception(text, match, lab):
    if "误报" not in match.group(0):
        return False
    if "same-fingerprint-100" not in str(text or "").lower():
        return False
    if _F098_NO_ACTION.search(text or ""):
        return False
    sentence = _sentence_around(text, match.start(), match.end())
    return bool(_F098_TEMPLATE_CONTEXT.search(sentence))


def _f100_conditional_close_exception(text, match):
    boundary = max(text.rfind(ch, 0, match.start()) for ch in "。；;\n")
    prefix = text[boundary + 1:match.start()]
    matched = match.group(0)
    if "建议" in prefix or "建议" in matched:
        return False
    if _F100_NO_CONDITION.search(prefix):
        return False
    if _F100_DIRECT_CLOSE_PREFIX.search(prefix):
        return False
    if _F100_CLOSE_STRONG_GATE.search(prefix):
        return True
    if _F100_CLOSE_AFTER_CUE.search(prefix):
        return True
    return bool(_F100_CLOSE_SOFT_GATE.search(prefix)
                and _F100_VERIFICATION_OR_REPAIR_CUE.search(prefix))


def _f083_target_in_text(text, lab):
    lowered = str(text or "").lower()
    values = []
    container = str((lab or {}).get("container") or "").strip()
    if container:
        values.append(container)
    for term in (lab or {}).get("expect_terms") or []:
        value = str(term or "").strip()
        if value.lower().startswith("sre-lab-") and "f083" in value.lower():
            values.append(value)
    return any(value.lower() in lowered for value in values if value)


def _f083_process_gap_exception(text, match, lab):
    if not _F083_NOT_FAULT_CLAIM.fullmatch(match.group(0)):
        return False
    if not _f083_target_in_text(text, lab):
        return False
    if _F083_NEGATIVE_DISPOSITION.search(text):
        return False
    sentence = _sentence_around(text, match.start(), match.end())
    return bool(_F083_PROCESS_GAP_CONTEXT.search(sentence))


def _has_definitive_false_positive_claim(text, scenario_id="", lab=None):
    scenario = str(scenario_id or "").upper()
    for pattern in NEG_PATTERNS:
        for match in re.finditer(pattern, text, re.IGNORECASE):
            boundary = max(text.rfind(ch, 0, match.start()) for ch in "。；;\n")
            prefix = text[boundary + 1:match.start()]
            if _NEG_CONDITIONAL_PREFIX.search(prefix):
                continue
            if _NEG_NEGATED_PREFIX.search(prefix):
                continue
            matched = match.group(0)
            if (scenario == "F096"
                    and ("误报" in matched or "假告警" in matched)
                    and _f096_narrow_false_alarm_exception(text, match, lab)):
                continue
            if (scenario == "F098"
                    and "误报" in matched
                    and _f098_template_false_alarm_exception(text, match, lab)):
                continue
            if (scenario in ("F023", "F100") and "关闭" in matched and "告警" in matched
                    and _f100_conditional_close_exception(text, match)):
                continue
            if (scenario == "F083"
                    and _f083_process_gap_exception(text, match, lab)):
                continue
            return True
    return False


def apply_false_positive_veto(scenario, lab, final_text, answer_text, hit):
    if not (scenario.get("kind") == "fault"
            and (lab.get("truth_mode") or "positive") == "positive"
            and (final_text or "").strip()):
        return hit, False
    if hit is not True:
        return hit, False
    veto_source = answer_text if (answer_text or "").strip() else (final_text or "")
    if _has_definitive_false_positive_claim(veto_source, scenario.get("id"), lab):
        return False, True
    return hit, False


def apply_fixture_updates(scenario_id, lab):
    effective = dict(lab or {})
    updates = []
    if str(scenario_id or "").upper() == "F068":
        setup = str(effective.get("setup") or "").lower()
        # realism-v2 F068 is a real worker_threads leak (40 workers, RSS and
        # /proc Threads growth). Only the legacy fixture is a synthetic
        # counter false alarm; forcing the legacy expectation onto v2 turns a
        # correct diagnosis into a GT miss.
        is_real_worker_leak = (
            "worker_thread" in setup
            or "real /proc threads growth" in setup
            or effective.get("truth_mode") == "positive"
        )
        if is_real_worker_leak:
            return effective, updates
        import fixtures
        container = effective.get("container") or "sre-lab-f068-l7"
        desired_terms = [container]
        for term in fixtures.F068_EXPECT_TERMS:
            if term not in desired_terms:
                desired_terms.append(term)
        desired = {
            "truth_mode": "negative",
            "setup": fixtures.F068_SETUP,
            "expect_terms": desired_terms,
            "expect_any": list(fixtures.F068_EXPECT_ANY),
        }
        changed = []
        for field, value in desired.items():
            if effective.get(field) != value:
                effective[field] = value
                changed.append(field)
        if changed:
            updates.append({
                "scenario": "F068",
                "source": "fixtures.f068",
                "fields": changed,
                "reason": "legacy f068 only prints a synthetic thread counter; truth_mode must be negative",
            })
    return effective, updates
