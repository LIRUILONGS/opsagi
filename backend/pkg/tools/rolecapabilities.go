package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/invopop/jsonschema"
)

// CommanderRoleName is the planning role that owns the conclusion and may
// delegate to every analyst. It is not a tool name: no executor registers a
// "commander" callable.
const CommanderRoleName = "commander"

// RoleCapabilities is the one description of what a role may do. The planner
// schema, analyst tool registration, plan validation and the runtime role guard
// all read this table; keeping a second copy anywhere else is how the planner
// ends up assigning a tool the executor never registers.
type RoleCapabilities struct {
	Role                   string         `json:"role"`
	AllowedTools           []string       `json:"allowed_tools"`
	AllowedEvidenceSources []string       `json:"allowed_evidence_sources"`
	OutputSchema           string         `json:"output_schema"`
	FallbackRoles          []string       `json:"fallback_roles"`
	WritePolicy            string         `json:"write_policy"`
	Quotas                 map[string]int `json:"quotas"`
}

// roleCapabilities is the single source of truth for the role matrix. The
// order of roleOrder is also the order used in prompts and schema output.
var roleCapabilities = map[string]RoleCapabilities{
	CommanderRoleName: {
		Role: CommanderRoleName,
		AllowedTools: []string{
			OpsSystemToolName, OpsContainersToolName, OpsLogsToolName,
			OpsBaselineToolName, OpsDiffToolName, OpsExecToolName,
			OpsWatchToolName, OpsSandboxToolName, OpsTraceToolName, OpsApplyToolName,
			PromQueryToolName, K8sGetToolName,
			TriageToolName, LogAnalystToolName, MetricsAnalystToolName, ChangeAnalystToolName,
		},
		AllowedEvidenceSources: []string{"host", "containers", "logs", "metrics", "changes", "k8s"},
		OutputSchema:           DiagnosisToolName + "|" + OptimizationResultToolName,
		FallbackRoles:          nil,
		WritePolicy:            "lease_enforced",
		Quotas:                 map[string]int{"max_active": 1, "max_read_probes": 2, "max_writes": 1},
	},
	TriageToolName: {
		Role:                   TriageToolName,
		AllowedTools:           []string{OpsContainersToolName, OpsSystemToolName, OpsLogsToolName, OpsExecToolName, K8sGetToolName},
		AllowedEvidenceSources: []string{"containers", "host", "logs", "changes", "k8s"},
		OutputSchema:           TriageResultToolName,
		FallbackRoles:          []string{CommanderRoleName},
		WritePolicy:            "read_only",
		Quotas:                 map[string]int{"max_active": 1, "max_read_probes": 2, "max_writes": 0},
	},
	LogAnalystToolName: {
		Role:                   LogAnalystToolName,
		AllowedTools:           []string{OpsLogsToolName, OpsContainersToolName, K8sGetToolName},
		AllowedEvidenceSources: []string{"logs", "containers", "k8s"},
		OutputSchema:           LogFindingToolName,
		FallbackRoles:          []string{TriageToolName, CommanderRoleName},
		WritePolicy:            "read_only",
		Quotas:                 map[string]int{"max_active": 2, "max_read_probes": 2, "max_writes": 0},
	},
	MetricsAnalystToolName: {
		Role:                   MetricsAnalystToolName,
		AllowedTools:           []string{OpsSystemToolName, OpsContainersToolName, PromQueryToolName, K8sGetToolName},
		AllowedEvidenceSources: []string{"host", "containers", "metrics", "k8s"},
		OutputSchema:           MetricFindingToolName,
		FallbackRoles:          []string{TriageToolName, CommanderRoleName},
		WritePolicy:            "read_only",
		Quotas:                 map[string]int{"max_active": 2, "max_read_probes": 2, "max_writes": 0},
	},
	ChangeAnalystToolName: {
		Role:                   ChangeAnalystToolName,
		AllowedTools:           []string{OpsContainersToolName, OpsSystemToolName, OpsExecToolName, K8sGetToolName},
		AllowedEvidenceSources: []string{"containers", "host", "changes", "k8s"},
		OutputSchema:           ChangeFindingToolName,
		FallbackRoles:          []string{TriageToolName, CommanderRoleName},
		WritePolicy:            "read_only",
		Quotas:                 map[string]int{"max_active": 2, "max_read_probes": 2, "max_writes": 0},
	},
}

// roleOrder keeps map iteration out of prompts, schema enums and error text.
var roleOrder = []string{
	CommanderRoleName,
	TriageToolName,
	LogAnalystToolName,
	MetricsAnalystToolName,
	ChangeAnalystToolName,
}

// analystToolset is the compatibility view used by the finding validators. It
// is derived from roleCapabilities, never maintained by hand.
var analystToolset = buildAnalystToolset()

func buildAnalystToolset() map[string][]string {
	out := make(map[string][]string, len(roleOrder)-1)
	for _, role := range []string{TriageToolName, LogAnalystToolName, MetricsAnalystToolName, ChangeAnalystToolName} {
		out[role] = cloneStrings(roleCapabilities[role].AllowedTools)
	}

	return out
}

func cloneStrings(values []string) []string {
	return append([]string(nil), values...)
}

// RoleCapabilitiesFor returns a defensive copy of a role's capabilities.
func RoleCapabilitiesFor(role string) (RoleCapabilities, bool) {
	capabilities, ok := roleCapabilities[role]
	if !ok {
		return RoleCapabilities{}, false
	}

	capabilities.AllowedTools = cloneStrings(capabilities.AllowedTools)
	capabilities.AllowedEvidenceSources = cloneStrings(capabilities.AllowedEvidenceSources)
	capabilities.FallbackRoles = cloneStrings(capabilities.FallbackRoles)
	if capabilities.Quotas != nil {
		quotas := make(map[string]int, len(capabilities.Quotas))
		for key, value := range capabilities.Quotas {
			quotas[key] = value
		}
		capabilities.Quotas = quotas
	}

	return capabilities, true
}

// RoleToolset lists the evidence tools a role may run. Callers get a copy so a
// mutation cannot become a second, accidental source of truth.
func RoleToolset(role string) []string {
	capabilities, ok := roleCapabilities[role]
	if !ok {
		return nil
	}

	return cloneStrings(capabilities.AllowedTools)
}

// RoleAllowedEvidenceSources lists the canonical evidence sources a role may
// cite.
func RoleAllowedEvidenceSources(role string) []string {
	capabilities, ok := roleCapabilities[role]
	if !ok {
		return nil
	}

	return cloneStrings(capabilities.AllowedEvidenceSources)
}

// RoleFallbacks lists the roles that can take over a subtask this role cannot
// execute.
func RoleFallbacks(role string) []string {
	capabilities, ok := roleCapabilities[role]
	if !ok {
		return nil
	}

	return cloneStrings(capabilities.FallbackRoles)
}

// RoleNames returns every planning role in stable order.
func RoleNames() []string {
	return cloneStrings(roleOrder)
}

// RequireRole trims and validates an executor named by the planner, refiner or
// a persisted subtask. Empty and unknown roles are errors: defaulting either to
// commander collapses specialist work into duplicate commander closures.
func RequireRole(role string) (string, error) {
	role = strings.TrimSpace(role)
	if role == "" {
		return "", fmt.Errorf("assigned_role 为空：必须显式指定执行者（%s）", strings.Join(roleOrder, " / "))
	}
	if _, ok := roleCapabilities[role]; !ok {
		return "", fmt.Errorf("assigned_role=%q 不是可用的执行者，只能是 %s", role, strings.Join(roleOrder, " / "))
	}

	return role, nil
}

// CommanderOnlyTools lists the tools only commander may call. It is derived
// from roleCapabilities so the prompt and schema can never drift from the
// runtime guard.
func CommanderOnlyTools() []string {
	shared := make(map[string]struct{})
	for _, role := range roleOrder {
		if role == CommanderRoleName {
			continue
		}
		for _, tool := range roleCapabilities[role].AllowedTools {
			shared[tool] = struct{}{}
		}
	}

	commander := roleCapabilities[CommanderRoleName].AllowedTools
	out := make([]string, 0, len(commander))
	for _, tool := range commander {
		if _, ok := shared[tool]; !ok {
			out = append(out, tool)
		}
	}

	return out
}

// CommanderOnlyEvidenceTools is the target-inspection subset of
// CommanderOnlyTools. Delegation entry points and ops_apply are excluded
// because they are not evidence tools a planner should hand to an analyst.
func CommanderOnlyEvidenceTools() []string {
	notEvidence := map[string]struct{}{
		OpsApplyToolName:       {},
		TriageToolName:         {},
		LogAnalystToolName:     {},
		MetricsAnalystToolName: {},
		ChangeAnalystToolName:  {},
	}

	out := make([]string, 0, len(CommanderOnlyTools()))
	for _, tool := range CommanderOnlyTools() {
		if _, skip := notEvidence[tool]; skip {
			continue
		}
		out = append(out, tool)
	}

	return out
}

// RoleMatrixPrompt renders the planner-facing role table. It is generated from
// roleCapabilities so the prompt cannot describe a toolset the executor does
// not have.
func RoleMatrixPrompt() string {
	var builder strings.Builder

	for _, role := range roleOrder {
		capabilities := roleCapabilities[role]
		fmt.Fprintf(&builder, "- %s: tools=[%s]; sources=[%s]; exit=%s; fallback=[%s]\n",
			role,
			strings.Join(capabilities.AllowedTools, ", "),
			strings.Join(capabilities.AllowedEvidenceSources, ", "),
			capabilities.OutputSchema,
			strings.Join(capabilities.FallbackRoles, ", "),
		)
	}
	fmt.Fprintf(&builder, "- commander-only evidence tools（只能派给 assigned_to=commander，或合并进 commander 收口；不得派给任何分析师）: %s\n",
		strings.Join(CommanderOnlyEvidenceTools(), ", "))

	return builder.String()
}

// RoleMatrixHash is the stable fingerprint a plan may carry so a runtime can
// reject a plan produced against a different matrix.
func RoleMatrixHash() string {
	payload, err := json.Marshal(roleMatrixSnapshot())
	if err != nil {
		return ""
	}

	sum := sha256.Sum256(payload)

	return hex.EncodeToString(sum[:])
}

func roleMatrixSnapshot() []RoleCapabilities {
	out := make([]RoleCapabilities, 0, len(roleOrder))
	for _, role := range roleOrder {
		capabilities, _ := RoleCapabilitiesFor(role)
		out = append(out, capabilities)
	}

	return out
}

// RoleGuard enforces one role's tool list at runtime. Registration already
// narrows what an analyst can see; this is the second check for a handler that
// was reached through another path.
type RoleGuard struct {
	capabilities RoleCapabilities
}

// NewRoleGuard builds a guard for a known role. An unknown role is an error:
// silently allowing every tool would be the opposite of a guard.
func NewRoleGuard(role string) (*RoleGuard, error) {
	capabilities, ok := RoleCapabilitiesFor(role)
	if !ok {
		return nil, fmt.Errorf("unknown role %q: allowed roles are %s",
			role, strings.Join(roleOrder, " / "))
	}

	return &RoleGuard{capabilities: capabilities}, nil
}

// Role returns the guarded role name.
func (g *RoleGuard) Role() string { return g.capabilities.Role }

// Allows reports whether the role may call the tool. A role's own exit schema
// is always allowed: that is how the role concludes.
func (g *RoleGuard) Allows(tool string) bool {
	if tool == "" {
		return false
	}
	for _, exit := range strings.Split(g.capabilities.OutputSchema, "|") {
		if tool == strings.TrimSpace(exit) {
			return true
		}
	}

	return slices.Contains(g.capabilities.AllowedTools, tool)
}

// Check refuses a tool outside the role's matrix with the tools it does hold,
// so the model can correct the call instead of guessing again.
func (g *RoleGuard) Check(tool string) error {
	if g.Allows(tool) {
		return nil
	}

	return fmt.Errorf("%s 的工具表里没有 %s：可用工具是 %s，结论出口是 %s",
		g.capabilities.Role, tool,
		strings.Join(g.capabilities.AllowedTools, " / "),
		g.capabilities.OutputSchema,
	)
}

// AllowsEvidenceSource reports whether the role may cite an evidence source.
func (g *RoleGuard) AllowsEvidenceSource(source string) bool {
	canonical := normalizeEvidenceSource(source)

	return slices.Contains(g.capabilities.AllowedEvidenceSources, canonical)
}

// CheckEvidenceSource refuses a source outside the role's allowed faces.
func (g *RoleGuard) CheckEvidenceSource(source string) error {
	if g.AllowsEvidenceSource(source) {
		return nil
	}

	return fmt.Errorf("%s 不能引用 %s 证据：可用来源是 %s",
		g.capabilities.Role, source, strings.Join(g.capabilities.AllowedEvidenceSources, " / "))
}

// Apply wraps handlers so a role cannot execute a tool outside its matrix.
// Names in except are exits and question channels and stay untouched.
func (g *RoleGuard) Apply(handlers map[string]ExecutorHandler, except map[string]struct{}) map[string]ExecutorHandler {
	wrapped := make(map[string]ExecutorHandler, len(handlers))
	for name, handler := range handlers {
		if _, isExit := except[name]; isExit || handler == nil || g.Allows(name) {
			wrapped[name] = handler
			continue
		}

		wrapped[name] = func(ctx context.Context, toolName string, args json.RawMessage) (string, error) {
			return "", Refuse("%s", g.Check(name))
		}
	}

	return wrapped
}

// applyRoleMatrixToSchemas writes the matrix into the schemas the planner sees.
// The struct tags can only describe one fixed role list; the enum here is
// generated from roleCapabilities, so adding a role updates the planner without
// a second edit.
func applyRoleMatrixToSchemas() {
	for _, toolName := range []string{SubtaskListToolName, SubtaskPatchToolName, PatchFlowSubtasksToolName} {
		definition, ok := registryDefinitions[toolName]
		if !ok {
			continue
		}
		schema, ok := definition.Parameters.(*jsonschema.Schema)
		if !ok {
			continue
		}

		assigned := subtaskAssignedToProperty(schema)
		if assigned == nil {
			continue
		}

		assigned.Enum = make([]any, 0, len(roleOrder))
		for _, role := range roleOrder {
			assigned.Enum = append(assigned.Enum, role)
		}
		roles := strings.Join(roleOrder, " / ")
		if toolName == SubtaskListToolName {
			assigned.Description = "必填。建议由谁执行；可用值由 RoleCapabilities 生成：" + roles + "。留空会被拒绝，不能依赖默认 commander。"
		} else {
			assigned.Description = "新增子任务（add）时必填；修改（modify）时留空表示保持原执行者。可用值由 RoleCapabilities 生成：" + roles + "。"
		}
	}

	for _, toolName := range []string{SubtaskListToolName, SubtaskPatchToolName, PatchFlowSubtasksToolName} {
		definition, ok := registryDefinitions[toolName]
		if !ok || strings.Contains(definition.Description, "角色能力矩阵（RoleCapabilities 生成）") {
			continue
		}
		definition.Description += "\n角色能力矩阵（RoleCapabilities 生成）：\n" + RoleMatrixPrompt()
		registryDefinitions[toolName] = definition
	}
}

func subtaskAssignedToProperty(schema *jsonschema.Schema) *jsonschema.Schema {
	if schema.Properties == nil {
		return nil
	}

	for _, field := range []string{"subtasks", "operations"} {
		list, ok := schema.Properties.Get(field)
		if !ok || list.Items == nil || list.Items.Properties == nil {
			continue
		}
		if assigned, ok := list.Items.Properties.Get("assigned_to"); ok {
			return assigned
		}
	}

	return nil
}

func init() {
	applyRoleMatrixToSchemas()
}
