package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/invopop/jsonschema"
)

func TestAIOps_Diagnosis_NormalizesEvidenceSourceAliases(t *testing.T) {
	aliases := map[string]string{
		"ops_system":      "host",
		"ops_exec":        "host",
		"ops_sandbox":     "host",
		"sandbox":         "host",
		"ops_containers":  "containers",
		"docker_inspect":  "containers",
		"docker_stats":    "containers",
		"ops_logs":        "logs",
		"host=ops_system": "host",
		"OPS_SYSTEM":      "host",
	}

	for alias, canonical := range aliases {
		diagnosis := validDiagnosis()
		diagnosis.Evidence[0].Source = alias

		if err := diagnosis.Validate(); err != nil {
			t.Errorf("source %q was refused: %v", alias, err)
			continue
		}
		if diagnosis.Evidence[0].Source != canonical {
			t.Errorf("source %q normalized to %q, want %q", alias, diagnosis.Evidence[0].Source, canonical)
		}
	}
}

func TestAIOps_Diagnosis_TargetBindingRequiresEvidenceAndNoiseExclusion(t *testing.T) {
	diagnosis := validDiagnosis()

	if err := diagnosis.ValidateTargetBinding(false); err != nil {
		t.Fatalf("an unbound diagnosis must not require target evidence: %v", err)
	}

	err := diagnosis.ValidateTargetBinding(true)
	if err == nil || !strings.Contains(err.Error(), "target_evidence") {
		t.Fatalf("bound diagnosis without target evidence error = %v", err)
	}

	diagnosis.TargetEvidence = EvidenceItems{{
		Source:    "containers",
		Query:     "ops_containers filter=payments-api",
		Timestamp: "13:41",
		Excerpt:   "payment-api-7d9c state=restarting restarts=6",
	}}
	err = diagnosis.ValidateTargetBinding(true)
	if err == nil || !strings.Contains(err.Error(), "noise_exclusion") {
		t.Fatalf("bound diagnosis without noise exclusion error = %v", err)
	}

	diagnosis.NoiseExclusion = "redis-cache restarted on the same host, but the incident target is payments-api; the target log shows OOMKilled and redis-cache has no overlap with the incident window."
	if err := diagnosis.ValidateTargetBinding(true); err != nil {
		t.Fatalf("complete target binding was refused: %v", err)
	}
}

func TestAIOps_Diagnosis_RejectsEvidenceAsAString(t *testing.T) {
	payload := `{
		"root_cause": "配置错误",
		"evidence": "a very long excerpt",
		"confidence": 0.5,
		"blast_radius": "单机",
		"recommendation": {"action":"无需动作","risk":"unknown","rollback":"无需撤销"},
		"needs_human": false
	}`

	var parsed Diagnosis
	err := json.Unmarshal([]byte(payload), &parsed)
	if err == nil {
		t.Fatal("a string evidence was accepted")
	}
	for _, want := range []string{"evidence 必须是数组", "source/query/timestamp/excerpt"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestAIOps_Diagnosis_UnwrapsAStringEncodedRecommendation(t *testing.T) {
	payload := `{
		"root_cause": "配置错误",
		"evidence": [
			{"source":"containers","query":"ops_containers","timestamp":"13:40","excerpt":"restarting"},
			{"source":"logs","query":"ops_logs source=app","timestamp":"13:40","excerpt":"[emerg]"}
		],
		"confidence": 0.5,
		"blast_radius": "单机",
		"recommendation": "{\"action\":\"无需动作\",\"risk\":\"unknown\",\"rollback\":\"无需撤销\"}",
		"needs_human": false
	}`

	var parsed Diagnosis
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed.Recommendation.Action != "无需动作" || parsed.Recommendation.Risk != "unknown" {
		t.Fatalf("recommendation not unwrapped: %+v", parsed.Recommendation)
	}
	if err := parsed.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

func TestAIOps_Diagnosis_AcceptsNumericFactQueriesAsNonReproducibleEvidence(t *testing.T) {
	diagnosis := validDiagnosis()
	diagnosis.Evidence[0].Query = "fact:900440"

	if err := diagnosis.Validate(); err != nil {
		t.Fatalf("fact query was refused: %v", err)
	}
	if !diagnosis.Evidence[0].IsFactQuery() {
		t.Error("fact query is not marked as a fact")
	}

	diagnosis.Evidence[0].Query = "fact:"
	if err := diagnosis.Validate(); err == nil || !strings.Contains(err.Error(), "缺少事实 id") {
		t.Fatalf("empty fact id error = %v, want the field refusal", err)
	}
}

func TestAIOps_Evidence_RequiresAtLeastOneReproducibleCitation(t *testing.T) {
	diagnosis := validDiagnosis()
	diagnosis.Evidence[0].Source = "fact"
	diagnosis.Evidence[0].Query = "fact:900440"
	diagnosis.Evidence[1].Source = "fact"
	diagnosis.Evidence[1].Query = "fact:900441"

	err := diagnosis.Validate()
	if err == nil || !strings.Contains(err.Error(), "全部是 fact:<id>") {
		t.Fatalf("all-fact diagnosis error = %v, want refusal naming fact-only evidence", err)
	}
}

func TestAIOps_Diagnosis_AcceptsARiskPrefixWithItsExplanation(t *testing.T) {
	for _, risk := range []string{
		"low — stress-ng-vm uses a worker thread per CPU",
		"medium: restarting one worker drops in-flight requests",
		"high risk of a short outage during the restart",
		"unknown",
	} {
		diagnosis := validDiagnosis()
		diagnosis.Recommendation.Risk = risk

		if err := diagnosis.Validate(); err != nil {
			t.Errorf("risk %q was refused: %v", risk, err)
		}
	}
}

func TestAIOps_EvidenceSchemaAdvertisesSourcesAndQueries(t *testing.T) {
	definition, ok := registryDefinitions[DiagnosisToolName]
	if !ok {
		t.Fatal("diagnosis definition is missing")
	}
	schema, ok := definition.Parameters.(*jsonschema.Schema)
	if !ok || schema.Properties == nil {
		t.Fatal("diagnosis has no object schema")
	}
	evidence, ok := schema.Properties.Get("evidence")
	if !ok || evidence.Items == nil || evidence.Items.Properties == nil {
		t.Fatal("diagnosis evidence schema is missing")
	}
	source, ok := evidence.Items.Properties.Get("source")
	if !ok {
		t.Fatal("evidence.source schema is missing")
	}
	enumValues := make([]string, 0, len(source.Enum))
	for _, value := range source.Enum {
		enumValues = append(enumValues, value.(string))
	}
	for _, want := range []string{"host", "ops_system", "host=ops_system"} {
		if !strings.Contains(strings.Join(enumValues, " "), want) {
			t.Errorf("evidence.source enum does not contain %q: %v", want, enumValues)
		}
	}
	query, ok := evidence.Items.Properties.Get("query")
	if !ok {
		t.Fatal("evidence.query schema is missing")
	}
	examples := make([]string, 0, len(query.Examples))
	for _, value := range query.Examples {
		examples = append(examples, value.(string))
	}
	for _, want := range []string{OpsLogsToolName, PromQueryToolName, "fact:<数字ID>"} {
		if !strings.Contains(strings.Join(examples, " "), want) {
			t.Errorf("evidence.query examples do not contain %q: %v", want, examples)
		}
	}
}

func TestAIOps_EvidenceSchemaHintsAreScopedToTheRole(t *testing.T) {
	logDefinition := registryDefinitions[LogFindingToolName]
	logSchema, ok := logDefinition.Parameters.(*jsonschema.Schema)
	if !ok || logSchema.Properties == nil {
		t.Fatal("log_finding has no object schema")
	}
	evidence, ok := logSchema.Properties.Get("evidence")
	if !ok || evidence.Items == nil || evidence.Items.Properties == nil {
		t.Fatal("log_finding evidence schema is missing")
	}
	source, _ := evidence.Items.Properties.Get("source")
	query, _ := evidence.Items.Properties.Get("query")

	sourceValues := enumStrings(source.Enum)
	for _, forbidden := range []string{"metrics", "changes", "ops_system", "ops_exec"} {
		if strings.Contains(strings.Join(sourceValues, " "), forbidden) {
			t.Errorf("log_finding advertises %q although its role cannot cite it: %v", forbidden, sourceValues)
		}
	}
	for _, want := range []string{"logs", "containers", "k8s", "ops_logs", "ops_containers"} {
		if !strings.Contains(strings.Join(sourceValues, " "), want) {
			t.Errorf("log_finding evidence.source is missing %q: %v", want, sourceValues)
		}
	}

	examples := enumStrings(query.Examples)
	for _, forbidden := range []string{PromQueryToolName, OpsExecToolName, OpsSystemToolName} {
		if strings.Contains(strings.Join(examples, " "), forbidden) {
			t.Errorf("log_finding advertises %q although its role cannot run it: %v", forbidden, examples)
		}
	}
	for _, want := range []string{OpsLogsToolName, OpsContainersToolName, K8sGetToolName, "fact:<数字ID>"} {
		if !strings.Contains(strings.Join(examples, " "), want) {
			t.Errorf("log_finding evidence.query is missing %q: %v", want, examples)
		}
	}

	metricDefinition := registryDefinitions[MetricFindingToolName]
	metricSchema, _ := metricDefinition.Parameters.(*jsonschema.Schema)
	metricEvidence, _ := metricSchema.Properties.Get("evidence")
	metricSource, _ := metricEvidence.Items.Properties.Get("source")
	metricQuery, _ := metricEvidence.Items.Properties.Get("query")
	if !strings.Contains(strings.Join(enumStrings(metricSource.Enum), " "), "metrics") {
		t.Error("metric_finding lost its metrics evidence source")
	}
	if !strings.Contains(strings.Join(enumStrings(metricQuery.Examples), " "), PromQueryToolName) {
		t.Error("metric_finding lost its prom_query example")
	}
}

func enumStrings(values []any) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}

	return out
}
