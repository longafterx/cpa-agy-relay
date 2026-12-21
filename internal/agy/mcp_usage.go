package agy

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type mcpUsageState string

const (
	usageReported     mcpUsageState = "reported"
	usageContinuation mcpUsageState = "continuation"
	usagePending      mcpUsageState = "pending"
)

// Keep the cursor on the parked turn across HTTP requests. Newer agy versions
// send cumulative turnUsage. Older versions only expose the compact transcript.
type mcpTurnUsage struct {
	live             *acpSink
	path             string
	reader           string // local page reads do not cause client handoffs
	before           int
	handoffs         int
	knownCalls       int // Client calls already covered by a previous transcript snapshot.
	reported         agyUsage
	reportedUnknown  bool
	state            mcpUsageState
	lastStep         int
	unknownReasoning bool
}

func startMCPUsage(home, sid string, resumed bool) mcpTurnUsage {
	u := mcpTurnUsage{before: -1}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" || sid == "." || !filepath.IsLocal(sid) || filepath.Base(sid) != sid {
		return u
	}
	u.path = filepath.Join(StateDir(home), "brain", sid, ".system_generated", "logs", "transcript.jsonl")
	if resumed {
		// Record the restored session boundary before sending any new input.
		if snapshot, ok := u.snapshot(); ok {
			u.before = snapshot.lastStep
		} else {
			u.path = ""
		}
	}
	return u
}

type mcpUsageSnapshot struct {
	lastStep int
	calls    int
	usage    agyUsage
}

func (u *mcpTurnUsage) snapshot() (mcpUsageSnapshot, bool) {
	s := mcpUsageSnapshot{lastStep: -1}
	stat, err := os.Lstat(u.path)
	if err != nil || !stat.Mode().IsRegular() {
		return s, false
	}
	f, err := os.Open(u.path)
	if err != nil {
		return s, false
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 8192), 4<<20)
	var currentPrompt bool
	for scan.Scan() {
		// The compact transcript may be rewritten. Use step indices, never
		// byte offsets, and decode only the accounting fields and tool names.
		var row struct {
			Index                *int `json:"step_index"`
			Type, Source, Status string
			Input                int                     `json:"input_tokens"`
			Cache                int                     `json:"cache_read_tokens"`
			Output               int                     `json:"output_tokens"`
			Calls                []struct{ Name string } `json:"tool_calls"`
		}
		if json.Unmarshal(scan.Bytes(), &row) != nil || row.Index == nil || *row.Index <= s.lastStep {
			return s, false
		}
		s.lastStep = *row.Index
		if s.lastStep <= u.before {
			continue
		}
		if row.Type == "USER_INPUT" {
			// ACP prefix seeding may have generated earlier replies. The live
			// session/prompt owns only the generations after its user input.
			s.usage = agyUsage{}
			s.calls = 0
			currentPrompt = true
		}
		if !currentPrompt || row.Type != "PLANNER_RESPONSE" || row.Source != "MODEL" || row.Status != "DONE" {
			continue
		}
		if row.Input < 0 || row.Cache < 0 || row.Output < 0 {
			return s, false
		}
		s.usage.InputTokens += row.Input + row.Cache
		s.usage.CacheReadTokens += row.Cache
		s.usage.OutputTokens += row.Output
		for _, call := range row.Calls {
			if strings.HasPrefix(call.Name, "mcp_ide-tools_") && call.Name != "mcp_ide-tools_"+u.reader {
				s.calls++
			}
		}
	}
	s.usage.TotalTokens = s.usage.InputTokens + s.usage.OutputTokens
	return s, scan.Err() == nil
}

// A step number comes from the CLI hook, independently of the usage stream.
// A planner step between calls creates a gap, even if its usage update was lost.
func (u *mcpTurnUsage) atCall(ctx context.Context, step int) agyUsage {
	u.handoffs++
	adjacent := step > 0 && u.lastStep > 0 && step-u.lastStep == 1 && u.state != usagePending
	u.lastStep = step
	u.state = usagePending
	u.unknownReasoning = false
	if u.live != nil {
		sample := u.live.turnUsage.Load()
		if sample == nil && u.handoffs == 1 {
			// The two transports are independent. Only a missing first sample gets
			// a bounded grace period. Never delay a normal call or wait for a batch.
			timer := time.NewTimer(40 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-u.live.usageReady:
				sample = u.live.turnUsage.Load()
			case <-ctx.Done():
			case <-timer.C:
			}
		}
		if sample == nil {
			return agyUsage{}
		}
		delta := u.liveDelta(*sample)
		u.reported = sample.agyUsage
		u.reportedUnknown = sample.unknownReasoning
		if !sample.rejected && delta.TotalTokens == 0 && adjacent && u.reported.TotalTokens > 0 {
			u.state = usageContinuation
		}
		return delta
	}
	// On older versions the transcript write can race the MCP RPC. If the
	// file is unavailable, outstanding usage stays in the final ACP aggregate.
	if u.path == "" {
		return agyUsage{}
	}
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for {
		if snapshot, ok := u.snapshot(); ok && snapshot.calls >= u.handoffs {
			delta := remainingMCPUsage(snapshot.usage, u.reported)
			if delta.TotalTokens > 0 {
				u.state = usageReported
				u.unknownReasoning = delta.OutputTokens > 0
				u.knownCalls = snapshot.calls
			} else if u.reported.TotalTokens > 0 && u.knownCalls >= u.handoffs && snapshot.usage == u.reported {
				// The compact transcript counts the client calls in each planner reply.
				u.state = usageContinuation
			}
			u.reported.InputTokens += delta.InputTokens
			u.reported.OutputTokens += delta.OutputTokens
			u.reported.CacheReadTokens += delta.CacheReadTokens
			u.reported.TotalTokens += delta.TotalTokens
			return delta
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return agyUsage{}
		}
	}
}

func remainingMCPUsage(total, reported agyUsage) agyUsage {
	// Subtract cached and uncached input independently so an incomplete
	// snapshot cannot turn a cache read into a second uncached charge.
	cache := max(0, total.CacheReadTokens-reported.CacheReadTokens)
	uncached := max(0, (total.InputTokens-total.CacheReadTokens)-(reported.InputTokens-reported.CacheReadTokens))
	out := max(0, total.OutputTokens-reported.OutputTokens)
	return agyUsage{InputTokens: uncached + cache, CacheReadTokens: cache, OutputTokens: out, TotalTokens: uncached + cache + out}
}

// Only subtract reasoning when both output boundaries have a known split.
// A later complete snapshot re-establishes the baseline for future deltas.
func (u *mcpTurnUsage) liveDelta(sample acpUsageSnapshot) agyUsage {
	delta := remainingMCPUsage(sample.agyUsage, u.reported)
	remaining := sample.ThinkingTokens - u.reported.ThinkingTokens
	u.unknownReasoning = delta.OutputTokens > 0 && (sample.unknownReasoning || u.reportedUnknown || remaining < 0 || remaining > delta.OutputTokens)
	if !u.unknownReasoning && delta.OutputTokens > 0 {
		delta.ThinkingTokens = remaining
	}
	if delta.TotalTokens > 0 && !sample.rejected {
		u.state = usageReported
	}
	return delta
}

func (u *mcpTurnUsage) finish(result *agyResult) {
	total := result.Usage
	u.state = usagePending
	if u.live != nil {
		sample := acpUsageSnapshot{agyUsage: total, unknownReasoning: result.unknownReasoning}
		if latest := u.live.turnUsage.Load(); latest != nil {
			// A missing or regressing final aggregate cannot move either input bucket
			// backwards. Prefer a complete final breakdown over a partial update.
			if !total.covers(latest.agyUsage) || (latest.TotalTokens == total.TotalTokens && !latest.unknownReasoning) {
				sample = *latest
			} else if !sample.follows(*latest) {
				sample.unknownReasoning = true
			}
		}
		if sample.TotalTokens <= 0 || sample.TotalTokens != sample.InputTokens+sample.OutputTokens || !sample.covers(u.reported) {
			result.Usage = agyUsage{}
			result.unknownReasoning = true
			return
		}
		result.Usage = u.liveDelta(sample)
		result.unknownReasoning = u.unknownReasoning || result.Usage.TotalTokens == 0
		return
	}
	fromACP := total.TotalTokens > 0
	if u.handoffs == 0 || (fromACP && u.reported.TotalTokens == 0) {
		if fromACP {
			u.state = usageReported
		} else {
			result.unknownReasoning = true
		}
		return // No prior attribution. Preserve the full ACP breakdown.
	}
	if !fromACP && u.path != "" {
		if snapshot, ok := u.snapshot(); ok {
			total = snapshot.usage
		}
	}
	result.Usage = remainingMCPUsage(total, u.reported)
	if result.Usage.TotalTokens == 0 {
		result.unknownReasoning = true
		return
	}
	u.state = usageReported
	// agy's transcript includes reasoning in output tokens without breaking
	// out the subset. A turn-wide thinking count cannot be split retroactively.
	result.unknownReasoning = result.Usage.OutputTokens > 0 && (!fromACP || result.unknownReasoning || u.reported.OutputTokens > 0 && total.ThinkingTokens > 0)
	if fromACP && u.reported.OutputTokens == 0 && !result.unknownReasoning {
		result.Usage.ThinkingTokens = total.ThinkingTokens
	}
}
