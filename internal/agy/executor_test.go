package agy

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecutorQuotaAppliesToGenerationOnly(t *testing.T) {
	useTempModelCache(t)
	previous := CurrentConfig()
	t.Cleanup(func() { SetConfig(previous) })

	req := Request{Payload: []byte(`{"messages":[{"role":"user","content":"` + strings.Repeat("x", 8000) + `"}]}`)}
	req.Model = ProviderID + "/claude-sonnet-4-6"
	req.StreamID = "quota-test"
	limits := fixtureLimits(t)
	cfg := DefaultConfig()
	cfg.BinaryPath = filepath.Join(t.TempDir(), "agy")
	cfg.EnforceLimits = true
	cfg.MaxPromptBytes = 1024
	SetConfig(cfg)
	limitsCacheFor(cfg).store(cfg, limits, nil)

	for _, stream := range []bool{false, true} {
		method := "execute"
		if stream {
			method = "execute_stream"
		}
		t.Run(method, func(t *testing.T) {
			var err error
			if stream {
				_, err = StartStream(req, StreamOutput{Emit: func(string, []byte) error { return nil }, Close: func(string, error) {}})
			} else {
				_, err = Execute(req)
			}
			var pe *Error
			if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusTooManyRequests || pe.Code != "agy_quota_exhausted" {
				t.Fatalf("expected quota rejection, got %v", err)
			}
		})
	}
	if _, err := CountTokens(req); err != nil {
		t.Fatalf("count_tokens on an exhausted model: %v", err)
	}
}
