package plugin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

type chatCompletionRequest struct {
	Model         string            `json:"model"`
	Messages      []chatMessage     `json:"messages"`
	Tools         []json.RawMessage `json:"tools,omitempty"`
	ToolChoice    any               `json:"tool_choice,omitempty"`
	Stream        bool              `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	conversationFields
	nativeTools   bool
	ReplaySummary string `json:"agy_replay_summary,omitempty"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Name       string          `json:"name,omitempty"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

func decodeChatRequest(raw []byte) (chatCompletionRequest, error) {
	var req chatCompletionRequest
	if len(raw) == 0 {
		return req, pError(errorCodeRequestScoped, "chat-completions payload is empty", http.StatusBadRequest)
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, pError(errorCodeRequestScoped, "invalid chat-completions JSON: "+err.Error(), http.StatusBadRequest)
	}
	if len(req.Messages) == 0 {
		return req, pError(errorCodeRequestScoped, "messages must contain at least one message", http.StatusBadRequest)
	}
	return req, nil
}

func addHandoffContext(req *chatCompletionRequest) error {
	if summary := strings.TrimSpace(req.ReplaySummary); summary != "" {
		content, _ := json.Marshal("Summary of the prior conversation:\n" + summary)
		req.Messages = append([]chatMessage{{Role: "user", Content: content}}, req.Messages...)
		return nil
	}
	for _, msg := range req.Messages[:len(req.Messages)-1] {
		if strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
			return nil
		}
	}
	return pError(errorCodeRequestScoped, "Continuing on another account requires earlier chat messages or an agy_replay_summary, not just the latest turn.", http.StatusBadRequest)
}

// bridgeReadPolicy is the v0.3.2 "no file access" boundary. The staged variant is
// used only for the single file this plugin created for the current turn.
const (
	bridgeReadPolicy       = "You have no filesystem, shell, network, or editor tools for this request: do not read files, run commands, or inspect the environment. Answer from the conversation text alone, and never leave the reply empty.\n\n"
	bridgeReadPolicyStaged = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file and nothing else. Answer from it, and never leave the reply empty.\n\n"
)

func buildChatPrompt(req chatCompletionRequest, convID, workdir string) (string, error) {
	return buildChatPromptWithAttachments(req, convID, workdir, false, nil)
}

// buildChatPromptFor renders the forwarded prompt. When staged is true the
// preamble permits reading the single request file that the handoff names.
func buildChatPromptFor(req chatCompletionRequest, convID, workdir string, staged bool) (string, error) {
	return buildChatPromptWithAttachments(req, convID, workdir, staged, nil)
}

// buildChatPromptWithAttachments renders the forwarded prompt and, when attachments
// is non-nil (ACP mode), encodes image/audio/video/file blocks into *attachments.
func buildChatPromptWithAttachments(req chatCompletionRequest, convID, workdir string, staged bool, attachments *[]acpPromptBlock) (string, error) {
	messages := req.Messages
	if convID != "" {
		// When resuming an existing conversation, only include messages after the last
		// assistant response to avoid duplicating history already stored in agy's session.
		lastAssistantIdx := -1
		for i := len(messages) - 1; i >= 0; i-- {
			if strings.EqualFold(strings.TrimSpace(messages[i].Role), "assistant") {
				lastAssistantIdx = i
				break
			}
		}
		if lastAssistantIdx >= 0 && lastAssistantIdx < len(messages)-1 {
			messages = messages[lastAssistantIdx+1:]
		}
	}

	// For a single user message in a resumed conversation without tools, pass the content directly.
	if convID != "" && len(messages) == 1 && (strings.TrimSpace(messages[0].Role) == "" || strings.EqualFold(strings.TrimSpace(messages[0].Role), "user")) && len(req.Tools) == 0 && messages[0].ToolCallID == "" && len(messages[0].ToolCalls) == 0 {
		content, err := messageContent(messages[0].Content, workdir, attachments)
		if err != nil {
			return "", pError(errorCodeRequestScoped, fmt.Sprintf("message: %v", err), http.StatusBadRequest)
		}
		return content, nil
	}

	var b strings.Builder
	if convID == "" {
		b.WriteString("You are answering a request forwarded through an OpenAI-compatible chat-completions bridge to the official Antigravity CLI.\n")
		b.WriteString("Follow the system and developer instructions in the conversation below, then answer the latest user request. Return only the assistant response.\n")
		if req.nativeTools {
			b.WriteString(mcpInstructions)
		} else if staged {
			b.WriteString(bridgeReadPolicyStaged)
		} else {
			b.WriteString(bridgeReadPolicy)
		}
	}

	// The client-tools contract goes first: agy caps the inline prompt and truncates
	// from the tail, so a trailing instruction block is the first thing to be lost.
	if len(req.Tools) > 0 && !req.nativeTools {
		writeToolInstruction(&b, req.Tools)
	}

	for i, msg := range messages {
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role == "" {
			role = "user"
		}
		content, err := messageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", pError(errorCodeRequestScoped, fmt.Sprintf("message %d: %v", i+1, err), http.StatusBadRequest)
		}

		b.WriteString("--- message ")
		b.WriteString(fmt.Sprintf("%d", i+1))
		b.WriteString(" role=")
		b.WriteString(role)
		if msg.Name != "" {
			b.WriteString(" name=")
			b.WriteString(msg.Name)
		}
		if msg.ToolCallID != "" {
			b.WriteString(" tool_call_id=")
			b.WriteString(msg.ToolCallID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			b.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				b.WriteByte('\n')
			}
		}
		if len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" && string(msg.ToolCalls) != "[]" {
			b.WriteString("Prior assistant tool calls:\n")
			b.WriteString(toolcall.CompactJSON(string(msg.ToolCalls)))
			b.WriteByte('\n')
		}
	}

	return b.String(), nil
}

// writeToolInstruction renders the client-side tool calling contract.
func writeToolInstruction(b *strings.Builder, tools []json.RawMessage) {
	b.WriteString("[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]\n")
	b.WriteString("The client application has provided the following tools:\n")
	for _, tool := range tools {
		b.WriteString(toolcall.CompactJSON(string(tool)))
		b.WriteByte('\n')
	}
	if names := toolcall.NamesFromSpecs(tools); len(names) > 0 {
		b.WriteString("\nCall tools by these exact names (case-sensitive), never a paraphrase such as \"Agent\" for \"subagent\": ")
		b.WriteString(strings.Join(names, ", "))
		b.WriteString("\n")
	}
	b.WriteString("\nIf a client tool call is needed, reply ONLY with a JSON block in this exact markdown code fence:\n")
	b.WriteString("```tool_calls\n[\n  {\n    \"name\": \"tool_name\",\n    \"arguments\": { ... }\n  }\n]\n```\n")
	b.WriteString("If no tool call is needed, provide your regular assistant response without the ```tool_calls code block.\n")
	b.WriteString("Do not execute local commands for client tools; the client application will run them and return the result.\n\n")
}

// promptStagingDir returns the staging root. Every turn gets its own directory
// inside it, so one staged prompt can never be listed, replaced, or deleted via a
// predictable name.
func promptStagingDir() string {
	if stagingDirOverride != "" {
		return stagingDirOverride
	}
	return filepath.Join(os.TempDir(), "cliproxy-prompts")
}

// stagingDirOverride lets tests isolate the staging root.
var stagingDirOverride string

// ensurePrivateStagingDir creates the staging root and refuses to use one another
// local user could control. MkdirAll keeps an existing directory's mode and owner,
// so a shared /tmp entry created first by someone else would otherwise be accepted.
func ensurePrivateStagingDir() (string, error) {
	dir := promptStagingDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("staging path %s is not a directory", dir)
	}
	// Privacy is validated per platform: Unix has mode bits and an owner uid, while
	// Windows reports 0777 for every writable directory and relies on ACLs.
	if err := validateStagingDirPrivacy(dir, info); err != nil {
		return "", err
	}
	return dir, nil
}

// writePromptFile stages an oversized prompt in its own private directory and
// returns the file path. The caller removes the directory when the turn ends.
func writePromptFile(prompt string) (string, error) {
	base, err := ensurePrivateStagingDir()
	if err != nil {
		return "", err
	}
	// Sweep directories left behind by a crashed turn.
	if entries, readErr := os.ReadDir(base); readErr == nil {
		for _, entry := range entries {
			if info, statErr := entry.Info(); statErr == nil && time.Since(info.ModTime()) > time.Hour {
				_ = os.RemoveAll(filepath.Join(base, entry.Name()))
			}
		}
	}
	dir, err := os.MkdirTemp(base, "turn-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "prompt.txt")
	// O_EXCL: never follow or reuse a file someone else placed here.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if _, err := file.WriteString(prompt); err != nil {
		_ = file.Close()
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return path, nil
}

// removeStagedPrompt deletes the staged turn directory that holds path.
func removeStagedPrompt(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	dir := filepath.Dir(path)
	// Only clean up directories this plugin created.
	if filepath.Dir(dir) == promptStagingDir() && strings.HasPrefix(filepath.Base(dir), "turn-") {
		_ = os.RemoveAll(dir)
		return
	}
	_ = os.Remove(path)
}

// fileHandoffPrompt is the short inline prompt sent when the request is staged.
func fileHandoffPrompt(path string, promptBytes int) string {
	return fileHandoffPromptFor(path, promptBytes, true)
}

func fileHandoffPromptFor(path string, promptBytes int, hasTools bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: this turn's complete client request (%d bytes) is stored in the file %s .\n", promptBytes, path)
	b.WriteString("Read exactly that one file in full before answering: use your file-reading tool with offset/limit and keep reading until you have consumed every line. Do not read any other file.\n")
	if hasTools {
		b.WriteString("The file begins with a [SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING] block that defines the client's tools, followed by the conversation transcript and the latest user request.\n")
		b.WriteString("Follow those instructions exactly: answer the latest user request, and when a client tool call is required reply ONLY with the fenced tool_calls JSON block described there.\n")
	} else {
		b.WriteString("The file contains the system/developer instructions, the conversation transcript, and the latest user request.\n")
		b.WriteString("Follow those instructions and answer the latest user request directly without leaving the reply empty.\n")
	}
	b.WriteString("Do not modify files, run local commands, or inspect the machine beyond reading that file.\n")
	return b.String()
}

func stageImage(dataURLOrPath string, workdir string) (string, error) {
	dataURLOrPath = strings.TrimSpace(dataURLOrPath)
	if dataURLOrPath == "" {
		return "", fmt.Errorf("empty image URL or path")
	}

	if strings.HasPrefix(dataURLOrPath, "file://") {
		return strings.TrimPrefix(dataURLOrPath, "file://"), nil
	}
	if filepath.IsAbs(dataURLOrPath) {
		if _, err := os.Stat(dataURLOrPath); err == nil {
			return dataURLOrPath, nil
		}
	}

	if strings.HasPrefix(dataURLOrPath, "data:image/") {
		commaIdx := strings.IndexByte(dataURLOrPath, ',')
		if commaIdx < 0 {
			return "", fmt.Errorf("invalid data URL: missing comma")
		}
		header := dataURLOrPath[:commaIdx]
		encodedData := dataURLOrPath[commaIdx+1:]

		subtype := "png"
		if strings.Contains(header, "image/jpeg") || strings.Contains(header, "image/jpg") {
			subtype = "jpg"
		} else if strings.Contains(header, "image/webp") {
			subtype = "webp"
		} else if strings.Contains(header, "image/gif") {
			subtype = "gif"
		}

		rawBytes, err := base64.StdEncoding.DecodeString(encodedData)
		if err != nil {
			return "", fmt.Errorf("failed to decode base64 image: %w", err)
		}

		cacheDir := filepath.Join(os.TempDir(), "cliproxy_images")
		if workdir != "" {
			cacheDir = filepath.Join(workdir, ".cliproxy_cache", "images")
		}
		if err := os.MkdirAll(cacheDir, 0700); err != nil {
			return "", fmt.Errorf("failed to create image cache directory: %w", err)
		}

		hash := sha256.Sum256(rawBytes)
		filename := fmt.Sprintf("img_%s.%s", hex.EncodeToString(hash[:8]), subtype)
		targetPath := filepath.Join(cacheDir, filename)

		if _, err := os.Stat(targetPath); os.IsNotExist(err) {
			if err := os.WriteFile(targetPath, rawBytes, 0600); err != nil {
				return "", fmt.Errorf("failed to write cached image: %w", err)
			}
		}
		return targetPath, nil
	}

	return dataURLOrPath, nil
}

func messageContentText(raw json.RawMessage, workdir string) (string, error) {
	return messageContent(raw, workdir, nil)
}

func messageContent(raw json.RawMessage, workdir string, attachments *[]acpPromptBlock) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}

	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err != nil {
		releaseAndClearAttachments(attachments)
		return "", fmt.Errorf("content must be a string or an array of content blocks")
	}

	var parts []string
	for _, block := range blocks {
		kind, _ := block["type"].(string)
		switch kind {
		case "text", "input_text", "output_text", "":
			if text, ok := block["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		case "image_url", "input_image", "image":
			imgURL := ""
			if imgMap, ok := block["image_url"].(map[string]any); ok {
				imgURL, _ = imgMap["url"].(string)
			} else if srcMap, ok := block["source"].(map[string]any); ok {
				if b64Data, ok := srcMap["data"].(string); ok {
					mediaType, _ := srcMap["media_type"].(string)
					if mediaType == "" {
						mediaType = "image/png"
					}
					imgURL = fmt.Sprintf("data:%s;base64,%s", mediaType, b64Data)
				}
			} else if strURL, ok := block["url"].(string); ok {
				imgURL = strURL
			}

			if imgURL != "" {
				if attachments != nil {
					imgBlock, err := acpImageBlock(imgURL)
					if err != nil {
						releaseAndClearAttachments(attachments)
						return "", err
					}
					*attachments = append(*attachments, imgBlock)
					parts = append(parts, "[Attached image]")
					continue
				}
				stagedPath, err := stageImage(imgURL, workdir)
				if err != nil {
					return "", fmt.Errorf("staging image: %w", err)
				}
				parts = append(parts, fmt.Sprintf("[Attached image: %s (inspect this image file to answer the request)]", stagedPath))
			}
		case "input_audio", "video_url", "input_video", "file", "input_file":
			if attachments == nil {
				continue
			}
			requestKeep := map[string]bool{}
			for _, p := range mediaPathsFromBlocks(*attachments) {
				requestKeep[p] = true
			}
			link, label, err := acpMediaBlock(block, workdir, requestKeep)
			if err != nil {
				releaseAndClearAttachments(attachments)
				return "", err
			}
			*attachments = append(*attachments, link)
			parts = append(parts, fmt.Sprintf("[Attached %s]", label))
		default:
			if text, ok := block["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n"), nil
}

// emptyResponseError marks a turn where agy finished successfully without any
// assistant text. The CLI usually spent that turn running its own built-in
// tools, so the bridge has nothing to forward and an empty completion would make
// clients retry the identical request in a loop. Retryable: a fresh attempt, or
// a fallback model, can still answer.
func emptyResponseError() error {
	return pRetryableError(
		"empty_assistant_response",
		"agy returned no assistant text: it likely executed its own tools instead of answering. Retry the request or switch models.",
		http.StatusBadGateway,
	)
}

func emptyResponseErrorForStaged(stagedBytes int) error {
	return pRetryableError(
		"empty_assistant_response",
		fmt.Sprintf("agy returned no assistant text after staging a %d-byte prompt: agy may have blocked reading the staged temp file (requires agy >= 1.5.14 auto mode or dangerously_skip_permissions: true without sandbox blocking temp reads); you can also set max_prompt_action: error or max_prompt_bytes: 0", stagedBytes),
		http.StatusBadGateway,
	)
}

// promptTooLargeError marks a request that exceeded max_prompt_bytes when
// max_prompt_action is set to error. Non-retryable at the same payload so
// clients know to compact before retrying.
func promptTooLargeError(promptBytes, limit int) error {
	return promptTooLargeErrorWithContext(promptBytes, limit, 0, 0)
}

func promptTooLargeErrorWithContext(promptBytes, limit, msgCount, toolCount int) error {
	if msgCount > 0 || toolCount > 0 {
		return pError(
			errorCodeRequestScoped,
			fmt.Sprintf("built prompt is %d bytes (%d messages, %d tools), exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, msgCount, toolCount, limit),
			http.StatusRequestEntityTooLarge,
		)
	}
	return pError(
		errorCodeRequestScoped,
		fmt.Sprintf("built prompt is %d bytes, exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, limit),
		http.StatusRequestEntityTooLarge,
	)
}

func estimateTokens(text string) int {
	n := utf8.RuneCountInString(text)
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

func makeChatCompletion(requestedModel string, declared []string, result agyResult) ([]byte, error) {
	model := displayModel(requestedModel)
	toolCalls := result.nativeCalls
	isToolCall := len(toolCalls) > 0
	if !result.nativeMCP {
		toolCalls, isToolCall = toolcall.Parse(result.Response, declared, len(declared) > 0)
	}
	if !isToolCall && strings.TrimSpace(result.Response) == "" {
		return nil, emptyResponseError()
	}

	var message map[string]any
	var finishReason string
	if isToolCall {
		finishReason = "tool_calls"
		message = map[string]any{
			"role":       "assistant",
			"content":    nil,
			"tool_calls": toolCalls,
		}
		if result.nativeMCP && result.Response != "" {
			message["content"] = result.Response
		}
	} else {
		finishReason = "stop"
		message = map[string]any{
			"role":    "assistant",
			"content": result.Response,
		}
	}

	payload := map[string]any{
		"id":      newCompletionID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
		"usage": openAIUsage(result.Usage),
	}
	if result.ConversationID != "" {
		payload["conversation_id"] = result.ConversationID
	}
	return json.Marshal(payload)
}

func openAIUsage(usage agyUsage) map[string]any {
	total := usage.TotalTokens
	if total == 0 {
		total = usage.InputTokens + usage.OutputTokens
	}
	out := map[string]any{
		"prompt_tokens":     usage.InputTokens,
		"completion_tokens": usage.OutputTokens,
		"total_tokens":      total,
	}
	if usage.ThinkingTokens > 0 {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": usage.ThinkingTokens}
	}
	if usage.CacheReadTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.CacheReadTokens}
	}
	return out
}

func displayModel(model string) string {
	if strings.TrimSpace(model) == "" {
		return providerID + "/default"
	}
	return model
}

func newCompletionID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return "chatcmpl-agy-" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("chatcmpl-agy-%d", time.Now().UnixNano())
}

// isPathUnder reports whether path is base or below it, comparing cleaned paths.
func isPathUnder(path, base string) bool {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return false
	}
	absPath, absBase = filepath.Clean(absPath), filepath.Clean(absBase)
	if absPath == absBase {
		return true
	}
	return strings.HasPrefix(absPath, absBase+string(filepath.Separator))
}
