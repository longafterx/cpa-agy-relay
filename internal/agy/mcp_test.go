package agy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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
		raw, _ := json.Marshal(map[string]any{"toolCall": map[string]string{"title": test.title}, "options": []any{map[string]string{"optionId": "once", "kind": "allow_once"}}})
		c := acpClient{mcp: b}
		if got := c.allowOption(raw) == "once"; got != test.want {
			t.Errorf("title %q, active=%v: %v", test.title, test.active, got)
		}
	}
}

func TestMCPFailedListWriteDoesNotPublishCatalog(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge := &mcpBridge{ctx: ctx, token: "test", listed: make(chan struct{})}
	server, client := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		bridge.serveConn(server)
	}()
	// net.Pipe is synchronous. Closing without reading forces the reply to fail.
	if _, err := fmt.Fprintln(client, "test\n"+`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); err != nil {
		t.Fatal(err)
	}
	client.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("MCP connection did not exit")
	}
	c := &acpClient{dead: make(chan struct{})}
	err := bridge.waitForCatalog(c, time.Millisecond)
	e := AsError(err)
	if !retryMCPSetup(err) || e.Code != codeMCPCatalog || e.HTTPStatus != 503 || !e.Retryable || e.RetryAfterSeconds != 5 {
		t.Fatalf("failed list write must not count as ready: %+v", *e)
	}
	cancel()
	if err := bridge.waitForCatalog(c, time.Second); err != context.Canceled || retryMCPSetup(err) {
		t.Fatalf("canceled startup: %v", err)
	}
}

// Run by TestMain as an agy child. It opens the actual embedded nc relay, then
// blocks its original ACP prompt on two native tool calls, just like agy.
func fakeMCPAgent() error {
	sid := fmt.Sprintf("fake-native-%d", os.Getpid())
	turnUsage := os.Getenv("CPA_TEST_MCP_TURN_USAGE") == "true"
	discovery := os.Getenv("CPA_TEST_MCP_DISCOVERY")
	const pollError = "E1217 17:12:56.123472  25 errorreport.go:287] Failed to poll FetchAvailableModels: Post private-endpoint: EOF\n"
	writeLog := func(line string) error {
		if i := slices.Index(os.Args, "--log-file"); i >= 0 && i+1 < len(os.Args) {
			return os.WriteFile(os.Args[i+1], []byte(line), 0600)
		}
		_, err := fmt.Fprint(os.Stderr, line)
		return err
	}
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
		failSetup := false
		if trace := os.Getenv("CPA_TEST_MCP_DISCOVERY_TRACE"); trace != "" {
			_, err := os.Stat(trace)
			failSetup = os.IsNotExist(err) || os.Getenv("CPA_TEST_MCP_ALWAYS_FAIL") == "1"
			if req.Method == "session/new" || req.Method == "session/resume" || req.Method == "session/prompt" || req.Method == "session/set_model" {
				file, err := os.OpenFile(trace, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				fmt.Fprintln(file, req.Method, sid)
				file.Close()
			}
		}
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentInfo": map[string]string{"version": "1.5.20"},
				"agentCapabilities": map[string]any{
					"promptCapabilities":  map[string]bool{"audio": true, "embeddedContext": true},
					"sessionCapabilities": map[string]any{"resume": struct{}{}},
					"_meta":               map[string]any{"antigravity": map[string]bool{"turnUsage": turnUsage}},
				}}
		case "session/new", "session/resume":
			if req.Method == "session/resume" {
				if os.Getenv("CPA_TEST_MCP_GONE") == "1" {
					if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "session not found"}}); err != nil {
						return err
					}
					continue
				}
				var params struct{ SessionID string }
				if err := json.Unmarshal(req.Params, &params); err != nil {
					return err
				}
				sid = params.SessionID
			}
			if _, err := rpc(1, "initialize", map[string]string{"protocolVersion": "2025-11-25"}); err != nil {
				return err
			}
			list, err := rpc(2, "tools/list", struct{}{})
			if err != nil || !strings.Contains(string(list.Result), "private_schema_marker") {
				return fmt.Errorf("MCP catalog %s: %v", list.Result, err)
			}
			session := map[string]any{"sessionId": sid}
			if !failSetup || discovery != "" {
				session["models"] = json.RawMessage(`{"availableModels":[{"modelId":"test"}]}`)
			}
			if failSetup && (discovery == "poll" || discovery == "reject") {
				if err := writeLog(pollError + strings.Repeat("other startup messages\n", 256)); err != nil {
					return err
				}
			}
			if discovery == "noise" {
				if err := writeLog(strings.Replace(pollError, "FetchAvailableModels", "ListExperiments", 1)); err != nil {
					return err
				}
			}
			result = session
		case "session/set_model":
			if discovery == "reject" {
				if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "Unknown model ID: absent"}}); err != nil {
					return err
				}
				continue
			}
		case "session/prompt":
			if history := os.Getenv("CPA_TEST_MCP_HISTORY"); history != "" {
				f, err := os.OpenFile(history, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				fmt.Fprintln(f, string(req.Params))
				f.Close()
				if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": "fixture reply"}}}}); err != nil {
					return err
				}
				result = map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 10, "outputTokens": 2}}
				break
			}
			if discovery == "late" {
				if err := writeLog(pollError); err != nil {
					return err
				}
			}
			if strings.Contains(string(req.Params), "private_schema_marker") || strings.Contains(string(req.Params), "CLIENT-SIDE TOOL CALLING") {
				return fmt.Errorf("schema leaked into session/prompt")
			}
			// One generation can request two native calls before the next model reply.
			if turnUsage {
				// No transcript exists on the in-memory path. A context gauge alone
				// must not replace the cumulative totals from the model update.
				for _, update := range []string{
					`{"sessionUpdate":"usage_update","used":19,"size":1048576,"_meta":{"antigravity":{"turnUsage":{"inputTokens":10,"outputTokens":4,"cachedReadTokens":5,"cachedWriteTokens":0,"thoughtTokens":3,"totalTokens":19}}}}`,
					`{"sessionUpdate":"usage_update","used":19,"size":1048576}`,
				} {
					if os.Getenv("CPA_TEST_DROP_USAGE") == "1" {
						continue
					}
					if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": sid, "update": json.RawMessage(update)}}); err != nil {
						return err
					}
				}
			} else {
				home, err := os.UserHomeDir()
				if err != nil {
					return err
				}
				dir := filepath.Join(StateDir(home), "brain", sid, ".system_generated", "logs")
				if err := os.MkdirAll(dir, 0700); err != nil {
					return err
				}
				rows := `{"step_index":0,"type":"USER_INPUT","status":"DONE"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","input_tokens":10,"cache_read_tokens":5,"output_tokens":4,"tool_calls":[{"name":"mcp_ide-tools_lookup"},{"name":"mcp_ide-tools_lookup"}]}
`
				if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(rows), 0600); err != nil {
					return err
				}
			}
			for i := 0; i < 2; i++ {
				if turnUsage {
					if err := fakeMCPApproval(encoder, decoder, sid, i); err != nil {
						return err
					}
				}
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
			result = map[string]any{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 12, "cachedReadTokens": 15, "outputTokens": 7, "thoughtTokens": 5}}
		}
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			return err
		}
	}
}

// The CLI runs the same hook before and after the ACP permission round trip.
func fakeMCPApproval(encoder *json.Encoder, decoder *json.Decoder, sid string, i int) error {
	hook := fmt.Sprintf(`{"stepIdx":%d,"toolCall":{"name":"mcp_ide-tools_lookup","id":"tool-%d"}}`, 10+i, i)
	run := func() error {
		cmd := exec.Command("nc", "gate")
		cmd.Stdin = strings.NewReader(hook)
		if out, err := cmd.Output(); err != nil || !strings.Contains(string(out), `"decision":"allow"`) {
			return fmt.Errorf("gate approval: %s, %v", out, err)
		}
		return nil
	}
	if err := run(); err != nil {
		return err
	}
	permission := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/request_permission","params":{"sessionId":%q,"toolCall":{"toolCallId":"tool-%d","name":"mcp_ide-tools_lookup"},"options":[{"optionId":"once","kind":"allow_once"}]}}`, 99+i, sid, i)
	if err := encoder.Encode(json.RawMessage(permission)); err != nil {
		return err
	}
	var approval acpMessage
	if err := decoder.Decode(&approval); err != nil || !strings.Contains(string(approval.Result), `"optionId":"once"`) {
		return fmt.Errorf("native call was not approved: %s, %v", approval.Result, err)
	}
	return run()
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
	cfg.MCPMaxConcurrent = 1
	cfg.MCPMaxConcurrentPerAccount = 1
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
	if first.Usage != (agyUsage{InputTokens: 15, CacheReadTokens: 5, OutputTokens: 4, TotalTokens: 19}) {
		t.Fatalf("first native handoff usage: %+v", first.Usage)
	}
	result := first
	if first.ConversationID == "" {
		t.Fatal("missing ACP session ID on parked tool call")
	}
	opts.ConversationID = first.ConversationID
	// A client version or User-Agent change must preserve a parked turn.
	req.Headers.Set("User-Agent", "deepseek-harness/0.2.2")
	for step := 0; step < 2; step++ {
		if step == 1 && result.Usage != (agyUsage{}) {
			t.Fatalf("second tool from the same generation was charged again: %+v", result.Usage)
		}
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
	if result.Usage != (agyUsage{InputTokens: 12, CacheReadTokens: 10, OutputTokens: 3, TotalTokens: 15}) {
		t.Fatalf("final native reply must carry only the remaining usage: %+v", result.Usage)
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
	if r1.Usage.TotalTokens != 19 || r2.Usage.TotalTokens != 19 {
		t.Fatalf("usage before cancellation: first=%+v second=%+v", r1.Usage, r2.Usage)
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
