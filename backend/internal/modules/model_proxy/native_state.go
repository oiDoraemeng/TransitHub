package model_proxy

// Only recognized empty options are no-ops. Unknown fields, malformed values,
// container IDs, skills, edits and MCP connections still need a native member.
func nativeOptionHasState(key string, value any) bool {
	if value == nil {
		return false
	}
	switch key {
	case "container":
		if id, ok := value.(string); ok {
			return id != ""
		}
		if options, ok := value.(map[string]any); ok {
			for field, option := range options {
				switch field {
				case "id":
					if option != nil {
						if id, ok := option.(string); !ok || id != "" {
							return true
						}
					}
				case "skills":
					if option != nil {
						list, ok := option.([]any)
						if !ok || len(list) != 0 {
							return true
						}
					}
				default:
					return true
				}
			}
			return false
		}
	case "context_management":
		if options, ok := value.(map[string]any); ok {
			if len(options) == 0 {
				return false
			}
			if len(options) == 1 {
				if edits, ok := options["edits"].([]any); ok && len(edits) == 0 {
					return false
				}
			}
		}
	case "mcp_servers":
		if servers, ok := value.([]any); ok {
			return len(servers) != 0
		}
	}
	return true
}

func withoutEmptyNativeOptions(source map[string]any) map[string]any {
	var result map[string]any
	for _, key := range []string{"container", "context_management", "mcp_servers"} {
		if value, exists := source[key]; exists && !nativeOptionHasState(key, value) {
			if result == nil {
				result = make(map[string]any, len(source))
				for field, value := range source {
					result[field] = value
				}
			}
			delete(result, key)
		}
	}
	if result != nil {
		return result
	}
	return source
}

type nativeStateReasons uint16

const (
	nativeContainer nativeStateReasons = 1 << iota
	nativeContextManagement
	nativeMCPServers
	nativeRedactedThinking
	nativeServerToolHistory
	nativeFileReference
	nativeToolDefinition
)

func (r nativeStateReasons) names() []string {
	names := []string{}
	for _, item := range []struct {
		flag nativeStateReasons
		name string
	}{
		{nativeContainer, "container"}, {nativeContextManagement, "context_management"},
		{nativeMCPServers, "mcp_servers"}, {nativeRedactedThinking, "redacted_thinking"},
		{nativeServerToolHistory, "server_tool_history"}, {nativeFileReference, "document_file_reference"},
		{nativeToolDefinition, "native_tool_definition"},
	} {
		if r&item.flag != 0 {
			names = append(names, item.name)
		}
	}
	return names
}
