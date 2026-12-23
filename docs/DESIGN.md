# union: design

What exists and why. [PROBLEM.md](PROBLEM.md) is the problem and its constraints, [OPTIONS.md](OPTIONS.md) the survey this came from, [APP-CONTRACT.md](APP-CONTRACT.md) what an app must be, [RUNBOOK.md](RUNBOOK.md) the owner's steps. Everything below uses placeholders (`example.com`, `<label>`); no tenant data, ids or host names appear here or may be added.

## 1. Summary

union is **one container image**. A host runs it as one rootless container; everything that must survive lives on volumes. Inside, systemd runs three layers: an **edge** (nginx on a unix socket, reached only by a tunnel), a **deploy service** (token check, privilege-separated) and **app namespaces** (a unix user, a rootless container, a Postgres role and database each).

```
 browser ── CDN (TLS, wildcard name) ◄── outbound connection ── cloudflared
                                                                    │ unix socket
 ┌───────────────── one container (systemd as PID 1) ───────────────┼──────────────────────────┐
 │                                                                  ▼                          │
 │  nginx:  <label>.example.com ── unix socket ──► app container (rootless, a unix user each)  │
 │          union.example.com   ── loopback ─────► deploy-api (unprivileged parser)            │
 │                                                    │ unix socket                            │
 │                                                    ▼                                        │
 │                                                 deploy-helper (root, fixed verbs only)      │
 │  Postgres (unix socket, peer authentication)    healthd (host checks)    signer (optional)  │
 └─────────────────────────────────────────────────────────────────────────────────────────────┘
        ▲ read (the host's certificate)                       ▲ write, own prefix only (the app's deploy identity)
  blob storage: images container, one prefix per namespace; backups container
```

- No port is published or listened on. Nothing connects in: the tunnel dials out.
- An app's namespace is the Entra object id of its own deploy identity. A readable label is bound to that id on first use. union keeps no list of apps: the per-app state is private host state, and the grants live in Entra and Azure RBAC, written from each app's own identity layer.
- An app builds an OCI image, uploads it to its own blob prefix and calls the deploy service, which loads it, migrates, starts it rootless, checks its health and rolls back on failure.

## 2. The image and the host

- **Contents** (`ops/image/Containerfile`): Debian stable, pinned to its release because the next one brings another Postgres major; Postgres, nginx, Podman and cloudflared from their package repositories; the deploy service's binaries, built from this repository in the same build. Packages are installed at build time, never at start.
- **Fixed ids.** The platform's accounts (`postgres` 990, `union-tunnel` 981, `union-edge` 982, `union-deploy` 983, `union-fed` 985) have the same uid and gid in every image, because files on the volumes carry them.
- **Converge at start.** `union-converge.service` runs `converge.sh` at every start. It is idempotent, writes the configuration of everything above, then verifies it. Its settings are `UNION_NAME=value` lines in `/etc/union/host.env`, on a volume and root-owned; they are read as data, never run, and none is a secret. It never touches app namespaces: the deploy helper owns those and brings them back from its state (section 7.6).
- **Volumes:** `/etc/union` (settings, the host's identity, tunnel credentials, app environments), `/var/lib/union` (the label table, records, uids, dumps, the signing key), `/srv/apps` (app data), `/var/lib/postgresql` and `/etc/postgresql`, `/home` (each app's image store). Everything else is disposable.
- **Swapping** (`ops/image/union-swap.sh <image>`, run outside the container by the unprivileged user that owns it): stops the container, starts one from the new image on the same volumes with fixed flags, and waits until converge has succeeded and the platform's health answers through the edge. If that fails, it starts the previous image again. Apps are down for the swap.
- **What the host provides:** rootless Podman, cgroup v2 with cpu, memory and pids delegated, `/dev/net/tun`, enough subordinate ids (RUNBOOK section 1), and starting the container at boot. The container gets `SYS_ADMIN` and `NET_ADMIN` inside its own user namespace, for systemd's sandboxes, the firewall and the nested containers; it has no privilege on the host.

## 3. Namespace, label and descriptor

- **Namespace** = the caller's Entra object id, from the validated token. Immutable and unforgeable.
- **Label** = the hostname label and the unix user name. The app asks for it in its image; the first deploy claims it and binds it to the namespace in private host state. The same label from another namespace is refused. Grammar `^[a-z][a-z0-9-]{1,23}$`; platform and Postgres names are reserved. Releasing a label is a manual step.
- **A namespace is bound to its identity, deliberately.** Recreating the deploy identity gives a stranger to the host: its deploy is refused and the data stays with the old id. This is what stops a recreated or squatted identity from taking over someone else's data. An app avoids it with `prevent_destroy`; when it has happened, the owner rebinds by hand (RUNBOOK, "Rebinding a label").
- **Descriptor** = the image's `union.*` labels, so the image is the only input. Validated strictly, never interpreted as code; an unknown key is refused. The keys are in APP-CONTRACT section 2.
- **Configuration at deploy time.** Non-secret values come in the deploy request as an `env` map with allow-listed names (`APP_*`, `ASPNETCORE_*`, `DOTNET_*`). Variables that steer the platform are reserved in any spelling. The host keeps the last-good set per namespace for rollback and restart. No secret is part of the contract.

## 4. The edge and the tunnel

- **DNS.** One proxied wildcard record at the CDN, pointing at the tunnel. A new app needs no DNS change. The public certificate is the CDN's wildcard, so no app's name reaches a certificate log.
- **Tunnel.** `cloudflared` runs as its own user (`union-tunnel`) in a hardened unit. Its one ingress rule sends every host under the domain to nginx's unix socket; any other host is a 404. The owner creates the tunnel and puts its credentials file on the volume; without it the unit stays stopped and nothing is reachable.
- **The socket is the boundary.** nginx listens only on `/run/union-edge/edge.sock`, in a directory open to root and `union-tunnel`. No app can reach it, so none can forge a request that looks like the CDN's. The firewall keeps the tunnel's user off private addresses, apart from a resolver.
- **Routing.** One nginx server block per bound label in `/etc/union/edge.d`, **generated by the deploy helper from the label table**, never from caller text, and checked with `nginx -t` before a reload. An unknown host is closed. Body and header limits, HSTS and `nosniff` are set here for every app.
- **Client address.** The CDN appends the address it saw to `X-Forwarded-For`; the edge passes on only that last entry, so a client cannot forge it.
- **Apps listen on a unix socket too**, not on loopback, so no app can reach another and skip its sign-in.
- **The CDN sees all traffic in plaintext**, session cookies and deploy tokens included (R16). Caching and rewriting features stay off.

## 5. Runtime

### 5.1 Rootless, per namespace

The helper creates a unix user per label (no login shell, lingering) and runs the app as that user's systemd unit, generated from a fixed skeleton into which only validated values go: read-only root filesystem; one writable mount (`/data`) and the socket directory; all capabilities dropped, `no-new-privileges`, default seccomp; memory and pid limits; `--userns=keep-id`, so files belong to the unix user. The unit and its environment file are root-owned: the app's user cannot change what runs.

### 5.2 Network

- **Outbound** is allowed to the internet only. nftables rules keyed on the app uid range (20000 to 29999) drop loopback, link-local, RFC 1918, CGNAT and the IPv6 equivalents. They bind the rootless network helper's traffic as well. An app's resolver must therefore be a public one.
- **Inbound** there is nothing: the input policy is drop, no port is open, and `converge verify` fails on any listener that is not on loopback.

### 5.3 Limits

Defaults: **16 namespaces**, **3 GiB of image store** and **5 GiB of data directory** per namespace, and 5 GiB per database. Memory is the descriptor's value clamped to its class's maximum (512 MiB for `web`, 1024 for `batch`).

- A deployment that would exceed a cap is refused before anything is loaded or changed. Images other than the current and the previous are pruned before each load and after a healthy switch.
- Between deployments `healthd` measures every minute. A database at its cap has its role stopped from logging in until it is back under 90%. A data directory over its cap is reported, and its next deployment refused. **No filesystem quota backs this**, so a runaway app can fill the host's disk in between (R8).
- **Classes** ([WORKERS.md](WORKERS.md)). For `union.class=batch` root sets the user slice's CPU weight to 50 and its cap to one CPU, raises the open-file limit and the OOM score, and puts the uid in the firewall's `batch_uids` set. Each uid may have 256 connections open at once, a batch uid 2000. Postgres has 256 MiB reserved. Nothing yet refuses a deployment whose memory limits add up to more than the host has.

### 5.4 Azure access for apps

An image may ask for `union.azure=true`: the app then finds a short-lived signed assertion in a file and exchanges it with Entra for a token in its own identity. A separate, networkless signer writes it. The design is in [WORKERS.md](WORKERS.md).

### 5.5 Sign-in

union has no sign-in layer. Each app signs its user in with Entra itself, as a public client with authorization code and PKCE (D6), so there is no shared credential and no secret. The app checks tenant, audience and owner.

## 6. Postgres

- The distro's package, on a unix socket only. TCP is off.
- **One role and one database per namespace**, both named like the label, created by the helper. `pg_hba` is one generic rule, `local all all peer`: the credential is the kernel's peer uid and no password exists (R3).
- **Names stay private between apps.** The socket is open to every app user, so converge revokes public SELECT on the catalogs and statistics views that list roles and databases, and CONNECT on the maintenance databases; the helper revokes CONNECT on each app database. Tools that list databases fail for app roles by design.
- Roles are not split into runtime and migration (R6).
- The major version is the image's. An image with another major refuses to converge on an older cluster, and the swap rolls back; the upgrade itself has no procedure yet.

## 7. The deploy service

Four Go binaries, one dependency (a JWT library). `deploy/` is the module.

### 7.1 Contract

`https://union.<domain>`, prefix `/v1`. Everything else is closed.

| Verb | Effect |
|---|---|
| `POST /v1/deployments` `{blob, sha256, env?}` | Queues a deployment for the caller's namespace; 202 and an id |
| `GET /v1/deployments/{id}` | State and a generic reason, for the owning namespace only |
| `GET /v1/deployments/{id}/log` | The last lines the migration and the start printed, at most 16 KiB; never the platform's own error text |
| `POST /v1/rollback` | Swaps current and previous. Takes no id: the target comes from the namespace's own record |
| `GET /v1/status` | The archive hashes of the current and the previous version |
| `GET /healthz` | Public: 200 or 503, empty body |

The caller never supplies a namespace, a command, a user name, a port or a path outside its own prefix: `blob` must be `<oid>/<name>-<sha256>.tar.gz` with the token's own object id. Unknown fields are refused. Refusals are a bare status with an empty body. Restoring a database is never offered over the internet.

### 7.2 Token checks

Signature with Entra's keys (RS256 only, bounded key refresh); exact tenant issuer; audience is union's API in either form; expiry and not-before; the `deploy` role; app-only (no `scp`; `idtyp`, if present, is `app`); `oid` a well-formed GUID. The API registration is single-tenant with assignment required, so Entra does not issue a token to an identity without the role.

### 7.3 Privilege separation

- **`union-deploy-api`** (unprivileged, sandboxed, on loopback): parses, validates the token, limits rates, records jobs, and talks to the helper.
- **`union-deploy-helper`** (root): one unix socket, serving only the parser's uid as the kernel reports it. It accepts `(namespace, blob, sha256, env, verb)`, validates everything again, and never passes caller text through a shell. Steps: download with the host's identity, check the sha256 **before** anything else reads the file, scan the archive in memory, bind the label, create user and database, load as the namespace's user, dump, migrate, switch, probe the health path, write the edge block. A failed health check restores the previous version; a failed first deployment is stopped; a failed migration never starts the new image.
- One deployment at a time per namespace, and a global cap. The app restarts in place: a short outage, no overlap of old and new.
- The helper's sandbox is lighter on purpose; the reasons are in `converge.sh` beside its unit, and `tests/converge-units.test.zsh` guards them.

### 7.4 The host's identity

An Entra app registration that the host signs in to with a certificate. Converge makes the key on the host at the first start; it never leaves the `/etc/union` volume, and only the certificate goes to the identity layer. Only root reads it. It grants reading the images container and, with backup on, writing and reading the backups container; nothing else.

### 7.5 Audit, dumps and backup

- **Audit.** One journal line per event, fixed keys in a fixed order; values that fail their pattern are written as `-`, so a caller cannot forge a line, and no field can carry a token.
- **Pre-migration dump.** Before each migration, `pg_dump` into a root-only file; the newest three are kept. It is the way back from a bad migration, not a backup: same host.
- **Offsite backup** (on when `UNION_BACKUPS_URL` is set). A daily timer uploads the same dump of every database to the backups container, create-only, with its sha256. The container is versioned and a lifecycle rule expires old copies. `union-deploy-helper restore` checks the hash and restores in one transaction as the label's own role, never as the superuser.

### 7.6 Reconcile

At every start the helper walks the label table and, per label, restores what a new container lacks: the user with its recorded uid and sub-ids, the role, the images (from the store on `/home`, or fetched again and checked against the recorded sha256 and image id), the unit, the environment file and the edge block. It neither dumps nor migrates. One label's failure never stops the others.

## 8. Infrastructure and trust

| Layer | Manages |
|---|---|
| `infra/platform/` | The storage account (Entra-only, no keys, versioned, delete lock) with the images, backups and state containers and their lifecycle rules; the custom write-only role apps use; optionally the small public account for the signer's public key |
| `infra/identity/` | union's API registration with the `deploy` role; the host's app registration, holding its certificate; the host's grants on the two containers |

Both are applied by the owner from a laptop, never by CI, so nothing that deploys can change who may. There is no app layer: apps write their own grants (APP-CONTRACT section 6a). The registry of who may deploy is Entra's role assignments.

## 9. Health and patching

- `healthd` runs every minute. Disk space, memory, Postgres and failed units decide `/healthz`; each app's health path, image stores near their cap, the last converge verification and a burst of failed or refused requests are signals in the journal only. A stale result reads as unhealthy.
- No alerts exist (D9); `/healthz` is there for an outside probe.
- Security updates install nightly inside the running container and last until the next swap, so a **rebuilt image is still needed regularly**. The kernel and its reboots are the host's.
- An app's own base image is updated by the app's releases.

## 10. Recovery

- **The container is lost:** start any good image on the same volumes.
- **The volumes are lost:** start the image, restore `host.env` and the tunnel credentials from the owner's private copies, give the new certificate to the identity layer, have each app deploy once (which recreates its role and an empty database), then restore each database from the newest offsite backup. Up to a day of data is lost, and everything in the apps' `/data`, which is not backed up.
- **This has not been rehearsed**: the restore is tested against a stand-in for storage, never from the real container onto a new host.

## 11. Risks

| # | Risk | State |
|---|---|---|
| R2 | The deploy service is reachable from the internet and next to root: a bug there is a compromise of the whole container | Accepted. Strict token checks, privilege separation, small, fuzzed. Fallback: the host polls a queue |
| R3 | Postgres authentication is the kernel's peer uid, not Entra | Accepted. No new scheme and no password |
| R5 | `public-paths` could expose data by mistake | Only static icons and the manifest are accepted, and nothing consumes the value yet |
| R6 | The runtime role owns its database | Accepted for single-user apps |
| R7 | The `deploy` role is the whole trust for deploying into one's own namespace | By design: Entra is the registry, and the owner applies it |
| R8 | A hostile or broken app exhausts the host's disk between measurements | Open. Caps at deploy, the database cap and pruning narrow it |
| R12 | A wildcard name makes every label resolve, so scanning shows which respond | Unknown hosts are closed; apps authenticate |
| R14 | One kernel, one Postgres and one container for every app: an escape exposes them all | Accepted. Rootless twice over, no capabilities, seccomp, egress rules, per-app roles, patching |
| R15 | The owner's source-hosting, cloud and CDN accounts are the root of trust | Accepted: account hygiene, not host design |
| R16 | The CDN terminates TLS and sees everything | Accepted. Short-lived deploy tokens scoped to one namespace |
| R18 | Reconcile may need an archive that the storage lifecycle rule has deleted | Accepted: the retention must exceed the longest gap between an app's deployments; otherwise it is redeployed by hand |
| R19 | The signing key is on the host: root there can act as every opted-in app until it is replaced | Accepted. Separate signer without network, roles limited per app ([WORKERS.md](WORKERS.md)) |
| R20 | The tunnel's credentials let whoever holds them receive the domain's traffic | Readable by the tunnel's user only; delete and recreate the tunnel on suspicion |

## 12. Decisions

| # | Decision |
|---|---|
| D1 | Debian stable, configured by an idempotent converge script |
| D5 | Security updates are unattended; reboots are the host's |
| D6 | App sign-in is a PKCE public client: no credential, no shared identity |
| D7 | Database authentication is peer over a unix socket |
| D8 | The deploy service is Go: small static binaries, fuzzed parsers. A queue the host polls stays as the fallback |
| D9 | No alerts for now |
| D10 | Each app has one `production` environment with the owner as required reviewer; it covers migration and deploy |
| D11 | Rollback is both the host's fast swap and a rebuild from an older tag. Migrations are additive and not reversed |
| D16 | The edge proxy is the distro's nginx |
| D17 | Apps reach Azure through host-vouched workload federation |
| D18 | The platform is one container image with its state on volumes, so any Linux host with rootless Podman can run it |
| D19 | Requests arrive through an outbound tunnel into a unix socket; there is no listening port and no origin certificate |

## 13. Tests

- `go test ./...` in `deploy/`: token forgeries, request validation, the job sequence against a fake host, and every host command's exact arguments. CI also fuzzes the parsers.
- `ops/converge/test-container.zsh` builds the image, runs it with `union-swap.sh`, and drives the real services through the edge's socket. Only Entra and storage are stood in for (`deploy/cmd/e2estub`). It covers the firewall, peer authentication, deploy, rollback, failed migration, label conflict, backup and restore, reconcile, resource classes, the signer, and a swap to a good and to a broken image.

## 14. Not built, not proven

| Item | State |
|---|---|
| Release pipeline for the image | **Not built.** A `v*` tag builds the binaries only; the owner builds the image by hand from a checkout. No image is published or signed |
| Offsite restore | **Never rehearsed** (section 10) |
| Backup of `/data` | Not built; only databases are copied off the host |
| Postgres major upgrade | No procedure (section 6) |
| Disk limit that holds between deployments | Not built (R8) |
| Alerts | Not built (D9) |
| S3 | An app socket is reachable by the edge and by no other app: proven with the fake app, not with Kestrel's own socket mode |
| S4 | The conditioned write role: a write under another prefix, a read, a list and a delete must each be refused on the real account |
| S5 | Sign-in as a public client works; still open: how long a server-side session lasts, and that an unassigned user is refused |
| S11 | What a real app token carries (`idtyp`, the `aud` and `iss` forms) is taken from documentation, not from a decoded token |
