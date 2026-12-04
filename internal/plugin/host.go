package plugin

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

// HostCall exchanges an encoded request and response with the CPA host.
type HostCall func(method string, request []byte) (response []byte, status int, err error)

func (host HostCall) send(method string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal host callback %s: %w", method, err)
	}
	if host == nil {
		return fmt.Errorf("host callback %s is unavailable", method)
	}
	rawResponse, callCode, err := host(method, raw)
	if err != nil {
		return err
	}
	if len(rawResponse) == 0 {
		return fmt.Errorf("host callback %s returned no response, code=%d", method, callCode)
	}

	var env envelope
	if err := json.Unmarshal(rawResponse, &env); err != nil {
		return fmt.Errorf("decode host callback %s: %w", method, err)
	}
	if !env.OK {
		if env.Error != nil {
			return fmt.Errorf("%s: %s", env.Error.Code, env.Error.Message)
		}
		return fmt.Errorf("host callback %s failed", method)
	}
	if callCode != 0 {
		return fmt.Errorf("host callback %s returned code=%d", method, callCode)
	}
	return nil
}

func (host HostCall) emitChunk(streamID string, payload []byte) error {
	if strings.TrimSpace(streamID) == "" {
		return fmt.Errorf("plugin stream id is required")
	}
	return host.send(methodHostStreamEmit, streamEmitRequest{StreamID: streamID, Payload: payload})
}

// closeStream ends a plugin stream; a non-nil err is reported with its status, code and retry-after.
func (host HostCall) closeStream(streamID string, err error) {
	if strings.TrimSpace(streamID) == "" {
		return
	}
	req := streamCloseRequest{StreamID: streamID}
	if err != nil {
		pe := agy.AsError(err)
		req.Error = strings.TrimSpace(pe.Message)
		req.ErrorDetail = errorDetail(pe)
	}
	_ = host.send(methodHostStreamClose, req)
}
