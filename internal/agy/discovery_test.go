package agy

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const fakeModelsAgy = `#!/bin/sh
[ "$1" = "models" ] || exit 1
echo "$HOME" >> "$AGY_CALL_LOG"
sleep 0.2
case "$HOME" in
*/acct-a) printf 'model-a\tModel A\nshared\tShared\n' ;;
*/acct-b) printf 'model-b\tModel B\nshared\tShared\n' ;;
*/acct-flaky) [ -f "$HOME/ok" ] && printf 'model-flaky\tModel Flaky\n' || exit 1 ;;
*) printf 'model-process\tModel Process\n' ;;
esac
`

type discoveryEnv struct {
	authDir string
	Root    string
	callLog string
	cfg     Config
}

func NewDiscoveryFixture(t *testing.T) discoveryEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub agy binary is a shell script")
	}
	useTempModelCache(t)
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "process-home"))
	t.Setenv("USERPROFILE", filepath.Join(root, "process-home"))
	authDir := filepath.Join(root, "auth")
	if err := os.MkdirAll(authDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "agy")
	if err := os.WriteFile(binary, []byte(fakeModelsAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	callLog := filepath.Join(root, "calls.log")
	t.Setenv("AGY_CALL_LOG", callLog)
	previousDir := AuthDir()
	SetAuthDir(authDir)
	invalidateModels()
	t.Cleanup(func() {
		SetAuthDir(previousDir)
		invalidateModels()
	})
	cfg := DefaultConfig()
	cfg.BinaryPath = binary
	SetConfig(cfg)
	t.Cleanup(func() { SetConfig(DefaultConfig()) })
	return discoveryEnv{authDir: authDir, Root: root, callLog: callLog, cfg: cfg}
}

func (e discoveryEnv) Account(t *testing.T, name string, signedIn bool) string {
	t.Helper()
	home := filepath.Join(e.Root, name)
	if err := os.MkdirAll(StateDir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	if signedIn {
		if err := os.WriteFile(filepath.Join(StateDir(home), "antigravity-oauth-token"), []byte(`{"email":"x"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func (e discoveryEnv) AuthFile(t *testing.T, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.authDir, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func modelIDs(models []Model) []string {
	var ids []string
	for _, m := range models {
		if m.ID != "agy-relay/default" {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

func TestEnabledAgyHomes(t *testing.T) {
	env := NewDiscoveryFixture(t)
	a := env.Account(t, "acct-a", true)
	b := env.Account(t, "acct-b", true)
	notSignedIn := env.Account(t, "acct-out", false)
	env.AuthFile(t, "a.json", `{"type":"agy-relay","home":"`+a+`"}`)
	env.AuthFile(t, "b-disabled.json", `{"type":"agy-relay","disabled":true,"home":"`+b+`"}`)
	env.AuthFile(t, "c-out.json", `{"type":"agy-relay","disabled":false,"home":"`+notSignedIn+`"}`)
	env.AuthFile(t, "d-other.json", `{"type":"codex","home":"`+b+`"}`)
	env.AuthFile(t, "e-dup.json", `{"type":"agy-relay","home":"`+a+`"}`)
	env.AuthFile(t, "f-broken.json", `{not json`)
	env.AuthFile(t, "g-missing.json", `{"type":"agy-relay","home":"`+filepath.Join(env.Root, "nowhere")+`"}`)
	env.AuthFile(t, "h-nohome.json", `{"type":"agy-relay"}`)

	got, ok := enabledAgyHomes(env.authDir)
	if want := []string{a}; !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("enabledAgyHomes = (%v, %v), want (%v, true)", got, ok, want)
	}
}

func TestEnabledAgyHomesEmptyCases(t *testing.T) {
	env := NewDiscoveryFixture(t)
	if got, ok := enabledAgyHomes(""); ok || got != nil {
		t.Fatalf("empty auth dir gave (%v, %v)", got, ok)
	}
	if got, ok := enabledAgyHomes(filepath.Join(env.Root, "missing")); ok || got != nil {
		t.Fatalf("missing auth dir gave (%v, %v)", got, ok)
	}
	a := env.Account(t, "acct-a", true)
	env.AuthFile(t, "a.json", `{"type":"agy-relay","disabled":true,"home":"`+a+`"}`)
	if got, ok := enabledAgyHomes(env.authDir); !ok || got != nil {
		t.Fatalf("all disabled gave (%v, %v), want (nil, true)", got, ok)
	}
}

func TestEnabledAgyHomesHomelessAuthUsesSignedInProcessHome(t *testing.T) {
	env := NewDiscoveryFixture(t)
	env.AuthFile(t, "nohome.json", `{"type":"agy-relay"}`)
	if got, ok := enabledAgyHomes(env.authDir); !ok || got != nil {
		t.Fatalf("signed-out process home gave (%v, %v)", got, ok)
	}
	processHome := env.Account(t, "process-home", true)
	t.Setenv("HOME", processHome)
	t.Setenv("USERPROFILE", processHome)
	if got, ok := enabledAgyHomes(env.authDir); !ok || !reflect.DeepEqual(got, []string{""}) {
		t.Fatalf("enabledAgyHomes = (%v, %v), want ([\"\"], true)", got, ok)
	}
}

func (e discoveryEnv) DiscoveryCalls(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(e.callLog)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(data)))
}

func forAuth(t *testing.T, home string) ([]string, error) {
	t.Helper()
	models, err := ModelsForAccount(map[string]any{"home": home})
	if err != nil {
		return nil, err
	}
	return modelIDs(models), nil
}

func mustForAuth(t *testing.T, home string) []string {
	t.Helper()
	ids, err := forAuth(t, home)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestConcurrentFirstLoadsShareOneDiscovery(t *testing.T) {
	env := NewDiscoveryFixture(t)
	a := env.Account(t, "acct-a", true)
	cfg := env.cfg
	cfg.AccountHome = a
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := modelIDs(discoverModels(cfg)); !reflect.DeepEqual(got, []string{"agy-relay/model-a", "agy-relay/shared"}) {
				t.Errorf("caller saw %v", got)
			}
		}()
	}
	wg.Wait()
	if calls := env.DiscoveryCalls(t); calls != 1 {
		t.Fatalf("agy ran %d times for 8 concurrent first loads", calls)
	}
}

func TestDiscoveryRunsOutsideCatalogLock(t *testing.T) {
	env := NewDiscoveryFixture(t)
	a := env.Account(t, "acct-a", true)
	cfg := env.cfg
	cfg.AccountHome = a

	done := make(chan struct{})
	go func() {
		defer close(done)
		discoverModels(cfg)
	}()

	// Let the discovery start and sleep (0.2s) while running agy models.
	time.Sleep(40 * time.Millisecond)
	acquired := make(chan struct{})
	go func() {
		_ = CachedModels(env.cfg)
		close(acquired)
	}()
	select {
	case <-acquired:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("cachedEnabledModels blocked on modelCatalog lock during agy models discovery")
	}
	<-done
}

func TestRequestTimeHomeDoesNotFlipAccountCatalogs(t *testing.T) {
	env := NewDiscoveryFixture(t)
	a := env.Account(t, "acct-a", true)
	b := env.Account(t, "acct-b", true)
	env.AuthFile(t, "a.json", `{"type":"agy-relay","home":"`+a+`"}`)
	env.AuthFile(t, "b.json", `{"type":"agy-relay","home":"`+b+`"}`)
	mustForAuth(t, a)
	mustForAuth(t, b)

	requestCfg := env.cfg
	requestCfg.AccountHome = b
	if native := resolveNativeModel("agy-relay/model-b", requestCfg); native != "model-b" {
		t.Fatalf("resolveNativeModel = %q", native)
	}
	if got := mustForAuth(t, a); !reflect.DeepEqual(got, []string{"agy-relay/model-a", "agy-relay/shared"}) {
		t.Fatalf("account a flipped to %v", got)
	}
}

func TestReconcileAccountsRetiresDisabledAndLastAccount(t *testing.T) {
	env := NewDiscoveryFixture(t)
	a := env.Account(t, "acct-a", true)
	b := env.Account(t, "acct-b", true)
	env.AuthFile(t, "a.json", `{"type":"agy-relay","home":"`+a+`"}`)
	env.AuthFile(t, "b.json", `{"type":"agy-relay","home":"`+b+`"}`)
	mustForAuth(t, a)
	mustForAuth(t, b)

	// Disable b: b's catalog entry is retired while a remains.
	env.AuthFile(t, "b.json", `{"type":"agy-relay","disabled":true,"home":"`+b+`"}`)
	ReconcileAccounts()
	modelCatalog.Lock()
	hasA, hasB := false, false
	for _, entry := range modelCatalog.entries {
		if entry.home == a {
			hasA = true
		}
		if entry.home == b {
			hasB = true
		}
	}
	modelCatalog.Unlock()
	if !hasA || hasB {
		t.Fatalf("expected only a in catalog after disabling b: hasA=%v hasB=%v", hasA, hasB)
	}

	// Disable the last remaining account (a): catalog must be empty, not kept stale.
	env.AuthFile(t, "a.json", `{"type":"agy-relay","disabled":true,"home":"`+a+`"}`)
	ReconcileAccounts()
	modelCatalog.Lock()
	remaining := len(modelCatalog.entries)
	modelCatalog.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 catalog entries after disabling last account, got %d", remaining)
	}
}

func TestModelForAuthDiscoveryFailureIsRetryableAndNotCached(t *testing.T) {
	env := NewDiscoveryFixture(t)
	flaky := env.Account(t, "acct-flaky", true)
	env.AuthFile(t, "flaky.json", `{"type":"agy-relay","home":"`+flaky+`"}`)
	previous := catalogRetryAfter
	catalogRetryAfter = 0
	t.Cleanup(func() { catalogRetryAfter = previous })

	_, err := forAuth(t, flaky)
	var pe *Error
	if !errors.As(err, &pe) || !pe.Retryable {
		t.Fatalf("want a retryable plugin error, got %v", err)
	}
	if got := CachedModels(env.cfg); !reflect.DeepEqual(modelIDs(got), []string(nil)) {
		t.Fatalf("a failed discovery leaked into the cache: %v", modelIDs(got))
	}

	if err := os.WriteFile(filepath.Join(flaky, "ok"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := mustForAuth(t, flaky); !reflect.DeepEqual(got, []string{"agy-relay/model-flaky"}) {
		t.Fatalf("after recovery: %v", got)
	}
}
