package model_proxy

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestAnthropicStreamContractsPreserveActualState(t *testing.T) {
	ctx := mappedResponseContext{Enabled: true, AnthropicMessages: true, AnthropicBetas: true}
	for _, tc := range []struct {
		raw   string
		paths []string
	}{
		{`{"type":"message_start","message":{"type":"message","content":[],"stop_reason":null,"usage":{"input_tokens":7,"output_tokens":1}}}`, []string{"message.container", "message.context_management", "message.usage.cache_creation", "message.usage.iterations"}},
		{`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":19}}`, []string{"delta.container", "delta.stop_details", "delta.stop_sequence", "context_management", "usage.cache_creation_input_tokens", "usage.cache_read_input_tokens", "usage.input_tokens", "usage.output_tokens_details", "usage.server_tool_use", "usage.iterations"}},
		{`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`, []string{"content_block.citations"}},
	} {
		out, err := rewriteMappedJSON([]byte(tc.raw), ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range tc.paths {
			if v := gjson.GetBytes(out, path); !v.Exists() || v.Raw != "null" {
				t.Errorf("missing nullable %s: %s", path, out)
			}
		}
		if gjson.GetBytes(out, "type").String() == "message_delta" {
			if gjson.GetBytes(out, "usage.output_tokens").Int() != 19 || gjson.GetBytes(out, "usage.cache_creation").Exists() || gjson.GetBytes(out, "usage.service_tier").Exists() {
				t.Fatal("delta counter changed or full Usage copied into DeltaUsage")
			}
		}
		again, err := rewriteMappedJSON(out, ctx, true)
		if err != nil || string(again) != string(out) {
			t.Fatal("not idempotent")
		}
	}
	for _, raw := range []string{
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"opaque-original"}}`,
		`{"type":"provider_future_event","opaque":{"large":9007199254740993}}`,
		`{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`,
	} {
		out, err := rewriteMappedJSON([]byte(raw), ctx, true)
		if err != nil || string(out) != raw {
			t.Fatalf("rewrote state/event: %s %v", out, err)
		}
	}
	const thinking = `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`
	out, err := rewriteMappedJSON([]byte(thinking), ctx, true)
	if err != nil || gjson.GetBytes(out, "content_block.signature").Raw != `""` {
		t.Fatalf("missing initial signature accumulator: %s %v", out, err)
	}
}
