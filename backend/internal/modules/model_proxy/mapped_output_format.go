package model_proxy

// Claude output schemas are general JSON Schema. OpenAI strict output accepts
// a smaller subset, including closed objects with every property required.
// Keep the original schema for the existing response validator. When the schema
// cannot be sent unchanged as strict, the prompt and validator enforce it.
func mappedOutputFormat(schema any) map[string]any {
	root, ok := schema.(map[string]any)
	if ok && root["type"] == "object" && mappedStrictSchemaSupported(root, 0) {
		return map[string]any{"type": "json_schema", "name": "mapped_output", "strict": true, "schema": schema}
	}
	if ok && root["type"] == "object" {
		return map[string]any{"type": "json_object"}
	}
	return map[string]any{"type": "text"}
}

func mappedStrictSchemaSupported(schema map[string]any, depth int) bool {
	if depth > 64 {
		return false
	}
	for key := range schema {
		switch key {
		case "type", "properties", "required", "additionalProperties", "items", "$defs", "$ref", "anyOf", "enum", "const", "title", "description":
		default:
			return false
		}
	}
	object := schema["type"] == "object"
	if types, ok := schema["type"].([]any); ok {
		for _, typ := range types {
			object = object || typ == "object"
		}
	}
	if object {
		if closed, ok := schema["additionalProperties"].(bool); !ok || closed {
			return false
		}
		properties, _ := schema["properties"].(map[string]any)
		required, _ := schema["required"].([]any)
		if len(properties) != len(required) {
			return false
		}
		seen := make(map[string]bool, len(required))
		for _, value := range required {
			name, ok := value.(string)
			if _, exists := properties[name]; !ok || !exists || seen[name] {
				return false
			}
			seen[name] = true
		}
	}
	for _, key := range []string{"properties", "$defs"} {
		children, _ := schema[key].(map[string]any)
		for _, value := range children {
			child, ok := value.(map[string]any)
			if !ok || !mappedStrictSchemaSupported(child, depth+1) {
				return false
			}
		}
	}
	if value, exists := schema["items"]; exists {
		child, ok := value.(map[string]any)
		if !ok || !mappedStrictSchemaSupported(child, depth+1) {
			return false
		}
	}
	if children, ok := schema["anyOf"].([]any); ok {
		for _, value := range children {
			child, ok := value.(map[string]any)
			if !ok || !mappedStrictSchemaSupported(child, depth+1) {
				return false
			}
		}
	}
	return true
}
