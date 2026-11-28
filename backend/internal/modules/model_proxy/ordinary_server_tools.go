package model_proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Inspect only reserved server tools, never client functions or prompt words.
// Buffer before forwarding so a failed tool call cannot leak a partial answer
// before a different member handles the same request. Successful bytes survive.
type ordinaryServerTools struct {
	names    map[string]bool
	required map[string]bool
}

var ordinaryToolResponseSlots = make(chan struct{}, 8)

func inspectOrdinaryServerTools(payload map[string]any) ordinaryServerTools {
	result := ordinaryServerTools{names: map[string]bool{}, required: map[string]bool{}}
	tools, _ := payload["tools"].([]any)
	clientTools := false
	for _, entry := range tools {
		tool, _ := entry.(map[string]any)
		kind, name := firstString(tool, "type"), firstString(tool, "name")
		switch {
		case reservedToolVersion(kind, "web_search_"):
			result.names[name] = true
		case reservedToolVersion(kind, "code_execution_"):
			result.names[name], result.names["bash_code_execution"], result.names["text_editor_code_execution"] = true, true, true
		default:
			clientTools = true
		}
	}
	choice, _ := payload["tool_choice"].(map[string]any)
	if firstString(choice, "type") == "tool" && result.names[firstString(choice, "name")] {
		result.required[firstString(choice, "name")] = true
	} else if firstString(choice, "type") == "any" && !clientTools {
		// Any one of the declared server tools suffices.
		result.required["*"] = len(result.names) > 0
	}
	return result
}

func (tools ordinaryServerTools) check(response *http.Response) error {
	if len(tools.names) == 0 || response == nil || response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil
	}
	select {
	case ordinaryToolResponseSlots <- struct{}{}:
		defer func() { <-ordinaryToolResponseSlots }()
	default:
		return fmt.Errorf("ordinary server-tool response inspection is busy")
	}
	source := response.Body
	health, tracked := source.(*healthResponseBody)
	sourceCloser := source
	if tracked {
		sourceCloser = health.ReadCloser
	}
	defer sourceCloser.Close()
	restore := func(raw []byte) {
		replay := io.NopCloser(bytes.NewReader(raw))
		if tracked {
			health.ReadCloser = replay
			response.Body = health
		} else {
			response.Body = replay
		}
	}
	idle := time.AfterFunc(smartGroupFirstResponseHeaderTimeout, func() { _ = sourceCloser.Close() })
	defer idle.Stop()
	var raw bytes.Buffer
	reader := io.TeeReader(io.LimitReader(source, maxMappedResponseBytes+1), &raw)
	var content []any
	errorEvent := false
	if isEventStream(response.Header) {
		buffered := bufio.NewReaderSize(reader, 32*1024)
		terminal := false
		for {
			event, err := readBufferedSSEEvent(buffered, maxMappedResponseBytes-raw.Len())
			if raw.Len() > maxMappedResponseBytes {
				return fmt.Errorf("ordinary server-tool response exceeds 8 MiB")
			}
			if err != nil {
				return fmt.Errorf("ordinary server-tool stream: %w", err)
			}
			idle.Reset(smartGroupFirstResponseHeaderTimeout)
			var lines []string
			for _, line := range strings.Split(string(event), "\n") {
				if strings.HasPrefix(line, "data:") {
					lines = append(lines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
				}
			}
			if len(lines) == 0 {
				continue
			}
			var data map[string]any
			if err := json.Unmarshal([]byte(strings.Join(lines, "\n")), &data); err != nil {
				return err
			}
			switch firstString(data, "type") {
			case "error":
				// Preserve protocol errors for the existing health classifier.
				errorEvent = true
				terminal = true
			case "content_block_start":
				if block, ok := data["content_block"].(map[string]any); ok {
					content = append(content, block)
				}
			case "message_start":
				if message, ok := data["message"].(map[string]any); ok {
					if blocks, ok := message["content"].([]any); ok {
						content = append(content, blocks...)
					}
				}
			case "message_stop":
				terminal = true
			}
			if terminal {
				break
			}
		}
	} else {
		if _, err := io.Copy(io.Discard, reader); err != nil {
			return err
		}
		if raw.Len() > maxMappedResponseBytes {
			return fmt.Errorf("ordinary server-tool response exceeds 8 MiB")
		}
		var message map[string]any
		if err := json.Unmarshal(raw.Bytes(), &message); err != nil {
			return err
		}
		if message["error"] != nil {
			restore(raw.Bytes())
			return nil
		}
		content, _ = message["content"].([]any)
	}
	restore(raw.Bytes())
	if errorEvent {
		return nil
	}
	uses, results := map[string]string{}, map[string]string{}
	for _, entry := range content {
		block, _ := entry.(map[string]any)
		kind, name := firstString(block, "type"), firstString(block, "name")
		if kind == "tool_use" && tools.names[name] {
			return &mappedToolUnavailableError{"ordinary member returned a client tool call for a reserved server tool"}
		}
		if kind == "server_tool_use" && tools.names[name] {
			uses[firstString(block, "id")] = name
		}
		if kind == "web_search_tool_result" || kind == "code_execution_tool_result" || kind == "bash_code_execution_tool_result" || kind == "text_editor_code_execution_tool_result" {
			if block["content"] != nil {
				results[firstString(block, "tool_use_id")] = kind
			}
		}
	}
	completed := map[string]bool{}
	for id, name := range uses {
		expected := name + "_tool_result"
		if id == "" || results[id] != expected {
			return &mappedToolUnavailableError{"ordinary member omitted the reserved server-tool result"}
		}
		completed[name], completed["*"] = true, true
		if name == "bash_code_execution" || name == "text_editor_code_execution" {
			completed["code_execution"] = true
		}
	}
	for name, required := range tools.required {
		if required && !completed[name] {
			return &mappedToolUnavailableError{"ordinary member did not perform the required server tool"}
		}
	}
	return nil
}
