Use the project's scoped `READYCI_API_TOKEN`. Never store token values in the
repository, use browser login as an agent, or request admin credentials.
Request project secrets only when explicitly authorized.

## Set up a repository

Read project instructions and CI. Reuse an existing check or write one in
`.readyci.yml` for `READYCI_PROJECT_ID`. Choose one supported Linux matrix
job. Preserve its working directory, dependencies, services, tests and quality
gates. Check profiles for skipped stages. Keep tests out of `prepare`.
Leave out external reports, publishing and deployment unless explicitly requested.

Declare `runtime_requirements` and minimum network access. Use block mappings,
quote numeric versions and follow repository license and formatting rules.
For compatible stable Rust, use `rust: installed`. For Git-derived versions,
use `sync.git_describe` with full tagged history, pass the version through
the build runner and verify the installed version.

```bash
readyci config validate
readyci setup --preview --json --check CHECK
readyci check --dry-run --json CHECK
```

Review `environment.blockers`, `unresolved`, `warnings`, commands, network
and `sync.omitted_tracked_files`. With `runtime_status: not_checked`,
availability is unknown. Match advertised runtimes to upstream matrix entries.
If the runner cannot supply the exact version a job pins, use the nearest
available version, report both versions and continue. An unreported
substitution is a false claim.

Resolve blockers, then run `readyci check --json CHECK`. Confirm executed
cases in `readyci runs tests --json RUN_ID` or nonzero test counts or passing
packages in `readyci runs logs --tail 200 --json RUN_ID`. Report uncovered
jobs. A passing check alone cannot verify the workspace.

## Verify changes

Preview with `readyci agent plan --json`. Run
`readyci verify --json --progress=status --intent edit-loop` during development
and use `--intent final-handoff` before handoff. Wait for completion. Claim
verification only for a current, verified session. Reuse an idempotency key
only for an identical retry.

## Handle failures

Inspect `repair` and `warnings` in `readyci agent explain --json RUN_ID`.
During setup, change only Ready CI configuration. Preserve upstream failure
handling, required inputs, tests, lockfiles, access limits and package verification.
Missing execution evidence, wrong scope or environment failures block setup.
Report genuine application failures and stop. Retry only after a relevant
change or transient error. During development, fix in-scope failures and verify again.

Report check, run_id, status, classification and exit code for each run.
Leave changes uncommitted unless asked.
