Use the project's scoped `READYCI_API_TOKEN`. Never store token values in the repository,
use browser login as an agent, or request admin credentials. Request project secrets
only when explicitly authorized.

## Set up a repository

For onboarding or missing configuration, read the project's test instructions
and CI. Reuse existing checks. Start with one primary Linux test job. Check
build profiles and matrix overrides for skipped tests or plugins. Choose a
supported entry that keeps the full suite and checks enabled. Leave nightly
and auxiliary jobs separate unless requested.

If needed, write the check in `.readyci.yml` with the assigned project ID (`READYCI_PROJECT_ID`).
Preserve that job's full test command, working directory, `runtime_requirements`,
dependencies, services and minimum network access. Keep tests out of `prepare`.
For a Rust stable matrix entry, use `rust: installed` if compatible. See the
setup reference for extra components or nightly.
For Git-derived versions (hatch-vcs or setuptools-scm), use `sync.git_describe`
with a complete tagged checkout. Pass the derived version through the build
runner and verify the installed version. See the setup reference for tox.
Use block mappings. Match existing YAML files' license headers, formatting
and quote style. Quote numeric versions (`node: "24"` or `node: '24'`).
Versions like `pnpm: 11.20.0` are already strings.

```bash
readyci config validate
readyci setup --preview --json --check CHECK
readyci check --dry-run --json CHECK
```

Review `environment.blockers`, `unresolved` and `warnings` for each job.
`runtime_status: not_checked` leaves worker availability unknown.
Check commands, network and `sync.omitted_tracked_files` before upload.
For an incompatible runtime, compare the advertised versions with upstream
matrix entries. Repeating an unchanged requirement cannot fix a missing version.
Resolve blockers, then run `readyci check --json CHECK`.
Confirm the intended suite ran from executed cases in `readyci runs tests --json RUN_ID`
or nonzero test counts or passing package results in `readyci runs logs --tail 200 --json RUN_ID`.
Exit zero alone is insufficient. Report scope and omitted jobs. Leave changes
uncommitted unless asked. A single check grants no verification authority.

## Verify changes

For development tasks, preview affected checks with `readyci agent plan --json`.
Run `readyci verify --json --progress=status --intent edit-loop` and use
`--intent final-handoff` before claiming completion. Keep the command running
until the session finishes. Reuse an idempotency key only for an identical retry.
Only claim verification for a current, verified session.

## Handle failures

Inspect `repair` and `warnings` in `readyci agent explain --json RUN_ID` before retrying.
During onboarding,
repair only Ready CI configuration. Preserve application code, tests, lockfiles
and access limits. Never skip tests, exclude required inputs or disable package
verification. Retry only after a relevant fix or a transient error.
If the intended suite exposes an application failure, report it and stop.
Preserve upstream failure handling. Missing evidence, wrong scope or
environment failures block setup even if some tests passed.
During development, fix failures within the requested scope and verify again.

Report check, run_id, status, classification and exit code for each run.
