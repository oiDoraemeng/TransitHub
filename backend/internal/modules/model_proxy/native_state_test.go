package model_proxy

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestEmptyNativeOptionsAllowOrdinaryOrMappedMembers(t *testing.T) {
	for _, raw := range []string{
		`{"container":{}}`, `{"container":""}`, `{"container":{"id":null,"skills":[]}}`,
		`{"context_management":{}}`, `{"context_management":{"edits":[]}}`, `{"mcp_servers":[]}`,
		`{"container":null,"context_management":null,"mcp_servers":null}`,
	} {
		t.Run(raw, func(t *testing.T) {
			var payload map[string]any
			if err := json.Unmarshal([]byte(raw), &payload); err != nil {
				t.Fatal(err)
			}
			payload["messages"] = []any{map[string]any{"role": "user", "content": "Hello"}}
			before, _ := json.Marshal(payload)
			if facts := inspectRequestCapabilities(payload); facts.NativeState || facts.NativeClaude {
				t.Fatalf("empty options forced native route: %+v", facts)
			}
			if _, _, err := messagesToResponses(payload); err != nil {
				t.Fatal(err)
			}
			payload["thinking"] = map[string]any{"type": "adaptive"}
			facts := inspectRequestCapabilities(payload)
			if got := filterRoutesByRequest(facts, []Route{thinkingMappedRoute()}, "alias"); len(got) != 1 {
				t.Fatal("empty options excluded mapped thinking")
			}
			visible, err := mappedThinkingSource(payload)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := messagesToResponses(visible); err != nil {
				t.Fatal(err)
			}
			delete(payload, "thinking")
			after, _ := json.Marshal(payload)
			if string(after) != string(before) {
				t.Fatal("normalization changed native replay")
			}
		})
	}
}

func TestNativeStateReasonsPreserveRealAndUnknownState(t *testing.T) {
	for _, tc := range []struct {
		body string
		want []string
	}{
		{`{"container":"private-container-id"}`, []string{"container"}},
		{`{"container":{"id":"private-container-id"}}`, []string{"container"}},
		{`{"container":{"skills":[{"type":"custom","skill_id":"private"}]}}`, []string{"container"}},
		{`{"container":{"future_option":[]}}`, []string{"container"}},
		{`{"container":{"id":{}}}`, []string{"container"}},
		{`{"context_management":{"edits":[{"type":"clear_tool_uses_20250919"}]}}`, []string{"context_management"}},
		{`{"context_management":{"edits":[],"future_option":false}}`, []string{"context_management"}},
		{`{"mcp_servers":[{"type":"url","url":"https://private.invalid","authorization_token":"private"}]}`, []string{"mcp_servers"}},
		{`{"mcp_servers":{}}`, []string{"mcp_servers"}},
		{`{"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"private"}]}]}`, []string{"redacted_thinking"}},
		{`{"messages":[{"content":[{"type":"server_tool_use","name":"private"}]}]}`, []string{"server_tool_history"}},
		{`{"messages":[{"content":[{"type":"document","source":{"type":"file","file_id":"private"}}]}]}`, []string{"document_file_reference"}},
		{`{"tools":[{"type":"web_fetch_20250910"}]}`, []string{"native_tool_definition"}},
		{`{"container":"private","mcp_servers":[{}],"context_management":{"edits":[{}]}}`, []string{"container", "context_management", "mcp_servers"}},
	} {
		t.Run(tc.body, func(t *testing.T) {
			var payload map[string]any
			if err := json.Unmarshal([]byte(tc.body), &payload); err != nil {
				t.Fatal(err)
			}
			facts := inspectRequestCapabilities(payload)
			if !facts.NativeState || !reflect.DeepEqual(facts.NativeStateReasons.names(), tc.want) {
				t.Fatalf("facts=%+v reasons=%v", facts, facts.NativeStateReasons.names())
			}
			if got := filterRoutesByRequest(facts, []Route{thinkingMappedRoute()}, "alias"); len(got) != 0 {
				t.Fatal("opaque state reached mapping")
			}
		})
	}
}
