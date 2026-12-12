# fcsbx — microVM sandboxes for Claude Code

`fcsbx` runs [Claude Code](https://claude.com/claude-code) inside disposable **microVMs** on
[Cloud Hypervisor](https://www.cloudhypervisor.org/), with a workflow close to Docker Sandboxes
(`docker sandbox` / `sbx`):

```console
$ cd ~/src/myproject
$ fcsbx run
created claude-myproject (workspace /home/me/src/myproject)
starting claude-myproject.. ready in 1.5s (10.213.0.2)
# → Claude Code starts inside the VM (bypassPermissions), in /home/me/src/myproject
```

- **Real VM isolation** (KVM): Claude runs with `bypassPermissions` inside its own kernel, not in a container.
- **Live workspace**: the project directory is shared with virtio-fs at the **same absolute path**.
- **Credentials never enter the VM**: a host proxy injects your Anthropic credential into API calls.
- **Egress allowlist**: the guest has no route to the internet, only to a host proxy that filters by domain.
- **Rootless at runtime**: root is needed once (`fcsbx setup`); VMs, virtiofsd and proxies run as you.
- **Git workflow** (`--clone`): the agent works on a private clone, you `fcsbx fetch` its branches.
- **Fast**: ~1.5–3 s from `fcsbx start` to a usable shell (host-dependent); sandboxes are persistent until `fcsbx rm`.

> Status: experimental, single-host, x86_64 Linux. Tested on Debian 12 under WSL2 (nested KVM).

---

## Table of contents

- [Prerequisites](#prerequisites)
- [Installation](#installation)
- [Credentials](#credentials)
- [Commands](#commands)
- [Volumes](#volumes)
- [Ports](#ports)
- [Environment variables](#environment-variables)
- [Git workflow (--clone)](#git-workflow---clone)
- [Network policy](#network-policy)
- [Templates](#templates)
- [Security model](#security-model)
- [How it works](#how-it-works)
- [Troubleshooting](#troubleshooting)
- [Limitations](#limitations)
- [License](#license)

---

## Prerequisites

### Host

| Requirement | Why | Check |
|---|---|---|
| Linux **x86_64** with **KVM** | Cloud Hypervisor needs hardware virtualization (nested virtualization works, e.g. WSL2) | `ls -l /dev/kvm` |
| Read/write access to `/dev/kvm` | run VMs as your user | `id` shows group `kvm`, or `setfacl -m u:$USER:rw /dev/kvm` |
| **Unprivileged user namespaces** | virtiofsd sandbox + read-only `.git` guard | `unshare -Ur true` must succeed. Ubuntu ≥ 23.10 restricts them via AppArmor (`kernel.apparmor_restrict_unprivileged_userns`) |
| `sudo` (once) | create the tap interfaces and nftables rules | |
| `iproute2`, `nftables` | used by `fcsbx setup` | `ip -V`, `nft -v` |
| `e2fsprogs` (`mkfs.ext4`) | per-sandbox writable disk | `mkfs.ext4 -V` |
| `openssh-client` (`ssh`, `ssh-keygen`) | attach to the guest | |
| **Docker** (user in group `docker`) | build templates (Dockerfile → rootfs) and build virtiofsd | `docker info` |
| **Go ≥ 1.22**, `make`, `git`, `curl` | build `fcsbx`, fetch dependencies | `go version` |
| **Claude Code** installed on the host | its binary is copied into the template | `claude --version` |
| An Anthropic credential | see [Credentials](#credentials) | `fcsbx doctor` |
| systemd (optional) | `setup --install` recreates the network at boot | |

Disk: ~1.5 GB per template image, plus the writable layer of each sandbox (sparse, grows with use).

### Downloaded by `make deps`

| Component | Version | Source |
|---|---|---|
| `cloud-hypervisor`, `ch-remote` (static) | v55.0 | GitHub releases of cloud-hypervisor |
| Guest kernel `vmlinux` (virtio-fs, virtio-net, ext4, overlayfs) | ch-release-v7.2.8 | GitHub releases of cloud-hypervisor/linux |
| `virtiofsd` (no binary release: built in a `rust:1-bookworm` container) | v1.15.0 | gitlab.com/virtio-fs/virtiofsd |

Override versions with `make deps CH_VERSION=... KERNEL_RELEASE=... VIRTIOFSD_TAG=...`.

---

## Installation

```bash
git clone https://github.com/Oxyrobit/fcsbx.git && cd fcsbx

make deps        # cloud-hypervisor, guest kernel, virtiofsd -> ~/.local/share/fcsbx
make install     # builds fcsbx -> ~/.local/bin/fcsbx  (make sure ~/.local/bin is in PATH)

# once, as root: taps fcsbx0..15 owned by you + nftables rules (+ boot unit)
sudo ~/.local/bin/fcsbx setup --user "$USER" --install

fcsbx template build   # Docker build of the default "claude" template (~1-2 min)
fcsbx doctor           # everything should be "ok"
```

`setup` must be re-run after a reboot unless `--install` was used. Under WSL2, `--install`
needs systemd enabled in `/etc/wsl.conf`.

To upgrade Claude Code inside the sandboxes: upgrade it on the host, then `fcsbx template build`.
New sandboxes use the new image; existing ones keep theirs until recreated.

---

## Credentials

The guest is configured with `ANTHROPIC_BASE_URL=http://fcsbx-host:8080` and a placeholder key.
The host proxy removes whatever authentication the guest sends and injects the real credential,
taken from the first source found:

1. `ANTHROPIC_API_KEY` in the environment of the `fcsbx start`/`run` command
2. `CLAUDE_CODE_OAUTH_TOKEN` in the environment
3. `~/.config/fcsbx/credentials` (recommended for subscriptions):
   ```bash
   claude setup-token          # on the host, prints a long-lived token
   install -m600 /dev/null ~/.config/fcsbx/credentials
   echo 'CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-...' >> ~/.config/fcsbx/credentials
   # or: ANTHROPIC_API_KEY=sk-ant-api03-...
   ```
4. The host's Claude Code login (`~/.claude/.credentials.json`): short-lived access token,
   only valid while the host `claude` keeps refreshing it.

The credential is read on every request, so it can be changed without restarting sandboxes.

---

## Commands

Every command has detailed help: `fcsbx help COMMAND` or `fcsbx COMMAND --help`.

| Command | Description |
|---|---|
| `sudo fcsbx setup [--taps N] [--user U] [--install]` | One-time host network setup (taps + nftables). `--taps` = max concurrent sandboxes (default 16) |
| `fcsbx doctor` | Check all prerequisites |
| `fcsbx template build [--name N] [--dir D]` | Build a template from a Dockerfile (default: embedded `claude`) |
| `fcsbx template ls` / `prune` | List template images / delete unused ones |
| `fcsbx run [OPTIONS] [DIR] [-- ARGS]` | Create + start the sandbox for `DIR` (default `.`) and launch Claude in it |
| `fcsbx create [OPTIONS] [DIR]` | Create only |
| `fcsbx start NAME...` | Boot |
| `fcsbx stop NAME...` | Clean shutdown |
| `fcsbx rm [-f] NAME...` | Delete the sandbox (never the workspace) |
| `fcsbx ls [-q]` | List sandboxes: state, IP, volumes, ports, workspace (`-q`: names only) |
| `fcsbx inspect NAME...` | Full details as JSON (environment values masked) |
| `fcsbx shell NAME [CMD...]` | Login shell, or run a command, in the workspace inside the VM |
| `fcsbx allow add\|rm NAME DOMAIN...` / `allow ls [NAME]` | Per-sandbox extra allowed domains, applied live |
| `fcsbx port publish\|unpublish NAME SPEC...` / `port ls [NAME]` | Publish guest TCP ports on the host, live |
| `fcsbx cp NAME:PATH HOSTPATH` / `cp HOSTPATH NAME:PATH` | Copy files (recursive; relative guest paths = workspace) |
| `fcsbx fetch NAME...` | Bring the branches of a `--clone` sandbox into `refs/remotes/fcsbx-NAME/*` |
| `fcsbx prune [-f]` | Remove all stopped sandboxes |
| `fcsbx df` | Disk usage of templates and sandboxes (really allocated / sparse size) |
| `fcsbx completion bash\|zsh` | Shell completion script (`eval "$(fcsbx completion bash)"`) |
| `fcsbx logs [--serial\|--supervisor] NAME` | Egress/API proxy log (default), guest console, or host-side log |
| `fcsbx check [--accept] NAME...` | Report `.git` created by the guest (see [Security model](#security-model)) |
| `fcsbx version` / `help` | |

Options of `run` / `create`:

| Option | Default | |
|---|---|---|
| `--name NAME` | `claude-<dirname>` | sandbox name |
| `--template T` | `claude` | template |
| `--cpus N` | 4 | vCPUs |
| `--memory MIB` | 4096 | RAM |
| `--disk GIB` | 20 | writable layer (sparse) |
| `--allow DOMAIN` | | extra egress domain, repeatable, `*.example.com` for subdomains |
| `-v`, `--volume HOST:GUEST[:ro\|rw]` | `ro` | extra shared directory, repeatable (see [Volumes](#volumes)) |
| `-p`, `--publish [[IP:]HOST:]GUEST` | IP `127.0.0.1` | publish a guest TCP port (see [Ports](#ports)) |
| `-e`, `--env KEY=VALUE\|KEY` / `--env-file F` | | environment variables (see [Environment](#environment-variables)) |
| `--clone` | off | git workflow: private clone in the VM (see [Git workflow](#git-workflow---clone)) |
| `--git-rw` | off | let the guest write `.git` (**dangerous**, see below) |
| `--shell` | off | (`run`) attach bash instead of Claude |
| `-w`, `--workdir DIR` | workspace | (`run`) session directory, absolute or relative to the workspace |
| `-d`, `--detach` | off | (`run`) create/start and print the name, do not attach |
| `--rm` | off | (`run`) remove the sandbox when the session ends (`--clone`: fetch first) |

Examples:

```bash
fcsbx run                                    # current directory, interactive Claude
fcsbx run ~/src/api --cpus 8 --memory 8192   # bigger VM
fcsbx run --allow registry.terraform.io      # one more allowed domain for this sandbox
fcsbx run -v ~/datasets:/data                # extra directory, read-only
fcsbx run -v ~/.cache/pip:/home/agent/.cache/pip:rw   # shared pip cache, read-write
fcsbx run -- -p "run the tests and fix them" # non-interactive Claude
fcsbx run --shell                            # bash in the VM
fcsbx shell claude-api 'sudo apt-get install -y postgresql-client'
fcsbx run -p 3000 -e NODE_ENV=development     # dev server reachable at http://127.0.0.1:3000
fcsbx run --clone --rm -- -p "fix issue #42 on a new branch"   # then: git merge fcsbx-<name>/<branch>
fcsbx cp claude-api:coverage/ ./coverage-from-vm
eval "$(fcsbx completion bash)"
fcsbx logs claude-api | grep DENY            # what did the sandbox try to reach?
fcsbx stop claude-api && fcsbx rm claude-api
```

Inside the VM: user `agent` (uid 1000, passwordless `sudo`), Ubuntu 24.04, systemd, your project at
the same path as on the host. Everything outside the workspace (installed packages, `~agent`) persists
across `stop`/`start` and is discarded by `rm`.

---

## Volumes

Like `docker run -v`, but **read-only by default**:

```bash
fcsbx run -v ~/datasets:/data \
          -v ~/.cache/pip:/home/agent/.cache/pip:rw \
          ~/src/project
```

- `HOST:GUEST[:ro|rw]`, repeatable (max 8). `HOST` must be a directory (virtio-fs cannot share a
  single file); `~` is expanded. Parent directories created under `/home/agent` belong to `agent`.
- **`ro` is enforced on the host** (`virtiofsd --readonly`): even root in the guest, after a
  `mount -o remount,rw`, cannot write.
- `rw` volumes get the same protection as the workspace: every `.git` inside is read-only for the
  guest, and new `.git` are reported by `fcsbx check` / `stop` / `start`. Anything the host executes
  from a `rw` volume is a guest → host channel: prefer `ro`.
- Volumes are **fixed at creation** (`fcsbx rm NAME` then create again to change them);
  `fcsbx ls` shows their count, `sandbox.json` the details.
- Refused: your home directory or a parent of it, `~/.ssh`, `~/.claude`, fcsbx's own directories
  (host side); system paths (`/etc`, `/usr`, `/proc`, `/run`, ...), `/home/agent` itself,
  `~agent/.ssh`, `~agent/.claude`, anything overlapping the workspace or another volume, and paths
  with spaces, quotes, `,` `:` `#` (guest side).
- Requires a template built with fcsbx ≥ the version that added volumes; with an older template the
  volumes are not mounted and `fcsbx start` warns.

---

## Ports

```bash
fcsbx run -p 3000 -p 8080:80 ~/src/web     # host 127.0.0.1:3000 -> guest 3000, 127.0.0.1:8080 -> guest 80
fcsbx port publish claude-web 0.0.0.0:9000:9000   # live, exposed on the LAN (explicit)
fcsbx port unpublish claude-web 9000
fcsbx port ls
```

- Syntax `[[HOST_IP:]HOST_PORT:]GUEST_PORT[/tcp]`, TCP only. **The host IP defaults to `127.0.0.1`**
  (Docker defaults to `0.0.0.0`): a dev server is not exposed to your network unless you ask.
- The relay runs in the sandbox's supervisor; host → guest only. It does not open any path from the
  guest to the host (nftables rules are unchanged).
- `-p` applies at creation; `fcsbx port publish/unpublish` changes ports live (or for the next start
  if the sandbox is stopped). A port already used on the host or by another sandbox is refused.
- The guest service must listen on `0.0.0.0` (or the guest IP), not only on `127.0.0.1`.

---

## Environment variables

```bash
fcsbx run -e DATABASE_URL=postgres://... -e GITHUB_TOKEN --env-file .env.dev
```

- `KEY=VALUE`, or bare `KEY` to take the value from your shell (skipped if unset). `--env-file`:
  `KEY=VALUE` lines, `#` comments, optional `export`. `-e` wins over files.
- At creation, variables are **baked** into the sandbox (`sandbox.json`, mode 0600) and set in every
  session (`run`, `shell`). On a later `run`, `-e` applies to that session only.
- Values travel to the guest over ssh stdin into a temporary 0600 file that the session sources and
  deletes: they never appear on a command line. `fcsbx inspect` masks them.
- Anything you pass is readable by the agent. For the Anthropic credential, rely on the proxy instead.

---

## Git workflow (`--clone`)

```bash
cd ~/src/project                     # a git repository (top level)
fcsbx run --clone                    # the agent works on a private clone, commits on branches
fcsbx fetch claude-project           # -> refs/remotes/fcsbx-claude-project/*
git log -p HEAD..fcsbx-claude-project/fix-42
git merge fcsbx-claude-project/fix-42
```

- The host repository is shared **read-only** at `/mnt/fcsbx-src`. On first boot the guest clones it
  to the same path as on the host, with `origin` = the host repository (`git fetch origin` inside the
  VM picks up your new commits). Only committed work is cloned, not your uncommitted changes.
- The agent's `.git` is its own: it can commit, branch, rebase. Nothing it does touches your working
  tree, your `.git` or your hooks; its work reaches you only through `fcsbx fetch` (run with host
  hooks disabled) and what you choose to merge.
- `--rm` fetches before removing, so no commit is lost. `prune`/`rm` do not: fetch first.
- The strongest isolation mode: prefer it whenever the task fits in commits.

---

## Network policy

- The guest has **no route** to the internet and **no DNS**. nftables only lets it reach its own
  gateway on two ports:
  - `3128`: HTTP/HTTPS forward proxy (`HTTPS_PROXY` is preset, also for apt). `CONNECT` only to ports
    80/443, only to allowlisted domains.
  - `8080`: Anthropic API reverse proxy with credential injection.
- Allowlist: `~/.config/fcsbx/allowlist` (created with defaults on first use: GitHub, GitLab, npm,
  PyPI, Go proxy, crates.io, RubyGems, Maven Central, Ubuntu/Debian mirrors). One domain per line,
  `*.domain` matches subdomains. Re-read on every request. Per-sandbox additions: `--allow` at creation, or live with
  `fcsbx allow add NAME example.com '*.example.com'` (`allow rm`, `allow ls`).
- The proxy refuses destinations resolving to loopback, private, link-local or multicast addresses,
  even for allowlisted names.
- Sandboxes cannot reach each other nor other sandboxes' proxies.
- `fcsbx logs NAME` shows every `ALLOW` / `DENY` / `API` request.

Tools that ignore `HTTPS_PROXY` have no network, by design.

---

## Templates

A template is a Dockerfile; `fcsbx template build` builds it with Docker, exports the filesystem and
turns it into a read-only ext4 image shared by all sandboxes of that template.

```bash
mkdir mytpl && cd mytpl
cat > Dockerfile <<'EOF'
FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends \
      systemd systemd-sysv dbus openssh-server iproute2 ca-certificates curl git sudo \
      golang-go postgresql-client && rm -rf /var/lib/apt/lists/*
RUN userdel -r ubuntu; useradd -m -u 1000 -s /bin/bash agent \
 && echo 'agent ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/agent \
 && systemctl enable systemd-networkd ssh && mkdir -p /run/fcsbx-up
COPY claude /usr/local/bin/claude
EOF
fcsbx template build --name go --dir .
fcsbx run --template go
```

Requirements for a custom template: systemd, sshd, systemd-networkd, user `agent` with uid 1000,
an empty `/run/fcsbx-up` directory. `fcsbx-init` is injected automatically and the host `claude`
binary is copied into the build context as `claude`. Use `assets/claude/` as a reference
(settings, SSH host key generation, `CLAUDE.md` for the guest).

Images are versioned (`rootfs-<timestamp>.ext4`); each sandbox stays pinned to the image it was
created with. `fcsbx template prune` removes images no sandbox uses.

---

## Security model

The VM boundary (KVM + Cloud Hypervisor, with seccomp) isolates the guest from the host. The weak
point of any live-shared workspace is different: **anything the host later executes from the
workspace is a guest → host channel**.

- **`--clone` mode** shares the repository read-only: the guest has no write path to your files at all.
- **Volumes are read-only by default**; `:rw` volumes are treated like the workspace below.
- **`.git` is read-only for the guest** (default). Git hooks, `core.fsmonitor`, `core.pager`, aliases
  and filters in `.git` are executed by git on the host and never appear in `git diff`. Before
  virtiofsd starts, every `.git` in the workspace is bind-mounted read-only in a private user+mount
  namespace: the host kernel enforces it, root inside the guest cannot bypass it. `git status`,
  `log` and `diff` work in the guest; commits are done on the host after review. `--git-rw` disables
  this.
- **A new `.git` created by the guest** (e.g. `sub/.git` with a hook) cannot be protected in
  advance. It is reported by `fcsbx stop`, makes `fcsbx start` refuse to boot, and is listed by
  `fcsbx check`. Inspect it, then `fcsbx check --accept NAME`.
- **Everything else in the workspace is untrusted input for the host**: `Makefile`, `package.json`
  scripts, test files, `go.mod` toolchain lines, `.envrc`, `.vscode/`... These do show in `git diff`:
  **review the diff before running builds, tests or installs on the host.**
- `fcsbx` refuses to share `/`, your home directory or any parent of it, `~/.ssh`, `~/.claude`, and
  its own state/config directories.
- The guest can *use* your Anthropic credential through the proxy (that is the point), but cannot
  read it.
- The allowlist limits where data can go, not what is sent: exfiltration to an allowed domain
  (e.g. a GitHub gist) remains possible.

Found an escape? Please open an issue (or a private security advisory on GitHub).

---

## How it works

```
host                                                         guest (microVM)
────                                                         ───────────────
fcsbx run ──► fcsbx _supervise NAME (detached, one per VM)
                ├─ proxies on 10.213.N.1:3128 / :8080  ◄──── HTTPS_PROXY / ANTHROPIC_BASE_URL
                ├─ fcsbx _vfs (userns+mntns, .git ro)
                │    └─ virtiofsd --sandbox namespace  ◄──── virtio-fs "ws" → same path
                ├─ one virtiofsd per volume (--readonly ◄─── virtio-fs "volN" → GUEST path
                │    unless :rw)
                └─ cloud-hypervisor
                     ├─ vda: templates/T/rootfs-*.ext4 (ro, shared)  ┐ overlayfs = /
                     ├─ vdb: sandboxes/NAME/upper.ext4 (rw)          ┘ (fcsbx-init)
                     └─ net: tap fcsbxN (owned by you)  ─────────────► eth0 10.213.N.2
fcsbx shell/run ── ssh (per-sandbox key) ──────────────────────────► sshd, user agent
```

- `fcsbx-init` (PID 1 shim) mounts the overlay, writes hostname, network, SSH key and proxy settings
  from the kernel command line, then `pivot_root`s and execs systemd.
- The supervisor holds a lock on the sandbox and on its tap (taps are "sticky" per sandbox);
  `fcsbx stop` sends it SIGTERM → `sync` + `systemctl poweroff` over ssh → ACPI power button → kill.
- The writable layer stays busy under the overlay root and cannot be unmounted at shutdown, so it is
  flushed explicitly (by `fcsbx stop`, and by a `fcsbx-final-sync.service` unit that `fcsbx-init`
  installs in `final.target` for a poweroff started inside the guest).
- Published ports are host listeners in the supervisor relaying to the guest; `fcsbx port` updates
  `sandbox.json` and signals the supervisor (SIGUSR1).

State:

```
~/.local/share/fcsbx/
  bin/{cloud-hypervisor,ch-remote,virtiofsd}   vmlinux
  templates/<name>/rootfs-<timestamp>.ext4     templates/<name>/current -> ...
  sandboxes/<name>/sandbox.json upper.ext4 id_ed25519 run.json
                   proxy.log serial.log supervisor.log
~/.config/fcsbx/allowlist  credentials
```

Environment overrides: `FCSBX_CH`, `FCSBX_VIRTIOFSD`, `FCSBX_KERNEL`, `XDG_DATA_HOME`, `XDG_CONFIG_HOME`.

---

## Troubleshooting

| Symptom | Fix |
|---|---|
| `no fcsbx* taps` | `sudo ~/.local/bin/fcsbx setup --user $USER` (taps are lost on reboot without `--install`) |
| `all N taps busy` | stop a sandbox or re-run setup with a larger `--taps` |
| `timeout waiting for guest ssh` | `fcsbx logs --serial NAME`, `fcsbx logs --supervisor NAME` |
| `virtiofsd: ... operation not permitted` | unprivileged user namespaces are disabled (see prerequisites) |
| Claude: `API Error: 401` / `Please run /login` | no valid credential on the host: `fcsbx doctor`, see [Credentials](#credentials) |
| `403 fcsbx: blocked by egress policy: <host>` | domain not allowlisted: edit `~/.config/fcsbx/allowlist` or `fcsbx allow add NAME <host>` |
| `refusing to start: new .git in a shared directory` | a `.git` appeared in the workspace: inspect it, then `fcsbx check --accept NAME` |
| `refusing to share ...` | the workspace is (or contains) a sensitive directory; use a project subdirectory |

---

## Limitations

- No snapshot/restore (vhost-user-fs devices cannot be snapshotted); cold boot ~1.5–3 s.
- Workspace paths containing spaces or quotes are refused (passed on the kernel command line).
- Volumes: directories only, fixed at creation; each one adds a virtiofsd process and ~0.5 s of boot.
- No Docker inside the sandbox yet; no GPU. Ports: TCP only.
- Killing the VM (not `fcsbx stop`) can lose data written in the last seconds outside the workspace.
- No per-sandbox CPU/IO quotas beyond the VM size.
- Single host; no remote/cluster mode.

---

## License

[MIT](LICENSE) © 2026 Oxyrobit
