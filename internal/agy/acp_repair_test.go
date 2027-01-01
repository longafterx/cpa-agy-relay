package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

func TestPromptToolRepair(t *testing.T) {
	const commentary = "Looking it up.\n"
	const fence = "```tool_calls\n"
	const end = "\n```"
	const batch = `[{"name":"lookup","arguments":{"text":"Ada's book"}},{"name":"lookup","arguments":{"text":"second"}}]`
	const hexBatch = `[{"name":"lookup","arguments":{"text":"pattern\x20 and \\x31"}},{"name":"lookup","arguments":{"text":"second"}}]`
	valid := fence + batch + end
	invalid := commentary + strings.Replace(valid, "Ada's", `Ada\'s`, 1)

	for _, tc := range []struct {
		name, first, second, choice string
		prompts, calls              int
		visible                     string
		failure                     bool
	}{
		{"repaired", invalid, valid, "auto", 2, 2, commentary, false},
		{"literal hex in original", commentary + fence + hexBatch + end, "", "auto", 1, 2, commentary, false},
		{"missing close on correction", invalid, fence + batch, "auto", 2, 2, commentary, false},
		{"hex and missing close", commentary + fence + hexBatch, "", "auto", 1, 2, commentary, false},
		{"literal hex in bare correction", invalid, hexBatch, "auto", 2, 2, commentary, false},
		{"stop reason on complete JSON", commentary + fence + hexBatch, "", "auto", 1, 0, commentary, false},
		{"inline closing fence", invalid, fence + batch + "```", "auto", 2, 2, commentary, false},
		{"broken correction at EOF", invalid, fence + strings.TrimSuffix(batch, "]"), "auto", 2, 0, commentary, true},
		{"trailing prose at EOF", invalid, fence + batch + "\nextra", "auto", 2, 0, commentary, true},
		{"still invalid", invalid, invalid, "auto", 2, 0, commentary, true},
		{"repair truncated", invalid, valid, "auto", 2, 0, commentary, true},
		{"original truncated", invalid, "", "auto", 1, 0, commentary, false},
		{"prose on repair", invalid, "no tools needed", "auto", 2, 0, commentary, true},
		{"unfinished second bare batch", invalid, batch + "\n[", "auto", 2, 0, commentary, true},
		{"partial batch on repair", invalid, fence + `[{"name":"lookup"},{}]` + end, "auto", 2, 0, commentary, true},
		{"undeclared on repair", invalid, strings.Replace(valid, "lookup", "unknown", 1), "auto", 2, 0, commentary, true},
		{"ordinary text", "Example with an apostrophe.", "", "auto", 1, 0, "Example with an apostrophe.", false},
		{"tools disabled", invalid, "", "none", 1, 0, invalid, false},
	} {
		for _, mode := range []string{"stream", "nonstream"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				cfg, _, _, promptLog := setupFakeACP(t)
				cfg.ACPToolTransport = "prompt"
				SetConfig(cfg)
				expectedStatus := "completed"
				switch tc.name {
				case "original truncated", "stop reason on complete JSON":
					t.Setenv("ACP_TEST_STOP_REASON", "max_tokens")
					expectedStatus = "incomplete"
				case "repair truncated":
					t.Setenv("ACP_TEST_SECOND_STOP_REASON", "max_tokens")
				}
				for env, reply := range map[string]string{"ACP_TEST_REPLY_FILE": tc.first, "ACP_TEST_SECOND_REPLY_FILE": tc.second} {
					path := filepath.Join(t.TempDir(), "reply")
					if err := os.WriteFile(path, mustRawText(t, reply), 0600); err != nil {
						t.Fatal(err)
					}
					t.Setenv(env, path)
				}
				req := fallbackRequest(t, []json.RawMessage{json.RawMessage(`{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"text":{"type":"string"}}}}`)}, tc.choice)
				var body struct {
					Status string
					Output []struct {
						Type, Name, Arguments string
						Content               []struct{ Text string }
					}
					Usage struct {
						Input        int `json:"input_tokens"`
						Output       int `json:"output_tokens"`
						Total        int `json:"total_tokens"`
						InputDetails struct {
							Cached int `json:"cached_tokens"`
						} `json:"input_tokens_details"`
						OutputDetails struct {
							Reasoning int `json:"reasoning_tokens"`
						} `json:"output_tokens_details"`
					}
				}
				if mode == "stream" {
					var visible strings.Builder
					req.output = StreamOutput{
						Emit: func(_ string, frame []byte) error {
							_, data, _ := strings.Cut(string(frame), "data: ")
							var event struct {
								Type, Delta string
								Response    json.RawMessage
							}
							if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &event); err != nil {
								return err
							}
							switch event.Type {
							case "response.output_text.delta":
								visible.WriteString(event.Delta)
							case "response.completed", "response.failed", "response.incomplete":
								return json.Unmarshal(event.Response, &body)
							case "response.function_call_arguments.delta":
								if tc.failure {
									t.Error("partial tool call emitted")
								}
							}
							return nil
						},
						Close: func(_ string, err error) {
							if err != nil {
								t.Error(err)
							}
						},
					}
					executeStreamACP(req, cfg, agyOptions{HasTools: true})
					if visible.String() != tc.visible {
						t.Fatalf("streamed text = %q", visible.String())
					}
				} else {
					resp, err := Execute(req)
					if tc.failure {
						if mcpErrorStatus(err) != 502 {
							t.Fatalf("expected 502, got %v", err)
						}
						// A format repair spends the turn's only correction.
						if tc.name == "undeclared on repair" && !strings.Contains(err.Error(), `after one correction: "unknown"`) {
							t.Fatalf("error %q does not name the undeclared tool", err)
						}
						body.Status = "failed"
					} else if err != nil {
						t.Fatal(err)
					} else if err = json.Unmarshal(resp.Payload, &body); err != nil {
						t.Fatal(err)
					}
				}
				if tc.failure != (body.Status == "failed") {
					t.Fatalf("status = %q", body.Status)
				}
				var calls []string
				var visible strings.Builder
				for _, item := range body.Output {
					switch item.Type {
					case "function_call":
						if item.Name != "lookup" {
							t.Fatal(item.Name)
						}
						calls = append(calls, item.Arguments)
					case "message":
						for _, part := range item.Content {
							visible.WriteString(part.Text)
						}
					}
				}
				if !tc.failure && (body.Status != expectedStatus || visible.String() != tc.visible) {
					t.Fatalf("status %q text %q", body.Status, visible.String())
				}
				if len(calls) != tc.calls {
					t.Fatalf("calls = %v", calls)
				}
				wantFirst := `{"text":"Ada's book"}`
				if strings.Contains(tc.first, hexBatch) || tc.second == hexBatch {
					wantFirst = `{"text":"pattern\\x20 and \\x31"}`
				}
				if tc.calls == 2 && (calls[0] != wantFirst || calls[1] != `{"text":"second"}`) {
					t.Fatal(calls)
				}
				u, n := body.Usage, tc.prompts
				if !tc.failure && (u.Input != 15*n || u.Output != 4*n || u.Total != 19*n || u.InputDetails.Cached != 5*n || u.OutputDetails.Reasoning != n) {
					t.Fatalf("usage = %+v", u)
				}
				log, err := os.ReadFile(promptLog)
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(strings.TrimSpace(string(log)), "\n")
				if len(lines) != tc.prompts {
					t.Fatalf("prompt count=%d, want %d", len(lines), tc.prompts)
				}
				var session string
				for i, line := range lines {
					var rpc struct {
						Params struct {
							SessionID string
							Prompt    []struct{ Text string }
						}
					}
					if err := json.Unmarshal([]byte(line), &rpc); err != nil {
						t.Fatal(err)
					}
					if i == 1 {
						p := rpc.Params.Prompt[0].Text
						if rpc.Params.SessionID != session || !strings.Contains(p, "one JSON array") || strings.Contains(p, "use the lookup tool") {
							t.Fatalf("unexpected repair RPC %+v", rpc.Params)
						}
					}
					session = rpc.Params.SessionID
				}
			})
		}
	}
}

func TestPromptUndeclaredToolRepair(t *testing.T) {
	const commentary = "Searching.\n"
	const fence = "```tool_calls\n"
	const end = "\n```"
	const batch = `[{"name":"lookup","arguments":{"text":"first"}},{"name":"lookup","arguments":{"text":"second"}}]`
	valid := fence + batch + end
	undeclared := commentary + fence + `[{"name":"lookup","arguments":{"text":"first"}},{"name":"Grep","arguments":{"pattern":"a"}},{"name":"Grep","arguments":{"pattern":"b"}}]` + end
	resolvable := commentary + fence + `[{"name":"LOOKUP","arguments":{"text":"first"}},{"name":"functions.lookup","arguments":{"text":"second"}}]` + end

	for _, tc := range []struct {
		name, first, second, secondStop, errText string
		maxOutput, prompts, calls                int
		failure                                  bool
	}{
		{name: "corrected", first: undeclared, second: valid, prompts: 2, calls: 2},
		{name: "corrected bare batch", first: undeclared, second: batch, prompts: 2, calls: 2},
		{name: "resolved names need no correction", first: resolvable, prompts: 1, calls: 2},
		{name: "still undeclared", first: undeclared, second: undeclared, prompts: 2, failure: true, errText: `after one correction: "Grep"`},
		{name: "prose on correction", first: undeclared, second: "no tools needed", prompts: 2, failure: true},
		{name: "broken correction", first: undeclared, second: fence + strings.TrimSuffix(batch, "]"), prompts: 2, failure: true},
		{name: "correction truncated", first: undeclared, second: valid, secondStop: "max_tokens", prompts: 2, failure: true, errText: "correction was truncated"},
		{name: "output budget spent", first: undeclared, second: valid, maxOutput: 4, prompts: 1, failure: true, errText: "exhausted max_output_tokens"},
	} {
		for _, mode := range []string{"stream", "nonstream"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				cfg, _, _, promptLog := setupFakeACP(t)
				cfg.ACPToolTransport = "prompt"
				SetConfig(cfg)
				if tc.secondStop != "" {
					t.Setenv("ACP_TEST_SECOND_STOP_REASON", tc.secondStop)
				}
				for env, reply := range map[string]string{"ACP_TEST_REPLY_FILE": tc.first, "ACP_TEST_SECOND_REPLY_FILE": tc.second} {
					path := filepath.Join(t.TempDir(), "reply")
					if err := os.WriteFile(path, mustRawText(t, reply), 0600); err != nil {
						t.Fatal(err)
					}
					t.Setenv(env, path)
				}
				req := fallbackRequest(t, []json.RawMessage{json.RawMessage(`{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"text":{"type":"string"}}}}`)}, "auto")
				if tc.maxOutput > 0 {
					var wire map[string]any
					if err := json.Unmarshal(req.Payload, &wire); err != nil {
						t.Fatal(err)
					}
					wire["max_output_tokens"] = tc.maxOutput
					payload, err := json.Marshal(wire)
					if err != nil {
						t.Fatal(err)
					}
					req.Payload = payload
				}
				var body struct {
					Status string
					Output []struct {
						Type, Name, Arguments string
						Content               []struct{ Text string }
					}
					Usage struct {
						Input  int `json:"input_tokens"`
						Output int `json:"output_tokens"`
					}
				}
				var visible strings.Builder
				if mode == "stream" {
					var closeErr error
					req.output = StreamOutput{
						Emit: func(_ string, frame []byte) error {
							_, data, _ := strings.Cut(string(frame), "data: ")
							var event struct {
								Type, Delta string
								Response    json.RawMessage
							}
							if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &event); err != nil {
								return err
							}
							switch event.Type {
							case "response.output_text.delta":
								visible.WriteString(event.Delta)
							case "response.completed", "response.failed", "response.incomplete":
								return json.Unmarshal(event.Response, &body)
							case "response.function_call_arguments.delta":
								if tc.failure {
									t.Error("partial tool call emitted")
								}
							}
							return nil
						},
						Close: func(_ string, err error) { closeErr = err },
					}
					executeStreamACP(req, cfg, agyOptions{HasTools: true})
					// A failure before any streamed text closes the stream with the error
					// instead of a response.failed event, so CPA can still answer with 502.
					if closeErr != nil {
						if !tc.failure || mcpErrorStatus(closeErr) != 502 || !strings.Contains(closeErr.Error(), tc.errText) {
							t.Fatalf("stream closed with %v", closeErr)
						}
						body.Status = "failed"
					}
				} else {
					resp, err := Execute(req)
					switch {
					case tc.failure:
						if mcpErrorStatus(err) != 502 {
							t.Fatalf("expected 502, got %v", err)
						}
						if !strings.Contains(err.Error(), tc.errText) {
							t.Fatalf("error %q does not mention %q", err, tc.errText)
						}
						body.Status = "failed"
					case err != nil:
						t.Fatal(err)
					default:
						if err := json.Unmarshal(resp.Payload, &body); err != nil {
							t.Fatal(err)
						}
						for _, item := range body.Output {
							for _, part := range item.Content {
								visible.WriteString(part.Text)
							}
						}
					}
				}
				if tc.failure != (body.Status == "failed") {
					t.Fatalf("status = %q", body.Status)
				}
				var calls []string
				for _, item := range body.Output {
					if item.Type != "function_call" {
						continue
					}
					if item.Name != "lookup" {
						t.Fatalf("dispatched %q", item.Name)
					}
					calls = append(calls, item.Arguments)
				}
				if len(calls) != tc.calls {
					t.Fatalf("calls = %v", calls)
				}
				if !tc.failure {
					if calls[0] != `{"text":"first"}` || calls[1] != `{"text":"second"}` {
						t.Fatal(calls)
					}
					if body.Usage.Input != 15*tc.prompts || body.Usage.Output != 4*tc.prompts {
						t.Fatalf("usage = %+v, want %d turns", body.Usage, tc.prompts)
					}
				}
				// Only the first reply's commentary may reach the client; a correction stays
				// private. A max_output_tokens request buffers its text instead of streaming it.
				wantVisible := commentary
				if tc.failure && (mode == "nonstream" || tc.maxOutput > 0) {
					wantVisible = ""
				}
				if visible.String() != wantVisible {
					t.Fatalf("visible text = %q, want %q", visible.String(), wantVisible)
				}
				log, err := os.ReadFile(promptLog)
				if err != nil {
					t.Fatal(err)
				}
				lines := strings.Split(strings.TrimSpace(string(log)), "\n")
				if len(lines) != tc.prompts {
					t.Fatalf("prompt count=%d, want %d", len(lines), tc.prompts)
				}
				sessions := make([]string, len(lines))
				for i, line := range lines {
					var rpc struct {
						Params struct {
							SessionID string
							Prompt    []struct{ Text string }
						}
					}
					if err := json.Unmarshal([]byte(line), &rpc); err != nil {
						t.Fatal(err)
					}
					sessions[i] = rpc.Params.SessionID
					if i == 1 {
						p := rpc.Params.Prompt[0].Text
						if strings.Count(p, `"Grep"`) != 1 || !strings.Contains(p, `available for this turn are "lookup"`) || !strings.Contains(p, "one JSON array") {
							t.Fatalf("unexpected correction prompt %q", p)
						}
					}
				}
				if len(sessions) == 2 && sessions[0] != sessions[1] {
					t.Fatalf("correction ran in session %q, want %q", sessions[1], sessions[0])
				}
			})
		}
	}
}

func TestUndeclaredToolNamesBounded(t *testing.T) {
	call := func(name string) toolcall.Call { return toolcall.Call{Function: toolcall.Function{Name: name}} }
	kept := strings.Repeat("a", maxEchoedToolName-1)
	long := kept + "é and more" // the two-byte é straddles the limit
	got := undeclaredToolNames([]toolcall.Call{call("lookup"), call("Grep"), call(long), call("Grep"), call(long + "!")}, []string{"lookup"})
	if want := []string{"Grep", kept}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
