package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"opsagi/pkg/opsremote"
)

func TestTargetScope_ParseAlertContext_AcceptsNamesAndObjects(t *testing.T) {
	t.Parallel()

	ctx, err := ParseAlertContext(json.RawMessage(`{
		"target_refs": ["orders-api", {"kind": "container", "name": "orders-db"}],
		"service": "orders",
		"namespace": "shop",
		"labels": {"app": "orders"},
		"incident_id": "inc-42"
	}`))
	if err != nil {
		t.Fatalf("parse alert context: %v", err)
	}
	scope := ctx.Scope()
	if len(scope.Containers) != 2 || scope.Containers[0] != "orders-api" || scope.Containers[1] != "orders-db" {
		t.Fatalf("containers = %+v, want the string and object refs", scope.Containers)
	}
	if scope.IncidentID != "inc-42" || scope.Service != "orders" {
		t.Fatalf("scope = %+v, want incident and service carried", scope)
	}
}

func TestTargetScope_Matches_UsesContainerLabelsBeforeNames(t *testing.T) {
	t.Parallel()

	scope := TargetScope{
		Containers: []string{"orders-api"},
		Labels:     map[string]string{"opsagi.incident_id": "inc-42"},
		IncidentID: "inc-42",
	}
	labelled := opsremote.Container{Name: "sre-lab-f044", Labels: map[string]string{"opsagi.incident_id": "inc-42"}}
	named := opsremote.Container{Name: "orders-api-1"}
	other := opsremote.Container{Name: "sre-lab-f041", Labels: map[string]string{"opsagi.incident_id": "inc-41"}}

	if !scope.Matches(labelled) {
		t.Error("a container carrying the incident label must be in scope")
	}
	if !scope.Matches(named) {
		t.Error("a container matching target_refs must be in scope")
	}
	if scope.Matches(other) {
		t.Error("another incident's container must not match")
	}
}

func TestTargetScope_FilterContainersByTargetScope_LeavesOtherLanesOut(t *testing.T) {
	t.Parallel()

	all := []opsremote.Container{
		{Name: "sre-lab-f044-orders", Labels: map[string]string{"opsagi.incident_id": "inc-44"}},
		{Name: "sre-lab-f041-payments", Labels: map[string]string{"opsagi.incident_id": "inc-41"}},
		{Name: "opslab-db"},
	}
	scope := TargetScope{Containers: []string{"sre-lab-f044-orders"}, IncidentID: "inc-44"}

	scoped := filterContainersByTargetScope(all, scope)
	if len(scoped) != 1 || scoped[0].Name != "sre-lab-f044-orders" {
		t.Fatalf("scoped = %+v, want only the incident target", scoped)
	}
}

func TestTargetScope_HostLevelIncidentHasNoContainerBinding(t *testing.T) {
	t.Parallel()

	host := TargetScope{IncidentID: "INC-1", IncidentWindow: "last 30 minutes", Namespace: "sre-lab"}
	if !host.IsHostLevel() {
		t.Fatal("an incident with only metadata must be treated as host-level")
	}
	if host.HasContainerTargets() {
		t.Fatal("a host-level incident must not claim container targets")
	}

	service := TargetScope{IncidentID: "INC-2", Service: "payments"}
	if service.IsHostLevel() || !service.HasContainerTargets() {
		t.Fatal("a service-scoped incident is still container-level scope")
	}

	container := TargetScope{IncidentID: "INC-3", Containers: []string{"payments-api"}}
	if container.IsHostLevel() || !container.HasContainerTargets() {
		t.Fatal("a container-scoped incident is not host-level")
	}

	var empty TargetScope
	if empty.IsHostLevel() {
		t.Fatal("an unbound flow is not a host-level incident")
	}
}

func TestTargetScope_ParseAlertContext_AcceptsIDRefAndTargetObjects(t *testing.T) {
	t.Parallel()

	ctx, err := ParseAlertContext(json.RawMessage(`{
		"target_refs": [
			{"kind": "container", "id": "orders-api"},
			{"ref": "orders-db"},
			{"target": "orders-worker"},
			{"target_ref": {"name": "orders-cache"}},
			{"name": 12345}
		]
	}`))
	if err != nil {
		t.Fatalf("parse alert context: %v", err)
	}

	want := []string{"orders-api", "orders-db", "orders-worker", "orders-cache", "12345"}
	if len(ctx.TargetRefs) != len(want) {
		t.Fatalf("target refs = %+v, want %+v", ctx.TargetRefs, want)
	}
	for index := range want {
		if ctx.TargetRefs[index] != want[index] {
			t.Errorf("target refs[%d] = %q, want %q", index, ctx.TargetRefs[index], want[index])
		}
	}
}

func TestTargetScope_ParseAlertContext_RejectsMalformedTargetRefs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "object without a name", raw: `{"target_refs":[{"kind":"container"}]}`, want: "no usable container name"},
		{name: "object with an empty name", raw: `{"target_refs":[{"kind":"container","name":"  "}]}`, want: "no usable container name"},
		{name: "scalar that is not a string", raw: `{"target_refs":[123]}`, want: "neither a name nor an object"},
		{name: "target refs that are not an array", raw: `{"target_refs":"orders-api"}`, want: "must be an array"},
		{name: "non-empty refs that resolve to nothing", raw: `{"target_refs":[""]}`, want: "none names a container"},
		{name: "malformed refs cannot fall back to an incident id", raw: `{"target_refs":[{"name":""}],"incident_id":"INC-1"}`, want: "no usable container name"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseAlertContext(json.RawMessage(tc.raw))
			if err == nil {
				t.Fatalf("alert context %s was accepted", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestTargetScope_ParseAlertContext_AllowsExplicitEmptyRefs(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{`{}`, `{"target_refs":[]}`, `{"target_refs":[],"incident_id":"INC-1"}`} {
		if _, err := ParseAlertContext(json.RawMessage(raw)); err != nil {
			t.Errorf("explicit no-binding context %s was rejected: %v", raw, err)
		}
	}
}

func TestTargetScope_HasContainer_RequiresExactOrDashBoundary(t *testing.T) {
	t.Parallel()

	scope := TargetScope{Containers: []string{"orders-api", "billing"}}
	cases := []struct {
		name string
		want bool
	}{
		{name: "orders-api", want: true},
		{name: "orders-api-1", want: true},
		{name: "prod-orders-api", want: true},
		{name: "billing-service", want: true},
		{name: "orders", want: false},
		{name: "orders-api2", want: false},
		{name: "capital-orders", want: false},
	}
	for _, tc := range cases {
		if got := scope.HasContainer(tc.name); got != tc.want {
			t.Errorf("HasContainer(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}

	short := TargetScope{Containers: []string{"api"}}
	if short.HasContainer("capital-service") {
		t.Fatal("a short ref must not match a bare substring")
	}
}

func TestTargetScope_Matches_ServiceUsesLabelOrDashBoundary(t *testing.T) {
	t.Parallel()

	scope := TargetScope{Service: "payments"}
	cases := []struct {
		name      string
		container opsremote.Container
		want      bool
	}{
		{name: "app label", container: opsremote.Container{Name: "other", Labels: map[string]string{"app": "payments"}}, want: true},
		{name: "service label", container: opsremote.Container{Name: "other", Labels: map[string]string{"service": "payments"}}, want: true},
		{name: "name prefix", container: opsremote.Container{Name: "payments-api"}, want: true},
		{name: "name suffix", container: opsremote.Container{Name: "prod-payments"}, want: true},
		{name: "bare substring", container: opsremote.Container{Name: "paymentsdb"}, want: false},
		{name: "unrelated", container: opsremote.Container{Name: "orders-api"}, want: false},
	}
	for _, tc := range cases {
		if got := scope.Matches(tc.container); got != tc.want {
			t.Errorf("%s: Matches(%+v) = %v, want %v", tc.name, tc.container, got, tc.want)
		}
	}
}
