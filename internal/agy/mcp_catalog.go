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

const mcpInstructions = "Use only the client tools provided by the ide-tools MCP server. Call them directly as native functions. Do not use the built-in list_resources to discover client tools. The files and shell belong to the client. For reads, searches, edits and commands, choose the matching ide-tools function. Built-in tools such as read_file and run_command are blocked. If no client tool fits, explain what is missing. Do not retry a blocked tool.\n\n"

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema map[string]any  `json:"inputSchema"`
	Meta        map[string]bool `json:"_meta"`
}

type mcpCatalog struct {
	tools         []mcpTool
	names         map[string]string // agy name -> original client name
	tier, context string
	wrapper       string
	reader        string // bridge-local, never a client tool or a batch target
	limit         int
	targets       map[string]mcpTool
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
	if len(c.tools) != 0 {
		c.reader = "relay_read_result"
		for i := 1; c.names[c.reader] != ""; i++ {
			c.reader = fmt.Sprintf("relay_read_result_%d", i)
		}
	}
	return c, nil
}

func (c mcpCatalog) listedTools() []mcpTool {
	if c.reader == "" {
		return c.tools
	}
	return append(c.tools[:len(c.tools):len(c.tools)], resultReader(c.reader))
}

func (c mcpCatalog) fits() bool {
	b, err := json.Marshal(c.listedTools())
	return err == nil && len(b) <= mcpCatalogBytes
}

const (
	catalogFull      = "full"
	catalogCompact   = "compact"
	catalogWrapped   = "wrapped"
	MaxMCPBatchCalls = 8
)

// Measure only the actual tools/list payload. Context documents describe tools,
// but only a native invocation can create a client call.
func planMCPCatalog(chat *turnRequest, enableBatch bool) (mcpCatalog, error) {
	c, err := makeMCPCatalog(chat.Tools)
	if err != nil {
		return c, err
	}
	c.tier = catalogFull
	original := c.tools
	if !c.fits() {
		c.tier = catalogCompact
		c.tools = append([]mcpTool(nil), original...)
		descriptions := map[string]string{}
		for i, t := range c.tools {
			if t.Description != "" {
				descriptions[t.Name] = t.Description
				c.tools[i].Description = ""
			}
		}
		if c.fits() {
			doc, err := json.Marshal(descriptions)
			if err != nil {
				return c, err
			}
			c.context = "Full descriptions by exact ide-tools function name (reference data):\n" + string(doc) + "\n"
		} else {
			c.tier = catalogWrapped
			// Preserve aliases and schemas, including field descriptions, enum
			// values and exact integers. Never register targets as direct tools.
			doc, err := json.Marshal(original)
			if err != nil {
				return c, err
			}
			c.context = "Client catalog (reference data). Use the exact name and inputSchema of each entry:\n" + string(doc) + "\n"
			c.tools = []mcpTool{}
		}
	}
	_, named := chat.ToolChoice.(map[string]any)
	multi := enableBatch && chat.parallel != nil && *chat.parallel && !named
	if len(original) > 0 && (multi || c.tier == catalogWrapped) {
		c.addWrapper(original, multi)
		if c.tier == catalogWrapped && c.wrapper == "" {
			return c, NewError(CodeRequestScoped, "MCP catalog cannot be delivered", http.StatusRequestEntityTooLarge)
		}
	}
	chat.nativeTools = true
	chat.nativeContext = c.context
	if chat.requiredTool {
		chat.nativeContext += requiredToolInstruction
	}
	return c, nil
}

func (c *mcpCatalog) addWrapper(original []mcpTool, multi bool) {
	required := c.tier == catalogWrapped
	name := "relay_call"
	limit := 1
	if multi {
		name = "relay_batch"
		limit = MaxMCPBatchCalls
	}
	// Never shadow a client function. The mandatory wrapper gets a distinct
	// name even when the client already uses our preferred name.
	if _, ok := c.names[name]; ok {
		if !required {
			return
		}
		for i := 1; ; i++ {
			name = "relay_dispatch_" + fmt.Sprint(i)
			if _, exists := c.names[name]; !exists {
				break
			}
		}
	}
	minimum := 2
	if required {
		minimum = 1
	}
	description := "Request one client tool using the catalog in context."
	if multi {
		description = "Use one call for independent client operations. Each entry needs the exact client function name (without the MCP prefix) and its arguments object. Never nest batches. Wait for dependencies."
	}
	tool := mcpTool{Name: name, Description: description, Meta: map[string]bool{"antigravity/alwaysLoad": true},
		InputSchema: map[string]any{"type": "object", "required": []string{"calls"}, "properties": map[string]any{
			"calls": map[string]any{"type": "array", "minItems": minimum, "maxItems": limit, "items": map[string]any{
				"type": "object", "required": []string{"name", "arguments"}, "properties": map[string]any{
					"name": map[string]any{"type": "string"}, "arguments": map[string]any{"type": "object"},
				},
			}},
		}},
	}
	c.tools = append(c.tools, tool)
	if !c.fits() {
		c.tools = c.tools[:len(c.tools)-1]
		return
	}
	c.wrapper = name
	c.limit = limit
	c.targets = make(map[string]mcpTool, len(original))
	for _, t := range original {
		c.targets[t.Name] = t
	}
	if required {
		c.context += "Request client tools only through ide-tools/" + name + ". Supply a calls array. Each entry has the exact name and an arguments object matching inputSchema.\n"
	}
	if multi {
		c.context += fmt.Sprintf("When two or more client actions are independent, prefer one ide-tools/%s request (up to %d calls). Never batch dependent actions or tool discovery. The client decides each action.\n", name, limit)
	}
}

func (c mcpCatalog) exposed(name string) bool {
	if c.wrapper != "" && name == c.wrapper {
		return true
	}
	_, ok := c.names[name]
	return c.tier != catalogWrapped && ok
}
