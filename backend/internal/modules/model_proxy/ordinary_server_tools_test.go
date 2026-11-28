package model_proxy

import (
	"bytes"
	"encoding/json"
	"errors"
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
