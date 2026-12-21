package agy

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// A completed native process is gone. Retain only a single-use fingerprint
// and the CLI's session reference, never a bridge, tool payload or transcript.
// acpConvs protects these entries and the explicit session reservations.
type mcpCheckpoint struct {
	ref     sessionKey
	created time.Time
	key     [sha256.Size]byte
	ready   bool
	sources []mcpPageSource
}

func (p *acpPlan) nativeHistoryKey(req Request, prefix []chatMessage, reply string) ([sha256.Size]byte, bool) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	chat := p.chatReq
	// Hash normalized request fields with unambiguous JSON framing. Comparing
	// the entire prefix also covers edits, call/result IDs and attachment URLs.
	if enc.Encode([]any{mcpScope(req, p.cfg, p.opts), p.cfg.BinaryPath, p.cfg.Sandbox, p.cfg.MCPBatch,
		chat.cacheScope(), chat.hostedWebSearch, chat.Tools, chat.identities, chat.ToolChoice, chat.parallel}) != nil {
		return [sha256.Size]byte{}, false
	}
	for _, msg := range prefix {
		if enc.Encode(msg) != nil || enc.Encode(msg.outputKind) != nil {
			return [sha256.Size]byte{}, false
		}
	}
	_ = enc.Encode(reply)
	return [sha256.Size]byte(h.Sum(nil)), true
}

func (p *acpPlan) canIndexNative(req Request) bool {
	return len(p.chatReq.Tools) > 0 && p.chatReq.ReplaySummary == "" && !strings.EqualFold(req.Headers.Get(handoffHeader), "true")
}

// Reserve a slot before releasing the session. An explicit resume in between
// completion and response validation invalidates the slot, even for the same ID.
func reserveMCPCheckpoint(home, sid string, pages *mcpPages) *mcpCheckpoint {
	pages.mu.Lock()
	skip, sources := pages.skipHistory, pages.sources
	pages.mu.Unlock()
	if skip {
		return nil
	}
	acpConvs.Lock()
	defer acpConvs.Unlock()
	cp := &mcpCheckpoint{ref: sessionKey{home, sid}, created: time.Now(), sources: sources}
	if len(acpConvs.native) >= acpConvMax {
		var oldest *mcpCheckpoint
		for _, prev := range acpConvs.native {
			if oldest == nil || prev.created.Before(oldest.created) {
				oldest = prev
			}
		}
		delete(acpConvs.native, oldest.ref)
	}
	acpConvs.native[cp.ref] = cp
	return cp
}

func (cp *mcpCheckpoint) discard() {
	if cp == nil {
		return
	}
	acpConvs.Lock()
	defer acpConvs.Unlock()
	if acpConvs.native[cp.ref] == cp {
		delete(acpConvs.native, cp.ref)
	}
}

func (p *acpPlan) retainNative(req Request, result agyResult) {
	cp := result.checkpoint
	messages := p.chatReq.Messages
	// An output-only continuation does not represent the full conversation.
	if !p.canIndexNative(req) || result.incomplete || strings.TrimSpace(result.Response) == "" ||
		len(messages) == 0 || messages[0].Role == "tool" {
		cp.discard()
		return
	}
	key, ok := p.nativeHistoryKey(req, messages, result.Response)
	if !ok {
		cp.discard()
		return
	}
	acpConvs.Lock()
	defer acpConvs.Unlock()
	if acpConvs.native[cp.ref] == cp {
		cp.key, cp.ready = key, true
	}
}

// A final Responses message may come back as a string or text blocks. Refuse
// media, extra calls and commentary instead of dropping them from the match.
func finalAssistantText(m chatMessage) string {
	if m.Role != "assistant" || m.Phase == "commentary" || len(m.ToolCalls) > 0 || m.ToolCallID != "" || m.Name != "" {
		return ""
	}
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		return text
	}
	var parts []struct{ Type, Text string }
	if json.Unmarshal(m.Content, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, part := range parts {
		if part.Type != "text" && part.Type != "output_text" && part.Type != "input_text" {
			return ""
		}
		b.WriteString(part.Text)
	}
	return b.String()
}

func (p *acpPlan) takeNative(req Request) (*mcpCheckpoint, func()) {
	if p.opts.ConversationID != "" || p.hasFull || !p.canIndexNative(req) {
		return nil, nil
	}
	messages := p.chatReq.Messages
	last := lastAssistantIndex(messages)
	if last < 1 || last == len(messages)-1 {
		return nil, nil
	}
	text := finalAssistantText(messages[last])
	if text == "" {
		return nil, nil
	}
	for _, msg := range messages[last+1:] {
		if msg.Role != "user" {
			return nil, nil
		}
	}
	key, ok := p.nativeHistoryKey(req, messages[:last], text)
	if !ok {
		return nil, nil
	}
	acpConvs.Lock()
	defer acpConvs.Unlock()
	for ref, cp := range acpConvs.native {
		if time.Since(cp.created) > acpConvIdleTTL {
			delete(acpConvs.native, ref)
			continue
		}
		if cp.ready && ref.home == p.cfg.AccountHome && cp.key == key && acpConvs.busy[ref] == 0 {
			delete(acpConvs.native, ref)
			return cp, holdSessionLocked(ref)
		}
	}
	return nil, nil
}

// Remember message positions only. A matching client must supply the actual
// text again. Old result IDs, bytes and bridge secrets never cross turns.
type mcpPageSource struct {
	indexes []int
	wrapped bool
}

func (p *mcpPages) noteSource(messages, ordered []chatMessage, wrapped bool, content []map[string]any, stats mcpResultStats) {
	if stats.bytes <= mcpInlineBytes {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	start := len(messages) - len(ordered)
	// Bound the refresh instructions. Replay the full transcript for media,
	// partial history, or a set which cannot be reconstructed in full.
	if start < 1 || len(content) != 1 || stats.paged != 1 || stats.evicted > 0 || len(p.sources) >= 32 {
		p.skipHistory = true
		return
	}
	source := mcpPageSource{wrapped: wrapped}
	for _, result := range ordered {
		for i := start; i < len(messages); i++ {
			if messages[i].ToolCallID == result.ToolCallID {
				source.indexes = append(source.indexes, i)
				break
			}
		}
	}
	if len(source.indexes) != len(ordered) {
		p.skipHistory = true
		return
	}
	p.sources = append(p.sources, source)
}

// Reconstruct page handles exclusively from verified, resubmitted text.
// Never fetch an attachment or run a tool to populate the new bridge.
func (cp *mcpCheckpoint) restorePages(messages []chatMessage, reader string) (*mcpPages, string) {
	pages := &mcpPages{}
	var notice strings.Builder
	for _, source := range cp.sources {
		var texts []string
		for i, idx := range source.indexes {
			if idx < 0 || idx >= len(messages) || messages[idx].Role != "tool" {
				return nil, ""
			}
			msg := messages[idx]
			parts, err := mcpResultParts(msg.Content)
			if err != nil {
				return nil, ""
			}
			if source.wrapped {
				texts = append(texts, resultLabel(i, msg.ToolCallID, len(parts)))
			}
			for _, part := range parts {
				switch part.Type {
				case "text", "input_text", "output_text":
					texts = append(texts, part.Text)
				default:
					return nil, ""
				}
			}
		}
		text := strings.Join(texts, "\n")
		if len(text) <= mcpInlineBytes || pages.bytes+len(text) > mcpPageBudget {
			return nil, ""
		}
		id := pages.store(text, &mcpResultStats{})
		if id == "" {
			return nil, ""
		}
		if notice.Len() == 0 {
			fmt.Fprintf(&notice, "Previous page IDs expired. Read resubmitted results with ide-tools/%s using these new IDs and byte offsets.\n", reader)
		}
		fmt.Fprintf(&notice, "Result starting with call %s: result_id=%s bytes=%d\n", messages[source.indexes[0]].ToolCallID, id, len(text))
	}
	pages.sources = cp.sources
	return pages, notice.String()
}
