package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// streamWantsUsage reports whether a stream should end with a usage chunk.
// Direct OpenAI routes honor stream_options.include_usage; translated routes
// (Gemini, Claude, Responses) always need the usage chunk so CLIProxyAPI can
// populate usageMetadata and cached-token counts even when SourceFormat is "openai".
func streamWantsUsage(req rpcExecutorRequest) bool {
	path, _ := req.Metadata["request_path"].(string)
	if path == "/v1/chat/completions" || path == "/v1/completions" {
		return requestWantsUsage(req.Payload)
	}
	if path != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(req.SourceFormat)) {
	case "", "openai", "chat-completions", "openai-chat":
		return requestWantsUsage(req.Payload)
	default:
		return true
	}
}

func requestWantsUsage(raw []byte) bool {
	req, err := decodeChatRequest(raw)
	return err == nil && req.StreamOptions.IncludeUsage
}

func makeChatChunk(id string, created int64, model string, delta map[string]any, finishReason *string, usage map[string]any, conversationID string) []byte {
	choice := map[string]any{
		"index": 0,
		"delta": delta,
	}
	if finishReason == nil {
		choice["finish_reason"] = nil
	} else {
		choice["finish_reason"] = *finishReason
	}
	body := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{choice},
	}
	if strings.TrimSpace(conversationID) != "" {
		body["conversation_id"] = strings.TrimSpace(conversationID)
	}
	if usage != nil {
		body["choices"] = []any{}
		body["usage"] = usage
	}
	raw, _ := json.Marshal(body)
	return raw
}

var (
	chatStreamEmitChunk = emitPluginStreamChunk
	chatStreamClose     = closePluginStream
)

// chatStream writes Chat Completions chunks to a plugin stream. The role chunk waits
// for the first real output (or keepalive tick after startup) so startup errors can
// still reach the host's retry path.
type chatStream struct {
	mu             sync.Mutex
	streamID       string
	completionID   string
	created        int64
	model          string
	conversationID string
	rawChunks      bool
	sentRole       bool
	closed         bool
	emitChunk      func(string, []byte) error
	closeStream    func(string, error)
	keepaliveStop  chan struct{}
	keepaliveErr   error
	keepaliveOnce  sync.Once
	keepaliveWG    sync.WaitGroup
}

func newChatStream(req rpcExecutorRequest, conversationID string) *chatStream {
	path, _ := req.Metadata["request_path"].(string)
	return &chatStream{
		streamID:       req.StreamID,
		completionID:   newCompletionID(),
		created:        time.Now().Unix(),
		model:          displayModel(req.Model),
		conversationID: conversationID,
		// The OpenAI HTTP handlers frame plain JSON chunks and send [DONE].
		// Other entrypoints may translate these chunks as SSE, so keep that framing.
		rawChunks:   path == "/v1/chat/completions" || path == "/v1/completions",
		emitChunk:   chatStreamEmitChunk,
		closeStream: chatStreamClose,
	}
}

func (s *chatStream) setConversationID(conversationID string) {
	s.mu.Lock()
	s.conversationID = conversationID
	s.mu.Unlock()
}

func (s *chatStream) hasSent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sentRole
}

func (s *chatStream) sendLocked(delta map[string]any, finishReason *string, usage map[string]any) error {
	chunk := makeChatChunk(s.completionID, s.created, s.model, delta, finishReason, usage, s.conversationID)
	if !s.rawChunks {
		chunk = append(append([]byte("data: "), chunk...), '\n', '\n')
	}
	return s.emitChunk(s.streamID, chunk)
}

func (s *chatStream) emitLocked(delta map[string]any, finishReason *string, usage map[string]any) error {
	if s.closed {
		return errors.New("stream already closed")
	}
	if !s.sentRole {
		if err := s.sendLocked(map[string]any{"role": "assistant"}, nil, nil); err != nil {
			return err
		}
		s.sentRole = true
	}
	return s.sendLocked(delta, finishReason, usage)
}

func (s *chatStream) emit(delta map[string]any, finishReason *string, usage map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitLocked(delta, finishReason, usage)
}

func (s *chatStream) keepaliveFailure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keepaliveErr
}

func (s *chatStream) emitKeepalive(stop <-chan struct{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-stop:
		return nil
	default:
	}
	if s.closed {
		return nil
	}
	if err := s.emitLocked(map[string]any{"content": ""}, nil, nil); err != nil {
		s.keepaliveErr = err
		return err
	}
	return nil
}

// startKeepalive emits no-op content deltas on interval until stopKeepalive or
// terminal closure. If an emission fails, onErr runs so the caller can abort the
// upstream execution immediately. Tests can pass any positive duration; config enforces >= 15s.
func (s *chatStream) startKeepalive(interval time.Duration, onErr func(error)) {
	if interval <= 0 {
		return
	}
	s.mu.Lock()
	if s.closed || s.keepaliveStop != nil {
		s.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	s.keepaliveStop = stop
	s.keepaliveWG.Add(1)
	s.mu.Unlock()

	safeGo("streamKeepalive", func() {
		defer s.keepaliveWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := s.emitKeepalive(stop); err != nil {
					if onErr != nil {
						onErr(err)
					}
					return
				}
			}
		}
	})
}

// stopKeepalive stops the keepalive ticker and waits for any in-flight tick
// emission to finish before terminal chunks or [DONE] are written.
func (s *chatStream) stopKeepalive() {
	s.mu.Lock()
	stop := s.keepaliveStop
	s.mu.Unlock()
	if stop == nil {
		return
	}
	s.keepaliveOnce.Do(func() { close(stop) })
	s.keepaliveWG.Wait()
}

func (s *chatStream) finish() {
	s.stopKeepalive()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streamID, rawChunks, emitChunk, closeStream := s.streamID, s.rawChunks, s.emitChunk, s.closeStream
	s.mu.Unlock()
	finishPluginStream(streamID, rawChunks, emitChunk, closeStream)
}

func (s *chatStream) closeError(err error) {
	s.stopKeepalive()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streamID, closeStream := s.streamID, s.closeStream
	s.mu.Unlock()
	closeStream(streamID, err)
}

// finishPluginStream emits the SSE [DONE] sentinel on translated routes and closes
// the stream, propagating any emission failure to closeStream.
func finishPluginStream(streamID string, rawChunks bool, emitChunk func(string, []byte) error, closeStream func(string, error)) {
	if !rawChunks {
		if err := emitChunk(streamID, []byte("data: [DONE]\n\n")); err != nil {
			closeStream(streamID, err)
			return
		}
	}
	closeStream(streamID, nil)
}

func emitPluginStreamChunk(streamID string, payload []byte) error {
	if strings.TrimSpace(streamID) == "" {
		return fmt.Errorf("plugin stream id is required")
	}
	_, err := callHost(methodHostStreamEmit, streamEmitRequest{StreamID: streamID, Payload: payload})
	return err
}

// closePluginStream ends a plugin stream; a non-nil err is reported with its status, code and retry-after.
func closePluginStream(streamID string, err error) {
	if strings.TrimSpace(streamID) == "" {
		return
	}
	req := streamCloseRequest{StreamID: streamID}
	if err != nil {
		pe := asPluginError(err)
		req.Error = strings.TrimSpace(pe.Message)
		req.ErrorDetail = pe.envelopeError()
	}
	_, _ = callHost(methodHostStreamClose, req)
}
