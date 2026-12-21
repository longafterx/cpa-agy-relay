package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testMediaBlocks = `
	{"type":"input_file","filename":"doc.pdf","file_data":"JVBERi0xLjQK"},
	{"type":"input_audio","input_audio":{"format":"wav","data":"UklGRgAAAABXQVZF"}},
	{"type":"input_video","video_url":"data:video/mp4;base64,AAAAGGZ0eXBtcDQy"}`

func setupAttachmentACP(t *testing.T, audio, embedded bool) (Config, string) {
	t.Helper()
	cfg, _, _, log := setupFakeACP(t)
	cfg.ACPToolTransport = "prompt"
	caps := fmt.Sprintf(`"agentCapabilities":{"promptCapabilities":{"audio":%t,"embeddedContext":%t}},`, audio, embedded)
	stub := strings.Replace(fakeACPAgy, `"agentInfo":`, caps+`"agentInfo":`, 1)
	if err := os.WriteFile(cfg.BinaryPath, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	return cfg, log
}

func TestACPNegotiatedAttachments(t *testing.T) {
	for _, tc := range []struct {
		name            string
		audio, embedded bool
	}{
		{"legacy", false, false}, {"audio", true, false}, {"embedded", false, true}, {"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, log := setupAttachmentACP(t, tc.audio, tc.embedded)
			payload := []byte(`{"input":[{"role":"user","content":[{"type":"input_text","text":"inspect"},` + testMediaBlocks + `]}]}`)
			if _, err := executeNonStreamACP(Request{Payload: payload}, cfg, agyOptions{NativeModel: "gemini-4-hydrogen-xhigh"}); err != nil {
				t.Fatal(err)
			}
			wire, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			var msg struct {
				Params struct {
					Prompt []struct {
						Type, MimeType, Data, URI string
						Resource                  struct{ Blob, MimeType, URI string }
					}
				}
			}
			if err := json.Unmarshal(wire, &msg); err != nil {
				t.Fatal(err)
			}
			parts := msg.Params.Prompt
			if len(parts) != 4 || parts[0].Type != "text" {
				t.Fatalf("unexpected prompt: %s", wire)
			}
			for i, want := range []struct{ mime, data string }{{"application/pdf", "JVBERi0xLjQK"}, {"audio/wav", "UklGRgAAAABXQVZF"}, {"video/mp4", "AAAAGGZ0eXBtcDQy"}} {
				part := parts[i+1]
				switch {
				case i == 1 && tc.audio:
					if part.Type != "audio" || part.MimeType != want.mime || part.Data != want.data {
						t.Fatalf("audio: %+v", part)
					}
				case i != 1 && tc.embedded:
					if part.Type != "resource" || part.Resource.MimeType != want.mime || part.Resource.Blob != want.data || part.Resource.URI == "" {
						t.Fatalf("resource: %+v", part)
					}
				default:
					if part.Type != "resource_link" || part.MimeType != want.mime || !strings.HasPrefix(part.URI, "file://") {
						t.Fatalf("legacy: %+v", part)
					}
				}
			}
		})
	}
}

func TestACPStagedAttachmentIntegrity(t *testing.T) {
	path, err := stageMedia([]byte("original"), "application/pdf", "", t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseMediaRefs([]string{path})
	if _, err := readStagedMedia(context.Background(), path, 7); err == nil || AsError(err).HTTPStatus != 413 {
		t.Fatalf("aggregate limit: %v", err)
	}
	if err := os.WriteFile(path, []byte("modified"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readStagedMedia(context.Background(), path, 8); err == nil {
		t.Fatal("accepted changed attachment")
	}
}

func TestACPAttachmentPreflight(t *testing.T) {
	for _, transport := range []string{"prompt", "mcp"} {
		t.Run(transport, func(t *testing.T) {
			var cfg Config
			var log string
			opts := agyOptions{HasTools: true}
			if transport == "mcp" {
				cfg, _ = setupMCPAndPromptAgents(t)
				log = filepath.Join(cfg.Workdir, "native-prompts")
				t.Setenv("CPA_TEST_MCP_HISTORY", log)
			} else {
				cfg, log = setupAttachmentACP(t, true, true)
				first, err := executeNonStreamACP(Request{Payload: []byte(`{"input":"initial turn"}`)}, cfg, agyOptions{})
				if err != nil {
					t.Fatal(err)
				}
				opts.ConversationID = first.ConversationID
			}
			if err := os.WriteFile(log, nil, 0600); err != nil {
				t.Fatal(err)
			}
			request := func(text string) Request {
				return Request{Payload: []byte(fmt.Sprintf(`{"input":[{"role":"user","content":[
					{"type":"input_text","text":%q},%s]}],"tools":[%s]}`, text, testMediaBlocks, fallbackTool("lookup", "private_schema_marker")))}
			}
			req := request(strings.Repeat("x", acpTextBudget+1))
			plan, err := planACP(req, opts, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer plan.release()
			if transport == "mcp" {
				if _, err = plan.ensureFull(); err != nil {
					t.Fatal(err)
				}
			} else if plan.reuse == nil {
				t.Fatal("expected a live continuation")
			}
			if len(plan.mediaRefs) != 3 {
				t.Fatalf("expected three staged attachments, got %d", len(plan.mediaRefs))
			}
			if err = os.WriteFile(plan.mediaRefs[0], []byte("modified!"), 0600); err != nil {
				t.Fatal(err)
			}
			started := false
			start := func() { started = true }
			if transport == "mcp" {
				_, err = plan.executeNativeMCP(context.Background(), req, nil, start)
			} else {
				_, err = runACP(context.Background(), plan, nil, start, nil)
			}
			plan.release()
			if err == nil || AsError(err).Code != CodeRequestScoped {
				t.Errorf("expected a request-scoped attachment error, got %v", err)
			}
			info, err := os.Stat(log)
			if err != nil {
				t.Fatal(err)
			}
			if started || info.Size() != 0 {
				t.Errorf("rejected attachment started a prompt or sent text: started=%t, bytes=%d", started, info.Size())
			}

			result, err := executeNonStreamACP(request("retry"), cfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			if transport == "mcp" && !result.nativeMCP || transport == "prompt" && result.ConversationID != opts.ConversationID {
				t.Fatal("retry did not use the expected session or transport")
			}
			wire, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range []string{`"blob":"JVBERi0xLjQK"`, `"data":"UklGRgAAAABXQVZF"`, `"blob":"AAAAGGZ0eXBtcDQy"`} {
				if !bytes.Contains(wire, []byte(item)) {
					t.Errorf("missing attachment %s on retry", item)
				}
			}
		})
	}
}

func TestACPRepeatedAttachmentBudget(t *testing.T) {
	const size = 1 << 20
	path, err := stageMedia(make([]byte, size), "application/pdf", "", t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseMediaRefs([]string{path})
	link := acpPromptBlock{"type": "resource_link", "mimeType": "application/pdf", "uri": "file://" + path}
	blocks := make([]acpPromptBlock, acpMediaCacheMaxBytes/size+1)
	for i := range blocks {
		blocks[i] = link
	}
	caps := acpPromptCapabilities{EmbeddedContext: true}
	if _, err := caps.encodeMedia(context.Background(), blocks[:len(blocks)-1]); err != nil {
		t.Fatalf("exactly 256 MiB should be accepted: %v", err)
	}
	if _, err := caps.encodeMedia(context.Background(), blocks); err == nil || AsError(err).HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("repeated attachments should exceed the prompt limit: %v", err)
	}
	if blocks[0]["type"] != "resource_link" {
		t.Fatal("changed the replay plan")
	}
	if _, err := readStagedMedia(context.Background(), path, size); err != nil {
		t.Fatalf("budget rejection invalidated valid media: %v", err)
	}
}

func TestACPStagedMediaMissing(t *testing.T) {
	dir := t.TempDir()
	_, err := readStagedMedia(context.Background(), filepath.Join(dir, "missing.pdf"), 10)
	if err == nil || AsError(err).Code != CodeRequestScoped || strings.Contains(err.Error(), dir) {
		t.Fatalf("expected a path-free request error, got %v", err)
	}
}

func TestACPAttachmentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	caps := acpPromptCapabilities{EmbeddedContext: true}
	link := acpPromptBlock{"type": "resource_link", "mimeType": "application/pdf", "uri": "file://" + filepath.Join(t.TempDir(), "missing.pdf")}
	if _, err := caps.encodeMedia(ctx, []acpPromptBlock{link}); err != context.Canceled {
		t.Fatalf("cancelled prompt accessed the attachment: %v", err)
	}
}

func TestACPStagedMediaReplacementWithActiveReaders(t *testing.T) {
	dir := t.TempDir()
	original := []byte("original")
	stage := func() string {
		path, err := stageMedia(original, "application/pdf", "", dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := stage()
	old, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readStagedMedia(context.Background(), path, len(original)); err == nil {
		t.Fatal("accepted corrupt media")
	}
	// A second request supplies valid data while the first still holds its reference.
	fresh := stage()
	// A late failure from a reader of the old file must not evict the replacement.
	invalidateStagedMedia(path, old)
	releaseMediaRefs([]string{path, fresh})
	if data, err := os.ReadFile(fresh); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("replacement lost: %v, %q", err, data)
	}
}
