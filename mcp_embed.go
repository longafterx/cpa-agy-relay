//go:build mcp_embed

package main

import _ "embed"

//go:embed bin/mcp-relay
var compiledRelay []byte

func init() { relayBinary = compiledRelay }
