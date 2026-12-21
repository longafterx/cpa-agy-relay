package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

func newClientCall(index int, name string, args json.RawMessage) toolcall.Call {
	return toolcall.Call{ID: MCPCallPrefix + mcpSecret(16), Index: index, Type: "function",
		Function: toolcall.Function{Name: name, Arguments: string(args)}}
}

// Validate the entire envelope before publishing any child. In particular a
// wrapper has no authority to call built-ins or tools filtered by tool_choice.
func (c mcpCatalog) expand(name string, args json.RawMessage) ([]toolcall.Call, error) {
	if !c.exposed(name) {
		return nil, errors.New("unknown client tool")
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	if args[0] != '{' || !json.Valid(args) {
		return nil, errors.New("tool arguments must be an object")
	}
	if name != c.wrapper {
		return []toolcall.Call{newClientCall(0, c.names[name], args)}, nil
	}
	var envelope struct {
		Calls []struct {
			Name      string
			Arguments json.RawMessage
		}
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if dec.Decode(&envelope) != nil || len(envelope.Calls) == 0 || len(envelope.Calls) > c.limit || (c.tier != catalogWrapped && len(envelope.Calls) < 2) {
		return nil, errors.New("invalid client tool batch or size")
	}
	calls := make([]toolcall.Call, len(envelope.Calls))
	for i, child := range envelope.Calls {
		t, ok := c.targets[child.Name]
		client := c.names[child.Name]
		if !ok || child.Name == c.wrapper || (len(calls) > 1 && client == searchToolName) {
			return nil, fmt.Errorf("calls[%d] is unavailable in this batch", i)
		}
		if !validMCPArguments(t, child.Arguments) {
			return nil, fmt.Errorf("calls[%d] arguments do not match the client schema", i)
		}
		calls[i] = newClientCall(i, client, child.Arguments)
	}
	return calls, nil
}

// Only local schema references are allowed. UseNumber avoids rounding client
// IDs and enum values. Validation does not modify the original arguments.
func validMCPArguments(t mcpTool, raw json.RawMessage) bool {
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&obj) != nil || obj == nil {
		return false
	}
	s, err := json.Marshal(t.InputSchema)
	if err != nil {
		return false
	}
	compiler := jsonschema.NewCompiler()
	compiler.LoadURL = func(string) (io.ReadCloser, error) {
		return nil, errors.New("external schema references are unsupported")
	}
	const doc = "https://agy-relay.invalid/client-tool"
	if compiler.AddResource(doc, bytes.NewReader(s)) != nil {
		return false
	}
	schema, err := compiler.Compile(doc)
	return err == nil && schema.Validate(obj) == nil
}

// Trailing tool outputs belong to one outstanding MCP invocation. Completed
// tool calls in older conversation history never influence routing.
func mcpContinuation(msgs []chatMessage) ([]chatMessage, error) {
	start := len(msgs)
	native := 0
	for start > 0 && strings.EqualFold(msgs[start-1].Role, "tool") {
		start--
		if strings.HasPrefix(msgs[start].ToolCallID, MCPCallPrefix) {
			native++
		}
	}
	if native == 0 {
		return nil, nil
	}
	if native != len(msgs)-start || native > MaxMCPBatchCalls {
		return nil, batchConflict()
	}
	return msgs[start:], nil
}

func batchConflict() error {
	return NewError(CodeRequestScoped, "return exactly one output per pending MCP call, together in one request", 409)
}

func (w *mcpWaiter) orderedResults(results []chatMessage) ([]chatMessage, error) {
	calls := w.call.calls
	if len(results) != len(calls) {
		return nil, batchConflict()
	}
	index := make(map[string]int, len(calls))
	for i, c := range calls {
		index[c.ID] = i
	}
	ordered := make([]chatMessage, len(calls))
	for _, m := range results {
		i, ok := index[m.ToolCallID]
		if !ok {
			return nil, batchConflict()
		}
		delete(index, m.ToolCallID)
		kind := w.turn.identities[calls[i].Function.Name].Kind
		expected := "function_call_output"
		switch kind {
		case "custom":
			expected = "custom_tool_call_output"
		case "tool_search":
			expected = "tool_search_output"
		}
		if m.outputKind != "" && m.outputKind != expected {
			return nil, batchConflict()
		}
		if _, err := mcpResultParts(m.Content); err != nil {
			return nil, err
		}
		ordered[i] = m
	}
	return ordered, nil
}

func resultLabel(i int, id string, count int) string {
	return fmt.Sprintf("calls[%d] call_id=%s result (%d blocks):", i, id, count)
}

func (w *mcpWaiter) resultContent(ordered []chatMessage) ([]map[string]any, string, error) {
	if !w.call.wrapped {
		content, err := nativeToolContent(ordered[0].Content)
		return content, "", err
	}
	// Label the original content blocks, including media and verbatim client
	// refusals, in the order the model supplied. Do not classify text as success.
	var out []map[string]any
	var index strings.Builder
	offset, media := 0, 0
	for i, m := range ordered {
		parts, err := nativeToolContent(m.Content)
		if err != nil {
			return nil, "", err
		}
		label := resultLabel(i, m.ToolCallID, len(parts))
		out = append(out, map[string]any{"type": "text", "text": label})
		out = append(out, parts...)
		// Even a child entirely inside a preview gap needs a visible offset.
		start, firstMedia := offset, media
		offset += len(label) + 1
		for _, part := range parts {
			if text, ok := part["text"].(string); ok {
				offset += len(text) + 1
			} else {
				media++
			}
		}
		fmt.Fprintf(&index, "calls[%d] offset=%d media=%d..%d (exclusive)\n", i, start, firstMedia, media)
	}
	return out, index.String(), nil
}
