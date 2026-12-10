#!/bin/bash
#
# Install the tools of the claude-hub dev VM, as root, during the image build:
#
# - task: the WALLIX task-rs fork (https://github.com/wallix/task-rs), a Rust
#   rewrite of https://taskfile.dev/, drop-in compatible with Taskfile.yml.
# - pnpm: the standalone build, which manages Node.js and the global packages.
# - Node.js, installed with pnpm (not Debian's node), for the tests of the GUI.
#
# Claude Code is not in the image: the VM runs the host's binary, mounted
# read-only (see config.toml).
#
# PINS: every version, and the SHA256 of every archive that this script
# downloads itself. pnpm checks Node.js against the nodejs.org SHASUMS256.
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

# Node.js, global under $PNPM_HOME (set by the Dockerfile). The store stays
# in the image: pnpm installs the global packages as symlinks into it, so a
# store in $tmp leaves node dangling.
store=/opt/pnpm-store
pnpm --store-dir "$store" runtime set node "$NODE_VERSION" --global --yes

# The checks run after the cleanup, so a tool that needs $tmp fails here.
rm -rf "$tmp"
node --version
task --version
