package toolcall

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtractToolCalls(t *testing.T) {
	textWithFence := "Here is the tool call:\n```tool_calls\n[\n  {\n    \"name\": \"calc\",\n    \"arguments\": {\"expr\": \"2+2\"}\n  }\n]\n```"
	calls, err := Parse(textWithFence, nil, true)
	if err != nil || len(calls) != 1 {
		t.Fatalf("failed to extract fenced tool calls: err=%v, len=%d", err, len(calls))
	}
	if calls[0].Function.Name != "calc" {
		t.Fatalf("call name = %q, want 'calc'", calls[0].Function.Name)
	}
	if !strings.Contains(calls[0].Function.Arguments, "2+2") {
		t.Fatalf("call args = %q", calls[0].Function.Arguments)
	}
}

// Models embed markdown fences inside string arguments, which used to cut the
// fenced tool_calls payload at the first inner fence and degrade it to text.
func TestExtractToolCallsWithEmbeddedFences(t *testing.T) {
	response := "```tool_calls\n[\n  {\n    \"name\": \"subagent\",\n    \"arguments\": {\n" +
		"      \"agent\": \"worker\",\n" +
		"      \"task\": \"Please do this:\\n```bash\\nmake test\\n```\\nAnd also ```json\\n{\\\"a\\\":1}\\n```\\nthanks\"\n" +
		"    }\n  }\n]\n```"
	calls, err := Parse(response, nil, true)
	if err != nil || len(calls) != 1 {
		t.Fatalf("expected one recovered tool call, got err=%v len=%d", err, len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments are not valid JSON: %v (%s)", err, calls[0].Function.Arguments)
	}
	if args["agent"] != "worker" {
		t.Fatalf("agent = %v, want worker", args["agent"])
	}
}

func TestExtractToolCallsUnquotesStringArguments(t *testing.T) {
	calls, err := Parse("```tool_calls\n[{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"ls\\\"}\"}]\n```", nil, true)
	if err != nil || len(calls) != 1 {
		t.Fatalf("err=%v len=%d", err, len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments are not a JSON object: %v (raw=%s)", err, calls[0].Function.Arguments)
	}
	if args["command"] != "ls" {
		t.Fatalf("command = %v, want ls", args["command"])
	}
}

func TestExtractToolCallsUnfencedWithTrailingProse(t *testing.T) {
	calls, err := Parse("[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n\n以上是调用说明。", nil, true)
	if err != nil || len(calls) != 1 {
		t.Fatalf("bare payload with trailing prose was not recovered: err=%v len=%d", err, len(calls))
	}

	// Without declared tools a bare JSON body is ordinary text, not a tool call.
	if calls, err := Parse("[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]", nil, false); err != nil || len(calls) != 0 {
		t.Fatalf("bare JSON must not become a tool call when no tools were declared")
	}
}

func TestNormalizeArgumentsKeepsPlainObject(t *testing.T) {
	if got := NormalizeArguments(json.RawMessage(`{"command":"ls"}`)); got != `{"command":"ls"}` {
		t.Fatalf("got %q", got)
	}
	if got := NormalizeArguments(nil); got != "{}" {
		t.Fatalf("nil arguments = %q, want {}", got)
	}
	if got := NormalizeArguments(json.RawMessage(`"not json"`)); got != `"not json"` {
		t.Fatalf("non-JSON string should be left alone, got %q", got)
	}
	if got := NormalizeArguments(json.RawMessage(`"null"`)); got != "{}" {
		t.Fatalf("quoted null arguments = %q, want {}", got)
	}
}

func TestNormalizeArgumentsCompactsPrettyJSON(t *testing.T) {
	pretty := json.RawMessage("{\n  \"command\": \"ls -la\",\n  \"nested\": {\n    \"ok\": true\n  }\n}")
	got := NormalizeArguments(pretty)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("expected single-line JSON, got %q", got)
	}
	if got != `{"command":"ls -la","nested":{"ok":true}}` {
		t.Fatalf("unexpected compacted JSON: %q", got)
	}

	doublePretty := json.RawMessage(`"{\n  \"expr\": \"2+2\"\n}"`)
	if got := NormalizeArguments(doublePretty); got != `{"expr":"2+2"}` {
		t.Fatalf("unexpected compacted double-encoded JSON: %q", got)
	}
}

func TestDeclaredToolNames(t *testing.T) {
	got := NamesFromSpecs([]json.RawMessage{json.RawMessage(`{"type":"function","name":"bash"}`), json.RawMessage(`{"type":"function","name":"subagent"}`)})
	if len(got) != 2 || got[0] != "bash" || got[1] != "subagent" {
		t.Fatalf("DeclaredNames = %v", got)
	}
	if names := NamesFromSpecs(nil); len(names) != 0 {
		t.Fatalf("expected no names, got %v", names)
	}
}

// An ordinary answer that embeds an example ```json block must not be parsed as
// a tool call just because the tools were declared.
func TestFencedJSONOnlyCountsAtTheStart(t *testing.T) {
	response := "Here is an example payload your API accepts:\n\n```json\n{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}\n```\n\nThat is all."
	if calls, err := Parse(response, nil, true); err != nil || len(calls) != 0 {
		t.Fatalf("embedded example block became a tool call: %+v", calls)
	}

	// The same payload at the start of the response is still accepted.
	payload := "```json\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```"
	calls, err := Parse(payload, nil, true)
	if err != nil || len(calls) != 1 || calls[0].Function.Name != "bash" {
		t.Fatalf("leading ```json payload was not accepted: err=%v calls=%v", err, calls)
	}
}

// ```tool_calls may still be preceded by prose.
func TestToolCallsFenceAllowsLeadingProse(t *testing.T) {
	calls, err := Parse("Here is the call:\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```", nil, true)
	if err != nil || len(calls) != 1 {
		t.Fatalf("leading prose before the fence broke extraction: err=%v", err)
	}
}

// A fenced payload that is not JSON ("```json null```") must not cause a search
// past the closing fence into the prose that follows it.
func TestFencedPayloadDoesNotLeakPastTheClosingFence(t *testing.T) {
	response := "```json\nnull\n```\nExample: {\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}"
	if calls, err := Parse(response, nil, false); err != nil || len(calls) != 0 {
		t.Fatalf("prose after the closing fence became a tool call: %+v", calls)
	}
	if calls, err := Parse(response, nil, true); err != nil || len(calls) != 0 {
		t.Fatalf("prose after the closing fence became a tool call: %+v", calls)
	}
}

// A bare payload whose arguments contain a fence marker must survive: the fence
// search would otherwise pick that marker up first.
func TestBarePayloadWithFenceMarkerInArguments(t *testing.T) {
	response := "[{\"name\":\"bash\",\"arguments\":{\"command\":\"echo ```json {}\"}}]"
	calls, err := Parse(response, nil, true)
	if err != nil || len(calls) != 1 {
		t.Fatalf("bare payload with a fence marker in its arguments was dropped: err=%v", err)
	}
	if calls[0].Function.Name != "bash" {
		t.Fatalf("name = %q, want bash", calls[0].Function.Name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments invalid: %v", err)
	}
	if args["command"] != "echo ```json {}" {
		t.Fatalf("command = %v", args["command"])
	}
}

// The fenced fallback still works when a bare candidate does not decode or carries no calls.
func TestBareCandidateFailureFallsBackToFence(t *testing.T) {
	cases := []string{
		"[not json]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[{}]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[{\"name\":\"   \"}]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
	}
	for _, response := range cases {
		calls, err := Parse(response, nil, true)
		if err != nil || len(calls) != 1 || calls[0].Function.Name != "bash" {
			t.Fatalf("fenced fallback lost for %q: err=%v calls=%v", response, err, calls)
		}
	}
}

// A ```tool_calls marker inside a string argument of a leading ```json payload
// must not become the start point.
func TestLeadingJSONFenceWithToolCallsMarkerInArguments(t *testing.T) {
	response := "```json\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"echo ```tool_calls {}\"}}]\n```"
	calls, err := Parse(response, nil, false)
	if err != nil || len(calls) != 1 {
		t.Fatalf("leading json payload with a marker in its arguments was dropped: err=%v", err)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments invalid: %v", err)
	}
	if args["command"] != "echo ```tool_calls {}" {
		t.Fatalf("command = %v", args["command"])
	}
}

// A leading example block followed by a genuine tool_calls fence still resolves.
func TestLeadingJSONExampleThenRealToolCallsFence(t *testing.T) {
	response := "```json\n{\"note\":\"example only\"}\n```\n\nHere is the call:\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```"
	calls, err := Parse(response, nil, false)
	if err != nil || len(calls) != 1 || calls[0].Function.Name != "bash" {
		t.Fatalf("genuine fence after a leading example block was lost: err=%v calls=%v", err, calls)
	}
}

func TestResolveToolNameIsStrict(t *testing.T) {
	declared := []string{"read", "bash", "subagent", "codemode", "tools:search", "read-file"}
	cases := map[string]string{
		"subagent":      "subagent", // exact
		"Bash":          "bash",     // case-insensitive
		"Agent":         "subagent", // explicit alias
		"agent":         "subagent",
		"tools:search":  "tools:search",
		"search":        "tools:search",  // delimiter-safe namespace match
		"mcp:read-file": "read-file",     // namespace prefix over kebab-case tool name
		"write-file":    "write-file",    // hyphenated tool names must not match on trailing word
		"file":          "file",          // bare suffix after hyphen must not snap to read-file
		"write_file":    "write_file",    // unknown stays untouched
		"readSomething": "readSomething", // no suffix matching
	}
	for input, want := range cases {
		if got := resolveToolName(input, declared); got != want {
			t.Fatalf("resolveToolName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestResolveToolNameSkipsAmbiguousNamespace(t *testing.T) {
	declared := []string{"fs:read", "net:read"}
	if got := resolveToolName("read", declared); got != "read" {
		t.Fatalf("ambiguous segment match must not be guessed, got %q", got)
	}
}

func TestToolCallPrefixState(t *testing.T) {
	tests := map[string]PrefixState{
		"":                  PrefixPending,
		"  ":                PrefixPending,
		"`":                 PrefixPending,
		"```tool":           PrefixPending,
		"```tool_calls\n[":  PrefixMatch,
		"```json":           PrefixMatch,
		"\n[{":              PrefixMatch,
		"Hello":             PrefixNone,
		"```python\nprint)": PrefixNone,
	}
	for text, want := range tests {
		if got := ClassifyPrefix(text); got != want {
			t.Errorf("ClassifyPrefix(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestExplicitBatchIsAtomic(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"escape", `[{"name":"first"},{"name":"second","arguments":{"text":"Ada\'s"}}]`},
		{"missing name", `[{"name":"first"},{"arguments":{}}]`},
		{"invalid arguments", `[{"name":"first"},{"name":"second","arguments":"not an object"}]`},
		{"trailing data", `[{"name":"first"}] garbage`},
		{"missing close", `[{"name":"first"},{"name":"second"}`},
		{"hex escape outside arguments", `[{"name":"look\x75p","arguments":{"text":"\x41"}}]`},
		{"invalid mixed escapes", `[{"name":"lookup","arguments":{"text":"\x41\q"}}]`},
		{"separate batches", "[{\"name\":\"first\"}]\n```\n```tool_calls\n[{\"name\":\"second\"}]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := "about to call\n```tool_calls\n" + tc.body
			if tc.name != "missing close" {
				block += "\n```"
			}
			if calls, err := Parse(block, nil, true); err == nil || len(calls) != 0 {
				t.Fatalf("got calls=%v err=%v", calls, err)
			}
		})
	}
}

func TestToolFenceInDocumentationIsText(t *testing.T) {
	for _, text := range []string{
		"the marker ```tool_calls denotes a call: [{\"name\":\"lookup\"}]",
		"Example:\n````markdown\n```tool_calls\n[{\"name\":\"lookup\"}]\n```\n````",
	} {
		if calls, err := Parse(text, nil, true); err != nil || len(calls) != 0 {
			t.Fatalf("documentation parsed as calls=%v err=%v", calls, err)
		}
	}
}
