package agy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSplitACPTextRoundTrip(t *testing.T) {
	for _, input := range []string{
		strings.Repeat("a", acpTextBudget),
		strings.Repeat("a", acpTextBudget+1),
		strings.Repeat("长行😀", acpTextBudget/2),
		strings.Repeat("中文长行😀\n", acpTextBudget/2),
	} {
		parts := splitACPText(input)
		var joined strings.Builder
		for i, part := range parts {
			if !utf8.ValidString(part) || len(part) > acpTextBudget {
				t.Fatalf("invalid UTF-8 or oversized part %d (%d bytes)", i, len(part))
			}
			if i > 0 {
				part = strings.TrimPrefix(part, seedContinued)
			}
			if i < len(parts)-1 {
				part = strings.TrimSuffix(part, seedContinues)
			}
			joined.WriteString(part)
		}
		if joined.String() != input {
			t.Fatal("split changed the input")
		}
	}
}

func TestSeededACPFullAndFollowUp(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, promptLog := setupFakeACP(t)
	opts := agyOptions{NativeModel: "gemini-4-hydrogen"}
	msg := strings.Repeat("参考信息\n", 30000) + "最后一个标记"
	body := turnRequest{Messages: []chatMessage{{Role: "user", Content: mustRawText(t, msg)}}}
	var lastSID string
	for round := 0; round < 2; round++ {
		raw, err := marshalTestTurn(body)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := planACP(Request{Payload: raw}, opts, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if (plan.reuse != nil) != (round == 1) {
			t.Fatalf("unexpected reuse on turn %d", round)
		}
		var deltas strings.Builder
		result, err := runACP(context.Background(), plan, func(s string) error {
			deltas.WriteString(s)
			return nil
		}, nil, nil)
		defer plan.release()
		if err != nil {
			t.Fatal(err)
		}
		if round == 1 && result.ConversationID != lastSID {
			t.Fatal("follow-up changed sessions")
		}
		values := mcpMeasurementValues(t, result.measurements(time.Now()))
		if values["acp.prompt_bytes"] < int64(len(msg)) || values["acp.prompt_parts"] < 3 || values["acp.seed_ms"] < 150 || values["acp.seed_failures"] != 0 {
			t.Fatalf("missing resident prompt measurements on turn %d: %v", round, values)
		}
		lastSID = result.ConversationID
		want := "acp ok (" + result.ConversationID + ")"
		if result.Response != want || deltas.String() != want {
			t.Fatalf("unexpected client-visible output on turn %d", round)
		}
		body.Messages = append(body.Messages, chatMessage{Role: "assistant", Content: mustRawText(t, result.Response)}, chatMessage{Role: "user", Content: mustRawText(t, msg)})
	}
	lines, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(lines), seedContinues[1:]) < 4 {
		t.Fatal("expected at least two intermediate prompts on each turn")
	}
}

func mustRawText(t *testing.T, s string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestACPSeedInterruptAndVersionGate(t *testing.T) {
	cfg, _, _, promptLog := setupFakeACP(t)
	c, err := acquireACP(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	blocks := []acpPromptBlock{{"type": "text", "text": strings.Repeat("x", acpTextBudget+200)}}
	for _, version := range []string{"", "1.5.16"} {
		var stats acpPromptStats
		_, err := prepareACPText(context.Background(), &acpClient{agentVersion: version}, "old", blocks, cfg, &stats)
		var pe *Error
		if !errors.As(err, &pe) || pe.HTTPStatus != 413 || stats.failures != 1 || stats.parts != 0 {
			t.Fatalf("unsupported agent version %q: %v", version, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var interrupted acpPromptStats
	go func() {
		_, err := prepareACPText(ctx, c, "test-session", blocks, cfg, &interrupted)
		done <- err
	}()
	deadline := time.Now().Add(4 * time.Second)
	for {
		if b, _ := os.ReadFile(promptLog); len(b) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("intermediate prompt never arrived")
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if interrupted.failures != 1 || interrupted.parts != 1 {
		t.Fatalf("unexpected cancelled prefix stats: %+v", interrupted)
	}
}

func TestACPSeedWaitsForWriteAndLimitsCancelRetries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	dir, err := guardedWorkdir(false)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	c := &acpClient{
		guardDir: dir,
		writeCh:  make(chan acpWriteReq, 16),
		pending:  make(map[int64]chan acpReply),
		dead:     make(chan struct{}),
	}
	done := make(chan error, 1)
	var stats acpPromptStats
	go func() { done <- sendACPSeed(ctx, c, "seed", "prefix", &stats) }()
	var prompt acpWriteReq
	select {
	case prompt = <-c.writeCh:
	case err := <-done:
		t.Fatalf("premature end of seed: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var request acpMessage
	if err := json.Unmarshal(prompt.data, &request); err != nil || request.Method != "session/prompt" {
		t.Fatal("expected prompt as first frame")
	}
	select {
	case early := <-c.writeCh:
		early.done <- nil
		prompt.done <- nil
		c.dispatch(acpMessage{ID: request.ID, Result: json.RawMessage(`{"stopReason":"cancelled"}`)})
		<-done
		t.Fatal("sent a cancel before the prompt write completed")
	case <-time.After(125 * time.Millisecond):
	}
	prompt.done <- nil
	timer := time.NewTimer(550 * time.Millisecond)
	defer timer.Stop()
	count := 0
	for {
		select {
		case cancelFrame := <-c.writeCh:
			cancelFrame.done <- nil
			count++
		case <-timer.C:
			c.dispatch(acpMessage{ID: request.ID, Result: json.RawMessage(`{"stopReason":"cancelled"}`)})
			if err := <-done; err != nil || count == 0 || count > 4 || stats.cancels != int64(count) {
				t.Fatalf("cancel count %d, error %v", count, err)
			}
			return
		}
	}
}

func TestACPSeedKeepsAttachmentsOnFinalPrompt(t *testing.T) {
	cfg, _, _, promptLog := setupFakeACP(t)
	c, err := acquireACP(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("a", acpTextBudget+50)
	blocks := []acpPromptBlock{
		{"type": "text", "text": text},
		{"type": "image", "mimeType": "image/png", "data": "AQID"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var stats acpPromptStats
	final, err := prepareACPText(ctx, c, "media", blocks, cfg, &stats)
	if err != nil {
		t.Fatal(err)
	}
	if len(final) != 2 || final[1]["data"] != "AQID" || blocks[0]["text"] != text {
		t.Fatal("final media or original prompt was modified")
	}
	if stats.parts != 2 || stats.bytes != int64(len(text)+len(seedContinues)+len(seedContinued)) || stats.failures != 0 {
		t.Fatalf("unexpected split metrics: %+v", stats)
	}
	prefixes, err := os.ReadFile(promptLog)
	if err != nil || len(prefixes) == 0 || strings.Contains(string(prefixes), "AQID") {
		t.Fatalf("invalid media delivery on a prefix, log read error %v", err)
	}
	cfg.MaxPromptBytes = 0
	stats = acpPromptStats{}
	inline, err := prepareACPText(ctx, &acpClient{}, "legacy", blocks, cfg, &stats)
	if err != nil || inline[0]["text"] != text || stats.parts != 1 || stats.bytes != int64(len(text)) || stats.seedTime != 0 {
		t.Fatalf("disabled splitting should send the full inline prompt, error %v", err)
	}
}
