package agy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

// Session reuse: Antigravity only hits its prompt cache inside one session, so a finished turn stays
// open under a fingerprint of the transcript the client will resend and the next turn continues it.

const (
	acpConvIdleTTL = 30 * time.Minute
	acpConvMax     = 256
)

type acpConv struct {
	client        *acpClient
	sessionID     string
	info          acpSessionInfo
	lastUsed      time.Time
	cacheKey      string
	promptCatalog *promptCatalog
}

type sessionKey struct{ home, id string }

var acpConvs = struct {
	sync.Mutex
	m      map[string]*acpConv
	busy   map[sessionKey]int
	native map[sessionKey]*mcpCheckpoint
}{m: map[string]*acpConv{}, busy: map[sessionKey]int{}, native: map[sessionKey]*mcpCheckpoint{}}

// Claim by transcript or explicit ID under the same lock. A transcript miss can replay in a new
// session, but an explicit ID must never split a conversation or attach to another in-flight turn.
func claimConv(key, home, id string) (*acpConv, func(), error) {
	acpConvs.Lock()
	defer acpConvs.Unlock()
	ref := sessionKey{home, id}
	if id != "" {
		if acpConvs.busy[ref] != 0 {
			return nil, nil, NewError(CodeRequestScoped, "This conversation is busy. Retry after the current turn.", 409)
		}
		delete(acpConvs.native, ref)
		for k, conv := range acpConvs.m {
			if conv.sessionID == id && conv.client.home == home {
				key = k
				break
			}
		}
	}
	c := acpConvs.m[key]
	if key != "" {
		delete(acpConvs.m, key)
	}
	if c != nil && !c.client.alive() {
		c = nil
	}
	if id == "" {
		if c == nil {
			return nil, nil, nil
		}
		ref = sessionKey{c.client.home, c.sessionID}
		if acpConvs.busy[ref] != 0 {
			acpConvs.m[key] = c
			return nil, nil, nil
		}
	}
	return c, holdSessionLocked(ref), nil
}

func holdSessionLocked(ref sessionKey) func() {
	acpConvs.busy[ref]++
	return func() {
		acpConvs.Lock()
		defer acpConvs.Unlock()
		acpConvs.busy[ref]--
		if acpConvs.busy[ref] == 0 {
			delete(acpConvs.busy, ref)
		}
	}
}

// Reserve the ID before eviction so a pending close cannot cancel a subsequent explicit resume.
func evictConvLocked(c *acpConv) {
	release := holdSessionLocked(sessionKey{c.client.home, c.sessionID})
	safeGo("closeConv", func() {
		defer release()
		c.client.closeSession(c.sessionID)
	})
}

func putConv(key string, c *acpConv) {
	acpConvs.Lock()
	c.lastUsed = time.Now()
	c.cacheKey = key
	if old := acpConvs.m[key]; old != nil && old != c {
		evictConvLocked(old)
	}
	acpConvs.m[key] = c
	for k, v := range acpConvs.m {
		if v != c && (time.Since(v.lastUsed) > acpConvIdleTTL || !v.client.alive()) {
			evictConvLocked(v)
			delete(acpConvs.m, k)
		}
	}
	for len(acpConvs.m) > acpConvMax {
		oldestKey := ""
		var oldest *acpConv
		for k, v := range acpConvs.m {
			if oldest == nil || v.lastUsed.Before(oldest.lastUsed) {
				oldestKey, oldest = k, v
			}
		}
		delete(acpConvs.m, oldestKey)
		evictConvLocked(oldest)
	}
	acpConvs.Unlock()
}

// restoreConv puts an unused conversation back unless a newer entry already replaced key.
func restoreConv(c *acpConv) {
	if c == nil || !c.client.alive() {
		return
	}

	acpConvs.Lock()
	key := c.cacheKey
	if existing := acpConvs.m[key]; existing == nil {
		c.lastUsed = time.Now()
		acpConvs.m[key] = c
	} else if existing != c {
		evictConvLocked(c)
	}
	acpConvs.Unlock()
}

func dropAllConvs() {
	acpConvs.Lock()
	acpConvs.m = map[string]*acpConv{}
	clear(acpConvs.native)
	acpConvs.Unlock()
}

// acpPlan carries the prompts for a request: when a stored session matches the history, only
// follow is built up front so historical attachment URLs are only fetched on a cache miss/replay.
type acpPlan struct {
	promptStats    acpPromptStats
	reservedNative *mcpTurn // Owned by the plan until the worker starts.
	nativeCatalog  *mcpCatalog
	resumeNative   []chatMessage
	full           []acpPromptBlock
	hasFull        bool
	follow         []acpPromptBlock
	reuse          *acpConv
	scope          string
	promptCatalog  *promptCatalog
	chatReq        turnRequest
	opts           agyOptions
	cfg            Config
	debug          string
	releaseClaim   func()
	mediaRefs      []string
}

func (p *acpPlan) ensureFull() ([]acpPromptBlock, error) {
	if p.hasFull {
		return p.full, nil
	}
	full, paths, err := buildACPBlocks(p.chatReq, p.opts, p.cfg)
	if err != nil {
		return nil, err
	}
	p.full = full
	p.hasFull = true
	p.mediaRefs = append(p.mediaRefs, paths...)
	return p.full, nil
}

func (p *acpPlan) release() {
	if t := p.reservedNative; t != nil {
		t.cancel()
		mcpTurns.finish(t)
		p.reservedNative = nil
	}
	if p.releaseClaim != nil {
		p.releaseClaim()
		p.releaseClaim = nil
	}
	if len(p.mediaRefs) > 0 {
		releaseMediaRefs(p.mediaRefs)
		p.mediaRefs = nil
	}
}

func convScope(cfg Config, opts agyOptions) string {
	return cfg.AccountHome + "\x00" + cfg.Workdir + "\x00" + opts.NativeModel + "\x00" + opts.ReasoningEffort
}

func planACP(req Request, opts agyOptions, cfg Config) (*acpPlan, error) {
	chatReq, err := req.readTurn()
	if err != nil {
		return nil, err
	}
	plan := &acpPlan{
		scope:   convScope(cfg, opts) + chatReq.cacheScope(),
		chatReq: chatReq,
		opts:    opts,
		cfg:     cfg,
		debug:   cfg.ConvDebugFile,
	}
	if cfg.ACPToolTransport == "mcp" {
		if err := plan.routeMCP(req); err != nil {
			plan.release()
			return nil, err
		}
		if plan.nativeCatalog != nil {
			return plan, nil
		}
	} else if pending, err := mcpContinuation(chatReq.Messages); err != nil || len(pending) > 0 {
		return nil, NewError(CodeRequestScoped, "native MCP results cannot be resumed in prompt mode", 409)
	}

	if len(chatReq.Tools) > 0 {
		plan.scope = mcpScope(req, cfg, opts) + chatReq.cacheScope()
		// Hash the effective, ordered definitions once for both transcript lookup
		// and explicit session IDs. Scope includes the current Responses directives.
		catalogKey := convKey(plan.scope, chatReq.Tools, nil)
		plan.promptCatalog = &promptCatalog{key: catalogKey, scope: sha256.Sum256([]byte(plan.scope)), required: chatReq.requiredTool}
		plan.scope += "\x00" + catalogKey
	}

	var key string
	var history []chatMessage
	if opts.ConversationID == "" {
		last := lastAssistantIndex(chatReq.Messages)
		if last < 0 || last == len(chatReq.Messages)-1 || strings.EqualFold(req.Headers.Get(handoffHeader), "true") {
			convDebug(plan.debug, map[string]any{"event": "lookup", "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
			if _, err := plan.ensureFull(); err != nil {
				return nil, err
			}
			return plan, nil
		}
		history = chatReq.Messages[:last+1]
		key = convKey(plan.scope, nil, history)
	}
	plan.reuse, plan.releaseClaim, err = claimConv(key, cfg.AccountHome, opts.ConversationID)
	if err != nil {
		return nil, err
	}
	if key != "" && plan.debug != "" {
		convDebug(plan.debug, map[string]any{
			"event": "lookup", "key": key[:12], "hit": plan.reuse != nil, "n": len(chatReq.Messages),
			"tools": len(chatReq.Tools), "scope": plan.scope, "src": req.SourceFormat, "msgs": describeMessages(history),
		})
	}
	if plan.reuse == nil {
		_, err = plan.ensureFull()
	} else {
		var paths []string
		plan.follow, paths, err = plan.followUp(plan.reuse)
		plan.mediaRefs = append(plan.mediaRefs, paths...)
	}
	if err != nil {
		restoreConv(plan.reuse)
		plan.release()
		return nil, err
	}
	return plan, nil
}

func (p *acpPlan) followUp(conv *acpConv) ([]acpPromptBlock, []string, error) {
	// Only the live follow-up gets this rendering hint. ensureFull must be able
	// to rebuild the complete catalog if the resident dies after lookup.
	chat, opts := p.chatReq, p.opts
	opts.ConversationID = conv.sessionID
	if previous := conv.promptCatalog; previous != nil {
		switch {
		case p.promptCatalog == nil:
			chat.promptToolNotice = "No client tools are available for this turn. Answer without calling earlier tools.\n"
		case p.promptCatalog.matches(previous):
			p.promptCatalog = previous
			chat.promptToolNotice = "Use the most recent client tool definitions in this session. Return client calls in the tool_calls JSON fence as previously instructed.\n"
			if chat.requiredTool {
				chat.promptToolNotice += requiredToolInstruction
			}
		case p.opts.ConversationID != "" && p.cfg.ACPToolTransport == "prompt":
			chat.promptToolUpdate = p.promptCatalog.update(previous, chat.Tools)
		}
	}
	return buildACPBlocks(chat, opts, p.cfg)
}

// retainConv keeps a finished turn's session for the request that will carry this reply as history.
func (p *acpPlan) retainConv(conv *acpConv, reply string, toolCalls []toolcall.Call, isToolCall bool) {
	if conv == nil {
		return
	}
	if !isToolCall && strings.TrimSpace(reply) == "" {
		conv.client.closeSession(conv.sessionID)
		return
	}
	if p.opts.ConversationID != "" {
		// The client may have sent only the latest message. Never index this as a full transcript.
		putConv("id:"+conv.client.home+"\x00"+conv.sessionID, conv)
		return
	}
	assistant := chatMessage{Role: "assistant"}
	if isToolCall {
		if reply != "" {
			assistant.Phase = "commentary"
			assistant.Content, _ = json.Marshal(reply)
		}
		assistant.ToolCalls, _ = json.Marshal(toolCalls)
	} else {
		assistant.Content, _ = json.Marshal(reply)
	}
	history := append(append([]chatMessage(nil), p.chatReq.Messages...), assistant)
	key := convKey(p.scope, nil, history)
	convDebug(p.debug, map[string]any{
		"event": "store", "key": key[:12], "n": len(history), "tools": len(p.chatReq.Tools),
		"scope": p.scope, "msgs": describeMessages(history),
	})
	putConv(key, conv)
}

func lastAssistantIndex(messages []chatMessage) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(messages[i].Role), "assistant") {
			return i
		}
	}
	return -1
}

func startsWithSlash(text string) bool {
	return strings.HasPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "/")
}

// Fingerprint the ordered transcript, including call/result IDs and exact text.
func convKey(scope string, tools []json.RawMessage, messages []chatMessage) string {
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	write(scope)
	for _, t := range tools {
		write(canonJSON(t))
	}
	write("\x1e")
	for _, m := range messages {
		write(canonRole(m.Role))
		if m.Phase == "commentary" {
			write(m.Phase)
		}
		write(canonContent(m.Content))
		write(m.ToolCallID)
		for _, call := range canonToolCalls(m.ToolCalls) {
			write(call)
		}
		write("\x1e")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func canonRole(role string) string {
	switch r := strings.ToLower(strings.TrimSpace(role)); r {
	case "", "user":
		return "user"

	default:
		return r
	}
}

func canonContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var parts []string
	for _, block := range blocks {
		if text, ok := block["text"].(string); ok {
			parts = append(parts, text)
			continue
		}
		encoded, _ := json.Marshal(block)
		sum := sha256.Sum256(encoded)
		parts = append(parts, "[block "+hex.EncodeToString(sum[:8])+"]")
	}
	return strings.Join(parts, "")
}

// canonText drops all whitespace: streamed replies come back split into parts at arbitrary points,
// sometimes mid-word, so only the non-space characters are stable.
func canonText(raw json.RawMessage) string {
	return strings.Join(strings.Fields(canonContent(raw)), "")
}

func canonToolCalls(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var calls []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return []string{canonJSON(raw)}
	}
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.ID+"\x00"+c.Function.Name+"("+canonJSON(json.RawMessage(toolcall.NormalizeArguments(c.Function.Arguments)))+")")
	}
	return out
}

// canonJSON re-encodes JSON with sorted object keys; invalid JSON is returned trimmed.
func canonJSON(raw json.RawMessage) string {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if dec.Decode(&v) != nil {
		return strings.TrimSpace(string(raw))
	}
	out, _ := json.Marshal(v)
	return string(out)
}

var convDebugMu sync.Mutex

// convDebug appends one JSON line when conv_debug_file is set; it holds message excerpts, so it is
// meant for short troubleshooting sessions only.
func convDebug(path string, event map[string]any) {
	if path == "" {
		return
	}
	event["time"] = time.Now().Format(time.RFC3339Nano)
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	convDebugMu.Lock()
	defer convDebugMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func describeMessages(messages []chatMessage) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		text := canonText(m.Content)
		calls := strings.Join(canonToolCalls(m.ToolCalls), ";")
		sum := sha256.Sum256([]byte(canonRole(m.Role) + "\x00" + text + "\x00" + calls))
		head, tail := text, ""
		if len(text) > 80 {
			head, tail = text[:80], text[len(text)-40:]
		}
		entry := map[string]any{"role": canonRole(m.Role), "sha": hex.EncodeToString(sum[:6]), "len": len(text), "head": head}
		if tail != "" {
			entry["tail"] = tail
		}
		if calls != "" {
			if len(calls) > 160 {
				calls = calls[:160]
			}
			entry["calls"] = calls
		}
		if len(m.Content) > 0 && m.Content[0] == '[' {
			entry["blocks"] = true
		}
		out = append(out, entry)
	}
	return out
}
