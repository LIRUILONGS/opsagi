package flowtemplates_test

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"opsagi/pkg/flowtemplates"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The caps the template mutations enforce. A preset over them would be seeded and then
// refused on save, which is worse than not shipping it.
const (
	maxTitleRunes = 255
	maxTextRunes  = 65536
)

func TestCatalog_Shipped_CoversEveryDomainWithATemplateWithinTheMutationLimits(t *testing.T) {
	presets := flowtemplates.Shipped()
	require.NotEmpty(t, presets)

	domains := map[string]int{}
	titles := map[string]bool{}

	for _, preset := range presets {
		domains[preset.Domain]++
		assert.NotEmpty(t, strings.TrimSpace(preset.Title), "a preset has an empty title")
		assert.False(t, titles[preset.Title], "title %q ships twice", preset.Title)
		titles[preset.Title] = true

		assert.NotEmpty(t, strings.TrimSpace(preset.Text), "%s: empty text", preset.Title)
		assert.LessOrEqual(t, utf8.RuneCountInString(preset.Title), maxTitleRunes, "%s: title over the cap", preset.Title)
		assert.LessOrEqual(t, utf8.RuneCountInString(preset.Text), maxTextRunes, "%s: text over the cap", preset.Title)
	}

	// The six labels the UI groups the presets under; a preset in a seventh domain would
	// render under a heading the picker does not know.
	for _, domain := range []string{"告警诊断", "日志与指标", "变更复盘", "容量与性能", "Kubernetes", "数据库与中间件"} {
		assert.NotZero(t, domains[domain], "no shipped template covers %q", domain)
	}
	assert.Len(t, domains, 6, "a shipped template names a domain no other one uses")
}

// The probes the shipped prompts promise; a template that names none of them asks for a
// conclusion without saying where to look, which is the way a flow stalls.
var probes = []string{
	"ops_system", "ops_containers", "ops_logs", "ops_baseline", "ops_diff",
	"ops_exec", "ops_watch", "ops_trace", "prom_query", "k8s_get",
}

func TestCatalog_Shipped_EachTemplateNamesAProbeThatAnswersIt(t *testing.T) {
	for _, preset := range flowtemplates.Shipped() {
		assert.True(t,
			slices.ContainsFunc(probes, func(probe string) bool { return strings.Contains(preset.Text, probe) }),
			"%q asks for evidence without naming a probe", preset.Title)
	}
}

// Optional probes are not registered by every deployment. A shipped template
// that names one must make the availability condition and the fallback explicit
// so the model does not burn turns calling a tool the executor trimmed away.
func TestCatalog_Shipped_OptionalProbesAreConditionalOnAvailability(t *testing.T) {
	optional := []string{"prom_query", "k8s_get", "ops_trace"}
	enabledMarks := []string{"已配置", "可用", "已开启"}
	disabledMarks := []string{"未配置", "未开启", "跳过", "不要调用"}

	for _, preset := range flowtemplates.Shipped() {
		for lineNumber, line := range strings.Split(preset.Text, "\n") {
			for _, probe := range optional {
				if !strings.Contains(line, probe) {
					continue
				}
				assert.True(t, slices.ContainsFunc(enabledMarks, func(mark string) bool {
					return strings.Contains(line, mark)
				}), "%q line %d names %s without an enabled condition: %s", preset.Title, lineNumber+1, probe, line)
				assert.True(t, slices.ContainsFunc(disabledMarks, func(mark string) bool {
					return strings.Contains(line, mark)
				}), "%q line %d names %s without a disabled fallback: %s", preset.Title, lineNumber+1, probe, line)
			}
		}
	}
}

func TestCatalog_Shipped_HandsOutACopy(t *testing.T) {
	first := flowtemplates.Shipped()
	require.NotEmpty(t, first)

	first[0] = flowtemplates.Preset{Domain: "rewritten", Title: "rewritten", Text: "rewritten"}

	assert.NotEqual(t, "rewritten", flowtemplates.Shipped()[0].Title, "a caller rewrote the catalogue")
}
