package cli

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// No configuration file of the machine or of the user in the tests.
func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "claude-hub-cli-")
	if err != nil {
		panic(err)
	}
	SystemConfig = filepath.Join(tmp, "etc", "claude-hub.toml")
	os.Setenv("XDG_CONFIG_HOME", tmp)
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

func writeConfig(t *testing.T, path, data string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	return path
}

// hubFlags is a part of the options of "hub", for the tests of apply.
func hubFlags() (*flag.FlagSet, *multiFlag, *string, *bool, *time.Duration) {
	fs := flag.NewFlagSet("hub", flag.ContinueOnError)
	agents := &multiFlag{}
	fs.Var(agents, "agents", "")
	httpAddr := fs.String("http", "127.0.0.1:8765", "")
	selfUpgrade := fs.Bool("allow-self-upgrade", false, "")
	probation := fs.Duration("probation", time.Minute, "")
	return fs, agents, httpAddr, selfUpgrade, probation
}

// AC37: the command line wins for a single option, and adds to the file for
// a repeatable one.
func TestConfigApply(t *testing.T) {
	path := writeConfig(t, filepath.Join(t.TempDir(), "c.toml"), `
[hub]
agents = ["unix:/a", "tcp:127.0.0.1:9"]
http = "127.0.0.1:1"
allow-self-upgrade = true
probation = "5s"
`)
	cfg, err := readConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	fs, agents, httpAddr, selfUpgrade, probation := hubFlags()
	if err := fs.Parse([]string{"--agents", "unix:/b", "--http", "127.0.0.1:2"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.apply(fs, "hub", cfg.Hub); err != nil {
		t.Fatal(err)
	}
	if want := []string{"unix:/a", "tcp:127.0.0.1:9", "unix:/b"}; !slices.Equal(*agents, want) {
		t.Errorf("agents %q, want %q", *agents, want)
	}
	if *httpAddr != "127.0.0.1:2" || !*selfUpgrade || *probation != 5*time.Second {
		t.Errorf("http %q, allow-self-upgrade %v, probation %v: want the command line's http, the file's others", *httpAddr, *selfUpgrade, *probation)
	}
	// A scalar for a repeatable option is one value.
	cfg.Hub = map[string]any{"agents": "unix:/c"}
	fs, agents, _, _, _ = hubFlags()
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := cfg.apply(fs, "hub", cfg.Hub); err != nil || !slices.Equal(*agents, []string{"unix:/c"}) {
		t.Errorf("agents %q, %v", *agents, err)
	}
}

func TestConfigApplyErrors(t *testing.T) {
	for _, tc := range []struct {
		values map[string]any
		want   string
	}{
		{map[string]any{"htp": "x"}, "[hub] htp: unknown option"},
		{map[string]any{"config-file": "x"}, "unknown option"},
		{map[string]any{"http": []any{"a", "b"}}, "want one value"},
		{map[string]any{"probation": "soon"}, "[hub] probation"},
		{map[string]any{"agents": map[string]any{"a": "b"}}, "want a string"},
	} {
		fs, _, _, _, _ := hubFlags()
		_ = fs.String("config-file", "", "")
		_ = fs.Parse(nil)
		cfg := &config{path: "c.toml", Hub: tc.values}
		if err := cfg.apply(fs, "hub", cfg.Hub); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("apply(%v) error = %v, want %q", tc.values, err, tc.want)
		}
	}
}

// The file of --config-file, else the user's, else the system's.
func TestConfigLoad(t *testing.T) {
	load := func(args ...string) (*config, error) {
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		cf := addConfigFlags(fs)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return cf.load()
	}
	if c, err := load(); err != nil || c.path != "" || c.Token != "" {
		t.Errorf("no file: %+v, %v", c, err)
	}
	writeConfig(t, SystemConfig, `token = "system"`)
	if c, err := load(); err != nil || c.Token != "system" {
		t.Errorf("system file: %+v, %v", c, err)
	}
	writeConfig(t, userConfigPath(), `token = "user"`)
	if c, err := load(); err != nil || c.Token != "user" {
		t.Errorf("user file: %+v, %v", c, err)
	}
	other := writeConfig(t, filepath.Join(t.TempDir(), "o.toml"), `token = "other"`)
	if c, err := load("--config-file", other); err != nil || c.Token != "other" {
		t.Errorf("--config-file: %+v, %v", c, err)
	}
	if c, err := load("--no-config"); err != nil || c.Token != "" {
		t.Errorf("--no-config: %+v, %v", c, err)
	}
	if _, err := load("--no-config", "--config-file", other); err == nil {
		t.Error("--no-config with --config-file: no error")
	}
	if _, err := load("--config-file", filepath.Join(t.TempDir(), "none.toml")); err == nil {
		t.Error("missing --config-file: no error")
	}
	bad := writeConfig(t, filepath.Join(t.TempDir(), "b.toml"), "tokn = \"x\"\n")
	if _, err := load("--config-file", bad); err == nil || !strings.Contains(err.Error(), "tokn") {
		t.Errorf("unknown key: %v", err)
	}
}

// CLAUDE_HUB_TOKEN, else [hub] token for the hub, else token.
func TestConfigToken(t *testing.T) {
	t.Setenv("CLAUDE_HUB_TOKEN", "")
	c := &config{Token: "top", Hub: map[string]any{"token": "hub"}}
	if got, err := c.hubToken(); err != nil || got != "hub" || c.token() != "top" {
		t.Errorf("hub token %q (%v), token %q", got, err, c.token())
	}
	c.Hub = nil
	if got, _ := c.hubToken(); got != "top" {
		t.Errorf("hub token without [hub] token: %q", got)
	}
	t.Setenv("CLAUDE_HUB_TOKEN", "env")
	if got, _ := c.hubToken(); got != "env" || c.token() != "env" {
		t.Errorf("with CLAUDE_HUB_TOKEN: %q, %q", got, c.token())
	}
}

// hub --check reads the file, and checks its options as the ones of the
// command line; --no-config ignores it.
func TestHubCheckConfig(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	bad := writeConfig(t, filepath.Join(t.TempDir(), "b.toml"), "[hub]\nagents = [\"bogus\"]\n")
	if err := runHub(t.Context(), []string{"--config-file", bad, "--check"}); err == nil || !strings.Contains(err.Error(), "bad address") {
		t.Errorf("bad agents in the file: %v", err)
	}
	writeConfig(t, userConfigPath(), "[hub]\nagents = [\"bogus\"]\n")
	if err := runHub(t.Context(), []string{"--no-config", "--check"}); err != nil {
		t.Errorf("--no-config: %v", err)
	}
}
