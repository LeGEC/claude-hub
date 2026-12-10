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
