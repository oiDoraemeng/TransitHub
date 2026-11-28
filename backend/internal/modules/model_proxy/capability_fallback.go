package model_proxy

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
)

// Unmatched traffic can reach enterprise only inside the same request's tool
// fallback: an ordinary member needed server tools, then mapping was attempted
// and could not finish. An ordinary transport failure never grants this right.
type nativeCapabilityGate struct {
	pending                             map[string]bool // mapped candidates, including paused/full members
	mapped                              map[string]bool
	ordinary                            map[string]bool
	ordinaryFirst                       bool
	ordinaryNeedsTool, mappingAttempted bool
	facts                               requestCapabilities
}

func newNativeCapabilityGate(routes []Route, facts requestCapabilities, model string) *nativeCapabilityGate {
	gate := &nativeCapabilityGate{pending: map[string]bool{}, mapped: map[string]bool{}, ordinary: map[string]bool{}, facts: facts}
	for _, route := range routes {
		gate.ordinaryFirst = gate.ordinaryFirst || nativeCapabilityBackup(route, model)
		if route.ModelMappingEnabled && strings.HasPrefix(routeTargetModel(route, model), "gpt-") {
			gate.pending[route.ID] = true
			gate.mapped[route.ID] = true
		} else if !nativeCapabilityBackup(route, model) {
			gate.ordinary[route.ID] = true
		}
	}
	return gate
}

func (g *nativeCapabilityGate) observe(routeID string, err error) bool {
	var missing *mappedToolUnavailableError
	capabilityMissing := errors.As(err, &missing)
	if g.mapped[routeID] && g.ordinaryNeedsTool {
		g.mappingAttempted = true
		delete(g.pending, routeID)
	} else if g.ordinary[routeID] && capabilityMissing && (g.facts.WebSearch || g.facts.CodeExecution) {
		g.ordinaryNeedsTool = true
	}
	return capabilityMissing
}

func (g *nativeCapabilityGate) ready() bool {
	return g.ordinaryNeedsTool && g.mappingAttempted && len(g.pending) == 0
}

type fallbackSelectionPolicy struct {
	configured, capabilityFailure, nativeCapabilityReady, ordinaryFirst bool
}

func mappedFallbackOnly(route Route, facts requestCapabilities, model string) bool {
	if route.RequestMatchMode != RequestMatchModeMatchOrFallback || nativeCapabilityBackup(route, model) {
		return false
	}
	effective, simulated := effectiveRequestCapabilities(route, facts, model)
	return !simulated && !effective.matches(route.RequestMatchCapabilities)
}

func nativeCapabilityBackup(route Route, model string) bool {
	return route.RequestMatchMode == RequestMatchModeMatchOrFallback && !strings.HasPrefix(routeTargetModel(route, model), "gpt-")
}

// With no keyword match, a failed ordinary member yields to an explicitly
// configured mapped backup before any other native backup. Each pool keeps the
// atomic scheduler's priority, capacity and health checks. Before a failure,
// fallback-only members cannot displace an eligible ordinary member of equal or
// higher priority. Groups with a native capability backup additionally enforce
// ordinary-first ordering, even when mapping matches a capability.
func (l *Limiter) acquireWithMappedFallback(ctx context.Context, routes []Route, requestID string, spec routeProbeSpec, facts requestCapabilities, keywordMatched, afterFailure bool, options ...fallbackSelectionPolicy) (*Lease, *Route, string, error) {
	policy := fallbackSelectionPolicy{}
	if len(options) > 0 {
		policy = options[0]
	}
	fallbackConfigured := policy.configured
	for _, route := range routes {
		fallbackConfigured = fallbackConfigured || route.RequestMatchMode == RequestMatchModeMatchOrFallback
	}
	if !fallbackConfigured {
		lease, route, err := l.AcquireBest(ctx, routes, requestID, spec)
		return lease, route, "priority", err
	}
	if spec.Path == compactPath {
		lease, route, err := l.AcquireBest(ctx, routes, requestID, spec)
		return lease, route, "priority", err
	}
	if keywordMatched && !policy.capabilityFailure {
		matched := make([]Route, 0, len(routes))
		for _, route := range routes {
			if route.KeywordMatchMode == KeywordMatchModeRequireMatch {
				matched = append(matched, route)
			}
		}
		if len(matched) > 0 {
			lease, route, err := l.AcquireBest(ctx, matched, requestID, spec)
			return lease, route, "keyword_match", err
		}
		if afterFailure {
			native := make([]Route, 0, len(routes))
			for _, route := range routes {
				if route.ModelMappingEnabled && strings.HasPrefix(routeTargetModel(route, spec.ModelID), "gpt-") {
					continue
				}
				native = append(native, route)
			}
			lease, route, err := l.AcquireBest(ctx, native, requestID, spec)
			return lease, route, "keyword_native_backup", err
		}
		lease, route, err := l.AcquireBest(ctx, routes, requestID, spec)
		return lease, route, "priority", err
	}
	// Mapping supplements ordinary members; capability matches and a higher
	// mapped priority must not preempt an eligible ordinary member.
	if policy.ordinaryFirst && !keywordMatched {
		var ordinary []Route
		for _, route := range routes {
			if !nativeCapabilityBackup(route, spec.ModelID) && !(route.ModelMappingEnabled && strings.HasPrefix(routeTargetModel(route, spec.ModelID), "gpt-")) {
				ordinary = append(ordinary, route)
			}
		}
		if len(ordinary) > 0 {
			lease, route, err := l.AcquireBest(ctx, ordinary, requestID, spec)
			if route != nil || err != nil && err != errRoutePaused && err != errModelPaused {
				return lease, route, "primary", err
			}
		}
	}
	var mapped, primary, backups []Route
	highestFallback := -1
	for _, route := range routes {
		if nativeCapabilityBackup(route, spec.ModelID) {
			continue
		}
		if route.RequestMatchMode == RequestMatchModeMatchOrFallback && requestPolicyAllows(route, facts, spec.ModelID) {
			mapped = append(mapped, route)
			if route.Priority > highestFallback {
				highestFallback = route.Priority
			}
		}
	}
	if len(mapped) == 0 {
		hasNativeBackup := false
		for _, route := range routes {
			hasNativeBackup = hasNativeBackup || nativeCapabilityBackup(route, spec.ModelID)
		}
		if !hasNativeBackup {
			lease, route, err := l.AcquireBest(ctx, routes, requestID, spec)
			return lease, route, "priority", err
		}
	}
	for _, route := range routes {
		if nativeCapabilityBackup(route, spec.ModelID) {
			if policy.nativeCapabilityReady {
				backups = append(backups, route)
			}
			continue
		}
		if route.RequestMatchMode == RequestMatchModeMatchOrFallback {
			if !afterFailure && !mappedFallbackOnly(route, facts, spec.ModelID) {
				primary = append(primary, route)
			}
			continue
		}
		if !afterFailure && route.Priority >= highestFallback {
			primary = append(primary, route)
		} else {
			backups = append(backups, route)
		}
	}
	pools := []struct {
		routes []Route
		stage  string
	}{{primary, "primary"}, {mapped, "mapped_fallback"}, {backups, "native_backup"}}
	var lastState error
	for _, pool := range pools {
		if len(pool.routes) == 0 {
			continue
		}
		lease, route, err := l.AcquireBest(ctx, pool.routes, requestID, spec)
		if err == errRoutePaused || err == errModelPaused {
			lastState = err
			continue
		}
		if err != nil || route != nil {
			return lease, route, pool.stage, err
		}
	}
	return nil, nil, "unavailable", lastState
}

func explicitCapabilityFailure(response *http.Response) error {
	if response != nil && responseHealth(response).capabilityUnsupported &&
		(response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnprocessableEntity || response.StatusCode >= 200 && response.StatusCode < 300) {
		return &mappedToolUnavailableError{"upstream explicitly does not support the requested capability"}
	}
	return nil
}

type memberSelectionDecision struct {
	RouteID string `json:"route_id"`
	Reason  string `json:"reason"`
}

// Log only structural facts and indexes into the configured keyword list.
// Neither input text, key material, thinking text nor signatures enter this log.
func logMemberSelection(requestID, groupID, model, path string, facts requestCapabilities, keywordIndexes []int, decisions []memberSelectionDecision) {
	capabilities := []string{}
	for _, capability := range []string{"pdf", "code_execution", "json_schema", "web_search", "native_claude"} {
		if facts.has(capability) {
			capabilities = append(capabilities, capability)
		}
	}
	data, _ := json.Marshal(struct {
		RequestID      string                    `json:"request_id"`
		GroupID        string                    `json:"group_id"`
		Model          string                    `json:"model"`
		Path           string                    `json:"path"`
		Capabilities   []string                  `json:"capabilities"`
		Thinking       bool                      `json:"thinking"`
		NativeState    bool                      `json:"native_state"`
		NativeSources  []string                  `json:"native_state_sources"`
		KeywordIndexes []int                     `json:"keyword_indexes"`
		Members        []memberSelectionDecision `json:"members"`
	}{requestID, groupID, model, path, capabilities, facts.Thinking, facts.NativeState, facts.NativeStateReasons.names(), keywordIndexes, decisions})
	log.Printf("[model-proxy] selection %s", data)
}

func appendSelectionExclusions(decisions []memberSelectionDecision, before, after []Route, reason func(Route) string) []memberSelectionDecision {
	kept := make(map[string]bool, len(after))
	for _, route := range after {
		kept[route.ID] = true
	}
	for _, route := range before {
		if !kept[route.ID] {
			decisions = append(decisions, memberSelectionDecision{route.ID, reason(route)})
		}
	}
	return decisions
}

func requestExclusionReason(route Route, facts requestCapabilities, model string) string {
	if facts.Thinking && !route.thinkingAllowed() {
		return "thinking_disabled"
	}
	effective, _ := effectiveRequestCapabilities(route, facts, model)
	if effective.NativeClaude && strings.HasPrefix(routeTargetModel(route, model), "gpt-") {
		return "native_state_requires_native"
	}
	if route.RequestMatchMode == KeywordMatchModeSkipOnMatch {
		return "capability_skip_on_match"
	}
	if effective.present() && !effective.coveredBy(route.RequestMatchCapabilities) {
		return "capabilities_not_covered"
	}
	return "capability_required"
}
