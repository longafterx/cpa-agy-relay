//go:build seed_mcp_embed

package main

import _ "embed"

//go:embed bin/seed-mcp-relay
var compiledRelay []byte

func init() { seedRelay = compiledRelay }
