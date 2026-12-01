package model_proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// A formatting failure is distinct from failure to execute a server tool. It
// must never grant an unmatched request permission to use an enterprise member.
type structuredOutputError struct{ message string }

func (e *structuredOutputError) Error() string { return e.message }

type structuredRepairContextKey struct{}

func withStructuredRepair(incoming *http.Request) *http.Request {
	return incoming.WithContext(context.WithValue(incoming.Context(), structuredRepairContextKey{}, true))
}

// Some native-compatible providers silently ignore output_config. Keep that
// parameter intact and also explain its constraint to the same model. This is
// prompt-based compatibility, not native grammar-constrained decoding. Validate
// the actual final answer before any response bytes reach the caller.
func adaptNativeStructuredOutput(incoming *http.Request, body io.ReadCloser) (upstreamProtocolRequest, error) {
	facts, _ := incoming.Context().Value(requestCapabilitiesContextKey{}).(requestCapabilities)
	if incoming.URL.Path != "/v1/messages" || !facts.JSONSchema {
		return adaptMediaUpstreamProtocol(incoming, body)
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxMappedRequestBytes+1))
	body.Close()
	if err != nil {
		return upstreamProtocolRequest{}, err
	}
	if len(raw) > maxMappedRequestBytes {
		return upstreamProtocolRequest{}, mediaError("structured request exceeds 16 MiB")
	}
	var source map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&source); err != nil {
		return upstreamProtocolRequest{}, err
	}
	schema, err := compileMappedOutputSchema(source)
	if err != nil {
		return upstreamProtocolRequest{}, err
	}
	if schema == nil {
		return adaptMediaUpstreamProtocol(incoming, io.NopCloser(bytes.NewReader(raw)))
	}
	instruction := "Response format requirement: your final answer must be exactly one JSON value satisfying the JSON Schema below. Do not use Markdown fences or text outside JSON. Preserve factual accuracy. Tool calls may precede the final answer.\nJSON Schema:\n" + gjson.GetBytes(raw, "output_config.format.schema").Raw
	if repair, _ := incoming.Context().Value(structuredRepairContextKey{}).(bool); repair {
		instruction += "\nA previous attempt failed the response format check. Correct the JSON syntax, required fields, value types and constraints. Do not explain the correction outside the JSON value."
	}
	system := gjson.GetBytes(raw, "system")
	switch {
	case !system.Exists() || system.Type == gjson.Null:
		raw, err = sjson.SetBytes(raw, "system", instruction)
	case system.Type == gjson.String:
		raw, err = sjson.SetBytes(raw, "system", system.String()+"\n\n"+instruction)
	case system.IsArray():
		// Append only; preserve cache controls and all original request numbers.
		raw, err = sjson.SetBytes(raw, "system.-1", map[string]any{"type": "text", "text": instruction})
	default:
		return upstreamProtocolRequest{}, mediaError("system must be text or content blocks")
	}
	if err != nil {
		return upstreamProtocolRequest{}, err
	}
	request, err := adaptMediaUpstreamProtocol(incoming, io.NopCloser(bytes.NewReader(raw)))
	if err != nil {
		return upstreamProtocolRequest{}, err
	}
	if request.responseAdapter != nil {
		request.body.Close()
		return upstreamProtocolRequest{}, fmt.Errorf("native structured output cannot replace another protocol adapter")
	}
	request.maxResponseBytes = maxMappedResponseBytes
	checks := inspectOrdinaryServerTools(source)
	checks.schema = schema
	request.responseAdapter = func(response *http.Response) error {
		if err := checks.check(response); err != nil {
			return err
		}
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			response.Header.Set("X-TransitHub-Structured-Output", "prompt-and-validation")
		}
		return nil
	}
	return request, nil
}
