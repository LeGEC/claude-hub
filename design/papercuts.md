# claude-hub — papercuts

- Headless permission prompts need `--permission-prompt-tool stdio`. Without
  it, `claude -p` denies any tool call that needs approval, with no prompt.
- Nested bwrap does not work inside the Claude sandbox of the dev VM
  (`bwrap: setting up uid map: Read-only file system`). The bwrap test is
  skipped there; run it on the host.
- In the dev VM, `claude` is the bwrap wrapper script; the real binary is
  `docker/wabbuilder-bin/claude-bin`.
- `go test -race` needs `CGO_ENABLED=1` here (the environment default is 0).
- `pkill -f 'claude-hub hub'` kills the calling shell when the pattern is in
  its own command line. Use `pkill -x claude-hub`.
- With `--replay-user-messages`, claude also echoes the `control_response`
  lines that the host sends.
