package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

func signInAccount(t *testing.T, home, email string) {
	t.Helper()
	dir := agy.StateDir(home)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	token, _ := json.Marshal(map[string]string{"id_token_email": email})
	if err := os.WriteFile(filepath.Join(dir, "antigravity-oauth-token"), token, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readAgyAuthFiles(t *testing.T, authDir string) map[string]map[string]any {
	t.Helper()
	entries, err := os.ReadDir(authDir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]any{}
	for _, e := range entries {
		data, _ := os.ReadFile(filepath.Join(authDir, e.Name()))
		var meta map[string]any
		if json.Unmarshal(data, &meta) == nil {
			out[e.Name()] = meta
		}
	}
	return out
}

func TestEnsureAuthFileSyncsAccountsDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // default home is not signed in
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	authDir := t.TempDir()
	accountsDir := t.TempDir()
	signInAccount(t, filepath.Join(accountsDir, "work"), "work@example.com")
	signInAccount(t, filepath.Join(accountsDir, "personal"), "me@example.com")
	_ = os.MkdirAll(filepath.Join(accountsDir, "not-signed-in"), 0o755)

	cfg := agy.DefaultConfig()
	cfg.AccountsDir = accountsDir
	configYAML := []byte("auth-dir: " + authDir + "\n")
	ensureAuthFile(configYAML, cfg)

	files := readAgyAuthFiles(t, authDir)
	if len(files) != 2 {
		t.Fatalf("expected 2 auth files (no default, no unsigned account), got %v", files)
	}
	work := files["agy-relay-work@example.com.json"]
	if work == nil || work["type"] != "agy-relay" || work["home"] != filepath.Join(accountsDir, "work") {
		t.Fatalf("work auth file = %#v", work)
	}

	// A second sync must not duplicate accounts that already have an auth file.
	ensureAuthFile(configYAML, cfg)
	if got := len(readAgyAuthFiles(t, authDir)); got != 2 {
		t.Fatalf("resync created duplicates: %d files", got)
	}

	// Deleting a synced auth file must not recreate it on the next sync while its home stays marked.
	if err := os.Remove(filepath.Join(authDir, "agy-relay-work@example.com.json")); err != nil {
		t.Fatal(err)
	}
	ensureAuthFile(configYAML, cfg)
	files = readAgyAuthFiles(t, authDir)
	if len(files) != 1 || files["agy-relay-work@example.com.json"] != nil {
		t.Fatalf("deleted auth file was recreated: %v", files)
	}
	if !authFileIssued(filepath.Join(accountsDir, "work")) {
		t.Fatal("expected issued marker to remain in account home")
	}
}

func TestSyncAccountAuthFilesSkipsWhenMarkerCannotBeWritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory write permissions")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	authDir := t.TempDir()
	accountsDir := t.TempDir()
	roHome := filepath.Join(accountsDir, "readonly")
	signInAccount(t, roHome, "ro@example.com")
	if err := os.Chmod(roHome, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(roHome, 0o755) })

	cfg := agy.DefaultConfig()
	cfg.AccountsDir = accountsDir
	ensureAuthFile([]byte("auth-dir: "+authDir+"\n"), cfg)

	if files := readAgyAuthFiles(t, authDir); len(files) != 0 {
		t.Fatalf("expected no auth file issued when marker cannot be written, got %v", files)
	}
}

func TestEnsureAuthFileAccountsDirIgnoresProcessHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ANTIGRAVITY_EMAIL", "")
	t.Setenv("AGY_EMAIL", "")
	signInAccount(t, home, "default@example.com")
	authDir := t.TempDir()
	accountsDir := t.TempDir()
	signInAccount(t, filepath.Join(accountsDir, "work"), "work@example.com")

	cfg := agy.DefaultConfig()
	cfg.AccountsDir = accountsDir
	ensureAuthFile([]byte("auth-dir: "+authDir+"\n"), cfg)

	files := readAgyAuthFiles(t, authDir)
	def := files["agy-relay-default@example.com.json"]
	if def != nil {
		t.Fatalf("unexpected auth file for the process home, got %v", files)
	}
	if files["agy-relay-work@example.com.json"] == nil {
		t.Fatalf("expected the work account auth file, got %v", files)
	}
}

func TestQuotaFetchUsesAccountHome(t *testing.T) {
	home := t.TempDir()
	setupUsage(t)
	logPath := filepath.Join(t.TempDir(), "usage-home")
	t.Setenv("CPA_TEST_USAGE_HOME_LOG", logPath)

	req, _ := json.Marshal(map[string]any{"auth_index": "abc", "metadata": map[string]any{"type": "agy-relay", "home": home}})
	if _, err := handleMethod(methodQuotaFetch, req, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != home {
		t.Fatalf("quota fetch used home %q, want %q", got, home)
	}
}
