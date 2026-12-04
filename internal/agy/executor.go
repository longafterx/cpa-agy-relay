package agy

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

type agyExecution struct {
	cfg    Config
	opts   agyOptions
	prompt string
	// fullPrompt retains the un-staged prompt when prompt was replaced by
	// fileHandoffPrompt, so count_tokens measures the real conversation even on
	// resumes and explicit handoffs.
	fullPrompt  string
	promptBytes int
	session     conversationRef
	// stagedBytes is non-zero when the request was staged to a temp file.
	stagedBytes int
	// cleanup releases the ACP work slot or removes the staged print prompt.
	cleanup func()
}

// Native conversation IDs require print mode for resume and account handoff.
func useACP(cfg Config, opts agyOptions) bool {
	return cfg.Mode == ModeACP && strings.TrimSpace(opts.ConversationID) == ""
}

// prepareExecution binds both delivery modes to the same config snapshot and account.
// On success the caller owns the run until its response or stream is finished.
func prepareExecution(req Request) (agyExecution, error) {
	cfg, err := WithAccount(CurrentConfig(), req.AuthMetadata)
	if err != nil {
		return agyExecution{}, err
	}
	opts, model := parseExecutionOptions(req, cfg)
	// Resolve print models without starting a resident ACP process for a native resume.
	if !useACP(cfg, opts) {
		cfg.Mode = ModePrint
	}
	opts.NativeModel = resolveNativeModel(model, cfg)
	run := agyExecution{cfg: cfg, opts: opts}
	if cfg.Mode == ModeACP {
		if err := beginACPWork(); err != nil {
			return agyExecution{}, err
		}
		run.cleanup = endACPWork
	} else {
		run, err = preparePrintExecution(req, cfg, opts, true)
		if err != nil {
			return agyExecution{}, err
		}
	}
	if err := checkModelLimits(cfg, opts.NativeModel); err != nil {
		run.release()
		return agyExecution{}, err
	}
	return run, nil
}

// Counting uses the full prompt even on oversized requests, without discovery,
// quota checks, process admission or writing a staging file.
func CountTokens(req Request) (int, error) {
	cfg, err := WithAccount(CurrentConfig(), req.AuthMetadata)
	if err != nil {
		return 0, err
	}
	cfg.Mode = ModePrint
	opts := resolveExecutionOptionsWithDiscovery(req, cfg, false)
	run, err := preparePrintExecution(req, cfg, opts, false)
	if err != nil {
		return 0, err
	}
	return estimateTokens(promptForTokenCount(req, run)), nil
}

// promptForTokenCount returns the full conversation prompt a request represents,
// without staged handoff wrapping or native-resume history trimming.
func promptForTokenCount(req Request, run agyExecution) string {
	if run.opts.ConversationID != "" {
		if chatReq, err := decodeChatRequest(req.Payload); err == nil {
			if full, err := buildChatPrompt(chatReq, "", run.cfg.Workdir); err == nil {
				return full
			}
		}
	}
	if run.fullPrompt != "" {
		return run.fullPrompt
	}
	if run.stagedBytes == 0 {
		return run.prompt
	}
	chatReq, err := decodeChatRequest(req.Payload)
	if err != nil {
		return run.prompt
	}
	full, err := buildChatPrompt(chatReq, "", run.cfg.Workdir)
	if err != nil {
		return run.prompt
	}
	return full
}

func preparePrintExecution(
	req Request,
	cfg Config,
	opts agyOptions,
	applyPromptLimit bool,
) (agyExecution, error) {
	session := conversationRef{Home: SessionHome(cfg.AccountHome), Managed: req.AuthID != ""}
	nativeID, handoff, err := resolveConversation(opts.ConversationID, req.Headers, session)
	if err != nil {
		return agyExecution{}, err
	}
	opts.ConversationID = nativeID
	session.NativeID = nativeID
	chatReq, err := decodeChatRequest(req.Payload)
	if err != nil {
		return agyExecution{}, err
	}
	if handoff {
		if err := addHandoffContext(&chatReq); err != nil {
			return agyExecution{}, err
		}
	}
	prompt, err := buildChatPrompt(chatReq, nativeID, cfg.Workdir)
	if err != nil {
		return agyExecution{}, err
	}
	run := agyExecution{cfg: cfg, opts: opts, prompt: prompt, fullPrompt: prompt, promptBytes: len(prompt), session: session}
	if applyPromptLimit && cfg.MaxPromptBytes > 0 && len(prompt) > cfg.MaxPromptBytes {
		if cfg.MaxPromptAction == PromptActionError {
			log.Printf("cpa-agy-relay: rejecting oversized prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel)
			return agyExecution{}, promptTooLargeErrorWithContext(len(prompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools))
		}
		staged, buildErr := buildChatPromptFor(chatReq, nativeID, cfg.Workdir, true)
		if buildErr != nil {
			return agyExecution{}, buildErr
		}
		path, writeErr := writePromptFile(staged)
		if writeErr != nil {
			return agyExecution{}, NewError("prompt_staging_failed", "failed to stage the oversized prompt: "+writeErr.Error(), http.StatusInternalServerError)
		}
		log.Printf("cpa-agy-relay: staged oversized prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(staged), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel)
		run.prompt = fileHandoffPromptFor(path, len(staged), len(chatReq.Tools) > 0)
		run.stagedBytes = len(staged)
		run.cleanup = func() { removeStagedPrompt(path) }
	} else if applyPromptLimit && cfg.MaxPromptBytes == 0 && len(prompt) >= defaultMaxPromptBytes {
		log.Printf("cpa-agy-relay: warning: inline prompt is %d bytes (messages=%d, tools=%d, model=%s) with max_prompt_bytes=0; agy may truncate the tail", len(prompt), len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel)
	}
	return run, nil
}

func (run agyExecution) release() {
	if run.cleanup != nil {
		run.cleanup()
	}
}

func (run agyExecution) responseHeaders(contentType, conversationID string) http.Header {
	headers := http.Header{"Content-Type": {contentType}}
	mergeHeaders(headers, limitHeaders(run.cfg, run.opts.NativeModel))
	if conversationID != "" {
		headers.Set(ConversationHeader, conversationID)
	}
	if run.promptBytes > 0 {
		headers.Set(promptBytesHeader, strconv.Itoa(run.promptBytes))
	}
	if run.stagedBytes > 0 {
		headers.Set(promptStagedHeader, strconv.Itoa(run.stagedBytes))
	}
	return headers
}

func Execute(req Request) (Response, error) {
	run, err := prepareExecution(req)
	if err != nil {
		return Response{}, err
	}
	defer run.release()

	var result agyResult
	metadata := map[string]any{}
	if run.cfg.Mode == ModeACP {
		result, err = executeNonStreamACP(req, run.cfg, run.opts)
		// Only print mode exposes a signed conversation ID to the client.
		result.ConversationID = ""
		metadata["agy_mode"] = ModeACP
	} else {
		result, _, err = runAgyJSON(run.cfg, run.opts, run.prompt)
		if err == nil {
			run.session.NativeID = nonEmpty(result.ConversationID, run.session.NativeID)
			result.ConversationID = run.session.clientID()
			metadata["agy_conversation_id"] = result.ConversationID
		}
	}
	if err != nil {
		return Response{}, err
	}
	payload, err := makeChatCompletion(req.Model, toolcall.DeclaredNames(req.Payload), result)
	if err != nil {
		var pe *Error
		if run.stagedBytes > 0 && errors.As(err, &pe) && pe.Code == "empty_assistant_response" {
			return Response{}, emptyResponseErrorForStaged(run.stagedBytes)
		}
		return Response{}, err
	}
	metadata["agy_status"] = result.Status
	if run.promptBytes > 0 {
		metadata["agy_prompt_bytes"] = run.promptBytes
	}
	if run.stagedBytes > 0 {
		metadata["agy_prompt_staged_bytes"] = run.stagedBytes
	}
	return Response{
		Payload:  payload,
		Headers:  run.responseHeaders("application/json", result.ConversationID),
		Metadata: metadata,
	}, nil
}

func StartStream(req Request, output StreamOutput) (StreamResponse, error) {
	req.output = output
	if strings.TrimSpace(req.StreamID) == "" {
		return StreamResponse{}, NewError("stream_unavailable", "CLIProxyAPI did not provide a plugin stream ID", 500)
	}
	if output.Emit == nil || output.Close == nil {
		return StreamResponse{}, NewError("stream_unavailable", "missing plugin stream callbacks", 500)
	}
	run, err := prepareExecution(req)
	if err != nil {
		return StreamResponse{}, err
	}
	headers := run.responseHeaders("text/event-stream", run.session.clientID())
	safeGo("executor stream", func() {
		defer run.release()
		if run.cfg.Mode == ModeACP {
			executeStreamACP(req, run.cfg, run.opts)
			return
		}
		run.opts.OutputFormat = "stream-json"
		executePrintStream(req, run)
	})
	return StreamResponse{Headers: headers}, nil
}
