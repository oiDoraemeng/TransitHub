package model_proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestAnthropicResponseUsageCompletesServerToolCounters(t *testing.T) {
	for _, tc := range []struct {
		name, raw, path string
	}{
		{"non-stream", `{"type":"message","model":"claude","content":[{"type":"tool_use","input":{"large":9007199254740993}}],"usage":{"server_tool_use":{"web_search_requests":3}}}`, "usage.server_tool_use"},
		{"stream delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"server_tool_use":{"web_search_requests":3}}}`, "usage.server_tool_use"},
		{"stream start", `{"type":"message_start","message":{"type":"message","model":"claude","usage":{"server_tool_use":{"web_search_requests":3}}}}`, "message.usage.server_tool_use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			context := mappedResponseContext{Enabled: true, SourceModel: "claude", AnthropicMessages: true}
			out, err := rewriteMappedJSON([]byte(tc.raw), context, tc.name != "non-stream")
			if err != nil {
				t.Fatal(err)
			}
			usage := gjson.GetBytes(out, tc.path)
			if usage.Get("web_search_requests").Int() != 3 || usage.Get("web_fetch_requests").Raw != "0" {
				t.Fatalf("incomplete/changed counts: %s", out)
			}
			if tc.name == "non-stream" && gjson.GetBytes(out, "content.0.input.large").Raw != "9007199254740993" {
				t.Fatal("normalization rounded tool arguments")
			}
		})
	}
	// Resolve the context through the real public endpoint, rather than relying
	// on mapping being enabled for the selected member.
	context, err := newMappedResponseContext(httptest.NewRequest("POST", "/v1/messages", nil), nil, "claude", nil)
	if err != nil || !context.AnthropicMessages {
		t.Fatalf("native Messages response was not covered: %+v %v", context, err)
	}
	raw := `{"type":"message","model":"claude","usage":{"server_tool_use":{"web_fetch_requests":2}}}`
	response := &http.Response{Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(raw))}
	if err := rewriteMappedResponse(response, context); err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(response.Body)
	if response.ContentLength != int64(len(out)) || gjson.GetBytes(out, "usage.server_tool_use.web_fetch_requests").Int() != 2 || gjson.GetBytes(out, "usage.server_tool_use.web_search_requests").Raw != "0" {
		t.Fatalf("invalid normalized response: %s", out)
	}
}

func TestAnthropicResponseUsagePreservesNullableObjectsAndOpaqueData(t *testing.T) {
	for _, raw := range []string{
		`{"type":"message","usage":{"server_tool_use":null,"output_tokens_details":null},"content":[{"type":"thinking","thinking":"","signature":"opaque-original"}],"stop_details":null}`,
		`{"type":"message","usage":{"input_tokens":2,"output_tokens":1}}`,
		`{"type":"message_delta","usage":{"server_tool_use":{"web_search_requests":3,"web_fetch_requests":2}}}`,
		`{"type":"error","usage":{"server_tool_use":{}}}`,
		`{"type":"message","usage":{"server_tool_use":{"web_search_requests":null,"web_fetch_requests":2}}}`,
	} {
		out, err := completeAnthropicServerToolUsage([]byte(raw))
		if err != nil || string(out) != raw {
			t.Fatalf("rewrote reported data or nullable objects: %s %v", out, err)
		}
	}
	context := mappedResponseContext{Enabled: true, SourceModel: "gpt", ResponsesAPI: true}
	raw := `{"type":"response.completed","usage":{"server_tool_use":{}}}`
	out, err := rewriteMappedJSON([]byte(raw), context, true)
	if err != nil || string(out) != raw {
		t.Fatalf("Anthropic defaults affected a different protocol: %s %v", out, err)
	}
}
