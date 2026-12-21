package agy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMCPUsageResumedSessionAndDelayedSnapshot(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(StateDir(home), "brain", "session", ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "transcript.jsonl")
	const history = `{"type":"USER_INPUT","step_index":0}
{"type":"PLANNER_RESPONSE","step_index":1,"source":"MODEL","status":"DONE","input_tokens":80000,"output_tokens":200,"tool_calls":[{"name":"mcp_ide-tools_lookup"}]}
`
	const seed = `{"type":"USER_INPUT","step_index":2}
{"type":"PLANNER_RESPONSE","step_index":3,"source":"MODEL","status":"DONE","input_tokens":60000,"output_tokens":7}
`
	const turn = `{"type":"USER_INPUT","step_index":4}
{"type":"PLANNER_RESPONSE","step_index":5,"source":"MODEL","status":"DONE","input_tokens":100,"cache_read_tokens":40,"output_tokens":3,"tool_calls":[{"name":"read_file"}]}
{"type":"PLANNER_RESPONSE","step_index":7,"source":"MODEL","status":"DONE","input_tokens":4,"cache_read_tokens":140,"output_tokens":5,"tool_calls":[{"name":"mcp_ide-tools_lookup"}]}
`
	if err := os.WriteFile(path, []byte(history), 0600); err != nil {
		t.Fatal(err)
	}
	usage := startMCPUsage(home, "session", true)
	if err := os.WriteFile(path, []byte(history+seed+turn[:len(turn)-3]), 0600); err != nil {
		t.Fatal(err)
	}
	// agy may finish replacing a partial snapshot just after the bridge receives the call.
	done := make(chan error, 1)
	go func() { time.Sleep(35 * time.Millisecond); done <- os.WriteFile(path, []byte(history+seed+turn), 0600) }()
	first := usage.atCall(context.Background(), 0)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if first != (agyUsage{InputTokens: 284, CacheReadTokens: 180, OutputTokens: 8, TotalTokens: 292}) {
		t.Fatalf("first handoff with historical and internal generations: %+v", first)
	}
	const next = `{"type":"PLANNER_RESPONSE","step_index":9,"source":"MODEL","status":"DONE","input_tokens":7,"cache_read_tokens":50,"output_tokens":13,"tool_calls":[{"name":"mcp_ide-tools_lookup"}]}
`
	if err := os.WriteFile(path, []byte(history+seed+turn+next), 0600); err != nil {
		t.Fatal(err)
	}
	if got := usage.atCall(context.Background(), 0); got != (agyUsage{InputTokens: 57, CacheReadTokens: 50, OutputTokens: 13, TotalTokens: 70}) {
		t.Fatalf("second generation: %+v", got)
	}
	// A client that stops here already has both completed model generations.
	// A final ACP reply without usage can still use the last completed record.
	const final = `{"type":"PLANNER_RESPONSE","step_index":11,"source":"MODEL","status":"DONE","input_tokens":12,"cache_read_tokens":52,"output_tokens":17}
`
	if err := os.WriteFile(path, []byte(history+seed+turn+next+final), 0600); err != nil {
		t.Fatal(err)
	}
	var result agyResult
	usage.finish(&result)
	if result.Usage != (agyUsage{InputTokens: 64, CacheReadTokens: 52, OutputTokens: 17, TotalTokens: 81}) || !result.unknownReasoning {
		t.Fatalf("final transcript usage: %+v", result)
	}
}

func TestMCPUsageFallbackWithoutRestoredTranscript(t *testing.T) {
	u := startMCPUsage(t.TempDir(), "missing", true)
	if got := u.atCall(context.Background(), 0); got != (agyUsage{}) {
		t.Fatalf("unexpected usage: %+v", got)
	}
	total := agyUsage{InputTokens: 30, CacheReadTokens: 25, OutputTokens: 10, ThinkingTokens: 3, TotalTokens: 40}
	r := agyResult{Usage: total}
	u.finish(&r)
	if r.Usage != total || r.unknownReasoning {
		t.Fatalf("lost final ACP usage: %+v", r)
	}
}

func TestMCPUsageTurnUpdates(t *testing.T) {
	c := acpClient{sessions: make(map[string]*acpSink)}
	update := func(sid, counters string) {
		params := `{"sessionId":"` + sid + `","update":{"sessionUpdate":"usage_update","used":274,"size":1048576,"_meta":{"antigravity":{"turnUsage":` + counters + `}}}}`
		c.dispatch(acpMessage{Method: "session/update", Params: []byte(params)})
	}
	const first = `{"inputTokens":100,"outputTokens":12,"cachedReadTokens":50,"thoughtTokens":2,"totalTokens":162}`
	const second = `{"inputTokens":300,"outputTokens":36,"cachedReadTokens":100,"thoughtTokens":6,"totalTokens":436}`
	const final = `{"inputTokens":600,"outputTokens":72,"cachedReadTokens":150,"thoughtTokens":12,"totalTokens":822}`
	// Prefix seeding and other sessions must not contribute to the live prompt.
	c.register("session")
	update("session", final)
	c.unregister("session")
	u := mcpTurnUsage{live: c.register("session")}
	c.register("other")
	update("other", final)
	checkCall := func(want agyUsage) {
		t.Helper()
		if got := u.atCall(context.Background(), 0); got != want {
			t.Fatalf("handoff got %+v, want %+v", got, want)
		}
	}
	checkCall(agyUsage{})
	update("session", first)
	checkCall(agyUsage{InputTokens: 150, CacheReadTokens: 50, OutputTokens: 12, ThinkingTokens: 2, TotalTokens: 162})
	update("session", first)
	checkCall(agyUsage{})
	update("session", second)
	checkCall(agyUsage{InputTokens: 250, CacheReadTokens: 50, OutputTokens: 24, ThinkingTokens: 4, TotalTokens: 274})
	for _, bad := range []string{
		first, // Out of order.
		`{"inputTokens":600,"cachedReadTokens":150,"outputTokens":72,"totalTokens":1}`,
		`{"inputTokens":600,"cachedReadTokens":150,"outputTokens":72,"thoughtTokens":73}`,
		`{"inputTokens":600,"cachedReadTokens":150,"outputTokens":72,"thoughtTokens":5}`,
		`{"inputTokens":600,"cachedReadTokens":150,"outputTokens":72,"thoughtTokens":50}`,
		`{"inputTokens":600,"cachedReadTokens":150,"outputTokens":72,"thoughtTokens":12,"totalTokens":386}`,
	} {
		update("session", bad)
		checkCall(agyUsage{})
	}
	update("session", final)
	// A missing prompt aggregate must not lose the final generation.
	r := agyResult{unknownReasoning: true}
	u.finish(&r)
	if r.unknownReasoning || r.Usage != (agyUsage{InputTokens: 350, CacheReadTokens: 50, OutputTokens: 36, ThinkingTokens: 6, TotalTokens: 386}) {
		t.Fatalf("final response: %+v", r)
	}
}

func TestMCPUsageZeroAndUnknownReasoning(t *testing.T) {
	u := mcpTurnUsage{live: newACPSink()}
	zero := 0
	u.live.recordTurnUsage(acpUsage{InputTokens: 30, OutputTokens: 10, ThoughtTokens: &zero})
	if got := u.atCall(context.Background(), 0); got != (agyUsage{InputTokens: 30, OutputTokens: 10, TotalTokens: 40}) {
		t.Fatalf("lost an explicit zero: %+v", got)
	}
	for _, r := range []agyResult{
		{Usage: agyUsage{InputTokens: 40, OutputTokens: 12, TotalTokens: 52}, unknownReasoning: true},
		{Usage: agyUsage{InputTokens: 40, OutputTokens: 12, TotalTokens: 52, ThinkingTokens: 3}},
	} {
		u.finish(&r)
		if !r.unknownReasoning || r.Usage != (agyUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12}) {
			t.Fatalf("invalid final breakdown: %+v", r)
		}
	}
}

func TestMCPUsageMissingThoughtKeepsKnownCounts(t *testing.T) {
	u := mcpTurnUsage{live: newACPSink()}
	u.live.recordTurnUsage(acpUsage{InputTokens: 100, CachedReadTokens: 50, OutputTokens: 12, TotalTokens: 162})
	if got := u.atCall(context.Background(), 0); got != (agyUsage{InputTokens: 150, CacheReadTokens: 50, OutputTokens: 12, TotalTokens: 162}) {
		t.Fatalf("missing thoughtTokens discarded confirmed counts: %+v", got)
	}
}

func TestMCPUsageClassifiesHandoffsAndRecovers(t *testing.T) {
	u := mcpTurnUsage{live: newACPSink()}
	check := func(step int, want mcpUsageState, total, thought int) {
		t.Helper()
		got := u.atCall(context.Background(), step)
		if got.TotalTokens != total || got.ThinkingTokens != thought || u.state != want {
			t.Fatalf("step %d: %s %+v, want %s total %d reasoning %d", step, u.state, got, want, total, thought)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := u.atCall(ctx, 9); got != (agyUsage{}) || u.state != usagePending {
		t.Fatal("missing sample after cancellation")
	}
	two, five := 2, 5
	first := acpUsage{InputTokens: 30, OutputTokens: 10, ThoughtTokens: &two}
	u.live.recordTurnUsage(first)
	check(10, usageReported, 40, 2)
	for i := 11; i <= 16; i++ {
		u.live.recordTurnUsage(first)
		check(i, usageContinuation, 0, 0)
	}
	check(18, usagePending, 0, 0) // A skipped planner step may hide a lost notification.
	check(19, usagePending, 0, 0)
	u.live.recordTurnUsage(acpUsage{InputTokens: 70, OutputTokens: 20, ThoughtTokens: &five})
	check(21, usageReported, 50, 3)
	u.live.recordTurnUsage(first) // A rejected update invalidates the continuation evidence.
	check(22, usagePending, 0, 0)
	check(0, usagePending, 0, 0)
	result := agyResult{Usage: agyUsage{InputTokens: 100, OutputTokens: 24, ThinkingTokens: 7, TotalTokens: 124}}
	u.finish(&result)
	if u.state != usageReported || result.Usage.TotalTokens != 34 || result.Usage.ThinkingTokens != 2 {
		t.Fatalf("final reconciliation %s %+v", u.state, result.Usage)
	}
}

func TestMCPUsageReasoningBoundary(t *testing.T) {
	u := mcpTurnUsage{live: newACPSink()}
	first := acpUsage{InputTokens: 100, OutputTokens: 12}
	u.live.recordTurnUsage(first)
	if got := u.atCall(context.Background(), 10); !u.unknownReasoning || got.TotalTokens != 112 {
		t.Fatal("missing breakdown was treated as zero")
	}
	five, six := 5, 6
	u.live.recordTurnUsage(acpUsage{InputTokens: 200, OutputTokens: 20, ThoughtTokens: &five})
	if got := u.atCall(context.Background(), 12); !u.unknownReasoning || got.ThinkingTokens != 0 || got.TotalTokens != 108 {
		t.Fatalf("attributed earlier reasoning to later output: %+v", got)
	}
	u.live.recordTurnUsage(acpUsage{InputTokens: 300, OutputTokens: 24, ThoughtTokens: &six})
	u.live.recordTurnUsage(acpUsage{InputTokens: 300, OutputTokens: 24})
	if got := u.atCall(context.Background(), 14); u.unknownReasoning || got.ThinkingTokens != 1 || got.TotalTokens != 104 {
		t.Fatalf("failed to restore reasoning after known boundary: %+v", got)
	}
	u.live.recordTurnUsage(acpUsage{InputTokens: 350, OutputTokens: 28})
	final := agyResult{Usage: agyUsage{InputTokens: 350, OutputTokens: 28, ThinkingTokens: 9, TotalTokens: 378}}
	u.finish(&final)
	if final.unknownReasoning || final.Usage.ThinkingTokens != 3 || final.Usage.TotalTokens != 54 {
		t.Fatalf("failed to prefer complete final aggregate: %+v", final)
	}
}

func TestMCPUsageUnconfirmedWithoutEvidence(t *testing.T) {
	u := mcpTurnUsage{live: newACPSink()}
	u.live.recordTurnUsage(acpUsage{InputTokens: 30, OutputTokens: 2})
	u.atCall(context.Background(), 1)
	if got := u.atCall(context.Background(), 0); u.state != usagePending || got.TotalTokens != 0 {
		t.Fatal("unmatched hook counted as a continuation")
	}
	var r agyResult
	u.finish(&r)
	if r.Usage.TotalTokens != 0 || !r.unknownReasoning || u.state != usagePending {
		t.Fatal("stale final snapshot counted again")
	}
}

func TestMCPUsageLegacyNewGenerationNeedsCounts(t *testing.T) {
	u := startMCPUsage(t.TempDir(), "demo", false)
	if err := os.MkdirAll(filepath.Dir(u.path), 0700); err != nil {
		t.Fatal(err)
	}
	const first = `{"step_index":0,"type":"USER_INPUT"}
{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","input_tokens":70,"output_tokens":5,"tool_calls":[{"name":"mcp_ide-tools_lookup"}]}
`
	if err := os.WriteFile(u.path, []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	u.atCall(context.Background(), 0)
	const next = `{"step_index":3,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","tool_calls":[{"name":"mcp_ide-tools_lookup"}]}`
	if err := os.WriteFile(u.path, []byte(first+next), 0600); err != nil {
		t.Fatal(err)
	}
	if got := u.atCall(context.Background(), 0); u.state != usagePending || got.TotalTokens != 0 {
		t.Fatal("new legacy generation attributed to previous planner response")
	}
}

func TestMCPUsageIncompleteNotificationIsNotEvidence(t *testing.T) {
	sink := newACPSink()
	for _, bad := range []acpUsage{{InputTokens: 30}, {OutputTokens: 8}, {CachedReadTokens: 25}, {InputTokens: 10, OutputTokens: 8, TotalTokens: 16}} {
		sink.recordTurnUsage(bad)
		if sink.turnUsage.Load() != nil {
			t.Fatalf("accepted incomplete counters %+v", bad)
		}
	}
}

func TestMCPUsageLocalReadDoesNotCountAsHandoff(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	rows := `{"type":"USER_INPUT","step_index":0}
{"type":"PLANNER_RESPONSE","step_index":1,"source":"MODEL","status":"DONE","input_tokens":90,"output_tokens":2,"tool_calls":[{"name":"mcp_ide-tools_relay_read_result_1"},{"name":"mcp_ide-tools_relay_read_result"}]}
`
	if err := os.WriteFile(path, []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	u := mcpTurnUsage{path: path, before: -1, reader: "relay_read_result_1"}
	sample, ok := u.snapshot()
	if !ok || sample.calls != 1 || sample.usage.TotalTokens != 92 {
		t.Fatalf("wrong usage: %+v", sample)
	}
}
