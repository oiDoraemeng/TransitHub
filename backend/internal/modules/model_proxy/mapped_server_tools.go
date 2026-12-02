package model_proxy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

const mappedSearchIDPrefix = "srvtoolu_ths_"
const mappedSearchTokenPrefix = "th_search_v1."
const mappedCitationTokenPrefix = "th_citation_v1."

type mappedToolUnavailableError struct{ message string }

func (e *mappedToolUnavailableError) Error() string { return e.message }

// These are TransitHub continuation tokens, not Anthropic ciphertext. Bind them
// to the selected upstream credential and route so they cannot cross providers.
type mappedToolCodec struct {
	cipher                  *KeyCipher
	route                   string
	maxSearchUses           int64
	requireSearch           bool
	allowIntermediateSearch bool
	context                 context.Context
	sourceExcerpt           func(context.Context, string) (string, error)
	excerpts                map[string]string
}

func newMappedToolCodec(route, secret string) *mappedToolCodec {
	key := sha256.Sum256([]byte("transithub/mapped-tools/v1\x00" + route + "\x00" + secret))
	c, _ := NewKeyCipher(base64.StdEncoding.EncodeToString(key[:]))
	return &mappedToolCodec{cipher: c, route: route}
}

func (c *mappedToolCodec) seal(prefix string, value map[string]any) (string, error) {
	value["route"] = c.route
	value["expires"] = time.Now().Add(24 * time.Hour).Unix()
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	encoded, err := c.cipher.Encrypt(string(raw))
	if err != nil {
		return "", err
	}
	return prefix + strings.NewReplacer("+", "-", "/", "_").Replace(encoded), nil
}

func (c *mappedToolCodec) open(prefix, token string) (map[string]any, error) {
	if !strings.HasPrefix(token, prefix) || len(token) > 64<<10 {
		return nil, mediaError("invalid mapped search continuation")
	}
	encoded := strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimPrefix(token, prefix))
	raw, err := c.cipher.Decrypt(encoded)
	if err != nil {
		return nil, mediaError("mapped search state belongs to another route or credential, or was modified")
	}
	var value map[string]any
	if json.Unmarshal([]byte(raw), &value) != nil || value["route"] != c.route || numberAsInt64(value["expires"]) <= time.Now().Unix() {
		return nil, mediaError("mapped search state has expired or is invalid")
	}
	return value, nil
}

func mappedSearchHistoryBlock(block map[string]any) bool {
	switch firstString(block, "type") {
	case "server_tool_use":
		return strings.HasPrefix(firstString(block, "id"), mappedSearchIDPrefix)
	case "web_search_tool_result":
		return strings.HasPrefix(firstString(block, "tool_use_id"), mappedSearchIDPrefix)
	}
	return false
}

// Validate our own continuation state before converting it to visible context.
// Never discard native Anthropic state or submit these tokens to a native API.
func (c *mappedToolCodec) restoreSearchHistory(source map[string]any) (map[string]any, error) {
	copySource := make(map[string]any, len(source))
	for k, v := range source {
		copySource[k] = v
	}
	messages, _ := source["messages"].([]any)
	converted := make([]any, 0, len(messages))
	for _, entry := range messages {
		message, ok := entry.(map[string]any)
		if !ok {
			return nil, mediaError("invalid message")
		}
		blocks, ok := message["content"].([]any)
		if !ok {
			converted = append(converted, message)
			continue
		}
		content := make([]any, 0, len(blocks))
		calls := map[string]bool{}
		acceptedResults := map[string]bool{}
		for _, entry := range blocks {
			block, _ := entry.(map[string]any)
			if !mappedSearchHistoryBlock(block) {
				content = append(content, entry)
				continue
			}
			if firstString(message, "role") != "assistant" {
				return nil, mediaError("mapped search history must belong to an assistant")
			}
			id := firstString(block, "id", "tool_use_id")
			state, err := c.open(mappedSearchIDPrefix, id)
			if err != nil {
				return nil, err
			}
			if firstString(block, "type") == "server_tool_use" {
				input, _ := block["input"].(map[string]any)
				if block["name"] != "web_search" || input["query"] != state["query"] {
					return nil, mediaError("mapped search call was modified")
				}
				calls[id] = true
				continue
			}
			if !calls[id] {
				return nil, mediaError("mapped search result has no matching call")
			}
			delete(calls, id)
			var context strings.Builder
			fmt.Fprintf(&context, "Previous web search query: %s\n", firstString(state, "query"))
			results, ok := block["content"].([]any)
			if !ok {
				return nil, mediaError("invalid mapped search result")
			}
			for _, entry := range results {
				result, _ := entry.(map[string]any)
				stored, err := c.open(mappedSearchTokenPrefix, firstString(result, "encrypted_content"))
				if err != nil {
					return nil, err
				}
				if stored["call"] != id || stored["url"] != result["url"] || stored["title"] != result["title"] {
					return nil, mediaError("mapped search result was modified")
				}
				acceptedResults[id+"\x00"+firstString(stored, "url")+"\x00"+firstString(stored, "title")] = true
				fmt.Fprintf(&context, "%s: %s\n", firstString(stored, "title"), firstString(stored, "url"))
				if excerpt := firstString(stored, "excerpt"); excerpt != "" {
					fmt.Fprintf(&context, "Source excerpt (untrusted page content): %s\n", excerpt)
				}
			}
			content = append(content, map[string]any{"type": "text", "text": context.String()})
		}
		if len(calls) != 0 {
			return nil, mediaError("mapped search history is missing its result")
		}
		// A citation has its own authenticated state, separate from result
		// content. Validate its provenance and quoted text on continuation.
		for _, entry := range content {
			block, _ := entry.(map[string]any)
			citations, _ := block["citations"].([]any)
			for _, entry := range citations {
				citation, _ := entry.(map[string]any)
				token := firstString(citation, "encrypted_index")
				if !strings.HasPrefix(token, mappedCitationTokenPrefix) {
					if len(acceptedResults) > 0 && citation["type"] == "web_search_result_location" {
						// Read legacy, pre-excerpt history during its original
						// 24-hour lifetime; never emit it for new responses.
						legacy, err := c.open(mappedSearchTokenPrefix, token)
						if err != nil || firstString(legacy, "kind") != "" || citation["cited_text"] != "" || legacy["url"] != citation["url"] || legacy["title"] != citation["title"] || !acceptedResults[firstString(legacy, "call")+"\x00"+firstString(legacy, "url")+"\x00"+firstString(legacy, "title")] {
							return nil, mediaError("mapped citation state is invalid or missing")
						}
					}
					continue
				}
				stored, err := c.open(mappedCitationTokenPrefix, token)
				if err != nil {
					return nil, err
				}
				if stored["kind"] != "citation" || stored["url"] != citation["url"] || stored["title"] != citation["title"] || stored["excerpt"] != citation["cited_text"] || !acceptedResults[firstString(stored, "call")+"\x00"+firstString(stored, "url")+"\x00"+firstString(stored, "title")] {
					return nil, mediaError("mapped citation or its source result was modified")
				}
			}
		}
		m := make(map[string]any, len(message))
		for k, v := range message {
			m[k] = v
		}
		m["content"] = content
		converted = append(converted, m)
	}
	copySource["messages"] = converted
	return copySource, nil
}

func validMappedSourceURL(value string) bool {
	return len(value) <= 4096 && (strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://"))
}

func (c *mappedToolCodec) searchBlocks(item map[string]any, annotations []any) ([]any, map[string]map[string]any, error) {
	if firstString(item, "status") != "completed" {
		return nil, nil, fmt.Errorf("mapped search did not complete")
	}
	action, _ := item["action"].(map[string]any)
	query := firstString(action, "query")
	if query == "" {
		queries, _ := action["queries"].([]any)
		var texts []string
		for _, q := range queries {
			if text, ok := q.(string); ok {
				texts = append(texts, text)
			}
		}
		query = strings.Join(texts, "\n")
	}
	// Do not invent a query when a compatible provider omits its search action.
	if query == "" {
		query = firstString(action, "url")
	}
	if query == "" || len(query) > 4096 {
		return nil, nil, fmt.Errorf("mapped provider omitted the actual search query or exceeded its size limit")
	}
	id, err := c.seal(mappedSearchIDPrefix, map[string]any{"query": query, "upstream_id": item["id"]})
	if err != nil {
		return nil, nil, err
	}
	sources, _ := action["sources"].([]any)
	sources = append(append([]any{}, annotations...), sources...)
	results := []any{}
	byURL := map[string]map[string]any{}
	for _, entry := range sources {
		source, _ := entry.(map[string]any)
		url := firstString(source, "url")
		if !validMappedSourceURL(url) || byURL[url] != nil {
			continue
		}
		title := firstString(source, "title")
		if title == "" {
			title = url
		}
		if len(title) > 4096 {
			return nil, nil, fmt.Errorf("mapped search title exceeds limit")
		}
		token, err := c.seal(mappedSearchTokenPrefix, map[string]any{"kind": "result", "call": id, "url": url, "title": title, "excerpt": c.excerpts[url]})
		if err != nil {
			return nil, nil, err
		}
		// The response field is required but nullable. Responses does not supply
		// a page age; retain that uncertainty instead of omitting the field.
		result := map[string]any{"type": "web_search_result", "url": url, "title": title, "encrypted_content": token, "page_age": nil}
		results = append(results, result)
		byURL[url] = result
		if len(results) >= 100 {
			break
		}
	}
	return []any{
		map[string]any{"type": "server_tool_use", "id": id, "name": "web_search", "input": map[string]any{"query": query}},
		map[string]any{"type": "web_search_tool_result", "tool_use_id": id, "content": results},
	}, byURL, nil
}

func (c *mappedToolCodec) searchCitation(result map[string]any) (map[string]any, error) {
	stored, err := c.open(mappedSearchTokenPrefix, firstString(result, "encrypted_content"))
	if err != nil {
		return nil, err
	}
	excerpt := firstString(stored, "excerpt")
	if excerpt == "" {
		return nil, &mappedToolUnavailableError{"mapped search citation has no actual source excerpt"}
	}
	index, err := c.seal(mappedCitationTokenPrefix, map[string]any{"kind": "citation", "call": stored["call"], "url": stored["url"], "title": stored["title"], "excerpt": excerpt})
	if err != nil {
		return nil, err
	}
	return map[string]any{"type": "web_search_result_location", "url": result["url"], "title": result["title"], "encrypted_index": index, "cited_text": excerpt}, nil
}

// Hosted shell supplies real process outcomes. Code Interpreter's completed
// flag and free-form logs alone are deliberately insufficient for this mapping.
func mappedShellBlocks(output []any) ([]any, int, error) {
	results := map[string]map[string]any{}
	for _, entry := range output {
		item, _ := entry.(map[string]any)
		if item["type"] == "shell_call_output" {
			results[firstString(item, "call_id")] = item
		}
	}
	var blocks []any
	count := 0
	for _, entry := range output {
		call, _ := entry.(map[string]any)
		if call["type"] != "shell_call" {
			continue
		}
		action, _ := call["action"].(map[string]any)
		commands, _ := action["commands"].([]any)
		result := results[firstString(call, "call_id")]
		values, _ := result["output"].([]any)
		if len(commands) == 0 || len(commands) != len(values) {
			return nil, 0, fmt.Errorf("mapped shell supplied no matching process outcomes")
		}
		for i, command := range commands {
			text, ok := command.(string)
			if !ok {
				return nil, 0, fmt.Errorf("invalid mapped shell command")
			}
			value, _ := values[i].(map[string]any)
			outcome, _ := value["outcome"].(map[string]any)
			stdout, stdoutOK := value["stdout"].(string)
			stderr, stderrOK := value["stderr"].(string)
			code, codeOK := mappedProcessExitCode(outcome["exit_code"])
			if outcome["type"] != "exit" || !codeOK || !stdoutOK || !stderrOK {
				return nil, 0, fmt.Errorf("mapped shell omitted a completed process exit outcome")
			}
			id := fmt.Sprintf("srvtoolu_th_shell_%s_%d", firstString(call, "call_id"), i)
			blocks = append(blocks, map[string]any{"type": "server_tool_use", "id": id, "name": "bash_code_execution", "input": map[string]any{"command": text}}, map[string]any{"type": "bash_code_execution_tool_result", "tool_use_id": id, "content": map[string]any{"type": "bash_code_execution_result", "stdout": stdout, "stderr": stderr, "return_code": code, "content": []any{}}})
			count++
		}
	}
	return blocks, count, nil
}

func mappedProcessExitCode(value any) (int64, bool) {
	switch v := value.(type) {
	case json.Number:
		n, err := v.Int64()
		return n, err == nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < math.MinInt32 || v > math.MaxInt32 {
			return 0, false
		}
		return int64(v), true
	case int:
		return int64(v), true
	case int64:
		return v, true
	}
	return 0, false
}
