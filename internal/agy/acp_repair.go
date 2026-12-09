package agy

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

// finishPrompt holds the original session and deadline through a single format correction.
// No part of the batch is returned until its entire payload has been decoded.
func (p *acpPlan) finishPrompt(ctx context.Context, c *acpClient, sink *acpSink, r *agyResult) error {
	names := toolcall.NamesFromSpecs(p.chatReq.Tools)
	if len(names) == 0 {
		return p.chatReq.validateAnswer(*r)
	}
	if r.incomplete {
		if i := toolcall.FenceStart(r.Response); i >= 0 {
			r.Response = r.Response[:i]
		}
		return nil
	}

	calls, err := toolcall.Parse(r.Response, names, true)
	if err != nil {
		if p.chatReq.maxOutput > 0 && r.Usage.OutputTokens >= p.chatReq.maxOutput {
			return NewError(CodeRequestScoped, "agy exhausted max_output_tokens before it could correct the tool call", http.StatusBadGateway)
		}
		calls, err = correctPromptCalls(ctx, c, sink, r, names, err)
		if err != nil {
			return err
		}
	}
	for _, call := range calls {
		if !slices.Contains(names, call.Function.Name) {
			return NewError(CodeRequestScoped, "agy returned an undeclared tool call", http.StatusBadGateway)
		}
	}

	r.toolCalls = calls
	return p.chatReq.validateAnswer(*r)
}

func correctPromptCalls(ctx context.Context, c *acpClient, sink *acpSink, r *agyResult, names []string, cause error) ([]toolcall.Call, error) {
	log.Printf("cpa-agy-relay: requesting one ACP tool call correction: %v", cause)
	prompt := fmt.Sprintf("Your previous client tool call could not be decoded (%s). Nothing was dispatched. "+
		"Return the entire intended batch as one JSON array, without Markdown. Preserve the tool names, order and argument values. "+
		"Double each literal backslash in JSON strings and use an object for each call's arguments. Do not execute any tools or add commentary.", cause)
	blocks := []acpPromptBlock{{"type": "text", "text": prompt}}
	// The first reply owns any client-visible commentary. Buffer the correction privately.
	correction, err, _ := runACPTurn(ctx, c, r.ConversationID, sink, blocks, func(string) error { return nil })
	if err != nil {
		return nil, err
	}
	r.Usage.InputTokens += correction.Usage.InputTokens
	r.Usage.OutputTokens += correction.Usage.OutputTokens
	r.Usage.ThinkingTokens += correction.Usage.ThinkingTokens
	r.Usage.CacheReadTokens += correction.Usage.CacheReadTokens
	r.Usage.TotalTokens += correction.Usage.TotalTokens
	if correction.incomplete {
		return nil, NewError(CodeRequestScoped, "agy tool call correction was truncated", http.StatusBadGateway)
	}
	// A correction is exclusively a tool batch. Require the whole payload even if
	// the model used a plain JSON array or the generic json fence on its second try.
	reply := strings.TrimSpace(correction.Response)
	if body, ok := strings.CutPrefix(reply, "```json"); ok {
		reply = "```tool_calls" + body
	}
	var calls []toolcall.Call
	switch {
	case toolcall.FenceStart(reply) >= 0:
		calls, err = toolcall.Parse(reply, names, true)
	case strings.HasPrefix(reply, "["), strings.HasPrefix(reply, "{"):
		calls, err = toolcall.ParseBatch(reply, names)
	default:
		return nil, NewError(CodeRequestScoped, "agy returned no complete tool_calls batch after one correction", http.StatusBadGateway)
	}
	if err != nil {
		return nil, NewError(CodeRequestScoped, "agy returned invalid tool_calls after one correction: "+err.Error(), http.StatusBadGateway)
	}
	if len(calls) == 0 {
		return nil, NewError(CodeRequestScoped, "agy returned no tool calls after one correction", http.StatusBadGateway)
	}
	return calls, nil
}
