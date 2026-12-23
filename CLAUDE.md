# CLAUDE.md

## What this is
union: a shared, low-cost, low-maintenance, portable way to host the owner's small single-user apps, replacing the per-app Azure database plus App Service pattern. The one-line premise is in `README.md`; the problem and constraints in `docs/PROBLEM.md`; the options survey, the owner's answers and the current lean in `docs/OPTIONS.md`. Read those before designing anything.

## Safety rules (read first)
- **This repo is public.** Never add a per-app entry, list or registry of apps: apps must be able to self-onboard with nothing changed on the union side (`docs/PROBLEM.md`, "Constraints"). Do not name, describe or hint at any app, repo or project other than the ones already named in `docs/PROBLEM.md`.
- Never commit tenant, subscription, resource group, account or host names, ids, addresses, keys, tokens, connection strings, e-mail addresses or spend figures. Terraform tfvars, backend config and state are gitignored; real values live outside the working tree, mode 600, or in GitHub environment secrets. Use `example.*` hosts and obvious placeholders.
- **Naming:** the project is `union`, the deployment is `Unicorn` (`docs/NAMING.md`: which names take which). The codename may appear in tracked files; the VM, resource group and every other environment name may not, and `name` and `api_name` have no default so the real values stay in gitignored tfvars.
- Before committing, scan what you are about to stage for the above (`scripts/check-no-data.zsh`; CI runs it too).
- Never create tags or releases, run or approve release or deploy workflows, `terraform apply`, or touch cloud resources unasked. `terraform plan` and read-only `az` and `gh` calls are fine when the owner asks.

## Status and next steps
**The solution is built** (`docs/DESIGN.md` is the source of truth): one container image (Debian with systemd, amd64) that a host runs rootless, with its state on volumes. Inside, a tunnel hands requests to nginx on a unix socket, each app runs rootless under its own unix user with a Postgres role and database (peer authentication over a unix socket), Entra does every kind of auth, app images arrive as blobs, and Terraform holds the storage and the identities. Built and tested: the image, converge, `union-swap.sh` with its rollback, and the deploy service, driven end to end through the edge's socket by the container test.

**Not built:** a release pipeline for the image (the owner builds it by hand; a tag builds only the binaries). **Not rehearsed:** restoring onto a new host from the offsite backup.

**Next** (ask before designing anything with real tradeoffs): `docs/DESIGN.md` section 14. Nothing may be applied unasked.

## Working preferences (from the owner)
- **A question gets an answer in text.** Change files, commit or push only when asked.
- **Never invent an auth scheme.** All auth uses Entra (sign-in, deploy, host access).
- **Do not over-slice PRs.** Prerequisites that belong together go in one PR.
- **Merge only when told** ("merge"). Before reporting CI green, confirm the run is for the PR's head commit.

## Layout
- `README.md`: one sentence.
- `docs/PROBLEM.md`, `docs/OPTIONS.md`: the problem statement and the options survey. `docs/NAMING.md`: union versus Unicorn.
- `.vscode/union.code-workspace`: the VS Code workspace.
- `docs/DESIGN.md`: the design (decisions, risks, what is not built). `docs/RUNBOOK.md`: the owner's steps, in order, with placeholders only. `docs/APP-CONTRACT.md`: what an app must be and gets (the tenant-facing interface).
- `scripts/check-no-data.zsh` (the data guard), `scripts/setup-hooks.zsh`, `scripts/test.zsh`; `.githooks/pre-commit`; `tests/*.test.zsh`.
- `.github/workflows/ci.yml` (jobs `guard`, `deploy`, `terraform`), `.github/workflows/release.yml` (on `v*` tags: builds the amd64 binaries and their sha256 values, not the image), `.github/workflows/vuln.yml` (weekly `govulncheck`), `.github/dependabot.yml`; `ops/release/build-binaries.sh`.
- `ops/image/`: `Containerfile` (the product image; build from the repository root), `union-converge.service` and `union-shared-root.service`, `union-swap.sh` (bash, runs on the host outside the container: starts, swaps and rolls back).
- `ops/converge/`: `converge.sh` (bash, runs inside the container at every start; settings in `/etc/union/host.env`), `test-container.zsh` (needs rootless Podman and network, not in `scripts/test.zsh`), `e2e-api.sh`, `Containerfile.test` (the product image plus test tools), `Containerfile.child`, `Containerfile.app` (the fake tenant image).
- `deploy/`: the Go module for the deploy service. `cmd/union-deploy-api`, `cmd/union-deploy-helper` (also `backup` and `restore` modes), `cmd/union-healthd` are the product; `cmd/union-signer` is the federation signer (WORKERS.md); `cmd/union-contract` is the tenant-side contract check; `cmd/e2estub` and `cmd/e2eapp` are test-only. `internal/` holds token, request, api, jobs, ratelimit, blob, descriptor, state, helper, host, ipc, config, identity, health, audit, signer.
- `ops/deploy-client/deploy.sh` and `.github/actions/{deploy,contract}`: the tenant-side CI tail and contract check, pinned by commit sha by each app; `tests/deploy-client.test.zsh` tests the script.
- `infra/identity/`, `infra/platform/`: Terraform layers (state, plans, tfvars and `backend.hcl` are gitignored; only `*.example` files are tracked).

## Environments
- Dev: Linux, zsh, rootless Podman. The deployment's real names, `host.env` and credentials are only in gitignored files outside the tree and on the host's volumes.

## Commands
- `scripts/setup-hooks.zsh` (once per clone) enables the data guard as a pre-commit hook. `scripts/check-no-data.zsh -a` scans every tracked file. `scripts/test.zsh` runs the shell tests. `ops/converge/test-container.zsh` builds the image and runs the container test (about 8 minutes). `zsh -n <file>` checks syntax.
- Real private terms (names, domains) go in `~/.config/union/private-terms` (one per line, mode 600, never committed); the guard also blocks them. CI has no such file, so run the guard locally before pushing.
- Before pushing, re-read your diff for the safety rules above.

## Conventions
- Docs describe the current or desired state and the direction. They hold no spend figures.
- Shell: idiomatic zsh. Shebang `#!/usr/bin/env zsh`, then `emulate -L zsh` and `setopt err_exit no_unset pipe_fail`. Use `zparseopts`, `$+commands[cmd]`, `print -u2`; `if` blocks, not `[[ ]] && cmd`; no `which`, no `echo` flags, no backticks. Anything that changes the system is idempotent, backs up rather than overwrites, and supports `-n` (dry run) and `-h`. Check syntax with `zsh -n`. Scripts that run on the host or in the image use bash.
- Tests for logic in the same change as the code.

## Git workflow
`master` is protected (PR required, branch up to date, admins included, no force-push, no deletion). Releases are immutable, and `v*` tags are locked by a ruleset (only repo admins can create them). Branch off `master`, open a PR, squash-merge (the squash title ends with `(#N)`); branches delete on merge. Required checks: `guard` and `deploy`; add each new job's name to the protection when the job lands (owner-owned GitHub setting; the owner may ask Claude to do it). Claude merges only when the owner says so. Commit messages: short imperative summary.
