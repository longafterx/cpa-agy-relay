package agy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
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
	client    *acpClient
	sessionID string
	info      acpSessionInfo
	lastUsed  time.Time
}

type sessionKey struct{ home, id string }

var acpConvs = struct {
	sync.Mutex
	m    map[string]*acpConv
	busy map[sessionKey]int
}{m: map[string]*acpConv{}, busy: map[sessionKey]int{}}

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
	c.lastUsed = time.Now()

	acpConvs.Lock()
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
func restoreConv(key string, c *acpConv) {
	if c == nil || !c.client.alive() {
		return
	}

	acpConvs.Lock()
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
	acpConvs.Unlock()
}

// acpPlan carries the prompts for a request: when a stored session matches the history, only
// follow is built up front so historical attachment URLs are only fetched on a cache miss/replay.
type acpPlan struct {
	full         []acpPromptBlock
	hasFull      bool
	follow       []acpPromptBlock
	reuse        *acpConv
	scope        string
	tools        []json.RawMessage
	messages     []chatMessage
	chatReq      chatCompletionRequest
	opts         agyOptions
	cfg          Config
	debug        string
	releaseClaim func()
	mediaRefs    []string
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
	chatReq, err := decodeChatRequest(req.Payload)
	if err != nil {
		return nil, err
	}
	plan := &acpPlan{
		scope:    convScope(cfg, opts),
		tools:    chatReq.Tools,
		messages: chatReq.Messages,
		chatReq:  chatReq,
		opts:     opts,
		cfg:      cfg,
		debug:    cfg.ConvDebugFile,
	}
	if opts.ConversationID != "" {
		blocks, err := plan.ensureFull()
		if err != nil {
			return nil, err
		}
		plan.follow = blocks
		plan.reuse, plan.releaseClaim, err = claimConv("", cfg.AccountHome, opts.ConversationID)
		if err != nil {
			plan.release()
			return nil, err
		}
		return plan, nil
	}
	last := lastAssistantIndex(chatReq.Messages)
	if last < 0 || last == len(chatReq.Messages)-1 || strings.EqualFold(req.Headers.Get(handoffHeader), "true") {
		convDebug(plan.debug, map[string]any{"event": "lookup", "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
		if _, err := plan.ensureFull(); err != nil {
			return nil, err
		}
		return plan, nil
	}
	key := convKey(plan.scope, plan.tools, chatReq.Messages[:last+1])
	conv, release, _ := claimConv(key, cfg.AccountHome, "")
	plan.releaseClaim = release
	convDebug(plan.debug, map[string]any{"event": "lookup", "key": key[:12], "hit": conv != nil, "n": len(chatReq.Messages),
		"tools": len(chatReq.Tools), "scope": plan.scope, "src": req.SourceFormat, "msgs": describeMessages(chatReq.Messages[:last+1])})
	if conv != nil {
		var attachments []acpPromptBlock
		text, err := buildFollowUpPrompt(chatReq.Messages[last+1:], len(chatReq.Tools) > 0, cfg.Workdir, &attachments)
		if err == nil && cfg.MaxPromptBytes > 0 && cfg.MaxPromptAction == PromptActionError && len(text) > cfg.MaxPromptBytes {
			releaseMediaRefs(mediaPathsFromBlocks(attachments))
			log.Printf("cpa-agy-relay: rejecting oversized acp follow-up prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(text), cfg.MaxPromptBytes, len(chatReq.Messages)-(last+1), len(chatReq.Tools), opts.NativeModel)
			err = promptTooLargeErrorWithContext(len(text), cfg.MaxPromptBytes, len(chatReq.Messages)-(last+1), len(chatReq.Tools))
		}
		if err == nil {
			plan.reuse = conv
			plan.follow = append([]acpPromptBlock{{"type": "text", "text": text}}, attachments...)
			plan.mediaRefs = append(plan.mediaRefs, mediaPathsFromBlocks(attachments)...)
			return plan, nil
		}
		restoreConv(key, conv)
		plan.release()
		return nil, err
	}
	if _, err := plan.ensureFull(); err != nil {
		return nil, err
	}
	return plan, nil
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
		assistant.Content = json.RawMessage("null")
		assistant.ToolCalls, _ = json.Marshal(toolCalls)
	} else {
		assistant.Content, _ = json.Marshal(reply)
	}
	history := append(append([]chatMessage(nil), p.messages...), assistant)
	key := convKey(p.scope, p.tools, history)
	convDebug(p.debug, map[string]any{"event": "store", "key": key[:12], "n": len(history), "tools": len(p.tools),
		"scope": p.scope, "msgs": describeMessages(history)})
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

func buildFollowUpPrompt(messages []chatMessage, hasTools bool, workdir string, attachments *[]acpPromptBlock) (string, error) {
	if !hasTools && len(messages) == 1 && canonRole(messages[0].Role) == "user" {
		content, err := messageContent(messages[0].Content, workdir, attachments)
		if err != nil {
			return "", err
		}
		// Never pass a bare "/" message to agy acp, which has no --disable-slash-commands flag.
		if !startsWithSlash(content) {
			return content, nil
		}
	}
	var b strings.Builder
	for i, msg := range messages {
		content, err := messageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", fmt.Errorf("message %d: %w", i+1, err)
		}
		b.WriteString("--- message role=" + canonRole(msg.Role))
		if msg.Name != "" {
			b.WriteString(" name=" + msg.Name)
		}
		if msg.ToolCallID != "" {
			b.WriteString(" tool_call_id=" + msg.ToolCallID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			b.WriteString(strings.TrimRight(content, "\n") + "\n")
		}
	}
	if hasTools {
		b.WriteString("\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a ```tool_calls JSON block as instructed earlier.]\n")
	}
	return b.String(), nil
}

// convKey fingerprints a transcript. It ignores what proxies rewrite on the way back (tool call IDs,
// whitespace, argument key order, text-vs-block content) so a client's echo matches what was sent.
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
		write(canonText(m.Content))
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
	case "developer":
		return "system"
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
		out = append(out, c.Function.Name+"("+canonJSON(json.RawMessage(toolcall.NormalizeArguments(c.Function.Arguments)))+")")
	}
	sort.Strings(out)
	return out
}

// canonJSON re-encodes JSON with sorted object keys; invalid JSON is returned trimmed.
func canonJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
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
