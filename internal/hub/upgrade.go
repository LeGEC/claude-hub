package hub

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// VersionInfo describes this hub, the build that it can hand over to, and
// the build that it can revert to.
type VersionInfo struct {
	Build            string `json:"build"`             // hash of the running binary
	Version          int    `json:"version"`           // protocol version
	UpgradeFrom      string `json:"upgrade_from"`      // the file of --upgrade-from
	UpgradeBuild     string `json:"upgrade_build"`     // its hash, if it can be read
	UpgradeAvailable bool   `json:"upgrade_available"` // the two hashes differ
	SelfUpgrade      bool   `json:"self_upgrade"`      // the hub runs with --allow-self-upgrade: upgrade and revert work
	PreviousBuild    string `json:"previous_build"`    // the build before the last upgrade, if it is kept
	RevertAvailable  bool   `json:"revert_available"`  // it differs from the running build
	OS               string `json:"os"`                // the platform of the hub: an agent upgrade needs the same
	Arch             string `json:"arch"`
}

// fileHash is the hash of a file, and its state when it was hashed.
type fileHash struct {
	stat os.FileInfo
	hash string
}

// get returns the short hash of the file at path, or "". The file is read
// again only when its size or modification time changed. The caller holds
// Hub.upMu.
func (f *fileHash) get(path string) string {
	st, err := os.Stat(path)
	if path == "" || err != nil || !st.Mode().IsRegular() {
		return ""
	}
	if f.stat == nil || f.stat.Size() != st.Size() || !f.stat.ModTime().Equal(st.ModTime()) {
		hash, err := build.HashFile(path)
		if err != nil {
			return ""
		}
		f.stat, f.hash = st, hash
	}
	return f.hash
}

// Version returns the build of this hub, of the upgrade file and of the
// previous build.
func (h *Hub) Version() VersionInfo {
	v := VersionInfo{Version: wire.Version, UpgradeFrom: h.cfg.UpgradeFrom, OS: runtime.GOOS, Arch: runtime.GOARCH,
		SelfUpgrade: h.cfg.AllowSelfUpgrade}
	v.Build, _ = build.Hash()
	h.upMu.Lock()
	v.UpgradeBuild = h.upFile.get(h.cfg.UpgradeFrom)
	v.PreviousBuild = h.prevFile.get(h.cfg.PreviousFile)
	h.upMu.Unlock()
	v.UpgradeAvailable = v.UpgradeBuild != "" && v.Build != "" && v.UpgradeBuild != v.Build
	v.RevertAvailable = v.PreviousBuild != "" && v.Build != "" && v.PreviousBuild != v.Build
	return v
}

// Upgrade starts the hub of the upgrade file, with the options of this hub,
// after a preflight. The new hub takes over from this one. Before, the
// running binary is kept as the previous build, for a revert. Upgrade
// returns the new build when the takeover begins.
func (h *Hub) Upgrade() (string, error) {
	if err := h.selfUpgradeAllowed(); err != nil {
		return "", err
	}
	v := h.Version()
	if !v.UpgradeAvailable {
		return "", conflictError(fmt.Sprintf("no upgrade available: %s is build %q, the hub runs build %q",
			v.UpgradeFrom, v.UpgradeBuild, v.Build))
	}
	return h.handOver(v.UpgradeFrom, v.UpgradeBuild, true)
}

// selfUpgradeAllowed refuses Upgrade and Revert to a hub without --allow-self-upgrade.
func (h *Hub) selfUpgradeAllowed() error {
	if !h.cfg.AllowSelfUpgrade {
		return conflictError("the hub does not upgrade itself: it was not started with --allow-self-upgrade " +
			"(start the new build by hand: it takes over)")
	}
	return nil
}

// Revert starts the hub of the previous build, as Upgrade does. The
// previous build stays as it is: after a revert, the upgrade file is again
// an upgrade.
func (h *Hub) Revert() (string, error) {
	if err := h.selfUpgradeAllowed(); err != nil {
		return "", err
	}
	v := h.Version()
	if !v.RevertAvailable {
		return "", conflictError(fmt.Sprintf("no revert available: the previous build is %q, the hub runs build %q",
			v.PreviousBuild, v.Build))
	}
	return h.handOver(h.cfg.PreviousFile, v.PreviousBuild, false)
}

// handOver starts the hub of the binary at path, of build hash, and returns
// when it takes over. With keep, the running binary becomes the previous
// build once the preflight passed.
func (h *Hub) handOver(path, hash string, keep bool) (string, error) {
	if !h.upgrading.CompareAndSwap(false, true) {
		return "", conflictError("an upgrade is in progress")
	}
	args := append([]string{"hub"}, h.cfg.Args...)

	ctx, cancel := context.WithTimeout(h.cfg.Context, preflightTimeout)
	out, err := exec.CommandContext(ctx, path, append(args, "--check")...).CombinedOutput()
	cancel()
	if err != nil {
		h.upgrading.Store(false)
		return "", fmt.Errorf("preflight of %s failed (%v): %s", path, err, strings.TrimSpace(string(out)))
	}
	if keep && h.cfg.PreviousFile != "" {
		// Not a reason to stop: the upgrade goes on, without a revert.
		if err := keepRunningBinary(h.cfg.PreviousFile); err != nil {
			log.Printf("upgrade: the running binary is not kept for a revert: %v", err)
		}
	}

	// Not tied to the context of this hub: the new hub outlives it.
	cmd := exec.Command(path, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "CLAUDE_HUB_TOKEN="+h.cfg.Token)
	if err := cmd.Start(); err != nil {
		h.upgrading.Store(false)
		return "", err
	}
	log.Printf("upgrade: started build %s (pid %d) from %s", hash, cmd.Process.Pid, path)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	h.upMu.Lock()
	takeover := h.takeover
	h.upMu.Unlock()
	select {
	case <-takeover:
		return hash, nil
	case err := <-exited:
		h.upgrading.Store(false)
		return "", fmt.Errorf("the hub of build %s ended before it took over: %v", hash, err)
	case <-time.After(takeoverTimeout):
		h.upgrading.Store(false)
		_ = cmd.Process.Kill()
		return "", fmt.Errorf("the hub of build %s did not take over", hash)
	}
}

// keepRunningBinary copies the running binary to path (mode 0755). It
// writes a temporary file and renames it: path may be the binary of the
// running hub, after a revert.
func keepRunningBinary(path string) error {
	src, err := build.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // after the rename: no file
	_, err = io.Copy(tmp, src)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	return err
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
