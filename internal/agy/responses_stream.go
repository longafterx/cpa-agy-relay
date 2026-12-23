package agy

import (
	"encoding/json"
	"errors"
	"maps"
	"sync"
	"time"
)

// A single ACP turn owns its response and item IDs, including across keepalives.
type responseStream struct {
	mu                        sync.Mutex
	req                       Request
	envelope                  responseEnvelope
	messageID, conversationID string
	started, closed           bool
	sequence, textBytes       int
	firstFrame                time.Time
	emitErr                   error
	keepaliveStop             chan struct{}
	keepaliveErr              error
	keepaliveOnce             sync.Once
	keepaliveWG               sync.WaitGroup
}

func newResponseStream(req Request, conversationID string) *responseStream {
	return &responseStream{req: req, envelope: newEnvelope(req), messageID: responseID("msg_"), conversationID: conversationID}
}

func (s *responseStream) hasSent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

func (s *responseStream) event(kind string, fields responseObject) error {
	if s.closed {
		return errors.New("stream already closed")
	}
	fields["type"] = kind
	fields["sequence_number"] = s.sequence
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	var frame []byte
	// The Codex translators consume one data line per callback.
	if s.req.Format != "codex" {
		frame = append(frame, "event: "+kind+"\n"...)
	}
	frame = append(frame, "data: "...)
	frame = append(frame, data...)
	frame = append(frame, '\n', '\n')
	if err := s.req.output.Emit(s.req.StreamID, frame); err != nil {
		s.emitErr = err
		return err
	}
	if s.sequence == 0 {
		s.firstFrame = time.Now()
	}
	s.sequence++
	return nil
}

func (s *responseStream) inProgress(kind string) error {
	return s.event(kind, responseObject{"response": s.envelope.body("in_progress", s.conversationID, []responseObject{}, nil)})
}

func (s *responseStream) begin() error {
	if s.started {
		return nil
	}
	if err := s.inProgress("response.created"); err != nil {
		return err
	}
	s.started = true
	return s.inProgress("response.in_progress")
}

func (s *responseStream) text(delta string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendText(delta)
}

func (s *responseStream) appendText(delta string) error {
	if delta == "" {
		return nil
	}
	if err := s.begin(); err != nil {
		return err
	}
	if s.textBytes == 0 {
		if err := s.event("response.output_item.added", responseObject{"output_index": 0, "item": responseMessage(s.messageID, "in_progress", []responseObject{})}); err != nil {
			return err
		}
		if err := s.event("response.content_part.added", responseObject{"output_index": 0, "content_index": 0, "item_id": s.messageID, "part": responseText("")}); err != nil {
			return err
		}
	}
	if err := s.event("response.output_text.delta", responseObject{"output_index": 0, "content_index": 0, "item_id": s.messageID, "delta": delta, "logprobs": []any{}}); err != nil {
		return err
	}
	s.textBytes += len(delta)
	return nil
}

func (s *responseStream) finishItem(index int, item responseObject) error {
	id := item["id"]
	if item["type"] == "message" {
		part := item["content"].([]responseObject)[0]
		text := part["text"].(string)
		if s.textBytes > len(text) {
			return errors.New("inconsistent streamed message")
		}
		if err := s.appendText(text[s.textBytes:]); err != nil {
			return err
		}
		if err := s.event("response.output_text.done", responseObject{"output_index": index, "content_index": 0, "item_id": id, "text": text, "logprobs": []any{}}); err != nil {
			return err
		}
		if err := s.event("response.content_part.done", responseObject{"output_index": index, "content_index": 0, "item_id": id, "part": part}); err != nil {
			return err
		}
	} else {
		added := maps.Clone(item)
		added["status"] = "in_progress"
		var prefix, field string
		switch item["type"] {
		case "function_call":
			prefix = "response.function_call_arguments"
			field = "arguments"
		case "custom_tool_call":
			prefix = "response.custom_tool_call_input"
			field = "input"
		}
		if field != "" {
			added[field] = ""
		}
		if err := s.event("response.output_item.added", responseObject{"output_index": index, "item": added}); err != nil {
			return err
		}
		if field != "" {
			if err := s.event(prefix+".delta", responseObject{"output_index": index, "item_id": id, "delta": item[field]}); err != nil {
				return err
			}
			done := responseObject{"output_index": index, "item_id": id, field: item[field]}
			if field == "arguments" {
				done["name"] = item["name"]
			}
			if err := s.event(prefix+".done", done); err != nil {
				return err
			}
		}
	}
	return s.event("response.output_item.done", responseObject{"output_index": index, "item": item})
}

func (s *responseStream) finish(result agyResult) error {
	s.stopKeepalive()
	s.mu.Lock()
	defer s.mu.Unlock()
	body, items, err := finalBody(s.envelope, s.req, result, s.messageID)
	if err != nil {
		return err
	}
	s.conversationID = result.ConversationID
	if err := s.begin(); err != nil {
		return err
	}
	for i, item := range items {
		if err := s.finishItem(i, item); err != nil {
			return err
		}
	}
	if err := s.event("response."+body["status"].(string), responseObject{"response": body}); err != nil {
		return err
	}
	if result.trace != nil {
		result.trace.firstFrame = s.firstFrame
	}
	s.closeLocked(nil, result.measurements(time.Now()))
	return nil
}

func (s *responseStream) closeError(err error, measurements ...UsageMeasurement) {
	s.stopKeepalive()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	// Once a native Responses stream has started, report upstream failure in-band.
	// Before the first event CPA can retry. On translated streams CPA formats the error.
	if s.started && s.emitErr == nil && s.req.Format != "codex" {
		body := s.envelope.body("failed", s.conversationID, []responseObject{}, nil)
		body["error"] = responseObject{"code": "server_error", "message": err.Error()}
		err = s.event("response.failed", responseObject{"response": body})
	}
	s.closeLocked(err, measurements)
}

func (s *responseStream) closeLocked(err error, measurements []UsageMeasurement) {
	s.closed = true
	if len(measurements) > 0 && s.req.output.CloseWithUsage != nil {
		s.req.output.CloseWithUsage(s.req.StreamID, err, measurements)
	} else {
		s.req.output.Close(s.req.StreamID, err)
	}
}

func (s *responseStream) keepaliveFailure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keepaliveErr
}

func (s *responseStream) emitKeepalive(stop <-chan struct{}) error {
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
	if !s.started {
		s.keepaliveErr = s.begin()
	} else {
		s.keepaliveErr = s.inProgress("response.in_progress")
	}
	return s.keepaliveErr
}

func (s *responseStream) startKeepalive(interval time.Duration, onErr func(error)) {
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
// emission to finish before terminal events are written.
func (s *responseStream) stopKeepalive() {
	s.mu.Lock()
	stop := s.keepaliveStop
	s.mu.Unlock()
	if stop == nil {
		return
	}
	s.keepaliveOnce.Do(func() { close(stop) })
	s.keepaliveWG.Wait()
}
