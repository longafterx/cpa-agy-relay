package agy

import (
	"encoding/json"
	"testing"
)

func TestResponsesOptionalWebSearch(t *testing.T) {
	const search = `{"type":"web_search","external_web_access":false,"search_content_types":["text","image"]}`
	const client = `{"type":"function","name":"exec_command","description":"Run a client command","parameters":{"type":"object"}}`
	for _, tc := range []struct {
		name, tools, choice     string
		wantTools               int
		wantRequired, wantError bool
	}{
		{"implicit auto", search, "", 0, false, false},
		{"Codex auto", search + "," + client, `"auto"`, 1, false, false},
		{"disabled", search, `"none"`, 0, false, false},
		{"required with client tool", search + "," + client, `"required"`, 1, true, false},
		{"required search alone", search, `"required"`, 0, false, true},
		{"explicit search", search + "," + client, `{"type":"web_search"}`, 0, false, true},
		{"explicit client", search + "," + client, `{"type":"function","name":"exec_command"}`, 1, true, false},
		{"allow either", search + "," + client, `{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"},{"type":"function","name":"exec_command"}]}`, 1, true, false},
		{"only optional search allowed", search + "," + client, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"web_search"}]}`, 0, false, false},
		{"only required search allowed", search + "," + client, `{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}`, 0, false, true},
		{"undeclared search in allowlist", client, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"web_search"}]}`, 0, false, true},
		{"same-name client function", search + "," + `{"type":"function","name":"web_search"}`, `{"type":"function","name":"web_search"}`, 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := `{"input":"hello","tools":[` + tc.tools + `]`
			if tc.choice != "" {
				wire += `,"tool_choice":` + tc.choice
			}
			turn, err := decodeResponses([]byte(wire + "}"))
			if tc.wantError {
				if mcpErrorStatus(err) != 400 {
					t.Fatalf("expected request error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(turn.Tools) != tc.wantTools || turn.requiredTool != tc.wantRequired {
				t.Fatalf("tools=%d required=%v", len(turn.Tools), turn.requiredTool)
			}
			for _, def := range turn.Tools {
				var f struct{ Type string }
				if json.Unmarshal(def, &f) != nil || f.Type != "function" {
					t.Fatalf("unexpected relayed tool %s", def)
				}
			}
			if tc.name == "Codex auto" && string(turn.Tools[0]) != client {
				t.Fatal("changed client definition")
			}
		})
	}
}
