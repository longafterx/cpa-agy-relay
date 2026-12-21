package agy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

type chatMessage struct {
	outputKind string
	Phase      string          `json:"phase,omitempty"`
	Role       string          `json:"role"`
	Name       string          `json:"name,omitempty"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

func addHandoffContext(req *turnRequest) error {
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
	return NewError(CodeRequestScoped, "Continuing on another account requires earlier chat messages or an agy_replay_summary, not just the latest turn.", http.StatusBadRequest)
}

const bridgeReadPolicy = "You have no filesystem, shell, network, or editor tools for this request: do not read files, run commands, or inspect the environment. Answer from the conversation text alone, and never leave the reply empty.\n\n"

func buildChatPrompt(req turnRequest, convID, workdir string) (string, error) {
	return buildChatPromptWithAttachments(req, convID, workdir, nil)
}

// buildChatPromptWithAttachments renders the forwarded prompt and, when attachments
// is non-nil (ACP mode), encodes image/audio/video/file blocks into *attachments.
func buildChatPromptWithAttachments(req turnRequest, convID, workdir string, attachments *[]acpPromptBlock) (string, error) {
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
	if convID != "" && req.directive() == "" && req.promptToolNotice == "" && !req.nativeTools && len(messages) == 1 && (strings.TrimSpace(messages[0].Role) == "" || strings.EqualFold(strings.TrimSpace(messages[0].Role), "user")) && len(req.Tools) == 0 && messages[0].ToolCallID == "" && len(messages[0].ToolCalls) == 0 {
		content, err := messageContent(messages[0].Content, workdir, attachments)
		if err != nil {
			return "", NewError(CodeRequestScoped, fmt.Sprintf("message: %v", err), http.StatusBadRequest)
		}
		if startsWithSlash(content) {
			return "--- message role=user ---\n" + content, nil
		}
		return content, nil
	}

	var b strings.Builder
	b.WriteString(req.directive())
	if convID == "" {
		b.WriteString("You are answering a request forwarded through an OpenAI Responses bridge to the official Antigravity CLI.\n")
		if req.hostedWebSearch {
			b.WriteString("OpenAI-hosted web search is unavailable through this bridge. If the task needs it, explain that limitation.\n")
		}
		b.WriteString("Follow the system and developer instructions in the conversation below, then answer the latest user request. Return only the assistant response.\n")
		if !req.nativeTools {
			b.WriteString(bridgeReadPolicy)
		}
	}
	// An explicit session may have received its previous tool catalog in the prompt.
	if req.nativeTools {
		b.WriteString(mcpInstructions)
		b.WriteString(req.nativeContext)
	}

	// The client-tools contract goes first: agy caps the inline prompt and truncates
	// from the tail, so a trailing instruction block is the first thing to be lost.
	if req.promptToolNotice != "" {
		b.WriteString(req.promptToolNotice)
	} else if req.promptToolUpdate != "" {
		b.WriteString(req.promptToolUpdate)
	} else if len(req.Tools) > 0 && !req.nativeTools {
		if convID != "" {
			b.WriteString(replaceToolInstruction)
		}
		writeToolInstruction(&b, req.Tools, req.requiredTool)
	}

	for i, msg := range messages {
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role == "" {
			role = "user"
		}
		content, err := messageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", NewError(CodeRequestScoped, fmt.Sprintf("message %d: %v", i+1, err), http.StatusBadRequest)
		}

		b.WriteString("--- message ")
		b.WriteString(fmt.Sprintf("%d", i+1))
		b.WriteString(" role=")
		b.WriteString(role)
		if msg.Phase != "" {
			b.WriteString(" phase=" + msg.Phase)
		}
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

const (
	replaceToolInstruction  = "The following client tool contract supersedes any earlier one for this turn.\n"
	requiredToolInstruction = "For this turn you must return a tool call using one of the listed tools.\n"
)

// writeToolInstruction renders the client-side tool calling contract.
func writeToolInstruction(b *strings.Builder, tools []json.RawMessage, required bool) {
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
	b.WriteString("Use valid JSON escaping in arguments. Double literal backslashes (e.g. \\\\x20 for a literal \\x20). Apostrophes need no escape.\n")
	if required {
		b.WriteString(requiredToolInstruction)
	} else {
		b.WriteString("If no tool call is needed, provide your regular assistant response without the ```tool_calls code block.\n")
	}
	b.WriteString("Do not execute local commands for client tools; the client application will run them and return the result.\n\n")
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
			} else if url, ok := block["image_url"].(string); ok {
				imgURL = url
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

			if imgURL == "" {
				releaseAndClearAttachments(attachments)
				return "", fmt.Errorf("an image requires an image URL or inline data")
			} else {
				if attachments != nil {
					imgBlock, err := acpImageBlock(imgURL)
					if err != nil {
						releaseAndClearAttachments(attachments)
						return "", err
					}
					*attachments = append(*attachments, imgBlock)
				}
				parts = append(parts, "[Attached image]")
			}
		case "input_audio", "video_url", "input_video", "file", "input_file":
			if attachments == nil {
				parts = append(parts, "[Attached media]")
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
		case "refusal":
			text, _ := block["refusal"].(string)
			parts = append(parts, text)
		default:
			releaseAndClearAttachments(attachments)
			return "", fmt.Errorf("unsupported content part %q", kind)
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
	return newRetryableError(
		"empty_assistant_response",
		"agy returned no assistant text: it likely executed its own tools instead of answering. Retry the request or switch models.",
		http.StatusBadGateway,
	)
}

// promptTooLargeError marks a request that exceeded max_prompt_bytes when
// max_prompt_action is set to error. Non-retryable at the same payload so
// clients know to compact before retrying.
func promptTooLargeErrorWithContext(promptBytes, limit, msgCount, toolCount int) error {
	if msgCount > 0 || toolCount > 0 {
		return NewError(
			CodeRequestScoped,
			fmt.Sprintf("built prompt is %d bytes (%d messages, %d tools), exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, msgCount, toolCount, limit),
			http.StatusRequestEntityTooLarge,
		)
	}
	return NewError(
		CodeRequestScoped,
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

func displayModel(model string) string {
	if strings.TrimSpace(model) == "" {
		return ProviderID + "/default"
	}
	return model
}
