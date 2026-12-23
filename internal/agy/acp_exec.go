package agy

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/toolcall"
)

const (
	acpImageMaxBytes     = 20 << 20
	acpImageFetchTimeout = 30 * time.Second
	acpMaxRedirects      = 5
)

// remoteFetchClientOverride lets tests inject an HTTP client without bypassing SSRF tests.
var remoteFetchClientOverride *http.Client

func isDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// Carrier-grade NAT (100.64.0.0/10) and documentation/benchmark ranges.
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if (ip4[0] == 192 && ip4[1] == 0 && (ip4[2] == 0 || ip4[2] == 2)) ||
			(ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19 || (ip4[1] == 51 && ip4[2] == 100))) ||
			(ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113) {
			return true
		}
	}
	return false
}

func validateRemoteURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid attachment URL: %w", err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported attachment URL scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("attachment URLs with embedded credentials are not allowed")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, fmt.Errorf("attachment URL has no host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, fmt.Errorf("attachment URL host %q is not allowed", host)
	}
	if ip := net.ParseIP(host); ip != nil && isDisallowedIP(ip) {
		return nil, fmt.Errorf("attachment URL IP %s is not allowed", ip)
	}
	return u, nil
}

func newSSRFSafeHTTPClient() *http.Client {
	if remoteFetchClientOverride != nil {
		return remoteFetchClientOverride
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var safeIPs []net.IPAddr
			for _, ipAddr := range ips {
				if isDisallowedIP(ipAddr.IP) {
					return nil, fmt.Errorf("refusing connection to non-public IP %s", ipAddr.IP)
				}
				safeIPs = append(safeIPs, ipAddr)
			}
			if len(safeIPs) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", host)
			}
			var lastErr error
			for _, ipAddr := range safeIPs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= acpMaxRedirects {
				return fmt.Errorf("too many redirects")
			}
			// Never forward signed query URLs across cross-origin redirects.
			req.Header.Del("Referer")
			_, err := validateRemoteURL(req.URL.String())
			return err
		},
	}
}

func fetchRemoteAttachment(rawURL string, maxBytes int64) ([]byte, string, error) {
	if _, err := validateRemoteURL(rawURL); err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpImageFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	client := newSSRFSafeHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetching attachment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("fetching attachment: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("fetching attachment: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, "", fmt.Errorf("attachment larger than %d bytes", maxBytes)
	}
	mime := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	return raw, mime, nil
}

// acpImageBlock turns a data URL or public http(s) URL into an ACP image block. Local paths are
// refused: in ACP mode nothing on the CLIProxyAPI host is readable through a request.
func acpImageBlock(ref string) (acpPromptBlock, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case strings.HasPrefix(ref, "data:"):
		comma := strings.IndexByte(ref, ',')
		if comma < 0 || !strings.Contains(ref[:comma], ";base64") {
			return nil, fmt.Errorf("unsupported data URL: base64 encoding is required")
		}
		mime := strings.TrimPrefix(strings.SplitN(ref[:comma], ";", 2)[0], "data:")
		data := ref[comma+1:]
		if _, err := base64.StdEncoding.DecodeString(data); err != nil {
			return nil, fmt.Errorf("invalid base64 image: %w", err)
		}
		return acpPromptBlock{"type": "image", "mimeType": nonEmpty(mime, "image/png"), "data": data}, nil
	case strings.HasPrefix(ref, "http://"), strings.HasPrefix(ref, "https://"):
		raw, mime, err := fetchRemoteAttachment(ref, acpImageMaxBytes)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(mime, "image/") {
			mime = http.DetectContentType(raw)
		}
		return acpPromptBlock{"type": "image", "mimeType": mime, "data": base64.StdEncoding.EncodeToString(raw)}, nil
	default:
		return nil, fmt.Errorf("only data: and https image URLs are accepted in acp mode")
	}
}

func buildACPBlocks(chatReq turnRequest, opts agyOptions, cfg Config) ([]acpPromptBlock, []string, error) {
	var attachments []acpPromptBlock
	prompt, err := buildChatPromptWithAttachments(chatReq, opts.ConversationID, cfg.Workdir, &attachments)
	if err != nil {
		return nil, nil, err
	}
	// Tool definitions must arrive in full even if the operator disabled splitting.
	contextTools := chatReq.nativeContext != "" || !chatReq.nativeTools && len(chatReq.Tools) > 0 && chatReq.promptToolNotice == ""
	if cfg.MaxPromptBytes == 0 && contextTools && len(prompt) > acpTextBudget {
		releaseMediaRefs(mediaPathsFromBlocks(attachments))
		return nil, nil, promptTooLargeErrorWithContext(len(prompt), acpTextBudget, len(chatReq.Messages), len(chatReq.Tools))
	}
	if cfg.MaxPromptBytes > 0 && cfg.MaxPromptAction == PromptActionError && len(prompt) > cfg.MaxPromptBytes {
		releaseMediaRefs(mediaPathsFromBlocks(attachments))
		log.Printf("cpa-agy-relay: rejecting oversized acp prompt (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", len(prompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools), opts.NativeModel)
		return nil, nil, promptTooLargeErrorWithContext(len(prompt), cfg.MaxPromptBytes, len(chatReq.Messages), len(chatReq.Tools))
	}
	blocks := []acpPromptBlock{{"type": "text", "text": prompt}}
	return append(blocks, attachments...), mediaPathsFromBlocks(attachments), nil
}

func executeNonStreamACP(req Request, cfg Config, opts agyOptions) (agyResult, error) {
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		return agyResult{}, err
	}
	defer plan.release()

	var result agyResult
	if plan.nativeCatalog != nil {
		result, err = plan.executeNativeMCP(context.Background(), req, nil, nil)
		if err == nil {
			err = plan.chatReq.validateAnswer(result)
		}
	} else {
		result, err = runACP(context.Background(), plan, nil, nil, nil)
	}
	if err != nil {
		plan.cancelCalls(req, result)
		result.checkpoint.discard()
	} else if result.checkpoint != nil {
		plan.retainNative(req, result)
	}
	return result, err
}

func (p *acpPlan) cancelCalls(req Request, result agyResult) {
	for _, call := range result.toolCalls {
		mcpTurns.cancelCall(call.ID, mcpScope(req, p.cfg, p.opts))
	}
}

func executeStreamACP(req Request, cfg Config, opts agyOptions) {
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		req.output.Close(req.StreamID, err)
		return
	}
	defer plan.release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := newResponseStream(req, "")
	start := func() { out.startKeepalive(streamKeepaliveInterval(cfg), func(error) { cancel() }) }
	var result agyResult
	chat := plan.chatReq
	var onText func(string) error
	if !chat.jsonOutput && chat.maxOutput == 0 && !chat.requiredTool {
		onText = out.text
	}
	if plan.nativeCatalog != nil {
		result, err = plan.executeNativeMCP(ctx, req, onText, start)
		if err == nil {
			err = plan.chatReq.validateAnswer(result)
		}
	} else {
		if len(chat.Tools) > 0 && onText != nil {
			// Forward ordinary text immediately. Once a possible tool payload starts,
			// hold that suffix until the complete response can be classified.
			onText = promptTextDeltas(out.text)
		}
		result, err = runACP(ctx, plan, onText, start, func() bool { return !out.hasSent() })
	}
	out.stopKeepalive()
	if sendErr := out.keepaliveFailure(); sendErr != nil {
		err = sendErr
	}
	if err == nil {
		// A client may immediately start its next request from the final event.
		// Finish indexing before sending it and revoke on delivery failure.
		if result.checkpoint != nil {
			plan.retainNative(req, result)
		}
		result.ConversationID = signedSessionID(cfg, req, result.ConversationID)
		err = out.finish(result)
	}
	if err != nil {
		plan.cancelCalls(req, result)
		result.checkpoint.discard()
		out.closeError(err, result.prompt.measurements()...)
	}
}

func promptTextDeltas(send func(string) error) func(string) error {
	var pending string
	var decided, hold bool
	const fence = "```tool_calls"
	return func(delta string) error {
		if hold {
			return nil
		}
		pending += delta
		if !decided {
			switch toolcall.ClassifyPrefix(pending) {
			case toolcall.PrefixMatch:
				hold = true
				return nil
			case toolcall.PrefixPending:
				return nil
			}
			decided = true
		}
		if i := strings.Index(pending, fence); i >= 0 {
			hold = true
			return send(pending[:i])
		}
		n := len(pending)
		for i := 1; i < len(fence) && i <= len(pending); i++ {
			if strings.HasSuffix(pending, fence[:i]) {
				n = len(pending) - i
			}
		}
		text := pending[:n]
		pending = pending[n:]
		return send(text)
	}
}

// safeGo runs fn on a goroutine that can never take the CLIProxyAPI process down with a panic.
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("cpa-agy-relay: %s panic: %v", name, r)
			}
		}()
		fn()
	}()
}
