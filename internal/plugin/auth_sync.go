package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

const accountFilePrefix = agy.ProviderID + "-"

// ensureAuthFile ensures an auth file for the agy provider is present in CLIProxyAPI's
// auth-dir so the credential and quota card are displayed in CLIProxyAPI's management UI.
// With accounts_dir set, every signed-in account home in it gets its own auth file,
// so CLIProxyAPI schedules the accounts like any other multi-credential provider.
func ensureAuthFile(configYAML []byte, cfg agy.Config) {
	authDir := agy.ResolveAuthDir(configYAML)
	if authDir == "" {
		return
	}
	if info, err := os.Stat(authDir); err != nil || !info.IsDir() {
		return
	}

	// Check which agy auth files already exist.
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return
	}

	knownHomes := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		filePath := filepath.Join(authDir, entry.Name())
		data, errRead := os.ReadFile(filePath)
		if errRead != nil {
			continue
		}
		var meta struct {
			Type string `json:"type"`
			Home string `json:"home"`
		}
		if errParse := json.Unmarshal(data, &meta); errParse == nil && strings.EqualFold(meta.Type, agy.ProviderID) {
			if home, errHome := agy.ValidateWorkdir(meta.Home); errHome == nil && home != "" {
				knownHomes[home] = true
				_ = markAuthFileIssued(home)
			}
		}
	}

	if cfg.AccountsDir != "" {
		syncAccountAuthFiles(authDir, cfg.AccountsDir, knownHomes)
	}
}

// syncAccountAuthFiles adds an auth file for every signed-in account home under accountsDir
// that no existing auth file points at. Accounts are signed in with HOME=<accountsDir>/<name> agy.
func syncAccountAuthFiles(authDir, accountsDir string, knownHomes map[string]bool) {
	entries, err := os.ReadDir(accountsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		home := filepath.Join(accountsDir, entry.Name())
		if knownHomes[home] || authFileIssued(home) || !agy.SignedIn(home) {
			continue
		}
		email := emailFromHome(home)
		if email == "" {
			email = entry.Name()
		}
		targetPath := filepath.Join(authDir, accountFilePrefix+sanitizeEmailForFilename(email)+".json")
		if _, errStat := os.Stat(targetPath); errStat == nil {
			targetPath = filepath.Join(authDir, accountFilePrefix+sanitizeEmailForFilename(email)+"-"+sanitizeEmailForFilename(entry.Name())+".json")
			if _, errStat := os.Stat(targetPath); errStat == nil {
				continue
			}
		}
		if writeAgyAuthFile(targetPath, email, home) {
			knownHomes[home] = true
		}
	}
}

func writeAgyAuthFile(path, email, home string) bool {
	content := map[string]any{
		"type":     agy.ProviderID,
		"email":    email,
		"label":    email,
		"disabled": false,
	}
	if home != "" {
		content["home"] = home
	}
	encoded, errMarshal := json.MarshalIndent(content, "", "  ")
	if errMarshal != nil {
		return false
	}
	marker := ""
	hadMarker := false
	if home != "" {
		marker = filepath.Join(home, authFileIssuedMarker)
		_, errStat := os.Stat(marker)
		hadMarker = errStat == nil
		if !hadMarker {
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				return false
			}
		}
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		if marker != "" && !hadMarker {
			_ = os.Remove(marker)
		}
		return false
	}
	return true
}

// authFileIssuedMarker sits in an account home once an auth file was created for it, so an auth
// file deleted in the panel stays deleted instead of being recreated from the signed-in home.
const authFileIssuedMarker = "." + agy.PluginID + "-auth-file-issued"

func markAuthFileIssued(home string) error {
	marker := filepath.Join(home, authFileIssuedMarker)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	return os.WriteFile(marker, nil, 0o600)
}

func authFileIssued(home string) bool {
	_, err := os.Stat(filepath.Join(home, authFileIssuedMarker))
	return err == nil
}

// emailFromHome reads the signed-in account's email from the agy state under home.
func emailFromHome(home string) string {
	tokenPath := filepath.Join(agy.StateDir(home), "antigravity-oauth-token")
	if data, errRead := os.ReadFile(tokenPath); errRead == nil && len(data) > 0 {
		var tokenData struct {
			IDTokenEmail string `json:"id_token_email"`
			Email        string `json:"email"`
		}
		if errJSON := json.Unmarshal(data, &tokenData); errJSON == nil {
			if strings.TrimSpace(tokenData.IDTokenEmail) != "" {
				return strings.TrimSpace(tokenData.IDTokenEmail)
			}
			if strings.TrimSpace(tokenData.Email) != "" {
				return strings.TrimSpace(tokenData.Email)
			}
		}
	}

	settingsPath := filepath.Join(agy.StateDir(home), "settings.json")
	if data, errRead := os.ReadFile(settingsPath); errRead == nil && len(data) > 0 {
		var settingsData struct {
			Email string `json:"email"`
			User  string `json:"user"`
		}
		if errJSON := json.Unmarshal(data, &settingsData); errJSON == nil {
			if strings.TrimSpace(settingsData.Email) != "" {
				return strings.TrimSpace(settingsData.Email)
			}
			if strings.TrimSpace(settingsData.User) != "" {
				return strings.TrimSpace(settingsData.User)
			}
		}
	}

	return ""
}

func sanitizeEmailForFilename(email string) string {
	var b strings.Builder
	for _, r := range email {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '@' || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	res := b.String()
	if res == "" {
		return "account"
	}
	return res
}
