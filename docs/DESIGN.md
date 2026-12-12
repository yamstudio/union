# union: design

Status: **draft for owner review. Design only, nothing is built.** Inputs: [PROBLEM.md](PROBLEM.md) and [OPTIONS.md](OPTIONS.md), which are the contract, and a read-only study of the two existing apps. Where a choice has a real tradeoff it is written as **Decision Dn** with options and a recommendation. Owner answers are recorded in section 12; a Decision marked decided is settled, the rest stay open. Spikes are listed in section 16 with their state.

Premise (settled in the docs): one hardened, zero-touch Linux VM on Azure hosts many small single-user apps. The host pulls OCI images delivered as blobs in Azure storage and runs them rootless, one unix user per app. Entra does all auth. A host-side deploy service validates an Entra token carrying a `deploy` app role that union defines and each app grants to itself. Postgres is shared. Backup is deferred. Leaving Azure is deferred. The v1 goal is to stop paying for Azure SQL and App Service.

This repo is public. Everything below uses placeholders (`example.com`, `<ns>`, `<owner>`). No tenant data, ids, host names or spend figures appear here or may be added.

## 1. Summary

- One VM, three layers of software: an **edge** (reverse proxy and TLS), a **deploy service** (token check, privilege-separated), and **app namespaces** (a unix user, a rootless container, a Postgres role and database each).
- An app's namespace is the Entra object id of its own deploy identity. A readable hostname label is bound to that id on first use. Union keeps no list of apps. The only per-app state is private host state created at first deploy, and the grants live in Entra and Azure RBAC, written from each app's own identity layer.
- Each app keeps its CI shape (build, tag, approval) but the deploy tail changes: build an OCI image, upload it to the app's own blob prefix, call the deploy service, which loads it, migrates, starts it rootless, checks health and rolls back on failure.
- Both apps need real work: a **Postgres port** (EF provider, raw SQL, collation, baseline migration, data move), **in-app Entra sign-in** (App Service built-in auth goes away), a **Containerfile**, and a **health endpoint**. Tasks has no production data yet, so it is the pilot. Budget has data and moves second.
- The biggest constraint risks are in section 11. The ones that need an owner decision first: the public certificate path must not publish tenant names (D4, replaced by D15), one shared sign-in identity on the host (D6), and the deploy service as the one internet-facing root-adjacent component (D8).

## 2. Study: what the two apps are today

Facts, read from the repos and their GitHub settings. "Both" means budget and tasks.

| Aspect | budget | tasks |
|---|---|---|
| Server | ASP.NET Core (net11), EF Core SQL Server, controllers | ASP.NET Core (net11), EF Core SQL Server, minimal endpoints |
| UI | React 19, Vite, Ant Design, ECharts, Leaflet | Svelte 5 PWA, Vite, offline layer (IndexedDB, C# core compiled to WebAssembly, service worker) |
| UI serving | Built UI copied to a `static/` folder next to the API; the API serves it (fallback to `index.html`) | Same, plus content types for `.wasm`, `.mjs`, `.webmanifest` and cache headers (hashed `/assets` immutable, the rest revalidated) |
| Artifact | `dotnet publish` output plus `static/`, zipped by the deploy action | Same |
| Runtime today | App Service, Windows, free tier | App Service, Linux, B1 |
| Database | Azure SQL Basic, own server, Entra-only auth | Azure SQL Basic, own server, Entra-only auth |
| DB access | Runtime: system-assigned managed identity as a SQL user with data read/write. Migrations: a CI identity as a SQL user with DDL, data read/write | Same |
| Config | One connection string app setting, no secrets; Entra tenant and sign-in ids in app settings | Same shape; one flat `TASKS_DB_CONNECTION` setting |
| Sign-in | App Service built-in Entra auth in front of everything; "assignment required", owner assigned; credential is a user-assigned managed identity as federated credential, no client secret. Public exceptions: icons and manifest (`excluded_paths`) so iOS can fetch them | Same. The API has no auth or user model of its own |
| Expired session | Redirect to the login page (not 401). Known deficiency in both | Same; the sync transport maps a redirect to a 401 and keeps pending changes |
| Health | None. The deploy smoke check treats a sign-in redirect as "up", so it proves little | `GET /health` exists, behind the sign-in layer |
| Migrations | EF migrations; a CI job applies them after an approval-gated environment; idempotent SQL printed in the run summary first | Same |
| SQL Server specifics | One migration with T-SQL (`DATEDIFF`, recursive CTE, `THROW`, `OPTION (MAXRECURSION)`); `decimal(18,2)` money; `DateOnly` | `UPDATE ... OUTPUT inserted`, `ISJSON` check constraint, `datetime2(3)`, a `BIN2` collation on one column, `Contains` relying on a case-insensitive collation, a row-lock counter for ordering |
| Case sensitivity | Default case-insensitive collation | Same; text search is `Contains` on title and notes |
| Third-party origins | Browser calls two public map services; the CSP names them | None |
| CI | `api`, `ui`, `terraform` jobs (required: `api`, `ui`). Real SQL Server container in tests. Build with warnings as errors, format, audit, OpenAPI drift test | `shell`, `terraform`, `dotnet`, `ui` jobs (all required), plus Playwright e2e and a data guard script |
| Release | Publish a GitHub Release (tag `v*`, tags locked by a ruleset). `guard` (tag on master), `checks`, `build`, `changes`, then `infra` (approval), `migrate` (approval), `deploy`. Rollback: re-run the workflow from an older tag | Same |
| GitHub environments | `production` (no reviewer), `production-infra` and `production-migrations` (owner is required reviewer). All allow only `v*` tags (migrations also `master`) | Same |
| OIDC | Immutable subject is on. Federated credentials per environment, one Entra app per privilege boundary (plan, infra, deploy, migrate) | Same |
| GitHub config | Two masked secrets (`TF_VARS`, `TF_BACKEND`) plus plain variables for client ids | Same |
| Terraform | `infra/identity/` (owner, laptop): CI identities, grants, sign-in app, assignment. `infra/` (CI, approval): plan, web app, SQL server and database. State in an Entra-only blob container, one per layer | Same, plus the state storage account itself and an export app registration |
| Backup | Azure SQL 7-day point-in-time restore only | None yet. A backup destination is required before the production import |
| Dependabot | Weekly: actions, NuGet, npm, Terraform | Same |
| Local dev | Podman, throwaway SQL Server container, zsh scripts, a guard that refuses non-local databases except on App Service | Same |
| Production data | Real, in use | **Empty.** The one-time import from the retiring source is a deliberate owner step that has not been run |
| App Service features relied on | Built-in auth, managed identity to SQL, `https_only`, TLS floor, deployment via Entra, `WEBSITE_SITE_NAME` as a "this is production" signal (the database guard), always-on off, platform restart and logs | Same |

Other facts that shape the design:

- The `production` (deploy) environment has **no required reviewer** today. The release gate is that only repo admins can create `v*` tags (ruleset), plus the `guard` job and the tag-only deployment rule. Approval gates exist only on infra and migrations.
- Both repos are public, so required reviewers on environments are free. That matches OPTIONS.md.
- Both apps are currently single-container-shaped: one ASP.NET process that serves API and UI. Neither needs a second service.
- Both docs note "no secrets anywhere". That holds for the host too: there is no secret mechanism in v1 (section 3.3).

## 3. Platform architecture

```
 Internet :443 only
      │
      ▼
 ┌─────────────────────────── one Linux VM (Azure, static IP, NSG: 443 only) ──────────────────────┐
 │  edge: TLS + reverse proxy (distro nginx, D16)                                                   │
 │    <label>.example.com  ──unix socket──►  app container (rootless, unix user per namespace)      │
 │    union.example.com   ──loopback────►  deploy-api (unprivileged parser)                        │
 │                                              │ local socket                                       │
 │                                              ▼                                                   │
 │                                         deploy-helper (privileged, fixed verbs only)             │
 │                                              │ creates user, role, units; loads image; migrates   │
 │  postgres (host package, unix socket, peer auth)      healthd (host checks, aggregate status)     │
 │  host managed identity: read on images container; nothing else                                    │
 └──────────────────────────────────────────────────────────────────────────────────────────────────┘
      ▲ blob read (host identity)                   ▲ blob write, prefix-scoped (app's deploy identity)
 Azure storage: images container, one prefix per namespace
```

### 3.1 Host OS and layout

**Decision D1: host OS. Decided: Debian stable plus an idempotent converge script and unattended security updates**, minimal install. Reasons: rootless Podman, a distro Postgres and unattended-upgrades are first-class; Azure's guest agent, run-command and endorsed images exist for x86 and arm64; it is leaner than Ubuntu (no snap or extra cloud tooling); and a 24-hour downtime tolerance makes "rebuild at the next stable release" an acceptable end of life. Rejected: a rolling distro (no security-only channel, no endorsed Azure image, we would publish and maintain the image, the opposite of zero-touch) and an immutable OS (smallest surface, but Podman and a host Postgres fit poorly). Image availability for the chosen size is spike S10.

Illustrative layout (names are placeholders and not part of any contract):

| Path | Owner | Holds |
|---|---|---|
| `/opt/host/` | root, read-only to services | pinned binaries (edge, deploy service), checked against hashes in the converge bundle |
| `/etc/host/` | root | edge config generated by converge, deploy service config, reserved labels |
| `/var/lib/host/state/` | root | the label table (label to object id, first use), deployment records, per-namespace last-good record |
| `/srv/apps/<ns>/` | namespace user | the app's data directory (the only host mount) |
| `/run/apps/<ns>/` | namespace user, group `edge` | the app's HTTP unix socket |
| `/var/lib/postgresql` | postgres | cluster, on the data disk |

The **data disk** is separate from the OS disk: it holds Postgres, `/srv/apps`, the platform state (with the pre-migration dumps) and the origin key. The OS disk is disposable (rebuild from Terraform). This is the whole recovery plan's backbone (section 10).

Converge puts it in use: the disk is mounted at one place and each of those directories is bind-mounted from it over its usual path. It formats only a blank disk and only when told to (`UNION_DATA_INIT=1`), adopts a disk set up earlier without copying over it, and refuses any other disk. Every service that writes there, and every app unit, starts only when its path is a mount point, so a missing disk means services stay down rather than writing to the OS disk. `verify` fails while a present data disk is not in use. The container test covers this with a file-backed disk and a tmpfs in place of the real filesystem; a real block device and a reboot are checked on the host.

### 3.2 Terraform layers and who applies them

Same rule as today: the identity that can change infrastructure never changes who is allowed to.

| Layer | Manages | Applied by | State |
|---|---|---|---|
| `infra/identity/` | The union API app registration (`deploy` app role, single tenant, assignment required), the host's role grants (read on the images container), the sign-in managed identity's federated trust anchors that the platform exposes, owner assignments | The owner, from a laptop | Container `tfstate-identity` |
| `infra/platform/` | State storage account (Entra-only, versioned, locked, one container per layer), the VM, NIC, NSG, static IP, OS and data disks, delete locks, user-assigned managed identity for sign-in, images storage account and container with lifecycle rule, the NSG allow-list of the CDN's published address ranges (D15), alert rules | The owner, from a laptop | Container `tfstate-platform` |
| CI (no layer) | Union's own CI validates (fmt, validate, converge container test, data guard) and builds the converge bundle as a release artifact. It applies no Terraform | n/a | n/a |

Union has **no app layer**: there are no per-app resources on the union side. Apps never touch these states. Apply order on a rebuild: platform, then identity (it looks up the VM's identity), then converge.

**Built (`infra/identity/`, `infra/platform/`; validated offline only, never planned or applied; CI runs `fmt -check`, `init -backend=false` and `validate`).**

- *Identity:* the union API registration (single tenant, v2.0 tokens, identifier URI `api://<codename>`, one app-only `deploy` role with a generated id, service principal with assignment required) the host identity's two read grants (the images container, and the edge container that holds the origin certificate and client CA), and the release publisher (an Entra application named `<codename>-publish`, a federated credential trusting only the repository's `release` environment, and Storage Blob Data Contributor on the edge container alone; no secret, and no deploy role). The grant carries an ABAC condition limiting writes, overwrites and deletes to blobs under `bin/`, so the publisher cannot touch the origin certificate or the client CA (reads and listings are not conditioned). It takes the platform's outputs as variables, and publishes the API's client id, identifier URI, service principal object id and role id for each app's own identity layer.
- *Platform:* resource group, a /24 network and one subnet, the NSG (allow 443 from the CDN's IPv4 ranges, deny everything else inbound, no SSH), a static Standard public IP, the NIC, the Arm Debian VM (system-assigned identity, no password, an SSH key only because the platform requires one, managed boot diagnostics for the serial console), a separate OS disk and data disk (data disk has `prevent_destroy`), an Entra-only storage account (no account keys, no public blobs, versioning, `prevent_destroy`) with containers `images`, `edge` and one state container per layer, a lifecycle rule expiring old image archives, the custom `<codename>-image-writer` role (blob write and add only: no delete, no read, no listing; assignable on the storage account),  and `CanNotDelete` locks on the VM, the data disk and the storage account. Outputs: the host principal id, the container ids, the images and edge URLs and the static address.
- *Choices (the owner confirmed 1 to 4; 5 is open):* (1) the VM uses its system-assigned identity for the host grants; no user-assigned sign-in identity is created, since D6 chose a public client. (2) The state account lives in the platform layer as designed, so the first platform apply uses local state and then migrates (`init -migrate-state`); the identity layer's state container is created by it. (3) Only IPv4 CDN ranges are allowed in (the VM has no IPv6 address). (4) A converge identity for run-command (D2a) is not created here; it needs its own review. (5) `Standard_B2pls_v2` (2 vCPU, 4 GiB) and the Debian 13 arm64 image are defaults to re-check in the region (S10); the 1 GiB `Standard_B2pts_v2` and the 8 GiB `Standard_B2ps_v2` are the neighbours.
- *Not done:* a plan against a real subscription, alert rules (D9), and the path-conditioned blob grant each app makes for its own prefix (S4, an app-side piece).

**Decision D2: who runs converge on the host.** Converge changes root-owned state, so whoever can trigger it is root on the host. Options:
- (a) A release workflow in union runs converge through Azure's run-command, as a dedicated CI identity (custom role on the one VM, run-command only), in a GitHub environment with the owner as required reviewer and the `v*`-tag-on-master guard. Matches "GitHub CI drives it" and the existing single-VM pattern. That identity is root on the host, gated by a human approval.
- (b) The owner runs converge from a laptop (`az vm run-command` with the owner's own login). No CI identity holds root.
- (c) The host pulls its own converge bundle from a blob on a timer. Removes the root-capable CI identity but needs a signature or hash scheme for the bundle (a custom trust scheme, which the rules forbid unless it is Entra-gated blob write rights held only by the owner).

**Decided: (a)** (the owner's principle: union provides infrastructure and an interface, and does not care what runs on it), with the environment reviewer, because it is the constraint's own shape and the run-command bundle limit (256 KB) is met by shipping only scripts and a hash-pinned download of the binaries. (b) is the safe fallback. Either way, the app deploy path never uses run-command (that is what the deploy service replaces).

### 3.3 Namespace, label and the app contract

- **Namespace** = the caller's Entra object id (the deploy identity's service principal `oid`). Immutable, unique, unforgeable (it comes from the validated token).
- **Label** = the hostname label (`<label>.example.com`) and the unix user name. The app asks for it in its image descriptor; the first deploy claims it (trust on first use) and binds it to the namespace in private host state. A later request with the same label from another namespace is refused. Reserved labels (`deploy`, `www`, `health`, anything the converge lists) cannot be claimed. Releasing a label is a manual host step. Label grammar: `^[a-z][a-z0-9-]{1,23}$`. Also reserved: `public`, `template0`, `template1`, `postgres` (names a Postgres database or schema already has).
- **A namespace is bound to its identity, deliberately.** The label, the data and the unix user belong to the object id. Recreating the deploy identity (a new object id) therefore gives a stranger to the host: its first deploy asks for the same label and is refused (`label bound to another namespace`), and the old data stays with the old id. This is the property that stops a recreated or squatted identity from taking over someone else's data, so it is kept. An app avoids the situation with `prevent_destroy` on its deploy identity. When it has happened anyway, the owner rebinds by hand (`docs/RUNBOOK.md`, "Rebinding a label")
- **Descriptor**: small, declarative, carried as OCI image labels so the image is the only input. Strictly validated, never interpreted as code. Proposed v1 keys (generic names, final names to settle in the build):

| Key | Meaning | Validation |
|---|---|---|
| label | Requested hostname label | grammar above, not reserved |
| port-kind | `unix` (the contract: the app serves HTTP on the socket path in `$APP_SOCKET`) | fixed |
| health-path | Path answering 200 when healthy, no sign-in | `^/[A-Za-z0-9._~/-]{0,64}$` |
| memory | Requested memory limit | integer MiB, clamped to a platform maximum |
| database | `postgres` or `none` | enum |
| migrate | The executable in the image that applies migrations and exits, with optional arguments: an absolute path, or a JSON array `["/path","arg",...]` | path as before; at most 8 arguments, each 1 to 128 of `A-Za-z0-9._/=:,@+-` (no space, quote or `$`); never a shell, each element is one argument |
| public-paths | Paths served without sign-in (icons, manifest) | list of simple paths; **see risk R5**. Validated and recorded, but **not consumed by the deploy service or the edge today**: union has no sign-in layer of its own (S5 is the app's own sign-in), so the value only has meaning once a layer that enforces it exists. An app must not rely on it |

Anything the app wants that is not in the contract is not available in v1.

- **Config at deploy time.** Non-secret values (tenant id, client ids, owner object id) come from the app's CI job (masked GitHub environment secrets) in the deploy request as an `env` map with an allow-listed key pattern (`APP_*`, `ASPNETCORE_*`, `DOTNET_*`; mixed case allowed after the prefix, since some runtime settings are spelled that way, for example `DOTNET_gcConcurrent`). The platform sets `APP_SOCKET`, `APP_DATA` and `APP_PUBLIC_URL` (`https://<label>.<domain>`, so the public URL never needs to be a tenant secret); these and the other variables that steer the platform are reserved in any spelling. The host stores the last-good set per namespace for rollback and restart. No secret is part of the contract.

## 4. The edge: DNS, TLS and routing

- **DNS.** One wildcard record to the VM's static IP, plus the apex if needed. A new app needs no DNS change.
- **Routing.** Host header to a unix socket in the namespace's run directory. The edge config is **generated by the deploy helper from the label table**, never from caller text: one server block per bound label in `/etc/union/edge.d`, validated with the proxy's own test (`nginx -t`) before reload. Unknown host: connection closed. Request body and header limits, HSTS and security headers that must hold for every app (`X-Content-Type-Options`, `frame-ancestors none`) are set at the edge as defaults; apps still set their own CSP.
- **Local reachability.** Apps listen on a unix socket, not on loopback TCP, so no other namespace can reach an app and bypass its in-app sign-in. Spike S3 covers socket permissions; the fallback is loopback TCP with an nftables rule that lets only the edge user connect.

**Decision D4: certificates. Superseded by D15.** Per-host certificates (TLS-ALPN-01) would publish every app's hostname in public certificate transparency logs, which PROBLEM.md forbids. D15 avoids that without a public wildcard certificate.

**Decision D16: the edge proxy. Decided: (a), nginx from the distro.** With D15 the proxy no longer issues certificates, so the reason to prefer Caddy is gone. Options: (a) **nginx from the distro**: security fixes arrive through the unattended updates with no pin to maintain, mutual TLS and per-host server blocks are plain configuration, and `nginx -t` validates before reload; the version is older than upstream's. (b) Caddy from the distro: same update path, an older Caddy than upstream, and less to configure by hand but a smaller track record in this role. (c) An upstream binary pinned by hash (Caddy or nginx): newest features, but we own the pin-check and update chain, which is the opposite of zero-touch. **Chosen: (a).** The converge skeleton and its container test already implement (a); switching proxies later changes only the generated config and its tests.

**Decision D15: proxied edge with an origin certificate. Decided.** Options considered: (a) per-host public certificates (rejected, leaks labels); (b) a wildcard public certificate by DNS-01 (works, but adds an ACME client, a DNS role for the host identity and a DNS zone); (c) a CDN tunnel (a stored secret, an extra daemon, more lock-in); (d) a proxying CDN in front, with a certificate the CDN trusts for the origin only. **Chosen: (d)**:

- **DNS** is at the CDN, proxied: one wildcard record to the VM's static IP (and the apex if needed). A new app needs no DNS change. The public certificate the browser sees is the CDN's universal wildcard (names only `*.example.com`); advanced per-hostname certificates are not used because they are logged. The origin IP is not advertised.
- **Origin certificate.** The CDN's origin CA certificate for the wildcard name, validated by the CDN in its strictest mode (full, strict). Converge generates the private key and a CSR on the host if absent (the key never leaves the host, mode 0600, on the data disk). The owner signs the CSR once at the CDN and puts the signed certificate (public, but it names the domain, so never in the repo) in the platform storage as a blob the host reads with its identity. Converge installs it when it is present and valid, and `verify` reports its days left. A lost data disk means one re-sign.
- **Authenticated Origin Pulls with a per-zone client certificate**, not the shared one. The shared certificate is common to every customer of the CDN, so it proves only "came through the CDN", not "came through this zone". The per-zone certificate is set once by the owner through the CDN's API from a laptop. The edge requires it on every connection and closes the connection otherwise.
- **NSG allow-list** of the CDN's published ranges, generated by the platform layer, as a second layer. A range added upstream before the next platform apply fails some visitors until then; mTLS is the strong layer, the allow-list is belt and braces.
- **No tunnel, no Access product.** The edge trusts the client address and forwarded scheme only from connections that passed mTLS. Cache rules, rewriting features and any "cache everything" rule stay off; authenticated responses send `Cache-Control: private`.
- **The CDN sees all traffic in plaintext**, including session cookies and deploy tokens. Accepted by the owner (the CDN is trusted), recorded as R16. Deploy tokens are short-lived, have this API as audience and only deploy into the caller's own namespace.
- **The owner supplies the domain.** The Azure-provided `cloudapp` name gives one host per IP and no subdomains, and path routing on one host would put all apps in one browser origin, which is rejected. The domain stays out of tracked files.
- **Effects.** No ACME client, no DNS role for the host identity, no DNS zone in the platform layer. Abuse and DDoS limits move to the CDN. Converge gains key and CSR generation, certificate loading from a blob, the client CA for the edge, and a days-left check. The container test proves the mTLS and certificate-loading path with a throwaway CA standing in for the CDN.

## 5. Runtime

### 5.1 Rootless, per namespace

For each namespace the helper creates a unix user (name = label, no login shell, lingering enabled) and runs the container as that user with Podman (Quadlet-style user units, generated by the helper from a **fixed template**; only validated descriptor values are substituted). Hardening, all non-negotiable defaults:

- read-only root filesystem; one writable bind mount (`/srv/apps/<ns>`) and the socket directory;
- `--cap-drop=all`, `no-new-privileges`, default seccomp, no `--privileged`, no device or host-namespace sharing;
- memory and PID limits (platform maximum, descriptor may lower), CPU weight;
- `--userns=keep-id` so the in-container user equals the unix user (needed for peer authentication to Postgres, section 6);
- image storage per user, so a hostile image can only fill its own user's storage (disk quota or a per-user storage cap, spike S6).

### 5.2 Network

- Outbound is allowed (apps must reach the identity provider). Enforced with host nftables rules keyed on the namespace uid: **deny** the instance metadata address, link-local, RFC 1918 and the host loopback, except the one loopback service in 5.3. The metadata address is additionally denied to every uid except root, so the platform's own unprivileged services cannot ask for the host identity's tokens either. The Azure platform address that serves DNS, the guest agent and extension and run-command settings is reachable from apps for DNS (port 53) only. The rules bind the rootless network helper's traffic (spike S2, run on the host); the container test proves them for plain uid traffic. The firewall also accepts DHCP replies (default-drop input would otherwise break lease renewal; confirm on the first real VM). There is no per-source rate limit in the host firewall: behind a proxying CDN every request comes from its addresses, so abuse limits belong to the CDN and the deploy service.
- No inbound except through the edge socket.

### 5.3 Metadata service and the sign-in credential

In-app sign-in without a client secret needs a federated credential, whose assertion is a token from a managed identity. On App Service that is invisible. On a shared VM, any container that can reach the metadata address can ask for that identity's tokens, for any resource. Two things follow.

**Decision D6: how an app gets its sign-in assertion.** Options:
- (a) Allow the metadata address to every app. Simple, but any compromised app can mint tokens as the host identity (read on every app's image blobs, and the sign-in identity trusted by every app's sign-in registration).
- (b) Block the metadata address for apps; the host runs a tiny local broker per namespace (a unix socket mounted into the container) that returns **only** assertions for the token-exchange audience, never other audiences. Entra-native (it only relays what the managed identity endpoint issues), and it removes the host identity's storage and DNS rights from reach. It does not stop app A from using the same assertion with app B's client id, but redeeming a code still needs the owner's browser round trip, so the practical impact is low (R4).
- (c) No credential: a public-client authorization-code-with-PKCE registration and no assertion at all. Removes the shared identity completely. Unverified whether Entra accepts a server-side session app in that registration type and what token lifetimes result; needs a spike (S5).

**Decided (owner): (c), no credential at all (S5 shows it works in principle)**, because it removes both the shared identity and any password. The rest of S5 (refresh-token lifetime, refusal of an unassigned user, the tenant claim) is still to be checked; **(b) is the fallback** if (c) fails for a server-side session app. In any case the host identity holds only: read on the images container, and nothing else.

### 5.3a Hardening summary

Apps share one host, so the host is the boundary. In one place: no inbound SSH; only 443 open; no password login anywhere; read-only root filesystems for containers and services; no capabilities, no-new-privileges, seccomp, per-user cgroup limits; the metadata address and other local ranges denied to apps; Postgres reachable only over a unix socket with peer authentication; one unix user, one Postgres role and one socket directory per namespace; the deploy path checks a token, then a hash, and never runs caller text; every pinned binary verified by hash; kernel and package security updates unattended with a controlled reboot; a minimal installed package set; `systemd-analyze security` scores tracked in the container test. Residual risk is a kernel or container-runtime escape, which rootless containers narrow but do not remove.

### 5.4 Resource governance

Platform-wide caps are flags of the helper (`union-deploy-helper`, set by converge). Defaults, sized for a 4 GB host with a data disk of tens of GB (section 8): **16 namespaces** (about eight more than the two apps and headroom, and fewer than the sub-id and uid ranges allow), **3 GiB of image store** per namespace (counted before the incoming archive loads; the store is uncompressed layers, and current plus previous plus the incoming one must fit; a file with several hard links counts once, in the store and in the data directory, as it does on the disk) and **5 GiB of data directory** per namespace (measured at deploy time). Memory per app is the descriptor's own value clamped to its class's maximum: `-max-memory-mib` (512 by default) for `web`, `-max-batch-memory-mib` (1024) for `batch`.

**Classes** ([WORKERS.md](WORKERS.md)). An image may ask for `union.class=batch`; the default is `web`. For a batch app the helper, as root, sets limits on its user slice (CPU weight 50, at most one CPU), puts its uid in the firewall's `batch_uids` set, raises the unit's open-file limit and the container's OOM score. The set member is a file under `/etc/union/nft.d` that the rules include, so it survives a firewall reload and a reboot. Converge's rules cap the connections each app uid has open at once (256, or 2000 for a batch uid) and reserve 256 MiB for Postgres (`MemoryLow` on its service and the slices above it). `union.stop-timeout` (default 30 s, at most 90) is the unit's stop timeout. Any app may ask for `batch`, and nothing yet refuses a deployment whose memory limits add up to more than the host has.

**Disk limits.** The data disk carries ext4 project quotas, so a directory's limit holds at all times and counts every file under it, whoever wrote it; a process in a container cannot move a file out of its project. Each app's `/data` is held to the data cap. An image may ask for `union.scratch=<GiB>` (at most `-max-scratch-gib`, 40): a directory under `/srv/scratch`, on the data disk, never backed up, removed when a version stops asking. The helper refuses a deployment that would take the scratch space of all apps past `-scratch-total-gib` (45), which leaves the rest of the disk to Postgres, dumps and host state. A new data disk is formatted with quotas; one set up without them is converted once, on request, with services stopped (`RUNBOOK.md`, section 4).

**Azure access** ([WORKERS.md](WORKERS.md)). An image may ask for `union.azure=true`: the app then gets a short-lived signed assertion in a file, which it exchanges with Entra for a token in its own identity, with no secret anywhere. The helper lists each such app (label and namespace, rebuilt from the records at start, never trusted from before) in a root-owned file for the signer, a separate unit with its own system user (`union-fed`), no network and the one signing key (RSA, made on the host, on the data disk, never backed up). The host gives the app a directory owned by the signer with the app's group (mode 2750, recreated at boot by tmpfiles.d) and mounts it read-only at `/run/azure`; the signer writes an RS256 assertion there whose subject is `union:` plus the deploying identity's object id, valid an hour and replaced every twenty minutes. A version that drops the label loses the directory at once; one that fails to start leaves the list as it was. The owner publishes the public key by hand, outside the platform's storage account (RUNBOOK section 14). Converge turns all of it on only when given an issuer URL and the signer's sha256, so a host without them runs as before and refuses an app that asks.

Enforcement: a deployment that would exceed a cap is refused before anything is loaded, started or changed, and the running version is untouched (the job fails with a generic reason; the helper's log names the cap). Before each load, and again after a healthy switch, the helper removes every image in that namespace's store except the current and the previous (an image a container uses is never forced out; failure to prune only leaves it for the next deployment). The caps are checked at deploy time only: an app that fills its data directory between deployments is bounded by the disk, not by the cap, until quota enforcement exists (S6).

### 5.5 Restart and boot

Units restart on failure; the user instances linger across boot; the helper writes an ordered startup (Postgres before apps). After a reboot, apps return without the deploy service being involved. Health checks (section 9) confirm.

## 6. Postgres

- A host package (distro-pinned major, security updates by the unattended mechanism), listening **only on a unix socket**, TLS not needed. TCP off.
- **Names stay private between apps.** The socket is connectable by every app user, so converge revokes public SELECT on the role and database catalogs in `template1` and `postgres` (new databases copy `template1`) and public CONNECT on both maintenance databases; the helper revokes CONNECT from PUBLIC on each app database. An app role can neither list other apps' labels nor connect to another database. The test proves this. Tools that list databases (`\l`) fail for app roles by design.
- **One role and one database per namespace**, role name = unix user name. `pg_hba`: a single generic rule, `local all all peer`, so no per-app `pg_hba` line exists. The role is created by the helper at first deploy (`CREATE ROLE ... LOGIN`, `CREATE DATABASE ... OWNER`, `REVOKE CONNECT ... FROM PUBLIC`), derived from the namespace, recorded nowhere in union.
- The unix socket directory is bind-mounted into the container. With `--userns=keep-id` the connecting uid is the namespace user, so peer authentication works with the OS user name as the credential. **No password exists.** Spike S1 proves this from a rootless container (the credential check Postgres sees is the kernel's peer uid).
- This is not an invented scheme: the kernel's peer credential is the credential, issued by the host OS the way every other local identity is. Entra-based database login for the host-local Postgres is not available. This is the one place auth is not Entra (R3). OPTIONS.md left this open; peer authentication is the least-new-mechanism answer. The Entra-native alternative is a managed Azure Postgres, which brings back a per-app cost floor and is outside v1.
- **Roles are not split** into a runtime role and a migration role (today runtime cannot alter the schema). Both run as the namespace user, so the database owner is the runtime user. Accepted loss of one layer of defence for single-user apps; noted in R6.
- **Local development** is unchanged in shape: a throwaway Postgres container in Podman, same scripts renamed, the database guard from section 13.1 updated.

## 7. The deploy service

### 7.1 Contract

One host name (`union.example.com`), one prefix `/v1`. Everything denied by default.

| Verb | Request | Effect |
|---|---|---|
| `POST /v1/deployments` | `{ blob, sha256, env? }` (JSON, small body cap) | Validates, queues a deployment for the caller's namespace. Returns an id (202) |
| `GET /v1/deployments/{id}` | | State: `queued, loading, migrating, starting, healthy, failed, rolled-back`, a short generic reason. Only the namespace that owns it can read it |
| `POST /v1/rollback` | none | Swaps the namespace's current and previous versions: starts the previous good image (still on the host), restores its env. It takes no id and works after a service restart: the target comes from the namespace's own record, never from the request. Does not undo migrations. Returns a job id (202) |
| `GET /v1/status` | | `{"contract":1,"current":{"sha256":...},"previous":{"sha256":...},"running":bool}`: the contract version (it changes only on an incompatible change) and the archive hashes of the versions the namespace runs, so a pipeline can prove that what runs is what it built and can choose a rollback. A version is absent when unknown |
| `GET /v1/deployments/{id}/log` | | Plain text: the last lines the migration and the start printed (and, when the new version failed to start, the app's own journal tail), printable ASCII only, at most 16 KiB. Only the owning namespace reads it; the platform's own error text and host details are never in it. It carries whatever the app prints, so an app must not print secrets |
| `GET /healthz` | | Public: `200` or `503`, empty body, no tenant data |

There is no request to restore a database: a bad migration is undone by the owner from the pre-migration dump (section 7.5), never over the internet. Unknown fields are refused.

The caller never supplies a namespace, a command, a path outside its own blob prefix, a user name or a port. `blob` must start with `<oid>/` where `oid` is the token's object id, and `sha256` is a 64-hex string.

### 7.2 Token checks

A vetted JWT library validates, with Entra's keys fetched from the tenant's key endpoint and cached with a bounded refresh:
signature and algorithm allow-list (RS256 only); exact tenant issuer; audience equals the union API's own id (both URI and GUID forms accepted); not expired or before-valid with a small skew; `roles` contains `deploy`; the token is app-only (no `scp`, and `idtyp`, if present, is `app`; `idtyp` is an optional claim in Entra, so the API registration asks for it, but a token without it is accepted because the `deploy` role can only be assigned to application identities); `oid` is a well-formed GUID. The API registration is single-tenant and **assignment required**, so Entra refuses to even issue a token to an identity that has not been granted the role. Auth failures reveal nothing about why.

### 7.3 Privilege separation

- `deploy-api` runs as an unprivileged user in a hardened systemd unit (no capabilities, read-only filesystem, private tmp, seccomp, memory cap). It parses the request, validates the token, applies rate limits, writes a job record, and talks to the helper over a root-owned unix socket whose peer credentials restrict who can connect.
- `deploy-helper` is the only privileged part. It accepts only `(namespace, label, blob, sha256, env, verb)` that already passed the strict patterns, and **never** runs caller text through a shell. It does the work in steps, each as the namespace user where possible: download the blob with the host identity (no shell, direct HTTP), check sha256 **before** loading, `podman load` as the namespace user (so a hostile archive can only harm its own namespace), read the descriptor, create user and Postgres role and database if absent, back up the database before migrating (section 7.5), run the migrate path, restart the namespace's unit on the new image, probe health, write the edge block. On failure it restores the previous image. The unit is restarted in place (there is one unit and one socket per namespace), so a deployment costs a short outage while the app restarts; there is no overlap of old and new. Zero-downtime switching is not provided.
- One deployment at a time per namespace, a global concurrency cap, connection and request limits at the CDN, and per-caller limits after the token check. The NSG allows only the CDN's ranges and the edge requires its client certificate, so there is no direct path to the parser. Allow-listing runner addresses is not practical (they change).

### 7.4 Audit

Every event is one journal line written by `internal/audit`, with the same keys in the same order: `audit=1 event=<event> ns=<object id> job=<id> step=<step> sha256=<archive hash> outcome=<ok|failed|refused|rolled-back>`, then an optional `reason` and an operator-only `detail` (truncated, last, never parsed). A missing value is `-`. Values that fail their pattern are written as `-`, so a caller cannot forge a key or a line, and no field can carry a token or an environment value. Events: `auth-refused`, `rate-limited`, `bad-request`, `accepted`, `rollback-accepted`, `step` (validate, download, scan, bind, user, database, limits, load, dump, migrate, switch, restore, stop, record, prune), `job`, `connection-refused`, `panic` and `reconcile` (per step, after a rebuild). `healthd` counts failed and refused lines in the last quarter hour; ten or more is the failure-burst signal (section 9). Alerts on it are deferred (D9).

### 7.5 Pre-migration safety dump and offsite backup

Before running a migration the helper writes a `pg_dump` of that namespace's database to the data disk (keep the newest few per namespace). It runs as the superuser with `--no-acl`, because `pg_dump` reads `pg_roles` and `pg_database`, which are closed to app roles so that tenants cannot list each other (section 6): a dump as the app's own role fails (checked against Postgres 17). The cost is that a superuser reads an app-owned database; it relies on the distro's patched `pg_dump` (unattended updates). This is the rollback point for a bad migration. It is not a backup: same disk, same host.

**Offsite backup (optional; on when converge is given a backups URL).** A daily timer runs `union-deploy-helper backup`: for every namespace that has a database, the same dump, uploaded to a `backups` container as `<label>/<timestamp>.dump` with its sha256 recorded as blob metadata. The host identity has the write-only role there (no delete; the role does allow an overwrite, which the upload itself refuses with `If-None-Match: *` and versioning keeps recoverable) plus read, which a restore needs; the host already holds every database in the clear, so reading its own backups adds no exposure. The container is versioned, a lifecycle rule moves backups to the cold tier and expires them (90 days by default, the cold tier's minimum billing period), and the account's soft delete and delete lock stay. `union-deploy-helper restore <label> <label>/<timestamp>.dump` (root, by the owner through run-command) fetches a backup, checks the recorded hash, and restores it into the label's database as that role (so replayed SQL never runs as the superuser) in one transaction with `--clean --if-exists --no-owner`: a failure leaves the database as it was. It does not stop the app; redeploy afterwards so the app starts from the restored state. The procedure is in `docs/RUNBOOK.md`.

**Decision D8: implementation language and attack surface of the deploy service.** The service is internet-facing and root-adjacent. Options: (a) Go: one static binary, small dependency set, mature JWT and key-set libraries; (b) .NET: the owner's usual stack, larger runtime; (c) Python: matches other tooling, bigger surface. **Decided: (a) Go** (cross-compiles to arm64 with no change), under 1,500 lines in two small binaries (parser and helper), hash-pinned in converge, tested with a fuzz and a token-forgery suite in CI. The stricter alternative from OPTIONS.md (the host polls a queue, no inbound deploy surface) stays as the fallback if the exposure is judged too large. It costs a queue, a trigger path and a result path.

## 8. Sizing

Budget test from OPTIONS.md: three small database plus app-plan pairs buy one general-purpose 2 vCPU burstable VM with 4 GB RAM and room to spare. Measurements are placeholders to confirm in spike S7.

| Consumer | Memory (est.) | Notes |
|---|---|---|
| OS, journal, agent | 400 to 500 MiB | Includes the Azure guest agent |
| Postgres | 300 to 500 MiB | `shared_buffers` small; data is tiny |
| Edge proxy | 50 to 100 MiB | |
| Deploy service (parser, helper) | under 100 MiB | Idle most of the day |
| Each ASP.NET app | 120 to 200 MiB idle, cap 256 MiB | Workstation GC, no server GC, `DOTNET_gcConcurrent` off, tiered compilation default |
| Headroom for a deploy | 300 MiB | Image load and decompress |

With the two apps, about 2.0 to 2.4 GiB is used, leaving room for roughly eight more apps of this shape before the next size. Burstable CPU credits are not a concern for single-user traffic; builds never run on the host. Add a small swap or zram as a safety net. **Plan: a 4 GB class VM in the chosen region, data disk sized in tens of GB, re-measure at app four.** **Architecture: arm64 is preferred** (owner), because Azure's Arm sizes are generally cheaper per vCPU and GB; re-verify price and burstable availability in the region before choosing (spike S10). Everything on the host (Debian, Postgres, Podman, Go binaries, .NET) runs natively on arm64. An 8 GB VM is the next step, slightly above the budget in OPTIONS.md.

## 9. Observability, alerts, patching

### 9.1 Health

- **External probe:** an availability test from outside the VM against `https://union.example.com/healthz` (no tenant names; a generic host health). It alerts on failure or on a certificate nearing expiry.
- **Host aggregate (`healthd`, a timer):** disk (data and OS) free space, memory pressure, failed units, Postgres up and certificate days left (these are fatal), and, as signals that never make `/healthz` fail: a pending `reboot-required` older than 72 hours, the last converge verification (`/var/lib/union/converge-verify`, written by converge's verify step; stale after 45 days or last failed) and the failure burst (ten failed or refused audit events in fifteen minutes). Each unhealthy app is a signal too, and so is a namespace whose image store is at 80% of its cap or more, so that a cap shows up before it refuses a deployment. It sets `/healthz` to `200` only if the host as a whole is healthy (apps unhealthy only degrades, never reveals names publicly).
- **Per-app health:** the helper's post-deploy check and a periodic `healthd` probe call each app's descriptor health path over its socket (never through Entra). Per-app detail goes to the journal, not to the public endpoint.

### 9.2 Logs and alerts

**Decision D9: log and alert pipeline.** Options: (a) Azure Monitor agent shipping journal and metrics to a workspace; alert rules and an action group (email) in the platform layer; (b) a lighter path: host-only journald plus the external probe, with the host sending a heartbeat to a dead-man's switch; (c) both. **Decided: alerts are disabled for now.** No alert rules or action group in v1. `healthd`, the external probe target and the journal still exist so alerts can be added later without changing the host; any monitoring agent is deferred with them.

### 9.3 Patching and reboot

Security updates apply nightly through the distro's unattended mechanism and on every converge. **Decision D5: reboot policy.** Options: (a) never reboot automatically; `verify` and an alert say "reboot due" (owner reboots); (b) reboot automatically in a fixed night window only when the distro says a reboot is required. **Decided: (b)**, since downtime under 24 hours is acceptable and zero-touch is a hard condition. Order is Postgres, then apps (user units linger); the external probe and `healthd` confirm recovery, and a failed boot alerts. Pinned binaries (edge, deploy service, Postgres major) change only through a converge release; a scheduled pin-check job in union opens a PR when upstream moves.

### 9.4 Container image updates for apps

Dependabot in each app repo already opens weekly PRs; a base-image bump flows through the normal release. Nothing on the host updates an app by itself.

## 10. Snapshots and recovery

Backups are deferred; this is the floor until then.

- **Offsite database backup (section 7.5) when enabled; no disk snapshots in v1.** With the backups URL configured, every database is copied off the host daily. Without it, the data disk is the only copy of the databases and the helper's state. Disk snapshots (an Azure scheduled restore point) stay deferred. A backup of the helper's own state is not needed: it is rebuilt by reconcile from the label table on the data disk.
- **Pre-migration dumps** (section 7.5).
- **Recovery plan (single VM lost):** apply platform; attach the data disk; apply identity; run converge; at start the helper reads `/var/lib/host/state` on the data disk and reconciles every bound label (see "Reconcile" in section 15): users with their old uids and sub-ids, the database role, images fetched again from storage and verified, units, environment files and edge blocks; apps start from the last-good record. Home directories (and so the image stores) are on the OS disk by design: images are disposable, the archives in storage are their source. No union-side list is consulted because none exists. Target: well under the 24-hour tolerance.
- **Recovery plan (data disk lost):** converge and a deployment of each app recreate the host, the role and an empty database; then `restore` (section 7.5) loads the newest backup. Up to a day of data is lost between backups; an app that cannot accept that exports on its own. Without the backups container configured, the apps' own exports are the only path, so enable it before production data of consequence lives only here.
- **Break-glass:** the serial console and Azure run-command as the owner. No inbound SSH.

## 11. Constraint check: where this strains PROBLEM.md

| # | Risk | Constraint | Severity | Mitigation / owner decision |
|---|---|---|---|---|
| R1 | Per-host public certificates would publish every app's label in certificate transparency logs | Tenant names must not leak to public access | Mitigated | D15: the browser sees the CDN's wildcard certificate; the origin certificate is not publicly logged |
| R2 | Deploy service is internet-facing and root-adjacent; a bug is host compromise | Security parity | High | Strict token checks, privilege separation, tiny implementation, fuzzing, rate limits, D8 fallback (queue) |
| R3 | Postgres peer authentication is a host-OS credential, not Entra | "Never invent an auth scheme", Entra everywhere | Medium | It is the kernel's peer identity, no new scheme, no password. Alternative is a managed Entra-auth Postgres, out of v1 cost. Accepted by the owner (D7) |
| R4 | All sign-in registrations trust one shared managed identity (one user-assigned identity on the VM) | Isolation between apps | Medium | D6(b): per-namespace broker, assertion-only, plus a registration per app with assignment required. D6(c) removes it |
| R5 | `public-paths` lets an app open paths without sign-in; a mistake exposes data | Only the owner can reach apps | Medium | Descriptor accepts only static icon and manifest patterns by default; broader values need an owner-reviewed deploy |
| R6 | Runtime role equals database owner (today runtime cannot alter schema) | Security parity | Low | Single-user, same-container compromise already reads the data. Accept and note |
| R7 | Any holder of `deploy` can deploy only into their own namespace, but the role grant is the whole trust; Entra's `appRoleAssignedTo` is the only registry | Self-onboarding | Low | By design: the registry is Entra, owner-applied. Document how to list it |
| R18 | A rebuild fetches each app's current and previous archive again from storage; the storage lifecycle rule deletes archives older than the retention period, so an app not deployed for longer than that cannot be brought back by reconcile (it stays down, reported in the helper's log, until its next deploy) | Recovery within the 24-hour tolerance | Medium | The retention period must exceed the longest expected gap between deployments of any app; the lifecycle rule is the owner's setting (`image_retention_days`). **Accepted (owner):** the retention period is the limit; an app left undeployed for longer is redeployed by hand after a rebuild |
| R19 | The signing key is on the host: root, or a kernel flaw reached from a taken-over app, can mint assertions for every opted-in app until the key is replaced | An app's own Azure identity without a stored secret | Medium | A separate unprivileged signer with no network and no socket, key mode 400 and never backed up, subjects from the host's records and never from a request, roles limited per app, a one-step replacement; the public key is published where the host cannot write. The residual risk is the shared kernel, and the roles are the real limit (WORKERS.md) |
| R8 | A hostile or buggy image can exhaust host disk, memory or CPU | Zero-touch, parity | Medium | Per-user store and data caps checked at deploy, a namespace cap, old images pruned, memory and PID limits, descriptor clamped, alert on disk (deferred, D9). Not yet: a hard filesystem quota between deployments (S6) |
| R9 | The converge identity (D2(a)) is root on the host | Security parity | Medium | Required-reviewer environment, tag-on-master guard, custom role on one VM only, or fall back to D2(b) |
| R10 | No required reviewer on today's `production` environment: the tag ruleset is the gate | Human approval of schema and infra changes | Medium | Add a required reviewer on each app's `production` environment (free, repos are public) so approval gates the migration and the deploy together |
| R11 | Backup deferred; data lives on one disk | Not a constraint, but a standing risk | Medium | Section 10; backup before real data of consequence is only here |
| R12 | A wildcard DNS record makes every label resolve; scanning reveals which respond | Tenant privacy | Low | Unknown hosts get a closed connection; the origin is reachable only through the CDN (mTLS, NSG); apps authenticate in-app |
| R13 | Installed phone PWA is bound to its origin. A new host name means a reinstall and an empty local replica | Tasks cutover | Medium | Sync to completion first (tasks keeps pending changes only locally); cut over after a confirmed full sync |

| R14 | One kernel, one Postgres, one host for every app: a kernel or container-runtime escape, or host root, exposes all apps' data | Isolation between apps | Medium | Accepted: the residual risk of a shared personally owned VM. Narrowed by rootless containers, no capabilities, seccomp, per-uid egress rules, peer-authenticated per-app roles, a minimal package set and unattended patching. A compromised internet-facing app is the realistic entry point |
| R15 | The owner's source-hosting and cloud accounts are the root of trust: whoever controls them controls tags, approvals, the converge identity and the Azure resources | Security parity | Accepted | Out of scope by the owner: their compromise is a far larger problem than this host. Mitigation is account hygiene (strong second factor, few admin sessions), not host design |
| R16 | The CDN terminates TLS and sees all traffic, including session cookies and deploy tokens; its account is a root of trust for traffic | Privacy, Entra everywhere | Accepted | Owner trusts the CDN (D15). No Access product, no tunnel, no caching of authenticated responses, short-lived deploy tokens scoped to one namespace |
| R17 | The CDN's origin client certificate, if the shared one were used, is common to all its customers | Only the owner can reach apps | Mitigated | D15 uses a per-zone client certificate, set once by the owner through the CDN's API |

Accepted by the owner, so recorded and not mitigated further: R2, R9, R11 (backup comes before data of consequence), R14 and R15. The converge bundle's checksum guards corruption and a swapped payload only; its authenticity is the approval-gated path that delivers it.

Nothing here breaks self-onboarding, but R1 and R7 are where it could if handled carelessly: a per-app certificate or an allow-list file in union would be a registry.

## 12. Decisions for the owner

| # | Decision | Status |
|---|---|---|
| D1 | Host OS | **Decided:** Debian stable plus converge |
| D2 | Who triggers converge | **Decided:** CI run-command in an approval-gated environment |
| D3 | Snapshots in v1 | **Decided (owner):** no; no snapshot policy or vault in v1, backup stays deferred |
| D4 | TLS | **Superseded by D15** |
| D16 | Edge proxy | **Decided:** nginx from the distro; implemented in converge |
| D17 | Azure access for apps | **Decided (owner):** host-vouched workload federation through a separate signer (RS256, one-hour assertions), the public key published by hand outside the platform's account; no paid location restriction for now |
| D15 | Edge and TLS | **Decided:** proxied DNS, origin CA certificate from a host-made CSR (signed once by the owner), per-zone authenticated origin pulls, NSG allow-list of the CDN's ranges, no tunnel, owner supplies the domain |
| D5 | Reboot policy | **Decided:** automatic, night window, only when required |
| D6 | Sign-in assertion on a shared VM | **Decided: (c)** PKCE public client, no credential and no shared sign-in identity; fallback (b) block metadata plus per-namespace broker, only if the remaining S5 checks fail |
| D7 | Database auth | **Decided:** peer authentication over a unix socket, no password |
| D8 | Deploy service | **Decided:** Go, two small binaries; arm64 supported; queue fallback kept |
| D9 | Alerts | **Decided:** disabled for now; health plumbing stays |
| D10 | Approval gate in each app | **Decided:** one required-reviewer `production` environment |
| D11 | Rollback | **Decided:** both fast host rollback and rebuild from a tag |
| D12 | App sign-in implementation | **Decided:** in-app OIDC; credential per D6 |
| D14 | Architecture | **Owner direction:** arm64, subject to S10 |

## 13. Per-app design

### 13.1 Common to both apps

- **Image.** A multi-stage `Containerfile`: a Node stage builds the UI, a .NET SDK stage publishes the API, the final stage is the ASP.NET runtime image (smallest variant that runs the app), non-root, with the built UI in `static/`. Labels carry the descriptor. A `migrate` executable (an EF migration bundle) is included. Image is built in CI with Podman, so local and CI match. **Images are multi-arch (arm64 and amd64)**: the host runs arm64, local development on x86 runs amd64 from the same Containerfile. CI builds arm64 on a native Arm runner where available (free for public repos), otherwise emulated. A native-arch test run stays in CI for each.
- **Archive and transport.** `podman save` (compressed) to a file, sha256 computed, then uploaded as `<oid>/<tag>-<sha256>.tar.gz`. The host re-checks the sha256 before loading. A lifecycle rule on the container deletes old blobs by age; the host keeps the last few images locally for rollback.
- **Serving.** The ASP.NET process keeps serving API and UI exactly as today (no separate static server). Required changes: listen on the unix socket from `$APP_SOCKET`, trust forwarded headers from the edge (`X-Forwarded-Proto` and `Host`), drop app-level HTTPS redirection (the edge handles it), keep HSTS and the CSP. `AllowedHosts` set to the app's own host (a known deficiency today).
- **Health.** `GET /health` returns 200 only if the process and the database answer, no body detail, no sign-in. Listed in `public-paths`. Replaces the "redirect counts as up" smoke check.
- **Sign-in (replaces App Service built-in auth).** Per-app Entra registration: single tenant, **assignment required**, only the owner assigned, redirect URI on the app's own host. In-app OpenID Connect (authorization code with PKCE) with the platform's identity library, a public-client registration (D6), so there is no client secret and no assertion. The app additionally checks tenant, audience and owner object id from config. Behaviour required to match today: an authentication fallback policy on everything, public exceptions only for icons and manifest (today's `excluded_paths`), an 8-hour cookie, **401 (not a redirect) for `/api` calls**, which fixes the known "expired session redirects fetch" deficiency in both. Data-protection keys persist in the app's data directory so restarts do not log the owner out.
- **Database port.** Swap the EF provider to Postgres. Pin `numeric(18,2)` and other types explicitly. Replace raw SQL. Decide case-insensitive text search (`citext` or `ILIKE`; nondeterministic collations break `LIKE` on older Postgres). Rewrite the DB guard to treat a unix-socket host as local, and to refuse any TCP host outside the production host. New baseline migration from the model, old SQL Server history dropped; the data is moved by a one-off tool (section 14). CI tests run on a throwaway Postgres container, including the migration run twice (idempotent), as now.
- **Config.** `APP_*` environment from the deploy request. No setting that names Azure SQL, App Service or `WEBSITE_SITE_NAME` remains.
- **Release.** See section 14. The Go toolchain is pinned to an exact version in `deploy/go.mod`, which CI, the release build and the container test all follow; `govulncheck` runs in CI and weekly, and a toolchain or module fix reaches the host only through a new release and a converge.
- **Local dev.** Throwaway Postgres container replaces the throwaway SQL Server container in the same scripts. Same Podman parity: the production image is the one that runs locally.

### 13.2 budget

| Concern | Design |
|---|---|
| Image | One image: API plus `static/` UI. One descriptor |
| Postgres port | Raw SQL appears in one migration (T-SQL expansion of budget date ranges into months). The baseline migration reflects the current model and the old history is dropped. `decimal(18,2)` made explicit. `DateOnly` maps natively. The foreign-key violation handler checks the SQL Server error number and must read Postgres SQLSTATE `23503`. Lookups use default collation: audit search and ordering for case sensitivity during the port. The generated OpenAPI contract and client are unchanged |
| Data move | Real data. Export from Azure SQL, import into Postgres with a one-off tool (EF-based, like the importer in tasks), verify row counts and sum totals per month and category, then compare the Insights endpoints before and after (section 14) |
| Sign-in | In-app OIDC as 13.1. The `Referrer-Policy` comment about App Service sign-in no longer applies; keep the policy its map services need. The CSP keeps its map origins |
| Public paths | Icons and manifest only, as today |
| Release | Infra and migration jobs disappear. One gated deploy |

### 13.3 tasks

| Concern | Design |
|---|---|
| Image | One image: API plus `static/` UI including the WebAssembly core and service worker. One descriptor. Needs `.wasm`, `.mjs` and `.webmanifest` content types (already done in the app) and the same CSP |
| Postgres port | `UPDATE ... OUTPUT inserted.Seq` becomes `UPDATE "Meta" SET "Seq" = "Seq" + n WHERE "Id" = 1 RETURNING "Seq"`. Raw SQL must quote identifiers (Postgres folds unquoted names). `datetime2(3)` becomes `timestamp with time zone`, the UTC converter stays. The `ISJSON` check constraint becomes a `jsonb` type or a cast check. The `BIN2` collation becomes the `C` collation. `Contains` on titles and notes needs `ILIKE` or `citext`. The row-lock counter that orders `Seq` works on Postgres under the default isolation; the concurrency tests (`SeqConcurrencyTests`) are the proof. Schema version bumps if the migration touches synced columns (the app's rule) |
| Data move | None for production: the database is empty and the production import has not been run. Cut over first, then run the import against the new host. The importer is EF-based and should work unchanged on Postgres (its own tests prove it) |
| Sign-in | As 13.1. The installed PWA keeps working offline; expiry returns 401 so the existing `auth` problem path in the sync engine triggers on its own. Re-test the installed-app sign-in on iOS (it was verified on the old host only): spike S8 |
| Public paths | Icons and manifest (`manifest.webmanifest` in tasks) |
| Backup | The unresolved "backup destination" decision becomes part of the deferred backup work. The import should not run until a backup exists, as the app's rules require |

### 13.4 What changes where

| Where | Changes |
|---|---|
| **union** | Platform Terraform (identity, platform), converge bundle and container test, deploy service, edge config generator, the app contract (`docs/APP-CONTRACT.md`), the app-side client pieces (`ops/deploy-client`, `.github/actions/deploy`, `.github/actions/contract`, `deploy/cmd/union-contract`), union's own CI, runbooks. No app list, no app code, no per-app config |
| **each app repo** | Containerfile and descriptor labels; Postgres port and tests; in-app sign-in; `/health`; deploy workflow rewritten (build, archive, upload, call, poll); identity layer: deploy identity and its federated credential, the `deploy` role assignment, the path-conditioned storage role assignment, the sign-in registration and its trust of the platform identity; docs updated. **Removed:** the app Terraform layer (App Service, SQL), the plan, infra, migrate identities and environments, `prod-sql` and `tf-config` actions, `infra-plan.yml`, `verify-prod-db.yml` |
| **owner (laptop)** | Apply each app's identity layer after the platform exists; set GitHub environment secrets (masked config); create and review the `production` environment |

### 13.5 How an app grants itself the role and the prefix

From the app's own owner-applied identity layer, using only its own state and the platform's published outputs:

1. **Deploy identity:** an Entra application with a federated credential trusting only `environment:production` of this repo, in the immutable subject form (as today).
2. **`deploy` role:** an app-role assignment of the union API's `deploy` role to that identity's service principal. Needs the API's object id and role id, supplied by the owner in the app's gitignored tfvars (they are tenant values, not committed).
3. **Blob prefix:** a role assignment of the platform's custom `<codename>-image-writer` role (blob write and add only) on the images container, **with an ABAC condition** limiting blob paths to `<deploy identity object id>/`. The prefix is the namespace. The role has no delete, no read and no listing, and it has no built-in equivalent, which is why the platform defines it once (nothing in it names an app). Because the role never had the other rights, a condition written wrong can only narrow it. The name of the role comes from the platform output `image_writer_role_name`, supplied by the owner in the app's gitignored tfvars. The assignment, with the condition and the role's two actions as the app's identity layer writes them:

```hcl
locals {
  blob_actions = "Microsoft.Storage/storageAccounts/blobServices/containers/blobs"
}

resource "azurerm_role_assignment" "image_write" {
  scope                = var.images_container_id
  role_definition_name = var.image_writer_role_name
  principal_id         = azuread_service_principal.deploy.object_id
  condition_version    = "2.0"
  condition            = "((!(ActionMatches{'${local.blob_actions}/write'}) AND !(ActionMatches{'${local.blob_actions}/add/action'})) OR @Resource[${local.blob_actions}:path] StringStartsWith '${azuread_service_principal.deploy.object_id}/')"
}
```

The trailing slash matters: identity ids have a fixed length, so with it no id is a prefix of another. Creating the assignment works while the storage account's delete lock is in place, but removing it (offboarding an app) does not: the lock covers the role assignments beneath the account, so offboarding is an owner step that lifts the lock. Spike S4 proves the condition and that a second prefix cannot be written.
4. **Sign-in registration:** single-tenant, assignment required, owner assigned, a public client (D6): no credential and no federated trust.

No file in union changes for any of this. The registry is Entra's role assignments and each app's own state.

## 14. Release, rollback, cutover

### 14.1 Release flow (replaces tag, approve, deploy)

1. **Trigger:** unchanged: the owner publishes a GitHub Release with a `v*` tag (tags locked by ruleset). The `guard` job (tag on master) stays.
2. `checks` run the app's CI (tests on Postgres).
3. `build`: build the image from the tagged commit, archive, compute sha256. If `src/**/Migrations` changed since the previous tag, print the idempotent migration SQL into the run summary, as today.
4. **Approval (D10):** the `production` environment has the owner as required reviewer. This one approval covers both the schema change and the deploy (today's two gates merge, as the migration now runs inside the deploy).
5. `deploy` job (permissions `id-token: write`, no other secret): log in to Entra as the app's deploy identity via OIDC; upload the archive to its prefix; get a token for the union API; call `POST /v1/deployments`; poll until `healthy` or `failed`. The job turns red on `failed` or `rolled-back`.
6. **On the host:** load, dump, migrate, restart on the new image, health-probe, write the edge. Any failure restores the previous container; the database is left as the migration left it (migrations must stay additive, as the apps' docs already require).
7. **Verify:** the poll's health result is the proof (the app answered its own health path with the database up), not a sign-in redirect. The pipeline then asks `GET /v1/status` and requires `current.sha256` to equal the hash it uploaded: what runs is what was built. On `failed`, it reads `GET /v1/deployments/{id}/log` for the migration and start output.
8. **Client side:** the pipeline's tail (OIDC token, upload, call, poll, status check) is `ops/deploy-client/deploy.sh`, wrapped as the composite action `.github/actions/deploy`; an app pins it by commit sha. The job keeps its own environment, so the federated subject is the app's, and nothing about the app is registered with union. `.github/actions/contract` (and `deploy/cmd/union-contract`) runs the image under the platform's exact flags before any of this (`docs/APP-CONTRACT.md`).

### 14.2 Rollback

- **Fast (D11):** `POST /v1/rollback` (no id) from a workflow dispatch: swaps to the previous image still on the host, with its last-good env, and `GET /v1/status` says which archive now runs. It needs no job id, so it works after a service restart. Does not touch the schema. A second call swaps back.
- **Rebuild:** re-run the deploy workflow from an older tag, as today.
- **Schema:** not reversed. Additive migrations let the old image run on the new schema. For a destructive change: restore from the pre-migration dump (a break-glass owner action in v1) before or instead of rolling code back.

### 14.3 Cutover and decommission order

Tasks first (empty database), budget second (data), one at a time.

1. **Platform up.** Owner applies platform and identity layers, runs converge. Gate: external probe green, deploy service passes its own token-forgery tests, a throwaway test namespace deploys and rolls back end to end. The test namespace is removed afterwards.
2. **Spikes** (section 16) that gate the design pass or the design changes.
3. **Tasks pilot.** Port to Postgres and ship the image in a branch; add the new identity layer pieces **alongside** the old ones (Entra-only changes, nothing destroyed). Deploy. The installed PWA must be re-installed at the new host name after a final full sync on the old one (R13). Run the production import only after backup exists. Hold the old App Service and SQL for a verification period.
4. **Budget.** Same preparation. Freeze writes (single user, so just stop using it), take a final export, run the one-off data tool, verify counts and money sums, compare the Insights endpoints, switch the bookmark.
5. **Verification period** (a set number of days of normal use; owner decides), with a final Azure SQL export kept in Azure storage as the only copy outside the old database.
6. **Decommission, owner-applied, per app:** drop the app layer (App Service plan, web app, SQL server and database; both carry `prevent_destroy`, and CI refuses deletes, so this is deliberately an owner step); remove the plan, infra, migrate and old deploy identities and their GitHub environments and the two Terraform secrets; delete the state container for the old layer. Order within an app: new path verified, final export stored, old compute stopped (not deleted) for the period, then deleted.
7. **Docs** in each app: remove the App Service and Azure SQL language; state the new shape.

## 15. Converge and its container test

- **Converge** is one idempotent script (`apply`, `verify`, `print-edge-config` modes), written in bash because it runs on a bare VM, with pinned versions and hashes for every downloaded binary and a validation of the generated edge config before swap. It installs and configures: the unix users and groups for the platform, the pinned edge, the origin certificate and client CA handling, the Postgres package, the deploy parser and helper as hardened units, nftables rules (443 only inbound, per-uid egress denials), unattended updates and the reboot policy, `healthd`, and the monitoring agent. It never touches app namespaces; those belong to the helper.
- **Delivery** is a checksummed bundle that carries the scripts; large binaries are downloaded from the platform storage with the host identity and verified against hashes in the bundle. The Azure run-command size limit (256 KB) bounds the bundle.
- **Container test** (`ops/converge/test-container.zsh`) runs the real bundle under systemd as PID 1 in a rootless Podman container (Debian stable, the host's architecture). **Built and passing:** first run installs, second run changes nothing, the edge (S9 above), `verify` passes, bad input and a tampered bundle are refused (a refused run changes nothing), a second network namespace reaches 443 and not 80, 8080 or 5432, Postgres has no TCP listener, an app uid cannot reach a stand-in metadata address while root can (per-uid drop rule and its counter), and spike S1. **Planned with the components they need:** a wrong-hash binary refused (no pinned binaries yet), a fake namespace deploying through the real helper, token forgery (wrong audience, issuer, role, `alg`, expired, user token), crash recovery, no secret in any output. A real VM adds the privileges the test container lacks (it needs `SYS_ADMIN`, `NET_ADMIN` and an unmasked `/proc/sys` inside its user namespace, and uses the vfs storage driver for the nested child).
- **What converge does today** (skeleton): installs the package set (the firewall first, so a package that listens on install meets the default-drop rules), the platform's system users and directories, the `inet union` nftables table (input policy drop, 443 only, DHCP replies, per-uid egress denial for the app uid range 20000 to 29999 covering loopback, link-local including the metadata address, RFC 1918 and CGNAT, and the platform address except for DNS), Postgres on a unix socket with the single generic peer rule and the closed catalogs, unattended security updates with the night-window reboot, the SSH password-login-off drop-in, sshd disabled (the serial console and run-command are the ways in), LLMNR and mDNS off in the resolver (so `verify` finds no listener but 443 and loopback), and the edge (D15, D16): the origin key and CSR on the host, the signed certificate and per-zone client CA loaded from a file or from storage and validated before install, a generated nginx config that closes unknown hosts and requires the client certificate, and a hardened nginx unit that runs only when both files exist. Per-label server blocks come from the deploy helper. The deploy service and `healthd` are added with their components. The bundle (`build-bundle.zsh`) embeds the script next to its sha256 and refuses a mismatch.
- **Not tested natively:** the test ran on x86-64; the script has no architecture-specific step, and S10 still needs a run on arm64.

### Deploy service: state

`deploy/` is a Go module (one dependency: a JWT library). Built and tested so far: `internal/token` (RS256 only, exact issuer, audience in either form, `deploy` role, app-only token, GUID `oid`, mandatory `exp` and `nbf`, bounded key-set refresh that forged key ids cannot amplify, key-location headers refused, one opaque error for every failure) and `internal/request` (strict JSON, blob must be `<oid>/<name>-<sha256>.tar.gz` under the caller's own prefix, allow-listed `env` keys with platform-steering variables reserved, label grammar and reserved labels). The forgery suite covers wrong audience, issuer, role, `alg` (none, HS256 keyed with the public key, RS384/512), expiry, not-before, user tokens, swapped payloads, a different key under a known `kid`, unknown `kid`, and oversized input; mutation checks confirmed each rule is load-bearing. `internal/api` serves the contract in section 7.1: every refusal is a bare status with an empty body (401, 400, 404, 409, 429), a job is visible only to its own namespace (another namespace's job is a 404), one active job per namespace and a global cap, a bounded failed-authentication limiter and a per-namespace limiter, internal errors and helper detail never reach a response or carry a token into a log, a helper that returns without a verdict or panics ends the job as failed and frees the namespace, and unclean paths and unknown routes are a bare 404. `internal/jobs` and `internal/ratelimit` hold the state and limits (race-tested). The helper's core is built and tested against a fake system: `internal/blob` (download with the host identity, no redirects, size cap, sha256 checked before anything else touches the file, the storage host never in an error), `internal/descriptor` (image labels validated strictly, unknown `union.*` keys refused, memory clamped, public paths limited to icons and the manifest; the gzip docker-archive is scanned in memory with limits on entries, decompressed bytes and kept bytes, never extracted), `internal/state` (the label table: trust on first use with an exclusive create, a namespace pinned to one label at once, names re-validated before they reach a path, the per-namespace last-good record with descriptors and env for rollback), and `internal/helper` (the job sequence behind a narrow `System` interface: re-validate, download and verify, scan, bind the label, create user and database, load, dump, migrate, start, probe, write the edge only after the probe passes, save the record; a failed health check restores the previous version, a failed first deployment is stopped, a failed migration never starts the new image, rollback swaps current and previous, one job per namespace at a time). Mutation checks confirmed the serialisation, the re-validation, the edge write, the stop and the restore are each load-bearing. The real `System` is `internal/host`: every host change is a fixed argument list run without a shell (a test asserts no shell ever appears), as root (users, units, edge), as the namespace user through `runuser` with the runtime directory and bus set (rootless podman, `systemctl --user`), or as `postgres` (the label is a psql variable quoted by the server with `%I`, never spliced into text). Each method re-validates its label, image id, descriptor and environment at the point of use. Details:

- **Users.** One uid per label in 20000 to 29999, recorded under the data disk (`/var/lib/union/uids`) so a rebuilt OS disk gives every label its old uid back; an account outside the range is never adopted (a label equal to `root` or `postgres` is refused). Sub-id ranges are deterministic from the uid (`base + (uid - 20000) * size`; useradd's own default range is removed). Linger is enabled and the user manager awaited.
- **Image load.** The archive is streamed on stdin into the user's own image store; the helper takes the image id from podman and refers to the image by its 64-hex id from then on, never by a name the archive chose.
- **Unit.** Generated from a fixed skeleton and one validated argument list shared with the migration (`--read-only`, `--cap-drop=all`, `no-new-privileges`, `--userns=keep-id`, `--umask=0007`, memory and swap equal, pids limit, tmpfs `/tmp`, the data and socket directories, and for a database the Postgres socket directory read-only). The unit and the environment file are root-owned in `/etc/systemd/user` and `/etc/union/apps` (the namespace user cannot change what runs); `ConditionUser` keeps every other user's manager from starting it; the container has a cgroup of its own, so `ExecStopPost` removes one that outlived the stop timeout (it would otherwise keep serving), and the running version is stopped before a new unit is loaded; enablement is a root-made link, removed when a first deployment fails. The migration has its own environment file, so a failed migration never changes what the running app restarts with. The socket directory comes back at boot from a root-owned tmpfiles.d entry (owner the namespace user, group the edge, setgid).
- **Dump, probe, edge.** `pg_dump` into a root-only file (newest three kept). The probe is an HTTP request over the app's socket with the app's host name and `X-Forwarded-Proto: https`; a redirect is not healthy. The edge block (one `server` per label, proxying to the socket, client certificate required) is written, checked with `nginx -t` and reloaded, and the previous block is restored if either fails.
- **Fuzzing and mutation checks.** Go fuzz targets for the request parser (`FuzzParseDeployment`), the image archive scan and the label validation (`FuzzScanArchive`, `FuzzFromLabels`), the configuration parser (`FuzzRead`) and the helper's line reader (`FuzzReadLine`) assert invariants, not just absence of panics (an accepted blob is always under the caller's prefix, an accepted configuration is https and loopback-bound, a line never exceeds its bound). CI runs each for a short time on every change. Mutation checks (a script that applies one change at a time to a copy of the source and requires a test to fail) cover the security conditions of those packages, including `host`, `ipc`, `config` and `health`; each surviving mutant became a test or was shown to be redundant (an empty configuration key is also refused as an unknown key; the character check on the container argument list repeats the validation of every value that goes into it).
- **Release.** `ops/release/build-binaries.sh` builds the three binaries for arm64 (or amd64) without cgo, with `-trimpath` and no build id or VCS stamp, so the same source gives the same bytes anywhere; CI builds twice and compares the sha256 values. `.github/workflows/release.yml` runs on a `v*` tag (only admins can create one; the tagged commit must be on master), re-runs CI, builds, writes the three `UNION_DEPLOY_SHA256_*` values to the run summary and keeps the binaries as a run artifact. It never creates or edits a GitHub Release. Its `publish` job uploads to `bin/<name>` in the `edge` container, where converge reads them, in the `release` environment (required reviewer), which holds the variables `PUBLISH_CLIENT_ID`, `PUBLISH_TENANT_ID` and `PUBLISH_ACCOUNT`; that identity is an Entra application with a federated credential for the repository's `release` environment and the blob-contributor role on the `edge` container alone. The identity layer creates that application; its outputs `publisher_client_id`, `tenant_id` and `publisher_account_name` are the three variables. The job always runs and fails at its first step if a variable is missing (a job-level `if` cannot read environment variables). Without it the owner passes the three values to converge and the binaries from the artifact via `UNION_DEPLOY_BIN_DIR`.
- **Services.** Three binaries, installed by converge from a local directory or the platform storage and only with the sha256 the release names: `union-deploy-api` (the parser: `User=union-deploy`, no capabilities, `NoNewPrivileges`, strict filesystem protection, a syscall filter, no writable path, memory cap; `systemd-analyze security` rates it 1.3), `union-deploy-helper` (root) and `union-healthd` (a oneshot on a one-minute timer). The helper's sandbox is deliberately lighter: `NoNewPrivileges` stays off because its child processes (rootless podman) need the setuid `newuidmap`, and `/etc` stays writable (`ProtectSystem=yes`, not strict with a read-write bind) because the shadow tools lock files there with hard links, which a separate bind mount breaks. Nor may it hide any part of `/proc` (`ProtectKernelLogs`, `ProtectKernelTunables`, `ProtectProc`): the migration container is a child of the helper, and the kernel refuses a rootless container a new `proc` mount when the parent's is partly covered. The container test makes its root mount shared, as a real host's is; a private root hides the per-user `/run/user/<uid>` mounts from any sandboxed service. Configuration is one root-written file with no secret (`internal/config`: tenant, audiences, images URL, domain; https only, loopback listen only, unknown keys refused).
- **Helper socket.** `/run/union/helper.sock`, root-owned, group `union-deploy`, mode 0660, and the helper reads the peer's uid from the kernel before it reads a byte and serves only the parser's uid (so even root is closed out). One JSON line in (the validated namespace and deployment), progress lines out, one final line; a failure carries no detail back. The helper validates everything again and does not tie a running job to the connection.
- **Health.** `healthd` checks disk space, memory, Postgres, the origin certificate's days left, failed units, a pending reboot, the last converge verification, the failure burst, each app's health path and each namespace's database, data directory and image store sizes (its sandbox binds `/home`, read-only, for the last); only a fatal failure (not an unhealthy app) makes the host unhealthy. It writes one word to a world-readable file; `/healthz` answers a bare 200 only if the word is `ok` and the file is fresh (a dead `healthd` reads as unhealthy). Per-app detail goes to the journal.
- **Reconcile.** At every helper start (beside the server, so a deploy for a namespace waits only for that namespace's lock) the helper walks the label table and, for each label whose record has a current image, runs the same idempotent steps a deployment uses: `EnsureUser` (recorded uid, deterministic sub-ids, directories, tmpfiles entry, linger), `EnsureDatabase`, then for the current and previous images `HasImage` and, when the store lacks it, the archive named in the record (`cur_blob`, `cur_sha`, `prev_blob`, `prev_sha`, written by every deploy and swapped by rollback) is downloaded with the host identity, checked against the recorded sha256, scanned (it must describe the same label) and loaded, and the loaded image id must equal the recorded one; anything else is refused and that label stays down. A service already running with its image present is left alone (no restart at helper start); otherwise `Start` rewrites the root-owned unit and environment file and the app is probed, and only then is the edge block checked or rewritten. No dump, no migration, no change to the record. One label's failure never stops the others; errors name the label and step only. The previous image is loaded best-effort (it only serves a rollback). Records written before the archive fields existed have no archive to fetch: such a label needs one deploy.
- **Edge.** With the deploy service enabled, `union.<domain>` proxies `/healthz` and `/v1/` to the parser on loopback with a 32 KiB body cap, and closes everything else.
- **Container test.** converge installs the real services and the test drives namespace A through the real edge and API (`deploy/cmd/e2estub` stands in only for Entra's key endpoint, the storage service and the instance identity, on loopback; its throwaway certificate reaches the services through a test-only drop-in): first deploy, second deploy, a failed health check restoring the previous version and environment, a failed migration leaving the running version alone, rollback, a rebuilt OS disk (user, home, unit, environment files, tmpfiles entry, edge block and sub-ids removed, helper restarted: the namespace returns with its uid, version, environment and edge block, and a rollback still works), a label conflict from a second namespace, a failed first deployment that is stopped, unexposed and not enabled, ten forged tokens over HTTP, the helper socket closed to other users and to root, `/healthz` states, and socket, directory, environment-file and database isolation between namespaces. `deploy/cmd/e2eapp` is the fake tenant image.

**Remaining work in `deploy/`** (tracked here; none blocks the next step):

| # | Item | Notes |
|---|---|---|
| W6 | **Done (validated offline).** Release publisher identity | The Entra application, its federated credential for the `release` environment and the blob-contributor role on the `edge` container, in the identity layer (section 3.2). The grant is limited to `bin/` by an ABAC condition (S4) |
| W9 | Real endpoints | The real Entra key endpoint, the real storage API through the host identity, the real CDN, arm64, Kestrel's socket mode with the real app (S3) |

## 16. Spikes and open items (not run)

Each is a design input to run only on the owner's say-so.

| # | Question | Proposed test | Gates |
|---|---|---|---|
| S1 | **Done (container test).** Peer authentication works from a rootless child container over a mounted socket directory. The server sees the kernel's peer uid of the unix user, so a child of the app user connects as the role of the same name and is refused as any other role; a child of another user is refused as the first role; a child process mapped to a sub-uid (not the user) is refused. **Finding:** `--userns=keep-id` is not needed for authentication, because in the default rootless mapping container root is the user's own uid and authenticates too. It matters for file ownership on the data mount and for running the app as a non-root in-container user, which is why it stays in the unit template. Consequence: any process of the app user is that role, as designed. Not covered: the rootless network helper (S2) and real arm64 hardware | Rerun on a real arm64 VM | D7, section 6 |
| S2 | **Done (on the host).** Per-uid rules bind the rootless network helper's traffic: from inside a running app's network an allowed host connects, while the metadata and platform addresses time out and the drop counters rise | Rerun after a Podman or network helper change | D6, section 5.2 |
| S3 | **Partly done (container test, fake app).** The edge user connects to an app socket, another namespace's user cannot, and the data directory and environment file are private. Not yet done: the real ASP.NET app image (Kestrel's own socket mode) | Start the real app image with `$APP_SOCKET`, connect as the edge user, as another namespace user (must fail) | Section 4 |
| S4 | **Built, not yet proven on the real account.** The custom image-writer role and the path conditions (an app's prefix, the publisher's `bin/`) are written (section 13.5). To prove: with an identity holding the conditioned role, a write under its own prefix succeeds, a write under another prefix, a delete, a read and a listing are each refused, and an upload with the CLI works with write-only rights (it may need a read for an existence check, in which case the upload step uses a plain upload call); how long a new assignment takes to apply. The real run is the first app's deploy, plus a refused write under a made-up prefix, and the publisher writing outside `bin/`. The storage lock also blocks removing a role assignment beneath the account, kept deliberately | Real account, with the first app | Section 13.5 |
| S5 | **Done (partial).** A public-client registration with no secret, with an `https` redirect on the public-client platform, signed the owner in with authorization code and PKCE, and a cookie session followed. Not yet tested: refresh-token lifetime for a server-side session (fallback if short: re-sign-in), refusal of an unassigned user (needs a second account), and the tenant claim value (the identity library maps `tid` to `tenantid`; the real app must check it) | Repeat with the production host name and the real identity library once the platform exists | D6, D12 |
| S6 | **Partly done (unit tests).** The deploy-time caps and the pruning are built and tested against a fake host. Between deployments, `healthd` now measures each namespace's database (`pg_database_size`) and data directory every minute: a database at the cap (5 GiB by default) has its role set to NOLOGIN and its sessions ended (released below 90%), and a data directory over the cap is reported and refused at the next deploy. Not yet: a real fill of a namespace's store and data directory, and whether a filesystem quota (project quota on the data disk) is worth adding for growth between deployments | Fill a namespace's image store and data directory on a real host; confirm only it fails and the others keep deploying | R8 |
| S7 | Real memory of both apps on Postgres under the unit limits | Run both images with limits, drive typical use, record RSS | Section 8 |
| S8 | Installed iOS PWA at a new host name with in-app OIDC | Manual check on a phone with a throwaway namespace | Tasks cutover |
| S10 | **Partly done.** The chosen region lists Arm burstable sizes (2 vCPU: 4 GiB, 8 GiB and 1 GiB variants) with no restrictions, and Debian 12 and 13 stable arm64 images. At public list prices the Arm sizes are about 19% cheaper per hour than the x86 equivalents of the same memory (re-verify before purchase). Not yet done: the full stack on arm64 | Run the converge container test on an arm64 host | D1, D14 |
| S9 | **Done in the container test; real CDN pending.** Origin key and CSR generation, a candidate certificate validated before install (refused: not a certificate, wrong key, wrong name, expiring within 7 days), certificate and client CA read from a local file or from storage with the host identity (stubbed), nginx started only when both exist, a replacement restarting nginx, days-left reporting, and the edge answering only to a client certificate from the per-zone CA (none, wrong CA and unknown host are all refused or closed). Still to do once with the owner's zone: sign the CSR at the CDN in strict mode, set the per-zone client certificate, and confirm the real CDN's connections pass | Real zone, once | D15 |
| S11 | **Open, needs a real identity.** What a real app token carries. The deploy service accepts a token without the optional `idtyp` claim, and the identity layer asks for it, but both rest on documentation, not on a token from this tenant | With a throwaway identity holding the `deploy` role, request a token for the API and decode it: `roles`, `idtyp`, `oid`, `aud` form, `iss` form, no `scp` | Section 7.2 |

Open questions for the owner:

- **Q1 (answered):** the owner supplies a domain; it is not recorded here.
- **Q2 (answered):** teardown of the old production apps is acceptable once the new environment is verified, provided the data is safe. A final export of each database is still taken before deletion.
- **Q3 (answered):** no second image or scheduled job is expected soon; v1 stays one web container per namespace.
- **Q4 (answered):** the chosen region, arm64 preferred (S10).
