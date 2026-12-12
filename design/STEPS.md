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

## 9. Hub handoff

- Goal: acceptance criteria 14–17: a new hub takes over the listeners of a
  running hub with no failed connection, and replaces a stale one; hubs
  that start together do not destroy each other's sockets.
- Done: `internal/handoff` (control-socket protocol: takeover request with
  the token, listeners passed with `SCM_RIGHTS`, `done` after the drain;
  `Release` duplicates a listener's socket and closes it without removing a
  unix socket file; stale detection; `SO_PEERCRED` and `Kill` of a stale
  hub). `hub --control PATH` (default `$XDG_RUNTIME_DIR/claude-hub.ctl`);
  `runHub` takes over before it listens, uses the inherited listeners by
  option name, drains (event streams ended through the server's base
  context, `Shutdown` for the other requests, then the agent connections)
  and keeps the hub file after a handoff. The token falls back to the hub
  file's.
- Verified:
  - `internal/handoff` unit tests: listeners and the connection waiting in
    the backlog pass over; unix socket files stay; bad token refused and the
    next request served; no hub (no file, no listener); stale hub detected
    in the timeout, with this process as peer, which `Kill` spares.
  - e2e with hubs as processes: `TestHubHandoff` (a POST in progress
    completes on the old hub, which exits 0; the agent process connects to
    the new hub, which serves the same URL with the token of the hub file;
    the session continues; another token is refused),
    `TestHubStaleControlSocket`, `TestHubForcedTakeover` (a hub stopped with
    `SIGSTOP` is killed, its port is taken).
  - `go test -race -count=5 ./...` passes; macOS cross-build passes.
- Startup lock (`handoff.Lock`): `flock` on `CONTROL.lock`, with the inode
  check (a file removed while waiting means "beaten to the race": open
  again); held from before the probe until the control socket accepts. The
  hub checks all its options before it takes the lock.
  - Verified: `TestLockExcludesAndNamesHolder`, `TestLockBeatenToTheRace`
    (fails with the inode check disabled); e2e `TestHubsStartTogether`
    (failed 15 of 20 runs without the lock, passes 20 of 20 with it) and
    `TestHubStartsDuringHandoff` (with the lock released early, the third
    hub kills the draining second hub as stale).
- Not verified: the GUI in a browser across a handoff (the event stream
  reconnects and skips the entries it has, as after a hub restart).
- Status: done.

## 10. Detached agents

- Goal: acceptance criteria 18–21: the sessions of a launched agent survive
  a handoff, a restart and a crash of the hub.
- Done:
  - `internal/cli/detached.go`: `agent --hub stdio` attaches to the daemon
    on `DIR/agent-NAME.sock`, and starts it (`--daemon`, own session, lock
    file) if none answers. `agent.Listen` serves the daemon's connections,
    the newest one wins.
  - `internal/hub/launched.go`: the launched-agents file, `RestoreLaunched`
    at hub startup, `StopAgent` (`DELETE /api/agents/NAME`,
    `claude-hub vk --stop`). The end of a launched agent's stream leaves its
    sessions `disconnected`, not `exited`.
  - Agent: `shutdown` frame, `--orphan-timeout`; `hello` carries `version`
    and `build` (`internal/build`: the hash of the binary).
  - `task start`: the hub in the background, log in
    `$XDG_RUNTIME_DIR/claude-hub.log`.
- Verified (e2e, with hubs and agents as processes):
  `TestLaunchedAgentSurvivesHub` (handoff to a hub with no `--launch`, then
  `SIGKILL` and a new hub: same session, complete log, new messages),
  `TestAttachStartsOneDaemon`, `TestOrphanTimeout`,
  `TestOrphanTimeoutNoHub`, `TestStopAgent`, `TestStopAgentVersions`;
  `TestVK` and `TestLaunchStdio` now run detached agents.
  `go test -race -count=3 ./...` passes and leaves no daemon; macOS
  cross-build passes. `task start` tried by hand (start, takeover, bad
  option).
- **Not verified with the real `vk`**: no VM runs from the Claude sandbox.
  Open assumption: a process in its own session, with no descriptor of the
  `vk exec` stream, survives the end of `vk exec`. If the guest agent kills
  the whole process tree of the command, the daemon dies with the stream
  and the sessions end as before this step.
- Status: done, real-vk check open.

## 11. Upgrade command

- Goal: acceptance criteria 22–23: one command, or one click, hands the
  hub over to a new build with the same options.
- Done: `internal/hub/upgrade.go` (`Version`, `Upgrade`: preflight with
  `hub --check`, then the successor with the hub's options, token and
  output), `GET /api/version`, `POST /api/upgrade`, `hub --upgrade-from`
  and `--check`, `claude-hub upgrade`, `claude-hub version`, the hub file
  with `pid`, `build`, `binary` and `args`, `task upgrade`, and the
  "Restart on new build" button.
- Verified:
  - e2e: `TestUpgrade` (another build of the test binary: reported, started
    by `claude-hub upgrade`, same URL, session continues, hub file updated;
    the same build is refused), `TestUpgradePreflight` (a failing file is
    not started and its output comes back), `TestHubCheck`.
  - By hand: `task start`, a new file at the binary's path, `task upgrade`
    (vet, tests, build, upgrade): new pid, same URL and token, the log
    continues in the same file.
  - Headless Chromium 110: the button is shown with another build in
    `--upgrade-from`, hidden with the same build. The click is not tested
    in a browser.
- Status: done.

## 12. Rollback of a failed handoff

- Goal: acceptance criteria 24–26: a new build that fails after the
  takeover does not end the service.
- Done: `handoff.Successor` (`Watch`: `ready` within 15 s, then the
  probation; `TakeBack`: end the new hub, listeners from the duplicates),
  `Takeover.Ready` and `Release`, `version` in the takeover request. The
  hub command serves in a loop (`hubRun.serve`): after a take back it
  locks, listens on the same sockets and serves again. `hub --probation`.
- Verified:
  - `internal/handoff`: `TestWatch` (no version, closed before ready,
    silent, closed in the probation, release, probation over).
  - e2e, with a "bad hub" process that takes the listeners and fails:
    `TestRollbackBeforeReady` (ends, or stays silent and is killed; the old
    hub serves the same session on the same URL, then hands over to a good
    hub), `TestRollbackInProbation`, `TestReleaseEndsOldHub`,
  - `go test -race -count=2 ./...` passes; macOS cross-build passes.
    `TestRollbackRestoresLaunched` (after a take back, the hub attaches
    again to a detached agent), `TestSignalDuringProbation`.
- Not covered: a new hub that hangs (SPEC, open questions).
- Status: done.

## 13. Agents of another build

- Goal: acceptance criteria 27–30: an agent becomes a new build without
  the loss of its sessions; where it cannot, a session moves to another
  agent; the transcripts outlive the agent process.
- Done:
  - `internal/agent/reexec.go`: `upgrade` frame (protocol version 3),
    check of the binary, readers stopped with a read deadline, state file,
    `exec` in place, `Restore` in the new image. The agent makes the pipes
    of Claude itself (`os.Pipe`), and reads lines with its own buffer, so
    that an incomplete line passes too.
  - `internal/agent/logfile.go`: one file per session log in
    `STATE/logs/NAME/`, loaded at startup, removed 7 days after the end.
  - `internal/hub/agentupgrade.go`: `UpgradeAgent`
    (`POST /api/agents/NAME/upgrade`, `claude-hub upgrade --agent NAME`) and
    `MoveSession` (`POST /api/sessions/ID/move`).
  - Hub: `welcome` is sent before the agent is listed; `Close` forgets the
    connections that it closes.
- Verified:
  - e2e: `TestAgentUpgradeInPlace` (a file that does not run is refused
    and the session continues; a new build at the agent's path: same agent
    pid, same claude pid, new build in the hub, 10 entries with none lost
    or doubled; a second upgrade), `TestDetachedAgentUpgrade` (the daemon
    keeps its pid and its socket, the hub attaches again),
    `TestMoveSession`, `TestLogsOutliveAgent` (agent killed, new hub, new
    agent: the session is `exited` with its log; a read-only state
    directory works in memory).
  - Unit: `TestLoadLogs`, `TestWelcomeIsFirstFrame`,
    `TestParkKeepsIncompleteLine` (the readers stop while Claude is in the
    middle of a line; the log gets the whole line when they start again).
  - `TestAgentReconnectSameHub`: 120 runs with no failure after the
    `welcome` fix (it failed about 1 run in 20 before).
  - `go test -race -count=2` passes; macOS cross-build passes.
  - By hand, with the static binary and a shell script as claude: hub with
    a launched detached agent, `claude-hub upgrade` (new hub pid, same
    URL, the session is there), `claude-hub upgrade --agent` (same daemon
    pid, new build), a message after each, `vk --stop`: no process left.
- Not covered: `UpgradeAgent` on a real vk VM; an incomplete line across a
  real `exec` (the unit test covers the stop and the restart of the
  readers, the e2e tests cover the `exec` between two lines).
- Status: done.

## 14. The hub names and sends the agent's binary

- Goal: acceptance criteria 27–28 in their present form: an agent becomes
  the build of its hub wherever it runs, and never another build.
- Done:
  - `internal/agent/binary.go`: a local file with the hash (own path, then
    `STATE/bin/claude-hub-BUILD`), else `need`; reception of the `blob`
    frames into a temporary file, hash check, rename; a private temporary
    directory when the state directory cannot be written; the binaries
    other than the running and the previous one are removed after an
    upgrade.
  - `internal/hub/agentupgrade.go`: `upgrade` with the SHA-256 of the
    hub's binary, `sendBinary` (parts of 1 MiB, outside the reader of the
    agent's frames), refusal for another platform. The hub no longer
    copies through `vk exec` for an upgrade.
  - `os` and `arch` in `hello` and in `GET /api/agents`;
    `build.Sum`, `build.Open`.
  - This replaces the two ways of step 13: the file at the agent's path,
    whatever build it was, and a path sent by the hub.
- Verified:
  - e2e: `TestAgentUpgradeInPlace` (agent of an older build: the hub sends
    its binary, which lands in `STATE/bin` with the right hash and mode;
    same agent and claude pids, 7 entries; a second upgrade sends
    nothing), `TestAgentUpgradeFromOwnPath` (the hub's build at the
    agent's path: nothing is sent), `TestDetachedAgentUpgrade`.
  - Unit: `TestRefusedBinary` (a hash that is not one, a part not asked
    for, a wrong hash: an `error` frame each, no file left, the agent
    still serves), `TestPruneBinaries`, `TestUpgradeAgentRefusals`
    (another platform, version 2, unknown agent).
  - `go test -race -count=2 ./...` passes; macOS cross-build passes. The
    staged tree was tested in a separate checkout before the commit.
  - By hand, two static builds: a hub and a launched detached agent of an
    older build. `claude-hub upgrade --agent`: 12 MB sent, the agent has
    the hub's build after 0.1 s, same daemon pid, the session answers.
- Not covered: a transfer through a real `vk exec` or `ssh` stream; a
  directory that does not allow execution (the `version` check refuses,
  by the same code as any binary that does not run).
- Status: done.

## 15. In-place upgrade is opt-in

- Goal: acceptance criterion 34: the hub can replace an agent's binary
  only when the agent allows it.
- Done:
  - `--allow-self-upgrade` (agent), `vk --allow-self-upgrade`,
    `allow_self_upgrade` of `POST /api/vk`, `hub --vk-allow-self-upgrade`.
  - Protocol version 5: `upgradable` in `hello`. The agent refuses
    `upgrade` without the option; the hub refuses (409) before it sends
    anything; `upgradable` in `GET /api/agents`.
  - GUI: no Upgrade button for such an agent, the reason in its details,
    left out of "Upgrade all agents", "Older build · restart to update".
- Verified:
  - Unit: `TestUpgradeNeedsFlag` (agent: `upgradable` false in hello,
    `error` for `upgrade` and `blob`, no file), `TestUpgradeAgentRefusals`
    (hub: 409 that names the option, `upgradable` in the agent info).
  - e2e: `TestAgentUpgradeNeedsFlag` (409, same build, nothing sent, the
    session continues), `TestVK` (the option reaches the agent in the VM;
    off by default); `TestAgentUpgradeInPlace` upgrades twice, so the
    option survives the `exec`.
  - `go vet ./...` and `go test ./...` pass.
- Not covered: `hub --vk-allow-self-upgrade` by a test (it sets the same
  field as `vk --allow-self-upgrade`).
- Status: done.

## 16. The hub upgrades itself only on request

- Goal: acceptance criterion 35: the hub replaces itself (upgrade,
  revert) only with `hub --allow-self-upgrade`.
- Done: `Config.AllowSelfUpgrade`; `Upgrade` and `Revert` answer 409
  that names the option; `self_upgrade` in `GET /api/version`; the GUI
  hides "Restart on new build" and "Revert" without it; `task start` and
  `task run` pass the option, so `task upgrade` keeps working.
- Verified: e2e `TestUpgradeNeedsFlag` (409 for both, `claude-hub
  upgrade` exits 1, same hub and build); `TestUpgrade` and
  `TestUpgradePreflight` run with the option.
- Status: done.

## 17. A stop ends the session, whatever holds Claude's output

- Goal: acceptance criterion 36. Found on a vk agent: after a bwrap
  wrapper exited, a stop and then a `shutdown` left the daemon alive,
  with the wrapper a zombie: the relay waited for the end of a stdout
  that a sandboxed process held open, and `Close` waited for the relay.
- Done:
  - Claude in a process group of its own, killed as a group; the process
    reaped as soon as it exits; the reap state in the upgrade state file.
  - After a kill, the output has `killGrace` (2 s) to end; then a read
    deadline ends the relay, and the exit entry says that the output
    stayed open. `Close` (the shutdown) kills through the same path.
- Verified: unit `TestWrapperExitsFirst` (the wrapper is reaped, the
  session goes on, a stop ends it), `TestKillWithEscapedProcess` (a
  `setsid` child holds stdout: `Close` returns, the exit entry says why;
  without the deadline it hangs, checked by hand). `go test ./...` and
  `go test -race -count=3 ./internal/agent` pass.
- Not covered: a real bwrap (nested bwrap fails in the dev VM).
- Status: done.

## 18. Configuration file

- Goal: acceptance criterion 37: the hub's options and the token in a
  TOML file, so that a hub starts with no option.
- Done: `internal/cli/config.go` (BurntSushi/toml, the first dependency):
  `--config-file PATH`, else
  `$XDG_CONFIG_HOME/claude-hub/claude-hub.toml`, else
  `/etc/claude-hub/claude-hub.toml`; `--no-config`; in every command. A
  key of `[hub]` is an option of `hub`: a single one of the command line
  wins, a repeatable one adds to the list of the file. `token`, and the
  hub's `[hub] token`, come after `CLAUDE_HUB_TOKEN`. An unknown key, or a
  list for a single option, is an error.
- Verified: unit `TestConfigApply`, `TestConfigApplyErrors`,
  `TestConfigLoad` (the order of the files, `--no-config`),
  `TestConfigToken`, `TestHubCheckConfig`; e2e `TestHubConfigFile` (the
  token of the file, both agent listeners, the port of the command line).
  The tests read no file of the machine (`cli.SystemConfig`,
  `XDG_CONFIG_HOME`). By hand: a hub from a file with `[hub] token`.
- Not covered: options of `agent` in the file (only its token).
- Status: done.

## 19. TLS listeners and the hub's log

- Goal: acceptance criterion 38: the GUI over HTTPS, the agents over
  `tls:` and `tls+unix:`, with a certificate that the hub generates when
  it has none; `--log`.
- Done: `internal/cli/tls.go`: `hubCert` (the files of `--tls-cert` and
  `--tls-key`, else `hub.crt` and `hub.key` of
  `$XDG_CONFIG_HOME/claude-hub`, generated under a lock), `clientTLS`
  (pinned certificate, or a CA and the host name; only pinned over a unix
  socket). Hub: `--https`, `--http ''`, TLS on the agent listeners (the
  raw sockets pass in a handoff), the `cert` of the hub file, no Host
  check and a `Secure` cookie over TLS. Agent: `--hub tls:`, `tls+unix:`,
  `--hub-cert`. `--log FILE|stdout|stderr`, also in the configuration file.
- Verified: unit `TestHubCertGenerated` (names, mode, reuse, expiry, bad
  files kept), `TestHubCertFiles`, `TestClientTLSPinned`,
  `TestClientTLSCA`, `TestCallHTTPS`, `TestSetLog`, `TestHubTLSOptions`;
  e2e `TestHubTLS` (an HTTPS-only hub, sessions over `tls:` with
  `--hub-cert` and over `tls+unix:` with the default file, `vk --stop`
  through the hub file, the log file), `TestHTTPSAuth`. By hand: a
  handoff between two hubs with HTTPS and both TLS listeners (inherited,
  same certificate, the agent connects again), `curl --cacert hub.crt`.
- Not covered: a browser (it warns about a self-signed certificate until
  the user accepts it, or trusts `hub.crt`); an e2e agent that trusts
  another certificate (unit tests cover the refusal).
- Status: done.

## 20. Identities (planned)

- Goal: each side has an Ed25519 key, and a list of the peers it trusts.
- Plan: `internal/identity`: key generated at the first start (hub:
  `$XDG_CONFIG_HOME/claude-hub/`, agent: `--state-dir`, mode 0600);
  fingerprint `SHA256:…`; `known_agents.json` (name → key) on the hub,
  `known_hubs.json` on the agent.

## 21. Authenticated handshake (planned)

- Goal: each side proves its key; an agent name belongs to its key.
- Plan: `hello` and `welcome` carry the key and a nonce, the hub signs
  the transcript in `welcome`, the agent in a new `proof` frame. A known
  name with another key is refused and does not replace the connected
  agent. No compatibility: the frames are mandatory.

## 22. Mutual TLS (planned)

- Goal: the agents prove their identity in TLS too (step 19 did the
  hub's side).
- Plan: the agent presents a self-signed certificate of its key; the hub
  checks it against the trust list (no CA). `tcp:` stays in clear text,
  with a warning.

## 23. Pairing (planned)

- Goal: an unknown peer is trusted only after a validation on both sides.
- Plan: an agent that does not know its hub starts the pairing by itself
  (so every agent pairs at its first start on this build). Both sides show
  a 6-digit code derived from both keys and the session; the GUI lists the
  request (approve, reject; revoke later); the agent asks on its terminal,
  or takes `--hub-key SHA256:…` when it has none. Agents that the hub
  starts (`--launch`, `--vk`) pair with no question. The token then only
  allows a pairing request.
