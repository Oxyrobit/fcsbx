# fcsbx — microVM sandboxes for Claude Code

A `docker sandbox` / `sbx`-like workflow on **Cloud Hypervisor** microVMs, rootless at runtime.

```
cd ~/projects/foo
fcsbx run                        # create + boot (~2.5 s) a microVM for this dir, attach Claude (bypassPermissions)
fcsbx run --shell                # bash instead
fcsbx run -- -p "fix the tests"  # args after -- go to claude
fcsbx ls | start NAME | stop NAME | rm -f NAME | shell NAME [CMD] | logs [--serial] NAME
```

## Mapping to Docker Sandboxes

| sbx | fcsbx |
|---|---|
| microVM per sandbox | Cloud Hypervisor v55, one VM per sandbox, no root |
| workspace at same path | virtio-fs (virtiofsd `--sandbox namespace`), live, same absolute path, files owned by you |
| templates | Dockerfile → `docker export` → read-only ext4 (`fcsbx template build [--name N --dir D]`), versioned, pinned per sandbox |
| persistent sandbox | per-sandbox sparse ext4 overlay upper layer, survives stop/start |
| network policy | guest reaches only its own host proxy (nftables). Domain allowlist `~/.config/fcsbx/allowlist` (+ `--allow`). No DNS in guest. Non-public IPs refused even for allowed names |
| credential injection | Claude talks to `http://<gw>:8080`; host proxy replaces the guest placeholder with the real credential. Token never enters the VM |

Credential source (first found): `$ANTHROPIC_API_KEY`, `$CLAUDE_CODE_OAUTH_TOKEN`,
`~/.config/fcsbx/credentials` (`CLAUDE_CODE_OAUTH_TOKEN=...` from `claude setup-token`, chmod 600),
then the host login `~/.claude/.credentials.json` (short-lived, valid while the host claude refreshes it).

## Install

```
make deps install template
sudo ~/.local/bin/fcsbx setup --taps 16 --user $USER --install   # once: taps + nftables + boot unit
fcsbx doctor
```

`setup --install` copies the binary to `/usr/local/libexec/fcsbx-net` (root-owned) for `fcsbx-net.service`;
re-run it after changing setup code.

## Layout

```
~/.local/share/fcsbx/
  bin/{cloud-hypervisor,virtiofsd,ch-remote}  vmlinux
  templates/<name>/rootfs-<ts>.ext4  current -> ...
  sandboxes/<name>/{sandbox.json,upper.ext4,id_ed25519,run.json,serial.log,proxy.log,supervisor.log}
~/.config/fcsbx/{allowlist,credentials}
```

Network: tap `fcsbxN`, host `10.213.N.1`, guest `10.213.N.2`; proxy `:3128` (CONNECT 80/443 + http, allowlist), API `:8080`.

Each running sandbox = one detached `fcsbx _supervise` process (holds `run.lock` + a tap lock) owning
virtiofsd, cloud-hypervisor and the two proxies. `stop` = SIGTERM → ssh poweroff → ACPI → kill.

## Guest

`/sbin/fcsbx-init` (PID 1 shim): overlay(vda ro + vdb rw) → hostname / network / ssh key / proxy env from the
kernel cmdline → `pivot_root` → systemd. User `agent` (uid 1000, passwordless sudo), sshd with per-sandbox key.

## Limits / TODO

- no snapshot/restore (vhost-user-fs is not snapshottable); cold boot ~2.5 s
- workspace paths with spaces are refused (kernel cmdline)
- tools ignoring `HTTPS_PROXY` have no network (by design)
- no Docker-in-sandbox yet
