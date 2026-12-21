package agy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/process"
)

const (
	acpInitTimeout     = 30 * time.Second
	acpStderrTailBytes = 4096
)

type acpStart struct {
	home   string
	done   chan struct{}
	client *acpClient
	err    error
}

// ACP sessions for an account share a resident agy process when their settings match.
var acpPool = struct {
	sync.Mutex
	generation uint64
	retired    bool
	clients    map[string]*acpClient
	starting   map[string]*acpStart
	temps      map[*acpClient]struct{}
}{clients: map[string]*acpClient{}, starting: map[string]*acpStart{}, temps: map[*acpClient]struct{}{}}

func untrackTempACP(c *acpClient) {
	if c == nil {
		return
	}
	acpPool.Lock()
	delete(acpPool.temps, c)
	acpPool.Unlock()
}

var acpQuiesceState = struct {
	sync.Mutex
	draining bool
	inFlight int64
}{}

func beginACPWork() error {
	acpQuiesceState.Lock()
	defer acpQuiesceState.Unlock()
	if acpQuiesceState.draining {
		return newRetryableError("plugin_quiescing", "cpa-agy-relay plugin is shutting down", http.StatusServiceUnavailable)
	}
	acpQuiesceState.inFlight++
	return nil
}

func endACPWork() {
	acpQuiesceState.Lock()
	if acpQuiesceState.inFlight > 0 {
		acpQuiesceState.inFlight--
	}
	acpQuiesceState.Unlock()
}

func resetACPQuiesceForTest() {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = false
	acpQuiesceState.inFlight = 0
	acpQuiesceState.Unlock()
	acpPool.Lock()
	acpPool.retired = false
	acpPool.temps = map[*acpClient]struct{}{}
	acpPool.Unlock()
}

func acpPoolKey(cfg Config) string {
	return strings.Join(append([]string{ResolveBinaryPath(cfg.BinaryPath), cfg.AccountHome, cfg.Workdir}, acpArgs(cfg)...), "\x00")
}

// acquireACP returns the live resident client for cfg's account, starting one when needed.
func acquireACP(ctx context.Context, cfg Config) (*acpClient, error) {
	key := acpPoolKey(cfg)
	acpPool.Lock()
	if acpPool.retired {
		acpPool.Unlock()
		return nil, newRetryableError("plugin_quiescing", "cpa-agy-relay plugin is shutting down", http.StatusServiceUnavailable)
	}
	if c := acpPool.clients[key]; c != nil && c.alive() {
		acpPool.Unlock()
		return c, nil
	}
	if pending := acpPool.starting[key]; pending != nil {
		acpPool.Unlock()
		select {
		case <-pending.done:
			return pending.client, pending.err
		case <-ctx.Done():
			return nil, classifyAgyError(ctx.Err(), "")
		}
	}
	gen := acpPool.generation
	pending := &acpStart{home: cfg.AccountHome, done: make(chan struct{})}
	acpPool.starting[key] = pending
	acpPool.Unlock()

	client, err := startACP(ctx, cfg, key, nil)

	acpPool.Lock()
	delete(acpPool.temps, client)
	stillValid := !acpPool.retired && acpPool.generation == gen && acpPool.starting[key] == pending
	if acpPool.starting[key] == pending {
		delete(acpPool.starting, key)
	}
	if err == nil && !stillValid {
		err = newRetryableError("agy_acp_invalidated", "agy acp pool was invalidated during startup", http.StatusServiceUnavailable)
		if client != nil {
			go client.shutdown(err)
			client = nil
		}
	}
	if err == nil && stillValid {
		acpPool.clients[key] = client
	}
	pending.client, pending.err = client, err
	acpPool.Unlock()
	close(pending.done)
	return pending.client, pending.err
}

// retireACPExcept closes the residents of homes outside keep once their turns finish.
func retireACPExcept(keep map[string]bool) {
	mcpTurns.cancelExcept(keep)
	acpConvs.Lock()
	for ref := range acpConvs.native {
		if !keep[ref.home] {
			delete(acpConvs.native, ref)
		}
	}
	acpConvs.Unlock()
	var retired []*acpClient
	acpPool.Lock()
	for key, pending := range acpPool.starting {
		if !keep[pending.home] {
			delete(acpPool.starting, key)
		}
	}
	for key, c := range acpPool.clients {
		if !keep[c.home] {
			delete(acpPool.clients, key)
			retired = append(retired, c)
		}
	}
	acpPool.Unlock()
	for _, c := range retired {
		retireACP(c, errors.New("agy acp account disabled"))
	}
}

// AGY can cache a failed first catalog fetch for the lifetime of the process.
// Replace only a cold resident, leaving healthy sessions and other turns alone.
func retireColdACP(c *acpClient) {
	c.mu.Lock()
	cold := c.models.Fetched.IsZero()
	c.mu.Unlock()
	if !cold {
		return
	}
	acpPool.Lock()
	defer acpPool.Unlock()
	if acpPool.clients[c.key] == c {
		delete(acpPool.clients, c.key)
		retireACP(c, modelDiscoveryError())
	}
}

func retireACP(c *acpClient, reason error) {
	safeGo("retireACP", func() {
		for c.busy.Load() > 0 {
			time.Sleep(time.Second)
		}
		c.shutdown(reason)
	})
}

// livePooledACP returns the running resident for cfg's account, or nil when there is none.
func livePooledACP(cfg Config) *acpClient {
	acpPool.Lock()
	defer acpPool.Unlock()
	if acpPool.retired {
		return nil
	}
	if c := acpPool.clients[acpPoolKey(cfg)]; c != nil && c.alive() {
		return c
	}
	return nil
}

// detachACPGeneration increments the pool generation and returns residents from the
// previous generation so config reloads never kill residents created for the new config.
func detachACPGeneration() []*acpClient {
	mcpTurns.cancelExcept(nil)
	acpPool.Lock()
	acpPool.generation++
	clients := acpPool.clients
	acpPool.clients = map[string]*acpClient{}
	acpPool.starting = map[string]*acpStart{}
	acpPool.Unlock()
	dropAllConvs()
	out := make([]*acpClient, 0, len(clients))
	for _, c := range clients {
		out = append(out, c)
	}
	return out
}

func closeDetachedACP(clients []*acpClient) {
	for _, c := range clients {
		c.shutdown(errors.New("agy acp pool closed"))
	}
}

func closeAllACP() {
	closeDetachedACP(detachACPGeneration())
}

func retireAllACP() {
	mcpTurns.cancelExcept(nil)
	acpQuiesceState.Lock()
	acpQuiesceState.draining = true
	acpQuiesceState.Unlock()

	acpPool.Lock()
	acpPool.retired = true
	acpPool.generation++
	clients := acpPool.clients
	temps := acpPool.temps
	acpPool.clients = map[string]*acpClient{}
	acpPool.starting = map[string]*acpStart{}
	acpPool.temps = map[*acpClient]struct{}{}
	acpPool.Unlock()
	dropAllConvs()
	for _, c := range clients {
		c.shutdown(errors.New("agy acp pool retired"))
	}
	for c := range temps {
		c.shutdown(errors.New("agy acp pool retired"))
	}
}

func startACP(parent context.Context, cfg Config, key string, bridge *mcpBridge) (*acpClient, error) {
	if err := parent.Err(); err != nil {
		return nil, classifyAgyError(err, "")
	}
	if err := ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return nil, NewError("invalid_binary", err.Error(), http.StatusBadRequest)
	}
	binPath := ResolveBinaryPath(cfg.BinaryPath)
	cmd := exec.Command(binPath, append(acpArgs(cfg), "--include-default-customizations=false")...)
	var guardDir string
	if bridge == nil {
		var err error
		guardDir, err = guardedWorkdir(false)
		if err != nil {
			return nil, fmt.Errorf("install ACP tool guard: %w", err)
		}
		cmd.Dir = guardDir
		defer func() {
			if cmd.Process == nil {
				_ = os.RemoveAll(guardDir)
			}
		}()
	}
	applyAccountEnv(cmd, cfg)
	if bridge != nil {
		bridge.configure(cmd)
	} else if runtime.GOOS == "windows" {
		cmd.Env = append(cmd.Environ(), "PATH="+guardDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	process.ConfigureGroup(cmd)
	// The resident process outlives any request context; Cancel is only valid with CommandContext,
	// and shutdown kills the process group itself.
	cmd.Cancel = nil
	stderr := &tailBuffer{max: acpStderrTailBytes}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, classifyAgyError(err, "")
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, classifyAgyError(err, "")
	}
	if err := cmd.Start(); err != nil {
		return nil, classifyAgyError(err, stderr.String())
	}
	c := &acpClient{
		mcp:      bridge,
		guardDir: guardDir,
		key:      key,
		home:     cfg.AccountHome,
		cmd:      cmd,
		in:       in,
		writeCh:  make(chan acpWriteReq, 16),
		pending:  map[int64]chan acpReply{},
		sessions: map[string]*acpSink{},
		seeding:  map[string]bool{},

		dead:   make(chan struct{}),
		stderr: stderr,
	}
	go c.writeLoop()
	go c.readLoop(out)

	acpPool.Lock()
	if acpPool.retired {
		acpPool.Unlock()
		err := newRetryableError("plugin_quiescing", "cpa-agy-relay plugin is shutting down", http.StatusServiceUnavailable)
		c.shutdown(err)
		return nil, err
	}
	// Track both temporary discovery processes and in-flight pool startups so shutdown stops them immediately.
	acpPool.temps[c] = struct{}{}
	acpPool.Unlock()

	ctx, cancel := context.WithTimeout(parent, acpInitTimeout)
	defer cancel()
	hello, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": PluginID, "version": Version},
	})
	if err != nil {
		untrackTempACP(c)
		c.shutdown(err)
		return nil, c.modelSetupError(err)
	}
	var handshake struct {
		AgentInfo    struct{ Version string } `json:"agentInfo"`
		Capabilities struct {
			Load   bool                  `json:"loadSession"`
			Prompt acpPromptCapabilities `json:"promptCapabilities"`
			Meta   struct {
				Antigravity struct {
					TurnUsage bool `json:"turnUsage"`
				} `json:"antigravity"`
			} `json:"_meta"`
			Sessions struct {
				Resume *struct{} `json:"resume"`
			} `json:"sessionCapabilities"`
		} `json:"agentCapabilities"`
	}
	if json.Unmarshal(hello, &handshake) == nil {
		c.agentVersion = handshake.AgentInfo.Version
		c.promptCaps = handshake.Capabilities.Prompt
		c.supportsTurnUsage = handshake.Capabilities.Meta.Antigravity.TurnUsage
		switch {
		case handshake.Capabilities.Sessions.Resume != nil:
			c.resumeMethod = "session/resume"
		case handshake.Capabilities.Load:
			c.resumeMethod = "session/load"
		}
	}
	return c, nil
}

func Drain(limit time.Duration) {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = true
	acpQuiesceState.Unlock()

	safeGo("drainACP", func() {
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			acpQuiesceState.Lock()
			inFlight := acpQuiesceState.inFlight
			acpQuiesceState.Unlock()
			if inFlight <= 0 {
				break
			}
			time.Sleep(time.Second)
		}
		retireAllACP()
	})
}
