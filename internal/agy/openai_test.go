package agy

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

func testChatPrompt(t *testing.T, payload []byte, nativeID, workdir string) (string, error) {
	t.Helper()
	req, err := decodeChatRequest(payload)
	if err != nil {
		return "", err
	}
	return buildChatPrompt(req, nativeID, workdir)
}

func TestBuildPromptPreservesConversationRoles(t *testing.T) {
	payload := []byte(`{
      "model":"agy-relay/default",
      "messages":[
        {"role":"system","content":"Be concise."},
        {"role":"user","content":"Hello"},
        {"role":"assistant","content":"Hi"},
        {"role":"user","content":[{"type":"text","text":"Explain Go."}]}
      ]
    }`)
	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"role=system", "Be concise.", "role=user", "Explain Go."} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestBuildPromptResumedConversation(t *testing.T) {
	payload := []byte(`{
      "model":"agy-relay/default",
      "conversation_id":"conv-abc",
      "messages":[
        {"role":"user","content":"First turn"},
        {"role":"assistant","content":"First answer"},
        {"role":"user","content":"Second turn"}
      ]
    }`)
	prompt, err := testChatPrompt(t, payload, "conv-abc", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "First turn") {
		t.Fatalf("resumed prompt should not duplicate prior user message:\n%s", prompt)
	}
	if strings.Contains(prompt, "First answer") {
		t.Fatalf("resumed prompt should not duplicate prior assistant message:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Second turn") {
		t.Fatalf("resumed prompt missing latest user turn:\n%s", prompt)
	}
}

func TestBuildPromptInjectsClientToolsInstruction(t *testing.T) {
	payload := []byte(`{
      "model":"agy-relay/default",
      "messages":[{"role":"user","content":"What is the weather?"}],
      "tools":[
        {
          "type":"function",
          "function":{"name":"get_weather","description":"Get current weather"}
        }
      ]
    }`)

	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]") {
		t.Fatalf("expected tool calling instructions in prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "get_weather") {
		t.Fatalf("expected tool schema in prompt:\n%s", prompt)
	}
}

func TestMakeChatCompletionRejectsEmptyResponse(t *testing.T) {
	for _, response := range []string{"", "   \n\t "} {
		_, err := makeChatCompletion("agy-relay/gemini-4-argon-high", nil, agyResult{
			Status:   "SUCCESS",
			Response: response,
		})
		if err == nil {
			t.Fatalf("empty response %q produced a completion instead of an error", response)
		}
		var coded *Error
		if !errors.As(err, &coded) || coded.Code != "empty_assistant_response" {
			t.Fatalf("error = %v, want empty_assistant_response", err)
		}
		if coded.HTTPStatus != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", coded.HTTPStatus)
		}
	}
}

func TestMakeChatCompletionMapsToolCalls(t *testing.T) {
	raw, err := makeChatCompletion("gemini-3.8-flash-high", nil, agyResult{
		Status:   "SUCCESS",
		Response: "```tool_calls\n[{\"name\":\"search\",\"arguments\":{\"query\":\"golang\"}}]\n```",
	})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	choices := body["choices"].([]any)
	choice0 := choices[0].(map[string]any)
	if choice0["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %v, want 'tool_calls'", choice0["finish_reason"])
	}
	msg := choice0["message"].(map[string]any)
	if msg["content"] != nil {
		t.Fatalf("content should be nil for tool_calls, got %v", msg["content"])
	}
	toolCalls := msg["tool_calls"].([]any)
	if len(toolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(toolCalls))
	}
}

func TestMakeChatCompletionMapsUsageAndConversation(t *testing.T) {
	raw, err := makeChatCompletion("agy-relay/test", nil, agyResult{
		ConversationID: "conv-xyz-99",
		Status:         "SUCCESS",
		Response:       "done",
		Usage: agyUsage{
			InputTokens: 10, OutputTokens: 5, ThinkingTokens: 2, CacheReadTokens: 3, TotalTokens: 15,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "agy-relay/test" {
		t.Fatalf("model = %#v", body["model"])
	}
	if body["conversation_id"] != "conv-xyz-99" {
		t.Fatalf("conversation_id = %#v, want 'conv-xyz-99'", body["conversation_id"])
	}
	choices := body["choices"].([]any)
	message := choices[0].(map[string]any)["message"].(map[string]any)
	if message["content"] != "done" {
		t.Fatalf("content = %#v", message["content"])
	}
}

func TestMakeChatChunkIncludesConversationID(t *testing.T) {
	raw := makeChatChunk("id", 1, "agy-relay/test", map[string]any{"content": "hello"}, nil, nil, "conv-stream-1")
	if !json.Valid(raw) || !strings.Contains(string(raw), `"conversation_id":"conv-stream-1"`) {
		t.Fatalf("expected conversation_id in JSON chunk: %s", raw)
	}
}

func TestMakeChatUsageChunkHasEmptyChoices(t *testing.T) {
	raw := makeChatChunk("id", 1, "agy-relay/test", map[string]any{}, nil, map[string]any{"total_tokens": 1}, "")
	if !json.Valid(raw) || !strings.Contains(string(raw), `"choices":[]`) {
		t.Fatalf("unexpected usage chunk: %s", raw)
	}
}

func TestBuildPromptPutsToolInstructionBeforeMessages(t *testing.T) {
	payload := []byte(`{
      "model":"agy-relay/default",
      "messages":[{"role":"user","content":"Hello"}],
      "tools":[{"type":"function","function":{"name":"bash","description":"Run commands"}}]
    }`)

	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	toolIdx := strings.Index(prompt, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]")
	msgIdx := strings.Index(prompt, "--- message 1")
	if toolIdx < 0 || msgIdx < 0 {
		t.Fatalf("prompt is missing the tool instruction or the first message:\n%s", prompt[:200])
	}
	if toolIdx > msgIdx {
		t.Fatalf("tool instruction must precede the conversation so tail truncation cannot drop it")
	}
}

func TestStreamWantsUsage(t *testing.T) {
	noInclude := []byte(`{"model":"agy-relay/default","messages":[{"role":"user","content":"hi"}]}`)
	withInclude := []byte(`{"model":"agy-relay/default","stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)

	cases := []struct {
		name string
		req  Request
		want bool
	}{
		{"openai path without include_usage", Request{Payload: noInclude, Metadata: map[string]any{"request_path": "/v1/chat/completions"}}, false},
		{"openai path with include_usage", Request{Payload: withInclude, Metadata: map[string]any{"request_path": "/v1/chat/completions"}}, true},
		{"completions path without include_usage", Request{Payload: noInclude, Metadata: map[string]any{"request_path": "/v1/completions"}}, false},
		{"gemini path even with SourceFormat openai", Request{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1beta/models/agy-relay/default:streamGenerateContent"}}, true},
		{"claude path without include_usage", Request{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1/messages"}}, true},
		{"responses path without include_usage", Request{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1/responses"}}, true},
		{"non-openai source format without path", Request{Payload: noInclude, SourceFormat: "gemini"}, true},
		{"empty path and openai format", Request{Payload: noInclude, SourceFormat: "openai"}, false},
	}
	for _, tc := range cases {
		if got := streamWantsUsage(tc.req); got != tc.want {
			t.Errorf("%s: streamWantsUsage = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNormalizeToolCallsRewritesAlias(t *testing.T) {
	raw, err := makeChatCompletion("agy-relay/test", []string{"read", "subagent"}, agyResult{
		Status:   "SUCCESS",
		Response: "```tool_calls\n[{\"name\":\"Agent\",\"arguments\":{\"agent\":\"scout\",\"task\":\"look\"}}]\n```",
	})
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Choices []struct {
			Message struct {
				ToolCalls []toolcall.Call `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Choices) == 0 || len(payload.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("no tool call in payload: %s", raw)
	}
	if got := payload.Choices[0].Message.ToolCalls[0].Function.Name; got != "subagent" {
		t.Fatalf("tool name = %q, want subagent", got)
	}
}

func TestToolInstructionPinsExactNames(t *testing.T) {
	payload := []byte(`{"model":"agy-relay/default","messages":[{"role":"user","content":"hi"}],
      "tools":[{"type":"function","function":{"name":"subagent","description":"delegate"}},
               {"type":"function","function":{"name":"bash","description":"run"}}]}`)
	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "never a paraphrase") || !strings.Contains(prompt, "subagent, bash") {
		t.Fatalf("tool instruction does not pin exact names:\n%s", prompt[:400])
	}
}

func TestBuildChatPromptCompactsToolsAndToolCalls(t *testing.T) {
	payload := []byte(`{
		"model": "agy-relay/default",
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": null, "tool_calls": [
				{
					"id": "call_1",
					"type": "function",
					"function": {
						"name": "bash",
						"arguments": "{\"cmd\":\"ls\"}"
					}
				}
			]}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "bash",
					"description": "run command",
					"parameters": {
						"type": "object",
						"properties": {
							"cmd": {"type": "string"}
						}
					}
				}
			}
		]
	}`)
	req, err := decodeChatRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := buildChatPrompt(req, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "\n\t") || strings.Contains(prompt, "\n\t\t") {
		t.Fatalf("expected tools/tool_calls JSON to be compacted, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, `"name":"bash"`) || !strings.Contains(prompt, `"id":"call_1"`) {
		t.Fatalf("expected compacted tool schema and tool call in prompt:\n%s", prompt)
	}
}

func TestChatStreamKeepaliveAndStopOrdering(t *testing.T) {
	req := Request{
		StreamID: "stream-keepalive",
		Model:    "agy-relay/default",
	}
	out := newChatStream(req, "")

	var mu sync.Mutex
	var events []string
	var sawKeepalive = make(chan struct{})
	var closeOnce sync.Once
	out.emitChunk = func(_ string, payload []byte) error {
		mu.Lock()
		defer mu.Unlock()
		text := string(payload)
		events = append(events, text)
		if strings.Contains(text, `"content":""`) {
			closeOnce.Do(func() { close(sawKeepalive) })
		}
		return nil
	}
	out.closeStream = func(_ string, _ error) {
		mu.Lock()
		events = append(events, "CLOSE")
		mu.Unlock()
	}

	out.startKeepalive(5*time.Millisecond, nil)
	select {
	case <-sawKeepalive:
	case <-time.After(time.Second):
		out.stopKeepalive()
		t.Fatal("timed out waiting for keepalive chunk")
	}
	out.setConversationID("agy.v1.updated")
	out.stopKeepalive()

	finish := "stop"
	if err := out.emit(map[string]any{}, &finish, nil); err != nil {
		t.Fatal(err)
	}
	out.finish()

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 5 {
		t.Fatalf("expected role, keepalive, finish, [DONE], CLOSE; got %d events: %v", len(events), events)
	}
	if !strings.Contains(events[0], `"role":"assistant"`) {
		t.Fatalf("first event should be role delta, got %s", events[0])
	}
	if !strings.Contains(events[len(events)-3], `"finish_reason":"stop"`) {
		t.Fatalf("expected finish_reason=stop before [DONE], got %s", events[len(events)-3])
	}
	if events[len(events)-2] != "data: [DONE]\n\n" || events[len(events)-1] != "CLOSE" {
		t.Fatalf("expected [DONE] then CLOSE at end, got %v", events[len(events)-2:])
	}
}
