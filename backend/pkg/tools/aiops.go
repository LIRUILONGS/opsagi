package tools

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"opsagi/pkg/opsremote"
)

// The exit schemas of the AIOps roles.
//
// A field's shape is a requirement, not a decoration: an evidence array makes
// the model enumerate, a pointer makes an omitted field distinguishable from a
// false one, and Validate refuses an incomplete object so the tool-call fixer
// asks again instead of the chain concluding on a guess.
//
// Every message below is read by the model, so it says what to write next
// rather than only what is wrong.

// evidenceSources lists the data sources a diagnosis may cite. A source the
// runtime has no tool for is not a source: the model would cite it and no one
// could reproduce the excerpt.
var evidenceSources = []string{"host", "containers", "logs", "metrics", "changes", "k8s"}

// evidenceSourceAliases maps the names models actually send to the canonical
// source enum. ops_* are tool names, not evidence sources: a model that has just
// run ops_system writes that tool name into source, and refusing it bought a
// correction round without making the evidence less true.
var evidenceSourceAliases = map[string]string{
	"host":           "host",
	"exec":           "host",
	"ops_system":     "host",
	"ops_exec":       "host",
	"ops_sandbox":    "host",
	"sandbox":        "host",
	"ops_trace":      "host",
	"containers":     "containers",
	"ops_containers": "containers",
	"docker_inspect": "containers",
	"docker_stats":   "containers",
	"logs":           "logs",
	"ops_logs":       "logs",
	"metrics":        "metrics",
	"ops_baseline":   "metrics",
	"ops_diff":       "metrics",
	"ops_watch":      "metrics",
	"prom_query":     "metrics",
	"changes":        "changes",
	"fact":           "changes",
	"facts":          "changes",
	"k8s":            "k8s",
	"k8s_get":        "k8s",
	"kubectl":        "k8s",
}

// evidenceSourceSchemaValues is what the schema advertises. It includes the
// aliases as well as the canonical names, so a model that follows the schema
// and one that follows its own tool names both pass the first attempt.
func evidenceSourceSchemaValues() []string {
	values := make([]string, 0, len(evidenceSourceAliases)+2)
	values = append(values, evidenceSources...)
	aliases := make([]string, 0, len(evidenceSourceAliases))
	for alias := range evidenceSourceAliases {
		if !slices.Contains(evidenceSources, alias) {
			aliases = append(aliases, alias)
		}
	}
	sort.Strings(aliases)
	values = append(values, aliases...)
	values = append(values, "host=ops_system")

	return values
}

// evidenceSourceSchemaValuesForRole narrows the advertised source vocabulary
// to the sources the given role can actually cite. A schema that advertises
// metrics to a log analyst is an invitation to submit a finding its validator
// will reject, spending a correction round on a choice the schema made.
func evidenceSourceSchemaValuesForRole(role string) []string {
	allowed := RoleAllowedEvidenceSources(role)
	toolset := RoleToolset(role)
	values := make([]string, 0, len(allowed)+len(evidenceSourceAliases)+1)
	values = append(values, allowed...)

	aliasTool := map[string]string{
		"ops_system":     OpsSystemToolName,
		"ops_exec":       OpsExecToolName,
		"ops_sandbox":    OpsSandboxToolName,
		"sandbox":        OpsSandboxToolName,
		"ops_containers": OpsContainersToolName,
		"docker_inspect": OpsExecToolName,
		"docker_stats":   OpsExecToolName,
		"ops_logs":       OpsLogsToolName,
		"ops_baseline":   OpsBaselineToolName,
		"ops_diff":       OpsDiffToolName,
		"ops_watch":      OpsWatchToolName,
		"ops_trace":      OpsTraceToolName,
		"prom_query":     PromQueryToolName,
		"k8s_get":        K8sGetToolName,
	}
	aliases := make([]string, 0, len(evidenceSourceAliases))
	for alias, canonical := range evidenceSourceAliases {
		if !slices.Contains(allowed, canonical) || slices.Contains(allowed, alias) {
			continue
		}
		if tool, ok := aliasTool[alias]; ok && !slices.Contains(toolset, tool) {
			continue
		}
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	values = append(values, aliases...)

	if slices.Contains(allowed, "host") && slices.Contains(toolset, OpsSystemToolName) {
		values = append(values, "host=ops_system")
	}

	return values
}

// normalizeEvidenceSource accepts source=<canonical-or-alias>, key=value forms
// and case differences. It returns the trimmed input unchanged when nothing
// matches so the enum error still quotes what the model wrote.
func normalizeEvidenceSource(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	value = strings.TrimPrefix(value, "source=")
	value = strings.Trim(value, " \t\r\n\"'")

	if canonical, ok := evidenceSourceAliases[value]; ok {
		return canonical
	}

	// A fact is a task-supplied observation, not a live probe. The model often
	// puts the whole fact:<id> token in source instead of query; treat it as a
	// change observation so the evidence still closes the diagnosis.
	if strings.HasPrefix(value, "fact:") {
		return "changes"
	}

	if left, right, found := strings.Cut(value, "="); found {
		left, right = strings.TrimSpace(left), strings.TrimSpace(right)
		for _, candidate := range []string{left, right} {
			if canonical, ok := evidenceSourceAliases[candidate]; ok {
				return canonical
			}
		}
	}

	return strings.TrimSpace(raw)
}

// quotedFieldLimit caps a submitted value quoted back in an error message. Run a
// diagnosis only once delivers its whole evidence array in one call, and an
// excerpt pasted into query is the case this limit exists for.
const quotedFieldLimit = 120

// evidenceToolIDs is every tool id an evidence query may name. The analysts'
// toolsets are not enough: a diagnosis is closed by the commander, whose probes
// (ops_trace, ops_watch, ops_sandbox) appear in no analyst toolset, so a
// trace-backed diagnosis had every evidence item refused and the chain died on
// the third retry.
var evidenceToolIDs = func() map[string]struct{} {
	ids := make(map[string]struct{})
	for _, toolset := range analystToolset {
		for _, tool := range toolset {
			ids[tool] = struct{}{}
		}
	}
	for _, tool := range []string{
		OpsContainersToolName, OpsLogsToolName, OpsSystemToolName, OpsExecToolName,
		OpsBaselineToolName, OpsDiffToolName, OpsWatchToolName, OpsSandboxToolName,
		OpsTraceToolName, K8sGetToolName, PromQueryToolName,
	} {
		ids[tool] = struct{}{}
	}
	return ids
}()

type EvidenceItem struct {
	Source    string `json:"source" jsonschema:"required,type=string" jsonschema_description:"证据来自哪一路：host=主机快照，containers=容器状态与重启次数，logs=容器或系统日志，metrics=指标，changes=发布与配置变更，k8s=集群对象"`
	Query     string `json:"query" jsonschema:"required" jsonschema_description:"你实际调用的工具及其参数，必须以工具 id 开头（例如 ops_logs source=opslab-broken lines=200 或 ops_exec command=pg_locks container=opslab-db database=lockdb），别人靠它复现这条证据；题目已给出的事实写成 fact:<数字ID>（只允许纯数字），这种证据不可复现"`
	Timestamp string `json:"timestamp" jsonschema:"required" jsonschema_description:"证据对应的时刻（RFC3339，或与告警同一时区的 HH:MM:SS），必须与告警时间对齐"`
	Excerpt   string `json:"excerpt" jsonschema:"required" jsonschema_description:"工具返回的原文片段，可截断到 500 字以内；不要转述、不要改写、不要补全"`
}

// EvidenceItems requires a JSON array. A single string containing a serialized
// array is the shape that used to slip through as one opaque excerpt; naming
// the required item fields is what lets the model repair it in one round.
type EvidenceItems []EvidenceItem

// EvidenceFlowCall is a completed tool call available as reproducibility
// evidence. Role is the assigned_role of the subtask that executed it.
type EvidenceFlowCall struct {
	Name      string
	Args      string
	Result    string
	Role      string
	SubtaskID int64
}

// EvidenceFlowContext carries the current flow snapshot used for checks that
// need more than the SET of executed tool names. Nil FactIDs or an unloaded
// SubtaskRoles map leaves the check disabled when the read failed.
type EvidenceFlowContext struct {
	ExecutedTools      map[string]bool
	Calls              []EvidenceFlowCall
	FactIDs            map[int64]struct{}
	SubtaskRoles       map[int64]string
	SubtaskRolesLoaded bool
}

func (items *EvidenceItems) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*items = nil

		return nil
	}

	var parsed []EvidenceItem
	if err := decodeLenientJSON([]byte(trimmed), &parsed); err != nil {
		// A model that serialised one item instead of the list is a shape
		// mistake, not a wrong finding: accept it as a one-item list. An empty
		// object stays an error because it carries no evidence at all.
		var single EvidenceItem
		if singleErr := decodeLenientJSON([]byte(trimmed), &single); singleErr != nil ||
			(strings.TrimSpace(single.Source) == "" && strings.TrimSpace(single.Query) == "" && strings.TrimSpace(single.Excerpt) == "") {
			return fmt.Errorf("evidence 必须是数组（JSON array），每项含 source/query/timestamp/excerpt：%w", err)
		}
		parsed = []EvidenceItem{single}
	}
	for i := range parsed {
		parsed[i].Query = normalizeEvidenceQuery(parsed[i].Query)
	}
	*items = EvidenceItems(parsed)

	return nil
}

// normalizeEvidenceQuery accepts the shorthand models actually write for a
// read-only ops_exec command ("docker_stats target=..." or "file_read
// path=...") and names the tool it belongs to. The command catalogue is the
// same closed set the tool executes, so a name that is in it is reproducible
// evidence; leaving it unprefixed made a valid conclusion fail the exit
// validator after the model had already spent its chain budget.
func normalizeEvidenceQuery(query string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return query
	}
	head := strings.ToLower(strings.TrimSuffix(strings.Fields(trimmed)[0], ":"))
	if head == "ops_exec" {
		return trimmed
	}
	if _, ok := opsremote.Lookup(head); ok {
		return "ops_exec command=" + trimmed
	}
	return trimmed
}

// IsFactQuery reports whether a query cites a fact supplied by the task rather
// than a tool call. Such evidence is accepted, but it cannot be reproduced.
func (e EvidenceItem) IsFactQuery() bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(e.Query)), "fact:")
}

func (items EvidenceItems) HasOnlyFactQueries() bool {
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if !item.IsFactQuery() {
			return false
		}
	}

	return true
}

type DiagnosisRecommendation struct {
	Action   string `json:"action" jsonschema:"required" jsonschema_description:"人下一步应该做什么，具体到命令或操作对象；确认不需要动作也要写「无需动作」"`
	Risk     string `json:"risk" jsonschema:"required,type=string" jsonschema_description:"建议动作的风险等级：low / medium / high / unknown"`
	Rollback string `json:"rollback" jsonschema:"required" jsonschema_description:"怎么撤销这次建议动作；无需撤销也要写「无需撤销」"`
}

// UnmarshalJSON accepts recommendation as an object or as a JSON string that
// contains the object. Serialising the nested object is a model slip, not a
// wrong recommendation, and unwrapping it here saves the whole call.
func (r *DiagnosisRecommendation) UnmarshalJSON(data []byte) error {
	type plain DiagnosisRecommendation
	var parsed plain
	if err := decodeNestedObject(data, &parsed); err != nil {
		return fmt.Errorf("recommendation 必须是对象，含 action/risk/rollback：%w", err)
	}
	*r = DiagnosisRecommendation(parsed)

	return nil
}

type Diagnosis struct {
	RootCause      string                  `json:"root_cause" jsonschema:"required" jsonschema_description:"一句话根因：哪个组件、什么机制失效；不要复述现象，也不要写「可能是」"`
	Evidence       EvidenceItems           `json:"evidence" jsonschema:"required,type=array" jsonschema_description:"至少两条能靠 query 复现的证据；结论里的每一句判断都要能追到其中一条"`
	TargetEvidence EvidenceItems           `json:"target_evidence,omitempty" jsonschema:"type=array" jsonschema_description:"针对告警目标容器/进程的原始工具证据；有告警目标绑定时必填，不能引用同宿主其他容器的输出"`
	NoiseExclusion string                  `json:"noise_exclusion,omitempty" jsonschema_description:"噪声排除说明：看到的同宿主干扰信号 → 与目标的对照 → 为什么排除；有告警目标绑定时必填"`
	Confidence     *float64                `json:"confidence" jsonschema:"type=number" jsonschema_description:"0 到 1 之间的置信度，诚实填写；0.4 分但写清还缺什么证据，比 0.9 分却是错的更有用"`
	BlastRadius    string                  `json:"blast_radius" jsonschema:"required" jsonschema_description:"影响谁、多大范围、从哪一刻开始"`
	Recommendation DiagnosisRecommendation `json:"recommendation" jsonschema:"required" jsonschema_description:"给人看的处置建议，不是你要执行的动作"`
	NeedsHuman     *Bool                   `json:"needs_human" jsonschema:"type=boolean" jsonschema_description:"除非结论完整且建议动作是「无需动作」，否则填 true"`
	Message        string                  `json:"message,omitempty" jsonschema_description:"一句话交代这次诊断的结论走向，写入事故记录"`
}

// OptimizationResult is the exit of a performance task. It exists because an
// optimisation that is not measured is a guess: baseline and observed_gain are
// required fields, and "no measurable effect" is a legal verdict rather than a
// failure the model has to talk its way out of.
type OptimizationResult struct {
	Bottleneck      string   `json:"bottleneck" jsonschema:"required" jsonschema_description:"瓶颈是什么，靠哪条证据定位：CPU 饱和、内存压力、磁盘 IO、网络、锁竞争、GC、慢查询、串行化，还是配置不当"`
	Baseline        string   `json:"baseline" jsonschema:"required" jsonschema_description:"变更前的测量结果：ops_baseline 或监控给出的关键数值与采集时刻；没有基线就不要提出改动"`
	Proposal        string   `json:"proposal" jsonschema:"required" jsonschema_description:"具体改动：改哪个文件、哪个参数、改成什么值。写清楚到别人能照着执行"`
	ExpectedGain    string   `json:"expected_gain" jsonschema:"required" jsonschema_description:"预期改善哪个指标、改善多少、依据是什么"`
	ObservedGain    string   `json:"observed_gain,omitempty" jsonschema_description:"变更后用 ops_diff 复测到的实际变化。verdict 不是 unverified 时必填（那三个判定都表示已经复测），verdict=unverified 时必须留空"`
	MeasuredAgainst string   `json:"measured_against,omitempty" jsonschema_description:"这次复测对照的目标：把用户给的指标与目标值原样抄进来（例如「p99 延迟 < 200ms」）。flow 声明了【性能目标】且 verdict 不是 unverified 时必填"`
	MeasuredValue   *float64 `json:"measured_value,omitempty" jsonschema_description:"复测到的指标数值，单位与目标一致（目标写 200ms 就填毫秒数）。flow 声明了带数字的目标且 verdict 不是 unverified 时必填：这个数用来和目标做算术比较"`
	TargetMet       *Bool    `json:"target_met,omitempty" jsonschema_description:"复测结果是否满足声明的目标。你判断，代码用 measured_value 与目标重算一遍并对照；两边不一致会被拒绝"`

	Verdict    string        `json:"verdict" jsonschema:"required,type=string" jsonschema_description:"结论：improved=有可测量改善，no_measurable_effect=测过但没变化（这是合法结论），degraded=变差了，unverified=没有复测条件"`
	Rollback   string        `json:"rollback" jsonschema:"required" jsonschema_description:"怎么把这次改动改回去；无需回滚也要写「无需回滚」"`
	Evidence   EvidenceItems `json:"evidence" jsonschema:"required,type=array" jsonschema_description:"至少两条能靠 query 复现的证据：基线一条、结论一条"`
	Confidence *float64      `json:"confidence" jsonschema:"type=number" jsonschema_description:"0 到 1 之间的置信度，按基线与复测的可信度给，不要按改动的自信程度给"`
	Message    string        `json:"message,omitempty" jsonschema_description:"一句话交代这次优化的结论走向，写入性能记录"`
}

// UnmarshalJSON accepts the shapes a model actually emits for the optional
// measurement fields. Models routinely answer an empty string for a number
// field when verdict=unverified, or append a unit to a numeric string such as
// "140ms". Both mean "no measurement", not a schema error: failing the whole
// exit over them turns an honest unverified conclusion into a failed chain.
func (o *OptimizationResult) UnmarshalJSON(data []byte) error {
	type optimizationResultAlias OptimizationResult
	aux := struct {
		*optimizationResultAlias
		MeasuredValue json.RawMessage `json:"measured_value"`
		TargetMet     json.RawMessage `json:"target_met"`
	}{optimizationResultAlias: (*optimizationResultAlias)(o)}

	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}

	measured, err := parseOptionalMeasurement(aux.MeasuredValue)
	if err != nil {
		return fmt.Errorf("measured_value %w", err)
	}
	o.MeasuredValue = measured

	targetMet, err := parseOptionalBool(aux.TargetMet)
	if err != nil {
		return fmt.Errorf("target_met %w", err)
	}
	o.TargetMet = targetMet

	// verdict=unverified means "no re-measurement was possible". A model that
	// also fills observed_gain usually copied its expected gain into the wrong
	// field; keeping it would make Validate reject an otherwise correct exit
	// after the chain had no turns left to correct it. Normalize the optional
	// measurement fields away, which is what the schema says unverified means.
	if strings.EqualFold(strings.TrimSpace(o.Verdict), "unverified") {
		o.ObservedGain = ""
		o.MeasuredAgainst = ""
		o.MeasuredValue = nil
		o.TargetMet = nil
	}

	return nil
}

// measurementNumber accepts a JSON number or a numeric string. The leading
// number is enough for values the model writes as "140ms" or "200 MB"; the
// schema already requires the unit to match the goal, so the unit itself is
// not part of the arithmetic.
var measurementNumber = regexp.MustCompile(`[-+]?[0-9]+(?:\.[0-9]+)?`)

func parseOptionalMeasurement(raw json.RawMessage) (*float64, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		return nil, nil
	}

	if strings.HasPrefix(text, `"`) {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, fmt.Errorf("必须是数字或数字字符串: %w", err)
		}
		text = strings.TrimSpace(value)
		if text == "" || strings.EqualFold(text, "null") {
			return nil, nil
		}
	}

	if value, err := strconv.ParseFloat(text, 64); err == nil {
		return &value, nil
	}
	if match := measurementNumber.FindString(text); match != "" {
		if value, err := strconv.ParseFloat(match, 64); err == nil {
			return &value, nil
		}
	}

	return nil, fmt.Errorf("必须是数字或数字字符串，收到 %q", text)
}

func parseOptionalBool(raw json.RawMessage) (*Bool, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	text := strings.TrimSpace(strings.ToLower(string(raw)))
	if text == "" || text == "null" || text == `""` {
		return nil, nil
	}

	var value Bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}

	return &value, nil
}

type TriageResult struct {
	Severity     string        `json:"severity" jsonschema:"required,type=string" jsonschema_description:"分级：critical / high / medium / low / info"`
	BlastRadius  string        `json:"blast_radius" jsonschema:"required" jsonschema_description:"影响谁、多大范围、从哪一刻开始"`
	KnownPattern *Bool         `json:"known_pattern" jsonschema:"type=boolean" jsonschema_description:"是否命中已知故障模式；命中时在 result 里写出模式名或历史事故号"`
	Result       string        `json:"result" jsonschema:"required" jsonschema_description:"完整技术报告：判断、依据、还缺什么。这段文字是事故指挥唯一能看到的内容"`
	Evidence     EvidenceItems `json:"evidence" jsonschema:"required,type=array" jsonschema_description:"至少一条能靠 query 复现的证据"`
	Message      string        `json:"message,omitempty" jsonschema_description:"一句话交给事故指挥"`
}

type LogFinding struct {
	Pattern  string        `json:"pattern" jsonschema:"required" jsonschema_description:"错误模式：正则可直接匹配的原文特征，而不是「报错很多」这类概括"`
	Onset    string        `json:"onset" jsonschema:"required" jsonschema_description:"这个错误模式首次出现的时刻，必须与告警时间对齐"`
	Result   string        `json:"result" jsonschema:"required" jsonschema_description:"完整技术报告：查了哪些日志、模式是什么、首次出现时间、与告警的先后关系"`
	Evidence EvidenceItems `json:"evidence" jsonschema:"required,type=array" jsonschema_description:"至少一条能靠 query 复现的证据"`
	Message  string        `json:"message,omitempty" jsonschema_description:"一句话交给事故指挥"`
}

type MetricFinding struct {
	Metric   string        `json:"metric" jsonschema:"required" jsonschema_description:"指标名与标签，例如 container_memory_working_set_bytes{pod=\"payments-api\"}"`
	Onset    string        `json:"onset" jsonschema:"required" jsonschema_description:"拐点时刻（数值开始异常的那一点），不是发现异常的时刻"`
	Result   string        `json:"result" jsonschema:"required" jsonschema_description:"完整技术报告：查了哪些指标、拐点前后数值、与告警的先后关系"`
	Evidence EvidenceItems `json:"evidence" jsonschema:"required,type=array" jsonschema_description:"至少一条能靠 query 复现的证据"`
	Message  string        `json:"message,omitempty" jsonschema_description:"一句话交给事故指挥"`
}

type ChangeFinding struct {
	Change   string        `json:"change" jsonschema:"required" jsonschema_description:"谁在什么时候改了什么：发布版本、配置项、依赖升级或扩缩容"`
	Onset    string        `json:"onset" jsonschema:"required" jsonschema_description:"变更生效时刻；与告警时间的间隔要写进 result"`
	Result   string        `json:"result" jsonschema:"required" jsonschema_description:"完整技术报告：查了哪些变更记录、时间线、与告警的先后关系"`
	Evidence EvidenceItems `json:"evidence" jsonschema:"required,type=array" jsonschema_description:"至少一条能靠 query 复现的证据"`
	Message  string        `json:"message,omitempty" jsonschema_description:"一句话交给事故指挥"`
}

func (d Diagnosis) Validate() error {
	rootCause := strings.TrimSpace(d.RootCause)
	if rootCause == "" && len(d.Evidence) == 0 {
		return Refuse("diagnosis 参数为空：这条报错本身就是一次工具调用失败，不要针对这个报错写诊断，也不要把报错内容当成 evidence。请直接重新提交真实诊断：复用本 subtask 已成功执行的工具调用作为证据（例如 ops_containers 的容器状态、ops_logs source=<容器名> lines=200 的日志原文），只改本次调用。")
	}
	if rootCause == "" {
		return fmt.Errorf("root_cause 为空：写清是哪个组件、什么机制失效，而不是复述现象")
	}
	if err := validateEvidence(d.Evidence, 2); err != nil {
		return err
	}
	if err := validateCitedToolNames(d.Evidence); err != nil {
		return err
	}
	if len(d.TargetEvidence) > 0 {
		if err := validateEvidence(d.TargetEvidence, 1); err != nil {
			return fmt.Errorf("target_evidence: %w", err)
		}
		if err := validateCitedToolNames(d.TargetEvidence); err != nil {
			return fmt.Errorf("target_evidence: %w", err)
		}
	}
	if d.Confidence == nil {
		return fmt.Errorf("confidence 缺失：填 0 到 1 之间的数值；不确定就写低分并说明还缺什么证据")
	}
	if c := *d.Confidence; c < 0 || c > 1 {
		return fmt.Errorf("confidence=%v 超出 0 到 1 的范围", c)
	}
	if strings.TrimSpace(d.BlastRadius) == "" {
		return fmt.Errorf("blast_radius 为空：写清影响谁、多大范围、从哪一刻开始")
	}
	if strings.TrimSpace(d.Recommendation.Action) == "" {
		return fmt.Errorf("recommendation.action 为空：写人下一步该做什么；确认不用动也要写「无需动作」")
	}
	if err := validateRisk(d.Recommendation.Risk); err != nil {
		return err
	}
	if strings.TrimSpace(d.Recommendation.Rollback) == "" {
		return fmt.Errorf("recommendation.rollback 为空：写清怎么撤销这个建议动作；无需撤销也要写「无需撤销」")
	}
	if d.NeedsHuman == nil {
		return fmt.Errorf("needs_human 缺失：除非结论完整且建议动作是「无需动作」，否则填 true")
	}

	return nil
}

// ValidateTargetBinding applies the incident-ticket contract: a diagnosis for
// a bound target must say which target evidence it used and why host noise was
// excluded. A diagnosis without that is capped at low confidence and cannot
// feed an automatic ticket.
func (d Diagnosis) ValidateTargetBinding(required bool) error {
	if !required {
		return nil
	}
	if len(d.TargetEvidence) == 0 {
		return fmt.Errorf("target_evidence 缺失：引用目标容器/进程的真实工具结果；目标不可达时用 ops_containers 证明目标不存在，并说明未用其他容器替代")
	}
	if strings.TrimSpace(d.NoiseExclusion) == "" {
		return fmt.Errorf("noise_exclusion 缺失：写清看到的同宿主干扰信号、与目标的对照、为什么排除")
	}

	return nil
}

func (r TriageResult) Validate() error {
	if err := validateEnum("severity", r.Severity, []string{"critical", "high", "medium", "low", "info"}); err != nil {
		return err
	}
	if strings.TrimSpace(r.BlastRadius) == "" {
		return fmt.Errorf("blast_radius 为空：写清影响谁、多大范围、从哪一刻开始")
	}
	if r.KnownPattern == nil {
		return fmt.Errorf("known_pattern 缺失：命中已知故障模式填 true 并写出模式名，否则填 false")
	}
	if err := validateFindingBody("triage", analystToolset[TriageToolName], r.Result, r.Evidence); err != nil {
		return err
	}

	return nil
}

func (f LogFinding) Validate() error {
	if strings.TrimSpace(f.Pattern) == "" {
		return fmt.Errorf("pattern 为空：写工具有返回、能被正则直接匹配的原文特征")
	}
	if strings.TrimSpace(f.Onset) == "" {
		return fmt.Errorf("onset 为空：写这个错误模式首次出现的时刻")
	}
	return validateFindingBody("log", analystToolset[LogAnalystToolName], f.Result, f.Evidence)
}

func (f MetricFinding) Validate() error {
	if strings.TrimSpace(f.Metric) == "" {
		return fmt.Errorf("metric 为空：写指标名与标签，别人靠它复现查询")
	}
	if strings.TrimSpace(f.Onset) == "" {
		return fmt.Errorf("onset 为空：写数值开始异常的那一刻，而不是你发现它的时刻")
	}
	return validateFindingBody("metric", analystToolset[MetricsAnalystToolName], f.Result, f.Evidence)
}

func (f ChangeFinding) Validate() error {
	if strings.TrimSpace(f.Change) == "" {
		return fmt.Errorf("change 为空：写谁在什么时候改了什么")
	}
	if strings.TrimSpace(f.Onset) == "" {
		return fmt.Errorf("onset 为空：写变更生效的时刻")
	}
	return validateFindingBody("change", analystToolset[ChangeAnalystToolName], f.Result, f.Evidence)
}

func validateFindingBody(role string, allowed []string, result string, evidence []EvidenceItem) error {
	if strings.TrimSpace(result) == "" {
		return fmt.Errorf("%s 的 result 为空：写出完整技术报告（查了什么、看到什么、结论是什么），这是事故指挥唯一能看到的输入", role)
	}
	if err := validateEvidence(evidence, 1); err != nil {
		return err
	}
	if guard, err := NewRoleGuard(findingRoleName(role)); err == nil {
		for i, item := range evidence {
			// fact:<id> is a reference to a fact the task already supplied,
			// not a claim that this role gathered change evidence. The source
			// normalizer maps it to "changes", which is outside several role
			// allow-lists and used to reject otherwise valid findings.
			if item.IsFactQuery() {
				continue
			}
			if !guard.AllowsEvidenceSource(item.Source) {
				return fmt.Errorf(
					"evidence[%d].source=%q 不在 %s 允许的来源里：%s。只改这一条，同一次调用里的其余字段原样保留",
					i, item.Source, guard.Role(), strings.Join(RoleAllowedEvidenceSources(guard.Role()), " / "),
				)
			}
		}
	}
	return validateCitedTools(role, allowed, evidence)
}

func findingRoleName(role string) string {
	switch role {
	case "triage":
		return TriageToolName
	case "log":
		return LogAnalystToolName
	case "metric":
		return MetricsAnalystToolName
	case "change":
		return ChangeAnalystToolName
	default:
		return role
	}
}

// validateCitedTools holds a specialist to the tools its role has: a finding
// whose evidence names a tool the caller cannot run was gathered by someone else
// or by nobody, and either way the analyst is closing a hypothesis it could not
// have tested.
func validateCitedTools(role string, allowed []string, evidence []EvidenceItem) error {
	for i, item := range evidence {
		if item.IsFactQuery() {
			continue
		}
		cited := citedTools(item.Query)
		if len(cited) == 0 {
			return fmt.Errorf(
				"evidence[%d].query 没有点名工具（原文：%s）：以工具 id 开头写清你实际调用了什么（%s 能用：%s），excerpt 才是工具返回的原文；只改这一条，同一次调用里的其余字段原样保留",
				i, quoteField(item.Query), role, strings.Join(allowed, " / "),
			)
		}
		for _, tool := range cited {
			if !slices.Contains(allowed, tool) {
				return fmt.Errorf(
					"evidence[%d].query 引用了 %s，而 %s 的工具表里没有它（只有 %s）：这条证据要么是别的角色取的，要么没有取过；换一条你自己能看到读数的证据（原文：%s）。只改这一条，同一次调用里的其余字段原样保留",
					i, tool, role, strings.Join(allowed, " / "), quoteField(item.Query),
				)
			}
		}
	}

	return nil
}

// validateCitedToolNames is the weaker half of the same check, for the exit a
// commander closes on: it may legitimately quote any role's reading, so the only
// thing worth enforcing is that the query names a tool at all rather than a
// paragraph about one.
func validateCitedToolNames(evidence []EvidenceItem) error {
	for i, item := range evidence {
		if item.IsFactQuery() {
			continue
		}
		if len(citedTools(item.Query)) == 0 && !citedRole(item.Query) {
			// Name the ids instead of describing them. A flow died here because
			// the analyst wrote "metrics_analyst start=-6h ..." — its own role,
			// not a tool — and the refusal only said "以工具 id 开头", so every
			// retry reproduced the same mistake until the chain hit its limit.
			// A commander may legitimately hand over a specialist's reading, so a
			// role-prefixed query is accepted; otherwise quote the concrete ids.
			return fmt.Errorf(
				"evidence[%d].query 没有点名工具或分析角色（原文：%s）：以工具 id 开头（例如 ops_logs source=<容器名>、prom_query metric=<指标名>），或者以分析角色名开头（例如 change_analyst: 72小时内变更分析、log_analyst: 容器启动失败）。可用的工具 id 是 %s。只改这一条，同一次调用里的其余字段原样保留",
				i, quoteField(item.Query), strings.Join(sortedEvidenceToolIDs(), " / "),
			)
		}
	}

	return nil
}

// sortedEvidenceToolIDs is the key list of evidenceToolIDs in a stable order, so
// a refusal quotes the same ids in the same order every time instead of following
// Go's map iteration.
func sortedEvidenceToolIDs() []string {
	ids := make([]string, 0, len(evidenceToolIDs))
	for id := range evidenceToolIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// sortedEvidenceToolIDsForRole is the role-scoped form of the same list. The
// exit schema is read by one role, so its examples must name only tools that
// role can run; the commander sees the union because it may quote any analyst.
func sortedEvidenceToolIDsForRole(role string) []string {
	allowed := RoleToolset(role)
	if len(allowed) == 0 {
		return sortedEvidenceToolIDs()
	}

	ids := make([]string, 0, len(allowed))
	for id := range evidenceToolIDs {
		if slices.Contains(allowed, id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)

	return ids
}

// citedTools lists the tool ids a query names, in the order they appear.
func citedTools(query string) []string {
	fields := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !(r == '_' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})

	var cited []string
	for _, field := range fields {
		if _, ok := evidenceToolIDs[field]; ok && !slices.Contains(cited, field) {
			cited = append(cited, field)
		}
	}
	return cited
}

// citedRoleName reports which analyst role a query opens with.
// A commander closing a diagnosis may quote a specialist's reading as
// "change_analyst: ..." rather than naming the tool that specialist ran. The
// reading is still traceable to a role, and refusing it used to kill the whole
// diagnosis after the model repeated the same phrasing through every retry.
func citedRoleName(query string) string {
	trimmed := strings.ToLower(strings.TrimSpace(query))
	for _, role := range roleOrder {
		if !strings.HasPrefix(trimmed, role) {
			continue
		}
		rest := trimmed[len(role):]
		if rest == "" {
			return role
		}
		// A longer identifier that merely starts with a role name is not a role
		// citation: change_analyst_v2 is a different, unknown thing.
		if rest[0] == '_' || rest[0] >= 'a' && rest[0] <= 'z' || rest[0] >= '0' && rest[0] <= '9' {
			continue
		}
		return role
	}

	return ""
}

func citedRole(query string) bool {
	return citedRoleName(query) != ""
}

// quoteField puts a submitted value back into the error that refuses it. Without
// it the message names the index of the offending item and nothing about what the
// item said, so the correction pass answers in its own words: prose for a field
// that wants a tool id reads as a different complaint, and a model that cannot
// recognise its own value cannot fix it — each round spends the retries of the
// whole call again, and the last round ends the chain.
func quoteField(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "空"
	}

	runes := []rune(trimmed)
	if len(runes) > quotedFieldLimit {
		return string(runes[:quotedFieldLimit]) + "…"
	}

	return trimmed
}

func validateEvidence(evidence []EvidenceItem, want int) error {
	if len(evidence) < want {
		return fmt.Errorf("evidence 只有 %d 条，至少 %d 条：每条要能在同名 source 上用 query 复现", len(evidence), want)
	}
	for i, item := range evidence {
		evidence[i].Source = normalizeEvidenceSource(item.Source)
		if err := validateEnum(fmt.Sprintf("evidence[%d].source", i), evidence[i].Source, evidenceSources); err != nil {
			return err
		}
		if strings.TrimSpace(item.Query) == "" {
			return fmt.Errorf("evidence[%d].query 为空：写你实际调用的工具和参数；只改这一条，同一次调用里的其余字段原样保留", i)
		}
		if item.IsFactQuery() {
			id := factQueryID(item.Query)
			if id == "" {
				return Refuse("evidence[%d].query=%q 缺少事实 id：fact:<id> 里的 <id> 必须是纯数字（题目或子任务记录里的真实编号）；只改这一条，同一次调用里的其余字段原样保留", i, quoteField(item.Query))
			}
			if !isNumericFactID(id) {
				return Refuse("evidence[%d].query=%q 不是可引用的事实：fact:<id> 里的 <id> 必须是纯数字（题目或子任务记录里的真实编号）。工具报错、handler error、你自己的失败信息不是事实，不能写成 fact；请改为引用你已成功执行的工具调用（例如 ops_containers、ops_logs source=<容器名> lines=200），只改这一条，同一次调用里的其余字段原样保留", i, quoteField(item.Query))
			}
		}
		if strings.TrimSpace(item.Timestamp) == "" {
			return fmt.Errorf("evidence[%d].timestamp 为空：写证据对应的时刻，与告警时间对齐；只改这一条，同一次调用里的其余字段原样保留", i)
		}
		if isPlaceholderEvidenceTimestamp(item.Timestamp) {
			return fmt.Errorf("evidence[%d].timestamp=%q 是零值或模板占位时间：请写工具实际返回或与告警对齐的证据时刻；无法精确到秒时写 HH:MM:SS、采集时间窗或当前采集时间（%s），不要编造 1970/0001/2025-01-01 占位时间。只改这一条，同一次调用里的其余字段原样保留", i, quoteField(item.Timestamp), time.Now().Format("2006-01-02 15:04:05"))
		}
		if strings.TrimSpace(item.Excerpt) == "" {
			return fmt.Errorf("evidence[%d].excerpt 为空：贴工具返回的原文片段，不要转述；只改这一条，同一次调用里的其余字段原样保留", i)
		}
	}
	if EvidenceItems(evidence).HasOnlyFactQueries() {
		return Refuse("evidence 全部是 fact:<id> 补充事实：如果你要汇总已有子任务证据，请用 subtask_list 后引用真实数字 fact id；否则直接引用你已成功执行的工具调用（例如 ops_logs source=<容器名> lines=200、ops_containers）。fact:<id> 只能作为补充，不能替代工具取证；只改这一条，同一次调用里的其余字段原样保留")
	}

	return nil
}

func isPlaceholderEvidenceTimestamp(timestamp string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(timestamp))
	for _, prefix := range []string{"1970-01-01", "0001-01-01", "2025-01-01"} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}

	return false
}

// ValidateEvidenceAgainstExecutedTools rejects evidence whose leading tool id
// was never called in this flow. Only the leading tool id is checked so a
// legitimate query can still mention another tool name or path in its free
// text. An explicit unavailability note (for example "prom_query 不可用") is
// allowed because it reports a missing capability rather than fabricated data.
func ValidateEvidenceAgainstExecutedTools(evidence []EvidenceItem, executedTools map[string]bool) error {
	for i, item := range evidence {
		if item.IsFactQuery() {
			continue
		}
		tool := leadingEvidenceTool(item.Query)
		if tool == "" || executedTools[tool] {
			continue
		}
		if evidenceQueryAdmitsUnavailable(item.Query) {
			continue
		}

		executed := sortedExecutedTools(executedTools)
		available := "无"
		if len(executed) > 0 {
			available = strings.Join(executed, " / ")
		}
		return fmt.Errorf(
			"evidence[%d].query 引用了本 flow 从未调用过的工具 %s（原文：%s）：evidence 只能引用本 flow 实际执行过的工具输出（本 flow 调用过：%s）。如果 %s 确实不可用，请在 query 中明确写明不可用/未配置，或改成引用实际调用过的工具。只改这一条，同一次调用里的其余字段原样保留",
			i, tool, quoteField(item.Query), quoteField(available), tool,
		)
	}

	return nil
}

// EvidenceNeedsFactIDs reports whether any item cites a fact whose numeric ID
// must be checked against the current flow's task and subtask records.
func EvidenceNeedsFactIDs(evidence []EvidenceItem) bool {
	for _, item := range evidence {
		if item.IsFactQuery() {
			return true
		}
	}

	return false
}

// EvidenceNeedsRoleAttribution reports whether any item opens with a role name
// whose subtask and tool-call attribution must be checked.
func EvidenceNeedsRoleAttribution(evidence []EvidenceItem) bool {
	for _, item := range evidence {
		if !item.IsFactQuery() && citedRoleName(item.Query) != "" {
			return true
		}
	}

	return false
}

// ValidateEvidenceAgainstFlow enforces reproducibility against the current
// flow's tool calls, fact IDs, subtask roles and ops_baseline labels.
func ValidateEvidenceAgainstFlow(evidence []EvidenceItem, flow EvidenceFlowContext) error {
	if err := ValidateEvidenceAgainstExecutedTools(evidence, flow.ExecutedTools); err != nil {
		return err
	}

	for i, item := range evidence {
		if item.IsFactQuery() {
			if err := validateFlowFactQuery(i, item, flow.FactIDs); err != nil {
				return err
			}
			continue
		}
		if role := citedRoleName(item.Query); role != "" {
			if err := validateFlowRoleEvidence(i, item, role, flow); err != nil {
				return err
			}
		}
		if err := validateFlowBaselineLabel(i, item, flow.Calls); err != nil {
			return err
		}
	}

	return nil
}

func validateFlowFactQuery(index int, item EvidenceItem, knownIDs map[int64]struct{}) error {
	if knownIDs == nil {
		return nil
	}
	rawID := factQueryID(item.Query)
	if id, err := strconv.ParseInt(rawID, 10, 64); err == nil {
		if _, ok := knownIDs[id]; ok {
			return nil
		}
	}

	return Refuse(
		"evidence[%d].query=%q 引用了本 flow 不存在的事实编号：fact:<id> 必须是当前 flow 真实 task/subtask 的 id，不能写 0/1/2 之类的序号。请用 subtask_list 查看真实编号后原样引用，或改为引用已成功执行的工具调用（例如 ops_logs source=<容器名> lines=200）。只改这一条，同一次调用里的其余字段原样保留",
		index, quoteField(item.Query),
	)
}

func validateFlowRoleEvidence(index int, item EvidenceItem, role string, flow EvidenceFlowContext) error {
	if !flow.SubtaskRolesLoaded {
		return nil
	}

	if subtaskID, actualRole, ok := mismatchedRoleSubtask(item.Query, role, flow.SubtaskRoles); ok {
		return Refuse(
			"evidence[%d].query 以 %s 角色引用子任务 %d（原文：%s），但该子任务实际由 %s 执行：请按真实执行角色改写，或直接引用实际工具调用。只改这一条，同一次调用里的其余字段原样保留",
			index, role, subtaskID, quoteField(item.Query), actualRole,
		)
	}

	roleHasSubtask := false
	for _, assigned := range flow.SubtaskRoles {
		normalized := strings.ToLower(strings.TrimSpace(assigned))
		if normalized == "" {
			continue
		}
		if normalized == role {
			roleHasSubtask = true
			break
		}
	}
	if !roleHasSubtask {
		return Refuse(
			"evidence[%d].query 以 %s 角色引用证据（原文：%s），但本 flow 没有 %s 的子任务记录：请改为真实执行角色，或直接引用实际调用过的工具和参数（例如 ops_logs source=<容器名> lines=200）。只改这一条，同一次调用里的其余字段原样保留",
			index, role, quoteField(item.Query), role,
		)
	}

	containers := flowContainersMentioned(item.Query, flow.Calls)
	toolFilter := flowRelevantTools(item.Query)
	if len(containers) > 0 {
		for _, container := range containers {
			actualRoles := rolesForContainer(flow.Calls, container, toolFilter)
			if len(actualRoles) == 0 && len(toolFilter) > 0 {
				actualRoles = rolesForContainer(flow.Calls, container, nil)
			}
			if len(actualRoles) == 0 {
				continue
			}
			if !slices.Contains(actualRoles, role) {
				return Refuse(
					"evidence[%d].query 以 %s 角色引用容器 %s（原文：%s），但本 flow 中该容器的实际取证角色是 %s：请改为真实执行角色，或直接引用实际调用过的工具和参数（例如 ops_logs source=%s lines=200）。只改这一条，同一次调用里的其余字段原样保留",
					index, role, container, quoteField(item.Query), strings.Join(actualRoles, " / "), container,
				)
			}
		}
		return nil
	}

	if len(toolFilter) == 0 {
		return nil
	}
	actualRoles := make(map[string]struct{})
	attributed := 0
	for _, call := range flow.Calls {
		callRole := strings.ToLower(strings.TrimSpace(call.Role))
		if callRole == "" || !slices.Contains(toolFilter, call.Name) {
			continue
		}
		attributed++
		actualRoles[callRole] = struct{}{}
	}
	if attributed == 0 {
		return nil
	}
	if _, ok := actualRoles[role]; ok {
		return nil
	}
	return Refuse(
		"evidence[%d].query 以 %s 角色引用 %s（原文：%s），但本 flow 中该工具的实际执行角色是 %s：请改为真实执行角色，或直接引用实际工具调用。只改这一条，同一次调用里的其余字段原样保留",
		index, role, strings.Join(toolFilter, " / "), quoteField(item.Query), strings.Join(sortedStringSet(actualRoles), " / "),
	)
}

func mismatchedRoleSubtask(query, role string, subtaskRoles map[int64]string) (int64, string, bool) {
	ids := make([]int64, 0, len(subtaskRoles))
	for id := range subtaskRoles {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	lower := strings.ToLower(query)
	for _, id := range ids {
		assigned := strings.ToLower(strings.TrimSpace(subtaskRoles[id]))
		if assigned == "" || assigned == role {
			continue
		}
		if containsEvidenceIdentifier(lower, strconv.FormatInt(id, 10)) {
			return id, assigned, true
		}
	}

	return 0, "", false
}

func flowContainersMentioned(query string, calls []EvidenceFlowCall) []string {
	known := make(map[string]string)
	for _, call := range calls {
		for _, container := range evidenceCallContainerFields(call) {
			lower := strings.ToLower(container)
			if _, ok := known[lower]; !ok {
				known[lower] = container
			}
		}
	}
	if len(known) == 0 {
		return nil
	}

	variants := expandEvidenceBraces(query)
	matched := make([]string, 0)
	for lower, name := range known {
		for _, variant := range variants {
			if containsEvidenceIdentifier(strings.ToLower(variant), lower) {
				matched = append(matched, name)
				break
			}
		}
	}
	sort.Slice(matched, func(i, j int) bool {
		if len(matched[i]) != len(matched[j]) {
			return len(matched[i]) > len(matched[j])
		}
		return matched[i] < matched[j]
	})

	return matched
}

func evidenceCallContainerFields(call EvidenceFlowCall) []string {
	var args map[string]any
	if err := json.Unmarshal([]byte(call.Args), &args); err != nil {
		return nil
	}

	containers := make([]string, 0, 2)
	for _, key := range []string{"source", "container"} {
		value, ok := args[key].(string)
		if !ok {
			continue
		}
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			containers = append(containers, trimmed)
		}
	}

	return containers
}

func flowRelevantTools(query string) []string {
	if tools := citedTools(query); len(tools) > 0 {
		return tools
	}
	if strings.Contains(query, "日志") {
		return []string{OpsLogsToolName}
	}
	if strings.Contains(query, "基线") {
		return []string{OpsBaselineToolName}
	}
	if strings.Contains(query, "容器状态") {
		return []string{OpsContainersToolName}
	}
	if strings.Contains(query, "指标") {
		return []string{PromQueryToolName}
	}

	return nil
}

func rolesForContainer(calls []EvidenceFlowCall, container string, toolFilter []string) []string {
	roles := make(map[string]struct{})
	lowerContainer := strings.ToLower(container)
	for _, call := range calls {
		callRole := strings.ToLower(strings.TrimSpace(call.Role))
		if callRole == "" {
			continue
		}
		if len(toolFilter) > 0 && !slices.Contains(toolFilter, call.Name) {
			continue
		}
		if !evidenceCallMentionsContainer(call, lowerContainer) {
			continue
		}
		roles[callRole] = struct{}{}
	}

	return sortedStringSet(roles)
}

func evidenceCallMentionsContainer(call EvidenceFlowCall, lowerContainer string) bool {
	for _, container := range evidenceCallContainerFields(call) {
		if strings.EqualFold(container, lowerContainer) {
			return true
		}
	}
	if containsEvidenceIdentifier(strings.ToLower(call.Args), lowerContainer) {
		return true
	}

	return containsEvidenceIdentifier(strings.ToLower(call.Result), lowerContainer)
}

func sortedStringSet(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		if value != "" {
			out = append(out, value)
		}
	}
	sort.Strings(out)

	return out
}

type baselineSample struct {
	Label    string
	SampleID string
}

var baselineCollectedLabel = regexp.MustCompile(`已采集基线\s+"([^"]+)"`)

func validateFlowBaselineLabel(index int, item EvidenceItem, calls []EvidenceFlowCall) error {
	if !slices.Contains(citedTools(item.Query), OpsBaselineToolName) {
		return nil
	}
	claimed, found := baselineLabelInQuery(item.Query)
	if !found || claimed == "" {
		return nil
	}

	samples := baselineSamplesFromCalls(calls)
	if len(samples) == 0 {
		return Refuse(
			"evidence[%d].query 写了 ops_baseline label=%q（原文：%s），但本 flow 没有成功的 ops_baseline 调用可核对 label：请先采集基线并原样引用返回的真实 label 或采样编号。只改这一条，同一次调用里的其余字段原样保留",
			index, quoteField(claimed), quoteField(item.Query),
		)
	}

	sampleIDs := baselineSampleIDsInQuery(item.Query)
	hasMatchedSample := false
	hasConcreteSampleLabel := false
	for _, sampleID := range sampleIDs {
		for _, sample := range samples {
			if sample.SampleID == "" || !strings.EqualFold(sample.SampleID, sampleID) {
				continue
			}
			hasMatchedSample = true
			if sample.Label == "" {
				continue
			}
			hasConcreteSampleLabel = true
			if sample.Label == claimed {
				return nil
			}
		}
	}
	if hasMatchedSample && hasConcreteSampleLabel {
		return baselineLabelRefusal(index, item, claimed, samples)
	}

	for _, sample := range samples {
		if sample.Label == claimed {
			return nil
		}
	}

	return baselineLabelRefusal(index, item, claimed, samples)
}

func baselineLabelRefusal(index int, item EvidenceItem, claimed string, samples []baselineSample) error {
	return Refuse(
		"evidence[%d].query 里的 ops_baseline label=%q 不是本 flow 实际调用 label（原文：%s）：实际采集记录是 %s。label 必须原样引用，不能改写标签或把采样编号当 label；需要对比时写真实 label 或采样编号 base-N。只改这一条，同一次调用里的其余字段原样保留",
		index, quoteField(claimed), quoteField(item.Query), formatBaselineSamples(samples),
	)
}

func baselineSamplesFromCalls(calls []EvidenceFlowCall) []baselineSample {
	samples := make([]baselineSample, 0)
	seen := make(map[string]struct{})
	for _, call := range calls {
		if call.Name != OpsBaselineToolName {
			continue
		}
		var args struct {
			Label string `json:"label"`
		}
		label := ""
		if json.Unmarshal([]byte(call.Args), &args) == nil {
			label = strings.TrimSpace(args.Label)
		}
		sampleID := baselineSampleIDFromResult(call.Result)
		if label == "" {
			if match := baselineCollectedLabel.FindStringSubmatch(call.Result); len(match) >= 2 {
				label = strings.TrimSpace(match[1])
			}
		}
		if label == "" && sampleID == "" {
			continue
		}
		key := label + "\x00" + sampleID
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		samples = append(samples, baselineSample{Label: label, SampleID: sampleID})
	}

	return samples
}

func baselineSampleIDFromResult(result string) string {
	idx := strings.Index(result, "采样编号")
	if idx < 0 {
		return ""
	}
	ids := baselineSampleIDsInQuery(result[idx+len("采样编号"):])
	if len(ids) == 0 {
		return ""
	}

	return ids[0]
}

func baselineSampleIDsInQuery(query string) []string {
	lower := strings.ToLower(query)
	ids := make([]string, 0, 1)
	seen := make(map[string]struct{})
	for offset := 0; offset < len(lower); {
		rel := strings.Index(lower[offset:], "base-")
		if rel < 0 {
			break
		}
		start := offset + rel
		end := start + len("base-")
		for end < len(lower) && lower[end] >= '0' && lower[end] <= '9' {
			end++
		}
		if end == start+len("base-") {
			offset = start + len("base-")
			continue
		}
		if evidenceIdentifierBoundaryBefore(lower, start) && evidenceIdentifierBoundaryAfter(lower, end) {
			id := lower[start:end]
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
		offset = end
	}

	return ids
}

func baselineLabelInQuery(query string) (string, bool) {
	lower := strings.ToLower(query)
	for offset := 0; offset < len(lower); {
		rel := strings.Index(lower[offset:], "label")
		if rel < 0 {
			return "", false
		}
		start := offset + rel
		end := start + len("label")
		if start > 0 && evidenceIdentifierByte(lower[start-1]) {
			offset = end
			continue
		}
		pos := end
		for pos < len(query) && (query[pos] == ' ' || query[pos] == '\t') {
			pos++
		}
		if pos >= len(query) || query[pos] != '=' {
			offset = end
			continue
		}
		pos++
		for pos < len(query) && (query[pos] == ' ' || query[pos] == '\t') {
			pos++
		}
		if pos >= len(query) {
			return "", true
		}
		if query[pos] == '"' || query[pos] == '\'' {
			quote := query[pos]
			pos++
			valueStart := pos
			for pos < len(query) && query[pos] != quote {
				pos++
			}
			return strings.TrimSpace(query[valueStart:pos]), true
		}
		value := query[pos:]
		if cut := strings.IndexAny(value, " \t\r\n,，;；()（）[]【】。"); cut >= 0 {
			value = value[:cut]
		}
		return strings.TrimRight(strings.TrimSpace(value), ",，;；、)）]】。"), true
	}

	return "", false
}

func formatBaselineSamples(samples []baselineSample) string {
	parts := make([]string, 0, len(samples))
	for _, sample := range samples {
		switch {
		case sample.Label != "" && sample.SampleID != "":
			parts = append(parts, fmt.Sprintf("%q（%s）", sample.Label, sample.SampleID))
		case sample.Label != "":
			parts = append(parts, fmt.Sprintf("%q", sample.Label))
		case sample.SampleID != "":
			parts = append(parts, sample.SampleID)
		}
	}
	if len(parts) > 6 {
		parts = append(parts[:6], "…")
	}

	return strings.Join(parts, "、")
}

func expandEvidenceBraces(text string) []string {
	const maxVariants = 32
	open := strings.IndexByte(text, '{')
	if open < 0 {
		return []string{text}
	}
	depth := 0
	close := -1
	for i := open; i < len(text); i++ {
		switch text[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				close = i
			}
		}
		if close >= 0 {
			break
		}
	}
	if close < 0 {
		return []string{text}
	}
	options := splitBraceOptions(text[open+1 : close])
	if len(options) < 2 {
		return []string{text}
	}
	prefix, suffix := text[:open], text[close+1:]
	variants := make([]string, 0, len(options))
	for _, option := range options {
		for _, expanded := range expandEvidenceBraces(prefix + option + suffix) {
			variants = append(variants, expanded)
			if len(variants) >= maxVariants {
				return variants
			}
		}
	}

	return variants
}

func splitBraceOptions(content string) []string {
	parts := make([]string, 0, 2)
	depth, start := 0, 0
	for i := 0; i < len(content); i++ {
		switch content[i] {
		case '{':
			depth++
		case '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				parts = append(parts, content[start:i])
				start = i + 1
			}
		}
	}
	parts = append(parts, content[start:])

	return parts
}

func containsEvidenceIdentifier(text, ident string) bool {
	if ident == "" {
		return false
	}
	for offset := 0; offset < len(text); {
		rel := strings.Index(text[offset:], ident)
		if rel < 0 {
			return false
		}
		start := offset + rel
		end := start + len(ident)
		if evidenceIdentifierBoundaryBefore(text, start) && evidenceIdentifierBoundaryAfter(text, end) {
			return true
		}
		offset = start + 1
	}

	return false
}

func evidenceIdentifierBoundaryBefore(text string, start int) bool {
	if start <= 0 {
		return true
	}

	return !evidenceIdentifierByte(text[start-1])
}

func evidenceIdentifierBoundaryAfter(text string, end int) bool {
	if end >= len(text) {
		return true
	}

	return !evidenceIdentifierByte(text[end])
}

func evidenceIdentifierByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
}

func leadingEvidenceTool(query string) string {
	trimmed := strings.ToLower(strings.TrimSpace(query))
	if trimmed == "" || strings.HasPrefix(trimmed, "fact:") || citedRole(trimmed) {
		return ""
	}
	trimmed = strings.TrimLeft(trimmed, "`\"'“”‘’([{（【:：")
	if trimmed == "" {
		return ""
	}
	first := trimmed
	if idx := strings.IndexAny(first, " \t\r\n"); idx >= 0 {
		first = first[:idx]
	}
	first = strings.TrimRight(first, "`\"'”’)]}）】:：,，;；")
	if _, ok := evidenceToolIDs[first]; ok {
		return first
	}

	return ""
}

func evidenceQueryAdmitsUnavailable(query string) bool {
	lower := strings.ToLower(query)
	for _, marker := range []string{
		"不可用", "未提供", "未配置", "未启用", "无法调用", "无法使用", "不存在", "没有提供",
		"unavailable", "not available", "not configured", "not provided", "not enabled", "disabled", "does not exist",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}

	return false
}

func sortedExecutedTools(executedTools map[string]bool) []string {
	names := make([]string, 0, len(executedTools))
	for name, used := range executedTools {
		if used && strings.TrimSpace(name) != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	return names
}

func factQueryID(query string) string {
	trimmed := strings.TrimSpace(query)
	if len(trimmed) < len("fact:") || !strings.EqualFold(trimmed[:len("fact:")], "fact:") {
		return ""
	}

	return strings.TrimSpace(trimmed[len("fact:"):])
}

// isNumericFactID keeps fact references to the IDs tasks actually hand out.
// A model that treats its own handler error as a fact ("fact:diagnosis-empty-args")
// is fabricating evidence; the refusal above tells it to cite a real tool result.
func isNumericFactID(id string) bool {
	if id == "" {
		return false
	}

	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}

var riskLevels = []string{"low", "medium", "high", "unknown"}

// validateRisk accepts a level prefix and keeps the explanation that follows
// it: "low — restarting a single worker" is a valid risk statement, and
// refusing the whole sentence cost two scenarios without making the advice
// safer. A bare level is still the common case.
func validateRisk(risk string) error {
	trimmed := strings.TrimSpace(risk)
	lower := strings.ToLower(trimmed)
	for _, level := range riskLevels {
		if lower == level {
			return nil
		}
		if strings.HasPrefix(lower, level) && riskPrefixBoundary(lower[len(level):]) {
			return nil
		}
	}

	return validateEnum("recommendation.risk", risk, riskLevels)
}

func riskPrefixBoundary(rest string) bool {
	if rest == "" {
		return true
	}
	r := []rune(rest)[0]
	if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' {
		return false
	}

	return true
}

// validateEnum reports an out-of-set value together with the set itself, so the
// model can pick one instead of retrying the same word.
func validateEnum(field, value string, allowed []string) error {
	for _, candidate := range allowed {
		if value == candidate {
			return nil
		}
	}

	return fmt.Errorf("%s=%q 不在允许的值里：%s", field, value, strings.Join(allowed, " / "))
}

// Render is the text a diagnosis becomes once accepted: the subtask result, the
// report message and therefore the only place the evidence survives. Markdown
// first because a human reads it; the JSON block at the end keeps the fields
// verbatim for whatever parses the row later.
func (d Diagnosis) Render(lang string) (string, error) {
	if err := d.Validate(); err != nil {
		return "", err
	}

	l := LabelsFor(lang)

	var b strings.Builder

	b.WriteString(l.DiagnosisTitle + "\n\n")
	fmt.Fprintf(&b, "**%s**%s%s\n\n", l.RootCause, l.Sep, d.RootCause)
	fmt.Fprintf(&b, "**%s**%s%.2f\n\n", l.Confidence, l.Sep, *d.Confidence)
	fmt.Fprintf(&b, "**%s**%s%s\n\n", l.BlastRadius, l.Sep, d.BlastRadius)
	if d.NeedsHuman.Bool() {
		fmt.Fprintf(&b, "**%s**%s%s\n\n", l.NeedsHuman, l.Sep, l.Yes)
	} else {
		fmt.Fprintf(&b, "**%s**%s%s\n\n", l.NeedsHuman, l.Sep, l.No)
	}

	fmt.Fprintf(&b, "### %s\n\n", l.Evidence)
	for i, item := range d.Evidence {
		fmt.Fprintf(&b, "%d. **%s** · %s · `%s`\n\n", i+1, item.Source, item.Timestamp, item.Query)
		for _, line := range strings.Split(item.Excerpt, "\n") {
			fmt.Fprintf(&b, "   > %s\n", strings.TrimRight(line, "\r"))
		}
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "### %s\n\n", l.Recommendation)
	fmt.Fprintf(&b, "- **%s**%s%s\n", l.Action, l.Sep, d.Recommendation.Action)
	fmt.Fprintf(&b, "- **%s**%s%s\n", l.Risk, l.Sep, d.Recommendation.Risk)
	fmt.Fprintf(&b, "- **%s**%s%s\n\n", l.Rollback, l.Sep, d.Recommendation.Rollback)

	payload, err := json.Marshal(d)
	if err != nil {
		return "", fmt.Errorf("序列化诊断失败：%w", err)
	}
	fmt.Fprintf(&b, "### %s\n\n```json\n", l.Structured)
	b.Write(payload)
	b.WriteString("\n```\n")

	return b.String(), nil
}

func (o OptimizationResult) Validate() error {
	if strings.TrimSpace(o.Bottleneck) == "" {
		return fmt.Errorf("bottleneck 为空：写清瓶颈是哪个资源或哪段代码，而不是「系统有点慢」")
	}
	if strings.TrimSpace(o.Baseline) == "" {
		return fmt.Errorf("baseline 为空：没有变更前的测量结果，这次优化无法被验证")
	}
	if strings.TrimSpace(o.Proposal) == "" {
		return fmt.Errorf("proposal 为空：写清改哪个参数、改成什么值")
	}
	if strings.TrimSpace(o.ExpectedGain) == "" {
		return fmt.Errorf("expected_gain 为空：写清预期改善哪个指标、改善多少")
	}
	if err := validateEnum("verdict", o.Verdict, []string{"improved", "no_measurable_effect", "degraded", "unverified"}); err != nil {
		return err
	}
	// The verdict claims whether a measurement happened, and observed_gain is that
	// measurement. The two can disagree in both directions, and either way the
	// report would read as a result it does not have.
	if err := validateObservedGain(o.Verdict, o.ObservedGain); err != nil {
		return err
	}
	if strings.TrimSpace(o.Rollback) == "" {
		return fmt.Errorf("rollback 为空：写清怎么改回去；无需回滚也要写「无需回滚」")
	}
	if err := validateEvidence(o.Evidence, 2); err != nil {
		return err
	}
	if err := validateCitedToolNames(o.Evidence); err != nil {
		return err
	}
	if o.Confidence == nil {
		return fmt.Errorf("confidence 缺失：填 0 到 1 之间的数值")
	}
	if c := *o.Confidence; c < 0 || c > 1 {
		return fmt.Errorf("confidence=%v 超出 0 到 1 的范围", c)
	}
	return nil
}

// PerformanceGoal is the target a user declared when the flow was created, as it
// appears in the 【性能目标】 block the web form appends to the input.
type PerformanceGoal struct {
	Constraint string
	Metric     string
	Target     string

	// Op and Value are the numeric half of the goal, set only when the target
	// states a comparison such as "重启次数 < 10". Text a model can only agree
	// with; a number it can be checked against.
	Op    string
	Value *float64
}

// Empty reports whether the flow declared no goal at all, in which case every
// goal check is skipped rather than guessed.
func (g PerformanceGoal) Empty() bool {
	return g.Metric == "" && g.Target == "" && g.Constraint == ""
}

// Numeric reports whether the goal states a number the exit has to be compared
// with, as opposed to a direction the model is free to interpret.
func (g PerformanceGoal) Numeric() bool {
	return g.Value != nil && g.Op != ""
}

func (g PerformanceGoal) String() string {
	var parts []string

	if g.Metric != "" {
		parts = append(parts, "指标 "+g.Metric)
	}
	if g.Target != "" {
		parts = append(parts, "目标 "+g.Target)
	}
	if g.Constraint != "" {
		parts = append(parts, "约束 "+g.Constraint)
	}

	return strings.Join(parts, "，")
}

const performanceGoalMarker = "【性能目标】"

// ParsePerformanceGoal reads the goal block out of a flow input. It accepts the
// block wherever it sits in the message, because a user may type it by hand as
// well as get it from the form.
func ParsePerformanceGoal(input string) PerformanceGoal {
	var goal PerformanceGoal

	lines := strings.Split(input, "\n")
	inBlock := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		switch {
		case strings.Contains(trimmed, performanceGoalMarker):
			inBlock = true
			continue
		case inBlock && strings.HasPrefix(trimmed, "【"):
			inBlock = false
		case !inBlock:
			continue
		}

		key, value := splitGoalLine(trimmed)
		switch key {
		case "指标":
			goal.Metric = value
		case "目标":
			goal.Target = value
		case "约束":
			goal.Constraint = value
		}
	}

	goal.Op, goal.Value = parseGoalNumber(goal.Target)
	if goal.Op == "" {
		goal.Op, goal.Value = parseGoalNumber(goal.Constraint)
	}

	return goal
}

// goalNumber matches a comparison followed by a number anywhere in a sentence:
// the goal is written by a person, so "p99 延迟应低于 200ms" has to yield the
// same pair as "p99 < 200". Words are mapped to the operator they mean rather
// than to a guess about intent.
var goalNumber = regexp.MustCompile(`(<=|>=|≤|≥|<|>|=|不超过|低于|不高于|高于|不少于|不低于)\s*(-?[0-9]+(?:\.[0-9]+)?)`)

func parseGoalNumber(text string) (string, *float64) {
	match := goalNumber.FindStringSubmatch(text)
	if match == nil {
		return "", nil
	}

	value, err := strconv.ParseFloat(match[2], 64)
	if err != nil {
		return "", nil
	}

	return goalOp(match[1]), &value
}

func goalOp(word string) string {
	switch word {
	case "<", "低于":
		return "<"
	case "<=", "≤", "不超过", "不高于":
		return "<="
	case ">", "高于":
		return ">"
	case ">=", "≥", "不少于", "不低于":
		return ">="
	case "=":
		return "="
	default:
		return ""
	}
}

// meetsGoal is the arithmetic the model is not trusted with: whether a measured
// number satisfies the declared target.
func meetsGoal(op string, measured, target float64) bool {
	switch op {
	case "<":
		return measured < target
	case "<=":
		return measured <= target
	case ">":
		return measured > target
	case ">=":
		return measured >= target
	case "=":
		return measured == target
	default:
		return false
	}
}

func splitGoalLine(line string) (string, string) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(line, "-"), "*")
	trimmed = strings.TrimSpace(trimmed)

	for _, sep := range []string{"：", ":"} {
		if key, value, found := strings.Cut(trimmed, sep); found {
			return strings.TrimSpace(key), strings.TrimSpace(value)
		}
	}

	return "", ""
}

// ValidateAgainst applies the goal the user declared to a conclusion. A goal is a
// constraint, so it belongs in the exit schema rather than in the prompt: a
// report cannot claim an improvement on a metric nobody asked about, and cannot
// claim one at all without a before/after comparison behind it.
func (o OptimizationResult) ValidateAgainst(goal PerformanceGoal) error {
	if err := o.Validate(); err != nil {
		return err
	}
	if goal.Empty() || o.Verdict == "unverified" {
		return nil
	}
	if strings.TrimSpace(o.MeasuredAgainst) == "" {
		return fmt.Errorf("这个 flow 声明了性能目标（%s），所以 verdict=%s 时必须填 measured_against：把目标原样抄进来，再让 observed_gain 说明是否达标；确实没有复测就把 verdict 改成 unverified", goal.String(), o.Verdict)
	}
	if goal.Metric != "" && !strings.Contains(normalizeText(o.MeasuredAgainst), normalizeText(goal.Metric)) {
		return fmt.Errorf("measured_against=%q 没有提到这次 flow 要看的指标 %q：复测只能对着用户要的指标，换了指标就另开一个结论", o.MeasuredAgainst, goal.Metric)
	}
	if goal.Numeric() {
		if o.MeasuredValue == nil || o.TargetMet == nil {
			return fmt.Errorf("这个 flow 的目标带数字（%s），所以 verdict=%s 时必须填 measured_value（复测到的数值，单位与目标一致）和 target_met（复测是否达标）：代码会拿 measured_value 与目标重算一遍，只写「达标」两个字没有用", goal.String(), o.Verdict)
		}

		met := meetsGoal(goal.Op, *o.MeasuredValue, *goal.Value)
		if bool(*o.TargetMet) != met {
			return fmt.Errorf("target_met 与算术不一致：目标 %s %s，复测 measured_value=%.4g，按此计算%s达标，而 target_met 写的是%s达标。改 target_met，或检查 measured_value 是不是目标那个指标的数",
				goal.Op, formatGoalValue(*goal.Value), *o.MeasuredValue, ternary(met, "", "不"), ternary(met, "", "不"))
		}
	}

	if !o.citesDiff() {
		return fmt.Errorf("声明了性能目标就必须有一次 before/after 对比，而 evidence 里没有任何一条来自 ops_diff：先采 before，做完改动再采 after，用 ops_diff 算出差值，并把那次调用写进 query")
	}

	return nil
}

func formatGoalValue(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func ternary(condition bool, whenTrue, whenFalse string) string {
	if condition {
		return whenTrue
	}

	return whenFalse
}

func (o OptimizationResult) citesDiff() bool {
	for _, item := range o.Evidence {
		if strings.Contains(strings.ToLower(item.Query), "ops_diff") {
			return true
		}
	}

	return false
}

func normalizeText(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), ""))
}

// validateObservedGain keeps a claim of measurement and the measurement itself in
// agreement. Every verdict except unverified asserts that the change was measured,
// so each needs the numbers; unverified asserts the opposite, so it must not carry
// any.
func validateObservedGain(verdict, observed string) error {
	measured := strings.TrimSpace(observed) != ""

	if verdict == "unverified" {
		if measured {
			return fmt.Errorf("verdict=unverified 但 observed_gain 非空：unverified 表示没有复测，observed_gain 必须留空；确实复测过就按结果改判 improved、no_measurable_effect 或 degraded")
		}
		return nil
	}

	if !measured {
		if verdict == "improved" {
			return fmt.Errorf("verdict=improved 但 observed_gain 为空：没有复测就不能算改善，改判 unverified 或补上复测结果")
		}

		return fmt.Errorf("verdict=%s 但 observed_gain 为空：这个判定表示已经复测过，把 ops_diff 的实际变化写进 observed_gain；没有复测条件就把 verdict 改成 unverified", verdict)
	}

	return nil
}

// Render is the text an optimisation becomes once accepted. The verdict is the
// headline: an operator needs to know whether the change worked before reading
// why.
func (o OptimizationResult) Render(lang string) (string, error) {
	if err := o.Validate(); err != nil {
		return "", err
	}

	l := LabelsFor(lang)

	var b strings.Builder

	b.WriteString(l.OptimizationTitle + "\n\n")
	fmt.Fprintf(&b, "**%s**%s%s\n\n", l.Verdict, l.Sep, o.Verdict)
	fmt.Fprintf(&b, "**%s**%s%s\n\n", l.Bottleneck, l.Sep, o.Bottleneck)
	fmt.Fprintf(&b, "**%s**%s%.2f\n\n", l.Confidence, l.Sep, *o.Confidence)
	fmt.Fprintf(&b, "**%s**%s%s\n\n", l.Baseline, l.Sep, o.Baseline)
	fmt.Fprintf(&b, "**%s**%s%s\n\n", l.Proposal, l.Sep, o.Proposal)
	fmt.Fprintf(&b, "**%s**%s%s\n\n", l.ExpectedGain, l.Sep, o.ExpectedGain)
	if o.ObservedGain != "" {
		fmt.Fprintf(&b, "**%s**%s%s\n\n", l.ObservedGain, l.Sep, o.ObservedGain)
	} else {
		fmt.Fprintf(&b, "**%s**%s%s\n\n", l.ObservedGain, l.Sep, l.NotMeasured)
	}
	fmt.Fprintf(&b, "**%s**%s%s\n\n", l.Rollback, l.Sep, o.Rollback)
	if o.MeasuredAgainst != "" {
		fmt.Fprintf(&b, "**%s**%s%s\n\n", l.MeasuredAgainst, l.Sep, o.MeasuredAgainst)
	}
	if o.MeasuredValue != nil {
		verdict := l.NotFilled

		if o.TargetMet != nil {
			verdict = ternary(bool(*o.TargetMet), l.TargetMet, l.TargetMissed)
		}

		fmt.Fprintf(&b, "**%s**%s%s%s%s%s\n\n", l.MeasuredValue, l.Sep, formatGoalValue(*o.MeasuredValue), l.ParenOpen, verdict, l.ParenClose)
	}

	fmt.Fprintf(&b, "### %s\n\n", l.Evidence)
	for i, item := range o.Evidence {
		fmt.Fprintf(&b, "%d. **%s** · %s · `%s`\n\n", i+1, item.Source, item.Timestamp, item.Query)
		for _, line := range strings.Split(item.Excerpt, "\n") {
			fmt.Fprintf(&b, "   > %s\n", strings.TrimRight(line, "\r"))
		}
		b.WriteString("\n")
	}

	payload, err := json.Marshal(o)
	if err != nil {
		return "", fmt.Errorf("序列化优化结论失败：%w", err)
	}
	fmt.Fprintf(&b, "### %s\n\n```json\n", l.Structured)
	b.Write(payload)
	b.WriteString("\n```\n")

	return b.String(), nil
}

// findingLine is one labelled fact under the headline. Triage uses it for the
// known-pattern verdict, the three evidence analysts for the onset: they are the
// same slot, and giving the triage verdict a "time" label is what the old
// call-by-position signature did by accident.
type findingLine struct {
	label string
	value string
}

// renderFinding is the shape every specialist delegation returns: a headline
// field, the report, and the evidence the commander can quote into the final
// diagnosis without re-running anything.
func renderFinding(l reportLabels, title, label, headline string, lines []findingLine, result, message string, evidence []EvidenceItem) string {
	var b strings.Builder

	b.WriteString(title + "\n\n")
	fmt.Fprintf(&b, "**%s**%s%s\n\n", label, l.Sep, headline)
	for _, line := range lines {
		if line.value == "" {
			continue
		}
		fmt.Fprintf(&b, "**%s**%s%s\n\n", line.label, l.Sep, line.value)
	}
	b.WriteString(result)
	b.WriteString("\n")

	if len(evidence) > 0 {
		fmt.Fprintf(&b, "\n### %s\n\n", l.Evidence)
		for i, item := range evidence {
			fmt.Fprintf(&b, "%d. **%s** · %s · `%s`\n\n", i+1, item.Source, item.Timestamp, item.Query)
			for _, line := range strings.Split(item.Excerpt, "\n") {
				fmt.Fprintf(&b, "   > %s\n", strings.TrimRight(line, "\r"))
			}
			b.WriteString("\n")
		}
	}

	if message != "" {
		fmt.Fprintf(&b, "### %s\n\n%s\n", l.Handover, message)
	}

	return b.String()
}

func (r TriageResult) Render(lang string) (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	l := LabelsFor(lang)
	known := l.PatternMiss
	if r.KnownPattern.Bool() {
		known = l.PatternHit
	}
	lines := []findingLine{{l.TriageKnownPattern, known}}
	return renderFinding(l, l.TriageTitle, l.TriageHeadline, r.Severity+" · "+r.BlastRadius, lines, r.Result, r.Message, r.Evidence), nil
}

func (f LogFinding) Render(lang string) (string, error) {
	if err := f.Validate(); err != nil {
		return "", err
	}
	l := LabelsFor(lang)
	lines := []findingLine{{l.Onset, f.Onset}}
	return renderFinding(l, l.LogTitle, l.LogHeadline, f.Pattern, lines, f.Result, f.Message, f.Evidence), nil
}

func (f MetricFinding) Render(lang string) (string, error) {
	if err := f.Validate(); err != nil {
		return "", err
	}
	l := LabelsFor(lang)
	lines := []findingLine{{l.Onset, f.Onset}}
	return renderFinding(l, l.MetricTitle, l.MetricHeadline, f.Metric, lines, f.Result, f.Message, f.Evidence), nil
}

func (f ChangeFinding) Render(lang string) (string, error) {
	if err := f.Validate(); err != nil {
		return "", err
	}
	l := LabelsFor(lang)
	lines := []findingLine{{l.Onset, f.Onset}}
	return renderFinding(l, l.ChangeTitle, l.ChangeHeadline, f.Change, lines, f.Result, f.Message, f.Evidence), nil
}
