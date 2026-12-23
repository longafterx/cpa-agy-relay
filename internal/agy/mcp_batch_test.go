package agy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

const batchToolSpec = `{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"n":{"type":"integer","minimum":1}},"required":["n"],"additionalProperties":false}}`
const validPair = `{"calls":[{"name":"lookup","arguments":{"n":1}},{"name":"lookup","arguments":{"n":2}}]}`

func batchCatalog(t *testing.T, tools, settings string, enabled bool) (turnRequest, mcpCatalog) {
	t.Helper()
	chat, err := decodeResponses([]byte(`{"input":"lookup","tools":[` + tools + `]` + settings + `}`))
	if err != nil {
		t.Fatal(err)
	}
	cat, err := planMCPCatalog(&chat, enabled)
	if err != nil {
		t.Fatal(err)
	}
	if !cat.fits() {
		t.Fatal("native list exceeds budget")
	}
	return chat, cat
}

func TestBatchSelection(t *testing.T) {
	t.Parallel()
	const yes = `,"parallel_tool_calls":true`
	const extra = `,{"type":"function","name":"other"}`
	huge := strings.Replace(batchToolSpec, `"minimum":1`, `"minimum":1,"description":"`+strings.Repeat("z", mcpCatalogBytes)+`"`, 1)
	for _, tc := range []struct {
		name, tools, settings string
		enabled               bool
		tier, wrapper         string
		limit                 int
	}{
		{"off", batchToolSpec, yes, false, catalogFull, "", 0},
		{"omitted", batchToolSpec, "", true, catalogFull, "", 0},
		{"serial", batchToolSpec, `,"parallel_tool_calls":false`, true, catalogFull, "", 0},
		{"auto", batchToolSpec, yes, true, catalogFull, "relay_batch", 8},
		{"none", batchToolSpec, yes + `,"tool_choice":"none"`, true, catalogFull, "", 0},
		{"forced", batchToolSpec, yes + `,"tool_choice":{"type":"function","name":"lookup"}`, true, catalogFull, "", 0},
		{"collision", batchToolSpec + `,{"type":"function","name":"relay_batch"}`, yes, true, catalogFull, "", 0},
		{"compact", batchToolSpec + `,` + string(fallbackTool("big", strings.Repeat("z", mcpCatalogBytes))), yes, true, catalogCompact, "relay_batch", 8},
		{"large single", huge, yes, false, catalogWrapped, "relay_call", 1},
		{"large serial", huge, `,"parallel_tool_calls":false`, true, catalogWrapped, "relay_call", 1},
		{"large batch", huge, yes, true, catalogWrapped, "relay_batch", 8},
		{"large collision", huge + `,{"type":"function","name":"relay_batch"}`, yes, true, catalogWrapped, "relay_dispatch_1", 8},
		{"filter first", huge + extra, yes + `,"tool_choice":{"type":"function","name":"other"}`, true, catalogFull, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat, c := batchCatalog(t, tc.tools, tc.settings, tc.enabled)
			if c.tier != tc.tier || c.wrapper != tc.wrapper || c.limit != tc.limit {
				t.Fatalf("tier=%s wrapper=%s limit=%d", c.tier, c.wrapper, c.limit)
			}
			if c.tier != catalogWrapped {
				return
			}
			if !strings.Contains(chat.nativeContext, strings.Repeat("z", mcpCatalogBytes)) || c.exposed("lookup") || !c.exposed(c.wrapper) {
				t.Fatal("lost original schema or directly exposed wrapped target")
			}
			_, err := c.expand(c.wrapper, []byte(validPair))
			if (err == nil) != (tc.limit > 1) {
				t.Fatalf("parallel constraints: %v", err)
			}
			if calls, err := c.expand(c.wrapper, []byte(`{"calls":[{"name":"lookup","arguments":{"n":1}}]}`)); err != nil || len(calls) != 1 || calls[0].Function.Name != "lookup" {
				t.Fatal("single call could not be dispatched")
			}
		})
	}
}

func TestBatchValidation(t *testing.T) {
	t.Parallel()
	_, c := batchCatalog(t, batchToolSpec+`,{"type":"function","name":"other"}`, `,"parallel_tool_calls":true,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`, true)
	if c.exposed("other") {
		t.Fatal("tool_choice filter ignored")
	}
	for _, tc := range []struct{ name, args string }{
		{"empty", `{"calls":[]}`},
		{"single", `{"calls":[{"name":"lookup","arguments":{"n":1}}]}`},
		{"nested", strings.Replace(validPair, "lookup", "relay_batch", 1)},
		{"not allowed", strings.Replace(validPair, "lookup", "other", 1)},
		{"unknown", strings.Replace(validPair, "lookup", "shell", 1)},
		{"missing", strings.Replace(validPair, `"n":2`, "", 1)},
		{"wrong type", strings.Replace(validPair, `"n":2`, `"n":"2"`, 1)},
		{"extra key", strings.Replace(validPair, `"n":2`, `"n":2,"x":3`, 1)},
		{"null", strings.Replace(validPair, `{"n":2}`, "null", 1)},
		{"invalid last", strings.Replace(validPair, `"n":2`, `"n":0`, 1)},
		{"too many", `{"calls":[` + strings.TrimSuffix(strings.Repeat(`{"name":"lookup","arguments":{"n":2}},`, 9), ",") + `]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if calls, err := c.expand(c.wrapper, []byte(tc.args)); err == nil || len(calls) != 0 {
				t.Fatal("invalid batch yielded client calls")
			}
		})
	}
	if c.exposed("run_command") {
		t.Fatal("local tool exposed")
	}
	_, other := batchCatalog(t, `{"type":"function","name":"lookup","parameters":{"$ref":"file:///non-existent"}}`, `,"parallel_tool_calls":true`, true)
	if _, err := other.expand(other.wrapper, []byte(validPair)); err == nil {
		t.Fatal("external schema accepted")
	}
}

func TestBatchNamespaceAndCustom(t *testing.T) {
	t.Parallel()
	chat, c := batchCatalog(t, batchToolSpec+`,{"type":"namespace","name":"edit","tools":[{"type":"custom","name":"patch"}]}`, `,"parallel_tool_calls":true`, true)
	raw := fmt.Sprintf(`{"calls":[{"name":"lookup","arguments":{"n":9007199254740993}},{"name":%q,"arguments":{"input":"raw"}}]}`, c.tools[1].Name)
	calls, err := c.expand(c.wrapper, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	_, items, err := finalBody(newEnvelope(Request{}), Request{turn: &chat}, agyResult{nativeMCP: true, toolCalls: calls}, "")
	if err != nil || len(items) != 2 || items[0]["arguments"] != `{"n":9007199254740993}` || items[1]["name"] != "patch" || items[1]["namespace"] != "edit" || items[1]["type"] != "custom_tool_call" || items[1]["input"] != "raw" {
		t.Fatalf("wrong output %#v %v", items, err)
	}
	results := []responseObject{
		{"type": "custom_tool_call_output", "call_id": calls[1].ID, "output": "client rejected patch"},
		{"type": "function_call_output", "call_id": calls[0].ID, "output": []responseObject{{"type": "input_text", "text": "fixture"}}},
	}
	payload, _ := json.Marshal(responseObject{"input": results})
	reply, err := decodeResponses(payload)
	if err != nil {
		t.Fatal(err)
	}
	w := mcpWaiter{turn: &mcpTurn{identities: chat.identities}, call: &mcpInvocation{calls: calls, wrapped: true}}
	ordered, err := w.orderedResults(reply.Messages)
	if err != nil {
		t.Fatal(err)
	}
	content, _, err := w.resultContent(ordered)
	if err != nil || len(content) != 4 || content[1]["text"] != "fixture" || content[3]["text"] != "client rejected patch" {
		t.Fatalf("mixed result pairing: %v, %v", content, err)
	}
}

// Exercise the same registry, input decoder, scheduler and reply path as an
// in-flight native MCP call, without a CLI or wall-clock sleeps.
func ExerciseBatchRoundTrip(t *testing.T, check func([]byte, bool)) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.MCPBatch = true
	opts := agyOptions{HasTools: true}
	chat, c := batchCatalog(t, batchToolSpec, `,"parallel_tool_calls":true`, true)
	calls, err := c.expand(c.wrapper, []byte(validPair))
	if err != nil || len(calls) != 2 || calls[0].ID == calls[1].ID {
		t.Fatalf("expand: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := Request{AuthID: "account", Headers: http.Header{"Authorization": {"Bearer fixture"}}}
	scope := mcpScope(req, cfg, opts)
	sid := "fixture"
	turn := &mcpTurn{authID: req.AuthID, ctx: ctx, cancel: cancel, scope: scope, bridge: &mcpBridge{catalog: c}, identities: chat.identities, done: make(chan struct{})}
	turn.sessionID.Store(&sid)
	if err = mcpTurns.start(turn, cfg); err != nil {
		t.Fatal(err)
	}
	defer mcpTurns.finish(turn)
	inv := &mcpInvocation{calls: calls, wrapped: true, answer: make(chan []map[string]any, 1)}
	raw, _ := json.Marshal(calls)
	history := append(chat.Messages, chatMessage{Role: "assistant", ToolCalls: raw})
	if err = mcpTurns.park(turn, inv, convKey("", nil, history)); err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if owner, ok := MCPCallOwner(c.ID); !ok || owner != "account" {
			t.Fatal("child is not routable")
		}
	}
	w, err := mcpTurns.peek(calls[1].ID, scope)
	if err != nil {
		t.Fatal(err)
	}
	body := func(outputs ...string) []byte {
		input := []responseObject{{"role": "user", "content": "lookup"}}
		for _, call := range calls {
			item, _ := responseCall(call, chat.identities["lookup"])
			input = append(input, item)
		}
		for i, id := range outputs {
			input = append(input, responseObject{"type": "function_call_output", "call_id": id, "output": []string{"denied by client", "ok"}[i]})
		}
		b, _ := json.Marshal(responseObject{"input": input, "tools": chat.Tools, "parallel_tool_calls": true})
		return b
	}
	a, b := calls[0].ID, calls[1].ID
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"partial", body(a)}, {"duplicate", body(b, b)}, {"foreign", body(b, MCPCallPrefix+mcpSecret(16))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := req
			r.Payload = tc.body
			check(tc.body, false)
			if _, err := planACP(r, opts, cfg); mcpErrorStatus(err) != 409 {
				t.Fatalf("bad result accepted: %v", err)
			}
		})
	}
	req.Payload = body(b, a)
	check(req.Payload, true)
	for _, tc := range []struct {
		name   string
		modify func(*Request)
	}{
		{"cross client", func(r *Request) { r.Headers = nil }},
		{"cross account", func(r *Request) { r.AuthID = "different" }},
		{"altered history", func(r *Request) {
			r.Payload = []byte(strings.Replace(string(r.Payload), `"content":"lookup"`, `"content":"changed"`, 1))
		}},
		{"wrong kind", func(r *Request) {
			r.Payload = []byte(strings.Replace(string(r.Payload), "function_call_output", "custom_tool_call_output", 1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := req
			tc.modify(&r)
			if _, err := planACP(r, opts, cfg); mcpErrorStatus(err) != 409 {
				t.Fatalf("invalid resume: %v", err)
			}
		})
	}
	// A single valid result delivery must win, even if both retries passed preflight.
	plans := make([]*acpPlan, 2)
	for i := range plans {
		plans[i], err = planACP(req, opts, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer plans[i].release()
	}
	errs := make(chan error, 2)
	for _, p := range plans {
		go func() { _, err := p.executeNativeMCP(ctx, req, nil, nil); errs <- err }()
	}
	select {
	case parts := <-inv.answer:
		if len(parts) != 4 || parts[1]["text"] != "ok" || parts[3]["text"] != "denied by client" || !strings.Contains(parts[0]["text"].(string), a) {
			t.Fatal("lost ordered refusal or result")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no result delivered")
	}
	close(turn.done)
	x, y := <-errs, <-errs
	if x == nil {
		x, y = y, x
	}
	if mcpErrorStatus(x) != 409 || y != nil {
		t.Fatalf("concurrent claims: %v %v", x, y)
	}
	for _, id := range []string{a, b} {
		if _, ok := MCPCallOwner(id); ok {
			t.Fatal("consumed ID still pending")
		}
	}
	mcpTurns.expire(w)
	if ctx.Err() != nil {
		t.Fatal("late timer cancelled claimed turn")
	}
}

func TestBatchLifetime(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"timeout", "cancel", "finish"} {
		t.Run(action, func(t *testing.T) {
			r := mcpTurnRegistry{live: map[*mcpTurn]bool{}, waiting: map[string]*mcpWaiter{}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			turn := &mcpTurn{ctx: ctx, cancel: cancel}
			if err := r.start(turn, DefaultConfig()); err != nil {
				t.Fatal(err)
			}
			defer r.finish(turn)
			inv := &mcpInvocation{calls: []toolcall.Call{{ID: "a"}, {ID: "b"}}}
			if err := r.park(turn, inv, ""); err != nil {
				t.Fatal(err)
			}
			w, _ := r.peek("b", "")
			switch action {
			case "timeout":
				r.expire(w)
			case "cancel":
				r.cancelCall("b", "")
			case "finish":
				r.finish(turn)
			}
			if action != "finish" && ctx.Err() == nil {
				t.Fatal("turn survived cancellation")
			}
			if len(r.waiting) != 0 {
				t.Fatal("orphaned child IDs")
			}
		})
	}
}

func TestMCPResultWait(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	if cfg.MCPResultTimeout != "5m" {
		t.Fatalf("default result timeout = %q", cfg.MCPResultTimeout)
	}
	turn := &mcpTurn{ctx: context.Background()}
	if got := turn.resultWait(); got != 5*time.Minute {
		t.Fatalf("default wait = %v, must cover a 168s compaction", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	turn.ctx = ctx
	if got := turn.resultWait(); got <= 0 || got > time.Minute {
		t.Fatalf("result wait exceeds remaining request budget: %v", got)
	}
}

func TestMCPResultTimeoutExpiresWholeBatch(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfig([]byte("mcp-result-timeout: 25ms"))
	if err != nil || cfg.MCPResultTimeout != "25ms" {
		t.Fatalf("timeout config = %q, %v", cfg.MCPResultTimeout, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := mcpTurnRegistry{live: map[*mcpTurn]bool{}, waiting: map[string]*mcpWaiter{}}
	turn := &mcpTurn{ctx: ctx, cancel: cancel, resultTimeout: cfg.MCPResultTimeout}
	if err := r.start(turn, cfg); err != nil {
		t.Fatal(err)
	}
	defer r.finish(turn)
	if err := r.park(turn, &mcpInvocation{calls: []toolcall.Call{{ID: "a"}, {ID: "b"}}}, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("configured timeout did not cancel the turn")
	}
	for _, id := range []string{"a", "b"} {
		if _, err := r.claim(id, ""); mcpErrorStatus(err) != 409 {
			t.Fatalf("late result %s: %v", id, err)
		}
	}
	if len(r.waiting) != 0 {
		t.Fatal("orphaned child IDs")
	}
}

func TestMCPBatchConfig(t *testing.T) {
	t.Parallel()
	cfg, err := ParseConfig([]byte("mcp_batch: true"))
	if err != nil || !cfg.MCPBatch || DefaultConfig().MCPBatch {
		t.Fatalf("incorrect config: %v", err)
	}
	if _, err := ParseConfig([]byte("mcp_batch: sometimes")); err == nil {
		t.Fatal("invalid boolean accepted")
	}
}

func TestMCPOptionalBatchBudget(t *testing.T) {
	t.Parallel()
	_, c := batchCatalog(t, batchToolSpec, `,"parallel_tool_calls":true`, false)
	data, _ := json.Marshal(c.listedTools())
	padding := strings.Repeat("x", mcpCatalogBytes-len(data)-28)
	spec := strings.Replace(batchToolSpec, `"name"`, `"description":"`+padding+`","name"`, 1)
	_, c = batchCatalog(t, spec, `,"parallel_tool_calls":true`, true)
	if c.tier != catalogFull || c.wrapper != "" || len(c.tools) != 1 || c.tools[0].Description != padding {
		t.Fatal("optional wrapper displaced original definition")
	}
}

func TestMCPUnsplitLargeContextFailsClosed(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.MaxPromptBytes = 0
	opts := agyOptions{HasTools: true}
	req := fallbackRequest(t, []json.RawMessage{fallbackTool("huge", strings.Repeat("字", acpTextBudget))}, "auto")
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	if _, err := plan.ensureFull(); mcpErrorStatus(err) != 413 {
		t.Fatalf("silently truncated native instructions: %v", err)
	}
}

func TestBatchMeasurements(t *testing.T) {
	t.Parallel()
	r := agyResult{trace: &mcpTrace{tier: catalogWrapped, state: usageReported, offered: true, batchSize: 7}}
	values := mcpMeasurementValues(t, r.measurements(time.Now()))
	if values["mcp.catalog_wrapped"] != 1 || values["mcp.batch_offered"] != 1 || values["mcp.batch_used"] != 1 || values["mcp.batch_calls"] != 7 {
		t.Fatalf("measurements: %v", values)
	}
}
