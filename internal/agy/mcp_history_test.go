package agy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMCPHistoryReuse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Request, map[string]any)
		hit    bool
	}{
		{"exact", nil, true},
		{"stale", nil, false},
		{"client", func(r *Request, _ map[string]any) { r.Headers.Set("Authorization", "other") }, false},
		{"account", func(r *Request, _ map[string]any) { r.AuthID = "other" }, false},
		{"handoff", func(r *Request, _ map[string]any) { r.Headers.Set(handoffHeader, "true") }, false},
		{"directives", func(_ *Request, b map[string]any) { b["instructions"] = "different" }, false},
		{"parallel permission", func(_ *Request, b map[string]any) { b["parallel_tool_calls"] = true }, false},
		{"catalog", func(_ *Request, b map[string]any) {
			b["tools"] = []json.RawMessage{fallbackTool("changed", "private_schema_marker")}
		}, false},
		{"edited history", func(_ *Request, b map[string]any) { b["input"].([]responseObject)[0]["content"] = "edited old text" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := setupMCPAndPromptAgents(t)
			cfg.MCPBatch = true
			defer dropAllConvs()
			path := cfg.Workdir + "/native-prompts"
			t.Setenv("CPA_TEST_MCP_HISTORY", path)
			t.Setenv("CPA_TEST_MCP_DISCOVERY_TRACE", path+".trace")
			t.Setenv("CPA_TEST_MCP_DISCOVERY", "noise")
			if tc.name == "stale" {
				t.Setenv("CPA_TEST_MCP_GONE", "1")
			}
			req := Request{AuthID: "account", Headers: http.Header{}}
			body := map[string]any{"tools": []json.RawMessage{fallbackTool("lookup", "private_schema_marker")}, "input": []responseObject{{"role": "user", "content": "original old text"}}}
			run := func() agyResult {
				data, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req.Payload = data
				r, err := executeNonStreamACP(req, cfg, agyOptions{HasTools: true})
				if err != nil || r.Response != "fixture reply" {
					t.Fatalf("unexpected result %q: %v", r.Response, err)
				}
				return r
			}
			first := run()
			body["input"] = append(body["input"].([]responseObject), responseObject{"role": "assistant", "phase": "final_answer", "content": []responseObject{{"type": "output_text", "text": first.Response}}}, responseObject{"role": "user", "content": "next request"})
			if tc.change != nil {
				tc.change(&req, body)
			}
			follow := run()
			data, _ := os.ReadFile(path)
			prompts := strings.Split(strings.TrimSpace(string(data)), "\n")
			trace, _ := os.ReadFile(path + ".trace")
			if len(prompts) != 2 || !strings.Contains(prompts[1], "next request") || strings.Contains(prompts[1], "old text") == tc.hit || (first.ConversationID == follow.ConversationID) != tc.hit {
				t.Fatalf("want hit %v, trace %s prompts %s", tc.hit, trace, data)
			}
			if (mcpMeasurementValues(t, follow.measurements(time.Now()))["acp.history_reused"] == 2) != tc.hit {
				t.Fatal("incorrect reuse measurement")
			}
			if strings.Contains(string(trace), "session/resume") != (tc.hit || tc.name == "stale") {
				t.Fatalf("incorrect resume: %s", trace)
			}
		})
	}
}

func TestMCPHistoryAtStreamCompletion(t *testing.T) {
	cfg, _ := setupMCPAndPromptAgents(t)
	defer dropAllConvs()
	t.Setenv("CPA_TEST_MCP_HISTORY", cfg.Workdir+"/native-prompts")
	req := fallbackRequest(t, []json.RawMessage{fallbackTool("lookup", "private_schema_marker")}, "auto")
	opts := agyOptions{HasTools: true}
	follow, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer follow.release()
	follow.chatReq.Messages = append(follow.chatReq.Messages,
		chatMessage{Role: "assistant", Content: json.RawMessage(`"fixture reply"`)},
		chatMessage{Role: "user", Content: json.RawMessage(`"next"`)})
	for _, fail := range []bool{true, false} {
		closed := false
		req.output.Emit = func(_ string, frame []byte) error {
			if fail && strings.Contains(string(frame), "event: response.completed") {
				return fmt.Errorf("delivery failed")
			}
			return nil
		}
		req.output.Close = func(_ string, err error) {
			closed = true
			cp, release := follow.takeNative(req)
			if release != nil {
				release()
			}
			if (err != nil) != fail || (cp == nil) != fail {
				t.Errorf("at close: failed delivery=%t, reusable=%t, error=%v", fail, cp != nil, err)
			}
		}
		executeStreamACP(req, cfg, opts)
		if !closed {
			t.Fatal("missing stream close")
		}
	}
}

func TestMCPCheckpointLifecycle(t *testing.T) {
	defer dropAllConvs()
	req := Request{AuthID: "account"}
	chat, _ := batchCatalog(t, batchToolSpec, "", false)
	plan := acpPlan{cfg: DefaultConfig(), chatReq: chat}
	follow := plan
	follow.chatReq.Messages = append(append([]chatMessage{}, chat.Messages...), chatMessage{Role: "assistant", Content: json.RawMessage(`"done"`)}, chatMessage{Role: "user", Content: json.RawMessage(`"continue"`)})
	save := func() *mcpCheckpoint {
		cp := reserveMCPCheckpoint("", "sid", &mcpPages{})
		plan.retainNative(req, agyResult{Response: "done", checkpoint: cp})
		return cp
	}
	expectMiss := func() {
		t.Helper()
		if cp, release := follow.takeNative(req); cp != nil {
			release()
			t.Fatal("reused unavailable checkpoint")
		}
	}
	cp := save()
	cp.created = time.Now().Add(-acpConvIdleTTL)
	expectMiss()
	save()
	_, release, err := claimConv("", "", "sid")
	if err != nil {
		t.Fatal(err)
	}
	release()
	expectMiss()
	save()
	ready := make(chan func(), 2)
	for range 2 {
		go func() { _, done := follow.takeNative(req); ready <- done }()
	}
	a, b := <-ready, <-ready
	if (a == nil) == (b == nil) {
		t.Fatal("expected one history claimant")
	}
	if a == nil {
		a = b
	}
	defer a()
	if _, done, err := claimConv("", "", "sid"); mcpErrorStatus(err) != 409 {
		if done != nil {
			done()
		}
		t.Fatalf("explicit resume while busy: %v", err)
	}
	expectMiss()
}

func TestMCPPagedBatchHistory(t *testing.T) {
	t.Parallel()
	raw, _ := json.Marshal(strings.Repeat("界", 5000))
	first := chatMessage{Role: "tool", ToolCallID: "call_a", Content: raw}
	second := chatMessage{Role: "tool", ToolCallID: "call_b", Content: json.RawMessage(`"denied by client"`)}
	messages := []chatMessage{{Role: "user"}, {Role: "assistant"}, second, first}
	ordered := []chatMessage{first, second}
	w := mcpWaiter{call: &mcpInvocation{wrapped: true}}
	content, index, err := w.resultContent(ordered)
	if err != nil {
		t.Fatal(err)
	}
	var original mcpPages
	got, stats := original.prepare(content, "reader")
	original.noteSource(messages, ordered, true, got, stats)
	oldID := firstPageID(t, &original, got[0]["text"].(string))
	text := original.entries[oldID].text
	pos := strings.Index(text, "calls[1]")
	if pos <= 0 || !strings.Contains(index, fmt.Sprintf("calls[1] offset=%d ", pos)) || !strings.Contains(text[pos:], "denied by client") {
		t.Fatal("batch lost order or denial")
	}
	cp := mcpCheckpoint{sources: original.sources}
	original.close()
	restored, notice := cp.restorePages(messages, "reader")
	if restored == nil {
		t.Fatal("matching batch was not restored")
	}
	defer restored.close()
	newID := firstPageID(t, restored, notice)
	if newID == oldID || restored.entries[newID].text != text {
		t.Fatal("old handle leaked or batch contents changed")
	}
	if _, err := restored.read([]byte(fmt.Sprintf(`{"result_id":%q}`, oldID))); err == nil {
		t.Fatal("old handle still valid")
	}
	messages[2].Content = json.RawMessage(`[{"type":"input_image","image_url":"https://example.invalid/private"}]`)
	if pages, _ := cp.restorePages(messages, "reader"); pages != nil {
		t.Fatal("accepted media for page restoration")
	}
}

// A local admission refusal must leave a matching follow-up reusable.
func TestMCPBusyPreservesHistory(t *testing.T) {
	defer dropAllConvs()
	req := Request{AuthID: "B"}
	chat, cat := batchCatalog(t, batchToolSpec, "", false)
	chat.Messages[0].Content = mustRawText(t, strings.Repeat("x", 220000))
	plan := acpPlan{cfg: DefaultConfig(), chatReq: chat, nativeCatalog: &cat}
	cp := reserveMCPCheckpoint("", "sid", &mcpPages{})
	plan.retainNative(req, agyResult{Response: "done", checkpoint: cp})
	plan.chatReq.Messages = append(plan.chatReq.Messages, chatMessage{Role: "assistant", Content: mustRawText(t, "done")}, chatMessage{Role: "user", Content: mustRawText(t, "next")})
	defer plan.release()
	home := t.TempDir()
	for i := range 4 {
		turn := &mcpTurn{authID: "A", home: home}
		if i == 3 {
			turn.authID, turn.home = req.AuthID, plan.cfg.AccountHome
		}
		if err := mcpTurns.start(turn, DefaultConfig()); err != nil {
			t.Fatal(err)
		}
		defer mcpTurns.finish(turn)
	}
	checkBusy := func() {
		t.Helper()
		_, err := plan.executeNativeMCP(context.Background(), req, nil, func() { t.Error("stream committed before admission") })
		if pe := AsError(err); pe.HTTPStatus != 503 || pe.Code != CodeRequestScoped || pe.Retryable {
			t.Fatalf("expected request-scoped capacity refusal, got %+v", *pe)
		}
	}
	checkBusy() // Global limit reached.
	plan.cfg.MCPMaxConcurrent, plan.cfg.MCPMaxConcurrentPerAccount = 5, 1
	checkBusy() // Global slot available but B is at its own limit.
	if got, release := plan.takeNative(req); got == nil {
		t.Fatal("busy request consumed the reusable conversation")
	} else {
		release()
	}
}
