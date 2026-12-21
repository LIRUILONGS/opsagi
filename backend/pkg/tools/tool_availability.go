package tools

import (
	"fmt"
	"strings"

	"github.com/vxcontrol/langchaingo/llms"
)

const roleMatrixDescriptionPrefix = "\n角色能力矩阵（RoleCapabilities 生成）：\n"

// toolAvailableForRole reports whether a role tool is actually registered by
// the executor under this flow's configuration.
func toolAvailableForRole(name string, availability ProbeAvailability, writesEnabled bool) bool {
	switch name {
	case PromQueryToolName:
		return availability.Prometheus
	case K8sGetToolName:
		return availability.Kubernetes
	case OpsTraceToolName:
		return availability.Ops && availability.Trace
	case OpsApplyToolName:
		return availability.Ops && writesEnabled
	case OpsSystemToolName, OpsContainersToolName, OpsLogsToolName,
		OpsBaselineToolName, OpsDiffToolName, OpsExecToolName,
		OpsWatchToolName, OpsSandboxToolName:
		return availability.Ops
	default:
		return true
	}
}

func filterRoleTools(names []string, availability ProbeAvailability, writesEnabled bool) []string {
	filtered := make([]string, 0, len(names))
	for _, name := range names {
		if toolAvailableForRole(name, availability, writesEnabled) {
			filtered = append(filtered, name)
		}
	}

	return filtered
}

func roleMatrixPromptForAvailability(availability ProbeAvailability, writesEnabled bool) string {
	var builder strings.Builder

	for _, role := range roleOrder {
		capabilities := roleCapabilities[role]
		fmt.Fprintf(&builder, "- %s: tools=[%s]; sources=[%s]; exit=%s; fallback=[%s]\n",
			role,
			strings.Join(filterRoleTools(capabilities.AllowedTools, availability, writesEnabled), ", "),
			strings.Join(capabilities.AllowedEvidenceSources, ", "),
			capabilities.OutputSchema,
			strings.Join(capabilities.FallbackRoles, ", "),
		)
	}

	commanderOnly := filterRoleTools(CommanderOnlyEvidenceTools(), availability, writesEnabled)
	fmt.Fprintf(&builder, "- commander-only evidence tools（只能派给 assigned_to=commander，或合并进 commander 收口；不得派给任何分析师）: %s\n",
		strings.Join(commanderOnly, ", "))

	return builder.String()
}

// roleDefinitionForAvailability returns a copy of a planner tool definition
// whose role matrix lists only the tools this flow actually registers.
func roleDefinitionForAvailability(
	definition llms.FunctionDefinition,
	availability ProbeAvailability,
	writesEnabled bool,
) llms.FunctionDefinition {
	if index := strings.Index(definition.Description, roleMatrixDescriptionPrefix); index >= 0 {
		definition.Description = definition.Description[:index]
	}
	definition.Description += roleMatrixDescriptionPrefix +
		roleMatrixPromptForAvailability(availability, writesEnabled)

	return definition
}
