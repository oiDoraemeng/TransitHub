package model_proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const nativeBufferFixture = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_real\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-test\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":5,\"output_tokens\":1,\"cache_creation_input_tokens\":7,\"cache_creation\":{\"ephemeral_5m_input_tokens\":7,\"ephemeral_1h_input_tokens\":0}}}}\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"opaque-original\"}}\n\n" +
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"lookup\",\"input\":{}}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"large\\\":9007199254740993}\"}}\n\n" +
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\",\"stop_sequence\":null},\"usage\":{\"input_tokens\":null,\"output_tokens\":13,\"output_tokens_details\":{\"thinking_tokens\":10}}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func nativeBufferResponse(raw string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(raw))}
}

func TestNativeMessagesBufferPreservesRealMetadataAndToolPrecision(t *testing.T) {
	r := nativeBufferResponse(nativeBufferFixture)
	if err := bufferNativeMessagesStream(r); err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(r.Body)
	for path, want := range map[string]string{"usage.input_tokens": "5", "usage.output_tokens": "13", "usage.cache_creation.ephemeral_5m_input_tokens": "7", "usage.output_tokens_details.thinking_tokens": "10", "content.1.input.large": "9007199254740993", "content.0.signature": "opaque-original", "stop_reason": "tool_use"} {
		if got := gjson.GetBytes(raw, path).String(); got != want {
			t.Errorf("%s=%s want %s", path, got, want)
		}
	}
	if isEventStream(r.Header) || r.ContentLength != int64(len(raw)) || r.Header.Get("X-TransitHub-Native-Response-Mode") != "buffered-messages-stream" {
		t.Fatal("JSON transport metadata not restored")
	}
}

func TestNativeMessagesBufferRejectsIncompleteOrWrongEvents(t *testing.T) {
	for _, raw := range []string{
		strings.Replace(nativeBufferFixture, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "", 1),
		strings.Replace(nativeBufferFixture, `"index":1`, `"index":9`, 1),
		strings.Replace(nativeBufferFixture, `"index":0`, `"index":0.5`, 1),
		strings.Replace(nativeBufferFixture, `"type":"signature_delta"`, `"type":"unknown_delta"`, 1),
		strings.Replace(nativeBufferFixture, `"partial_json":"{\"large\":9007199254740993}"`, `"partial_json":"{broken"`, 1),
		strings.Replace(nativeBufferFixture, `"output_tokens":13`, `"output_tokens":-1`, 1),
	} {
		if err := bufferNativeMessagesStream(nativeBufferResponse(raw)); err == nil {
			t.Fatalf("invalid stream became successful JSON")
		}
	}
}

func TestNativeMessagesBufferPreservesErrorClassification(t *testing.T) {
	raw := strings.Split(nativeBufferFixture, "event: content_block_start")[0] + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Quota exhausted\"}}\n\n"
	r := nativeBufferResponse(raw)
	trackResponseHealth(r)
	if err := bufferNativeMessagesStream(r); err != nil {
		t.Fatal(err)
	}
	if !responseHealth(r).failed || responseHealth(r).capabilityUnsupported {
		t.Fatal("provider quota became a capability failure")
	}
	body, _ := io.ReadAll(r.Body)
	if gjson.GetBytes(body, "type").String() != "error" {
		t.Fatal("provider error became a message")
	}
}

func TestNativeNonStreamAttemptRequestsStreamButReturnsJSON(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		raw, _ := io.ReadAll(r.Body)
		if !gjson.GetBytes(raw, "stream").Bool() || r.Header.Get("Accept") != "text/event-stream" {
			t.Error("upstream did not request SSE")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, nativeBufferFixture)
	}))
	defer server.Close()
	svc, route := preparedProbeService(t, server)
	request := []byte(`{"model":"claude-test","messages":[{"role":"user","content":"Look it up."}]}`)
	incoming := withNativeNonStreamCompatibility(httptest.NewRequest("POST", "/v1/messages", nil))
	mapping, _ := newMappedResponseContext(incoming, nil, "claude-test", nil)
	response, _, err := svc.performAttemptWithResponseHeaderTimeout(incoming, route, func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(request)), nil }, nil, mapping, true, 5*1e9)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	if requests != 1 || isEventStream(response.Header) || gjson.GetBytes(raw, "usage.output_tokens_details.thinking_tokens").Int() != 10 {
		t.Fatalf("bad buffered non-stream response: calls=%d %s", requests, raw)
	}
	if len(nativeNonStreamSlots) != 0 {
		t.Fatal("non-stream capacity leaked")
	}
}

func TestNativeNonStreamContextCannotOverrideClientStream(t *testing.T) {
	incoming := withNativeNonStreamCompatibility(httptest.NewRequest("POST", "/v1/messages", nil))
	adapter, err := adaptNativeMessagesProtocol(incoming, io.NopCloser(strings.NewReader(`{"model":"claude-test","stream":true,"messages":[{"role":"user","content":"Hi"}]}`)))
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.body.Close()
	if adapter.bufferMessagesStream || len(nativeNonStreamSlots) != 0 {
		t.Fatal("client streaming request was buffered or leaked capacity")
	}
}
