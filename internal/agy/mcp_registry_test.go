package agy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

func TestMCPConcurrentAdmission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		global, account, want int
	}{
		{"shared capacity", 5, 0, 5},
		{"two per home", 5, 2, 4},
		{"global applies first", 3, 2, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := mcpTurnRegistry{live: map[*mcpTurn]bool{}, waiting: map[string]*mcpWaiter{}}
			cfg := DefaultConfig()
			cfg.MCPMaxConcurrent, cfg.MCPMaxConcurrentPerAccount = tc.global, tc.account
			homes := []string{t.TempDir(), t.TempDir()}
			type attempt struct {
				turn *mcpTurn
				err  error
			}
			const n = 32
			start := make(chan struct{})
			done := make(chan attempt, n)
			for i := range n {
				go func() {
					turn := &mcpTurn{home: homes[i%2], authID: fmt.Sprint(i), ctx: context.Background()}
					<-start
					done <- attempt{turn, r.start(turn, cfg)}
				}()
			}
			close(start)
			var live []*mcpTurn
			byHome := map[string]int{}
			for range n {
				a := <-done
				if a.err == nil {
					live = append(live, a.turn)
					byHome[a.turn.home]++
				} else if e := AsError(a.err); e.Code != CodeRequestScoped || e.HTTPStatus != http.StatusServiceUnavailable || e.Retryable {
					t.Errorf("invalid refusal: %+v", *e)
				}
			}
			if len(live) != tc.want {
				t.Fatalf("admitted %d, want %d", len(live), tc.want)
			}
			for _, count := range byHome {
				if tc.account > 0 && count > tc.account {
					t.Fatalf("account admitted %d", count)
				}
			}
			for _, turn := range live {
				r.finish(turn)
			}
			if err := r.start(live[0], cfg); err != nil {
				t.Fatalf("leaked slots: %v", err)
			}
			r.finish(live[0])
		})
	}
}

func TestMCPHomeAliasesAndReplacement(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Skip(err)
	}
	cfg := DefaultConfig()
	cfg.MCPMaxConcurrent, cfg.MCPMaxConcurrentPerAccount = 2, 1
	r := mcpTurnRegistry{live: map[*mcpTurn]bool{}, waiting: map[string]*mcpWaiter{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &mcpTurn{home: dir, authID: "a", scope: "a", ctx: ctx, cancel: cancel, done: make(chan struct{})}
	if err := r.start(a, cfg); err != nil {
		t.Fatal(err)
	}
	defer r.finish(a)
	if err := r.park(a, &mcpInvocation{calls: []toolcall.Call{{ID: "id"}}}, ""); err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{"", alias, dir} {
		if err := r.start(&mcpTurn{home: home, authID: "another-file"}, cfg); mcpErrorStatus(err) != 503 {
			t.Fatalf("alias escaped limit: %v", err)
		}
	}
	b := &mcpTurn{home: t.TempDir(), scope: "b", ctx: context.Background()}
	if err := r.start(b, cfg); err != nil {
		t.Fatal(err)
	}
	defer r.finish(b)
	if err := r.replace("id", b); mcpErrorStatus(err) != 409 {
		t.Fatalf("cross-account replacement: %v", err)
	}
	go func() {
		<-a.ctx.Done()
		r.finish(a)
		close(a.done)
	}()
	replacement := &mcpTurn{scope: a.scope, home: a.home}
	if err := r.replace("id", replacement); err != nil {
		t.Fatal(err)
	}
	defer r.finish(replacement)
	r.finish(b)
	if err := r.start(&mcpTurn{home: alias}, cfg); mcpErrorStatus(err) != 503 {
		t.Fatalf("lost account slot after replay: %v", err)
	}
	r.finish(replacement)
	next := &mcpTurn{home: alias}
	if err := r.start(next, cfg); err != nil {
		t.Fatal(err)
	}
	r.finish(next)
}

func TestMCPFailedPreflightReleasesSlot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MCPMaxConcurrent = 1
	cfg.MaxPromptBytes, cfg.MaxPromptAction = 10, PromptActionError
	req := fallbackRequest(t, []json.RawMessage{fallbackTool("lookup", "description")}, "auto")
	for range 2 {
		if _, err := executeNonStreamACP(req, cfg, agyOptions{HasTools: true}); mcpErrorStatus(err) != 413 {
			t.Fatalf("unexpected preflight error: %v", err)
		}
	}
}

func TestMCPConcurrentAccountIsolation(t *testing.T) {
	cfg, _ := setupMCPAndPromptAgents(t)
	cfg.MCPMaxConcurrent, cfg.MCPMaxConcurrentPerAccount = 2, 1
	cfg.RequestTimeout = "15s"
	opts := agyOptions{HasTools: true}
	req := fallbackRequest(t, []json.RawMessage{fallbackTool("lookup", "private_schema_marker")}, "auto")
	type account struct {
		cfg Config
		req Request
		id  string
	}
	a, b := &account{cfg: cfg, req: req}, &account{cfg: cfg, req: req}
	a.req.AuthID, b.req.AuthID = "a", "b"
	a.cfg.AccountHome, b.cfg.AccountHome = t.TempDir(), t.TempDir()
	done := make(chan error, 2)
	for _, owner := range []*account{a, b} {
		go func() {
			result, err := executeNonStreamACP(owner.req, owner.cfg, opts)
			if err == nil {
				if len(result.toolCalls) != 1 {
					err = fmt.Errorf("expected one tool call for %s", owner.req.AuthID)
				} else {
					owner.id = result.toolCalls[0].ID
				}
			}
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	resume := func(owner *account, id string) (agyResult, error) {
		request := owner.req
		request.Payload = []byte(fmt.Sprintf(`{"input":[{"type":"function_call_output","call_id":%q,"output":%q}]}`, id, owner.req.AuthID))
		return executeNonStreamACP(request, owner.cfg, opts)
	}
	if _, err := resume(a, b.id); mcpErrorStatus(err) != http.StatusConflict {
		t.Fatalf("A answered B's tool: %v", err)
	}
	w, err := mcpTurns.peek(a.id, mcpScope(a.req, a.cfg, opts))
	if err != nil {
		t.Fatal(err)
	}
	// Removing one HOME while the other client resumes must leave its slot intact.
	mcpTurns.cancelExcept(map[string]bool{b.cfg.AccountHome: true})
	second, err := resume(b, b.id)
	if err != nil || len(second.toolCalls) != 1 {
		t.Fatalf("B did not receive its next tool: %v", err)
	}
	select {
	case <-w.turn.done:
	case <-time.After(7 * time.Second):
		t.Fatal("A did not stop")
	}
	if busy := MCPBusyHomes(1); len(busy) != 1 || !busy[SessionHome(b.cfg.AccountHome)] {
		t.Fatalf("unexpected busy accounts: %v", busy)
	}
	last, err := resume(b, second.toolCalls[0].ID)
	if err != nil || last.Response != "b" || len(MCPBusyHomes(1)) != 0 {
		t.Fatalf("B did not finish independently: %q, %v", last.Response, err)
	}
}
