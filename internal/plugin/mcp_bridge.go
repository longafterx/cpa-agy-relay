package plugin

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

var relayBinary []byte // embedded by make build
const mcpCallPrefix = "call_agyrelay_"

func mcpSecret(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

type mcpInvocation struct {
	call   toolcall.Call
	answer chan []map[string]any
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
}

func newMCPBridge(ctx context.Context, abort context.CancelFunc, catalog mcpCatalog) (*mcpBridge, error) {
	if len(relayBinary) == 0 {
		return nil, errors.New("MCP relay is missing; build with make build")
	}
	dir, err := os.MkdirTemp("", "cpa-agy-relay-mcp-*")
	if err != nil {
		return nil, err
	}
	name := "nc"
	if runtime.GOOS == "windows" {
		name = "nc.exe"
	}
	exe := filepath.Join(dir, name)
	err = os.WriteFile(exe, relayBinary, 0700)
	if err == nil {
		err = os.Mkdir(filepath.Join(dir, ".agents"), 0700)
	}
	if err == nil {
		// The hook inherits our private PATH. No user-controlled paths or arguments enter the shell.
		data := []byte(`{"relay-client-tools":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"nc gate","timeout":10}]}]}}`)
		err = os.WriteFile(filepath.Join(dir, ".agents", "hooks.json"), data, 0600)
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(mcpInstructions), 0600)
	}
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
	go b.serve()
	return b, nil
}

func (b *mcpBridge) configure(cmd *exec.Cmd) {
	cmd.Dir = b.dir
	cmd.Args = append(cmd.Args, "--ide-mcp-port", fmt.Sprint(b.listener.Addr().(*net.TCPAddr).Port), "--include-default-customizations=false")
	cmd.Env = append(cmd.Environ(), "PATH="+b.dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CPA_AGY_RELAY_MCP_ADDR="+b.listener.Addr().String(), "CPA_AGY_RELAY_MCP_TOKEN="+b.token)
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

func (b *mcpBridge) permits(raw json.RawMessage) bool {
	if !b.active.Load() {
		return false
	}
	var p struct {
		ToolCall struct{ Title, Name, ToolName string }
	}
	if json.Unmarshal(raw, &p) != nil {
		return false
	}
	for _, title := range []string{p.ToolCall.Title, p.ToolCall.Name, p.ToolCall.ToolName} {
		match := ideToolTitle.FindStringSubmatch(strings.TrimSpace(title))
		if match == nil {
			continue
		}
		for _, name := range match[1:] {
			if _, ok := b.catalog.names[name]; ok {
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
	reply := func(id json.RawMessage, result any, code int, description string) {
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
		}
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
		case "initialize":
			var p struct{ ProtocolVersion string }
			_ = json.Unmarshal(msg.Params, &p)
			v := p.ProtocolVersion
			if v == "" {
				v = "2025-11-25"
			}
			reply(msg.ID, map[string]any{
				"protocolVersion": v,
				"serverInfo":      map[string]string{"name": pluginID, "version": pluginVersion},
				"capabilities":    map[string]any{"tools": struct{}{}},
			}, 0, "")
		case "ping":
			reply(msg.ID, struct{}{}, 0, "")
		case "tools/list":
			reply(msg.ID, map[string]any{"tools": b.catalog.tools}, 0, "")
			b.listOnce.Do(func() { close(b.listed) })
		case "tools/call":
			var p struct {
				Name      string
				Arguments json.RawMessage
			}
			if json.Unmarshal(msg.Params, &p) != nil || !b.active.Load() {
				reply(msg.ID, nil, -32602, "tool unavailable for this prompt")
				continue
			}
			name, ok := b.catalog.names[p.Name]
			if !ok {
				reply(msg.ID, nil, -32602, "unknown client tool")
				continue
			}
			if len(p.Arguments) == 0 {
				p.Arguments = json.RawMessage("{}")
			}
			if p.Arguments[0] != '{' {
				reply(msg.ID, nil, -32602, "tool arguments must be an object")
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
			go func() {
				defer func() {
					pendingMu.Lock()
					delete(pending, id)
					pendingMu.Unlock()
					stopCall()
				}()
				call := &mcpInvocation{
					call: toolcall.Call{
						ID: mcpCallPrefix + mcpSecret(16), Type: "function",
						Function: toolcall.Function{Name: name, Arguments: string(p.Arguments)},
					},
					answer: make(chan []map[string]any, 1),
				}
				select {
				case b.calls <- call:
				case <-callCtx.Done():
					return
				}
				select {
				case result := <-call.answer:
					reply(msg.ID, map[string]any{"content": result}, 0, "")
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
