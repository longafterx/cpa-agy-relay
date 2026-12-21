package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestACPPromptCatalogOnToolResult(t *testing.T) {
	const transport = "prompt"
	for _, explicit := range []bool{false, true} {
		mode := "history"
		if explicit {
			mode = "id"
		}
		t.Run(transport+"/"+mode, func(t *testing.T) {
			cfg, _, _, log := setupFakeACP(t)
			cfg.ACPToolTransport = transport
			catalog := fallbackTool("lookup", strings.Repeat("tool schema ", 34000))
			req := fallbackRequest(t, []json.RawMessage{catalog}, "auto")
			firstReply := filepath.Join(t.TempDir(), "reply")
			if err := os.WriteFile(firstReply, mustRawText(t, `[{"name":"lookup","arguments":{"ticket":7}}]`), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ACP_TEST_REPLY_FILE", firstReply)
			opts := agyOptions{HasTools: true}
			first, err := executeNonStreamACP(req, cfg, opts)
			if err != nil || len(first.toolCalls) != 1 {
				t.Fatalf("first tool call: %v", err)
			}
			chat, err := req.readTurn()
			if err != nil {
				t.Fatal(err)
			}
			calls, err := json.Marshal(first.toolCalls)
			if err != nil {
				t.Fatal(err)
			}
			output := chatMessage{Role: "tool", ToolCallID: first.toolCalls[0].ID, Content: mustRawText(t, "ticket resolved")}
			chat.Messages = append(chat.Messages, chatMessage{Role: "assistant", ToolCalls: calls}, output)
			if explicit {
				opts.ConversationID = first.ConversationID
				chat.Messages = []chatMessage{output}
			}
			req.turn = &chat
			if err = os.Truncate(log, 0); err != nil {
				t.Fatal(err)
			}
			plan, err := planACP(req, opts, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer plan.release()
			if plan.reuse == nil || plan.reuse.sessionID != first.ConversationID {
				t.Fatal("lost the live session")
			}
			result, err := runACP(context.Background(), plan, nil, nil, nil)
			if err != nil || result.ConversationID != first.ConversationID {
				t.Fatalf("follow-up: %v", err)
			}
			raw, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			var rpc struct {
				Params struct{ Prompt []struct{ Text string } }
			}
			if err = json.Unmarshal(raw, &rpc); err != nil {
				t.Fatalf("expected a single follow-up prompt (%d bytes): %v", len(raw), err)
			}
			text := rpc.Params.Prompt[0].Text
			if !strings.Contains(text, "ticket resolved") || !strings.Contains(text, output.ToolCallID) || len(text) > 1024 || strings.Contains(text, "tool schema") {
				t.Fatalf("unexpected follow-up (%d bytes)", len(text))
			}
			// This is the separate payload runACP uses if it must restore or reopen the session.
			full, err := plan.ensureFull()
			if err != nil || !strings.Contains(full[0]["text"].(string), string(catalog)) {
				t.Fatalf("missing catalog on replay: %v", err)
			}
			t.Logf("catalog %d bytes, follow-up %d bytes", len(catalog), len(text))
		})
	}
}

func TestACPExplicitSessionUpdatesToolContract(t *testing.T) {
	cfg, _, _, _ := setupFakeACP(t)
	cfg.ACPToolTransport = "prompt"
	reply := filepath.Join(t.TempDir(), "reply")
	if err := os.WriteFile(reply, mustRawText(t, "ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_TEST_REPLY_FILE", reply)
	initial := fallbackTool("lookup", "original description")
	updated := fallbackTool("lookup", "updated description")
	req := fallbackRequest(t, []json.RawMessage{initial}, "auto")
	opts := agyOptions{HasTools: true}
	first, err := executeNonStreamACP(req, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.ConversationID = first.ConversationID
	one := false
	// Each turn starts with the last successful contract in the same live session.
	for _, tc := range []struct {
		name     string
		tool     json.RawMessage
		required bool
		parallel *bool
		full     bool
	}{
		{"changed schema", updated, false, nil, true},
		{"same schema", updated, false, nil, false},
		{"required", updated, true, nil, true},
		{"still required", updated, true, nil, false},
		{"parallel disabled", updated, false, &one, true},
		{"unchanged parallel", updated, false, &one, false},
		{"disabled tools", nil, false, nil, false},
		{"reintroduced", updated, false, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat := turnRequest{Messages: []chatMessage{{Role: "user", Content: mustRawText(t, "next")}}, requiredTool: tc.required, parallel: tc.parallel}
			if tc.tool != nil {
				chat.Tools = []json.RawMessage{tc.tool}
			}
			req.turn = &chat
			plan, err := planACP(req, opts, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer plan.release()
			if plan.reuse == nil || plan.reuse.sessionID != first.ConversationID {
				t.Fatal("lost live session")
			}
			text := plan.follow[0]["text"].(string)
			if strings.Contains(text, "updated description") != tc.full || strings.Contains(text, "original description") ||
				strings.Contains(text, requiredToolInstruction) != tc.required || strings.Contains(text, "at most one") != (tc.parallel != nil) ||
				strings.Contains(text, "No client tools") != (tc.tool == nil) {
				t.Fatalf("unexpected contract: %s", text)
			}
			// Return a valid tool call on required turns so each transition really commits.
			answer := "ok"
			if tc.required {
				answer = `[{"name":"lookup","arguments":{"ticket":1}}]`
			}
			if err = os.WriteFile(reply, mustRawText(t, answer), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err = runACP(context.Background(), plan, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestACPIncrementalCatalog(t *testing.T) {
	cfg, _, _, _ := setupFakeACP(t)
	cfg.ACPToolTransport = "prompt"
	reply := filepath.Join(t.TempDir(), "reply")
	t.Setenv("ACP_TEST_REPLY_FILE", reply)
	setReply := func(text string) {
		t.Helper()
		if err := os.WriteFile(reply, mustRawText(t, text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setReply("ok")
	stable := fallbackTool("stable", strings.Repeat("unchanged schema ", 4500))
	old := fallbackTool("lookup", "old schema")
	updated := fallbackTool("lookup", "replacement schema")
	removed := fallbackTool("archive", "revoked schema")
	added := fallbackTool("search", "new schema")
	opts := agyOptions{HasTools: true}
	first, err := executeNonStreamACP(fallbackRequest(t, []json.RawMessage{stable, old, removed}, "auto"), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	opts.ConversationID = first.ConversationID
	current := fallbackRequest(t, []json.RawMessage{stable, updated, added}, "auto")
	plan, err := planACP(current, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	if plan.reuse == nil {
		t.Fatal("expected a live continuation")
	}
	text := plan.follow[0]["text"].(string)
	if !strings.Contains(text, `"archive"`) || !strings.Contains(text, string(updated)) || !strings.Contains(text, string(added)) ||
		strings.Contains(text, "unchanged schema") || strings.Contains(text, "revoked schema") || strings.Contains(text, "old schema") {
		t.Fatalf("incorrect tool update (%d bytes)", len(text))
	}
	full, err := plan.ensureFull()
	if err != nil {
		t.Fatal(err)
	}
	replay := full[0]["text"].(string)
	if !strings.Contains(replay, string(stable)) || !strings.Contains(replay, string(updated)) || !strings.Contains(replay, string(added)) || strings.Contains(replay, "revoked schema") {
		t.Fatal("reopening a session requires the complete current catalog")
	}
	t.Logf("full %d bytes, incremental %d bytes", len(replay), len(text))
	setReply(`[{"name":"stable","arguments":{"ticket":9007199254740993}}]`)
	result, err := runACP(context.Background(), plan, nil, nil, nil)
	if err != nil || len(result.toolCalls) != 1 || result.toolCalls[0].Function.Name != "stable" {
		t.Fatalf("unchanged tool no longer usable: %v", err)
	}
	plan.release()
	setReply(`[{"name":"archive","arguments":{"ticket":9007199254740993}}]`)
	if result, err := executeNonStreamACP(current, cfg, opts); err == nil || len(result.toolCalls) != 0 {
		t.Fatal("revoked call was not rejected")
	}
}

func TestACPIncrementalCatalogRespectsPromptLimit(t *testing.T) {
	cfg, _, _, _ := setupFakeACP(t)
	cfg.ACPToolTransport = "prompt"
	cfg.MaxPromptAction = PromptActionError
	cfg.MaxPromptBytes = 16384
	request := func(description string) Request {
		t.Helper()
		tools := make([]json.RawMessage, 55)
		for i := range tools {
			tools[i] = fallbackTool(fmt.Sprintf("lookup_%02d", i), description)
		}
		req := fallbackRequest(t, tools, "auto")
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, req.Payload, "", "  "); err != nil {
			t.Fatal(err)
		}
		req.Payload = pretty.Bytes()
		return req
	}
	opts := agyOptions{HasTools: true}
	first, err := executeNonStreamACP(request("v1"), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Replacing every definition adds more per-tool instructions than sending
	// the compact full catalog. Only the latter fits the configured limit.
	opts.ConversationID = first.ConversationID
	plan, err := planACP(request(strings.Repeat("x", 26)), opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	full, err := plan.ensureFull()
	if err != nil {
		t.Fatal(err)
	}
	if plan.reuse == nil || plan.follow[0]["text"] != full[0]["text"] {
		t.Fatal("expected the compact full catalog on the live session")
	}
}

func TestACPCatalogReplayAfterResidentExits(t *testing.T) {
	cfg, _, _, log := setupFakeACP(t)
	cfg.ACPToolTransport = "prompt"
	req := fallbackRequest(t, []json.RawMessage{fallbackTool("lookup", "schema replay marker")}, "auto")
	opts := agyOptions{HasTools: true}
	first, err := executeNonStreamACP(req, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	chat, err := req.readTurn()
	if err != nil {
		t.Fatal(err)
	}
	chat.Messages = append(chat.Messages, chatMessage{Role: "assistant", Content: mustRawText(t, first.Response)}, chatMessage{Role: "user", Content: mustRawText(t, "second message")})
	req.turn = &chat
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	if plan.reuse == nil || strings.Contains(plan.follow[0]["text"].(string), "schema replay marker") {
		t.Fatal("expected a compact live follow-up")
	}
	plan.reuse.client.shutdown(nil)
	if err = os.Truncate(log, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = runACP(context.Background(), plan, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	wire, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"schema replay marker", "use the lookup tool", first.Response, "second message"} {
		if !strings.Contains(string(wire), want) {
			t.Fatalf("replay lost %q", want)
		}
	}
}

func TestACPUnsplitOversizedCatalogRejected(t *testing.T) {
	cfg, _, _, log := setupFakeACP(t)
	cfg.ACPToolTransport = "prompt"
	cfg.MaxPromptBytes = 0
	req := fallbackRequest(t, []json.RawMessage{fallbackTool("lookup", strings.Repeat("x", acpTextBudget))}, "auto")
	if _, err := executeNonStreamACP(req, cfg, agyOptions{HasTools: true}); mcpErrorStatus(err) != 413 {
		t.Fatalf("expected HTTP 413 before sending an incomplete catalog, got %v", err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("incomplete catalog reached the CLI")
	}
}
