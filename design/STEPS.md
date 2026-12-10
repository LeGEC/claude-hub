# claude-hub — steps

## 1. Wire protocol, agent, hub core, HTTP API

- Goal: sessions run through an agent and are driven from the HTTP API
  (acceptance criteria 1–6).
- Done: `internal/wire` (JSON-line frames), `internal/agent` (one headless
  claude per session, stdout lines → `event` frames), `internal/hub`
  (agent registry, in-memory session logs, pending permission requests,
  token + loopback-Host guard, SSE), `internal/cli` (`hub` and `agent`
  subcommands).
- Verified: `internal/e2e` with a fake claude (the test binary itself):
  round trip, allow/deny, stop, missing claude, unix/TCP/stdio transports,
  bad agent token, HTTP auth, wrapper command. `go test -race` passes.
- Substitute: the real-bwrap test (`TestAgentInsideBwrap`) is skipped in
  the dev VM (nested bwrap fails); the wrapper test covers the agent side.
  The microVM case is covered by the TCP and stdio transports, not by a VM.
- Status: done.

## 2. Web GUI

- Goal: acceptance criterion 7, and a usable GUI.
- Status: planned.
