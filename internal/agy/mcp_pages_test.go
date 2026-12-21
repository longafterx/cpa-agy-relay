package agy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestMCPResultPaging(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, text string
		paged      bool
	}{
		{"boundary", strings.Repeat("a", 10240), false},
		{"one over", strings.Repeat("a", 10241), true},
		{"UTF8", strings.Repeat("猫🚀b", 16000), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pages mcpPages
			content := []map[string]any{{"type": "text", "text": tc.text}}
			got, stats := pages.prepare(content, "relay_read_result")
			preview := got[0]["text"].(string)
			if !tc.paged {
				if preview != tc.text || stats.paged != 0 || stats.bytes != 10240 {
					t.Fatal("changed inline result")
				}
				return
			}
			if len(preview) > 10240 || !utf8.ValidString(preview) || !strings.Contains(preview, "relay_read_result") || stats.paged != 1 || stats.truncated != 0 {
				t.Fatalf("invalid preview, bytes %d stats %+v", len(preview), stats)
			}
			id := firstPageID(t, &pages, preview)
			var out strings.Builder
			for out.Len() < len(tc.text) {
				page, err := pages.read([]byte(fmt.Sprintf(`{"result_id":%q,"offset":%d,"limit":8191}`, id, out.Len())))
				if err != nil {
					t.Fatal(err)
				}
				head, body, ok := strings.Cut(page, "\n")
				if !ok || len(body) == 0 || len(page) > 10240 || !utf8.ValidString(body) {
					t.Fatal("bad page")
				}
				out.WriteString(body)
				if !strings.Contains(head, fmt.Sprintf("next_offset=%d", out.Len())) {
					t.Fatalf("bad cursor: %s", head)
				}
			}
			if out.String() != tc.text {
				t.Fatal("readback lost bytes")
			}
		})
	}
}

func firstPageID(t *testing.T, pages *mcpPages, preview string) string {
	t.Helper()
	for id := range pages.entries {
		if strings.Contains(preview, id) {
			return id
		}
	}
	t.Fatal("missing preview ID")
	return ""
}

func TestMCPResultPagesIsolation(t *testing.T) {
	t.Parallel()
	var a, b mcpPages
	data := strings.Repeat("甲", 5000)
	got, _ := a.prepare([]map[string]any{{"type": "text", "text": data}}, "reader")
	id := firstPageID(t, &a, got[0]["text"].(string))
	args := fmt.Sprintf(`{"result_id":%q`, id)
	for _, s := range []string{`{}`, `{"result_id":"../file"}`, args + `,"path":"file"}`, args + `,"offset":-1}`, args + `,"offset":1}`, args + `,"offset":99999}`, args + `,"limit":99999}`, args + `,"limit":0}`, args + `}{}`} {
		if _, err := a.read([]byte(s)); err == nil {
			t.Fatalf("accepted invalid read %s", s)
		}
	}
	if _, err := b.read([]byte(args + "}")); err == nil {
		t.Fatal("read across bridges")
	}
	a.purge(time.Now().Add(time.Hour))
	if _, err := a.read([]byte(args + "}")); err == nil || a.bytes != 0 {
		t.Fatal("read expired result")
	}
	a.close()
	if _, stats := a.prepare(got, "reader"); stats.paged > 0 || len(a.entries) != 0 {
		t.Fatal("retained closed data")
	}
}

func TestMCPAggregatedTextPages(t *testing.T) {
	t.Parallel()
	var pages mcpPages
	media := map[string]any{"type": "image", "data": "xyz"}
	parts := []map[string]any{{"type": "text", "text": strings.Repeat("x", 5120)}, media, {"type": "text", "text": strings.Repeat("y", 5120)}}
	got, stats := pages.prepare(parts, "reader")
	if stats.bytes != 10241 || stats.paged != 1 || len(got) != 2 || got[1]["data"] != "xyz" {
		t.Fatalf("lost media or ignored joined text %+v", stats)
	}
	for range 3 {
		_, _ = pages.prepare([]map[string]any{{"type": "text", "text": strings.Repeat("z", mcpPageBudget/2)}}, "reader")
	}
	if pages.bytes > mcpPageBudget || len(pages.entries) != 2 {
		t.Fatalf("page storage not bounded: %d", pages.bytes)
	}
	got, stats = pages.prepare([]map[string]any{{"type": "text", "text": strings.Repeat("x", mcpPageBudget+1)}}, "reader")
	if stats.truncated != 1 || stats.paged != 0 || len(got[0]["text"].(string)) > 10240 || !strings.Contains(got[0]["text"].(string), "unavailable") {
		t.Fatal("unrecoverable result was not marked")
	}
}

func TestMCPPageToolIsolation(t *testing.T) {
	t.Parallel()
	_, c := batchCatalog(t, batchToolSpec+`,{"type":"function","name":"relay_read_result"}`, `,"parallel_tool_calls":true`, true)
	if c.reader == "" || c.reader == "relay_read_result" || c.exposed(c.reader) || !c.exposed("relay_read_result") {
		t.Fatal("client tool collision")
	}
	if _, err := c.expand(c.reader, json.RawMessage("{}")); err == nil {
		t.Fatal("local page read became a client call")
	}
	if _, err := c.expand(c.wrapper, []byte(fmt.Sprintf(`{"calls":[{"name":%q,"arguments":{}},{"name":"lookup","arguments":{"n":2}}]}`, c.reader))); err == nil {
		t.Fatal("nested reader")
	}
	_, c = batchCatalog(t, batchToolSpec, `,"tool_choice":"none"`, true)
	if c.reader != "" || len(c.listedTools()) > 0 {
		t.Fatal("tools exposed when disabled")
	}
}
