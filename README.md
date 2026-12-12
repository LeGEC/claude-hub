# claude-hub

A local orchestrator for Claude Code sessions. A hub on the host serves a
web GUI; an agent next to each Claude relays the session. See
[design/SPEC.md](design/SPEC.md).

## Build and test

```bash
task fontawesome                                        # GUI icons, see below
CGO_ENABLED=0 go build -o claude-hub ./cmd/claude-hub   # one static binary
go test ./...
CGO_ENABLED=1 go test -race ./...
```

`task build` and `task test` run `task fontawesome` first. It downloads
[Font Awesome Free](https://fontawesome.com) (pinned version and sha256 in
`Taskfile.yml`) into `internal/hub/web/fontawesome/`, which is not in git;
the binary embeds it, so the GUI needs no network. License: icons CC BY 4.0,
fonts SIL OFL 1.1, code MIT (`internal/hub/web/fontawesome/LICENSE.txt`).

## Run

```bash
export CLAUDE_HUB_TOKEN=$(openssl rand -hex 16)
./claude-hub hub --agents unix:$XDG_RUNTIME_DIR/claude-hub.sock
# open the printed URL: http://localhost:8765/?token=...
```

The agents need the same `CLAUDE_HUB_TOKEN`, except the ones that the hub
starts with `--launch`.

The token and the hub's options can also be in a configuration file,
`~/.config/claude-hub/claude-hub.toml` (or
`/etc/claude-hub/claude-hub.toml`, or `--config-file PATH`; `--no-config`
to read none):

```toml
token = "..."
[hub]
agents = ["unix:/run/user/1000/claude-hub.sock"]
allow-self-upgrade = true
```

A key of `[hub]` is a `hub` option without `--`. An option of the command
line wins, except a repeatable one (`--agents`, `--launch`, `--vk`): it
adds to the list of the file. `CLAUDE_HUB_TOKEN` wins over the file's token.

`task start` builds, starts the hub in the background (log in
`$XDG_RUNTIME_DIR/claude-hub.log`) and prints the URL. A hub that starts
takes over from the running one, so the same command restarts the hub on a
new build, with no failed connection.

`task upgrade` runs `go vet`, the tests and the build, then
`claude-hub upgrade`: the running hub starts the new binary with its own
options, and the new hub takes over. A hub replaces itself only if it runs
with `--allow-self-upgrade` (`task start` and `task run` pass it); without
it, `claude-hub upgrade`, the revert and their GUI buttons are refused, and
a restart of the hub (`task start`) is the way to a new build. The GUI shows a "Restart on new build"
button while the binary on disk differs from the running one. With
`hub --upgrade-from PATH`, the next build is read from another file.
Before an upgrade, the hub keeps its own binary (`hub --previous PATH`):
`claude-hub upgrade --revert`, or the "Revert to the previous build" link of
the GUI, goes back to it.

`claude-hub upgrade --agent NAME` makes an agent become the hub's build,
in place: the Claude processes and the sessions stay. The agent must run
with `--allow-self-upgrade` (vk agents: `vk --allow-self-upgrade` or
`hub --vk-allow-self-upgrade`); without it, it refuses, and the GUI shows
no Upgrade button for it. The hub names its
build by hash; an agent that does not have that binary gets it from the
hub on its connection, wherever it runs.
An agent of an older build that cannot do that still works with a new
hub; `POST /api/sessions/ID/move` moves a session to another agent on
the same machine (stop, then resume). An agent keeps the session logs in
files (`--state-dir`, default `~/.cache/claude-hub`) and shows them
again, as ended sessions, after a restart.

A build that fails does not end the service: the old hub watches the new
one (15 s to serve, then `--probation`, 1 minute), and if the new hub
ends without saying so, the old hub takes the sockets back and serves
again, with the same sessions.

The agents that the hub starts (`--launch`, `--vk`) keep their sessions
when the hub stops: each one is a daemon, and the next hub attaches to it
again. `claude-hub vk --stop VM` ends one; it also ends by itself after
`--orphan-timeout` (30 minutes) with no hub.

| Claude runs | Command |
|---|---|
| On the host | `claude-hub agent --hub unix:$XDG_RUNTIME_DIR/claude-hub.sock --name host` |
| In bwrap | The same, with `--claude /path/to/sandbox-wrapper` (for the wab repo: `--claude ./claude.sh`). Only Claude is sandboxed. |
| In a microVM, VM can reach the host | Hub: add `--agents tcp:BRIDGE_IP:8766`. In the VM: `claude-hub agent --hub tcp:BRIDGE_IP:8766 --name vm`. The token crosses this link in clear text: bind to a host-only address, or use TLS (next row). |
| On another machine | Hub: add `--agents tls:0.0.0.0:8766`. Copy `~/.config/claude-hub/hub.crt` of the hub's machine to it, then: `claude-hub agent --hub tls:HUB_HOST:8766 --hub-cert hub.crt --name other`. |
| In a vk microVM | Hub: add `--vk VM`. Or, while the hub runs: `claude-hub vk VM`. See below. |
| In another microVM, host can run commands in it | Hub: `--launch 'vm=ssh myvm /path/claude-hub agent --hub stdio'`. No network path from the VM to the host is necessary. |

### TLS

`--https ADDR` serves the GUI over HTTPS (`--http ''` turns plain HTTP
off), and the agent listeners `tls:ADDR` and `tls+unix:PATH` take agents in
TLS. The certificate is the one of `--tls-cert FILE --tls-key FILE`, else
a self-signed one that the hub generates once in `~/.config/claude-hub/`
(`hub.crt`, `hub.key`) and uses again. An agent accepts the hub when its
certificate is the one of `--hub-cert FILE` (default: that `hub.crt`, so an
agent of the same user on the same machine needs nothing), or when a CA of
that file or of the system signed it for the host name. A browser warns
about a self-signed certificate until you accept it or trust `hub.crt`.

`--log FILE` (or `stdout`, `stderr`, the default) sends the hub's log
elsewhere; it can be in the configuration file too:

```toml
[hub]
https = "0.0.0.0:8443"
agents = ["tls:0.0.0.0:8766"]
log = "/var/log/claude-hub.log"
```

### vk microVMs

```bash
./claude-hub hub --vk myvm            # at startup (repeatable)
./claude-hub vk myvm                  # later, from the host, while the hub runs
./claude-hub vk --user dev --name myvm-dev --claude /path/to/claude myvm
```

The hub copies its own binary into the running VM (to
`~/.cache/claude-hub/` of the guest user) and runs it there as an agent, both
through `vk exec VM`. No network path between the VM and the host is
necessary. `vk` must be in the `PATH` of the hub, and the hub must see the VM
as `vk exec` does. The hub binary must run in the guest: build it with
`CGO_ENABLED=0`. Run `claude-hub vk VM` again after the VM restarted.

`claude-hub vk` finds the hub through `$XDG_RUNTIME_DIR/claude-hub.json`,
which the hub writes (URL and token, mode 0600). With `--hub URL`, it uses
`CLAUDE_HUB_TOKEN`, else the token of the configuration file, instead.

### Rendered views

Each session loads the `claude-hub:render-html` skill: Claude can show a
chart, a diagram or a small interactive widget (HTML, CSS, SVG, JavaScript)
in the transcript. The view runs in a sandboxed frame with no access to the
GUI page, to the hub or to the network; see "Rendered views" in the spec.
With a sandbox wrapper that hides `/tmp` from Claude, give the agent
`--plugin-dir DIR` with a directory that Claude can read.

An agent that connects with `unix:` or `tcp:` keeps its sessions when the
hub stops, and connects again when the hub is back. The sessions of a
launched agent (`--launch`, `--vk`, `claude-hub vk`) end with the hub.

### Replacing a running hub

Start the new hub (for example a new build) with the same options: it takes
over the listening sockets of the running hub, which finishes the requests in
progress and exits. No connection is refused in between; the agents connect
again and the GUI keeps working on the same URL. The two hubs meet on
`$XDG_RUNTIME_DIR/claude-hub.ctl` (`--control PATH` to change it, `--control ''`
to turn it off, for example for a second, independent hub). The new hub needs
the token of the running one: `CLAUDE_HUB_TOKEN`, or, when it is unset, the
token of the hub file. A hub that does not answer within 2 s is killed and
replaced. Hubs that start at the same time take turns through a lock on
`claude-hub.ctl.lock`: the last one takes over from the first. The launched agents end with the old hub; the new hub starts its
own `--launch` and `--vk` agents.

`--claude` and `--launch` commands are split on spaces (no quoting).
