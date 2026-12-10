# fcsbx template: Ubuntu 24.04 + systemd + sshd + Claude Code.
# Built with Docker, then flattened into a read-only ext4 base image.
FROM ubuntu:24.04
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
      systemd systemd-sysv dbus openssh-server iproute2 iputils-ping ca-certificates \
      curl git sudo python3 python3-pip python3-venv ripgrep jq less nano procps \
      build-essential unzip \
 && rm -rf /var/lib/apt/lists/* \
 && userdel -r ubuntu 2>/dev/null || true
RUN useradd -m -u 1000 -s /bin/bash agent \
 && echo 'agent ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/agent \
 && passwd -d root \
 && systemctl enable systemd-networkd ssh \
 && systemctl mask systemd-resolved systemd-timesyncd apt-daily.timer apt-daily-upgrade.timer \
      motd-news.timer e2scrub_reap.service systemd-networkd-wait-online.service getty@tty1.service \
 && mkdir -p /run/fcsbx-up \
 && sed -i 's/^#\?PasswordAuthentication.*/PasswordAuthentication no/' /etc/ssh/sshd_config \
 && printf 'AcceptEnv TERM COLORTERM\nUseDNS no\n' > /etc/ssh/sshd_config.d/fcsbx.conf \
 && rm -f /etc/ssh/ssh_host_*
COPY fcsbx-init /sbin/fcsbx-init
COPY ssh-hostkeys.service /etc/systemd/system/
RUN systemctl enable ssh-hostkeys.service
COPY claude /usr/local/bin/claude
COPY --chown=1000:1000 claude-settings.json /home/agent/.claude/settings.json
COPY claude-settings.json /etc/fcsbx/claude-settings.json
COPY --chown=1000:1000 CLAUDE.md /home/agent/.claude/CLAUDE.md
RUN echo '{"hasCompletedOnboarding":true,"bypassPermissionsModeAccepted":true}' > /home/agent/.claude.json \
 && chown 1000:1000 /home/agent/.claude.json
