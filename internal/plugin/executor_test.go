package plugin

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestExecutorQuotaAppliesToGenerationOnly(t *testing.T) {
	useTempStagingDir(t)
	useTempModelCache(t)
	previous := currentConfig()
	t.Cleanup(func() { setConfig(previous) })

	req := stagedRequest(t, 8000)
	req.Model = providerID + "/claude-sonnet-4-6"
	req.StreamID = "quota-test"
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	limits := fixtureLimits(t)
	for _, mode := range []string{modeACP, modePrint} {
		t.Run(mode, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.BinaryPath = filepath.Join(t.TempDir(), "agy")
			cfg.Mode = mode
			cfg.EnforceLimits = true
			cfg.MaxPromptBytes = 1024
			setConfig(cfg)
			limitsCacheFor(cfg).store(cfg, limits, nil)

			for _, method := range []string{methodExecutorExecute, methodExecutorExecuteStream} {
				t.Run(method, func(t *testing.T) {
					_, err := handleMethod(method, body, nil)
					var pe *pluginError
					if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusTooManyRequests || pe.Code != "agy_quota_exhausted" {
						t.Fatalf("expected quota rejection, got %v", err)
					}
				})
			}
			if _, err := handleMethod(methodExecutorCountTokens, body, nil); err != nil {
				t.Fatalf("count_tokens on an exhausted model: %v", err)
			}
			entries, err := os.ReadDir(promptStagingDir())
			if err != nil || len(entries) != 0 {
				t.Fatalf("staging directory after rejection: %v, %v", entries, err)
			}
		})
	}
}
