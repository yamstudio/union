# Runbook: bringing a deployment up

The owner's steps, in order, for a first bring-up or a rebuild. [DESIGN.md](DESIGN.md) says what exists and why. Every name, id and domain below is a placeholder; the real ones live outside the repository (section 0). Nothing here is run by CI.

Placeholders: `<name>` is the codename ([NAMING.md](NAMING.md)), `<rg>` the resource group, `<account>` the platform storage account, `<domain>` the public domain, `<image>` a built image such as `localhost/union:<version>`.

## 0. Where private values live

- `terraform.tfvars` in each layer directory (gitignored), and `backend.hcl` and `backend-identity.hcl` in `~/.config/union/` (mode 600).
- A private copy of `host.env` (section 5) and of the tunnel's credentials file, in the same place. They are needed again if the volumes are lost.
- `~/.config/union/private-terms` (one term per line) feeds the data guard. Add every derived name there as it appears.
- Run `scripts/check-no-data.zsh -a` before every commit.

## 1. The host

An amd64 Linux host with an unprivileged user that owns the container, and:

- rootless Podman with `passt`, and `/dev/net/tun`;
- cgroup v2, with `cpu`, `memory` and `pids` delegated to the user (a `Delegate=` drop-in for `user@.service` where the distro does not delegate `cpu`);
- lingering for the user (`loginctl enable-linger`), so the container outlives a login;
- at least 2,100,000 subordinate uids and gids for the user in `/etc/subuid` and `/etc/subgid` (each of the 16 namespaces gets 65,536 inside the container, starting at 1,000,000);
- a correct clock: tokens are refused otherwise.

Starting the container when the host boots is the host's own job (a user unit that runs `podman start union`). This repository does not provide it.

## 2. The platform layer

1. Copy `infra/platform/terraform.tfvars.example` to `terraform.tfvars` and fill it in.
2. The first apply has no state account yet, so it uses local state: add an untracked `backend_override.tf` containing `terraform { backend "local" {} }`, then `terraform init -reconfigure`, `terraform plan -out`, read the plan, `terraform apply <plan>`.
3. Write `~/.config/union/backend.hcl` from `backend.hcl.example` (container `tfstate-platform`).
4. Delete `backend_override.tf` and run `terraform init -migrate-state -force-copy -backend-config=<backend.hcl>`. The layer grants the applying login data rights on the two state containers only; the role takes a few minutes, so retry on a 403.
5. `terraform plan` must say no changes. Then delete the old local state file.

The storage account is named `<name>stg`; if that name is taken anywhere in Azure, pick another suffix.

## 3. Build the image and start it

As the container's owner, from a checkout of the commit you want to run:

```
podman build -f ops/image/Containerfile -t <image> .
UNION_DNS=<a public resolver's address> ops/image/union-swap.sh <image>
```

Apps inherit the resolver and the firewall keeps them from private addresses, so it must be a public one. Set the same value for every swap.

The first start creates the volumes, a database cluster and the host's identity certificate. It is healthy without any settings; nothing is reachable from outside yet.

## 4. The identity layer

1. Read the host's certificate: `podman exec union cat /etc/union/identity.crt`. It is public; its key stays on the volume.
2. Fill in `infra/identity/terraform.tfvars`: `api_name` (the codename), the certificate as `host_certificate`, and the platform outputs the example file names.
3. `backend-identity.hcl` is the platform's backend file with container `tfstate-identity`. Then init, plan, read, apply.

## 5. Settings

Write `host.env` (section 0), one `NAME=value` per line, no quotes. The comment at the top of `ops/converge/converge.sh` describes each name.

```
UNION_EDGE_LABEL_DOMAIN=<domain>
UNION_TUNNEL_ID=<tunnel id, section 6>
UNION_DEPLOY_TENANT=<tenant id>
UNION_DEPLOY_AUDIENCE_URI=api://<name>
UNION_DEPLOY_AUDIENCE_ID=<API client id>
UNION_IDENTITY_CLIENT_ID=<the identity layer's host_client_id>
UNION_IMAGES_URL=<the platform layer's images URL>
```

Put it on the volume and converge:

```
podman exec -i union tee /etc/union/host.env < host.env > /dev/null
podman exec union /opt/union/bin/converge
```

Converge prints a `changed:` line for everything it did and then its checks. Any `FAIL:` line is a real finding. A second run prints `converge: 0 change(s)`.

## 6. The tunnel

1. Create a named tunnel in the CDN's account (`cloudflared tunnel create <tunnel name>`, on any machine signed in to it). It writes a credentials file named after the tunnel id.
2. Copy it onto the volume and converge again, which sets its owner and starts the tunnel:
   ```
   podman exec -i union tee /etc/union/tunnel/credentials.json < <credentials file> > /dev/null
   podman exec union /opt/union/bin/converge
   ```
3. At the CDN, add one proxied wildcard record: `*.<domain>`, a CNAME to `<tunnel id>.cfargotunnel.com`. Keep cache-everything and rewriting features off.
4. From outside, `https://union.<domain>/healthz` answers 200. An unknown host gets the CDN's error, because the edge closes the connection. A 503 just after converge is `healthd` catching up; retry after a minute.

## 7. A new version

Build it (section 3) and run `union-swap.sh` with the new image. Apps are down for the swap. If the new container does not converge or its health does not answer through the edge within several minutes, the script starts the previous image again and exits 1. It does not check the apps: look at each after a swap. Keep the previous image until then.

Debian and Cloudflare packages are patched nightly inside the running container, but a swap returns to what the image holds, so rebuild regularly.

## 8. After losing the volumes

This has not been rehearsed.

1. Section 3 on the new host.
2. The new container has a new certificate: put it in the identity layer's tfvars and apply (section 4).
3. Sections 5 and 6 with the private copies.
4. Each app deploys once, which recreates its user, role and an empty database.
5. Restore each database (section 9). The apps' `/data` directories are not backed up.
6. With the signer on, publish its new key (section 12).

With the volumes intact there is nothing to do but start an image on them. An app that was not deployed within the image retention period, and whose image store is gone, must be deployed again by hand (DESIGN R18).

## 9. Offsite backup and restore

1. The platform layer creates the `backups` container and its lifecycle rule (`backup_retention_days`).
2. In the identity layer's tfvars set `backups_container_id` and `image_writer_role_name`, and apply.
3. Add `UNION_BACKUPS_URL=<the platform layer's backups URL>` to `host.env` and converge. `union-backup.timer` runs daily at 03:30 UTC plus up to 20 minutes.
4. Check: `podman exec union systemctl start union-backup.service`, then `podman exec union journalctl -u union-backup --no-pager -n 20`, then list the container with your own login (section 13).

**Restore** one database, from a name as listed in the container:

```
podman exec union /opt/union/bin/union-deploy-helper restore <label> <label>/<timestamp>.dump
```

It checks the sha256 recorded at upload and restores as the label's own role in one transaction; a failure leaves the database as it was. Then redeploy the app, so it starts from the restored state.

## 10. Rebinding a label

A label is bound to the object id of the identity that first deployed it. If that identity was recreated, its deploys are refused. To move the label, with the app stopped, in the container:

1. The old id is in `/var/lib/union/state/labels/<label>`.
2. `mv /var/lib/union/state/ns/<old id>.json /var/lib/union/state/ns/<new id>.json`, and write the new id into the label's file (`printf %s <new id> > ...`, mode 600). The data, role and unix user are keyed by the label and need no change.
3. The app's identity layer follows the new id on its own. Deploy once to prove it.

## 11. Renewal and rotation

- **The host's identity certificate** lasts two years; converge warns 90 days ahead and fails a week before. To replace it, remove `/etc/union/identity.pem` and converge, give the new `identity.crt` to the identity layer and apply. Deploys and backups fail in between; apps keep running.
- **The tunnel's credentials:** on suspicion, delete the tunnel at the CDN, create a new one and repeat section 6 with its id.
- **The federation signing key:** yearly, or on suspicion; section 12.

## 12. The federation signer

Optional: for an app that sets `union.azure=true` and uses Azure services as its own Entra identity ([WORKERS.md](WORKERS.md)).

**Once, before any app relies on it**

1. Decide the **issuer URL**: a small public web location that you alone can write, with no trailing slash. It is written into every app's federated credential, so it cannot change later. The platform layer can create it: set `issuer_account = true`, plan, read, apply. Its output `issuer_url` is the issuer URL, and `issuer_container_id` the scope of your own write role in step 5. Nothing grants the host a role on it, and `tests/issuer-account.test.zsh` guards that.
2. Add `UNION_SIGNER_ISSUER=<issuer URL>` to `host.env` and converge. It makes the signing key (mode 400, owned by the signer's user, never printed) and starts `union-signer`.
3. Read the public key list: `podman exec union runuser -u union-fed -- /opt/union/bin/union-signer jwks`. The list is on stdout; the key id is printed separately.
4. Write the discovery document: `{"issuer": "<issuer URL>", "jwks_uri": "<issuer URL>/keys.json", "response_types_supported": ["id_token"], "subject_types_supported": ["public"], "id_token_signing_alg_values_supported": ["RS256"]}`.
5. With your own login (section 13), upload it to `.well-known/openid-configuration` and the key list to `keys.json`, content type `application/json`.
6. Check: both load over https without signing in, the issuer in the document equals the issuer URL character for character, and the key id is the one the host printed.
7. In each app's own Terraform, add a federated credential on its identity: the issuer URL, the subject `union:<the object id of the identity that deploys the app>` (lowercase) and the audience `api://AzureADTokenExchange`. Grant only the roles it needs.

**Rotation**

1. `union-signer stage`, run as in step 3: creates the next key and prints a list holding both.
2. Upload that list as `keys.json` and wait an hour.
3. `union-signer promote`, then `podman exec union systemctl restart union-signer`.
4. After two hours, upload the list holding only the new key (`union-signer jwks`).

**If the key is lost,** stop `union-signer`, remove `/var/lib/union/signer/current.pem`, converge and publish the new list (steps 3 to 5). **If it leaked,** do that at once, and remove the roles or federated credentials of any app whose access matters more than a short outage: Entra still accepted a removed key 45 minutes later (observed once), and a token it has issued lasts about another hour.

**Switching it off** for one app is a redeploy without the label. For all apps, remove `UNION_SIGNER_ISSUER`, and stop and disable `union-signer`: tokens expire within the hour.

## 13. Your own access to storage

Your login has data rights only on the state containers. For anything else, grant yourself the role you need on that one container and remove it afterwards. A new assignment takes minutes to work.

The storage account's delete lock covers the role assignments beneath it, so Azure refuses the removal. Destroy only the lock (`terraform apply -destroy -target=azurerm_management_lock.storage` in the platform layer; for the issuer account, `-target='azurerm_management_lock.issuer[0]'`), delete the assignment, and apply the platform layer again (plan: one to add). Check that the lock is back.
