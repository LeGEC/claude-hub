package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"claude-hub/internal/build"
	"claude-hub/internal/cli"
)

type versionInfo struct {
	Build            string `json:"build"`
	Version          int    `json:"version"`
	UpgradeFrom      string `json:"upgrade_from"`
	UpgradeBuild     string `json:"upgrade_build"`
	UpgradeAvailable bool   `json:"upgrade_available"`
	PreviousBuild    string `json:"previous_build"`
	RevertAvailable  bool   `json:"revert_available"`
	SelfUpgrade      bool   `json:"self_upgrade"`
}

// newBuild writes "another build" of the test binary: the same program,
// with another hash.
func newBuild(t *testing.T) (path, hash string) {
	t.Helper()
	data, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "claude-hub-next")
	if err := os.WriteFile(path, append(data, "\nnext build\n"...), 0o755); err != nil {
		t.Fatal(err)
	}
	hash, err = build.HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, hash
}

// killHubOfFile kills, at the end of the test, the hub that the hub file
// of dir names: a hub that another hub started is not a child of the test.
func killHubOfFile(t *testing.T, dir string) {
	t.Cleanup(func() {
		var info struct{ PID int }
		data, _ := os.ReadFile(filepath.Join(dir, "claude-hub.json"))
		if json.Unmarshal(data, &info) == nil && info.PID > 0 {
			_ = syscall.Kill(info.PID, syscall.SIGKILL)
		}
	})
}

// AC22: `claude-hub upgrade` replaces the hub by a hub that runs the file
// of --upgrade-from, with the same options, on the same URL.
func TestUpgrade(t *testing.T) {
	dir := t.TempDir()
	next, nextHash := newBuild(t)
	sock := filepath.Join(dir, "agents.sock")
	previous := filepath.Join(dir, "previous")
	a := startHub(t, dir, "tok", "--http", "127.0.0.1:0", "--agents", "unix:"+sock, "--upgrade-from", next, "--previous", previous,
		"--allow-self-upgrade")
	killHubOfFile(t, dir)
	e := &env{t: t, token: "tok", base: a.waitServing()}
	e.startAgentProcess("box", "unix:"+sock)
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "before")
	s.waitFor("echo: before")

	var v versionInfo
	e.call("GET", "/api/version", nil, &v)
	if !v.SelfUpgrade || !v.UpgradeAvailable || v.UpgradeBuild != nextHash || v.UpgradeFrom != next || v.Build == nextHash || v.Build == "" || v.RevertAvailable {
		t.Fatalf("version before the upgrade: %+v, next build %s", v, nextHash)
	}
	first := v.Build

	t.Setenv("XDG_RUNTIME_DIR", dir) // where `claude-hub upgrade` finds the hub
	if code := cli.Main([]string{"upgrade"}); code != 0 {
		t.Fatalf("claude-hub upgrade: exit code %d", code)
	}
	e.call("GET", "/api/version", nil, &v) // the same URL
	if v.Build != nextHash || v.UpgradeAvailable || !v.RevertAvailable || v.PreviousBuild != first || !v.SelfUpgrade {
		t.Fatalf("version after the upgrade: %+v, want build %s, previous %s", v, nextHash, first)
	}
	var info struct {
		PID    int
		Binary string
		Args   []string
	}
	data, _ := os.ReadFile(filepath.Join(dir, "claude-hub.json"))
	_ = json.Unmarshal(data, &info)
	if info.Binary != next || info.PID == a.cmd.Process.Pid || !strings.Contains(strings.Join(info.Args, " "), "--agents unix:"+sock) {
		t.Errorf("hub file after the upgrade: %s", data)
	}
	e.waitAgent("box")
	s = e.events(id)
	s.waitFor("echo: before")
	e.send(id, "after")
	s.waitFor("echo: after")

	// The same build again: refused.
	resp := e.request("POST", "/api/upgrade", nil)
	resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Errorf("upgrade to the running build: status %d, want 409", resp.StatusCode)
	}
	if code := cli.Main([]string{"upgrade"}); code != 1 {
		t.Errorf("claude-hub upgrade with no new build: exit code %d, want 1", code)
	}

	// The revert: the previous build serves again, and the sessions go on.
	// The file of --upgrade-from is an upgrade again; there is no revert.
	if code := cli.Main([]string{"upgrade", "--revert"}); code != 0 {
		t.Fatalf("claude-hub upgrade --revert: exit code %d", code)
	}
	e.call("GET", "/api/version", nil, &v)
	if v.Build != first || !v.UpgradeAvailable || v.UpgradeBuild != nextHash || v.RevertAvailable {
		t.Fatalf("version after the revert: %+v, want build %s", v, first)
	}
	e.waitAgent("box")
	s = e.events(id)
	s.waitFor("echo: after")
	e.send(id, "reverted")
	s.waitFor("echo: reverted")
	resp = e.request("POST", "/api/revert", nil)
	resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Errorf("revert with no previous build: status %d, want 409", resp.StatusCode)
	}
}

// A hub without --allow-self-upgrade reports the upgrade, but refuses to
// upgrade or revert itself, and keeps serving.
func TestUpgradeNeedsFlag(t *testing.T) {
	dir := t.TempDir()
	next, nextHash := newBuild(t)
	previous := filepath.Join(dir, "previous")
	if err := os.WriteFile(previous, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := startHub(t, dir, "tok", "--http", "127.0.0.1:0", "--upgrade-from", next, "--previous", previous)
	e := &env{t: t, token: "tok", base: a.waitServing()}
	var v versionInfo
	e.call("GET", "/api/version", nil, &v)
	if v.SelfUpgrade || !v.UpgradeAvailable || v.UpgradeBuild != nextHash || !v.RevertAvailable {
		t.Fatalf("version: %+v, want an upgrade and a revert, but no self upgrade", v)
	}
	for _, path := range []string{"/api/upgrade", "/api/revert"} {
		resp := e.request("POST", path, nil)
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 409 || !strings.Contains(b.String(), "--allow-self-upgrade") {
			t.Errorf("POST %s: %d %q, want 409 that names --allow-self-upgrade", path, resp.StatusCode, b.String())
		}
	}
	t.Setenv("XDG_RUNTIME_DIR", dir)
	if code := cli.Main([]string{"upgrade"}); code != 1 {
		t.Errorf("claude-hub upgrade: exit code %d, want 1", code)
	}
	var after versionInfo
	e.call("GET", "/api/version", nil, &after) // the same hub
	if after.Build != v.Build {
		t.Errorf("build after the refusals: %s, want %s", after.Build, v.Build)
	}
	if a.cmd.ProcessState != nil {
		t.Errorf("the hub exited: %v", a.cmd.ProcessState)
	}
}

// AC23: a file that fails the preflight is not started.
func TestUpgradePreflight(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(t.TempDir(), "broken")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho this build is broken >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := startHub(t, dir, "tok", "--http", "127.0.0.1:0", "--upgrade-from", broken, "--allow-self-upgrade")
	e := &env{t: t, token: "tok", base: a.waitServing()}
	resp := e.request("POST", "/api/upgrade", nil)
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 502 || !strings.Contains(b.String(), "this build is broken") {
		t.Errorf("upgrade to a broken build: %d %q", resp.StatusCode, b.String())
	}
	time.Sleep(200 * time.Millisecond)
	var v versionInfo
	e.call("GET", "/api/version", nil, &v) // the hub continues
	if !v.UpgradeAvailable {
		t.Errorf("version: %+v", v)
	}

	// With no file at all, there is no upgrade.
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	e.call("GET", "/api/version", nil, &v)
	if v.UpgradeAvailable {
		t.Errorf("version with no file: %+v", v)
	}
}

// --check accepts good options and refuses bad ones, and starts nothing.
func TestHubCheck(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	if code := cli.Main([]string{"hub", "--http", "127.0.0.1:0", "--check"}); code != 0 {
		t.Errorf("hub --check: exit code %d", code)
	}
	if code := cli.Main([]string{"hub", "--agents", "bogus", "--check"}); code != 1 {
		t.Errorf("hub --check with a bad option: exit code %d, want 1", code)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("hub --check left files: %v", entries)
	}
}
