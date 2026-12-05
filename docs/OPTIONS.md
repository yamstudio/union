# union: options survey

Status: survey only. **No option is chosen.** Judged against [PROBLEM.md](PROBLEM.md). Cost is relative, not quoted. Vendor facts (pricing, free tiers, provider maturity) are from general knowledge and **must be re-verified** before any decision.

## How options are judged

| # | Criterion | From |
|---|-----------|------|
| C1 | Running cost per additional small app | Problem 1 |
| C2 | Setup effort per additional app (Claude time and tokens) | Problem 2 |
| C3 | Lock-in / portability | Problem 3 |
| C4 | Terraform defines shape, GitHub CI drives it | Constraint |
| C5 | Podman local dev matches what runs in prod | Constraint |
| C6 | Self-onboarding: no per-app registration on the union side | Constraint |
| C7 | Zero-touch operation, visible health | Shared-host conditions |
| C8 | Security at least at App Service parity | Shared-host conditions |

Setup cost (C2) is mostly independent of where things run. A reusable template (shared Terraform modules, CI workflows, a CLAUDE.md describing the pattern) lowers it under **any** option, including option 0. It is treated below as a cross-cutting add-on and not as an option of its own.

---

## Option 0: do nothing, repeat the pattern

Each new app gets its own Azure SQL database, App Service, identities, Terraform and CI, copied from a worked example.

**Pros**
- Proven. The loop already works end to end.
- C6 holds by construction: every app owns its whole stack and shares nothing with the others.
- Strong isolation between apps (separate resources, separate failure and security boundaries).
- Fully managed. Patching, platform health and TLS are Azure's problem (C7, C8 met).
- Zero new design work.

**Cons**
- C1 is the problem itself: cost scales linearly with app count, and the apps are tiny and single-user.
- C2 stays high: a session re-derives or re-copies registration, Terraform, DB and CI each time.
- C3: the lock-in grows with every app.

---

## Option 1: consolidate on Azure (shared plan and shared SQL)

Keep the stack. Run several apps on one App Service plan and several databases on one SQL server or elastic pool (or schema-per-app in one database).

**Pros**
- Smallest change from today. Same Terraform, same CI, same identities model.
- C4, C5, C7 and C8 stay at the PaaS level.
- Cost per extra app drops sharply, since the plan and server are the fixed costs.

**Cons**
- C6 is in tension. Apps deploying onto shared resources need rights on them, and someone has to grant them. Unless the trust matches by pattern (for example all repos under the owner) and not by per-app entry, that grant is a per-app registration on the union side. A pattern match widens the blast radius.
- Shared plan means shared noisy-neighbour and shared failure.
- The floor of the plan is still a flat cost, even with few apps.
- C3 unchanged. It is still all Azure.
- Shared SQL layouts need care so that one app's migration can't touch another's data.

---

## Option 2: Azure Container Apps (or similar scale-to-zero containers)

Containers in a shared environment with consumption pricing, with a database that is cheap or serverless.

**Pros**
- Pay-per-use fits apps with one user and sporadic traffic.
- Containers align with Podman (C5): the same image locally and in prod.
- Stays inside Azure tooling, identities and Terraform provider (C4).
- Managed platform, so little patching (C7, C8).

**Cons**
- The database is the likely remaining floor, since scale-to-zero databases still have costs or cold starts.
- Shared environment has the same C6 grant question as option 1.
- Cold starts on first request.
- C3: still Azure, though containers are portable.
- New platform for Claude to learn (a one-time C2 cost).

---

## Option 3: one shared VM running containers

One VM (any cloud) runs each app as a Podman container, with a reverse proxy in front and a shared database engine (or per-app SQLite). Terraform defines the VM and network. GitHub CI deploys.

**Pros**
- Lowest marginal cost per app: an extra app costs close to nothing.
- Least lock-in: the VM runs anywhere, and the containers are the portable unit.
- Podman parity is the strongest of any option (C5). Prod is what you run locally.
- A reverse proxy that discovers containers by label gives C6 for routing and TLS without a tenant list. A wildcard domain avoids per-app DNS.
- Terraform plus GitHub still drives it (C4).

**Cons**
- C7 is the main risk: patching, disk, backups and restarts become yours, which is exactly the college-VPS experience.
- C8: one compromised app can reach the host and its neighbours. Larger attack surface than PaaS.
- Deploy rights are the hard part of C6. A generic deploy credential works with no tenant list, but then any holder can deploy over any app. A per-app credential is a registration.
- Single point of failure, and database backup is on you.
- Shared database engine needs per-app isolation and credentials.

---

## Option 3b: hardened, low-maintenance VM

Option 3 with the maintenance and security cons designed against:
- Immutable, auto-updating host OS (for example Fedora CoreOS or Flatcar).
- Rootless Podman, with containers managed as systemd units.
- Pull-based deploys, with no inbound SSH.
- Ingress through a tunnel or private network, with no public ports besides the proxy.
- Automated backups to object storage.
- External health checks and alerts.

**Pros**
- Directly targets the zero-touch (C7) and security (C8) conditions.
- Keeps every pro of option 3.
- Pull-based deploys remove the SSH key from CI, which reduces credential exposure.

**Cons**
- More up-front design and setup. Per-app cost rises if the pattern isn't templated.
- Immutable OSes have their own learning curve and failure modes.
- Pull-based deploys need a trust model that doesn't enumerate apps (C6). It must be designed, not assumed.
- Parity with App Service on security is still something to prove, not a given.

---

## Option 4: a non-Azure managed platform

Move to a different PaaS or serverless platform (for example Cloud Run, Fly.io, Render, or a Cloudflare-style edge stack) with a small managed database.

**Pros**
- Scale-to-zero and generous small-app tiers can make C1 very low.
- Managed, so C7 and C8 stay good.
- Breaks the Azure lock-in, if that matters more than the cost.

**Cons**
- A new vendor to be locked into, and free tiers and pricing change.
- Terraform provider maturity varies. C4 is strong for the big clouds and weaker or community-run elsewhere.
- Runtime fit: edge platforms may not run .NET, which would force a stack change.
- Migrating budget and tasks is a project in itself, and the identity and database setup would differ.
- C6 depends on each platform's access model.

---

## Option 5: small Kubernetes (for example k3s) on a VM

**Pros**
- Standard primitives for isolation, ingress and rollout. Portable.

**Cons**
- Adds a control plane to maintain, which is the opposite of zero-touch (C7).
- Overkill for one owner and a handful of tiny apps.
- Listed for completeness. It is unlikely to beat option 3b.

---

## Summary

Marks: **+** meets or helps, **~** partial or depends on design, **−** misses.

| | C1 cost | C2 setup | C3 lock-in | C4 TF+GH | C5 Podman | C6 self-onboard | C7 zero-touch | C8 security |
|---|---|---|---|---|---|---|---|---|
| 0 Repeat pattern | − | − | − | + | ~ | + | + | + |
| 1 Shared Azure | ~ | ~ | − | + | ~ | ~ | + | + |
| 2 Container Apps | ~ | ~ | − | + | + | ~ | + | + |
| 3 Shared VM | + | ~ | + | + | + | ~ | − | − |
| 3b Hardened VM | + | ~ | + | + | + | ~ | ~ | ~ |
| 4 Other PaaS | + | ~ | ~ | ~ | ~ | ~ | + | + |
| 5 k3s on VM | + | − | + | + | + | ~ | − | ~ |

Cells marked ~ for C6 depend on a trust design that doesn't enumerate apps. That design, and not the hosting choice, is the real fork for every shared option.

## Observations (not a decision)

- Option 0 is the only one where C6 comes for free, and it is also the only one that doesn't fix C1.
- Options 1 and 2 fix cost without leaving Azure, but they put the C6 grant problem on shared resources.
- Options 3 and 3b trade the cost and lock-in problems for operational and security work. Whether 3b closes that gap is the main thing to test.
- A shared template helps every option and is cheap enough to do first.

## Owner's answers to the earlier open questions

- **Lock-in is a risk to hedge, not a problem to solve.** The solution must allow switching vendors "without too much effort". It does not have to leave Azure now.
- **C8 is the harder requirement.** Only the owner may deploy, reach the apps, or change config. Authentication should stay Entra where possible.
- **Trust today:** authenticate by repo identity, and control repo access through GitHub access.
- **Acceptable downtime:** very long. Under 24 hours is fine for low-frequency, single-person apps.
- **Backups:** Azure storage for now, with the same "switchable with some effort" bar as the host.

## What these answers change

- **Lock-in as a hedge** favours portable units (containers, thin provider-specific Terraform layers, S3-style backup tooling) over leaving Azure. It weakens option 1, whose value depends on Azure-specific shared resources. It leaves option 4 as a later migration target, not a starting point.
- **Downtime under 24 hours** takes most of the pressure off the single-VM weaknesses. Single point of failure, reboots after updates, and restore from backup are all acceptable. The disaster-recovery plan can be "rebuild from Terraform and restore the latest backup".
- **Repo-identity trust is already the pattern-based trust the shared options need.** A GitHub OIDC token carries the repo and, optionally, the environment and ref. Trusting anything under the owner's account, scoped to a protected `production` environment, needs no per-app entry on the union side. The platform can derive each app's namespace from the token, so one app can't deploy over another. That leaves the blast-radius question: any repo under the owner's account could claim a namespace, which is acceptable only because only the owner can write to those repos. Required reviewers on the `production` environment would also match the existing "owner approves schema and infra changes" step.
- **"Only me" decomposes into three checks**, each of which needs an answer for any shared option:
  1. *Deploy:* GitHub repo identity plus environment protection (above).
  2. *Reach the app:* an Entra sign-in per app, with the app's own Entra registration set to "assignment required" and only the owner assigned. Entra, not the app or the proxy, holds the allow-list. (A single shared proxy-level login would need the proxy to know each app's registration, which is a tenant registry on the union side, so it is the wrong shape for C6.)
  3. *Change config or reach the host:* no inbound SSH, config changes only through the repo, and platform-level access through Azure RBAC while hosted on Azure. This is the part that can't be fully portable, since Entra is native only on Azure.
- **Backups with a switchable target** point to a generic tool (restic, rclone or similar) writing to object storage. Moving vendors then means changing the endpoint and credentials.

## Further answers

- **All auth should use Entra, and no custom auth scheme is ever invented.** This applies to sign-in, deploy and host access alike.
- **Entra down means deploy down, and that is fine.** Deploys don't need an Entra-independent path.
- **GitHub approval, then production deploy, is acceptable.** Required reviewers on environments are free for public repos. For private repos they depend on the plan, so tenants with private repos may need another gate, such as a tag-on-default-branch check.
- **State lives in Azure.** An Entra-only, versioned, locked storage account, with one container per Terraform layer. Moving vendors means moving the backend and the state.

## Target shape for option 3b (a zero-touch Azure VM)

The starting point for 3b is a zero-touch shape for a single-purpose Azure VM. Its parts:

- **Terraform in three layers.** An identity layer (Entra apps, OIDC trust, role assignments) and a platform layer (VM, network, state, storage) are applied only by the owner from a laptop. An app layer is applied by CI. The identity that can change infrastructure can never change who is allowed to.
- **One CI identity per privilege boundary.** Each is an Entra app with a federated credential for one GitHub environment. The subject uses GitHub's immutable form (owner and repo ids, so it survives renames). No password, key or client secret is held in GitHub. Only two masked config blobs are stored, and tenant and subscription ids are never plain variables.
- **No inbound SSH.** Only 443 is open, and TLS-ALPN-01 means nothing listens on port 80. The VM has a static IP, an NSG on the NIC, a delete lock and boot diagnostics. Break-glass is the serial console, the Azure run-command as owner, or briefly re-adding an SSH rule in Terraform.
- **Delivery is a converge script.** It is idempotent, with `apply` and `verify` modes, and is built into a checksummed bundle that carries the app, so the VM never needs repo access. The release job runs it through the Azure run-command with protected parameters. Versions are pinned with hashes, dependencies are hash-locked, and services run as hardened systemd units.
- **A container test runs the real bundle under real systemd** before any release. It checks idempotence, tampered input, a closed port 80 and crash recovery.
- **Safety around the deploy.** An incremental snapshot is taken first (the newest few are kept), and the VM is left in the power state it was found in. A tag-on-default-branch guard gates the release.
- **Sign-in.** A single-tenant Entra app registration, assignment required, only the owner assigned. The app does the OIDC code flow with PKCE, and its credential is a federated credential that trusts a user-assigned managed identity, so there is no client secret. The app also checks tenant, audience and object id.
- **Patching.** Security updates are applied on every deploy and by unattended upgrades. The VM never reboots itself, and `verify` reports when a reboot is due.
- **State account.** Entra-only (shared key off), versioned and locked, with one container per layer. CI roles reach only their own container.

**Why it matters:** a VM can be zero-touch, with Entra sign-in and no inbound SSH. For C8 this shape is the main argument for 3b.

**Where it doesn't carry over unchanged to a shared host:**
- **It is one VM per service.** Cost per app is the problem. The pattern would have to run once, on a shared host, with several apps on it.
- **Deploy via run-command is root on the VM.** On a shared host, each app's deploy identity would be root over every other app. That is tolerable only because every tenant is the same owner. It still turns any approved production deploy into full host access, so the deploy path needs a deliberate design: for example a narrower host-side entrypoint than an arbitrary script.
- **Role grants are the registry.** In the single-VM shape, each deploy identity is granted a role on its VM by the owner, applied from the identity layer. For a shared host, the equivalent grant has to be made from the app's own repo and state, so that union holds no per-app entry. The registry then lives in Azure RBAC and in each app's own Terraform, not in union.
- **Entra sign-in is per app.** Each app brings its own app registration and sign-in. Union's shared proxy only terminates TLS and routes. It doesn't authenticate.
- **The database.** The pattern uses an Entra-only managed SQL server. On a shared VM, a local database means per-app credentials on localhost. Whether that is acceptable under "never invent your own auth", or whether a managed Entra-only database stays in the picture, is open.

## Leaning (not a decision)

1. **Option 3b, on Azure first.** A hardened single VM with containers. It gives the best answer to cost, portability and Podman parity, and the 24-hour tolerance removes its biggest weakness. Hosting on Azure keeps Entra and RBAC native for now, while the container unit and the backup tooling stay portable. The case is not made until the C8 design above is shown to reach App Service parity.
2. **Option 2 as the fallback.** If 3b can't show security parity at acceptable effort, Container Apps is the managed route that keeps containers and scale-to-zero costs.
3. **Option 0 stays the baseline.** It is what happens if neither of the above is worth the effort.
4. Options 1, 4 and 5 are deprioritised: 1 deepens lock-in, 4 is a migration target and not a starting point, and 5 is more ops than the 24-hour tolerance can justify.

## Direction from the owner's latest answers (not yet a decision)

- **Deploy is image-pull, run rootless.** Each project builds one or more OCI images. The host only pulls an image by digest and runs it rootless, as a dedicated unix user per app namespace (systemd units). At this scale the performance cost of rootless is expected to be negligible (rootless networking overhead, native overlay storage on current kernels, and only the edge proxy needs port 443). To verify on the chosen OS and kernel.
- **A fixed entrypoint can't be enforced through Azure's run-command.** The role that allows run-command lets its holder run any script as root. So the fixed entrypoint has to be a small host-side deploy service that validates an Entra token.
- **Union defines the permission; each project grants it to itself.** Union publishes an Entra API registration with an app role such as `deploy`. Nothing in it names a tenant. Each project's own identity layer (owner-applied, state in its own repo) assigns that role to its own deploy identity. The deploy service checks the token's signature, audience and role, and derives the app namespace from the caller's identity id. Entra holds the assignments and union holds no list of apps. This keeps C6, uses only Entra (no custom auth), and removes an Azure-specific mechanism (run-command), so the host becomes any Linux box.
- **The deploy service is now the security-critical piece.** It is a network-exposed, root-adjacent service. It should be tiny, use a standard JWT library, accept only a digest, and never run caller-supplied scripts.
- **Shared database on the host.** Cheaper than a server or database per app. Backup is deferred as a TODO.
- **Lock-in boundary.** Entra stays. Azure VM, managed database and App Service are the things to avoid depending on. Compute is a generic Linux host, images are OCI, and the database is a self-hosted engine.
- **Private tenant repos** are accepted with the tag-on-default-branch guard. The smaller attack surface of a private repo is the reasoning, and the deploy service's role check doesn't depend on the GitHub plan.
- **Budget test.** The monthly cost of three small-database-plus-small-app-plan pairs, checked against Azure's public retail prices on 2026-12-05, buys one general-purpose 2-vCPU burstable VM with 4 GB RAM (plus disk and address), with room to spare. An 8 GB VM sits slightly above it. Re-verify prices before relying on this.

## Decided or narrowed since

- **Image transport: images as blobs in Azure storage.** The owner accepts the extra Azure coupling for now, because it avoids a registry, a stored pull credential and the GitHub Free quota. The shape:
  - CI runs `podman save` (compressed), uploads the archive to a path prefixed with the app's namespace, then calls the deploy service with the blob name and the archive's sha256.
  - The host reads the blob with its managed identity, checks the sha256 matches before `podman load`, and then runs it rootless.
  - Each app gets blob write rights only on its own prefix. This is an Azure role assignment with a path condition, granted from the app's own identity layer, so union keeps no list. The host's identity has read only.
  - A lifecycle rule deletes old blobs by age or count per prefix.
  - Storage keeps the same Entra-only, shared-key-off posture as the state account.
  - The blob store is a thin, replaceable layer: any object store plus a small glue script could replace it later.

- **Database engine: Postgres.** The owner accepts a rewrite from SQL Server. This removes the heavy SQL Server container option. A spike is still needed on per-app OS-user peer authentication over a unix socket with rootless containers.
- **Leaving Azure is deferred.** The v1 goal is to stop paying for Azure SQL and App Service. The VM, Entra, and Azure storage for state and backups may stay. Moving existing apps off those two services is a per-app data and provider migration, separate from standing the host up.
- **Deploy service hardening (internet-facing).** Authentication is the control, and rate limiting is for noise and cost. IP allow-listing isn't practical because GitHub-hosted runner addresses are many and change.
  - **Token checks.** A vetted JWT library validates the signature against Entra's keys, the exact tenant issuer, the audience (the API's own id), expiry, the `deploy` role, and an app-only token. The API registration is single-tenant. Unexpected algorithms are rejected.
  - **Input.** One endpoint, deny by default, a small body cap, and short timeouts. The namespace and image digest are matched against strict patterns, never passed through a shell. The image must be a digest from the owner's registry prefix.
  - **Rate limits.** Cheap per-IP limits at the edge before token validation, then per-caller limits after it. One deploy at a time per namespace and a global concurrency cap.
  - **Privilege separation.** The internet-facing parser runs unprivileged and talks over a local socket to a tiny privileged helper. The helper accepts only a validated namespace and digest.
  - **Container limits.** Containers run rootless with a read-only filesystem, no extra capabilities, no-new-privileges, memory limits, and no host mounts besides their own data directory.
  - **Audit.** Every request is logged with caller id, digest and result, never tokens. Bursts of denials raise an alert, which also feeds host health.
  - **Stricter alternative.** A host that polls a work queue has no inbound deploy surface, at the price of more moving parts.
- **Namespace identity.** The namespace is the caller's immutable Entra object id. A readable label for hostnames is claimed on first use and then bound to that id (trust on first use). A later request with the same label from a different id is refused. The binding is private host state, not a union-side list. Releasing a label is a deliberate manual step.

## Open questions

- **Image transport details** (the choice itself is made, see above): how per-app write rights are scoped to a path prefix, and how many old images to keep.
- **Cost floor:** how many tiny apps fit on the smallest acceptable VM before the next one forces a larger size?
- **Backups:** deferred TODO.
