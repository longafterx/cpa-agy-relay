package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode"
)

type agyUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
	TotalTokens     int `json:"total_tokens"`
}

type agyResult struct {
	nativeMCP       bool
	nativeCalls     []openAIToolCall
	ConversationID  string   `json:"conversation_id"`
	Status          string   `json:"status"`
	Response        string   `json:"response"`
	Error           string   `json:"error"`
	DurationSeconds float64  `json:"duration_seconds"`
	NumTurns        int      `json:"num_turns"`
	Usage           agyUsage `json:"usage"`
}

type agyStreamEvent struct {
	Event          string `json:"event"`
	Message        string `json:"message"`
	ConversationID string `json:"conversation_id,omitempty"`
	StepUpdate     struct {
		StepIndex int    `json:"step_index"`
		StepType  string `json:"step_type"`
		State     string `json:"state"`
		TextDelta string `json:"text_delta"`
	} `json:"step_update"`
	Result *agyResult `json:"result"`

	// Some older builds can emit a terminal result without an event wrapper.
	Status   string   `json:"status"`
	Response string   `json:"response"`
	Error    string   `json:"error"`
	Usage    agyUsage `json:"usage"`
}

type agyOptions struct {
	NativeModel     string
	OutputFormat    string
	ConversationID  string
	ReasoningEffort string
	HasTools        bool
}

type processRegistry struct {
	sync.Mutex
	cmds map[*exec.Cmd]struct{}
}

var activeProcesses = processRegistry{cmds: make(map[*exec.Cmd]struct{})}

func (r *processRegistry) add(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	r.Lock()
	r.cmds[cmd] = struct{}{}
	r.Unlock()
}

func (r *processRegistry) remove(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	r.Lock()
	delete(r.cmds, cmd)
	r.Unlock()
}

func (r *processRegistry) killAll() {
	r.Lock()
	cmds := make([]*exec.Cmd, 0, len(r.cmds))
	for cmd := range r.cmds {
		cmds = append(cmds, cmd)
	}
	r.Unlock()
	for _, cmd := range cmds {
		killProcessTree(cmd)
	}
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
	lower = strings.TrimPrefix(lower, providerID+"/")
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
	lower = strings.TrimPrefix(lower, providerID+"/")
	if strings.HasPrefix(lower, "gpt-oss-") {
		return "medium"
	}
	if strings.HasPrefix(lower, "gemini-") {
		return "high"
	}
	return ""
}

func resolveExecutionOptions(req rpcExecutorRequest, cfg pluginConfig) agyOptions {
	return resolveExecutionOptionsWithDiscovery(req, cfg, true)
}

func resolveExecutionOptionsWithDiscovery(req rpcExecutorRequest, cfg pluginConfig, discover bool) agyOptions {
	opts, requestedModel := parseExecutionOptions(req, cfg)
	opts.NativeModel = resolveNativeModelWithDiscovery(requestedModel, cfg, discover)
	return opts
}

func parseExecutionOptions(req rpcExecutorRequest, cfg pluginConfig) (agyOptions, string) {
	var chatReq chatCompletionRequest
	_ = json.Unmarshal(req.Payload, &chatReq)

	requestedModel := strings.TrimSpace(req.Model)
	if requestedModel == "" {
		requestedModel = strings.TrimSpace(chatReq.Model)
	}

	effort := ""
	// 1. CLIProxyAPI thinking suffix (e.g. model(high)). The host normally moves it into
	// reasoning_effort itself, but passes it through for models it has no metadata for.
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

func agyArgs(cfg pluginConfig, opts agyOptions) []string {
	outputFormat := opts.OutputFormat
	if outputFormat == "" {
		outputFormat = "json"
	}
	// Client prompts are untrusted text: never let a leading "/" expand into an agy
	// slash command or skill (e.g. "/usage", plugin commands).
	args := []string{"--output-format", outputFormat, "--print-timeout", cfg.PrintTimeout, "--disable-slash-commands"}
	if cfg.DangerouslySkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if cfg.Sandbox {
		args = append(args, "--sandbox")
	}
	model := strings.TrimSpace(opts.NativeModel)
	effort := strings.TrimSpace(opts.ReasoningEffort)

	// Guard against conflicting model and effort flags (e.g. --model gemini-3.8-flash-high --effort low).
	// If the model name already specifies an effort suffix and effort differs, strip the suffix
	// so the base model is used with the desired effort flag.
	modelEffort := extractEffortSuffix(model)
	if modelEffort != "" && effort != "" && modelEffort != effort {
		model = stripEffortSuffix(model)
	}

	if model != "" {
		args = append(args, "--model", model)
	}
	if strings.TrimSpace(opts.ConversationID) != "" {
		args = append(args, "--conversation", strings.TrimSpace(opts.ConversationID))
	}
	if effort != "" && supportsEffort(model) {
		args = append(args, "--effort", effort)
	}
	return args
}

func commandTimeout(cfg pluginConfig) time.Duration {
	d, err := time.ParseDuration(cfg.PrintTimeout)
	if err != nil || d <= 0 {
		d = 30 * time.Minute
	}
	return d + 30*time.Second
}

func newAgyCommand(ctx context.Context, cfg pluginConfig, opts agyOptions, prompt string) (*exec.Cmd, error) {
	if err := validateBinaryPath(cfg.BinaryPath); err != nil {
		return nil, pError("invalid_binary", err.Error(), http.StatusBadRequest)
	}
	binPath := resolveBinaryPath(cfg.BinaryPath)
	cmd := exec.CommandContext(ctx, binPath, agyArgs(cfg, opts)...)
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	applyAccountEnv(cmd, cfg)
	configureSysProcAttr(cmd)
	cmd.Stdin = strings.NewReader(prompt)
	return cmd, nil
}

func runAgyJSON(cfg pluginConfig, opts agyOptions, prompt string) (agyResult, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout(cfg))
	defer cancel()

	opts.OutputFormat = "json"
	cmd, err := newAgyCommand(ctx, cfg, opts, prompt)
	if err != nil {
		return agyResult{}, "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return agyResult{}, stderr.String(), classifyAgyError(err, stderr.String())
	}
	activeProcesses.add(cmd)
	errWait := cmd.Wait()
	activeProcesses.remove(cmd)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return agyResult{}, stderr.String(), classifyAgyError(ctx.Err(), stderr.String())
	}

	result, errParse := parseAgyJSONOutput(stdout.Bytes())
	if errParse != nil {
		if errWait != nil {
			return agyResult{}, stderr.String(), classifyAgyError(errWait, stderr.String())
		}
		return agyResult{}, stderr.String(), pError("invalid_upstream_response", "agy returned invalid JSON: "+errParse.Error(), http.StatusBadGateway)
	}

	if !strings.EqualFold(result.Status, "SUCCESS") {
		msg := strings.TrimSpace(result.Error)
		if msg == "" {
			msg = strings.TrimSpace(stderr.String())
		}
		if msg == "" {
			msg = "Antigravity CLI ended with status " + result.Status
		}
		return result, stderr.String(), classifyAgyError(errors.New(msg), stderr.String())
	}
	if errWait != nil {
		return result, stderr.String(), classifyAgyError(errWait, stderr.String())
	}
	return result, stderr.String(), nil
}

func parseAgyJSONOutput(raw []byte) (agyResult, error) {
	trimmed := bytes.TrimSpace(raw)
	var result agyResult
	if len(trimmed) == 0 {
		return result, fmt.Errorf("empty stdout")
	}
	if json.Unmarshal(trimmed, &result) == nil && result.Status != "" {
		return result, nil
	}

	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		result = agyResult{}
		if err := json.Unmarshal(line, &result); err == nil && result.Status != "" {
			return result, nil
		}
	}
	return agyResult{}, fmt.Errorf("no terminal result object found")
}

// agyStructuredError is the machine-readable "AGY_ERROR: {...}" line agy writes to stderr.
type agyStructuredError struct {
	ShortError string `json:"short_error"`
	Status     string `json:"status"`
	ErrorCode  int    `json:"error_code"`
	Retryable  bool   `json:"retryable"`
	Reason     string `json:"reason"`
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
		return pError("agy_not_found", "official Antigravity CLI executable was not found; install agy or set binary_path", http.StatusServiceUnavailable)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return pRetryableError("agy_timeout", "Antigravity CLI did not finish before the command timeout", http.StatusGatewayTimeout)
	}

	if hasStructured {
		switch {
		case structured.Status == "RESOURCE_EXHAUSTED" || structured.ErrorCode == http.StatusTooManyRequests:
			markLimitsStale()
			return &pluginError{Code: "agy_rate_limit", Message: nonEmpty(msg, "Antigravity quota or rate limit reached"), HTTPStatus: http.StatusTooManyRequests, Retryable: structured.Retryable}
		case structured.Status == "UNAUTHENTICATED" || structured.ErrorCode == http.StatusUnauthorized:
			return pError("agy_authentication_error", nonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
		case structured.Status == "PERMISSION_DENIED" || structured.ErrorCode == http.StatusForbidden:
			return pError("agy_permission_denied", nonEmpty(msg, "Antigravity denied the request"), http.StatusForbidden)
		case structured.Status == "DEADLINE_EXCEEDED" || structured.Reason == "print_timeout":
			return &pluginError{Code: "agy_timeout", Message: nonEmpty(msg, "Antigravity CLI print timeout reached"), HTTPStatus: http.StatusGatewayTimeout, Retryable: structured.Retryable}
		case structured.ErrorCode >= 500 && structured.ErrorCode <= 599:
			return &pluginError{Code: "agy_upstream_error", Message: nonEmpty(msg, "Antigravity upstream error"), HTTPStatus: http.StatusBadGateway, Retryable: structured.Retryable}
		}
	}

	switch {
	case strings.Contains(lower, "quota"), strings.Contains(lower, "rate limit"), strings.Contains(lower, "too many requests"), strings.Contains(lower, "resource_exhausted"):
		markLimitsStale()
		return pRetryableError("agy_rate_limit", nonEmpty(msg, "Antigravity quota or rate limit reached"), http.StatusTooManyRequests)
	case strings.Contains(lower, "invalid --effort"), (strings.Contains(lower, "has no ") && strings.Contains(lower, " effort")), strings.Contains(lower, "--effort is not supported"):
		return pError(errorCodeRequestScoped, nonEmpty(msg, "Antigravity model does not support the requested reasoning effort"), http.StatusBadRequest)
	case strings.Contains(lower, "invalid model selection"), strings.Contains(lower, "model") && (strings.Contains(lower, "not found") || strings.Contains(lower, "unknown") || strings.Contains(lower, "not recognized")):
		return pError(errorCodeModelNotFound, nonEmpty(msg, "Antigravity model not found"), http.StatusNotFound)
	case strings.Contains(lower, "sign in"), strings.Contains(lower, "login"), strings.Contains(lower, "authenticate"), strings.Contains(lower, "credential"):
		return pError("agy_authentication_error", nonEmpty(msg, "Antigravity CLI is not authenticated"), http.StatusUnauthorized)
	default:
		return &pluginError{Code: "agy_execution_error", Message: nonEmpty(msg, "Antigravity CLI execution failed"), HTTPStatus: http.StatusBadGateway, Retryable: hasStructured && structured.Retryable}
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

func executePrintStream(req rpcExecutorRequest, run agyExecution) {
	streamID := req.StreamID
	cfg, opts := run.cfg, run.opts

	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout(cfg))
	defer cancel()
	cmd, err := newAgyCommand(ctx, cfg, opts, run.prompt)
	if err != nil {
		closePluginStream(streamID, err)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		closePluginStream(streamID, err)
		return
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		closePluginStream(streamID, classifyAgyError(err, stderr.String()))
		return
	}
	activeProcesses.add(cmd)
	defer activeProcesses.remove(cmd)

	model := displayModel(req.Model)
	_ = model
	session := run.session
	out := newChatStream(req, session.clientID())
	defer out.stopKeepalive()
	updateConversationID := func(nativeID string) {
		if nativeID = strings.TrimSpace(nativeID); nativeID != "" && nativeID != session.NativeID {
			session.NativeID = nativeID
			out.setConversationID(session.clientID())
		}
	}

	emit := out.emit
	finishStream := out.finish
	keepaliveInterval := streamKeepaliveInterval(cfg)

	scanner := bufio.NewScanner(stdout)
	// One NDJSON event carries a whole assistant turn, and a turn holding several
	// large tool calls easily exceeds the 64KB default. 32MB keeps those events
	// intact; bufio.Scanner drops lines beyond the limit instead of erroring.
	scanner.Buffer(make([]byte, 64*1024), 32*1024*1024)
	var terminal *agyResult
	var streamError string
	var streamedText strings.Builder
	emittedLen := 0
	isToolCallStream := false
	// With client tools, hold text back until it is clear the reply is not a tool-call block.
	toolDecisionPending := opts.HasTools

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var event agyStreamEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}

		switch event.Event {
		case "init":
			updateConversationID(event.ConversationID)
			out.startKeepalive(keepaliveInterval, func(error) {
				killProcessTree(cmd)
				cancel()
			})
		case "step_update":
			if event.StepUpdate.StepType == "agent_response" && event.StepUpdate.TextDelta != "" {
				streamedText.WriteString(event.StepUpdate.TextDelta)

				if toolDecisionPending {
					switch toolCallPrefixState(streamedText.String()) {
					case toolPrefixMatch:
						isToolCallStream = true
						toolDecisionPending = false
					case toolPrefixNone:
						toolDecisionPending = false
					}
				}
				if isToolCallStream || toolDecisionPending {
					continue
				}

				pending := streamedText.String()[emittedLen:]
				emittedLen = streamedText.Len()
				if err := emit(map[string]any{"content": pending}, nil, nil); err != nil {
					out.closeError(err)
					killProcessTree(cmd)
					_ = cmd.Wait()
					return
				}
			}
		case "result":
			if event.Result != nil {
				copyResult := *event.Result
				terminal = &copyResult
				updateConversationID(copyResult.ConversationID)
			}
		case "error":
			streamError = strings.TrimSpace(event.Message)
			if streamError == "" {
				streamError = "Antigravity stream failed"
			}
		default:
			if event.Status != "" {
				terminal = &agyResult{Status: event.Status, Response: event.Response, Error: event.Error, Usage: event.Usage, ConversationID: event.ConversationID}
				updateConversationID(event.ConversationID)
			}
		}
	}

	out.stopKeepalive()
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if kErr := out.keepaliveFailure(); kErr != nil {
		out.closeError(kErr)
		return
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		out.closeError(classifyAgyError(ctx.Err(), stderr.String()))
		return
	}
	if scanErr != nil {
		out.closeError(pRetryableError("agy_stream_error", "reading agy stream: "+scanErr.Error(), http.StatusBadGateway))
		return
	}
	if streamError != "" {
		out.closeError(classifyAgyError(errors.New(streamError), stderr.String()))
		return
	}
	if terminal == nil {
		if waitErr != nil {
			out.closeError(classifyAgyError(waitErr, stderr.String()))
		} else {
			out.closeError(pError("invalid_upstream_response", "agy stream ended without a result event", http.StatusBadGateway))
		}
		return
	}
	if !strings.EqualFold(terminal.Status, "SUCCESS") {
		msg := nonEmpty(terminal.Error, "Antigravity CLI ended with status "+terminal.Status)
		out.closeError(classifyAgyError(errors.New(msg), stderr.String()))
		return
	}
	if waitErr != nil {
		out.closeError(classifyAgyError(waitErr, stderr.String()))
		return
	}

	fullResponse := terminal.Response
	if fullResponse == "" {
		fullResponse = streamedText.String()
	}

	toolCalls, isToolCall := extractToolCalls(fullResponse, opts.HasTools)
	toolCalls = normalizeToolCalls(toolCalls, declaredToolNames(req.Payload))
	if !isToolCall && strings.TrimSpace(fullResponse) == "" {
		// agy finished without text: it burned the turn on its own built-in tools.
		// Failing here lets the client walk its fallback chain instead of retrying
		// an identical empty completion.
		if run.stagedBytes > 0 {
			out.closeError(emptyResponseErrorForStaged(run.stagedBytes))
		} else {
			out.closeError(emptyResponseError())
		}
		return
	}
	if opts.HasTools && isToolCall {
		// Emit tool_calls delta chunk
		if err := emit(map[string]any{
			"tool_calls": toolCalls,
		}, nil, nil); err != nil {
			out.closeError(err)
			return
		}

		// The finish chunk and the usage chunk must stay separate: a usage chunk has empty choices.
		finishReason := "tool_calls"
		if err := emit(map[string]any{}, &finishReason, nil); err != nil {
			out.closeError(err)
			return
		}
		if streamWantsUsage(req) {
			if err := emit(map[string]any{}, nil, openAIUsage(terminal.Usage)); err != nil {
				out.closeError(err)
				return
			}
		}
		finishStream()
		return
	}

	// If it was buffered thinking it was a tool call but turned out not to be
	if streamedText.Len() > emittedLen {
		if err := emit(map[string]any{"content": streamedText.String()[emittedLen:]}, nil, nil); err != nil {
			out.closeError(err)
			return
		}
	} else if streamedText.Len() == 0 && terminal.Response != "" {
		if err := emit(map[string]any{"content": terminal.Response}, nil, nil); err != nil {
			out.closeError(err)
			return
		}
	}

	finish := "stop"
	if err := emit(map[string]any{}, &finish, nil); err != nil {
		out.closeError(err)
		return
	}
	if streamWantsUsage(req) {
		if err := emit(map[string]any{}, nil, openAIUsage(terminal.Usage)); err != nil {
			out.closeError(err)
			return
		}
	}
	finishStream()
}
