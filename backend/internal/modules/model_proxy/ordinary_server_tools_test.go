package model_proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestOrdinaryServerToolsPreservesResponsesAndDetectsMissingExecution(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, definition, choice, content string
			missing                           bool
		}{
			{"client function same name", `{"name":"web_search","input_schema":{"type":"object"}}`, `{"type":"auto"}`, `[{"type":"tool_use","id":"t1","name":"web_search","input":{}}]`, false},
			{"server tool emitted as client", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"auto"}`, `[{"type":"tool_use","id":"t1","name":"web_search","input":{}}]`, true},
			{"optional unused tool", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"auto"}`, `[{"type":"text","text":"Hello"}]`, false},
			{"required missing tool", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"tool","name":"web_search"}`, `[{"type":"text","text":"Hello"}]`, true},
			{"server use missing result", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"auto"}`, `[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{}}]`, true},
			{"complete search", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"tool","name":"web_search"}`, `[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"srv1","content":[]}]`, false},
			{"quota result preserved", `{"type":"code_execution_20250825","name":"code_execution"}`, `{"type":"tool","name":"code_execution"}`, `[{"type":"server_tool_use","id":"srv1","name":"bash_code_execution","input":{}},{"type":"bash_code_execution_tool_result","tool_use_id":"srv1","content":{"type":"bash_code_execution_tool_result_error","error_code":"too_many_requests"}}]`, false},
			{"mismatched result", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"auto"}`, `[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{}},{"type":"code_execution_tool_result","tool_use_id":"srv1","content":{}}]`, true},
			{"search missing ciphertext", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"auto"}`, `[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"srv1","content":[{"type":"web_search_result","url":"https://example.com","title":"Example"}]}]`, true},
			{"search legacy plaintext state", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"auto"}`, `[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"srv1","content":[{"type":"web_search_result","url":"https://example.com","title":"Example","encrypted_content":"krs1:UmVhbCBzZWFyY2ggc25pcHBldC4="}]}]`, true},
			{"native opaque search state preserved", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"auto"}`, `[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"srv1","content":[{"type":"web_search_result","url":"https://example.com","title":"Example","encrypted_content":"opaque-from-provider"}]},{"type":"text","text":"Found it","citations":[{"type":"web_search_result_location","url":"https://example.com","title":"Example","encrypted_index":"opaque-index","cited_text":"Excerpt"}]}]`, false},
			{"search missing citation index", `{"type":"web_search_20250305","name":"web_search"}`, `{"type":"auto"}`, `[{"type":"server_tool_use","id":"srv1","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"srv1","content":[]},{"type":"text","text":"Found it","citations":[{"type":"web_search_result_location","url":"https://example.com","title":"Example","cited_text":"Excerpt"}]}]`, true},
			{"empty code result", `{"type":"code_execution_20250825","name":"code_execution"}`, `{"type":"auto"}`, `[{"type":"server_tool_use","id":"srv1","name":"bash_code_execution","input":{}},{"type":"bash_code_execution_tool_result","tool_use_id":"srv1","content":{}}]`, true},
			{"real code nonzero exit preserved", `{"type":"code_execution_20250825","name":"code_execution"}`, `{"type":"auto"}`, `[{"type":"server_tool_use","id":"srv1","name":"bash_code_execution","input":{}},{"type":"bash_code_execution_tool_result","tool_use_id":"srv1","content":{"type":"bash_code_execution_result","stdout":"","stderr":"Traceback","return_code":1,"content":[]}}]`, false},
		} {
			t.Run(tc.name+map[bool]string{false: " JSON", true: " SSE"}[stream], func(t *testing.T) {
				var payload map[string]any
				if err := json.Unmarshal([]byte(`{"tools":[`+tc.definition+`],"tool_choice":`+tc.choice+`}`), &payload); err != nil {
					t.Fatal(err)
				}
				raw := `{"type":"message","content":` + tc.content + `,"stop_reason":"end_turn"}`
				contentType := "application/json"
				if stream {
					var blocks []any
					json.Unmarshal([]byte(tc.content), &blocks)
					raw = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"content\":[]}}\n\n"
					for i, block := range blocks {
						event, _ := json.Marshal(map[string]any{"type": "content_block_start", "index": i, "content_block": block})
						raw += "event: content_block_start\ndata: " + string(event) + "\n\n"
					}
					raw += "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
					contentType = "text/event-stream"
				}
				response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(raw))}
				trackResponseHealth(response)
				err := inspectOrdinaryServerTools(payload).check(response)
				var missing *mappedToolUnavailableError
				if errors.As(err, &missing) != tc.missing || err != nil && !tc.missing {
					t.Fatalf("err=%v want missing=%v", err, tc.missing)
				}
				if !tc.missing {
					out, _ := io.ReadAll(response.Body)
					if !bytes.Equal(out, []byte(raw)) {
						t.Fatal("successful wire response changed")
					}
				}
			})
		}
	}
}

func TestOrdinaryServerToolsDetectsTextInvocationsAcrossSSEDeltas(t *testing.T) {
	const call = `<function_calls><invoke name="code_execution_20260521"><parameter name="code">print('CHECK')</parameter></invoke></function_calls>`
	for _, tc := range []struct {
		name, text string
		missing    bool
	}{
		{"observed repeated invocation", call + "\n\n" + call + "\n\n" + call, true},
		{"single invocation", call, true},
		{"ordinary tool discussion", "Example invocation: " + call, false},
		{"fenced documentation", "```xml\n" + call + "\n```", false},
		{"malformed XML", strings.TrimSuffix(call, "</function_calls>"), false},
		{"custom client tool", strings.ReplaceAll(call, "code_execution_20260521", "my_python"), false},
		{"plain answer", "The tool is named code_execution_20260521.", false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: " JSON", true: " SSE"}[stream], func(t *testing.T) {
				var payload map[string]any
				json.Unmarshal([]byte(`{"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`), &payload)
				encoded, _ := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": tc.text}}})
				raw, kind := string(encoded), "application/json"
				if stream {
					raw = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
					// Split inside XML tag and attribute names, just like a real stream.
					for offset := 0; offset < len(tc.text); offset += 7 {
						part := tc.text[offset:min(offset+7, len(tc.text))]
						event, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 2, "delta": map[string]any{"type": "text_delta", "text": part}})
						raw += "event: content_block_delta\ndata: " + string(event) + "\n\n"
					}
					raw += "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
					kind = "text/event-stream"
				}
				response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(raw))}
				err := inspectOrdinaryServerTools(payload).check(response)
				var missing *mappedToolUnavailableError
				if errors.As(err, &missing) != tc.missing || err != nil && !tc.missing {
					t.Fatalf("err=%v want missing=%v", err, tc.missing)
				}
				out, _ := io.ReadAll(response.Body)
				if string(out) != raw {
					t.Fatal("inspection changed response bytes")
				}
			})
		}
	}
}

func TestOrdinaryServerToolsChecksStreamingCitationDeltas(t *testing.T) {
	const raw = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"citations_delta\",\"citation\":{\"type\":\"web_search_result_location\",\"url\":\"https://example.com\",\"title\":\"Example\",\"cited_text\":\"Excerpt\"}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	tools := ordinaryServerTools{names: map[string]bool{"web_search": true}}
	response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(raw))}
	var missing *mappedToolUnavailableError
	if err := tools.check(response); !errors.As(err, &missing) {
		t.Fatalf("missing citation fields were accepted: %v", err)
	}
}

func TestOrdinaryServerToolsKeepsInBandErrors(t *testing.T) {
	tools := ordinaryServerTools{names: map[string]bool{"web_search": true}, required: map[string]bool{"web_search": true}}
	for _, stream := range []bool{false, true} {
		raw := `{"type":"error","error":{"type":"invalid_request_error","message":"Unsupported server tool"}}`
		kind := "application/json"
		if stream {
			raw = "event: error\ndata: " + raw + "\n\n"
			kind = "text/event-stream"
		}
		response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(raw))}
		trackResponseHealth(response)
		if err := tools.check(response); err != nil {
			t.Fatal(err)
		}
		if !responseHealth(response).failed || explicitCapabilityFailure(response) == nil {
			t.Fatal("inspection erased upstream error evidence")
		}
	}
}

func TestOrdinarySearchRecognizesRecordedPlaintextEnvelopeAcrossDeltas(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, text, token string
			unavailable       bool
		}{
			{"recorded envelope", "Search results for \"example\":\n\n1. **Example**\n   A real source excerpt.\n   Source: https://example.com\n\n", "A real source excerpt.", true},
			{"native state no citation", "Here is the source: https://example.com", "opaque-original", false},
			{"ordinary mention of state", "The server returned opaque-original for https://example.com", "opaque-original", false},
			{"quoted envelope discussion", "An example format:\nSearch results for \"example\":\n\n1. **Example**\n   A real source excerpt.\n   Source: https://example.com\n\n", "A real source excerpt.", false},
		} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				blocks := []any{map[string]any{"type": "server_tool_use", "id": "srv1", "name": "web_search", "input": map[string]any{"query": "example"}}, map[string]any{"type": "web_search_tool_result", "tool_use_id": "srv1", "content": []any{map[string]any{"type": "web_search_result", "title": "Example", "url": "https://example.com", "encrypted_content": tc.token}}}, map[string]any{"type": "text", "text": tc.text}}
				raw, _ := json.Marshal(map[string]any{"type": "message", "content": blocks, "stop_reason": "end_turn"})
				kind := "application/json"
				if stream {
					var b strings.Builder
					for index, block := range blocks {
						value := block.(map[string]any)
						if index == 2 {
							value["text"] = ""
						}
						e, _ := json.Marshal(map[string]any{"type": "content_block_start", "index": index, "content_block": value})
						fmt.Fprintf(&b, "event: content_block_start\ndata: %s\n\n", e)
					}
					for start := 0; start < len(tc.text); start += 7 {
						e, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": 2, "delta": map[string]any{"type": "text_delta", "text": tc.text[start:min(start+7, len(tc.text))]}})
						fmt.Fprintf(&b, "event: content_block_delta\ndata: %s\n\n", e)
					}
					b.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
					raw = []byte(b.String())
					kind = "text/event-stream"
				}
				response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(bytes.NewReader(raw))}
				err := (ordinaryServerTools{names: map[string]bool{"web_search": true}}).check(response)
				var unavailable *mappedToolUnavailableError
				if errors.As(err, &unavailable) != tc.unavailable || err != nil && !tc.unavailable {
					t.Fatalf("unavailable=%v err=%v", tc.unavailable, err)
				}
			})
		}
	}
}
