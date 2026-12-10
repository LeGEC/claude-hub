# claude-hub — steps

## 1. Wire protocol and agent

- Goal: an agent that owns Claude sessions and their logs, over any byte
  stream.
- Done: `internal/wire` (JSON-line frames), `internal/agent` (one headless
  claude per session; append-only log of claude output, inputs and exit;
  replay after each connection; reconnection loop).
- Verified: `internal/wire` unit tests (framing, 1 MiB frame, bad input).
  The agent is verified through the hub in step 2.
- Status: done.

## 2. Hub and HTTP API

- Goal: acceptance criteria 1–6, 8, 9.
- Done: `internal/hub` (agent registry; cache of the session logs with
  de-duplication by sequence number; pending prompts and state derived from
  the log; token and loopback-Host guard; SSE), `internal/cli` (`hub` and
  `agent` subcommands).
- Verified:
  - `internal/e2e` with a fake claude (the test binary itself): round trip,
    allow/deny, stop, interrupt, states, missing claude, non-JSON output,
    unix/TCP/stdio transports, bad agent token, HTTP auth, wrapper command,
    hub restart, reconnection to the same hub.
  - `internal/hub` unit tests with a scripted agent: replacement of a stale
    connection, replay without duplicates, launched agent end, permission
    life cycle, HTTP errors.
  - `go test -race` passes.
- Substitutes: `TestAgentInsideBwrap` (a real bwrap) is skipped in the dev
  VM, where nested bwrap fails; `TestClaudeWrapper` covers the agent side.
  The microVM case is covered by the TCP and stdio transports, not by a VM.
- Status: done.

## 3. Web GUI

- Goal: acceptance criterion 7, and a usable GUI.
- Done: `internal/hub/web/` (index.html, app.js, style.css): agents and
  sessions with their state, new-session form, transcript (user and
  assistant text, tool calls and results, thinking, turn cost, permission
  cards), Interrupt/Stop/Resume, composer.
- Verified: `TestWebAssets` (main elements, `node --check app.js`),
  `TestGUIServed`. **Not verified in a browser** (none in the dev VM).
- Status: done, browser check open.

## 4. Smoke test against the real claude

- Goal: the protocol assumptions hold for the real CLI.
- Done, by hand, with the static binary, `claude-bin` 2.1.322 and haiku:
  - message, permission prompt allowed through the API, tool run, reply;
  - stop;
  - `--launch` (stdio agent) with `resume`;
  - hub killed and started again during a session: claude stays alive, the
    new hub shows the session and the conversation continues;
  - interrupt during a tool run and during a long answer: the turn ends in
    about 1 s and the session accepts the next message.
- Status: done (manual: it needs credentials and costs a few cents).

## 5. Agents in vk microVMs

- Goal: acceptance criterion 10.
- Done: `internal/hub/vk.go` (`AddVK`: copy of the binary and stdio agent
  through `vk exec`), `POST /api/vk`, `hub --vk VM`, `claude-hub vk VM`, the
  hub file in `$XDG_RUNTIME_DIR`.
- Verified: `TestVK` (e2e, fake `vk` on `PATH`), `TestHubFile`, and a manual
  run of the built binary with the fake `vk`.
- **Not verified with the real `vk`**: no VM could be started from the
  Claude sandbox. Open assumption: `vk exec` passes binary stdin and its end
  to the guest command.
- Status: done, real-vk check open.

## 6. Questions of Claude

- Goal: acceptance criterion 11.
- Done: `updated_input` in the permissions call, the `question` state, GUI
  cards for `AskUserQuestion` (form) and `ExitPlanMode` (plan text).
- Verified: `TestQuestion` (e2e, fake claude), `TestPendingPermissionLifecycle`.
  By hand with the real claude 2.1.322 (haiku): the `AskUserQuestion` request
  arrives as specified, and an answer sent through the API comes back in
  Claude's reply. **The GUI cards are not verified in a browser.**
- Status: done, browser check open.

## 7. Rendered views

- Goal: acceptance criterion 12.
- Done: embedded plugin `internal/agent/plugin` (skill `render-html`),
  written by the agent and loaded with `--plugin-dir`; the GUI renders
  `hub-html` blocks in sandboxed `srcdoc` frames; `frame-src 'none'` header.
- Verified:
  - `TestMessageRoundTrip` (plugin files, `--plugin-dir`), `TestViewContainment`.
  - Real claude 2.1.322 (haiku): the init event lists
    `claude-hub:render-html`; "show me a bar chart" gave an SVG view.
  - Headless Chromium 110, real GUI, a hostile view: opaque origin; access
    to the parent page, `localStorage`, `sessionStorage`, cookies and
    IndexedDB throws `SecurityError`; `fetch` to the hub API and to another
    server fails; image, script, frame, pop-up, top navigation and
    self-navigation send no request (checked on a listening server). The
    height message resizes the frame. Screenshot checked.
- **Not verified in Firefox or Safari.**
- Status: done.

## 8. Claude command per session

- Goal: acceptance criterion 13.
- Done: `claude` in `hello`, `start`, the API and the session list; GUI
  "+ New session…" dialog with a "Claude command" field.
- Verified: `TestClaudePerSession`; dialog checked in headless Chromium
  (screenshot).
- Status: done.
