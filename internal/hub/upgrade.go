package hub

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"claude-hub/internal/build"
	"claude-hub/internal/wire"
)

// Upgrade timeouts: see "Upgrade" in design/SPEC.md.
const (
	preflightTimeout = 10 * time.Second // the new binary checks the options
	takeoverTimeout  = 30 * time.Second // the new hub asks for the takeover
)

// conflictError means that the state of the hub does not allow the operation.
type conflictError string

func (e conflictError) Error() string { return string(e) }

// VersionInfo describes this hub and the build that it can hand over to.
type VersionInfo struct {
	Build            string `json:"build"`             // hash of the running binary
	Version          int    `json:"version"`           // protocol version
	UpgradeFrom      string `json:"upgrade_from"`      // the file of --upgrade-from
	UpgradeBuild     string `json:"upgrade_build"`     // its hash, if it can be read
	UpgradeAvailable bool   `json:"upgrade_available"` // the two hashes differ
}

// Version returns the build of this hub and of the upgrade file. The file
// is read again only when its size or modification time changed.
func (h *Hub) Version() VersionInfo {
	v := VersionInfo{Version: wire.Version, UpgradeFrom: h.cfg.UpgradeFrom}
	v.Build, _ = build.Hash()
	if st, err := os.Stat(h.cfg.UpgradeFrom); err == nil && st.Mode().IsRegular() {
		h.upMu.Lock()
		if h.upStat == nil || h.upStat.Size() != st.Size() || !h.upStat.ModTime().Equal(st.ModTime()) {
			if hash, err := build.HashFile(h.cfg.UpgradeFrom); err == nil {
				h.upStat, h.upHash = st, hash
			}
		}
		if h.upStat != nil {
			v.UpgradeBuild = h.upHash
		}
		h.upMu.Unlock()
	}
	v.UpgradeAvailable = v.UpgradeBuild != "" && v.Build != "" && v.UpgradeBuild != v.Build
	return v
}

// Upgrade starts the hub of the upgrade file, with the options of this hub,
// after a preflight. The new hub takes over from this one. Upgrade returns
// the new build when the takeover begins.
func (h *Hub) Upgrade() (string, error) {
	v := h.Version()
	if !v.UpgradeAvailable {
		return "", conflictError(fmt.Sprintf("no upgrade available: %s is build %q, the hub runs build %q",
			v.UpgradeFrom, v.UpgradeBuild, v.Build))
	}
	if !h.upgrading.CompareAndSwap(false, true) {
		return "", conflictError("an upgrade is in progress")
	}
	args := append([]string{"hub"}, h.cfg.Args...)

	ctx, cancel := context.WithTimeout(h.cfg.Context, preflightTimeout)
	out, err := exec.CommandContext(ctx, v.UpgradeFrom, append(args, "--check")...).CombinedOutput()
	cancel()
	if err != nil {
		h.upgrading.Store(false)
		return "", fmt.Errorf("preflight of %s failed (%v): %s", v.UpgradeFrom, err, strings.TrimSpace(string(out)))
	}

	// Not tied to the context of this hub: the new hub outlives it.
	cmd := exec.Command(v.UpgradeFrom, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "CLAUDE_HUB_TOKEN="+h.cfg.Token)
	if err := cmd.Start(); err != nil {
		h.upgrading.Store(false)
		return "", err
	}
	log.Printf("upgrade: started build %s (pid %d) from %s", v.UpgradeBuild, cmd.Process.Pid, v.UpgradeFrom)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	h.upMu.Lock()
	takeover := h.takeover
	h.upMu.Unlock()
	select {
	case <-takeover:
		return v.UpgradeBuild, nil
	case err := <-exited:
		h.upgrading.Store(false)
		return "", fmt.Errorf("the hub of build %s ended before it took over: %v", v.UpgradeBuild, err)
	case <-time.After(takeoverTimeout):
		h.upgrading.Store(false)
		_ = cmd.Process.Kill()
		return "", fmt.Errorf("the hub of build %s did not take over", v.UpgradeBuild)
	}
}

// TakeoverBegins tells the hub that a new hub takes over from it.
func (h *Hub) TakeoverBegins() {
	h.upMu.Lock()
	defer h.upMu.Unlock()
	select {
	case <-h.takeover:
	default:
		close(h.takeover)
	}
}

// TakeoverEnded tells the hub that the new hub failed, and that it serves
// again: another upgrade is possible.
func (h *Hub) TakeoverEnded() {
	h.upMu.Lock()
	h.takeover = make(chan struct{})
	h.upMu.Unlock()
	h.upgrading.Store(false)
}
