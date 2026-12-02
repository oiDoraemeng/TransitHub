package model_proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/sjson"
)

type nativeNonStreamContextKey struct{}

var nativeNonStreamSlots = make(chan struct{}, 4)

func withNativeNonStreamCompatibility(incoming *http.Request) *http.Request {
	return incoming.WithContext(context.WithValue(incoming.Context(), nativeNonStreamContextKey{}, true))
}

// Use the ordinary member's complete SSE metadata for a non-streaming caller.
// This issues one model request, preserving the original blocks, signatures,
// numbers and cumulative usage. It does not fill missing metrics with guesses.
func adaptNativeMessagesProtocol(incoming *http.Request, body io.ReadCloser) (upstreamProtocolRequest, error) {
	enabled, _ := incoming.Context().Value(nativeNonStreamContextKey{}).(bool)
	if !enabled || incoming.URL.Path != "/v1/messages" {
		return adaptNativeStructuredOutput(incoming, body)
	}
	select {
	case nativeNonStreamSlots <- struct{}{}:
	default:
		body.Close()
		return upstreamProtocolRequest{}, fmt.Errorf("native non-stream compatibility is busy")
	}
	var once sync.Once
	release := func() { once.Do(func() { <-nativeNonStreamSlots }) }
	handedOff := false
	defer func() {
		if !handedOff {
			release()
		}
	}()
	raw, err := io.ReadAll(io.LimitReader(body, maxMappedRequestBytes+1))
	body.Close()
	if err != nil {
		return upstreamProtocolRequest{}, err
	}
	if len(raw) > maxMappedRequestBytes {
		return upstreamProtocolRequest{}, mediaError("native non-stream request exceeds 16 MiB")
	}
	// The caller's actual stream choice remains authoritative even if a future
	// call site accidentally attaches the compatibility context too broadly.
	var choice struct {
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil {
		return upstreamProtocolRequest{}, mediaError("invalid native Messages request JSON")
	}
	if choice.Stream {
		return adaptNativeStructuredOutput(incoming, io.NopCloser(bytes.NewReader(raw)))
	}
	raw, err = sjson.SetBytes(raw, "stream", true)
	if err != nil {
		return upstreamProtocolRequest{}, err
	}
	request, err := adaptNativeStructuredOutput(incoming, io.NopCloser(bytes.NewReader(raw)))
	if err != nil {
		return upstreamProtocolRequest{}, err
	}
	next := request.responseAdapter
	request.bufferMessagesStream = true
	request.maxResponseBytes = maxMappedResponseBytes
	request.release = release
	request.responseAdapter = func(response *http.Response) error {
		if err := bufferNativeMessagesStream(response); err != nil {
			return err
		}
		if next != nil {
			return next(response)
		}
		return nil
	}
	handedOff = true
	return request, nil
}

func bufferNativeMessagesStream(response *http.Response) error {
	if response == nil || response.StatusCode < 200 || response.StatusCode >= 300 || !isEventStream(response.Header) {
		return nil
	}
	source := response.Body
	health, tracked := source.(*healthResponseBody)
	sourceCloser := source
	if tracked {
		sourceCloser = health.ReadCloser
	}
	defer sourceCloser.Close()
	idle := time.AfterFunc(smartGroupFirstResponseHeaderTimeout, func() { sourceCloser.Close() })
	defer idle.Stop()
	reader := bufio.NewReaderSize(io.LimitReader(source, maxMappedResponseBytes+1), 32<<10)
	var message map[string]any
	blocks := []any{}
	open := map[int]bool{}
	inputs := map[int]*strings.Builder{}
	total := 0
	finalDelta := false
	finish := func(value map[string]any) error {
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		replay := io.NopCloser(bytes.NewReader(raw))
		if tracked {
			health.ReadCloser = replay
			health.streaming = false
			health.buffer = nil
			health.oversized = false
			response.Body = health
		} else {
			response.Body = replay
		}
		response.ContentLength = int64(len(raw))
		response.TransferEncoding = nil
		response.Header.Set("Content-Type", "application/json")
		response.Header.Set("Content-Length", strconv.Itoa(len(raw)))
		response.Header.Del("Content-Encoding")
		response.Header.Del("Transfer-Encoding")
		response.Header.Set("X-TransitHub-Native-Response-Mode", "buffered-messages-stream")
		return nil
	}
	for {
		frame, err := readBufferedSSEEvent(reader, maxMappedResponseBytes-total)
		total += len(frame)
		if total > maxMappedResponseBytes {
			return fmt.Errorf("native Messages stream exceeds 8 MiB")
		}
		if err != nil {
			return fmt.Errorf("native Messages stream did not complete: %w", err)
		}
		idle.Reset(smartGroupFirstResponseHeaderTimeout)
		var data []string
		declared := ""
		for _, line := range strings.Split(string(frame), "\n") {
			if strings.HasPrefix(line, "data:") {
				data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
			if strings.HasPrefix(line, "event:") {
				declared = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			}
		}
		if len(data) == 0 {
			continue
		}
		var event map[string]any
		decoder := json.NewDecoder(strings.NewReader(strings.Join(data, "\n")))
		decoder.UseNumber()
		if err := decoder.Decode(&event); err != nil {
			return fmt.Errorf("invalid native Messages SSE data")
		}
		kind := firstString(event, "type")
		if declared != "" && declared != kind {
			return fmt.Errorf("native Messages SSE event type mismatch")
		}
		if kind == "error" {
			return finish(event)
		}
		if kind == "ping" {
			continue
		}
		if kind == "message_start" {
			if message != nil {
				return fmt.Errorf("duplicate native message_start")
			}
			message, _ = event["message"].(map[string]any)
			if message == nil || message["type"] != "message" {
				return fmt.Errorf("invalid native message_start")
			}
			if initial, ok := message["content"].([]any); !ok || len(initial) != 0 {
				return fmt.Errorf("native message_start must begin with empty content")
			}
			continue
		}
		if message == nil {
			if strings.HasPrefix(kind, "content_block_") || kind == "message_delta" || kind == "message_stop" {
				return fmt.Errorf("native Messages event before message_start")
			}
			continue // Preserve forward compatibility with future envelope events.
		}
		index := 0
		if strings.HasPrefix(kind, "content_block_") {
			number, ok := event["index"].(json.Number)
			if !ok {
				return fmt.Errorf("missing native content index")
			}
			value, err := number.Int64()
			if err != nil || value < 0 || value > int64(len(blocks)) {
				return fmt.Errorf("invalid native content index")
			}
			index = int(value)
		}
		switch kind {
		case "content_block_start":
			if _, ok := event["index"].(json.Number); !ok || index != len(blocks) {
				return fmt.Errorf("invalid native content block index")
			}
			block, ok := event["content_block"].(map[string]any)
			if !ok {
				return fmt.Errorf("invalid native content block")
			}
			blocks = append(blocks, block)
			open[index] = true
		case "content_block_delta":
			if !open[index] {
				return fmt.Errorf("native delta has no open content block")
			}
			block := blocks[index].(map[string]any)
			delta, _ := event["delta"].(map[string]any)
			switch firstString(delta, "type") {
			case "text_delta", "thinking_delta", "signature_delta":
				field, blockKind := "text", "text"
				if delta["type"] == "thinking_delta" {
					field, blockKind = "thinking", "thinking"
				}
				if delta["type"] == "signature_delta" {
					field, blockKind = "signature", "thinking"
				}
				part, ok := delta[field].(string)
				if !ok || block["type"] != blockKind {
					return fmt.Errorf("native delta has wrong block or value type")
				}
				if field == "signature" {
					block[field] = part
				} else {
					block[field] = firstString(block, field) + part
				}
			case "input_json_delta":
				if block["type"] != "tool_use" && block["type"] != "server_tool_use" {
					return fmt.Errorf("native tool input delta has wrong block type")
				}
				part, ok := delta["partial_json"].(string)
				if !ok {
					return fmt.Errorf("invalid native tool input delta")
				}
				if inputs[index] == nil {
					inputs[index] = &strings.Builder{}
				}
				inputs[index].WriteString(part)
			case "citations_delta":
				if block["type"] != "text" || delta["citation"] == nil {
					return fmt.Errorf("invalid native citation delta")
				}
				citations, _ := block["citations"].([]any)
				block["citations"] = append(citations, delta["citation"])
			case "compaction_delta":
				if block["type"] != "compaction" {
					return fmt.Errorf("native compaction delta has wrong block type")
				}
				block["content"] = delta["content"]
			default:
				return fmt.Errorf("unsupported native content delta")
			}
		case "content_block_stop":
			if !open[index] {
				return fmt.Errorf("native stop has no open content block")
			}
			delete(open, index)
			if input := inputs[index]; input != nil && input.Len() > 0 {
				var value map[string]any
				decoder := json.NewDecoder(strings.NewReader(input.String()))
				decoder.UseNumber()
				if err := decoder.Decode(&value); err != nil || value == nil {
					return fmt.Errorf("invalid completed native tool input")
				}
				if err := decoder.Decode(new(any)); err != io.EOF {
					return fmt.Errorf("native tool input contains multiple JSON values")
				}
				blocks[index].(map[string]any)["input"] = value
			}
		case "message_delta":
			if len(open) > 0 {
				return fmt.Errorf("native message_delta precedes content completion")
			}
			delta, ok := event["delta"].(map[string]any)
			if !ok {
				return fmt.Errorf("invalid native message_delta")
			}
			for key, value := range delta {
				message[key] = value
			}
			usage, _ := message["usage"].(map[string]any)
			if usage == nil {
				return fmt.Errorf("native start omitted usage")
			}
			updates, _ := event["usage"].(map[string]any)
			if output, ok := updates["output_tokens"].(json.Number); !ok {
				return fmt.Errorf("native delta omitted output_tokens")
			} else if n, err := output.Int64(); err != nil || n < 0 {
				return fmt.Errorf("invalid native output_tokens")
			}
			for key, value := range updates {
				if value != nil {
					usage[key] = value
				}
			}
			for _, key := range []string{"context_management", "input_transformations"} {
				if value, exists := event[key]; exists {
					message[key] = value
				}
			}
			finalDelta = true
		case "message_stop":
			if !finalDelta || len(open) > 0 || firstString(message, "stop_reason") == "" {
				return fmt.Errorf("native message_stop has no completed message")
			}
			message["content"] = blocks
			return finish(message)
		default:
			// Unknown future envelope events are harmless; unknown content
			// deltas above cannot be silently discarded from a completed JSON.
		}
	}
}
