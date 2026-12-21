package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"opsagi/pkg/config"
	"opsagi/pkg/opsremote"
)

func TestOpsTools_SourceAllowed_HostLevelScopeDoesNotDenyEveryContainer(t *testing.T) {
	t.Parallel()

	containers := []opsremote.Container{{Name: "opsagi-test"}, {Name: "sre-lab-f075"}}
	hostLevel := &opsTools{targetScope: TargetScope{IncidentID: "INC-1"}}
	if !hostLevel.sourceAllowed("opsagi-test", containers) {
		t.Fatal("a host-level incident must allow host container logs as supporting context")
	}

	containerScoped := &opsTools{targetScope: TargetScope{
		IncidentID: "INC-2",
		Containers: []string{"sre-lab-f075"},
	}}
	if !containerScoped.sourceAllowed("sre-lab-f075", containers) {
		t.Fatal("the bound target container must be allowed")
	}
	if containerScoped.sourceAllowed("opsagi-test", containers) {
		t.Fatal("a container-scoped incident must reject another container")
	}

	unboundFlow := &opsTools{flowID: 900525}
	if !unboundFlow.sourceAllowed("pgexporter", containers) {
		t.Fatal("a flow without a container binding must not treat flow labels as a hard evidence boundary")
	}
}

func TestOpsTools_ResolveLogSource_CorrectsOutOfScopeSourceToTheOnlyTarget(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{
		IncidentID: "INC-T015",
		Containers: []string{"sre-lab-t015-l2"},
	}}
	containers := []opsremote.Container{
		{Name: "sre-lab-t015-l2"},
		{Name: "opsagi-scraper"},
		{Name: "sre-lab-t008-reco-l1"},
	}

	source, scopeNote, err := tools.resolveLogSource("opsagi-scraper", containers)
	if err != nil {
		t.Fatalf("an out-of-scope source with one target must be corrected, not failed: %v", err)
	}
	if source != "sre-lab-t015-l2" {
		t.Fatalf("source = %q, want the only target container", source)
	}
	if !strings.HasPrefix(scopeNote, "已忽略越界 source") {
		t.Fatalf("scope note = %q, want it to start by recording the ignored source", scopeNote)
	}
	for _, want := range []string{"已自动改用", "唯一目标容器", "sre-lab-t015-l2"} {
		if !strings.Contains(scopeNote, want) {
			t.Errorf("scope note = %q, want it to contain %q", scopeNote, want)
		}
	}
}

func TestOpsTools_ResolveLogSource_RefusesOutOfScopeSourceWhenScopeHasMultipleTargets(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{
		IncidentID: "INC-T015",
		Containers: []string{"sre-lab-t015-a", "sre-lab-t015-b"},
	}}
	cases := []struct {
		name       string
		containers []opsremote.Container
	}{
		{
			name: "both targets present",
			containers: []opsremote.Container{
				{Name: "sre-lab-t015-a", Image: "nginx:latest"},
				{Name: "sre-lab-t015-b", Image: "postgres:16"},
				{Name: "opsagi-scraper", Image: "nginx:latest"},
			},
		},
		{
			name: "only one target present",
			containers: []opsremote.Container{
				{Name: "sre-lab-t015-a", Image: "nginx:latest"},
				{Name: "opsagi-scraper", Image: "nginx:latest"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			source, scopeNote, err := tools.resolveLogSource("opsagi-scraper", tc.containers)
			if err == nil {
				t.Fatalf("an out-of-scope source was accepted with multiple targets: source=%q note=%q", source, scopeNote)
			}
			reason, refused := refusalText(err)
			if !refused {
				t.Fatalf("error = %q, want a Refusal", err)
			}
			for _, want := range []string{"不在本 flow 的告警目标范围内", "合法 source", "sre-lab-t015-a", "nginx:latest"} {
				if !strings.Contains(reason, want) {
					t.Errorf("refusal = %q, want it to contain %q", reason, want)
				}
			}
		})
	}
}

func TestOpsTools_ResolveLogSource_RefusesWhenOneRefMatchesSeveralContainers(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{Containers: []string{"orders-api"}}}
	containers := []opsremote.Container{
		{Name: "orders-api-1"},
		{Name: "orders-api-2"},
		{Name: "opsagi-scraper"},
	}

	source, scopeNote, err := tools.resolveLogSource("opsagi-scraper", containers)
	if err == nil {
		t.Fatalf("a dash-boundary ref matching two containers was treated as one target: source=%q note=%q", source, scopeNote)
	}
	if source != "" || scopeNote != "" {
		t.Fatalf("a refused correction leaked source=%q note=%q", source, scopeNote)
	}
	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error = %q, want a Refusal", err)
	}
	for _, want := range []string{"不在本 flow 的告警目标范围内", "合法 source", "orders-api-1", "orders-api-2"} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal = %q, want it to contain %q", reason, want)
		}
	}
}

func TestOpsTools_ResolveLogSource_RefusesRawRefFallbackWhenHostListingExcludesTarget(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{Containers: []string{"orders-api"}}}
	containers := []opsremote.Container{{Name: "payments-api-1"}, {Name: "opsagi-scraper"}}

	if source, scopeNote, err := tools.resolveLogSource("opsagi-scraper", containers); err == nil {
		t.Fatalf("a missing target was resurrected from the raw ref: source=%q note=%q", source, scopeNote)
	} else if _, refused := refusalText(err); !refused {
		t.Fatalf("error = %q, want a Refusal", err)
	}
}

func TestOpsTools_ResolveLogSource_RefusesWhenExplicitAndLabelTargetsAreBothPresent(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{
		Containers: []string{"orders-api"},
		Labels:     map[string]string{"app": "payments"},
	}}
	containers := []opsremote.Container{
		{Name: "orders-api"},
		{Name: "payments-api-1", Labels: map[string]string{"app": "payments"}},
		{Name: "opsagi-scraper"},
	}

	if source, scopeNote, err := tools.resolveLogSource("opsagi-scraper", containers); err == nil {
		t.Fatalf("the union of an explicit ref and a label selector was treated as one target: source=%q note=%q", source, scopeNote)
	} else if _, refused := refusalText(err); !refused {
		t.Fatalf("error = %q, want a Refusal", err)
	}
}

func TestOpsTools_ResolveLogSource_CorrectsOnlyWhenServiceScopeResolvesToOneContainer(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{Service: "orders"}}
	containers := []opsremote.Container{
		{Name: "orders-api-1", Labels: map[string]string{"app": "orders"}},
		{Name: "payments-api-1", Labels: map[string]string{"app": "payments"}},
		{Name: "opsagi-scraper"},
	}

	source, scopeNote, err := tools.resolveLogSource("opsagi-scraper", containers)
	if err != nil {
		t.Fatalf("a service scope with one matching container must be corrected: %v", err)
	}
	if source != "orders-api-1" {
		t.Fatalf("source = %q, want the service's only container", source)
	}
	if !strings.Contains(scopeNote, "唯一目标容器") {
		t.Fatalf("scope note = %q, want the correction to be auditable", scopeNote)
	}
}

func TestOpsTools_ResolveLogSource_RefusesWhenServiceScopeResolvesToSeveralContainers(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{Service: "orders"}}
	containers := []opsremote.Container{
		{Name: "orders-api-1", Labels: map[string]string{"app": "orders"}},
		{Name: "orders-api-2", Labels: map[string]string{"app": "orders"}},
		{Name: "opsagi-scraper"},
	}

	if source, scopeNote, err := tools.resolveLogSource("opsagi-scraper", containers); err == nil {
		t.Fatalf("a service scope matching two containers was treated as unique: source=%q note=%q", source, scopeNote)
	} else if reason, refused := refusalText(err); !refused {
		t.Fatalf("error = %q, want a Refusal", err)
	} else if !strings.Contains(reason, "orders-api-1") || !strings.Contains(reason, "orders-api-2") {
		t.Fatalf("refusal = %q, want both legal service-scoped sources", reason)
	}
}

func TestOpsTools_SingleTargetContainer_RequiresAnAuthoritativeHostListing(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{Containers: []string{"orders-api"}}}
	if got, ok := tools.singleTargetContainer(nil); !ok || got != "orders-api" {
		t.Fatalf("with no host listing the explicit ref should stand in: got=%q ok=%v", got, ok)
	}
	if got, ok := tools.singleTargetContainer([]opsremote.Container{}); ok {
		t.Fatalf("an empty successful host listing must not fall back to the raw ref: got=%q", got)
	}
	if got, ok := tools.singleTargetContainer([]opsremote.Container{{Name: "payments-api-1"}}); ok {
		t.Fatalf("a host listing without the target must not fall back to the raw ref: got=%q", got)
	}

	multi := &opsTools{targetScope: TargetScope{Containers: []string{"orders-api-1", "orders-api-2"}}}
	if got, ok := multi.singleTargetContainer([]opsremote.Container{{Name: "orders-api-1"}}); ok {
		t.Fatalf("a multi-target scope must not collapse to the one target present on the host: got=%q", got)
	}

	hostLevel := &opsTools{targetScope: TargetScope{IncidentID: "INC-1"}}
	if got, ok := hostLevel.singleTargetContainer([]opsremote.Container{{Name: "orders-api", Labels: map[string]string{"opsagi.incident_id": "INC-1"}}}); ok {
		t.Fatalf("a host-level incident must not select a container from an incident label: got=%q", got)
	}
}

func TestOpsTools_ResolveLogSource_RejectsIllegalSourceBeforeCorrecting(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{Containers: []string{"orders-api"}}}
	containers := []opsremote.Container{{Name: "orders-api"}}
	for _, source := range []string{"opsagi-scraper; id", "$(id)", "orders-api/../other", "*", "orders api"} {
		got, scopeNote, err := tools.resolveLogSource(source, containers)
		if err == nil {
			t.Errorf("illegal source %q was corrected to %q", source, got)
			continue
		}
		reason, refused := refusalText(err)
		if !refused {
			t.Errorf("error for %q = %q, want a Refusal", source, err)
		} else if !strings.Contains(reason, "非法") {
			t.Errorf("refusal for %q = %q, want the illegal-source refusal", source, reason)
		}
		if scopeNote != "" {
			t.Errorf("illegal source %q produced a correction note %q", source, scopeNote)
		}
	}
}

func TestOpsTools_HandleLogs_RefusesAnIllegalSourceBeforeItDials(t *testing.T) {
	t.Parallel()

	tools := &opsTools{}
	for _, source := range []string{"opsagi-scraper; reboot", "$(id)", "opsagi-scraper`id`", "a b"} {
		args, err := json.Marshal(OpsLogsArgs{Source: source})
		if err != nil {
			t.Fatalf("marshal args for %q: %v", source, err)
		}
		if _, err := tools.HandleLogs(t.Context(), OpsLogsToolName, args); err == nil {
			t.Errorf("illegal source %q was accepted", source)
		} else if reason, refused := refusalText(err); !refused {
			t.Errorf("error for %q = %q, want the illegal-source refusal", source, err)
		} else if !strings.Contains(reason, "非法") {
			t.Errorf("refusal for %q = %q, want the illegal-source refusal", source, reason)
		}
	}
}

func TestOpsTools_ResolveLogSource_ResolvesUniqueImageRepositoryAliasWithinFlowScope(t *testing.T) {
	t.Parallel()

	tools := &opsTools{
		flowID: 35,
		targetScope: TargetScope{
			IncidentID: "INC-F035",
			Containers: []string{"sre-lab-f035-client-l4", "sre-lab-f035-l4"},
		},
	}
	containers := []opsremote.Container{
		{Name: "sre-lab-f035-client-l4", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "35"}},
		{Name: "sre-lab-f035-l4", Image: "haproxy:3.0", Labels: map[string]string{"sre-lab": "35"}},
		{Name: "sre-lab-f036-client-l4", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "36"}},
	}

	source, scopeNote, err := tools.resolveLogSource("nginx", containers)
	if err != nil {
		t.Fatalf("a unique image repository alias in scope was refused: %v", err)
	}
	if source != "sre-lab-f035-client-l4" {
		t.Fatalf("source = %q, want the unique nginx target", source)
	}
	for _, want := range []string{"镜像仓库名", "唯一", "别名", "本 flow scope", "nginx", "sre-lab-f035-client-l4", "nginx:latest"} {
		if !strings.Contains(scopeNote, want) {
			t.Errorf("scope note = %q, want it to contain %q", scopeNote, want)
		}
	}

	exact, exactNote, err := tools.resolveLogSource("sre-lab-f035-l4", containers)
	if err != nil {
		t.Fatalf("an exact target container name was refused: %v", err)
	}
	if exact != "sre-lab-f035-l4" || exactNote != "" {
		t.Fatalf("exact source resolved to %q with note %q, want it unchanged and unaudited", exact, exactNote)
	}
}

func TestOpsTools_ResolveLogSource_RefusesAmbiguousImageRepositoryAliasAndListsLegalSources(t *testing.T) {
	t.Parallel()

	tools := &opsTools{
		flowID: 35,
		targetScope: TargetScope{
			Containers: []string{"sre-lab-f035-client-l4", "sre-lab-f035-l4"},
		},
	}
	containers := []opsremote.Container{
		{Name: "sre-lab-f035-client-l4", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "35"}},
		{Name: "sre-lab-f035-l4", Image: "docker.io/library/nginx:1.27", Labels: map[string]string{"sre-lab": "35"}},
		{Name: "sre-lab-f036-client-l4", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "36"}},
	}

	source, scopeNote, err := tools.resolveLogSource("nginx", containers)
	if err == nil {
		t.Fatalf("an ambiguous image repository alias was accepted: source=%q note=%q", source, scopeNote)
	}
	if source != "" || scopeNote != "" {
		t.Fatalf("a refused alias leaked source=%q note=%q", source, scopeNote)
	}
	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error = %q, want a Refusal", err)
	}
	for _, want := range []string{"镜像仓库名", "多个容器", "合法 source", "sre-lab-f035-client-l4", "nginx:latest", "sre-lab-f035-l4", "docker.io/library/nginx:1.27"} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal = %q, want it to contain %q", reason, want)
		}
	}
	if strings.Contains(reason, "sre-lab-f036-client-l4") {
		t.Errorf("refusal leaked an out-of-scope container: %q", reason)
	}
}

func TestOpsTools_ResolveLogSource_IgnoresImageAliasesOutsideFlowScope(t *testing.T) {
	t.Parallel()

	tools := &opsTools{
		flowID: 35,
		targetScope: TargetScope{
			Containers: []string{"sre-lab-f035-client-l4", "sre-lab-f035-l4"},
		},
	}
	containers := []opsremote.Container{
		{Name: "sre-lab-f035-client-l4", Image: "busybox:1.36", Labels: map[string]string{"sre-lab": "35"}},
		{Name: "sre-lab-f035-l4", Image: "alpine:3.20", Labels: map[string]string{"sre-lab": "35"}},
		{Name: "outside-nginx", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "36"}},
	}

	source, scopeNote, err := tools.resolveLogSource("nginx", containers)
	if err == nil {
		t.Fatalf("an out-of-scope image alias was resolved: source=%q note=%q", source, scopeNote)
	}
	if source != "" || scopeNote != "" {
		t.Fatalf("a refused out-of-scope alias leaked source=%q note=%q", source, scopeNote)
	}
	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error = %q, want a Refusal", err)
	}
	for _, want := range []string{"不在本 flow 的告警目标范围内", "合法 source", "sre-lab-f035-client-l4", "sre-lab-f035-l4"} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal = %q, want it to contain %q", reason, want)
		}
	}
	if strings.Contains(reason, "outside-nginx") {
		t.Errorf("refusal listed an out-of-scope container: %q", reason)
	}

	single := &opsTools{
		flowID:      35,
		targetScope: TargetScope{Containers: []string{"sre-lab-f035-client-l4"}},
	}
	source, scopeNote, err = single.resolveLogSource("nginx", containers)
	if err != nil {
		t.Fatalf("single-target correction failed when an out-of-scope image alias existed: %v", err)
	}
	if source != "sre-lab-f035-client-l4" || !strings.HasPrefix(scopeNote, "已忽略越界 source") {
		t.Fatalf("single-target fallback = %q note=%q, want the only in-scope target", source, scopeNote)
	}
}

func TestOpsTools_MissingLogSourceRefusal_ListsLegalSources(t *testing.T) {
	t.Parallel()

	tools := &opsTools{
		flowID: 35,
		targetScope: TargetScope{
			Containers: []string{"sre-lab-f035-client-l4", "sre-lab-f035-l4"},
		},
	}
	containers := []opsremote.Container{
		{Name: "sre-lab-f035-client-l4", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "35"}},
		{Name: "sre-lab-f035-l4", Image: "haproxy:3.0", Labels: map[string]string{"sre-lab": "35"}},
	}

	reason, refused := refusalText(tools.refuseMissingLogSource(containers))
	if !refused {
		t.Fatal("missing source on a multi-target flow did not return a Refusal")
	}
	for _, want := range []string{"绑定了 2 个目标容器", "必须用 source 指定其中一个", "合法 source", "sre-lab-f035-client-l4", "nginx:latest", "sre-lab-f035-l4", "haproxy:3.0"} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal = %q, want it to contain %q", reason, want)
		}
	}
}

func TestOpsTools_ImageAliasResolution_IsReadOnlyAndDoesNotAffectContainerRestart(t *testing.T) {
	t.Parallel()

	tools := &opsTools{
		flowID: 35,
		targetScope: TargetScope{
			IncidentID: "INC-F035",
			Containers: []string{"sre-lab-f035-client-l4", "sre-lab-f035-l4"},
		},
	}
	containers := []opsremote.Container{
		{Name: "sre-lab-f035-client-l4", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "35"}},
		{Name: "sre-lab-f035-l4", Image: "haproxy:3.0", Labels: map[string]string{"sre-lab": "35"}},
	}

	if source, _, err := tools.resolveLogSource("nginx", containers); err != nil || source != "sre-lab-f035-client-l4" {
		t.Fatalf("read-only log alias resolution failed: source=%q err=%v", source, err)
	}
	if tools.sourceAllowed("nginx", containers) {
		t.Fatal("image alias leaked into sourceAllowed")
	}
	if err := tools.checkContainerTarget("nginx", containers); err == nil {
		t.Fatal("image alias was accepted as a scoped container target")
	}
	if err := validateContainerRestartTarget(tools.targetScope, tools.flowID, "nginx", containers); err == nil {
		t.Fatal("image alias was accepted by the container_restart write gate")
	}
	if err := validateContainerRestartTarget(tools.targetScope, tools.flowID, "sre-lab-f035-client-l4", containers); err != nil {
		t.Fatalf("the real target container must still pass the write gate: %v", err)
	}
}

func TestOpsTools_ImageRepositoryAlias_StripsRegistryTagAndDigest(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		image string
		want  string
	}{
		{image: "nginx:latest", want: "nginx"},
		{image: "docker.io/library/nginx:1.27-alpine", want: "nginx"},
		{image: "registry.local:5000/team/nginx@sha256:abc123", want: "nginx"},
		{image: "localhost:5000/nginx", want: "nginx"},
		{image: "my-app", want: "my-app"},
		{image: "", want: ""},
	} {
		if got := imageRepositoryAlias(tc.image); got != tc.want {
			t.Errorf("imageRepositoryAlias(%q) = %q, want %q", tc.image, got, tc.want)
		}
	}
}

func TestCatalogueArgs_CarriesEveryPlaceholderTheCatalogueDeclares(t *testing.T) {
	args := catalogueArgs(OpsExecArgs{
		Command:   "image_history",
		Unit:      "docker.service",
		Container: "caddy",
		Path:      "/etc/nginx/nginx.conf",
		Image:     "caddy:2.10.2-alpine",
		Lines:     50,
	})

	rendered, err := opsremote.Render("image_history", args)
	if err != nil {
		t.Fatalf("an argument the schema carries was not rendered: %v", err)
	}
	if !strings.Contains(rendered, "caddy:2.10.2-alpine") || !strings.Contains(rendered, "-n 50") {
		t.Errorf("command = %q, want the image and the count in it", rendered)
	}
}

func TestCatalogueArgs_LeavesTheCountOutWhenItWasNotGiven(t *testing.T) {
	args := catalogueArgs(OpsExecArgs{Command: "listen_ports"})
	if _, ok := args["Lines"]; ok {
		t.Errorf("Lines = %q, want the catalogue to apply its own default", args["Lines"])
	}
}

func TestOpsTools_HandleExec_RefusesAnUnknownCommandBeforeItDials(t *testing.T) {
	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}

	_, err := tools.HandleExec(t.Context(), OpsExecToolName, []byte(`{"command":"run_rm_rf"}`))
	if err == nil {
		t.Fatal("unknown command was accepted")
	}
	if !strings.Contains(err.Error(), "未知的只读命令") {
		t.Errorf("error = %q, want the catalogue refusal", err)
	}
}

func TestOpsTools_HandleExec_RefusesAnArgumentCarryingAShellBeforeItDials(t *testing.T) {
	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}

	_, err := tools.HandleExec(t.Context(), OpsExecToolName, []byte(`{"command":"unit_status","unit":"sshd; id"}`))
	if err == nil {
		t.Fatal("an argument carrying a shell was accepted")
	}
	if !strings.Contains(err.Error(), "非法") {
		t.Errorf("error = %q, want the argument refusal", err)
	}
}

func TestOpsTools_HandleExec_TakesTheHostAddressForTheIdItWasGiven(t *testing.T) {
	tools := &opsTools{
		targets: map[string]opsremote.Target{
			"lab":    {ID: "lab", Host: "192.0.2.10"},
			"backup": {ID: "backup", Host: "192.0.2.11"},
		},
		order: []string{"backup", "lab"},
	}

	for _, given := range []string{"lab", "192.0.2.10"} {
		target, err := tools.resolve(given)
		if err != nil {
			t.Fatalf("resolve(%q): %v", given, err)
		}
		if target.ID != "lab" {
			t.Errorf("resolve(%q) = %q, want lab", given, target.ID)
		}
	}

	if _, err := tools.resolve("192.0.2.99"); err == nil {
		t.Error("an address that belongs to no target was accepted")
	}
}

func TestOpsTools_Resolve_FallsBackToTheOnlyConfiguredTarget(t *testing.T) {
	tools := &opsTools{
		targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}},
		order:   []string{"lab"},
	}

	target, err := tools.resolve("target-from-an-old-prompt")
	if err != nil {
		t.Fatalf("single target did not absorb an unknown id: %v", err)
	}
	if target.ID != "lab" {
		t.Fatalf("resolve fell back to %q, want lab", target.ID)
	}
}

func TestOpsTools_TargetSchemaEnumeratesConfiguredIDs(t *testing.T) {
	definition := targetScopedDefinition(registryDefinitions[OpsSystemToolName], []string{"prod", "staging"})
	raw, err := json.Marshal(definition.Parameters)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	if !strings.Contains(string(raw), `"enum":["prod","staging"]`) {
		t.Fatalf("target schema has no configured enum: %s", raw)
	}
	if strings.Contains(string(raw), `"lab"`) {
		t.Fatalf("target schema still hard-codes lab: %s", raw)
	}
}

func TestOpsTools_ValidResourceNameAcceptsSystemdAndLogPaths(t *testing.T) {
	for _, name := range []string{"user@1000.service", "*.service", "var/log/containers", "nginx", "opslab-broken"} {
		if !validResourceName(name) {
			t.Errorf("validResourceName(%q) = false, want true", name)
		}
	}

	for _, name := range []string{"", "sshd; id", "nginx && reboot", "$(id)", "`id`", "a b", "x\ny"} {
		if validResourceName(name) {
			t.Errorf("validResourceName(%q) = true, want false", name)
		}
	}
}

func TestOpsTools_RenderExecCommandAcceptsASystemdInstanceName(t *testing.T) {
	command, err := renderExecCommand("unit_status", map[string]string{"Unit": "user@1000.service"})
	if err != nil {
		t.Fatalf("a legal systemd instance name was refused: %v", err)
	}
	if !strings.Contains(command, "'user@1000.service'") {
		t.Fatalf("command = %q, want the quoted unit name", command)
	}
}

func TestOpsTools_HandleSandbox_RefusesWorkshopWithoutEgressAsAnAnswer(t *testing.T) {
	tools := &opsTools{
		targets:        map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}},
		sandboxNetwork: false,
	}

	result, err := tools.HandleSandbox(t.Context(), OpsSandboxToolName, []byte(`{"target":"lab","script":"echo hi","mode":"workshop"}`))
	if err == nil {
		t.Fatalf("workshop without egress was allowed, result = %q", result)
	}

	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error %q is not a refusal, so the model reads it as a broken tool", err)
	}
	for _, want := range []string{"OPSAGI_SANDBOX_NETWORK", "ask"} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal %q does not mention %q", reason, want)
		}
	}
}

func TestOpsTools_HandleSandbox_RefusesAnImageNameCarryingShellAsAnAnswer(t *testing.T) {
	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}, sandboxNetwork: true}

	_, err := tools.HandleSandbox(t.Context(), OpsSandboxToolName, []byte(`{"target":"lab","script":"echo hi","image":"debian;reboot"}`))
	if err == nil {
		t.Fatal("an image name carrying a shell was accepted")
	}
	if _, refused := refusalText(err); !refused {
		t.Fatalf("error %q is not a refusal", err)
	}
}

func TestOpsTools_HandleSandbox_RefusesAnUnknownShapeBeforeItDials(t *testing.T) {
	// No targets: if the shape were checked after dialling, the answer would be
	// "no host configured" rather than the shape that the model can correct.
	tools := &opsTools{sandboxNetwork: true}

	_, err := tools.HandleSandbox(t.Context(), OpsSandboxToolName, []byte(`{"target":"lab","script":"echo hi","mode":"root"}`))
	if err == nil {
		t.Fatal("an unknown shape was accepted")
	}

	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error %q is not a refusal, so the model reads it as a broken tool", err)
	}
	for _, want := range []string{"root", "probe", "workshop"} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal %q does not mention %q", reason, want)
		}
	}
}

func TestOpsTools_HandleExec_AnswersAnEmptyCommandWithTheCatalogue(t *testing.T) {
	tools := &opsTools{}

	_, err := tools.HandleExec(t.Context(), OpsExecToolName, []byte(`{}`))
	if err == nil {
		t.Fatal("a missing command was accepted")
	}
	for _, want := range []string{"缺少 command", "listen_ports", "docker_inspect"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to mention %q", err, want)
		}
	}
}

func TestFormatExec_QuotesTheCommandThatProducedTheEvidence(t *testing.T) {
	target := opsremote.Target{ID: "lab", Host: "192.0.2.10", Port: 22}
	res := opsremote.Result{
		Command:  "ss -lntup 2>/dev/null",
		Stdout:   "State  Local\nLISTEN 0.0.0.0:443\n",
		ExitCode: 0,
	}

	out := formatExec(target, "listen_ports", res)

	for _, want := range []string{
		"192.0.2.10:22",
		"listen_ports",
		"退出码 0",
		"ss -lntup 2>/dev/null",
		"0.0.0.0:443",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report is missing %q:\n%s", want, out)
		}
	}
}

func TestFormatExec_SaysWhenTheCommandProducedNothing(t *testing.T) {
	target := opsremote.Target{ID: "lab", Host: "192.0.2.10", Port: 22}

	out := formatExec(target, "kernel_log", opsremote.Result{Command: "dmesg -T", ExitCode: 1})

	if !strings.Contains(out, "没有任何输出") {
		t.Errorf("an empty result reads as evidence of absence:\n%s", out)
	}
}

// A param the renderer knows but the tool has no field for reads to the model as
// a missing argument it cannot supply, so the command is unusable however well it
// is written.
func TestOpsTools_HandleExec_GivesTheModelAFieldForEveryCatalogueParam(t *testing.T) {
	t.Parallel()

	filled := OpsExecArgs{
		Target:    "lab",
		Command:   "listen_ports",
		Unit:      "nginx.service",
		Container: "opslab-broken",
		Path:      "/etc/nginx/nginx.conf",
		Image:     "nginx:1.27-alpine",
		Database:  "shop",
		Lines:     10,
		Rank:      3,
	}

	available := catalogueArgs(filled)

	for _, command := range opsremote.Commands() {
		for _, param := range command.Params {
			if _, ok := available[param.Template]; !ok {
				t.Errorf("command %q declares param %q, which the tool cannot supply", command.ID, param.Template)
			}
		}
	}
}

func TestOpsTools_TraceIsAbsentUntilTheOperatorTurnsItOn(t *testing.T) {
	host := config.Config{OpsTargets: `[{"id":"lab","host":"192.0.2.10"}]`}

	off := NewOpsTools(&host)
	if off.IsAvailable() != true {
		t.Fatal("the fixture has no target, so this proves nothing about the gate")
	}
	if off.TraceAvailable() {
		t.Error("kernel tracing is offered before the operator allowed it")
	}

	host.OpsSandboxBPF = true
	if !NewOpsTools(&host).TraceAvailable() {
		t.Error("kernel tracing is still absent with OPSAGI_SANDBOX_BPF set")
	}

	noHost := config.Config{OpsSandboxBPF: true}
	if NewOpsTools(&noHost).TraceAvailable() {
		t.Error("kernel tracing is offered without a target to trace")
	}
}

func TestOpsTools_HandleTrace_RefusesAnIdOutsideTheCatalogueAsAnAnswer(t *testing.T) {
	tools := &opsTools{
		targets:    map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}},
		sandboxBPF: true,
	}

	_, err := tools.HandleTrace(t.Context(), OpsTraceToolName, []byte(`{"target":"lab","script":"run_rm_rf"}`))
	if err == nil {
		t.Fatal("an id outside the catalogue was accepted")
	}

	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error %q is not a refusal, so the model reads it as a broken tool", err)
	}
	for _, want := range []string{"runqlat", "offcputime"} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal %q does not tell the model what it could ask for (%q)", reason, want)
		}
	}
}

func TestRegistry_OpsTraceDescriptionNamesEveryCatalogueScript(t *testing.T) {
	t.Parallel()

	definition, ok := registryDefinitions[OpsTraceToolName]
	if !ok {
		t.Fatal("ops_trace has no definition, so the model never learns it exists")
	}

	for _, script := range opsremote.TraceScripts() {
		if !strings.Contains(definition.Description, script.ID) {
			t.Errorf("the description does not name %q, so the model cannot choose it", script.ID)
		}
	}
	if !strings.Contains(definition.Description, "OPSAGI_SANDBOX_BPF") {
		t.Error("the description does not say what turns the tool on")
	}
}

func TestFormatLogs_CutTailReportsHowManyLinesWereDropped(t *testing.T) {
	t.Parallel()

	var stdout strings.Builder
	for lines := 1; lines <= 400; lines++ {
		fmt.Fprintf(&stdout, "2026-11-23T04:21:%02dZ line %d the guard rejected the connection to 10.0.0.7\n", lines%60, lines)
	}

	formatted := formatLogs(
		opsremote.Target{ID: "lab", Host: "192.0.2.10", Port: 22},
		"容器 opslab-log-apache 日志",
		opsremote.Result{ExitCode: 0, Stdout: stdout.String()},
	)

	if want := "共 400 行"; !strings.Contains(formatted, want) {
		t.Errorf("result does not state the total line count (%q), so a partial sample reads as the whole log", want)
	}
	if !strings.Contains(formatted, "line 400 the guard rejected") {
		t.Error("the newest line was not kept")
	}
	if strings.Contains(formatted, "line 1 the guard rejected") {
		t.Error("the oldest line survived, so the cut is not a tail")
	}
	if len(formatted) > 12*1024 {
		t.Errorf("result is %d bytes, which overruns the size the tool promises the model", len(formatted))
	}
}

func TestOpsDiff_HandleDiff_TakesTheSampleIdsBaselineReturned(t *testing.T) {
	t.Parallel()

	tools := &opsTools{}
	before := opsremote.Fingerprint{Label: "before", Host: "lab", Load1: 22.4, CPUPercent: 88}
	after := opsremote.Fingerprint{Label: "after", Host: "lab", Load1: 0.9, CPUPercent: 12}
	beforeID := tools.Samples().put(before)
	afterID := tools.Samples().put(after)

	args, err := json.Marshal(OpsDiffArgs{Before: beforeID, After: afterID})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}

	rendered, err := tools.HandleDiff(t.Context(), OpsDiffToolName, args)
	if err != nil {
		t.Fatalf("the ids ops_baseline printed were refused: %v", err)
	}

	for _, want := range []string{"before", "after", "22.4", "0.9"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("diff %q does not show %q, so the two samples were not the ones the ids named", rendered, want)
		}
	}
}

func TestOpsDiff_HandleDiff_NamesTheSideWhoseSampleIsGone(t *testing.T) {
	t.Parallel()

	tools := &opsTools{}
	afterID := tools.Samples().put(opsremote.Fingerprint{Label: "after", Host: "lab", Load1: 0.9})

	args, err := json.Marshal(OpsDiffArgs{Before: "base-99", After: afterID})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}

	_, err = tools.HandleDiff(t.Context(), OpsDiffToolName, args)
	if err == nil {
		t.Fatal("an id that names no sample was accepted")
	}
	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error %q is not a refusal, so the executor retries a call the model must correct", err)
	}
	for _, want := range []string{"before", "base-99", "本任务现有的采样编号", afterID} {
		if !strings.Contains(reason, want) {
			t.Errorf("error %q does not tell the model %q, so it cannot tell a typo from a sample taken in another task", err, want)
		}
	}
}

func TestOpsDiff_HandleDiff_SaysSoWhenThereIsNoSampleToPointAt(t *testing.T) {
	t.Parallel()

	tools := &opsTools{}

	args, err := json.Marshal(OpsDiffArgs{Before: "base-1", After: "base-2"})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}

	_, err = tools.HandleDiff(t.Context(), OpsDiffToolName, args)
	if err == nil {
		t.Fatal("an id that names no sample was accepted")
	}
	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error %q is not a refusal, so the executor retries a call the model must correct", err)
	}
	for _, want := range []string{"base-1", "本任务还没有采集过任何采样"} {
		if !strings.Contains(reason, want) {
			t.Errorf("error %q does not tell the model %q, so it waits for a list that will never come", err, want)
		}
	}
}

func TestOpsDiff_HandleDiff_RefusesToCompareASampleWithItself(t *testing.T) {
	t.Parallel()

	tools := &opsTools{}
	id := tools.Samples().put(opsremote.Fingerprint{Label: "after", Host: "lab", Load1: 1.4})

	args, err := json.Marshal(OpsDiffArgs{Before: id, After: id})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}

	_, err = tools.HandleDiff(t.Context(), OpsDiffToolName, args)
	if err == nil {
		t.Fatal("a sample compared with itself was rendered as a real before/after")
	}
	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error %q is not a refusal, so the executor retries a call the model must correct", err)
	}
	for _, want := range []string{id, "同一条采样", "噪声"} {
		if !strings.Contains(reason, want) {
			t.Errorf("error %q does not tell the model %q", err, want)
		}
	}
}

func TestOpsDiff_HandleDiff_AnswersEveryPolicyErrorAsARefusal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args string
		want []string
	}{
		{
			name: "missing before",
			args: `{"after":"base-2"}`,
			want: []string{"before 与 after 都是必填", "ops_baseline", "base-3"},
		},
		{
			name: "missing after",
			args: `{"before":"base-1"}`,
			want: []string{"before 与 after 都是必填", "ops_baseline", "base-3"},
		},
		{
			name: "an id that was never sampled",
			args: `{"before":"baseline-one","after":"base-2"}`,
			want: []string{"before", "baseline-one", "本任务还没有采集过任何采样", "ops_baseline"},
		},
		{
			name: "fingerprint without a host",
			args: `{"before":"{\"label\":\"before\",\"load1\":1}","after":"{\"label\":\"after\",\"host\":\"lab\",\"load1\":1}"}`,
			want: []string{"before", "缺少主机信息", "ops_baseline"},
		},
		{
			name: "samples from different hosts",
			args: `{"before":"{\"label\":\"before\",\"host\":\"lab-a\",\"load1\":1}","after":"{\"label\":\"after\",\"host\":\"lab-b\",\"load1\":1}"}`,
			want: []string{"不同主机", "lab-a", "lab-b", "无法对比"},
		},
		{
			name: "malformed arguments",
			args: `{"before":`,
			want: []string{"解析参数失败"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := (&opsTools{}).HandleDiff(t.Context(), OpsDiffToolName, []byte(tt.args))
			if err == nil {
				t.Fatal("an invalid ops_diff call was accepted")
			}
			reason, refused := refusalText(err)
			if !refused {
				t.Fatalf("error %q is not a refusal, so the executor retries a call the model must correct", err)
			}
			for _, want := range tt.want {
				if !strings.Contains(reason, want) {
					t.Errorf("refusal %q does not tell the model %q", reason, want)
				}
			}
		})
	}
}

func TestOpsDiff_HandleDiff_StillTakesTheFingerprintItself(t *testing.T) {
	t.Parallel()

	tools := &opsTools{}
	args, err := json.Marshal(OpsDiffArgs{
		Before: `{"label":"before","host":"lab","load1":22.4}`,
		After:  `{"label":"after","host":"lab","load1":0.9}`,
	})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}

	rendered, err := tools.HandleDiff(t.Context(), OpsDiffToolName, args)
	if err != nil {
		t.Fatalf("a caller that pasted the fingerprint itself was refused: %v", err)
	}
	if !strings.Contains(rendered, "22.4") {
		t.Errorf("diff %q does not carry the pasted numbers", rendered)
	}
}

// The flow builds a fresh probe toolset for every commander chain, so a sample
// has to live outside the toolset or the second chain cannot name the first
// chain's baseline. This is the failure a real flow hit: ops_baseline printed
// base-3, and the next ops_diff answered that the task had collected nothing.
func TestOpsDiff_HandleDiff_TakesASampleThePreviousToolsetCollected(t *testing.T) {
	t.Parallel()

	shared := (&opsTools{}).Samples()
	first := (&opsTools{}).WithSamples(shared)
	second := (&opsTools{}).WithSamples(shared)

	beforeID := first.Samples().put(opsremote.Fingerprint{Label: "before", Host: "lab", Load1: 22.4})
	afterID := second.Samples().put(opsremote.Fingerprint{Label: "after", Host: "lab", Load1: 0.9})

	args, err := json.Marshal(OpsDiffArgs{Before: beforeID, After: afterID})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}

	rendered, err := second.HandleDiff(t.Context(), OpsDiffToolName, args)
	if err != nil {
		t.Fatalf("the sample taken by another toolset was refused: %v", err)
	}
	for _, want := range []string{"22.4", "0.9"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("diff %q does not show %q, so the two samples were not the ones the ids named", rendered, want)
		}
	}
}

func TestOpsTools_WithSamples_LeavesAnUnsharedToolsetWithItsOwnStore(t *testing.T) {
	t.Parallel()

	one := &opsTools{}
	two := &opsTools{}
	id := one.Samples().put(opsremote.Fingerprint{Label: "only", Host: "lab", Load1: 1})

	if _, ok := two.Samples().get(id); ok {
		t.Errorf("a toolset that was never handed a store still resolved %q, so the stores are process-wide", id)
	}
}

func TestContainers_FormatContainers_StatesTheMatchCountSoNobodyCountsRows(t *testing.T) {
	t.Parallel()

	all := []opsremote.Container{
		{Name: "seal-engraver-backend", State: "running", Image: "img/backend"},
		{Name: "seal-engraver-postgres", State: "exited", Image: "postgres:16"},
		{Name: "opslab-db", State: "running", Image: "postgres:16"},
	}
	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}

	filtered := formatContainers(target, all, filterContainers(all, "seal-engraver-"), nil, "seal-engraver-")
	if !strings.Contains(filtered, `名字里包含 "seal-engraver-" 的容器 2 个（这台主机上共 3 个）`) {
		t.Errorf("filtered listing = %q, want the count stated in the header", filtered)
	}
	if strings.Contains(filtered, "opslab-db") {
		t.Errorf("filtered listing = %q, want the container the filter excludes left out", filtered)
	}

	everything := formatContainers(target, all, all, nil, "")
	if !strings.Contains(everything, "容器 3 个") {
		t.Errorf("unfiltered listing = %q, want the total stated", everything)
	}
}

func TestContainers_FormatContainers_TellsAnEmptyMatchFromAHostWithoutDocker(t *testing.T) {
	t.Parallel()

	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}
	all := []opsremote.Container{{Name: "opslab-db", State: "running"}}

	empty := formatContainers(target, all, filterContainers(all, "nginx"), nil, "nginx")
	for _, want := range []string{`名字里包含 "nginx" 的容器 0 个`, "共 1 个", "不带 filter"} {
		if !strings.Contains(empty, want) {
			t.Errorf("empty match = %q, want it to carry %q", empty, want)
		}
	}
	if strings.Contains(empty, "未安装 Docker") {
		t.Errorf("empty match = %q, want no claim that Docker is missing", empty)
	}

	bare := formatContainers(target, nil, nil, nil, "nginx")
	if !strings.Contains(bare, "没有检测到容器") {
		t.Errorf("host without containers = %q, want the Docker hint", bare)
	}
}

func TestContainers_FormatContainers_SurfacesUnreadableLogDrivers(t *testing.T) {
	t.Parallel()

	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}
	all := []opsremote.Container{
		{Name: "sre-lab-target", State: "running", LogDriver: "none"},
		{Name: "sre-lab-noisy", State: "running", LogDriver: "json-file"},
	}

	out := formatContainers(target, all, all, nil, "")
	for _, want := range []string{
		"日志采集提醒",
		"sre-lab-target",
		"日志驱动=none（日志不可读）",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("listing = %q, want it to carry %q", out, want)
		}
	}
	if strings.Contains(out, "sre-lab-noisy、") || strings.Contains(out, "、sre-lab-noisy") {
		t.Errorf("listing = %q, want json-file container left out of the unreadable summary", out)
	}
}

func TestContainers_FilterContainers_KeepsEveryContainerWithoutAFilter(t *testing.T) {
	t.Parallel()

	all := []opsremote.Container{{Name: "a"}, {Name: "b"}}
	if got := filterContainers(all, ""); len(got) != 2 {
		t.Errorf("filtered = %+v, want the whole listing back for an empty filter", got)
	}
	if got := filterContainers(all, "b"); len(got) != 1 || got[0].Name != "b" {
		t.Errorf("filtered = %+v, want only b", got)
	}
}

func TestContainers_FilterContainersByFlow_KeepsOwnAndLabelledContainers(t *testing.T) {
	t.Parallel()

	all := []opsremote.Container{
		{Name: "acme-opsagi-terminal-42"},
		{Name: "sre-lab-f001-l3", Labels: map[string]string{"sre-lab": "42"}},
		{Name: "sre-lab-f002-l4", Labels: map[string]string{"sre-lab": "43"}},
		{Name: "opslab-db", Labels: map[string]string{"opsagi.flow_id": "42"}},
		{Name: "unrelated"},
	}

	scoped := filterContainersByFlow(all, 42)
	if len(scoped) != 3 {
		t.Fatalf("scoped = %+v, want own terminal, sre-lab=42 and opsagi.flow_id=42", scoped)
	}
	if len(filterContainersByFlow(all, 99)) != 0 {
		t.Error("an unknown flow matched containers it does not own")
	}

	ownOnly := []opsremote.Container{{Name: "acme-opsagi-terminal-77"}, {Name: "sre-lab-f001-l3", Labels: map[string]string{"sre-lab": "1"}}}
	if got := filterContainersByFlow(ownOnly, 77); len(got) != 0 {
		t.Errorf("scoped = %+v, want no isolation when no container carries flow 77's label", got)
	}
}

func scopedAllContainersFixture() (*opsTools, opsremote.Target, []opsremote.Container) {
	tools := &opsTools{
		flowID: 35,
		targetScope: TargetScope{
			IncidentID: "INC-F035",
			Containers: []string{"sre-lab-f035-client-l4", "sre-lab-f035-l4"},
		},
	}
	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}
	containers := []opsremote.Container{
		{
			Name:         "sre-lab-f035-client-l4",
			State:        "running",
			RestartCount: 2,
			ExitCode:     0,
			Image:        "nginx:latest",
			LogDriver:    "json-file",
			Labels:       map[string]string{"sre-lab": "35"},
		},
		{
			Name:         "sre-lab-f035-l4",
			State:        "exited",
			RestartCount: 5,
			ExitCode:     137,
			Image:        "haproxy:3.0",
			LogDriver:    "none",
			StateError:   "oom killed",
			Labels:       map[string]string{"sre-lab": "35"},
		},
		{
			Name:   "sre-lab-f036-client-l4",
			State:  "running",
			Image:  "nginx:latest",
			Labels: map[string]string{"sre-lab": "36"},
		},
		{
			Name:   "opslab-db",
			State:  "running",
			Image:  "postgres:16",
			Labels: map[string]string{"app": "db"},
		},
		{
			Name:  "unrelated",
			State: "running",
			Image: "busybox:1.36",
		},
	}
	return tools, target, containers
}

func TestContainers_FormatAllContainers_UnscopedKeepsWholeHostDetails(t *testing.T) {
	t.Parallel()

	tools := &opsTools{}
	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}
	containers := []opsremote.Container{
		{Name: "sre-lab-f035-client-l4", State: "running", RestartCount: 1, Image: "nginx:latest", LogDriver: "json-file"},
		{Name: "sre-lab-f036-client-l4", State: "exited", RestartCount: 4, ExitCode: 137, Image: "haproxy:3.0", LogDriver: "none"},
	}
	units := []string{"nginx.service"}

	got := tools.formatAllContainers(target, containers, units, "")
	want := formatContainers(target, containers, containers, units, "")
	if got != want {
		t.Fatalf("unscoped all=true output changed:\ngot:\n%s\nwant:\n%s", got, want)
	}
	for _, name := range []string{"sre-lab-f035-client-l4", "sre-lab-f036-client-l4"} {
		if !strings.Contains(got, "容器 "+name+"：") {
			t.Errorf("unscoped all=true output = %q, want complete row for %s", got, name)
		}
	}

	filtered := tools.formatAllContainers(target, containers, units, "f036")
	wantFiltered := formatContainers(target, containers, filterContainers(containers, "f036"), units, "f036")
	if filtered != wantFiltered {
		t.Fatalf("unscoped filtered all=true output changed:\ngot:\n%s\nwant:\n%s", filtered, wantFiltered)
	}
	if strings.Contains(filtered, "容器 sre-lab-f035-client-l4：") {
		t.Errorf("unscoped filtered output = %q, want the non-matching container left out", filtered)
	}
}

func TestContainers_FormatAllContainers_ScopedPartitionsTargetAndOtherContainers(t *testing.T) {
	t.Parallel()

	tools, target, containers := scopedAllContainersFixture()
	units := []string{"nginx.service"}

	got := tools.formatAllContainers(target, containers, units, "")
	for _, want := range []string{
		"整机共 5 个；告警目标范围（incident=INC-F035，目标=sre-lab-f035-client-l4, sre-lab-f035-l4）共 2 个（可作目标证据），整机其他容器 3 个（仅主机元数据，不可作为目标/日志/证据来源）。",
		"[告警目标范围（incident=INC-F035，目标=sre-lab-f035-client-l4, sre-lab-f035-l4） · 可作目标证据]（共 2 个）",
		"[整机其他容器 · 仅主机元数据 · 不可作为目标/日志/证据来源]（共 3 个）",
		"容器 sre-lab-f035-client-l4：状态=running 重启=2 次 退出码=0 镜像=nginx:latest 日志驱动=json-file",
		"容器 sre-lab-f035-l4：状态=exited 重启=5 次 退出码=137 镜像=haproxy:3.0 日志驱动=none（日志不可读）  【异常：反复重启】",
		"状态错误：oom killed",
		"日志采集提醒：以下容器日志驱动=none，docker logs 不可读（LogPath 为空）：sre-lab-f035-l4",
		"非目标容器的名称不展开",
		"按名称子串传 filter 查看其元数据",
		"标签摘要：",
		"sre-lab=36×1",
		"app=db×1",
		"1 个容器无标签",
		"失败的 systemd 单元：",
		"nginx.service",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("scoped all=true output = %q, want it to contain %q", got, want)
		}
	}
	for _, name := range []string{"sre-lab-f036-client-l4", "opslab-db", "unrelated"} {
		if strings.Contains(got, name) {
			t.Errorf("scoped all=true output leaked non-target container name %q:\n%s", name, got)
		}
	}
	targetHeader := strings.Index(got, "[告警目标范围")
	otherHeader := strings.Index(got, "[整机其他容器")
	if targetHeader < 0 || otherHeader < 0 || targetHeader >= otherHeader {
		t.Errorf("scoped all=true output did not partition target before other containers:\n%s", got)
	}
}

func TestContainers_FormatAllContainers_FilteredNonTargetIsMetadataOnly(t *testing.T) {
	t.Parallel()

	tools, target, containers := scopedAllContainersFixture()

	got := tools.formatAllContainers(target, containers, nil, "f036")
	for _, want := range []string{
		"整机共 5 个；告警目标范围（incident=INC-F035，目标=sre-lab-f035-client-l4, sre-lab-f035-l4）共 2 个（可作目标证据，filter 命中 0 个），整机其他容器 3 个（仅主机元数据，不可作为目标/日志/证据来源，filter 命中 1 个）。",
		"[告警目标范围（incident=INC-F035，目标=sre-lab-f035-client-l4, sre-lab-f035-l4） · 可作目标证据]（命中 0 个 / 共 2 个）",
		`名字里包含 "f036" 的目标范围容器 0 个（目标范围共 2 个）。`,
		"[整机其他容器 · 仅主机元数据 · 不可作为目标/日志/证据来源]（命中 1 个 / 共 3 个）",
		"以下仅用于端口占用等主机定位，不可作为目标/日志/证据来源（匹配 1 个）：",
		"  [非目标·不可作为目标/日志/证据来源] 容器 sre-lab-f036-client-l4：状态=running 重启=0 次 退出码=0 镜像=nginx:latest",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("filtered scoped output = %q, want it to contain %q", got, want)
		}
	}
	for _, name := range []string{"sre-lab-f035-client-l4：", "sre-lab-f035-l4：", "opslab-db", "unrelated"} {
		if strings.Contains(got, name) {
			t.Errorf("filtered scoped output = %q, want container %q left out", got, name)
		}
	}
}

func TestContainers_FormatAllContainers_FlowScopeOnlyPartitionsLabelledContainers(t *testing.T) {
	t.Parallel()

	tools := &opsTools{flowID: 42}
	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}
	containers := []opsremote.Container{
		{Name: "acme-opsagi-terminal-42", State: "running", Image: "opsagi:latest"},
		{Name: "sre-lab-f001-l3", State: "running", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "42"}},
		{Name: "sre-lab-f002-l4", State: "running", Image: "haproxy:3.0", Labels: map[string]string{"sre-lab": "43"}},
		{Name: "opslab-db", State: "running", Image: "postgres:16"},
	}

	got := tools.formatAllContainers(target, containers, nil, "")
	for _, want := range []string{
		"本 flow（flow_id=42）共 2 个（可作目标证据）",
		"[本 flow（flow_id=42） · 可作目标证据]（共 2 个）",
		"容器 acme-opsagi-terminal-42：状态=running 重启=0 次 退出码=0 镜像=opsagi:latest",
		"容器 sre-lab-f001-l3：状态=running 重启=0 次 退出码=0 镜像=nginx:latest",
		"整机其他容器 2 个（仅主机元数据，不可作为目标/日志/证据来源）",
		"sre-lab=43×1",
		"1 个容器无标签",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("flow-scoped all=true output = %q, want it to contain %q", got, want)
		}
	}
	for _, name := range []string{"sre-lab-f002-l4", "opslab-db"} {
		if strings.Contains(got, name) {
			t.Errorf("flow-scoped all=true output leaked non-target container %q:\n%s", name, got)
		}
	}
}

func TestContainers_FormatAllContainers_FlowWithoutLabelsFallsBackToWholeHost(t *testing.T) {
	t.Parallel()

	tools := &opsTools{flowID: 42}
	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}
	containers := []opsremote.Container{
		{Name: "sre-lab-f001-l3", State: "running", Image: "nginx:latest"},
		{Name: "opslab-db", State: "running", Image: "postgres:16"},
	}

	got := tools.formatAllContainers(target, containers, nil, "")
	for _, want := range []string{
		"回退到整机容器清单（2 个）",
		"容器 sre-lab-f001-l3：状态=running",
		"容器 opslab-db：状态=running",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("flow without labels all=true output = %q, want it to contain %q", got, want)
		}
	}
}

func TestContainers_DefaultView_FlowWithoutLabelsFallsBackToWholeHost(t *testing.T) {
	t.Parallel()

	tools := &opsTools{flowID: 42}
	containers := []opsremote.Container{
		{Name: "sre-lab-f001-l3", State: "running"},
		{Name: "opslab-db", State: "running"},
	}

	view, note := tools.containerDefaultView(containers)
	if len(view) != len(containers) {
		t.Fatalf("view = %+v, want whole-host fallback with %d containers", view, len(containers))
	}
	if !strings.Contains(note, "回退到整机视图（2 个）") {
		t.Fatalf("scope note = %q, want whole-host fallback note", note)
	}

	labelled := append(containers, opsremote.Container{Name: "opslab-api", Labels: map[string]string{"sre-lab": "42"}})
	view, note = tools.containerDefaultView(labelled)
	if len(view) != 1 || view[0].Name != "opslab-api" {
		t.Fatalf("labelled view = %+v, want only the flow-labelled container", view)
	}
	if !strings.Contains(note, "默认按 flow 标签隔离") {
		t.Fatalf("scope note = %q, want flow isolation note", note)
	}
}

func TestContainers_FormatAllContainers_MissingTargetDoesNotSubstituteOtherContainers(t *testing.T) {
	t.Parallel()

	tools := &opsTools{
		flowID:      35,
		targetScope: TargetScope{IncidentID: "INC-F035", Containers: []string{"missing-target"}},
	}
	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}
	containers := []opsremote.Container{
		{Name: "sre-lab-f036-client-l4", State: "running", Image: "nginx:latest", Labels: map[string]string{"sre-lab": "36"}},
		{Name: "opslab-db", State: "running", Image: "postgres:16"},
	}

	got := tools.formatAllContainers(target, containers, nil, "")
	for _, want := range []string{
		"整机共 2 个",
		"共 0 个（可作目标证据）",
		"没有命中本作用域的容器；不得用其他容器代替目标",
		"整机其他容器 2 个（仅主机元数据，不可作为目标/日志/证据来源）",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing-target all=true output = %q, want it to contain %q", got, want)
		}
	}
	for _, name := range []string{"sre-lab-f036-client-l4", "opslab-db"} {
		if strings.Contains(got, name) {
			t.Errorf("missing-target all=true output leaked container %q:\n%s", name, got)
		}
	}
}

func TestContainers_FormatAllContainers_HostLevelScopeKeepsHostContext(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targetScope: TargetScope{IncidentID: "INC-HOST"}}
	target := opsremote.Target{ID: "lab", Host: "127.0.0.1", Port: 2222}
	containers := []opsremote.Container{
		{Name: "opslab-db", State: "running", Image: "postgres:16"},
		{Name: "opslab-app", State: "running", Image: "nginx:latest"},
	}

	got := tools.formatAllContainers(target, containers, nil, "")
	for _, want := range []string{
		"视图：主机级 incident（incident=INC-HOST）无容器目标",
		"以下容器均不可作为目标证据",
		"整机共 2 个",
		"容器 opslab-db：状态=running 重启=0 次 退出码=0 镜像=postgres:16",
		"容器 opslab-app：状态=running 重启=0 次 退出码=0 镜像=nginx:latest",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("host-level all=true output = %q, want it to contain %q", got, want)
		}
	}
}

func TestRegistry_SandboxDescriptionStatesTheDeploymentSwitches(t *testing.T) {
	t.Parallel()

	off := sandboxCapabilityDefinition(registryDefinitions[OpsSandboxToolName], false, false)
	for _, want := range []string{"OPSAGI_SANDBOX_NETWORK=false", "OPSAGI_SANDBOX_PULL=false", "不要请求 mode=workshop", "只能使用目标机已有的镜像"} {
		if !strings.Contains(off.Description, want) {
			t.Errorf("sandbox description does not state %q:\n%s", want, off.Description)
		}
	}

	on := sandboxCapabilityDefinition(registryDefinitions[OpsSandboxToolName], true, true)
	for _, want := range []string{"OPSAGI_SANDBOX_NETWORK=true", "OPSAGI_SANDBOX_PULL=true", "可直接使用"} {
		if !strings.Contains(on.Description, want) {
			t.Errorf("sandbox description does not state %q:\n%s", want, on.Description)
		}
	}
}

func TestOpsTools_HandleApply_RefusesAnUnknownActionBeforeItDials(t *testing.T) {
	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}

	_, err := tools.WithWrites(true).HandleApply(t.Context(), OpsApplyToolName, []byte(`{"action":"rm_rf"}`))

	if err == nil {
		t.Fatal("an action outside the catalogue was accepted")
	}
	for _, id := range opsremote.ActionIDs() {
		if !strings.Contains(err.Error(), id) {
			t.Errorf("error = %q, want it to name %s as available", err, id)
		}
	}
}

func TestOpsTools_HandleApply_RefusesAnArgumentCarryingAShellBeforeItDials(t *testing.T) {
	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}

	_, err := tools.WithWrites(true).HandleApply(t.Context(), OpsApplyToolName, []byte(`{"action":"container_restart","container":"api; reboot"}`))

	if err == nil {
		t.Fatal("a container name carrying a shell was accepted")
	}
	if !strings.Contains(err.Error(), "非法") {
		t.Errorf("error = %q, want the argument refusal", err)
	}
}

func TestOpsTools_HandleApply_AnswersAnEmptyActionWithTheCatalogue(t *testing.T) {
	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}

	_, err := tools.WithWrites(true).HandleApply(t.Context(), OpsApplyToolName, []byte(`{}`))

	if err == nil {
		t.Fatal("a call with no action was accepted")
	}
	for _, id := range opsremote.ActionIDs() {
		if !strings.Contains(err.Error(), id) {
			t.Errorf("error = %q, want it to name %s", err, id)
		}
	}
}

func TestRegistry_OpsApplyDescriptionNamesEveryCatalogueAction(t *testing.T) {
	definition, ok := registryDefinitions[OpsApplyToolName]
	if !ok {
		t.Fatal("ops_apply has no definition")
	}

	for _, id := range opsremote.ActionIDs() {
		if !strings.Contains(definition.Description, id) {
			t.Errorf("the description does not name %s, so the model cannot choose it", id)
		}
	}
}

func TestOpsTools_HandleApply_RefusesWhenTheFlowHasNoEnforcingLease(t *testing.T) {
	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}

	_, err := tools.HandleApply(t.Context(), OpsApplyToolName, []byte(`{"action":"container_restart","container":"api-1"}`))

	if err == nil {
		t.Fatal("a repair was accepted without a lease to judge it")
	}
	if !strings.Contains(err.Error(), "enforce") {
		t.Errorf("error = %q, want it to name the mode a write needs", err)
	}
}

func TestOpsTools_WithWrites_IsTheSwitchTheHandlerObeys(t *testing.T) {
	tools := (&opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}).WithWrites(true)

	// An unknown action is refused by the catalogue, which is what proves the
	// call got past the mode check without needing a host to dial.
	_, err := tools.HandleApply(t.Context(), OpsApplyToolName, []byte(`{"target":"lab","action":"rm_rf"}`))

	if err == nil {
		t.Fatal("an action outside the catalogue was accepted")
	}
	if strings.Contains(err.Error(), "enforce") {
		t.Errorf("error = %q, want the mode check to have passed", err)
	}
	if !strings.Contains(err.Error(), "rm_rf") {
		t.Errorf("error = %q, want the catalogue refusal", err)
	}
}

func TestExecResultCache_KeepsAProbeOnlyWithinItsTTL(t *testing.T) {
	cache := newExecResultCache()
	key := "lab\x00pg_stat_activity shop"

	cache.put(key, "the same row")

	got, ok := cache.get(key)
	if !ok || got != "the same row" {
		t.Fatalf("get = %q, %v; want the stored probe", got, ok)
	}

	cache.mx.Lock()
	entry := cache.entries[key]
	entry.at = time.Now().Add(-opsExecCacheTTL - time.Second)
	cache.entries[key] = entry
	cache.mx.Unlock()

	if _, ok := cache.get(key); ok {
		t.Fatal("a probe older than the TTL was served")
	}
}

func TestExecResultCache_RefusesMoreDBProbesThanTheBudget(t *testing.T) {
	cache := newExecResultCache()

	for i := 0; i < dbProbeBudget; i++ {
		if !cache.takeDBProbe() {
			t.Fatalf("probe %d of %d was refused", i+1, dbProbeBudget)
		}
	}
	if cache.takeDBProbe() {
		t.Fatalf("probe %d was accepted past the budget", dbProbeBudget+1)
	}
}

func TestIsCacheableExecCommand_CachesOnlyTheExpensiveDatabaseProbes(t *testing.T) {
	for _, command := range []string{
		"pg_stat_activity", "pg_stat_statements", "pg_locks", "pg_lock_wait_summary", "pg_explain",
	} {
		if !isCacheableExecCommand(command) {
			t.Errorf("%s is not cached", command)
		}
	}
	for _, command := range []string{"listen_ports", "disk_usage", "unit_status", "docker_ps", ""} {
		if isCacheableExecCommand(command) {
			t.Errorf("%s must not be cached", command)
		}
	}
}

func TestExecResultCache_DropsAnEntryWhenTheCacheIsFull(t *testing.T) {
	cache := newExecResultCache()
	for i := 0; i < opsExecCacheMax; i++ {
		cache.put(fmt.Sprintf("key-%d", i), "value")
	}

	cache.put("new", "value")

	if got := len(cache.entries); got != opsExecCacheMax {
		t.Fatalf("cache holds %d entries, want %d", got, opsExecCacheMax)
	}
}

func TestFormatSystem_ShowsPerCoreUsageSoASingleHotCoreCannotHide(t *testing.T) {
	output := formatSystem(
		opsremote.Target{ID: "lab", Host: "192.0.2.10", Port: 22},
		opsremote.SystemSnapshot{CPUCores: 2, CPUUsage: 51, CPUPerCore: []float64{2, 100}},
	)

	if !strings.Contains(output, "CPU 每核使用率") || !strings.Contains(output, "cpu1 100%") {
		t.Fatalf("system output hides the hot core: %s", output)
	}
}

func TestOpsTools_CheckContainerTarget_ServiceAndLabelScopesUseTheHostListing(t *testing.T) {
	t.Parallel()

	containers := []opsremote.Container{
		{Name: "orders-api-1", Labels: map[string]string{"app": "orders"}},
		{Name: "payments-api-1", Labels: map[string]string{"app": "payments"}},
	}

	serviceScope := &opsTools{targetScope: TargetScope{Service: "orders"}}
	if err := serviceScope.checkContainerTarget("orders-api-1", nil); err != nil {
		t.Fatalf("the pre-dial check must defer a service-scoped lookup: %v", err)
	}
	if err := serviceScope.checkContainerTarget("orders-api-1", containers); err != nil {
		t.Fatalf("a container with the service label was rejected: %v", err)
	}
	if err := serviceScope.checkContainerTarget("payments-api-1", containers); err == nil {
		t.Fatal("a container outside the service scope was accepted")
	}
	if err := serviceScope.checkContainerTarget("orders-api-1", []opsremote.Container{}); err == nil {
		t.Fatal("an empty host listing must be a real no-match, not a deferred lookup")
	}

	labelScope := &opsTools{targetScope: TargetScope{Labels: map[string]string{"app": "payments"}}}
	if err := labelScope.checkContainerTarget("payments-api-1", containers); err != nil {
		t.Fatalf("a container with the scoped label was rejected: %v", err)
	}
	if err := labelScope.checkContainerTarget("orders-api-1", containers); err == nil {
		t.Fatal("a container without the scoped label was accepted")
	}

	containerScope := &opsTools{targetScope: TargetScope{Containers: []string{"orders-api"}}}
	if err := containerScope.checkContainerTarget("orders-api-1", nil); err != nil {
		t.Fatalf("a dash-boundary container ref was rejected before dialing: %v", err)
	}
	if err := containerScope.checkContainerTarget("orders", nil); err == nil {
		t.Fatal("a container outside the named scope was accepted before dialing")
	}

	var legacy opsTools
	if err := legacy.checkContainerTarget("anything", nil); err != nil {
		t.Fatalf("a flow without a target scope must keep its legacy behaviour: %v", err)
	}
}

func TestOpsTools_FlowSibling_IsAllowedForReadOnlyEvidenceOnly(t *testing.T) {
	t.Parallel()

	containers := []opsremote.Container{
		{Name: "sre-lab-f095-api", Labels: map[string]string{"sre-lab": "95"}},
		{Name: "opsagi-exporter", Labels: map[string]string{"opsagi.flow_id": "95"}},
		{Name: "sre-lab-f002-scraper", Labels: map[string]string{"sre-lab": "95"}},
		{Name: "sre-lab-f096-exporter", Labels: map[string]string{"sre-lab": "96"}},
		{Name: "unlabelled-exporter"},
	}
	scoped := &opsTools{
		flowID:      95,
		targetScope: TargetScope{Containers: []string{"sre-lab-f095-api"}},
	}

	if err := scoped.checkContainerTarget("opsagi-exporter", nil); err != nil {
		t.Fatalf("the pre-dial check must defer flow-label resolution: %v", err)
	}
	for _, name := range []string{"sre-lab-f095-api", "opsagi-exporter", "sre-lab-f002-scraper"} {
		if err := scoped.checkContainerTarget(name, containers); err != nil {
			t.Errorf("flow sibling %q was rejected by the read-only gate: %v", name, err)
		}
		if !scoped.sourceAllowed(name, containers) {
			t.Errorf("flow sibling %q was rejected as a log source", name)
		}
	}
	for _, name := range []string{"sre-lab-f096-exporter", "unlabelled-exporter"} {
		if err := scoped.checkContainerTarget(name, containers); err == nil {
			t.Errorf("container %q outside the flow was accepted by the read-only gate", name)
		}
		if scoped.sourceAllowed(name, containers) {
			t.Errorf("container %q outside the flow was accepted as a log source", name)
		}
	}

	withoutFlow := &opsTools{targetScope: TargetScope{Containers: []string{"sre-lab-f095-api"}}}
	if err := withoutFlow.checkContainerTarget("opsagi-exporter", containers); err == nil {
		t.Fatal("a flow label allowed a sibling when flowID was zero")
	}
	if withoutFlow.sourceAllowed("opsagi-exporter", containers) {
		t.Fatal("a flow label allowed a log source when flowID was zero")
	}
}

func TestOpsTools_ValidateContainerRestartTarget_ScopeHostAndLegacyFlow(t *testing.T) {
	t.Parallel()

	containers := []opsremote.Container{
		{Name: "orders-api-1", Labels: map[string]string{"app": "orders", "sre-lab": "42"}},
		{Name: "payments-api-1", Labels: map[string]string{"app": "payments", "sre-lab": "41"}},
		{Name: "orders-exporter", Labels: map[string]string{"sre-lab": "42"}},
		{Name: "other-api-1"},
	}

	if err := validateContainerRestartTarget(TargetScope{}, 0, "anything", nil); err != nil {
		t.Fatalf("the legacy unit-test path must stay compatible: %v", err)
	}
	if err := validateContainerRestartTarget(TargetScope{IncidentID: "INC-1"}, 0, "orders-api-1", containers); err == nil {
		t.Fatal("a host-level incident must not authorise a container restart")
	}
	if err := validateContainerRestartTarget(TargetScope{Containers: []string{"orders-api"}}, 0, "orders-api-1", nil); err != nil {
		t.Fatalf("an explicit container ref must match on a dash boundary: %v", err)
	}
	if err := validateContainerRestartTarget(TargetScope{Containers: []string{"orders-api"}}, 0, "payments-api-1", nil); err == nil {
		t.Fatal("a container outside the named scope was authorised")
	}
	if err := validateContainerRestartTarget(TargetScope{Service: "orders"}, 0, "orders-api-1", containers); err != nil {
		t.Fatalf("a service-scoped container was rejected: %v", err)
	}
	if err := validateContainerRestartTarget(TargetScope{Service: "orders"}, 0, "payments-api-1", containers); err == nil {
		t.Fatal("another service's container was authorised")
	}
	if err := validateContainerRestartTarget(TargetScope{Labels: map[string]string{"app": "payments"}}, 0, "payments-api-1", containers); err != nil {
		t.Fatalf("a label-scoped container was rejected: %v", err)
	}
	if err := validateContainerRestartTarget(TargetScope{}, 42, "orders-api-1", containers); err != nil {
		t.Fatalf("a legacy flow's labelled container was rejected: %v", err)
	}
	if err := validateContainerRestartTarget(TargetScope{}, 42, "payments-api-1", containers); err == nil {
		t.Fatal("another flow's container was authorised")
	}
	if err := validateContainerRestartTarget(TargetScope{Containers: []string{"orders-api"}}, 42, "orders-exporter", containers); err == nil {
		t.Fatal("a flow sibling was authorised for container restart")
	}
}

func TestOpsTools_ScopeRejectionsAreRefusalsNotToolFailures(t *testing.T) {
	t.Parallel()

	containers := []opsremote.Container{
		{Name: "orders-api-1", Labels: map[string]string{"app": "orders", "sre-lab": "42"}},
		{Name: "payments-api-1", Labels: map[string]string{"app": "payments", "sre-lab": "41"}},
		{Name: "other-api-1"},
	}
	scoped := &opsTools{
		flowID:      42,
		targetScope: TargetScope{IncidentID: "INC-F042", Containers: []string{"orders-api-1"}},
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "read target outside scope", err: scoped.checkContainerTarget("other-api-1", containers)},
		{name: "explicit target outside scope", err: (&opsTools{targetScope: TargetScope{Containers: []string{"orders-api-1"}}}).checkContainerTarget("payments-api-1", nil)},
		{name: "host-level restart", err: validateContainerRestartTarget(TargetScope{IncidentID: "INC-1"}, 0, "orders-api-1", containers)},
		{name: "restart outside target scope", err: validateContainerRestartTarget(TargetScope{Containers: []string{"orders-api-1"}}, 0, "other-api-1", containers)},
		{name: "restart outside flow", err: validateContainerRestartTarget(TargetScope{}, 42, "other-api-1", containers)},
	} {
		if _, refused := refusalText(tc.err); !refused {
			t.Errorf("%s: err = %v, want a Refusal so the executor does not retry it as malformed arguments", tc.name, tc.err)
		}
	}
}

func TestOpsTools_HandleExec_DBProbeBudgetIsARefusalNotAToolFailure(t *testing.T) {
	t.Parallel()

	cache := newExecResultCache()
	cache.dbCalls = dbProbeBudget
	tools := &opsTools{execCache: cache}

	_, err := tools.HandleExec(t.Context(), OpsExecToolName, []byte(`{"command":"pg_locks","container":"orders-api-1","database":"orders"}`))
	if _, refused := refusalText(err); !refused {
		t.Fatalf("error = %v, want a Refusal once the database probe budget is exhausted", err)
	}
}

func TestOpsTools_FilterFingerprintContainers_ScopesByTargetOrFlow(t *testing.T) {
	t.Parallel()

	all := []opsremote.Container{
		{Name: "orders-api-1", Labels: map[string]string{"sre-lab": "42"}},
		{Name: "payments-api-1", Labels: map[string]string{"sre-lab": "41"}},
		{Name: "unlabelled", Labels: map[string]string{"opsagi.incident_id": "INC-9"}},
	}

	scoped := filterFingerprintContainers(all, TargetScope{Containers: []string{"orders-api"}, IncidentID: "INC-1"}, 42)
	if len(scoped) != 1 || scoped[0].Name != "orders-api-1" {
		t.Fatalf("target-scoped fingerprint containers = %+v, want only orders-api-1", scoped)
	}

	flowScoped := filterFingerprintContainers(all, TargetScope{}, 42)
	if len(flowScoped) != 1 || flowScoped[0].Name != "orders-api-1" {
		t.Fatalf("flow-scoped fingerprint containers = %+v, want only the flow's container", flowScoped)
	}

	incidentScoped := filterFingerprintContainers(all, TargetScope{IncidentID: "INC-9"}, 0)
	if len(incidentScoped) != 1 || incidentScoped[0].Name != "unlabelled" {
		t.Fatalf("incident-scoped fingerprint containers = %+v, want only the incident's container", incidentScoped)
	}

	wholeHost := filterFingerprintContainers(all, TargetScope{}, 0)
	if len(wholeHost) != len(all) {
		t.Fatalf("unscoped fingerprint containers = %+v, want the whole host", wholeHost)
	}
}

func TestOpsTools_HandleExec_ArgumentMistakesAreRefusalsNotToolFailures(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "unknown command", args: `{"command":"run_rm_rf"}`},
		{name: "shell in argument", args: `{"command":"unit_status","unit":"sshd; id"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := tools.HandleExec(t.Context(), OpsExecToolName, []byte(tc.args))
			if _, refused := refusalText(err); !refused {
				t.Fatalf("error = %v, want a correctable refusal", err)
			}
		})
	}
}

func TestOpsTools_HandleExec_FileReadPointsContainerConfigsToPGSettings(t *testing.T) {
	t.Parallel()

	tools := &opsTools{targets: map[string]opsremote.Target{"lab": {ID: "lab", Host: "192.0.2.10"}}}
	_, err := tools.HandleExec(t.Context(), OpsExecToolName, []byte(`{"command":"file_read","path":"/var/lib/postgresql/18/docker/postgresql.auto.conf"}`))
	reason, refused := refusalText(err)
	if !refused {
		t.Fatalf("error = %v, want a correctable refusal", err)
	}
	for _, want := range []string{"只允许", "pg_settings"} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal = %q, want %q", reason, want)
		}
	}
}
