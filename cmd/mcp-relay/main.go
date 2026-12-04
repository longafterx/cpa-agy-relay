// mcp-relay is installed as nc in the private PATH of one agy process.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "gate" {
		var hook struct{ ToolCall struct{ Name string } }
		decision := "deny"
		if json.NewDecoder(io.LimitReader(os.Stdin, 16<<20)).Decode(&hook) == nil &&
			strings.HasPrefix(hook.ToolCall.Name, "mcp_ide-tools_") {
			decision = "allow"
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"decision": decision})
		return
	}
	address := os.Getenv("CPA_AGY_RELAY_MCP_ADDR")
	key := os.Getenv("CPA_AGY_RELAY_MCP_TOKEN")
	if key == "" || !strings.HasPrefix(address, "127.0.0.1:") {
		os.Exit(1)
	}
	conn, err := net.DialTimeout("tcp4", address, 5*time.Second)
	if err != nil {
		os.Exit(1)
	}
	defer conn.Close()
	if _, err := fmt.Fprintln(conn, key); err != nil {
		os.Exit(1)
	}
	go func() {
		_, _ = io.Copy(conn, os.Stdin)
		_ = conn.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.Copy(os.Stdout, conn)
}
