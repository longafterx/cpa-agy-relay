package agy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

type agyUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
	TotalTokens     int `json:"total_tokens"`
}

type agyResult struct {
	prompt           acpPromptStats
	trace            *mcpTrace
	window           *acpWindow
	historyReused    int
	checkpoint       *mcpCheckpoint
	unknownReasoning bool
	incomplete       bool
	identities       map[string]toolIdentity
	nativeMCP        bool
	toolCalls        []toolcall.Call
	ConversationID   string   `json:"conversation_id"`
	Status           string   `json:"status"`
	Response         string   `json:"response"`
	Usage            agyUsage `json:"usage"`
}

type agyOptions struct {
	NativeModel     string
	ConversationID  string
	ReasoningEffort string
	HasTools        bool
}

type effortSuffixSpec struct {
	suffix    string
	canonical string
	label     string
}

// Ordered longest-suffix-first so multi-part suffixes like -extra-high and -x-high
// match before -high.
var effortDashSuffixes = []effortSuffixSpec{
	{suffix: "-extra-high", canonical: "xhigh", label: " (XHigh)"},
	{suffix: "-medium", canonical: "medium", label: " (Medium)"},
	{suffix: "-x-high", canonical: "xhigh", label: " (XHigh)"},
	{suffix: "-xhigh", canonical: "xhigh", label: " (XHigh)"},
	{suffix: "-high", canonical: "high", label: " (High)"},
	{suffix: "-low", canonical: "low", label: " (Low)"},
	{suffix: "-med", canonical: "medium", label: " (Medium)"},
	{suffix: "-max", canonical: "max", label: " (Max)"},
}

var effortParenLabels = []string{
	"(extra-high)", "(extra high)", "(x-high)", "(xhigh)",
	"(high)", "(medium)", "(med)", "(low)", "(max)", "(thinking)",
}

func stripEffortLabel(label string) string {
	cleaned := strings.TrimSpace(label)
	lower := strings.ToLower(cleaned)
	for _, suffix := range effortParenLabels {
		if strings.HasSuffix(lower, suffix) {
			return strings.TrimSpace(cleaned[:len(cleaned)-len(suffix)])
		}
	}
	return cleaned
}

func humanizeModelName(slug string) string {
	raw := strings.TrimSpace(slug)
	if raw == "" {
		return ""
	}
	if raw == "default" {
		return "Antigravity CLI (default model)"
	}

	effortSuffix := ""
	clean := raw
	if base, _, label := splitEffortSuffix(raw); label != "" {
		clean = base
		effortSuffix = label
	} else {
		lower := strings.ToLower(raw)
		for _, suffix := range []string{"-thinking", "-thought"} {
			if strings.HasSuffix(lower, suffix) {
				effortSuffix = " (Thinking)"
				clean = raw[:len(raw)-len(suffix)]
				break
			}
		}
	}

	parts := strings.Split(clean, "-")
	var formatted []string
	for i, part := range parts {
		pLower := strings.ToLower(part)
		switch pLower {
		case "gpt":
			formatted = append(formatted, "GPT")
		case "oss":
			formatted = append(formatted, "OSS")
		case "gemini":
			formatted = append(formatted, "Gemini")
		case "claude":
			formatted = append(formatted, "Claude")
		case "sonnet":
			formatted = append(formatted, "Sonnet")
		case "opus":
			formatted = append(formatted, "Opus")
		case "haiku":
			formatted = append(formatted, "Haiku")
		case "flash":
			formatted = append(formatted, "Flash")
		case "pro":
			formatted = append(formatted, "Pro")
		case "ultra":
			formatted = append(formatted, "Ultra")
		default:
			if len(pLower) > 1 && pLower[len(pLower)-1] == 'b' && isDigits(pLower[:len(pLower)-1]) {
				formatted = append(formatted, strings.ToUpper(part))
			} else if isDigits(part) && i > 0 && isDigits(parts[i-1]) && len(formatted) > 0 {
				formatted[len(formatted)-1] = formatted[len(formatted)-1] + "." + part
			} else {
				r := []rune(part)
				if len(r) > 0 {
					r[0] = unicode.ToUpper(r[0])
					formatted = append(formatted, string(r))
				}
			}
		}
	}

	res := strings.Join(formatted, " ")
	res = strings.ReplaceAll(res, "GPT OSS", "GPT-OSS")
	return res + effortSuffix
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func splitEffortSuffix(model string) (base, effort, label string) {
	trimmed := strings.TrimSpace(model)
	lower := strings.ToLower(trimmed)
	for _, spec := range effortDashSuffixes {
		if strings.HasSuffix(lower, spec.suffix) && len(trimmed) > len(spec.suffix) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(spec.suffix)]), spec.canonical, spec.label
		}
	}
	return trimmed, "", ""
}

func splitColonEffortSuffix(model string) (base, effort string) {
	trimmed := strings.TrimSpace(model)
	colon := strings.LastIndexByte(trimmed, ':')
	if colon <= 0 {
		return trimmed, ""
	}
	candidate := trimmed[colon+1:]
	if strings.ContainsAny(candidate, " \t") {
		return trimmed, ""
	}
	if eff := normalizeEffort(candidate); eff != "" {
		return strings.TrimSpace(trimmed[:colon]), eff
	}
	return trimmed, ""
}

func extractEffortSuffix(model string) string {
	_, effort, _ := splitEffortSuffix(model)
	return effort
}

func stripEffortSuffix(model string) string {
	base, _, _ := splitEffortSuffix(model)
	return base
}

func supportsEffort(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	lower = strings.TrimPrefix(lower, "antigravity/")
	lower = strings.TrimPrefix(lower, ProviderID+"/")
	if lower == "" || lower == "default" {
		return true
	}
	if strings.HasPrefix(lower, "claude-") {
		return false
	}
	// agy rejects --effort for the orchestrator models ("--effort is not supported").
	if strings.HasPrefix(lower, "gemini-pro-orchestrator") {
		return false
	}
	return true
}

func defaultEffortForModel(model string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	lower = strings.TrimPrefix(lower, "antigravity/")
	lower = strings.TrimPrefix(lower, ProviderID+"/")
	if strings.HasPrefix(lower, "gpt-oss-") {
		return "medium"
	}
	if strings.HasPrefix(lower, "gemini-") {
		return "high"
	}
	return ""
}

func parseExecutionOptions(req Request, cfg Config) (agyOptions, string) {
	chatReq, _ := req.readTurn()

	requestedModel := strings.TrimSpace(req.Model)
	if requestedModel == "" {
		requestedModel = strings.TrimSpace(chatReq.Model)
	}

	effort := ""
	// 1. CLIProxyAPI thinking suffix (e.g. model(high)). The host normally moves it into
	// reasoning.effort itself, but passes it through for models it has no metadata for.
	if open := strings.LastIndex(requestedModel, "("); open > 0 && strings.HasSuffix(requestedModel, ")") {
		effort = normalizeEffort(requestedModel[open+1 : len(requestedModel)-1])
		requestedModel = strings.TrimSpace(requestedModel[:open])
	}

	// 2. Check explicit model colon suffix override :low, :medium, :med, :high, :xhigh, :max (e.g. model:xhigh)
	if base, colonEffort := splitColonEffortSuffix(requestedModel); colonEffort != "" {
		if effort == "" {
			effort = colonEffort
		}
		requestedModel = base
	}

	// 3. Split model name: if model has a reasoning effort suffix (e.g. -high, -medium, -low),
	// split the last part into reasoning effort and strip it to the base model name.
	modelEffort := extractEffortSuffix(requestedModel)
	if modelEffort != "" {
		if effort == "" {
			effort = modelEffort
		}
		requestedModel = stripEffortSuffix(requestedModel)
	}

	// 4. Fallback: Check chatReq.ReasoningEffort from request payload
	if effort == "" && chatReq.ReasoningEffort != "" {
		effort = normalizeEffort(chatReq.ReasoningEffort)
	}

	// 5. Fallback: Check request headers (X-AGY-Effort, X-Reasoning-Effort)
	if effort == "" && req.Headers != nil {
		if val := req.Headers.Get("X-AGY-Effort"); val != "" {
			effort = normalizeEffort(val)
		} else if val := req.Headers.Get("X-Reasoning-Effort"); val != "" {
			effort = normalizeEffort(val)
		}
	}

	// 6. Fallback: Check request metadata (reasoning_effort, effort)
	if effort == "" && req.Metadata != nil {
		if val, ok := req.Metadata["reasoning_effort"].(string); ok && val != "" {
			effort = normalizeEffort(val)
		} else if val, ok := req.Metadata["effort"].(string); ok && val != "" {
			effort = normalizeEffort(val)
		}
	}

	// 7. Fallback: Check config default if specified
	if effort == "" && cfg.DefaultReasoningEffort != "" {
		effort = cfg.DefaultReasoningEffort
	}

	// 8. Fallback: If the model requires an effort flag but none was provided, use model default fallback
	if effort == "" {
		effort = defaultEffortForModel(requestedModel)
	}

	// If the model does not support reasoning effort (e.g. claude-*), clear effort
	if !supportsEffort(requestedModel) {
		effort = ""
	}

	return agyOptions{
		ConversationID:  requestConversationID(chatReq.conversationFields, req.Headers, req.Metadata),
		ReasoningEffort: effort,
		HasTools:        len(chatReq.Tools) > 0,
	}, requestedModel
}

func normalizeEffort(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "low":
		return "low"
	case "medium", "med":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "x-high", "x_high", "extra-high", "extra_high", "extra high":
		return "xhigh"
	case "max":
		return "max"
	default:
		return ""
	}
}

func requestTimeout(cfg Config) time.Duration {
	d, err := time.ParseDuration(cfg.RequestTimeout)
	if err != nil || d <= 0 {
		d = 30 * time.Minute
	}
	return d
}

// agyStructuredError is the machine-readable "AGY_ERROR: {...}" line agy writes to stderr.
type agyStructuredError struct {
	ShortError string `json:"short_error"`
	Status     string `json:"status"`
	ErrorCode  int    `json:"error_code"`
	Retryable  bool   `json:"retryable"`
}

const agyErrorPrefix = "AGY_ERROR:"

// splitAgyStderr separates the last structured AGY_ERROR line from the human-readable stderr text.
func splitAgyStderr(stderr string) (agyStructuredError, bool, string) {
	var structured agyStructuredError
	found := false
	var text []string
	for _, line := range strings.Split(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, agyErrorPrefix); ok {
			var parsed agyStructuredError
			if json.Unmarshal([]byte(strings.TrimSpace(rest)), &parsed) == nil {
				structured = parsed
				found = true
			}
			continue
		}
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "error:"))
		if trimmed != "" {
			text = append(text, trimmed)
		}
	}
	return structured, found, strings.Join(text, "\n")
}

func classifyAgyError(err error, stderr string) error {
	structured, hasStructured, stderrText := splitAgyStderr(stderr)

	// "exit status N" says nothing useful when agy explained itself on stderr.
	var exitErr *exec.ExitError
	errText := errorString(err)
	if errors.As(err, &exitErr) && (stderrText != "" || hasStructured) {
		errText = ""
	}
	if errText != "" && strings.Contains(stderrText, strings.TrimSpace(errText)) {
		errText = ""
	}
	msg := strings.TrimSpace(strings.Join([]string{errText, stderrText}, "\n"))
	if msg == "" && hasStructured {
		msg = structured.ShortError
	}
	lower := strings.ToLower(msg)

	if errors.Is(err, exec.ErrNotFound) || strings.Contains(lower, "executable file not found") || strings.Contains(lower, "no such file or directory") && strings.Contains(lower, "agy") {
		return NewError("agy_not_found", "official Antigravity CLI executable was not found; install agy or set binary_path", http.StatusServiceUnavailable)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return newRetryableError("agy_timeout", "Antigravity CLI did not finish before the command timeout", http.StatusGatewayTimeout)
	}

	if hasStructured {
		switch {
		case structured.Status == "RESOURCE_EXHAUSTED" || structured.ErrorCode == http.StatusTooManyRequests:
			markLimitsStale()
			return &Error{Code: "agy_rate_limit", Message: nonEmpty(msg, "Antigravity quota or rate limit reached"), HTTPStatus: http.StatusTooManyRequests, Retryable: structured.Retryable}
		case structured.Status == "UNAUTHENTICATED" || structured.ErrorCode == http.StatusUnauthorized:
			return NewError("agy_authentication_error", nonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
		case structured.Status == "PERMISSION_DENIED" || structured.ErrorCode == http.StatusForbidden:
			return NewError("agy_permission_denied", nonEmpty(msg, "Antigravity denied the request"), http.StatusForbidden)
		case structured.Status == "DEADLINE_EXCEEDED":
			return &Error{Code: "agy_timeout", Message: nonEmpty(msg, "Antigravity CLI timeout reached"), HTTPStatus: http.StatusGatewayTimeout, Retryable: structured.Retryable}
		case structured.ErrorCode >= 500 && structured.ErrorCode <= 599:
			return &Error{Code: "agy_upstream_error", Message: nonEmpty(msg, "Antigravity upstream error"), HTTPStatus: http.StatusBadGateway, Retryable: structured.Retryable}
		}
	}

	switch {
	case strings.Contains(lower, "quota"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "too many requests"), strings.Contains(lower, "resource_exhausted"):
		markLimitsStale()
		return newRetryableError("agy_rate_limit", nonEmpty(msg, "Antigravity quota or rate limit reached"), http.StatusTooManyRequests)
	case strings.Contains(lower, "invalid --effort"), (strings.Contains(lower, "has no ") && strings.Contains(lower, " effort")), strings.Contains(lower, "--effort is not supported"):
		return NewError(CodeRequestScoped, nonEmpty(msg, "Antigravity model does not support the requested reasoning effort"), http.StatusBadRequest)
	case strings.Contains(lower, "invalid model selection"), strings.Contains(lower, "model") && (strings.Contains(lower, "not found") || strings.Contains(lower, "unknown") || strings.Contains(lower, "not recognized")):
		return NewError(errorCodeModelNotFound, nonEmpty(msg, "Antigravity model not found"), http.StatusNotFound)
	case strings.Contains(lower, "sign in"), strings.Contains(lower, "login"), strings.Contains(lower, "authenticate"), strings.Contains(lower, "credential"):
		return NewError("agy_authentication_error", nonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
	default:
		return &Error{Code: "agy_execution_error", Message: nonEmpty(msg, "Antigravity CLI execution failed"), HTTPStatus: http.StatusBadGateway, Retryable: hasStructured && structured.Retryable}
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func nonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return fallback
}
