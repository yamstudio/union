# Long-running workers

Status: **partly built.** Steps 1 to 3 of the order of work are built (see below); step 4 is deferred. [DESIGN.md](DESIGN.md) remains the source of truth for what exists.

## Goal

Host, next to the ordinary single-user web apps, an app that runs all the time, has higher memory and storage requirements than they do, and is busy in bursts. It may also need to communicate with other Azure services.

Rules that still hold:

- Apps self-onboard. Union keeps no list of apps and changes nothing per app.
- Existing apps keep working unchanged. Everything new is optional.
- A busy or broken worker must not take down the other apps or Postgres.

## Decisions

| # | Topic | Proposal | State |
|---|---|---|---|
| 1 | Where workers run | The same VM as everything else | **Decided** |
| 2 | Access to the app's own Azure resources | The host vouches for the app to Entra (workload federation), through a separate signer service | **Decided** (built and proven against Entra) |
| 3 | Temporary disk space | The data disk, with a hard limit per app | **Decided** |
| 4 | Sharing CPU, memory and disk speed | A `batch` class that gets more memory and comes second | **Decided** (disk speed not built) |
| 5 | VM size | Keep the current size | **Decided** |
| 6 | Outbound address | A second, outbound-only public address for apps | Deferred |
| 7 | Connection limits | A per-app cap on connections in both directions | **Decided** (outgoing built) |

## What an app asks for

Optional image labels. The host clamps every value to its own maximum, and an app without them behaves as today.

| Label | Meaning | Default |
|---|---|---|
| `union.class` | `web` or `batch` | `web` |
| `union.scratch` | Temporary disk space, in GiB | none |
| `union.stop-timeout` | Seconds the app gets to shut down cleanly (up to about 90) | 30 |
| `union.azure` | `true` to receive a federated token file (see below) | off |

`union.memory` already exists; `batch` raises its maximum.

## Access to Azure resources

An app that sets `union.azure=true` can use an Azure service (storage, for example) as its **own** Entra identity. Apps cannot use the VM's identity (the metadata service is root only), and no app holds a secret.

1. A separate **signer** service writes each opted-in app a short-lived signed assertion into a file only that app can read. The app never asks: there is no socket and nothing an app can send.
2. The app's Azure SDK exchanges the file's content with Entra for an access token in the app's own identity. The platform sets only the file path, `AZURE_FEDERATED_TOKEN_FILE`; an app cannot set `AZURE_*` names through its environment, so it takes its own client and tenant ids from its own settings.
3. Entra accepts it because the app's own Terraform added a federated credential: trust this issuer, this subject, this audience. The same Terraform grants that identity its roles on the services it uses. The signer can grant nothing that Terraform did not.

### The assertion

- Signed RS256 with an RSA 3072 key, because RS256 is what Entra documents for outside issuers. The algorithm is one setting, so it can change when Entra accepts others. Post-quantum signatures for JOSE exist (RFC 9964), but Entra support is not known, so what Entra accepts decides.
- The subject is `union:` plus the lowercase Entra object id of the identity that deploys the app. The host authenticated that identity; the label is only a first-come claim and is never used. The audience is `api://AzureADTokenExchange`. The issuer is the published URL, written identically everywhere (Entra matches case-sensitively). It also carries `iat`, `nbf`, `exp`, a `jti` and the key's `kid`.
- Valid for one hour, rewritten about every 20 minutes by atomic rename. The SDK exchanges about once an hour anyway, because Entra's access token lasts about that long. A longer assertion would only keep a leaked file usable for longer.

### The signer

- Its own unit and system user (`union-fed`, which no label may take), nothing else. No listening socket. Sandboxed like the deploy API: empty capability set, strict filesystem, syscall filter, small memory, task and CPU caps.
- It is separate from the helper on purpose. The helper handles untrusted images and runs container children, so it cannot take that sandbox, and a bug there that only leaks data should not reach the key. Against code running as root, the split makes no difference.
- It learns which apps opted in from a read-only list the helper maintains (namespace, uid, subject), never from an app, and checks each entry's form before using it.
- The key is generated on the host, mode 0400, owned by the signer, on the data disk and outside every path that is backed up. It never appears in CI, Terraform state or logs. Disk snapshots are deferred; if they are added, the key will be in them and must be treated accordingly.
- Token files live on tmpfs, in a directory per app that the signer owns and that carries the app's group (setgid, mode 2750, made by the helper and recreated at boot), so only the app's group can read the file (mode 640). The directory is mounted read-only into the container. They are never on disk, in logs or in an environment variable. The audit log records that a token was written for a namespace, at what time, never its content.
- It fails closed. If the signer stops, files expire within an hour and apps lose access. A file may not exist yet when an app first starts, so an app must retry. The host's clock must be right, or Entra rejects the assertions.

### Publishing the public key

Entra fetches the issuer's public key from a web address, without logging in. Two small public files serve it: the discovery document and the key list.

- They live in their own small storage account, which holds nothing else and allows public read. The platform's main account stays closed to public access.
- The host's identity has **no** write role there. Only the owner writes. Whoever can change these files can make Entra trust their own key, so this is the one place that must stay out of the host's reach. A check that the host identity holds no role on it belongs in the platform layer's tests.
- The issuer URL is in every app's federated credential, so it cannot change once apps trust it.
- Rotation (yearly, or on suspicion): list the new key beside the old one, switch the signer, remove the old key once the longest assertion has expired. Entra went on accepting a removed key for between 45 and 60 minutes (see "Proven against Entra").

### Trust and revocation

- Whoever has root on the VM can act as any opted-in app, until the key is replaced. A leaked key does the same from anywhere, for every app that trusts the issuer. So each app should grant its identity only the roles it needs. On storage, a role without delete rights can usually still overwrite, so turn on versioning or immutability.
- Revocation, from fastest to slowest: remove the app's role assignment or federated credential in Azure (immediate, one app); stop the signer (access ends within an hour, every app); replace the key (every app, but Entra caches the key list: allow about two hours, being about an hour of cache and then the hour an access token already issued lasts).
- An app must use a standard workload-identity credential that rereads the file at each exchange. One that reads it once at start breaks after an hour. The contract check should test this once the feature exists.

## Disk

- Each app that asks gets a scratch directory at `/scratch`, on the data disk.
- It is never backed up and may be wiped; the app must be able to rebuild it.
- Scratch and the app's `/data` each get a filesystem project quota, so the limit holds at all times, not just at deploy.
- The limits together stay well under the disk size, keeping a reserve for Postgres, dumps and host state. A deploy that would exceed this is refused.
- Usage is counted in allocated blocks, not apparent file size.

A data disk set up without project quotas gets them once, with a short outage ([RUNBOOK.md](RUNBOOK.md), section 4).

## CPU, memory and disk speed

Limits are set by root on each app's user slice, so apps cannot change them.

| | `web` | `batch` |
|---|---|---|
| Memory maximum | as today | higher (about 1 GiB or more) |
| CPU | normal priority | low priority and a hard cap, so bursts do not use up the VM's CPU credits |
| Disk speed | normal | capped bandwidth |
| When memory runs out | killed later | killed first |

Postgres gets memory reserved for it. A deploy whose memory limit would overcommit the host is refused.

## Connections

Both directions can be limited.

**Outgoing.** All of an app's network traffic leaves the host under that app's unix uid, so the host firewall can cap, per app:

- how many connections are open at once;
- how many new ones it can open per second.

Over the cap, new connections fail and existing ones carry on. The app cannot change the rule. This also stops one app filling the connection-tracking table that the whole host shares. For UDP, a "connection" is a flow that is counted until it has been idle for a while.

**Incoming.** Apps accept nothing from the network; requests arrive only through the edge, which can cap simultaneous requests per app.

The caps come from the class: modest for `web` (still far above normal use), higher for `batch`. An app may also need a higher open-file limit to reach its cap.

## Outbound address

Hosts that an app connects to see the VM's public address, which the edge design otherwise does not advertise. A second address used only for outgoing traffic, with nothing allowed in on it, would avoid that. **Deferred.** If it is taken up, route every app through it, not only `batch`: one shared address, not one per app.

## Lifecycle and web UI

- A longer stop timeout, as above.
- Automatic reboots stay. A worker must resume interrupted work by itself.
- Today the edge has no WebSocket support, drops a response that is silent for 60 s and limits request bodies to 8 MiB. Change these only if an app needs it.
- The CDN can read all web traffic to an app. [APP-CONTRACT.md](APP-CONTRACT.md) should say so, so each app's author can decide what to send through it.

## Remaining risk

All apps share one kernel. Someone who takes over an app and then exploits a kernel flaw gets every database on the host. The limits here protect against a greedy or broken app, not against that. Only a separate VM would. Federation adds to what that takes: root on the VM also reaches whatever each opted-in app's identity reaches in Azure, so those roles are the real limit.

## To prove before relying on it

1. The per-uid connection cap works on rootless container traffic, for TCP and UDP.
2. Project quotas work on the host's kernel and cannot be lifted from inside a container.
3. The CPU, memory and bandwidth limits take effect on the user slice.
4. Network throughput through the rootless network helper is good enough.
5. A container really gets its full stop timeout.
6. A rootless container can read its own token file through the access list, and no other app's uid can.
7. The host's time sync keeps assertions valid, and the signer fails closed when it does not.

## Proven against Entra

Observed once, with the host's published issuer and a throwaway identity. Entra does not promise these timings.

- An RS256 assertion from the published issuer is accepted, with lifetimes of 1, 12 and 24 hours (the longest tried). The signer uses one hour.
- A wrong subject and an altered signature are refused.
- A newly published key was accepted within 20 seconds.
- A key removed from the key list was still accepted 45 minutes later and refused 60 minutes later.

## Order of work

1. Resource classes, connection limits and stop timeout. **Built:** the class with its memory, CPU and open-file limits, the cap on open outgoing connections, the stop timeout and the memory reserved for Postgres. Not yet: limits on disk bandwidth, on new connections per second and on incoming requests, and refusing a deployment that would overcommit memory.
2. Disk quotas and scratch. **Built.**
3. Host-vouched access to Azure. **Built:** the signer, the `union.azure` label, the helper's list, the token directory and mount, converge, the contract check's placeholder, tests (including the converge container test, where an app reads its token from inside a rootless container) and the owner's steps ([RUNBOOK.md](RUNBOOK.md), section 14). The platform layer has the separate public-read storage account as an opt-in (nothing is created until the owner sets `issuer_account`, and a test checks that the host has no role on it). The proof against Entra is done (above).
4. Second outbound address. **Deferred.**
