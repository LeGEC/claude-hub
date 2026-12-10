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

- Goal: a usable GUI (acceptance criterion 7).
- Done: `internal/hub/web/` (index.html, app.js, style.css): agents and
  sessions side bar (polled every 2 s), new-session form (agent, directory,
  model, permission mode, resume), transcript (user/assistant text, tool
  calls and results, thinking, turn cost, permission cards with Allow/Deny),
  Stop and Resume buttons, composer.
- Verified: `TestWebAssets` (main elements present, `node --check app.js`),
  `TestGUIServed`. Not verified in a browser (no browser in the dev VM).
- Status: done.

## 3. Smoke test against the real claude

- Goal: the protocol assumptions hold for the real CLI.
- Done: manual run of the static binary with `claude-bin` 2.1.322 and
  haiku: hub + unix agent, message, permission prompt allowed through the
  API, file created, reply, stop. Then `--launch` (stdio agent) with
  `resume`: the resumed session remembers the first one.
- Status: done (manual; costs a few API cents, so it is not an automated test).

## 4. Agent-owned sessions, reconnection, state, interrupt

- Goal: a hub restart does not stop the sessions (acceptance criteria 8
  and 9); interrupt of a turn (criterion 3).
- Path: the agent keeps the logs (both directions) and connects again; the
  hub becomes a cache and derives pending prompts and state from the log.
- Status: planned.
