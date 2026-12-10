#!/bin/bash
#
# Install the tools of the claude-hub dev VM, as root, during the image build:
#
# - task: the WALLIX task-rs fork (https://github.com/wallix/task-rs), a Rust
#   rewrite of https://taskfile.dev/, drop-in compatible with Taskfile.yml.
# - pnpm: the standalone build, which manages Node.js and the global packages.
# - Node.js and Claude Code, installed with pnpm (not Debian's node).
#
# PINS: every version, and the SHA256 of every archive that this script
# downloads itself. pnpm checks Node.js against the nodejs.org SHASUMS256
# and Claude Code against the registry integrity.
#
# To bump task-rs: update TASK_VERSION, then take TASK_SHA256 from
#   https://github.com/wallix/task-rs/releases/download/v${TASK_VERSION}/task-linux-x86_64.sha256
# To bump pnpm: update PNPM_VERSION, then run `sha256sum` on
#   https://github.com/pnpm/pnpm/releases/download/v${PNPM_VERSION}/pnpm-linux-x64.tar.gz

TASK_VERSION=4.16.0
TASK_SHA256=459549a6615fc40a98001c3fd00032ca99ea0fe80927a781926fe63240094914

PNPM_VERSION=12.28.0
PNPM_SHA256=1ff4db79e0b3d029189e7c1ae8e23e7de1ea0136f180e7e87fcbb283af1e0ee4

NODE_VERSION=26.15.0
CLAUDE_CODE_VERSION=2.1.337

# ---------------------------------------------------------------------------

set -euo pipefail

# download URL SHA256 FILE: fetch URL to FILE, and fail if the hash differs.
download() {
	curl -fsSL --retry 3 -o "$3" "$1"
	echo "$2  $3" | sha256sum -c -
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# task-rs
download "https://github.com/wallix/task-rs/releases/download/v${TASK_VERSION}/task-linux-x86_64.tar.gz" \
	"$TASK_SHA256" "$tmp/task.tar.gz"
tar --no-same-owner -C "$tmp" -xzf "$tmp/task.tar.gz" task
install -m 0755 "$tmp/task" /usr/local/bin/task
mkdir -p /etc/bash_completion.d
/usr/local/bin/task --completion bash >/etc/bash_completion.d/task

# pnpm: the binary needs the dist/ directory next to it.
download "https://github.com/pnpm/pnpm/releases/download/v${PNPM_VERSION}/pnpm-linux-x64.tar.gz" \
	"$PNPM_SHA256" "$tmp/pnpm.tar.gz"
mkdir -p /opt/pnpm
tar --no-same-owner -C /opt/pnpm -xzf "$tmp/pnpm.tar.gz"
ln -sf /opt/pnpm/pnpm /usr/local/bin/pnpm

# Node.js and Claude Code, global under $PNPM_HOME (set by the Dockerfile).
# The store is only needed during the build.
store="$tmp/pnpm-store"
pnpm --store-dir "$store" runtime set node "$NODE_VERSION" --global --yes
# pnpm runs no install script by default; Claude Code's postinstall puts its
# native binary in place, so allow that one package.
pnpm --store-dir "$store" add --global --allow-build=@anthropic-ai/claude-code \
	"@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}"

node --version
claude --version
task --version
