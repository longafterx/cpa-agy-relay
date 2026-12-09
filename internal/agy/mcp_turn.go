package agy

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

type mcpTurn struct {
	identities map[string]toolIdentity
	directives string
	sessionID  atomic.Pointer[string]
	authID     string
	ctx        context.Context
	cancel     context.CancelFunc
	scope      string
	home       string
	bridge     *mcpBridge
	text       chan string
	done       chan struct{}
	result     agyResult
	err        error
}

func mcpScope(req Request, cfg Config, opts agyOptions) string {
	client := sha256.Sum256([]byte(req.Headers.Get("Authorization") + "\x00" + req.Headers.Get("X-Api-Key")))
	return fmt.Sprintf("%s\x00%s\x00%x", convScope(cfg, opts), req.AuthID, client)
}

// Only the trailing tool result can resume a suspended native call. Older native
// IDs in completed history are normal input to a new user turn.
func mcpContinuation(msgs []chatMessage) (chatMessage, bool, error) {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if !strings.EqualFold(m.Role, "tool") {
			break
		}
		if strings.HasPrefix(m.ToolCallID, MCPCallPrefix) {
			if i != len(msgs)-1 || (i > 0 && strings.EqualFold(msgs[i-1].Role, "tool")) {
				return m, true, NewError(CodeRequestScoped, "native MCP results must be returned one call at a time", 409)
			}
			return m, true, nil
		}
	}
	return chatMessage{}, false, nil
}

type mcpResultPart struct {
	Type, Text string
	ImageURL   string `json:"image_url"`
	FileData   string `json:"file_data"`
	FileURL    string `json:"file_url"`
	Filename   string
}

func mcpResultParts(raw json.RawMessage) ([]mcpResultPart, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []mcpResultPart{{Type: "text", Text: text}}, nil
	}
	var parts []mcpResultPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, NewError(CodeRequestScoped, "MCP tool result must be text or Responses content parts", 400)
	}
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text":
		case "input_image":
			if p.ImageURL == "" {
				return nil, NewError(CodeRequestScoped, "MCP tool result image_url requires a URL", 400)
			}
		case "input_file":
			if p.FileData == "" && p.FileURL == "" {
				return nil, inputError("tool result file requires file_data or file_url")
			}
		default:
			return nil, NewError(CodeRequestScoped, "unsupported MCP tool result block: "+p.Type, 400)
		}
	}
	return parts, nil
}

func nativeToolContent(raw json.RawMessage) ([]map[string]any, error) {
	parts, err := mcpResultParts(raw)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text":
			out = append(out, map[string]any{"type": "text", "text": p.Text})
		case "input_image":
			content, err := acpImageBlock(p.ImageURL)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any(content))
		case "input_file":
			data, mime, err := decodeMediaRef(nonEmpty(p.FileData, p.FileURL), mimeFromName(p.Filename))
			if err != nil {
				return nil, inputError("invalid tool result file: " + err.Error())
			}
			if len(data) == 0 || len(data) > acpMediaMaxBytes {
				return nil, inputError("invalid tool result file size")
			}
			out = append(out, map[string]any{"type": "resource", "resource": map[string]any{
				"uri": fmt.Sprintf("urn:sha256:%x", sha256.Sum256(data)), "mimeType": mime, "blob": base64.StdEncoding.EncodeToString(data),
			}})
		}
	}
	return out, nil
}

func (t *mcpTurn) next(ctx context.Context, messages []chatMessage, required bool, onText func(string) error) (agyResult, error) {
	var segment strings.Builder
	for {
		select {
		case chunk := <-t.text:
			segment.WriteString(chunk)
			if onText != nil {
				if err := onText(chunk); err != nil {
					t.cancel()
					return agyResult{}, err
				}
			}
		case call := <-t.bridge.calls:
			calls, _ := json.Marshal([]toolcall.Call{call.call})
			text, _ := json.Marshal(segment.String())
			assistant := chatMessage{Role: "assistant", Content: text, ToolCalls: calls}
			if segment.Len() > 0 {
				assistant.Phase = "commentary"
			}
			history := append(messages[:len(messages):len(messages)], assistant)
			if err := mcpTurns.park(t, call, convKey("", nil, history)); err != nil {
				t.cancel()
				return agyResult{}, err
			}
			return agyResult{ConversationID: *t.sessionID.Load(), nativeMCP: true, identities: t.identities, toolCalls: []toolcall.Call{call.call}, Response: segment.String()}, nil
		case <-t.done:
			result := t.result
			result.Response = segment.String()
			result.nativeMCP = true
			if t.err == nil && required && !result.incomplete {
				return agyResult{}, NewError(CodeRequestScoped, "agy completed without the required MCP tool call", 502)
			}
			return result, t.err
		case <-ctx.Done():
			t.cancel()
			return agyResult{}, ctx.Err()
		}
	}
}

// routeMCP decides the transport before either path can emit output or start a turn.
func (p *acpPlan) routeMCP(req Request) error {
	chat := &p.chatReq
	msg, resume, err := mcpContinuation(chat.Messages)
	if err != nil {
		return err
	}
	if !resume && len(chat.Tools) == 0 && !(chat.ToolChoice == "none" && len(chat.identities) > 0) {
		return nil
	}
	suppliedTools := chat.Tools != nil
	catalog, err := makeMCPCatalog(chat.Tools)
	if err != nil {
		return err
	}
	// Harness uses each response's input usage to detect context overflow. ACP
	// reports usage when session/prompt finishes, which can span many native
	// tool calls. Give new Harness requests one completed prompt per response.
	// A result for an outstanding native call still belongs to its parked turn.
	product, _, _ := strings.Cut(req.Headers.Get("User-Agent"), "/")
	needsPromptUsage := !resume && len(chat.Tools) > 0 && strings.EqualFold(product, "deepseek-harness")
	if catalog.fits() && !needsPromptUsage {
		p.nativeCatalog = &catalog
		chat.nativeTools = true
	} else {
		// A fallback must not grant agy's local tools additional permissions.
		p.cfg.DangerouslySkipPermissions = false
		p.scope = mcpScope(req, p.cfg, p.opts) + chat.cacheScope()
	}
	if !resume {
		return nil
	}

	scope := mcpScope(req, p.cfg, p.opts)
	w, err := mcpTurns.peek(msg.ToolCallID, scope)
	if err != nil {
		return err
	}
	if p.opts.ConversationID != "" && p.opts.ConversationID != *w.turn.sessionID.Load() {
		return NewError(CodeRequestScoped, "MCP call belongs to a different conversation", 409)
	}
	changed := chat.cacheScope() != w.turn.directives
	if suppliedTools && (!reflect.DeepEqual(catalog, w.turn.bridge.catalog) || !reflect.DeepEqual(chat.identities, w.turn.identities)) {
		changed = true
	}
	if chat.ToolChoice == "none" && len(w.turn.bridge.catalog.tools) > 0 {
		changed = true
	}
	last := lastAssistantIndex(chat.Messages)
	if last > 0 && convKey("", nil, chat.Messages[:last+1]) != w.history {
		changed = true
	}
	if !changed {
		p.resumeNative = true
		return nil
	}
	if last < 1 {
		return NewError(CodeRequestScoped, "a changed MCP catalog requires the original input and assistant call", 409)
	}

	if p.usesPromptFallback() {
		var calls []toolcall.Call
		if last != len(chat.Messages)-2 || json.Unmarshal(chat.Messages[last].ToolCalls, &calls) != nil ||
			!slices.ContainsFunc(calls, func(c toolcall.Call) bool {
				return c.ID == msg.ToolCallID && c.Function.Name == w.call.call.Function.Name
			}) {
			return NewError(CodeRequestScoped, "prompt fallback requires the assistant call matching the native tool result", 409)
		}
	}

	// Build the replay before consuming the pending call. Invalid media or an
	// oversized prompt under max_prompt_action=error can then be retried.
	if _, err := mcpResultParts(msg.Content); err != nil {
		return err
	}
	p.opts.ConversationID = ""
	if _, err := p.ensureFull(); err != nil {
		return err
	}
	if _, err := mcpTurns.claim(msg.ToolCallID, scope); err != nil {
		return err
	}
	w.turn.cancel()
	<-w.turn.done
	return nil
}

func (p *acpPlan) executeNativeMCP(
	ctx context.Context, req Request, onText func(string) error,
) (agyResult, error) {
	cfg, opts, chat := p.cfg, p.opts, p.chatReq
	scope := mcpScope(req, cfg, opts)
	if p.resumeNative {
		msg := chat.Messages[len(chat.Messages)-1]
		content, err := nativeToolContent(msg.Content)
		if err != nil {
			return agyResult{}, err
		}
		w, err := mcpTurns.claim(msg.ToolCallID, scope)
		if err != nil {
			return agyResult{}, err
		}
		w.call.answer <- content
		return w.turn.next(ctx, chat.Messages, chat.requiredTool, onText)
	}
	blocks, err := p.ensureFull()
	if err != nil {
		return agyResult{}, err
	}
	paths := p.mediaRefs // The native turn owns these until its last result.
	p.mediaRefs = nil
	// The upstream turn outlives the first HTTP response while Codex executes a tool.
	life, cancel := context.WithTimeout(context.Background(), requestTimeout(cfg))
	t := &mcpTurn{
		identities: chat.identities, directives: chat.cacheScope(),
		authID: req.AuthID, home: cfg.AccountHome, scope: scope,
		ctx: life, cancel: cancel, text: make(chan string), done: make(chan struct{}),
	}
	if err := mcpTurns.start(t); err != nil {
		cancel()
		releaseMediaRefs(paths)
		return agyResult{}, err
	}
	t.bridge, err = newMCPBridge(life, cancel, *p.nativeCatalog)
	if err != nil {
		cancel()
		releaseMediaRefs(paths)
		mcpTurns.finish(t)
		return agyResult{}, err
	}
	go func() {
		defer func() {
			if v := recover(); v != nil {
				t.err = fmt.Errorf("MCP session failed: %v", v)
			}
			cancel()
			releaseMediaRefs(paths)
			mcpTurns.finish(t)
			close(t.done)
			_ = os.RemoveAll(t.bridge.dir)
		}()
		t.result, t.err = t.run(cfg, opts, blocks)
	}()
	return t.next(ctx, chat.Messages, chat.requiredTool, onText)
}

func (t *mcpTurn) run(cfg Config, opts agyOptions, blocks []acpPromptBlock) (agyResult, error) {
	cfg.DangerouslySkipPermissions = false
	c, err := startACP(cfg, "", t.bridge)
	if err != nil {
		return agyResult{}, err
	}
	var release func()
	defer func() {
		c.shutdown(errors.New("native MCP turn ended"))
		untrackTempACP(c)
		if release != nil {
			release()
		}
	}()
	if opts.ConversationID != "" && c.resumeMethod != "" {
		var cached *acpConv
		cached, release, err = claimConv("", cfg.AccountHome, opts.ConversationID)
		if err != nil {
			return agyResult{}, err
		}
		if cached != nil {
			cached.client.closeSession(cached.sessionID)
		}
	}
	info, err := c.openSession(t.ctx, t.bridge.dir, opts.ConversationID)
	if err != nil {
		return agyResult{}, c.wrapErr(err)
	}
	sid := info.SessionID
	if opts.ConversationID == "" {
		_, release, err = claimConv("", cfg.AccountHome, sid)
		if err != nil {
			return agyResult{}, err
		}
	}
	t.sessionID.Store(&sid)
	if err := setACPModel(t.ctx, c, info, opts); err != nil {
		return agyResult{}, err
	}
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	select {
	case <-t.bridge.listed:
	case <-t.ctx.Done():
		return agyResult{}, t.ctx.Err()
	case <-c.dead:
		return agyResult{}, c.wrapErr(c.deadErr)
	case <-timer.C:
		return agyResult{}, NewError(CodeRequestScoped, "agy did not load the native MCP tool catalog", 502)
	}
	blocks, err = prepareACPText(t.ctx, c, sid, blocks, cfg)
	if err != nil {
		return agyResult{}, err
	}
	sink := c.register(sid)
	defer c.unregister(sid)
	t.bridge.active.Store(true)
	defer t.bridge.active.Store(false)
	result, err, _ := runACPTurn(t.ctx, c, sid, sink, blocks, func(text string) error {
		select {
		case t.text <- text:
			return nil
		case <-t.ctx.Done():
			return t.ctx.Err()
		}
	})
	return result, err
}
