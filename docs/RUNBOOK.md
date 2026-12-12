# Runbook: bringing a deployment up

The owner's one-time steps, in order, for a first bring-up or a full rebuild. `DESIGN.md` says what exists and why; this file says what to do and in which order. It holds no real values: every name, id, address and domain below is a placeholder, and the real ones live outside the repository (section 0). Nothing here is run by CI.

Placeholders: `<name>` is the codename (`NAMING.md`), `<rg>` the resource group, `<account>` the platform storage account, `<vm>` the VM, `<domain>` the public domain, `<deploy host>` the host name of the deploy endpoint (`union.<domain>`), `<owner>/<repo>` this repository.

## 0. Where private values live

- `terraform.tfvars` in each layer directory (gitignored) and the two backend files, `backend.hcl` and `backend-identity.hcl`, in `~/.config/union/` (mode 600).
- A private working directory `~/.config/union/run/` (mode 700) for the run script, the CSR, the signed certificate and the client certificate material. Nothing in it is the only copy of anything (section 10).
- `~/.config/union/private-terms` (one term per line) feeds the data guard. Add every derived name there as it appears.
- Run `scripts/check-no-data.zsh -a` before every commit.

## 1. Platform layer

1. Copy `infra/platform/terraform.tfvars.example` to `terraform.tfvars` and fill it in: subscription, `name`, `resource_group_name` (the owner's choice, not derived), region, an SSH public key (Azure requires one at creation; nothing can reach port 22), the CDN's published IPv4 ranges.
2. The first apply has no state account yet, so it uses local state: add an untracked `backend_override.tf` containing `terraform { backend "local" {} }`, then `terraform init -reconfigure`, `terraform plan -out`, read the plan, `terraform apply <plan>`.
3. Write `~/.config/union/backend.hcl` from `backend.hcl.example` (resource group, `<account>`, container `tfstate-platform`, key `<name>.tfstate`, `use_azuread_auth = true`).
4. Delete `backend_override.tf` and run `terraform init -migrate-state -force-copy -backend-config=<backend.hcl>`. The layer grants the applying login Storage Blob Data Contributor on the two state containers only (subscription ownership does not include blob data rights); the role takes a few minutes to propagate, so retry on a 403.
5. `terraform plan` must say no changes. Keep the old local state file until then, then delete it.

The storage account name is `<name>stg` and fails the apply if the name is taken anywhere in Azure; pick another purpose suffix in that case.

## 2. Identity layer

1. `infra/identity/terraform.tfvars`: subscription, `api_name` (the codename), `github_repository`, and the platform outputs `host_principal_id`, `images_container_id`, `edge_container_id`.
2. `~/.config/union/backend-identity.hcl` is the platform backend file with container `tfstate-identity`.
3. `terraform init -backend-config=<backend-identity.hcl>`, plan, read, apply.
4. If the repository presents immutable OIDC subjects (`<owner>@<id>/<repo>@<id>`), the publisher's federated credential will not match the plain `owner/repo` form and the first publish fails at sign-in with a "no matching federated identity record" error that prints the subject it saw. Put that value in `github_subject_repository` in the tfvars and apply again.

## 3. The release environment and the first release

1. In the repository settings create the `release` environment with the owner as required reviewer.
2. Set three variables **on the environment** (not the repository): `PUBLISH_CLIENT_ID`, `PUBLISH_TENANT_ID`, `PUBLISH_ACCOUNT`, from the identity layer's outputs `publisher_client_id`, `tenant_id` and `publisher_account_name`.
3. Publish a release with a `v*` tag on a commit on `master` (only admins can create the tag). The workflow builds the four arm64 binaries and prints their sha256 values; the `publish` job waits for the reviewer, then uploads to `bin/` in the `edge` container.
4. Read the `UNION_DEPLOY_SHA256_*` values (API, HELPER, HEALTHD and SIGNER) from the run's log (the build is reproducible: the same source gives the same values).

## 4. The converge run script

Converge reaches the VM through Azure run-command with the owner's own login; there is no SSH.

1. Build the bundle: `ops/converge/build-bundle.zsh <out>`.
2. Prepend a private header (in `~/.config/union/run/`, mode 600) that exports, one per line: `UNION_EDGE_LABEL_DOMAIN=<domain>`, `UNION_EDGE_BLOB_URL=<the edge container URL>`, `UNION_DEPLOY_TENANT=<tenant id>`, `UNION_DEPLOY_AUDIENCE_URI=api://<name>`, `UNION_DEPLOY_AUDIENCE_ID=<API client id>`, `UNION_IMAGES_URL=<the images container URL>` and the `UNION_DEPLOY_SHA256_*` values for API, HELPER and HEALTHD. To add the federation signer (section 14), also export `UNION_SIGNER_ISSUER=<issuer URL>` and `UNION_DEPLOY_SHA256_SIGNER`. The URLs come from the platform outputs, the ids from the identity outputs. Check it with `bash -n`; the script must stay under 256 KB.
3. Run: `az vm run-command invoke -g <rg> -n <vm> --command-id RunShellScript --scripts @<script>`.
4. **Data disk, once.** On the first run that should use it, add `export UNION_DATA_INIT=1` to the header. Converge formats the disk only if it is completely blank, stops Postgres, the apps and the deploy service, copies the data, mounts it and starts them again (a short outage; pick a quiet moment). Then remove the line. Without it a blank disk is left alone and `verify` fails until the disk is in use. The device defaults to Azure's LUN 0 link (`UNION_DATA_DEVICE`). The earlier copies stay on the OS disk, hidden beneath the mounts. Afterwards reboot once and check `verify` and each app.
5. **Disk quotas, once,** on a data disk that was set up without them (`verify` says "disk quotas are off"): add `export UNION_DATA_QUOTA=1` to the header and run. Converge stops the edge, the apps, Postgres and the deploy service, unmounts the disk, checks the filesystem, turns project quotas on, and mounts and starts everything again (a short outage). If it cannot, it mounts the disk unchanged, starts everything and fails. Then remove the line. Until then no app can have scratch space.
6. The output is capped and shows only the end. A second run is idempotent: it prints `changed:` lines for anything it did and ends with the `verify` list. Any `FAIL:` line is a real finding.

The first run on a fresh host installs the firewall first, then packages, users, Postgres, SSH hardening (sshd is disabled; the serial console and run-command are the ways in), the origin key and CSR, and, once the binaries are published, the deploy services (and the federation signer, when asked). With no certificate in storage yet, the edge stays stopped and `verify` says so; that is not an error.

## 5. The origin certificate

1. Read the CSR from the host with run-command: `cat /etc/union/tls/origin.csr`. The private key never leaves the host.
2. At the CDN, create an origin certificate from your own CSR for the wildcard name and the apex (the CSR carries both). Pick the longest validity. Save the PEM it returns.
3. Check it before uploading: `openssl x509 -in origin.pem -noout -issuer -enddate -ext subjectAltName`, and that its public key equals the CSR's (`openssl x509 -noout -pubkey` against `openssl req -noout -pubkey`, hashed).
4. Zone settings: encryption mode strict (the CDN validates the origin certificate), a proxied wildcard record to the VM's static address (the apex only if you want to serve it; the edge closes the connection for unknown hosts), and no cache-everything or rewriting features.

## 6. The per-zone client certificate

The default client certificate for origin pulls is shared by every customer of the CDN and proves only "came through the CDN". The per-zone one proves "came through this zone". You make it yourself:

1. A CA of your own, then a client **leaf** signed by it. The CDN rejects a self-signed certificate that is itself a CA ("missing leaf certificate"), so the leaf must be `CA:FALSE` with `clientAuth`:
```
umask 077
openssl ecparam -name prime256v1 -genkey -noout -out client-ca.key
openssl req -new -x509 -key client-ca.key -subj "/O=union-client-ca" -days 3650 \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" -out client-ca.pem
openssl ecparam -name prime256v1 -genkey -noout -out client.key
openssl req -new -key client.key -subj "/O=union-client" -out client.csr
openssl x509 -req -in client.csr -CA client-ca.pem -CAkey client-ca.key -CAcreateserial -days 3650 \
  -extfile <(printf "basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=clientAuth") \
  -out client.pem
```
2. Create an API token scoped to this one zone with the certificate-edit permission. Upload `client.pem` and `client.key` to the zone's origin client-certificate setting through the CDN's API, building the JSON with `jq -n --rawfile c client.pem --rawfile k client.key '{certificate:$c, private_key:$k}'` and sending it with `--data @-` so the key is never on a command line. Read the token with `read -s` in a plain terminal, not through any assistant, and `unset` it afterwards.
3. Enable the zone's origin client-certificate setting through the same API and read it back.
4. Delete the token.
5. The **client CA** the host trusts is `client-ca.pem`, not the leaf.

Enable the setting before the host starts requiring the certificate (section 8); otherwise visitors get connection errors until it is on.

## 7. Upload to the edge container

1. Grant yourself Storage Blob Data Contributor on the `edge` container for the duration (your login has data rights only on the state containers by design).
2. `az storage blob upload --auth-mode login --account-name <account> -c edge -n origin.pem -f origin.pem --overwrite true` and the same for `client-ca.pem` (the blob names are fixed). A new role assignment takes minutes to take effect; retry on an authorization error.
3. Remove your role assignment afterwards. The storage account's delete lock covers the role assignments beneath it, so Azure refuses: destroy only the lock (`terraform apply -destroy -target=azurerm_management_lock.storage` in the platform layer), delete the role assignment, then run the platform apply again, which recreates the lock (plan: one to add, nothing else). Check that the lock exists again.

## 8. Start the edge and check it

1. Run the converge script again. It reads both blobs with the host's own identity, refuses a certificate that is not a certificate, does not match the host's key, names the wrong host or expires within seven days, installs them and starts nginx. `verify` must end without a `FAIL:` line and report the certificate's days left.
2. From outside: `https://<deploy host>/healthz` answers 200. An unknown host or the apex gets the CDN's connection error (nginx closes the connection by design). A 503 right after converge is healthd's once-a-minute check catching up; retry after a minute.

## 9. After a rebuild

Apply platform, then identity, then run the converge script (sections 4 and 8). The data disk keeps the host state: converge adopts a disk that was set up before (no `UNION_DATA_INIT`; it is never copied over), and the helper reconciles every namespace at start. The origin key is on the data disk, so the certificate stays valid; if the data disk was lost, section 5 repeats from the CSR. An app not deployed within the image retention period must be deployed again by hand (DESIGN R18).

## 10. Cleanup and what is safe to delete

Nothing in `~/.config/union/run/` is the only copy of anything you cannot recreate. After section 8 you can delete `client.csr`, the CA serial file, `origin.csr`, `origin.pem`, `client.pem`, `client.key` (the CDN holds its own copy) and `client-ca.key` (it can mint client certificates for your origin and nothing needs it day to day; a rotation replaces the whole CA and `client-ca.pem`). Keep the run script until the next converge; rebuild it from a merged tree. Never delete the two backend files or `private-terms`. Delete the API token at the CDN and remove your temporary role (section 7).

## 11. Offsite backup and restore

Backup is optional and off until you turn it on.

1. In the platform layer, apply (it creates the `backups` container and its lifecycle rule, which moves backups to the cold tier within about a day; `backup_retention_days` defaults to 90). Note the outputs `backups_container_id`, `backups_url` and `image_writer_role_name`.
2. In the identity layer's tfvars set `backups_container_id` and `image_writer_role_name` (the example file shows both) and apply: the host identity gets the write-only role (no delete; see DESIGN.md on overwrite) and read on that one container.
3. Add `export UNION_BACKUPS_URL=<backups_url>` to the converge header (section 4) and run converge. It writes `union-backup.timer` (daily, 03:30 UTC plus up to 20 minutes) and adds `backups-url` to the service configuration.
4. Check: `az vm run-command invoke ... --scripts 'systemctl start union-backup.service; journalctl -u union-backup --no-pager -n 20'`, then list the container with your own login (grant yourself Storage Blob Data Reader for the duration, as in section 7) and see `<label>/<timestamp>.dump`.

**Restore** (one database, from a backup name as listed in the container):

```
az vm run-command invoke -g <rg> -n <vm> --command-id RunShellScript \
  --scripts 'union-deploy-helper restore <label> <label>/<timestamp>.dump'
```

The helper fetches the blob, checks the sha256 recorded at upload, and restores into that label's database as its own role in one transaction (`--clean --if-exists --no-owner`); a failure leaves the database as it was. Then redeploy the app (or run its rollback pair) so it starts from the restored state. After losing the data disk, deploy each app once first (that recreates its role and an empty database), then restore. The helper binary lives in `/opt/union/bin/`; run-command's PATH may not include it, so use the full path.

## 12. Rebinding a label

A label is bound to the object id of the identity that first deployed it. If an app's deploy identity was recreated (a new object id), its deploys are refused and its data stays with the old id. To move it, on the host (run-command), with the app stopped:

1. Note the label, the old id (the file `/var/lib/union/state/labels/<label>` holds it) and the new id.
2. Rename the old record to the new id: `mv /var/lib/union/state/ns/<old id>.json /var/lib/union/state/ns/<new id>.json` and write the new id into `/var/lib/union/state/labels/<label>` (`printf %s <new id> > ...`, mode 600). The data, role and unix user are keyed by label and need no change.
3. In the app's identity layer the blob prefix condition and the role assignment follow the new id on their own. Deploy once to prove it.

Nothing in union is edited, and no list of apps exists: this is private host state, changed by the owner only.

## 13. Renewal and rotation

- **Origin certificate:** `verify` reports the days left. Sign a new CSR (`openssl req` on the host with the same key, or delete the CSR and let converge write a new one), upload `origin.pem`, run converge. A refused replacement leaves the edge serving the old one.
- **Client certificate:** repeat section 6 with a new CA, upload the new `client-ca.pem` and the new client certificate, and make the CDN side current first or at the same time; converge swaps `client-ca.pem` the same way as the origin certificate.
- **Binaries:** a new tag, a reviewer approval, new hashes in the header, converge.
- **Reboot once after the converge that drops the deploy helper's private `/tmp`** (a host converged before that change): an app user's long-lived podman process may still hold the old, deleted one, and its next deploy or restart then fails with "no such file or directory" until a reboot.
- **Federation signing key:** yearly, or on any suspicion; section 14.

## 14. The federation signer (optional)

For an app that sets `union.azure=true` and needs to use Azure services as its own Entra identity ([WORKERS.md](WORKERS.md), "Access to Azure resources"). Nothing here applies to an app that does not ask.

**Once, before any app relies on it**

1. Decide the **issuer URL**: the address of a small public web location that you alone can write, with no trailing slash. It is written into every app's federated credential, so it cannot change later. It must be outside the platform's main storage account, which stays closed to public reads. The platform layer can create exactly that: set `issuer_account = true` in its tfvars, plan, read, apply (it is the only public storage in the platform: one container, each file readable by its address but the container not listable, with a delete lock; nothing grants the host a role on it, and `tests/issuer-account.test.zsh` guards that). Its output `issuer_url` is the issuer URL, and `issuer_container_id` is the scope for the owner's own write role in step 5.
2. Add `export UNION_SIGNER_ISSUER=<issuer URL>` and `export UNION_DEPLOY_SHA256_SIGNER=<sha256>` to the converge header (section 4) and run converge. It creates the `union-fed` user, makes the signing key on the host (mode 400, owned by that user, on the data disk, never printed) and starts `union-signer`. A second run changes nothing.
3. Read the public key list from the host with run-command: `runuser -u union-fed -- /opt/union/bin/union-signer jwks`. The list is on stdout; the key id is printed separately. Only public values appear.
4. Write the discovery document, with the issuer exactly as in step 1 and the key list's address in `jwks_uri`: `{"issuer": "<issuer URL>", "jwks_uri": "<issuer URL>/keys.json", "response_types_supported": ["id_token"], "subject_types_supported": ["public"], "id_token_signing_alg_values_supported": ["RS256"]}`.
5. With your own login (a storage role for the duration, removed afterwards as in section 7; the issuer account has its own delete lock, so the one to destroy and recreate is `-target='azurerm_management_lock.issuer[0]'`), upload the discovery document to `.well-known/openid-configuration` and the key list to `keys.json` under the issuer, content type `application/json`.
6. Check: both addresses load over https without signing in, the issuer in the document equals the issuer URL character for character, and the key id in the key list is the one the host printed.
7. In each app's own Terraform, add a federated credential on its identity: the issuer URL, the subject `union:<the object id of the identity that deploys the app>` (lowercase), and the audience `api://AzureADTokenExchange`, and grant only the roles it needs. What has been observed of Entra is in [WORKERS.md](WORKERS.md), "Proven against Entra".

**Rotation** (yearly, or on suspicion)

1. `runuser -u union-fed -- /opt/union/bin/union-signer stage`: creates the next key and prints a list holding both.
2. Upload that list as `keys.json`. Wait an hour before using the new key (Entra accepted a new one within 20 seconds, observed once).
3. `runuser -u union-fed -- /opt/union/bin/union-signer promote`, then `systemctl restart union-signer`. Assertions signed by the old key stay valid for up to an hour.
4. After two hours (the last assertion's lifetime, then Entra's cache of about an hour), upload the list holding only the new key (`union-signer jwks`).

**If the key is lost or leaked.** Lost: stop `union-signer`, remove `/var/lib/union/signer/current.pem`, run converge (it makes a new key), publish its list as in steps 3 to 5, and apps regain access as Entra picks it up. No data is involved. Leaked: do that at once, and also remove the roles or federated credentials of any app whose access matters more than a short outage; replacing the key is not instant: Entra still accepted a removed key 45 minutes later (observed once), and a token it has issued lasts about another hour.

**Switching it off for one app** is a redeploy without the label: its token directory and token are removed at once and it leaves the signer's list. To switch it off for all apps, stop and disable `union-signer`: tokens expire within the hour.
