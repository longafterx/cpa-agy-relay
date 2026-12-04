package plugin

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

var limitsManagementPath = "/" + agy.ProviderID + "/limits"

// Management API wire types. The host's structs carry no json tags, so Go field names are the keys.
type managementRegistrationResponse struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []resourceRoute   `json:"resources,omitempty"`
}

// resourceRoute is a browser page served without management auth, listed in the UI sidebar.
type resourceRoute struct {
	Path        string
	Menu        string
	Description string
}

type managementRoute struct {
	Method      string
	Path        string
	Description string
}

type managementRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Query   map[string][]string
	Body    []byte
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type limitsReport struct {
	Provider    string           `json:"provider"`
	Tracking    bool             `json:"tracking"`
	FetchedAt   string           `json:"fetched_at,omitempty"`
	Description string           `json:"description,omitempty"`
	Groups      []agy.LimitGroup `json:"groups"`
	Error       string           `json:"error,omitempty"`
}

func handleManagement(req managementRequest) managementResponse {
	path := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(req.Path), "/v0/management"), "/")
	// Resource pages are served without management auth: only the static page lives there.
	if page, ok := strings.CutPrefix(path, "/v0/resource/plugins/"+agy.PluginID); ok {
		if page != accountsResourcePath {
			return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "unknown cpa-agy-relay resource"})
		}
		return accountsPageResponse()
	}
	if method := strings.ToUpper(strings.TrimSpace(req.Method)); method != "" && method != http.MethodGet {
		return jsonManagementResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
	refresh := false
	if v := firstQueryValue(req.Query, "refresh"); v != "" && v != "0" && !strings.EqualFold(v, "false") {
		refresh = true
	}

	switch path {
	case limitsManagementPath:
	case accountsManagementPath:
		resp := jsonManagementResponse(http.StatusOK, listAccounts(agy.CurrentConfig(), agy.AuthDir(), refresh))
		resp.Headers.Set("Cache-Control", "no-store")
		return resp
	default:
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "unknown cpa-agy-relay management route"})
	}

	cfg := agy.CurrentConfig()
	report := limitsReport{Provider: agy.ProviderID, Tracking: cfg.LimitsTracking, Groups: []agy.LimitGroup{}}
	if !cfg.LimitsTracking {
		return jsonManagementResponse(http.StatusOK, report)
	}
	limits, fetchedAt, err := agy.CurrentLimits(cfg, refresh)
	if limits != nil {
		report.Description = limits.Description
		report.Groups = limits.Groups
	}
	if !fetchedAt.IsZero() {
		report.FetchedAt = fetchedAt.UTC().Format(time.RFC3339)
	}
	status := http.StatusOK
	if err != nil {
		report.Error = err.Error()
		if limits == nil {
			status = http.StatusBadGateway
		}
	}
	return jsonManagementResponse(status, report)
}

func firstQueryValue(query map[string][]string, key string) string {
	if values := query[key]; len(values) > 0 {
		return strings.TrimSpace(values[0])
	}
	return ""
}

func jsonManagementResponse(status int, body any) managementResponse {
	raw, _ := json.Marshal(body)
	return managementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       raw,
	}
}

// Quota provider wire types (CLIProxyAPI's pluginapi.Quota* structs).
type quotaDescribeResponse struct {
	SupportedProviders []string `json:"supported_providers,omitempty"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportsReset      bool     `json:"supports_reset,omitempty"`
}

// quotaFetchRequest is the subset of pluginapi.QuotaFetchRequest needed to pick the account.
type quotaFetchRequest struct {
	Metadata map[string]any `json:"metadata,omitempty"`
}

type quotaFetchResponse struct {
	Groups []quotaGroup `json:"groups,omitempty"`
}

type quotaGroup struct {
	DisplayName string        `json:"displayName,omitempty"`
	Buckets     []quotaBucket `json:"buckets,omitempty"`
}

type quotaBucket struct {
	Window            string  `json:"window,omitempty"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
	Description       string  `json:"description,omitempty"`
}

type quotaResetResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

func quotaFetchFromLimits(limits *agy.Limits) quotaFetchResponse {
	var out quotaFetchResponse
	for _, g := range limits.Groups {
		group := quotaGroup{DisplayName: g.Name}
		for _, b := range g.Buckets {
			remaining := 1.0
			if b.RemainingFraction != nil && !b.Disabled {
				remaining = *b.RemainingFraction
			}
			group.Buckets = append(group.Buckets, quotaBucket{
				Window:            firstNonBlank(b.Window, b.ID),
				RemainingFraction: remaining,
				ResetTime:         b.ResetTime,
				Description:       firstNonBlank(b.Description, b.Name),
			})
		}
		out.Groups = append(out.Groups, group)
	}
	return out
}

func firstNonBlank(value, fallback string) string {
	if value = strings.TrimSpace(value); value != "" {
		return value
	}
	return fallback
}
