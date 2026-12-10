# The claude-hub development environment: Go (with cgo, for -race), task
# (task-rs), git, pnpm and Node.js. `vk dev` builds and boots it; see
# config.toml, which also mounts the host's Claude Code binary. The tool
# versions and hashes are in setup-tools.sh.
FROM golang:1.27.4-trixie AS dev

ARG DEVUSER_UID=1000
ARG DEVUSER_GID=1000

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      bash-completion ca-certificates curl git jq less openssh-client procps \
      python3 sudo xz-utils \
 && rm -rf /var/lib/apt/lists/*

# pnpm puts Node.js and the global packages here, outside /home/dev
# so that the mounts on the home directory do not hide them.
ENV PNPM_HOME=/opt/pnpm-home
ENV PATH=$PNPM_HOME/bin:$PNPM_HOME:$PATH

COPY setup-tools.sh /tmp/setup-tools.sh
RUN /tmp/setup-tools.sh && rm /tmp/setup-tools.sh

# The dev user has the host user's uid and gid, so that files written to the
# shared checkout keep the right owner.
RUN groupadd -g ${DEVUSER_GID} dev \
 && useradd -m -u ${DEVUSER_UID} -g ${DEVUSER_GID} -s /bin/bash dev \
 && echo 'dev ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/dev \
 && mkdir -p /home/dev/go /home/dev/.cache/go-build /home/dev/.cache/claude-hub \
 && chown -R dev:dev /home/dev

ENV GOPATH=/home/dev/go \
    PATH=/home/dev/go/bin:/usr/local/go/bin:$PATH
WORKDIR /workdir
USER dev
