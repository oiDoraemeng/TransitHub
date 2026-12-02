package model_proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMappedMissingToolFallsBackWithoutSameMemberRetry(t *testing.T) {
	calls := 0
	_, err := attemptSmartGroupMemberWithPolicy(context.Background(), smartGroupRetryPolicy{hasAlternatives: true}, func(time.Duration) (*http.Response, error) {
		calls++
		return nil, offloadResponseToMessagesWithTools(mappedFixtureResponse(offloadTextResponse), "gpt-6-luna", false, true, nil, newMappedToolCodec("r", "k"))
	})
	if err == nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

const mappedSearchFixture = `{"id":"resp_search","status":"completed","output":[{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","queries":["real query"],"sources":[{"type":"url","url":"https://example.org/doc","snippet":"Actual source excerpt from the document."}]}},{"type":"message","content":[{"type":"output_text","text":"Documented answer.","annotations":[{"type":"url_citation","url":"https://example.org/doc","title":"Actual title","start_index":0,"end_index":10}]}]}],"usage":{"input_tokens":100,"output_tokens":6,"input_tokens_details":{"cached_tokens":30}}}`

func mappedFixtureResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestMappedSearchStandardBlocksAndAuthenticatedContinuation(t *testing.T) {
	codec := newMappedToolCodec("route-one", "secret-one")
	r := mappedFixtureResponse(mappedSearchFixture)
	if err := offloadResponseToMessagesWithTools(r, "gpt-6-luna", false, false, nil, codec); err != nil {
		t.Fatal(err)
	}
	var message map[string]any
	if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
		t.Fatal(err)
	}
	blocks := message["content"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("blocks=%v", blocks)
	}
	call := blocks[0].(map[string]any)
	result := blocks[1].(map[string]any)
	if call["type"] != "server_tool_use" || result["type"] != "web_search_tool_result" || call["id"] != result["tool_use_id"] {
		t.Fatal("missing paired search blocks")
	}
	item := result["content"].([]any)[0].(map[string]any)
	if age, exists := item["page_age"]; !exists || age != nil {
		t.Fatal("search response must include nullable page_age")
	}
	text := blocks[2].(map[string]any)
	citation := text["citations"].([]any)[0].(map[string]any)
	if citation["encrypted_index"] == item["encrypted_content"] || citation["cited_text"] != "Actual source excerpt from the document." {
		t.Fatal("citation did not preserve actual excerpt and separate index state")
	}
	source := map[string]any{"model": "gpt-6-luna", "messages": []any{map[string]any{"role": "assistant", "content": blocks}, map[string]any{"role": "user", "content": "Continue from those results"}}}
	facts := inspectRequestCapabilities(source)
	if !facts.WebSearch || facts.NativeState {
		t.Fatalf("own state misrouted: %+v", facts)
	}
	restored, err := codec.restoreSearchHistory(source)
	if err != nil {
		t.Fatal(err)
	}
	converted, _, err := messagesToResponses(restored)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(converted)
	if !strings.Contains(string(raw), "https://example.org/doc") || !strings.Contains(string(raw), "Actual source excerpt from the document.") || strings.Contains(string(raw), "encrypted_content") || strings.Contains(string(raw), mappedCitationTokenPrefix) {
		t.Fatalf("bad visible continuation: %s", raw)
	}
	if _, err := newMappedToolCodec("route-two", "secret-one").restoreSearchHistory(source); err == nil {
		t.Fatal("cross-route state accepted")
	}
	item["url"] = "https://attacker.invalid/changed"
	if _, err := codec.restoreSearchHistory(source); err == nil {
		t.Fatal("modified result accepted")
	}
}

func TestMappedSearchStreamsToolInputsAndCompleteResultBlocks(t *testing.T) {
	r := mappedFixtureResponse(mappedSearchFixture)
	if err := offloadResponseToMessagesWithTools(r, "gpt-6-luna", true, false, nil, newMappedToolCodec("r", "k")); err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(r.Body)
	var events []map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	input, result := false, false
	for _, event := range events {
		if d, ok := event["delta"].(map[string]any); ok && d["type"] == "input_json_delta" {
			input = strings.Contains(d["partial_json"].(string), "real query")
		}
		if b, ok := event["content_block"].(map[string]any); ok && b["type"] == "web_search_tool_result" {
			result = len(b["content"].([]any)) == 1
			item := b["content"].([]any)[0].(map[string]any)
			if age, exists := item["page_age"]; !exists || age != nil {
				t.Fatal("search SSE response omitted nullable page_age")
			}
		}
	}
	if !input || !result || events[len(events)-1]["type"] != "message_stop" {
		t.Fatal("invalid server-tool SSE")
	}
}

func TestMappedSearchDoesNotInventMissingQuery(t *testing.T) {
	body := strings.Replace(mappedSearchFixture, `"queries":["real query"],`, "", 1)
	r := mappedFixtureResponse(body)
	if err := offloadResponseToMessagesWithTools(r, "gpt-6-luna", false, false, nil, newMappedToolCodec("r", "k")); err == nil {
		t.Fatal("invented search query")
	}
}

func TestMappedBashUsesHostedShellAndActualExitStatus(t *testing.T) {
	var source map[string]any
	json.Unmarshal([]byte(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"Run Python"}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}],"tool_choice":{"type":"tool","name":"code_execution"}}`), &source)
	converted, execution, err := messagesToResponses(source)
	if err != nil || !execution {
		t.Fatalf("execution=%t err=%v", execution, err)
	}
	tool := converted["tools"].([]any)[0].(map[string]any)
	if tool["type"] != "shell" || converted["tool_choice"] != "required" {
		t.Fatalf("wrong execution provider: %v", converted)
	}
	body := `{"id":"resp_shell","status":"completed","output":[{"type":"shell_call","call_id":"c1","action":{"commands":["python test.py"]},"status":"completed"},{"type":"shell_call_output","call_id":"c1","output":[{"stdout":"partial\n","stderr":"problem\n","outcome":{"type":"exit","exit_code":7}}]}]}`
	r := mappedFixtureResponse(body)
	if err := offloadResponseToMessagesWithTools(r, "gpt-6-luna", false, true, nil, newMappedToolCodec("r", "k")); err != nil {
		t.Fatal(err)
	}
	var message map[string]any
	json.NewDecoder(r.Body).Decode(&message)
	blocks := message["content"].([]any)
	result := blocks[1].(map[string]any)["content"].(map[string]any)
	if result["type"] != "bash_code_execution_result" || result["return_code"] != float64(7) || result["stderr"] != "problem\n" || result["stdout"] != "partial\n" {
		t.Fatalf("lost real outcome: %v", result)
	}
	for _, bad := range []string{offloadTextResponse, strings.Replace(body, `"type":"exit","exit_code":7`, `"type":"timeout"`, 1), strings.Replace(body, `"exit_code":7`, `"missing_exit":7`, 1)} {
		if err := offloadResponseToMessagesWithTools(mappedFixtureResponse(bad), "gpt-6-luna", false, true, nil, newMappedToolCodec("r", "k")); err == nil {
			t.Fatal("text or missing process outcome accepted as execution")
		}
	}
}
