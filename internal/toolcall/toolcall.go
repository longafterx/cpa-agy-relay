// Package toolcall extracts OpenAI-compatible tool calls from agy responses.
package toolcall

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// Call is a tool invocation in Chat Completions format.
type Call struct {
	Index    int      `json:"index,omitempty"`
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

// Function carries the client-facing name and JSON-encoded arguments.
type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type toolCallCandidate struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// DeclaredNames lists the function names advertised in a Chat Completions request.
func DeclaredNames(payload []byte) []string {
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil
	}
	return NamesFromSpecs(req.Tools)
}

// NamesFromSpecs extracts the advertised function names from tools[].
func NamesFromSpecs(tools []json.RawMessage) []string {
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &tool); err == nil && strings.TrimSpace(tool.Function.Name) != "" {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

// jsonValueEnd returns the index just past the JSON object or array that starts
// at start, honouring strings and escapes. Tool arguments often embed markdown
// fences or braces, so the first "```" after the opening fence is not a safe
// terminator.
func jsonValueEnd(s string, start int) int {
	if start < 0 || start >= len(s) {
		return -1
	}
	var open, close byte
	switch s[start] {
	case '{':
		open, close = '{', '}'
	case '[':
		open, close = '[', ']'
	default:
		return -1
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// payloadAfterFence returns the JSON payload that starts inside the fence whose
// body begins at start. A fence that closes before any JSON container means the
// block has no payload ("```json null```" followed by prose), so the search stops
// there instead of picking up whatever follows.
func payloadAfterFence(text string, start int) string {
	body := text[start:]
	brace := strings.IndexAny(body, "[{")
	fence := strings.Index(body, "```")
	if fence >= 0 && (brace < 0 || fence < brace) {
		return ""
	}
	if brace >= 0 {
		if end := jsonValueEnd(body, brace); end > 0 {
			return strings.TrimSpace(body[brace:end])
		}
	}
	return ""
}

// fencedToolCallPayloads returns fenced candidates in priority order: a leading
// ```json fence first, then a ```tool_calls block. A ```tool_calls marker inside
// a string argument of the leading payload would otherwise become the start
// point, while a leading example block followed by a genuine tool_calls fence
// still gets its call recovered by the second candidate.
func fencedToolCallPayloads(text string) []string {
	var out []string
	add := func(payload string) {
		payload = strings.TrimSpace(payload)
		if payload == "" {
			return
		}
		for _, existing := range out {
			if existing == payload {
				return
			}
		}
		out = append(out, payload)
	}
	if strings.HasPrefix(text, "```json") {
		add(payloadAfterFence(text, len("```json")))
	}
	if idx := strings.Index(text, "```tool_calls"); idx >= 0 {
		add(payloadAfterFence(text, idx+len("```tool_calls")))
	}
	return out
}

// CompactJSON removes insignificant whitespace from valid JSON so multi-line
// tool arguments cannot split single-line SSE frames on translated routes.
func CompactJSON(s string) string {
	var out bytes.Buffer
	if json.Compact(&out, []byte(s)) == nil && out.Len() > 0 {
		return out.String()
	}
	return s
}

// NormalizeArguments renders tool arguments as the single-line JSON text clients expect. Some
// models double-encode them as a JSON string ({"command":"ls"} quoted) or pretty-print newlines,
// which breaks translated SSE frames when embedded raw.
func NormalizeArguments(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	if strings.HasPrefix(trimmed, "\"") {
		var inner string
		if err := json.Unmarshal(raw, &inner); err == nil {
			unquoted := strings.TrimSpace(inner)
			if unquoted == "" || unquoted == "null" {
				return "{}"
			}
			if json.Valid([]byte(unquoted)) {
				return CompactJSON(unquoted)
			}
		}
	}
	if json.Valid([]byte(trimmed)) {
		return CompactJSON(trimmed)
	}
	return trimmed
}

func hasNamedToolCandidate(candidates []toolCallCandidate) bool {
	for _, c := range candidates {
		if strings.TrimSpace(c.Name) != "" {
			return true
		}
	}
	return false
}

// toolNameAliases maps the human names models reach for onto the tool names
// clients advertise. Keep this list explicit: guessing from substrings silently
// rewrites calls the model meant as something else.
var toolNameAliases = map[string]string{
	"agent":     "subagent",
	"task":      "subagent",
	"subagent":  "subagent",
	"delegate":  "subagent",
	"command":   "bash",
	"shell":     "bash",
	"terminal":  "bash",
	"readfile":  "read",
	"writefile": "write",
}

func lastToolNameSegment(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(trimmed[strings.LastIndexAny(trimmed, ":/.")+1:])
}

// resolveToolName snaps a model-emitted name onto one of the advertised tools.
// Clients drop calls whose name they cannot resolve, so an unmatched "Agent" for
// an advertised "subagent" silently loses the turn. Matching is deliberately
// strict: exact, then case-insensitive, then an explicit alias, then an equal
// trailing namespace segment ("tools:subagent" -> "subagent").
func resolveToolName(name string, declared []string) string {
	if len(declared) == 0 {
		return name
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return trimmed
	}
	for _, candidate := range declared {
		if candidate == trimmed {
			return candidate
		}
	}
	lowered := strings.ToLower(trimmed)
	for _, candidate := range declared {
		if strings.ToLower(candidate) == lowered {
			return candidate
		}
	}
	if alias, ok := toolNameAliases[lowered]; ok {
		for _, candidate := range declared {
			if strings.ToLower(candidate) == alias {
				return candidate
			}
		}
	}
	segment := lastToolNameSegment(trimmed)
	if segment != "" {
		matched := ""
		for _, candidate := range declared {
			if lastToolNameSegment(candidate) == segment {
				if matched != "" {
					matched = "" // ambiguous, do not guess
					break
				}
				matched = candidate
			}
		}
		if matched != "" {
			return matched
		}
	}
	return trimmed
}

// Parse extracts calls and matches their names to the tools declared by the client.
// When allowBare is true, Parse also accepts a JSON call outside a Markdown fence.
func Parse(response string, declared []string, allowBare bool) ([]Call, bool) {
	trimmed := strings.TrimSpace(response)

	// Candidates are tried in order. A bare payload leads when tools were declared
	// and the response opens with a JSON container: its arguments may contain a
	// fence marker ("echo ```json"), which would otherwise be mistaken for the
	// payload terminator. The fenced form stays as fallback so a fenced block after
	// prose is still recovered.
	var blocks []string
	if allowBare && (strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{")) {
		if end := jsonValueEnd(trimmed, 0); end > 0 {
			blocks = append(blocks, strings.TrimSpace(trimmed[:end]))
		} else {
			blocks = append(blocks, trimmed)
		}
	}
	blocks = append(blocks, fencedToolCallPayloads(trimmed)...)

	var candidates []toolCallCandidate
	for _, block := range blocks {
		if block == "" {
			continue
		}
		var arr []toolCallCandidate
		if err := json.Unmarshal([]byte(block), &arr); err == nil && hasNamedToolCandidate(arr) {
			candidates = arr
			break
		}
		var single toolCallCandidate
		if errSingle := json.Unmarshal([]byte(block), &single); errSingle == nil && strings.TrimSpace(single.Name) != "" {
			candidates = []toolCallCandidate{single}
			break
		}
	}

	if len(candidates) == 0 {
		return nil, false
	}

	var calls []Call
	for i, c := range candidates {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		args := NormalizeArguments(c.Arguments)
		calls = append(calls, Call{
			Index: i,
			ID:    fmt.Sprintf("call_%s_%d", newCallID(), i),
			Type:  "function",
			Function: Function{
				Name:      resolveToolName(c.Name, declared),
				Arguments: args,
			},
		})
	}

	if len(calls) == 0 {
		return nil, false
	}
	return calls, true
}

func newCallID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

// PrefixState classifies a partial response while the model is still streaming.
type PrefixState int

const (
	PrefixPending PrefixState = iota
	PrefixMatch
	PrefixNone
)

var toolCallMarkers = []string{"```tool_calls", "```json", "[", "{"}

// ClassifyPrefix reports whether streamed text starts a tool-call block, cannot start one,
// or is still too short to tell (e.g. a lone "`").
func ClassifyPrefix(text string) PrefixState {
	trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
	if trimmed == "" {
		return PrefixPending
	}
	pending := false
	for _, marker := range toolCallMarkers {
		if strings.HasPrefix(trimmed, marker) {
			return PrefixMatch
		}
		if strings.HasPrefix(marker, trimmed) {
			pending = true
		}
	}
	if pending {
		return PrefixPending
	}
	return PrefixNone
}
