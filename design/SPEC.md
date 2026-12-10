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
  - Output: `system/init` (carries `session_id`), `assistant`, `user`
    (tool results), `result` (end of a turn, cost), and other events.
  - With `--permission-prompt-tool stdio`, Claude sends permission prompts on
    stdout as
    `{"type":"control_request","request_id":R,"request":{"subtype":"can_use_tool","tool_name":T,"input":I,...}}`
    and waits for
    `{"type":"control_response","response":{"subtype":"success","request_id":R,"response":{"behavior":"allow","updatedInput":I}}}`
    (or `{"behavior":"deny","message":M}`) on stdin. Without this option,
    a tool call that needs approval is denied.
  - `--replay-user-messages` echoes the user messages back on stdout, so the
    output stream is a complete transcript.
- The bwrap wrapper used in the WALLIX dev environment
  (`docker/wabbuilder-bin/claude` in the wab repo) runs Claude in an empty
  network namespace and forwards stdin/stdout. A process inside it cannot
  open a TCP connection to the hub.

## Constraints

- One static binary (`CGO_ENABLED=0`) for both the hub and the agent, so that
  it can be copied into a sandbox or a VM with no runtime.
- Go standard library only. No third-party dependency.
- The GUI is static HTML/JS embedded in the binary (`go:embed`), no build step.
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

### Where a session runs

| Location | How |
|---|---|
| Host | Agent on the host, connected to the hub unix socket, or started by the hub with `--launch`. |
| bwrap | Agent on the host, `--claude` set to the sandbox wrapper. Claude is sandboxed, the agent is not. The stream-json protocol passes through the wrapper unchanged. Alternative: the hub starts the agent inside bwrap with `--launch` (stdio), or the hub unix socket is bound into the sandbox. |
| microVM | Agent inside the VM. Either it connects out to the hub (`--hub tcp:HOST:PORT`), or the hub starts it through a command that forwards stdio (`--launch vm='ssh vm claude-hub agent --hub stdio'`, or the VM tool's exec command). |

### Wire protocol (agent ⇄ hub)

Newline-delimited JSON frames over any byte stream. One connection per agent;
frames are multiplexed by session id.

| Frame `type` | Direction | Fields | Meaning |
|---|---|---|---|
| `hello` | agent → hub | `agent`, `token`, `host` | First frame. The hub closes the connection if the token is wrong. |
| `welcome` | hub → agent | | Token accepted. |
| `start` | hub → agent | `session`, `cwd`, `model`, `permission_mode`, `resume` | Start a Claude process. |
| `input` | hub → agent | `session`, `data` | One stream-json line for Claude's stdin. |
| `stop` | hub → agent | `session` | Kill the Claude process. |
| `event` | agent → hub | `session`, `data` | One stream-json line from Claude's stdout. |
| `exit` | agent → hub | `session`, `code`, `error` | The Claude process ended (or did not start). |

In stdio mode (`--launch`) the hub started the agent itself, so the token is
not checked.

When the connection to the hub closes, the agent kills its Claude processes
and exits. A session can continue later with `resume` (Claude's own
`--resume <session_id>`).

### Agent

- `--hub unix:PATH | tcp:HOST:PORT | stdio`, `--name`, token from
  `CLAUDE_HUB_TOKEN`.
- `--claude CMD` (default `claude`): the command that runs Claude, split on
  spaces. It can be a sandbox wrapper.
- For each `start`, it runs
  `CMD -p --input-format stream-json --output-format stream-json --verbose
  --permission-prompt-tool stdio --replay-user-messages [--model M]
  [--permission-mode P] [--resume S]` in `cwd`.
- It forwards each stdout line as an `event` frame and each `input` frame to
  stdin. Claude's stderr goes to the agent's stderr.

### Hub

- Agent listeners: `--agents unix:PATH` and/or `--agents tcp:ADDR`
  (repeatable). `--launch NAME=COMMAND` (repeatable) starts an agent with the
  wire protocol on its stdin/stdout.
- `--http ADDR` (default `127.0.0.1:8765`), token from `CLAUDE_HUB_TOKEN` or
  generated at startup. The hub prints the GUI URL with the token.
- State is in memory. Each session keeps its log of events. Each entry has a
  sequence number, a source (`claude` or `hub`) and the data. Hub entries are
  `exit` and `permission_answer`.
- The hub remembers each pending `can_use_tool` request, so that the answer
  can carry `updatedInput`.

### HTTP API

All `/api/` calls need the token: cookie `claude_hub_token`, or
`Authorization: Bearer TOKEN`. `GET /?token=TOKEN` sets the cookie
(`HttpOnly`, `SameSite=Strict`) and redirects to `/`. The `Host` header must
be a loopback name or address (protection against DNS rebinding).

| Method, path | Body | Result |
|---|---|---|
| `GET /api/agents` | | `[{name, host, sessions}]` |
| `GET /api/sessions` | | `[{id, agent, cwd, status, claude_session_id}]` |
| `POST /api/sessions` | `{agent, cwd, model, permission_mode, resume}` | `{id}` |
| `POST /api/sessions/{id}/messages` | `{text}` | 204 |
| `POST /api/sessions/{id}/permissions/{request_id}` | `{allow, message}` | 204 |
| `POST /api/sessions/{id}/stop` | | 204 |
| `GET /api/sessions/{id}/events` | | Server-sent events: the full log, then live entries. |

SSE is used instead of WebSocket: the server-to-browser stream is the only
streaming direction, and the Go standard library supports SSE with no
dependency.

### GUI

`index.html` + `app.js` + `style.css`. A side bar lists agents and sessions
(refreshed every 2 s) and has a "new session" form. The main pane shows the
transcript of the selected session: user and assistant text, tool calls,
tool results, turn results with cost, and permission prompts with Allow/Deny
buttons. A text box sends messages.

## Rejected alternatives

- **Drive the interactive TUI in a PTY**: full fidelity, but no structured
  view of messages and permission prompts.
- **The hub connects to the agents**: agents in a sandbox or a VM are often
  not reachable. The agent connects out, or the hub runs it over stdio.

## Acceptance criteria

Each criterion maps to an automated test that uses a fake `claude` that speaks
the stream-json protocol.

1. A session started from the API runs Claude through the agent, a message
   gets a reply, and the SSE stream shows both.
2. A permission prompt reaches the GUI API, and Allow and Deny reach Claude
   with the correct `control_response`.
3. Stop kills the Claude process, and the log ends with an `exit` entry.
4. Agents connect over a unix socket, over TCP, and over stdio (`--launch`).
5. A wrong agent token is refused. An API call without the token gets 401.
   A non-loopback `Host` header gets 403.
6. The agent runs Claude through a wrapper command (`--claude`).
7. The GUI is served, and `app.js` has valid syntax.

## Open questions

- Persistence of the session logs across hub restarts (now: memory only;
  Claude's own `--resume` restores the conversation).
- Agent reconnection without loss of running sessions.
- Interrupt of a running turn (`control_request` subtype `interrupt`).
