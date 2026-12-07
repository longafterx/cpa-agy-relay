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
			Type              string
			Name, Description string
			Parameters        map[string]any
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&spec); err != nil || spec.Type != "function" || spec.Name == "" {
			return c, NewError(CodeRequestScoped, "MCP transport expects named function tools", http.StatusBadRequest)
		}
		name := spec.Name
		if !nativeToolName.MatchString(name) || strings.HasPrefix(name, "relay_alias_") {
			digest := sha256.Sum256([]byte(name))
			name = fmt.Sprintf("relay_alias_%x", digest[:12])
		}
		if _, exists := c.names[name]; exists {
			return c, NewError(CodeRequestScoped, "duplicate MCP tool name: "+spec.Name, 400)
		}
		c.names[name] = spec.Name
		if spec.Parameters == nil {
			spec.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		desc := spec.Description
		if name != spec.Name {
			desc = spec.Name + " — " + desc
		}
		c.tools = append(c.tools, mcpTool{Name: name, Description: desc, InputSchema: spec.Parameters, Meta: map[string]bool{"antigravity/alwaysLoad": true}})
	}
	return c, nil
}

func (c mcpCatalog) fits() bool {
	b, err := json.Marshal(c.tools)
	return err == nil && len(b) <= mcpCatalogBytes
}
