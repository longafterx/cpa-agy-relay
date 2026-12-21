package agy

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPromptCatalogUpdateIgnoresJSONFormatting(t *testing.T) {
	t.Parallel()
	stable := fallbackTool("stable", strings.Repeat("same schema ", 500))
	old := json.RawMessage(`{"type":"function","name":"read","description":"unchanged_read_schema"}`)
	reordered := json.RawMessage(`{ "description": "unchanged_read_schema", "name": "read", "type": "function" }`)
	var previous, current promptCatalog
	previous.index([]json.RawMessage{stable, old, fallbackTool("lookup", "old")})
	update := current.update(&previous, []json.RawMessage{stable, reordered, fallbackTool("lookup", "replacement")})
	if strings.Contains(update, "unchanged_read_schema") || !strings.Contains(update, "replacement") {
		t.Fatalf("expected only the changed definition, got %q", update)
	}
}
