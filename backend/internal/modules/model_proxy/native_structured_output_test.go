package model_proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const nativeSchemaRequest = `{"model":"claude-test","max_tokens":1024,"system":[{"type":"text","text":"Original instructions","cache_control":{"type":"ephemeral"}}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"large":{"const":9007199254740993}}}}],"messages":[{"role":"user","content":"Return the answer"}],"output_config":{"effort":"low","format":{"type":"json_schema","schema":{"type":"object","properties":{"answer":{"type":"integer","minimum":1}},"required":["answer"],"additionalProperties":false}}}}`

func TestNativeStructuredOutputPromptAndValidation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, text, reason string
			valid              bool
		}{
			{"valid", `{"answer":63}`, "end_turn", true},
			{"markdown", "```json\n{\"answer\":63}\n```", "end_turn", false},
			{"wrong type", `{"answer":"63"}`, "end_turn", false},
			{"extra field", `{"answer":63,"extra":true}`, "end_turn", false},
			{"constraint", `{"answer":0}`, "end_turn", false},
			{"two JSON values", `{"answer":63}{"answer":64}`, "end_turn", false},
			{"refusal", "I cannot help", "refusal", true},
			{"token limit", `{"answer":`, "max_tokens", true},
			{"client tool intermediate", "", "tool_use", true},
			{"server pause", "", "pause_turn", true},
		} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				var payload map[string]any
				json.Unmarshal([]byte(nativeSchemaRequest), &payload)
				incoming, _ := withRequestMedia(httptest.NewRequest("POST", "/v1/messages", nil), payload, "claude-test")
				adapter, err := adaptNativeStructuredOutput(incoming, io.NopCloser(strings.NewReader(nativeSchemaRequest)))
				if err != nil {
					t.Fatal(err)
				}
				request, _ := io.ReadAll(adapter.body)
				adapter.body.Close()
				for _, path := range []string{"messages", "tools", "output_config", "system.0"} {
					if gjson.GetBytes(request, path).Raw != gjson.Get(nativeSchemaRequest, path).Raw {
						t.Fatalf("changed original %s", path)
					}
				}
				if !strings.Contains(gjson.GetBytes(request, "system.1.text").String(), "JSON Schema:") {
					t.Fatal("format constraint missing")
				}
				block, _ := json.Marshal(map[string]any{"type": "text", "text": tc.text})
				raw := []byte(fmt.Sprintf(`{"type":"message","content":[%s],"stop_reason":%q,"usage":{"input_tokens":3,"output_tokens":2}}`, block, tc.reason))
				kind := "application/json"
				if stream {
					var b strings.Builder
					b.WriteString("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"content\":[]}}\n\n")
					b.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
					for _, part := range []string{tc.text[:len(tc.text)/2], tc.text[len(tc.text)/2:]} {
						e, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": part}})
						fmt.Fprintf(&b, "event: content_block_delta\ndata: %s\n\n", e)
					}
					fmt.Fprintf(&b, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", tc.reason)
					raw = []byte(b.String())
					kind = "text/event-stream"
				}
				response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(bytes.NewReader(raw))}
				err = adapter.responseAdapter(response)
				var formatErr *structuredOutputError
				if (err == nil) != tc.valid || err != nil && !errors.As(err, &formatErr) {
					t.Fatalf("valid=%v err=%v", tc.valid, err)
				}
				if tc.valid {
					out, _ := io.ReadAll(response.Body)
					if !bytes.Equal(out, raw) {
						t.Fatal("validator rewrote answer or execution state")
					}
				}
			})
		}
	}
}

func TestNativeStructuredOutputRepairsOnceOnSameMember(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		correctOn, status, calls int
	}{
		{"first valid", 1, 200, 1}, {"repair valid", 2, 200, 2}, {"still invalid", 3, 200, 2},
		{"429 unchanged", 1, 429, 1}, {"503 unchanged", 1, 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				raw, _ := io.ReadAll(r.Body)
				if calls == 2 && !strings.Contains(gjson.GetBytes(raw, "system.1.text").String(), "previous attempt failed") {
					t.Error("repair instruction missing")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				text := "not JSON"
				if calls >= tc.correctOn {
					text = `{"answer":63}`
				}
				encoded, _ := json.Marshal(map[string]any{"type": "message", "content": []any{map[string]any{"type": "text", "text": text}}, "stop_reason": "end_turn", "usage": map[string]any{"input_tokens": 3, "output_tokens": 2}})
				w.Write(encoded)
			}))
			defer server.Close()
			svc, route := preparedProbeService(t, server)
			var payload map[string]any
			json.Unmarshal([]byte(nativeSchemaRequest), &payload)
			incoming, _ := withRequestMedia(httptest.NewRequest("POST", "/v1/messages", nil), payload, "claude-test")
			mapping, _ := newMappedResponseContext(incoming, nil, "claude-test", nil)
			response, _, err := svc.performAttempt(incoming, route, func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(nativeSchemaRequest)), nil }, nil, mapping, false)
			if response != nil {
				defer response.Body.Close()
			}
			if calls != tc.calls {
				t.Fatalf("calls=%d want=%d", calls, tc.calls)
			}
			if tc.correctOn == 3 {
				var formatErr *structuredOutputError
				if !errors.As(err, &formatErr) {
					t.Fatalf("invalid response accepted: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSchemaFailureDoesNotAuthorizeEnterpriseWithDeclaredTools(t *testing.T) {
	gate := newNativeCapabilityGate([]Route{{ID: "ordinary"}, portableFallbackRoute()}, requestCapabilities{JSONSchema: true, WebSearch: true}, "model")
	gate.observe("ordinary", &structuredOutputError{"invalid JSON"})
	gate.observe(portableFallbackRoute().ID, errors.New("mapping failed"))
	if gate.ready() || gate.ordinaryNeedsTool {
		t.Fatal("Schema failure granted enterprise capability exception")
	}
}

func TestNativeSchemaPreservesActualServerToolFailure(t *testing.T) {
	var payload map[string]any
	json.Unmarshal([]byte(nativeSchemaRequest), &payload)
	payload["tools"] = []any{map[string]any{"type": "web_search_20250305", "name": "web_search"}}
	request, _ := json.Marshal(payload)
	incoming, _ := withRequestMedia(httptest.NewRequest("POST", "/v1/messages", nil), payload, "claude-test")
	adapter, err := adaptNativeStructuredOutput(incoming, io.NopCloser(bytes.NewReader(request)))
	if err != nil {
		t.Fatal(err)
	}
	adapter.body.Close()
	// The server tool is incorrectly returned as a client call. Preserve this
	// actual capability evidence rather than reclassifying it as invalid JSON.
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"type":"message","content":[{"type":"tool_use","id":"t1","name":"web_search","input":{}}],"stop_reason":"tool_use"}`))}
	var toolErr *mappedToolUnavailableError
	if err := adapter.responseAdapter(response); !errors.As(err, &toolErr) {
		t.Fatalf("tool evidence was lost: %v", err)
	}
}
