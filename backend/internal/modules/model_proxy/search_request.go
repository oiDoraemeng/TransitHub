package model_proxy

import (
	"regexp"
	"strings"
)

var searchToolImperative = regexp.MustCompile(`(?i)^(?:please\s+)?(?:(?:you\s+)?must\s+)?(?:use|call|invoke)\s+(?:the\s+)?web[_ -]search(?:\s+tool)?\b`)
var searchImperative = regexp.MustCompile(`(?i)^(?:please\s+)?(?:perform|run|do)\s+(?:a\s+)?(?:web|internet)\s+search\b`)
var searchChineseImperative = regexp.MustCompile(`^(?:请|麻烦|帮我|现在|务必|必须|先|实际|直接)*(?:使用|调用)(?:\s*web_search|网络搜索|联网搜索)(?:工具)?`)
var searchNegation = regexp.MustCompile(`(?i)\b(?:do\s+not|don't|never|without)\s+(?:actually\s+)?(?:search|searching|browse|browsing|use|using|call|calling)\b|(?:不要|别|禁止|无需|不用)(?:实际)?(?:搜索|联网|使用|调用)`)
var searchExample = regexp.MustCompile(`(?i)\b(?:as\s+(?:an?\s+)?example|in\s+(?:an?\s+)?(?:example|sample))\b|举例|示例`)

// Only a direct current-user imperative can strengthen auto tool choice. Do
// not scan system prompts, history, quoted examples, attachments or tool output.
func explicitlyRequestsWebSearch(payload map[string]any) bool {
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
		var b strings.Builder
		for _, entry := range content {
			block, _ := entry.(map[string]any)
			if block["type"] != "text" {
				return false
			}
			if b.Len() < 512 {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				part := firstString(block, "text")
				b.WriteString(part[:min(len(part), 512-b.Len())])
			}
		}
		text = b.String()
	}
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if len(line) > 512 {
		line = line[:512]
	}
	return !searchNegation.MatchString(line) && !searchExample.MatchString(line) && (searchToolImperative.MatchString(line) || searchImperative.MatchString(line) || searchChineseImperative.MatchString(line))
}
