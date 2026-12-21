package tools

import (
	"encoding/json"
	"fmt"
	"strings"

	"opsagi/pkg/opsremote"
)

// AlertContext is the structured part of an incident ticket. It is kept as
// JSON on the flow so a later replay can recover the target without asking the
// model to rediscover a host full of unrelated containers.
type AlertContext struct {
	TargetRefs     TargetRefs        `json:"target_refs,omitempty"`
	Service        string            `json:"service,omitempty"`
	Namespace      string            `json:"namespace,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	IncidentWindow string            `json:"incident_window,omitempty"`
	Severity       string            `json:"severity,omitempty"`
	IncidentID     string            `json:"incident_id,omitempty"`
}

// TargetRefs accepts either a list of names or a list of objects. Alert
// integrations send both shapes, and refusing one of them loses the only
// binding the flow has.
type TargetRefs []string

func (refs *TargetRefs) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*refs = nil
		return nil
	}

	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("target_refs must be an array: %w", err)
	}
	out := make([]string, 0, len(raw))
	for index, item := range raw {
		name, err := targetRefName(item)
		if err != nil {
			return fmt.Errorf("target_refs[%d]: %w", index, err)
		}
		if name != "" {
			out = append(out, name)
		}
	}
	*refs = out

	return nil
}

// targetRefNameFields are the object keys alert integrations use for the one
// container an incident is bound to. `id` is what Docker-style payloads send;
// `ref` and `target` are what hand-written tickets send. Missing all of them is
// an error, never an empty ref that silently widens the scope to the host.
var targetRefNameFields = []string{"container", "name", "id", "ref", "target_ref", "target"}

func targetRefName(raw json.RawMessage) (string, error) {
	var name string
	if err := json.Unmarshal(raw, &name); err == nil {
		return strings.TrimSpace(name), nil
	}

	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return "", fmt.Errorf("item is neither a name nor an object: %w", err)
	}
	for _, field := range targetRefNameFields {
		value, ok := object[field]
		if !ok {
			continue
		}
		if name := targetRefScalarName(value); name != "" {
			return name, nil
		}
	}

	return "", fmt.Errorf("object %s has no usable container name in fields name/container/id/ref/target_ref/target", strings.TrimSpace(string(raw)))
}

// targetRefScalarName accepts the string form and the number form of an id.
// A nested object is accepted too: some integrations send
// {"target": {"name": "..."}} rather than a flat field.
func targetRefScalarName(raw json.RawMessage) string {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return strings.TrimSpace(number.String())
	}
	var nested map[string]json.RawMessage
	if err := json.Unmarshal(raw, &nested); err == nil {
		for _, field := range targetRefNameFields {
			value, ok := nested[field]
			if !ok {
				continue
			}
			if name := targetRefScalarName(value); name != "" {
				return name
			}
		}
	}

	return ""
}

// TargetScope is the resolved set of objects the evidence tools may touch by
// default. An empty scope means the flow predates alert binding; that is not
// permission to treat the whole host as the target.
type TargetScope struct {
	Containers     []string
	Labels         map[string]string
	IncidentID     string
	Service        string
	Namespace      string
	IncidentWindow string
}

func ParseAlertContext(raw json.RawMessage) (AlertContext, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return AlertContext{}, nil
	}

	var wrapped string
	if err := json.Unmarshal(raw, &wrapped); err == nil {
		trimmed = strings.TrimSpace(wrapped)
		if trimmed == "" || trimmed == "null" || trimmed == "{}" {
			return AlertContext{}, nil
		}
	}

	var ctx AlertContext
	if err := json.Unmarshal([]byte(trimmed), &ctx); err != nil {
		return AlertContext{}, fmt.Errorf("alert_context is not a JSON object: %w", err)
	}

	// A non-empty target_refs that resolves to nothing must not be mistaken for
	// an unbound flow: IsHostLevel() would then expose every container on the
	// host as incident context. An explicitly empty array is a deliberate
	// "no binding" and stays valid.
	var shape struct {
		TargetRefs json.RawMessage `json:"target_refs"`
	}
	if err := json.Unmarshal([]byte(trimmed), &shape); err == nil && len(shape.TargetRefs) > 0 {
		var items []json.RawMessage
		if err := json.Unmarshal(shape.TargetRefs, &items); err != nil {
			return AlertContext{}, fmt.Errorf("alert_context target_refs must be an array: %w", err)
		}
		if len(items) > 0 && len(ctx.TargetRefs) == 0 && strings.TrimSpace(ctx.Service) == "" && len(ctx.Labels) == 0 {
			return AlertContext{}, fmt.Errorf("alert_context target_refs has %d entries but none names a container; refusing to degrade the incident to host-level scope", len(items))
		}
	}

	return ctx, nil
}

func (ac AlertContext) Scope() TargetScope {
	scope := TargetScope{
		Containers:     append([]string(nil), ac.TargetRefs...),
		Labels:         ac.Labels,
		IncidentID:     strings.TrimSpace(ac.IncidentID),
		Service:        strings.TrimSpace(ac.Service),
		Namespace:      strings.TrimSpace(ac.Namespace),
		IncidentWindow: strings.TrimSpace(ac.IncidentWindow),
	}
	if scope.IncidentID == "" && (len(scope.Containers) > 0 || len(scope.Labels) > 0) {
		scope.IncidentID = "incident:" + scope.primaryName()
	}

	return scope
}

func (ts TargetScope) primaryName() string {
	if len(ts.Containers) > 0 {
		return ts.Containers[0]
	}
	if ts.Service != "" {
		return ts.Service
	}

	return "unbound"
}

func (ts TargetScope) IsEmpty() bool {
	return len(ts.Containers) == 0 && len(ts.Labels) == 0 && ts.IncidentID == "" && ts.Service == ""
}

// HasContainerTargets reports whether the incident names a container-level
// target. A host-level incident carries an incident id and window but no
// container, service or label to match, so container tools must not turn its
// empty target list into a blanket denial of every container on the host.
func (ts TargetScope) HasContainerTargets() bool {
	return len(ts.Containers) > 0 || len(ts.Labels) > 0 || strings.TrimSpace(ts.Service) != ""
}

// IsHostLevel reports an incident that is bound to the host, not to a
// container. It is distinct from an empty scope, which means the flow predates
// alert binding.
func (ts TargetScope) IsHostLevel() bool {
	return !ts.IsEmpty() && !ts.HasContainerTargets()
}

func (ts TargetScope) HasContainer(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, ref := range ts.Containers {
		if containerRefMatches(ref, name) {
			return true
		}
	}

	return false
}

// containerRefMatches accepts the exact name, or one name extending the other
// on a '-' boundary (orders-api matches orders-api-1 and prod-orders-api).
// A bare substring is not a match: ref "api" must not claim "capital-service".
func containerRefMatches(ref, name string) bool {
	ref = strings.TrimSpace(ref)
	name = strings.TrimSpace(name)
	if ref == "" || name == "" {
		return false
	}
	if name == ref {
		return true
	}

	return strings.HasPrefix(name, ref+"-") || strings.HasSuffix(name, "-"+ref)
}

func (ts TargetScope) Matches(c opsremote.Container) bool {
	if len(ts.Labels) > 0 {
		matched := true
		for key, want := range ts.Labels {
			if c.Labels[key] != want {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}

	if ts.IncidentID != "" {
		if c.Labels["opsagi.incident_id"] == ts.IncidentID || c.Labels["opsagi.incident-id"] == ts.IncidentID {
			return true
		}
	}

	if len(ts.Containers) > 0 {
		for _, ref := range ts.Containers {
			if containerRefMatches(ref, c.Name) {
				return true
			}
		}
	}

	if ts.Service != "" {
		if c.Labels["app"] == ts.Service || c.Labels["service"] == ts.Service {
			return true
		}
		if containerRefMatches(ts.Service, c.Name) {
			return true
		}
	}

	return false
}

func (ts TargetScope) ContainerNames() []string {
	return append([]string(nil), ts.Containers...)
}
