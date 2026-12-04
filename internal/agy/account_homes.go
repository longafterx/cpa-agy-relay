package agy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// enabledAgyHomes lists the homes of enabled, signed-in agy auth files, deduped. An empty entry is
// the process HOME, which an auth file without a home runs against. The boolean reports whether
// authDir could be read, so callers can distinguish zero enabled accounts from an unconfigured dir.
func enabledAgyHomes(authDir string) ([]string, bool) {
	if authDir == "" {
		return nil, false
	}
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return nil, false
	}
	var homes []string
	seen := map[string]bool{}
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
		if json.Unmarshal(data, &meta) != nil || !strings.EqualFold(meta.Type, ProviderID) || meta.Disabled {
			continue
		}
		home := ""
		if strings.TrimSpace(meta.Home) != "" {
			validated, err := ValidateWorkdir(meta.Home)
			if err != nil || !SignedIn(validated) {
				continue
			}
			home = validated
		} else {
			processHome, err := os.UserHomeDir()
			if err != nil || !SignedIn(processHome) {
				continue
			}
		}
		if !seen[home] {
			seen[home] = true
			homes = append(homes, home)
		}
	}
	return homes, true
}

func StateDir(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

// SignedIn reports whether agy has stored a login under home.
func SignedIn(home string) bool {
	info, err := os.Stat(filepath.Join(StateDir(home), "antigravity-oauth-token"))
	return err == nil && !info.IsDir() && info.Size() > 0
}

var authDirState struct {
	sync.RWMutex
	dir string
}

// SetAuthDir remembers where CLIProxyAPI keeps its auth files.
func SetAuthDir(dir string) {
	authDirState.Lock()
	authDirState.dir = dir
	authDirState.Unlock()
}

// RememberAuthDir records the auth-dir the host reports with auth requests. It is authoritative,
// unlike the guess made from the plugin's own config section at registration.
func RememberAuthDir(dir string) {
	if dir = strings.TrimSpace(dir); dir != "" {
		SetAuthDir(dir)
	}
}

func AuthDir() string {
	authDirState.RLock()
	defer authDirState.RUnlock()
	return authDirState.dir
}

func ResolveAuthDir(configYAML []byte) string {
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

	// Default fallback: ~/.cli-proxy-api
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
