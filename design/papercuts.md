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
- `pgrep -f PATTERN | head -1` has the same trap as `pkill -f`: it can
  return the calling shell. Keep `$!` when a script starts a process.
- `net.Pipe` is unbuffered: a write blocks until the other side reads. Do
  not use it to fake an agent connection.
- `httptest.Server.Close` blocks while a streaming response (SSE) is open.
  Call `CloseClientConnections` first.
- claude's Bash tool refuses a standalone `sleep N`. For a long-running
  command in a test, use `python3 -c "import time; time.sleep(90)"`.
- The interrupt control request gets
  `{"type":"control_response","response":{"subtype":"success",...}}` on
  stdout, and the turn ends with a `result` of subtype
  `error_during_execution`.
- In the Claude sandbox, `~/.cache/go-build` is read-only, and the error is
  a misleading `imports net: cannot find package`. Set
  `GOCACHE=/tmp/claude-gocache`.
- `(*net.UnixConn).ReadMsgUnix` returns n = -1 with a timeout error: check
  `n > 0` before slicing.
- Closing a `*net.UnixListener` created by `net.Listen` removes the socket
  file. Call `SetUnlinkOnClose(false)` before closing a listener whose
  socket lives on (handoff). A listener from `net.FileListener` does not
  remove the file.
- A process stopped with `SIGSTOP` does not act on `SIGTERM` until
  `SIGCONT`; only `SIGKILL` ends it.
- `kill(pid, 0)` succeeds on a zombie: after killing a child of another
  process, do not wait for it to disappear; wait for the resource (the TCP
  port) instead.
- A unix socket file cannot be locked: `open` fails with `ENXIO`, and
  `flock` on an `O_PATH` descriptor fails with `EBADF`. Lock a separate
  file.
- `flock` locks belong to the open file description: two `open`+`flock` in
  one process exclude each other, which lets unit tests play two processes.
- A test that runs `runHub` must set `XDG_RUNTIME_DIR` to a temporary
  directory, else it talks to the developer's running hub.
- A Claude session started from the hub GUI can run on an agent that is
  `./claude-hub` of this repository, in bwrap, with other sessions. Do not
  kill `claude-hub` by name, and try the Taskfile with another binary:
  `XDG_RUNTIME_DIR=$(mktemp -d) task start BIN=/tmp/x/claude-hub`.
- The real `$XDG_RUNTIME_DIR` and `~/.cache` are read-only in that sandbox.
- A unix socket path is limited to about 100 bytes, and `t.TempDir()` paths
  are long. For a socket, use `os.MkdirTemp("", "d")`.
- `os.UserCacheDir` reads `XDG_CACHE_HOME` before `HOME`: a test that fakes
  a home directory must clear it.
- A `flag.Duration` cannot tell "not given" from `0`: use `fs.Visit`.
- `grep -c PATTERN FILE` prints `0` and exits 1 with no match, and prints
  nothing for a missing file.
- A second request to an agent that just exited can still find it
  connected: the hub removes it when the read fails, not when it sends.
- To commit a few hunks of a file that also holds somebody else's changes,
  without `git add -p`: apply the same edit to `git show HEAD:FILE`, store
  it with `git hash-object -w --stdin`, and stage it with
  `git update-index --cacheinfo 100644,BLOB,FILE`.
- A hub that another hub started (upgrade) keeps the stderr pipe of the
  first one: in the e2e tests, `hubProc.exited` of the first hub closes
  only when both have ended. Kill the successor from the pid of the hub
  file.
- Headless Chromium is in `~/.cache/ms-playwright/chromium-1045`:
  `chrome --headless --no-sandbox --user-data-dir=DIR
  --virtual-time-budget=6000 --dump-dom URL` prints the DOM after the
  scripts ran. The first run can print nothing.
- In a shell pattern, `?` matches any character: `${URL%%/?*}` does not
  cut at `/?`. Write `/\?*`.
- Another Claude session can work in the same tree. `git add FILE` then
  takes its changes too. Look at `git status` before each commit, and stage
  a shared file as "staged version + this edit" (see the entry on
  `git update-index`).
- To test a hub that fails after a takeover, the peer must be another
  process: the old hub kills the process at the other end of the control
  connection, which in a single-process test is the test itself (`kill`
  spares its own pid, so the unit tests are safe).
- With a probation, a hub that handed over exits later: `startHub` gives
  `--probation 200ms`; a test that waits for that exit must not give a
  long one.
- `exec.Cmd.StdinPipe` returns a wrapper, not the `*os.File`. To keep or
  pass the descriptor, make the pipe with `os.Pipe` and give the other end
  to `cmd.Stdin`.
- `(*os.File).Fd` puts the file in blocking mode: the deadlines stop
  working. To use the descriptor and keep the file as it is, go through
  `SyscallConn().Control`.
- `syscall.Dup` gives a descriptor without close-on-exec: that is how a
  descriptor passes through `syscall.Exec`. In the new image, call
  `syscall.SetNonblock(fd, true)` before `os.NewFile` to get a file that
  takes deadlines.
- After `exec`, `os.FindProcess(pid).Wait()` still reaps a child of the old
  image: the process id is the same.
- To check that a commit made from a part of the working tree is whole:
  `git checkout-index -a --prefix=/tmp/idx/`, then build and test there.
- A hub lists an agent only after `welcome`. A test that plays the hub on
  a raw connection must do the same before it sends another frame.
- The agent kills only the process that it started. If that process has a
  child that holds its stdout (a wrapper, `sh -c '...; sleep 30'`), the
  exit entry comes when the child ends. In a test, end the script with
  `exec`.
- `encoding/json` writes a `[]byte` field as base64: a binary travels in a
  JSON frame with no code. Keep a part well under `wire.MaxLine`.
- The hub of an in-process test is the test binary: `build.Sum()` there is
  the hash of `os.Args[0]`.
- `git add DIR` also takes the new files of another session in that
  directory: name the files.
