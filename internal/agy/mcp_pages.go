package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// AGY 1.5.31 joins MCP text blocks with newlines before applying its
	// offload threshold. A single response, including metadata, must fit.
	mcpInlineBytes = 10 * 1024
	mcpPageBytes   = 8 * 1024
	mcpPageBudget  = 8 << 20
	mcpPageTTL     = 5 * time.Minute
)

func resultReader(name string) mcpTool {
	return mcpTool{Name: name, Description: "Read a page of a large client tool result already returned in this turn. Use result_id and the next_offset from the preview or previous page. Offsets and limits are UTF-8 bytes. No files or commands.",
		Meta: map[string]bool{"antigravity/alwaysLoad": true},
		InputSchema: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"result_id"}, "properties": map[string]any{
			"result_id": map[string]any{"type": "string"},
			"offset":    map[string]any{"type": "integer", "minimum": 0},
			"limit":     map[string]any{"type": "integer", "minimum": 4, "maximum": mcpPageBytes},
		}}}
}

// A bridge owns exactly one AGY turn. No process-wide index, file lookup,
// client dispatch or token accounting is involved in a page read.
type mcpPages struct {
	mu            sync.Mutex
	entries       map[string]mcpPage
	bytes         int
	closed        bool
	reads, misses int64
	sources       []mcpPageSource
	skipHistory   bool
}

type mcpPage struct {
	text    string
	expires time.Time
}

type mcpResultStats struct {
	bytes, paged, truncated, evicted, reads, misses int64
}

func (p *mcpPages) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.entries = nil
	p.sources = nil
	p.bytes = 0
}

// Caller holds mu. Expiry is checked on every access and never renewed.
func (p *mcpPages) purge(now time.Time) {
	for id, e := range p.entries {
		if !e.expires.After(now) {
			delete(p.entries, id)
			p.bytes -= len(e.text)
		}
	}
}

func (p *mcpPages) store(text string, stats *mcpResultStats) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || len(text) > mcpPageBudget {
		return ""
	}
	now := time.Now()
	p.purge(now)
	if p.entries == nil {
		p.entries = make(map[string]mcpPage)
	}
	for p.bytes+len(text) > mcpPageBudget {
		var oldest string
		for id, e := range p.entries {
			if oldest == "" || e.expires.Before(p.entries[oldest].expires) {
				oldest = id
			}
		}
		p.bytes -= len(p.entries[oldest].text)
		delete(p.entries, oldest)
		stats.evicted++
	}
	id := "res_" + mcpSecret(16)
	p.entries[id] = mcpPage{text: text, expires: now.Add(mcpPageTTL)}
	p.bytes += len(text)
	return id
}

func pageEnd(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

// Preserve the text stream AGY would have received, including batch labels.
// Only replace oversized text. Media stays in its original order.
func (p *mcpPages) prepare(content []map[string]any, reader string) ([]map[string]any, mcpResultStats) {
	var stats mcpResultStats
	var texts []string
	for _, part := range content {
		if part["type"] == "text" {
			s, _ := part["text"].(string)
			if len(texts) > 0 {
				stats.bytes++
			}
			stats.bytes += int64(len(s))
			texts = append(texts, s)
		}
	}
	if stats.bytes <= mcpInlineBytes {
		return content, stats
	}
	text := strings.Join(texts, "\n")
	id := ""
	if reader != "" {
		id = p.store(text, &stats)
	}
	head := pageEnd(text, 4096)
	tail := pageEnd(text, len(text)-2048)
	header := fmt.Sprintf("Client result preview (%d UTF-8 bytes). ", len(text))
	if id != "" {
		stats.paged = 1
		header += fmt.Sprintf("Read missing bytes with ide-tools/%s using result_id=%s and offset=%d. Follow next_offset for more. Do not rerun the client tool or read a file.", reader, id, head)
	} else {
		stats.truncated = 1
		header += "Middle truncated and unavailable. Request narrower output from the client if needed. Do not retry the original action."
	}
	preview := fmt.Sprintf("%s\n%s\n[omitted bytes %d to %d, end exclusive]\n%s", header, text[:head], head, tail, text[tail:])
	out := make([]map[string]any, 0, len(content)-len(texts)+1)
	for _, part := range content {
		if part["type"] != "text" {
			out = append(out, part)
		} else if preview != "" {
			out = append(out, map[string]any{"type": "text", "text": preview})
			preview = ""
		}
	}
	return out, stats
}

func (p *mcpPages) read(raw json.RawMessage) (string, error) {
	var args struct {
		ID     string `json:"result_id"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	args.Limit = mcpPageBytes
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	valid := json.Valid(raw) && dec.Decode(&args) == nil && len(args.ID) == 36 && args.Offset >= 0 && args.Limit >= 4 && args.Limit <= mcpPageBytes
	p.mu.Lock()
	defer p.mu.Unlock()
	p.purge(time.Now())
	entry, ok := p.entries[args.ID]
	if !valid || !ok || args.Offset >= len(entry.text) || !utf8.RuneStart(entry.text[args.Offset]) {
		p.misses++
		return "", errors.New("invalid or expired client result page; use a valid result_id and UTF-8 offset from this turn")
	}
	end := pageEnd(entry.text, args.Offset+args.Limit)
	p.reads++
	return fmt.Sprintf("offset=%d next_offset=%d total_bytes=%d eof=%t\n%s", args.Offset, end, len(entry.text), end == len(entry.text), entry.text[args.Offset:end]), nil
}

func (p *mcpPages) collect(stats *mcpResultStats) {
	p.mu.Lock()
	defer p.mu.Unlock()
	stats.reads, stats.misses = p.reads, p.misses
	p.reads, p.misses = 0, 0
}
