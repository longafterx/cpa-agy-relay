package agy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/process"
)

const (
	acpSessionTimeout   = 60 * time.Second
	acpCloseTimeout     = 5 * time.Second
	acpWriteTimeout     = 10 * time.Second
	acpModelCacheTTL    = 10 * time.Minute
	acpCancelGrace      = 3 * time.Second
	acpPermissionCancel = "cancelled"
)

type acpRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpRPCError) Error() string { return fmt.Sprintf("agy acp error %d: %s", e.Code, e.Message) }

type acpMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *acpRPCError    `json:"error,omitempty"`
}

type acpReply struct {
	result json.RawMessage
	err    error
}

type acpUpdate struct {
	Kind    string
	Text    string
	Content json.RawMessage
}

type acpWriteReq struct {
	data []byte
	done chan error
}

// A current window can shrink after compaction. It is independent of
// cumulative API usage and must never enter the billable token counters.
type acpWindow struct {
	used, size int64
}

// acpSink queues one session's updates without blocking the shared reader.
type acpSink struct {
	// The ACP reader publishes a cumulative snapshot before the corresponding
	// MCP call. The bridge reads it independently of the text queue.
	turnUsage  atomic.Pointer[acpUsageSnapshot]
	window     atomic.Pointer[acpWindow]
	usageReady chan struct{}
	mu         sync.Mutex
	items      []acpUpdate
	notify     chan struct{}
}

func newACPSink() *acpSink {
	return &acpSink{notify: make(chan struct{}, 1), usageReady: make(chan struct{}, 1)}
}

func (s *acpSink) push(u acpUpdate) {
	s.mu.Lock()
	s.items = append(s.items, u)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *acpSink) drain() []acpUpdate {
	s.mu.Lock()
	items := s.items
	s.items = nil
	s.mu.Unlock()
	return items
}

type acpModelOption struct {
	ID   string
	Name string
}

type acpModelSet struct {
	Bases    []acpModelOption // configOptions "model" values, e.g. gemini-4-hydrogen
	Variants []acpModelOption // models.availableModels, e.g. gemini-4-hydrogen-high
	Fetched  time.Time
}

func (m acpModelSet) has(id string) bool {
	for _, o := range m.Bases {
		if o.ID == id {
			return true
		}
	}
	for _, o := range m.Variants {
		if o.ID == id {
			return true
		}
	}
	return false
}

type acpClient struct {
	key     string
	home    string
	busy    atomic.Int64
	cmd     *exec.Cmd
	in      io.WriteCloser
	writeCh chan acpWriteReq
	next    atomic.Int64

	mu       sync.Mutex
	pending  map[int64]chan acpReply
	sessions map[string]*acpSink
	seeding  map[string]bool
	models   acpModelSet

	agentVersion      string
	promptCaps        acpPromptCapabilities
	supportsTurnUsage bool
	resumeMethod      string
	mcp               *mcpBridge
	guardDir          string
	dead              chan struct{}
	deadOnce          sync.Once
	deadErr           error
	stderr            *tailBuffer
}

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func acpArgs(cfg Config) []string {
	args := []string{"acp"}
	if cfg.Sandbox {
		args = append(args, "--sandbox")
	}
	return args
}

// resolveSessionWorkdir ensures ACP session/new always receives an absolute cwd.
func resolveSessionWorkdir(workdir string) string {
	if trimmed := strings.TrimSpace(workdir); trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return abs
		}
		return trimmed
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		return wd
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return string(filepath.Separator)
}

func (c *acpClient) alive() bool {
	select {
	case <-c.dead:
		return false
	default:
		return true
	}
}

func (c *acpClient) shutdown(reason error) {
	c.markDead(reason)
	_ = c.in.Close()
	process.KillTree(c.cmd)
}

func (c *acpClient) markDead(reason error) {
	c.deadOnce.Do(func() {
		if reason == nil {
			reason = errors.New("agy acp exited")
		}
		c.deadErr = reason
		close(c.dead)
		c.mu.Lock()
		for id, ch := range c.pending {
			ch <- acpReply{err: reason}
			delete(c.pending, id)
		}
		for _, sink := range c.sessions {
			sink.push(acpUpdate{Kind: "__dead"})
		}
		c.mu.Unlock()
	})
}

func (c *acpClient) writeLoop() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("cpa-agy-relay: acp writer panic: %v", r)
		}
	}()
	for {
		select {
		case <-c.dead:
			return
		case req := <-c.writeCh:
			_, err := c.in.Write(req.data)
			req.done <- err
		}
	}
}

func (c *acpClient) readLoop(out io.Reader) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("cpa-agy-relay: acp reader panic: %v", r)
		}
		c.markDead(errors.New("agy acp exited"))
		// agy spawns a language-server child in its process group; reap the whole group.
		process.KillTree(c.cmd)
		_ = c.cmd.Wait()
		if c.guardDir != "" {
			_ = os.RemoveAll(c.guardDir)
		}
	}()
	scan := bufio.NewScanner(out)
	scan.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scan.Scan() {
		line := bytes.TrimSpace(scan.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg acpMessage
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		c.dispatch(msg)
	}
	if err := scan.Err(); err != nil {
		c.markDead(fmt.Errorf("reading agy acp output: %w", err))
	}
}

func (c *acpClient) dispatch(msg acpMessage) {
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method != "" && hasID:
		c.answerAgentRequest(msg)
	case msg.Method == "session/update":
		var p struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind       string          `json:"sessionUpdate"`
				Content    json.RawMessage `json:"content"`
				Used, Size json.RawMessage
				Meta       struct {
					Antigravity struct {
						TurnUsage *acpUsage `json:"turnUsage"`
					} `json:"antigravity"`
				} `json:"_meta"`
			} `json:"update"`
		}
		if json.Unmarshal(msg.Params, &p) != nil {
			return
		}
		c.mu.Lock()
		sink := c.sessions[p.SessionID]
		c.mu.Unlock()
		if sink == nil {
			return
		}
		if p.Update.Kind == "usage_update" {
			var used, size *int32
			if json.Unmarshal(p.Update.Used, &used) == nil && json.Unmarshal(p.Update.Size, &size) == nil &&
				used != nil && size != nil && *used >= 0 && *size > 0 {
				sink.window.Store(&acpWindow{used: int64(*used), size: int64(*size)})
			}
			if usage := p.Update.Meta.Antigravity.TurnUsage; usage != nil {
				sink.recordTurnUsage(*usage)
			}
			return
		}
		u := acpUpdate{Kind: p.Update.Kind, Content: p.Update.Content}
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(p.Update.Content, &block) == nil && block.Type == "text" {
			u.Text = block.Text
		}
		sink.push(u)
	case msg.Method == "" && hasID:
		var id int64
		if json.Unmarshal(msg.ID, &id) != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if msg.Error != nil {
			ch <- acpReply{err: msg.Error}
			return
		}
		ch <- acpReply{result: msg.Result}
	}
}

// Ignore permission requests from incomplete prompts even when opt-in approvals are enabled.
func (c *acpClient) answerAgentRequest(msg acpMessage) {
	if msg.Method == "session/request_permission" {
		outcome := map[string]any{"outcome": acpPermissionCancel}
		if id := c.allowOption(msg.Params); id != "" {
			outcome = map[string]any{"outcome": "selected", "optionId": id}
		}
		_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"outcome": outcome}}, acpCancelGrace)
		return
	}
	_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "not supported by cpa-agy-relay"}}, acpCancelGrace)
}

func (c *acpClient) allowOption(params json.RawMessage) string {
	if c.mcp == nil {
		return ""
	}
	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			ID                    string `json:"toolCallId"`
			Title, Name, ToolName string
		}
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &p) != nil {
		return ""
	}
	c.mu.Lock()
	seeding := c.seeding[p.SessionID]
	c.mu.Unlock()
	if seeding {
		return ""
	}
	for _, o := range p.Options {
		if o.Kind == "allow_once" && o.OptionID != "" &&
			c.mcp.approve(p.ToolCall.ID, p.ToolCall.Title, p.ToolCall.Name, p.ToolCall.ToolName) {
			return o.OptionID
		}
	}
	return ""
}

func (c *acpClient) write(v any) error {
	return c.writeWithTimeout(context.Background(), v, acpWriteTimeout)
}

func (c *acpClient) writeWithTimeout(ctx context.Context, v any, timeout time.Duration) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if c.writeCh == nil {
		// Direct writer fallback for unit tests constructing lightweight acpClient stubs.
		if _, err = c.in.Write(raw); err != nil {
			c.shutdown(fmt.Errorf("writing to agy acp: %w", err))
			return err
		}
		return nil
	}
	req := acpWriteReq{data: raw, done: make(chan error, 1)}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case c.writeCh <- req:
	case <-c.dead:
		return c.deadErr
	case <-ctx.Done():
		// Not queued yet, so the resident connection framing is still intact.
		return ctx.Err()
	case <-timer.C:
		err := errors.New("writing to agy acp timed out")
		c.shutdown(err)
		return err
	}

	select {
	case err := <-req.done:
		if err != nil {
			c.shutdown(fmt.Errorf("writing to agy acp: %w", err))
		}
		return err
	case <-c.dead:
		return c.deadErr
	case <-ctx.Done():
		// A partially written JSON-RPC line corrupts framing, so retire the resident.
		c.shutdown(ctx.Err())
		return ctx.Err()
	case <-timer.C:
		err := errors.New("writing to agy acp timed out")
		c.shutdown(err)
		return err
	}
}

func (c *acpClient) notify(method string, params any) {
	_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "method": method, "params": params}, acpCancelGrace)
}

func (c *acpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id, ch, err := c.beginCall(ctx, method, params)
	if err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-ctx.Done():
		c.forget(id)
		return nil, ctx.Err()
	}
}

// beginCall writes the complete JSON-RPC frame before returning its reply channel.
// The caller must forget id if it stops waiting before a reply arrives.
func (c *acpClient) beginCall(ctx context.Context, method string, params any) (int64, <-chan acpReply, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}
	if method == "session/prompt" {
		if err := c.checkGuard(); err != nil {
			return 0, nil, err
		}
	}
	id := c.next.Add(1)
	ch := make(chan acpReply, 1)
	c.mu.Lock()
	if !c.alive() {
		c.mu.Unlock()
		return 0, nil, c.deadErr
	}
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.writeWithTimeout(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}, acpWriteTimeout); err != nil {
		c.forget(id)
		return 0, nil, err
	}
	return id, ch, nil
}

func (c *acpClient) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *acpClient) register(sessionID string) *acpSink {
	sink := newACPSink()
	c.mu.Lock()
	c.sessions[sessionID] = sink
	c.mu.Unlock()
	return sink
}

func (c *acpClient) unregister(sessionID string) {
	c.mu.Lock()
	delete(c.sessions, sessionID)
	c.mu.Unlock()
}

func (c *acpClient) wrapErr(err error) error {
	if err == nil {
		return nil
	}
	var pe *Error
	if errors.As(err, &pe) {
		return err
	}
	var rpcErr *acpRPCError
	switch {
	case errors.As(err, &rpcErr):
		err = classifyAgyError(errors.New(rpcErr.Message), "")
	case errors.Is(err, context.DeadlineExceeded):
		return classifyAgyError(err, "")
	default:
		err = classifyAgyError(err, c.stderr.String())
	}
	// Only setACPModel can corroborate a rejection with the current catalog.
	if AsError(err).Code == errorCodeModelNotFound {
		return modelDiscoveryError()
	}
	return err
}

type acpSessionInfo struct {
	SessionID     string `json:"sessionId"`
	ConfigOptions []struct {
		ID       string `json:"id"`
		Category string `json:"category"`
		Options  []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	} `json:"configOptions"`
	Models struct {
		AvailableModels []struct {
			ModelID string `json:"modelId"`
			Name    string `json:"name"`
		} `json:"availableModels"`
	} `json:"models"`
}

func (s acpSessionInfo) modelSet() acpModelSet {
	set := acpModelSet{Fetched: time.Now()}
	for _, o := range s.ConfigOptions {
		if o.Category != "model" && o.ID != "model" {
			continue
		}
		for _, v := range o.Options {
			if id := strings.TrimSpace(v.Value); id != "" {
				set.Bases = append(set.Bases, acpModelOption{ID: id, Name: v.Name})
			}
		}
	}
	for _, m := range s.Models.AvailableModels {
		if id := strings.TrimSpace(m.ModelID); id != "" {
			set.Variants = append(set.Variants, acpModelOption{ID: id, Name: m.Name})
		}
	}
	return set
}

func (c *acpClient) newSession(ctx context.Context, cwd string) (acpSessionInfo, error) {
	return c.openSession(ctx, cwd, "")
}

// No output sink is registered during session/load, so replayed history is never streamed as a new reply.
func (c *acpClient) openSession(ctx context.Context, cwd, id string) (acpSessionInfo, error) {
	var info acpSessionInfo
	if c.guardDir != "" {
		cwd = c.guardDir
	}
	method := "session/new"
	params := map[string]any{"cwd": cwd, "mcpServers": []any{}}
	if id != "" {
		method = c.resumeMethod
		if method == "" {
			return info, NewError(CodeRequestScoped, "This agy version cannot restore a saved ACP session. Omit the conversation ID and resend the history.", http.StatusConflict)
		}
		params["sessionId"] = id
	}
	sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
	defer cancel()
	raw, err := c.call(sctx, method, params)
	if err != nil {
		if id != "" && sessionGone(err) {
			return info, NewError(CodeRequestScoped, "agy could not find this session. Omit the conversation ID and resend the history.", http.StatusConflict)
		}
		return info, err
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return info, err
	}
	if id != "" {
		if info.SessionID != "" && info.SessionID != id {
			return info, NewError("invalid_upstream_response", "agy restored a different session ID", http.StatusBadGateway)
		}
		info.SessionID = id // load and resume identify the session in the request
	}
	if info.SessionID == "" {
		return info, NewError("invalid_upstream_response", "agy acp returned no session ID", http.StatusBadGateway)
	}
	if set := info.modelSet(); len(set.Bases)+len(set.Variants) > 0 {
		c.mu.Lock()
		c.models = set
		c.mu.Unlock()
	}
	return info, nil
}

func (c *acpClient) closeSession(sessionID string) {
	c.unregister(sessionID)
	if !c.alive() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpCloseTimeout)
	defer cancel()
	_, _ = c.call(ctx, "session/close", map[string]any{"sessionId": sessionID})
}

// listModels returns the account's ACP model set, opening a throwaway session when the cache is stale.
func (c *acpClient) listModels(ctx context.Context, cwd string) (acpModelSet, error) {
	c.mu.Lock()
	cached := c.models
	c.mu.Unlock()
	if len(cached.Bases)+len(cached.Variants) > 0 && time.Since(cached.Fetched) < acpModelCacheTTL {
		return cached, nil
	}
	info, err := c.newSession(ctx, cwd)
	if err != nil {
		return acpModelSet{}, err
	}
	c.closeSession(info.SessionID)
	return info.modelSet(), nil
}

// acpModelChoice maps the plugin's model and effort to an ACP model ID, preferring the effort
// variant (e.g. gemini-4-hydrogen-xhigh) and falling back to the bare model.
func acpModelChoice(opts agyOptions, models acpModelSet) string {
	native := strings.TrimSpace(opts.NativeModel)
	if native == "" {
		return ""
	}
	effort := strings.TrimSpace(opts.ReasoningEffort)
	if effort != "" && extractEffortSuffix(native) == "" {
		candidates := []string{native + "-" + effort}
		switch effort {
		case "xhigh":
			candidates = append(candidates, native+"-x-high", native+"-extra-high")
		case "medium":
			candidates = append(candidates, native+"-med")
		}
		for _, candidate := range candidates {
			if models.has(candidate) {
				return candidate
			}
		}
	}
	return native
}

type acpPromptBlock = map[string]any

type acpUsage struct {
	InputTokens      int  `json:"inputTokens"`
	OutputTokens     int  `json:"outputTokens"`
	CachedReadTokens int  `json:"cachedReadTokens"`
	ThoughtTokens    *int `json:"thoughtTokens"`
	TotalTokens      int  `json:"totalTokens"`
}

func (u acpUsage) usage() agyUsage {
	// ACP input excludes cache reads. Reasoning is already included in output.
	input := u.InputTokens + u.CachedReadTokens
	result := agyUsage{
		InputTokens:     input,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: u.CachedReadTokens,
		TotalTokens:     input + u.OutputTokens,
	}
	if u.ThoughtTokens != nil {
		result.ThinkingTokens = *u.ThoughtTokens
	}
	return result
}

func (u acpUsage) validCounts(counts agyUsage) bool {
	// Without either the total or the breakdown, a lone partial counter
	// cannot distinguish a missing input/output field from a genuine zero.
	if u.TotalTokens == 0 && u.ThoughtTokens == nil && (counts.InputTokens == 0 || counts.OutputTokens == 0) {
		return false
	}
	return u.InputTokens >= 0 && u.CachedReadTokens >= 0 && counts.InputTokens >= u.InputTokens &&
		counts.OutputTokens >= 0 && counts.TotalTokens > 0 && counts.TotalTokens >= counts.InputTokens &&
		(u.TotalTokens == 0 || u.TotalTokens == counts.TotalTokens)
}

// The ACP reader is the only writer. Publish counters and their validity together
// so a rejected update cannot turn a genuinely missing sample into a continuation.
type acpUsageSnapshot struct {
	agyUsage
	unknownReasoning bool
	rejected         bool
}

func (s *acpSink) recordTurnUsage(wire acpUsage) {
	prev := s.turnUsage.Load()
	next := acpUsageSnapshot{agyUsage: wire.usage(), unknownReasoning: wire.ThoughtTokens == nil && wire.OutputTokens > 0}
	if !wire.validCounts(next.agyUsage) || next.ThinkingTokens < 0 || next.ThinkingTokens > next.OutputTokens ||
		(prev != nil && !next.follows(*prev)) {
		if prev != nil && !prev.rejected {
			bad := *prev
			bad.rejected = true
			s.turnUsage.Store(&bad)
		}
		return
	}
	// A duplicate without the breakdown cannot invalidate a complete snapshot.
	if prev != nil && next.OutputTokens == prev.OutputTokens && !prev.unknownReasoning && next.unknownReasoning {
		next.ThinkingTokens = prev.ThinkingTokens
		next.unknownReasoning = false
	}
	s.turnUsage.Store(&next)
	if prev == nil {
		select {
		case s.usageReady <- struct{}{}:
		default:
		}
	}
}

func (next agyUsage) covers(prev agyUsage) bool {
	return next.CacheReadTokens >= prev.CacheReadTokens && next.OutputTokens >= prev.OutputTokens &&
		next.InputTokens-next.CacheReadTokens >= prev.InputTokens-prev.CacheReadTokens
}

func (next acpUsageSnapshot) follows(prev acpUsageSnapshot) bool {
	if !next.covers(prev.agyUsage) {
		return false
	}
	return next.unknownReasoning || prev.unknownReasoning || (next.ThinkingTokens >= prev.ThinkingTokens &&
		next.OutputTokens-next.ThinkingTokens >= prev.OutputTokens-prev.ThinkingTokens)
}

// runACP executes one prompt on the resident agy for cfg's account. onDelta, when set, receives
// assistant text as it streams; returning an error from it cancels the ACP turn.
func runACP(parentCtx context.Context, plan *acpPlan, onDelta func(string) error, onPromptStart func(), canRetry func() bool) (agyResult, error) {
	cfg, opts := plan.cfg, plan.opts
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, requestTimeout(cfg))
	defer cancel()

	emitted := false
	wrapped := func(text string) error {
		emitted = true
		if onDelta == nil {
			return nil
		}
		return onDelta(text)
	}
	var blocks []acpPromptBlock
	var reuse *acpConv
	if plan.reuse != nil {
		blocks, reuse = plan.follow, plan.reuse
	} else {
		var err error
		if blocks, err = plan.ensureFull(); err != nil {
			return agyResult{}, err
		}
	}
	result, conv, err, retryable := runACPOnce(ctx, plan, blocks, wrapped, onPromptStart, reuse)
	// Explicit IDs may recover a missing live session, but a transport failure after the prompt
	// was sent has unknown delivery. Replaying that turn on the same ID could duplicate it.
	missing := err != nil && reuse != nil && sessionGone(err)
	safeRetry := missing || (retryable && opts.ConversationID == "")
	if err != nil && safeRetry && !emitted && (canRetry == nil || canRetry()) && ctx.Err() == nil {
		full, fullErr := plan.ensureFull()
		if fullErr != nil {
			return agyResult{}, fullErr
		}
		result, conv, err, _ = runACPOnce(ctx, plan, full, wrapped, onPromptStart, nil)
	}
	if err == nil {
		plan.retainConv(conv, result.visibleText(), result.toolCalls, len(result.toolCalls) > 0)
	}
	result.prompt = plan.promptStats
	return result, err
}

func sessionGone(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session") && (strings.Contains(msg, "not found") || strings.Contains(msg, "unknown") || strings.Contains(msg, "no such"))
}

// runACPOnce runs one turn on reuse's session, or a fresh one. A successful turn leaves the session
// open for the caller to retain; retryable covers resident exits and discovery failures before any prompt.
func runACPOnce(ctx context.Context, plan *acpPlan, blocks []acpPromptBlock, onDelta func(string) error, onPromptStart func(), reuse *acpConv) (agyResult, *acpConv, error, bool) {
	cfg, opts := plan.cfg, plan.opts
	var c *acpClient
	var sessionID string
	var info acpSessionInfo
	var err error
	if reuse != nil {
		c, sessionID, info = reuse.client, reuse.sessionID, reuse.info
	} else if c, err = acquireACP(ctx, cfg); err != nil {
		return agyResult{}, nil, err, isModelDiscoveryError(err)
	}
	c.busy.Add(1)
	defer c.busy.Add(-1)
	if reuse != nil && !c.alive() {
		return agyResult{}, nil, errors.New("resident agy of the reused session exited"), true
	}

	// Even a cancelled text prefix persists in agy. Validate this attempt's
	// attachments before changing a live session or starting the stream.
	blocks, err = c.promptCaps.encodeMedia(ctx, blocks)
	if err != nil {
		restoreConv(reuse)
		return agyResult{}, nil, err, false
	}
	if reuse != nil {
		if opts.ConversationID != "" {
			if err := setACPModel(ctx, c, reuse.info, opts); err != nil {
				c.closeSession(sessionID)
				return agyResult{}, nil, err, false
			}
		}
	} else {
		info, err = c.openSession(ctx, resolveSessionWorkdir(cfg.Workdir), opts.ConversationID)
		if err != nil {
			err = c.modelSetupError(err)
		} else {
			sessionID = info.SessionID
			err = setACPModel(ctx, c, info, opts)
		}
		if err != nil {
			if sessionID != "" {
				c.closeSession(sessionID)
			}
			if isModelDiscoveryError(err) {
				retireColdACP(c)
				return agyResult{}, nil, err, true
			}
			return agyResult{}, nil, err, !c.alive()
		}
	}

	if onPromptStart != nil {
		onPromptStart()
	}
	catalog := plan.promptCatalog
	if cfg.MaxPromptBytes == 0 && len(blocks[0]["text"].(string)) > acpTextBudget {
		// With splitting disabled agy can truncate long input. A successful
		// answer alone cannot confirm that it retained the complete catalog.
		catalog = nil
	}
	blocks, err = prepareACPText(ctx, c, sessionID, blocks, cfg, &plan.promptStats)
	if err != nil {
		c.closeSession(sessionID)
		err = c.wrapErr(err)
		return agyResult{}, nil, err, !c.alive() && !isModelDiscoveryError(err)
	}
	sink := c.register(sessionID)
	result, err, retryable := runACPTurn(ctx, c, sessionID, sink, blocks, onDelta)
	if err == nil {
		err = plan.finishPrompt(ctx, c, sink, &result)
	}
	if err != nil {
		c.closeSession(sessionID)
		return result, nil, err, retryable && !isModelDiscoveryError(err)
	}
	c.unregister(sessionID)
	result.window = sink.window.Load()
	if reuse != nil {
		result.historyReused = max(0, lastAssistantIndex(plan.chatReq.Messages)+1)
	}
	if catalog != nil && cfg.ACPToolTransport == "prompt" && catalog.definitions == nil {
		catalog.index(plan.chatReq.Tools)
	}
	return result, &acpConv{client: c, sessionID: sessionID, info: info, promptCatalog: catalog}, nil, false
}

// runACPTurn sends one prompt on an open session and streams its reply through onDelta.
func runACPTurn(ctx context.Context, c *acpClient, sessionID string, sink *acpSink, blocks []acpPromptBlock, onDelta func(string) error) (agyResult, error, bool) {
	done := make(chan acpPromptOutcome, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- acpPromptOutcome{err: fmt.Errorf("acp prompt panic: %v", r)}
			}
		}()
		raw, err := c.call(ctx, "session/prompt", map[string]any{"sessionId": sessionID, "prompt": blocks})
		done <- acpPromptOutcome{raw: raw, err: err}
	}()

	var text strings.Builder
	cancelTurn := func() {
		c.notify("session/cancel", map[string]any{"sessionId": sessionID})
	}
	handle := func(items []acpUpdate) error {
		for _, u := range items {
			if u.Kind != "agent_message_chunk" || u.Text == "" {
				continue
			}
			text.WriteString(u.Text)
			if err := onDelta(u.Text); err != nil {
				return err
			}
		}
		return nil
	}

	for {
		select {
		case <-sink.notify:
			if err := handle(sink.drain()); err != nil {
				cancelTurn()
				waitPrompt(done)
				return agyResult{}, err, false
			}
		case out := <-done:
			if err := handle(sink.drain()); err != nil {
				return agyResult{}, err, false
			}
			if out.err != nil {
				if ctx.Err() != nil {
					cancelTurn()
					return agyResult{}, classifyAgyError(context.DeadlineExceeded, ""), false
				}
				return agyResult{}, c.wrapErr(out.err), !c.alive()
			}
			var res struct {
				StopReason string   `json:"stopReason"`
				Usage      acpUsage `json:"usage"`
			}
			_ = json.Unmarshal(out.raw, &res)
			if res.StopReason == "cancelled" {
				return agyResult{}, newRetryableError("agy_cancelled", "Antigravity turn was cancelled", http.StatusBadGateway), false
			}
			if res.StopReason == "max_turn_requests" {
				return agyResult{}, NewError(CodeRequestScoped, "agy reached its per-turn request limit", 502), false
			}
			if res.StopReason == "refusal" {
				return agyResult{}, NewError("agy_refusal", "Antigravity refused the request", http.StatusBadRequest), false
			}
			counts := res.Usage.usage()
			if c.mcp != nil && !res.Usage.validCounts(counts) {
				counts = agyUsage{} // Fall back to the last valid update or transcript.
			}
			return agyResult{
				ConversationID:   sessionID,
				Status:           "SUCCESS",
				incomplete:       res.StopReason == "max_tokens",
				Response:         text.String(),
				Usage:            counts,
				unknownReasoning: c.mcp != nil && res.Usage.ThoughtTokens == nil,
			}, nil, false
		case <-ctx.Done():
			cancelTurn()
			waitPrompt(done)
			return agyResult{}, classifyAgyError(context.DeadlineExceeded, ""), false
		}
	}
}

type acpPromptOutcome struct {
	raw json.RawMessage
	err error
}

// waitPrompt lets a cancelled turn settle so the session can be closed cleanly.
func waitPrompt(done <-chan acpPromptOutcome) {
	select {
	case <-done:
	case <-time.After(acpCancelGrace):
	}
}
