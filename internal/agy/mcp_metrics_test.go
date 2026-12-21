package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mcpMeasurementValues(t *testing.T, measurements []UsageMeasurement) map[string]int64 {
	t.Helper()
	values := make(map[string]int64)
	for _, m := range measurements {
		if _, duplicate := values[m.Name]; duplicate || m.Value < 0 || m.Unit == "" {
			t.Fatalf("invalid measurement %+v", m)
		}
		values[m.Name] = m.Value
	}
	return values
}

func TestMCPStageTiming(t *testing.T) {
	now := time.Now()
	at := func(ms int) time.Time { return now.Add(time.Duration(ms) * time.Millisecond) }
	var call mcpInvocation
	written := at(10)
	call.written.Store(&written)
	trace := &mcpTrace{start: now, planned: at(2), resumed: at(5), written: &call.written, arrived: at(1011), firstFrame: at(100), state: usageContinuation, denied: 2}
	r := agyResult{trace: trace, ConversationID: "private-id", Response: "private-content"}
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	want := map[string]int64{"mcp.continuation": 1, "mcp.builtin_denied": 2, "mcp.prepare_ms": 2, "mcp.resume_ms": 3, "mcp.write_ms": 5, "mcp.wait_ms": 1001, "mcp.emit_ms": 6, "mcp.first_frame_ms": 100}
	if got := mcpMeasurementValues(t, r.measurements(at(1017))); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if !strings.Contains(buf.String(), "slow MCP") || strings.Contains(buf.String(), "private-") {
		t.Fatalf("unexpected diagnostics %s", buf.String())
	}
	// If no write could be timed, retain the whole interval without inventing a write time.
	call.written.Store(nil)
	delete(want, "mcp.write_ms")
	want["mcp.wait_ms"] = 1006
	if got := mcpMeasurementValues(t, r.measurements(at(1017))); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if len((agyResult{}).measurements(now)) != 0 {
		t.Fatal("unexpected measurements for non-MCP request")
	}
}

func TestMCPGateEvidence(t *testing.T) {
	b := &mcpBridge{catalog: mcpCatalog{names: map[string]string{"lookup": "lookup", "other": "other"}}}
	b.active.Store(true)
	denied := json.RawMessage(`{"stepIdx":7,"toolCall":{"id":"one","name":"read_file"}}`)
	b.observeGate(denied)
	b.observeGate(denied)
	if b.denied.Load() != 1 {
		t.Fatal("duplicate hook counted twice")
	}
	allowed := json.RawMessage(`{"stepIdx":8,"toolCall":{"id":"two","name":"mcp_ide-tools_lookup"}}`)
	for _, tc := range []struct {
		id, title, name string
		want            int
	}{
		{"one", "mcp_ide-tools_lookup", "lookup", 0},
		{"two", "mcp_ide-tools_lookup", "other", 0},
		{"two", "mcp_ide-tools_other", "lookup", 0},
		{"two", "mcp_ide-tools_lookup", "lookup", 8},
	} {
		b.observeGate(allowed)
		if !b.approve(tc.id, tc.title) {
			t.Fatal("expected client tool approval")
		}
		b.observeGate(allowed)
		if got := b.approvedStep(tc.name); got != tc.want || b.approvedStep(tc.name) != 0 {
			t.Fatalf("%+v matched step %d", tc, got)
		}
	}
}

func TestMCPDroppedStreamReleasesParkedCall(t *testing.T) {
	cfg, _ := setupMCPAndPromptAgents(t)
	t.Setenv("CPA_TEST_MCP_TURN_USAGE", "true")
	t.Setenv("CPA_TEST_DROP_USAGE", "1")
	req := fallbackRequest(t, []json.RawMessage{fallbackTool("lookup", "private_schema_marker")}, "auto")
	opts := agyOptions{HasTools: true}
	disconnected := errors.New("simulated disconnect")
	var parked *mcpWaiter
	var closed error
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	req.output = StreamOutput{
		Emit: func(_ string, frame []byte) error {
			_, data, _ := strings.Cut(string(frame), "data: ")
			var event struct {
				Type string
				Item struct {
					CallID string `json:"call_id"`
				}
			}
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				return err
			}
			if event.Type != "response.output_item.added" {
				return nil
			}
			var err error
			parked, err = mcpTurns.peek(event.Item.CallID, mcpScope(req, cfg, opts))
			if err != nil {
				return err
			}
			return disconnected
		},
		Close: func(_ string, e error) { closed = e },
	}
	executeStreamACP(req, cfg, opts)
	if !errors.Is(closed, disconnected) || parked == nil {
		t.Fatalf("stream status %v, parked=%v", closed, parked != nil)
	}
	if _, ok := MCPCallOwner(parked.call.calls[0].ID); ok {
		t.Fatal("disconnected call can still be resumed")
	}
	select {
	case <-parked.turn.done:
	case <-time.After(7 * time.Second):
		t.Fatal("worker did not stop")
	}
	if strings.Count(buf.String(), "ended with unconfirmed usage") != 1 {
		t.Fatalf("expected a single warning, got %q", buf.String())
	}
}

func TestACPContextMeasurements(t *testing.T) {
	t.Parallel()
	c := &acpClient{sessions: map[string]*acpSink{}}
	sink := c.register("test")
	defer c.unregister("test")
	for _, tc := range []struct {
		name, fields      string
		used, size, ratio int64
	}{
		{"no usage", `"size":100`, 0, 0, 0},
		{"empty", `"used":0,"size":100`, 0, 100, 0},
		{"ordinary", `"used":750,"size":1000`, 750, 1000, 7500},
		{"negative", `"used":-1,"size":800`, 750, 1000, 7500},
		{"invalid", `"used":200,"size":0`, 750, 1000, 7500},
		{"compacted", `"used":120,"size":1000`, 120, 1000, 1200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.dispatch(acpMessage{Method: "session/update", Params: json.RawMessage(`{"sessionId":"test","update":{"sessionUpdate":"usage_update",` + tc.fields + `}}`)})
			result := agyResult{window: sink.window.Load()}
			values := mcpMeasurementValues(t, result.measurements(time.Now()))
			if values["acp.context_used"] != tc.used || values["acp.context_size"] != tc.size || values["acp.context_usage_bps"] != tc.ratio || (tc.size == 0 && len(values) > 0) || sink.turnUsage.Load() != nil {
				t.Fatalf("usage mixed with context or wrong window: %v", values)
			}
		})
	}
}
