package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

type mcpTurn struct {
	authID string
	ctx    context.Context
	cancel context.CancelFunc
	scope  string
	home   string
	bridge *mcpBridge
	text   chan string
	done   chan struct{}
	result agyResult
	err    error
}

func mcpScope(req rpcExecutorRequest, cfg pluginConfig, opts agyOptions) string {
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
		if strings.HasPrefix(m.ToolCallID, mcpCallPrefix) {
			if i != len(msgs)-1 || (i > 0 && strings.EqualFold(msgs[i-1].Role, "tool")) {
				return m, true, pError(errorCodeRequestScoped, "native MCP results must be returned one call at a time", 409)
			}
			return m, true, nil
		}
	}
	return chatMessage{}, false, nil
}

func nativeToolContent(raw json.RawMessage) ([]map[string]any, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []map[string]any{{"type": "text", "text": text}}, nil
	}
	var parts []struct {
		Type, Text string
		ImageURL   struct{ URL string } `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, pError(errorCodeRequestScoped, "MCP tool result must be text or Chat Completions content parts", 400)
	}
	out := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text", "output_text":
			out = append(out, map[string]any{"type": "text", "text": p.Text})
		case "image_url":
			content, err := acpImageBlock(p.ImageURL.URL)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any(content))
		default:
			return nil, pError(errorCodeRequestScoped, "unsupported MCP tool result block: "+p.Type, 400)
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
					return agyResult{}, errACPClientGone
				}
			}
		case call := <-t.bridge.calls:
			calls, _ := json.Marshal([]toolcall.Call{call.call})
			text, _ := json.Marshal(segment.String())
			assistant := chatMessage{Role: "assistant", Content: text, ToolCalls: calls}
			history := append(messages[:len(messages):len(messages)], assistant)
			if err := mcpTurns.park(t, call, convKey("", nil, history)); err != nil {
				t.cancel()
				return agyResult{}, err
			}
			return agyResult{nativeMCP: true, nativeCalls: []toolcall.Call{call.call}, Response: segment.String()}, nil
		case <-t.done:
			result := t.result
			result.Response = segment.String()
			result.nativeMCP = true
			if t.err == nil && required {
				return agyResult{}, pError(errorCodeRequestScoped, "agy completed without the required MCP tool call", 502)
			}
			return result, t.err
		case <-ctx.Done():
			t.cancel()
			return agyResult{}, ctx.Err()
		}
	}
}

func useNativeMCP(req rpcExecutorRequest, cfg pluginConfig, opts agyOptions) bool {
	if cfg.ACPToolTransport != "mcp" {
		return false
	}
	if opts.HasTools {
		return true
	}
	var chat chatCompletionRequest
	if json.Unmarshal(req.Payload, &chat) != nil {
		return false
	}
	_, ok, _ := mcpContinuation(chat.Messages)
	return ok
}

func executeNativeMCP(ctx context.Context, req rpcExecutorRequest, cfg pluginConfig, opts agyOptions, onText func(string) error) (agyResult, error) {
	chat, err := decodeChatRequest(req.Payload)
	if err != nil {
		return agyResult{}, err
	}
	scope := mcpScope(req, cfg, opts)
	msg, resume, err := mcpContinuation(chat.Messages)
	if err != nil {
		return agyResult{}, err
	}
	catalog, required, err := requestedMCPCatalog(chat)
	if err != nil {
		return agyResult{}, err
	}
	if resume {
		w, err := mcpTurns.peek(msg.ToolCallID, scope)
		if err != nil {
			return agyResult{}, err
		}
		changed := chat.Tools != nil && !reflect.DeepEqual(catalog, w.turn.bridge.catalog)
		if chat.ToolChoice == "none" && len(w.turn.bridge.catalog.tools) > 0 {
			changed = true
		}
		last := lastAssistantIndex(chat.Messages)
		if last > 0 && convKey("", nil, chat.Messages[:last+1]) != w.history {
			changed = true
		}
		if changed && last < 1 {
			return agyResult{}, pError(errorCodeRequestScoped, "a changed MCP catalog requires the original input and assistant call", 409)
		}
		content, err := nativeToolContent(msg.Content)
		if err != nil {
			return agyResult{}, err
		}
		// Validation and media conversion can be retried without consuming a live call.
		w, err = mcpTurns.claim(msg.ToolCallID, scope)
		if err != nil {
			return agyResult{}, err
		}
		if !changed {
			w.call.answer <- content
			return w.turn.next(ctx, chat.Messages, required, onText)
		}
		// The IDE catalog belongs to the process. Rebuild from the client's
		// transcript when it changes, so an old tool can never be offered.
		w.turn.cancel()
		select {
		case <-w.turn.done:
		case <-ctx.Done():
			return agyResult{}, ctx.Err()
		}
	}
	chat.nativeTools = true
	blocks, paths, err := buildACPBlocks(chat, opts, cfg)
	if err != nil {
		return agyResult{}, err
	}
	// The upstream turn outlives the first HTTP response while Codex executes a tool.
	life, cancel := context.WithTimeout(context.Background(), commandTimeout(cfg))
	t := &mcpTurn{
		authID: req.AuthID, home: cfg.AccountHome, scope: scope,
		ctx: life, cancel: cancel, text: make(chan string), done: make(chan struct{}),
	}
	if err := mcpTurns.start(t); err != nil {
		cancel()
		releaseMediaRefs(paths)
		return agyResult{}, err
	}
	t.bridge, err = newMCPBridge(life, cancel, catalog)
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
	return t.next(ctx, chat.Messages, required, onText)
}

func (t *mcpTurn) run(cfg pluginConfig, opts agyOptions, blocks []acpPromptBlock) (agyResult, error) {
	cfg.DangerouslySkipPermissions = false
	c, err := startACP(cfg, "", t.bridge)
	if err != nil {
		return agyResult{}, err
	}
	defer untrackTempACP(c)
	defer c.shutdown(errors.New("native MCP turn ended"))
	info, err := c.newSession(t.ctx, t.bridge.dir)
	if err != nil {
		return agyResult{}, c.wrapErr(err)
	}
	sid := info.SessionID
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
		return agyResult{}, pError(errorCodeRequestScoped, "agy did not load the native MCP tool catalog", 502)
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
