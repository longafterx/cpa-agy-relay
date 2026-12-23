package agy

import (
	"log"
	"sync/atomic"
	"time"
)

// UsageMeasurement is carried by the CPA executor envelope, never by the
// client-facing Responses payload. The host adds the plugin namespace.
type UsageMeasurement struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
	Unit  string `json:"unit"`
}

// A trace belongs to one HTTP request, including when its ACP turn is reused.
// No client IDs, tool arguments, or credentials are kept in these measurements.
type mcpTrace struct {
	tier                             string
	offered                          bool
	batchSize                        int
	start, planned, resumed, arrived time.Time
	firstFrame                       time.Time
	written                          *atomic.Pointer[time.Time]
	state                            mcpUsageState
	denied                           int64
	results                          mcpResultStats
}

func (r agyResult) measurements(now time.Time) []UsageMeasurement {
	values := r.prompt.measurements()
	if w := r.window; w != nil {
		values = append(values,
			UsageMeasurement{"acp.context_used", w.used, "tokens"},
			UsageMeasurement{"acp.context_size", w.size, "tokens"},
			UsageMeasurement{"acp.context_usage_bps", w.used * 10000 / w.size, "basis_points"},
		)
	}
	if r.historyReused > 0 {
		values = append(values, UsageMeasurement{"acp.history_reused", int64(r.historyReused), "messages"})
	}
	m := r.trace
	if m == nil || m.state == "" {
		return values
	}
	values = append(values, UsageMeasurement{"mcp." + string(m.state), 1, "requests"})
	if m.tier != "" {
		values = append(values, UsageMeasurement{"mcp.catalog_" + m.tier, 1, "turns"})
	}
	if m.offered {
		values = append(values, UsageMeasurement{"mcp.batch_offered", 1, "requests"})
	}
	if m.batchSize > 1 {
		values = append(values, UsageMeasurement{"mcp.batch_used", 1, "requests"}, UsageMeasurement{"mcp.batch_calls", int64(m.batchSize), "calls"})
	}
	if r.unknownReasoning {
		values = append(values, UsageMeasurement{"mcp.reasoning_unknown", 1, "requests"})
	}
	if m.denied > 0 {
		values = append(values, UsageMeasurement{"mcp.builtin_denied", m.denied, "calls"})
	}
	for _, measurement := range []UsageMeasurement{
		{"mcp.result_bytes", m.results.bytes, "bytes"},
		{"mcp.result_paged", m.results.paged, "results"},
		{"mcp.result_truncated", m.results.truncated, "results"},
		{"mcp.result_evicted", m.results.evicted, "results"},
		{"mcp.result_page_reads", m.results.reads, "calls"},
		{"mcp.result_page_errors", m.results.misses, "calls"},
	} {
		if measurement.Value > 0 {
			values = append(values, measurement)
		}
	}
	if m.start.IsZero() || m.planned.IsZero() || m.arrived.IsZero() {
		return values
	}
	prepare := m.planned.Sub(m.start)
	wait := m.arrived.Sub(m.planned)
	emit := now.Sub(m.arrived)
	var resume, write time.Duration
	if !m.resumed.IsZero() {
		resume = m.resumed.Sub(m.planned)
		wait = m.arrived.Sub(m.resumed)
		// The bridge writer publishes the time after flushing the previous result.
		// Diagnostics never block a request waiting for the writer.
		if m.written != nil {
			if at := m.written.Load(); at != nil && !at.Before(m.resumed) && !at.After(m.arrived) {
				write = at.Sub(m.resumed)
				wait = m.arrived.Sub(*at)
				values = append(values, UsageMeasurement{"mcp.write_ms", write.Milliseconds(), "ms"})
			}
		}
		values = append(values, UsageMeasurement{"mcp.resume_ms", resume.Milliseconds(), "ms"})
	}
	values = append(values,
		UsageMeasurement{"mcp.prepare_ms", prepare.Milliseconds(), "ms"},
		UsageMeasurement{"mcp.wait_ms", wait.Milliseconds(), "ms"},
		UsageMeasurement{"mcp.emit_ms", emit.Milliseconds(), "ms"},
	)
	if !m.firstFrame.IsZero() {
		values = append(values, UsageMeasurement{"mcp.first_frame_ms", m.firstFrame.Sub(m.start).Milliseconds(), "ms"})
	}
	// Model inference commonly takes seconds. Log slow handoffs, or a slow
	// local stage even if inference also took place.
	if (m.state != usageReported && now.Sub(m.start) >= time.Second) || prepare+resume+write+emit >= time.Second {
		log.Printf("cpa-agy-relay: slow MCP request usage=%s measurements=%v", m.state, values)
	}
	return values
}
