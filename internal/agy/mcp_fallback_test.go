package agy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fallbackTool(name, description string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"type":"function","name":%q,"description":%q,"strict":true,"parameters":{"type":"object","properties":{"ticket":{"type":"integer","description":"keep this field description","enum":[9007199254740993]}},"required":["ticket"]}}`,
		name, description,
	))
}

func fallbackRequest(t *testing.T, tools []json.RawMessage, choice any) Request {
	t.Helper()
	body, err := marshalTestTurn(turnRequest{
		Messages: []chatMessage{{Role: "user", Content: json.RawMessage(`"use the lookup tool"`)}},
		Tools:    tools, ToolChoice: choice,
	})
	if err != nil {
		t.Fatal(err)
	}
	return Request{Payload: body, StreamID: "fallback", Model: "agy-relay/default"}
}

func TestHarnessUsagePerToolRequest(t *testing.T) {
	cfg, _ := setupMCPAndPromptAgents(t)
	SetConfig(cfg)
	reply := filepath.Join(t.TempDir(), "reply")
	t.Setenv("ACP_TEST_REPLY_FILE", reply)
	if err := os.WriteFile(reply, mustRawText(t, `[{"name":"lookup","arguments":{"ticket":7}}]`), 0600); err != nil {
		t.Fatal(err)
	}
	tools := []json.RawMessage{fallbackTool("lookup", "private_schema_marker")}
	req := fallbackRequest(t, tools, "auto")
	req.Headers = http.Header{"User-Agent": {"deepseek-harness/0.2.2-rc.5 (+https://github.com/deepseek-ai/deepseek-harness) desktop"}}
	// The first HTTP response must already have usage when it hands a tool to the client.
	type wireResponse struct {
		Output []struct {
			Type, Name string
			CallID     string `json:"call_id"`
			Arguments  string
		}
		Usage agyUsage
	}
	var first wireResponse
	done := make(chan error, 1)
	_, err := StartStream(req, StreamOutput{
		Emit: func(_ string, frame []byte) error {
			_, data, _ := strings.Cut(string(frame), "data: ")
			var event struct {
				Type     string
				Response json.RawMessage
			}
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				return err
			}
			if event.Type == "response.completed" {
				return json.Unmarshal(event.Response, &first)
			}
			return nil
		},
		Close: func(_ string, err error) { done <- err },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if first.Usage.InputTokens != 15 || first.Usage.OutputTokens != 4 || first.Usage.TotalTokens != 19 ||
		len(first.Output) != 1 || first.Output[0].Name != "lookup" || first.Output[0].CallID == "" {
		t.Fatalf("tool response: %+v", first)
	}

	if err := os.WriteFile(reply, mustRawText(t, "ticket resolved"), 0600); err != nil {
		t.Fatal(err)
	}
	call := first.Output[0]
	req.Payload, err = json.Marshal(responseObject{
		"tools": tools,
		"input": []responseObject{
			{"role": "user", "content": "use the lookup tool"},
			{"type": "function_call", "call_id": call.CallID, "name": call.Name, "arguments": call.Arguments},
			{"type": "function_call_output", "call_id": call.CallID, "output": "ticket resolved"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := Execute(req)
	if err != nil {
		t.Fatal(err)
	}
	var last wireResponse
	if err := json.Unmarshal(resp.Payload, &last); err != nil {
		t.Fatal(err)
	}
	if last.Usage != first.Usage || len(last.Output) != 1 || last.Output[0].Type != "message" {
		t.Fatalf("final response: %+v", last)
	}
}

func TestMCPFullCatalogBudgetBoundary(t *testing.T) {
	const name = "namespace.lookup"
	spec := fallbackTool(name, "x")
	c, err := makeMCPCatalog([]json.RawMessage{spec})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(c.tools)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	for _, delta := range []int{-1, 0, 1} {
		desc := strings.Repeat("x", 1+mcpCatalogBytes-len(encoded)+delta)
		raw := fallbackTool(name, desc)
		req := fallbackRequest(t, []json.RawMessage{raw}, "auto")
		plan, err := planACP(req, agyOptions{HasTools: true}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer plan.release()
		if (plan.nativeCatalog != nil) != (delta <= 0) {
			t.Fatalf("incorrect transport at %d bytes", mcpCatalogBytes+delta)
		}
		if delta <= 0 {
			native := plan.nativeCatalog.tools[0]
			if !strings.HasSuffix(native.Description, desc) || plan.nativeCatalog.names[native.Name] != name {
				t.Fatalf("changed the native description or alias at %d bytes", mcpCatalogBytes+delta)
			}
		} else if !strings.Contains(plan.full[0]["text"].(string), string(raw)) {
			t.Fatal("fallback lost part of the original definition")
		}
	}
}

func TestMCPSchemaAloneExceedsBudget(t *testing.T) {
	spec := json.RawMessage(fmt.Sprintf(
		`{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"ticket":{"enum":[%q]}}}}`,
		strings.Repeat("x", mcpCatalogBytes),
	))
	cfg := DefaultConfig()
	cfg.ACPToolTransport = "mcp"
	req := fallbackRequest(t, []json.RawMessage{spec}, "auto")
	plan, err := planACP(req, agyOptions{HasTools: true}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	if plan.nativeCatalog != nil || !strings.Contains(plan.full[0]["text"].(string), string(spec)) {
		t.Fatal("oversized schema did not reach the prompt intact")
	}
}

func TestMCPOversizedRequestDeliversOriginalTools(t *testing.T) {
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.ACPToolTransport = "mcp"
	SetConfig(cfg)
	replyFile := filepath.Join(t.TempDir(), "reply.json")
	t.Setenv("ACP_TEST_REPLY_FILE", replyFile)
	if err := os.WriteFile(replyFile, mustRawText(t, `[{"name":"namespace.lookup","arguments":{"ticket":7}}]`), 0600); err != nil {
		t.Fatal(err)
	}
	// Larger than one ACP text block. Exercise the existing seeding path and
	// reconstruct exactly what went into the session, including the final tool.
	first := fallbackTool("namespace.lookup", strings.Repeat("工具说明", 12000)+"END_DESCRIPTION")
	last := fallbackTool("last", "LAST_TOOL_DESCRIPTION")
	req := fallbackRequest(t, []json.RawMessage{first, last}, "auto")
	for _, stream := range []bool{false, true} {
		if err := os.WriteFile(promptLog, nil, 0600); err != nil {
			t.Fatal(err)
		}
		var wire strings.Builder
		if stream {
			done := make(chan error, 1)
			_, err := StartStream(req, StreamOutput{
				Emit:  func(_ string, chunk []byte) error { wire.Write(chunk); return nil },
				Close: func(_ string, err error) { done <- err },
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("stream did not finish")
			}
		} else {
			response, err := Execute(req)
			if err != nil {
				t.Fatal(err)
			}
			wire.Write(response.Payload)
		}
		for _, want := range []string{`"type":"function_call"`, `"name":"namespace.lookup"`} {
			if !strings.Contains(wire.String(), want) {
				t.Fatalf("stream=%t: missing %s in %s", stream, want, wire.String())
			}
		}
		log, err := os.ReadFile(promptLog)
		if err != nil {
			t.Fatal(err)
		}
		var session string
		var text strings.Builder
		lines := strings.Split(strings.TrimSpace(string(log)), "\n")
		if len(lines) < 2 {
			t.Fatalf("stream=%t: expected segmented delivery", stream)
		}
		for _, line := range lines {
			var rpc struct {
				Params struct {
					SessionID string
					Prompt    []struct{ Text string }
				}
			}
			if err := json.Unmarshal([]byte(line), &rpc); err != nil {
				t.Fatal(err)
			}
			if session != "" && session != rpc.Params.SessionID {
				t.Fatal("fallback started a second session for the same request")
			}
			session = rpc.Params.SessionID
			text.WriteString(strings.TrimSuffix(strings.TrimPrefix(rpc.Params.Prompt[0].Text, seedContinued), seedContinues))
		}
		if !strings.Contains(text.String(), string(first)) || !strings.Contains(text.String(), string(last)) {
			t.Fatalf("stream=%t: original definitions did not reach the ACP session", stream)
		}
	}
}

func TestMCPOversizedCatalogHonorsToolChoice(t *testing.T) {
	cfg, _, _, _ := setupFakeACP(t)
	cfg.ACPToolTransport = "mcp"
	tools := []json.RawMessage{
		fallbackTool("big", strings.Repeat("x", mcpCatalogBytes)),
		fallbackTool("small", "only when selected"),
	}
	named := func(name string) any {
		return map[string]any{"type": "function", "name": name}
	}
	opts := agyOptions{HasTools: true}
	for _, choice := range []any{"none", named("small")} {
		plan, err := planACP(fallbackRequest(t, tools, choice), opts, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if plan.nativeCatalog == nil {
			t.Fatalf("choice %v should fit the native budget", choice)
		}
		plan.release()
	}
	req := fallbackRequest(t, tools, named("big"))
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	prompt := plan.full[0]["text"].(string)
	if !strings.Contains(prompt, string(tools[0])) || strings.Contains(prompt, string(tools[1])) || !strings.Contains(prompt, requiredToolInstruction) {
		t.Fatal("named tool fallback changed the permitted tool set or omitted the requirement")
	}
	replyFile := filepath.Join(t.TempDir(), "reply.json")
	t.Setenv("ACP_TEST_REPLY_FILE", replyFile)
	for _, reply := range []string{"plain text", `[{"name":"small","arguments":{}}]`} {
		if err := os.WriteFile(replyFile, mustRawText(t, reply), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := executeNonStreamACP(req, cfg, opts); mcpErrorStatus(err) != http.StatusBadGateway {
			t.Fatalf("accepted %q for named choice: %v", reply, err)
		}
	}
	if _, err := planACP(fallbackRequest(t, append(tools, tools[0]), "auto"), opts, cfg); mcpErrorStatus(err) != http.StatusBadRequest {
		t.Fatalf("oversized duplicate catalog: %v", err)
	}
}

func setupMCPAndPromptAgents(t *testing.T) (Config, string) {
	t.Helper()
	if len(relayBinary) == 0 {
		t.Skip("make test embeds the relay")
	}
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.ACPToolTransport = "mcp"
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_NATIVE_TEST_BINARY", self)
	const dispatch = `if [ -n "$CPA_AGY_RELAY_MCP_ADDR" ]; then
  CPA_TEST_MCP_AGENT=1 exec "$ACP_NATIVE_TEST_BINARY" "$@"
fi
`
	stub := strings.Replace(fakeACPAgy, "#!/bin/sh\n", "#!/bin/sh\n"+dispatch, 1)
	if err := os.WriteFile(cfg.BinaryPath, []byte(stub), 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mcpTurns.cancelExcept(nil) })
	return cfg, promptLog
}

func TestMCPResultWithOversizedCatalogReplaysOnce(t *testing.T) {
	cfg, promptLog := setupMCPAndPromptAgents(t)
	opts := agyOptions{HasTools: true}
	req := fallbackRequest(t, []json.RawMessage{fallbackTool("lookup", "private_schema_marker")}, "auto")
	first, err := executeNonStreamACP(req, cfg, opts)
	if err != nil || !first.nativeMCP || len(first.toolCalls) != 1 {
		t.Fatalf("first native call: %+v, %v", first, err)
	}
	opts.ConversationID = first.ConversationID
	callID := first.toolCalls[0].ID
	calls, err := json.Marshal(first.toolCalls)
	if err != nil {
		t.Fatal(err)
	}
	chat, err := decodeResponses(req.Payload)
	if err != nil {
		t.Fatal(err)
	}
	chat.Tools = append(chat.Tools, fallbackTool("large", strings.Repeat("x", mcpCatalogBytes)))
	resultMsg := chatMessage{Role: "tool", ToolCallID: callID, Content: json.RawMessage(`"already ran lookup"`)}
	chat.Messages = append(chat.Messages, chatMessage{Role: "assistant", ToolCalls: calls}, resultMsg)
	req.Payload, err = marshalTestTurn(chat)
	if err != nil {
		t.Fatal(err)
	}
	wrongOwner := req
	wrongOwner.AuthID = "another account"
	if _, err := executeNonStreamACP(wrongOwner, cfg, opts); mcpErrorStatus(err) != http.StatusConflict {
		t.Fatalf("cross-account fallback: %v", err)
	}
	tiny := cfg
	tiny.MaxPromptBytes, tiny.MaxPromptAction = 100, PromptActionError
	if _, err := executeNonStreamACP(req, tiny, opts); mcpErrorStatus(err) != http.StatusRequestEntityTooLarge {
		t.Fatalf("configured prompt size limit: %v", err)
	}
	if _, pending := MCPCallOwner(callID); !pending {
		t.Fatal("preflight consumed the pending result")
	}
	result, err := executeNonStreamACP(req, cfg, opts)
	if err != nil || result.nativeMCP || result.ConversationID == first.ConversationID {
		t.Fatalf("replay: %+v, %v", result, err)
	}
	if _, err := executeNonStreamACP(req, cfg, opts); mcpErrorStatus(err) != http.StatusConflict {
		t.Fatalf("accepted a second delivery of the same result: %v", err)
	}
	log, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(log), "already ran lookup") != 1 || !strings.Contains(string(log), "Prior assistant tool calls:") {
		t.Fatal("expected one prompt replay with the original call and its result")
	}

	chat.Messages = append(chat.Messages,
		chatMessage{Role: "assistant", Content: mustRawText(t, result.Response)},
		chatMessage{Role: "user", Content: mustRawText(t, "next question")},
	)
	req.Payload, err = marshalTestTurn(chat)
	if err != nil {
		t.Fatal(err)
	}
	opts.ConversationID = ""
	follow, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer follow.release()
	if follow.reuse == nil || follow.reuse.sessionID != result.ConversationID ||
		strings.Contains(follow.follow[0]["text"].(string), string(chat.Tools[1])) {
		t.Fatal("expected the replayed session to remember its oversized catalog")
	}

	chat.Tools = chat.Tools[:1]
	req.Payload, err = marshalTestTurn(chat)
	if err != nil {
		t.Fatal(err)
	}
	opts.ConversationID = result.ConversationID
	small, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer small.release()
	blocks, err := small.ensureFull()
	if err != nil || small.nativeCatalog == nil || !strings.Contains(blocks[0]["text"].(string), mcpInstructions) {
		t.Fatalf("small catalog after prompt fallback did not select native tools: %v", err)
	}
}
