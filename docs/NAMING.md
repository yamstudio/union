# Naming: union and Unicorn

The project is **union** (what it is). It is deployed as **Unicorn** (what exists in the owner's tenant and subscription), the same split the owner's other projects use between a project name and a ship codename. There is one deployment, so there is no other codename.

**Rule:** anything in a flat or global namespace that identifies the deployment takes the codename. Anything that describes the software or is local to a host keeps the project name. GitHub-side names are generic.

| Where | Name | Example |
|---|---|---|
| Go module and packages | codename | `yamstudio.unicorn/deploy` |
| Azure resources | codename, no hyphen, `<codename><purpose>` | `<codename>stg`, `<codename>pub` (set by the `name` variable) |
| Entra applications and identities | codename, hyphen, `<codename>-<purpose>` | `<codename>-<purpose>` |
| The deploy API's identifier URI (the audience of every deploy token) | codename | `api://unicorn` |
| Terraform state file | project | `union-<layer>.tfstate`, outside the working tree |
| Repository, docs, README | project | `yamstudio/union` |
| On-host paths, users, units, binaries, nftables table, env vars | project | `/opt/union`, `union-deploy-api`, `UNION_*` |
| The deploy endpoint's host name | project | `union.<domain>`, beside each app's own `<label>.<domain>`; the label `union` is reserved |
| Per-app host names, namespaces, labels, Postgres roles | the app's own label, never ours | `<label>.example.com` |
| GitHub environments, job names, secret and variable names, tags | neither | `production`, `deploy`, `v1.2.3` |

**What stays out of the repository** is the deployment's environment, not its codename: the tenant, subscription, resource group and host names, region, state path, domain and real hosts. They live in gitignored `terraform.tfvars` and `backend.hcl` (the `name` variable is required and has no default), in GitHub environment secrets, or in files outside the working tree. The data guard blocks them.
