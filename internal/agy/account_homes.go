package agy

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// AuthHome keeps the configured path for the CLI and a common key for aliases.
type AuthHome struct {
	Path, Fingerprint string
	Disabled          bool
}

// ScanAuthHomes includes disabled credentials to prevent reimporting them.
// Only enabled credentials count towards a duplicate login warning.
func ScanAuthHomes(authDir string) ([]AuthHome, bool) {
	if authDir == "" {
		return nil, false
	}
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return nil, false
	}
	var homes []AuthHome
	activeHomes := map[string]int{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(authDir, entry.Name()))
		if err != nil {
			continue
		}
		var meta struct {
			Type     string `json:"type"`
			Disabled bool   `json:"disabled"`
			Home     string `json:"home"`
		}
		if json.Unmarshal(data, &meta) != nil || !strings.EqualFold(meta.Type, ProviderID) {
			continue
		}
		home, err := ValidateWorkdir(meta.Home)
		if err != nil {
			continue
		}
		key := SessionHome(home)
		homes = append(homes, AuthHome{Path: home, Fingerprint: key, Disabled: meta.Disabled})
		if !meta.Disabled {
			activeHomes[key]++
		}
	}
	warnDuplicateHomes(authDir, activeHomes)
	return homes, true
}

// Keep all active path aliases for process reconciliation. An empty path
// routes to the process HOME. An unreadable directory must not retire clients.
func enabledAgyHomes(authDir string) ([]string, bool) {
	accounts, ok := ScanAuthHomes(authDir)
	var homes []string
	seen := map[string]bool{}
	for _, account := range accounts {
		if account.Disabled || seen[account.Path] {
			continue
		}
		dir := account.Path
		if dir == "" {
			dir, _ = os.UserHomeDir()
		}
		if dir != "" && SignedIn(dir) {
			seen[account.Path] = true
			homes = append(homes, account.Path)
		}
	}
	return homes, ok
}

var homeWarnings struct {
	sync.Mutex
	dir    string
	counts map[string]int
}

// Remember only the current scan's duplicate fingerprints.
// Keep all credential records intact, including intentional aliases.
func warnDuplicateHomes(dir string, counts map[string]int) {
	duplicates := make(map[string]int)
	for key, n := range counts {
		if key != "" && n > 1 {
			duplicates[key] = n
		}
	}
	homeWarnings.Lock()
	prev := homeWarnings.counts
	if dir != homeWarnings.dir {
		prev = nil
	}
	homeWarnings.dir, homeWarnings.counts = dir, duplicates
	homeWarnings.Unlock()
	for key, n := range duplicates {
		if prev[key] != n {
			log.Printf("%s: WARN %d enabled auth files share the same AGY HOME (fingerprint %.12s), login and MCP capacity. Check the home fields.", PluginID, n, key)
		}
	}
}

func StateDir(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

var tokenFileNames = []string{
	"antigravity-oauth-token-unified",
	"antigravity-oauth-token",
}

// TokenFilePath returns the path to a non-empty agy OAuth token file under home,
// supporting both unified auth (antigravity-oauth-token-unified) and legacy
// auth (antigravity-oauth-token), or empty if none is present.
func TokenFilePath(home string) string {
	dir := StateDir(home)
	for _, name := range tokenFileNames {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Size() > 0 {
			return p
		}
	}
	return ""
}

// SignedIn reports whether agy has stored a login under home.
func SignedIn(home string) bool {
	return TokenFilePath(home) != ""
}

var authDirState struct {
	sync.RWMutex
	dir         string // Confirmed by the host or explicit in the configuration.
	fromHost    bool
	fallback    string // Only for discovery until CPA supplies its auth-dir.
	accountsDir string
}

// SetAuthDir remembers where CLIProxyAPI keeps its auth files.
func SetAuthDir(dir string) {
	authDirState.Lock()
	changed := dir != authDirState.dir
	authDirState.dir = dir
	authDirState.fromHost = dir != ""
	authDirState.fallback = ""
	accountsDir := authDirState.accountsDir
	authDirState.Unlock()
	if changed {
		warnAccountsDir(dir, accountsDir)
	}
}

// ConfigureAccountDirs rechecks the directories on reload. A host-reported
// auth-dir takes precedence over the plugin's configuration.
func ConfigureAccountDirs(configYAML []byte, accountsDir string) {
	dir := configuredAuthDir(configYAML)
	authDirState.Lock()
	if authDirState.fromHost {
		dir = authDirState.dir
	}
	changed := dir != authDirState.dir || accountsDir != authDirState.accountsDir
	authDirState.dir = dir
	authDirState.accountsDir = accountsDir
	if dir == "" {
		authDirState.fallback = defaultAuthDir()
	}
	authDirState.Unlock()
	if changed {
		warnAccountsDir(dir, accountsDir)
	}
}

// RememberAuthDir ignores requests without a host configuration.
func RememberAuthDir(dir string) {
	if dir = strings.TrimSpace(dir); dir != "" {
		SetAuthDir(dir)
	}
}

func warnAccountsDir(authDir, accountsDir string) {
	if authDir == "" || accountsDir == "" {
		return
	}
	root, err := filepath.Abs(expandHome(authDir))
	if err != nil {
		return
	}
	rel, err := filepath.Rel(root, accountsDir)
	if err == nil && filepath.IsLocal(rel) {
		log.Printf("%s: WARN accounts_dir is the same as or inside CPA's auth-dir. Move account homes outside auth-dir to prevent CPA from listing internal agy JSON files as OAuth accounts.", PluginID)
	}
}

func AuthDir() string {
	authDirState.RLock()
	defer authDirState.RUnlock()
	if authDirState.dir == "" {
		return authDirState.fallback
	}
	return authDirState.dir
}

func ResolveAuthDir(configYAML []byte) string {
	if dir := configuredAuthDir(configYAML); dir != "" {
		return dir
	}
	return defaultAuthDir()
}

func configuredAuthDir(configYAML []byte) string {
	for _, line := range strings.Split(string(configYAML), "\n") {
		line = strings.TrimSpace(stripYAMLComment(line))
		if line == "" {
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		key := normalizeConfigKey(strings.TrimSpace(line[:idx]))
		if key == "auth_dir" {
			val := unquoteYAMLScalar(strings.TrimSpace(line[idx+1:]))
			if val != "" {
				return expandHome(val)
			}
		}
	}

	return ""
}

func defaultAuthDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cli-proxy-api")
	}
	return ""
}

func expandHome(path string) string {
	trimmed := strings.TrimSpace(path)
	if strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, `~\`) || trimmed == "~" {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}
