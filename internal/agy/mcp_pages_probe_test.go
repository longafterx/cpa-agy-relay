//go:build mcp_embed && mcp_probe && !windows

package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The loopback model requests a marker from the omitted middle of a tool
// result, then checks that the next user turn still has the conversation.
func TestMCPPageDelivery(t *testing.T) {
	t.Run("paged result", func(t *testing.T) { probeMCPFollowup(t, true) })
	t.Run("automatic history", func(t *testing.T) { probeMCPFollowup(t, false) })
}

func probeMCPFollowup(t *testing.T, paged bool) {
	bin := os.Getenv("AGY_MCP_PROBE_BIN")
	if !filepath.IsAbs(bin) || !isExecutableFile(bin) {
		t.Fatal("set AGY_MCP_PROBE_BIN to the absolute path of a local agy executable")
	}
	defer dropAllConvs()
	cfg := DefaultConfig()
	cfg.AccountHome = t.TempDir()
	cfg.BinaryPath = filepath.Join(cfg.AccountHome, "agy")
	cfg.RequestTimeout = "40s"
	wrapper, err := os.ReadFile("testdata/mcp_probe.py")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cfg.BinaryPath, wrapper, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mcpTurns.cancelExcept(nil) })
	opts := agyOptions{HasTools: true}
	size := 90000
	if paged {
		size = 120000 // Exercise ACP prefix delivery and MCP paging on the same turn.
	}
	input := []responseObject{{"role": "user", "content": "page-fixture original question" + strings.Repeat("q", size) + "end of question"}}
	tools := json.RawMessage(`[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}]`)
	run := func() agyResult {
		body, err := json.Marshal(responseObject{"input": input, "tools": tools})
		if err != nil {
			t.Fatal(err)
		}
		req := Request{Model: "agy-relay/default", Payload: body, received: time.Now()}
		r, err := executeNonStreamACP(req, cfg, opts)
		if err != nil {
			t.Fatal(err)
		}
		_, items, err := finalBody(newEnvelope(req), req, r, responseID("msg_"))
		if err != nil {
			t.Fatal(err)
		}
		input = append(input, items...)
		t.Logf("calls=%d usage=%d text=%q metrics=%v", len(r.toolCalls), r.Usage.TotalTokens, r.Response, r.measurements(time.Now()))
		return r
	}
	first := run()
	if first.prompt.bytes < int64(size) || first.prompt.failures != 0 ||
		(paged && (first.prompt.parts != 2 || first.prompt.seedTime < 150*time.Millisecond)) ||
		(!paged && first.prompt.parts != 1) {
		t.Fatalf("unexpected prompt metrics: %+v", first.prompt)
	}
	if len(first.toolCalls) != 1 || first.toolCalls[0].Function.Name != "lookup" {
		t.Fatal("expected a single client lookup")
	}
	output := "PAGE_MARKER"
	if paged {
		output = strings.Repeat("X", 65000) + output + strings.Repeat("Y", 66061)
	}
	input = append(input, responseObject{"type": "function_call_output", "call_id": first.toolCalls[0].ID, "output": output})
	r := run()
	metrics := mcpMeasurementValues(t, r.measurements(time.Now()))
	if _, repeated := metrics["acp.prompt_parts"]; repeated {
		t.Fatal("result handoff counted the initial prompt twice")
	}
	if r.Response != "page received" || len(r.toolCalls) != 0 || metrics["mcp.result_bytes"] != int64(len(output)) || (paged && (metrics["mcp.result_paged"] != 1 || metrics["mcp.result_page_reads"] != 1)) {
		t.Fatal("middle page did not reach the model")
	}
	input = append(input, responseObject{"role": "user", "content": "follow-up fixture"})
	follow := run()
	if follow.Response != "history present" || follow.ConversationID != r.ConversationID || follow.historyReused != 4 {
		t.Fatal("MCP follow-up lost history")
	}
	if follow.trace.denied != 1 {
		t.Fatal("restored session did not enforce the server file guard")
	}
	if paged && follow.trace.results.reads != 1 {
		t.Fatal("follow-up failed to read a new page")
	}
}
