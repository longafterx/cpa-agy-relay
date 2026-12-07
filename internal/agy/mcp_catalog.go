package agy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Conservative routing budget for the complete, serialized MCP tool list.
// Leave headroom for the prefixes and framing added by agy.
const mcpCatalogBytes = 18000 * 3

const mcpInstructions = "Use the client tools provided by the ide-tools MCP server. Call them as native functions. Only the client executes them. Answer from this conversation and their results.\n\n"

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema map[string]any  `json:"inputSchema"`
	Meta        map[string]bool `json:"_meta"`
}

type mcpCatalog struct {
	tools []mcpTool
	names map[string]string // agy name -> original client name
}

var nativeToolName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,47}$`)

func makeMCPCatalog(specs []json.RawMessage) (mcpCatalog, error) {
	c := mcpCatalog{tools: []mcpTool{}, names: map[string]string{}}
	for _, raw := range specs {
		var spec struct {
			Type     string
			Function struct {
				Name, Description string
				Parameters        map[string]any
			}
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&spec); err != nil || spec.Type != "function" || spec.Function.Name == "" {
			return c, NewError(CodeRequestScoped, "MCP transport expects named Chat Completions function tools", http.StatusBadRequest)
		}
		f := spec.Function
		name := f.Name
		if !nativeToolName.MatchString(name) || strings.HasPrefix(name, "relay_alias_") {
			digest := sha256.Sum256([]byte(name))
			name = fmt.Sprintf("relay_alias_%x", digest[:12])
		}
		if _, exists := c.names[name]; exists {
			return c, NewError(CodeRequestScoped, "duplicate MCP tool name: "+f.Name, 400)
		}
		c.names[name] = f.Name
		if f.Parameters == nil {
			f.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		desc := f.Description
		if name != f.Name {
			desc = f.Name + " — " + desc
		}
		c.tools = append(c.tools, mcpTool{Name: name, Description: desc, InputSchema: f.Parameters, Meta: map[string]bool{"antigravity/alwaysLoad": true}})
	}
	return c, nil
}

func (c mcpCatalog) fits() bool {
	b, err := json.Marshal(c.tools)
	return err == nil && len(b) <= mcpCatalogBytes
}

// Select the original definitions allowed by tool_choice before sizing their MCP representation.
func requestedMCPCatalog(chat *chatCompletionRequest) (mcpCatalog, bool, error) {
	var name string
	required := false
	switch choice := chat.ToolChoice.(type) {
	case nil:
	case string:
		switch choice {
		case "auto":
		case "none":
			chat.Tools = nil
		case "required":
			required = true
		default:
			return mcpCatalog{}, false, NewError(CodeRequestScoped, "unknown tool_choice", 400)
		}
	case map[string]any:
		f, _ := choice["function"].(map[string]any)
		name, _ = f["name"].(string)
		if choice["type"] != "function" || name == "" {
			return mcpCatalog{}, false, NewError(CodeRequestScoped, "invalid named tool_choice", 400)
		}
		required = true
	default:
		return mcpCatalog{}, false, NewError(CodeRequestScoped, "invalid tool_choice", 400)
	}
	if name != "" {
		var selected []json.RawMessage
		for _, raw := range chat.Tools {
			var tool struct{ Function struct{ Name string } }
			if json.Unmarshal(raw, &tool) == nil && tool.Function.Name == name {
				selected = append(selected, raw)
			}
		}
		chat.Tools = selected
	}
	if required && len(chat.Tools) == 0 {
		return mcpCatalog{}, false, NewError(CodeRequestScoped, "tool_choice requires a declared tool", 400)
	}
	c, err := makeMCPCatalog(chat.Tools)
	return c, required, err
}
