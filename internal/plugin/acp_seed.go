package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	acpTextBudget = 112 * 1024
	seedContinues = "\n[This message continues in the next one.]"
	seedContinued = "[Continued from the previous message.]\n"
)

// agy 1.5.17+ keeps user input in the session when its generation is cancelled.
func supportsACPSeeds(version string) bool {
	var major, minor, patch int
	n, _ := fmt.Sscanf(strings.TrimPrefix(version, "v"), "%d.%d.%d", &major, &minor, &patch)
	return n == 3 && (major > 1 || major == 1 && (minor > 5 || minor == 5 && patch >= 17))
}

// The renderers put the entire conversation in the first text block, followed by
// real media blocks. Keep media on the final prompt, where it can be acted on.
func prepareACPText(ctx context.Context, c *acpClient, sid string, blocks []acpPromptBlock, cfg pluginConfig) ([]acpPromptBlock, error) {
	if len(blocks) == 0 || cfg.MaxPromptBytes == 0 {
		return blocks, nil
	}
	text, _ := blocks[0]["text"].(string)
	if len(text) <= acpTextBudget {
		return blocks, nil
	}
	if !supportsACPSeeds(c.agentVersion) {
		return nil, pError(errorCodeRequestScoped, "oversized ACP text requires agy 1.5.17+ for lossless delivery", http.StatusRequestEntityTooLarge)
	}
	c.mu.Lock()
	c.seeding[sid] = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.seeding, sid)
		c.mu.Unlock()
	}()

	parts := splitACPText(text)
	log.Printf("%s: sending %d ACP text bytes in %d prompts", pluginID, len(text), len(parts))
	// No response sink is registered yet: intermediate assistant updates, even
	// if the cancel loses the race, must never become client text or tool calls.
	for _, prefix := range parts[:len(parts)-1] {
		if err := sendACPSeed(ctx, c, sid, prefix); err != nil {
			return nil, err
		}
	}
	// A late session-scoped cancel must not stop the final prompt.
	select {
	case <-time.After(150 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	final := append([]acpPromptBlock(nil), blocks...)
	final[0] = acpPromptBlock{"type": "text", "text": parts[len(parts)-1]}
	return final, nil
}

func splitACPText(text string) []string {
	parts := []string{}
	prefix := ""
	for len(prefix)+len(text) > acpTextBudget {
		end := acpTextBudget - len(prefix) - len(seedContinues)
		for !utf8.RuneStart(text[end]) {
			end--
		}
		if nl := strings.LastIndexByte(text[:end], '\n'); nl >= 3*end/4 {
			end = nl + 1
		}
		parts = append(parts, prefix+text[:end]+seedContinues)
		text = text[end:]
		prefix = seedContinued
	}
	return append(parts, prefix+text)
}

func sendACPSeed(ctx context.Context, c *acpClient, sid, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, reply, err := c.beginCall(ctx, "session/prompt", map[string]any{
		"sessionId": sid, "prompt": []acpPromptBlock{{"type": "text", "text": text}},
	})
	if err != nil {
		return err
	}
	// A cancel can arrive before agy starts generation. Retry with backoff:
	// every notification starts real cancellation work inside the language server.
	delay := 100 * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case out := <-reply:
			if out.err != nil {
				return out.err
			}
			var result struct{ StopReason string }
			if err := json.Unmarshal(out.result, &result); err != nil {
				return err
			}
			switch result.StopReason {
			case "cancelled", "end_turn":
				return nil
			default:
				return fmt.Errorf("agy did not accept ACP prefix: stopReason %q", result.StopReason)
			}
		case <-timer.C:
			c.notify("session/cancel", map[string]any{"sessionId": sid})
			delay = min(2*delay, 4*time.Second)
			timer.Reset(delay)
		case <-ctx.Done():
			c.forget(id)
			c.notify("session/cancel", map[string]any{"sessionId": sid})
			return ctx.Err()
		}
	}
}
