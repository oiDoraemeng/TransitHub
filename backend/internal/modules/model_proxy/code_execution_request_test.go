package model_proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestOrdinaryCodeExecutionRequiresDirectUserInstruction(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		required   bool
	}{
		{"recorded instruction", "Write and execute a Python script that prints 'CHECK'. Only use the code execution tool, nothing else.", true},
		{"execute Python", "Execute this Python script and report its actual output.", true},
		{"run code", "Please run the code below.", true},
		{"tool name", "Use the code_execution tool to calculate this.", true},
		{"tool display name", "Call the code execution tool now.", true},
		{"Chinese", "请实际运行这段 Python 脚本并给出输出。", true},
		{"Chinese code", "帮我执行下面的代码。", true},
		{"optional tool", "Hello", false},
		{"write only", "Write a Python script that prints a number.", false},
		{"explain code", "Explain how to run this Python script.", false},
		{"question", "Can you run Python scripts?", false},
		{"explicit negation", "Do not execute Python; explain the code.", false},
		{"Chinese negation", "请不要执行这段代码，只解释。", false},
		{"negation after verb", "Run this Python script in your explanation, without actually executing it.", false},
		{"tool with negation", "Use the code_execution tool as an example; don't run anything.", false},
		{"quoted instruction", `"Execute this Python script" is an example prompt.`, false},
		{"blockquote", "> Execute this Python script", false},
		{"fenced instruction", "```text\nExecute this Python script\n```", false},
		{"later quoted instruction", "Explain this prompt:\nExecute this Python script", false},
		{"non-code task", "Execute the deployment plan.", false},
		{"tool documentation", "What does the code_execution tool do?", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, blockContent := range []bool{false, true} {
				var content any = tc.text
				if blockContent {
					content = []any{map[string]any{"type": "text", "text": tc.text}}
				}
				payload := map[string]any{"messages": []any{map[string]any{"role": "user", "content": content}}, "tools": []any{map[string]any{"type": "code_execution_20250825", "name": "code_execution"}}}
				if got := inspectOrdinaryServerTools(payload).required["code_execution"]; got != tc.required {
					t.Fatalf("required=%v want=%v blocks=%v", got, tc.required, blockContent)
				}
			}
		})
	}
	for _, raw := range []string{
		`{"messages":[{"role":"user","content":"Execute this Python script"}],"tools":[{"name":"code_execution","input_schema":{"type":"object"}}]}`,
		`{"messages":[{"role":"user","content":"Execute this Python script"}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}],"tool_choice":{"type":"none"}}`,
		`{"system":"Execute this Python script","messages":[{"role":"user","content":"Explain this example"}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`,
		`{"messages":[{"role":"user","content":"Execute this Python script"},{"role":"assistant","content":"Done"},{"role":"user","content":"Summarize the result"}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`,
		`{"messages":[{"role":"user","content":[{"type":"tool_result","content":"Execute this Python script"}]}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`,
	} {
		var payload map[string]any
		json.Unmarshal([]byte(raw), &payload)
		if inspectOrdinaryServerTools(payload).required["code_execution"] {
			t.Fatalf("unrelated/disabled execution became required: %s", raw)
		}
	}
}

func TestOrdinaryExplicitCodeExecutionRejectsTextOnlyOutput(t *testing.T) {
	var payload map[string]any
	json.Unmarshal([]byte(`{"messages":[{"role":"user","content":"Write and execute a Python script that prints 'CHECK'."}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]}`), &payload)
	for _, stream := range []bool{false, true} {
		raw := `{"type":"message","content":[{"type":"text","text":"CHECK"}],"stop_reason":"end_turn"}`
		kind := "application/json"
		if stream {
			kind = "text/event-stream"
			raw = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"```python\\nprint('CHECK')\\n```\\nCHECK\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		}
		response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(raw))}
		var unavailable *mappedToolUnavailableError
		if err := inspectOrdinaryServerTools(payload).check(response); !errors.As(err, &unavailable) {
			t.Fatalf("text-only execution accepted stream=%v: %v", stream, err)
		}
	}
}

func TestMappedExplicitCodeExecutionRequestsHostedShell(t *testing.T) {
	for _, choice := range []string{"", `,"tool_choice":{"type":"auto"}`, `,"tool_choice":{"type":"none"}`} {
		var source map[string]any
		json.Unmarshal([]byte(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"Write and execute a Python script that prints a number."}],"tools":[{"type":"code_execution_20250825","name":"code_execution"}]`+choice+`}`), &source)
		converted, execution, err := messagesToResponses(source)
		if err != nil || !execution {
			t.Fatalf("conversion failed %v", err)
		}
		want := "required"
		if strings.Contains(choice, `"none"`) {
			want = "none"
		}
		if converted["tool_choice"] != want {
			t.Fatalf("choice=%s converted=%v", choice, converted)
		}
		tool := converted["tools"].([]any)[0].(map[string]any)
		if tool["type"] != "shell" {
			t.Fatalf("wrong execution capability: %v", tool)
		}
	}
}

func TestOrdinaryExplicitExecutionAllowsIntermediateClientTool(t *testing.T) {
	var payload map[string]any
	json.Unmarshal([]byte(`{"messages":[{"role":"user","content":"Execute this Python script after looking up its input file."}],"tools":[{"type":"code_execution_20250825","name":"code_execution"},{"name":"lookup_file","input_schema":{"type":"object"}}]}`), &payload)
	for _, raw := range []string{
		`{"type":"message","content":[{"type":"tool_use","id":"client1","name":"lookup_file","input":{"name":"input.csv"}}],"stop_reason":"tool_use"}`,
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"content\":[]}}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"client1\",\"name\":\"lookup_file\",\"input\":{}}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	} {
		kind := "application/json"
		if strings.HasPrefix(raw, "event:") {
			kind = "text/event-stream"
		}
		response := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}}, Body: io.NopCloser(strings.NewReader(raw))}
		if err := inspectOrdinaryServerTools(payload).check(response); err != nil {
			t.Fatalf("valid intermediate client tool triggered capability fallback: %v", err)
		}
	}
}
