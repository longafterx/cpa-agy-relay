package agy

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

type responseObject = map[string]any

func responseID(prefix string) string {
	var id [16]byte
	rand.Read(id[:])
	return prefix + hex.EncodeToString(id[:])
}

func responseText(text string) responseObject {
	return responseObject{"type": "output_text", "text": text, "annotations": []any{}}
}

func responseMessage(id, status string, content []responseObject) responseObject {
	return responseObject{"id": id, "type": "message", "role": "assistant", "status": status, "content": content}
}

func responseCall(c toolcall.Call, identity toolIdentity) (responseObject, error) {
	item := responseObject{"id": responseID("fc_"), "status": "completed", "call_id": c.ID}
	if identity.Namespace != "" {
		item["namespace"] = identity.Namespace
	}
	name := identity.Name
	if name == "" {
		name = c.Function.Name
	}
	switch identity.Kind {
	case "custom":
		var args struct{ Input *string }
		if json.Unmarshal([]byte(c.Function.Arguments), &args) != nil || args.Input == nil {
			return nil, NewError(CodeRequestScoped, "agy returned an invalid custom tool input", 502)
		}
		item["type"] = "custom_tool_call"
		item["name"] = name
		item["input"] = *args.Input
	case "tool_search":
		args := json.RawMessage(c.Function.Arguments)
		if !json.Valid(args) || !strings.HasPrefix(strings.TrimSpace(string(args)), "{") {
			return nil, NewError(CodeRequestScoped, "agy returned invalid tool search arguments", 502)
		}
		item["type"] = "tool_search_call"
		item["execution"] = "client"
		item["arguments"] = args
	default:
		item["type"] = "function_call"
		item["name"] = name
		item["arguments"] = c.Function.Arguments
	}
	return item, nil
}

type responseEnvelope struct {
	id, model string
	created   int64
}

func newEnvelope(req Request) responseEnvelope {
	return responseEnvelope{id: responseID("resp_"), model: displayModel(req.Model), created: time.Now().Unix()}
}

func (e responseEnvelope) body(status, conversation string, output []responseObject, usage any) responseObject {
	body := responseObject{"object": "response", "id": e.id, "model": e.model, "created_at": e.created, "status": status, "output": output, "usage": usage, "error": nil, "incomplete_details": nil, "store": false}
	if conversation != "" {
		body["conversation_id"] = conversation
	}
	return body
}

func (r agyResult) visibleText() string {
	if len(r.toolCalls) == 0 || r.nativeMCP {
		return r.Response
	}
	if i := toolcall.FenceStart(r.Response); i > 0 && toolcall.ClassifyPrefix(r.Response) == toolcall.PrefixNone {
		return r.Response[:i]
	}
	return ""
}

func finalBody(e responseEnvelope, req Request, r agyResult, messageID string) (responseObject, []responseObject, error) {
	output := []responseObject{}
	identities := r.identities
	if identities == nil && req.turn != nil {
		identities = req.turn.identities
	}
	status := "completed"
	if r.incomplete {
		status = "incomplete"
	}
	text := r.visibleText()
	if len(text) > 0 {
		msg := responseMessage(messageID, status, []responseObject{responseText(text)})
		if len(r.toolCalls) > 0 {
			msg["phase"] = "commentary"
		} else {
			msg["phase"] = "final_answer"
		}
		output = append(output, msg)
	}
	for _, c := range r.toolCalls {
		item, err := responseCall(c, identities[c.Function.Name])
		if err != nil {
			return nil, nil, err
		}
		output = append(output, item)
	}
	if !r.incomplete && len(r.toolCalls) == 0 && strings.TrimSpace(text) == "" {
		return nil, nil, emptyResponseError()
	}
	u := r.Usage
	usage := responseObject{
		"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens, "total_tokens": u.TotalTokens,
		"input_tokens_details": responseObject{"cached_tokens": u.CacheReadTokens},
	}
	if !r.unknownReasoning {
		usage["output_tokens_details"] = responseObject{"reasoning_tokens": u.ThinkingTokens}
	}
	body := e.body(status, r.ConversationID, output, usage)
	if w := r.window; w != nil && w.used > 0 && w.used <= w.size {
		body["agy_context"] = responseObject{"used": w.used, "size": w.size}
	}
	if req.turn != nil && req.turn.metadata != nil {
		body["metadata"] = req.turn.metadata
	} else {
		body["metadata"] = map[string]string{}
	}
	if r.incomplete {
		body["incomplete_details"] = responseObject{"reason": "max_output_tokens"}
	}
	return body, output, nil
}

func makeResponse(req Request, r agyResult) ([]byte, error) {
	body, _, err := finalBody(newEnvelope(req), req, r, responseID("msg_"))
	if err != nil {
		return nil, err
	}
	// CPA's Codex response translators consume the terminal event, even for non-streaming requests.
	if req.Format == "codex" {
		return json.Marshal(responseObject{"type": "response." + body["status"].(string), "response": body})
	}
	return json.Marshal(body)
}
