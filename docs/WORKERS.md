# Long-running workers

Status: **partly built.** Steps 1 and 2 of the order of work exist (see below); the rest is a proposal. [DESIGN.md](DESIGN.md) remains the source of truth for what exists.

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
| 2 | Access to the app's own Azure resources | The host vouches for the app to Entra (workload federation) | **Tentative** |
| 3 | Temporary disk space | The data disk, with a hard limit per app | **Decided** |
| 4 | Sharing CPU, memory and disk speed | A `batch` class that gets more memory and comes second | **Decided** (disk speed not built) |
| 5 | VM size | Keep the current size | **Decided** |
| 6 | Outbound address | A second, outbound-only public address for `batch` apps | Open |
| 7 | Connection limits | A per-app cap on connections in both directions | **Decided** (outgoing built) |

## What an app asks for

Optional image labels. The host clamps every value to its own maximum, and an app without them behaves as today.

| Label | Meaning | Default |
|---|---|---|
| `union.class` | `web` or `batch` | `web` |
| `union.scratch` | Temporary disk space, in GiB | none |
| `union.stop-timeout` | Seconds the app gets to shut down cleanly (up to about 90) | 30 |

`union.memory` already exists; `batch` raises its maximum.

## Access to Azure resources

An app needs an Entra token to use an Azure service (storage, for example), and apps cannot use the VM's identity (the metadata service is root only).

1. The app asks a local socket for a token request it can show Entra.
2. A small host service identifies the app by its unix uid and signs a short-lived assertion naming that app's namespace.
3. The app exchanges the assertion with Entra for a token **in its own identity**.
4. Entra accepts it because the app's own Terraform added a federated credential: trust this issuer, for this namespace. The same Terraform grants that identity its roles on the services it uses.

Union holds one signing key, in a root-controlled file on the data disk. Its public half is published where the host cannot change it. No key vault, no per-app entry, and the app holds no secret.

Someone with root on the VM can act as any app that trusts the issuer, until the key is replaced. Replacing that one key locks them out.

Each app should grant itself only the roles it needs. On storage, a role without delete rights can usually still overwrite, so turn on versioning or immutability.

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

Hosts that an app connects to see the VM's public address, which the edge design otherwise does not advertise. A second address used only for outgoing `batch` traffic, with nothing allowed in on it, avoids that. It is one address for the class, not one per app.

## Lifecycle and web UI

- A longer stop timeout, as above.
- Automatic reboots stay. A worker must resume interrupted work by itself.
- Today the edge has no WebSocket support, drops a response that is silent for 60 s and limits request bodies to 8 MiB. Change these only if an app needs it.
- The CDN can read all web traffic to an app. [APP-CONTRACT.md](APP-CONTRACT.md) should say so, so each app's author can decide what to send through it.

## Remaining risk

All apps share one kernel. Someone who takes over an app and then exploits a kernel flaw gets every database on the host. The limits here protect against a greedy or broken app, not against that. Only a separate VM would.

## To prove before relying on it

1. The per-uid connection cap works on rootless container traffic, for TCP and UDP.
2. Project quotas work on the host's kernel and cannot be lifted from inside a container.
3. The CPU, memory and bandwidth limits take effect on the user slice.
4. Network throughput through the rootless network helper is good enough.
5. A container really gets its full stop timeout.

## Order of work

1. Resource classes, connection limits and stop timeout. **Built:** the class with its memory, CPU and open-file limits, the cap on open outgoing connections, the stop timeout and the memory reserved for Postgres. Not yet: limits on disk bandwidth, on new connections per second and on incoming requests, and refusing a deployment that would overcommit memory.
2. Disk quotas and scratch. **Built.**
3. Host-vouched access to Azure.
4. Second outbound address.
