package agy

import (
	"errors"
	"net/http"
	"sync"
	"time"
)

// Each handoff has its own wait, but never extends the original turn.
func (t *mcpTurn) resultWait() time.Duration {
	wait, err := time.ParseDuration(t.resultTimeout)
	if err != nil || wait <= 0 {
		wait, _ = time.ParseDuration(defaultMCPResultTimeout)
	}
	if deadline, ok := t.ctx.Deadline(); ok {
		return min(wait, time.Until(deadline))
	}
	return wait
}

type mcpWaiter struct {
	history string
	turn    *mcpTurn
	call    *mcpInvocation
	timer   *time.Timer
}

// A live turn owns its capacity slot until its worker exits. A call is available
// to the scheduler and to result delivery only while it is parked in waiting.
type mcpTurnRegistry struct {
	mu      sync.Mutex
	live    map[*mcpTurn]bool
	waiting map[string]*mcpWaiter
}

var mcpTurns = mcpTurnRegistry{
	live:    make(map[*mcpTurn]bool),
	waiting: make(map[string]*mcpWaiter),
}

// Local capacity is shared by credentials. Rotating or cooling a healthy
// credential on this 503 cannot make a new slot, so stop this request only.
func mcpBusy(reason string) error {
	return NewError(CodeRequestScoped, "mcp_busy: "+reason+". Retry shortly.", http.StatusServiceUnavailable)
}

func (r *mcpTurnRegistry) start(t *mcpTurn, cfg Config) error {
	t.account = SessionHome(t.home) // Resolve aliases outside the registry lock.
	limit := cfg.MCPMaxConcurrent
	if limit <= 0 {
		limit = defaultMCPMaxConcurrent
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.live) >= limit {
		return mcpBusy("all native MCP sessions are in use")
	}
	if remaining := cfg.MCPMaxConcurrentPerAccount; remaining > 0 {
		for turn := range r.live {
			if turn.account == t.account {
				remaining--
				if remaining == 0 {
					return mcpBusy("this account has no free native MCP sessions")
				}
			}
		}
	}
	r.live[t] = true
	return nil
}

// A catalog change replaces the process, not the client turn. Transfer the
// existing slot with the claim, then stop the old process outside the lock.
func (r *mcpTurnRegistry) replace(id string, next *mcpTurn) error {
	r.mu.Lock()
	w, err := r.lookupLocked(id, next.scope)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	r.removeLocked(w)
	delete(r.live, w.turn)
	next.account = w.turn.account
	r.live[next] = true
	r.mu.Unlock()
	w.turn.cancel()
	<-w.turn.done
	return nil
}

// MCPBusyHomes is a scheduling hint. start always checks both limits again.
func MCPBusyHomes(limit int) map[string]bool {
	if limit <= 0 {
		return nil
	}
	busy := make(map[string]bool)
	counts := make(map[string]int)
	mcpTurns.mu.Lock()
	defer mcpTurns.mu.Unlock()
	for t := range mcpTurns.live {
		counts[t.account]++
		if counts[t.account] >= limit {
			busy[t.account] = true
		}
	}
	return busy
}

func (r *mcpTurnRegistry) finish(t *mcpTurn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.live, t)
	for _, w := range r.waiting {
		if w.turn == t {
			r.removeLocked(w)
		}
	}
}

func (r *mcpTurnRegistry) cancelExcept(keep map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for t := range r.live {
		if !keep[t.home] {
			t.cancel()
		}
	}
}

func (r *mcpTurnRegistry) park(t *mcpTurn, call *mcpInvocation, history string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.live[t] {
		return errors.New("MCP session ended before tool delivery")
	}
	if err := t.ctx.Err(); err != nil {
		return err
	}
	if len(call.calls) == 0 || len(call.calls) > MaxMCPBatchCalls {
		return errors.New("invalid MCP invocation size")
	}
	w := &mcpWaiter{turn: t, call: call, history: history}
	seen := make(map[string]bool, len(call.calls))
	for _, child := range call.calls {
		if child.ID == "" || seen[child.ID] || r.waiting[child.ID] != nil {
			return errors.New("duplicate MCP call ID")
		}
		seen[child.ID] = true
	}
	for _, child := range call.calls {
		r.waiting[child.ID] = w
	}
	w.timer = time.AfterFunc(t.resultWait(), func() { r.expire(w) })
	return nil
}

func (r *mcpTurnRegistry) expire(w *mcpWaiter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waiting[w.call.calls[0].ID] == w {
		r.removeLocked(w)
		w.turn.cancel()
	}
}

func (r *mcpTurnRegistry) owner(id string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.waiting[id]
	if w == nil || w.turn.ctx.Err() != nil {
		return "", false
	}
	return w.turn.authID, true
}

// peek leaves the call available while the client result is validated. claim
// rechecks under the lock so only one of two concurrent retries can deliver it.
func (r *mcpTurnRegistry) peek(id, scope string) (*mcpWaiter, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lookupLocked(id, scope)
}

func (r *mcpTurnRegistry) claim(id, scope string) (*mcpWaiter, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	w, err := r.lookupLocked(id, scope)
	if err != nil {
		return nil, err
	}
	r.removeLocked(w)
	return w, nil
}

func (r *mcpTurnRegistry) lookupLocked(id, scope string) (*mcpWaiter, error) {
	w := r.waiting[id]
	if w == nil || w.turn.scope != scope || w.turn.ctx.Err() != nil {
		return nil, NewError(CodeRequestScoped,
			"native tool call expired, already answered, or belongs to another account or client",
			http.StatusConflict)
	}
	return w, nil
}

func (r *mcpTurnRegistry) removeLocked(w *mcpWaiter) {
	for _, child := range w.call.calls {
		delete(r.waiting, child.ID)
	}
	w.timer.Stop()
}

func (r *mcpTurnRegistry) cancelCall(id, scope string) {
	if w, err := r.claim(id, scope); err == nil {
		w.turn.cancel()
	}
}

// MCPCallOwner identifies the account with a pending native tool result.
func MCPCallOwner(id string) (string, bool) { return mcpTurns.owner(id) }

// MCPResultOwner checks the entire result set before the scheduler picks an
// account. The executor still rechecks client, history and unclaimed IDs.
func MCPResultOwner(ids []string) (string, bool) {
	if len(ids) == 0 || len(ids) > MaxMCPBatchCalls {
		return "", false
	}
	mcpTurns.mu.Lock()
	defer mcpTurns.mu.Unlock()
	w := mcpTurns.waiting[ids[0]]
	if w == nil || w.turn.ctx.Err() != nil || len(w.call.calls) != len(ids) {
		return "", false
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if mcpTurns.waiting[id] != w || seen[id] {
			return "", false
		}
		seen[id] = true
	}
	return w.turn.authID, true
}
