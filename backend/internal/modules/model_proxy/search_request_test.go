package model_proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestExplicitWebSearchRequirement(t *testing.T) {
	for _, tc := range []struct {
		text     string
		required bool
	}{
		{"You must call the web_search tool before answering. Perform a web search for the query: AI news", true},
		{"Please use web_search to find a source.", true},
		{"Perform a web search for official documentation.", true},
		{"请使用网络搜索工具查找资料。", true},
		{"What does web_search do?", false},
		{"Do not use web_search.", false},
		{"Use web_search as an example; don't call anything.", false},
		{"Use web_search as an example in this tutorial.", false},
		{"请使用网络搜索工具举例说明接口格式。", false},
		{"Explain this example:\nUse web_search now.", false},
		{"> Use web_search now.", false},
		{"```\nUse web_search now.\n```", false},
		{"Hello", false},
	} {
		t.Run(tc.text, func(t *testing.T) {
			payload := map[string]any{"messages": []any{map[string]any{"role": "user", "content": tc.text}}, "tools": []any{map[string]any{"type": "web_search_20250305", "name": "web_search"}}}
			if got := inspectOrdinaryServerTools(payload).required["web_search"]; got != tc.required {
				t.Fatalf("required=%v", got)
			}
			payload["model"] = "gpt-6-luna"
			converted, _, err := messagesToResponses(payload)
			if err != nil {
				t.Fatal(err)
			}
			if choice, _ := converted["tool_choice"].(map[string]any); (choice["type"] == "web_search") != tc.required {
				t.Fatalf("wrong mapped choice: %v", converted["tool_choice"])
			}
		})
	}
	for _, raw := range []string{
		`{"messages":[{"role":"user","content":"Use web_search now"}],"tools":[{"name":"web_search","input_schema":{"type":"object"}}]}`,
		`{"messages":[{"role":"user","content":"Use web_search now"}],"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"none"}}`,
		`{"system":"Use web_search now","messages":[{"role":"user","content":"Hello"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
		`{"messages":[{"role":"user","content":[{"type":"tool_result","content":"Use web_search now"}]}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
	} {
		var payload map[string]any
		json.Unmarshal([]byte(raw), &payload)
		if inspectOrdinaryServerTools(payload).required["web_search"] {
			t.Fatalf("unrelated text forced search: %s", raw)
		}
	}
}

func TestExplicitSearchDoesNotAcceptTextOnlySuccess(t *testing.T) {
	var payload map[string]any
	json.Unmarshal([]byte(`{"messages":[{"role":"user","content":"Use web_search now."}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`), &payload)
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"type":"message","content":[{"type":"text","text":"I cannot search."}],"stop_reason":"end_turn"}`))}
	var missing *mappedToolUnavailableError
	if err := inspectOrdinaryServerTools(payload).check(response); !errors.As(err, &missing) {
		t.Fatalf("text-only search accepted: %v", err)
	}
	codec := newMappedToolCodec("r", "k")
	codec.requireSearch = true
	if err := offloadResponseToMessagesWithTools(mappedFixtureResponse(offloadTextResponse), "gpt-6-luna", false, false, nil, codec); !errors.As(err, &missing) {
		t.Fatalf("mapped text-only search accepted: %v", err)
	}
}
