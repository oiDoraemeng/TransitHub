package model_proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

const healthResponseLimit = 64 << 10

// Observe errors hidden in HTTP 200 JSON/SSE without changing response bytes or
// buffering a successful stream. Keep only a bounded JSON prefix or SSE line.
type healthResponseBody struct {
	io.ReadCloser
	streaming              bool
	buffer                 []byte
	failed                 bool
	modelMissing           bool
	credentialError        bool
	capabilityUnsupported  bool
	requestErrorKind       string
	retryableStreamFailure bool
	statusCode             int
	oversized              bool
	startupLatency         time.Duration
}

func trackResponseHealth(response *http.Response) {
	if response == nil || response.Body == nil {
		return
	}
	body := &healthResponseBody{ReadCloser: response.Body, streaming: isEventStream(response.Header), statusCode: response.StatusCode}
	response.Body = body
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// Inspect failures before retry code closes their bodies. Preserve the
		// prefix for non-retried responses returned to the caller.
		source := body.ReadCloser
		deadline := time.AfterFunc(2*time.Second, func() { _ = source.Close() })
		prefix, _ := io.ReadAll(io.LimitReader(source, healthResponseLimit))
		deadline.Stop()
		body.inspectJSON(prefix)
		body.ReadCloser = &prefixResponseBody{Reader: io.MultiReader(bytes.NewReader(prefix), body.ReadCloser), closer: body.ReadCloser}
	}
}

type prefixResponseBody struct {
	io.Reader
	closer io.Closer
}

func (b *prefixResponseBody) Close() error { return b.closer.Close() }

func (b *healthResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.streaming {
		for _, c := range p[:n] {
			if c == '\n' {
				if !b.oversized {
					b.inspectSSELine(b.buffer)
				}
				b.buffer, b.oversized = b.buffer[:0], false
			} else if len(b.buffer) < healthResponseLimit {
				b.buffer = append(b.buffer, c)
			} else {
				b.oversized = true
			}
		}
	} else if !b.oversized {
		if len(b.buffer)+n <= healthResponseLimit {
			b.buffer = append(b.buffer, p[:n]...)
		} else {
			b.oversized = true
			b.buffer = nil
		}
	}
	if err == io.EOF && !b.oversized {
		if b.streaming {
			b.inspectSSELine(b.buffer)
		} else {
			b.inspectJSON(b.buffer)
		}
	}
	return n, err
}

func (b *healthResponseBody) inspectSSELine(line []byte) {
	line = bytes.TrimSpace(line)
	if bytes.Equal(line, []byte("event: error")) || bytes.Equal(line, []byte("event: response.failed")) {
		b.failed = true
	}
	if bytes.HasPrefix(line, []byte("data:")) {
		b.inspectJSON(bytes.TrimSpace(line[5:]))
	}
}

func (b *healthResponseBody) inspectJSON(data []byte) {
	if !bytes.Contains(data, []byte(`"error"`)) && !bytes.Contains(data, []byte("response.failed")) {
		return
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(data, &payload) != nil {
		return
	}
	var kind string
	_ = json.Unmarshal(payload["type"], &kind)
	if kind == "error" || kind == "response.failed" {
		b.failed = true
	}
	if raw := payload["error"]; len(raw) > 0 && string(raw) != "null" {
		b.inspectError(raw)
	}
	if raw := payload["response"]; len(raw) > 0 {
		var response map[string]json.RawMessage
		if json.Unmarshal(raw, &response) == nil {
			if raw := response["error"]; len(raw) > 0 && string(raw) != "null" {
				b.inspectError(raw)
			}
		}
	}
}

func (b *healthResponseBody) inspectError(raw []byte) {
	b.failed = true
	text := strings.ToLower(string(raw))
	// Decode JSON string escapes before classification. Only an actual error
	// object is examined; prompt text and successful message content never enter.
	var decoded any
	policyCode, accessCode, temporaryCode := false, false, false
	if json.Unmarshal(raw, &decoded) == nil {
		var messages func(any)
		messages = func(value any) {
			switch v := value.(type) {
			case string:
				text += " " + strings.ToLower(v)
			case map[string]any:
				for _, key := range []string{"code", "type", "reason"} {
					if code, ok := v[key].(string); ok {
						switch strings.ToLower(strings.TrimSpace(code)) {
						case "rate_limit_error", "too_many_requests", "insufficient_quota", "overloaded_error":
							temporaryCode = true
						case "smart_route_stream_commit_failure", "upstream_stream_incomplete":
							b.retryableStreamFailure = true
						case "content_policy_violation", "content_policy_rejection", "content_policy", "content_filter", "content_filter_error", "content_moderation", "content_moderation_error":
							policyCode = true
						case "invalid_api_key", "authentication_error", "account_suspended", "account_disabled", "subscription_required", "entitlement_required", "not_entitled", "plan_required":
							accessCode = true
						}
					}
				}
				for _, key := range []string{"message", "code", "type", "error"} {
					messages(v[key])
				}
			}
		}
		messages(decoded)
	}
	if kind := classifyUpstreamRequestError(text); kind != "" {
		b.requestErrorKind = kind
	}
	if policyCode && !accessCode {
		b.requestErrorKind = "content_policy_rejection"
	}
	if accessCode && b.requestErrorKind == "content_policy_rejection" {
		b.requestErrorKind = ""
	}
	if accessCode {
		b.retryableStreamFailure = false
	}
	// Match only explicit feature errors in an actual error object. Unsupported
	// parameters, account access, quota and generic provider failures are not
	// evidence that another provider's native capability is required.
	if !accessCode && !policyCode && !temporaryCode && b.requestErrorKind == "" {
		for _, marker := range []string{"unsupported server tool", "server tool is not supported", "code execution is not supported", "web search is not supported", "pdf input is not supported", "json schema is not supported", `"unsupported_server_tool"`, `"unsupported_capability"`} {
			if strings.Contains(text, marker) {
				b.capabilityUnsupported = true
				break
			}
		}
	}
	for _, marker := range []string{"model_not_found", "unknown_model", "unsupported_model", "model_not_supported", "model does not exist", "model not found", "model is not supported", "模型不存在", "不支持该模型"} {
		if strings.Contains(text, marker) {
			b.modelMissing = true
		}
	}
	for _, marker := range []string{"invalid_api_key", "invalid api key", "invalid authentication", "authentication_error", "invalid_token", "api key revoked"} {
		if strings.Contains(text, marker) {
			b.credentialError = true
		}
	}
}

type terminalUpstreamRequestError struct {
	Kind   string
	Status int
}

func (e *terminalUpstreamRequestError) Error() string {
	if e.Kind == "content_policy_rejection" {
		return "upstream rejected this request under its content policy; automatic account fallback stopped"
	}
	if e.Kind == "conversation_blocked" {
		return "upstream rejected this conversation; automatic account fallback stopped"
	}
	return "upstream rejected invalid request parameters; automatic account fallback stopped"
}

func classifyUpstreamRequestError(text string) string {
	for _, marker := range []string{"request rejected by the content moderation policy", "request blocked by content moderation", "内容审计命中风险规则，请调整输入后重试"} {
		if strings.Contains(text, marker) {
			return "content_policy_rejection"
		}
	}
	for _, marker := range []string{"permanently blocked by the gateway", "conversation_blocked", "conversation has been blocked", "会话已被封禁", "已被网关永久封禁"} {
		if strings.Contains(text, marker) {
			return "conversation_blocked"
		}
	}
	for _, marker := range []string{"context_length_exceeded", "context window is full", "maximum context length", "上下文已满"} {
		if strings.Contains(text, marker) {
			return "context_length_exceeded"
		}
	}
	for _, marker := range []string{"cannot both be specified", "invalid_json", "malformed json", "invalid_json_schema", "invalid schema for response_format"} {
		if strings.Contains(text, marker) {
			return "invalid_request_parameters"
		}
	}
	return ""
}

func (b *healthResponseBody) terminalRequestError() *terminalUpstreamRequestError {
	switch b.requestErrorKind {
	case "content_policy_rejection":
		if !b.credentialError && (b.statusCode == http.StatusForbidden || b.statusCode >= 200 && b.statusCode < 300) {
			return &terminalUpstreamRequestError{Kind: b.requestErrorKind, Status: http.StatusForbidden}
		}
		return nil
	case "conversation_blocked":
		return &terminalUpstreamRequestError{Kind: b.requestErrorKind, Status: http.StatusForbidden}
	case "invalid_request_parameters":
		return &terminalUpstreamRequestError{Kind: b.requestErrorKind, Status: http.StatusBadRequest}
	default:
		return nil
	}
}

func responseHealth(response *http.Response) *healthResponseBody {
	if response != nil {
		if body, ok := response.Body.(*healthResponseBody); ok {
			return body
		}
	}
	return &healthResponseBody{}
}
