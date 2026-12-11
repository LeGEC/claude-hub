package hub

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"

	"claude-hub/internal/build"
)

// VKOptions describe an agent to establish inside a vk microVM.
type VKOptions struct {
	VM     string `json:"vm"`     // the VM, as `vk exec` takes it
	Name   string `json:"name"`   // agent name (default: VM)
	User   string `json:"user"`   // guest user (default: the one of `vk exec`)
	Claude string `json:"claude"` // the agent's --claude (default: claude)
	// OrphanTimeout is the agent's --orphan-timeout (default: the hub's, else the agent's).
	OrphanTimeout string `json:"orphan_timeout,omitempty"`
	// AllowSelfUpgrade is the agent's --allow-self-upgrade (also on with the hub's VKAllowSelfUpgrade).
	AllowSelfUpgrade bool `json:"allow_self_upgrade,omitempty"`
}

// vkInstallScript runs in the guest with the binary on stdin and its hash as $1.
// It prints the path of the installed binary. A binary that is already
// there is kept, and stdin is not read. The rename makes a concurrent
// install safe.
const vkInstallScript = `d="${HOME:-/tmp}/.cache/claude-hub"; p="$d/claude-hub-$1"
if [ ! -x "$p" ]; then
	mkdir -p "$d" && cat >"$p.$$" && chmod 755 "$p.$$" && mv "$p.$$" "$p" || exit 1
fi
echo "$p"`

// vkTimeout limits the copy of the binary, and then the wait for the agent's hello.
var vkTimeout = 2 * time.Minute

// vkExec returns the `vk exec` command line that runs argv in the VM.
func vkExec(o VKOptions, argv ...string) []string {
	cmd := []string{"vk", "exec"}
	if o.User != "" {
		cmd = append(cmd, "--user", o.User)
	}
	return append(append(cmd, o.VM, "--"), argv...)
}

// AddVK copies this binary into a running vk microVM, starts it there as an
// agent that speaks on the stdio of `vk exec`, and returns the agent name
// when the agent is connected. No network path between the VM and the host
// is necessary. As for Launch, the agent is recorded in the launched-agents
// file. If a daemon of that name runs in the VM, the agent attaches to it.
func (h *Hub) AddVK(o VKOptions) (string, error) {
	if o.Name == "" {
		o.Name = o.VM
	}
	// A leading "-" would be read by vk as an option.
	if o.VM == "" || strings.HasPrefix(o.VM, "-") || strings.HasPrefix(o.User, "-") {
		return "", fmt.Errorf("%w: bad VM %q or user %q", errInvalid, o.VM, o.User)
	}
	if o.OrphanTimeout == "" {
		o.OrphanTimeout = h.cfg.OrphanTimeout
	}
	o.AllowSelfUpgrade = o.AllowSelfUpgrade || h.cfg.VKAllowSelfUpgrade
	if o.OrphanTimeout != "" {
		if _, err := time.ParseDuration(o.OrphanTimeout); err != nil {
			return "", fmt.Errorf("%w: orphan timeout: %v", errInvalid, err)
		}
	}
	h.mu.Lock()
	_, used := h.agents[o.Name]
	h.mu.Unlock()
	if used {
		return "", fmt.Errorf("%w: %w: %s", errInvalid, errNameInUse, o.Name)
	}

	path, err := h.vkInstall(o)
	if err != nil {
		return "", err
	}

	// 2. Run the agent.
	argv := []string{path, "agent", "--hub", "stdio", "--name", o.Name}
	if o.Claude != "" {
		argv = append(argv, "--claude", o.Claude)
	}
	if o.OrphanTimeout != "" {
		argv = append(argv, "--orphan-timeout", o.OrphanTimeout)
	}
	if o.AllowSelfUpgrade {
		argv = append(argv, "--allow-self-upgrade")
	}
	ctx, cancel := context.WithCancel(h.cfg.Context)
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() {
		defer cancel()
		err := h.launchRecorded(ctx, Launched{Name: o.Name, VK: &o}, vkExec(o, argv...), func() { close(ready) })
		if err != nil && ctx.Err() == nil {
			log.Printf("vk agent %q: %v", o.Name, err)
		}
		done <- err
	}()
	select {
	case <-ready:
		return o.Name, nil
	case err := <-done:
		return "", fmt.Errorf("the agent in VM %q ended before it connected: %v", o.VM, err)
	case <-time.After(vkTimeout):
		cancel()
		return "", fmt.Errorf("the agent in VM %q did not connect", o.VM)
	}
}

// vkInstall copies this binary into the VM, unless it is there, and
// returns its path in the guest.
func (h *Hub) vkInstall(o VKOptions) (string, error) {
	hash, err := build.Hash()
	if err != nil {
		return "", err
	}
	// The file that runs, which has that hash: after a build in place,
	// the binary's path holds the next build.
	self, err := build.Open()
	if err != nil {
		return "", err
	}
	defer self.Close()
	ictx, cancelInstall := context.WithTimeout(h.cfg.Context, vkTimeout)
	defer cancelInstall()
	argv := vkExec(o, "sh", "-c", vkInstallScript, "sh", hash)
	install := exec.CommandContext(ictx, argv[0], argv[1:]...)
	var stderr bytes.Buffer
	install.Stdin, install.Stderr = self, &stderr
	out, err := install.Output()
	path := strings.TrimSpace(string(out))
	if err != nil || path == "" {
		return "", fmt.Errorf("copy of claude-hub into VM %q failed: %v: %s", o.VM, err, strings.TrimSpace(stderr.String()))
	}

	return path, nil
}
