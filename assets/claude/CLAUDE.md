# fcsbx sandbox

You run inside an fcsbx microVM. The project directory is shared live with the host.

- Every `.git` in the workspace is **read-only** (host-side protection: git hooks and config
  would otherwise run on the host). `git status/log/diff` work; do not try to commit, stage,
  checkout or change git config. Leave changes in the working tree: the host user reviews
  and commits them.
- Network: only through the HTTP(S) proxy already configured (`HTTPS_PROXY`), allowlisted
  domains only. A 403 from the proxy means the domain is blocked: say so, do not try to bypass.
