package agy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

func (t *turnRequest) setFormat(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var f struct {
		Type   string
		Schema json.RawMessage
	}
	if json.Unmarshal(raw, &f) != nil {
		return inputError("invalid text.format")
	}
	switch f.Type {
	case "text":
		return nil
	case "json_object":
	case "json_schema":
		if len(f.Schema) == 0 {
			return inputError("text.format.schema is required")
		}
		compiler := jsonschema.NewCompiler()
		compiler.LoadURL = func(string) (io.ReadCloser, error) {
			return nil, fmt.Errorf("external schema references are unsupported")
		}
		const document = "https://agy-relay.invalid/response-schema"
		if err := compiler.AddResource(document, bytes.NewReader(f.Schema)); err != nil {
			return inputError("invalid text.format.schema: " + err.Error())
		}
		schema, err := compiler.Compile(document)
		if err != nil {
			return inputError("invalid text.format.schema: " + err.Error())
		}
		t.schema = schema
	default:
		return inputError("unsupported text.format.type " + f.Type)
	}
	t.jsonOutput = true
	t.format = raw
	return nil
}

func (t turnRequest) validateAnswer(result agyResult) error {
	if result.incomplete {
		return nil
	}
	if t.requiredTool && len(result.toolCalls) == 0 {
		return NewError(CodeRequestScoped, "agy completed without the required tool call", 502)
	}
	identities := result.identities
	if identities == nil {
		identities = t.identities
	}
	for _, call := range result.toolCalls {
		if identities[call.Function.Name].Kind == "custom" || identities[call.Function.Name].Kind == "tool_search" {
			if _, err := responseCall(call, identities[call.Function.Name]); err != nil {
				return err
			}
		}
	}
	if t.maxOutput > 0 && result.Usage.OutputTokens > t.maxOutput {
		return NewError(CodeRequestScoped, "agy exceeded max_output_tokens", 502)
	}
	if t.parallel != nil && !*t.parallel && len(result.toolCalls) > 1 {
		return NewError(CodeRequestScoped, "agy returned multiple calls with parallel_tool_calls disabled", 502)
	}
	if len(result.toolCalls) > 0 || !t.jsonOutput {
		return nil
	}
	if !json.Valid([]byte(result.Response)) {
		return NewError(CodeRequestScoped, "agy returned invalid JSON for text.format", 502)
	}
	var value any
	dec := json.NewDecoder(bytes.NewBufferString(result.Response))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return NewError(CodeRequestScoped, "invalid JSON output", 502)
	}
	if t.schema != nil {
		if err := t.schema.Validate(value); err != nil {
			return NewError(CodeRequestScoped, "agy output does not match text.format.schema", 502)
		}
	} else if _, ok := value.(map[string]any); !ok {
		return NewError(CodeRequestScoped, "agy output is not a JSON object", 502)
	}
	return nil
}
