package model_proxy

import (
	"regexp"
	"strings"
)

var codeExecutionImperative = regexp.MustCompile(`(?i)^(?:please\s+)?(?:(?:write|create|generate)\b[^\n.!?]{0,96}?\band\s+)?(?:run|execute)\b`)
var codeExecutionToolImperative = regexp.MustCompile(`(?i)^(?:please\s+)?(?:use|call|invoke)\s+(?:the\s+)?(?:code[_ -]execution|bash[_ -]code[_ -]execution)(?:\s+tool)?\b`)
var codeExecutionObject = regexp.MustCompile(`(?i)\b(?:python|script|code|program|bash|shell)\b|代码|脚本|程序`)
var codeExecutionChineseImperative = regexp.MustCompile(`^(?:请|麻烦|帮我|现在|务必|必须|先|实际|直接)*(?:运行|执行)`)
var codeExecutionNegation = regexp.MustCompile(`(?i)\b(?:do\s+not|don't|never|without)\s+(?:actually\s+)?(?:run|running|execute|executing)\b|(?:不要|别|禁止|无需|不用)(?:实际)?(?:运行|执行)`)

// This is deliberately a narrow positive check, not a classifier for arbitrary
// prompt text. Only a direct imperative at the start of the current user turn
// can require execution with auto tool_choice. Read no system text, previous
// turns, attachments, tool_result payloads, code fences, or quoted examples.
func explicitlyRequestsCodeExecution(payload map[string]any) bool {
	messages, _ := payload["messages"].([]any)
	if len(messages) == 0 {
		return false
	}
	message, _ := messages[len(messages)-1].(map[string]any)
	if message["role"] != "user" {
		return false
	}
	var text string
	switch content := message["content"].(type) {
	case string:
		text = content
	case []any:
		var parts strings.Builder
		for _, entry := range content {
			block, _ := entry.(map[string]any)
			if block["type"] != "text" {
				return false
			}
			if parts.Len() < 512 {
				if parts.Len() > 0 {
					parts.WriteByte('\n')
				}
				part := firstString(block, "text")
				parts.WriteString(part[:min(len(part), 512-parts.Len())])
			}
		}
		text = parts.String()
	}
	text = strings.TrimSpace(text)
	// Restrict the verb and its object to the first instruction line. A later
	// quoted command or embedded example cannot introduce a requirement.
	line, _, _ := strings.Cut(text, "\n")
	if len(line) > 512 {
		line = line[:512]
	}
	if codeExecutionNegation.MatchString(line) {
		return false
	}
	if codeExecutionToolImperative.MatchString(line) {
		return true
	}
	return (codeExecutionImperative.MatchString(line) || codeExecutionChineseImperative.MatchString(line)) && codeExecutionObject.MatchString(line)
}
