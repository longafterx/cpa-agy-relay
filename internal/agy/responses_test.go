package agy

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

// Encode simulated client history using the public Responses item shapes.
func marshalTestTurn(t turnRequest) ([]byte, error) {
	var items []responseObject
	for _, msg := range t.Messages {
		if msg.Role == "tool" {
			items = append(items, responseObject{"type": "function_call_output", "call_id": msg.ToolCallID, "output": msg.Content})
			continue
		}
		if len(msg.Content) > 0 {
			items = append(items, responseObject{"role": msg.Role, "content": msg.Content})
		}
		if len(msg.ToolCalls) > 0 {
			var calls []toolcall.Call
			if err := json.Unmarshal(msg.ToolCalls, &calls); err != nil {
				return nil, err
			}
			for _, c := range calls {
				items = append(items, responseObject{"type": "function_call", "call_id": c.ID, "name": c.Function.Name, "arguments": c.Function.Arguments})
			}
		}
	}
	return json.Marshal(responseObject{"input": items, "tools": t.Tools, "tool_choice": t.ToolChoice})
}

func TestResponsesToolIdentitiesAndInputOrder(t *testing.T) {
	wire := []byte(`{"instructions":"reply briefly","reasoning":{"effort":"xhigh"},"tools":[{"type":"namespace","name":"editor","description":"workspace","tools":[{"type":"custom","name":"patch","format":{"type":"text"}}]},{"type":"tool_search","execution":"client","parameters":{"type":"object"}}],"input":[{"role":"developer","content":"rules"},{"role":"assistant","phase":"commentary","content":"editing"},{"type":"custom_tool_call","namespace":"editor","name":"patch","call_id":"call_a","input":"line1\nline2"},{"type":"custom_tool_call_output","call_id":"call_a","output":"ok"},{"type":"tool_search_output","call_id":"call_b","tools":[{"type":"function","name":"lookup"}]}]}`)
	turn, err := decodeResponses(wire)
	if err != nil {
		t.Fatal(err)
	}
	if len(turn.Tools) != 3 || turn.ReasoningEffort != "xhigh" || len(turn.Messages) != 4 || turn.Messages[1].Phase != "commentary" {
		t.Fatalf("lost items: %+v", turn)
	}
	var calls []toolcall.Call
	if err := json.Unmarshal(turn.Messages[1].ToolCalls, &calls); err != nil {
		t.Fatal(err)
	}
	calls = append(calls, toolcall.Call{ID: "call_b", Function: toolcall.Function{Name: searchToolName, Arguments: `{"query":"math"}`}})
	req := Request{turn: &turn}
	raw, err := makeResponse(req, agyResult{nativeMCP: true, Response: "checking", toolCalls: calls})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Output []struct {
			Type, Name, Namespace, Phase, Input string
			CallID                              string `json:"call_id"`
			Arguments                           json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Output) != 3 || body.Output[0].Phase != "commentary" || body.Output[1].Type != "custom_tool_call" || body.Output[1].CallID != "call_a" || body.Output[1].Namespace != "editor" || body.Output[1].Name != "patch" || body.Output[1].Input != "line1\nline2" || string(body.Output[2].Arguments) != `{"query":"math"}` || body.Output[2].Type != "tool_search_call" {
		t.Fatalf("%s", raw)
	}
}

func TestResponsesRejectsUnrepresentableInput(t *testing.T) {
	for _, wire := range []string{`{"messages":[{"role":"user","content":"hi"}]}`, `{"input":"hi","previous_response_id":"resp_old"}`, `{"input":[{"type":"reasoning","encrypted_content":"opaque"}]}`, `{"input":"hi","tools":[{"type":"file_search"}]}`} {
		if _, err := decodeResponses([]byte(wire)); mcpErrorStatus(err) != 400 {
			t.Errorf("accepted %s: %v", wire, err)
		}
	}
}

func TestResponseOutputSchema(t *testing.T) {
	turn, err := decodeResponses([]byte(`{"input":"hi","text":{"format":{"type":"json_schema","name":"test","schema":{"type":"object","required":["n"],"properties":{"n":{"type":"integer"}}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = turn.validateAnswer(agyResult{Response: `{"n":"bad"}`}); err == nil {
		t.Fatal("invalid output accepted")
	}
	if err = turn.validateAnswer(agyResult{Response: `{"n":9007199254740993}`}); err != nil {
		t.Fatal(err)
	}
}

func TestResponsesStreamLifecycle(t *testing.T) {
	for _, format := range []string{"openai-response", "codex"} {
		var events []responseObject
		closed := 0
		started := make(chan struct{}, 1)
		req := Request{Format: format, output: StreamOutput{Emit: func(_ string, p []byte) error {
			frame := string(p)
			before, data, found := strings.Cut(frame, "data: ")
			if !found || (format == "codex" && before != "") {
				return errors.New("invalid event framing")
			}
			var event responseObject
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				return err
			}
			events = append(events, event)
			if event["type"] == "response.in_progress" {
				select {
				case started <- struct{}{}:
				default:
				}
			}
			return nil
		}, Close: func(_ string, err error) {
			if err != nil {
				t.Errorf("close: %v", err)
			}
			closed++
		}}}
		out := newResponseStream(req, "")
		out.startKeepalive(time.Millisecond, nil)
		select {
		case <-started:
		case <-time.After(time.Second):
			out.stopKeepalive()
			t.Fatal("missing keepalive")
		}
		out.stopKeepalive()
		if err := out.text("test "); err != nil {
			t.Fatal(err)
		}
		r := agyResult{nativeMCP: true, Response: "test call", ConversationID: "conv", toolCalls: []toolcall.Call{{ID: "call_x", Function: toolcall.Function{Name: "lookup", Arguments: "{}"}}}, Usage: agyUsage{InputTokens: 4, CacheReadTokens: 2, ThinkingTokens: 1, OutputTokens: 2, TotalTokens: 6}}
		if err := out.finish(r); err != nil {
			t.Fatal(err)
		}
		if closed != 1 || events[0]["type"] != "response.created" || events[len(events)-1]["type"] != "response.completed" {
			t.Fatalf("unexpected lifecycle: %+v", events)
		}
		body := events[len(events)-1]["response"].(map[string]any)
		items := body["output"].([]any)
		if body["id"] != events[0]["response"].(map[string]any)["id"] || body["conversation_id"] != "conv" || body["usage"].(map[string]any)["total_tokens"] != float64(6) || len(items) != 2 {
			t.Fatalf("terminal response %+v", body)
		}
		var deltas string
		for index, e := range events {
			if e["sequence_number"] != float64(index) {
				t.Fatal("invalid event sequence")
			}
			if id, ok := e["item_id"]; ok && id != items[int(e["output_index"].(float64))].(map[string]any)["id"] {
				t.Fatal("inconsistent item ID")
			}
			if e["type"] == "response.output_text.delta" {
				deltas += e["delta"].(string)
			}
		}
		if deltas != "test call" || items[1].(map[string]any)["call_id"] != "call_x" {
			t.Fatal("incomplete stream")
		}
	}
}

func TestResponseFailureAndTokenLimit(t *testing.T) {
	var events []string
	var closeErr error
	req := Request{output: StreamOutput{Emit: func(_ string, data []byte) error { events = append(events, string(data)); return nil }, Close: func(_ string, err error) { closeErr = err }}}
	out := newResponseStream(req, "")
	if err := out.text("partial"); err != nil {
		t.Fatal(err)
	}
	out.closeError(errors.New("upstream stopped"))
	last := events[len(events)-1]
	if closeErr != nil || !strings.HasPrefix(last, "event: response.failed\n") || !strings.Contains(last, "upstream stopped") {
		t.Fatal(last, closeErr)
	}
	events = nil
	out = newResponseStream(req, "")
	if err := out.finish(agyResult{Response: "partial", incomplete: true}); err != nil {
		t.Fatal(err)
	}
	last = events[len(events)-1]
	if !strings.HasPrefix(last, "event: response.incomplete\n") || !strings.Contains(last, `"reason":"max_output_tokens"`) {
		t.Fatal(last)
	}
	want := errors.New("broken pipe")
	req.output.Emit = func(string, []byte) error { return want }
	out = newResponseStream(req, "")
	err := out.finish(agyResult{Response: "hi"})
	if !errors.Is(err, want) {
		t.Fatal(err)
	}
	out.closeError(err)
	if !errors.Is(closeErr, want) {
		t.Fatal(closeErr)
	}
}

func TestPromptStreamPreservesCommentaryAndHidesToolFence(t *testing.T) {
	var text strings.Builder
	send := promptTextDeltas(func(v string) error { text.WriteString(v); return nil })
	full := "I will check.\n```tool_calls\n" + `[{"name":"lookup","arguments":{}}]` + "\n```"
	for _, r := range full {
		if err := send(string(r)); err != nil {
			t.Fatal(err)
		}
	}
	var result agyResult
	result.Response = full
	result.toolCalls, _ = toolcall.Parse(full, []string{"lookup"}, true)
	if text.String() != "I will check.\n" || result.visibleText() != text.String() {
		t.Fatalf("streamed %q, ending %q", text.String(), result.visibleText())
	}
}

func TestDeferredToolAppearsAfterDiscovery(t *testing.T) {
	decl := `{"type":"function","defer_loading":true,"name":"lookup","parameters":{"type":"object"}}`
	head := `{"tools":[{"type":"tool_search","execution":"client"},` + decl + `],"input":`
	start, err := decodeResponses([]byte(head + `"hi"}`))
	if err != nil || len(start.Tools) != 1 {
		t.Fatal(start.Tools, err)
	}
	turn, err := decodeResponses([]byte(head + `[{"type":"tool_search_output","call_id":"s1","tools":[` + decl + `]}]}`))
	if err != nil || len(turn.Tools) != 2 {
		t.Fatal(turn.Tools, err)
	}
}
