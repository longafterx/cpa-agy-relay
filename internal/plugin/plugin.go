// Package plugin adapts CPA lifecycle, management and executor calls to the agy runtime.
package plugin

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

const (
	schemaVersion     = 6
	pluginDisplayName = "AgyRelay"
)

//go:embed assets/agy-relay.svg
var logoSVG []byte

var logoDataURL = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(logoSVG)

const (
	methodPluginRegister        = "plugin.register"
	methodPluginReconfigure     = "plugin.reconfigure"
	methodModelRegister         = "model.register"
	methodModelStatic           = "model.static"
	methodModelForAuth          = "model.for_auth"
	methodModelRoute            = "model.route"
	methodSchedulerPick         = "scheduler.pick"
	methodInterceptBefore       = "request.intercept_before"
	methodInterceptAfter        = "request.intercept_after"
	methodExecutorIdentifier    = "executor.identifier"
	methodExecutorExecute       = "executor.execute"
	methodExecutorExecuteStream = "executor.execute_stream"
	methodExecutorCountTokens   = "executor.count_tokens"
	methodExecutorHTTPRequest   = "executor.http_request"
	methodManagementRegister    = "management.register"
	methodManagementHandle      = "management.handle"
	methodQuotaIdentifier       = "quota.identifier"
	methodQuotaDescribe         = "quota.describe"
	methodQuotaFetch            = "quota.fetch"
	methodQuotaReset            = "quota.reset"
	methodAuthIdentifier        = "auth.identifier"
	methodAuthParse             = "auth.parse"
	methodAuthLoginStart        = "auth.login.start"
	methodAuthLoginPoll         = "auth.login.poll"
	methodAuthRefresh           = "auth.refresh"
	methodHostStreamEmit        = "host.stream.emit"
	methodHostStreamClose       = "host.stream.close"
	methodPluginQuiesce         = "plugin.quiesce"
	methodPluginShutdown        = "plugin.shutdown"
)

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Retryable  bool   `json:"retryable,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
	// RetryAfterSeconds feeds CLIProxyAPI's cooldown and the client Retry-After header.
	RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`
}

func errorDetail(e *agy.Error) *envelopeError {
	return &envelopeError{
		Code:              e.Code,
		Message:           e.Message,
		Retryable:         e.Retryable,
		HTTPStatus:        e.HTTPStatus,
		RetryAfterSeconds: e.RetryAfterSeconds,
	}
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version"`
}

type registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      metadata               `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}

type metadata struct {
	Name             string
	Version          string
	Author           string
	GitHubRepository string
	Logo             string
	ConfigFields     []configField
}

type configField struct {
	Name        string
	Type        string
	Default     any
	EnumValues  []string
	Description string
}

type registrationCapability struct {
	Scheduler                 bool     `json:"scheduler"`
	SchedulerAcrossPriorities bool     `json:"scheduler_across_priorities"`
	RequestInterceptor        bool     `json:"request_interceptor"`
	ModelRegistrar            bool     `json:"model_registrar"`
	ModelProvider             bool     `json:"model_provider"`
	ModelRouter               bool     `json:"model_router"`
	Executor                  bool     `json:"executor"`
	ExecutorModelScope        string   `json:"executor_model_scope"`
	ExecutorInputFormats      []string `json:"executor_input_formats"`
	ExecutorOutputFormats     []string `json:"executor_output_formats"`
	ManagementAPI             bool     `json:"management_api"`
	QuotaProvider             bool     `json:"quota_provider"`
	AuthProvider              bool     `json:"auth_provider"`
}

type identifierResponse struct {
	Identifier string `json:"identifier"`
}

type modelRegistrationResponse struct {
	Provider string      `json:"Provider"`
	Models   []agy.Model `json:"Models"`
}

type modelResponse struct {
	Provider string      `json:"Provider"`
	Models   []agy.Model `json:"Models"`
}

type authModelRequest struct {
	AuthID       string
	AuthProvider string
	Metadata     map[string]any
	Host         hostConfigSummary
}

// modelRouteRequest is the subset of pluginapi.ModelRouteRequest the router needs.
type modelRouteRequest struct {
	RequestedModel     string
	AvailableProviders []string
	Headers            http.Header
	Body               []byte
	Metadata           map[string]any
}

type modelRouteResponse struct {
	Handled    bool
	TargetKind string
	Target     string `json:",omitempty"`
	Reason     string
}

type executorHTTPResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type streamEmitRequest struct {
	StreamID string `json:"stream_id"`
	Payload  []byte `json:"payload,omitempty"`
	Error    string `json:"error,omitempty"`
}

type streamCloseRequest struct {
	UsageMeasurements []agy.UsageMeasurement `json:"usage_measurements,omitempty"`
	StreamID          string                 `json:"stream_id"`
	Error             string                 `json:"error,omitempty"`
	// ErrorDetail keeps the HTTP status, code and retry-after that Error alone cannot carry.
	// Hosts that predate it fall back to Error.
	ErrorDetail *envelopeError `json:"error_detail,omitempty"`
}

// Dispatch preserves the ABI distinction between a null method and an unknown method.
func Dispatch(method *string, request []byte, host HostCall) ([]byte, bool) {
	if method == nil {
		return mustErrorEnvelope(&agy.Error{Code: "invalid_method", Message: "method is required", HTTPStatus: 400}), false
	}
	raw, err := handleMethod(*method, request, host)
	if err != nil {
		return mustErrorEnvelope(agy.AsError(err)), false
	}
	return raw, true
}

func handleMethod(method string, request []byte, host HostCall) ([]byte, error) {
	switch method {
	case methodPluginRegister, methodPluginReconfigure:
		var req lifecycleRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, agy.NewError("invalid_config", "could not decode plugin configuration: "+err.Error(), 400)
			}
		}
		cfg, err := agy.ParseConfig(req.ConfigYAML)
		if err != nil {
			return nil, agy.NewError("invalid_config", err.Error(), 400)
		}
		agy.SetConfig(cfg)
		accountsDir, _ := accountsDirFor(cfg)
		agy.ConfigureAccountDirs(req.ConfigYAML, accountsDir)
		ensureAuthFile(req.ConfigYAML, cfg)
		return okEnvelope(pluginRegistration())

	case methodModelRegister:
		return okEnvelope(modelRegistrationResponse{Provider: agy.ProviderID, Models: agy.CachedModels(agy.CurrentConfig())})

	case methodModelStatic:
		return okEnvelope(modelResponse{Provider: agy.ProviderID, Models: agy.CachedModels(agy.CurrentConfig())})

	case methodModelForAuth:
		var req authModelRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode auth model request: "+err.Error(), 400)
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		models, err := agy.ModelsForAccount(req.Metadata)
		if err != nil {
			return nil, err
		}
		return okEnvelope(modelResponse{Provider: agy.ProviderID, Models: models})

	case methodModelRoute:
		return okEnvelope(modelRouteResponse{})

	case methodSchedulerPick:
		var req schedulerRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode scheduler request: "+err.Error(), 400)
		}
		pick, err := pickConversationAccount(req)
		if err != nil {
			return nil, err
		}
		return okEnvelope(pick)

	case methodInterceptBefore:
		var req struct {
			Model   string
			Headers http.Header
			Body    []byte
		}
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode interceptor request: "+err.Error(), 400)
		}
		var resp struct {
			Headers      http.Header `json:",omitempty"`
			ClearHeaders []string    `json:",omitempty"`
		}
		resp.Headers = conversationRoutingHeaders(req.Model, req.Body)
		// The scheduling hint is derived from the request, never from a client header.
		if req.Headers.Get(mcpNewHeader) != "" && resp.Headers.Get(mcpNewHeader) == "" {
			resp.ClearHeaders = []string{mcpNewHeader}
		}
		return okEnvelope(resp)

	case methodInterceptAfter:
		return okEnvelope(struct{}{})

	case methodExecutorIdentifier:
		return okEnvelope(identifierResponse{Identifier: agy.ProviderID})

	case methodExecutorExecute:
		var req agy.Request
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode executor request: "+err.Error(), 400)
		}
		resp, err := agy.Execute(req)
		if err != nil {
			return nil, err
		}
		return okEnvelope(resp)

	case methodExecutorExecuteStream:
		var req agy.Request
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode streaming executor request: "+err.Error(), 400)
		}
		resp, err := agy.StartStream(req, agy.StreamOutput{Emit: host.emitChunk, Close: host.closeStream, CloseWithUsage: host.closeWithUsage})
		if err != nil {
			return nil, err
		}
		return okEnvelope(resp)

	case methodExecutorCountTokens:
		var req agy.Request
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode count-tokens request: "+err.Error(), 400)
		}
		estimated, err := agy.CountTokens(req)
		if err != nil {
			return nil, err
		}
		payload, _ := json.Marshal(map[string]int{"total_tokens": estimated})
		return okEnvelope(agy.Response{Payload: payload, Headers: http.Header{"Content-Type": []string{"application/json"}}})

	case methodExecutorHTTPRequest:
		body, _ := json.Marshal(map[string]any{
			"error": map[string]string{
				"message": "raw executor HTTP bridging is not supported by cpa-agy-relay",
				"type":    "unsupported_operation",
			},
		})
		return okEnvelope(executorHTTPResponse{
			StatusCode: http.StatusNotImplemented,
			Headers:    http.Header{"Content-Type": []string{"application/json"}},
			Body:       body,
		})

	case methodManagementRegister:
		return okEnvelope(managementRegistrationResponse{
			Routes: []managementRoute{{
				Method:      http.MethodGet,
				Path:        limitsManagementPath,
				Description: "Antigravity usage limits (weekly and 5-hour quota per model group). Add ?refresh=1 to bypass the cache.",
			}, {
				Method:      http.MethodGet,
				Path:        accountsManagementPath,
				Description: "Antigravity accounts with their usage limits. Add ?refresh=1 to bypass the limits cache.",
			}},
			Resources: []resourceRoute{{
				Path:        accountsResourcePath,
				Menu:        "AgyRelay accounts",
				Description: "Add, disable and remove Antigravity CLI accounts and see their usage limits.",
			}},
		})

	case methodManagementHandle:
		var req managementRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode management request: "+err.Error(), 400)
		}
		return okEnvelope(handleManagement(req))

	case methodQuotaIdentifier:
		return okEnvelope(identifierResponse{Identifier: agy.ProviderID})

	case methodQuotaDescribe:
		return okEnvelope(quotaDescribeResponse{SupportedProviders: []string{agy.ProviderID}, DisplayName: pluginDisplayName})

	case methodQuotaFetch:
		var req quotaFetchRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, agy.NewError("invalid_request", "could not decode quota fetch request: "+err.Error(), 400)
			}
		}
		cfg, err := agy.WithAccount(agy.CurrentConfig(), req.Metadata)
		if err != nil {
			return nil, err
		}
		if !cfg.LimitsTracking {
			return nil, agy.NewError("limits_tracking_disabled", "limits tracking is disabled in the cpa-agy-relay configuration", http.StatusServiceUnavailable)
		}
		// CPA sends the same RPC for a manual refresh and a page load, and its
		// quota cards have no way to label historical values as stale.
		limits, _, err := agy.CurrentLimits(cfg, true)
		if err != nil {
			return nil, err
		}
		quota := quotaFetchFromLimits(limits)
		if quota == nil {
			return nil, agy.NewError("agy_quota_unavailable", "Antigravity usage limits are unavailable", http.StatusBadGateway)
		}
		return okEnvelope(quota)

	case methodAuthIdentifier:
		return okEnvelope(identifierResponse{Identifier: agy.ProviderID})

	case methodAuthParse:
		var req authParseRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode auth parse request: "+err.Error(), 400)
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		agy.ReconcileAccounts()
		return okEnvelope(parseAgyAuth(req))

	case methodAuthLoginStart:
		var req authLoginStartRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, agy.NewError("invalid_request", "could not decode login start request: "+err.Error(), 400)
			}
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		resp, err := startAgyLogin(agy.CurrentConfig())
		if err != nil {
			return nil, agy.NewError("agy_login_failed", err.Error(), http.StatusBadGateway)
		}
		return okEnvelope(resp)

	case methodAuthLoginPoll:
		var req authLoginPollRequest
		if err := json.Unmarshal(request, &req); err != nil {
			return nil, agy.NewError("invalid_request", "could not decode login poll request: "+err.Error(), 400)
		}
		agy.RememberAuthDir(req.Host.AuthDir)
		return okEnvelope(pollAgyLogin(req.State, agy.AuthDir()))

	case methodAuthRefresh:
		var req authRefreshRequest
		if len(request) > 0 {
			if err := json.Unmarshal(request, &req); err != nil {
				return nil, agy.NewError("invalid_request", "could not decode auth refresh request: "+err.Error(), 400)
			}
		}
		return okEnvelope(refreshAgyAuth(req))

	case methodQuotaReset:
		return okEnvelope(quotaResetResponse{Success: false, Message: "Antigravity quota cannot be reset by the plugin; it refreshes on the schedule reported by agy"})

	case methodPluginQuiesce:
		// CLIProxyAPI is replacing this instance (hot reload): release the resident agy processes
		// once in-flight turns finish, or they outlive the retired library.
		agy.Drain(10 * time.Minute)
		return okEnvelope(struct{}{})

	case methodPluginShutdown:
		agy.Retire()
		return okEnvelope(struct{}{})

	default:
		return nil, agy.NewError("unknown_method", fmt.Sprintf("unknown plugin method %q", method), 404)
	}
}

func pluginConfigFields() []configField {
	defaults := agy.DefaultConfig()
	fields := []configField{
		{
			Name: "binary_path", Type: "string", Default: defaults.BinaryPath,
			Description: "Path or command name for the official Antigravity CLI.",
		},
		{
			Name: "workdir", Type: "string", Default: defaults.Workdir,
			Description: "Base directory for relative inputs. ACP sessions use private tool-guarded directories.",
		},
		{
			Name: "request_timeout", Type: "string", Default: defaults.RequestTimeout,
			Description: "Time budget for an ACP turn or MCP tool chain. Use a positive duration such as 5m.",
		},
		{
			Name: "dangerously_skip_permissions", Type: "boolean", Default: defaults.DangerouslySkipPermissions,
			Description: "Legacy setting. Forwarded ACP requests always keep client-side permissions.",
		},
		{
			Name: "sandbox", Type: "boolean", Default: defaults.Sandbox,
			Description: "Enable to pass --sandbox to agy when the installed CLI supports it.",
		},
		{
			Name: "reasoning_effort", Type: "enum", Default: defaults.DefaultReasoningEffort,
			EnumValues: []string{"low", "medium", "high", "xhigh", "max"},
			Description: "Sets the reasoning effort for requests that omit it. " +
				"Leave empty to use the model's default for those requests.",
		},
		{
			Name: "limits_tracking", Type: "boolean", Default: defaults.LimitsTracking,
			Description: "Track account quota with the installed CLI (agy 1.1.11 or later). Quota lookups use no model tokens.",
		},
		{
			Name: "limits_refresh_interval", Type: "string", Default: defaults.LimitsRefreshInterval,
			Description: "Cache interval for background quota checks and passive reads (minimum 10s). Explicit refreshes and quota.fetch bypass it.",
		},
		{
			Name: "enforce_limits", Type: "boolean", Default: defaults.EnforceLimits,
			Description: "Return HTTP 429 before starting agy when the model's quota group is exhausted.",
		},
		{
			Name: "max_prompt_bytes", Type: "integer", Default: defaults.MaxPromptBytes,
			Description: "Prompts larger than this byte limit use max_prompt_action. " +
				"Zero disables splitting. Inline tool catalogs must still fit in 112 KiB.",
		},
		{
			Name: "max_prompt_action", Type: "enum", Default: defaults.MaxPromptAction,
			EnumValues: []string{agy.PromptActionSplit, agy.PromptActionError},
			Description: "With a nonzero limit, split accepts long prompts. " +
				"error rejects prompts over max_prompt_bytes with HTTP 413. " +
				"Accepted text over 112 KiB is split within the same ACP session on agy 1.5.17 or later.",
		},
		{
			Name: "stream_keepalive_interval", Type: "string", Default: defaults.StreamKeepaliveInterval,
			Description: "Send empty stream updates at this interval after agy starts a turn to keep proxies connected. " +
				"Use 15s or longer, or 0s to disable.",
		},
		{
			Name: "acp_tool_transport", Type: "enum", Default: defaults.ACPToolTransport,
			EnumValues:  []string{"mcp", "prompt"},
			Description: "mcp keeps calls native. Large catalogs move descriptions or full schemas to context. prompt uses isolated text-based client calls.",
		},
		{
			Name: "mcp_batch", Type: "boolean", Default: defaults.MCPBatch,
			Description: "Offer relay_batch for independent client tools when parallel_tool_calls is explicitly true. Disabled by default.",
		},
		{
			Name: "mcp_max_concurrent", Type: "integer", Default: defaults.MCPMaxConcurrent,
			Description: "Maximum live native MCP turns across all accounts, including those awaiting client results. Must be positive.",
		},
		{
			Name: "mcp_max_concurrent_per_account", Type: "integer", Default: defaults.MCPMaxConcurrentPerAccount,
			Description: "Limit live native MCP turns per account home. Zero applies only the global limit.",
		},
		{
			Name: "mcp_result_timeout", Type: "string", Default: defaults.MCPResultTimeout,
			Description: "Wait for client results per native MCP call or batch, up to the remaining request_timeout. Use a positive duration such as 5m.",
		},
		{
			Name: "conv_debug_file", Type: "string", Default: defaults.ConvDebugFile,
			Description: "Leave empty to disable ACP session reuse logging. " +
				"Set a JSONL file path to log session lookups and message excerpts.",
		},
		{
			Name: "accounts_dir", Type: "string", Default: defaults.AccountsDir,
			Description: "Panel logins use ~/.agy-relay-accounts when empty. " +
				"Set a directory to register its signed-in account homes for CPA rotation. " +
				"Keep it outside CPA's auth-dir to avoid importing internal JSON files as accounts.",
		},
	}
	for i, field := range fields {
		value := fmt.Sprint(field.Default)
		if value == "" {
			value = "empty"
		}
		fields[i].Description = "Defaults to " + value + ". " + field.Description
	}
	return fields
}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: schemaVersion,
		Metadata: metadata{
			Name:             pluginDisplayName,
			Logo:             logoDataURL,
			Version:          agy.Version,
			Author:           "longafterx and contributors",
			GitHubRepository: "https://github.com/longafterx/cpa-agy-relay",
			ConfigFields:     pluginConfigFields(),
		},
		Capabilities: registrationCapability{
			Scheduler:                 true,
			SchedulerAcrossPriorities: true,
			RequestInterceptor:        true,
			ModelRegistrar:            true,
			ModelProvider:             true,
			ModelRouter:               false,
			Executor:                  true,
			ExecutorModelScope:        "oauth",
			ExecutorInputFormats:      []string{"responses", "codex"},
			ExecutorOutputFormats:     []string{"responses", "codex"},
			ManagementAPI:             true,
			QuotaProvider:             true,
			AuthProvider:              true,
		},
	}
}

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func mustErrorEnvelope(pe *agy.Error) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: errorDetail(pe)})
	return raw
}

// Shutdown handles the native library shutdown callback.
func Shutdown() { agy.Shutdown() }
