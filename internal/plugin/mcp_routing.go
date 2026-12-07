package plugin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

const mcpRoutingHeader = "X-Agy-Relay-Mcp-Call"

func pickMCPAccount(id string, candidates []schedulerCandidate) (schedulerResponse, error) {
	owner, ok := agy.MCPCallOwner(id)
	if !ok {
		return schedulerResponse{}, agy.NewError(agy.CodeRequestScoped, "native MCP tool call is no longer waiting", http.StatusConflict)
	}
	for _, c := range candidates {
		if c.ID == owner && strings.EqualFold(c.Provider, agy.ProviderID) {
			return schedulerResponse{Handled: true, AuthID: c.ID}, nil
		}
	}
	return schedulerResponse{}, agy.OwnerUnavailable()
}

// The host's scheduler has no body. Carry the outstanding native call through
// the interceptor so account rotation does not strand the second HTTP request.
func nativeResultID(body []byte) string {
	if !bytes.Contains(body, []byte(agy.MCPCallPrefix)) {
		return ""
	}
	var envelope struct {
		Input    json.RawMessage
		Messages []json.RawMessage
		Contents []struct {
			Parts []struct {
				FunctionResponse struct {
					ID     string
					CallID string `json:"call_id"`
				}
			}
		}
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
	if len(messages) == 0 && len(envelope.Contents) > 0 {
		parts := envelope.Contents[len(envelope.Contents)-1].Parts
		if len(parts) == 1 {
			reply := parts[0].FunctionResponse
			id := reply.ID
			if id == "" {
				id = reply.CallID
			}
			if validMCPCallID(id) {
				return id
			}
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
	case last.Type == "function_call_output" || last.Type == "custom_tool_call_output" || last.Type == "tool_search_output":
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
	if validMCPCallID(id) {
		return id
	}
	return ""
}

func validMCPCallID(id string) bool {
	return strings.HasPrefix(id, agy.MCPCallPrefix) && len(id) == len(agy.MCPCallPrefix)+32
}
