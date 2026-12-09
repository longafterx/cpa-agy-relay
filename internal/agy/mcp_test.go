package agy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestOversizedMCPCatalogPreservesDescriptionsAndArguments(t *testing.T) {
	var specs []json.RawMessage
	for i := 0; i < 135; i++ {
		f := map[string]any{"name": fmt.Sprintf("lookup_%d", i), "description": strings.Repeat("工具文字", 150),
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"description": map[string]any{"type": "string", "enum": []string{"preserve this"}}}, "required": []string{"description"}}}
		f["type"] = "function"
		raw, _ := json.Marshal(f)
		specs = append(specs, raw)
	}
	c, err := makeMCPCatalog(specs)
	if err != nil || len(c.tools) != len(specs) || c.fits() {
		t.Fatalf("catalog size %d: %v", len(c.tools), err)
	}
	for _, tool := range c.tools {
		b, _ := json.Marshal(tool)
		if tool.Description != strings.Repeat("工具文字", 150) || !tool.Meta["antigravity/alwaysLoad"] || !strings.Contains(string(b), `"enum":["preserve this"]`) {
			t.Fatalf("lost schema: %s", b)
		}
	}
}

func TestMCPPermissions(t *testing.T) {
	b := &mcpBridge{catalog: mcpCatalog{names: map[string]string{"lookup": "lookup"}}}
	for _, test := range []struct {
		title        string
		active, want bool
	}{
		{"mcp(ide-tools/lookup)", true, true}, {"mcp_ide-tools_lookup", true, true}, {"mcp(ide-tools/lookup)", false, false},
		{"run_command", true, false}, {"run_command mcp(ide-tools/lookup)", true, false}, {"mcp(ide-tools/other)", true, false},
	} {
		b.active.Store(test.active)
		raw, _ := json.Marshal(map[string]any{"toolCall": map[string]string{"title": test.title}})
		if got := b.permits(raw); got != test.want {
			t.Errorf("title %q, active=%v: %v", test.title, test.active, got)
		}
	}
}

// Run by TestMain as an agy child. It opens the actual embedded nc relay, then
// blocks its original ACP prompt on two native tool calls, just like agy.
func fakeMCPAgent() error {
	sid := fmt.Sprintf("fake-native-%d", os.Getpid())
	decoder := json.NewDecoder(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	relay := exec.Command("nc", "127.0.0.1", "1")
	in, err := relay.StdinPipe()
	if err != nil {
		return err
	}
	out, err := relay.StdoutPipe()
	if err != nil {
		return err
	}
	if err = relay.Start(); err != nil {
		return err
	}
	defer func() { in.Close(); relay.Wait() }()
	send := json.NewEncoder(in)
	receive := json.NewDecoder(out)
	rpc := func(id int, method string, params any) (acpMessage, error) {
		var reply acpMessage
		if err := send.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			return reply, err
		}
		err := receive.Decode(&reply)
		return reply, err
	}
	for {
		var req acpMessage
		if err := decoder.Decode(&req); err != nil {
			return err
		}
		var result any = struct{}{}
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentInfo": map[string]string{"version": "1.5.20"}}
		case "session/new":
			if _, err := rpc(1, "initialize", map[string]string{"protocolVersion": "2025-11-25"}); err != nil {
				return err
			}
			list, err := rpc(2, "tools/list", struct{}{})
			if err != nil || !strings.Contains(string(list.Result), "private_schema_marker") {
				return fmt.Errorf("MCP catalog %s: %v", list.Result, err)
			}
			result = map[string]any{"sessionId": sid}
		case "session/prompt":
			if strings.Contains(string(req.Params), "private_schema_marker") || strings.Contains(string(req.Params), "CLIENT-SIDE TOOL CALLING") {
				return fmt.Errorf("schema leaked into session/prompt")
			}
			for i := 0; i < 2; i++ {
				reply, err := rpc(i+3, "tools/call", map[string]any{"name": "lookup", "arguments": map[string]int{"step": i}})
				if err != nil || reply.Error != nil {
					return fmt.Errorf("tool reply: %v, %v", err, reply.Error)
				}
				if i == 1 {
					var data struct{ Content []struct{ Text string } }
					if json.Unmarshal(reply.Result, &data) != nil || len(data.Content) != 1 {
						return fmt.Errorf("invalid MCP result")
					}
					update := map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": data.Content[0].Text}}
					_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": update}})
				}
			}
			result = map[string]string{"stopReason": "end_turn"}
		}
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			return err
		}
	}
}

func ExerciseMCPRoundTrip(t *testing.T, checkAccount func([]byte)) {
	t.Helper()
	if len(relayBinary) == 0 {
		t.Skip("make test embeds the target platform relay")
	}
	t.Setenv("CPA_TEST_MCP_AGENT", "1")
	cfg := DefaultConfig()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := "agy"
	if runtime.GOOS == "windows" {
		name = "agy.exe"
	}
	cfg.BinaryPath = filepath.Join(t.TempDir(), name)
	if err := os.Link(self, cfg.BinaryPath); err != nil {
		t.Fatal(err)
	}
	cfg.ACPToolTransport = "mcp"
	cfg.RequestTimeout = "12s"
	opts := agyOptions{HasTools: true}
	req := Request{AuthID: "account", Headers: http.Header{}}
	chat := turnRequest{Messages: []chatMessage{{Role: "user", Content: json.RawMessage(`"lookup"`)}}, Tools: []json.RawMessage{json.RawMessage(`{"type":"function","name":"lookup","description":"private_schema_marker","parameters":{"type":"object"}}`)}}
	do := func() (agyResult, error) {
		request := req
		payload, err := marshalTestTurn(chat)
		if err != nil {
			return agyResult{}, err
		}
		request.Payload = payload
		return executeNonStreamACP(request, cfg, opts)
	}
	first, err := do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mcpTurns.cancelExcept(nil) })
	result := first
	if first.ConversationID == "" {
		t.Fatal("missing ACP session ID on parked tool call")
	}
	opts.ConversationID = first.ConversationID
	// Even a client normally routed to prompt transport must finish an
	// outstanding native call through the original MCP turn.
	req.Headers.Set("User-Agent", "deepseek-harness/0.2.2")
	for step := 0; step < 2; step++ {
		if len(result.toolCalls) != 1 || result.toolCalls[0].Function.Name != "lookup" {
			t.Fatalf("missing native call: %+v", result)
		}
		raw, _ := makeResponse(Request{Model: "test"}, result)
		if !strings.Contains(string(raw), result.toolCalls[0].ID) {
			t.Fatalf("call ID changed in output: %s", raw)
		}
		calls, _ := json.Marshal(result.toolCalls)
		id := result.toolCalls[0].ID
		chat.Messages = append(chat.Messages, chatMessage{Role: "assistant", ToolCalls: calls}, chatMessage{Role: "tool", ToolCallID: id, Content: json.RawMessage(`"client-result"`)})
		if step == 0 {
			body, _ := json.Marshal(map[string]any{"input": []any{map[string]string{"type": "function_call_output", "call_id": id, "output": "ok"}}})
			checkAccount(body)
			req.AuthID = "wrong"
			if _, err := do(); mcpErrorStatus(err) != 409 {
				t.Fatalf("misrouted result: %v", err)
			}
			req.AuthID = "account"
			opts.ConversationID = "different-session"
			if _, err := do(); mcpErrorStatus(err) != 409 {
				t.Fatalf("tool result with the wrong conversation: %v", err)
			}
			opts.ConversationID = first.ConversationID
			tool := &chat.Messages[len(chat.Messages)-1]
			valid := tool.Content
			tool.Content = json.RawMessage(`[{"type":"unsupported"}]`)
			if _, err := do(); mcpErrorStatus(err) != http.StatusBadRequest {
				t.Fatalf("invalid tool result: %v", err)
			}
			tool.Content = valid
		}

		// Two clients retry the same valid result. Only one can resume the turn.
		type reply struct {
			result agyResult
			err    error
		}
		replies := make(chan reply, 2)
		for range 2 {
			go func() {
				res, err := do()
				replies <- reply{res, err}
			}()
		}
		first, second := <-replies, <-replies
		if first.err != nil {
			first, second = second, first
		}
		if first.err != nil || mcpErrorStatus(second.err) != http.StatusConflict {
			t.Fatalf("concurrent results: got errors (%v, %v), want one success and one conflict", first.err, second.err)
		}
		result = first.result
	}
	if !result.nativeMCP || result.Response != "client-result" {
		t.Fatalf("final response %+v", result)
	}
	// Text resembling the legacy contract remains plain text in MCP mode.
	raw, err := makeResponse(Request{Model: "test"}, agyResult{nativeMCP: true, Response: "```tool_calls\n[{\"name\":\"lookup\"}]\n```"})
	if err != nil || !strings.Contains(string(raw), `"type":"output_text"`) {
		t.Fatalf("legacy parser invoked: %s", raw)
	}
}

func mcpErrorStatus(err error) int {
	if err == nil {
		return 0
	}
	return AsError(err).HTTPStatus
}

func TestMCPClientIsolationAndCancellation(t *testing.T) {
	if len(relayBinary) == 0 {
		t.Skip("make test embeds the relay")
	}
	t.Setenv("CPA_TEST_MCP_AGENT", "1")
	cfg := DefaultConfig()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := "agy"
	if runtime.GOOS == "windows" {
		name = "agy.exe"
	}
	cfg.BinaryPath = filepath.Join(t.TempDir(), name)
	if err := os.Link(self, cfg.BinaryPath); err != nil {
		t.Fatal(err)
	}
	cfg.ACPToolTransport = "mcp"
	opts := agyOptions{HasTools: true}
	req := Request{AuthID: "account", Payload: []byte(`{"input":[{"role":"user","content":"lookup"}],"tools":[{"type":"function","name":"lookup","description":"private_schema_marker"}]}`)}
	first := req
	first.Headers = http.Header{"Authorization": {"Bearer test-client-one"}}
	second := req
	second.Headers = http.Header{"Authorization": {"Bearer test-client-two"}}
	t.Cleanup(func() { mcpTurns.cancelExcept(nil) })
	r1, err := executeNonStreamACP(first, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := executeNonStreamACP(second, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	id1, id2 := r1.toolCalls[0].ID, r2.toolCalls[0].ID
	if id1 == id2 {
		t.Fatal("independent calls share an ID")
	}
	scope1, scope2 := mcpScope(first, cfg, opts), mcpScope(second, cfg, opts)
	if _, err := mcpTurns.claim(id1, scope2); mcpErrorStatus(err) != 409 {
		t.Fatalf("cross-client resume: %v", err)
	}
	w1, err := mcpTurns.claim(id1, scope1)
	if err != nil {
		t.Fatal(err)
	}
	w2, err := mcpTurns.claim(id2, scope2)
	if err != nil {
		t.Fatal(err)
	}
	if w1.turn.bridge.listener.Addr().String() == w2.turn.bridge.listener.Addr().String() {
		t.Fatal("catalogs share a listener")
	}
	w1.turn.cancel()
	w2.turn.cancel()
	for _, w := range []*mcpWaiter{w1, w2} {
		select {
		case <-w.turn.done:
		case <-time.After(7 * time.Second):
			t.Fatal("cancelled MCP process remained live")
		}
	}
}

func TestMCPToolChoice(t *testing.T) {
	tool := json.RawMessage(`{"type":"function","name":"f","parameters":{"type":"object"}}`)
	tests := []struct {
		choice         any
		size           int
		required, fail bool
	}{
		{"none", 0, false, false}, {"required", 1, true, false}, {"auto", 1, false, false},
		{map[string]any{"type": "function", "name": "f"}, 1, true, false},
		{map[string]any{"type": "function", "name": "unknown"}, 0, false, true},
	}
	for _, tc := range tests {
		req := fallbackRequest(t, []json.RawMessage{tool}, tc.choice)
		turn, err := decodeResponses(req.Payload)
		var c mcpCatalog
		if err == nil {
			c, err = makeMCPCatalog(turn.Tools)
		}
		required := turn.requiredTool
		if (err != nil) != tc.fail || len(c.tools) != tc.size || required != tc.required {
			t.Errorf("%v => %d, %v, %v", tc.choice, len(c.tools), required, err)
		}
	}
}
