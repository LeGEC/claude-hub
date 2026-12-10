# claude-hub — progress log

## 2026-12-10

- User choices: separate repo (placed at /workdir/claude-hub, the only
  host-visible tree from the dev VM; excluded in the wab repo's info/exclude),
  Go, headless stream-json mode.
- Probed claude 2.1.322 (haiku): without `--permission-prompt-tool stdio`, a
  tool call that needs approval is denied (`system/permission_denied`). With
  it, a `control_request` `can_use_tool` arrives and an `allow`
  `control_response` with `updatedInput` lets the tool run.
- Step 1: wrote the e2e goal tests first (failed to build: no packages),
  then wire/agent/hub/cli. All tests passed on the first run, also with
  `-race`. The SSE handler first blocked until the first log entry; it now
  sends the headers at once.
- Step 2: GUI test failed on the placeholder (missing elements), passes
  with the GUI. No browser in the dev VM: GUI checked only for structure
  and JS syntax.
- Step 3: smoke test with the real claude (haiku) passed: permission
  allow, stop, stdio launch, resume. Real claude also echoes
  `control_response` lines (from `--replay-user-messages`); the GUI ignores
  them.
- Consolidation tests. A hub test hung: `net.Pipe` has no buffer, so the
  hub's `start` send waited for the test's read. Switched to a unix socket.
- Architecture review (user request): the hub owned all state, and the
  agent killed claude when the connection closed, so a hub restart lost
  everything. Re-designed: agent-owned logs with both directions, replay,
  derived state, interrupt. `--replay-user-messages` and the hub-side
  `permission_answer` entries are gone.
- Found while writing it: a reconnecting agent refused as "name in use"
  would exit and kill its sessions. The hub now replaces the stale
  connection.
- `TestHubRestart` failed first for two test reasons: `httptest.Server.Close`
  waits for the open SSE stream (close client connections first), and the
  message was sent before claude's `init` line, so the input was entry 1.
- Real-claude smoke test of restart and interrupt passed. A bare
  `sleep 60` cannot be used for such a test: claude's Bash tool refuses it.
- vk microVMs (user request): `--vk VM` and `claude-hub vk VM`. The hub
  copies itself into the guest over the stdin of `vk exec`, then runs the
  agent over stdio. User: assume `vk` is installed and that the hub is in
  the namespace that manages the VM. Tests use a fake `vk`; a real VM could
  not be booted from the sandbox (vk state directory is read-only).
- Questions of Claude: `AskUserQuestion` arrives as a `can_use_tool`
  request (also with `requires_user_interaction: true`); the answer is
  `allow` with `updatedInput.answers`. Checked with the real claude: the
  reply was `CHOSEN=Blue`. Fixed `.permission { background }` in style.css
  (`var(--surface)7e6`, left by the colour-variable change).
- Rendered views: skill in a plugin embedded in the agent. First try wrote
  the plugin in the user cache directory: read-only in the Claude sandbox,
  so now a temporary directory per agent. Haiku ignored the skill (drew
  ASCII art) until the description said that the user reads the session in
  a GUI that renders HTML. Containment tested with headless Chromium driven
  over CDP from node (no playwright package here).

## 2026-12-10 — Hub handoff

- User request: a new hub takes over the sockets of a running hub, with a
  token check; a stale hub is replaced by force. Question: on the current
  socket or on a control socket? Chosen: a separate unix control socket
  (reasons in SPEC "Hub handoff": descriptors pass only over a unix socket,
  the HTTP socket is TCP, and the agent and HTTP sockets keep one protocol
  each).
- Not committed: the working tree already held uncommitted changes in the
  same files (steps 5–8), so commits would have mixed them.
- Goal tests first (e2e, hubs as processes): failed for the right reasons.
  First implementation passed the handoff and stale-file tests; the forced
  takeover panicked: `ReadMsgUnix` returns n = -1 on a timeout.
- A stopped (`SIGSTOP`) hub ignores `SIGTERM` until it continues, so the
  forced path needs the `SIGKILL` after the grace delay; the e2e test
  covers it.
- Startup race (user request): two hubs that start together could both
  find no hub, then remove each other's socket files. New e2e test
  `TestHubsStartTogether` failed 15 of 20 runs (both hubs left running, or
  one exited 1). User's design: a lock with an inode check. A unix socket
  file cannot be locked (`open`: ENXIO; `flock` on `O_PATH`: EBADF), so the
  lock is a separate `CONTROL.lock` file. Found while placing the release:
  during a takeover the new hub does not accept on the control socket until
  the old hub drained, so a third hub would kill it as stale. The lock is
  held until the control socket accepts; `TestHubStartsDuringHandoff`
  shows the kill when the lock is released early.
- `TestHubRejectsBadOptions` ran the hub with the real `XDG_RUNTIME_DIR`:
  on a developer machine, it would probe the running hub. It now uses a
  temporary directory, and the hub checks `--agents` before the lock.

## 2026-12-10 — Self-improving loop: detached agents

- Goal of the day (user): use claude-hub to develop claude-hub. Four
  points: (1) launched agents survive the hub, (2) a command that triggers
  the handoff, (3) rollback of a broken build, (4) agents of another build.
- Point 1, first idea: a relay process on the host between the hub socket
  and the stdio of `vk exec`. User's idea, kept: the agent itself stays,
  buffers, and waits for the next hub. Only the hub side can create a stdio
  stream, so the agent became a daemon behind a small attach process, and
  the hub dials again from a file in `$XDG_RUNTIME_DIR`.
- The goal tests were written after the first implementation, not before:
  they passed at the first run. One flake under the race detector, in the
  test: the second `vk --stop` ran before the hub noticed that the agent
  had gone (`waitNoAgent`).
- On `shutdown`, the first version returned from `Serve` and then killed
  the sessions: the exit entries had no connection to travel on, and the
  hub showed `disconnected` for ever. Now the agent kills and waits while
  connected.
- Blocker: no vk VM can run from the Claude sandbox, so the survival of the
  daemon after `vk exec` ends is not checked (STEPS 10).
- `task start` (user request during the step): first version printed an
  empty line at the first start (`grep -c` on a missing file prints
  nothing) and waited 15 s for a hub that had failed at once. Now it counts
  the `claude-hub: ` lines of the log.

## 2026-12-10 — Upgrade command

- Agreed with the user: `claude-hub upgrade [BINARY]`. Changed while
  writing the spec: the request names no file, and the hub runs only the
  file of its `--upgrade-from`. Else the token would let its holder run any
  program as the hub's user.
- The hub starts its successor itself, rather than `upgrade` on the caller's
  side: the new hub gets the environment and the output of the old one, and
  the GUI button and the command share one path.
- `build.Hash` read the file at the binary's path at the first call: after a
  build in place, that is already the next build, and no upgrade would
  show. It now reads `/proc/self/exe`.
- The other Claude session of this repository edits `internal/hub/web/`.
  The button was staged as blobs made from `HEAD` plus the three hunks
  (`git hash-object -w`, `git update-index --cacheinfo`), so the commit
  holds nothing of the other work.
- Browser check: the first headless run printed no DOM (cold start of the
  browser); the next ones did.

## 2026-12-10 — Rollback of a failed handoff

- A mistake in the commits of the upgrade step: `git add` of whole files
  took in the Font Awesome work of the other session (README, SPEC,
  `web_test.go`). Corrected by a commit that removes it from the history
  and leaves the working tree as it was. From there on, every shared file
  is staged as "staged version + my edit" (`/tmp/claude-stage.py`).
- Design point found while writing the spec: the old hub cannot tell a new
  hub that crashed from one that the user stopped, or that handed over to a
  third hub. Without the `release` message, Ctrl-C on a new hub would bring
  the old one back. Second point: a downgrade to a build that sends no
  `ready` would be killed after 15 s; the takeover request now carries a
  version, and the old hub watches only version 2.
- The first unit test run hung: the existing tests did not send `ready`,
  so the helper took the listeners back and blocked on a full channel.
- e2e: the rollback worked at the first run. The only failure was the test
  itself, which waited for the exit of a hub that was in its 30 s
  probation.
- The hub command was linear; it now has a loop around the serving part.
  The hub object, with the logs, lives across the loop.

## 2026-12-10 — Agents of another build

- Design choice: the state file of an upgrade holds the whole logs, not a
  pointer to the log files. So the upgrade in place works with no state
  directory (the read-only sandbox of this very session), and the log
  files are a separate feature.
- `exec.Cmd.StdinPipe` hides the `*os.File` behind a wrapper: the agent now
  makes the pipes with `os.Pipe`. Descriptors are passed as duplicates
  (`dup` clears close-on-exec), not with `File.Fd`, which would make the
  file blocking and break the read deadline if the `exec` fails.
- The new tests passed at the first run. Then `TestAgentReconnectSameHub`,
  an old test, failed 1 run in 20 with three different symptoms (no init,
  a 502, no reply). First guess: a defect of the new reader of Claude's
  output. Wrong. Debug lines in the agent showed `hub refused the
  connection` with an empty reason: the first frame was an `input`, not
  `welcome`. The hub listed the agent before it sent `welcome`, and the
  test's API call went through in between. Old defect, made more likely by
  `Hub.Close` now forgetting its connections at once (the test no longer
  waits on a stale entry). Fixed in the hub; 120 runs pass.
- One full run of `go test -count=3 ./...` was ended by its 580 s limit
  after the e2e package. Not reproduced: the same packages pass alone and
  together afterwards. The other session was writing test files in
  `internal/hub` at that time.
- The other session (resume action) announced its footprint in `wire.go`,
  `hub.go`, `http.go`. The commit of this step was staged as "working tree
  minus its lines", and the staged tree was checked out to `/tmp/idx`,
  vetted and tested there before the commit.
- Its suggestion, not done: `MoveSession` could set `Resumes` so that the
  GUI shows the moved session as the continuation of the old one. The field
  is not committed yet.
- Found in the smoke test preparation: `vkInstall` copied the file at the
  binary's path under the hash of the running binary. Fixed
  (`/proc/self/exe`).
- Consolidation: `park`/`unparkLocked` taken out of `reexec` for a unit test
  of the incomplete line. Its first version took 30 s per run: the fake
  claude was `sh -c '...; sleep 30'`, and the killed `sh` left a `sleep`
  that held the pipe. Final runs: `go test -count=2 ./...` and
  `go test -race ./...` pass, no daemon and no state file left.

## 2026-12-11 — The hub names and sends the agent's binary

- User question: where does an agent get its new binary? Answer of step
  13: from its own path, or from a path that the hub sends after a copy
  with `vk exec`. Both guess at a file system; the agent could become a
  build that is not the hub's. User: implement the proposal (hash in
  `upgrade`, transfer on the agent connection).
- Protocol version 3 was changed in place (`path` removed from `upgrade`,
  `need` and `blob` added): it existed for one day, and no agent of that
  version is in service.
- The transfer reuses the frame loop: a part is a frame like another, so
  inputs and stops pass between parts, and the hub sends from a goroutine
  so that its reader of the agent's frames does not block.
- The hash names a file in the agent's directory: the agent accepts only
  64 hexadecimal characters.
- A shared temporary directory with a fixed name would let another user
  of the machine swap the file between the hash check and the `exec`: the
  fallback is a directory from `os.MkdirTemp`, kept across the `exec` in
  the state file.
- All tests passed at the first run. The other session announced a second
  task (history of conversations; it will take protocol version 4).
