package agy

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/longafterx/cpa-agy-relay/internal/process"
)

// Both CLI quota commands return the same report with per-model-group buckets.

type agyLimitBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	Window            string   `json:"window"`
	Disabled          bool     `json:"disabled"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

type LimitGroup struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Buckets     []agyLimitBucket `json:"buckets"`
}

type Limits struct {
	Description string       `json:"description"`
	Groups      []LimitGroup `json:"groups"`
}

type agyUsageCommandOutput struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command *struct {
		Name string `json:"name"`
		Data Limits `json:"data"`
	} `json:"command"`
}

// exhausted reports whether an enabled bucket has no quota left and has not reset yet.
func (b agyLimitBucket) exhausted(now time.Time) bool {
	if b.Disabled || b.RemainingFraction == nil || *b.RemainingFraction > 0 {
		return false
	}
	if reset, ok := b.resetAt(); ok && !reset.After(now) {
		return false
	}
	return true
}

func (b agyLimitBucket) resetAt() (time.Time, bool) {
	if strings.TrimSpace(b.ResetTime) == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, b.ResetTime)
	return t, err == nil
}

// groupModelSlugs returns slugified model names from "Models within this group: A, B, C".
func (g LimitGroup) groupModelSlugs() []string {
	desc := g.Description
	if idx := strings.IndexByte(desc, ':'); idx >= 0 {
		desc = desc[idx+1:]
	}
	var slugs []string
	for _, name := range strings.Split(desc, ",") {
		if slug := slugifyModelLabel(stripEffortLabel(name)); slug != "" {
			slugs = append(slugs, slug)
		}
	}
	return slugs
}

// groupForModel finds the limit group whose model list matches the native agy model,
// e.g. "claude-opus-4-6-thinking" belongs to the group listing "Claude Opus 4.6".
func (l *Limits) groupForModel(nativeModel string) *LimitGroup {
	if l == nil {
		return nil
	}
	slug := slugifyModelLabel(nativeModel)
	if slug == "" {
		return nil
	}
	var best *LimitGroup
	bestLen := 0
	for i := range l.Groups {
		for _, candidate := range l.Groups[i].groupModelSlugs() {
			if (slug == candidate || strings.HasPrefix(slug, candidate+"-")) && len(candidate) > bestLen {
				best = &l.Groups[i]
				bestLen = len(candidate)
			}
		}
	}
	return best
}

func parseAgyUsageOutput(raw []byte) (Limits, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Limits{}, fmt.Errorf("empty stdout")
	}
	var out agyUsageCommandOutput
	if err := json.Unmarshal(trimmed, &out); err != nil {
		// Fall back to the last JSON line if agy printed anything before the result.
		lines := bytes.Split(trimmed, []byte("\n"))
		if errLine := json.Unmarshal(bytes.TrimSpace(lines[len(lines)-1]), &out); errLine != nil {
			return Limits{}, fmt.Errorf("decode usage output: %w", err)
		}
	}
	if !strings.EqualFold(out.Status, "SUCCESS") {
		return Limits{}, fmt.Errorf("usage command ended with status %q: %s", out.Status, out.Error)
	}
	if out.Command == nil || out.Command.Name != "usage" {
		return Limits{}, fmt.Errorf("agy returned a response without a usage command report")
	}
	if len(out.Command.Data.Groups) == 0 {
		return Limits{}, fmt.Errorf("usage command returned no limit groups")
	}
	return out.Command.Data, nil
}

func fetchAgyLimits(cfg Config) (Limits, error) {
	if err := ValidateBinaryPath(cfg.BinaryPath); err != nil {
		return Limits{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cfg.BinaryPath = ResolveBinaryPath(cfg.BinaryPath)
	version, err := runQuotaCommand(ctx, cfg, "--version")
	if err != nil {
		return Limits{}, err
	}
	args, err := quotaCommandArgs(string(version))
	if err != nil {
		return Limits{}, err
	}
	raw, err := runQuotaCommand(ctx, cfg, args...)
	if err != nil {
		return Limits{}, err
	}
	return parseAgyUsageOutput(raw)
}

// Choose the built-in command before running it. Older CLIs can interpret unknown commands as prompts.
func quotaCommandArgs(version string) ([]string, error) {
	version = strings.TrimSpace(version)
	parts := strings.Split(strings.TrimPrefix(version, "v"), ".")
	var release [3]uint64
	if len(parts) != len(release) {
		return nil, fmt.Errorf("unrecognized agy release %q for quota tracking", version)
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("unrecognized agy release %q for quota tracking", version)
		}
		release[i] = n
	}
	switch {
	case slices.Compare(release[:], []uint64{1, 5, 22}) >= 0:
		return []string{"usage", "--json"}, nil
	case slices.Compare(release[:], []uint64{1, 1, 11}) >= 0:
		// The CLI handles this fixed slash command without starting a model turn.
		return []string{"-p", "/usage", "--output-format", "json"}, nil
	default:
		return nil, fmt.Errorf("quota tracking requires agy 1.1.11 or later (installed %s)", version)
	}
}

func runQuotaCommand(ctx context.Context, cfg Config, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, cfg.BinaryPath, args...)
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	applyAccountEnv(cmd, cfg)
	process.ConfigureGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, classifyAgyError(err, stderr.String())
	}
	process.Children.Add(cmd)
	errWait := cmd.Wait()
	process.Children.Remove(cmd)

	if ctx.Err() != nil {
		return nil, classifyAgyError(ctx.Err(), stderr.String())
	}
	if errWait != nil {
		return nil, classifyAgyError(errWait, stderr.String())
	}
	return stdout.Bytes(), nil
}

type limitsCache struct {
	sync.Mutex
	limits     *Limits
	fetchedAt  time.Time
	binaryPath string
	lastErr    error
	stale      bool
	refreshing bool
}

// limitsState holds one cache per account home ("" is the CLIProxyAPI process HOME).
var limitsState = struct {
	sync.Mutex
	byHome map[string]*limitsCache
}{byHome: map[string]*limitsCache{}}

// fetchLimitsFunc is swapped out in tests.
var fetchLimitsFunc = fetchAgyLimits

func limitsRefreshInterval(cfg Config) time.Duration {
	d, err := time.ParseDuration(cfg.LimitsRefreshInterval)
	if err != nil || d <= 0 {
		return time.Minute
	}
	return d
}

func limitsCacheFor(cfg Config) *limitsCache {
	limitsState.Lock()
	defer limitsState.Unlock()
	c := limitsState.byHome[cfg.AccountHome]
	if c == nil {
		c = &limitsCache{}
		limitsState.byHome[cfg.AccountHome] = c
	}
	return c
}

func invalidateLimits() {
	limitsState.Lock()
	limitsState.byHome = map[string]*limitsCache{}
	limitsState.Unlock()
}

// markLimitsStale forces the next lookup to refresh, e.g. after agy reports a quota error.
func markLimitsStale() {
	limitsState.Lock()
	defer limitsState.Unlock()
	for _, c := range limitsState.byHome {
		c.Lock()
		c.stale = true
		c.Unlock()
	}
}

func (c *limitsCache) needsRefreshLocked(cfg Config) bool {
	return c.stale || c.binaryPath != cfg.BinaryPath || time.Since(c.fetchedAt) >= limitsRefreshInterval(cfg)
}

func (c *limitsCache) store(cfg Config, limits Limits, err error) {
	c.Lock()
	defer c.Unlock()
	binaryChanged := c.binaryPath != cfg.BinaryPath
	c.refreshing = false
	c.fetchedAt = time.Now()
	c.binaryPath = cfg.BinaryPath
	c.stale = false
	c.lastErr = err
	if err == nil {
		c.limits = &limits
	} else if binaryChanged {
		c.limits = nil
	}
}

// CurrentLimits returns the cached limits, refreshing synchronously when they are stale.
func CurrentLimits(cfg Config, refresh bool) (*Limits, time.Time, error) {
	c := limitsCacheFor(cfg)
	c.Lock()
	if !refresh && !c.needsRefreshLocked(cfg) {
		limits, fetchedAt, lastErr := c.limits, c.fetchedAt, c.lastErr
		c.Unlock()
		return limits, fetchedAt, lastErr
	}
	c.refreshing = true
	c.Unlock()

	limits, err := fetchLimitsFunc(cfg)
	c.store(cfg, limits, err)

	c.Lock()
	defer c.Unlock()
	return c.limits, c.fetchedAt, c.lastErr
}

// cachedLimits never blocks on agy: it returns what is cached and refreshes in the background.
func cachedLimits(cfg Config) *Limits {
	c := limitsCacheFor(cfg)
	c.Lock()
	defer c.Unlock()
	if c.needsRefreshLocked(cfg) && !c.refreshing {
		c.refreshing = true
		go func() {
			limits, err := fetchLimitsFunc(cfg)
			c.store(cfg, limits, err)
		}()
	}
	if c.binaryPath != cfg.BinaryPath {
		return nil
	}
	return c.limits
}

// checkModelLimits rejects a request up front when the model's quota group is known to be exhausted.
func checkModelLimits(cfg Config, nativeModel string) error {
	if !cfg.LimitsTracking || !cfg.EnforceLimits {
		return nil
	}
	group := cachedLimits(cfg).groupForModel(nativeModel)
	if group == nil {
		return nil
	}
	now := time.Now()
	for _, b := range group.Buckets {
		if !b.exhausted(now) {
			continue
		}
		msg := fmt.Sprintf("Antigravity %s limit for %s is exhausted", nonEmpty(b.Window, b.ID), group.Name)
		retryAfter := 0
		if reset, ok := b.resetAt(); ok {
			msg += fmt.Sprintf("; resets at %s (in %s)", reset.UTC().Format(time.RFC3339), reset.Sub(now).Round(time.Minute))
			retryAfter = int(math.Ceil(reset.Sub(now).Seconds()))
		}
		return &Error{Code: "agy_quota_exhausted", Message: msg, HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: retryAfter}
	}
	return nil
}

// limitHeaders describes the quota group of a model as response headers.
func limitHeaders(cfg Config, nativeModel string) http.Header {
	if !cfg.LimitsTracking {
		return nil
	}
	group := cachedLimits(cfg).groupForModel(nativeModel)
	if group == nil {
		return nil
	}
	h := http.Header{}
	h.Set("X-AGY-Limit-Group", group.Name)
	for _, b := range group.Buckets {
		window := strings.TrimSpace(b.Window)
		if window == "" {
			window = b.ID
		}
		prefix := "X-AGY-Limit-" + http.CanonicalHeaderKey(window)
		switch {
		case b.Disabled:
			h.Set(prefix+"-Remaining", "disabled")
		case b.RemainingFraction != nil:
			h.Set(prefix+"-Remaining", formatPercent(*b.RemainingFraction))
		}
		if reset, ok := b.resetAt(); ok {
			h.Set(prefix+"-Reset", reset.UTC().Format(time.RFC3339))
		}
	}
	return h
}

func formatPercent(fraction float64) string {
	return strconv.FormatFloat(math.Round(fraction*1000)/10, 'f', -1, 64) + "%"
}

func mergeHeaders(dst, src http.Header) {
	for k, values := range src {
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}
