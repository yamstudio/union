# Long-running workers

Status: **partly built** ("Built and not built", below). [DESIGN.md](DESIGN.md) is the source of truth for what exists.

## Goal

Host, next to the ordinary single-user web apps, an app that runs all the time, needs more memory than they do, and is busy in bursts. It may also need to communicate with other Azure services.

Rules that still hold:

- Apps self-onboard. Union keeps no list of apps and changes nothing per app.
- Existing apps keep working unchanged. Everything new is optional.
- A busy or broken worker must not take down the other apps or Postgres.

## What an app asks for

Optional image labels. The host clamps every value to its own maximum, and an app without them behaves as today.

| Label | Meaning | Default |
|---|---|---|
| `union.class` | `web` or `batch` | `web` |
| `union.stop-timeout` | Seconds the app gets to shut down cleanly (up to about 90) | 30 |
| `union.azure` | `true` to receive a federated token file (see below) | off |

`union.memory` already exists; `batch` raises its maximum.

## Access to Azure resources

An app that sets `union.azure=true` can use an Azure service (storage, for example) as its **own** Entra identity. Apps cannot use the host's identity, and no app holds a secret.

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
- The key is generated on the host, mode 0400, owned by the signer, on the state volume and outside everything that is backed up. It never appears in CI, Terraform state or logs. A copy of the volume holds it and must be treated accordingly.
- Token files live on tmpfs, in a directory per app that the signer owns and that carries the app's group (setgid, mode 2750, made by the helper and recreated at start), so only the app's group can read the file (mode 640). The directory is mounted read-only into the container. They are never on disk, in logs or in an environment variable. The audit log records that a token was written for a namespace, at what time, never its content.
- It fails closed. If the signer stops, files expire within an hour and apps lose access. A file may not exist yet when an app first starts, so an app must retry. The host's clock must be right, or Entra rejects the assertions.

### Publishing the public key

Entra fetches the issuer's public key from a web address, without logging in. Two small public files serve it: the discovery document and the key list.

- They live in their own small storage account, which holds nothing else and allows public read. The platform's main account stays closed to public access.
- The host's identity has **no** write role there. Only the owner writes. Whoever can change these files can make Entra trust their own key, so this is the one place that must stay out of the host's reach. A check that the host identity holds no role on it belongs in the platform layer's tests.
- The issuer URL is in every app's federated credential, so it cannot change once apps trust it.
- Rotation (yearly, or on suspicion): list the new key beside the old one, switch the signer, remove the old key once the longest assertion has expired. Entra went on accepting a removed key for between 45 and 60 minutes (see "Proven against Entra").

### Trust and revocation

- Whoever has root in the container or on its host can act as any opted-in app, until the key is replaced. A leaked key does the same from anywhere, for every app that trusts the issuer. So each app should grant its identity only the roles it needs. On storage, a role without delete rights can usually still overwrite, so turn on versioning or immutability.
- Revocation, from fastest to slowest: remove the app's role assignment or federated credential in Azure (immediate, one app); stop the signer (access ends within an hour, every app); replace the key (every app, but Entra caches the key list: allow about two hours, being about an hour of cache and then the hour an access token already issued lasts).
- An app must use a standard workload-identity credential that rereads the file at each exchange. One that reads it once at start breaks after an hour.

## CPU and memory

Limits are set by root on each app's user slice, so apps cannot change them.

| | `web` | `batch` |
|---|---|---|
| Memory maximum | 512 MiB | 1024 MiB |
| CPU | normal priority | low priority and a cap of one CPU |
| When memory runs out | killed later | killed first |

Postgres has memory reserved for it.

## Connections

Both directions can be limited.

**Outgoing.** All of an app's network traffic leaves under that app's unix uid, so the firewall caps how many connections each app has open at once (256 for `web`, 2000 for `batch`). Over the cap, new connections fail and existing ones carry on. The app cannot change the rule. This also stops one app filling the connection-tracking table that the whole host shares. For UDP, a "connection" is a flow that is counted until it has been idle for a while.

**Incoming.** Apps accept nothing from the network; requests arrive only through the edge, which could cap simultaneous requests per app.

`batch` also raises the open-file limit, which an app needs to reach its cap.

## Lifecycle and web UI

- A longer stop timeout, as above.
- A new platform image restarts every app. A worker must resume interrupted work by itself.
- Today the edge has no WebSocket support, drops a response that is silent for 60 s and limits request bodies to 8 MiB. Change these only if an app needs it.
- The CDN can read all web traffic to an app.

## Remaining risk

All apps share one kernel. Someone who takes over an app and then exploits a kernel flaw gets every database. The limits here protect against a greedy or broken app, not against that. Only a separate host would. Federation adds to it: root also reaches whatever each opted-in app's identity reaches in Azure, so those roles are the real limit.

## Proven against Entra

Observed once, with the host's published issuer and a throwaway identity. Entra does not promise these timings.

- An RS256 assertion from the published issuer is accepted, with lifetimes of 1, 12 and 24 hours (the longest tried). The signer uses one hour.
- A wrong subject and an altered signature are refused.
- A newly published key was accepted within 20 seconds.
- A key removed from the key list was still accepted 45 minutes later and refused 60 minutes later.

## Built and not built

**Built:** the `batch` class with its memory, CPU and open-file limits; the cap on open outgoing connections; the stop timeout; the memory reserved for Postgres; the signer with its label, list, token directory and mount, tested with an app reading its token from inside its rootless container, and the opt-in public storage account.

**Not built:** temporary disk space for apps and any disk limit that holds between deployments (both need a filesystem with project quotas, which the container does not have); limits on disk bandwidth, on new connections per second and on incoming requests; refusing a deployment that would overcommit memory; a separate outbound address for apps.

**Not measured:** throughput through the rootless network helper.
