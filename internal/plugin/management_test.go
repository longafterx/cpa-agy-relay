package plugin

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

func TestHandleManagementLimits(t *testing.T) {
	for _, tt := range []struct{ name, legacy string }{
		{name: "standalone", legacy: "0"},
		{name: "slash command", legacy: "1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CPA_TEST_LEGACY_USAGE", tt.legacy)
			setupUsage(t)
			resp := handleManagement(managementRequest{Method: "GET", Path: "/v0/management/agy-relay/limits"})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d body=%s", resp.StatusCode, resp.Body)
			}
			var report limitsReport
			if err := json.Unmarshal(resp.Body, &report); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if report.Provider != "agy-relay" || len(report.Groups) != 2 || report.FetchedAt == "" {
				t.Fatalf("unexpected report: %#v", report)
			}
		})
	}

	if resp := handleManagement(managementRequest{Method: "GET", Path: "/v0/management/agy-relay/other"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown route status = %d", resp.StatusCode)
	}
}

func TestHandleManagementLimitsFetchError(t *testing.T) {
	setupUsage(t)
	t.Setenv("CPA_TEST_USAGE_ERROR", "agy not logged in")
	resp := handleManagement(managementRequest{Method: "GET", Path: "/agy-relay/limits"})
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(resp.Body), "agy not logged in") {
		t.Fatalf("status = %d body=%s", resp.StatusCode, resp.Body)
	}
}

func TestQuotaFetchFromLimits(t *testing.T) {
	limits := fixtureLimits(t)
	out := quotaFetchFromLimits(&limits)
	if len(out.Groups) != 2 || out.Groups[1].DisplayName != "Claude and GPT models" {
		t.Fatalf("unexpected groups: %#v", out.Groups)
	}
	if b := out.Groups[1].Buckets[0]; b.Window != "weekly" || b.RemainingFraction != 0 {
		t.Fatalf("unexpected weekly bucket: %#v", b)
	}
	if b := out.Groups[1].Buckets[1]; b.RemainingFraction != 1 {
		t.Fatalf("disabled bucket should report full remaining: %#v", b)
	}
}

func fixtureLimits(t *testing.T) agy.Limits {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/usage.json")
	if err != nil {
		t.Fatal(err)
	}
	var sample struct{ Command struct{ Data agy.Limits } }
	if err := json.Unmarshal(raw, &sample); err != nil {
		t.Fatal(err)
	}
	return sample.Command.Data
}
