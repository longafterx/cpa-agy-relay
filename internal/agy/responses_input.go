package agy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
	"github.com/santhosh-tekuri/jsonschema/v5"
)

type turnRequest struct {
	Model           string
	Messages        []chatMessage
	Tools           []json.RawMessage
	ToolChoice      any
	ReasoningEffort string
	Instructions    string
	ReplaySummary   string
	conversationFields
	metadata                  map[string]string
	identities                map[string]toolIdentity
	format                    json.RawMessage
	schema                    *jsonschema.Schema
	jsonOutput                bool
	parallel                  *bool
	maxOutput                 int
	nativeTools, requiredTool bool
	nativeContext             string
	promptToolNotice          string // Set only on the render copy for a known live session.
	promptToolUpdate          string // Unlike a reminder, definitions must pass the inline size check.
	hostedWebSearch           bool
}

type responsesInput struct {
	Model             string
	Input             json.RawMessage
	Instructions      string
	Tools             []json.RawMessage
	AdditionalTools   []json.RawMessage `json:"additional_tools"`
	Choice            any               `json:"tool_choice"`
	Metadata          map[string]string
	Store, Background bool
	Conversation      json.RawMessage
	Reasoning         struct{ Effort string }
	Text              struct{ Format json.RawMessage }
	Parallel          *bool  `json:"parallel_tool_calls"`
	MaxOutput         int    `json:"max_output_tokens"`
	Previous          string `json:"previous_response_id"`
	Summary           string `json:"agy_replay_summary"`
	conversationFields
}

func inputError(message string) error { return NewError(CodeRequestScoped, message, 400) }

func (r Request) readTurn() (turnRequest, error) {
	if r.turn != nil {
		return *r.turn, nil
	}
	turn, err := decodeResponses(r.Payload)
	if err == nil && r.SourceFormat == "codex" && len(r.OriginalRequest) > 0 {
		// CPA translates standard fields. Preserve AgyRelay's conversation extensions too.
		var original struct {
			conversationFields
			ReplaySummary string `json:"agy_replay_summary"`
		}
		if json.Unmarshal(r.OriginalRequest, &original) == nil {
			if turn.ConversationID == "" && turn.SessionID == "" {
				turn.conversationFields = original.conversationFields
			}
			if turn.ReplaySummary == "" {
				turn.ReplaySummary = original.ReplaySummary
			}
		}
	}
	return turn, err
}

func decodeResponses(raw []byte) (turnRequest, error) {
	var w responsesInput
	var t turnRequest
	if err := json.Unmarshal(raw, &w); err != nil {
		return t, inputError("invalid Responses request: " + err.Error())
	}
	if w.Store || w.Background || (len(w.Conversation) > 0 && string(w.Conversation) != "null") {
		return t, inputError("agy supports foreground, stateless Responses only")
	}
	if w.Reasoning.Effort != "" && normalizeEffort(w.Reasoning.Effort) == "" {
		return t, inputError("unsupported agy reasoning.effort: " + w.Reasoning.Effort)
	}
	if w.Previous != "" {
		return t, inputError("previous_response_id requires stored Responses; send input history or an AgyRelay conversation_id")
	}
	t = turnRequest{
		Model: w.Model, metadata: w.Metadata, Instructions: w.Instructions, ReasoningEffort: w.Reasoning.Effort,
		conversationFields: w.conversationFields, ReplaySummary: w.Summary, ToolChoice: w.Choice,
		parallel: w.Parallel, maxOutput: w.MaxOutput, identities: make(map[string]toolIdentity),
	}
	if w.MaxOutput < 0 {
		return t, inputError("max_output_tokens must be positive")
	}
	if err := t.setFormat(w.Text.Format); err != nil {
		return t, err
	}
	if w.Tools != nil {
		t.Tools = []json.RawMessage{}
	}
	for _, def := range append(w.Tools, w.AdditionalTools...) {
		if err := t.addTool(def, "", "", false); err != nil {
			return t, err
		}
	}
	input := bytes.TrimSpace(w.Input)
	if len(input) == 0 {
		return t, inputError("Responses input is required")
	}
	if input[0] == '"' {
		t.Messages = append(t.Messages, chatMessage{Role: "user", Content: input})
	} else {
		var items []json.RawMessage
		if err := json.Unmarshal(input, &items); err != nil {
			return t, inputError("Responses input must be text or an item array")
		}
		for i, item := range items {
			if err := t.addItem(item); err != nil {
				return t, inputError(fmt.Sprintf("input[%d]: %v", i, err))
			}
		}
	}
	if len(t.Messages) == 0 {
		return t, inputError("Responses input must contain at least one item")
	}
	if err := t.selectTools(); err != nil {
		return t, err
	}
	return t, nil
}

func (t *turnRequest) addItem(raw json.RawMessage) error {
	var i struct {
		Type, Role, Name, Namespace, Phase         string
		CallID                                     string `json:"call_id"`
		Content, Output, Input, Arguments, Summary json.RawMessage
		Tools                                      []json.RawMessage
	}
	if err := json.Unmarshal(raw, &i); err != nil {
		return err
	}
	msg := chatMessage{Role: i.Role, Phase: i.Phase}
	switch i.Type {
	case "", "message":
		switch i.Role {
		case "user", "assistant", "system", "developer":
		default:
			return fmt.Errorf("unsupported message role %q", i.Role)
		}
		if i.Phase != "" && (i.Role != "assistant" || (i.Phase != "commentary" && i.Phase != "final_answer")) {
			return fmt.Errorf("invalid assistant phase %q", i.Phase)
		}
		if len(i.Content) == 0 || string(i.Content) == "null" {
			return fmt.Errorf("message requires content")
		}
		msg.Content = i.Content
	case "reasoning":
		var parts []struct{ Text string }
		if err := json.Unmarshal(i.Summary, &parts); err != nil && len(i.Summary) > 0 {
			return err
		}
		var texts []string
		for _, p := range parts {
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		if len(texts) == 0 && len(i.Content) > 0 {
			if err := json.Unmarshal(i.Content, &parts); err != nil {
				return err
			}
			for _, p := range parts {
				if p.Text != "" {
					texts = append(texts, p.Text)
				}
			}
		}
		if len(texts) == 0 {
			return fmt.Errorf("opaque reasoning history cannot be resumed by agy; supply a reasoning summary or session history")
		}
		msg.Role = "reasoning"
		msg.Content, _ = json.Marshal(strings.Join(texts, "\n"))
	case "function_call", "custom_tool_call", "tool_search_call":
		if i.CallID == "" {
			return fmt.Errorf("%s requires call_id", i.Type)
		}
		if i.Type != "tool_search_call" && i.Name == "" {
			return fmt.Errorf("missing tool name")
		}
		name := toolKey(i.Namespace, i.Name)
		var args string
		switch i.Type {
		case "function_call":
			if json.Unmarshal(i.Arguments, &args) != nil || !json.Valid([]byte(args)) {
				return fmt.Errorf("invalid function_call arguments")
			}
		case "custom_tool_call":
			var input string
			if json.Unmarshal(i.Input, &input) != nil {
				return fmt.Errorf("invalid custom_tool_call input")
			}
			b, _ := json.Marshal(map[string]string{"input": input})
			args = string(b)
		case "tool_search_call":
			name = searchToolName
			args = string(i.Arguments)
			if !json.Valid(i.Arguments) {
				return fmt.Errorf("invalid tool_search_call arguments")
			}
		}

		call := toolcall.Call{ID: i.CallID, Type: "function", Function: toolcall.Function{Name: name, Arguments: args}}
		// A Responses assistant message and its following calls form one ACP
		// history entry, matching the entry retained when the call was emitted.
		if n := len(t.Messages); n > 0 && t.Messages[n-1].Role == "assistant" {
			prev := &t.Messages[n-1]
			var calls []toolcall.Call
			if len(prev.ToolCalls) > 0 {
				if err := json.Unmarshal(prev.ToolCalls, &calls); err != nil {
					return err
				}
			}
			prev.ToolCalls, _ = json.Marshal(append(calls, call))
			return nil
		}
		msg.Role = "assistant"
		msg.ToolCalls, _ = json.Marshal([]toolcall.Call{call})
	case "function_call_output", "custom_tool_call_output", "tool_search_output":
		if i.CallID == "" {
			return fmt.Errorf("%s requires call_id", i.Type)
		}
		msg.Role = "tool"
		msg.ToolCallID = i.CallID
		msg.outputKind = i.Type
		msg.Content = i.Output
		if i.Type == "tool_search_output" {
			for _, tool := range i.Tools {
				if err := t.addTool(tool, "", "", true); err != nil {
					return err
				}
			}
			msg.Content, _ = json.Marshal(string(raw))
		}
		if len(msg.Content) == 0 || string(msg.Content) == "null" {
			return fmt.Errorf("%s requires output", i.Type)
		}
	default:
		return fmt.Errorf("unsupported Responses input item %q", i.Type)
	}
	t.Messages = append(t.Messages, msg)
	return nil
}

func (t turnRequest) directive() string {
	var b strings.Builder
	if t.Instructions != "" {
		fmt.Fprintf(&b, "--- response instructions ---\n%s\n", t.Instructions)
	}
	if t.jsonOutput {
		fmt.Fprintf(&b, "Return the final answer as JSON conforming to this response format:\n%s\n", t.format)
	}
	if t.parallel != nil && !*t.parallel {
		b.WriteString("Request at most one tool call in this turn.\n")
	}
	if t.maxOutput > 0 {
		fmt.Fprintf(&b, "Limit this response to %d output tokens.\n", t.maxOutput)
	}
	return b.String()
}

func (t turnRequest) cacheScope() string {
	if d := t.directive(); d != "" {
		return "\x00" + d
	}
	return ""
}
