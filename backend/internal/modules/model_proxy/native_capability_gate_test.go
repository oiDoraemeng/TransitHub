package model_proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestNativeCapabilityGateRequiresOrdinaryToolFailureThenMapping(t *testing.T) {
	mapped, ordinary := portableFallbackRoute(), Route{ID: "ordinary"}
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		allowed bool
	}{
		{"unsupported server tool", 400, `{"error":{"message":"Unsupported server tool"}}`, true},
		{"unsupported feature code", 422, `{"error":{"code":"unsupported_capability"}}`, true},
		{"parameter unsupported", 400, `{"error":{"message":"Unsupported parameter max_tool_calls"}}`, false},
		{"authentication", 401, `{"error":{"message":"Unsupported server tool"}}`, false},
		{"forbidden", 403, `{"error":{"message":"Unsupported server tool"}}`, false},
		{"limit", 429, `{"error":{"message":"Unsupported server tool"}}`, false},
		{"embedded quota", 200, `{"error":{"type":"too_many_requests","message":"Unsupported server tool"}}`, false},
		{"temporarily unavailable", 400, `{"error":{"message":"code execution tool is unavailable"}}`, false},
		{"server error", 503, `{"error":{"message":"Unsupported server tool"}}`, false},
		{"stream incomplete", 403, `{"error":{"code":"upstream_stream_incomplete"}}`, false},
		{"context", 400, `{"error":{"code":"context_length_exceeded"}}`, false},
		{"plain successful answer", 200, `{"content":[{"type":"text","text":"Unsupported server tool"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := newNativeCapabilityGate([]Route{ordinary, mapped}, requestCapabilities{CodeExecution: true}, "model")
			response := &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			trackResponseHealth(response)
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
			gate.observe(ordinary.ID, explicitCapabilityFailure(response))
			if gate.ready() {
				t.Fatal("mapping was not attempted")
			}
			gate.observe(mapped.ID, errors.New("mapping failed"))
			if gate.ready() != tc.allowed {
				t.Fatalf("ready=%v want=%v", gate.ready(), tc.allowed)
			}
		})
	}
	gate := newNativeCapabilityGate([]Route{ordinary, mapped}, requestCapabilities{CodeExecution: true}, "model")
	gate.observe(ordinary.ID, context.DeadlineExceeded)
	gate.observe(mapped.ID, fmt.Errorf("conversion: %w", &mappedToolUnavailableError{"no execution"}))
	if gate.ready() {
		t.Fatal("ordinary timeout was treated as missing capability")
	}
	gate.observe(ordinary.ID, &mappedToolUnavailableError{"unsupported tool"})
	if gate.ready() {
		t.Fatal("an earlier unrelated mapping failure cannot authorize the tool flow")
	}
	gate.observe(mapped.ID, errors.New("mapping still cannot complete this tool request"))
	if !gate.ready() {
		t.Fatal("ordinary tool inability and a failed mapping should authorize backup")
	}
	gate = newNativeCapabilityGate(nil, requestCapabilities{}, "model")
	if gate.ready() {
		t.Fatal("plain text must not authorize native capability backup")
	}
}

func TestCapabilityMatchingRespectsExplicitKeywordPolicies(t *testing.T) {
	for _, mode := range []string{KeywordMatchModeRequireMatch, RequestMatchModeMatchOrFallback} {
		for _, keywordMode := range []string{KeywordMatchModeRequireMatch, KeywordMatchModeSkipOnMatch} {
			for _, matched := range []bool{false, true} {
				route := portableFallbackRoute()
				route.RequestMatchMode, route.KeywordMatchMode = mode, keywordMode
				text := "ordinary"
				if matched {
					text = "reserved"
				}
				got := filterRoutesByKeywordsAndRequest(text, []string{"reserved"}, []Route{route}, requestCapabilities{CodeExecution: true}, "model")
				want := matched == (keywordMode == KeywordMatchModeRequireMatch)
				if (len(got) == 1) != want {
					t.Fatalf("mode=%s keyword=%s matched=%t got=%v", mode, keywordMode, matched, got)
				}
			}
		}
	}
}

func TestNativeCapabilityBackupCannotBypassUnavailableMapping(t *testing.T) {
	limiter, client := redisTestLimiter(t)
	mapped, native := healthTestRoute(t, client), healthTestRoute(t, client)
	policy := portableFallbackRoute()
	mapped.ModelMappingEnabled, mapped.ModelMapping, mapped.RequestMatchMode, mapped.RequestMatchCapabilities = true, policy.ModelMapping, policy.RequestMatchMode, policy.RequestMatchCapabilities
	native.RequestMatchMode, native.KeywordMatchMode, native.RequestMatchCapabilities = RequestMatchModeMatchOrFallback, KeywordMatchModeRequireMatch, []string{"code_execution"}
	native.Priority = 99
	cleanupRedisTestRoutes(t, client, []Route{mapped, native})
	for _, paused := range []bool{false, true} {
		mapped.SchedulingPaused = paused
		gate := newNativeCapabilityGate([]Route{mapped, native}, requestCapabilities{CodeExecution: true}, "model")
		gate.observe(mapped.ID, errors.New("upstream 403"))
		lease, route, _, err := limiter.acquireWithMappedFallback(context.Background(), []Route{native}, "capability-gate", routeProbeSpec{ModelID: "model", Path: "/v1/messages"}, requestCapabilities{CodeExecution: true}, false, true, fallbackSelectionPolicy{configured: true, nativeCapabilityReady: gate.ready()})
		if lease != nil {
			lease.Release(context.Background())
		}
		if route != nil || err != nil {
			t.Fatalf("runtime failure escalated to native: route=%v err=%v", route, err)
		}
	}
	// Even a matching keyword cannot displace mapping during capability fallback.
	lease, route, stage, err := limiter.acquireWithMappedFallback(context.Background(), []Route{native, mapped}, "keyword-capability-gate", routeProbeSpec{ModelID: "model", Path: "/v1/messages"}, requestCapabilities{CodeExecution: true}, true, true, fallbackSelectionPolicy{configured: true, capabilityFailure: true})
	if lease != nil {
		lease.Release(context.Background())
	}
	if route != nil || err != errRoutePaused {
		t.Fatalf("paused mapping authorized enterprise: route=%v stage=%s err=%v", route, stage, err)
	}
	mapped.SchedulingPaused = false
	lease, route, _, err = limiter.acquireWithMappedFallback(context.Background(), []Route{native, mapped}, "keyword-capability-priority", routeProbeSpec{ModelID: "model", Path: "/v1/messages"}, requestCapabilities{CodeExecution: true}, true, true, fallbackSelectionPolicy{configured: true, capabilityFailure: true})
	if err != nil || route == nil || route.ID != mapped.ID {
		t.Fatalf("mapping not preferred: %v %v", route, err)
	}
	lease.Release(context.Background())
}

func TestCapabilityOnlyEnterpriseFallbackSmartGroup(t *testing.T) {
	repo := memberPauseTestRepository(t)
	limiter, client := redisTestLimiter(t)
	var calls []string
	mode := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer sk-")
		calls = append(calls, who)
		w.Header().Set("Content-Type", "application/json")
		if who == "ordinary" {
			if strings.HasPrefix(mode, "code-fence-") {
				io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"`+"```python\\nprint(7*9)\\n```\\n\\n63"+`"}],"stop_reason":"end_turn"}`)
				return
			}
			if mode == "ordinary-fault" {
				w.WriteHeader(403)
				io.WriteString(w, `{"error":{"type":"authentication_error"}}`)
				return
			}
			if mode == "code-as-text" || mode == "code-mapping-success" {
				io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"<function_calls><invoke name=\"code_execution_20260521\"><parameter name=\"code\">print(7*9)</parameter></invoke></function_calls>"}],"stop_reason":"end_turn"}`)
				return
			}
			if mode == "search-plaintext" || mode == "search-mapping-success" {
				io.WriteString(w, `{"type":"message","content":[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{"query":"example"}},{"type":"web_search_tool_result","tool_use_id":"srv1","content":[{"type":"web_search_result","url":"https://example.com","title":"Example","encrypted_content":"krs1:UmVhbCBzZWFyY2ggc25pcHBldC4="}]}],"stop_reason":"end_turn"}`)
				return
			}
			io.WriteString(w, `{"id":"ordinary","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"code_execution","input":{"code":"7*9"}}],"stop_reason":"tool_use"}`)
			return
		}
		if who == "mapped" {
			switch mode {
			case "capability", "code-as-text", "search-plaintext", "code-fence-fallback":
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"message":"Unsupported server tool"}}`)
			case "generic":
				w.WriteHeader(400)
				io.WriteString(w, `{"error":{"message":"Provider does not support this request"}}`)
			case "access", "ordinary-fault":
				w.WriteHeader(403)
				io.WriteString(w, `{"error":{"type":"authentication_error"}}`)
			case "missing":
				io.WriteString(w, offloadTextResponse)
			case "code-mapping-success", "code-fence-mapping-success":
				if mode == "code-fence-mapping-success" {
					var payload map[string]any
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["tool_choice"] != "required" {
						t.Errorf("explicit execution did not request hosted shell: %v %v", payload, err)
					}
				}
				io.WriteString(w, `{"id":"resp_shell","model":"gpt-6-luna","status":"completed","output":[{"type":"shell_call","call_id":"call1","action":{"commands":["python -c 'print(7*9)'"],"timeout_ms":1000}},{"type":"shell_call_output","call_id":"call1","output":[{"stdout":"63\n","stderr":"","outcome":{"type":"exit","exit_code":0}}]},{"type":"message","content":[{"type":"output_text","text":"63"}]}],"usage":{"input_tokens":10,"output_tokens":10}}`)
			case "search-mapping-success":
				io.WriteString(w, `{"id":"resp_search","model":"gpt-6-luna","status":"completed","output":[{"type":"web_search_call","id":"ws1","status":"completed","action":{"type":"search","query":"example","sources":[{"type":"url","url":"https://example.com","title":"Example","snippet":"Example source text."}]}},{"type":"message","content":[{"type":"output_text","text":"Found Example","annotations":[{"type":"url_citation","url":"https://example.com","title":"Example","start_index":6,"end_index":13}]}]}],"usage":{"input_tokens":10,"output_tokens":10}}`)
			}
			return
		}
		io.WriteString(w, `{"id":"native","type":"message","role":"assistant","model":"model","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer server.Close()
	svc, base := preparedProbeService(t, server)
	svc.repository, svc.limiter, svc.accounts = repo, limiter, proxyTestAccount{}
	ctx := context.Background()
	var routes []Route
	for i, name := range []string{"ordinary", "mapped", "enterprise"} {
		route := base
		route.ID = healthTestRoute(t, client).ID
		route.UpstreamKeyCiphertext, _ = svc.cipher.Encrypt("sk-" + name)
		routes = append(routes, route)
		if i == 0 {
			seedPauseMember(t, repo, route, "capability-only-group")
		} else {
			seedPauseMember(t, repo, route)
			if err := repo.AddMember(ctx, "user", "workspace", "capability-only-group", route.ID); err != nil {
				t.Fatal(err)
			}
		}
		enabled, priority := true, 2-i
		if err := svc.UpdateMemberPolicy(ctx, "user", "capability-only-group", route.ID, UpdateMemberPolicyRequest{UseProvidedKey: &enabled, Priority: &priority, NeverAutoPause: &enabled}); err != nil {
			t.Fatal(err)
		}
	}
	cleanupRedisTestRoutes(t, client, routes)
	policy := portableFallbackRoute()
	enabled, skip, require, disabled := true, KeywordMatchModeSkipOnMatch, KeywordMatchModeRequireMatch, KeywordMatchModeDisabled
	all := append(append([]string{}, policy.RequestMatchCapabilities...), "native_claude")
	if err := svc.UpdateMemberPolicy(ctx, "user", "capability-only-group", routes[0].ID, UpdateMemberPolicyRequest{RequestMatchMode: &disabled, RequestMatchCapabilities: &all, KeywordMatchMode: &skip}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceRouteModels(ctx, routes[1].ID, []Model{{ID: "gpt-6-luna", Object: "model"}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.UpdateMemberPolicy(ctx, "user", "capability-only-group", routes[1].ID, UpdateMemberPolicyRequest{ModelMappingEnabled: &enabled, ModelMapping: &policy.ModelMapping, RequestMatchMode: &policy.RequestMatchMode, RequestMatchCapabilities: &policy.RequestMatchCapabilities}); err != nil {
		t.Fatal(err)
	}
	if err := svc.UpdateMemberPolicy(ctx, "user", "capability-only-group", routes[2].ID, UpdateMemberPolicyRequest{RequestMatchMode: &policy.RequestMatchMode, RequestMatchCapabilities: &all, KeywordMatchMode: &require}); err != nil {
		t.Fatal(err)
	}
	// Ordinary-first is a rule, not a coincidental priority ordering.
	mappingPriority := 99
	if err := svc.UpdateMemberPolicy(ctx, "user", "capability-only-group", routes[1].ID, UpdateMemberPolicyRequest{Priority: &mappingPriority}); err != nil {
		t.Fatal(err)
	}
	group, err := repo.GetSmartGroup(ctx, "capability-only-group")
	if err != nil {
		t.Fatal(err)
	}
	group.Keywords = []string{"reserved"}
	for _, tc := range []struct {
		mode   string
		want   []string
		status int
	}{
		{"capability", []string{"ordinary", "mapped", "enterprise"}, 200},
		{"missing", []string{"ordinary", "mapped", "enterprise"}, 200},
		{"generic", []string{"ordinary", "mapped", "enterprise"}, 200},
		{"access", []string{"ordinary", "mapped", "enterprise"}, 200},
		{"ordinary-fault", []string{"ordinary", "mapped"}, 502},
		{"code-as-text", []string{"ordinary", "mapped", "enterprise"}, 200},
		{"search-plaintext", []string{"ordinary", "mapped", "enterprise"}, 200},
		{"code-mapping-success", []string{"ordinary", "mapped"}, 200},
		{"search-mapping-success", []string{"ordinary", "mapped"}, 200},
		{"code-fence-mapping-success", []string{"ordinary", "mapped"}, 200},
		{"code-fence-fallback", []string{"ordinary", "mapped", "enterprise"}, 200},
		{"code-fence-optional", []string{"ordinary"}, 200},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			mode, calls = tc.mode, nil
			w := httptest.NewRecorder()
			payload := `{"model":"model","messages":[{"role":"user","content":"Calculate 7*9"}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`
			if strings.HasPrefix(tc.mode, "code-fence-") {
				instruction := "Write and execute a Python script that prints 7*9."
				if tc.mode == "code-fence-optional" {
					instruction = "Explain this Python script without executing it."
				}
				payload = `{"model":"model","messages":[{"role":"user","content":"` + instruction + `"}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`
			}
			if strings.HasPrefix(tc.mode, "search-") {
				payload = `{"model":"model","messages":[{"role":"user","content":"Search for example"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`
			}
			svc.proxySmartGroup(w, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(payload)), *group)
			if w.Code != tc.status || !reflect.DeepEqual(calls, tc.want) {
				t.Fatalf("status=%d calls=%v want=%v response=%s", w.Code, calls, tc.want, w.Body.String())
			}
			if tc.mode == "search-mapping-success" && gjson.Get(w.Body.String(), "usage.server_tool_use.web_fetch_requests").Raw != "0" {
				t.Fatalf("mapped search omitted the required zero counter: %s", w.Body.String())
			}
			if tc.mode == "search-mapping-success" && gjson.Get(w.Body.String(), "content.1.content.0.page_age").Raw != "null" {
				t.Fatalf("mapped search omitted nullable page_age: %s", w.Body.String())
			}
			if tc.mode == "code-fence-mapping-success" {
				result := gjson.Get(w.Body.String(), "content.1.content")
				if result.Get("type").String() != "bash_code_execution_result" || result.Get("return_code").Raw != "0" || result.Get("stdout").String() != "63\n" {
					t.Fatalf("missing mapped process outcome: %s", w.Body.String())
				}
			}
		})
	}
	// The real repository must retain paused mappings for the capability gate.
	paused := true
	if err := svc.UpdateMemberPolicy(ctx, "user", "capability-only-group", routes[1].ID, UpdateMemberPolicyRequest{SchedulingPaused: &paused}); err != nil {
		t.Fatal(err)
	}
	mode, calls = "missing", nil
	wPaused := httptest.NewRecorder()
	svc.proxySmartGroup(wPaused, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"model","messages":[{"role":"user","content":"Calculate 7*9"}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`)), *group)
	if wPaused.Code == 200 || !reflect.DeepEqual(calls, []string{"ordinary"}) {
		t.Fatalf("paused mapping reached enterprise: status=%d calls=%v", wPaused.Code, calls)
	}
	paused = false
	if err := svc.UpdateMemberPolicy(ctx, "user", "capability-only-group", routes[1].ID, UpdateMemberPolicyRequest{SchedulingPaused: &paused}); err != nil {
		t.Fatal(err)
	}
	// Keywords select their configured member even if mapping has higher priority.
	mode, calls = "missing", nil
	w := httptest.NewRecorder()
	svc.proxySmartGroup(w, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"model","messages":[{"role":"user","content":"reserved"}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`)), *group)
	if w.Code != 200 || !reflect.DeepEqual(calls, []string{"enterprise"}) {
		t.Fatalf("keyword route bypassed: %d %v", w.Code, calls)
	}
}
