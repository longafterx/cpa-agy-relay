package plugin

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

type schedulerRequest struct {
	Provider  string
	Providers []string
	Options   struct {
		Headers  http.Header
		Metadata map[string]any
	}
	Candidates []schedulerCandidate
}

type schedulerCandidate struct {
	ID         string
	Provider   string
	Priority   int
	Attributes map[string]string
}

type schedulerResponse struct {
	Handled           bool
	AuthID            string   `json:",omitempty"`
	ExcludeCandidates []string `json:",omitempty"`
}

// CLIProxyAPI applies model support, disabled status and cooldowns first.
// Preserve its normal strategy unless a binding or a saturated account requires a different pick.
func pickConversationAccount(req schedulerRequest) (schedulerResponse, error) {
	if !containsFold(req.Providers, agy.ProviderID) && !strings.EqualFold(req.Provider, agy.ProviderID) {
		return schedulerResponse{}, nil
	}
	if id := req.Options.Headers.Get(mcpRoutingHeader); strings.HasPrefix(id, agy.MCPCallPrefix) {
		return pickMCPAccount(id, req.Candidates)
	}
	owner, handoff, err := agy.ConversationOwner(req.Options.Headers, req.Options.Metadata)
	if err != nil {
		return schedulerResponse{}, err
	}
	var busy map[string]bool
	if req.Options.Headers.Get(mcpNewHeader) == "1" && (owner == "" || handoff) {
		cfg := agy.CurrentConfig()
		if cfg.ACPToolTransport == "mcp" {
			busy = agy.MCPBusyHomes(cfg.MCPMaxConcurrentPerAccount)
		}
	}
	// Let CPA keep its own model, priority, affinity and rotation policies.
	// An all-busy snapshot can go stale. Let the executor make the final
	// admission check instead of making the provider appear unavailable.
	if owner == "" {
		var excluded []string
		if len(busy) > 0 {
			for _, candidate := range req.Candidates {
				if candidate.ID != "" && strings.EqualFold(candidate.Provider, agy.ProviderID) &&
					busy[candidate.Attributes[agy.SessionHomeAttribute]] {
					excluded = append(excluded, candidate.ID)
				}
			}
		}
		if len(excluded) == len(req.Candidates) {
			excluded = nil
		}
		return schedulerResponse{ExcludeCandidates: excluded}, nil
	}
	var best schedulerResponse
	var bestBusy bool
	var priority int
	for _, candidate := range req.Candidates {
		home := candidate.Attributes[agy.SessionHomeAttribute]
		if candidate.ID == "" || !strings.EqualFold(candidate.Provider, agy.ProviderID) || home == "" {
			continue
		}
		sameHome := home == owner
		if sameHome == handoff {
			continue
		}
		// Prefer a free alternate. If all are full, preserve the normal
		// handoff choice and let the executor return a request-scoped 503.
		preferred := candidate.Priority > priority || (candidate.Priority == priority && candidate.ID < best.AuthID)
		if !best.Handled || (bestBusy && !busy[home]) || (bestBusy == busy[home] && preferred) {
			best = schedulerResponse{Handled: true, AuthID: candidate.ID}
			bestBusy = busy[home]
			priority = candidate.Priority
		}
	}
	if !best.Handled {
		if handoff {
			return best, agy.AlternateUnavailable()
		}
		return best, agy.OwnerUnavailable()
	}
	return best, nil
}

const mcpNewHeader = "X-Agy-Relay-Mcp-New"

// The scheduler sees headers and metadata, not the JSON body. This hint
// never reserves capacity or overrides a pending result's existing owner.
func conversationRoutingHeaders(model string, body []byte) http.Header {
	if id := nativeResultID(body); id != "" {
		return http.Header{mcpRoutingHeader: []string{id}}
	}
	var headers http.Header
	if id := agy.RoutingConversationID(body); id != "" {
		headers = http.Header{http.CanonicalHeaderKey(agy.ConversationHeader): []string{id}}
	}
	cfg := agy.CurrentConfig()
	if cfg.ACPToolTransport == "mcp" && cfg.MCPMaxConcurrentPerAccount > 0 && hasClientTools(model, body) {
		if headers == nil {
			headers = make(http.Header)
		}
		headers.Set(mcpNewHeader, "1")
	}
	return headers
}

func hasClientTools(model string, body []byte) bool {
	if model != "" && !strings.HasPrefix(model, agy.ProviderID+"/") {
		return false
	}
	type tool struct {
		Type     string
		Deferred bool `json:"defer_loading"`
	}
	var req struct {
		Model      string
		Tools      []tool
		Additional []tool `json:"additional_tools"`
	}
	if json.Unmarshal(body, &req) != nil || (model == "" && req.Model != "" && !strings.HasPrefix(req.Model, agy.ProviderID+"/")) {
		return false
	}
	for _, def := range append(req.Tools, req.Additional...) {
		if !def.Deferred && def.Type != "web_search" {
			return true
		}
	}
	return false
}

func containsFold(values []string, target string) bool {
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), target) {
			return true
		}
	}
	return false
}
