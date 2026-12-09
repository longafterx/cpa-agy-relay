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

// NamesFromSpecs extracts the advertised function names from tools[].
func NamesFromSpecs(tools []json.RawMessage) []string {
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		var tool struct{ Name string }
		if err := json.Unmarshal(raw, &tool); err == nil && strings.TrimSpace(tool.Name) != "" {
			names = append(names, tool.Name)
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

const toolFence = "```tool_calls"

// FenceStart locates a tool_calls opening line outside other Markdown code blocks.
// Inline examples and backticks inside JSON string arguments are ordinary text.
func FenceStart(text string) int {
	if !strings.Contains(text, toolFence) {
		return -1
	}
	var enclosing string
	for pos := 0; pos < len(text); {
		line, _, _ := strings.Cut(text[pos:], "\n")
		trimmed := strings.TrimSpace(line)
		if enclosing == "" && trimmed == toolFence {
			return pos + strings.Index(line, toolFence)
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			n := len(trimmed) - len(strings.TrimLeft(trimmed, trimmed[:1]))
			if enclosing == "" {
				enclosing = trimmed[:n]
			} else if strings.HasPrefix(trimmed, enclosing) && n == len(trimmed) {
				enclosing = ""
			}
		}
		pos += len(line) + 1
	}
	return -1
}

func explicitPayload(text string, start int) (string, error) {
	_, body, _ := strings.Cut(text[start:], "\n")
	for pos := 0; pos < len(body); {
		line, rest, _ := strings.Cut(body[pos:], "\n")
		if strings.TrimSpace(line) == "```" {
			if FenceStart(rest) >= 0 {
				return "", fmt.Errorf("expected a single tool_calls block for the whole batch")
			}
			return body[:pos], nil
		}
		pos += len(line) + 1
	}
	// ACP has finished the reply. Let the batch decoder validate everything
	// through EOF, including any trailing text or unfinished second call.
	return strings.TrimSuffix(strings.TrimRight(body, " \t\r\n"), "```"), nil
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

// Parse returns an error for a malformed, explicitly marked tool batch. Unmarked
// answers can contain arbitrary JSON examples, so a non-call there is ordinary text.
func Parse(response string, declared []string, allowBare bool) ([]Call, error) {
	if start := FenceStart(response); start >= 0 {
		payload, err := explicitPayload(response, start)
		if err != nil {
			return nil, err
		}
		return ParseBatch(payload, declared)
	}
	trimmed := strings.TrimSpace(response)
	var block string
	switch {
	case allowBare && (strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "{")):
		if end := jsonValueEnd(trimmed, 0); end > 0 {
			block = trimmed[:end]
		}
	case strings.HasPrefix(trimmed, "```json"):
		block = payloadAfterFence(trimmed, len("```json"))
	case strings.HasPrefix(trimmed, toolFence+" "):
		// Compatibility with a compact, single-line fence.
		block = payloadAfterFence(trimmed, len(toolFence))
	}
	if block == "" {
		return nil, nil
	}
	calls, _ := decodeCalls(block, declared)
	return calls, nil
}

// ParseBatch decodes an entire, explicitly requested tool payload atomically.
func ParseBatch(payload string, declared []string) ([]Call, error) {
	if strings.Contains(payload, `\x`) {
		payload = escapeArgumentHex(payload)
	}
	return decodeCalls(payload, declared)
}

// Shell and regex arguments can contain literal \x sequences. Preserve the
// backslash when the model omitted its JSON escape inside an arguments object.
func escapeArgumentHex(payload string) string {
	const key = `"arguments"`
	const whitespace = " \t\r\n"
	var fixed strings.Builder
	var copied, argsEnd int
	var quoted bool
	for i := 0; i < len(payload); i++ {
		switch payload[i] {
		case '"':
			quoted = !quoted
			if !quoted || i < argsEnd || !strings.HasPrefix(payload[i:], key) {
				continue
			}
			tail := strings.TrimLeft(payload[i+len(key):], whitespace)
			value, ok := strings.CutPrefix(tail, ":")
			if !ok {
				continue
			}
			value = strings.TrimLeft(value, whitespace)
			if strings.HasPrefix(value, "{") {
				argsEnd = jsonValueEnd(payload, len(payload)-len(value))
				if argsEnd < 0 {
					return payload
				}
			}
		case '\\':
			if !quoted || i+1 >= len(payload) {
				continue
			}
			if i < argsEnd && payload[i+1] == 'x' {
				fixed.WriteString(payload[copied : i+1])
				fixed.WriteByte('\\')
				copied = i + 1
			}
			i++ // Consume an escape pair, including an already escaped backslash.
		}
	}
	if copied == 0 {
		return payload
	}
	fixed.WriteString(payload[copied:])
	return fixed.String()
}

func decodeCalls(payload string, declared []string) ([]Call, error) {
	raw := []byte(strings.TrimSpace(payload))
	var candidates []toolCallCandidate
	var err error
	if len(raw) > 0 && raw[0] == '{' {
		candidates = make([]toolCallCandidate, 1)
		err = json.Unmarshal(raw, &candidates[0])
	} else {
		err = json.Unmarshal(raw, &candidates)
	}
	if err != nil {
		if syntax, ok := err.(*json.SyntaxError); ok {
			return nil, fmt.Errorf("invalid tool_calls JSON at byte %d: %w", syntax.Offset, err)
		}
		return nil, fmt.Errorf("expected tool_calls entries with a string name and object arguments")
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("empty tool_calls batch")
	}
	calls := make([]Call, 0, len(candidates))
	for i, c := range candidates {
		if strings.TrimSpace(c.Name) == "" {
			return nil, fmt.Errorf("tool_calls entry %d has no name", i+1)
		}
		args := NormalizeArguments(c.Arguments)
		if !strings.HasPrefix(args, "{") {
			return nil, fmt.Errorf("tool_calls entry %d arguments must be a JSON object", i+1)
		}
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
	return calls, nil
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
