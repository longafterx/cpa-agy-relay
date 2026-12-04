package agy

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParsePluginConfigAccountsDir(t *testing.T) {
	dir := t.TempDir()
	cfg, err := ParseConfig([]byte("accounts_dir: " + dir + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountsDir != dir {
		t.Fatalf("AccountsDir = %q, want %q", cfg.AccountsDir, dir)
	}

	file := filepath.Join(dir, "file")
	_ = os.WriteFile(file, nil, 0o600)
	if _, err := ParseConfig([]byte("accounts_dir: " + file + "\n")); err == nil {
		t.Fatal("expected error for accounts_dir pointing at a file")
	}
}

func TestWithAccount(t *testing.T) {
	base := DefaultConfig()

	cfg, err := WithAccount(base, nil)
	if err != nil || cfg.AccountHome != "" {
		t.Fatalf("no metadata: cfg.AccountHome=%q err=%v", cfg.AccountHome, err)
	}

	home := t.TempDir()
	cfg, err = WithAccount(base, map[string]any{"home": home})
	if err != nil || cfg.AccountHome != home {
		t.Fatalf("home metadata: cfg.AccountHome=%q err=%v", cfg.AccountHome, err)
	}

	_, err = WithAccount(base, map[string]any{"home": filepath.Join(home, "missing")})
	if pe := AsError(err); err == nil || pe.Code != "agy_account_home_missing" || pe.HTTPStatus != 503 {
		t.Fatalf("missing home: err=%v", err)
	}
}

func TestApplyAccountEnv(t *testing.T) {
	cmd := exec.Command("agy")
	applyAccountEnv(cmd, DefaultConfig())
	if cmd.Env != nil {
		t.Fatalf("default account should inherit the environment, got %v", cmd.Env)
	}

	cfg := DefaultConfig()
	cfg.AccountHome = "/accounts/work"
	applyAccountEnv(cmd, cfg)
	var home, dbusAddr, sshConn string
	for _, kv := range cmd.Env {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = v // last one wins, as in exec.Cmd
		}
		if v, ok := strings.CutPrefix(kv, "DBUS_SESSION_BUS_ADDRESS="); ok {
			dbusAddr = v
		}
		if v, ok := strings.CutPrefix(kv, "SSH_CONNECTION="); ok {
			sshConn = v
		}
	}
	if home != "/accounts/work" {
		t.Fatalf("HOME = %q", home)
	}
	if runtime.GOOS == "linux" {
		if dbusAddr != "/dev/null" {
			t.Fatalf("DBUS_SESSION_BUS_ADDRESS = %q, want /dev/null", dbusAddr)
		}
		if sshConn == "" {
			t.Fatal("expected SSH_CONNECTION to be set on Linux for file-based token isolation")
		}
	}
}

func TestExecutorRequestDecodesAuthMetadata(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(`{"AuthID":"agy-relay-a.json","AuthMetadata":{"type":"agy-relay","home":"/accounts/a"}}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.AuthMetadata["home"] != "/accounts/a" {
		t.Fatalf("AuthMetadata = %#v", req.AuthMetadata)
	}
}

func TestLimitsCachedPerAccount(t *testing.T) {
	var homes []string
	prev := fetchLimitsFunc
	fetchLimitsFunc = func(cfg Config) (Limits, error) {
		homes = append(homes, cfg.AccountHome)
		return fixtureLimits(t), nil
	}
	invalidateLimits()
	t.Cleanup(func() {
		fetchLimitsFunc = prev
		invalidateLimits()
	})

	a, b := DefaultConfig(), DefaultConfig()
	a.AccountHome, b.AccountHome = "/accounts/a", "/accounts/b"
	_, _, _ = CurrentLimits(a, false)
	_, _, _ = CurrentLimits(b, false)
	_, _, _ = CurrentLimits(a, false)
	if len(homes) != 2 || homes[0] != "/accounts/a" || homes[1] != "/accounts/b" {
		t.Fatalf("expected one fetch per account, got %v", homes)
	}
}
