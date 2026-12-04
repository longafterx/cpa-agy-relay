package plugin

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

// agy reserves roughly 20k tokens for all native declarations. Leave room
// for its server prefixes and serialization, using the bridge's 3 bytes/token estimate.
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
			return c, pError(errorCodeRequestScoped, "MCP transport expects named Chat Completions function tools", http.StatusBadRequest)
		}
		f := spec.Function
		name := f.Name
		if !nativeToolName.MatchString(name) || strings.HasPrefix(name, "relay_alias_") {
			digest := sha256.Sum256([]byte(name))
			name = fmt.Sprintf("relay_alias_%x", digest[:12])
		}
		if _, exists := c.names[name]; exists {
			return c, pError(errorCodeRequestScoped, "duplicate MCP tool name: "+f.Name, 400)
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
	for _, limit := range []int{1024, 512, 256, 128, 64, 32, 0} {
		if c.fits() {
			return c, nil
		}
		for i := range c.tools {
			t := &c.tools[i]
			t.Description = shortDescription(t.Description, limit)
			trimSchemaDescriptions(t.InputSchema, limit/2)
		}
	}
	if !c.fits() {
		return c, pError(errorCodeRequestScoped, "MCP tool schemas exceed agy's catalog budget even without descriptions; reduce the tools or use acp_tool_transport: prompt", 413)
	}
	return c, nil
}

func (c mcpCatalog) fits() bool {
	b, _ := json.Marshal(c.tools)
	return len(b) <= mcpCatalogBytes
}

func shortDescription(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	if limit < 4 {
		return ""
	}
	n := limit - len("…")
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// Visit schema nodes only. Keys in properties, enum values and user examples are data.
func trimSchemaDescriptions(node map[string]any, limit int) {
	if d, ok := node["description"].(string); ok {
		if limit == 0 {
			delete(node, "description")
		} else {
			node["description"] = shortDescription(d, limit)
		}
	}
	for _, k := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"} {
		children, _ := node[k].(map[string]any)
		for _, v := range children {
			if child, ok := v.(map[string]any); ok {
				trimSchemaDescriptions(child, limit)
			}
		}
	}
	for _, k := range []string{"items", "prefixItems", "allOf", "anyOf", "oneOf", "additionalProperties", "contains", "propertyNames", "not", "if", "then", "else", "unevaluatedProperties", "unevaluatedItems", "additionalItems"} {
		switch child := node[k].(type) {
		case map[string]any:
			trimSchemaDescriptions(child, limit)
		case []any:
			for _, v := range child {
				if m, ok := v.(map[string]any); ok {
					trimSchemaDescriptions(m, limit)
				}
			}
		}
	}
}

// Limit the native catalog itself for named and disabled tool choices.
func requestedMCPCatalog(chat chatCompletionRequest) (mcpCatalog, bool, error) {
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
			return mcpCatalog{}, false, pError(errorCodeRequestScoped, "unknown tool_choice", 400)
		}
	case map[string]any:
		f, _ := choice["function"].(map[string]any)
		name, _ = f["name"].(string)
		if choice["type"] != "function" || name == "" {
			return mcpCatalog{}, false, pError(errorCodeRequestScoped, "invalid named tool_choice", 400)
		}
		required = true
	default:
		return mcpCatalog{}, false, pError(errorCodeRequestScoped, "invalid tool_choice", 400)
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
		return mcpCatalog{}, false, pError(errorCodeRequestScoped, "tool_choice requires a declared tool", 400)
	}
	c, err := makeMCPCatalog(chat.Tools)
	return c, required, err
}
