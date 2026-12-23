# Configuration examples

Replace `owner/repo` with the assigned project ID (`READYCI_PROJECT_ID`).

## Go module without external dependencies

```yaml
project_id: owner/repo
checks:
  test:
    command: go test ./...
```

For Go tools, respect upstream pins. When a version is unspecified, pin a
release compatible with the job's compiler instead of building `@latest`.
For example, golangci-lint v2.1.6 builds with Go 1.24.

## Node 24 with package-lock.json and offline tests

The reserved `dependencies` check warms the npm cache. Tests start in a fresh
workspace, so reinstall from that cache in `prepare`. The test has no network access.
Expect `dependency_placement_unconfirmed` in the preview. Only a run confirms
that one worker can run both checks.

```yaml
project_id: owner/repo
network:
  mode: none
  warm_mode: allowlist
  warm_allowlist: [registry.npmjs.org]
cache:
  key_files: [package-lock.json]
checks:
  dependencies:
    runtime_requirements:
      node: "24"
    command: npm ci
  test:
    runtime_requirements:
      node: "24"
    prepare: npm ci --offline
    command: npm test
```

## Before the first run

- Each job needs its own runtimes. Allow download hosts only for the jobs
  that fetch them. Package caches do not install SDKs.
- Preserve CI failure handling. Travis runs every command in a `script` list.
  Start with `status=0`, use `cmd || status=1` for each and exit with that status.
  Keep fail-fast jobs fail-fast.
- Declare Node and pnpm, preserve integrity pins and call pnpm directly.
  Downloading pnpm requires `registry.npmjs.org` even for an offline install.
- Every Node version on the runner uses one pinned npm, now npm 12, not the
  npm that Node release ships. When `npm ci` or a test needs the older one,
  install it in `prepare` with `npm install --prefix /tmp/npm npm@10` and put
  `/tmp/npm/node_modules/.bin` first on `PATH`.
- Use the same supported Ruby for Bundler and tests. The CI image includes
  Ruby 3.4. Bundler uses both `rubygems.org` and `index.rubygems.org`.
- For pip tools, run `python3 -m venv /tmp/readyci-tools` and
  `. /tmp/readyci-tools/bin/activate` in `prepare` before invoking `python`.
- `prepare` shares a shell with the command. Run scripts that call `exit` in
  a child shell. Only a check with `docker: true` has sudo. Install verified
  tools under a writable prefix. For system packages, see the last section.
- Join the commands of a multi-line command with `&&` or start with `set -e`.
  Otherwise a failed `cd` goes unchecked and the preview reports a dynamic
  working directory instead of the runtime requirements.
- Committed `.env*` files other than `.env.example` are left out of the
  upload, and the preview lists them under `omitted_tracked_files`. When the
  tests read one that holds no secret, list its path and SHA-256 under
  `sync.reviewed_fixtures`, or set its values in the check's `env`.
- The workspace disk has about 8 GB free. Send larger build output to `/tmp`,
  for example `CARGO_TARGET_DIR=/tmp/target`, and raise `runner_size` until it
  fits: `/tmp` holds 8, 16, 32 or 64 GiB from `small` to `xlarge`. To keep the
  output between runs, list its directory in `cache.paths` and set
  `cache.size` instead.

## RubyGems updates

The shared Ruby is read-only. When CI requests a RubyGems update, install
it in the job's `GEM_HOME` and match Bundler's metadata to its loaded code.
Apply any upstream version constraint to the first install.

```sh
set -eu
gem install rubygems-update --no-document
lib=$(ruby -e 'puts Gem::Specification.find_by_name("rubygems-update").full_gem_path + "/lib"')
export RUBYLIB="$lib${RUBYLIB:+:$RUBYLIB}"
expected=$(ruby -e 'puts Gem::Specification.find_by_name("rubygems-update").version')
actual=$(gem --version)
test -n "$expected"
test "$actual" = "$expected"
bundler=$(ruby -rbundler/version -e 'puts Bundler::VERSION')
gem install bundler --version "$bundler" --no-document
```

## Maven

Prefer the wrapper. Otherwise install a compatible Maven in `prepare`.
The example uses Java 21 with JMODs. Keep the upstream Maven goals and profiles.
For Apache RAT, copy the license header into the YAML. Check POMs, inherited
Javadoc links and test fixtures.
Match DNS errors to the failing goal before adding hosts. Optional plugins
can log DNS errors and continue.

```yaml
project_id: owner/repo
network:
  mode: allowlist
  allowlist: [repo.maven.apache.org]
checks:
  test:
    runtime_requirements:
      java: "21"
    prepare: |
      set -eu
      test -f "$JAVA_HOME/jmods/java.base.jmod"
      tools=$(mktemp -d)
      curl -fsSL https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.9.11/apache-maven-3.9.11-bin.tar.gz -o "$tools/maven.tgz"
      echo "bcfe4fe305c962ace56ac7b5fc7a08b87d5abd8b7e89027ab251069faebee516b0ded8961445d6d91ec1985dfe30f8153268843c89aa392733d1a3ec956c9978  $tools/maven.tgz" | sha512sum -c
      tar xzf "$tools/maven.tgz" -C "$tools"
      export PATH="$tools/apache-maven-3.9.11/bin:$PATH"
    command: mvn --batch-mode verify
```

## Git versions for Python builds

Workers have a synthetic Git baseline. Enable `sync.git_describe` only for
checks needing a version tag. If authorized, run `git fetch --unshallow --tags` in a
shallow checkout and confirm HEAD is unchanged. Otherwise report the blocker.
Never hard-code a version or substitute another commit.

This example builds a standalone Hatch VCS project using its default tag
pattern and Python 3.12. For tests, move version calculation and build into
`prepare` and preserve the upstream test command.

```yaml
project_id: owner/repo
network:
  mode: allowlist
  allowlist: [pypi.org, files.pythonhosted.org]
checks:
  test:
    sync:
      git_describe: true
    runtime_requirements:
      python: "3.12"
    prepare: |
      set -eu
      python3 -m venv /tmp/readyci-tools
      . /tmp/readyci-tools/bin/activate
      python -m pip install uv setuptools-scm==10.3.4
    command: |
      set -eu
      test -s .git/readyci/git-describe
      version=$(python -I - <<'PYTHON'
      import tomllib
      from setuptools_scm import get_version
      with open("pyproject.toml", "rb") as f:
          options = tomllib.load(f)["tool"]["hatch"]["version"].get("raw-options", {})
      print(get_version(scm={"git": {"describe_command": "cat .git/readyci/git-describe"}}, **options))
      PYTHON
      )
      SETUPTOOLS_SCM_PRETEND_VERSION="$version" uv build
```

For setuptools-scm projects with standard tag matching, read the project's
`[tool.setuptools_scm]` version and local schemes instead of Hatch's raw options.
Custom tag matching, branch rules and history-dependent scripts need separate review.

`sync.git_describe` only writes a file. Tests can pass with a version derived
from the synthetic commit. With tox, pass the computed version into the
environment that actually builds the package. For example, for an INI
test environment that installs one Hatch VCS project with pip:

```sh
set -eu
test -n "$version"
export SETUPTOOLS_SCM_PRETEND_VERSION="$version"
tox -x 'testenv.pass_env+=SETUPTOOLS_SCM_PRETEND_VERSION' -e "$envname"
installed=$(".tox/$envname/bin/python" -I -c 'from importlib.metadata import version; import sys; print(version(sys.argv[1]))' "$dist")
test "$installed" = "$version"
```

Set `envname` and `dist` for the upstream job and preserve its arguments.
If tox builds a wheel in `.pkg`, also pass the variable with
`-x 'testenv:.pkg.pass_env+=SETUPTOOLS_SCM_PRETEND_VERSION'`. Prefer the
distribution-specific `SETUPTOOLS_SCM_PRETEND_VERSION_FOR_NAME` where the
backend supports it. A global override can affect other source builds.
Compare the result with a full checkout.

## Git comparisons

Branch comparisons need real history. For a clean public commit with
authorized network access, use a separate clone for history only. Pin the
source and base SHAs from trusted input.
Verify both refs and the uploaded tracked files before tests. Keep the
uploaded workspace as the working tree. For example, in `prepare`:

```sh
set -eu
history=$(mktemp -d)
git clone --quiet --no-checkout -- "$PUBLIC_URL" "$history"
git -C "$history" checkout -q --detach "$SOURCE_SHA"
test "$(git -C "$history" rev-parse HEAD)" = "$SOURCE_SHA"
test "$(git -C "$history" rev-parse origin/main)" = "$BASE_SHA"
git --git-dir="$history/.git" --work-tree="$PWD" diff --quiet --no-ext-diff --no-textconv HEAD --
git -C "$history" merge-base origin/main HEAD
```

For the comparison only, export `GIT_DIR="$history/.git" GIT_WORK_TREE="$PWD"`
and pass both through the test runner. For a tox TOML coverage environment,
use `tox -x 'env.coverage.pass_env+=GIT_DIR,GIT_WORK_TREE' -e coverage`.
Adapt the branch and runner to upstream. Stop on mismatches. Never point
the comparison at HEAD to make it pass.

## Tests that expect a connection timeout

With `network.mode: none`, an unroutable address can fail immediately.
For a test fixture that deliberately connects to an unused private address,
use `image: ubuntu-24.04-ci-docker` and `docker: true`. Create an isolated bridge in
`prepare` with `docker network create --internal --subnet CIDR --gateway GATEWAY NAME`.
Choose a small subnet around the fixture, leave its address unused and put
the gateway elsewhere in the subnet. Keep test egress disabled. This models
an unanswered connection and cannot provide access to a real private service.

## Rust channels and components

Use the installed compiler for a compatible stable job. Honor numeric pins.
The image's rustup home is read-only and archive toolchains don't support
`rustup component add`. For nightly or extra components, install the requested
toolchain in a private directory. Use `rust: installed` for the bootstrap
tools so archive binaries don't shadow rustup. Adapt the channel and omit
unneeded components.

```yaml
project_id: owner/repo
network:
  mode: allowlist
  allowlist: [index.crates.io, static.crates.io, static.rust-lang.org]
checks:
  test:
    runtime_requirements:
      rust: installed
    prepare: |
      set -eu
      RUSTUP_HOME=$(mktemp -d)
      export RUSTUP_HOME RUSTUP_TOOLCHAIN=stable
      rustup toolchain install "$RUSTUP_TOOLCHAIN" --profile minimal --component rust-src
      test -d "$(rustc --print sysroot)/lib/rustlib/src/rust/library"
    command: cargo test
```

## System packages

A check with `docker: true` on `image: ubuntu-24.04-ci-docker` has `sudo`
without a password. Keep the upstream job's `sudo apt-get` lines as written
and allow `archive.ubuntu.com` and `security.ubuntu.com`. This also supplies
what Ubuntu 24.04 packages, such as an older JDK or a database server. A
check without Docker has no sudo, and a job container (`container:`) runs as
the job's user.

```yaml
project_id: owner/repo
image: ubuntu-24.04-ci-docker
network:
  mode: allowlist
  allowlist: [archive.ubuntu.com, security.ubuntu.com, registry.npmjs.org]
checks:
  test:
    docker: true
    runtime_requirements:
      node: "24"
    command: |
      set -eu
      sudo apt-get update -qq
      sudo apt-get install -y -qq xvfb libcairo2-dev
      npm ci
      xvfb-run npm test
```

When the job needs another distribution, or a runtime that neither the runner
nor Ubuntu 24.04 supplies, start a container yourself and run the job in it.
Pin the image by digest, which `docker buildx imagetools inspect IMAGE:TAG`
prints. Allow the registry and the image's package mirror. The container runs
as root, so keep build output outside the mounted workspace. Adapt the image,
packages and commands.

```yaml
project_id: owner/repo
image: ubuntu-24.04-ci-docker
network:
  mode: allowlist
  allowlist: [registry-1.docker.io, auth.docker.io, production.cloudfront.docker.com, deb.debian.org, index.crates.io, static.crates.io]
checks:
  test:
    docker: true
    command: |
      set -eu
      docker run --rm -v "$PWD:/src" -w /src -e CARGO_TARGET_DIR=/tmp/target \
        rust:1.100-bookworm@sha256:ee8a3230f0354f37138a93947f3e75893448215e160623e125340aa2da114b1d sh -euc '
          apt-get update -qq
          apt-get install -y -qq libasound2-dev
          cargo test'
```
