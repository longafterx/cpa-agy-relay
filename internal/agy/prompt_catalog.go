package agy

import (
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

// Keep fingerprints, not client schemas, for the lifetime of the resident session.
type promptCatalog struct {
	key         string
	scope       [sha256.Size]byte
	required    bool
	definitions map[string][sha256.Size]byte
}

func (c *promptCatalog) matches(previous *promptCatalog) bool {
	return c.key == previous.key && c.required == previous.required
}

func (c *promptCatalog) index(tools []json.RawMessage) []string {
	names := toolcall.NamesFromSpecs(tools)
	if len(names) != len(tools) {
		return nil
	}
	defs := make(map[string][sha256.Size]byte, len(names))
	for i, name := range names {
		if _, duplicate := defs[name]; duplicate {
			return nil
		}
		defs[name] = sha256.Sum256(tools[i])
	}
	c.definitions = defs
	return names
}

func (c *promptCatalog) update(previous *promptCatalog, tools []json.RawMessage) string {
	if previous.definitions == nil || c.scope != previous.scope || c.required != previous.required {
		return ""
	}
	names := c.index(tools)
	if len(names) == 0 {
		return ""
	}
	var removed []string
	for name := range previous.definitions {
		if _, ok := c.definitions[name]; !ok {
			removed = append(removed, name)
		}
	}
	slices.Sort(removed)
	var b strings.Builder
	b.WriteString("[SYSTEM INSTRUCTION: CLIENT TOOL UPDATE]\nKeep unchanged client definitions. Only these exact names are available: ")
	active, _ := json.Marshal(names)
	b.Write(active)
	b.WriteByte('\n')
	if len(removed) > 0 {
		revoked, _ := json.Marshal(removed)
		b.WriteString("Remove and never call these tools unless reintroduced: ")
		b.Write(revoked)
		b.WriteByte('\n')
	}
	fullBytes := 0
	for i, name := range names {
		fullBytes += len(tools[i])
		if old, ok := previous.definitions[name]; !ok || old != c.definitions[name] {
			b.WriteString("Add or replace the entire definition: ")
			b.WriteString(toolcall.CompactJSON(string(tools[i])))
			b.WriteByte('\n')
		}
	}
	b.WriteString("Return client calls in the tool_calls JSON fence as previously instructed. Do not execute them yourself.\n")
	if c.required {
		b.WriteString(requiredToolInstruction)
	}
	if b.Len() >= fullBytes {
		return ""
	}
	return b.String()
}
