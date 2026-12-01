package model_proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestAnthropicNonStreamRestoresNullableResponseFields(t *testing.T) {
	// Mirrors the failing recording's shape, without its real signature or IDs.
	const raw = `{"id":"msg_test","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"thinking","thinking":"","signature":"opaque-original"},{"type":"text","text":"2"}],"stop_details":null,"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":22657,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":111685,"output_tokens_details":null,"server_tool_use":null}}`
	request := httptest.NewRequest("POST", "/v1/messages", nil)
	request.Header.Set("anthropic-version", "2023-06-01")
	request.Header.Set("anthropic-beta", "thinking-token-count-2026-05-13,cache-diagnosis-2026-04-07")
	context, err := newMappedResponseContext(request, nil, "claude-opus-5-5", nil)
	if err != nil || !context.AnthropicBetas || context.AnthropicVersion != "2023-06-01" {
		t.Fatalf("request response context: %+v %v", context, err)
	}
	response := &http.Response{Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(raw))}
	if err := rewriteMappedResponse(response, context); err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(response.Body)
	// Required-but-nullable fields from official sdk-v0.112.1 BetaMessage,
	// BetaUsage and BetaTextBlock. Python model_validate alone misses these.
	for _, path := range []string{
		"container", "context_management", "diagnostics", "content.1.citations",
		"usage.cache_creation", "usage.inference_geo", "usage.iterations", "usage.service_tier", "usage.speed",
	} {
		if value := gjson.GetBytes(out, path); !value.Exists() || value.Raw != "null" {
			t.Errorf("missing nullable field %s: %s", path, out)
		}
	}
	for _, path := range []string{"id", "content.0", "content.1.text", "stop_reason", "stop_sequence", "usage.input_tokens", "usage.output_tokens", "usage.cache_creation_input_tokens", "usage.cache_read_input_tokens", "usage.server_tool_use", "usage.output_tokens_details"} {
		if gjson.GetBytes(out, path).Raw != gjson.Get(raw, path).Raw {
			t.Errorf("rewrote upstream data at %s", path)
		}
	}
	if response.ContentLength != int64(len(out)) || response.Header.Get("Content-Length") != strconv.FormatInt(int64(len(out)), 10) {
		t.Fatal("response length did not follow normalization")
	}
}

func TestAnthropicNonStreamNullableFieldsRespectAPIContext(t *testing.T) {
	const raw = `{"type":"message","content":[{"type":"text","text":"Hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	for _, tc := range []struct {
		name, url, version, beta string
		wantBeta, wantModern     bool
	}{
		{"stable 2023", "/v1/messages", "2023-06-01", "", false, false},
		{"beta query", "/v1/messages?beta=true", "2023-06-01", "", true, false},
		{"beta header", "/v1/messages", "2023-06-01", "context-management-2025-06-27", true, false},
		{"stable 2026", "/v1/messages", "2026-10-21", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest("POST", tc.url, nil)
			request.Header.Set("anthropic-version", tc.version)
			request.Header.Set("anthropic-beta", tc.beta)
			context, err := newMappedResponseContext(request, nil, "claude", nil)
			if err != nil {
				t.Fatal(err)
			}
			out, err := rewriteMappedJSON([]byte(raw), context, false)
			if err != nil {
				t.Fatal(err)
			}
			if !gjson.GetBytes(out, "container").Exists() || !gjson.GetBytes(out, "content.0.citations").Exists() {
				t.Fatal("stable response fields absent")
			}
			if gjson.GetBytes(out, "context_management").Exists() != tc.wantBeta ||
				gjson.GetBytes(out, "usage.iterations").Exists() != tc.wantBeta ||
				gjson.GetBytes(out, "diagnostics").Exists() != (tc.wantBeta || tc.wantModern) ||
				gjson.GetBytes(out, "usage.speed").Exists() != (tc.wantBeta || tc.wantModern) {
				t.Fatalf("wrong contract for %s: %s", tc.name, out)
			}
			// Complete this message a second time without duplicate properties.
			again, err := rewriteMappedJSON(out, context, false)
			if err != nil || string(again) != string(out) {
				t.Fatal("normalization is not idempotent")
			}
		})
	}
}

func TestAnthropicNonStreamPreservesProviderMetadataAndStreaming(t *testing.T) {
	const raw = `{"type":"message","model":"claude","content":[{"type":"text","text":"Hi","citations":[]},{"type":"tool_use","input":{"large":9007199254740993}}],"container":{"id":"container_original"},"context_management":{"applied_edits":[]},"diagnostics":{"opaque":"original"},"stop_details":null,"stop_reason":"end_turn","stop_sequence":null,"usage":{"cache_creation":null,"cache_creation_input_tokens":0,"cache_read_input_tokens":3,"inference_geo":"us","input_tokens":1,"output_tokens":2,"output_tokens_details":{"thinking_tokens":1},"server_tool_use":null,"service_tier":"priority","speed":"fast","iterations":null}}`
	context := mappedResponseContext{Enabled: true, SourceModel: "claude", AnthropicMessages: true, AnthropicBetas: true}
	out, err := rewriteMappedJSON([]byte(raw), context, false)
	if err != nil || string(out) != raw {
		t.Fatalf("provided metadata changed: %s %v", out, err)
	}
	const streamStart = `{"type":"message_start","message":{"type":"message","model":"claude","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":0}}}`
	out, err = rewriteMappedJSON([]byte(streamStart), context, true)
	if err != nil || gjson.GetBytes(out, "message.stop_reason").Raw != "null" ||
		gjson.GetBytes(out, "message.usage.input_tokens").Int() != 1 ||
		!gjson.GetBytes(out, "message.container").Exists() ||
		!gjson.GetBytes(out, "message.usage.iterations").Exists() {
		t.Fatalf("stream start omitted Message fields or changed usage: %s %v", out, err)
	}
	for _, malformed := range []string{
		`{"type":"error","error":{"message":"failure"}}`,
		`{"type":"message","content":[],"usage":null}`,
		`{"type":"message","content":"invalid","usage":{}}`,
	} {
		out, err := completeAnthropicNonStreamMessage([]byte(malformed), context)
		if err != nil || string(out) != malformed {
			t.Fatalf("invalid envelope was silently rebuilt: %s %v", out, err)
		}
	}
	const missingSequence = `{"type":"message","content":[],"stop_reason":"stop_sequence","usage":{}}`
	out, err = completeAnthropicNonStreamMessage([]byte(missingSequence), context)
	if err != nil || gjson.GetBytes(out, "stop_sequence").Exists() {
		t.Fatal("normalization hid a missing actual stop sequence")
	}
}
