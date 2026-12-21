# Ready CI CLI

This is the public Ready CI CLI and shared protocol library module. The hosted
platform and dashboard are separate, proprietary components and are not included.

Official source and signed downloads:
[DeanStr/readyci-cli](https://github.com/DeanStr/readyci-cli).
We accept bug reports, but not external code contributions at this time.

Ready CI is the verification protocol for coding agents: plan the right check,
run it remotely, classify failures, preview generated artifacts, and report
proof without scraping logs.

License: Apache-2.0. See [NOTICE](NOTICE), [TRADEMARKS.md](TRADEMARKS.md),
[CONTRIBUTING.md](CONTRIBUTING.md), [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md),
and [SECURITY.md](SECURITY.md) for the public repository policies.

Installation and source-build instructions live in [docs/install.md](docs/install.md).
The public documentation site has the complete
[CLI reference](https://readyci.com/docs/cli),
[configuration reference](https://readyci.com/docs/configuration),
[workflow guides](https://readyci.com/docs/workflows), and
[troubleshooting guide](https://readyci.com/docs/troubleshooting).

Ready CI is pre-release and does not preserve obsolete configuration aliases.
Use `.readyci.yml`, `.readyciignore`, `checks:`, and the `READYCI_*` environment
namespace; `.preflight.yml`, `.preflight.yaml`, `.preflightignore`, and
`commands:` are rejected.

## First run

**With a coding agent**, use existing checks first. If the project has none,
ask the agent to read the test instructions and CI, then write one check
directly in `.readyci.yml`. Preserve the working directory, test scope,
runtime, installation steps and required services.

**For interactive setup**, run `readyci setup` in your checkout. Review the
commands, save the file, then confirm the upload. Setup can suggest root
Make, Go, Rust or Node.js checks. Workflow imports are optional.

A Go module without external dependencies can use this check.

Replace `owner/repository` with your Ready CI project ID.

```yaml
project_id: owner/repository
checks:
  test:
    command: go test ./...
```

Run `readyci config validate`, review `readyci check --dry-run test`, then run
`readyci check test`. Confirm executed cases in `readyci runs tests --json RUN_ID`
or a nonzero test count in the logs.

## Agent Verification Workflow

Run an arbitrary command against the current Git worktree:

```bash
readyci run --changes working "make check-touched"
readyci run --changes staged "make check-staged"
readyci run --runner-size large --timeout 75m "make check-all"
readyci run --docker --network-mode none --runner-size xlarge --timeout 90m "make check-ci-db"
```

`--changes` controls the uploaded changed-file manifest:

- `working`: unstaged, staged, and untracked files.
- `staged`: staged files only.
- `all`: `git diff HEAD` plus untracked files.

Inside the runner, Ready CI writes that manifest to Git metadata and exports `CHECK_TOUCHED_FILES_FROM`, `READYCI_CHANGED_FILES`, and `READYCI_CHANGE_MODE`, so scripts such as `scripts/check-touched.sh` can use the same narrow-check flow they use locally. Check-level `sync.include_untracked` can override the project default, so staged/pre-commit checks can avoid uploading untracked workspace files while edit-loop checks still include them. `readyci affected` treats untracked files as part of the working/all edit loop unless a check explicitly sets `sync.include_untracked: false`. `readyci sync --dry-run` shows the untracked-file count and sample, and real runs warn before upload when untracked files are included. Check-level `sync.exclude` adds to the project exclude list.

Generated-output defaults filter untracked files; tracked source such as Go's `src/cmd/dist` remains included. Explicit exclusions still apply to tracked files. Secret-shaped `.env*` files remain excluded even when tracked. For public test fixtures, `sync.reviewed_fixtures` grants an exact path and SHA-256 exception, checked against every selected source version and again by the service. See [workspace sync configuration](../docs/user/configuration.md#workspace-sync).

Use `readyci affected` for the standard changed-file workflow. If `affected.rules` or `affected.profiles` is configured, Ready CI maps changed path globs to one or more configured checks and runs only those checks. Local built-in profiles are the conservative baseline `docs`, `go`, `readyci`, and `shell`; use `readyci plan --recommend --suggest-config` for hosted frontend, OpenAPI, DB, ops, Rust, and other richer packs. Profiles only select checks that already exist in the config, so explicit `affected.rules` can always refine the shape. Rules can use `paths_from` to derive path globs from a repository manifest, for example `file: scripts/targets.txt` with `template: tests/${line}.rs`, which keeps generated fixture/test-target lists and affected routing in sync. `readyci affected explain` and `readyci affected audit --json` include the manifest file and line number behind derived patterns. Use rule-level `exclude` to keep broad catch-alls from overlapping precise rules, and use `affected.subsumes` to say an aggregate check replaces narrower checks when both match. Set `affected.unmatched_checks` to one or more comprehensive checks when unknown paths should run a safe default; unlike a `"**"` rule, this applies only when no ordinary rule matched, so it preserves selective routing. Leaving it unset keeps strict fail-closed coverage. Without rules, Ready CI auto-selects a configured `affected` check, falls back to the common `touched` check used by existing projects, then tries narrow standard checks such as `go` or `web`. Use `readyci affected --staged` for staged/pre-commit verification, pass `--check NAME` to choose a specific configured check, run `readyci affected explain --why-not PATH` to see why a path selects or skips checks, and run `readyci affected audit --examples --duplicates` to test fixtures, find uncovered source-like files, and catch redundant aggregate+narrow check selections. Add `affected.audit_ignore` for tracked legacy/vendor/data paths that should be intentionally exempt from strict audit coverage without changing uploads or affected execution. `readyci affected suggest` prints a starter affected-rule/test/ignore snippet and includes Cargo dependency-graph rules when matching `rust-*` package checks exist; `readyci affected cargo` prints full Cargo package check/rule scaffolding from `cargo metadata`. `readyci affected audit --fix` can append missing fixture tests to the config; add `--fix-ignore-unmatched` only for files you intentionally want to add to `affected.audit_ignore`.

Solo developers and small teams can use `readyci check` directly and treat its process exit as the check result; no registered policy is required. Use `readyci verify` when a coding agent or protected workflow needs a service-authorized, workspace-bound verdict. Registered policy remains an explicit advanced control until Ready CI has a provider-verified default-branch source; candidate workspace bytes are never promoted automatically.

Named checks can live in `.readyci.yml`:

```yaml
project_id: airline
region: default
cache:
  paths:
    - ~/.cargo
    - ~/.cache/ms-playwright
    - apps/web/.next/cache
  key_files:
    - Cargo.lock
    - apps/web/package.json
    - apps/web/pnpm-lock.yaml
artifacts:
  paths:
    - coverage/**
    - test-results/**
    - apps/web/playwright-report/**
affected:
  profiles:
    - shell
  unmatched_checks:
    - affected
  audit_ignore:
    - legacy/**
    - vendor/**
  subsumes:
    web:
      - web-typecheck
      - web-test
  rules:
    - paths:
        - apps/web/src/**
      exclude:
        - apps/web/src/routes/**
      checks:
        - web-typecheck
        - web-test
    - paths:
        - apps/web/package.json
        - apps/web/src/routes/**
      checks: web
    - paths:
        - docs/**
      checks: docs-lint
  tests:
    - path: apps/web/src/app.tsx
      checks:
        - web-typecheck
        - web-test
checks:
  affected:
    command: make check-touched
    prepare:
      - scripts/bootstrap-web-deps.sh
    changes: working
    retries: 1
    matrix:
      NODE_VERSION: ["22", "24", "26"]
  staged:
    command: make check-staged
    changes: staged
    sync:
      include_untracked: false
  web-typecheck:
    command: npm run typecheck
  web-test:
    command: npm test
  web:
    command: npm run web-check
  docs-lint:
    command: make docs-lint
  shell-syntax:
    command: bash scripts/readyci-check-shell-syntax.sh
  db:
    command: make check-ci-db
    region: default
    always:
      - scripts/collect-db-logs.sh
    docker: true
    network_mode: none
    concurrency_group: db
    concurrency_limit: 1
    keep_failed: true
```

For Playwright browser tests, set `browser: chromium` on the check to run
`playwright install --with-deps chromium` before the main command, and cache
`~/.cache/ms-playwright` so each project can choose its own Playwright version.
Use `outputs.reviewable` for generated fixtures or reports that should be
retained as artifacts without duplicating them under `artifact_paths`.

Then run:

```bash
readyci check --list
readyci affected --dry-run --json
readyci affected --summary
readyci affected --json
readyci affected explain apps/web/src/App.tsx
readyci affected explain --why-not legacy/old.sql
readyci affected audit --examples --duplicates
readyci affected suggest
readyci affected
readyci affected --staged
readyci warm --check web
readyci warm --profile dependencies
readyci check affected
readyci check staged
readyci check db
```

`readyci affected --json` creates runs and emits an execution report. Configured dependency preparation is automatic and included in the same session; `readyci verify --json --progress=status` performs that step automatically when the repository defines `dependencies` or the selected check names a `dependency_check`. Targets sharing an installer must use the same cache-lane size and key namespace. The dependency phase groups consumers by runner size and identical effective runtime requirements. Runtime groups remain stable across check selections. Each consumer binds to its group's successful worker and cache lane. Every preparation mounts the union of target cache paths because cache-lane affinity is project/worker scoped rather than runner-size scoped. A native warm node is placed on a Docker-capable worker when its targets need Docker, and parallel warm or target matrices are rejected because one warm node cannot provision multiple worker-local lanes. Dependency warming has no implicit unrestricted-network fallback: configure `network.warm_mode: allowlist` and `network.warm_allowlist` for public deployments. `network.warm_mode: default` is an explicit local/private-only option. The service rebuilds authorized warm nodes from the active registered policy instead of trusting their commands from the client proposal. An explicit `readyci verify --check dependencies` is itself a scoped warm operation: it targets the consumer checks selected by affected-file policy for the current workspace, including their runner sizes and cache paths, and does not run the dependency command a second time as a no-network verify node.

Use `checks.<name>.dependency_check: web-dependencies` to select a component
installer instead of the default `dependencies` check. Define `web-dependencies`
as a named check with the dependency command and the same `sync` scope as its
consumer, then run `readyci check web-test`. The installer runs without project
secrets under `network.warm_mode`; the test retains its configured network
policy and binds to that installer's exact cache lane. Different installers
namespace configured cache paths even when their SDK requirements match.
Missing, self-referencing and nested installer references fail configuration.
Components with different upload scopes use separate named sessions; every node
within one session still uses one exact source snapshot. See the
[component preparation example](../docs/user/configuration.md#network).

Configured `cache.paths` are linked into the persistent `/cache` lane before the command runs. Runtime requirements namespace those paths so incompatible toolchains can reuse a physical lane without overwriting each other's dependencies. Each consumer combines its runtime requirements with the configured preparation requirements. It shares that full cache namespace even when preparation runs separately or is skipped, without requiring SDKs used only during preparation. Optional `cache.key_files` hash lockfiles and toolchain files into the cache target, which gives projects fresh dependency caches when files such as `Cargo.lock`, `go.sum`, `pnpm-lock.yaml`, `package-lock.json`, `poetry.lock`, or `uv.lock` change. Pruning old lockfile generations stays within the runtime namespace. Checks may also define `prepare`, `post`, and `always` shell phases around the main command. Use `concurrency_group` and `concurrency_limit` for checks that touch shared external state, such as DB/Testcontainers suites that should run one at a time. Concurrency is scoped per team, project, and group; `concurrency_group` defaults to a limit of 1, higher limits allow bounded parallelism, and `concurrency_limit: 0` opts a check out of an inherited project-level group. `keep_failed: true` or `--keep-failed` uploads `.readyci/failed-workspace.tar.gz` as a downloadable artifact on command failure, and also writes a copy to `/cache/failed-runs/$READYCI_RUN_ID/workspace.tar.gz` when a persistent cache lane is attached.

Use `region` in `.readyci.yml`, check-level `region`, or `--region` to pin a run to a worker location. Workers with no configured location advertise the `default` region. Use `runner_size` in `.readyci.yml`, check-level `runner_size`, or `readyci run --runner-size` for ad hoc commands that need a larger runner than the project default. Use `timeout` in `.readyci.yml`, check-level `timeout`, or `readyci check --timeout` / `readyci run --timeout` when a run needs a longer deadline than the project default.

Configured `artifacts.paths` are collected from `/workspace` after the command exits and uploaded as a gzip tar archive. Missing artifact paths are ignored. Download retained artifacts with:

```bash
readyci artifacts ls RUN_ID
readyci artifacts download RUN_ID
readyci runs artifacts --download RUN_ID
readyci artifacts apply RUN_ID --paths 'tests/fixtures/**'
readyci agent artifacts plan --json RUN_ID --paths 'tests/fixtures/**'
readyci agent artifacts apply --json RUN_ID --paths 'tests/fixtures/**'
readyci agent artifacts apply --json RUN_ID --confirm --paths 'tests/fixtures/**'
readyci fixtures update --from latest --paths 'tests/fixtures/**'
```

Use `readyci artifacts apply` for generated fixture workflows where the remote
run produced files that should come back into your local working tree. It
requires at least one `--paths` pattern, validates archive paths with the same
workspace-relative rules used by artifact upload, supports `--dry-run` to
preview the files before writing them, and supports `--json` for structured
results. The command exits non-zero when no archive files match unless
`--allow-empty` is set. Archive validation finishes before any file is applied,
but the final rename step is not transactionally atomic across multiple files:

```bash
readyci artifacts apply RUN_ID --paths 'tests/fixtures/**' --dry-run
readyci artifacts apply RUN_ID --paths 'tests/fixtures/**' --dry-run --json
readyci artifacts apply RUN_ID --paths 'tests/fixtures/**' --allow-empty
readyci artifacts apply RUN_ID --paths 'tests/fixtures/**' --paths 'docs/calibration-artifacts/**'
readyci fixtures update --paths 'tests/fixtures/**' --dry-run
```

Agents should prefer `readyci agent artifacts plan/apply`. The plan command
returns artifact metadata, selected path patterns, a dry-run apply command, and
a confirm command in `readyci.verification.v0alpha1` JSON. Agent apply previews by default
and only writes files when `--confirm` is present:

```bash
readyci agent artifacts plan --json RUN_ID --paths 'tests/fixtures/**'
readyci agent artifacts apply --json RUN_ID --paths 'tests/fixtures/**'
readyci agent artifacts apply --json RUN_ID --confirm --paths 'tests/fixtures/**'
```

Helpful workflow commands:

```bash
readyci setup --write-config --check affected
readyci setup --write-config --write-makefile --write-helpers --profile strict
readyci setup --makefile
readyci setup --helper shell-syntax --write-helper
readyci setup --helper ops-config --write-helper
readyci setup --print
readyci config validate
readyci config explain
readyci affected --dry-run
readyci affected explain apps/web/src/App.tsx
readyci affected explain --why-not legacy/old.sql
readyci affected audit --strict --duplicates
readyci affected suggest
readyci affected cargo
readyci warm --check ci
readyci affected --watch
readyci sync --dry-run
readyci doctor
readyci doctor --json
readyci usage
readyci project set --project airline --github-repo owner/airline --default-branch main
readyci secrets list --project airline
readyci secrets set --project airline --from-env READYCI_TOKEN READYCI_TOKEN
readyci runs latest --project airline
readyci runs status RUN_ID
readyci runs cancel RUN_ID
readyci runs status --admin-token "$READYCI_ADMIN_TOKEN" RUN_ID
readyci runs explain --json RUN_ID
readyci runs logs --tail 200 --json RUN_ID
readyci runs logs --errors-only --jsonl RUN_ID
readyci runs tests --status failed --json RUN_ID
readyci groups latest --project airline
readyci groups status GROUP_ID
readyci groups logs GROUP_ID
readyci groups cancel GROUP_ID
readyci agent setup
readyci agent plan --json --intent edit-loop
readyci verify --json --progress=status --intent edit-loop --task-id "$TASK_ID"
readyci verify --detach --json --intent edit-loop
readyci sessions retry --json SESSION_ID
readyci sessions rerun --json SESSION_ID
readyci agent instructions doctor --json
readyci affected --watch
readyci check --retry 2 --open ci
```

`readyci agent setup` installs `readyci-verify` under `.agents/skills/` and
`.claude/skills/` and checks the instructions locally. Keep `SKILL.md` and its
`references/` directory together. Use `--claude=false` to skip the Claude copy
or `--agents-md` to include a standalone block in `AGENTS.md`.

You can install before creating `.readyci.yml`. Give the agent a scoped
`READYCI_API_TOKEN` through its secret environment and provide
`READYCI_PROJECT_ID` if the project ID is missing. In Codex, ask
“Use $readyci-verify to set up Ready CI and run this repository’s tests.”
Review the saved check and evidence of executed tests. See the public
[workflow guides](https://readyci.com/docs/workflows) and
[CLI reference](https://readyci.com/docs/cli) for the portable agent protocol.

Run groups provide read and cancellation views for matrix and affected runs.
Use `readyci groups latest`, `readyci groups status`, `readyci groups logs`, and
`readyci groups cancel` to inspect or stop grouped child runs. Client-side group
retry and rerun were removed because reconstructing execution from an old
`RunSpec` cannot reproduce the exact workspace and policy contract. Durable
verification retries and successors belong to the sealed session API.

Use `readyci sessions retry SESSION_ID` to create a server-owned successor from
the exact retained source. Use `readyci sessions rerun SESSION_ID` to package
the current workspace with current local configuration and active registered
source policy while reusing the predecessor recipe's logical defaults. A rerun
does not fall back to historical source exclusions. Both require a terminal predecessor; retry
fails closed when the retained source or frozen policy revision is unavailable.

`readyci sync --dry-run` previews the bundle that would be uploaded without creating a run. Use `--check NAME` to inherit that check's `changes` mode, `--changes MODE` to override it, and `--json` when an agent or script needs exact counts and paths. `readyci check --dry-run --json NAME` adds the resolved command phases, image, runner size, network mode, cache paths, cache key files, artifacts, retries, and matrix variants to that sync preview. `readyci check --summary NAME` and `readyci affected --summary` print a compact dry-run view with command, image, services, timeout, artifacts, changed-file counts, and warnings such as artifact paths that are not mentioned by any command phase. After real runs, the worker also emits a stderr warning for any configured concrete artifact path that matched no files in the completed workspace.

Use `readyci setup --preview` for a read-only summary, `--print` to inspect
the YAML offline or `--write-config` to save it without running. With existing
credentials, `--yes` saves and runs without prompts. Setup skips installers
when choosing a check. It also checks runner availability for the selected
check's dependency preparation. Use `--check NAME` to select a check explicitly.

`readyci doctor --check NAME` verifies local Git state, API health, auth, project settings, and fresh upload-capable worker matching when an admin token is available. Add `--json` when an agent or script needs structured diagnostics and exact next commands.

`readyci usage` prints the authenticated team's current plan limits and usage counters in text or JSON.

`readyci verify`, `readyci sessions get/watch/cancel/retry/rerun`, `readyci agent plan/explain`, `readyci agent artifacts plan/apply`, `readyci runs logs/artifacts`, and `readyci artifacts download` are the agent-friendly surface for a scoped API token. They avoid admin-only endpoints for normal project workflows, so coding agents can submit a sealed verification session, reconnect to it, read structured failure diagnostics, preview generated artifact handoff, and download artifacts without receiving operator credentials. JSON reports follow `schema/readyci.verification.v0alpha1.schema.json` and include snapshot, plan, coverage, node, attempt, verdict, and repair-oriented fields.

Setup imports preserve each GitHub Actions step's effective shell settings:
an unspecified shell uses `bash -e`, while explicit `bash` also enables
`pipefail`. Literal workflow, job, and step environments retain their precedence
and each run step has an independent shell. Declared positive integer job and
step `timeout-minutes` become Ready CI deadlines. If the job declares no timeout,
the generated Ready CI check retains the 20-minute setup default; it does not
inherit GitHub's provider default. Runtime cache and network suggestions use manifests in the root and
selected working directories, plus recognized setup actions. Review the proposed
allowlist; `--profile strict` keeps network access disabled. Ready CI reconstructs
Git metadata from a synthetic baseline without original history or tags, so
checkout depths other than a literal `1` require manual translation.
For builds that only need a version, enable `sync.git_describe: true` on
the check. In a complete checkout with tags, preview `sync.git.describe`
with `readyci check --dry-run --json NAME`. Read the snapshot-bound result
from `.git/readyci/git-describe` in the build. The CLI never fetches history. Checkout
`persist-credentials: false` is supported; checkout credentials are not imported.

Plain `readyci setup` inspects root entrypoints only: root Make targets, Go
and Rust manifests and Node.js test scripts. It never imports a GitHub Actions
job by itself. When the repository has workflows, the proposal says that their
jobs are outside it. With no supported root entrypoint, setup reports
`configuration_required`. Write the check directly or choose a job from the
inventory. Running `readyci check` without a configuration never selects a
workflow either.

To choose a workflow or nested Make command yourself, list options and select one ID.

```bash
readyci setup --preview --import github-actions --json
readyci setup --preview --import make --json
readyci setup --candidate ID
```

The inventory annotates jobs and does not hide a test job for what one of its
steps does. Setup recognizes a short list of literal publish commands, such as
`npm publish`, `cargo publish` and `gh release create`. A step whose only
command is one of them is left out of the imported command and named in the
candidate's `requirements`. A step that runs one together with other commands
is not translated: the job stays listed, and `--candidate` refuses it and says
to write the check by hand without the publishing command. The same holds for
one Gradle or Rake command that names a publishing task beside other tasks,
such as `./gradlew check publish`, and for Maven's `deploy` phase, which runs
the tests before it publishes. A publish subcommand counts only directly after
its tool. When options come first, as in `pnpm -r publish` or
`npm --access public publish`, setup cannot tell an option's value from the
subcommand, so that step is refused too instead of being left out. Words after
`--` are arguments of the script and are not read. Every other step
is imported as written, including publish commands setup does not recognize.
When the job can publish, the candidate carries an `imported_command_review`
item that asks you to read the imported command and remove such steps. A job
can publish when the `permissions` that apply to it (its own, or the
workflow's when it sets none) grant write on `contents`, `packages` or
`id-token`, or when it references a secret other than `GITHUB_TOKEN`. Imported
checks run without the upstream job's secrets.

A step that pipes without `pipefail`, redirects output to a file, hands a
script to another shell with `-c`, or runs `sudo` or another privileged
command is also carried as written with an `imported_command_review` item, so
its preview is `review_required`. Setup does not read a script given to
`bash -c` or `sh -c`. Only a
`set -o pipefail` that always runs protects a pipeline: one written as its own
top-level command, not inside a subshell, a condition or a function. Setup
reads these items from the check's own commands, so a saved check reports
them for as long as it runs the command, whatever the workflow does later.
Protecting or removing the command answers the item. The item about a job that
can publish describes the import and goes away once you edit the check. A job whose every run step publishes has nothing to import and cannot
be selected. Inspecting candidates writes nothing and works beside an existing
configuration. Saving a candidate over that configuration requires `--force`.

The preview for a selected command includes `import_scope`. Saved checks
record `imported_from` and list omitted jobs in comments. A hand-written
check can set `imported_from.candidate` to compare current job runtime
requirements. A missing job produces `upstream_job_not_found`.

The inferred allowlist covers recognized dependency and runtime download
destinations. It does not establish which external endpoints the tests need.
Use `readyci setup --print --candidate ID --network-allowlist HOSTS` to review a
complete replacement policy, then pass the same comma-separated hosts to
`--preview --json` or `--write-config`. The override applies to preparation and
all steps of each generated check and remains subject to server policy; it
does not grant access to omitted dependency destinations or prove endpoint
reachability. Setup reports the effective `network_allowlist` and a
`network_review` separating inferred dependency destinations from the explicit
override. Empty or invalid overrides and `--profile strict` conflicts fail
before writes. Existing configuration requires `--force` regeneration; for a
single existing run, use `readyci check --network-mode allowlist
--network-allowlist HOSTS`.

Static scalar matrices expose at most 64 concrete variants per job, including
unsupported operating systems. Select the exact Ubuntu variant to import;
Windows and macOS siblings remain visible as omitted scope. Cartesian axes with
literal exclusions, include-only matrices, and combined axis/include overlays
are supported. Exclusions apply before includes. Includes add fields to
compatible original combinations, may replace fields added by earlier includes,
and append independent combinations when original axis values conflict. Quote
version strings to preserve their spelling. Object-valued axes, dynamic
expressions, include-only matrices with exclusions, and ambiguous or duplicate
rows require explicit configuration.

Within an explicitly selected job or matrix variant, setup resolves a bounded
static expression subset: scalar `matrix` values, the effective `env` scope,
literal-runner `runner.os`, single-quoted strings, numeric/boolean/null literals,
`!`, `==`, `!=`, `&&`, `||`, parentheses, and scalar `format()` substitutions.
Only the reviewed x64 `ubuntu-latest`, `ubuntu-22.04`, and `ubuntu-24.04`
runner labels can produce runnable imported checks; ARM, self-hosted, and custom
labels remain blocked. Matrix booleans and numbers retain their types; the strings `'false'` and `'0'`
remain truthy. Missing matrix fields evaluate to an empty string. Field-specific
GitHub context restrictions still apply. Step environments override enclosing
values for that step; expressions are evaluated once without shell expansion.
Missing environment values remain unknown. After a command or action could
export variables, expressions cannot assume workflow/job environment values
remain static; use explicit current-step values or translate that scope manually.
Known-false steps are listed as conditional omissions in the preview and
generated configuration. A false job or a job with no remaining steps stays
blocked. Provider contexts, secrets, status functions, outputs, dynamic matrices,
and unsupported functions still require explicit translation. This does not
import dependent jobs, provider caches, or an entire upstream workflow.

Provider contexts, secrets, job dependencies, services, conditions,
failure-handling overrides, and unsupported actions remain explicit blockers.
Runtime versions must be supported by the selected runner or its approved
providers; translating a matrix does not install arbitrary toolchains or grant
network access.

Runtime declarations are advisory. Setup seals supported numeric declarations
from workflow setup actions and repository files, including when
`check-latest: true` is set. It retains the numeric constraint and reports that
latest-release freshness is not guaranteed; it selects a matching installed
toolchain or approved provider archive without remote release resolution.
It does not resolve moving or named selectors such as `node-version: lts/*`
or an action's implicit default, and it does not emit unsupported families (.NET,
Bun), unsupported syntax, unmatched pnpm integrity pins or conflicting
declarations. Each skipped declaration becomes a `Runtime review:` comment in
the generated configuration and an `environment.unresolved` item in
`setup --preview --json`; the runner image's installed toolchain is used. See the
[runtime configuration contract](../docs/user/configuration.md#checks).

Setup separates three milestones: configuration generated, runner compatible,
and test feedback from the intended command in the intended environment. Static
inspection and the capability preflight establish only the first two. The
preview's `environment.unresolved` list names what remains unconfirmed, with a
`kind` (`runtime_declaration_not_applied`, `runtime_family_unsupported`,
`opaque_entrypoint`, `dependency_preparation_unknown`,
`upstream_job_not_found`, `test_scope_undetermined` or
`imported_command_review`), `check`, `subject`, `source`, optional `declared`
value and `detail`. A `test_scope_undetermined` item has no `check`: it names
tests that no proposed check runs, and it stays in previews of the saved
configuration until you add, remove or edit a check. The same item produces the
configuration comment and preview note, and selected import candidates carry
it as `unresolved`. `environment.status` is `ready` only when the runner is
compatible and nothing is unresolved; otherwise it is `review_required`, while
`runtime_status` keeps describing runner compatibility. Human output ends with
a `readiness:` line, and guided setup restates it before offering the first
run, which is how unresolved items are confirmed.

Choose a numeric runtime explicitly with `readyci setup --candidate ID --runtime node=24`
to replace a workflow's `lts/*` or other untranslated selector. Setup discloses
this as a user-selected pin and preserves source compatibility constraints.
Repeat `--runtime` for supported workflow declarations of `node`, `go`,
`python`, `java`, `ruby`, or `pnpm`. Values must be numeric versions or series. Numeric
workflow requirements are intersected with the choice; a conflicting choice,
an unused choice, unsupported action inputs and sequential runtime changes
still stop setup. Preview first with `--preview --json`, then use the same flags
with `--write-config` to save the selected workflow. Existing
configuration requires `--force` to regenerate it.

Root Make targets retain their exact Makefile, while nested
targets are offered only as component imports. Setup does not read Make recipes
or repository scripts: a selected Make target gets a `Runtime review:` comment
and an `opaque_entrypoint` item, because its runtimes and dependency preparation
are unconfirmed until it runs. Declare them with `runtime_requirements`,
`prepare:` commands or a `dependency_check`. Setup prepares a Python virtual
environment only when the selected command runs `python`, `pytest`, `tox` or
`nox` directly, and reports `dependency_preparation_unknown` when nothing in the
check installs dependencies. Unknown projects stop before
configuration writes or uploads. `readyci setup --print --detect=false` supplies
an empty scaffold without an invented command. Node detection accepts simple
root scripts such as `node --test` or `vitest run`. For custom dispatch or
workspace selection, setup proposes no Node check and adds a
`test_scope_undetermined` item that names the script. The other detected
checks are still proposed. Preview reports `configuration_required` only when
nothing else is detected. Write the full test command as a check to preserve
its scope.

Ordinary `run`, `check`, and `affected` executions exclude project secrets unless `--request-secrets` is supplied; server scope and secret-release policy still apply, and automatic dependency preparation always excludes secrets. Human execution displays live test stdout/stderr; `--json` emits only the final result document and `--detach` does not watch. Project secrets are write-only in API/dashboard responses and are injected into the worker environment only for claimed runs in that project. Use `readyci login` for human CLI access; it prints the login URL and opens a browser when possible. Use `readyci login --no-browser` when you want to copy the URL into another browser on the same workstation, including WSL setups where the Windows browser can reach the WSL localhost callback. For SSH or remote terminals, use `readyci login --device`, then open the printed URL in your normal browser and type the printed code; device logins get a narrower credential that cannot create tokens or manage members, secrets or cache purges. Otherwise supply an explicit scoped token via `READYCI_API_TOKEN`. Use explicit scoped `READYCI_API_TOKEN` values for automation or AI coding agents.

Operator tokens can manage worker inventory with `readyci admin workers`,
`readyci admin workers drain`, `readyci admin workers undrain`, and
`readyci admin workers delete`. Delete is for retired workers: the worker must
already be draining and have no active leased runs. Drain and delete require an
operator-authored `--reason`, for example
`readyci admin workers delete --reason "retired host" WORKER_ID`.

With agent credentials and a project configured, use the edit-loop session ID
as the predecessor for final handoff.

```bash
readyci auth status
readyci agent setup
readyci agent plan --json --intent edit-loop
readyci verify --json --progress=status --intent edit-loop --task-id "$TASK_ID"
readyci verify --json --progress=status --intent final-handoff --task-id "$TASK_ID" --predecessor "$SESSION_ID"
readyci sessions watch --json "$SESSION_ID"
readyci agent instructions doctor --json
readyci runs latest --project "$READYCI_PROJECT_ID" --json
```

For a normal project verification agent, prefer `readyci agent token create --preset verify-only --ttl 30d`, which requests `runs:create,runs:read,cache:read,projects:read,account:read` and excludes secrets/cache purge by default. Add `verify-with-cache-purge`, `verify-with-secrets`, or broader write scopes only for agents that intentionally need those capabilities; `verify-with-secrets` must be paired with `readyci verify --request-secrets` before a submitted run requests authorized project secrets. Agent verify run reports include `classification`, `retryable`, `agent_action`, and `summary`. API run summaries/details can include `failure_summary` and `primary_file`; `readyci agent explain --json RUN_ID` includes matched evidence lines and a `repair` packet for test, lint, typecheck, build, auth, sync, worker, network, dependency, timeout, and cancellation failures.
