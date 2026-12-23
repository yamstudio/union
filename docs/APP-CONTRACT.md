# App contract

What an app must be, and what it gets, to run on union. This is the whole interface: an app onboards itself and nothing changes on the union side. `DESIGN.md` says why; this file says what to build. Examples use placeholders (`example.com`, `<label>`).

## 1. The image

One OCI image, one web process. It is delivered as a **gzip-compressed docker-archive with exactly one image in it**:

```
podman build -t app:ci .
podman save --format docker-archive app:ci | gzip > app.tar.gz
```

Not `--format oci-archive`, not a directory format, and not a multi-arch manifest list: the platform scans the archive without extracting it and reads the one image configuration it finds. Build for amd64, the host's architecture.

## 2. The descriptor (image labels)

Every key is a label named `union.<key>`. Anything else under `union.` is refused, so a typo cannot silently weaken a setting.

| Key | Required | Meaning |
|---|---|---|
| `label` | yes | The hostname label (`<label>.<domain>`) and the unix user. `^[a-z][a-z0-9-]{1,23}$`; not `union`, `union-fed`, `deploy`, `www`, `health`, `admin`, `api`, `mail`, `public`, `postgres`, `template0`, `template1`. First deploy claims it for the identity that made it; another identity is refused. |
| `database` | yes | `postgres` or `none`. |
| `port-kind` | no | Only `unix`, which is the contract. |
| `health-path` | no | Default `/health`. Must answer **200** with no sign-in. `^/[A-Za-z0-9._~/-]{0,64}$`, no `..`, no `//`. A redirect is not healthy. |
| `class` | no | `web` (default) or `batch`, for an app that works in the background and needs more (section 3). |
| `memory` | no | MiB, default 256, clamped to the class maximum. |
| `azure` | no | `true` to get a token file for reaching Azure services as the app's own Entra identity (section 3a). Only `true` or `false`. Refused on a host that has no signer. |
| `stop-timeout` | no | Seconds the app gets to exit after `SIGTERM` (a deployment, a rollback, a restart of the host) before it is killed. Default 30, clamped to 90. The running version's own value applies. |
| `migrate` | no | The migration executable, run once per deployment before the new version starts (see section 5). An absolute path, or a JSON array `["/path","arg",...]` for arguments. |
| `public-paths` | no | Validated and recorded, **not enforced by union**. Do not rely on it. |

## 3. What the app is given

Run read-only, all capabilities dropped, no new privileges, memory and process limits, as its own unix user (`--userns=keep-id`, umask 0007). Writable: `/tmp` (64 MiB tmpfs) and `/data` (persistent). The flags are in `internal/host`'s `containerArgs`, the single place that builds them; `union-contract` (section 8) runs an image under exactly those flags.

| Variable | Value |
|---|---|
| `APP_SOCKET` | `/run/app/app.sock`: listen for HTTP here. No TCP port exists. |
| `APP_DATA` | `/data`, persistent, private to the app. |
| `APP_PUBLIC_URL` | `https://<label>.<domain>`: the app's own public address. |
| `AZURE_FEDERATED_TOKEN_FILE` | With `azure=true`: `/run/azure/token`, read-only (section 3a). |
| `PGHOST`, `PGUSER`, `PGDATABASE` | With `database=postgres`: the socket directory, the role and the database (both named like the label). No password: authentication is by the kernel's peer uid over the unix socket. |
| `APP_*`, `ASPNETCORE_*`, `DOTNET_*` | The `env` map of the deployment (section 6). |

The platform's variables (`APP_SOCKET`, `APP_DATA`, `APP_PUBLIC_URL`, `ASPNETCORE_URLS`, `ASPNETCORE_HTTP_PORTS`, `ASPNETCORE_HTTPS_PORTS`, `DOTNET_STARTUP_HOOKS`, `ASPNETCORE_HOSTINGSTARTUPASSEMBLIES`, `DOTNET_ADDITIONAL_DEPS`) cannot be set through `env`, in any capitalisation.

The class sets the limits the platform enforces:

| | `web` | `batch` |
|---|---|---|
| Memory maximum | 512 MiB | 1024 MiB |
| CPU | not capped | at most one CPU, and it yields to web apps when both want it |
| Outgoing connections open at once | 256 | 2000 |
| When the host runs out of memory | | killed first |

Over the connection cap a new connection is refused and the open ones carry on. A UDP flow counts as a connection until it has been idle for a while (up to a few minutes), and DNS lookups count too.

### 3a. Azure access

An app with `azure=true` can use an Azure service (storage, for example) as **its own Entra identity**, with no secret in the image, the environment or the repository. The platform keeps a short-lived signed assertion in `/run/azure/token`; the app exchanges it with Entra for an access token. The design and its limits are in [WORKERS.md](WORKERS.md).

What the app does:

- Use a standard workload-identity credential from the Azure SDK, pointed at that file, that **rereads the file at each exchange**. The assertion is valid for an hour and replaced about every twenty minutes; a client that reads it once at start stops working after an hour.
- Pass its own client id and tenant id from its own settings (an `APP_*` variable from the deployment's `env`). The platform sets only the file path: `AZURE_*` names cannot be set through `env`.
- **Retry at start.** The file can be missing for up to about a minute after the first start, after the platform restarts, or after the signer restarts.
- Treat the file as read-only. Nothing else in the directory is the app's.

What the app's own Terraform does: add a **federated credential** to the app's identity naming the issuer URL the owner publishes, the subject `union:<the object id of the identity that deploys the app>` (lowercase; not the label) and the audience `api://AzureADTokenExchange`, and grant that identity only the roles it needs. On storage, a role without delete rights can usually still overwrite: turn on versioning or immutability. The issuer URL is union's (ask the owner); it is not in this repository.

What it means for trust: union vouches for who is asking; Entra and the roles decide what that identity may do. Anyone with root on the host can act as any app that has this label until the signing key is replaced, so the roles are the real limit. A version that drops the label loses the file at once. `union-contract` mounts a placeholder token at the same path so the app's startup can be tried before deploying; the placeholder is no use to Entra.

## 4. Requests arrive from the edge

TLS ends at the CDN, which can read everything an app sends or receives (WebSockets are not supported, a body is at most 8 MiB, and a response may not stay silent for 60 s). The app sees plain HTTP on its socket with:

- `Host: <label>.<domain>` and `X-Forwarded-Proto: https`. Trust these (and only these) from the socket; drop app-level HTTPS redirection.
- **The client address**, in `X-Real-IP` and as the entire `X-Forwarded-For`. The edge takes the address the CDN appended (the last entry) and discards anything the client put before it, so a client cannot forge it. Use it for rate limits and logs.
- Cookies and the like unchanged. The app does its own sign-in (Entra); union provides none.

## 5. The database and the migration

- Postgres is one database and one role per app, reachable only over the unix socket (`PGHOST`). The role owns the database; no other app's database, role or session is visible (catalogs and statistics views are closed to app roles).
- Before each migration the platform dumps the database. If `migrate` is set, it runs `podman run --network=none` with the same flags as the app, `--entrypoint=<path>` and the arguments as separate words, once per deployment, before the new version starts. It must be **safe to repeat** and **additive** (the old version must run on the new schema; rollback does not undo migrations). A non-zero exit fails the deployment and the previous version keeps running. What the migration prints is returned to the owner through the job log (section 7), so print what a failure needs, and nothing secret.
- Size: a database at its cap (5 GiB by default) has its role stopped from logging in until it is back under 90%; a data directory over its cap (5 GiB) is reported, and its next deployment refused. Stay well below both. `/data` is not backed up.

## 6. Deploying

The pipeline is: get an Entra token for the app's deploy identity from the job's OIDC token, upload the archive to `<images url>/<identity object id>/<tag>-<sha256>.tar.gz` (the identity may write only under its own prefix, cannot read, list or delete), call `POST /v1/deployments` with `{"blob":"<that name>","sha256":"<hash>","env":{...}}`, poll `GET /v1/deployments/{id}` to `healthy`, then confirm with `GET /v1/status` that `current.sha256` is the archive you built.

`ops/deploy-client/deploy.sh` does all of it; `.github/actions/deploy` wraps it as a composite action (pin it by commit sha; the job needs `permissions: id-token: write` and the `environment:` the deploy identity trusts):

```yaml
- uses: <owner>/<repo>/.github/actions/deploy@<commit sha>
  with:
    archive: app.tar.gz
    tenant-id: ${{ vars.TENANT_ID }}
    client-id: ${{ vars.DEPLOY_CLIENT_ID }}
    api-audience: api://<name>
    deploy-url: https://union.<domain>
    images-url: https://<account host>/<images container>
    env: '{"APP_EXAMPLE":"value"}'
```

`env` holds non-secret configuration only: no secret is part of the contract.

### 6a. The app's own identity layer

Nothing is registered with union. The owner applies these from the app's repository, with the platform's outputs in the app's gitignored tfvars:

1. **Deploy identity:** an Entra application with a federated credential trusting only the app repository's `production` environment. Put a required reviewer on that environment: it approves the migration and the deployment together.
2. **`deploy` role:** an app-role assignment of union's API to that identity's service principal.
3. **Blob prefix:** the platform's custom write-only role on the images container, with a condition that limits it to the identity's own prefix. The trailing slash matters.
4. **Sign-in:** the app's own registration, single-tenant, assignment required, only the owner assigned, a public client with PKCE.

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

Removing the assignment later is an owner step: the storage account's delete lock covers it (`RUNBOOK.md`, section 13).

## 7. What the API returns

Every refusal is an empty body with a bare status (401, 400, 404, 409, 429): the caller learns nothing about why. A deployment's job ends `healthy`, `failed` or `rolled-back` (a new version that did not become healthy is replaced by the previous one).

| Request | Answer |
|---|---|
| `POST /v1/deployments` | 202 and `{"id","state"}`; 409 while one is running. |
| `GET /v1/deployments/{id}` | `{"id","state","reason"}`, only for your own namespace. |
| `GET /v1/deployments/{id}/log` | Plain text: the last lines of the migration and start output, and the app's journal tail when the new version failed to start. Printable ASCII, at most 16 KiB, only for your own namespace. |
| `GET /v1/status` | `{"contract":1,"current":{"sha256"},"previous":{"sha256"},"running"}`; `contract` is the API's contract version, which changes only on an incompatible change, so a pinned client can check it. |
| `POST /v1/rollback` | 202 and a job id: swap to the previous version (no id, no body). A second call swaps back. |

The job log (and the pipeline's copy of it) holds whatever the migration and the app printed. `deploy.sh` prints it into the caller's CI log on failure by default (`show-log: failure|always|never`); in a public repository that log is public.

A deployment restarts the app in place, so it is briefly unavailable; there is no overlap of old and new.

## 8. Test before deploying

`deploy/cmd/union-contract` runs an archive the way the platform will: the same descriptor validation, the exact container flags, a throwaway Postgres on a socket, the migration twice, then the app and its health path over `APP_SOCKET`. It needs rootless podman (and Go to build it), and a machine of the image's architecture (amd64); the tool stops when they differ:

```
cd deploy && go run ./cmd/union-contract [-env-file FILE] app.tar.gz
```

`.github/actions/contract` runs it in CI. It stands in for the platform's checks, not for the platform: the app runs as the invoking user, the throwaway Postgres trusts the socket (the platform uses peer authentication), and no firewall or CPU cap applies.

## 9. Backups and recovery

If the owner enabled offsite backup, every database is copied daily and can be restored by the owner (`RUNBOOK.md`). The restore runs as the app's own role, never as the superuser, so it fails on objects that need one (an extension that is not marked trusted): stay on trusted extensions. Importing external data is the app's own job (there is no way to feed a foreign dump to the restore). An app that cannot lose a day of data keeps its own export. A recreated deploy identity is a new namespace: keep `prevent_destroy` on it. If it happened anyway, the owner's relabel procedure is in `RUNBOOK.md` ("Rebinding a label").
