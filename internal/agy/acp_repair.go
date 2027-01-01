package agy

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

// maxEchoedToolName bounds a model-invented tool name in logs, errors and the correction prompt.
const maxEchoedToolName = 64

// finishPrompt holds the original session and deadline through a single correction.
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
	corrected := false
	if err != nil {
		if err := p.correctionBudget(r); err != nil {
			return err
		}
		calls, err = correctPromptCalls(ctx, c, sink, r, names, err.Error(), decodeCorrectionPrompt(err))
		if err != nil {
			return err
		}
		corrected = true
	}
	// Models trained on other agents reach for tools such as Grep or Glob that the
	// client never advertised. Nothing was dispatched, so the same single correction
	// can ask for the batch again with advertised tools only.
	if unknown := undeclaredToolNames(calls, names); len(unknown) > 0 {
		if corrected {
			return undeclaredToolError(unknown)
		}
		if err := p.correctionBudget(r); err != nil {
			return err
		}
		calls, err = correctPromptCalls(ctx, c, sink, r, names, "undeclared tools "+quoteToolNames(unknown), undeclaredCorrectionPrompt(unknown, names))
		if err != nil {
			return err
		}
		if unknown = undeclaredToolNames(calls, names); len(unknown) > 0 {
			return undeclaredToolError(unknown)
		}
	}

	r.toolCalls = calls
	return p.chatReq.validateAnswer(*r)
}

// correctionBudget refuses a correction once the first reply used up max_output_tokens;
// the correction's output would only push the turn over the limit.
func (p *acpPlan) correctionBudget(r *agyResult) error {
	if p.chatReq.maxOutput > 0 && r.Usage.OutputTokens >= p.chatReq.maxOutput {
		return NewError(CodeRequestScoped, "agy exhausted max_output_tokens before it could correct the tool call", http.StatusBadGateway)
	}
	return nil
}

func decodeCorrectionPrompt(cause error) string {
	return fmt.Sprintf("Your previous client tool call could not be decoded (%s). Nothing was dispatched. "+
		"Return the entire intended batch as one JSON array, without Markdown. Preserve the tool names, order and argument values. "+
		"Double each literal backslash in JSON strings and use an object for each call's arguments. Do not execute any tools or add commentary.", cause)
}

func undeclaredCorrectionPrompt(unknown, names []string) string {
	return fmt.Sprintf("Your previous client tool call used tools this client does not provide (%s). Nothing was dispatched. "+
		"The tools available for this turn are %s. Return the entire intended batch as one JSON array, without Markdown, using only these tools. "+
		"Replace each unavailable call with available tools that serve the same purpose, and keep the other calls, their order and argument values. "+
		"Use an object for each call's arguments. Do not execute any tools or add commentary.", quoteToolNames(unknown), quoteToolNames(names))
}

// undeclaredToolNames lists each unadvertised name once, in call order.
func undeclaredToolNames(calls []toolcall.Call, names []string) []string {
	var unknown []string
	for _, call := range calls {
		name := call.Function.Name
		if slices.Contains(names, name) {
			continue
		}
		if len(name) > maxEchoedToolName {
			name = strings.ToValidUTF8(name[:maxEchoedToolName], "")
		}
		if !slices.Contains(unknown, name) {
			unknown = append(unknown, name)
		}
	}
	return unknown
}

func undeclaredToolError(unknown []string) error {
	return NewError(CodeRequestScoped, "agy returned an undeclared tool call after one correction: "+quoteToolNames(unknown), http.StatusBadGateway)
}

func quoteToolNames(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = strconv.Quote(name)
	}
	return strings.Join(quoted, ", ")
}

func correctPromptCalls(ctx context.Context, c *acpClient, sink *acpSink, r *agyResult, names []string, reason, prompt string) ([]toolcall.Call, error) {
	log.Printf("cpa-agy-relay: requesting one ACP tool call correction: %s", reason)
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
