//go:build mcp_embed

package agy

import _ "embed"

//go:embed bin/mcp-relay
var compiledRelay []byte

func init() { relayBinary = compiledRelay }
