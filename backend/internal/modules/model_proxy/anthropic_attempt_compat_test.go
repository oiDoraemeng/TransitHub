package model_proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func assertExistingJSONValues(t *testing.T, path string, original, actual any) {
	t.Helper()
	switch value := original.(type) {
	case map[string]any:
		object, ok := actual.(map[string]any)
		if !ok {
			t.Fatalf("original object changed at %s", path)
		}
		for key, item := range value {
			other, exists := object[key]
			if !exists {
				t.Fatalf("original field removed at %s.%s", path, key)
			}
			assertExistingJSONValues(t, path+"."+key, item, other)
		}
	case []any:
		items, ok := actual.([]any)
		if !ok || len(items) != len(value) {
			t.Fatalf("original array changed at %s", path)
		}
		for index, item := range value {
			assertExistingJSONValues(t, path+"."+strconv.Itoa(index), item, items[index])
		}
	default:
		if !reflect.DeepEqual(original, actual) {
			t.Fatalf("original value changed at %s", path)
		}
	}
}

// Exercise the actual member attempt. Calling the normalizer alone misses the
// mapping-disabled context reset that bypassed compatibility in production.
func TestOrdinaryAttemptKeepsAnthropicResponseContract(t *testing.T) {
	const raw = `{"id":"msg_original","type":"message","role":"assistant","model":"provider-alias","content":[{"type":"thinking","thinking":"","signature":"opaque-original"},{"type":"text","text":"2"}],"stop_details":null,"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":22607,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":130926,"output_tokens_details":null,"server_tool_use":null}}`
	for _, beta := range []bool{false, true} {
		t.Run(map[bool]string{false: "stable", true: "beta"}[beta], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, raw)
			}))
			defer server.Close()
			svc, route := preparedProbeService(t, server)
			route.ModelMapping = map[string]string{"claude-alias": "gpt-6-luna"}
			replay, err := newReplayBody(io.NopCloser(strings.NewReader(`{"model":"claude-alias","messages":[{"role":"user","content":"1+1=?"}]}`)), 4096)
			if err != nil {
				t.Fatal(err)
			}
			defer replay.Close()
			incoming := httptest.NewRequest("POST", "/v1/messages", nil)
			incoming.Header.Set("anthropic-version", "2023-06-01")
			if beta {
				incoming.Header.Set("anthropic-beta", "cache-diagnosis-2026-04-07")
			}
			context, err := newMappedResponseContext(incoming, replay, "claude-alias", route.ModelMapping)
			if err != nil {
				t.Fatal(err)
			}
			response, retry, err := svc.performAttempt(incoming, route, replay.Open, route.ModelMapping, context, false)
			if err != nil || retry || response == nil {
				t.Fatalf("attempt: retry=%v err=%v", retry, err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"container", "content.1.citations", "usage.cache_creation", "usage.inference_geo", "usage.service_tier"} {
				if value := gjson.GetBytes(body, field); !value.Exists() || value.Raw != "null" {
					t.Errorf("ordinary attempt skipped %s: %s", field, body)
				}
			}
			for _, field := range []string{"context_management", "diagnostics", "usage.iterations", "usage.speed"} {
				if gjson.GetBytes(body, field).Exists() != beta {
					t.Errorf("beta field %s has wrong presence: %s", field, body)
				}
			}
			if gjson.GetBytes(body, "content.0").Raw != gjson.Get(raw, "content.0").Raw || gjson.GetBytes(body, "model").String() != "claude-alias" || gjson.GetBytes(body, "usage.input_tokens").Int() != 22607 {
				t.Fatal("upstream content/usage or public model restoration changed")
			}
		})
	}
}

func TestAnthropicSearchResponseCompletesPageAgeWithoutChangingOpaqueState(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, age := range []string{"", `,"page_age":null`, `,"page_age":"2026-11-30"`} {
			result := `{"type":"web_search_result","url":"https://example.org","title":"Example","encrypted_content":"opaque-original"` + age + `}`
			block := `{"type":"web_search_tool_result","tool_use_id":"srv1","content":[` + result + `]}`
			raw, path := `{"type":"message","content":[`+block+`],"usage":{}}`, "content.0.content.0"
			if stream {
				raw, path = `{"type":"content_block_start","index":0,"content_block":`+block+`}`, "content_block.content.0"
			}
			out, err := rewriteMappedJSON([]byte(raw), mappedResponseContext{Enabled: true, AnthropicMessages: true}, stream)
			if err != nil {
				t.Fatal(err)
			}
			want := "null"
			if strings.Contains(age, "2026-") {
				want = `"2026-11-30"`
			}
			if gjson.GetBytes(out, path+".page_age").Raw != want || gjson.GetBytes(out, path+".encrypted_content").String() != "opaque-original" {
				t.Fatalf("invalid search defaults stream=%v: %s", stream, out)
			}
		}
	}
}
