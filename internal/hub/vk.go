package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// VKOptions describe an agent to establish inside a vk microVM.
type VKOptions struct {
	VM     string `json:"vm"`     // the VM, as `vk exec` takes it
	Name   string `json:"name"`   // agent name (default: VM)
	User   string `json:"user"`   // guest user (default: the one of `vk exec`)
	Claude string `json:"claude"` // the agent's --claude (default: claude)
}

// vkInstall runs in the guest with the binary on stdin and its hash as $1.
// It prints the path of the installed binary. A binary that is already
// there is kept, and stdin is not read. The rename makes a concurrent
// install safe.
const vkInstall = `d="${HOME:-/tmp}/.cache/claude-hub"; p="$d/claude-hub-$1"
if [ ! -x "$p" ]; then
	mkdir -p "$d" && cat >"$p.$$" && chmod 755 "$p.$$" && mv "$p.$$" "$p" || exit 1
fi
echo "$p"`

// vkTimeout limits the copy of the binary, and then the wait for the agent's hello.
var vkTimeout = 2 * time.Minute

// selfHash returns a short hash of the running binary. It names the copy in
// the guest, so that a new build of claude-hub is copied again.
var selfHash = sync.OnceValues(func() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil))[:16], nil
})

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
// is necessary. As for Launch, the sessions end with the hub.
func (h *Hub) AddVK(o VKOptions) (string, error) {
	if o.Name == "" {
		o.Name = o.VM
	}
	// A leading "-" would be read by vk as an option.
	if o.VM == "" || strings.HasPrefix(o.VM, "-") || strings.HasPrefix(o.User, "-") {
		return "", fmt.Errorf("%w: bad VM %q or user %q", errInvalid, o.VM, o.User)
	}
	h.mu.Lock()
	_, used := h.agents[o.Name]
	h.mu.Unlock()
	if used {
		return "", fmt.Errorf("%w: agent name already in use: %s", errInvalid, o.Name)
	}

	// 1. Install the binary.
	hash, err := selfHash()
	if err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	self, err := os.Open(exe)
	if err != nil {
		return "", err
	}
	defer self.Close()
	ictx, cancelInstall := context.WithTimeout(h.cfg.Context, vkTimeout)
	defer cancelInstall()
	argv := vkExec(o, "sh", "-c", vkInstall, "sh", hash)
	install := exec.CommandContext(ictx, argv[0], argv[1:]...)
	var stderr bytes.Buffer
	install.Stdin, install.Stderr = self, &stderr
	out, err := install.Output()
	path := strings.TrimSpace(string(out))
	if err != nil || path == "" {
		return "", fmt.Errorf("copy of claude-hub into VM %q failed: %v: %s", o.VM, err, strings.TrimSpace(stderr.String()))
	}

	// 2. Run the agent.
	argv = []string{path, "agent", "--hub", "stdio", "--name", o.Name}
	if o.Claude != "" {
		argv = append(argv, "--claude", o.Claude)
	}
	ctx, cancel := context.WithCancel(h.cfg.Context)
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() {
		defer cancel()
		err := h.launch(ctx, o.Name, vkExec(o, argv...), func() { close(ready) })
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
