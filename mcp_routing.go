package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

const mcpRoutingHeader = "X-Agy-Relay-Mcp-Call"

// The host's scheduler has no body. Carry the outstanding native call through
// the interceptor so account rotation does not strand the second HTTP request.
func nativeResultID(body []byte) string {
	if !bytes.Contains(body, []byte(mcpCallPrefix)) {
		return ""
	}
	var envelope struct {
		Input    json.RawMessage
		Messages []json.RawMessage
	}
	if json.Unmarshal(body, &envelope) != nil {
		return ""
	}
	messages := envelope.Messages
	if len(envelope.Input) > 0 {
		if json.Unmarshal(envelope.Input, &messages) != nil {
			return ""
		}
	}
	if len(messages) == 0 {
		return ""
	}
	var last struct {
		Type, Role string
		CallID     string `json:"call_id"`
		ToolCallID string `json:"tool_call_id"`
		Content    json.RawMessage
	}
	if json.Unmarshal(messages[len(messages)-1], &last) != nil {
		return ""
	}
	var id string
	switch {
	case last.Type == "function_call_output":
		id = last.CallID
	case last.Role == "tool":
		id = last.ToolCallID
	case last.Role == "user":
		var parts []struct {
			Type      string
			ToolUseID string `json:"tool_use_id"`
		}
		if json.Unmarshal(last.Content, &parts) == nil && len(parts) == 1 && parts[0].Type == "tool_result" {
			id = parts[0].ToolUseID
		}
	}
	if strings.HasPrefix(id, mcpCallPrefix) && len(id) == len(mcpCallPrefix)+32 {
		return id
	}
	return ""
}

func pickMCPAccount(id string, candidates []schedulerCandidate) (schedulerResponse, error) {
	mcpTurns.Lock()
	w := mcpTurns.waiting[id]
	mcpTurns.Unlock()
	if w == nil {
		return schedulerResponse{}, pError(errorCodeRequestScoped, "native MCP tool call is no longer waiting", http.StatusConflict)
	}
	for _, c := range candidates {
		if c.ID == w.turn.authID && strings.EqualFold(c.Provider, providerID) {
			return schedulerResponse{Handled: true, AuthID: c.ID}, nil
		}
	}
	return schedulerResponse{}, ownerUnavailable()
}
