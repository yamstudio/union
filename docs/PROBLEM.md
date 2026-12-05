# union: problem statement

Status: problem-first. **No solution is chosen.** Nothing here should be read as implying one.

## Background

Two existing apps, budget and tasks, share a stack and a delivery shape:

- .NET backend, Vite TypeScript UI (Svelte or React).
- Terraform on Azure: identities, Azure SQL, App Service.
- GitHub CI of nearly identical shape.

Once the infra exists, the loop works well. Claude develops and tests locally in Podman, pushes, and triggers a release tag. The owner approves schema and infra changes, and the app is live. With a worked example, a Claude session can infer the shape and replicate it.

## The problem

The stack fits small apps, but its economics and setup cost don't. The owner is a single developer with many small, single-user apps (for example a flight-history tracker, a film-photography tracker). Each is a few SQL tables, some CRUD and a simple UI.

1. **Running cost per app.** Each app carries its own database and its own App Service. That is small per app but adds up with every new one, and it is paid for apps with one user.
2. **Setup cost per app.** Each new app makes a session's Claude re-derive the app registration, Terraform, DB setup and CI. A worked example helps but does not remove the effort.
3. **Lock-in.** The setup is tied to Azure, which makes the running-cost problem harder to escape.

Running cost (money, monthly) and setup cost (time and tokens, once per app) are separate problems. A fix for one may not fix the other.

## Constraints (must keep)

- **Terraform defines the deployment shape; GitHub CI drives it.** Branch, deploy and release from the GitHub UI or CLI.
- **Local development and test in Podman**, release by tag, with human approval of schema and infra changes.
- **Apps self-onboard.** The platform keeps no registry of tenant apps and needs no per-app registration, change or declaration on the union side.
  - Each app's CI/CD lives in its own repo, which may be private. Union itself is public, so it must not contain, imply or enumerate its tenants.
  - Whatever grants deploy rights can't depend on a per-app entry held in union.
  - Surfaces union exposes (health, logs, DNS, state) shouldn't leak tenant identities to anyone with only public access.

## Conditions on a shared-host approach, if one is chosen

A shared host, such as one large VM running apps independently, is a candidate. It is probably cheaper long term and less locked in. It is acceptable only if it is:

- **Zero-touch.** No steady stream of upgrades and breakage.
- **Observable.** Its health is visible without logging in to check.
- **At least as secure as App Service.** A shared host has a larger attack surface, and the bar is parity with the PaaS setup.

## Out of scope for now

Choosing a solution. The next step is an options comparison against the constraints above.

## Open questions

- Which resources can be shared across apps, and which must stay isolated?
- What is the target monthly cost for a new small app?
- How much Azure dependence is acceptable?
