# Postgres port: shared brief for tenant apps

Status: brief for the first two tenant ports. Source of truth for the shape is [DESIGN.md](DESIGN.md) (sections 6 and 13). This file only fixes what the ports must agree on, so two sessions working in parallel do not drift. Questions go to the union session, not into a guess.

## Scope (this phase only)

Port the app from SQL Server to Postgres, end to end, locally and in CI. **Not in scope:** in-app Entra sign-in, the Containerfile, the deploy workflow, health endpoint, anything in `infra/`. Those come after the platform exists. Leave App Service sign-in and the Azure deploy path alone.

**Do not release.** The existing release pipeline deploys to Azure SQL and App Service, which this port breaks. Merge to the default branch only when the owner says; never create a tag or release; never touch cloud resources. Each repo's own CLAUDE.md safety rules still apply and win on conflict.

## Agreed shape

| Topic | Agreement |
|---|---|
| Provider | Npgsql EF Core provider matching the EF major. If no release exists for the app's EF version, stop and report. Remove SqlClient and its Azure extension from the app (a one-off data tool may keep it, see below) |
| Server version | Postgres 17 (matches the host's distro package). Local dev and CI use a throwaway container of that major |
| Production connection | Unix socket, no password: `Host=<socket directory>;Username=<unix user>;Database=<name>`. The app must work with that string and with a TCP loopback string for dev and CI. Nothing in code assumes a password |
| Database guard | Keep the guard. Local = loopback TCP, `localhost`, or a unix-socket path (host starting with `/`). Anything else is refused unless the existing explicit override variable is set. **Remove** the "running on App Service" exemption: production is a socket, so it is local by construction |
| Types | Money `numeric(18,2)` set explicitly. Instants `timestamp with time zone`, always UTC (keep or add a UTC converter; Npgsql refuses non-UTC `DateTime`). Dates `date` (`DateOnly`). Coordinates `numeric(9,6)` as today. JSON text columns: `jsonb` or a text column with a `CHECK (col::jsonb IS NOT NULL)` |
| Text search and case | SQL Server's collation was case-insensitive and Postgres's is not. Rule: no extension, no nondeterministic collation (they break `LIKE` on Postgres 17). Case-insensitive match uses `EF.Functions.ILike`. Ordering that users see must not depend on the cluster locale: order explicitly in code, or flag it to the union session. Case-sensitive ids (binary collation) become `COLLATE "C"` |
| Raw SQL | Quote identifiers (Postgres folds unquoted names to lowercase). `OUTPUT inserted.X` becomes `RETURNING`. Row locks: `SELECT ... FOR UPDATE` or a locking `UPDATE`; prove it with the existing concurrency tests |
| Errors | Foreign-key and unique violations are recognised by SQLSTATE (`23503`, `23505`) through `PostgresException`, not SQL Server error numbers |
| Retry | Keep `EnableRetryOnFailure` only if the app's transaction rules (documented in each repo) still hold; otherwise drop it and say why |
| Migrations | Delete the SQL Server migration history and snapshot. Generate one baseline migration from the current model for Postgres. Additive-only rules for future migrations are unchanged. No SQL Server-specific SQL survives |
| Schema version | Where an app has a schema or sync version tied to migrations, bump it only if a synced column changes (tasks rule) |
| Tests | Every existing test passes on Postgres. CI starts a throwaway Postgres container (random password via env, bound to loopback) in place of SQL Server. Keep "apply migrations twice, second is a no-op". Add a test for the guard's new rules and for each rewritten raw SQL path |
| Local dev | The dev DB script runs a Postgres container instead of SQL Server, same commands (`up`, `down`, `reset`, `status`). Credentials stay outside the repo as today |
| Docs | Update only what the port changes (README, CLAUDE.md environment and commands, migrations doc). Do not rewrite the release docs yet: they stay true until cutover |
| No leaks | Both repos are public. No real data, ids, host names, connection strings or spend figures in files, commits, PR text or logs |

## Per app

**tasks.** Production database is empty and the production import has not been run, so there is no data move. Known rewrites: the sequence counter (`UPDATE ... OUTPUT inserted`), the `ISJSON` check constraint, `datetime2(3)`, the binary collation on the import map, `Contains` on titles and notes, the lock statement in the serialized write. `SeqConcurrencyTests` and the sync tests are the proof the ordering guarantee still holds. The importer must still work unchanged in behaviour.

**budget.** Production holds real data. Known rewrites: the T-SQL in the month-rows migration (gone with the baseline), the foreign-key error handler and its test, `decimal` mapping, case-insensitive lookups and their ordering, the SQL authentication test (delete). Add a **one-off data-move tool** in its own project, referenced by nothing, deletable after cutover: step one exports from SQL Server to a file outside the repo (mode 600), step two imports into Postgres through the app's context, then a verifier compares row counts and per-month and per-category money sums. Write and test it only against synthetic data. **Never run it against the real database without the owner saying so in that session.**

## Report back

Each session opens a PR in its own repo and tells the owner. Shared questions or a disagreement with this brief go to the union session by message with the specific section, so the brief can be fixed once for both.
