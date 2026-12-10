# claude-hub

A local orchestrator for Claude Code sessions. A hub on the host serves a
web GUI; an agent next to each Claude relays the session. See
[design/SPEC.md](design/SPEC.md).

## Build and test

```bash
CGO_ENABLED=0 go build -o claude-hub ./cmd/claude-hub   # one static binary
go test ./...
CGO_ENABLED=1 go test -race ./...
```

## Run

```bash
export CLAUDE_HUB_TOKEN=$(openssl rand -hex 16)
./claude-hub hub --agents unix:$XDG_RUNTIME_DIR/claude-hub.sock
# open the printed URL: http://localhost:8765/?token=...
```

The agents need the same `CLAUDE_HUB_TOKEN`, except the ones that the hub
starts with `--launch`.

| Claude runs | Command |
|---|---|
| On the host | `claude-hub agent --hub unix:$XDG_RUNTIME_DIR/claude-hub.sock --name host` |
| In bwrap | The same, with `--claude /path/to/sandbox-wrapper` (for the wab repo: `--claude ./claude.sh`). Only Claude is sandboxed. |
| In a microVM, VM can reach the host | Hub: add `--agents tcp:BRIDGE_IP:8766`. In the VM: `claude-hub agent --hub tcp:BRIDGE_IP:8766 --name vm`. The token crosses this link in clear text: bind to a host-only address. |
| In a microVM, host can run commands in it | Hub: `--launch 'vm=ssh myvm /path/claude-hub agent --hub stdio'`. No network path from the VM to the host is necessary. |

An agent that connects with `unix:` or `tcp:` keeps its sessions when the
hub stops, and connects again when the hub is back. The sessions of a
launched agent end with the hub.

`--claude` and `--launch` commands are split on spaces (no quoting).
