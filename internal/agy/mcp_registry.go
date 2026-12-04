package agy

import (
	"errors"
	"net/http"
	"sync"
	"time"
)

const maxMCPTurns = 4

const mcpResultTimeout = 150 * time.Second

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

func (r *mcpTurnRegistry) start(t *mcpTurn) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.live) >= maxMCPTurns {
		return newRetryableError("mcp_busy", "all native MCP sessions are in use", http.StatusServiceUnavailable)
	}
	r.live[t] = true
	return nil
}

func (r *mcpTurnRegistry) finish(t *mcpTurn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.live, t)
	for id, w := range r.waiting {
		if w.turn == t {
			r.removeLocked(id, w)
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
	id := call.call.ID
	w := &mcpWaiter{turn: t, call: call, history: history}
	w.timer = time.AfterFunc(mcpResultTimeout, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.waiting[id] == w {
			delete(r.waiting, id)
			t.cancel()
		}
	})
	r.waiting[id] = w
	return nil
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
	r.removeLocked(id, w)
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

func (r *mcpTurnRegistry) removeLocked(id string, w *mcpWaiter) {
	delete(r.waiting, id)
	w.timer.Stop()
}

func (r *mcpTurnRegistry) cancelCall(id, scope string) {
	if w, err := r.claim(id, scope); err == nil {
		w.turn.cancel()
	}
}

// MCPCallOwner identifies the account with a pending native tool result.
func MCPCallOwner(id string) (string, bool) { return mcpTurns.owner(id) }
