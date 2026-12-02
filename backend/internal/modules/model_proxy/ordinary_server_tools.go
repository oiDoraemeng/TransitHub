package model_proxy

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Inspect only reserved server tools, never client functions or prompt words.
// Buffer before forwarding so a failed tool call cannot leak a partial answer
// before a different member handles the same request. Successful bytes survive.
type ordinaryServerTools struct {
	names             map[string]bool
	required          map[string]bool
	clientNames       map[string]bool
	allowIntermediate bool
	schema            *jsonschema.Schema
}

var ordinaryToolResponseSlots = make(chan struct{}, 8)

func inspectOrdinaryServerTools(payload map[string]any) ordinaryServerTools {
	result := ordinaryServerTools{names: map[string]bool{}, required: map[string]bool{}}
	result.clientNames = map[string]bool{}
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
			result.clientNames[name] = name != ""
		}
	}
	choice, _ := payload["tool_choice"].(map[string]any)
	if firstString(choice, "type") == "tool" && result.names[firstString(choice, "name")] {
		result.required[firstString(choice, "name")] = true
	} else if firstString(choice, "type") == "any" && !clientTools {
		// Any one of the declared server tools suffices.
		result.required["*"] = len(result.names) > 0
	} else if (choice == nil || firstString(choice, "type") == "auto") && result.names["code_execution"] && explicitlyRequestsCodeExecution(payload) {
		// Auto tool choice does not make a plain-text answer an executed script.
		// Only a direct instruction in the current user message adds this
		// requirement; declarations, code examples and quoted tool data do not.
		result.required["code_execution"] = true
		result.allowIntermediate = true
	}
	if (choice == nil || firstString(choice, "type") == "auto") && result.names["web_search"] && explicitlyRequestsWebSearch(payload) {
		result.required["web_search"] = true
		result.allowIntermediate = true
	}
	return result
}

func (tools ordinaryServerTools) check(response *http.Response) error {
	if len(tools.names) == 0 && tools.schema == nil || response == nil || response.StatusCode < 200 || response.StatusCode >= 300 {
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
	stopReason := ""
	// Text deltas may split an XML tool invocation at any byte boundary. Keep
	// each text block separate so quoted fragments from unrelated blocks cannot
	// accidentally become an attempted call.
	texts := map[int]*strings.Builder{}
	appendText := func(index int, text string) {
		if text == "" {
			return
		}
		if texts[index] == nil {
			texts[index] = &strings.Builder{}
		}
		texts[index].WriteString(text)
	}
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
					if block["type"] == "text" {
						appendText(int(numberAsInt64(data["index"])), firstString(block, "text"))
					}
				}
			case "content_block_delta":
				delta, _ := data["delta"].(map[string]any)
				if delta["type"] == "text_delta" {
					appendText(int(numberAsInt64(data["index"])), firstString(delta, "text"))
				}
				if delta["type"] == "citations_delta" {
					// Inspect citations without rewriting any of the original SSE.
					content = append(content, map[string]any{"type": "text", "citations": []any{delta["citation"]}})
				}
			case "message_start":
				if message, ok := data["message"].(map[string]any); ok {
					if blocks, ok := message["content"].([]any); ok {
						content = append(content, blocks...)
						for index, entry := range blocks {
							block, _ := entry.(map[string]any)
							if block["type"] == "text" {
								appendText(index, firstString(block, "text"))
							}
						}
					}
				}
			case "message_stop":
				terminal = true
			case "message_delta":
				delta, _ := data["delta"].(map[string]any)
				stopReason = firstString(delta, "stop_reason")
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
		stopReason = firstString(message, "stop_reason")
		for index, entry := range content {
			block, _ := entry.(map[string]any)
			if block["type"] == "text" {
				appendText(index, firstString(block, "text"))
			}
		}
	}
	restore(raw.Bytes())
	if errorEvent {
		return nil
	}
	for _, text := range texts {
		if tools.unexecutedXMLCalls(text.String()) {
			return &mappedToolUnavailableError{"ordinary member emitted reserved server-tool invocations as text without execution"}
		}
	}
	if tools.names["web_search"] && ordinaryPlaintextSearchEnvelope(content, texts) {
		return &mappedToolUnavailableError{"ordinary web search returned the known plaintext search envelope without native continuation state"}
	}
	uses, results := map[string]string{}, map[string]string{}
	clientPending := false
	for _, entry := range content {
		block, _ := entry.(map[string]any)
		kind, name := firstString(block, "type"), firstString(block, "name")
		if kind == "tool_use" && tools.names[name] {
			return &mappedToolUnavailableError{"ordinary member returned a client tool call for a reserved server tool"}
		}
		if kind == "tool_use" && tools.clientNames[name] && stopReason == "tool_use" {
			clientPending = true
		}
		if kind == "server_tool_use" && tools.names[name] {
			uses[firstString(block, "id")] = name
		}
		if kind == "web_search_tool_result" || kind == "code_execution_tool_result" || kind == "bash_code_execution_tool_result" || kind == "text_editor_code_execution_tool_result" {
			if block["content"] != nil {
				if tools.names[strings.TrimSuffix(kind, "_tool_result")] {
					if err := validateOrdinaryServerToolResult(kind, block["content"]); err != nil {
						return err
					}
				}
				results[firstString(block, "tool_use_id")] = kind
			}
		}
		if kind == "text" && tools.names["web_search"] {
			if citations, ok := block["citations"].([]any); ok {
				for _, entry := range citations {
					citation, _ := entry.(map[string]any)
					if citation["type"] == "web_search_result_location" &&
						(!stringField(citation, "url", false) || !stringField(citation, "title", true) ||
							!stringField(citation, "encrypted_index", false) || !stringField(citation, "cited_text", true)) {
						return &mappedToolUnavailableError{"ordinary web search omitted required citation fields"}
					}
				}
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
		if tools.allowIntermediate && clientPending {
			continue
		}
		if required && !completed[name] {
			return &mappedToolUnavailableError{"ordinary member did not perform the required server tool"}
		}
	}
	if tools.schema != nil && stopReason == "" {
		return &structuredOutputError{"native structured response has no completion stop reason"}
	}
	if tools.schema != nil && stopReason == "end_turn" {
		indexes := make([]int, 0, len(texts))
		for index := range texts {
			indexes = append(indexes, index)
		}
		sort.Ints(indexes)
		var final strings.Builder
		for _, index := range indexes {
			final.WriteString(texts[index].String())
		}
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(final.String()))
		if err != nil {
			return &structuredOutputError{"native member's final structured output is not JSON"}
		}
		if err := tools.schema.Validate(value); err != nil {
			// Do not log validation errors containing the user's output/schema.
			return &structuredOutputError{"native member's final output violates the requested JSON Schema"}
		}
	}
	return nil
}

// Positive identification of the recorded legacy adapter's exact wire shape:
// its encrypted_content is printed verbatim as the excerpt in its numbered
// "Search results for" answer. This is not a length/alphabet/prefix heuristic
// for arbitrary native ciphertext. A source link alone or absent citations is
// not sufficient evidence; real search results can legitimately go uncited.
func ordinaryPlaintextSearchEnvelope(content []any, texts map[int]*strings.Builder) bool {
	for _, entry := range content {
		block, _ := entry.(map[string]any)
		if block["type"] != "web_search_tool_result" {
			continue
		}
		results, _ := block["content"].([]any)
		for index, entry := range results {
			result, _ := entry.(map[string]any)
			excerpt := firstString(result, "encrypted_content")
			if excerpt == "" || firstString(result, "url") == "" {
				continue
			}
			item := fmt.Sprintf("\n%d. **%s**\n   %s\n   Source: %s\n\n", index+1, firstString(result, "title"), excerpt, firstString(result, "url"))
			for _, text := range texts {
				if strings.HasPrefix(text.String(), "Search results for \"") && strings.Contains(text.String(), item) {
					return true
				}
			}
		}
	}
	return false
}

// Only an entire text block made of invocation envelopes is evidence. Ordinary
// prose, fenced examples, malformed XML, and client function names are ignored.
// Never execute this text or turn it into a fabricated server_tool_use block.
func (tools ordinaryServerTools) unexecutedXMLCalls(text string) bool {
	if !strings.HasPrefix(strings.TrimSpace(text), "<function_calls>") {
		return false
	}
	decoder := xml.NewDecoder(strings.NewReader(text))
	calls := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return calls > 0
		}
		if err != nil {
			return false
		}
		switch token := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(token)) != "" {
				return false
			}
		case xml.StartElement:
			if token.Name.Local != "function_calls" || token.Name.Space != "" {
				return false
			}
			var envelope struct {
				Invokes []struct {
					Name string `xml:"name,attr"`
				} `xml:"invoke"`
			}
			if decoder.DecodeElement(&envelope, &token) != nil || len(envelope.Invokes) == 0 {
				return false
			}
			for _, invoke := range envelope.Invokes {
				reserved := tools.names[invoke.Name] ||
					tools.names["code_execution"] && reservedToolVersion(invoke.Name, "code_execution_") ||
					tools.names["web_search"] && reservedToolVersion(invoke.Name, "web_search_")
				if !reserved {
					return false
				}
				calls++
			}
		default:
			return false
		}
	}
}

func stringField(value map[string]any, key string, emptyOK bool) bool {
	text, ok := value[key].(string)
	return ok && (emptyOK || text != "")
}

func validateOrdinaryServerToolResult(kind string, value any) error {
	invalid := func(message string) error { return &mappedToolUnavailableError{message} }
	if result, ok := value.(map[string]any); ok && result["type"] == kind+"_error" && stringField(result, "error_code", false) {
		// Tool errors, including quota/transient errors, are real results. Do not
		// relabel them as missing capability or change their retry policy.
		return nil
	}
	switch kind {
	case "web_search_tool_result":
		results, ok := value.([]any)
		if !ok {
			return invalid("ordinary web search returned an invalid result list")
		}
		for _, entry := range results {
			result, _ := entry.(map[string]any)
			if result["type"] != "web_search_result" || !stringField(result, "url", false) ||
				!stringField(result, "title", true) || !stringField(result, "encrypted_content", false) {
				return invalid("ordinary web search omitted required result fields")
			}
			// The observed legacy Kiro adapter puts base64-encoded plaintext in
			// this field. It is not authenticated encrypted continuation state.
			// Reject only that known wire variant; native opaque strings have no
			// documented prefix or length that we can otherwise validate here.
			if token := firstString(result, "encrypted_content"); strings.HasPrefix(token, "krs1:") {
				plain, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(token, "krs1:"))
				if err == nil && len(plain) > 0 && utf8.Valid(plain) {
					return invalid("ordinary web search returned legacy plaintext continuation state instead of encrypted search state")
				}
			}
		}
	case "bash_code_execution_tool_result":
		result, _ := value.(map[string]any)
		_, codeOK := mappedProcessExitCode(result["return_code"])
		_, filesOK := result["content"].([]any)
		if result["type"] != "bash_code_execution_result" || !stringField(result, "stdout", true) ||
			!stringField(result, "stderr", true) || !codeOK || !filesOK {
			return invalid("ordinary code execution omitted process output or exit status")
		}
	}
	return nil
}
