package plugin

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/longafterx/cpa-agy-relay/internal/agy"
)

// The copy named agy handles only our usage fixture. Tests that exercise login
// provide their own CLI. Both use an isolated home even on developer machines.
func TestMain(m *testing.M) {
	if strings.EqualFold(strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"), "agy") {
		if err := fakeUsage(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(runPluginTests(m))
}

func runPluginTests(m *testing.M) int {
	home, err := os.MkdirTemp("", "agy-plugin-test")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(home)
	self, err := os.Executable()
	if err != nil {
		panic(err)
	}
	name := "agy"
	path := "/usr/bin:/bin"
	if runtime.GOOS == "windows" {
		name = "agy.exe"
		path = os.Getenv("PATH")
	}
	bin := filepath.Join(home, name)
	data, err := os.ReadFile(self)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(bin, data, 0o700); err != nil {
		panic(err)
	}
	os.Setenv("PATH", home+string(os.PathListSeparator)+path)
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	fixture, err := filepath.Abs("../../testdata/usage.json")
	if err != nil {
		panic(err)
	}
	os.Setenv("CPA_TEST_USAGE_FIXTURE", fixture)
	return m.Run()
}

func fakeUsage() error {
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(input)) != "/usage" {
		return errors.New("unexpected command to the test agy")
	}
	if msg := os.Getenv("CPA_TEST_USAGE_ERROR"); msg != "" {
		return errors.New(msg)
	}
	if logPath := os.Getenv("CPA_TEST_USAGE_HOME_LOG"); logPath != "" {
		if err := os.WriteFile(logPath, []byte(os.Getenv("HOME")), 0o600); err != nil {
			return err
		}
	}
	fixture, err := os.ReadFile(os.Getenv("CPA_TEST_USAGE_FIXTURE"))
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(fixture)
	return err
}

func setupUsage(t *testing.T) {
	t.Helper()
	prev := agy.CurrentConfig()
	agy.SetConfig(agy.DefaultConfig())
	t.Cleanup(func() { agy.SetConfig(prev) })
}
