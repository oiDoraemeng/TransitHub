package model_proxy

import (
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The official TS/OpenAPI response contract distinguishes a nullable field from
// an optional field. Python SDK defaults can hide missing nullable properties.
// Restore their presence using null for information the provider did not supply;
// never invent a service tier, cache breakdown, signature, or container ID.
// Reference: anthropic-sdk-typescript sdk-v0.112.1 Message/BetaMessage/Usage.
func completeAnthropicNonStreamMessage(raw []byte, context mappedResponseContext) ([]byte, error) {
	if gjson.GetBytes(raw, "type").String() != "message" ||
		!gjson.GetBytes(raw, "content").IsArray() || !gjson.GetBytes(raw, "usage").IsObject() {
		return raw, nil
	}
	paths := []string{
		"container", "stop_details",
		"usage.cache_creation", "usage.cache_creation_input_tokens", "usage.cache_read_input_tokens",
		"usage.inference_geo", "usage.output_tokens_details", "usage.server_tool_use", "usage.service_tier",
	}
	// A stop_sequence reason requires the actual sequence. Do not hide a missing
	// required value by manufacturing null in that case.
	if gjson.GetBytes(raw, "stop_reason").String() != "stop_sequence" {
		paths = append(paths, "stop_sequence")
	}
	if context.AnthropicBetas {
		paths = append(paths, "context_management", "diagnostics", "usage.iterations", "usage.speed")
	} else if context.AnthropicVersion == "2026-10-21" {
		// These fields also appear in the current stable response contract.
		paths = append(paths, "diagnostics", "usage.speed")
	}
	for index, block := range gjson.GetBytes(raw, "content").Array() {
		if block.Get("type").String() == "text" {
			paths = append(paths, "content."+strconv.Itoa(index)+".citations")
		}
	}
	for _, path := range paths {
		if gjson.GetBytes(raw, path).Exists() {
			continue
		}
		var err error
		raw, err = sjson.SetRawBytes(raw, path, []byte("null"))
		if err != nil {
			return nil, err
		}
	}
	return raw, nil
}

// A search result's page_age is required-but-nullable in the response contract,
// even though the corresponding request/history field is optional. Apply the
// same default to native JSON and SSE result blocks without touching state.
func completeAnthropicSearchResultFields(raw []byte) ([]byte, error) {
	var blocks []string
	switch gjson.GetBytes(raw, "type").String() {
	case "message":
		for index := range gjson.GetBytes(raw, "content").Array() {
			blocks = append(blocks, "content."+strconv.Itoa(index))
		}
	case "content_block_start":
		blocks = []string{"content_block"}
	}
	for _, path := range blocks {
		block := gjson.GetBytes(raw, path)
		if block.Get("type").String() != "web_search_tool_result" || !block.Get("content").IsArray() {
			continue
		}
		for index, result := range block.Get("content").Array() {
			if result.Get("type").String() != "web_search_result" || result.Get("page_age").Exists() {
				continue
			}
			var err error
			raw, err = sjson.SetRawBytes(raw, path+".content."+strconv.Itoa(index)+".page_age", []byte("null"))
			if err != nil {
				return nil, err
			}
		}
	}
	return raw, nil
}
