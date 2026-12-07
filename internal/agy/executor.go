package agy

import (
	"net/http"
	"strings"
)

type agyExecution struct {
	cfg     Config
	opts    agyOptions
	req     Request
	session conversationRef
}

func prepareExecution(req Request) (agyExecution, error) {
	cfg, err := WithAccount(CurrentConfig(), req.AuthMetadata)
	if err != nil {
		return agyExecution{}, err
	}
	chat, err := req.readTurn()
	if err != nil {
		return agyExecution{}, err
	}
	req.turn = &chat
	opts, model := parseExecutionOptions(req, cfg)
	session := conversationRef{Home: SessionHome(cfg.AccountHome), Managed: req.AuthID != ""}
	nativeID, handoff, err := resolveConversation(opts.ConversationID, req.Headers, session)
	if err != nil {
		return agyExecution{}, err
	}
	if handoff {
		if err := addHandoffContext(&chat); err != nil {
			return agyExecution{}, err
		}
	}
	opts.ConversationID = nativeID
	session.NativeID = nativeID
	opts.NativeModel = resolveNativeModel(model, cfg)
	if err := checkModelLimits(cfg, opts.NativeModel); err != nil {
		return agyExecution{}, err
	}
	if err := beginACPWork(); err != nil {
		return agyExecution{}, err
	}
	return agyExecution{cfg: cfg, opts: opts, req: req, session: session}, nil
}

// Count the supplied transcript without contacting agy or fetching attachments.
func CountTokens(req Request) (int, error) {
	cfg, err := WithAccount(CurrentConfig(), req.AuthMetadata)
	if err != nil {
		return 0, err
	}
	chat, err := req.readTurn()
	if err != nil {
		return 0, err
	}
	id := requestConversationID(chat.conversationFields, req.Headers, req.Metadata)
	_, handoff, err := resolveConversation(id, req.Headers, conversationRef{Home: SessionHome(cfg.AccountHome), Managed: req.AuthID != ""})
	if err != nil {
		return 0, err
	}
	if handoff {
		if err := addHandoffContext(&chat); err != nil {
			return 0, err
		}
	}
	prompt, err := buildChatPrompt(chat, "", cfg.Workdir)
	return estimateTokens(prompt), err
}

func (run agyExecution) responseHeaders(contentType, conversationID string) http.Header {
	headers := http.Header{"Content-Type": {contentType}}
	mergeHeaders(headers, limitHeaders(run.cfg, run.opts.NativeModel))
	if conversationID != "" {
		headers.Set(ConversationHeader, conversationID)
	}
	return headers
}

func Execute(req Request) (Response, error) {
	run, err := prepareExecution(req)
	if err != nil {
		return Response{}, err
	}
	defer endACPWork()
	result, err := executeNonStreamACP(run.req, run.cfg, run.opts)
	if err != nil {
		return Response{}, err
	}
	run.session.NativeID = result.ConversationID
	result.ConversationID = run.session.clientID()
	payload, err := makeResponse(run.req, result)
	if err != nil {
		return Response{}, err
	}
	metadata := map[string]any{"agy_mode": "acp", "agy_status": result.Status}
	if result.ConversationID != "" {
		metadata["agy_conversation_id"] = result.ConversationID
	}
	return Response{Payload: payload, Headers: run.responseHeaders("application/json", result.ConversationID), Metadata: metadata}, nil
}

func StartStream(req Request, output StreamOutput) (StreamResponse, error) {
	req.output = output
	if strings.TrimSpace(req.StreamID) == "" || output.Emit == nil || output.Close == nil {
		return StreamResponse{}, NewError("stream_unavailable", "missing plugin stream ID or callbacks", 500)
	}
	run, err := prepareExecution(req)
	if err != nil {
		return StreamResponse{}, err
	}
	headers := run.responseHeaders("text/event-stream", run.session.clientID())
	safeGo("executor stream", func() {
		defer endACPWork()
		executeStreamACP(run.req, run.cfg, run.opts)
	})
	return StreamResponse{Headers: headers}, nil
}
