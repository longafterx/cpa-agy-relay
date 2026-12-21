package agy

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/mcpgate"
	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

var relayBinary []byte

const MCPCallPrefix = "call_agyrelay_"

func mcpSecret(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

type mcpInvocation struct {
	calls   []toolcall.Call
	wrapped bool
	answer  chan []map[string]any
	step    int
	written atomic.Pointer[time.Time]
}

type mcpBridge struct {
	ctx        context.Context
	abort      context.CancelFunc
	catalog    mcpCatalog
	listener   net.Listener
	dir, token string
	listed     chan struct{}
	listOnce   sync.Once
	active     atomic.Bool
	calls      chan *mcpInvocation
	gateMu     sync.Mutex
	gate       mcpgate.Hook
	approved   mcpgate.Tool
	denied     atomic.Int64
	pages      mcpPages
}

func newMCPBridge(ctx context.Context, abort context.CancelFunc, catalog mcpCatalog, pages *mcpPages) (*mcpBridge, error) {
	dir, err := guardedWorkdir(true)
	if err != nil {
		return nil, err
	}
	err = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(mcpInstructions), 0600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	b := &mcpBridge{
		ctx: ctx, abort: abort, catalog: catalog, listener: l, dir: dir,
		token: mcpSecret(32), listed: make(chan struct{}), calls: make(chan *mcpInvocation),
	}
	if pages != nil {
		// Transfer the prebuilt data before publishing the bridge. Every
		// attempt owns its own lock and counters, including empty bridges.
		b.pages.entries, b.pages.bytes, b.pages.sources = pages.entries, pages.bytes, pages.sources
		pages.entries, pages.bytes, pages.sources = nil, 0, nil
	}
	go b.serve()
	return b, nil
}

func (b *mcpBridge) configure(cmd *exec.Cmd) {
	cmd.Dir = b.dir
	cmd.Args = append(cmd.Args, "--ide-mcp-port", fmt.Sprint(b.listener.Addr().(*net.TCPAddr).Port))
	if len(b.catalog.tools) > 0 {
		cmd.Args = append(cmd.Args, "--log-file", b.startupLog())
	}
	cmd.Env = append(cmd.Environ(), "PATH="+b.dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CPA_AGY_RELAY_MCP_ADDR="+b.listener.Addr().String(), "CPA_AGY_RELAY_MCP_TOKEN="+b.token)
}

func (b *mcpBridge) startupLog() string {
	return filepath.Join(b.dir, ".agents", "acp.log")
}

// AGY can advertise cached models and accept set_model after a failed poll,
// yet omit all ide-tools from generation. Inspect only this process's startup
// diagnostics before the first prompt. Never read the shared account log.
var failedModelPoll = regexp.MustCompile(`(?m)^(?:[EW][0-9]{4} [^\n]*\.go:[0-9]+\] )?Failed to poll FetchAvailableModels:`)

func (b *mcpBridge) modelPollFailed(stderr string) bool {
	if len(b.catalog.tools) == 0 {
		return false
	}
	if failedModelPoll.MatchString(stderr) {
		return true
	}
	f, err := os.Open(b.startupLog())
	if err != nil {
		return false
	}
	defer f.Close()
	data, _ := io.ReadAll(io.LimitReader(f, 1<<20))
	return failedModelPoll.Match(data)
}

func (b *mcpBridge) serve() {
	stop := context.AfterFunc(b.ctx, func() { _ = b.listener.Close() })
	defer stop()
	for {
		conn, err := b.listener.Accept()
		if err != nil {
			return
		}
		go b.serveConn(conn)
	}
}

var ideToolTitle = regexp.MustCompile(`^(?:mcp\(ide-tools/([A-Za-z0-9_-]+)\)|(?:mcp )?"?ide-tools/([A-Za-z0-9_-]+)"?|mcp_ide-tools_([A-Za-z0-9_-]+))\??$`)

// The CLI can run the same pre-tool hook twice. Keep only the current step
// and require a matching ACP approval before using it as accounting evidence.
func (b *mcpBridge) observeGate(raw json.RawMessage) {
	var g mcpgate.Hook
	if !b.active.Load() || json.Unmarshal(raw, &g) != nil || !g.Valid() {
		return
	}
	b.gateMu.Lock()
	defer b.gateMu.Unlock()
	if b.gate == g {
		return
	}
	b.gate = g
	if !strings.HasPrefix(g.ToolCall.Name, mcpgate.Prefix) {
		b.denied.Add(1)
	}
}

func (b *mcpBridge) approvedStep(name string) int {
	b.gateMu.Lock()
	defer b.gateMu.Unlock()
	g, approved := b.gate, b.approved
	b.gate = mcpgate.Hook{}
	b.approved = mcpgate.Tool{}
	if approved == g.ToolCall && g.ToolCall.Name == mcpgate.Prefix+name {
		return g.Step
	}
	return 0
}

func (b *mcpBridge) approve(id string, titles ...string) bool {
	if !b.active.Load() {
		return false
	}
	b.gateMu.Lock()
	defer b.gateMu.Unlock()
	b.approved = mcpgate.Tool{}
	for _, title := range titles {
		match := ideToolTitle.FindStringSubmatch(strings.TrimSpace(title))
		if match == nil {
			continue
		}
		for _, name := range match[1:] {
			if b.catalog.exposed(name) || (name != "" && name == b.catalog.reader) {
				if id != "" && len(id) <= mcpgate.MaxIDBytes {
					b.approved = mcpgate.Tool{ID: id, Name: mcpgate.Prefix + name}
				}
				return true
			}
		}
	}
	return false
}

func (b *mcpBridge) serveConn(conn net.Conn) {
	ctx, cancel := context.WithCancel(b.ctx)
	defer cancel()
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	r := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := r.ReadSlice('\n')
	if err != nil || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(string(line))), []byte(b.token)) != 1 {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 8192), 16<<20)
	var writeMu sync.Mutex
	reply := func(id json.RawMessage, result any, code int, description string) bool {
		v := map[string]any{"jsonrpc": "2.0", "id": id}
		if code != 0 {
			v["error"] = map[string]any{"code": code, "message": description}
		} else {
			v["result"] = result
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if err := json.NewEncoder(conn).Encode(v); err != nil {
			cancel()
			return false
		}
		return true
	}
	// Keep the reader responsive to cancellation while a tools/call is parked.
	var pendingMu sync.Mutex
	pending := map[string]context.CancelFunc{}
	for scan.Scan() {
		var msg acpMessage
		if json.Unmarshal(scan.Bytes(), &msg) != nil {
			reply(nil, nil, -32700, "invalid JSON")
			continue
		}
		if len(msg.ID) == 0 {
			if msg.Method == "notifications/cancelled" {
				var p struct{ RequestID json.RawMessage }
				_ = json.Unmarshal(msg.Params, &p)
				pendingMu.Lock()
				fn := pending[string(p.RequestID)]
				pendingMu.Unlock()
				if fn != nil {
					fn()
				}
			}
			continue
		}
		switch msg.Method {
		case mcpgate.Method:
			b.observeGate(msg.Params)
			reply(msg.ID, struct{}{}, 0, "")
			return
		case "initialize":
			var p struct{ ProtocolVersion string }
			_ = json.Unmarshal(msg.Params, &p)
			v := p.ProtocolVersion
			if v == "" {
				v = "2025-11-25"
			}
			reply(msg.ID, map[string]any{
				"protocolVersion": v,
				"serverInfo":      map[string]string{"name": PluginID, "version": Version},
				"capabilities":    map[string]any{"tools": struct{}{}},
			}, 0, "")
		case "ping":
			reply(msg.ID, struct{}{}, 0, "")
		case "tools/list":
			if reply(msg.ID, map[string]any{"tools": b.catalog.listedTools()}, 0, "") {
				b.listOnce.Do(func() { close(b.listed) })
			}
		case "tools/call":
			var p struct {
				Name      string
				Arguments json.RawMessage
			}
			if json.Unmarshal(msg.Params, &p) != nil || !b.active.Load() {
				reply(msg.ID, nil, -32602, "tool unavailable for this prompt")
				continue
			}
			if p.Name != "" && p.Name == b.catalog.reader {
				b.approvedStep(p.Name)
				text, err := b.pages.read(p.Arguments)
				if err != nil {
					text = err.Error()
				}
				reply(msg.ID, map[string]any{"isError": err != nil, "content": []map[string]string{{"type": "text", "text": text}}}, 0, "")
				continue
			}
			calls, err := b.catalog.expand(p.Name, p.Arguments)
			if err != nil {
				reply(msg.ID, nil, -32602, err.Error())
				continue
			}
			id := string(msg.ID)
			callCtx, stopCall := context.WithCancel(ctx)
			pendingMu.Lock()
			if pending[id] != nil || len(pending) >= 16 {
				pendingMu.Unlock()
				stopCall()
				reply(msg.ID, nil, -32600, "duplicate or excessive pending tool calls")
				continue
			}
			pending[id] = stopCall
			pendingMu.Unlock()
			step := b.approvedStep(p.Name)
			go func() {
				defer func() {
					pendingMu.Lock()
					delete(pending, id)
					pendingMu.Unlock()
					stopCall()
				}()
				call := &mcpInvocation{
					calls: calls, wrapped: p.Name == b.catalog.wrapper,
					answer: make(chan []map[string]any, 1), step: step,
				}
				select {
				case b.calls <- call:
				case <-callCtx.Done():
					return
				}
				select {
				case result := <-call.answer:
					if reply(msg.ID, map[string]any{"content": result}, 0, "") {
						at := time.Now()
						call.written.Store(&at)
					} else {
						b.abort()
					}
				case <-callCtx.Done():
					b.abort()
					reply(msg.ID, nil, -32800, "tool call cancelled")
				}
			}()
		default:
			reply(msg.ID, nil, -32601, "method not supported")
		}
	}
}
