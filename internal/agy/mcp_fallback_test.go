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

func TestNativeToolResponseUsageByClient(t *testing.T) {
	cfg, _ := setupMCPAndPromptAgents(t)
	SetConfig(cfg)
	tools := []json.RawMessage{fallbackTool("lookup", "private_schema_marker")}
	for _, tc := range []struct {
		ua        string
		turnUsage bool
	}{{"Codex Desktop/0.177", true}, {"Codex Desktop/0.177", false}, {"deepseek-harness/0.2", false}, {"", false}} {
		t.Run(fmt.Sprintf("%s/turnUsage=%t", tc.ua, tc.turnUsage), func(t *testing.T) {
			t.Setenv("CPA_TEST_MCP_TURN_USAGE", fmt.Sprint(tc.turnUsage))
			req := fallbackRequest(t, tools, "auto")
			req.Headers = http.Header{"User-Agent": {tc.ua}}
			type wireResponse struct {
				Output []struct {
					Type, Name, Arguments string
					CallID                string `json:"call_id"`
				}
				Usage struct {
					agyUsage
					InputDetails struct {
						Cached int `json:"cached_tokens"`
					} `json:"input_tokens_details"`
					OutputDetails json.RawMessage `json:"output_tokens_details"`
				}
			}
			var reply wireResponse
			var measurements []UsageMeasurement
			done := make(chan error, 1)
			_, err := StartStream(req, StreamOutput{
				Emit: func(_ string, frame []byte) error {
					if strings.Contains(string(frame), "usage_measurements") {
						return fmt.Errorf("host measurements leaked into SSE")
					}
					_, data, _ := strings.Cut(string(frame), "data: ")
					var event struct {
						Type     string
						Response json.RawMessage
					}
					if err := json.Unmarshal([]byte(data), &event); err != nil {
						return err
					}
					if event.Type == "response.completed" {
						return json.Unmarshal(event.Response, &reply)
					}
					return nil
				},
				Close: func(_ string, err error) { done <- err },
				CloseWithUsage: func(_ string, err error, usage []UsageMeasurement) {
					measurements = usage
					done <- err
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			input := []responseObject{{"role": "user", "content": "use the lookup tool"}}
			for step, want := range []struct{ input, output, cached, reasoning int }{{15, 4, 5, 3}, {0, 0, 0, 0}, {12, 3, 10, 2}} {
				metrics := mcpMeasurementValues(t, measurements)
				if _, present := metrics["acp.prompt_parts"]; present != (step == 0) || (step == 0 && (metrics["acp.prompt_parts"] != 1 || metrics["acp.prompt_bytes"] <= 0)) {
					t.Fatalf("step %d: prompt metrics missing or charged twice: %v", step, metrics)
				}
				state := []string{"reported", "continuation", "reported"}[step]
				if metrics["mcp."+state] != 1 {
					t.Fatalf("step %d, want %s: %v", step, state, metrics)
				}
				if tc.turnUsage && (metrics["acp.context_used"] != 19 || metrics["acp.context_size"] != 1048576) {
					t.Fatalf("missing context window on step %d: %v", step, metrics)
				}
				if _, ok := metrics["mcp.first_frame_ms"]; ok != (step == 0) {
					t.Fatalf("step %d: unexpected first frame timing %v", step, metrics)
				}
				if _, ok := metrics["mcp.resume_ms"]; ok != (step > 0) {
					t.Fatalf("step %d: unexpected resume timing %v", step, metrics)
				}
				u := reply.Usage
				if u.InputTokens != want.input || u.OutputTokens != want.output || u.InputDetails.Cached != want.cached || u.TotalTokens != want.input+want.output || len(reply.Output) != 1 {
					t.Fatalf("step %d response: %+v", step, reply)
				}
				if tc.turnUsage {
					var details struct {
						Reasoning *int `json:"reasoning_tokens"`
					}
					if json.Unmarshal(u.OutputDetails, &details) != nil || details.Reasoning == nil || *details.Reasoning != want.reasoning {
						t.Fatalf("step %d reasoning breakdown: %s", step, u.OutputDetails)
					}
				} else if want.output > 0 && u.OutputDetails != nil {
					t.Fatalf("step %d assigned aggregate reasoning to a single generation", step)
				}
				call := reply.Output[0]
				if step == 2 {
					if call.Type != "message" {
						t.Fatalf("expected final message: %+v", call)
					}
					break
				}
				if call.Name != "lookup" || !strings.HasPrefix(call.CallID, MCPCallPrefix) {
					t.Fatalf("expected native lookup: %+v", call)
				}
				input = append(input, responseObject{"type": "function_call", "call_id": call.CallID, "name": call.Name, "arguments": call.Arguments},
					responseObject{"type": "function_call_output", "call_id": call.CallID, "output": "fixture value"})
				req.Payload, err = json.Marshal(responseObject{"tools": tools, "input": input})
				if err != nil {
					t.Fatal(err)
				}
				res, err := Execute(req)
				if err != nil {
					t.Fatal(err)
				}
				measurements = res.UsageMeasurements
				if strings.Contains(string(res.Payload), "usage_measurements") {
					t.Fatal("host measurements leaked into the response")
				}
				reply = wireResponse{}
				if err := json.Unmarshal(res.Payload, &reply); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestMCPFullCatalogBudgetBoundary(t *testing.T) {
	const name = "namespace.lookup"
	spec := fallbackTool(name, "x")
	c, err := makeMCPCatalog([]json.RawMessage{spec})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(c.listedTools())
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
		if plan.nativeCatalog == nil || !plan.nativeCatalog.fits() || (plan.nativeCatalog.tier == catalogFull) != (delta <= 0) {
			t.Fatalf("incorrect transport at %d bytes", mcpCatalogBytes+delta)
		}
		if delta <= 0 {
			native := plan.nativeCatalog.tools[0]
			if !strings.HasSuffix(native.Description, desc) || plan.nativeCatalog.names[native.Name] != name {
				t.Fatalf("changed the native description or alias at %d bytes", mcpCatalogBytes+delta)
			}
		} else if !strings.Contains(plan.chatReq.nativeContext, desc) || plan.nativeCatalog.tier != catalogCompact || len(plan.nativeCatalog.tools) != 1 {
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
	if plan.nativeCatalog == nil || plan.nativeCatalog.tier != catalogWrapped || plan.nativeCatalog.wrapper != "relay_call" || !strings.Contains(plan.chatReq.nativeContext, strings.Repeat("x", mcpCatalogBytes)) {
		t.Fatal("oversized schema did not reach the prompt intact")
	}
}

func TestPromptOversizedRequestDeliversOriginalTools(t *testing.T) {
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.ACPToolTransport = "prompt"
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
	blocks, err := plan.ensureFull()
	if err != nil {
		t.Fatal(err)
	}
	prompt := blocks[0]["text"].(string)
	if !strings.Contains(prompt, strings.Repeat("x", mcpCatalogBytes)) || strings.Contains(prompt, "only when selected") || !strings.Contains(prompt, requiredToolInstruction) || strings.Contains(prompt, "CLIENT-SIDE TOOL CALLING") {
		t.Fatal("named choice did not preserve the MCP contract")
	}
	if plan.nativeCatalog.exposed("small") || !plan.nativeCatalog.exposed("big") {
		t.Fatal("incorrect tool visibility")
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
	cfg, _ := setupMCPAndPromptAgents(t)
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
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	if plan.nativeCatalog == nil || plan.nativeCatalog.tier != catalogCompact || plan.opts.ConversationID != "" || len(plan.resumeNative) > 0 {
		t.Fatal("changed catalog should replay in a new isolated native turn")
	}
	if _, err := executeNonStreamACP(req, cfg, opts); mcpErrorStatus(err) != http.StatusConflict {
		t.Fatalf("accepted a second delivery of the same result: %v", err)
	}
	prompt := plan.full[0]["text"].(string)
	if strings.Count(prompt, "already ran lookup") != 1 || !strings.Contains(prompt, "Prior assistant tool calls:") || !strings.Contains(prompt, strings.Repeat("x", mcpCatalogBytes)) {
		t.Fatal("incomplete replay")
	}
}
