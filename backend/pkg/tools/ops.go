package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"opsagi/pkg/config"
	"opsagi/pkg/opsremote"

	"github.com/sirupsen/logrus"
)

// OpsTargetArgs selects the host a read-only probe talks to. The target id is
// resolved from OPSAGI_TARGETS; an unknown id is answered with the list of
// configured ids rather than a connection error.
type OpsTargetArgs struct {
	Target string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机；可用值见参数枚举"`
}

// OpsLogsArgs narrows a log query to one container or systemd unit.
type OpsLogsArgs struct {
	Target string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机"`
	Source string `json:"source,omitempty" jsonschema:"description=容器名；留空读取最近 30 分钟的系统错误日志。只支持容器名，不支持 systemd 单元、通配符或日志路径,example=nginx"`
	Lines  int    `json:"lines,omitempty" jsonschema:"description=返回最近多少行，默认 100，上限 500；单次结果约 8KB，超出时只保留末尾并在开头写明总行数,example=100"`
}

type opsTools struct {
	writes  bool
	targets map[string]opsremote.Target
	order   []string
	timeout time.Duration

	credentials credentialSource

	// samples is shared across every opsTools the flow builds. A baseline taken
	// by one commander chain has to be diffable by the next: the id names a
	// fingerprint this process took, and a fresh sample set per executor call is
	// why ops_diff kept answering "this task has collected no samples" for a flow
	// that had just collected one.
	samples   *baselineSamples
	execCache *execResultCache

	sandboxPull    bool
	sandboxNetwork bool
	sandboxBPF     bool
	bpfImage       string
	// flowID scopes the default container view to resources a flow owns or has
	// labelled. Zero keeps the legacy whole-host view for callers that build a
	// toolset outside a flow (CLI probes and unit tests).
	flowID int64
	// targetScope is the incident ticket's binding. When set, evidence tools
	// answer from these objects first; the whole host is metadata only.
	targetScope TargetScope
}

// execResultCache keeps the expensive database probes a flow has already paid
// for. The F9 lane timed out because the same pg_stat_activity / pg_locks pair
// was re-run from several subtasks with identical arguments; a short TTL is
// enough to keep the diagnosis consistent without freezing a changing system.
const (
	opsExecCacheTTL = 2 * time.Minute
	opsExecCacheMax = 48
	dbProbeBudget   = 24
)

type execCacheEntry struct {
	output string
	at     time.Time
}

type execResultCache struct {
	mx      sync.Mutex
	entries map[string]execCacheEntry
	dbCalls int
}

func newExecResultCache() *execResultCache {
	return &execResultCache{entries: make(map[string]execCacheEntry)}
}

func (c *execResultCache) get(key string) (string, bool) {
	c.mx.Lock()
	defer c.mx.Unlock()

	entry, ok := c.entries[key]
	if !ok || time.Since(entry.at) > opsExecCacheTTL {
		delete(c.entries, key)
		return "", false
	}

	return entry.output, true
}

func (c *execResultCache) put(key, output string) {
	c.mx.Lock()
	defer c.mx.Unlock()

	if len(c.entries) >= opsExecCacheMax {
		for stale := range c.entries {
			delete(c.entries, stale)
			break
		}
	}
	c.entries[key] = execCacheEntry{output: output, at: time.Now()}
}

func (c *execResultCache) takeDBProbe() bool {
	c.mx.Lock()
	defer c.mx.Unlock()

	if c.dbCalls >= dbProbeBudget {
		return false
	}
	c.dbCalls++

	return true
}

func isCacheableExecCommand(command string) bool {
	switch command {
	case "pg_stat_activity", "pg_stat_statements", "pg_locks", "pg_lock_wait_summary", "pg_explain":
		return true
	default:
		return false
	}
}

// baselineSamplesKept bounds what one flow keeps in memory. A flow takes a handful of
// samples around a change; past that the old ones are only useful for a comparison that
// already happened.
const baselineSamplesKept = 16

// baselineSamples holds the fingerprints ops_baseline returned so ops_diff can take two
// ids instead of two blobs. Retyping a fingerprint into a string argument is where the
// model that asked for the diff got it wrong: the id it can copy.
type baselineSamples struct {
	mx   sync.Mutex
	seq  int
	keep []string
	byID map[string]opsremote.Fingerprint
}

func (s *baselineSamples) put(fp opsremote.Fingerprint) string {
	s.mx.Lock()
	defer s.mx.Unlock()

	if s.byID == nil {
		s.byID = make(map[string]opsremote.Fingerprint)
	}

	s.seq++
	id := fmt.Sprintf("base-%d", s.seq)
	s.byID[id] = fp
	s.keep = append(s.keep, id)
	if len(s.keep) > baselineSamplesKept {
		delete(s.byID, s.keep[0])
		s.keep = s.keep[1:]
	}

	return id
}

func (s *baselineSamples) get(id string) (opsremote.Fingerprint, bool) {
	s.mx.Lock()
	defer s.mx.Unlock()

	fp, ok := s.byID[strings.TrimSpace(id)]

	return fp, ok
}

// ids is what a refusal quotes: the model guessed "base-2" in another subtask's
// window, and a list of what this window holds turns a dead end into a retry it
// can make. Order matters — keep is the order they were taken in.
func (s *baselineSamples) ids() []string {
	s.mx.Lock()
	defer s.mx.Unlock()

	return append([]string(nil), s.keep...)
}

// NewOpsTools builds the read-only probe toolset from configuration. No targets
// configured means the tools stay unavailable instead of failing mid-flow.
func NewOpsTools(cfg *config.Config) *opsTools {
	tools := &opsTools{
		targets: make(map[string]opsremote.Target),
		timeout: 30 * time.Second,
		samples: &baselineSamples{},
	}
	if cfg == nil || strings.TrimSpace(cfg.OpsTargets) == "" {
		return tools
	}

	var parsed []opsremote.Target
	if err := json.Unmarshal([]byte(cfg.OpsTargets), &parsed); err != nil {
		// Startup validation rejects this, so reaching it means the value was set
		// after boot or the validator was bypassed. Say so: an empty toolset with
		// no explanation reads as "this deployment has no hosts".
		logrus.WithError(err).Error("OPSAGI_TARGETS cannot be parsed; every ops probe tool is disabled")

		return tools
	}
	for _, target := range parsed {
		if target.Host == "" {
			continue
		}
		if target.ID == "" {
			target.ID = target.Host
		}
		tools.targets[target.ID] = target
		tools.order = append(tools.order, target.ID)
	}
	sort.Strings(tools.order)
	tools.sandboxPull = cfg.OpsSandboxPull
	tools.sandboxNetwork = cfg.OpsSandboxNetwork
	tools.sandboxBPF = cfg.OpsSandboxBPF
	tools.bpfImage = cfg.OpsBPFImage

	return tools
}
func (o *opsTools) IsAvailable() bool { return len(o.targets) > 0 }

// WithSamples points this toolset at a sample store another one already filled,
// so a baseline taken in an earlier commander chain stays diffable in the next.
func (o *opsTools) WithSamples(samples *baselineSamples) *opsTools {
	if samples != nil {
		o.samples = samples
	}

	return o
}

// WithFlowID pins the flow whose resource labels scope the default container
// view. The host is shared by every concurrent flow; seeing 149 containers when
// 8 belong to this incident is noise that turns into wrong evidence.
func (o *opsTools) WithFlowID(flowID int64) *opsTools {
	o.flowID = flowID

	return o
}

func (o *opsTools) WithTargetScope(scope TargetScope) *opsTools {
	o.targetScope = scope

	return o
}

// Samples returns the store this toolset writes baselines into, so a flow can
// hand the same one to every executor it builds.
func (o *opsTools) Samples() *baselineSamples {
	if o.samples == nil {
		o.samples = &baselineSamples{}
	}

	return o.samples
}

// WithExecCache shares the flow's short-lived database probe cache across every
// executor built for the flow.
func (o *opsTools) WithExecCache(cache *execResultCache) *opsTools {
	if cache != nil {
		o.execCache = cache
	}

	return o
}

func (o *opsTools) ExecCache() *execResultCache {
	if o.execCache == nil {
		o.execCache = newExecResultCache()
	}

	return o.execCache
}

// TargetIDs lists the configured targets, sorted, so a prompt can name the ids
// a model may pass as `target` instead of leaving it to guess.
func (o *opsTools) TargetIDs() []string {
	if len(o.order) > 0 {
		return append([]string(nil), o.order...)
	}
	if len(o.targets) == 0 {
		return nil
	}

	ids := make([]string, 0, len(o.targets))
	for id := range o.targets {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	return ids
}

func (o *opsTools) defaultTarget() (opsremote.Target, bool) {
	ids := o.TargetIDs()
	if len(ids) == 0 {
		return opsremote.Target{}, false
	}

	target, ok := o.targets[ids[0]]

	return target, ok
}

func (o *opsTools) resolve(id string) (opsremote.Target, error) {
	if len(o.targets) == 0 {
		return opsremote.Target{}, fmt.Errorf("未配置任何运维目标主机（OPSAGI_TARGETS 为空）")
	}
	if id == "" {
		if target, ok := o.defaultTarget(); ok {
			return target, nil
		}

		return opsremote.Target{}, fmt.Errorf("未配置任何运维目标主机（OPSAGI_TARGETS 为空）")
	}
	if target, ok := o.targets[id]; ok {
		return target, nil
	}
	// A model that has read an address out of the task names the address, not
	// the id the operator gave the host; both name one machine.
	for _, alias := range o.TargetIDs() {
		target := o.targets[alias]
		if target.Host == id {
			return target, nil
		}
	}

	// A single-host deployment has only one possible answer. Falling back with
	// a warn keeps a model that repeated an old example name from losing the
	// whole chain, while the warning still records the mistake.
	if ids := o.TargetIDs(); len(ids) == 1 {
		logrus.WithFields(logrus.Fields{"target": id, "fallback": ids[0]}).
			Warn("unknown ops target; falling back to the only configured target")

		return o.targets[ids[0]], nil
	}

	return opsremote.Target{}, fmt.Errorf("未知的目标主机 %q，可用目标：%s", id, strings.Join(o.TargetIDs(), ", "))
}

func (o *opsTools) dial(ctx context.Context, args json.RawMessage) (*opsremote.Client, opsremote.Target, error) {
	var parsed OpsTargetArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return nil, opsremote.Target{}, fmt.Errorf("解析参数失败：%w", err)
	}
	target, err := o.resolve(parsed.Target)
	if err != nil {
		return nil, target, err
	}
	target, err = o.materialize(ctx, target)
	if err != nil {
		return nil, target, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	client, err := opsremote.Dial(dialCtx, target)
	if err != nil {
		return nil, target, fmt.Errorf("连接目标主机 %s 失败：%w", target.ID, err)
	}
	if target.CredentialID != 0 {
		// A dial that used a stored secret records it: "which key opened this
		// host, and when" is the question an audit asks first.
		if err := o.credentials.MarkUsed(ctx, target.CredentialID); err != nil {
			logrus.WithError(err).Warnf("凭据 %d 已用于连接 %s，但 last_used_at 没能写入", target.CredentialID, target.ID)
		}
	}

	return client, target, nil
}

func (o *opsTools) HandleSystem(ctx context.Context, name string, args json.RawMessage) (string, error) {
	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	snap, err := client.System(ctx)
	if err != nil {
		return "", fmt.Errorf("采集主机快照失败：%w", err)
	}
	return formatSystem(target, snap), nil
}

// OpsContainersArgs lists containers, optionally narrowed by a substring. The
// filter exists so a count comes from the tool: a model that counts rows by eye
// gets the number wrong on a list of fifty.
type OpsContainersArgs struct {
	Target string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机；可用值见参数枚举"`
	Filter string `json:"filter,omitempty" jsonschema:"description=只看名字里包含这段文字的容器（子串匹配，不是正则）,example=seal-engraver-"`
	All    bool   `json:"all,omitempty" jsonschema:"description=整机定位视图。默认只返回本 flow/告警目标相关容器；设为 true 时分区显示可作目标证据的容器与整机其他容器摘要，其他容器名称不展开（查端口占用等主机元数据时配合 filter 按名称子串查看，仍不可作为目标/日志/证据来源）"`
}

func (o *opsTools) HandleContainers(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var parsed OpsContainersArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("解析参数失败：%w", err)
	}

	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	containers, err := client.Containers(ctx)
	if err != nil {
		return "", fmt.Errorf("采集容器状态失败：%w", err)
	}
	units, err := client.FailedUnits(ctx)
	if err != nil {
		units = nil
	}
	filter := strings.TrimSpace(parsed.Filter)

	if parsed.All {
		return o.formatAllContainers(target, containers, units, filter), nil
	}

	view, scopeNote := o.containerDefaultView(containers)

	return scopeNote + formatContainers(target, view, filterContainers(view, filter), units, filter), nil
}

func (o *opsTools) containerDefaultView(containers []opsremote.Container) ([]opsremote.Container, string) {
	view := containers
	switch {
	case o.targetScope.IsHostLevel():
		return view, fmt.Sprintf("视图：主机级 incident（incident=%s）无容器目标；整机容器清单可作为主机上下文，但不得把某个容器当作本次目标证据。整机共 %d 个。\n", o.targetScope.primaryName(), len(containers))
	case !o.targetScope.IsEmpty():
		scoped := filterContainersByTargetScope(containers, o.targetScope)
		if len(scoped) > 0 {
			return scoped, fmt.Sprintf("视图：告警目标范围（incident=%s）命中容器 %d 个（整机共 %d 个）；这些容器才是本 incident 的目标证据来源。\n", o.targetScope.primaryName(), len(scoped), len(containers))
		}
		return nil, fmt.Sprintf("视图：告警目标范围（incident=%s）在宿主上没有命中容器（整机共 %d 个）。不得用其他容器代替目标；需要整机清单只能显式 all=true，且不能作为目标证据。\n", o.targetScope.primaryName(), len(containers))
	case o.flowID > 0:
		scoped := filterContainersByFlow(containers, o.flowID)
		if len(scoped) > 0 {
			return scoped, fmt.Sprintf("视图：本 flow（%d）相关容器 %d 个（整机共 %d 个）；默认按 flow 标签隔离。\n", o.flowID, len(scoped), len(containers))
		}
		return view, fmt.Sprintf("视图：未发现带 sre-lab=%d 或 opsagi.flow_id=%d 标签的容器，回退到整机视图（%d 个）；整机定位不受影响。\n", o.flowID, o.flowID, len(containers))
	}

	return view, ""
}

func (o *opsTools) HandleLogs(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var parsed OpsLogsArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("解析参数失败：%w", err)
	}
	if strings.TrimSpace(parsed.Source) != "" {
		if _, err := validateLogSource(parsed.Source); err != nil {
			return "", err
		}
	}

	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	containers, err := client.Containers(ctx)
	if err != nil {
		containers = nil
	}

	lines := parsed.Lines
	if lines <= 0 {
		lines = 100
	}
	if lines > 500 {
		lines = 500
	}

	if parsed.Source == "" {
		if source, ok := o.singleTargetContainer(containers); ok {
			parsed.Source = source
		} else {
			if !o.targetScope.IsEmpty() && !o.targetScope.IsHostLevel() {
				return "", o.refuseMissingLogSource(containers)
			}
			res, err := client.JournalErrors(ctx, "-30 min", lines)
			if err != nil {
				return "", fmt.Errorf("读取系统错误日志失败：%w", err)
			}
			return formatLogs(target, "系统错误日志（最近 30 分钟）", res), nil
		}
	}

	source, scopeNote, err := o.resolveLogSource(parsed.Source, containers)
	if err != nil {
		return "", err
	}

	res, err := client.ContainerLogs(ctx, source, lines)
	if err != nil {
		return "", fmt.Errorf("读取 %s 的日志失败：%w", source, err)
	}
	return scopeNote + formatLogs(target, "容器 "+source+" 日志", res), nil
}

// resolveLogSource enforces the incident scope on an explicit source. Within a
// flow scope, a unique image repository alias can resolve to its container.
// When the target scope names exactly one container, an out-of-scope source is
// corrected to that container and the substitution is recorded in scopeNote so
// the evidence remains auditable. Multiple or ambiguous targets still refuse it.
func (o *opsTools) resolveLogSource(raw string, containers []opsremote.Container) (string, string, error) {
	source, err := validateLogSource(raw)
	if err != nil {
		return "", "", err
	}
	if o.sourceAllowed(source, containers) {
		if o.targetScope.HasContainerTargets() || !o.imageAliasLookupAllowed() || hasExactContainer(containers, source) {
			return source, "", nil
		}
		if match, scopeNote, found, err := o.resolveLogImageAlias(source, containers); found || err != nil {
			return match, scopeNote, err
		}
		return source, "", nil
	}
	if match, scopeNote, found, err := o.resolveLogImageAlias(source, containers); found || err != nil {
		return match, scopeNote, err
	}
	if len(o.targetScope.Containers) <= 1 {
		if target, ok := o.singleTargetContainer(containers); ok {
			return target, fmt.Sprintf("已忽略越界 source %q，已自动改用唯一目标容器 %s。\n", source, target), nil
		}
	}

	return "", "", Refuse(
		"source=%q 不在本 flow 的告警目标范围内；合法 source（目标容器）：%s。跨目标取证需要显式扩大 scope，当前工具不允许",
		source, o.logSourceChoices(containers),
	)
}

func validateLogSource(raw string) (string, error) {
	source := strings.TrimSpace(raw)
	if !opsremote.ValidName(source) {
		return "", Refuse("非法的日志来源 %q：source 只能是容器名（字母、数字、下划线、点、短横线），不能包含空白、引号、通配符或 shell 元字符；要读系统错误日志请留空 source", raw)
	}

	return source, nil
}

func (o *opsTools) refuseMissingLogSource(containers []opsremote.Container) error {
	return Refuse(
		"本 flow 绑定了 %d 个目标容器，读取日志必须用 source 指定其中一个；合法 source：%s。主机级 journal 不属于目标证据",
		len(o.scopeContainers(containers)), o.logSourceChoices(containers),
	)
}

// imageAliasLookupAllowed limits image alias resolution to a real flow scope.
// Host-level and unbound toolsets keep their legacy literal-name behaviour.
func (o *opsTools) imageAliasLookupAllowed() bool {
	return o.targetScope.HasContainerTargets() || (o.targetScope.IsEmpty() && o.flowID > 0)
}

// logScopeContainers returns only containers that are legal read-only sources
// in the current flow scope. It never widens the incident binding.
func (o *opsTools) logScopeContainers(containers []opsremote.Container) []opsremote.Container {
	switch {
	case o.targetScope.HasContainerTargets():
		scoped := make([]opsremote.Container, 0, len(containers))
		for _, container := range containers {
			name := strings.TrimSpace(container.Name)
			if name == "" {
				continue
			}
			if o.sourceAllowed(name, containers) {
				scoped = append(scoped, container)
			}
		}
		return scoped
	case o.targetScope.IsEmpty() && o.flowID > 0:
		return filterContainersByFlow(containers, o.flowID)
	default:
		return nil
	}
}

func (o *opsTools) resolveLogImageAlias(source string, containers []opsremote.Container) (string, string, bool, error) {
	if !o.imageAliasLookupAllowed() {
		return "", "", false, nil
	}
	matches := imageAliasMatches(source, o.logScopeContainers(containers))
	switch len(matches) {
	case 0:
		return "", "", false, nil
	case 1:
		match := matches[0]
		return match.Name, fmt.Sprintf(
			"已按唯一镜像仓库名别名解析 source %q -> 本 flow scope 容器 %s（镜像 %s）。\n",
			source, match.Name, strings.TrimSpace(match.Image),
		), true, nil
	default:
		return "", "", true, Refuse(
			"镜像仓库名 source=%q 在本 flow scope 的容器范围内匹配到多个容器，无法唯一确定日志来源；合法 source：%s。请改用其中一个容器名",
			source, o.logSourceChoices(containers),
		)
	}
}

func imageAliasMatches(source string, containers []opsremote.Container) []opsremote.Container {
	matches := make([]opsremote.Container, 0, 1)
	seen := make(map[string]struct{}, 1)
	for _, container := range containers {
		name := strings.TrimSpace(container.Name)
		if name == "" || imageRepositoryAlias(container.Image) != source {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		matches = append(matches, container)
	}

	return matches
}

// imageRepositoryAlias extracts the repository component of an image reference:
// registry and namespace are ignored, as are the tag and digest. Only an alias
// that is itself a valid container/source name can be returned.
func imageRepositoryAlias(image string) string {
	ref := strings.TrimSpace(image)
	if ref == "" {
		return ""
	}
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		ref = ref[:at]
	}
	lastSlash := strings.LastIndexByte(ref, '/')
	if colon := strings.LastIndexByte(ref, ':'); colon > lastSlash {
		ref = ref[:colon]
	}
	if slash := strings.LastIndexByte(ref, '/'); slash >= 0 {
		ref = ref[slash+1:]
	}
	ref = strings.TrimSpace(ref)
	if !opsremote.ValidName(ref) {
		return ""
	}

	return ref
}

func hasExactContainer(containers []opsremote.Container, name string) bool {
	for _, container := range containers {
		if strings.TrimSpace(container.Name) == name {
			return true
		}
	}

	return false
}

func (o *opsTools) logSourceChoices(containers []opsremote.Container) string {
	choices := make([]string, 0, len(containers))
	seen := make(map[string]struct{}, len(containers))
	for _, container := range o.logScopeContainers(containers) {
		name := strings.TrimSpace(container.Name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		if image := strings.TrimSpace(container.Image); image != "" {
			choices = append(choices, fmt.Sprintf("%s（镜像 %s）", name, image))
		} else {
			choices = append(choices, name)
		}
	}
	if len(choices) > 0 {
		return strings.Join(choices, ", ")
	}
	if names := o.scopeContainers(containers); len(names) > 0 {
		return strings.Join(names, ", ")
	}

	return "（当前 flow scope 内没有可用的目标容器）"
}

// OpsExecArgs runs one entry of the read-only command catalogue. The agent picks
// the entry and its arguments; the command line itself comes from the catalogue.
type OpsExecArgs struct {
	Target    string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机；可用值见参数枚举"`
	Command   string `json:"command" jsonschema:"description=只读命令 ID，取值见工具描述；不接受自由文本,example=listen_ports"`
	Unit      string `json:"unit,omitempty" jsonschema:"description=systemd 单元名，unit_status 与 unit_logs 必填,example=nginx.service"`
	Container string `json:"container,omitempty" jsonschema:"description=容器名，docker_inspect 必填,example=opslab-broken"`
	Path      string `json:"path,omitempty" jsonschema:"description=绝对路径，file_stat 与 file_read 必填,example=/etc/nginx/nginx.conf"`
	Image     string `json:"image,omitempty" jsonschema:"description=镜像引用，image_history 必填,example=nginx:1.27-alpine"`
	Database  string `json:"database,omitempty" jsonschema:"description=数据库名，pg_stat_activity、pg_stat_statements 与 pg_explain 必填,example=shop"`
	Lines     int    `json:"lines,omitempty" jsonschema:"description=行数，见各命令允许的范围,example=100"`
	Rank      int    `json:"rank,omitempty" jsonschema:"description=pg_explain 的语句序号，按累计耗时从高到低排第几，从 1 起,example=1"`
}

func (o *opsTools) HandleExec(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var parsed OpsExecArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("解析参数失败：%w", err)
	}
	if parsed.Command == "" {
		return "", fmt.Errorf("缺少 command：必须是只读命令 ID 之一（%s）", strings.Join(opsremote.CommandIDs(), ", "))
	}
	if parsed.Container == "" && len(o.targetScope.Containers) == 1 {
		parsed.Container = o.targetScope.Containers[0]
	}
	if err := o.checkContainerTarget(parsed.Container, nil); err != nil {
		return "", err
	}

	execArgs := catalogueArgs(parsed)

	// Rendered before dialing: an unknown id or a value carrying a shell is a
	// mistake the model can fix, and a 20s connection timeout teaches it nothing.
	command, err := renderExecCommand(parsed.Command, execArgs)
	if err != nil {
		// A bad catalogue id, a malformed name or a path outside the read-only
		// whitelist is a policy answer, not a broken tool. Returning it as a
		// Refusal stops the executor from replaying the same call until the
		// retry budget is gone, which used to turn a correctable argument
		// mistake into a failed task.
		if parsed.Command == "file_read" && strings.Contains(err.Error(), "只允许") {
			return "", Refuse("%s；如果目标是容器内配置文件（postgresql.conf / postgresql.auto.conf 等），宿主机上通常没有该路径，请改用 ops_exec 的 pg_settings 读取 Postgres 参数，或用对应容器的只读命令取证", err.Error())
		}
		return "", Refuse("%s", err.Error())
	}

	cacheKey := parsed.Target + "\x00" + command
	cacheable := isCacheableExecCommand(parsed.Command) && o.execCache != nil
	if cacheable {
		if cached, ok := o.execCache.get(cacheKey); ok {
			return cached + "\n（本结果来自本 flow 两分钟内的同一只读取证，未重复连接数据库）", nil
		}
		if !o.execCache.takeDBProbe() {
			return "", Refuse("数据库类取证已达本 flow 上限（%d 次）：不要再重复查询同一组 pg_* 命令，用已有结果写结论；需要新证据时先说明还缺哪一项", dbProbeBudget)
		}
	}

	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	if err := o.ensureContainerTarget(ctx, client, parsed.Container); err != nil {
		return "", err
	}

	res, err := client.RunCtx(ctx, command)
	if err != nil {
		return "", fmt.Errorf("执行 %s 失败：%w", parsed.Command, err)
	}

	label := parsed.Command
	if entry, ok := opsremote.Lookup(parsed.Command); ok {
		label = entry.Description
	}

	rendered := formatExec(target, label, res)
	if advice := opsremote.Advice(parsed.Command, res.Stdout); advice != "" {
		rendered += "\n" + advice
	}
	if cacheable {
		o.execCache.put(cacheKey, rendered)
	}

	return rendered, nil
}

// OpsApplyArgs applies one repair from the write catalogue. There is no field
// for a command: the model names what to fix, and the text that runs on the host
// comes from opsremote's fixed templates.
type OpsApplyArgs struct {
	Target    string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机；可用值见参数枚举"`
	Action    string `json:"action" jsonschema:"description=写操作 ID，只能是 unit_restart、container_restart、config_restore、disk_cleanup、k8s_rollout_restart 之一,example=container_restart"`
	Unit      string `json:"unit,omitempty" jsonschema:"description=systemd 单元名，unit_restart 必填,example=nginx.service"`
	Container string `json:"container,omitempty" jsonschema:"description=容器名，container_restart 必填,example=opslab-broken"`
	Path      string `json:"path,omitempty" jsonschema:"description=绝对路径，config_restore 的目标文件与 disk_cleanup 的清理目录,example=/etc/nginx/nginx.conf"`
	Backup    string `json:"backup,omitempty" jsonschema:"description=备份快照的绝对路径，必须在 /var/lib/opsagi/backups/ 下，config_restore 必填,example=/var/lib/opsagi/backups/nginx.conf.bak"`
	Days      int    `json:"days,omitempty" jsonschema:"description=disk_cleanup 的过期天数：只删这么久没被访问过的文件，1 到 90，默认 7,example=7"`
	Verify    *bool  `json:"verify,omitempty" jsonschema:"description=是否在变更前后各采一次基线并由代码判定效果，默认 true。关掉它这次变更就没有结论，结论只能是无法判定"`
	Settle    int    `json:"settle_seconds,omitempty" jsonschema:"description=变更后等几秒再采第二次基线，默认 2，上限 30。重启类的动作需要一点时间才稳定,example=2"`
	Namespace string `json:"namespace,omitempty" jsonschema:"description=k8s_rollout_restart 的命名空间,example=default"`
	Kind      string `json:"kind,omitempty" jsonschema:"description=k8s_rollout_restart 的工作负载类型：deployment、statefulset 或 daemonset,example=deployment"`
	Name      string `json:"name,omitempty" jsonschema:"description=k8s_rollout_restart 的工作负载名,example=api"`
}

// WithWrites decides whether a repair may run at all. It is false until the
// flow's lease is in enforce mode: a flow that never opted into a lease has no
// dimension to judge a write by, and "no guard" must not read as "no limit".
func (o *opsTools) WithWrites(allowed bool) *opsTools {
	o.writes = allowed

	return o
}

func (o *opsTools) HandleApply(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if !o.writes {
		return "", Refuse("写操作只在能力租约处于 enforce 模式时可用：这个 flow 没有开启租约，任何修复都不会被审计，所以不会被执行")
	}

	var parsed OpsApplyArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("解析参数失败：%w", err)
	}
	if strings.TrimSpace(parsed.Action) == "" {
		return "", fmt.Errorf("缺少 action：必须是写操作 ID 之一（%s）", strings.Join(opsremote.ActionIDs(), ", "))
	}

	action, ok := opsremote.LookupAction(parsed.Action)
	if !ok {
		return "", fmt.Errorf("未知的写操作 %q，可用操作：%s", parsed.Action, strings.Join(opsremote.ActionIDs(), ", "))
	}

	command, instance, err := renderApplyCommand(parsed.Action, applyArgs(parsed))
	if err != nil {
		return "", err
	}

	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	// A container restart is the one write whose target lives inside the
	// incident scope. A host-level incident does not authorise any container,
	// and a legacy flow must at least own the container through its labels.
	if action.ID == "container_restart" {
		if err := o.ensureContainerRestartTarget(ctx, client, parsed.Container); err != nil {
			return "", err
		}
	}

	// Measured before the change, with the same code that measures after it: a
	// baseline the model collected earlier may describe another host, and this
	// one has to describe the host the change lands on.
	var before *opsremote.Fingerprint
	if parsed.verifyEnabled() {
		before, _ = o.captureFingerprint(ctx, client, "before-"+action.ID)
	}

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	res, err := client.RunCtx(ctx, command)
	if err != nil {
		return "", fmt.Errorf("执行 %s 失败：%w", instance, err)
	}

	rendered := formatExec(target, action.Description+"："+instance, res)

	if before != nil {
		time.Sleep(parsed.settle())
	}

	return rendered + o.judgeChange(ctx, client, target, parsed, action, before), nil
}

// judgeChange closes the loop the walkthrough leaves open: the same call that
// changed the host also measured it before and after, and the verdict is the
// arithmetic of those two fingerprints rather than the model's opinion of them.
// A change nobody could measure is unverified, and unverified is not a repair.
func (o *opsTools) judgeChange(
	ctx context.Context, client *opsremote.Client, target opsremote.Target,
	parsed OpsApplyArgs, action opsremote.Action, before *opsremote.Fingerprint,
) string {
	if !parsed.verifyEnabled() {
		return "\n\n== 变更结论：无法判定（unverified）\n这次调用关掉了前后基线采集，所以没有任何可比的数据。不要把这次变更说成已修复。"
	}
	if before == nil {
		return "\n\n== 变更结论：无法判定（unverified）\n变更前没能采到基线，这次变更没有可比的对象。用 ops_baseline 采一次再比，或者把它当作未验证的改动。"
	}

	after, err := o.captureFingerprint(ctx, client, "after-"+action.ID)
	if err != nil {
		return "\n\n== 变更结论：无法判定（unverified）\n变更后采集失败：" + err.Error() + "。这次改动已经执行，但它修好了什么没有证据。"
	}

	prefixes, unverifiable := opsremote.Scope(action.ID, applyArgs(parsed))
	change := opsremote.JudgeChange(before, after, prefixes)
	if change.State == opsremote.VerdictUnverified && unverifiable != "" {
		change.Reason = unverifiable
	}

	return formatChange(target, change)
}

// captureFingerprint reads the host-level fingerprint. The Postgres segment is
// not part of it: those numbers belong to one container and one database, and the
// apply arguments do not name them.
func (o *opsTools) captureFingerprint(ctx context.Context, client *opsremote.Client, label string) (*opsremote.Fingerprint, error) {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	snap, err := client.System(ctx)
	if err != nil {
		return nil, err
	}

	containers, err := client.Containers(ctx)
	if err != nil {
		containers = nil
	}

	fp := opsremote.SnapshotFingerprint(label, snap, filterFingerprintContainers(containers, o.targetScope, o.flowID))

	return &fp, nil
}

func formatChange(target opsremote.Target, change opsremote.Change) string {
	var b strings.Builder

	fmt.Fprintf(&b, "\n\n== 变更结论：%s（%s，由代码比较两次指纹得出）\n", changeTitle(change.State), change.State)
	fmt.Fprintf(&b, "主机：%s (%s:%d)\n", target.ID, target.Host, target.Port)
	if change.BeforeLabel != "" || change.AfterLabel != "" {
		fmt.Fprintf(&b, "基线：%s → %s\n", change.BeforeLabel, change.AfterLabel)
	}
	fmt.Fprintf(&b, "依据：%s\n", change.Reason)

	if len(change.Deltas) > 0 {
		b.WriteString("\n相关指标的变化：\n")
		for _, delta := range change.Deltas {
			fmt.Fprintf(&b, "- %s：%s → %s（%s，%s）\n", delta.Field, delta.Before, delta.After, delta.Change, delta.Verdict)
		}
	}
	if len(change.Bystanders) > 0 {
		b.WriteString("\n同期其它指标的变化（不计入结论）：\n")
		for _, delta := range change.Bystanders {
			fmt.Fprintf(&b, "- %s：%s → %s（%s，%s）\n", delta.Field, delta.Before, delta.After, delta.Change, delta.Verdict)
		}
	}

	switch change.State {
	case opsremote.VerdictUnverified:
		b.WriteString("\n没有可比的数据。这次变更不能作为「已修复」的证据。")
	case opsremote.VerdictUnchanged:
		b.WriteString("\n没有任何指标越过显著性门槛。这次变更没有可测量的效果，别把「执行成功」当成「修好了」。")
	default:
		b.WriteString("\n结论只覆盖这些指标：它们变好不等于故障已经消失，还要看原始症状是否复现。")
	}

	return b.String()
}

func changeTitle(state string) string {
	switch state {
	case opsremote.VerdictImproved:
		return "有改善"
	case opsremote.VerdictWorsened:
		return "有恶化"
	case opsremote.VerdictChanged:
		return "有变化"
	case opsremote.VerdictUnchanged:
		return "无变化"
	default:
		return "无法判定"
	}
}

func (a OpsApplyArgs) verifyEnabled() bool {
	if a.Verify == nil {
		return true
	}

	return *a.Verify
}

func (a OpsApplyArgs) settle() time.Duration {
	seconds := a.Settle
	if seconds <= 0 {
		seconds = 2
	}
	if seconds > 30 {
		seconds = 30
	}

	return time.Duration(seconds) * time.Second
}

func applyArgs(args OpsApplyArgs) map[string]string {
	out := map[string]string{
		"Unit":      args.Unit,
		"Container": args.Container,
		"Path":      args.Path,
		"Backup":    args.Backup,
		"Namespace": args.Namespace,
		"Kind":      args.Kind,
		"Name":      args.Name,
	}
	if args.Days > 0 {
		out["Days"] = fmt.Sprintf("%d", args.Days)
	}

	return out
}

// OpsSandboxArgs runs a shell script inside the probe box on the target. The
// script is free text: the guarantee is the container it runs in, not a list of
// permitted commands.
type OpsSandboxArgs struct {
	Target  string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机；可用值见参数枚举"`
	Script  string `json:"script" jsonschema:"description=在采集容器里执行的 shell 脚本。容器只读、无网络、无特权；宿主机的进程与网络要通过 /host/proc/<pid> 读，例如 /host/proc/1/net/tcp。脚本走 stdin，不经过目标机的 shell,example=cat /host/proc/pressure/io"`
	Image   string `json:"image,omitempty" jsonschema:"description=容器镜像，由你决定：要装工具就选一个有包管理器的（debian/ubuntu 用 apt、alpine 用 apk）。留空用 debian:latest；目标机上没有而操作员没放开拉取时，报错里会列出目标机上已有的镜像,example=alpine:latest"`
	Mode    string `json:"mode,omitempty" jsonschema:"description=容器形状：probe（默认，无网络且只读根文件系统，只能读）或 workshop（可写自己的容器层、允许出网，用来装你要的工具——宿主机仍然只读）。workshop 需要操作员放开出网,example=probe"`
	Timeout int    `json:"timeout_seconds,omitempty" jsonschema:"description=脚本超时秒数，默认 90，上限 300,example=90"`
}

func (o *opsTools) HandleSandbox(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var parsed OpsSandboxArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("解析参数失败：%w", err)
	}
	if strings.TrimSpace(parsed.Script) == "" {
		return "", fmt.Errorf("缺少 script：要执行的只读脚本")
	}

	mode := opsremote.SandboxMode(parsed.Mode)
	// Refuse everything that can be decided without the host before dialling:
	// an invalid shape used to be caught only while building the command line,
	// after an image had already been pulled for a box that could never run.
	image, err := opsremote.PreflightSandbox(parsed.Image, mode, opsremote.SandboxCapabilities{
		Network: o.sandboxNetwork,
		Pull:    o.sandboxPull,
	})
	if err != nil {
		return "", Refuse("%s", err.Error())
	}

	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	if err := client.EnsureSandboxImage(ctx, image, o.sandboxPull); err != nil {
		return "", Refuse("%s", err.Error())
	}

	timeout := time.Duration(parsed.Timeout) * time.Second
	if timeout <= 0 {
		timeout = defaultSandboxTimeout
	}
	if timeout > maxSandboxTimeout {
		timeout = maxSandboxTimeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := client.RunSandbox(ctx, image, parsed.Script, mode)
	if err != nil {
		return "", fmt.Errorf("采集容器执行失败：%w", err)
	}

	label := "采集容器（只读 / 无网络 / 无特权）"
	if mode == opsremote.SandboxModeWorkshop {
		label = "作业容器（可写容器层 / 可出网 / 宿主机只读无特权）"
	}

	return formatExec(target, label, res), nil
}

// defaultSandboxTimeout is what the tool description promises when the model
// gives no timeout: long enough for a sampling window, short enough that a
// forgotten loop does not hold the host.
const defaultSandboxTimeout = 90 * time.Second

// maxSandboxTimeout caps one probe run: a script that outlives it is a script
// that is watching, and watching is what ops_baseline and ops_diff are for.
const maxSandboxTimeout = 300 * time.Second

// OpsTraceArgs runs one catalogue eBPF program inside the trace shape. The
// program is a constant in opsremote: what the model chooses is which question
// to ask the kernel, never the code that runs with BPF capabilities.
type OpsTraceArgs struct {
	Target  string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机；可用值见参数枚举"`
	Script  string `json:"script" jsonschema:"description=要跑的 eBPF 程序 ID（目录见工具说明）,example=runqlat"`
	Seconds int    `json:"seconds,omitempty" jsonschema:"description=采样窗口秒数，3 到 30，默认 10,example=10"`
	Image   string `json:"image,omitempty" jsonschema:"description=带 bpftrace 的镜像，留空用操作员配置的 OPSAGI_BPF_IMAGE,example=debian:bookworm"`
}

// traceIDs lists the catalogue for the description, which has to tell the model
// what it could ask for.
func traceIDs() []string {
	return strings.Split(opsremote.TraceIDs(), "、")
}

// TraceAvailable reports whether the operator turned kernel tracing on. The tool
// is absent until they do, rather than present and refused at call time.
func (o *opsTools) TraceAvailable() bool { return o.IsAvailable() && o.sandboxBPF }

func (o *opsTools) HandleTrace(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var parsed OpsTraceArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("解析参数失败：%w", err)
	}

	script, ok := opsremote.LookupTrace(parsed.Script)
	if !ok {
		return "", Refuse("没有这个 eBPF 程序：%q；可选的是 %s", parsed.Script, opsremote.TraceIDs())
	}

	image := strings.TrimSpace(parsed.Image)
	if image == "" {
		image = o.bpfImage
	}
	image, err := opsremote.ValidateSandboxImage(image)
	if err != nil {
		return "", Refuse("%s", err.Error())
	}

	seconds := opsremote.ClampTraceSeconds(parsed.Seconds)

	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	if err := client.EnsureSandboxImage(ctx, image, o.sandboxPull); err != nil {
		return "", Refuse("%s", err.Error())
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Duration(seconds)*time.Second+traceOverhead)
	defer cancel()

	res, err := client.RunTrace(ctx, image, script, seconds, opsremote.TraceOptions{Network: o.sandboxNetwork})
	if err != nil {
		return "", fmt.Errorf("内核追踪执行失败：%w", err)
	}

	label := fmt.Sprintf("eBPF %s（%s，采样 %d 秒）", script.ID, script.Description, seconds)
	rendered := formatExec(target, label, res)
	if summary := opsremote.SummarizeTrace(res.Stdout); summary != "" {
		rendered += "\n" + summary
	}

	return rendered, nil
}

// traceOverhead is the room a container start and bpftrace's own startup need on
// top of the sampling window, twice over: a kernel that refuses the narrow shape
// costs one failed start before the retry opens the window.
const traceOverhead = 60 * time.Second

// OpsWatchArgs samples one catalogue command across a short window. The command
// is a catalogue id, not a shell line: what the model chooses is which evidence
// and how often, never what gets executed.
type OpsWatchArgs struct {
	Target    string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机；可用值见参数枚举"`
	Command   string `json:"command" jsonschema:"description=要重复采样的只读命令 ID（与 ops_exec 同一套目录）,example=mysql_connections"`
	Container string `json:"container,omitempty" jsonschema:"description=命令需要的容器名,example=wp-db"`
	Database  string `json:"database,omitempty" jsonschema:"description=命令需要的库名（Postgres 命令用）,example=orders"`
	Unit      string `json:"unit,omitempty" jsonschema:"description=命令需要的 systemd 单元名,example=nginx.service"`
	Path      string `json:"path,omitempty" jsonschema:"description=命令需要的绝对路径,example=/etc/nginx/nginx.conf"`
	Image     string `json:"image,omitempty" jsonschema:"description=命令需要的镜像名,example=nginx:latest"`
	Lines     int    `json:"lines,omitempty" jsonschema:"description=命令需要输出的行数上限,example=20"`
	Samples   int    `json:"samples" jsonschema:"description=采样次数，2 到 30,example=10"`
	Interval  int    `json:"interval_seconds" jsonschema:"description=相邻两次采样的间隔秒数，1 到 30,example=3"`
	Timeout   int    `json:"timeout_seconds,omitempty" jsonschema:"description=整个采样窗口的超时秒数，默认按次数与间隔推算，上限 300,example=60"`
}

func (o *opsTools) HandleWatch(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var parsed OpsWatchArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("解析参数失败：%w", err)
	}
	if parsed.Container == "" && len(o.targetScope.Containers) == 1 {
		parsed.Container = o.targetScope.Containers[0]
	}
	if err := o.checkContainerTarget(parsed.Container, nil); err != nil {
		return "", err
	}

	command, err := renderWatchCommand(parsed.Command, catalogueArgsOf(parsed), parsed.Samples, parsed.Interval)
	if err != nil {
		return "", Refuse("%s", err.Error())
	}

	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	timeout := time.Duration(parsed.Timeout) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(parsed.Samples*parsed.Interval)*time.Second + o.timeout
	}
	if timeout > maxSandboxTimeout {
		timeout = maxSandboxTimeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := o.ensureContainerTarget(ctx, client, parsed.Container); err != nil {
		return "", err
	}

	res, err := client.Run(ctx, command)
	if err != nil {
		return "", fmt.Errorf("采样执行失败：%w", err)
	}

	label := fmt.Sprintf("采样 %s（%d 次 / 间隔 %d 秒）", parsed.Command, parsed.Samples, parsed.Interval)

	return formatExec(target, label, res), nil
}

func catalogueArgsOf(args OpsWatchArgs) map[string]string {
	out := map[string]string{}
	for key, value := range map[string]string{
		"Container": args.Container,
		"Database":  args.Database,
		"Unit":      args.Unit,
		"Path":      args.Path,
		"Image":     args.Image,
	} {
		if value != "" {
			out[key] = value
		}
	}
	if args.Lines > 0 {
		out["Lines"] = fmt.Sprintf("%d", args.Lines)
	}

	return out
}

// OpsBaselineArgs captures a named sample of a host for later comparison.
type OpsBaselineArgs struct {
	Target    string `json:"target,omitempty" jsonschema:"description=目标主机 ID，留空使用默认主机"`
	Label     string `json:"label,omitempty" jsonschema:"description=本次采样的标签，例如 before-change / after-change,example=before-change"`
	Container string `json:"container,omitempty" jsonschema:"description=Postgres 所在容器名。与 database 一起给出时，指纹里会多一段数据库指标（锁等待会话数、最长等待秒数、长事务会话数）,example=opslab-db"`
	Database  string `json:"database,omitempty" jsonschema:"description=数据库名，与 container 成对出现,example=shop"`
	Statement string `json:"statement,omitempty" jsonschema:"description=语句片段。给出时（需要 container 与 database）把 pg_stat_statements 里包含这段文字、累计耗时最高的那条语句的调用次数与耗时一起记进指纹——性能场景的改动要靠它判断，主机负载只会因为建索引本身变差,example=where region = $1"`
}

// OpsDiffArgs compares two samples taken by ops_baseline. Each side is either the
// sample id ops_baseline returned or the fingerprint JSON it printed.
type OpsDiffArgs struct {
	Before string `json:"before" jsonschema_description:"ops_baseline 返回的采样编号（形如 base-3）或它的指纹 JSON"`
	After  string `json:"after" jsonschema_description:"ops_baseline 返回的采样编号（形如 base-5）或它的指纹 JSON"`
}

func (o *opsTools) HandleBaseline(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var parsed OpsBaselineArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", fmt.Errorf("解析参数失败：%w", err)
	}
	if parsed.Container == "" && len(o.targetScope.Containers) == 1 {
		parsed.Container = o.targetScope.Containers[0]
	}
	if err := o.checkContainerTarget(parsed.Container, nil); err != nil {
		return "", err
	}

	client, target, err := o.dial(ctx, args)
	if err != nil {
		return "", err
	}
	defer func() { _ = client.Close() }()

	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	if err := o.ensureContainerTarget(ctx, client, parsed.Container); err != nil {
		return "", err
	}

	snap, err := client.System(ctx)
	if err != nil {
		return "", fmt.Errorf("采集基线失败：%w", err)
	}
	containers, err := client.Containers(ctx)
	if err != nil {
		containers = nil
	}

	label := parsed.Label
	if label == "" {
		label = "sample-" + time.Now().Format("150405")
	}

	fp := opsremote.SnapshotFingerprint(label, snap, filterFingerprintContainers(containers, o.targetScope, o.flowID))

	postgresNote := ""
	if parsed.Container != "" || parsed.Database != "" {
		brief, captureErr := o.capturePostgres(ctx, client, parsed.Container, parsed.Database)
		if captureErr != nil {
			postgresNote = "Postgres 段未采集：" + captureErr.Error() + "\n"
		} else {
			fp.Postgres = &brief
			postgresNote = fmt.Sprintf("Postgres 段（%s/%s）：等待锁的会话 %d 个，最长等待 %.3f 秒，idle in transaction %d 个。\n",
				brief.Container, brief.Database, brief.BlockedSessions, brief.LongestWaitS, brief.IdleInTransaction)

			if fragment := strings.TrimSpace(parsed.Statement); fragment != "" {
				query, queryErr := o.captureStatement(ctx, client, parsed.Container, parsed.Database, fragment)
				if queryErr != nil {
					postgresNote += "语句段未采集：" + queryErr.Error() + "\n"
				} else {
					fp.Postgres.Query = &query
					postgresNote += fmt.Sprintf("语句段（匹配 %q）：调用 %d 次，平均 %.2f ms，累计 %.1f ms，返回 %d 行。\n",
						fragment, query.Calls, query.MeanMS, query.TotalMS, query.Rows)
				}
			}
		}
	}

	payload, err := json.Marshal(fp)
	if err != nil {
		return "", fmt.Errorf("序列化基线失败：%w", err)
	}

	var b strings.Builder
	sampleID := o.Samples().put(fp)
	fmt.Fprintf(&b, "已采集基线 %q（采样编号 %s，目标 %s，主机 %s）\n", label, sampleID, target.ID, fp.Host)
	fmt.Fprintf(&b, "负载 %.2f，CPU %.1f%%，内存 %d/%d MB，磁盘根分区 %.0f%%\n",
		fp.Load1, fp.CPUPercent, fp.MemUsedMB, fp.MemTotalMB, fp.Filesystems["/"])
	if postgresNote != "" {
		b.WriteString(postgresNote)
	}
	b.WriteString("\n做完变更后再调一次 ops_baseline，然后用 ops_diff 把第一次的编号传给 before、第二次的传给 after（编号比指纹 JSON 可靠，别手抄 JSON）：\n")
	if fp.Postgres != nil && fp.Postgres.Query != nil {
		b.WriteString("两次采样都带同一个 statement 时，ops_diff 会多出「语句平均耗时」与「语句累计耗时」两行——性能改动要看这两行，主机负载会因为建索引本身变差。\n")
	}
	b.WriteString("指纹原文（需要时再读，不必整段抄进工具参数）：\n")
	b.WriteString(string(payload))
	b.WriteString("\n")

	return b.String(), nil
}

// capturePostgres adds the database half of a fingerprint through the same
// catalogue command the agent may call, so the SQL and its validation live in one
// place. A failure is reported, not fatal: the host half is still worth keeping.
func (o *opsTools) capturePostgres(ctx context.Context, client *opsremote.Client, container, database string) (opsremote.PostgresBrief, error) {
	if container == "" || database == "" {
		return opsremote.PostgresBrief{}, fmt.Errorf("采集 Postgres 段需要同时给出 container 与 database")
	}

	command, err := opsremote.Render("pg_lock_wait_summary", map[string]string{
		"Container": container,
		"Database":  database,
	})
	if err != nil {
		return opsremote.PostgresBrief{}, err
	}

	res, err := client.RunCtx(ctx, command)
	if err != nil {
		return opsremote.PostgresBrief{}, fmt.Errorf("执行锁等待摘要失败：%w", err)
	}

	return opsremote.ParsePostgresBrief(container, database, res.Stdout)
}

// captureStatement takes one statement's timing into the same fingerprint. The
// catalogue command lists the heaviest statements, so the fragment picks the
// most expensive one that carries it — the statement a change was made for.
func (o *opsTools) captureStatement(ctx context.Context, client *opsremote.Client, container, database, fragment string) (opsremote.QueryBrief, error) {
	command, err := opsremote.Render("pg_stat_statements", map[string]string{
		"Container": container,
		"Database":  database,
		"Lines":     "50",
	})
	if err != nil {
		return opsremote.QueryBrief{}, err
	}

	res, err := client.RunCtx(ctx, command)
	if err != nil {
		return opsremote.QueryBrief{}, fmt.Errorf("执行语句列表失败：%w", err)
	}

	return opsremote.ParseQueryBrief(fragment, res.Stdout)
}

func (o *opsTools) HandleDiff(ctx context.Context, name string, args json.RawMessage) (string, error) {
	var parsed OpsDiffArgs
	if err := json.Unmarshal(args, &parsed); err != nil {
		return "", Refuse("解析参数失败：%s", err.Error())
	}
	if strings.TrimSpace(parsed.Before) == "" || strings.TrimSpace(parsed.After) == "" {
		return "", Refuse("before 与 after 都是必填：请分别填入两次 ops_baseline 返回的采样编号（形如 base-3）")
	}
	if strings.TrimSpace(parsed.Before) == strings.TrimSpace(parsed.After) {
		return "", Refuse("before 与 after 是同一条采样（%s）：自己跟自己比出来的差值全是噪声，却和真对比长得一模一样；改完再用 ops_baseline 采一次 after，传两个不同的编号", clip(parsed.Before, 40))
	}

	before, err := o.fingerprintOf("before", parsed.Before)
	if err != nil {
		return "", err
	}
	after, err := o.fingerprintOf("after", parsed.After)
	if err != nil {
		return "", err
	}
	if before.Host == "" || after.Host == "" {
		side := "before"
		if before.Host != "" {
			side = "after"
		}
		return "", Refuse("%s 的指纹里缺少主机信息，请确认传入的是 ops_baseline 的采样编号或输出", side)
	}
	if before.Host != after.Host {
		return "", Refuse("两次采样来自不同主机（%s 与 %s），无法对比", before.Host, after.Host)
	}

	return opsremote.FormatDeltas(before, after, opsremote.CompareFingerprints(before, after)), nil
}

// fingerprintOf resolves one side of a diff: the sample id ops_baseline returned, or the
// fingerprint JSON itself for a caller that pasted the whole result.
func (o *opsTools) fingerprintOf(side, value string) (opsremote.Fingerprint, error) {
	if fp, ok := o.Samples().get(value); ok {
		return fp, nil
	}

	var fp opsremote.Fingerprint
	if err := json.Unmarshal([]byte(extractJSON(value)), &fp); err != nil {
		return opsremote.Fingerprint{}, Refuse("解析 %s 失败（%q）：它既不是指纹 JSON，也不是这条任务采集过的采样编号——%s，请先用 ops_baseline 采一次再比对",
			side, clip(value, 60), availableSamples(o.Samples().ids()))
	}

	return fp, nil
}

// availableSamples says what the diff can actually be pointed at, in the order the
// samples were taken: "本任务现有的采样编号：base-1、base-3" or none.
func availableSamples(ids []string) string {
	if len(ids) == 0 {
		return "本任务还没有采集过任何采样"
	}

	return fmt.Sprintf("本任务现有的采样编号：%s（编号只在采集它的那条任务里有效，最多保留最近 %d 次）",
		strings.Join(ids, "、"), baselineSamplesKept)
}

// clip shortens a value for an error message: a pasted fingerprint would otherwise fill
// the refusal with the thing the model already has.
func clip(value string, limit int) string {
	if len(value) <= limit {
		return value
	}

	return value[:limit] + "…"
}

// extractJSON tolerates a fingerprint pasted together with the sentence around
// it: models copy the whole tool result rather than the bare object.
func extractJSON(s string) string {
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

func formatSystem(target opsremote.Target, snap opsremote.SystemSnapshot) string {
	var b strings.Builder

	fmt.Fprintf(&b, "目标主机：%s (%s:%d)\n", target.ID, target.Host, target.Port)
	fmt.Fprintf(&b, "主机名：%s\n", snap.Hostname)
	fmt.Fprintf(&b, "运行时长：%.1f 小时\n", snap.UptimeSec/3600)
	fmt.Fprintf(&b, "负载：%.2f / %.2f / %.2f（%d 核）\n", snap.Load1, snap.Load5, snap.Load15, snap.CPUCores)
	fmt.Fprintf(&b, "CPU 使用率：%.1f%%\n", snap.CPUUsage)
	if len(snap.CPUPerCore) > 0 {
		perCore := make([]string, 0, len(snap.CPUPerCore))
		for index, usage := range snap.CPUPerCore {
			perCore = append(perCore, fmt.Sprintf("cpu%d %.0f%%", index, usage))
		}
		fmt.Fprintf(&b, "CPU 每核使用率：%s\n", strings.Join(perCore, "，"))
	}
	fmt.Fprintf(&b, "内存：已用 %d MB / 共 %d MB（%.0f%%），Swap 已用 %d MB / 共 %d MB\n",
		snap.Memory.TotalMB-snap.Memory.AvailableMB, snap.Memory.TotalMB,
		snap.Memory.PercentUsed(), snap.Memory.SwapUsedMB, snap.Memory.SwapTotalMB)
	if snap.MemoryError != "" {
		fmt.Fprintf(&b, "内存采集失败：%s\n", snap.MemoryError)
	}

	b.WriteString("\n磁盘：\n")
	for _, fs := range snap.Filesystems {
		fmt.Fprintf(&b, "  %s 已用 %d MB，可用 %d MB，使用率 %.0f%%\n",
			fs.MountPoint, fs.UsedKB/1024, fs.AvailKB/1024, fs.UsePercent)
	}

	b.WriteString("\nCPU 占用最高的进程：\n")
	for i, p := range snap.TopProcesses {
		if i >= 10 {
			break
		}
		fmt.Fprintf(&b, "  pid=%d 命令=%s cpu=%.1f%% 内存=%.1f%% rss=%dMB\n",
			p.PID, p.Command, p.CPU, p.Memory, p.RSSKB/1024)
	}

	return b.String()
}

// filterContainers narrows a listing to the names carrying the substring. An
// empty filter returns every container.
func filterContainers(containers []opsremote.Container, filter string) []opsremote.Container {
	if filter == "" {
		return containers
	}

	shown := make([]opsremote.Container, 0, len(containers))
	for _, c := range containers {
		if strings.Contains(c.Name, filter) {
			shown = append(shown, c)
		}
	}

	return shown
}

func filterContainersByTargetScope(containers []opsremote.Container, scope TargetScope) []opsremote.Container {
	scoped := make([]opsremote.Container, 0, len(containers))
	for _, container := range containers {
		if scope.Matches(container) {
			scoped = append(scoped, container)
		}
	}

	return scoped
}

// filterFingerprintContainers narrows a fingerprint's container map the same way
// every probe does: the incident scope wins, a legacy flow falls back to its own
// labels, and a caller outside a flow keeps the whole-host view.
func filterFingerprintContainers(containers []opsremote.Container, scope TargetScope, flowID int64) []opsremote.Container {
	if !scope.IsEmpty() {
		return filterContainersByTargetScope(containers, scope)
	}
	if flowID > 0 {
		if scoped := filterContainersByFlow(containers, flowID); len(scoped) > 0 {
			return scoped
		}
	}

	return containers
}

// checkContainerTarget rejects a container argument outside the incident scope.
// A nil container list means the check runs before dialing: explicit container
// references can be judged, while a service/label scope or a flow-sibling lookup
// has to wait for the host listing. An empty non-nil list after dialing is a real
// "no match".
func (o *opsTools) checkContainerTarget(container string, containers []opsremote.Container) error {
	container = strings.TrimSpace(container)
	if container == "" || !o.targetScope.HasContainerTargets() {
		return nil
	}
	if containerMatchesScope(o.targetScope, container, containers) {
		return nil
	}
	if o.flowID > 0 && containerInFlow(containers, o.flowID, container) {
		return nil
	}
	if containers == nil {
		if o.flowID > 0 || strings.TrimSpace(o.targetScope.Service) != "" || len(o.targetScope.Labels) > 0 {
			return nil
		}
	}

	return Refuse("container=%q 不在本 flow 的告警目标范围内；目标容器：%s", container, targetScopeNames(o.targetScope))
}

// ensureContainerTarget re-runs the scope check after dialing when HasContainer
// cannot answer from the explicit refs alone: a service/label scope, or a flow
// whose sibling containers carry flow labels.
func (o *opsTools) ensureContainerTarget(ctx context.Context, client *opsremote.Client, container string) error {
	container = strings.TrimSpace(container)
	if container == "" || !o.targetScope.HasContainerTargets() || o.targetScope.HasContainer(container) {
		return nil
	}
	if strings.TrimSpace(o.targetScope.Service) == "" && len(o.targetScope.Labels) == 0 && o.flowID == 0 {
		return nil
	}

	containers, err := client.Containers(ctx)
	if err != nil {
		return fmt.Errorf("无法确认容器 %q 是否在本 flow 的告警目标范围内：%w", container, err)
	}
	if containers == nil {
		containers = []opsremote.Container{}
	}

	return o.checkContainerTarget(container, containers)
}

// ensureContainerRestartTarget is the write-side gate. A host-level incident
// carries no container write authorisation, and a legacy flow must at least own
// the container through its flow labels.
func (o *opsTools) ensureContainerRestartTarget(ctx context.Context, client *opsremote.Client, container string) error {
	container = strings.TrimSpace(container)
	if container == "" {
		return fmt.Errorf("container_restart 缺少 container")
	}
	if o.targetScope.IsEmpty() && o.flowID == 0 {
		return nil
	}
	if o.targetScope.IsHostLevel() {
		return Refuse("主机级 incident（%s）没有容器级写授权，拒绝重启容器 %q", o.targetScope.primaryName(), container)
	}
	if o.targetScope.HasContainerTargets() && o.targetScope.HasContainer(container) {
		return nil
	}
	if o.targetScope.HasContainerTargets() && len(o.targetScope.Labels) == 0 && strings.TrimSpace(o.targetScope.Service) == "" {
		return Refuse("container=%q 不在本 flow 的告警目标范围内；目标容器：%s", container, targetScopeNames(o.targetScope))
	}

	checkCtx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	containers, err := client.Containers(checkCtx)
	if err != nil {
		return fmt.Errorf("无法确认容器 %q 是否在本 flow 的告警目标范围内：%w", container, err)
	}

	return validateContainerRestartTarget(o.targetScope, o.flowID, container, containers)
}

// validateContainerRestartTarget is the pure decision behind the write gate; it
// lets the scope rules be tested without a host. With no scope and no flow the
// legacy unit-test path stays compatible.
func validateContainerRestartTarget(scope TargetScope, flowID int64, container string, containers []opsremote.Container) error {
	container = strings.TrimSpace(container)
	if container == "" {
		return fmt.Errorf("container_restart 缺少 container")
	}
	if scope.IsEmpty() && flowID == 0 {
		return nil
	}
	if scope.IsHostLevel() {
		return Refuse("主机级 incident（%s）没有容器级写授权，拒绝重启容器 %q", scope.primaryName(), container)
	}
	if scope.HasContainerTargets() {
		if containerMatchesScope(scope, container, containers) {
			return nil
		}

		return Refuse("container=%q 不在本 flow 的告警目标范围内；目标容器：%s", container, targetScopeNames(scope))
	}
	if flowID > 0 {
		for _, candidate := range filterContainersByFlow(containers, flowID) {
			if candidate.Name == container {
				return nil
			}
		}

		return Refuse("container=%q 不属于本 flow（%d）：该 flow 没有 alert 目标绑定，容器也没有本 flow 标签", container, flowID)
	}

	return nil
}

// containerMatchesScope is the one definition of "this container belongs to the
// incident": an explicit name/ref hit, or the container's own app/service/
// incident labels matching the scope. Callers decide whether a missing host
// listing is a deferral or a refusal.
func containerMatchesScope(scope TargetScope, container string, containers []opsremote.Container) bool {
	container = strings.TrimSpace(container)
	if container == "" || !scope.HasContainerTargets() {
		return false
	}
	if scope.HasContainer(container) {
		return true
	}
	for _, candidate := range containers {
		if candidate.Name == container && scope.Matches(candidate) {
			return true
		}
	}

	return false
}

func targetScopeNames(scope TargetScope) string {
	if names := strings.Join(scope.ContainerNames(), ", "); names != "" {
		return names
	}
	if service := strings.TrimSpace(scope.Service); service != "" {
		return "service=" + service
	}
	if len(scope.Labels) > 0 {
		return "labels"
	}

	return "无显式容器目标"
}

func (o *opsTools) singleTargetContainer(containers []opsremote.Container) (string, bool) {
	if !o.targetScope.IsEmpty() {
		if o.targetScope.IsHostLevel() {
			return "", false
		}
		if len(o.targetScope.Containers) > 1 {
			return "", false
		}
		scoped := filterContainersByTargetScope(containers, o.targetScope)
		if len(scoped) == 1 {
			return scoped[0].Name, true
		}
		// A host listing that came back successfully is authoritative. If it
		// contains zero or multiple matches, falling back to the raw reference
		// would guess at a name (or at one of several dash-boundary matches) and
		// could read another container's logs. The raw reference is only a
		// safe stand-in when the listing itself is unavailable and the scope is
		// exactly one explicit container with no softer selectors.
		if containers == nil && len(o.targetScope.Containers) == 1 &&
			len(o.targetScope.Labels) == 0 && strings.TrimSpace(o.targetScope.Service) == "" {
			if target := strings.TrimSpace(o.targetScope.Containers[0]); target != "" {
				return target, true
			}
		}

		return "", false
	}
	if o.flowID > 0 {
		scoped := filterContainersByFlow(containers, o.flowID)
		if len(scoped) == 1 {
			return scoped[0].Name, true
		}
	}

	return "", false
}

func (o *opsTools) sourceAllowed(source string, containers []opsremote.Container) bool {
	// Flow-level labels narrow the default ops_containers view. They are not a
	// hard evidence boundary: a host-level incident has no container target to
	// bind, and legacy flows predate alert_context. Only an explicit container
	// or service binding may reject another container's logs, except that a
	// container labelled with the same flow is read-only evidence.
	if !o.targetScope.HasContainerTargets() {
		return true
	}
	if o.targetScope.HasContainer(source) {
		return true
	}
	for _, container := range containers {
		if container.Name == source && o.targetScope.Matches(container) {
			return true
		}
	}

	return o.flowID > 0 && containerInFlow(containers, o.flowID, source)
}

func (o *opsTools) scopeContainers(containers []opsremote.Container) []string {
	var scoped []opsremote.Container
	switch {
	case !o.targetScope.IsEmpty():
		scoped = filterContainersByTargetScope(containers, o.targetScope)
	case o.flowID > 0:
		scoped = filterContainersByFlow(containers, o.flowID)
	}
	names := make([]string, 0, len(scoped))
	for _, container := range scoped {
		names = append(names, container.Name)
	}
	if len(names) == 0 && len(o.targetScope.Containers) > 0 {
		return o.targetScope.ContainerNames()
	}

	return names
}

// containerInFlow is the read-only sibling exception: membership must come from
// the same flow-label resolver used for the default container view, and it never
// authorises a write on its own.
func containerInFlow(containers []opsremote.Container, flowID int64, container string) bool {
	if flowID <= 0 {
		return false
	}
	container = strings.TrimSpace(container)
	if container == "" {
		return false
	}
	for _, candidate := range filterContainersByFlow(containers, flowID) {
		if candidate.Name == container {
			return true
		}
	}

	return false
}

// filterContainersByFlow keeps the containers a flow owns or that the lab
// labelled for it. The label protocol is deliberately simple: sre-lab=<flow_id>
// on fixtures, opsagi.flow_id=<flow_id> on product resources, plus the flow's
// own primary terminal name. An unlabelled host yields no matches and the
// caller falls back to the whole-host view, so production hosts that predate the
// protocol do not lose the ability to diagnose anything.
func filterContainersByFlow(containers []opsremote.Container, flowID int64) []opsremote.Container {
	id := strconv.FormatInt(flowID, 10)
	ownName := "opsagi-terminal-" + id
	scoped := make([]opsremote.Container, 0, len(containers))
	var own *opsremote.Container
	for _, c := range containers {
		if c.Labels["sre-lab"] == id || c.Labels["opsagi.flow_id"] == id || c.Labels["opsagi.flow-id"] == id {
			scoped = append(scoped, c)
			continue
		}
		if strings.HasSuffix(c.Name, ownName) {
			copied := c
			own = &copied
		}
	}
	// The flow's own terminal exists on every host. Treating it as a match
	// would activate the scoped view even when the lab still labels fixtures
	// with a shared marker, hiding the very containers the incident is about.
	// Isolation starts only when at least one container carries this flow's
	// label; then the terminal is added for context.
	if len(scoped) == 0 {
		return nil
	}
	if own != nil {
		scoped = append(scoped, *own)
	}

	return scoped
}

func (o *opsTools) formatAllContainers(target opsremote.Target, containers []opsremote.Container, failedUnits []string, filter string) string {
	if o.targetScope.IsEmpty() && o.flowID <= 0 {
		return formatContainers(target, containers, filterContainers(containers, filter), failedUnits, filter)
	}
	if o.targetScope.IsEmpty() && o.flowID > 0 && len(filterContainersByFlow(containers, o.flowID)) == 0 {
		note := fmt.Sprintf("视图：未发现带 sre-lab=%d 或 opsagi.flow_id=%d 标签的容器，回退到整机容器清单（%d 个）；整机定位不受影响。\n", o.flowID, o.flowID, len(containers))
		return note + formatContainers(target, containers, filterContainers(containers, filter), failedUnits, filter)
	}
	if o.targetScope.IsHostLevel() {
		note := fmt.Sprintf(
			"视图：主机级 incident（incident=%s）无容器目标；整机容器清单仅作为主机上下文，以下容器均不可作为目标证据。整机共 %d 个。\n",
			containerIncidentLabel(o.targetScope), len(containers),
		)
		return note + formatContainers(target, containers, filterContainers(containers, filter), failedUnits, filter)
	}

	scoped := o.containerListingScope(containers)
	other := containersOutsideScope(containers, scoped)
	scopedShown := filterContainers(scoped, filter)
	otherShown := filterContainers(other, filter)
	scopeLabel := o.containerListingScopeLabel()

	var b strings.Builder
	fmt.Fprintf(&b, "目标主机：%s (%s:%d)\n", target.ID, target.Host, target.Port)
	if filter == "" {
		fmt.Fprintf(&b, "视图：整机容器清单（all=true）。整机共 %d 个；%s共 %d 个（可作目标证据），整机其他容器 %d 个（仅主机元数据，不可作为目标/日志/证据来源）。\n",
			len(containers), scopeLabel, len(scoped), len(other))
	} else {
		fmt.Fprintf(&b, "视图：整机容器清单（all=true，filter=%q）。整机共 %d 个；%s共 %d 个（可作目标证据，filter 命中 %d 个），整机其他容器 %d 个（仅主机元数据，不可作为目标/日志/证据来源，filter 命中 %d 个）。\n",
			filter, len(containers), scopeLabel, len(scoped), len(scopedShown), len(other), len(otherShown))
	}

	if len(containers) == 0 {
		b.WriteString("  没有检测到容器（可能未安装 Docker，也可能是告警目标范围命中 0 个）。\n")
		writeFailedUnits(&b, failedUnits)
		return b.String()
	}

	fmt.Fprintf(&b, "\n[%s · 可作目标证据]", scopeLabel)
	if filter != "" {
		fmt.Fprintf(&b, "（命中 %d 个 / 共 %d 个）\n", len(scopedShown), len(scoped))
	} else {
		fmt.Fprintf(&b, "（共 %d 个）\n", len(scoped))
	}
	switch {
	case len(scoped) == 0:
		b.WriteString("  没有命中本作用域的容器；不得用其他容器代替目标，也不得把其他容器当作目标证据。\n")
	case filter != "" && len(scopedShown) == 0:
		fmt.Fprintf(&b, "  名字里包含 %q 的目标范围容器 0 个（目标范围共 %d 个）。\n", filter, len(scoped))
	default:
		writeContainerRows(&b, scopedShown, "")
	}

	b.WriteString("\n[整机其他容器 · 仅主机元数据 · 不可作为目标/日志/证据来源]")
	if filter != "" {
		fmt.Fprintf(&b, "（命中 %d 个 / 共 %d 个）\n", len(otherShown), len(other))
	} else {
		fmt.Fprintf(&b, "（共 %d 个）\n", len(other))
	}
	switch {
	case len(other) == 0:
		b.WriteString("  整机没有本作用域之外的其他容器。\n")
	case filter == "":
		fmt.Fprintf(&b, "  %d 个非目标容器的名称不展开；如需定位端口占用等主机容器，可按名称子串传 filter 查看其元数据（仍不可作为目标/日志/证据来源）。\n", len(other))
		if summary := containerLabelSummary(other); summary != "" {
			fmt.Fprintf(&b, "  标签摘要：%s\n", summary)
		}
	case len(otherShown) == 0:
		fmt.Fprintf(&b, "  名字里包含 %q 的整机其他容器 0 个（共 %d 个）。\n", filter, len(other))
	default:
		fmt.Fprintf(&b, "  以下仅用于端口占用等主机定位，不可作为目标/日志/证据来源（匹配 %d 个）：\n", len(otherShown))
		writeContainerRows(&b, otherShown, "[非目标·不可作为目标/日志/证据来源] ")
	}

	writeFailedUnits(&b, failedUnits)
	return b.String()
}

func (o *opsTools) containerListingScope(containers []opsremote.Container) []opsremote.Container {
	switch {
	case o.targetScope.HasContainerTargets():
		return filterContainersByTargetScope(containers, o.targetScope)
	case o.flowID > 0:
		return filterContainersByFlow(containers, o.flowID)
	default:
		return nil
	}
}

func containersOutsideScope(containers, scoped []opsremote.Container) []opsremote.Container {
	if len(scoped) == 0 {
		return containers
	}
	remaining := make(map[string]int, len(scoped))
	for _, container := range scoped {
		remaining[container.Name]++
	}
	other := make([]opsremote.Container, 0, len(containers)-len(scoped))
	for _, container := range containers {
		if remaining[container.Name] > 0 {
			remaining[container.Name]--
			continue
		}
		other = append(other, container)
	}
	return other
}

func (o *opsTools) containerListingScopeLabel() string {
	if o.targetScope.HasContainerTargets() {
		parts := make([]string, 0, 2)
		if incident := strings.TrimSpace(o.targetScope.IncidentID); incident != "" {
			parts = append(parts, "incident="+incident)
		}
		if targets := targetScopeNames(o.targetScope); targets != "无显式容器目标" {
			parts = append(parts, "目标="+targets)
		}
		if len(parts) == 0 {
			return "告警目标范围"
		}
		return "告警目标范围（" + strings.Join(parts, "，") + "）"
	}
	if o.flowID > 0 {
		return fmt.Sprintf("本 flow（flow_id=%d）", o.flowID)
	}
	return "当前作用域"
}

func containerIncidentLabel(scope TargetScope) string {
	if incident := strings.TrimSpace(scope.IncidentID); incident != "" {
		return incident
	}
	return scope.primaryName()
}

var containerSummaryLabelOrder = []string{
	"sre-lab",
	"opsagi.flow_id",
	"opsagi.flow-id",
	"opsagi.incident_id",
	"opsagi.incident-id",
	"com.docker.compose.project",
	"com.docker.compose.service",
	"app",
	"service",
}

func containerLabelPriority(key string) int {
	for index, candidate := range containerSummaryLabelOrder {
		if key == candidate {
			return index
		}
	}
	return len(containerSummaryLabelOrder)
}

func compactContainerLabelValue(value string) string {
	value = strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	const maxRunes = 48
	if runes := []rune(value); len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return value
}

func containerLabelSummary(containers []opsremote.Container) string {
	if len(containers) == 0 {
		return ""
	}
	counts := make(map[string]int)
	unlabelled := 0
	for _, container := range containers {
		if len(container.Labels) == 0 {
			unlabelled++
			continue
		}
		seen := make(map[string]struct{}, len(container.Labels))
		for key, value := range container.Labels {
			key = strings.TrimSpace(key)
			value = compactContainerLabelValue(value)
			if key == "" || value == "" {
				continue
			}
			pair := key + "=" + value
			if _, ok := seen[pair]; ok {
				continue
			}
			seen[pair] = struct{}{}
			counts[pair]++
		}
	}

	type labelPair struct {
		name  string
		key   string
		count int
	}
	pairs := make([]labelPair, 0, len(counts))
	for name, count := range counts {
		key := name
		if index := strings.IndexByte(name, '='); index >= 0 {
			key = name[:index]
		}
		pairs = append(pairs, labelPair{name: name, key: key, count: count})
	}
	sort.Slice(pairs, func(i, j int) bool {
		left, right := containerLabelPriority(pairs[i].key), containerLabelPriority(pairs[j].key)
		if left != right {
			return left < right
		}
		if pairs[i].count != pairs[j].count {
			return pairs[i].count > pairs[j].count
		}
		return pairs[i].name < pairs[j].name
	})

	const limit = 8
	shown := pairs
	if len(shown) > limit {
		shown = shown[:limit]
	}
	parts := make([]string, 0, len(shown)+2)
	for _, pair := range shown {
		parts = append(parts, fmt.Sprintf("%s×%d", pair.name, pair.count))
	}
	summary := strings.Join(parts, "、")
	if len(pairs) > limit {
		if summary != "" {
			summary += "；"
		}
		summary += fmt.Sprintf("另有 %d 组标签未展开", len(pairs)-limit)
	}
	if unlabelled > 0 {
		if summary != "" {
			summary += "；"
		}
		summary += fmt.Sprintf("%d 个容器无标签", unlabelled)
	}
	if summary == "" {
		return "没有可概括的标签"
	}
	return summary
}

func writeContainerRows(b *strings.Builder, shown []opsremote.Container, prefix string) {
	var logUnreadable []string
	for _, c := range shown {
		if strings.EqualFold(c.LogDriver, "none") {
			logUnreadable = append(logUnreadable, c.Name)
		}
	}
	if len(logUnreadable) > 0 {
		fmt.Fprintf(b, "日志采集提醒：以下容器日志驱动=none，docker logs 不可读（LogPath 为空）：%s\n",
			strings.Join(logUnreadable, "、"))
	}

	for _, c := range shown {
		anomaly := containerAnomaly(c)
		driverNote := ""
		if strings.EqualFold(c.LogDriver, "none") {
			driverNote = " 日志驱动=none（日志不可读）"
		} else if c.LogDriver != "" {
			driverNote = " 日志驱动=" + c.LogDriver
		}
		fmt.Fprintf(b, "  %s容器 %s：状态=%s 重启=%d 次 退出码=%d 镜像=%s%s%s\n",
			prefix, c.Name, c.State, c.RestartCount, c.ExitCode, c.Image, driverNote, anomaly)
		if c.StateError != "" {
			fmt.Fprintf(b, "    状态错误：%s\n", c.StateError)
		}
	}
}

func writeFailedUnits(b *strings.Builder, failedUnits []string) {
	if len(failedUnits) == 0 {
		return
	}
	b.WriteString("\n失败的 systemd 单元：\n")
	for _, u := range failedUnits {
		fmt.Fprintf(b, "  %s\n", u)
	}
}

func formatContainers(target opsremote.Target, all, shown []opsremote.Container, failedUnits []string, filter string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "目标主机：%s (%s:%d)\n", target.ID, target.Host, target.Port)

	switch {
	case len(all) == 0:
		b.WriteString("没有检测到容器（可能未安装 Docker，也可能是告警目标范围命中 0 个）\n")
	case filter != "" && len(shown) == 0:
		fmt.Fprintf(&b, "名字里包含 %q 的容器 0 个（这台主机上共 %d 个）；换一个子串，或者不带 filter 看全部。\n", filter, len(all))
	case filter != "":
		fmt.Fprintf(&b, "名字里包含 %q 的容器 %d 个（这台主机上共 %d 个）\n", filter, len(shown), len(all))
	default:
		fmt.Fprintf(&b, "容器 %d 个\n", len(all))
	}

	writeContainerRows(&b, shown, "")
	writeFailedUnits(&b, failedUnits)

	return b.String()
}

// containerAnomaly turns the triple of state, restart count and exit code into
// the one signal the model should look at first.
func containerAnomaly(c opsremote.Container) string {
	switch {
	case c.RestartCount >= 3:
		return "  【异常：反复重启】"
	case c.State == "restarting":
		return "  【异常：正在重启】"
	case c.State == "exited" && c.ExitCode != 0:
		return fmt.Sprintf("  【异常：已退出，退出码 %d】", c.ExitCode)
	case c.State == "paused":
		return "  【异常：已暂停】"
	default:
		return ""
	}
}

func formatLogs(target opsremote.Target, label string, res opsremote.Result) string {
	var b strings.Builder

	fmt.Fprintf(&b, "目标主机：%s (%s:%d)\n", target.ID, target.Host, target.Port)
	fmt.Fprintf(&b, "%s（退出码 %d）\n\n", label, res.ExitCode)

	body := strings.TrimSpace(res.Stdout)
	if body == "" {
		if trimmed := strings.TrimSpace(res.Stderr); trimmed != "" {
			return b.String() + "（无标准输出）\n" + trimmed
		}
		return b.String() + "（无日志输出）"
	}

	const maxBody = 8000
	if len(body) > maxBody {
		body = cutTail(body, maxBody)
	}

	return b.String() + body
}

// cutTail answers "how much of it did I get": an agent that asked for 500 lines and
// silently receives 60 concludes the rest of the log is healthy.
func cutTail(body string, maxBody int) string {
	if len(body) <= maxBody {
		return body
	}

	tail := body[len(body)-maxBody:]
	if idx := strings.IndexByte(tail, '\n'); idx >= 0 && idx+1 < len(tail) {
		tail = tail[idx+1:]
	}

	return fmt.Sprintf("…（日志过长：共 %d 行，这里只保留最后 %d 行；要更早的内容就缩小 range 或换个来源再取一次）\n%s",
		strings.Count(body, "\n")+1, strings.Count(tail, "\n")+1, tail)
}

// formatExec prints what was run before what came back, so a conclusion can name
// the command that produced its evidence instead of describing it from memory.
func formatExec(target opsremote.Target, label string, res opsremote.Result) string {
	var b strings.Builder

	fmt.Fprintf(&b, "目标主机：%s (%s:%d)\n", target.ID, target.Host, target.Port)
	fmt.Fprintf(&b, "命令：%s（退出码 %d，耗时 %s）\n", label, res.ExitCode, res.Duration.Round(time.Millisecond))
	fmt.Fprintf(&b, "原始命令：%s\n\n", res.Command)

	body := strings.TrimSpace(res.Stdout)
	if body == "" {
		if trimmed := strings.TrimSpace(res.Stderr); trimmed != "" {
			return b.String() + "（无标准输出，以下是标准错误）\n" + trimmed
		}
		return b.String() + "（没有任何输出，说明该命令在这台主机上没有可读的数据）"
	}

	const maxBody = 8000
	if len(body) > maxBody {
		body = body[:maxBody] + "\n…（已截断）"
	}

	return b.String() + body
}

// validResourceName accepts systemd unit names, log paths and wildcards while
// refusing whitespace and shell metacharacters. opsremote's older validator
// predates user@1000.service and var/log/containers; the relaxed check here is
// the one callers can rely on, and the value is shell-quoted before use.
func validResourceName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(trimmed) > 255 {
		return false
	}

	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return false
		}
		switch r {
		case ' ', '\t', '\n', '\r', '"', '\'', '`', '$', ';', '&', '|', '<', '>', '(', ')', '{', '}', '[', ']', '\\', '!', '#':
			return false
		}
	}

	return true
}

// shellQuote wraps a value in single quotes so every shell metacharacter is
// literal. Only called for names validResourceName has already accepted.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// relaxedCatalogArgs replaces a ParamName that opsremote would reject but
// validResourceName accepts with a sentinel, then returns the shell-quoted
// replacements to apply after rendering.
func relaxedCatalogArgs(params []opsremote.Param, args map[string]string) (map[string]string, map[string]string) {
	rewritten := make(map[string]string, len(args))
	for key, value := range args {
		rewritten[key] = value
	}

	replacements := make(map[string]string)
	for i, param := range params {
		if param.Kind != opsremote.ParamName {
			continue
		}
		raw := strings.TrimSpace(args[param.Template])
		if raw == "" || opsremote.ValidName(raw) || !validResourceName(raw) {
			continue
		}

		sentinel := fmt.Sprintf("__opsagi_relaxed_name_%d__", i)
		rewritten[param.Template] = sentinel
		replacements[sentinel] = shellQuote(raw)
	}

	return rewritten, replacements
}

// renderExecCommand renders a read command while accepting the wider systemd /
// log-source name grammar P2-2 allows.
func renderExecCommand(id string, args map[string]string) (string, error) {
	entry, ok := opsremote.Lookup(id)
	if !ok {
		return opsremote.Render(id, args)
	}

	rewritten, replacements := relaxedCatalogArgs(entry.Params, args)
	rendered, err := opsremote.Render(id, rewritten)
	if err != nil {
		return "", err
	}
	for sentinel, quoted := range replacements {
		rendered = strings.ReplaceAll(rendered, sentinel, quoted)
	}

	return rendered, nil
}

// renderWatchCommand applies the same relaxed name handling around the
// sampling wrapper RenderWatch adds.
func renderWatchCommand(id string, args map[string]string, samples, interval int) (string, error) {
	entry, ok := opsremote.Lookup(id)
	if !ok {
		return opsremote.RenderWatch(id, args, samples, interval)
	}

	rewritten, replacements := relaxedCatalogArgs(entry.Params, args)
	rendered, err := opsremote.RenderWatch(id, rewritten, samples, interval)
	if err != nil {
		return "", err
	}
	for sentinel, quoted := range replacements {
		rendered = strings.ReplaceAll(rendered, sentinel, quoted)
	}

	return rendered, nil
}

// renderApplyCommand is renderExecCommand for the write catalogue.
func renderApplyCommand(id string, args map[string]string) (string, string, error) {
	action, ok := opsremote.LookupAction(id)
	if !ok {
		return opsremote.RenderAction(id, args)
	}

	rewritten, replacements := relaxedCatalogArgs(action.Params, args)
	rendered, _, err := opsremote.RenderAction(id, rewritten)
	if err != nil {
		return "", "", err
	}
	for sentinel, quoted := range replacements {
		rendered = strings.ReplaceAll(rendered, sentinel, quoted)
	}

	return rendered, opsremote.ActionCall(id, args), nil
}

// catalogueArgs maps the tool's fields onto the placeholders the catalogue
// declares. A field that is not named here is a parameter the model can supply
// and the renderer never sees, which reads to the model as "missing argument".
func catalogueArgs(args OpsExecArgs) map[string]string {
	out := map[string]string{
		"Unit":      args.Unit,
		"Container": args.Container,
		"Path":      args.Path,
		"Image":     args.Image,
		"Database":  args.Database,
	}
	if args.Lines > 0 {
		out["Lines"] = fmt.Sprintf("%d", args.Lines)
	}
	if args.Rank > 0 {
		out["Rank"] = fmt.Sprintf("%d", args.Rank)
	}
	return out
}
