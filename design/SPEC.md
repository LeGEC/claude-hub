# claude-hub — specification

## Goal

A local orchestrator for Claude Code sessions:

- A **hub** server runs on the host. It serves a web GUI on localhost.
- From the GUI, the user starts Claude sessions, sends messages, reads the
  structured output (text, tool calls, tool results, cost), answers permission
  prompts, and stops sessions.
- A session can run anywhere: on the host, inside a bwrap sandbox, or inside a
  microVM. A small **agent** process runs next to Claude and relays between
  Claude and the hub.

## Context

- Claude Code has a headless mode that speaks newline-delimited JSON on
  stdin/stdout:
  `claude -p --input-format stream-json --output-format stream-json --verbose`.
  - Input: one JSON object per line, for example
    `{"type":"user","message":{"role":"user","content":"..."}}`.
  - Output: `system/init` (carries `session_id` and `model`), `assistant`
    (carries `message.model`; `parent_tool_use_id` is set for subagents),
    `user` (tool results), `result` (end of a turn, cost),
    `system/session_title_changed` (`title`, after `/rename`), and other
    events. `/model` emits nothing (only a `<synthetic>` reply): the new
    model shows in the next real reply.
  - With `--permission-prompt-tool stdio`, Claude sends permission prompts on
    stdout as
    `{"type":"control_request","request_id":R,"request":{"subtype":"can_use_tool","tool_name":T,"input":I,...}}`
    and waits for
    `{"type":"control_response","response":{"subtype":"success","request_id":R,"response":{"behavior":"allow","updatedInput":I}}}`
    (or `{"behavior":"deny","message":M}`) on stdin. Without this option,
    a tool call that needs approval is denied.
  - The host interrupts the current turn with
    `{"type":"control_request","request_id":R,"request":{"subtype":"interrupt"}}`
    on stdin.
  - The host changes the permission mode of a running Claude with the
    control request `{"subtype":"set_permission_mode","mode":M}`, and the
    model with `{"subtype":"set_model","model":M}` (an alias or a full name).
    Claude answers on stdout with
    `{"type":"control_response","response":{"subtype":"success","request_id":R,"response":{"mode":M}}}`
    (or `{"model":FULL_NAME}`), or with `"subtype":"error"` and `error`
    (for example `bypassPermissions` in a session that was not started with
    it). A mode change also emits `system/status` with `permissionMode`;
    `system/init` carries the initial `permissionMode`. `/permissions` is an
    interactive menu and does not work in `-p` mode.
- The bwrap wrapper used in the WALLIX dev environment
  (`docker/wabbuilder-bin/claude` in the wab repo) runs Claude in an empty
  network namespace and forwards stdin/stdout. A process inside it cannot
  open a TCP connection to the hub.

## Constraints

- One static binary (`CGO_ENABLED=0`) for both the hub and the agent, so that
  it can be copied into a sandbox or a VM with no runtime.
- Go standard library only. No third-party dependency.
- The GUI is static HTML/JS embedded in the binary (`go:embed`), with no JS build
  step. The one asset fetched before the build is Font Awesome Free (the icons),
  pinned by version and sha256 (`task fontawesome`); the binary embeds it, so
  the GUI loads nothing from the network.
- The hub listens on localhost by default. Every API call and every agent
  connection needs the hub token.

## Design

### Processes

```
 browser ──HTTP + SSE──▶ hub ◀──wire protocol──▶ agent ──stdio──▶ claude
                                 (unix / tcp / stdio)        (or a sandbox
                                                              wrapper around it)
```

- `claude-hub hub` — the hub.
- `claude-hub agent` — the agent. It runs one Claude process per session.
- `claude-hub vk VM` — asks the running hub to start an agent in a vk microVM.
- `claude-hub upgrade` — asks the running hub to hand over to a new build,
  or, with `--agent NAME`, asks an agent to become a new build.
- `claude-hub version` — prints the build hash and the protocol version.

### Where a session runs

| Location | How |
|---|---|
| Host | Agent on the host, connected to the hub unix socket, or started by the hub with `--launch`. |
| bwrap | Agent on the host, `--claude` set to the sandbox wrapper. Claude is sandboxed, the agent is not. The stream-json protocol passes through the wrapper unchanged. Alternative: the hub starts the agent inside bwrap with `--launch` (stdio), or the hub unix socket is bound into the sandbox. |
| microVM | Agent inside the VM. Either it connects out to the hub (`--hub tcp:HOST:PORT`), or the hub starts it through a command that forwards stdio (`--launch vm='ssh vm claude-hub agent --hub stdio'`, or the VM tool's exec command). For a vk microVM, the hub does this itself: see "vk microVMs". |

### Ownership of the session state

The **agent** owns the sessions: the Claude processes and, for each session,
an append-only log. The hub is a cache of these logs. A hub restart, or a
broken connection, does not stop a session.

Each log entry has a sequence number (from 1, per session), a source and the
data:

| `src` | Data |
|---|---|
| `claude` | One stream-json line from Claude's stdout. A line that is not JSON becomes `{"type":"agent_text","text":...}`. |
| `input` | One stream-json line written to Claude's stdin (user message, `control_response`, interrupt). |
| `agent` | `{"type":"exit","code":N,"error":E}`: the Claude process ended, or did not start. Always the last entry. |

Because inputs are in the log, the log is a complete transcript, and
everything else is derived from it: the pending permission prompts (a
`can_use_tool` request with no later `control_response` or
`control_cancel_request`), the state of the session, its name (the last
`session_title_changed`) and its active model (the last of: the `init` model, a main-thread non-synthetic
`assistant` model, a successful `set_model` answer) and its permission mode
(the last of: the `init` mode, a `system/status` mode, a successful
`set_permission_mode` answer). Claude sends `init` only after the first
user message: until then, the model and the permission mode are the ones
of the start frame (empty when the user left Claude's defaults).

### Wire protocol (agent ⇄ hub)

Newline-delimited JSON frames over any byte stream. One connection per agent;
frames are multiplexed by session id. The stream can be in TLS: see "TLS".

| Frame `type` | Direction | Fields | Meaning |
|---|---|---|---|
| `hello` | agent → hub | `agent`, `token`, `host`, `claude`, `version`, `build`, `os`, `arch`, `upgradable` | First frame. `upgradable`: the agent accepts `upgrade` (`--allow-self-upgrade`). `claude`: the agent's default command. `version`: the protocol version of the agent (see below). `build`: a hash of the agent's binary (the first 16 characters of its SHA-256). `os`, `arch`: the platform of the agent. |
| `welcome` | hub → agent | | Token accepted. |
| `error` | hub → agent | `error` | Connection refused (bad token, name in use). The agent exits. |
| `session` | agent → hub | `session`, `cwd`, `model`, `permission_mode`, `resume`, `claude`, `resumes` | After `welcome`: announces a session that the agent already has, with the fields of its `start`. |
| `start` | hub → agent | `session`, `cwd`, `model`, `permission_mode`, `resume`, `claude`, `resumes` | Start a Claude process, with `claude` (split on spaces) instead of the default if set. `resume`: the Claude session id for `--resume`. `resumes`: the hub session that this one continues (see "Resume"); the agent only keeps it. |
| `input` | hub → agent | `session`, `data` | One stream-json line for Claude's stdin. |
| `stop` | hub → agent | `session` | Kill the Claude process. |
| `event` | agent → hub | `session`, `seq`, `src`, `data`, `time` | One log entry. `time`: when the agent logged it, Unix milliseconds; absent from older agents, and from the entries of their log files. |
| `shutdown` | hub → agent | | Kill the Claude processes and exit. Version 2. |
| `upgrade` | hub → agent | `build` | Become the binary whose SHA-256 is `build`, and keep the sessions: see "Agent upgrade". Version 3. |
| `need` | agent → hub | `build` | The agent does not have that binary: send it. Version 3. |
| `blob` | hub → agent | `build`, `bytes`, `last` | The next part of the binary (base64 in JSON); `last` on the final part. Version 3. |
| `error` | agent → hub | `error` | The agent could not do the last `upgrade`. Version 3. |
| `list` | hub → agent | `request` | List the conversations of Claude's store: see "History". Version 4. |
| `conversations` | agent → hub | `request`, `data`, `error` | The answer to `list`: `data` is `[{id, cwd, title, prompt, modified}]`, or `error` says why there is none. Version 4. |

After `welcome`, the agent announces each of its sessions and sends its
complete log again. The hub ignores the entries it already has (by `seq`).

The hub sends `welcome` before it lists the agent. An API call that uses
the agent as soon as it is listed then cannot put its frame first: the
agent reads its first frame as the answer to `hello`.

In stdio mode (`--launch`) the hub started the agent itself, so the token is
not checked.

**Versions.** The protocol changes only by addition: a new frame type or a
new field. A receiver ignores the frame types and the fields that it does
not know, so a hub and an agent of different builds work together. `version`
in `hello` tells the hub which frames the agent understands; an agent that
sends none has version 1. The hub refuses an operation that needs a frame
that the agent does not know, with an error that names both versions.

| Version | Adds |
|---|---|
| 1 | `hello` to `event`. |
| 2 | `version` and `build` in `hello`; `shutdown`. |
| 3 | `os` and `arch` in `hello`; `upgrade`, `need`, `blob`, and `error` from the agent. |
| 4 | `list` and `conversations`. |
| 5 | `upgradable` in `hello`. |

### Agent

- `--hub unix:PATH | tcp:HOST:PORT | tls:HOST:PORT | tls+unix:PATH |
  stdio`, `--name`, token from `CLAUDE_HUB_TOKEN`, else from the
  configuration file. `--hub-cert FILE`: the certificates that it trusts
  for `tls:` and `tls+unix:` (see "TLS").
- `--claude CMD` (default `claude`): the command that runs Claude, split on
  spaces. It can be a sandbox wrapper.
- For each `start`, it runs
  `CMD -p --input-format stream-json --output-format stream-json --verbose
  --permission-prompt-tool stdio [--model M] [--permission-mode P]
  [--resume S]` in `cwd`, in a process group of its own. The agent reaps
  that process as soon as it exits, and the session ends when Claude's
  stdout closes: a wrapper (bwrap) can exit before the Claude that it
  started. A stop kills the whole process group, so it reaches that Claude.
  A process that left the group (`setsid`, bwrap `--new-session`) survives
  and can keep stdout open: 2 s after the kill, the agent stops reading
  it, and the session ends anyway, with an exit entry that says so. So a
  stop always ends the session, and a `shutdown` always ends the agent.
- It also passes `--plugin-dir DIR`: the agent writes its embedded Claude
  Code plugin (`claude-hub`, with the `render-html` skill) to `DIR`, by
  default a temporary directory. `--plugin-dir` of the agent sets `DIR`, for
  a sandbox wrapper that does not show `/tmp` to Claude.
- Claude's stderr goes to the agent's stderr.
- With `unix:`, `tcp:`, `tls:` or `tls+unix:`, the agent connects again (with a delay) when the
  connection fails or closes; the sessions continue in the meantime. With
  `stdio`, the hub connects again: see "Detached agent".
- The logs are in the agent's memory, and in files: see "Log files".
- `--allow-self-upgrade`: the agent accepts `upgrade` (see "Agent
  upgrade"). Without it, the agent answers each `upgrade` with an `error`
  frame, and never asks for a binary.
- `--orphan-timeout D`: an agent that has had no hub connection for `D`
  kills its sessions and exits. `0` means never. Default: 30 minutes with
  `stdio`, never with `unix:` or `tcp:`.

### Detached agent

With `--hub stdio`, only the hub side can create the byte stream (the pipes
of `vk exec`, of `ssh`, of a sandbox wrapper), and the agent cannot connect
out. So that the sessions survive the hub, the agent does not live on that
stream:

- The **daemon** owns the sessions. It runs in its own session (`setsid`),
  with no terminal, and listens on a unix socket next to it:
  `DIR/agent-NAME.sock` (mode 0600, in a directory of mode 0700). `DIR` is
  `--state-dir`, by default `claude-hub` in the user cache directory
  (`~/.cache/claude-hub`). Its stderr, and Claude's, go to
  `DIR/agent-NAME.log`.
- `claude-hub agent --hub stdio` is the **attach** process. It connects to
  the socket. If no daemon answers, it starts one (the same command line
  plus `--daemon`) and waits for the socket. A lock file
  (`DIR/agent-NAME.lock`) makes two attach processes start one daemon. Then
  it copies bytes between its stdio and the socket, until one side ends.
- When the stream ends, the attach process exits and the daemon stays. A
  new attach gets `hello`, the sessions and their logs, as after any
  reconnection. The hub's protocol does not change.
- The daemon serves one connection: a new attach replaces the current one
  (the hub that held it is stale, or is draining).
- The daemon ends on a `shutdown` frame, after the orphan delay, or on
  `SIGTERM`.

The socket is private to the user, as the stdio stream was: no token.

### Log files

The agent also writes each session log to a file, so that the transcripts
outlive the agent process (a crash, the orphan delay, a restart of the VM
with a persistent disk):

- `DIR/logs/NAME/SESSION.jsonl`, with `DIR` the `--state-dir` (default:
  `claude-hub` in the user cache directory) and `NAME` the agent name. The
  first line is `{"start": FRAME, "time": T}` (the `start` frame); each
  other line is one log entry, `{"src": S, "data": D, "ms": T}` (`T`: Unix
  milliseconds), appended when the entry is made.
- At startup, the agent loads the files of its name. A session with no
  `exit` entry lost its Claude process with the previous agent: the agent
  adds `{"type":"exit","code":-1,"error":"the agent restarted"}`. The hub
  then shows the session as `exited`, with its transcript and its Claude
  session id, so it can be resumed.
- At startup, the agent removes the files of the sessions that ended more
  than 7 days ago.
- If the directory cannot be written (a read-only sandbox), the agent says
  so once and keeps the logs in memory only.

Two agents with the same name and the same state directory share these
files: give them different names.

A wrapper that kills its process tree when its command ends (bwrap with
`--unshare-pid` or `--die-with-parent`) also kills the daemon: there, the
sessions still end with the stream. Whether `vk exec` and the guest agent
leave the daemon alive is not verified (see STEPS).

### Agent upgrade

A new build of the hub works with the agents of an older build (see
"Versions"), so an agent is upgraded only when it must be, and without the
loss of its sessions: the agent process **executes the new binary in
place** (`exec`). The process id does not change, so the Claude processes
stay its children, and their pipes stay open.

**Which binary.** The hub names the build: `upgrade` carries the SHA-256
of the hub's own binary, so an agent only ever becomes the build of its
hub. The agent does not guess from its file system:

1. It looks for a file with that hash: the file at its own path (a build
   in place has replaced it, for an agent that runs from the build output,
   also through the mounts of a sandbox), then `claude-hub-BUILD` in its
   binary directory, `DIR/bin` of the `--state-dir`. A file with that hash
   needs no transfer.
2. Else it answers `need`, and the hub sends its binary on the same
   connection, in `blob` frames of 1 MiB. The agent writes them to a
   temporary file in the binary directory, checks the SHA-256 at the last
   one, and renames the file to `claude-hub-BUILD` (mode 0755). The other
   frames (input, stop) pass between the parts.

**Opt-in.** An agent accepts an upgrade only with `--allow-self-upgrade`,
and says so in `hello` (`upgradable`). Else the hub refuses the upgrade
(409) without a frame to the agent, and the agent refuses an `upgrade` that
comes anyway. The option survives the upgrade: the new image runs with the
same arguments. The agents in vk microVMs get it from `vk
--allow-self-upgrade`, `allow_self_upgrade` of `POST /api/vk`, or the
hub's `--vk-allow-self-upgrade`; a `--launch` command adds it itself. An
agent without it takes a new build when it is started again.

So the same mechanism serves an agent on the host, in a sandbox, in a
microVM or behind `ssh`: it needs only the connection that exists. The
hub sends its binary only for its own platform: it refuses the upgrade of
an agent whose `os` or `arch` differs.

If the binary directory cannot be written, the agent uses a private
temporary directory. After an upgrade, the new process removes the other
binaries of the directory, except the newest one (the previous build).

A cold start still uses the configured command: the launch command, or
the copy that the hub installs in a vk microVM. The transfer is for an
agent that runs.

**In place.** With the binary at `PATH`, the agent:

1. Runs `PATH version` (at most 5 s). If it fails (for example a
   directory that does not allow execution), the agent answers with an
   `error` frame and continues.
2. Closes the hub connection, and stops reading Claude's output: each
   reader ends at its next read, and keeps the bytes of an incomplete line.
3. Writes a state file (mode 0600, in the temporary directory): for each
   session, the `start` frame, the log, and, if Claude runs, its process
   id, the descriptors of its stdin and stdout (duplicates that stay open
   across `exec`) and the incomplete line; the descriptor of the daemon's
   socket; the plugin directory.
4. Executes `PATH` with its own arguments, and the path of the state file
   in `CLAUDE_HUB_AGENT_STATE`.

The new process reads the state file, removes it, takes the descriptors
and continues: it reads Claude's output from where the old one stopped,
and connects to the hub again (or listens on the same socket, for a
daemon). The hub sees a reconnection, with another `build` in `hello`.

If `exec` fails, the agent closes the duplicates, reads Claude's output
again and connects again.

`POST /api/agents/{name}/upgrade` (`claude-hub upgrade --agent NAME`) sends
the frame, answers `need`, then waits until the agent is connected again
with the hub's build; it starts a launched agent again itself (the attach
process ended with the connection). It returns the agent's build, or the
agent's error. Any refusal (a part lost, a wrong hash, a binary that does
not run) leaves the agent and its sessions as they were.

**Moving a session.** Where the upgrade in place is not possible (an agent
of version 1 or 2), a session moves to a new agent that sees the same
files: `POST /api/sessions/{id}/move` with `{agent}` stops the session,
waits for the end of its Claude process, and starts a new session on the
other agent with `resume` set to the Claude session id, and the same
directory, model, permission mode and command. Claude keeps the
conversation; only a turn in progress is lost. The old session stays in
the list, `exited`.

### Hub

- Agent listeners: `--agents unix:PATH`, `tcp:ADDR`, `tls:ADDR`,
  `tls+unix:PATH` (repeatable; see "TLS"). `--launch NAME=COMMAND` (repeatable) starts an agent with the
  wire protocol on its stdin/stdout.
- `--vk VM` (repeatable) starts an agent inside a vk microVM.
- `--https ADDR` serves the GUI and the API over HTTPS too (see "TLS");
  `--http ''` turns plain HTTP off. One of them is needed. The hub file
  has the URL of plain HTTP when there is one, else the HTTPS one and the
  certificate file (`cert`), which the commands of the host trust.
- `--log FILE | stdout | stderr` (default `stderr`): where the hub logs; a
  file is appended to (mode 0600). The "GUI at" lines also go to stderr,
  whatever `--log` is: scripts wait for them.
- `--http ADDR` (default `127.0.0.1:8765`), token from `CLAUDE_HUB_TOKEN`,
  else from the configuration file, else from the hub file, else generated at startup. The hub prints the GUI URL with the token, and
  writes the **hub file**, `$XDG_RUNTIME_DIR/claude-hub.json` (mode 0600;
  removed at exit, except after a handoff), so that a command on the host
  finds the running hub: `{url, token, pid, build, binary, args}`, where
  `args` are the options of the hub command.
- `--vk-allow-self-upgrade` starts every agent in a vk microVM with
  `--allow-self-upgrade`.
- `--orphan-timeout D` is passed to the agents that the hub starts in vk
  microVMs.
- State is in memory: the connected agents, and a copy of each session log.
- The **launched-agents file**, `$XDG_RUNTIME_DIR/claude-hub.launched.json`
  (mode 0600), lists the agents that the hub started: the name and either
  the command (`--launch`) or the vk options (`--vk`, `POST /api/vk`). The
  hub adds an entry when it starts an agent, and removes it when the start
  fails or when the agent is stopped (`DELETE /api/agents/NAME`). The file
  stays when the hub exits. At startup, a hub starts the agents of its
  command line, then the other agents of the file: each one attaches to its
  daemon, and the sessions come back. So a handoff, a restart and a crash
  of the hub keep the sessions of the launched agents.
- The state of a session is derived:

  | State | Condition |
  |---|---|
  | `exited` | The log ends with an `exit` entry. |
  | `disconnected` | The agent is not connected. The session can still be alive. |
  | `question` | A question of Claude (`can_use_tool` for `AskUserQuestion`) is pending. |
  | `permission` | At least one other permission prompt is pending. |
  | `working` | A user message was sent and no `result` came after it. |
  | `idle` | Otherwise: Claude waits for a message. |

### Configuration file

Each command but `version` reads a TOML file: `--config-file PATH` (it must
exist), else the first that exists of
`$XDG_CONFIG_HOME/claude-hub/claude-hub.toml` (default
`~/.config/claude-hub/claude-hub.toml`) and `/etc/claude-hub/claude-hub.toml`.
`--no-config` reads none; it excludes `--config-file`.

```toml
token = "..."            # the token of every command
[hub]
token = "..."            # the hub's, instead of the one above
http = "127.0.0.1:8765"
agents = ["unix:/run/user/1000/claude-hub.sock", "tcp:127.0.0.1:8766"]
allow-self-upgrade = true
probation = "1m"
```

- A key of `[hub]` is an option of `hub`, without `--`, with its value: a
  string, a number or a boolean; a list for a repeatable option
  (`agents`, `launch`, `vk`). `config-file`, `no-config` and `check` are
  not keys.
- A single option of the command line wins over the file. A repeatable one
  adds to the values of the file, which come first.
- `CLAUDE_HUB_TOKEN` wins over the token of the file.
- An unknown key, or a value that the option refuses, is an error, also
  with `hub --check`.
- A hub that upgrades itself starts the new build with the same options,
  so the new hub reads the file again.

### TLS

- The hub's TLS listeners (`--https`, `--agents tls:ADDR`, `--agents
  tls+unix:PATH`) use the certificate and key of `--tls-cert FILE
  --tls-key FILE`. Without them, the hub uses `hub.crt` and `hub.key` of
  `$XDG_CONFIG_HOME/claude-hub` (default `~/.config/claude-hub`), and
  generates them when they do not exist or the certificate expired: ECDSA
  P-256, self-signed, valid 10 years, for `localhost`, the host name, the
  loopback addresses and the hosts of the TLS listeners; key mode 0600.
  A lock (`hub.lock`) makes two hubs that start together generate one.
  Files that do not load are an error, not replaced. The hub logs the
  file and the SHA-256 of the certificate.
- HTTPS: TLS 1.2 or later (browsers), HTTP/2. Agents: TLS 1.3.
- An agent (`--hub tls:HOST:PORT | tls+unix:PATH`), and a command of the
  host on an `https` URL, accept the hub's certificate when it is one of
  the certificates of `--hub-cert FILE` (pinned: its names do not
  matter), or, over TCP, when it is for HOST and signed by a CA of that
  file or of the system. Over `tls+unix:` there is no name: only a pinned
  certificate. The default of `--hub-cert` is the generated `hub.crt` of
  the user, when it exists, so an agent of the hub's user on the hub's
  machine needs nothing. The agent reads the file again at each
  connection. The commands of the host trust the `cert` of the hub file.
- The agents do not have certificates: the token authenticates them (see
  "Identities" in the steps for the plan).

### Resume

An ended session does not start again: its log ends with the `exit` entry.
`POST /api/sessions/{id}/resume` starts a **new** session that continues
it:

- on the same agent, in the same directory, with the same command;
- with `resume` set to the Claude session id, so Claude keeps the
  conversation;
- with the last model and permission mode of the ended session;
- with `resumes` set to the id of the ended session.

Claude reports its session id in `init`, which comes after the first
message. A session that was resumed and ended before that has no id of its
own: the id (the `resume` of its start), the model and the mode then come
from the session that it continues.

The call is refused (409) when the session has not ended, when a session
that continues it still runs (a second click), when its agent is not
connected, and when there is no Claude session id (Claude never started).

`resumes` is the link between the two sessions. It goes to the agent in
`start`, comes back in `session` and is in the log file, so a new hub
finds it again. An agent of an older build does not send it back: then the
link lasts as long as the hub. `GET /api/sessions` reports it, and the GUI
shows the sessions of a chain as one.

### History

Claude Code keeps every conversation on the machine where it ran, and
`claude --resume ID` continues one. The hub lists these conversations, as
`/resume` of the Claude CLI does, for all its agents.

**The agent reads Claude's store.** On a `list` frame, the agent reads
`CONFIG/projects/*/ID.jsonl`, where `CONFIG` is `$CLAUDE_CONFIG_DIR`, by
default `~/.claude`: one file per conversation, one JSON entry per line.
This is Claude's own format, not a documented interface, so the agent
takes little from it and ignores what it does not know:

| Field | From |
|---|---|
| `id` | The file name. |
| `cwd` | The `cwd` of the first `user` or `assistant` entry. A resume must run there: Claude looks for a conversation in the store of its current directory. |
| `title` | The last `custom-title` entry (`/rename`), else the last `ai-title` entry. |
| `prompt` | The first 200 characters of the first message of the user. |
| `modified` | The modification time of the file. |

The agent reads the first and the last 256 KB of each file (Claude writes
the title again near the end), and answers with the 200 conversations that
changed last. A file with no message, and the file of a subagent, are not
conversations.

**The hub merges.** `GET /api/conversations` asks every connected agent
(at most 5 s each) and returns
`{conversations: [{agent, id, cwd, title, prompt, modified, session}], skipped: [{agent, error}]}`:

- `agent` is the agent that holds the conversation.
- `session` is the last hub session that ran this conversation on this
  agent, if the hub knows one. The name that the hub knows for it replaces
  the title.
- The conversations that the hub has seen in a session and that no agent
  listed are added, without `prompt` and `modified`: the ones of an agent
  below version 4, and of an agent that is not connected.
- The last changed come first; the ones with no date come last.
- `skipped` names each connected agent that gave no list, with the reason
  (its version, no answer, an error of the agent).

**Resume from the list.** The GUI resumes a conversation on the agent that
holds it:

| The hub knows | The GUI does |
|---|---|
| A session that runs the conversation | Opens it. |
| An ended session of the conversation | Sends the resume call for it (see "Resume"): the transcript continues. |
| No session | `POST /api/sessions` with `{agent, cwd, resume: id}`. |

**A Claude that does not know the conversation.** A resume is an ordinary
`claude --resume ID`. When Claude does not find the conversation (it is on
another machine, in the store of another user or of another directory, or
its file was removed), Claude writes a `result` entry with `is_error` and
`errors: ["No conversation found with session ID: ID"]`, with no `init`
before it, and ends with status 1. The hub keeps this answer: a session
that was started with `resume`, and that gets an error `result` before any
`init`, has `resume_error` set to the `errors` of that entry. The hub does
nothing else: the session is `exited`, as after any end of Claude. The GUI
shows the session as "resume failed", and its transcript says which
agent's Claude refused, with Claude's answer, the conversation id and the
directory.

Not covered: a sandbox wrapper that gives Claude another home directory
than the agent's (the agent then lists a store that Claude does not see,
and the resume fails as above).

### vk microVMs

`vk` is installed on the host, and the hub runs in the namespace that
manages the VM: `vk exec VM -- COMMAND` from the hub reaches the guest.

To establish an agent in a running VM (`--vk VM`, or `POST /api/vk`), the hub:

1. Copies its own binary: `vk exec VM -- sh -c SCRIPT sh HASH` with the
   binary on stdin. The script writes
   `${HOME:-/tmp}/.cache/claude-hub/claude-hub-HASH` (temporary file, then
   rename) unless it exists, and prints the path. `HASH` is from the binary's
   SHA-256, so a new build is copied again and an old agent keeps its file.
2. Launches
   `vk exec VM -- PATH agent --hub stdio --name NAME [--claude C] [--orphan-timeout D]`
   as a stdio agent (same rules as `--launch`: no token). The daemon in the
   guest keeps the sessions when the hub goes away.

The API call returns when the agent is registered, or with the error (the
stderr of `vk` for the copy). `--user USER` is passed to both `vk exec`.
The agent name defaults to the VM name; a name in use is refused, so the
same call attaches again after the stream ended, and starts a new daemon
after a VM restart.

`claude-hub vk [--hub URL] [--name N] [--user U] [--claude C]
[--orphan-timeout D] [--allow-self-upgrade] VM` sends `POST /api/vk`. `claude-hub vk --stop
[--name N] VM` sends `DELETE /api/agents/NAME`: the agent kills its sessions
and exits, and the hub forgets it. Without `--hub`, the URL and token come from the hub file;
with it, the token comes from `CLAUDE_HUB_TOKEN`.

### Hub handoff

A new hub takes over from a running hub, for example to run a new build. It
receives the running hub's listening sockets, so no connection attempt fails
during the change: new connections wait in the kernel backlog of the same
socket. The agents that connect with `unix:` or `tcp:` connect again, now to
the new hub, and keep their sessions. The browser's event streams reconnect
to the same URL.

The two hubs talk on a **control socket**: a unix socket,
`--control PATH` (default `$XDG_RUNTIME_DIR/claude-hub.ctl`, mode 0600;
`--control ''`, or no `XDG_RUNTIME_DIR`, turns handoff off). It is a separate
socket, not the HTTP or the agent socket, because:

- listening sockets pass from one process to another as file descriptors
  (`SCM_RIGHTS`), and only a unix socket carries them; the HTTP listener is
  TCP, and an agent listener can be TCP or absent;
- the agent socket speaks the wire protocol and the HTTP socket speaks HTTP:
  neither must learn a second protocol;
- one fixed path per hub, whatever its listeners are, is also the liveness
  probe for a stale hub.

The protocol is newline-delimited JSON on one connection:

| Message | Direction | Meaning |
|---|---|---|
| `{"op":"takeover","token":T,"version":2}` | new → running | Request. `T` must be the running hub's token. With `version` 2, the new hub will send `ready`. |
| `{"error":E}` | running → new | Refused (bad token). The running hub continues. |
| `{"op":"listeners","names":[...]}` + the descriptors | running → new | The listeners, in the order of `names`. |
| `{"op":"done"}` | running → new | The running hub has drained; the new hub can serve. |
| `{"op":"ready"}` | new → running | The new hub serves. |
| `{"op":"release"}` | new → running | The new hub ends in order: the old hub must not take the listeners back. |

A listener's name is its option as given on the command line: `http:ADDR`,
`https:ADDR`, `agents:unix:PATH`, `agents:tcp:ADDR`, `agents:tls:ADDR`,
`agents:tls+unix:PATH`, and `control`. A TLS listener passes as its socket:
the new hub does TLS on it with its own certificate.

The running hub, on a takeover with the right token:

1. Stops accepting: it duplicates the descriptor of each listener (HTTP,
   agents, control), then closes the listener. A unix socket file is not
   removed.
2. Sends the descriptors.
3. Drains: it ends its event streams, waits for the other HTTP requests in
   progress (at most 10 s), then closes its agent connections. For an agent
   that it launched (`--launch`, `--vk`, `POST /api/vk`), this ends the
   attach process; the daemon keeps the sessions.
4. Sends `done`, and leaves the hub file to the new hub.
5. Keeps the duplicates of the listeners and watches the new hub on the
   same connection (see "Rollback"). When the watch ends well, it exits
   with status 0.

The new hub, at startup, connects to the control socket and sends a
takeover request, then:

| Outcome | Action |
|---|---|
| No socket file, or connection refused | No hub runs: remove the stale file and start normally. |
| `listeners` | Wait for `done` (at most 30 s), then use each inherited listener whose name matches one of its own options; close the others; listen on the rest itself. When it serves, send `ready`, and keep the connection open. |
| `error` | Exit with the error. |
| No answer within 2 s | The hub is stale: forced takeover. Send `SIGTERM` to its process (the peer of the control connection, `SO_PEERCRED`; only if it has our user id and is not us), then `SIGKILL` 2 s later if it still runs. Remove the socket files and listen; a TCP listen is retried for 5 s while the port is released. |

**Rollback.** A new build can fail where the preflight does not look: at
startup after the takeover, or in its first minute. The old hub is still
there, with the sessions' logs in memory, so it takes the service back:

| The old hub sees | It does |
|---|---|
| `ready` within 15 s of `done` | Starts the probation: it watches the connection for `--probation D` (default 1 minute; `0`: none). |
| The end of the probation, or `release` | Closes its duplicates and exits with status 0. |
| No `ready` in 15 s, or the connection closed without `release` (before `ready` or during the probation) | Takes the listeners back. |

To take the listeners back, the old hub:

1. Ends the new hub if it still runs (`SIGTERM`, then `SIGKILL` after 2 s;
   the process is the peer of the control connection): two hubs must not
   accept on the same sockets.
2. Takes the startup lock, makes its listeners again from the duplicates,
   and serves as before: the agents connect again, the launched agents are
   started again from the launched-agents file, and the hub file is
   written again.

During the whole watch the listening sockets stay open in the old hub, so
a connection attempt waits in the backlog and does not fail, also while no
hub accepts.

The new hub sends `release` when it ends in order: on a signal, or when it
hands over to a third hub. Only a crash, or a kill, leaves the connection
closed without it.

A new hub that sends no `version` (an older build) cannot send `ready`: the
old hub exits after `done`, with no watch.

Not detected: a new hub that hangs but keeps its process and the
connection. A hub that starts while the old hub takes the service back
waits for the startup lock, then takes over from it in the normal way.

**Startup lock.** Two hubs that start at the same time must not both find
no hub, then remove each other's socket files. A hub holds an exclusive
`flock` on `PATH.lock` (next to the control socket; mode 0600; never
removed) from before it probes the control socket until it accepts on it,
with all its listeners created. The second hub then finds the first one
running, and takes over from it. The lock is on a separate file because a
unix socket file cannot be locked: `open` refuses it (`ENXIO`), and `flock`
refuses an `O_PATH` descriptor (`EBADF`).

- After `flock` succeeds, the hub compares the inode of its descriptor with
  the inode at the path. If they differ (or the path is gone), another
  process removed the file while the hub waited, and a third one may hold
  a lock on a new file: the hub was beaten to the race. It closes the
  descriptor and starts again, from the open.
- The lock is released once the control socket accepts, not right after
  `Listen`: during a takeover, the new hub holds the control socket but
  does not accept on it until the old hub has drained. A third hub that
  probed it then would find no answer, and kill a healthy hub.
- So the lock is held for milliseconds at a normal start, for the drain
  of the old hub during a takeover (usually milliseconds, at most 30 s),
  and for at most about 9 s during a forced takeover. A hub waits for the
  lock at most 45 s (more than the longest takeover), then exits with an
  error that names the holder (its pid is in the file). The kernel
  releases the lock of a process that dies.

The token of the new hub is `CLAUDE_HUB_TOKEN`, else the token in the hub
file, else a new one. So a hub started again with no environment keeps the
token, the GUI cookie stays valid, and the agents connect again. The hub
file and the control socket are both private to the user: whoever can read
the token can already control the hub.

Not handed over: the streams of the launched agents (the pipes belong to
the old process; the new hub starts the agents of the launched-agents file
again, and each one attaches to its daemon), and the hub's copy of the logs
(the agents send them again).

### Upgrade

The hub starts its own successor, so that one click, or one command from a
session, runs a new build:

- Only with `--allow-self-upgrade`. Without it, `POST /api/upgrade` and
  `POST /api/revert` answer 409, and the GUI shows neither "Restart on
  new build" nor "Revert". A hub that the user starts still takes over
  (see "Hub handoff"): that is not the hub replacing itself. The option
  is among the options that the new hub gets, so it stays on.

- `--upgrade-from PATH` names the binary of the next build. Default: the
  path of the running binary (a build in place replaces the file; the
  running process keeps the old one).
- An upgrade is available when the hash of that file differs from the hash
  of the running binary. `GET /api/version` reports it; the hub reads the
  file again only when its size or modification time changed.
- `POST /api/upgrade` (also `claude-hub upgrade`, and the "Restart on new
  build" button of the GUI):
  1. **Preflight.** The hub runs `PATH hub ARGS --check` (at most 10 s),
     with its own options as `ARGS`. With `--check`, a hub parses and
     checks its options, prints `ok` and exits: it shows that the file
     runs and still accepts these options. On a failure, the hub answers
     with the output and continues.
  2. The hub starts `PATH hub ARGS` with its own environment, plus its
     token in `CLAUDE_HUB_TOKEN`, and its own stdout and stderr: the log
     continues in the same place. The new hub takes over as any hub does
     (see "Hub handoff").
  3. The call returns when the new hub has asked for the takeover, or with
     the error if it ended first.
- The request names no file: a holder of the token cannot make the hub run
  another program than the one of `--upgrade-from`.
- **Revert.** After the preflight of an upgrade, the hub copies its own
  running binary (`/proc/self/exe`: also after a build in place replaced
  the file) to `--previous PATH` (default: `claude-hub/hub-previous` in
  the user cache directory; empty: no revert), through a temporary file and
  a rename. A failed copy is logged, and the upgrade goes on without a
  revert. A revert is available when the hash of that file differs from
  the running build. `POST /api/revert` (also `claude-hub upgrade
  --revert`, and the "Revert to the previous build" link of the GUI) hands
  over to that file as an upgrade does, but does not copy the running
  binary: after a revert, the file of `--upgrade-from` is an upgrade
  again, and there is no revert. The agents keep their build: the GUI
  shows their upgrade icon, to the hub's build.
- `claude-hub upgrade` then waits until the hub at the URL reports the new
  build.

`task upgrade` is the whole loop on the host: `go vet`, the tests, the
build, then `claude-hub upgrade`.

Under a process supervisor that follows the first process (a systemd
service), restart the unit instead: the old hub exits, and the supervisor
would end the new one.

### HTTP API

All `/api/` calls need the token: cookie `claude_hub_token`, or
`Authorization: Bearer TOKEN`. `GET /?token=TOKEN` sets the cookie
(`HttpOnly`, `SameSite=Strict`, and `Secure` over HTTPS) and redirects to
`/`. Over plain HTTP, the `Host` header must be a loopback name or address
(protection against DNS rebinding). Over HTTPS it can be any name: a
rebound name does not match the certificate, and the browser stops.

| Method, path | Body | Result |
|---|---|---|
| `GET /api/agents` | | `[{name, host, claude, sessions, version, build, os, arch, launched}]` |
| `POST /api/agents/{name}/upgrade` | | `{build}`: the agent runs the hub's build and is connected again. 409 if its version is below 3, it does not accept upgrades (no `--allow-self-upgrade`), or its platform is not the hub's; 502 with the agent's error. |
| `DELETE /api/agents/{name}` | | 204: the agent got `shutdown` and is removed from the launched-agents file. 404 if it is neither connected nor in the file; 409 if its version is below 2. |
| `GET /api/sessions` | | `[{id, agent, cwd, claude, state, claude_session_id, title, model, permission_mode, pending, resumes, resume, resume_error}]`. `resume`: the Claude session id that the session was started with. `resume_error`: Claude's answer when it did not know that conversation (see "History"). |
| `GET /api/conversations` | | `{conversations, skipped}`: the past conversations of Claude on each agent (see "History"). |
| `POST /api/sessions` | `{agent, cwd, model, permission_mode, resume, claude}` | `{id}` |
| `POST /api/sessions/{id}/messages` | `{text}` | 204 |
| `POST /api/sessions/{id}/permissions/{request_id}` | `{allow, message, updated_input}` | 204 |
| `POST /api/sessions/{id}/interrupt` | | 204 |
| `POST /api/sessions/{id}/permission-mode` | `{mode}` | 204; 400 for an unknown mode. Claude's answer is in the log. |
| `POST /api/sessions/{id}/model` | `{model}` | 204; Claude's answer (full name, or an error) is in the log. |
| `POST /api/sessions/{id}/stop` | | 204 |
| `POST /api/sessions/{id}/resume` | | `{id}`: the new session, which continues the ended one (see "Resume"). 409 if the session has not ended, is already continued by a session that runs, has no Claude session id, or if its agent is not connected. |
| `POST /api/sessions/{id}/move` | `{agent}` | `{id}`: the new session, on that agent, which resumes the Claude session. 409 if the session has no Claude session id yet. |
| `POST /api/vk` | `{vm, name, user, claude, orphan_timeout, allow_self_upgrade}` | `{agent}`, when the agent in the VM is connected |
| `GET /api/sessions/{id}/events` | | Server-sent events: the full log, then live entries. Each one is `{seq, src, data, time}`; `time` (Unix milliseconds) is absent if the agent did not give it. |
| `GET /api/version` | | `{build, version, upgrade_from, upgrade_build, upgrade_available, self_upgrade, previous_build, revert_available, os, arch}` (`self_upgrade`: the hub runs with `--allow-self-upgrade`): this hub, the file of `--upgrade-from`, and the file of `--previous`. |
| `POST /api/upgrade` | | 202 `{build}`: the hub of the new build is taking over. 409: no `--allow-self-upgrade`, no upgrade is available, or one is in progress. 502: the preflight failed, with its output. |
| `POST /api/revert` | | As `POST /api/upgrade`, to the build of `--previous`. 409: no `--allow-self-upgrade`, no revert is available, or an upgrade is in progress. |

With `allow`, the tool runs with `updated_input`, or with the input of the
request when `updated_input` is absent.

### Interaction with the user

Everything that Claude needs from the user, apart from messages, arrives as
a `can_use_tool` request, and is answered through the permissions call:

| Tool | Request input | Answer |
|---|---|---|
| `AskUserQuestion` | `{questions: [{question, header, multiSelect, options: [{label, description}]}]}` | `allow`, with `updated_input` = the input plus `answers`: `{question text: label}` (several labels joined with `, `; free text is accepted). `deny` with a message declines. |
| `ExitPlanMode` | `{plan}` | `allow` approves the plan; `deny` with a message asks for changes. |
| Any other tool | The tool input | `allow` (optionally with a changed input) or `deny`. |

### Rendered views

The `render-html` skill tells Claude that the GUI renders a fenced block
with the info string `hub-html`, in the text of a reply, as a live view
(HTML, CSS, SVG, JavaScript), and gives the limits below. The block travels
in the session log like any reply: no new frame type, no file transfer.

The HTML is untrusted (Claude can be led by what it reads). The GUI
contains it as follows:

| Measure | Effect |
|---|---|
| `<iframe sandbox="allow-scripts" srcdoc=...>`, without `allow-same-origin` | The view has an opaque origin. Its scripts cannot reach the GUI page (DOM, variables), nor the cookie and the storage of the hub origin; its own storage APIs fail. No pop-up, modal dialog, form submission, or navigation of the top page. |
| `<meta>` policy at the start of the view: `default-src 'none'`, inline scripts and styles, `data:`/`blob:` images | No request leaves the view: no `fetch`, no remote script, style, image, font or frame. A session in a sandbox with no network cannot use the browser to send data out. |
| `Content-Security-Policy: frame-src 'none'` on all hub responses | A view cannot navigate its own frame to a URL (the remaining way out). |
| The hub cookie is `HttpOnly` and `SameSite=Strict`; the API has no CORS header | Without the measures above, a request from the view to the API would still carry no credentials. |
| `postMessage` carries only the height; the page uses it only if it is a number, capped at 800 px | The only channel from the view to the page. |

Alternatives, not implemented:

- `sandbox=""` (no script): HTML, CSS and SVG only. A per-hub or per-view
  switch "allow scripts" is possible.
- Serve the views from a second origin (another port or host name) with
  `Content-Security-Policy: sandbox allow-scripts; default-src 'none'; ...`
  in the HTTP header. Necessary if a view must open in its own tab, where
  the `iframe` attribute does not protect.
- Render the view to an image on the server: no code in the browser, no
  interaction.

SSE is used instead of WebSocket: the server-to-browser stream is the only
streaming direction, and the Go standard library supports SSE with no
dependency.

### GUI

`index.html` + `app.js` + `style.css`. A side bar lists the agents, each
with its sessions, with their state (refreshed every 2 s), so that the
sessions that wait for the user are visible at a glance. Each agent is a
group: its head (name, the number of waiting sessions as a badge, the
number of running ones) folds it, and the folded groups are kept in this
browser; showing a session opens its group. An open group has the running
sessions, the ended ones (folded, "3 ended sessions"), and a toolbar:
History… (with a clock), + New… and ⚙ (the details). An agent that is not
connected but has sessions has a group too, with History… only. A session
row has its name, its directory if it has a name, its state, its model and
mode; its id is in the tooltip. With a mouse, the toolbar buttons are sized
to their text; on a touch screen (`pointer: coarse`), every target is 44 px
at least (48 px for the rows and group heads), the toolbar buttons share the
width, and what needed hovering shows (the block buttons of the transcript).
"+ New…" opens a dialog with the session options, for a session on that agent. The
agent can be changed there: its picker stands apart, above the options.
The Directory field suggests the directories of the agent's sessions and
past conversations, the most recent first. The "Claude command" field, under
"Advanced", starts with the `--claude` of the chosen agent; a conversation
is resumed from History, not from this dialog. With no session selected,
the main pane is a start page: the agents with their History… and + New…
buttons, and the 8 most recent past conversations with Open or Resume. The main pane
shows the transcript of the selected session: user and assistant text, tool
calls, tool results, turn results, and permission prompts with
Allow/Deny buttons. Each block has the time of its entry as a tooltip.
Consecutive tool calls, results and thinking fold into one block ("5 tool
calls · 1 error · last: Bash: go test"), closed by default. Claude reports
the cost of its process so far in each result: a turn result shows the
cost of the turn and of the session (the parts that it resumes included),
and the header shows the session's. While Claude works, the transcript
shows for how long, since the last message. Deny, Reject and Decline open a
field for the reason in the card (Enter sends it, Escape cancels).
Confirmations (End session, agent Upgrade and Stop, revert) and the
"Other…" model are in-page dialogs, and errors are notices in a corner
that go away by themselves: no `alert`, `confirm` or `prompt`. End session
asks for a confirmation.

Keyboard: Ctrl+K (⌘K) opens a session picker with a filter (Up/Down,
Enter); Alt+Up/Down shows the previous or next session of the side bar;
`/` puts the focus in the text box; Ctrl+. (⌘. on macOS) interrupts Claude
when no dialog is open, also from the text box. Escape keeps its browser
meaning (it closes a dialog, the drawer, or the reason of a denial): it
does not interrupt. Shift+Escape is not usable: Chrome and Firefox keep it
for their task manager. Only these exact keys are taken: the same key with
another modifier (Ctrl+Shift+K, the console of Firefox) goes on to the
browser, and so does a shortcut with nothing to do. The session rows take
the focus (Tab), and Enter or Space shows one. The side bar lists these
shortcuts at its bottom.

Side bar: on a wide window, its right edge resizes it (220 to 480 px; a
double-click gives the default width back), and « or Ctrl+B collapses it
to a rail of one mark per session (the name as tooltip; a waiting session
still stands out). The width and the rail are kept in this browser. On a
narrow window (< 760 px), it is a drawer over the transcript: the ☰ button
of the header (with the number of waiting sessions) or Ctrl+B opens it;
choosing a session, Escape or a click beside it closes it. The state of a
session is a shape as well as a colour: a filled circle (waits for a
message), a spinning ring (working), a triangle (waits for the user), a
dashed ring (agent disconnected), a dash (ended). A question of Claude is a form: one group per question
with its options (radio buttons, or check boxes for `multiSelect`) and a
free-text answer. A plan is shown as text with Approve/Reject. A `hub-html`
block of a reply is shown as a view (see "Rendered views"), with its source. A text box sends messages. Interrupt, Stop and Resume
buttons act on the selected session. Resume, for an ended session, sends
the resume call (see "Resume"). The GUI shows a session and the sessions
that it continues (`resumes`) as one: one item in the side bar, and one
transcript, the oldest part first. A "View all past conversations…" link
in the side bar opens the list of the past conversations (see "History"),
with a filter: each row has the name or the first message, the agent, the
directory, the age and the id, and a Resume or Open button. The
"History…" button of an agent, and `/resume` typed in the text box
(Claude has no `/resume` in this mode, so the GUI does not send it; the
agent of the selected session), open the same list for one agent, with a
link to all the agents, and from there a link back to that agent. A "Restart on new build" button
appears in the side bar while an upgrade is available, and a "Revert to
the previous build" link while a revert is available, both only when the
hub runs with `--allow-self-upgrade` (it asks for a
confirmation). The GUI asks `GET /api/version` every 2 s (every 300 ms
after its own upgrade or revert): when another build than the one of
its first answer serves, the page reloads, so it runs the code of the new
build whatever started the handoff (the GUI, `claude-hub upgrade`, another
page). It waits while a dialog is open. The selected session is in the URL,
and the unsent texts go through the session storage. The GUI files are
served with `Cache-Control: no-cache`.

A session that waits for the user (state `permission` or `question`)
keeps its place in the side bar, but stands out: a tinted row with an
orange bar, a bold name and state, a pulsing dot. The page title starts
with the number of waiting sessions, "(2) claude-hub", and the page icon
shows it as a badge. A link in the side bar, while the browser has not
answered yet (and only in a secure context: `localhost`, HTTPS), asks for
browser notifications; then a session that starts to wait gives one,
unless it is the one shown in a visible page. A click on it shows the
session. The waiting sessions of the first list after a load give none.

When the side bar polls fail twice in a row (4 s: a handoff makes one
fail at most), a banner says that the hub does not answer until a poll
succeeds. What needs the hub is greyed out and does not react: the agents,
the session list, the header actions, the request cards, Interrupt,
History, upgrade and revert. What the page does alone still works: typing,
scrolling, copy, the Markdown source, hiding an ended session. A message
sent meanwhile (Send becomes Queue, and a send that fails to reach the hub
does the same) waits in the page, shown dashed in the transcript with
Cancel; when the hub answers again, the queued messages go in order. One
for a session that is no longer running goes back to its text box, with a
notice. Permission answers and the other actions are not queued: their
request or state may be stale.

The side bar has no Upgrade or Stop button: they are in the details (⚙).
While an agent runs another build than the hub, its group shows "Update
available" (a click opens the details) and its ⚙ a dot; when some agents
can be upgraded, the side bar has "Upgrade all agents (N)", which asks for
one confirmation and upgrades them one after the other; it leaves out the
agents without `--allow-self-upgrade`, whose "Update available" reads
"Older build · restart to update". The details are a
dialog with the agent's host, platform, build (and the hub's, if it
differs), protocol version, Claude command, whether it accepts an upgrade
in place, and whether the hub launched it; Upgrade under them
(highlighted when the agent is behind), only for an agent that accepts
it; its running
sessions (a click opens one); and Stop apart, in red, in a "Danger zone". Upgrade (`POST
/api/agents/{name}/upgrade`) and Stop (`DELETE /api/agents/{name}`) ask for
a confirmation first. A button is disabled, with the reason as its
tooltip, when the action cannot work: an agent too old for it, upgrade to
another platform than the hub's (`os`, `arch` of `GET /api/version`), or
upgrade of an agent that already runs the hub's build.

## Rejected alternatives

- **Drive the interactive TUI in a PTY**: full fidelity, but no structured
  view of messages and permission prompts.
- **The hub connects to the agents**: agents in a sandbox or a VM are often
  not reachable. The agent connects out, or the hub runs it over stdio.
- **The hub owns the logs**: a hub restart would lose them, and a second
  mechanism would be necessary to find the sessions that are still alive.
- **`--replay-user-messages`**: the agent logs the inputs itself, which also
  covers the time when Claude has not yet read them.

## Acceptance criteria

Each criterion maps to an automated test that uses a fake `claude` that speaks
the stream-json protocol.

1. A session started from the API runs Claude through the agent, a message
   gets a reply, and the SSE stream shows both.
2. A permission prompt reaches the GUI API, and Allow and Deny reach Claude
   with the correct `control_response`.
3. Stop kills the Claude process, and the log ends with an `exit` entry.
   Interrupt sends the `interrupt` control request. A model or permission
   mode change sends its control request, and the session shows the value of
   Claude's answer.
4. Agents connect over a unix socket, over TCP, and over stdio (`--launch`).
5. A wrong agent token is refused. An API call without the token gets 401.
   A non-loopback `Host` header gets 403 over plain HTTP.
6. The agent runs Claude through a wrapper command (`--claude`).
7. The GUI is served, and `app.js` has valid syntax.
8. After a hub restart, the agent connects again, the new hub shows the
   session with its complete log, and the session accepts a new message.
9. The session state follows the log: `idle`, `working`, `permission`,
   `question`, `disconnected`, `exited`.

10. `claude-hub vk VM` makes the running hub copy the binary into the VM
    and establish an agent there; errors of `vk` reach the caller. (Tested
    with a fake `vk` that runs the command locally.)
11. A question of Claude reaches the API, the session is in the `question`
    state, and the answers (or a refusal) reach Claude.
12. A session loads the `render-html` skill; a `hub-html` block is rendered
    in a sandboxed frame that cannot reach the GUI page, the hub's storage
    and API, or the network. (Automated: plugin files and options, sandbox
    attributes, policy header. The isolation itself: by hand in a browser.)
13. A session can run another command than the agent's default; the
    agents list shows the default.
14. A second hub with the same token takes over the HTTP and agent
    listeners of a running hub: a request in progress on the first hub
    completes, the first hub exits with status 0, the agent connects to the
    second hub, and the session continues on the same URL.
15. A takeover with another token is refused, and the running hub
    continues.
16. A stale control socket (no listener) is replaced. A hub that does not
    answer (stopped with `SIGSTOP`) is killed, and the new hub takes its
    HTTP port.
17. Two hubs that start together end with one hub, which answers on the
    control and agent sockets. A hub that starts during a takeover waits,
    then takes over from the new hub without killing it. A waiter whose lock
    file was removed and replaced does not take a lock that protects
    nothing.

18. The sessions of a launched agent survive the hub: after a handoff, and
    after a hub that was killed, the next hub attaches to the agent again
    (from the launched-agents file, with no `--launch` option) and the
    session continues with its complete log.
19. A second attach replaces the first. Two attach processes that start
    together start one daemon.
20. An agent with no hub connection for the orphan delay kills its Claude
    processes and exits. An agent that connects in time stays.
21. `claude-hub vk --stop` ends the agent and its sessions, and the next
    hub does not start it again. A version 1 agent is not sent `shutdown`:
    the call fails with 409.

22. With `--upgrade-from` on a file that differs from the running binary,
    the hub reports an upgrade, and `claude-hub upgrade` replaces the hub by
    a hub that runs that file, with the same options, on the same URL; a
    session continues. With the same file, the call is refused. Then
    `claude-hub upgrade --revert` replaces it by a hub of the previous
    build; the session continues, the upgrade is available again, and a
    second revert is refused.
23. A file that fails the preflight is not started: the call returns its
    output, and the hub continues.

24. A new hub that takes the listeners and ends before `ready`, or that
    stays silent, is replaced by the old hub: the old hub ends it, serves
    again on the same URL, and a session continues.
25. A new hub that ends during the probation without `release` is replaced
    in the same way. After `release`, or at the end of the probation, the
    old hub exits with status 0 and does not serve again.
26. For a takeover request with no `version`, the old hub exits after
    `done`.

27. An agent of another build becomes the hub's build on
    `claude-hub upgrade --agent`: same process id, same Claude process, the
    hub shows its own build for the agent, the log continues with no lost
    and no doubled entry, and the session takes a new message. The same for
    a detached agent, whose daemon keeps its socket.
28. The agent takes the binary from its own path when that file is the
    hub's build, with no transfer; else the hub sends it, and the agent
    keeps it in its binary directory. A binary whose hash is wrong is
    refused: the hub returns the agent's error, and the session continues.
    The upgrade of an agent of another platform is refused by the hub.
29. A session moves to another agent: the old one exits, and the new one
    is started with the Claude session id to resume, in the same directory.
30. An agent that starts again with the same state directory announces the
    sessions of the previous process as `exited`, with their logs.

31. The resume call starts a session on the same agent, in the same
    directory, with the Claude session id, the model and the permission
    mode of the ended one, also when that one ended before its first
    message. The new session names the ended one, and a new hub gets the
    link from the agent. A session that runs, or that has no Claude
    session id, is not resumed.

32. The agent lists the conversations of Claude's store: the directory,
    the name (the user's before Claude's), the first message of the user,
    the last changed first, and at most 200; also for a long file, of
    which it reads the two ends. The hub returns them with the agent's
    name, adds the conversations of its own sessions, names the session
    of a conversation, and names the agents that gave no list. A
    conversation of the list is resumed by a start with its id and
    directory.
33. When Claude answers a resume with an error before `init`, the session
    has `resume_error` with Claude's answer. An error of a later turn, and
    an error in a session with no `resume`, do not set it.
34. An agent without `--allow-self-upgrade` reports `upgradable: false`;
    the hub refuses its upgrade with 409, sends nothing, and the agent
    keeps its build and its sessions; an `upgrade` frame that reaches it
    anyway gets an `error`. With the option (also through `vk
    --allow-self-upgrade`), the upgrade works, and again after it.
35. A hub without `--allow-self-upgrade` reports `self_upgrade: false`,
    refuses `POST /api/upgrade` and `POST /api/revert` with 409 (and
    `claude-hub upgrade` exits with 1), and continues to serve with its
    build. With the option, the upgrade and the revert work.
36. A stop, and a shutdown, end a session whose Claude started a process
    outside its process group that keeps stdout open: within 2 s, with an
    exit entry that says so; the agent of a shutdown exits.
37. A hub with a configuration file takes its token and its options from
    it: an `--agents` of the command line adds a listener to the ones of
    the file, an `--http` of the command line replaces the one of the
    file. `--no-config` ignores the file; an unknown key is an error.
38. A hub with `--https` and `tls:` and `tls+unix:` agent listeners, and
    no certificate, generates one in `$XDG_CONFIG_HOME/claude-hub` and uses
    it again at the next start and after a handoff. Agents that trust it
    (`--hub-cert`, or the default file) run sessions; an agent that trusts
    another certificate does not connect. `claude-hub vk` reaches a hub
    that serves only HTTPS through the hub file. `--log FILE` gets the log.

## Open questions

- What the hub does when Claude does not know the conversation of a
  resume. Today it only reports it (`resume_error`).
- Resume a conversation on another agent than the one that holds it (the
  store would have to be copied).
- The Claude configuration directory of an agent whose Claude runs in a
  sandbox with another home.

- A message from a view back to the session (for example a form result).
- A switch to render views without scripts.

- A "add a vk VM" control in the GUI.

- A limit on the size of the logs in the agent's memory.
- An agent whose build differs from the hub's is not upgraded by itself,
  and the GUI does not show it.
- "Always allow" answers (`permission_suggestions` of the request).
- A launched agent whose stream ends while the hub runs (VM restart) is
  not started again by itself: `claude-hub vk VM` does it.
- A limit on the directories that an agent accepts.
- The `claude` field of a session lets a holder of the hub token run any
  command as the agent's user. An agent option to accept only a list of
  commands would close it.
- Rollback when the new hub hangs: the old hub could probe the HTTP port
  during the probation.
- The TCP listener sends the token in clear text: use it only on a
  host-only network (for example the bridge of a microVM).
