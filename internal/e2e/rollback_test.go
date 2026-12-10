package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"claude-hub/internal/handoff"
)

// badHub is a new hub that fails after it took the listeners. Modes: "die"
// ends before ready; "silent" never sends ready; "ready-die" ends in the
// probation; "ready-release" ends in order.
func badHub() int {
	t, err := handoff.Request(os.Getenv("BADHUB_CONTROL"), os.Getenv("BADHUB_TOKEN"), 2*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bad hub:", err)
		return 9
	}
	if err := t.Wait(10 * time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "bad hub:", err)
		return 9
	}
	fmt.Fprintln(os.Stderr, "bad hub: has the listeners")
	switch os.Getenv("BADHUB_MODE") {
	case "silent":
		select {}
	case "ready-die":
		_ = t.Ready()
		time.Sleep(300 * time.Millisecond)
	case "ready-release":
		_ = t.Ready()
		time.Sleep(300 * time.Millisecond)
		t.Release()
		return 0
	}
	return 3
}

// startBadHub starts a bad hub on the control socket of dir, and returns
// the channel of its end.
func startBadHub(t *testing.T, dir, mode string) <-chan error {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), roleEnv+"=badhub", "BADHUB_MODE="+mode, "BADHUB_TOKEN=tok",
		"BADHUB_CONTROL="+filepath.Join(dir, "claude-hub.ctl"))
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return exited
}

// rollbackHub starts a hub with an agent and a session that has one exchange.
func rollbackHub(t *testing.T, probation string) (a *hubProc, e *env, id, dir string) {
	t.Helper()
	dir = t.TempDir()
	sock := filepath.Join(dir, "agents.sock")
	a = startHub(t, dir, "tok", "--http", "127.0.0.1:0", "--agents", "unix:"+sock, "--probation", probation)
	e = &env{t: t, token: "tok", base: a.waitServing()}
	e.startAgentProcess("box", "unix:"+sock)
	id = e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "before")
	s.waitFor("echo: before")
	return a, e, id, dir
}

// servesAgain checks that the hub took the listeners back and serves the
// same session on the same URL.
func servesAgain(t *testing.T, a *hubProc, e *env, id string) {
	t.Helper()
	a.waitLine("takes the listeners back")
	if url := a.waitServing(); url != e.base {
		t.Fatalf("the hub serves %s after the take back, want %s", url, e.base)
	}
	e.waitAgent("box")
	s := e.events(id)
	s.waitFor("echo: before")
	e.send(id, "after")
	s.waitFor("echo: after")
}

// AC24: a new hub that ends before ready, or that stays silent, is
// replaced by the old hub.
func TestRollbackBeforeReady(t *testing.T) {
	t.Setenv("TEST_HANDOFF_READY", "1s")
	for _, mode := range []string{"die", "silent"} {
		t.Run(mode, func(t *testing.T) {
			a, e, id, dir := rollbackHub(t, "30s")
			bad := startBadHub(t, dir, mode)
			servesAgain(t, a, e, id)
			select {
			case <-bad: // "silent" was ended by the old hub
			case <-time.After(10 * time.Second):
				t.Error("the bad hub still runs")
			}

			// The hub hands over again, to a good hub this time.
			b := startHub(t, dir, "tok", "--http", "127.0.0.1:0", "--agents", "unix:"+filepath.Join(dir, "agents.sock"))
			if url := b.waitServing(); url != e.base {
				t.Fatalf("the next hub serves %s, want %s", url, e.base)
			}
			// The first hub now watches the good hub, for its probation.
			e.waitAgent("box")
			e.send(id, "third hub")
			e.events(id).waitFor("echo: third hub")
		})
	}
}

// AC25: a new hub that ends in the probation without release is replaced.
func TestRollbackInProbation(t *testing.T) {
	a, e, id, dir := rollbackHub(t, "30s")
	startBadHub(t, dir, "ready-die")
	servesAgain(t, a, e, id)
}

// After a take back, the hub attaches again to the agents that it launched.
func TestRollbackRestoresLaunched(t *testing.T) {
	dir := t.TempDir()
	script, _ := launchScript(t, "box")
	a := startHub(t, dir, "tok", "--http", "127.0.0.1:0", "--probation", "30s", "--launch", "box="+script)
	e := &env{t: t, token: "tok", base: a.waitServing()}
	e.waitAgent("box")
	id := e.startSession("box")
	s := e.events(id)
	s.waitFor(`"subtype":"init"`)
	e.send(id, "before")
	s.waitFor("echo: before")
	startBadHub(t, dir, "ready-die")
	servesAgain(t, a, e, id)
}

// AC25: after release, the old hub exits and does not serve again.
func TestReleaseEndsOldHub(t *testing.T) {
	a, _, _, dir := rollbackHub(t, "30s")
	bad := startBadHub(t, dir, "ready-release")
	if err := a.waitExit(); err != nil {
		t.Fatalf("the old hub after a release: %v", err)
	}
	if err := <-bad; err != nil {
		t.Fatalf("bad hub: %v", err)
	}
}

// A signal ends a hub that watches its successor.
func TestSignalDuringProbation(t *testing.T) {
	dir := t.TempDir()
	a := startHub(t, dir, "tok", "--http", "127.0.0.1:0", "--probation", "30s")
	a.waitServing()
	b := startHub(t, dir, "tok", "--http", "127.0.0.1:0", "--probation", "30s")
	a.waitLine("handing over")
	b.waitServing()
	time.Sleep(200 * time.Millisecond) // a is in the probation
	_ = a.cmd.Process.Signal(os.Interrupt)
	if err := a.waitExit(); err != nil {
		t.Fatalf("the watching hub after a signal: %v", err)
	}
	e := &env{t: t, token: "tok", base: b.url}
	e.call("GET", "/api/agents", nil, nil) // b still serves
}
