package plugin

import (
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
	Handled bool
	AuthID  string `json:",omitempty"`
}

// CLIProxyAPI applies model support, disabled status and cooldowns first.
// Only native resumes and explicit handoffs override its strategy.
func pickConversationAccount(req schedulerRequest) (schedulerResponse, error) {
	if !containsFold(req.Providers, agy.ProviderID) && !strings.EqualFold(req.Provider, agy.ProviderID) {
		return schedulerResponse{}, nil
	}
	if id := req.Options.Headers.Get(mcpRoutingHeader); strings.HasPrefix(id, agy.MCPCallPrefix) {
		return pickMCPAccount(id, req.Candidates)
	}
	owner, handoff, err := agy.ConversationOwner(req.Options.Headers, req.Options.Metadata)
	if err != nil || owner == "" {
		return schedulerResponse{}, err
	}
	var best schedulerResponse
	var priority int
	for _, candidate := range req.Candidates {
		home := candidate.Attributes[agy.SessionHomeAttribute]
		if candidate.ID == "" || !strings.EqualFold(candidate.Provider, agy.ProviderID) || home == "" {
			continue
		}
		sameHome := home == owner
		if (sameHome && handoff) || (!sameHome && !handoff) {
			continue
		}
		if !best.Handled || candidate.Priority > priority || (candidate.Priority == priority && candidate.ID < best.AuthID) {
			best = schedulerResponse{Handled: true, AuthID: candidate.ID}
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

// The scheduler sees headers and metadata, not the JSON body.
func conversationRoutingHeaders(body []byte) http.Header {
	if id := nativeResultID(body); id != "" {
		return http.Header{mcpRoutingHeader: []string{id}}
	}
	if id := agy.RoutingConversationID(body); id != "" {
		return http.Header{http.CanonicalHeaderKey(agy.ConversationHeader): []string{id}}
	}
	return nil
}

func containsFold(values []string, target string) bool {
	for _, v := range values {
		if strings.EqualFold(strings.TrimSpace(v), target) {
			return true
		}
	}
	return false
}
