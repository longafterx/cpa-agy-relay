package agy

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestExecutorQuotaAppliesToGenerationOnly(t *testing.T) {
	useTempStagingDir(t)
	useTempModelCache(t)
	previous := CurrentConfig()
	t.Cleanup(func() { SetConfig(previous) })

	req := stagedRequest(t, 8000)
	req.Model = ProviderID + "/claude-sonnet-4-6"
	req.StreamID = "quota-test"
	limits := fixtureLimits(t)
	for _, mode := range []string{ModeACP, ModePrint} {
		t.Run(mode, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.BinaryPath = filepath.Join(t.TempDir(), "agy")
			cfg.Mode = mode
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
			entries, err := os.ReadDir(promptStagingDir())
			if err != nil || len(entries) != 0 {
				t.Fatalf("staging directory after rejection: %v, %v", entries, err)
			}
		})
	}
}
