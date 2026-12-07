package agy

import (
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func fixtureLimits(t *testing.T) Limits {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/usage.json")
	if err != nil {
		t.Fatal(err)
	}
	limits, err := parseAgyUsageOutput(raw)
	if err != nil {
		t.Fatalf("parseAgyUsageOutput: %v", err)
	}
	return limits
}

func stubLimits(t *testing.T, limits Limits, err error) *int {
	t.Helper()
	calls := 0
	prev := fetchLimitsFunc
	fetchLimitsFunc = func(Config) (Limits, error) {
		calls++
		return limits, err
	}
	invalidateLimits()
	t.Cleanup(func() {
		fetchLimitsFunc = prev
		invalidateLimits()
	})
	return &calls
}

func TestParseAgyUsageOutput(t *testing.T) {
	limits := fixtureLimits(t)
	if len(limits.Groups) != 2 || len(limits.Groups[1].Buckets) != 2 {
		t.Fatalf("unexpected groups: %#v", limits.Groups)
	}
	for _, raw := range []string{
		`{"status":"ERROR","error":"boom"}`,
		`{"status":"SUCCESS","response":"model text"}`,
		`{"status":"SUCCESS","command":{"name":"other","data":{"groups":[{}]}}}`,
	} {
		if _, err := parseAgyUsageOutput([]byte(raw)); err == nil {
			t.Fatal("expected error for invalid usage report", raw)
		}
	}
}

func TestQuotaCommandArgs(t *testing.T) {
	legacy := []string{"-p", "/usage", "--output-format", "json"}
	standalone := []string{"usage", "--json"}
	for _, tt := range []struct {
		version string
		want    []string
	}{
		{version: "1.1.10"},
		{version: "1.1.11", want: legacy},
		{version: "1.5.20", want: legacy},
		{version: "1.5.21", want: legacy},
		{version: "1.5.22", want: standalone},
		{version: "v2.0.0\n", want: standalone},
		{version: "unknown"},
		{version: "1.5.x"},
	} {
		t.Run(strings.TrimSpace(tt.version), func(t *testing.T) {
			got, err := quotaCommandArgs(tt.version)
			if (err != nil) != (tt.want == nil) || !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestGroupForModel(t *testing.T) {
	limits := fixtureLimits(t)
	tests := map[string]string{
		"gemini-3.8-flash-high":    "Gemini Models",
		"gemini-3.8-flash":         "Gemini Models",
		"gemini-4-hydrogen-xhigh":  "Gemini Models",
		"gemini-4-hydrogen-max":    "Gemini Models",
		"gemini-4-hydrogen":        "Gemini Models",
		"claude-sonnet-4-6":        "Claude and GPT models",
		"claude-opus-4-6-thinking": "Claude and GPT models",
		"gpt-oss-120b-medium":      "Claude and GPT models",
	}
	for model, want := range tests {
		group := limits.groupForModel(model)
		if group == nil || group.Name != want {
			t.Errorf("groupForModel(%q) = %v, want %q", model, group, want)
		}
	}
	if group := limits.groupForModel(""); group != nil {
		t.Errorf("default model should not map to a group, got %q", group.Name)
	}
	if group := limits.groupForModel("gemini-3.80-pro"); group != nil {
		t.Errorf("prefix match must respect slug boundaries, got %q", group.Name)
	}
}

func TestBucketExhausted(t *testing.T) {
	limits := fixtureLimits(t)
	now := time.Now()
	weekly, fiveHour := limits.Groups[1].Buckets[0], limits.Groups[1].Buckets[1]
	if !weekly.exhausted(now) {
		t.Fatal("0% weekly bucket should be exhausted")
	}
	if fiveHour.exhausted(now) {
		t.Fatal("disabled bucket must never count as exhausted")
	}
	if weekly.exhausted(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("bucket past its reset time must not count as exhausted")
	}
}

func TestCheckModelLimitsEnforcement(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := DefaultConfig()
	if _, _, err := CurrentLimits(cfg, false); err != nil {
		t.Fatalf("currentLimits: %v", err)
	}

	if err := checkModelLimits(cfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("enforcement is opt-in, got %v", err)
	}
	cfg.EnforceLimits = true
	err := checkModelLimits(cfg, "claude-sonnet-4-6")
	pe := AsError(err)
	if err == nil || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable || pe.Code != "agy_quota_exhausted" {
		t.Fatalf("expected retryable 429, got %#v", pe)
	}
	if pe.RetryAfterSeconds <= 0 {
		t.Fatalf("expected retry-after until the bucket resets, got %d", pe.RetryAfterSeconds)
	}
	if !strings.Contains(pe.Message, "Claude and GPT models") || !strings.Contains(pe.Message, "2099-11-19T02:31:24Z") || !strings.Contains(pe.Message, "weekly limit for") {
		t.Fatalf("message should name the group and reset time: %q", pe.Message)
	}
	if err := checkModelLimits(cfg, "gemini-3.8-flash"); err != nil {
		t.Fatalf("gemini group has quota left, got %v", err)
	}
}

func TestLimitHeaders(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := DefaultConfig()
	_, _, _ = CurrentLimits(cfg, false)

	h := limitHeaders(cfg, "gemini-3.8-flash-low")
	if h.Get("X-AGY-Limit-Group") != "Gemini Models" {
		t.Fatalf("unexpected headers: %#v", h)
	}
	if h.Get("X-AGY-Limit-Weekly-Remaining") != "92.6%" || h.Get("X-AGY-Limit-5h-Remaining") != "99.7%" {
		t.Fatalf("unexpected remaining headers: %#v", h)
	}
	if h.Get("X-AGY-Limit-Weekly-Reset") != "2099-11-21T06:20:27Z" {
		t.Fatalf("unexpected reset header: %#v", h)
	}
	if got := limitHeaders(cfg, "claude-sonnet-4-6").Get("X-AGY-Limit-5h-Remaining"); got != "disabled" {
		t.Fatalf("disabled bucket header = %q", got)
	}

	cfg.LimitsTracking = false
	if h := limitHeaders(cfg, "gemini-3.8-flash"); h != nil {
		t.Fatalf("tracking disabled should emit no headers: %#v", h)
	}
}

func TestLimitsCacheRefresh(t *testing.T) {
	calls := stubLimits(t, fixtureLimits(t), nil)
	cfg := DefaultConfig()
	_, _, _ = CurrentLimits(cfg, false)
	_, _, _ = CurrentLimits(cfg, false)
	if *calls != 1 {
		t.Fatalf("fresh cache should not refetch, calls = %d", *calls)
	}
	markLimitsStale()
	_, _, _ = CurrentLimits(cfg, false)
	if *calls != 2 {
		t.Fatalf("stale cache should refetch, calls = %d", *calls)
	}
}

func TestClassifyAgyErrorStructured(t *testing.T) {
	stderr := "error: Individual quota reached. Resets in 84h11m49s.\n" +
		`AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Individual quota reached.","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true}` + "\n"
	pe := AsError(classifyAgyError(errors.New("Individual quota reached. Resets in 84h11m49s."), stderr))
	if pe.Code != "agy_rate_limit" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable {
		t.Fatalf("unexpected error: %#v", pe)
	}
	if strings.Contains(pe.Message, "AGY_ERROR") {
		t.Fatalf("structured line leaked into message: %q", pe.Message)
	}
	if strings.Count(pe.Message, "Individual quota reached") != 1 {
		t.Fatalf("duplicated message: %q", pe.Message)
	}

	timeout := `AGY_ERROR: {"short_error":"request deadline exceeded","status":"DEADLINE_EXCEEDED","retryable":false}`
	if pe := AsError(classifyAgyError(errors.New("request deadline exceeded"), timeout)); pe.HTTPStatus != http.StatusGatewayTimeout {
		t.Fatalf("timeout status = %d", pe.HTTPStatus)
	}
}

func TestClassifyAgyErrorUnknownModel(t *testing.T) {
	msg := `invalid model selection (--model "nope" --effort ""): model nope is not recognized as a known model or custom model in settings`
	if pe := AsError(classifyAgyError(errors.New(msg), "")); pe.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unknown model status = %d (%s)", pe.HTTPStatus, pe.Code)
	}
}

func TestParsePluginConfigLimits(t *testing.T) {
	cfg, err := ParseConfig([]byte("limits_tracking: false\nlimits-refresh-interval: 5m\nenforce_limits: true\n"))
	if err != nil {
		t.Fatalf("parsePluginConfig: %v", err)
	}
	if cfg.LimitsTracking || cfg.LimitsRefreshInterval != "5m" || !cfg.EnforceLimits {
		t.Fatalf("unexpected cfg: %#v", cfg)
	}
	if _, err := ParseConfig([]byte("limits_refresh_interval: 1s\n")); err == nil {
		t.Fatal("expected error for too-short refresh interval")
	}
	if def := DefaultConfig(); !def.LimitsTracking || def.EnforceLimits {
		t.Fatalf("unexpected defaults: %#v", def)
	}
}
