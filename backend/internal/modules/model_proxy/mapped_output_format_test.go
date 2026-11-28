package model_proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestMappedOutputFormatPreservesOriginalSchemaContract(t *testing.T) {
	for _, tc := range []struct{ name, schema, format, valid, invalid string }{
		{"closed", `{"type":"object","properties":{"answer":{"type":"integer"}},"required":["answer"],"additionalProperties":false}`, "json_schema", `{"answer":3}`, `{"answer":"wrong"}`},
		{"open", `{"type":"object","properties":{"answer":{"type":"integer"}},"required":["answer"]}`, "json_object", `{"answer":3,"extra":true}`, `{"answer":"wrong"}`},
		{"optional", `{"type":"object","properties":{"answer":{"type":"integer"}},"additionalProperties":false}`, "json_object", `{}`, `{"answer":"wrong"}`},
		{"nested open", `{"type":"object","properties":{"child":{"type":"object"}},"required":["child"],"additionalProperties":false}`, "json_object", `{"child":{"extra":true}}`, `{"child":false}`},
		{"array", `{"type":"array","items":{"type":"integer"}}`, "text", `[1,2]`, `["wrong"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var schema any
			if err := json.Unmarshal([]byte(tc.schema), &schema); err != nil {
				t.Fatal(err)
			}
			before, _ := json.Marshal(schema)
			source := map[string]any{"model": "gpt-6-luna", "messages": []any{map[string]any{"role": "user", "content": "Return the result"}}, "output_config": map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema}}}
			compiled, err := compileMappedOutputSchema(source)
			if err != nil {
				t.Fatal(err)
			}
			converted, _, err := messagesToResponses(source)
			if err != nil {
				t.Fatal(err)
			}
			format := converted["text"].(map[string]any)["format"].(map[string]any)
			if format["type"] != tc.format || !strings.Contains(converted["instructions"].(string), "JSON Schema:") {
				t.Fatalf("wrong output requirement: %v", converted)
			}
			after, _ := json.Marshal(schema)
			if string(after) != string(before) {
				t.Fatal("original schema was changed")
			}
			for _, output := range []struct {
				text  string
				valid bool
			}{{tc.valid, true}, {tc.invalid, false}} {
				responseBody, _ := json.Marshal(map[string]any{"id": "test", "status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": output.text}}}}})
				response := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(responseBody)))}
				err := offloadResponseToMessagesChecked(response, "gpt-6-luna", false, false, compiled, false)
				response.Body.Close()
				if (err == nil) != output.valid {
					t.Fatalf("output=%s valid=%v err=%v", output.text, output.valid, err)
				}
			}
		})
	}
}
